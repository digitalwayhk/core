// 本文件验证 P0-C 四项外科修复（C1–C4）的行为等价性、零幽灵 tombstone、块大小与微基准。
package nosql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/stretchr/testify/require"
)

func TestC1_DispositionInlineSyncAfterDeleteZeroSadQueue(t *testing.T) {
	ctx := context.Background()
	store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
	store.db.manager.config.SyncBatchSize = 128
	store.db.disposition.policy.ScanLimit = 128

	var callbackMu sync.Mutex
	callbackSeen := make(map[string]int)
	var callbackErr atomic.Pointer[error]
	store.SetOnSyncAfterDelete(func(items []*cleanupTestRecord) {
		for _, item := range items {
			if _, err := store.GetLocal(ctx, item.Key); !errors.Is(err, badger.ErrKeyNotFound) {
				e := fmt.Errorf("OnSyncAfterDelete 回调时 %s 仍可见: %v", item.Key, err)
				callbackErr.Store(&e)
			}
			callbackMu.Lock()
			callbackSeen[item.Key]++
			callbackMu.Unlock()
		}
	})

	var observedConfirmed atomic.Int64
	store.db.disposition.confirmationObserver = func(rows []*SyncQueueItem[cleanupTestRecord]) {
		observedConfirmed.Add(int64(len(rows)))
	}

	const delCount = 64
	const keepCount = 16
	const tombCount = 8

	delProbes := make([]*cleanupTestProbe, delCount)
	delRecords := make([]*cleanupTestRecord, delCount)
	for i := range delCount {
		delProbes[i] = &cleanupTestProbe{}
		delRecords[i] = newCleanupTestRecord(t, fmt.Sprintf("c1-del-%03d", i), 1, true, delProbes[i])
	}
	keepProbes := make([]*cleanupTestProbe, keepCount)
	keepRecords := make([]*cleanupTestRecord, keepCount)
	for i := range keepCount {
		keepProbes[i] = &cleanupTestProbe{}
		keepRecords[i] = newCleanupTestRecord(t, fmt.Sprintf("c1-keep-%03d", i), 1, false, keepProbes[i])
	}
	tombProbes := make([]*cleanupTestProbe, tombCount)
	tombRecords := make([]*cleanupTestRecord, tombCount)
	for i := range tombCount {
		tombProbes[i] = &cleanupTestProbe{}
		tombRecords[i] = newCleanupTestRecord(t, fmt.Sprintf("c1-tomb-%03d", i), 1, true, tombProbes[i])
	}
	panicProbe := &cleanupTestProbe{
		hook: func(*cleanupTestRecord) {
			panic("c1 simulated IsSyncAfterDelete panic")
		},
	}
	panicRecord := newCleanupTestRecord(t, "c1-panic", 1, true, panicProbe)

	_, err := store.SaveBatch(ctx, delRecords)
	require.NoError(t, err)
	_, err = store.SaveBatch(ctx, keepRecords)
	require.NoError(t, err)
	_, err = store.SaveBatch(ctx, tombRecords)
	require.NoError(t, err)
	_, err = store.DeleteBatch(ctx, tombRecords)
	require.NoError(t, err)
	require.NoError(t, store.Save(ctx, panicRecord))

	res, err := store.ForceSyncBatch(ctx, 128)
	require.NoError(t, err)
	expectedTotal := delCount + keepCount + tombCount + 1
	require.Equal(t, expectedTotal, res.Confirmed)
	require.Zero(t, store.Metrics().Pending)
	require.Equal(t, int64(expectedTotal), observedConfirmed.Load())

	// 立即断言（不等待异步 25ms coalesce）：sadQueue 必须为 0，且 DeleteAfter=true 当场不可见。
	require.Zero(t, store.db.getSyncAfterDeleteQueueLength(), "disposition 正常路径应内联删键且 sadQueue 保持 0")

	if errPtr := callbackErr.Load(); errPtr != nil {
		require.NoError(t, *errPtr)
	}
	callbackMu.Lock()
	require.Len(t, callbackSeen, delCount, "OnSyncAfterDelete 应恰好收到 64 条内联删键项")
	for _, r := range delRecords {
		require.Equal(t, 1, callbackSeen[r.Key], "key=%s", r.Key)
	}
	callbackMu.Unlock()

	for i, r := range delRecords {
		_, err := store.GetLocal(ctx, r.Key)
		require.ErrorIs(t, err, badger.ErrKeyNotFound, "DeleteAfter=true 应在确认返回时立即删除: %s", r.Key)
		require.Equal(t, int32(1), delProbes[i].calls.Load())
	}
	for i, r := range keepRecords {
		got, err := store.GetLocal(ctx, r.Key)
		require.NoError(t, err)
		require.Equal(t, 1, got.Revision)
		w, err := store.db.getWrapper(store.db.generateKey(r))
		require.NoError(t, err)
		require.True(t, w.IsSynced)
		require.Equal(t, int32(1), keepProbes[i].calls.Load())
	}
	for _, r := range tombRecords {
		w, err := store.db.getWrapper(store.db.generateKey(r))
		require.NoError(t, err)
		require.True(t, w.IsDeleted, "tombstone 不得被内联删键移除")
		require.True(t, w.IsSynced)
	}
	gotPanic, err := store.GetLocal(ctx, panicRecord.Key)
	require.NoError(t, err)
	require.Equal(t, 1, gotPanic.Revision)
	panicWrapper, err := store.db.getWrapper(store.db.generateKey(panicRecord))
	require.NoError(t, err)
	require.True(t, panicWrapper.IsSynced)
	require.Equal(t, int32(1), panicProbe.calls.Load())

	base := store.config.BasePath
	require.NoError(t, store.Close(ctx))
	require.NoError(t, CloseSharedManager(base))
	reopened := openCleanupTestStore(t, base, false, true, &cleanupTestTarget{})
	require.Zero(t, reopened.Metrics().Pending)
	res2, err := reopened.ForceSyncBatch(ctx, 128)
	require.NoError(t, err)
	require.Zero(t, res2.Confirmed)
}

