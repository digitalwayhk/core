package mq

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/observability"
)

// MQManager 管理当前 MQ Provider、动态注册表和可选的无停机迁移状态。
type MQManager struct {
	mu             sync.RWMutex
	current        MQProvider
	registry       map[string]MQProvider
	switcher       *Switcher
	closed         bool
	closeOnce      sync.Once
	closeErr       error
	lifecycle      *lifecycleController
	sharedRequired atomic.Bool
}

// NewManager returns an initialised MQManager with no active provider.
func NewManager() *MQManager {
	return &MQManager{
		registry:  make(map[string]MQProvider),
		lifecycle: newLifecycleController(),
	}
}

func (*MQManager) ComponentName() string { return "mq" }

func (m *MQManager) RuntimeMetricSnapshot(ctx context.Context) observability.RuntimeComponentSnapshot {
	if m == nil {
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	m.mu.RLock()
	provider := m.current
	closed := m.closed
	m.mu.RUnlock()
	if closed || provider == nil {
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	providerSnapshot := observability.RuntimeComponentSnapshot{Component: "mq", State: "not_collected"}
	if metrics, ok := provider.(observability.RuntimeMetricProvider); ok {
		providerSnapshot = metrics.RuntimeMetricSnapshot(ctx)
	}
	lifecycleSnapshot, ok := m.lifecycle.runtimeMetricSnapshot(ctx)
	if !ok {
		return providerSnapshot
	}
	return mergeRuntimeMetricSnapshots(providerSnapshot, lifecycleSnapshot)
}

// Register adds a provider to the registry. It does not make it active.
func (m *MQManager) Register(p MQProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.registry[p.Name()] = p
}

// SetCurrent makes the named provider active. The provider must already be registered.
func (m *MQManager) SetCurrent(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrNotConnected
	}
	if m.sharedRequired.Load() {
		return fmt.Errorf("%w: shared-key provider changes require a maintenance restart", ErrSharedKeyReliableUnsupported)
	}
	p, ok := m.registry[name]
	if !ok {
		return fmt.Errorf("mq: provider %q not registered", name)
	}
	m.current = p
	return nil
}

// Close disconnects every distinct registered provider and permanently closes
// the manager. Concurrent and repeated calls return the same joined error.
func (m *MQManager) Close() error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		type providerEntry struct {
			key      string
			provider MQProvider
		}
		providers := make([]providerEntry, 0, len(m.registry)+1)
		for key, provider := range m.registry {
			providers = append(providers, providerEntry{key: key, provider: provider})
		}
		if m.current != nil {
			providers = append(providers, providerEntry{key: m.current.Name(), provider: m.current})
		}
		sort.SliceStable(providers, func(i, j int) bool {
			if providers[i].key != providers[j].key {
				return providers[i].key < providers[j].key
			}
			return providers[i].provider.Name() < providers[j].provider.Name()
		})
		m.current = nil
		m.registry = make(map[string]MQProvider)
		m.mu.Unlock()
		m.lifecycle.stop()

		type providerPointer struct {
			typ     reflect.Type
			pointer uintptr
		}
		seenPointers := make(map[providerPointer]struct{}, len(providers))
		var closeErrors []error
		for _, entry := range providers {
			provider := entry.provider
			if provider == nil {
				continue
			}
			value := reflect.ValueOf(provider)
			if value.Kind() == reflect.Ptr && !value.IsNil() {
				pointer := providerPointer{typ: value.Type(), pointer: value.Pointer()}
				if _, exists := seenPointers[pointer]; exists {
					continue
				}
				seenPointers[pointer] = struct{}{}
			}
			name := provider.Name()
			if err := provider.Close(); err != nil {
				closeErrors = append(closeErrors, fmt.Errorf("mq: close provider %q: %w", name, err))
			}
		}
		m.closeErr = errors.Join(closeErrors...)
	})
	return m.closeErr
}

// Current returns a snapshot of the active provider, or nil if none is set.
// Calls made directly on that snapshot are not coordinated by the Manager's
// lifecycle gate and may overlap with Close.
func (m *MQManager) Current() MQProvider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.current
}

