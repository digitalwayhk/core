package types

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"

	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/zeromicro/go-zero/core/logx"
)

type crossNodePeerHashChecker interface {
	HasPeerSubscribedHash(routePath string, hash uint64) bool
}

type routeWebSocketPendingNotice struct {
	info         *RouterInfo
	hash         uint64
	hasHash      bool
	message      interface{}
	deliverLocal bool
	forwardPeer  bool
}

type routeWebSocketDelivery struct {
	info    *RouterInfo
	hash    uint64
	message interface{}
}

func targetedNoticeHash(info *RouterInfo, message interface{}) (uint64, bool) {
	if info == nil || message == nil {
		return 0, false
	}
	if _, ok := info.GetInstance().(IRouterHashKey); !ok {
		return 0, false
	}
	hk, ok := message.(IRouterHashKey)
	if !ok {
		return 0, false
	}
	if v := reflect.ValueOf(message); v.Kind() == reflect.Ptr && v.IsNil() {
		return 0, false
	}
	return hk.GetHashKey(), true
}

func checkPeerSubscribedHash(forwarder ICrossNodeForwarder, routePath string, hash uint64) (hasPeer bool, indexed bool) {
	if forwarder == nil {
		return false, false
	}
	if checker, ok := forwarder.(crossNodePeerHashChecker); ok {
		return checker.HasPeerSubscribedHash(routePath, hash), true
	}
	if index, ok := forwarder.(ICrossNodeSubscriptionIndex); ok {
		for _, peerHash := range index.PeerSubscribedHashes(routePath) {
			if peerHash == hash {
				return true, true
			}
		}
		return false, true
	}
	return false, false
}

func (h *RouteWebSocketHub) Notice(info *RouterInfo, message interface{}) {
	if h == nil || info == nil || h.closed.Load() {
		return
	}
	forwarder := GetCrossNodeForwarderForService(h.service)
	path := info.GetPath()

	if targetHash, ok := targetedNoticeHash(info, message); ok {
		hasLocal := h.hasSubscribedHash(info, targetHash)
		hasPeer, indexed := checkPeerSubscribedHash(forwarder, path, targetHash)
		if forwarder != nil && !indexed && hasLocal {
			hasPeer = true
		}
		if !hasLocal && !hasPeer {
			return
		}
		h.publishNotice(info, targetHash, message, hasLocal, hasPeer)
		return
	}

	type noticeTarget struct {
		hash         uint64
		deliverLocal bool
		forwardPeer  bool
	}
	localHashes := h.SubscribedHashes(info)
	targets := make([]noticeTarget, 0, len(localHashes))
	if index, ok := forwarder.(ICrossNodeSubscriptionIndex); ok {
		peerHashes := index.PeerSubscribedHashes(path)
		pos := make(map[uint64]int, len(localHashes)+len(peerHashes))
		for _, hash := range localHashes {
			pos[hash] = len(targets)
			targets = append(targets, noticeTarget{
				hash:         hash,
				deliverLocal: true,
				forwardPeer:  false,
			})
		}
		for _, hash := range peerHashes {
			if idx, exists := pos[hash]; exists {
				targets[idx].forwardPeer = true
				continue
			}
			pos[hash] = len(targets)
			targets = append(targets, noticeTarget{
				hash:         hash,
				deliverLocal: false,
				forwardPeer:  true,
			})
		}
	} else if checker, ok := forwarder.(crossNodePeerHashChecker); ok {
		for _, hash := range localHashes {
			targets = append(targets, noticeTarget{
				hash:         hash,
				deliverLocal: true,
				forwardPeer:  checker.HasPeerSubscribedHash(path, hash),
			})
		}
	} else {
		forward := forwarder != nil
		for _, hash := range localHashes {
			targets = append(targets, noticeTarget{
				hash:         hash,
				deliverLocal: true,
				forwardPeer:  forward,
			})
		}
	}

	for _, target := range targets {
		h.publishNotice(info, target.hash, message, target.deliverLocal, target.forwardPeer)
	}
}

func (h *RouteWebSocketHub) ExecuteLocalNotice(info *RouterInfo, hash uint64, message interface{}) {
	if h == nil || info == nil || h.closed.Load() {
		return
	}
	h.publishNotice(info, hash, message, true, false)
}

