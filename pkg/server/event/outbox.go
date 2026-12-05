// 本文件复用标准Outbox持久原件，按key屏障、有界重试窗口及可选批量确认可靠外发。
package event

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/zeromicro/go-zero/core/logx"
)

// OutboxMessage 是框架 Outbox 发布器需要的最小事件记录。
// 业务模型负责把本地 Outbox 表转换成该结构，发布器不理解业务表。
type OutboxMessage struct {
	ID             uint
	EventID        string
	EventType      string
	Subject        string
	Payload        []byte
	TraceID        string
	IdempotencyKey string
	ShardKey       string
}

// OutboxStore 只负责访问本服务本地 Outbox 表。
// 可靠性来自业务事实与 Outbox 在同一数据库事务内提交。
//
// LoadPending 必须按持久化 earliest-first 顺序返回 unpublished 记录
// （通常按主键/创建时间升序）。跨重启的同 key 屏障依赖该顺序；乱序返回会导致越序发布。
type OutboxStore interface {
	LoadPending(ctx context.Context, limit int) ([]OutboxMessage, error)
	MarkPublished(ctx context.Context, message OutboxMessage) error
}

// OutboxStoreSkipBlocked 是可选扩展：LoadPending 时跳过指定 OrderingKey（ShardKey），
// 避免单 hot key 卡死占满 batch 后饿死其他 key。实现方应对 skip 后的结果仍保持 earliest-first。
type OutboxStoreSkipBlocked interface {
	LoadPendingSkipping(ctx context.Context, limit int, skipOrderingKeys []string) ([]OutboxMessage, error)
}

// OutboxBatchMarker 是可选扩展：一次事务确认一批已成功发布到 MQ 的记录。
// 未实现时框架继续逐条调用 MarkPublished。空切片必须立即成功且不开事务。
// 实现必须单事务全成或全败；已确认记录视为成功。崩溃发生在 MQ 发布后、
// 本方法提交前时只形成 at-least-once 重复投递，消费者继续用 EventID 幂等。
// nil 仅表示全部请求记录已持久确认；缺失/无效记录必须返回错误，不得静默跳过。
// 确认失败可能重放整批已发布前缀；同 key 串行 Publish 不代表重复消息也单调有序。
// 此确认只更新 Outbox 发布状态，不代表消费者 ACK，也不授权回收 Broker 消息。
type OutboxBatchMarker interface {
	MarkPublishedBatch(ctx context.Context, messages []OutboxMessage) error
}

// OutboxAdmission 在发布器开始操作前检查服务自身状态。
// 使用接口保持 OutboxOptions 的可比较性；零值不增加准入限制。
type OutboxAdmission interface{ CheckServiceAdmission() error }

type OutboxOptions struct {
	// Admission 是可选本地检查；失败时保留未发布记录供恢复后重试。
	Admission     OutboxAdmission
	SourceService string
	Store         OutboxStore
	Interval      time.Duration
	BatchSize     int
	// KeyConcurrency 是同一次 drain 中可并行推进的 OrderingKey 数。
	// 零值和 1 保持历史串行行为；只有调用方显式设置大于 1 才启用分键并发。
	KeyConcurrency int
	External       bool
}

type outboxPublisher struct {
	// 下列退避状态只由run/drain所在发布器goroutine访问，不持久化业务决定。
	blocked        map[string]struct{}
	retryAt        time.Time
	retryExpedited bool

	admission       func() error
	source          string
	store           OutboxStore
	interval        time.Duration
	batch           int
	keyConcurrency  int
	external        bool
	singleActive    bool
	leaderToken     string
	bridge          *ServiceEventBridge
	notify          chan struct{}
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	depth           atomic.Int64
	failures        atomic.Uint64
	loadFailed      atomic.Bool
	loadNanos       atomic.Uint64
	publishNanos    atomic.Uint64
	markNanos       atomic.Uint64
	loadAttempts    atomic.Uint64
	publishAttempts atomic.Uint64
	markAttempts    atomic.Uint64
	lastBatch       atomic.Int64
	activeLanes     atomic.Int64
	blockedKeys     atomic.Int64
	workerInflight  atomic.Int64
	workerPeak      atomic.Int64
}

