// 本文件用正式生命周期入口验证批量ACK不能提前回收原件，离线必需组仍保护原消息。
package mq

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// TestSharedKeyBatchPreservesRequiredGroupReclaim验证原必需组和最小保留规则仍适用于真实批量。
func TestSharedKeyBatchPreservesRequiredGroupReclaim(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	m := NewManager()
	m.Register(p)
	require.NoError(t, m.SetCurrent(p.Name()))
	defer m.Close()
	policy := validLifecyclePolicy("g", "offline")
	policy.Subject = "fills"
	policy.Retention.MinAge = time.Millisecond
	policy.Reclaim.Interval = time.Hour
	require.NoError(t, m.RequireMessageLifecycle(ctx, policy))
	for i := 0; i < 8; i++ {
		require.NoError(t, m.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: "A"}))
	}
	stop, err := m.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true, KeyConcurrency: 2, Count: 8}, 4, func(context.Context, string, []*Message) error { return nil })
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		return p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count == 0 && p.deliveryMetrics.batchAcked.Load() == 8
	}, 3*time.Second, time.Millisecond)
	snapshot, err := p.InspectLifecycle(ctx, policy.Normalize())
	require.NoError(t, err)
	_, err = p.ReclaimLifecycle(ctx, policy.Normalize(), snapshot)
	require.NoError(t, err)
	require.EqualValues(t, 8, p.client.XLen(ctx, p.streamKey("fills")).Val(), "离线必需组仍未完成，批量成功不能回收原件")
	off, err := m.SubscribeReliable(ctx, "fills", ReliableSubscribeOptions{Group: "offline"}, func(*Message) error { return nil })
	require.NoError(t, err)
	defer off()
	require.Eventually(t, func() bool {
		groups, e := p.client.XInfoGroups(ctx, p.streamKey("fills")).Result()
		if e != nil {
			return false
		}
		for _, g := range groups {
			if g.Name == "offline" {
				return g.Pending == 0 && g.Lag == 0
			}
		}
		return false
	}, 3*time.Second, time.Millisecond)
	snapshot, err = p.InspectLifecycle(ctx, policy.Normalize())
	require.NoError(t, err)
	_, err = p.ReclaimLifecycle(ctx, policy.Normalize(), snapshot)
	require.NoError(t, err)
	require.Zero(t, p.client.XLen(ctx, p.streamKey("fills")).Val(), "只有全部原必需组完成和满足保留条件后才能按原机制回收")
}
