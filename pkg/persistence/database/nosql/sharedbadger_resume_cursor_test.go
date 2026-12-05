// 本文件验证同步队列单调游标（sqResumeKey）、直接删除零回读证明以及并发低 key 写入与恢复收敛。
package nosql

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/stretchr/testify/require"
)

var (
	cursorTestDecodes  atomic.Int64
	cursorTestEncodes  atomic.Int64
	cursorTestSadCalls atomic.Int64
)

type resumeCursorValue struct {
	Seq int `json:"seq"`
}

// MarshalJSON 统计业务值编码次数，用于确认直接删除路径不触发重复重编码。
func (v resumeCursorValue) MarshalJSON() ([]byte, error) {
	cursorTestEncodes.Add(1)
	type wire resumeCursorValue
	return stdjson.Marshal(wire(v))
}

// UnmarshalJSON 统计业务值解码次数，用于确认单次锁读和 versionOnly 证明不重复解码。
func (v *resumeCursorValue) UnmarshalJSON(b []byte) error {
	cursorTestDecodes.Add(1)
	type wire resumeCursorValue
	return stdjson.Unmarshal(b, (*wire)(v))
}

type resumeCursorRecord struct {
	*entity.Model
	Key         string            `json:"key"`
	Value       resumeCursorValue `json:"value"`
	DeleteAfter bool              `json:"delete_after"`
}

// NewModel 初始化基础模型字段。
func (r *resumeCursorRecord) NewModel() {
	if r.Model == nil {
		r.Model = entity.NewModel()
	}
}

// GetLocalKey 返回稳定业务键。
func (r *resumeCursorRecord) GetLocalKey() string { return r.Key }

// IsSyncAfterDelete 控制远端确认后是否直接在同事务物理删除本地记录。
func (r *resumeCursorRecord) IsSyncAfterDelete() bool {
	cursorTestSadCalls.Add(1)
	return r.DeleteAfter
}

type cursorDirectDeleteTarget struct {
	mu      sync.Mutex
	batches [][]string
	synced  map[string]int
}

// SyncBatch 记录接收批次并确认所有记录。
func (tgt *cursorDirectDeleteTarget) SyncBatch(_ context.Context, items []*SyncQueueItem[resumeCursorRecord]) (*WriteBehindResult, error) {
	tgt.mu.Lock()
	defer tgt.mu.Unlock()
	if tgt.synced == nil {
		tgt.synced = make(map[string]int)
	}
	batch := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || item.Item == nil {
			continue
		}
		batch = append(batch, item.Key)
		tgt.synced[item.Key] = item.Item.Value.Seq
	}
	tgt.batches = append(tgt.batches, batch)
	return &WriteBehindResult{ConfirmedKeys: batch}, nil
}

