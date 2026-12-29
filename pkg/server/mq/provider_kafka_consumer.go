// 本文件实现基于 franz-go 的可靠/有序/同键并发/同键批量 Kafka/Redpanda 消费者：
// - 手动禁用自动提交，按 (topic, partition) 跟踪连续已确认前缀位点（绝不跨越未完成消息提交）；
// - 同 OrderingKey 严格串行、失败阻塞同键（或有界重试后投递 DLQ）；不同 OrderingKey 在并发配额内并行且互不阻塞；
// - 原组同键批量交付（SubscribeSharedKeyBatchReliable）一次性弹出连续前缀并整批确认后推进水位。
package mq

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	defaultConsumerMaxBufferedMessages int64 = 8192
	defaultConsumerMaxBufferedBytes    int64 = 64 << 20
	defaultKafkaFetchMaxBytes          int32 = 16 << 20
	defaultKafkaFetchMaxPartitionBytes int32 = 1 << 20
	defaultKafkaFetchMaxWait                 = 500 * time.Millisecond
	minKafkaFetchMaxWait                     = 10 * time.Millisecond
	maxKafkaFetchMaxWait                     = time.Duration(math.MaxInt32) * time.Millisecond
	// defaultKafkaMaxConcurrentFetches 为 0 表示按活跃 broker 自适应无上限，构建 kgo.Client 时透传 -1。
	defaultKafkaMaxConcurrentFetches = 0
	kafkaRecordFixedOverhead   int64 = 256
	defaultKafkaPoisonKeyThreshold   = 3
	defaultKafkaMaxRetryBackoff      = 30 * time.Second
	defaultKafkaFailureLogInterval   = 30 * time.Second
)

const (
	envKafkaFetchMaxBytes          = "CORE_MQ_KAFKA_FETCH_MAX_BYTES"
	envKafkaFetchMaxPartitionBytes = "CORE_MQ_KAFKA_FETCH_MAX_PARTITION_BYTES"
	envKafkaFetchMaxWait           = "CORE_MQ_KAFKA_FETCH_MAX_WAIT"
	envKafkaMaxConcurrentFetches   = "CORE_MQ_KAFKA_MAX_CONCURRENT_FETCHES"
)

type kafkaConsumerFetchSettings struct {
	fetchMaxBytes          int32
	fetchMaxPartitionBytes int32
	fetchMaxWait           time.Duration
	maxConcurrentFetches   int
}

func parsePositiveEnvInt32(key string) (int32, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

func parseKafkaFetchMaxWaitEnv(key string) (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < minKafkaFetchMaxWait || d > maxKafkaFetchMaxWait {
		return 0, false
	}
	return d, true
}

func parseKafkaMaxConcurrentFetchesEnv(key string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	if strings.EqualFold(raw, "auto") || strings.EqualFold(raw, "unbounded") {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 || v > math.MaxInt {
		return 0, false
	}
	return int(v), true
}

func resolveKafkaConsumerFetchSettings(cfg config.KafkaMQConfig) kafkaConsumerFetchSettings {
	settings := kafkaConsumerFetchSettings{
		fetchMaxBytes:          defaultKafkaFetchMaxBytes,
		fetchMaxPartitionBytes: defaultKafkaFetchMaxPartitionBytes,
		fetchMaxWait:           defaultKafkaFetchMaxWait,
		maxConcurrentFetches:   defaultKafkaMaxConcurrentFetches,
	}
	if cfg.FetchMaxBytes > 0 {
		settings.fetchMaxBytes = cfg.FetchMaxBytes
	}
	if cfg.FetchMaxPartitionBytes > 0 {
		settings.fetchMaxPartitionBytes = cfg.FetchMaxPartitionBytes
	}
	if cfg.FetchMaxWait > 0 {
		wait := cfg.FetchMaxWait
		if wait < minKafkaFetchMaxWait {
			wait = minKafkaFetchMaxWait
		} else if wait > maxKafkaFetchMaxWait {
			wait = maxKafkaFetchMaxWait
		}
		settings.fetchMaxWait = wait
	}
	if cfg.MaxConcurrentFetches > 0 {
		settings.maxConcurrentFetches = cfg.MaxConcurrentFetches
	}
	if v, ok := parsePositiveEnvInt32(envKafkaFetchMaxBytes); ok {
		settings.fetchMaxBytes = v
	}
	if v, ok := parsePositiveEnvInt32(envKafkaFetchMaxPartitionBytes); ok {
		settings.fetchMaxPartitionBytes = v
	}
	if v, ok := parseKafkaFetchMaxWaitEnv(envKafkaFetchMaxWait); ok {
		settings.fetchMaxWait = v
	}
	if v, ok := parseKafkaMaxConcurrentFetchesEnv(envKafkaMaxConcurrentFetches); ok {
		settings.maxConcurrentFetches = v
	}
	return settings
}

func buildKafkaConsumerClientOpts(
	brokers []string,
	topic string,
	group string,
	resetOffset kgo.Offset,
	cfg config.KafkaMQConfig,
	runner *kafkaConsumerRunner,
) []kgo.Opt {
	settings := resolveKafkaConsumerFetchSettings(cfg)
	maxConcurrent := -1
	if settings.maxConcurrentFetches > 0 {
		maxConcurrent = settings.maxConcurrentFetches
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.DisableAutoCommit(),
		kgo.FetchMaxBytes(settings.fetchMaxBytes),
		kgo.FetchMaxPartitionBytes(settings.fetchMaxPartitionBytes),
		kgo.FetchMaxWait(settings.fetchMaxWait),
		kgo.MaxConcurrentFetches(maxConcurrent),
		kgo.ConsumeResetOffset(resetOffset),
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
	}
	if runner != nil {
		opts = append(opts,
			kgo.OnPartitionsAssigned(runner.onAssigned),
			kgo.OnPartitionsRevoked(runner.onRevoked),
			kgo.OnPartitionsLost(runner.onLost),
		)
	}
	return opts
}

var defaultKafkaRetryBackoffSteps = []time.Duration{
	25 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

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

func (t *kafkaPartitionTracker) pendingLen() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pending)
}

func (t *kafkaPartitionTracker) headOffset() (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pending) == 0 {
		return 0, false
	}
	return t.pending[0].offset, true
}

