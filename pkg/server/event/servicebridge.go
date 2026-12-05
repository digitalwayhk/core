package event

import (
	"context"
	"errors"
	"hash/fnv"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrExternalProviderUnavailable       = errors.New("event external provider unavailable")
	ErrServiceEventBridgeClosed          = errors.New("service event bridge closed")
	ErrInvalidPublishRequest             = errors.New("invalid event publish request")
	ErrControlQueueTimeout               = errors.New("service event bridge control queue timeout")
	ErrOrderedReliableUnsupported        = errors.New("event ordered reliable unsupported")
	ErrKeyedReliableSubscribeUnsupported = errors.New("event keyed reliable subscribe unsupported")
	ErrBrokerOnlyReliableUnsupported     = errors.New("event broker-only reliable ingress unsupported")
	ErrSharedKeyReliableUnsupported      = errors.New("event shared key reliable subscribe unsupported")
)

// orderedReliableEnsurer 由外部适配器（如 MQBridge）实现，用于启动 fail-closed 检查。
type orderedReliableEnsurer interface {
	EnsureOrderedReliable() error
	RequiresOrderedReliable() bool
}

const defaultControlEnqueueTimeout = 5 * time.Second

type DeliveryClass uint8

const (
	ObserverDelivery DeliveryClass = iota
	ControlDelivery
)

type PublishRequest struct {
	Class     DeliveryClass
	External  bool
	Subject   string
	Envelope  *Envelope
	BuildData func() ([]byte, error)
}

type ExternalPublisher interface {
	Publish(ctx context.Context, subject string, env *Envelope) error
}

// BatchExternalPublisher 是 ExternalPublisher 的可选批量外发扩展。
// 按 requests 位置返回等长错误切片，未实现时由 ServiceEventBridge 回退逐条 Publish。
type BatchExternalPublisher interface {
	PublishBatch(ctx context.Context, requests []PublishRequest) []error
}

// AtomicKeyedBatchExternalPublisher 声明外部批量发布器在 PublishBatch 内对同 ShardKey 提供原生原子有序屏障。
type AtomicKeyedBatchExternalPublisher interface {
	BatchExternalPublisher
	SupportsAtomicKeyedBatch() bool
}

// OutboxLeaderElector 是可选扩展：在 CORE_OUTBOX_SINGLE_ACTIVE 启用时由外部适配层协调单活 Outbox 租约。
type OutboxLeaderElector interface {
	TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error)
}

type ExternalSubscriber interface {
	Subscribe(ctx context.Context, subject string) (func(), error)
}

// ReliableExternalSubscriber 只在控制事件需要成功后确认时使用。
// subscriberID 是稳定的逻辑服务名，同服务的多个实例共享一个消费组。
type ReliableExternalSubscriber interface {
	SubscribeReliable(ctx context.Context, subject, subscriberID string) (func(), error)
}

// BrokerOnlyReliableExternalSubscriber 显式声明可靠入站使用Core独立分发入口；旧适配器不能静默接受BrokerOnly。
type BrokerOnlyReliableExternalSubscriber interface {
	ReliableExternalSubscriber
	EnsureBrokerOnlyReliable(context.Context, *Stream) error
}

// ReliableExternalSubscribeOptions 是可靠订阅的加性运行时选项。
// 未启用 SharedKeys 时，KeyConcurrency 零值和 1 保持整 subject 串行。
type ReliableExternalSubscribeOptions struct {
	KeyConcurrency int
	SharedKeys     bool
	Prefetch       int64
}

// SharedKeyReliableExternalSubscriber 显式验证跨实例合同，不能只接受选项后忽略。
type SharedKeyReliableExternalSubscriber interface {
	KeyedReliableExternalSubscriber
	EnsureSharedKeyReliable() error
}

// KeyedReliableExternalSubscriber 是不同 ordering key 并行消费的可选能力。
// 调用方显式要求 KeyConcurrency>1 时，缺少该能力必须 fail-closed。
type KeyedReliableExternalSubscriber interface {
	ReliableExternalSubscriber
	SubscribeReliableWithOptions(
		ctx context.Context,
		subject, subscriberID string,
		options ReliableExternalSubscribeOptions,
	) (func(), error)
}

