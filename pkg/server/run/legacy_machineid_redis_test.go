// 本文件回归真实 Redis 上启动前的服务发现与 MachineID 占用。
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/stretchr/testify/require"
)

func TestRedisLegacyAutoMachineIDInitializeVisibility(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("需要独占 CORE_TEST_REDIS_ADDR")
	}
	name := "legacy-redis-readiness"
	prefix := fmt.Sprintf("core:test:legacy-start:%d", time.Now().UnixNano())
	ttl := 450 * time.Millisecond
	reader, err := cluster.NewRedisProvider(addr, 0, prefix, ttl)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	cfg := newRollbackContext(name).Config
	cfg.Cluster.Mode, cfg.Cluster.Provider = "on", "redis"
	cfg.Cluster.Claim.AutoMachineID = true
	cfg.Cluster.Providers.Redis.Addr = addr
	cfg.Cluster.Providers.Redis.Prefix = prefix
	cfg.Cluster.Providers.Redis.TTL = ttl
	cfg.Cluster.HeartbeatInterval = 100 * time.Millisecond

	entered := make(chan struct{})
	unblock := make(chan struct{})
	failed := errors.New("受控初始化失败")
	svc := &initializationTestService{name: name, initialize: func() error {
		close(entered)
		<-unblock
		return failed
	}}
	serviceCtx := router.NewServiceContextWithConfig(svc, cfg)
	t.Cleanup(func() { serviceCtx.SetRunState(false) })
	server := bareWebServer()
	server.saveConfig = func(*config.ServerConfig) error { return nil }
	startupDone := make(chan error, 1)
	go func() {
		_, err := server.initializeServers([]*router.ServiceContext{serviceCtx})
		startupDone <- err
	}()
	finish := sync.OnceFunc(func() {
		close(unblock)
		require.ErrorIs(t, <-startupDone, failed)
	})
	t.Cleanup(finish)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("初始化没有进入")
	}
	ctx := context.Background()
	nodes, err := reader.List(ctx, name)
	require.NoError(t, err)
	require.Empty(t, nodes, "初始化挂起时发现读者必须看不到节点")
	competitor := &cluster.NodeInfo{ID: "old-runtime-peer", ServiceName: name, DataCenterID: int64(cfg.DataCenterID), MachineID: int64(serviceCtx.Config.MachineID)}
	time.Sleep(2 * ttl)
	require.ErrorIs(t, reader.Register(ctx, competitor), cluster.ErrSlotConflict, "跨过原 TTL 后正常挂起者仍独占编号")
	finish()
	require.NoError(t, reader.Register(ctx, competitor), "初始化失败后立即释放预占")
	require.NoError(t, reader.Deregister(ctx, competitor.ID))
}

// TestRedisLegacyAutoMachineIDStopDuringInitialize 保留执行中初始化的编号，结束后释放，且不会构造监听。
func TestRedisLegacyAutoMachineIDStopDuringInitialize(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("需要独占 CORE_TEST_REDIS_ADDR")
	}
	const name = "legacy-redis-stopped-before-ready"
	prefix := fmt.Sprintf("core:test:legacy-interrupt:%d", time.Now().UnixNano())
	const ttl = 450 * time.Millisecond
	reader, err := cluster.NewRedisProvider(addr, 0, prefix, ttl)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	cfg := newRollbackContext(name).Config
	cfg.Cluster.Mode, cfg.Cluster.Provider = "on", "redis"
	cfg.Cluster.Claim.AutoMachineID = true
	cfg.Cluster.Providers.Redis = config.RedisProviderConfig{Addr: addr, Prefix: prefix, TTL: ttl}
	entered, unblock := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(unblock) })
	svc := &initializationTestService{name: name, initialize: func() error {
		close(entered)
		<-unblock
		return nil
	}}
	sc := router.NewServiceContextWithConfig(svc, cfg)
	t.Cleanup(func() { sc.SetRunState(false) })
	ws := bareWebServer()
	ws.prepareRunLifecycle()
	ws.runStarted.Store(true)
	ws.saveConfig = func(*config.ServerConfig) error { return nil }
	done := make(chan error, 1)
	go func() {
		defer ws.markRunDone()
		_, err := ws.initializeServers([]*router.ServiceContext{sc})
		done <- err
	}()
	t.Cleanup(resume)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("初始化没有进入")
	}
	stopped := make(chan struct{})
	go func() { ws.Stop(); close(stopped) }()
	select {
	case <-ws.stopChannel():
	case <-time.After(time.Second):
		t.Fatal("Stop 未收到")
	}
	ctx := context.Background()
	competitor := &cluster.NodeInfo{ID: "replacement", ServiceName: name, DataCenterID: int64(cfg.DataCenterID), MachineID: int64(sc.Config.MachineID)}
	require.ErrorIs(t, reader.Register(ctx, competitor), cluster.ErrSlotConflict, "正在执行的初始化必须保留编号")
	resume()
	require.ErrorIs(t, <-done, context.Canceled)
	<-stopped
	require.Nil(t, sc.Service.HttpServer)
	nodes, err := reader.List(ctx, name)
	require.NoError(t, err)
	require.Empty(t, nodes)
	require.NoError(t, reader.Register(ctx, competitor))
	require.NoError(t, reader.Deregister(ctx, competitor.ID))
}