func newOutboxPublisher(bridge *ServiceEventBridge, options OutboxOptions) (*outboxPublisher, error) {
	if bridge == nil || bridge.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	if options.Store == nil {
		return nil, errors.New("event outbox store is nil")
	}
	if options.SourceService == "" {
		return nil, errors.New("event outbox source service is empty")
	}
	if options.Interval <= 0 {
		interval := 100 * time.Millisecond
		if raw := strings.TrimSpace(os.Getenv("CORE_OUTBOX_INTERVAL_MS")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 5 && parsed <= 1000 {
				interval = time.Duration(parsed) * time.Millisecond
			}
		}
		options.Interval = interval
	}
	if options.BatchSize <= 0 {
		batch := 100
		if raw := strings.TrimSpace(os.Getenv("CORE_OUTBOX_BATCH_SIZE")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 1 && parsed <= 4000 {
				batch = parsed
			}
		}
		options.BatchSize = batch
	}
	if options.KeyConcurrency <= 0 {
		options.KeyConcurrency = 1
	}
	singleActive := false
	leaderToken := ""
	if raw := strings.TrimSpace(os.Getenv("CORE_OUTBOX_SINGLE_ACTIVE")); raw != "" {
		if parsed, err := strconv.ParseBool(raw); err == nil && parsed {
			var nonce [16]byte
			_, _ = rand.Read(nonce[:])
			singleActive = true
			leaderToken = hex.EncodeToString(nonce[:])
		}
	}
	ctx, cancel := context.WithCancel(bridge.ctx)
	publisher := &outboxPublisher{
		source: options.SourceService, store: options.Store, interval: options.Interval,
		batch: options.BatchSize, keyConcurrency: options.KeyConcurrency,
		external: options.External, singleActive: singleActive, leaderToken: leaderToken,
		bridge: bridge, notify: make(chan struct{}, 1), cancel: cancel,
	}
	if options.Admission != nil {
		publisher.admission = options.Admission.CheckServiceAdmission
	}
	publisher.wg.Add(1)
	go publisher.run(ctx)
	return publisher, nil
}

func (p *outboxPublisher) run(ctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	retry := time.NewTimer(time.Hour)
	retry.Stop()
	defer retry.Stop()
	for {
		var retryWake <-chan time.Time
		if len(p.blocked) > 0 && !p.retryAt.IsZero() {
			wait := time.Until(p.retryAt)
			if wait < 0 {
				wait = 0
			}
			retry.Reset(wait)
			retryWake = retry.C
		} else {
			retry.Stop()
		}
		select {
		case <-ctx.Done():
			return
		case <-p.notify:
			p.advanceOutboxRetry(time.Now(), true)
			p.drain(ctx)
		case <-retryWake:
			p.drain(ctx)
		case <-ticker.C:
			p.drain(ctx)
		}
	}
}

func (p *outboxPublisher) drain(ctx context.Context) {
	// 屏障属于发布器退避窗口，不属于可无限延长的健康drain；到期重新读取原earliest-first。
	if p.blocked == nil {
		p.blocked = make(map[string]struct{})
	}
	blocked := p.blocked
	noProgressRounds := 0
	shortTailChecks := 0
	var lastLeaderRenewAt time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		p.advanceOutboxRetry(time.Now(), false)
		if p.admission != nil && p.admission() != nil {
			return
		}
		if p.singleActive && p.bridge != nil && p.external {
			if lastLeaderRenewAt.IsZero() || time.Since(lastLeaderRenewAt) >= 750*time.Millisecond {
				held, leaderErr := p.bridge.tryHoldOutboxLeader(ctx, p.source, p.leaderToken, 2*time.Second)
				if leaderErr != nil {
					p.failures.Add(1)
					logx.Errorw("event_outbox_leader_failed", logx.Field("service", p.source), logx.Field("error", leaderErr))
					return
				}
				if !held {
					return
				}
				lastLeaderRenewAt = time.Now()
			}
		}
		// 一个批次最多新增batch个失败key；跨批前达到两批预算即退回原worker，等到期或一次显式提前重试。
		// 因此集合峰值最多3*batch-1，不随持续输入无限增长；达限形成明确容量背压。
		if p.batch > 0 && len(blocked)/p.batch >= 2 {
			return
		}
		items, err := p.loadPending(ctx, blocked)
		if err != nil {
			p.loadFailed.Store(true)
			p.failures.Add(1)
			logx.Errorw("event_outbox_load_failed", logx.Field("service", p.source), logx.Field("error", err))
			return
		}
		p.loadFailed.Store(false)
		p.depth.Store(int64(len(items)))
		p.lastBatch.Store(int64(len(items)))
		if len(items) == 0 {
			return
		}
		progressed := p.publishBatch(ctx, items, blocked)
		if len(blocked) > 0 && p.retryAt.IsZero() {
			delay := p.interval
			if delay <= 0 {
				delay = 100 * time.Millisecond
			}
			p.retryAt = time.Now().Add(delay)
		}
		p.blockedKeys.Store(int64(len(blocked)))
		if progressed {
			noProgressRounds = 0
			if len(items) < p.batch {
				if shortTailChecks >= 1 {
					return
				}
				shortTailChecks++
				continue
			}
			shortTailChecks = 0
			continue
		}
		// 本批无进展：若 store 支持 skip blocked key，再拉一轮，避免 hot key 饿死其他 key。
		noProgressRounds++
		if noProgressRounds >= 2 {
			return
		}
		if _, ok := p.store.(OutboxStoreSkipBlocked); ok && len(blocked) > 0 {
			continue
		}
		return
	}
}

