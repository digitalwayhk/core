// 本文件验证 kafkaConsumerRunner 的 Prefetch/字节背压控制、无 DLQ 毒丸可观测告警与退避隔离、以及 stopFn 停机同步提交竞态修复。
package mq

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/zeromicro/go-zero/core/logx"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeKafkaConsumerFetchClient struct {
	topic string

	mu                sync.Mutex
	pending           map[int32][]*kgo.Record
	topicPaused       bool
	topicPauses       int
	topicResumes      int
	pausedPartitions  map[int32]bool
	pausePartHistory  [][]int32
	resumePartHistory [][]int32
	maxPollHistory    []int
	timeline          []string

	notifyCh chan struct{}
	polledCh chan int
	closed   atomic.Bool
}

func newFakeKafkaConsumerFetchClient(topic string) *fakeKafkaConsumerFetchClient {
	return &fakeKafkaConsumerFetchClient{
		topic:            topic,
		pending:          make(map[int32][]*kgo.Record),
		pausedPartitions: make(map[int32]bool),
		notifyCh:         make(chan struct{}, 1),
		polledCh:         make(chan int, 64),
	}
}

func (f *fakeKafkaConsumerFetchClient) signal() {
	select {
	case f.notifyCh <- struct{}{}:
	default:
	}
}

func (f *fakeKafkaConsumerFetchClient) enqueue(partition int32, recs ...*kgo.Record) {
	f.mu.Lock()
	f.pending[partition] = append(f.pending[partition], recs...)
	f.mu.Unlock()
	f.signal()
}

func (f *fakeKafkaConsumerFetchClient) pendingCount(partition int32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending[partition])
}

func (f *fakeKafkaConsumerFetchClient) PollRecords(ctx context.Context, maxPollRecords int) ([]kgo.FetchTopicPartition, []kgo.FetchError) {
	for {
		if ctx.Err() != nil {
			return nil, nil
		}
		f.mu.Lock()
		if !f.topicPaused {
			var parts []int32
			for part, recs := range f.pending {
				if len(recs) > 0 && !f.pausedPartitions[part] {
					parts = append(parts, part)
				}
			}
			sort.Slice(parts, func(i, j int) bool { return parts[i] < parts[j] })
			if len(parts) > 0 {
				limit := maxPollRecords
				var out []kgo.FetchTopicPartition
				totalTaken := 0
				for _, part := range parts {
					recs := f.pending[part]
					take := len(recs)
					if limit > 0 && totalTaken+take > limit {
						take = limit - totalTaken
					}
					if take <= 0 {
						break
					}
					taken := append([]*kgo.Record(nil), recs[:take]...)
					rem := append([]*kgo.Record(nil), recs[take:]...)
					f.pending[part] = rem
					out = append(out, kgo.FetchTopicPartition{
						Topic: f.topic,
						FetchPartition: kgo.FetchPartition{
							Partition: part,
							Records:   taken,
						},
					})
					totalTaken += take
					if limit > 0 && totalTaken >= limit {
						break
					}
				}
				if totalTaken > 0 {
					f.maxPollHistory = append(f.maxPollHistory, maxPollRecords)
					f.timeline = append(f.timeline, fmt.Sprintf("poll:%d", totalTaken))
					f.mu.Unlock()
					select {
					case f.polledCh <- totalTaken:
					default:
					}
					return out, nil
				}
			}
		}
		f.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, nil
		case <-f.notifyCh:
		}
	}
}

func (f *fakeKafkaConsumerFetchClient) PauseFetchTopics(topics ...string) []string {
	f.mu.Lock()
	f.topicPaused = true
	f.topicPauses++
	f.mu.Unlock()
	return append([]string(nil), topics...)
}

func (f *fakeKafkaConsumerFetchClient) ResumeFetchTopics(_ ...string) {
	f.mu.Lock()
	f.topicPaused = false
	f.topicResumes++
	f.mu.Unlock()
	f.signal()
}

func (f *fakeKafkaConsumerFetchClient) PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32 {
	f.mu.Lock()
	parts := append([]int32(nil), topicPartitions[f.topic]...)
	if len(parts) > 0 {
		for _, p := range parts {
			f.pausedPartitions[p] = true
		}
		f.pausePartHistory = append(f.pausePartHistory, parts)
	}
	allPaused := make([]int32, 0, len(f.pausedPartitions))
	for p, paused := range f.pausedPartitions {
		if paused {
			allPaused = append(allPaused, p)
		}
	}
	f.mu.Unlock()
	return map[string][]int32{f.topic: allPaused}
}

func (f *fakeKafkaConsumerFetchClient) ResumeFetchPartitions(topicPartitions map[string][]int32) {
	f.mu.Lock()
	parts := append([]int32(nil), topicPartitions[f.topic]...)
	if len(parts) > 0 {
		for _, p := range parts {
			delete(f.pausedPartitions, p)
		}
		f.resumePartHistory = append(f.resumePartHistory, parts)
	}
	f.mu.Unlock()
	f.signal()
}

func (f *fakeKafkaConsumerFetchClient) Close() {
	f.mu.Lock()
	f.timeline = append(f.timeline, "close")
	f.mu.Unlock()
	f.closed.Store(true)
}

