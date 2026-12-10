package mq

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

type fakeOwnedFetchClient struct {
	ch     chan []kgo.FetchTopicPartition
	polled chan struct{}

	mu           sync.Mutex
	pausedTopics [][]string
	resumedCount int
	pollCount    atomic.Int64
	closed       atomic.Bool
}

func newFakeOwnedFetchClient(buf int) *fakeOwnedFetchClient {
	return &fakeOwnedFetchClient{
		ch:     make(chan []kgo.FetchTopicPartition, buf),
		polled: make(chan struct{}, buf*4+8),
	}
}

func (f *fakeOwnedFetchClient) PollEachPartition(ctx context.Context, fn func(kgo.FetchTopicPartition)) {
	f.pollCount.Add(1)
	select {
	case f.polled <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return
	case parts, ok := <-f.ch:
		if !ok {
			return
		}
		for _, fp := range parts {
			fn(fp)
		}
	}
}

func (f *fakeOwnedFetchClient) PauseFetchTopics(topics ...string) []string {
	cp := append([]string(nil), topics...)
	f.mu.Lock()
	f.pausedTopics = append(f.pausedTopics, cp)
	f.mu.Unlock()
	return cp
}

func (f *fakeOwnedFetchClient) ResumeFetchTopics(_ ...string) {
	f.mu.Lock()
	f.resumedCount++
	f.mu.Unlock()
}

func (f *fakeOwnedFetchClient) Close() {
	f.closed.Store(true)
}

func (f *fakeOwnedFetchClient) stats() (pauses int, resumes int, polls int64) {
	f.mu.Lock()
	pauses = len(f.pausedTopics)
	resumes = f.resumedCount
	f.mu.Unlock()
	polls = f.pollCount.Load()
	return pauses, resumes, polls
}

func newUnitTestOwnedReader(
	p *KafkaProvider,
	key string,
	maxBatch int,
	handler func(context.Context, ownership.Credential, []*Message) error,
	newClient func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error),
) (*kafkaOwnedReader, *ownedKeyCursor, ownership.Credential, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	m := ownership.Manifest{
		Scope:    "unit-bp",
		Service:  "trades",
		Group:    "trades-bp",
		Selector: "key",
		Subjects: []string{"s.a"},
		Keys:     []string{key},
		Window:   64,
		MaxBatch: maxBatch,
		Timing: ownership.Timing{
			Lease:       5 * time.Second,
			Renew:       time.Second,
			Poll:        20 * time.Millisecond,
			Execution:   2 * time.Second,
			Stall:       5 * time.Second,
			Observation: time.Second,
		},
	}.Normalize()
	ks := &ownedKeyCursor{
		key:         key,
		trackers:    map[string]map[int32]*kafkaPartitionTracker{"t.a": {0: newKafkaPartitionTrackerAt("t.a", 0, 0)}},
		maxEnqueued: map[string]map[int32]int64{"t.a": {0: -1}},
		lastSeen:    time.Now(),
	}
	r := &kafkaOwnedReader{
		provider:       p,
		options:        OwnedReliableOptions{Manifest: m, NoDueTasks: true, Key: func(msg *Message) (string, error) { return key, nil }},
		handler:        handler,
		topics:         []string{"t.a"},
		topicToSubject: map[string]string{"t.a": "s.a"},
		newFetchClient: newClient,
		ctx:            ctx,
		cancel:         cancel,
		ctrlCh:         make(chan struct{}, 1),
		drainCh:        make(chan struct{}, 1),
		known:          map[string]bool{key: true},
		localOwned:     map[string]*ownedKeyCursor{key: ks},
		fetchCursor:    map[string]map[int32]int64{},
		wakeSubs:       map[chan struct{}]struct{}{},
	}
	r.mu.Lock()
	r.configureBackpressureLimitsLocked()
	r.mu.Unlock()
	cred := ownership.Credential{Scope: m.Scope, Key: key, Service: "trades", InstanceID: "inst-1", SessionID: "sess-1", Epoch: 1, Token: "tok-1"}
	return r, ks, cred, cancel
}

