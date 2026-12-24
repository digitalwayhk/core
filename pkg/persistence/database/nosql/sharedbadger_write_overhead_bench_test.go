// 本文件提供对齐生产 MarketMutationStore 配置的写入开销微基准与 CPU/内存/fsync 剖面入口。
package nosql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/badger/v4/options"
	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
)

// writeOverheadOrderRow 模拟 MarketMutationEnvelope 中嵌套的订单字段结构，不依赖消费方包。
type writeOverheadOrderRow struct {
	OrderID         string `json:"orderID"`
	ClientOrderID   string `json:"clientOrderID"`
	UserID          uint64 `json:"userID"`
	MarketID        uint   `json:"marketID"`
	MarketCode      string `json:"marketCode"`
	Side            string `json:"side"`
	OrderType       string `json:"orderType"`
	TimeInForce     string `json:"timeInForce"`
	Price           string `json:"price"`
	Quantity        string `json:"quantity"`
	FilledQty       string `json:"filledQty"`
	RemainingQty    string `json:"remainingQty"`
	Status          string `json:"status"`
	PositionSide    string `json:"positionSide"`
	Leverage        int    `json:"leverage"`
	MarginMode      string `json:"marginMode"`
	ClientTimestamp int64  `json:"clientTimestamp"`
	Notes           string `json:"notes,omitempty"`
}

// writeOverheadFillRow 模拟成交明细字段。
type writeOverheadFillRow struct {
	FillID     string `json:"fillID"`
	MakerOrder string `json:"makerOrder"`
	TakerOrder string `json:"takerOrder"`
	Price      string `json:"price"`
	Qty        string `json:"qty"`
	Fee        string `json:"fee"`
}

// writeOverheadRecord 模拟生产 MarketMutationEnvelope 的接口集合与 JSON 体积（~2.5KB / ~5KB）。
type writeOverheadRecord struct {
	*entity.Model
	SchemaVersion           uint16                  `json:"schemaVersion"`
	MutationID              string                  `json:"mutationID"`
	CommandType             string                  `json:"commandType"`
	MarketID                uint                    `json:"marketID"`
	MarketCode              string                  `json:"marketCode"`
	MarketVersion           uint64                  `json:"marketVersion"`
	AcceptedOwnerID         string                  `json:"acceptedOwnerID"`
	AcceptedOwnerGeneration uint64                  `json:"acceptedOwnerGeneration"`
	CommandSequence         uint64                  `json:"commandSequence"`
	TraceID                 string                  `json:"traceID"`
	OccurredAt              time.Time               `json:"occurredAt"`
	PrimaryOrderID          string                  `json:"primaryOrderID"`
	Orders                  []writeOverheadOrderRow `json:"orders"`
	Fills                   []writeOverheadFillRow  `json:"fills,omitempty"`
	Checksum                string                  `json:"checksum"`
	ExtraPadding            string                  `json:"extraPadding,omitempty"`
	localKey                string
}

// NewModel 初始化嵌入的 entity.Model。
func (r *writeOverheadRecord) NewModel() {
	if r.Model == nil {
		r.Model = entity.NewModel()
	}
}

// GetLocalKey 返回与生产一致的定长序列本地键格式。
func (r *writeOverheadRecord) GetLocalKey() string {
	if r.localKey != "" {
		return r.localKey
	}
	md := sha256.Sum256([]byte(r.MarketCode))
	ud := sha256.Sum256([]byte(r.MutationID))
	return fmt.Sprintf("mutation/%s/%020d/%s", hex.EncodeToString(md[:16]), r.CommandSequence, hex.EncodeToString(ud[:16]))
}

// IsSyncAfterDelete 与生产 MarketMutationEnvelope 一致，允许远端同步确认后删除本地副本。
func (*writeOverheadRecord) IsSyncAfterDelete() bool { return true }

var (
	benchMarketHex = func() string {
		s := sha256.Sum256([]byte("BTCUSDT"))
		return hex.EncodeToString(s[:16])
	}()
	benchExtraPad2500 = func() string {
		buf := make([]byte, 1200)
		for i := range buf {
			buf[i] = 'a' + byte(i%26)
		}
		return string(buf)
	}()
	benchExtraPad5000 = func() string {
		buf := make([]byte, 3800)
		for i := range buf {
			buf[i] = 'a' + byte(i%26)
		}
		return string(buf)
	}()
)

