package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type resolverTestTransport struct {
	targetAddress  string
	targetEndpoint string
	targets        []string
}

func (*resolverTestTransport) Name() string                                          { return "resolver-test" }
func (*resolverTestTransport) Start(context.Context) error                           { return nil }
func (*resolverTestTransport) Stop(context.Context) error                            { return nil }
func (*resolverTestTransport) Supports(context.Context, *types.PayLoad, string) bool { return true }
func (*resolverTestTransport) Health(context.Context, string) error                  { return nil }
func (t *resolverTestTransport) Send(_ context.Context, payload *types.PayLoad, target string) ([]byte, error) {
	t.targetAddress = payload.TargetAddress
	t.targetEndpoint = target
	t.targets = append(t.targets, payload.TargetAddress)
	return json.Marshal(&Response{Success: true, Data: "remote"})
}

type resolverTestSelector struct{ transport *resolverTestTransport }

func (s *resolverTestSelector) Select(_ context.Context, _ *types.PayLoad, endpoints transport.TransportEndpoints) (transport.Selection, error) {
	return transport.Selection{Transport: s.transport, Endpoint: endpoints.HTTP}, nil
}

type resolverTestAPI struct{ info *types.RouterInfo }

var _ types.IRequestKeyedServiceCaller = (*Request)(nil)

func (*resolverTestAPI) Parse(types.IRequest) error             { return nil }
func (*resolverTestAPI) Validation(types.IRequest) error        { return nil }
func (*resolverTestAPI) Do(types.IRequest) (interface{}, error) { return nil, nil }
func (a *resolverTestAPI) RouterInfo() *types.RouterInfo        { return a.info }

func newResolverTestAPI(service string) *resolverTestAPI {
	api := &resolverTestAPI{}
	api.info = &types.RouterInfo{
		Path: "/api/servermanage/queryrouters", ServiceName: service,
		PathType: types.ServerManagerType, Method: http.MethodPost,
		StructName: "QueryRouters", InstanceName: "QueryRouters",
	}
	api.info.SetInstance(api)
	return api
}

func TestServiceResolverPrefersLocalContext(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	local := &ServiceContext{
		Service: &types.Service{Name: "orders"},
		Config:  config.NewServiceDefaultConfig("orders", 8080),
	}
	resolver := NewServiceResolver(provider, func(serviceName string) *ServiceContext {
		if serviceName == "orders" {
			return local
		}
		return nil
	})
	defer resolver.Close()

	target, err := resolver.Resolve(context.Background(), "orders")
	require.NoError(t, err)
	assert.Same(t, local, target.Local)
	assert.Equal(t, "orders", target.Info.TargetService)
}

func TestServiceResolverRoundRobinsRunningNodes(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
			ID: fmt.Sprintf("orders-%d", i), ServiceName: "orders",
			DataCenterID: 1, MachineID: int64(i),
			Address: fmt.Sprintf("order-%d", i), Port: 8080,
		}))
	}
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	first, err := resolver.Resolve(ctx, "orders")
	require.NoError(t, err)
	second, err := resolver.Resolve(ctx, "orders")
	require.NoError(t, err)

	assert.NotEqual(t, first.NodeID, second.NodeID)
	assert.ElementsMatch(t, []string{"order-1", "order-2"}, []string{first.Info.TargetAddress, second.Info.TargetAddress})
}

// 同一市场 key 的同步调用必须稳定落到同一服务实例。
func TestServiceResolverResolveWithKeyPinsCallsToOneNode(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
			ID: fmt.Sprintf("positions-%d", i), ServiceName: "positions",
			DataCenterID: 1, MachineID: int64(i),
			Address: fmt.Sprintf("position-%d", i), Port: 8080,
		}))
	}
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	first, err := resolver.ResolveWithKey(ctx, "positions", "market:BTCUSDT")
	require.NoError(t, err)
	for range 20 {
		resolved, err := resolver.ResolveWithKey(ctx, "positions", "market:BTCUSDT")
		require.NoError(t, err)
		assert.Equal(t, first.NodeID, resolved.NodeID)
	}
}

