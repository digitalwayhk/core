// 本文件实现 Badger 同步成功确认与同步后本地延迟删除回收。
package nosql

import (
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"time"
)

func (p *PrefixedBadgerDB[T]) confirmSyncSuccess(successKeys []string, snapshotTimes map[string]time.Time, candidates []syncAfterDeleteCandidate[T], proofs ...map[string]*syncQueueReadProof) ([]string, error) {
	return p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, candidates, nil, proofs...)
}

func (p *PrefixedBadgerDB[T]) confirmSyncSuccessWithCursor(successKeys []string, snapshotTimes map[string]time.Time, candidates []syncAfterDeleteCandidate[T], cursor *syncQueueCursorState, proofs ...map[string]*syncQueueReadProof) ([]string, error) {
	if len(successKeys) == 0 {
		return successKeys, nil
	}
	// 在获取 Badger 写锁前先判定 IsSyncAfterDelete 候选项，防止测试或业务钩子内重入存储写锁产生死锁。
	directDeleteItems := make(map[string]*T)
	if len(candidates) > 0 && !p.IsClosed() {
		for _, candidate := range candidates {
			if candidate.Key == "" || candidate.Item == nil {
				continue
			}
			needDelete, handled := p.shouldSyncAfterDeleteCandidate(candidate)
			if handled && needDelete {
				directDeleteItems[candidate.Key] = candidate.Item
			}
		}
	}
	confirmedKeys, removedPending, deletedItems, err := p.batchConfirmSyncedStatusWithDirectDeleteCursor(successKeys, snapshotTimes, directDeleteItems, cursor, proofs...)
	if removedPending > 0 {
		p.incrementPendingCount(-removedPending)
	}
	if len(deletedItems) > 0 {
		p.syncMetricsMu.Lock()
		p.syncMetrics.MetadataLocal.Attempts++
		p.syncMetrics.MetadataLocal.Committed++
		p.syncMetrics.MetadataLocal.Items += uint64(len(deletedItems))
		if len(deletedItems) > p.syncMetrics.MetadataLocal.MaxItems {
			p.syncMetrics.MetadataLocal.MaxItems = len(deletedItems)
		}
		p.syncMetricsMu.Unlock()
		p.invokeOnSyncAfterDelete(deletedItems)
	}
	if err != nil {
		logx.Errorf("更新同步状态失败（下次循环将重试这些记录）[prefix=%s]: %v", p.prefix, err)
		return nil, err
	}
	return confirmedKeys, nil
}

func supportsSyncAfterDelete[T types.IModel]() bool {
	var zeroPtr *T
	_, ok := any(zeroPtr).(ISyncAfterDelete[T])
	return ok
}

func (p *PrefixedBadgerDB[T]) invokeOnSyncAfterDelete(deletedItems []*T) {
	if len(deletedItems) == 0 {
		return
	}
	p.onSyncAfterDeleteMu.RLock()
	fn := p.onSyncAfterDeleteFn
	p.onSyncAfterDeleteMu.RUnlock()
	if fn == nil {
		return
	}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logx.Errorf("执行 OnSyncAfterDelete 回调发生恐慌 [model=%T]: %v", *new(T), recovered)
			}
		}()
		fn(deletedItems)
	}()
}

func (p *PrefixedBadgerDB[T]) collectSyncAfterDeleteCandidates(items []*SyncQueueItem[T], successKeys []string) []syncAfterDeleteCandidate[T] {
	if len(items) == 0 || len(successKeys) == 0 {
		return nil
	}
	// Item 固定为 *T 指针类型；先通过零值指针判定是否实现 ISyncAfterDelete[T]，未实现则直接跳过 map/slice 分配。
	if !supportsSyncAfterDelete[T]() {
		return nil
	}
	var successSet map[string]struct{}
	if len(successKeys) > 1 {
		successSet = make(map[string]struct{}, len(successKeys))
		for _, key := range successKeys {
			successSet[key] = struct{}{}
		}
	}

	candidates := make([]syncAfterDeleteCandidate[T], 0, len(successKeys))
	for _, wrapper := range items {
		if wrapper == nil || wrapper.Item == nil {
			continue
		}
		if len(successKeys) == 1 {
			if wrapper.Key != successKeys[0] {
				continue
			}
		} else if _, ok := successSet[wrapper.Key]; !ok {
			continue
		}
		candidates = append(candidates, syncAfterDeleteCandidate[T]{
			Key:       wrapper.Key,
			Item:      wrapper.Item,
			UpdatedAt: wrapper.UpdatedAt,
		})
	}
	return candidates
}

