// 本文件用隔离Redis/MySQL固定预算比较原单条入口与同键批量；不是消费方容量认证。
package router_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestSharedKeyBatchMySQLSustainedComparison 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchMySQLSustainedComparison(t *testing.T) {
	root := os.Getenv("CORE_TEST_SHARED_BATCH_PERFORMANCE_ROOT")
	if root == "" {
		t.Skip("NOT_RUN: isolated performance root")
	}
	require.NoError(t, os.MkdirAll(root, 0700))
	waves := 80
	if raw := os.Getenv("CORE_TEST_SHARED_BATCH_PERFORMANCE_WAVES"); raw != "" {
		var err error
		waves, err = strconv.Atoi(raw)
		require.NoError(t, err)
		require.GreaterOrEqual(t, waves, 8)
		require.LessOrEqual(t, waves, 2000)
	}
	prior := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prior)
	for round := 1; round <= 3; round++ {
		for _, limit := range []int{1, 4} {
			t.Run(fmt.Sprintf("round%d-max%d", round, limit), func(t *testing.T) {
				db := sharedBatchMySQL(t)
				addr := os.Getenv("CORE_TEST_REDIS_ADDR")
				require.NotEmpty(t, addr)
				prefix := fmt.Sprintf("shared-batch-perf-%d", time.Now().UnixNano())
				p := mq.NewRedisStreamProvider(addr, prefix, 0)
				require.NoError(t, p.Connect(context.Background()))
				defer p.Close()
				rc := redis.NewClient(&redis.Options{Addr: addr})
				defer rc.Close()
				type value struct {
					ID, Key   string
					Ordinal   int
					Published time.Time
				}
				var calls, done, failures atomic.Int64
				var mu sync.Mutex
				var delays, handlers []float64
				handle := func(ctx context.Context, key string, rows []*mq.Message) error {
					start := time.Now()
					values := make([]value, len(rows))
					for i, m := range rows {
						if err := json.Unmarshal(m.Data, &values[i]); err != nil {
							return err
						}
					}
					err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						for i, v := range values {
							if err := tx.Create(&sharedBatchFact{ID: v.ID, OrderingKey: key, Ordinal: v.Ordinal, Writes: 1, FirstRedisID: rows[i].ID}).Error; err != nil {
								return err
							}
							if err := tx.Create(&sharedBatchReceipt{ID: v.ID, Writes: 1}).Error; err != nil {
								return err
							}
						}
						return nil
					})
					if err != nil {
						failures.Add(1)
						return err
					}
					now := time.Now()
					mu.Lock()
					handlers = append(handlers, float64(now.Sub(start))/1e6)
					for _, v := range values {
						delays = append(delays, float64(now.Sub(v.Published))/1e6)
					}
					mu.Unlock()
					calls.Add(1)
					done.Add(int64(len(rows)))
					return nil
				}
				options := mq.ReliableSubscribeOptions{Group: "original", Consumer: "measurement", SharedKeys: true, KeyConcurrency: 4, Count: 32}
				ctx := context.Background()
				var stop func()
				var err error
				if limit == 1 {
					stop, err = p.SubscribeReliable(ctx, "fills", options, func(m *mq.Message) error {
						var v value
						if e := json.Unmarshal(m.Data, &v); e != nil {
							return e
						}
						return handle(ctx, v.Key, []*mq.Message{m})
					})
				} else {
					stop, err = p.SubscribeSharedKeyBatchReliable(ctx, "fills", options, 4, handle)
				}
				require.NoError(t, err)
				defer stop()
				var cpu0, cpu1 syscall.Rusage
				require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &cpu0))
				var mem0, mem1 runtime.MemStats
				runtime.ReadMemStats(&mem0)
				start := time.Now()
				total := 0
				peakPending := int64(0)
				// 固定8个独立键、每50ms四条，不等待凑批；两种入口可靠性和资源预算完全相同。
				ticker := time.NewTicker(50 * time.Millisecond)
				defer ticker.Stop()
				for wave := 0; wave < waves; wave++ {
					<-ticker.C
					key := fmt.Sprintf("K%d", wave%8)
					for i := 0; i < 4; i++ {
						total++
						v := value{ID: fmt.Sprintf("E%d", total), Key: key, Ordinal: wave/8*4 + i + 1, Published: time.Now()}
						raw, _ := json.Marshal(v)
						require.NoError(t, p.Publish(ctx, "fills", raw, &mq.PublishOptions{OrderingKey: key}))
					}
					n := rc.XPending(ctx, prefix+":fills", "original").Val().Count
					if n > peakPending {
						peakPending = n
					}
				}
				inputEnd := time.Now()
				require.Eventually(t, func() bool {
					return done.Load() == int64(total) && rc.XPending(ctx, prefix+":fills", "original").Val().Count == 0
				}, 20*time.Second, 5*time.Millisecond)
				elapsed := time.Since(start)
				drain := time.Since(inputEnd)
				require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &cpu1))
				runtime.ReadMemStats(&mem1)
				var n int64
				require.NoError(t, db.Model(&sharedBatchFact{}).Count(&n).Error)
				require.EqualValues(t, total, n)
				require.NoError(t, db.Model(&sharedBatchReceipt{}).Count(&n).Error)
				require.EqualValues(t, total, n)
				dist := func(xs []float64) map[string]float64 {
					sort.Float64s(xs)
					sum := 0.0
					for _, x := range xs {
						sum += x
					}
					q := func(p float64) float64 { return xs[int(float64(len(xs)-1)*p)] }
					return map[string]float64{"mean_ms": sum / float64(len(xs)), "p50_ms": q(.5), "p95_ms": q(.95), "p99_ms": q(.99), "max_ms": xs[len(xs)-1]}
				}
				mu.Lock()
				out := map[string]any{"round": round, "max_batch": limit, "completed": total, "transactions": calls.Load(), "mean_batch": float64(total) / float64(calls.Load()), "input_seconds": inputEnd.Sub(start).Seconds(), "elapsed_seconds": elapsed.Seconds(), "drain_ms": float64(drain) / 1e6, "publish_to_sql_commit": dist(delays), "handler_transaction": dist(handlers), "peak_pel": peakPending, "final_pending": 0, "errors": failures.Load(), "gomaxprocs": runtime.GOMAXPROCS(0), "provider_workers": 4, "prefetch": 32, "allocated_bytes": mem1.TotalAlloc - mem0.TotalAlloc, "heap_bytes": mem1.HeapAlloc, "gc_cycles": mem1.NumGC - mem0.NumGC, "cpu_user_seconds": float64(cpu1.Utime.Nano()-cpu0.Utime.Nano()) / 1e9, "cpu_system_seconds": float64(cpu1.Stime.Nano()-cpu0.Stime.Nano()) / 1e9, "io_device": nil, "cpu_throttling": nil}
				mu.Unlock()
				raw, e := json.MarshalIndent(out, "", "  ")
				require.NoError(t, e)
				require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("round%d-max%d.json", round, limit)), raw, 0600))
				t.Log(string(raw))
			})
		}
	}
}
