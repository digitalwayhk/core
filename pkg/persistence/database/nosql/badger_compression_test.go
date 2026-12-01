// 本文件验证 BadgerDB 与共享 Badger 管理器支持 DisableCompression 配置并在重启后正常读写。
package nosql

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v4/options"
	"github.com/stretchr/testify/require"
)

type compressionTestItem struct {
	Key     string `json:"key"`
	Payload string `json:"payload"`
}

func TestBadgerDBDisableCompressionReopen(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultProductionConfig(dir)
	cfg.EnableLogger = false
	cfg.SyncWrites = false
	cfg.DisableCompression = true

	db, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	require.Equal(t, options.None, db.db.Opts().Compression)

	for i := 0; i < 64; i++ {
		k := fmt.Sprintf("k-%02d", i)
		require.NoError(t, db.Set(k, &compressionTestItem{Key: k, Payload: fmt.Sprintf("payload-%02d-abcdef", i)}, 0))
	}
	require.NoError(t, db.Close())

	reopened, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	require.Equal(t, options.None, reopened.db.Opts().Compression)

	for i := 0; i < 64; i++ {
		k := fmt.Sprintf("k-%02d", i)
		got, err := reopened.Get(k)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("payload-%02d-abcdef", i), got.Payload)
	}
}

func TestSharedBadgerManagerDisableCompressionReopen(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultSharedConfig(dir)
	cfg.DisableCompression = true

	mgr, err := GetSharedManager(dir, cfg)
	require.NoError(t, err)
	require.Equal(t, options.None, mgr.db.Opts().Compression)
	require.NoError(t, CloseSharedManager(dir))

	target := &cleanupTestTarget{}
	store := openIndependentStore(t, dir, false, 2, target, func(c *BadgerDBConfig) {
		c.DisableCompression = true
	})
	require.NoError(t, store.Save(context.Background(), groupRecord(t, "uncompressed-1", "group-1", 7, false, &cleanupTestProbe{})))
	var pending *PendingSyncError
	require.ErrorAs(t, store.Close(context.Background()), &pending)
	require.Equal(t, 1, pending.Count)
	require.NoError(t, CloseSharedManager(dir))

	reopened := openIndependentStore(t, dir, false, 2, target, func(c *BadgerDBConfig) {
		c.DisableCompression = true
	})
	got, err := reopened.GetLocal(context.Background(), "uncompressed-1")
	require.NoError(t, err)
	require.Equal(t, 7, got.Revision)
}