func (t *kafkaPartitionTracker) clearDirtyUpTo(eo kgo.EpochOffset) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasCommit && t.lastCommit.Offset <= eo.Offset {
		t.dirty = false
	}
}

type kafkaKeyQueue struct {
	key     string
	mu      sync.Mutex
	items   []*kgo.Record
	running bool
	blocked bool
}

func (q *kafkaKeyQueue) isBlocked() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.blocked
}

type kafkaConsumerFetchClient interface {
	PollRecords(ctx context.Context, maxPollRecords int) ([]kgo.FetchTopicPartition, []kgo.FetchError)
	PauseFetchTopics(topics ...string) []string
	ResumeFetchTopics(topics ...string)
	PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32
	ResumeFetchPartitions(topicPartitions map[string][]int32)
	Close()
}

type kgoConsumerFetchClient struct {
	cl *kgo.Client
}

func (c *kgoConsumerFetchClient) PollRecords(ctx context.Context, maxPollRecords int) ([]kgo.FetchTopicPartition, []kgo.FetchError) {
	var fetches kgo.Fetches
	if maxPollRecords > 0 {
		fetches = c.cl.PollRecords(ctx, maxPollRecords)
	} else {
		fetches = c.cl.PollFetches(ctx)
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	errs := fetches.Errors()
	var parts []kgo.FetchTopicPartition
	fetches.EachPartition(func(fp kgo.FetchTopicPartition) {
		if len(fp.Records) > 0 {
			parts = append(parts, fp)
		}
	})
	return parts, errs
}

func (c *kgoConsumerFetchClient) PauseFetchTopics(topics ...string) []string {
	return c.cl.PauseFetchTopics(topics...)
}

func (c *kgoConsumerFetchClient) ResumeFetchTopics(topics ...string) {
	c.cl.ResumeFetchTopics(topics...)
}

func (c *kgoConsumerFetchClient) PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32 {
	return c.cl.PauseFetchPartitions(topicPartitions)
}

func (c *kgoConsumerFetchClient) ResumeFetchPartitions(topicPartitions map[string][]int32) {
	c.cl.ResumeFetchPartitions(topicPartitions)
}

func (c *kgoConsumerFetchClient) Close() {
	c.cl.Close()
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

	cl                 *kgo.Client
	fetch              kafkaConsumerFetchClient
	commitOffsetsSync  func(ctx context.Context, offsets map[string]map[int32]kgo.EpochOffset, onDone func(*kgo.Client, *kmsg.OffsetCommitRequest, *kmsg.OffsetCommitResponse, error))
	ctx                context.Context
	cancel             context.CancelFunc
	commitCh           chan struct{}
	drainCh            chan struct{}
	done               chan struct{}
	wg                 sync.WaitGroup
	highMsgs           int64
	lowMsgs            int64
	highBytes          int64
	lowBytes           int64
	partPendingHigh    int64
	partPendingLow     int64
	poisonThreshold    int
	failureLogEvery    time.Duration
	retryDelayFn       func(backoff []time.Duration, attempt int) time.Duration
	capacityRegistered bool

	partMu sync.Mutex
	parts  map[int32]*kafkaPartitionRuntime

	bpMu             sync.Mutex
	totalQueuedMsgs  int64
	totalQueuedBytes int64

	fetchCtrlMu sync.Mutex
	topicPaused bool
	pausedParts map[int32]bool
}

type kafkaPartitionRuntime struct {
	partition   int32
	tracker     *kafkaPartitionTracker
	ctx         context.Context
	cancel      context.CancelFunc
	queuedMsgs  atomic.Int64
	queuedBytes atomic.Int64
	blockedKeys atomic.Int64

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
		drainCh:      make(chan struct{}, 1),
		done:         make(chan struct{}),
		parts:        make(map[int32]*kafkaPartitionRuntime),
		pausedParts:  make(map[int32]bool),
	}
	if options.batchHandler != nil && options.batchLimit > 0 {
		runner.batchHandle = options.batchHandler.run
		runner.maxBatch = options.batchLimit
	}
	runner.configureBackpressureLimits(concurrency)

	cl, err := kgo.NewClient(buildKafkaConsumerClientOpts(
		p.brokers,
		topic,
		options.Group,
		resetOffset,
		p.cfg,
		runner,
	)...)
	if err != nil {
		cancel()
		return nil, err
	}
	runner.cl = cl
	runner.fetch = &kgoConsumerFetchClient{cl: cl}
	p.deliveryMetrics.consumerPrefetchCapacity.Add(runner.highMsgs)
	runner.capacityRegistered = true

	stopKey := fmt.Sprintf("reliable:%s:%s:%d", subject, options.Group, p.subSeq.Add(1))
	stopFn := p.registerSubscription(stopKey, func() {
		cancel()
		<-runner.done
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
	parts := assigned[r.topic]
	if len(parts) == 0 {
		return
	}
	r.partMu.Lock()
	var stale []*kafkaPartitionRuntime
	for _, part := range parts {
		if old := r.parts[part]; old != nil {
			old.cancel()
			stale = append(stale, old)
			delete(r.parts, part)
		}
	}
	r.partMu.Unlock()

	fc := r.fetchClient()
	for _, old := range stale {
		old.inprog.Wait()
		r.resetPartitionAccounting(old)
		r.clearPartitionPause(fc, old.partition)
	}

	r.partMu.Lock()
	for _, part := range parts {
		pctx, pcancel := context.WithCancel(r.ctx)
		r.parts[part] = &kafkaPartitionRuntime{
			partition: part,
			tracker:   newKafkaPartitionTracker(r.topic, part),
			ctx:       pctx,
			cancel:    pcancel,
			keys:      make(map[string]*kafkaKeyQueue),
		}
	}
	r.partMu.Unlock()
	r.signalDrain()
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

	fc := r.fetchClient()
	toCommit := make(map[string]map[int32]kgo.EpochOffset)
	topicMap := make(map[int32]kgo.EpochOffset)
	for _, pr := range removing {
		pr.inprog.Wait()
		r.resetPartitionAccounting(pr)
		r.clearPartitionPause(fc, pr.partition)
		if eo, ok := pr.tracker.peekCommit(); ok {
			topicMap[pr.tracker.partition] = eo
		}
	}
	r.signalDrain()
	if len(topicMap) > 0 {
		toCommit[r.topic] = topicMap
		commitCtx := ctx
		if commitCtx == nil || commitCtx.Err() != nil {
			var cancel context.CancelFunc
			commitCtx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
		}
		if cl != nil {
			cl.CommitOffsetsSync(commitCtx, toCommit, nil)
		} else if r.commitOffsetsSync != nil {
			r.commitOffsetsSync(commitCtx, toCommit, nil)
		}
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

func (r *kafkaConsumerRunner) fetchClient() kafkaConsumerFetchClient {
	if r.fetch != nil {
		return r.fetch
	}
	if r.cl != nil {
		return &kgoConsumerFetchClient{cl: r.cl}
	}
	return nil
}

func (r *kafkaConsumerRunner) configureBackpressureLimits(concurrency int) {
	if concurrency <= 0 {
		if cap(r.sem) > 0 {
			concurrency = cap(r.sem)
		} else {
			concurrency = 1
		}
	}
	var highMsgs int64
	if r.options.Count > 0 {
		highMsgs = max(r.options.Count, int64(concurrency))
	} else if r.batchHandle != nil && r.maxBatch > 0 {
		highMsgs = min(defaultConsumerMaxBufferedMessages, max(int64(concurrency*4), int64(concurrency*r.maxBatch)))
	} else if !r.serialAll {
		highMsgs = min(defaultConsumerMaxBufferedMessages, max(int64(16), int64(concurrency*4)))
	} else {
		highMsgs = 64
	}
	if r.options.lifecycle != nil && r.options.lifecycle.Retry.MaxAckPending > 0 {
		maxAck := max(int64(1), int64(r.options.lifecycle.Retry.MaxAckPending))
		if maxAck < highMsgs {
			highMsgs = maxAck
		}
	}
	if r.highMsgs <= 0 {
		r.highMsgs = highMsgs
		r.lowMsgs = highMsgs / 2
	} else if r.lowMsgs < 0 {
		r.lowMsgs = r.highMsgs / 2
	}

	if r.highBytes <= 0 {
		highBytes := defaultConsumerMaxBufferedBytes
		var fetchMax int64
		if r.provider != nil {
			if r.provider.cfg.OwnedMaxBufferedBytes > 0 {
				highBytes = r.provider.cfg.OwnedMaxBufferedBytes
			}
			fetchSettings := resolveKafkaConsumerFetchSettings(r.provider.cfg)
			if fetchSettings.fetchMaxBytes > 0 {
				fetchMax = int64(fetchSettings.fetchMaxBytes)
			}
		}
		if fetchMax > 0 && highBytes < 2*fetchMax {
			highBytes = 2 * fetchMax
		}
		r.highBytes = highBytes
		r.lowBytes = max(int64(1), highBytes/2)
	} else if r.lowBytes <= 0 {
		r.lowBytes = max(int64(1), r.highBytes/2)
	}

	if r.partPendingHigh <= 0 {
		var partPendingHigh int64
		if r.options.Count > 0 {
			partPendingHigh = max(r.highMsgs*2, int64(8))
		} else {
			partPendingHigh = max(r.highMsgs*2, int64(256))
		}
		r.partPendingHigh = partPendingHigh
		r.partPendingLow = max(int64(1), partPendingHigh/2)
	} else if r.partPendingLow < 0 {
		r.partPendingLow = max(int64(1), r.partPendingHigh/2)
	}

	if r.poisonThreshold <= 0 {
		r.poisonThreshold = defaultKafkaPoisonKeyThreshold
	}
	if r.failureLogEvery <= 0 {
		r.failureLogEvery = defaultKafkaFailureLogInterval
	}
}

func (r *kafkaConsumerRunner) logInterval() time.Duration {
	if r.failureLogEvery > 0 {
		return r.failureLogEvery
	}
	return defaultKafkaFailureLogInterval
}

func (r *kafkaConsumerRunner) retryDelay(backoff []time.Duration, attempt int) time.Duration {
	if r.retryDelayFn != nil {
		return r.retryDelayFn(backoff, attempt)
	}
	return kafkaRetryDelay(backoff, attempt)
}

func (r *kafkaConsumerRunner) signalDrain() {
	if r.drainCh == nil {
		return
	}
	select {
	case r.drainCh <- struct{}{}:
	default:
	}
}

func (r *kafkaConsumerRunner) snapshotPartitions() []*kafkaPartitionRuntime {
	r.partMu.Lock()
	defer r.partMu.Unlock()
	parts := make([]*kafkaPartitionRuntime, 0, len(r.parts))
	for _, pr := range r.parts {
		parts = append(parts, pr)
	}
	return parts
}

func (r *kafkaConsumerRunner) addPartitionQueued(pr *kafkaPartitionRuntime, deltaMsgs, deltaBytes int64) {
	if pr == nil || (deltaMsgs == 0 && deltaBytes == 0) {
		return
	}
	r.bpMu.Lock()
	prevTotalMsgs := r.totalQueuedMsgs
	prevTotalBytes := r.totalQueuedBytes
	curPartMsgs := pr.queuedMsgs.Load()
	curPartBytes := pr.queuedBytes.Load()
	newPartMsgs := max(int64(0), curPartMsgs+deltaMsgs)
	newPartBytes := max(int64(0), curPartBytes+deltaBytes)
	actualDeltaMsgs := newPartMsgs - curPartMsgs
	actualDeltaBytes := newPartBytes - curPartBytes
	pr.queuedMsgs.Store(newPartMsgs)
	pr.queuedBytes.Store(newPartBytes)
	r.totalQueuedMsgs = max(int64(0), r.totalQueuedMsgs+actualDeltaMsgs)
	r.totalQueuedBytes = max(int64(0), r.totalQueuedBytes+actualDeltaBytes)
	appliedMsgs := r.totalQueuedMsgs - prevTotalMsgs
	appliedBytes := r.totalQueuedBytes - prevTotalBytes
	r.bpMu.Unlock()

	if r.provider != nil {
		if appliedMsgs != 0 {
			r.provider.deliveryMetrics.consumerQueuedMessages.Add(appliedMsgs)
		}
		if appliedBytes != 0 {
			r.provider.deliveryMetrics.consumerQueuedBytes.Add(appliedBytes)
		}
	}
}

func (r *kafkaConsumerRunner) queuedTotals() (int64, int64) {
	r.bpMu.Lock()
	defer r.bpMu.Unlock()
	return r.totalQueuedMsgs, r.totalQueuedBytes
}

func (r *kafkaConsumerRunner) resetPartitionAccounting(pr *kafkaPartitionRuntime) {
	if pr == nil {
		return
	}
	r.bpMu.Lock()
	remMsgs := pr.queuedMsgs.Swap(0)
	remBytes := pr.queuedBytes.Swap(0)
	prevTotalMsgs := r.totalQueuedMsgs
	prevTotalBytes := r.totalQueuedBytes
	r.totalQueuedMsgs = max(int64(0), r.totalQueuedMsgs-remMsgs)
	r.totalQueuedBytes = max(int64(0), r.totalQueuedBytes-remBytes)
	appliedMsgs := r.totalQueuedMsgs - prevTotalMsgs
	appliedBytes := r.totalQueuedBytes - prevTotalBytes
	r.bpMu.Unlock()

	remBlocked := pr.blockedKeys.Swap(0)
	if r.provider != nil {
		if appliedMsgs != 0 {
			r.provider.deliveryMetrics.consumerQueuedMessages.Add(appliedMsgs)
		}
		if appliedBytes != 0 {
			r.provider.deliveryMetrics.consumerQueuedBytes.Add(appliedBytes)
		}
		if remBlocked > 0 {
			r.provider.deliveryMetrics.blockedKeys.Add(-remBlocked)
		}
	}
}

func (r *kafkaConsumerRunner) setKeyBlocked(pr *kafkaPartitionRuntime, kq *kafkaKeyQueue, blocked bool) bool {
	if pr == nil || kq == nil {
		return false
	}
	kq.mu.Lock()
	changed := kq.blocked != blocked
	kq.blocked = blocked
	kq.mu.Unlock()
	if !changed {
		return false
	}
	if blocked {
		pr.blockedKeys.Add(1)
		if r.provider != nil {
			r.provider.deliveryMetrics.blockedKeys.Add(1)
		}
	} else {
		pr.blockedKeys.Add(-1)
		if r.provider != nil {
			r.provider.deliveryMetrics.blockedKeys.Add(-1)
		}
	}
	return true
}

func (r *kafkaConsumerRunner) isPartitionPaused(partition int32) bool {
	r.fetchCtrlMu.Lock()
	defer r.fetchCtrlMu.Unlock()
	return r.pausedParts[partition]
}

func (r *kafkaConsumerRunner) pausePartition(
	fc kafkaConsumerFetchClient,
	partition int32,
	reason string,
	pendingOffsets int64,
	headOffset int64,
	blockedKeys int64,
) bool {
	r.fetchCtrlMu.Lock()
	if r.pausedParts == nil {
		r.pausedParts = make(map[int32]bool)
	}
	if r.pausedParts[partition] {
		r.fetchCtrlMu.Unlock()
		return false
	}
	r.pausedParts[partition] = true
	if fc != nil && r.topic != "" {
		fc.PauseFetchPartitions(map[string][]int32{r.topic: {partition}})
	}
	r.fetchCtrlMu.Unlock()

	if r.provider != nil {
		r.provider.deliveryMetrics.consumerPartitionIsolationPauses.Add(1)
		r.provider.deliveryMetrics.consumerPausedPartitions.Add(1)
	}
	logx.Errorw("mq_kafka_reliable_partition_paused",
		logx.Field("subject", r.subject),
		logx.Field("topic", r.topic),
		logx.Field("group", r.options.Group),
		logx.Field("partition", partition),
		logx.Field("reason", reason),
		logx.Field("pending_offsets", pendingOffsets),
		logx.Field("head_offset", headOffset),
		logx.Field("blocked_keys", blockedKeys),
	)
	return true
}

func (r *kafkaConsumerRunner) resumePartition(fc kafkaConsumerFetchClient, partition int32, pendingOffsets int64) bool {
	r.fetchCtrlMu.Lock()
	if !r.pausedParts[partition] {
		r.fetchCtrlMu.Unlock()
		return false
	}
	delete(r.pausedParts, partition)
	if fc != nil && r.topic != "" {
		fc.ResumeFetchPartitions(map[string][]int32{r.topic: {partition}})
	}
	r.fetchCtrlMu.Unlock()

	if r.provider != nil {
		r.provider.deliveryMetrics.consumerPausedPartitions.Add(-1)
	}
	logx.Infow("mq_kafka_reliable_partition_resumed",
		logx.Field("subject", r.subject),
		logx.Field("topic", r.topic),
		logx.Field("group", r.options.Group),
		logx.Field("partition", partition),
		logx.Field("pending_offsets", pendingOffsets),
	)
	return true
}

func (r *kafkaConsumerRunner) clearPartitionPause(fc kafkaConsumerFetchClient, partition int32) {
	r.fetchCtrlMu.Lock()
	wasPaused := r.pausedParts[partition]
	if wasPaused {
		delete(r.pausedParts, partition)
		if fc != nil && r.topic != "" {
			fc.ResumeFetchPartitions(map[string][]int32{r.topic: {partition}})
		}
	}
	r.fetchCtrlMu.Unlock()
	if wasPaused && r.provider != nil {
		r.provider.deliveryMetrics.consumerPausedPartitions.Add(-1)
	}
}

func (r *kafkaConsumerRunner) pauseTopic(fc kafkaConsumerFetchClient) {
	r.fetchCtrlMu.Lock()
	if r.topicPaused {
		r.fetchCtrlMu.Unlock()
		return
	}
	r.topicPaused = true
	if fc != nil && r.topic != "" {
		fc.PauseFetchTopics(r.topic)
	}
	r.fetchCtrlMu.Unlock()
	if r.provider != nil {
		r.provider.deliveryMetrics.consumerBackpressurePauses.Add(1)
	}
}

func (r *kafkaConsumerRunner) resumeTopic(fc kafkaConsumerFetchClient) {
	r.fetchCtrlMu.Lock()
	if !r.topicPaused {
		r.fetchCtrlMu.Unlock()
		return
	}
	r.topicPaused = false
	if fc != nil && r.topic != "" {
		fc.ResumeFetchTopics(r.topic)
		if len(r.pausedParts) > 0 {
			parts := make([]int32, 0, len(r.pausedParts))
			for part := range r.pausedParts {
				parts = append(parts, part)
			}
			fc.PauseFetchPartitions(map[string][]int32{r.topic: parts})
		}
	}
	r.fetchCtrlMu.Unlock()
}

func (r *kafkaConsumerRunner) computePollLimit(activeQueuedMsgs int64) int {
	if r.highMsgs <= 0 {
		return 0
	}
	avail := r.highMsgs - activeQueuedMsgs
	if avail < 1 {
		avail = 1
	}
	return int(avail)
}

func (r *kafkaConsumerRunner) waitBackpressureAndComputePollLimit(fc kafkaConsumerFetchClient) (int, bool) {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	pausedTopicHere := false
	waitingMsgs := false
	defer func() {
		if pausedTopicHere {
			r.resumeTopic(fc)
		}
	}()

	for {
		if r.ctx.Err() != nil {
			return 0, false
		}

		parts := r.snapshotPartitions()
		pausedCount := 0
		activeQueuedMsgs := int64(0)
		var activePoisonParts []*kafkaPartitionRuntime

		for _, pr := range parts {
			pending := int64(pr.tracker.pendingLen())
			blocked := pr.blockedKeys.Load()
			isPaused := r.isPartitionPaused(pr.partition)

			if !isPaused && r.partPendingHigh > 0 && pending >= r.partPendingHigh {
				headOff, _ := pr.tracker.headOffset()
				r.pausePartition(fc, pr.partition, "head_of_line_blocked", pending, headOff, blocked)
				isPaused = true
			} else if isPaused && pending <= r.partPendingLow && blocked == 0 {
				r.resumePartition(fc, pr.partition, pending)
				isPaused = false
			}

			if isPaused {
				pausedCount++
			} else {
				activeQueuedMsgs += pr.queuedMsgs.Load()
				if blocked > 0 {
					activePoisonParts = append(activePoisonParts, pr)
				}
			}
		}

		_, totalBytes := r.queuedTotals()

		// 当全局活跃预取预算被毒丸分区占满时，优先单分区隔离含毒丸分区，避免饿死健康分区。
		if r.highMsgs > 0 && activeQueuedMsgs >= r.highMsgs && len(activePoisonParts) > 0 {
			for _, pr := range activePoisonParts {
				pending := int64(pr.tracker.pendingLen())
				headOff, _ := pr.tracker.headOffset()
				blocked := pr.blockedKeys.Load()
				if r.pausePartition(fc, pr.partition, "poison_key_backpressure", pending, headOff, blocked) {
					pausedCount++
					activeQueuedMsgs -= pr.queuedMsgs.Load()
				}
			}
			if activeQueuedMsgs < 0 {
				activeQueuedMsgs = 0
			}
		}

		if len(parts) > 0 && pausedCount == len(parts) {
			if ticker == nil {
				ticker = time.NewTicker(50 * time.Millisecond)
			}
			select {
			case <-r.ctx.Done():
				return 0, false
			case <-r.drainCh:
			case <-ticker.C:
			}
			continue
		}

		overHighMsgs := r.highMsgs > 0 && activeQueuedMsgs >= r.highMsgs
		overHighBytes := r.highBytes > 0 && totalBytes >= r.highBytes
		belowLowMsgs := r.highMsgs <= 0 || activeQueuedMsgs <= r.lowMsgs
		belowLowBytes := r.highBytes <= 0 || totalBytes <= r.lowBytes

		// 仅超字节硬上限时暂停整个主题 fetch；常规 highMsgs 背压仅停止 PollRecords，
		// 保留 franz-go 已拉取解压的 bufferedFetches，避免丢缓冲重拉放大。
		if overHighBytes && !pausedTopicHere {
			r.pauseTopic(fc)
			pausedTopicHere = true
		}
		if overHighMsgs {
			waitingMsgs = true
		}

		if pausedTopicHere {
			if belowLowBytes && (!waitingMsgs || belowLowMsgs) {
				r.resumeTopic(fc)
				pausedTopicHere = false
				waitingMsgs = false
				return r.computePollLimit(activeQueuedMsgs), true
			}
		} else if waitingMsgs {
			if belowLowMsgs {
				waitingMsgs = false
				return r.computePollLimit(activeQueuedMsgs), true
			}
		} else {
			return r.computePollLimit(activeQueuedMsgs), true
		}

		if ticker == nil {
			ticker = time.NewTicker(50 * time.Millisecond)
		}
		select {
		case <-r.ctx.Done():
			return 0, false
		case <-r.drainCh:
		case <-ticker.C:
		}
	}
}

func (r *kafkaConsumerRunner) cleanupPartitionsAndCapacityOnStop() {
	parts := r.snapshotPartitions()
	for _, pr := range parts {
		r.resetPartitionAccounting(pr)
	}
	r.fetchCtrlMu.Lock()
	r.topicPaused = false
	pausedCount := len(r.pausedParts)
	r.pausedParts = make(map[int32]bool)
	r.fetchCtrlMu.Unlock()
	if pausedCount > 0 && r.provider != nil {
		r.provider.deliveryMetrics.consumerPausedPartitions.Add(-int64(pausedCount))
	}
	if r.capacityRegistered && r.highMsgs > 0 && r.provider != nil {
		r.provider.deliveryMetrics.consumerPrefetchCapacity.Add(-r.highMsgs)
	}
	r.capacityRegistered = false
}

func (r *kafkaConsumerRunner) run() {
	if r.highMsgs <= 0 || r.highBytes <= 0 || r.partPendingHigh <= 0 {
		r.configureBackpressureLimits(0)
	}
	if !r.capacityRegistered && r.highMsgs > 0 && r.provider != nil {
		r.provider.deliveryMetrics.consumerPrefetchCapacity.Add(r.highMsgs)
		r.capacityRegistered = true
	}
	defer func() {
		r.cleanupPartitionsAndCapacityOnStop()
		if r.done != nil {
			close(r.done)
		}
	}()

	fc := r.fetchClient()
	if fc == nil {
		return
	}

	commitDone := make(chan struct{})
	go func() {
		defer close(commitDone)
		r.runCommitLoop()
	}()

	for {
		maxPoll, ok := r.waitBackpressureAndComputePollLimit(fc)
		if !ok {
			break
		}
		parts, errs := fc.PollRecords(r.ctx, maxPoll)
		if r.ctx.Err() != nil {
			break
		}
		if len(errs) > 0 {
			for _, fe := range errs {
				if fe.Err != nil && !errors.Is(fe.Err, context.Canceled) {
					time.Sleep(25 * time.Millisecond)
					break
				}
			}
		}
		for _, fp := range parts {
			if fp.Topic != r.topic || len(fp.Records) == 0 {
				continue
			}
			r.partMu.Lock()
			pr := r.parts[fp.Partition]
			r.partMu.Unlock()
			if pr == nil {
				continue
			}
			r.dispatchPartitionRecords(pr, fp.Records)
		}
	}

	r.cancelAndWaitPartitions()
	<-commitDone
	r.flushCommits(true)
	r.cleanupPartitionsAndCapacityOnStop()
	fc.Close()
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
	var failedPartSet map[int32]bool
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
					if failedPartSet == nil {
						failedPartSet = make(map[int32]bool)
					}
					failedPartSet[partResp.Partition] = true
					if tr := committedTrackers[partResp.Partition]; tr != nil {
						tr.restoreDirtyIfUnchanged(eo)
					}
				}
			}
		}
	})
	if syncCommit && !failed {
		for part, eo := range topicMap {
			if !failedPartSet[part] {
				if tr := committedTrackers[part]; tr != nil {
					tr.clearDirtyUpTo(eo)
				}
			}
		}
	}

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
	var batchBytes int64
	for _, rec := range records {
		batchBytes += kafkaRecordApproxBytes(rec)
	}
	pr.tracker.enqueueBatch(records)
	r.addPartitionQueued(pr, int64(len(records)), batchBytes)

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
		if r.provider != nil {
			r.provider.deliveryMetrics.scheduled.Add(1)
		}
		queue := kq
		go func() {
			defer pr.inprog.Done()
			r.drainKeyQueue(pr, queue)
		}()
	}
}

