// 本文件实现 ServiceContext 启停生命周期控制与 gRPC 服务监管。
package router

import (
	"context"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/zeromicro/go-zero/core/logx"
	"sync"
	"time"
)

const (
	grpcLifecycleTimeout        = 5 * time.Second
	defaultShutdownBudget       = 20 * time.Second
	shutdownPostResourceReserve = 5 * time.Second
)

type httpShutdownLifecycle interface {
	ShutdownContext(context.Context) error
}

// SetLifecycleTimeout 配置服务注册和停止的有界等待时间。
func (own *ServiceContext) SetLifecycleTimeout(timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	own.lifecycleMu.Lock()
	own.lifecycleTimeout = timeout
	own.lifecycleMu.Unlock()
}

// SetShutdownBudget 配置 ServiceContext 单次停机的总预算上限（供 WebServer 按进程强制退出超时下发）。
func (own *ServiceContext) SetShutdownBudget(budget time.Duration) {
	if budget <= 0 {
		return
	}
	own.lifecycleMu.Lock()
	own.shutdownBudget = budget
	own.lifecycleMu.Unlock()
}

func (own *ServiceContext) lifecycleDuration() time.Duration {
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.lifecycleTimeout > 0 {
		return own.lifecycleTimeout
	}
	return grpcLifecycleTimeout
}

func (own *ServiceContext) shutdownBudgetDuration() time.Duration {
	own.lifecycleMu.RLock()
	defer own.lifecycleMu.RUnlock()
	if own.shutdownBudget > 0 {
		return own.shutdownBudget
	}
	if own.lifecycleTimeout > 0 {
		return own.lifecycleTimeout * 4
	}
	return defaultShutdownBudget
}

func (own *ServiceContext) resourceCloseDuration(deadline time.Time) time.Duration {
	rem := time.Until(deadline)
	if rem <= 0 {
		return time.Nanosecond
	}
	own.lifecycleMu.RLock()
	explicit := own.lifecycleTimeout
	own.lifecycleMu.RUnlock()
	if explicit > 0 {
		if explicit < rem {
			return explicit
		}
		return rem
	}
	budget := rem - shutdownPostResourceReserve
	floor := own.lifecycleDuration()
	if rem < floor {
		floor = rem
	}
	if budget < floor {
		budget = floor
	}
	return budget
}

func (own *ServiceContext) clearShutdownFields() {
	own.lifecycleMu.Lock()
	own.membership = nil
	own.CrossNodeBroker = nil
	own.MQManager = nil
	own.EventBridge = nil
	own.ServiceEventBridge = nil
	own.cacheNotificationBridge = nil
	own.authNotificationBridge = nil
	own.RouteWebSocketHub = nil
	own.RouteCacheManager = nil
	own.PublicRateLimiter = nil
	own.AuthRevocationManager = nil
	own.CasdoorClients = nil
	own.AuthRequestHookProvider = nil
	own.ManageRoleProvider = nil
	own.ManageAuthorizer = nil
	own.HMACAuthProvider = nil
	own.hmacAuthLifecycle = nil
	own.CasdoorEventHookProvider = nil
	own.AuthHookProvider = nil
	own.EventStream = nil
	own.ServiceResolver = nil
	own.ownsClusterProvider = false
	own.lifecycleMu.Unlock()
}

// ShutdownError 返回关闭期间首个未恢复错误；重复停止保持同一结果。
func (own *ServiceContext) ShutdownError() error {
	own.shutdownErrMu.RLock()
	defer own.shutdownErrMu.RUnlock()
	return own.shutdownErr
}

func (own *ServiceContext) recordShutdownError(err error) {
	if err == nil {
		return
	}
	own.shutdownErrMu.Lock()
	if own.shutdownErr == nil {
		own.shutdownErr = err
	}
	own.shutdownErrMu.Unlock()
}

type managedGRPCService struct {
	owner  *ServiceContext
	server types.GRPCServerLifecycle
}

func (s *managedGRPCService) Start() {
	if s.owner.LegacyMachineIDStartupInterrupted() {
		s.owner.SetRunState(false)
		return
	}
	s.server.Start()
}

func (s *managedGRPCService) Stop() { s.owner.SetRunState(false) }

