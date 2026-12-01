// 本文件实现包内多分片 Redis Streams 路由 Provider，按主题确定性分摊负载均衡，
// 同时保持所有单分片、持续归属、DLQ 同分片与跨进程路由一致性的 fail-closed 不变量。
package mq

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
)

type redisShardPrefixRule struct {
	prefix    string
	shardName string
	provider  *RedisStreamProvider
}

type routedRedisStreamProvider struct {
	mu           sync.RWMutex
	cfg          config.RedisStreamMQConfig
	fingerprint  string
	homeName     string
	home         *RedisStreamProvider
	shardNames   []string
	shards       map[string]*RedisStreamProvider
	exact        map[string]string
	prefixRules  []redisShardPrefixRule
	connected    bool
	closed       bool
}

var (
	_ MQProvider                        = (*routedRedisStreamProvider)(nil)
	_ BatchMQProvider                   = (*routedRedisStreamProvider)(nil)
	_ ReliableMQProvider                = (*routedRedisStreamProvider)(nil)
	_ KeyedReliableMQProvider           = (*routedRedisStreamProvider)(nil)
	_ OrderedReliableMQProvider         = (*routedRedisStreamProvider)(nil)
	_ SharedKeyReliableMQProvider       = (*routedRedisStreamProvider)(nil)
	_ SharedKeyBatchReliableMQProvider  = (*routedRedisStreamProvider)(nil)
	_ LifecycleMQProvider               = (*routedRedisStreamProvider)(nil)
	_ LifecycleConformanceProvider      = (*routedRedisStreamProvider)(nil)
	_ lifecycleWorkerProvider           = (*routedRedisStreamProvider)(nil)
	_ lifecycleWorkerReleaser           = (*routedRedisStreamProvider)(nil)
	_ OutboxLeaderMQProvider            = (*routedRedisStreamProvider)(nil)
	_ OwnedReliableMQProvider           = (*routedRedisStreamProvider)(nil)
	_ DynamicOwnedReliableMQProvider    = (*routedRedisStreamProvider)(nil)
	_ observability.RuntimeMetricProvider = (*routedRedisStreamProvider)(nil)
)

var redisRoutingFingerprintScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if not cur then
  redis.call("SET", KEYS[1], ARGV[1])
  return 1
end
if cur == ARGV[1] then
  return 1
