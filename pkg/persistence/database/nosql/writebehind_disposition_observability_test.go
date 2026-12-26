// 本文件验证 WriteBehind 失败处置 O(1) 状态计数、非静默脱敏告警/诊断元数据保留与 ErrTxnTooBig 折半重试。
package nosql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/logx"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func captureDispositionLogs(t *testing.T) *lockedLogBuffer {
	t.Helper()
	buf := &lockedLogBuffer{}
	prev := logx.Reset()
	logx.SetWriter(logx.NewWriter(buf))
	t.Cleanup(func() {
		logx.Reset()
		if prev != nil {
			logx.SetWriter(prev)
		}
	})
	return buf
}

func verifyDispositionO1MatchesScan(t *testing.T, store *ReliableWriteStore[testFund]) {
	t.Helper()
	scan, err := store.WriteBehindDispositionMetrics()
	require.NoError(t, err)
	syncMetrics := store.Metrics().Sync
	require.Equal(t, scan.Paused, syncMetrics.DispositionPaused, "DispositionPaused 与全量扫描不一致")
	require.Equal(t, scan.Unknown, syncMetrics.DispositionUnknown, "DispositionUnknown 与全量扫描不一致")
	require.Equal(t, scan.HandedOff, syncMetrics.DispositionHandedOff, "DispositionHandedOff 与全量扫描不一致")
}

// awaitPausedIdle 等待 O(1) 计数、扫描计数、回调退出（HandlerActive==0）及可选暂停日志全部就绪，
// 避免在事务提交后、emitDispositionEvent 写日志与 activeIDs 清理前产生断言或日志重置竞态。
func awaitPausedIdle(t *testing.T, store *ReliableWriteStore[testFund], count int, logs *lockedLogBuffer) {
	t.Helper()
	require.Eventually(t, func() bool {
		if store.Metrics().Sync.DispositionPaused != count {
			return false
		}
		m, err := store.WriteBehindDispositionMetrics()
		if err != nil || m.Paused != count || m.HandlerActive != 0 {
			return false
		}
		if logs != nil && !strings.Contains(logs.String(), "write_behind_disposition_paused") {
			return false
		}
		return true
	}, 3*time.Second, 5*time.Millisecond)
}

func newObservabilityStore(
	t *testing.T,
	path string,
	target *failureTestTarget,
	independentGroups int,
	overrides ...func(*BadgerDBConfig),
) *ReliableWriteStore[testFund] {
	t.Helper()
	cfg := DefaultProductionConfig(path)
	cfg.AutoSync = false
	cfg.EnableLogger = false
	cfg.SyncBatchSize = 8
	cfg.WriteBehindFailure = failureTestPolicy()
	cfg.WriteBehindFailure.ScanLimit = 16
	for _, override := range overrides {
		override(&cfg)
	}
	store, _, err := NewReliableWriteStore[testFund](ServiceIdentity{ServiceName: "wb-observability-test"}, ReliableWriteStoreConfig{
		BasePath: path,
		Badger:   cfg,
	})
	require.NoError(t, err)
	if independentGroups > 0 {
		require.NoError(t, store.UseWriteBehindWithFailureHandlerOptions(target, target, WriteBehindExecutionOptions{IndependentGroups: independentGroups}))
	} else {
		require.NoError(t, store.UseWriteBehindWithFailureHandler(target, target))
	}
	t.Cleanup(func() {
		_ = store.Close(context.Background())
		_ = CloseSharedManager(store.config.BasePath)
	})
	return store
}

