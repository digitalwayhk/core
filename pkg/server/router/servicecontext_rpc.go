// 本文件实现 ServiceContext 跨服务与跨节点内部请求路由派发。
package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/server/cluster"
	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/digitalwayhk/core/pkg/server/transport"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// HandleInternalPayload 是 gRPC 服务端调用业务路由的入口。
func (own *ServiceContext) HandleInternalPayload(ctx context.Context, payload *types.PayLoad) ([]byte, error) {
	own.TransportStats.RecordInboundGRPC()
	if payload != nil && (own.Service == nil || payload.TargetService != own.Service.Name) {
		return nil, fmt.Errorf("%w: inbound target does not match listener service", ErrTargetServiceUnavailable)
	}
	// 可信业务服务身份不授予ServerManage权限，WS仅放行两个精确中继路径。
	if payload != nil && (payload.TargetPath == "/api/servermanage" || strings.HasPrefix(payload.TargetPath, "/api/servermanage/")) && !isWebSocketRelayPath(payload.TargetPath) {
		return nil, types.ErrInternalCallerForbidden
	}
	if handled, data, err := own.handleInternalMenuSnapshot(ctx, payload); handled {
		return data, err
	}
	if handled, data, err := own.handleOwnedWebSocketRelay(ctx, payload); handled {
		return data, err
	}
	// 入站路径不记录 call-edge；调用边仅在 CallService 出站记录。
	data, _, err := own.invokePayload(ctx, payload)
	return data, err
}

func (own *ServiceContext) CallTargetService(traceid string, router types.IRouter, info *types.TargetInfo, callback ...func(res types.IResponse)) (types.IResponse, error) {
	payload := GetPayLoad(traceid, own.Service.Name, "", "", "", router)
	if info != nil {
		if info.TargetAddress == "" || info.TargetPort == 0 {
			return nil, errors.New("目标地址或端口错误")
		}
		payload.TargetAddress = info.TargetAddress
		payload.TargetPort = info.TargetPort
		if info.TargetService != "" {
			payload.TargetService = info.TargetService
		}
		if info.TargetPath != "" {
			payload.TargetPath = info.TargetPath
		}
		if info.TargetToken != "" {
			payload.Token = info.TargetToken
		}
	}
	return own.CallService(payload, callback...)
}

