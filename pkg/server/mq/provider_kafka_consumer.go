// 本文件实现基于 franz-go 的可靠/有序/同键并发/同键批量 Kafka/Redpanda 消费者：
// - 手动禁用自动提交，按 (topic, partition) 跟踪连续已确认前缀位点（绝不跨越未完成消息提交）；
// - 同 OrderingKey 严格串行、失败阻塞同键（或有界重试后投递 DLQ）；不同 OrderingKey 在并发配额内并行且互不阻塞；
// - 原组同键批量交付（SubscribeSharedKeyBatchReliable）一次性弹出连续前缀并整批确认后推进水位。
package mq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type kafkaOffsetSlot struct {
	offset int64
	epoch  int32
	done   bool
}

// kafkaPartitionTracker 按单调滑窗跟踪分区内连续已完成位点，仅推进连续前缀。
type kafkaPartitionTracker struct {
	mu         sync.Mutex
	topic      string
	partition  int32
	pending    []kafkaOffsetSlot
	lastCommit kgo.EpochOffset
	hasCommit  bool
	dirty      bool
}

func newKafkaPartitionTracker(topic string, partition int32) *kafkaPartitionTracker {
	return &kafkaPartitionTracker{
		topic:      topic,
		partition:  partition,
		lastCommit: kgo.EpochOffset{Offset: -1, Epoch: -1},
	}
}

func newKafkaPartitionTrackerAt(topic string, partition int32, startOffset int64) *kafkaPartitionTracker {
	if startOffset < 0 {
		return newKafkaPartitionTracker(topic, partition)
	}
	return &kafkaPartitionTracker{
		topic:      topic,
		partition:  partition,
		lastCommit: kgo.EpochOffset{Offset: startOffset, Epoch: -1},
		hasCommit:  true,
	}
}

func (t *kafkaPartitionTracker) enqueueOne(offset int64, epoch int32) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	startIdx := len(t.pending)
	t.pending = append(t.pending, kafkaOffsetSlot{
		offset: offset,
		epoch:  epoch,
	})
	return startIdx
}

func (t *kafkaPartitionTracker) markDoneOne(offset int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.pending {
		if t.pending[i].offset == offset {
			t.pending[i].done = true
			break
		}
	}
	advanced := false
	pop := 0
	for pop < len(t.pending) && t.pending[pop].done {
		t.lastCommit = kgo.EpochOffset{
			Offset: t.pending[pop].offset + 1,
			Epoch:  t.pending[pop].epoch,
		}
		t.hasCommit = true
		t.dirty = true
		advanced = true
		pop++
	}
	if pop > 0 {
		rem := len(t.pending) - pop
		copy(t.pending, t.pending[pop:])
		t.pending = t.pending[:rem]
		t.maybeShrinkPendingLocked()
	}
	return advanced
}

func (t *kafkaPartitionTracker) maybeShrinkPendingLocked() {
	n := len(t.pending)
	c := cap(t.pending)
	if n == 0 && c > 256 {
		t.pending = nil
		return
	}
	if c >= 1024 && n*4 <= c {
		shrunk := make([]kafkaOffsetSlot, n)
		copy(shrunk, t.pending)
		t.pending = shrunk
	}
}

func (t *kafkaPartitionTracker) enqueueBatch(records []*kgo.Record) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	startIdx := len(t.pending)
	for _, rec := range records {
		t.pending = append(t.pending, kafkaOffsetSlot{
			offset: rec.Offset,
			epoch:  rec.LeaderEpoch,
		})
	}
	return startIdx
}

