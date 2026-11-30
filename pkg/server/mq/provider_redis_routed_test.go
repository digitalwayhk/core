// 本文件验证包内多分片 Redis Streams 路由 Provider 的端到端路由、批次保序与 fail-closed 不变量。
package mq

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func routedShardConfigs(t *testing.T) ([3]struct {
	addr string
	db   int
}, string) {
	t.Helper()
	var targets [3]struct {
		addr string
		db   int
	}
	if raw := strings.TrimSpace(os.Getenv("CORE_TEST_REDIS_SHARD_ADDRS")); raw != "" {
		parts := strings.Split(raw, ",")
		require.Len(t, parts, 3, "CORE_TEST_REDIS_SHARD_ADDRS must have 3 comma-separated addresses")
		for i, p := range parts {
			targets[i].addr = strings.TrimSpace(p)
			targets[i].db = 0
		}
	} else {
		addr := os.Getenv("CORE_TEST_REDIS_ADDR")
		if addr == "" {
			t.Skip("NOT_RUN: set CORE_TEST_REDIS_ADDR or CORE_TEST_REDIS_SHARD_ADDRS")
		}
		for i := range targets {
			targets[i].addr = addr
			targets[i].db = i + 1
		}
	}
	prefix := fmt.Sprintf("core:routed:%d", time.Now().UnixNano())
	return targets, prefix
}

func TestRoutedRedisProviderShardingBatchAndFailClosed(t *testing.T) {
	targets, prefix := routedShardConfigs(t)
	ctx := context.Background()

	cfg := config.MQConfig{
		Mode:     "on",
		Provider: "redis-stream",
		Usage:    []string{"event-stream"},
		RedisStream: config.RedisStreamMQConfig{
			Prefix:       prefix,
			ClientName:   "routed-test",
			DefaultShard: "home",
			Shards: []config.RedisStreamShardConfig{
				{
					Name: "home", Addr: targets[0].addr, DB: targets[0].db,
					Subjects: []string{"owned.a", "owned.b", "orders.retry", "orders.dlq"},
				},
				{
					Name: "edge", Addr: targets[1].addr, DB: targets[1].db,
					Subjects:        []string{"users.updated"},
					SubjectPrefixes: []string{"quotations."},
				},
				{
					Name: "flow", Addr: targets[2].addr, DB: targets[2].db,
					Subjects: []string{"trades.filled"},
				},
			},
		},
	}
	mgr, err := BuildManager(ctx, &cfg)
	require.NoError(t, err)
	defer mgr.Close()

	// 1. 验证 Publish 按精确 -> 前缀 -> defaultShard 路由到对应物理库/DB。
	require.NoError(t, mgr.Publish(ctx, "unlisted.subject", []byte("home-val"), nil))
	require.NoError(t, mgr.Publish(ctx, "quotations.depth.update", []byte("edge-val"), nil))
	require.NoError(t, mgr.Publish(ctx, "trades.filled", []byte("flow-val"), &PublishOptions{OrderingKey: "k1"}))

	checkStreamExists := func(idx int, subject string, want int64) {
		c := redis.NewClient(&redis.Options{Addr: targets[idx].addr, DB: targets[idx].db})
		defer c.Close()
		n, err := c.XLen(ctx, prefix+":"+subject).Result()
		require.NoError(t, err)
		require.EqualValues(t, want, n, "shard %d stream %s", idx, subject)
	}
	checkStreamExists(0, "unlisted.subject", 1)
	checkStreamExists(1, "unlisted.subject", 0)
	checkStreamExists(2, "unlisted.subject", 0)

	checkStreamExists(1, "quotations.depth.update", 1)
	checkStreamExists(0, "quotations.depth.update", 0)

	checkStreamExists(2, "trades.filled", 1)
	checkStreamExists(0, "trades.filled", 0)

	// 2. 验证 PublishBatch 跨三个分片路由，并精确保持每条返回错误的索引顺序。
	routed := mgr.Current().(*routedRedisStreamProvider)
	batch := []BatchPublishItem{
		{Subject: "unlisted.subject", Data: []byte("h2")},
		{Subject: "", Data: []byte("bad-empty-subject")}, // 保留验证不会错乱索引（空 subject 也会按路由进 home，改为模拟关闭前全 nil 顺序）
		{Subject: "quotations.ticker.update", Data: []byte("e2")},
		{Subject: "trades.filled", Data: []byte("f2"), Options: &PublishOptions{OrderingKey: "k2"}},
	}
	batch[1] = BatchPublishItem{Subject: "users.updated", Data: []byte("u1")}
	errs := routed.PublishBatch(ctx, batch)
	require.Len(t, errs, len(batch))
	for i, e := range errs {
		require.NoError(t, e, "batch item %d", i)
	}
	checkStreamExists(0, "unlisted.subject", 2)
	checkStreamExists(1, "users.updated", 1)
	checkStreamExists(1, "quotations.ticker.update", 1)
	checkStreamExists(2, "trades.filled", 2)

	// PublishBatch 在某一个分片连接关闭时，仅该分片对应索引返回错误，其他分片保持成功。
	_ = routed.shards["edge"].Close()
	mixedBatch := []BatchPublishItem{
		{Subject: "trades.filled", Data: []byte("f3")},
		{Subject: "users.updated", Data: []byte("u2")},
		{Subject: "unlisted.subject", Data: []byte("h3")},
		{Subject: "quotations.trade.update", Data: []byte("q3")},
	}
	mixedErrs := routed.PublishBatch(ctx, mixedBatch)
	require.Len(t, mixedErrs, 4)
	require.NoError(t, mixedErrs[0])
	require.Error(t, mixedErrs[1])
	require.NoError(t, mixedErrs[2])
	require.Error(t, mixedErrs[3])
}

