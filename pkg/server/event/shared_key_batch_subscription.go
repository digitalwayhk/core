// 本文件显式订阅原SharedKeys组的同键批次；只经Broker可靠入站，不参与本地发布同步执行。
package event

import "context"

// SharedKeyBatchSubscription沿原逻辑服务组交付同键连续前缀，MaxBatch必须1..64；不等凑批。
// Handler须在原持久/幂等事务真实完成后成功返回；批次边界不是稳定幂等身份。
type SharedKeyBatchSubscription struct {
	Subject        string
	EventType      string
	KeyConcurrency int
	Prefetch       int64
	MaxBatch       int
	Handler        func(context.Context, []*Envelope) error
}

// SharedKeyBatchExternalSubscriber复用同Stream可靠入站校验并声明批量能力，缺失不能静默逐条降级。
type SharedKeyBatchExternalSubscriber interface {
	BrokerOnlyReliableExternalSubscriber
	SubscribeSharedKeyBatchReliable(context.Context, string, string, ReliableExternalSubscribeOptions, int, func(context.Context, []*Envelope) error) (func(), error)
}
