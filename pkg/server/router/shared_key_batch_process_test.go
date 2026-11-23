// 本文件绑定正式旧模块和候选源码的独立进程，使用真实MySQL及原生两分钟租约验证原组兼容，不用同进程模拟。
package router_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/mq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type sharedBatchFact struct {
	ID           string `gorm:"primaryKey;size:128"`
	OrderingKey  string `gorm:"size:64;uniqueIndex:key_seq"`
	Ordinal      int    `gorm:"uniqueIndex:key_seq"`
	Writes       int
	FirstRedisID string `gorm:"size:64"`
	Writer       string `gorm:"size:64"`
}

// TableName固定本测试应用事实表，避免改变原业务模型。
func (sharedBatchFact) TableName() string { return "shared_batch_probe_facts" }

type sharedBatchReceipt struct {
	ID     string `gorm:"primaryKey;size:128"`
	Writes int
}

// TableName固定本测试幂等回执表。
func (sharedBatchReceipt) TableName() string { return "shared_batch_probe_receipts" }

func sharedBatchMySQL(t *testing.T) *gorm.DB {
	t.Helper()
	file := os.Getenv("CORE_TEST_MYSQL_BATCH_CONFIG_FILE")
	if file == "" {
		t.Skip("NOT_RUN: isolated CORE_TEST_MYSQL_BATCH_CONFIG_FILE")
	}
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var cfg oltp.Config
	require.NoError(t, json.Unmarshal(raw, &cfg))
	cfg.Database = fmt.Sprintf("core_batch_%d", time.Now().UnixNano())
	cfg.IsLog = false
	action := oltp.NewMySQL(&cfg)
	var f []*sharedBatchFact
	require.NoError(t, action.Load(&pt.SearchItem{Page: 1, Size: 1, Model: &sharedBatchFact{}}, &f))
	var r []*sharedBatchReceipt
	require.NoError(t, action.Load(&pt.SearchItem{Page: 1, Size: 1, Model: &sharedBatchReceipt{}}, &r))
	db, err := action.GetDB()
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
}

