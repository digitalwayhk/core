// 本文件用真实SharedKeys持续输入证明批量不扩原N/W、取消不提前释放在途回调。
package mq

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
	"time"
)

// TestSharedKeyBatchKeepsOriginalWorkerAndPrefetchBounds 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchKeepsOriginalWorkerAndPrefetchBounds(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: fmt.Sprintf("K%d", i%4)}))
	}
	hold := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(hold) })
	entered := make(chan int, 8)
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true, KeyConcurrency: 2, Count: 8}, 4, func(work context.Context, _ string, rows []*Message) error {
		entered <- len(rows)
		<-hold
		return work.Err()
	})
	require.NoError(t, err)
	defer stop()
	for i := 0; i < 2; i++ {
		select {
		case n := <-entered:
			require.Greater(t, n, 0)
			require.LessOrEqual(t, n, 4)
		case <-time.After(3 * time.Second):
			t.Fatal("两个原有worker未进入")
		}
	}
	for i := 0; i < 64; i++ {
		require.NoError(t, p.Publish(ctx, "fills", nil, &PublishOptions{OrderingKey: fmt.Sprintf("K%d", i%4)}))
	}
	require.EqualValues(t, 8, p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count)
	require.EqualValues(t, 2, p.deliveryMetrics.sharedLeases.Load())
	snapshot := p.RuntimeMetricSnapshot(ctx)
	require.Equal(t, 2.0, snapshot.Gauges["handler_inflight"])
	require.LessOrEqual(t, snapshot.Gauges["prefetched_messages"], 8.0)
	require.LessOrEqual(t, snapshot.Gauges["queued_work"], 8.0)
	select {
	case <-entered:
		t.Fatal("超过原N启动工作者")
	default:
	}
	stop()
	require.EqualValues(t, 8, p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count)
	once.Do(func() { close(hold) })
	require.NoError(t, p.Close())
	require.Zero(t, p.deliveryMetrics.sharedLeases.Load())
	require.Zero(t, p.deliveryMetrics.batchAcked.Load())
}
