// 本文件验证 Core v1.17.11 针对 Redis MQ 热路径空闲放大与命令预算的优化收益及不变量。
package mq

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type commandBudgetHook struct {
	total    atomic.Int64
	evalsha  atomic.Int64
	memUsage atomic.Int64
	xlen     atomic.Int64
	cmdType  atomic.Int64
	refsLua  atomic.Int64
}

func (*commandBudgetHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (h *commandBudgetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			h.record(c)
		}
		return next(ctx, cmds)
	}
}

func (h *commandBudgetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.record(cmd)
		return next(ctx, cmd)
	}
}

func (h *commandBudgetHook) record(cmd redis.Cmder) {
	args := cmd.Args()
	if len(args) == 0 {
		return
	}
	h.total.Add(1)
	name := strings.ToLower(fmt.Sprint(args[0]))
	switch name {
	case "evalsha", "eval":
		h.evalsha.Add(1)
		if len(args) > 1 && fmt.Sprint(args[1]) == redisOwnershipReferencesScript.Hash() {
			h.refsLua.Add(1)
		}
	case "memory":
		if len(args) > 1 && strings.EqualFold(fmt.Sprint(args[1]), "usage") {
			h.memUsage.Add(1)
		}
	case "xlen":
		h.xlen.Add(1)
	case "type":
		h.cmdType.Add(1)
	}
}

func (h *commandBudgetHook) reset() {
	h.total.Store(0)
	h.evalsha.Store(0)
	h.memUsage.Store(0)
	h.xlen.Store(0)
	h.cmdType.Store(0)
	h.refsLua.Store(0)
}

func TestRedisOwnedIdleAndReferencesRevisionBudget(t *testing.T) {
	if os.Getenv("CORE_TEST_REDIS_ADDR") == "" {
		t.Skip("NOT_RUN: CORE_TEST_REDIS_ADDR")
	}
	runMeasure := func(t *testing.T, legacy bool) (evalshaCount, refsCount int64) {
		t.Helper()
		if legacy {
			t.Setenv("CORE_MQ_LEGACY_OWNED_SCAN", "1")
			t.Setenv("CORE_MQ_LEGACY_OWNED_REFS", "1")
			t.Setenv("CORE_MQ_LEGACY_POLL", "1")
		}
		p := newPoolBudgetProvider(t, 8, 8)
		ctx := context.Background()
		require.NoError(t, redisOwnershipReferencesScript.Load(ctx, p.client).Err())
		hook := &commandBudgetHook{}
		p.client.AddHook(hook)
		m := ownership.Manifest{
			Scope:    fmt.Sprintf("budget-owned-%v-%d", legacy, time.Now().UnixNano()),
			Service:  "quotes",
			Group:    "quotes",
			Selector: "market-v1",
			Subjects: []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7"},
			Keys:     []string{"market:1", "market:2", "market:3"},
			Window:   8,
			MaxBatch: 8,
		}.Normalize()
		require.NoError(t, p.ProvisionOwnership(ctx, m, 0))
		require.NoError(t, p.BindOwnership(ctx, m))

		var restores atomic.Int64
		var market1Refs atomic.Int64
		runtime, err := p.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
			Manifest:   m,
			InstanceID: "inst-1",
			SessionID:  "boot-1",
			MaxOwned:   3,
			NoDueTasks: true,
			Key:        func(msg *Message) (string, error) { return strings.Split(string(msg.Data), ":")[0], nil },
			Activate:   func(context.Context, ownership.Credential) error { return nil },
			Restore: func(_ context.Context, c ownership.Credential, snap ownership.ReferenceSnapshot) error {
				restores.Add(1)
				if c.Key == "market:1" {
					market1Refs.Store(int64(len(snap.References)))
				}
				return nil
			},
		}, func(context.Context, ownership.Credential, []*Message) error { return nil })
		require.NoError(t, err)
		t.Cleanup(func() { _ = runtime.Close(ctx) })

		store, err := p.OwnershipStore(ctx)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			for _, k := range m.Keys {
				if _, err := store.Resolve(ctx, m.Scope, k); err != nil {
					return false
				}
			}
			return true
		}, 3*time.Second, 10*time.Millisecond)

		hook.reset()
		time.Sleep(1500 * time.Millisecond)
		evalshaCount, refsCount = hook.evalsha.Load(), hook.refsLua.Load()

		if !legacy {
			// Verify ReplaceGateway & CloseGateway still trigger immediate Restore via ReferenceRevision!
			beforeRestore := restores.Load()
			require.NoError(t, store.OpenGateway(ctx, "gw-test", 30*time.Second))
			require.NoError(t, store.ReplaceGateway(ctx, ownership.GatewaySnapshot{
				GatewayID: "gw-test",
				Revision:  1,
				Lease:     30 * time.Second,
				References: []ownership.ScopedReference{{
					Scope: m.Scope, Key: "market:1", SessionID: "s-1", Name: "sub-1",
				}},
			}))
			require.Eventually(t, func() bool {
				return restores.Load() > beforeRestore && market1Refs.Load() == 1
			}, 2*time.Second, 10*time.Millisecond, "ReplaceGateway 必须触发 Restore 立即生效")

			afterReplace := restores.Load()
			require.NoError(t, store.CloseGateway(ctx, "gw-test"))
			require.Eventually(t, func() bool {
				return restores.Load() > afterReplace && market1Refs.Load() == 0
			}, 2*time.Second, 10*time.Millisecond, "CloseGateway 必须立即推进 sequence 并刷新引用")
		}
		require.NoError(t, runtime.Close(ctx))
		return evalshaCount, refsCount
	}

	var legacyEvalsha, legacyRefs, optEvalsha, optRefs int64
	t.Run("legacy", func(t *testing.T) {
		legacyEvalsha, legacyRefs = runMeasure(t, true)
	})
	t.Run("optimized", func(t *testing.T) {
		optEvalsha, optRefs = runMeasure(t, false)
	})
	t.Logf("owned K=3x7 1.5s idle: legacy(evalsha=%d, refs=%d) -> optimized(evalsha=%d, refs=%d)", legacyEvalsha, legacyRefs, optEvalsha, optRefs)
	require.Less(t, optEvalsha, legacyEvalsha/3, "优化后 ownership 空闲 EVALSHA 应大幅下降")
	require.LessOrEqual(t, optRefs, int64(4), "1.5s 内全量 References 应在 Renew=3s 内显著减少")
}