// 显式 keyed 调用缺少 key 时必须失败，不能静默退回轮询。
func TestServiceResolverResolveWithKeyRejectsEmptyKey(t *testing.T) {
	resolver := NewServiceResolver(nil, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	_, err := resolver.ResolveWithKey(context.Background(), "positions", " ")
	require.Error(t, err)
}

// Keyed 解析必须基于完整集群成员，不能因调用发生在目标服务进程内就永远选本机。
func TestServiceResolverResolveWithKeyIncludesLocalInstanceInClusterHash(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	serviceName := fmt.Sprintf("positions-keyed-owner-%d", time.Now().UnixNano())
	nodes := []*cluster.NodeInfo{
		{ID: "position-a", ServiceName: serviceName, DataCenterID: 1, MachineID: 1, Address: "position-a", Port: 8080},
		{ID: "position-b", ServiceName: serviceName, DataCenterID: 1, MachineID: 2, Address: "position-b", Port: 8080},
	}
	for _, node := range nodes {
		require.NoError(t, provider.Register(ctx, node))
	}
	local := &ServiceContext{ServiceInstanceID: "position-a", Config: &config.ServerConfig{}}
	resolver := NewServiceResolver(provider, func(name string) *ServiceContext {
		if name == serviceName {
			return local
		}
		return nil
	})
	defer resolver.Close()
	key := "market:77"
	want, err := cluster.NewConsistentHashBalancer().Pick(ctx, nodes, cluster.BalanceHint{HashKey: key})
	require.NoError(t, err)

	resolved, err := resolver.ResolveWithKey(ctx, serviceName, key)
	require.NoError(t, err)
	assert.Equal(t, want.ID, resolved.NodeID)
}

func TestServiceContextOwnsServiceKeyUsesResolverOwner(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	serviceName := fmt.Sprintf("trades-keyed-owner-%d", time.Now().UnixNano())
	instanceA := "trades-instance-a"
	instanceB := "trades-instance-b"
	nodes := []*cluster.NodeInfo{
		{ID: serviceName + "-1-1-" + instanceA, ServiceName: serviceName, ServiceInstanceID: instanceA, DataCenterID: 1, MachineID: 1, Address: "trade-a", Port: 8080},
		{ID: serviceName + "-1-2-" + instanceB, ServiceName: serviceName, ServiceInstanceID: instanceB, DataCenterID: 1, MachineID: 2, Address: "trade-b", Port: 8080},
	}
	for _, node := range nodes {
		require.NoError(t, provider.Register(ctx, node))
	}
	owner, err := cluster.NewConsistentHashBalancer().Pick(ctx, nodes, cluster.BalanceHint{HashKey: "market:77"})
	require.NoError(t, err)
	sc := &ServiceContext{
		Service:           &types.Service{Name: serviceName},
		ServiceInstanceID: owner.ServiceInstanceID,
		ServiceResolver:   NewServiceResolver(provider, func(string) *ServiceContext { return nil }),
	}
	defer sc.ServiceResolver.Close()

	owned, err := sc.OwnsServiceKey(ctx, serviceName, "market:77")
	require.NoError(t, err)
	assert.True(t, owned)
	sc.ServiceInstanceID = "not-the-owner"
	owned, err = sc.OwnsServiceKey(ctx, serviceName, "market:77")
	require.NoError(t, err)
	assert.False(t, owned)
}

func TestServiceResolverFailsClosedWithoutHealthyNode(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	_, err := resolver.Resolve(context.Background(), "orders")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
}

func TestServiceContextCallTargetNodeBypassesResolver(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: "orders-resolver", ServiceName: "orders", Address: "resolver.internal", Port: 8080,
		Status: cluster.NodeStatusRunning,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	transport := &resolverTestTransport{}
	sc := &ServiceContext{
		Service:           &types.Service{Name: "exchange"},
		Config:            config.NewServiceDefaultConfig("exchange", 8080),
		ServiceResolver:   resolver,
		TransportSelector: &resolverTestSelector{transport: transport},
	}

	_, err := sc.CallTargetNode(context.Background(), "trace", newResolverTestAPI("orders"), &types.TargetInfo{
		TargetService: "orders", TargetAddress: "exact.internal", TargetPort: 18080, TargetGRPCPort: 19090,
	})
	require.NoError(t, err)
	assert.Equal(t, "exact.internal", transport.targetAddress)
	assert.Equal(t, "http://exact.internal:18080", transport.targetEndpoint)
}

func TestRequestGetTargetServerInfoUsesServiceResolver(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: "orders-remote", ServiceName: "orders",
		DataCenterID: 1, MachineID: 3,
		Address: "orders.internal", Port: 8080, GRPCPort: 19090,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	req := &Request{service: &ServiceContext{ServiceResolver: resolver}}

	target := req.GetTargetServerInfo("orders")
	require.NotNil(t, target)
	assert.Equal(t, "orders.internal", target.TargetAddress)
	assert.Equal(t, 19090, target.TargetGRPCPort)
}

func TestResolverReturnsProtocolSpecificEndpoints(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: "orders-protocol-specific", ServiceName: "orders",
		DataCenterID: 1, MachineID: 9,
		Address: "orders.internal", Port: 8080, GRPCPort: 19090,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	resolved, err := resolver.Resolve(context.Background(), "orders")
	require.NoError(t, err)
	assert.Equal(t, "orders.internal:19090", resolved.Endpoints.GRPC)
	assert.Equal(t, "http://orders.internal:8080", resolved.Endpoints.HTTP)
}

func TestResolverUsesGRPCPortDecodedFromConsulMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/health/service/orders") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("index") == "1" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Consul-Index", "1")
		_, _ = fmt.Fprint(w, `[{"Service":{"ID":"orders-node","Service":"orders","Address":"orders.internal","Port":8080,"Meta":{"node_id":"node","extra":"{\"grpc_port\":19090}"}},"Checks":[{"Status":"passing"}]}]`)
	}))
	defer server.Close()
	provider, err := cluster.NewConsulProvider(server.URL)
	require.NoError(t, err)
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil }, "grpc")
	defer resolver.Close()

	resolved, err := resolver.Resolve(context.Background(), "orders")
	require.NoError(t, err)
	assert.Equal(t, "orders.internal:19090", resolved.Endpoints.GRPC)
	assert.Equal(t, 19090, resolved.Info.TargetGRPCPort)
}

