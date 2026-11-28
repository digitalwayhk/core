package mq

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRedisSharedAckAndReleaseAndDirectAdmit(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "10")
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &xpendingCountHook{}
	p.client.AddHook(hook)

	const keysCount = 12
	var mu sync.Mutex
	seenByKey := map[string][]string{}
	var handled atomic.Int32

	// Phase 1: Pure distinct-key batch -> direct admission without standalone XPENDING.
	for i := 0; i < keysCount; i++ {
		key := fmt.Sprintf("k-%d", i)
		require.NoError(t, p.Publish(ctx, "shared-opt", []byte(key+":m1"), &PublishOptions{OrderingKey: key}))
	}

	stop, err := p.SubscribeReliable(ctx, "shared-opt", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		SharedKeys:     true,
		KeyConcurrency: 8,
		Count:          32,
	}, func(m *Message) error {
		parts := strings.SplitN(string(m.Data), ":", 2)
		mu.Lock()
		seenByKey[parts[0]] = append(seenByKey[parts[0]], parts[1])
		mu.Unlock()
		handled.Add(1)
		return nil
	})
	require.NoError(t, err)
	defer stop()

	leasePattern := p.ownerLockKey("shared-opt", "g") + ":key:*"
	require.Eventually(t, func() bool {
		if handled.Load() != keysCount {
			return false
		}
		leaseKeys, err := p.client.Keys(ctx, leasePattern).Result()
		return err == nil && len(leaseKeys) == 0
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(0), hook.xpendingCalls.Load(), "pure distinct batch must avoid standalone XPENDING RPCs")
	require.EqualValues(t, 0, p.client.XPending(ctx, p.streamKey("shared-opt"), "g").Val().Count)
	hook.xpendingCalls.Store(0)

	// Phase 2: Mixed batch with same-key tails (k-0, k-1) -> preserves FIFO & avoids standalone XPENDING.
	const tailCount = 4
	for i := 0; i < tailCount; i++ {
		key := fmt.Sprintf("k-%d", i%2)
		require.NoError(t, p.Publish(ctx, "shared-opt", []byte(fmt.Sprintf("%s:tail-%d", key, i)), &PublishOptions{OrderingKey: key}))
	}
	const total = keysCount + tailCount
	require.Eventually(t, func() bool {
		if handled.Load() != total {
			return false
		}
		leaseKeys, err := p.client.Keys(ctx, leasePattern).Result()
		return err == nil && len(leaseKeys) == 0
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(0), hook.xpendingCalls.Load(), "mixed same-key tail batch must avoid standalone XPENDING RPCs")
	require.EqualValues(t, 0, p.client.XPending(ctx, p.streamKey("shared-opt"), "g").Val().Count)

	mu.Lock()
	require.Equal(t, []string{"m1", "tail-0", "tail-2"}, seenByKey["k-0"])
	require.Equal(t, []string{"m1", "tail-1", "tail-3"}, seenByKey["k-1"])
	mu.Unlock()
}

func TestRedisSharedBatchAckAndReleaseCleansLeases(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()

	for i := 0; i < 6; i++ {
		require.NoError(t, p.Publish(ctx, "shared-batch-opt", []byte(fmt.Sprintf("v-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("k-%d", i%2)}))
	}

	var handled atomic.Int32
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "shared-batch-opt", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		SharedKeys:     true,
		KeyConcurrency: 2,
		Count:          16,
	}, 4, func(_ context.Context, _ string, rows []*Message) error {
		handled.Add(int32(len(rows)))
		return nil
	})
	require.NoError(t, err)
	defer stop()

	require.Eventually(t, func() bool {
		return handled.Load() == 6 && p.client.XPending(ctx, p.streamKey("shared-batch-opt"), "g").Val().Count == 0
	}, 3*time.Second, 10*time.Millisecond)

	leaseKeys, err := p.client.Keys(ctx, p.ownerLockKey("shared-batch-opt", "g")+":key:*").Result()
	require.NoError(t, err)
	require.Empty(t, leaseKeys, "merged batch ack+release script must leave zero active key leases")
}

func TestRedisOwnershipMetadataGuardValidatesWithoutJSONDecode(t *testing.T) {
	p, s, m := ownershipFixture(t)
	ctx := context.Background()
	metaKey := p.ownershipBase(m.Scope) + ":meta"

	c, err := s.Acquire(ctx, ownershipCandidate(m, "A", "a"), m.Timing.Lease)
	require.NoError(t, err)
	require.NoError(t, s.Ready(ctx, c))

	// Corrupt manifest field to empty -> guard must fail closed with ErrUnknown.
	origManifest, err := p.client.HGet(ctx, metaKey, "manifest").Result()
	require.NoError(t, err)
	require.NoError(t, p.client.HSet(ctx, metaKey, "manifest", "").Err())
	require.ErrorIs(t, s.Renew(ctx, c, m.Timing.Lease), ownership.ErrUnknown)

	// Restore manifest -> guard succeeds again cleanly.
	require.NoError(t, p.client.HSet(ctx, metaKey, "manifest", origManifest).Err())
	require.NoError(t, s.Renew(ctx, c, m.Timing.Lease))

	// If DynamicKeys marker is injected without valid dynamic directory fields -> fail closed.
	require.NoError(t, p.client.HSet(ctx, metaKey, "manifest", strings.TrimSuffix(origManifest, "}")+`,"DynamicKeys":{"MaxKeys":8}}`).Err())
	require.ErrorIs(t, s.Renew(ctx, c, m.Timing.Lease), ownership.ErrUnknown)
}

func TestRedisOutboxLeaderArbitrationAndFailover(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()

	heldA, err := p.TryHoldOutboxLeader(ctx, "users", "holder-a", 150*time.Millisecond)
	require.NoError(t, err)
	require.True(t, heldA)

	heldB, err := p.TryHoldOutboxLeader(ctx, "users", "holder-b", 150*time.Millisecond)
	require.NoError(t, err)
	require.False(t, heldB)

	heldA2, err := p.TryHoldOutboxLeader(ctx, "users", "holder-a", 150*time.Millisecond)
	require.NoError(t, err)
	require.True(t, heldA2)

	require.Eventually(t, func() bool {
		ok, e := p.TryHoldOutboxLeader(ctx, "users", "holder-b", 150*time.Millisecond)
		return e == nil && ok
	}, time.Second, 20*time.Millisecond)
}

type sharedBatchClaimAuditHook struct {
	fullWindowClaims atomic.Int64
	targetedClaims   atomic.Int64
}

func (*sharedBatchClaimAuditHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*sharedBatchClaimAuditHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *sharedBatchClaimAuditHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		a := cmd.Args()
		if len(a) > 1 && (cmd.Name() == "eval" || cmd.Name() == "evalsha") {
			code := fmt.Sprint(a[1])
			switch code {
			case redisSharedBatchClaimScript, redisScriptSHA1(redisSharedBatchClaimScript):
				h.fullWindowClaims.Add(1)
			case redisSharedBatchTargetedClaimScript, redisScriptSHA1(redisSharedBatchTargetedClaimScript):
				h.targetedClaims.Add(1)
			}
		}
		return next(ctx, cmd)
	}
}

func TestRedisSharedBatchZeroRangeOnSingleAndDirectAdmit(t *testing.T) {
	t.Setenv("CORE_MQ_KEYED_MIN_POLL_MS", "5")
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	hook := &sharedBatchClaimAuditHook{}
	p.client.AddHook(hook)

	var mu sync.Mutex
	seenByKey := map[string][]string{}
	var handled atomic.Int32
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "shared-batch-zero-range", ReliableSubscribeOptions{
		Group:          "g",
		Consumer:       "c1",
		SharedKeys:     true,
		KeyConcurrency: 8,
		Count:          32,
	}, 2, func(_ context.Context, key string, rows []*Message) error {
		mu.Lock()
		for _, row := range rows {
			seenByKey[key] = append(seenByKey[key], string(row.Data))
		}
		mu.Unlock()
		handled.Add(int32(len(rows)))
		return nil
	})
	require.NoError(t, err)
	defer stop()

	// Phase 1: distinct keys -> zero full-window/targeted claim scripts.
	for i := 0; i < 6; i++ {
		key := fmt.Sprintf("u-%d", i)
		require.NoError(t, p.Publish(ctx, "shared-batch-zero-range", []byte("m0"), &PublishOptions{OrderingKey: key}))
	}
	require.Eventually(t, func() bool {
		return handled.Load() == 6 && p.client.XPending(ctx, p.streamKey("shared-batch-zero-range"), "g").Val().Count == 0
	}, 3*time.Second, 5*time.Millisecond)
	require.Zero(t, hook.fullWindowClaims.Load())
	require.Zero(t, hook.targetedClaims.Load())

	// Phase 2: same-key burst exceeding MaxBatch=2 -> direct admit takes [0,1] and PEL targeted/single takes tail [2,3] in FIFO order.
	for i := 0; i < 4; i++ {
		require.NoError(t, p.Publish(ctx, "shared-batch-zero-range", []byte(fmt.Sprintf("p%d", i)), &PublishOptions{OrderingKey: "hot"}))
	}
	require.Eventually(t, func() bool {
		return handled.Load() == 10 && p.client.XPending(ctx, p.streamKey("shared-batch-zero-range"), "g").Val().Count == 0
	}, 3*time.Second, 5*time.Millisecond)
	require.Zero(t, hook.fullWindowClaims.Load(), "must never fall back to full-window O(W) XRANGE scan")
	require.EqualValues(t, 2, p.deliveryMetrics.batchPeak.Load())
	mu.Lock()
	require.Equal(t, []string{"p0", "p1", "p2", "p3"}, seenByKey["hot"])
	mu.Unlock()
}
