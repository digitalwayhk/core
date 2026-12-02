// 本文件验证开启 WriteBehindFailure 且 SyncWrites=true 时，IsSyncAfterDelete 清理按有界事务批量提交且不误删并发新版本。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/stretchr/testify/require"
)

// TestSyncAfterDeleteUsesBoundedTransactions 验证 128 条终态待删记录在同步确认后仅触发有界本地删除事务，不再逐条刷盘。
func TestSyncAfterDeleteUsesBoundedTransactions(t *testing.T) {
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 128
	store.db.disposition.policy.ScanLimit = 128

	const total = 128
	probes := make([]*cleanupTestProbe, total)
	records := make([]*cleanupTestRecord, total)
	ctx := context.Background()
	for i := range total {
		probes[i] = &cleanupTestProbe{}
		records[i] = newCleanupTestRecord(t, fmt.Sprintf("sad-batch-%03d", i), 1, true, probes[i])
	}
	_, err := store.SaveBatch(ctx, records)
	require.NoError(t, err)

	res, err := store.ForceSyncBatch(ctx, total)
	require.NoError(t, err)
	require.Equal(t, total, res.Confirmed)
	require.Zero(t, store.Metrics().Pending)

	for _, r := range records {
		cleanupTestDeleted(t, store, r.Key)
	}
	for i, probe := range probes {
		require.Equal(t, int32(1), probe.calls.Load(), "第 %d 条 IsSyncAfterDelete 应只执行 1 次", i)
	}
	m := store.Metrics().Sync.MetadataLocal
	t.Logf("128条ForceSyncBatch清理后 MetadataLocal: Committed=%d Items=%d MaxItems=%d", m.Committed, m.Items, m.MaxItems)
	require.Equal(t, uint64(total), m.Items)
	require.LessOrEqual(t, m.Committed, uint64(36), "128 条端到端确认+清理事务应显著低于逐条 128 次删库")
}

// TestSyncAfterDeleteDirectQueueBatchCommitsIn64KeyChunks 验证 128 条排队清理候选项在 WriteBehindFailure + SyncWrites=true 下按 64 条每事务仅触发 2 次本地元数据事务。
func TestSyncAfterDeleteDirectQueueBatchCommitsIn64KeyChunks(t *testing.T) {
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 128
	store.db.disposition.policy.ScanLimit = 128

	const total = 128
	probes := make([]*cleanupTestProbe, total)
	candidates := make([]syncAfterDeleteCandidate[cleanupTestRecord], 0, total)
	for i := range total {
		probes[i] = &cleanupTestProbe{}
		item := newCleanupTestRecord(t, fmt.Sprintf("sad-direct-%03d", i), 1, true, probes[i])
		wrapperKey := store.db.generateKey(item)
		now := time.Now().UTC()
		wrapper := &SyncQueueItem[cleanupTestRecord]{
			Key:       wrapperKey,
			Item:      item,
			Op:        OpInsert,
			CreatedAt: now,
			UpdatedAt: now,
			IsSynced:  true,
			SyncedAt:  now,
		}
		require.NoError(t, store.db.manager.db.Update(func(txn *badger.Txn) error {
			raw, err := json.Marshal(wrapper)
			if err != nil {
				return err
			}
			return txn.Set([]byte(wrapperKey), raw)
		}))
		candidates = append(candidates, syncAfterDeleteCandidate[cleanupTestRecord]{
			Key:       wrapperKey,
			Item:      item,
			UpdatedAt: wrapper.UpdatedAt,
		})
	}

	before := store.Metrics().Sync.MetadataLocal
	store.db.scheduleSyncAfterDelete(candidates)
	for _, c := range candidates {
		cleanupTestDeleted(t, store, c.Item.Key)
	}
	after := store.Metrics().Sync.MetadataLocal
	deltaCommits := after.Committed - before.Committed
	deltaItems := after.Items - before.Items
	t.Logf("128条直接入队清理 deltaCommitted=%d deltaItems=%d MaxItems=%d", deltaCommits, deltaItems, after.MaxItems)
	require.Equal(t, uint64(total), deltaItems)
	require.LessOrEqual(t, deltaCommits, uint64(3), "128 条清理候选项必须合批提交为 <= 3 次本地事务")
	require.Equal(t, syncAfterDeleteTxnChunkSize, after.MaxItems)
}

