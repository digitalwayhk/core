package cluster

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// LoadBalancer selects a single node from a candidate list.
type LoadBalancer interface {
	// Pick returns a single node from candidates.
	// Returns ErrEmptyCandidates when the list is empty.
	Pick(ctx context.Context, candidates []*NodeInfo, hint BalanceHint) (*NodeInfo, error)
}

// BalanceHint carries optional data used by certain strategies (e.g. hash key).
type BalanceHint struct {
	// HashKey is used by consistent-hash balancing.
	HashKey string
	// PreferLocal makes local-first strategy prefer the current process.
	PreferLocal bool
	// LocalServiceName is used by local-first to identify the current node.
	LocalNodeID string
}

// ---- local-first ----

// LocalFirstBalancer prefers the node whose ID matches LocalNodeID, falling
// back to round-robin among remaining candidates.
type LocalFirstBalancer struct {
	rr *RoundRobinBalancer
}

func NewLocalFirstBalancer() *LocalFirstBalancer {
	return &LocalFirstBalancer{rr: NewRoundRobinBalancer()}
}

func (b *LocalFirstBalancer) Pick(_ context.Context, candidates []*NodeInfo, hint BalanceHint) (*NodeInfo, error) {
	if len(candidates) == 0 {
		return nil, ErrEmptyCandidates
	}
	if hint.LocalNodeID != "" {
		for _, n := range candidates {
			if n.ID == hint.LocalNodeID {
				return n, nil
			}
		}
	}
	return b.rr.Pick(context.Background(), candidates, hint)
}

// ---- round-robin ----

// RoundRobinBalancer distributes calls uniformly across all candidates.
type RoundRobinBalancer struct {
	counter atomic.Uint64
}

func NewRoundRobinBalancer() *RoundRobinBalancer { return &RoundRobinBalancer{} }

func (b *RoundRobinBalancer) Pick(_ context.Context, candidates []*NodeInfo, _ BalanceHint) (*NodeInfo, error) {
	if len(candidates) == 0 {
		return nil, ErrEmptyCandidates
	}
	idx := b.counter.Add(1) - 1
	return candidates[idx%uint64(len(candidates))], nil
}

// ---- consistent-hash ----

// ConsistentHashBalancer 使用 rendezvous hash 将相同 HashKey 稳定路由到同一节点。
// 候选顺序不会改变 owner；新增节点时只有迁移到新节点的 key 会改变 owner。
type ConsistentHashBalancer struct{}

func NewConsistentHashBalancer() *ConsistentHashBalancer { return &ConsistentHashBalancer{} }

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func fnvMixString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func fnvMixByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	h *= fnvPrime64
	return h
}

func fnvMixInt(h uint64, v int) uint64 {
	var buf [20]byte
	digits := strconv.AppendInt(buf[:0], int64(v), 10)
	for i := 0; i < len(digits); i++ {
		h ^= uint64(digits[i])
		h *= fnvPrime64
	}
	return h
}

func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

func consistentHashScore(hashKey string, candidate *NodeInfo) uint64 {
	h := fnvOffset64
	h = fnvMixString(h, hashKey)
	h = fnvMixByte(h, 0)
	if candidate.Address == "" && candidate.Port == 0 && candidate.GRPCPort == 0 {
		h = fnvMixString(h, candidate.ID)
	} else {
		h = fnvMixString(h, candidate.ServiceName)
		h = fnvMixByte(h, 0)
		h = fnvMixString(h, candidate.Address)
		h = fnvMixByte(h, 0)
		h = fnvMixInt(h, candidate.Port)
		h = fnvMixByte(h, 0)
		h = fnvMixInt(h, candidate.GRPCPort)
	}
	return fmix64(h)
}

func (b *ConsistentHashBalancer) Pick(_ context.Context, candidates []*NodeInfo, hint BalanceHint) (*NodeInfo, error) {
	if len(candidates) == 0 {
		return nil, ErrEmptyCandidates
	}
	var selected *NodeInfo
	var selectedScore uint64
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		score := consistentHashScore(hint.HashKey, candidate)
		if selected == nil || score > selectedScore || (score == selectedScore && consistentHashNodeIdentity(candidate) < consistentHashNodeIdentity(selected)) {
			selected = candidate
			selectedScore = score
		}
	}
	if selected == nil {
		return nil, ErrEmptyCandidates
	}
	return selected, nil
}