// OutboxLeaderMQProvider 是可选扩展：按服务粒度协调单活 Outbox 发布租约。
type OutboxLeaderMQProvider interface {
	TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error)
}

// TryHoldOutboxLeader 在底层 provider 支持时尝试获取或续期指定服务 Outbox 发布租约；未实现时默认放行。
func (m *MQManager) TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error) {
	m.mu.RLock()
	if m.closed || m.current == nil {
		m.mu.RUnlock()
		return false, ErrNotConnected
	}
	elector, ok := m.current.(OutboxLeaderMQProvider)
	m.mu.RUnlock()
	if !ok {
		return true, nil
	}
	return elector.TryHoldOutboxLeader(ctx, service, holder, ttl)
}

// Health returns nil when the active provider is healthy.
func (m *MQManager) Health(ctx context.Context) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return ErrNotConnected
	}
	return m.current.Health(ctx)
}

// SupportsAtomicKeyedBatch 报告当前激活的单一底层 provider 是否在 PublishBatch 中提供同 OrderingKey 原子有序屏障。
// 双写切换期或未实现 AtomicKeyedBatchMQProvider 时返回 false，驱动上层走单波次隔离。
func (m *MQManager) SupportsAtomicKeyedBatch() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil || m.switcher != nil {
		return false
	}
	atomicProvider, ok := m.current.(AtomicKeyedBatchMQProvider)
	return ok && atomicProvider.SupportsAtomicKeyedBatch()
}

// PublishBatch 逐条执行生命周期发布准入，并在未处于双写切换期且当前 Provider
// 实现 BatchMQProvider 时通过单次批量接口提交；否则透明回退逐条 Publish。
// 同 OrderingKey 一旦在前序检查或逐条回退中失败，后续同 key 消息绝不继续下发。
func (m *MQManager) PublishBatch(ctx context.Context, items []BatchPublishItem) []error {
	if len(items) == 0 {
		return nil
	}
	errs := make([]error, len(items))
	if len(items) == 1 {
		errs[0] = m.Publish(ctx, items[0].Subject, items[0].Data, items[0].Options)
		return errs
	}
	subjectAllowed := make(map[string]error, 8)
	blockedKeys := make(map[string]error)
	allowedIndices := make([]int, 0, len(items))
	allowedItems := make([]BatchPublishItem, 0, len(items))
	for i, item := range items {
		key := ""
		if item.Options != nil {
			key = item.Options.OrderingKey
		}
		if key != "" {
			if prevErr, blocked := blockedKeys[key]; blocked {
				errs[i] = fmt.Errorf("mq: same-key prior item failed: %w", prevErr)
				continue
			}
		}
		allowErr, cached := subjectAllowed[item.Subject]
		if !cached {
			allowErr = m.lifecycle.allowPublish(item.Subject)
			subjectAllowed[item.Subject] = allowErr
		}
		if allowErr != nil {
			m.lifecycle.recordPublishRejected(item.Subject)
			errs[i] = allowErr
			if key != "" {
				blockedKeys[key] = allowErr
			}
			continue
		}
		allowedIndices = append(allowedIndices, i)
		allowedItems = append(allowedItems, item)
	}
	if len(allowedItems) == 0 {
		return errs
	}

	m.mu.RLock()
	if m.closed || m.current == nil {
		m.mu.RUnlock()
		for _, idx := range allowedIndices {
			errs[idx] = ErrNotConnected
		}
		return errs
	}
	switcher := m.switcher
	if switcher == nil {
		if batchProvider, ok := m.current.(BatchMQProvider); ok {
			batchErrs := batchProvider.PublishBatch(ctx, allowedItems)
			m.mu.RUnlock()
			for k, origIdx := range allowedIndices {
				var err error
				if k < len(batchErrs) {
					err = batchErrs[k]
				} else {
					err = ErrNotConnected
				}
				if err != nil {
					m.lifecycle.recordPublishRejected(items[origIdx].Subject)
				}
				errs[origIdx] = err
			}
			return errs
		}
	}
	m.mu.RUnlock()

	for k, origIdx := range allowedIndices {
		item := allowedItems[k]
		key := ""
		if item.Options != nil {
			key = item.Options.OrderingKey
		}
		if key != "" {
			if prevErr, blocked := blockedKeys[key]; blocked {
				errs[origIdx] = fmt.Errorf("mq: same-key prior item failed: %w", prevErr)
				continue
			}
		}
		if err := m.publishAdmitted(ctx, item.Subject, item.Data, item.Options); err != nil {
			m.lifecycle.recordPublishRejected(item.Subject)
			errs[origIdx] = err
			if key != "" {
				blockedKeys[key] = err
			}
		}
	}
	return errs
}

