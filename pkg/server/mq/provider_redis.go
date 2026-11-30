package mq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// RedisStreamProvider implements MQProvider using Redis Streams.
// It is the default development-friendly provider requiring only Redis.
type RedisStreamProvider struct {
	ownershipRegistered           atomic.Int64
	ownershipRegistrationFailures atomic.Int64
	ownershipRegistrationCapacity atomic.Int64
	addr                          string
	db                            int
	prefix                        string
	clientName                    string
	client                        *redis.Client
	blockingClient                *redis.Client
	wakeup                        *redisStreamWakeup
	commandPoolSize               int
	blockingReadPoolSize          int
	closed                        bool
	closeOnce                     sync.Once
	closeErr                      error
	mu                            sync.Mutex
	subs                          map[string]context.CancelFunc
	reliableMetrics               map[string]*redisReliableSubscriptionMetrics
	lifecycleMetrics              lifecycleProviderMetrics
	deliveryMetrics               redisReliableDeliveryMetrics
	consumerGCAt                  sync.Map
	scriptCache                   sync.Map
	wg                            sync.WaitGroup
}

var redisConsumerSequence atomic.Uint64

type redisReliableSubscriptionMetrics struct {
	*redisReliableDeliveryMetrics
	configured       int64
	blockingReads    bool
	inflight         atomic.Int64
	peak             atomic.Int64
	activeKeys       atomic.Int64
	blockedKeys      atomic.Int64
	pendingKeys      atomic.Int64
	prefetchCapacity atomic.Int64
	prefetched       atomic.Int64
	queuedWork       atomic.Int64
}

// 累计计数属于 provider，取消订阅只删除有界 gauge，不使其他订阅的 counter 回退。
type redisReliableDeliveryMetrics struct {
	unregistered        atomic.Int64
	dynamicBackpressure atomic.Int64
	newRead             atomic.Int64
	reclaimRead         atomic.Int64
	publishToReadNanos  atomic.Int64
	scheduleWaitNanos   atomic.Int64
	handlerNanos        atomic.Int64
	pelWaitNanos        atomic.Int64
	pelWaitSamples      atomic.Int64
	scheduled           atomic.Int64
	handlerCalls        atomic.Int64
	sharedLeases        atomic.Int64
	sharedAcquired      atomic.Int64
	sharedContended     atomic.Int64
	sharedOwnerLost     atomic.Int64
	ackSucceeded        atomic.Int64
	ackFailed           atomic.Int64
	ackNanos            atomic.Int64
	batchCalls          atomic.Int64
	batchMessages       atomic.Int64
	batchAcked          atomic.Int64
	batchFailed         atomic.Int64
	batchPeak           atomic.Int64
}

// NewRedisStreamProvider creates a provider targeting the given Redis address.
// prefix is prepended to all stream keys to namespace keys (e.g. "digitalway-core").
func NewRedisStreamProvider(addr, prefix string, db int) *RedisStreamProvider {
	if prefix == "" {
		prefix = "digitalway-core"
	}
	return &RedisStreamProvider{
		addr:            addr,
		prefix:          prefix,
		db:              db,
		subs:            make(map[string]context.CancelFunc),
		reliableMetrics: make(map[string]*redisReliableSubscriptionMetrics),
	}
}

func (r *RedisStreamProvider) Name() string { return "redis-stream" }

// Connect initialises the Redis client. A PING is issued to verify connectivity.
func (r *RedisStreamProvider) Connect(ctx context.Context) error { return r.connectRedisPools(ctx) }

// Close 取消订阅、打断阻塞读取，再等待原有工作者与owner释放，最后关闭命令池。
func (r *RedisStreamProvider) Close() error { return r.closeRedisPools() }

// OrderedReliableInfo 声明 Redis Streams 在单 active owner 下的 ordered-reliable 能力。
// 零值保持整 stream 串行；显式 KeyConcurrency 在单 owner 内按 key 并行。
func (r *RedisStreamProvider) OrderedReliableInfo() OrderedReliableCapability {
	return DefaultOrderedReliableCapability()
}

func (r *RedisStreamProvider) xaddArgs(subject string, data []byte, opts *PublishOptions) *redis.XAddArgs {
	values := map[string]interface{}{
		"data": data,
	}
	if opts != nil && opts.IdempotencyKey != "" {
		values["idempotency_key"] = opts.IdempotencyKey
	}
	if opts != nil && opts.OrderingKey != "" {
		values["ordering_key"] = opts.OrderingKey
	}
	return &redis.XAddArgs{
		Stream: r.streamKey(subject),
		Values: values,
		MaxLen: 0,
	}
}