func newWriteOverheadRecord(seq uint64, extraPad string) *writeOverheadRecord {
	mutID := fmt.Sprintf("mut-%020d", seq)
	ordID := fmt.Sprintf("ord-%020d", seq)
	ud := sha256.Sum256([]byte(mutID))
	now := time.Now().UTC()
	m := entity.NewModel()
	m.SetCreatedAt(now)
	m.SetUpdatedAt(now)
	return &writeOverheadRecord{
		Model:                   m,
		SchemaVersion:           1,
		MutationID:              mutID,
		CommandType:             "ACCEPT",
		MarketID:                1,
		MarketCode:              "BTCUSDT",
		MarketVersion:           1,
		AcceptedOwnerID:         "trades-async-a",
		AcceptedOwnerGeneration: 7,
		CommandSequence:         seq,
		TraceID:                 fmt.Sprintf("trace-%020d", seq),
		OccurredAt:              now,
		PrimaryOrderID:          ordID,
		Orders: []writeOverheadOrderRow{
			{
				OrderID:         ordID,
				ClientOrderID:   fmt.Sprintf("cid-%020d", seq),
				UserID:          882914938714693,
				MarketID:        1,
				MarketCode:      "BTCUSDT",
				Side:            "BUY",
				OrderType:       "LIMIT",
				TimeInForce:     "GTC",
				Price:           "95123.45",
				Quantity:        "0.015",
				FilledQty:       "0.005",
				RemainingQty:    "0.010",
				Status:          "PARTIALLY_FILLED",
				PositionSide:    "LONG",
				Leverage:        20,
				MarginMode:      "CROSS",
				ClientTimestamp: now.UnixMilli(),
			},
			{
				OrderID:         fmt.Sprintf("mkr-%020d", seq),
				ClientOrderID:   fmt.Sprintf("mcid-%020d", seq),
				UserID:          882914938714001,
				MarketID:        1,
				MarketCode:      "BTCUSDT",
				Side:            "SELL",
				OrderType:       "LIMIT",
				TimeInForce:     "GTX",
				Price:           "95123.45",
				Quantity:        "1.000",
				FilledQty:       "0.005",
				RemainingQty:    "0.995",
				Status:          "PARTIALLY_FILLED",
				PositionSide:    "SHORT",
				Leverage:        20,
				MarginMode:      "CROSS",
				ClientTimestamp: now.UnixMilli(),
			},
		},
		Fills: []writeOverheadFillRow{
			{
				FillID:     fmt.Sprintf("fill-%020d", seq),
				MakerOrder: fmt.Sprintf("mkr-%020d", seq),
				TakerOrder: ordID,
				Price:      "95123.45",
				Qty:        "0.005",
				Fee:        "0.00023",
			},
		},
		Checksum:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		ExtraPadding: extraPad,
		localKey:     fmt.Sprintf("mutation/%s/%020d/%s", benchMarketHex, seq, hex.EncodeToString(ud[:16])),
	}
}

func productionAlignedBadgerConfig(path string, autoSync bool) BadgerDBConfig {
	cfg := DefaultProductionConfig(path)
	cfg.SyncWrites = true
	cfg.DetectConflicts = true
	cfg.CorruptionPolicy = CorruptionPolicyFail
	cfg.ValueThreshold = 4 << 10
	cfg.MemTableSize = 32 << 20
	cfg.NumMemtables = 3
	cfg.BaseTableSize = 16 << 20
	cfg.NumLevelZeroTables = 10
	cfg.NumLevelZeroStall = 20
	cfg.NumCompactors = 4
	cfg.DisableCompression = true
	cfg.DisableBlockCache = true
	cfg.DisableIndexCache = false
	cfg.IndexCacheSize = 32 << 20
	cfg.EnableLogger = false
	cfg.AutoSync = autoSync
	cfg.SyncBatchSize = 512
	cfg.SyncFlushThreshold = 32
	cfg.SyncMaxCollectDelay = 20 * time.Millisecond
	cfg.SyncBacklogDrainDelay = 0
	return cfg
}

