// 本文件验证框架专用通知桥与业务 EventBridge 隔离，并对非法内部消息保守失效。
package router

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestInternalNotificationBridgeBroadcastsWithoutLocalEcho(t *testing.T) {
	for _, provider := range []string{"redis-stream", "nats-jetstream"} {
		t.Run(provider, func(t *testing.T) {
			cfg := config.MQConfig{Mode: "on", Provider: provider}
			cfg.ApplyDefaults()
			cfg.RedisStream.Addr = os.Getenv("CORE_TEST_REDIS_ADDR")
			cfg.NATSJetStream.URL = os.Getenv("CORE_TEST_NATS_URL")
			if provider == "redis-stream" && cfg.RedisStream.Addr == "" || provider == "nats-jetstream" && cfg.NATSJetStream.URL == "" {
				t.Skip("NOT RUN: real Broker not configured")
			}
			service := "notifybridge" + time.Now().Format("150405.000000000")
			var bridges []*internalNotificationBridge
			var received []chan *event.Envelope
			for i := 0; i < 2; i++ {
				local := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{})
				t.Cleanup(func() { _ = local.Close(context.Background()) })
				b, err := newInternalNotificationBridge(context.Background(), cfg, local, service, "cache")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = b.Close() })
				ch := make(chan *event.Envelope, 8)
				if _, err := b.Subscribe("routecache.invalidate."+service, func(e *event.Envelope) { ch <- e }); err != nil {
					t.Fatal(err)
				}
				if _, err := b.SubscribeExternal(context.Background(), service+".routecache.invalidate"); err != nil {
					t.Fatal(err)
				}
				bridges = append(bridges, b)
				received = append(received, ch)
			}
			data, _ := json.Marshal(map[string]any{"service": service, "route": "/api/products", "generation": 1})
			env := event.NewEnvelope(service, "routecache.invalidate."+service, data)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := bridges[0].Publish(ctx, event.PublishRequest{Class: event.ControlDelivery, External: true, Subject: service + ".routecache.invalidate", Envelope: env}); err != nil {
				t.Fatal(err)
			}
			for _, ch := range received {
				select {
				case got := <-ch:
					if got.ID != env.ID {
						t.Fatal("wrong envelope")
					}
				case <-ctx.Done():
					t.Fatal("missing broadcast")
				}
			}
			for _, ch := range received {
				select {
				case <-ch:
					t.Fatal("local echo duplicate")
				case <-time.After(50 * time.Millisecond):
				}
			}
			if _, err := bridges[0].SubscribeExternal(ctx, "business.order.created"); err == nil {
				t.Fatal("business subscription hijacked")
			}
			if err := bridges[0].Publish(ctx, event.PublishRequest{External: true, Subject: "business.order.created", Envelope: env}); err == nil {
				t.Fatal("business publish hijacked")
			}
		})
	}
}

func TestInternalNotificationPublishBoundsBlockedLocalHandler(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("NOT RUN: 真实 Redis 未配置")
	}
	cfg := config.MQConfig{Mode: "on", Provider: "redis-stream"}
	cfg.ApplyDefaults()
	cfg.RedisStream.Addr = addr
	local := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{})
	defer local.Close(context.Background())
	service := "blocked-notify-" + time.Now().Format("150405.000000000")
	b, err := newInternalNotificationBridge(context.Background(), cfg, local, service, "cache")
	require.NoError(t, err)
	defer b.Close()
	release := make(chan struct{})
	defer close(release)
	_, err = b.Subscribe(b.eventType, func(*event.Envelope) { <-release })
	require.NoError(t, err)
	data, _ := json.Marshal(map[string]string{"service": service, "route": "/api/items"})
	env := event.NewEnvelope(service, b.eventType, data)
	done := make(chan error, 1)
	go func() {
		done <- b.Publish(context.Background(), event.PublishRequest{Class: event.ControlDelivery, External: true, Subject: b.subject, Envelope: env})
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("内部通知本地处理超预算后仍阻塞发布方")
	}
}

