// 本文件按应用顺序组的最早未解决版本轮转选批；扫描和回调均有硬预算。
package nosql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/dgraph-io/badger/v4"
)

type writeBehindFailureIdentity struct {
	ID          string
	Key         string
	Version     time.Time
	Fingerprint string
	Group       string
}
type writeBehindFailureBatch struct {
	ID           string
	Selected     []writeBehindFailureIdentity
	Retired      bool `json:",omitempty"`
	Remaining    int  `json:",omitempty"`
	RetireCursor int  `json:",omitempty"`
}

func (p *PrefixedBadgerDB[T]) dispositionIdentity(r WriteBehindFailureRecord[T]) writeBehindFailureIdentity {
	return writeBehindFailureIdentity{ID: r.ID, Key: r.Snapshot.Key, Version: r.Snapshot.UpdatedAt, Fingerprint: r.Fingerprint, Group: r.Group}
}

func (p *PrefixedBadgerDB[T]) selectDispositionRound(limit int) (selected, notify []WriteBehindFailureRecord[T], err error) {
	return p.selectDispositionRoundWithScanLimit(limit, p.disposition.policy.ScanLimit)
}

// selectDispositionRoundAdaptive 在本地选批事务触发 badger.ErrTxnTooBig 时先折半 limit，
// 若单条准入仍因扫描窗口内状态变更过多而超限，再折半 scanLimit 确保调度队列不卡死。
func (p *PrefixedBadgerDB[T]) selectDispositionRoundAdaptive(limit int) (selected, notify []WriteBehindFailureRecord[T], err error) {
	scanLimit := p.disposition.policy.ScanLimit
	size := limit
	if size < 1 {
		size = 1
	}
	for {
		selected, notify, err = p.selectDispositionRoundWithScanLimit(size, scanLimit)
		if !errors.Is(err, badger.ErrTxnTooBig) {
			return selected, notify, err
		}
		if size > 1 {
			size /= 2
			continue
		}
		if scanLimit > 1 {
			scanLimit /= 2
			continue
		}
		return nil, nil, err
	}
}

