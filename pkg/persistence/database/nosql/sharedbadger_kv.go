// 本文件实现 PrefixedBadgerDB 的 KV 读写、批量加载与本地删除操作。
package nosql

import (
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"time"
)

// Set 写入数据
func (p *PrefixedBadgerDB[T]) Set(item *T, ttl time.Duration, fn ...func(wrapper *SyncQueueItem[T])) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if err := p.writeBehindBindError(); err != nil {
		return err
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()
	if needSync && ttl > 0 {
		return fmt.Errorf("%w [prefix=%s]", ErrWriteBehindTTL, p.prefix)
	}

	data, err := p.setItem(key, needSync, item, fn...)
	if err != nil {
		return err
	}
	queueCreated := false
	sqKey := ""
	if needSync {
		sqKey = p.syncQueueKey(key)
	}
	err = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		queueCreated = false
		entry := badger.NewEntry([]byte(key), data)
		if ttl > 0 {
			entry = entry.WithTTL(ttl)
		}
		if err := txn.SetEntry(entry); err != nil {
			return err
		}
		if needSync {
			var err error
			queueCreated, err = p.ensureSyncQueueEntry(txn, key)
			if err != nil {
				return err
			}
			p.noteSyncQueueWrite(sqKey)
		}
		return nil
	})

	if err == nil && needSync {
		p.noteSyncQueueWrite(sqKey)
		if queueCreated {
			p.incrementPendingCount(1)
		}
		p.triggerSync()
	}
	return err
}

func (p *PrefixedBadgerDB[T]) BatchInsert(items []*T) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if err := p.writeBehindBindError(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	// BadgerDB 单事务有内存上限（默认约 10MB），超过会触发 ErrTxnTooBig。
	// 按固定批次分组提交，每批最多 1000 条。
	const batchSize = 1000
	successCount := 0

	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]

		newQueueKeys := make(map[string]struct{}, len(batch))
		minSQKey := ""
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for k := range newQueueKeys {
				delete(newQueueKeys, k)
			}
			minSQKey = ""
			var groups map[string]struct{}
			if p.disposition != nil {
				groups = make(map[string]struct{})
			}
			for _, item := range batch {
				key := p.generateKey(item)
				if key == "" {
					return badger.ErrEmptyKey
				}

				data, err := p.setItem(key, needSync, item)
				if err != nil {
					return err
				}

				entry := badger.NewEntry([]byte(key), data)
				if err := txn.SetEntry(entry); err != nil {
					return err
				}
				if needSync {
					if sqKey := p.syncQueueKey(key); minSQKey == "" || sqKey < minSQKey {
						minSQKey = sqKey
					}
					if _, seen := newQueueKeys[key]; seen {
						if err := p.ensureDispositionEntry(txn, key, groups); err != nil {
							return err
						}
						continue
					}
					created, err := p.ensureSyncQueueEntry(txn, key, groups)
					if err != nil {
						return err
					}
					if created {
						newQueueKeys[key] = struct{}{}
					}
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
			return fmt.Errorf("BatchInsert 第 %d-%d 条失败（已成功 %d 条）: %w", start, end, successCount, err)
		}
		successCount += len(batch)
		if needSync {
			if minSQKey != "" {
				p.noteSyncQueueWrite(minSQKey)
			}
			p.incrementPendingCount(len(newQueueKeys))
		}
	}

	if needSync {
		p.triggerSync()
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueEntry(txn *badger.Txn, dataKey string, deferredGroups ...map[string]struct{}) (bool, error) {
	return p.ensureSyncQueueSnapshot(txn, dataKey, nil, deferredGroups...)
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueSnapshot(txn *badger.Txn, dataKey string, prepared *dispositionPreparedSnapshot[T], deferredGroups ...map[string]struct{}) (bool, error) {
	return p.ensureSyncQueueSnapshotWithKey(txn, dataKey, p.syncQueueKey(dataKey), prepared, deferredGroups...)
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueSnapshotWithKey(txn *badger.Txn, dataKey, sqKey string, prepared *dispositionPreparedSnapshot[T], deferredGroups ...map[string]struct{}) (bool, error) {
	if err := p.ensureDispositionSnapshot(txn, dataKey, prepared, deferredGroups...); err != nil {
		return false, err
	}
	queueKey := []byte(sqKey)
	if _, err := txn.Get(queueKey); err == nil {
		return false, nil
	} else if err != badger.ErrKeyNotFound {
		return false, err
	}
	if err := txn.Set(queueKey, nil); err != nil {
		return false, err
	}
	return true, nil
}

// BatchLoad 将远端数据库拉取的数据批量写入本地 BadgerDB，标记为已同步（不会触发反向同步回远端）。
// 适用于用户登录时把远程数据拉到本地的场景。
func (p *PrefixedBadgerDB[T]) BatchLoad(items ...*T) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if len(items) == 0 {
		return nil
	}

	const batchSize = 1000
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]

		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			now := time.Now()
			for _, item := range batch {
				key := p.generateKey(item)
				if key == "" {
					return badger.ErrEmptyKey
				}
				wrapper := &SyncQueueItem[T]{
					Key:       key,
					Item:      item,
					Op:        OpUpdate, // 远端数据直接写入本地，标记为更新（如果不存在则相当于插入）
					CreatedAt: now,
					UpdatedAt: now,
					IsSynced:  true, // 来自远端，无需再同步
					SyncedAt:  now,
				}
				data, err := json.Marshal(wrapper)
				if err != nil {
					return fmt.Errorf("序列化失败 [%s]: %w", key, err)
				}
				if err := txn.Set([]byte(key), data); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("BatchLoad 第 %d-%d 条失败: %w", start, end, err)
		}
	}
	return nil
}