func TestResolverDoesNotBorrowHTTPPortWhenGRPCPortIsMissing(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: "orders-http-only", ServiceName: "orders",
		DataCenterID: 1, MachineID: 10,
		Address: "orders.internal", Port: 8080,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	resolved, err := resolver.Resolve(context.Background(), "orders")
	require.NoError(t, err)
	assert.Empty(t, resolved.Endpoints.GRPC)
	assert.Equal(t, "http://orders.internal:8080", resolved.Endpoints.HTTP)
}

func TestResolverRejectsNodeWithoutSupportedTransport(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: "orders-socket-only", ServiceName: "orders",
		DataCenterID: 1, MachineID: 11,
		Address: "orders.internal",
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()

	_, err := resolver.Resolve(context.Background(), "orders")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
}

func TestResolverFiltersMixedNodesByAllowedProtocols(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	nodes := []*cluster.NodeInfo{
		{ID: "orders-grpc", ServiceName: "orders", DataCenterID: 1, MachineID: 21, Address: "grpc", GRPCPort: 19090},
		{ID: "orders-http", ServiceName: "orders", DataCenterID: 1, MachineID: 22, Address: "http", Port: 8080},
		{ID: "orders-empty", ServiceName: "orders", DataCenterID: 1, MachineID: 23, Address: "empty"},
	}
	for _, node := range nodes {
		require.NoError(t, provider.Register(ctx, node))
	}

	grpcOnly := NewServiceResolver(provider, func(string) *ServiceContext { return nil }, "grpc")
	defer grpcOnly.Close()
	for range 6 {
		resolved, err := grpcOnly.Resolve(ctx, "orders")
		require.NoError(t, err)
		assert.Equal(t, "orders-grpc", resolved.NodeID)
	}

	grpcHTTP := NewServiceResolver(provider, func(string) *ServiceContext { return nil }, "grpc", "http")
	defer grpcHTTP.Close()
	selected := make(map[string]bool)
	for range 6 {
		resolved, err := grpcHTTP.Resolve(ctx, "orders")
		require.NoError(t, err)
		selected[resolved.NodeID] = true
		assert.NotEqual(t, "orders-empty", resolved.NodeID)
	}
	assert.Equal(t, map[string]bool{"orders-grpc": true, "orders-http": true}, selected)
}

