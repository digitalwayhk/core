// 本文件把可选失败状态接入原store生命周期，使用固定回调worker而非每条goroutine。
package nosql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	dispositionHistoryIdleInterval      = time.Second
	dispositionHistoryActiveInterval    = 25 * time.Millisecond
	dispositionHistoryFullCheckInterval = time.Minute
	dispositionHistorySyncPageMin       = 64
	dispositionHistorySyncPageMax       = 256
	dispositionHistoryIdlePageLimit     = 128
)

func dispositionHistoryPageLimit(scanLimit, activeWork int) int {
	limit := dispositionHistoryIdlePageLimit
	if activeWork > 0 {
		limit = dispositionHistorySyncPageMin
		if scaled := activeWork * 4; scaled > limit {
			limit = scaled
		}
		if limit > dispositionHistorySyncPageMax {
			limit = dispositionHistorySyncPageMax
		}
	}
	if scanLimit > 0 {
		capLimit := scanLimit
		if scanLimit >= dispositionHistorySyncPageMin {
			capLimit = scanLimit * 2
			if capLimit < dispositionHistorySyncPageMax {
				capLimit = dispositionHistorySyncPageMax
			}
			if capLimit > 256 {
				capLimit = 256
			}
		}
		if capLimit < limit {
			limit = capLimit
		}
	}
	if limit < 1 {
		return 1
	}
	return limit
}

type writeBehindDispositionJob[T types.IModel] struct {
	record WriteBehindFailureRecord[T]
	cause  error
}
type writeBehindDispositionRuntime[T types.IModel] struct {
	groups       *writeBehindGroupExecution[T]
	activeIDs    sync.Map // 固定target/handler worker持有；false为target，true为handler
	activeGroups sync.Map // value=false为target、true为失败handler；存在即保持原组屏障
	causes       writeBehindCauseRetention
	storageMu    sync.Mutex // 仅串行本prefix本地元数据提交，不跨target/处置回调持锁
	policy       WriteBehindFailurePolicy
	handler      WriteBehindFailureHandler[T]
	ctx          context.Context
	cancel       context.CancelFunc
	jobs         chan writeBehindDispositionJob[T]
	// groupCheckObserver 仅供包内诊断同步观察实际核验；准备阶段设置，不改变写集或记录业务身份。
	groupCheckObserver func(*badger.Txn, badger.IteratorOptions)
	// snapshotReadObserver仅包内计数真实的新快照回读，准备期绑定，不输出业务标识。
	snapshotReadObserver func()
	// confirmationObserver仅准备期绑定，在真实本地确认提交后观察快照；生产nil不采时钟。
	confirmationObserver func([]*SyncQueueItem[T])
	snapshotCopy         dispositionValueCopy
	// historyCommitObserver仅包内故障验收在事务提交前返回错误，不改变生产默认行为。
	historyCommitObserver func(*badger.Txn) error
	// historyBatchIOObserver仅包内测试计数单块对 b:id 的读/写/删次数；生产 nil 无开销。
	historyBatchIOObserver func(op, batchID string)
	// selectionObserver仅在准备期绑定，观察实际NewIterator/Seek；nil时不采集时钟。
	// target_cached只计命中，两个零耗时表示没有创建/Seek，不表示已计量版本点读耗时。
	selectionObserver      func(string, badger.IteratorOptions, time.Duration, time.Duration)
	selectionRoundObserver func(time.Duration)
	// target范围快照只在storageMu内使用；mode的提交版本与target成员变更同事务推进。
	targetCacheValid   bool
	targetCacheVersion uint64
	targetCacheID      string
	// O(1) 原子状态计数，仅在启动扫描或 Badger 事务实际提交成功后更新。
	pausedCount        atomic.Int64
	unknownCount       atomic.Int64
	handedOffCount     atomic.Int64
	txnDeltaActive     bool
	txnPausedDelta     int64
	txnUnknownDelta    int64
	txnHandedOffDelta  int64
	bootstrapping      bool
	stalledLogInterval time.Duration
	lastStalledLogNano atomic.Int64
	lastSelectErrNano  atomic.Int64
	// 终态历史回收单调游标：避免每轮从 gc: 时间戳 0 重扫已删未 compact 的 tombstone。
	gcCursorMu        sync.Mutex
	gcResumeKey       string
	gcPendingMinWrite string
	gcScanActive      bool
	gcCursorGen       uint64
	gcLastFullCheck   time.Time
}