func (m *MQManager) publishAdmitted(ctx context.Context, subject string, data []byte, opts *PublishOptions) error {
	m.mu.RLock()
	if m.closed || m.current == nil {
		m.mu.RUnlock()
		return ErrNotConnected
	}
	switcher := m.switcher
	if switcher == nil {
		err := m.current.Publish(ctx, subject, data, opts)
		m.mu.RUnlock()
		return err
	}
	m.mu.RUnlock()

	if switcher.Stage() == SwitchStageDoubleWrite {
		return switcher.DoubleWritePublish(ctx, subject, data, opts)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return ErrNotConnected
	}
	return m.current.Publish(ctx, subject, data, opts)
}

// Publish 将消息交给当前 Provider；迁移双写阶段会透明地改由 Switcher 发布。
func (m *MQManager) Publish(ctx context.Context, subject string, data []byte, opts *PublishOptions) error {
	if err := m.lifecycle.allowPublish(subject); err != nil {
		m.lifecycle.recordPublishRejected(subject)
		return err
	}
	err := m.publishAdmitted(ctx, subject, data, opts)
	if err != nil {
		m.lifecycle.recordPublishRejected(subject)
	}
	return err
}

// RequireMessageLifecycle 冻结 Subject 生命周期策略并启动有界观测/回收 worker。
func (m *MQManager) RequireMessageLifecycle(ctx context.Context, policy LifecyclePolicy) error {
	if m == nil {
		return ErrNotConnected
	}
	// 声明与订阅建组互斥，避免订阅通过校验后才落地一个与新策略冲突的组。
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.current == nil {
		return ErrNotConnected
	}
	provider, ok := m.current.(LifecycleMQProvider)
	if !ok {
		return ErrLifecycleUnsupported
	}
	return m.lifecycle.require(ctx, provider, policy)
}

// Subscribe delegates to the active provider.
func (m *MQManager) Subscribe(ctx context.Context, subject string, handler func(*Message)) (func(), error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return nil, ErrNotConnected
	}
	if policy := m.lifecycle.policyForSubject(subject); policy != nil && policy.NoRequiredGroups {
		return nil, ErrLifecycleRequiredGroupMismatch
	}
	return m.current.Subscribe(ctx, subject, handler)
}

// SubscribeReliable 仅在当前 Provider 明确实现 ReliableMQProvider 时启用。
func (m *MQManager) SubscribeReliable(
	ctx context.Context,
	subject string,
	options ReliableSubscribeOptions,
	handler func(*Message) error,
) (func(), error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return nil, ErrNotConnected
	}
	if err := m.lifecycle.validateRequiredGroup(subject, options.Group); err != nil {
		return nil, err
	}
	options.lifecycle = m.lifecycle.policyForSubject(subject)
	provider, ok := m.current.(ReliableMQProvider)
	if !ok {
		return nil, ErrReliableSubscribeUnsupported
	}
	if options.SharedKeys {
		shared, supported := m.current.(SharedKeyReliableMQProvider)
		if !supported || !validSharedKeyProvider(shared) || m.switcher != nil {
			return nil, ErrSharedKeyReliableUnsupported
		}
	}
	if options.KeyConcurrency > 1 {
		keyed, supported := m.current.(KeyedReliableMQProvider)
		if !supported || !keyed.SupportsKeyedReliableConcurrency() {
			return nil, ErrKeyedReliableSubscribeUnsupported
		}
	}
	if options.SharedKeys {
		m.sharedRequired.Store(true)
	}
	return provider.SubscribeReliable(ctx, subject, options, handler)
}

