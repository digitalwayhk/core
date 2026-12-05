package cluster_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRedisDiscoveryProvider(t *testing.T) *cluster.RedisProvider {
	t.Helper()
	addr := os.Getenv("CORE_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("设置 CORE_TEST_REDIS_ADDR 后运行 Redis 服务发现集成测试")
	}
	prefix := fmt.Sprintf("core:test:discovery:%d", time.Now().UnixNano())
	provider, err := cluster.NewRedisProvider(addr, 0, prefix, 2*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	return provider
}

func TestRedisProvider_RegisterListHeartbeatAndDeregister(t *testing.T) {
	provider := newRedisDiscoveryProvider(t)
	ctx := context.Background()
	node := &cluster.NodeInfo{
		ID: "orders-1", ServiceName: "orders",
		DataCenterID: 1, MachineID: 1,
		Address: "order-1", Port: 8080, GRPCPort: 19090, Weight: 1,
	}

	require.NoError(t, provider.Register(ctx, node))
	nodes, err := provider.List(ctx, "orders", cluster.NodeStatusRunning)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "order-1", nodes[0].Address)
	assert.Equal(t, 19090, nodes[0].GRPCPort)

	require.NoError(t, provider.Heartbeat(ctx, node.ID))
	require.NoError(t, provider.Deregister(ctx, node.ID))
	nodes, err = provider.List(ctx, "orders", cluster.NodeStatusRunning)
	require.NoError(t, err)
	assert.Empty(t, nodes)
}

func TestRedisProvider_RejectsActiveMachineIDConflict(t *testing.T) {
	provider := newRedisDiscoveryProvider(t)
	ctx := context.Background()
	first := &cluster.NodeInfo{ID: "orders-a", ServiceName: "orders", DataCenterID: 1, MachineID: 7, Address: "a", Port: 8080}
	second := &cluster.NodeInfo{ID: "orders-b", ServiceName: "orders", DataCenterID: 1, MachineID: 7, Address: "b", Port: 8080}

	require.NoError(t, provider.Register(ctx, first))
	err := provider.Register(ctx, second)
	require.ErrorIs(t, err, cluster.ErrSlotConflict)
}

func TestRedisProvider_WatchReceivesRegistrationAndDeregistration(t *testing.T) {
	provider := newRedisDiscoveryProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updates := make(chan []*cluster.NodeInfo, 4)
	stop, err := provider.Watch(ctx, "orders", func(nodes []*cluster.NodeInfo) {
		updates <- nodes
	})
	require.NoError(t, err)
	defer stop()

	node := &cluster.NodeInfo{ID: "orders-watch", ServiceName: "orders", DataCenterID: 1, MachineID: 2, Address: "order", Port: 8080}
	require.NoError(t, provider.Register(ctx, node))
	require.Eventually(t, func() bool {
		select {
		case nodes := <-updates:
			return len(nodes) == 1 && nodes[0].ID == node.ID
		default:
			return false
		}
	}, 3*time.Second, 20*time.Millisecond)

	require.NoError(t, provider.Deregister(ctx, node.ID))
	require.Eventually(t, func() bool {
		select {
		case nodes := <-updates:
			return len(nodes) == 0
		default:
			return false
		}
	}, 3*time.Second, 20*time.Millisecond)
}