// Publish appends data to the Redis Stream identified by subject.
func (r *RedisStreamProvider) Publish(ctx context.Context, subject string, data []byte, opts *PublishOptions) error {
	if r.client == nil {
		return ErrNotConnected
	}
	args := r.xaddArgs(subject, data, opts)
	ctx, span := otel.Tracer("github.com/digitalwayhk/core/mq").Start(ctx, "redis.publish")
	span.SetAttributes(attribute.String("messaging.redis.stream_hash", redisLifecycleSubjectHash(args.Stream)))
	defer span.End()
	id, err := r.client.XAdd(ctx, args).Result()
	if err != nil {
		span.SetStatus(codes.Error, "publish_failed")
	} else {
		span.SetAttributes(attribute.String("messaging.message.id", id))
	}
	return err
}

// PublishBatch 使用一次 Redis Pipeline 批量追加多条消息，按输入顺序返回每条独立错误。
func (r *RedisStreamProvider) PublishBatch(ctx context.Context, items []BatchPublishItem) []error {
	if len(items) == 0 {
		return nil
	}
	errs := make([]error, len(items))
	if r.client == nil {
		for i := range errs {
			errs[i] = ErrNotConnected
		}
		return errs
	}
	if len(items) == 1 {
		errs[0] = r.Publish(ctx, items[0].Subject, items[0].Data, items[0].Options)
		return errs
	}
	ctx, span := otel.Tracer("github.com/digitalwayhk/core/mq").Start(ctx, "redis.publish_batch")
	span.SetAttributes(attribute.Int("messaging.batch.message_count", len(items)))
	defer span.End()
	cmds := make([]*redis.StringCmd, len(items))
	_, pipelineErr := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, item := range items {
			cmds[i] = pipe.XAdd(ctx, r.xaddArgs(item.Subject, item.Data, item.Options))
		}
		return nil
	})
	hasFailure := false
	for i, cmd := range cmds {
		err := cmd.Err()
		if err == nil && pipelineErr != nil && cmd.Val() == "" {
			err = pipelineErr
		}
		if err != nil {
			hasFailure = true
		}
		errs[i] = err
	}
	if hasFailure {
		span.SetStatus(codes.Error, "publish_batch_partial_or_failed")
	}
	return errs
}

// Subscribe starts a consumer goroutine that reads from the Redis Stream.
// Each consumer group is named after the subject to allow multiple subscribers.
func (r *RedisStreamProvider) Subscribe(ctx context.Context, subject string, handler func(*Message)) (func(), error) {
	if r.client == nil {
		return nil, ErrNotConnected
	}
	key := r.streamKey(subject)
	group := r.prefix + "-" + subject
	consumer := fmt.Sprintf("consumer-%d", time.Now().UnixNano())

	// Create consumer group if it does not exist.
	_ = r.client.XGroupCreateMkStream(ctx, key, group, "$").Err()

	cctx, cancel := context.WithCancel(ctx)

	stop, err := r.registerRedisSubscription(subject+"|observer|"+consumer, cancel, nil)
	if err != nil {
		return nil, err
	}
	go func() {
		defer r.wg.Done()
		defer stop()
		for {
			select {
			case <-cctx.Done():
				return
			default:
			}
			entries, err := r.blockingClient.XReadGroup(cctx, &redis.XReadGroupArgs{
				Group:    group,
				Consumer: consumer,
				Streams:  []string{key, ">"},
				Count:    10,
				Block:    2 * time.Second,
			}).Result()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			for _, stream := range entries {
				for _, msg := range stream.Messages {
					data, _ := msg.Values["data"].(string)
					m := &Message{
						ID:      msg.ID,
						Subject: subject,
						Data:    []byte(data),
						Ack: func() error {
							return r.client.XAck(ctx, key, group, msg.ID).Err()
						},
					}
					handler(m)
				}
			}
		}
	}()
	return stop, nil
}

