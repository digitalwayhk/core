// 本文件实现 ServiceContext 集群服务发现、Provider 切换、成员关系及 MachineID 分配。
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/identity"
	"github.com/digitalwayhk/core/pkg/server/runtime"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/gofrs/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

// SyncProviderAfterSwitch updates ClusterProvider to match the switcher's
// current provider and, if the service is already running, restarts membership
// and the CrossNode broker with the new provider.
func (own *ServiceContext) SyncProviderAfterSwitch() error {
	own.beginLifecycleOperation()
	defer own.endLifecycleOperation()
	return own.syncProviderAfterSwitch()
}

// ClusterProviderSnapshot reads provider identity and nodes within the service
// lifecycle boundary so switching and shutdown cannot replace or close it.
func (own *ServiceContext) ClusterProviderSnapshot(
	ctx context.Context,
	serviceName string,
	statuses ...cluster.NodeStatus,
) (string, []*cluster.NodeInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := own.beginLifecycleOperationContext(ctx); err != nil {
		return "", nil, fmt.Errorf("cluster: wait for provider query: %w", err)
	}
	defer own.endLifecycleOperation()

	own.lifecycleMu.Lock()
	provider := own.ClusterProvider
	terminated := own.terminated
	own.lifecycleMu.Unlock()
	if terminated || provider == nil {
		return "none", []*cluster.NodeInfo{}, nil
	}
	providerName := provider.Name()
	nodes, err := provider.List(ctx, serviceName, statuses...)
	if err != nil {
		return "", nil, err
	}
	return providerName, nodes, nil
}

func (own *ServiceContext) syncProviderAfterSwitch() error {

	own.lifecycleMu.Lock()
	switcher := own.ClusterSwitcher
	oldProvider := own.ClusterProvider
	own.lifecycleMu.Unlock()
	if switcher == nil {
		return nil
	}
	newProvider := switcher.Current()
	if newProvider == oldProvider {
		return nil
	}

	own.lifecycleMu.Lock()
	running := own.isStart.Load()
	membership := own.membership
	broker := own.CrossNodeBroker
	nodeID := own.nodeID
	own.lifecycleMu.Unlock()
	if !running {
		own.lifecycleMu.Lock()
		own.ClusterProvider = newProvider
		own.ownsClusterProvider = newProvider != nil && newProvider != processLocalRegistry
		if own.ServiceResolver != nil {
			own.ServiceResolver.SetProvider(newProvider)
		}
		own.lifecycleMu.Unlock()
		return nil
	}

	if own.stableIdentity != nil {
		own.stableIdentity.observe(time.Now(), identity.ErrAdmissionUnavailable)
	}
	if membership != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
		stopErr := membership.Stop(stopCtx)
		cancel()
		if stopErr != nil {
			err := fmt.Errorf("switch discovery provider for service %s node %s from %s to %s: stop old membership: %w",
				own.Service.Name, nodeID, providerName(oldProvider), providerName(newProvider), stopErr)
			own.setRuntimeError(err)
			own.isStart.Store(false)
			return err
		}
	}

	nodeID, node, interval := own.clusterMembershipConfig()
	var newMembership *cluster.MembershipManager
	var newBroker *cluster.CrossNodeNoticeBroker
	if newProvider != nil {
		var err error
		newMembership, err = own.startMembership(newProvider, node, interval, own.grpcServer)
		if err != nil {
			switchErr := fmt.Errorf("switch discovery provider for service %s node %s from %s to %s: register new membership: %w",
				own.Service.Name, nodeID, providerName(oldProvider), providerName(newProvider), err)
			own.setRuntimeError(switchErr)
			own.isStart.Store(false)
			return switchErr
		}
		newBroker = cluster.NewCrossNodeNoticeBroker(newProvider, own.Service.Name, nodeID)
		if own.TransportSelector != nil {
			newBroker.SetSender(own.makeCrossNodeSender())
		}
	}
	if broker != nil {
		types.ClearCrossNodeForwarderForService(own.Service.Name, broker)
		drainCtx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
		broker.DrainAndStop(drainCtx)
		cancel()
	}
	if newBroker != nil {
		types.SetCrossNodeForwarderForService(own.Service.Name, newBroker)
	}

	own.lifecycleMu.Lock()
	own.ClusterProvider = newProvider
	own.ownsClusterProvider = newProvider != nil && newProvider != processLocalRegistry
	if own.ServiceResolver != nil {
		own.ServiceResolver.SetProvider(newProvider)
	}
	own.nodeID = nodeID
	own.membership = newMembership
	own.CrossNodeBroker = newBroker
	own.lifecycleMu.Unlock()
	return nil
}

