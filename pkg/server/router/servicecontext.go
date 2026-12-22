// 本文件定义 ServiceContext 核心结构及鉴权、资源管理与只读统计访问。
package router

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/server/authstate"
	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/digitalwayhk/core/pkg/server/ratelimit"
	"github.com/digitalwayhk/core/pkg/server/routecache"
	"github.com/digitalwayhk/core/pkg/server/runtime"
	casdoorauth "github.com/digitalwayhk/core/pkg/server/safe/casdoor"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/yitter/idgenerator-go/idgen"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/service"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type hmacAuthLifecycle struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newHMACAuthLifecycle() *hmacAuthLifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return &hmacAuthLifecycle{ctx: ctx, cancel: cancel}
}

func init() {
	processLocalRegistry.Start()
}

type ServiceContext struct {
	stableIdentity           *stableIdentityRuntime
	Config                   *config.ServerConfig
	Service                  *types.Service
	snow                     idgen.ISnowWorker
	Router                   *ServiceRouter
	isStart                  atomic.Bool
	terminated               bool
	shutdownDone             chan struct{}
	shutdownStarted          chan struct{}
	shutdownOnce             sync.Once
	lifecycleMu              sync.RWMutex
	lifecycleOpOnce          sync.Once
	lifecycleOp              chan struct{} // 串行化启停和 Provider 切换，但不在 Provider 调用期间持有状态锁。
	preDrain                 *grpcPreDrain
	providerSwitchActive     bool
	Pid                      int
	Hub                      interface{} `json:"-"`
	StateChan                chan bool   `json:"-"`
	serverOption             *types.ServerOption
	serverOptionMu           sync.RWMutex
	TransportSelector        transport.TransportSelector `json:"-"`
	TransportStats           *transport.Stats            `json:"-"`
	MQManager                *mq.MQManager               `json:"-"`
	EventStream              *event.Stream               `json:"-"`
	EventBridge              *event.MQBridge             `json:"-"`
	ServiceEventBridge       *event.ServiceEventBridge   `json:"-"`
	cacheNotificationBridge  *internalNotificationBridge
	authNotificationBridge   *internalNotificationBridge
	RouteWebSocketHub        *types.RouteWebSocketHub        `json:"-"`
	RouteCacheManager        *routecache.Manager             `json:"-"`
	PublicRateLimiter        *ratelimit.Manager              `json:"-"`
	AuthHookProvider         types.IAuthHookProvider         `json:"-"`
	AuthRequestHookProvider  types.IAuthRequestHookProvider  `json:"-"`
	ManageRoleProvider       types.IManageRoleProvider       `json:"-"`
	ManageAuthorizer         types.IManageAuthorizer         `json:"-"`
	HMACAuthProvider         types.IHMACAuthProvider         `json:"-"`
	CasdoorEventHookProvider types.ICasdoorEventHookProvider `json:"-"`
	hmacAuthSlots            chan struct{}
	hmacAuthLifecycle        *hmacAuthLifecycle
	CasdoorClients           *casdoorauth.ClientSet    `json:"-"`
	AuthRevocationManager    *authstate.Manager        `json:"-"`
	ClusterProvider          cluster.DiscoveryProvider `json:"-"`
	localFallbackProvider    cluster.DiscoveryProvider `json:"-"`
	ClusterSwitcher          cluster.ProviderSwitcher  `json:"-"`
	ServiceResolver          *ServiceResolver          `json:"-"`
	ServiceInstanceID        string
	// RuntimeAggregator 由 ServerManage 查询端持有；业务进程可为 nil。
	RuntimeAggregator   *runtime.Aggregator `json:"-"`
	runtimeAddress      string
	ownsClusterProvider bool
	membership          *cluster.MembershipManager     `json:"-"`
	legacyMachineID     *legacyMachineIDStartup        `json:"-"`
	CrossNodeBroker     *cluster.CrossNodeNoticeBroker `json:"-"`
	nodeID              string
	configFingerprint   string
	grpcServer          types.GRPCServerLifecycle
	grpcSupervisorOnce  sync.Once
	runtimeErrMu        sync.RWMutex
	runtimeErr          error
	runtimeFailure      chan error
	lifecycleTimeout    time.Duration
	shutdownBudget      time.Duration
	shutdownErrMu       sync.RWMutex
	shutdownErr         error
	resources           *resourceManager
	ownedMetricsMu      sync.Mutex
	ownedMetrics        *ownedRuntimeMetrics
	ownedWorkBudget     *ownership.GroupWorkBudget
}

