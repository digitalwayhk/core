// 本文件把显式原SharedKeys批次绑定正式服务生命周期和订阅运行图，不建应用worker。
package router

import (
	"context"
	"github.com/digitalwayhk/core/pkg/server/event"
	runtimeregistry "github.com/digitalwayhk/core/pkg/server/runtime"
)

// SubscribeSharedKeyBatchEvent以原逻辑服务组注册同键有界批次，零值单条入口保持原样。
func (sc *ServiceContext) SubscribeSharedKeyBatchEvent(sub event.SharedKeyBatchSubscription) (func(), error) {
	if sc == nil {
		return nil, event.ErrServiceEventBridgeClosed
	}
	sc.lifecycleMu.Lock()
	bridge, terminated, identity := sc.ServiceEventBridge, sc.terminated, sc.stableIdentity
	target := ""
	if sc.Service != nil {
		target = sc.Service.Name
	}
	sc.lifecycleMu.Unlock()
	if terminated || bridge == nil {
		return nil, event.ErrServiceEventBridgeClosed
	}
	if identity != nil && sub.Handler != nil {
		handler := sub.Handler
		sub.Handler = func(ctx context.Context, rows []*event.Envelope) error {
			if err := identity.admission(); err != nil {
				return err
			}
			return handler(ctx, rows)
		}
	}
	cancel, err := bridge.SubscribeSharedKeyBatchEvent(sub)
	if err != nil {
		return nil, err
	}
	unregister := runtimeregistry.GlobalSubscriptionIndex.Register(target, sub.Subject, sub.EventType, true)
	return func() { unregister(); cancel() }, nil
}
