// 本文件通过独立进程和真实 Redis 验证 legacy 自动编号启动及跨版本读发现。
package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const legacyProcessService = "legacy-redis-process"
const legacyProcessTTL = 900 * time.Millisecond

type legacyProcessReady struct {
	MachineID  uint
	InstanceID string
	PID        int
}

func TestRedisLegacyAutoMachineIDChild(t *testing.T) {
	childDir := os.Getenv("CORE_LEGACY_STARTUP_CHILD")
	if childDir == "" {
		return
	}
	cfg := newRollbackContext(legacyProcessService).Config
	var ports struct{ HTTP, GRPC int }
	data, err := os.ReadFile(filepath.Join(childDir, "ports"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &ports))
	cfg.Port, cfg.Transport.GRPC.Port = ports.HTTP, ports.GRPC
	cfg.Cluster.Mode, cfg.Cluster.Provider = "on", "redis"
	cfg.Cluster.Claim.AutoMachineID = true
	cfg.Cluster.HeartbeatInterval = 150 * time.Millisecond
	cfg.Cluster.Providers.Redis = config.RedisProviderConfig{
		Addr: os.Getenv("CORE_TEST_REDIS_ADDR"), Prefix: os.Getenv("CORE_LEGACY_STARTUP_PREFIX"), TTL: legacyProcessTTL,
	}
	var sc *router.ServiceContext
	svc := &initializationTestService{name: legacyProcessService, initialize: func() error {
		stamp, err := json.Marshal(legacyProcessReady{MachineID: sc.Config.MachineID, InstanceID: sc.ServiceInstanceID, PID: os.Getpid()})
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(childDir, "entered"), stamp, 0600); err != nil {
			return err
		}
		for {
			if _, err := os.Stat(filepath.Join(childDir, "unblock")); err == nil {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
	}}
	sc = router.NewServiceContextWithConfig(svc, cfg)
	server := bareWebServer()
	server.prepareRunLifecycle()
	server.Port = router.DEFAULTPORT
	server.saveConfig = func(*config.ServerConfig) error { return nil }
	server.AddServiceContext(sc)
	if os.Getenv("CORE_LEGACY_STARTUP_SIGNAL") == "1" {
		server.ViewPort = -1
		server.Start()
		require.NoError(t, os.WriteFile(filepath.Join(childDir, "stopped"), nil, 0600))
		return
	}
	constructed, err := server.initializeServers([]*router.ServiceContext{sc})
	require.NoError(t, err)
	runner := service.NewServiceGroup()
	for _, transport := range constructed {
		runner.Add(transport)
	}
	server.runServiceGroup(runner)
}

func legacyStartupPorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, 0, n)
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	return ports
}

func legacyChildProcess(t *testing.T, addr, prefix string, httpPort, grpcPort int) (string, func()) {
	t.Helper()
	dir := t.TempDir()
	ports, err := json.Marshal(struct{ HTTP, GRPC int }{httpPort, grpcPort})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ports"), ports, 0600))
	logPath := filepath.Join(dir, "process.log")
	log, err := os.Create(logPath)
	require.NoError(t, err)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRedisLegacyAutoMachineIDChild$", "-test.v")
	cmd.Env = append(os.Environ(), "CORE_LEGACY_STARTUP_CHILD="+dir, "CORE_LEGACY_STARTUP_PREFIX="+prefix, "CORE_TEST_REDIS_ADDR="+addr)
	cmd.Stdout, cmd.Stderr = log, log
	require.NoError(t, cmd.Start())
	require.NoError(t, log.Close())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := func() {
		_ = cmd.Process.Kill()
		<-exited
	}
	t.Cleanup(func() {
		stop()
		output, err := os.ReadFile(logPath)
		if err == nil {
			t.Logf("子进程 PID=%d\n%s", cmd.Process.Pid, output)
			if strings.Contains(string(output), "WARNING: DATA RACE") {
				t.Errorf("子进程 PID=%d 发现数据竞争", cmd.Process.Pid)
			}
		}
	})
	return dir, stop
}

func waitLegacyChild(t *testing.T, dir string) legacyProcessReady {
	t.Helper()
	var ready legacyProcessReady
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "entered"))
		return err == nil && json.Unmarshal(data, &ready) == nil
	}, 6*time.Second, 10*time.Millisecond)
	return ready
}

func TestRedisLegacyAutoMachineIDSignalWhileInitialize(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" || runtime.GOOS == "windows" {
		t.Skip("需要独占 Redis 和支持 SIGTERM 的平台")
	}
	t.Setenv("CORE_LEGACY_STARTUP_SIGNAL", "1")
	ctx := context.Background()
	prefix := fmt.Sprintf("core:test:legacy-signal:%d", time.Now().UnixNano())
	reader, err := cluster.NewRedisProvider(addr, 0, prefix, legacyProcessTTL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	raw := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = raw.Close() })
	ports := legacyStartupPorts(t, 2)
	dir, _ := legacyChildProcess(t, addr, prefix, ports[0], ports[1])
	ready := waitLegacyChild(t, dir)
	process, err := os.FindProcess(ready.PID)
	require.NoError(t, err)
	require.NoError(t, process.Signal(syscall.SIGTERM))
	require.Eventually(t, func() bool {
		output, err := os.ReadFile(filepath.Join(dir, "process.log"))
		return err == nil && strings.Contains(string(output), "Got signal 15")
	}, time.Second, 10*time.Millisecond)
	competitor := &cluster.NodeInfo{ID: "old-after-signal", ServiceName: legacyProcessService, DataCenterID: 1, MachineID: int64(ready.MachineID)}
	require.ErrorIs(t, reader.Register(ctx, competitor), cluster.ErrSlotConflict, "仍在执行的初始化不能提前交出机器号")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unblock"), nil, 0600))
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "stopped"))
		return err == nil
	}, 4*time.Second, 10*time.Millisecond)
	events, err := raw.XRange(ctx, prefix+":events", "-", "+").Result()
	require.NoError(t, err)
	require.Empty(t, events, "候选退出前不得发出发现事件")
	require.NoError(t, reader.Register(ctx, competitor), "候选退出后立即释放槽位")
}

