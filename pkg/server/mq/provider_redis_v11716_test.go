// 本文件验证 v1.17.16 PublishBatch 同 OrderingKey 原子有序屏障：
// 1) len==1 的独立 key 走零 Lua 开销的原生 XADD；
// 2) len>=2 同 key 命中 WRONGTYPE/OOM 时后续同 key 绝不入 Stream，而无关健康 key 正常成功；
// 3) SCRIPT FLUSH 后 NOSCRIPT 精准仅重放未写出的 lane；
// 4) MQManager lifecycle 准入拒絶与 routedRedisStreamProvider 跨分片同 key 波次屏障。
package mq

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type v11716PipelineHook struct {
	evalShaCalls atomic.Int64
	xaddCalls    atomic.Int64
	failNextSha  bool
	oomKey       string
}

func (*v11716PipelineHook) DialHook(n redis.DialHook) redis.DialHook { return n }

func (h *v11716PipelineHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

func (h *v11716PipelineHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		forward := cmds
		if h.failNextSha {
			forward = make([]redis.Cmder, 0, len(cmds))
		}
		for _, c := range cmds {
			switch strings.ToLower(c.Name()) {
			case "evalsha":
				h.evalShaCalls.Add(1)
				if h.failNextSha {
					// 模拟 Redis 7 pre-Eval OOM：脚本在执行任何 Lua 前即被服务端拒绝，不得落入 Stream。
					c.SetErr(errors.New("OOM command not allowed when used memory > 'maxmemory'"))
					continue
				}
			case "xadd":
				h.xaddCalls.Add(1)
			}
			if h.failNextSha {
				forward = append(forward, c)
			}
		}
		if h.failNextSha {
			if len(forward) == 0 {
				return nil
			}
			return next(ctx, forward)
		}
		return next(ctx, cmds)
	}
}