// TestWriteBehindDirectDeleteCursorSkipsTombstones 验证直接删除排空后游标维持高水位跳过历史 tombstones，并避免二次解码与 SHA256。
func TestWriteBehindDirectDeleteCursorSkipsTombstones(t *testing.T) {
	path := t.TempDir()
	cfg := DefaultProductionConfig(path)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 64

	db, err := NewSharedBadgerDB[resumeCursorRecord](path, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
		_ = CloseSharedManager(path)
	})

	target := &cursorDirectDeleteTarget{}
	require.NoError(t, db.UseWriteBehind(target))

	var callbackCount atomic.Int64
	db.SetOnSyncAfterDelete(func(items []*resumeCursorRecord) {
		callbackCount.Add(int64(len(items)))
	})

	// 写入并排空 2000 条 DeleteAfter 记录，在 Badger 中留下大量连续删除 tombstones。
	const tombstoneCount = 2000
	batch := make([]*resumeCursorRecord, 0, tombstoneCount)
	for i := 0; i < tombstoneCount; i++ {
		batch = append(batch, &resumeCursorRecord{
			Model:       entity.NewModel(),
			Key:         fmt.Sprintf("k-%05d", i),
			Value:       resumeCursorValue{Seq: i + 1},
			DeleteAfter: true,
		})
	}
	require.NoError(t, db.BatchInsert(batch))

	for db.GetCachedPendingSyncCount() > 0 {
		confirmed, syncErr := db.processSyncQueue()
		require.NoError(t, syncErr)
		require.Positive(t, confirmed)
	}
	pending, err := db.GetPendingSyncCount()
	require.NoError(t, err)
	require.Zero(t, pending)
	totalRecords, err := db.Count()
	require.NoError(t, err)
	require.Zero(t, totalRecords)
	require.Equal(t, int64(tombstoneCount), callbackCount.Load())

	// 全量排空后游标必须停留在高水位之后，而不是退回 ""。
	expectedHighWater := db.syncQueueKey(db.prefix+"k-01999") + "\x00"
	db.sqCursorMu.Lock()
	require.Equal(t, expectedHighWater, db.sqResumeKey)
	db.sqCursorMu.Unlock()

	// 写入更高 key 批次并重置编解码计数，验证单次加锁读、零二次解码、零重编码以及游标继续前进。
	const tailCount = 32
	tailBatch := make([]*resumeCursorRecord, 0, tailCount)
	for i := tombstoneCount; i < tombstoneCount+tailCount; i++ {
		tailBatch = append(tailBatch, &resumeCursorRecord{
			Model:       entity.NewModel(),
			Key:         fmt.Sprintf("k-%05d", i),
			Value:       resumeCursorValue{Seq: i + 1},
			DeleteAfter: true,
		})
	}
	require.NoError(t, db.BatchInsert(tailBatch))

	db.sqCursorMu.Lock()
	require.Equal(t, expectedHighWater, db.sqResumeKey, "高位写入不应回退现有游标")
	db.sqCursorMu.Unlock()

	cursorTestDecodes.Store(0)
	cursorTestEncodes.Store(0)
	cursorTestSadCalls.Store(0)

	confirmed, err := db.processSyncQueue()
	require.NoError(t, err)
	require.Equal(t, tailCount, confirmed)
	require.Zero(t, db.GetCachedPendingSyncCount())
	require.Equal(t, int64(tailCount), cursorTestDecodes.Load(), "每条记录只应在 Phase B 解码一次，确认直接删除不得再次解码")
	require.Zero(t, cursorTestEncodes.Load(), "直接删除确认不得重新编码业务对象")
	require.Equal(t, int64(tailCount), cursorTestSadCalls.Load(), "每条记录只应判定一次 IsSyncAfterDelete")

	expectedTailHighWater := db.syncQueueKey(db.prefix+"k-02031") + "\x00"
	db.sqCursorMu.Lock()
	require.Equal(t, expectedTailHighWater, db.sqResumeKey)
	db.sqCursorMu.Unlock()

	// 验证绕过写入路径直接注入低于游标的裸 Badger 队列条目时，回绕兜底仍能发现并收敛。
	rawRec := &resumeCursorRecord{
		Model:       entity.NewModel(),
		Key:         "k-00000-raw",
		Value:       resumeCursorValue{Seq: 99999},
		DeleteAfter: true,
	}
	rawKey := db.generateKey(rawRec)
	now := time.Now().UTC()
	rawBytes, err := json.Marshal(&SyncQueueItem[resumeCursorRecord]{
		Key:       rawKey,
		Item:      rawRec,
		Op:        OpInsert,
		CreatedAt: now,
		UpdatedAt: now,
	})
	require.NoError(t, err)
	require.NoError(t, db.manager.db.Update(func(txn *badger.Txn) error {
		if err := txn.Set([]byte(rawKey), rawBytes); err != nil {
			return err
		}
		return txn.Set([]byte(db.syncQueueKey(rawKey)), nil)
	}))

	confirmed, err = db.processSyncQueue()
	require.NoError(t, err)
	require.Equal(t, 1, confirmed)
	pending, err = db.GetPendingSyncCount()
	require.NoError(t, err)
	require.Zero(t, pending)
	target.mu.Lock()
	require.Equal(t, 99999, target.synced[rawKey])
	target.mu.Unlock()
}