type ServiceEventBridgeOptions struct {
	ObserverQueueSize     int
	ControlQueueSize      int
	ControlShards         int
	ControlEnqueueTimeout time.Duration
	SubscriberID          string
	// InstanceSubscriberID 是按部署副本端点生成的稳定 consumer group。
	// 仅 Subscription.Broadcast 使用，容器重启后必须保持不变。
	InstanceSubscriberID             string
	RequireOrderedReliableByShardKey bool
}

type controlEvent struct {
	ctx     context.Context
	request PublishRequest
	result  chan error
}

// ServiceEventBridge 是 ServiceContext 独占的事件运行时。观察事件允许在有界队列满时
// 丢弃；控制事件按 ShardKey 串行处理，并把本地或外发错误同步返回给调用方。
type ServiceEventBridge struct {
	stream *Stream

	observerQueue  chan PublishRequest
	controlQueues  []chan controlEvent
	controlTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// handlerMu 保护入站工作准入与Close的Wait，不在应用执行期间持有。
	handlerMu sync.RWMutex
	closed    atomic.Bool
	once      sync.Once

	externalMu              sync.RWMutex
	external                ExternalPublisher
	subscriber              ExternalSubscriber
	reliableSubscriber      ReliableExternalSubscriber
	keyedReliableSubscriber KeyedReliableExternalSubscriber
	externalSubMu           sync.Mutex
	externalSubscriptions   map[string]*externalSubscriptionRef
	outboxMu                sync.Mutex
	outbox                  *outboxPublisher
	subscriberID            string
	instanceSubscriberID    string
	// wantOrderedReliable 来自构造选项或显式 Require，表示意图；真正开启门禁必须 Ensure 成功。
	wantOrderedReliable bool
	// requireOrderedReliable 仅在 EnsureOrderedReliable 成功后置位。
	requireOrderedReliable atomic.Bool
	// orderedReliableEnsureErr 记录最近一次 Ensure 失败，避免 option 路径静默降级。
	// 存 *errorBox；nil box 表示尚无失败记录。
	orderedReliableEnsureErr atomic.Value
	dropped                  atomic.Uint64
	controlQueueTimeouts     atomic.Uint64
	publishFailures          atomic.Uint64
}

type errorBox struct{ err error }

