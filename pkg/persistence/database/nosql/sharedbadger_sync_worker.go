// 本文件实现 Badger 同步队列后台调度、游标扫描与指标统计。
package nosql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"runtime/debug"
	"time"
)

type syncQueueCursorState struct {
	gen           uint64
	scannedSQKeys []string
	preRemoved    map[string]bool
	limitSQKey    string
	finished      bool
}

func (c *syncQueueCursorState) finish(finishFn func(uint64, string), removedSQKeys map[string]bool) {
	if c == nil || c.finished {
		return
	}
	c.finished = true
	maxContiguous := ""
	for _, sqKey := range c.scannedSQKeys {
		if c.limitSQKey != "" && sqKey >= c.limitSQKey {
			break
		}
		if !(removedSQKeys[sqKey] || c.preRemoved[sqKey]) {
			break
		}
		maxContiguous = sqKey
	}
	finishFn(c.gen, maxContiguous)
}

func (c *syncQueueCursorState) cancel(finishFn func(uint64, string)) {
	if c == nil || c.finished {
		return
	}
	c.finished = true
	finishFn(c.gen, "")
}

func (p *PrefixedBadgerDB[T]) noteSyncQueueWrite(sqKey string) {
	if sqKey == "" {
		return
	}
	p.sqCursorMu.Lock()
	if p.sqResumeKey != "" && sqKey < p.sqResumeKey {
		p.sqResumeKey = sqKey
	}
	if p.sqScanActive && (p.sqPendingMinWrite == "" || sqKey < p.sqPendingMinWrite) {
		p.sqPendingMinWrite = sqKey
	}
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) resetSyncQueueCursor() {
	p.sqCursorMu.Lock()
	p.sqResumeKey = ""
	p.sqPendingMinWrite = ""
	p.sqScanActive = false
	p.sqCursorGen++
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) beginSyncQueueScan() (seekKey string, gen uint64) {
	sqPrefix := p.syncQueuePrefix()
	p.sqCursorMu.Lock()
	p.sqCursorGen++
	gen = p.sqCursorGen
	p.sqScanActive = true
	p.sqPendingMinWrite = ""
	seekKey = p.sqResumeKey
	if seekKey < sqPrefix {
		seekKey = sqPrefix
	}
	p.sqCursorMu.Unlock()
	return seekKey, gen
}

func (p *PrefixedBadgerDB[T]) noteSyncQueueWrapAround(gen uint64, firstSQKey string) {
	if firstSQKey == "" {
		return
	}
	p.sqCursorMu.Lock()
	if p.sqCursorGen == gen && (p.sqResumeKey == "" || firstSQKey < p.sqResumeKey) {
		p.sqResumeKey = firstSQKey
	}
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) isScanActiveForGen(gen uint64) bool {
	if gen == 0 {
		return false
	}
	p.sqCursorMu.Lock()
	active := p.sqScanActive && p.sqCursorGen == gen
	p.sqCursorMu.Unlock()
	return active
}

func (p *PrefixedBadgerDB[T]) finishSyncQueueScan(gen uint64, maxContiguousRemovedSQKey string) {
	p.sqCursorMu.Lock()
	if p.sqCursorGen == gen && p.sqScanActive {
		if maxContiguousRemovedSQKey != "" {
			nextResume := maxContiguousRemovedSQKey + "\x00"
			if p.sqPendingMinWrite != "" && p.sqPendingMinWrite < nextResume {
				nextResume = p.sqPendingMinWrite
			}
			p.sqResumeKey = nextResume
		}
		p.sqScanActive = false
		p.sqPendingMinWrite = ""
	}
	p.sqCursorMu.Unlock()
}

// incrementPendingCount 更新待同步计数
func (p *PrefixedBadgerDB[T]) incrementPendingCount(delta int) {
	p.pendingCountMutex.Lock()
	previous := p.pendingCountCache
	p.pendingCountCache += delta
	pending := p.pendingCountCache
	p.pendingCountAtomic.Store(int64(pending))
	if pending > 0 && previous <= 0 {
		p.pendingFirstAt = time.Now()
	}
	if pending <= 0 {
		p.pendingFirstAt = time.Time{}
	}
	p.pendingCountMutex.Unlock()
	p.syncMetricsMu.Lock()
	if pending > p.syncMetrics.MaxPending {
		p.syncMetrics.MaxPending = pending
	}
	p.syncMetricsMu.Unlock()
	if delta > 0 && p.manager.config.SyncFlushThreshold > 0 {
		p.triggerSync()
	}
}