func TestC2_ConfirmationAndCompactionAntiConvoyBlock8AndTooBigSplitAndCursorNoRescan(t *testing.T) {
	ctx := context.Background()

	t.Run("ConfirmationAntiConvoyBlock8", func(t *testing.T) {
		store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
		store.db.manager.config.SyncBatchSize = 128
		store.db.disposition.policy.ScanLimit = 128

		require.Equal(t, 8, store.db.localConfirmationLimit, "facade 确认量子须保持 8 项反护航")
		require.Equal(t, 32, dispositionConfirmationMaxItems, "非 facade 路径确认上限须保持 32 项")
		require.Equal(t, 32, compactTerminalBlockSize, "终态历史回收量子须提升至 32 项")

		records := make([]*cleanupTestRecord, 128)
		for i := range records {
			records[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-cfm-%03d", i), 1, true, &cleanupTestProbe{})
		}
		_, err := store.SaveBatch(ctx, records)
		require.NoError(t, err)

		beforeVer := store.db.manager.db.MaxVersion()
		res, err := store.ForceSyncBatch(ctx, 128)
		require.NoError(t, err)
		require.Equal(t, 128, res.Confirmed)
		require.Zero(t, store.Metrics().Pending)

		cfm := store.Metrics().Sync.ConfirmationLocal
		require.Equal(t, uint64(16), cfm.Committed, "128 条确认应按 8 项反护航小块拆为 16 事务")
		require.Equal(t, 8, cfm.MaxItems, "单事务不得出现 64 项护航墙")
		require.Equal(t, uint64(17), store.db.manager.db.MaxVersion()-beforeVer, "1 次选批 + 16 次确认")
	})

	t.Run("CompactionAntiConvoyBlock8AndTooBigSplit", func(t *testing.T) {
		store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
		store.db.manager.config.SyncBatchSize = 128
		store.db.disposition.policy.ScanLimit = 128

		records := make([]*cleanupTestRecord, 128)
		for i := range records {
			records[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-gc-%03d", i), 1, false, &cleanupTestProbe{})
		}
		_, err := store.SaveBatch(ctx, records)
		require.NoError(t, err)
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)
		expireTerminalTestRecords(t, store)

		beforeVer := store.db.manager.db.MaxVersion()
		res, err := store.CompactWriteBehindHistory(ctx, 128)
		require.NoError(t, err)
		require.Equal(t, 128, res.Removed)
		require.Equal(t, uint64(4), store.db.manager.db.MaxVersion()-beforeVer, "128 条过期终态应按 32 项块 4 事务回收")

		// 构造真实 Badger ErrTxnTooBig（MemTableSize=1MiB），验证 32 项块通过后继重写触发二分隔离后仍完整回收。
		bigBase := t.TempDir()
		cfg := DefaultProductionConfig(bigBase)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.MemTableSize = 1 << 20
		cfg.SyncBatchSize = 32
		const bigCount = 32
		cfg.WriteBehindFailure = &WriteBehindFailurePolicy{
			StoreID:            "c2-toobig",
			MaxAttempts:        3,
			MinRetryInterval:   time.Millisecond,
			MaxRetryInterval:   10 * time.Millisecond,
			HandlerMaxAttempts: 2,
			HandlerTimeout:     time.Second,
			HandlerWorkers:     bigCount,
			ScanLimit:          64,
		}
		bigTarget := &cleanupTestTarget{
			sync: func(_ context.Context, _ []*SyncQueueItem[cleanupTestRecord]) (*WriteBehindResult, error) {
				return nil, errors.New("simulated pause for successor ref")
			},
		}
		bigStore, _, err := NewReliableWriteStore[cleanupTestRecord](
			ServiceIdentity{ServiceName: "c2-toobig", DataCenterID: 1, MachineID: 1},
			ReliableWriteStoreConfig{BasePath: bigBase, Badger: cfg, CloseTimeout: time.Second},
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = bigStore.Close(ctx)
			_ = CloseSharedManager(bigBase)
		})
		require.NoError(t, bigStore.UseWriteBehindWithFailureHandler(bigTarget, bigTarget))

		bigRecsV1 := make([]*cleanupTestRecord, bigCount)
		for i := range bigRecsV1 {
			bigRecsV1[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-big-%03d", i), 1, false, &cleanupTestProbe{})
		}
		_, err = bigStore.SaveBatch(ctx, bigRecsV1)
		require.NoError(t, err)
		_, err = bigStore.ForceSyncBatch(ctx, bigCount)
		require.ErrorContains(t, err, "simulated pause for successor ref")
		require.Eventually(t, func() bool {
			m, e := bigStore.WriteBehindDispositionMetrics()
			return e == nil && m.Paused == bigCount
		}, 5*time.Second, 5*time.Millisecond)

		// 写入同 key rev=2，真实建立 r2.PreviousID == r1.ID 与 ref:r1.ID:r2.ID。
		bigRecsV2 := make([]*cleanupTestRecord, bigCount)
		for i := range bigRecsV2 {
			bigRecsV2[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-big-%03d", i), 2, false, &cleanupTestProbe{})
		}
		_, err = bigStore.SaveBatch(ctx, bigRecsV2)
		require.NoError(t, err)

		allRecs, _, err := bigStore.ListWriteBehindFailures("", 100)
		require.NoError(t, err)
		require.Len(t, allRecs, bigCount*2)

		var rev1IDs []string
		for _, r := range allRecs {
			if r.State == WriteBehindPaused {
				d := cleanupTestDecision(r, WriteBehindConfirm)
				d.Outcome = WriteBehindCommitted
				require.NoError(t, bigStore.ApplyWriteBehindDecision(ctx, d))
				rev1IDs = append(rev1IDs, r.ID)
			}
		}
		require.Len(t, rev1IDs, bigCount)

		// 给 rev=2 注入 ~32KB ErrorMessage，并过期 rev=1 终态；单块 32 项重写 32 条后继 rev=2（~1MB）必超 1MiB MemTable 的 MaxBatchSize（~157KB）。
		longMsg := strings.Repeat("e", 32000)
		allRecs, _, err = bigStore.ListWriteBehindFailures("", 100)
		require.NoError(t, err)
		for _, r := range allRecs {
			if r.PreviousID != "" {
				r.ErrorMessage = longMsg
				require.NoError(t, bigStore.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
					return dispositionWrite(txn, bigStore.db.dispositionPrefix()+"r:"+r.ID, &r)
				}))
				continue
			}
			prevKey := bigStore.db.terminalHistoryKey(&r)
			r.TerminalAt = time.Unix(1, 0).UTC()
			r.HistoryAt = r.TerminalAt.Add(terminalMetadataGrace)
			require.NoError(t, bigStore.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				if e := txn.Delete([]byte(prevKey)); e != nil {
					return e
				}
				if e := dispositionWrite(txn, bigStore.db.dispositionPrefix()+"r:"+r.ID, &r); e != nil {
					return e
				}
				return txn.Set([]byte(bigStore.db.terminalHistoryKey(&r)), []byte(r.ID))
			}))
		}
		beforeTooBig := bigStore.Metrics().Sync.MetadataLocal.TooBig
		compactRes, err := bigStore.CompactWriteBehindHistory(ctx, bigCount)
		require.NoError(t, err)
		require.Equal(t, bigCount, compactRes.Removed)
		afterTooBig := bigStore.Metrics().Sync.MetadataLocal.TooBig
		t.Logf("ErrTxnTooBig split verified: maxBatch=%d beforeTooBig=%d afterTooBig=%d removed=%d",
			bigStore.db.manager.db.MaxBatchSize(), beforeTooBig, afterTooBig, compactRes.Removed)
		require.Greater(t, afterTooBig, beforeTooBig, "必须真实触发 ErrTxnTooBig 并通过二分隔离完成回收")
		left, _, err := bigStore.ListWriteBehindFailures("", 100)
		require.NoError(t, err)
		require.Len(t, left, bigCount)
		for _, r := range left {
			require.Empty(t, r.PreviousID, "后继 rev=2 的 PreviousID 应被原子断开")
		}
	})

	t.Run("CompactionCursorSkipsDeletedTombstonesAndHandlesEarlierWrite", func(t *testing.T) {
		store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
		store.db.manager.config.SyncBatchSize = 128
		store.db.disposition.policy.ScanLimit = 128

		for batch := range 2 {
			records := make([]*cleanupTestRecord, 128)
			for i := range records {
				records[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-cur-%d-%03d", batch, i), 1, false, &cleanupTestProbe{})
			}
			_, err := store.SaveBatch(ctx, records)
			require.NoError(t, err)
		}
		_, err := store.ForceSyncAll(ctx)
		require.NoError(t, err)
		expireTerminalTestRecords(t, store)

		r1, err := store.CompactWriteBehindHistory(ctx, 128)
		require.NoError(t, err)
		require.Equal(t, 128, r1.Removed)

		// 在首页已推进游标后写入一条更早时间戳的到期终态记录，验证游标回退不漏扫。
		early := newCleanupTestRecord(t, "c2-early", 1, false, &cleanupTestProbe{})
		require.NoError(t, store.Save(ctx, early))
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)
		earlyRec := currentCleanupRecord(t, store, "c2-early")
		oldKey := store.db.terminalHistoryKey(&earlyRec)
		earlyRec.TerminalAt = time.UnixMilli(500).UTC()
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.deferTerminalHistory(txn, oldKey, &earlyRec, earlyRec.TerminalAt)
		}))

		compactTerminalTestCycle(t, store, 128)
		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			for _, suffix := range []string{"r:", "b:", "key:", "ref:", "member:", "gc:", "q:", "g:"} {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				opts.Prefix = []byte(store.db.dispositionPrefix() + suffix)
				it := txn.NewIterator(opts)
				it.Seek(opts.Prefix)
				valid := it.ValidForPrefix(opts.Prefix)
				it.Close()
				require.False(t, valid, "最终不应残留 %s", suffix)
			}
			return nil
		}))
	})
}

