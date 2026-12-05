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
	t.Setenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION", "")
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
	bad = DefaultProductionConfig(t.TempDir())
	bad.TableSizeMultiplier = -1
	require.ErrorContains(t, bad.Validate(), "table_size_multiplier")
	bad = DefaultProductionConfig(t.TempDir())
	bad.BaseLevelSize = -1
	require.ErrorContains(t, bad.Validate(), "base_level_size")
}

func TestBadgerTableSizeMultiplierAndDefaultCompressedBlockCache(t *testing.T) {
	t.Setenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION", "")
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "")
	t.Setenv("CORE_BADGER_DEFAULT_TABLE_SIZE_MULTIPLIER", "")

	// 未显式指定 BlockCacheSize 且启用压缩时，默认收口为 32MiB 而非 Badger 原生 256MiB。
	cfg := DefaultProductionConfig(t.TempDir())
	cfg.EnableLogger = false
	cfg.SyncWrites = false
	db, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	require.Equal(t, int64(32<<20), db.db.Opts().BlockCacheSize)
	require.NoError(t, db.Close())

	// BaseTableSize >= 8MiB 时，未显式配置 TableSizeMultiplier 自动收口为 1。
	cfgLargeTable := DefaultProductionConfig(t.TempDir())
	cfgLargeTable.EnableLogger = false
	cfgLargeTable.SyncWrites = false
	cfgLargeTable.BaseTableSize = 8 << 20
	require.NoError(t, cfgLargeTable.Validate())
	dbLargeTable, err := NewBadgerDBWithConfig[compressionTestItem](cfgLargeTable)
	require.NoError(t, err)
	require.Equal(t, 1, dbLargeTable.db.Opts().TableSizeMultiplier)
	require.Equal(t, int64(8<<20), dbLargeTable.db.Opts().BaseTableSize)
	require.NoError(t, dbLargeTable.Close())

	// BaseTableSize < 8MiB 时保持 Badger 原生倍率（!= 1）。
	cfgSmallTable := DefaultProductionConfig(t.TempDir())
	cfgSmallTable.EnableLogger = false
	cfgSmallTable.SyncWrites = false
	cfgSmallTable.BaseTableSize = 4 << 20
	dbSmallTable, err := NewBadgerDBWithConfig[compressionTestItem](cfgSmallTable)
	require.NoError(t, err)
	require.NotEqual(t, 1, dbSmallTable.db.Opts().TableSizeMultiplier)
	require.NoError(t, dbSmallTable.Close())

	// 环境变量可覆盖自动倍率 1，且显式配置优先级最高。
	t.Setenv("CORE_BADGER_DEFAULT_TABLE_SIZE_MULTIPLIER", "4")
	cfgEnv := DefaultProductionConfig(t.TempDir())
	cfgEnv.EnableLogger = false
	cfgEnv.SyncWrites = false
	cfgEnv.BaseTableSize = 16 << 20
	dbEnv, err := NewBadgerDBWithConfig[compressionTestItem](cfgEnv)
	require.NoError(t, err)
	require.Equal(t, 4, dbEnv.db.Opts().TableSizeMultiplier)
	require.NoError(t, dbEnv.Close())

	cfgExplicit := DefaultProductionConfig(t.TempDir())
	cfgExplicit.EnableLogger = false
	cfgExplicit.SyncWrites = false
	cfgExplicit.BaseTableSize = 16 << 20
	cfgExplicit.TableSizeMultiplier = 3
	cfgExplicit.BaseLevelSize = 32 << 20
	require.NoError(t, cfgExplicit.Validate())
	dbExplicit, err := NewBadgerDBWithConfig[compressionTestItem](cfgExplicit)
	require.NoError(t, err)
	require.Equal(t, 3, dbExplicit.db.Opts().TableSizeMultiplier)
	require.Equal(t, int64(32<<20), dbExplicit.db.Opts().BaseLevelSize)
	require.NoError(t, dbExplicit.Close())
}

