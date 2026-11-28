// 本文件实现 PrefixedBadgerDB 同步队列调度、指标采集及异步批处理主循环。
package nosql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
)

// incrementPendingCount 更新待同步计数
func (p *PrefixedBadgerDB[T]) incrementPendingCount(delta int) {
	p.pendingCountMutex.Lock()
	previous := p.pendingCountCache
	p.pendingCountCache += delta
	pending := p.pendingCountCache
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
	defer p.syncMetricsMu.RUnlock()
	return p.syncMetrics
}

// GetPendingSyncCount 通过同步队列索引快速统计待同步条数（O(K)，无需反序列化）
func (p *PrefixedBadgerDB[T]) GetPendingSyncCount() (int, error) {
	count := 0
	sqPrefix := p.syncQueuePrefix()

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 只需遍历 key，不读 value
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
	p.pendingCountMutex.RLock()
	defer p.pendingCountMutex.RUnlock()
	return p.pendingCountCache
}

// getUnsyncedBatch 通过同步队列索引获取未同步数据（O(K)，K=待同步条数）
func (p *PrefixedBadgerDB[T]) getUnsyncedBatch(limit int) ([]*SyncQueueItem[T], error) {
	var items []*SyncQueueItem[T]
	var orphanSQKeys []string // 数据已同步或已删除，但队列条目残留
	sqPrefix := p.syncQueuePrefix()

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 同步队列 value 为空，仅遍历 key
		it := txn.NewIterator(opts)
		defer it.Close()

		count := 0
		for it.Seek([]byte(sqPrefix)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
			if count >= limit {
				break
			}

			sqKey := string(it.Item().Key())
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
				wrapper.readProof = &syncQueueReadProof{database: p.manager.db, key: dataKey, version: dataItem.Version(), updatedAt: wrapper.UpdatedAt, encodingHash: sha256.Sum256(val)}
				items = append(items, &wrapper)
				count++
				return nil
			})

			if err != nil {
				return err
			}
		}
		return nil
	})

	// 异步清理孤儿队列条目
	if len(orphanSQKeys) > 0 {
		go func(keys []string) {
			_ = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				for _, k := range keys {
					_ = txn.Delete([]byte(k))
				}
				return nil
			})
		}(orphanSQKeys)
	}

	return items, err
}

// 完整的批量同步实现（包含错误处理）
func (p *PrefixedBadgerDB[T]) syncBatch(items []*SyncQueueItem[T]) ([]string, error) {
	return p.syncBatchContext(context.Background(), items)
}