func (p *PrefixedBadgerDB[T]) scheduleSyncAfterDelete(candidates []syncAfterDeleteCandidate[T]) {
	if len(candidates) == 0 {
		return
	}
	queueLen, added, updated := p.enqueueSyncAfterDeleteCandidates(candidates)
	if queueLen >= syncAfterDeleteQueueStep {
		level := queueLen / syncAfterDeleteQueueStep
		if queueLen%syncAfterDeleteQueueStep != 0 {
			level++
		}
		p.sadQueueMu.Lock()
		shouldLog := level > p.sadQueueLogLevel
		if shouldLog {
			p.sadQueueLogLevel = level
		}
		p.sadQueueMu.Unlock()
		if shouldLog {
			logx.Infof("异步删除队列积压 [prefix=%s, pending=%d, added=%d, updated=%d]", p.prefix, queueLen, added, updated)
		}
	}
	select {
	case p.sadTrigger <- struct{}{}:
	default:
	}
}

func (p *PrefixedBadgerDB[T]) enqueueSyncAfterDeleteCandidates(candidates []syncAfterDeleteCandidate[T]) (queueLen, added, updated int) {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()

	for _, candidate := range candidates {
		if candidate.Key == "" || candidate.Item == nil {
			continue
		}
		existing, exists := p.sadQueueItems[candidate.Key]
		if exists {
			if candidate.UpdatedAt.Before(existing.UpdatedAt) {
				continue
			}
			updated++
			p.sadQueueItems[candidate.Key] = candidate
			continue
		}
		p.sadQueueOrder = append(p.sadQueueOrder, candidate.Key)
		p.sadQueueItems[candidate.Key] = candidate
		added++
	}

	return len(p.sadQueueOrder), added, updated
}

func (p *PrefixedBadgerDB[T]) startSyncAfterDeleteWorker() {
	p.sadOnce.Do(func() {
		p.wg.Add(1)
		go p.runSyncAfterDeleteWorker()
	})
}

func (p *PrefixedBadgerDB[T]) runSyncAfterDeleteWorker() {
	defer p.wg.Done()

	for {
		select {
		case <-p.closeCh:
			return
		case <-p.sadTrigger:
			if !p.waitSyncAfterDeleteCoalesce() {
				return
			}
			for {
				batch := p.takeSyncAfterDeleteBatch(syncAfterDeleteBatchSize)
				if len(batch) == 0 {
					break
				}
				batchStart := time.Now()
				processed, deleted := p.processSyncAfterDelete(batch)
				remaining := p.getSyncAfterDeleteQueueLength()
				if duration := time.Since(batchStart); duration > syncAfterDeleteSlowBatch {
					logx.Infof("异步删除批处理较慢 [prefix=%s, batch=%d, deleted=%d, remaining=%d, cost=%v]", p.prefix, processed, deleted, remaining, duration)
				}
			}
		}
	}
}

func (p *PrefixedBadgerDB[T]) waitSyncAfterDeleteCoalesce() bool {
	if syncAfterDeleteCoalesce <= 0 {
		return true
	}
	timer := time.NewTimer(syncAfterDeleteCoalesce)
	defer timer.Stop()

	select {
	case <-p.closeCh:
		return false
	case <-timer.C:
		return true
	}
}