// RuntimeError 返回服务运行期的稳定终态错误。
func (own *ServiceContext) RuntimeError() error {
	own.runtimeErrMu.RLock()
	defer own.runtimeErrMu.RUnlock()
	return own.runtimeErr
}

func (own *ServiceContext) setRuntimeError(err error) {
	if err == nil {
		return
	}
	own.runtimeErrMu.Lock()
	if own.runtimeErr == nil {
		own.runtimeErr = err
		if own.runtimeFailure == nil {
			own.runtimeFailure = make(chan error, 1)
		}
		own.runtimeFailure <- err
	}
	own.runtimeErrMu.Unlock()
}

// Failure 返回服务运行期终态错误。每个 ServiceContext 最多发布一次。
func (own *ServiceContext) Failure() <-chan error {
	own.runtimeErrMu.Lock()
	defer own.runtimeErrMu.Unlock()
	if own.runtimeFailure == nil {
		own.runtimeFailure = make(chan error, 1)
		if own.runtimeErr != nil {
			own.runtimeFailure <- own.runtimeErr
		}
	}
	return own.runtimeFailure
}

// SetGRPCServer 将服务专属 gRPC 生命周期交给 ServiceContext 管理。
func (own *ServiceContext) SetGRPCServer(server types.GRPCServerLifecycle) {
	own.lifecycleMu.Lock()
	own.grpcServer = server
	own.lifecycleMu.Unlock()
	own.superviseGRPC(server)
}

func (own *ServiceContext) waitForGRPCReady(ctx context.Context, server types.GRPCServerLifecycle) error {
	if server == nil {
		return nil
	}
	select {
	case <-server.Ready():
		select {
		case <-server.Done():
			if err := server.Err(); err != nil {
				return err
			}
			return errors.New("grpc server stopped before discovery registration")
		default:
			return nil
		}
	case <-server.Done():
		if err := server.Err(); err != nil {
			return err
		}
		return errors.New("grpc server stopped before becoming ready")
	case <-ctx.Done():
		return fmt.Errorf("wait for grpc ready: %w", ctx.Err())
	}
}

func (own *ServiceContext) superviseGRPC(server types.GRPCServerLifecycle) {
	if server == nil {
		return
	}
	own.grpcSupervisorOnce.Do(func() {
		go func() {
			<-server.Done()
			if err := server.Err(); err != nil {
				own.setRuntimeError(err)
			}
			if own.RuntimeError() != nil {
				own.SetRunState(false)
			}
		}()
	})
}

func (own *ServiceContext) beginLifecycleOperation() {
	_ = own.beginLifecycleOperationContext(context.Background())
}