// consistentHashNodeIdentity 使用副本的稳定网络端点，不使用每次启动都变化的 NodeInfo.ID。
// 旧测试/进程内节点没有端点时回退 ID，保持兼容。
func consistentHashNodeIdentity(node *NodeInfo) string {
	if node == nil {
		return ""
	}
	if node.Address == "" && node.Port == 0 && node.GRPCPort == 0 {
		return node.ID
	}
	return fmt.Sprintf("%s\x00%s\x00%d\x00%d", node.ServiceName, node.Address, node.Port, node.GRPCPort)
}

// ---- pinned consistent-hash ----

// PinnedConsistentHashBalancer allows explicit HashKey-to-target pinning on top of ConsistentHashBalancer.
// If no pin matches or the pinned node is not among healthy candidates, it falls back cleanly to ConsistentHashBalancer.
type PinnedConsistentHashBalancer struct {
	pins     map[string]string
	fallback *ConsistentHashBalancer
}

// NewPinnedConsistentHashBalancer constructs a balancer with defensive copies of key-to-target route hints.
func NewPinnedConsistentHashBalancer(pins map[string]string) *PinnedConsistentHashBalancer {
	copied := make(map[string]string, len(pins))
	for rawKey, rawTarget := range pins {
		k := strings.TrimSpace(rawKey)
		t := strings.TrimSpace(rawTarget)
		if k == "" || t == "" {
			continue
		}
		copied[k] = t
	}
	return &PinnedConsistentHashBalancer{
		pins:     copied,
		fallback: NewConsistentHashBalancer(),
	}
}

// Pick selects the healthy pinned candidate when present, otherwise delegates to ConsistentHashBalancer.
func (b *PinnedConsistentHashBalancer) Pick(ctx context.Context, candidates []*NodeInfo, hint BalanceHint) (*NodeInfo, error) {
	if len(candidates) == 0 {
		return nil, ErrEmptyCandidates
	}
	if b != nil && len(b.pins) > 0 && hint.HashKey != "" {
		if target := b.pins[hint.HashKey]; target != "" {
			var selected *NodeInfo
			for _, candidate := range candidates {
				if !nodeMatchesPin(candidate, target) {
					continue
				}
				if selected == nil {
					selected = candidate
					continue
				}
				if consistentHashNodeIdentity(candidate) < consistentHashNodeIdentity(selected) {
					selected = candidate
				}
			}
			if selected != nil {
				return selected, nil
			}
		}
	}
	if b != nil && b.fallback != nil {
		return b.fallback.Pick(ctx, candidates, hint)
	}
	return NewConsistentHashBalancer().Pick(ctx, candidates, hint)
}

func nodeMatchesPin(node *NodeInfo, target string) bool {
	if node == nil || target == "" {
		return false
	}
	if node.Address == target || node.ServiceInstanceID == target || node.ID == target {
		return true
	}
	if strings.IndexByte(target, ':') < 0 {
		return false
	}
	return matchHostPort(node.Address, node.GRPCPort, target) || matchHostPort(node.Address, node.Port, target)
}

func matchHostPort(host string, port int, target string) bool {
	if host == "" || port <= 0 {
		return false
	}
	var buf [16]byte
	portBytes := strconv.AppendInt(buf[:0], int64(port), 10)
	needLen := len(portBytes) + 1
	if len(target) <= needLen || target[len(target)-needLen] != ':' {
		return false
	}
	tail := target[len(target)-len(portBytes):]
	for i := 0; i < len(portBytes); i++ {
		if tail[i] != portBytes[i] {
			return false
		}
	}
	addr := target[:len(target)-needLen]
	if strings.IndexByte(host, ':') >= 0 {
		return len(addr) == len(host)+2 && addr[0] == '[' && addr[len(addr)-1] == ']' && addr[1:len(addr)-1] == host
	}
	return addr == host
}

// ---- weighted ----

// WeightedBalancer picks nodes proportionally to their Weight field.
// Weight=0 nodes are skipped.
type WeightedBalancer struct {
	mu      sync.Mutex
	counter uint64
}

func NewWeightedBalancer() *WeightedBalancer { return &WeightedBalancer{} }

func (b *WeightedBalancer) Pick(_ context.Context, candidates []*NodeInfo, _ BalanceHint) (*NodeInfo, error) {
	// Build expanded list respecting weights.
	expanded := make([]*NodeInfo, 0, len(candidates)*2)
	for _, n := range candidates {
		w := n.Weight
		if w <= 0 {
			w = 1
		}
		for i := 0; i < w; i++ {
			expanded = append(expanded, n)
		}
	}
	if len(expanded) == 0 {
		return nil, ErrEmptyCandidates
	}
	b.mu.Lock()
	idx := b.counter % uint64(len(expanded))
	b.counter++
	b.mu.Unlock()
	return expanded[idx], nil
}
