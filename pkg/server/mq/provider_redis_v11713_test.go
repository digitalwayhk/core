// 本文件覆盖 v1.17.13 热修：standby 容量快照不陈旧、PEL 扫描只传身份、ownership 竞争不计 Redis failed_calls。
package mq

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/stretchr/testify/require"
)

func newV11713Provider(t *testing.T, name string) *RedisStreamProvider {
	t.Helper()
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("NOT_RUN: CORE_TEST_REDIS_ADDR")
	}
	p := NewRedisStreamProvider(addr, fmt.Sprintf("core:%s:%d", name, time.Now().UnixNano()), 0)
	require.NoError(t, p.Connect(context.Background()))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// owner 与 standby 均以真实 worker 抖动节奏运行；任一方的发布闸门都不得因快照陈旧返回 ErrLifecycleCapacityUnknown。
func TestLifecycleStandbyPublishNeverStaleWhileOwnerRefreshing(t *testing.T) {
	p := newV11713Provider(t, "snap-stale")
	ctx := context.Background()
	policy := validLifecyclePolicy("required")
	policy.Subject = "snap-stale-subject"
	policy.Reclaim.Interval = 400 * time.Millisecond
	policy.Reclaim.TimeBudget = 200 * time.Millisecond
	policy.Capacity.HardBytes = 64 << 20
	require.NoError(t, p.EnsureLifecycle(ctx, policy))

	a, b := newLifecycleController(), newLifecycleController()
	defer a.stop()
	defer b.stop()
	for _, c := range []*lifecycleController{a, b} {
		c.entries[policy.Subject] = &lifecycleEntry{policy: policy, provider: p}
		c.wg.Add(1)
		go c.runWorker(policy.Subject, policy.Reclaim.Interval)
	}
	// 两个 worker 至少各完成一轮后开始断言。
	time.Sleep(2 * policy.Reclaim.Interval)
	deadline := time.Now().Add(10 * time.Second)
	checks := 0
	for time.Now().Before(deadline) {
		for i, c := range []*lifecycleController{a, b} {
			require.NoError(t, c.allowPublish(policy.Subject), "controller %d at check %d", i, checks)
		}
		checks++
		time.Sleep(10 * time.Millisecond)
	}
	require.Greater(t, checks, 500)
}

func TestLifecycleCapacitySnapshotFormats(t *testing.T) {
	p := newV11713Provider(t, "snap-format")
	ctx := context.Background()
	policy := validLifecyclePolicy("required")
	policy.Subject = "snap-format-subject"
	policy.Reclaim.Interval = 10 * time.Second
	policy.Capacity.HardBytes = 64 << 20
	key := p.lifecycleCapacitySnapshotKey(policy.Subject)
	fp := policy.Fingerprint()
	interval := policy.Reclaim.Interval

	// 旧 3 段值（TTL 总额 2*Interval）仍可解析，年龄按 2*Interval-PTTL。
	require.NoError(t, p.client.Set(ctx, key, fp+"|3|4", 2*interval-time.Second).Err())
	snap, ok := p.readCachedLifecycleCapacity(ctx, policy)
	require.True(t, ok)
	require.EqualValues(t, 3, *snap.RetainedMessages)
	require.EqualValues(t, 4, *snap.RetainedBytes)
	require.InDelta(t, float64(time.Second), float64(time.Since(snap.ObservedAt)), float64(300*time.Millisecond))

	// 新 4 段值总 TTL 为 4*Interval；已过 1.5*Interval 的证据仍新鲜，且 ObservedAt 反映真实年龄。
	require.NoError(t, p.client.Set(ctx, key, fmt.Sprintf("%s|5|6|%d", fp, time.Now().UnixMilli()), 4*interval-interval*3/2).Err())
	snap, ok = p.readCachedLifecycleCapacity(ctx, policy)
	require.True(t, ok)
	require.InDelta(t, float64(interval*3/2), float64(time.Since(snap.ObservedAt)), float64(300*time.Millisecond))

	// 超过 2*Interval 的新格式证据不得采信（回退直接探测）。
	require.NoError(t, p.client.Set(ctx, key, fmt.Sprintf("%s|5|6|%d", fp, time.Now().UnixMilli()), 4*interval-interval*5/2).Err())
	_, ok = p.readCachedLifecycleCapacity(ctx, policy)
	require.False(t, ok)

	// 畸形值拒绝。
	for _, raw := range []string{fp + "|1", fp + "|1|2|x", fp + "|1|2|3|4", "other|1|2|3"} {
		require.NoError(t, p.client.Set(ctx, key, raw, interval).Err())
		_, ok = p.readCachedLifecycleCapacity(ctx, policy)
		require.False(t, ok, raw)
	}
}