func (t *kafkaPartitionTracker) markDoneOffsets(offsets []int64) bool {
	if len(offsets) == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	targetIdx := 0
	for _, off := range offsets {
		for targetIdx < len(t.pending) && t.pending[targetIdx].offset < off {
			targetIdx++
		}
		if targetIdx < len(t.pending) && t.pending[targetIdx].offset == off {
			t.pending[targetIdx].done = true
			targetIdx++
			continue
		}
		// 退化扫描（通常不会走到，因为记录均按 offset 递增入队）
		for i := range t.pending {
			if t.pending[i].offset == off {
				t.pending[i].done = true
				break
			}
		}
	}
	advanced := false
	pop := 0
	for pop < len(t.pending) && t.pending[pop].done {
		t.lastCommit = kgo.EpochOffset{
			Offset: t.pending[pop].offset + 1,
			Epoch:  t.pending[pop].epoch,
		}
		t.hasCommit = true
		t.dirty = true
		advanced = true
		pop++
	}
	if pop > 0 {
		rem := len(t.pending) - pop
		copy(t.pending, t.pending[pop:])
		t.pending = t.pending[:rem]
		t.maybeShrinkPendingLocked()
	}
	return advanced
}

func (t *kafkaPartitionTracker) takeCommit() (kgo.EpochOffset, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.dirty || !t.hasCommit {
		return kgo.EpochOffset{}, false
	}
	t.dirty = false
	return t.lastCommit, true
}

func (t *kafkaPartitionTracker) peekCommit() (kgo.EpochOffset, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.hasCommit {
		return kgo.EpochOffset{}, false
	}
	return t.lastCommit, true
}

// restoreDirtyIfUnchanged 在异步/同步位点提交失败时恢复脏标记，仅当尚未推进到更高位点时生效，
// 避免并发推进后的更高水位或已成功的新提交被旧失败结果错误回滚。
func (t *kafkaPartitionTracker) restoreDirtyIfUnchanged(failed kgo.EpochOffset) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasCommit && t.lastCommit.Offset <= failed.Offset {
		t.dirty = true
	}
}

func (t *kafkaPartitionTracker) isDirty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dirty
}

type kafkaKeyQueue struct {
	key     string
	mu      sync.Mutex
	items   []*kgo.Record
	running bool
}

type kafkaConsumerRunner struct {
	provider     *KafkaProvider
	subject      string
	topic        string
	options      ReliableSubscribeOptions
	singleHandle func(*Message) error
	batchHandle  func(context.Context, string, []*Message) error
	maxBatch     int
	serialAll    bool
	sem          chan struct{}

	cl                *kgo.Client
	commitOffsetsSync func(ctx context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error))
	ctx               context.Context
	cancel            context.CancelFunc
	commitCh          chan struct{}
	wg                sync.WaitGroup

	partMu sync.Mutex
	parts  map[int32]*kafkaPartitionRuntime
}

type kafkaPartitionRuntime struct {
	tracker *kafkaPartitionTracker
	ctx     context.Context
	cancel  context.CancelFunc

	keyMu  sync.Mutex
	keys   map[string]*kafkaKeyQueue
	inprog sync.WaitGroup
}

