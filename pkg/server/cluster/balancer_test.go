package cluster_test

import (
	"fmt"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeNodes(ids ...string) []*cluster.NodeInfo {
	nodes := make([]*cluster.NodeInfo, len(ids))
	for i, id := range ids {
		nodes[i] = &cluster.NodeInfo{ID: id, ServiceName: "svc", Weight: 1}
	}
	return nodes
}

// ---- RoundRobin ----

func TestRoundRobin_DistributesEvenly(t *testing.T) {
	b := cluster.NewRoundRobinBalancer()
	nodes := makeNodes("a", "b", "c")
	counts := map[string]int{}
	ctx := testCtx()
	for i := 0; i < 30; i++ {
		n, err := b.Pick(ctx, nodes, cluster.BalanceHint{})
		require.NoError(t, err)
		counts[n.ID]++
	}
	for _, c := range counts {
		assert.Equal(t, 10, c)
	}
}

func TestRoundRobin_EmptyReturnsError(t *testing.T) {
	b := cluster.NewRoundRobinBalancer()
	_, err := b.Pick(testCtx(), nil, cluster.BalanceHint{})
	assert.ErrorIs(t, err, cluster.ErrEmptyCandidates)
}

// ---- LocalFirst ----

func TestLocalFirst_PrefersLocalNode(t *testing.T) {
	b := cluster.NewLocalFirstBalancer()
	nodes := makeNodes("a", "b", "local-node")
	n, err := b.Pick(testCtx(), nodes, cluster.BalanceHint{LocalNodeID: "local-node"})
	require.NoError(t, err)
	assert.Equal(t, "local-node", n.ID)
}

func TestLocalFirst_FallsBackToRoundRobin(t *testing.T) {
	b := cluster.NewLocalFirstBalancer()
	nodes := makeNodes("a", "b")
	// local-node not in list
	n, err := b.Pick(testCtx(), nodes, cluster.BalanceHint{LocalNodeID: "not-in-list"})
	require.NoError(t, err)
	assert.NotEmpty(t, n.ID)
}

// ---- ConsistentHash ----

func TestConsistentHash_SameKeyReturnsSameNode(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	nodes := makeNodes("a", "b", "c", "d")
	hint := cluster.BalanceHint{HashKey: "user-42"}
	n1, err := b.Pick(testCtx(), nodes, hint)
	require.NoError(t, err)
	n2, err := b.Pick(testCtx(), nodes, hint)
	require.NoError(t, err)
	assert.Equal(t, n1.ID, n2.ID)
}

func TestConsistentHash_DifferentKeysMayReturnDifferentNodes(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	nodes := makeNodes("a", "b", "c", "d")
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		n, err := b.Pick(testCtx(), nodes, cluster.BalanceHint{HashKey: string(rune('0' + i))})
		require.NoError(t, err)
		seen[n.ID] = true
	}
	// With 20 different keys across 4 nodes we expect multiple nodes to be chosen.
	assert.Greater(t, len(seen), 1)
}

// 相同业务 key 在发现顺序不同的调用方上仍必须命中同一节点。
func TestConsistentHash_CandidateOrderDoesNotChangeOwner(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	forward := makeNodes("node-a", "node-b", "node-c")
	reversed := makeNodes("node-c", "node-b", "node-a")
	hint := cluster.BalanceHint{HashKey: "market:BTCUSDT"}

	first, err := b.Pick(testCtx(), forward, hint)
	require.NoError(t, err)
	second, err := b.Pick(testCtx(), reversed, hint)
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)
}

// ServiceInstanceID 每次进程启动都会变化；一致性哈希必须按稳定端点识别副本，
// 否则仅一个副本重启也会导致市场 owner 全量抖动。
func TestConsistentHash_ServiceRestartKeepsEndpointOwner(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	before := []*cluster.NodeInfo{
		{ID: "positions-a-old", ServiceName: "positions", Address: "10.0.0.1", Port: 8080, GRPCPort: 9080},
		{ID: "positions-b-old", ServiceName: "positions", Address: "10.0.0.2", Port: 8080, GRPCPort: 9080},
	}
	after := []*cluster.NodeInfo{
		{ID: "positions-a-new", ServiceName: "positions", Address: "10.0.0.1", Port: 8080, GRPCPort: 9080},
		{ID: "positions-b-new", ServiceName: "positions", Address: "10.0.0.2", Port: 8080, GRPCPort: 9080},
	}

	for i := 0; i < 200; i++ {
		hint := cluster.BalanceHint{HashKey: fmt.Sprintf("market:%d", i)}
		oldOwner, err := b.Pick(testCtx(), before, hint)
		require.NoError(t, err)
		newOwner, err := b.Pick(testCtx(), after, hint)
		require.NoError(t, err)
		assert.Equal(t, oldOwner.Address, newOwner.Address)
	}
}

