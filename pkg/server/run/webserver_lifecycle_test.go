package run

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/proc"
	"github.com/zeromicro/go-zero/core/service"
)

var _ types.IApplicationServer = (*WebServer)(nil)

type lifecycleGroupServer struct {
	started  chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once
}

func (s *lifecycleGroupServer) Start() {
	close(s.started)
	<-s.stopped
}

func (s *lifecycleGroupServer) Stop() {
	s.stopOnce.Do(func() { close(s.stopped) })
}

type lifecycleBusinessService struct {
	name        string
	stopStarted chan struct{}
	stopRelease chan struct{}
	stopOnce    sync.Once
}

func (s *lifecycleBusinessService) ServiceName() string      { return s.name }
func (s *lifecycleBusinessService) Routers() []types.IRouter { return nil }
func (s *lifecycleBusinessService) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopStarted)
		<-s.stopRelease
	})
}

func TestWebServerStopWaitsForGroupAndBusinessStop(t *testing.T) {
	webServer := bareWebServer()
	business := &lifecycleBusinessService{
		name:        "webserver-lifecycle",
		stopStarted: make(chan struct{}),
		stopRelease: make(chan struct{}),
	}
	webServer.serviceContexts[business.name] = &router.ServiceContext{
		Service: &types.Service{Name: business.name, Instance: business},
	}

	groupServer := &lifecycleGroupServer{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	group := service.NewServiceGroup()
	group.Add(groupServer)
	webServer.prepareRunLifecycle()
	webServer.runStarted.Store(true)
	go webServer.runServiceGroup(group)
	waitForLifecycleSignal(t, groupServer.started, "ServiceGroup Start")

	stopDone := make(chan struct{})
	go func() {
		webServer.Stop()
		close(stopDone)
	}()
	waitForLifecycleSignal(t, business.stopStarted, "业务 Stop")
	select {
	case <-stopDone:
		t.Fatal("WebServer.Stop 在业务 Stop 完成前返回")
	default:
	}

	close(business.stopRelease)
	waitForLifecycleSignal(t, stopDone, "WebServer.Stop")

	repeatedStopDone := make(chan struct{})
	go func() {
		webServer.Stop()
		close(repeatedStopDone)
	}()
	waitForLifecycleSignal(t, repeatedStopDone, "重复 WebServer.Stop")
}

func waitForLifecycleSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 %s 超时", name)
	}
}

type orderedLifecycleGroupServer struct {
	started          chan struct{}
	stopped          chan struct{}
	stopOnce         sync.Once
	onStop           func()
	stopSawUnfinished atomic.Bool
}

func (s *orderedLifecycleGroupServer) Start() {
	close(s.started)
	<-s.stopped
}

func (s *orderedLifecycleGroupServer) Stop() {
	s.stopOnce.Do(func() {
		if s.onStop != nil {
			s.onStop()
		}
		close(s.stopped)
	})
}

type orderedBusinessService struct {
	name        string
	calls       atomic.Int32
	finished    atomic.Bool
	stopStarted chan struct{}
	stopRelease chan struct{}
	stopOnce    sync.Once
}

func (s *orderedBusinessService) ServiceName() string      { return s.name }
func (s *orderedBusinessService) Routers() []types.IRouter { return nil }
func (s *orderedBusinessService) Stop() {
	s.calls.Add(1)
	s.stopOnce.Do(func() {
		close(s.stopStarted)
		if s.stopRelease != nil {
			<-s.stopRelease
		}
		s.finished.Store(true)
	})
}

