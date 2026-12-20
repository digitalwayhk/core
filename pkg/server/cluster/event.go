package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultCrossNodeForwardWorkers       = 16
	defaultCrossNodeForwardQueueSize     = 4096
	defaultCrossNodeNodeCacheTTL         = 2 * time.Second
	defaultCrossNodePeerBackoff          = 1 * time.Second
	defaultCrossNodePeerFailureThreshold = 2
	defaultCrossNodeLogThrottle          = 5 * time.Second
	defaultCrossNodeLookupTimeout        = 2 * time.Second
)

type forwardNoticeTask struct {
	nodeID  string
	payload *forwardedNotice
}

type nodeCacheEntry struct {
	node      *NodeInfo
	missing   bool
	expiresAt time.Time
}

type peerFailureState struct {
	consecutive  int
	backoffUntil time.Time
	lastLogAt    time.Time
}

type crossNodeHTTPStatusError struct {
	statusCode int
	status     string
}

func (e *crossNodeHTTPStatusError) Error() string {
	return fmt.Sprintf("cross-node HTTP POST returned %s", e.status)
}

type grpcStatusCoder interface {
	GRPCStatus() *status.Status
}

// forwardedNotice is the JSON payload sent to peer nodes' relay endpoint.
type forwardedNotice struct {
	RoutePath string          `json:"route_path"`
	Hash      uint64          `json:"hash"`
	Message   json.RawMessage `json:"message"`
}

// CrossNodeSender is an optional hook for sending cross-node requests.
// NodeInfo carries every protocol endpoint so protocol selection happens
// before the request is handed to a transport.
type CrossNodeSender func(ctx context.Context, target *NodeInfo, data []byte, path string) ([]byte, error)

// subscriptionSummaryPayload is the JSON payload sent to peer nodes
// when local subscription state changes.
type subscriptionSummaryPayload struct {
	RoutePath string `json:"route_path"`
	Hash      uint64 `json:"hash"`
	NodeID    string `json:"node_id"`
	Active    bool   `json:"active"`
}

// CrossNodeNoticeBroker implements types.ICrossNodeForwarder by forwarding
// WebSocket notices to peer nodes via HTTP and tracking peer subscriptions.
//
// When ForwardNotice is called on node A, it:
//  1. Looks up peer subscriptions in the registry.
//  2. Enqueues forwarding tasks into a bounded lazy worker pool.
//  3. Each worker resolves peer NodeInfo via a short-TTL cache, evicts dead
//     peers, applies per-peer backoff on transient transport failures, and
//     POSTs to /api/servermanage/ws/notice.
//  4. The receiving node's relay endpoint calls RouterInfo.ExecuteLocalNotice.
type CrossNodeNoticeBroker struct {
	provider    DiscoveryProvider
	serviceName string
	localNodeID string
	httpClient  *http.Client
	sender      CrossNodeSender // optional transport-level sender; its result is final

	// peer subscription registry: routePath -> hash -> nodeID set
	subMu sync.RWMutex
	subs  map[string]map[uint64]map[string]bool

	stopped   bool
	stopMu    sync.Mutex
	drainOnce sync.Once

	// bounded async forward worker pool (lazy-initialized)
	forwardMu                sync.RWMutex
	forwardClosed            bool
	forwardStartOnce         sync.Once
	forwardQueue             chan forwardNoticeTask
	forwardWG                sync.WaitGroup
	forwardDone              chan struct{}
	workerCtx                context.Context
	workerCancel             context.CancelFunc
	forwardWorkers           int
	forwardQueueSize         int
	droppedNotices           atomic.Int64
	backoffSkipped           atomic.Int64
	lastQueueFullLogUnixNano atomic.Int64

	// short-TTL NodeInfo positive/negative cache
	nodeCacheMu     sync.RWMutex
	nodeCache       map[string]nodeCacheEntry
	nodeCacheTTL    time.Duration
	nodeLookupGroup singleflight.Group

	// per-peer transport backoff and throttled error logging
	peerStateMu          sync.Mutex
	peerStates           map[string]*peerFailureState
	peerBackoff          time.Duration
	peerFailureThreshold int
	errorLogThrottle     time.Duration
	nowFn                func() time.Time

	// localSubs tracks this node's own subscriptions (for drain).
	localSubsMu  sync.RWMutex
	localSubs    map[string]map[uint64]bool // routePath -> hash set
	replayMu     sync.Mutex
	replayCursor int
}

