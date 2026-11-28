// 本文件实现 ServiceContext 全局注册表、实例初始化与测试结果注册入口。
package router

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/server/authstate"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/digitalwayhk/core/pkg/server/ratelimit"
	"github.com/digitalwayhk/core/pkg/server/routecache"
	casdoorauth "github.com/digitalwayhk/core/pkg/server/safe/casdoor"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"
)

const DEFAULTPORT = 8080

type contextInitialization struct {
	ready      chan struct{}
	result     *ServiceContext
	panicValue interface{}
	panicked   bool
}

type serviceContextRegistry struct {
	mu                   sync.RWMutex
	contexts             map[string]*ServiceContext
	initializing         map[string]*contextInitialization
	readinessFailures    map[string]error
	nextDefaultSequence  int
	freeDefaultSequences []int
}

func newServiceContextRegistry() *serviceContextRegistry {
	return &serviceContextRegistry{
		contexts:          make(map[string]*ServiceContext),
		initializing:      make(map[string]*contextInitialization),
		readinessFailures: make(map[string]error),
	}
}

func (r *serviceContextRegistry) get(name string) *ServiceContext {
	r.mu.RLock()
	sc := r.contexts[name]
	r.mu.RUnlock()
	if sc != nil {
		if _, terminated := sc.shutdownWaiter(); terminated {
			return nil
		}
	}
	return sc
}

func (r *serviceContextRegistry) snapshot() map[string]*ServiceContext {
	r.mu.RLock()
	defer r.mu.RUnlock()

	contexts := make(map[string]*ServiceContext, len(r.contexts))
	for name, sc := range r.contexts {
		if _, terminated := sc.shutdownWaiter(); !terminated {
			contexts[name] = sc
		}
	}
	return contexts
}

func (r *serviceContextRegistry) getOrInitialize(
	name string,
	reserveDefaultSequence bool,
	requestedFingerprint string,
	initialize func(sequence int) *ServiceContext,
) *ServiceContext {
	for {
		r.mu.Lock()
		if sc := r.contexts[name]; sc != nil {
			if done, terminated := sc.shutdownWaiter(); terminated {
				r.mu.Unlock()
				<-done
				continue
			}
			r.mu.Unlock()
			assertServiceContextConfig(name, requestedFingerprint, sc)
			return sc
		}
		if entry := r.initializing[name]; entry != nil {
			r.mu.Unlock()
			<-entry.ready
			if entry.panicked {
				panic(entry.panicValue)
			}
			continue
		}
		break
	}

	sequence := -1
	if reserveDefaultSequence {
		sequence = r.reserveDefaultSequence()
	}
	entry := &contextInitialization{ready: make(chan struct{})}
	r.initializing[name] = entry
	r.mu.Unlock()

	var result *ServiceContext
	func() {
		defer func() {
			if value := recover(); value != nil {
				entry.panicValue = value
				entry.panicked = true
			}
		}()
		result = initialize(sequence)
	}()

	r.mu.Lock()
	entry.result = result
	if !entry.panicked && result != nil {
		r.contexts[name] = result
		delete(r.readinessFailures, name)
	} else if reserveDefaultSequence {
		r.freeDefaultSequences = append(r.freeDefaultSequences, sequence)
	}
	delete(r.initializing, name)
	close(entry.ready)
	r.mu.Unlock()

	if entry.panicked {
		panic(entry.panicValue)
	}
	return result
}

func assertServiceContextConfig(name, requestedFingerprint string, sc *ServiceContext) {
	if sc == nil || requestedFingerprint == "" || sc.configFingerprint == "" {
		return
	}
	if requestedFingerprint != sc.configFingerprint {
		panic(fmt.Sprintf("service context config conflict: service=%s", name))
	}
}