// UseWriteBehindWithFailureHandler 显式启用有限处置；必须在接受写入前绑定，需与持久policy指纹一致。
func (p *PrefixedBadgerDB[T]) UseWriteBehindWithFailureHandler(target WriteBehindTarget[T], handler WriteBehindFailureHandler[T]) error {
	return p.UseWriteBehindWithFailureHandlerOptions(target, handler, WriteBehindExecutionOptions{})
}

// UseWriteBehindWithFailureHandlerOptions显式选择独立组执行；零值保留原整批target合同。
func (p *PrefixedBadgerDB[T]) UseWriteBehindWithFailureHandlerOptions(target WriteBehindTarget[T], handler WriteBehindFailureHandler[T], options WriteBehindExecutionOptions) error {
	if err := options.validate(); err != nil {
		return err
	}
	policy := p.manager.config.WriteBehindFailure
	if policy == nil || policy.Validate() != nil || target == nil || handler == nil {
		return ErrWriteBehindDisposition
	}
	if (reflect.ValueOf(handler).Kind() == reflect.Ptr && reflect.ValueOf(handler).IsNil()) || (reflect.ValueOf(target).Kind() == reflect.Ptr && reflect.ValueOf(target).IsNil()) {
		return ErrWriteBehindDisposition
	}
	if err := p.validateWriteBehindConfig(); err != nil {
		return err
	}
	p.closeMu.RLock()
	defer p.closeMu.RUnlock()
	if p.closed {
		return ErrWriteStoreClosed
	}
	p.syncLock.Lock()
	if p.syncDB || p.disposition != nil {
		p.syncLock.Unlock()
		return ErrWriteBehindAlreadyBound
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &writeBehindDispositionRuntime[T]{policy: *policy, handler: handler, ctx: ctx, cancel: cancel, jobs: make(chan writeBehindDispositionJob[T], policy.HandlerWorkers), causes: writeBehindCauseRetention{limit: policy.ScanLimit}}
	rt.snapshotCopy = dispositionCopyPlan(reflect.TypeFor[T](), make(map[reflect.Type]bool))
	p.disposition = rt
	err := p.bootstrapDispositions()
	if err != nil {
		p.disposition = nil
		p.syncLock.Unlock()
		cancel()
		return err
	}
	p.syncTarget = target
	p.syncList = nil
	p.syncDB = true
	p.syncBindErr = nil
	p.syncLock.Unlock()
	for range rt.policy.HandlerWorkers {
		p.wg.Add(1)
		go p.dispositionHandlerWorker()
	}
	if options.IndependentGroups > 0 {
		rt.groups = newWriteBehindGroupExecution[T](options.IndependentGroups)
		for range options.IndependentGroups {
			p.wg.Add(1)
			go p.independentGroupWorker()
		}
	}
	p.startWriteBehindWorker()
	return nil
}

func (rt *writeBehindDispositionRuntime[T]) beginTxnDelta() {
	rt.txnDeltaActive = true
	rt.txnPausedDelta = 0
	rt.txnUnknownDelta = 0
	rt.txnHandedOffDelta = 0
}

func (rt *writeBehindDispositionRuntime[T]) recordTxnStateTransition(prev, next WriteBehindFailureState) {
	prevP, prevU, prevH := dispositionStateBucket(prev)
	nextP, nextU, nextH := dispositionStateBucket(next)
	rt.txnPausedDelta += nextP - prevP
	rt.txnUnknownDelta += nextU - prevU
	rt.txnHandedOffDelta += nextH - prevH
}

func (rt *writeBehindDispositionRuntime[T]) finishTxnDelta(committed bool) {
	if committed {
		if rt.txnPausedDelta != 0 {
			rt.pausedCount.Add(rt.txnPausedDelta)
		}
		if rt.txnUnknownDelta != 0 {
			rt.unknownCount.Add(rt.txnUnknownDelta)
		}
		if rt.txnHandedOffDelta != 0 {
			rt.handedOffCount.Add(rt.txnHandedOffDelta)
		}
	}
	rt.discardTxnDelta()
}

func (rt *writeBehindDispositionRuntime[T]) discardTxnDelta() {
	rt.txnDeltaActive = false
	rt.txnPausedDelta = 0
	rt.txnUnknownDelta = 0
	rt.txnHandedOffDelta = 0
}

func (rt *writeBehindDispositionRuntime[T]) dispositionCounts() (paused, unknown, handedOff int) {
	if rt == nil {
		return 0, 0, 0
	}
	return int(rt.pausedCount.Load()), int(rt.unknownCount.Load()), int(rt.handedOffCount.Load())
}

func buildDispositionEvent[T types.IModel](r *WriteBehindFailureRecord[T], prevState WriteBehindFailureState, now time.Time) WriteBehindDispositionEvent {
	return WriteBehindDispositionEvent{
		OccurredAt:      now,
		Store:           r.Store,
		RecordID:        r.ID,
		PreviousState:   prevState,
		State:           r.State,
		Scope:           r.Scope,
		Reason:          r.Reason,
		PreviousReason:  r.PreviousReason,
		Attempts:        r.Attempts,
		HandlerAttempts: r.HandlerAttempts,
		FirstAttemptAt:  r.FirstAttemptAt,
		FirstFailureAt:  r.FirstFailureAt,
		PausedAt:        r.PausedAt,
	}
}

func (p *PrefixedBadgerDB[T]) emitDispositionEvent(ev WriteBehindDispositionEvent) {
	if p.disposition != nil {
		ev.PausedCount, ev.UnknownCount, ev.HandedOffCount = p.disposition.dispositionCounts()
	}
	fields := []logx.LogField{
		logx.Field("prefix", p.prefix),
		logx.Field("store_id", ev.Store),
		logx.Field("reason", ev.Reason),
		logx.Field("previous_reason", ev.PreviousReason),
		logx.Field("state", string(ev.State)),
		logx.Field("previous_state", string(ev.PreviousState)),
		logx.Field("scope", string(ev.Scope)),
		logx.Field("attempts", ev.Attempts),
		logx.Field("handler_attempts", ev.HandlerAttempts),
		logx.Field("paused", ev.PausedCount),
		logx.Field("unknown", ev.UnknownCount),
		logx.Field("handed_off", ev.HandedOffCount),
	}
	if ev.State == WriteBehindPaused {
		logx.Errorw("write_behind_disposition_paused", fields...)
	} else {
		logx.Errorw("write_behind_disposition_stalled", fields...)
	}
	p.invokeOnDispositionEvent(ev)
}

func (p *PrefixedBadgerDB[T]) invokeOnDispositionEvent(ev WriteBehindDispositionEvent) {
	if p == nil {
		return
	}
	p.onDispositionEventMu.RLock()
	fn := p.onDispositionEventFn
	p.onDispositionEventMu.RUnlock()
	if fn == nil {
		return
	}
	defer func() {
		if recover() != nil {
			logx.Errorw("write_behind_disposition_event_hook_panic",
				logx.Field("prefix", p.prefix),
				logx.Field("store_id", ev.Store),
				logx.Field("reason", ev.Reason),
			)
		}
	}()
	fn(ev)
}

func (p *PrefixedBadgerDB[T]) dispositionStalledLogInterval() time.Duration {
	if p.disposition != nil && p.disposition.stalledLogInterval > 0 {
		return p.disposition.stalledLogInterval
	}
	return 60 * time.Second
}

func (p *PrefixedBadgerDB[T]) allowRateLimitedLog(slot *atomic.Int64, now time.Time) bool {
	interval := p.dispositionStalledLogInterval()
	nowNano := now.UnixNano()
	for {
		last := slot.Load()
		if last != 0 && nowNano-last < int64(interval) {
			return false
		}
		if slot.CompareAndSwap(last, nowNano) {
			return true
		}
	}
}

func (p *PrefixedBadgerDB[T]) maybeLogDispositionPausedStalled() {
	rt := p.disposition
	if rt == nil {
		return
	}
	paused, unknown, handedOff := rt.dispositionCounts()
	if paused <= 0 {
		return
	}
	if !p.allowRateLimitedLog(&rt.lastStalledLogNano, time.Now()) {
		return
	}
	logx.Errorw("write_behind_disposition_paused_stalled",
		logx.Field("prefix", p.prefix),
		logx.Field("store_id", rt.policy.StoreID),
		logx.Field("paused", paused),
		logx.Field("unknown", unknown),
		logx.Field("handed_off", handedOff),
		logx.Field("pending", p.GetCachedPendingSyncCount()),
	)
}

func classifyDispositionErrorKind(err error) string {
	switch {
	case errors.Is(err, badger.ErrTxnTooBig):
		return "txn_too_big"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	case errors.Is(err, ErrWriteStoreClosed):
		return "store_closed"
	case errors.Is(err, ErrWriteBehindDisposition):
		return "disposition_rejected"
	case errors.Is(err, badger.ErrConflict):
		return "conflict"
	default:
		return "other"
	}
}

func (p *PrefixedBadgerDB[T]) maybeLogDispositionSelectionFailed(err error) {
	rt := p.disposition
	if rt == nil || err == nil {
		return
	}
	if !p.allowRateLimitedLog(&rt.lastSelectErrNano, time.Now()) {
		return
	}
	paused, unknown, handedOff := rt.dispositionCounts()
	logx.Errorw("write_behind_disposition_selection_failed",
		logx.Field("prefix", p.prefix),
		logx.Field("store_id", rt.policy.StoreID),
		logx.Field("error_kind", classifyDispositionErrorKind(err)),
		logx.Field("paused", paused),
		logx.Field("unknown", unknown),
		logx.Field("handed_off", handedOff),
	)
}

func (p *PrefixedBadgerDB[T]) bootstrapDispositions() error {
	p.disposition.bootstrapping = true
	defer func() { p.disposition.bootstrapping = false }()
	base := p.dispositionPrefix()
	b, _ := json.Marshal(p.disposition.policy)
	fingerprint := dispositionHash(string(b))
	if err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		var old string
		e := dispositionRead(txn, base+"mode", &old)
		if e == nil && old != fingerprint && old != terminalDispositionFormat+fingerprint {
			return ErrWriteBehindDisposition
		}
		if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		if e := dispositionWrite(txn, base+"mode", terminalDispositionFormat+fingerprint); e != nil {
			return e
		}
		retentionJSON, _ := json.Marshal(p.manager.config.WriteBehindTerminalRetention)
		retentionFingerprint := dispositionHash(string(retentionJSON))
		var oldRetention string
		e = dispositionRead(txn, base+"history-retention-config", &oldRetention)
		if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		if oldRetention != retentionFingerprint {
			if e := dispositionWrite(txn, base+"history-init", ""); e != nil {
				return e
			}
			return dispositionWrite(txn, base+"history-retention-config", retentionFingerprint)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := p.initializeTerminalHistory(); err != nil {
		return err
	}
	var bootPaused, bootUnknown, bootHandedOff int64
	// 启动时分段补齐旧pending；每段有界，监听前完成，不在业务请求里扫描全部历史。
	for _, prefix := range []string{p.syncQueuePrefix(), base + "q:"} {
		cursor := ""
		for {
			keys := []string{}
			err := p.manager.db.View(func(txn *badger.Txn) error {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				it := txn.NewIterator(opts)
				defer it.Close()
				seek := prefix + cursor
				it.Seek([]byte(seek))
				if cursor != "" && it.Valid() && string(it.Item().Key()) == seek {
					it.Next()
				}
				for ; it.ValidForPrefix([]byte(prefix)) && len(keys) < p.disposition.policy.ScanLimit; it.Next() {
					keys = append(keys, string(it.Item().Key()))
				}
				return nil
			})
			if err != nil {
				return err
			}
			if len(keys) == 0 {
				break
			}
			if prefix == p.syncQueuePrefix() {
				err = p.bootstrapDispositionSyncQueueKeys(keys)
			} else {
				var pagePaused, pageUnknown, pageHandedOff int64
				pagePaused, pageUnknown, pageHandedOff, err = p.bootstrapDispositionQueueKeys(keys)
				bootPaused += pagePaused
				bootUnknown += pageUnknown
				bootHandedOff += pageHandedOff
			}
			if err != nil {
				return err
			}
			cursor = keys[len(keys)-1][len(prefix):]
		}
	}
	p.disposition.pausedCount.Store(bootPaused)
	p.disposition.unknownCount.Store(bootUnknown)
	p.disposition.handedOffCount.Store(bootHandedOff)
	if bootPaused > 0 {
		logx.Errorw("write_behind_disposition_paused_retained",
			logx.Field("prefix", p.prefix),
			logx.Field("store_id", p.disposition.policy.StoreID),
			logx.Field("paused", bootPaused),
			logx.Field("unknown", bootUnknown),
			logx.Field("handed_off", bootHandedOff),
		)
	}
	// 绑定返回前完成首次范围核验，原卷冷扫描不借首笔Save占用前台提交器。
	return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		_, err := p.dispositionTargetID(txn)
		return err
	})
}