func (own *ServiceContext) beginLifecycleOperationContext(ctx context.Context) error {
	own.lifecycleOpOnce.Do(func() {
		own.lifecycleOp = make(chan struct{}, 1)
		own.lifecycleOp <- struct{}{}
	})
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-own.lifecycleOp:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (own *ServiceContext) endLifecycleOperation() {
	own.lifecycleOp <- struct{}{}
}

func (own *ServiceContext) shutdownWaiter() (<-chan struct{}, bool) {
	own.lifecycleMu.Lock()
	defer own.lifecycleMu.Unlock()
	if !own.terminated {
		return nil, false
	}
	if own.shutdownDone == nil {
		own.shutdownDone = make(chan struct{})
	}
	return own.shutdownDone, true
}

func (own *ServiceContext) completeShutdown() {
	own.lifecycleMu.Lock()
	if !own.terminated {
		own.lifecycleMu.Unlock()
		return
	}
	if own.shutdownDone == nil {
		own.shutdownDone = make(chan struct{})
	}
	done := own.shutdownDone
	own.lifecycleMu.Unlock()
	own.shutdownOnce.Do(func() { close(done) })
}

func (own *ServiceContext) SetRunState(state bool) {
	own.beginLifecycleOperation()
	abortStartup := false
	defer func() {
		own.endLifecycleOperation()
		if abortStartup {
			own.SetRunState(false)
		}
	}()

	own.lifecycleMu.Lock()
	if own.terminated {
		own.lifecycleMu.Unlock()
		return
	}
	if state && !own.isStart.Load() && own.LegacyMachineIDStartupInterrupted() {
		own.lifecycleMu.Unlock()
		abortStartup = true
		return
	}
	if own.isStart.Load() == state {
		if state {
			own.lifecycleMu.Unlock()
			return
		}
	} else {
		own.isStart.Store(state)
	}
	if !state {
		own.terminated = true
		own.providerSwitchActive = false
		if own.shutdownStarted != nil {
			close(own.shutdownStarted)
		}
		if own.shutdownDone == nil {
			own.shutdownDone = make(chan struct{})
		}
	}
	provider := own.ClusterProvider
	switcher := own.ClusterSwitcher
	membership := own.membership
	broker := own.CrossNodeBroker
	mqManager := own.MQManager
	serviceEventBridge := own.ServiceEventBridge
	cacheNotificationBridge := own.cacheNotificationBridge
	authNotificationBridge := own.authNotificationBridge
	routeWebSocketHub := own.RouteWebSocketHub
	routeCacheManager := own.RouteCacheManager
	publicRateLimiter := own.PublicRateLimiter
	authRevocationManager := own.AuthRevocationManager
	hmacAuthLifecycle := own.hmacAuthLifecycle
	serviceResolver := own.ServiceResolver
	transportSelector := own.TransportSelector
	ownsClusterProvider := own.ownsClusterProvider
	grpcServer := own.grpcServer
	var httpServer httpShutdownLifecycle
	if own.Service != nil && own.Service.HttpServer != nil {
		httpServer, _ = own.Service.HttpServer.(httpShutdownLifecycle)
	}
	resources := own.resources
	serviceName := ""
	if own.Service != nil {
		serviceName = own.Service.Name
	}
	own.lifecycleMu.Unlock()

	if state {
		readyCtx, cancel := context.WithTimeout(own.registrationParentContext(), own.lifecycleDuration())
		readyErr := own.waitForGRPCReady(readyCtx, grpcServer)
		cancel()
		if readyErr != nil {
			if own.LegacyMachineIDStartupInterrupted() {
				abortStartup = true
				return
			}
			own.settleLegacyMachineID(false)
			own.setRuntimeError(readyErr)
			own.isStart.Store(false)
			if own.stableIdentity != nil {
				own.stableIdentity.beginStop()
			}
			if own.Config.Cluster.Mode == "on" || own.stableIdentity != nil {
				panic(fmt.Sprintf("grpc: service %s failed before discovery registration: %v", own.Service.Name, readyErr))
			}
			return
		}
		nodeID, node, interval := own.clusterMembershipConfig()
		if provider != nil && membership == nil {
			var err error
			membership, err = own.startMembership(provider, node, interval, grpcServer)
			if err != nil {
				if own.LegacyMachineIDStartupInterrupted() {
					abortStartup = true
					return
				}
				if own.Config.Cluster.Mode == "auto" && own.stableIdentity == nil && own.legacyMachineID == nil && provider != own.localFallback() {
					failedProvider := provider
					registerErr := err
					if cleanupErr := own.cleanupFailedRegistration(failedProvider, node.ID, registerErr); cleanupErr != nil {
						err = errors.Join(registerErr, cleanupErr)
					} else {
						provider = own.localFallback()
						logx.Infow("cluster_degraded",
							logx.Field("service", own.Service.Name),
							logx.Field("provider", failedProvider.Name()),
							logx.Field("fallback_provider", provider.Name()),
							logx.Field("error", registerErr),
						)
						membership, err = own.startMembership(provider, node, interval, grpcServer)
					}
					if err == nil {
						own.lifecycleMu.Lock()
						own.ClusterProvider = provider
						own.ownsClusterProvider = false
						own.ClusterSwitcher = cluster.NewClusterSwitcher(provider, own.Service.Name)
						if own.ServiceResolver != nil {
							own.ServiceResolver.SetProvider(provider)
						}
						own.lifecycleMu.Unlock()
						if ownsClusterProvider {
							if closeErr := failedProvider.Close(); closeErr != nil {
								logx.Errorw("cluster_provider_close_failed",
									logx.Field("service", own.Service.Name),
									logx.Field("provider", failedProvider.Name()),
									logx.Field("error", closeErr),
								)
							}
						}
					}
				}
				if err != nil {
					startupErr := fmt.Errorf("cluster registration failed for service %s using provider %s: %w",
						own.Service.Name, provider.Name(), err)
					own.failStartup(startupErr, grpcServer)
					if own.Config.Cluster.Mode == "on" || own.stableIdentity != nil {
						panic(startupErr)
					}
					return
				}
			}
		}
		if provider != nil && membership != nil && broker == nil {
			broker = cluster.NewCrossNodeNoticeBroker(provider, own.Service.Name, nodeID)
			if own.TransportSelector != nil {
				broker.SetSender(own.makeCrossNodeSender())
			}
			types.SetCrossNodeForwarderForService(own.Service.Name, broker)
		}
		own.lifecycleMu.Lock()
		own.nodeID = nodeID
		own.membership = membership
		own.CrossNodeBroker = broker
		own.lifecycleMu.Unlock()
		if own.stableIdentity != nil {
			own.stableIdentity.running.Store(true)
		}
		own.superviseGRPC(grpcServer)
	} else {
		defer func() {
			if r := recover(); r != nil {
				own.recordShutdownError(fmt.Errorf("service shutdown panic: %v", r))
				defer panic(r)
			}
			own.clearShutdownFields()
			if own.stableIdentity != nil {
				own.recordShutdownError(own.stableIdentity.close(own.ShutdownError() == nil))
			}
			if own.Service != nil {
				contextRegistry.remove(own.Service.Name, own)
			}
			own.completeShutdown()
		}()

		shutdownDeadline := time.Now().Add(own.shutdownBudgetDuration())
		boundedPhaseCtx := func(capDuration time.Duration) (context.Context, context.CancelFunc) {
			rem := time.Until(shutdownDeadline)
			if rem <= 0 {
				return context.WithTimeout(context.Background(), time.Nanosecond)
			}
			if capDuration > 0 && capDuration < rem {
				rem = capDuration
			}
			return context.WithTimeout(context.Background(), rem)
		}

		// Phase 1: 切断新准入与服务发现，确保上游停止向本实例派发新流量。
		if own.stableIdentity != nil {
			own.stableIdentity.beginStop()
		}
		if grpcServer != nil {
			grpcServer.BeginShutdown()
		}
		if shutdown, ok := switcher.(cluster.ProviderSwitchShutdown); ok {
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			own.recordShutdownError(shutdown.Shutdown(ctx, provider))
			cancel()
		}
		if membership != nil {
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			own.recordShutdownError(membership.Stop(ctx))
			cancel()
			membership = nil
		}
		own.settleLegacyMachineID(false)

		// Phase 2: 并行排空在途 HTTP、gRPC 与 HMAC Hook，严格早于托管资源关闭。
		if hmacAuthLifecycle != nil {
			hmacAuthLifecycle.cancel()
		}
		var drainWG sync.WaitGroup
		if httpServer != nil {
			drainWG.Add(1)
			go func() {
				defer drainWG.Done()
				ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
				if err := httpServer.ShutdownContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
					own.recordShutdownError(err)
					logx.Errorw("http_server_stop_failed",
						logx.Field("service", serviceName),
						logx.Field("error", err),
					)
				} else if err != nil {
					own.recordShutdownError(err)
				}
				cancel()
			}()
		}
		if grpcServer != nil {
			drainWG.Add(1)
			go func() {
				defer drainWG.Done()
				ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
				if err := grpcServer.StopContext(ctx); err != nil {
					own.recordShutdownError(err)
					logx.Errorw("grpc_server_stop_failed",
						logx.Field("service", serviceName),
						logx.Field("error", err),
					)
				}
				cancel()
			}()
		}
		if hmacAuthLifecycle != nil {
			drainWG.Add(1)
			go func() {
				defer drainWG.Done()
				hmacDone := make(chan struct{})
				go func() {
					hmacAuthLifecycle.wg.Wait()
					close(hmacDone)
				}()
				ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
				defer cancel()
				select {
				case <-hmacDone:
				case <-ctx.Done():
					err := fmt.Errorf("HMAC authentication hooks did not stop within %s", own.lifecycleDuration())
					own.recordShutdownError(err)
					logx.Errorw("hmac_auth_shutdown_timeout",
						logx.Field("service", serviceName),
						logx.Field("timeout", own.lifecycleDuration()),
					)
				}
			}()
		}
		drainWG.Wait()

		// Phase 3: 入口已排空，注销路由并关闭托管资源（底层传输与 MQ 仍保持存活）。
		if own.Router != nil {
			own.Router.unregisterRouterInfos()
		}
		if resources != nil {
			ctx, cancel := context.WithTimeout(context.Background(), own.resourceCloseDuration(shutdownDeadline))
			if err := resources.Close(ctx); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("service_managed_resources_close_failed",
					logx.Field("service", serviceName),
					logx.Field("error", err),
				)
			}
			cancel()
		}

		// Phase 4: 关闭内部桥接、缓存、事件总线、跨节点转发、出站传输、发现 Provider、MQ 与撤销管理器。
		if cacheNotificationBridge != nil {
			if err := cacheNotificationBridge.Close(); err != nil {
				own.recordShutdownError(err)
			}
		}
		if authNotificationBridge != nil {
			if err := authNotificationBridge.Close(); err != nil {
				own.recordShutdownError(err)
			}
		}
		if authRevocationManager != nil {
			authRevocationManager.BeginClose()
		}
		if routeWebSocketHub != nil {
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			if err := routeWebSocketHub.Close(ctx); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("route_websocket_hub_close_failed",
					logx.Field("service", serviceName),
					logx.Field("error", err),
				)
			}
			cancel()
		}
		if routeCacheManager != nil {
			routeCacheManager.Close()
		}
		if publicRateLimiter != nil {
			publicRateLimiter.Close()
		}
		if serviceEventBridge != nil {
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			if err := serviceEventBridge.Close(ctx); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("service_event_bridge_close_failed",
					logx.Field("service", serviceName),
					logx.Field("error", err),
				)
			}
			cancel()
		}
		if broker != nil {
			types.ClearCrossNodeForwarderForService(serviceName, broker)
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			broker.DrainAndStop(ctx)
			own.recordShutdownError(ctx.Err())
			cancel()
		}
		if stopper, ok := transportSelector.(interface{ Stop(context.Context) error }); ok {
			ctx, cancel := boundedPhaseCtx(own.lifecycleDuration())
			if err := stopper.Stop(ctx); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("transport_client_pool_stop_failed",
					logx.Field("service", serviceName),
					logx.Field("error", err),
				)
			}
			cancel()
		}
		if serviceResolver != nil {
			serviceResolver.Close()
		}
		if ownsClusterProvider && provider != nil {
			if err := provider.Close(); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("cluster_provider_close_failed",
					logx.Field("service", serviceName),
					logx.Field("provider", provider.Name()),
					logx.Field("error", err),
				)
			}
		}
		if mqManager != nil {
			if err := mqManager.Close(); err != nil {
				own.recordShutdownError(err)
				logx.Errorf("mq: close failed: %v", err)
			}
		}
		if authRevocationManager != nil {
			if err := authRevocationManager.Close(); err != nil {
				own.recordShutdownError(err)
				logx.Errorw("auth_revocation_manager_close_failed",
					logx.Field("service", serviceName),
					logx.Field("error", err),
				)
			}
		}
	}

	// 🔧 非阻塞发送，避免死锁
	select {
	case own.StateChan <- state:
		// 发送成功
	default:
		// 通道满了，在当前架构下这不是问题
		logx.Debugf("StateChan已满，跳过状态通知: %s", own.Service.Name)
	}
}

func (own *ServiceContext) failStartup(err error, grpcServer types.GRPCServerLifecycle) {
	own.setRuntimeError(err)
	own.isStart.Store(false)
	if own.stableIdentity != nil {
		own.stableIdentity.beginStop()
	}
	if stopper, ok := own.TransportSelector.(interface{ Stop(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
		own.recordShutdownError(stopper.Stop(ctx))
		cancel()
	}
	if grpcServer == nil {
		return
	}
	grpcServer.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
	_ = grpcServer.StopContext(ctx)
	cancel()
}

func (own *ServiceContext) IsRun() bool {
	return own.isStart.Load()
}

func (own *ServiceContext) SetHttpServer(server types.IRunServer) {
	own.Service.HttpServer = server
}