func (h *RouteWebSocketHub) publishNotice(info *RouterInfo, hash uint64, message interface{}, deliverLocal, forwardPeer bool) {
	if !deliverLocal && !forwardPeer {
		return
	}
	if h.events == nil {
		if deliverLocal {
			h.enqueueDelivery(routeWebSocketDelivery{info: info, hash: hash, message: message})
		}
		if forwardPeer {
			if forwarder := GetCrossNodeForwarderForService(h.service); forwarder != nil {
				forwarder.ForwardNotice(context.Background(), info.GetPath(), hash, message)
			}
		}
		return
	}
	path := info.GetPath()
	payload := routeWebSocketNoticeEvent{
		Service: h.service,
		Route:   path,
		Hash:    hash,
		Forward: forwardPeer,
	}
	env := event.NewEnvelope(h.service, routeWebSocketNoticeEventType(h.service), nil)
	env.Subject = path
	env.ShardKey = h.service + ":" + path + ":" + strconv.FormatUint(hash, 10)
	h.pendingNotices.Store(env.ID, routeWebSocketPendingNotice{
		info:         info,
		hash:         hash,
		hasHash:      true,
		message:      message,
		deliverLocal: deliverLocal,
		forwardPeer:  forwardPeer,
	})
	err := h.events.Publish(context.Background(), event.PublishRequest{
		Class:    event.ControlDelivery,
		Envelope: env,
		BuildData: func() ([]byte, error) {
			return json.Marshal(payload)
		},
	})
	if err != nil {
		h.pendingNotices.Delete(env.ID)
		logx.Errorw("websocket_notice_publish_failed",
			logx.Field("service", h.service),
			logx.Field("route", path),
			logx.Field("hash", hash),
			logx.Field("error", err),
		)
	}
}

func (h *RouteWebSocketHub) handleNoticeEvent(env *event.Envelope) {
	if env == nil {
		return
	}
	value, exists := h.pendingNotices.LoadAndDelete(env.ID)
	if !exists {
		return
	}
	pending := value.(routeWebSocketPendingNotice)
	hash := pending.hash
	if !pending.hasHash {
		hash = routeWebSocketHashFromEnvelope(env)
	}
	if pending.deliverLocal {
		h.enqueueDelivery(routeWebSocketDelivery{
			info:    pending.info,
			hash:    hash,
			message: pending.message,
		})
	}
	if pending.forwardPeer {
		if forwarder := GetCrossNodeForwarderForService(h.service); forwarder != nil {
			forwarder.ForwardNotice(context.Background(), pending.info.GetPath(), hash, pending.message)
		}
	}
}

func routeWebSocketHashFromEnvelope(env *event.Envelope) uint64 {
	payload := routeWebSocketNoticeEvent{}
	if json.Unmarshal(env.Data, &payload) != nil {
		return 0
	}
	return payload.Hash
}

func (h *RouteWebSocketHub) enqueueDelivery(delivery routeWebSocketDelivery) {
	if h.closed.Load() {
		return
	}
	h.ensureDeliveryWorkers()
	queue := h.deliveryQueues[delivery.hash%uint64(len(h.deliveryQueues))]
	select {
	case queue <- delivery:
	case <-h.ctx.Done():
	}
}

func (h *RouteWebSocketHub) ensureDeliveryWorkers() {
	h.deliveryOnce.Do(func() {
		for index := range h.deliveryQueues {
			queue := make(chan routeWebSocketDelivery, 256)
			h.deliveryQueues[index] = queue
			h.deliveryWG.Add(1)
			go h.runDeliveryWorker(queue)
		}
	})
}

func (h *RouteWebSocketHub) runDeliveryWorker(queue <-chan routeWebSocketDelivery) {
	defer h.deliveryWG.Done()
	for {
		select {
		case <-h.ctx.Done():
			return
		case delivery := <-queue:
			h.deliver(delivery)
		}
	}
}

func (h *RouteWebSocketHub) deliver(delivery routeWebSocketDelivery) {
	state := h.getRouteState(delivery.info)
	if state == nil {
		return
	}
	shard := state.shard(delivery.hash)
	shard.mu.RLock()
	subscription := shard.subscriptions[delivery.hash]
	if subscription == nil {
		shard.mu.RUnlock()
		return
	}
	router := subscription.router
	clients := make([]IWebSocket, 0, len(subscription.clients))
	for client := range subscription.clients {
		if client != nil && !client.IsClosed() {
			clients = append(clients, client)
		}
	}
	shard.mu.RUnlock()

	noticeRouter, ok := delivery.info.GetInstance().(IWebSocketRouterNotice)
	if !ok {
		return
	}
	accepted, data := callWebSocketFilter(noticeRouter, delivery.message, router)
	if !accepted {
		return
	}
	h.sendPrepared(delivery.info, delivery.hash, clients, data)
}

func (h *RouteWebSocketHub) sendPrepared(info *RouterInfo, hash uint64, clients []IWebSocket, data interface{}) {
	eventName := strconv.FormatUint(hash, 10)
	for _, client := range clients {
		if sendWebSocket(client, eventName, info.GetPath(), data) {
			h.stats.delivered.Add(1)
			info.recordWebSocketMessage(0)
		} else {
			h.stats.sendFailures.Add(1)
			info.recordWebSocketError()
		}
	}
}

func callWebSocketFilter(router IWebSocketRouterNotice, message interface{}, api IRouter) (ok bool, data interface{}) {
	defer func() {
		if recover() != nil {
			ok = false
			data = nil
		}
	}()
	return router.NoticeFiltersRouter(message, api)
}

func sendWebSocket(client IWebSocket, eventName, channel string, data interface{}) (sent bool) {
	defer func() {
		if recover() != nil {
			sent = false
		}
	}()
	client.Send(eventName, channel, data)
	return true
}