func (p *PrefixedBadgerDB[T]) takeSyncAfterDeleteBatch(limit int) []syncAfterDeleteCandidate[T] {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()

	if len(p.sadQueueOrder) == 0 {
		return nil
	}
	if limit <= 0 || limit > len(p.sadQueueOrder) {
		limit = len(p.sadQueueOrder)
	}

	keys := append([]string(nil), p.sadQueueOrder[:limit]...)
	batch := make([]syncAfterDeleteCandidate[T], 0, len(keys))
	for _, key := range keys {
		candidate, ok := p.sadQueueItems[key]
		if !ok {
			continue
		}
		batch = append(batch, candidate)
		delete(p.sadQueueItems, key)
	}
	remaining := len(p.sadQueueOrder) - limit
	copy(p.sadQueueOrder, p.sadQueueOrder[limit:])
	for index := remaining; index < len(p.sadQueueOrder); index++ {
		p.sadQueueOrder[index] = ""
	}
	p.sadQueueOrder = p.sadQueueOrder[:remaining]
	if len(p.sadQueueOrder) < syncAfterDeleteQueueStep {
		p.sadQueueLogLevel = 0
	}
	return batch
}

func (p *PrefixedBadgerDB[T]) getSyncAfterDeleteQueueLength() int {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()
	return len(p.sadQueueOrder)
}

func (p *PrefixedBadgerDB[T]) processSyncAfterDelete(candidates []syncAfterDeleteCandidate[T]) (processed, deleted int) {
	if len(candidates) == 0 || p.IsClosed() {
		return 0, 0
	}
	toDelete := make([]syncAfterDeleteCandidate[T], 0, len(candidates))
	for _, candidate := range candidates {
		if p.IsClosed() {
			return processed, deleted
		}
		if candidate.Item == nil {
			continue
		}
		processed++

		needDelete, handled := p.shouldSyncAfterDeleteCandidate(candidate)
		if handled && needDelete {
			toDelete = append(toDelete, candidate)
		}
	}
	if len(toDelete) == 0 {
		return processed, 0
	}
	for start := 0; start < len(toDelete); start += syncAfterDeleteTxnChunkSize {
		if p.IsClosed() {
			return processed, deleted
		}
		end := start + syncAfterDeleteTxnChunkSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		deleted += p.deleteSyncedKeysBatch(toDelete[start:end])
	}
	return processed, deleted
}

func (p *PrefixedBadgerDB[T]) shouldSyncAfterDeleteCandidate(candidate syncAfterDeleteCandidate[T]) (needDelete bool, handled bool) {
	syncAfterDelete, ok := any(candidate.Item).(ISyncAfterDelete[T])
	if !ok {
		return false, false
	}

	start := time.Now()
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logx.Errorf("IsSyncAfterDelete 执行发生恐慌 [key=%s, model=%T]: %v", candidate.Key, candidate.Item, recovered)
				needDelete = false
			}
		}()
		needDelete = syncAfterDelete.IsSyncAfterDelete()
	}()
	if cost := time.Since(start); cost > 200*time.Millisecond {
		logx.Infof("IsSyncAfterDelete 执行较慢 [key=%s, cost=%v]", candidate.Key, cost)
	}
	return needDelete, true
}

func (p *PrefixedBadgerDB[T]) deleteSyncedKeysBatch(candidates []syncAfterDeleteCandidate[T]) int {
	if len(candidates) == 0 || p.IsClosed() {
		return 0
	}
	deleted := 0
	var deletedItems []*T
	err := p.updateWriteBehindTransactionKind(localCommitMetadata, len(candidates), func(txn *badger.Txn) error {
		deleted = 0
		deletedItems = deletedItems[:0]
		for _, candidate := range candidates {
			if _, sqErr := txn.Get([]byte(p.syncQueueKey(candidate.Key))); sqErr == nil {
				continue
			} else if sqErr != badger.ErrKeyNotFound {
				return sqErr
			}
			item, err := txn.Get([]byte(candidate.Key))
			if err != nil {
				if err == badger.ErrKeyNotFound {
					continue
				}
				return err
			}

			var wrapper SyncQueueItem[T]
			if err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, &wrapper)
			}); err != nil {
				return err
			}

			if wrapper.IsDeleted || wrapper.HandedOff || !wrapper.IsSynced {
				continue
			}
			if !wrapper.UpdatedAt.Equal(candidate.UpdatedAt) {
				continue
			}

			if err := txn.Delete([]byte(candidate.Key)); err != nil {
				return err
			}
			deleted++
			if candidate.Item != nil {
				deletedItems = append(deletedItems, candidate.Item)
			}
		}
		return nil
	})
	if err != nil {
		if len(candidates) > 1 {
			// 大批或个别损坏条目触发事务失败时二分隔离，避免好条目重复逐条刷盘。
			mid := len(candidates) / 2
			return p.deleteSyncedKeysBatch(candidates[:mid]) + p.deleteSyncedKeysBatch(candidates[mid:])
		}
		logx.Errorf("异步删除本地同步缓存失败 [%s]: %v", candidates[0].Key, err)
		return 0
	}
	p.invokeOnSyncAfterDelete(deletedItems)
	return deleted
}

