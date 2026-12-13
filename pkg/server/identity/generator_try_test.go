// 本文件验证 Generator.TryNextId 的正常发号、时间预留、准入恢复、关闭/未初始化错误及并发安全。
package identity

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestGeneratorTryNextIdNormalAndReservedUntil 验证正常发号、超前预留持久化及跨越历史预留时间的保护。
func TestGeneratorTryNextIdNormalAndReservedUntil(t *testing.T) {
	ctx := context.Background()
	a := NewAuthority(NewMemoryStore(), "epoch-a")
	require.NoError(t, a.Initialize(ctx))
	b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
	require.NoError(t, err)
	epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "identity.json")
	require.NoError(t, Create(path, "orders", "a"))
	f, err := Open(path, "orders", "a")
	require.NoError(t, err)
	defer f.Close()

	now := time.UnixMilli(1800000000000)
	baseID := (now.UnixMilli()-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 1
	future := now.Add(3 * time.Second).UnixMilli()
	futureID := (future-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 2

	g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
		Now:    func() time.Time { return now },
		Source: fixedSource{baseID},
		Window: time.Second,
	})
	require.NoError(t, err)

	id, err := g.TryNextId()
	require.NoError(t, err)
	require.Equal(t, baseID, id)

	// 切换超前逻辑时间的 ID，验证先持久预留后返回。
	g.mu.Lock()
	g.source = fixedSource{futureID}
	g.mu.Unlock()

	id, err = g.TryNextId()
	require.NoError(t, err)
	require.Equal(t, futureID, id)
	require.GreaterOrEqual(t, f.State.ReservedUntil, future)

	cur, err := a.Get(ctx, b.Key)
	require.NoError(t, err)
	require.GreaterOrEqual(t, cur.ReservedUntil, future)

	// 无 deadline 且时钟未越过预留时间时，新生成器必须拒绝启动。
	_, err = NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{Now: func() time.Time { return now }})
	require.Error(t, err, "时钟未越过历史预留范围时不得复用旧范围")

	// 重启后若 source 返回不高于历史 reserved_until 的 ID，TryNextId 必须非 panic 拒绝并关闭生成器。
	require.NoError(t, g.Close(ctx))
	epoch2, err := a.AcquireBoot(ctx, b.Key, "boot-b", "boot-a", false)
	require.NoError(t, err)
	cur2, err := a.Get(ctx, b.Key)
	require.NoError(t, err)

	pastNow := time.UnixMilli(cur2.ReservedUntil + 5)
	staleID := (cur2.ReservedUntil-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 3
	g2, err := NewGenerator(ctx, a, f, b, "boot-b", epoch2, GeneratorOptions{
		Now:    func() time.Time { return pastNow },
		Source: fixedSource{staleID},
		Window: time.Second,
	})
	require.NoError(t, err)

	var got int64
	require.NotPanics(t, func() {
		got, err = g2.TryNextId()
	})
	require.Error(t, err)
	require.Zero(t, got)

	require.NotPanics(t, func() {
		got, err = g2.TryNextId()
	})
	require.ErrorIs(t, err, ErrGeneratorClosed)
	require.Zero(t, got)
}

// TestGeneratorTryNextIdAdmissionUnavailableDoesNotCloseOrPanic 验证准入暂时不可用时返回可识别错误且不关闭生成器。
func TestGeneratorTryNextIdAdmissionUnavailableDoesNotCloseOrPanic(t *testing.T) {
	ctx := context.Background()
	a := NewAuthority(NewMemoryStore(), "epoch-a")
	require.NoError(t, a.Initialize(ctx))
	b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
	require.NoError(t, err)
	epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "identity.json")
	require.NoError(t, Create(path, "orders", "a"))
	f, err := Open(path, "orders", "a")
	require.NoError(t, err)
	defer f.Close()

	now := time.UnixMilli(1800000000000)
	future := now.Add(3 * time.Second).UnixMilli()
	id := (future-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 5
	g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
		Now:    func() time.Time { return now },
		Source: fixedSource{id},
		Window: time.Second,
	})
	require.NoError(t, err)

	// 前置准入直接返回 ErrAdmissionUnavailable。
	g.Guard = func() error { return ErrAdmissionUnavailable }
	var got int64
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrAdmissionUnavailable)

	// 前置准入返回包装后的 ErrAdmissionUnavailable。
	g.Guard = func() error { return fmt.Errorf("heartbeat timeout: %w", ErrAdmissionUnavailable) }
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrAdmissionUnavailable)

	// 前置准入通过、预留后二次准入不可用，同样不得 panic 且不得关闭生成器。
	checks := 0
	g.Guard = func() error {
		checks++
		if checks == 2 {
			return ErrAdmissionUnavailable
		}
		return nil
	}
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrAdmissionUnavailable)

	// 准入恢复后生成器仍可正常继续发号。
	g.Guard = nil
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.NoError(t, err)
	require.Equal(t, id, got)
}

