// 本文件使用进程内 RESP2 测试桩与可选真实 Redis 验证 gRPC 预排空相关的发现摘除、租约保留与成员退避。
package cluster

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type preDrainRedisEntry struct {
	val       string
	expiresAt time.Time
}

type preDrainStreamEntry struct {
	id     string
	values map[string]string
}

type preDrainFakeRedis struct {
	listener net.Listener
	mu       sync.Mutex
	kv       map[string]preDrainRedisEntry
	sets     map[string]map[string]struct{}
	streams  map[string][]preDrainStreamEntry
	seq      int64
	notify   chan struct{}
	closed   chan struct{}
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

func startPreDrainFakeRedis(t *testing.T) *preDrainFakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &preDrainFakeRedis{
		listener: ln,
		kv:       make(map[string]preDrainRedisEntry),
		sets:     make(map[string]map[string]struct{}),
		streams:  make(map[string][]preDrainStreamEntry),
		notify:   make(chan struct{}),
		closed:   make(chan struct{}),
		conns:    make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.close)
	return s
}

func (s *preDrainFakeRedis) addr() string { return s.listener.Addr().String() }

func (s *preDrainFakeRedis) close() {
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

func (s *preDrainFakeRedis) serve() {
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

func (s *preDrainFakeRedis) handleConn(conn net.Conn) {
	rd := bufio.NewReader(conn)
	wr := bufio.NewWriter(conn)
	for {
		args, err := readRESPCommand(rd)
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

func readRESPCommand(rd *bufio.Reader) ([]string, error) {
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
		return nil, fmt.Errorf("invalid array count: %q", line)
	}
	args := make([]string, 0, count)
	for range count {
		hdr, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if len(hdr) == 0 || hdr[0] != '$' {
			return nil, fmt.Errorf("expected bulk header, got %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid bulk size: %q", hdr)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(rd, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func (s *preDrainFakeRedis) evictExpiredLocked(now time.Time) {
	for k, e := range s.kv {
		if !e.expiresAt.IsZero() && now.After(e.expiresAt) {
			delete(s.kv, k)
		}
	}
}

func (s *preDrainFakeRedis) getLocked(now time.Time, key string) (string, bool) {
	s.evictExpiredLocked(now)
	e, ok := s.kv[key]
	if !ok {
		return "", false
	}
	return e.val, true
}

func (s *preDrainFakeRedis) setLocked(now time.Time, key, val string, ttlMs int64) {
	var exp time.Time
	if ttlMs > 0 {
		exp = now.Add(time.Duration(ttlMs) * time.Millisecond)
	}
	s.kv[key] = preDrainRedisEntry{val: val, expiresAt: exp}
}

func (s *preDrainFakeRedis) xaddLocked(stream string, fields map[string]string) {
	s.seq++
	id := fmt.Sprintf("%d-0", s.seq)
	s.streams[stream] = append(s.streams[stream], preDrainStreamEntry{id: id, values: fields})
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *preDrainFakeRedis) writeResponse(wr *bufio.Writer, args []string) error {
	cmd := strings.ToUpper(args[0])
	switch cmd {
	case "HELLO":
		_, err := wr.WriteString("-ERR unknown command 'HELLO'\r\n")
		return err
	case "CLIENT", "SELECT", "AUTH":
		_, err := wr.WriteString("+OK\r\n")
		return err
	case "PING":
		if len(args) > 1 {
			return writeRESPBulk(wr, args[1])
		}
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
		return writeRESPBulk(wr, val)
	case "DEL":
		s.mu.Lock()
		s.evictExpiredLocked(time.Now())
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
			if _, ok := s.streams[k]; ok {
				delete(s.streams, k)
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
		return writeRESPStringArray(wr, members)
	case "SREM":
		s.mu.Lock()
		removed := 0
		if set := s.sets[args[1]]; set != nil {
			for _, m := range args[2:] {
				if _, ok := set[m]; ok {
					delete(set, m)
					removed++
				}
			}
		}
		s.mu.Unlock()
		_, err := fmt.Fprintf(wr, ":%d\r\n", removed)
		return err
	case "SCAN":
		pattern := "*"
		for i := 2; i+1 < len(args); i += 2 {
			if strings.EqualFold(args[i], "MATCH") {
				pattern = args[i+1]
			}
		}
		s.mu.Lock()
		s.evictExpiredLocked(time.Now())
		seen := make(map[string]struct{})
		var matched []string
		for k := range s.sets {
			if ok, _ := path.Match(pattern, k); ok {
				seen[k] = struct{}{}
				matched = append(matched, k)
			}
		}
		s.mu.Unlock()
		sort.Strings(matched)
		_, _ = wr.WriteString("*2\r\n$1\r\n0\r\n")
		return writeRESPStringArray(wr, matched)
	case "XREAD":
		var blockMs int64
		streamIdx := -1
		for i := 1; i < len(args); i++ {
			if strings.EqualFold(args[i], "BLOCK") && i+1 < len(args) {
				blockMs, _ = strconv.ParseInt(args[i+1], 10, 64)
				i++
			} else if strings.EqualFold(args[i], "STREAMS") && i+2 < len(args) {
				streamIdx = i + 1
				break
			}
		}
		if streamIdx < 0 {
			_, err := wr.WriteString("$-1\r\n")
			return err
		}
		streamKey, lastID := args[streamIdx], args[streamIdx+1]
		s.mu.Lock()
		entries := append([]preDrainStreamEntry(nil), s.streams[streamKey]...)
		ch := s.notify
		s.mu.Unlock()
		if lastID != "$" && len(entries) > 0 {
			var newer []preDrainStreamEntry
			for _, e := range entries {
				if e.id > lastID {
					newer = append(newer, e)
				}
			}
			if len(newer) > 0 {
				return writeRESPXRead(wr, streamKey, newer)
			}
		}
		if blockMs > 0 {
			if blockMs > 30 {
				blockMs = 30
			}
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

func (s *preDrainFakeRedis) handleEval(wr *bufio.Writer, rest []string) error {
	if len(rest) < 2 {
		_, err := wr.WriteString("-ERR wrong number of arguments for EVAL\r\n")
		return err
	}
	script := rest[0]
	numKeys, err := strconv.Atoi(rest[1])
	if err != nil || len(rest) < 2+numKeys {
		_, werr := wr.WriteString("-ERR invalid numkeys\r\n")
		return werr
	}
	keys := rest[2 : 2+numKeys]
	argv := rest[2+numKeys:]
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.evictExpiredLocked(now)

	switch {
	case strings.Contains(script, "local owner=redis.call('GET',KEYS[1])") && strings.Contains(script, "'upsert'"):
		owner, ok := s.getLocked(now, keys[0])
		acquire := argv[5] == "1"
		if !ok && !acquire {
			_, err := wr.WriteString(":-2\r\n")
			return err
		}
		if ok && owner != argv[0] && (!acquire || prefix20(owner) >= prefix20(argv[0])) {
			_, err := wr.WriteString(":-1\r\n")
			return err
		}
		ttlMs, _ := strconv.ParseInt(argv[2], 10, 64)
		s.setLocked(now, keys[0], argv[0], 0)
		s.setLocked(now, keys[1], argv[1], ttlMs)
		s.setLocked(now, keys[2], argv[3], ttlMs)
		s.saddLocked(keys[3], argv[4])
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
		if s.existsCountLocked(keys[1], keys[2]) > 0 {
			s.delCountLocked(keys[1], keys[2])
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
		s.saddLocked(keys[3], argv[0])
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
		_, err := wr.WriteString("-ERR unrecognized eval script\r\n")
		return err
	}
}

func prefix20(s string) string {
	if len(s) <= 20 {
		return s
	}
	return s[:20]
}

func (s *preDrainFakeRedis) saddLocked(key, member string) {
	set := s.sets[key]
	if set == nil {
		set = make(map[string]struct{})
		s.sets[key] = set
	}
	set[member] = struct{}{}
}

func (s *preDrainFakeRedis) delCountLocked(keys ...string) int {
	n := 0
	for _, k := range keys {
		if _, ok := s.kv[k]; ok {
			delete(s.kv, k)
			n++
		}
	}
	return n
}

func (s *preDrainFakeRedis) existsCountLocked(keys ...string) int {
	n := 0
	for _, k := range keys {
		if _, ok := s.kv[k]; ok {
			n++
		}
	}
	return n
}

func (s *preDrainFakeRedis) sremCountLocked(key, member string) int {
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

func (s *preDrainFakeRedis) hasKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.getLocked(time.Now(), key)
	return ok
}

func (s *preDrainFakeRedis) deleteKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kv, key)
}

func (s *preDrainFakeRedis) streamActions(key, nodeID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var actions []string
	for _, e := range s.streams[key] {
		if e.values["node_id"] == nodeID {
			actions = append(actions, e.values["action"])
		}
	}
	return actions
}

func writeRESPBulk(wr *bufio.Writer, s string) error {
	_, err := fmt.Fprintf(wr, "$%d\r\n%s\r\n", len(s), s)
	return err
}

func writeRESPStringArray(wr *bufio.Writer, items []string) error {
	if _, err := fmt.Fprintf(wr, "*%d\r\n", len(items)); err != nil {
		return err
	}
	for _, item := range items {
		if err := writeRESPBulk(wr, item); err != nil {
			return err
		}
	}
	return nil
}

func writeRESPXRead(wr *bufio.Writer, streamKey string, entries []preDrainStreamEntry) error {
	if _, err := fmt.Fprintf(wr, "*1\r\n*2\r\n"); err != nil {
		return err
	}
	if err := writeRESPBulk(wr, streamKey); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(wr, "*%d\r\n", len(entries)); err != nil {
		return err
	}
	for _, e := range entries {
		if _, err := fmt.Fprintf(wr, "*2\r\n"); err != nil {
			return err
		}
		if err := writeRESPBulk(wr, e.id); err != nil {
			return err
		}
		kvList := make([]string, 0, len(e.values)*2)
		keys := make([]string, 0, len(e.values))
		for k := range e.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kvList = append(kvList, k, e.values[k])
		}
		if err := writeRESPStringArray(wr, kvList); err != nil {
			return err
		}
	}
	return nil
}

func TestRedisWithdrawOwnedDiscoveryPreservesOwnerAndIdempotent(t *testing.T) {
	redis := startPreDrainFakeRedis(t)
	prefix := fmt.Sprintf("core:test:owned-withdraw:%d", time.Now().UnixNano())
	p, err := NewRedisProvider(redis.addr(), 0, prefix, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	ctx := context.Background()
	n := &NodeInfo{ID: "trade-stable-a", ServiceName: "trade", ServiceInstanceID: "a", MachineID: 1, DataCenterID: 1, Address: "127.0.0.1", Port: 8080, GRPCPort: 18080}
	owner1 := RegistrationOwner{BootID: "boot-1", Epoch: 1}
	require.NoError(t, p.AcquireRegistration(ctx, n, owner1))
	require.True(t, redis.hasKey(prefix+":owners:"+n.ID))

	// 首次摘除：节点消失，持久 owner 保留，发送一次 delete。
	require.NoError(t, p.WithdrawOwnedDiscovery(ctx, n, owner1))
	_, err = p.Get(ctx, n.ID)
	require.ErrorIs(t, err, ErrNodeNotFound)
	require.True(t, redis.hasKey(prefix+":owners:"+n.ID))
	assert.Equal(t, []string{"upsert", "delete"}, redis.streamActions(p.eventsKey(), n.ID))

	// 重复摘除幂等，不重复发 delete 事件。
	require.NoError(t, p.WithdrawOwnedDiscovery(ctx, n, owner1))
	assert.Equal(t, []string{"upsert", "delete"}, redis.streamActions(p.eventsKey(), n.ID))

	// 更高世代接管后，旧世代摘除返回 ErrRegistrationFenced。
	owner2 := RegistrationOwner{BootID: "boot-2", Epoch: 2}
	require.NoError(t, p.AcquireRegistration(ctx, n, owner2))
	require.ErrorIs(t, p.WithdrawOwnedDiscovery(ctx, n, owner1), ErrRegistrationFenced)
	_, err = p.Get(ctx, n.ID)
	require.NoError(t, err)

	// owner 丢失时返回 ErrRegistrationAuthorityMissing。
	redis.deleteKey(prefix + ":owners:" + n.ID)
	require.ErrorIs(t, p.WithdrawOwnedDiscovery(ctx, n, owner2), ErrRegistrationAuthorityMissing)
}

func TestLegacyMachineIDLeaseWithdrawKeepsSlotUntilRelease(t *testing.T) {
	redis := startPreDrainFakeRedis(t)
	prefix := fmt.Sprintf("core:test:legacy-withdraw:%d", time.Now().UnixNano())
	p, err := NewRedisProvider(redis.addr(), 0, prefix, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	otherProvider, err := NewRedisProvider(redis.addr(), 0, prefix+"-other", time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = otherProvider.Close() })

	ctx := context.Background()
	n := &NodeInfo{ID: "trade-1-0-a", ServiceName: "trade", ServiceInstanceID: "a", DataCenterID: 1, MachineID: 0, Address: "127.0.0.1", Port: 8080, GRPCPort: 18080}
	lease, err := p.ReserveLegacyMachineID(ctx, n)
	require.NoError(t, err)
	assert.True(t, lease.AppliesTo(p, n.ID))
	assert.False(t, lease.AppliesTo(p, "other-node"))
	assert.False(t, lease.AppliesTo(otherProvider, n.ID))
	assert.False(t, lease.AppliesTo(NewLocalProvider(time.Second, time.Second, time.Second), n.ID))

	require.NoError(t, lease.Publish(ctx, n))
	require.NoError(t, lease.WithdrawDiscovery(ctx))
	_, err = p.Get(ctx, n.ID)
	require.ErrorIs(t, err, ErrNodeNotFound)
	assert.True(t, redis.hasKey(p.slotKey(n)), "预排空不得提前释放槽位")
	assert.Equal(t, []string{"upsert", "delete"}, redis.streamActions(p.eventsKey(), n.ID))

	// 同槽位冲突仍受保护，直到显式 Release。
	conflict := &NodeInfo{ID: "trade-1-0-b", ServiceName: "trade", ServiceInstanceID: "b", DataCenterID: 1, MachineID: 0}
	require.ErrorIs(t, p.Register(ctx, conflict), ErrSlotConflict)

	// 重复 WithdrawDiscovery 幂等且不重复写入 delete 事件。
	require.NoError(t, lease.WithdrawDiscovery(ctx))
	assert.Equal(t, []string{"upsert", "delete"}, redis.streamActions(p.eventsKey(), n.ID))

	// 真实 Release 后槽位彻底清空，后继实例可申请该编号。
	require.NoError(t, lease.Release(ctx))
	assert.False(t, redis.hasKey(p.slotKey(n)))
	successor, err := p.ReserveLegacyMachineID(ctx, conflict)
	require.NoError(t, err)
	require.NoError(t, successor.Release(ctx))
}

func TestLegacyWithdrawDiscoveryFencesStolenSlot(t *testing.T) {
	redis := startPreDrainFakeRedis(t)
	prefix := fmt.Sprintf("core:test:legacy-fence-wd:%d", time.Now().UnixNano())
	p, err := NewRedisProvider(redis.addr(), 0, prefix, 40*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	ctx := context.Background()
	old := &NodeInfo{ID: "old", ServiceName: "trade", DataCenterID: 1, MachineID: 0}
	next := &NodeInfo{ID: "next", ServiceName: "trade", DataCenterID: 1, MachineID: 0, Port: 8081}
	lease, err := p.ReserveLegacyMachineID(ctx, old)
	require.NoError(t, err)

	time.Sleep(80 * time.Millisecond)
	successor, err := p.ReserveLegacyMachineID(ctx, next)
	require.NoError(t, err)
	require.NoError(t, successor.Publish(ctx, next))

	require.ErrorIs(t, lease.WithdrawDiscovery(ctx), ErrRegistrationFenced)
	recovered, err := p.Get(ctx, next.ID)
	require.NoError(t, err)
	assert.Equal(t, 8081, recovered.Port)
	assert.True(t, redis.hasKey(p.slotKey(next)))
}

func TestMembershipWithdrawOwnedRedisDiscoveryStopsHeartbeat(t *testing.T) {
	t.Run("rejects local and plain redis membership", func(t *testing.T) {
		local := NewLocalProvider(time.Second, time.Second, time.Second)
		defer local.Close()
		mLocal := NewMembershipManager(local, "n1", time.Second)
		require.ErrorContains(t, mLocal.WithdrawOwnedRedisDiscovery(context.Background()), "redis owned or legacy AutoMachineID membership required")

		redis := startPreDrainFakeRedis(t)
		p, err := NewRedisProvider(redis.addr(), 0, fmt.Sprintf("core:test:plain:%d", time.Now().UnixNano()), time.Second)
		require.NoError(t, err)
		defer p.Close()
		mPlain := NewMembershipManager(p, "n2", time.Second)
		require.ErrorContains(t, mPlain.WithdrawOwnedRedisDiscovery(context.Background()), "redis owned or legacy AutoMachineID membership required")
	})

	t.Run("owned redis stops heartbeat and withdraws cleanly", func(t *testing.T) {
		redis := startPreDrainFakeRedis(t)
		prefix := fmt.Sprintf("core:test:mm-owned:%d", time.Now().UnixNano())
		p, err := NewRedisProvider(redis.addr(), 0, prefix, time.Second)
		require.NoError(t, err)
		defer p.Close()

		ctx := context.Background()
		n := &NodeInfo{ID: "owned-1", ServiceName: "trade", ServiceInstanceID: "1", Address: "127.0.0.1", Port: 9000}
		o := RegistrationOwner{BootID: "b1", Epoch: 1}
		require.NoError(t, p.AcquireRegistration(ctx, n, o))

		m := NewMembershipManager(p, n.ID, 5*time.Millisecond, WithOwnedRegistration(n, o, nil, nil))
		m.Start(ctx)
		require.NoError(t, m.WithdrawOwnedRedisDiscovery(ctx))

		time.Sleep(30 * time.Millisecond)
		_, err = p.Get(ctx, n.ID)
		require.ErrorIs(t, err, ErrNodeNotFound, "摘除后心跳已停止，不得重新发布")
		require.True(t, redis.hasKey(prefix+":owners:"+n.ID))
		require.NoError(t, m.Stop(ctx))
	})

	t.Run("legacy redis stops heartbeat preserves slot then releases on Stop", func(t *testing.T) {
		redis := startPreDrainFakeRedis(t)
		prefix := fmt.Sprintf("core:test:mm-legacy:%d", time.Now().UnixNano())
		p, err := NewRedisProvider(redis.addr(), 0, prefix, time.Second)
		require.NoError(t, err)
		defer p.Close()

		ctx := context.Background()
		n := &NodeInfo{ID: "trade-1-0-leg", ServiceName: "trade", ServiceInstanceID: "leg", DataCenterID: 1, MachineID: 0, Address: "127.0.0.1", Port: 9001}
		lease, err := p.ReserveLegacyMachineID(ctx, n)
		require.NoError(t, err)
		require.NoError(t, lease.Publish(ctx, n))

		m := NewMembershipManager(p, n.ID, 5*time.Millisecond, WithLegacyRedisMembership(lease))
		m.Start(ctx)
		require.NoError(t, m.WithdrawOwnedRedisDiscovery(ctx))

		time.Sleep(30 * time.Millisecond)
		_, err = p.Get(ctx, n.ID)
		require.ErrorIs(t, err, ErrNodeNotFound)
		assert.True(t, redis.hasKey(p.slotKey(n)))

		require.NoError(t, m.Stop(ctx))
		assert.False(t, redis.hasKey(p.slotKey(n)), "Stop 必须释放遗留槽位")
	})
}

func TestClusterSwitcherMigrationIdle(t *testing.T) {
	ctx := context.Background()
	cur := NewLocalProvider(time.Second, time.Second, time.Second)
	cur.Start()
	defer cur.Close()
	next := NewLocalProvider(time.Second, time.Second, time.Second)
	next.Start()
	defer next.Close()

	sw := NewClusterSwitcher(cur, "trade").(*clusterSwitcher)
	assert.True(t, sw.MigrationIdle())

	require.NoError(t, sw.Begin(ctx, next))
	assert.False(t, sw.MigrationIdle())
	require.NoError(t, sw.Rollback(ctx))
	assert.True(t, sw.MigrationIdle())

	next2 := NewLocalProvider(time.Second, time.Second, time.Second)
	next2.Start()
	defer next2.Close()
	require.NoError(t, sw.Begin(ctx, next2))
	assert.False(t, sw.MigrationIdle())
	require.NoError(t, sw.Promote(ctx))
	assert.False(t, sw.MigrationIdle(), "旧 Provider 尚未 Finalize，不应判定为空闲")
	require.NoError(t, sw.Finalize(ctx))
	assert.True(t, sw.MigrationIdle())
}

func TestRealRedisPreDrainWithdrawContracts(t *testing.T) {
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("设置 CORE_TEST_REDIS_ADDR 后运行真实 Redis 预排空集成测试")
	}
	prefix := fmt.Sprintf("core:test:real-predrain:%d", time.Now().UnixNano())
	p, err := NewRedisProvider(addr, 0, prefix, time.Second)
	require.NoError(t, err)
	defer p.Close()
	ctx := context.Background()

	n := &NodeInfo{ID: "real-owned", ServiceName: "trade", ServiceInstanceID: "1", Address: "127.0.0.1", Port: 8080}
	o := RegistrationOwner{BootID: "b-real", Epoch: 1}
	require.NoError(t, p.AcquireRegistration(ctx, n, o))
	require.NoError(t, p.WithdrawOwnedDiscovery(ctx, n, o))
	_, err = p.Get(ctx, n.ID)
	require.ErrorIs(t, err, ErrNodeNotFound)
	require.NoError(t, p.RenewRegistration(ctx, n, o), "保留持久 owner 后同 Boot 可续期恢复")

	leg := &NodeInfo{ID: "real-leg", ServiceName: "trade", ServiceInstanceID: "2", DataCenterID: 1, MachineID: 0, Address: "127.0.0.1", Port: 8081}
	lease, err := p.ReserveLegacyMachineID(ctx, leg)
	require.NoError(t, err)
	require.NoError(t, lease.Publish(ctx, leg))
	require.NoError(t, lease.WithdrawDiscovery(ctx))
	_, err = p.Get(ctx, leg.ID)
	require.ErrorIs(t, err, ErrNodeNotFound)
	require.ErrorIs(t, p.Register(ctx, &NodeInfo{ID: "other", ServiceName: "trade", DataCenterID: 1, MachineID: 0}), ErrSlotConflict)
	require.NoError(t, lease.Release(ctx))
	require.True(t, !errors.Is(err, ErrRegistrationFenced))
}
