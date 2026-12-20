// 本文件验证 CrossNodeNoticeBroker 的有界转发池、NodeInfo 短 TTL 缓存、死节点订阅驱逐、
// per-peer 退避、O(1) HasPeerSubscribedHash 及 DrainAndStop 并发安全。
package cluster

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type clusterLockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *clusterLockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *clusterLockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type countingDiscoveryProvider struct {
	mu       sync.RWMutex
	nodes    map[string]*NodeInfo
	getErr   map[string]error
	getCalls atomic.Int64
}

func newCountingDiscoveryProvider() *countingDiscoveryProvider {
	return &countingDiscoveryProvider{
		nodes:  make(map[string]*NodeInfo),
		getErr: make(map[string]error),
	}
}

func (p *countingDiscoveryProvider) setNode(n *NodeInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n == nil {
		return
	}
	cp := *n
	p.nodes[n.ID] = &cp
	delete(p.getErr, n.ID)
}

func (p *countingDiscoveryProvider) setGetError(nodeID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.getErr[nodeID] = err
}

func (p *countingDiscoveryProvider) Register(_ context.Context, node *NodeInfo) error {
	p.setNode(node)
	return nil
}

func (p *countingDiscoveryProvider) Deregister(_ context.Context, nodeID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n, ok := p.nodes[nodeID]; ok {
		n.Status = NodeStatusOffline
	}
	return nil
}

func (p *countingDiscoveryProvider) Heartbeat(_ context.Context, nodeID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n, ok := p.nodes[nodeID]; ok {
		n.LastHeartbeat = time.Now()
		n.Status = NodeStatusRunning
	}
	return nil
}

func (p *countingDiscoveryProvider) Get(_ context.Context, nodeID string) (*NodeInfo, error) {
	p.getCalls.Add(1)
	p.mu.RLock()
	defer p.mu.RUnlock()
	if err, ok := p.getErr[nodeID]; ok {
		return nil, err
	}
	n, ok := p.nodes[nodeID]
	if !ok {
		return nil, ErrNodeNotFound
	}
	cp := *n
	return &cp, nil
}

