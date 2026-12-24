// 本文件验证 Plain 模式前后台同事务合并、连续缓冲编码、versionOnly 回退与磁盘上限缓存边界。
package nosql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/stretchr/testify/require"
)

// TestPlainConfirmCoalescingSameKeyOrderAndRollbackIsolation 验证：
// 1. 前台写入与尾随 plainConfirm 合并时，同键新写与删除 tombstone 不被旧确认误删或覆盖；
// 2. 前台存在非法项导致合并事务回滚时，合法确认仍按 FIFO 回退独立成功且不污染；
// 3. 高并发 Save + AutoSync 下 Close(ctx) 零死锁。
func TestPlainConfirmCoalescingSameKeyOrderAndRollbackIsolation(t *testing.T) {
	ctx := context.Background()
	store, _ := openOverheadStore(t, false, false)

	rec1 := newWriteOverheadRecord(1, "v1")
	rec2 := newWriteOverheadRecord(2, "v1")
	_, err := store.SaveBatch(ctx, []*writeOverheadRecord{rec1, rec2})
	require.NoError(t, err)

	key1 := store.db.generateKey(rec1)
	key2 := store.db.generateKey(rec2)
	w1, err := store.db.getWrapper(key1)
	require.NoError(t, err)
	w2, err := store.db.getWrapper(key2)
	require.NoError(t, err)

	// 场景 A：前台更新 rec1 + 删除 rec2，同事务合并确认旧快照 rec1/rec2 -> 两者都必须被 fgWritten 保护，旧确认跳过。
	var confirmSkipped atomic.Bool
	cmdA := &plainWriteBehindConfirmation{
		items: 2,
		apply: func(txn *badger.Txn, fgWritten map[string]struct{}) error {
			if fgWritten == nil {
				return errors.New("expected fgWritten map")
			}
			_, ok1 := fgWritten[key1]
			_, ok2 := fgWritten[key2]
			if ok1 && ok2 {
				confirmSkipped.Store(true)
			}
			for _, k := range []string{key1, key2} {
				if _, touched := fgWritten[k]; touched {
					continue
				}
				if e := txn.Delete([]byte(k)); e != nil {
					return e
				}
				if e := txn.Delete([]byte(store.db.syncQueueKey(k))); e != nil {
					return e
				}
			}
			return nil
		},
	}
	rec1Updated := newWriteOverheadRecord(1, "v2")
	_, err = store.db.applyWriteOperationsWithPlainConfirms([]WriteOperation[writeOverheadRecord]{
		{Type: WriteOperationSave, Item: rec1Updated},
		{Type: WriteOperationDelete, Item: rec2},
	}, []*plainWriteBehindConfirmation{cmdA}, false)
	require.NoError(t, err)
	require.True(t, confirmSkipped.Load())
	require.True(t, cmdA.done)
	require.NoError(t, cmdA.commitErr)

	got1, err := store.db.getWrapper(key1)
	require.NoError(t, err)
	require.Equal(t, "v2", got1.Item.ExtraPadding)
	require.False(t, got1.IsSynced)
	require.True(t, got1.UpdatedAt.After(w1.UpdatedAt) || got1.UpdatedAt.Equal(w1.UpdatedAt))

	got2, err := store.db.getWrapper(key2)
	require.NoError(t, err)
	require.True(t, got2.IsDeleted)
	require.False(t, got2.IsSynced)
	require.True(t, got2.UpdatedAt.After(w2.UpdatedAt) || got2.UpdatedAt.Equal(w2.UpdatedAt))

	// 场景 B：前台批尾随 nil 项失败时，BatchCommitter 必须回滚合并事务并按 FIFO 独立完成合法确认。
	rec3 := newWriteOverheadRecord(3, "ok")
	require.NoError(t, store.Save(ctx, rec3))
	key3 := store.db.generateKey(rec3)
	var cmdBApplied atomic.Int32
	cmdB := &plainWriteBehindConfirmation{
		items: 1,
		apply: func(txn *badger.Txn, fgWritten map[string]struct{}) error {
			cmdBApplied.Add(1)
			if _, touched := fgWritten[key3]; touched {
				return errors.New("unexpected touch")
			}
			if e := txn.Delete([]byte(key3)); e != nil {
				return e
			}
			return txn.Delete([]byte(store.db.syncQueueKey(key3)))
		},
	}
	res, err := store.db.applyWriteOperationsWithPlainConfirms([]WriteOperation[writeOverheadRecord]{
		{Type: WriteOperationSave, Item: newWriteOverheadRecord(4, "valid")},
		{Type: WriteOperationSave, Item: nil},
	}, []*plainWriteBehindConfirmation{cmdB}, true)
	require.ErrorIs(t, err, ErrInvalidWriteOperation)
	require.Zero(t, res.Committed)
	// 回退独立提交 cmdB 必须成功删除 rec3，而 rec4 未被写入。
	store.db.runPlainConfirmsDirect([]*plainWriteBehindConfirmation{cmdB})
	require.True(t, cmdB.done)
	require.NoError(t, cmdB.commitErr)
	_, err = store.db.getWrapper(key3)
	require.ErrorIs(t, err, badger.ErrKeyNotFound)
	_, err = store.db.getWrapper(store.db.generateKey(newWriteOverheadRecord(4, "valid")))
	require.ErrorIs(t, err, badger.ErrKeyNotFound)
	require.Equal(t, int32(2), cmdBApplied.Load(), "合并回滚前与独立回退各执行一次")

	// 场景 C：高并发 Save + AutoSync 下 Close 必须零死锁且无竞态。
	autoStore, _ := openOverheadStore(t, true, false)
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				rec := newWriteOverheadRecord(uint64(id*100+i+1), "close-test")
				_ = autoStore.Save(ctx, rec)
			}
		}(g)
	}
	wg.Wait()
	closeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = autoStore.Close(closeCtx)
}

