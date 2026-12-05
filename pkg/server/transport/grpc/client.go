package grpc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeromicro/go-zero/zrpc"
	"golang.org/x/sync/singleflight"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/server/config"
	pb "github.com/digitalwayhk/core/pkg/server/transport/grpc/proto"
	coretypes "github.com/digitalwayhk/core/pkg/server/types"
)

const (
	defaultMessageSize    = 4 * 1024 * 1024
	defaultRPCTimeout     = 2 * time.Second
	defaultHealthCacheTTL = 2 * time.Second
	maxClientPoolSize     = 64
)

var (
	errTransportStopped = errors.New("grpc transport: stopped")
	errEmptyEndpoint    = errors.New("grpc transport: empty endpoint")
)

type zrpcClientFactory func(zrpc.RpcClientConf, ...zrpc.ClientOption) (zrpc.Client, error)

// GRPCTransport implements transport.Transport using go-zero zrpc clients.
type GRPCTransport struct {
	config config.GRPCTransportConfig
	pool   sync.Map // clientPoolKey -> zrpc.Client
	init   singleflight.Group

	lifecycleMu sync.RWMutex
	stopped     bool

	rpcTimeout     time.Duration
	poolSize       int
	healthCacheTTL time.Duration
	rr             atomic.Uint64
	healthCache    sync.Map // healthCacheKey -> int64 (UnixNano expiry)

	newClient zrpcClientFactory
}

type clientPoolKey struct {
	endpoint   string
	serverName string
	slot       int
}

type healthCacheKey struct {
	endpoint   string
	serverName string
}