func makeConsumerTestRecord(topic string, partition int32, offset int64, key, value string) *kgo.Record {
	return &kgo.Record{
		Topic:     topic,
		Partition: partition,
		Offset:    offset,
		Key:       []byte(key),
		Value:     []byte(value),
	}
}

func okCommitResponse(topic string, offsets map[string]map[int32]kgo.EpochOffset) *kmsg.OffsetCommitResponse {
	var parts []kmsg.OffsetCommitResponseTopicPartition
	for part := range offsets[topic] {
		parts = append(parts, kmsg.OffsetCommitResponseTopicPartition{
			Partition: part,
			ErrorCode: 0,
		})
	}
	return &kmsg.OffsetCommitResponse{
		Topics: []kmsg.OffsetCommitResponseTopic{{
			Topic:      topic,
			Partitions: parts,
		}},
	}
}

// TestKafkaConsumerRunner_PrefetchLimitsPollAndBackpressurePauseResume 验证 Count(Prefetch) 限制单次拉取条数，并在高/低水位触发主题暂停与恢复及指标闭环。
func TestKafkaConsumerRunner_PrefetchLimitsPollAndBackpressurePauseResume(t *testing.T) {
	const topic = "test.prefetch"
	p := &KafkaProvider{
		providerName: "redpanda",
		connected:    true,
		subs:         map[string]context.CancelFunc{},
		policies:     map[string]LifecyclePolicy{},
	}
	fc := newFakeKafkaConsumerFetchClient(topic)

	ctx, cancel := context.WithCancel(context.Background())
	gate := make(chan struct{})
	var releaseOnce sync.Once
	var mu sync.Mutex
	var got []string
	var committed atomic.Int64

	runner := &kafkaConsumerRunner{
		provider: p,
		subject:  "fills",
		topic:    topic,
		options: ReliableSubscribeOptions{
			Group:          "g-prefetch",
			SharedKeys:     true,
			KeyConcurrency: 2,
			Count:          4,
		},
		maxBatch:    2,
		sem:         make(chan struct{}, 2),
		fetch:       fc,
		ctx:         ctx,
		cancel:      cancel,
		commitCh:    make(chan struct{}, 1),
		drainCh:     make(chan struct{}, 1),
		done:        make(chan struct{}),
		parts:       make(map[int32]*kafkaPartitionRuntime),
		pausedParts: make(map[int32]bool),
		commitOffsetsSync: func(_ context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
			if eo, ok := offsets[topic][0]; ok {
				committed.Store(eo.Offset)
			}
			onDone(nil, nil, okCommitResponse(topic, offsets), nil)
		},
	}
	runner.batchHandle = func(hctx context.Context, _ string, msgs []*Message) error {
		select {
		case <-gate:
		case <-hctx.Done():
			return hctx.Err()
		}
		mu.Lock()
		for _, m := range msgs {
			got = append(got, string(m.Data))
		}
		mu.Unlock()
		return nil
	}
	runner.configureBackpressureLimits(2)
	require.Equal(t, int64(4), runner.highMsgs)
	require.Equal(t, int64(2), runner.lowMsgs)

	runner.onAssigned(ctx, nil, map[string][]int32{topic: {0}})
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("k%d", i%2)
		fc.enqueue(0, makeConsumerTestRecord(topic, 0, int64(i), key, fmt.Sprintf("%s-%d", key, i)))
	}

	go runner.run()
	defer func() {
		releaseOnce.Do(func() { close(gate) })
		cancel()
		<-runner.done
	}()

	require.Eventually(t, func() bool {
		snap := p.RuntimeMetricSnapshot(context.Background())
		return snap.Gauges["prefetched_messages"] == 4 &&
			snap.Gauges["prefetch_capacity"] == 4
	}, 3*time.Second, 10*time.Millisecond)

	// 仅命中 highMsgs 常规背压时停止拉取并保留其余 6 条在 Broker，绝不得调用 PauseFetchTopics。
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 6, fc.pendingCount(0))
	fc.mu.Lock()
	pausesNow := fc.topicPauses
	resumesNow := fc.topicResumes
	pollHist := append([]int(nil), fc.maxPollHistory...)
	fc.mu.Unlock()
	require.Equal(t, 0, pausesNow)
	require.Equal(t, 0, resumesNow)
	require.Zero(t, p.RuntimeMetricSnapshot(context.Background()).Counters["consumer_backpressure_pauses_total"])
	require.Equal(t, []int{4}, pollHist)

	releaseOnce.Do(func() { close(gate) })

	require.Eventually(t, func() bool {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		return n == 10 && committed.Load() == 10
	}, 5*time.Second, 10*time.Millisecond)

	fc.mu.Lock()
	pausesAfter := fc.topicPauses
	resumesAfter := fc.topicResumes
	fc.mu.Unlock()
	require.Equal(t, 0, pausesAfter)
	require.Equal(t, 0, resumesAfter)

	cancel()
	<-runner.done

	snap := p.RuntimeMetricSnapshot(context.Background())
	require.Zero(t, snap.Gauges["prefetched_messages"])
	require.Zero(t, snap.Gauges["queued_work"])
	require.Zero(t, snap.Gauges["prefetch_capacity"])
	require.Zero(t, snap.Gauges["consumer_queued_bytes"])
}