// 批量更新同步状态（CAS 模式，避免覆盖）
func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatus(keys []string, snapshotTimes map[string]time.Time) error {
	_, err := p.batchUpdateSyncedStatusKeys(keys, snapshotTimes)
	return err
}

func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatusCount(keys []string, snapshotTimes map[string]time.Time) (int, error) {
	confirmedKeys, err := p.batchUpdateSyncedStatusKeys(keys, snapshotTimes)
	return len(confirmedKeys), err
}

func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatusKeys(keys []string, snapshotTimes map[string]time.Time) ([]string, error) {
	confirmed, _, err := p.batchConfirmSyncedStatus(keys, snapshotTimes)
	return confirmed, err
}

// batchConfirmSyncedStatus 分开返回幂等确认和实际移除的 pending；旧 ACK 不得重复扣减计数。
func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatus(keys []string, snapshotTimes map[string]time.Time, proofs ...map[string]*syncQueueReadProof) ([]string, int, error) {
	confirmedKeys, removedPending, _, err := p.batchConfirmSyncedStatusWithDirectDelete(keys, snapshotTimes, nil, proofs...)
	return confirmedKeys, removedPending, err
}

func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatusWithDirectDelete(keys []string, snapshotTimes map[string]time.Time, directDeleteItems map[string]*T, proofs ...map[string]*syncQueueReadProof) ([]string, int, []*T, error) {
	return p.batchConfirmSyncedStatusWithDirectDeleteCursor(keys, snapshotTimes, directDeleteItems, nil, proofs...)
}

func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatusWithDirectDeleteCursor(keys []string, snapshotTimes map[string]time.Time, directDeleteItems map[string]*T, cursor *syncQueueCursorState, proofs ...map[string]*syncQueueReadProof) ([]string, int, []*T, error) {
	if len(keys) == 0 {
		return nil, 0, nil, nil
	}
	confirmedKeys, removedPending, deletedItems, removedSQKeys, err := p.batchConfirmSyncedStatusRange(keys, snapshotTimes, directDeleteItems, proofs...)
	if err == nil || len(removedSQKeys) > 0 {
		cursor.finish(p.finishSyncQueueScan, removedSQKeys)
	}
	return confirmedKeys, removedPending, deletedItems, err
}

