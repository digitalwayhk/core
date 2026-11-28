// 本文件用真实Redis验证原组批次的不足批、失败屏障、未知ACK及原token/窗口保护，不用Fake代替Broker。
package mq

import (
	"context"
	"errors"
	"fmt"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSharedKeyBatchDoesNotWaitForFullBatch 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchDoesNotWaitForFullBatch(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	called := make(chan int, 4)
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true, KeyConcurrency: 2, Count: 8}, 4, func(_ context.Context, key string, rows []*Message) error { called <- len(rows); return nil })
	require.NoError(t, err)
	defer stop()
	require.NoError(t, p.Publish(ctx, "fills", []byte("A1"), &PublishOptions{OrderingKey: "A"}))
	select {
	case n := <-called:
		require.Equal(t, 1, n)
	case <-time.After(3 * time.Second):
		t.Fatal("只有1条原消息时错误等待凑满4条")
	}
	// 直到首条处理器已实际进入才发后续，不能靠到时自动凑批通过。
	require.NoError(t, p.Publish(ctx, "fills", []byte("A2"), &PublishOptions{OrderingKey: "A"}))
	require.Eventually(t, func() bool {
		return p.deliveryMetrics.batchAcked.Load() == 2 && p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count == 0
	}, 3*time.Second, time.Millisecond)
}

// TestSharedKeyBatchFailureRetainsWholePrefixAndOtherKey 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchFailureRetainsWholePrefixAndOtherKey(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	for _, key := range []string{"A", "B"} {
		for i := 1; i <= 8; i++ {
			require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprintf("%s%d", key, i)), &PublishOptions{OrderingKey: key}))
		}
	}
	var fault atomic.Bool
	fault.Store(true)
	var mu sync.Mutex
	var attempts [][]string
	var bDone atomic.Int64
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", Consumer: "c", SharedKeys: true, KeyConcurrency: 2, Count: 16}, 4, func(_ context.Context, key string, rows []*Message) error {
		if key == "B" {
			bDone.Add(int64(len(rows)))
			return nil
		}
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, string(row.Data))
			require.Error(t, row.Ack(), "应用不能提前ACK批内成员")
		}
		mu.Lock()
		attempts = append(attempts, ids)
		mu.Unlock()
		if fault.Load() {
			return errors.New("synthetic third item rejected")
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		return bDone.Load() == 8 && p.deliveryMetrics.batchAcked.Load() == 8 && p.deliveryMetrics.batchFailed.Load() > 0
	}, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 8, p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count)
	mu.Lock()
	for _, ids := range attempts {
		require.Equal(t, []string{"A1", "A2", "A3", "A4"}, ids, "失败前缀不能被A5越过")
	}
	mu.Unlock()
	fault.Store(false)
	require.Eventually(t, func() bool {
		return p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count == 0 && p.deliveryMetrics.batchAcked.Load() == 16
	}, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 4, p.deliveryMetrics.batchPeak.Load())
}

type sharedBatchLostAckHook struct{ lost atomic.Bool }

func (*sharedBatchLostAckHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*sharedBatchLostAckHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *sharedBatchLostAckHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		a := cmd.Args()
		if err == nil && cmd.Name() == "evalsha" && len(a) > 1 && (fmt.Sprint(a[1]) == redisSharedBatchAckScript.Hash() || fmt.Sprint(a[1]) == redisSharedBatchAckAndReleaseScript.Hash()) && h.lost.CompareAndSwap(false, true) {
			return errors.New("synthetic ack response lost after execution")
		}
		return err
	}
}

// TestSharedKeyBatchLostAckDoesNotReplayAcknowledgedPrefix 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchLostAckDoesNotReplayAcknowledgedPrefix(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	require.NoError(t, redisSharedBatchAckScript.Load(ctx, p.client).Err())
	require.NoError(t, redisSharedBatchAckAndReleaseScript.Load(ctx, p.client).Err())
	hook := new(sharedBatchLostAckHook)
	p.client.AddHook(hook)
	for i := 1; i <= 8; i++ {
		require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: "A"}))
	}
	var mu sync.Mutex
	counts := map[string]int{}
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true, KeyConcurrency: 2, Count: 8}, 4, func(_ context.Context, _ string, rows []*Message) error {
		mu.Lock()
		defer mu.Unlock()
		for _, row := range rows {
			counts[string(row.Data)]++
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		return hook.lost.Load() && p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count == 0 && p.deliveryMetrics.batchCalls.Load() == 2
	}, 3*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, counts, 8)
	for _, n := range counts {
		require.Equal(t, 1, n)
	}
}

