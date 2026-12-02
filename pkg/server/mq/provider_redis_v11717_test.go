// 本文件验证 v1.17.17 Redis MQ 零分配 stream ID 解析、积压并发防空转退避与会话正文缓存字节上限。
package mq

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type v11717ClaimHook struct {
	claimCalls atomic.Int64
}

func (*v11717ClaimHook) DialHook(n redis.DialHook) redis.DialHook { return n }

func (h *v11717ClaimHook) classify(cmd redis.Cmder) {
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
		redisSharedPendingOrderingFlatScript, redisScriptSHA1(redisSharedPendingOrderingFlatScript),
		redisSharedPendingHintScript, redisScriptSHA1(redisSharedPendingHintScript),
		redisSharedPendingOrderingWithOwnerScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerScript),
		redisSharedPendingOrderingWithOwnerFlatScript, redisScriptSHA1(redisSharedPendingOrderingWithOwnerFlatScript):
		h.claimCalls.Add(1)
	}
}

func (h *v11717ClaimHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.classify(cmd)
		return next(ctx, cmd)
	}
}

func (h *v11717ClaimHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.classify(cmd)
		}
		return next(ctx, cmds)
	}
}

func TestV11717ParseStreamIDZeroAllocAndParity(t *testing.T) {
	valid := []struct {
		id  string
		ms  int64
		seq uint64
	}{
		{"0-0", 0, 0},
		{"1700000000000-0", 1700000000000, 0},
		{"1764652800123-42", 1764652800123, 42},
	}
	for _, tc := range valid {
		ms, seq, err := parseStreamID(tc.id)
		require.NoError(t, err)
		require.Equal(t, tc.ms, ms)
		require.Equal(t, tc.seq, seq)
	}
	for _, bad := range []string{"", "-", "-1", "1-", "abc", "1-2-3", "1-x", "x-1"} {
		_, _, err := parseStreamID(bad)
		require.Error(t, err, bad)
	}
	allocs := testing.AllocsPerRun(100, func() {
		ms, seq, err := parseStreamID("1764652800123-42")
		if err != nil || ms == 0 || seq == 0 {
			t.Fatal("unexpected")
		}
	})
	require.Zero(t, allocs)
}

func TestV11717MorePendingZeroAdmitBacksOffInsteadOfBusySpinning(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "20")
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11717ClaimHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11717-backoff"
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseFirst) })

	var processed atomic.Int32
	allDone := make(chan struct{})
	const totalMsgs = 17
	for i := 0; i < totalMsgs; i++ {
		require.NoError(t, p.Publish(ctx, subj, []byte(fmt.Sprintf("m-%d", i)), &PublishOptions{OrderingKey: "k0"}))
	}

	stop, err := p.SubscribeReliable(ctx, subj, ReliableSubscribeOptions{
		Group: "g", Consumer: "c1", SharedKeys: true, Count: 4, KeyConcurrency: 1,
	}, func(m *Message) error {
		if string(m.Data) == "m-0" {
			close(firstEntered)
			<-releaseFirst
		}
		if processed.Add(1) == totalMsgs {
			close(allDone)
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	select {
	case <-firstEntered:
	case <-time.After(time.Second):
		t.Fatal("m-0 did not start")
	}

	callsBeforeWait := hook.claimCalls.Load()
	time.Sleep(150 * time.Millisecond)
	callsDuringWait := hook.claimCalls.Load() - callsBeforeWait
	// 若未退避则会触发数十到上千次 0ms 空转；有界退避下 150ms 内仅应执行少量周期扫描。
	require.LessOrEqual(t, callsDuringWait, int64(8), "morePending zero-admit spun without backoff: %d", callsDuringWait)

	releaseOnce.Do(func() { close(releaseFirst) })
	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("did not drain messages after release: got %d/%d", processed.Load(), totalMsgs)
	}
}

func TestV11717PrefetchBodyCacheHonorsMaxBytesCap(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "true")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_MAX_BYTES", "128")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")

	p := newWindowRedisProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11717-bodycap"
	a0Entered := make(chan struct{})
	releaseA0 := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseA0) })

	var mu sync.Mutex
	var got []string
	allDone := make(chan struct{})

	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, subj, ReliableSubscribeOptions{
		Group: "g", Consumer: "c1", SharedKeys: true, Count: 8, KeyConcurrency: 1,
	}, 2, func(_ context.Context, _ string, msgs []*Message) error {
		for _, m := range msgs {
			if string(m.Data) == "A0" {
				close(a0Entered)
				<-releaseA0
			}
			mu.Lock()
			got = append(got, string(m.Data))
			n := len(got)
			mu.Unlock()
			if n == 5 {
				close(allDone)
			}
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	require.NoError(t, p.Publish(ctx, subj, []byte("A0"), &PublishOptions{OrderingKey: "A"}))
	select {
	case <-a0Entered:
	case <-time.After(time.Second):
		t.Fatal("A0 did not start")
	}

	pad := strings.Repeat("x", 96)
	for _, k := range []string{"B", "C", "D", "E"} {
		require.NoError(t, p.Publish(ctx, subj, []byte(k+"-"+pad), &PublishOptions{OrderingKey: k}))
	}
	time.Sleep(40 * time.Millisecond)
	releaseOnce.Do(func() { close(releaseA0) })

	select {
	case <-allDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("did not drain with capped prefetch body cache: got %d/5", len(got))
	}
}
