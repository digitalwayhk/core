// 本文件验证 v1.17.14 SharedKeys 调优：wakeCh 不绕过 minPoll、活跃同级租约未超时不抢占且严保同 key 顺序、以及 XREADGROUP 正文会话内复用。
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

type v11714ScriptHook struct {
	readPolls  atomic.Int64
	bodyFetches atomic.Int64
}

func (h *v11714ScriptHook) DialHook(n redis.DialHook) redis.DialHook { return n }

func (h *v11714ScriptHook) countCmd(cmd redis.Cmder) {
	a := cmd.Args()
	if len(a) <= 1 || (cmd.Name() != "eval" && cmd.Name() != "evalsha") {
		return
	}
	s := fmt.Sprint(a[1])
	switch s {
	case redisSharedReadWithPendingScript, redisScriptSHA1(redisSharedReadWithPendingScript),
		redisKeyedReadWithPendingScript, redisScriptSHA1(redisKeyedReadWithPendingScript):
		h.readPolls.Add(1)
	}
	if s == redisPendingBodyScript || s == redisScriptSHA1(redisPendingBodyScript) {
		h.bodyFetches.Add(1)
	}
}

func (h *v11714ScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.countCmd(cmd)
		return next(ctx, cmd)
	}
}

func (h *v11714ScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.countCmd(cmd)
		}
		return next(ctx, cmds)
	}
}

