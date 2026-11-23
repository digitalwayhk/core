// 本文件通过真实ServiceContext/EventBridge/Redis验证正式批量接线、过滤、取消和控制Handler兼容。
package router_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sharedBatchContext(t *testing.T) (*router.ServiceContext, *redis.Client, string) {
	t.Helper()
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("NOT_RUN: isolated CORE_TEST_REDIS_ADDR")
	}
	name := fmt.Sprintf("batch-chain-%d", time.Now().UnixNano())
	cfg := config.NewServiceDefaultConfig(name, 29995)
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "on"
	cfg.MQ.Provider = "redis-stream"
	cfg.MQ.RedisStream = config.RedisStreamMQConfig{Addr: addr, Prefix: name, CommandPoolSize: 8, BlockingReadPoolSize: 4}
	sc := router.NewServiceContextWithConfig(&fakeService{name}, cfg)
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { sc.SetRunState(false); require.NoError(t, sc.ShutdownError()); _ = client.Close() })
	return sc, client, name
}

// TestServiceContextSharedKeyBatchFanoutAndOriginalControl 验证原组批量交付对应的成功、失败或兼容边界。
func TestServiceContextSharedKeyBatchFanoutAndOriginalControl(t *testing.T) {
	sc, client, name := sharedBatchContext(t)
	ctx := context.Background()
	var raw, typed, anyCount atomic.Int64
	rawStop, err := sc.EventStream.SubscribeControl("changed", func(e *event.Envelope) error {
		if e.Subject == "fills" {
			raw.Add(1)
		}
		return nil
	})
	require.NoError(t, err)
	defer rawStop()
	digest := sha256.Sum256([]byte("key-A"))
	barrierKey := name + ":ordered-owner:" + name + ":fills:key:" + hex.EncodeToString(digest[:])
	require.NoError(t, client.Set(ctx, barrierKey, "test-admission-barrier", time.Minute).Err())
	expected := map[string]bool{}
	for i := 0; i < 4; i++ {
		kind := "changed"
		if i%2 == 1 {
			kind = "other"
		}
		e := event.NewEnvelope(name, kind, []byte(fmt.Sprint(i)))
		e.Subject = "fills"
		e.ShardKey = "key-A"
		expected[e.ID] = true
		require.NoError(t, sc.EventBridge.Publish(ctx, "fills", e))
	}
	seen := make(chan []string, 4)
	all := event.SharedKeyBatchSubscription{Subject: "fills", KeyConcurrency: 2, Prefetch: 8, MaxBatch: 4, Handler: func(_ context.Context, rows []*event.Envelope) error {
		ids := []string{}
		for _, e := range rows {
			ids = append(ids, e.ID)
			if e.Source != name || e.Subject != "fills" || e.ShardKey != "key-A" {
				return fmt.Errorf("synthetic envelope identity mismatch")
			}
		}
		anyCount.Add(int64(len(rows)))
		seen <- ids
		return nil
	}}
	// 持有真实读路径，保证多handler注册后才读取原已就绪批次。
	typedSub := all
	typedSub.EventType = "changed"
	typedSub.Handler = func(_ context.Context, rows []*event.Envelope) error {
		for _, e := range rows {
			if e.Type != "changed" {
				return fmt.Errorf("synthetic type filter mismatch")
			}
		}
		typed.Add(int64(len(rows)))
		return nil
	}
	// 第一handler进入后等全部订阅注册，不能依赖易抖动sleep。
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	original := typedSub.Handler
	typedSub.Handler = func(ctx context.Context, rows []*event.Envelope) error {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return original(ctx, rows)
	}
	stopTyped, err := sc.SubscribeSharedKeyBatchEvent(typedSub)
	require.NoError(t, err)
	defer stopTyped()
	stopAll, err := sc.SubscribeSharedKeyBatchEvent(all)
	require.NoError(t, err)
	defer stopAll()
	mismatch := all
	mismatch.MaxBatch = 2
	_, err = sc.SubscribeSharedKeyBatchEvent(mismatch)
	require.ErrorIs(t, err, mq.ErrSharedKeyBatchOptions)
	_, err = sc.SubscribeEvent(event.Subscription{Subject: "fills", Reliable: true, BrokerOnly: true, SharedKeys: true, KeyConcurrency: 2, Prefetch: 8, Handler: func(context.Context, *event.Envelope) error { return nil }})
	require.Error(t, err, "同进程不能悄悄建立第二套单条消费者")
	require.EqualValues(t, 1, client.Eval(ctx, `if redis.call("GET",KEYS[1])==ARGV[1] then return redis.call("DEL",KEYS[1]) end return 0`, []string{barrierKey}, "test-admission-barrier").Val())
	once.Do(func() { close(release) })

	var ids []string
	for len(ids) < 4 {
		select {
		case chunk := <-seen:
			ids = append(ids, chunk...)
		case <-time.After(3 * time.Second):
			t.Fatal("正式桥未交付原连续前缀")
		}
	}
	require.Len(t, ids, 4)
	for _, id := range ids {
		require.True(t, expected[id])
		delete(expected, id)
	}
	require.Empty(t, expected)
	require.Eventually(t, func() bool { return client.XPending(ctx, name+":fills", name).Val().Count == 0 }, 3*time.Second, time.Millisecond)
	require.EqualValues(t, 2, typed.Load())
	require.EqualValues(t, 4, anyCount.Load())
	require.EqualValues(t, 2, raw.Load(), "原Stream控制Handler不能被新入口静默绕过")
	consumers, err := client.XInfoConsumers(ctx, name+":fills", name).Result()
	require.NoError(t, err)
	require.Len(t, consumers, 1, "同subject多handler不能重复订阅原组")
	// 类型订阅取消不影响仍在的通配订阅。
	stopTyped()
	e := event.NewEnvelope(name, "changed", nil)
	e.Subject = "fills"
	e.ShardKey = "key-A"
	require.NoError(t, sc.EventBridge.Publish(ctx, "fills", e))
	select {
	case rows := <-seen:
		require.Len(t, rows, 1)
	case <-time.After(3 * time.Second):
		t.Fatal("保留的通配handler停止推进")
	}
	require.EqualValues(t, 2, typed.Load())
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	metrics := map[string]float64{}
	for _, f := range families {
		for _, m := range f.Metric {
			labels := map[string]string{}
			for _, l := range m.Label {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["service"] == name && labels["component"] == "mq" {
				if f.GetName() == "core_component_counter" {
					metrics[labels["name"]] = m.GetCounter().GetValue()
				} else if f.GetName() == "core_component_gauge" {
					metrics[labels["name"]] = m.GetGauge().GetValue()
				}
			}
		}
	}
	require.Equal(t, 4.0, metrics["shared_key_batch_peak_size"])
	require.GreaterOrEqual(t, metrics["shared_key_batch_messages_total"], 4.0)
}

// TestServiceContextSharedKeyBatchPublishDoesNotWaitAndCloseWaits 验证原组批量交付对应的成功、失败或兼容边界。
func TestServiceContextSharedKeyBatchPublishDoesNotWaitAndCloseWaits(t *testing.T) {
	sc, client, name := sharedBatchContext(t)
	ctx := context.Background()
	entered := make(chan struct{})
	canceled := make(chan struct{})
	hold := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(hold) })
	stop, err := sc.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "fills", KeyConcurrency: 2, Prefetch: 8, MaxBatch: 4, Handler: func(work context.Context, rows []*event.Envelope) error {
		close(entered)
		<-work.Done()
		close(canceled)
		<-hold
		return nil
	}})
	require.NoError(t, err)
	e := event.NewEnvelope(name, "changed", nil)
	e.Subject = "fills"
	e.ShardKey = "A"
	require.NoError(t, sc.EventStream.PublishControl(ctx, e), "本地控制发布不能执行新Broker-only handler")
	published := make(chan error, 1)
	go func() {
		published <- sc.ServiceEventBridge.Publish(ctx, event.PublishRequest{Class: event.ControlDelivery, External: true, Subject: "fills", Envelope: e})
	}()
	select {
	case err := <-published:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("发布被外部批量handler同步阻挡")
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("本服务Source经Broker返回后没有执行")
	}
	stop()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("未把订阅取消传入真实handler")
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, sc.ServiceEventBridge.Close(wait), context.DeadlineExceeded)
	require.EqualValues(t, 1, client.XPending(ctx, name+":fills", name).Val().Count, "真实callback未退出不能提前ACK")
	once.Do(func() { close(hold) })
	require.NoError(t, sc.ServiceEventBridge.Close(ctx))
	sc.SetRunState(false)
	require.NoError(t, sc.ShutdownError())
	require.EqualValues(t, 1, client.XPending(ctx, name+":fills", name).Val().Count, "取消后迟到nil不能ACK")
}

// TestServiceContextSharedKeyBatchRejectsForeignStream验证正式外桥接错Stream时注册明确拒绝。
func TestServiceContextSharedKeyBatchRejectsForeignStream(t *testing.T) {
	sc, _, name := sharedBatchContext(t)
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: name})
	defer bridge.Close(context.Background())
	bridge.SetExternalPublisher(sc.EventBridge)
	stop, err := bridge.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "foreign", MaxBatch: 4, Handler: func(context.Context, []*event.Envelope) error { return nil }})
	if stop != nil {
		defer stop()
	}
	require.ErrorIs(t, err, event.ErrExternalProviderUnavailable)
}
