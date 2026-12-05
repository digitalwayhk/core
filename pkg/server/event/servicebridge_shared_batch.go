// 本文件复用原外部订阅引用和handler生命周期；每subject只建立一个原逻辑组消费者。
package event

import (
	"context"
	"errors"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"strings"
	"sync"
)

// SubscribeSharedKeyBatchEvent显式启用Broker可靠同键批量；同进程同subject不能混用单条或冲突批量选项。
func (b *ServiceEventBridge) SubscribeSharedKeyBatchEvent(sub SharedKeyBatchSubscription) (func(), error) {
	if b == nil || b.closed.Load() {
		return nil, ErrServiceEventBridgeClosed
	}
	if strings.TrimSpace(sub.Subject) == "" || sub.Subject != strings.TrimSpace(sub.Subject) || sub.Handler == nil || sub.MaxBatch < 1 || sub.MaxBatch > mq.MaxSharedKeyBatchSize || sub.KeyConcurrency < 0 || sub.Prefetch < 0 {
		return nil, mq.ErrSharedKeyBatchOptions
	}
	b.externalMu.RLock()
	adapter, ok := b.external.(SharedKeyBatchExternalSubscriber)
	b.externalMu.RUnlock()
	if !ok {
		return nil, mq.ErrSharedKeyBatchReliableUnsupported
	}
	if err := adapter.EnsureBrokerOnlyReliable(b.ctx, b.stream); err != nil {
		return nil, err
	}
	if b.subscriberID == "" {
		return nil, ErrExternalProviderUnavailable
	}
	sub.KeyConcurrency = normalizeKeyConcurrency(sub.KeyConcurrency)
	sub.Prefetch = normalizeSharedPrefetch(sub.Prefetch, sub.KeyConcurrency)
	subCtx, stopCtx := context.WithCancel(b.ctx)
	entry := &sharedKeyBatchHandler{subscription: sub, ctx: subCtx}
	key := subscriptionKey(true, false, sub.Subject)
	b.externalSubMu.Lock()
	if b.closed.Load() {
		b.externalSubMu.Unlock()
		stopCtx()
		return nil, ErrServiceEventBridgeClosed
	}
	if b.externalSubscriptions == nil {
		b.externalSubscriptions = make(map[string]*externalSubscriptionRef)
	}
	ref := b.externalSubscriptions[key]
	if ref != nil {
		if ref.batchMax != sub.MaxBatch || ref.keyConcurrency != sub.KeyConcurrency || !ref.sharedKeys || ref.prefetch != sub.Prefetch {
			b.externalSubMu.Unlock()
			stopCtx()
			return nil, mq.ErrSharedKeyBatchOptions
		}
		ref.count++
		ref.batchMu.Lock()
		next := make([]*sharedKeyBatchHandler, len(ref.batchHandlers)+1)
		copy(next, ref.batchHandlers)
		next[len(ref.batchHandlers)] = entry
		ref.batchHandlers = next
		ref.batchMu.Unlock()
	} else {
		ref = &externalSubscriptionRef{count: 1, keyConcurrency: sub.KeyConcurrency, sharedKeys: true, prefetch: sub.Prefetch, batchMax: sub.MaxBatch, batchHandlers: []*sharedKeyBatchHandler{entry}}
		b.externalSubscriptions[key] = ref
		cancel, err := adapter.SubscribeSharedKeyBatchReliable(b.ctx, sub.Subject, b.subscriberID, ReliableExternalSubscribeOptions{KeyConcurrency: sub.KeyConcurrency, SharedKeys: true, Prefetch: sub.Prefetch}, sub.MaxBatch, func(ctx context.Context, rows []*Envelope) error { return b.deliverSharedKeyBatch(ctx, ref, rows) })
		if err != nil || cancel == nil {
			delete(b.externalSubscriptions, key)
			b.externalSubMu.Unlock()
			stopCtx()
			if cancel != nil {
				cancel()
			}
			if err == nil {
				err = ErrExternalProviderUnavailable
			}
			return nil, err
		}
		ref.cancel = cancel
	}
	b.externalSubMu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			stopCtx()
			b.externalSubMu.Lock()
			if current := b.externalSubscriptions[key]; current == ref {
				ref.batchMu.Lock()
				for i, h := range ref.batchHandlers {
					if h == entry {
						next := make([]*sharedKeyBatchHandler, 0, len(ref.batchHandlers)-1)
						next = append(next, ref.batchHandlers[:i]...)
						next = append(next, ref.batchHandlers[i+1:]...)
						ref.batchHandlers = next
						break
					}
				}
				ref.batchMu.Unlock()
			}
			b.externalSubMu.Unlock()
			b.releaseExternalRef(key)
		})
	}
	if b.closed.Load() {
		cancel()
		return nil, ErrServiceEventBridgeClosed
	}
	return cancel, nil
}

