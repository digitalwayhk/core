// 本文件验证 RouteWebSocketHub.Notice 的 IRouterHashKey 定向投递、非定向广播精确分流与零冗余事件发布。
package types

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingHubEventRuntime 包装真实 ServiceEventBridge，统计 ControlDelivery 事件发布次数。
type countingHubEventRuntime struct {
	inner           *event.ServiceEventBridge
	controlPublish  atomic.Int64
	totalPublish    atomic.Int64
	lastPublishedAt atomic.Int64
}

func (c *countingHubEventRuntime) Subscribe(eventType string, handler event.Handler) (func(), error) {
	return c.inner.Subscribe(eventType, handler)
}

func (c *countingHubEventRuntime) Publish(ctx context.Context, req event.PublishRequest) error {
	c.totalPublish.Add(1)
	if req.Class == event.ControlDelivery {
		c.controlPublish.Add(1)
	}
	c.lastPublishedAt.Store(time.Now().UnixNano())
	return c.inner.Publish(ctx, req)
}

type targetedHashRouter struct {
	info *RouterInfo
	hash uint64
}

func (*targetedHashRouter) Parse(IRequest) error             { return nil }
func (*targetedHashRouter) Validation(IRequest) error        { return nil }
func (*targetedHashRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (r *targetedHashRouter) RouterInfo() *RouterInfo        { return r.info }
func (r *targetedHashRouter) GetHashKey() uint64             { return r.hash }
func (*targetedHashRouter) NoticeFiltersRouter(message interface{}, _ IRouter) (bool, interface{}) {
	return true, message
}

type targetedHashMessage struct {
	hash uint64
	body string
}

func (m targetedHashMessage) GetHashKey() uint64 { return m.hash }

type broadcastTestRouter struct {
	info   *RouterInfo
	Symbol string
}

func (*broadcastTestRouter) Parse(IRequest) error             { return nil }
func (*broadcastTestRouter) Validation(IRequest) error        { return nil }
func (*broadcastTestRouter) Do(IRequest) (interface{}, error) { return nil, nil }
func (r *broadcastTestRouter) RouterInfo() *RouterInfo        { return r.info }
func (*broadcastTestRouter) NoticeFiltersRouter(message interface{}, _ IRouter) (bool, interface{}) {
	return true, message
}

type deliveryCountingForwarder struct {
	mu         sync.Mutex
	peerHashes map[string][]uint64
	notices    []uint64
}

func (f *deliveryCountingForwarder) ForwardNotice(_ context.Context, _ string, hash uint64, _ interface{}) {
	f.mu.Lock()
	f.notices = append(f.notices, hash)
	f.mu.Unlock()
}

func (f *deliveryCountingForwarder) OnSubscriptionChange(string, uint64, bool) {}
func (f *deliveryCountingForwarder) DrainAndStop(context.Context)              {}

func (f *deliveryCountingForwarder) PeerSubscribedHashes(routePath string) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uint64(nil), f.peerHashes[routePath]...)
}

func (f *deliveryCountingForwarder) noticeCount(hash uint64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, h := range f.notices {
		if h == hash {
			count++
		}
	}
	return count
}

func (f *deliveryCountingForwarder) totalNotices() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.notices)
}

func newCountingHubTestRuntime(t *testing.T, service string) (*countingHubEventRuntime, *RouteWebSocketHub) {
	t.Helper()
	bridge := event.NewServiceEventBridge(event.NewStream(), event.ServiceEventBridgeOptions{})
	rt := &countingHubEventRuntime{inner: bridge}
	hub := NewRouteWebSocketHub(service, rt)
	t.Cleanup(func() {
		require.NoError(t, hub.Close(context.Background()))
		require.NoError(t, bridge.Close(context.Background()))
	})
	return rt, hub
}