func (p *KafkaProvider) SubscribeReliable(
	ctx context.Context,
	subject string,
	options ReliableSubscribeOptions,
	handler func(msg *Message) error,
) (func(), error) {
	if handler == nil && options.batchHandler == nil {
		return nil, errors.New("kafka mq: handler is nil")
	}
	if options.Group == "" {
		return nil, errors.New("kafka mq: consumer group is required")
	}
	p.mu.RLock()
	closed := p.closed
	connected := p.connected
	p.mu.RUnlock()
	if closed || !connected {
		return nil, ErrNotConnected
	}
	if ctx == nil {
		ctx = context.Background()
	}
	topic := p.topicForSubject(subject)
	if err := p.ensureTopic(ctx, topic, nil); err != nil {
		return nil, err
	}

	resetOffset := kgo.NewOffset().AtStart()
	if options.lifecycle != nil {
		for _, rg := range options.lifecycle.RequiredGroups {
			if rg.Name == options.Group && rg.Start == StartFromNew {
				resetOffset = kgo.NewOffset().AtEnd()
				break
			}
		}
	}

	concurrency := options.KeyConcurrency
	serialAll := false
	if concurrency <= 0 {
		concurrency = 1
		if !options.SharedKeys {
			serialAll = true
		}
	} else if !options.SharedKeys && concurrency == 1 {
		serialAll = true
	}

	subCtx, cancel := context.WithCancel(context.Background())
	runner := &kafkaConsumerRunner{
		provider:     p,
		subject:      subject,
		topic:        topic,
		options:      options,
		singleHandle: handler,
		serialAll:    serialAll,
		sem:          make(chan struct{}, concurrency),
		ctx:          subCtx,
		cancel:       cancel,
		commitCh:     make(chan struct{}, 1),
		parts:        make(map[int32]*kafkaPartitionRuntime),
	}
	if options.batchHandler != nil && options.batchLimit > 0 {
		runner.batchHandle = options.batchHandler.run
		runner.maxBatch = options.batchLimit
	}

	cl, err := kgo.NewClient(
		kgo.SeedBrokers(p.brokers...),
		kgo.ConsumerGroup(options.Group),
		kgo.ConsumeTopics(topic),
		kgo.DisableAutoCommit(),
		kgo.FetchMaxBytes(p.cfg.FetchMaxBytes),
		kgo.ConsumeResetOffset(resetOffset),
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
		kgo.OnPartitionsAssigned(runner.onAssigned),
		kgo.OnPartitionsRevoked(runner.onRevoked),
		kgo.OnPartitionsLost(runner.onLost),
	)
	if err != nil {
		cancel()
		return nil, err
	}
	runner.cl = cl

	stopKey := fmt.Sprintf("reliable:%s:%s:%d", subject, options.Group, p.subSeq.Add(1))
	stopFn := p.registerSubscription(stopKey, func() {
		cancel()
		cl.Close()
	})

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		runner.run()
	}()

	return stopFn, nil
}

func (p *KafkaProvider) SubscribeSharedKeyBatchReliable(
	ctx context.Context,
	subject string,
	options ReliableSubscribeOptions,
	maxBatch int,
	handler func(context.Context, string, []*Message) error,
) (func(), error) {
	if !options.SharedKeys || maxBatch < 1 || maxBatch > MaxSharedKeyBatchSize || handler == nil {
		return nil, ErrSharedKeyBatchOptions
	}
	if options.lifecycle != nil && options.lifecycle.Retry.MaxDeliveries > 0 {
		return nil, ErrSharedKeyBatchRetryUnsupported
	}
	options.batchLimit = maxBatch
	options.batchHandler = newSharedKeyBatchCallback(handler)
	return p.SubscribeReliable(ctx, subject, options, func(*Message) error {
		return ErrSharedKeyBatchReliableUnsupported
	})
}

func (r *kafkaConsumerRunner) onAssigned(ctx context.Context, _ *kgo.Client, assigned map[string][]int32) {
	r.partMu.Lock()
	defer r.partMu.Unlock()
	for _, part := range assigned[r.topic] {
		if old := r.parts[part]; old != nil {
			old.cancel()
			old.inprog.Wait()
		}
		pctx, pcancel := context.WithCancel(r.ctx)
		r.parts[part] = &kafkaPartitionRuntime{
			tracker: newKafkaPartitionTracker(r.topic, part),
			ctx:     pctx,
			cancel:  pcancel,
			keys:    make(map[string]*kafkaKeyQueue),
		}
	}
}