// DeleteBySubPrefix 删除所有 key 以 subPrefix 开头的本地数据（物理删除，不触发同步）。
// 适用于用户退出时清理本地缓存。
// subPrefix 不需要带 p.prefix，方法内部自动拼接，例如传入 "102765296354105388888:" 即可。
//
// 行为：
//   - 已同步（IsSynced=true）的条目立即删除；
//   - 未同步（IsSynced=false）的条目跳过，由后台 goroutine 等待同步完成后自动删除；
//   - 返回值为本次立即删除的数量。
func (p *PrefixedBadgerDB[T]) DeleteBySubPrefix(subPrefix string) (int, error) {
	if p.IsClosed() {
		return 0, fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}

	fullPrefix := p.prefix + subPrefix
	keys, err := p.collectKeysByPrefix(fullPrefix)
	if err != nil {
		return 0, err
	}
	return p.deleteLocalKeysWithDeferredSync(keys, fullPrefix, false)
}

func (p *PrefixedBadgerDB[T]) collectKeysByPrefix(fullPrefix string) ([]string, error) {
	keys := make([]string, 0)
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte(fullPrefix)); it.ValidForPrefix([]byte(fullPrefix)); it.Next() {
			keys = append(keys, string(it.Item().Key()))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("扫描 key 失败 [prefix=%s]: %w", fullPrefix, err)
	}
	return keys, nil
}