func TestV11716PublishBatchSingleKeyZeroLuaAndSameKeyAtomicOnFault(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()

	hook := &v11716PipelineHook{}
	p.client.AddHook(hook)

	// 1. 纯单消息独立 key：全部直接走 XADD，0 次 EVALSHA。
	singleErrs := p.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "fills", Data: []byte("s1"), Options: &PublishOptions{OrderingKey: "u1", IdempotencyKey: "i1"}},
		{Subject: "fills", Data: []byte("s2"), Options: &PublishOptions{OrderingKey: "u2", IdempotencyKey: "i2"}},
		{Subject: "fills", Data: []byte("s3"), Options: &PublishOptions{IdempotencyKey: "i3"}},
	})
	for _, err := range singleErrs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 0, hook.evalShaCalls.Load(), "len==1 与空 OrderingKey 不应调用 EVALSHA")
	require.EqualValues(t, 3, hook.xaddCalls.Load())

	// 2. 构造同 OrderingKey "k-bad" 的 m1->broken (string WRONGTYPE) + m2->healthy (stream) + 无关 key "k-good"->healthy。
	// 非原子 Pipeline 下 m2 会越过 m1 提前落入 healthy 流；原子脚本必须中止 "k-bad" 后继并放行 "k-good"。
	brokenKey := p.streamKey("broken")
	healthyKey := p.streamKey("healthy")
	require.NoError(t, p.client.Set(ctx, brokenKey, "synthetic-wrongtype", 0).Err())

	hook.evalShaCalls.Store(0)
	hook.xaddCalls.Store(0)

	items := []BatchPublishItem{
		{Subject: "healthy", Data: []byte("good-1"), Options: &PublishOptions{OrderingKey: "k-good", IdempotencyKey: "g1"}},
		{Subject: "broken", Data: []byte("bad-1"), Options: &PublishOptions{OrderingKey: "k-bad", IdempotencyKey: "b1"}},
		{Subject: "healthy", Data: []byte("bad-2-must-not-write"), Options: &PublishOptions{OrderingKey: "k-bad", IdempotencyKey: "b2"}},
		{Subject: "healthy", Data: []byte("bad-3-must-not-write"), Options: &PublishOptions{OrderingKey: "k-bad", IdempotencyKey: "b3"}},
		{Subject: "healthy", Data: []byte("partial-ok"), Options: &PublishOptions{OrderingKey: "k-partial", IdempotencyKey: "p1"}},
		{Subject: "broken", Data: []byte("partial-fail"), Options: &PublishOptions{OrderingKey: "k-partial", IdempotencyKey: "p2"}},
		{Subject: "healthy", Data: []byte("partial-3-must-not-write"), Options: &PublishOptions{OrderingKey: "k-partial", IdempotencyKey: "p3"}},
	}
	errs := p.PublishBatch(ctx, items)
	require.Len(t, errs, len(items))
	require.NoError(t, errs[0])
	require.Error(t, errs[1])
	require.Error(t, errs[2])
	require.Contains(t, errs[2].Error(), "same-key prior item failed")
	require.Error(t, errs[3])
	require.NoError(t, errs[4], "k-partial 前缀第 1 条应成功")
	require.Error(t, errs[5], "k-partial 第 2 条应失败")
	require.Error(t, errs[6], "k-partial 第 3 条不得继续写入")
	require.Contains(t, errs[6].Error(), "same-key prior item failed")

	rows, err := p.client.XRange(ctx, healthyKey, "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, rows, 2, "healthy 流仅允许出现 good-1 与 partial-ok，绝不允许 bad-2/bad-3/partial-3")
	require.Equal(t, "good-1", fmt.Sprint(rows[0].Values["data"]))
	require.Equal(t, "partial-ok", fmt.Sprint(rows[1].Values["data"]))

	// 3. 模拟 SCRIPT FLUSH 后触发 NOSCRIPT 自动重载重试且成功写入。
	require.NoError(t, p.client.ScriptFlush(ctx).Err())
	errsAfterFlush := p.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "healthy", Data: []byte("after-flush-1"), Options: &PublishOptions{OrderingKey: "k-good"}},
		{Subject: "healthy", Data: []byte("after-flush-2"), Options: &PublishOptions{OrderingKey: "k-good"}},
	})
	for _, e := range errsAfterFlush {
		require.NoError(t, e)
	}
	require.EqualValues(t, 4, p.client.XLen(ctx, healthyKey).Val())
}

func TestV11716PublishBatchSimulatesRedis7PreEvalOOM(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &v11716PipelineHook{failNextSha: true}
	p.client.AddHook(hook)

	errs := p.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "fills", Data: []byte("m1"), Options: &PublishOptions{OrderingKey: "k-oom"}},
		{Subject: "fills", Data: []byte("m2"), Options: &PublishOptions{OrderingKey: "k-oom"}},
		{Subject: "fills", Data: []byte("other"), Options: &PublishOptions{OrderingKey: "k-other"}},
	})
	require.Len(t, errs, 3)
	require.Error(t, errs[0])
	require.Contains(t, errs[0].Error(), "OOM")
	require.Error(t, errs[1])
	require.Contains(t, errs[1].Error(), "same-key prior item failed")
	require.NoError(t, errs[2])
	require.EqualValues(t, 1, p.client.XLen(ctx, p.streamKey("fills")).Val())
}