func productionAlignedReliableConfig(path string, autoSync bool, withDisposition bool) ReliableWriteStoreConfig {
	bcfg := productionAlignedBadgerConfig(path, autoSync)
	admission := WriteAdmissionConfig{
		MaxConcurrent:      500,
		AcquireTimeout:     2 * time.Second,
		SoftPending:        10_000,
		HardPending:        50_000,
		MaxBacklogDuration: 30 * time.Second,
		HardDiskBytes:      1 << 30,
	}
	if !autoSync {
		// 仅关闭 AutoSync 的纯前台基准放宽 pending 计数上限，避免 3s 基准触发背压中断；可靠刷盘与磁盘上限保持不变。
		admission.SoftPending = 0
		admission.HardPending = 0
	}
	if withDisposition {
		bcfg.WriteBehindFailure = &WriteBehindFailurePolicy{
			StoreID:            "write-overhead-bench",
			MaxAttempts:        3,
			MaxElapsed:         5 * time.Minute,
			MinRetryInterval:   time.Second,
			MaxRetryInterval:   10 * time.Second,
			HandlerMaxAttempts: 4,
			HandlerTimeout:     2 * time.Second,
			HandlerWorkers:     2,
			ScanLimit:          128,
		}
	}
	return ReliableWriteStoreConfig{
		BasePath: path,
		Badger:   bcfg,
		Batch: BatchCommitConfig{
			MaxBatch:      128,
			CollectWindow: time.Millisecond,
			QueueCapacity: 1024,
		},
		Admission:    admission,
		CloseTimeout: 10 * time.Second,
	}
}