type outboxLaneResult struct {
	key       string
	published []OutboxMessage
	failed    bool
}

// publishBatch 在同 key 内逐条 Publish，在不同 key 间按显式上限并行。
// 若 store 实现 OutboxBatchMarker，先发布成功前缀再一次确认；否则保持逐条 MarkPublished。
// blocked 只由调用方 goroutine 更新，worker 不共享修改该 map。
func (p *outboxPublisher) publishBatch(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
) bool {
	marker, batchMark := p.store.(OutboxBatchMarker)
	if p.keyConcurrency <= 1 {
		if batchMark {
			return p.publishSerialThenMarkBatch(ctx, items, blocked, marker)
		}
		return p.publishSerialAndMarkEach(ctx, items, blocked)
	}
	if batchMark {
		return p.publishKeyedThenMarkBatch(ctx, items, blocked, marker)
	}
	return p.publishKeyedAndMarkEach(ctx, items, blocked)
}

func (p *outboxPublisher) publishSerialAndMarkEach(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
) bool {
	progressed := false
	p.activeLanes.Store(1)
	defer p.activeLanes.Store(0)
	for _, item := range items {
		key := outboxOrderingKey(item)
		if _, skip := blocked[key]; skip {
			continue
		}
		p.beginOutboxWorker()
		err := p.publish(ctx, item)
		if err != nil {
			p.endOutboxWorker()
			p.failures.Add(1)
			logx.Errorw("event_outbox_publish_failed", logx.Field("service", p.source), logx.Field("event_type", item.EventType), logx.Field("event_id", item.EventID), logx.Field("ordering_key", key), logx.Field("error", err))
			blocked[key] = struct{}{}
			continue
		}
		if err := p.markPublished(ctx, item); err != nil {
			p.endOutboxWorker()
			p.failures.Add(1)
			logx.Errorw("event_outbox_mark_failed", logx.Field("service", p.source), logx.Field("event_type", item.EventType), logx.Field("event_id", item.EventID), logx.Field("ordering_key", key), logx.Field("error", err))
			blocked[key] = struct{}{}
			continue
		}
		p.endOutboxWorker()
		p.depth.Add(-1)
		progressed = true
	}
	return progressed
}

func (p *outboxPublisher) publishSerialThenMarkBatch(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
	marker OutboxBatchMarker,
) bool {
	published := make([]OutboxMessage, 0, len(items))
	p.activeLanes.Store(1)
	defer p.activeLanes.Store(0)
	for _, item := range items {
		key := outboxOrderingKey(item)
		if _, skip := blocked[key]; skip {
			continue
		}
		p.beginOutboxWorker()
		err := p.publish(ctx, item)
		p.endOutboxWorker()
		if err != nil {
			p.failures.Add(1)
			logx.Errorw("event_outbox_publish_failed", logx.Field("service", p.source), logx.Field("event_type", item.EventType), logx.Field("event_id", item.EventID), logx.Field("ordering_key", key), logx.Field("error", err))
			blocked[key] = struct{}{}
			continue
		}
		published = append(published, item)
	}
	return p.confirmPublishedBatch(ctx, published, blocked, marker)
}