func (r *serviceContextRegistry) remove(name string, expected *ServiceContext) bool {
	var failure error
	if expected != nil && expected.stableIdentity != nil {
		failure = errors.Join(expected.RuntimeError(), expected.ShutdownError())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.contexts[name] != expected {
		return false
	}
	if failure != nil {
		r.readinessFailures[name] = failure
	}
	delete(r.contexts, name)
	return true
}

// reserveDefaultSequence 必须在持有 r.mu 时调用。
func (r *serviceContextRegistry) reserveDefaultSequence() int {
	for len(r.freeDefaultSequences) > 0 {
		last := len(r.freeDefaultSequences) - 1
		sequence := r.freeDefaultSequences[last]
		r.freeDefaultSequences = r.freeDefaultSequences[:last]
		if sequence >= len(r.contexts) {
			return sequence
		}
	}
	if r.nextDefaultSequence < len(r.contexts) {
		r.nextDefaultSequence = len(r.contexts)
	}
	sequence := r.nextDefaultSequence
	r.nextDefaultSequence++
	return sequence
}

var contextRegistry = newServiceContextRegistry()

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

func NewServiceContext(service types.IService) *ServiceContext {
	name := strings.ToLower(service.ServiceName())
	con := config.ReadConfig(name)
	requestedFingerprint := ""
	if con != nil {
		normalized, fingerprint, err := normalizeServerConfig(con)
		if err != nil {
			panic(fmt.Sprintf("config validation failed: %v", err))
		}
		con = normalized
		requestedFingerprint = fingerprint
	}
	return contextRegistry.getOrInitialize(name, true, requestedFingerprint, func(sequence int) *ServiceContext {
		sc := &ServiceContext{resources: newResourceManager(), runtimeAddress: utils.GetLocalIP()}
		sc.StateChan = make(chan bool, 1)
		sc.Service = initService(service)
		if con == nil {
			port := DEFAULTPORT + sequence
			con = config.NewServiceDefaultConfig(name, port)
			con.DataCenterID = uint(sequence) + 1
			con.MachineID = 1
			if err := con.Save(); err != nil {
				panic(err)
			}
		}
		sc.Config = con
		fingerprint, err := serverConfigFingerprint(con)
		if err != nil {
			panic(err)
		}
		sc.configFingerprint = fingerprint
		initServiceContextPost(sc, service, con)
		return sc
	})
}

// NewServiceContextWithConfig creates a ServiceContext using the provided
// config directly, bypassing file-based config loading. Intended for testing
// and programmatic service bootstrap where the caller manages configuration.
func NewServiceContextWithConfig(service types.IService, con *config.ServerConfig) *ServiceContext {
	name := strings.ToLower(service.ServiceName())
	if con == nil {
		panic("config validation failed: config is nil")
	}
	normalized, fingerprint, err := normalizeServerConfig(con)
	if err != nil {
		panic(fmt.Sprintf("config validation failed: %v", err))
	}
	con = normalized
	return contextRegistry.getOrInitialize(name, false, fingerprint, func(_ int) *ServiceContext {
		sc := &ServiceContext{resources: newResourceManager(), runtimeAddress: utils.GetLocalIP()}
		sc.StateChan = make(chan bool, 1)
		sc.Service = initService(service)
		sc.Config = con
		sc.configFingerprint = fingerprint
		initServiceContextPost(sc, service, con)
		return sc
	})
}

// initServiceContextPost performs the post-config initialisation shared by
// NewServiceContext and NewServiceContextWithConfig: MachineID claiming,
// cluster/transport/MQ provider setup, Snowflake, and router wiring.
func initServiceContextPost(sc *ServiceContext, service types.IService, con *config.ServerConfig) {
	initialized := false
	defer func() {
		if initialized {
			return
		}
		failure := recover()
		cleanupInitializedServiceContext(sc)
		if failure != nil {
			panic(failure)
		}
	}()
	if provider, ok := service.(types.IAuthHookProvider); ok {
		sc.AuthHookProvider = provider
	}
	if provider, ok := service.(types.IAuthRequestHookProvider); ok {
		sc.AuthRequestHookProvider = provider
	}
	if provider, ok := service.(types.IManageRoleProvider); ok {
		sc.ManageRoleProvider = provider
	}
	if provider, ok := service.(types.IHMACAuthProvider); ok {
		sc.HMACAuthProvider = provider
		sc.hmacAuthLifecycle = newHMACAuthLifecycle()
		maxInFlight := 64
		if con != nil && con.HMACAuth.MaxInFlight > 0 {
			maxInFlight = con.HMACAuth.MaxInFlight
		}
		sc.hmacAuthSlots = make(chan struct{}, maxInFlight)
	}
	if provider, ok := service.(types.ICasdoorEventHookProvider); ok {
		sc.CasdoorEventHookProvider = provider
	}
	assertServiceRoutesRegistrationMutable(sc.Service.Name, sc.Service.Routers)
	sc.localFallbackProvider = processLocalRegistry
	sc.EventStream = event.NewStream()
	sc.ServiceEventBridge = event.NewServiceEventBridge(sc.EventStream, event.ServiceEventBridgeOptions{
		SubscriberID:         sc.Service.Name,
		InstanceSubscriberID: sc.eventInstanceSubscriberID(),
	})
	if err := sc.RegisterRuntimeMetricProviders(sc.ServiceEventBridge); err != nil {
		logx.Infow("runtime_metric_provider_register_failed",
			logx.Field("service", sc.Service.Name),
			logx.Field("component", "eventbridge"),
			logx.Field("error", err),
		)
	}
	if con.Cluster.IdentityMode == "stable" {
		var err error
		sc.stableIdentity, err = initializeStableIdentity(sc)
		if err != nil {
			panic(fmt.Sprintf("stable identity initialization failed: %v", err))
		}
	} else {
		sc.ServiceInstanceID = newServiceInstanceID(sc.Service.Name)
	}
	if err := observability.RegisterProcessLabels(sc.Service.Name, sc.ServiceInstanceID); err != nil {
		// 同进程多服务（测试 / all-in-one）时保留首次注册；非冲突错误才记日志。
		if !errors.Is(err, observability.ErrProcessLabelsConflict) {
			logx.Infow("process_labels_register_failed",
				logx.Field("service", sc.Service.Name),
				logx.Field("service_instance_id", sc.ServiceInstanceID),
				logx.Field("error", err),
			)
		}
	}

	if err := initCluster(sc); err != nil {
		if con.Cluster.Mode == "on" || sc.stableIdentity != nil {
			panic(fmt.Sprintf("cluster: required provider init failed (mode=on): %v", err))
		}
		logx.Infow("cluster_degraded",
			logx.Field("service", sc.Service.Name),
			logx.Field("error", err),
		)
	}

	// Phase 4: claim a unique MachineID before initialising Snowflake.
	// AutoMachineID uses the configured ClusterProvider; legacy fixed mode keeps
	// the process-local conflict guard used by earlier examples.
	if con.Cluster.Mode != "off" && sc.stableIdentity == nil {
		machineID, err := claimMachineID(sc, con)
		if err != nil {
			if con.Cluster.Claim.AutoMachineID {
				panic(fmt.Sprintf("cluster: AutoMachineID claim failed: %v", err))
			}
			logx.Errorf("cluster: MachineID claim failed (%v), proceeding with config value", err)
		} else {
			con.MachineID = uint(machineID)
		}
	}

	sc.RuntimeAggregator = buildRuntimeAggregator(sc)

	protocols := append([]string{con.Transport.Internal}, con.Transport.Fallback...)
	sc.ServiceResolver = NewServiceResolver(sc.ClusterProvider, GetContext, protocols...)
	if sel, selErr := transport.BuildSelector(con.Transport); selErr != nil {
		// Any error from BuildSelector means the user explicitly configured a
		// transport protocol that cannot be built (e.g. quic, mq not yet implemented).
		// This is a hard misconfiguration — prevent silent fallback to legacy HTTP.
		panic(fmt.Sprintf("transport: init failed: %v", selErr))
	} else if sel != nil {
		sc.TransportStats = &transport.Stats{}
		if defaultSelector, ok := sel.(*transport.DefaultSelector); ok {
			defaultSelector.SetStats(sc.TransportStats)
		}
		sc.TransportSelector = sel
	}
	{
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		mgr, mqErr := mq.BuildManager(ctx, &con.MQ)
		cancel()
		if mqErr != nil {
			panic(fmt.Sprintf("mq: provider init failed (mode=%s): %v", con.MQ.Mode, mqErr))
		} else {
			sc.MQManager = mgr
			if mgr != nil {
				if err := sc.RegisterRuntimeMetricProviders(mgr); err != nil {
					logx.Infow("runtime_metric_provider_register_failed",
						logx.Field("service", sc.Service.Name),
						logx.Field("component", "mq"),
						logx.Field("error", err),
					)
				}
			}
			// Wire MQ-backed event stream when usage includes "event-stream".
			if mgr != nil && containsUsage(con.MQ.Usage, "event-stream") {
				sc.EnableEventBridge()
			}
		}
	}

	casdoorEnabled := con.Auth.CasDoor.Enable || con.ManageAuth.CasDoor.Enable
	if casdoorEnabled {
		clients, err := casdoorauth.NewClientSet(con.Auth.CasDoor, con.ManageAuth.CasDoor)
		if err != nil {
			panic(fmt.Sprintf("auth lifecycle: Casdoor client init failed: %v", err))
		}
		sc.CasdoorClients = clients
		if con.AuthRevocation.Mode == config.AuthRevocationModeShared && sc.EventBridge == nil {
			panic("auth lifecycle: shared mode requires MQ event-stream")
		}
		var authEvents authstate.EventBridge = sc.ServiceEventBridge
		if con.AuthRevocation.Mode == config.AuthRevocationModeShared {
			bridge, err := sc.buildInternalNotificationBridge("identity")
			if err != nil {
				panic(fmt.Sprintf("auth lifecycle: internal notification init failed: %v", err))
			}
			sc.authNotificationBridge = bridge
			sc.registerInternalNotificationMetrics(bridge)
			authEvents = bridge
		}
		manager, err := authstate.NewManager(
			sc.Service.Name,
			con.AuthRevocation,
			authstate.WithEventBridge(authEvents),
			authstate.WithCasdoorEventHook(sc.CasdoorEventHookProvider),
		)
		if err != nil {
			panic(fmt.Sprintf("auth lifecycle: revocation manager init failed: %v", err))
		}
		sc.AuthRevocationManager = manager
	}
	sc.RouteWebSocketHub = types.NewRouteWebSocketHub(sc.Service.Name, sc.ServiceEventBridge)

	// shared 缓存必须等 MQ/EventBridge 外部适配器装配完成后再初始化，确保
	// Redis 事实缓存与跨节点失效订阅同时就绪，不允许只启动本地层。
	var cacheEvents routecache.InvalidationBridge = sc.ServiceEventBridge
	if con.RouteCache.Mode == "shared" {
		bridge, err := sc.buildInternalNotificationBridge("cache")
		if err != nil {
			if con.RouteCache.Redis.OnUnavailable != "bypass" {
				panic(fmt.Sprintf("route cache: internal notification init failed: %v", err))
			}
			cacheEvents = nil
			logx.Infow("route_cache_bypassed", logx.Field("service", sc.Service.Name), logx.Field("reason", "internal_notification_unavailable"))
		} else {
			sc.cacheNotificationBridge = bridge
			sc.registerInternalNotificationMetrics(bridge)
			cacheEvents = bridge
		}
	}
	cacheManager, cacheErr := routecache.NewManager(
		sc.Service.Name,
		con.RouteCache,
		routecache.WithInvalidationBridge(cacheEvents),
	)
	if cacheErr != nil {
		panic(fmt.Sprintf("route cache: init failed: %v", cacheErr))
	}
	sc.RouteCacheManager = cacheManager
	sc.PublicRateLimiter = ratelimit.NewManager(sc.Service.Name, 0)

	if sc.stableIdentity != nil {
		sc.snow = sc.stableIdentity.generator
	} else {
		sc.snow = utils.NewAlgorithmSnowFlake(con.MachineID, con.DataCenterID)
	}
	sc.Router = NewServiceRouter(sc, service)
	initialized = true
}

func cleanupInitializedServiceContext(sc *ServiceContext) {
	if sc == nil {
		return
	}
	sc.settleLegacyMachineID(false)
	if sc.cacheNotificationBridge != nil {
		_ = sc.cacheNotificationBridge.Close()
		sc.cacheNotificationBridge = nil
	}
	if sc.authNotificationBridge != nil {
		_ = sc.authNotificationBridge.Close()
		sc.authNotificationBridge = nil
	}
	if sc.AuthRevocationManager != nil {
		sc.AuthRevocationManager.BeginClose()
	}
	if sc.RouteWebSocketHub != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = sc.RouteWebSocketHub.Close(ctx)
		cancel()
	}
	if sc.RouteCacheManager != nil {
		sc.RouteCacheManager.Close()
	}
	if sc.PublicRateLimiter != nil {
		sc.PublicRateLimiter.Close()
	}
	if sc.ServiceEventBridge != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = sc.ServiceEventBridge.Close(ctx)
		cancel()
	}
	if sc.MQManager != nil {
		_ = sc.MQManager.Close()
	}
	if sc.AuthRevocationManager != nil {
		_ = sc.AuthRevocationManager.Close()
	}
	if sc.ServiceResolver != nil {
		sc.ServiceResolver.Close()
	}
	if sc.ownsClusterProvider && sc.ClusterProvider != nil {
		_ = sc.ClusterProvider.Close()
	}
	if sc.stableIdentity != nil {
		_ = sc.stableIdentity.close(!sc.stableIdentity.attempted.Load())
	}
	sc.AuthRevocationManager = nil
	sc.CasdoorClients = nil
	sc.RouteWebSocketHub = nil
	sc.RouteCacheManager = nil
	sc.PublicRateLimiter = nil
	sc.EventBridge = nil
	sc.ServiceEventBridge = nil
	sc.MQManager = nil
	sc.EventStream = nil
	sc.ServiceResolver = nil
	sc.ClusterProvider = nil
	sc.ownsClusterProvider = false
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

func GetContext(name string) *ServiceContext {
	if name == "" {
		return nil
	}
	return contextRegistry.get(name)
}

func GetContexts() map[string]*ServiceContext {
	return contextRegistry.snapshot()
}
