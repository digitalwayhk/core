// 本文件验证 Kafka 消费者连续前缀位点提交的自适应合并节流、串行同步提交、错误恢复脏标记与停机最终提交。
package mq

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// TestKafkaConsumerRunner_CoalescesCommitStormAndSerializesRPC 验证高频完成通知会立即触发首包提交并将突发请求合并为串行有限次同步提交。
func TestKafkaConsumerRunner_CoalescesCommitStormAndSerializesRPC(t *testing.T) {
	provider := &KafkaProvider{}
	tracker := newKafkaPartitionTracker("test.commits", 0)
	records := make([]*kgo.Record, 2001)
	for i := range records {
		records[i] = &kgo.Record{Offset: int64(i)}
	}
	tracker.enqueueBatch(records)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var inflight atomic.Int64
	var maxInflight atomic.Int64
	var calls atomic.Int64
	var lastCommitted atomic.Int64
	var firstCommitOnce sync.Once
	firstCommitted := make(chan time.Time, 1)

	runner := &kafkaConsumerRunner{
		provider: provider,
		topic:    "test.commits",
		ctx:      ctx,
		cancel:   cancel,
		commitCh: make(chan struct{}, 1),
		parts: map[int32]*kafkaPartitionRuntime{
			0: {tracker: tracker},
		},
		commitOffsetsSync: func(
			commitCtx context.Context,
			offsets map[string]map[int32]kgo.EpochOffset,
			onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
		) {
			require.NoError(t, commitCtx.Err())
			cur := inflight.Add(1)
			for old := maxInflight.Load(); cur > old && !maxInflight.CompareAndSwap(old, cur); old = maxInflight.Load() {
			}
			time.Sleep(5 * time.Millisecond)
			calls.Add(1)
			if eo, ok := offsets["test.commits"][0]; ok {
				lastCommitted.Store(eo.Offset)
				firstCommitOnce.Do(func() {
					firstCommitted <- time.Now()
				})
			}
			inflight.Add(-1)
			onDone(nil, nil, &kmsg.OffsetCommitResponse{
				Topics: []kmsg.OffsetCommitResponseTopic{
					{
						Topic: "test.commits",
						Partitions: []kmsg.OffsetCommitResponseTopicPartition{
							{Partition: 0, ErrorCode: 0},
						},
					},
				},
			}, nil)
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.runCommitLoop()
	}()

	started := time.Now()
	require.True(t, tracker.markDoneOffsets([]int64{0}))
	runner.notifyCommit()

	select {
	case committedAt := <-firstCommitted:
		require.Less(t, committedAt.Sub(started), 80*time.Millisecond, "首条完成通知应立即提交而非等待 100ms 周期定时器")
	case <-time.After(2 * time.Second):
		t.Fatal("首条位点提交超时")
	}

	for i := int64(1); i <= 2000; i++ {
		if tracker.markDoneOffsets([]int64{i}) {
			runner.notifyCommit()
		}
	}

	require.Eventually(t, func() bool {
		return lastCommitted.Load() == 2001 && !tracker.isDirty()
	}, 3*time.Second, 5*time.Millisecond)

	cancel()
	<-done

	require.Equal(t, int64(1), maxInflight.Load(), "同一时刻最多只能有 1 个在途同步提交 RPC")
	require.Less(t, calls.Load(), int64(50), "2000 次完成通知应通过 25ms 自适应窗口合并")
	require.Equal(t, int64(2001), lastCommitted.Load())
	require.False(t, tracker.isDirty())
	require.Zero(t, provider.deliveryMetrics.ackFailed.Load())
	require.Equal(t, calls.Load(), provider.deliveryMetrics.acked.Load())
}

// TestKafkaConsumerRunner_RestoresDirtyOnCommitErrorAndRetries 验证整包提交失败及单分区错误码非零时恢复脏标记并在后续周期重试。
func TestKafkaConsumerRunner_RestoresDirtyOnCommitErrorAndRetries(t *testing.T) {
	provider := &KafkaProvider{}
	p0 := newKafkaPartitionTracker("test.retry", 0)
	p1 := newKafkaPartitionTracker("test.retry", 1)
	p0.enqueueBatch([]*kgo.Record{{Offset: 10}})
	p1.enqueueBatch([]*kgo.Record{{Offset: 20}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempt atomic.Int32
	var mu sync.Mutex
	var recorded [][]int32

	runner := &kafkaConsumerRunner{
		provider: provider,
		topic:    "test.retry",
		ctx:      ctx,
		cancel:   cancel,
		commitCh: make(chan struct{}, 1),
		parts: map[int32]*kafkaPartitionRuntime{
			0: {tracker: p0},
			1: {tracker: p1},
		},
		commitOffsetsSync: func(
			_ context.Context,
			offsets map[string]map[int32]kgo.EpochOffset,
			onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
		) {
			partMap := offsets["test.retry"]
			var parts []int32
			for part := range partMap {
				parts = append(parts, part)
			}
			mu.Lock()
			recorded = append(recorded, parts)
			mu.Unlock()

			switch attempt.Add(1) {
			case 1:
				onDone(nil, nil, nil, errors.New("broker unavailable"))
			case 2:
				onDone(nil, nil, &kmsg.OffsetCommitResponse{
					Topics: []kmsg.OffsetCommitResponseTopic{
						{
							Topic: "test.retry",
							Partitions: []kmsg.OffsetCommitResponseTopicPartition{
								{Partition: 0, ErrorCode: 0},
								{Partition: 1, ErrorCode: 16},
							},
						},
					},
				}, nil)
			default:
				partsResp := make([]kmsg.OffsetCommitResponseTopicPartition, 0, len(partMap))
				for part := range partMap {
					partsResp = append(partsResp, kmsg.OffsetCommitResponseTopicPartition{
						Partition: part,
						ErrorCode: 0,
					})
				}
				onDone(nil, nil, &kmsg.OffsetCommitResponse{
					Topics: []kmsg.OffsetCommitResponseTopic{
						{
							Topic:      "test.retry",
							Partitions: partsResp,
						},
					},
				}, nil)
			}
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.runCommitLoop()
	}()

	require.True(t, p0.markDoneOffsets([]int64{10}))
	require.True(t, p1.markDoneOffsets([]int64{20}))
	runner.notifyCommit()

	require.Eventually(t, func() bool {
		return attempt.Load() >= 3 && !p0.isDirty() && !p1.isDirty()
	}, 3*time.Second, 10*time.Millisecond)

	// 在取消前校验前三次提交精确计数（停机最终 flushCommits(true) 会再执行一次幂等 peekCommit 提交）。
	require.Equal(t, int64(2), provider.deliveryMetrics.ackFailed.Load())
	require.Equal(t, int64(2), provider.deliveryMetrics.acked.Load())

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(recorded), 3)
	require.ElementsMatch(t, []int32{0, 1}, recorded[0])
	require.ElementsMatch(t, []int32{0, 1}, recorded[1])
	require.Equal(t, []int32{1}, recorded[2], "分区 0 成功后不得重复重试，只重试失败的分区 1")
	require.Equal(t, int64(2), provider.deliveryMetrics.ackFailed.Load())
}

// TestKafkaConsumerRunner_RestoreDirtyIfUnchangedBounds 验证仅当水位未继续推进时才恢复 dirty 标记。
func TestKafkaConsumerRunner_RestoreDirtyIfUnchangedBounds(t *testing.T) {
	tracker := newKafkaPartitionTracker("test.bounds", 0)
	tracker.restoreDirtyIfUnchanged(kgo.EpochOffset{Offset: 0})
	require.False(t, tracker.isDirty())

	tracker.enqueueBatch([]*kgo.Record{{Offset: 0}, {Offset: 1}})
	require.True(t, tracker.markDoneOffsets([]int64{0}))

	eo, ok := tracker.takeCommit()
	require.True(t, ok)
	require.Equal(t, int64(1), eo.Offset)
	require.False(t, tracker.isDirty())

	tracker.restoreDirtyIfUnchanged(eo)
	require.True(t, tracker.isDirty())

	_, ok = tracker.takeCommit()
	require.True(t, ok)
	require.True(t, tracker.markDoneOffsets([]int64{1}))
	eo2, ok := tracker.takeCommit()
	require.True(t, ok)
	require.Equal(t, int64(2), eo2.Offset)
	require.False(t, tracker.isDirty())

	// 旧位点 1 的迟到失败不得重新污染已提交到位点 2 的干净状态
	tracker.restoreDirtyIfUnchanged(eo)
	require.False(t, tracker.isDirty())
}

// TestKafkaConsumerRunner_ShutdownPerformsFinalSyncCommit 验证上下文取消后仍使用独立 3s 超时上下文执行最终同步提交。
func TestKafkaConsumerRunner_ShutdownPerformsFinalSyncCommit(t *testing.T) {
	provider := &KafkaProvider{}
	tracker := newKafkaPartitionTracker("test.shutdown", 0)
	tracker.enqueueBatch([]*kgo.Record{{Offset: 0}, {Offset: 1}})

	ctx, cancel := context.WithCancel(context.Background())

	var lastCommitted atomic.Int64
	var shutdownCommitSawValidCtx atomic.Bool
	var shutdownCommitHasDeadline atomic.Bool

	runner := &kafkaConsumerRunner{
		provider: provider,
		topic:    "test.shutdown",
		ctx:      ctx,
		cancel:   cancel,
		commitCh: make(chan struct{}, 1),
		parts: map[int32]*kafkaPartitionRuntime{
			0: {tracker: tracker},
		},
		commitOffsetsSync: func(
			commitCtx context.Context,
			offsets map[string]map[int32]kgo.EpochOffset,
			onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
		) {
			if eo, ok := offsets["test.shutdown"][0]; ok {
				if ctx.Err() != nil {
					if commitCtx.Err() == nil {
						shutdownCommitSawValidCtx.Store(true)
					}
					if _, hasDeadline := commitCtx.Deadline(); hasDeadline {
						shutdownCommitHasDeadline.Store(true)
					}
				}
				lastCommitted.Store(eo.Offset)
			}
			onDone(nil, nil, &kmsg.OffsetCommitResponse{
				Topics: []kmsg.OffsetCommitResponseTopic{
					{
						Topic: "test.shutdown",
						Partitions: []kmsg.OffsetCommitResponseTopicPartition{
							{Partition: 0, ErrorCode: 0},
						},
					},
				},
			}, nil)
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.runCommitLoop()
	}()

	require.True(t, tracker.markDoneOffsets([]int64{0}))
	runner.notifyCommit()
	require.Eventually(t, func() bool {
		return lastCommitted.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)

	// 在 25ms 节流窗口内完成第二条消息并立即触发停机取消
	require.True(t, tracker.markDoneOffsets([]int64{1}))
	runner.notifyCommit()
	cancel()
	<-done

	require.Equal(t, int64(2), lastCommitted.Load())
	require.True(t, shutdownCommitSawValidCtx.Load(), "停机最终提交不得使用已取消的 runner ctx")
	require.True(t, shutdownCommitHasDeadline.Load(), "停机最终提交必须带有 3s 有界超时")
}
