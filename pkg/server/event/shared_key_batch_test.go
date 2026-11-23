// 本文件验证显式批量能力缺失、非法组合和适配器同步入站不会死锁；真实Broker另行覆盖。
package event_test

import (
	"context"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/stretchr/testify/require"
	"testing"
)

type synchronousBatchAdapter struct {
	sharedExternalAdapter
	callback func(context.Context, []*event.Envelope) error
	calls    int
}

// EnsureBrokerOnlyReliable仅供同步适配器单元测试声明入站能力，真实Provider另行验收。
func (*synchronousBatchAdapter) EnsureBrokerOnlyReliable(context.Context, *event.Stream) error {
	return nil
}

func (a *synchronousBatchAdapter) SubscribeSharedKeyBatchReliable(ctx context.Context, subject, group string, o event.ReliableExternalSubscribeOptions, n int, h func(context.Context, []*event.Envelope) error) (func(), error) {
	a.calls++
	a.callback = h
	if err := h(ctx, []*event.Envelope{{Subject: subject, Type: "change", ShardKey: "A"}}); err != nil {
		return nil, err
	}
	return func() {}, nil
}

// TestSharedKeyBatchBridgeSynchronousAdapterAndCancel 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchBridgeSynchronousAdapterAndCancel(t *testing.T) {
	b := event.NewServiceEventBridge(nil, event.ServiceEventBridgeOptions{SubscriberID: "service"})
	defer b.Close(context.Background())
	a := &synchronousBatchAdapter{}
	b.SetExternalPublisher(a)
	count := 0
	stop, err := b.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "fills", MaxBatch: 4, Handler: func(context.Context, []*event.Envelope) error { count++; return nil }})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, 1, a.calls)
	stop()
	require.Error(t, a.callback(context.Background(), []*event.Envelope{{Subject: "fills", Type: "change"}}))
	require.Equal(t, 1, count)
}

// TestSharedKeyBatchBridgeRejectsMissingCapabilityAndInvalidOptions 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchBridgeRejectsMissingCapabilityAndInvalidOptions(t *testing.T) {
	b := event.NewServiceEventBridge(nil, event.ServiceEventBridgeOptions{SubscriberID: "service"})
	defer b.Close(context.Background())
	sub := event.SharedKeyBatchSubscription{Subject: "fills", MaxBatch: 4, Handler: func(context.Context, []*event.Envelope) error { return nil }}
	_, err := b.SubscribeSharedKeyBatchEvent(sub)
	require.ErrorIs(t, err, mq.ErrSharedKeyBatchReliableUnsupported)
	b.SetExternalPublisher(&sharedExternalAdapter{})
	_, err = b.SubscribeSharedKeyBatchEvent(sub)
	require.ErrorIs(t, err, mq.ErrSharedKeyBatchReliableUnsupported)
	for _, n := range []int{-1, 0, 65} {
		bad := sub
		bad.MaxBatch = n
		_, err = b.SubscribeSharedKeyBatchEvent(bad)
		require.ErrorIs(t, err, mq.ErrSharedKeyBatchOptions)
	}
	sub.Subject = " fills"
	_, err = b.SubscribeSharedKeyBatchEvent(sub)
	require.ErrorIs(t, err, mq.ErrSharedKeyBatchOptions)
}

// TestSharedKeyBatchTypedHandlersPreserveOriginalEventOrder验证不同类型回调不能按类型重排原key。
func TestSharedKeyBatchTypedHandlersPreserveOriginalEventOrder(t *testing.T) {
	b := event.NewServiceEventBridge(nil, event.ServiceEventBridgeOptions{SubscriberID: "service"})
	defer b.Close(context.Background())
	a := &synchronousBatchAdapter{}
	b.SetExternalPublisher(a)
	var order []string
	for _, kind := range []string{"x", "y"} {
		stop, err := b.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "fills", EventType: kind, MaxBatch: 4, Handler: func(_ context.Context, rows []*event.Envelope) error {
			for _, e := range rows {
				order = append(order, e.ID)
			}
			return nil
		}})
		require.NoError(t, err)
		defer stop()
	}
	rows := []*event.Envelope{{ID: "A1", Subject: "fills", Type: "x"}, {ID: "A2", Subject: "fills", Type: "y"}, {ID: "A3", Subject: "fills", Type: "x"}, {ID: "A4", Subject: "fills", Type: "y"}}
	require.NoError(t, a.callback(context.Background(), rows))
	require.Equal(t, []string{"A1", "A2", "A3", "A4"}, order)
}