func (p *PrefixedBadgerDB[T]) bootstrapDispositionSyncQueueKeys(keys []string) error {
	base := p.dispositionPrefix()
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		for _, key := range keys {
			dataKey := p.dataKeyFromSyncQueueKey(key)
			var existing string
			e := dispositionRead(txn, base+"key:"+dispositionHash(dataKey), &existing)
			imported := errors.Is(e, badger.ErrKeyNotFound)
			if e != nil && !imported {
				return e
			}
			if e = p.ensureDispositionEntry(txn, dataKey); e != nil {
				return e
			}
			if imported {
				if e = dispositionRead(txn, base+"key:"+dispositionHash(dataKey), &existing); e != nil {
					return e
				}
				var r WriteBehindFailureRecord[T]
				if e = dispositionRead(txn, base+"r:"+existing, &r); e != nil {
					return e
				}
				r.State = WriteBehindUnknown
				setDispositionReason(&r, "legacy_outcome_unknown")
				r.FirstFailureAt = time.Now().UTC()
				if e = p.saveDisposition(txn, &r); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if errors.Is(err, badger.ErrTxnTooBig) && len(keys) > 1 {
		mid := len(keys) / 2
		if e := p.bootstrapDispositionSyncQueueKeys(keys[:mid]); e != nil {
			return e
		}
		return p.bootstrapDispositionSyncQueueKeys(keys[mid:])
	}
	return err
}

func (p *PrefixedBadgerDB[T]) bootstrapDispositionQueueKeys(keys []string) (paused, unknown, handedOff int64, err error) {
	base := p.dispositionPrefix()
	err = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		paused, unknown, handedOff = 0, 0, 0
		for _, key := range keys {
			var id string
			if e := dispositionRead(txn, key, &id); errors.Is(e, badger.ErrKeyNotFound) {
				continue
			} else if e != nil {
				return e
			}
			var r WriteBehindFailureRecord[T]
			if e := dispositionRead(txn, base+"r:"+id, &r); e != nil {
				return e
			}
			if r.State == WriteBehindInFlight || r.State == WriteBehindHandling {
				r.State = WriteBehindUnknown
				setDispositionReason(&r, "recovered_unknown")
				if r.FirstFailureAt.IsZero() {
					r.FirstFailureAt = time.Now().UTC()
				}
				r.HandlerDeadline = time.Time{}
				r.PausedAt = time.Time{}
				if e := p.saveDisposition(txn, &r); e != nil {
					return e
				}
			}
			dp, du, dh := dispositionStateBucket(r.State)
			paused += dp
			unknown += du
			handedOff += dh
		}
		return nil
	})
	if errors.Is(err, badger.ErrTxnTooBig) && len(keys) > 1 {
		mid := len(keys) / 2
		p1, u1, h1, e1 := p.bootstrapDispositionQueueKeys(keys[:mid])
		if e1 != nil {
			return p1, u1, h1, e1
		}
		p2, u2, h2, e2 := p.bootstrapDispositionQueueKeys(keys[mid:])
		return p1 + p2, u1 + u2, h1 + h2, e2
	}
	if err != nil {
		return 0, 0, 0, err
	}
	return paused, unknown, handedOff, nil
}