func (p *PrefixedBadgerDB[T]) splitKeysBySyncStatus(keys []string) ([]string, []string, error) {
	if len(keys) == 0 {
		return nil, nil, nil
	}

	syncedKeys := make([]string, 0, len(keys))
	pendingKeys := make([]string, 0)
	err := p.manager.db.View(func(txn *badger.Txn) error {
		for _, key := range keys {
			item, err := txn.Get([]byte(key))
			if err != nil {
				if err == badger.ErrKeyNotFound {
					continue
				}
				return err
			}

			synced := true // 反序列化失败时保守视为已同步（直接删除）
			if err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if unmarshalErr := json.Unmarshal(val, &wrapper); unmarshalErr == nil && !wrapper.IsSynced {
					synced = false
				}
				return nil
			}); err != nil {
				return err
			}

			if synced {
				syncedKeys = append(syncedKeys, key)
			} else {
				pendingKeys = append(pendingKeys, key)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return syncedKeys, pendingKeys, nil
}

func (p *PrefixedBadgerDB[T]) deleteLocalKeysWithDeferredSync(keys []string, logPrefix string, triggerSync bool) (int, error) {
	syncedKeys, pendingKeys, err := p.splitKeysBySyncStatus(keys)
	if err != nil {
		return 0, fmt.Errorf("检查 key 同步状态失败 [prefix=%s]: %w", logPrefix, err)
	}

	// 立即删除已同步的条目
	deleted := 0
	if len(syncedKeys) > 0 {
		deleted, err = p.physicalDeleteKeys(syncedKeys)
		if err != nil {
			return deleted, err
		}
	}

	// 对未同步的条目，后台等待同步完成后再删除
	if len(pendingKeys) > 0 {
		logx.Infof("本地延迟删除: 已删除 %d 条，%d 条待同步，后台自动清理中 [prefix=%s]",
			deleted, len(pendingKeys), logPrefix)
		if triggerSync {
			p.triggerSync()
		}
		go p.waitAndDeleteKeys(pendingKeys, logPrefix)
	}

	return deleted, nil
}

// waitAndDeleteKeys 后台轮询，等待指定 key 同步完成后物理删除。
func (p *PrefixedBadgerDB[T]) waitAndDeleteKeys(keys []string, logPrefix string) {
	const (
		maxWait = 10 * time.Minute
	)
	pollInterval := p.manager.config.DeferredDeletePollInterval
	deadline := time.Now().Add(maxWait)
	remaining := keys

	for len(remaining) > 0 {
		if time.Now().After(deadline) {
			logx.Errorf("本地延迟删除后台清理超时，%d 条数据未能删除 [prefix=%s]", len(remaining), logPrefix)
			return
		}
		if p.IsClosed() {
			return
		}

		time.Sleep(pollInterval)

		// 重新检查哪些已同步完成
		var readyKeys, stillPending []string
		_ = p.manager.db.View(func(txn *badger.Txn) error {
			for _, k := range remaining {
				item, err := txn.Get([]byte(k))
				if err == badger.ErrKeyNotFound {
					continue // 已不存在，忽略
				}
				if err != nil {
					stillPending = append(stillPending, k)
					continue
				}
				synced := true
				_ = item.Value(func(val []byte) error {
					var wrapper SyncQueueItem[T]
					if err := json.Unmarshal(val, &wrapper); err == nil && !wrapper.IsSynced {
						synced = false
					}
					return nil
				})
				if synced {
					readyKeys = append(readyKeys, k)
				} else {
					stillPending = append(stillPending, k)
				}
			}
			return nil
		})

		if len(readyKeys) > 0 {
			n, err := p.physicalDeleteKeys(readyKeys)
			if err != nil {
				logx.Errorf("本地延迟删除后台删除失败: %v [prefix=%s]", err, logPrefix)
			} else {
				logx.Infof("本地延迟删除后台清理 %d 条 [prefix=%s]", n, logPrefix)
			}
		}
		remaining = stillPending
	}
	logx.Infof("本地延迟删除后台清理完成 [prefix=%s]", logPrefix)
}

// physicalDeleteKeys 分批物理删除指定 key 列表（每批 1000 条）。
func (p *PrefixedBadgerDB[T]) physicalDeleteKeys(keys []string) (int, error) {
	const batchSize = 1000
	deleted := 0
	for start := 0; start < len(keys); start += batchSize {
		end := start + batchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, k := range batch {
				if err := txn.Delete([]byte(k)); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return deleted, fmt.Errorf("physicalDeleteKeys 第 %d-%d 条失败（已删 %d 条）: %w", start, end, deleted, err)
		}
		deleted += len(batch)
	}
	return deleted, nil
}

func (p *PrefixedBadgerDB[T]) setItem(key string, needSync bool, item *T, fn ...func(wrapper *SyncQueueItem[T])) ([]byte, error) {
	if item == nil {
		return nil, fmt.Errorf("item 不能为空")
	}

	existingWrapper, err := p.getWrapper(key)
	var wrapper *SyncQueueItem[T]

	if err == nil && existingWrapper != nil {
		if existingWrapper.IsDeleted {
			return nil, fmt.Errorf("无法更新已删除的项，key=%s", key)
		}
		wrapper = existingWrapper
		wrapper.Op = OpUpdate
		wrapper.Item = item
		wrapper.UpdatedAt = time.Now()
		wrapper.IsSynced = false
		wrapper.HandedOff = false
		if irde, ok := any(item).(types.IRowDate); ok {
			irde.SetUpdatedAt(wrapper.UpdatedAt)
			if irde.GetCreatedAt() == nil {
				irde.SetCreatedAt(wrapper.CreatedAt)
			}
		}
	} else {
		now := time.Now()
		wrapper = &SyncQueueItem[T]{
			Key:       key,
			Item:      item,
			Op:        OpInsert,
			CreatedAt: now,
			UpdatedAt: now,
			IsSynced:  false,
			IsDeleted: false,
		}
		if irde, ok := any(item).(types.IRowDate); ok {
			irde.SetCreatedAt(now)
			irde.SetUpdatedAt(now)
		}
	}

	if len(fn) > 0 {
		fn[0](wrapper)
	}

	data, err := json.Marshal(wrapper)
	if err != nil {
		return nil, fmt.Errorf("序列化失败: %w", err)
	}
	return data, nil
}

// Get 获取数据
func (p *PrefixedBadgerDB[T]) Get(key string) (*T, error) {
	if p.IsClosed() {
		return nil, fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	fullKey := p.prefix + key
	wrapper, err := p.getWrapper(fullKey)
	if err != nil {
		return nil, err
	}

	if wrapper.IsDeleted {
		return nil, badger.ErrKeyNotFound
	}

	return wrapper.Item, nil
}

// getWrapper 内部方法
func (p *PrefixedBadgerDB[T]) getWrapper(key string) (*SyncQueueItem[T], error) {
	var wrapper = new(SyncQueueItem[T])

	err := p.manager.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, wrapper)
		})
	})

	if err != nil {
		return nil, err
	}

	if wrapper.Item != nil {
		if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
			hook.NewModel()
		}
	}

	return wrapper, nil
}

