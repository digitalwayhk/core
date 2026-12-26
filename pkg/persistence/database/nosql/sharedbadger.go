// 本文件实现共享 Badger 持久队列、写回注册、限流信号量与关闭控制。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

// IMaxConcurrencyHint 由支持连接池的 DB 适配器实现，提示允许的最大并发数
type IMaxConcurrencyHint interface {
	GetMaxOpenConns() int
}

// IActionCloner 由支持并发安全 clone 的 adapter 实现。
// 对于有状态的 adapter（如 MySQL，事务状态挂在实例字段），
// 多个 goroutine 并发调用 Transaction/Insert/Commit 会导致 m.tx 竞争。
// Clone() 应返回一个共享连接池但拥有独立事务状态的新实例。
type IActionCloner interface {
	Clone() types.IDataAction
}

// ISyncPoolKeyProvider 由能根据模型路由结果给出真实连接池标识的 adapter 实现。
// 用于让 sync semaphore 的作用域与底层连接池保持一致，而不是绑定到 adapter 实例指针。
type ISyncPoolKeyProvider interface {
	GetSyncPoolKey(data interface{}) string
}

// adapterSemasMu 保护 adapterSemas 的并发访问
var adapterSemasMu sync.Mutex

// poolSemasMu 保护 poolSemas 的并发访问
var poolSemasMu sync.Mutex

// adapterSemas 以 adapter 指针值为键，持有各连接池的并发信号量。
// 仅作为无法识别真实连接池时的退化方案使用。
var adapterSemas = map[uintptr]chan struct{}{}

// poolSemas 以真实连接池标识为键，持有各连接池的并发信号量。
var poolSemas = map[string]chan struct{}{}

func getActionConcurrency(action types.IDataAction) int {
	concurrency := 8
	if hint, ok := action.(IMaxConcurrencyHint); ok {
		if n := hint.GetMaxOpenConns(); n > 0 {
			concurrency = n * 3 / 4
			if concurrency < 1 {
				concurrency = 1
			}
		}
	}
	return concurrency
}

// getOrCreateAdapterSema 为 action 对应的连接池返回（或创建）专属信号量。
// 容量 = MaxOpenConns × 75%；若 adapter 未实现 IMaxConcurrencyHint 或 MaxOpenConns=0，默认 8。
func getOrCreateAdapterSema(action types.IDataAction) chan struct{} {
	v := reflect.ValueOf(action)
	if v.Kind() != reflect.Ptr || v.IsNil() {
		// 非指针或空 adapter：退化为独立信号量
		return make(chan struct{}, 8)
	}
	ptr := v.Pointer()

	adapterSemasMu.Lock()
	defer adapterSemasMu.Unlock()
	if sema, ok := adapterSemas[ptr]; ok {
		return sema
	}
	concurrency := getActionConcurrency(action)
	sema := make(chan struct{}, concurrency)
	adapterSemas[ptr] = sema
	return sema
}

func getOrCreatePoolSema(poolKey string, concurrency int) chan struct{} {
	if poolKey == "" {
		return nil
	}

	poolSemasMu.Lock()
	defer poolSemasMu.Unlock()
	if sema, ok := poolSemas[poolKey]; ok {
		return sema
	}
	if concurrency < 1 {
		concurrency = 1
	}
	sema := make(chan struct{}, concurrency)
	poolSemas[poolKey] = sema
	return sema
}

func getSyncSema(action types.IDataAction, data interface{}) chan struct{} {
	if provider, ok := action.(ISyncPoolKeyProvider); ok {
		if poolKey := provider.GetSyncPoolKey(data); poolKey != "" {
			return getOrCreatePoolSema(poolKey, getActionConcurrency(action))
		}
	}
	return getOrCreateAdapterSema(action)
}

type OpType string

const (
	OpInsert OpType = "insert"
	OpUpdate OpType = "update"
	OpDelete OpType = "delete" //  删除操作
)