func TestV11714WakeChRespectsMinPollAndWakesFromIdle(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "80")
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11714ScriptHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	idleDone := make(chan struct{}, 1)
	seedDone := make(chan struct{}, 1)
	var burstCount atomic.Int32
	allBurstDone := make(chan struct{})

	stop, err := p.SubscribeReliable(ctx, "v11714-minpoll", ReliableSubscribeOptions{
		Group: "g", Consumer: "c1", SharedKeys: true, Count: 32, KeyConcurrency: 8,
	}, func(m *Message) error {
		switch string(m.Data) {
		case "idle-wake":
			select {
			case idleDone <- struct{}{}:
			default:
			}
		case "burst-seed":
			select {
			case seedDone <- struct{}{}:
			default:
			}
		default:
			if burstCount.Add(1) == 12 {
				close(allBurstDone)
			}
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	// 先等待进入空闲周期，再验证单条发布立即唤醒而不等待 1s maxIdleDelay。
	time.Sleep(150 * time.Millisecond)
	tIdle := time.Now()
	require.NoError(t, p.Publish(ctx, "v11714-minpoll", []byte("idle-wake"), &PublishOptions{OrderingKey: "k-idle"}))
	select {
	case <-idleDone:
		require.Less(t, time.Since(tIdle), 120*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("wake from idle timed out")
	}

	// 再等待 > minPoll，发 seed 建立新的 lastPollAt，然后在 < minPoll 内连续写入 12 条。
	time.Sleep(120 * time.Millisecond)
	require.NoError(t, p.Publish(ctx, "v11714-minpoll", []byte("burst-seed"), &PublishOptions{OrderingKey: "k-seed"}))
	select {
	case <-seedDone:
	case <-time.After(time.Second):
		t.Fatal("burst-seed timed out")
	}

	pollsAtSeed := hook.readPolls.Load()
	for i := 0; i < 12; i++ {
		require.NoError(t, p.Publish(ctx, "v11714-minpoll", []byte(fmt.Sprintf("b-%02d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("kb-%02d", i)}))
		time.Sleep(3 * time.Millisecond)
	}
	// 36ms 突发窗口（< 80ms minPoll）内唤醒不得导致每次写入触发一次轮询。
	pollsDuringBurst := hook.readPolls.Load() - pollsAtSeed
	require.LessOrEqual(t, pollsDuringBurst, int64(2), "wakeCh bypassed minPoll during burst")

	select {
	case <-allBurstDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("burst messages did not complete: got %d/12", burstCount.Load())
	}
}

func TestV11714SharedStealIdleSkipsActivePeerAndPreservesKeyOrdering(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "350")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "10")
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "false")

	p := newWindowRedisProvider(t)
	hook := &v11714ScriptHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11714-steal"
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "live", SharedKeys: true, Count: 16, KeyConcurrency: 4}
	require.NoError(t, p.ensureReliableGroupMode(ctx, subj, opts))
	key := p.streamKey(subj)
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, key, "g", "0").Err())

	require.NoError(t, p.Publish(ctx, subj, []byte("A1"), &PublishOptions{OrderingKey: "A"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("B1"), &PublishOptions{OrderingKey: "B"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("A2"), &PublishOptions{OrderingKey: "A"}))

	// 同级活跃消费者 active-peer 先拿走 A1（idle=0），B1/A2 仍在队列中。
	claimed, err := p.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: "g", Consumer: "active-peer", Streams: []string{key, ">"}, Count: 1,
	}).Result()
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Len(t, claimed[0].Messages, 1)

	var mu sync.Mutex
	var got []string
	b1Done := make(chan struct{}, 1)
	allDone := make(chan struct{}, 1)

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
		if n == 3 {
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
		t.Fatal("B1 should execute immediately without waiting for A1")
	}

	// 在活跃租约阈值 350ms 之内，A1 与其同 key 后续消息 A2 都不得执行，也不应触发 pendingBodies 正文回源。
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	snapshot := append([]string(nil), got...)
	mu.Unlock()
	require.Equal(t, []string{"B1"}, snapshot)

	select {
	case <-allDone:
	case <-time.After(3 * time.Second):
		mu.Lock()
		snapshot = append([]string(nil), got...)
		mu.Unlock()
		t.Fatalf("expected stolen A1 then A2 after idle threshold, got %v", snapshot)
	}

	mu.Lock()
	finalOrder := append([]string(nil), got...)
	mu.Unlock()
	require.Equal(t, []string{"B1", "A1", "A2"}, finalOrder)
}

func TestV11714SharedPrefetchBodyCacheAvoidsExtraXRANGE(t *testing.T) {
	t.Setenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE", "true")
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	t.Setenv("CORE_MQ_SHARED_STEAL_IDLE_MS", "0")

	p := newWindowRedisProvider(t)
	hook := &v11714ScriptHook{}
	p.client.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	subj := "v11714-bodycache"
	a0Entered := make(chan struct{})
	releaseA0 := make(chan struct{})
	doneCh := make(chan struct{})
	var mu sync.Mutex
	var got []string

	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, subj, ReliableSubscribeOptions{
		Group: "g", Consumer: "c1", SharedKeys: true, Count: 16, KeyConcurrency: 1,
	}, 4, func(_ context.Context, _ string, msgs []*Message) error {
		for _, m := range msgs {
			if string(m.Data) == "A0" {
				close(a0Entered)
				<-releaseA0
			}
			mu.Lock()
			got = append(got, string(m.Data))
			n := len(got)
			mu.Unlock()
			if n == 4 {
				close(doneCh)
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

	// 当 A0 占满 KeyConcurrency=1 时发布 B1/B2/C1，迫使其经 !directAdmitted 进入 PEL 并写入会话正文缓存。
	require.NoError(t, p.Publish(ctx, subj, []byte("B1"), &PublishOptions{OrderingKey: "B"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("B2"), &PublishOptions{OrderingKey: "B"}))
	require.NoError(t, p.Publish(ctx, subj, []byte("C1"), &PublishOptions{OrderingKey: "C"}))
	time.Sleep(60 * time.Millisecond)

	bodyFetchesBefore := hook.bodyFetches.Load()
	close(releaseA0)

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		mu.Lock()
		snapshot := append([]string(nil), got...)
		mu.Unlock()
		t.Fatalf("did not drain cached messages: got %v", snapshot)
	}

	mu.Lock()
	finalGot := append([]string(nil), got...)
	mu.Unlock()
	require.Len(t, finalGot, 4)
	require.Equal(t, "A0", finalGot[0])
	require.Equal(t, int64(0), hook.bodyFetches.Load()-bodyFetchesBefore, "pendingBodies should not fire when bodies are cached from XREADGROUP")
	require.Equal(t, int64(0), bodyFetchesBefore)
}