// TestDispositionO1CountersMatchScanAcrossFullLifecycle 验证串行与独立组双模式下，
// O(1) 状态计数在全生命周期迁移、回滚、重开恢复与旧 pending 导入后均与扫描口径严格一致，且 Metrics() 不持 storageMu 也不扫描 Badger。
func TestDispositionO1CountersMatchScanAcrossFullLifecycle(t *testing.T) {
	t.Run("plain_mode_always_zero", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		store, _, err := NewReliableWriteStore[testFund](ServiceIdentity{ServiceName: "wb-plain-zero"}, ReliableWriteStoreConfig{BasePath: path, Badger: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close(context.Background()); _ = CloseSharedManager(store.config.BasePath) })
		require.NoError(t, store.UseWriteBehind(&boundedFundTarget{confirm: 4}))
		require.NoError(t, store.Save(context.Background(), newFund("plain-u", "g", 1)))
		m := store.Metrics().Sync
		require.Zero(t, m.DispositionPaused)
		require.Zero(t, m.DispositionUnknown)
		require.Zero(t, m.DispositionHandedOff)
	})

	for _, tc := range []struct {
		name        string
		independent int
	}{
		{name: "serial", independent: 0},
		{name: "independent_groups", independent: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var failFirst atomic.Bool
			failFirst.Store(true)
			target := &failureTestTarget{
				sync: func(_ context.Context, items []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
					if failFirst.Load() {
						return nil, errors.New("模拟结果未知")
					}
					keys := make([]string, 0, len(items))
					for _, item := range items {
						keys = append(keys, item.Key)
					}
					return &WriteBehindResult{ConfirmedKeys: keys}, nil
				},
				handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
					return failureDecision(f, WriteBehindPause), nil
				},
			}
			path := t.TempDir()
			store := newObservabilityStore(t, path, target, tc.independent)
			verifyDispositionO1MatchesScan(t, store)

			// 写入 2 条不同组记录：u1 进入 Pause -> Retry -> Pause -> Handoff -> Release；u2 进入 Pause -> Confirm。
			require.NoError(t, store.Save(context.Background(), newFund("u1", "g1", 1)))
			require.NoError(t, store.Save(context.Background(), newFund("u2", "g2", 1)))
			verifyDispositionO1MatchesScan(t, store)

			_, err := store.ForceSyncBatch(context.Background(), 4)
			require.Error(t, err)
			awaitPausedIdle(t, store, 2, nil)
			verifyDispositionO1MatchesScan(t, store)

			// 持有 storageMu 时 Metrics() 仍能 O(1) 返回且不触发任何 Badger 扫描。
			var observerCalls atomic.Int32
			store.db.disposition.selectionObserver = func(string, badger.IteratorOptions, time.Duration, time.Duration) {
				observerCalls.Add(1)
			}
			store.db.disposition.storageMu.Lock()
			heldMetrics := store.Metrics().Sync
			store.db.disposition.storageMu.Unlock()
			store.db.disposition.selectionObserver = nil
			require.Equal(t, 2, heldMetrics.DispositionPaused)
			require.Zero(t, observerCalls.Load())

			records, _, err := store.ListWriteBehindFailures("", 16)
			require.NoError(t, err)
			var r1, r2 WriteBehindFailureRecord[testFund]
			for _, rec := range records {
				if rec.Snapshot.Item.UserID == "u1" {
					r1 = rec
				} else if rec.Snapshot.Item.UserID == "u2" {
					r2 = rec
				}
			}
			require.NotEmpty(t, r1.ID)
			require.NotEmpty(t, r2.ID)

			// 注入事务回滚，验证 O(1) 计数绝不漂移。
			injectedErr := errors.New("模拟回滚")
			err = store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				tmp := r1
				tmp.State = WriteBehindUnknown
				if e := store.db.saveDisposition(txn, &tmp); e != nil {
					return e
				}
				return injectedErr
			})
			require.ErrorIs(t, err, injectedErr)
			verifyDispositionO1MatchesScan(t, store)

			// u1: Paused -> Retrying -> 重新确认未知 -> Paused
			retryDec := failureDecision(WriteBehindFailure[testFund]{Record: r1}, WriteBehindRetry)
			retryDec.Outcome = WriteBehindNotCommitted
			retryDec.RetryAfter = 50 * time.Millisecond
			require.NoError(t, store.ApplyWriteBehindDecision(context.Background(), retryDec))
			require.Equal(t, 1, store.Metrics().Sync.DispositionPaused)
			verifyDispositionO1MatchesScan(t, store)

			time.Sleep(70 * time.Millisecond)
			_, err = store.ForceSyncBatch(context.Background(), 4)
			require.Error(t, err)
			awaitPausedIdle(t, store, 2, nil)
			verifyDispositionO1MatchesScan(t, store)

			// 刷新最新记录并执行 u1 Handoff（含幂等重放），u2 Confirm（含幂等重放）。
			records, _, err = store.ListWriteBehindFailures("", 16)
			require.NoError(t, err)
			for _, rec := range records {
				if rec.Snapshot.Item.UserID == "u1" {
					r1 = rec
				} else if rec.Snapshot.Item.UserID == "u2" {
					r2 = rec
				}
			}
			app, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithSyncWrites(true))
			require.NoError(t, err)
			defer app.Close()
			handoffDec := failureDecision(WriteBehindFailure[testFund]{Record: r1}, WriteBehindHandoff)
			handoffDec.Receipt = durableTestReceipt(t, app, WriteBehindFailure[testFund]{Record: r1})
			require.NoError(t, store.ApplyWriteBehindDecision(context.Background(), handoffDec))
			require.NoError(t, store.ApplyWriteBehindDecision(context.Background(), handoffDec))
			require.Equal(t, 1, store.Metrics().Sync.DispositionPaused)
			require.Equal(t, 1, store.Metrics().Sync.DispositionHandedOff)
			verifyDispositionO1MatchesScan(t, store)

			confirmDec := failureDecision(WriteBehindFailure[testFund]{Record: r2}, WriteBehindConfirm)
			confirmDec.Outcome = WriteBehindCommitted
			require.NoError(t, store.ApplyWriteBehindDecision(context.Background(), confirmDec))
			require.NoError(t, store.ApplyWriteBehindDecision(context.Background(), confirmDec))
			require.Equal(t, 0, store.Metrics().Sync.DispositionPaused)
			require.Equal(t, 1, store.Metrics().Sync.DispositionHandedOff)
			verifyDispositionO1MatchesScan(t, store)

			// 写入 u3 并人为置为 InFlight（模拟崩溃残留）与 u4 置为 Paused，随后关库重开验证恢复计数。
			require.NoError(t, store.Save(context.Background(), newFund("u3", "g3", 1)))
			require.NoError(t, store.Save(context.Background(), newFund("u4", "g4", 1)))
			records, _, err = store.ListWriteBehindFailures("", 16)
			require.NoError(t, err)
			require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				for _, rec := range records {
					if rec.Snapshot == nil || rec.Snapshot.Item == nil {
						continue
					}
					if rec.Snapshot.Item.UserID == "u3" {
						rec.State = WriteBehindInFlight
						if e := store.db.saveDisposition(txn, &rec); e != nil {
							return e
						}
					} else if rec.Snapshot.Item.UserID == "u4" {
						markDispositionPaused(&rec, "application_paused", time.Now().UTC())
						if e := store.db.saveDisposition(txn, &rec); e != nil {
							return e
						}
					}
				}
				return nil
			}))
			verifyDispositionO1MatchesScan(t, store)

			// 重开前强制结束原 store（仍存在未解决 pending，允许返回 PendingSyncError）。
			_ = store.Close(context.Background())
			require.NoError(t, CloseSharedManager(store.config.BasePath))

			reopened := newObservabilityStore(t, path, target, tc.independent)
			require.Equal(t, 1, reopened.Metrics().Sync.DispositionPaused)
			require.Equal(t, 1, reopened.Metrics().Sync.DispositionUnknown)
			require.Equal(t, 1, reopened.Metrics().Sync.DispositionHandedOff)
			verifyDispositionO1MatchesScan(t, reopened)

			// Release u1 后 HandedOff 归零。
			releaseDec := failureDecision(WriteBehindFailure[testFund]{Record: r1}, WriteBehindRelease)
			releaseDec.Outcome = WriteBehindOrderingReleased
			require.NoError(t, reopened.ApplyWriteBehindDecision(context.Background(), releaseDec))
			require.Zero(t, reopened.Metrics().Sync.DispositionHandedOff)
			verifyDispositionO1MatchesScan(t, reopened)
		})
	}

	t.Run("legacy_pending_imported_as_unknown", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.SyncBatchSize = 4
		legacyDB, err := NewSharedBadgerDB[testFund](path, cfg)
		require.NoError(t, err)
		require.NoError(t, legacyDB.UseWriteBehind(&boundedFundTarget{confirm: 4}))
		require.NoError(t, legacyDB.Set(newFund("legacy-u", "g", 1), 0))
		_ = legacyDB.Close()
		require.NoError(t, CloseSharedManager(path))

		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New("unused")
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				return failureDecision(f, WriteBehindPause), nil
			},
		}
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 16
		reopened, err := NewSharedBadgerDB[testFund](path, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close(); _ = CloseSharedManager(path) })
		require.NoError(t, reopened.UseWriteBehindWithFailureHandler(target, target))
		require.Equal(t, 1, reopened.GetSyncMetrics().DispositionUnknown)
		require.Zero(t, reopened.GetSyncMetrics().DispositionPaused)
		scan, err := reopened.GetWriteBehindDispositionMetrics()
		require.NoError(t, err)
		require.Equal(t, scan.Unknown, reopened.GetSyncMetrics().DispositionUnknown)
		require.Equal(t, scan.Paused, reopened.GetSyncMetrics().DispositionPaused)
		require.Equal(t, scan.HandedOff, reopened.GetSyncMetrics().DispositionHandedOff)
	})
}