var (
	ErrUnsafeWriteBehindConfig = errors.New("unsafe write-behind config")
	ErrWriteBehindTTL          = errors.New("write-behind entries cannot use ttl")
	// ErrWriteBehindAlreadyBound 表示当前 PrefixedBadgerDB 已绑定写回目标，拒绝静默替换。
	ErrWriteBehindAlreadyBound = errors.New("write-behind target already bound")
)

type PendingSyncError struct {
	Prefix string
	Count  int
}

func (e *PendingSyncError) Error() string {
	return fmt.Sprintf("write-behind 关闭时仍有待同步数据 [prefix=%s, pending=%d]", e.Prefix, e.Count)
}

// syncQueueKeyPrefix 同步队列索引前缀。
// 写入 IsSynced=false 的数据时，同时在 \x00sq:{dataKey} 写入一个空值条目；
// 同步成功后删除该条目。getUnsyncedBatch 仅扫描此前缀，复杂度从 O(N) 降为 O(K)。
const syncQueueKeyPrefix = "\x00sq:"

func (p *PrefixedBadgerDB[T]) syncQueuePrefix() string {
	if p.sqPrefix != "" {
		return p.sqPrefix
	}
	return syncQueueKeyPrefix + p.prefix
}

func (p *PrefixedBadgerDB[T]) syncQueueKey(dataKey string) string {
	return syncQueueKeyPrefix + dataKey
}

func (p *PrefixedBadgerDB[T]) dataKeyFromSyncQueueKey(sqKey string) string {
	return sqKey[len(syncQueueKeyPrefix):]
}

