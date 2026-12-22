package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/proc"
)

type lifecycleTestService struct{ name string }

func (s *lifecycleTestService) ServiceName() string      { return s.name }
func (s *lifecycleTestService) Routers() []types.IRouter { return nil }

func TestServerStopClosesListener(t *testing.T) {
	port := reserveTCPPort(t)
	service := &lifecycleTestService{name: "rest-lifecycle"}
	cfg := config.NewServiceDefaultConfig(service.name, port)
	cfg.Host = "127.0.0.1"
	ctx := &router.ServiceContext{
		Config:    cfg,
		StateChan: make(chan bool, 1),
		Service: &types.Service{
			Name:     service.name,
			Instance: service,
		},
	}
	ctx.Router = router.NewServiceRouter(ctx, service)
	server, err := NewServer(ctx, false, false)
	require.NoError(t, err)

	startDone := make(chan struct{})
	go func() {
		server.Start()
		close(startDone)
	}()
	waitForTCP(t, cfg.Host, port, true)

	server.Stop()
	server.Stop()
	waitForTCP(t, cfg.Host, port, false)

	// go-zero 的 StartWithOpts 在 listener 关闭后仍等待进程级 shutdown listener。
	// WebServer 是该生命周期的 owner；本测试显式触发进程协调器以回收 Start goroutine。
	proc.Shutdown()
	waitForDone(t, startDone, "REST Start")
	require.False(t, ctx.IsRun())
}

type restDrainResource struct {
	state        string
	closeEntered chan struct{}
	closeOnce    sync.Once
	closed       atomic.Bool
}

func (r *restDrainResource) Close(context.Context) error {
	r.closeOnce.Do(func() { close(r.closeEntered) })
	r.state = "closed"
	r.closed.Store(true)
	return nil
}

type restDrainRoute struct {
	info    *types.RouterInfo
	res     *restDrainResource
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (r *restDrainRoute) New(interface{}) types.IRouter {
	return &restDrainRoute{info: r.info, res: r.res, entered: r.entered, release: r.release, once: r.once}
}
func (r *restDrainRoute) Reset()                          {}
func (r *restDrainRoute) Parse(types.IRequest) error      { return nil }
func (r *restDrainRoute) Validation(types.IRequest) error { return nil }
func (r *restDrainRoute) Do(types.IRequest) (interface{}, error) {
	r.once.Do(func() { close(r.entered) })
	<-r.release
	return map[string]string{"state": r.res.state}, nil
}
func (r *restDrainRoute) RouterInfo() *types.RouterInfo { return r.info }

type restDrainService struct {
	name   string
	routes []types.IRouter
}

func (s *restDrainService) ServiceName() string      { return s.name }
func (s *restDrainService) Routers() []types.IRouter { return s.routes }

func TestServerStopDrainsInFlightHTTPBeforeClosingManagedResources(t *testing.T) {
	for _, bound := range []bool{true, false} {
		name := "unbound"
		if bound {
			name = "bound"
		}
		t.Run(name, func(t *testing.T) {
			port := reserveTCPPort(t)
			svcName := fmt.Sprintf("rest-drain-%s-%d", name, time.Now().UnixNano())
			res := &restDrainResource{state: "alive", closeEntered: make(chan struct{})}
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			route := &restDrainRoute{res: res, entered: entered, release: release, once: &once}
			route.info = &types.RouterInfo{
				Path:         "/api/rest/drain",
				Method:       http.MethodGet,
				PathType:     types.PublicType,
				ServiceName:  svcName,
				StructName:   "restDrainRoute",
				InstanceName: "RestDrainRoute",
			}
			route.info.SetInstance(route)

			service := &restDrainService{name: svcName, routes: []types.IRouter{route}}
			cfg := config.NewServiceDefaultConfig(svcName, port)
			cfg.Host = "127.0.0.1"
			cfg.Cluster.Mode = "off"
			cfg.MQ.Mode = "off"
			cfg.Transport.Internal = ""
			cfg.Transport.Fallback = nil
			sc := router.NewServiceContextWithConfig(service, cfg)
			require.NoError(t, sc.UseResource("rest-state", res))
			server, err := NewServer(sc, false, false)
			require.NoError(t, err)
			if bound {
				sc.SetHttpServer(server)
			}

			startDone := make(chan struct{})
			go func() {
				server.Start()
				close(startDone)
			}()
			waitForTCP(t, cfg.Host, port, true)

			var releaseOnce sync.Once
			releaseReq := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseReq()

			errCh := make(chan error, 1)
			go func() {
				client := &http.Client{Timeout: 5 * time.Second}
				resp, reqErr := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/rest/drain", port))
				if reqErr != nil {
					errCh <- reqErr
					return
				}
				defer resp.Body.Close()
				var body struct {
					Data map[string]string `json:"data"`
				}
				if decErr := json.NewDecoder(resp.Body).Decode(&body); decErr != nil {
					errCh <- decErr
					return
				}
				if resp.StatusCode != http.StatusOK || body.Data["state"] != "alive" {
					errCh <- fmt.Errorf("unexpected response status=%d state=%q", resp.StatusCode, body.Data["state"])
					return
				}
				errCh <- nil
			}()

			waitForDone(t, entered, "in-flight HTTP request entered")

			stopDone := make(chan struct{})
			go func() {
				server.Stop()
				close(stopDone)
			}()

			time.Sleep(80 * time.Millisecond)
			select {
			case <-res.closeEntered:
				releaseReq()
				t.Fatal("在途 HTTP 请求完成前不得关闭托管资源")
			default:
			}

			releaseReq()
			waitForDone(t, stopDone, "REST Stop")
			require.NoError(t, <-errCh)
			require.True(t, res.closed.Load())
			require.NoError(t, sc.ShutdownError())

			proc.Shutdown()
			waitForDone(t, startDone, "REST Start")
		})
	}
}

func reserveTCPPort(t *testing.T) int {
	t.Helper()
	for port := 30000; port < 40000; port++ {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		require.NoError(t, listener.Close())
		return port
	}
	t.Fatal("未找到满足 gRPC 默认推导范围的 REST 测试端口")
	return 0
}

func waitForTCP(t *testing.T, host string, port int, wantOpen bool) {
	t.Helper()
	address := net.JoinHostPort(host, strconv.Itoa(port))
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", address, 20*time.Millisecond)
		if err == nil {
			_ = conn.Close()
		}
		return (err == nil) == wantOpen
	}, 2*time.Second, 10*time.Millisecond)
}

func waitForDone(t *testing.T, done <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 %s 返回超时", name)
	}
}
