// 本文件实现远端写入确认后的本地队列状态推进与异步物理删除回收。
package nosql

import (
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/zeromicro/go-zero/core/logx"
)

func (p *PrefixedBadgerDB[T]) confirmSyncSuccess(successKeys []string, snapshotTimes map[string]time.Time, candidates []syncAfterDeleteCandidate[T], proofs ...map[string]*syncQueueReadProof) ([]string, error) {
	if len(successKeys) == 0 {
		return successKeys, nil
	}
	confirmedKeys, removedPending, err := p.batchConfirmSyncedStatus(successKeys, snapshotTimes, proofs...)
	if err != nil {
		logx.Errorf("更新同步状态失败（下次循环将重试这些记录）[prefix=%s]: %v", p.prefix, err)
		return nil, err
	}
	p.incrementPendingCount(-removedPending)
	p.scheduleSyncAfterDelete(p.collectConfirmedDeleteCandidates(candidates, confirmedKeys))
	return confirmedKeys, nil
}

func (p *PrefixedBadgerDB[T]) collectConfirmedDeleteCandidates(candidates []syncAfterDeleteCandidate[T], confirmedKeys []string) []syncAfterDeleteCandidate[T] {
	confirmed := make(map[string]struct{}, len(confirmedKeys))
	for _, key := range confirmedKeys {
		confirmed[key] = struct{}{}
	}
	result := make([]syncAfterDeleteCandidate[T], 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := confirmed[candidate.Key]; ok {
			result = append(result, candidate)
		}
	}
	return result
}

func (p *PrefixedBadgerDB[T]) collectSyncAfterDeleteCandidates(items []*SyncQueueItem[T], successKeys []string) []syncAfterDeleteCandidate[T] {
	if len(items) == 0 || len(successKeys) == 0 {
		return nil
	}
	successSet := make(map[string]struct{}, len(successKeys))
	for _, key := range successKeys {
		successSet[key] = struct{}{}
	}

	candidates := make([]syncAfterDeleteCandidate[T], 0, len(successKeys))
	for _, wrapper := range items {
		if wrapper == nil || wrapper.Item == nil {
			continue
		}
		if _, ok := successSet[wrapper.Key]; !ok {
			continue
		}
		if _, ok := any(wrapper.Item).(ISyncAfterDelete[T]); !ok {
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
	for _, candidate := range candidates {
		if p.IsClosed() {
			return processed, deleted
		}
		if candidate.Item == nil {
			continue
		}
		processed++

		deletedNow, handled := p.processSingleSyncAfterDeleteCandidate(candidate)
		if !handled {
			continue
		}
		if deletedNow {
			deleted++
		}
	}
	return processed, deleted
}

func (p *PrefixedBadgerDB[T]) processSingleSyncAfterDeleteCandidate(candidate syncAfterDeleteCandidate[T]) (deleted bool, handled bool) {
	syncAfterDelete, ok := any(candidate.Item).(ISyncAfterDelete[T])
	if !ok {
		return false, false
	}

	var needDelete bool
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
	if !needDelete {
		return false, true
	}

	deletedNow, err := p.deleteSyncedKeyIfUnchanged(candidate)
	if err != nil {
		logx.Errorf("异步删除本地同步缓存失败 [%s]: %v", candidate.Key, err)
		return false, true
	}
	return deletedNow, true
}

func (p *PrefixedBadgerDB[T]) deleteSyncedKeyIfUnchanged(candidate syncAfterDeleteCandidate[T]) (bool, error) {
	deleted := false
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(candidate.Key))
		if err != nil {
			if err == badger.ErrKeyNotFound {
				return nil
			}
			return err
		}

		var wrapper SyncQueueItem[T]
		if err := item.Value(func(val []byte) error {
			return json.Unmarshal(val, &wrapper)
		}); err != nil {
			return err
		}

		if wrapper.IsDeleted || !wrapper.IsSynced {
			return nil
		}
		if !wrapper.UpdatedAt.Equal(candidate.UpdatedAt) {
			return nil
		}

		deleted = true
		return txn.Delete([]byte(candidate.Key))
	})
	return deleted, err
}

func (p *PrefixedBadgerDB[T]) onSyncAfter(items []*SyncQueueItem[T]) {
	if len(items) == 0 {
		return
	}
	if iosa, ok := any(items[0].Item).(IOnSyncAfter[T]); ok {
		//如果异常不影响主流程，可以忽略错误
		// defer func() {
		// 	if err := recover(); err != nil {
		// 		logx.Errorf("执行 OnSyncAfter 发生恐慌: %v", err)
		// 	}
		// }()
		err := iosa.OnSyncAfter(items)
		if err != nil {
			logx.Errorf("执行 OnSyncAfter 失败: %v", err)
		}
	}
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
	if len(keys) == 0 {
		return nil, 0, nil
	}
	removeQueue := func(txn *badger.Txn, key string) (bool, error) {
		queueKey := []byte(p.syncQueueKey(key))
		if _, err := txn.Get(queueKey); err != nil {
			if err == badger.ErrKeyNotFound {
				return false, nil
			}
			return false, err
		}
		return true, txn.Delete(queueKey)
	}

	now := time.Now()

	// ErrConflict 时最多重试 3 次（业务层并发写同一 key 时需要重试）
	const maxRetries = 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		confirmedKeys := make([]string, 0, len(keys))
		removedPending := 0
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			// Badger事务内待写项的Version为readTs，不能将已改写的重复key误认原MVCC版本。
			written := make(map[string]bool, len(keys))
			for _, key := range keys {
				item, err := txn.Get([]byte(key))
				if err != nil {
					if err == badger.ErrKeyNotFound {
						// 远程删除成功后本地数据已物理移除，清理队列并计为确认。
						removed, err := removeQueue(txn, key)
						if err != nil {
							return err
						}
						if removed {
							removedPending++
						}
						confirmedKeys = append(confirmedKeys, key)
						continue
					}
					logx.Errorf("获取key失败 [%s]: %v", key, err)
					continue
				}

				var wrapper SyncQueueItem[T]
				var data []byte
				fast := false
				if err = item.Value(func(val []byte) error {
					if len(proofs) > 0 && !written[key] {
						if version, ok := snapshotTimes[key]; ok && proofs[0][key].matches(p.manager.db, key, item.Version(), version, val) {
							data, fast = markPlainSyncEnvelope(val, now)
							if fast {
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
						_ = txn.Delete([]byte(p.syncQueueKey(key)))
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
				if err := txn.Set([]byte(key), data); err != nil {
					return err // 把错误传播出去触发整体回滚
				}
				written[key] = true
				// 同步成功，删除同步队列索引条目
				removed, err := removeQueue(txn, key)
				if err != nil {
					return err
				}
				if removed {
					removedPending++
				}
				confirmedKeys = append(confirmedKeys, key)
			}
			return nil
		})

		if err == nil {
			return confirmedKeys, removedPending, nil
		}

		// 并发冲突：重试
		if err == badger.ErrConflict && attempt < maxRetries-1 {
			logx.Infof(" 更新同步状态冲突，重试 [%d/%d] prefix=%s", attempt+1, maxRetries, p.prefix)
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
			continue
		}

		return nil, 0, err
	}
	return nil, 0, nil
}
