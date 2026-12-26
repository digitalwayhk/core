// 本文件持久保存失败生命周期、组首索引及版本确认；未解决原件不设TTL，终态按引用安全回收。
package nosql

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/persistence/types"
)

func dispositionHash(v string) string { s := sha256.Sum256([]byte(v)); return hex.EncodeToString(s[:]) }
func dispositionHashBytes(v []byte) string {
	s := sha256.Sum256(v)
	return hex.EncodeToString(s[:])
}
func (p *PrefixedBadgerDB[T]) dispositionPrefix() string {
	if p != nil && p.dispositionPrefixCached != "" {
		return p.dispositionPrefixCached
	}
	return "\x00wb2:" + dispositionHash(p.prefix) + ":"
}
func dispositionRead(txn *badger.Txn, key string, v any) error {
	item, e := txn.Get([]byte(key))
	if e != nil {
		return e
	}
	return item.Value(func(b []byte) error { return json.Unmarshal(b, v) })
}
func dispositionWrite(txn *badger.Txn, key string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return txn.Set([]byte(key), b)
}
func dispositionTerminal(s WriteBehindFailureState) bool {
	return s == WriteBehindCompleted || s == WriteBehindReleased || s == WriteBehindSuperseded
}

// dispositionStateBucket 将失败处置状态映射为与 GetWriteBehindDispositionMetrics 一致的 O(1) 计数桶。
func dispositionStateBucket(s WriteBehindFailureState) (paused, unknown, handedOff int64) {
	switch s {
	case WriteBehindPaused:
		return 1, 0, 0
	case WriteBehindUnknown, WriteBehindInFlight, WriteBehindHandling:
		return 0, 1, 0
	case WriteBehindHandedOff:
		return 0, 0, 1
	default:
		return 0, 0, 0
	}
}

// setDispositionReason 更新固定诊断原因，并在发生变化时保留上一步原因供排障溯源。
func setDispositionReason[T types.IModel](r *WriteBehindFailureRecord[T], newReason string) {
	if r.Reason != "" && r.Reason != newReason {
		r.PreviousReason = r.Reason
	}
	r.Reason = newReason
}

// markDispositionPaused 将记录原子迁入暂停态，清理回调截止时间并记录暂停时间与上一步原因。
func markDispositionPaused[T types.IModel](r *WriteBehindFailureRecord[T], reason string, now time.Time) {
	r.State = WriteBehindPaused
	setDispositionReason(r, reason)
	r.HandlerDeadline = time.Time{}
	if r.FirstFailureAt.IsZero() {
		r.FirstFailureAt = now
	}
	r.PausedAt = now
}
func dispositionGroup[T types.IModel](r *WriteBehindFailureRecord[T]) string {
	if r.Group != "" {
		return dispositionHash("group:" + r.Group)
	}
	return dispositionHash("key:" + r.Snapshot.Key)
}
func (p *PrefixedBadgerDB[T]) dispositionQueueKey(r *WriteBehindFailureRecord[T]) string {
	return dispositionQueueKeyWithGroup(p.dispositionPrefix(), dispositionGroup(r), r.Sequence, r.ID)
}

func dispositionQueueKeyWithGroup(base, group string, sequence uint64, id string) string {
	var raw [20]byte
	digits := strconv.AppendUint(raw[:0], sequence, 10)
	var b strings.Builder
	seqLen := len(digits)
	if seqLen < 20 {
		seqLen = 20
	}
	b.Grow(len(base) + 2 + len(group) + 1 + seqLen + 1 + len(id))
	b.WriteString(base)
	b.WriteString("q:")
	b.WriteString(group)
	b.WriteByte(':')
	for i := len(digits); i < 20; i++ {
		b.WriteByte('0')
	}
	b.Write(digits)
	b.WriteByte(':')
	b.WriteString(id)
	return b.String()
}

func (p *PrefixedBadgerDB[T]) legacyDispositionCheck() error {
	if p.manager.config.WriteBehindFailure != nil {
		return ErrWriteBehindDisposition
	}
	return p.manager.db.View(func(txn *badger.Txn) error {
		_, e := txn.Get([]byte(p.dispositionPrefix() + "mode"))
		if e == nil {
			return ErrWriteBehindDisposition
		}
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		return e
	})
}

