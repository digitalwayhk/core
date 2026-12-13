// 本文件验证 ServiceContext/Request/InitRequest.TryNewID 的正常发号、准入波动恢复、关闭/未初始化错误与并发安全。
package router

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type tryNewIDTestService struct{ name string }

func (s *tryNewIDTestService) ServiceName() string      { return s.name }
func (s *tryNewIDTestService) Routers() []types.IRouter { return nil }

var tryNewIDTestSeq atomic.Uint64

func nextTryNewIDServiceName(suffix string) string {
	return fmt.Sprintf("try-id-%s-%d", suffix, tryNewIDTestSeq.Add(1))
}

func newStableTryNewIDConfig(t *testing.T, root, name string, port int) *config.ServerConfig {
	t.Helper()
	identityFile := filepath.Join(root, "instance", "identity.json")
	require.NoError(t, identity.Create(identityFile, name, "instance-a"))

	c := config.NewServiceDefaultConfig(name, port)
	c.Cluster.Mode = "off"
	c.Cluster.IdentityMode = "stable"
	c.Cluster.IdentityFile = identityFile
	c.Cluster.InstanceID = "instance-a"
	c.DataCenterID = 1
	c.MachineID = 0
	c.MQ.Mode = "off"
	c.Transport.Internal = ""
	c.Transport.Fallback = nil
	c.IDGenerator = &config.IDGeneratorConfig{
		Provider:          "local",
		Namespace:         "test-try-id",
		Epoch:             "epoch-a",
		LocalDevelopment:  true,
		LocalPath:         filepath.Join(root, "authority.json"),
		ReservationWindow: time.Millisecond,
		StartupTimeout:    time.Second,
	}

	a, _, err := identity.BuildAuthority(c.IDGenerator)
	require.NoError(t, err)
	require.NoError(t, a.Initialize(context.Background()))
	require.NoError(t, a.Close())
	return c
}

// TestServiceContextTryNewIDStableNormalAndRestart 验证 stable 模式下正常发号、优雅停机拒绝与跨重启单调性。
func TestServiceContextTryNewIDStableNormalAndRestart(t *testing.T) {
	name := nextTryNewIDServiceName("normal")
	root := t.TempDir()
	svc := &tryNewIDTestService{name: name}

	sc := NewServiceContextWithConfig(svc, newStableTryNewIDConfig(t, root, name, 32991))
	sc.SetRunState(true)

	id1, err := sc.TryNewID()
	require.NoError(t, err)
	require.NotZero(t, id1)

	req := &Request{service: sc}
	id2, err := req.TryNewID()
	require.NoError(t, err)
	require.Greater(t, id2, id1)

	initReq := &InitRequest{Request: Request{service: sc}}
	id3, err := initReq.TryNewID()
	require.NoError(t, err)
	require.Greater(t, id3, id2)

	// 原有 NewID 保持向后兼容。
	id4 := sc.NewID()
	require.Greater(t, id4, id3)

	// 正常停机后 TryNewID 必须返回 ErrGeneratorClosed 且不 panic、不污染 RuntimeError。
	sc.SetRunState(false)
	require.NoError(t, sc.ShutdownError())

	var afterStop uint
	require.NotPanics(t, func() {
		afterStop, err = sc.TryNewID()
	})
	require.Zero(t, afterStop)
	require.ErrorIs(t, err, identity.ErrGeneratorClosed)

	require.NotPanics(t, func() {
		afterStop, err = req.TryNewID()
	})
	require.Zero(t, afterStop)
	require.ErrorIs(t, err, identity.ErrGeneratorClosed)
	require.NoError(t, sc.RuntimeError())

	// 使用同一权威与身份卷重建服务上下文，新启动 ID 必须严格大于停机前 ID。
	cfg2 := config.NewServiceDefaultConfig(name, 32991)
	cfg2.Cluster.Mode = "off"
	cfg2.Cluster.IdentityMode = "stable"
	cfg2.Cluster.IdentityFile = filepath.Join(root, "instance", "identity.json")
	cfg2.Cluster.InstanceID = "instance-a"
	cfg2.DataCenterID = 1
	cfg2.MachineID = 0
	cfg2.MQ.Mode = "off"
	cfg2.Transport.Internal = ""
	cfg2.Transport.Fallback = nil
	cfg2.IDGenerator = &config.IDGeneratorConfig{
		Provider:          "local",
		Namespace:         "test-try-id",
		Epoch:             "epoch-a",
		LocalDevelopment:  true,
		LocalPath:         filepath.Join(root, "authority.json"),
		ReservationWindow: time.Millisecond,
		StartupTimeout:    time.Second,
	}

	sc2 := NewServiceContextWithConfig(svc, cfg2)
	sc2.SetRunState(true)
	defer sc2.SetRunState(false)

	idRestart, err := sc2.TryNewID()
	require.NoError(t, err)
	require.Greater(t, idRestart, id4)
}