func currentCleanupRecord(t *testing.T, store *ReliableWriteStore[cleanupTestRecord], key string) WriteBehindFailureRecord[cleanupTestRecord] {
	t.Helper()
	var r WriteBehindFailureRecord[cleanupTestRecord]
	require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
		var id string
		if err := dispositionRead(txn, store.db.dispositionPrefix()+"key:"+dispositionHash(store.db.prefix+key), &id); err != nil {
			return err
		}
		return dispositionRead(txn, store.db.dispositionPrefix()+"r:"+id, &r)
	}))
	return r
}

func TestC3_SingleIteratorEquivalenceAndNoGhostTargetTombstones(t *testing.T) {
	ctx := context.Background()

	t.Run("DeleteEmptyGroupsMultiGroupEquivalence", func(t *testing.T) {
		store := groupOperationsStore(t, t.TempDir(), false)
		base := store.db.dispositionPrefix()
		groups := make(map[string]struct{}, 64)
		evenGroups := make([]string, 0, 32)
		oddGroups := make([]string, 0, 32)

		require.NoError(t, store.db.manager.db.Update(func(txn *badger.Txn) error {
			for i := range 64 {
				g := dispositionHash(fmt.Sprintf("c3-group-%02d", i))
				groups[g] = struct{}{}
				if err := txn.Set([]byte(base+"g:"+g), nil); err != nil {
					return err
				}
				if i%2 == 0 {
					evenGroups = append(evenGroups, g)
					tombKey := []byte(dispositionQueueKeyWithGroup(base, g, uint64(i+1), "gone"))
					if err := txn.Set(tombKey, []byte(`"gone"`)); err != nil {
						return err
					}
					if err := txn.Delete(tombKey); err != nil {
						return err
					}
				} else {
					oddGroups = append(oddGroups, g)
					liveKey := []byte(dispositionQueueKeyWithGroup(base, g, uint64(i+1), "live"))
					if err := txn.Set(liveKey, []byte(`"live"`)); err != nil {
						return err
					}
				}
			}
			return nil
		}))

		var observed []string
		store.db.disposition.groupCheckObserver = func(_ *badger.Txn, opts badger.IteratorOptions) {
			require.False(t, opts.PrefetchValues)
			observed = append(observed, string(opts.Prefix))
		}
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.deleteEmptyDispositionGroups(txn, groups)
		}))
		require.Len(t, observed, 64)

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			for _, g := range evenGroups {
				_, err := txn.Get([]byte(base + "g:" + g))
				require.ErrorIs(t, err, badger.ErrKeyNotFound, "空组 g: 应已删除: %s", g)
			}
			for _, g := range oddGroups {
				_, err := txn.Get([]byte(base + "g:" + g))
				require.NoError(t, err, "非空组 g: 应保留: %s", g)
			}
			return nil
		}))
	})

	t.Run("DeleteEmptyGroupsWithHeavyTombstonesEquivalence", func(t *testing.T) {
		target := &cleanupTestTarget{}
		store := openCleanupTestStore(t, t.TempDir(), false, true, target)
		base := store.db.dispositionPrefix()
		groups := make(map[string]struct{}, 64)
		var emptyGroups []string
		var liveGroups []string

		require.NoError(t, store.db.manager.db.Update(func(txn *badger.Txn) error {
			for i := range 64 {
				g := dispositionHash(fmt.Sprintf("c3-heavy-group-%02d", i))
				groups[g] = struct{}{}
				if err := txn.Set([]byte(base+"g:"+g), nil); err != nil {
					return err
				}
				for j := range 50 {
					tombKey := []byte(dispositionQueueKeyWithGroup(base, g, uint64(i*100+j+1), fmt.Sprintf("gone-%02d", j)))
					if err := txn.Set(tombKey, []byte(`"gone"`)); err != nil {
						return err
					}
					if err := txn.Delete(tombKey); err != nil {
						return err
					}
				}
				if i%2 == 0 {
					emptyGroups = append(emptyGroups, g)
				} else {
					liveGroups = append(liveGroups, g)
					liveKey := []byte(dispositionQueueKeyWithGroup(base, g, uint64(i*100+99), "live"))
					if err := txn.Set(liveKey, []byte(`"live"`)); err != nil {
						return err
					}
				}
			}
			return nil
		}))

		var observed []string
		store.db.disposition.groupCheckObserver = func(_ *badger.Txn, opts badger.IteratorOptions) {
			require.False(t, opts.PrefetchValues)
			observed = append(observed, string(opts.Prefix))
		}
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.deleteEmptyDispositionGroups(txn, groups)
		}))
		require.Len(t, observed, 64)

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			for _, g := range emptyGroups {
				_, err := txn.Get([]byte(base + "g:" + g))
				require.ErrorIs(t, err, badger.ErrKeyNotFound, "重 tombstone 下空组 g: 应已删除: %s", g)
			}
			for _, g := range liveGroups {
				_, err := txn.Get([]byte(base + "g:" + g))
				require.NoError(t, err, "重 tombstone 下非空组 g: 应保留: %s", g)
			}
			return nil
		}))
	})

	t.Run("SelectDispositionRoundMultiGroupEquivalence", func(t *testing.T) {
		store := newSelectionStore(t, t.TempDir(), &selectionLoadTarget{})
		db := store.db
		base := db.dispositionPrefix()

		readyGroups := make(map[string]bool)
		unknownGroups := make(map[string]bool)
		for i := range 56 {
			rec := selectionRecord(fmt.Sprintf("k-%02d", i), i)
			require.NoError(t, store.Save(ctx, rec))
			gHash := dispositionHash(fmt.Sprintf("group:%d", i))
			switch {
			case i < 16:
				readyGroups[gHash] = true
			case i < 32:
				// Paused
				var r WriteBehindFailureRecord[selectionLoadRecord]
				require.NoError(t, db.manager.db.View(func(txn *badger.Txn) error {
					var id string
					if e := dispositionRead(txn, base+"key:"+dispositionHash(db.prefix+rec.Key), &id); e != nil {
						return e
					}
					return dispositionRead(txn, base+"r:"+id, &r)
				}))
				r.State = WriteBehindPaused
				require.NoError(t, db.updateWriteBehindTransaction(func(txn *badger.Txn) error { return db.saveDisposition(txn, &r) }))
			case i < 48:
				// Unknown
				unknownGroups[gHash] = true
				var r WriteBehindFailureRecord[selectionLoadRecord]
				require.NoError(t, db.manager.db.View(func(txn *badger.Txn) error {
					var id string
					if e := dispositionRead(txn, base+"key:"+dispositionHash(db.prefix+rec.Key), &id); e != nil {
						return e
					}
					return dispositionRead(txn, base+"r:"+id, &r)
				}))
				r.State = WriteBehindUnknown
				require.NoError(t, db.updateWriteBehindTransaction(func(txn *badger.Txn) error { return db.saveDisposition(txn, &r) }))
			default:
				// Active target group (skipped)
				db.disposition.activeGroups.Store(gHash, false)
			}
		}
		// 8 个空 g: 标记（无 q:）
		require.NoError(t, db.manager.db.Update(func(txn *badger.Txn) error {
			for i := 56; i < 64; i++ {
				g := dispositionHash(fmt.Sprintf("group:%d", i))
				if err := txn.Set([]byte(base+"g:"+g), nil); err != nil {
					return err
				}
			}
			return nil
		}))

		var queueObs int
		db.disposition.selectionObserver = func(kind string, opts badger.IteratorOptions, _, _ time.Duration) {
			require.False(t, opts.PrefetchValues)
			if kind == "queue" {
				queueObs++
				require.True(t, strings.HasPrefix(string(opts.Prefix), base+"q:"))
				require.Len(t, opts.Prefix, len(base+"q:")+65)
			}
		}

		selected, notify, err := db.selectDispositionRound(64)
		require.NoError(t, err)
		require.Len(t, selected, 16)
		require.Len(t, notify, 16)
		require.Equal(t, 56, queueObs, "8 个 active target 组跳过，其余 48 非空 + 8 空组被检查")
		for _, r := range selected {
			require.True(t, readyGroups[dispositionGroup(&r)])
			require.Equal(t, WriteBehindInFlight, r.State)
		}
		for _, r := range notify {
			require.True(t, unknownGroups[dispositionGroup(&r)])
			require.Equal(t, WriteBehindUnknown, r.State)
		}
	})

	t.Run("NoGhostTargetTombstones", func(t *testing.T) {
		target := &cleanupTestTarget{}
		store := openCleanupTestStore(t, t.TempDir(), false, true, target)
		store.db.manager.config.SyncBatchSize = 64
		store.db.disposition.policy.ScanLimit = 64
		base := store.db.dispositionPrefix()

		records := make([]*cleanupTestRecord, 64)
		for i := range records {
			records[i] = newCleanupTestRecord(t, fmt.Sprintf("c3-ghost-%03d", i), 1, true, &cleanupTestProbe{})
		}
		_, err := store.SaveBatch(ctx, records)
		require.NoError(t, err)
		res, err := store.ForceSyncBatch(ctx, 64)
		require.NoError(t, err)
		require.Equal(t, 64, res.Confirmed)

		targetVersions := 0
		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.AllVersions = true
			opts.PrefetchValues = false
			opts.Prefix = []byte(base + "target:")
			it := txn.NewIterator(opts)
			defer it.Close()
			for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
				targetVersions++
			}
			return nil
		}))
		require.Zero(t, targetVersions, "普通 WriteBehindScopeKey 不应写入任何幽灵 target: tombstone")

		// 验证真实 WriteBehindScopeTarget 生命周期（使用独立 store 避免受前 64 条历史分页截断影响）。
		tStore := openCleanupTestStore(t, t.TempDir(), false, true, target)
		tStore.db.manager.config.SyncBatchSize = 64
		tStore.db.disposition.policy.ScanLimit = 64
		tBase := tStore.db.dispositionPrefix()
		target.sync = func(_ context.Context, items []*SyncQueueItem[cleanupTestRecord]) (*WriteBehindResult, error) {
			if items[0].Item.Key == "c3-tgt-fail" {
				return nil, errors.New("simulated target failure")
			}
			keys := make([]string, 0, len(items))
			for _, it := range items {
				keys = append(keys, it.Key)
			}
			return &WriteBehindResult{ConfirmedKeys: keys}, nil
		}
		require.NoError(t, tStore.Save(ctx, newCleanupTestRecord(t, "c3-tgt-fail", 1, false, &cleanupTestProbe{})))
		_, err = tStore.ForceSyncBatch(ctx, 64)
		require.Error(t, err)
		paused := cleanupTestAwaitState(t, tStore, WriteBehindPaused)
		d := cleanupTestDecision(paused, WriteBehindPause)
		d.Scope = WriteBehindScopeTarget
		require.NoError(t, tStore.ApplyWriteBehindDecision(ctx, d))

		require.NoError(t, tStore.db.manager.db.View(func(txn *badger.Txn) error {
			_, e := txn.Get([]byte(tBase + "target:" + paused.ID))
			return e
		}))

		require.NoError(t, tStore.Save(ctx, newCleanupTestRecord(t, "c3-tgt-healthy", 1, false, &cleanupTestProbe{})))
		blockedRes, err := tStore.ForceSyncBatch(ctx, 64)
		require.NoError(t, err)
		require.Zero(t, blockedRes.Confirmed)

		confirm := cleanupTestDecision(paused, WriteBehindConfirm)
		confirm.Scope = WriteBehindScopeKey
		confirm.Outcome = WriteBehindCommitted
		require.NoError(t, tStore.ApplyWriteBehindDecision(ctx, confirm))

		require.NoError(t, tStore.db.manager.db.View(func(txn *badger.Txn) error {
			_, e := txn.Get([]byte(tBase + "target:" + paused.ID))
			require.ErrorIs(t, e, badger.ErrKeyNotFound, "离开 ScopeTarget 后 target: 必须物理删除")
			return nil
		}))
		unblockedRes, err := tStore.ForceSyncBatch(ctx, 64)
		require.NoError(t, err)
		require.Equal(t, 1, unblockedRes.Confirmed)

		// 再测终态时仍保持 ScopeTarget：同样必须删除 target: 并放行。
		target.sync = func(_ context.Context, items []*SyncQueueItem[cleanupTestRecord]) (*WriteBehindResult, error) {
			if items[0].Item.Key == "c3-tgt-fail2" {
				return nil, errors.New("simulated target failure 2")
			}
			keys := make([]string, 0, len(items))
			for _, it := range items {
				keys = append(keys, it.Key)
			}
			return &WriteBehindResult{ConfirmedKeys: keys}, nil
		}
		require.NoError(t, tStore.Save(ctx, newCleanupTestRecord(t, "c3-tgt-fail2", 1, false, &cleanupTestProbe{})))
		_, err = tStore.ForceSyncBatch(ctx, 64)
		require.Error(t, err)
		paused2 := cleanupTestAwaitState(t, tStore, WriteBehindPaused)
		d2 := cleanupTestDecision(paused2, WriteBehindPause)
		d2.Scope = WriteBehindScopeTarget
		require.NoError(t, tStore.ApplyWriteBehindDecision(ctx, d2))
		confirm2 := cleanupTestDecision(paused2, WriteBehindConfirm)
		confirm2.Scope = WriteBehindScopeTarget
		confirm2.Outcome = WriteBehindCommitted
		require.NoError(t, tStore.ApplyWriteBehindDecision(ctx, confirm2))
		require.NoError(t, tStore.db.manager.db.View(func(txn *badger.Txn) error {
			_, e := txn.Get([]byte(tBase + "target:" + paused2.ID))
			require.ErrorIs(t, e, badger.ErrKeyNotFound, "终态 ScopeTarget 也必须删除 target:")
			return nil
		}))
	})

	t.Run("ExecuteDispositionBatchCloneIsolatesTargetMutations", func(t *testing.T) {
		var origKey string
		target := &confirmationLoadTarget{}
		store := groupOperationsStore(t, t.TempDir(), false)
		orig := groupOperationRecord("c3-clone", 1, 64)
		require.NoError(t, store.Save(ctx, orig))
		before := currentGroupRecord(t, store, "c3-clone")
		origKey = before.Snapshot.Key

		mutating := &cleanupTargetAdapter{
			fn: func(_ context.Context, items []*SyncQueueItem[confirmationLoadRecord]) (*WriteBehindResult, error) {
				items[0].Key = "mutated"
				items[0].UpdatedAt = time.Unix(1, 0)
				items[0].Item.Payload[0] = 0xFF
				return &WriteBehindResult{ConfirmedKeys: []string{origKey}}, nil
			},
		}
		_ = target
		store.db.syncTarget = mutating
		selected, _, err := store.db.selectDispositionRound(1)
		require.NoError(t, err)
		require.Len(t, selected, 1)
		n, _, err := store.db.executeDispositionBatch(ctx, selected, false)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Zero(t, store.Metrics().Pending)
		after := currentGroupRecord(t, store, "c3-clone")
		require.Equal(t, WriteBehindCompleted, after.State)
		require.Equal(t, before.Fingerprint, after.Fingerprint)
		require.Equal(t, origKey, after.Snapshot.Key)
		require.Equal(t, before.Snapshot.UpdatedAt, after.Snapshot.UpdatedAt)
	})
}

