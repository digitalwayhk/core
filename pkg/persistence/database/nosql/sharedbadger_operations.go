// Package nosql 提供 PrefixedBadgerDB 有序可靠 Save/Delete 本地事务原语。
package nosql

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
)

// WriteOperationType 表示可靠本地事务中的保存或删除操作。
type WriteOperationType uint8

const (
	// WriteOperationSave 表示按 key 执行可靠 upsert。
	WriteOperationSave WriteOperationType = iota + 1
	// WriteOperationDelete 表示按 key 写入可靠删除 tombstone。
	WriteOperationDelete
)

var (
	// ErrWriteConflictDeleted 表示普通 Save 试图复活已经写入 tombstone 的 key。
	ErrWriteConflictDeleted = errors.New("可靠写入不能复活已删除数据")
	// ErrInvalidWriteOperation 表示操作类型、item 或业务 key 无效。
	ErrInvalidWriteOperation = errors.New("可靠本地写操作无效")
)

const localWriteTransactionMaxOperations = 1000

// WriteOperation 描述一个按接收顺序提交的可靠本地 Save/Delete 操作。
type WriteOperation[T types.IModel] struct {
	Type WriteOperationType
	Item *T
}

// ApplyWriteOperations 在一个 Badger 事务内按切片顺序提交 Save/Delete 操作。
func (p *PrefixedBadgerDB[T]) ApplyWriteOperations(operations []WriteOperation[T]) (BatchWriteResult, error) {
	if p == nil || p.IsClosed() {
		return BatchWriteResult{}, fmt.Errorf("%w: BadgerDB 实例已关闭", ErrInvalidWriteOperation)
	}
	if err := p.writeBehindBindError(); err != nil {
		return BatchWriteResult{}, err
	}
	if len(operations) == 0 {
		return BatchWriteResult{}, nil
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()
	committed := 0
	for start := 0; start < len(operations); start += localWriteTransactionMaxOperations {
		end := start + localWriteTransactionMaxOperations
		if end > len(operations) {
			end = len(operations)
		}
		batchCommitted, newQueueCount, err := p.applyWriteOperationBatchAdaptive(operations[start:end], needSync)
		committed += batchCommitted
		if needSync && newQueueCount > 0 {
			p.incrementPendingCount(newQueueCount)
		}
		if err != nil {
			if needSync && committed > 0 {
				p.triggerSync()
			}
			return BatchWriteResult{Committed: committed}, fmt.Errorf(
				"可靠本地批次提交失败（已成功 %d/%d）: %w",
				committed,
				len(operations),
				err,
			)
		}
	}
	if needSync {
		p.triggerSync()
	}
	return BatchWriteResult{Committed: committed}, nil
}

func (p *PrefixedBadgerDB[T]) applyWriteOperationBatchAdaptive(
	operations []WriteOperation[T],
	needSync bool,
) (committed int, newQueueCount int, err error) {
	newQueueCount, err = p.applyWriteOperationBatch(operations, needSync)
	if err == nil {
		return len(operations), newQueueCount, nil
	}
	if !errors.Is(err, badger.ErrTxnTooBig) || len(operations) <= 1 {
		return 0, 0, err
	}
	middle := len(operations) / 2
	leftCommitted, leftQueueCount, leftErr := p.applyWriteOperationBatchAdaptive(operations[:middle], needSync)
	if leftErr != nil {
		return leftCommitted, leftQueueCount, leftErr
	}
	rightCommitted, rightQueueCount, rightErr := p.applyWriteOperationBatchAdaptive(operations[middle:], needSync)
	return leftCommitted + rightCommitted, leftQueueCount + rightQueueCount, rightErr
}

func (p *PrefixedBadgerDB[T]) applyWriteOperationsWithPlainConfirms(
	operations []WriteOperation[T],
	confirms []*plainWriteBehindConfirmation,
	confirmFirst bool,
) (BatchWriteResult, error) {
	if len(operations) == 0 && len(confirms) == 0 {
		return BatchWriteResult{}, nil
	}
	if len(operations) == 0 {
		p.runPlainConfirmsDirect(confirms)
		return BatchWriteResult{}, nil
	}
	if len(confirms) == 0 {
		return p.ApplyWriteOperations(operations)
	}
	if p == nil || p.IsClosed() {
		return BatchWriteResult{}, fmt.Errorf("%w: BadgerDB 实例已关闭", ErrInvalidWriteOperation)
	}
	if err := p.writeBehindBindError(); err != nil {
		return BatchWriteResult{}, err
	}
	if p.disposition != nil || len(operations) > localWriteTransactionMaxOperations {
		return BatchWriteResult{}, badger.ErrTxnTooBig
	}
	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	start := time.Now()
	p.localStorageMu.Lock()
	locked := time.Now()
	newQueueCount := 0
	minSQKey := ""
	var fgWritten map[string]struct{}
	var err error
	const maxConflictRetries = 5
	for attempt := 0; ; attempt++ {
		newQueueCount = 0
		minSQKey = ""
		fgWritten = nil
		for _, c := range confirms {
			c.done = false
			c.commitErr = nil
		}
		err = p.manager.db.Update(func(txn *badger.Txn) error {
			newQueueCount = 0
			minSQKey = ""
			fgWritten = nil
			if confirmFirst {
				for _, c := range confirms {
					if cErr := c.apply(txn, nil); cErr != nil {
						return cErr
					}
				}
				var opErr error
				newQueueCount, minSQKey, _, opErr = p.applyPlainWriteBatchTxn(txn, operations, needSync, false)
				return opErr
			}
			var opErr error
			newQueueCount, minSQKey, fgWritten, opErr = p.applyPlainWriteBatchTxn(txn, operations, needSync, true)
			if opErr != nil {
				return opErr
			}
			for _, c := range confirms {
				if cErr := c.apply(txn, fgWritten); cErr != nil {
					return cErr
				}
			}
			return nil
		})
		if !errors.Is(err, badger.ErrConflict) || attempt >= maxConflictRetries {
			break
		}
	}
	p.localStorageMu.Unlock()
	duration := time.Since(locked)
	lockWait := locked.Sub(start)

	p.recordLocalCommitMetrics(localCommitForeground, len(operations), lockWait, duration, err)
	for _, c := range confirms {
		c.commitErr = err
		c.done = err == nil
		if c.onMetrics != nil {
			c.onMetrics(0, duration, err)
		}
	}
	if err != nil {
		return BatchWriteResult{}, err
	}
	if needSync {
		if minSQKey != "" {
			p.noteSyncQueueWrite(minSQKey)
		}
		if newQueueCount > 0 {
			p.incrementPendingCount(newQueueCount)
		}
		p.triggerSync()
	}
	return BatchWriteResult{Committed: len(operations)}, nil
}

func (p *PrefixedBadgerDB[T]) runPlainConfirmsDirect(confirms []*plainWriteBehindConfirmation) {
	if len(confirms) == 0 {
		return
	}
	start := time.Now()
	p.localStorageMu.Lock()
	locked := time.Now()
	var err error
	const maxConflictRetries = 5
	for attempt := 0; ; attempt++ {
		err = p.manager.db.Update(func(txn *badger.Txn) error {
			for _, c := range confirms {
				if cErr := c.apply(txn, nil); cErr != nil {
					return cErr
				}
			}
			return nil
		})
		if !errors.Is(err, badger.ErrConflict) || attempt >= maxConflictRetries {
			break
		}
	}
	p.localStorageMu.Unlock()
	if errors.Is(err, badger.ErrTxnTooBig) && len(confirms) > 1 {
		middle := len(confirms) / 2
		p.runPlainConfirmsDirect(confirms[:middle])
		p.runPlainConfirmsDirect(confirms[middle:])
		return
	}
	duration := time.Since(locked)
	lockWait := locked.Sub(start)
	for i, c := range confirms {
		c.commitErr = err
		c.done = true
		if c.onMetrics != nil {
			lw := time.Duration(0)
			if i == 0 {
				lw = lockWait
			}
			c.onMetrics(lw, duration, err)
		}
	}
}

func (p *PrefixedBadgerDB[T]) applyWriteOperationBatch(
	operations []WriteOperation[T],
	needSync bool,
) (int, error) {
	newQueueCount := 0
	minSQKey := ""
	err := p.updateWriteBehindTransactionKind(localCommitForeground, len(operations), func(txn *badger.Txn) error {
		newQueueCount = 0
		minSQKey = ""
		if p.disposition == nil {
			var opErr error
			newQueueCount, minSQKey, _, opErr = p.applyPlainWriteBatchTxn(txn, operations, needSync, false)
			return opErr
		}
		// 每次实际事务（含TooBig二分重试）独立收集，不跨回滚/已提交前缀复用。
		groups := make(map[string]struct{})
		wrappers := make(map[string]*SyncQueueItem[T], len(operations))
		var queuedSQKeys map[string]string
		if needSync {
			queuedSQKeys = make(map[string]string, len(operations))
		}
		for index, operation := range operations {
			if operation.Item == nil {
				return fmt.Errorf("%w: 第 %d 项 item 不能为空", ErrInvalidWriteOperation, index)
			}
			key := p.generateKey(operation.Item)
			if key == "" {
				return fmt.Errorf("%w: 第 %d 项 key 不能为空", ErrInvalidWriteOperation, index)
			}
			wrapper, ok := wrappers[key]
			if !ok {
				var err error
				if operation.Type == WriteOperationSave {
					// 首个操作为 Save 时仅解析外层元数据，跳过后续会被覆盖的旧 *T 反序列化与堆分配。
					wrapper, err = readSyncQueueMetaOnly[T](txn, key)
				} else {
					wrapper, err = readSyncQueueItem[T](txn, key)
				}
				if err != nil {
					return err
				}
				wrappers[key] = wrapper
			}

			wrapper, changed, err := applyWriteOperation(key, wrapper, operation)
			if err != nil {
				return fmt.Errorf("第 %d 项提交失败: %w", index, err)
			}
			wrappers[key] = wrapper
			if !changed {
				continue
			}
			data, err := json.Marshal(wrapper)
			if err != nil {
				return fmt.Errorf("序列化可靠写入失败 [key=%s]: %w", key, err)
			}
			if err := txn.Set([]byte(key), data); err != nil {
				return err
			}
			if !needSync {
				continue
			}
			prepared := p.copyNewDispositionSnapshot(wrapper, data)
			if sqKey, exists := queuedSQKeys[key]; exists {
				if minSQKey == "" || sqKey < minSQKey {
					minSQKey = sqKey
				}
				if err := p.ensureDispositionSnapshot(txn, key, prepared, groups); err != nil {
					return err
				}
				continue
			}
			sqKey := p.syncQueueKey(key)
			if minSQKey == "" || sqKey < minSQKey {
				minSQKey = sqKey
			}
			created, err := p.ensureSyncQueueSnapshotWithKey(txn, key, sqKey, prepared, groups)
			if err != nil {
				return err
			}
			queuedSQKeys[key] = sqKey
			if created {
				newQueueCount++
			}
		}
		if err := p.deleteEmptyDispositionGroups(txn, groups); err != nil {
			return err
		}
		if needSync && minSQKey != "" {
			p.noteSyncQueueWrite(minSQKey)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if needSync && minSQKey != "" {
		p.noteSyncQueueWrite(minSQKey)
	}
	return newQueueCount, nil
}

type plainBatchEntry[T types.IModel] struct {
	wrapper     *SyncQueueItem[T]
	sqKeyBytes  []byte
	dataKeyByte []byte
	dataKeyStr  string
	existed     bool
	dirty       bool
	enqueued    bool
}

// applyPlainWriteBatchTxn 仅用于未启用 disposition 的普通 write-behind 前台写路径。
// 使用连续 keySlab、连续 wrapperSlab、批内同键合并、新键免查 sqKey 及大批量并行 JSON 编码，
// 保持既有 SyncQueueItem 线格式、\x00sq: 键格式与错误语义完全等价。
func (p *PrefixedBadgerDB[T]) applyPlainWriteBatchTxn(
	txn *badger.Txn,
	operations []WriteOperation[T],
	needSync bool,
	trackWritten bool,
) (newQueueCount int, minSQKey string, fgWritten map[string]struct{}, err error) {
	n := len(operations)
	if n == 0 {
		return 0, "", nil, nil
	}
	batchNow := time.Now()
	keySlab := make([]byte, 0, n*(len(syncQueueKeyPrefix)+len(p.prefix)+96))
	wrapperSlab := make([]SyncQueueItem[T], n)
	slabUsed := 0

	// singleEntry 用于 n==1 快速路径，彻底跳过 map 分配。
	var singleEntry plainBatchEntry[T]
	var singleKey string
	var entries map[string]*plainBatchEntry[T]
	var entrySlice []plainBatchEntry[T]
	dirtyOrder := make([]*plainBatchEntry[T], 0, n)
	if n > 1 {
		entries = make(map[string]*plainBatchEntry[T], n)
		entrySlice = make([]plainBatchEntry[T], 0, n)
	}
	keyOffsets := make([]struct{ start, end int }, 0, n)
	typeKeyBytes := func(item *T) (int, int) {
		start := len(keySlab)
		keySlab = append(keySlab, syncQueueKeyPrefix...)
		keySlab = append(keySlab, p.prefix...)
		if localRowCode, ok := any(item).(types.ILocalRowCode); ok {
			lk := localRowCode.GetLocalKey()
			if lk == "" {
				keySlab = keySlab[:start]
				return start, start
			}
			keySlab = append(keySlab, lk...)
		} else if rowCode, ok := any(item).(types.IRowCode); ok {
			hk := rowCode.GetHash()
			if hk == "" {
				keySlab = keySlab[:start]
				return start, start
			}
			keySlab = append(keySlab, hk...)
		} else {
			keySlab = keySlab[:start]
			return start, start
		}
		return start, len(keySlab)
	}
	// 先统一生成连续 keySlab，保证后续取出的切片在整批过程中不会因扩容失效。
	// 若中段出现 nil/空 key，保留前段 0..index-1 以便超大前段仍先触发 ErrTxnTooBig 二分再返回错误。
	var pendingErr error
	validOps := n
	for index, operation := range operations {
		if operation.Item == nil {
			pendingErr = fmt.Errorf("%w: 第 %d 项 item 不能为空", ErrInvalidWriteOperation, index)
			validOps = index
			break
		}
		s, e := typeKeyBytes(operation.Item)
		if s == e {
			pendingErr = fmt.Errorf("%w: 第 %d 项 key 不能为空", ErrInvalidWriteOperation, index)
			validOps = index
			break
		}
		keyOffsets = append(keyOffsets, struct{ start, end int }{s, e})
	}

	var minDataKeyBytes []byte
	for index := 0; index < validOps; index++ {
		operation := operations[index]
		off := keyOffsets[index]
		sqKeyBytes := keySlab[off.start:off.end]
		dataKeyBytes := sqKeyBytes[len(syncQueueKeyPrefix):]
		var entry *plainBatchEntry[T]
		if n == 1 {
			if singleKey != "" {
				entry = &singleEntry
			} else {
				singleKey = string(dataKeyBytes)
				entry = &singleEntry
				entry.sqKeyBytes = sqKeyBytes
				entry.dataKeyByte = dataKeyBytes
				var w *SyncQueueItem[T]
				if operation.Type == WriteOperationSave {
					w, err = readSyncQueueMetaOnlyBytes[T](txn, dataKeyBytes)
				} else {
					w, err = readSyncQueueItemBytes[T](txn, dataKeyBytes)
				}
				if err != nil {
					return 0, "", nil, err
				}
				entry.wrapper = w
				entry.existed = w != nil
			}
		} else {
			if existing, ok := entries[string(dataKeyBytes)]; ok {
				entry = existing
			} else {
				dataKeyStr := string(dataKeyBytes)
				var w *SyncQueueItem[T]
				if operation.Type == WriteOperationSave {
					w, err = readSyncQueueMetaOnlyBytes[T](txn, dataKeyBytes)
				} else {
					w, err = readSyncQueueItemBytes[T](txn, dataKeyBytes)
				}
				if err != nil {
					return 0, "", nil, err
				}
				entrySlice = append(entrySlice, plainBatchEntry[T]{
					wrapper:     w,
					sqKeyBytes:  sqKeyBytes,
					dataKeyByte: dataKeyBytes,
					dataKeyStr:  dataKeyStr,
					existed:     w != nil,
				})
				entry = &entrySlice[len(entrySlice)-1]
				entries[dataKeyStr] = entry
			}
		}
		now := batchNow
		if entry.dirty {
			// 同批同键多次变更时刷新时间戳，维持顺序变更可区分。
			now = time.Now()
		}
		var newWrapperSlot *SyncQueueItem[T]
		if entry.wrapper == nil {
			newWrapperSlot = &wrapperSlab[slabUsed]
			slabUsed++
		}
		dataKeyStr := singleKey
		if n > 1 {
			dataKeyStr = entry.dataKeyStr
		}
		wrapper, changed, opErr := applyWriteOperationWithTime(dataKeyStr, entry.wrapper, newWrapperSlot, operation, now)
		if opErr != nil {
			// 若前段已有合法脏项，先落入 txn 再返回错误，确保超大前段仍可触发 ErrTxnTooBig 二分。
			pendingErr = fmt.Errorf("第 %d 项提交失败: %w", index, opErr)
			break
		}
		entry.wrapper = wrapper
		if changed && !entry.dirty {
			entry.dirty = true
			dirtyOrder = append(dirtyOrder, entry)
		}
	}

	if len(dirtyOrder) == 0 {
		return 0, "", nil, pendingErr
	}

	toMarshal := make([]*SyncQueueItem[T], len(dirtyOrder))
	for i, entry := range dirtyOrder {
		toMarshal[i] = entry.wrapper
	}
	encoded, mErr := marshalBatchParallel(toMarshal)
	if mErr != nil {
		return 0, "", nil, fmt.Errorf("序列化可靠写入失败: %w", mErr)
	}
	if trackWritten {
		fgWritten = make(map[string]struct{}, len(dirtyOrder))
	}
	for i, entry := range dirtyOrder {
		if err := txn.Set(entry.dataKeyByte, encoded[i]); err != nil {
			return 0, "", nil, err
		}
		if trackWritten {
			keyStr := entry.dataKeyStr
			if keyStr == "" {
				keyStr = singleKey
			}
			fgWritten[keyStr] = struct{}{}
		}
		if !needSync {
			continue
		}
		if len(minDataKeyBytes) == 0 || bytes.Compare(entry.dataKeyByte, minDataKeyBytes) < 0 {
			minDataKeyBytes = entry.dataKeyByte
		}
		if !entry.existed {
			// 同事务刚确认 dataKey 不存在的新键，直接写 \x00sq: 省去多余 txn.Get。
			if err := txn.Set(entry.sqKeyBytes, nil); err != nil {
				return 0, "", nil, err
			}
			entry.enqueued = true
			newQueueCount++
			continue
		}
		if _, sqErr := txn.Get(entry.sqKeyBytes); sqErr == nil {
			continue
		} else if !errors.Is(sqErr, badger.ErrKeyNotFound) {
			return 0, "", nil, sqErr
		}
		if err := txn.Set(entry.sqKeyBytes, nil); err != nil {
			return 0, "", nil, err
		}
		entry.enqueued = true
		newQueueCount++
	}
	if pendingErr != nil {
		return 0, "", nil, pendingErr
	}
	if needSync && len(minDataKeyBytes) > 0 {
		minSQKey = syncQueueKeyPrefix + string(minDataKeyBytes)
		p.noteSyncQueueWrite(minSQKey)
	}
	return newQueueCount, minSQKey, fgWritten, nil
}

type syncQueueMetaOnly struct {
	Key       string     `json:"key"`
	CreatedAt time.Time  `json:"created_at"`
	SyncedAt  *time.Time `json:"synced_at,omitempty"`
	IsDeleted bool       `json:"is_deleted,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

func readSyncQueueMetaOnly[T types.IModel](txn *badger.Txn, key string) (*SyncQueueItem[T], error) {
	return readSyncQueueMetaOnlyBytes[T](txn, []byte(key))
}

func readSyncQueueMetaOnlyBytes[T types.IModel](txn *badger.Txn, key []byte) (*SyncQueueItem[T], error) {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var meta syncQueueMetaOnly
	if err := item.Value(func(value []byte) error { return json.Unmarshal(value, &meta) }); err != nil {
		return nil, err
	}
	wrapper := &SyncQueueItem[T]{
		Key:       meta.Key,
		CreatedAt: meta.CreatedAt,
		IsDeleted: meta.IsDeleted,
	}
	if meta.SyncedAt != nil {
		wrapper.SyncedAt = *meta.SyncedAt
	}
	if meta.DeletedAt != nil {
		wrapper.DeletedAt = *meta.DeletedAt
	}
	return wrapper, nil
}

func readSyncQueueItem[T types.IModel](txn *badger.Txn, key string) (*SyncQueueItem[T], error) {
	return readSyncQueueItemBytes[T](txn, []byte(key))
}

func readSyncQueueItemBytes[T types.IModel](txn *badger.Txn, key []byte) (*SyncQueueItem[T], error) {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var wrapper SyncQueueItem[T]
	if err := item.Value(func(value []byte) error { return json.Unmarshal(value, &wrapper) }); err != nil {
		return nil, err
	}
	return &wrapper, nil
}

func applyWriteOperation[T types.IModel](
	key string,
	wrapper *SyncQueueItem[T],
	operation WriteOperation[T],
) (*SyncQueueItem[T], bool, error) {
	return applyWriteOperationWithTime(key, wrapper, nil, operation, time.Now())
}

func applyWriteOperationWithTime[T types.IModel](
	key string,
	wrapper *SyncQueueItem[T],
	newSlot *SyncQueueItem[T],
	operation WriteOperation[T],
	now time.Time,
) (*SyncQueueItem[T], bool, error) {
	switch operation.Type {
	case WriteOperationSave:
		return applySaveOperationWithTime(key, wrapper, newSlot, operation.Item, now)
	case WriteOperationDelete:
		return applyDeleteOperationWithTime(wrapper, now)
	default:
		return wrapper, false, fmt.Errorf("%w: type=%d", ErrInvalidWriteOperation, operation.Type)
	}
}

func applySaveOperationWithTime[T types.IModel](key string, wrapper *SyncQueueItem[T], newSlot *SyncQueueItem[T], item *T, now time.Time) (*SyncQueueItem[T], bool, error) {
	if wrapper != nil {
		if wrapper.IsDeleted {
			return wrapper, false, fmt.Errorf("%w [key=%s]", ErrWriteConflictDeleted, key)
		}
		wrapper.Op = OpUpdate
		wrapper.Item = item
		wrapper.UpdatedAt = now
		wrapper.IsSynced = false
		wrapper.HandedOff = false
		if rowDate, ok := any(item).(types.IRowDate); ok {
			rowDate.SetUpdatedAt(now)
			if rowDate.GetCreatedAt() == nil {
				rowDate.SetCreatedAt(wrapper.CreatedAt)
			}
		}
		return wrapper, true, nil
	}
	if newSlot != nil {
		*newSlot = SyncQueueItem[T]{
			Key:       key,
			Item:      item,
			Op:        OpInsert,
			CreatedAt: now,
			UpdatedAt: now,
			IsSynced:  false,
			IsDeleted: false,
		}
		wrapper = newSlot
	} else {
		wrapper = &SyncQueueItem[T]{
			Key:       key,
			Item:      item,
			Op:        OpInsert,
			CreatedAt: now,
			UpdatedAt: now,
			IsSynced:  false,
			IsDeleted: false,
		}
	}
	if rowDate, ok := any(item).(types.IRowDate); ok {
		rowDate.SetCreatedAt(now)
		rowDate.SetUpdatedAt(now)
	}
	return wrapper, true, nil
}

func applyDeleteOperationWithTime[T types.IModel](wrapper *SyncQueueItem[T], now time.Time) (*SyncQueueItem[T], bool, error) {
	if wrapper == nil || wrapper.IsDeleted {
		return wrapper, false, nil
	}
	wrapper.Op = OpDelete
	wrapper.IsDeleted = true
	wrapper.DeletedAt = now
	wrapper.UpdatedAt = now
	wrapper.IsSynced = false
	wrapper.HandedOff = false
	return wrapper, true, nil
}

// StorageSize 返回当前共享 Badger 的 LSM 与 value log 原生大小快照。
func (p *PrefixedBadgerDB[T]) StorageSize() BadgerSize {
	if p == nil || p.manager == nil {
		return BadgerSize{}
	}
	return p.manager.Size()
}