// TestSyncAfterDeleteBatchSkipsConcurrentlyUpdatedKey 验证同批中有 key 在删除前被新版本覆盖时，只保留新版本并仍删除同批其余已完成记录。
func TestSyncAfterDeleteBatchSkipsConcurrentlyUpdatedKey(t *testing.T) {
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 64
	store.db.disposition.policy.ScanLimit = 64

	const total = 32
	ctx := context.Background()
	var updateOnce sync.Once
	var updatedErr atomic.Pointer[error]
	firstProbe := &cleanupTestProbe{
		hook: func(r *cleanupTestRecord) {
			updateOnce.Do(func() {
				next := newCleanupTestRecord(t, r.Key, 2, false, &cleanupTestProbe{})
				if err := store.Save(ctx, next); err != nil {
					updatedErr.Store(&err)
				}
			})
		},
	}

	records := make([]*cleanupTestRecord, total)
	records[0] = newCleanupTestRecord(t, "k-000", 1, true, firstProbe)
	for i := 1; i < total; i++ {
		records[i] = newCleanupTestRecord(t, fmt.Sprintf("k-%03d", i), 1, true, &cleanupTestProbe{})
	}
	_, err := store.SaveBatch(ctx, records)
	require.NoError(t, err)

	res, err := store.ForceSyncBatch(ctx, total)
	require.NoError(t, err)
	require.Equal(t, total, res.Confirmed)

	for i := 1; i < total; i++ {
		cleanupTestDeleted(t, store, records[i].Key)
	}
	require.Eventually(t, func() bool {
		return firstProbe.calls.Load() == 1
	}, 2*time.Second, time.Millisecond)
	if errPtr := updatedErr.Load(); errPtr != nil {
		require.NoError(t, *errPtr)
	}

	// k-000 的 Revision=2 绝不能被旧版本删除块误删，且应维持 1 条 pending 待下次同步。
	got, err := store.GetLocal(ctx, records[0].Key)
	require.NoError(t, err)
	require.Equal(t, 2, got.Revision)
	_, err = store.GetLocal(ctx, records[1].Key)
	require.ErrorIs(t, err, badger.ErrKeyNotFound)
	require.Equal(t, 1, store.Metrics().Pending)

	// 再次同步后 k-000 (DeleteAfter=false) 完成确认且依然保留本地副本。
	res2, err := store.ForceSyncBatch(ctx, total)
	require.NoError(t, err)
	require.Equal(t, 1, res2.Confirmed)
	gotAfter, err := store.GetLocal(ctx, records[0].Key)
	require.NoError(t, err)
	require.Equal(t, 2, gotAfter.Revision)
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		require.NoError(t, err)
	}
}