func legacyOldReader(t *testing.T, addr, prefix string) ([]*cluster.NodeInfo, bool) {
	t.Helper()
	probe := os.Getenv("CORE_LEGACY_OLD_DISCOVERY_PROBE")
	if probe == "" {
		return nil, false
	}
	data, err := exec.Command(probe, addr, prefix, legacyProcessService).CombinedOutput()
	require.NoError(t, err, "%s", data)
	t.Logf("v1.16.1 发现读者返回 %s", data)
	var nodes []*cluster.NodeInfo
	require.NoError(t, json.Unmarshal(data, &nodes))
	return nodes, true
}

func TestRedisLegacyAutoMachineIDConcurrentStartupAndTakeover(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("需要独占 CORE_TEST_REDIS_ADDR")
	}
	ctx := context.Background()
	prefix := fmt.Sprintf("core:test:legacy-process:%d", time.Now().UnixNano())
	reader, err := cluster.NewRedisProvider(addr, 0, prefix, 4*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	raw := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = raw.Close() })
	ports := legacyStartupPorts(t, 4)
	old := &cluster.NodeInfo{ID: "published-old-sdk", ServiceName: legacyProcessService, DataCenterID: 1,
		MachineID: 0, Address: "127.0.0.1", Port: ports[0], GRPCPort: ports[1]}
	require.NoError(t, reader.Register(ctx, old))
	aDir, _ := legacyChildProcess(t, addr, prefix, ports[0], ports[1])
	bDir, killB := legacyChildProcess(t, addr, prefix, ports[2], ports[3])
	a, b := waitLegacyChild(t, aDir), waitLegacyChild(t, bDir)
	require.ElementsMatch(t, []uint{1, 2}, []uint{a.MachineID, b.MachineID})
	require.NotEqual(t, a.InstanceID, b.InstanceID)
	t.Logf("两个真实进程首轮占号 %d/%d，旧 SDK 使用 0", a.MachineID, b.MachineID)
	require.NoError(t, reader.Deregister(ctx, old.ID))
	time.Sleep(2 * legacyProcessTTL)
	nodes, err := reader.List(ctx, legacyProcessService)
	require.NoError(t, err)
	require.Empty(t, nodes)
	if nodes, ok := legacyOldReader(t, addr, prefix); ok {
		require.Empty(t, nodes)
	}
	events, err := raw.XRange(ctx, prefix+":events", "-", "+").Result()
	require.NoError(t, err)
	require.Len(t, events, 2)
	for _, ev := range events {
		require.Equal(t, old.ID, ev.Values["node_id"])
	}
	slot := func(machine uint) string {
		return fmt.Sprintf("%s:slots:%s:1:%d", prefix, legacyProcessService, machine)
	}
	for _, id := range []uint{a.MachineID, b.MachineID} {
		ttl, err := raw.PTTL(ctx, slot(id)).Result()
		require.NoError(t, err)
		require.Positive(t, ttl)
	}

	killB()
	require.Eventually(t, func() bool {
		return raw.Exists(ctx, slot(b.MachineID)).Val() == 0
	}, 3*time.Second, 15*time.Millisecond)
	successor := &cluster.NodeInfo{ID: "old-sdk-takeover", ServiceName: legacyProcessService, DataCenterID: 1,
		MachineID: int64(b.MachineID), Address: "other-endpoint"}
	require.NoError(t, reader.Register(ctx, successor))
	require.NoError(t, os.WriteFile(filepath.Join(aDir, "unblock"), nil, 0600))
	var announced *cluster.NodeInfo
	require.Eventually(t, func() bool {
		current, err := reader.List(ctx, legacyProcessService, cluster.NodeStatusRunning)
		if err != nil {
			return false
		}
		for _, node := range current {
			if node.ServiceInstanceID == a.InstanceID {
				announced = node
				return true
			}
		}
		return false
	}, 6*time.Second, 10*time.Millisecond)
	require.Equal(t, old.Address, announced.Address)
	require.Equal(t, old.Port, announced.Port)
	require.Equal(t, old.GRPCPort, announced.GRPCPort)
	require.EqualValues(t, a.MachineID, announced.MachineID)
	httpConn, err := net.DialTimeout("tcp", net.JoinHostPort(announced.Address, strconv.Itoa(announced.Port)), time.Second)
	require.NoError(t, err)
	require.NoError(t, httpConn.Close())
	grpcConn, err := grpc.NewClient(net.JoinHostPort(announced.Address, strconv.Itoa(announced.GRPCPort)), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer grpcConn.Close()
	healthCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	health, err := healthpb.NewHealthClient(grpcConn).Check(healthCtx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, health.Status)
	if nodes, ok := legacyOldReader(t, addr, prefix); ok {
		require.Len(t, nodes, 2)
		require.Contains(t, []string{nodes[0].ServiceInstanceID, nodes[1].ServiceInstanceID}, a.InstanceID)
	}
	t.Logf("旧 SDK 读到候选协议、状态及复用端点 %s:%d/%d，gRPC=%s", announced.Address, announced.Port, announced.GRPCPort, health.Status)
}