// TestSharedKeyBatchFencingCancellationAndTimeout 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchFencingCancellationAndTimeout(t *testing.T) {
	for _, mode := range []string{"new_token", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			p := newWindowRedisProvider(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := ReliableSubscribeOptions{Group: "g", Consumer: "old", SharedKeys: true, KeyConcurrency: 2, Count: 8, batchLimit: 4}
			require.NoError(t, p.ensureReliableGroupMode(ctx, "fills", o))
			require.NoError(t, p.client.XGroupCreateMkStream(ctx, p.streamKey("fills"), "g", "0").Err())
			for i := 1; i <= 4; i++ {
				require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: "A"}))
			}
			entries, err := p.readReliableKeyed(ctx, p.streamKey("fills"), "fills", o, 4)
			require.NoError(t, err)
			lock := p.sharedOrderingKeyLock("fills", "g", "A")
			hold := make(chan struct{})
			seen := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(hold) })
			if mode == "timeout" {
				o.lifecycle = &LifecyclePolicy{Retry: RetryPolicy{HandlerTimeout: 20 * time.Millisecond}}
			}
			o.batchHandler = newSharedKeyBatchCallback(func(work context.Context, _ string, rows []*Message) error {
				require.Len(t, rows, 4)
				switch mode {
				case "new_token":
					require.NoError(t, p.client.Set(context.Background(), lock, "synthetic-new-token", time.Minute).Err())
				case "cancel":
					cancel()
				case "timeout":
					<-work.Done()
					close(seen)
					<-hold
				}
				return nil
			})
			done := make(chan error, 1)
			go func() {
				done <- p.processSharedReliableMessage(ctx, p.streamKey("fills"), "fills", o, entries[0].Messages[0], nil)
			}()
			if mode == "timeout" {
				select {
				case <-seen:
				case <-time.After(time.Second):
					t.Fatal("未传递实际handler超时context")
				}
				select {
				case <-done:
					t.Fatal("回调尚未退出就归还worker/lease")
				default:
				}
				require.EqualValues(t, 1, p.deliveryMetrics.sharedLeases.Load())
				once.Do(func() { close(hold) })
			}
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(time.Second):
				t.Fatal("实际回调退出后未结束")
			}
			require.EqualValues(t, 4, p.client.XPending(context.Background(), p.streamKey("fills"), "g").Val().Count)
			require.Zero(t, p.deliveryMetrics.batchAcked.Load())
			if mode == "new_token" {
				require.Equal(t, "synthetic-new-token", p.client.Get(context.Background(), lock).Val(), "旧完成不能释放新owner的租约")
			}
		})
	}
}

// TestSharedKeyBatchRejectsWrongHeadAndOverWindow 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchRejectsWrongHeadAndOverWindow(t *testing.T) {
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprint(outside), func(t *testing.T) {
			p := newWindowRedisProvider(t)
			ctx := context.Background()
			o := ReliableSubscribeOptions{Group: "g", Consumer: "old", SharedKeys: true, KeyConcurrency: 2, Count: 4, batchLimit: 4}
			require.NoError(t, p.ensureReliableGroupMode(ctx, "fills", o))
			require.NoError(t, p.client.XGroupCreateMkStream(ctx, p.streamKey("fills"), "g", "0").Err())
			if outside {
				for i := 0; i < 4; i++ {
					require.NoError(t, p.Publish(ctx, "fills", []byte("Z"), &PublishOptions{OrderingKey: "Z"}))
				}
			}
			for i := 1; i <= 4; i++ {
				require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: "A"}))
			}
			// 故障夹具制造旧超限PEL；新生产读取绝不扩大原W。
			entries, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: "g", Consumer: "original", Streams: []string{p.streamKey("fills"), ">"}, Count: 8}).Result()
			require.NoError(t, err)
			index := 1
			if outside {
				index = 4
			}
			called := false
			o.batchHandler = newSharedKeyBatchCallback(func(context.Context, string, []*Message) error { called = true; return nil })
			require.Error(t, p.processSharedReliableMessage(ctx, p.streamKey("fills"), "fills", o, entries[0].Messages[index], nil))
			require.False(t, called)
			want := int64(4)
			if outside {
				want = 8
			}
			require.Equal(t, want, p.client.XPending(ctx, p.streamKey("fills"), "g").Val().Count)
		})
	}
}

// TestSharedKeyBatchDoesNotTrustMutatedIDsAndKeepsOtherGroup 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchDoesNotTrustMutatedIDsAndKeepsOtherGroup(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	stream := p.streamKey("fills")
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, stream, "other", "0").Err())
	for i := 0; i < 4; i++ {
		require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprint(i)), &PublishOptions{OrderingKey: "A"}))
	}
	_, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: "other", Consumer: "watch", Streams: []string{stream, ">"}, Count: 4}).Result()
	require.NoError(t, err)
	require.NoError(t, p.client.ScriptFlush(ctx).Err())
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{Group: "g", SharedKeys: true, KeyConcurrency: 2, Count: 8}, 4, func(_ context.Context, _ string, rows []*Message) error {
		for _, row := range rows {
			row.ID = "synthetic-mutated"
			row.Subject = "other"
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool { return p.deliveryMetrics.batchAcked.Load() == 4 }, 3*time.Second, time.Millisecond)
	require.Zero(t, p.client.XPending(ctx, stream, "g").Val().Count)
	require.EqualValues(t, 4, p.client.XPending(ctx, stream, "other").Val().Count)
}