// TestRebuildDispositionSyncQueueSkipsConcurrentlyDeletedKey 验证 async syncAfterDelete 在分页扫表与回写索引间删key时，rebuildDispositionSyncQueue 不返回 ErrKeyNotFound。
func TestRebuildDispositionSyncQueueSkipsConcurrentlyDeletedKey(t *testing.T) {
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 16
	store.db.disposition.policy.ScanLimit = 16

	const total = 128
	records := make([]*cleanupTestRecord, total)
	ctx := context.Background()
	for i := range total {
		records[i] = newCleanupTestRecord(t, fmt.Sprintf("rebuild-race-%03d", i), 1, true, &cleanupTestProbe{})
	}
	_, err := store.SaveBatch(ctx, records)
	require.NoError(t, err)

	var syncErr atomic.Pointer[error]
	done := make(chan struct{})
	go func() {
		defer close(done)
		for store.Metrics().Pending > 0 {
			if _, e := store.ForceSyncBatch(ctx, 16); e != nil {
				syncErr.Store(&e)
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			if errPtr := syncErr.Load(); errPtr != nil {
				require.NoError(t, *errPtr)
			}
			for _, r := range records {
				cleanupTestDeleted(t, store, r.Key)
			}
			return
		default:
			_, e := store.db.rebuildDispositionSyncQueue()
			require.NoError(t, e)
		}
	}
}

// TestPlainStoreConcurrentBatchWritesAndSyncAfterDeleteNoConflict 验证未启用 disposition 时，
// 前台 DeleteBatch 与后台 syncAfterDelete/confirm 并发触发不会产生 BadgerDB ErrConflict。
func TestPlainStoreConcurrentBatchWritesAndSyncAfterDeleteNoConflict(t *testing.T) {
	cfg := testReliableConfig(t)
	cfg.Badger.AutoSync = true
	cfg.Badger.SyncBatchSize = 64
	cfg.Badger.SyncBatchDelay = time.Millisecond
	cfg.Badger.SyncFlushThreshold = 16
	cfg.Badger.SyncMaxCollectDelay = 2 * time.Millisecond
	store, _, err := NewReliableWriteStore[testFund](testReliableIdentity(), cfg)
	require.NoError(t, err)
	cleanupReliableStore(t, store)
	require.NoError(t, store.UseWriteBehind(confirmAllFundTarget{}))
	if store.db.disposition != nil {
		t.Fatal("expected plain store without disposition")
	}

	ctx := context.Background()
	for round := 0; round < 16; round++ {
		const batchSize = 128
		items := make([]*testFund, batchSize)
		for i := range batchSize {
			items[i] = newFund(fmt.Sprintf("plain-%02d-%03d", round, i), "HK", float64(round+1))
		}
		res, err := store.SaveBatch(ctx, items)
		require.NoError(t, err)
		require.Equal(t, batchSize, res.Committed)
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)
		delRes, err := store.DeleteBatch(ctx, items)
		require.NoError(t, err)
		require.Equal(t, batchSize, delRes.Committed)
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)
	}
}

func TestReliableWriteStoreOnSyncAfterDeleteCallbackAfterCommit(t *testing.T) {
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 32
	store.db.disposition.policy.ScanLimit = 32

	var mu sync.Mutex
	seen := make(map[string]int)
	var callbackCalls atomic.Int32
	store.SetOnSyncAfterDelete(func(items []*cleanupTestRecord) {
		callbackCalls.Add(1)
		mu.Lock()
		for _, item := range items {
			seen[item.Key]++
		}
		mu.Unlock()
		panic("test recover guard")
	})

	ctx := context.Background()
	const total = 8
	records := make([]*cleanupTestRecord, total)
	for i := 0; i < total; i++ {
		records[i] = newCleanupTestRecord(t, fmt.Sprintf("cb-%02d", i), 1, i%2 == 0, &cleanupTestProbe{})
	}
	_, err := store.SaveBatch(ctx, records)
	require.NoError(t, err)
	res, err := store.ForceSyncBatch(ctx, total)
	require.NoError(t, err)
	require.Equal(t, total, res.Confirmed)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == total/2
	}, 2*time.Second, time.Millisecond)

	// Verify only DeleteAfter=true items fired and callback executed after Badger deletion committed.
	mu.Lock()
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("cb-%02d", i)
		if i%2 == 0 {
			require.Equal(t, 1, seen[key], key)
			_, getErr := store.GetLocal(ctx, key)
			require.ErrorIs(t, getErr, badger.ErrKeyNotFound)
		} else {
			require.Zero(t, seen[key], key)
			got, getErr := store.GetLocal(ctx, key)
			require.NoError(t, getErr)
			require.NotNil(t, got)
		}
	}
	mu.Unlock()
	require.Greater(t, callbackCalls.Load(), int32(0))
}