// triggerSync 通知 syncToOtherDB 立即执行同步（非阻塞，幂等）
func (p *PrefixedBadgerDB[T]) triggerSync() {
	// 手动独立组等待者与自动worker共用原通知源；捕获选批前的代际，不能丢新写/应用决策唤醒。
	if rt := p.disposition; rt != nil && rt.groups != nil {
		rt.groups.signal()
	}
	select {
	case p.syncTrigger <- struct{}{}:
	default:
	}
}

// getDataAction 获取同步操作。
// 若 adapter 实现了 IActionCloner，则自动 Clone 一个独立实例，
// 避免多个同步 goroutine 共享同一 MySQL 实例的 m.tx/m.isTansaction 字段导致竞争。
func (p *PrefixedBadgerDB[T]) getDataAction(item *T) types.IDataAction {
	if p.syncList != nil {
		model := item
		if model == nil {
			model = new(T)
			if nm, ok := any(model).(types.IModelNewHook); ok {
				nm.NewModel()
			}
		}
		searchItem := p.syncList.GetSearchItem()
		searchItem.Model = model
		action := p.syncList.GetDBAdapter(searchItem)
		if action != nil {
			if cloner, ok := action.(IActionCloner); ok {
				return cloner.Clone()
			}
		}
		return action
	}
	return nil
}

// rebuildSyncQueue 启动时一次性扫描，为已有的 IsSynced=false 条目补充同步队列索引。
// 保证从旧版本升级后待同步数据不会丢失。
func (p *PrefixedBadgerDB[T]) rebuildSyncQueue() (int, error) {
	p.resetSyncQueueCursor()
	defer p.resetSyncQueueCursor()
	if p.manager.config.WriteBehindFailure != nil {
		return p.rebuildDispositionSyncQueue()
	}
	// 第一步：收集所有 IsSynced=false 且缺少队列条目的 key
	var missingKeys []string

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(p.prefix)); it.ValidForPrefix([]byte(p.prefix)); it.Next() {
			item := it.Item()
			key := string(item.Key())

			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return nil // 跳过格式异常条目
				}
				if !wrapper.IsSynced {
					sqKey := p.syncQueueKey(key)
					if _, err := txn.Get([]byte(sqKey)); err == badger.ErrKeyNotFound {
						missingKeys = append(missingKeys, key)
					}
				}
				return nil
			})
			if err != nil {
				continue
			}
		}
		return nil
	})

	if err != nil || len(missingKeys) == 0 {
		return 0, err
	}

	// 第二步：分批写入同步队列条目
	const batchSize = 1000
	added := 0
	for start := 0; start < len(missingKeys); start += batchSize {
		end := start + batchSize
		if end > len(missingKeys) {
			end = len(missingKeys)
		}
		batch := missingKeys[start:end]

		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, key := range batch {
				if err := txn.Set([]byte(p.syncQueueKey(key)), nil); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return added, err
		}
		added += len(batch)
	}

	logx.Infof("同步队列索引重建完成 [prefix=%s, 补充条目: %d]", p.prefix, added)
	return added, nil
}

