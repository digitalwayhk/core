// 本文件端到端验证 ServiceContext.PrepareGRPCDrain 在 Redis stable 与 legacy AutoMachineID 模式下的状态机与并发行为。
package router_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/router"
	grpctransport "github.com/digitalwayhk/core/pkg/server/transport/grpc"
	pb "github.com/digitalwayhk/core/pkg/server/transport/grpc/proto"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
)

type routerFakeRedisEntry struct {
	val       string
	expiresAt time.Time
}

type routerFakeStreamEntry struct {
	id     string
	values map[string]string
}

type routerFakeRedis struct {
	listener net.Listener
	mu       sync.Mutex
	kv       map[string]routerFakeRedisEntry
	sets     map[string]map[string]struct{}
	streams  map[string][]routerFakeStreamEntry
	seq      int64
	notify   chan struct{}
	closed   chan struct{}
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

func startRouterFakeRedis(t *testing.T) *routerFakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &routerFakeRedis{
		listener: ln,
		kv:       make(map[string]routerFakeRedisEntry),
		sets:     make(map[string]map[string]struct{}),
		streams:  make(map[string][]routerFakeStreamEntry),
		notify:   make(chan struct{}),
		closed:   make(chan struct{}),
		conns:    make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.close)
	return s
}

func (s *routerFakeRedis) addr() string { return s.listener.Addr().String() }

func (s *routerFakeRedis) close() {
	select {
	case <-s.closed:
		return
	default:
		close(s.closed)
	}
	_ = s.listener.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *routerFakeRedis) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		select {
		case <-s.closed:
			s.mu.Unlock()
			_ = conn.Close()
			return
		default:
			s.conns[conn] = struct{}{}
		}
		s.mu.Unlock()
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(conn)
	}
}

func (s *routerFakeRedis) handleConn(conn net.Conn) {
	rd := bufio.NewReader(conn)
	wr := bufio.NewWriter(conn)
	for {
		args, err := readRouterRESP(rd)
		if err != nil || len(args) == 0 {
			return
		}
		if strings.EqualFold(args[0], "QUIT") {
			_, _ = wr.WriteString("+OK\r\n")
			_ = wr.Flush()
			return
		}
		if err := s.writeResponse(wr, args); err != nil {
			return
		}
		if err := wr.Flush(); err != nil {
			return
		}
	}
}