// 增加节点时，未迁移的 key 必须继续由原节点处理，避免取模导致近乎全量重映射。
func TestConsistentHash_AddNodeOnlyMovesKeysToNewNode(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	before := makeNodes("node-a", "node-b")
	after := makeNodes("node-a", "node-b", "node-c")

	for i := 0; i < 200; i++ {
		hint := cluster.BalanceHint{HashKey: fmt.Sprintf("market-%d", i)}
		oldNode, err := b.Pick(testCtx(), before, hint)
		require.NoError(t, err)
		newNode, err := b.Pick(testCtx(), after, hint)
		require.NoError(t, err)
		if newNode.ID != "node-c" {
			assert.Equal(t, oldNode.ID, newNode.ID)
		}
	}
}

func TestConsistentHash_ZeroAllocationsAndUniformity(t *testing.T) {
	b := cluster.NewConsistentHashBalancer()
	ctx := testCtx()

	nodesByID := makeNodes("a", "b", "c")
	allocs := testing.AllocsPerRun(100, func() {
		n, err := b.Pick(ctx, nodesByID, cluster.BalanceHint{HashKey: "user:42"})
		if err != nil || n == nil {
			t.Fatal(err)
		}
	})
	assert.Zero(t, allocs, "ConsistentHashBalancer.Pick must be zero-alloc")

	nodesByIP := []*cluster.NodeInfo{
		{ID: "n1", ServiceName: "users", Address: "10.0.0.1", Port: 18080, GRPCPort: 28080},
		{ID: "n2", ServiceName: "users", Address: "10.0.0.2", Port: 18080, GRPCPort: 28080},
		{ID: "n3", ServiceName: "users", Address: "10.0.0.3", Port: 18080, GRPCPort: 28080},
	}
	endpointAllocs := testing.AllocsPerRun(100, func() {
		n, err := b.Pick(ctx, nodesByIP, cluster.BalanceHint{HashKey: "user:42"})
		if err != nil || n == nil {
			t.Fatal(err)
		}
	})
	assert.Zero(t, endpointAllocs, "ConsistentHashBalancer.Pick with endpoints must be zero-alloc")

	idCounts := map[string]int{}
	ipCounts := map[string]int{}
	for i := 1; i <= 600; i++ {
		hint := cluster.BalanceHint{HashKey: fmt.Sprintf("user:%d", i)}
		n1, err := b.Pick(ctx, nodesByID, hint)
		require.NoError(t, err)
		idCounts[n1.ID]++

		n2, err := b.Pick(ctx, nodesByIP, hint)
		require.NoError(t, err)
		ipCounts[n2.Address]++
	}
	for _, id := range []string{"a", "b", "c"} {
		assert.GreaterOrEqual(t, idCounts[id], 120, "id %s skew too low: %v", id, idCounts)
		assert.LessOrEqual(t, idCounts[id], 280, "id %s skew too high: %v", id, idCounts)
	}
	for _, addr := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		assert.GreaterOrEqual(t, ipCounts[addr], 120, "addr %s skew too low: %v", addr, ipCounts)
		assert.LessOrEqual(t, ipCounts[addr], 280, "addr %s skew too high: %v", addr, ipCounts)
	}
}

// ---- Weighted ----

func TestWeighted_HigherWeightPickedMore(t *testing.T) {
	b := cluster.NewWeightedBalancer()
	nodes := []*cluster.NodeInfo{
		{ID: "heavy", ServiceName: "svc", Weight: 9},
		{ID: "light", ServiceName: "svc", Weight: 1},
	}
	counts := map[string]int{}
	for i := 0; i < 100; i++ {
		n, err := b.Pick(testCtx(), nodes, cluster.BalanceHint{})
		require.NoError(t, err)
		counts[n.ID]++
	}
	assert.Greater(t, counts["heavy"], counts["light"])
}
