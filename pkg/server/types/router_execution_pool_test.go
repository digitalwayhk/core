package types

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
)

type panicExecutionRouter struct{}

func (*panicExecutionRouter) Parse(IRequest) error             { return nil }
func (*panicExecutionRouter) Validation(IRequest) error        { return nil }
func (*panicExecutionRouter) RouterInfo() *RouterInfo          { return nil }
func (*panicExecutionRouter) Do(IRequest) (interface{}, error) { panic("boom") }

func TestRouterInfoExecDoPanicReturnsSafeResponse(t *testing.T) {
	info := &RouterInfo{Path: "/api/test/panic", ServiceName: "test"}
	response := info.ExecDo(&panicExecutionRouter{}, &shardTestRequest{})
	if response == nil {
		t.Fatal("ExecDo 捕获 panic 后必须返回安全错误响应，不能返回 nil")
	}
}

type plainPoolRouter struct {
	marker byte
}

func (*plainPoolRouter) Parse(IRequest) error             { return nil }
func (*plainPoolRouter) Validation(IRequest) error        { return nil }
func (*plainPoolRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*plainPoolRouter) RouterInfo() *RouterInfo          { return nil }

func TestChannelPoolGetPutUsesSamePool(t *testing.T) {
	info := &RouterInfo{Path: "/api/test/pool", ServiceName: "test"}
	info.SetInstance(&plainPoolRouter{})

	first := info.New()
	info.putRouter(first)
	second := info.New()

	if first != second {
		t.Fatal("RouterInfo 归还和获取必须使用同一个有界对象池")
	}
}

func TestRouterInfoConcurrentFirstBorrowUsesBoundedPool(t *testing.T) {
	const borrowers, capacity = 32, 4
	info := &RouterInfo{Path: "/api/test/cold-pool", ServiceName: "test", PoolSize: capacity}
	factoryCalls.Store(0)
	info.SetInstance(&factoryPoolRouter{})
	info.Freeze("test")
	require.Nil(t, info.channelPool.Load(), "注册路由时应保留池的按需初始化")

	start := make(chan struct{})
	requests := make(chan IRouter, borrowers)
	var workers sync.WaitGroup
	for range borrowers {
		workers.Go(func() {
			<-start
			requests <- info.New()
		})
	}
	close(start)
	workers.Wait()
	close(requests)

	borrowed := make(map[IRouter]bool, borrowers)
	for req := range requests {
		require.NotNil(t, req)
		require.False(t, borrowed[req], "活跃请求应各自持有独立实例")
		borrowed[req] = true
		info.putRouter(req)
	}
	for range capacity {
		require.True(t, borrowed[info.New()], "容量内的请求实例应被复用")
	}
	require.False(t, borrowed[info.New()], "池满时应丢弃多余的归还实例")
	require.EqualValues(t, borrowers+1, factoryCalls.Load())
}

func BenchmarkRouterInfoPoolBorrowReturn(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		name := "Serial"
		if parallel {
			name = "Parallel"
		}
		b.Run(name, func(b *testing.B) {
			info := &RouterInfo{Path: "/api/test/pool-bench", ServiceName: "test", PoolSize: 32}
			info.SetInstance(&plainPoolRouter{})
			info.Freeze("test")
			info.putRouter(info.New())
			b.ReportAllocs()
			b.ResetTimer()
			if parallel {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						info.putRouter(info.New())
					}
				})
				return
			}
			for range b.N {
				info.putRouter(info.New())
			}
		})
	}
}

var resetCalls atomic.Int32
var cleanCalls atomic.Int32

type lifecyclePoolRouter struct{}

func (*lifecyclePoolRouter) Parse(IRequest) error             { return nil }
func (*lifecyclePoolRouter) Validation(IRequest) error        { return nil }
func (*lifecyclePoolRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*lifecyclePoolRouter) RouterInfo() *RouterInfo          { return nil }
func (*lifecyclePoolRouter) Reset()                           { resetCalls.Add(1) }
func (*lifecyclePoolRouter) Clean()                           { cleanCalls.Add(1) }

func TestChannelPoolUsesResetAndCleanContracts(t *testing.T) {
	resetCalls.Store(0)
	cleanCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/pool-lifecycle", ServiceName: "test"}
	info.SetInstance(&lifecyclePoolRouter{})

	router := info.New()
	if got := resetCalls.Load(); got != 1 {
		t.Fatalf("首次取出后 Reset 调用次数 = %d，期望 1", got)
	}
	info.putRouter(router)
	if got := cleanCalls.Load(); got != 1 {
		t.Fatalf("归还前 Clean 调用次数 = %d，期望 1", got)
	}
	_ = info.New()
	if got := resetCalls.Load(); got != 2 {
		t.Fatalf("复用取出后 Reset 调用次数 = %d，期望 2", got)
	}
}