func NewServiceEventBridge(stream *Stream, options ServiceEventBridgeOptions) *ServiceEventBridge {
	if stream == nil {
		stream = NewStream()
	}
	if options.ObserverQueueSize <= 0 {
		options.ObserverQueueSize = 256
	}
	if options.ControlQueueSize <= 0 {
		options.ControlQueueSize = 256
	}
	if options.ControlShards <= 0 {
		shards := 8
		if raw := strings.TrimSpace(os.Getenv("CORE_EVENT_CONTROL_SHARDS")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 && parsed <= 128 {
				shards = parsed
			}
		}
		options.ControlShards = shards
	}
	if options.ControlEnqueueTimeout <= 0 {
		options.ControlEnqueueTimeout = defaultControlEnqueueTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &ServiceEventBridge{
		stream:               stream,
		observerQueue:        make(chan PublishRequest, options.ObserverQueueSize),
		controlQueues:        make([]chan controlEvent, options.ControlShards),
		controlTimeout:       options.ControlEnqueueTimeout,
		subscriberID:         options.SubscriberID,
		instanceSubscriberID: options.InstanceSubscriberID,
		wantOrderedReliable:  options.RequireOrderedReliableByShardKey,
		ctx:                  ctx,
		cancel:               cancel,
	}
	b.wg.Add(1)
	go b.runObserver()
	for i := range b.controlQueues {
		b.controlQueues[i] = make(chan controlEvent, options.ControlQueueSize)
		b.wg.Add(1)
		go b.runControl(b.controlQueues[i])
	}
	return b
}

func (b *ServiceEventBridge) Stream() *Stream {
	if b == nil {
		return nil
	}
	return b.stream
}

func (b *ServiceEventBridge) SetExternalPublisher(publisher ExternalPublisher) {
	if b == nil {
		return
	}
	b.externalMu.Lock()
	b.external = publisher
	b.subscriber, _ = publisher.(ExternalSubscriber)
	b.reliableSubscriber, _ = publisher.(ReliableExternalSubscriber)
	b.keyedReliableSubscriber, _ = publisher.(KeyedReliableExternalSubscriber)
	want := b.wantOrderedReliable
	b.externalMu.Unlock()
	// 构造时声明了 requirement：装配后立即 Ensure；失败暂存错误，外发路径 fail closed（禁止静默降级）。
	if want && publisher != nil {
		_ = b.ensureOrderedReliableOn(publisher)
	}
}

// RequireOrderedReliableByShardKey 声明本服务控制事件需要 ordered-reliable 能力。
// provider 不具备能力、未装配外部适配器时 fail closed；成功后开启空 ShardKey 发布门禁。
func (b *ServiceEventBridge) RequireOrderedReliableByShardKey() error {
	if b == nil || b.closed.Load() {
		return ErrServiceEventBridgeClosed
	}
	b.externalMu.Lock()
	b.wantOrderedReliable = true
	publisher := b.external
	b.externalMu.Unlock()
	if publisher == nil {
		err := ErrExternalProviderUnavailable
		b.storeOrderedReliableEnsureErr(err)
		return err
	}
	return b.ensureOrderedReliableOn(publisher)
}

func (b *ServiceEventBridge) storeOrderedReliableEnsureErr(err error) {
	b.orderedReliableEnsureErr.Store(errorBox{err: err})
}

func (b *ServiceEventBridge) loadOrderedReliableEnsureErr() error {
	v := b.orderedReliableEnsureErr.Load()
	if v == nil {
		return nil
	}
	box, ok := v.(errorBox)
	if !ok {
		return nil
	}
	return box.err
}

func (b *ServiceEventBridge) ensureOrderedReliableOn(publisher ExternalPublisher) error {
	ensurer, ok := publisher.(orderedReliableEnsurer)
	if !ok {
		b.requireOrderedReliable.Store(false)
		err := ErrOrderedReliableUnsupported
		b.storeOrderedReliableEnsureErr(err)
		return err
	}
	if err := ensurer.EnsureOrderedReliable(); err != nil {
		b.requireOrderedReliable.Store(false)
		b.storeOrderedReliableEnsureErr(err)
		return err
	}
	b.requireOrderedReliable.Store(true)
	b.storeOrderedReliableEnsureErr(nil)
	return nil
}

// RequiresOrderedReliable 报告是否已成功开启 ordered-reliable 发布门禁。
func (b *ServiceEventBridge) RequiresOrderedReliable() bool {
	if b == nil {
		return false
	}
	if b.requireOrderedReliable.Load() {
		return true
	}
	b.externalMu.RLock()
	publisher := b.external
	b.externalMu.RUnlock()
	if ensurer, ok := publisher.(orderedReliableEnsurer); ok {
		return ensurer.RequiresOrderedReliable()
	}
	return false
}

// orderedReliableRequiredButUnavailable 为 true 时：已声明 requirement 但 Ensure 未成功，外发必须 fail closed。
func (b *ServiceEventBridge) orderedReliableRequiredButUnavailable() error {
	if b == nil {
		return nil
	}
	if b.requireOrderedReliable.Load() {
		return nil
	}
	b.externalMu.RLock()
	want := b.wantOrderedReliable
	b.externalMu.RUnlock()
	if !want {
		return nil
	}
	if err := b.loadOrderedReliableEnsureErr(); err != nil {
		return err
	}
	return ErrOrderedReliableUnsupported
}

func (b *ServiceEventBridge) HasExternalPublisher() bool {
	if b == nil {
		return false
	}
	return b.externalPublisher() != nil
}

func (b *ServiceEventBridge) Subscribe(eventType string, handler Handler) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	return b.stream.Subscribe(eventType, handler)
}

// SubscribeControl 注册控制事件处理器。处理器错误会沿可靠外部订阅链返回，
// 使消息保留在 pending 中等待重试，而不是提前确认。
func (b *ServiceEventBridge) SubscribeControl(eventType string, handler ControlHandler) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	return b.stream.SubscribeControl(eventType, handler)
}