func makePartitionRecords(topic string, partition int32, startOff int64, count int, payloadLen int) []kgo.FetchTopicPartition {
	payload := make([]byte, payloadLen)
	for i := range payload {
		payload[i] = 'a'
	}
	recs := make([]*kgo.Record, count)
	for i := 0; i < count; i++ {
		cp := append([]byte(nil), payload...)
		recs[i] = &kgo.Record{
			Topic:     topic,
			Partition: partition,
			Offset:    startOff + int64(i),
			Value:     cp,
		}
	}
	return []kgo.FetchTopicPartition{{Topic: topic, FetchPartition: kgo.FetchPartition{Partition: partition, Records: recs}}}
}

func TestKafkaOwnedReader_MessageBackpressureAndResume(t *testing.T) {
	p := &KafkaProvider{
		providerName: "redpanda",
		cfg: config.KafkaMQConfig{
			OwnedMaxBufferedMessages: 4,
			OwnedMaxBufferedBytes:    1 << 20,
		},
		connected: true,
		subs:      map[string]context.CancelFunc{},
		policies:  map[string]LifecyclePolicy{},
	}
	fc := newFakeOwnedFetchClient(4)
	var got []*Message
	r, _, cred, cancel := newUnitTestOwnedReader(p, "K1", 2, func(_ context.Context, _ ownership.Credential, msgs []*Message) error {
		got = append(got, msgs...)
		return nil
	}, func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error) {
		return fc, nil
	})
	defer func() {
		cancel()
		r.wg.Wait()
	}()

	r.wg.Add(1)
	go r.pollLoop()

	// Wait for first poll call, then push 5 messages (exceeds highMsgs=4 -> lowMsgs=2).
	select {
	case <-fc.polled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first PollEachPartition")
	}
	fc.ch <- makePartitionRecords("t.a", 0, 0, 5, 16)

	require.Eventually(t, func() bool {
		pauses, _, _ := fc.stats()
		return pauses == 1 && p.deliveryMetrics.ownedQueuedMessages.Load() == 5
	}, 3*time.Second, 10*time.Millisecond)

	// Push batch2 while paused; reader must NOT consume it until drained to low watermark.
	fc.ch <- makePartitionRecords("t.a", 0, 5, 1, 16)
	time.Sleep(150 * time.Millisecond)
	pauses, resumes, pollsBeforeDrain := fc.stats()
	require.Equal(t, 1, pauses)
	require.Equal(t, 0, resumes)
	require.Equal(t, int64(1), pollsBeforeDrain)
	require.Equal(t, int64(5), p.deliveryMetrics.ownedQueuedMessages.Load())
	expectedBytes := int64(5) * ownedEnvelopeApproxBytes(16, "s.a", "t.a")
	require.Equal(t, expectedBytes, p.deliveryMetrics.ownedQueuedBytes.Load())

	snap := p.RuntimeMetricSnapshot(context.Background())
	require.Equal(t, 1.0, snap.Counters["owned_backpressure_pauses_total"])
	require.Equal(t, 5.0, snap.Gauges["owned_queued_messages"])
	require.Equal(t, float64(expectedBytes), snap.Gauges["owned_queued_bytes"])

	// Step 1 consumes 2 -> 3 remaining (still > lowMsgs=2), must remain paused.
	progressed, err := r.step(context.Background(), cred)
	require.NoError(t, err)
	require.True(t, progressed)
	time.Sleep(150 * time.Millisecond)
	_, resumes, _ = fc.stats()
	require.Equal(t, 0, resumes)
	require.Equal(t, int64(3), p.deliveryMetrics.ownedQueuedMessages.Load())

	// Step 2 consumes 2 -> 1 remaining (<= lowMsgs=2), must resume and pull batch2 (1 msg -> total 2).
	progressed, err = r.step(context.Background(), cred)
	require.NoError(t, err)
	require.True(t, progressed)
	require.Eventually(t, func() bool {
		_, resumesNow, pollsNow := fc.stats()
		return resumesNow >= 1 && pollsNow >= 2 && p.deliveryMetrics.ownedQueuedMessages.Load() == 2
	}, 3*time.Second, 10*time.Millisecond)

	// Drain remaining 2 messages and close cleanly.
	progressed, err = r.step(context.Background(), cred)
	require.NoError(t, err)
	require.True(t, progressed)
	require.Len(t, got, 6)
	require.Zero(t, p.deliveryMetrics.ownedQueuedMessages.Load())
	require.Zero(t, p.deliveryMetrics.ownedQueuedBytes.Load())

	cancel()
	r.wg.Wait()
	require.True(t, fc.closed.Load())
}

