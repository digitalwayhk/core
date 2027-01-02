// 本文件验证 Core 自有 routeBreakerMiddleware 对 go-zero 原生 BreakerHandler 的接管姿态、
// 显式瞬态背压 503 豁免语义、普通 5xx/未豁免 503/panic 触发熔断、按路由隔离及可选 ResponseWriter 接口透传。
// 注意：严禁在本测试文件调用 proc.Shutdown()，避免污染同进程其他测试。
package rest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestConfigureRESTBreakerReplacesOnlyEnabledNativeBreaker(t *testing.T) {
	cfg := config.NewServiceDefaultConfig("breaker-cfg-test", 18090)
	require.True(t, cfg.Middlewares.Breaker)

	configured, enabled := configureRESTBreaker(cfg.RestConf)
	require.True(t, enabled)
	require.False(t, configured.Middlewares.Breaker)
	require.True(t, cfg.Middlewares.Breaker, "不得修改调用方持有的配置")

	cfg.Middlewares.Breaker = false
	configured, enabled = configureRESTBreaker(cfg.RestConf)
	require.False(t, enabled)
	require.False(t, configured.Middlewares.Breaker)
}

type breakerTestRouter struct {
	info        *types.RouterInfo
	doFunc      func(types.IRequest) (interface{}, error)
	respHandler func(http.ResponseWriter, *http.Request, types.IResponse)
	calls       *atomic.Int64
}

func (r *breakerTestRouter) New(interface{}) types.IRouter {
	cp := *r
	return &cp
}
func (r *breakerTestRouter) Reset()                          {}
func (r *breakerTestRouter) Parse(types.IRequest) error      { return nil }
func (r *breakerTestRouter) Validation(types.IRequest) error { return nil }
func (r *breakerTestRouter) Do(req types.IRequest) (interface{}, error) {
	if r.calls != nil {
		r.calls.Add(1)
	}
	if r.doFunc != nil {
		return r.doFunc(req)
	}
	return map[string]string{"status": "ok"}, nil
}
func (r *breakerTestRouter) RouterInfo() *types.RouterInfo { return r.info }

type breakerTestService struct {
	name   string
	routes []types.IRouter
}

func (s *breakerTestService) ServiceName() string      { return s.name }
func (s *breakerTestService) Routers() []types.IRouter { return s.routes }

func newBreakerTestContext(name string, port int, routes ...types.IRouter) *router.ServiceContext {
	svc := &breakerTestService{name: name, routes: routes}
	cfg := config.NewServiceDefaultConfig(name, port)
	cfg.Host = "127.0.0.1"
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "off"
	cfg.Transport.Internal = ""
	cfg.Transport.Fallback = nil
	sc := &router.ServiceContext{
		Config:  cfg,
		Service: &types.Service{Name: name, Instance: svc, Routers: routes},
	}
	sc.Router = router.NewServiceRouter(sc, svc)
	return sc
}

func newBreakerTestRoute(service, path string, calls *atomic.Int64, doFunc func(types.IRequest) (interface{}, error), respHandler func(http.ResponseWriter, *http.Request, types.IResponse)) *breakerTestRouter {
	r := &breakerTestRouter{doFunc: doFunc, respHandler: respHandler, calls: calls}
	r.info = &types.RouterInfo{
		Path:                path,
		Method:              http.MethodGet,
		PathType:            types.PublicType,
		ServiceName:         service,
		StructName:          "breakerTestRouter",
		InstanceName:        "Breaker-" + strings.ReplaceAll(path, "/", "-"),
		ResponseHandlerFunc: respHandler,
	}
	r.info.SetInstance(r)
	return r
}