// syncToOtherDB 同步到其他数据库（修复死循环问题 + 立即同步）
func (p *PrefixedBadgerDB[T]) syncToOtherDB() {
	defer p.wg.Done()
	// 捕获 BadgerDB 内部可能产生的 nil pointer panic（如 memtable 轮换期间的竞态），
	// 防止意外崩溃导致整个服务退出。同步 goroutine 退出后，服务仍可正常运行，
	// 服务重启时 syncOnce 会重新启动同步 goroutine。
	defer func() {
		if r := recover(); r != nil {
			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()
			logx.Errorf("syncToOtherDB panic recovered, sync goroutine exiting [prefix=%s]: %v\n%s",
				p.prefix, r, string(debug.Stack()))
		}
	}()

	config := p.manager.config
	if p.disposition != nil {
		p.syncWithDisposition()
		return
	}
	if config.SyncFlushThreshold > 0 {
		p.syncAdaptive()
		return
	}
	interval := config.SyncInterval
	minInterval := config.SyncMinInterval
	maxInterval := config.SyncMaxInterval

	//  启动后立即检查一次
	p.syncLock.RLock()
	hasDB := p.syncDB
	p.syncLock.RUnlock()

	if hasDB {
		// 启动时重建同步队列索引（兼容旧版本升级）
		if rebuilt, err := p.rebuildSyncQueue(); err != nil {
			logx.Errorf("同步队列索引重建失败 [prefix=%s]: %v", p.prefix, err)
		} else if rebuilt > 0 {
			logx.Infof("同步队列索引已重建 [prefix=%s, 补充: %d]", p.prefix, rebuilt)
		}

		pendingCount, err := p.GetPendingSyncCount()
		if err == nil && pendingCount > 0 {
			logx.Infof("启动时发现待同步数据 [prefix=%s, count=%d], 立即执行同步", p.prefix, pendingCount)

			// 初始化 pendingCountCache，避免 ticker 因 cache=0 跳过同步
			p.pendingCountMutex.Lock()
			p.pendingCountCache = pendingCount
			p.pendingCountAtomic.Store(int64(pendingCount))
			p.pendingCountMutex.Unlock()

			p.syncMutex.Lock()
			p.syncInProgress = true
			p.syncMutex.Unlock()

			start := time.Now()
			if _, err := p.processSyncQueue(); err != nil {
			}
			duration := time.Since(start)

			p.pendingCountMutex.RLock()
			remainingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			logx.Infof("初始同步完成 [prefix=%s, 处理: %d, 剩余: %d, 耗时: %v]",
				p.prefix, pendingCount, remainingCount, duration)

			//  如果还有剩余数据,缩短间隔
			if remainingCount > 0 {
				interval = minInterval
			}
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			p.syncLock.RLock()
			hasDB := p.syncDB
			p.syncLock.RUnlock()

			if !hasDB {
				continue
			}

			// 用 pendingCountCache 替代全表扫描，避免大数据量下超时阻塞
			p.pendingCountMutex.RLock()
			pendingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			if pendingCount <= 0 {
				interval = min(interval*2, maxInterval)
				ticker.Reset(interval)
				continue
			}

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()
				logx.Infof("上次同步未完成，跳过本次 [prefix=%s]", p.prefix)
				continue
			}
			p.syncInProgress = true
			p.syncMutex.Unlock()

			start := time.Now()

			synced, err := p.processSyncQueue()
			if err != nil {
				logx.Errorf("同步失败 [prefix=%s]: %v", p.prefix, err)
			}

			duration := time.Since(start)

			p.pendingCountMutex.RLock()
			remainingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			//  动态调整间隔
			if remainingCount > 0 {
				interval = minInterval
				if synced == 0 {
					// trigger case 已在处理这批数据，ticker 空转，不重复触发
					ticker.Reset(interval)
					continue
				}
				p.triggerSync() // 还有数据，立即再触发一次
			} else if duration < interval/2 {
				interval = max(interval/2, minInterval)
			} else if duration > interval {
				interval = min(duration*2, maxInterval)
			}

			ticker.Reset(interval)
			if synced > 0 {
				logx.Infof("同步完成 [prefix=%s, 同步: %d, 剩余: %d, 耗时: %v, 下次间隔: %v]",
					p.prefix, synced, remainingCount, duration, interval)
			}

		case <-p.syncTrigger:
			// 写入数据后立即触发同步（不受 ticker 间隔限制）
			p.syncLock.RLock()
			hasDB := p.syncDB
			p.syncLock.RUnlock()

			if !hasDB {
				continue
			}

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()
				continue
			}
			p.syncInProgress = true
			p.syncMutex.Unlock()

			// 短暂等待让窗口期内的小写入能合并到同一个 batch（减少小事务）
			if d := p.manager.config.SyncBatchDelay; d > 0 {
				time.Sleep(d)
			}

			synced, err := p.processSyncQueue()
			if err != nil {
				logx.Errorf("触发同步失败 [prefix=%s]: %v", p.prefix, err)
			}

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			p.pendingCountMutex.RLock()
			remaining := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			if synced > 0 {
				logx.Infof("触发同步完成 [prefix=%s, 同步: %d, 剩余: %d]", p.prefix, synced, remaining)
			}
			// 若还有数据，继续触发直到消费完
			if remaining > 0 && synced > 0 {
				p.triggerSync()
			}

		case <-p.closeCh:
			//  优化：添加超时保护，避免无限等待
			logx.Infof("收到关闭信号 [prefix=%s]", p.prefix)

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()

				// 等待同步完成，最多等待 10 秒
				logx.Infof("等待当前同步操作完成 [prefix=%s]", p.prefix)
				timeout := time.After(10 * time.Second)
				ticker := time.NewTicker(100 * time.Millisecond)
				defer ticker.Stop()

				for {
					select {
					case <-timeout:
						logx.Errorf("等待同步完成超时（10秒），强制退出 [prefix=%s]", p.prefix)
						return
					case <-ticker.C:
						p.syncMutex.Lock()
						if !p.syncInProgress {
							p.syncMutex.Unlock()
							logx.Infof("同步操作已完成 [prefix=%s]", p.prefix)
							logx.Infof("syncToOtherDB 退出 [prefix=%s]", p.prefix)
							return
						}
						p.syncMutex.Unlock()
					}
				}
			} else {
				p.syncMutex.Unlock()
			}

			logx.Infof("syncToOtherDB 退出 [prefix=%s]", p.prefix)
			return
		}
	}
}