func TestKafkaOwnedReader_ByteBackpressureAndFetchMaxClamp(t *testing.T) {
	t.Run("clamps highBytes to at least 2x FetchMaxBytes", func(t *testing.T) {
		p := &KafkaProvider{
			cfg: config.KafkaMQConfig{
				FetchMaxBytes:            16 << 20,
				OwnedMaxBufferedMessages: 100,
				OwnedMaxBufferedBytes:    8 << 20,
			},
		}
		r, _, _, cancel := newUnitTestOwnedReader(p, "K1", 10, nil, nil)
		defer cancel()
		require.Equal(t, int64(32<<20), r.highBytes)
		require.Equal(t, int64(16<<20), r.lowBytes)
	})

	t.Run("triggers pause and resume on byte watermark", func(t *testing.T) {
		p := &KafkaProvider{
			providerName: "redpanda",
			cfg: config.KafkaMQConfig{
				OwnedMaxBufferedMessages: 100,
				OwnedMaxBufferedBytes:    1000,
			},
			connected: true,
			subs:      map[string]context.CancelFunc{},
			policies:  map[string]LifecyclePolicy{},
		}
		fc := newFakeOwnedFetchClient(4)
		r, _, cred, cancel := newUnitTestOwnedReader(p, "K1", 1, func(context.Context, ownership.Credential, []*Message) error {
			return nil
		}, func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error) {
			return fc, nil
		})
		defer func() {
			cancel()
			r.wg.Wait()
		}()

		r.wg.Add(1)
		go r.pollLoop()
		<-fc.polled
		// Each 600B message has approxBytes = 256 + 600 + 3 + 3 = 862B; 2 msgs = 1724B >= 1000B.
		fc.ch <- makePartitionRecords("t.a", 0, 0, 2, 600)

		require.Eventually(t, func() bool {
			pauses, _, _ := fc.stats()
			return pauses == 1 && p.deliveryMetrics.ownedQueuedMessages.Load() == 2
		}, 3*time.Second, 10*time.Millisecond)

		fc.ch <- makePartitionRecords("t.a", 0, 2, 1, 100)
		// Step 1 leaves 862B > lowBytes=500B -> still paused.
		progressed, err := r.step(context.Background(), cred)
		require.NoError(t, err)
		require.True(t, progressed)
		time.Sleep(150 * time.Millisecond)
		_, resumes, _ := fc.stats()
		require.Equal(t, 0, resumes)

		// Step 2 leaves 0B <= lowBytes=500B -> resumes and fetches next record.
		progressed, err = r.step(context.Background(), cred)
		require.NoError(t, err)
		require.True(t, progressed)
		require.Eventually(t, func() bool {
			_, resumesNow, _ := fc.stats()
			return resumesNow >= 1 && p.deliveryMetrics.ownedQueuedMessages.Load() == 1
		}, 3*time.Second, 10*time.Millisecond)
	})
}

