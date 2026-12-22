package router_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type recordingManagedResource struct {
	recorder *grpcLifecycleRecorder
	label    string
	err      error
}

func (r *recordingManagedResource) Close(context.Context) error {
	if r.recorder != nil {
		r.recorder.add(r.label)
	}
	return r.err
}

func newStableShutdownTestConfig(t *testing.T, root, name string) *config.ServerConfig {
	t.Helper()
	identityFile := filepath.Join(root, "identity", "identity.json")
	require.NoError(t, identity.Create(identityFile, name, "instance-a"))

	c := config.NewServiceDefaultConfig(name, 0)
	c.Host = "127.0.0.1"
	c.Cluster.AdvertiseAddress = "127.0.0.1"
	c.Cluster.Mode = "off"
	c.Cluster.IdentityMode = "stable"
	c.Cluster.IdentityFile = identityFile
	c.Cluster.InstanceID = "instance-a"
	c.DataCenterID = 1
	c.MachineID = 0
	c.MQ.Mode = "off"
	c.Transport.Internal = ""
	c.Transport.Fallback = nil
	c.IDGenerator = &config.IDGeneratorConfig{
		Provider:          "local",
		Namespace:         "test-shutdown-order",
		Epoch:             "epoch-a",
		LocalDevelopment:  true,
		LocalPath:         filepath.Join(root, "authority.json"),
		ReservationWindow: time.Millisecond,
		StartupTimeout:    time.Second,
	}

	auth, _, err := identity.BuildAuthority(c.IDGenerator)
	require.NoError(t, err)
	require.NoError(t, auth.Initialize(context.Background()))
	require.NoError(t, auth.Close())
	return c
}

func TestServiceContextShutdownDrainsGRPCBeforeClosingResources(t *testing.T) {
	recorder := &grpcLifecycleRecorder{}
	provider := &orderedLifecycleProvider{recorder: recorder}
	rpcServer := newReadyGRPCServer(recorder)
	sc := newLifecycleServiceContext(fmt.Sprintf("sctest-drain-before-resource-%d", time.Now().UnixNano()))
	sc.ClusterProvider = provider
	sc.SetGRPCServer(rpcServer)
	require.NoError(t, sc.UseResource("orders-store", &recordingManagedResource{
		recorder: recorder,
		label:    "resource-close",
	}))
	rpcServer.MarkReady()

	sc.SetRunState(true)
	sc.SetRunState(false)

	require.NoError(t, sc.ShutdownError())
	require.Equal(t, []string{"register", "not-serving", "deregister", "grpc-stop", "resource-close"}, recorder.snapshot())
}

func TestStableShutdownKeepsBootWhenManagedResourceCloseFails(t *testing.T) {
	root := t.TempDir()
	svcName := fmt.Sprintf("stable-resource-fail-%d", time.Now().UnixNano())
	cfg := newStableShutdownTestConfig(t, root, svcName)
	sc := router.NewServiceContextWithConfig(&fakeService{name: svcName}, cfg)
	wantErr := errors.New("badger flush pending sync error")
	require.NoError(t, sc.UseResource("orders-store", &recordingManagedResource{err: wantErr}))

	sc.SetRunState(true)
	sc.SetRunState(false)

	require.ErrorIs(t, sc.ShutdownError(), wantErr)

	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth.Close()

	key := identity.InstanceKey(svcName, "instance-a")
	binding, err := auth.Get(context.Background(), key)
	require.NoError(t, err)
	require.False(t, binding.Released, "托管资源关闭失败时必须 fail-closed 保留 boot_owner")

	_, err = auth.AcquireBoot(context.Background(), key, "boot-next", binding.BootID, false)
	require.ErrorIs(t, err, identity.ErrOwnerConflict, "保留租约期间新启动必须触发 ErrOwnerConflict")
}

type recordingHTTPServer struct {
	recorder   *grpcLifecycleRecorder
	shutdownFn func(context.Context) error
}

func (*recordingHTTPServer) Start()                             {}
func (*recordingHTTPServer) Stop()                              {}
func (*recordingHTTPServer) RegisterHandlers([]*types.RouterInfo) {}
func (*recordingHTTPServer) Send(*types.PayLoad) ([]byte, error)  { return nil, nil }
func (*recordingHTTPServer) GetIPandPort() (string, int)          { return "127.0.0.1", 0 }
func (s *recordingHTTPServer) ShutdownContext(ctx context.Context) error {
	if s.recorder != nil {
		s.recorder.add("http-shutdown")
	}
	if s.shutdownFn != nil {
		return s.shutdownFn(ctx)
	}
	return nil
}

