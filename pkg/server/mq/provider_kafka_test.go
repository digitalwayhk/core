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
