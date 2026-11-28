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

func TestOutboxKeyedWaveBatchPublishesSinglePipelineAndPreservesBarrier(t *testing.T) {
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
	require.Len(t, external.waves, 1, "同一 Pending 批应合并为一次 PublishBatch 调用")
	require.Equal(t, []string{"a1", "a2", "b1", "b2", "c1"}, external.waves[0])
	external.mu.Unlock()

	store.mu.Lock()
	require.Equal(t, []string{"b1", "b2", "c1"}, store.marked)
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
	external := &recordingWaveExternal{}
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
	external := &recordingWaveExternal{}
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
	require.Len(t, external.waves, 1, "200 条同热点键 + 50 个用户键应在单次 PublishBatch 内发完")
	require.Equal(t, expectedOrder, external.waves[0])
	external.mu.Unlock()
}
