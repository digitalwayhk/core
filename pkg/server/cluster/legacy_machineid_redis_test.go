// 本文件通过真实 Redis 验证启动租约过期后的 fencing。
package cluster_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/stretchr/testify/require"
)

func TestRedisLegacyMachineIDLeaseFencesExpiredOwner(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("需要独占 CORE_TEST_REDIS_ADDR")
	}
	p, err := cluster.NewRedisProvider(addr, 0, fmt.Sprintf("core:test:legacy-fence:%d", time.Now().UnixNano()), 250*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	ctx := context.Background()
	old := &cluster.NodeInfo{ID: "expired", ServiceName: "fence", DataCenterID: 1, MachineID: 0}
	next := &cluster.NodeInfo{ID: "successor", ServiceName: "fence", DataCenterID: 1, MachineID: 0, Port: 32123}
	lease, err := p.ReserveLegacyMachineID(ctx, old)
	require.NoError(t, err)
	require.ErrorIs(t, p.Register(ctx, next), cluster.ErrSlotConflict)
	nodes, err := p.List(ctx, "fence")
	require.NoError(t, err)
	require.Empty(t, nodes)
	time.Sleep(300 * time.Millisecond)
	require.ErrorIs(t, lease.Renew(ctx), cluster.ErrRegistrationFenced)
	require.ErrorIs(t, lease.Publish(ctx, old), cluster.ErrRegistrationFenced)
	successor, err := p.ReserveLegacyMachineID(ctx, next)
	require.NoError(t, err)
	require.NoError(t, lease.Release(ctx))
	require.ErrorIs(t, lease.Renew(ctx), cluster.ErrRegistrationFenced)
	require.ErrorIs(t, lease.Publish(ctx, old), cluster.ErrRegistrationFenced)
	require.NoError(t, successor.Publish(ctx, next))
	require.NoError(t, lease.Release(ctx))
	recovered, err := p.Get(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, 32123, recovered.Port)
	require.Equal(t, cluster.NodeStatusRunning, recovered.Status)
}
