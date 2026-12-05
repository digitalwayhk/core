package ratelimit

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/types"
	"golang.org/x/time/rate"
)

const (
	defaultIdleTTL = 10 * time.Minute
	shardCount     = 64
	fnvOffset64    = 14695981039346656037
	fnvPrime64     = 1099511628211
)

type rateLimitKey struct {
	route    string
	clientIP string
}

type clientLimiter struct {
	limiter      *rate.Limiter
	policy       types.ExternalRateLimitPolicy
	lastSeenNano atomic.Int64
}

type rateLimitShard struct {
	mu               sync.RWMutex
	clients          map[rateLimitKey]*clientLimiter
	lastCleanupNanos atomic.Int64
	closed           bool
}

// Manager 拥有一个 ServiceContext 内所有外部 Public API 的本地令牌桶。
type Manager struct {
	service string
	idleTTL time.Duration
	closed  atomic.Bool
	shards  [shardCount]rateLimitShard
}

// NewManager 创建服务级限流器；idleTTL 非正数时使用默认值。
func NewManager(service string, idleTTL time.Duration) *Manager {
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	m := &Manager{
		service: normalizeKeyPart(service, "unknown-service"),
		idleTTL: idleTTL,
	}
	nowNano := time.Now().UnixNano()
	for i := range m.shards {
		m.shards[i].lastCleanupNanos.Store(nowNano)
	}
	return m
}

// Allow 按服务、路由和可信客户端 IP 消费令牌。
func (m *Manager) Allow(route, clientIP string, policy types.ExternalRateLimitPolicy) bool {
	if m == nil || !policy.Valid() || m.closed.Load() {
		return false
	}
	idleTTLNanos := int64(m.idleTTL)
	if idleTTLNanos <= 0 {
		idleTTLNanos = int64(defaultIdleTTL)
	}
	nowNano := time.Now().UnixNano()
	key := rateLimitKey{
		route:    normalizeKeyPart(route, "unknown-route"),
		clientIP: normalizeKeyPart(clientIP, "unknown"),
	}
	shard := &m.shards[shardIndex(key)]

	shard.mu.RLock()
	if shard.closed {
		shard.mu.RUnlock()
		return false
	}
	needCleanup := nowNano-shard.lastCleanupNanos.Load() >= idleTTLNanos
	entry := shard.clients[key]
	if !needCleanup && entry != nil && entry.policy == policy {
		entry.lastSeenNano.Store(nowNano)
		allowed := entry.limiter.Allow()
		shard.mu.RUnlock()
		return allowed
	}
	shard.mu.RUnlock()

	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.closed || m.closed.Load() {
		return false
	}
	shard.cleanupLocked(nowNano, idleTTLNanos)
	if shard.clients == nil {
		shard.clients = make(map[rateLimitKey]*clientLimiter)
	}
	entry = shard.clients[key]
	if entry == nil || entry.policy != policy {
		entry = &clientLimiter{
			limiter: rate.NewLimiter(rate.Limit(policy.Rate), policy.Burst),
			policy:  policy,
		}
		shard.clients[key] = entry
	}
	entry.lastSeenNano.Store(nowNano)
	return entry.limiter.Allow()
}

func (s *rateLimitShard) cleanupLocked(nowNano, idleTTLNanos int64) {
	if nowNano-s.lastCleanupNanos.Load() < idleTTLNanos {
		return
	}
	cutoff := nowNano - idleTTLNanos
	for key, entry := range s.clients {
		if entry.lastSeenNano.Load() < cutoff {
			delete(s.clients, key)
		}
	}
	s.lastCleanupNanos.Store(nowNano)
}

// Close 清空服务限流状态，之后的 Allow 全部 fail closed。
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.closed.Store(true)
	for i := range m.shards {
		shard := &m.shards[i]
		shard.mu.Lock()
		shard.closed = true
		shard.clients = nil
		shard.mu.Unlock()
	}
}

func shardIndex(key rateLimitKey) int {
	h := uint64(fnvOffset64)
	for i := 0; i < len(key.route); i++ {
		h ^= uint64(key.route[i])
		h *= fnvPrime64
	}
	h ^= 0xff
	h *= fnvPrime64
	for i := 0; i < len(key.clientIP); i++ {
		h ^= uint64(key.clientIP[i])
		h *= fnvPrime64
	}
	return int(h & (shardCount - 1))
}

func normalizeKeyPart(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}