func (r *kafkaConsumerRunner) onRevoked(ctx context.Context, cl *kgo.Client, revoked map[string][]int32) {
	parts := revoked[r.topic]
	if len(parts) == 0 {
		return
	}
	r.partMu.Lock()
	removing := make([]*kafkaPartitionRuntime, 0, len(parts))
	for _, part := range parts {
		if pr := r.parts[part]; pr != nil {
			pr.cancel()
			removing = append(removing, pr)
			delete(r.parts, part)
		}
	}
	r.partMu.Unlock()

	toCommit := make(map[string]map[int32]kgo.EpochOffset)
	topicMap := make(map[int32]kgo.EpochOffset)
	for _, pr := range removing {
		pr.inprog.Wait()
		if eo, ok := pr.tracker.peekCommit(); ok {
			topicMap[pr.tracker.partition] = eo
		}
	}
	if len(topicMap) > 0 {
		toCommit[r.topic] = topicMap
		commitCtx := ctx
		if commitCtx == nil || commitCtx.Err() != nil {
			var cancel context.CancelFunc
			commitCtx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
		}
		cl.CommitOffsetsSync(commitCtx, toCommit, nil)
	}
}

func (r *kafkaConsumerRunner) onLost(ctx context.Context, cl *kgo.Client, lost map[string][]int32) {
	r.onRevoked(ctx, cl, lost)
}

const minCommitInterval = 25 * time.Millisecond

func (r *kafkaConsumerRunner) runCommitLoop() {
	commitTicker := time.NewTicker(100 * time.Millisecond)
	defer commitTicker.Stop()

	var lastCommitAt time.Time
	var coalesceTimer *time.Timer
	var coalesceCh <-chan time.Time
	defer func() {
		if coalesceTimer != nil {
			coalesceTimer.Stop()
		}
	}()

	stopCoalesce := func() {
		if coalesceCh == nil {
			return
		}
		if coalesceTimer != nil && !coalesceTimer.Stop() {
			select {
			case <-coalesceTimer.C:
			default:
			}
		}
		coalesceCh = nil
	}

	drainNotify := func() {
		select {
		case <-r.commitCh:
		default:
		}
	}

	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		if ctx.Err() != nil {
			stopCoalesce()
			r.flushCommits(true)
			return
		}

		// 处于 25ms 合并窗口内时屏蔽 commitCh，避免突发消息持续唤醒提交协程。
		var notifyCh <-chan struct{}
		if coalesceCh == nil {
			notifyCh = r.commitCh
		}

		select {
		case <-ctx.Done():
			stopCoalesce()
			r.flushCommits(true)
			return
		case <-commitTicker.C:
			if ctx.Err() != nil {
				continue
			}
			stopCoalesce()
			drainNotify()
			if r.flushPendingCommits(false) {
				lastCommitAt = time.Now()
			}
		case <-coalesceCh:
			coalesceCh = nil
			if ctx.Err() != nil {
				continue
			}
			drainNotify()
			if r.flushPendingCommits(false) {
				lastCommitAt = time.Now()
			}
		case <-notifyCh:
			if ctx.Err() != nil {
				continue
			}
			elapsed := time.Since(lastCommitAt)
			if lastCommitAt.IsZero() || elapsed >= minCommitInterval {
				drainNotify()
				if r.flushPendingCommits(false) {
					lastCommitAt = time.Now()
				}
				continue
			}
			wait := minCommitInterval - elapsed
			if wait > minCommitInterval {
				wait = minCommitInterval
			}
			if coalesceTimer == nil {
				coalesceTimer = time.NewTimer(wait)
			} else {
				if !coalesceTimer.Stop() {
					select {
					case <-coalesceTimer.C:
					default:
					}
				}
				coalesceTimer.Reset(wait)
			}
			coalesceCh = coalesceTimer.C
		}
	}
}