func TestKafkaOwnedReader_BackpressureUnblocksOnReopenAndEvict(t *testing.T) {
	t.Run("unblocks immediately on triggerClientReopen and cancel", func(t *testing.T) {
		p := &KafkaProvider{
			providerName: "redpanda",
			cfg: config.KafkaMQConfig{
				OwnedMaxBufferedMessages: 2,
				OwnedMaxBufferedBytes:    1 << 20,
			},
			connected: true,
			subs:      map[string]context.CancelFunc{},
			policies:  map[string]LifecyclePolicy{},
		}
		c1 := newFakeOwnedFetchClient(2)
		c2 := newFakeOwnedFetchClient(2)
		var creates atomic.Int32
		r, _, _, cancel := newUnitTestOwnedReader(p, "K1", 2, nil, func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error) {
			if creates.Add(1) == 1 {
				return c1, nil
			}
			return c2, nil
		})
		defer func() {
			cancel()
			r.wg.Wait()
		}()

		r.wg.Add(1)
		go r.pollLoop()
		<-c1.polled
		c1.ch <- makePartitionRecords("t.a", 0, 0, 4, 16)

		require.Eventually(t, func() bool {
			pauses, _, _ := c1.stats()
			return pauses == 1
		}, 3*time.Second, 10*time.Millisecond)

		r.triggerClientReopen()
		require.Eventually(t, func() bool {
			_, resumes, _ := c1.stats()
			return resumes >= 1 && c1.closed.Load() && creates.Load() >= 2
		}, 3*time.Second, 10*time.Millisecond)

		cancel()
		r.wg.Wait()
		require.Zero(t, p.deliveryMetrics.ownedQueuedMessages.Load())
		require.Zero(t, p.deliveryMetrics.ownedQueuedBytes.Load())
	})

	t.Run("unblocks and resets cursors on evictStaleOwned", func(t *testing.T) {
		p := &KafkaProvider{
			providerName: "redpanda",
			cfg: config.KafkaMQConfig{
				OwnedMaxBufferedMessages: 2,
				OwnedMaxBufferedBytes:    1 << 20,
			},
			connected: true,
			subs:      map[string]context.CancelFunc{},
			policies:  map[string]LifecyclePolicy{},
		}
		fc := newFakeOwnedFetchClient(2)
		r, ks, _, cancel := newUnitTestOwnedReader(p, "K1", 2, nil, func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error) {
			return fc, nil
		})
		defer func() {
			cancel()
			r.wg.Wait()
		}()

		r.wg.Add(1)
		go r.pollLoop()
		<-fc.polled
		fc.ch <- makePartitionRecords("t.a", 0, 0, 4, 16)

		require.Eventually(t, func() bool {
			pauses, _, _ := fc.stats()
			return pauses == 1 && p.deliveryMetrics.ownedQueuedMessages.Load() == 4
		}, 3*time.Second, 10*time.Millisecond)

		r.mu.Lock()
		ks.lastSeen = time.Now().Add(-time.Minute)
		r.mu.Unlock()
		r.evictStaleOwned()

		require.Eventually(t, func() bool {
			_, resumes, _ := fc.stats()
			return resumes >= 1 && fc.closed.Load()
		}, 3*time.Second, 10*time.Millisecond)

		r.mu.Lock()
		require.Empty(t, r.localOwned)
		require.Empty(t, r.fetchCursor)
		r.mu.Unlock()
		require.Zero(t, p.deliveryMetrics.ownedQueuedMessages.Load())
		require.Zero(t, p.deliveryMetrics.ownedQueuedBytes.Load())

		cancel()
		r.wg.Wait()
	})
}

