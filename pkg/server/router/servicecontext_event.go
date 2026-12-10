// 本文件实现 ServiceContext 事件桥接、Outbox 集成与事件发布订阅。
package router

import (
	"context"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/digitalwayhk/core/pkg/server/runtime"
	"github.com/zeromicro/go-zero/core/logx"
)

// EnableEventBridge wires an in-process event.Stream to the MQManager so that
// event.Envelope values can be published and consumed via the MQ provider.
// It is called automatically during NewServiceContext when MQ.Usage contains
// "event-stream", and is also exposed for use in tests.
func (own *ServiceContext) EnableEventBridge() {
	if own.MQManager == nil {
		return
	}
	if own.EventStream == nil {
		own.EventStream = event.NewStream()
	}
	if own.ServiceEventBridge == nil {
		subscriberID := ""
		if own.Service != nil {
			subscriberID = own.Service.Name
		}
		own.ServiceEventBridge = event.NewServiceEventBridge(own.EventStream, event.ServiceEventBridgeOptions{
			SubscriberID:         subscriberID,
			InstanceSubscriberID: own.eventInstanceSubscriberID(),
		})
	}
	own.EventBridge = event.NewMQBridge(own.EventStream, own.MQManager)
	own.ServiceEventBridge.SetExternalPublisher(own.EventBridge)
}

// NewEventPublisher returns an event.IPublisher scoped to the given MQ subject.
// When an MQBridge is active (MQ mode=on/auto with event-stream usage), events
// are delivered cross-node via the MQ provider.  Otherwise they are dispatched
// in-process via the local Stream.  Returns nil if neither stream nor bridge
// has been initialised (e.g. MQ mode=off and no explicit EnableEventBridge call).
func (own *ServiceContext) NewEventPublisher(subject string) event.IPublisher {
	if own.EventStream == nil && own.EventBridge == nil {
		return nil
	}
	src := ""
	if own.Service != nil {
		src = own.Service.Name
	}
	return event.NewPublisher(own.EventStream, own.EventBridge, subject).WithSourceService(src)
}

// OutboxRuntimeOptions 是服务显式启用的 Outbox 运行时选项。
// KeyConcurrency 零值和 1 保持历史串行行为。
type OutboxRuntimeOptions struct {
	KeyConcurrency int
	// BatchSize 是单次扫描和确认的消息上限；非正值保持底层默认100。
	BatchSize int
}

// UseOutbox 启用当前服务的可靠 Outbox 发布器。事件来源服务名固定为当前 ServiceContext。
func (own *ServiceContext) UseOutbox(store event.OutboxStore) error {
	return own.UseOutboxWithOptions(store, OutboxRuntimeOptions{})
}

// UseOutboxWithOptions 显式启用加性 Outbox 运行时能力。
func (own *ServiceContext) UseOutboxWithOptions(
	store event.OutboxStore,
	options OutboxRuntimeOptions,
) error {
	if own == nil || own.ServiceEventBridge == nil || own.Service == nil {
		return event.ErrServiceEventBridgeClosed
	}
	var admission event.OutboxAdmission
	if own.stableIdentity != nil {
		admission = own
	}
	if err := own.ServiceEventBridge.UseOutbox(event.OutboxOptions{
		Admission:      admission,
		SourceService:  own.Service.Name,
		Store:          store,
		BatchSize:      options.BatchSize,
		KeyConcurrency: options.KeyConcurrency,
		External:       own.ServiceEventBridge.HasExternalPublisher(),
	}); err != nil {
		return err
	}
	if provider := own.ServiceEventBridge.OutboxRuntimeMetricProvider(); provider != nil {
		if err := own.RegisterRuntimeMetricProviders(provider); err != nil {
			logx.Infow("runtime_metric_provider_register_failed",
				logx.Field("service", own.Service.Name),
				logx.Field("component", "outbox"),
				logx.Field("error", err),
			)
		}
	}
	return nil
}

// RequireOrderedReliableByShardKey 声明控制事件需要 ordered-reliable 能力。
// 底层 provider 不支持或未装配外部 MQ 时 fail closed。
func (own *ServiceContext) RequireOrderedReliableByShardKey() error {
	if own == nil || own.ServiceEventBridge == nil {
		return event.ErrServiceEventBridgeClosed
	}
	return own.ServiceEventBridge.RequireOrderedReliableByShardKey()
}

// RequireMessageLifecycle 声明并冻结一个 MQ Subject 的必需消费组、保留与安全回收策略。
// 底层 Provider 无法满足策略时 fail closed。
func (own *ServiceContext) RequireMessageLifecycle(ctx context.Context, policy mq.LifecyclePolicy) error {
	if own == nil || own.MQManager == nil {
		return mq.ErrNotConnected
	}
	return own.MQManager.RequireMessageLifecycle(ctx, policy)
}

// NotifyOutbox 唤醒当前服务 Outbox 发布器尽快扫描本地 Outbox 表。
func (own *ServiceContext) NotifyOutbox() {
	if own == nil || own.ServiceEventBridge == nil {
		return
	}
	own.ServiceEventBridge.NotifyOutbox()
}

// PublishEvents 直接将一批事件经 ServiceEventBridge（及外部 Redpanda/MQ）持久化发布，无需经过 Outbox 表轮询。
func (own *ServiceContext) PublishEvents(ctx context.Context, requests ...event.PublishRequest) error {
	if own == nil || own.ServiceEventBridge == nil {
		return event.ErrServiceEventBridgeClosed
	}
	if len(requests) == 0 {
		return nil
	}
	errs := own.ServiceEventBridge.PublishBatch(ctx, requests)
	return errors.Join(errs...)
}

// SubscribeEvent 注册统一业务事件订阅；运行时负责连接本地事件中心和外部事件桥。
func (own *ServiceContext) SubscribeEvent(subscription event.Subscription) (func(), error) {
	if own == nil || own.ServiceEventBridge == nil {
		return nil, event.ErrServiceEventBridgeClosed
	}
	if own.stableIdentity != nil && subscription.Handler != nil {
		handler := subscription.Handler
		subscription.Handler = func(ctx context.Context, env *event.Envelope) error {
			if err := own.CheckServiceAdmission(); err != nil {
				return err
			}
			return handler(ctx, env)
		}
	}
	cancel, err := own.ServiceEventBridge.SubscribeEvent(subscription)
	if err != nil {
		return nil, err
	}
	// 登记异步边订阅元数据（仅真实注册，不猜测消费者）；并导出 Prom 指标供跨进程查询。
	target := ""
	if own.Service != nil {
		target = own.Service.Name
	}
	unregister := runtime.GlobalSubscriptionIndex.Register(target, subscription.Subject, subscription.EventType, subscription.Reliable)
	return func() {
		unregister()
		if cancel != nil {
			cancel()
		}
	}, nil
}

// eventInstanceSubscriberID 按公布端点生成稳定的副本消费组，不使用重启即变的 ServiceInstanceID。
func (own *ServiceContext) eventInstanceSubscriberID() string {
	if own == nil || own.Service == nil || own.Config == nil {
		return ""
	}
	return fmt.Sprintf("%s@%s:%d:%d", own.Service.Name, own.RuntimeAddress(), own.Config.Port, own.Config.Transport.GRPC.Port)
}
