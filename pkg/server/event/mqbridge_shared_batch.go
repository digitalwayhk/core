// 本文件在显式原组批量入口解码原Envelope，使用Broker key核验，不信任Source来判断来源。
package event

import (
	"context"

	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/server/mq"
)

// SubscribeSharedKeyBatchReliable只从外部可靠Broker批量入站；本服务Source仍可正常消费。
func (b *MQBridge) SubscribeSharedKeyBatchReliable(ctx context.Context, subject, subscriberID string, options ReliableExternalSubscribeOptions, maxBatch int, handler func(context.Context, []*Envelope) error) (func(), error) {
	if b == nil || b.manager == nil || b.stream == nil || handler == nil {
		return nil, mq.ErrSharedKeyBatchReliableUnsupported
	}
	if err := b.EnsureSharedKeyReliable(); err != nil {
		return nil, err
	}
	return b.manager.SubscribeSharedKeyBatchReliable(ctx, subject, mq.ReliableSubscribeOptions{Group: subscriberID, KeyConcurrency: options.KeyConcurrency, SharedKeys: true, Count: options.Prefetch}, maxBatch, func(work context.Context, key string, messages []*mq.Message) error {
		if key == "" || len(messages) == 0 || len(messages) > maxBatch {
			return mq.ErrSharedKeyBatchOptions
		}
		rows := make([]*Envelope, 0, len(messages))
		for _, message := range messages {
			if message == nil || message.Subject != subject || message.ID == "" {
				return mq.ErrSharedKeyBatchOptions
			}
			env := new(Envelope)
			if err := corejson.Unmarshal(message.Data, env); err != nil {
				return err
			}
			if env.ID == "" || env.Subject != subject {
				return ErrInvalidPublishRequest
			}
			if env.ShardKey != key {
				return ErrOrderingKeyRequired
			}
			rows = append(rows, env)
		}

		if b.stream.hasBrokerControlHandlers(rows, subject, subscriberID) {
			// 旧控制处理器和新批处理器交错参与时，不能提前执行后序原件的控制副作用。
			for _, env := range rows {
				if err := b.stream.publishBrokerControl(work, env, subject, subscriberID); err != nil {
					return err
				}
				if err := handler(work, []*Envelope{env}); err != nil {
					return err
				}
			}
			return nil
		}
		return handler(work, rows)
	})
}