func TestBadgerDefaultBlockCacheEnvCap(t *testing.T) {
	t.Setenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION", "")
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "16")

	// Default compressed DB gets 16 MiB cap instead of Badger's 256 MiB default.
	cfg := DefaultProductionConfig(t.TempDir())
	cfg.EnableLogger = false
	cfg.SyncWrites = false
	db, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	require.Equal(t, int64(16<<20), db.db.Opts().BlockCacheSize)
	require.NoError(t, db.Close())

	// Explicit BlockCacheSize takes precedence over CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB.
	explicit := DefaultProductionConfig(t.TempDir())
	explicit.EnableLogger = false
	explicit.SyncWrites = false
	explicit.BlockCacheSize = 32 << 20
	dbExplicit, err := NewBadgerDBWithConfig[compressionTestItem](explicit)
	require.NoError(t, err)
	require.Equal(t, int64(32<<20), dbExplicit.db.Opts().BlockCacheSize)
	require.NoError(t, dbExplicit.Close())

	// Explicit DisableBlockCache + DisableCompression still yields 0.
	disabled := DefaultProductionConfig(t.TempDir())
	disabled.EnableLogger = false
	disabled.SyncWrites = false
	disabled.DisableCompression = true
	disabled.DisableBlockCache = true
	dbDisabled, err := NewBadgerDBWithConfig[compressionTestItem](disabled)
	require.NoError(t, err)
	require.Equal(t, int64(0), dbDisabled.db.Opts().BlockCacheSize)
	require.NoError(t, dbDisabled.Close())

	// Out-of-range values are ignored cleanly without panic.
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "0")
	ignored := DefaultProductionConfig(t.TempDir())
	ignored.EnableLogger = false
	ignored.SyncWrites = false
	dbIgnored, err := NewBadgerDBWithConfig[compressionTestItem](ignored)
	require.NoError(t, err)
	require.Greater(t, dbIgnored.db.Opts().BlockCacheSize, int64(16<<20))
	require.NoError(t, dbIgnored.Close())
}

func TestBadgerDefaultDisableCompressionEnv(t *testing.T) {
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "")
	t.Setenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION", " TRUE ")

	// 默认禁用压缩且未配置 BlockCache 时，同时将 BlockCacheSize 归零以避免 256MiB z.Calloc。
	dir := t.TempDir()
	cfg := DefaultProductionConfig(dir)
	cfg.EnableLogger = false
	cfg.SyncWrites = false
	db, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	require.Equal(t, options.None, db.db.Opts().Compression)
	require.Equal(t, int64(0), db.db.Opts().BlockCacheSize)
	require.NoError(t, db.Set("k1", &compressionTestItem{Key: "k1", Payload: "v1"}, 0))
	require.NoError(t, db.Close())

	reopened, err := NewBadgerDBWithConfig[compressionTestItem](cfg)
	require.NoError(t, err)
	got, err := reopened.Get("k1")
	require.NoError(t, err)
	require.Equal(t, "v1", got.Payload)
	require.NoError(t, reopened.Close())

	// 显式 BlockCacheSize 优先级高于环境变量默认归零。
	explicit := DefaultProductionConfig(t.TempDir())
	explicit.EnableLogger = false
	explicit.SyncWrites = false
	explicit.BlockCacheSize = 16 << 20
	dbExplicit, err := NewBadgerDBWithConfig[compressionTestItem](explicit)
	require.NoError(t, err)
	require.Equal(t, options.None, dbExplicit.db.Opts().Compression)
	require.Equal(t, int64(16<<20), dbExplicit.db.Opts().BlockCacheSize)
	require.NoError(t, dbExplicit.Close())

	// CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB 在未显式 DisableBlockCache 时仍生效；DisableBlockCache=true 仍归零。
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "16")
	envCacheCfg := DefaultProductionConfig(t.TempDir())
	envCacheCfg.EnableLogger = false
	envCacheCfg.SyncWrites = false
	dbEnvCache, err := NewBadgerDBWithConfig[compressionTestItem](envCacheCfg)
	require.NoError(t, err)
	require.Equal(t, options.None, dbEnvCache.db.Opts().Compression)
	require.Equal(t, int64(16<<20), dbEnvCache.db.Opts().BlockCacheSize)
	require.NoError(t, dbEnvCache.Close())

	envCacheCfg.Path = t.TempDir()
	envCacheCfg.DisableBlockCache = true
	dbDisabledCache, err := NewBadgerDBWithConfig[compressionTestItem](envCacheCfg)
	require.NoError(t, err)
	require.Equal(t, options.None, dbDisabledCache.db.Opts().Compression)
	require.Equal(t, int64(0), dbDisabledCache.db.Opts().BlockCacheSize)
	require.NoError(t, dbDisabledCache.Close())

	// 非 true 值不启用默认禁用压缩，保持默认压缩与 32MiB BlockCache。
	t.Setenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB", "")
	t.Setenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION", "false")
	defaultCfg := DefaultProductionConfig(t.TempDir())
	defaultCfg.EnableLogger = false
	defaultCfg.SyncWrites = false
	dbDefault, err := NewBadgerDBWithConfig[compressionTestItem](defaultCfg)
	require.NoError(t, err)
	require.NotEqual(t, options.None, dbDefault.db.Opts().Compression)
	require.Equal(t, int64(32<<20), dbDefault.db.Opts().BlockCacheSize)
	require.NoError(t, dbDefault.Close())
}