func (p *PrefixedBadgerDB[T]) syncBatchContext(ctx context.Context, items []*SyncQueueItem[T]) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	p.syncLock.RLock()
	target := p.syncTarget
	if !p.syncDB {
		p.syncLock.RUnlock()
		return nil, fmt.Errorf("未开启 syncDB")
	}
	p.syncLock.RUnlock()

	keys := make([]string, 0, len(items))
	for _, wrapper := range items {
		if wrapper != nil && wrapper.Key != "" {
			keys = append(keys, wrapper.Key)
		}
	}
	unlock := p.lockSyncKeys(keys)
	defer unlock()

	currentItems, err := p.currentSyncItems(items)
	if err != nil {
		return nil, err
	}
	items = currentItems
	if len(items) == 0 {
		return nil, nil
	}
	if target != nil {
		return p.syncBatchWithTargetContext(ctx, items, target)
	}

	// 按「操作类型 + 目标 DB 名」双维分组，确保每个事务只操作同一个库。
	// 若所有 item 的 GetRemoteDBName() 结果相同，行为等同于原来的单分组逻辑。
	type groupKey struct {
		op     OpType
		dbName string
	}
	groups := make(map[groupKey][]*SyncQueueItem[T])
	groupOrder := make([]groupKey, 0) // 保留插入顺序，使处理顺序可预测

	for _, wrapper := range items {
		setHashCode(wrapper.Item)

		dbName := ""
		if idb, ok := any(wrapper.Item).(types.IDBName); ok {
			dbName = idb.GetRemoteDBName()
			if dbName == "" {
				dbName = idb.GetLocalDBName()
			}
		}
		key := groupKey{op: wrapper.Op, dbName: dbName}
		if _, exists := groups[key]; !exists {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], wrapper)
	}

	// 构建快照时间戳映射，用于 CAS 检查防止并发写入被错误标记为已同步
	snapshotTimes := make(map[string]time.Time, len(items))
	for _, wrapper := range items {
		snapshotTimes[wrapper.Key] = wrapper.UpdatedAt
	}

	successKeys := make([]string, 0, len(items))
	asyncDeleteCandidates := make([]syncAfterDeleteCandidate[T], 0)
	for _, key := range groupOrder {
		if err := ctx.Err(); err != nil {
			confirmedKeys, confirmErr := p.confirmSyncSuccess(successKeys, snapshotTimes, asyncDeleteCandidates)
			if confirmErr != nil {
				return confirmedKeys, errors.Join(err, confirmErr)
			}
			return confirmedKeys, err
		}
		groupItems := groups[key]

		// 在 isTansaction=false 时完成路由：getDataAction 设置 searchItem.Model → GetDBName 读取
		// GetRemoteDBName() → 若库名变化则 m.db=nil → ensureValidConnection 建立新连接。
		// 之后传给批量函数，批量函数直接使用已路由的 action，无需再次路由。
		groupAction := p.getDataAction(groupItems[0].Item)
		if groupAction == nil {
			logx.Errorf("未找到同步操作对象 [db=%s, op=%s]", key.dbName, key.op)
			continue
		}
		if _, err := groupAction.GetModelDB(groupItems[0].Item); err != nil {
			if isFatalSyncError(err) {
				confirmedKeys, confirmErr := p.confirmSyncSuccess(successKeys, snapshotTimes, asyncDeleteCandidates)
				if confirmErr != nil {
					return confirmedKeys, errors.Join(err, confirmErr)
				}
				return confirmedKeys, err
			}
			logx.Infow("persistence_batch_fallback",
				logx.Field("database", key.dbName),
				logx.Field("operation", key.op),
				logx.Field("fallback", "individual"),
				logx.Field("error", err),
			)
			func() {
				sema := getSyncSema(groupAction, groupItems[0].Item)
				if sema != nil {
					sema <- struct{}{}
					defer func() { <-sema }()
				}
				switch key.op {
				case OpInsert:
					successKeys = append(successKeys, p.insertItemsOneByOne(groupItems)...)
				case OpUpdate:
					successKeys = append(successKeys, p.updateItemsOneByOne(groupItems)...)
				case OpDelete:
					successKeys = append(successKeys, p.deleteItemsOneByOne(groupItems, groupAction)...)
				}
			}()
			p.onSyncAfter(groupItems)
			continue
		}

		fatalObserver := newFatalSyncActionObserver(groupAction)
		func() {
			sema := getSyncSema(groupAction, groupItems[0].Item)
			if sema != nil {
				sema <- struct{}{}
				defer func() { <-sema }()
			}

			switch key.op {
			case OpInsert:
				keys := p.batchInsertWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
				asyncDeleteCandidates = append(asyncDeleteCandidates, p.collectSyncAfterDeleteCandidates(groupItems, keys)...)
			case OpUpdate:
				keys := p.batchUpdateWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
				asyncDeleteCandidates = append(asyncDeleteCandidates, p.collectSyncAfterDeleteCandidates(groupItems, keys)...)
			case OpDelete:
				keys := p.batchDeleteWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
			}
		}()
		if fatalErr := fatalObserver.err(); fatalErr != nil {
			confirmedKeys, confirmErr := p.confirmSyncSuccess(successKeys, snapshotTimes, asyncDeleteCandidates)
			if confirmErr != nil {
				return confirmedKeys, errors.Join(fatalErr, confirmErr)
			}
			return confirmedKeys, fatalErr
		}
		p.onSyncAfter(groupItems)
	}

	return p.confirmSyncSuccess(successKeys, snapshotTimes, asyncDeleteCandidates)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTarget(items []*SyncQueueItem[T], target WriteBehindTarget[T]) ([]string, error) {
	return p.syncBatchWithTargetContext(context.Background(), items, target)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTargetContext(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T]) ([]string, error) {
	snapshotTimes := make(map[string]time.Time, len(items))
	proofs := make(map[string]*syncQueueReadProof, len(items))
	for _, wrapper := range items {
		if wrapper != nil && wrapper.Key != "" {
			snapshotTimes[wrapper.Key] = wrapper.UpdatedAt
			if wrapper.readProof != nil {
				proofs[wrapper.Key] = wrapper.readProof
			}
		}
	}
	result, err := target.SyncBatch(ctx, items)
	if result == nil || len(result.ConfirmedKeys) == 0 {
		if result != nil && len(result.DeadKeys) > 0 {
			logx.Infow("write_behind_dead_keys_observed",
				logx.Field("prefix", p.prefix),
				logx.Field("count", len(result.DeadKeys)),
			)
		}
		return nil, err
	}
	candidates := p.collectSyncAfterDeleteCandidates(items, result.ConfirmedKeys)
	confirmed, confirmErr := p.confirmSyncSuccess(result.ConfirmedKeys, snapshotTimes, candidates, proofs)
	if confirmErr != nil {
		return confirmed, errors.Join(err, confirmErr)
	}
	if len(result.DeadKeys) > 0 {
		logx.Infow("write_behind_dead_keys_observed",
			logx.Field("prefix", p.prefix),
			logx.Field("count", len(result.DeadKeys)),
		)
	}
	return confirmed, err
}