func (p *PrefixedBadgerDB[T]) ensureDispositionEntry(txn *badger.Txn, key string, deferredGroups ...map[string]struct{}) (err error) {
	return p.ensureDispositionSnapshot(txn, key, nil, deferredGroups...)
}

// ensureDispositionSnapshot复用仅当前实际事务内构造的独立新快照；nil保持全部旧入口的权威回读。
func (p *PrefixedBadgerDB[T]) ensureDispositionSnapshot(txn *badger.Txn, key string, prepared *dispositionPreparedSnapshot[T], deferredGroups ...map[string]struct{}) (err error) {
	rt := p.disposition
	if rt == nil {
		return nil
	}
	// 集合只属于当前实际事务；单项兼容入口也先完成新版本写集再核验。
	var groups map[string]struct{}
	deferred := len(deferredGroups) > 0 && deferredGroups[0] != nil
	if deferred {
		groups = deferredGroups[0]
	} else {
		groups = make(map[string]struct{})
	}
	defer func() {
		if recover() != nil {
			err = ErrWriteBehindDisposition
		}
	}()
	var snapshot SyncQueueItem[T]
	if prepared != nil {
		snapshot = *prepared.snapshot
	} else {
		if rt.snapshotReadObserver != nil {
			rt.snapshotReadObserver()
		}
		if err = dispositionRead(txn, key, &snapshot); err != nil {
			return err
		}
	}
	if snapshot.IsSynced || snapshot.HandedOff {
		return nil
	}
	var b []byte
	if prepared != nil {
		b = prepared.canonical
	} else {
		b, err = json.Marshal(&snapshot)
		if err != nil {
			return err
		}
	}
	fp := dispositionHashBytes(b)
	id := dispositionHash(rt.policy.StoreID + "\x00" + p.prefix + "\x00" + key + "\x00" + fp)
	base := p.dispositionPrefix()
	if _, err = txn.Get([]byte(base + "r:" + id)); err == nil {
		return nil
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	group, err := rt.handler.OrderingGroup(&snapshot)
	if err != nil {
		return err
	}
	if len(group) > 1024 {
		return ErrWriteBehindDisposition
	}
	var sequence uint64
	if err = dispositionRead(txn, base+"sequence", &sequence); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	sequence++
	if err = dispositionWrite(txn, base+"sequence", sequence); err != nil {
		return err
	}
	var previous string
	keyPointer := base + "key:" + dispositionHash(key)
	if err = dispositionRead(txn, keyPointer, &previous); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}
	r := WriteBehindFailureRecord[T]{ID: id, Store: rt.policy.StoreID, Fingerprint: fp, Snapshot: &snapshot, Group: group, Sequence: sequence, PreviousID: previous, State: WriteBehindReady, Scope: WriteBehindScopeKey}
	rGroupHash := dispositionGroup(&r)
	if previous != "" {
		var old WriteBehindFailureRecord[T]
		if err = dispositionRead(txn, base+"r:"+previous, &old); err != nil {
			return err
		}
		_, previousActive := rt.activeIDs.Load(old.ID)
		// 未投递版本仍按原合并语义替换；在途/失败版本永久保留其原始恢复责任。
		if old.State == WriteBehindReady && old.Attempts == 0 {
			old.State = WriteBehindSuperseded
			oldGroupHash := dispositionGroup(&old)
			if err = p.saveDispositionWithState(txn, &old, base, oldGroupHash, WriteBehindReady, true, groups); err != nil {
				return err
			}
			// 必须比较实际组身份；同key改组仍须在最终写集上核验旧组。
			if oldGroupHash == rGroupHash {
				delete(groups, oldGroupHash)
			}
		}
		// 已解除的直接前序可压缩，但必须继承其更老责任；在途回调实际退出前保留直接引用。
		if dispositionTerminal(old.State) && !previousActive {
			r.PreviousID = old.PreviousID
		}
	}
	if err = p.saveDispositionWithState(txn, &r, base, rGroupHash, "", true); err != nil {
		return err
	}
	if err = dispositionWrite(txn, keyPointer, id); err != nil {
		return err
	}
	if !deferred {
		return p.deleteEmptyDispositionGroups(txn, groups)
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) saveDisposition(txn *badger.Txn, r *WriteBehindFailureRecord[T], deferredGroups ...map[string]struct{}) error {
	return p.saveDispositionWithState(txn, r, p.dispositionPrefix(), dispositionGroup(r), "", false, deferredGroups...)
}

func (p *PrefixedBadgerDB[T]) saveDispositionWithGroup(txn *badger.Txn, r *WriteBehindFailureRecord[T], base, group string, deferredGroups ...map[string]struct{}) error {
	return p.saveDispositionWithState(txn, r, base, group, "", false, deferredGroups...)
}

// saveDispositionWithState 持久化失败状态记录，并在当前事务写集内记录 O(1) 状态桶增量。
// hasPrevState 为 true 时直接复用调用方已知旧状态，避免热路径产生额外 Badger 读取。
func (p *PrefixedBadgerDB[T]) saveDispositionWithState(txn *badger.Txn, r *WriteBehindFailureRecord[T], base, group string, prevState WriteBehindFailureState, hasPrevState bool, deferredGroups ...map[string]struct{}) error {
	trackDelta := p.disposition != nil && p.disposition.txnDeltaActive && !p.disposition.bootstrapping
	oldState := prevState
	if trackDelta && !hasPrevState {
		var existing struct {
			State WriteBehindFailureState
		}
		if err := dispositionRead(txn, base+"r:"+r.ID, &existing); err == nil {
			oldState = existing.State
		} else if errors.Is(err, badger.ErrKeyNotFound) {
			oldState = ""
		} else {
			return err
		}
	}
	stored, err := p.terminalDispositionForStorage(txn, r)
	if err != nil {
		return err
	}
	if r.PreviousID != "" {
		if err := txn.Set([]byte(base+"ref:"+r.PreviousID+":"+r.ID), nil); err != nil {
			return err
		}
	}
	if err := dispositionWrite(txn, base+"r:"+r.ID, stored); err != nil {
		return err
	}
	if dispositionTerminal(r.State) {
		if err := txn.Delete([]byte(dispositionQueueKeyWithGroup(base, group, r.Sequence, r.ID))); err != nil {
			return err
		}
		// 批量确认统一在写集完成后清理组标记，避免每个成员重建整个pending-write迭代器。
		if len(deferredGroups) > 0 {
			deferredGroups[0][group] = struct{}{}
		} else {
			if err := p.deleteEmptyDispositionGroups(txn, map[string]struct{}{group: {}}); err != nil {
				return err
			}
		}
	} else {
		if err := txn.Set([]byte(base+"g:"+group), nil); err != nil {
			return err
		}
		if err := dispositionWrite(txn, dispositionQueueKeyWithGroup(base, group, r.Sequence, r.ID), r.ID); err != nil {
			return err
		}
	}
	if r.Scope == WriteBehindScopeTarget {
		if err := p.invalidateDispositionTargetRange(txn); err != nil {
			return err
		}
		if !dispositionTerminal(r.State) {
			if err := dispositionWrite(txn, base+"target:"+r.ID, r.ID); err != nil {
				return err
			}
		} else {
			if err := txn.Delete([]byte(base + "target:" + r.ID)); err != nil {
				return err
			}
		}
	}
	if trackDelta {
		p.disposition.recordTxnStateTransition(oldState, r.State)
	}
	return nil
}

// ListWriteBehindFailures 分页返回含原件的生命周期记录，limit上限1000；不应直接暴露为匿名管理API。
func (p *PrefixedBadgerDB[T]) ListWriteBehindFailures(after string, limit int) ([]WriteBehindFailureRecord[T], string, error) {
	if p.disposition == nil {
		return nil, "", ErrWriteBehindDisposition
	}
	if limit < 1 || limit > 1000 {
		return nil, "", ErrInvalidSyncLimit
	}
	var out []WriteBehindFailureRecord[T]
	next := ""
	base := p.dispositionPrefix() + "r:"
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(base)
		it := txn.NewIterator(opts)
		defer it.Close()
		seek := base + after
		it.Seek([]byte(seek))
		if after != "" && it.Valid() && string(it.Item().Key()) == seek {
			it.Next()
		}
		for ; it.ValidForPrefix([]byte(base)); it.Next() {
			if len(out) == limit {
				next = out[len(out)-1].ID
				break
			}
			var r WriteBehindFailureRecord[T]
			if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &r) }); err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	return out, next, err
}