type recordingMQProvider struct {
	recorder *grpcLifecycleRecorder
}

func (*recordingMQProvider) Name() string                  { return "recording-mq" }
func (*recordingMQProvider) Connect(context.Context) error { return nil }
func (*recordingMQProvider) Health(context.Context) error  { return nil }
func (*recordingMQProvider) Publish(context.Context, string, []byte, *mq.PublishOptions) error {
	return nil
}
func (*recordingMQProvider) Subscribe(context.Context, string, func(*mq.Message)) (func(), error) {
	return func() {}, nil
}
func (p *recordingMQProvider) Close() error {
	if p.recorder != nil {
		p.recorder.add("mq-close")
	}
	return nil
}

func TestServiceContextShutdownDrainsHTTPAndGRPCBeforeClosingResourcesAndMQ(t *testing.T) {
	recorder := &grpcLifecycleRecorder{}
	provider := &orderedLifecycleProvider{recorder: recorder}
	rpcServer := newReadyGRPCServer(recorder)
	httpServer := &recordingHTTPServer{recorder: recorder}
	mqProvider := &recordingMQProvider{recorder: recorder}
	mqMgr := mq.NewManager()
	mqMgr.Register(mqProvider)
	require.NoError(t, mqMgr.SetCurrent(mqProvider.Name()))

	sc := newLifecycleServiceContext(fmt.Sprintf("sctest-full-shutdown-order-%d", time.Now().UnixNano()))
	sc.ClusterProvider = provider
	sc.MQManager = mqMgr
	sc.SetHttpServer(httpServer)
	sc.SetGRPCServer(rpcServer)
	require.NoError(t, sc.UseResource("orders-store", &recordingManagedResource{
		recorder: recorder,
		label:    "resource-close",
	}))
	rpcServer.MarkReady()

	sc.SetRunState(true)
	sc.SetRunState(false)

	require.NoError(t, sc.ShutdownError())
	events := recorder.snapshot()
	indexOf := func(target string) int {
		for i, ev := range events {
			if ev == target {
				return i
			}
		}
		return -1
	}
	idxNotServing := indexOf("not-serving")
	idxDeregister := indexOf("deregister")
	idxHTTP := indexOf("http-shutdown")
	idxGRPC := indexOf("grpc-stop")
	idxResource := indexOf("resource-close")
	idxMQ := indexOf("mq-close")
	require.GreaterOrEqual(t, idxNotServing, 0, "events=%v", events)
	require.Greater(t, idxDeregister, idxNotServing, "events=%v", events)
	require.Greater(t, idxHTTP, idxDeregister, "events=%v", events)
	require.Greater(t, idxGRPC, idxDeregister, "events=%v", events)
	require.Greater(t, idxResource, idxHTTP, "events=%v", events)
	require.Greater(t, idxResource, idxGRPC, "events=%v", events)
	require.Greater(t, idxMQ, idxResource, "events=%v", events)
}

func TestStableShutdownKeepsBootWhenHTTPDrainTimesOut(t *testing.T) {
	root := t.TempDir()
	svcName := fmt.Sprintf("stable-http-timeout-%d", time.Now().UnixNano())
	cfg := newStableShutdownTestConfig(t, root, svcName)
	sc := router.NewServiceContextWithConfig(&fakeService{name: svcName}, cfg)
	sc.SetLifecycleTimeout(50 * time.Millisecond)
	sc.SetHttpServer(&recordingHTTPServer{
		shutdownFn: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})

	sc.SetRunState(true)
	sc.SetRunState(false)

	require.ErrorIs(t, sc.ShutdownError(), context.DeadlineExceeded)

	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth.Close()

	key := identity.InstanceKey(svcName, "instance-a")
	binding, err := auth.Get(context.Background(), key)
	require.NoError(t, err)
	require.False(t, binding.Released, "HTTP 排空超时时必须 fail-closed 保留 boot_owner")

	_, err = auth.AcquireBoot(context.Background(), key, "boot-next", binding.BootID, false)
	require.ErrorIs(t, err, identity.ErrOwnerConflict)
}
