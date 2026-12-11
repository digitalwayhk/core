package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
)

const resolverEmptyRefreshInterval = 100 * time.Millisecond

var ErrTargetServiceUnavailable = errors.New("target service unavailable")

// ResolvedService 是一次服务解析得到的不可变目标快照。
type ResolvedService struct {
	Info              *types.TargetInfo
	Endpoints         transport.TransportEndpoints
	Local             *ServiceContext
	NodeID            string
	ServiceInstanceID string
}

type resolverEntry struct {
	nodes            []*cluster.NodeInfo
	cancel           func()
	lastRefreshNanos atomic.Int64
}

// ServiceResolver 把服务名解析为同进程 ServiceContext 或集群健康节点。
// 它不拥有 ClusterProvider，只负责维护按目标服务划分的 Watch 快照。
type ServiceResolver struct {
	mu             sync.RWMutex
	provider       cluster.DiscoveryProvider
	local          func(string) *ServiceContext
	balancer       cluster.LoadBalancer
	keyed          cluster.LoadBalancer
	keyedByService map[string]cluster.LoadBalancer
	entries        map[string]*resolverEntry
	protocols      map[string]struct{}
	closed         bool
}

func NewServiceResolver(provider cluster.DiscoveryProvider, local func(string) *ServiceContext, protocols ...string) *ServiceResolver {
	if local == nil {
		local = func(string) *ServiceContext { return nil }
	}
	resolver := &ServiceResolver{
		provider:       provider,
		local:          local,
		balancer:       cluster.NewRoundRobinBalancer(),
		keyed:          cluster.NewConsistentHashBalancer(),
		keyedByService: make(map[string]cluster.LoadBalancer),
		entries:        make(map[string]*resolverEntry),
	}
	resolver.SetProtocols(protocols...)
	return resolver
}

// SetKeyedRouteHints configures per-service pinned keyed route hints with consistent-hash fallback.
func (r *ServiceResolver) SetKeyedRouteHints(hints map[string]map[string]string) {
	if r == nil {
		return
	}
	next := make(map[string]cluster.LoadBalancer, len(hints))
	for rawService, pins := range hints {
		service := strings.ToLower(strings.TrimSpace(rawService))
		if service == "" || len(pins) == 0 {
			continue
		}
		next[service] = cluster.NewPinnedConsistentHashBalancer(pins)
	}
	r.mu.Lock()
	r.keyedByService = next
	r.mu.Unlock()
}

// SetProtocols 设置当前调用方允许使用的协议集合。空集合保持旧行为，允许所有过渡协议。
func (r *ServiceResolver) SetProtocols(protocols ...string) {
	allowed := make(map[string]struct{})
	for _, protocol := range protocols {
		protocol = strings.ToLower(strings.TrimSpace(protocol))
		if protocol != "" {
			allowed[protocol] = struct{}{}
		}
	}
	r.mu.Lock()
	r.protocols = allowed
	r.mu.Unlock()
}

func (r *ServiceResolver) Resolve(ctx context.Context, serviceName string) (*ResolvedService, error) {
	return r.resolve(ctx, serviceName, "", nil)
}

// ResolveWithKey 使用稳定业务 key 选择目标实例；空 key 会失败，不能退回轮询。
func (r *ServiceResolver) ResolveWithKey(ctx context.Context, serviceName, hashKey string) (*ResolvedService, error) {
	hashKey = strings.TrimSpace(hashKey)
	if hashKey == "" {
		return nil, fmt.Errorf("%w: service hash key is empty", ErrTargetServiceUnavailable)
	}
	return r.resolve(ctx, serviceName, hashKey, nil)
}

// ResolveInstance 只解析归属权威指定的实例，禁止退到其他健康哈希候选。
func (r *ServiceResolver) ResolveInstance(ctx context.Context, serviceName, instanceID string) (*ResolvedService, error) {
	serviceName = strings.ToLower(strings.TrimSpace(serviceName))
	instanceID = strings.TrimSpace(instanceID)
	if serviceName == "" || instanceID == "" {
		return nil, ErrTargetServiceUnavailable
	}
	if local := r.local(serviceName); local != nil && local.Config != nil && local.ServiceInstanceID == instanceID {
		address := local.RuntimeAddress()
		return &ResolvedService{Local: local, ServiceInstanceID: instanceID, Info: &types.TargetInfo{TargetAddress: address, TargetService: serviceName, TargetPort: local.Config.Port, TargetGRPCPort: local.Config.Transport.GRPC.Port}, Endpoints: serviceTransportEndpoints(address, local.Config.Port, local.Config.Transport.GRPC.Port)}, nil
	}
	entry, err := r.ensureEntry(ctx, serviceName)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	nodes := entry.nodes
	protocols := r.protocols
	r.mu.RUnlock()
	node := findHealthyInstance(nodes, protocols, instanceID)
	if node == nil {
		if refreshed := r.refreshEntryIfNeeded(ctx, serviceName, entry); refreshed != nil {
			r.mu.RLock()
			protocols = r.protocols
			r.mu.RUnlock()
			node = findHealthyInstance(refreshed, protocols, instanceID)
		}
	}
	if node != nil {
		return &ResolvedService{
			NodeID:            node.ID,
			ServiceInstanceID: node.ServiceInstanceID,
			Info: &types.TargetInfo{
				TargetAddress:  node.Address,
				TargetService:  serviceName,
				TargetPort:     node.Port,
				TargetGRPCPort: node.GRPCPort,
			},
			Endpoints: serviceTransportEndpoints(node.Address, node.Port, node.GRPCPort),
		}, nil
	}
	return nil, ErrTargetServiceUnavailable
}