end
return redis.error_reply("ROUTING_FINGERPRINT_MISMATCH")
`)

func newRoutedRedisStreamProvider(cfg config.RedisStreamMQConfig) (*routedRedisStreamProvider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrProviderConfiguration, err)
	}
	if len(cfg.Shards) == 0 {
		return nil, fmt.Errorf("%w: redis-stream routed provider requires at least one shard", ErrProviderConfiguration)
	}
	homeName := cfg.ResolveDefaultShard()
	shards := make(map[string]*RedisStreamProvider, len(cfg.Shards))
	shardNames := make([]string, 0, len(cfg.Shards))
	exact := make(map[string]string)
	var prefixRules []redisShardPrefixRule

	basePrefix := strings.TrimSpace(cfg.Prefix)
	if basePrefix == "" {
		basePrefix = "digitalway-core"
	}
	for _, s := range cfg.Shards {
		name := strings.TrimSpace(s.Name)
		prefix := strings.TrimSpace(s.Prefix)
		if prefix == "" {
			prefix = basePrefix
		}
		cmdPool := s.CommandPoolSize
		if cmdPool == 0 {
			cmdPool = cfg.CommandPoolSize
		}
		blkPool := s.BlockingReadPoolSize
		if blkPool == 0 {
			blkPool = cfg.BlockingReadPoolSize
		}
		clientName := strings.TrimSpace(s.ClientName)
		if clientName == "" {
			clientName = strings.TrimSpace(cfg.ClientName)
		}
		if clientName != "" {
			clientName = clientName + "/" + name
		}
		subCfg := config.RedisStreamMQConfig{
			Addr:                 strings.TrimSpace(s.Addr),
			DB:                   s.DB,
			Prefix:               prefix,
			CommandPoolSize:      cmdPool,
			BlockingReadPoolSize: blkPool,
			ClientName:           clientName,
		}
		provider := NewRedisStreamProviderWithConfig(subCfg)
		shards[name] = provider
		shardNames = append(shardNames, name)
		for _, subject := range s.Subjects {
			exact[strings.TrimSpace(subject)] = name
		}
		for _, pfx := range s.SubjectPrefixes {
			prefixRules = append(prefixRules, redisShardPrefixRule{
				prefix:    strings.TrimSpace(pfx),
				shardName: name,
				provider:  provider,
			})
		}
	}
	sort.Strings(shardNames)
	sort.Slice(prefixRules, func(i, j int) bool {
		if len(prefixRules[i].prefix) != len(prefixRules[j].prefix) {
			return len(prefixRules[i].prefix) > len(prefixRules[j].prefix)
		}
		return prefixRules[i].prefix < prefixRules[j].prefix
	})
	home := shards[homeName]
	if home == nil {
		return nil, fmt.Errorf("%w: home shard %q missing", ErrProviderConfiguration, homeName)
	}
	return &routedRedisStreamProvider{
		cfg:         cfg,
		fingerprint: cfg.RoutingFingerprint(),
		homeName:    homeName,
		home:        home,
		shardNames:  shardNames,
		shards:      shards,
		exact:       exact,
		prefixRules: prefixRules,
	}, nil
}

func (r *routedRedisStreamProvider) Name() string        { return "redis-stream" }
func (r *routedRedisStreamProvider) ComponentName() string { return "mq" }

// IsBuiltinRedisStreamProvider 报告 provider 是否为 Core 内置的 Redis Streams 实现（单分片或多分片路由）。
// 自定义同名 factory Provider 仍返回 false，防止框架内部通知绕过显式 Broker 能力边界。
func IsBuiltinRedisStreamProvider(provider MQProvider) bool {
	switch provider.(type) {
	case *RedisStreamProvider, *routedRedisStreamProvider:
		return true
	default:
		return false
	}
}

func (r *routedRedisStreamProvider) shardForSubject(subject string) (string, *RedisStreamProvider) {
	if name, ok := r.exact[subject]; ok {
		return name, r.shards[name]
	}
	for _, rule := range r.prefixRules {
		if strings.HasPrefix(subject, rule.prefix) {
			return rule.shardName, rule.provider
		}
	}
	return r.homeName, r.home
}

func (r *routedRedisStreamProvider) Connect(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrNotConnected
	}
	connected := make([]*RedisStreamProvider, 0, len(r.shardNames))
	rollback := func() {
		for _, p := range connected {
			_ = p.Close()
		}
	}
	for _, name := range r.shardNames {
		p := r.shards[name]
		if err := p.Connect(ctx); err != nil {
			rollback()
			return fmt.Errorf("shard %s: %w", name, err)
		}
		connected = append(connected, p)
	}
	fpKey := r.home.prefix + ":routing:fingerprint"
	if err := redisRoutingFingerprintScript.Run(ctx, r.home.client, []string{fpKey}, r.fingerprint).Err(); err != nil {
		rollback()
		if strings.Contains(err.Error(), "ROUTING_FINGERPRINT_MISMATCH") {
			return fmt.Errorf("%w: redis-stream shard routing fingerprint mismatch against home shard", ErrProviderConfiguration)
		}
		return fmt.Errorf("redis-stream verify routing fingerprint: %w", err)
	}
	r.connected = true
	return nil
}

func (r *routedRedisStreamProvider) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.connected = false
	shards := make([]*RedisStreamProvider, 0, len(r.shardNames))
	for _, name := range r.shardNames {
		shards = append(shards, r.shards[name])
	}
	r.mu.Unlock()

	var errs []error
	for _, p := range shards {
		if err := p.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *routedRedisStreamProvider) Health(ctx context.Context) error {
	for _, name := range r.shardNames {
		if err := r.shards[name].Health(ctx); err != nil {
			return fmt.Errorf("shard %s: %w", name, err)
		}
	}
	return nil
}

func (r *routedRedisStreamProvider) checkDeadLetterCoLocation(subject, deadLetter string) error {
	if deadLetter == "" {
		return nil
	}
	srcShard, _ := r.shardForSubject(subject)
	dlqShard, _ := r.shardForSubject(deadLetter)
	if srcShard != dlqShard {
		return fmt.Errorf("%w: subject %q (shard %q) and dead-letter subject %q (shard %q) must share a shard", ErrProviderConfiguration, subject, srcShard, deadLetter, dlqShard)
	}
	return nil
}

func (r *routedRedisStreamProvider) checkOwnershipManifestHome(m ownership.Manifest) error {
	m = m.Normalize()
	if err := m.Validate(); err != nil {
		return err
	}
	for _, subject := range m.Subjects {
		shard, _ := r.shardForSubject(subject)
		if shard != r.homeName {
			return fmt.Errorf("%w: ownership manifest scope %q subject %q routes to shard %q, expected home shard %q", ErrProviderConfiguration, m.Scope, subject, shard, r.homeName)
		}
	}
	return nil
}

func (r *routedRedisStreamProvider) Publish(ctx context.Context, subject string, data []byte, opts *PublishOptions) error {
	_, p := r.shardForSubject(subject)
	return p.Publish(ctx, subject, data, opts)
}

// SupportsAtomicKeyedBatch 声明路由型 Redis provider 在单分片与跨分片波次下均满足同 key 有序原子屏障。
func (r *routedRedisStreamProvider) SupportsAtomicKeyedBatch() bool { return true }

func (r *routedRedisStreamProvider) PublishBatch(ctx context.Context, items []BatchPublishItem) []error {
	if len(items) == 0 {
		return nil
	}
	itemShards := make([]string, len(items))
	itemProviders := make([]*RedisStreamProvider, len(items))
	firstShard := make(map[string]string)
	hasCrossShardKey := false
	for i, item := range items {
		name, p := r.shardForSubject(item.Subject)
		itemShards[i] = name
		itemProviders[i] = p
		key := ""
		if item.Options != nil {
			key = item.Options.OrderingKey
		}
		if key == "" {
			continue
		}
		if prev, seen := firstShard[key]; seen {
			if prev != name {
				hasCrossShardKey = true
			}
		} else {
			firstShard[key] = name
		}
	}
	if !hasCrossShardKey {
		return r.publishBatchFlatParallel(ctx, items, itemShards, itemProviders)
	}
	return r.publishBatchCrossShardWaves(ctx, items, itemShards, itemProviders)
}

func (r *routedRedisStreamProvider) publishBatchFlatParallel(
	ctx context.Context,
	items []BatchPublishItem,
	itemShards []string,
	itemProviders []*RedisStreamProvider,
) []error {
	type batchGroup struct {
		provider *RedisStreamProvider
		items    []BatchPublishItem
		indices  []int
	}
	groups := make(map[string]*batchGroup, len(r.shardNames))
	for i, item := range items {
		name := itemShards[i]
		g := groups[name]
		if g == nil {
			g = &batchGroup{provider: itemProviders[i]}
			groups[name] = g
		}
		g.items = append(g.items, item)
		g.indices = append(g.indices, i)
	}
	if len(groups) == 1 {
		for _, g := range groups {
			return g.provider.PublishBatch(ctx, items)
		}
	}
	errs := make([]error, len(items))
	var wg sync.WaitGroup
	for _, g := range groups {
		wg.Add(1)
		go func(g *batchGroup) {
			defer wg.Done()
			subErrs := g.provider.PublishBatch(ctx, g.items)
			for i, idx := range g.indices {
				if i < len(subErrs) {
					errs[idx] = subErrs[i]
				}
			}
		}(g)
	}
	wg.Wait()
	return errs
}

func (r *routedRedisStreamProvider) publishBatchCrossShardWaves(
	ctx context.Context,
	items []BatchPublishItem,
	itemShards []string,
	itemProviders []*RedisStreamProvider,
) []error {
	errs := make([]error, len(items))
	keyWave := make(map[string]int)
	keyShard := make(map[string]string)
	maxWave := 0
	itemWaves := make([]int, len(items))
	for i, item := range items {
		key := ""
		if item.Options != nil {
			key = item.Options.OrderingKey
		}
		if key == "" {
			continue
		}
		shard := itemShards[i]
		if prevShard, seen := keyShard[key]; seen {
			if prevShard != shard {
				w := keyWave[key] + 1
				keyWave[key] = w
				keyShard[key] = shard
				if w > maxWave {
					maxWave = w
				}
			}
		} else {
			keyShard[key] = shard
		}
		itemWaves[i] = keyWave[key]
	}

	waves := make([][]int, maxWave+1)
	for i, w := range itemWaves {
		waves[w] = append(waves[w], i)
	}

	blocked := make(map[string]error)
	for _, waveIndices := range waves {
		type batchGroup struct {
			provider *RedisStreamProvider
			items    []BatchPublishItem
			indices  []int
		}
		groups := make(map[string]*batchGroup, len(r.shardNames))
		sendIndices := make([]int, 0, len(waveIndices))
		for _, origIdx := range waveIndices {
			item := items[origIdx]
			key := ""
			if item.Options != nil {
				key = item.Options.OrderingKey
			}
			if key != "" {
				if prevErr, isBlocked := blocked[key]; isBlocked {
					errs[origIdx] = fmt.Errorf("mq: same-key prior item failed: %w", prevErr)
					continue
				}
			}
			if ctx.Err() != nil {
				err := ctx.Err()
				errs[origIdx] = err
				if key != "" {
					blocked[key] = err
				}
				continue
			}
			name := itemShards[origIdx]
			g := groups[name]
			if g == nil {
				g = &batchGroup{provider: itemProviders[origIdx]}
				groups[name] = g
			}
			g.items = append(g.items, item)
			g.indices = append(g.indices, origIdx)
			sendIndices = append(sendIndices, origIdx)
		}
		if len(groups) == 0 {
			continue
		}
		if len(groups) == 1 {
			for _, g := range groups {
				subErrs := g.provider.PublishBatch(ctx, g.items)
				for i, origIdx := range g.indices {
					if i < len(subErrs) {
						errs[origIdx] = subErrs[i]
					}
				}
			}
		} else {
			var wg sync.WaitGroup
			for _, g := range groups {
				wg.Add(1)
				go func(g *batchGroup) {
					defer wg.Done()
					subErrs := g.provider.PublishBatch(ctx, g.items)
					for i, origIdx := range g.indices {
						if i < len(subErrs) {
							errs[origIdx] = subErrs[i]
						}
					}
				}(g)
			}
			wg.Wait()
		}
		for _, origIdx := range sendIndices {
			if errs[origIdx] == nil {
				continue
			}
			if opts := items[origIdx].Options; opts != nil && opts.OrderingKey != "" {
				if _, exists := blocked[opts.OrderingKey]; !exists {
					blocked[opts.OrderingKey] = errs[origIdx]
				}
			}
		}
	}
	return errs
}

func (r *routedRedisStreamProvider) Subscribe(ctx context.Context, subject string, handler func(*Message)) (func(), error) {
	_, p := r.shardForSubject(subject)
	return p.Subscribe(ctx, subject, handler)
}

func (r *routedRedisStreamProvider) SubscribeReliable(ctx context.Context, subject string, options ReliableSubscribeOptions, handler func(*Message) error) (func(), error) {
	if options.lifecycle != nil {
		if err := r.checkDeadLetterCoLocation(subject, options.lifecycle.Retry.DeadLetterSubject); err != nil {
			return nil, err
		}
	}
	_, p := r.shardForSubject(subject)
	return p.SubscribeReliable(ctx, subject, options, handler)
}

func (r *routedRedisStreamProvider) SubscribeSharedKeyBatchReliable(ctx context.Context, subject string, o ReliableSubscribeOptions, maxBatch int, handler func(context.Context, string, []*Message) error) (func(), error) {
	if o.lifecycle != nil {
		if err := r.checkDeadLetterCoLocation(subject, o.lifecycle.Retry.DeadLetterSubject); err != nil {
			return nil, err
		}
	}
	_, p := r.shardForSubject(subject)
	return p.SubscribeSharedKeyBatchReliable(ctx, subject, o, maxBatch, handler)
}

func (*routedRedisStreamProvider) SupportsKeyedReliableConcurrency() bool { return true }
func (*routedRedisStreamProvider) OrderedReliableInfo() OrderedReliableCapability {
	return DefaultOrderedReliableCapability()
}
func (*routedRedisStreamProvider) SharedKeyReliableInfo() SharedKeyReliableCapability {
	return DefaultSharedKeyReliableCapability()
}
func (*routedRedisStreamProvider) SupportsScopedOwnership() bool { return true }

func (r *routedRedisStreamProvider) TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error) {
	return r.home.TryHoldOutboxLeader(ctx, service, holder, ttl)
}

func (r *routedRedisStreamProvider) OwnershipStore(ctx context.Context) (ownership.Store, error) {
	return r.home.OwnershipStore(ctx)
}

func (r *routedRedisStreamProvider) ProvisionOwnership(ctx context.Context, m ownership.Manifest, epochFloor int64) error {
	if err := r.checkOwnershipManifestHome(m); err != nil {
		return err
	}
	return r.home.ProvisionOwnership(ctx, m, epochFloor)
}

func (r *routedRedisStreamProvider) RecoverOwnership(ctx context.Context, m ownership.Manifest, floor int64) error {
	if err := r.checkOwnershipManifestHome(m); err != nil {
		return err
	}
	return r.home.RecoverOwnership(ctx, m, floor)
}

func (r *routedRedisStreamProvider) BindOwnership(ctx context.Context, m ownership.Manifest) error {
	if err := r.checkOwnershipManifestHome(m); err != nil {
		return err
	}
	return r.home.BindOwnership(ctx, m)
}

func (r *routedRedisStreamProvider) UnbindOwnership(ctx context.Context, m ownership.Manifest) error {
	if err := r.checkOwnershipManifestHome(m); err != nil {
		return err
	}
	return r.home.UnbindOwnership(ctx, m)
}

func (r *routedRedisStreamProvider) SubscribeOwnedBatch(ctx context.Context, options OwnedReliableOptions, handler func(context.Context, ownership.Credential, []*Message) error) (*ownership.Runtime, error) {
	if err := r.checkOwnershipManifestHome(options.Manifest); err != nil {
		return nil, err
	}
	return r.home.SubscribeOwnedBatch(ctx, options, handler)
}

func (r *routedRedisStreamProvider) RegisterOwnershipKey(ctx context.Context, m ownership.Manifest, key string) error {
	if err := r.checkOwnershipManifestHome(m); err != nil {
		return err
	}
	return r.home.RegisterOwnershipKey(ctx, m, key)
}

func (r *routedRedisStreamProvider) MigrateOwnershipKeys(ctx context.Context, from, to ownership.Manifest, sqlFloor int64) error {
	if err := r.checkOwnershipManifestHome(from); err != nil {
		return err
	}
	if err := r.checkOwnershipManifestHome(to); err != nil {
		return err
	}
	return r.home.MigrateOwnershipKeys(ctx, from, to, sqlFloor)
}

func (r *routedRedisStreamProvider) LifecycleCapabilities() LifecycleCapabilities {
	return r.home.LifecycleCapabilities()
}

func (r *routedRedisStreamProvider) EnsureLifecycle(ctx context.Context, policy LifecyclePolicy) error {
	if err := r.checkDeadLetterCoLocation(policy.Subject, policy.Retry.DeadLetterSubject); err != nil {
		return err
	}
	_, p := r.shardForSubject(policy.Subject)
	return p.EnsureLifecycle(ctx, policy)
}

func (r *routedRedisStreamProvider) InspectLifecycle(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
	if err := r.checkDeadLetterCoLocation(policy.Subject, policy.Retry.DeadLetterSubject); err != nil {
		return LifecycleSnapshot{}, err
	}
	_, p := r.shardForSubject(policy.Subject)
	return p.InspectLifecycle(ctx, policy)
}

func (r *routedRedisStreamProvider) ReclaimLifecycle(ctx context.Context, policy LifecyclePolicy, snapshot LifecycleSnapshot) (ReclaimResult, error) {
	if err := r.checkDeadLetterCoLocation(policy.Subject, policy.Retry.DeadLetterSubject); err != nil {
		return ReclaimResult{}, err
	}
	_, p := r.shardForSubject(policy.Subject)
	return p.ReclaimLifecycle(ctx, policy, snapshot)
}

func (r *routedRedisStreamProvider) acquireLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) (context.Context, bool, error) {
	_, p := r.shardForSubject(policy.Subject)
	return p.acquireLifecycleRound(ctx, policy, owner)
}

func (r *routedRedisStreamProvider) inspectLifecycleCapacity(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
	_, p := r.shardForSubject(policy.Subject)
	return p.inspectLifecycleCapacity(ctx, policy)
}

func (r *routedRedisStreamProvider) releaseLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) error {
	_, p := r.shardForSubject(policy.Subject)
	return p.releaseLifecycleRound(ctx, policy, owner)
}

func (r *routedRedisStreamProvider) RuntimeMetricSnapshot(ctx context.Context) observability.RuntimeComponentSnapshot {
	agg := observability.RuntimeComponentSnapshot{
		Component: "mq",
		Gauges:    make(map[string]float64),
		Counters:  make(map[string]float64),
	}
	okCount := 0
	for _, name := range r.shardNames {
		snap := r.shards[name].RuntimeMetricSnapshot(ctx)
		if snap.State == "ok" {
			okCount++
		}
		for k, v := range snap.Gauges {
			agg.Gauges[k] += v
		}
		for k, v := range snap.Counters {
			agg.Counters[k] += v
		}
	}
	switch {
	case okCount == len(r.shardNames):
		agg.State = "ok"
	case okCount == 0:
		agg.State = "unavailable"
	default:
		agg.State = "partial"
	}
	return agg
}