// RuntimeAddress 返回当前服务实例向其他节点公布的地址。
// Cluster.AdvertiseAddress 显式配置优先，否则使用 ServiceContext 创建时捕获的本机地址。
func (own *ServiceContext) RuntimeAddress() string {
	if own == nil {
		return ""
	}
	if own.Config != nil {
		if address := strings.TrimSpace(own.Config.Cluster.AdvertiseAddress); address != "" {
			return address
		}
	}
	if address := strings.TrimSpace(own.runtimeAddress); address != "" {
		return address
	}
	return utils.GetLocalIP()
}

// UseResource 把实例级资源交给当前 ServiceContext 按注册逆序统一关闭。
func (own *ServiceContext) UseResource(name string, resource ManagedResource) error {
	if own == nil || own.resources == nil {
		return ErrResourceManagerClosed
	}
	return own.resources.Use(name, resource)
}

// RegisterRuntimeMetricProviders 注册本进程组件指标 Provider（Pending/Outbox 等）。
// 只影响本进程 Prometheus Collector；Aggregator 仍只通过 Prometheus 查询历史。
func (own *ServiceContext) RegisterRuntimeMetricProviders(providers ...observability.RuntimeMetricProvider) error {
	if own == nil || own.Service == nil {
		return fmt.Errorf("service context is not ready")
	}
	return observability.RegisterComponentProviders(own.Service.Name, providers...)
}

func (own *ServiceContext) GetServerOption() *types.ServerOption {
	if own == nil {
		return nil
	}
	own.serverOptionMu.RLock()
	option := own.serverOption.Clone()
	own.serverOptionMu.RUnlock()
	if option != nil && own.Config != nil {
		option.RemoteAccessManageAPI = own.Config.RemoteAccessManageAPI
	}
	return option
}

func (own *ServiceContext) SetServerOption(so *types.ServerOption) {
	own.serverOptionMu.Lock()
	own.serverOption = so.Clone()
	own.serverOptionMu.Unlock()
}

// GetAuthRequestRuntime 返回一次请求使用的认证运行时快照。
// active 为 false 表示 ServiceContext 已进入终止阶段，新认证必须 fail closed。
func (own *ServiceContext) GetAuthRequestRuntime() (*authstate.Manager, types.IAuthRequestHookProvider, bool) {
	if own == nil {
		return nil, nil, false
	}
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.terminated {
		return nil, nil, false
	}
	return own.AuthRevocationManager, own.AuthRequestHookProvider, true
}

// GetManageAuthorizationRuntime 返回当前 Manage RBAC Provider 与授权器快照。
// 标准 WebServer 会绑定 Core 默认实现；直接构造的 ServiceContext 可能仍为空。
// active 为 false 表示服务已终止。
func (own *ServiceContext) GetManageAuthorizationRuntime() (types.IManageRoleProvider, types.IManageAuthorizer, bool) {
	if own == nil {
		return nil, nil, false
	}
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.terminated {
		return nil, nil, false
	}
	return own.ManageRoleProvider, own.ManageAuthorizer, true
}

// GetHMACAuthRuntime 返回 HMAC Provider 的生命周期快照。
// active 为 false 表示服务已终止；Provider 为 nil 表示服务没有实现该可选能力。
func (own *ServiceContext) GetHMACAuthRuntime() (types.IHMACAuthProvider, bool) {
	if own == nil {
		return nil, false
	}
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.terminated {
		return nil, false
	}
	return own.HMACAuthProvider, true
}

// GetPublicRateLimiter 返回当前服务公共限流器快照。
// active 为 false 表示服务已终止。
func (own *ServiceContext) GetPublicRateLimiter() (*ratelimit.Manager, bool) {
	if own == nil {
		return nil, false
	}
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.terminated {
		return nil, false
	}
	return own.PublicRateLimiter, true
}

func (own *ServiceContext) getServiceResolver() (*ServiceResolver, bool) {
	if own == nil {
		return nil, false
	}
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.terminated {
		return nil, false
	}
	return own.ServiceResolver, true
}