// SubscribeReliable 使用调用方提供的逻辑服务组消费。处理失败的消息保持 pending，
// 并由同组存活消费者在 MinIdle 后重新认领。
func (r *RedisStreamProvider) SubscribeReliable(
	ctx context.Context,
	subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
) (func(), error) {
	if r.client == nil {
		return nil, ErrNotConnected
	}
	if options.Group == "" || handler == nil {
		return nil, fmt.Errorf("redis-stream: reliable group and handler are required")
	}
	if options.lifecycle != nil {
		policy := options.lifecycle.Normalize()
		if err := policy.Validate(); err != nil {
			return nil, err
		}
		if policy.Subject != subject {
			return nil, fmt.Errorf("%w: reliable subject %q does not match lifecycle subject %q", ErrLifecyclePolicyInvalid, subject, policy.Subject)
		}
		declared := false
		for _, group := range policy.RequiredGroups {
			if group.Name == options.Group {
				declared = true
				break
			}
		}
		if !declared {
			return nil, fmt.Errorf("%w: subject %q group %q", ErrLifecycleRequiredGroupMismatch, subject, options.Group)
		}
		options.lifecycle = &policy
	}
	if options.Consumer == "" {
		baseName := "consumer"
		if name := strings.TrimSpace(r.clientName); name != "" {
			baseName = name
		}
		options.Consumer = fmt.Sprintf("%s-%d-%d", baseName, time.Now().UnixNano(), redisConsumerSequence.Add(1))
	}
	if options.MinIdle <= 0 {
		options.MinIdle = 30 * time.Second
	}
	if options.ClaimInterval <= 0 {
		options.ClaimInterval = options.MinIdle / 2
	}
	if options.ClaimInterval < 50*time.Millisecond {
		options.ClaimInterval = 50 * time.Millisecond
	}
	// 零值/1 保持历史整 subject 串行。只有显式 opt-in 才进入 owner 内分键调度。
	if options.KeyConcurrency <= 1 {
		options.KeyConcurrency = 1
	}
	if options.KeyConcurrency == 1 && !options.SharedKeys {
		options.Count = 1
	} else if options.Count <= 0 {
		options.Count = int64(options.KeyConcurrency * 4)
	}
	if options.Count < int64(options.KeyConcurrency) {
		options.Count = int64(options.KeyConcurrency)
	}
	if err := r.ensureReliableGroupMode(ctx, subject, options); err != nil {
		return nil, err
	}
	key := r.streamKey(subject)
	err := r.client.XGroupCreateMkStream(ctx, key, options.Group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return nil, fmt.Errorf("redis-stream: create group %s: %w", options.Group, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	subscriptionKey := subject + "|" + options.Group + "|" + options.Consumer
	metrics := &redisReliableSubscriptionMetrics{configured: int64(options.KeyConcurrency), blockingReads: options.KeyConcurrency == 1 && !options.SharedKeys, redisReliableDeliveryMetrics: &r.deliveryMetrics}
	observeHandler := func(handlerCtx context.Context, id string, run func() error) error {
		metrics.handlerCalls.Add(1)
		started := time.Now()
		_, span := otel.Tracer("github.com/digitalwayhk/core/mq").Start(handlerCtx, "redis.reliable.handler")
		span.SetAttributes(attribute.String("messaging.message.id", id),
			attribute.String("messaging.redis.stream_hash", redisLifecycleSubjectHash(key)),
			attribute.String("messaging.redis.group_hash", redisLifecycleGroupHash(options.Group)))
		defer span.End()
		defer func() { metrics.handlerNanos.Add(time.Since(started).Nanoseconds()) }()
		current := metrics.inflight.Add(1)
		for {
			peak := metrics.peak.Load()
			if current <= peak || metrics.peak.CompareAndSwap(peak, current) {
				break
			}
		}
		defer metrics.inflight.Add(-1)
		return run()
	}
	observedHandler := func(message *Message) error {
		return observeHandler(cctx, message.ID, func() error { return handler(message) })
	}
	if options.batchHandler != nil {
		original := options.batchHandler.run
		options.batchHandler = newSharedKeyBatchCallback(func(ctx context.Context, key string, messages []*Message) error {
			return observeHandler(ctx, messages[0].ID, func() error { return original(ctx, key, messages) })
		})
	}

	stop, err := r.registerRedisSubscription(subscriptionKey, cancel, metrics)
	if err != nil {
		return nil, err
	}
	go func() {
		defer r.wg.Done()
		defer stop()
		if options.KeyConcurrency > 1 || options.SharedKeys {
			r.runReliableKeyedSubscriber(cctx, key, subject, options, observedHandler, metrics)
			return
		}
		r.runReliableSubscriber(cctx, key, subject, options, observedHandler)
	}()
	return stop, nil
}

// SupportsKeyedReliableConcurrency 声明 Redis provider 实现 owner 内分键调度。
func (*RedisStreamProvider) SupportsKeyedReliableConcurrency() bool { return true }

func (r *RedisStreamProvider) ownerLockKey(subject, group string) string {
	return r.prefix + ":ordered-owner:" + group + ":" + subject
}

// ownerLeaseTTL 与 MinIdle 解耦：lease 必须覆盖单条 handler 执行时间，
// 避免 handler 慢于 MinIdle 时旧 owner 仍在处理、新 owner 已开始读新消息导致越序。
// XAutoClaim 仍用 MinIdle 认领崩溃实例的 pending；lease 更长，正常慢 handler 不会丢 owner。
func ownerLeaseTTL(options ReliableSubscribeOptions) time.Duration {
	ttl := 3 * options.MinIdle
	if ttl < 2*time.Minute {
		ttl = 2 * time.Minute
	}
	if options.MinIdle > 0 && ttl < options.MinIdle+30*time.Second {
		ttl = options.MinIdle + 30*time.Second
	}
	return ttl
}

var redisOwnerRefreshScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if not cur then
  return redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2]) and 1 or 0
