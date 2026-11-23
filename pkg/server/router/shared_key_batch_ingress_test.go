// 本文件验证原控制handler失败不越过同键前序，错误Envelope不被过滤后静默ACK。
package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/stretchr/testify/require"
	"sync/atomic"
	"testing"
	"time"
)

// TestServiceContextSharedKeyBatchIngressFailures 验证原组批量交付对应的成功、失败或兼容边界。
func TestServiceContextSharedKeyBatchIngressFailures(t *testing.T) {
	for _, mode := range []string{"control_error", "subject_mismatch", "batch_error"} {
		t.Run(mode, func(t *testing.T) {
			sc, client, prefix := sharedBatchContext(t)
			ctx := context.Background()
			var rawA, rawSuccessor, appliedA, appliedB atomic.Int64
			rawStop, err := sc.EventStream.SubscribeControl("change", func(e *event.Envelope) error {
				if e.ShardKey == "A" {
					rawA.Add(1)
					if e.ID != "A0" {
						rawSuccessor.Add(1)
					}
					if mode == "control_error" {
						return errors.New("synthetic predecessor failed")
					}
				}
				return nil
			})
			require.NoError(t, err)
			defer rawStop()
			for _, key := range []string{"A", "B"} {
				for i := 0; i < 4; i++ {
					e := event.NewEnvelope(prefix, "change", nil)
					e.ID = fmt.Sprintf("%s%d", key, i)
					e.Subject = "fills"
					e.ShardKey = key
					if key == "A" && mode == "subject_mismatch" {
						e.Subject = "another"
					}
					data, _ := json.Marshal(e)
					require.NoError(t, sc.MQManager.Publish(ctx, "fills", data, &mq.PublishOptions{OrderingKey: key}))
				}
			}
			stop, err := sc.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "fills", MaxBatch: 4, KeyConcurrency: 2, Prefetch: 8, Handler: func(_ context.Context, rows []*event.Envelope) error {
				if rows[0].ShardKey == "A" {
					if mode == "batch_error" {
						return errors.New("synthetic batch predecessor failed")
					}
					appliedA.Add(int64(len(rows)))
				} else {
					appliedB.Add(int64(len(rows)))
				}
				return nil
			}})
			require.NoError(t, err)
			defer stop()
			require.Eventually(t, func() bool {
				return appliedB.Load() == 4 && client.XPending(ctx, prefix+":fills", prefix).Val().Count == 4
			}, 3*time.Second, time.Millisecond)
			require.Zero(t, appliedA.Load())
			if mode == "control_error" || mode == "batch_error" {
				require.GreaterOrEqual(t, rawA.Load(), int64(1))
				require.Zero(t, rawSuccessor.Load(), "一次调用不能执行失败头后的3条")
			} else {
				require.Zero(t, rawA.Load(), "错误Envelope在控制handler之前明确拒绝")
			}
		})
	}
}
