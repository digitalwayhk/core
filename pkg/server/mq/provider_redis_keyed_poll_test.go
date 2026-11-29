package mq

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type xpendingCountHook struct {
	xpendingCalls atomic.Int64
	evalshaCalls  atomic.Int64
}

func (*xpendingCountHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (*xpendingCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *xpendingCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if len(args) > 0 {
			name := strings.ToLower(fmt.Sprint(args[0]))
			if name == "xpending" && len(args) == 3 {
				h.xpendingCalls.Add(1)
			}
			if name == "evalsha" || name == "eval" {
				h.evalshaCalls.Add(1)
			}
		}
		return next(ctx, cmd)
	}
}

// TestRedisKeyedPollCoalescingReducesXPendingAndPolls 验证完成后轮询节流与单次 XPENDING 优化。
func TestRedisKeyedPollCoalescingReducesXPendingAndPolls(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "20")
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &xpendingCountHook{}
	p.client.AddHook(hook)

	const total = 48
	var handled atomic.Int32
	for i := 0; i < total; i++ {
		require.NoError(t, p.Publish(ctx, "coalesce", []byte("x"), &PublishOptions{OrderingKey: fmt.Sprintf("k-%d", i)}))
	}
	stop, err := p.SubscribeReliable(ctx, "coalesce", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		KeyConcurrency: 12,
		Count:          48,
	}, func(*Message) error {
		handled.Add(1)
		return nil
	})
	require.NoError(t, err)
	defer stop()

	require.Eventually(t, func() bool {
		return handled.Load() == total && p.client.XPending(ctx, p.streamKey("coalesce"), "g").Val().Count == 0
	}, 3*time.Second, 5*time.Millisecond)

	// Without coalescing + duplicate XPENDING removal, 48 fast completions would trigger 48*2+ XPENDING calls.
	require.Less(t, hook.xpendingCalls.Load(), int64(24), "poll coalescing must bound summary XPENDING calls")
}

// TestRedisKeyedIdleSkipsClaimAndDeliversNewMessage 验证空 PEL 稳态跳过冗余 claim Lua 并按闲时退避，新消息仍可立即送达。
func TestRedisKeyedIdleSkipsClaimAndDeliversNewMessage(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "20")
	t.Setenv("CORE_MQ_IDLE_MAX_POLL_MS", "80")
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &xpendingCountHook{}
	p.client.AddHook(hook)

	var handled atomic.Int32
	stop, err := p.SubscribeReliable(ctx, "idle-backoff", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		KeyConcurrency: 4,
		Count:          16,
	}, func(*Message) error {
		handled.Add(1)
		return nil
	})
	require.NoError(t, err)
	defer stop()

	// Wait past initial claim+read + backoff stabilization, then reset counter and observe 350ms idle window.
	time.Sleep(350 * time.Millisecond)
	hook.evalshaCalls.Store(0)
	time.Sleep(350 * time.Millisecond)
	idleCalls := hook.evalshaCalls.Load()
	// At ~80ms idle backoff with 1 evalsha/poll (skipping claimReliableKeyedPage), 350ms yields <= 7 evalsha calls (plus 50ms renew uses SET/PEXPIRE, not evalsha).
	require.LessOrEqual(t, idleCalls, int64(8), "idle polls must skip redundant claim evalsha and apply backoff")

	require.NoError(t, p.Publish(ctx, "idle-backoff", []byte("after-idle"), &PublishOptions{OrderingKey: "k-1"}))
	require.Eventually(t, func() bool {
		return handled.Load() == 1 && p.client.XPending(ctx, p.streamKey("idle-backoff"), "g").Val().Count == 0
	}, 2*time.Second, 5*time.Millisecond)
}
