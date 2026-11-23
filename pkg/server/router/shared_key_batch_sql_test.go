// 本文件通过正式ServiceContext订阅验证同键四项SQL原子回滚及无关键推进，未提交项保持原PEL。
package router_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/event"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"sync/atomic"
	"testing"
	"time"
)

// TestServiceContextSharedKeyBatchMySQLThirdFailure 验证原组批量交付对应的成功、失败或兼容边界。
func TestServiceContextSharedKeyBatchMySQLThirdFailure(t *testing.T) {
	db := sharedBatchMySQL(t)
	sc, rc, prefix := sharedBatchContext(t)
	ctx := context.Background()
	type item struct {
		Key     string
		Ordinal int
	}
	for _, key := range []string{"A", "B"} {
		for i := 1; i <= 4; i++ {
			raw, _ := json.Marshal(item{key, i})
			e := event.NewEnvelope(prefix, "change", raw)
			e.ID = fmt.Sprintf("%s-%d", key, i)
			e.Subject = "fills"
			e.ShardKey = key
			require.NoError(t, sc.EventBridge.Publish(ctx, "fills", e))
		}
	}
	var failing atomic.Bool
	failing.Store(true)
	var failed atomic.Int64
	stop, err := sc.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{Subject: "fills", MaxBatch: 4, KeyConcurrency: 2, Prefetch: 16, Handler: func(work context.Context, rows []*event.Envelope) error {
		return db.WithContext(work).Transaction(func(tx *gorm.DB) error {
			for i, e := range rows {
				var v item
				if err := json.Unmarshal(e.Data, &v); err != nil {
					return err
				}
				if err := tx.Create(&sharedBatchFact{ID: e.ID, OrderingKey: v.Key, Ordinal: v.Ordinal, Writes: 1}).Error; err != nil {
					return err
				}
				if err := tx.Create(&sharedBatchReceipt{ID: e.ID, Writes: 1}).Error; err != nil {
					return err
				}
				if v.Key == "A" && i == 2 && failing.Load() {
					failed.Add(1)
					return errors.New("synthetic third statement failure")
				}
			}
			return nil
		})
	}})
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		var n int64
		return failed.Load() > 0 && db.Model(&sharedBatchFact{}).Where("ordering_key = ?", "B").Count(&n).Error == nil && n == 4
	}, 5*time.Second, 10*time.Millisecond)
	var count int64
	require.NoError(t, db.Model(&sharedBatchFact{}).Where("ordering_key = ?", "A").Count(&count).Error)
	require.Zero(t, count)
	require.Eventually(t, func() bool { return rc.XPending(ctx, prefix+":fills", prefix).Val().Count == 4 }, time.Second, time.Millisecond)
	failing.Store(false)
	require.Eventually(t, func() bool { return rc.XPending(ctx, prefix+":fills", prefix).Val().Count == 0 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, db.Model(&sharedBatchFact{}).Count(&count).Error)
	require.EqualValues(t, 8, count)
	require.NoError(t, db.Model(&sharedBatchReceipt{}).Count(&count).Error)
	require.EqualValues(t, 8, count)
}