// NewCrossNodeNoticeBroker creates a broker backed by the given provider.
func NewCrossNodeNoticeBroker(provider DiscoveryProvider, serviceName, localNodeID string) *CrossNodeNoticeBroker {
	return &CrossNodeNoticeBroker{
		provider:             provider,
		serviceName:          serviceName,
		localNodeID:          localNodeID,
		httpClient:           &http.Client{Timeout: 3 * time.Second},
		subs:                 make(map[string]map[uint64]map[string]bool),
		localSubs:            make(map[string]map[uint64]bool),
		forwardWorkers:       defaultCrossNodeForwardWorkers,
		forwardQueueSize:     defaultCrossNodeForwardQueueSize,
		nodeCache:            make(map[string]nodeCacheEntry),
		nodeCacheTTL:         defaultCrossNodeNodeCacheTTL,
		peerStates:           make(map[string]*peerFailureState),
		peerBackoff:          defaultCrossNodePeerBackoff,
		peerFailureThreshold: defaultCrossNodePeerFailureThreshold,
		errorLogThrottle:     defaultCrossNodeLogThrottle,
	}
}

func (b *CrossNodeNoticeBroker) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn()
	}
	return time.Now()
}

func (b *CrossNodeNoticeBroker) cacheTTL() time.Duration {
	if b.nodeCacheTTL > 0 {
		return b.nodeCacheTTL
	}
	return defaultCrossNodeNodeCacheTTL
}

func (b *CrossNodeNoticeBroker) backoffDuration() time.Duration {
	if b.peerBackoff > 0 {
		return b.peerBackoff
	}
	return defaultCrossNodePeerBackoff
}

func (b *CrossNodeNoticeBroker) failureThreshold() int {
	if b.peerFailureThreshold > 0 {
		return b.peerFailureThreshold
	}
	return defaultCrossNodePeerFailureThreshold
}

func (b *CrossNodeNoticeBroker) logThrottle() time.Duration {
	if b.errorLogThrottle > 0 {
		return b.errorLogThrottle
	}
	return defaultCrossNodeLogThrottle
}

// SetSender configures an optional transport-level sender for cross-node
// requests. When set, notices and subscription summaries are routed through
// the sender instead of the default http.Client. Sender errors are final;
// replaying through HTTP could duplicate remote effects.
func (b *CrossNodeNoticeBroker) SetSender(sender CrossNodeSender) {
	b.sender = sender
}

// ForwardNotice implements types.ICrossNodeForwarder.
// It checks which peer nodes have subscribed to the given routePath+hash and
// enqueues forwarding tasks into the bounded worker pool.
func (b *CrossNodeNoticeBroker) ForwardNotice(ctx context.Context, routePath string, hash uint64, message interface{}) {
	_ = ctx
	b.stopMu.Lock()
	if b.stopped {
		b.stopMu.Unlock()
		return
	}
	b.stopMu.Unlock()

	// Find peer nodes with subscriptions.
	peers := b.peerNodesForHash(routePath, hash)
	if len(peers) == 0 {
		return
	}

	now := b.now()
	activePeers := peers[:0]
	for _, nodeID := range peers {
		if b.isPeerSkipped(nodeID, now) {
			b.backoffSkipped.Add(1)
			continue
		}
		activePeers = append(activePeers, nodeID)
	}
	if len(activePeers) == 0 {
		return
	}

	msgBytes, err := json.Marshal(message)
	if err != nil {
		logx.Errorf("CrossNodeBroker: marshal message: %v", err)
		return
	}
	payload := &forwardedNotice{
		RoutePath: routePath,
		Hash:      hash,
		Message:   msgBytes,
	}

	for _, nodeID := range activePeers {
		b.enqueueForwardTask(nodeID, payload)
	}
}

func (b *CrossNodeNoticeBroker) ensureForwardWorkersLocked() {
	b.forwardStartOnce.Do(func() {
		workers := b.forwardWorkers
		if workers <= 0 {
			workers = defaultCrossNodeForwardWorkers
		}
		queueSize := b.forwardQueueSize
		if queueSize <= 0 {
			queueSize = defaultCrossNodeForwardQueueSize
		}
		wCtx, wCancel := context.WithCancel(context.Background())
		b.workerCtx = wCtx
		b.workerCancel = wCancel
		q := make(chan forwardNoticeTask, queueSize)
		b.forwardQueue = q
		for i := 0; i < workers; i++ {
			b.forwardWG.Add(1)
			go b.runForwardWorker(wCtx, q)
		}
	})
}