type cleanupTargetAdapter struct {
	fn func(context.Context, []*SyncQueueItem[confirmationLoadRecord]) (*WriteBehindResult, error)
}

func (a *cleanupTargetAdapter) SyncBatch(ctx context.Context, items []*SyncQueueItem[confirmationLoadRecord]) (*WriteBehindResult, error) {
	return a.fn(ctx, items)
}

func TestC4_SharedBadgerMaxGCRoundsBounded(t *testing.T) {
	require.Equal(t, 4, sharedBadgerMaxGCRounds, "单 tick runGC 轮次应从 16 温和降至 4")
	cfg := DefaultSharedConfig(t.TempDir())
	require.Equal(t, 10*time.Minute, cfg.GCInterval, "默认 GCInterval 配置契约不得改变")
}

func TestC2_SyncWithDispositionAntiStarvationHistoryCompaction(t *testing.T) {
	require.Equal(t, 25*time.Millisecond, dispositionHistoryActiveInterval)
	require.Equal(t, time.Second, dispositionHistoryIdleInterval)
	require.Equal(t, time.Minute, dispositionHistoryFullCheckInterval)

	for _, tc := range []struct {
		scanLimit  int
		activeWork int
		want       int
	}{
		{128, 1, 64},
		{128, 16, 64},
		{128, 32, 128},
		{128, 52, 208},
		{128, 64, 256},
		{128, 128, 256},
		{128, 0, 128},
		{64, 64, 256},
		{16, 64, 16},
	} {
		require.Equal(t, tc.want, dispositionHistoryPageLimit(tc.scanLimit, tc.activeWork), "scanLimit=%d activeWork=%d", tc.scanLimit, tc.activeWork)
	}

	countExpiredGC := func(db *PrefixedBadgerDB[cleanupTestRecord]) (int, error) {
		prefix := []byte(db.dispositionPrefix() + "gc:00000000000000061000:")
		count := 0
		err := db.manager.db.View(func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.Prefix = prefix
			it := txn.NewIterator(opts)
			defer it.Close()
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				count++
			}
			return nil
		})
		return count, err
	}

	openPolicyStore := func(t *testing.T, base string, auto bool, minRetry, maxRetry time.Duration, syncBatch int, independentGroups int, target *cleanupTestTarget) *ReliableWriteStore[cleanupTestRecord] {
		t.Helper()
		cfg := DefaultProductionConfig(base)
		cfg.AutoSync = auto
		cfg.EnableLogger = false
		cfg.SyncBatchSize = syncBatch
		cfg.SyncBacklogDrainDelay = 0
		cfg.SyncInterval = 10 * time.Millisecond
		cfg.SyncMinInterval = time.Millisecond
		cfg.SyncMaxInterval = 100 * time.Millisecond
		cfg.WriteBehindFailure = &WriteBehindFailurePolicy{
			StoreID:            "c2-anti-starvation",
			MaxAttempts:        3,
			MinRetryInterval:   minRetry,
			MaxRetryInterval:   maxRetry,
			HandlerMaxAttempts: 2,
			HandlerTimeout:     time.Second,
			HandlerWorkers:     1,
			ScanLimit:          128,
		}
		store, _, err := NewReliableWriteStore[cleanupTestRecord](
			ServiceIdentity{ServiceName: "c2-anti-starvation", DataCenterID: 1, MachineID: 1},
			ReliableWriteStoreConfig{BasePath: base, Badger: cfg, CloseTimeout: time.Second},
		)
		require.NoError(t, err)
		if independentGroups > 0 {
			err = store.UseWriteBehindWithFailureHandlerOptions(target, target, WriteBehindExecutionOptions{IndependentGroups: independentGroups})
		} else {
			err = store.UseWriteBehindWithFailureHandler(target, target)
		}
		require.NoError(t, err)
		return store
	}

	seedExpiredAndReady := func(t *testing.T, base string, minRetry, maxRetry time.Duration, expiredCount, readyCount int) {
		t.Helper()
		ctx := context.Background()
		store := openPolicyStore(t, base, false, minRetry, maxRetry, 128, 0, &cleanupTestTarget{})
		if expiredCount > 0 {
			expired := make([]*cleanupTestRecord, expiredCount)
			for i := range expired {
				expired[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-exp-%03d", i), 1, false, &cleanupTestProbe{})
			}
			_, err := store.SaveBatch(ctx, expired)
			require.NoError(t, err)
			_, err = store.ForceSyncAll(ctx)
			require.NoError(t, err)
			expireTerminalTestRecords(t, store)
		}
		if readyCount > 0 {
			ready := make([]*cleanupTestRecord, readyCount)
			for i := range ready {
				ready[i] = newCleanupTestRecord(t, fmt.Sprintf("c2-rdy-%03d", i), 1, false, &cleanupTestProbe{})
			}
			_, err := store.SaveBatch(ctx, ready)
			require.NoError(t, err)
		}
		normalizedPath := store.config.BasePath
		err := store.Close(ctx)
		if readyCount > 0 {
			var pendingErr *PendingSyncError
			require.ErrorAs(t, err, &pendingErr)
		} else {
			require.NoError(t, err)
		}
		require.NoError(t, CloseSharedManager(normalizedPath))
	}

	t.Run("ActiveSyncNo200msStall", func(t *testing.T) {
		base := t.TempDir()
		seedExpiredAndReady(t, base, 500*time.Millisecond, time.Second, 384, 104)

		var mu sync.Mutex
		var remainingByRound []int
		var reopenErr atomic.Pointer[error]
		var reopened *ReliableWriteStore[cleanupTestRecord]
		target := &cleanupTestTarget{
			sync: func(_ context.Context, items []*SyncQueueItem[cleanupTestRecord]) (*WriteBehindResult, error) {
				rem, e := countExpiredGC(reopened.db)
				if e != nil {
					reopenErr.CompareAndSwap(nil, &e)
				} else {
					mu.Lock()
					remainingByRound = append(remainingByRound, rem)
					mu.Unlock()
				}
				keys := make([]string, 0, len(items))
				for _, item := range items {
					keys = append(keys, item.Key)
				}
				return &WriteBehindResult{ConfirmedKeys: keys}, nil
			},
		}
		cfg := DefaultProductionConfig(base)
		cfg.AutoSync = true
		cfg.EnableLogger = false
		cfg.SyncBatchSize = 8
		cfg.SyncBacklogDrainDelay = 0
		cfg.SyncInterval = 10 * time.Millisecond
		cfg.SyncMinInterval = time.Millisecond
		cfg.SyncMaxInterval = 100 * time.Millisecond
		cfg.WriteBehindFailure = &WriteBehindFailurePolicy{
			StoreID:            "c2-anti-starvation",
			MaxAttempts:        3,
			MinRetryInterval:   500 * time.Millisecond,
			MaxRetryInterval:   time.Second,
			HandlerMaxAttempts: 2,
			HandlerTimeout:     time.Second,
			HandlerWorkers:     1,
			ScanLimit:          128,
		}
		var err error
		reopened, _, err = NewReliableWriteStore[cleanupTestRecord](
			ServiceIdentity{ServiceName: "c2-anti-starvation", DataCenterID: 1, MachineID: 1},
			ReliableWriteStoreConfig{BasePath: base, Badger: cfg, CloseTimeout: time.Second},
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = reopened.Close(context.Background())
			_ = CloseSharedManager(reopened.config.BasePath)
		})
		require.NoError(t, reopened.UseWriteBehindWithFailureHandler(target, target))

		require.Eventually(t, func() bool {
			return reopened.Metrics().Pending == 0
		}, 5*time.Second, 5*time.Millisecond)
		if errPtr := reopenErr.Load(); errPtr != nil {
			require.NoError(t, *errPtr)
		}
		mu.Lock()
		rounds := append([]int(nil), remainingByRound...)
		mu.Unlock()
		require.GreaterOrEqual(t, len(rounds), 13, "104 条新记录按 batch=8 应至少触发 13 轮同步，实际=%v", rounds)
		require.Equal(t, 384, rounds[0], "第 1 轮前应有 384 条过期终态")
		require.Equal(t, 320, rounds[1], "第 2 轮前应已推进 64 条（activeWork=8 夹在 min=64），证明未受节流阻塞")
		require.Equal(t, 256, rounds[2], "第 3 轮前应再推进 64 条，证明连续有界推进")
		require.Equal(t, 0, rounds[6], "第 7 轮前 6×64=384 条应已全部回收完成")
		require.Equal(t, 8, reopened.Metrics().Sync.ConfirmationLocal.MaxItems, "确认事务单块不得超过 8 项")
	})

	t.Run("IdleDrainUses25msAndCap64", func(t *testing.T) {
		base := t.TempDir()
		seedExpiredAndReady(t, base, 5*time.Second, 10*time.Second, 256, 0)
		reopened := openPolicyStore(t, base, true, 5*time.Second, 10*time.Second, 8, 0, &cleanupTestTarget{})
		t.Cleanup(func() {
			_ = reopened.Close(context.Background())
			_ = CloseSharedManager(reopened.config.BasePath)
		})
		require.Eventually(t, func() bool {
			rem, e := countExpiredGC(reopened.db)
			return e == nil && rem == 0
		}, 4*time.Second, 10*time.Millisecond, "闲时追赶应按 25ms/64 页平滑排空，不被 5s MinRetryInterval 或 1s 闲时节流卡死")
	})

	t.Run("IndependentGroupsAntiStarvation", func(t *testing.T) {
		base := t.TempDir()
		seedExpiredAndReady(t, base, 5*time.Second, 10*time.Second, 384, 0)
		reopened := openPolicyStore(t, base, true, 5*time.Second, 10*time.Second, 8, 4, &cleanupTestTarget{})
		t.Cleanup(func() {
			_ = reopened.Close(context.Background())
			_ = CloseSharedManager(reopened.config.BasePath)
		})
		require.Eventually(t, func() bool {
			rem, e := countExpiredGC(reopened.db)
			return e == nil && rem == 0
		}, 4*time.Second, 10*time.Millisecond, "IndependentGroups 模式同样应按 25ms/64 页快速排空 384 条（旧 1s/128 需 >=10s）")
	})
}