// processSyncQueue 执行一轮同步，返回实际同步成功数和错误
func (p *PrefixedBadgerDB[T]) processSyncQueue() (synced int, err error) {
	return p.processSyncQueueContext(context.Background(), p.manager.config.SyncBatchSize)
}

func (p *PrefixedBadgerDB[T]) recordSyncMetrics(synced int, err error, duration time.Duration) {
	p.syncMetricsMu.Lock()
	defer p.syncMetricsMu.Unlock()
	p.syncMetrics.Attempts++
	p.syncMetrics.LastDuration = duration
	p.syncMetrics.TotalDuration += duration
	if err != nil {
		p.syncMetrics.Failures++
	}
	if synced > 0 {
		p.syncMetrics.SyncedItems += uint64(synced)
		if err == nil {
			p.syncMetrics.LastSuccessAt = time.Now().UTC()
		}
	}
}

// GetSyncMetrics 返回后台同步指标快照。
func (p *PrefixedBadgerDB[T]) GetSyncMetrics() SyncMetrics {
	p.syncMetricsMu.RLock()
	m := p.syncMetrics
	p.syncMetricsMu.RUnlock()
	p.syncLock.RLock()
	rt := p.disposition
	p.syncLock.RUnlock()
	if rt != nil {
		m.DispositionPaused = int(rt.pausedCount.Load())
		m.DispositionUnknown = int(rt.unknownCount.Load())
		m.DispositionHandedOff = int(rt.handedOffCount.Load())
	}
	return m
}

// GetPendingSyncCount 通过同步队列索引快速统计待同步条数（O(K)，无需反序列化）
func (p *PrefixedBadgerDB[T]) GetPendingSyncCount() (int, error) {
	count := 0
	sqPrefix := p.syncQueuePrefix()

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 只需遍历 key，不读 value
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(sqPrefix)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
			count++
		}
		return nil
	})

	return count, err
}

// GetCachedPendingSyncCount 返回由写入和同步事务维护的 O(1) 待同步计数。
// 它适合高频背压判断；运维对账仍应使用 GetPendingSyncCount 扫描同步索引。
func (p *PrefixedBadgerDB[T]) GetCachedPendingSyncCount() int {
	return int(p.pendingCountAtomic.Load())
}