func TestRouteBreakerMiddleware_ExemptsExplicitBackpressure503(t *testing.T) {
	t.Run("NewBackpressureError 50302 never trips breaker", func(t *testing.T) {
		var calls atomic.Int64
		route := newBreakerTestRoute("bp-svc", "/api/bp/std", &calls, func(types.IRequest) (interface{}, error) {
			return nil, types.NewBackpressureError("queue full", errors.New("ring saturated"))
		}, nil)
		sc := newBreakerTestContext("bp-svc", 18091, route)
		handler := securityHeaders(routeBreakerMiddleware(sc, "bp-svc", http.MethodGet, "/api/bp/std", RouteHandler(sc.Router)))

		for i := 0; i < 100; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/bp/std", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var body router.Response
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, types.PublicCodeBackpressure, body.ErrorCode)
			require.Equal(t, "queue full", body.ErrorMessage)
		}
		require.Equal(t, int64(100), calls.Load(), "显式背压 503 不得触发路由熔断拦截")
	})

	t.Run("WithBreakerExempt custom 503 never trips breaker", func(t *testing.T) {
		var calls atomic.Int64
		route := newBreakerTestRoute("bp-custom", "/api/bp/custom", &calls, func(types.IRequest) (interface{}, error) {
			return nil, types.NewPublicError(types.ErrorKindUnavailable, 50399, "busy", errors.New("shed")).WithBreakerExempt()
		}, nil)
		sc := newBreakerTestContext("bp-custom", 18092, route)
		handler := securityHeaders(routeBreakerMiddleware(sc, "bp-custom", http.MethodGet, "/api/bp/custom", RouteHandler(sc.Router)))

		for i := 0; i < 100; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/bp/custom", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		}
		require.Equal(t, int64(100), calls.Load())
	})

	t.Run("custom ResponseHandlerFunc preserves exempt mark", func(t *testing.T) {
		var calls atomic.Int64
		route := newBreakerTestRoute("bp-respfn", "/api/bp/respfn", &calls, func(types.IRequest) (interface{}, error) {
			return nil, types.NewBackpressureError("overloaded", errors.New("backpressure"))
		}, func(w http.ResponseWriter, _ *http.Request, _ types.IResponse) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		sc := newBreakerTestContext("bp-respfn", 18093, route)
		handler := securityHeaders(routeBreakerMiddleware(sc, "bp-respfn", http.MethodGet, "/api/bp/respfn", RouteHandler(sc.Router)))

		for i := 0; i < 100; i++ {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/bp/respfn", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			handler.ServeHTTP(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		}
		require.Equal(t, int64(100), calls.Load())
	})

	t.Run("hmacPublicError preserves backpressure exemption safely", func(t *testing.T) {
		publicErr := hmacPublicError(types.NewBackpressureError("private internal reason", errors.New("secret-cause")))
		contract := types.ResolvePublicError(publicErr)
		require.Equal(t, types.ErrorKindUnavailable, contract.Kind)
		require.Equal(t, types.PublicCodeBackpressure, contract.Code)
		require.Equal(t, 503, contract.HTTPStatus)
		require.True(t, contract.BreakerExempt)
		require.NotContains(t, contract.Message, "secret-cause")
		require.NotContains(t, contract.Message, "private internal reason")
	})
}

func TestRouteBreakerMiddleware_TripsOnNormal5xxUnexempt503AndPanic(t *testing.T) {
	t.Run("normal 500 trips breaker and returns JSON 503 with security headers", func(t *testing.T) {
		var calls atomic.Int64
		route := newBreakerTestRoute("trip-500", "/api/trip/500", &calls, func(types.IRequest) (interface{}, error) {
			return nil, errors.New("database down")
		}, nil)
		sc := newBreakerTestContext("trip-500", 18094, route)
		handler := securityHeaders(routeBreakerMiddleware(sc, "trip-500", http.MethodGet, "/api/trip/500", RouteHandler(sc.Router)))

		drops := 0
		var droppedRec *httptest.ResponseRecorder
		for i := 0; i < 150; i++ {
			before := calls.Load()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/trip/500", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			handler.ServeHTTP(rec, req)
			if calls.Load() == before {
				drops++
				droppedRec = rec
			}
		}
		require.Greater(t, drops, 0, "连续普通 500 必须触发路由熔断")
		require.NotNil(t, droppedRec)
		require.Equal(t, http.StatusServiceUnavailable, droppedRec.Code)
		require.Equal(t, "nosniff", droppedRec.Header().Get("X-Content-Type-Options"))
		require.Equal(t, "no-referrer", droppedRec.Header().Get("Referrer-Policy"))
		require.Equal(t, "DENY", droppedRec.Header().Get("X-Frame-Options"))
		var errResp ErrorResponse
		require.NoError(t, json.Unmarshal(droppedRec.Body.Bytes(), &errResp))
		require.False(t, errResp.Success)
		require.Equal(t, types.PublicCodeUnavailable, errResp.Code)
	})

	t.Run("500 with WithBreakerExempt still trips breaker", func(t *testing.T) {
		var calls atomic.Int64
		route := newBreakerTestRoute("trip-500-ex", "/api/trip/500-ex", &calls, func(types.IRequest) (interface{}, error) {
			return nil, types.NewPublicError(types.ErrorKindInternal, 0, "", errors.New("boom")).WithBreakerExempt()
		}, nil)
		sc := newBreakerTestContext("trip-500-ex", 18095, route)
		handler := securityHeaders(routeBreakerMiddleware(sc, "trip-500-ex", http.MethodGet, "/api/trip/500-ex", RouteHandler(sc.Router)))

		drops := 0
		for i := 0; i < 150; i++ {
			before := calls.Load()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/trip/500-ex", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			handler.ServeHTTP(rec, req)
			if calls.Load() == before {
				drops++
			}
		}
		require.Greater(t, drops, 0, "误标豁免的 500 仍必须触发熔断")
	})

	t.Run("unexempt 503 codes and raw 503 trip breaker", func(t *testing.T) {
		cases := []struct {
			name string
			next func(*atomic.Int64) http.Handler
		}{
			{
				name: "code 50300",
				next: func(calls *atomic.Int64) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls.Add(1)
						writePublicErrorContract(w, types.ResolvePublicError(types.NewPublicError(types.ErrorKindUnavailable, types.PublicCodeUnavailable, "", nil)))
					})
				},
			},
			{
				name: "code 50301",
				next: func(calls *atomic.Int64) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls.Add(1)
						writePublicErrorContract(w, types.ResolvePublicError(types.NewPublicError(types.ErrorKindUnavailable, types.PublicCodeAuthDependencyUnavailable, "", nil)))
					})
				},
			},
			{
				name: "raw WriteHeader 503",
				next: func(calls *atomic.Int64) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls.Add(1)
						w.WriteHeader(http.StatusServiceUnavailable)
					})
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int64
				handler := routeBreakerMiddleware(nil, "trip-503", http.MethodGet, "/api/trip/"+tc.name, tc.next(&calls))
				drops := 0
				for i := 0; i < 150; i++ {
					before := calls.Load()
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/api/trip/503", nil)
					handler.ServeHTTP(rec, req)
					if calls.Load() == before {
						drops++
					}
				}
				require.Greater(t, drops, 0, "未豁免 503（%s）必须触发熔断", tc.name)
			})
		}
	})

	t.Run("exempt 503 does not mask real 500s in same window", func(t *testing.T) {
		var calls atomic.Int64
		var mode atomic.Int32 // 0=exempt 503, 1=500
		handler := routeBreakerMiddleware(nil, "trip-mixed", http.MethodGet, "/api/trip/mixed", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			if mode.Load() == 0 {
				writePublicErrorContract(w, types.ResolvePublicError(types.NewBackpressureError("queue full", nil)))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))

		// 穿插 50 次 500 与 100 次豁免 503：若豁免 503 错调 Accept，会稀释失败率导致不熔断。
		drops := 0
		for i := 0; i < 150; i++ {
			if i%3 == 0 {
				mode.Store(1)
			} else {
				mode.Store(0)
			}
			before := calls.Load()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/trip/mixed", nil))
			if calls.Load() == before {
				drops++
			}
		}
		require.Greater(t, drops, 0, "豁免 503 为中性样本，不得掩盖同窗口真实 500")
	})

	t.Run("recovered panic and escaping panic both trip breaker", func(t *testing.T) {
		var recCalls atomic.Int64
		panicRoute := newBreakerTestRoute("trip-panic", "/api/trip/panic", &recCalls, func(types.IRequest) (interface{}, error) {
			panic("router boom")
		}, nil)
		sc := newBreakerTestContext("trip-panic", 18096, panicRoute)
		recHandler := routeBreakerMiddleware(sc, "trip-panic", http.MethodGet, "/api/trip/panic", RouteHandler(sc.Router))
		recDrops := 0
		for i := 0; i < 150; i++ {
			before := recCalls.Load()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/trip/panic", nil)
			req.RemoteAddr = "203.0.113.10:1234"
			recHandler.ServeHTTP(rec, req)
			if recCalls.Load() == before {
				recDrops++
			}
		}
		require.Greater(t, recDrops, 0, "RouterInfo.Exec recover 后返回 500 必须触发熔断")

		var escCalls atomic.Int64
		escHandler := routeBreakerMiddleware(nil, "trip-esc", http.MethodGet, "/api/trip/esc", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			escCalls.Add(1)
			panic("escaped boom")
		}))
		escDrops := 0
		for i := 0; i < 150; i++ {
			before := escCalls.Load()
			rec := httptest.NewRecorder()
			func() {
				defer func() { _ = recover() }()
				escHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/trip/esc", nil))
			}()
			if escCalls.Load() == before {
				escDrops++
			}
		}
		require.Greater(t, escDrops, 0, "直接逃逸 panic 必须调用 promise.Reject 触发熔断")
	})
}