func (r *kafkaConsumerRunner) run() {
	commitDone := make(chan struct{})
	go func() {
		defer close(commitDone)
		r.runCommitLoop()
	}()

	for {
		fetches := r.cl.PollFetches(r.ctx)
		if r.ctx.Err() != nil {
			r.cancelAndWaitPartitions()
			<-commitDone
			return
		}
		if errs := fetches.Errors(); len(errs) > 0 {
			for _, fe := range errs {
				if fe.Err != nil && !errors.Is(fe.Err, context.Canceled) {
					time.Sleep(25 * time.Millisecond)
					break
				}
			}
		}
		fetches.EachPartition(func(fp kgo.FetchTopicPartition) {
			if fp.Topic != r.topic || len(fp.Records) == 0 {
				return
			}
			r.partMu.Lock()
			pr := r.parts[fp.Partition]
			r.partMu.Unlock()
			if pr == nil {
				return
			}
			r.dispatchPartitionRecords(pr, fp.Records)
		})
	}
}

func (r *kafkaConsumerRunner) cancelAndWaitPartitions() {
	r.partMu.Lock()
	all := make([]*kafkaPartitionRuntime, 0, len(r.parts))
	for _, pr := range r.parts {
		pr.cancel()
		all = append(all, pr)
	}
	r.partMu.Unlock()
	for _, pr := range all {
		pr.inprog.Wait()
	}
}

func (r *kafkaConsumerRunner) doCommitOffsetsSync(
	ctx context.Context,
	offsets map[string]map[int32]kgo.EpochOffset,
	onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error),
) {
	if r.commitOffsetsSync != nil {
		r.commitOffsetsSync(ctx, offsets, onDone)
		return
	}
	r.cl.CommitOffsetsSync(ctx, offsets, onDone)
}

func (r *kafkaConsumerRunner) flushCommits(syncCommit bool) {
	_ = r.flushPendingCommits(syncCommit)
}

func (r *kafkaConsumerRunner) flushPendingCommits(syncCommit bool) bool {
	r.partMu.Lock()
	snapshot := make([]*kafkaPartitionTracker, 0, len(r.parts))
	for _, pr := range r.parts {
		snapshot = append(snapshot, pr.tracker)
	}
	r.partMu.Unlock()

	topicMap := make(map[int32]kgo.EpochOffset)
	committedTrackers := make(map[int32]*kafkaPartitionTracker, len(snapshot))
	for _, tr := range snapshot {
		if syncCommit {
			if eo, ok := tr.peekCommit(); ok {
				topicMap[tr.partition] = eo
				committedTrackers[tr.partition] = tr
			}
			continue
		}
		if eo, ok := tr.takeCommit(); ok {
			topicMap[tr.partition] = eo
			committedTrackers[tr.partition] = tr
		}
	}
	if len(topicMap) == 0 {
		return false
	}

	offsets := map[string]map[int32]kgo.EpochOffset{r.topic: topicMap}
	var commitCtx context.Context
	var cancel context.CancelFunc
	if syncCommit {
		commitCtx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	} else {
		parent := r.ctx
		if parent == nil {
			parent = context.Background()
		}
		commitCtx, cancel = context.WithTimeout(parent, 5*time.Second)
	}
	defer cancel()

	var failed bool
	var failedParts int64
	r.doCommitOffsetsSync(commitCtx, offsets, func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, resp *kmsg.OffsetCommitResponse, err error) {
		if err != nil {
			failed = true
			for part, eo := range topicMap {
				if tr := committedTrackers[part]; tr != nil {
					tr.restoreDirtyIfUnchanged(eo)
				}
			}
			return
		}
		if resp == nil {
			return
		}
		for _, topicResp := range resp.Topics {
			if topicResp.Topic != r.topic {
				continue
			}
			for _, partResp := range topicResp.Partitions {
				if partResp.ErrorCode == 0 {
					continue
				}
				if eo, ok := topicMap[partResp.Partition]; ok {
					failedParts++
					if tr := committedTrackers[partResp.Partition]; tr != nil {
						tr.restoreDirtyIfUnchanged(eo)
					}
				}
			}
		}
	})

	if r.provider != nil {
		if failed {
			r.provider.deliveryMetrics.ackFailed.Add(1)
		} else if failedParts > 0 {
			r.provider.deliveryMetrics.ackFailed.Add(1)
			if succeeded := int64(len(topicMap)) - failedParts; succeeded > 0 {
				r.provider.deliveryMetrics.acked.Add(succeeded)
			}
		} else {
			r.provider.deliveryMetrics.acked.Add(int64(len(topicMap)))
		}
	}
	return true
}

