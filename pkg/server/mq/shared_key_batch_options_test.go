// 本文件验证正式Manager批量能力、生命周期必需组及失败策略门禁；不把模拟器当Broker证明。
package mq

import (
	"context"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestSharedKeyBatchOptionsAndLifecycle 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchOptionsAndLifecycle(t *testing.T) {
	ctx := context.Background()
	p := newWindowRedisProvider(t)
	m := NewManager()
	m.Register(p)
	require.NoError(t, m.SetCurrent(p.Name()))
	defer m.Close()
	require.NotImplements(t, (*SharedKeyBatchReliableMQProvider)(nil), NewNATSJetStreamProvider("nats://127.0.0.1:1", "", ""))
	handler := func(context.Context, string, []*Message) error { return nil }
	for _, n := range []int{-1, 0, 65} {
		_, e := m.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true}, n, handler)
		require.ErrorIs(t, e, ErrSharedKeyBatchOptions)
	}
	_, e := m.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g"}, 4, handler)
	require.ErrorIs(t, e, ErrSharedKeyBatchOptions)
	policy := validLifecyclePolicy("g")
	policy.Subject = "fills"
	policy.Retry.MaxDeliveries = 3
	policy.Retry.DeadLetterSubject = "fills.dlq"
	require.NoError(t, m.RequireMessageLifecycle(ctx, policy))
	_, e = m.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "other", SharedKeys: true}, 4, handler)
	require.ErrorIs(t, e, ErrLifecycleRequiredGroupMismatch)
	_, e = m.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true}, 4, handler)
	require.ErrorIs(t, e, ErrSharedKeyBatchRetryUnsupported)
	// 明确拒绝自动DLQ组合，不修改原单条的有限重试和生命周期。
	stop, e := m.SubscribeReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true}, func(*Message) error { return nil })
	require.NoError(t, e)
	stop()
	unsupported := managerWithLifecycleTestProvider(t, &lifecycleTestProvider{})
	_, e = unsupported.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true}, 4, handler)
	require.ErrorIs(t, e, ErrSharedKeyBatchReliableUnsupported)
}
