package nosql

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/badger/v4/options"
)

type CorruptionPolicy string

const (
	CorruptionPolicyFail       CorruptionPolicy = "fail"
	CorruptionPolicyResetCache CorruptionPolicy = "reset_cache"
)

// BadgerDBConfig BadgerDB 配置
type BadgerDBConfig struct {
	// 基础配置
	Path string `json:"path" yaml:"path"` // 数据库路径
	// CorruptionPolicy 控制检测到文件损坏时是否允许删除本地数据。
	// 默认 fail；只有确认 Badger 仅为可重建缓存时才能显式使用 reset_cache。
	CorruptionPolicy CorruptionPolicy `json:"corruption_policy" yaml:"corruption_policy"`

	// 性能模式
	Mode string `json:"mode" yaml:"mode"` // "production" 或 "fast"

	// BadgerDB 原生配置
	SyncWrites          bool  `json:"sync_writes" yaml:"sync_writes"`                     // 同步写入（默认 true）
	DetectConflicts     bool  `json:"detect_conflicts" yaml:"detect_conflicts"`           // 检测冲突（默认 true）
	NumCompactors       int   `json:"num_compactors" yaml:"num_compactors"`               // 压缩器数量（默认 4）
	ValueLogFileSize    int64 `json:"value_log_file_size" yaml:"value_log_file_size"`     // ValueLog 文件大小（默认 128MB）
	MemTableSize        int64 `json:"mem_table_size" yaml:"mem_table_size"`               // MemTable 大小（默认 64MB）
	NumLevelZeroTables  int   `json:"num_level_zero_tables" yaml:"num_level_zero_tables"` // L0 表数量（默认 4）
	NumLevelZeroStall   int   `json:"num_level_zero_stall" yaml:"num_level_zero_stall"`   // L0 阻塞数量（默认 8）
	ValueThreshold      int64 `json:"value_threshold" yaml:"value_threshold"`             // 值阈值（默认 1024）
	EnableLogger        bool  `json:"enable_logger" yaml:"enable_logger"`                 // 启用日志（默认 true）
	DisableCompression  bool  `json:"disable_compression" yaml:"disable_compression"`     // 禁用 BadgerDB Snappy/ZSTD 压缩（默认 false）
	NumMemtables        int   `json:"num_memtables" yaml:"num_memtables"`                 // MemTable 数量（0=沿用 Badger 默认）
	BaseTableSize       int64 `json:"base_table_size" yaml:"base_table_size"`             // L0 基础 SSTable 大小（0=沿用 Badger 默认）
	TableSizeMultiplier int   `json:"table_size_multiplier" yaml:"table_size_multiplier"` // 每层 SSTable 大小倍率（0=自动或沿用 Badger 默认）
	BaseLevelSize       int64 `json:"base_level_size" yaml:"base_level_size"`             // L1 基础大小（0=沿用 Badger 默认）
	BlockCacheSize      int64 `json:"block_cache_size" yaml:"block_cache_size"`           // BlockCache 大小（0=未显式指定）
	IndexCacheSize      int64 `json:"index_cache_size" yaml:"index_cache_size"`           // IndexCache 大小（0=未显式指定）
	DisableBlockCache   bool  `json:"disable_block_cache" yaml:"disable_block_cache"`     // 仅在 DisableCompression=true 时显式禁用 BlockCache
	DisableIndexCache   bool  `json:"disable_index_cache" yaml:"disable_index_cache"`     // 显式禁用 IndexCache

	// 同步配置
	AutoSync                     bool                          `json:"auto_sync" yaml:"auto_sync"`                                                                 // 是否自动同步到其他DB（默认 false）
	WriteBehindFailure           *WriteBehindFailurePolicy     `json:"write_behind_failure,omitempty" yaml:"write_behind_failure,omitempty"`                       // 显式有界失败处置；nil保留旧模式，必须绑定应用handler
	WriteBehindTerminalRetention *WriteBehindTerminalRetention `json:"write_behind_terminal_retention,omitempty" yaml:"write_behind_terminal_retention,omitempty"` // 额外终态审计载荷预算；nil不保留
	SyncInterval                 time.Duration                 `json:"sync_interval" yaml:"sync_interval"`                                                         // 同步间隔（默认 1s）
	SyncBatchSize                int                           `json:"sync_batch_size" yaml:"sync_batch_size"`                                                     // 单轮同步批次及 ForceSyncBatch 硬上限（默认 1000）
	SyncMinInterval              time.Duration                 `json:"sync_min_interval" yaml:"sync_min_interval"`                                                 // 最小同步间隔（默认 1s）
	SyncMaxInterval              time.Duration                 `json:"sync_max_interval" yaml:"sync_max_interval"`                                                 // 最大同步间隔（默认 10s）
	SyncBatchDelay               time.Duration                 `json:"sync_batch_delay" yaml:"sync_batch_delay"`                                                   // 旧模式每轮收集等待；共享默认 100ms，生产/快速默认零
	SyncFlushThreshold           int                           `json:"sync_flush_threshold" yaml:"sync_flush_threshold"`                                           // 自适应提前提交的不同 pending 条数；新增三字段全零保持旧模式
	SyncMaxCollectDelay          time.Duration                 `json:"sync_max_collect_delay" yaml:"sync_max_collect_delay"`                                       // 自适应空闲后首条 pending 的最长主动收集等待
	SyncBacklogDrainDelay        time.Duration                 `json:"sync_backlog_drain_delay" yaml:"sync_backlog_drain_delay"`                                   // 自适应有确认进展的积压间隔；零表示立即继续，零确认仍退避
	SyncMaxConcurrency           int                           `json:"sync_max_concurrency" yaml:"sync_max_concurrency"`                                           // 预留字段：共享模式当前未接线；当前并发度由 adapter 的 GetMaxOpenConns 推导
	DeferredDeletePollInterval   time.Duration                 `json:"deferred_delete_poll_interval" yaml:"deferred_delete_poll_interval"`                         // 本地延迟删除轮询间隔（默认 5s）

	// 清理配置
	AutoCleanup     bool          `json:"auto_cleanup" yaml:"auto_cleanup"`         // 预留字段：共享模式当前未按该开关/阈值执行自动清理
	CleanupInterval time.Duration `json:"cleanup_interval" yaml:"cleanup_interval"` // 预留字段：共享模式当前未使用该周期配置
	KeepDuration    time.Duration `json:"keep_duration" yaml:"keep_duration"`       // 预留字段：共享模式当前未使用该保留时长配置
	SizeThreshold   int64         `json:"size_threshold" yaml:"size_threshold"`     // 预留字段：共享模式当前未使用该容量阈值配置

	// GC 配置
	GCInterval     time.Duration `json:"gc_interval" yaml:"gc_interval"`           // GC 间隔（默认 5min）
	GCDiscardRatio float64       `json:"gc_discard_ratio" yaml:"gc_discard_ratio"` // GC 丢弃比例（默认 0.5）

	// 磁盘同步配置（Fast 模式）
	PeriodicSync         bool          `json:"periodic_sync" yaml:"periodic_sync"`                   // 是否定期同步到磁盘（默认 false）
	PeriodicSyncInterval time.Duration `json:"periodic_sync_interval" yaml:"periodic_sync_interval"` // 磁盘同步间隔（默认 1s）
}