func TestKafkaSliceShrinking(t *testing.T) {
	t.Run("kafkaPartitionTracker shrinks pending after burst", func(t *testing.T) {
		tr := newKafkaPartitionTracker("t.a", 0)
		recs := make([]*kgo.Record, 1500)
		offs := make([]int64, 1500)
		for i := range recs {
			recs[i] = &kgo.Record{Offset: int64(i)}
			offs[i] = int64(i)
		}
		tr.enqueueBatch(recs)
		peakCap := cap(tr.pending)
		require.GreaterOrEqual(t, peakCap, 1500)

		// Drain 1200 -> 300 remain (300*4 <= peakCap) -> slice shrinks below peakCap.
		require.True(t, tr.markDoneOffsets(offs[:1200]))
		require.Len(t, tr.pending, 300)
		require.Less(t, cap(tr.pending), peakCap)

		// Drain rest -> empty slice released when >256 or shrunk to 0.
		require.True(t, tr.markDoneOffsets(offs[1200:]))
		require.Empty(t, tr.pending)

		// Also cover markDoneOne shrink when cap > 256 down to 0.
		for i := 0; i < 600; i++ {
			tr.enqueueOne(int64(2000+i), 0)
		}
		require.Greater(t, cap(tr.pending), 256)
		for i := 0; i < 600; i++ {
			require.True(t, tr.markDoneOne(int64(2000 + i)))
		}
		require.Empty(t, tr.pending)
		require.LessOrEqual(t, cap(tr.pending), 256)
	})

	t.Run("ownedKeyCursor queue shrinks after burst", func(t *testing.T) {
		p := &KafkaProvider{providerName: "redpanda"}
		r, ks, cred, cancel := newUnitTestOwnedReader(p, "K1", 300, func(context.Context, ownership.Credential, []*Message) error {
			return nil
		}, nil)
		defer cancel()

		r.mu.Lock()
		for i := 0; i < 1200; i++ {
			approx := ownedEnvelopeApproxBytes(16, "s.a", "t.a")
			ks.trackers["t.a"][0].enqueueOne(int64(i), 0)
			ks.queue = append(ks.queue, &kafkaOwnedEnvelope{
				msg:         &Message{ID: fmt.Sprintf("0-%d", i), Subject: "s.a", Data: make([]byte, 16)},
				scopeKey:    "K1",
				topic:       "t.a",
				partition:   0,
				offset:      int64(i),
				approxBytes: approx,
			})
			ks.queuedBytes += approx
			r.addQueuedLocked(1, approx)
		}
		peakCap := cap(ks.queue)
		r.mu.Unlock()
		require.GreaterOrEqual(t, peakCap, 1200)

		for i := 0; i < 3; i++ {
			progressed, err := r.step(context.Background(), cred)
			require.NoError(t, err)
			require.True(t, progressed)
		}
		r.mu.Lock()
		midLen := len(ks.queue)
		midCap := cap(ks.queue)
		r.mu.Unlock()
		require.Equal(t, 300, midLen)
		require.Less(t, midCap, peakCap)

		progressed, err := r.step(context.Background(), cred)
		require.NoError(t, err)
		require.True(t, progressed)
		r.mu.Lock()
		require.Empty(t, ks.queue)
		require.LessOrEqual(t, cap(ks.queue), 256)
		r.mu.Unlock()
		require.Zero(t, p.deliveryMetrics.ownedQueuedMessages.Load())
		require.Zero(t, p.deliveryMetrics.ownedQueuedBytes.Load())
	})

	t.Run("drainKeyQueue shrinks kq.items in batch and single modes", func(t *testing.T) {
		newRunner := func(batchMode bool) (*kafkaConsumerRunner, *kafkaPartitionRuntime) {
			runner := &kafkaConsumerRunner{
				provider: &KafkaProvider{},
				subject:  "s.a",
				topic:    "t.a",
				maxBatch: 300,
				sem:      make(chan struct{}, 1),
				commitCh: make(chan struct{}, 1),
			}
			if batchMode {
				runner.batchHandle = func(context.Context, string, []*Message) error { return nil }
			} else {
				runner.singleHandle = func(*Message) error { return nil }
			}
			pr := &kafkaPartitionRuntime{
				tracker: newKafkaPartitionTracker("t.a", 0),
				ctx:     context.Background(),
				keys:    map[string]*kafkaKeyQueue{},
			}
			return runner, pr
		}

		// Batch mode
		rBatch, prBatch := newRunner(true)
		items := make([]*kgo.Record, 1200)
		for i := range items {
			items[i] = &kgo.Record{Topic: "t.a", Partition: 0, Offset: int64(i), Value: []byte("v")}
		}
		prBatch.tracker.enqueueBatch(items)
		kqBatch := &kafkaKeyQueue{key: "K1", items: items, running: true}
		prBatch.keys["K1"] = kqBatch
		rBatch.drainKeyQueue(prBatch, kqBatch)
		kqBatch.mu.Lock()
		require.Empty(t, kqBatch.items)
		require.LessOrEqual(t, cap(kqBatch.items), 256)
		kqBatch.mu.Unlock()

		// Single mode
		rSingle, prSingle := newRunner(false)
		itemsSingle := make([]*kgo.Record, 600)
		for i := range itemsSingle {
			itemsSingle[i] = &kgo.Record{Topic: "t.a", Partition: 0, Offset: int64(i), Value: []byte("v")}
		}
		prSingle.tracker.enqueueBatch(itemsSingle)
		kqSingle := &kafkaKeyQueue{key: "K1", items: itemsSingle, running: true}
		prSingle.keys["K1"] = kqSingle
		rSingle.drainKeyQueue(prSingle, kqSingle)
		kqSingle.mu.Lock()
		require.Empty(t, kqSingle.items)
		require.LessOrEqual(t, cap(kqSingle.items), 256)
		kqSingle.mu.Unlock()
	})
}