func (b *ServiceEventBridge) deliverSharedKeyBatch(ctx context.Context, ref *externalSubscriptionRef, rows []*Envelope) (result error) {
	b.handlerMu.RLock()
	if b.closed.Load() {
		b.handlerMu.RUnlock()
		return ErrServiceEventBridgeClosed
	}
	b.wg.Add(1)
	b.handlerMu.RUnlock()
	defer b.wg.Done()
	ref.batchMu.RLock()
	handlers := ref.batchHandlers
	ref.batchMu.RUnlock()
	if len(handlers) == 0 {
		return ErrServiceEventBridgeClosed
	}

	// 只有连续同类型且唯一匹配的处理器可合并；重叠处理器保留原逐条执行顺序。
	var matchBuf [4]*sharedKeyBatchHandler
	for first := 0; first < len(rows); {
		env := rows[first]
		if env == nil {
			return ErrInvalidPublishRequest
		}
		matching := matchBuf[:0]
		for _, h := range handlers {
			if env.Subject == h.subscription.Subject && (h.subscription.EventType == "" || h.subscription.EventType == env.Type) {
				matching = append(matching, h)
			}
		}
		end := first + 1
		if len(matching) == 1 {
			for end < len(rows) && rows[end] != nil && rows[end].Subject == env.Subject && rows[end].Type == env.Type {
				end++
			}
		}
		var firstErr error
		var failures []error
		for _, entry := range matching {
			var work context.Context
			var cancel context.CancelFunc
			var stop func() bool
			if ctx == b.ctx || ctx == nil || ctx == context.Background() || ctx == context.TODO() {
				// entry.ctx 已由 b.ctx 派生；当入站 ctx 同为 b.ctx 或无取消源时，免去 WithCancel/AfterFunc 对共享父 context 的锁竞争。
				work = entry.ctx
			} else if ctx.Done() == nil {
				work = sharedBatchValueContext{Context: entry.ctx, values: ctx}
			} else {
				if err := entry.ctx.Err(); err != nil {
					firstErr, failures = appendBatchDeliveryError(firstErr, failures, err)
					continue
				}
				if err := ctx.Err(); err != nil {
					firstErr, failures = appendBatchDeliveryError(firstErr, failures, err)
					continue
				}
				work, cancel = context.WithCancel(ctx)
				stop = context.AfterFunc(entry.ctx, cancel)
			}
			err := func() (err error) {
				defer func() {
					if recover() != nil {
						err = errors.New("event batch handler panic")
					}
				}()
				if entry.ctx.Err() != nil {
					return entry.ctx.Err()
				}
				if work != entry.ctx && work.Err() != nil {
					return work.Err()
				}
				return entry.subscription.Handler(work, rows[first:end])
			}()
			firstErr, failures = appendBatchDeliveryError(firstErr, failures, err)
			firstErr, failures = appendBatchDeliveryError(firstErr, failures, entry.ctx.Err())
			if work != entry.ctx {
				firstErr, failures = appendBatchDeliveryError(firstErr, failures, work.Err())
			}
			if stop != nil {
				stop()
			}
			if cancel != nil {
				cancel()
			}
		}
		if failures != nil {
			return errors.Join(failures...)
		}
		if firstErr != nil {
			return firstErr
		}
		first = end
	}
	return nil
}

type sharedBatchValueContext struct {
	context.Context
	values context.Context
}

func (c sharedBatchValueContext) Value(key any) any {
	if v := c.values.Value(key); v != nil {
		return v
	}
	return c.Context.Value(key)
}

func appendBatchDeliveryError(firstErr error, failures []error, e error) (error, []error) {
	if e == nil {
		return firstErr, failures
	}
	if firstErr == nil {
		return e, failures
	}
	if failures == nil {
		failures = make([]error, 0, 4)
		failures = append(failures, firstErr)
	}
	return firstErr, append(failures, e)
}