// DefaultProductionConfig 生产环境默认配置
func DefaultProductionConfig(path string) BadgerDBConfig {
	return BadgerDBConfig{
		// 基础配置
		Path:             path,
		Mode:             "production",
		CorruptionPolicy: CorruptionPolicyFail,

		// BadgerDB 配置
		SyncWrites:         true,
		DetectConflicts:    true,
		NumCompactors:      2,
		ValueLogFileSize:   64 << 20, // 64MB：避免 1MB 小文件频密旋转和 VLog GC 饥饿
		MemTableSize:       16 << 20, // 16MB：减小 flush 批次，降低 CPU 峰值
		NumLevelZeroTables: 4,
		NumLevelZeroStall:  8,
		ValueThreshold:     1 << 16, // 64KB：TaskRecord(<5KB) 走 LSM，不进 vlog
		EnableLogger:       true,

		// 同步配置
		AutoSync:                   false,
		SyncInterval:               1 * time.Second,
		SyncBatchSize:              1000,
		SyncMinInterval:            1 * time.Second,
		SyncMaxInterval:            10 * time.Second,
		DeferredDeletePollInterval: 5 * time.Second,

		// 清理配置
		AutoCleanup:     false,
		CleanupInterval: 1 * time.Hour,
		KeepDuration:    24 * time.Hour,
		SizeThreshold:   1 << 30, // 1GB

		// GC 配置
		GCInterval:     20 * time.Second,
		GCDiscardRatio: 0.5,

		// 磁盘同步配置
		PeriodicSync:         false,
		PeriodicSyncInterval: 500 * time.Millisecond,
	}
}