func (r *kafkaConsumerRunner) recordKey(rec *kgo.Record) string {
	if r.serialAll {
		return "__serial__"
	}
	if len(rec.Key) > 0 {
		return string(rec.Key)
	}
	if hk := kafkaRecordHeader(rec, kafkaHeaderOrderingKey); hk != "" {
		return hk
	}
	return "__default_p" + strconv.Itoa(int(rec.Partition))
}

func (r *kafkaConsumerRunner) dispatchPartitionRecords(pr *kafkaPartitionRuntime, records []*kgo.Record) {
	pr.tracker.enqueueBatch(records)

	pr.keyMu.Lock()
	var toStart []*kafkaKeyQueue
	for _, rec := range records {
		key := r.recordKey(rec)
		kq := pr.keys[key]
		if kq == nil {
			kq = &kafkaKeyQueue{key: key}
			pr.keys[key] = kq
		}
		kq.mu.Lock()
		kq.items = append(kq.items, rec)
		if !kq.running {
			kq.running = true
			toStart = append(toStart, kq)
		}
		kq.mu.Unlock()
	}
	pr.keyMu.Unlock()

	for _, kq := range toStart {
		pr.inprog.Add(1)
		r.provider.deliveryMetrics.scheduled.Add(1)
		queue := kq
		go func() {
			defer pr.inprog.Done()
			r.drainKeyQueue(pr, queue)
		}()
	}
}

func (r *kafkaConsumerRunner) drainKeyQueue(pr *kafkaPartitionRuntime, kq *kafkaKeyQueue) {
	defer func() {
		// 可选清理空键队列，防止长期运行中已冷键累积占用 map
		pr.keyMu.Lock()
		kq.mu.Lock()
		if len(kq.items) == 0 && !kq.running {
			delete(pr.keys, kq.key)
		}
		kq.mu.Unlock()
		pr.keyMu.Unlock()
	}()

	for {
		if pr.ctx.Err() != nil {
			kq.mu.Lock()
			kq.running = false
			kq.mu.Unlock()
			return
		}
		kq.mu.Lock()
		if len(kq.items) == 0 {
			kq.running = false
			kq.mu.Unlock()
			return
		}
		if r.batchHandle != nil {
			take := len(kq.items)
			if r.maxBatch > 0 && take > r.maxBatch {
				take = r.maxBatch
			}
			batch := append([]*kgo.Record(nil), kq.items[:take]...)
			kq.mu.Unlock()
			if !r.processBatchWithRetry(pr, kq.key, batch) {
				kq.mu.Lock()
				kq.running = false
				kq.mu.Unlock()
				return
			}
			kq.mu.Lock()
			rem := len(kq.items) - len(batch)
			copy(kq.items, kq.items[len(batch):])
			for i := rem; i < len(kq.items); i++ {
				kq.items[i] = nil
			}
			kq.items = maybeShrinkRecordQueue(kq.items[:rem])
			kq.mu.Unlock()
			continue
		}

		head := kq.items[0]
		kq.mu.Unlock()
		if !r.processSingleWithRetry(pr, head) {
			kq.mu.Lock()
			kq.running = false
			kq.mu.Unlock()
			return
		}
		kq.mu.Lock()
		rem := len(kq.items) - 1
		copy(kq.items, kq.items[1:])
		kq.items[rem] = nil
		kq.items = maybeShrinkRecordQueue(kq.items[:rem])
		kq.mu.Unlock()
	}
}

