package event_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/stretchr/testify/require"
)

type recordingWaveExternal struct {
	mu     sync.Mutex
	waves  [][]string
	failID string
}

func (e *recordingWaveExternal) Publish(_ context.Context, _ string, env *event.Envelope) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.waves = append(e.waves, []string{env.ID})
	if env.ID == e.failID {
		return errors.New("wave item failed")
	}
	return nil
}

func (e *recordingWaveExternal) PublishBatch(_ context.Context, requests []event.PublishRequest) []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := make([]string, len(requests))
	errs := make([]error, len(requests))
	for i, req := range requests {
		ids[i] = req.Envelope.ID
		if req.Envelope.ID == e.failID {
			errs[i] = errors.New("wave item failed")
		}
	}
	e.waves = append(e.waves, ids)
	return errs
}

type atomicWaveExternal struct {
	recordingWaveExternal
}

func (*atomicWaveExternal) SupportsAtomicKeyedBatch() bool { return true }

func TestOutboxKeyedWaveBatchUsesSinglePerKeyWaveForNonAtomicExternal(t *testing.T) {
	t.Setenv("CORE_OUTBOX_BATCH_SIZE", "32")
	t.Setenv("CORE_EVENT_CONTROL_SHARDS", "16")
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	t.Cleanup(func() { require.NoError(t, bridge.Close(context.Background())) })
	external := &recordingWaveExternal{failID: "a1"}
	bridge.SetExternalPublisher(external)

	store := &batchMarkStore{pending: []event.OutboxMessage{
		{EventID: "a1", EventType: "fill", Subject: "fills", ShardKey: "k-a", Payload: []byte("a1")},
		{EventID: "a2", EventType: "fill", Subject: "fills", ShardKey: "k-a", Payload: []byte("a2")},
		{EventID: "b1", EventType: "fill", Subject: "fills", ShardKey: "k-b", Payload: []byte("b1")},
		{EventID: "b2", EventType: "fill", Subject: "fills", ShardKey: "k-b", Payload: []byte("b2")},
		{EventID: "c1", EventType: "fill", Subject: "fills", ShardKey: "k-c", Payload: []byte("c1")},
	}}
	require.NoError(t, bridge.UseOutbox(event.OutboxOptions{
		SourceService:  "positions",
		Store:          store,
		Interval:       time.Hour,
		KeyConcurrency: 4,
		External:       true,
	}))
	bridge.NotifyOutbox()

	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.batchCalls == 1 && len(store.marked) == 3
	}, time.Second, 10*time.Millisecond)

	external.mu.Lock()
	require.Equal(t, [][]string{
		{"a1", "b1", "c1"},
		{"b2"},
	}, external.waves, "未声明原子有序的 BatchExternalPublisher 必须每波每 key 仅发 1 条，a1 失败后绝不能下发 a2")
	external.mu.Unlock()

	store.mu.Lock()
	require.ElementsMatch(t, []string{"b1", "b2", "c1"}, store.marked)
	require.Equal(t, []string{"a1", "a2"}, pendingIDs(store.pending), "a1 失败后 a2 不得被标记确认")
	store.mu.Unlock()
}

func TestOutboxKeyedBatchStopsKeyBeforeExternalPublishOnLocalError(t *testing.T) {
	t.Setenv("CORE_OUTBOX_BATCH_SIZE", "32")
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	t.Cleanup(func() { require.NoError(t, bridge.Close(context.Background())) })
	_, err := bridge.SubscribeControl("fill", func(env *event.Envelope) error {
		if env.ID == "a1" {
			return errors.New("local control reject")
		}
		return nil
	})
	require.NoError(t, err)
	external := &atomicWaveExternal{}
	bridge.SetExternalPublisher(external)

	store := &batchMarkStore{pending: []event.OutboxMessage{
		{EventID: "a1", EventType: "fill", Subject: "fills", ShardKey: "k-a", Payload: []byte("a1")},
		{EventID: "a2", EventType: "fill", Subject: "fills", ShardKey: "k-a", Payload: []byte("a2")},
		{EventID: "b1", EventType: "fill", Subject: "fills", ShardKey: "k-b", Payload: []byte("b1")},
		{EventID: "b2", EventType: "fill", Subject: "fills", ShardKey: "k-b", Payload: []byte("b2")},
		{EventID: "c1", EventType: "fill", Subject: "fills", ShardKey: "k-c", Payload: []byte("c1")},
	}}
	require.NoError(t, bridge.UseOutbox(event.OutboxOptions{
		SourceService:  "positions",
		Store:          store,
		Interval:       time.Hour,
		KeyConcurrency: 4,
		External:       true,
	}))
	bridge.NotifyOutbox()

	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.batchCalls == 1 && len(store.marked) == 3
	}, time.Second, 10*time.Millisecond)

	external.mu.Lock()
	require.Len(t, external.waves, 1)
	require.Equal(t, []string{"b1", "b2", "c1"}, external.waves[0], "本地失败的 k-a 及后续 a2 均不得进入外部批量发布")
	external.mu.Unlock()

	store.mu.Lock()
	require.Equal(t, []string{"b1", "b2", "c1"}, store.marked)
	require.Equal(t, []string{"a1", "a2"}, pendingIDs(store.pending))
	store.mu.Unlock()
}