// GetWriteBehindDispositionMetrics 只扫描轻量持久组首索引，不将业务身份作为标签；全量计数按调用方显式查询。
// 不读取已归档快照；内存恒定，扫描成本随未解决组数增加，不属于worker有界选批路径。
func (p *PrefixedBadgerDB[T]) GetWriteBehindDispositionMetrics() (WriteBehindDispositionMetrics, error) {
	var m WriteBehindDispositionMetrics
	if p.disposition == nil {
		return m, ErrWriteBehindDisposition
	}
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		base := []byte(p.dispositionPrefix() + "q:")
		for it.Seek(base); it.ValidForPrefix(base); it.Next() {
			var id string
			if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &id) }); err != nil {
				return err
			}
			var r WriteBehindFailureRecord[T]
			if err := dispositionRead(txn, p.dispositionPrefix()+"r:"+id, &r); err != nil {
				return err
			}
			switch r.State {
			case WriteBehindReady:
				m.Ready++
			case WriteBehindRetrying:
				m.Retrying++
			case WriteBehindUnknown, WriteBehindInFlight, WriteBehindHandling:
				m.Unknown++
			case WriteBehindPaused:
				m.Paused++
			case WriteBehindHandedOff:
				m.HandedOff++
			}
			if r.Reason == "target_budget_exhausted" || r.Reason == "handler_budget_exhausted" {
				m.BudgetExhausted++
			}
			if !r.FirstFailureAt.IsZero() && (m.OldestWaitingAt.IsZero() || r.FirstFailureAt.Before(m.OldestWaitingAt)) {
				m.OldestWaitingAt = r.FirstFailureAt
			}
		}
		return nil
	})
	p.disposition.activeIDs.Range(func(_, value any) bool {
		if value == true {
			m.HandlerActive++
		}
		return true
	})
	if g := p.disposition.groups; g != nil {
		m.TargetActive = int(g.active.Load())
		m.TargetQueued = len(g.jobs)
		m.TargetLimit = cap(g.slots)
	}
	m.HandlerQueued = len(p.disposition.jobs)
	m.HandlerLimit = p.disposition.policy.HandlerWorkers
	m.CauseRetained, m.CauseCapacity, m.CauseOverflow = p.disposition.causes.metrics()
	return m, err
}