// lockSyncKeys 使同一数据键的远端同步与强制本地删除串行。
// 分片锁避免为每个业务键长期保留 mutex；按分片序号排序后加锁可避免批量同步死锁。
func (p *PrefixedBadgerDB[T]) lockSyncKeys(keys []string) func() {
	return p.lockSyncKeyStripes(keys, false)
}

// lockSyncKeyStripes独立组target共享条带读锁；同key由持久前序和实际在途ID隔离，强制删除仍取排他锁。
func (p *PrefixedBadgerDB[T]) lockSyncKeyStripes(keys []string, independent bool) func() {
	indexes := make([]int, 0, len(keys))
	seen := make(map[int]struct{}, len(keys))
	for _, key := range keys {
		index := syncKeyLockIndex(key)
		if _, ok := seen[index]; ok {
			continue
		}
		seen[index] = struct{}{}
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if independent {
			p.syncKeyLocks[index].RLock()
		} else {
			p.syncKeyLocks[index].Lock()
		}
	}
	return func() {
		for index := len(indexes) - 1; index >= 0; index-- {
			if independent {
				p.syncKeyLocks[indexes[index]].RUnlock()
			} else {
				p.syncKeyLocks[indexes[index]].Unlock()
			}
		}
	}
}

func syncKeyLockIndex(key string) int {
	const offset32 = uint32(2166136261)
	const prime32 = uint32(16777619)
	hash := offset32
	for index := 0; index < len(key); index++ {
		hash ^= uint32(key[index])
		hash *= prime32
	}
	return int(hash % syncKeyLockStripeCount)
}

// currentSyncItems 在获得按键同步锁后重新校验 Badger 中的当前事实。
// 键已被 ForceDeleteLocal 删除或快照已过期时，不得再把旧快照写入远端。
func (p *PrefixedBadgerDB[T]) currentSyncItems(items []*SyncQueueItem[T]) ([]*SyncQueueItem[T], error) {
	current := make([]*SyncQueueItem[T], 0, len(items))
	err := p.manager.db.View(func(txn *badger.Txn) error {
		for _, snapshot := range items {
			if snapshot == nil || snapshot.Key == "" {
				continue
			}
			if !snapshot.fromSyncQueue {
				current = append(current, snapshot)
				continue
			}
			entry, err := txn.Get([]byte(snapshot.Key))
			if err == badger.ErrKeyNotFound {
				continue
			}
			if err != nil {
				return err
			}
			// 原件身份和实际编码均核验，不能仅凭MVCC号跳过坏原件读取。
			var wrapper SyncQueueItem[T]
			unchanged := false
			if err := entry.Value(func(value []byte) error {
				if snapshot.readProof.matches(p.manager.db, snapshot.Key, entry.Version(), snapshot.UpdatedAt, value) && !snapshot.IsSynced && !snapshot.HandedOff {
					unchanged = true
					return nil
				}
				return json.Unmarshal(value, &wrapper)
			}); err != nil {
				return fmt.Errorf("反序列化当前同步数据失败 [key=%s]: %w", snapshot.Key, err)
			}
			if unchanged {
				current = append(current, snapshot)
				continue
			}

			if wrapper.IsSynced || wrapper.HandedOff || !wrapper.UpdatedAt.Equal(snapshot.UpdatedAt) {
				continue
			}
			current = append(current, snapshot)
		}
		return nil
	})
	return current, err
}

// ForceSyncAll 强制同步所有待同步数据（阻塞式）
func (p *PrefixedBadgerDB[T]) ForceSyncAll() error {
	_, err := p.ForceSyncAllContext(context.Background())
	return err
}

// ForceSyncAsync 异步强制同步（不阻塞）
func (p *PrefixedBadgerDB[T]) ForceSyncAsync() {
	go func() {
		if err := p.ForceSyncAll(); err != nil {
			logx.Errorf("异步强制同步失败: %v", err)
		}
	}()
}

// GetSyncStatus 获取同步状态
func (p *PrefixedBadgerDB[T]) GetSyncStatus() SyncStatus {
	p.closeMu.RLock()
	defer p.closeMu.RUnlock()

	pendingCount, _ := p.GetPendingSyncCount()
	totalCount := p.getTotalCount()

	return SyncStatus{
		PendingCount:   pendingCount,
		TotalCount:     totalCount,
		SyncedCount:    totalCount - pendingCount,
		SyncInProgress: p.syncInProgress,
		IsClosed:       p.closed,
	}
}