func TestOutboxKeyedBatchPublishesHotKeyAndUsersInOneRTT(t *testing.T) {
	t.Setenv("CORE_OUTBOX_BATCH_SIZE", "250")
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	t.Cleanup(func() { require.NoError(t, bridge.Close(context.Background())) })
	external := &atomicWaveExternal{}
	bridge.SetExternalPublisher(external)

	pending := make([]event.OutboxMessage, 0, 250)
	expectedOrder := make([]string, 0, 250)
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("h-%03d", i)
		pending = append(pending, event.OutboxMessage{EventID: id, EventType: "mkt", Subject: "mkt", ShardKey: "BTCUSDT", Payload: []byte(id)})
		expectedOrder = append(expectedOrder, id)
	}
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("u-%02d", i)
		pending = append(pending, event.OutboxMessage{EventID: id, EventType: "ord", Subject: "ord", ShardKey: fmt.Sprintf("user:%d", i), Payload: []byte(id)})
		expectedOrder = append(expectedOrder, id)
	}
	store := &batchMarkStore{pending: pending}
	require.NoError(t, bridge.UseOutbox(event.OutboxOptions{
		SourceService:  "trades",
		Store:          store,
		Interval:       time.Hour,
		KeyConcurrency: 16,
		External:       true,
	}))
	bridge.NotifyOutbox()

	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.batchCalls == 1 && len(store.marked) == 250
	}, time.Second, 10*time.Millisecond)

	external.mu.Lock()
	require.Len(t, external.waves, 1, "声明原子能力的 external 下 200 条同热点键 + 50 个用户键应在单次 PublishBatch 内发完")
	require.Equal(t, expectedOrder, external.waves[0])
	external.mu.Unlock()
}

func TestOutboxKeyedBatchSplitsOverCapHotKeyAndStopsLaterWaveOnFailure(t *testing.T) {
	t.Setenv("CORE_OUTBOX_BATCH_SIZE", "300")
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	t.Cleanup(func() { require.NoError(t, bridge.Close(context.Background())) })
	external := &atomicWaveExternal{recordingWaveExternal: recordingWaveExternal{failID: "h-005"}}
	bridge.SetExternalPublisher(external)

	pending := make([]event.OutboxMessage, 0, 271)
	for i := 0; i < 270; i++ {
		id := fmt.Sprintf("h-%03d", i)
		pending = append(pending, event.OutboxMessage{EventID: id, EventType: "mkt", Subject: "mkt", ShardKey: "SOLUSDT", Payload: []byte(id)})
	}
	pending = append(pending, event.OutboxMessage{EventID: "u-01", EventType: "ord", Subject: "ord", ShardKey: "user:1", Payload: []byte("u-01")})

	store := &batchMarkStore{pending: pending}
	require.NoError(t, bridge.UseOutbox(event.OutboxOptions{
		SourceService:  "trades",
		Store:          store,
		Interval:       time.Hour,
		KeyConcurrency: 16,
		External:       true,
	}))
	bridge.NotifyOutbox()

	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.batchCalls == 1
	}, time.Second, 10*time.Millisecond)

	external.mu.Lock()
	require.Len(t, external.waves, 1, "Wave 0 的 h-005 失败后，同一 key SOLUSDT 的 Wave 1 (h-256..h-269) 不得再下发")
	require.Len(t, external.waves[0], 257)
	external.mu.Unlock()

	store.mu.Lock()
	markedSet := make(map[string]bool, len(store.marked))
	for _, id := range store.marked {
		markedSet[id] = true
	}
	require.True(t, markedSet["u-01"])
	require.True(t, markedSet["h-004"])
	require.False(t, markedSet["h-005"])
	require.False(t, markedSet["h-006"])
	require.False(t, markedSet["h-256"])
	store.mu.Unlock()
}