var factoryCalls atomic.Int32
var factoryProductCleanCalls atomic.Int32

type factoryPoolRouter struct{}

func (*factoryPoolRouter) Parse(IRequest) error             { return nil }
func (*factoryPoolRouter) Validation(IRequest) error        { return nil }
func (*factoryPoolRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*factoryPoolRouter) RouterInfo() *RouterInfo          { return nil }
func (*factoryPoolRouter) New(interface{}) IRouter {
	factoryCalls.Add(1)
	return &factoryPoolProduct{}
}

type factoryPoolProduct struct {
	marker byte
	Count  int
}

func (*factoryPoolProduct) Parse(IRequest) error             { return nil }
func (*factoryPoolProduct) Validation(IRequest) error        { return nil }
func (*factoryPoolProduct) Do(IRequest) (interface{}, error) { return nil, nil }
func (*factoryPoolProduct) RouterInfo() *RouterInfo          { return nil }
func (*factoryPoolProduct) Clean()                           { factoryProductCleanCalls.Add(1) }

func TestChannelPoolPoolsFactoryResult(t *testing.T) {
	factoryCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/factory-pool", ServiceName: "test"}
	info.SetInstance(&factoryPoolRouter{})

	first := info.New()
	info.putRouter(first)
	second := info.New()

	if first != second {
		t.Fatal("IRouterFactory 最终请求实例应由 RouterInfo 对象池复用")
	}
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("IRouterFactory.New 调用次数 = %d，期望 1", got)
	}
}

func TestRouterInfoSubscriptionInstanceDoesNotUseRequestPool(t *testing.T) {
	factoryCalls.Store(0)
	factoryProductCleanCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/subscription", ServiceName: "test"}
	info.SetInstance(&factoryPoolRouter{})

	subscription := info.NewSubscription()
	info.releaseSubscription(subscription)
	require.Nil(t, info.channelPool.Load(), "长订阅不能初始化请求池")
	request := info.New()

	if subscription == request {
		t.Fatal("WebSocket 订阅实例不得进入短期请求对象池")
	}
	if got := factoryCalls.Load(); got != 2 {
		t.Fatalf("IRouterFactory.New 调用次数 = %d，期望订阅和请求各创建一次", got)
	}
	if got := factoryProductCleanCalls.Load(); got != 1 {
		t.Fatalf("订阅释放时 Clean 调用次数 = %d，期望 1", got)
	}
}

func TestRouterInfoParseSubscriptionFailureCleansAndDropsInstance(t *testing.T) {
	factoryCalls.Store(0)
	factoryProductCleanCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/subscription-parse-failure", ServiceName: "test"}
	info.SetInstance(&factoryPoolRouter{})

	_, err := info.ParseSubscription(map[string]interface{}{"Count": "invalid"})
	require.Error(t, err)
	request := info.New()

	if got := factoryProductCleanCalls.Load(); got != 1 {
		t.Fatalf("订阅解析失败时 Clean 调用次数 = %d，期望 1", got)
	}
	if got := factoryCalls.Load(); got != 2 {
		t.Fatalf("订阅解析失败后请求应创建新实例，工厂调用次数 = %d，期望 2", got)
	}
	require.NotNil(t, request)
}

func TestRouterInfoParseNewFailureReturnsRequestToPool(t *testing.T) {
	factoryCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/parse-failure", ServiceName: "test"}
	info.SetInstance(&factoryPoolRouter{})

	_, err := info.ParseNew(map[string]interface{}{"Count": "invalid"})
	require.Error(t, err)
	_ = info.New()

	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("解析失败后 IRouterFactory.New 调用次数 = %d，期望已取得实例被归还", got)
	}
}

func TestRouterInfoExecDoReturnsRequestToPool(t *testing.T) {
	info := &RouterInfo{Path: "/api/test/exec-do", ServiceName: "test"}
	info.SetInstance(&plainPoolRouter{})

	router := info.New()
	response := info.ExecDo(router, &shardTestRequest{})
	require.NotNil(t, response)
	reused := info.New()

	if reused != router {
		t.Fatal("ExecDo 完成后必须归还短期请求实例")
	}
}

func TestRouterInfoExecReturnsRequestToPoolDuringInitialization(t *testing.T) {
	config.BeginServerInitialization()
	t.Cleanup(config.EndServerInitialization)
	factoryCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/initializing-exec", ServiceName: "test"}
	info.SetInstance(&factoryPoolRouter{})

	require.NotNil(t, info.Exec(&shardTestRequest{}))
	require.NotNil(t, info.New())

	require.Equal(t, int32(1), factoryCalls.Load(), "初始化期 Exec 完成后应归还请求实例")
}