func (p *PrefixedBadgerDB[T]) selectDispositionRoundWithScanLimit(limit, scanLimit int) (selected, notify []WriteBehindFailureRecord[T], err error) {
	base := p.dispositionPrefix()
	if observer := p.disposition.selectionRoundObserver; observer != nil {
		started := time.Now()
		defer func() { observer(time.Since(started)) }()
	}
	now := time.Now().UTC()
	var events []WriteBehindDispositionEvent
	err = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		selected = selected[:0]
		notify = notify[:0]
		events = events[:0]
		targetID, e := p.dispositionTargetID(txn)
		if e != nil {
			return e
		}
		var cursor string
		cursorErr := dispositionRead(txn, base+"cursor", &cursor)
		if cursorErr != nil && !errors.Is(cursorErr, badger.ErrKeyNotFound) {
			return cursorErr
		}
		prefix := base + "g:"
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(prefix)
		groups := p.seekDispositionIterator(txn, "group", opts, []byte(prefix+cursor))
		defer groups.Close()
		if cursor != "" && groups.Valid() && string(groups.Item().Key()) == prefix+cursor {
			groups.Next()
		}
		qBase := base + "q:"
		var queue *badger.Iterator
		defer func() {
			if queue != nil {
				queue.Close()
			}
		}()
		var qprefixBuf []byte
		var queueCurKey []byte
		queueHasCur := false
		queueExhausted := false
		observer := p.disposition.selectionObserver
		last := ""
		scanned := 0
		for ; groups.ValidForPrefix([]byte(prefix)) && scanned < scanLimit && len(selected) < limit; groups.Next() {
			scanned++
			group := string(groups.Item().Key())[len(prefix):]
			last = group
			// 实际target占用原组直到确认及回调退出，不可能在本轮再次准入。
			// handler仍须读取原件处理到期暂停；不能将全部active组一概跳过。
			if handler, active := p.disposition.activeGroups.Load(group); active && handler == false {
				continue
			}
			qprefixBuf = append(qprefixBuf[:0], qBase...)
			qprefixBuf = append(qprefixBuf, group...)
			qprefixBuf = append(qprefixBuf, ':')
			var createDur time.Duration
			if !queueExhausted && (!queueHasCur || bytes.Compare(queueCurKey, qprefixBuf) < 0) {
				if queue == nil {
					queueOpts := opts
					queueOpts.Prefix = []byte(qBase)
					if observer != nil {
						startCreate := time.Now()
						queue = txn.NewIterator(queueOpts)
						createDur = time.Since(startCreate)
					} else {
						queue = txn.NewIterator(queueOpts)
					}
				}
				if observer != nil {
					startSeek := time.Now()
					queue.Seek(qprefixBuf)
					seekDur := time.Since(startSeek)
					obsOpts := opts
					obsOpts.Prefix = append([]byte(nil), qprefixBuf...)
					observer("queue", obsOpts, createDur, seekDur)
				} else {
					queue.Seek(qprefixBuf)
				}
				if queue.Valid() {
					queueCurKey = append(queueCurKey[:0], queue.Item().Key()...)
					queueHasCur = true
				} else {
					queueExhausted = true
					queueHasCur = false
				}
			} else if observer != nil {
				obsOpts := opts
				obsOpts.Prefix = append([]byte(nil), qprefixBuf...)
				observer("queue", obsOpts, 0, 0)
			}
			if queueExhausted || !queueHasCur || !bytes.HasPrefix(queueCurKey, qprefixBuf) {
				continue
			}
			var id string
			e := queue.Item().Value(func(b []byte) error { return json.Unmarshal(b, &id) })
			if e != nil {
				return e
			}
			var r WriteBehindFailureRecord[T]
			if e = dispositionRead(txn, base+"r:"+id, &r); e != nil {
				return e
			}
			if r.State == WriteBehindInFlight {
				// 实际target未退出时不能被下一次选批改成Unknown。
				if _, active := p.disposition.activeGroups.Load(dispositionGroup(&r)); active {
					continue
				}
				prevState := r.State
				r.State = WriteBehindUnknown
				setDispositionReason(&r, "local_confirmation_unknown")
				if r.FirstFailureAt.IsZero() {
					r.FirstFailureAt = now
				}
				r.PausedAt = time.Time{}
				if e = p.saveDisposition(txn, &r); e != nil {
					return e
				}
				events = append(events, buildDispositionEvent(&r, prevState, now))
			}
			if r.State == WriteBehindHandling && !r.HandlerDeadline.After(now) {
				prevState := r.State
				markDispositionPaused(&r, "handler_timeout", now)
				if e = p.saveDisposition(txn, &r); e != nil {
					return e
				}
				events = append(events, buildDispositionEvent(&r, prevState, now))
			}
			// handler超时仍持久暂停，但其实际退出前不能重入原组。
			if _, active := p.disposition.activeGroups.Load(dispositionGroup(&r)); active {
				continue
			}
			if r.State == WriteBehindUnknown {
				notify = append(notify, r)
				continue
			}
			if (r.State != WriteBehindReady && r.State != WriteBehindRetrying) || r.NextAttemptAt.After(now) {
				continue
			}
			if targetID != "" && targetID != r.ID {
				continue
			}
			predecessorReady, predecessorErr := p.dispositionPredecessorsReady(txn, &r)
			if predecessorErr != nil {
				return predecessorErr
			}
			if !predecessorReady {
				continue
			}
			if p.dispositionBudgetExhausted(&r, now) {
				prevState := r.State
				r.State = WriteBehindUnknown
				setDispositionReason(&r, "target_budget_exhausted")
				if r.FirstFailureAt.IsZero() {
					r.FirstFailureAt = now
				}
				r.PausedAt = time.Time{}
				if e = p.saveDisposition(txn, &r); e != nil {
					return e
				}
				events = append(events, buildDispositionEvent(&r, prevState, now))
				notify = append(notify, r)
				continue
			}
			r.State = WriteBehindInFlight
			r.Attempts++
			if r.FirstAttemptAt.IsZero() {
				r.FirstAttemptAt = now
			}
			// 每组只取组首，Ready/InFlight均未解决；在BatchID就绪后统一原子写入一次。
			selected = append(selected, r)
		}
		if !groups.ValidForPrefix([]byte(prefix)) {
			last = ""
		}
		batchSize := len(selected)
		if p.disposition.groups != nil {
			batchSize = 1
		}
		for start := 0; start < len(selected); start += batchSize {
			if e := p.saveDispositionSelected(txn, selected[start:start+batchSize]); e != nil {
				return e
			}
		}

		// 仍建立首次cursor；已有值未变时不重复Set。其它状态写集照常提交，推进/回绕不能省略。
		if cursorErr == nil && last == cursor {
			return nil
		}
		return dispositionWrite(txn, base+"cursor", last)
	})
	if err == nil {
		for _, ev := range events {
			p.emitDispositionEvent(ev)
		}
	}
	return
}