type concurrentResumeTarget struct {
	mu             sync.Mutex
	calls          int
	failUntilCalls int
	remote         map[string]int
	casStore       *ReliableWriteStore[resumeCursorRecord]
	casKey         string
	casExpected    int
	casUpdates     int
}

// SyncBatch 模拟部分失败与在途 CAS 并发更新，校验游标绝不跳过未确认/已变更键。
func (tgt *concurrentResumeTarget) SyncBatch(ctx context.Context, items []*SyncQueueItem[resumeCursorRecord]) (*WriteBehindResult, error) {
	tgt.mu.Lock()
	tgt.calls++
	callNum := tgt.calls
	failMode := callNum <= tgt.failUntilCalls
	casKey := tgt.casKey
	casStore := tgt.casStore
	doCAS := false
	nextCASVal := 0
	if failMode && tgt.casUpdates < 5 {
		for _, item := range items {
			if item != nil && item.Key == casKey {
				tgt.casUpdates++
				nextCASVal = tgt.casUpdates * 10000
				tgt.casExpected = nextCASVal
				doCAS = true
				break
			}
		}
	}
	tgt.mu.Unlock()

	if doCAS && casStore != nil {
		// 确保 CAS 写入的时间戳严格晚于读快照，避免极快虚拟时钟下 UpdatedAt 相等。
		time.Sleep(time.Millisecond)
		// 在远端确认前制造同一键的新版本写入，触发本地确认阶段 CAS 不匹配。
		if err := casStore.Save(context.Background(), &resumeCursorRecord{
			Model:       entity.NewModel(),
			Key:         "cas-hot-key",
			Value:       resumeCursorValue{Seq: nextCASVal},
			DeleteAfter: false,
		}); err != nil {
			tgt.mu.Lock()
			tgt.casExpected = -1
			tgt.mu.Unlock()
		}
	}

	tgt.mu.Lock()
	defer tgt.mu.Unlock()
	if tgt.remote == nil {
		tgt.remote = make(map[string]int)
	}
	confirmed := make([]string, 0, len(items))
	skippedAny := false
	for idx, item := range items {
		if item == nil || item.Item == nil {
			continue
		}
		if failMode && (idx == 0 || (callNum+idx)%4 == 0) {
			skippedAny = true
			continue
		}
		tgt.remote[item.Key] = item.Item.Value.Seq
		confirmed = append(confirmed, item.Key)
	}
	if skippedAny {
		return &WriteBehindResult{ConfirmedKeys: confirmed}, errors.New("injected partial failure")
	}
	return &WriteBehindResult{ConfirmedKeys: confirmed}, nil
}