// SubscribeEvent 注册统一业务事件订阅。Subject 负责接入外部通道，EventType 是可选过滤条件。
func (b *ServiceEventBridge) SubscribeEvent(sub Subscription) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	if err := validateSubscription(sub); err != nil {
		return nil, err
	}
	if sub.BrokerOnly {
		b.externalMu.RLock()
		adapter, ok := b.external.(BrokerOnlyReliableExternalSubscriber)
		b.externalMu.RUnlock()
		if !ok {
			return nil, ErrBrokerOnlyReliableUnsupported
		}
		if !b.canSubscribeExternal(true) {
			return nil, ErrExternalProviderUnavailable
		}
		if err := adapter.EnsureBrokerOnlyReliable(b.ctx, b.stream); err != nil {
			return nil, err
		}
	}
	if sub.SharedKeys && !b.canSubscribeExternal(true) {
		return nil, ErrSharedKeyReliableUnsupported
	}
	match := func(env *Envelope) bool {
		if env == nil {
			return false
		}
		if sub.Subject != "" && env.Subject != sub.Subject {
			return false
		}
		if sub.EventType != "" && env.Type != sub.EventType {
			return false
		}
		return true
	}
	var localCancel func()
	var err error
	subCtx, stopContext := context.WithCancel(b.ctx)
	if sub.Reliable {
		handler := func(ctx context.Context, env *Envelope) error {
			if !match(env) {
				return nil
			}
			b.handlerMu.RLock()
			if b.closed.Load() {
				b.handlerMu.RUnlock()
				return ErrServiceEventBridgeClosed
			}
			b.wg.Add(1)
			b.handlerMu.RUnlock()
			defer b.wg.Done()
			work, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(subCtx, cancel)
			defer stop()
			if subCtx.Err() != nil {
				return subCtx.Err()
			}
			if err := work.Err(); err != nil {
				return err
			}
			err := sub.Handler(work, env)
			if subCtx.Err() != nil {
				return errors.Join(err, subCtx.Err())
			}
			return errors.Join(err, work.Err())
		}
		group := b.subscriberID
		if sub.Broadcast {
			group = b.instanceSubscriberID
		}
		localCancel, err = b.stream.subscribeControl(sub.EventType, sub.EventType == "", sub.BrokerOnly, sub.Subject, group, handler)
	} else {
		handler := func(env *Envelope) {
			if match(env) {
				_ = sub.Handler(context.Background(), env)
			}
		}
		if sub.EventType == "" {
			localCancel, err = b.stream.SubscribeAny(handler)
		} else {
			localCancel, err = b.stream.Subscribe(sub.EventType, handler)
		}
	}
	if err != nil {
		stopContext()
		return nil, err
	}
	var externalCancel func()
	if sub.Subject != "" && b.canSubscribeExternal(sub.Reliable) {
		externalCancel, err = b.subscribeExternalRef(
			b.ctx, sub.Reliable, sub.Broadcast, sub.Subject, sub.KeyConcurrency, sub.SharedKeys, sub.Prefetch,
		)
		if err != nil {
			stopContext()
			if localCancel != nil {
				localCancel()
			}
			return nil, err
		}
	}
	if b.closed.Load() {
		stopContext()
		combineCancels(externalCancel, localCancel)()
		return nil, ErrServiceEventBridgeClosed
	}
	return combineCancels(externalCancel, localCancel, stopContext), nil
}

func (b *ServiceEventBridge) canSubscribeExternal(reliable bool) bool {
	b.externalMu.RLock()
	defer b.externalMu.RUnlock()
	if reliable {
		return b.reliableSubscriber != nil && b.subscriberID != ""
	}
	return b.subscriber != nil
}

// SubscribeExternal 将指定主题交给已装配的外部事件适配器订阅。控制事件依赖
// 此订阅建立跨节点失效通道；未装配外部适配器时必须明确失败。
func (b *ServiceEventBridge) SubscribeExternal(ctx context.Context, subject string) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	b.externalMu.RLock()
	subscriber := b.subscriber
	b.externalMu.RUnlock()
	if subscriber == nil {
		return nil, ErrExternalProviderUnavailable
	}
	return subscriber.Subscribe(ctx, subject)
}

// SubscribeExternalControl 建立需要成功处理后才 ACK 的跨服务控制事件订阅。
func (b *ServiceEventBridge) SubscribeExternalControl(ctx context.Context, subject string) (func(), error) {
	return b.subscribeExternalControlWithOptions(ctx, subject, ReliableExternalSubscribeOptions{}, "")
}