func TestWebServerStopStopsBusinessServicesBeforeTransportStop(t *testing.T) {
	webServer := bareWebServer()
	business := &orderedBusinessService{
		name:        fmt.Sprintf("ordered-stop-%d", time.Now().UnixNano()),
		stopStarted: make(chan struct{}),
		stopRelease: make(chan struct{}),
	}
	webServer.serviceContexts[business.name] = &router.ServiceContext{
		Service: &types.Service{Name: business.name, Instance: business},
	}

	groupServer := &orderedLifecycleGroupServer{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	groupServer.onStop = func() {
		if !business.finished.Load() {
			groupServer.stopSawUnfinished.Store(true)
		}
	}

	group := service.NewServiceGroup()
	group.Add(groupServer)
	webServer.prepareRunLifecycle()
	webServer.runStarted.Store(true)
	go webServer.runServiceGroup(group)
	waitForLifecycleSignal(t, groupServer.started, "ServiceGroup Start")

	stopDone := make(chan struct{})
	go func() {
		webServer.Stop()
		close(stopDone)
	}()
	waitForLifecycleSignal(t, business.stopStarted, "业务 Stop")
	select {
	case <-groupServer.stopped:
		t.Fatal("传输层 Stop 不得在业务 Stop 完成前执行")
	default:
	}

	close(business.stopRelease)
	waitForLifecycleSignal(t, stopDone, "WebServer.Stop")
	require.False(t, groupServer.stopSawUnfinished.Load(), "groupServer.Stop 执行时业务 Stop 必须已结束")
	require.Equal(t, int32(1), business.calls.Load(), "业务 Stop 应只执行一次")
}

func TestWebServerBeforeStopWrapperBlocksTransportUntilBusinessStops(t *testing.T) {
	webServer := bareWebServer()
	business := &orderedBusinessService{
		name:        fmt.Sprintf("wrapper-stop-%d", time.Now().UnixNano()),
		stopStarted: make(chan struct{}),
		stopRelease: make(chan struct{}),
	}
	webServer.serviceContexts[business.name] = &router.ServiceContext{
		Service: &types.Service{Name: business.name, Instance: business},
	}

	groupServer := &orderedLifecycleGroupServer{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	groupServer.onStop = func() {
		if !business.finished.Load() {
			groupServer.stopSawUnfinished.Store(true)
		}
	}

	group := webServer.buildServiceGroup([]service.Service{groupServer})
	webServer.prepareRunLifecycle()
	webServer.runStarted.Store(true)
	go webServer.runServiceGroup(group)
	waitForLifecycleSignal(t, groupServer.started, "ServiceGroup Start")

	// 模拟 SIGTERM：WrapUp 刚开始排空业务，Shutdown 随即触发传输层 Stop。
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		proc.WrapUp()
	}()
	waitForLifecycleSignal(t, business.stopStarted, "WrapUp 触发业务 Stop")
	go func() {
		defer wg.Done()
		proc.Shutdown()
	}()

	time.Sleep(30 * time.Millisecond)
	select {
	case <-groupServer.stopped:
		t.Fatal("beforeStopService 必须阻塞传输层 Stop 直至业务 Stop 完成")
	default:
	}

	close(business.stopRelease)
	wg.Wait()
	waitForLifecycleSignal(t, webServer.runDone, "runServiceGroup 退出")
	require.False(t, groupServer.stopSawUnfinished.Load(), "被包裹传输层 Stop 必须在业务 Stop 结束后执行")
	require.Equal(t, int32(1), business.calls.Load(), "WrapUp 与 Shutdown 并发不得重复执行业务 Stop")
}

type stableWorkerBusinessService struct {
	name       string
	scMu       sync.RWMutex
	sc         *router.ServiceContext
	started    chan struct{}
	stopCh     chan struct{}
	workerDone chan struct{}
	startOnce  sync.Once
	stopOnce   sync.Once
	allocated  atomic.Int64
	panicCh    chan any
}

func (s *stableWorkerBusinessService) ServiceName() string      { return s.name }
func (s *stableWorkerBusinessService) Routers() []types.IRouter { return nil }
func (s *stableWorkerBusinessService) bindContext(sc *router.ServiceContext) {
	s.scMu.Lock()
	s.sc = sc
	s.scMu.Unlock()
}
func (s *stableWorkerBusinessService) Start() {
	s.startOnce.Do(func() {
		close(s.started)
		go func() {
			defer close(s.workerDone)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-s.stopCh:
					return
				case <-ticker.C:
					func() {
						defer func() {
							if r := recover(); r != nil {
								select {
								case s.panicCh <- r:
								default:
								}
							}
						}()
						s.scMu.RLock()
						sc := s.sc
						s.scMu.RUnlock()
						if sc != nil {
							_ = sc.NewID()
							s.allocated.Add(1)
						}
					}()
				}
			}
		}()
	})
}
func (s *stableWorkerBusinessService) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.workerDone
	})
}