// TestGeneratorTryNextIdClosedAndUninitialized 验证生成器未初始化或已关闭时返回明确错误且不 panic。
func TestGeneratorTryNextIdClosedAndUninitialized(t *testing.T) {
	var nilGen *Generator
	var got int64
	var err error
	require.NotPanics(t, func() {
		got, err = nilGen.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrGeneratorUninitialized)

	uninit := &Generator{}
	for range 2 {
		require.NotPanics(t, func() {
			got, err = uninit.TryNextId()
		})
		require.Zero(t, got)
		require.ErrorIs(t, err, ErrGeneratorUninitialized)
	}

	ctx := context.Background()
	a := NewAuthority(NewMemoryStore(), "epoch-a")
	require.NoError(t, a.Initialize(ctx))
	b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
	require.NoError(t, err)
	epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "identity.json")
	require.NoError(t, Create(path, "orders", "a"))
	f, err := Open(path, "orders", "a")
	require.NoError(t, err)
	defer f.Close()

	now := time.UnixMilli(1800000000000)
	id := (now.UnixMilli()-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 5
	g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
		Now:    func() time.Time { return now },
		Source: fixedSource{id},
	})
	require.NoError(t, err)

	g.Disable()
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrGeneratorClosed)
}

// TestGeneratorTryNextIdCloseReleasesAndRejectsSubsequentCalls 验证调用 Close 后 TryNextId 返回 ErrGeneratorClosed。
func TestGeneratorTryNextIdCloseReleasesAndRejectsSubsequentCalls(t *testing.T) {
	ctx := context.Background()
	a := NewAuthority(NewMemoryStore(), "epoch-a")
	require.NoError(t, a.Initialize(ctx))
	b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
	require.NoError(t, err)
	epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "identity.json")
	require.NoError(t, Create(path, "orders", "a"))
	f, err := Open(path, "orders", "a")
	require.NoError(t, err)
	defer f.Close()

	now := time.UnixMilli(1800000000000)
	id := (now.UnixMilli()-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 5
	g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
		Now:    func() time.Time { return now },
		Source: fixedSource{id},
	})
	require.NoError(t, err)

	require.NoError(t, g.Close(ctx))
	var got int64
	require.NotPanics(t, func() {
		got, err = g.TryNextId()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, ErrGeneratorClosed)
}

// TestGeneratorTryNextIdPermanentFailuresCloseWithoutPanic 验证永久性故障不 panic、立即关闭生成器并拒绝后续调用。
func TestGeneratorTryNextIdPermanentFailuresCloseWithoutPanic(t *testing.T) {
	for _, fault := range []string{"clock", "local-save", "authority-loss", "wrong-worker", "owner-conflict"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			store := NewMemoryStore()
			a := NewAuthority(store, "epoch-a")
			require.NoError(t, a.Initialize(ctx))
			b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
			require.NoError(t, err)
			epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
			require.NoError(t, err)

			path := filepath.Join(t.TempDir(), "identity.json")
			require.NoError(t, Create(path, "orders", "a"))
			f, err := Open(path, "orders", "a")
			require.NoError(t, err)
			defer f.Close()

			now := time.UnixMilli(1800000000000)
			id := (now.UnixMilli()-GeneratorBaseTime)<<12 | int64(b.WorkerID)<<6 | 5
			if fault == "local-save" || fault == "authority-loss" {
				id += int64(3*time.Second/time.Millisecond) << 12
			}
			if fault == "wrong-worker" {
				id ^= 1 << 6
			}
			g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
				Now:    func() time.Time { return now },
				Source: fixedSource{id},
			})
			require.NoError(t, err)

			switch fault {
			case "clock":
				now = now.Add(-time.Second)
			case "local-save":
				require.NoError(t, f.Close())
			case "authority-loss":
				raw, e := store.Load(ctx)
				require.NoError(t, e)
				ok, e := store.CompareAndSwap(ctx, raw, "")
				require.NoError(t, e)
				require.True(t, ok)
			case "owner-conflict":
				g.Guard = func() error { return ErrOwnerConflict }
			}

			var got int64
			require.NotPanics(t, func() {
				got, err = g.TryNextId()
			})
			require.Zero(t, got)
			require.Error(t, err)
			if fault == "owner-conflict" {
				require.ErrorIs(t, err, ErrOwnerConflict)
			}

			// 即使恢复外部状态，永久故障关闭后的生成器也不能再继续发号。
			g.Guard = nil
			require.NotPanics(t, func() {
				got, err = g.TryNextId()
			})
			require.Zero(t, got)
			require.ErrorIs(t, err, ErrGeneratorClosed)
		})
	}
}