func (b *ServiceEventBridge) subscribeExternalControlWithOptions(
	ctx context.Context,
	subject string,
	options ReliableExternalSubscribeOptions,
	subscriberIDOverride string,
) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	b.externalMu.RLock()
	subscriber := b.reliableSubscriber
	keyedSubscriber := b.keyedReliableSubscriber
	subscriberID := b.subscriberID
	b.externalMu.RUnlock()
	if subscriberIDOverride != "" {
		subscriberID = subscriberIDOverride
	}
	if subscriberID == "" {
		return nil, ErrExternalProviderUnavailable
	}
	if options.SharedKeys {
		shared, ok := subscriber.(SharedKeyReliableExternalSubscriber)
		if !ok {
			return nil, ErrSharedKeyReliableUnsupported
		}
		if err := shared.EnsureSharedKeyReliable(); err != nil {
			return nil, err
		}
		return shared.SubscribeReliableWithOptions(ctx, subject, subscriberID, options)
	}
	if options.KeyConcurrency > 1 {
		if keyedSubscriber == nil {
			return nil, ErrKeyedReliableSubscribeUnsupported
		}
		return keyedSubscriber.SubscribeReliableWithOptions(ctx, subject, subscriberID, options)
	}
	if subscriber == nil {
		return nil, ErrExternalProviderUnavailable
	}
	return subscriber.SubscribeReliable(ctx, subject, subscriberID)
}

func (b *ServiceEventBridge) Publish(ctx context.Context, request PublishRequest) error {
	if b == nil || b.closed.Load() {
		return ErrServiceEventBridgeClosed
	}
	if request.Envelope == nil || request.Envelope.Type == "" {
		return ErrInvalidPublishRequest
	}
	if request.External && b.externalPublisher() == nil {
		return ErrExternalProviderUnavailable
	}
	// 已声明 requirement 但 Ensure 失败：禁止静默降级为无序/伪 key。
	if request.External {
		if err := b.orderedReliableRequiredButUnavailable(); err != nil {
			return err
		}
	}
	if request.External && b.RequiresOrderedReliable() && request.Envelope.ShardKey == "" {
		return ErrOrderingKeyRequired
	}
	if request.Class == ObserverDelivery {
		if !request.External && b.stream.SubscriberCount(request.Envelope.Type) == 0 {
			return nil
		}
		select {
		case b.observerQueue <- request:
		default:
			b.dropped.Add(1)
		}
		return nil
	}
	if request.Class != ControlDelivery {
		return ErrInvalidPublishRequest
	}

	job := controlEvent{ctx: ctx, request: request, result: make(chan error, 1)}
	queue := b.controlQueues[b.controlShard(request.Envelope)]
	select {
	case queue <- job:
		return b.waitControlResult(ctx, job)
	default:
	}

	timer := time.NewTimer(b.controlTimeout)
	defer timer.Stop()
	select {
	case queue <- job:
		return b.waitControlResult(ctx, job)
	case <-timer.C:
		b.controlQueueTimeouts.Add(1)
		return ErrControlQueueTimeout
	case <-ctx.Done():
		return ctx.Err()
	case <-b.ctx.Done():
		return ErrServiceEventBridgeClosed
	}
}

// UseOutbox 启用当前服务的可靠 Outbox 发布器。
func (b *ServiceEventBridge) UseOutbox(options OutboxOptions) error {
	publisher, err := newOutboxPublisher(b, options)
	if err != nil {
		return err
	}
	b.outboxMu.Lock()
	old := b.outbox
	b.outbox = publisher
	b.outboxMu.Unlock()
	if old != nil {
		old.close()
	}
	return nil
}

// NotifyOutbox 唤醒 Outbox 发布器尽快扫描本服务待发布事件。
func (b *ServiceEventBridge) NotifyOutbox() {
	if b == nil {
		return
	}
	b.outboxMu.Lock()
	publisher := b.outbox
	b.outboxMu.Unlock()
	if publisher != nil {
		publisher.notifyNow()
	}
}

func (b *ServiceEventBridge) waitControlResult(ctx context.Context, job controlEvent) error {
	select {
	case err := <-job.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-b.ctx.Done():
		return ErrServiceEventBridgeClosed
	}
}

