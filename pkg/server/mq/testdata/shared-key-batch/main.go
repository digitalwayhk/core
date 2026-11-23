// 本程序用同一源码分别绑定正式v1.15.0和候选模块，验证原SharedKeys组的真实混合PID及崩溃恢复。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync/atomic"
	"syscall"
)

type batchProvider interface {
	SubscribeSharedKeyBatchReliable(context.Context, string, mq.ReliableSubscribeOptions, int, func(context.Context, string, []*mq.Message) error) (func(), error)
}
type payload struct {
	ID      string
	Key     string
	Ordinal int
}

func fail(stage string, err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe_failed", stage)
		os.Exit(1)
	}
}
func main() {
	root := os.Getenv("CORE_BATCH_ROOT")
	role := os.Getenv("CORE_BATCH_ROLE")
	mode := os.Getenv("CORE_BATCH_MODE")
	phase := os.Getenv("CORE_BATCH_PHASE")
	write := func(name string, v any) {
		b, e := json.Marshal(v)
		fail("marshal", e)
		fail("write", os.WriteFile(filepath.Join(root, name+"-"+role+".json"), b, 0600))
	}
	raw, e := os.ReadFile(os.Getenv("CORE_BATCH_CONFIG"))
	fail("config_read", e)
	var cfg oltp.Config
	fail("config_decode", json.Unmarshal(raw, &cfg))
	cfg.Database = os.Getenv("CORE_BATCH_SCHEMA")
	cfg.IsLog = false
	action := oltp.NewMySQL(&cfg)
	var facts []*fact
	fail("ensure_facts", action.Load(&pt.SearchItem{Page: 1, Size: 1, Model: &fact{}}, &facts))
	var receipts []*receipt
	fail("ensure_receipts", action.Load(&pt.SearchItem{Page: 1, Size: 1, Model: &receipt{}}, &receipts))
	db, e := action.GetDB()
	fail("get_db", e)
	db = db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	sqlDB, e := db.DB()
	fail("sql_db", e)
	defer sqlDB.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	p := mq.NewRedisStreamProvider(os.Getenv("CORE_BATCH_REDIS"), os.Getenv("CORE_BATCH_PREFIX"), 0)
	fail("connect", p.Connect(ctx))
	var active, peak, maxBatch, callbacks atomic.Int64
	var marked atomic.Bool
	hold := func(work context.Context, rows []*mq.Message) {
		if marked.CompareAndSwap(false, true) {
			ids := []string{}
			for _, m := range rows {
				ids = append(ids, m.ID)
			}
			write("held", map[string]any{"pid": os.Getpid(), "size": len(rows), "ids": ids, "phase": phase})
			<-work.Done()
		}
	}
	apply := func(work context.Context, key string, rows []*mq.Message) error {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		for old := maxBatch.Load(); int64(len(rows)) > old && !maxBatch.CompareAndSwap(old, int64(len(rows))); old = maxBatch.Load() {
		}
		callbacks.Add(1)
		err := db.WithContext(work).Transaction(func(tx *gorm.DB) error {
			for i, m := range rows {
				var value payload
				if err := json.Unmarshal(m.Data, &value); err != nil {
					return err
				}
				if value.Key != key || value.Ordinal < 1 {
					return errors.New("synthetic identity mismatch")
				}
				var old fact
				err := tx.Where("id = ?", value.ID).Take(&old).Error
				if err == nil {
					var got receipt
					if e := tx.Where("id = ?", value.ID).Take(&got).Error; e != nil {
						return e
					}
					if old.OrderingKey != key || old.Ordinal != value.Ordinal || old.Writes != 1 || got.Writes != 1 {
						return errors.New("synthetic idempotent fact mismatch")
					}
					continue
				}
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				var prior int64
				if err := tx.Model(&fact{}).Where("ordering_key = ? AND ordinal < ?", key, value.Ordinal).Count(&prior).Error; err != nil {
					return err
				}
				if prior != int64(value.Ordinal-1) {
					return errors.New("synthetic predecessor missing")
				}
				if err := tx.Create(&fact{ID: value.ID, OrderingKey: key, Ordinal: value.Ordinal, Writes: 1, FirstRedisID: m.ID, Writer: role}).Error; err != nil {
					return err
				}
				if err := tx.Create(&receipt{ID: value.ID, Writes: 1}).Error; err != nil {
					return err
				}
				if key == "A" && phase == "before" && i == 2 {
					hold(work, rows)
					return work.Err()
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if key == "A" && phase == "after" {
			hold(work, rows)
			return work.Err()
		}
		return nil
	}
	options := mq.ReliableSubscribeOptions{Group: "original", Consumer: role, SharedKeys: true, KeyConcurrency: 2, Count: 16}
	var cancel func()
	native, supported := any(p).(batchProvider)
	if mode == "batch" {
		if !supported {
			fail("batch_capability", errors.New("missing capability"))
		}
		cancel, e = native.SubscribeSharedKeyBatchReliable(ctx, "fills", options, 4, apply)
	} else {
		cancel, e = p.SubscribeReliable(ctx, "fills", options, func(m *mq.Message) error {
			var value payload
			if err := json.Unmarshal(m.Data, &value); err != nil {
				return err
			}
			return apply(ctx, value.Key, []*mq.Message{m})
		})
	}
	fail("subscribe", e)
	info, _ := debug.ReadBuildInfo()
	var core *debug.Module
	for _, dep := range info.Deps {
		if dep.Path == "github.com/digitalwayhk/core" {
			core = dep
		}
	}
	write("ready", map[string]any{"pid": os.Getpid(), "mode": mode, "native_batch": supported, "module": core})
	<-ctx.Done()
	cancel()
	fail("close_provider", p.Close())
	write("exit", map[string]any{"pid": os.Getpid(), "callbacks": callbacks.Load(), "peak": peak.Load(), "max_batch": maxBatch.Load(), "active": active.Load()})
}
