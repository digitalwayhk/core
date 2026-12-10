package mq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/stretchr/testify/require"
)

func newTestKafkaProvider(t *testing.T, providerName string) *KafkaProvider {
	t.Helper()
	rawBrokers := strings.TrimSpace(os.Getenv("CORE_TEST_KAFKA_BROKERS"))
	if rawBrokers == "" {
		t.Skip("NOT_RUN: set CORE_TEST_KAFKA_BROKERS to run Kafka/Redpanda integration tests")
	}
	redisAddr := strings.TrimSpace(os.Getenv("CORE_TEST_REDIS_ADDR"))
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6379"
	}
	cfg := config.KafkaMQConfig{
		Brokers:            strings.Split(rawBrokers, ","),
		Prefix:             fmt.Sprintf("testkafka-%d", time.Now().UnixNano()),
		DefaultPartitions:  4,
		ReplicationFactor:  1,
		ProducerLinger:     time.Millisecond,
		OwnershipRedisAddr: redisAddr,
	}
	p, err := NewKafkaProviderWithConfig(providerName, cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, p.Connect(ctx))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestKafkaProvider_FactoryAndHealth(t *testing.T) {
	rawBrokers := strings.TrimSpace(os.Getenv("CORE_TEST_KAFKA_BROKERS"))
	if rawBrokers == "" {
		t.Skip("NOT_RUN: set CORE_TEST_KAFKA_BROKERS")
	}
	cfg := &config.MQConfig{
		Mode:     "on",
		Provider: "redpanda",
		Usage:    []string{"event-stream"},
		Kafka: config.KafkaMQConfig{
			Brokers:           strings.Split(rawBrokers, ","),
			Prefix:            fmt.Sprintf("factory-%d", time.Now().UnixNano()),
			DefaultPartitions: 4,
			ReplicationFactor: 1,
		},
	}
	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr, err := BuildManager(ctx, cfg)
	require.NoError(t, err)
	defer mgr.Close()
	require.True(t, IsBuiltinKafkaProvider(mgr.Current()))
	require.Equal(t, "redpanda", mgr.Current().Name())
	require.NoError(t, mgr.Health(ctx))
}

func TestKafkaProvider_OrderedAndKeyedConformance(t *testing.T) {
	p := newTestKafkaProvider(t, "redpanda")
	require.NoError(t, VerifyOrderedReliableFailureBarrier(p))
	require.NoError(t, VerifyKeyedReliableConcurrency(p))
}

func TestKafkaProvider_SharedKeyBatchReliable(t *testing.T) {
	p := newTestKafkaProvider(t, "redpanda")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var batchItems []BatchPublishItem
	for _, key := range []string{"A", "B"} {
		for i := 1; i <= 4; i++ {
			batchItems = append(batchItems, BatchPublishItem{
				Subject: "fills",
				Data:    []byte(fmt.Sprintf("%s%d", key, i)),
				Options: &PublishOptions{OrderingKey: key, IdempotencyKey: fmt.Sprintf("%s-%d", key, i)},
			})
		}
	}
	errs := p.PublishBatch(ctx, batchItems)
	for _, err := range errs {
		require.NoError(t, err)
	}

	var mu sync.Mutex
	got := map[string][]string{}
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, "fills", ReliableSubscribeOptions{
		Group:          "fills-group",
		Consumer:       "c1",
		SharedKeys:     true,
		KeyConcurrency: 2,
	}, 64, func(_ context.Context, key string, msgs []*Message) error {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range msgs {
			got[key] = append(got[key], string(m.Data))
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got["A"]) == 4 && len(got["B"]) == 4
	}, 8*time.Second, 20*time.Millisecond)
	mu.Lock()
	require.Equal(t, []string{"A1", "A2", "A3", "A4"}, got["A"])
	require.Equal(t, []string{"B1", "B2", "B3", "B4"}, got["B"])
	mu.Unlock()
}