func TestV11716MQManagerLifecycleGateBlocksSameKey(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	mgr := NewManager()
	mgr.Register(p)
	require.NoError(t, mgr.SetCurrent(p.Name()))
	defer mgr.Close()
	require.True(t, mgr.SupportsAtomicKeyedBatch())

	require.NoError(t, mgr.RequireMessageLifecycle(ctx, LifecyclePolicy{
		Subject:            "capped",
		Mode:               LifecycleModeEnforce,
		RequiredPublishAck: PublishAckBrokerAccepted,
		RequiredGroups:     []ConsumerGroupRequirement{{Name: "g", Start: StartFromAllRetained}},
		Retention:          RetentionPolicy{MinAge: time.Minute},
		Reclaim:            ReclaimBudget{Interval: time.Hour, BatchSize: 10, TimeBudget: time.Second},
		Capacity:           CapacityPolicy{SoftMessages: 1, HardMessages: 1},
	}))
	require.NoError(t, mgr.Publish(ctx, "capped", []byte("one"), &PublishOptions{OrderingKey: "k0"}))

	entry := mgr.lifecycle.entries["capped"]
	snap, err := p.InspectLifecycle(ctx, entry.policy)
	require.NoError(t, err)
	mgr.lifecycle.mu.Lock()
	entry.snapshot = snap
	mgr.lifecycle.mu.Unlock()

	// k1 第 1 条在 capped 上因背压被拒，同 OrderingKey 的 k1 第 2 条发往 open 也必须被同 key 屏障阻断。
	errs := mgr.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "capped", Data: []byte("blocked-1"), Options: &PublishOptions{OrderingKey: "k1"}},
		{Subject: "open", Data: []byte("blocked-2"), Options: &PublishOptions{OrderingKey: "k1"}},
		{Subject: "open", Data: []byte("ok-3"), Options: &PublishOptions{OrderingKey: "k2"}},
	})
	require.ErrorIs(t, errs[0], ErrLifecycleBackpressure)
	require.ErrorIs(t, errs[1], ErrLifecycleBackpressure)
	require.NoError(t, errs[2])
	require.EqualValues(t, 1, p.client.XLen(ctx, p.streamKey("open")).Val())
}

func TestV11716RoutedProviderCrossShardSameKeyWaveBarrier(t *testing.T) {
	targets, prefix := routedShardConfigs(t)
	ctx := context.Background()

	cfg := config.MQConfig{
		Mode:     "on",
		Provider: "redis-stream",
		Usage:    []string{"event-stream"},
		RedisStream: config.RedisStreamMQConfig{
			Prefix:       prefix,
			ClientName:   "v11716-routed-test",
			DefaultShard: "home",
			Shards: []config.RedisStreamShardConfig{
				{Name: "home", Addr: targets[0].addr, DB: targets[0].db},
				{Name: "aux", Addr: targets[1].addr, DB: targets[1].db, Subjects: []string{"aux.fail", "aux.ok"}},
			},
		},
	}
	mgr, err := BuildManager(ctx, &cfg)
	require.NoError(t, err)
	defer mgr.Close()
	require.True(t, mgr.SupportsAtomicKeyedBatch())

	rp := mgr.Current().(*routedRedisStreamProvider)
	auxProv := rp.shards["aux"]
	homeProv := rp.shards["home"]
	require.NoError(t, auxProv.client.Set(ctx, auxProv.streamKey("aux.fail"), "broken", 0).Err())
	t.Cleanup(func() {
		_ = auxProv.client.FlushDB(ctx).Err()
		_ = homeProv.client.FlushDB(ctx).Err()
	})

	// k-cross: wave0 在 aux.fail 上失败 -> wave1 的 home.ok 绝不能发出！
	// k-pass: wave0 在 home.ok 成功 -> wave1 在 aux.ok 也成功。
	errs := rp.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "aux.fail", Data: []byte("cross-1"), Options: &PublishOptions{OrderingKey: "k-cross"}},
		{Subject: "home.ok", Data: []byte("cross-2-blocked"), Options: &PublishOptions{OrderingKey: "k-cross"}},
		{Subject: "home.ok", Data: []byte("pass-1"), Options: &PublishOptions{OrderingKey: "k-pass"}},
		{Subject: "aux.ok", Data: []byte("pass-2"), Options: &PublishOptions{OrderingKey: "k-pass"}},
	})
	require.Error(t, errs[0])
	require.Error(t, errs[1])
	require.Contains(t, errs[1].Error(), "same-key prior item failed")
	require.NoError(t, errs[2])
	require.NoError(t, errs[3])

	require.EqualValues(t, 1, homeProv.client.XLen(ctx, homeProv.streamKey("home.ok")).Val())
	require.EqualValues(t, 1, auxProv.client.XLen(ctx, auxProv.streamKey("aux.ok")).Val())
}