func readRouterRESP(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line == "" {
		return nil, nil
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil || count < 0 {
		return nil, fmt.Errorf("invalid count %q", line)
	}
	args := make([]string, 0, count)
	for range count {
		hdr, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if len(hdr) == 0 || hdr[0] != '$' {
			return nil, fmt.Errorf("expected bulk string %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid bulk size %q", hdr)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(rd, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func (s *routerFakeRedis) evictLocked(now time.Time) {
	for k, e := range s.kv {
		if !e.expiresAt.IsZero() && now.After(e.expiresAt) {
			delete(s.kv, k)
		}
	}
}

func (s *routerFakeRedis) getLocked(now time.Time, key string) (string, bool) {
	s.evictLocked(now)
	e, ok := s.kv[key]
	if !ok {
		return "", false
	}
	return e.val, true
}

func (s *routerFakeRedis) setLocked(now time.Time, key, val string, ttlMs int64) {
	var exp time.Time
	if ttlMs > 0 {
		exp = now.Add(time.Duration(ttlMs) * time.Millisecond)
	}
	s.kv[key] = routerFakeRedisEntry{val: val, expiresAt: exp}
}

func (s *routerFakeRedis) xaddLocked(stream string, fields map[string]string) {
	s.seq++
	s.streams[stream] = append(s.streams[stream], routerFakeStreamEntry{
		id:     fmt.Sprintf("%d-0", s.seq),
		values: fields,
	})
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *routerFakeRedis) writeResponse(wr *bufio.Writer, args []string) error {
	cmd := strings.ToUpper(args[0])
	switch cmd {
	case "HELLO":
		_, err := wr.WriteString("-ERR unknown command 'HELLO'\r\n")
		return err
	case "CLIENT", "SELECT", "AUTH":
		_, err := wr.WriteString("+OK\r\n")
		return err
	case "PING":
		_, err := wr.WriteString("+PONG\r\n")
		return err
	case "GET":
		s.mu.Lock()
		val, ok := s.getLocked(time.Now(), args[1])
		s.mu.Unlock()
		if !ok {
			_, err := wr.WriteString("$-1\r\n")
			return err
		}
		_, err := fmt.Fprintf(wr, "$%d\r\n%s\r\n", len(val), val)
		return err
	case "DEL":
		s.mu.Lock()
		s.evictLocked(time.Now())
		deleted := 0
		for _, k := range args[1:] {
			if _, ok := s.kv[k]; ok {
				delete(s.kv, k)
				deleted++
			}
			if _, ok := s.sets[k]; ok {
				delete(s.sets, k)
				deleted++
			}
		}
		s.mu.Unlock()
		_, err := fmt.Fprintf(wr, ":%d\r\n", deleted)
		return err
	case "SMEMBERS":
		s.mu.Lock()
		members := make([]string, 0, len(s.sets[args[1]]))
		for m := range s.sets[args[1]] {
			members = append(members, m)
		}
		s.mu.Unlock()
		sort.Strings(members)
		if _, err := fmt.Fprintf(wr, "*%d\r\n", len(members)); err != nil {
			return err
		}
		for _, m := range members {
			if _, err := fmt.Fprintf(wr, "$%d\r\n%s\r\n", len(m), m); err != nil {
				return err
			}
		}
		return nil
	case "SREM":
		s.mu.Lock()
		rem := 0
		if set := s.sets[args[1]]; set != nil {
			for _, m := range args[2:] {
				if _, ok := set[m]; ok {
					delete(set, m)
					rem++
				}
			}
		}
		s.mu.Unlock()
		_, err := fmt.Fprintf(wr, ":%d\r\n", rem)
		return err
	case "SCAN":
		pattern := "*"
		for i := 2; i+1 < len(args); i += 2 {
			if strings.EqualFold(args[i], "MATCH") {
				pattern = args[i+1]
			}
		}
		s.mu.Lock()
		var matched []string
		for k := range s.sets {
			if ok, _ := path.Match(pattern, k); ok {
				matched = append(matched, k)
			}
		}
		s.mu.Unlock()
		sort.Strings(matched)
		_, _ = fmt.Fprintf(wr, "*2\r\n$1\r\n0\r\n*%d\r\n", len(matched))
		for _, k := range matched {
			_, _ = fmt.Fprintf(wr, "$%d\r\n%s\r\n", len(k), k)
		}
		return nil
	case "XREAD":
		var blockMs int64
		for i := 1; i+1 < len(args); i++ {
			if strings.EqualFold(args[i], "BLOCK") {
				blockMs, _ = strconv.ParseInt(args[i+1], 10, 64)
				break
			}
		}
		if blockMs > 0 {
			if blockMs > 25 {
				blockMs = 25
			}
			s.mu.Lock()
			ch := s.notify
			s.mu.Unlock()
			timer := time.NewTimer(time.Duration(blockMs) * time.Millisecond)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
			case <-s.closed:
				timer.Stop()
				return io.EOF
			}
		}
		_, err := wr.WriteString("$-1\r\n")
		return err
	case "EVALSHA":
		_, err := wr.WriteString("-NOSCRIPT No matching script. Please use EVAL.\r\n")
		return err
	case "EVAL":
		return s.handleEval(wr, args[1:])
	default:
		_, err := fmt.Fprintf(wr, "-ERR unsupported command %s\r\n", cmd)
		return err
	}
}

func (s *routerFakeRedis) handleEval(wr *bufio.Writer, rest []string) error {
	script := rest[0]
	numKeys, err := strconv.Atoi(rest[1])
	if err != nil || len(rest) < 2+numKeys {
		_, werr := wr.WriteString("-ERR invalid EVAL\r\n")
		return werr
	}
	keys := rest[2 : 2+numKeys]
	argv := rest[2+numKeys:]
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.evictLocked(now)

	switch {
	case strings.Contains(script, "local owner=redis.call('GET',KEYS[1])") && strings.Contains(script, "'upsert'"):
		owner, ok := s.getLocked(now, keys[0])
		acquire := argv[5] == "1"
		if !ok && !acquire {
			_, err := wr.WriteString(":-2\r\n")
			return err
		}
		if ok && owner != argv[0] && (!acquire || prefix20Router(owner) >= prefix20Router(argv[0])) {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		ttlMs, _ := strconv.ParseInt(argv[2], 10, 64)
		s.setLocked(now, keys[0], argv[0], 0)
		s.setLocked(now, keys[1], argv[1], ttlMs)
		s.setLocked(now, keys[2], argv[3], ttlMs)
		if s.sets[keys[3]] == nil {
			s.sets[keys[3]] = make(map[string]struct{})
		}
		s.sets[keys[3]][argv[4]] = struct{}{}
		s.xaddLocked(keys[4], map[string]string{"service": argv[3], "action": "upsert", "node_id": argv[4]})
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "local deleted=redis.call('DEL',KEYS[2],KEYS[3])") && strings.Contains(script, "if not owner then return -2 end"):
		owner, ok := s.getLocked(now, keys[0])
		if !ok {
			_, err := wr.WriteString(":-2\r\n")
			return err
		}
		if owner != argv[0] {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		delCnt := s.delCountLocked(keys[1], keys[2])
		remCnt := s.sremCountLocked(keys[3], argv[2])
		if delCnt > 0 || remCnt > 0 {
			s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[2]})
		}
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "if not owner then return -2 end"):
		owner, ok := s.getLocked(now, keys[0])
		if !ok {
			_, err := wr.WriteString(":-2\r\n")
			return err
		}
		if owner != argv[0] {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		s.delCountLocked(keys[1], keys[2])
		s.sremCountLocked(keys[3], argv[2])
		s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[2]})
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "if owner and owner ~= ARGV[1] then return 0 end"):
		owner, ok := s.getLocked(now, keys[0])
		if ok && owner != argv[0] {
			_, err := wr.WriteString(":0\r\n")
			return err
		}
		ttlMs, _ := strconv.ParseInt(argv[1], 10, 64)
		s.setLocked(now, keys[0], argv[0], ttlMs)
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "return redis.call('PEXPIRE', KEYS[1], ARGV[2])"):
		owner, ok := s.getLocked(now, keys[0])
		if !ok || owner != argv[0] {
			_, err := wr.WriteString(":0\r\n")
			return err
		}
		ttlMs, _ := strconv.ParseInt(argv[1], 10, 64)
		s.setLocked(now, keys[0], owner, ttlMs)
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "redis.call('PEXPIRE', KEYS[1], ARGV[4])"):
		if _, ok := s.getLocked(now, keys[5]); ok {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		owner, hasOwner := s.getLocked(now, keys[0])
		delCnt := s.delCountLocked(keys[1], keys[2])
		remCnt := s.sremCountLocked(keys[3], argv[0])
		if delCnt > 0 || remCnt > 0 {
			s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[0]})
		}
		if hasOwner && owner != argv[0] {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		if hasOwner && owner == argv[0] {
			ttlMs, _ := strconv.ParseInt(argv[3], 10, 64)
			s.setLocked(now, keys[0], owner, ttlMs)
		}
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "if redis.call('EXISTS', KEYS[2], KEYS[3]) > 0"):
		if owner, ok := s.getLocked(now, keys[0]); ok && owner == argv[0] {
			delete(s.kv, keys[0])
		}
		if _, ok := s.kv[keys[1]]; ok {
			delete(s.kv, keys[1])
			delete(s.kv, keys[2])
			s.sremCountLocked(keys[3], argv[0])
			s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[0]})
		} else if _, ok := s.kv[keys[2]]; ok {
			delete(s.kv, keys[2])
			s.sremCountLocked(keys[3], argv[0])
			s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[0]})
		}
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "if ARGV[6] == '1'"):
		if _, ok := s.getLocked(now, keys[5]); ok {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		owner, ok := s.getLocked(now, keys[0])
		if argv[5] == "1" && (!ok || owner != argv[0]) {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		if ok && owner != argv[0] {
			_, err := wr.WriteString(":0\r\n")
			return err
		}
		ttlMs, _ := strconv.ParseInt(argv[2], 10, 64)
		s.setLocked(now, keys[0], argv[0], ttlMs)
		s.setLocked(now, keys[1], argv[1], ttlMs)
		s.setLocked(now, keys[2], argv[3], ttlMs)
		if s.sets[keys[3]] == nil {
			s.sets[keys[3]] = make(map[string]struct{})
		}
		s.sets[keys[3]][argv[0]] = struct{}{}
		s.xaddLocked(keys[4], map[string]string{"service": argv[3], "action": "upsert", "node_id": argv[0]})
		_, err := wr.WriteString(":1\r\n")
		return err
	case strings.Contains(script, "if redis.call('EXISTS', KEYS[6]) == 1 then return -1 end"):
		if _, ok := s.getLocked(now, keys[5]); ok {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		if owner, ok := s.getLocked(now, keys[0]); ok && owner == argv[0] {
			delete(s.kv, keys[0])
		}
		s.delCountLocked(keys[1], keys[2])
		s.sremCountLocked(keys[3], argv[0])
		s.xaddLocked(keys[4], map[string]string{"service": argv[1], "action": "delete", "node_id": argv[0]})
		_, err := wr.WriteString(":1\r\n")
		return err
	default:
		_, err := wr.WriteString("-ERR unrecognized script\r\n")
		return err
	}
}

func prefix20Router(s string) string {
	if len(s) <= 20 {
		return s
	}
	return s[:20]
}

func (s *routerFakeRedis) delCountLocked(keys ...string) int {
	n := 0
	for _, k := range keys {
		if _, ok := s.kv[k]; ok {
			delete(s.kv, k)
			n++
		}
	}
	return n
}

func (s *routerFakeRedis) sremCountLocked(key, member string) int {
	set := s.sets[key]
	if set == nil {
		return 0
	}
	if _, ok := set[member]; !ok {
		return 0
	}
	delete(set, member)
	return 1
}

func (s *routerFakeRedis) hasPrefixKey(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked(time.Now())
	for k := range s.kv {
		if strings.Contains(k, substr) {
			return true
		}
	}
	return false
}

func newPreDrainGRPCServer(t *testing.T, sc *router.ServiceContext, handler func(context.Context, *types.PayLoad) ([]byte, error)) *grpctransport.Server {
	t.Helper()
	srv, err := grpctransport.NewServer("127.0.0.1:0", config.GRPCTransportConfig{
		Security: config.GRPCSecurityConfig{Mode: "insecure"},
	}, handler)
	require.NoError(t, err)
	sc.SetGRPCServer(srv)
	go srv.Start()
	select {
	case <-srv.Ready():
	case <-time.After(time.Second):
		t.Fatal("gRPC server ready timeout")
	}
	return srv
}

func TestPrepareGRPCDrainParameterAndEligibilityRejections(t *testing.T) {
	sc := router.NewServiceContextWithConfig(&instrumentedService{name: uniqueServiceName("predrain-reject")}, testServiceConfig("x", 0))
	t.Cleanup(func() { sc.SetRunState(false) })

	// 参数校验
	require.EqualError(t, sc.PrepareGRPCDrain(nil, time.Second), "grpc pre-drain: context and positive handoff window are required")
	require.EqualError(t, sc.PrepareGRPCDrain(context.Background(), 0), "grpc pre-drain: context and positive handoff window are required")
	require.EqualError(t, sc.PrepareGRPCDrain(context.Background(), time.Second), "grpc pre-drain: context must have a deadline")

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	require.EqualError(t, sc.PrepareGRPCDrain(shortCtx, 100*time.Millisecond), "grpc pre-drain: deadline must cover the handoff window")

	// 本地 provider 与未启动的服务被拒绝
	validCtx, validCancel := context.WithTimeout(context.Background(), time.Second)
	defer validCancel()
	require.EqualError(t, sc.PrepareGRPCDrain(validCtx, 50*time.Millisecond),
		"grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")

	// 即使挂载标准 gRPC 并启动，LocalProvider 也不允许预排空
	_ = newPreDrainGRPCServer(t, sc, func(context.Context, *types.PayLoad) ([]byte, error) { return []byte("ok"), nil })
	sc.SetRunState(true)
	require.EqualError(t, sc.PrepareGRPCDrain(validCtx, 50*time.Millisecond),
		"grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")
}

func TestPrepareGRPCDrainRejectsFixedRedisAndNonStandardGRPC(t *testing.T) {
	redis := startRouterFakeRedis(t)
	prefix := fmt.Sprintf("core:test:fixed-redis:%d", time.Now().UnixNano())
	name := uniqueServiceName("predrain-fixed")
	cfg := config.NewServiceDefaultConfig(name, 0)
	cfg.Cluster.AdvertiseAddress = "127.0.0.1"
	cfg.Cluster.Mode = "on"
	cfg.Cluster.Provider = "redis"
	cfg.Cluster.HeartbeatInterval = 50 * time.Millisecond
	cfg.Cluster.Claim.AutoMachineID = false
	cfg.Cluster.Providers.Redis = config.RedisProviderConfig{Addr: redis.addr(), Prefix: prefix, TTL: 2 * time.Second}
	cfg.MQ.Mode = "off"
	sc := router.NewServiceContextWithConfig(&instrumentedService{name: name}, cfg)
	t.Cleanup(func() { sc.SetRunState(false) })

	// 非标准 GRPCServerLifecycle 拒绝
	fakeGRPC := newReadyGRPCServer(nil)
	fakeGRPC.MarkReady()
	sc.SetGRPCServer(fakeGRPC)
	sc.SetRunState(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.EqualError(t, sc.PrepareGRPCDrain(ctx, 20*time.Millisecond),
		"grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")

	// 标准 gRPC + 固定编号 Redis（非 AutoMachineID、非 stable）同样拒绝
	name2 := uniqueServiceName("predrain-fixed-std")
	cfg2 := config.NewServiceDefaultConfig(name2, 0)
	cfg2.Cluster.AdvertiseAddress = "127.0.0.1"
	cfg2.Cluster.Mode = "on"
	cfg2.Cluster.Provider = "redis"
	cfg2.Cluster.HeartbeatInterval = 50 * time.Millisecond
	cfg2.Cluster.Claim.AutoMachineID = false
	cfg2.Cluster.Providers.Redis = config.RedisProviderConfig{Addr: redis.addr(), Prefix: prefix + "-2", TTL: 2 * time.Second}
	cfg2.MQ.Mode = "off"
	sc2 := router.NewServiceContextWithConfig(&instrumentedService{name: name2}, cfg2)
	t.Cleanup(func() { sc2.SetRunState(false) })
	_ = newPreDrainGRPCServer(t, sc2, func(context.Context, *types.PayLoad) ([]byte, error) { return []byte("ok"), nil })
	sc2.SetRunState(true)
	require.EqualError(t, sc2.PrepareGRPCDrain(ctx, 20*time.Millisecond),
		"grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")
}

func TestPrepareGRPCDrainEndToEndLegacyRedisAndStableRedis(t *testing.T) {
	for _, mode := range []string{"legacy-auto", "stable"} {
		t.Run(mode, func(t *testing.T) {
			redis := startRouterFakeRedis(t)
			prefix := fmt.Sprintf("core:test:e2e-%s:%d", mode, time.Now().UnixNano())
			svcName := uniqueServiceName("predrain-" + mode)

			cfg := config.NewServiceDefaultConfig(svcName, 0)
			cfg.Host = "127.0.0.1"
			cfg.Cluster.AdvertiseAddress = "127.0.0.1"
			cfg.Cluster.Mode = "on"
			cfg.Cluster.Provider = "redis"
			cfg.Cluster.HeartbeatInterval = 15 * time.Millisecond
			cfg.Cluster.Providers.Redis = config.RedisProviderConfig{Addr: redis.addr(), Prefix: prefix, TTL: 5 * time.Second}
			cfg.MQ.Mode = "off"
			cfg.Transport.Internal = ""
			cfg.Transport.Fallback = nil
			cfg.DataCenterID = 1
			cfg.MachineID = 0

			if mode == "legacy-auto" {
				cfg.Cluster.Claim.AutoMachineID = true
				cfg.Cluster.Claim.MachineIDMax = 3
			} else {
				root := t.TempDir()
				idFile := filepath.Join(root, "instance", "identity.json")
				require.NoError(t, identity.Create(idFile, svcName, "inst-a"))
				cfg.Cluster.IdentityMode = "stable"
				cfg.Cluster.IdentityFile = idFile
				cfg.Cluster.InstanceID = "inst-a"
				cfg.IDGenerator = &config.IDGeneratorConfig{
					Provider: "local", Namespace: "test", Epoch: "epoch-a",
					LocalDevelopment: true, LocalPath: filepath.Join(root, "authority.json"),
					ReservationWindow: time.Millisecond, StartupTimeout: time.Second,
				}
				auth, _, err := identity.BuildAuthority(cfg.IDGenerator)
				require.NoError(t, err)
				require.NoError(t, auth.Initialize(context.Background()))
				require.NoError(t, auth.Close())
			}

			sc := router.NewServiceContextWithConfig(&instrumentedService{name: svcName}, cfg)
			t.Cleanup(func() { sc.SetRunState(false) })

			entered := make(chan struct{})
			release := make(chan struct{})
			var rpcOnce sync.Once
			grpcSrv := newPreDrainGRPCServer(t, sc, func(ctx context.Context, _ *types.PayLoad) ([]byte, error) {
				rpcOnce.Do(func() { close(entered) })
				select {
				case <-release:
					return []byte("drained-ok"), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})

			// 先验证 migration active 时拒绝 pre-drain，Rollback 后恢复空闲。
			sc.SetRunState(true)
			nodes, err := sc.ClusterProvider.List(context.Background(), svcName, cluster.NodeStatusRunning)
			require.NoError(t, err)
			require.Len(t, nodes, 1)

			// stable 模式下 BeginProviderSwitch 目标需要 OwnedRegistry；LocalProvider 已实现 OwnedRegistry。
			migrationTarget := cluster.NewLocalProvider(time.Second, time.Second, time.Second)
			migrationTarget.Start()
			require.NoError(t, sc.BeginProviderSwitch(context.Background(), migrationTarget))
			migrateCtx, migrateCancel := context.WithTimeout(context.Background(), time.Second)
			require.EqualError(t, sc.PrepareGRPCDrain(migrateCtx, 40*time.Millisecond), "grpc pre-drain: discovery provider migration must be idle")
			migrateCancel()
			require.NoError(t, sc.RollbackProviderSwitch(context.Background()))

			// 启动一个在途 gRPC 调用并阻塞之，同时连接健康检查客户端。
			conn, err := googlegrpc.NewClient(grpcSrv.Address(), googlegrpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			defer conn.Close()
			healthResp, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
			require.NoError(t, err)
			assert.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, healthResp.Status)

			rpcResult := make(chan error, 1)
			go func() {
				resp, callErr := pb.NewCoreTransportClient(conn).Call(context.Background(), &pb.PayloadRequest{})
				if callErr == nil && string(resp.Data) != "drained-ok" {
					callErr = fmt.Errorf("unexpected response: %q", resp.Data)
				}
				rpcResult <- callErr
			}()
			<-entered

			// 第一次预排空：budget (180ms) 覆盖 handoff (120ms)，但在途 RPC 仍在阻塞，因此 WaitPreDrain 超时。
			firstCtx, firstCancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
			defer firstCancel()
			firstResult := make(chan error, 1)
			go func() {
				firstResult <- sc.PrepareGRPCDrain(firstCtx, 120*time.Millisecond)
			}()

			// handoff 窗口内：发现已摘除且 gRPC health 立即切为 NOT_SERVING，同时在途连接仍可检查健康。
			require.Eventually(t, func() bool {
				list, listErr := sc.ClusterProvider.List(context.Background(), svcName, cluster.NodeStatusRunning)
				return listErr == nil && len(list) == 0
			}, time.Second, 5*time.Millisecond)
			healthAfter, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
			require.NoError(t, err)
			assert.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, healthAfter.Status)
			assert.False(t, grpcSrv.Check())

			err = <-firstResult
			require.Error(t, err)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Contains(t, err.Error(), "grpc pre-drain: wait for accepted RPCs:")

			// 验证排空超时后，发现仍处于摘除状态，而 slot/owner 保留。
			nodesAfterWithdraw, err := sc.ClusterProvider.List(context.Background(), svcName, cluster.NodeStatusRunning)
			require.NoError(t, err)
			assert.Empty(t, nodesAfterWithdraw)
			if mode == "legacy-auto" {
				assert.True(t, redis.hasPrefixKey(":slots:"), "legacy 槽位在进程退出前必须继续保留")
			} else {
				assert.True(t, redis.hasPrefixKey(":owners:"), "stable owner 在进程退出前必须继续保留")
			}

			// Pre-draining 期间不允许再发起 Provider 迁移。
			rejectedTarget := cluster.NewLocalProvider(time.Second, time.Second, time.Second)
			rejectedTarget.Start()
			require.ErrorContains(t, sc.BeginProviderSwitch(context.Background(), rejectedTarget), "pre-draining")

			// 更换不同的 handoff 窗口重试必须被拒绝。
			badRetryCtx, badRetryCancel := context.WithTimeout(context.Background(), time.Second)
			defer badRetryCancel()
			require.EqualError(t, sc.PrepareGRPCDrain(badRetryCtx, 80*time.Millisecond),
				"grpc pre-drain: retry requires the original handoff window")

			// 放行在途 RPC 并使用原 handoff 重试：应当成功且不停止 ServiceContext 本身。
			close(release)
			require.NoError(t, <-rpcResult)

			retryCtx, retryCancel := context.WithTimeout(context.Background(), time.Second)
			defer retryCancel()
			require.NoError(t, sc.PrepareGRPCDrain(retryCtx, 120*time.Millisecond))
			// 再次幂等调用立即成功。
			require.NoError(t, sc.PrepareGRPCDrain(retryCtx, 120*time.Millisecond))

			assert.True(t, sc.IsRun(), "PrepareGRPCDrain 成功后不得自行关闭进程或 ServiceContext")
			assert.NoError(t, sc.RuntimeError())
			select {
			case failErr := <-sc.Failure():
				t.Fatalf("正常预排空不得发布 Runtime Failure: %v", failErr)
			default:
			}

			// 等待超过几个心跳周期，确保心跳彻底停止不会重新公告发现。
			time.Sleep(45 * time.Millisecond)
			nodesLater, err := sc.ClusterProvider.List(context.Background(), svcName, cluster.NodeStatusRunning)
			require.NoError(t, err)
			assert.Empty(t, nodesLater)

			// 最终正常停机，legacy 槽位彻底清理，无错误退出。
			sc.SetRunState(false)
			assert.NoError(t, sc.RuntimeError())
			assert.NoError(t, sc.ShutdownError())
			if mode == "legacy-auto" {
				assert.False(t, redis.hasPrefixKey(":slots:"), "停机后 legacy 槽位必须清理干净")
			}
		})
	}
}

func TestPrepareGRPCDrainConcurrentShutdownWakesHandoff(t *testing.T) {
	redis := startRouterFakeRedis(t)
	prefix := fmt.Sprintf("core:test:shutdown-wake:%d", time.Now().UnixNano())
	svcName := uniqueServiceName("predrain-wake")

	cfg := config.NewServiceDefaultConfig(svcName, 0)
	cfg.Host = "127.0.0.1"
	cfg.Cluster.AdvertiseAddress = "127.0.0.1"
	cfg.Cluster.Mode = "on"
	cfg.Cluster.Provider = "redis"
	cfg.Cluster.Claim.AutoMachineID = true
	cfg.Cluster.Claim.MachineIDMax = 3
	cfg.Cluster.Providers.Redis = config.RedisProviderConfig{Addr: redis.addr(), Prefix: prefix, TTL: 5 * time.Second}
	cfg.MQ.Mode = "off"
	cfg.Transport.Internal = ""
	cfg.Transport.Fallback = nil
	cfg.DataCenterID = 1

	sc := router.NewServiceContextWithConfig(&instrumentedService{name: svcName}, cfg)
	_ = newPreDrainGRPCServer(t, sc, func(context.Context, *types.PayLoad) ([]byte, error) { return []byte("ok"), nil })
	sc.SetRunState(true)

	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		done <- sc.PrepareGRPCDrain(ctx, 2*time.Second)
	}()

	// 等到发现已被摘除进入 2s handoff 等待时立即触发 SetRunState(false)，验证立即唤醒退出、不死锁不傻等 2s。
	require.Eventually(t, func() bool {
		nodes, err := sc.ClusterProvider.List(context.Background(), svcName, cluster.NodeStatusRunning)
		return err == nil && len(nodes) == 0
	}, time.Second, 5*time.Millisecond)

	startStop := time.Now()
	sc.SetRunState(false)
	var drainErr error
	select {
	case drainErr = <-done:
	case <-time.After(time.Second):
		t.Fatal("并发 SetRunState(false) 时 PrepareGRPCDrain 被阻塞或死锁")
	}
	require.Less(t, time.Since(startStop), time.Second)
	require.True(t, errors.Is(drainErr, errPreDrainUnavailableForAssert()) || strings.Contains(drainErr.Error(), "requires a running Redis"),
		"got unexpected error: %v", drainErr)
	assert.NoError(t, sc.ShutdownError())
}

func errPreDrainUnavailableForAssert() error {
	return errors.New("grpc pre-drain: requires a running Redis stable or legacy AutoMachineID service with the standard gRPC listener")
}