func BenchmarkDeleteEmptyDispositionGroups_64Groups(b *testing.B) {
	path := b.TempDir()
	cfg := DefaultProductionConfig(path)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.WriteBehindFailure = &WriteBehindFailurePolicy{
		StoreID:            "bench-empty-groups",
		MaxAttempts:        3,
		MinRetryInterval:   time.Second,
		MaxRetryInterval:   10 * time.Second,
		HandlerMaxAttempts: 2,
		HandlerTimeout:     time.Second,
		HandlerWorkers:     1,
		ScanLimit:          128,
	}
	db, err := NewSharedBadgerDB[confirmationLoadRecord](path, cfg)
	if err != nil {
		b.Fatal(err)
	}
	t := &confirmationLoadTarget{}
	if err := db.UseWriteBehindWithFailureHandler(t, t); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close(); _ = CloseSharedManager(path) })

	base := db.dispositionPrefix()
	groups := make(map[string]struct{}, 64)
	err = db.manager.db.Update(func(txn *badger.Txn) error {
		for i := range 64 {
			g := dispositionHash(fmt.Sprintf("bench-g-%02d", i))
			groups[g] = struct{}{}
			if e := txn.Set([]byte(base+"g:"+g), nil); e != nil {
				return e
			}
			if i%2 == 1 {
				if e := txn.Set([]byte(dispositionQueueKeyWithGroup(base, g, uint64(i+1), "live")), []byte(`"live"`)); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	pendingKeys := make([][]byte, 64)
	pendingDelKeys := make([][]byte, 64)
	for i := range 64 {
		pendingKeys[i] = []byte(fmt.Sprintf("%sset-%02d", base, i))
		pendingDelKeys[i] = []byte(fmt.Sprintf("%sdel-%02d", base, i))
	}
	val := bytes.Repeat([]byte("v"), 64)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		txn := db.manager.db.NewTransaction(true)
		for i := range 64 {
			if e := txn.Set(pendingKeys[i], val); e != nil {
				b.Fatal(e)
			}
			if e := txn.Delete(pendingDelKeys[i]); e != nil {
				b.Fatal(e)
			}
		}
		if e := db.deleteEmptyDispositionGroups(txn, groups); e != nil {
			b.Fatal(e)
		}
		txn.Discard()
	}
}

func BenchmarkCommitDispositionResults_64SyncAfterDelete(b *testing.B) {
	path := b.TempDir()
	cfg := DefaultProductionConfig(path)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 64
	cfg.WriteBehindFailure = &WriteBehindFailurePolicy{
		StoreID:            "bench-commit-sad",
		MaxAttempts:        3,
		MinRetryInterval:   time.Second,
		MaxRetryInterval:   10 * time.Second,
		HandlerMaxAttempts: 2,
		HandlerTimeout:     time.Second,
		HandlerWorkers:     1,
		ScanLimit:          64,
	}
	store, _, err := NewReliableWriteStore[cleanupTestRecord](
		ServiceIdentity{ServiceName: "bench-commit-sad", DataCenterID: 1, MachineID: 1},
		ReliableWriteStoreConfig{BasePath: path, Badger: cfg, CloseTimeout: time.Second},
	)
	if err != nil {
		b.Fatal(err)
	}
	target := &cleanupTestTarget{}
	if err := store.UseWriteBehindWithFailureHandler(target, target); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close(context.Background()); _ = CloseSharedManager(path) })

	ctx := context.Background()
	probe := &cleanupTestProbe{}
	b.ReportAllocs()
	for n := range b.N {
		b.StopTimer()
		records := make([]*cleanupTestRecord, 64)
		for i := range records {
			records[i] = &cleanupTestRecord{
				Model:       entity.NewModel(),
				Key:         fmt.Sprintf("bench-%d-%02d", n, i),
				Group:       fmt.Sprintf("g-%02d", i),
				ProbeID:     "bench",
				Revision:    1,
				DeleteAfter: true,
			}
		}
		_ = probe
		if _, e := store.SaveBatch(ctx, records); e != nil {
			b.Fatal(e)
		}
		selected, _, e := store.db.selectDispositionRound(64)
		if e != nil || len(selected) != 64 {
			b.Fatalf("selected=%d err=%v", len(selected), e)
		}
		success := make(map[string]bool, 64)
		for _, r := range selected {
			success[r.Snapshot.Key] = true
		}
		b.StartTimer()
		confirmed, _, e := store.db.commitDispositionResults(selected, success, nil)
		b.StopTimer()
		if e != nil || confirmed != 64 {
			b.Fatalf("confirmed=%d err=%v", confirmed, e)
		}
	}
}