// servicePreSendAlternate retains the already filtered discovery snapshot. Only
// a failed preflight walks it, without advancing the round-robin cursor again.
type servicePreSendAlternate struct {
	primary *cluster.NodeInfo
	healthy []*cluster.NodeInfo
}

func (snapshot *servicePreSendAlternate) pick() *cluster.NodeInfo {
	if snapshot == nil || snapshot.primary == nil {
		return nil
	}
	primary := snapshot.primary
	for _, node := range snapshot.healthy {
		if node.ID == primary.ID || (node.ServiceInstanceID != "" && node.ServiceInstanceID == primary.ServiceInstanceID) {
			continue
		}
		// A different registry identity can advertise the same physical endpoint.
		if node.Address == primary.Address &&
			((node.GRPCPort > 0 && node.GRPCPort == primary.GRPCPort) ||
				(node.Port > 0 && node.Port == primary.Port)) {
			continue
		}
		return node
	}
	return nil
}

func (r *ServiceResolver) resolve(ctx context.Context, serviceName, hashKey string, alternate *servicePreSendAlternate) (*ResolvedService, error) {
	serviceName = strings.ToLower(strings.TrimSpace(serviceName))
	if serviceName == "" {
		return nil, fmt.Errorf("%w: service name is empty", ErrTargetServiceUnavailable)
	}
	if hashKey == "" {
		if local := r.local(serviceName); local != nil && local.Config != nil {
			address := local.RuntimeAddress()
			grpcPort := local.Config.Transport.GRPC.Port
			return &ResolvedService{
				Local:             local,
				ServiceInstanceID: local.ServiceInstanceID,
				Info: &types.TargetInfo{
					TargetAddress: address, TargetService: serviceName,
					TargetPort:     local.Config.Port,
					TargetGRPCPort: grpcPort,
				},
				Endpoints: serviceTransportEndpoints(address, local.Config.Port, grpcPort),
			}, nil
		}
	}

	entry, err := r.ensureEntry(ctx, serviceName)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	nodes := entry.nodes
	protocols := r.protocols
	svcKeyed := r.keyedByService[serviceName]
	r.mu.RUnlock()
	healthy := filterHealthyNodes(nodes, protocols)
	if len(healthy) == 0 {
		if refreshed := r.refreshEntryIfNeeded(ctx, serviceName, entry); refreshed != nil {
			r.mu.RLock()
			protocols = r.protocols
			svcKeyed = r.keyedByService[serviceName]
			r.mu.RUnlock()
			healthy = filterHealthyNodes(refreshed, protocols)
		}
	}
	if len(healthy) == 0 {
		return nil, fmt.Errorf("%w: service=%s", ErrTargetServiceUnavailable, serviceName)
	}
	balancer := r.balancer
	hint := cluster.BalanceHint{}
	if hashKey != "" {
		if svcKeyed != nil {
			balancer = svcKeyed
		} else {
			balancer = r.keyed
		}
		hint.HashKey = hashKey
	}
	node, err := balancer.Pick(ctx, healthy, hint)
	if err != nil {
		return nil, fmt.Errorf("%w: service=%s: %v", ErrTargetServiceUnavailable, serviceName, err)
	}
	if alternate != nil {
		alternate.primary, alternate.healthy = node, healthy
	}
	return &ResolvedService{
		NodeID:            node.ID,
		ServiceInstanceID: node.ServiceInstanceID,
		Info: &types.TargetInfo{
			TargetAddress: node.Address, TargetService: serviceName,
			TargetPort:     node.Port,
			TargetGRPCPort: node.GRPCPort,
		},
		Endpoints: serviceTransportEndpoints(node.Address, node.Port, node.GRPCPort),
	}, nil
}

func nodeSupportsProtocols(node *cluster.NodeInfo, protocols map[string]struct{}) bool {
	if len(protocols) == 0 {
		return node.GRPCPort > 0 || node.Port > 0
	}
	if _, ok := protocols["grpc"]; ok && node.GRPCPort > 0 {
		return true
	}
	if _, ok := protocols["http"]; ok && node.Port > 0 {
		return true
	}
	return false
}

