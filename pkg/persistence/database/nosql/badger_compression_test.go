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

func TestBadgerTuningOptionsGuardBlockCachePanicAndApplyFields(t *testing.T) {
	// DisableCompression=false + DisableBlockCache=true must NOT pass BlockCacheSize=0 (Badger v4 panics).
	cfg := DefaultProductionConfig(t.TempDir())
	cfg.EnableLogger = false
	cfg.SyncWrites = false
	cfg.DisableCompression = false
	cfg.DisableBlockCache = true
	cfg.DisableIndexCache = true
	cfg.NumMemtables = 3
	cfg.BaseTableSize = 16 << 20
	require.NoError(t, cfg.Validate())

	db, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	require.Greater(t, db.db.Opts().BlockCacheSize, int64(0))
	require.Equal(t, int64(0), db.db.Opts().IndexCacheSize)
	require.Equal(t, 3, db.db.Opts().NumMemtables)
	require.Equal(t, int64(16<<20), db.db.Opts().BaseTableSize)
	require.NoError(t, db.Close())

	// DisableCompression=true allows DisableBlockCache=true safely.
	cfgNoComp := DefaultProductionConfig(t.TempDir())
	cfgNoComp.EnableLogger = false
	cfgNoComp.SyncWrites = false
	cfgNoComp.DisableCompression = true
	cfgNoComp.DisableBlockCache = true
	cfgNoComp.DisableIndexCache = true
	db2, err := NewBadgerDBWithConfig[compressionTestItem](cfgNoComp)
	require.NoError(t, err)
	require.Equal(t, options.None, db2.db.Opts().Compression)
	require.Equal(t, int64(0), db2.db.Opts().BlockCacheSize)
	require.Equal(t, int64(0), db2.db.Opts().IndexCacheSize)
	require.NoError(t, db2.Close())

	// Negative tuning values are rejected by Validate.
	bad := DefaultProductionConfig(t.TempDir())
	bad.NumMemtables = -1
	require.ErrorContains(t, bad.Validate(), "num_memtables")
	bad = DefaultProductionConfig(t.TempDir())
	bad.BaseTableSize = -1
	require.ErrorContains(t, bad.Validate(), "base_table_size")
	bad = DefaultProductionConfig(t.TempDir())
	bad.BlockCacheSize = -1
	require.ErrorContains(t, bad.Validate(), "block_cache_size")
	bad = DefaultProductionConfig(t.TempDir())
	bad.IndexCacheSize = -1
	require.ErrorContains(t, bad.Validate(), "index_cache_size")
}