// SyncQueueItem 同步队列项（包装数据）
type SyncQueueItem[T types.IModel] struct {
	Key       string    `json:"key"`
	Item      *T        `json:"item,omitempty"`
	Op        OpType    `json:"op"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	IsSynced  bool      `json:"is_synced"`
	HandedOff bool      `json:"handed_off,omitempty"` // 仅表示应用持久接管，不等于远端同步或业务APPLIED
	SyncedAt  time.Time `json:"synced_at,omitempty"`
	IsDeleted bool      `json:"is_deleted"`
	DeletedAt time.Time `json:"deleted_at,omitempty"`
	// fromSyncQueue 只由 getUnsyncedBatch 在内存中设置，不持久化。
	// syncBatch 用它区分真实队列快照与底层单测直接构造的合成项。
	fromSyncQueue bool                `json:"-"`
	readProof     *syncQueueReadProof `json:"-"` // 仅真实选批已完整解码的当前原件；随本批释放，不持久化。
	scanGen       uint64              `json:"-"`
	scanSQKey     string              `json:"-"`
}

type syncAfterDeleteCandidate[T types.IModel] struct {
	Key       string
	Item      *T
	UpdatedAt time.Time
}

const (
	syncAfterDeleteBatchSize    = 128
	syncAfterDeleteTxnChunkSize = 64
	syncAfterDeleteCoalesce     = 25 * time.Millisecond
	syncAfterDeleteQueueStep    = 256
	syncAfterDeleteSlowBatch    = 500 * time.Millisecond
	syncKeyLockStripeCount      = 256
)

// PrefixedBadgerDB 带前缀的共享 BadgerDB
type PrefixedBadgerDB[T types.IModel] struct {
	localConfirmationLimit int // facade确认固定小块，避免波次空隙放大；不按业务身份分锁。

	localSubmit             func(func() error) error                // 显式有界store复用现有BatchCommitter，绑定前设置，之后不变。
	localConfirmationSubmit func(*writeBehindConfirmation[T]) error // 独立组结果仍进入同FIFO，绑定前设置。
	plainConfirmSubmit      func(*plainWriteBehindConfirmation) error

	manager                 *SharedBadgerManager
	prefix                  string // "user:", "order:", "product:"
	sqPrefix                string // 预构建 "\x00sq:" + prefix，避免热路径重复拼接
	dispositionPrefixCached string // 预构建 "\x00wb2:" + sha256(prefix) + ":"，避免热路径重复哈希

	syncDB         bool
	syncList       *entity.ModelList[T]
	syncTarget     WriteBehindTarget[T]
	disposition    *writeBehindDispositionRuntime[T]
	localStorageMu sync.Mutex // 当未启用 disposition 时串行本 prefix 本地写事务
	syncBindErr    error
	syncLock       sync.RWMutex
	syncMutex      sync.Mutex
	syncInProgress bool
	syncExecMu     sync.Mutex // 默认串行整轮；显式独立组仅跨选批/预留及历史维护，确认由原FIFO/本地事务保护
	syncKeyLocks   [syncKeyLockStripeCount]sync.RWMutex
	closeCh        chan struct{}
	syncTrigger    chan struct{} // 写入时立即触发同步，无需等待 ticker
	sadTrigger     chan struct{}
	wg             sync.WaitGroup
	syncOnce       sync.Once
	isAutoClean    bool
	sadOnce        sync.Once

	syncSema chan struct{} // 默认/兼容用信号量容量预览；真正同步时按目标连接池动态获取

	sadQueueOrder    []string
	sadQueueItems    map[string]syncAfterDeleteCandidate[T]
	sadQueueLogLevel int
	sadQueueMu       sync.Mutex

	// 待同步计数缓存（pendingCountAtomic 供高频背压无锁读取，与 pendingCountCache 同步维护）
	pendingCountCache  int
	pendingCountAtomic atomic.Int64
	pendingFirstAt     time.Time // 空闲后首条 pending 成功入队时间；历史积压为零
	pendingCountMutex  sync.RWMutex
	lastCountUpdate    time.Time

	// 同步队列单调恢复游标：跳过已确认删除的历史 tombstones，同时保证低 key 写入永不漏扫。
	sqCursorMu        sync.Mutex
	sqResumeKey       string
	sqPendingMinWrite string
	sqScanActive      bool
	sqCursorGen       uint64

	//  关闭状态控制
	closeOnce sync.Once
	closed    bool
	closeErr  error
	closeMu   sync.RWMutex

	syncMetricsMu        sync.RWMutex
	syncMetrics          SyncMetrics
	onSyncAfterDeleteMu  sync.RWMutex
	onSyncAfterDeleteFn  func(items []*T)
	onDispositionEventMu sync.RWMutex
	onDispositionEventFn func(WriteBehindDispositionEvent)
}

// SetOnWriteBehindDispositionEvent 注册失败处置停滞或暂停迁移成功提交后的脱敏回调。
// 回调在本地事务提交与存储互斥之外触发，必须轻量、非阻塞且不得同步重入 ForceSyncBatch/ForceSyncAll。
func (p *PrefixedBadgerDB[T]) SetOnWriteBehindDispositionEvent(fn func(WriteBehindDispositionEvent)) {
	if p == nil {
		return
	}
	p.onDispositionEventMu.Lock()
	p.onDispositionEventFn = fn
	p.onDispositionEventMu.Unlock()
}

// SetOnSyncAfterDelete 注册本地同步清理删键事务成功提交后的回调；仅在事务提交成功后触发。
func (p *PrefixedBadgerDB[T]) SetOnSyncAfterDelete(fn func(items []*T)) {
	if p == nil {
		return
	}
	p.onSyncAfterDeleteMu.Lock()
	p.onSyncAfterDeleteFn = fn
	p.onSyncAfterDeleteMu.Unlock()
}

// SyncMetrics 记录写后同步的真实收敛情况，与本地 Badger 提交 TPS 分开观察。
type SyncMetrics struct {
	// ForegroundLocal、ConfirmationLocal、MetadataLocal只统计本地事务，不含target/应用回调。
	ForegroundLocal   LocalTransactionMetrics
	ConfirmationLocal LocalTransactionMetrics
	MetadataLocal     LocalTransactionMetrics
	// TargetDuration为target累计耗时；不可与包含它的TotalDuration相加。
	TargetDuration time.Duration
	Attempts       uint64
	Failures       uint64
	SyncedItems    uint64
	MaxPending     int
	TotalDuration  time.Duration
	LastDuration   time.Duration
	LastSuccessAt  time.Time
	// DispositionPaused、DispositionUnknown、DispositionHandedOff 为 O(1) 原子维护的失败处置状态计数，
	// 口径与 GetWriteBehindDispositionMetrics 保持一致（未启用失败处置模式时为零）。
	DispositionPaused    int
	DispositionUnknown   int
	DispositionHandedOff int
}

// NewSharedBadgerDB 创建共享 BadgerDB 实例
func NewSharedBadgerDB[T types.IModel](basePath string, config ...BadgerDBConfig) (*PrefixedBadgerDB[T], error) {
	prefix := reflect.TypeOf((*T)(nil)).Elem().Name() + ":"
	manager, err := GetSharedManager(basePath, config...)
	if err != nil {
		return nil, err
	}

	db := &PrefixedBadgerDB[T]{
		manager:                 manager,
		prefix:                  prefix,
		sqPrefix:                syncQueueKeyPrefix + prefix,
		dispositionPrefixCached: "\x00wb2:" + dispositionHash(prefix) + ":",
		closeCh:                 make(chan struct{}),
		syncTrigger:             make(chan struct{}, 1),
		sadTrigger:              make(chan struct{}, 1),
		sadQueueItems:           make(map[string]syncAfterDeleteCandidate[T]),
	}
	if manager.config.SyncFlushThreshold > 0 || manager.config.WriteBehindFailure != nil {
		if err := db.initAdaptivePending(); err != nil {
			return nil, fmt.Errorf("初始化自适应同步 pending 失败: %w", err)
		}
	}
	manager.AddRef(prefix)
	db.startSyncAfterDeleteWorker()

	logx.Infof("共享BadgerDB实例已创建 [prefix=%s]", prefix)
	return db, nil
}

// generateKey 生成带前缀的 key
func (p *PrefixedBadgerDB[T]) generateKey(item *T) string {
	if item == nil {
		return ""
	}
	if localRowCode, ok := any(item).(types.ILocalRowCode); ok {
		return p.prefix + localRowCode.GetLocalKey()
	}
	if rowCode, ok := any(item).(types.IRowCode); ok {
		return p.prefix + rowCode.GetHash()
	}
	return ""
}

// EnableWriteBehind 使用 ModelList/IDataAction 兼容层启用远端写回。
// Deprecated: 业务热路径请使用 UseWriteBehind(target)。此方法仅为 ModelList/IDataAction 兼容层。
func (p *PrefixedBadgerDB[T]) EnableWriteBehind(list *entity.ModelList[T]) error {
	if list == nil {
		return fmt.Errorf("%w: sync list 不能为空", ErrUnsafeWriteBehindConfig)
	}
	if err := p.legacyDispositionCheck(); err != nil {
		return err
	}
	if err := p.validateWriteBehindConfig(); err != nil {
		return p.recordWriteBehindBindError(err)
	}

	p.syncLock.Lock()
	if p.syncDB {
		p.syncLock.Unlock()
		return fmt.Errorf("%w [prefix=%s]", ErrWriteBehindAlreadyBound, p.prefix)
	}
	p.syncDB = true
	p.syncList = list
	p.syncTarget = nil
	p.syncBindErr = nil

	// 绑定连接池信号量：以 adapter 指针为键，同一连接池的所有 prefix 共用同一信号量。
	if action := list.GetAction(); action != nil {
		p.syncSema = getOrCreateAdapterSema(action)
		logx.Infof("同步信号量已绑定 [prefix=%s, cap=%d]", p.prefix, cap(p.syncSema))
	}
	p.syncLock.Unlock()

	p.startWriteBehindWorker()
	return nil
}

// UseWriteBehind 使用可插拔 target 启用远端写回。
func (p *PrefixedBadgerDB[T]) UseWriteBehind(target WriteBehindTarget[T]) error {
	if target == nil {
		return fmt.Errorf("%w: write-behind target 不能为空", ErrUnsafeWriteBehindConfig)
	}
	if err := p.legacyDispositionCheck(); err != nil {
		return err
	}
	if err := p.validateWriteBehindConfig(); err != nil {
		return p.recordWriteBehindBindError(err)
	}

	p.syncLock.Lock()
	if p.syncDB {
		p.syncLock.Unlock()
		return fmt.Errorf("%w [prefix=%s]", ErrWriteBehindAlreadyBound, p.prefix)
	}
	p.syncDB = true
	p.syncList = nil
	p.syncTarget = target
	p.syncBindErr = nil
	p.syncLock.Unlock()

	p.startWriteBehindWorker()
	return nil
}

func (p *PrefixedBadgerDB[T]) validateWriteBehindConfig() error {
	config := p.manager.config
	if !config.SyncWrites {
		return fmt.Errorf("%w: sync_writes 必须为 true", ErrUnsafeWriteBehindConfig)
	}
	if !config.DetectConflicts {
		return fmt.Errorf("%w: detect_conflicts 必须为 true", ErrUnsafeWriteBehindConfig)
	}
	if config.CorruptionPolicy != CorruptionPolicyFail {
		return fmt.Errorf("%w: corruption_policy 必须为 %q", ErrUnsafeWriteBehindConfig, CorruptionPolicyFail)
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) startWriteBehindWorker() {
	if !p.manager.config.AutoSync {
		logx.Infof("共享DB自动同步未启用，等待手动触发 [prefix=%s]", p.prefix)
		return
	}
	p.syncOnce.Do(func() {
		p.wg.Add(1)
		go p.syncToOtherDB()
		logx.Infof("共享DB自动同步已启动 [prefix=%s]", p.prefix)
	})
	// 兼容解绑后再次绑定：已有 worker 不会再次启动，但必须重新检查保留的 pending。
	if p.manager.config.SyncFlushThreshold > 0 {
		p.triggerSync()
	}
}

func (p *PrefixedBadgerDB[T]) recordWriteBehindBindError(err error) error {
	p.syncLock.Lock()
	p.syncDB = false
	p.syncList = nil
	p.syncTarget = nil
	p.syncBindErr = err
	p.syncLock.Unlock()
	return err
}

func (p *PrefixedBadgerDB[T]) writeBehindBindError() error {
	p.syncLock.RLock()
	defer p.syncLock.RUnlock()
	return p.syncBindErr
}

// SetSyncDB 保留旧签名以兼容下游。
// Deprecated: 使用 EnableWriteBehind 获取绑定错误。
func (p *PrefixedBadgerDB[T]) SetSyncDB(list *entity.ModelList[T]) {
	if p.disposition != nil {
		logx.Errorw("write_behind_disposition_unbind_rejected")
		return
	}
	if list == nil {
		p.syncLock.Lock()
		p.syncDB = false
		p.syncList = nil
		p.syncTarget = nil
		p.syncBindErr = nil
		p.syncLock.Unlock()
		return
	}
	if err := p.EnableWriteBehind(list); err != nil {
		logx.Errorw("write_behind_bind_rejected", logx.Field("prefix", p.prefix), logx.Field("error", err))
	}
}

// Close 关闭实例
func (p *PrefixedBadgerDB[T]) Close() error {
	return p.CloseWithTimeout(30*time.Second, 10*time.Second)
}

// CloseWithTimeout 带超时的关闭实例
func (p *PrefixedBadgerDB[T]) CloseWithTimeout(waitTimeout, syncTimeout time.Duration) error {
	//  使用 sync.Once 确保只关闭一次
	p.closeOnce.Do(func() {
		// 标记为已关闭
		p.closeMu.Lock()
		p.closed = true
		p.closeMu.Unlock()

		// 关闭 channel，通知 goroutine 退出
		close(p.closeCh)
		if p.disposition != nil {
			p.disposition.causes.close()
			p.disposition.cancel()
		}

		//  等待 goroutine 退出（带超时）
		done := make(chan struct{})
		go func() {
			p.wg.Wait()
			close(done)
		}()

		var dispositionWaitErr error
		select {
		case <-done:
			logx.Infof("后台同步 goroutine 已退出 [prefix=%s]", p.prefix)
		case <-time.After(waitTimeout):
			if p.disposition != nil {
				dispositionWaitErr = ErrWriteBehindDispositionCloseTimeout
			}
			logx.Errorf("等待后台 goroutine 退出超时（%v），强制关闭 [prefix=%s]", waitTimeout, p.prefix)

			//  检查是否还在同步中
			p.syncMutex.Lock()
			if p.syncInProgress {
				logx.Errorf("检测到正在进行的同步操作（等待最多 %v）[prefix=%s]", syncTimeout, p.prefix)

				// 等待同步完成或超时
				syncDone := make(chan struct{})
				go func() {
					for p.syncInProgress {
						time.Sleep(100 * time.Millisecond)
					}
					close(syncDone)
				}()

				select {
				case <-syncDone:
					logx.Infof("同步操作已完成 [prefix=%s]", p.prefix)
				case <-time.After(syncTimeout):
					logx.Errorf("等待同步完成超时（%v），强制退出 [prefix=%s]", syncTimeout, p.prefix)
				}
			}
			p.syncMutex.Unlock()
		}

		var closeErrors []error
		if dispositionWaitErr != nil {
			closeErrors = append(closeErrors, dispositionWaitErr)
		}
		if bindErr := p.writeBehindBindError(); bindErr != nil {
			closeErrors = append(closeErrors, bindErr)
		}
		pending, err := p.GetPendingSyncCount()
		if err != nil {
			closeErrors = append(closeErrors, fmt.Errorf("读取关闭积压失败 [prefix=%s]: %w", p.prefix, err))
		} else if pending > 0 {
			closeErrors = append(closeErrors, &PendingSyncError{Prefix: p.prefix, Count: pending})
			logx.Errorw("write_behind_close_pending",
				logx.Field("prefix", p.prefix),
				logx.Field("pending", pending),
			)
		}

		p.closeMu.Lock()
		p.closeErr = errors.Join(closeErrors...)
		p.closeMu.Unlock()

		// 移除管理器引用
		p.manager.RemoveRef(p.prefix)

		logx.Infof("共享BadgerDB实例已关闭 [prefix=%s]", p.prefix)
	})

	p.closeMu.RLock()
	defer p.closeMu.RUnlock()
	return p.closeErr
}

// IsClosed 检查实例是否已关闭
func (p *PrefixedBadgerDB[T]) IsClosed() bool {
	p.closeMu.RLock()
	defer p.closeMu.RUnlock()
	return p.closed
}

// ForceSyncAll 强制同步所有待同步数据（阻塞式）
func (p *PrefixedBadgerDB[T]) ForceSyncAll() error {
	_, err := p.ForceSyncAllContext(context.Background())
	return err
}

// ForceSyncAsync 异步强制同步（不阻塞）
func (p *PrefixedBadgerDB[T]) ForceSyncAsync() {
	go func() {
		if err := p.ForceSyncAll(); err != nil {
			logx.Errorf("异步强制同步失败: %v", err)
		}
	}()
}

// GetSyncStatus 获取同步状态
func (p *PrefixedBadgerDB[T]) GetSyncStatus() SyncStatus {
	p.closeMu.RLock()
	defer p.closeMu.RUnlock()

	pendingCount, _ := p.GetPendingSyncCount()
	totalCount := p.getTotalCount()

	return SyncStatus{
		PendingCount:   pendingCount,
		TotalCount:     totalCount,
		SyncedCount:    totalCount - pendingCount,
		SyncInProgress: p.syncInProgress,
		IsClosed:       p.closed,
	}
}

// getTotalCount 获取总数据量
func (p *PrefixedBadgerDB[T]) getTotalCount() int {
	count := 0
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		prefix := []byte(p.prefix)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			count++
		}
		return nil
	})

	if err != nil {
		logx.Errorf("获取总数失败: %v", err)
		return 0
	}

	return count
}

// SyncStatus 同步状态
type SyncStatus struct {
	PendingCount   int  // 待同步数量
	TotalCount     int  // 总数据量
	SyncedCount    int  // 已同步数量
	SyncInProgress bool // 是否正在同步
	IsClosed       bool // 是否已关闭
}