func TestRouteBreakerMiddleware_ConfigToggleAndPerRouteIsolation(t *testing.T) {
	t.Run("Middlewares.Breaker=false disables route breaker", func(t *testing.T) {
		port := reserveTCPPort(t)
		var calls atomic.Int64
		svcName := fmt.Sprintf("brk-off-%d", time.Now().UnixNano())
		failRoute := newBreakerTestRoute(svcName, "/api/brkoff/fail", &calls, func(types.IRequest) (interface{}, error) {
			return nil, errors.New("always 500")
		}, nil)
		sc := newBreakerTestContext(svcName, port, failRoute)
		sc.Config.Middlewares.Breaker = false
		srv, err := NewServer(sc, false, false)
		require.NoError(t, err)
		t.Cleanup(srv.Stop)
		go srv.Start()
		waitForTCP(t, sc.Config.Host, port, true)

		client := &http.Client{Timeout: 3 * time.Second}
		for i := 0; i < 100; i++ {
			resp, reqErr := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/brkoff/fail", port))
			require.NoError(t, reqErr)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		}
		require.Equal(t, int64(100), calls.Load())
	})

	t.Run("default enabled breaker isolates routes and exempts backpressure", func(t *testing.T) {
		port := reserveTCPPort(t)
		var failCalls, okCalls, bpCalls atomic.Int64
		svcName := fmt.Sprintf("brk-on-%d", time.Now().UnixNano())
		failRoute := newBreakerTestRoute(svcName, "/api/brkon/fail", &failCalls, func(types.IRequest) (interface{}, error) {
			return nil, errors.New("always 500")
		}, nil)
		okRoute := newBreakerTestRoute(svcName, "/api/brkon/ok", &okCalls, func(types.IRequest) (interface{}, error) {
			return map[string]string{"ok": "1"}, nil
		}, nil)
		bpRoute := newBreakerTestRoute(svcName, "/api/brkon/bp", &bpCalls, func(types.IRequest) (interface{}, error) {
			return nil, types.NewBackpressureError("queue full", nil)
		}, nil)
		sc := newBreakerTestContext(svcName, port, failRoute, okRoute, bpRoute)
		require.True(t, sc.Config.Middlewares.Breaker)
		srv, err := NewServer(sc, false, false)
		require.NoError(t, err)
		t.Cleanup(srv.Stop)
		go srv.Start()
		waitForTCP(t, sc.Config.Host, port, true)

		client := &http.Client{Timeout: 3 * time.Second}
		failDrops := 0
		for i := 0; i < 150; i++ {
			before := failCalls.Load()
			resp, reqErr := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/brkon/fail", port))
			require.NoError(t, reqErr)
			_ = resp.Body.Close()
			if failCalls.Load() == before {
				failDrops++
				require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			}
		}
		require.Greater(t, failDrops, 0, "失败路由必须触发熔断")

		for i := 0; i < 10; i++ {
			resp, reqErr := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/brkon/ok", port))
			require.NoError(t, reqErr)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
		}
		require.Equal(t, int64(10), okCalls.Load(), "失败路由熔断不得影响健康路由")

		for i := 0; i < 100; i++ {
			resp, reqErr := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/brkon/bp", port))
			require.NoError(t, reqErr)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		}
		require.Equal(t, int64(100), bpCalls.Load(), "背压路由不得触发熔断")
	})
}