func (p *PrefixedBadgerDB[T]) dispositionBudgetExhausted(r *WriteBehindFailureRecord[T], now time.Time) bool {
	policy := p.disposition.policy
	return (policy.MaxAttempts > 0 && r.Attempts >= policy.MaxAttempts) || (policy.MaxElapsed > 0 && !r.FirstAttemptAt.IsZero() && now.Sub(r.FirstAttemptAt) >= policy.MaxElapsed)
}

func (p *PrefixedBadgerDB[T]) dispatchDisposition(r WriteBehindFailureRecord[T]) {
	rt := p.disposition
	if p.IsClosed() {
		return
	}
	// 先预留有限队列空位；仅主worker/手动同步的串行round调用此函数。
	if _, active := rt.activeIDs.Load(r.ID); active {
		return
	}
	if _, active := rt.activeGroups.Load(dispositionGroup(&r)); active {
		return
	}
	if len(rt.jobs) == cap(rt.jobs) {
		return
	}
	var pausedEvent *WriteBehindDispositionEvent
	now := time.Now().UTC()
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		pausedEvent = nil
		if e := dispositionRead(txn, p.dispositionPrefix()+"r:"+r.ID, &r); e != nil {
			return e
		}
		if r.State != WriteBehindUnknown || r.NextAttemptAt.After(now) {
			return ErrWriteBehindDisposition
		}
		if r.HandlerAttempts >= rt.policy.HandlerMaxAttempts {
			prevState := r.State
			markDispositionPaused(&r, "handler_budget_exhausted", now)
			ev := buildDispositionEvent(&r, prevState, now)
			pausedEvent = &ev
			return p.saveDisposition(txn, &r)
		}
		r.State = WriteBehindHandling
		r.HandlerAttempts++
		r.HandlerDeadline = now.Add(rt.policy.HandlerTimeout)
		return p.saveDisposition(txn, &r)
	})
	if err != nil {
		return
	}
	if r.State != WriteBehindHandling {
		rt.causes.forget(dispositionCauseIdentity(r))
		if pausedEvent != nil {
			p.emitDispositionEvent(*pausedEvent)
		}
		return
	}
	// 以事务实际读回的身份取原链，旧通知不能把旧尝试证明套在新Unknown上。
	cause := rt.causes.take(dispositionCauseIdentity(r))
	select {
	case rt.jobs <- writeBehindDispositionJob[T]{r, cause}:
	case <-rt.ctx.Done():
	default:
		// 并发人工round使队列满时保守暂停；不会增开worker或重新执行target。
		_ = p.pauseDisposition(r.ID, r.HandlerAttempts, "handler_capacity")
	}
}

