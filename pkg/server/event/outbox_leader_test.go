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

type leaderElectorExternal struct {
	mu          sync.Mutex
	holder      string
	expiresAt   time.Time
	waves       []string
	loadHolders []string
}

func (e *leaderElectorExternal) TryHoldOutboxLeader(_ context.Context, _ string, holder string, ttl time.Duration) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.holder == "" || now.After(e.expiresAt) || e.holder == holder {
		e.holder = holder
		e.expiresAt = now.Add(ttl)
		return true, nil
	}
	return false, nil
}

func (e *leaderElectorExternal) stepLeader(holder string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.loadHolders = append(e.loadHolders, holder)
}

func (e *leaderElectorExternal) forceRelease() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.holder = ""
	e.expiresAt = time.Time{}
}

func (e *leaderElectorExternal) Publish(_ context.Context, _ string, env *event.Envelope) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.waves = append(e.waves, env.ID)
	return nil
}

func (e *leaderElectorExternal) PublishBatch(_ context.Context, requests []event.PublishRequest) []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	errs := make([]error, len(requests))
	for _, r := range requests {
		e.waves = append(e.waves, r.Envelope.ID)
	}
	return errs
}

type leaderTestStore struct {
	mu      sync.Mutex
	pending []event.OutboxMessage
	marked  map[string]bool
	loads   map[string]int
	tag     string
}

func (s *leaderTestStore) LoadPending(_ context.Context, limit int) ([]event.OutboxMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loads == nil {
		s.loads = map[string]int{}
	}
	s.loads[s.tag]++
	if limit > len(s.pending) {
		limit = len(s.pending)
	}
	out := make([]event.OutboxMessage, limit)
	copy(out, s.pending[:limit])
	return out, nil
}

func (s *leaderTestStore) MarkPublished(_ context.Context, msg event.OutboxMessage) error {
	return s.MarkPublishedBatch(context.Background(), []event.OutboxMessage{msg})
}

func (s *leaderTestStore) MarkPublishedBatch(_ context.Context, msgs []event.OutboxMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marked == nil {
		s.marked = map[string]bool{}
	}
	drop := map[string]bool{}
	for _, m := range msgs {
		s.marked[m.EventID] = true
		drop[m.EventID] = true
	}
	rem := s.pending[:0]
	for _, m := range s.pending {
		if !drop[m.EventID] {
			rem = append(rem, m)
		}
	}
	s.pending = rem
	return nil
}

type taggedOutboxStore struct {
	shared *leaderTestStore
	tag    string
}

func (s taggedOutboxStore) LoadPending(ctx context.Context, limit int) ([]event.OutboxMessage, error) {
	s.shared.mu.Lock()
	s.shared.tag = s.tag
	s.shared.mu.Unlock()
	return s.shared.LoadPending(ctx, limit)
}

func (s taggedOutboxStore) MarkPublished(ctx context.Context, m event.OutboxMessage) error {
	return s.shared.MarkPublished(ctx, m)
}

func (s taggedOutboxStore) MarkPublishedBatch(ctx context.Context, ms []event.OutboxMessage) error {
	return s.shared.MarkPublishedBatch(ctx, ms)
}

func TestOutboxSingleActiveLeaderCoordinatesStandbyAndEnvTuning(t *testing.T) {
	t.Setenv("CORE_OUTBOX_SINGLE_ACTIVE", "true")
	t.Setenv("CORE_OUTBOX_INTERVAL_MS", "15")
	t.Setenv("CORE_OUTBOX_BATCH_SIZE", "3000")

	elector := &leaderElectorExternal{}
	shared := &leaderTestStore{
		pending: []event.OutboxMessage{
			{EventID: "e1", EventType: "t", Subject: "s", ShardKey: "k1", Payload: []byte("1")},
			{EventID: "e2", EventType: "t", Subject: "s", ShardKey: "k2", Payload: []byte("2")},
		},
	}

	b1 := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	b1.SetExternalPublisher(elector)
	t.Cleanup(func() { _ = b1.Close(context.Background()) })

	b2 := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{SubscriberID: "svc"})
	b2.SetExternalPublisher(elector)
	t.Cleanup(func() { _ = b2.Close(context.Background()) })

	require.NoError(t, b1.UseOutbox(event.OutboxOptions{
		SourceService: "users",
		Store:         taggedOutboxStore{shared: shared, tag: "b1"},
		External:      true,
	}))
	require.NoError(t, b2.UseOutbox(event.OutboxOptions{
		SourceService: "users",
		Store:         taggedOutboxStore{shared: shared, tag: "b2"},
		External:      true,
	}))

	require.Eventually(t, func() bool {
		shared.mu.Lock()
		defer shared.mu.Unlock()
		return len(shared.pending) == 0 && len(shared.marked) == 2
	}, time.Second, 10*time.Millisecond)

	// Wait a couple ticks and verify only 1 replica scanned the Outbox store.
	time.Sleep(60 * time.Millisecond)
	shared.mu.Lock()
	b1Loads := shared.loads["b1"]
	b2Loads := shared.loads["b2"]
	shared.mu.Unlock()
	require.True(t, (b1Loads > 0 && b2Loads == 0) || (b2Loads > 0 && b1Loads == 0),
		"only single active leader may poll Outbox: b1=%d b2=%d", b1Loads, b2Loads)

	// Shut down active leader and release lease -> standby takes over cleanly.
	if b1Loads > 0 {
		require.NoError(t, b1.Close(context.Background()))
	} else {
		require.NoError(t, b2.Close(context.Background()))
	}
	elector.forceRelease()

	shared.mu.Lock()
	shared.pending = append(shared.pending, event.OutboxMessage{EventID: "e3", EventType: "t", Subject: "s", ShardKey: "k3", Payload: []byte("3")})
	shared.mu.Unlock()

	require.Eventually(t, func() bool {
		shared.mu.Lock()
		defer shared.mu.Unlock()
		return shared.marked["e3"] && len(shared.pending) == 0
	}, time.Second, 10*time.Millisecond)
	_ = errors.New("")
}