// 积压 PEL 扫描只返回身份提示，出站字节与正文大小无关；候选正文由 pendingBodies 取回。
func TestSharedPendingIdentityOnlyByteBudget(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "seed", SharedKeys: true, Count: 32, KeyConcurrency: 2}
	require.NoError(t, p.ensureReliableGroupMode(ctx, "idonly", opts))
	key := p.streamKey("idonly")
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())
	const n, bodySize = 32, 4096
	for i := 0; i < n; i++ {
		require.NoError(t, p.Publish(ctx, "idonly", []byte(strings.Repeat("x", bodySize)), &PublishOptions{OrderingKey: fmt.Sprintf("k%d", i%8)}))
	}
	streams, err := p.readReliableKeyed(ctx, key, "idonly", opts, n)
	require.NoError(t, err)
	require.Len(t, streams[0].Messages, n)

	rows, next, err := p.claimReliableKeyedPageMode(ctx, key, "idonly", opts, "0-0", n, nil, true, true)
	require.NoError(t, err)
	require.Len(t, rows, n)
	require.Equal(t, streams[0].Messages[n-1].ID, next)
	for i, row := range rows {
		require.True(t, redisPendingHint(row))
		require.Equal(t, streams[0].Messages[i].ID, row.ID)
		require.Equal(t, fmt.Sprintf("k%d", i%8), string(redisMessageData(row.Values["ordering_key"])))
		_, hasBody := row.Values["data"]
		require.False(t, hasBody)
	}
	// 已知项与新项语义一致：已知项只有占位。
	known := []string{rows[0].ID, rows[1].ID}
	rows2, _, err := p.claimReliableKeyedPageMode(ctx, key, "idonly", opts, "0-0", n, known, true, true)
	require.NoError(t, err)
	require.Len(t, rows2, n)
	_, hasOrdering := rows2[0].Values["ordering_key"]
	require.False(t, hasOrdering)

	// 候选正文仍可由原 PEL ID 取回，PEL 不变。
	bodies, err := p.pendingBodies(ctx, key, []string{rows[2].ID})
	require.NoError(t, err)
	require.Len(t, bodies, 1)
	require.Len(t, redisMessageData(bodies[0].Values["data"]), bodySize)

	// 命令/字节预算：200 次扫描 = 200 EVALSHA/EVAL 级调用，出站 < 200*n*128 字节（旧脚本约 200*n*4KB）。
	const polls = 200
	before := pendingRedisInfo(t, p)
	for i := 0; i < polls; i++ {
		_, _, err := p.claimReliableKeyedPageMode(ctx, key, "idonly", opts, "0-0", n, nil, true, true)
		require.NoError(t, err)
	}
	after := pendingRedisInfo(t, p)
	out := after["total_net_output_bytes"] - before["total_net_output_bytes"]
	t.Logf("identity-only %d polls output=%.0f bytes (%.0f/poll)", polls, out, out/polls)
	require.Less(t, out, float64(polls*n*256))
	require.Less(t, out/float64(polls), float64(n*bodySize)/8)

	beforeOld := pendingRedisInfo(t, p)
	for i := 0; i < 5; i++ {
		_, _, err := p.claimReliableKeyedPage(ctx, key, "idonly", opts, "0-0", n, nil, true)
		require.NoError(t, err)
	}
	afterOld := pendingRedisInfo(t, p)
	t.Logf("with-bodies per poll output=%.0f bytes", (afterOld["total_net_output_bytes"]-beforeOld["total_net_output_bytes"])/5)
}

// 声明键被占用/Ready 未公布是预期流程，必须以返回码表达：调用方得到原 ErrBusy/ErrNotReady，Redis 不记 failed_calls。
func TestOwnershipExpectedContentionDoesNotFailRedisCalls(t *testing.T) {
	p, s, m := ownershipFixture(t)
	ctx := context.Background()
	errorStat := func() float64 {
		text, err := p.client.Info(ctx, "errorstats").Result()
		require.NoError(t, err)
		total := 0.0
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "errorstat_OWNER_BUSY") || strings.HasPrefix(line, "errorstat_OWNER_NOT_READY") {
				_, after, _ := strings.Cut(line, "count=")
				var c float64
				_, _ = fmt.Sscanf(strings.TrimSpace(after), "%f", &c)
				total += c
			}
		}
		return total
	}
	before := errorStat()
	a, err := s.Acquire(ctx, ownershipCandidate(m, "A", "a"), m.Timing.Lease)
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		_, err = s.Acquire(ctx, ownershipCandidate(m, "A", "b"), m.Timing.Lease)
		require.ErrorIs(t, err, ownership.ErrBusy)
		_, err = s.Resolve(ctx, m.Scope, "A")
		require.ErrorIs(t, err, ownership.ErrNotReady)
		require.ErrorIs(t, s.Validate(ctx, a, true), ownership.ErrNotReady)
	}
	require.NoError(t, s.Validate(ctx, a, false))
	require.NoError(t, s.Ready(ctx, a))
	require.NoError(t, s.Validate(ctx, a, true))
	require.Equal(t, before, errorStat(), "预期竞争不得产生 OWNER_BUSY/OWNER_NOT_READY error_reply")
}