func TestServiceContextRemoteCallUsesDiscovery(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	serviceName := fmt.Sprintf("orders-remote-%d", time.Now().UnixNano())
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID: serviceName + "-1", ServiceName: serviceName,
		DataCenterID: 1, MachineID: 4,
		Address: "discovered-orders", Port: 8080,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	transport := &resolverTestTransport{}
	source := &ServiceContext{
		Service:           &types.Service{Name: "users"},
		ServiceResolver:   resolver,
		TransportSelector: &resolverTestSelector{transport: transport},
		Config:            &config.ServerConfig{},
	}

	response, err := source.CallService(&types.PayLoad{
		TraceID: "trace-remote", SourceService: "users",
		TargetService: serviceName, TargetPath: "/api/orders/query",
		Instance: map[string]interface{}{"userID": "user-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, "remote", response.GetData())
	assert.Equal(t, "discovered-orders", transport.targetAddress)
}

// ServiceContext keyed 调用必须把同一市场的连续请求发送到同一实例。
func TestServiceContextCallServiceWithKeyPinsRemoteTarget(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	serviceName := fmt.Sprintf("positions-keyed-%d", time.Now().UnixNano())
	for i := 1; i <= 2; i++ {
		require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
			ID: fmt.Sprintf("%s-%d", serviceName, i), ServiceName: serviceName,
			DataCenterID: 1, MachineID: int64(i),
			Address: fmt.Sprintf("position-%d", i), Port: 8080,
		}))
	}
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	transport := &resolverTestTransport{}
	source := &ServiceContext{
		Service:           &types.Service{Name: "trades"},
		ServiceResolver:   resolver,
		TransportSelector: &resolverTestSelector{transport: transport},
		Config:            &config.ServerConfig{},
	}

	for range 20 {
		_, err := source.CallServiceWithKey(&types.PayLoad{
			TraceID: "trace-keyed", TargetService: serviceName,
			TargetPath: "/api/positions/prepareriskplan", Instance: map[string]any{},
		}, "market:BTCUSDT")
		require.NoError(t, err)
	}
	require.Len(t, transport.targets, 20)
	for _, target := range transport.targets[1:] {
		assert.Equal(t, transport.targets[0], target)
	}
}

// Keyed 调用不得污染调用方持有的 payload，避免后续普通调用意外沿用旧 key。
func TestServiceContextCallServiceWithKeyDoesNotMutatePayload(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()
	serviceName := fmt.Sprintf("positions-keyed-payload-%d", time.Now().UnixNano())
	require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
		ID: serviceName + "-1", ServiceName: serviceName,
		DataCenterID: 1, MachineID: 1, Address: "position-1", Port: 8080,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	source := &ServiceContext{
		Service:           &types.Service{Name: "users"},
		ServiceResolver:   resolver,
		TransportSelector: &resolverTestSelector{transport: &resolverTestTransport{}},
		Config:            &config.ServerConfig{},
	}
	payload := &types.PayLoad{
		TraceID: "trace-keyed-copy", TargetService: serviceName,
		TargetPath: "/api/positions/prepareriskplan", Instance: map[string]any{},
	}

	_, err := source.CallServiceWithKey(payload, " market:BTCUSDT ")
	require.NoError(t, err)
	assert.Empty(t, payload.ServiceHashKey)
}

type localDispatchRoute struct {
	info *types.RouterInfo
}

func (r *localDispatchRoute) Parse(types.IRequest) error      { return nil }
func (r *localDispatchRoute) Validation(types.IRequest) error { return nil }
func (r *localDispatchRoute) Do(types.IRequest) (interface{}, error) {
	return "target", nil
}
func (r *localDispatchRoute) RouterInfo() *types.RouterInfo { return r.info }

type localCallerRoute struct {
	info  *types.RouterInfo
	calls int
}