// DefaultFastConfig 快速模式默认配置
func DefaultFastConfig(path string) BadgerDBConfig {
	return BadgerDBConfig{
		// 基础配置
		Path:             path,
		Mode:             "fast",
		CorruptionPolicy: CorruptionPolicyFail,

		// BadgerDB 配置
		SyncWrites:         false,
		DetectConflicts:    false,
		NumCompactors:      2,
		ValueLogFileSize:   1 << 20, // 1MB：BadgerDB 最小值
		MemTableSize:       8 << 20, // 8MB
		NumLevelZeroTables: 2,
		NumLevelZeroStall:  4,
		ValueThreshold:     1 << 16, // 64KB：值走 LSM，不进 vlog
		EnableLogger:       false,

		// 同步配置
		AutoSync:                   false,
		SyncInterval:               1 * time.Second,
		SyncBatchSize:              1000,
		SyncMinInterval:            500 * time.Millisecond,
		SyncMaxInterval:            5 * time.Second,
		DeferredDeletePollInterval: 5 * time.Second,

		// 清理配置
		AutoCleanup:     false,
		CleanupInterval: 30 * time.Minute,
		KeepDuration:    12 * time.Hour,
		SizeThreshold:   512 << 20, // 512MB

		// GC 配置
		GCInterval:     10 * time.Minute,
		GCDiscardRatio: 0.5,

		// 磁盘同步配置
		PeriodicSync:         true,
		PeriodicSyncInterval: 500 * time.Millisecond,
	}
}

// Validate 验证配置
func (c *BadgerDBConfig) Validate() error {
	if c.WriteBehindTerminalRetention != nil && (c.WriteBehindFailure == nil || c.WriteBehindTerminalRetention.Validate() != nil) {
		return ErrWriteBehindDisposition
	}
	if c.WriteBehindFailure != nil {
		if err := c.WriteBehindFailure.Validate(); err != nil {
			return err
		}
	}
	if c.Path == "" {
		return fmt.Errorf("path 不能为空")
	}
	if c.CorruptionPolicy == "" {
		c.CorruptionPolicy = CorruptionPolicyFail
	}
	if c.CorruptionPolicy != CorruptionPolicyFail && c.CorruptionPolicy != CorruptionPolicyResetCache {
		return fmt.Errorf("corruption_policy=%q 无效，仅支持 %q 或 %q", c.CorruptionPolicy, CorruptionPolicyFail, CorruptionPolicyResetCache)
	}

	if c.SyncBatchSize <= 0 {
		c.SyncBatchSize = 1000
	}
	if c.SyncFlushThreshold != 0 || c.SyncMaxCollectDelay != 0 || c.SyncBacklogDrainDelay != 0 {
		if c.SyncFlushThreshold <= 0 || c.SyncFlushThreshold > c.SyncBatchSize || c.SyncMaxCollectDelay <= 0 || c.SyncBacklogDrainDelay < 0 {
			return fmt.Errorf("自适应同步要求 0 < sync_flush_threshold <= sync_batch_size、sync_max_collect_delay > 0、sync_backlog_drain_delay >= 0")
		}
	}

	if c.SyncMinInterval <= 0 {
		c.SyncMinInterval = 1 * time.Second
	}

	if c.SyncMaxInterval <= 0 {
		c.SyncMaxInterval = 10 * time.Second
	}

	if c.DeferredDeletePollInterval <= 0 {
		c.DeferredDeletePollInterval = 5 * time.Second
	}

	if c.CleanupInterval <= 0 {
		c.CleanupInterval = 1 * time.Hour
	}

	if c.KeepDuration <= 0 {
		c.KeepDuration = 24 * time.Hour
	}

	if c.SizeThreshold <= 0 {
		c.SizeThreshold = 1 << 30 // 1GB
	}

	if c.GCInterval <= 0 {
		c.GCInterval = 5 * time.Minute
	}

	if c.GCDiscardRatio <= 0 || c.GCDiscardRatio > 1 {
		c.GCDiscardRatio = 0.5
	}
	if c.NumMemtables < 0 {
		return fmt.Errorf("num_memtables=%d 无效，必须 >= 0", c.NumMemtables)
	}
	if c.BaseTableSize < 0 {
		return fmt.Errorf("base_table_size=%d 无效，必须 >= 0", c.BaseTableSize)
	}
	if c.TableSizeMultiplier < 0 {
		return fmt.Errorf("table_size_multiplier=%d 无效，必须 >= 0", c.TableSizeMultiplier)
	}
	if c.BaseLevelSize < 0 {
		return fmt.Errorf("base_level_size=%d 无效，必须 >= 0", c.BaseLevelSize)
	}
	if c.BlockCacheSize < 0 {
		return fmt.Errorf("block_cache_size=%d 无效，必须 >= 0", c.BlockCacheSize)
	}
	if c.IndexCacheSize < 0 {
		return fmt.Errorf("index_cache_size=%d 无效，必须 >= 0", c.IndexCacheSize)
	}

	return nil
}