// TestDispositionTransitionAlertsAndMetadataPreserved 验证全部停滞/暂停迁移输出非静默脱敏告警与钩子、
// 保留 PreviousReason 与 PausedAt、限频告警及回滚零误报、回调 panic 隔离且零载荷泄露。
func TestDispositionTransitionAlertsAndMetadataPreserved(t *testing.T) {
	const (
		secretKey     = "SECRET-KEY-987654"
		secretGroup   = "SECRET-GROUP-654321"
		secretErrText = "SECRET-ERR-111222"
	)

	assertNoSecret := func(t *testing.T, logText string) {
		t.Helper()
		require.NotContains(t, logText, secretKey)
		require.NotContains(t, logText, secretGroup)
		require.NotContains(t, logText, secretErrText)
	}

	t.Run("handler_timeout_and_hook_panic_isolated", func(t *testing.T) {
		logs := captureDispositionLogs(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce, releaseOnce sync.Once

		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New(secretErrText)
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				enterOnce.Do(func() { close(entered) })
				<-release
				return failureDecision(f, WriteBehindPause), nil
			},
		}
		path := t.TempDir()
		store := newObservabilityStore(t, path, target, 0, func(cfg *BadgerDBConfig) {
			cfg.WriteBehindFailure.HandlerTimeout = 25 * time.Millisecond
		})
		// LIFO 顺序下后注册的释放操作先执行，避免 store.Close 等待阻塞的回调至 10s 超时。
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
		var eventsMu sync.Mutex
		var events []WriteBehindDispositionEvent
		store.SetOnWriteBehindDispositionEvent(func(ev WriteBehindDispositionEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
			if ev.State == WriteBehindPaused {
				panic(secretErrText)
			}
		})

		require.NoError(t, store.Save(context.Background(), newFund(secretKey, secretGroup, 1)))
		_, err := store.ForceSyncBatch(context.Background(), 4)
		require.Error(t, err)
		<-entered
		time.Sleep(50 * time.Millisecond)
		_, err = store.ForceSyncBatch(context.Background(), 4)
		require.NoError(t, err)

		records, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		require.Len(t, records, 1)
		require.Equal(t, WriteBehindPaused, records[0].State)
		require.Equal(t, "handler_timeout", records[0].Reason)
		require.Equal(t, "target_outcome_unknown", records[0].PreviousReason)
		require.False(t, records[0].PausedAt.IsZero())
		require.False(t, records[0].FirstFailureAt.IsZero())
		require.Contains(t, records[0].ErrorMessage, secretErrText)

		out := logs.String()
		require.Contains(t, out, "write_behind_disposition_paused")
		require.Contains(t, out, "handler_timeout")
		require.Contains(t, out, "write_behind_disposition_event_hook_panic")
		assertNoSecret(t, out)
		eventsMu.Lock()
		require.NotEmpty(t, events)
		last := events[len(events)-1]
		eventsMu.Unlock()
		require.Equal(t, "handler_timeout", last.Reason)
		require.Equal(t, "target_outcome_unknown", last.PreviousReason)
		require.Equal(t, WriteBehindPaused, last.State)
		require.Equal(t, 1, last.PausedCount)
	})

	t.Run("handler_budget_exhausted_dispatch_and_resolve", func(t *testing.T) {
		logs := captureDispositionLogs(t)
		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New(secretErrText)
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				d := failureDecision(f, WriteBehindResolve)
				d.Outcome = WriteBehindStillUnknown
				return d, nil
			},
		}
		store := newObservabilityStore(t, t.TempDir(), target, 0, func(cfg *BadgerDBConfig) {
			cfg.WriteBehindFailure.HandlerMaxAttempts = 1
		})
		var events []WriteBehindDispositionEvent
		var mu sync.Mutex
		store.SetOnWriteBehindDispositionEvent(func(ev WriteBehindDispositionEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})
		require.NoError(t, store.Save(context.Background(), newFund(secretKey, secretGroup, 1)))
		_, err := store.ForceSyncBatch(context.Background(), 4)
		require.Error(t, err)
		awaitPausedIdle(t, store, 1, logs)
		require.Contains(t, logs.String(), "write_behind_disposition_paused")
		require.Contains(t, logs.String(), "handler_budget_exhausted")
		assertNoSecret(t, logs.String())

		// 构造 Unknown + HandlerAttempts==HandlerMaxAttempts，专测 dispatchDisposition 静默缺口。
		records, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		rec := records[0]
		rec.State = WriteBehindUnknown
		rec.Reason = "application_resolve"
		rec.HandlerAttempts = 1
		rec.NextAttemptAt = time.Time{}
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.saveDisposition(txn, &rec)
		}))
		logs.Reset()
		mu.Lock()
		events = nil
		mu.Unlock()

		store.db.dispatchDisposition(rec)

		require.Equal(t, 1, store.Metrics().Sync.DispositionPaused)
		require.Contains(t, logs.String(), "write_behind_disposition_paused")
		require.Contains(t, logs.String(), "handler_budget_exhausted")
		assertNoSecret(t, logs.String())
		mu.Lock()
		require.Len(t, events, 1)
		require.Equal(t, "application_resolve", events[0].PreviousReason)
		require.Equal(t, "handler_budget_exhausted", events[0].Reason)
		mu.Unlock()
	})

	t.Run("handler_capacity_alert", func(t *testing.T) {
		logs := captureDispositionLogs(t)
		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New(secretErrText)
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				return failureDecision(f, WriteBehindPause), nil
			},
		}
		store := newObservabilityStore(t, t.TempDir(), target, 0)
		require.NoError(t, store.Save(context.Background(), newFund(secretKey, secretGroup, 1)))
		_, err := store.ForceSyncBatch(context.Background(), 4)
		require.Error(t, err)
		awaitPausedIdle(t, store, 1, logs)

		records, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		rec := records[0]
		rec.State = WriteBehindHandling
		rec.HandlerAttempts = 1
		rec.Reason = "target_outcome_unknown"
		rec.HandlerDeadline = time.Now().UTC().Add(time.Minute)
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.saveDisposition(txn, &rec)
		}))
		logs.Reset()
		require.NoError(t, store.db.pauseDisposition(rec.ID, rec.HandlerAttempts, "handler_capacity"))

		out := logs.String()
		require.Contains(t, out, "write_behind_disposition_paused")
		require.Contains(t, out, "handler_capacity")
		assertNoSecret(t, out)
		updated, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		require.Equal(t, "handler_capacity", updated[0].Reason)
		require.Equal(t, "target_outcome_unknown", updated[0].PreviousReason)
		require.False(t, updated[0].PausedAt.IsZero())
	})

	t.Run("target_budget_exhausted_select_and_retry", func(t *testing.T) {
		logs := captureDispositionLogs(t)
		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New(secretErrText)
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				d := failureDecision(f, WriteBehindRetry)
				d.Outcome = WriteBehindNotCommitted
				d.RetryAfter = 20 * time.Millisecond
				return d, nil
			},
		}
		store := newObservabilityStore(t, t.TempDir(), target, 0, func(cfg *BadgerDBConfig) {
			cfg.WriteBehindFailure.MaxAttempts = 1
			cfg.WriteBehindFailure.MinRetryInterval = 20 * time.Millisecond
			cfg.WriteBehindFailure.MaxRetryInterval = 50 * time.Millisecond
		})
		require.NoError(t, store.Save(context.Background(), newFund(secretKey, secretGroup, 1)))
		_, err := store.ForceSyncBatch(context.Background(), 4)
		require.Error(t, err)
		awaitPausedIdle(t, store, 1, logs)
		require.Contains(t, logs.String(), "write_behind_disposition_paused")
		require.Contains(t, logs.String(), "target_budget_exhausted")
		assertNoSecret(t, logs.String())

		// 再把记录恢复为 Ready 且 Attempts==MaxAttempts，专测 selectDispositionRound 迁移告警。
		records, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		rec := records[0]
		rec.State = WriteBehindReady
		rec.Attempts = 1
		rec.Reason = "application_retry"
		rec.NextAttemptAt = time.Time{}
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.saveDisposition(txn, &rec)
		}))
		logs.Reset()
		selected, notify, err := store.db.selectDispositionRound(4)
		require.NoError(t, err)
		require.Empty(t, selected)
		require.Len(t, notify, 1)
		require.Equal(t, WriteBehindUnknown, notify[0].State)
		require.Equal(t, "target_budget_exhausted", notify[0].Reason)
		require.Equal(t, "application_retry", notify[0].PreviousReason)
		require.Contains(t, logs.String(), "write_behind_disposition_stalled")
		require.Contains(t, logs.String(), "target_budget_exhausted")
		assertNoSecret(t, logs.String())
	})

	t.Run("boot_retained_and_rate_limited_stalled_and_rollback_silent", func(t *testing.T) {
		logs := captureDispositionLogs(t)
		target := &failureTestTarget{
			sync: func(context.Context, []*SyncQueueItem[testFund]) (*WriteBehindResult, error) {
				return nil, errors.New(secretErrText)
			},
			handle: func(_ context.Context, f WriteBehindFailure[testFund]) (WriteBehindDecision, error) {
				return failureDecision(f, WriteBehindPause), nil
			},
		}
		path := t.TempDir()
		store := newObservabilityStore(t, path, target, 0)
		var hookCount atomic.Int32
		store.SetOnWriteBehindDispositionEvent(func(WriteBehindDispositionEvent) {
			hookCount.Add(1)
		})
		require.NoError(t, store.Save(context.Background(), newFund(secretKey, secretGroup, 1)))
		_, err := store.ForceSyncBatch(context.Background(), 4)
		require.Error(t, err)
		awaitPausedIdle(t, store, 1, logs)

		// 选批事务回滚不得产生误告警。
		records, _, err := store.ListWriteBehindFailures("", 10)
		require.NoError(t, err)
		rec := records[0]
		rec.State = WriteBehindHandling
		rec.HandlerDeadline = time.Now().UTC().Add(-time.Second)
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.saveDisposition(txn, &rec)
		}))
		logs.Reset()
		hookCount.Store(0)
		var once sync.Once
		store.db.disposition.selectionObserver = func(kind string, _ badger.IteratorOptions, _ time.Duration, _ time.Duration) {
			if kind == "queue" {
				once.Do(func() {
					_ = store.db.manager.db.Update(func(txn *badger.Txn) error {
						return dispositionWrite(txn, store.db.dispositionPrefix()+"cursor", strings.Repeat("f", 64))
					})
				})
			}
		}
		_, _, err = store.db.selectDispositionRound(4)
		store.db.disposition.selectionObserver = nil
		require.ErrorIs(t, err, badger.ErrConflict)
		require.Zero(t, hookCount.Load())
		require.NotContains(t, logs.String(), "write_behind_disposition_paused")

		// 恢复为 Paused 后测试限频停滞告警。
		rec.State = WriteBehindPaused
		require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return store.db.saveDisposition(txn, &rec)
		}))
		store.db.disposition.stalledLogInterval = 80 * time.Millisecond
		logs.Reset()
		store.db.maybeLogDispositionPausedStalled()
		store.db.maybeLogDispositionPausedStalled()
		require.Equal(t, 1, strings.Count(logs.String(), "write_behind_disposition_paused_stalled"))
		time.Sleep(100 * time.Millisecond)
		store.db.maybeLogDispositionPausedStalled()
		require.Equal(t, 2, strings.Count(logs.String(), "write_behind_disposition_paused_stalled"))
		assertNoSecret(t, logs.String())

		// 重开后验证 write_behind_disposition_paused_retained。
		_ = store.Close(context.Background())
		require.NoError(t, CloseSharedManager(path))
		logs.Reset()
		reopened := newObservabilityStore(t, path, target, 0)
		require.Equal(t, 1, reopened.Metrics().Sync.DispositionPaused)
		require.Contains(t, logs.String(), "write_behind_disposition_paused_retained")
		assertNoSecret(t, logs.String())
	})
}