func TestRedisLifecycleStandbySnapshotAndFailClosedFallback(t *testing.T) {
	p := newPoolBudgetProvider(t, 4, 4)
	ctx := context.Background()
	hook := &commandBudgetHook{}
	p.client.AddHook(hook)

	policy := validLifecyclePolicy("required")
	policy.Subject = "lifecycle-snap-subject"
	policy.Reclaim.Interval = 2 * time.Second
	policy.Reclaim.TimeBudget = 500 * time.Millisecond
	policy.Capacity.HardBytes = 64 << 20
	require.NoError(t, p.EnsureLifecycle(ctx, policy))

	owner := newLifecycleController()
	defer owner.stop()
	standby := newLifecycleController()
	defer standby.stop()
	owner.entries[policy.Subject] = &lifecycleEntry{policy: policy, provider: p}
	standby.entries[policy.Subject] = &lifecycleEntry{policy: policy, provider: p}

	require.NoError(t, owner.runOnce(ctx, policy.Subject))
	snapKey := p.lifecycleCapacitySnapshotKey(policy.Subject)
	raw, err := p.client.Get(ctx, snapKey).Result()
	require.NoError(t, err)
	require.Contains(t, raw, policy.Fingerprint()+"|")

	hook.reset()
	for i := 0; i < 4; i++ {
		require.NoError(t, standby.runOnce(ctx, policy.Subject))
	}
	require.Zero(t, hook.memUsage.Load(), "standby 命中快照时不得触发 MEMORY USAGE")
	require.Zero(t, hook.xlen.Load(), "standby 命中快照时不得触发 XLEN")
	require.Zero(t, hook.cmdType.Load(), "standby 命中快照时不得触发 TYPE")

	// 删除快照后必须 fail-closed 回退到直接 4 命令探测。
	require.NoError(t, p.client.Del(ctx, snapKey).Err())
	hook.reset()
	require.NoError(t, standby.runOnce(ctx, policy.Subject))
	require.EqualValues(t, 1, hook.memUsage.Load())
	require.EqualValues(t, 1, hook.xlen.Load())
	require.EqualValues(t, 1, hook.cmdType.Load())
}

func TestRedisKeyedWakeupLatencyAndIdleBudget(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &commandBudgetHook{}
	p.client.AddHook(hook)

	delivered := make(chan time.Time, 2)
	stop, err := p.SubscribeReliable(ctx, "wakeup-keyed", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		KeyConcurrency: 2,
		Count:          8,
	}, func(*Message) error {
		delivered <- time.Now()
		return nil
	})
	require.NoError(t, err)
	defer stop()

	// 稳定进入空闲退避（1s 兜底）后再观测 1.5s 空闲命令预算。
	time.Sleep(550 * time.Millisecond)
	hook.reset()
	time.Sleep(1500 * time.Millisecond)
	idleEvalsha := hook.evalsha.Load()
	idleTotal := hook.total.Load()
	t.Logf("keyed 1.5s idle with wakeup: evalsha=%d total=%d", idleEvalsha, idleTotal)
	require.LessOrEqual(t, idleEvalsha, int64(4), "1.5s 空闲期 keyed EVALSHA 应 <= 4")
	require.LessOrEqual(t, idleTotal, int64(6), "1.5s 空闲期 keyed 总命令应 <= 6")

	sent := time.Now()
	require.NoError(t, p.Publish(ctx, "wakeup-keyed", []byte("ping"), &PublishOptions{OrderingKey: "k-1"}))
	select {
	case recv := <-delivered:
		latency := recv.Sub(sent)
		t.Logf("keyed idle -> publish delivery latency=%s", latency)
		require.Less(t, latency, 100*time.Millisecond, "XREAD 唤醒应立即触发投递而非等待 1s 兜底")
	case <-time.After(time.Second):
		t.Fatal("keyed wakeup failed to deliver message")
	}
}

