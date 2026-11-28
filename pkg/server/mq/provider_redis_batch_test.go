package mq

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRedisStreamProviderPublishBatchAndEvalSHA(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()

	items := []BatchPublishItem{
		{Subject: "fills", Data: []byte("m1"), Options: &PublishOptions{OrderingKey: "k1", IdempotencyKey: "id-1"}},
		{Subject: "fills", Data: []byte("m2"), Options: &PublishOptions{OrderingKey: "k2", IdempotencyKey: "id-2"}},
		{Subject: "other", Data: []byte("m3"), Options: &PublishOptions{OrderingKey: "k3", IdempotencyKey: "id-3"}},
	}
	errs := p.PublishBatch(ctx, items)
	require.Len(t, errs, 3)
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, p.client.XLen(ctx, p.streamKey("fills")).Val())
	require.EqualValues(t, 1, p.client.XLen(ctx, p.streamKey("other")).Val())

	// 两次调用 keyed read，确保首次 eval 后自动切入 evalsha 且行为一致。
	require.NoError(t, p.client.XGroupCreateMkStream(ctx, p.streamKey("fills"), "g", "0").Err())
	opts := ReliableSubscribeOptions{Group: "g", Consumer: "c1", KeyConcurrency: 2, Count: 4, SharedKeys: true}
	require.NoError(t, p.ensureReliableGroupMode(ctx, "fills", opts))
	firstStreams, err := p.readReliableKeyed(ctx, p.streamKey("fills"), "fills", opts, 1)
	require.NoError(t, err)
	require.Len(t, firstStreams, 1)
	require.True(t, p.isScriptCached(redisSharedReadScript))
	secondStreams, err := p.readReliableKeyed(ctx, p.streamKey("fills"), "fills", opts, 1)
	require.NoError(t, err)
	require.Len(t, secondStreams, 1)
}

func TestMQManagerPublishBatchAppliesLifecycleAdmission(t *testing.T) {
	p := newWindowRedisProvider(t)
	ctx := context.Background()
	mgr := NewManager()
	mgr.Register(p)
	require.NoError(t, mgr.SetCurrent(p.Name()))
	defer mgr.Close()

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

	// 触发一次 lifecycle 刷新，让 capped 容量快照达到 HardMessages=1。
	entry := mgr.lifecycle.entries["capped"]
	snap, err := p.InspectLifecycle(ctx, entry.policy)
	require.NoError(t, err)
	mgr.lifecycle.mu.Lock()
	entry.snapshot = snap
	mgr.lifecycle.mu.Unlock()

	errs := mgr.PublishBatch(ctx, []BatchPublishItem{
		{Subject: "capped", Data: []byte("blocked"), Options: &PublishOptions{OrderingKey: "k1"}},
		{Subject: "open", Data: []byte("allowed"), Options: &PublishOptions{OrderingKey: "k2"}},
	})
	require.Len(t, errs, 2)
	require.ErrorIs(t, errs[0], ErrLifecycleBackpressure)
	require.NoError(t, errs[1])

	disconnected := NewRedisStreamProvider(p.addr, fmt.Sprintf("disc-%d", time.Now().UnixNano()), 0)
	discErrs := disconnected.PublishBatch(ctx, []BatchPublishItem{{Subject: "s", Data: []byte("d")}})
	require.Len(t, discErrs, 1)
	require.ErrorIs(t, discErrs[0], ErrNotConnected)
	_ = redis.Nil
}