type optionalInterfaceRecorder struct {
	*httptest.ResponseRecorder
	flushed  bool
	hijacked bool
	readFrom int64
}

func (r *optionalInterfaceRecorder) Flush() { r.flushed = true }
func (r *optionalInterfaceRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	r.hijacked = true
	return nil, nil, nil
}
func (r *optionalInterfaceRecorder) ReadFrom(src io.Reader) (int64, error) {
	n, err := io.Copy(r.ResponseRecorder, src)
	r.readFrom += n
	return n, err
}

func TestBreakerResponseWriterForwardsOptionalInterfaces(t *testing.T) {
	base := &optionalInterfaceRecorder{ResponseRecorder: httptest.NewRecorder()}
	w := &breakerResponseWriter{ResponseWriter: base, code: http.StatusOK}

	require.Same(t, base, w.Unwrap())
	w.Flush()
	require.True(t, base.flushed)

	_, _, err := w.Hijack()
	require.NoError(t, err)
	require.True(t, base.hijacked)
	require.Equal(t, http.StatusSwitchingProtocols, w.code)

	n, err := w.ReadFrom(bytes.NewBufferString("hello"))
	require.NoError(t, err)
	require.Equal(t, int64(5), n)
	require.Equal(t, int64(5), base.readFrom)

	// 确认 context 校验未损坏且没有遗漏导入
	require.NoError(t, context.Background().Err())
}