func TestRedisProvider_WatchCapturesTailIDBeforeSnapshot(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	type streamMsg struct {
		id     string
		fields []string
	}
	var (
		mu          sync.Mutex
		seq         = 1
		kv          = map[string]string{}
		sets        = map[string]map[string]struct{}{}
		stream      = []streamMsg{{id: "0000000001-0", fields: []string{"service", "other", "action", "upsert", "node_id", "other-1"}}}
		commands    []string
		injected    bool
		prefix      = "core:test:watch-tail"
		serviceName = "trades"
	)

	writeBulk := func(wr *bufio.Writer, s string) {
		_, _ = fmt.Fprintf(wr, "$%d\r\n%s\r\n", len(s), s)
	}
	writeArr := func(wr *bufio.Writer, items []string) {
		_, _ = fmt.Fprintf(wr, "*%d\r\n", len(items))
		for _, item := range items {
			writeBulk(wr, item)
		}
	}
	readCmd := func(rd *bufio.Reader) ([]string, error) {
		line, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "*") {
			return strings.Fields(line), nil
		}
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		args := make([]string, 0, n)
		for i := 0; i < n; i++ {
			hdr, err := rd.ReadString('\n')
			if err != nil {
				return nil, err
			}
			sz, err := strconv.Atoi(strings.TrimPrefix(strings.TrimRight(hdr, "\r\n"), "$"))
			if err != nil {
				return nil, err
			}
			buf := make([]byte, sz+2)
			if _, err := io.ReadFull(rd, buf); err != nil {
				return nil, err
			}
			args = append(args, string(buf[:sz]))
		}
		return args, nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				rd := bufio.NewReader(c)
				wr := bufio.NewWriter(c)
				for {
					args, err := readCmd(rd)
					if err != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						_, _ = wr.WriteString("-ERR unknown command 'HELLO'\r\n")
					case "CLIENT":
						_, _ = wr.WriteString("+OK\r\n")
					case "PING":
						_, _ = wr.WriteString("+PONG\r\n")
					case "XREVRANGE":
						mu.Lock()
						commands = append(commands, "XREVRANGE")
						var tail []streamMsg
						if len(stream) > 0 {
							tail = []streamMsg{stream[len(stream)-1]}
						}
						mu.Unlock()
						_, _ = fmt.Fprintf(wr, "*%d\r\n", len(tail))
						for _, m := range tail {
							_, _ = wr.WriteString("*2\r\n")
							writeBulk(wr, m.id)
							writeArr(wr, m.fields)
						}
					case "SMEMBERS":
						mu.Lock()
						commands = append(commands, "SMEMBERS")
						var members []string
						for id := range sets[args[1]] {
							members = append(members, id)
						}
						// 在 SMEMBERS 返回之后、XREAD 尚未开始之前模拟新服务注册写入 Stream 和节点键。
						if !injected {
							injected = true
							seq++
							nodeID := "trades-1"
							nodeJSON := `{"id":"trades-1","service_name":"trades","address":"10.0.0.10","port":8080,"status":"running"}`
							kv[prefix+":nodes:"+serviceName+":"+nodeID] = nodeJSON
							if sets[prefix+":services:"+serviceName] == nil {
								sets[prefix+":services:"+serviceName] = map[string]struct{}{}
							}
							sets[prefix+":services:"+serviceName][nodeID] = struct{}{}
							stream = append(stream, streamMsg{
								id:     fmt.Sprintf("%010d-0", seq),
								fields: []string{"service", serviceName, "action", "upsert", "node_id", nodeID},
							})
						}
						mu.Unlock()
						writeArr(wr, members)
					case "GET":
						mu.Lock()
						val, ok := kv[args[1]]
						mu.Unlock()
						if !ok {
							_, _ = wr.WriteString("$-1\r\n")
						} else {
							writeBulk(wr, val)
						}
					case "XREAD":
						streamKey := args[len(args)-2]
						lastID := args[len(args)-1]
						mu.Lock()
						commands = append(commands, "XREAD:"+lastID)
						var matched []streamMsg
						if lastID != "$" {
							for _, m := range stream {
								if m.id > lastID {
									matched = append(matched, m)
								}
							}
						}
						mu.Unlock()
						if len(matched) == 0 {
							time.Sleep(15 * time.Millisecond)
							_, _ = wr.WriteString("$-1\r\n")
						} else {
							_, _ = wr.WriteString("*1\r\n*2\r\n")
							writeBulk(wr, streamKey)
							_, _ = fmt.Fprintf(wr, "*%d\r\n", len(matched))
							for _, m := range matched {
								_, _ = wr.WriteString("*2\r\n")
								writeBulk(wr, m.id)
								writeArr(wr, m.fields)
							}
						}
					default:
						_, _ = wr.WriteString("-ERR unsupported\r\n")
					}
					if err := wr.Flush(); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	// ttl=10s 使得周期对账间隔为 5s；若漏掉窗口事件，1s 内不会收到通知。
	provider, err := cluster.NewRedisProvider(ln.Addr().String(), 0, prefix, 10*time.Second)
	require.NoError(t, err)

	updates := make(chan []*cluster.NodeInfo, 4)
	stop, err := provider.Watch(context.Background(), serviceName, func(nodes []*cluster.NodeInfo) {
		updates <- nodes
	})
	require.NoError(t, err)

	select {
	case discovered := <-updates:
		require.Len(t, discovered, 1)
		assert.Equal(t, "trades-1", discovered[0].ID)
	case <-time.After(time.Second):
		t.Fatal("SMEMBERS 与 XREAD 窗口内新注册节点未被实时唤醒发现")
	}

	stop()
	require.NoError(t, provider.Close())
	_ = ln.Close()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(commands), 3)
	assert.Equal(t, "XREVRANGE", commands[0])
	assert.Equal(t, "SMEMBERS", commands[1])
	assert.Equal(t, "XREAD:0000000001-0", commands[2])
}