func (b *CrossNodeNoticeBroker) enqueueForwardTask(nodeID string, payload *forwardedNotice) {
	b.forwardMu.RLock()
	if b.forwardClosed {
		b.forwardMu.RUnlock()
		return
	}
	b.ensureForwardWorkersLocked()
	q := b.forwardQueue
	enqueued := false
	if q != nil {
		select {
		case q <- forwardNoticeTask{nodeID: nodeID, payload: payload}:
			enqueued = true
		default:
		}
	}
	b.forwardMu.RUnlock()

	if !enqueued {
		dropped := b.droppedNotices.Add(1)
		b.logQueueFullThrottled(dropped)
	}
}

func (b *CrossNodeNoticeBroker) logQueueFullThrottled(droppedTotal int64) {
	now := b.now().UnixNano()
	interval := b.logThrottle().Nanoseconds()
	for {
		last := b.lastQueueFullLogUnixNano.Load()
		if last != 0 && now-last < interval {
			return
		}
		if b.lastQueueFullLogUnixNano.CompareAndSwap(last, now) {
			logx.Errorw("cross_node_broker_forward_queue_full",
				logx.Field("service", b.serviceName),
				logx.Field("dropped_total", droppedTotal),
			)
			return
		}
	}
}

func (b *CrossNodeNoticeBroker) runForwardWorker(ctx context.Context, q <-chan forwardNoticeTask) {
	defer b.forwardWG.Done()
	for task := range q {
		b.sendNoticeToPeer(ctx, task.nodeID, task.payload)
	}
}

func (b *CrossNodeNoticeBroker) stopForwardWorkers(ctx context.Context) {
	b.forwardMu.Lock()
	b.forwardClosed = true
	q := b.forwardQueue
	done := b.forwardDone
	cancel := b.workerCancel
	if q != nil && done == nil {
		done = make(chan struct{})
		b.forwardDone = done
		close(q)
		b.forwardQueue = nil
		go func() {
			b.forwardWG.Wait()
			close(done)
		}()
	}
	b.forwardMu.Unlock()

	if done == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
	case <-ctx.Done():
		if cancel != nil {
			cancel()
		}
	}
}

// OnSubscriptionChange implements types.ICrossNodeForwarder.
// It broadcasts local subscription state to all running peer nodes.
func (b *CrossNodeNoticeBroker) OnSubscriptionChange(routePath string, hash uint64, active bool) {
	b.stopMu.Lock()
	if b.stopped {
		b.stopMu.Unlock()
		return
	}
	b.stopMu.Unlock()

	b.localSubsMu.Lock()
	if active {
		if b.localSubs[routePath] == nil {
			b.localSubs[routePath] = make(map[uint64]bool)
		}
		b.localSubs[routePath][hash] = true
	} else {
		if b.localSubs[routePath] != nil {
			delete(b.localSubs[routePath], hash)
			if len(b.localSubs[routePath]) == 0 {
				delete(b.localSubs, routePath)
			}
		}
	}
	b.localSubsMu.Unlock()

	summary := &subscriptionSummaryPayload{
		RoutePath: routePath,
		Hash:      hash,
		NodeID:    b.localNodeID,
		Active:    active,
	}
	// Push to all running peers.
	nodes, err := b.provider.List(context.Background(), b.serviceName, NodeStatusRunning)
	if err != nil {
		logx.Errorf("CrossNodeBroker: list nodes for subscription sync: %v", err)
		return
	}
	for _, n := range nodes {
		if n.ID == b.localNodeID {
			continue
		}
		go b.sendSummaryToPeer(n, summary)
	}
}