// TestRouteWebSocketHubNoticeTargetedHashKey 验证：
// (a) 路由与消息均实现 IRouterHashKey 时，按 targetHash 精确分流，未订阅 hash 零发布/零投递/零转发；
// (b) 任一方未实现 IRouterHashKey 时保留广播语义，且本地独占 hash 不转发、对端独占 hash 不触发本地投递队列。
func TestRouteWebSocketHubNoticeTargetedHashKey(t *testing.T) {
	t.Run("targeted IRouterHashKey route and message", func(t *testing.T) {
		const (
			svcName    = "ws-targeted-hash-svc"
			routePath  = "/ws/targeted/orders"
			localHash  = uint64(10)
			remoteHash = uint64(20)
			missedHash = uint64(30)
		)
		forwarder := &deliveryCountingForwarder{
			peerHashes: map[string][]uint64{routePath: {remoteHash}},
		}
		SetCrossNodeForwarderForService(svcName, forwarder)
		t.Cleanup(func() { ClearCrossNodeForwarderForService(svcName, forwarder) })

		rt, hub := newCountingHubTestRuntime(t, svcName)
		info := newHubTestRoute(svcName, routePath)
		localRouter := &targetedHashRouter{info: info, hash: localHash}
		info.SetInstance(localRouter)
		localClient := &hubTestWebSocket{}
		require.Equal(t, localHash, hub.Register(info, localRouter, localClient, &shardTestRequest{}))

		// 1. 未订阅 hash=30：必须零 ControlDelivery 发布、零本地投递、零跨节点转发。
		pubBeforeMiss := rt.controlPublish.Load()
		hub.Notice(info, targetedHashMessage{hash: missedHash, body: "miss"})
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, pubBeforeMiss, rt.controlPublish.Load(), "未订阅 hash 不得发布 ControlDelivery")
		assert.Equal(t, 0, forwarder.totalNotices(), "未订阅 hash 不得触发跨节点转发")
		assert.Equal(t, 0, localClient.eventCount("10"), "未订阅 hash 不得投递本地订阅")

		// 2. 仅对端订阅 hash=20：必须仅转发 hash=20 一次，不得投递本地 hash=10。
		hub.Notice(info, targetedHashMessage{hash: remoteHash, body: "remote"})
		waitForHub(t, func() bool { return forwarder.noticeCount(remoteHash) == 1 })
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, 1, forwarder.totalNotices(), "仅对端订阅 hash 应只转发 1 次")
		assert.Equal(t, 0, forwarder.noticeCount(localHash), "不得向对端转发本地独占 hash")
		assert.Equal(t, 0, localClient.eventCount("10"), "不得投递给无关本地订阅")
		assert.Equal(t, 0, localClient.eventCount("20"), "本地无 hash=20 订阅不应投递")

		// 3. 仅本地订阅 hash=10：必须仅投递本地 hash=10 一次，不得触发 ForwardNotice。
		hub.Notice(info, targetedHashMessage{hash: localHash, body: "local"})
		waitForHub(t, func() bool { return localClient.eventCount("10") == 1 })
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, 1, forwarder.totalNotices(), "仅本地订阅 hash 不得触发跨节点转发")
		assert.Equal(t, 0, forwarder.noticeCount(localHash))
	})

	t.Run("non-hashkey route broadcasts with exact local and peer routing", func(t *testing.T) {
		const (
			svcName   = "ws-broadcast-svc"
			routePath = "/ws/broadcast/leverage"
		)
		localProto := &broadcastTestRouter{Symbol: "BTCUSDT"}
		localHash := getApiHash(localProto)
		remoteHash := localHash + 100

		forwarder := &deliveryCountingForwarder{
			peerHashes: map[string][]uint64{routePath: {remoteHash}},
		}
		SetCrossNodeForwarderForService(svcName, forwarder)
		t.Cleanup(func() { ClearCrossNodeForwarderForService(svcName, forwarder) })

		_, hub := newCountingHubTestRuntime(t, svcName)
		info := newHubTestRoute(svcName, routePath)
		localProto.info = info
		info.SetInstance(localProto)
		localClient := &hubTestWebSocket{}
		require.Equal(t, localHash, hub.Register(info, localProto, localClient, &shardTestRequest{}))

		hub.Notice(info, "leverage-changed")
		waitForHub(t, func() bool {
			return localClient.eventCount(strconv.FormatUint(localHash, 10)) == 1 &&
				forwarder.noticeCount(remoteHash) == 1
		})
		time.Sleep(50 * time.Millisecond)
		assert.Equal(t, 0, forwarder.noticeCount(localHash), "广播模式下本地独占 hash 不应调用 ForwardNotice")

		// 独立 Hub 验证仅有对端订阅时，跳过本地 enqueueDelivery（不初始化 deliveryQueues）。
		const remoteOnlySvc = "ws-broadcast-remote-only"
		remoteForwarder := &deliveryCountingForwarder{
			peerHashes: map[string][]uint64{routePath: {remoteHash}},
		}
		SetCrossNodeForwarderForService(remoteOnlySvc, remoteForwarder)
		t.Cleanup(func() { ClearCrossNodeForwarderForService(remoteOnlySvc, remoteForwarder) })

		_, remoteHub := newCountingHubTestRuntime(t, remoteOnlySvc)
		remoteInfo := newHubTestRoute(remoteOnlySvc, routePath)
		remoteProto := &broadcastTestRouter{info: remoteInfo, Symbol: "ETHUSDT"}
		remoteInfo.SetInstance(remoteProto)
		remoteHub.Notice(remoteInfo, "remote-only-leverage")
		waitForHub(t, func() bool { return remoteForwarder.noticeCount(remoteHash) == 1 })
		assert.Nil(t, remoteHub.deliveryQueues[0], "对端独占 hash 不应触发本地 enqueueDelivery")
	})
}