end
if cur == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

var redisOwnerReleaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

var redisOwnerRenewScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

func (r *RedisStreamProvider) renewOwner(ctx context.Context, subject string, options ReliableSubscribeOptions) bool {
	n, err := redisOwnerRenewScript.Run(ctx, r.client, []string{r.reliableOwnerKey(subject, options)}, reliableOwnerToken(options), ownerLeaseTTL(options).Milliseconds()).Int()
	return err == nil && n == 1
}

// 只读 fencing：不续约、不抢占，仅判断当前锁是否仍为本 consumer。
var redisOwnerCheckScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == ARGV[1] then
  return 1
end
return 0
`)

func (r *RedisStreamProvider) tryAcquireOwner(ctx context.Context, subject string, options ReliableSubscribeOptions) bool {
	ttl := ownerLeaseTTL(options)
	ok, err := r.client.SetNX(ctx, r.ownerLockKey(subject, options.Group), options.Consumer, ttl).Result()
	return err == nil && ok
}

// refreshOwner 原子续约：仅当仍为本 consumer 时 PEXPIRE；锁不存在则尝试抢占。
func (r *RedisStreamProvider) refreshOwner(ctx context.Context, subject string, options ReliableSubscribeOptions) bool {
	lockKey := r.ownerLockKey(subject, options.Group)
	ttlMs := ownerLeaseTTL(options).Milliseconds()
	n, err := redisOwnerRefreshScript.Run(ctx, r.client, []string{lockKey}, options.Consumer, ttlMs).Int()
	if err != nil {
		return false
	}
	return n == 1
}

func (r *RedisStreamProvider) releaseOwner(ctx context.Context, subject string, options ReliableSubscribeOptions) {
	lockKey := r.ownerLockKey(subject, options.Group)
	_ = redisOwnerReleaseScript.Run(ctx, r.client, []string{lockKey}, options.Consumer).Err()
}

var redisOutboxLeaderScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if not cur then
  redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2])
  return 1
end
if cur == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// TryHoldOutboxLeader 尝试持有指定服务 Outbox 的单活发布租约；锁空即抢占，同持有人续租，异持有人让出。
func (r *RedisStreamProvider) TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error) {
	if r == nil || r.client == nil {
		return false, ErrNotConnected
	}
	if service == "" || holder == "" || ttl <= 0 {
		return false, errors.New("mq: invalid outbox leader arguments")
	}
	key := r.prefix + ":outbox-leader:" + service
	n, err := redisOutboxLeaderScript.Run(ctx, r.client, []string{key}, holder, ttl.Milliseconds()).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// stillOwner 只读 fencing：已丢 owner 则不得 ACK。不续约、不抢占，避免与 refresh 语义混淆。
func (r *RedisStreamProvider) stillOwner(ctx context.Context, subject string, options ReliableSubscribeOptions) bool {
	lockKey := r.ownerLockKey(subject, options.Group)
	n, err := redisOwnerCheckScript.Run(ctx, r.client, []string{lockKey}, options.Consumer).Int()
	if err != nil {
		return false
	}
	return n == 1
}

func (r *RedisStreamProvider) runReliableSubscriber(
	ctx context.Context,
	key, subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
) {
	if strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_SERIAL")) == "1" {
		r.runReliableSubscriberLegacy(ctx, key, subject, options, handler)
		return
	}
	defer r.releaseOwner(context.Background(), subject, options)
	ticker := time.NewTicker(options.ClaimInterval)
	defer ticker.Stop()

	leaseTTL := ownerLeaseTTL(options)
	refreshInterval := leaseTTL / 10
	if refreshInterval < 50*time.Millisecond {
		refreshInterval = 50 * time.Millisecond
	}
	if refreshInterval > 5*time.Second {
		refreshInterval = 5 * time.Second
	}
	blockTimeout := leaseTTL / 4
	if blockTimeout < 200*time.Millisecond {
		blockTimeout = 200 * time.Millisecond
	}
	if blockTimeout > 1500*time.Millisecond {
		blockTimeout = 1500 * time.Millisecond
	}

	wasOwner := false
	needsOwnDrain := false
	needsTakeoverReclaim := false
	needsPeriodicReclaim := false
	var lastRefresh time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if wasOwner {
				needsPeriodicReclaim = true
			}
		default:
		}

		if !wasOwner || time.Since(lastRefresh) >= refreshInterval || needsTakeoverReclaim || needsPeriodicReclaim {
			if !r.refreshOwner(ctx, subject, options) {
				wasOwner = false
				select {
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
				continue
			}
			lastRefresh = time.Now()
			if !wasOwner {
				wasOwner = true
				needsOwnDrain = true
				needsTakeoverReclaim = true
				needsPeriodicReclaim = false
			}
		}

		if needsPeriodicReclaim {
			if delay := r.reclaimPending(ctx, key, subject, options, handler, options.MinIdle); delay > 0 {
				if !r.stillOwner(ctx, subject, options) {
					wasOwner = false
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				continue
			}
			needsPeriodicReclaim = false
		}

		if needsOwnDrain {
			if delay := r.processOwnPending(ctx, key, subject, options, handler); delay > 0 {
				if !r.stillOwner(ctx, subject, options) {
					wasOwner = false
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				continue
			}
			needsOwnDrain = false
		}

		if needsTakeoverReclaim {
			if !r.stillOwner(ctx, subject, options) {
				wasOwner = false
				continue
			}
			// 接管后必须先回收其他 consumer 的 pending（MinIdle=0），再读新消息，
			// 避免 failover 时 > 越过旧 owner 未 ACK 的消息导致越序。
			if delay := r.reclaimPending(ctx, key, subject, options, handler, 0); delay > 0 {
				if !r.stillOwner(ctx, subject, options) {
					wasOwner = false
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				continue
			}
			needsTakeoverReclaim = false
			if !r.stillOwner(ctx, subject, options) {
				wasOwner = false
				continue
			}
		}

		readCount, allowed := r.redisReliableReadCount(ctx, key, options, 1)
		if !allowed {
			select {
			case <-ctx.Done():
				return
			case <-time.After(options.ClaimInterval):
			}
			continue
		}
		readStarted := time.Now()
		entries, err := r.blockingClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: options.Group, Consumer: options.Consumer,
			Streams: []string{key, ">"}, Count: readCount, Block: blockTimeout,
		}).Result()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		readAt := time.Now()
		for _, stream := range entries {
			observeRedisKeyedRead(ctx, readStarted, readAt, "new", key, options.Group, stream.Messages)
			for _, item := range stream.Messages {
				r.deliveryMetrics.newRead.Add(1)
				r.deliveryMetrics.publishToReadNanos.Add(redisMessageAge(item.ID, readAt).Nanoseconds())
			}
			if delay := r.handleReliableMessages(ctx, key, subject, options, stream.Messages, handler); delay > 0 {
				if !r.stillOwner(ctx, subject, options) {
					wasOwner = false
					break
				}
				needsOwnDrain = true
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
		}
	}
}

func (r *RedisStreamProvider) runReliableSubscriberLegacy(
	ctx context.Context,
	key, subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
) {
	defer r.releaseOwner(context.Background(), subject, options)
	ticker := time.NewTicker(options.ClaimInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if r.refreshOwner(ctx, subject, options) {
				// 周期认领：MinIdle 控制，避免抢仍活跃的 in-flight。
				if delay := r.reclaimPending(ctx, key, subject, options, handler, options.MinIdle); delay > 0 {
					continue
				}
			}
		default:
		}
		if !r.refreshOwner(ctx, subject, options) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		// 1) 先排空本 consumer 的 pending。
		if delay := r.processOwnPending(ctx, key, subject, options, handler); delay > 0 {
			// 仅失败时 backoff；成功排空 pending 不睡，避免 N×50ms 延迟税。
			if !r.stillOwner(ctx, subject, options) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		// 2) 仅仍为 owner 时 reclaim：防止 displaced owner 用 MinIdle=0 窃取新 owner 的 pending。
		if !r.stillOwner(ctx, subject, options) {
			continue
		}
		// 3) 接管后必须先回收其他 consumer 的 pending（MinIdle=0），再读新消息，
		//    避免 failover 时 > 越过旧 owner 未 ACK 的消息导致越序。
		if delay := r.reclaimPending(ctx, key, subject, options, handler, 0); delay > 0 {
			if !r.stillOwner(ctx, subject, options) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		// 4) 读新消息前再次确认 owner。
		if !r.stillOwner(ctx, subject, options) {
			continue
		}
		readCount, allowed := r.redisReliableReadCount(ctx, key, options, 1)
		if !allowed {
			select {
			case <-ctx.Done():
				return
			case <-time.After(options.ClaimInterval):
			}
			continue
		}
		readStarted := time.Now()
		entries, err := r.blockingClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: options.Group, Consumer: options.Consumer,
			Streams: []string{key, ">"}, Count: readCount, Block: 200 * time.Millisecond,
		}).Result()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		readAt := time.Now()
		for _, stream := range entries {
			observeRedisKeyedRead(ctx, readStarted, readAt, "new", key, options.Group, stream.Messages)
			for _, item := range stream.Messages {
				r.deliveryMetrics.newRead.Add(1)
				r.deliveryMetrics.publishToReadNanos.Add(redisMessageAge(item.ID, readAt).Nanoseconds())
			}
			if delay := r.handleReliableMessages(ctx, key, subject, options, stream.Messages, handler); delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
		}
	}
}

func (*RedisStreamProvider) ComponentName() string { return "mq" }

func (r *RedisStreamProvider) RuntimeMetricSnapshot(context.Context) observability.RuntimeComponentSnapshot {
	if r == nil {
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	r.mu.Lock()
	if r.closed || r.client == nil {
		r.mu.Unlock()
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	blockingSubscriptions := len(r.subs) - len(r.reliableMetrics)
	metrics := make([]*redisReliableSubscriptionMetrics, 0, len(r.reliableMetrics))
	for _, item := range r.reliableMetrics {
		metrics = append(metrics, item)
		if item.blockingReads {
			blockingSubscriptions++
		}
	}
	r.mu.Unlock()
	gauges := map[string]float64{
		"key_concurrency": 0, "handler_inflight": 0, "handler_peak": 0,
		"redis_blocking_subscriptions": float64(blockingSubscriptions),
		"active_keys":                  0, "blocked_keys": 0, "pending_keys": 0,
		"prefetch_capacity": 0, "prefetched_messages": 0, "queued_work": 0,
	}
	counters := r.lifecycleMetrics.snapshot()
	counters["ownership_unregistered_observations_total"] = float64(r.deliveryMetrics.unregistered.Load())
	counters["ownership_directory_read_deferred_total"] = float64(r.deliveryMetrics.dynamicBackpressure.Load())
	counters["ownership_registration_total"] = float64(r.ownershipRegistered.Load())
	counters["ownership_registration_failures_total"] = float64(r.ownershipRegistrationFailures.Load())
	counters["ownership_registration_capacity_total"] = float64(r.ownershipRegistrationCapacity.Load())
	redisPoolMetrics("command", r.client, gauges, counters)
	redisPoolMetrics("blocking", r.blockingClient, gauges, counters)
	for _, item := range metrics {
		gauges["key_concurrency"] += float64(item.configured)
		gauges["handler_inflight"] += float64(item.inflight.Load())
		gauges["handler_peak"] += float64(item.peak.Load())
		gauges["active_keys"] += float64(item.activeKeys.Load())
		gauges["blocked_keys"] += float64(item.blockedKeys.Load())
		gauges["pending_keys"] += float64(item.pendingKeys.Load())
		gauges["prefetch_capacity"] += float64(item.prefetchCapacity.Load())
		gauges["prefetched_messages"] += float64(item.prefetched.Load())
		gauges["queued_work"] += float64(item.queuedWork.Load())
	}
	counters["reliable_new_read_total"] = float64(r.deliveryMetrics.newRead.Load())
	counters["reliable_reclaim_read_total"] = float64(r.deliveryMetrics.reclaimRead.Load())
	counters["reliable_publish_to_read_seconds_total"] = float64(r.deliveryMetrics.publishToReadNanos.Load()) / float64(time.Second)
	counters["reliable_schedule_wait_seconds_total"] = float64(r.deliveryMetrics.scheduleWaitNanos.Load()) / float64(time.Second)
	counters["reliable_handler_seconds_total"] = float64(r.deliveryMetrics.handlerNanos.Load()) / float64(time.Second)
	counters["reliable_pel_wait_seconds_total"] = float64(r.deliveryMetrics.pelWaitNanos.Load()) / float64(time.Second)
	counters["reliable_pel_wait_samples_total"] = float64(r.deliveryMetrics.pelWaitSamples.Load())
	counters["reliable_scheduled_total"] = float64(r.deliveryMetrics.scheduled.Load())
	counters["reliable_handler_calls_total"] = float64(r.deliveryMetrics.handlerCalls.Load())
	gauges["shared_key_batch_peak_size"] = float64(r.deliveryMetrics.batchPeak.Load())
	counters["shared_key_batch_calls_total"] = float64(r.deliveryMetrics.batchCalls.Load())
	counters["shared_key_batch_messages_total"] = float64(r.deliveryMetrics.batchMessages.Load())
	counters["shared_key_batch_acked_messages_total"] = float64(r.deliveryMetrics.batchAcked.Load())
	counters["shared_key_batch_failures_total"] = float64(r.deliveryMetrics.batchFailed.Load())
	gauges["shared_key_leases"] = float64(r.deliveryMetrics.sharedLeases.Load())
	counters["shared_key_acquired_total"] = float64(r.deliveryMetrics.sharedAcquired.Load())
	counters["shared_key_contended_total"] = float64(r.deliveryMetrics.sharedContended.Load())
	counters["shared_key_owner_lost_total"] = float64(r.deliveryMetrics.sharedOwnerLost.Load())
	counters["reliable_ack_total"] = float64(r.deliveryMetrics.ackSucceeded.Load())
	counters["reliable_ack_fail_total"] = float64(r.deliveryMetrics.ackFailed.Load())
	counters["reliable_ack_seconds_total"] = float64(r.deliveryMetrics.ackNanos.Load()) / float64(time.Second)
	return observability.RuntimeComponentSnapshot{
		Component: "mq", State: "ok", Gauges: gauges, Counters: counters,
	}
}

type reliableKeyedBatchTails struct {
	ids  []string
	data [][]byte
}

func (r *RedisStreamProvider) reliableKeyedWorks(
	ctx context.Context,
	streamKey, subject string,
	options ReliableSubscribeOptions,
	messages []redis.XMessage,
	handler func(*Message) error,
) []reliableKeyedWork {
	return r.reliableKeyedWorksWithBatch(ctx, streamKey, subject, options, messages, nil, handler)
}

func (r *RedisStreamProvider) reliableKeyedWorksWithBatch(
	ctx context.Context,
	streamKey, subject string,
	options ReliableSubscribeOptions,
	messages []redis.XMessage,
	tailsByKey map[string]*reliableKeyedBatchTails,
	handler func(*Message) error,
) []reliableKeyedWork {
	works := make([]reliableKeyedWork, 0, len(messages))
	for _, item := range messages {
		item := item
		itemOpts := options
		orderingKey := string(redisMessageData(item.Values["ordering_key"]))
		workKey := orderingKey
		if workKey == "" {
			workKey = "__missing_ordering_key__"
		}
		var tailIDs []string
		if itemOpts.batchLimit > 0 && itemOpts.SharedKeys {
			plan := &reliableKeyedBatchPlan{known: true}
			if tails := tailsByKey[orderingKey]; tails != nil && len(tails.ids) > 0 {
				tailIDs = tails.ids
				plan.tailIDs = tails.ids
				plan.tailData = tails.data
			}
			itemOpts.batchPlan = plan
		}
		works = append(works, reliableKeyedWork{
			key:     workKey,
			id:      item.ID,
			tailIDs: tailIDs,
			run: func() error {
				if orderingKey == "" {
					return ErrOrderingKeyRequired
				}
				if itemOpts.SharedKeys {
					return r.processSharedReliableMessage(ctx, streamKey, subject, itemOpts, item, handler)
				}
				return r.processReliableMessage(ctx, streamKey, subject, itemOpts, item, handler)
			},
		})
	}
	return works
}

func (r *RedisStreamProvider) logReliableKeyedFailure(subject string, failure reliableKeyedFailure) {
	if errors.Is(failure.err, errSharedKeyBusy) {
		return
	}
	logx.Errorw("mq_redis_reliable_keyed_handler_failed",
		logx.Field("subject", subject),
		logx.Field("failure_class", "handler_or_delivery_failed"),
	)
}

// processOwnPending 处理当前 consumer 的 PEL。返回正数表示失败后的下一次重试等待。
func (r *RedisStreamProvider) processOwnPending(
	ctx context.Context,
	key, subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
) time.Duration {
	// 连续排空 pending；每条成功后在 handle 内 refreshOwner 续约，避免长 drain 丢 lease。
	for {
		entries, err := r.client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: options.Group, Consumer: options.Consumer,
			Streams: []string{key, "0"}, Count: 1, Block: 0,
		}).Result()
		if err != nil || len(entries) == 0 {
			return 0
		}
		has := false
		for _, stream := range entries {
			if len(stream.Messages) == 0 {
				continue
			}
			has = true
			if delay := r.handleReliableMessages(ctx, key, subject, options, stream.Messages, handler); delay > 0 {
				return delay
			}
		}
		if !has {
			return 0
		}
	}
}

// reclaimPending 认领其他 consumer 的 pending。
// minIdle=0：接管后立即回收，防止 > 越过旧 owner 未 ACK 消息；
// minIdle=options.MinIdle：周期回收，给崩溃实例一点宽限。
// 返回正数表示处理失败后的下一次重试等待。
func (r *RedisStreamProvider) reclaimPending(
	ctx context.Context,
	key, subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
	minIdle time.Duration,
) time.Duration {
	start := "0-0"
	for {
		// 长 reclaim 期间保持 lease，避免被 standby 抢占后仍继续 XAutoClaim。
		if !r.refreshOwner(ctx, subject, options) {
			return 50 * time.Millisecond
		}
		messages, next, err := r.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream: key, Group: options.Group, Consumer: options.Consumer,
			MinIdle: minIdle, Start: start, Count: 1,
		}).Result()
		if err != nil || len(messages) == 0 {
			return 0
		}
		if delay := r.handleReliableMessages(ctx, key, subject, options, messages, handler); delay > 0 {
			return delay
		}
		if next == "0-0" || next == start {
			return 0
		}
		start = next
	}
}

// handleReliableMessages 按序处理；任一条失败则停止后续（失败屏障），并返回重试等待。
// handler 成功后：refreshOwner 续约并 fencing；已丢 owner 则不 ACK，留给新 owner 重投。
func (r *RedisStreamProvider) handleReliableMessages(
	ctx context.Context,
	key, subject string,
	options ReliableSubscribeOptions,
	messages []redis.XMessage,
	handler func(*Message) error,
) time.Duration {
	for _, item := range messages {
		if err := r.processReliableMessage(ctx, key, subject, options, item, handler); err != nil {
			logx.Errorw("mq_redis_reliable_handler_failed",
				logx.Field("subject", subject),
				logx.Field("failure_class", "handler_or_delivery_failed"),
			)
			return redisReliableRetryDelay(err)
		}
	}
	return 0
}

func redisMessageData(value interface{}) []byte {
	switch typed := value.(type) {
	case string:
		return []byte(typed)
	case []byte:
		return append([]byte(nil), typed...)
	default:
		return []byte(fmt.Sprint(typed))
	}
}

// Health verifies the Redis connection is alive.
func (r *RedisStreamProvider) Health(ctx context.Context) error {
	if r.client == nil {
		return ErrNotConnected
	}
	return r.client.Ping(ctx).Err()
}

func (r *RedisStreamProvider) streamKey(subject string) string {
	return r.prefix + ":" + subject
}