// TestServiceContextTryNewIDAdmissionUnavailableRecoversWithoutClosingOrPanic 验证准入波动时 TryNewID 返回可识别错误且恢复后可继续发号。
func TestServiceContextTryNewIDAdmissionUnavailableRecoversWithoutClosingOrPanic(t *testing.T) {
	name := nextTryNewIDServiceName("admission")
	root := t.TempDir()
	sc := NewServiceContextWithConfig(&tryNewIDTestService{name: name}, newStableTryNewIDConfig(t, root, name, 32992))
	require.NotNil(t, sc.stableIdentity)
	sc.stableIdentity.external = true
	sc.stableIdentity.ttl = time.Second

	sc.SetRunState(true)
	defer sc.SetRunState(false)

	req := &Request{service: sc}

	// 初始未确认心跳，应返回 ErrAdmissionUnavailable 且保持服务运行。
	var got uint
	var err error
	require.NotPanics(t, func() {
		got, err = sc.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrAdmissionUnavailable)
	require.NotPanics(t, func() {
		got, err = req.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrAdmissionUnavailable)
	require.NoError(t, sc.RuntimeError())
	require.True(t, sc.IsRun())

	// 模拟心跳确认恢复。
	sc.stableIdentity.observe(time.Now(), nil)
	id1, err := sc.TryNewID()
	require.NoError(t, err)
	require.NotZero(t, id1)

	// 模拟 Redis 心跳超时失活。
	sc.stableIdentity.observe(time.Now(), identity.ErrAdmissionUnavailable)
	require.NotPanics(t, func() {
		got, err = sc.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrAdmissionUnavailable)
	require.NoError(t, sc.RuntimeError())
	require.True(t, sc.IsRun())

	// 模拟租约过期（超过 ttl*4/5）。
	sc.stableIdentity.observe(time.Now().Add(-time.Second), nil)
	require.NotPanics(t, func() {
		got, err = sc.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrAdmissionUnavailable)

	// 再次恢复后继续正常发号。
	sc.stableIdentity.observe(time.Now(), nil)
	id2, err := sc.TryNewID()
	require.NoError(t, err)
	require.Greater(t, id2, id1)

	sc.SetRunState(false)
	require.NoError(t, sc.ShutdownError())
	require.NoError(t, sc.RuntimeError())
}

// TestServiceContextTryNewIDClosedAndUninitialized 验证空接收者、未初始化、legacy 停机与 stable 永久故障停机语义。
func TestServiceContextTryNewIDClosedAndUninitialized(t *testing.T) {
	var nilSC *ServiceContext
	var got uint
	var err error
	require.NotPanics(t, func() {
		got, err = nilSC.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrGeneratorUninitialized)

	require.NotPanics(t, func() {
		got, err = (&ServiceContext{}).TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrGeneratorUninitialized)

	require.NotPanics(t, func() {
		got, err = (&ServiceContext{snow: (*identity.Generator)(nil)}).TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrGeneratorUninitialized)

	for _, fn := range []func() (uint, error){
		(*Request)(nil).TryNewID,
		(&Request{}).TryNewID,
		(*InitRequest)(nil).TryNewID,
		(&InitRequest{}).TryNewID,
	} {
		require.NotPanics(t, func() {
			got, err = fn()
		})
		require.Zero(t, got)
		require.ErrorIs(t, err, identity.ErrGeneratorUninitialized)
	}
	// 无服务上下文的 InitRequest.NewID 仍保持既有 panic 契约。
	require.Panics(t, func() { (&InitRequest{}).NewID() })

	// legacy 模式停机后 TryNewID 同样拒绝发号。
	legacyName := nextTryNewIDServiceName("legacy")
	legacyCfg := config.NewServiceDefaultConfig(legacyName, 32993)
	legacyCfg.Cluster.Mode = "off"
	legacyCfg.MQ.Mode = "off"
	legacyCfg.Transport.Internal = ""
	legacyCfg.Transport.Fallback = nil
	legacySC := NewServiceContextWithConfig(&tryNewIDTestService{name: legacyName}, legacyCfg)
	legacySC.SetRunState(true)

	id, err := legacySC.TryNewID()
	require.NoError(t, err)
	require.NotZero(t, id)

	legacySC.SetRunState(false)
	require.NotPanics(t, func() {
		got, err = legacySC.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrGeneratorClosed)

	// stable 模式运行期若底层生成器发生非准入永久故障（如意外被关闭），TryNewID 返回错误并触发服务安全停机。
	stableName := nextTryNewIDServiceName("permanent")
	root := t.TempDir()
	stableSC := NewServiceContextWithConfig(&tryNewIDTestService{name: stableName}, newStableTryNewIDConfig(t, root, stableName, 32994))
	stableSC.SetRunState(true)
	t.Cleanup(func() { stableSC.SetRunState(false) })

	stableSC.stableIdentity.generator.Disable()
	require.NotPanics(t, func() {
		got, err = stableSC.TryNewID()
	})
	require.Zero(t, got)
	require.ErrorIs(t, err, identity.ErrGeneratorClosed)

	require.Eventually(t, func() bool {
		return stableSC.RuntimeError() != nil && GetContext(stableName) == nil
	}, 3*time.Second, 10*time.Millisecond, "非准入永久故障必须触发服务围栏停机并从注册表摘除")
}

// TestServiceContextTryNewIDConcurrentRace 验证多协程同时调用 TryNewID、准入波动恢复与优雅停机的竞态安全。
func TestServiceContextTryNewIDConcurrentRace(t *testing.T) {
	name := nextTryNewIDServiceName("race")
	root := t.TempDir()
	cfg := newStableTryNewIDConfig(t, root, name, 32995)
	sc := NewServiceContextWithConfig(&tryNewIDTestService{name: name}, cfg)
	require.NotNil(t, sc.stableIdentity)
	sc.stableIdentity.external = true
	sc.stableIdentity.ttl = time.Second

	sc.SetRunState(true)
	sc.stableIdentity.observe(time.Now(), nil)

	var (
		successCount      atomic.Int64
		admissionErrCount atomic.Int64
		stoppedErrCount   atomic.Int64
		panicCount        atomic.Int64
		idMu              sync.Mutex
		seen              = make(map[uint]struct{})
		badIDs            []uint
		unexpectedErrs    []error
	)

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	const workers = 12
	wg.Add(workers)
	for i := range workers {
		useReq := i%2 == 1
		req := &Request{service: sc}
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				var id uint
				var callErr error
				func() {
					defer func() {
						if recover() != nil {
							panicCount.Add(1)
						}
					}()
					if useReq {
						id, callErr = req.TryNewID()
					} else {
						id, callErr = sc.TryNewID()
					}
				}()
				if callErr != nil {
					switch {
					case errors.Is(callErr, identity.ErrAdmissionUnavailable):
						admissionErrCount.Add(1)
						select {
						case <-stopCh:
							return
						case <-time.After(time.Millisecond):
						}
					case errors.Is(callErr, identity.ErrGeneratorClosed), errors.Is(callErr, identity.ErrOwnerConflict):
						stoppedErrCount.Add(1)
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
				if id == 0 {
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
		return successCount.Load() >= 40
	}, 3*time.Second, 5*time.Millisecond)

	// 阶段 2：并发期间发生准入失活。
	sc.stableIdentity.observe(time.Now(), identity.ErrAdmissionUnavailable)
	require.Eventually(t, func() bool {
		return admissionErrCount.Load() >= 20
	}, 3*time.Second, 5*time.Millisecond)
	require.NoError(t, sc.RuntimeError())

	// 阶段 3：准入恢复后继续发号。
	beforeRecover := successCount.Load()
	sc.stableIdentity.observe(time.Now(), nil)
	require.Eventually(t, func() bool {
		return successCount.Load() >= beforeRecover+40
	}, 3*time.Second, 5*time.Millisecond)

	// 阶段 4：优雅停机期间并发调用 TryNewID，不得 panic 且不阻止 ReleaseBoot。
	sc.SetRunState(false)
	require.Eventually(t, func() bool {
		return stoppedErrCount.Load() >= workers
	}, 3*time.Second, 5*time.Millisecond)

	close(stopCh)
	wg.Wait()

	require.Zero(t, panicCount.Load())
	require.Empty(t, unexpectedErrs)
	require.Empty(t, badIDs)
	require.NoError(t, sc.RuntimeError())
	require.NoError(t, sc.ShutdownError())

	auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
	require.NoError(t, err)
	defer auth.Close()
	binding, err := auth.Get(context.Background(), identity.InstanceKey(name, "instance-a"))
	require.NoError(t, err)
	require.True(t, binding.Released, "并发 TryNewID 与优雅停机后必须正常释放 boot")
}