func (p *outboxPublisher) splitUnblockedLanes(
	items []OutboxMessage,
	blocked map[string]struct{},
) (map[string][]OutboxMessage, []string) {
	lanes := make(map[string][]OutboxMessage)
	keys := make([]string, 0)
	for _, item := range items {
		key := outboxOrderingKey(item)
		if _, skip := blocked[key]; skip {
			continue
		}
		if _, exists := lanes[key]; !exists {
			keys = append(keys, key)
		}
		lanes[key] = append(lanes[key], item)
	}
	return lanes, keys
}

func (p *outboxPublisher) publishKeyedAndMarkEach(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
) bool {
	lanes, keys := p.splitUnblockedLanes(items, blocked)
	if len(keys) == 0 {
		return false
	}
	results := p.runKeyedLanes(ctx, keys, lanes, true)
	progressed := false
	for _, result := range results {
		if len(result.published) > 0 {
			progressed = true
		}
		if result.failed {
			blocked[result.key] = struct{}{}
		}
	}
	return progressed
}

func (p *outboxPublisher) publishKeyedThenMarkBatch(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
	marker OutboxBatchMarker,
) bool {
	if p.external && p.bridge != nil && p.bridge.hasBatchExternal() {
		return p.publishKeyedWaveThenMarkBatch(ctx, items, blocked, marker)
	}
	lanes, keys := p.splitUnblockedLanes(items, blocked)
	if len(keys) == 0 {
		return false
	}
	results := p.runKeyedLanes(ctx, keys, lanes, false)
	published := make([]OutboxMessage, 0)
	for _, result := range results {
		if result.failed {
			blocked[result.key] = struct{}{}
		}
		published = append(published, result.published...)
	}
	return p.confirmPublishedBatch(ctx, published, blocked, marker)
}

type outboxPreparedItem struct {
	item OutboxMessage
	env  *Envelope
	key  string
	req  PublishRequest
}

const defaultAtomicOutboxPerLaneWaveCap = 256

func (p *outboxPublisher) publishKeyedWaveThenMarkBatch(
	ctx context.Context,
	items []OutboxMessage,
	blocked map[string]struct{},
	marker OutboxBatchMarker,
) bool {
	lanes, keys := p.splitUnblockedLanes(items, blocked)
	if len(keys) == 0 {
		return false
	}
	p.activeLanes.Store(int64(len(keys)))
	defer p.activeLanes.Store(0)

	p.beginOutboxWorker()
	start := time.Now()

	var admissionErr error
	if p.admission != nil {
		admissionErr = p.admission()
	}

	perLaneWaveCap := 1
	if p.bridge.hasAtomicKeyedBatchExternal() {
		perLaneWaveCap = defaultAtomicOutboxPerLaneWaveCap
	}

	laneSeq := make(map[string]int, len(lanes))
	maxWave := 0
	itemWaves := make([]int, 0, len(items))
	activeItems := make([]OutboxMessage, 0, len(items))
	activeKeys := make([]string, 0, len(items))
	for _, item := range items {
		key := outboxOrderingKey(item)
		if _, skip := blocked[key]; skip {
			continue
		}
		idx := laneSeq[key]
		laneSeq[key] = idx + 1
		w := idx / perLaneWaveCap
		if w > maxWave {
			maxWave = w
		}
		activeItems = append(activeItems, item)
		activeKeys = append(activeKeys, key)
		itemWaves = append(itemWaves, w)
	}

	waves := make([][]int, maxWave+1)
	for i, w := range itemWaves {
		waves[w] = append(waves[w], i)
	}

	failedKeys := make(map[string]bool, len(lanes))
	attempts := uint64(0)
	published := make([]OutboxMessage, 0, len(activeItems))

	// 仅当底层 BatchExternalPublisher 显式声明原子有序能力时才允许同 OrderingKey 最多 perLaneWaveCap 条
	// 合并入同一 Pipeline；否则退回单波次（每 key 每波 1 条），杜绝前驱失败后后继越序写入 broker。
	for _, waveIdxs := range waves {
		if ctx.Err() != nil {
			for _, remKey := range keys {
				if !failedKeys[remKey] {
					blocked[remKey] = struct{}{}
				}
			}
			break
		}
		prepared := make([]outboxPreparedItem, 0, len(waveIdxs))
		extRequests := make([]PublishRequest, 0, len(waveIdxs))
		for _, pos := range waveIdxs {
			key := activeKeys[pos]
			if _, skip := blocked[key]; skip || failedKeys[key] {
				continue
			}
			if ctx.Err() != nil {
				for _, remKey := range keys {
					if !failedKeys[remKey] {
						blocked[remKey] = struct{}{}
					}
				}
				break
			}
			item := activeItems[pos]
			attempts++
			var env *Envelope
			var err error
			if admissionErr != nil {
				err = admissionErr
			} else {
				env, err = p.buildEnvelope(item)
				if err == nil {
					var req PublishRequest
					req, err = p.bridge.prepareOutboxPublish(ctx, PublishRequest{
						Class:    ControlDelivery,
						External: p.external,
						Subject:  item.Subject,
						Envelope: env,
					})
					if err == nil {
						prepared = append(prepared, outboxPreparedItem{
							item: item,
							env:  req.Envelope,
							key:  key,
							req:  req,
						})
						extRequests = append(extRequests, req)
						continue
					}
				}
			}
			p.recordPublishOutcome(item, env, err)
			p.failures.Add(1)
			logx.Errorw("event_outbox_publish_failed",
				logx.Field("service", p.source),
				logx.Field("event_type", item.EventType),
				logx.Field("event_id", item.EventID),
				logx.Field("ordering_key", key),
				logx.Field("error", err),
			)
			failedKeys[key] = true
			blocked[key] = struct{}{}
		}
		if len(extRequests) == 0 {
			continue
		}
		extErrs := p.bridge.publishExternalBatch(ctx, extRequests)
		for i, entry := range prepared {
			if failedKeys[entry.key] {
				continue
			}
			var err error
			if i < len(extErrs) {
				err = extErrs[i]
			} else {
				err = ErrExternalProviderUnavailable
			}
			p.recordPublishOutcome(entry.item, entry.env, err)
			if err != nil {
				p.failures.Add(1)
				logx.Errorw("event_outbox_publish_failed",
					logx.Field("service", p.source),
					logx.Field("event_type", entry.item.EventType),
					logx.Field("event_id", entry.item.EventID),
					logx.Field("ordering_key", entry.key),
					logx.Field("error", err),
				)
				failedKeys[entry.key] = true
				blocked[entry.key] = struct{}{}
				continue
			}
			published = append(published, entry.item)
		}
	}
	p.publishAttempts.Add(attempts)
	p.publishNanos.Add(uint64(time.Since(start)))
	p.endOutboxWorker()

	return p.confirmPublishedBatch(ctx, published, blocked, marker)
}