// TestMarshalSlabMatchesCoreJSONByteForByte 验证连续缓冲单/并行编码与 corejson.Marshal 逐字节一致。
func TestMarshalSlabMatchesCoreJSONByteForByte(t *testing.T) {
	items := make([]*SyncQueueItem[writeOverheadRecord], 64)
	baseTime := time.Date(2026, 12, 24, 15, 0, 0, 123456789, time.UTC)
	for i := range items {
		rec := newWriteOverheadRecord(uint64(i+1), fmt.Sprintf("special-<>&\"'-\n\t-中文-%d", i))
		items[i] = &SyncQueueItem[writeOverheadRecord]{
			Key:       rec.GetLocalKey(),
			Item:      rec,
			Op:        OpInsert,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Millisecond),
			UpdatedAt: baseTime.Add(time.Duration(i) * time.Millisecond),
			IsSynced:  false,
			IsDeleted: false,
		}
	}
	for _, count := range []int{1, 16, 32, 64} {
		encoded, err := marshalBatchParallel(items[:count])
		require.NoError(t, err)
		require.Len(t, encoded, count)
		for i := range count {
			want, mErr := corejson.Marshal(items[i])
			require.NoError(t, mErr)
			require.True(t, bytes.Equal(want, encoded[i]), "count=%d idx=%d\nwant=%s\ngot=%s", count, i, want, encoded[i])
		}
	}
}

type conditionalDeleteRecord struct {
	*entity.Model
	Key         string `json:"key"`
	DeleteAfter bool   `json:"delete_after"`
	Payload     string `json:"payload"`
}

// NewModel 初始化模型。
func (r *conditionalDeleteRecord) NewModel() {
	if r.Model == nil {
		r.Model = entity.NewModel()
	}
}

// GetLocalKey 返回本地键。
func (r *conditionalDeleteRecord) GetLocalKey() string { return r.Key }

// IsSyncAfterDelete 运行时按字段决定是否删除，覆盖 versionOnly 证明在返回 false 时的安全回退。
func (r *conditionalDeleteRecord) IsSyncAfterDelete() bool { return r.DeleteAfter }

type confirmConditionalTarget struct{}

func (confirmConditionalTarget) SyncBatch(_ context.Context, items []*SyncQueueItem[conditionalDeleteRecord]) (*WriteBehindResult, error) {
	keys := make([]string, len(items))
	for i, it := range items {
		keys[i] = it.Key
	}
	return &WriteBehindResult{ConfirmedKeys: keys}, nil
}

