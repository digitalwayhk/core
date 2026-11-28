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