func resolveGRPCRPCTimeout(configured time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	if raw := strings.TrimSpace(os.Getenv("CORE_GRPC_CLIENT_TIMEOUT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultRPCTimeout
}

func resolveGRPCClientPoolSize(configured int) int {
	size := configured
	if size <= 0 {
		if raw := strings.TrimSpace(os.Getenv("CORE_GRPC_CLIENT_POOL_SIZE")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				size = parsed
			}
		}
	}
	if size < 1 {
		return 1
	}
	if size > maxClientPoolSize {
		return maxClientPoolSize
	}
	return size
}

func resolveGRPCHealthCacheTTL(configured time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	if raw := strings.TrimSpace(os.Getenv("CORE_GRPC_HEALTH_CACHE_TTL_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil {
			if ms <= 0 {
				return 0
			}
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultHealthCacheTTL
}

// New returns a gRPC transport configured with the framework transport contract.
func New(cfg config.GRPCTransportConfig) *GRPCTransport {
	if cfg.MaxRecvMsgSize <= 0 {
		cfg.MaxRecvMsgSize = defaultMessageSize
	}
	if cfg.MaxSendMsgSize <= 0 {
		cfg.MaxSendMsgSize = defaultMessageSize
	}
	return &GRPCTransport{
		config:         cfg,
		rpcTimeout:     resolveGRPCRPCTimeout(cfg.RPCTimeout),
		poolSize:       resolveGRPCClientPoolSize(cfg.ClientPoolSize),
		healthCacheTTL: resolveGRPCHealthCacheTTL(cfg.HealthCacheTTL),
		newClient:      zrpc.NewClient,
	}
}

func (g *GRPCTransport) Name() string { return "grpc" }

func (g *GRPCTransport) Start(_ context.Context) error {
	g.lifecycleMu.RLock()
	defer g.lifecycleMu.RUnlock()
	if g.stopped {
		return errTransportStopped
	}
	return nil
}

// Stop closes every cached zrpc connection and permanently stops this transport.
func (g *GRPCTransport) Stop(_ context.Context) error {
	g.lifecycleMu.Lock()
	defer g.lifecycleMu.Unlock()
	if g.stopped {
		return nil
	}
	g.stopped = true
	var firstErr error
	g.healthCache.Range(func(key, _ any) bool {
		g.healthCache.Delete(key)
		return true
	})
	g.pool.Range(func(key, value any) bool {
		g.pool.Delete(key)
		if client, ok := value.(zrpc.Client); ok && client.Conn() != nil {
			if err := client.Conn().Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return true
	})
	return firstErr
}

// PooledConns returns the number of cached zrpc clients.
func (g *GRPCTransport) PooledConns() int {
	count := 0
	g.pool.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

func (g *GRPCTransport) Supports(_ context.Context, _ *coretypes.PayLoad, target string) bool {
	return target != "" && !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://")
}

func (g *GRPCTransport) callTimeoutOption(ctx context.Context) googlegrpc.CallOption {
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			remaining = time.Nanosecond
		}
		return zrpc.WithCallTimeout(remaining)
	}
	return zrpc.WithCallTimeout(g.rpcTimeout)
}

func (g *GRPCTransport) isStopped() bool {
	g.lifecycleMu.RLock()
	stopped := g.stopped
	g.lifecycleMu.RUnlock()
	return stopped
}

func (g *GRPCTransport) touchHealthCache(target, serverName string) {
	if g.healthCacheTTL <= 0 || g.isStopped() {
		return
	}
	key := healthCacheKey{endpoint: target, serverName: serverName}
	g.healthCache.Store(key, time.Now().Add(g.healthCacheTTL).UnixNano())
}

func (g *GRPCTransport) invalidateHealthCache(target, serverName string) {
	g.healthCache.Delete(healthCacheKey{endpoint: target, serverName: serverName})
}

func (g *GRPCTransport) Send(ctx context.Context, payload *coretypes.PayLoad, target string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	serverName, err := g.serverName(payload)
	if err != nil {
		return nil, err
	}
	slot := 0
	if g.poolSize > 1 {
		slot = int((g.rr.Add(1) - 1) % uint64(g.poolSize))
	}
	client, err := g.getClientSlot(target, serverName, slot)
	if err != nil {
		g.invalidateHealthCache(target, serverName)
		return nil, err
	}
	request, err := payloadToPB(payload)
	if err != nil {
		return nil, err
	}
	resp, err := pb.NewCoreTransportClient(client.Conn()).Call(ctx, request, g.callTimeoutOption(ctx))
	if err != nil {
		if !errors.Is(err, context.Canceled) && status.Code(err) != codes.Canceled {
			g.invalidateHealthCache(target, serverName)
		}
		return nil, err
	}
	if resp.Error != "" {
		g.invalidateHealthCache(target, serverName)
		return nil, status.Error(codes.Internal, "internal server error")
	}
	g.touchHealthCache(target, serverName)
	return resp.Data, nil
}

// Health uses the standard gRPC health protocol and only accepts SERVING.
func (g *GRPCTransport) Health(ctx context.Context, target string) error {
	serverName, err := g.serverName(nil)
	if err != nil {
		return err
	}
	return g.health(ctx, target, serverName)
}

// HealthPayload verifies the target using the service identity carried by the
// payload when Security.ServerName is configured as {service}.
func (g *GRPCTransport) HealthPayload(ctx context.Context, payload *coretypes.PayLoad, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(target) == "" {
		return errEmptyEndpoint
	}
	serverName, err := g.serverName(payload)
	if err != nil {
		return err
	}
	if g.isStopped() {
		return errTransportStopped
	}
	if g.healthCacheTTL > 0 {
		key := healthCacheKey{endpoint: target, serverName: serverName}
		if cachedUntil, ok := g.healthCache.Load(key); ok {
			if expiry, valid := cachedUntil.(int64); valid && time.Now().UnixNano() < expiry {
				return nil
			}
			g.healthCache.Delete(key)
		}
	}
	if err := g.health(ctx, target, serverName); err != nil {
		g.invalidateHealthCache(target, serverName)
		return err
	}
	g.touchHealthCache(target, serverName)
	return nil
}

func (g *GRPCTransport) health(ctx context.Context, target, serverName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	client, err := g.getClientSlot(target, serverName, 0)
	if err != nil {
		return err
	}
	healthCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
		healthCtx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}
	resp, err := grpc_health_v1.NewHealthClient(client.Conn()).Check(healthCtx, &grpc_health_v1.HealthCheckRequest{}, g.callTimeoutOption(healthCtx))
	if err != nil {
		return err
	}
	if resp.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("grpc: target %s health status is %s", target, resp.Status)
	}
	return nil
}

func (g *GRPCTransport) getClient(endpoint string, serverNames ...string) (zrpc.Client, error) {
	serverName := ""
	if len(serverNames) > 0 {
		serverName = serverNames[0]
	}
	return g.getClientSlot(endpoint, serverName, 0)
}

func (g *GRPCTransport) getClientSlot(endpoint, serverName string, slot int) (zrpc.Client, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errEmptyEndpoint
	}
	g.lifecycleMu.RLock()
	defer g.lifecycleMu.RUnlock()
	if g.stopped {
		return nil, errTransportStopped
	}
	key := clientPoolKey{endpoint: endpoint, serverName: serverName, slot: slot}
	if cached, ok := g.pool.Load(key); ok {
		return cached.(zrpc.Client), nil
	}
	result := <-g.initializeClientSlot(endpoint, serverName, slot)
	if result.Err != nil {
		return nil, result.Err
	}
	return result.Val.(zrpc.Client), nil
}