// TestGeneratorTryNextIdConcurrentRace 验证高并发下正常发号、准入波动恢复与关闭过程中的数据竞态与 ID 唯一性安全。
func TestGeneratorTryNextIdConcurrentRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	a := NewAuthority(NewMemoryStore(), "epoch-a")
	require.NoError(t, a.Initialize(ctx))
	b, err := a.Bind(ctx, "orders", "a", 1, 0, 31, false)
	require.NoError(t, err)
	epoch, err := a.AcquireBoot(ctx, b.Key, "boot-a", "", false)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "identity.json")
	require.NoError(t, Create(path, "orders", "a"))
	f, err := Open(path, "orders", "a")
	require.NoError(t, err)
	defer f.Close()

	g, err := NewGenerator(ctx, a, f, b, "boot-a", epoch, GeneratorOptions{
		Window: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	var admitted atomic.Bool
	admitted.Store(true)
	g.Guard = func() error {
		if !admitted.Load() {
			return ErrAdmissionUnavailable
		}
		return nil
	}

	var (
		successCount      atomic.Int64
		admissionErrCount atomic.Int64
		closedErrCount    atomic.Int64
		panicCount        atomic.Int64
		idMu              sync.Mutex
		seen              = make(map[int64]struct{})
		badIDs            []int64
		unexpectedErrs    []error
	)

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	const workers = 16
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				var id int64
				var callErr error
				func() {
					defer func() {
						if recover() != nil {
							panicCount.Add(1)
						}
					}()
					id, callErr = g.TryNextId()
				}()
				if callErr != nil {
					switch {
					case errors.Is(callErr, ErrAdmissionUnavailable):
						admissionErrCount.Add(1)
						select {
						case <-stopCh:
							return
						case <-time.After(time.Millisecond):
						}
					case errors.Is(callErr, ErrGeneratorClosed):
						closedErrCount.Add(1)
						select {
						case <-stopCh:
							return
						case <-time.After(time.Millisecond):
						}
					default:
						idMu.Lock()
						unexpectedErrs = append(unexpectedErrs, callErr)
						idMu.Unlock()
					}
					continue
				}
				idMu.Lock()
				if id <= 0 || uint16((id>>6)&63) != b.WorkerID {
					badIDs = append(badIDs, id)
				} else if _, dup := seen[id]; dup {
					badIDs = append(badIDs, id)
				} else {
					seen[id] = struct{}{}
				}
				idMu.Unlock()
				successCount.Add(1)
			}
		}()
	}

	// 阶段 1：并发正常发号。
	require.Eventually(t, func() bool {
		return successCount.Load() >= 50
	}, 3*time.Second, 5*time.Millisecond)

	// 阶段 2：并发准入失活，验证返回 ErrAdmissionUnavailable 且不崩溃。
	admitted.Store(false)
	require.Eventually(t, func() bool {
		return admissionErrCount.Load() >= 20
	}, 3*time.Second, 5*time.Millisecond)

	// 阶段 3：并发准入恢复，验证生成器未被关闭可继续发号。
	beforeRecover := successCount.Load()
	admitted.Store(true)
	require.Eventually(t, func() bool {
		return successCount.Load() >= beforeRecover+50
	}, 3*time.Second, 5*time.Millisecond)

	// 阶段 4：并发关闭生成器，验证返回 ErrGeneratorClosed。
	g.Disable()
	require.Eventually(t, func() bool {
		return closedErrCount.Load() >= workers
	}, 3*time.Second, 5*time.Millisecond)

	close(stopCh)
	wg.Wait()

	require.Zero(t, panicCount.Load())
	require.Empty(t, unexpectedErrs)
	require.Empty(t, badIDs)
}
