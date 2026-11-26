// 本文件管理 Redis legacy 自动编号在正式运行前的续租和补偿。
package router

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/zeromicro/go-zero/core/logx"
)

type legacyMachineIDStartup struct {
	lease     *cluster.LegacyMachineIDLease
	cancel    context.CancelFunc
	done      chan struct{}
	settle    sync.Once
	stopCtx   context.Context
	stop      context.CancelFunc
	published bool // 由 ServiceContext 生命周期操作串行化
}

func (own *ServiceContext) reserveRedisMachineID(provider *cluster.RedisProvider, maxMachineID int64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
	defer cancel()
	for id := int64(0); id <= maxMachineID; id++ {
		lease, err := provider.ReserveLegacyMachineID(ctx, own.clusterNodeInfo(uint(id)))
		if errors.Is(err, cluster.ErrSlotConflict) {
			continue
		}
		if err != nil {
			if lease != nil {
				releaseCtx, releaseCancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
				err = errors.Join(err, lease.Release(releaseCtx))
				releaseCancel()
			}
			return -1, err
		}
		renewCtx, renewCancel := context.WithCancel(context.Background())
		stopCtx, stop := context.WithCancel(context.Background())
		startup := &legacyMachineIDStartup{lease: lease, cancel: renewCancel, done: make(chan struct{}), stopCtx: stopCtx, stop: stop}
		own.legacyMachineID = startup
		go startup.renew(renewCtx)
		return id, nil
	}
	return -1, fmt.Errorf("cluster: all MachineID slots are full for service=%s DataCenterID=%d", own.Service.Name, own.Config.DataCenterID)
}

func (s *legacyMachineIDStartup) renew(ctx context.Context) {
	defer close(s.done)
	interval := s.lease.TTL() / 3
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			round, cancel := context.WithTimeout(ctx, interval)
			err := s.lease.Renew(round)
			cancel()
			if err != nil && ctx.Err() == nil {
				logx.Errorf("cluster: legacy startup lease renewal: %v", err)
				if errors.Is(err, cluster.ErrRegistrationFenced) {
					return
				}
			}
		}
	}
}

func (own *ServiceContext) settleLegacyMachineID(published bool) {
	if startup := own.legacyMachineID; startup != nil {
		startup.settle.Do(func() {
			startup.published = published
			startup.cancel()
			<-startup.done
			if !published {
				ctx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
				defer cancel()
				own.recordShutdownError(startup.lease.Release(ctx))
			}
		})
	}
}

// UsesLegacyMachineIDReadiness selects listener-owned startup for Redis legacy AutoMachineID.
func (own *ServiceContext) UsesLegacyMachineIDReadiness() bool {
	return own.legacyMachineID != nil
}

// LegacyMachineIDStartupStop records shutdown intent without releasing the lease
// while Initialize is still running. The callback holds only the startup context.
func (own *ServiceContext) LegacyMachineIDStartupStop() context.CancelFunc {
	if own.legacyMachineID == nil {
		return nil
	}
	return own.legacyMachineID.stop
}

// LegacyMachineIDStartupInterrupted reports the existing shutdown intent at startup barriers.
func (own *ServiceContext) LegacyMachineIDStartupInterrupted() bool {
	return own.legacyMachineID != nil && own.legacyMachineID.stopCtx.Err() != nil
}

// Lifecycle operations serialize the transition out of the startup context.
func (own *ServiceContext) registrationParentContext() context.Context {
	if startup := own.legacyMachineID; startup != nil && !startup.published {
		return startup.stopCtx
	}
	return context.Background()
}

// FailLegacyMachineIDStartup releases an unstarted service when its listener fails.
func (own *ServiceContext) FailLegacyMachineIDStartup(err error) {
	own.setRuntimeError(err)
	own.SetRunState(false)
}