func TestRoutedRedisProviderContractsAndFingerprints(t *testing.T) {
	targets, prefix := routedShardConfigs(t)
	ctx := context.Background()

	baseCfg := config.MQConfig{
		Mode:     "on",
		Provider: "redis-stream",
		Usage:    []string{"event-stream"},
		RedisStream: config.RedisStreamMQConfig{
			Prefix:       prefix,
			ClientName:   "svc-a",
			DefaultShard: "home",
			Shards: []config.RedisStreamShardConfig{
				{Name: "home", Addr: targets[0].addr, DB: targets[0].db, Subjects: []string{"owned.a", "owned.b", "src.same", "dlq.same"}},
				{Name: "edge", Addr: targets[1].addr, DB: targets[1].db, Subjects: []string{"dlq.other", "owned.offhome"}},
				{Name: "flow", Addr: targets[2].addr, DB: targets[2].db, Subjects: []string{"flow.work"}},
			},
		},
	}

	mgr, err := BuildManager(ctx, &baseCfg)
	require.NoError(t, err)
	defer mgr.Close()

	// 1. 路由表指纹不一致时即使 Mode=auto 也必须 fail-closed 拒绝启动。
	mismatchCfg := baseCfg
	mismatchCfg.Mode = "auto"
	mismatchCfg.RedisStream.Shards = append([]config.RedisStreamShardConfig(nil), baseCfg.RedisStream.Shards...)
	mismatchCfg.RedisStream.Shards[2] = config.RedisStreamShardConfig{
		Name: "flow", Addr: targets[2].addr, DB: targets[2].db, Subjects: []string{"flow.changed"},
	}
	_, err = BuildManager(ctx, &mismatchCfg)
	require.ErrorIs(t, err, ErrProviderConfiguration)

	// 2. DLQ 必须与源 subject 在同一分片；同分片允许，跨分片拒绝。
	samePolicy := LifecyclePolicy{
		Subject: "src.same", Mode: LifecycleModeObserve,
		RequiredGroups: []ConsumerGroupRequirement{{Name: "g", Start: StartFromAllRetained}},
		Retry:          RetryPolicy{MaxDeliveries: 3, DeadLetterSubject: "dlq.same", HandlerTimeout: time.Second, MaxAckPending: 8},
	}.Normalize()
	require.NoError(t, mgr.Current().(LifecycleMQProvider).EnsureLifecycle(ctx, samePolicy))

	crossDLQ := samePolicy
	crossDLQ.Retry.DeadLetterSubject = "dlq.other"
	err = mgr.Current().(LifecycleMQProvider).EnsureLifecycle(ctx, crossDLQ)
	require.ErrorIs(t, err, ErrProviderConfiguration)

	// 3. Ownership manifest 的所有 subject 必须路由到 home 分片。
	badManifest := ownership.Manifest{
		Scope: "bad-scope", Service: "svc", Group: "svc", Selector: "v1",
		Subjects: []string{"owned.a", "owned.offhome"},
		Keys:     []string{"A"},
	}.Normalize()
	ownedProvider := mgr.Current().(OwnedReliableMQProvider)
	err = ownedProvider.ProvisionOwnership(ctx, badManifest, 0)
	require.ErrorIs(t, err, ErrProviderConfiguration)

	goodManifest := ownership.Manifest{
		Scope: "good-scope", Service: "svc", Group: "svc", Selector: "v1",
		Subjects: []string{"owned.a", "owned.b"},
		Keys:     []string{"A"},
	}.Normalize()
	require.NoError(t, ownedProvider.ProvisionOwnership(ctx, goodManifest, 0))
	require.NoError(t, ownedProvider.BindOwnership(ctx, goodManifest))

	// 4. 在非 home 分片执行 Reliable + Lifecycle（包含 standby snapshot 和 coordinated lease 检查）。
	flowPolicy := LifecyclePolicy{
		Subject: "flow.work", Mode: LifecycleModeEnforce,
		RequiredGroups: []ConsumerGroupRequirement{{Name: "flow-g", Start: StartFromAllRetained}},
		Retention:      RetentionPolicy{MinAge: time.Millisecond},
		Reclaim:        ReclaimBudget{Interval: 500 * time.Millisecond, BatchSize: 100, TimeBudget: 300 * time.Millisecond},
		Capacity:       CapacityPolicy{HardBytes: 16 << 20},
	}.Normalize()
	require.NoError(t, mgr.RequireMessageLifecycle(ctx, flowPolicy))

	var mu sync.Mutex
	var got []string
	var delivered atomic.Int32
	stop, err := mgr.SubscribeReliable(ctx, "flow.work", ReliableSubscribeOptions{
		Group: "flow-g", Consumer: "c1", KeyConcurrency: 2,
	}, func(m *Message) error {
		mu.Lock()
		got = append(got, string(m.Data))
		mu.Unlock()
		delivered.Add(1)
		return nil
	})
	require.NoError(t, err)
	defer stop()

	require.NoError(t, mgr.Publish(ctx, "flow.work", []byte("one"), &PublishOptions{OrderingKey: "A"}))
	require.NoError(t, mgr.Publish(ctx, "flow.work", []byte("two"), &PublishOptions{OrderingKey: "B"}))
	require.Eventually(t, func() bool { return delivered.Load() == 2 }, 3*time.Second, 10*time.Millisecond)
	mu.Lock()
	require.ElementsMatch(t, []string{"one", "two"}, got)
	mu.Unlock()

	routed := mgr.Current().(*routedRedisStreamProvider)
	require.Equal(t, "ok", routed.RuntimeMetricSnapshot(ctx).State)
	require.Eventually(t, func() bool {
		return mgr.RuntimeMetricSnapshot(ctx).State == "ok"
	}, 2*time.Second, 20*time.Millisecond)
	snap := mgr.RuntimeMetricSnapshot(ctx)
	require.GreaterOrEqual(t, snap.Counters["reliable_ack_total"], float64(2))
}

type customFakeMQProvider struct{ MQProvider }

func TestIsBuiltinRedisStreamProvider(t *testing.T) {
	require.False(t, IsBuiltinRedisStreamProvider(nil))
	require.True(t, IsBuiltinRedisStreamProvider(&RedisStreamProvider{}))
	require.True(t, IsBuiltinRedisStreamProvider(&routedRedisStreamProvider{}))
	require.False(t, IsBuiltinRedisStreamProvider(&NATSJetStreamProvider{}))
	require.False(t, IsBuiltinRedisStreamProvider(&customFakeMQProvider{}))
}
