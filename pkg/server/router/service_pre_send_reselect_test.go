package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type depthPreflightTransport struct {
	resolverTestTransport
	checks []string
	check  func(context.Context, string) error
	send   func(context.Context) ([]byte, error)
}

func (*depthPreflightTransport) Name() string { return "grpc" }

func (wire *depthPreflightTransport) Health(ctx context.Context, address string) error {
	wire.checks = append(wire.checks, address)
	return wire.check(ctx, address)
}

func (wire *depthPreflightTransport) Send(ctx context.Context, _ *types.PayLoad, address string) ([]byte, error) {
	wire.targets = append(wire.targets, address)
	return wire.send(ctx)
}

func TestPreSendReselectOnlyBeforeBusinessSend(t *testing.T) {
	for _, test := range []struct {
		name               string
		legacy             bool
		cancelDuringHealth bool
		timeoutDuringSend  bool
		failedHealths      int
		wireData           string
		wireError          error
		wantHealth, sends  int
		wantError          error
	}{
		{name: "healthy normal path", wantHealth: 1, sends: 1},
		{name: "legacy route remains single selection", legacy: true, failedHealths: 1, wantHealth: 1, wantError: transport.ErrNoTransport},
		{name: "stale endpoint reselects another reader", failedHealths: 1, wantHealth: 2, sends: 1},
		{name: "three nodes still try at most two", failedHealths: 2, wantHealth: 2, wantError: transport.ErrNoTransport},
		{name: "same sentinel after send is never replayed", wireError: transport.ErrNoTransport, wantHealth: 1, sends: 1, wantError: transport.ErrNoTransport},
		{name: "business rejection is never replayed", wireData: `{"success":false,"code":41200,"message":"rejected"}`, wantHealth: 1, sends: 1},
		{name: "canceled health never chooses alternate", cancelDuringHealth: true, wantHealth: 1, wantError: context.Canceled},
		{name: "response deadline never chooses alternate", timeoutDuringSend: true, wantHealth: 1, sends: 1, wantError: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
			provider.Start()
			defer provider.Close()
			for j, address := range []string{"first", "second", "third"} {
				require.NoError(t, provider.Register(ctx, &cluster.NodeInfo{
					ID: address, ServiceName: "depth-remote", Address: address, GRPCPort: 8080,
					DataCenterID: 10, MachineID: int64(j + 1),
				}))
			}
			resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
			defer resolver.Close()
			wire := &depthPreflightTransport{}
			wire.check = func(got context.Context, address string) error {
				require.Same(t, ctx, got)
				if test.cancelDuringHealth {
					cancel()
					return errors.New("transport interrupted")
				}
				if len(wire.checks) <= test.failedHealths {
					// Change the resolver cache, as a watcher could during a
					// dial. The alternate must still come from the captured list.
					resolver.mu.Lock()
					resolver.entries["depth-remote"].nodes = []*cluster.NodeInfo{
						{ID: "late", Address: "late", GRPCPort: 8080, Status: cluster.NodeStatusRunning},
					}
					resolver.mu.Unlock()
					return errors.New("failed health")
				}
				return nil
			}
			wire.send = func(context.Context) ([]byte, error) {
				if test.timeoutDuringSend {
					return nil, context.DeadlineExceeded
				}
				if test.wireData != "" {
					return []byte(test.wireData), nil
				}
				return []byte(`{"success":true}`), test.wireError
			}
			service := &ServiceContext{
				Service:         &types.Service{Name: "pricing-test"},
				Config:          config.NewServiceDefaultConfig("pricing-test", 9080),
				ServiceResolver: resolver, TransportSelector: transport.NewDefaultSelector(wire),
			}
			service.Config.Transport.MaxRetries = 1
			payload := &types.PayLoad{TargetService: "depth-remote", TargetPath: "/api/public/getdepth"}
			var alternate *servicePreSendAlternate
			if !test.legacy {
				alternate = &servicePreSendAlternate{}
			}
			data, _, err := service.invokePayloadWithAlternate(ctx, payload, alternate)
			require.ErrorIs(t, err, test.wantError)
			require.Len(t, wire.checks, test.wantHealth)
			require.Len(t, wire.targets, test.sends)
			if test.wantHealth == 2 {
				require.NotEqual(t, wire.checks[0], wire.checks[1])
				require.NotContains(t, wire.checks, "late:8080")
			}
			if test.sends == 1 {
				require.Equal(t, wire.checks[len(wire.checks)-1], wire.targets[0])
			}
			if test.wireData != "" {
				require.JSONEq(t, test.wireData, string(data))
			}
		})
	}
}

func TestPreSendReselectExcludesDuplicatePhysicalEndpoints(t *testing.T) {
	primary := &cluster.NodeInfo{ID: "first", Address: "reader", Port: 8030, GRPCPort: 8080}
	alias := &cluster.NodeInfo{ID: "alias", Address: "reader", Port: 8031, GRPCPort: 8080}
	other := &cluster.NodeInfo{ID: "other", Address: "another", Port: 8030, GRPCPort: 8080}
	snapshot := servicePreSendAlternate{primary: primary, healthy: []*cluster.NodeInfo{primary, alias, other}}
	require.Same(t, other, snapshot.pick())
}

func BenchmarkPreSendReselectHealthyPath(b *testing.B) {
	for _, optIn := range []bool{false, true} {
		name := "default"
		if optIn {
			name = "opt-in"
		}
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			provider := cluster.NewLocalProvider(time.Minute, time.Minute, time.Minute)
			provider.Start()
			defer provider.Close()
			for j, address := range []string{"first", "second", "third"} {
				if err := provider.Register(ctx, &cluster.NodeInfo{
					ID: address, ServiceName: "depth-bench", Address: address, GRPCPort: 8080,
					DataCenterID: 10, MachineID: int64(j + 1),
				}); err != nil {
					b.Fatal(err)
				}
			}
			resolver := NewServiceResolver(provider, func(string) *ServiceContext { return nil })
			defer resolver.Close()
			wire := &depthPreflightTransport{
				check: func(context.Context, string) error { return nil },
				send:  func(context.Context) ([]byte, error) { return nil, nil },
			}
			service := &ServiceContext{
				Service:         &types.Service{Name: "pricing-test"},
				Config:          config.NewServiceDefaultConfig("pricing-test", 9080),
				ServiceResolver: resolver, TransportSelector: transport.NewDefaultSelector(wire),
			}
			payload := &types.PayLoad{TargetService: "depth-bench", TargetPath: "/api/public/getdepth"}
			b.ReportAllocs()
			for b.Loop() {
				wire.checks, wire.targets = wire.checks[:0], wire.targets[:0]
				var alternate *servicePreSendAlternate
				if optIn {
					alternate = &servicePreSendAlternate{}
				}
				if _, _, err := service.invokePayloadWithAlternate(ctx, payload, alternate); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