func (*localCallerRoute) Parse(types.IRequest) error      { return nil }
func (*localCallerRoute) Validation(types.IRequest) error { return nil }
func (r *localCallerRoute) Do(types.IRequest) (interface{}, error) {
	r.calls++
	return "caller", nil
}
func (r *localCallerRoute) RouterInfo() *types.RouterInfo { return r.info }

type localDispatchService struct {
	name  string
	route types.IRouter
}

func (s *localDispatchService) ServiceName() string      { return s.name }
func (s *localDispatchService) Routers() []types.IRouter { return []types.IRouter{s.route} }

func TestServiceContextLocalCallExecutesRegisteredTargetRouter(t *testing.T) {
	serviceName := fmt.Sprintf("local-dispatch-target-%d", time.Now().UnixNano())
	path := "/api/" + serviceName + "/create"
	targetRoute := &localDispatchRoute{}
	targetRoute.info = &types.RouterInfo{
		Path: path, ServiceName: serviceName, PathType: types.PrivateType,
		Method: "POST",
	}
	targetRoute.info.SetInstance(targetRoute)
	cfg := config.NewServiceDefaultConfig(serviceName, 0)
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "off"
	target := NewServiceContextWithConfig(&localDispatchService{name: serviceName, route: targetRoute}, cfg)
	t.Cleanup(func() { target.SetRunState(false) })

	callerRoute := &localCallerRoute{info: targetRoute.info}
	source := &ServiceContext{Service: &types.Service{Name: "users"}}
	response, err := source.CallService(&types.PayLoad{
		TraceID: "trace-local", SourceService: "users",
		TargetService: serviceName, TargetPath: path,
		UserId: "user-1", Auth: true, Instance: callerRoute,
	})
	require.NoError(t, err)
	assert.Equal(t, "target", response.GetData())
	assert.Zero(t, callerRoute.calls)
}

// Keyed 调用即使与目标服务同进程，也必须先按完整成员快照选 owner。
// 否则由任意副本消费的市场事件会绕过 consistent hash 留在本机。
func TestServiceContextCallServiceWithKeyDoesNotBypassRemoteOwnerForLocalTarget(t *testing.T) {
	serviceName := fmt.Sprintf("keyed-local-bypass-%d", time.Now().UnixNano())
	path := "/api/" + serviceName + "/apply"
	targetRoute := &localDispatchRoute{}
	targetRoute.info = &types.RouterInfo{
		Path: path, ServiceName: serviceName, PathType: types.PublicType, Method: http.MethodPost,
	}
	targetRoute.info.SetInstance(targetRoute)
	cfg := config.NewServiceDefaultConfig(serviceName, 0)
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "off"
	localContext := NewServiceContextWithConfig(&localDispatchService{name: serviceName, route: targetRoute}, cfg)
	t.Cleanup(func() { localContext.SetRunState(false) })

	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	t.Cleanup(func() { _ = provider.Close() })
	nodes := []*cluster.NodeInfo{
		{ID: serviceName + "-local", ServiceName: serviceName, ServiceInstanceID: "local", DataCenterID: 1, MachineID: 1, Address: "position-local", Port: 8080},
		{ID: serviceName + "-remote", ServiceName: serviceName, ServiceInstanceID: "remote", DataCenterID: 1, MachineID: 2, Address: "position-remote", Port: 8080},
	}
	for _, node := range nodes {
		require.NoError(t, provider.Register(context.Background(), node))
	}
	key := ""
	for candidate := 1; candidate < 1000; candidate++ {
		value := fmt.Sprintf("market:%d", candidate)
		owner, err := cluster.NewConsistentHashBalancer().Pick(
			context.Background(), nodes, cluster.BalanceHint{HashKey: value},
		)
		require.NoError(t, err)
		if owner.Address == "position-remote" {
			key = value
			break
		}
	}
	require.NotEmpty(t, key)

	transport := &resolverTestTransport{}
	source := &ServiceContext{
		Service:           &types.Service{Name: serviceName},
		ServiceResolver:   NewServiceResolver(provider, func(string) *ServiceContext { return localContext }),
		TransportSelector: &resolverTestSelector{transport: transport},
		Config:            &config.ServerConfig{},
	}
	t.Cleanup(source.ServiceResolver.Close)
	response, err := source.CallServiceWithKey(&types.PayLoad{
		TraceID: "trace-keyed-local", TargetService: serviceName,
		TargetPath: path, Instance: map[string]any{},
	}, key)
	require.NoError(t, err)
	assert.Equal(t, "remote", response.GetData())
	assert.Equal(t, "position-remote", transport.targetAddress)
}

