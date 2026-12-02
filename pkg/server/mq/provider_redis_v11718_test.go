// 本文件验证 v1.17.18 扁平数组 PEL 提示解析、无 map 分配及 SharedKeys 端到端顺序投递与 SCRIPT FLUSH 恢复。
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

type v11718FlatHintHook struct {
	flatSlimCalls      atomic.Int64
	flatWithOwnerCalls atomic.Int64
	legacyMapCalls     atomic.Int64
}

func (*v11718FlatHintHook) DialHook(n redis.DialHook) redis.DialHook { return n }

func (h *v11718FlatHintHook) classify(cmd redis.Cmder) {
	if cmd.Name() != "eval" && cmd.Name() != "evalsha" {
		return
	}
	a := cmd.Args()
	if len(a) <= 1 {
		return
	}
	s := fmt.Sprint(a[1])
	switch s {
	case redisSharedPendingOrderingFlatScript, redisScriptSHA1(redisSharedPendingOrderingFlatScript):
		h.flatSlimCalls.Add(1)
	case redisSharedPendingOrderingWithOwnerFlatScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerFlatScript):
		h.flatWithOwnerCalls.Add(1)
	case redisSharedPendingOrderingScript, redisScriptSHA1(redisSharedPendingOrderingScript),
		redisSharedPendingOrderingWithOwnerScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerScript):
		h.legacyMapCalls.Add(1)
	}
}

func (h *v11718FlatHintHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.classify(cmd)
		return next(ctx, cmd)
	}
}

func (h *v11718FlatHintHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.classify(cmd)
		}
		return next(ctx, cmds)
	}
}

func TestV11718ParseFlatPendingHintRowsZeroMapAndValidation(t *testing.T) {
	slimRaw := []string{"1700-2", "1700-0", "k0", "1700-1", ""}
	rows, next, err := parseRedisPendingHintRows(slimRaw, false)
	require.NoError(t, err)
	require.Equal(t, "1700-2", next)
	require.Equal(t, []redisPendingHintRow{
		{id: "1700-0", ordering: "k0"},
		{id: "1700-1", ordering: ""},
	}, rows)

	ownerRaw := []string{"0-0", "1700-0", "k0", "c1", "42"}
	ownerRows, next2, err := parseRedisPendingHintRows(ownerRaw, true)
	require.NoError(t, err)
	require.Equal(t, "0-0", next2)
	require.Equal(t, []redisPendingHintRow{
		{id: "1700-0", ordering: "k0", owner: "c1", idleRaw: "42"},
	}, ownerRows)

	emptyRows, nextEmpty, err := parseRedisPendingHintRows([]string{"0-0"}, false)
	require.NoError(t, err)
	require.Equal(t, "0-0", nextEmpty)
	require.Empty(t, emptyRows)

	_, _, err = parseRedisPendingHintRows(nil, false)
	require.Error(t, err)
	_, _, err = parseRedisPendingHintRows([]string{"0-0", "1700-0"}, false)
	require.Error(t, err)
	_, _, err = parseRedisPendingHintRows([]string{"0-0", "1700-0", "k0"}, true)
	require.Error(t, err)

	allocs := testing.AllocsPerRun(100, func() {
		parsed, n, parseErr := parseRedisPendingHintRows(slimRaw, false)
		if parseErr != nil || n == "" || len(parsed) != 2 {
			t.Fatal("unexpected parse result")
		}
	})
	// Only 1 slice allocation for []redisPendingHintRow, zero map[string]interface{} allocations.
	require.LessOrEqual(t, allocs, 1.0)
}

func TestV11718ClaimHintPageParityAndSubscribeUsesFlatScript(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11718FlatHintHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11718-flat"
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "c1", SharedKeys: true, Count: 16, KeyConcurrency: 4}
	require.NoError(t, p.ensureReliableGroupMode(ctx, subj, opts))
	key := p.streamKey(subj)
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())

	require.NoError(t, p.Publish(ctx, subj, []byte("m1"), &PublishOptions{OrderingKey: "k1"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("m2"), &PublishOptions{OrderingKey: "k2"}))
	streams, err := p.readReliableKeyed(ctx, key, subj, opts, 16)
	require.NoError(t, err)
	require.Len(t, streams[0].Messages, 2)

	// Force NOSCRIPT path after SCRIPT FLUSH as well.
	require.NoError(t, p.client.ScriptFlush(ctx).Err())

	hints, next, err := p.claimReliableKeyedHintPage(ctx, key, subj, opts, "0-0", 16, []string{streams[0].Messages[0].ID}, false)
	require.NoError(t, err)
	require.Equal(t, "0-0", next)
	require.Equal(t, []redisPendingHintRow{
		{id: streams[0].Messages[0].ID, ordering: ""},
		{id: streams[0].Messages[1].ID, ordering: "k2"},
	}, hints)

	ownerHints, nextOwner, err := p.claimReliableKeyedHintPage(ctx, key, subj, opts, "0-0", 1, nil, true)
	require.NoError(t, err)
	require.Equal(t, streams[0].Messages[0].ID, nextOwner)
	require.Len(t, ownerHints, 1)
	require.Equal(t, streams[0].Messages[0].ID, ownerHints[0].id)
	require.Equal(t, "k1", ownerHints[0].ordering)
	require.Equal(t, "c1", ownerHints[0].owner)
	require.NotEmpty(t, ownerHints[0].idleRaw)

	hook.flatSlimCalls.Store(0)
	hook.flatWithOwnerCalls.Store(0)
	hook.legacyMapCalls.Store(0)

	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	stop, err := p.SubscribeReliable(ctx, subj, opts, func(m *Message) error {
		mu.Lock()
		got = append(got, string(m.Data))
		total := len(got)
		mu.Unlock()
		if total == 2 {
			close(done)
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for flat-hint subscribe drain")
	}
	require.ElementsMatch(t, []string{"m1", "m2"}, got)
	require.Greater(t, hook.flatSlimCalls.Load(), int64(0))
	require.Equal(t, int64(0), hook.flatWithOwnerCalls.Load())
	require.Equal(t, int64(0), hook.legacyMapCalls.Load())
}

func TestV11718SubscribeWithStealIdleUsesFlatOwnerScript(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "200")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11718FlatHintHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11718-flat-owner"
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "c1", SharedKeys: true, Count: 16, KeyConcurrency: 4}
	require.NoError(t, p.ensureReliableGroupMode(ctx, subj, opts))
	key := p.streamKey(subj)
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())

	require.NoError(t, p.Publish(ctx, subj, []byte("A1"), &PublishOptions{OrderingKey: "A"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("B1"), &PublishOptions{OrderingKey: "B"}))

	// peer1 holds A1 briefly; B1 is read into peer1 PEL as well or unclaimed.
	claimed, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: "g", Consumer: "peer1", Streams: []string{key, ">"}, Count: 1,
	}).Result()
	require.NoError(t, err)
	require.Len(t, claimed[0].Messages, 1)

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
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for peer steal drain: got=%v", got)
	}
	require.ElementsMatch(t, []string{"A1", "B1"}, got)
	require.Greater(t, hook.flatWithOwnerCalls.Load(), int64(0))
	require.Equal(t, int64(0), hook.flatSlimCalls.Load())
	require.Equal(t, int64(0), hook.legacyMapCalls.Load())
}