func (p *PrefixedBadgerDB[T]) pauseDisposition(id string, generation int, reason string) error {
	var pausedEvent *WriteBehindDispositionEvent
	now := time.Now().UTC()
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		pausedEvent = nil
		var r WriteBehindFailureRecord[T]
		if e := dispositionRead(txn, p.dispositionPrefix()+"r:"+id, &r); e != nil {
			return e
		}
		if r.State != WriteBehindHandling || r.HandlerAttempts != generation {
			return ErrWriteBehindDisposition
		}
		prevState := r.State
		markDispositionPaused(&r, reason, now)
		ev := buildDispositionEvent(&r, prevState, now)
		pausedEvent = &ev
		return p.saveDisposition(txn, &r)
	})
	if err == nil && pausedEvent != nil {
		p.emitDispositionEvent(*pausedEvent)
	}
	return err
}

func (p *PrefixedBadgerDB[T]) dispositionHandlerWorker() {
	defer p.wg.Done()
	rt := p.disposition
	for {
		select {
		case <-rt.ctx.Done():
			return
		case job := <-rt.jobs:
			if rt.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithDeadline(rt.ctx, job.record.HandlerDeadline)
			cause := job.cause
			if cause == nil {
				cause = fmt.Errorf("恢复失败说明: %s", job.record.ErrorMessage)
			}
			failure := WriteBehindFailure[T]{Record: job.record, Cause: cause, BudgetExhausted: p.dispositionBudgetExhausted(&job.record, time.Now()), Waited: time.Since(job.record.FirstFailureAt)}
			if job.record.BatchID != "" {
				var batch writeBehindFailureBatch
				e := p.manager.db.View(func(txn *badger.Txn) error {
					if e := dispositionRead(txn, p.dispositionPrefix()+"b:"+job.record.BatchID, &batch); e != nil {
						return e
					}
					// 同一快照核对各版本状态；崩溃在最终摘要前也不伪造确认集合。
					failure.Unconfirmed = nil
					failure.ConfirmedKeys = nil
					for _, ref := range batch.Selected {
						var current WriteBehindFailureRecord[T]
						if e := dispositionRead(txn, p.dispositionPrefix()+"r:"+ref.ID, &current); e != nil {
							return e
						}
						if current.LocalConfirmed {
							failure.ConfirmedKeys = append(failure.ConfirmedKeys, ref.Key)
						} else if !dispositionTerminal(current.State) {
							failure.Unconfirmed = append(failure.Unconfirmed, current)
						}
					}
					return nil
				})
				if e != nil {
					cancel()
					_ = p.pauseDisposition(job.record.ID, job.record.HandlerAttempts, "failure_snapshot_unavailable")
					continue
				}
				failure.BatchID = batch.ID
			}
			var d WriteBehindDecision
			var err error
			func() {
				if ctx.Err() != nil {
					err = ctx.Err()
					return
				}
				// 与调度/人工决策共用短本地互斥，消除“检查超时后、登记实际在途前”的重试窗口。
				rt.storageMu.Lock()
				claimErr := p.manager.db.View(func(txn *badger.Txn) error {
					var current WriteBehindFailureRecord[T]
					if e := dispositionRead(txn, p.dispositionPrefix()+"r:"+job.record.ID, &current); e != nil {
						return e
					}
					if current.State != WriteBehindHandling || current.HandlerAttempts != job.record.HandlerAttempts || !current.HandlerDeadline.After(time.Now()) {
						return ErrWriteBehindDisposition
					}
					rt.activeIDs.Store(job.record.ID, true)
					rt.activeGroups.Store(dispositionGroup(&job.record), true)
					return nil
				})
				rt.storageMu.Unlock()
				if claimErr != nil {
					err = claimErr
					return
				}
				defer func() { rt.activeIDs.Delete(job.record.ID); rt.activeGroups.Delete(dispositionGroup(&job.record)) }()
				defer func() {
					if recover() != nil {
						err = ErrWriteBehindDisposition
					}
				}()
				d, err = rt.handler.HandleFailure(ctx, failure)
			}()
			if err == nil {
				err = ctx.Err()
			}
			cancel()
			if p.IsClosed() {
				return
			}
			if d.ID != job.record.ID || !d.Version.Equal(job.record.Snapshot.UpdatedAt) || d.Fingerprint != job.record.Fingerprint {
				err = ErrWriteBehindDisposition
			}
			if err != nil {
				_ = p.pauseDisposition(job.record.ID, job.record.HandlerAttempts, "handler_failed")
			} else if err = p.applyDispositionDecision(context.Background(), d, job.record.HandlerAttempts, true); err != nil {
				_ = p.pauseDisposition(job.record.ID, job.record.HandlerAttempts, "invalid_decision")
			}
			p.triggerSync()
		}
	}
}

