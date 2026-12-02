// 本文件验证 v1.17.15 PEL 扫描脚本精简策略：默认 CORE_MQ_SHARED_STEAL_IDLE_MS=0 时使用不含 owner/idle 元字段的脚本，仅在启用 >0 时切换至 WithOwner 脚本。
package mq

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type v11715OrderingScriptHook struct {
	slimCalls      atomic.Int64
	withOwnerCalls atomic.Int64
}

func (*v11715OrderingScriptHook) DialHook(n redis.DialHook) redis.DialHook { return n }

func (h *v11715OrderingScriptHook) classify(cmd redis.Cmder) {
	if cmd.Name() != "eval" && cmd.Name() != "evalsha" {
		return
	}
	a := cmd.Args()
	if len(a) <= 1 {
		return
	}
	s := fmt.Sprint(a[1])
	switch s {
	case redisSharedPendingOrderingScript, redisScriptSHA1(redisSharedPendingOrderingScript),
		redisSharedPendingOrderingFlatScript, redisScriptSHA1(redisSharedPendingOrderingFlatScript):
		h.slimCalls.Add(1)
	case redisSharedPendingOrderingWithOwnerScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerScript),
		redisSharedPendingOrderingWithOwnerFlatScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerFlatScript):
		h.withOwnerCalls.Add(1)
	}
}

func (h *v11715OrderingScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.classify(cmd)
		return next(ctx, cmd)
	}
}

func (h *v11715OrderingScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.classify(cmd)
		}
		return next(ctx, cmds)
	}
}

func TestV11715PendingOrderingOmitsOwnerMetadataByDefault(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11715OrderingScriptHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11715-slim"
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "c1", SharedKeys: true, Count: 16, KeyConcurrency: 4}
	require.NoError(t, p.ensureReliableGroupMode(ctx, subj, opts))
	key := p.streamKey(subj)
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())

	require.NoError(t, p.Publish(ctx, subj, []byte("m1"), &PublishOptions{OrderingKey: "k1"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("m2"), &PublishOptions{OrderingKey: "k1"}))
	streams, err := p.readReliableKeyed(ctx, key, subj, opts, 16)
	require.NoError(t, err)
	require.Len(t, streams[0].Messages, 2)

	rows, _, err := p.claimReliableKeyedPageMode(ctx, key, subj, opts, "0-0", 16, []string{streams[0].Messages[0].ID}, true, true)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.True(t, redisPendingHint(row))
		_, hasOwner := row.Values["__core_pending_owner"]
		_, hasIdle := row.Values["__core_pending_idle"]
		require.False(t, hasOwner)
		require.False(t, hasIdle)
	}
	require.Greater(t, hook.slimCalls.Load(), int64(0))
	require.Equal(t, int64(0), hook.withOwnerCalls.Load())

	// 启动完整 runReliableKeyedOwner 订阅并校验循环期间也只使用精简脚本。
	hook.slimCalls.Store(0)
	hook.withOwnerCalls.Store(0)
	var mu sync.Mutex
	var got []string
	allDone := make(chan struct{})
	stop, err := p.SubscribeReliable(ctx, subj, opts, func(m *Message) error {
		mu.Lock()
		got = append(got, string(m.Data))
		n := len(got)
		mu.Unlock()
		if n == 2 {
			close(allDone)
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slim PEL drain")
	}
	require.Greater(t, hook.slimCalls.Load(), int64(0))
	require.Equal(t, int64(0), hook.withOwnerCalls.Load())
}

func TestV11715SharedStealIdleEnablesOwnerScript(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "500")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11715OrderingScriptHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11715-owner"
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "c1", SharedKeys: true, Count: 16, KeyConcurrency: 4}
	require.NoError(t, p.ensureReliableGroupMode(ctx, subj, opts))
	key := p.streamKey(subj)
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())

	require.NoError(t, p.Publish(ctx, subj, []byte("A1"), &PublishOptions{OrderingKey: "A"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("B1"), &PublishOptions{OrderingKey: "B"}))

	// 由 peer1 先读取 1 条形成其他 consumer 的活跃 PEL 项，再以 page mode 检查返回字段。
	claimed, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: "g", Consumer: "peer1", Streams: []string{key, ">"}, Count: 1,
	}).Result()
	require.NoError(t, err)
	require.Len(t, claimed[0].Messages, 1)

	rows, _, err := p.claimReliableKeyedPageMode(ctx, key, subj, opts, "0-0", 16, nil, true, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "peer1", string(redisMessageData(rows[0].Values["__core_pending_owner"])))
	_, hasIdle := rows[0].Values["__core_pending_idle"]
	require.True(t, hasIdle)
	require.Equal(t, int64(0), hook.slimCalls.Load())
	require.Greater(t, hook.withOwnerCalls.Load(), int64(0))

	hook.slimCalls.Store(0)
	hook.withOwnerCalls.Store(0)
	b1Done := make(chan struct{}, 1)
	allDone := make(chan struct{}, 1)
	var mu sync.Mutex
	var got []string
	stop, err := p.SubscribeReliable(ctx, subj, opts, func(m *Message) error {
		mu.Lock()
		got = append(got, string(m.Data))
		n := len(got)
		mu.Unlock()
		if string(m.Data) == "B1" {
			select {
			case b1Done <- struct{}{}:
			default:
			}
		}
		if n == 2 {
			select {
			case allDone <- struct{}{}:
			default:
			}
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	select {
	case <-b1Done:
	case <-time.After(time.Second):
		t.Fatal("B1 should not wait for peer1 A1")
	}
	select {
	case <-allDone:
	case <-time.After(3 * time.Second):
		t.Fatal("A1 should execute once idle threshold elapses")
	}
	require.Equal(t, int64(0), hook.slimCalls.Load())
	require.Greater(t, hook.withOwnerCalls.Load(), int64(0))
}