// TestSyncWorkerVersionOnlyProofFallback 验证实现 ISyncAfterDelete 但运行时返回 false 时仍安全回退完整确认并保留数据。
func TestSyncWorkerVersionOnlyProofFallback(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	cfg := productionAlignedReliableConfig(base, false, false)
	store, _, err := NewReliableWriteStore[conditionalDeleteRecord](
		ServiceIdentity{ServiceName: "trades", DataCenterID: 1, MachineID: 2},
		cfg,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = store.Close(ctx)
		_ = CloseSharedManager(store.config.BasePath)
	})
	require.NoError(t, store.UseWriteBehind(confirmConditionalTarget{}))

	keep := &conditionalDeleteRecord{Model: entity.NewModel(), Key: "keep-1", DeleteAfter: false, Payload: "stay"}
	drop := &conditionalDeleteRecord{Model: entity.NewModel(), Key: "drop-1", DeleteAfter: true, Payload: "gone"}
	_, err = store.SaveBatch(ctx, []*conditionalDeleteRecord{keep, drop})
	require.NoError(t, err)

	res, err := store.ForceSyncAll(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, res.Confirmed)
	require.Zero(t, store.Metrics().Pending)

	gotKeep, err := store.GetLocal(ctx, "keep-1")
	require.NoError(t, err)
	require.Equal(t, "stay", gotKeep.Payload)
	wKeep, err := store.db.getWrapper(store.db.generateKey(keep))
	require.NoError(t, err)
	require.True(t, wKeep.IsSynced)

	_, err = store.GetLocal(ctx, "drop-1")
	require.ErrorIs(t, err, badger.ErrKeyNotFound)

	// 验证重复 ConfirmedKeys 仅扣减 1 次 pendingCount，且 getUnsyncedBatch（sqVerified=false）缺失 sqKey 时不扣减。
	extra1 := &conditionalDeleteRecord{Model: entity.NewModel(), Key: "dup-1", DeleteAfter: true, Payload: "dup"}
	extra2 := &conditionalDeleteRecord{Model: entity.NewModel(), Key: "no-sq-1", DeleteAfter: true, Payload: "keep-count"}
	_, err = store.SaveBatch(ctx, []*conditionalDeleteRecord{extra1, extra2})
	require.NoError(t, err)
	require.Equal(t, 2, store.Metrics().Pending)

	rows, err := store.db.getUnsyncedBatch(8)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.False(t, r.readProof.sqVerified, "getUnsyncedBatch 不应标记 sqVerified")
	}
	dupKey := store.db.generateKey(extra1)
	noSQKey := store.db.generateKey(extra2)
	require.NoError(t, store.db.manager.db.Update(func(txn *badger.Txn) error {
		return txn.Delete([]byte(store.db.syncQueueKey(noSQKey)))
	}))
	snapTimes := make(map[string]time.Time, len(rows))
	proofs := make(map[string]*syncQueueReadProof, len(rows))
	for _, r := range rows {
		snapTimes[r.Key] = r.UpdatedAt
		proofs[r.Key] = r.readProof
	}
	_, removed, _, err := store.db.batchConfirmSyncedStatusWithDirectDeleteCursor(
		[]string{dupKey, dupKey, noSQKey},
		snapTimes,
		map[string]*conditionalDeleteRecord{dupKey: extra1, noSQKey: extra2},
		nil,
		proofs,
	)
	require.NoError(t, err)
	require.Equal(t, 1, removed, "重复键与缺失 sqKey 不得重复或额外扣减 pendingCount")
}

// TestWriteAdmissionDiskCacheRespectsHardLimit 验证磁盘上限缓存对小阈值与逼近 80% 阈值实时绕过 50ms 缓存。
func TestWriteAdmissionDiskCacheRespectsHardLimit(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	cfg := productionAlignedReliableConfig(base, false, false)
	// 小阈值（<16MiB）必须每次实时直查 StorageSize()，不得返回过期缓存值。
	cfg.Admission.HardDiskBytes = 1024
	store, _, err := NewReliableWriteStore[writeOverheadRecord](
		ServiceIdentity{ServiceName: "trades", DataCenterID: 1, MachineID: 3},
		cfg,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = store.Close(ctx)
		_ = CloseSharedManager(store.config.BasePath)
	})
	require.NoError(t, store.UseWriteBehind(&fastConfirmOverheadTarget{}))

	// 预置一个高于硬限的假缓存值，再传入实时为 0 的数据库：小阈值必须绕过缓存并放行真实读取。
	now := time.Now().UnixNano()
	store.cachedDiskBytes.Store(4096)
	store.cachedDiskAtNano.Store(now)
	gotSmall := store.admissionDiskBytes(now + int64(time.Millisecond))
	require.Equal(t, int64(0), gotSmall, "小阈值 HardDiskBytes 必须绕过 50ms 缓存并返回实时 StorageSize")
	require.NoError(t, store.Save(ctx, newWriteOverheadRecord(1, "small-ok")))

	// 验证正常大阈值在 <80% 且 50ms 内命中缓存，一旦达到 >=80% 则立即绕过缓存实时刷新。
	bigBase := t.TempDir()
	bigCfg := productionAlignedReliableConfig(bigBase, false, false)
	bigCfg.Admission.HardDiskBytes = 20 << 20
	bigStore, _, err := NewReliableWriteStore[writeOverheadRecord](
		ServiceIdentity{ServiceName: "trades", DataCenterID: 1, MachineID: 4},
		bigCfg,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = bigStore.Close(ctx)
		_ = CloseSharedManager(bigStore.config.BasePath)
	})
	now = time.Now().UnixNano()
	bigStore.cachedDiskBytes.Store(10 << 20) // 50% < 80%
	bigStore.cachedDiskAtNano.Store(now)
	require.Equal(t, int64(10<<20), bigStore.admissionDiskBytes(now+int64(time.Millisecond)), "50ms 内且 <80% 应命中缓存")

	bigStore.cachedDiskBytes.Store(17 << 20) // 85% >= 80%
	got := bigStore.admissionDiskBytes(now + int64(time.Millisecond))
	require.Less(t, got, int64(17<<20), "达到 80% 硬限阈值时必须忽略 50ms 缓存并返回实时 StorageSize")
}