// BeginProviderSwitch starts a provider migration inside the service lifecycle
// boundary. A target not accepted by Begin is closed before this method returns.
func (own *ServiceContext) BeginProviderSwitch(ctx context.Context, to cluster.DiscoveryProvider) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := own.beginLifecycleOperationContext(ctx); err != nil {
		return closeRejectedSwitchTarget(ctx, to, err)
	}
	defer own.endLifecycleOperation()

	own.lifecycleMu.Lock()
	terminated := own.terminated
	preDraining := own.preDrain != nil
	switcher := own.ClusterSwitcher
	own.lifecycleMu.Unlock()
	if terminated {
		return closeRejectedSwitchTarget(ctx, to, errors.New("cluster: service context is terminated"))
	}
	if preDraining {
		return closeRejectedSwitchTarget(ctx, to, errors.New("cluster: service context is pre-draining"))
	}
	if startup := own.legacyMachineID; startup != nil && !startup.published {
		return closeRejectedSwitchTarget(ctx, to, errors.New("cluster: legacy MachineID startup is not complete"))
	}
	if switcher == nil {
		return closeRejectedSwitchTarget(ctx, to, errors.New("cluster: switcher not initialised"))
	}
	if own.stableIdentity != nil {
		if _, ok := to.(cluster.OwnedRegistry); !ok {
			return closeRejectedSwitchTarget(ctx, to, errors.New("stable target lacks atomic ownership capability"))
		}
	}
	if err := beginProviderSwitch(ctx, switcher, to); err != nil {
		return err
	}
	own.lifecycleMu.Lock()
	own.providerSwitchActive = true
	own.lifecycleMu.Unlock()
	return nil
}

// CompleteProviderSwitch promotes, synchronizes, and finalizes a provider
// migration as one lifecycle operation, so shutdown cannot interleave.
func (own *ServiceContext) CompleteProviderSwitch(ctx context.Context) error {
	own.beginLifecycleOperation()
	defer own.endLifecycleOperation()

	own.lifecycleMu.Lock()
	terminated := own.terminated
	running := own.isStart.Load()
	switcher := own.ClusterSwitcher
	own.lifecycleMu.Unlock()
	if terminated {
		return errors.New("cluster: service context is terminated")
	}
	if switcher == nil {
		return errors.New("cluster: switcher not initialised")
	}
	if transaction, ok := switcher.(cluster.ProviderSwitchTransaction); ok {
		if err := transaction.Promote(ctx); err != nil {
			return err
		}
		if err := own.syncProviderAfterSwitch(); err != nil {
			return err
		}
		if err := transaction.Finalize(ctx); err != nil {
			return err
		}
		own.lifecycleMu.Lock()
		own.providerSwitchActive = false
		own.lifecycleMu.Unlock()
		return nil
	}
	if running {
		return errors.New("cluster: running provider switch requires transactional switcher")
	}
	if err := switcher.Complete(ctx); err != nil {
		return err
	}
	if err := own.syncProviderAfterSwitch(); err != nil {
		return err
	}
	own.lifecycleMu.Lock()
	own.providerSwitchActive = false
	own.lifecycleMu.Unlock()
	return nil
}