func (p *PrefixedBadgerDB[T]) completeDisposition(txn *badger.Txn, r *WriteBehindFailureRecord[T], state WriteBehindFailureState, deferredGroups ...map[string]struct{}) (bool, error) {
	removed, _, err := p.completeDispositionWithDelete(txn, r, state, false, deferredGroups...)
	return removed, err
}

func (p *PrefixedBadgerDB[T]) completeDispositionWithDelete(txn *badger.Txn, r *WriteBehindFailureRecord[T], state WriteBehindFailureState, inlineDelete bool, deferredGroups ...map[string]struct{}) (bool, bool, error) {
	removed := false
	inlineDeleted := false
	item, err := txn.Get([]byte(r.Snapshot.Key))
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return false, false, err
	}
	if err == nil {
		matched := false
		deleteInline := false
		var updatedBytes []byte
		if valErr := item.Value(func(val []byte) error {
			// 若持久字节与规范快照指纹完全一致，直接原地改写封套或内联删键，省去完整业务对象编解码。
			if state == WriteBehindCompleted && dispositionHashBytes(val) == r.Fingerprint {
				if inlineDelete && !r.Snapshot.IsSynced && !r.Snapshot.IsDeleted && !r.Snapshot.HandedOff {
					deleteInline = true
					matched = true
					return nil
				}
				if envelopeBytes, ok := markPlainSyncEnvelope(val, time.Now().UTC()); ok {
					updatedBytes = envelopeBytes
					matched = true
					return nil
				}
			}
			var current SyncQueueItem[T]
			if e := json.Unmarshal(val, &current); e != nil {
				return e
			}
			if current.IsSynced || !current.UpdatedAt.Equal(r.Snapshot.UpdatedAt) {
				return nil
			}
			b, e := json.Marshal(&current)
			if e != nil {
				return e
			}
			if dispositionHashBytes(b) != r.Fingerprint {
				return nil
			}
			if state == WriteBehindCompleted && inlineDelete && !current.IsDeleted && !current.HandedOff {
				deleteInline = true
				matched = true
				return nil
			}
			current.IsSynced = state == WriteBehindCompleted
			current.HandedOff = state == WriteBehindHandedOff
			if current.IsSynced {
				current.SyncedAt = time.Now().UTC()
			}
			b, e = json.Marshal(&current)
			if e != nil {
				return e
			}
			updatedBytes = b
			matched = true
			return nil
		}); valErr != nil {
			return false, false, valErr
		}
		if matched {
			if deleteInline {
				if e := txn.Delete([]byte(r.Snapshot.Key)); e != nil {
					return false, false, e
				}
				inlineDeleted = true
			} else {
				if e := txn.Set([]byte(r.Snapshot.Key), updatedBytes); e != nil {
					return false, false, e
				}
			}
			sqKeyBytes := []byte(p.syncQueueKey(r.Snapshot.Key))
			_, e := txn.Get(sqKeyBytes)
			removed = e == nil
			if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
				return false, false, e
			}
			if e = txn.Delete(sqKeyBytes); e != nil {
				return false, false, e
			}
		}
	}
	prevState := r.State
	r.State = state
	r.LocalConfirmed = removed && state == WriteBehindCompleted
	r.HandlerDeadline = time.Time{}
	r.NextAttemptAt = time.Time{}
	r.PausedAt = time.Time{}
	return removed, inlineDeleted, p.saveDispositionWithState(txn, r, p.dispositionPrefix(), dispositionGroup(r), prevState, true, deferredGroups...)
}