func openRawAlignedBadger(tb testing.TB, dir string) *badger.DB {
	tb.Helper()
	opts := badger.DefaultOptions(dir).
		WithLogger(nil).
		WithSyncWrites(true).
		WithDetectConflicts(true).
		WithNumVersionsToKeep(1).
		WithCompactL0OnClose(true).
		WithValueLogFileSize(64 << 20).
		WithMemTableSize(32 << 20).
		WithNumMemtables(3).
		WithBaseTableSize(16 << 20).
		WithNumLevelZeroTables(10).
		WithNumLevelZeroTablesStall(20).
		WithNumCompactors(4).
		WithValueThreshold(4 << 10).
		WithCompression(options.None).
		WithBlockCacheSize(0).
		WithIndexCacheSize(32 << 20)
	opts.TableSizeMultiplier = 1
	db, err := badger.Open(opts)
	if err != nil {
		tb.Fatalf("open raw badger: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

type fastConfirmOverheadTarget struct {
	confirmed atomic.Int64
	calls     atomic.Int64
}

func (t *fastConfirmOverheadTarget) SyncBatch(_ context.Context, items []*SyncQueueItem[writeOverheadRecord]) (*WriteBehindResult, error) {
	keys := make([]string, len(items))
	for i, it := range items {
		keys[i] = it.Key
	}
	t.calls.Add(1)
	t.confirmed.Add(int64(len(keys)))
	return &WriteBehindResult{ConfirmedKeys: keys}, nil
}

func (t *fastConfirmOverheadTarget) OrderingGroup(item *SyncQueueItem[writeOverheadRecord]) (string, error) {
	return fmt.Sprintf("%d", item.Item.CommandSequence%64), nil
}

func (t *fastConfirmOverheadTarget) HandleFailure(_ context.Context, f WriteBehindFailure[writeOverheadRecord]) (WriteBehindDecision, error) {
	return WriteBehindDecision{
		ID:          f.Record.ID,
		Version:     f.Record.Snapshot.UpdatedAt,
		Fingerprint: f.Record.Fingerprint,
		Action:      WriteBehindPause,
		Scope:       WriteBehindScopeKey,
		Outcome:     WriteBehindStillUnknown,
	}, nil
}

func openOverheadStore(tb testing.TB, autoSync bool, withDisposition bool) (*ReliableWriteStore[writeOverheadRecord], *fastConfirmOverheadTarget) {
	tb.Helper()
	base := tb.TempDir()
	cfg := productionAlignedReliableConfig(base, autoSync, withDisposition)
	store, _, err := NewReliableWriteStore[writeOverheadRecord](
		ServiceIdentity{ServiceName: "trades", DataCenterID: 1, MachineID: 1},
		cfg,
	)
	if err != nil {
		tb.Fatalf("NewReliableWriteStore: %v", err)
	}
	target := &fastConfirmOverheadTarget{}
	if withDisposition {
		if err := store.UseWriteBehindWithFailureHandler(target, target); err != nil {
			tb.Fatalf("UseWriteBehindWithFailureHandler: %v", err)
		}
	} else {
		if err := store.UseWriteBehind(target); err != nil {
			tb.Fatalf("UseWriteBehind: %v", err)
		}
	}
	tb.Cleanup(func() {
		_ = store.Close(context.Background())
		_ = CloseSharedManager(store.config.BasePath)
	})
	return store, target
}

func pctLatency(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// BenchmarkWriteOverhead_ControlA_RawUpdate_Batch128 对照原生 Badger v4 db.Update（SyncWrites=true, Batch128）。
func BenchmarkWriteOverhead_ControlA_RawUpdate_Batch128(b *testing.B) {
	runRawUpdateBench(b, benchExtraPad2500)
}

// BenchmarkWriteOverhead_ControlA_RawUpdate_Batch128_5KB 对照 5KB 跨 ValueThreshold 载荷的原生 db.Update。
func BenchmarkWriteOverhead_ControlA_RawUpdate_Batch128_5KB(b *testing.B) {
	runRawUpdateBench(b, benchExtraPad5000)
}

func runRawUpdateBench(b *testing.B, extraPad string) {
	db := openRawAlignedBadger(b, b.TempDir())
	sample := newWriteOverheadRecord(1, extraPad)
	valBytes, err := corejson.Marshal(sample)
	if err != nil {
		b.Fatal(err)
	}
	const batchSize = 128
	keys := make([][]byte, batchSize)
	for i := range batchSize {
		keys[i] = []byte(newWriteOverheadRecord(uint64(i+1), extraPad).GetLocalKey())
	}
	var latMs []float64
	b.ReportAllocs()
	b.ResetTimer()
	var seq uint64
	for offset := 0; offset < b.N; offset += batchSize {
		n := batchSize
		if rem := b.N - offset; rem < n {
			n = rem
		}
		start := time.Now()
		err := db.Update(func(txn *badger.Txn) error {
			for i := range n {
				seq++
				if err := txn.Set(keys[i], valBytes); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		latMs = append(latMs, float64(time.Since(start))/float64(time.Millisecond))
		for i := range n {
			keys[i] = []byte(fmt.Sprintf("mutation/%s/%020d/%032x", benchMarketHex, seq+uint64(i+1), seq+uint64(i+1)))
		}
	}
	b.StopTimer()
	sort.Float64s(latMs)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "orders/s")
	b.ReportMetric(pctLatency(latMs, 0.50), "p50_ms")
	b.ReportMetric(pctLatency(latMs, 0.99), "p99_ms")
	b.ReportMetric(float64(len(valBytes)), "val_bytes")
}

// BenchmarkWriteOverhead_ControlB_RawWriteBatch_Batch128 对照原生 Badger v4 WriteBatch 吞吐上限。
func BenchmarkWriteOverhead_ControlB_RawWriteBatch_Batch128(b *testing.B) {
	db := openRawAlignedBadger(b, b.TempDir())
	sample := newWriteOverheadRecord(1, benchExtraPad2500)
	valBytes, err := corejson.Marshal(sample)
	if err != nil {
		b.Fatal(err)
	}
	const batchSize = 128
	var latMs []float64
	b.ReportAllocs()
	b.ResetTimer()
	var seq uint64
	for offset := 0; offset < b.N; offset += batchSize {
		n := batchSize
		if rem := b.N - offset; rem < n {
			n = rem
		}
		batchKeys := make([][]byte, n)
		for i := range n {
			seq++
			batchKeys[i] = []byte(fmt.Sprintf("mutation/%s/%020d/%032x", benchMarketHex, seq, seq))
		}
		start := time.Now()
		wb := db.NewWriteBatch()
		for i := range n {
			if err := wb.Set(batchKeys[i], valBytes); err != nil {
				b.Fatal(err)
			}
		}
		if err := wb.Flush(); err != nil {
			b.Fatal(err)
		}
		latMs = append(latMs, float64(time.Since(start))/float64(time.Millisecond))
	}
	b.StopTimer()
	sort.Float64s(latMs)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "orders/s")
	b.ReportMetric(pctLatency(latMs, 0.50), "p50_ms")
	b.ReportMetric(pctLatency(latMs, 0.99), "p99_ms")
}

// BenchmarkWriteOverhead_CorePlain_Batch128_NoSync 测试关闭 AutoSync 时 Core SaveBatch(128) 纯前台吞吐。
func BenchmarkWriteOverhead_CorePlain_Batch128_NoSync(b *testing.B) {
	runCoreBatchBench(b, false, benchExtraPad2500)
}

// BenchmarkWriteOverhead_CorePlain_Batch128_NoSync_5KB 测试 5KB 载荷关闭 AutoSync 时纯前台吞吐。
func BenchmarkWriteOverhead_CorePlain_Batch128_NoSync_5KB(b *testing.B) {
	runCoreBatchBench(b, false, benchExtraPad5000)
}

// BenchmarkWriteOverhead_CorePlain_Batch128_AutoSync 测试对齐生产的 AutoSync=true + IsSyncAfterDelete 批写吞吐。
func BenchmarkWriteOverhead_CorePlain_Batch128_AutoSync(b *testing.B) {
	runCoreBatchBench(b, true, benchExtraPad2500)
}

// BenchmarkWriteOverhead_CorePlain_Batch128_AutoSync_5KB 测试 5KB 载荷 AutoSync=true 批写吞吐。
func BenchmarkWriteOverhead_CorePlain_Batch128_AutoSync_5KB(b *testing.B) {
	runCoreBatchBench(b, true, benchExtraPad5000)
}

func runCoreBatchBench(b *testing.B, autoSync bool, extraPad string) {
	store, _ := openOverheadStore(b, autoSync, false)
	ctx := context.Background()
	const batchSize = 128
	var latMs []float64
	batches := make([][]*writeOverheadRecord, 0, (b.N+batchSize-1)/batchSize)
	var seq uint64
	for offset := 0; offset < b.N; offset += batchSize {
		n := batchSize
		if rem := b.N - offset; rem < n {
			n = rem
		}
		batch := make([]*writeOverheadRecord, n)
		for i := range n {
			seq++
			batch[i] = newWriteOverheadRecord(seq, extraPad)
		}
		batches = append(batches, batch)
	}
	beforeVer := store.db.manager.db.MaxVersion()
	b.ReportAllocs()
	b.ResetTimer()
	for _, batch := range batches {
		start := time.Now()
		res, err := store.SaveBatch(ctx, batch)
		if err != nil {
			b.Fatal(err)
		}
		if res.Committed != len(batch) {
			b.Fatalf("committed=%d want=%d", res.Committed, len(batch))
		}
		latMs = append(latMs, float64(time.Since(start))/float64(time.Millisecond))
	}
	b.StopTimer()
	txns := store.db.manager.db.MaxVersion() - beforeVer
	sort.Float64s(latMs)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "orders/s")
	b.ReportMetric(pctLatency(latMs, 0.50), "p50_ms")
	b.ReportMetric(pctLatency(latMs, 0.99), "p99_ms")
	b.ReportMetric(float64(txns), "badger_txns")
	if autoSync {
		deadline := time.Now().Add(15 * time.Second)
		for store.Metrics().Pending > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
}

// BenchmarkWriteOverhead_CorePlain_C256_NoSync 测试 256 并发单条 Save（AutoSync=false）。
func BenchmarkWriteOverhead_CorePlain_C256_NoSync(b *testing.B) {
	runCoreConcurrentSaveBench(b, 256, false, false)
}

// BenchmarkWriteOverhead_CorePlain_C256_AutoSync 测试 256 并发单条 Save（AutoSync=true）。
func BenchmarkWriteOverhead_CorePlain_C256_AutoSync(b *testing.B) {
	runCoreConcurrentSaveBench(b, 256, true, false)
}

// BenchmarkWriteOverhead_CoreDisposition_C64_AutoSync 回归校验有界失败处置模式无退化。
func BenchmarkWriteOverhead_CoreDisposition_C64_AutoSync(b *testing.B) {
	runCoreConcurrentSaveBench(b, 64, true, true)
}

func runCoreConcurrentSaveBench(b *testing.B, concurrency int, autoSync bool, withDisposition bool) {
	store, _ := openOverheadStore(b, autoSync, withDisposition)
	ctx := context.Background()
	items := make([]*writeOverheadRecord, b.N)
	for i := range b.N {
		items[i] = newWriteOverheadRecord(uint64(i+1), benchExtraPad2500)
	}
	var next atomic.Int64
	latChunks := make([][]float64, concurrency)
	beforeVer := store.db.manager.db.MaxVersion()
	b.ReportAllocs()
	b.ResetTimer()
	var wg sync.WaitGroup
	for w := range concurrency {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var local []float64
			for {
				idx := int(next.Add(1) - 1)
				if idx >= b.N {
					break
				}
				start := time.Now()
				if err := store.Save(ctx, items[idx]); err != nil {
					b.Errorf("Save[%d]: %v", idx, err)
					return
				}
				local = append(local, float64(time.Since(start))/float64(time.Millisecond))
			}
			latChunks[worker] = local
		}(w)
	}
	wg.Wait()
	b.StopTimer()
	txns := store.db.manager.db.MaxVersion() - beforeVer
	var all []float64
	for _, c := range latChunks {
		all = append(all, c...)
	}
	sort.Float64s(all)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "orders/s")
	b.ReportMetric(pctLatency(all, 0.50), "p50_ms")
	b.ReportMetric(pctLatency(all, 0.99), "p99_ms")
	b.ReportMetric(float64(txns), "badger_txns")
	if autoSync {
		deadline := time.Now().Add(20 * time.Second)
		for store.Metrics().Pending > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
}

// TestWriteOverheadProfileComparison 仅在 CORE_WRITE_OVERHEAD_PROFILE=1 下运行固定规模剖面对比，
// 配合 -cpuprofile / -memprofile / strace 定位每项开销占比；默认 go test 跳过。
func TestWriteOverheadProfileComparison(t *testing.T) {
	if os.Getenv("CORE_WRITE_OVERHEAD_PROFILE") != "1" {
		t.Skip("设置 CORE_WRITE_OVERHEAD_PROFILE=1 显式运行写入开销剖面")
	}
	scenario := os.Getenv("CORE_WRITE_OVERHEAD_SCENARIO")
	const total = 12800
	const batchSize = 128
	if scenario == "" || scenario == "raw" {
		db := openRawAlignedBadger(t, t.TempDir())
		valBytes, err := corejson.Marshal(newWriteOverheadRecord(1, benchExtraPad2500))
		if err != nil {
			t.Fatal(err)
		}
		var lat []float64
		startAll := time.Now()
		for off := 0; off < total; off += batchSize {
			keys := make([][]byte, batchSize)
			for i := range batchSize {
				seq := uint64(off + i + 1)
				keys[i] = []byte(fmt.Sprintf("mutation/%s/%020d/%032x", benchMarketHex, seq, seq))
			}
			s := time.Now()
			if err := db.Update(func(txn *badger.Txn) error {
				for _, k := range keys {
					if err := txn.Set(k, valBytes); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			lat = append(lat, float64(time.Since(s))/float64(time.Millisecond))
		}
		dur := time.Since(startAll)
		sort.Float64s(lat)
		t.Logf("SCENARIO=raw total=%d valBytes=%d dur=%.3fs orders/s=%.0f p50=%.2fms p95=%.2fms p99=%.2fms",
			total, len(valBytes), dur.Seconds(), float64(total)/dur.Seconds(),
			pctLatency(lat, 0.50), pctLatency(lat, 0.95), pctLatency(lat, 0.99))
	}
	runBatchScenario := func(name string, autoSync bool) {
		if scenario != "" && scenario != name {
			return
		}
		store, target := openOverheadStore(t, autoSync, false)
		batches := make([][]*writeOverheadRecord, total/batchSize)
		for bi := range batches {
			batch := make([]*writeOverheadRecord, batchSize)
			for i := range batchSize {
				batch[i] = newWriteOverheadRecord(uint64(bi*batchSize+i+1), benchExtraPad2500)
			}
			batches[bi] = batch
		}
		beforeVer := store.db.manager.db.MaxVersion()
		var lat []float64
		startAll := time.Now()
		for _, batch := range batches {
			s := time.Now()
			if _, err := store.SaveBatch(context.Background(), batch); err != nil {
				t.Fatal(err)
			}
			lat = append(lat, float64(time.Since(s))/float64(time.Millisecond))
		}
		dur := time.Since(startAll)
		if autoSync {
			deadline := time.Now().Add(20 * time.Second)
			for store.Metrics().Pending > 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
		}
		m := store.Metrics()
		txns := store.db.manager.db.MaxVersion() - beforeVer
		sort.Float64s(lat)
		t.Logf("SCENARIO=%s total=%d dur=%.3fs orders/s=%.0f p50=%.2fms p95=%.2fms p99=%.2fms txns=%d fg_attempts=%d fg_commit=%v fg_lock=%v cfm_attempts=%d cfm_commit=%v cfm_lock=%v synced=%d target_calls=%d",
			name, total, dur.Seconds(), float64(total)/dur.Seconds(),
			pctLatency(lat, 0.50), pctLatency(lat, 0.95), pctLatency(lat, 0.99),
			txns,
			m.Sync.ForegroundLocal.Attempts, m.Sync.ForegroundLocal.CommitDuration, m.Sync.ForegroundLocal.LockWait,
			m.Sync.ConfirmationLocal.Attempts, m.Sync.ConfirmationLocal.CommitDuration, m.Sync.ConfirmationLocal.LockWait,
			m.Sync.SyncedItems, target.calls.Load())
	}
	runBatchScenario("batch128_nosync", false)
	runBatchScenario("batch128_autosync", true)
	if scenario == "" || scenario == "c256_autosync" {
		store, target := openOverheadStore(t, true, false)
		items := make([]*writeOverheadRecord, total)
		for i := range total {
			items[i] = newWriteOverheadRecord(uint64(i+1), benchExtraPad2500)
		}
		beforeVer := store.db.manager.db.MaxVersion()
		var next atomic.Int64
		latChunks := make([][]float64, 256)
		startAll := time.Now()
		var wg sync.WaitGroup
		for w := range 256 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				var local []float64
				for {
					idx := int(next.Add(1) - 1)
					if idx >= total {
						break
					}
					s := time.Now()
					if err := store.Save(context.Background(), items[idx]); err != nil {
						t.Errorf("Save[%d]: %v", idx, err)
						return
					}
					local = append(local, float64(time.Since(s))/float64(time.Millisecond))
				}
				latChunks[worker] = local
			}(w)
		}
		wg.Wait()
		dur := time.Since(startAll)
		deadline := time.Now().Add(20 * time.Second)
		for store.Metrics().Pending > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		m := store.Metrics()
		txns := store.db.manager.db.MaxVersion() - beforeVer
		var all []float64
		for _, c := range latChunks {
			all = append(all, c...)
		}
		sort.Float64s(all)
		t.Logf("SCENARIO=c256_autosync total=%d dur=%.3fs orders/s=%.0f p50=%.2fms p95=%.2fms p99=%.2fms txns=%d batches=%d max_batch=%d fg_attempts=%d fg_commit=%v fg_lock=%v adm_dur=%v q_wait=%v cfm_attempts=%d cfm_commit=%v cfm_lock=%v synced=%d target_calls=%d",
			total, dur.Seconds(), float64(total)/dur.Seconds(),
			pctLatency(all, 0.50), pctLatency(all, 0.95), pctLatency(all, 0.99),
			txns, m.Batch.Batches, m.Batch.MaxBatchSize,
			m.Sync.ForegroundLocal.Attempts, m.Sync.ForegroundLocal.CommitDuration, m.Sync.ForegroundLocal.LockWait,
			m.Admission.TotalDuration, m.Batch.TotalQueueWaitDuration,
			m.Sync.ConfirmationLocal.Attempts, m.Sync.ConfirmationLocal.CommitDuration, m.Sync.ConfirmationLocal.LockWait,
			m.Sync.SyncedItems, target.calls.Load())
	}
}