func (b *ServiceEventBridge) ObserverDropped() uint64 {
	if b == nil {
		return 0
	}
	return b.dropped.Load()
}

func (b *ServiceEventBridge) ControlQueueTimeouts() uint64 {
	if b == nil {
		return 0
	}
	return b.controlQueueTimeouts.Load()
}

func (b *ServiceEventBridge) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.once.Do(func() {
		b.handlerMu.Lock()
		b.closed.Store(true)
		b.handlerMu.Unlock()
		b.outboxMu.Lock()
		outbox := b.outbox
		b.outbox = nil
		b.outboxMu.Unlock()
		if outbox != nil {
			outbox.close()
		}
		b.cancel()
		b.closeExternalSubscriptions()
	})
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *ServiceEventBridge) runObserver() {
	defer b.wg.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case request := <-b.observerQueue:
			if err := b.deliver(context.Background(), request); err != nil {
				b.publishFailures.Add(1)
			}
		}
	}
}

func (b *ServiceEventBridge) runControl(queue <-chan controlEvent) {
	defer b.wg.Done()
	const maxCoalesced = 128
	jobs := make([]controlEvent, 0, maxCoalesced)
	for {
		select {
		case <-b.ctx.Done():
			return
		case first := <-queue:
			jobs = jobs[:0]
			jobs = append(jobs, first)
		drain:
			for len(jobs) < maxCoalesced {
				select {
				case next := <-queue:
					jobs = append(jobs, next)
				default:
					break drain
				}
			}
			if len(jobs) == 1 {
				err := b.deliver(jobs[0].ctx, jobs[0].request)
				if err != nil {
					b.publishFailures.Add(1)
				}
				jobs[0].result <- err
				continue
			}
			reqs := make([]PublishRequest, len(jobs))
			for i := range jobs {
				reqs[i] = jobs[i].request
			}
			errs := b.deliverBatchControl(jobs)
			for i := range jobs {
				if errs[i] != nil {
					b.publishFailures.Add(1)
				}
				jobs[i].result <- errs[i]
			}
		}
	}
}

func (b *ServiceEventBridge) deliverBatchControl(jobs []controlEvent) []error {
	errs := make([]error, len(jobs))
	extIndices := make([]int, 0, len(jobs))
	extReqs := make([]PublishRequest, 0, len(jobs))
	var batchCtx context.Context
	for i, job := range jobs {
		ctx := job.ctx
		if ctx == nil {
			ctx = b.ctx
		}
		if err := ctx.Err(); err != nil {
			errs[i] = err
			continue
		}
		prepared, err := b.prepareOutboxPublish(ctx, job.request)
		if err != nil {
			errs[i] = err
			continue
		}
		if prepared.External {
			if batchCtx == nil {
				batchCtx = ctx
			}
			extIndices = append(extIndices, i)
			extReqs = append(extReqs, prepared)
		}
	}
	if len(extReqs) == 0 {
		return errs
	}
	if batchCtx == nil {
		batchCtx = context.Background()
	}
	batchErrs := b.publishExternalBatch(batchCtx, extReqs)
	for k, origIdx := range extIndices {
		if k < len(batchErrs) {
			errs[origIdx] = batchErrs[k]
		} else {
			errs[origIdx] = ErrExternalProviderUnavailable
		}
	}
	return errs
}