func (p *outboxPublisher) runKeyedLanes(
	ctx context.Context,
	keys []string,
	lanes map[string][]OutboxMessage,
	markEach bool,
) []outboxLaneResult {
	p.activeLanes.Store(int64(len(keys)))
	defer p.activeLanes.Store(0)

	workerLimit := p.keyConcurrency
	if workerLimit > len(keys) {
		workerLimit = len(keys)
	}
	results := make(chan outboxLaneResult, len(keys))
	semaphore := make(chan struct{}, workerLimit)
	var wg sync.WaitGroup
	for _, key := range keys {
		key := key
		lane := lanes[key]
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				results <- outboxLaneResult{key: key, failed: true}
				return
			}
			p.beginOutboxWorker()
			defer p.endOutboxWorker()
			result := outboxLaneResult{key: key}
			for _, item := range lane {
				if err := p.publish(ctx, item); err != nil {
					p.failures.Add(1)
					logx.Errorw("event_outbox_publish_failed", logx.Field("service", p.source), logx.Field("event_type", item.EventType), logx.Field("event_id", item.EventID), logx.Field("ordering_key", key), logx.Field("error", err))
					result.failed = true
					break
				}
				if markEach {
					if err := p.markPublished(ctx, item); err != nil {
						p.failures.Add(1)
						logx.Errorw("event_outbox_mark_failed", logx.Field("service", p.source), logx.Field("event_type", item.EventType), logx.Field("event_id", item.EventID), logx.Field("ordering_key", key), logx.Field("error", err))
						result.failed = true
						break
					}
					p.depth.Add(-1)
				}
				result.published = append(result.published, item)
			}
			results <- result
		}()
	}
	wg.Wait()
	close(results)
	out := make([]outboxLaneResult, 0, len(keys))
	for result := range results {
		out = append(out, result)
	}
	return out
}

