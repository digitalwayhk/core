// 本文件通过真实Redis固定原SharedKeys只能逐条调用的RED；能力缺失时仅测试适配器沿原入口观察，不作生产降级。
package mq

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
	"time"
)

type sharedKeyBatchProbe interface {
	SubscribeSharedKeyBatchReliable(context.Context, string, ReliableSubscribeOptions, int, func(context.Context, string, []*Message) error) (func(), error)
}

// TestSharedKeyBatchOriginalGroupReadyPrefix 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchOriginalGroupReadyPrefix(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	for _, key := range []string{"A", "B"} {
		n := 4
		if key == "B" {
			n = 2
		}
		for i := 1; i <= n; i++ {
			require.NoError(t, p.Publish(ctx, "fills", []byte(fmt.Sprintf("%s%d", key, i)), &PublishOptions{OrderingKey: key}))
		}
	}
	hold := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(hold) })
	a := make(chan []*Message, 4)
	b := make(chan struct{}, 4)
	handler := func(_ context.Context, key string, rows []*Message) error {
		if key == "A" {
			a <- rows
			<-hold
		} else {
			b <- struct{}{}
		}
		return nil
	}
	options := ReliableSubscribeOptions{Group: "original", Consumer: "probe", SharedKeys: true, KeyConcurrency: 2, Count: 8}
	var stop func()
	var err error
	native, supported := any(p).(sharedKeyBatchProbe)
	if supported {
		stop, err = native.SubscribeSharedKeyBatchReliable(ctx, "fills", options, 4, handler)
	} else {
		stop, err = p.SubscribeReliable(ctx, "fills", options, func(m *Message) error { return handler(ctx, string(m.Data[:1]), []*Message{m}) })
	}
	require.NoError(t, err)
	defer stop()
	var first []*Message
	select {
	case first = <-a:
	case <-time.After(3 * time.Second):
		t.Fatal("原真实SharedKeys入口未进入A处理器")
	}
	t.Logf("native_batch_capability=%v actual_first_size=%d original_group=original pending=%d", supported, len(first), p.client.XPending(ctx, p.streamKey("fills"), "original").Val().Count)
	require.Len(t, first, 4, "原窗口已有A1..A4，处理器仍只收到队首一条")
	for i, m := range first {
		require.Equal(t, fmt.Sprintf("A%d", i+1), string(m.Data))
	}
	select {
	case <-b:
	case <-time.After(3 * time.Second):
		t.Fatal("独立B被A整批等待阻挡")
	}
	require.Eventually(t, func() bool { return p.client.XPending(ctx, p.streamKey("fills"), "original").Val().Count == 4 }, 3*time.Second, time.Millisecond, "A实际未退出前不得ACK其原消息")
	once.Do(func() { close(hold) })
	require.Eventually(t, func() bool { return p.client.XPending(ctx, p.streamKey("fills"), "original").Val().Count == 0 }, 3*time.Second, time.Millisecond)
}
