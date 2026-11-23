// 本文件声明原SharedKeys组的显式同键有界批次；不增加Provider必选方法或改变旧单条合同。
package mq

import (
	"context"
	"errors"
)

// ErrSharedKeyBatchReliableUnsupported表示Provider或在线切换不支持原组同键批量。
var ErrSharedKeyBatchReliableUnsupported = errors.New("mq: shared key batch reliable unsupported")

// ErrSharedKeyBatchOptions表示批量上限或回调组合非法。
var ErrSharedKeyBatchOptions = errors.New("mq: invalid shared key batch options")

// ErrSharedKeyBatchRetryUnsupported表示自动DLQ策略不能归责批内成员；原单条策略不变。
var ErrSharedKeyBatchRetryUnsupported = errors.New("mq: shared key batch does not support automatic dead letter retry")

// MaxSharedKeyBatchSize是一个已就绪批次的条数上限，不扩大原W或并发数。
const MaxSharedKeyBatchSize = 64

// SharedKeyBatchReliableMQProvider显式交付原OrderingKey连续前缀；handler真实成功后才fenced ACK全部原ID。
// string参数来自Broker元数据，不由消息正文声明；批次边界可变化，幂等仍按原消息身份。
type SharedKeyBatchReliableMQProvider interface {
	SharedKeyReliableMQProvider
	SubscribeSharedKeyBatchReliable(context.Context, string, ReliableSubscribeOptions, int, func(context.Context, string, []*Message) error) (func(), error)
}