// saveDispositionSelected按一次实际target调用保存BatchID；独立组各自成批，不能暗示跨组SQL原子性。
func (p *PrefixedBadgerDB[T]) saveDispositionSelected(txn *badger.Txn, selected []WriteBehindFailureRecord[T]) error {
	base := p.dispositionPrefix()
	batch := writeBehindFailureBatch{}
	for _, r := range selected {
		batch.Selected = append(batch.Selected, p.dispositionIdentity(r))
	}
	b, err := json.Marshal(batch.Selected)
	if err != nil {
		return err
	}
	batch.ID = dispositionHash(string(b) + ":" + strconv.Itoa(selected[0].Attempts))
	if err = dispositionWrite(txn, base+"b:"+batch.ID, batch); err != nil {
		return err
	}
	for i := range selected {
		if err = txn.Set([]byte(base+"member:"+selected[i].ID+":"+batch.ID), nil); err != nil {
			return err
		}
		selected[i].BatchID = batch.ID
		if err = p.saveDispositionWithState(txn, &selected[i], base, dispositionGroup(&selected[i]), WriteBehindReady, true); err != nil {
			return err
		}
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) processDispositionRound(ctx context.Context, limit int) (confirmed int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err = ctx.Err(); err != nil {
		return
	}
	if limit <= 0 {
		return 0, ErrInvalidSyncLimit
	}
	if limit > p.manager.config.SyncBatchSize {
		limit = p.manager.config.SyncBatchSize
	}
	if p.disposition.groups != nil {
		return p.processIndependentGroupBatch(ctx, limit)
	}
	p.syncExecMu.Lock()
	started := time.Now()
	var notify []WriteBehindFailureRecord[T]
	var selected []WriteBehindFailureRecord[T]
	defer func() {
		p.syncExecMu.Unlock()
		p.recordSyncMetrics(confirmed, err, time.Since(started))
		for _, r := range notify {
			p.dispatchDisposition(r)
		}
	}()
	if err = p.pruneDispositionCauses(); err != nil {
		return
	}
	var roundNotify []WriteBehindFailureRecord[T]
	selected, roundNotify, err = p.selectDispositionRoundAdaptive(limit)
	if err != nil {
		p.maybeLogDispositionSelectionFailed(err)
		return
	}
	notify = roundNotify
	if len(selected) == 0 {
		return
	}
	n, notices, executionErr := p.executeDispositionBatch(ctx, selected, false)
	confirmed += n
	notify = append(notify, notices...)
	return confirmed, executionErr
}

// executeDispositionBatch复用原target/结果校验与有界确认，不持本地提交器等待远端。
func (p *PrefixedBadgerDB[T]) executeDispositionBatch(ctx context.Context, selected []WriteBehindFailureRecord[T], independent bool) (confirmed int, notify []WriteBehindFailureRecord[T], err error) {
	items := make([]*SyncQueueItem[T], 0, len(selected))
	allowed := map[string]bool{}
	for _, r := range selected {
		item, e := p.cloneDispositionSnapshot(r.Snapshot)
		if e != nil {
			return 0, nil, e
		}
		items = append(items, item)
		allowed[item.Key] = true
	}
	keys := make([]string, 0, len(items))
	for _, v := range items {
		keys = append(keys, v.Key)
	}
	unlock := p.lockSyncKeyStripes(keys, independent)
	defer unlock()
	var result *WriteBehindResult
	targetStarted := time.Now()
	func() {
		defer func() {
			if recover() != nil {
				err = ErrWriteBehindDisposition
			}
		}()
		if err = ctx.Err(); err != nil {
			return
		}
		result, err = p.syncTarget.SyncBatch(ctx, items)
	}()
	p.syncMetricsMu.Lock()
	p.syncMetrics.TargetDuration += time.Since(targetStarted)
	p.syncMetricsMu.Unlock()
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
		result = nil
	}
	success := map[string]bool{}
	if result != nil {
		seen := map[string]int{}
		valid := true
		for kind, list := range [][]string{result.ConfirmedKeys, result.RetryKeys, result.DeadKeys} {
			for _, key := range list {
				if !allowed[key] || (seen[key] != 0 && seen[key] != kind+1) {
					valid = false
				}
				seen[key] = kind + 1
				if kind == 0 {
					success[key] = true
				}
			}
		}
		if !valid {
			success = map[string]bool{}
			err = errors.Join(err, ErrWriteBehindDisposition)
		}
	}
	var confirmationErr error
	var n int
	var notices []WriteBehindFailureRecord[T]
	if independent {
		// 结果入原FIFO时不持控制锁；关闭/取消在实际本地事务中再次核验。
		n, notices, confirmationErr = p.commitDispositionResults(selected, success, err, ctx)
	} else {
		n, notices, confirmationErr = p.commitDispositionResults(selected, success, err)
	}
	if independent && ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	confirmed += n
	// notices仅来自已提交的Unknown结果；仍须与原选批含BatchID的完整身份吻合。
	if err != nil {
		originals := make(map[string]writeBehindCauseIdentity, len(selected))
		for _, r := range selected {
			originals[r.ID] = dispositionCauseIdentity(r)
		}
		for _, r := range notices {
			if original, ok := originals[r.ID]; ok && r.State == WriteBehindUnknown && original.matches(dispositionCauseIdentity(r)) {
				p.disposition.causes.remember(original, err)
			}
		}
	}
	notify = notices
	err = errors.Join(err, confirmationErr)
	return
}