// Keyed resolver 选中当前进程的真实 ServiceInstanceID 后，可保留本地快路径。
func TestServiceContextCallServiceWithKeyUsesLocalFastPathOnlyForResolvedOwner(t *testing.T) {
	serviceName := fmt.Sprintf("keyed-local-owner-%d", time.Now().UnixNano())
	path := "/api/" + serviceName + "/apply"
	targetRoute := &localDispatchRoute{}
	targetRoute.info = &types.RouterInfo{
		Path: path, ServiceName: serviceName, PathType: types.PublicType, Method: http.MethodPost,
	}
	targetRoute.info.SetInstance(targetRoute)
	cfg := config.NewServiceDefaultConfig(serviceName, 0)
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "off"
	localContext := NewServiceContextWithConfig(&localDispatchService{name: serviceName, route: targetRoute}, cfg)
	t.Cleanup(func() { localContext.SetRunState(false) })
	require.NotEmpty(t, localContext.ServiceInstanceID)

	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	t.Cleanup(func() { _ = provider.Close() })
	nodes := []*cluster.NodeInfo{
		{ID: serviceName + "-local", ServiceName: serviceName, ServiceInstanceID: localContext.ServiceInstanceID, DataCenterID: 1, MachineID: 1, Address: "position-local", Port: 8080},
		{ID: serviceName + "-remote", ServiceName: serviceName, ServiceInstanceID: "remote", DataCenterID: 1, MachineID: 2, Address: "position-remote", Port: 8080},
	}
	for _, node := range nodes {
		require.NoError(t, provider.Register(context.Background(), node))
	}
	key := ""
	for candidate := 1; candidate < 1000; candidate++ {
		value := fmt.Sprintf("market:%d", candidate)
		owner, err := cluster.NewConsistentHashBalancer().Pick(
			context.Background(), nodes, cluster.BalanceHint{HashKey: value},
		)
		require.NoError(t, err)
		if owner.ServiceInstanceID == localContext.ServiceInstanceID {
			key = value
			break
		}
	}
	require.NotEmpty(t, key)

	transport := &resolverTestTransport{}
	source := &ServiceContext{
		Service:           &types.Service{Name: serviceName},
		ServiceResolver:   NewServiceResolver(provider, func(string) *ServiceContext { return localContext }),
		TransportSelector: &resolverTestSelector{transport: transport},
		Config:            &config.ServerConfig{},
	}
	t.Cleanup(source.ServiceResolver.Close)
	response, err := source.CallServiceWithKey(&types.PayLoad{
		TraceID: "trace-keyed-local-owner", TargetService: serviceName,
		TargetPath: path, Instance: map[string]any{},
	}, key)
	require.NoError(t, err)
	assert.Equal(t, "target", response.GetData())
	assert.Empty(t, transport.targets)
}

type silentWatchDiscoveryProvider struct {
	mu        sync.Mutex
	nodes     map[string][]*cluster.NodeInfo
	listCalls atomic.Int32
}

func (p *silentWatchDiscoveryProvider) Name() string { return "silent-watch-stub" }
func (p *silentWatchDiscoveryProvider) Register(_ context.Context, node *cluster.NodeInfo) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.nodes == nil {
		p.nodes = make(map[string][]*cluster.NodeInfo)
	}
	copyNode := *node
	copyNode.Status = cluster.NodeStatusRunning
	p.nodes[node.ServiceName] = append(p.nodes[node.ServiceName], &copyNode)
	return nil
}
func (p *silentWatchDiscoveryProvider) Deregister(context.Context, string) error { return nil }
func (p *silentWatchDiscoveryProvider) Heartbeat(context.Context, string) error  { return nil }
func (p *silentWatchDiscoveryProvider) Get(context.Context, string) (*cluster.NodeInfo, error) {
	return nil, cluster.ErrNodeNotFound
}
func (p *silentWatchDiscoveryProvider) List(_ context.Context, serviceName string, _ ...cluster.NodeStatus) ([]*cluster.NodeInfo, error) {
	p.listCalls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	src := p.nodes[serviceName]
	out := make([]*cluster.NodeInfo, 0, len(src))
	for _, n := range src {
		copyNode := *n
		out = append(out, &copyNode)
	}
	return out, nil
}
func (p *silentWatchDiscoveryProvider) Watch(context.Context, string, func([]*cluster.NodeInfo)) (func(), error) {
	// 故意不推送变更，以验证空缓存时的内联节流刷新路径。
	return func() {}, nil
}
func (p *silentWatchDiscoveryProvider) Close() error { return nil }