// ValidateRequiredGroup 校验已声明生命周期的 Subject 只建立 manifest 中的可靠消费组。
// 未声明生命周期的 Subject 保持旧版兼容行为。
func (m *MQManager) ValidateRequiredGroup(subject, group string) error {
	if m == nil {
		return ErrNotConnected
	}
	return m.lifecycle.validateRequiredGroup(subject, group)
}

// OrderedReliableInfo 返回当前 provider 的 ordered-reliable 声明；未实现则 ok=false。
func (m *MQManager) OrderedReliableInfo() (OrderedReliableCapability, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return OrderedReliableCapability{}, false
	}
	provider, ok := m.current.(OrderedReliableMQProvider)
	if !ok {
		return OrderedReliableCapability{}, false
	}
	info := provider.OrderedReliableInfo()
	return info, info.Valid()
}

// RequireOrderedReliable 校验当前 provider 已声明并具备合法的 ordered-reliable 能力。
func (m *MQManager) RequireOrderedReliable() error {
	info, ok := m.OrderedReliableInfo()
	if !ok || !info.Valid() {
		return ErrOrderedReliableUnsupported
	}
	return nil
}

// RequireSharedKeyReliable 校验独立的跨实例分键合同，不从普通可靠 ACK 推断。
func (m *MQManager) RequireSharedKeyReliable() error {
	if m == nil {
		return ErrSharedKeyReliableUnsupported
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.current.(SharedKeyReliableMQProvider)
	if m.closed || !ok || !validSharedKeyProvider(p) || m.switcher != nil {
		return ErrSharedKeyReliableUnsupported
	}
	m.sharedRequired.Store(true)
	return nil
}

func validSharedKeyProvider(p SharedKeyReliableMQProvider) bool {
	info := p.SharedKeyReliableInfo()
	return info.Valid() && p.OrderedReliableInfo().Valid() && info.Ordered == p.OrderedReliableInfo() && p.SupportsKeyedReliableConcurrency()
}

// BeginSwitch 启动到 newProvider 的无停机迁移。
// 连接前先占用迁移槽，避免并发请求启动第二次迁移。
func (m *MQManager) BeginSwitch(ctx context.Context, newProvider MQProvider, rollbackOnFailure bool) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrNotConnected
	}
	if m.sharedRequired.Load() {
		m.mu.Unlock()
		return fmt.Errorf("%w: shared-key migration requires a maintenance restart", ErrSharedKeyReliableUnsupported)
	}
	if m.switcher != nil {
		m.mu.Unlock()
		return fmt.Errorf("mq: migration already in progress")
	}
	switcher := NewSwitcher(m, rollbackOnFailure)
	m.switcher = switcher
	m.mu.Unlock()

	if err := switcher.Begin(ctx, newProvider); err != nil {
		m.mu.Lock()
		if m.switcher == switcher {
			m.switcher = nil
		}
		m.mu.Unlock()
		return err
	}
	return nil
}

// GetSwitcher 返回当前迁移控制器；没有迁移时返回 nil。
func (m *MQManager) GetSwitcher() *Switcher {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.switcher
}

// CompleteSwitch 推进当前迁移并将新 Provider 切换为当前 Provider。
func (m *MQManager) CompleteSwitch(ctx context.Context, drainDelay time.Duration) error {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ErrNotConnected
	}
	switcher := m.switcher
	m.mu.RUnlock()
	if switcher == nil {
		return fmt.Errorf("mq: no migration in progress")
	}
	if err := switcher.AdvanceToCatchUp(); err != nil {
		return err
	}
	if err := switcher.AdvanceToReadNew(); err != nil {
		return err
	}
	if err := switcher.Complete(ctx, drainDelay); err != nil {
		return err
	}
	m.mu.Lock()
	if m.switcher == switcher {
		m.switcher = nil
	}
	m.mu.Unlock()
	return nil
}

// RollbackSwitch 中止当前迁移并恢复旧 Provider。
func (m *MQManager) RollbackSwitch() error {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ErrNotConnected
	}
	switcher := m.switcher
	m.mu.RUnlock()
	if switcher == nil {
		return fmt.Errorf("mq: no migration in progress")
	}
	if err := switcher.Rollback(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.switcher == switcher {
		m.switcher = nil
	}
	m.mu.Unlock()
	return nil
}