// deleteOrphanSyncQueueKeys 在事务内复核并发重新写入状态后安全清理残留队列索引，返回已确认删除键和最小未删除键。
func (p *PrefixedBadgerDB[T]) deleteOrphanSyncQueueKeys(sqKeys []string) (map[string]bool, string) {
	if len(sqKeys) == 0 {
		return nil, ""
	}
	removed := make(map[string]bool, len(sqKeys))
	minFailed := ""
	const chunkSize = 1000
	for start := 0; start < len(sqKeys); start += chunkSize {
		end := start + chunkSize
		if end > len(sqKeys) {
			end = len(sqKeys)
		}
		batch := sqKeys[start:end]
		batchRemoved := make([]string, 0, len(batch))
		var batchSkipped []string
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			batchRemoved = batchRemoved[:0]
			batchSkipped = batchSkipped[:0]
			for _, sqKey := range batch {
				dataKey := p.dataKeyFromSyncQueueKey(sqKey)
				if item, getErr := txn.Get([]byte(dataKey)); getErr == nil {
					var wrapper SyncQueueItem[T]
					if valErr := item.Value(func(val []byte) error {
						return json.Unmarshal(val, &wrapper)
					}); valErr != nil || (!wrapper.IsSynced && !wrapper.HandedOff) {
						batchSkipped = append(batchSkipped, sqKey)
						continue
					}
				} else if !errors.Is(getErr, badger.ErrKeyNotFound) {
					return getErr
				}
				if delErr := txn.Delete([]byte(sqKey)); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
					return delErr
				}
				batchRemoved = append(batchRemoved, sqKey)
			}
			return nil
		})
		if err != nil {
			for _, k := range batch {
				if minFailed == "" || k < minFailed {
					minFailed = k
				}
			}
			continue
		}
		for _, k := range batchRemoved {
			removed[k] = true
		}
		for _, k := range batchSkipped {
			if minFailed == "" || k < minFailed {
				minFailed = k
			}
		}
	}
	return removed, minFailed
}

// getUnsyncedBatch 通过同步队列索引获取未同步数据（O(K)，K=待同步条数）
func (p *PrefixedBadgerDB[T]) getUnsyncedBatch(limit int) ([]*SyncQueueItem[T], error) {
	var items []*SyncQueueItem[T]
	var orphanSQKeys []string // 数据已同步或已删除，但队列条目残留
	sqPrefix := p.syncQueuePrefix()
	seekKey, gen := p.beginSyncQueueScan()
	wrappedFirstSQKey := ""

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 同步队列 value 为空，仅遍历 key
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		count := 0
		scanFrom := func(startKey string, upperBound string) error {
			for it.Seek([]byte(startKey)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
				if count >= limit {
					break
				}

				sqKey := string(it.Item().Key())
				if upperBound != "" && sqKey >= upperBound {
					break
				}
				dataKey := p.dataKeyFromSyncQueueKey(sqKey)

				// 读取实际数据条目
				dataItem, err := txn.Get([]byte(dataKey))
				if err != nil {
					// 数据 key 已被物理删除，同步队列条目为孤儿
					orphanSQKeys = append(orphanSQKeys, sqKey)
					continue
				}

				err = dataItem.Value(func(val []byte) error {
					var wrapper SyncQueueItem[T]
					if err := json.Unmarshal(val, &wrapper); err != nil {
						return fmt.Errorf("反序列化待同步数据失败 [key=%s]: %w", dataKey, err)
					}

					// 防御性检查：数据已标记为已同步但队列条目残留
					if wrapper.IsSynced || wrapper.HandedOff {
						orphanSQKeys = append(orphanSQKeys, sqKey)
						return nil
					}

					if wrapper.Item != nil {
						if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
							hook.NewModel()
						}
					}
					wrapper.fromSyncQueue = true
					wrapper.scanGen = gen
					wrapper.scanSQKey = sqKey
					wrapper.readProof = &syncQueueReadProof{database: p.manager.db, key: dataKey, version: dataItem.Version(), updatedAt: wrapper.UpdatedAt, encodingHash: sha256.Sum256(val)}
					items = append(items, &wrapper)
					if upperBound != "" && wrappedFirstSQKey == "" {
						wrappedFirstSQKey = sqKey
					}
					count++
					return nil
				})

				if err != nil {
					return err
				}
			}
			return nil
		}

		if scanErr := scanFrom(seekKey, ""); scanErr != nil {
			return scanErr
		}
		if count == 0 && seekKey > sqPrefix {
			return scanFrom(sqPrefix, seekKey)
		}
		return nil
	})

	if wrappedFirstSQKey != "" {
		p.noteSyncQueueWrapAround(gen, wrappedFirstSQKey)
	}
	if err != nil || len(items) == 0 {
		p.finishSyncQueueScan(gen, "")
	}

	// 异步清理孤儿队列条目
	if len(orphanSQKeys) > 0 {
		go func(keys []string) {
			_, _ = p.deleteOrphanSyncQueueKeys(keys)
		}(orphanSQKeys)
	}

	return items, err
}