// UpdatePeerSubscription updates the local registry when a peer node notifies
// us of a subscription change. Called by the relay endpoint.
func (b *CrossNodeNoticeBroker) UpdatePeerSubscription(routePath string, hash uint64, nodeID string, active bool) {
	b.subMu.Lock()
	if active {
		if b.subs == nil {
			b.subs = make(map[string]map[uint64]map[string]bool)
		}
		if b.subs[routePath] == nil {
			b.subs[routePath] = make(map[uint64]map[string]bool)
		}
		if b.subs[routePath][hash] == nil {
			b.subs[routePath][hash] = make(map[string]bool)
		}
		b.subs[routePath][hash][nodeID] = true
	} else {
		if hashes := b.subs[routePath]; hashes != nil {
			if nodes := hashes[hash]; nodes != nil {
				delete(nodes, nodeID)
				if len(nodes) == 0 {
					delete(hashes, hash)
				}
			}
			if len(hashes) == 0 {
				delete(b.subs, routePath)
			}
		}
	}
	b.subMu.Unlock()

	if active {
		// 节点重新上报订阅时清除旧负缓存与退避状态，便于同 ID 重启后立即恢复转发。
		b.clearNegativeCache(nodeID)
		b.resetPeerFailure(nodeID)
	}
}

// HasPeerSubscribedHash 以 O(1) 读锁检查指定路由与完整 hash 是否存在对等节点订阅（排除本节点）。
func (b *CrossNodeNoticeBroker) HasPeerSubscribedHash(routePath string, hash uint64) bool {
	b.subMu.RLock()
	defer b.subMu.RUnlock()
	nodes := b.subs[routePath][hash]
	if len(nodes) == 0 {
		return false
	}
	if b.localNodeID == "" {
		return true
	}
	for id := range nodes {
		if id != b.localNodeID {
			return true
		}
	}
	return false
}

// PeerSubscribedHashes 返回指定路由当前由对等节点持有的订阅 hash 快照。
func (b *CrossNodeNoticeBroker) PeerSubscribedHashes(routePath string) []uint64 {
	b.subMu.RLock()
	hashes := make([]uint64, 0, len(b.subs[routePath]))
	for hash, nodes := range b.subs[routePath] {
		if len(nodes) > 0 {
			hashes = append(hashes, hash)
		}
	}
	b.subMu.RUnlock()
	sort.Slice(hashes, func(i, j int) bool { return hashes[i] < hashes[j] })
	return hashes
}

// DrainAndStop broadcasts subscription-removed events for all local subscriptions,
// marks the broker as stopped, and drains the bounded forwarding worker pool idempotently.
// Called by ServiceContext.Stop().
func (b *CrossNodeNoticeBroker) DrainAndStop(ctx context.Context) {
	b.drainOnce.Do(func() {
		b.localSubsMu.RLock()
		type pathHash struct {
			path string
			hash uint64
		}
		toRemove := make([]pathHash, 0)
		for path, hashes := range b.localSubs {
			for hash := range hashes {
				toRemove = append(toRemove, pathHash{path, hash})
			}
		}
		b.localSubsMu.RUnlock()

		for _, item := range toRemove {
			b.OnSubscriptionChange(item.path, item.hash, false)
		}

		b.stopMu.Lock()
		b.stopped = true
		b.stopMu.Unlock()
	})

	b.stopForwardWorkers(ctx)
}

func (b *CrossNodeNoticeBroker) evictPeerSubscriptions(nodeID string) {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	for routePath, hashes := range b.subs {
		for hash, nodes := range hashes {
			if nodes[nodeID] {
				delete(nodes, nodeID)
				if len(nodes) == 0 {
					delete(hashes, hash)
				}
			}
		}
		if len(hashes) == 0 {
			delete(b.subs, routePath)
		}
	}
}

func (b *CrossNodeNoticeBroker) isPeerSkipped(nodeID string, now time.Time) bool {
	b.nodeCacheMu.RLock()
	if entry, ok := b.nodeCache[nodeID]; ok && entry.missing && now.Before(entry.expiresAt) {
		b.nodeCacheMu.RUnlock()
		return true
	}
	b.nodeCacheMu.RUnlock()

	b.peerStateMu.Lock()
	state := b.peerStates[nodeID]
	skipped := state != nil && now.Before(state.backoffUntil)
	b.peerStateMu.Unlock()
	return skipped
}

func (b *CrossNodeNoticeBroker) getCachedNode(nodeID string, now time.Time) (*NodeInfo, bool, bool) {
	b.nodeCacheMu.RLock()
	entry, ok := b.nodeCache[nodeID]
	b.nodeCacheMu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, false, false
	}
	return entry.node, entry.missing, true
}