// RollbackProviderSwitch serializes a management rollback with service
// startup and shutdown.
func (own *ServiceContext) RollbackProviderSwitch(ctx context.Context) error {
	own.beginLifecycleOperation()
	defer own.endLifecycleOperation()

	own.lifecycleMu.Lock()
	terminated := own.terminated
	switcher := own.ClusterSwitcher
	own.lifecycleMu.Unlock()
	if terminated {
		return errors.New("cluster: service context is terminated")
	}
	if switcher == nil {
		return errors.New("cluster: switcher not initialised")
	}
	if err := switcher.Rollback(ctx); err != nil {
		return err
	}
	own.lifecycleMu.Lock()
	own.providerSwitchActive = false
	own.lifecycleMu.Unlock()
	return nil
}

func beginProviderSwitch(
	ctx context.Context,
	switcher cluster.ProviderSwitcher,
	to cluster.DiscoveryProvider,
) error {
	err := switcher.Begin(ctx, to)
	if err == nil {
		return nil
	}
	return closeRejectedSwitchTarget(ctx, to, err)
}

func closeRejectedSwitchTarget(
	ctx context.Context,
	to cluster.DiscoveryProvider,
	beginErr error,
) error {
	if to == nil {
		return beginErr
	}
	if ctx == nil {
		ctx = context.Background()
	}
	closeDone := make(chan error, 1)
	go func() {
		if closer, ok := to.(cluster.ContextCloser); ok {
			closeDone <- closer.CloseContext(ctx)
			return
		}
		closeDone <- to.Close()
	}()
	select {
	case closeErr := <-closeDone:
		if closeErr != nil {
			return errors.Join(beginErr, fmt.Errorf("cluster: close rejected target provider %s: %w", to.Name(), closeErr))
		}
		return beginErr
	case <-ctx.Done():
		return errors.Join(beginErr, fmt.Errorf("cluster: wait for rejected target provider %s close: %w", to.Name(), ctx.Err()))
	}
}

func providerName(provider cluster.DiscoveryProvider) string {
	if provider == nil {
		return "off"
	}
	return provider.Name()
}

func (own *ServiceContext) clusterMembershipConfig() (string, *cluster.NodeInfo, time.Duration) {
	nodeID := own.clusterNodeID(own.Config.MachineID)
	address := own.RuntimeAddress()
	node := &cluster.NodeInfo{
		ID:                nodeID,
		ServiceName:       own.Service.Name,
		ServiceInstanceID: own.ServiceInstanceID,
		DataCenterID:      int64(own.Config.DataCenterID),
		MachineID:         int64(own.Config.MachineID),
		Address:           address,
		Port:              own.Config.Port,
		GRPCPort:          own.Config.Transport.GRPC.Port,
		Weight:            1,
	}
	if own.stableIdentity != nil {
		node.StableBootID = own.stableIdentity.owner.BootID
		node.StableBootEpoch = own.stableIdentity.owner.Epoch
	}
	interval := own.Config.Cluster.HeartbeatInterval
	if interval == 0 {
		interval = 3 * time.Second
	}
	return nodeID, node, interval
}

func (own *ServiceContext) clusterNodeID(machineID uint) string {
	if own.stableIdentity != nil {
		return identity.InstanceKey(own.Service.Name, own.ServiceInstanceID)
	}
	instanceID := own.ServiceInstanceID
	if instanceID == "" {
		instanceID = "unknown"
	}
	return fmt.Sprintf("%s-%d-%d-%s", own.Service.Name, own.Config.DataCenterID, machineID, instanceID)
}