func shouldResetCorruptedCache(config BadgerDBConfig) bool {
	return config.CorruptionPolicy == CorruptionPolicyResetCache
}

func defaultBadgerBlockCacheBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("CORE_BADGER_DEFAULT_BLOCK_CACHE_MIB"))
	if raw == "" {
		return 0
	}
	mib, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || mib < 1 || mib > 256 {
		return 0
	}
	return mib << 20
}

func defaultBadgerDisableCompression() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("CORE_BADGER_DEFAULT_DISABLE_COMPRESSION")), "true")
}

func defaultBadgerTableSizeMultiplier() int {
	raw := strings.TrimSpace(os.Getenv("CORE_BADGER_DEFAULT_TABLE_SIZE_MULTIPLIER"))
	if raw == "" {
		return 0
	}
	mult, err := strconv.Atoi(raw)
	if err != nil || mult < 1 || mult > 10 {
		return 0
	}
	return mult
}

func applyBadgerTuningOptions(opts badger.Options, cfg BadgerDBConfig) badger.Options {
	if cfg.NumMemtables > 0 {
		opts = opts.WithNumMemtables(cfg.NumMemtables)
	}
	if cfg.BaseTableSize > 0 {
		opts = opts.WithBaseTableSize(cfg.BaseTableSize)
	}
	if cfg.TableSizeMultiplier > 0 {
		opts.TableSizeMultiplier = cfg.TableSizeMultiplier
	} else if mult := defaultBadgerTableSizeMultiplier(); mult > 0 {
		opts.TableSizeMultiplier = mult
	} else if cfg.BaseTableSize >= (8 << 20) {
		opts.TableSizeMultiplier = 1
	}
	if cfg.BaseLevelSize > 0 {
		opts = opts.WithBaseLevelSize(cfg.BaseLevelSize)
	}
	envDisableCompression := defaultBadgerDisableCompression()
	disableCompression := cfg.DisableCompression || envDisableCompression
	if disableCompression {
		opts = opts.WithCompression(options.None)
	}
	if cfg.BlockCacheSize > 0 {
		opts = opts.WithBlockCacheSize(cfg.BlockCacheSize)
	} else if cfg.DisableBlockCache && disableCompression {
		// Badger v4 panics when Compression != None and BlockCacheSize == 0.
		opts = opts.WithBlockCacheSize(0)
	} else if defaultCache := defaultBadgerBlockCacheBytes(); defaultCache > 0 {
		opts = opts.WithBlockCacheSize(defaultCache)
	} else if envDisableCompression {
		// 通过环境变量默认禁用压缩且未配置 BlockCache 时，一并禁用 BlockCache 以避免 256MiB z.Calloc。
		opts = opts.WithBlockCacheSize(0)
	} else if opts.Compression != options.None {
		// Badger 默认 BlockCacheSize=256MiB 过大；启用压缩且未显式配置时收口至 32MiB，避免大内存占用与 BlockCacheSize==0 panic。
		opts = opts.WithBlockCacheSize(32 << 20)
	}
	if cfg.IndexCacheSize > 0 {
		opts = opts.WithIndexCacheSize(cfg.IndexCacheSize)
	} else if cfg.DisableIndexCache {
		opts = opts.WithIndexCacheSize(0)
	}
	return opts
}