// Delete 删除数据
func (p *PrefixedBadgerDB[T]) Delete(key string) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	fullKey := p.prefix + key

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	return p.delete(fullKey, needSync)
}

func (p *PrefixedBadgerDB[T]) DeleteByItem(item *T) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	return p.delete(key, needSync)
}

func (p *PrefixedBadgerDB[T]) DeleteByItemWithSync(item *T, needSync bool) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}
	if !needSync {
		return p.deleteLocalOnly(key)
	}

	return p.delete(key, needSync)
}

// ForceDeleteLocal 立即物理删除本地数据键与同步队列索引，不产生远端删除操作。
// 用于业务已决定丢弃本地事实（例如 SQLite 侧将同步删除）时，避免 pending 合并读复活记录。
func (p *PrefixedBadgerDB[T]) ForceDeleteLocal(item *T) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}
	unlock := p.lockSyncKeys([]string{key})
	defer unlock()
	wasPending := false
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		wasPending = false
		// 同步队列索引是 pending 的权威事实。不依赖数据 value 反序列化，
		// 否则损坏 value 被强制删除后会遗留错误的 pendingCountCache。
		if _, getErr := txn.Get([]byte(p.syncQueueKey(key))); getErr == nil {
			wasPending = true
		} else if getErr != badger.ErrKeyNotFound {
			return getErr
		}
		if delErr := txn.Delete([]byte(key)); delErr != nil && delErr != badger.ErrKeyNotFound {
			return delErr
		}
		if delErr := txn.Delete([]byte(p.syncQueueKey(key))); delErr != nil && delErr != badger.ErrKeyNotFound {
			return delErr
		}
		return nil
	})
	if err != nil {
		return err
	}
	if wasPending {
		p.incrementPendingCount(-1)
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) deleteLocalOnly(key string) error {
	if !p.syncDB {
		return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return txn.Delete([]byte(key))
		})
	}
	_, err := p.deleteLocalKeysWithDeferredSync([]string{key}, key, true)
	return err
}

func (p *PrefixedBadgerDB[T]) batchDelete(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		for _, key := range keys {
			if err := txn.Delete([]byte(key)); err != nil {
				return err
			}
		}
		return nil
	})
}

// delete 内部方法
func (p *PrefixedBadgerDB[T]) delete(key string, needSync bool) error {
	if !needSync {
		return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return txn.Delete([]byte(key))
		})
	}

	if !p.syncDB {
		return fmt.Errorf("未启用同步数据库功能，无法执行软删除")
	}

	softDeleted := false
	queueCreated := false
	sqKey := p.syncQueueKey(key)
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		softDeleted = false
		queueCreated = false
		item, err := txn.Get([]byte(key))
		if err != nil {
			if err == badger.ErrKeyNotFound {
				return nil
			}
			return err
		}

		var wrapper SyncQueueItem[T]
		err = item.Value(func(val []byte) error {
			return json.Unmarshal(val, &wrapper)
		})
		if err != nil {
			return err
		}

		if wrapper.IsDeleted {
			return nil
		}

		now := time.Now()
		wrapper.Op = OpDelete
		wrapper.IsDeleted = true
		wrapper.DeletedAt = now
		wrapper.UpdatedAt = now
		wrapper.IsSynced = false
		wrapper.HandedOff = false

		data, err := json.Marshal(&wrapper)
		if err != nil {
			return fmt.Errorf("序列化失败: %w", err)
		}

		softDeleted = true
		if err := txn.Set([]byte(key), data); err != nil {
			return err
		}
		queueCreated, err = p.ensureSyncQueueEntry(txn, key)
		if err != nil {
			return err
		}
		p.noteSyncQueueWrite(sqKey)
		return nil
	})
	if err == nil && softDeleted {
		p.noteSyncQueueWrite(sqKey)
		if queueCreated {
			p.incrementPendingCount(1)
		}
		p.triggerSync()
	}
	return err
}

func setHashCode(item any) {
	if item == nil {
		return
	}
	if rowCode, ok := item.(types.IRowCode); ok {
		hash := rowCode.GetHash()
		if hash == "" {
			logx.Errorf("IRowCode GetHash 返回空字符串，可能导致 key 生成失败")
		}
		rowCode.SetHashcode(hash)
	}
}