func (own *ServiceContext) startMembership(
	provider cluster.DiscoveryProvider,
	node *cluster.NodeInfo,
	interval time.Duration,
	grpcServer types.GRPCServerLifecycle,
) (*cluster.MembershipManager, error) {
	registerCtx, cancel := context.WithTimeout(own.registrationParentContext(), own.lifecycleDuration())
	defer cancel()
	registerDone := make(chan struct{})
	if grpcServer != nil {
		go func() {
			select {
			case <-grpcServer.Done():
				cancel()
			case <-registerDone:
			}
		}()
	}
	var registerErr error
	if own.stableIdentity != nil {
		stable := own.stableIdentity
		owned, ok := provider.(cluster.OwnedRegistry)
		if !ok {
			registerErr = errors.New("stable discovery owner capability unsupported")
		} else {
			stable.attempted.Store(true)
			stable.mu.Lock()
			stable.ttl = owned.RegistrationTTL()
			if stable.ttl <= 0 {
				stable.ttl = 10 * time.Second
			}
			stable.mu.Unlock()
			started := time.Now()
			registerErr = owned.AcquireRegistration(registerCtx, node, stable.owner)
			if registerErr == nil {
				registerErr = cluster.VerifyRegistration(registerCtx, provider, node, stable.owner)
			}
			stable.observe(started, registerErr)
		}
	} else if startup := own.legacyMachineID; startup != nil && !startup.published {
		if registerErr = registerCtx.Err(); registerErr == nil {
			registerErr = startup.lease.Publish(registerCtx, node)
		}
		if registerErr == nil {
			registerErr = startup.stopCtx.Err()
		}
		own.settleLegacyMachineID(registerErr == nil)
	} else {
		registerErr = provider.Register(registerCtx, node)
	}
	if registerErr != nil {
		close(registerDone)
		return nil, fmt.Errorf("register node %s: %w", node.ID, registerErr)
	}
	close(registerDone)
	if grpcServer != nil {
		select {
		case <-grpcServer.Done():
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
			var cleanupErr error
			if own.stableIdentity != nil {
				cleanupErr = provider.(cluster.OwnedRegistry).ReleaseRegistration(cleanupCtx, node, own.stableIdentity.owner)
			} else if startup := own.legacyMachineID; startup != nil && startup.published && startup.lease.AppliesTo(provider, node.ID) {
				cleanupErr = startup.lease.Release(cleanupCtx)
			} else {
				cleanupErr = provider.Deregister(cleanupCtx, node.ID)
			}
			cleanupCancel()
			serveErr := grpcServer.Err()
			if serveErr == nil {
				serveErr = errors.New("grpc server stopped during discovery registration")
			}
			if cleanupErr != nil && !errors.Is(cleanupErr, cluster.ErrNodeNotFound) {
				return nil, errors.Join(serveErr, fmt.Errorf("revoke node %s: %w", node.ID, cleanupErr))
			}
			return nil, serveErr
		default:
		}
	}
	options := []cluster.MembershipOption{}
	if stable := own.stableIdentity; stable != nil {
		options = append(options, cluster.WithOwnedRegistration(node, stable.owner, stable.verify, func(start time.Time, err error) {
			stable.observe(start, err)
			if errors.Is(err, cluster.ErrRegistrationFenced) || errors.Is(err, cluster.ErrRegistrationAuthorityMissing) || errors.Is(err, identity.ErrOwnerConflict) || errors.Is(err, identity.ErrAuthorityMissing) || errors.Is(err, identity.ErrAuthorityInvalid) || errors.Is(err, identity.ErrBindingConflict) {
				own.setRuntimeError(err)
				go own.SetRunState(false)
			}
		}))
	} else if startup := own.legacyMachineID; startup != nil && startup.published && startup.lease.AppliesTo(provider, node.ID) {
		options = append(options, cluster.WithLegacyRedisMembership(startup.lease))
	}
	membership := cluster.NewMembershipManager(provider, node.ID, interval, options...)
	membership.Start(context.Background())
	return membership, nil
}

func (own *ServiceContext) cleanupFailedRegistration(
	provider cluster.DiscoveryProvider,
	nodeID string,
	registerErr error,
) error {
	var registrationErr *cluster.RegistrationError
	if errors.As(registerErr, &registrationErr) && registrationErr.Compensated {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), own.lifecycleDuration())
	defer cancel()
	err := provider.Deregister(cleanupCtx, nodeID)
	if registrationErr != nil {
		if err == nil || errors.Is(err, cluster.ErrNodeNotFound) {
			return nil
		}
		return errors.Join(
			fmt.Errorf("cluster registration compensation was not confirmed: %w", registerErr),
			fmt.Errorf("cleanup failed cluster registration for node %s using provider %s: %w",
				nodeID, provider.Name(), err),
		)
	}
	if err == nil || errors.Is(err, cluster.ErrNodeNotFound) {
		return nil
	}
	return fmt.Errorf("cleanup failed cluster registration for node %s using provider %s: %w",
		nodeID, provider.Name(), err)
}

