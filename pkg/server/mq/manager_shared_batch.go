// 本文件沿原MQManager校验生命周期与共享能力，不另建组或提供静默单条降级。
package mq

import "context"

// SubscribeSharedKeyBatchReliable在原逻辑组订阅同键已就绪前缀；只支持显式共享与阻断型失败。
func (m *MQManager) SubscribeSharedKeyBatchReliable(ctx context.Context, subject string, options ReliableSubscribeOptions, maxBatch int, handler func(context.Context, string, []*Message) error) (func(), error) {
	if !options.SharedKeys || maxBatch < 1 || maxBatch > MaxSharedKeyBatchSize || handler == nil {
		return nil, ErrSharedKeyBatchOptions
	}
	if m == nil {
		return nil, ErrNotConnected
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.current == nil {
		return nil, ErrNotConnected
	}
	if err := m.lifecycle.validateRequiredGroup(subject, options.Group); err != nil {
		return nil, err
	}
	p, ok := m.current.(SharedKeyBatchReliableMQProvider)
	if !ok || !validSharedKeyProvider(p) || m.switcher != nil {
		return nil, ErrSharedKeyBatchReliableUnsupported
	}
	options.lifecycle = m.lifecycle.policyForSubject(subject)
	if options.lifecycle != nil && options.lifecycle.Retry.MaxDeliveries > 0 {
		return nil, ErrSharedKeyBatchRetryUnsupported
	}
	m.sharedRequired.Store(true)
	return p.SubscribeSharedKeyBatchReliable(ctx, subject, options, maxBatch, handler)
}
