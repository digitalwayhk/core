// 本文件保存受信订阅的类型过滤和取消context，不保存业务消息或第二份队列。
package event

import "context"

type sharedKeyBatchHandler struct {
	subscription SharedKeyBatchSubscription
	ctx          context.Context
}
