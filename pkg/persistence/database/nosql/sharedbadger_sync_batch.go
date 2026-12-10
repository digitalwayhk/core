// 本文件实现 Badger 异步写回批次同步执行、分段键锁与自定义目标派发。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"sort"
	"time"
)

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

	cursor := p.cursorStateForItems(items)
	defer cursor.cancel(p.finishSyncQueueScan)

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
	return p.syncBatchLocked(ctx, items, target, cursor)
}

func (p *PrefixedBadgerDB[T]) syncBatchLocked(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T], cursor *syncQueueCursorState) ([]string, error) {
	if target != nil {
		return p.syncBatchWithTargetContextCursor(ctx, items, target, cursor)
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
	proofs := make(map[string]*syncQueueReadProof, len(items))
	for _, wrapper := range items {
		snapshotTimes[wrapper.Key] = wrapper.UpdatedAt
		if wrapper.readProof != nil {
			proofs[wrapper.Key] = wrapper.readProof
		}
	}

	successKeys := make([]string, 0, len(items))
	asyncDeleteCandidates := make([]syncAfterDeleteCandidate[T], 0)
	for _, key := range groupOrder {
		if err := ctx.Err(); err != nil {
			confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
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
				confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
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
			confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
			if confirmErr != nil {
				return confirmedKeys, errors.Join(fatalErr, confirmErr)
			}
			return confirmedKeys, fatalErr
		}
		p.onSyncAfter(groupItems)
	}

	return p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTargetContext(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T]) ([]string, error) {
	cursor := p.cursorStateForItems(items)
	defer cursor.cancel(p.finishSyncQueueScan)
	return p.syncBatchWithTargetContextCursor(ctx, items, target, cursor)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTargetContextCursor(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T], cursor *syncQueueCursorState) ([]string, error) {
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
	confirmed, confirmErr := p.confirmSyncSuccessWithCursor(result.ConfirmedKeys, snapshotTimes, candidates, cursor, proofs)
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