var initializationParseFactoryCalls atomic.Int32

type initializationParseFactoryRouter struct{}

func (*initializationParseFactoryRouter) Parse(IRequest) error             { return nil }
func (*initializationParseFactoryRouter) Validation(IRequest) error        { return nil }
func (*initializationParseFactoryRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*initializationParseFactoryRouter) RouterInfo() *RouterInfo          { return nil }
func (*initializationParseFactoryRouter) New(interface{}) IRouter {
	initializationParseFactoryCalls.Add(1)
	return &initializationParseFailureRouter{}
}

type initializationParseFailureRouter struct{}

func (*initializationParseFailureRouter) Parse(IRequest) error { return errors.New("parse failed") }
func (*initializationParseFailureRouter) Validation(IRequest) error {
	return nil
}
func (*initializationParseFailureRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*initializationParseFailureRouter) RouterInfo() *RouterInfo          { return nil }

func TestRouterInfoExecParseFailureReturnsRequestToPoolDuringInitialization(t *testing.T) {
	config.BeginServerInitialization()
	t.Cleanup(config.EndServerInitialization)
	initializationParseFactoryCalls.Store(0)
	info := &RouterInfo{Path: "/api/test/initializing-parse-failure", ServiceName: "test"}
	info.SetInstance(&initializationParseFactoryRouter{})

	require.NotNil(t, info.Exec(&shardTestRequest{}))
	require.NotNil(t, info.New())

	require.Equal(t, int32(1), initializationParseFactoryCalls.Load(), "初始化期 Parse 失败后应归还请求实例")
}

func TestRouterInfoExecRejectsFrozenMetadataMutationBeforeCreatingRequest(t *testing.T) {
	factoryCalls.Store(0)
	info := &RouterInfo{
		Path:        "/api/test/frozen-exec",
		ServiceName: "test",
		Method:      "POST",
		PathType:    PublicType,
	}
	info.SetInstance(&factoryPoolRouter{})
	info.Freeze("test")
	info.Auth = true

	require.PanicsWithValue(t, "router metadata changed after registration", func() {
		info.Exec(&shardTestRequest{})
	})
	require.Zero(t, factoryCalls.Load(), "冻结校验必须发生在创建请求实例之前")
}

func TestRouterInfoExecDoRejectsFrozenMetadataMutationAndReturnsRequest(t *testing.T) {
	const originalPath = "/api/test/frozen-exec-do"
	info := &RouterInfo{
		Path:        originalPath,
		ServiceName: "test",
		Method:      "POST",
		PathType:    PublicType,
	}
	info.SetInstance(&plainPoolRouter{})
	info.Freeze("test")
	requestRouter := info.New()
	info.Path = "/api/test/changed"

	require.PanicsWithValue(t, "router metadata changed after registration", func() {
		info.ExecDo(requestRouter, &shardTestRequest{})
	})

	info.Path = originalPath
	require.Same(t, requestRouter, info.New(), "ExecDo 冻结校验失败后仍应归还请求实例")
}

type embeddedPoolArgs struct {
	ServiceName string
	Nested      struct {
		Depth int
		Label string
	}
	Owner *plainPoolRouter
}

type embeddedPoolRouter struct {
	embeddedPoolArgs
	Nested struct {
		Inner struct {
			Note string
		}
	}
}

func (*embeddedPoolRouter) Parse(IRequest) error             { return nil }
func (*embeddedPoolRouter) Validation(IRequest) error        { return nil }
func (*embeddedPoolRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (*embeddedPoolRouter) RouterInfo() *RouterInfo          { return nil }

func TestRouterInfoGenericResetClearsAnonymousAndNestedStructFieldsWhileKeepingEmbeddedPointers(t *testing.T) {
	info := &RouterInfo{Path: "/api/test/embedded-reset", ServiceName: "test"}
	owner := &plainPoolRouter{marker: 7}
	r := &embeddedPoolRouter{}
	r.ServiceName = "stale-service"
	r.embeddedPoolArgs.Nested.Depth = 3
	r.embeddedPoolArgs.Nested.Label = "stale"
	r.Owner = owner
	r.Nested.Inner.Note = "sensitive"

	info.genericReset(r)

	require.Empty(t, r.ServiceName)
	require.Zero(t, r.embeddedPoolArgs.Nested.Depth)
	require.Empty(t, r.embeddedPoolArgs.Nested.Label)
	require.Empty(t, r.Nested.Inner.Note)
	require.Same(t, owner, r.Owner, "embedded pointer references must not be wiped during genericReset")
}
