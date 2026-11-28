package event_test

import (
	"context"
	"errors"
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

func TestOutboxKeyedWaveBatchPublishesPerWaveAndPreservesBarrier(t *testing.T) {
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
	require.Len(t, external.waves, 2, "两波应各产生一次批量发送")
	require.Equal(t, []string{"a1", "b1", "c1"}, external.waves[0])
	require.Equal(t, []string{"b2"}, external.waves[1], "k-a 第一波失败后，a2 不得进入第二波")
	external.mu.Unlock()

	store.mu.Lock()
	require.Equal(t, []string{"b1", "c1", "b2"}, store.marked)
	require.Equal(t, []string{"a1", "a2"}, pendingIDs(store.pending))
	store.mu.Unlock()
}