func collectSortedGCKeys(t *testing.T, db *PrefixedBadgerDB[cleanupTestRecord]) []string {
	t.Helper()
	var keys []string
	prefix := []byte(db.dispositionPrefix() + "gc:")
	require.NoError(t, db.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			keys = append(keys, string(it.Item().Key()))
		}
		return nil
	}))
	return keys
}

func TestWave8H_CompactionDeletedRecordDoesNotRollbackGCResumeKey(t *testing.T) {
	ctx := context.Background()

	t.Run("SlimmedTerminalDeleteAdvancesCursorWithoutRollback", func(t *testing.T) {
		store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
		store.db.manager.config.SyncBatchSize = 128
		store.db.disposition.policy.ScanLimit = 128

		for batch := range 2 {
			records := make([]*cleanupTestRecord, 128)
			for i := range records {
				records[i] = newCleanupTestRecord(t, fmt.Sprintf("w8h-cur-%d-%03d", batch, i), 1, false, &cleanupTestProbe{})
			}
			_, err := store.SaveBatch(ctx, records)
			require.NoError(t, err)
		}
		_, err := store.ForceSyncAll(ctx)
		require.NoError(t, err)
		expireTerminalTestRecords(t, store)

		recs, _, err := store.ListWriteBehindFailures("", 500)
		require.NoError(t, err)
		require.Len(t, recs, 256)
		for _, r := range recs {
			require.Nil(t, r.Snapshot.Item)
			require.Zero(t, r.AuditBytes)
		}

		gcKeys := collectSortedGCKeys(t, store.db)
		require.Len(t, gcKeys, 256)

		r1, err := store.CompactWriteBehindHistory(ctx, 128)
		require.NoError(t, err)
		require.Equal(t, 128, r1.Removed)
		store.db.disposition.gcCursorMu.Lock()
		resume1 := store.db.disposition.gcResumeKey
		store.db.disposition.gcCursorMu.Unlock()
		require.Equal(t, gcKeys[127]+"\x00", resume1, "删除已瘦身终态记录不得将 gcResumeKey 回退到 gcKeys[0]")

		r2, err := store.CompactWriteBehindHistory(ctx, 128)
		require.NoError(t, err)
		require.Equal(t, 128, r2.Removed)
		store.db.disposition.gcCursorMu.Lock()
		resume2 := store.db.disposition.gcResumeKey
		store.db.disposition.gcCursorMu.Unlock()
		require.Equal(t, gcKeys[255]+"\x00", resume2, "第 2 页应严格推进游标")
		require.Greater(t, resume2, resume1)

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			for _, suffix := range []string{"gc:", "r:", "b:", "member:", "key:"} {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				opts.Prefix = []byte(store.db.dispositionPrefix() + suffix)
				it := txn.NewIterator(opts)
				it.Seek(opts.Prefix)
				valid := it.ValidForPrefix(opts.Prefix)
				it.Close()
				require.False(t, valid, "最终不应残留 %s", suffix)
			}
			return nil
		}))
	})

	t.Run("AuditStripAndDeleteInSamePassDoesNotRollbackCursor", func(t *testing.T) {
		base := t.TempDir()
		cfg := DefaultProductionConfig(base)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.SyncBatchSize = 64
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 128
		cfg.WriteBehindTerminalRetention = &WriteBehindTerminalRetention{MaxAge: time.Hour, MaxRecords: 100, MaxBytes: 1 << 20}
		store, _, err := NewReliableWriteStore[cleanupTestRecord](
			ServiceIdentity{ServiceName: "w8h-audit-strip", DataCenterID: 1, MachineID: 1},
			ReliableWriteStoreConfig{BasePath: base, Badger: cfg, CloseTimeout: time.Second},
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = store.Close(ctx)
			_ = CloseSharedManager(store.config.BasePath)
		})
		require.NoError(t, store.UseWriteBehindWithFailureHandler(&cleanupTestTarget{}, &cleanupTestTarget{}))

		records := make([]*cleanupTestRecord, 64)
		for i := range records {
			records[i] = newCleanupTestRecord(t, fmt.Sprintf("w8h-aud-%03d", i), 1, false, &cleanupTestProbe{})
		}
		_, err = store.SaveBatch(ctx, records)
		require.NoError(t, err)
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)

		recs, _, err := store.ListWriteBehindFailures("", 100)
		require.NoError(t, err)
		require.Len(t, recs, 64)
		for _, r := range recs {
			require.Greater(t, r.AuditBytes, int64(0))
			require.NotNil(t, r.Snapshot.Item)
		}
		expireTerminalTestRecords(t, store)

		gcKeys := collectSortedGCKeys(t, store.db)
		require.Len(t, gcKeys, 64)

		r1, err := store.CompactWriteBehindHistory(ctx, 32)
		require.NoError(t, err)
		require.Equal(t, 32, r1.Stripped)
		require.Equal(t, 32, r1.Removed)
		store.db.disposition.gcCursorMu.Lock()
		resume1 := store.db.disposition.gcResumeKey
		store.db.disposition.gcCursorMu.Unlock()
		require.Equal(t, gcKeys[31]+"\x00", resume1, "剥离审计载荷并同轮删除不得回退 gcResumeKey")

		r2, err := store.CompactWriteBehindHistory(ctx, 32)
		require.NoError(t, err)
		require.Equal(t, 32, r2.Stripped)
		require.Equal(t, 32, r2.Removed)
		store.db.disposition.gcCursorMu.Lock()
		resume2 := store.db.disposition.gcResumeKey
		store.db.disposition.gcCursorMu.Unlock()
		require.Equal(t, gcKeys[63]+"\x00", resume2)
		require.Greater(t, resume2, resume1)

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			var usage [2]int64
			e := dispositionRead(txn, store.db.dispositionPrefix()+"audit-budget", &usage)
			require.NoError(t, e)
			require.Equal(t, [2]int64{0, 0}, usage)
			for _, suffix := range []string{"gc:", "r:", "b:", "member:", "key:"} {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				opts.Prefix = []byte(store.db.dispositionPrefix() + suffix)
				it := txn.NewIterator(opts)
				it.Seek(opts.Prefix)
				valid := it.ValidForPrefix(opts.Prefix)
				it.Close()
				require.False(t, valid, "最终不应残留 %s", suffix)
			}
			return nil
		}))
	})

	t.Run("SafetyInvariantsStillDefer", func(t *testing.T) {
		base := t.TempDir()
		cfg := DefaultProductionConfig(base)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.SyncBatchSize = 16
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 128
		cfg.WriteBehindTerminalRetention = &WriteBehindTerminalRetention{MaxAge: time.Hour, MaxRecords: 10, MaxBytes: 1 << 20}
		store, _, err := NewReliableWriteStore[cleanupTestRecord](
			ServiceIdentity{ServiceName: "w8h-safety", DataCenterID: 1, MachineID: 1},
			ReliableWriteStoreConfig{BasePath: base, Badger: cfg, CloseTimeout: time.Second},
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = store.Close(ctx)
			_ = CloseSharedManager(store.config.BasePath)
		})
		require.NoError(t, store.UseWriteBehindWithFailureHandler(&cleanupTestTarget{}, &cleanupTestTarget{}))

		for _, k := range []string{"active", "grace", "audit"} {
			require.NoError(t, store.Save(ctx, newCleanupTestRecord(t, k, 1, false, &cleanupTestProbe{})))
		}
		_, err = store.ForceSyncAll(ctx)
		require.NoError(t, err)

		activeRec := currentCleanupRecord(t, store, "active")
		graceRec := currentCleanupRecord(t, store, "grace")
		auditRec := currentCleanupRecord(t, store, "audit")

		// 将三条记录的 gc: 到期时间均推到过去以便扫描到，但保持各自的保护条件。
		pastDue := time.Unix(1, 0).UTC()
		forceDue := func(r WriteBehindFailureRecord[cleanupTestRecord], termAt time.Time, clearAudit bool) {
			oldKey := store.db.terminalHistoryKey(&r)
			r.TerminalAt = termAt
			r.HistoryAt = pastDue
			if clearAudit {
				r.AuditBytes = 0
				r.Snapshot.Item = nil
			}
			require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				if e := txn.Delete([]byte(oldKey)); e != nil {
					return e
				}
				if e := dispositionWrite(txn, store.db.dispositionPrefix()+"r:"+r.ID, &r); e != nil {
					return e
				}
				return txn.Set([]byte(store.db.terminalHistoryKey(&r)), []byte(r.ID))
			}))
		}
		forceDue(activeRec, time.Unix(1, 0).UTC(), true)
		forceDue(graceRec, time.Now().UTC(), true)
		forceDue(auditRec, time.Now().UTC(), false)

		store.db.disposition.activeIDs.Store(activeRec.ID, true)
		defer store.db.disposition.activeIDs.Delete(activeRec.ID)

		res, err := store.CompactWriteBehindHistory(ctx, 16)
		require.NoError(t, err)
		require.Equal(t, 3, res.Deferred)
		require.Zero(t, res.Removed)

		for _, id := range []string{activeRec.ID, graceRec.ID, auditRec.ID} {
			require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
				_, e := txn.Get([]byte(store.db.dispositionPrefix() + "r:" + id))
				return e
			}))
		}
	})
}