// PublishBatch 直接将一批事件（本地同步订阅 + 外部 Redpanda/MQ 批量发送）持久化发布，
// 返回与 requests 等长的逐条错误切片。
func (b *ServiceEventBridge) PublishBatch(ctx context.Context, requests []PublishRequest) []error {
	if ctx == nil {
		ctx = context.Background()
	}
	errs := make([]error, len(requests))
	if len(requests) == 0 {
		return errs
	}
	if b == nil || b.closed.Load() {
		for i := range errs {
			errs[i] = ErrServiceEventBridgeClosed
		}
		return errs
	}
	extIndices := make([]int, 0, len(requests))
	extReqs := make([]PublishRequest, 0, len(requests))
	for i, req := range requests {
		if req.Class != ObserverDelivery && req.Class != ControlDelivery {
			errs[i] = ErrInvalidPublishRequest
			continue
		}
		if req.Envelope == nil || req.Envelope.Type == "" {
			errs[i] = ErrInvalidPublishRequest
			continue
		}
		if req.Class == ObserverDelivery {
			if !req.External && b.stream.SubscriberCount(req.Envelope.Type) == 0 {
				continue
			}
			select {
			case b.observerQueue <- req:
			default:
				b.dropped.Add(1)
			}
			continue
		}
		prepared, err := b.prepareOutboxPublish(ctx, req)
		if err != nil {
			errs[i] = err
			continue
		}
		if prepared.External {
			extIndices = append(extIndices, i)
			extReqs = append(extReqs, prepared)
		}
	}
	if len(extReqs) == 0 {
		return errs
	}
	batchErrs := b.publishExternalBatch(ctx, extReqs)
	for k, origIdx := range extIndices {
		if k < len(batchErrs) {
			errs[origIdx] = batchErrs[k]
		} else {
			errs[origIdx] = ErrExternalProviderUnavailable
		}
	}
	return errs
}

func (b *ServiceEventBridge) deliver(ctx context.Context, request PublishRequest) error {
	env := cloneEnvelope(request.Envelope)
	if request.BuildData != nil {
		data, err := request.BuildData()
		if err != nil {
			return err
		}
		env.Data = data
		if len(data) > 0 && env.DataContentType == "" {
			env.DataContentType = "application/json"
		}
	}
	if err := b.stream.Publish(ctx, env); err != nil {
		return err
	}
	if request.Class == ControlDelivery {
		if err := b.stream.PublishControl(ctx, env); err != nil {
			return err
		}
	}
	if request.External {
		publisher := b.externalPublisher()
		if publisher == nil {
			return ErrExternalProviderUnavailable
		}
		return publisher.Publish(ctx, request.Subject, env)
	}
	return nil
}

func (b *ServiceEventBridge) externalPublisher() ExternalPublisher {
	b.externalMu.RLock()
	publisher := b.external
	b.externalMu.RUnlock()
	return publisher
}

func (b *ServiceEventBridge) hasBatchExternal() bool {
	if b == nil {
		return false
	}
	_, ok := b.externalPublisher().(BatchExternalPublisher)
	return ok
}

func (b *ServiceEventBridge) hasAtomicKeyedBatchExternal() bool {
	if b == nil {
		return false
	}
	atomicExt, ok := b.externalPublisher().(AtomicKeyedBatchExternalPublisher)
	return ok && atomicExt.SupportsAtomicKeyedBatch()
}

func (b *ServiceEventBridge) tryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error) {
	if b == nil {
		return true, nil
	}
	elector, ok := b.externalPublisher().(OutboxLeaderElector)
	if !ok || elector == nil {
		return true, nil
	}
	return elector.TryHoldOutboxLeader(ctx, service, holder, ttl)
}

func (b *ServiceEventBridge) prepareOutboxPublish(ctx context.Context, req PublishRequest) (PublishRequest, error) {
	if b == nil || b.closed.Load() {
		return PublishRequest{}, ErrServiceEventBridgeClosed
	}
	if req.Envelope == nil || req.Envelope.Type == "" {
		return PublishRequest{}, ErrInvalidPublishRequest
	}
	if req.Class != ControlDelivery && req.Class != ObserverDelivery {
		return PublishRequest{}, ErrInvalidPublishRequest
	}
	if req.External {
		if err := b.orderedReliableRequiredButUnavailable(); err != nil {
			return PublishRequest{}, err
		}
		if b.externalPublisher() == nil {
			return PublishRequest{}, ErrExternalProviderUnavailable
		}
		if b.RequiresOrderedReliable() && req.Envelope.ShardKey == "" {
			return PublishRequest{}, ErrOrderingKeyRequired
		}
	}
	isControl := req.Class == ControlDelivery
	hasLocal := b.stream != nil && b.stream.hasDeliverableLocalSubscribers(req.Envelope.Type, isControl)
	env := req.Envelope
	if hasLocal || req.BuildData != nil {
		env = cloneEnvelope(req.Envelope)
		if req.BuildData != nil {
			data, err := req.BuildData()
			if err != nil {
				return PublishRequest{}, err
			}
			env.Data = data
			if len(data) > 0 && env.DataContentType == "" {
				env.DataContentType = "application/json"
			}
		}
	}
	if hasLocal {
		_ = b.stream.Publish(ctx, env)
		if isControl {
			if err := b.stream.PublishControl(ctx, env); err != nil {
				b.publishFailures.Add(1)
				return PublishRequest{}, err
			}
		}
	}
	prepared := req
	prepared.Envelope = env
	prepared.BuildData = nil
	return prepared, nil
}