func TestServiceResolverThrottledInlineRefreshDiscoversNewNodes(t *testing.T) {
	provider := &silentWatchDiscoveryProvider{}
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	ctx := context.Background()

	// 初始 List 返回空后，100ms 节流窗口内的连续失败调用不得反复触发 provider.List。
	_, err := resolver.Resolve(ctx, "trades")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
	require.Equal(t, int32(1), provider.listCalls.Load())

	_, err = resolver.ResolveWithKey(ctx, "trades", "market:BTCUSDT")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
	require.Equal(t, int32(1), provider.listCalls.Load())

	_, err = resolver.ResolveInstance(ctx, "trades", "trades-inst-1")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
	require.Equal(t, int32(1), provider.listCalls.Load())

	require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
		ID:                "trades-node-1",
		ServiceName:       "trades",
		ServiceInstanceID: "trades-inst-1",
		Address:           "10.0.0.21",
		Port:              8080,
		GRPCPort:          19090,
		Weight:            1,
	}))

	// 等待超过 100ms 节流窗口后，Resolve / ResolveWithKey / ResolveInstance 应内联刷新并立即发现新实例。
	time.Sleep(resolverEmptyRefreshInterval + 20*time.Millisecond)

	resolved, err := resolver.Resolve(ctx, "trades")
	require.NoError(t, err)
	assert.Equal(t, "trades-node-1", resolved.NodeID)
	assert.Equal(t, int32(2), provider.listCalls.Load())

	keyed, err := resolver.ResolveWithKey(ctx, "trades", "market:BTCUSDT")
	require.NoError(t, err)
	assert.Equal(t, "trades-node-1", keyed.NodeID)

	byInst, err := resolver.ResolveInstance(ctx, "trades", "trades-inst-1")
	require.NoError(t, err)
	assert.Equal(t, "trades-inst-1", byInst.ServiceInstanceID)

	// 刚上线第二个实例时，ResolveInstance 在超过 100ms 后也应通过内联刷新发现该指定实例。
	require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
		ID:                "trades-node-2",
		ServiceName:       "trades",
		ServiceInstanceID: "trades-inst-2",
		Address:           "10.0.0.22",
		Port:              8080,
		GRPCPort:          19090,
		Weight:            1,
	}))
	_, err = resolver.ResolveInstance(ctx, "trades", "trades-inst-2")
	require.ErrorIs(t, err, ErrTargetServiceUnavailable)
	require.Equal(t, int32(2), provider.listCalls.Load())

	time.Sleep(resolverEmptyRefreshInterval + 20*time.Millisecond)
	byInst2, err := resolver.ResolveInstance(ctx, "trades", "trades-inst-2")
	require.NoError(t, err)
	assert.Equal(t, "trades-inst-2", byInst2.ServiceInstanceID)
	assert.Equal(t, int32(3), provider.listCalls.Load())
}