// TestSharedKeyBatchNativeProcessesAndVersionMix 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchNativeProcessesAndVersionMix(t *testing.T) {
	root := os.Getenv("CORE_TEST_SHARED_BATCH_PROCESS_ROOT")
	if root == "" || os.Getenv("CORE_TEST_SHARED_BATCH_FULL_LEASE") != "1" {
		t.Skip("NOT_RUN: explicit independent process root and native two-minute lease")
	}
	require.NoError(t, os.MkdirAll(root, 0700))
	repo, err := filepath.Abs("../../..")
	require.NoError(t, err)
	goData, err := os.ReadFile(filepath.Join(repo, "go.mod"))
	require.NoError(t, err)
	goLine := ""
	for _, line := range strings.Split(string(goData), "\n") {
		if strings.HasPrefix(line, "go ") {
			goLine = line
		}
	}
	require.NotEmpty(t, goLine)
	binaries := map[string]string{}
	for _, version := range []string{"v1.15.0", "candidate"} {
		dir := filepath.Join(root, "build-"+version)
		require.NoError(t, os.Mkdir(dir, 0700))
		items, err := os.ReadDir(filepath.Join(repo, "pkg/server/mq/testdata/shared-key-batch"))
		require.NoError(t, err)
		for _, entry := range items {
			raw, e := os.ReadFile(filepath.Join(repo, "pkg/server/mq/testdata/shared-key-batch", entry.Name()))
			require.NoError(t, e)
			require.NoError(t, os.WriteFile(filepath.Join(dir, entry.Name()), raw, 0600))
		}
		mod := "module core-shared-batch-process\n\n" + goLine + "\nrequire github.com/digitalwayhk/core v1.15.0\n"
		if version == "candidate" {
			mod += "replace github.com/digitalwayhk/core => " + repo + "\n"
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600))
		binary := filepath.Join(dir, "consumer")
		args := []string{"build", "-mod=mod"}
		if os.Getenv("CORE_TEST_SHARED_BATCH_PROCESS_RACE") == "1" {
			args = append(args, "-race")
		}
		args = append(args, "-o", binary, ".")
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		log, err := cmd.CombinedOutput()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "build.log"), log, 0600))
		require.NoError(t, err, "old/candidate build failure is fixture failure, not product RED")
		binding, err := exec.Command("go", "version", "-m", binary).CombinedOutput()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "module-binding.txt"), binding, 0600))
		if version == "v1.15.0" {
			require.Contains(t, string(binding), "github.com/digitalwayhk/core\tv1.15.0\th1:XdsUevWxheg7LQKnhdYXhvIMP9CLAIm3sf8smyoGMqA=")
		}
		bytes, err := os.ReadFile(binary)
		require.NoError(t, err)
		hash := sha256.Sum256(bytes)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "binary-sha256.txt"), []byte(hex.EncodeToString(hash[:])), 0600))
		binaries[version] = binary
	}
	for _, phase := range []string{"after", "before"} {
		t.Run(phase, func(t *testing.T) {
			db := sharedBatchMySQL(t)
			sc, client, prefix := sharedBatchContext(t)
			_ = sc
			p := mq.NewRedisStreamProvider(os.Getenv("CORE_TEST_REDIS_ADDR"), prefix+"-process", 0)
			require.NoError(t, p.Connect(context.Background()))
			t.Cleanup(func() { require.NoError(t, p.Close()) })
			prefix += "-process"
			streamKey := prefix + ":fills"
			digest := sha256.Sum256([]byte("A"))
			keyLock := prefix + ":ordered-owner:original:fills:key:" + hex.EncodeToString(digest[:])
			ctx := context.Background()
			caseRoot := filepath.Join(root, phase)
			require.NoError(t, os.Mkdir(caseRoot, 0700))
			schema := db.Migrator().CurrentDatabase()
			publish := func(key string) {
				for i := 1; i <= 4; i++ {
					data, _ := json.Marshal(map[string]any{"ID": fmt.Sprintf("%s-%d", key, i), "Key": key, "Ordinal": i})
					require.NoError(t, p.Publish(ctx, "fills", data, &mq.PublishOptions{OrderingKey: key}))
				}
			}
			publish("A")
			var children []*exec.Cmd
			var files []*os.File
			defer func() {
				for _, c := range children {
					if c.ProcessState == nil {
						_ = c.Process.Kill()
						_ = c.Wait()
					}
				}
				for _, f := range files {
					_ = f.Close()
				}
			}()
			start := func(role, version, mode, hold string) *exec.Cmd {
				f, err := os.Create(filepath.Join(caseRoot, role+".log"))
				require.NoError(t, err)
				files = append(files, f)
				cmd := exec.Command(binaries[version])
				cmd.Env = append(os.Environ(), "CORE_BATCH_ROOT="+caseRoot, "CORE_BATCH_ROLE="+role, "CORE_BATCH_MODE="+mode, "CORE_BATCH_PHASE="+hold, "CORE_BATCH_CONFIG="+os.Getenv("CORE_TEST_MYSQL_BATCH_CONFIG_FILE"), "CORE_BATCH_SCHEMA="+schema, "CORE_BATCH_REDIS="+os.Getenv("CORE_TEST_REDIS_ADDR"), "CORE_BATCH_PREFIX="+prefix)
				cmd.Stdout = f
				cmd.Stderr = f
				require.NoError(t, cmd.Start())
				children = append(children, cmd)
				return cmd
			}
			readJSON := func(name string) map[string]any {
				var v map[string]any
				require.Eventually(t, func() bool {
					raw, e := os.ReadFile(filepath.Join(caseRoot, name))
					return e == nil && json.Unmarshal(raw, &v) == nil
				}, 10*time.Second, 10*time.Millisecond)
				return v
			}
			version, mode := "v1.15.0", "single"
			if phase == "before" {
				version, mode = "candidate", "batch"
			}
			old := start("old", version, mode, phase)
			readyOld := readJSON("ready-old.json")
			held := readJSON("held-old.json")
			require.Equal(t, float64(old.Process.Pid), readyOld["pid"])
			if phase == "after" {
				require.Equal(t, false, readyOld["native_batch"])
				require.EqualValues(t, 1, held["size"])
			} else {
				require.Equal(t, true, readyOld["native_batch"])
				require.EqualValues(t, 4, held["size"])
			}
			var count int64
			require.NoError(t, db.Model(&sharedBatchFact{}).Count(&count).Error)
			if phase == "after" {
				require.EqualValues(t, 1, count)
			} else {
				require.Zero(t, count, "第三项后硬杀前仍未提交，不能残留部分经济效果")
			}
			next := start("new", "candidate", "batch", "")
			readyNew := readJSON("ready-new.json")
			require.Equal(t, true, readyNew["native_batch"])
			require.NotEqual(t, old.Process.Pid, next.Process.Pid)
			publish("B")
			require.Eventually(t, func() bool {
				var n int64
				return db.Model(&sharedBatchFact{}).Where("ordering_key = ?", "B").Count(&n).Error == nil && n == 4
			}, 5*time.Second, 10*time.Millisecond, "A在途或待接管时独立B必须完成真实SQL")
			original, err := client.XRange(ctx, streamKey, "-", "+").Result()
			require.NoError(t, err)
			require.Len(t, original, 8)
			ttl := client.PTTL(ctx, keyLock).Val()
			require.Greater(t, ttl, 115*time.Second, "必须原生至少2分钟租约，不缩短制造快速恢复")
			killedAt := time.Now()
			require.NoError(t, old.Process.Kill())
			require.Error(t, old.Wait())
			require.True(t, old.ProcessState.Sys().(syscall.WaitStatus).Signaled())
			require.Equal(t, syscall.SIGKILL, old.ProcessState.Sys().(syscall.WaitStatus).Signal())
			require.Eventually(t, func() bool {
				var n int64
				return db.Model(&sharedBatchFact{}).Count(&n).Error == nil && n == 8 && client.XPending(ctx, streamKey, "original").Val().Count == 0
			}, 2*time.Minute+15*time.Second, 50*time.Millisecond)
			elapsed := time.Since(killedAt)
			require.GreaterOrEqual(t, elapsed, ttl-time.Second)
			var facts []sharedBatchFact
			require.NoError(t, db.Order("ordering_key,ordinal").Find(&facts).Error)
			require.Len(t, facts, 8)
			for _, f := range facts {
				require.Equal(t, 1, f.Writes)
			}
			var receipts []sharedBatchReceipt
			require.NoError(t, db.Find(&receipts).Error)
			require.Len(t, receipts, 8)
			for _, row := range receipts {
				require.Equal(t, 1, row.Writes)
			}
			retained, err := client.XRange(ctx, streamKey, "-", "+").Result()
			require.NoError(t, err)
			require.Equal(t, original, retained, "保留原Stream ID/正文，不清历史或重写消息")
			groups, err := client.XInfoGroups(ctx, streamKey).Result()
			require.NoError(t, err)
			require.Len(t, groups, 1)
			require.Equal(t, "original", groups[0].Name)
			require.Equal(t, original[len(original)-1].ID, groups[0].LastDeliveredID)
			require.NoError(t, next.Process.Signal(syscall.SIGTERM))
			require.NoError(t, next.Wait())
			exit := readJSON("exit-new.json")
			require.EqualValues(t, 0, exit["active"])
			require.LessOrEqual(t, exit["peak"].(float64), 2.0)
			require.EqualValues(t, 4, exit["max_batch"])
			for _, role := range []string{"old", "new"} {
				log, e := os.ReadFile(filepath.Join(caseRoot, role+".log"))
				require.NoError(t, e)
				require.NotContains(t, string(log), "DATA RACE")
			}
			t.Logf("phase=%s old_version=%s old_pid=%d new_pid=%d native_remaining=%s actual_takeover=%s original_sql=%s retained_stream=8 effects=8 receipts=8 root=%s", phase, version, old.Process.Pid, next.Process.Pid, ttl, elapsed, schema, caseRoot)
		})
	}
}