func (b *CrossNodeNoticeBroker) setNodeCache(nodeID string, node *NodeInfo, missing bool, now time.Time) {
	var cp *NodeInfo
	if node != nil {
		c := *node
		cp = &c
	}
	b.nodeCacheMu.Lock()
	if b.nodeCache == nil {
		b.nodeCache = make(map[string]nodeCacheEntry)
	}
	b.nodeCache[nodeID] = nodeCacheEntry{
		node:      cp,
		missing:   missing,
		expiresAt: now.Add(b.cacheTTL()),
	}
	b.nodeCacheMu.Unlock()
}

func (b *CrossNodeNoticeBroker) invalidateNodeCache(nodeID string) {
	b.nodeCacheMu.Lock()
	delete(b.nodeCache, nodeID)
	b.nodeCacheMu.Unlock()
}

func (b *CrossNodeNoticeBroker) clearNegativeCache(nodeID string) {
	b.nodeCacheMu.Lock()
	if entry, ok := b.nodeCache[nodeID]; ok && entry.missing {
		delete(b.nodeCache, nodeID)
	}
	b.nodeCacheMu.Unlock()
}

func (b *CrossNodeNoticeBroker) shouldLogPeerError(nodeID string, now time.Time) bool {
	b.peerStateMu.Lock()
	defer b.peerStateMu.Unlock()
	if b.peerStates == nil {
		b.peerStates = make(map[string]*peerFailureState)
	}
	state := b.peerStates[nodeID]
	if state == nil {
		state = &peerFailureState{}
		b.peerStates[nodeID] = state
	}
	if !state.lastLogAt.IsZero() && now.Sub(state.lastLogAt) < b.logThrottle() {
		return false
	}
	state.lastLogAt = now
	return true
}

func (b *CrossNodeNoticeBroker) recordPeerFailure(nodeID string, err error, now time.Time) (shouldLog bool, openedBackoff bool) {
	transient := isTransientPeerError(err)
	b.peerStateMu.Lock()
	defer b.peerStateMu.Unlock()
	if b.peerStates == nil {
		b.peerStates = make(map[string]*peerFailureState)
	}
	state := b.peerStates[nodeID]
	if state == nil {
		state = &peerFailureState{}
		b.peerStates[nodeID] = state
	}
	if transient {
		state.consecutive++
		if state.consecutive >= b.failureThreshold() {
			state.backoffUntil = now.Add(b.backoffDuration())
			openedBackoff = true
		}
	}
	if state.lastLogAt.IsZero() || now.Sub(state.lastLogAt) >= b.logThrottle() {
		state.lastLogAt = now
		shouldLog = true
	}
	return shouldLog, openedBackoff
}

func (b *CrossNodeNoticeBroker) resetPeerFailure(nodeID string) {
	b.peerStateMu.Lock()
	delete(b.peerStates, nodeID)
	b.peerStateMu.Unlock()
}

func isTransientPeerError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var grpcErr grpcStatusCoder
	if errors.As(err, &grpcErr) {
		if st := grpcErr.GRPCStatus(); st != nil {
			switch st.Code() {
			case codes.Unavailable, codes.DeadlineExceeded:
				return true
			}
		}
	}
	var httpErr *crossNodeHTTPStatusError
	if errors.As(err, &httpErr) && httpErr.statusCode >= http.StatusInternalServerError {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	return false
}

// resolvePeerNode returns a cached running NodeInfo or queries the provider once
// per peer (coalesced via singleflight to prevent cold-cache stampedes).
// Returns dead=true when the peer is missing or not in running state.
func (b *CrossNodeNoticeBroker) resolvePeerNode(ctx context.Context, nodeID string) (node *NodeInfo, dead bool, err error) {
	now := b.now()
	if cached, missing, hit := b.getCachedNode(nodeID, now); hit {
		if missing {
			return nil, true, nil
		}
		return cached, false, nil
	}

	type lookupResult struct {
		node *NodeInfo
		dead bool
	}
	resAny, lookupErr, _ := b.nodeLookupGroup.Do(nodeID, func() (interface{}, error) {
		curNow := b.now()
		if cached, missing, hit := b.getCachedNode(nodeID, curNow); hit {
			return lookupResult{node: cached, dead: missing}, nil
		}
		// 共享回源使用有界独立超时，避免单个调用方取消连累并发等待者。
		lookupCtx, cancel := context.WithTimeout(context.Background(), defaultCrossNodeLookupTimeout)
		defer cancel()
		fetched, err := b.provider.Get(lookupCtx, nodeID)
		curNow = b.now()
		if err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				b.setNodeCache(nodeID, nil, true, curNow)
				return lookupResult{dead: true}, err
			}
			return lookupResult{}, err
		}
		if fetched == nil || (fetched.Status != "" && fetched.Status != NodeStatusRunning) {
			b.setNodeCache(nodeID, nil, true, curNow)
			return lookupResult{dead: true}, nil
		}
		b.setNodeCache(nodeID, fetched, false, curNow)
		return lookupResult{node: fetched}, nil
	})
	_ = ctx
	res, _ := resAny.(lookupResult)
	return res.node, res.dead, lookupErr
}