func (p *countingDiscoveryProvider) List(_ context.Context, serviceName string, statuses ...NodeStatus) ([]*NodeInfo, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []*NodeInfo
	for _, n := range p.nodes {
		if serviceName != "" && n.ServiceName != serviceName {
			continue
		}
		if len(statuses) > 0 {
			matched := false
			for _, st := range statuses {
				if n.Status == st {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		cp := *n
		out = append(out, &cp)
	}
	return out, nil
}

func (p *countingDiscoveryProvider) Watch(context.Context, string, func([]*NodeInfo)) (func(), error) {
	return func() {}, nil
}

func (p *countingDiscoveryProvider) Close() error { return nil }
func (p *countingDiscoveryProvider) Name() string { return "counting-test" }

// TestCrossNodeBroker_BoundedGoroutinesUnderFlood 验证洪峰转发时 goroutine 数量严格受有界 worker 池限制。
func TestCrossNodeBroker_BoundedGoroutinesUnderFlood(t *testing.T) {
	p := newCountingDiscoveryProvider()
	p.setNode(&NodeInfo{ID: "peer-1", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusRunning})

	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	broker.SetSender(func(ctx context.Context, _ *NodeInfo, _ []byte, _ string) ([]byte, error) {
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	broker.UpdatePeerSubscription("/ws/orders", 1, "peer-1", true)

	before := runtime.NumGoroutine()
	for i := 0; i < 250; i++ {
		broker.ForwardNotice(context.Background(), "/ws/orders", 1, map[string]int{"seq": i})
	}
	time.Sleep(20 * time.Millisecond)
	peakDelta := runtime.NumGoroutine() - before
	releaseOnce.Do(func() { close(release) })
	broker.DrainAndStop(context.Background())

	assert.Less(t, peakDelta, 64, "洪峰转发不应无界派生 goroutine，实际增量=%d", peakDelta)
}

// TestCrossNodeBroker_NodeInfoCacheReducesProviderGet 验证短 TTL 缓存显著降低高频转发下的 provider.Get 调用。
func TestCrossNodeBroker_NodeInfoCacheReducesProviderGet(t *testing.T) {
	p := newCountingDiscoveryProvider()
	p.setNode(&NodeInfo{ID: "peer-cache", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusRunning})

	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	var sent atomic.Int64
	broker.SetSender(func(context.Context, *NodeInfo, []byte, string) ([]byte, error) {
		sent.Add(1)
		return nil, nil
	})
	broker.UpdatePeerSubscription("/ws/orders", 7, "peer-cache", true)

	for i := 0; i < 30; i++ {
		broker.ForwardNotice(context.Background(), "/ws/orders", 7, map[string]int{"seq": i})
	}
	require.Eventually(t, func() bool { return sent.Load() == 30 }, 3*time.Second, 10*time.Millisecond)
	broker.DrainAndStop(context.Background())

	assert.LessOrEqual(t, p.getCalls.Load(), int64(2), "同一健康 peer 在 TTL 内应复用 NodeInfo 缓存，实际 Get=%d", p.getCalls.Load())
}

// TestCrossNodeBroker_EvictsDeadPeerFromSubscriptions 验证节点未找到或非运行态时自动从订阅表摘除。
func TestCrossNodeBroker_EvictsDeadPeerFromSubscriptions(t *testing.T) {
	p := newCountingDiscoveryProvider()
	p.setGetError("peer-notfound", ErrNodeNotFound)
	p.setNode(&NodeInfo{ID: "peer-offline", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusOffline})

	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	broker.SetSender(func(context.Context, *NodeInfo, []byte, string) ([]byte, error) {
		t.Error("死节点不应触发 sender 发送")
		return nil, errors.New("unexpected send")
	})

	broker.UpdatePeerSubscription("/ws/orders", 101, "peer-notfound", true)
	broker.UpdatePeerSubscription("/ws/orders", 102, "peer-offline", true)

	broker.ForwardNotice(context.Background(), "/ws/orders", 101, "msg-101")
	broker.ForwardNotice(context.Background(), "/ws/orders", 102, "msg-102")

	require.Eventually(t, func() bool {
		return len(broker.PeerSubscribedHashes("/ws/orders")) == 0
	}, 2*time.Second, 10*time.Millisecond, "死节点应从 b.subs 摘除")
	broker.DrainAndStop(context.Background())
}

// TestCrossNodeBroker_HasPeerSubscribedHash 验证 O(1) 对端订阅查询排除本节点且精确匹配 routePath+hash。
func TestCrossNodeBroker_HasPeerSubscribedHash(t *testing.T) {
	broker := NewCrossNodeNoticeBroker(newCountingDiscoveryProvider(), "svc", "local")
	defer broker.DrainAndStop(context.Background())

	assert.False(t, broker.HasPeerSubscribedHash("/ws/orders", 10))
	broker.UpdatePeerSubscription("/ws/orders", 10, "local", true)
	assert.False(t, broker.HasPeerSubscribedHash("/ws/orders", 10), "本节点订阅不得计为对端订阅")

	broker.UpdatePeerSubscription("/ws/orders", 10, "peer-a", true)
	assert.True(t, broker.HasPeerSubscribedHash("/ws/orders", 10))
	assert.False(t, broker.HasPeerSubscribedHash("/ws/orders", 11))
	assert.False(t, broker.HasPeerSubscribedHash("/ws/other", 10))

	broker.UpdatePeerSubscription("/ws/orders", 10, "peer-a", false)
	assert.False(t, broker.HasPeerSubscribedHash("/ws/orders", 10))
}

// TestCrossNodeBroker_QueueFullDropsNonBlockingAndThrottlesLog 验证队满非阻塞丢弃、递增计数及限频告警。
func TestCrossNodeBroker_QueueFullDropsNonBlockingAndThrottlesLog(t *testing.T) {
	logBuf := &clusterLockedLogBuffer{}
	prev := logx.Reset()
	logx.SetWriter(logx.NewWriter(logBuf))
	defer func() {
		logx.Reset()
		if prev != nil {
			logx.SetWriter(prev)
		}
	}()

	p := newCountingDiscoveryProvider()
	p.setNode(&NodeInfo{ID: "peer-slow", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusRunning})

	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	broker.forwardWorkers = 1
	broker.forwardQueueSize = 2
	broker.errorLogThrottle = 5 * time.Second

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	broker.SetSender(func(ctx context.Context, _ *NodeInfo, _ []byte, _ string) ([]byte, error) {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	broker.UpdatePeerSubscription("/ws/orders", 55, "peer-slow", true)

	// 先占满唯一的 worker，再填满队列并触发溢出丢弃。
	broker.ForwardNotice(context.Background(), "/ws/orders", 55, "block-worker")
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 未进入 sender")
	}

	for i := 0; i < 20; i++ {
		broker.ForwardNotice(context.Background(), "/ws/orders", 55, i)
	}
	assert.Greater(t, broker.droppedNotices.Load(), int64(0), "队列满时应递增 droppedNotices")

	releaseOnce.Do(func() { close(release) })
	broker.DrainAndStop(context.Background())

	fullLogs := strings.Count(logBuf.String(), "cross_node_broker_forward_queue_full")
	assert.Equal(t, 1, fullLogs, "限频窗口内队满告警应仅打印 1 条，实际=%d", fullLogs)
}

// TestCrossNodeBroker_PeerBackoffAndRecovery 验证连续 Unavailable/DeadlineExceeded 触发短周期退避并在恢复后重置。
func TestCrossNodeBroker_PeerBackoffAndRecovery(t *testing.T) {
	p := newCountingDiscoveryProvider()
	p.setNode(&NodeInfo{ID: "peer-flaky", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusRunning})

	var mu sync.Mutex
	curNow := time.Now()
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	broker.forwardWorkers = 1
	broker.peerFailureThreshold = 2
	broker.peerBackoff = 1 * time.Second
	broker.nodeCacheTTL = 2 * time.Second
	broker.nowFn = getNow

	var fail atomic.Bool
	fail.Store(true)
	var sendCalls atomic.Int64
	broker.SetSender(func(context.Context, *NodeInfo, []byte, string) ([]byte, error) {
		sendCalls.Add(1)
		if fail.Load() {
			return nil, status.Error(codes.Unavailable, "peer unavailable")
		}
		return nil, nil
	})
	broker.UpdatePeerSubscription("/ws/orders", 9, "peer-flaky", true)

	// 连续 2 次失败后触发 1s 退避。
	broker.ForwardNotice(context.Background(), "/ws/orders", 9, "m1")
	require.Eventually(t, func() bool { return sendCalls.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	broker.ForwardNotice(context.Background(), "/ws/orders", 9, "m2")
	require.Eventually(t, func() bool { return broker.isPeerSkipped("peer-flaky", getNow()) }, 2*time.Second, 5*time.Millisecond)
	assert.GreaterOrEqual(t, p.getCalls.Load(), int64(2), "发送失败应立即失效 NodeInfo 缓存")

	// 退避窗口内跳过发送。
	broker.ForwardNotice(context.Background(), "/ws/orders", 9, "m3-skipped")
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, int64(2), sendCalls.Load())
	assert.GreaterOrEqual(t, broker.backoffSkipped.Load(), int64(1))

	// 超过退避期且对端恢复后正常发送并清空失败计数。
	fail.Store(false)
	mu.Lock()
	curNow = curNow.Add(1500 * time.Millisecond)
	mu.Unlock()
	broker.ForwardNotice(context.Background(), "/ws/orders", 9, "m4-recovered")
	require.Eventually(t, func() bool { return sendCalls.Load() == 3 }, 2*time.Second, 5*time.Millisecond)
	broker.DrainAndStop(context.Background())
}

// TestCrossNodeBroker_DrainAndStopConcurrentSafe 验证并发 ForwardNotice 与多次 DrainAndStop 无竞态、无 panic。
func TestCrossNodeBroker_DrainAndStopConcurrentSafe(t *testing.T) {
	p := newCountingDiscoveryProvider()
	p.setNode(&NodeInfo{ID: "peer-race", ServiceName: "svc", Address: "127.0.0.1", Port: 8080, Status: NodeStatusRunning})

	broker := NewCrossNodeNoticeBroker(p, "svc", "local")
	broker.SetSender(func(context.Context, *NodeInfo, []byte, string) ([]byte, error) {
		return nil, nil
	})
	broker.UpdatePeerSubscription("/ws/orders", 1, "peer-race", true)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				broker.ForwardNotice(context.Background(), "/ws/orders", 1, id*100+i)
			}
		}(g)
	}
	for s := 0; s < 4; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(2 * time.Millisecond)
			broker.DrainAndStop(context.Background())
		}()
	}
	wg.Wait()
	broker.DrainAndStop(context.Background())
}