func TestServiceResolver_KeyedRouteHints(t *testing.T) {
	provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
	provider.Start()
	defer provider.Close()
	ctx := context.Background()

	tradesNodes := []*cluster.NodeInfo{
		{ID: "trades-1-1-inst-a", ServiceName: "trades", ServiceInstanceID: "inst-a", DataCenterID: 1, MachineID: 1, Address: "192.168.0.113", Port: 18085, GRPCPort: 28085},
		{ID: "trades-1-2-inst-b", ServiceName: "trades", ServiceInstanceID: "inst-b", DataCenterID: 1, MachineID: 2, Address: "192.168.0.59", Port: 18085, GRPCPort: 28085},
		{ID: "trades-1-3-inst-c", ServiceName: "trades", ServiceInstanceID: "inst-c", DataCenterID: 1, MachineID: 3, Address: "192.168.0.185", Port: 18085, GRPCPort: 28085},
	}
	positionsNodes := []*cluster.NodeInfo{
		{ID: "positions-1-1-pos-a", ServiceName: "positions", ServiceInstanceID: "pos-a", DataCenterID: 1, MachineID: 1, Address: "192.168.0.113", Port: 18084, GRPCPort: 28084},
		{ID: "positions-1-2-pos-b", ServiceName: "positions", ServiceInstanceID: "pos-b", DataCenterID: 1, MachineID: 2, Address: "192.168.0.59", Port: 18084, GRPCPort: 28084},
	}
	for _, n := range append(tradesNodes, positionsNodes...) {
		require.NoError(t, provider.Register(ctx, n))
	}

	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
	defer resolver.Close()
	resolver.SetKeyedRouteHints(map[string]map[string]string{
		"Trades": {
			"market:876284043331525": "192.168.0.113",
			"market:876284382902213": "192.168.0.59",
			"market:876289607116741": "192.168.0.185",
		},
	})

	// 1. 已配置 hints 的 trades 服务严格按 1:1:1 路由。
	r1, err := resolver.ResolveWithKey(ctx, "trades", "market:876284043331525")
	require.NoError(t, err)
	assert.Equal(t, "192.168.0.113", r1.Info.TargetAddress)

	r2, err := resolver.ResolveWithKey(ctx, "trades", "market:876284382902213")
	require.NoError(t, err)
	assert.Equal(t, "192.168.0.59", r2.Info.TargetAddress)

	r3, err := resolver.ResolveWithKey(ctx, "trades", "market:876289607116741")
	require.NoError(t, err)
	assert.Equal(t, "192.168.0.185", r3.Info.TargetAddress)

	// 2. ServiceContext.OwnsServiceKey 与 ResolveWithKey 完全一致。
	scC := &ServiceContext{Service: &types.Service{Name: "trades"}, ServiceInstanceID: "inst-c", ServiceResolver: resolver}
	owns3, err := scC.OwnsServiceKey(ctx, "trades", "market:876289607116741")
	require.NoError(t, err)
	assert.True(t, owns3)
	owns1, err := scC.OwnsServiceKey(ctx, "trades", "market:876284043331525")
	require.NoError(t, err)
	assert.False(t, owns1)

	// 3. 未配置 hints 的 positions 服务继续使用 ConsistentHashBalancer。
	wantPos, err := cluster.NewConsistentHashBalancer().Pick(ctx, positionsNodes, cluster.BalanceHint{HashKey: "market:77"})
	require.NoError(t, err)
	gotPos, err := resolver.ResolveWithKey(ctx, "positions", "market:77")
	require.NoError(t, err)
	assert.Equal(t, wantPos.Address, gotPos.Info.TargetAddress)
}

type watchContextRecordingProvider struct {
	silentWatchDiscoveryProvider
	watchCtxMu sync.Mutex
	watchCtxs  []context.Context
}

func (p *watchContextRecordingProvider) Watch(ctx context.Context, serviceName string, _ func([]*cluster.NodeInfo)) (func(), error) {
	p.watchCtxMu.Lock()
	p.watchCtxs = append(p.watchCtxs, ctx)
	p.watchCtxMu.Unlock()
	return func() {}, nil
}

func TestServiceResolverCloseCancelsWatchContext(t *testing.T) {
	provider := &watchContextRecordingProvider{}
	require.NoError(t, provider.Register(context.Background(), &cluster.NodeInfo{
		ID:          "orders-1",
		ServiceName: "orders",
		Address:     "127.0.0.1",
		Port:        8080,
	}))
	resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })

	_, err := resolver.Resolve(context.Background(), "orders")
	require.NoError(t, err)

	provider.watchCtxMu.Lock()
	require.Len(t, provider.watchCtxs, 1)
	watchCtx := provider.watchCtxs[0]
	provider.watchCtxMu.Unlock()
	require.NoError(t, watchCtx.Err())

	resolver.Close()
	assert.ErrorIs(t, watchCtx.Err(), context.Canceled)
}