func (p *PrefixedBadgerDB[T]) syncWithDisposition() {
	if p.disposition.groups != nil {
		p.syncWithIndependentGroups()
		return
	}
	var historyNextAt time.Time
	historyDraining := false
	rt := p.disposition
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		if rt.ctx.Err() != nil {
			return
		}
		confirmed, err := p.processDispositionRound(rt.ctx, p.manager.config.SyncBatchSize)
		historyLimit := dispositionHistoryPageLimit(rt.policy.ScanLimit, confirmed)
		var history WriteBehindHistoryCompaction
		if !time.Now().Before(historyNextAt) {
			var historyErr error
			history, historyErr = p.CompactWriteBehindHistory(rt.ctx, historyLimit)
			err = errors.Join(err, historyErr)
			if historyErr != nil || (history.Removed == 0 && history.Stripped == 0) {
				historyNextAt = time.Now().Add(dispositionHistoryIdleInterval)
				historyDraining = false
			} else if confirmed > 0 {
				// 高压同步期不设 200ms 休眠，允许下一轮继续推进有界小页回收（块间已 Gosched）。
				historyNextAt = time.Time{}
				historyDraining = true
			} else {
				// 闲时追赶期按 25ms 温和节流排空，避免紧循环抢占 BatchCommitter FIFO 饿死前台 Save。
				historyNextAt = time.Now().Add(dispositionHistoryActiveInterval)
				historyDraining = true
			}
		}
		delay := rt.policy.MinRetryInterval
		if confirmed > 0 {
			delay = p.manager.config.SyncBacklogDrainDelay
		} else if history.Removed > 0 || history.Stripped > 0 {
			if delay <= 0 || delay > dispositionHistoryActiveInterval {
				delay = dispositionHistoryActiveInterval
			}
		} else if historyDraining && !historyNextAt.IsZero() {
			remaining := time.Until(historyNextAt)
			if remaining <= 0 {
				delay = 0
			} else if delay <= 0 || remaining < delay {
				delay = remaining
			}
		}
		reason := "no_progress"
		if confirmed > 0 {
			reason = "progress"
		} else {
			p.maybeLogDispositionPausedStalled()
		}
		logx.Debugw("write_behind_disposition_round", logx.Field("confirmed", confirmed), logx.Field("has_error", err != nil), logx.Field("scan_limit", rt.policy.ScanLimit), logx.Field("history_scanned", history.Scanned), logx.Field("history_removed", history.Removed), logx.Field("history_stripped", history.Stripped), logx.Field("next_wait_ms", delay.Milliseconds()), logx.Field("reason", reason))
		if delay == 0 {
			continue
		}
		timer.Reset(delay)
		select {
		case <-rt.ctx.Done():
			return
		case <-p.syncTrigger:
		case <-timer.C:
		}
	}
}