// InvokeHMACAuth 在有界并发、超时和 panic 隔离下调用服务 HMAC Provider。
func (own *ServiceContext) InvokeHMACAuth(ctx context.Context, args types.HMACAuthArgs) (*types.HMACAuthResult, error) {
	return own.InvokePreparedHMACAuth(ctx, func(context.Context) (types.HMACAuthArgs, error) {
		return args, nil
	})
}

// InvokePreparedHMACAuth 在同一并发名额内完成未认证输入预处理和 Provider 调用。
// prepare 必须响应 ctx 取消，且不得记录凭证或原始请求体。
func (own *ServiceContext) InvokePreparedHMACAuth(
	ctx context.Context,
	prepare func(context.Context) (types.HMACAuthArgs, error),
) (*types.HMACAuthResult, error) {
	if own == nil {
		return nil, types.NewPublicError(types.ErrorKindUnauthenticated, 0, "", errors.New("HMAC authentication context unavailable"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if prepare == nil {
		return nil, types.NewPublicError(types.ErrorKindInternal, 0, "", errors.New("HMAC authentication preparation unavailable"))
	}
	own.lifecycleMu.Lock()
	if own.terminated || own.HMACAuthProvider == nil {
		own.lifecycleMu.Unlock()
		return nil, types.NewPublicError(types.ErrorKindUnauthenticated, 0, "", errors.New("HMAC authentication unavailable"))
	}
	provider := own.HMACAuthProvider
	if own.hmacAuthLifecycle == nil {
		own.hmacAuthLifecycle = newHMACAuthLifecycle()
	}
	lifecycle := own.hmacAuthLifecycle
	slots := own.hmacAuthSlots
	if slots == nil {
		maxInFlight := 64
		if own.Config != nil && own.Config.HMACAuth.MaxInFlight > 0 {
			maxInFlight = own.Config.HMACAuth.MaxInFlight
		}
		slots = make(chan struct{}, maxInFlight)
		own.hmacAuthSlots = slots
	}
	timeout := 3 * time.Second
	if own.Config != nil && own.Config.Timeout > 0 {
		timeout = time.Duration(own.Config.Timeout) * time.Millisecond
	}
	select {
	case slots <- struct{}{}:
	default:
		own.lifecycleMu.Unlock()
		return nil, types.NewPublicError(types.ErrorKindRateLimited, 0, "", errors.New("HMAC authentication is busy"))
	}
	lifecycle.wg.Add(1)
	own.lifecycleMu.Unlock()

	hookCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stopLifecycleCancel := context.AfterFunc(lifecycle.ctx, cancel)
	defer stopLifecycleCancel()
	type hookResult struct {
		result *types.HMACAuthResult
		err    error
	}
	resultCh := make(chan hookResult, 1)
	go func() {
		defer func() { <-slots }()
		defer lifecycle.wg.Done()
		defer func() {
			if recover() != nil {
				resultCh <- hookResult{err: types.NewPublicError(types.ErrorKindInternal, 0, "", errors.New("HMAC authentication hook panic"))}
			}
		}()
		args, err := prepare(hookCtx)
		if err != nil {
			resultCh <- hookResult{err: err}
			return
		}
		result, err := provider.AuthenticateHMAC(hookCtx, args)
		resultCh <- hookResult{result: result, err: err}
	}()
	select {
	case result := <-resultCh:
		if hookCtx.Err() != nil {
			return nil, types.NewPublicError(types.ErrorKindInternal, 0, "", errors.New("HMAC authentication hook timeout"))
		}
		return result.result, result.err
	case <-hookCtx.Done():
		return nil, types.NewPublicError(types.ErrorKindInternal, 0, "", errors.New("HMAC authentication hook timeout"))
	}
}

// containsUsage reports whether usage slice contains the given value.
func containsUsage(usage []string, value string) bool {
	for _, u := range usage {
		if u == value {
			return true
		}
	}
	return false
}

func (own *ServiceContext) getStatsManager() *StatsManager {
	return NewStatsManager(own.Service.Name, own.Router.GetRouters())
}

// GetAllRouterStats 获取所有路由统计（支持过滤和排序）。
//
// Deprecated: 旧内存 RouterStats 生产路径已关闭；请使用 Runtime Aggregator
// 与 POST /api/servermanage/runtimeservice。见 docs/codex/DEPRECATION_REGISTER.md。
func (own *ServiceContext) GetAllRouterStats(
	filterTypes []types.ApiType,
	sortBy SortField,
	order SortOrder,
) *AggregatedStats {
	manager := own.getStatsManager()
	return manager.GetAllStats(filterTypes, sortBy, order)
}

// 🆕 GetPublicRouterStats 获取公共路由统计（排序）
func (own *ServiceContext) GetPublicRouterStats(
	sortBy SortField,
	order SortOrder,
) *AggregatedStats {
	return own.GetAllRouterStats(
		[]types.ApiType{types.PublicType},
		sortBy,
		order,
	)
}

// 🆕 GetPrivateRouterStats 获取私有路由统计（排序）
func (own *ServiceContext) GetPrivateRouterStats(
	sortBy SortField,
	order SortOrder,
) *AggregatedStats {
	return own.GetAllRouterStats(
		[]types.ApiType{types.PrivateType},
		sortBy,
		order,
	)
}

// 🆕 GetTopRouters 获取排名前N的路由
func (own *ServiceContext) GetTopRouters(
	n int,
	filterTypes []types.ApiType,
	sortBy SortField,
) []*types.RouterStatsSnapshot {
	manager := own.getStatsManager()
	return manager.GetTopN(n, filterTypes, sortBy)
}

// 🆕 PrintRouterStats 打印路由统计
func (own *ServiceContext) PrintRouterStats(
	filterTypes []types.ApiType,
	sortBy SortField,
) {
	manager := own.getStatsManager()
	summary := manager.GetSummary(filterTypes)
	logx.Info(summary)

	// 打印 Top 10
	manager.PrintTopStats(10, filterTypes, sortBy)
}

// 🆕 GetStatsJSON 获取JSON格式统计
func (own *ServiceContext) GetStatsJSON(
	filterTypes []types.ApiType,
	sortBy SortField,
	order SortOrder,
) string {
	manager := own.getStatsManager()
	return manager.GetStatsJSON(filterTypes, sortBy, order)
}

// 获取响应最慢的10个路由
func (own *ServiceContext) GetSlowestRoutersJSON(
	sortBy SortField,
) string {
	manager := own.getStatsManager()
	filterTypes := []types.ApiType{types.PrivateType, types.PublicType}
	topRouters := manager.GetTopN(10, filterTypes, sortBy)
	data, err := stdjson.MarshalIndent(topRouters, "", "  ")
	if err != nil {
		logx.Error("Failed to marshal slowest routers JSON:", err)
		return ""
	}
	return string(data)
}

var testResultMu sync.RWMutex

// Deprecated: 为保持源码兼容暂时保留；框架内部请使用 SetTestResult 和 GetTestResult。
// 外部直接写入此 map 无法受内部锁保护，仍可能产生并发竞态。
var TestResult = make(map[string]interface{})

func SetTestResult(path string, result interface{}) {
	testResultMu.Lock()
	defer testResultMu.Unlock()
	TestResult[path] = result
}

func GetTestResult(path string) interface{} {
	testResultMu.RLock()
	defer testResultMu.RUnlock()
	return TestResult[path]
}

func assertServiceRoutesRegistrationMutable(owner string, routes []types.IRouter) {
	for _, route := range routes {
		if route == nil {
			continue
		}
		route.RouterInfo().PrepareRegistration(owner)
	}
}

func initService(iser types.IService) *types.Service {
	service := &types.Service{
		Name:     strings.ToLower(iser.ServiceName()),
		Routers:  iser.Routers(),
		Instance: iser,
	}
	return service
}

type trySnowWorker interface {
	TryNextId() (int64, error)
}

func (own *ServiceContext) isTerminated() bool {
	own.lifecycleMu.RLock()
	terminated := own.terminated
	own.lifecycleMu.RUnlock()
	return terminated
}

func (own *ServiceContext) NewID() uint {
	if own.stableIdentity != nil {
		defer func() {
			if failure := recover(); failure != nil {
				cause, ok := failure.(error)
				if !ok || !errors.Is(cause, identity.ErrAdmissionUnavailable) {
					own.setRuntimeError(fmt.Errorf("stable generator failed: %v", failure))
					go own.SetRunState(false)
				}
				panic(failure)
			}
		}()
	}
	return uint(own.snow.NextId())
}

// TryNewID 以非 panic 方式分配业务 ID，适用于后台协程安全重试。
// 在 stable 模式下，准入暂时不可用时返回可由 errors.Is(err, identity.ErrAdmissionUnavailable) 识别的错误，
// 且不关闭生成器、不触发服务停止；当服务已终止、生成器已关闭或未初始化时返回明确错误。
func (own *ServiceContext) TryNewID() (uint, error) {
	if own == nil {
		return 0, fmt.Errorf("service context unavailable: %w", identity.ErrGeneratorUninitialized)
	}
	if own.isTerminated() {
		return 0, fmt.Errorf("service id generator unavailable: %w", identity.ErrGeneratorClosed)
	}
	if own.stableIdentity != nil && own.stableIdentity.stopped.Load() {
		return 0, fmt.Errorf("stable generator unavailable: %w", identity.ErrGeneratorClosed)
	}
	snow := own.snow
	if snow == nil {
		return 0, fmt.Errorf("service id generator uninitialized: %w", identity.ErrGeneratorUninitialized)
	}
	if trySnow, ok := snow.(trySnowWorker); ok {
		id, err := trySnow.TryNextId()
		if err != nil {
			if own.stableIdentity != nil &&
				!errors.Is(err, identity.ErrAdmissionUnavailable) &&
				!errors.Is(err, identity.ErrGeneratorUninitialized) &&
				!own.stableIdentity.stopped.Load() &&
				!own.isTerminated() {
				own.setRuntimeError(fmt.Errorf("stable generator failed: %w", err))
				if own.Service != nil {
					go own.SetRunState(false)
				}
			}
			return 0, err
		}
		if id < 0 {
			return 0, errors.New("service id generator returned negative ID")
		}
		return uint(id), nil
	}
	id := snow.NextId()
	if id < 0 {
		return 0, errors.New("service id generator returned negative ID")
	}
	return uint(id), nil
}

func (own *ServiceContext) SetPid(pid int) {
	own.Pid = pid
}

func (own *ServiceContext) GetServers() []service.Service {
	items := make([]service.Service, 0, 2+len(own.Service.GetInternalServers()))
	if own.Service.HttpServer != nil {
		items = append(items, own.Service.HttpServer)
	}
	for _, server := range own.Service.GetInternalServers() {
		if server != nil {
			items = append(items, server)
		}
	}
	if own.grpcServer != nil {
		items = append(items, &managedGRPCService{owner: own, server: own.grpcServer})
	}
	return items
}

func buildRuntimeAggregator(sc *ServiceContext) *runtime.Aggregator {
	if sc == nil || sc.Config == nil {
		return nil
	}
	cfg := sc.Config.RuntimeObservability
	mode := runtime.NormalizeMode(cfg.Mode)
	var querier runtime.PromQuerier
	if mode == "prometheus" && strings.TrimSpace(cfg.QueryURL) != "" {
		querier = runtime.NewPromClient(cfg.QueryURL, cfg.QueryTimeout)
	}
	agg := runtime.NewAggregator(
		runtime.ProviderClusterView{Provider: sc.ClusterProvider},
		querier,
		runtime.Config{
			Mode:                 mode,
			CacheTTL:             cfg.CacheTTL,
			MaxConcurrentQueries: cfg.MaxConcurrentQueries,
		},
	)
	agg.SetSubscriptions(runtime.GlobalSubscriptionIndex)
	return agg
}

func GetResponseData[T any](response interface{}) *T {
	if response == nil {
		return nil
	}
	data := new(T)
	if direct, ok := response.(*Response); ok {
		direct.GetData(data)
		return data
	}
	res := &Response{}
	bytes, err := corejson.Marshal(response)
	if err != nil {
		logx.Error(err)
		return nil
	}
	err = unmarshalResponseBytes(bytes, res)
	if err != nil {
		logx.Error(err)
		return nil
	}
	res.GetData(data)
	return data
}

func GetInstance[T any](instance interface{}) *T {
	bytes, err := corejson.Marshal(instance)
	if err != nil {
		logx.Error(err)
		return nil
	}
	data := new(T)
	err = corejson.Unmarshal(bytes, data)
	if err != nil {
		logx.Error(err)
		return nil
	}
	return data
}