func maybeShrinkRecordQueue(items []*kgo.Record) []*kgo.Record {
	n := len(items)
	c := cap(items)
	if n == 0 && c > 256 {
		return nil
	}
	if c >= 1024 && n*4 <= c {
		shrunk := make([]*kgo.Record, n)
		copy(shrunk, items)
		return shrunk
	}
	return items
}

func (r *kafkaConsumerRunner) acquireSlot(ctx context.Context) bool {
	select {
	case r.sem <- struct{}{}:
		active := r.provider.deliveryMetrics.inflight.Add(1)
		for old := r.provider.deliveryMetrics.peakInflight.Load(); active > old && !r.provider.deliveryMetrics.peakInflight.CompareAndSwap(old, active); old = r.provider.deliveryMetrics.peakInflight.Load() {
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *kafkaConsumerRunner) releaseSlot() {
	r.provider.deliveryMetrics.inflight.Add(-1)
	<-r.sem
}

func (r *kafkaConsumerRunner) processSingleWithRetry(pr *kafkaPartitionRuntime, rec *kgo.Record) bool {
	var maxDeliveries int
	var backoff []time.Duration
	var dlqSubject string
	var handlerTimeout time.Duration
	if r.options.lifecycle != nil {
		maxDeliveries = r.options.lifecycle.Retry.MaxDeliveries
		backoff = r.options.lifecycle.Retry.Backoff
		dlqSubject = r.options.lifecycle.Retry.DeadLetterSubject
		handlerTimeout = r.options.lifecycle.Retry.HandlerTimeout
	}

	attempt := 0
	for {
		if pr.ctx.Err() != nil {
			return false
		}
		if !r.acquireSlot(pr.ctx) {
			return false
		}
		msg := &Message{
			ID:      kafkaRecordID(rec),
			Subject: r.subject,
			Data:    rec.Value,
			Ack:     func() error { return nil },
		}
		started := time.Now()
		r.provider.deliveryMetrics.handlerCalls.Add(1)
		err := r.invokeSingle(pr.ctx, handlerTimeout, msg)
		r.provider.deliveryMetrics.handlerNanos.Add(time.Since(started).Nanoseconds())
		r.releaseSlot()

		if err == nil {
			if pr.tracker.markDoneOffsets([]int64{rec.Offset}) {
				r.notifyCommit()
			}
			return true
		}
		if pr.ctx.Err() != nil {
			return false
		}
		attempt++
		r.provider.lifecycleMetrics.redelivered.Add(1)

		if maxDeliveries > 0 && attempt >= maxDeliveries && dlqSubject != "" {
			if dlqErr := r.sendToDLQ(pr.ctx, dlqSubject, rec); dlqErr == nil {
				r.provider.lifecycleMetrics.deadLetters.Add(1)
				if pr.tracker.markDoneOffsets([]int64{rec.Offset}) {
					r.notifyCommit()
				}
				return true
			}
			r.provider.lifecycleMetrics.deadLetterFailed.Add(1)
		}

		delay := kafkaRetryDelay(backoff, attempt)
		timer := time.NewTimer(delay)
		select {
		case <-pr.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (r *kafkaConsumerRunner) processBatchWithRetry(pr *kafkaPartitionRuntime, key string, batch []*kgo.Record) bool {
	msgs := make([]*Message, len(batch))
	offsets := make([]int64, len(batch))
	for i, rec := range batch {
		offsets[i] = rec.Offset
		msgs[i] = &Message{
			ID:      kafkaRecordID(rec),
			Subject: r.subject,
			Data:    rec.Value,
			Ack:     func() error { return errors.New("kafka: reliable batch is acknowledged after handler success") },
		}
	}
	var handlerTimeout time.Duration
	if r.options.lifecycle != nil {
		handlerTimeout = r.options.lifecycle.Retry.HandlerTimeout
	}
	attempt := 0
	for {
		if pr.ctx.Err() != nil {
			return false
		}
		if !r.acquireSlot(pr.ctx) {
			return false
		}
		r.provider.deliveryMetrics.batchCalls.Add(1)
		r.provider.deliveryMetrics.batchMessages.Add(int64(len(msgs)))
		for old := r.provider.deliveryMetrics.batchPeak.Load(); int64(len(msgs)) > old && !r.provider.deliveryMetrics.batchPeak.CompareAndSwap(old, int64(len(msgs))); old = r.provider.deliveryMetrics.batchPeak.Load() {
		}
		workCtx := pr.ctx
		var workCancel context.CancelFunc
		if handlerTimeout > 0 {
			workCtx, workCancel = context.WithTimeout(pr.ctx, handlerTimeout)
		}
		started := time.Now()
		r.provider.deliveryMetrics.handlerCalls.Add(1)
		err := invokeSharedBatchHandler(workCtx, key, msgs, r.batchHandle)
		r.provider.deliveryMetrics.handlerNanos.Add(time.Since(started).Nanoseconds())
		if workCancel != nil {
			workCancel()
		}
		r.releaseSlot()

		if err == nil {
			r.provider.deliveryMetrics.batchAcked.Add(int64(len(msgs)))
			if pr.tracker.markDoneOffsets(offsets) {
				r.notifyCommit()
			}
			return true
		}
		r.provider.deliveryMetrics.batchFailed.Add(1)
		if pr.ctx.Err() != nil {
			return false
		}
		attempt++
		r.provider.lifecycleMetrics.redelivered.Add(int64(len(msgs)))
		timer := time.NewTimer(kafkaRetryDelay(nil, attempt))
		select {
		case <-pr.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (r *kafkaConsumerRunner) invokeSingle(ctx context.Context, timeout time.Duration, msg *Message) (err error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("kafka mq: handler panic: %v", recovered)
		}
	}()
	if err = r.singleHandle(msg); err != nil {
		return err
	}
	return ctx.Err()
}

func (r *kafkaConsumerRunner) sendToDLQ(ctx context.Context, dlqSubject string, rec *kgo.Record) error {
	r.provider.mu.RLock()
	prod := r.provider.producer
	r.provider.mu.RUnlock()
	if prod == nil {
		return ErrNotConnected
	}
	dlqTopic := r.provider.topicForSubject(dlqSubject)
	if err := r.provider.ensureTopic(ctx, dlqTopic, nil); err != nil {
		return err
	}
	dlqRec := &kgo.Record{
		Topic: dlqTopic,
		Key:   append([]byte(nil), rec.Key...),
		Value: append([]byte(nil), rec.Value...),
		Headers: append(append([]kgo.RecordHeader(nil), rec.Headers...),
			kgo.RecordHeader{Key: "original_subject", Value: []byte(r.subject)},
			kgo.RecordHeader{Key: "original_message_id", Value: []byte(kafkaRecordID(rec))},
			kgo.RecordHeader{Key: "consumer_group", Value: []byte(r.options.Group)},
			kgo.RecordHeader{Key: "failure_class", Value: []byte("handler_failed")},
		),
	}
	return prod.ProduceSync(ctx, dlqRec).FirstErr()
}

func (r *kafkaConsumerRunner) notifyCommit() {
	select {
	case r.commitCh <- struct{}{}:
	default:
	}
}

func kafkaRetryDelay(backoff []time.Duration, attempt int) time.Duration {
	if len(backoff) > 0 {
		idx := attempt - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(backoff) {
			idx = len(backoff) - 1
		}
		if backoff[idx] > 0 {
			return backoff[idx]
		}
	}
	if attempt <= 1 {
		return 15 * time.Millisecond
	}
	if attempt == 2 {
		return 50 * time.Millisecond
	}
	if attempt == 3 {
		return 150 * time.Millisecond
	}
	return 300 * time.Millisecond
}

// Unused atomic suppression helper for static linters if needed later
var _ = atomic.Bool{}