func TestKafkaProvider_LifecycleConformanceAndDLQ(t *testing.T) {
	p := newTestKafkaProvider(t, "redpanda")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, VerifyMessageLifecycleConformance(ctx, p, "orders.lifecycle"))

	// 验证 Bounded Retry + DLQ 投递
	policy := LifecyclePolicy{
		Subject: "reports.retry",
		Mode:    LifecycleModeObserve,
		RequiredGroups: []ConsumerGroupRequirement{
			{Name: "reports-svc", Start: StartFromAllRetained},
		},
		Retention: RetentionPolicy{MinAge: time.Minute},
		Retry: RetryPolicy{
			MaxDeliveries:     2,
			Backoff:           []time.Duration{10 * time.Millisecond},
			DeadLetterSubject: "reports.dlq",
		},
	}.Normalize()
	require.NoError(t, p.EnsureLifecycle(ctx, policy))

	var dlqGot atomic.Int32
	dlqDone := make(chan []byte, 1)
	stopDLQ, err := p.SubscribeReliable(ctx, "reports.dlq", ReliableSubscribeOptions{
		Group: "dlq-reader",
	}, func(m *Message) error {
		if dlqGot.Add(1) == 1 {
			dlqDone <- m.Data
		}
		return nil
	})
	require.NoError(t, err)
	defer stopDLQ()

	var attempts atomic.Int32
	stopSrc, err := p.SubscribeReliable(ctx, "reports.retry", ReliableSubscribeOptions{
		Group:     "reports-svc",
		lifecycle: &policy,
	}, func(m *Message) error {
		attempts.Add(1)
		return errors.New("boom")
	})
	require.NoError(t, err)
	defer stopSrc()

	require.NoError(t, p.Publish(ctx, "reports.retry", []byte(`{"bad":true}`), &PublishOptions{OrderingKey: "k1"}))
	select {
	case data := <-dlqDone:
		require.Equal(t, `{"bad":true}`, string(data))
		require.GreaterOrEqual(t, attempts.Load(), int32(2))
	case <-time.After(8 * time.Second):
		t.Fatal("expected dead letter message")
	}
}

func TestKafkaProvider_OwnershipStoreAndOwnedBatch(t *testing.T) {
	p := newTestKafkaProvider(t, "redpanda")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	require.True(t, p.SupportsScopedOwnership())
	store, err := p.OwnershipStore(ctx)
	require.NoError(t, err)
	require.NotNil(t, store)

	m := ownership.Manifest{
		Scope:    fmt.Sprintf("scope-%d", time.Now().UnixNano()),
		Service:  "quotations",
		Group:    "quotations",
		Selector: "market",
		Subjects: []string{"owned.fills"},
		Keys:     []string{"market:1"},
		Window:   100,
		MaxBatch: 16,
		Timing:   ownership.DefaultTiming(),
	}.Normalize()
	require.NoError(t, p.ProvisionOwnership(ctx, m, 1))
	require.NoError(t, p.BindOwnership(ctx, m))

	require.NoError(t, p.Publish(ctx, "owned.fills", []byte("evt-1"), &PublishOptions{OrderingKey: "1"}))
	require.NoError(t, p.Publish(ctx, "owned.fills", []byte("evt-2"), &PublishOptions{OrderingKey: "1"}))

	var mu sync.Mutex
	var got []string
	rt, err := p.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-1",
		SessionID:  "sess-1",
		MaxOwned:   1,
		NoDueTasks: true,
		Key:        func(msg *Message) (string, error) { return "market:1", nil },
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu.Lock()
		defer mu.Unlock()
		for _, msg := range msgs {
			got = append(got, string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)
	defer func() { _ = rt.Close(context.Background()) }()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 2
	}, 8*time.Second, 20*time.Millisecond)
	mu.Lock()
	require.Equal(t, []string{"evt-1", "evt-2"}, got)
	mu.Unlock()
}