// syncNextUnsyncedBatchContext 将队列索引扫描、单次加锁值读取与远端同步合为一次按键加锁流程，避免重复读取与计算摘要。
func (p *PrefixedBadgerDB[T]) syncNextUnsyncedBatchContext(ctx context.Context, batchSize int, target WriteBehindTarget[T]) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		return 0, ErrInvalidSyncLimit
	}

	for {
		synced, retryStale, err := p.syncNextUnsyncedBatchAttempt(ctx, batchSize, target)
		if err != nil || !retryStale {
			return synced, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

func (p *PrefixedBadgerDB[T]) syncNextUnsyncedBatchAttempt(ctx context.Context, batchSize int, target WriteBehindTarget[T]) (int, bool, error) {
	sqPrefix := p.syncQueuePrefix()
	seekKey, gen := p.beginSyncQueueScan()
	wrappedFirstSQKey := ""
	capHint := batchSize
	if pending := p.GetCachedPendingSyncCount(); pending > 0 && pending < capHint {
		capHint = pending
	} else if pending <= 0 && capHint > 16 {
		capHint = 16
	}
	candidateSQKeys := make([]string, 0, capHint)
	candidateDataKeys := make([]string, 0, capHint)

	// Phase A：仅轻量扫描 \x00sq: 键收集候选集，不在无锁阶段重复点查数据键；存在性与状态统一在 Phase B 锁内核验。
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		scanFrom := func(startKey string, upperBound string) error {
			for it.Seek([]byte(startKey)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
				if len(candidateDataKeys) >= batchSize {
					break
				}
				sqKey := string(it.Item().Key())
				if upperBound != "" && sqKey >= upperBound {
					break
				}
				candidateSQKeys = append(candidateSQKeys, sqKey)
				candidateDataKeys = append(candidateDataKeys, p.dataKeyFromSyncQueueKey(sqKey))
				if upperBound != "" && wrappedFirstSQKey == "" {
					wrappedFirstSQKey = sqKey
				}
			}
			return nil
		}

		if scanErr := scanFrom(seekKey, ""); scanErr != nil {
			return scanErr
		}
		if len(candidateDataKeys) == 0 && seekKey > sqPrefix {
			return scanFrom(sqPrefix, seekKey)
		}
		return nil
	})
	if err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("获取未同步数据失败: %w", err)
	}
	if wrappedFirstSQKey != "" {
		p.noteSyncQueueWrapAround(gen, wrappedFirstSQKey)
	}
	if len(candidateDataKeys) == 0 {
		p.finishSyncQueueScan(gen, "")
		return 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, err
	}

	p.syncLock.RLock()
	syncDB := p.syncDB
	if target == nil {
		target = p.syncTarget
	}
	p.syncLock.RUnlock()
	if !syncDB {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("未开启 syncDB")
	}

	// Phase B：仅获取一次按键同步锁并在锁内打开一次 View 读取正文和生成读证明。
	unlock := p.lockSyncKeys(candidateDataKeys)
	defer unlock()

	items := make([]*SyncQueueItem[T], 0, len(candidateDataKeys))
	wrappers := make([]SyncQueueItem[T], len(candidateDataKeys))
	proofs := make([]syncQueueReadProof, len(candidateDataKeys))
	directDeleteCapable := supportsSyncAfterDelete[T]()
	var staleSQKeys []string
	err = p.manager.db.View(func(txn *badger.Txn) error {
		var keyBuf []byte
		for idx, dataKey := range candidateDataKeys {
			sqKey := candidateSQKeys[idx]
			keyBuf = append(keyBuf[:0], dataKey...)
			dataItem, getErr := txn.Get(keyBuf)
			if getErr != nil {
				if errors.Is(getErr, badger.ErrKeyNotFound) {
					staleSQKeys = append(staleSQKeys, sqKey)
					continue
				}
				return getErr
			}
			if valErr := dataItem.Value(func(val []byte) error {
				wrapper := &wrappers[idx]
				if unmarshalErr := json.Unmarshal(val, wrapper); unmarshalErr != nil {
					return fmt.Errorf("反序列化待同步数据失败 [key=%s]: %w", dataKey, unmarshalErr)
				}
				if wrapper.IsSynced || wrapper.HandedOff {
					staleSQKeys = append(staleSQKeys, sqKey)
					return nil
				}
				if wrapper.Item != nil {
					if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
						hook.NewModel()
					}
				}
				wrapper.fromSyncQueue = true
				wrapper.scanGen = gen
				wrapper.scanSQKey = sqKey
				proof := &proofs[idx]
				if directDeleteCapable {
					// 直接删除路径只校验 DB/key/MVCC version/UpdatedAt，跳过 sha256；若运行时返回 false 则安全回退完整反序列化。
					*proof = syncQueueReadProof{
						database:    p.manager.db,
						key:         dataKey,
						version:     dataItem.Version(),
						updatedAt:   wrapper.UpdatedAt,
						versionOnly: true,
						sqVerified:  true,
					}
				} else {
					*proof = syncQueueReadProof{
						database:     p.manager.db,
						key:          dataKey,
						version:      dataItem.Version(),
						updatedAt:    wrapper.UpdatedAt,
						encodingHash: sha256.Sum256(val),
						sqVerified:   true,
					}
				}
				wrapper.readProof = proof
				items = append(items, wrapper)
				return nil
			}); valErr != nil {
				return valErr
			}
		}
		return nil
	})
	if err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("获取未同步数据失败: %w", err)
	}

	removedStale, minFailedStaleSQKey := p.deleteOrphanSyncQueueKeys(staleSQKeys)
	cursor := &syncQueueCursorState{
		gen:           gen,
		scannedSQKeys: candidateSQKeys,
		preRemoved:    removedStale,
		limitSQKey:    minFailedStaleSQKey,
	}
	defer cursor.cancel(p.finishSyncQueueScan)

	if len(items) == 0 {
		cursor.finish(p.finishSyncQueueScan, nil)
		// 若本轮采集的候选键全部为孤儿/已同步旧索引且已顺利清理，则推进游标继续下一批，避免误判无进展。
		return 0, len(removedStale) > 0 && minFailedStaleSQKey == "", nil
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}

	// Phase C：在同一按键锁内直接执行同步和确认，不再调用 currentSyncItems 重做读核验。
	logx.Debugf("开始同步 [prefix=%s, 数量: %d]", p.prefix, len(items))
	confirmedKeys, err := p.syncBatchLocked(ctx, items, target, cursor)
	successCount := len(confirmedKeys)
	if err != nil {
		logx.Errorf("批量同步失败 [prefix=%s, 已确认=%d]: %v", p.prefix, successCount, err)
		return successCount, false, err
	}
	if successCount == 0 {
		logx.Errorf("同步未确认任何数据 [prefix=%s, 待同步: %d]", p.prefix, len(items))
		return 0, false, nil
	}
	if successCount < len(items) {
		logx.Infof("同步部分完成 [prefix=%s, 成功: %d/%d]", p.prefix, successCount, len(items))
		return successCount, false, nil
	}
	logx.Debugf("同步成功 [prefix=%s, 成功: %d/%d]", p.prefix, successCount, len(items))
	return successCount, false, nil
}

func (p *PrefixedBadgerDB[T]) cursorStateForItems(items []*SyncQueueItem[T]) *syncQueueCursorState {
	if len(items) == 0 {
		return nil
	}
	var gen uint64
	scanned := make([]string, 0, len(items))
	for _, wrapper := range items {
		if wrapper == nil || !wrapper.fromSyncQueue || wrapper.scanGen == 0 || wrapper.scanSQKey == "" {
			return nil
		}
		if gen == 0 {
			gen = wrapper.scanGen
		} else if wrapper.scanGen != gen {
			return nil
		}
		scanned = append(scanned, wrapper.scanSQKey)
	}
	if !p.isScanActiveForGen(gen) {
		return nil
	}
	return &syncQueueCursorState{
		gen:           gen,
		scannedSQKeys: scanned,
	}
}
