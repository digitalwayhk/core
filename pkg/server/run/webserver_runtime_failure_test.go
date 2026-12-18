// 本文件验证 WebServer 运行期致命错误在完成优雅停机排空后向调用方传播失败并使真实进程返回非零退出码。
package run

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type runtimeFailureProcessService struct {
	name       string
	readyFile  string
	stopFile   string
	startCalls atomic.Int32
	stopCalls  atomic.Int32
	stopWait   chan struct{}
	stopDone   atomic.Bool
	stopOnce   sync.Once
}

func (s *runtimeFailureProcessService) ServiceName() string      { return s.name }
func (s *runtimeFailureProcessService) Routers() []types.IRouter { return nil }
func (s *runtimeFailureProcessService) Start() {
	s.startCalls.Add(1)
	if s.readyFile != "" {
		_ = os.WriteFile(s.readyFile, []byte("ready"), 0600)
	}
}
func (s *runtimeFailureProcessService) Stop() {
	s.stopCalls.Add(1)
	s.stopOnce.Do(func() {
		if s.stopWait != nil {
			<-s.stopWait
		}
		s.stopDone.Store(true)
		if s.stopFile != "" {
			_ = os.WriteFile(s.stopFile, []byte("stopped"), 0600)
		}
	})
}

func newRuntimeFailureTestContext(t *testing.T, svc types.IService) (*router.ServiceContext, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	cfg := config.NewServiceDefaultConfig(svc.ServiceName(), httpPort)
	cfg.Host = "127.0.0.1"
	cfg.Cluster.AdvertiseAddress = "127.0.0.1"
	cfg.DataCenterID = 1
	cfg.Port = httpPort
	cfg.Cluster.Mode = "off"
	cfg.MQ.Mode = "off"
	cfg.Transport.GRPC.Port = 0
	cfg.Transport.GRPC.Security = config.GRPCSecurityConfig{Mode: "insecure"}
	cfg.AuthRevocation.Mode = "local"
	cfg.AuthRevocation.BadgerPath = filepath.Join(t.TempDir(), "auth-revocation")
	cfg.ApplyDefaults()
	sc := router.NewServiceContextWithConfig(svc, cfg)
	return sc, httpPort
}