// CallTargetNode 绕过 ServiceResolver，将请求发送到已由 ClusterProvider 确定的单个节点。
//
// 该入口用于必须逐副本校验的框架流程；普通跨服务调用仍应使用
// CallTargetService，由 ServiceResolver 选择健康副本。
func (own *ServiceContext) CallTargetNode(ctx context.Context, traceid string, api types.IRouter, info *types.TargetInfo) (types.IResponse, error) {
	if own == nil || own.Service == nil || api == nil || info == nil ||
		info.TargetService == "" || info.TargetAddress == "" || (info.TargetPort == 0 && info.TargetGRPCPort == 0) {
		return nil, errors.New("目标节点地址或端口错误")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload := GetPayLoad(traceid, own.Service.Name, "", "", "", api)
	payload.TargetService = info.TargetService
	payload.TargetAddress = info.TargetAddress
	payload.TargetPort = info.TargetPort
	if info.TargetPath != "" {
		payload.TargetPath = info.TargetPath
	}
	if info.TargetToken != "" {
		payload.Token = info.TargetToken
	}
	endpoints := serviceTransportEndpoints(info.TargetAddress, info.TargetPort, info.TargetGRPCPort)
	ctx = types.ContextWithTrustedInternalCaller(ctx, own.Service.Name)
	start := time.Now()
	values, protocol, err := own.sendPayload(ctx, payload, endpoints)
	own.recordServiceCall(payload, protocol, err, time.Since(start))
	if err != nil {
		return nil, err
	}
	response := &Response{}
	if err := unmarshalResponseBytes(values, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (own *ServiceContext) CallServiceUseApi(api types.IRouter) (types.IResponse, error) {
	return own.CallService(own.serviceAPIPayload(api))
}

// CallServiceUseApiWithPreSendReselect opts a read route into at most one
// alternate endpoint from the same discovery snapshot after a failed transport
// preflight. The caller's context covers both selections and the single send.
// Once sending begins, every outcome is final for this call.
func (own *ServiceContext) CallServiceUseApiWithPreSendReselect(ctx context.Context, api types.IRouter) (types.IResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload := own.serviceAPIPayload(api)
	ctx = types.ContextWithTrustedInternalCaller(ctx, own.Service.Name)
	return own.callServiceSync(ctx, payload, &servicePreSendAlternate{})
}

var (
	processTracePrefix = initProcessTracePrefix()
	processTraceSeq    atomic.Uint64
)

func initProcessTracePrefix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "tr-" + hex.EncodeToString(b[:]) + "-"
	}
	return "tr-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-"
}

func nextServiceTraceID() string {
	seq := processTraceSeq.Add(1)
	var buf [48]byte
	n := copy(buf[:], processTracePrefix)
	return string(strconv.AppendUint(buf[:n], seq, 36))
}

func (own *ServiceContext) serviceAPIPayload(api types.IRouter) *types.PayLoad {
	info := api.RouterInfo()
	return &types.PayLoad{
		TraceID:       nextServiceTraceID(),
		SourceService: own.Service.Name,
		SourcePath:    "",
		TargetService: info.GetServiceName(),
		TargetPath:    info.GetPath(),
		UserId:        "",
		UserName:      "",
		ClientIP:      utils.GetLocalIP(),
		Auth:          false,
		Instance:      api,
		HttpMethod:    info.GetMethod(),
	}
}

func (own *ServiceContext) CallService(payload *types.PayLoad, callback ...func(res types.IResponse)) (types.IResponse, error) {
	return own.callService(payload, callback...)
}

// CallServiceWithKey 使用稳定业务 key 选择目标服务实例；空 key 会失败。
func (own *ServiceContext) CallServiceWithKey(payload *types.PayLoad, hashKey string, callback ...func(res types.IResponse)) (types.IResponse, error) {
	hashKey = strings.TrimSpace(hashKey)
	if hashKey == "" {
		return nil, fmt.Errorf("%w: service hash key is empty", ErrTargetServiceUnavailable)
	}
	if payload == nil {
		return nil, fmt.Errorf("%w: payload is required", ErrTargetServiceUnavailable)
	}
	keyedPayload := *payload
	keyedPayload.ServiceHashKey = hashKey
	return own.callService(&keyedPayload, callback...)
}

// OwnsServiceKey 报告当前实例是否为目标服务稳定 key 的 consistent-hash owner。
// 服务内 market/task owner gate 与跨服务 CallServiceWithKey 必须使用同一 key。
func (own *ServiceContext) OwnsServiceKey(ctx context.Context, serviceName, hashKey string) (bool, error) {
	if own == nil || strings.TrimSpace(own.ServiceInstanceID) == "" {
		return false, fmt.Errorf("%w: service ownership resolver is unavailable", ErrTargetServiceUnavailable)
	}
	resolver, active := own.getServiceResolver()
	if !active || resolver == nil {
		return false, fmt.Errorf("%w: service ownership resolver is unavailable", ErrTargetServiceUnavailable)
	}
	resolved, err := resolver.ResolveWithKey(ctx, serviceName, hashKey)
	if err != nil {
		return false, err
	}
	if resolved == nil || strings.TrimSpace(resolved.ServiceInstanceID) == "" {
		return false, fmt.Errorf("%w: keyed owner instance is unavailable", ErrTargetServiceUnavailable)
	}
	return resolved.ServiceInstanceID == own.ServiceInstanceID, nil
}

func (own *ServiceContext) callService(payload *types.PayLoad, callback ...func(res types.IResponse)) (types.IResponse, error) {
	ctx := context.Background()
	if payload != nil && own != nil && own.Service != nil {
		payload.SourceService = own.Service.Name
		ctx = types.ContextWithTrustedInternalCaller(ctx, own.Service.Name)
	}
	if callback != nil {
		res := &Response{}
		ch := make(chan types.IResponse)
		go func(own *ServiceContext, errcallback ...func(res types.IResponse)) {
			start := time.Now()
			values, protocol, err := own.invokePayload(ctx, payload)
			own.recordServiceCall(payload, protocol, err, time.Since(start))
			if err != nil {
				for _, ecb := range errcallback {
					res.err = err
					ecb(res)
				}
				ch <- res
				return
			}
			_ = unmarshalResponseBytes(values, res)
			ch <- res
		}(own, callback[1:]...)
		result := <-ch
		if result != nil {
			callback[0](result)
		}
		return result, nil
	}
	return own.callServiceSync(ctx, payload, nil)
}

func (own *ServiceContext) callServiceSync(ctx context.Context, payload *types.PayLoad, alternate *servicePreSendAlternate) (types.IResponse, error) {
	res := &Response{}
	start := time.Now()
	values, protocol, err := own.invokePayloadWithAlternate(ctx, payload, alternate)
	own.recordServiceCall(payload, protocol, err, time.Since(start))
	if err != nil {
		logx.Errorw("service_call_failed",
			logx.Field("service", own.Service.Name),
			logx.Field("target_service", payload.TargetService),
			logx.Field("target_route", payload.TargetPath),
			logx.Field("trace_id", payload.TraceID),
			logx.Field("error", err),
		)
		return nil, err
	}
	err = unmarshalResponseBytes(values, res)
	if err != nil {
		logx.Errorw("service_response_decode_failed",
			logx.Field("service", own.Service.Name),
			logx.Field("target_service", payload.TargetService),
			logx.Field("target_route", payload.TargetPath),
			logx.Field("trace_id", payload.TraceID),
			logx.Field("response_bytes", len(values)),
			logx.Field("error", err),
		)
		return nil, err
	}
	return res, nil
}

func (own *ServiceContext) recordServiceCall(payload *types.PayLoad, protocol string, err error, d time.Duration) {
	if payload == nil {
		return
	}
	src := ""
	if own != nil && own.Service != nil {
		src = own.Service.Name
	}
	result := observability.ResultSuccess
	if err != nil {
		result = observability.ClassifyError(err)
	}
	observability.RecordCall(observability.CallLabels{
		SourceService: src,
		TargetService: payload.TargetService,
		TargetRoute:   payload.TargetPath,
		Protocol:      protocol,
		ResultClass:   result,
	}, d)
}

func (own *ServiceContext) invokePayload(ctx context.Context, payload *types.PayLoad) ([]byte, string, error) {
	return own.invokePayloadWithAlternate(ctx, payload, nil)
}

func (own *ServiceContext) invokePayloadWithAlternate(ctx context.Context, payload *types.PayLoad, alternate *servicePreSendAlternate) ([]byte, string, error) {
	if payload == nil || payload.TargetService == "" || payload.TargetPath == "" {
		return nil, "unknown", fmt.Errorf("%w: target service and path are required", ErrTargetServiceUnavailable)
	}
	own.lifecycleMu.RLock()
	resolver, terminated := own.ServiceResolver, own.terminated
	own.lifecycleMu.RUnlock()
	if terminated {
		return nil, "unknown", ErrTargetServiceUnavailable
	}
	if payload.TargetInstanceID != "" && resolver == nil {
		return nil, "unknown", ErrTargetServiceUnavailable
	}
	// 普通调用保留历史同进程快路径。Keyed 调用必须先按完整集群成员解析；
	// 否则偶然消费事件的副本会永远调用自己，与使用同一 consistent-hash key
	// 的远程调用方产生不同的 owner。
	if payload.ServiceHashKey == "" && payload.TargetInstanceID == "" {
		if local := GetContext(payload.TargetService); local != nil {
			data, err := own.dispatchLocal(ctx, payload, local)
			return data, "local", err
		}
	}
	var endpoints transport.TransportEndpoints
	if resolver != nil {
		var resolved *ResolvedService
		var err error
		if payload.TargetInstanceID != "" {
			resolved, err = resolver.ResolveInstance(ctx, payload.TargetService, payload.TargetInstanceID)
		} else if payload.ServiceHashKey != "" {
			resolved, err = resolver.ResolveWithKey(ctx, payload.TargetService, payload.ServiceHashKey)
		} else {
			resolved, err = resolver.resolve(ctx, payload.TargetService, "", alternate)
		}
		if err != nil {
			return nil, "grpc", err
		}
		if payload.ServiceHashKey != "" || payload.TargetInstanceID != "" {
			if local := GetContext(payload.TargetService); local != nil &&
				resolved != nil && resolved.ServiceInstanceID != "" &&
				resolved.ServiceInstanceID == local.ServiceInstanceID {
				data, err := own.dispatchLocal(ctx, payload, local)
				return data, "local", err
			}
		}
		payload.TargetAddress = resolved.Info.TargetAddress
		payload.TargetPort = resolved.Info.TargetPort
		endpoints = resolved.Endpoints
	} else if payload.TargetAddress != "" {
		// 直接指定地址的旧调用只具备 HTTP 端点；gRPC 端点必须来自服务发现。
		endpoints = serviceTransportEndpoints(payload.TargetAddress, payload.TargetPort, 0)
	} else {
		return nil, "grpc", fmt.Errorf("%w: resolver is unavailable", ErrTargetServiceUnavailable)
	}
	return own.sendPayloadWithAlternate(ctx, payload, endpoints, alternate)
}

func (own *ServiceContext) dispatchLocal(ctx context.Context, payload *types.PayLoad, target *ServiceContext) ([]byte, error) {
	start := time.Now()
	resultClass := observability.ResultSuccess
	defer func() {
		observability.RecordInboundRequest(
			payload.TargetService,
			payload.TargetPath,
			"local",
			resultClass,
			time.Since(start),
		)
	}()
	if target == nil || target.Router == nil {
		resultClass = observability.ResultUnavailable
		return nil, fmt.Errorf("%w: service=%s", ErrTargetServiceUnavailable, payload.TargetService)
	}
	info := target.Router.GetRouter(payload.TargetPath)
	if info == nil {
		resultClass = observability.ResultUnavailable
		return nil, fmt.Errorf("%w: route=%s", ErrTargetServiceUnavailable, payload.TargetPath)
	}
	req := ToRequest(payload)
	if req == nil {
		resultClass = observability.ResultServerError
		return nil, fmt.Errorf("%w: request context for %s", ErrTargetServiceUnavailable, payload.TargetService)
	}
	if caller, trusted := types.TrustedInternalCallerFromContext(ctx); trusted {
		req = requestWithTrustedInternalCaller(req, caller)
	}
	if err := info.AuthorizeInternalCaller(req); err != nil {
		resultClass = observability.ClassifyError(err)
		return nil, err
	}
	// 内部分发不经过 Exec；在解析结构化载荷前直接检查目标服务准入。
	if info.GetPath() != "/api/health" && info.GetPath() != "/api/ready" {
		if err := target.CheckServiceAdmission(); err != nil {
			resultClass = observability.ResultUnavailable
			return nil, types.NewPublicError(types.ErrorKindUnavailable, types.PublicCodeUnavailable, "service unavailable", err)
		}
	}
	api, err := info.ParseNew(payload.Instance)
	if err != nil {
		resultClass = observability.ClassifyError(err)
		return nil, err
	}
	response := info.ExecDo(api, req)
	if response != nil && !response.GetSuccess() {
		resultClass = observability.ClassifyError(response.GetError())
	}
	return corejson.Marshal(response)
}

// sendPayload 在发送前完成协议选择和健康预检。MaxRetries 只作用于预检；
// 一旦 Transport.Send 开始，无论结果是否确定，都不会重试或切换协议。
func (own *ServiceContext) sendPayload(ctx context.Context, payload *types.PayLoad, endpoints transport.TransportEndpoints) ([]byte, string, error) {
	return own.sendPayloadWithAlternate(ctx, payload, endpoints, nil)
}

func (own *ServiceContext) sendPayloadWithAlternate(ctx context.Context, payload *types.PayLoad, endpoints transport.TransportEndpoints, alternate *servicePreSendAlternate) ([]byte, string, error) {
	if own.TransportSelector != nil {
		maxRetries := own.Config.Transport.MaxRetries
		if maxRetries <= 0 {
			maxRetries = 1
		}
		selection, err := transport.SelectWithRetry(
			ctx, own.TransportSelector, payload, endpoints,
			maxRetries, own.Config.Transport.RetryDelay,
		)
		if errors.Is(err, transport.ErrNoTransport) && ctx.Err() == nil {
			if node := alternate.pick(); node != nil {
				payload.TargetAddress, payload.TargetPort = node.Address, node.Port
				endpoints = serviceTransportEndpoints(node.Address, node.Port, node.GRPCPort)
				selection, err = transport.SelectWithRetry(ctx, own.TransportSelector, payload, endpoints, 1, 0)
			}
		}
		if err != nil {
			return nil, "grpc", err
		}
		protocol := "grpc"
		if selection.Transport != nil {
			protocol = selection.Transport.Name()
		}
		data, err := transport.SendSelection(ctx, own.TransportSelector, selection, payload)
		return data, protocol, err
	}
	// No TransportSelector: one-shot legacy path, no retry.
	data, err := own.Service.CallService(payload)
	return data, "unknown", err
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
			Instance:      stdjson.RawMessage(data),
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