func serviceTransportEndpoints(address string, httpPort, grpcPort int) transport.TransportEndpoints {
	var endpoints transport.TransportEndpoints
	if grpcPort > 0 {
		endpoints.GRPC = net.JoinHostPort(address, strconv.Itoa(grpcPort))
	}
	if httpPort > 0 {
		endpoint := &url.URL{Scheme: "http", Host: net.JoinHostPort(address, strconv.Itoa(httpPort))}
		endpoints.HTTP = endpoint.String()
	}
	return endpoints
}

func (r *ServiceResolver) ensureEntry(ctx context.Context, serviceName string) (*resolverEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, fmt.Errorf("%w: resolver closed", ErrTargetServiceUnavailable)
	}
	if entry := r.entries[serviceName]; entry != nil {
		return entry, nil
	}
	if r.provider == nil {
		return nil, fmt.Errorf("%w: no discovery provider for %s", ErrTargetServiceUnavailable, serviceName)
	}
	nodes, err := r.provider.List(ctx, serviceName, cluster.NodeStatusRunning)
	if err != nil {
		return nil, fmt.Errorf("%w: list %s: %v", ErrTargetServiceUnavailable, serviceName, err)
	}
	entry := &resolverEntry{nodes: cloneResolverNodes(nodes)}
	entry.lastRefreshNanos.Store(time.Now().UnixNano())
	watchCtx, watchCancel := context.WithCancel(context.Background())
	cancel, err := r.provider.Watch(watchCtx, serviceName, func(updated []*cluster.NodeInfo) {
		r.mu.Lock()
		if current := r.entries[serviceName]; current != nil && !r.closed {
			current.nodes = cloneResolverNodes(updated)
		}
		r.mu.Unlock()
	})
	if err != nil {
		watchCancel()
		return nil, fmt.Errorf("%w: watch %s: %v", ErrTargetServiceUnavailable, serviceName, err)
	}
	entry.cancel = func() {
		watchCancel()
		if cancel != nil {
			cancel()
		}
	}
	r.entries[serviceName] = entry
	return entry, nil
}

func filterHealthyNodes(nodes []*cluster.NodeInfo, protocols map[string]struct{}) []*cluster.NodeInfo {
	healthy := make([]*cluster.NodeInfo, 0, len(nodes))
	for _, node := range nodes {
		if node != nil && node.Status == cluster.NodeStatusRunning && node.Address != "" && nodeSupportsProtocols(node, protocols) {
			healthy = append(healthy, node)
		}
	}
	return healthy
}

func findHealthyInstance(nodes []*cluster.NodeInfo, protocols map[string]struct{}, instanceID string) *cluster.NodeInfo {
	for _, node := range nodes {
		if node != nil && node.ServiceInstanceID == instanceID && node.Status == cluster.NodeStatusRunning && node.Address != "" && nodeSupportsProtocols(node, protocols) {
			return node
		}
	}
	return nil
}

// refreshEntryIfNeeded 在本地缓存无可用健康节点时节流向发现后端主动拉取最新节点列表。
func (r *ServiceResolver) refreshEntryIfNeeded(ctx context.Context, serviceName string, entry *resolverEntry) []*cluster.NodeInfo {
	if entry == nil {
		return nil
	}
	nowNanos := time.Now().UnixNano()
	prevNanos := entry.lastRefreshNanos.Load()
	if nowNanos-prevNanos < int64(resolverEmptyRefreshInterval) {
		return nil
	}
	if !entry.lastRefreshNanos.CompareAndSwap(prevNanos, nowNanos) {
		return nil
	}
	r.mu.RLock()
	closed := r.closed
	provider := r.provider
	stillCurrent := !closed && r.entries[serviceName] == entry
	r.mu.RUnlock()
	if !stillCurrent || provider == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nodes, err := provider.List(ctx, serviceName, cluster.NodeStatusRunning)
	if err != nil {
		return nil
	}
	cloned := cloneResolverNodes(nodes)
	r.mu.Lock()
	if !r.closed && r.entries[serviceName] == entry {
		entry.nodes = cloned
	}
	r.mu.Unlock()
	return cloned
}

func (r *ServiceResolver) SetProvider(provider cluster.DiscoveryProvider) {
	r.mu.Lock()
	entries := r.entries
	r.entries = make(map[string]*resolverEntry)
	r.provider = provider
	r.mu.Unlock()
	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func (r *ServiceResolver) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	entries := r.entries
	r.entries = nil
	r.mu.Unlock()
	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func cloneResolverNodes(source []*cluster.NodeInfo) []*cluster.NodeInfo {
	result := make([]*cluster.NodeInfo, 0, len(source))
	for _, node := range source {
		if node == nil {
			continue
		}
		copyNode := *node
		result = append(result, &copyNode)
	}
	return result
}
