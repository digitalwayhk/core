// 本文件实现显式 gRPC 预排空，用于在停止容器前先摘除 Redis 发现并排空已受理 RPC。
package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	grpctransport "github.com/digitalwayhk/core/pkg/server/transport/grpc"
	"github.com/zeromicro/go-zero/core/logx"
)

type grpcPreDrain struct {
	handoff       time.Duration
	withdrawn     bool
	handoffUntil  time.Time
	drained       bool
	drainedLogged bool
}

var (
	errPreDrainInvalidArgs      = errors.New("grpc pre-drain: context and positive handoff window are required")
	errPreDrainMissingDeadline  = errors.New("grpc pre-drain: context must have a deadline")
	errPreDrainShortDeadline    = errors.New("grpc pre-drain: deadline must cover the handoff window")
	errPreDrainMigrationActive  = errors.New("grpc pre-drain: discovery provider migration must be idle")
	errPreDrainUnavailable      = errors.New("grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")
	errPreDrainHandoffMismatch  = errors.New("grpc pre-drain: retry requires the original handoff window")
)

// PrepareGRPCDrain 对运行中的 Redis stable 或 legacy AutoMachineID 服务执行 gRPC 预排空：
// 先将健康状态置为 NOT_SERVING 并定向摘除 Redis 发现（保留槽位与持久 owner），
// 等待 handoff 窗口让上游刷新快照后，再优雅等待已受理 RPC 完成，而不关闭进程。
func (own *ServiceContext) PrepareGRPCDrain(ctx context.Context, handoff time.Duration) error {
	if ctx == nil || handoff <= 0 {
		return errPreDrainInvalidArgs
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return errPreDrainMissingDeadline
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Until(deadline) <= handoff {
		return errPreDrainShortDeadline
	}
	if own == nil {
		return errPreDrainUnavailable
	}

	if err := own.beginLifecycleOperationContext(ctx); err != nil {
		return err
	}

	own.lifecycleMu.Lock()
	terminated := own.terminated
	running := own.isStart.Load()
	provider := own.ClusterProvider
	switcher := own.ClusterSwitcher
	membership := own.membership
	nodeID := own.nodeID
	serviceName := ""
	if own.Service != nil {
		serviceName = own.Service.Name
	}
	rawGRPC := own.grpcServer
	stable := own.stableIdentity
	legacy := own.legacyMachineID
	state := own.preDrain

	grpcServer, okGRPC := rawGRPC.(*grpctransport.Server)
	redisProvider, okRedis := provider.(*cluster.RedisProvider)
	eligibleMode := stable != nil || (legacy != nil && legacy.published && legacy.lease.AppliesTo(redisProvider, nodeID))
	if terminated || !running || own.RuntimeError() != nil || !okGRPC || grpcServer == nil || !okRedis || redisProvider == nil || membership == nil || !eligibleMode {
		own.lifecycleMu.Unlock()
		own.endLifecycleOperation()
		return errPreDrainUnavailable
	}
	if !own.providerMigrationIdleLocked(switcher, provider) {
		own.lifecycleMu.Unlock()
		own.endLifecycleOperation()
		return errPreDrainMigrationActive
	}
	if state != nil && state.handoff != handoff {
		own.lifecycleMu.Unlock()
		own.endLifecycleOperation()
		return errPreDrainHandoffMismatch
	}
	if state != nil && state.drained {
		own.lifecycleMu.Unlock()
		own.endLifecycleOperation()
		return nil
	}
	if own.shutdownStarted == nil {
		own.shutdownStarted = make(chan struct{})
	}
	shutdownStarted := own.shutdownStarted
	own.lifecycleMu.Unlock()

	if err := grpcServer.BeginPreDrain(); err != nil {
		own.endLifecycleOperation()
		logx.Errorw("grpc_pre_drain_incomplete",
			logx.Field("service", serviceName),
			logx.Field("node_id", nodeID),
			logx.Field("error", err),
		)
		return err
	}

	own.lifecycleMu.Lock()
	if state == nil {
		state = &grpcPreDrain{handoff: handoff}
		own.preDrain = state
	}
	needWithdraw := !state.withdrawn
	own.lifecycleMu.Unlock()

	if needWithdraw {
		if err := membership.WithdrawOwnedRedisDiscovery(ctx); err != nil {
			own.endLifecycleOperation()
			logx.Errorw("grpc_pre_drain_incomplete",
				logx.Field("service", serviceName),
				logx.Field("node_id", nodeID),
				logx.Field("error", err),
			)
			return fmt.Errorf("grpc pre-drain: withdraw discovery: %w", err)
		}
		own.lifecycleMu.Lock()
		state.withdrawn = true
		state.handoffUntil = time.Now().Add(handoff)
		own.lifecycleMu.Unlock()
		logx.Infow("grpc_pre_drain_discovery_withdrawn",
			logx.Field("service", serviceName),
			logx.Field("node_id", nodeID),
			logx.Field("handoff", handoff.String()),
		)
	}

	own.lifecycleMu.Lock()
	handoffUntil := state.handoffUntil
	own.lifecycleMu.Unlock()
	// 释放生命周期操作锁后再等待 handoff 窗口和在途 RPC，避免阻塞并发停机。
	own.endLifecycleOperation()

	if remaining := time.Until(handoffUntil); remaining > 0 {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			err := fmt.Errorf("grpc pre-drain: wait for accepted RPCs: %w", ctx.Err())
			logx.Errorw("grpc_pre_drain_incomplete",
				logx.Field("service", serviceName),
				logx.Field("node_id", nodeID),
				logx.Field("error", err),
			)
			return err
		case <-shutdownStarted:
			logx.Errorw("grpc_pre_drain_incomplete",
				logx.Field("service", serviceName),
				logx.Field("node_id", nodeID),
				logx.Field("error", errPreDrainUnavailable),
			)
			return errPreDrainUnavailable
		case <-grpcServer.Done():
			if err := grpcServer.Err(); err != nil {
				wrapped := fmt.Errorf("grpc pre-drain: wait for accepted RPCs: %w", err)
				logx.Errorw("grpc_pre_drain_incomplete",
					logx.Field("service", serviceName),
					logx.Field("node_id", nodeID),
					logx.Field("error", wrapped),
				)
				return wrapped
			}
			if err := grpcServer.LastStopError(); err != nil {
				wrapped := fmt.Errorf("grpc pre-drain: wait for accepted RPCs: %w", err)
				logx.Errorw("grpc_pre_drain_incomplete",
					logx.Field("service", serviceName),
					logx.Field("node_id", nodeID),
					logx.Field("error", wrapped),
				)
				return wrapped
			}
		}
	}

	if err := grpcServer.WaitPreDrain(ctx); err != nil {
		wrapped := fmt.Errorf("grpc pre-drain: wait for accepted RPCs: %w", err)
		logx.Errorw("grpc_pre_drain_incomplete",
			logx.Field("service", serviceName),
			logx.Field("node_id", nodeID),
			logx.Field("error", wrapped),
		)
		return wrapped
	}

	own.lifecycleMu.Lock()
	if own.terminated {
		own.lifecycleMu.Unlock()
		logx.Errorw("grpc_pre_drain_incomplete",
			logx.Field("service", serviceName),
			logx.Field("node_id", nodeID),
			logx.Field("error", errPreDrainUnavailable),
		)
		return errPreDrainUnavailable
	}
	state.drained = true
	shouldLog := !state.drainedLogged
	if shouldLog {
		state.drainedLogged = true
	}
	own.lifecycleMu.Unlock()

	if shouldLog {
		logx.Infow("grpc_pre_drain_transport_drained",
			logx.Field("service", serviceName),
			logx.Field("node_id", nodeID),
		)
	}
	return nil
}

func (own *ServiceContext) providerMigrationIdleLocked(switcher cluster.ProviderSwitcher, provider cluster.DiscoveryProvider) bool {
	if own.providerSwitchActive {
		return false
	}
	if switcher == nil {
		return true
	}
	if switcher.Current() != provider {
		return false
	}
	if idleChecker, ok := switcher.(interface{ MigrationIdle() bool }); ok {
		return idleChecker.MigrationIdle()
	}
	return true
}