// peerNodesForHash returns node IDs that have subscribers for routePath+hash,
// excluding this node.
func (b *CrossNodeNoticeBroker) peerNodesForHash(routePath string, hash uint64) []string {
	b.subMu.RLock()
	defer b.subMu.RUnlock()
	hashes, ok := b.subs[routePath]
	if !ok {
		return nil
	}
	nodes, ok := hashes[hash]
	if !ok {
		return nil
	}
	result := make([]string, 0, len(nodes))
	for id := range nodes {
		if id != b.localNodeID {
			result = append(result, id)
		}
	}
	return result
}

// sendNoticeToPeer looks up the peer node address (cached) and sends the forwarded notice.
func (b *CrossNodeNoticeBroker) sendNoticeToPeer(ctx context.Context, nodeID string, payload *forwardedNotice) {
	now := b.now()
	if b.isPeerSkipped(nodeID, now) {
		b.backoffSkipped.Add(1)
		return
	}

	node, dead, err := b.resolvePeerNode(ctx, nodeID)
	if dead {
		b.evictPeerSubscriptions(nodeID)
		if b.shouldLogPeerError(nodeID, b.now()) {
			logx.Infow("cross_node_broker_dead_peer_evicted",
				logx.Field("service", b.serviceName),
				logx.Field("peer", nodeID),
				logx.Field("error", err),
			)
		}
		return
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if b.shouldLogPeerError(nodeID, b.now()) {
			logx.Errorw("cross_node_broker_get_node_failed",
				logx.Field("service", b.serviceName),
				logx.Field("peer", nodeID),
				logx.Field("error", err),
			)
		}
		return
	}

	if err := b.postContext(ctx, node, "/api/servermanage/ws/notice", payload); err != nil {
		b.invalidateNodeCache(nodeID)
		if ctx.Err() != nil {
			return
		}
		shouldLog, openedBackoff := b.recordPeerFailure(nodeID, err, b.now())
		if shouldLog {
			logx.Errorw("cross_node_broker_forward_notice_failed",
				logx.Field("service", b.serviceName),
				logx.Field("peer", nodeID),
				logx.Field("backoff", openedBackoff),
				logx.Field("error", err),
			)
		}
		return
	}
	b.resetPeerFailure(nodeID)
}

// sendSummaryToPeer POSTs a subscription summary change to a peer node.
func (b *CrossNodeNoticeBroker) sendSummaryToPeer(node *NodeInfo, payload *subscriptionSummaryPayload) {
	if err := b.post(node, "/api/servermanage/ws/subscription", payload); err != nil {
		logx.Errorf("CrossNodeBroker: send subscription summary to %s: %v", node.ID, err)
	}
}

func (b *CrossNodeNoticeBroker) post(node *NodeInfo, path string, payload interface{}) error {
	return b.postContext(context.Background(), node, path, payload)
}

func (b *CrossNodeNoticeBroker) postContext(parentCtx context.Context, node *NodeInfo, path string, payload interface{}) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	// A configured sender owns the complete protocol choice. Its result is final.
	if b.sender != nil {
		ctx, cancel := context.WithTimeout(parentCtx, 3*time.Second)
		defer cancel()
		_, senderErr := b.sender(ctx, node, data, path)
		return senderErr
	}

	target := net.JoinHostPort(node.Address, strconv.Itoa(node.Port))
	url := "http://" + target + path
	req, err := http.NewRequestWithContext(parentCtx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return &crossNodeHTTPStatusError{
			statusCode: resp.StatusCode,
			status:     resp.Status,
		}
	}
	return nil
}