func (own *ServiceContext) localFallback() cluster.DiscoveryProvider {
	if own.localFallbackProvider != nil {
		return own.localFallbackProvider
	}
	return processLocalRegistry
}

func buildRuntimeAggregator(sc *ServiceContext) *runtime.Aggregator {
	if sc == nil || sc.Config == nil {
		return nil
	}
	cfg := sc.Config.RuntimeObservability
	mode := runtime.NormalizeMode(cfg.Mode)
	var querier runtime.PromQuerier
	if mode == "prometheus" && strings.TrimSpace(cfg.QueryURL) != "" {
		querier = runtime.NewPromClient(cfg.QueryURL, cfg.QueryTimeout)
	}
	agg := runtime.NewAggregator(
		runtime.ProviderClusterView{Provider: sc.ClusterProvider},
		querier,
		runtime.Config{
			Mode:                 mode,
			CacheTTL:             cfg.CacheTTL,
			MaxConcurrentQueries: cfg.MaxConcurrentQueries,
		},
	)
	agg.SetSubscriptions(runtime.GlobalSubscriptionIndex)
	return agg
}

// makeCrossNodeSender creates a cross-node sender that routes through
// the configured TransportSelector when available.
func (own *ServiceContext) makeCrossNodeSender() cluster.CrossNodeSender {
	return func(ctx context.Context, target *cluster.NodeInfo, data []byte, path string) ([]byte, error) {
		payload := &types.PayLoad{
			TargetAddress: target.Address,
			TargetPort:    target.Port,
			TargetPath:    path,
			TargetService: target.ServiceName,
			Data:          data,
			Instance:      json.RawMessage(data),
			HttpMethod:    "POST",
			Auth:          true,
			SourceService: own.Service.Name,
		}
		endpoints := serviceTransportEndpoints(target.Address, target.Port, target.GRPCPort)
		attempts := own.Config.Transport.MaxRetries
		if attempts <= 0 {
			attempts = 1
		}
		preflightCtx, cancel := withBoundedPreflightContext(ctx, 3*time.Second)
		selection, err := transport.SelectWithRetry(
			preflightCtx, own.TransportSelector, payload, endpoints,
			attempts, own.Config.Transport.RetryDelay,
		)
		cancel()
		if err != nil {
			return nil, err
		}
		return transport.SendSelection(ctx, own.TransportSelector, selection, payload)
	}
}

func withBoundedPreflightContext(ctx context.Context, maxWait time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), maxWait)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= maxWait {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, maxWait)
}

func initCluster(sc *ServiceContext) error {
	provider, err := cluster.BuildProvider(&sc.Config.Cluster, processLocalRegistry)
	if err != nil {
		return err
	}
	if sc.stableIdentity != nil && sc.Config.Cluster.Mode != "off" && providerName(provider) != sc.Config.Cluster.Provider {
		if provider != nil && provider != processLocalRegistry {
			_ = provider.Close()
		}
		return errors.New("stable discovery cannot fall back to another provider")
	}
	sc.ClusterProvider = provider
	sc.ownsClusterProvider = provider != nil && provider != processLocalRegistry
	if provider != nil {
		sc.ClusterSwitcher = cluster.NewClusterSwitcher(provider, sc.Service.Name)
	} else {
		sc.ClusterSwitcher = nil
	}
	return nil
}

