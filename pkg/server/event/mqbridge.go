package event

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	corejson "github.com/digitalwayhk/core/pkg/json"
	"github.com/digitalwayhk/core/pkg/server/mq"
)

// ErrOrderingKeyRequired 表示已声明 ordered-reliable 时 Envelope.ShardKey 为空。
var ErrOrderingKeyRequired = errors.New("event: ordering key required")

// MQBridge connects an in-process Stream to an external MQ provider, enabling
// cross-service event delivery via message queues.
//
// Publish path:  event.Envelope → JSON → MQProvider.Publish
// Subscribe path: MQProvider message → JSON → event.Envelope → Stream.Publish
type MQBridge struct {
	stream                 *Stream
	manager                *mq.MQManager
	requireOrderedReliable atomic.Bool
}

// NewMQBridge creates a bridge between the given Stream and MQManager.
func NewMQBridge(stream *Stream, manager *mq.MQManager) *MQBridge {
	return &MQBridge{stream: stream, manager: manager}
}

// EnsureOrderedReliable 校验底层 provider 支持 ordered-reliable，并开启发布侧空 key 门禁。
func (b *MQBridge) EnsureOrderedReliable() error {
	if b == nil || b.manager == nil {
		return mq.ErrOrderedReliableUnsupported
	}
	if err := b.manager.RequireOrderedReliable(); err != nil {
		return err
	}
	b.requireOrderedReliable.Store(true)
	return nil
}

// TryHoldOutboxLeader 尝试持有指定服务的单活 Outbox 发布租约；未连接或不支持时透传对应状态。
func (b *MQBridge) TryHoldOutboxLeader(ctx context.Context, service, holder string, ttl time.Duration) (bool, error) {
	if b == nil || b.manager == nil {
		return true, nil
	}
	return b.manager.TryHoldOutboxLeader(ctx, service, holder, ttl)
}

// EnsureSharedKeyReliable 验证底层显式支持跨实例分键，同时开启空 key 发布门禁。
func (b *MQBridge) EnsureSharedKeyReliable() error {
	if b == nil || b.manager == nil {
		return mq.ErrSharedKeyReliableUnsupported
	}
	if err := b.manager.RequireSharedKeyReliable(); err != nil {
		return err
	}
	b.requireOrderedReliable.Store(true)
	return nil
}

// EnsureBrokerOnlyReliable 验证正式可靠入站能力与当前连接；实际订阅仍由MQManager校验组和Provider能力。
func (b *MQBridge) EnsureBrokerOnlyReliable(ctx context.Context, stream *Stream) error {
	if b == nil || b.manager == nil || b.stream == nil || b.stream != stream {
		return ErrExternalProviderUnavailable
	}
	if _, ok := b.manager.Current().(mq.ReliableMQProvider); !ok {
		return mq.ErrReliableSubscribeUnsupported
	}
	return b.manager.Health(ctx)
}

// RequiresOrderedReliable 报告是否已开启 ordered-reliable 发布门禁。
func (b *MQBridge) RequiresOrderedReliable() bool {
	return b != nil && b.requireOrderedReliable.Load()
}

// Publish serialises env to JSON and delivers it to the MQ provider on subject.
// IdempotencyKey 与 ShardKey 透传为 PublishOptions，供 provider 做 dedup 与分区。
func (b *MQBridge) Publish(ctx context.Context, subject string, env *Envelope) error {
	item, err := b.buildMQItem(subject, env)
	if err != nil {
		return err
	}
	return b.manager.Publish(ctx, subject, item.Data, item.Options)
}

// SupportsAtomicKeyedBatch 报告底层 MQManager 是否具备同 OrderingKey 原子有序批量发布能力。
func (b *MQBridge) SupportsAtomicKeyedBatch() bool {
	return b != nil && b.manager != nil && b.manager.SupportsAtomicKeyedBatch()
}

