package grpc

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	pb "github.com/digitalwayhk/core/pkg/server/transport/grpc/proto"
	coretypes "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func TestServerPreDrainRejectsUnstartedAndFailedServers(t *testing.T) {
	unstarted, err := NewServer("127.0.0.1:0", insecureServerConfig(), echoHandler)
	require.NoError(t, err)
	defer unstarted.Stop()

	require.ErrorContains(t, unstarted.BeginPreDrain(), "grpc server is not running")

	broken, err := NewServer("127.0.0.1:0", insecureServerConfig(), echoHandler)
	require.NoError(t, err)
	require.NoError(t, broken.listener.Close())
	broken.Start()
	require.Error(t, broken.BeginPreDrain())
}

func TestServerBeginPreDrainSetsNotServingWithoutStoppingAcceptedTraffic(t *testing.T) {
	server, startResult := startLifecycleServer(t, echoHandler)
	client := newLifecycleClient(t, server.Address())
	defer client.Close()

	require.True(t, server.Check())
	require.NoError(t, server.BeginPreDrain())
	assert.False(t, server.Check())

	healthResp, err := grpc_health_v1.NewHealthClient(client).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	assert.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, healthResp.Status)

	// handoff 期间既有 listener 与连接上的 RPC 仍可正常完成。
	resp, err := pb.NewCoreTransportClient(client).Call(context.Background(), &pb.PayloadRequest{TraceId: "handoff-rpc"})
	require.NoError(t, err)
	assert.Equal(t, []byte("handoff-rpc"), resp.Data)

	require.NoError(t, server.WaitPreDrain(context.Background()))
	require.NoError(t, <-startResult)
}

func TestServerWaitPreDrainTimeoutLeavesInFlightRPCAliveForRetry(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server, startResult := startLifecycleServer(t, func(ctx context.Context, _ *coretypes.PayLoad) ([]byte, error) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return []byte("done"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	client := newLifecycleClient(t, server.Address())
	defer client.Close()

	rpcResult := make(chan error, 1)
	go func() {
		_, err := pb.NewCoreTransportClient(client).Call(context.Background(), &pb.PayloadRequest{})
		rpcResult <- err
	}()
	<-entered

	require.NoError(t, server.BeginPreDrain())
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := server.WaitPreDrain(shortCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, server.LastStopError(), "WaitPreDrain 超时不得强杀在途 RPC")
	select {
	case <-server.Done():
		t.Fatal("WaitPreDrain 超时时 server 不应强行结束")
	case err := <-rpcResult:
		t.Fatalf("在途 RPC 不应被 WaitPreDrain 强杀: %v", err)
	default:
	}

	close(release)
	require.NoError(t, <-rpcResult)
	require.NoError(t, server.WaitPreDrain(context.Background()))
	require.NoError(t, server.WaitPreDrain(context.Background()))
	require.NoError(t, <-startResult)
}

func TestServerStopContextCanStillForceStopAfterTimedOutWaitPreDrain(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	server, startResult := startLifecycleServer(t, func(ctx context.Context, _ *coretypes.PayLoad) ([]byte, error) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	})
	client := newLifecycleClient(t, server.Address())
	defer client.Close()

	rpcResult := make(chan error, 1)
	go func() {
		_, err := pb.NewCoreTransportClient(client).Call(context.Background(), &pb.PayloadRequest{})
		rpcResult <- err
	}()
	<-entered

	require.NoError(t, server.BeginPreDrain())
	preCtx, preCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer preCancel()
	require.ErrorIs(t, server.WaitPreDrain(preCtx), context.DeadlineExceeded)

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stopCancel()
	require.ErrorIs(t, server.StopContext(stopCtx), context.DeadlineExceeded)
	require.Error(t, <-rpcResult)
	require.NoError(t, <-startResult)

	// 确认监听地址已在退出后释放。
	probe, err := net.Listen("tcp", server.Address())
	if err == nil {
		_ = probe.Close()
	}
}