// seekDispositionIterator在原事务内创建和定位；可选包内观察不改变选取与写集，不记录业务身份。
func (p *PrefixedBadgerDB[T]) seekDispositionIterator(txn *badger.Txn, kind string, opts badger.IteratorOptions, key []byte) *badger.Iterator {
	observer := p.disposition.selectionObserver
	if observer == nil {
		it := txn.NewIterator(opts)
		it.Seek(key)
		return it
	}
	start := time.Now()
	it := txn.NewIterator(opts)
	seek := time.Now()
	it.Seek(key)
	observer(kind, opts, seek.Sub(start), time.Since(seek))
	return it
}

// dispositionTargetID复用同一持久版本下的范围结果；缓存仅为加速，原marker仍是权威。
// 同prefix其它wrapper改变target成员时也原子重写既有mode字节；本事务读取该key参与冲突检测。
func (p *PrefixedBadgerDB[T]) dispositionTargetID(txn *badger.Txn) (string, error) {
	base := p.dispositionPrefix()
	mode, err := txn.Get([]byte(base + "mode"))
	if err != nil {
		return "", err
	}
	rt := p.disposition
	if rt.targetCacheValid && rt.targetCacheVersion == mode.Version() {
		if rt.selectionObserver != nil {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.Prefix = []byte(base + "target:")
			rt.selectionObserver("target_cached", opts, 0, 0)
		}
		return rt.targetCacheID, nil
	}
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	opts.Prefix = []byte(base + "target:")
	targets := p.seekDispositionIterator(txn, "target", opts, opts.Prefix)
	defer targets.Close()
	var id string
	if targets.ValidForPrefix(opts.Prefix) {
		if err = targets.Item().Value(func(b []byte) error { return json.Unmarshal(b, &id) }); err != nil {
			return "", err
		}
	}
	rt.targetCacheID = id
	rt.targetCacheVersion = mode.Version()
	rt.targetCacheValid = true
	return id, nil
}

// dispositionPredecessorsReady有界核对终态链后方的未解决责任；不能只因直接前序被合并便越过更早版本。
func (p *PrefixedBadgerDB[T]) dispositionPredecessorsReady(txn *badger.Txn, r *WriteBehindFailureRecord[T]) (bool, error) {
	id := r.PreviousID
	sequence := r.Sequence
	for i := 0; id != ""; i++ {
		if i == 128 {
			return false, nil
		} // 由有界历史维护压缩长链后继续，不无限预取。
		if _, active := p.disposition.activeIDs.Load(id); active {
			return false, nil
		}
		var prev WriteBehindFailureRecord[T]
		if e := dispositionRead(txn, p.dispositionPrefix()+"r:"+id, &prev); e != nil {
			return false, e
		}
		if prev.Sequence >= sequence {
			return false, ErrWriteBehindDisposition
		}
		if !dispositionTerminal(prev.State) {
			return false, nil
		}
		id = prev.PreviousID
		sequence = prev.Sequence
	}
	return true, nil
}