func TestWave8H_BatchRetireCacheSingleReadWritePerBlock(t *testing.T) {
	ctx := context.Background()

	attachCounter := func(db *PrefixedBadgerDB[cleanupTestRecord]) (reads, writes, deletes map[string]int, mu *sync.Mutex) {
		reads = make(map[string]int)
		writes = make(map[string]int)
		deletes = make(map[string]int)
		mu = &sync.Mutex{}
		db.disposition.historyBatchIOObserver = func(op, batchID string) {
			mu.Lock()
			defer mu.Unlock()
			switch op {
			case "read":
				reads[batchID]++
			case "write":
				writes[batchID]++
			case "delete":
				deletes[batchID]++
			}
		}
		return reads, writes, deletes, mu
	}

	seedSingleBatch := func(t *testing.T, count int) (*ReliableWriteStore[cleanupTestRecord], string) {
		t.Helper()
		store := openCleanupTestStore(t, t.TempDir(), false, true, &cleanupTestTarget{})
		store.db.manager.config.SyncBatchSize = count
		store.db.disposition.policy.ScanLimit = 128

		records := make([]*cleanupTestRecord, count)
		for i := range records {
			records[i] = newCleanupTestRecord(t, fmt.Sprintf("w8h-b-%03d", i), 1, false, &cleanupTestProbe{})
		}
		_, err := store.SaveBatch(ctx, records)
		require.NoError(t, err)
		res, err := store.ForceSyncBatch(ctx, count)
		require.NoError(t, err)
		require.Equal(t, count, res.Confirmed)
		expireTerminalTestRecords(t, store)

		recs, _, err := store.ListWriteBehindFailures("", 200)
		require.NoError(t, err)
		require.Len(t, recs, count)
		batchID := recs[0].BatchID
		require.NotEmpty(t, batchID)
		for _, r := range recs {
			require.Equal(t, batchID, r.BatchID)
		}
		return store, batchID
	}

	t.Run("SingleBlock32MembersFullRetire", func(t *testing.T) {
		store, batchID := seedSingleBatch(t, 32)
		reads, writes, deletes, mu := attachCounter(store.db)

		res, err := store.CompactWriteBehindHistory(ctx, 32)
		require.NoError(t, err)
		require.Equal(t, 32, res.Removed)

		mu.Lock()
		rCnt, wCnt, dCnt := reads[batchID], writes[batchID], deletes[batchID]
		mu.Unlock()
		require.Equal(t, 1, rCnt, "单块 32 成员共享 b:id 仅应读 1 次")
		require.Equal(t, 0, wCnt, "单块内 Remaining 归零直接删 b:id，不应中间写回")
		require.Equal(t, 1, dCnt, "单块内仅应删除 b:id 1 次")

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			_, e := txn.Get([]byte(store.db.dispositionPrefix() + "b:" + batchID))
			require.ErrorIs(t, e, badger.ErrKeyNotFound)
			return nil
		}))
	})

	t.Run("CrossBlock48MembersPartialThenFinalRetire", func(t *testing.T) {
		store, batchID := seedSingleBatch(t, 48)
		reads, writes, deletes, mu := attachCounter(store.db)

		res, err := store.CompactWriteBehindHistory(ctx, 48)
		require.NoError(t, err)
		require.Equal(t, 48, res.Removed)

		mu.Lock()
		rCnt, wCnt, dCnt := reads[batchID], writes[batchID], deletes[batchID]
		mu.Unlock()
		require.Equal(t, 2, rCnt, "48 成员跨 2 块（32+16）每块各读 b:id 1 次")
		require.Equal(t, 1, wCnt, "第 1 块末尾应统一写回剩余计数 1 次")
		require.Equal(t, 1, dCnt, "第 2 块末尾应直接删除 b:id 1 次")

		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			_, e := txn.Get([]byte(store.db.dispositionPrefix() + "b:" + batchID))
			require.ErrorIs(t, e, badger.ErrKeyNotFound)
			return nil
		}))
	})

	t.Run("RollbackOnTxnErrorDiscardsBatchCache", func(t *testing.T) {
		store, batchID := seedSingleBatch(t, 32)
		rollbackErr := errors.New("simulated batch cache rollback")
		store.db.disposition.historyCommitObserver = func(*badger.Txn) error { return rollbackErr }

		_, err := store.CompactWriteBehindHistory(ctx, 32)
		require.ErrorIs(t, err, rollbackErr)

		// 事务回滚后，Badger 中的 b:id 必须保持未退休状态。
		require.NoError(t, store.db.manager.db.View(func(txn *badger.Txn) error {
			var b writeBehindFailureBatch
			e := dispositionRead(txn, store.db.dispositionPrefix()+"b:"+batchID, &b)
			require.NoError(t, e)
			require.False(t, b.Retired)
			return nil
		}))

		store.db.disposition.historyCommitObserver = nil
		reads, writes, deletes, mu := attachCounter(store.db)
		res, err := store.CompactWriteBehindHistory(ctx, 32)
		require.NoError(t, err)
		require.Equal(t, 32, res.Removed)

		mu.Lock()
		rCnt, wCnt, dCnt := reads[batchID], writes[batchID], deletes[batchID]
		mu.Unlock()
		require.Equal(t, 1, rCnt)
		require.Equal(t, 0, wCnt)
		require.Equal(t, 1, dCnt)
	})
}

func testRaceDetectorEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range info.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

func TestWave8H_Sustained1280RecordsPerSecCompactionNoBacklog(t *testing.T) {
	ctx := context.Background()
	require.Equal(t, 32, compactTerminalBlockSize)
	pageLimit := dispositionHistoryPageLimit(128, 64)
	require.Equal(t, 256, pageLimit)

	base := t.TempDir()
	cfg := DefaultProductionConfig(base)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 128
	cfg.WriteBehindFailure = failureTestPolicy()
	cfg.WriteBehindFailure.ScanLimit = 128

	store, _, err := NewReliableWriteStore[cleanupTestRecord](
		ServiceIdentity{ServiceName: "w8h-1280rps", DataCenterID: 1, MachineID: 1},
		ReliableWriteStoreConfig{BasePath: base, Badger: cfg, CloseTimeout: time.Second},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = store.Close(ctx)
		_ = CloseSharedManager(store.config.BasePath)
	})
	require.NoError(t, store.UseWriteBehindWithFailureHandler(&cleanupTestTarget{}, &cleanupTestTarget{}))

	const waves = 5
	const perWave = 256
	var totalRemoved int
	var compactElapsed time.Duration
	var prevResume string

	for w := range waves {
		for sub := range 2 {
			records := make([]*cleanupTestRecord, 128)
			for i := range records {
				records[i] = newCleanupTestRecord(t, fmt.Sprintf("w8h-rate-%d-%d-%03d", w, sub, i), 1, false, &cleanupTestProbe{})
			}
			_, err := store.SaveBatch(ctx, records)
			require.NoError(t, err)
		}
		_, err := store.ForceSyncAll(ctx)
		require.NoError(t, err)

		// 在单事务中将本波 256 条终态记录拨至递增过期时间戳（模拟真实 1:4 终态入流）。
		recs, _, err := store.ListWriteBehindFailures("", 500)
		require.NoError(t, err)
		require.Len(t, recs, perWave)
		expBase := time.Unix(int64(1000+w*10), 0).UTC()
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, r := range recs {
				oldKey := store.db.terminalHistoryKey(&r)
				r.TerminalAt = expBase
				r.HistoryAt = expBase.Add(terminalMetadataGrace)
				if e := txn.Delete([]byte(oldKey)); e != nil {
					return e
				}
				if e := dispositionWrite(txn, store.db.dispositionPrefix()+"r:"+r.ID, &r); e != nil {
					return e
				}
				if e := txn.Set([]byte(store.db.terminalHistoryKey(&r)), []byte(r.ID)); e != nil {
					return e
				}
			}
			return nil
		}))

		start := time.Now()
		res, err := store.CompactWriteBehindHistory(ctx, pageLimit)
		compactElapsed += time.Since(start)
		require.NoError(t, err)
		require.Equal(t, perWave, res.Removed, "wave=%d 应单页清空 256 条无积压", w)
		totalRemoved += res.Removed

		left := collectSortedGCKeys(t, store.db)
		require.Empty(t, left, "wave=%d 回收后不应残留 gc:", w)

		store.db.disposition.gcCursorMu.Lock()
		curResume := store.db.disposition.gcResumeKey
		store.db.disposition.gcCursorMu.Unlock()
		if prevResume != "" {
			require.Greater(t, curResume, prevResume, "wave=%d gcResumeKey 应严格单调递增", w)
		}
		prevResume = curResume
	}

	raceEnabled := testRaceDetectorEnabled()
	throughput := float64(totalRemoved) / compactElapsed.Seconds()
	t.Logf("Wave8H compaction throughput (race=%t): removed=%d elapsed=%v throughput=%.1f records/s", raceEnabled, totalRemoved, compactElapsed, throughput)
	require.Equal(t, waves*perWave, totalRemoved)
	if raceEnabled {
		require.Greater(t, throughput, 300.0, "-race 插桩模式下终态历史回收吞吐仍须远高于 300 records/s")
	} else {
		require.Greater(t, throughput, 1280.0, "终态历史回收吞吐必须严格高于 1280 records/s")
	}
}