func (b *ServiceEventBridge) publishExternalBatch(ctx context.Context, requests []PublishRequest) []error {
	errs := make([]error, len(requests))
	if len(requests) == 0 {
		return errs
	}
	if b == nil || b.closed.Load() {
		for i := range errs {
			errs[i] = ErrServiceEventBridgeClosed
		}
		return errs
	}
	extPub := b.externalPublisher()
	if err := b.orderedReliableRequiredButUnavailable(); err != nil {
		for i, req := range requests {
			if req.External {
				errs[i] = err
			}
		}
	}
	blockedKeys := make(map[string]error)
	extIndices := make([]int, 0, len(requests))
	extReqs := make([]PublishRequest, 0, len(requests))
	for i, req := range requests {
		if !req.External {
			continue
		}
		key := ""
		if req.Envelope != nil {
			key = req.Envelope.ShardKey
		}
		if errs[i] != nil {
			if key != "" {
				blockedKeys[key] = errs[i]
			}
			continue
		}
		if key != "" {
			if prevErr, blocked := blockedKeys[key]; blocked {
				errs[i] = prevErr
				continue
			}
		}
		if extPub == nil {
			errs[i] = ErrExternalProviderUnavailable
			if key != "" {
				blockedKeys[key] = ErrExternalProviderUnavailable
			}
			continue
		}
		extIndices = append(extIndices, i)
		extReqs = append(extReqs, req)
	}
	if len(extReqs) == 0 {
		return errs
	}
	if batchExt, ok := extPub.(BatchExternalPublisher); ok {
		batchErrs := batchExt.PublishBatch(ctx, extReqs)
		for k, origIdx := range extIndices {
			var err error
			if k < len(batchErrs) {
				err = batchErrs[k]
			} else {
				err = ErrExternalProviderUnavailable
			}
			if err != nil {
				b.publishFailures.Add(1)
				errs[origIdx] = err
			}
		}
		return errs
	}
	for k, origIdx := range extIndices {
		req := extReqs[k]
		key := ""
		if req.Envelope != nil {
			key = req.Envelope.ShardKey
		}
		if key != "" {
			if prevErr, blocked := blockedKeys[key]; blocked {
				errs[origIdx] = prevErr
				continue
			}
		}
		if err := extPub.Publish(ctx, req.Subject, req.Envelope); err != nil {
			b.publishFailures.Add(1)
			errs[origIdx] = err
			if key != "" {
				blockedKeys[key] = err
			}
		}
	}
	return errs
}

func (b *ServiceEventBridge) publishOutboxWave(ctx context.Context, requests []PublishRequest) []error {
	errs := make([]error, len(requests))
	if len(requests) == 0 {
		return errs
	}
	extIndices := make([]int, 0, len(requests))
	extReqs := make([]PublishRequest, 0, len(requests))
	for i, req := range requests {
		prepared, err := b.prepareOutboxPublish(ctx, req)
		if err != nil {
			errs[i] = err
			continue
		}
		if prepared.External {
			extIndices = append(extIndices, i)
			extReqs = append(extReqs, prepared)
		}
	}
	if len(extReqs) == 0 {
		return errs
	}
	batchErrs := b.publishExternalBatch(ctx, extReqs)
	for k, origIdx := range extIndices {
		if k < len(batchErrs) {
			errs[origIdx] = batchErrs[k]
		} else {
			errs[origIdx] = ErrExternalProviderUnavailable
		}
	}
	return errs
}

func (b *ServiceEventBridge) controlShard(env *Envelope) int {
	key := env.ShardKey
	if key == "" {
		key = env.Type + ":" + env.Subject
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(key))
	return int(hash.Sum32() % uint32(len(b.controlQueues)))
}

func cloneEnvelope(source *Envelope) *Envelope {
	copyValue := *source
	copyValue.Data = append([]byte(nil), source.Data...)
	return &copyValue
}