func newServiceInstanceID(serviceName string) string {
	id, err := uuid.NewV4()
	if err != nil {
		return fmt.Sprintf("%s-%d", serviceName, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", serviceName, id.String())
}

// eventInstanceSubscriberID 按公布端点生成稳定的副本消费组，不使用重启即变的 ServiceInstanceID。
func (own *ServiceContext) eventInstanceSubscriberID() string {
	if own == nil || own.Service == nil || own.Config == nil {
		return ""
	}
	return fmt.Sprintf("%s@%s:%d:%d", own.Service.Name, own.RuntimeAddress(), own.Config.Port, own.Config.Transport.GRPC.Port)
}

// claimMachineID registers this service before Snowflake initialisation.
// AutoMachineID uses the configured provider; fixed mode preserves the
// process-local expansion behaviour used by existing single-process examples.
func claimMachineID(sc *ServiceContext, con *config.ServerConfig) (int64, error) {
	if con.Cluster.Claim.AutoMachineID {
		return claimAutoMachineID(sc, con)
	}
	return claimProcessLocalMachineID(sc, con)
}

func claimAutoMachineID(sc *ServiceContext, con *config.ServerConfig) (int64, error) {
	ctx := context.Background()
	dc := int64(con.DataCenterID)
	maxMachineID := int64(con.Cluster.Claim.MachineIDMax)
	if maxMachineID <= 0 {
		maxMachineID = 31
	}
	provider := sc.ClusterProvider
	if provider == nil {
		provider = processLocalRegistry
	}
	if redisProvider, ok := provider.(*cluster.RedisProvider); ok {
		return sc.reserveRedisMachineID(redisProvider, maxMachineID)
	}
	var lastErr error
	for attempt := int64(0); attempt <= maxMachineID; attempt++ {
		machine, err := cluster.AllocateMachineID(ctx, provider, sc.Service.Name, dc, maxMachineID)
		if err != nil {
			return int64(con.MachineID), err
		}
		node := sc.clusterNodeInfo(uint(machine))
		if err := provider.Register(ctx, node); err != nil {
			if errors.Is(err, cluster.ErrSlotConflict) {
				lastErr = err
				continue
			}
			return int64(con.MachineID), err
		}
		logx.Infow("cluster_auto_machine_id_claimed",
			logx.Field("service", sc.Service.Name),
			logx.Field("service_instance_id", sc.ServiceInstanceID),
			logx.Field("datacenter_id", dc),
			logx.Field("machine_id", machine),
			logx.Field("provider", provider.Name()),
		)
		return machine, nil
	}
	if lastErr != nil {
		return int64(con.MachineID), lastErr
	}
	return int64(con.MachineID), fmt.Errorf("cluster: all MachineID slots are full for DataCenterID=%d", dc)
}

func claimProcessLocalMachineID(sc *ServiceContext, con *config.ServerConfig) (int64, error) {
	ctx := context.Background()
	dc := int64(con.DataCenterID)
	machine := int64(con.MachineID)
	node := sc.clusterNodeInfo(uint(machine))

	err := processLocalRegistry.Register(ctx, node)
	if err == nil {
		return machine, nil
	}

	// Slot conflict — auto-allocate.
	maxMachineID := int64(1023)
	if con.Cluster.Claim.MachineIDMax > 0 {
		maxMachineID = int64(con.Cluster.Claim.MachineIDMax)
	}
	newMachine := processLocalRegistry.AllocateMachineID(sc.Service.Name, dc, maxMachineID)
	if newMachine < 0 {
		return machine, fmt.Errorf("cluster: all MachineID slots are full for DataCenterID=%d", dc)
	}
	node.ID = sc.clusterNodeID(uint(newMachine))
	node.MachineID = newMachine
	if regErr := processLocalRegistry.Register(ctx, node); regErr != nil {
		return machine, regErr
	}
	logx.Infof("cluster: auto-allocated MachineID=%d for %s (was %d)", newMachine, sc.Service.Name, machine)
	return newMachine, nil
}

func (own *ServiceContext) clusterNodeInfo(machineID uint) *cluster.NodeInfo {
	address := own.RuntimeAddress()
	return &cluster.NodeInfo{
		ID:                own.clusterNodeID(machineID),
		ServiceName:       own.Service.Name,
		ServiceInstanceID: own.ServiceInstanceID,
		DataCenterID:      int64(own.Config.DataCenterID),
		MachineID:         int64(machineID),
		Address:           address,
		Port:              own.Config.Port,
		GRPCPort:          own.Config.Transport.GRPC.Port,
		Weight:            1,
	}
}
