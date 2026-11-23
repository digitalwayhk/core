// 本文件以内部指针保存批量回调，保持公开ReliableSubscribeOptions原有可比较属性。
package mq

import "context"

type sharedKeyBatchCallback struct {
	run func(context.Context, string, []*Message) error
}

func newSharedKeyBatchCallback(h func(context.Context, string, []*Message) error) *sharedKeyBatchCallback {
	return &sharedKeyBatchCallback{run: h}
}