func (g *GRPCTransport) initializeClient(endpoint string, serverNames ...string) <-chan singleflight.Result {
	serverName := ""
	if len(serverNames) > 0 {
		serverName = serverNames[0]
	}
	return g.initializeClientSlot(endpoint, serverName, 0)
}

func (g *GRPCTransport) initializeClientSlot(endpoint, serverName string, slot int) <-chan singleflight.Result {
	key := clientPoolKey{endpoint: endpoint, serverName: serverName, slot: slot}
	flightKey := key.endpoint + "\x00" + key.serverName + "\x00" + strconv.Itoa(slot)
	return g.init.DoChan(flightKey, func() (any, error) {
		if cached, ok := g.pool.Load(key); ok {
			return cached.(zrpc.Client), nil
		}
		options, err := g.clientOptions(key.serverName)
		if err != nil {
			return nil, err
		}
		rpcConf := zrpc.RpcClientConf{
			Endpoints: []string{key.endpoint},
			NonBlock:  true,
			Timeout:   g.rpcTimeout.Milliseconds(),
			Middlewares: zrpc.ClientMiddlewaresConf{
				Trace: true, Duration: true, Prometheus: true, Breaker: true, Timeout: true,
			},
		}
		client, err := g.newClient(rpcConf, options...)
		if err != nil {
			return nil, err
		}
		actual, loaded := g.pool.LoadOrStore(key, client)
		if loaded {
			_ = client.Conn().Close()
			return actual.(zrpc.Client), nil
		}
		return client, nil
	})
}

func (g *GRPCTransport) clientOptions(serverName string) ([]zrpc.ClientOption, error) {
	security := g.config.Security
	security.ServerName = serverName
	options, err := clientSecurityOptions(security)
	if err != nil {
		return nil, err
	}
	return append(options, zrpc.WithDialOption(googlegrpc.WithDefaultCallOptions(
		googlegrpc.MaxCallRecvMsgSize(g.config.MaxRecvMsgSize),
		googlegrpc.MaxCallSendMsgSize(g.config.MaxSendMsgSize),
	))), nil
}

func (g *GRPCTransport) serverName(payload *coretypes.PayLoad) (string, error) {
	serverName := strings.TrimSpace(g.config.Security.ServerName)
	if serverName != config.GRPCServerNameTargetService {
		return serverName, nil
	}
	if payload == nil || strings.TrimSpace(payload.TargetService) == "" {
		return "", errors.New("grpc: target service is required for service identity verification")
	}
	return strings.TrimSpace(payload.TargetService), nil
}

func payloadToPB(p *coretypes.PayLoad) (*pb.PayloadRequest, error) {
	data := p.Data
	if len(data) == 0 && p.Instance != nil {
		var err error
		data, err = corejson.Marshal(p.Instance)
		if err != nil {
			return nil, fmt.Errorf("grpc: encode payload instance: %w", err)
		}
	}
	return &pb.PayloadRequest{
		TraceId:       p.TraceID,
		SourceService: p.SourceService,
		TargetService: p.TargetService,
		SourcePath:    p.SourcePath,
		TargetPath:    p.TargetPath,
		UserId:        p.UserId,
		UserName:      p.UserName,
		ClientIp:      p.ClientIP,
		Auth:          p.Auth,
		Data:          data,
		HttpMethod:    p.HttpMethod,
		Token:         p.Token,
	}, nil
}