func (p *outboxPublisher) confirmPublishedBatch(
	ctx context.Context,
	published []OutboxMessage,
	blocked map[string]struct{},
	marker OutboxBatchMarker,
) bool {
	if len(published) == 0 {
		return false
	}
	start := time.Now()
	p.markAttempts.Add(1)
	markErr := marker.MarkPublishedBatch(ctx, published)
	p.markNanos.Add(uint64(time.Since(start)))
	if err := markErr; err != nil {
		p.failures.Add(1)
		logx.Errorw("event_outbox_mark_failed", logx.Field("service", p.source), logx.Field("batch_size", len(published)), logx.Field("error", err))
		for _, item := range published {
			blocked[outboxOrderingKey(item)] = struct{}{}
		}
		return false
	}
	p.depth.Add(-int64(len(published)))
	return true
}

func (p *outboxPublisher) beginOutboxWorker() {
	current := p.workerInflight.Add(1)
	for {
		peak := p.workerPeak.Load()
		if current <= peak || p.workerPeak.CompareAndSwap(peak, current) {
			return
		}
	}
}

func (p *outboxPublisher) endOutboxWorker() {
	p.workerInflight.Add(-1)
}

func (p *outboxPublisher) loadPending(ctx context.Context, blocked map[string]struct{}) ([]OutboxMessage, error) {
	start := time.Now()
	p.loadAttempts.Add(1)
	defer func() { p.loadNanos.Add(uint64(time.Since(start))) }()
	if len(blocked) > 0 {
		if skipper, ok := p.store.(OutboxStoreSkipBlocked); ok {
			keys := make([]string, 0, len(blocked))
			for k := range blocked {
				keys = append(keys, k)
			}
			return skipper.LoadPendingSkipping(ctx, p.batch, keys)
		}
	}
	return p.store.LoadPending(ctx, p.batch)
}

func outboxOrderingKey(item OutboxMessage) string {
	if item.ShardKey != "" {
		return item.ShardKey
	}
	if item.EventID != "" {
		return item.EventType + ":" + item.EventID
	}
	return item.EventType + ":unknown"
}

func (p *outboxPublisher) buildEnvelope(item OutboxMessage) (*Envelope, error) {
	env := NewEnvelope(p.source, item.EventType, item.Payload)
	if item.EventID != "" {
		env.ID = item.EventID
	}
	env.Subject = item.Subject
	env.TraceID = item.TraceID
	env.IdempotencyKey = item.IdempotencyKey
	if env.IdempotencyKey == "" {
		env.IdempotencyKey = env.ID
	}
	env.ShardKey = item.ShardKey
	if env.ShardKey == "" {
		if p.bridge != nil && p.bridge.RequiresOrderedReliable() {
			return nil, ErrOrderingKeyRequired
		}
		env.ShardKey = item.EventType + ":" + env.ID
	}
	return env, nil
}

func (p *outboxPublisher) recordPublishOutcome(item OutboxMessage, env *Envelope, err error) {
	result := observability.ResultSuccess
	if err != nil {
		result = observability.ClassifyError(err)
	}
	subject := item.Subject
	if subject == "" && env != nil {
		subject = env.Subject
	}
	observability.RecordEventPublish(p.source, subject, item.EventType, result)
}

func (p *outboxPublisher) publish(ctx context.Context, item OutboxMessage) error {
	start := time.Now()
	p.publishAttempts.Add(1)
	defer func() { p.publishNanos.Add(uint64(time.Since(start))) }()
	if p.admission != nil {
		if err := p.admission(); err != nil {
			return err
		}
	}
	env, err := p.buildEnvelope(item)
	if err != nil {
		return err
	}
	err = p.bridge.Publish(ctx, PublishRequest{Class: ControlDelivery, External: p.external, Subject: item.Subject, Envelope: env})
	p.recordPublishOutcome(item, env, err)
	return err
}

func (p *outboxPublisher) notifyNow() {
	if p == nil {
		return
	}
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *outboxPublisher) close() {
	if p == nil {
		return
	}
	p.cancel()
	p.wg.Wait()
}

// markPublished 为旧逐条确认路径记录真实调用，不改变错误和失败屏障。
func (p *outboxPublisher) markPublished(ctx context.Context, item OutboxMessage) error {
	start := time.Now()
	p.markAttempts.Add(1)
	defer func() { p.markNanos.Add(uint64(time.Since(start))) }()
	return p.store.MarkPublished(ctx, item)
}
