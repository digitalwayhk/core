package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/router"
	grpctransport "github.com/digitalwayhk/core/pkg/server/transport/grpc"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/service"
)

type slowFlushResource struct {
	delay       time.Duration
	flushedPath string
}

func (r *slowFlushResource) Close(ctx context.Context) error {
	timer := time.NewTimer(r.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		if r.flushedPath != "" {
			return os.WriteFile(r.flushedPath, []byte("flushed"), 0o600)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newStableProcessTestConfig(t *testing.T, root, svcName string, httpPort int, initAuthority bool) *config.ServerConfig {
	t.Helper()
	identityFile := filepath.Join(root, "identity", "identity.json")
	if initAuthority {
		require.NoError(t, identity.Create(identityFile, svcName, "instance-a"))
	}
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
		Namespace:         "test-sigterm-slow-drain",
		Epoch:             "epoch-a",
		LocalDevelopment:  true,
		LocalPath:         filepath.Join(root, "authority.json"),
		ReservationWindow: time.Millisecond,
		StartupTimeout:    time.Second,
	}
	c.ApplyDefaults()
	if initAuthority {
		auth, _, err := identity.BuildAuthority(c.IDGenerator)
		require.NoError(t, err)
		require.NoError(t, auth.Initialize(context.Background()))
		require.NoError(t, auth.Close())
	}
	return c
}

type slowDrainChildService struct {
	name      string
	readyFile string
}

func (s *slowDrainChildService) ServiceName() string      { return s.name }
func (s *slowDrainChildService) Routers() []types.IRouter { return nil }
func (s *slowDrainChildService) Start() {
	if s.readyFile != "" {
		_ = os.WriteFile(s.readyFile, []byte("ready"), 0o600)
	}
}

func TestWebServerSIGTERMSlowDrainChild(t *testing.T) {
	dir := os.Getenv("CORE_SIGTERM_SLOW_DRAIN_DIR")
	if dir == "" {
		return
	}
	svcName := os.Getenv("CORE_SIGTERM_SLOW_DRAIN_SVC")
	require.NotEmpty(t, svcName)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	cfg := newStableProcessTestConfig(t, dir, svcName, httpPort, true)
	svc := &slowDrainChildService{
		name:      svcName,
		readyFile: filepath.Join(dir, "ready"),
	}
	sc := router.NewServiceContextWithConfig(svc, cfg)
	require.NoError(t, sc.UseResource("slow-flush", &slowFlushResource{
		delay:       6200 * time.Millisecond,
		flushedPath: filepath.Join(dir, "flushed"),
	}))

	webServer := bareWebServer()
	webServer.prepareRunLifecycle()
	webServer.ViewPort = -1
	webServer.Port = httpPort
	webServer.saveConfig = func(*config.ServerConfig) error { return nil }
	webServer.AddServiceContext(sc)
	webServer.Start()

	require.NoError(t, sc.ShutdownError())
}

func TestWebServerSIGTERMSlowDrainReleasesStableBoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM 测试仅在类 Unix 平台运行")
	}
	dir := t.TempDir()
	svcName := fmt.Sprintf("sigterm-slow-%d", time.Now().UnixNano())
	cmd := exec.Command(os.Args[0], "-test.run=^TestWebServerSIGTERMSlowDrainChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		"CORE_SIGTERM_SLOW_DRAIN_DIR="+dir,
		"CORE_SIGTERM_SLOW_DRAIN_SVC="+svcName,
	)
	var outBuf syncBuffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	require.NoError(t, cmd.Start())

	readyPath := filepath.Join(dir, "ready")
	require.Eventually(t, func() bool {
		_, err := os.Stat(readyPath)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "子进程未能进入运行态")

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	waitErr := cmd.Wait()
	output := outBuf.String()

	require.NoError(t, waitErr, "SIGTERM 慢排空(>5.5s)必须 exit 0 而非被强杀:\n%s", output)
	require.NotContains(t, output, "Still alive after", "不得触发 go-zero 强制退出:\n%s", output)
	require.NotContains(t, output, "WARNING: DATA RACE", "不得出现数据竞争:\n%s", output)

	_, flushedErr := os.Stat(filepath.Join(dir, "flushed"))
	require.NoError(t, flushedErr, "慢排空托管资源必须在退出前完成 flush")

	cfg := newStableProcessTestConfig(t, dir, svcName, 0, false)
	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth.Close()

	binding, err := auth.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.True(t, binding.Released, "正常完成慢排空后必须释放 boot_owner")

	restarted := router.NewServiceContextWithConfig(&slowDrainChildService{name: svcName}, cfg)
	restarted.SetRunState(true)
	defer restarted.SetRunState(false)

	binding2, err := auth.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.False(t, binding2.Released)
	require.Greater(t, binding2.BootEpoch, binding.BootEpoch)
}

type drainBarrierResource struct {
	state        string
	closeEntered chan struct{}
	closeOnce    sync.Once
	closed       atomic.Bool
}

func (r *drainBarrierResource) useDuringRequest() string {
	return r.state
}

func (r *drainBarrierResource) Close(context.Context) error {
	r.closeOnce.Do(func() { close(r.closeEntered) })
	r.state = "closed"
	r.closed.Store(true)
	return nil
}

type drainBarrierRoute struct {
	info    *types.RouterInfo
	res     *drainBarrierResource
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (r *drainBarrierRoute) New(interface{}) types.IRouter {
	return &drainBarrierRoute{info: r.info, res: r.res, entered: r.entered, release: r.release, once: r.once}
}
func (r *drainBarrierRoute) Reset()                          {}
func (r *drainBarrierRoute) Parse(types.IRequest) error      { return nil }
func (r *drainBarrierRoute) Validation(types.IRequest) error { return nil }
func (r *drainBarrierRoute) Do(types.IRequest) (interface{}, error) {
	r.once.Do(func() { close(r.entered) })
	<-r.release
	return map[string]string{"state": r.res.useDuringRequest()}, nil
}
func (r *drainBarrierRoute) RouterInfo() *types.RouterInfo { return r.info }

func newDrainBarrierRoute(svcName, path, method, name string, res *drainBarrierResource, entered, release chan struct{}) *drainBarrierRoute {
	var once sync.Once
	r := &drainBarrierRoute{res: res, entered: entered, release: release, once: &once}
	r.info = &types.RouterInfo{
		Path:         path,
		Method:       method,
		PathType:     types.PublicType,
		ServiceName:  svcName,
		StructName:   "drainBarrierRoute",
		InstanceName: name,
	}
	r.info.SetInstance(r)
	return r
}

type drainBarrierService struct {
	name   string
	routes []types.IRouter
}

func (s *drainBarrierService) ServiceName() string      { return s.name }
func (s *drainBarrierService) Routers() []types.IRouter { return s.routes }

func TestWebServerConcurrentInFlightHTTPAndGRPCDrainBeforeResourceClose(t *testing.T) {
	root := t.TempDir()
	svcName := fmt.Sprintf("inflight-drain-%d", time.Now().UnixNano())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	res := &drainBarrierResource{
		state:        "alive",
		closeEntered: make(chan struct{}),
	}
	httpEntered := make(chan struct{})
	httpRelease := make(chan struct{})
	grpcEntered := make(chan struct{})
	grpcRelease := make(chan struct{})
	httpRoute := newDrainBarrierRoute(svcName, "/api/drain/barrier", http.MethodGet, "DrainBarrierHTTP", res, httpEntered, httpRelease)
	grpcRoute := newDrainBarrierRoute(svcName, "/api/drain/grpc", http.MethodPost, "DrainBarrierGRPC", res, grpcEntered, grpcRelease)

	svc := &drainBarrierService{
		name: svcName,
		routes: []types.IRouter{
			httpRoute,
			grpcRoute,
		},
	}
	cfg := newStableProcessTestConfig(t, root, svcName, httpPort, true)
	sc := router.NewServiceContextWithConfig(svc, cfg)
	require.NoError(t, sc.UseResource("shared-state", res))

	webServer := bareWebServer()
	webServer.prepareRunLifecycle()
	webServer.ViewPort = -1
	webServer.Port = httpPort
	webServer.saveConfig = func(*config.ServerConfig) error { return nil }
	webServer.AddServiceContext(sc)

	constructed, err := webServer.initializeServers([]*router.ServiceContext{sc})
	require.NoError(t, err)
	group := webServer.buildServiceGroup(constructed)
	webServer.runStarted.Store(true)
	go webServer.runServiceGroup(group)
	waitForLifecycleSignal(t, webServer.runReady, "WebServer runReady")
	require.Eventually(t, func() bool { return sc.IsRun() }, 3*time.Second, 10*time.Millisecond)

	var wg sync.WaitGroup
	httpErrCh := make(chan error, 1)
	grpcErrCh := make(chan error, 1)

	wg.Add(1)
	go func() {
		defer wg.Done()
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/drain/barrier", httpPort))
		if err != nil {
			httpErrCh <- err
			return
		}
		defer resp.Body.Close()
		var body struct {
			Data map[string]string `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			httpErrCh <- err
			return
		}
		if resp.StatusCode != http.StatusOK || body.Data["state"] != "alive" {
			httpErrCh <- fmt.Errorf("unexpected http response: status=%d state=%q", resp.StatusCode, body.Data["state"])
			return
		}
		httpErrCh <- nil
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		tr := grpctransport.New(config.GRPCTransportConfig{
			Security:   config.GRPCSecurityConfig{Mode: "insecure"},
			RPCTimeout: 5 * time.Second,
		})
		defer func() { _ = tr.Stop(context.Background()) }()
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(sc.Config.Transport.GRPC.Port))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		raw, err := tr.Send(ctx, &types.PayLoad{
			SourceService: "caller-svc",
			TargetService: svcName,
			TargetPath:    "/api/drain/grpc",
			Data:          []byte(`{}`),
		}, addr)
		if err != nil {
			grpcErrCh <- err
			return
		}
		if !strings.Contains(string(raw), `"alive"`) {
			grpcErrCh <- fmt.Errorf("unexpected grpc payload: %s", string(raw))
			return
		}
		grpcErrCh <- nil
	}()

	waitForLifecycleSignal(t, httpEntered, "in-flight HTTP handler entered")
	waitForLifecycleSignal(t, grpcEntered, "in-flight gRPC handler entered")

	// Ensure barriers cannot deadlock if a failure exits early.
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			close(httpRelease)
			close(grpcRelease)
		})
	}
	defer releaseAll()

	stopDone := make(chan struct{})
	go func() {
		webServer.Stop()
		close(stopDone)
	}()

	time.Sleep(80 * time.Millisecond)
	select {
	case <-res.closeEntered:
		releaseAll()
		wg.Wait()
		select {
		case <-stopDone:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("在途 HTTP/gRPC 请求完成前不得开始关闭托管资源")
	default:
	}

	releaseAll()
	wg.Wait()
	waitForLifecycleSignal(t, stopDone, "WebServer.Stop")

	require.NoError(t, <-httpErrCh)
	require.NoError(t, <-grpcErrCh)
	require.True(t, res.closed.Load(), "排空后托管资源必须关闭")
	require.NoError(t, sc.ShutdownError())

	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth.Close()
	binding, err := auth.Get(context.Background(), identity.InstanceKey(svcName, "instance-a"))
	require.NoError(t, err)
	require.True(t, binding.Released, "干净排空后必须释放 boot_owner")
}

func TestResolveShutdownForceQuitTimeout(t *testing.T) {
	tests := []struct {
		name     string
		override time.Duration
		env      string
		want     time.Duration
		wantErr  bool
	}{
		{name: "default", want: 25 * time.Second},
		{name: "env override", env: "45s", want: 45 * time.Second},
		{name: "env trimmed", env: " 50s ", want: 50 * time.Second},
		{name: "field overrides env", override: 35 * time.Second, env: "45s", want: 35 * time.Second},
		{name: "invalid env falls back", env: "not-a-duration", want: 25 * time.Second, wantErr: true},
		{name: "negative override falls back", override: -10 * time.Second, want: 25 * time.Second, wantErr: true},
		{name: "too small env falls back", env: "1s", want: 25 * time.Second, wantErr: true},
		{name: "exact min allowed", env: "2s", want: 2 * time.Second},
		{name: "too large env clamped", env: "10m", want: 5 * time.Minute, wantErr: true},
		{name: "too large override clamped", override: 9 * time.Minute, want: 5 * time.Minute, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveShutdownForceQuitTimeout(tc.override, func(key string) string {
				if key == EnvShutdownForceQuitTimeout {
					return tc.env
				}
				return ""
			})
			require.Equal(t, tc.want, got)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
	require.Equal(t, 20*time.Second, serviceContextShutdownBudget(25*time.Second))
	require.Equal(t, 45*time.Second, serviceContextShutdownBudget(50*time.Second))
	require.Equal(t, 4*time.Second, serviceContextShutdownBudget(5*time.Second))
	require.Equal(t, time.Second, serviceContextShutdownBudget(2*time.Second))
}

func TestWebServerAppliesShutdownForceQuitTimeoutBeforeGroupStart(t *testing.T) {
	var (
		mu         sync.Mutex
		events     []string
		configured time.Duration
	)
	prevHook := setProcTimeToForceQuit
	t.Cleanup(func() { setProcTimeToForceQuit = prevHook })
	setProcTimeToForceQuit = func(d time.Duration) {
		mu.Lock()
		configured = d
		events = append(events, "set-force-quit")
		mu.Unlock()
	}

	t.Setenv(EnvShutdownForceQuitTimeout, "38s")
	ws := bareWebServer()
	sc := newRollbackContext(fmt.Sprintf("force-quit-order-%d", time.Now().UnixNano()))
	ws.AddServiceContext(sc)

	groupServer := &orderedLifecycleGroupServer{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	group := ws.buildServiceGroup([]service.Service{groupServer})
	group.Add(service.WithStart(func() {
		mu.Lock()
		events = append(events, "group-start")
		mu.Unlock()
	}))

	ws.prepareRunLifecycle()
	ws.runStarted.Store(true)
	go ws.runServiceGroup(group)
	waitForLifecycleSignal(t, groupServer.started, "ServiceGroup Start")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 2
	}, 2*time.Second, 5*time.Millisecond)

	ws.Stop()
	waitForLifecycleSignal(t, ws.runDone, "runServiceGroup done")

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotConfigured := configured
	mu.Unlock()
	require.Equal(t, 38*time.Second, gotConfigured)
	require.Equal(t, []string{"set-force-quit", "group-start"}, gotEvents)
}