// TestKafkaConsumerRunner_ByteBackpressurePauseAndResume 验证队列字节高/低水位背压暂停与释放恢复。
func TestKafkaConsumerRunner_ByteBackpressurePauseAndResume(t *testing.T) {
	const topic = "test.bytes"
	p := &KafkaProvider{
		providerName: "redpanda",
		connected:    true,
		subs:         map[string]context.CancelFunc{},
		policies:     map[string]LifecyclePolicy{},
	}
	fc := newFakeKafkaConsumerFetchClient(topic)
	ctx, cancel := context.WithCancel(context.Background())

	releaseK1 := make(chan struct{})
	releaseK2 := make(chan struct{})
	var r1Once, r2Once sync.Once
	var processed atomic.Int32

	runner := &kafkaConsumerRunner{
		provider: p,
		subject:  "bytes",
		topic:    topic,
		options: ReliableSubscribeOptions{
			Group:          "g-bytes",
			SharedKeys:     true,
			KeyConcurrency: 2,
			Count:          100,
		},
		highMsgs:    100,
		lowMsgs:     50,
		highBytes:   1000,
		lowBytes:    500,
		sem:         make(chan struct{}, 2),
		fetch:       fc,
		ctx:         ctx,
		cancel:      cancel,
		commitCh:    make(chan struct{}, 1),
		drainCh:     make(chan struct{}, 1),
		done:        make(chan struct{}),
		parts:       make(map[int32]*kafkaPartitionRuntime),
		pausedParts: make(map[int32]bool),
		singleHandle: func(m *Message) error {
			switch len(m.Data) {
			case 600:
				if m.ID == "0-0" {
					<-releaseK1
				} else {
					<-releaseK2
				}
			}
			processed.Add(1)
			return nil
		},
		commitOffsetsSync: func(_ context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
			onDone(nil, nil, okCommitResponse(topic, offsets), nil)
		},
	}
	runner.configureBackpressureLimits(2)
	require.Equal(t, int64(1000), runner.highBytes)
	require.Equal(t, int64(500), runner.lowBytes)

	runner.onAssigned(ctx, nil, map[string][]int32{topic: {0}})
	payload600 := string(bytes.Repeat([]byte("a"), 600))
	payload100 := string(bytes.Repeat([]byte("b"), 100))
	// Key 长度 2B + 256B 固定开销 + 600B 数据 = 858B/条，2 条共 1716B >= 1000B。
	fc.enqueue(0,
		makeConsumerTestRecord(topic, 0, 0, "k1", payload600),
		makeConsumerTestRecord(topic, 0, 1, "k2", payload600),
	)

	go runner.run()
	defer func() {
		r1Once.Do(func() { close(releaseK1) })
		r2Once.Do(func() { close(releaseK2) })
		cancel()
		<-runner.done
	}()

	require.Eventually(t, func() bool {
		fc.mu.Lock()
		pauses := fc.topicPauses
		fc.mu.Unlock()
		return pauses == 1 && p.RuntimeMetricSnapshot(context.Background()).Gauges["consumer_queued_bytes"] == 1716
	}, 3*time.Second, 10*time.Millisecond)

	// 暂停期间再放入第 3 条消息，不应立即被拉取。
	fc.enqueue(0, makeConsumerTestRecord(topic, 0, 2, "k3", payload100))
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, fc.pendingCount(0))

	// 释放 k1 后剩 858B > lowBytes(500B)，必须维持暂停状态。
	r1Once.Do(func() { close(releaseK1) })
	require.Eventually(t, func() bool {
		return p.RuntimeMetricSnapshot(context.Background()).Gauges["consumer_queued_bytes"] == 858
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	fc.mu.Lock()
	require.Equal(t, 0, fc.topicResumes)
	fc.mu.Unlock()

	// 释放 k2 后降至 0B <= 500B，恢复并消费第 3 条消息。
	r2Once.Do(func() { close(releaseK2) })
	require.Eventually(t, func() bool {
		return processed.Load() == 3
	}, 3*time.Second, 10*time.Millisecond)

	cancel()
	<-runner.done
	require.Zero(t, p.RuntimeMetricSnapshot(context.Background()).Gauges["consumer_queued_bytes"])
}

// TestKafkaConsumerRunner_PoisonKeyBackoffLoggingAndPartitionIsolation 验证无 DLQ 退避递增、脱敏告警日志、单分区隔离与健康分区并行消费、及自愈恢复。
func TestKafkaConsumerRunner_PoisonKeyBackoffLoggingAndPartitionIsolation(t *testing.T) {
	t.Run("exponential backoff without 300ms infinite loop", func(t *testing.T) {
		require.Equal(t, 25*time.Millisecond, kafkaRetryDelay(nil, 1))
		require.Equal(t, 100*time.Millisecond, kafkaRetryDelay(nil, 2))
		require.Equal(t, 250*time.Millisecond, kafkaRetryDelay(nil, 3))
		require.Equal(t, 500*time.Millisecond, kafkaRetryDelay(nil, 4))
		require.Equal(t, 1*time.Second, kafkaRetryDelay(nil, 5))
		require.Equal(t, 30*time.Second, kafkaRetryDelay(nil, 10))
		require.Equal(t, 30*time.Second, kafkaRetryDelay(nil, 25))

		custom := []time.Duration{10 * time.Millisecond, 50 * time.Millisecond}
		require.Equal(t, 10*time.Millisecond, kafkaRetryDelay(custom, 1))
		require.Equal(t, 50*time.Millisecond, kafkaRetryDelay(custom, 2))
		require.Equal(t, 100*time.Millisecond, kafkaRetryDelay(custom, 3))
		require.Equal(t, 200*time.Millisecond, kafkaRetryDelay(custom, 4))
		require.Equal(t, 30*time.Second, kafkaRetryDelay(custom, 20))
	})

	t.Run("poison key logging, barrier, partition isolation, healthy partition progress, and recovery", func(t *testing.T) {
		logBuf := &lockedLogBuffer{}
		prev := logx.Reset()
		logx.SetWriter(logx.NewWriter(logBuf))
		defer func() {
			logx.Reset()
			if prev != nil {
				logx.SetWriter(prev)
			}
		}()

		const topic = "test.poison"
		p := &KafkaProvider{
			providerName: "redpanda",
			connected:    true,
			subs:         map[string]context.CancelFunc{},
			policies:     map[string]LifecyclePolicy{},
		}
		fc := newFakeKafkaConsumerFetchClient(topic)
		ctx, cancel := context.WithCancel(context.Background())

		var poisonFixed atomic.Bool
		var mu sync.Mutex
		p0Committed := int64(-1)
		p1Committed := int64(-1)
		var p0Done []string
		var p1Done []string

		runner := &kafkaConsumerRunner{
			provider: p,
			subject:  "positions.position.updated",
			topic:    topic,
			options: ReliableSubscribeOptions{
				Group:          "positions",
				SharedKeys:     true,
				KeyConcurrency: 2,
				Count:          4,
				lifecycle: &LifecyclePolicy{
					Retry: RetryPolicy{
						Backoff: []time.Duration{5 * time.Millisecond, 10 * time.Millisecond},
					},
				},
			},
			maxBatch:        1,
			poisonThreshold: 3,
			failureLogEvery: time.Hour,
			retryDelayFn: func(backoff []time.Duration, attempt int) time.Duration {
				// 校验配置 Backoff 确实透传进了批处理重试路径；测试用较短延迟加速重试循环。
				require.Len(t, backoff, 2)
				return 10 * time.Millisecond
			},
			sem:         make(chan struct{}, 2),
			fetch:       fc,
			ctx:         ctx,
			cancel:      cancel,
			commitCh:    make(chan struct{}, 1),
			drainCh:     make(chan struct{}, 1),
			done:        make(chan struct{}),
			parts:       make(map[int32]*kafkaPartitionRuntime),
			pausedParts: make(map[int32]bool),
			commitOffsetsSync: func(_ context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
				mu.Lock()
				if eo, ok := offsets[topic][0]; ok {
					p0Committed = eo.Offset
				}
				if eo, ok := offsets[topic][1]; ok {
					p1Committed = eo.Offset
				}
				mu.Unlock()
				onDone(nil, nil, okCommitResponse(topic, offsets), nil)
			},
		}
		runner.batchHandle = func(_ context.Context, key string, msgs []*Message) error {
			for _, m := range msgs {
				if key == "user:secret-poison-1" && string(m.Data) == "poison-secret-payload" && !poisonFixed.Load() {
					return errors.New("secret=abc token=xyz failed")
				}
			}
			mu.Lock()
			for _, m := range msgs {
				if key == "user:secret-poison-1" || key == "p0-healthy" {
					p0Done = append(p0Done, string(m.Data))
				} else {
					p1Done = append(p1Done, string(m.Data))
				}
			}
			mu.Unlock()
			return nil
		}
		runner.configureBackpressureLimits(2)
		runner.onAssigned(ctx, nil, map[string][]int32{topic: {0, 1}})

		// P0 写入首条毒丸 + 同 key 后续消息（验证失败屏障）+ 足够多健康消息触发 partPendingHigh(8) 隔离。
		fc.enqueue(0,
			makeConsumerTestRecord(topic, 0, 0, "user:secret-poison-1", "poison-secret-payload"),
			makeConsumerTestRecord(topic, 0, 1, "user:secret-poison-1", "poison-follower-should-wait"),
		)
		for i := int64(2); i < 10; i++ {
			fc.enqueue(0, makeConsumerTestRecord(topic, 0, i, "p0-healthy", fmt.Sprintf("p0-ok-%d", i)))
		}

		go runner.run()
		defer func() {
			poisonFixed.Store(true)
			cancel()
			<-runner.done
		}()

		// 确认进入毒丸阻塞态且仅暂停了 P0，日志脱敏无敏感文本。
		require.Eventually(t, func() bool {
			fc.mu.Lock()
			p0Paused := fc.pausedPartitions[0]
			p1Paused := fc.pausedPartitions[1]
			fc.mu.Unlock()
			snap := p.RuntimeMetricSnapshot(context.Background())
			return p0Paused && !p1Paused &&
				snap.Gauges["blocked_keys"] == 1 &&
				snap.Gauges["consumer_paused_partitions"] == 1 &&
				snap.Counters["consumer_partition_isolation_pauses_total"] >= 1
		}, 5*time.Second, 10*time.Millisecond)

		logsNow := logBuf.String()
		require.Contains(t, logsNow, "mq_kafka_reliable_handler_failed")
		require.Contains(t, logsNow, "mq_kafka_reliable_poison_key_blocked")
		require.Contains(t, logsNow, "mq_kafka_reliable_partition_paused")
		require.NotContains(t, logsNow, "user:secret-poison-1")
		require.NotContains(t, logsNow, "poison-secret-payload")
		require.NotContains(t, logsNow, "secret=abc")
		require.NotContains(t, logsNow, "token=xyz")

		// 验证同 key 失败屏障与 P0 位点绝对不越过 0。
		mu.Lock()
		for _, v := range p0Done {
			require.NotEqual(t, "poison-follower-should-wait", v)
		}
		require.Equal(t, int64(-1), p0Committed)
		mu.Unlock()

		// 再向 P0 追加一条消息（因 P0 已隔离暂停必须滞留 Broker），同时向健康分区 P1 发消息，验证 P1 照常全速推进！
		p0PendingBeforeExtra := fc.pendingCount(0)
		fc.enqueue(0, makeConsumerTestRecord(topic, 0, 10, "p0-healthy", "p0-after-pause"))
		for i := int64(0); i < 5; i++ {
			fc.enqueue(1, makeConsumerTestRecord(topic, 1, i, fmt.Sprintf("p1-k%d", i%2), fmt.Sprintf("p1-ok-%d", i)))
		}

		require.Eventually(t, func() bool {
			mu.Lock()
			c1 := p1Committed
			n1 := len(p1Done)
			mu.Unlock()
			return n1 == 5 && c1 == 5
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, p0PendingBeforeExtra+1, fc.pendingCount(0), "已隔离分区 P0 的后续新消息在恢复前不得被拉取")

		// 解除毒丸故障，验证自愈恢复日志、解除 P0 暂停、排空剩余消息并推进 P0 committed offset。
		poisonFixed.Store(true)
		require.Eventually(t, func() bool {
			mu.Lock()
			c0 := p0Committed
			n0 := len(p0Done)
			mu.Unlock()
			fc.mu.Lock()
			p0Paused := fc.pausedPartitions[0]
			fc.mu.Unlock()
			snap := p.RuntimeMetricSnapshot(context.Background())
			return !p0Paused && n0 == 11 && c0 == 11 &&
				snap.Gauges["blocked_keys"] == 0 &&
				snap.Gauges["consumer_paused_partitions"] == 0
		}, 5*time.Second, 10*time.Millisecond)

		logsAfter := logBuf.String()
		require.Contains(t, logsAfter, "mq_kafka_reliable_key_recovered")
		require.Contains(t, logsAfter, "mq_kafka_reliable_partition_resumed")
	})
}

// TestKafkaConsumerRunner_StopFnCommitsInflightTailBeforeClientClose 验证 stopFn 等待在途 handler 完成并同步提交尾部位点后才关闭客户端。
func TestKafkaConsumerRunner_StopFnCommitsInflightTailBeforeClientClose(t *testing.T) {
	const topic = "test.stop.race"
	p := &KafkaProvider{
		providerName: "redpanda",
		connected:    true,
		subs:         map[string]context.CancelFunc{},
		policies:     map[string]LifecyclePolicy{},
	}
	fc := newFakeKafkaConsumerFetchClient(topic)
	ctx, cancel := context.WithCancel(context.Background())

	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var committedOffsets []int64
	var commitSawValidCtx atomic.Bool
	var commitHasDeadline atomic.Bool
	var mu sync.Mutex

	runner := &kafkaConsumerRunner{
		provider: p,
		subject:  "stop.tail",
		topic:    topic,
		options: ReliableSubscribeOptions{
			Group:          "g-stop",
			SharedKeys:     true,
			KeyConcurrency: 1,
			Count:          4,
		},
		maxBatch:    1,
		sem:         make(chan struct{}, 1),
		fetch:       fc,
		ctx:         ctx,
		cancel:      cancel,
		commitCh:    make(chan struct{}, 1),
		drainCh:     make(chan struct{}, 1),
		done:        make(chan struct{}),
		parts:       make(map[int32]*kafkaPartitionRuntime),
		pausedParts: make(map[int32]bool),
		commitOffsetsSync: func(commitCtx context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
			if eo, ok := offsets[topic][0]; ok {
				if eo.Offset == 2 {
					if commitCtx.Err() == nil {
						commitSawValidCtx.Store(true)
					}
					if _, hasDeadline := commitCtx.Deadline(); hasDeadline {
						commitHasDeadline.Store(true)
					}
				}
				fc.mu.Lock()
				fc.timeline = append(fc.timeline, fmt.Sprintf("commit:%d", eo.Offset))
				fc.mu.Unlock()
				mu.Lock()
				committedOffsets = append(committedOffsets, eo.Offset)
				mu.Unlock()
			}
			onDone(nil, nil, okCommitResponse(topic, offsets), nil)
		},
	}
	runner.batchHandle = func(_ context.Context, _ string, msgs []*Message) error {
		if msgs[0].ID == "0-1" {
			close(inFlightEntered)
			<-releaseInFlight
		}
		return nil
	}
	runner.configureBackpressureLimits(1)
	runner.onAssigned(ctx, nil, map[string][]int32{topic: {0}})
	fc.enqueue(0,
		makeConsumerTestRecord(topic, 0, 0, "k1", "m0"),
		makeConsumerTestRecord(topic, 0, 1, "k1", "m1"),
	)

	stopFn := func() {
		cancel()
		<-runner.done
	}
	go runner.run()

	select {
	case <-inFlightEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待在途消息进入 handler 超时")
	}

	stopReturned := make(chan struct{})
	go func() {
		stopFn()
		close(stopReturned)
	}()

	// 在途 handler 尚未释放前，绝不得调用 fc.Close() 或提前返回 stopFn。
	time.Sleep(80 * time.Millisecond)
	require.False(t, fc.closed.Load())
	select {
	case <-stopReturned:
		t.Fatal("在途 handler 与最终位点提交完成前 stopFn 不得返回")
	default:
	}

	close(releaseInFlight)
	select {
	case <-stopReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("stopFn 未能在合理时间内返回")
	}

	require.True(t, fc.closed.Load())
	require.True(t, commitSawValidCtx.Load(), "停机同步提交必须使用未取消上下文")
	require.True(t, commitHasDeadline.Load(), "停机同步提交必须带有有界超时")

	mu.Lock()
	require.NotEmpty(t, committedOffsets)
	require.Equal(t, int64(2), committedOffsets[len(committedOffsets)-1])
	mu.Unlock()

	fc.mu.Lock()
	commitIdx := -1
	closeIdx := -1
	for i, item := range fc.timeline {
		if item == "commit:2" {
			commitIdx = i
		}
		if item == "close" {
			closeIdx = i
		}
	}
	fc.mu.Unlock()
	require.NotEqual(t, -1, commitIdx, "必须提交在途完成后的尾部位点 2")
	require.NotEqual(t, -1, closeIdx, "必须关闭 fetch client")
	require.Less(t, commitIdx, closeIdx, "最终位点提交必须严格发生在 client.Close 之前")

	snap := p.RuntimeMetricSnapshot(context.Background())
	require.Zero(t, snap.Gauges["prefetched_messages"])
	require.Zero(t, snap.Gauges["prefetch_capacity"])
}

// TestKafkaConsumerRunner_OnRevokedCleansPauseAndAccounting 验证分区撤销时清理暂停状态、账本统计并提交已完成位点。
func TestKafkaConsumerRunner_OnRevokedCleansPauseAndAccounting(t *testing.T) {
	const topic = "test.revoke"
	p := &KafkaProvider{
		providerName: "redpanda",
		connected:    true,
		subs:         map[string]context.CancelFunc{},
		policies:     map[string]LifecyclePolicy{},
	}
	fc := newFakeKafkaConsumerFetchClient(topic)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var revokedCommit atomic.Int64
	runner := &kafkaConsumerRunner{
		provider:    p,
		subject:     "revoke",
		topic:       topic,
		options:     ReliableSubscribeOptions{Group: "g-revoke"},
		sem:         make(chan struct{}, 1),
		fetch:       fc,
		ctx:         ctx,
		cancel:      cancel,
		commitCh:    make(chan struct{}, 1),
		drainCh:     make(chan struct{}, 1),
		parts:       make(map[int32]*kafkaPartitionRuntime),
		pausedParts: make(map[int32]bool),
		commitOffsetsSync: func(_ context.Context, offsets map[string]map[int32]kgo.EpochOffset, _ func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
			if eo, ok := offsets[topic][0]; ok {
				revokedCommit.Store(eo.Offset)
			}
		},
	}
	runner.onAssigned(ctx, nil, map[string][]int32{topic: {0}})
	pr := runner.parts[0]
	pr.tracker.enqueueBatch([]*kgo.Record{{Offset: 0}, {Offset: 1}, {Offset: 2}})
	require.True(t, pr.tracker.markDoneOffsets([]int64{0}))
	runner.addPartitionQueued(pr, 2, 2048)
	kq := &kafkaKeyQueue{key: "k-poison"}
	require.True(t, runner.setKeyBlocked(pr, kq, true))
	require.True(t, runner.pausePartition(fc, 0, "head_of_line_blocked", 2, 1, 1))

	runner.onRevoked(ctx, nil, map[string][]int32{topic: {0}})

	require.Equal(t, int64(1), revokedCommit.Load())
	fc.mu.Lock()
	require.False(t, fc.pausedPartitions[0])
	require.Equal(t, [][]int32{{0}}, fc.resumePartHistory)
	fc.mu.Unlock()

	snap := p.RuntimeMetricSnapshot(context.Background())
	require.Zero(t, snap.Gauges["prefetched_messages"])
	require.Zero(t, snap.Gauges["consumer_queued_bytes"])
	require.Zero(t, snap.Gauges["blocked_keys"])
	require.Zero(t, snap.Gauges["consumer_paused_partitions"])
}

// TestKafkaConsumerRunner_HighMsgsBackpressureDoesNotPauseTopic 验证仅命中 highMsgs 常规背压时
// 停止调用 PollRecords（保持滞回），但绝不调用 PauseFetchTopics，避免触发 franz-go 丢弃 bufferedFetches。
func TestKafkaConsumerRunner_HighMsgsBackpressureDoesNotPauseTopic(t *testing.T) {
	const topic = "test.highmsgs.nopause"
	p := &KafkaProvider{
		providerName: "redpanda",
		connected:    true,
		subs:         map[string]context.CancelFunc{},
		policies:     map[string]LifecyclePolicy{},
	}
	fc := newFakeKafkaConsumerFetchClient(topic)

	ctx, cancel := context.WithCancel(context.Background())
	gateK0 := make(chan struct{})
	gateRest := make(chan struct{})
	var r0Once, restOnce sync.Once
	var processed atomic.Int32

	runner := &kafkaConsumerRunner{
		provider: p,
		subject:  "highmsgs",
		topic:    topic,
		options: ReliableSubscribeOptions{
			Group:          "g-highmsgs",
			SharedKeys:     true,
			KeyConcurrency: 4,
			Count:          4,
		},
		maxBatch:    1,
		highBytes:   64 << 20,
		lowBytes:    32 << 20,
		sem:         make(chan struct{}, 4),
		fetch:       fc,
		ctx:         ctx,
		cancel:      cancel,
		commitCh:    make(chan struct{}, 1),
		drainCh:     make(chan struct{}, 1),
		done:        make(chan struct{}),
		parts:       make(map[int32]*kafkaPartitionRuntime),
		pausedParts: make(map[int32]bool),
		commitOffsetsSync: func(_ context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error)) {
			onDone(nil, nil, okCommitResponse(topic, offsets), nil)
		},
	}
	runner.batchHandle = func(hctx context.Context, key string, msgs []*Message) error {
		switch msgs[0].ID {
		case "0-0":
			select {
			case <-gateK0:
			case <-hctx.Done():
				return hctx.Err()
			}
		case "0-1", "0-2", "0-3":
			select {
			case <-gateRest:
			case <-hctx.Done():
				return hctx.Err()
			}
		}
		processed.Add(int32(len(msgs)))
		return nil
	}
	runner.configureBackpressureLimits(4)
	require.Equal(t, int64(4), runner.highMsgs)
	require.Equal(t, int64(2), runner.lowMsgs)

	runner.onAssigned(ctx, nil, map[string][]int32{topic: {0}})
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("k%d", i)
		fc.enqueue(0, makeConsumerTestRecord(topic, 0, int64(i), key, fmt.Sprintf("%s-%d", key, i)))
	}

	go runner.run()
	defer func() {
		r0Once.Do(func() { close(gateK0) })
		restOnce.Do(func() { close(gateRest) })
		cancel()
		<-runner.done
	}()

	require.Eventually(t, func() bool {
		snap := p.RuntimeMetricSnapshot(context.Background())
		return snap.Gauges["prefetched_messages"] == 4
	}, 3*time.Second, 10*time.Millisecond)

	// 命中 highMsgs 后停止拉取（其余 6 条滞留），且绝不得调用 PauseFetchTopics。
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 6, fc.pendingCount(0))
	fc.mu.Lock()
	pausesNow := fc.topicPauses
	resumesNow := fc.topicResumes
	fc.mu.Unlock()
	require.Equal(t, 0, pausesNow, "highMsgs 常规背压不得调用 PauseFetchTopics")
	require.Equal(t, 0, resumesNow, "highMsgs 常规背压不得调用 ResumeFetchTopics")
	require.Zero(t, p.RuntimeMetricSnapshot(context.Background()).Counters["consumer_backpressure_pauses_total"])

	// 仅放行 k0（4->3，仍高于 lowMsgs=2）时必须维持等待，不提前拉取。
	r0Once.Do(func() { close(gateK0) })
	require.Eventually(t, func() bool {
		return p.RuntimeMetricSnapshot(context.Background()).Gauges["prefetched_messages"] == 3
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	require.Equal(t, 6, fc.pendingCount(0), "尚未降至 lowMsgs 以下前不应恢复拉取")

	// 放行其余消息后降至 <= lowMsgs，恢复拉取并消费全部 10 条，全程零次 PauseFetchTopics。
	restOnce.Do(func() { close(gateRest) })
	require.Eventually(t, func() bool { return processed.Load() == 10 }, 5*time.Second, 10*time.Millisecond)
	fc.mu.Lock()
	pausesAfter := fc.topicPauses
	resumesAfter := fc.topicResumes
	fc.mu.Unlock()
	require.Equal(t, 0, pausesAfter)
	require.Equal(t, 0, resumesAfter)
}

// TestKafkaConsumerFetchSettings_ConfigAndEnvOverrides 验证 consumer fetch 默认值、配置覆盖、环境变量覆盖与非法值忽略。
func TestKafkaConsumerFetchSettings_ConfigAndEnvOverrides(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv(envKafkaFetchMaxBytes, "")
		t.Setenv(envKafkaFetchMaxPartitionBytes, "")
		t.Setenv(envKafkaFetchMaxWait, "")
		t.Setenv(envKafkaMaxConcurrentFetches, "")
		got := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{})
		require.Equal(t, int32(16<<20), got.fetchMaxBytes)
		require.Equal(t, int32(1<<20), got.fetchMaxPartitionBytes)
		require.Equal(t, 500*time.Millisecond, got.fetchMaxWait)
		require.Equal(t, 0, got.maxConcurrentFetches)
	})

	t.Run("config overrides defaults and clamps sub-10ms wait", func(t *testing.T) {
		t.Setenv(envKafkaFetchMaxBytes, "")
		t.Setenv(envKafkaFetchMaxPartitionBytes, "")
		t.Setenv(envKafkaFetchMaxWait, "")
		t.Setenv(envKafkaMaxConcurrentFetches, "")
		got := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{
			FetchMaxBytes:          8 << 20,
			FetchMaxPartitionBytes: 512 << 10,
			FetchMaxWait:           250 * time.Millisecond,
			MaxConcurrentFetches:   3,
		})
		require.Equal(t, int32(8<<20), got.fetchMaxBytes)
		require.Equal(t, int32(512<<10), got.fetchMaxPartitionBytes)
		require.Equal(t, 250*time.Millisecond, got.fetchMaxWait)
		require.Equal(t, 3, got.maxConcurrentFetches)

		clamped := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{
			FetchMaxWait: 2 * time.Millisecond,
		})
		require.Equal(t, 10*time.Millisecond, clamped.fetchMaxWait)
	})

	t.Run("env overrides config, supports auto/unbounded, and ignores invalid values", func(t *testing.T) {
		t.Setenv(envKafkaFetchMaxBytes, "4194304")
		t.Setenv(envKafkaFetchMaxPartitionBytes, "262144")
		t.Setenv(envKafkaFetchMaxWait, "200ms")
		t.Setenv(envKafkaMaxConcurrentFetches, "4")
		got := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{
			FetchMaxBytes:          8 << 20,
			FetchMaxPartitionBytes: 512 << 10,
			FetchMaxWait:           750 * time.Millisecond,
			MaxConcurrentFetches:   1,
		})
		require.Equal(t, int32(4194304), got.fetchMaxBytes)
		require.Equal(t, int32(262144), got.fetchMaxPartitionBytes)
		require.Equal(t, 200*time.Millisecond, got.fetchMaxWait)
		require.Equal(t, 4, got.maxConcurrentFetches)

		for _, autoVal := range []string{"auto", "UNBOUNDED"} {
			t.Setenv(envKafkaMaxConcurrentFetches, autoVal)
			autoGot := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{
				MaxConcurrentFetches: 2,
			})
			require.Equal(t, 0, autoGot.maxConcurrentFetches, "value=%s", autoVal)
		}

		// 验证默认配置（无环境变量）与自定义配置均可成功构建 kgo.Client。
		t.Setenv(envKafkaFetchMaxBytes, "")
		t.Setenv(envKafkaFetchMaxPartitionBytes, "")
		t.Setenv(envKafkaFetchMaxWait, "")
		t.Setenv(envKafkaMaxConcurrentFetches, "")
		defaultOpts := buildKafkaConsumerClientOpts(
			[]string{"127.0.0.1:19092"},
			"test.topic",
			"test-group",
			kgo.NewOffset().AtStart(),
			config.KafkaMQConfig{},
			nil,
		)
		defaultCl, err := kgo.NewClient(defaultOpts...)
		require.NoError(t, err)
		defaultCl.Close()

		customOpts := buildKafkaConsumerClientOpts(
			[]string{"127.0.0.1:19092"},
			"test.topic",
			"test-group",
			kgo.NewOffset().AtStart(),
			config.KafkaMQConfig{
				FetchMaxBytes:          8 << 20,
				FetchMaxPartitionBytes: 512 << 10,
				FetchMaxWait:           250 * time.Millisecond,
				MaxConcurrentFetches:   3,
			},
			nil,
		)
		customCl, err := kgo.NewClient(customOpts...)
		require.NoError(t, err)
		customCl.Close()

		t.Setenv(envKafkaFetchMaxBytes, "not-a-number")
		t.Setenv(envKafkaFetchMaxPartitionBytes, "-10")
		for _, badWait := range []string{"5ms", "not-a-duration", "-1s"} {
			t.Setenv(envKafkaFetchMaxWait, badWait)
			for _, badConcurrency := range []string{"0", "-1", "bad"} {
				t.Setenv(envKafkaMaxConcurrentFetches, badConcurrency)
				fallback := resolveKafkaConsumerFetchSettings(config.KafkaMQConfig{
					FetchMaxBytes:          8 << 20,
					FetchMaxPartitionBytes: 512 << 10,
					FetchMaxWait:           750 * time.Millisecond,
					MaxConcurrentFetches:   3,
				})
				require.Equal(t, int32(8<<20), fallback.fetchMaxBytes)
				require.Equal(t, int32(512<<10), fallback.fetchMaxPartitionBytes)
				require.Equal(t, 750*time.Millisecond, fallback.fetchMaxWait, "badWait=%s", badWait)
				require.Equal(t, 3, fallback.maxConcurrentFetches, "badConcurrency=%s", badConcurrency)
			}
		}
	})
}