func (r *kafkaConsumerRunner) drainKeyQueue(pr *kafkaPartitionRuntime, kq *kafkaKeyQueue) {
	defer func() {
		r.setKeyBlocked(pr, kq, false)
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
			if !r.processBatchWithRetry(pr, kq, batch) {
				kq.mu.Lock()
				kq.running = false
				kq.mu.Unlock()
				return
			}
			var doneBytes int64
			for _, rec := range batch {
				doneBytes += kafkaRecordApproxBytes(rec)
			}
			kq.mu.Lock()
			rem := len(kq.items) - len(batch)
			copy(kq.items, kq.items[len(batch):])
			for i := rem; i < len(kq.items); i++ {
				kq.items[i] = nil
			}
			kq.items = maybeShrinkRecordQueue(kq.items[:rem])
			kq.mu.Unlock()
			r.addPartitionQueued(pr, -int64(len(batch)), -doneBytes)
			pending := int64(pr.tracker.pendingLen())
			if r.isPartitionPaused(pr.partition) && pending <= r.partPendingLow && pr.blockedKeys.Load() == 0 {
				r.resumePartition(r.fetchClient(), pr.partition, pending)
			}
			r.signalDrain()
			continue
		}

		head := kq.items[0]
		kq.mu.Unlock()
		if !r.processSingleWithRetry(pr, kq, head) {
			kq.mu.Lock()
			kq.running = false
			kq.mu.Unlock()
			return
		}
		doneBytes := kafkaRecordApproxBytes(head)
		kq.mu.Lock()
		rem := len(kq.items) - 1
		copy(kq.items, kq.items[1:])
		kq.items[rem] = nil
		kq.items = maybeShrinkRecordQueue(kq.items[:rem])
		kq.mu.Unlock()
		r.addPartitionQueued(pr, -1, -doneBytes)
		pending := int64(pr.tracker.pendingLen())
		if r.isPartitionPaused(pr.partition) && pending <= r.partPendingLow && pr.blockedKeys.Load() == 0 {
			r.resumePartition(r.fetchClient(), pr.partition, pending)
		}
		r.signalDrain()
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

func (r *kafkaConsumerRunner) acquireSlot(ctx context.Context, isolated bool) bool {
	if isolated && cap(r.sem) > 1 && len(r.sem) >= cap(r.sem)-1 {
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		}
	}
	select {
	case r.sem <- struct{}{}:
		if r.provider != nil {
			active := r.provider.deliveryMetrics.inflight.Add(1)
			for old := r.provider.deliveryMetrics.peakInflight.Load(); active > old && !r.provider.deliveryMetrics.peakInflight.CompareAndSwap(old, active); old = r.provider.deliveryMetrics.peakInflight.Load() {
			}
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *kafkaConsumerRunner) releaseSlot() {
	if r.provider != nil {
		r.provider.deliveryMetrics.inflight.Add(-1)
	}
	<-r.sem
}

type kafkaDeliveryFailureInfo struct {
	mode          string
	key           string
	firstOffset   int64
	batchSize     int
	attempt       int
	firstFailedAt time.Time
	lastLogAt     *time.Time
	err           error
	backoff       []time.Duration
	hasDLQ        bool
}

func (r *kafkaConsumerRunner) handleDeliveryFailure(
	pr *kafkaPartitionRuntime,
	kq *kafkaKeyQueue,
	info kafkaDeliveryFailureInfo,
) time.Duration {
	delay := r.retryDelay(info.backoff, info.attempt)
	now := time.Now()
	blockedMs := int64(0)
	if !info.firstFailedAt.IsZero() {
		blockedMs = now.Sub(info.firstFailedAt).Milliseconds()
	}
	pending := pr.tracker.pendingLen()
	headOff, hasHead := pr.tracker.headOffset()
	headBlocked := hasHead && headOff == info.firstOffset

	threshold := r.poisonThreshold
	if threshold <= 0 {
		threshold = defaultKafkaPoisonKeyThreshold
	}
	enteredBlocked := false
	if !info.hasDLQ && info.attempt >= threshold {
		enteredBlocked = r.setKeyBlocked(pr, kq, true)
		if enteredBlocked {
			r.signalDrain()
		}
	}

	if enteredBlocked || shouldLogKafkaFailure(info.attempt, now, *info.lastLogAt, r.logInterval()) {
		*info.lastLogAt = now
		event := "mq_kafka_reliable_handler_failed"
		if enteredBlocked {
			event = "mq_kafka_reliable_poison_key_blocked"
		}
		logx.Errorw(event,
			logx.Field("subject", r.subject),
			logx.Field("topic", r.topic),
			logx.Field("group", r.options.Group),
			logx.Field("partition", pr.partition),
			logx.Field("first_offset", info.firstOffset),
			logx.Field("batch_size", info.batchSize),
			logx.Field("mode", info.mode),
			logx.Field("key_hash", kafkaKeyHash(info.key)),
			logx.Field("attempt", info.attempt),
			logx.Field("blocked_duration_ms", blockedMs),
			logx.Field("next_backoff_ms", delay.Milliseconds()),
			logx.Field("failure_class", kafkaFailureClass(info.err)),
			logx.Field("error_type", fmt.Sprintf("%T", info.err)),
			logx.Field("error_hash", kafkaErrorHash(info.err)),
			logx.Field("partition_pending", pending),
			logx.Field("partition_head_offset", headOff),
			logx.Field("partition_head_blocked", headBlocked),
		)
	}
	return delay
}

func (r *kafkaConsumerRunner) recordDeliverySuccess(
	pr *kafkaPartitionRuntime,
	kq *kafkaKeyQueue,
	mode string,
	key string,
	firstOffset int64,
	attempt int,
	firstFailedAt time.Time,
) {
	wasBlocked := r.setKeyBlocked(pr, kq, false)
	if attempt > 0 {
		blockedMs := int64(0)
		if !firstFailedAt.IsZero() {
			blockedMs = time.Since(firstFailedAt).Milliseconds()
		}
		logx.Infow("mq_kafka_reliable_key_recovered",
			logx.Field("subject", r.subject),
			logx.Field("topic", r.topic),
			logx.Field("group", r.options.Group),
			logx.Field("partition", pr.partition),
			logx.Field("first_offset", firstOffset),
			logx.Field("mode", mode),
			logx.Field("key_hash", kafkaKeyHash(key)),
			logx.Field("attempts", attempt+1),
			logx.Field("blocked_duration_ms", blockedMs),
			logx.Field("was_poison_blocked", wasBlocked),
		)
		r.signalDrain()
	}
}

func (r *kafkaConsumerRunner) processSingleWithRetry(pr *kafkaPartitionRuntime, kq *kafkaKeyQueue, rec *kgo.Record) bool {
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
	hasDLQ := maxDeliveries > 0 && dlqSubject != ""
	key := ""
	if kq != nil {
		key = kq.key
	}

	attempt := 0
	var firstFailedAt time.Time
	var lastLogAt time.Time
	for {
		if pr.ctx.Err() != nil {
			return false
		}
		if !r.acquireSlot(pr.ctx, kq.isBlocked()) {
			return false
		}
		msg := &Message{
			ID:      kafkaRecordID(rec),
			Subject: r.subject,
			Data:    rec.Value,
			Ack:     func() error { return nil },
		}
		started := time.Now()
		if r.provider != nil {
			r.provider.deliveryMetrics.handlerCalls.Add(1)
		}
		err := r.invokeSingle(pr.ctx, handlerTimeout, msg)
		if r.provider != nil {
			r.provider.deliveryMetrics.handlerNanos.Add(time.Since(started).Nanoseconds())
		}
		r.releaseSlot()

		if err == nil {
			r.recordDeliverySuccess(pr, kq, "single", key, rec.Offset, attempt, firstFailedAt)
			if pr.tracker.markDoneOffsets([]int64{rec.Offset}) {
				r.notifyCommit()
			}
			return true
		}
		if pr.ctx.Err() != nil {
			return false
		}
		attempt++
		if firstFailedAt.IsZero() {
			firstFailedAt = time.Now()
		}
		if r.provider != nil {
			r.provider.lifecycleMetrics.redelivered.Add(1)
		}

		if hasDLQ && attempt >= maxDeliveries {
			dlqErr := r.sendToDLQ(pr.ctx, dlqSubject, rec)
			if dlqErr == nil {
				if r.provider != nil {
					r.provider.lifecycleMetrics.deadLetters.Add(1)
				}
				r.recordDeliverySuccess(pr, kq, "single", key, rec.Offset, attempt, firstFailedAt)
				if pr.tracker.markDoneOffsets([]int64{rec.Offset}) {
					r.notifyCommit()
				}
				return true
			}
			if r.provider != nil {
				r.provider.lifecycleMetrics.deadLetterFailed.Add(1)
			}
			if shouldLogKafkaFailure(attempt, time.Now(), lastLogAt, r.logInterval()) {
				logx.Errorw("mq_kafka_reliable_dead_letter_failed",
					logx.Field("subject", r.subject),
					logx.Field("dlq_subject", dlqSubject),
					logx.Field("group", r.options.Group),
					logx.Field("partition", pr.partition),
					logx.Field("offset", rec.Offset),
					logx.Field("failure_class", kafkaFailureClass(dlqErr)),
					logx.Field("error_type", fmt.Sprintf("%T", dlqErr)),
					logx.Field("error_hash", kafkaErrorHash(dlqErr)),
				)
			}
		}

		delay := r.handleDeliveryFailure(pr, kq, kafkaDeliveryFailureInfo{
			mode:          "single",
			key:           key,
			firstOffset:   rec.Offset,
			batchSize:     1,
			attempt:       attempt,
			firstFailedAt: firstFailedAt,
			lastLogAt:     &lastLogAt,
			err:           err,
			backoff:       backoff,
			hasDLQ:        hasDLQ,
		})
		timer := time.NewTimer(delay)
		select {
		case <-pr.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (r *kafkaConsumerRunner) processBatchWithRetry(pr *kafkaPartitionRuntime, kq *kafkaKeyQueue, batch []*kgo.Record) bool {
	key := ""
	if kq != nil {
		key = kq.key
	}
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
	var backoff []time.Duration
	var handlerTimeout time.Duration
	if r.options.lifecycle != nil {
		backoff = r.options.lifecycle.Retry.Backoff
		handlerTimeout = r.options.lifecycle.Retry.HandlerTimeout
	}
	attempt := 0
	var firstFailedAt time.Time
	var lastLogAt time.Time
	for {
		if pr.ctx.Err() != nil {
			return false
		}
		if !r.acquireSlot(pr.ctx, kq.isBlocked()) {
			return false
		}
		if r.provider != nil {
			r.provider.deliveryMetrics.batchCalls.Add(1)
			r.provider.deliveryMetrics.batchMessages.Add(int64(len(msgs)))
			for old := r.provider.deliveryMetrics.batchPeak.Load(); int64(len(msgs)) > old && !r.provider.deliveryMetrics.batchPeak.CompareAndSwap(old, int64(len(msgs))); old = r.provider.deliveryMetrics.batchPeak.Load() {
			}
		}
		workCtx := pr.ctx
		var workCancel context.CancelFunc
		if handlerTimeout > 0 {
			workCtx, workCancel = context.WithTimeout(pr.ctx, handlerTimeout)
		}
		started := time.Now()
		if r.provider != nil {
			r.provider.deliveryMetrics.handlerCalls.Add(1)
		}
		err := invokeSharedBatchHandler(workCtx, key, msgs, r.batchHandle)
		if err == nil && handlerTimeout > 0 && errors.Is(workCtx.Err(), context.DeadlineExceeded) {
			err = workCtx.Err()
		}
		if r.provider != nil {
			r.provider.deliveryMetrics.handlerNanos.Add(time.Since(started).Nanoseconds())
		}
		if workCancel != nil {
			workCancel()
		}
		r.releaseSlot()

		if err == nil {
			if r.provider != nil {
				r.provider.deliveryMetrics.batchAcked.Add(int64(len(msgs)))
			}
			r.recordDeliverySuccess(pr, kq, "shared_batch", key, offsets[0], attempt, firstFailedAt)
			if pr.tracker.markDoneOffsets(offsets) {
				r.notifyCommit()
			}
			return true
		}
		if r.provider != nil {
			r.provider.deliveryMetrics.batchFailed.Add(1)
		}
		if pr.ctx.Err() != nil {
			return false
		}
		attempt++
		if firstFailedAt.IsZero() {
			firstFailedAt = time.Now()
		}
		if r.provider != nil {
			r.provider.lifecycleMetrics.redelivered.Add(int64(len(msgs)))
		}
		delay := r.handleDeliveryFailure(pr, kq, kafkaDeliveryFailureInfo{
			mode:          "shared_batch",
			key:           key,
			firstOffset:   offsets[0],
			batchSize:     len(msgs),
			attempt:       attempt,
			firstFailedAt: firstFailedAt,
			lastLogAt:     &lastLogAt,
			err:           err,
			backoff:       backoff,
			hasDLQ:        false,
		})
		timer := time.NewTimer(delay)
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
	if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx.Err()
	}
	return nil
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
	if attempt < 1 {
		attempt = 1
	}
	idx := attempt - 1
	if len(backoff) > 0 {
		if idx < len(backoff) {
			if backoff[idx] > 0 {
				return backoff[idx]
			}
			return 250 * time.Millisecond
		}
		base := backoff[len(backoff)-1]
		if base <= 0 {
			base = 250 * time.Millisecond
		}
		capMax := defaultKafkaMaxRetryBackoff
		if base > capMax {
			capMax = base
		}
		shift := idx - len(backoff) + 1
		delay := base
		for i := 0; i < shift; i++ {
			if delay >= capMax/2 {
				delay = capMax
				break
			}
			delay *= 2
		}
		if delay > capMax {
			delay = capMax
		}
		return delay
	}
	if idx >= len(defaultKafkaRetryBackoffSteps) {
		return defaultKafkaMaxRetryBackoff
	}
	return defaultKafkaRetryBackoffSteps[idx]
}

func kafkaRecordApproxBytes(rec *kgo.Record) int64 {
	if rec == nil {
		return 0
	}
	total := kafkaRecordFixedOverhead + int64(len(rec.Key)) + int64(len(rec.Value))
	for _, h := range rec.Headers {
		total += int64(len(h.Key) + len(h.Value))
	}
	return total
}

func kafkaKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

func kafkaErrorHash(err error) string {
	if err == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(err.Error()))
	return hex.EncodeToString(sum[:8])
}

func kafkaFailureClass(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "handler_timeout"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, ErrOrderingKeyRequired), errors.Is(err, ErrSharedKeyBatchOptions):
		return "contract_invalid"
	case strings.Contains(err.Error(), "handler panic:"):
		return "handler_panic"
	default:
		return "handler_failed"
	}
}

func shouldLogKafkaFailure(attempt int, now, lastLogAt time.Time, interval time.Duration) bool {
	if attempt <= 1 {
		return true
	}
	if attempt <= 8 {
		return attempt&(attempt-1) == 0
	}
	if interval <= 0 {
		interval = defaultKafkaFailureLogInterval
	}
	return lastLogAt.IsZero() || now.Sub(lastLogAt) >= interval
}

// Unused atomic suppression helper for static linters if needed later
var _ = atomic.Bool{}