// batchConfirmSyncedStatusRange 按事务提交普通写回确认；遇到 ErrTxnTooBig 时自动折半拆批提交。
func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatusRange(keys []string, snapshotTimes map[string]time.Time, directDeleteItems map[string]*T, proofs ...map[string]*syncQueueReadProof) ([]string, int, []*T, map[string]bool, error) {
	if len(keys) == 0 {
		return nil, 0, nil, nil, nil
	}
	// 预先在单块连续 keySlab 中构造 \x00sq:<dataKey>，避免事务循环内数百次切片与字符串分配。
	slabLen := 0
	for _, key := range keys {
		slabLen += len(syncQueueKeyPrefix) + len(key)
	}
	keySlab := make([]byte, 0, slabLen)
	type keyRange struct {
		start int
		end   int
	}
	ranges := make([]keyRange, len(keys))
	for i, key := range keys {
		s := len(keySlab)
		keySlab = append(keySlab, syncQueueKeyPrefix...)
		keySlab = append(keySlab, key...)
		ranges[i] = keyRange{start: s, end: len(keySlab)}
	}

	removeQueue := func(txn *badger.Txn, queueKey []byte) (bool, error) {
		if _, err := txn.Get(queueKey); err != nil {
			if err == badger.ErrKeyNotFound {
				return false, nil
			}
			return false, err
		}
		return true, txn.Delete(queueKey)
	}

	now := time.Now()
	stamp, stampErr := json.Marshal(now)

	// ErrConflict 时最多重试 3 次（业务层并发写同一 key 时需要重试）
	const maxRetries = 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		confirmedKeys := make([]string, 0, len(keys))
		removedPending := 0
		var deletedItems []*T
		var removedSQKeys map[string]bool
		applyTxn := func(txn *badger.Txn, fgWritten map[string]struct{}) error {
			confirmedKeys = confirmedKeys[:0]
			removedPending = 0
			deletedItems = deletedItems[:0]
			removedSQKeys = make(map[string]bool, len(keys))
			// Badger事务内待写项的Version为readTs，不能将已改写的重复key误认原MVCC版本。
			written := make(map[string]bool, len(keys))
			for idx, key := range keys {
				if fgWritten != nil {
					if _, touched := fgWritten[key]; touched {
						// 同事务内前台已重写或删除该键，旧快照不得覆盖或误删。
						continue
					}
				}
				kr := ranges[idx]
				sqKeyBytes := keySlab[kr.start:kr.end]
				dataKeyBytes := sqKeyBytes[len(syncQueueKeyPrefix):]
				sqKey := string(sqKeyBytes)
				item, err := txn.Get(dataKeyBytes)
				if err != nil {
					if err == badger.ErrKeyNotFound {
						// 远程删除成功后本地数据已物理移除，清理队列并计为确认。
						removed, err := removeQueue(txn, sqKeyBytes)
						if err != nil {
							return err
						}
						if removed {
							removedPending++
						}
						removedSQKeys[sqKey] = true
						confirmedKeys = append(confirmedKeys, key)
						continue
					}
					logx.Errorf("获取key失败 [%s]: %v", key, err)
					continue
				}

				if directItem := directDeleteItems[key]; directItem != nil {
					proofMatched := false
					sqVerified := false
					if len(proofs) > 0 && !written[key] {
						proof := proofs[0][key]
						if snapTime, ok := snapshotTimes[key]; ok && proof.matchesMetadataOnly(p.manager.db, key, item.Version(), snapTime) {
							proofMatched = true
							sqVerified = proof.sqVerified
						}
					}
					if !proofMatched {
						var wrapper SyncQueueItem[T]
						if err = item.Value(func(val []byte) error {
							return json.Unmarshal(val, &wrapper)
						}); err != nil {
							logx.Errorf("反序列化失败 [%s]: %v", key, err)
							continue
						}
						if wrapper.IsSynced || wrapper.HandedOff {
							if delErr := txn.Delete(sqKeyBytes); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
								return delErr
							}
							removedSQKeys[sqKey] = true
							continue
						}
						if snapTime, ok := snapshotTimes[key]; ok && !wrapper.UpdatedAt.IsZero() && !wrapper.UpdatedAt.Equal(snapTime) {
							logx.Infof(" CAS 不匹配，跳过立即删除 [%s]: 快照=%v, 当前=%v", key, snapTime, wrapper.UpdatedAt)
							continue
						}
					}
					if err := txn.Delete(dataKeyBytes); err != nil {
						return err
					}
					written[key] = true
					var removed bool
					if sqVerified {
						if err = txn.Delete(sqKeyBytes); err != nil {
							return err
						}
						removed = true
					} else {
						removed, err = removeQueue(txn, sqKeyBytes)
						if err != nil {
							return err
						}
					}
					if removed {
						removedPending++
					}
					removedSQKeys[sqKey] = true
					confirmedKeys = append(confirmedKeys, key)
					deletedItems = append(deletedItems, directItem)
					continue
				}

				var wrapper SyncQueueItem[T]
				var data []byte
				fast := false
				fastSQVerified := false
				if err = item.Value(func(val []byte) error {
					if len(proofs) > 0 && !written[key] && stampErr == nil {
						proof := proofs[0][key]
						if version, ok := snapshotTimes[key]; ok && proof.matches(p.manager.db, key, item.Version(), version, val) {
							data, fast = markPlainSyncEnvelopeWithStamp(val, stamp)
							if fast {
								fastSQVerified = proof.sqVerified
								return nil
							}
						}
					}
					return json.Unmarshal(val, &wrapper)
				}); err != nil {
					logx.Errorf("反序列化失败 [%s]: %v", key, err)
					continue
				}

				if !fast {
					// 已同步，清理队列条目后跳过
					if wrapper.IsSynced || wrapper.HandedOff {
						if delErr := txn.Delete(sqKeyBytes); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
							return delErr
						}
						removedSQKeys[sqKey] = true
						continue
					}

					// CAS 检查：如果数据在快照后被更新，保留 IsSynced=false 让下次循环重新同步
					if snapTime, ok := snapshotTimes[key]; ok && !wrapper.UpdatedAt.IsZero() && !wrapper.UpdatedAt.Equal(snapTime) {
						logx.Infof(" CAS 不匹配，跳过标记 [%s]: 快照=%v, 当前=%v", key, snapTime, wrapper.UpdatedAt)
						continue
					}

					wrapper.IsSynced = true
					wrapper.SyncedAt = now

					data, err = json.Marshal(&wrapper)
					if err != nil {
						logx.Errorf("序列化失败 [%s]: %v", key, err)
						continue
					}

				}
				if err := txn.Set(dataKeyBytes, data); err != nil {
					return err // 把错误传播出去触发整体回滚
				}
				written[key] = true
				// 同步成功，删除同步队列索引条目
				var removed bool
				if fast && fastSQVerified {
					if err = txn.Delete(sqKeyBytes); err != nil {
						return err
					}
					removed = true
				} else {
					removed, err = removeQueue(txn, sqKeyBytes)
					if err != nil {
						return err
					}
				}
				if removed {
					removedPending++
				}
				removedSQKeys[sqKey] = true
				confirmedKeys = append(confirmedKeys, key)
			}
			return nil
		}

		var err error
		if p.plainConfirmSubmit != nil && p.disposition == nil {
			cmd := &plainWriteBehindConfirmation{
				apply: applyTxn,
				items: len(keys),
				onMetrics: func(lockWait, duration time.Duration, txErr error) {
					p.recordLocalCommitMetrics(localCommitConfirmation, len(keys), lockWait, duration, txErr)
				},
			}
			err = p.plainConfirmSubmit(cmd)
			if err == ErrWriteStoreClosed {
				return nil, 0, nil, nil, err
			}
		} else {
			err = p.updateWriteBehindTransactionKind(localCommitConfirmation, len(keys), func(txn *badger.Txn) error {
				return applyTxn(txn, nil)
			})
		}

		if err == nil {
			return confirmedKeys, removedPending, deletedItems, removedSQKeys, nil
		}

		// 单批过大时自动折半拆批提交，避免调度队列卡死；已提交子批通过返回值汇总给游标与计数。
		if errors.Is(err, badger.ErrTxnTooBig) && len(keys) > 1 {
			middle := len(keys) / 2
			leftConfirmed, leftRemoved, leftDeleted, leftSQ, leftErr := p.batchConfirmSyncedStatusRange(keys[:middle], snapshotTimes, directDeleteItems, proofs...)
			rightConfirmed, rightRemoved, rightDeleted, rightSQ, rightErr := p.batchConfirmSyncedStatusRange(keys[middle:], snapshotTimes, directDeleteItems, proofs...)
			mergedConfirmed := append(leftConfirmed, rightConfirmed...)
			mergedDeleted := append(leftDeleted, rightDeleted...)
			var mergedSQ map[string]bool
			if len(leftSQ) > 0 || len(rightSQ) > 0 {
				mergedSQ = make(map[string]bool, len(leftSQ)+len(rightSQ))
				for k, v := range leftSQ {
					mergedSQ[k] = v
				}
				for k, v := range rightSQ {
					mergedSQ[k] = v
				}
			}
			return mergedConfirmed, leftRemoved + rightRemoved, mergedDeleted, mergedSQ, errors.Join(leftErr, rightErr)
		}

		// 并发冲突：重试
		if err == badger.ErrConflict && attempt < maxRetries-1 {
			logx.Infof(" 更新同步状态冲突，重试 [%d/%d] prefix=%s", attempt+1, maxRetries, p.prefix)
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
			continue
		}

		return nil, 0, nil, nil, err
	}
	return nil, 0, nil, nil, nil
}