// TestWriteBehindResumeCursorConcurrentLowerKeyNeverSkipped 验证并发低 key 写入、CAS 冲突、部分失败与 ForceSyncBatch 并发下的 100% 收敛。
func TestWriteBehindResumeCursorConcurrentLowerKeyNeverSkipped(t *testing.T) {
	base := t.TempDir()
	cfg := DefaultProductionConfig(base)
	cfg.AutoSync = true
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 16
	cfg.SyncMinInterval = 10 * time.Millisecond
	cfg.SyncMaxInterval = 40 * time.Millisecond
	cfg.SyncFlushThreshold = 8
	cfg.SyncMaxCollectDelay = 5 * time.Millisecond
	cfg.SyncBacklogDrainDelay = 0

	store, _, err := NewReliableWriteStore[resumeCursorRecord](
		ServiceIdentity{ServiceName: "resume-race", DataCenterID: 1, MachineID: 1},
		ReliableWriteStoreConfig{
			BasePath: base,
			Badger:   cfg,
			Batch: BatchCommitConfig{
				MaxBatch:      16,
				CollectWindow: time.Millisecond,
				QueueCapacity: 256,
			},
			Admission: WriteAdmissionConfig{
				MaxConcurrent:      64,
				AcquireTimeout:     5 * time.Second,
				SoftPending:        10000,
				HardPending:        20000,
				MaxBacklogDuration: 5 * time.Minute,
				HardDiskBytes:      1 << 30,
			},
			CloseTimeout: 2 * time.Second,
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = store.Close(context.Background())
		_ = CloseSharedManager(store.config.BasePath)
	})

	casFullKey := store.db.prefix + "cas-hot-key"
	target := &concurrentResumeTarget{
		failUntilCalls: 24,
		casStore:       store,
		casKey:         casFullKey,
		casExpected:    1,
	}
	require.NoError(t, store.UseWriteBehind(target))

	ctx := context.Background()
	require.NoError(t, store.Save(ctx, &resumeCursorRecord{
		Model:       entity.NewModel(),
		Key:         "cas-hot-key",
		Value:       resumeCursorValue{Seq: 1},
		DeleteAfter: false,
	}))

	const numKeys = 160
	const numWriters = 4
	const numRounds = 6

	expected := make(map[string]int, numKeys)
	var expectedMu sync.Mutex
	var writersWG sync.WaitGroup
	writeErrCh := make(chan error, numWriters*numKeys*numRounds)

	stopForce := make(chan struct{})
	var forceWG sync.WaitGroup
	forceWG.Add(1)
	go func() {
		defer forceWG.Done()
		for {
			select {
			case <-stopForce:
				return
			default:
				_, _ = store.ForceSyncBatch(ctx, 16)
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	for w := 0; w < numWriters; w++ {
		writersWG.Add(1)
		go func(workerID int) {
			defer writersWG.Done()
			for round := 0; round < numRounds; round++ {
				// 逆序写入，持续在高 key 已同步后注入更低字典序 key。
				for i := numKeys - 1; i >= 0; i-- {
					if i%numWriters != workerID {
						continue
					}
					key := fmt.Sprintf("key-%04d", i)
					seq := (round+1)*1000 + i
					rec := &resumeCursorRecord{
						Model:       entity.NewModel(),
						Key:         key,
						Value:       resumeCursorValue{Seq: seq},
						DeleteAfter: i%2 == 0,
					}
					if saveErr := store.Save(ctx, rec); saveErr != nil {
						writeErrCh <- saveErr
						return
					}
					expectedMu.Lock()
					expected[store.db.prefix+key] = seq
					expectedMu.Unlock()
				}
			}
		}(w)
	}

	writersWG.Wait()
	close(writeErrCh)
	for saveErr := range writeErrCh {
		require.NoError(t, saveErr)
	}
	close(stopForce)
	forceWG.Wait()

	require.Eventually(t, func() bool {
		return store.Metrics().Pending == 0
	}, 15*time.Second, 10*time.Millisecond, "并发低 key 写入与部分失败恢复后 pending 必须完全排空")

	res, err := store.ForceSyncAll(ctx)
	require.NoError(t, err)
	require.Zero(t, res.Remaining)

	persistentPending, err := store.db.GetPendingSyncCount()
	require.NoError(t, err)
	require.Zero(t, persistentPending)

	target.mu.Lock()
	for fullKey, wantSeq := range expected {
		require.Equal(t, wantSeq, target.remote[fullKey], "键 %s 未收敛到最终版本", fullKey)
	}
	require.Equal(t, target.casExpected, target.remote[casFullKey], "CAS 冲突键未收敛到最终版本")
	target.mu.Unlock()

	for i := 0; i < numKeys; i++ {
		key := fmt.Sprintf("key-%04d", i)
		if i%2 == 0 {
			_, getErr := store.GetLocal(ctx, key)
			require.ErrorIs(t, getErr, badger.ErrKeyNotFound)
		} else {
			got, getErr := store.GetLocal(ctx, key)
			require.NoError(t, getErr)
			require.Equal(t, expected[store.db.prefix+key], got.Value.Seq)
		}
	}
}

// TestMarkPlainSyncEnvelopeWithStampAndMetadataProof 验证预序列化时间封套改写及 versionOnly 元数据证明边界。
func TestMarkPlainSyncEnvelopeWithStampAndMetadataProof(t *testing.T) {
	now := time.Date(2026, 12, 4, 8, 0, 0, 123456789, time.UTC)
	stamp, err := json.Marshal(now)
	require.NoError(t, err)

	for _, raw := range []string{
		`{"key":"k1","item":{"seq":7},"op":"insert","created_at":"2026-12-04T00:00:00Z","updated_at":"2026-12-04T00:00:00Z","is_synced":false,"is_deleted":false}`,
		`{"key":"k2","item":{"seq":8},"future_a":1,"future_b":"x"}`,
	} {
		byNow, ok1 := markPlainSyncEnvelope([]byte(raw), now)
		byStamp, ok2 := markPlainSyncEnvelopeWithStamp([]byte(raw), stamp)
		require.True(t, ok1)
		require.True(t, ok2)
		require.Equal(t, byNow, byStamp)
	}
	// 未知字段重复也必须回退，避免遗漏重复键校验。
	_, dupUnknownOK := markPlainSyncEnvelopeWithStamp([]byte(`{"future":1,"future":2}`), stamp)
	require.False(t, dupUnknownOK)
	_, emptyStampOK := markPlainSyncEnvelopeWithStamp([]byte(`{"key":"k1"}`), nil)
	require.False(t, emptyStampOK)

	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	proof := &syncQueueReadProof{
		database:    db,
		key:         "k1",
		version:     7,
		updatedAt:   now,
		versionOnly: true,
	}
	require.False(t, proof.matches(db, "k1", 7, now, []byte(`{}`)), "versionOnly 证明不得通过完整字节 matches")
	require.True(t, proof.matchesMetadataOnly(db, "k1", 7, now))
	require.False(t, proof.matchesMetadataOnly(db, "k2", 7, now))
	require.False(t, proof.matchesMetadataOnly(db, "k1", 8, now))
	require.False(t, proof.matchesMetadataOnly(db, "k1", 0, now))
	require.False(t, proof.matchesMetadataOnly(db, "k1", 7, now.Add(time.Second)))
	require.False(t, (*syncQueueReadProof)(nil).matchesMetadataOnly(db, "k1", 7, now))
}

// TestSyncNextUnsyncedBatchCleansStaleBatchAndAdvancesToTail 验证 Phase A 去掉逐键 Get 后，
// 即使整批都是丢失数据键的孤儿索引，也能在 Phase B 清理并推进游标继续同步后续有效数据。
func TestSyncNextUnsyncedBatchCleansStaleBatchAndAdvancesToTail(t *testing.T) {
	path := t.TempDir()
	cfg := DefaultProductionConfig(path)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 4

	db, err := NewSharedBadgerDB[resumeCursorRecord](path, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
		_ = CloseSharedManager(path)
	})

	target := &cursorDirectDeleteTarget{}
	require.NoError(t, db.UseWriteBehind(target))

	// 注入 8 个（2 倍 batchSize）仅剩 \x00sq: 孤儿索引的键，再写入 2 条有效记录。
	require.NoError(t, db.manager.db.Update(func(txn *badger.Txn) error {
		for i := range 8 {
			sqKey := db.syncQueueKey(fmt.Sprintf("%sa-orphan-%02d", db.prefix, i))
			if err := txn.Set([]byte(sqKey), nil); err != nil {
				return err
			}
		}
		return nil
	}))
	for i := range 2 {
		require.NoError(t, db.Set(&resumeCursorRecord{
			Model:       entity.NewModel(),
			Key:         fmt.Sprintf("z-valid-%02d", i),
			Value:       resumeCursorValue{Seq: i + 1},
			DeleteAfter: true,
		}, 0))
	}

	confirmed, err := db.processSyncQueue()
	require.NoError(t, err)
	require.Equal(t, 2, confirmed)
	pending, err := db.GetPendingSyncCount()
	require.NoError(t, err)
	require.Zero(t, pending)
}