// PublishBatch 使用一次批量发布提交通过基础校验的消息，按 input 顺序返回独立错误。
func (b *MQBridge) PublishBatch(ctx context.Context, requests []PublishRequest) []error {
	errs := make([]error, len(requests))
	if len(requests) == 0 {
		return errs
	}
	if b == nil || b.manager == nil {
		for i := range errs {
			errs[i] = ErrExternalProviderUnavailable
		}
		return errs
	}
	blockedKeys := make(map[string]error)
	indices := make([]int, 0, len(requests))
	items := make([]mq.BatchPublishItem, 0, len(requests))
	for i, req := range requests {
		key := ""
		if req.Envelope != nil {
			key = req.Envelope.ShardKey
		}
		if key != "" {
			if prevErr, blocked := blockedKeys[key]; blocked {
				errs[i] = prevErr
				continue
			}
		}
		item, err := b.buildMQItem(req.Subject, req.Envelope)
		if err != nil {
			errs[i] = err
			if key != "" {
				blockedKeys[key] = err
			}
			continue
		}
		indices = append(indices, i)
		items = append(items, item)
	}
	if len(items) == 0 {
		return errs
	}
	batchErrs := b.manager.PublishBatch(ctx, items)
	for k, origIdx := range indices {
		if k < len(batchErrs) {
			errs[origIdx] = batchErrs[k]
		} else {
			errs[origIdx] = ErrExternalProviderUnavailable
		}
	}
	return errs
}

func (b *MQBridge) buildMQItem(subject string, env *Envelope) (mq.BatchPublishItem, error) {
	if env == nil {
		return mq.BatchPublishItem{}, ErrInvalidPublishRequest
	}
	if b.requireOrderedReliable.Load() && env.ShardKey == "" {
		return mq.BatchPublishItem{}, ErrOrderingKeyRequired
	}
	data, err := corejson.Marshal(env)
	if err != nil {
		return mq.BatchPublishItem{}, err
	}
	return mq.BatchPublishItem{
		Subject: subject,
		Data:    data,
		Options: &mq.PublishOptions{
			IdempotencyKey: env.IdempotencyKey,
			OrderingKey:    env.ShardKey,
		},
	}, nil
}

// Subscribe registers an MQ subscription on subject. Each incoming MQ message
// is deserialised as an Envelope and published to the in-process Stream,
// triggering all registered Stream handlers for that event type.
// The returned cancel function stops the MQ subscription.
//
// Current semantics: ack is always called after the stream delivery attempt,
// regardless of whether any stream handler returns an error. This matches the
// fire-and-forget contract of Stream.Publish.
func (b *MQBridge) Subscribe(ctx context.Context, subject string) (cancel func(), err error) {
	return b.manager.Subscribe(ctx, subject, func(msg *mq.Message) {
		env := &Envelope{}
		if jsonErr := corejson.Unmarshal(msg.Data, env); jsonErr != nil {
			return
		}
		_ = b.stream.Publish(ctx, env)
		if msg.Ack != nil {
			_ = msg.Ack()
		}
	})
}

// SubscribeReliable 使用逻辑服务名作为 consumer group，只有全部控制 Handler
// 成功后 Provider 才确认消息。
func (b *MQBridge) SubscribeReliable(ctx context.Context, subject, subscriberID string) (func(), error) {
	return b.SubscribeReliableWithOptions(ctx, subject, subscriberID, ReliableExternalSubscribeOptions{})
}

// SubscribeReliableWithOptions 把显式分键并发度传给 MQ provider；零值保持历史串行。
func (b *MQBridge) SubscribeReliableWithOptions(
	ctx context.Context,
	subject, subscriberID string,
	options ReliableExternalSubscribeOptions,
) (func(), error) {
	return b.manager.SubscribeReliable(ctx, subject, mq.ReliableSubscribeOptions{
		Group: subscriberID, KeyConcurrency: options.KeyConcurrency, SharedKeys: options.SharedKeys, Count: options.Prefetch,
	}, func(msg *mq.Message) error {
		env := &Envelope{}
		if err := corejson.Unmarshal(msg.Data, env); err != nil {
			return err
		}
		return b.stream.publishBrokerControl(ctx, env, subject, subscriberID)
	})
}