func TestRedisSerialReliableIdleCommandBudget(t *testing.T) {
	p := newPoolBudgetProvider(t, 4, 4)
	ctx := context.Background()
	hook := &commandBudgetHook{}
	p.client.AddHook(hook)

	stop, err := p.SubscribeReliable(ctx, "serial-idle-budget", ReliableSubscribeOptions{
		Group:    "g",
		Consumer: "c1",
	}, func(*Message) error { return nil })
	require.NoError(t, err)
	defer stop()

	time.Sleep(250 * time.Millisecond)
	hook.reset()
	time.Sleep(1200 * time.Millisecond)
	t.Logf("serial reliable 1.2s idle command count: total=%d evalsha=%d", hook.total.Load(), hook.evalsha.Load())
	require.LessOrEqual(t, hook.total.Load(), int64(3), "空闲串行可靠订阅每秒应低于 ~2 条控制命令")

	// 验证消息到达仍能立即消费。
	got := make(chan string, 1)
	stop2, err := p.SubscribeReliable(ctx, "serial-fast-deliver", ReliableSubscribeOptions{
		Group:    "g",
		Consumer: "c2",
	}, func(m *Message) error {
		got <- string(m.Data)
		return nil
	})
	require.NoError(t, err)
	defer stop2()
	require.NoError(t, p.Publish(ctx, "serial-fast-deliver", []byte("hello"), nil))
	select {
	case v := <-got:
		require.Equal(t, "hello", v)
	case <-time.After(time.Second):
		t.Fatal("serial subscriber did not deliver message")
	}
}

func TestRedisConsumerCleanupOnlyDeletesIdleZeroPending(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	policy := validLifecyclePolicy("required")
	policy.Subject = "consumer-gc-subject"
	require.NoError(t, p.EnsureLifecycle(ctx, policy))

	streamKey := p.streamKey(policy.Subject)
	group := policy.RequiredGroups[0].Name
	require.NoError(t, p.Publish(ctx, policy.Subject, []byte("keep-pending"), nil))
	// dead-pending consumes message without ACK (pending=1); dead-idle claims none (pending=0).
	_, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: group, Consumer: "dead-pending", Streams: []string{streamKey, ">"}, Count: 1, Block: -1,
	}).Result()
	require.NoError(t, err)
	_, err = p.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: group, Consumer: "dead-idle", Streams: []string{streamKey, ">"}, Count: 1, Block: -1,
	}).Result()
	require.ErrorIs(t, err, redis.Nil)

	time.Sleep(40 * time.Millisecond)
	p.cleanupIdleConsumersWithCutoff(ctx, streamKey, policy, 20*time.Millisecond)

	consumers, err := p.client.XInfoConsumers(ctx, streamKey, group).Result()
	require.NoError(t, err)
	names := make([]string, 0, len(consumers))
	for _, c := range consumers {
		names = append(names, c.Name)
	}
	require.Contains(t, names, "dead-pending", "绝不能删除 pending>0 的 consumer")
	require.NotContains(t, names, "dead-idle", "pending==0 且超 idle 阈值的 consumer 应被清理")
}

func TestRedisPoolClientNameIsSet(t *testing.T) {
	base := newPoolBudgetProvider(t, 2, 2)
	cfg := config.RedisStreamMQConfig{
		Addr:       base.addr,
		Prefix:     fmt.Sprintf("core:clientname:%d", time.Now().UnixNano()),
		ClientName: "user-service",
	}
	p := NewRedisStreamProviderWithConfig(cfg)
	ctx := context.Background()
	require.NoError(t, p.Connect(ctx))
	defer p.Close()

	require.Equal(t, "user-service:cmd", p.client.Options().ClientName)
	require.Equal(t, "user-service:blk", p.blockingClient.Options().ClientName)
	clientName, err := p.client.ClientGetName(ctx).Result()
	require.NoError(t, err)
	require.Equal(t, "user-service:cmd", clientName)
}