func TestKafkaProviderSubscribeOwnedBatchMultiInstanceAndFailover(t *testing.T) {
	p1 := newTestKafkaProvider(t, "redpanda")
	cfg2 := p1.cfg
	p2, err := NewKafkaProviderWithConfig("redpanda", cfg2)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	require.NoError(t, p2.Connect(ctx))
	defer func() { _ = p2.Close() }()

	// Phase 1: MaxOwned=2 -> rt1 holds K1 & K2 while rt2 stays idle standby; inspect lag==0.
	m := ownership.Manifest{
		Scope:    fmt.Sprintf("owned-multi-%d", time.Now().UnixNano()),
		Service:  "quotations",
		Group:    "quotations-multi",
		Selector: "market",
		Subjects: []string{"owned.multi"},
		Keys:     []string{"K1", "K2"},
		Window:   64,
		MaxBatch: 16,
		Timing: ownership.Timing{
			Lease:       2 * time.Second,
			Renew:       400 * time.Millisecond,
			Poll:        25 * time.Millisecond,
			Execution:   2 * time.Second,
			Stall:       4 * time.Second,
			Observation: time.Second,
		},
	}.Normalize()
	policy := LifecyclePolicy{
		Subject:        "owned.multi",
		Mode:           LifecycleModeObserve,
		RequiredGroups: []ConsumerGroupRequirement{{Name: m.Group, Start: StartFromAllRetained}},
		Retention:      RetentionPolicy{MinAge: time.Minute},
	}.Normalize()
	require.NoError(t, p1.EnsureLifecycle(ctx, policy))
	require.NoError(t, p1.ProvisionOwnership(ctx, m, 1))
	require.NoError(t, p1.BindOwnership(ctx, m))

	keyExtract := func(msg *Message) (string, error) {
		parts := strings.SplitN(string(msg.Data), ":", 2)
		return parts[0], nil
	}

	var mu1 sync.Mutex
	got1 := map[string][]string{}
	got2 := map[string][]string{}
	rt1, err := p1.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-1",
		SessionID:  "sess-1",
		MaxOwned:   2,
		NoDueTasks: true,
		Key:        keyExtract,
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu1.Lock()
		defer mu1.Unlock()
		for _, msg := range msgs {
			got1[c.Key] = append(got1[c.Key], string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		snap, serr := p1.InspectLifecycle(ctx, policy)
		return serr == nil && len(snap.Groups) == 1
	}, 10*time.Second, 50*time.Millisecond)

	rt2, err := p2.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-2",
		SessionID:  "sess-2",
		MaxOwned:   2,
		NoDueTasks: true,
		Key:        keyExtract,
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu1.Lock()
		defer mu1.Unlock()
		for _, msg := range msgs {
			got2[c.Key] = append(got2[c.Key], string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)

	for i := 0; i < 6; i++ {
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K1:p1-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord-k1-%d", i)}))
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K2:p1-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord-k2-%d", i)}))
	}
	require.Eventually(t, func() bool {
		mu1.Lock()
		c1, c2 := len(got1["K1"]), len(got1["K2"])
		s2 := len(got2["K1"]) + len(got2["K2"])
		mu1.Unlock()
		snap, serr := p1.InspectLifecycle(ctx, policy)
		return c1 == 6 && c2 == 6 && s2 == 0 && serr == nil && len(snap.Groups) == 1 && snap.Groups[0].Lag != nil && *snap.Groups[0].Lag == 0
	}, 12*time.Second, 50*time.Millisecond)

	require.NoError(t, rt1.Close(context.Background()))
	require.NoError(t, rt2.Close(context.Background()))

	// Phase 2: MaxOwned=1 across two instances so one holds K1 and one holds K2 across 4 partitions.
	var mu2 sync.Mutex
	var wrongKey string
	ownerGotA := map[string][]string{}
	ownerGotB := map[string][]string{}
	p3, err := NewKafkaProviderWithConfig("redpanda", cfg2)
	require.NoError(t, err)
	require.NoError(t, p3.Connect(ctx))
	defer func() { _ = p3.Close() }()

	rtA, err := p1.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-A",
		SessionID:  "sess-A",
		MaxOwned:   1,
		NoDueTasks: true,
		Key:        keyExtract,
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu2.Lock()
		defer mu2.Unlock()
		for _, msg := range msgs {
			k, _ := keyExtract(msg)
			if k != c.Key && wrongKey == "" {
				wrongKey = fmt.Sprintf("rtA got key=%s want=%s", k, c.Key)
			}
			ownerGotA[c.Key] = append(ownerGotA[c.Key], string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)

	rtB, err := p2.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-B",
		SessionID:  "sess-B",
		MaxOwned:   1,
		NoDueTasks: true,
		Key:        keyExtract,
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu2.Lock()
		defer mu2.Unlock()
		for _, msg := range msgs {
			k, _ := keyExtract(msg)
			if k != c.Key && wrongKey == "" {
				wrongKey = fmt.Sprintf("rtB got key=%s want=%s", k, c.Key)
			}
			ownerGotB[c.Key] = append(ownerGotB[c.Key], string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)
	defer func() { _ = rtB.Close(context.Background()) }()

	for i := 0; i < 8; i++ {
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K1:p2-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord2-k1-%d", i)}))
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K2:p2-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord2-k2-%d", i)}))
	}
	require.Eventually(t, func() bool {
		mu2.Lock()
		wk := wrongKey
		totalK1 := len(ownerGotA["K1"]) + len(ownerGotB["K1"])
		totalK2 := len(ownerGotA["K2"]) + len(ownerGotB["K2"])
		splitOK := len(ownerGotA) == 1 && len(ownerGotB) == 1
		mu2.Unlock()
		if wk != "" {
			return true
		}
		snap, serr := p1.InspectLifecycle(ctx, policy)
		return splitOK && totalK1 == 8 && totalK2 == 8 && serr == nil && len(snap.Groups) == 1 && snap.Groups[0].Lag != nil && *snap.Groups[0].Lag == 0
	}, 12*time.Second, 50*time.Millisecond)
	mu2.Lock()
	require.Empty(t, wrongKey)
	mu2.Unlock()

	// Phase 3: Close rtA -> rtC takes over the released key without duplicate/lost records.
	mu2.Lock()
	var aOwnedKey string
	for k := range ownerGotA {
		aOwnedKey = k
	}
	mu2.Unlock()
	require.NotEmpty(t, aOwnedKey)
	require.NoError(t, rtA.Close(context.Background()))

	ownerGotC := map[string][]string{}
	rtC, err := p3.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-C",
		SessionID:  "sess-C",
		MaxOwned:   1,
		NoDueTasks: true,
		Key:        keyExtract,
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(_ context.Context, c ownership.Credential, msgs []*Message) error {
		mu2.Lock()
		defer mu2.Unlock()
		for _, msg := range msgs {
			k, _ := keyExtract(msg)
			if k != c.Key && wrongKey == "" {
				wrongKey = fmt.Sprintf("rtC got key=%s want=%s", k, c.Key)
			}
			ownerGotC[c.Key] = append(ownerGotC[c.Key], string(msg.Data))
		}
		return nil
	})
	require.NoError(t, err)
	defer func() { _ = rtC.Close(context.Background()) }()

	for i := 0; i < 4; i++ {
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K1:p3-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord3-k1-%d", i)}))
		require.NoError(t, p1.Publish(ctx, "owned.multi", []byte(fmt.Sprintf("K2:p3-%d", i)), &PublishOptions{OrderingKey: fmt.Sprintf("ord3-k2-%d", i)}))
	}
	otherKey := "K2"
	if aOwnedKey == "K2" {
		otherKey = "K1"
	}
	require.Eventually(t, func() bool {
		mu2.Lock()
		wk := wrongKey
		cCount := len(ownerGotC[aOwnedKey])
		bCount := len(ownerGotB[otherKey])
		mu2.Unlock()
		if wk != "" {
			return true
		}
		snap, serr := p1.InspectLifecycle(ctx, policy)
		return cCount == 4 && bCount == 12 && serr == nil && len(snap.Groups) == 1 && snap.Groups[0].Lag != nil && *snap.Groups[0].Lag == 0
	}, 15*time.Second, 50*time.Millisecond)
	mu2.Lock()
	require.Empty(t, wrongKey)
	mu2.Unlock()
}

func TestKafkaProvider_OwnedBackpressureAndShrink(t *testing.T) {
	p1 := newTestKafkaProvider(t, "redpanda")
	cfg2 := p1.cfg
	cfg2.OwnedMaxBufferedMessages = 8
	cfg2.OwnedMaxBufferedBytes = 1 << 20
	p2, err := NewKafkaProviderWithConfig("redpanda", cfg2)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	require.NoError(t, p2.Connect(ctx))
	defer func() { _ = p2.Close() }()

	m := ownership.Manifest{
		Scope:    fmt.Sprintf("owned-bp-%d", time.Now().UnixNano()),
		Service:  "quotations",
		Group:    "quotations-bp",
		Selector: "market",
		Subjects: []string{"owned.bp"},
		Keys:     []string{"K1"},
		Window:   64,
		MaxBatch: 4,
		Timing: ownership.Timing{
			Lease:       8 * time.Second,
			Renew:       time.Second,
			Poll:        20 * time.Millisecond,
			Execution:   10 * time.Second,
			Stall:       15 * time.Second,
			Observation: time.Second,
		},
	}.Normalize()
	policy := LifecyclePolicy{
		Subject:        "owned.bp",
		Mode:           LifecycleModeObserve,
		RequiredGroups: []ConsumerGroupRequirement{{Name: m.Group, Start: StartFromAllRetained}},
		Retention:      RetentionPolicy{MinAge: time.Minute},
	}.Normalize()
	require.NoError(t, p1.EnsureLifecycle(ctx, policy))
	require.NoError(t, p1.ProvisionOwnership(ctx, m, 1))
	require.NoError(t, p1.BindOwnership(ctx, m))

	gate := make(chan struct{})
	var releaseOnce sync.Once
	var mu sync.Mutex
	var got []string
	var maxPauseSeen float64
	rt, err := p2.SubscribeOwnedBatch(ctx, OwnedReliableOptions{
		Manifest:   m,
		InstanceID: "inst-bp",
		SessionID:  "sess-bp",
		MaxOwned:   1,
		NoDueTasks: true,
		Key:        func(msg *Message) (string, error) { return "K1", nil },
		Activate:   func(_ context.Context, c ownership.Credential) error { return c.Validate() },
	}, func(hctx context.Context, _ ownership.Credential, msgs []*Message) error {
		select {
		case <-gate:
		case <-hctx.Done():
			return hctx.Err()
		}
		mu.Lock()
		for _, msg := range msgs {
			got = append(got, string(msg.Data))
		}
		mu.Unlock()
		return nil
	})
	require.NoError(t, err)
	defer func() {
		releaseOnce.Do(func() { close(gate) })
		_ = rt.Close(context.Background())
	}()

	const totalMsgs = 24
	for i := 0; i < totalMsgs; i++ {
		require.NoError(t, p1.Publish(ctx, "owned.bp", []byte(fmt.Sprintf("msg-%d", i)), &PublishOptions{OrderingKey: "K1"}))
	}

	require.Eventually(t, func() bool {
		snap := p2.RuntimeMetricSnapshot(ctx)
		if pauses := snap.Counters["owned_backpressure_pauses_total"]; pauses > maxPauseSeen {
			maxPauseSeen = pauses
		}
		return snap.Counters["owned_backpressure_pauses_total"] >= 1 && snap.Gauges["owned_queued_messages"] >= 8
	}, 12*time.Second, 20*time.Millisecond)

	releaseOnce.Do(func() { close(gate) })

	require.Eventually(t, func() bool {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		snap := p2.RuntimeMetricSnapshot(ctx)
		return n == totalMsgs && snap.Gauges["owned_queued_messages"] == 0 && snap.Gauges["owned_queued_bytes"] == 0
	}, 15*time.Second, 30*time.Millisecond)

	snap := p2.RuntimeMetricSnapshot(ctx)
	require.GreaterOrEqual(t, maxPauseSeen, 1.0)
	require.Zero(t, snap.Gauges["owned_queued_messages"])
	require.Zero(t, snap.Gauges["owned_queued_bytes"])
}