// TestWebServerStartPanicsAfterGracefulStopOnRuntimeFailure 验证 Start 期间收到 sc.Failure 后先排空业务 Stop，再以运行期错误 panic。
// 通过独立子进程执行，避免与同包其他测试重复注册 serverArgs 全局命令行 flag（-p/-grpc/-view）。
func TestWebServerStartPanicsAfterGracefulStopOnRuntimeFailure(t *testing.T) {
	if os.Getenv("CORE_RUNTIME_FAILURE_PANIC_ORDER_CHILD") == "1" {
		stopWait := make(chan struct{})
		svc := &runtimeFailureProcessService{
			name:     fmt.Sprintf("runtime-fail-inproc-%d", time.Now().UnixNano()),
			stopWait: stopWait,
		}
		sc, httpPort := newRuntimeFailureTestContext(t, svc)
		failing := newFailingGRPCLifecycle()
		sc.SetGRPCServer(failing)

		webServer := bareWebServer()
		webServer.prepareRunLifecycle()
		webServer.ViewPort = -1
		webServer.Port = httpPort
		webServer.saveConfig = func(*config.ServerConfig) error { return nil }
		webServer.AddServiceContext(sc)

		panicCh := make(chan any, 1)
		go func() {
			defer func() {
				panicCh <- recover()
			}()
			webServer.Start()
		}()

		waitForLifecycleSignal(t, webServer.runReady, "WebServer runReady")
		failing.Fail(errors.New("fatal runtime failure"))

		require.Eventually(t, func() bool {
			return svc.stopCalls.Load() >= 1
		}, 2*time.Second, 5*time.Millisecond, "必须触发业务服务优雅 Stop")

		// 业务 Stop 完成前，Start 不得提前 panic 退出。
		time.Sleep(40 * time.Millisecond)
		select {
		case p := <-panicCh:
			t.Fatalf("业务 Stop 尚未完成前 Start 不得返回或 panic: %v", p)
		default:
		}

		close(stopWait)

		var recovered any
		select {
		case recovered = <-panicCh:
		case <-time.After(3 * time.Second):
			t.Fatal("等待 Start 传播运行期故障 panic 超时")
		}

		require.True(t, svc.stopDone.Load())
		require.NotNil(t, recovered)
		require.Contains(t, fmt.Sprint(recovered), svc.name)
		require.Contains(t, fmt.Sprint(recovered), "fatal runtime failure")
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestWebServerStartPanicsAfterGracefulStopOnRuntimeFailure$", "-test.v")
	cmd.Env = append(os.Environ(), "CORE_RUNTIME_FAILURE_PANIC_ORDER_CHILD=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "子进程验证 Start 停机后 panic 失败:\n%s", string(output))
	require.NotContains(t, string(output), "WARNING: DATA RACE")
}

// TestWebServerRuntimeFailureChildProcess 供真实子进程退出码验证复用。
func TestWebServerRuntimeFailureChildProcess(t *testing.T) {
	mode := os.Getenv("CORE_RUNTIME_FAILURE_CHILD_MODE")
	if mode == "" {
		return
	}
	dir := os.Getenv("CORE_RUNTIME_FAILURE_CHILD_DIR")
	require.NotEmpty(t, dir)

	svc := &runtimeFailureProcessService{
		name:      "runtime-fail-child",
		readyFile: filepath.Join(dir, "ready"),
		stopFile:  filepath.Join(dir, "stopped"),
	}
	sc, httpPort := newRuntimeFailureTestContext(t, svc)
	failing := newFailingGRPCLifecycle()
	sc.SetGRPCServer(failing)

	webServer := bareWebServer()
	webServer.prepareRunLifecycle()
	webServer.ViewPort = -1
	webServer.Port = httpPort
	webServer.saveConfig = func(*config.ServerConfig) error { return nil }
	webServer.AddServiceContext(sc)

	go func() {
		triggerPath := filepath.Join(dir, "trigger")
		for {
			if _, err := os.Stat(triggerPath); err == nil {
				if mode == "failure" {
					failing.Fail(errors.New("injected process fatal error"))
				} else {
					webServer.Stop()
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	webServer.Start()
}

// TestWebServerRuntimeFailureProcessExitsNonZero 通过独立子进程验证运行期致命错误返回非零退出码而正常停机返回 0。
func TestWebServerRuntimeFailureProcessExitsNonZero(t *testing.T) {
	runChild := func(t *testing.T, mode string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^TestWebServerRuntimeFailureChildProcess$", "-test.v")
		cmd.Env = append(os.Environ(),
			"CORE_RUNTIME_FAILURE_CHILD_MODE="+mode,
			"CORE_RUNTIME_FAILURE_CHILD_DIR="+dir,
		)
		var outBuf syncBuffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		require.NoError(t, cmd.Start())

		readyPath := filepath.Join(dir, "ready")
		require.Eventually(t, func() bool {
			_, err := os.Stat(readyPath)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond, "子进程未能进入运行态")

		require.NoError(t, os.WriteFile(filepath.Join(dir, "trigger"), []byte(mode), 0600))
		waitErr := cmd.Wait()
		_, stopStatErr := os.Stat(filepath.Join(dir, "stopped"))
		require.NoError(t, stopStatErr, "子进程退出前必须执行完业务 Stop")
		return outBuf.String(), waitErr
	}

	t.Run("runtime failure exits non-zero", func(t *testing.T) {
		output, err := runChild(t, "failure")
		require.Error(t, err, "运行期致命故障绝不得以 exit 0 退出")
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		require.NotZero(t, exitErr.ExitCode())
		require.Contains(t, output, "service_runtime_failed")
		require.NotContains(t, output, "WARNING: DATA RACE")
	})

	t.Run("graceful stop exits zero", func(t *testing.T) {
		output, err := runChild(t, "normal")
		require.NoError(t, err, "正常停机应以 exit 0 退出")
		require.NotContains(t, output, "WARNING: DATA RACE")
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