// TestSerialDispositionSelectionTooBigHalvesAndDrains 验证串行选批、扫描窗口、普通确认及启动恢复遇 ErrTxnTooBig 均可自动折半。
func TestSerialDispositionSelectionTooBigHalvesAndDrains(t *testing.T) {
	t.Run("serial_large_payload", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.MemTableSize = 1 << 20
		cfg.SyncBatchSize = 16
		cfg.SyncFlushThreshold = 4
		cfg.SyncMaxCollectDelay = time.Millisecond
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 16
		target := &selectionLoadTarget{}
		store, _, err := NewReliableWriteStore[selectionLoadRecord](ServiceIdentity{ServiceName: "serial-too-big-green"}, ReliableWriteStoreConfig{BasePath: path, Badger: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close(context.Background()); _ = CloseSharedManager(store.config.BasePath) })
		require.NoError(t, store.UseWriteBehindWithFailureHandler(target, target))

		items := make([]*selectionLoadRecord, 0, 8)
		for i := range 8 {
			r := selectionRecord(fmt.Sprint(i), i)
			r.Payload = make([]byte, 20000)
			items = append(items, r)
		}
		n, err := store.SaveBatch(context.Background(), items)
		require.NoError(t, err)
		require.Equal(t, 8, n.Committed)

		res, err := store.ForceSyncAll(context.Background())
		require.NoError(t, err)
		require.Equal(t, 8, res.Confirmed)
		require.Zero(t, res.Remaining)
		records, _, err := store.ListWriteBehindFailures("", 16)
		require.NoError(t, err)
		require.Len(t, records, 8)
		for _, rec := range records {
			require.Equal(t, 1, rec.Attempts)
			require.True(t, rec.LocalConfirmed)
		}
		require.Greater(t, store.Metrics().Sync.MetadataLocal.TooBig, uint64(0), "必须真实触发 Badger ErrTxnTooBig")
	})

	t.Run("serial_timeout_scan_limit_halves", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.MemTableSize = 1 << 20
		cfg.SyncBatchSize = 16
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 16
		var healthyConfirmed atomic.Int32
		target := &selectionLoadTarget{
			sync: func(_ context.Context, items []*SyncQueueItem[selectionLoadRecord]) (*WriteBehindResult, error) {
				keys := make([]string, 0, len(items))
				for _, item := range items {
					if item.Item.Key == "healthy" {
						healthyConfirmed.Add(1)
					}
					keys = append(keys, item.Key)
				}
				return &WriteBehindResult{ConfirmedKeys: keys}, nil
			},
		}
		store, _, err := NewReliableWriteStore[selectionLoadRecord](ServiceIdentity{ServiceName: "serial-scan-halving"}, ReliableWriteStoreConfig{BasePath: path, Badger: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close(context.Background()); _ = CloseSharedManager(store.config.BasePath) })
		require.NoError(t, store.UseWriteBehindWithFailureHandler(target, target))
		var timeoutEvents atomic.Int32
		store.SetOnWriteBehindDispositionEvent(func(ev WriteBehindDispositionEvent) {
			if ev.Reason == "handler_timeout" {
				timeoutEvents.Add(1)
			}
		})

		for i := range 16 {
			require.NoError(t, store.Save(context.Background(), selectionRecord(fmt.Sprintf("to-%02d", i), i)))
		}
		require.NoError(t, store.Save(context.Background(), selectionRecord("healthy", 99)))
		records, _, err := store.ListWriteBehindFailures("", 32)
		require.NoError(t, err)
		require.Len(t, records, 17)
		bigErr := strings.Repeat("e", 30000)
		for _, rec := range records {
			if !strings.HasPrefix(rec.Snapshot.Item.Key, "to-") {
				continue
			}
			r := rec
			r.State = WriteBehindHandling
			r.HandlerAttempts = 1
			r.HandlerDeadline = time.Now().UTC().Add(-time.Second)
			r.ErrorMessage = bigErr
			require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				return store.db.saveDisposition(txn, &r)
			}))
		}

		for range 20 {
			_, err = store.ForceSyncBatch(context.Background(), 4)
			require.NoError(t, err)
			if healthyConfirmed.Load() == 1 && store.Metrics().Sync.DispositionPaused == 16 {
				break
			}
		}
		require.Equal(t, int32(1), healthyConfirmed.Load(), "折半 scanLimit 后健康组必须被推进确认")
		require.Equal(t, int32(16), timeoutEvents.Load(), "回滚事务不得重复发射 handler_timeout 事件")
		require.Equal(t, 16, store.Metrics().Sync.DispositionPaused)
		require.Greater(t, store.Metrics().Sync.MetadataLocal.TooBig, uint64(0), "必须真实触发 scanLimit 折半所需的 ErrTxnTooBig")
	})

	t.Run("plain_confirm_batch_too_big_halves", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.MemTableSize = 1 << 20
		cfg.SyncBatchSize = 16
		db, err := NewSharedBadgerDB[selectionLoadRecord](path, cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close(); _ = CloseSharedManager(path) })
		require.NoError(t, db.UseWriteBehind(&selectionLoadTarget{}))

		keys := make([]string, 0, 8)
		snapshotTimes := make(map[string]time.Time, 8)
		for i := range 8 {
			rec := selectionRecord(fmt.Sprintf("plain-big-%d", i), i)
			rec.Payload = make([]byte, 20000)
			require.NoError(t, db.Set(rec, 0))
			key := db.generateKey(rec)
			wrapper, getErr := db.getWrapper(key)
			require.NoError(t, getErr)
			keys = append(keys, key)
			snapshotTimes[key] = wrapper.UpdatedAt
		}
		confirmed, err := db.confirmSyncSuccess(keys, snapshotTimes, nil)
		require.NoError(t, err)
		require.Len(t, confirmed, 8)
		require.Zero(t, db.GetCachedPendingSyncCount())
		require.Greater(t, db.GetSyncMetrics().ConfirmationLocal.TooBig, uint64(0), "普通确认必须真实触发 ErrTxnTooBig 并折半提交")
	})

	t.Run("bootstrap_inflight_too_big_halves", func(t *testing.T) {
		path := t.TempDir()
		cfg := DefaultProductionConfig(path)
		cfg.AutoSync = false
		cfg.EnableLogger = false
		cfg.MemTableSize = 1 << 20
		cfg.SyncBatchSize = 16
		cfg.WriteBehindFailure = failureTestPolicy()
		cfg.WriteBehindFailure.ScanLimit = 16
		store, _, err := NewReliableWriteStore[selectionLoadRecord](ServiceIdentity{ServiceName: "boot-halving"}, ReliableWriteStoreConfig{BasePath: path, Badger: cfg})
		require.NoError(t, err)
		require.NoError(t, store.UseWriteBehindWithFailureHandler(&selectionLoadTarget{}, &selectionLoadTarget{}))
		for i := range 8 {
			require.NoError(t, store.Save(context.Background(), selectionRecord(fmt.Sprintf("boot-%d", i), i)))
		}
		records, _, err := store.ListWriteBehindFailures("", 16)
		require.NoError(t, err)
		bigErr := strings.Repeat("b", 30000)
		for _, rec := range records {
			r := rec
			r.State = WriteBehindInFlight
			r.ErrorMessage = bigErr
			require.NoError(t, store.db.updateWriteBehindTransaction(func(txn *badger.Txn) error {
				return store.db.saveDisposition(txn, &r)
			}))
		}
		_ = store.Close(context.Background())
		require.NoError(t, CloseSharedManager(path))

		reopened, _, err := NewReliableWriteStore[selectionLoadRecord](ServiceIdentity{ServiceName: "boot-halving"}, ReliableWriteStoreConfig{BasePath: path, Badger: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close(context.Background()); _ = CloseSharedManager(path) })
		require.NoError(t, reopened.UseWriteBehindWithFailureHandler(&selectionLoadTarget{}, &selectionLoadTarget{}))
		require.Equal(t, 8, reopened.Metrics().Sync.DispositionUnknown)
		scan, err := reopened.WriteBehindDispositionMetrics()
		require.NoError(t, err)
		require.Equal(t, 8, scan.Unknown)
		require.Greater(t, reopened.Metrics().Sync.MetadataLocal.TooBig, uint64(0), "启动恢复必须真实触发 ErrTxnTooBig 并折半提交")
	})
}