func TestWebServerShutdownReleasesStableBootWithoutClosedGeneratorPanic(t *testing.T) {
	root := t.TempDir()
	svcName := fmt.Sprintf("stable-shutdown-%d", time.Now().UnixNano())
	identityFile := filepath.Join(root, "identity", "identity.json")
	require.NoError(t, identity.Create(identityFile, svcName, "instance-a"))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	newCfg := func() *config.ServerConfig {
		c := config.NewServiceDefaultConfig(svcName, httpPort)
		c.Host = "127.0.0.1"
		c.Cluster.AdvertiseAddress = "127.0.0.1"
		c.Cluster.Mode = "off"
		c.Cluster.IdentityMode = "stable"
		c.Cluster.IdentityFile = identityFile
		c.Cluster.InstanceID = "instance-a"
		c.DataCenterID = 1
		c.MachineID = 0
		c.MQ.Mode = "off"
		c.Transport.GRPC.Port = 0
		c.Transport.GRPC.Security = config.GRPCSecurityConfig{Mode: "insecure"}
		c.AuthRevocation.Mode = "local"
		c.AuthRevocation.BadgerPath = filepath.Join(root, "auth-revocation")
		c.IDGenerator = &config.IDGeneratorConfig{
			Provider:          "local",
			Namespace:         "test-shutdown",
			Epoch:             "epoch-a",
			LocalDevelopment:  true,
			LocalPath:         filepath.Join(root, "authority.json"),
			ReservationWindow: time.Millisecond,
			StartupTimeout:    time.Second,
		}
		c.ApplyDefaults()
		return c
	}

	cfg := newCfg()
	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	require.NoError(t, auth.Initialize(context.Background()))
	require.NoError(t, auth.Close())

	worker := &stableWorkerBusinessService{
		name:       svcName,
		started:    make(chan struct{}),
		stopCh:     make(chan struct{}),
		workerDone: make(chan struct{}),
		panicCh:    make(chan any, 8),
	}
	sc := router.NewServiceContextWithConfig(worker, cfg)
	worker.bindContext(sc)

	webServer := bareWebServer()
	webServer.ViewPort = -1
	webServer.Port = httpPort
	webServer.saveConfig = func(*config.ServerConfig) error { return nil }
	webServer.AddServiceContext(sc)

	constructed, err := webServer.initializeServers([]*router.ServiceContext{sc})
	require.NoError(t, err)
	group := webServer.buildServiceGroup(constructed)
	webServer.prepareRunLifecycle()
	webServer.runStarted.Store(true)
	go webServer.runServiceGroup(group)
	waitForLifecycleSignal(t, webServer.runReady, "WebServer runReady")
	waitForLifecycleSignal(t, worker.started, "worker Start")

	require.Eventually(t, func() bool {
		return worker.allocated.Load() >= 3
	}, 2*time.Second, 5*time.Millisecond, "后台协程应正常通过 sc.NewID 分配编号")

	// 同时触发 WrapUp 和 Shutdown，模拟真实停机竞态窗口。
	var stopWG sync.WaitGroup
	stopWG.Add(2)
	go func() {
		defer stopWG.Done()
		proc.WrapUp()
	}()
	go func() {
		defer stopWG.Done()
		proc.Shutdown()
	}()
	stopWG.Wait()
	waitForLifecycleSignal(t, webServer.runDone, "WebServer runDone")

	select {
	case p := <-worker.panicCh:
		t.Fatalf("停机过程中后台调用 sc.NewID 不应触发 closed generator panic: %v", p)
	default:
	}

	require.NoError(t, sc.ShutdownError())

	auth2, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth2.Close()
	binding, err := auth2.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.True(t, binding.Released, "正常停机后必须完成 ReleaseBoot(released=true)")

	// 重建实例应可正常启动，不触发 boot owner conflict。
	restartedWorker := &stableWorkerBusinessService{
		name:       svcName,
		started:    make(chan struct{}),
		stopCh:     make(chan struct{}),
		workerDone: make(chan struct{}),
		panicCh:    make(chan any, 4),
	}
	sc2 := router.NewServiceContextWithConfig(restartedWorker, newCfg())
	restartedWorker.bindContext(sc2)
	sc2.SetRunState(true)

	binding2, err := auth2.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.False(t, binding2.Released, "重启后应重新持有有效 boot 租约")
	require.Greater(t, binding2.BootEpoch, binding.BootEpoch, "重启后 boot_epoch 应单调递增")

	go restartedWorker.Start()
	waitForLifecycleSignal(t, restartedWorker.started, "重启后 worker Start")
	require.Eventually(t, func() bool {
		return restartedWorker.allocated.Load() >= 1
	}, 2*time.Second, 5*time.Millisecond, "重启后应可正常通过 sc2.NewID 分配编号")

	restartedWorker.Stop()
	sc2.SetRunState(false)
	require.NoError(t, sc2.ShutdownError())
	select {
	case p := <-restartedWorker.panicCh:
		t.Fatalf("重启后分配 ID 或停机不应触发 panic: %v", p)
	default:
	}

	binding3, err := auth2.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.True(t, binding3.Released, "二次停机后也应释放 boot 租约")
}