func TestBuildInternalNotificationBridgeWithRoutedRedisShards(t *testing.T) {
	raw := strings.TrimSpace(os.Getenv("CORE_TEST_REDIS_SHARD_ADDRS"))
	if raw == "" {
		t.Skip("NOT RUN: CORE_TEST_REDIS_SHARD_ADDRS not configured")
	}
	parts := strings.Split(raw, ",")
	require.GreaterOrEqual(t, len(parts), 2)
	homeAddr := strings.TrimSpace(parts[0])
	edgeAddr := strings.TrimSpace(parts[1])

	service := fmt.Sprintf("routednotify-%d", time.Now().UnixNano())
	mqCfg := config.MQConfig{
		Mode:     "on",
		Provider: "redis-stream",
		Usage:    []string{"event-stream"},
		RedisStream: config.RedisStreamMQConfig{
			Prefix:       "test:" + service,
			ClientName:   service,
			DefaultShard: "home",
			Shards: []config.RedisStreamShardConfig{
				{Name: "home", Addr: homeAddr},
				{Name: "edge", Addr: edgeAddr, Subjects: []string{"users.projection.updated"}},
			},
		},
	}
	mqCfg.ApplyDefaults()

	var bridges []*internalNotificationBridge
	var received []chan *event.Envelope
	for i := 0; i < 2; i++ {
		mgr, err := mq.BuildManager(context.Background(), &mqCfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mgr.Close() })

		local := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{})
		t.Cleanup(func() { _ = local.Close(context.Background()) })

		sc := &ServiceContext{
			Config:             &config.ServerConfig{MQ: mqCfg},
			Service:            &types.Service{Name: service},
			MQManager:          mgr,
			ServiceEventBridge: local,
		}
		if i == 0 {
			idBridge, err := sc.buildInternalNotificationBridge("identity")
			require.NoError(t, err)
			require.NoError(t, idBridge.Close())
		}
		b, err := sc.buildInternalNotificationBridge("cache")
		require.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })

		ch := make(chan *event.Envelope, 8)
		_, err = b.Subscribe("routecache.invalidate."+service, func(e *event.Envelope) { ch <- e })
		require.NoError(t, err)
		_, err = b.SubscribeExternal(context.Background(), service+".routecache.invalidate")
		require.NoError(t, err)
		bridges = append(bridges, b)
		received = append(received, ch)
	}

	data, _ := json.Marshal(map[string]any{"service": service, "route": "/api/orders", "generation": 1})
	env := event.NewEnvelope(service, "routecache.invalidate."+service, data)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, bridges[0].Publish(ctx, event.PublishRequest{
		Class: event.ControlDelivery, External: true, Subject: service + ".routecache.invalidate", Envelope: env,
	}))
	for _, ch := range received {
		select {
		case got := <-ch:
			require.Equal(t, env.ID, got.ID)
		case <-ctx.Done():
			t.Fatal("missing routed internal notification broadcast")
		}
	}
	for _, ch := range received {
		select {
		case <-ch:
			t.Fatal("unexpected duplicate local echo")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestBuildInternalNotificationBridgeRejectsCustomFactoryUnderRedisName(t *testing.T) {
	const customProvider = "redis-stream"
	mq.RegisterProviderFactory(customProvider, func(context.Context, *config.MQConfig) (mq.MQProvider, error) {
		return &fakeCustomRouterMQProvider{name: customProvider}, nil
	})
	t.Cleanup(func() { mq.UnregisterProviderFactory(customProvider) })

	mqCfg := config.MQConfig{Mode: "on", Provider: customProvider, Usage: []string{"event-stream"}}
	mgr, err := mq.BuildManager(context.Background(), &mqCfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })

	local := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{})
	t.Cleanup(func() { _ = local.Close(context.Background()) })

	sc := &ServiceContext{
		Config:             &config.ServerConfig{MQ: mqCfg},
		Service:            &types.Service{Name: "custom-guard-test"},
		MQManager:          mgr,
		ServiceEventBridge: local,
	}
	_, err = sc.buildInternalNotificationBridge("cache")
	require.EqualError(t, err, "custom MQ provider does not support framework internal notifications")
}

type fakeCustomRouterMQProvider struct{ name string }

func (f *fakeCustomRouterMQProvider) Name() string          { return f.name }
func (f *fakeCustomRouterMQProvider) ComponentName() string { return "mq" }
func (f *fakeCustomRouterMQProvider) Connect(context.Context) error {
	return nil
}
func (f *fakeCustomRouterMQProvider) Close() error                    { return nil }
func (f *fakeCustomRouterMQProvider) Health(context.Context) error    { return nil }
func (f *fakeCustomRouterMQProvider) Publish(context.Context, string, []byte, *mq.PublishOptions) error {
	return nil
}
func (f *fakeCustomRouterMQProvider) Subscribe(context.Context, string, func(*mq.Message)) (func(), error) {
	return func() {}, nil
}