// ApplyWriteBehindDecision 由受信任应用恢复/处置原生命周期，不重置任何预算；Release仅解除已交接的顺序屏障。
func (p *PrefixedBadgerDB[T]) ApplyWriteBehindDecision(ctx context.Context, d WriteBehindDecision) error {
	if p.IsClosed() {
		return ErrWriteStoreClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.disposition == nil {
		return ErrWriteBehindDisposition
	}
	return p.applyDispositionDecision(ctx, d, 0, false)
}

// updateWriteBehindTransaction 只在显式处置模式串行本prefix的本地事务，防止组索引/序号读改写冲突。
// 不自动重放含外部副作用的闭包，不在target调用或应用失败回调期间持锁；旧模式原样委托Badger。
func (p *PrefixedBadgerDB[T]) updateWriteBehindTransaction(fn func(*badger.Txn) error) error {
	return p.updateWriteBehindTransactionKind(localCommitMetadata, 0, fn)
}

// rebuildDispositionSyncQueue 分页修复原索引并在提交时复核当前版本，不复活已交接项，也不收集全部历史key到内存。
func (p *PrefixedBadgerDB[T]) rebuildDispositionSyncQueue() (int, error) {
	cursor := ""
	total := 0
	limit := p.manager.config.WriteBehindFailure.ScanLimit
	for {
		keys := []string{}
		err := p.manager.db.View(func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := txn.NewIterator(opts)
			defer it.Close()
			seek := p.prefix + cursor
			it.Seek([]byte(seek))
			if cursor != "" && it.Valid() && string(it.Item().Key()) == seek {
				it.Next()
			}
			for ; it.ValidForPrefix([]byte(p.prefix)) && len(keys) < limit; it.Next() {
				keys = append(keys, string(it.Item().Key()))
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		if len(keys) == 0 {
			return total, nil
		}
		added := 0
		err = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, key := range keys {
				var item SyncQueueItem[T]
				if e := dispositionRead(txn, key, &item); e != nil {
					if errors.Is(e, badger.ErrKeyNotFound) {
						continue
					}
					return e
				}
				if item.IsSynced || item.HandedOff {
					continue
				}
				_, e := txn.Get([]byte(p.syncQueueKey(key)))
				if e == nil {
					continue
				}
				if !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
				if e = txn.Set([]byte(p.syncQueueKey(key)), nil); e != nil {
					return e
				}
				added++
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		total += added
		cursor = keys[len(keys)-1][len(p.prefix):]
	}
}

// deleteEmptyDispositionGroups 在最终写集上按组序使用单迭代器 leapfrog 核验，组首索引与原件仍原子提交。
func (p *PrefixedBadgerDB[T]) deleteEmptyDispositionGroups(txn *badger.Txn, groups map[string]struct{}) error {
	if len(groups) == 0 {
		return nil
	}
	base := p.dispositionPrefix()
	qBase := base + "q:"
	live := make([]string, 0, len(groups))
	for group := range groups {
		// 已不存在的组标记无需再扫历史队列；点读属于当前事务最终写集，不能跨事务缓存。
		if _, err := txn.Get([]byte(base + "g:" + group)); errors.Is(err, badger.ErrKeyNotFound) {
			continue
		} else if err != nil {
			return err
		}
		live = append(live, group)
	}
	if len(live) == 0 {
		return nil
	}
	var observer func(*badger.Txn, badger.IteratorOptions)
	if p.disposition != nil {
		observer = p.disposition.groupCheckObserver
	}
	if len(live) == 1 {
		group := live[0]
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(qBase + group + ":")
		if observer != nil {
			observer(txn, opts)
		}
		it := txn.NewIterator(opts)
		defer it.Close()
		it.Seek(opts.Prefix)
		if !it.ValidForPrefix(opts.Prefix) {
			if e := txn.Delete([]byte(base + "g:" + group)); e != nil {
				return e
			}
		}
		return nil
	}
	slices.Sort(live)
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	opts.Prefix = []byte(qBase)
	// Badger 只捕获创建时已有的 pendingWrites；本函数仅删 g: 不改 q:，事务内按升序 leapfrog 单趟复用安全。
	it := txn.NewIterator(opts)
	defer it.Close()
	var prefixBuf []byte
	var curKey []byte
	hasCur := false
	exhausted := false
	for _, group := range live {
		prefixBuf = append(prefixBuf[:0], qBase...)
		prefixBuf = append(prefixBuf, group...)
		prefixBuf = append(prefixBuf, ':')
		if observer != nil {
			obsOpts := opts
			obsOpts.Prefix = append([]byte(nil), prefixBuf...)
			observer(txn, obsOpts)
		}
		if !exhausted && (!hasCur || bytes.Compare(curKey, prefixBuf) < 0) {
			it.Seek(prefixBuf)
			if it.Valid() {
				curKey = append(curKey[:0], it.Item().Key()...)
				hasCur = true
			} else {
				exhausted = true
				hasCur = false
			}
		}
		if exhausted || !hasCur || !bytes.HasPrefix(curKey, prefixBuf) {
			if e := txn.Delete([]byte(base + "g:" + group)); e != nil {
				return e
			}
		}
	}
	return nil
}

// invalidateDispositionTargetRange只重写既有mode原字节；提交版本作为范围代际，回滚不发布新版本。
func (p *PrefixedBadgerDB[T]) invalidateDispositionTargetRange(txn *badger.Txn) error {
	key := []byte(p.dispositionPrefix() + "mode")
	mode, err := txn.Get(key)
	if err != nil {
		return err
	}
	value, err := mode.ValueCopy(nil)
	if err != nil {
		return err
	}
	return txn.Set(key, value)
}
