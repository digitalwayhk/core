// 本文件实现共享 Badger 持久队列、可靠确认与同步后本地回收。
package nosql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/json"

	"github.com/dgraph-io/badger/v4"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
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

// ScanResult 分页扫描结果
type ScanResult[T types.IModel] struct {
	Items   []*T   `json:"items"`    // 数据列表
	LastKey string `json:"last_key"` // 最后一个 key（用于下次分页）
	HasMore bool   `json:"has_more"` // 是否还有更多数据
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

type syncQueueCursorState struct {
	gen           uint64
	scannedSQKeys []string
	preRemoved    map[string]bool
	limitSQKey    string
	finished      bool
}

func (c *syncQueueCursorState) finish(finishFn func(uint64, string), removedSQKeys map[string]bool) {
	if c == nil || c.finished {
		return
	}
	c.finished = true
	maxContiguous := ""
	for _, sqKey := range c.scannedSQKeys {
		if c.limitSQKey != "" && sqKey >= c.limitSQKey {
			break
		}
		if !(removedSQKeys[sqKey] || c.preRemoved[sqKey]) {
			break
		}
		maxContiguous = sqKey
	}
	finishFn(c.gen, maxContiguous)
}

func (c *syncQueueCursorState) cancel(finishFn func(uint64, string)) {
	if c == nil || c.finished {
		return
	}
	c.finished = true
	finishFn(c.gen, "")
}

func (p *PrefixedBadgerDB[T]) noteSyncQueueWrite(sqKey string) {
	if sqKey == "" {
		return
	}
	p.sqCursorMu.Lock()
	if p.sqResumeKey != "" && sqKey < p.sqResumeKey {
		p.sqResumeKey = sqKey
	}
	if p.sqScanActive && (p.sqPendingMinWrite == "" || sqKey < p.sqPendingMinWrite) {
		p.sqPendingMinWrite = sqKey
	}
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) resetSyncQueueCursor() {
	p.sqCursorMu.Lock()
	p.sqResumeKey = ""
	p.sqPendingMinWrite = ""
	p.sqScanActive = false
	p.sqCursorGen++
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) beginSyncQueueScan() (seekKey string, gen uint64) {
	sqPrefix := p.syncQueuePrefix()
	p.sqCursorMu.Lock()
	p.sqCursorGen++
	gen = p.sqCursorGen
	p.sqScanActive = true
	p.sqPendingMinWrite = ""
	seekKey = p.sqResumeKey
	if seekKey < sqPrefix {
		seekKey = sqPrefix
	}
	p.sqCursorMu.Unlock()
	return seekKey, gen
}

func (p *PrefixedBadgerDB[T]) noteSyncQueueWrapAround(gen uint64, firstSQKey string) {
	if firstSQKey == "" {
		return
	}
	p.sqCursorMu.Lock()
	if p.sqCursorGen == gen && (p.sqResumeKey == "" || firstSQKey < p.sqResumeKey) {
		p.sqResumeKey = firstSQKey
	}
	p.sqCursorMu.Unlock()
}

func (p *PrefixedBadgerDB[T]) isScanActiveForGen(gen uint64) bool {
	if gen == 0 {
		return false
	}
	p.sqCursorMu.Lock()
	active := p.sqScanActive && p.sqCursorGen == gen
	p.sqCursorMu.Unlock()
	return active
}

func (p *PrefixedBadgerDB[T]) finishSyncQueueScan(gen uint64, maxContiguousRemovedSQKey string) {
	p.sqCursorMu.Lock()
	if p.sqCursorGen == gen && p.sqScanActive {
		if maxContiguousRemovedSQKey != "" {
			nextResume := maxContiguousRemovedSQKey + "\x00"
			if p.sqPendingMinWrite != "" && p.sqPendingMinWrite < nextResume {
				nextResume = p.sqPendingMinWrite
			}
			p.sqResumeKey = nextResume
		}
		p.sqScanActive = false
		p.sqPendingMinWrite = ""
	}
	p.sqCursorMu.Unlock()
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

	manager  *SharedBadgerManager
	prefix   string // "user:", "order:", "product:"
	sqPrefix string // 预构建 "\x00sq:" + prefix，避免热路径重复拼接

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

	// 待同步计数缓存
	pendingCountCache int
	pendingFirstAt    time.Time // 空闲后首条 pending 成功入队时间；历史积压为零
	pendingCountMutex sync.RWMutex
	lastCountUpdate   time.Time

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

	syncMetricsMu       sync.RWMutex
	syncMetrics         SyncMetrics
	onSyncAfterDeleteMu sync.RWMutex
	onSyncAfterDeleteFn func(items []*T)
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
}

// NewSharedBadgerDB 创建共享 BadgerDB 实例
func NewSharedBadgerDB[T types.IModel](basePath string, config ...BadgerDBConfig) (*PrefixedBadgerDB[T], error) {
	prefix := reflect.TypeOf((*T)(nil)).Elem().Name() + ":"
	manager, err := GetSharedManager(basePath, config...)
	if err != nil {
		return nil, err
	}

	db := &PrefixedBadgerDB[T]{
		manager:       manager,
		prefix:        prefix,
		sqPrefix:      syncQueueKeyPrefix + prefix,
		closeCh:       make(chan struct{}),
		syncTrigger:   make(chan struct{}, 1),
		sadTrigger:    make(chan struct{}, 1),
		sadQueueItems: make(map[string]syncAfterDeleteCandidate[T]),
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

// Set 写入数据
func (p *PrefixedBadgerDB[T]) Set(item *T, ttl time.Duration, fn ...func(wrapper *SyncQueueItem[T])) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if err := p.writeBehindBindError(); err != nil {
		return err
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()
	if needSync && ttl > 0 {
		return fmt.Errorf("%w [prefix=%s]", ErrWriteBehindTTL, p.prefix)
	}

	data, err := p.setItem(key, needSync, item, fn...)
	if err != nil {
		return err
	}
	queueCreated := false
	sqKey := ""
	if needSync {
		sqKey = p.syncQueueKey(key)
	}
	err = p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		queueCreated = false
		entry := badger.NewEntry([]byte(key), data)
		if ttl > 0 {
			entry = entry.WithTTL(ttl)
		}
		if err := txn.SetEntry(entry); err != nil {
			return err
		}
		if needSync {
			var err error
			queueCreated, err = p.ensureSyncQueueEntry(txn, key)
			if err != nil {
				return err
			}
			p.noteSyncQueueWrite(sqKey)
		}
		return nil
	})

	if err == nil && needSync {
		p.noteSyncQueueWrite(sqKey)
		if queueCreated {
			p.incrementPendingCount(1)
		}
		p.triggerSync()
	}
	return err
}
func (p *PrefixedBadgerDB[T]) BatchInsert(items []*T) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if err := p.writeBehindBindError(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	// BadgerDB 单事务有内存上限（默认约 10MB），超过会触发 ErrTxnTooBig。
	// 按固定批次分组提交，每批最多 1000 条。
	const batchSize = 1000
	successCount := 0

	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]

		newQueueKeys := make(map[string]struct{}, len(batch))
		minSQKey := ""
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for k := range newQueueKeys {
				delete(newQueueKeys, k)
			}
			minSQKey = ""
			var groups map[string]struct{}
			if p.disposition != nil {
				groups = make(map[string]struct{})
			}
			for _, item := range batch {
				key := p.generateKey(item)
				if key == "" {
					return badger.ErrEmptyKey
				}

				data, err := p.setItem(key, needSync, item)
				if err != nil {
					return err
				}

				entry := badger.NewEntry([]byte(key), data)
				if err := txn.SetEntry(entry); err != nil {
					return err
				}
				if needSync {
					if sqKey := p.syncQueueKey(key); minSQKey == "" || sqKey < minSQKey {
						minSQKey = sqKey
					}
					if _, seen := newQueueKeys[key]; seen {
						if err := p.ensureDispositionEntry(txn, key, groups); err != nil {
							return err
						}
						continue
					}
					created, err := p.ensureSyncQueueEntry(txn, key, groups)
					if err != nil {
						return err
					}
					if created {
						newQueueKeys[key] = struct{}{}
					}
				}
			}
			if err := p.deleteEmptyDispositionGroups(txn, groups); err != nil {
				return err
			}
			if needSync && minSQKey != "" {
				p.noteSyncQueueWrite(minSQKey)
			}
			return nil
		})

		if err != nil {
			return fmt.Errorf("BatchInsert 第 %d-%d 条失败（已成功 %d 条）: %w", start, end, successCount, err)
		}
		successCount += len(batch)
		if needSync {
			if minSQKey != "" {
				p.noteSyncQueueWrite(minSQKey)
			}
			p.incrementPendingCount(len(newQueueKeys))
		}
	}

	if needSync {
		p.triggerSync()
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueEntry(txn *badger.Txn, dataKey string, deferredGroups ...map[string]struct{}) (bool, error) {
	return p.ensureSyncQueueSnapshot(txn, dataKey, nil, deferredGroups...)
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueSnapshot(txn *badger.Txn, dataKey string, prepared *dispositionPreparedSnapshot[T], deferredGroups ...map[string]struct{}) (bool, error) {
	return p.ensureSyncQueueSnapshotWithKey(txn, dataKey, p.syncQueueKey(dataKey), prepared, deferredGroups...)
}

func (p *PrefixedBadgerDB[T]) ensureSyncQueueSnapshotWithKey(txn *badger.Txn, dataKey, sqKey string, prepared *dispositionPreparedSnapshot[T], deferredGroups ...map[string]struct{}) (bool, error) {
	if err := p.ensureDispositionSnapshot(txn, dataKey, prepared, deferredGroups...); err != nil {
		return false, err
	}
	queueKey := []byte(sqKey)
	if _, err := txn.Get(queueKey); err == nil {
		return false, nil
	} else if err != badger.ErrKeyNotFound {
		return false, err
	}
	if err := txn.Set(queueKey, nil); err != nil {
		return false, err
	}
	return true, nil
}

// BatchLoad 将远端数据库拉取的数据批量写入本地 BadgerDB，标记为已同步（不会触发反向同步回远端）。
// 适用于用户登录时把远程数据拉到本地的场景。
func (p *PrefixedBadgerDB[T]) BatchLoad(items ...*T) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	if len(items) == 0 {
		return nil
	}

	const batchSize = 1000
	for start := 0; start < len(items); start += batchSize {
		end := start + batchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]

		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			now := time.Now()
			for _, item := range batch {
				key := p.generateKey(item)
				if key == "" {
					return badger.ErrEmptyKey
				}
				wrapper := &SyncQueueItem[T]{
					Key:       key,
					Item:      item,
					Op:        OpUpdate, // 远端数据直接写入本地，标记为更新（如果不存在则相当于插入）
					CreatedAt: now,
					UpdatedAt: now,
					IsSynced:  true, // 来自远端，无需再同步
					SyncedAt:  now,
				}
				data, err := json.Marshal(wrapper)
				if err != nil {
					return fmt.Errorf("序列化失败 [%s]: %w", key, err)
				}
				if err := txn.Set([]byte(key), data); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("BatchLoad 第 %d-%d 条失败: %w", start, end, err)
		}
	}
	return nil
}

// DeleteBySubPrefix 删除所有 key 以 subPrefix 开头的本地数据（物理删除，不触发同步）。
// 适用于用户退出时清理本地缓存。
// subPrefix 不需要带 p.prefix，方法内部自动拼接，例如传入 "102765296354105388888:" 即可。
//
// 行为：
//   - 已同步（IsSynced=true）的条目立即删除；
//   - 未同步（IsSynced=false）的条目跳过，由后台 goroutine 等待同步完成后自动删除；
//   - 返回值为本次立即删除的数量。
func (p *PrefixedBadgerDB[T]) DeleteBySubPrefix(subPrefix string) (int, error) {
	if p.IsClosed() {
		return 0, fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}

	fullPrefix := p.prefix + subPrefix
	keys, err := p.collectKeysByPrefix(fullPrefix)
	if err != nil {
		return 0, err
	}
	return p.deleteLocalKeysWithDeferredSync(keys, fullPrefix, false)
}

func (p *PrefixedBadgerDB[T]) collectKeysByPrefix(fullPrefix string) ([]string, error) {
	keys := make([]string, 0)
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte(fullPrefix)); it.ValidForPrefix([]byte(fullPrefix)); it.Next() {
			keys = append(keys, string(it.Item().Key()))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("扫描 key 失败 [prefix=%s]: %w", fullPrefix, err)
	}
	return keys, nil
}

func (p *PrefixedBadgerDB[T]) splitKeysBySyncStatus(keys []string) ([]string, []string, error) {
	if len(keys) == 0 {
		return nil, nil, nil
	}

	syncedKeys := make([]string, 0, len(keys))
	pendingKeys := make([]string, 0)
	err := p.manager.db.View(func(txn *badger.Txn) error {
		for _, key := range keys {
			item, err := txn.Get([]byte(key))
			if err != nil {
				if err == badger.ErrKeyNotFound {
					continue
				}
				return err
			}

			synced := true // 反序列化失败时保守视为已同步（直接删除）
			if err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if unmarshalErr := json.Unmarshal(val, &wrapper); unmarshalErr == nil && !wrapper.IsSynced {
					synced = false
				}
				return nil
			}); err != nil {
				return err
			}

			if synced {
				syncedKeys = append(syncedKeys, key)
			} else {
				pendingKeys = append(pendingKeys, key)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return syncedKeys, pendingKeys, nil
}

func (p *PrefixedBadgerDB[T]) deleteLocalKeysWithDeferredSync(keys []string, logPrefix string, triggerSync bool) (int, error) {
	syncedKeys, pendingKeys, err := p.splitKeysBySyncStatus(keys)
	if err != nil {
		return 0, fmt.Errorf("检查 key 同步状态失败 [prefix=%s]: %w", logPrefix, err)
	}

	// 立即删除已同步的条目
	deleted := 0
	if len(syncedKeys) > 0 {
		deleted, err = p.physicalDeleteKeys(syncedKeys)
		if err != nil {
			return deleted, err
		}
	}

	// 对未同步的条目，后台等待同步完成后再删除
	if len(pendingKeys) > 0 {
		logx.Infof("本地延迟删除: 已删除 %d 条，%d 条待同步，后台自动清理中 [prefix=%s]",
			deleted, len(pendingKeys), logPrefix)
		if triggerSync {
			p.triggerSync()
		}
		go p.waitAndDeleteKeys(pendingKeys, logPrefix)
	}

	return deleted, nil
}

// waitAndDeleteKeys 后台轮询，等待指定 key 同步完成后物理删除。
func (p *PrefixedBadgerDB[T]) waitAndDeleteKeys(keys []string, logPrefix string) {
	const (
		maxWait = 10 * time.Minute
	)
	pollInterval := p.manager.config.DeferredDeletePollInterval
	deadline := time.Now().Add(maxWait)
	remaining := keys

	for len(remaining) > 0 {
		if time.Now().After(deadline) {
			logx.Errorf("本地延迟删除后台清理超时，%d 条数据未能删除 [prefix=%s]", len(remaining), logPrefix)
			return
		}
		if p.IsClosed() {
			return
		}

		time.Sleep(pollInterval)

		// 重新检查哪些已同步完成
		var readyKeys, stillPending []string
		_ = p.manager.db.View(func(txn *badger.Txn) error {
			for _, k := range remaining {
				item, err := txn.Get([]byte(k))
				if err == badger.ErrKeyNotFound {
					continue // 已不存在，忽略
				}
				if err != nil {
					stillPending = append(stillPending, k)
					continue
				}
				synced := true
				_ = item.Value(func(val []byte) error {
					var wrapper SyncQueueItem[T]
					if err := json.Unmarshal(val, &wrapper); err == nil && !wrapper.IsSynced {
						synced = false
					}
					return nil
				})
				if synced {
					readyKeys = append(readyKeys, k)
				} else {
					stillPending = append(stillPending, k)
				}
			}
			return nil
		})

		if len(readyKeys) > 0 {
			n, err := p.physicalDeleteKeys(readyKeys)
			if err != nil {
				logx.Errorf("本地延迟删除后台删除失败: %v [prefix=%s]", err, logPrefix)
			} else {
				logx.Infof("本地延迟删除后台清理 %d 条 [prefix=%s]", n, logPrefix)
			}
		}
		remaining = stillPending
	}
	logx.Infof("本地延迟删除后台清理完成 [prefix=%s]", logPrefix)
}

// physicalDeleteKeys 分批物理删除指定 key 列表（每批 1000 条）。
func (p *PrefixedBadgerDB[T]) physicalDeleteKeys(keys []string) (int, error) {
	const batchSize = 1000
	deleted := 0
	for start := 0; start < len(keys); start += batchSize {
		end := start + batchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, k := range batch {
				if err := txn.Delete([]byte(k)); err != nil && err != badger.ErrKeyNotFound {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return deleted, fmt.Errorf("physicalDeleteKeys 第 %d-%d 条失败（已删 %d 条）: %w", start, end, deleted, err)
		}
		deleted += len(batch)
	}
	return deleted, nil
}

func (p *PrefixedBadgerDB[T]) setItem(key string, needSync bool, item *T, fn ...func(wrapper *SyncQueueItem[T])) ([]byte, error) {
	if item == nil {
		return nil, fmt.Errorf("item 不能为空")
	}

	existingWrapper, err := p.getWrapper(key)
	var wrapper *SyncQueueItem[T]

	if err == nil && existingWrapper != nil {
		if existingWrapper.IsDeleted {
			return nil, fmt.Errorf("无法更新已删除的项，key=%s", key)
		}
		wrapper = existingWrapper
		wrapper.Op = OpUpdate
		wrapper.Item = item
		wrapper.UpdatedAt = time.Now()
		wrapper.IsSynced = false
		wrapper.HandedOff = false
		if irde, ok := any(item).(types.IRowDate); ok {
			irde.SetUpdatedAt(wrapper.UpdatedAt)
			if irde.GetCreatedAt() == nil {
				irde.SetCreatedAt(wrapper.CreatedAt)
			}
		}
	} else {
		now := time.Now()
		wrapper = &SyncQueueItem[T]{
			Key:       key,
			Item:      item,
			Op:        OpInsert,
			CreatedAt: now,
			UpdatedAt: now,
			IsSynced:  false,
			IsDeleted: false,
		}
		if irde, ok := any(item).(types.IRowDate); ok {
			irde.SetCreatedAt(now)
			irde.SetUpdatedAt(now)
		}
	}

	if len(fn) > 0 {
		fn[0](wrapper)
	}

	data, err := json.Marshal(wrapper)
	if err != nil {
		return nil, fmt.Errorf("序列化失败: %w", err)
	}
	return data, nil
}

// Get 获取数据
func (p *PrefixedBadgerDB[T]) Get(key string) (*T, error) {
	if p.IsClosed() {
		return nil, fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	fullKey := p.prefix + key
	wrapper, err := p.getWrapper(fullKey)
	if err != nil {
		return nil, err
	}

	if wrapper.IsDeleted {
		return nil, badger.ErrKeyNotFound
	}

	return wrapper.Item, nil
}

// getWrapper 内部方法
func (p *PrefixedBadgerDB[T]) getWrapper(key string) (*SyncQueueItem[T], error) {
	var wrapper = new(SyncQueueItem[T])

	err := p.manager.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, wrapper)
		})
	})

	if err != nil {
		return nil, err
	}

	if wrapper.Item != nil {
		if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
			hook.NewModel()
		}
	}

	return wrapper, nil
}

// Delete 删除数据
func (p *PrefixedBadgerDB[T]) Delete(key string) error {
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	fullKey := p.prefix + key

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	return p.delete(fullKey, needSync)
}
func (p *PrefixedBadgerDB[T]) DeleteByItem(item *T) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}

	p.syncLock.RLock()
	needSync := p.syncDB
	p.syncLock.RUnlock()

	return p.delete(key, needSync)
}
func (p *PrefixedBadgerDB[T]) DeleteByItemWithSync(item *T, needSync bool) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}
	if !needSync {
		return p.deleteLocalOnly(key)
	}

	return p.delete(key, needSync)
}

// ForceDeleteLocal 立即物理删除本地数据键与同步队列索引，不产生远端删除操作。
// 用于业务已决定丢弃本地事实（例如 SQLite 侧将同步删除）时，避免 pending 合并读复活记录。
func (p *PrefixedBadgerDB[T]) ForceDeleteLocal(item *T) error {
	if item == nil {
		return fmt.Errorf("item 不能为空")
	}
	if p.IsClosed() {
		return fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	key := p.generateKey(item)
	if key == "" {
		return badger.ErrEmptyKey
	}
	unlock := p.lockSyncKeys([]string{key})
	defer unlock()
	wasPending := false
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		// 同步队列索引是 pending 的权威事实。不依赖数据 value 反序列化，
		// 否则损坏 value 被强制删除后会遗留错误的 pendingCountCache。
		if _, getErr := txn.Get([]byte(p.syncQueueKey(key))); getErr == nil {
			wasPending = true
		} else if getErr != badger.ErrKeyNotFound {
			return getErr
		}
		if delErr := txn.Delete([]byte(key)); delErr != nil && delErr != badger.ErrKeyNotFound {
			return delErr
		}
		if delErr := txn.Delete([]byte(p.syncQueueKey(key))); delErr != nil && delErr != badger.ErrKeyNotFound {
			return delErr
		}
		return nil
	})
	if err != nil {
		return err
	}
	if wasPending {
		p.incrementPendingCount(-1)
	}
	return nil
}

func (p *PrefixedBadgerDB[T]) deleteLocalOnly(key string) error {
	if !p.syncDB {
		return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return txn.Delete([]byte(key))
		})
	}
	_, err := p.deleteLocalKeysWithDeferredSync([]string{key}, key, true)
	return err
}

func (p *PrefixedBadgerDB[T]) batchDelete(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		for _, key := range keys {
			if err := txn.Delete([]byte(key)); err != nil {
				return err
			}
		}
		return nil
	})
}

// delete 内部方法
func (p *PrefixedBadgerDB[T]) delete(key string, needSync bool) error {
	if !needSync {
		return p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			return txn.Delete([]byte(key))
		})
	}

	if !p.syncDB {
		return fmt.Errorf("未启用同步数据库功能，无法执行软删除")
	}

	softDeleted := false
	queueCreated := false
	sqKey := p.syncQueueKey(key)
	err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
		softDeleted = false
		queueCreated = false
		item, err := txn.Get([]byte(key))
		if err != nil {
			if err == badger.ErrKeyNotFound {
				return nil
			}
			return err
		}

		var wrapper SyncQueueItem[T]
		err = item.Value(func(val []byte) error {
			return json.Unmarshal(val, &wrapper)
		})
		if err != nil {
			return err
		}

		if wrapper.IsDeleted {
			return nil
		}

		now := time.Now()
		wrapper.Op = OpDelete
		wrapper.IsDeleted = true
		wrapper.DeletedAt = now
		wrapper.UpdatedAt = now
		wrapper.IsSynced = false
		wrapper.HandedOff = false

		data, err := json.Marshal(&wrapper)
		if err != nil {
			return fmt.Errorf("序列化失败: %w", err)
		}

		softDeleted = true
		if err := txn.Set([]byte(key), data); err != nil {
			return err
		}
		queueCreated, err = p.ensureSyncQueueEntry(txn, key)
		if err != nil {
			return err
		}
		p.noteSyncQueueWrite(sqKey)
		return nil
	})
	if err == nil && softDeleted {
		p.noteSyncQueueWrite(sqKey)
		if queueCreated {
			p.incrementPendingCount(1)
		}
		p.triggerSync()
	}
	return err
}

// Scan 扫描数据（仅扫描当前前缀）
func (p *PrefixedBadgerDB[T]) Scan(prefix string, limit int) ([]*T, error) {
	if p.IsClosed() {
		return nil, fmt.Errorf("数据库实例已关闭 [prefix=%s]", p.prefix)
	}
	var results []*T
	prefix = p.prefix + prefix
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte(prefix)
		opts.PrefetchSize = 100
		if limit > 0 && limit < opts.PrefetchSize {
			opts.PrefetchSize = limit
		}
		opts.PrefetchValues = true
		opts.Reverse = false
		opts.AllVersions = false // 只读取最新版本
		it := txn.NewIterator(opts)
		defer it.Close()

		count := 0
		for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
			if limit > 0 && count >= limit {
				break
			}

			item := it.Item()

			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return err
				}

				if wrapper.IsDeleted {
					return nil
				}

				if wrapper.Item != nil {
					if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
						hook.NewModel()
					}
					results = append(results, wrapper.Item)
					count++
				}
				return nil
			})

			if err != nil {
				logx.Errorf("解析数据失败: %v", err)
				continue
			}
		}
		return nil
	})

	return results, err
}
func (p *PrefixedBadgerDB[T]) ScanAll() ([]*T, error) {
	var results []*T
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchSize = 100
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek([]byte(p.prefix)); it.ValidForPrefix([]byte(p.prefix)); it.Next() {
			item := it.Item()
			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return err
				}
				if wrapper.IsDeleted {
					return nil
				}
				if wrapper.Item != nil {
					if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
						hook.NewModel()
					}
					results = append(results, wrapper.Item)
				}
				return nil
			})
			if err != nil {
				logx.Errorf("解析数据失败: %v", err)
				continue
			}
		}
		return nil
	})
	return results, err
}
func (p *PrefixedBadgerDB[T]) ScanPage(prefix string, limit int, lastKey string) (*ScanResult[T], error) {
	prefix = p.prefix + prefix
	if limit <= 0 {
		limit = 1000 // 默认每页 1000 条
	}

	result := &ScanResult[T]{
		Items: make([]*T, 0, limit),
	}

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchSize = 100
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		// 确定起始位置
		var startKey []byte
		if lastKey != "" {
			startKey = []byte(lastKey)
		} else {
			startKey = []byte(prefix)
		}

		count := 0
		firstItem := true

		for it.Seek(startKey); it.ValidForPrefix([]byte(prefix)); it.Next() {
			// 跳过上一页的最后一条（避免重复）
			if lastKey != "" && firstItem {
				currentKey := string(it.Item().Key())
				if currentKey == lastKey {
					firstItem = false
					continue
				}
			}
			firstItem = false

			// 达到限制后再读一条，判断是否还有更多数据
			if count >= limit {
				result.HasMore = true
				break
			}

			item := it.Item()
			currentKey := string(item.Key())

			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return err
				}

				// 过滤已删除的数据
				if wrapper.IsDeleted {
					return nil
				}

				if wrapper.Item != nil {
					if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
						hook.NewModel()
					}
					result.Items = append(result.Items, wrapper.Item)
					result.LastKey = currentKey
					count++
				}
				return nil
			})

			if err != nil {
				logx.Errorf("解析数据失败: %v", err)
				continue
			}
		}

		return nil
	})

	return result, err
}

// incrementPendingCount 更新待同步计数
func (p *PrefixedBadgerDB[T]) incrementPendingCount(delta int) {
	p.pendingCountMutex.Lock()
	previous := p.pendingCountCache
	p.pendingCountCache += delta
	pending := p.pendingCountCache
	if pending > 0 && previous <= 0 {
		p.pendingFirstAt = time.Now()
	}
	if pending <= 0 {
		p.pendingFirstAt = time.Time{}
	}
	p.pendingCountMutex.Unlock()
	p.syncMetricsMu.Lock()
	if pending > p.syncMetrics.MaxPending {
		p.syncMetrics.MaxPending = pending
	}
	p.syncMetricsMu.Unlock()
	if delta > 0 && p.manager.config.SyncFlushThreshold > 0 {
		p.triggerSync()
	}
}

// triggerSync 通知 syncToOtherDB 立即执行同步（非阻塞，幂等）
func (p *PrefixedBadgerDB[T]) triggerSync() {
	// 手动独立组等待者与自动worker共用原通知源；捕获选批前的代际，不能丢新写/应用决策唤醒。
	if rt := p.disposition; rt != nil && rt.groups != nil {
		rt.groups.signal()
	}
	select {
	case p.syncTrigger <- struct{}{}:
	default:
	}
}

// getDataAction 获取同步操作。
// 若 adapter 实现了 IActionCloner，则自动 Clone 一个独立实例，
// 避免多个同步 goroutine 共享同一 MySQL 实例的 m.tx/m.isTansaction 字段导致竞争。
func (p *PrefixedBadgerDB[T]) getDataAction(item *T) types.IDataAction {
	if p.syncList != nil {
		model := item
		if model == nil {
			model = new(T)
			if nm, ok := any(model).(types.IModelNewHook); ok {
				nm.NewModel()
			}
		}
		searchItem := p.syncList.GetSearchItem()
		searchItem.Model = model
		action := p.syncList.GetDBAdapter(searchItem)
		if action != nil {
			if cloner, ok := action.(IActionCloner); ok {
				return cloner.Clone()
			}
		}
		return action
	}
	return nil
}

// rebuildSyncQueue 启动时一次性扫描，为已有的 IsSynced=false 条目补充同步队列索引。
// 保证从旧版本升级后待同步数据不会丢失。
func (p *PrefixedBadgerDB[T]) rebuildSyncQueue() (int, error) {
	p.resetSyncQueueCursor()
	defer p.resetSyncQueueCursor()
	if p.manager.config.WriteBehindFailure != nil {
		return p.rebuildDispositionSyncQueue()
	}
	// 第一步：收集所有 IsSynced=false 且缺少队列条目的 key
	var missingKeys []string

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(p.prefix)); it.ValidForPrefix([]byte(p.prefix)); it.Next() {
			item := it.Item()
			key := string(item.Key())

			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return nil // 跳过格式异常条目
				}
				if !wrapper.IsSynced {
					sqKey := p.syncQueueKey(key)
					if _, err := txn.Get([]byte(sqKey)); err == badger.ErrKeyNotFound {
						missingKeys = append(missingKeys, key)
					}
				}
				return nil
			})
			if err != nil {
				continue
			}
		}
		return nil
	})

	if err != nil || len(missingKeys) == 0 {
		return 0, err
	}

	// 第二步：分批写入同步队列条目
	const batchSize = 1000
	added := 0
	for start := 0; start < len(missingKeys); start += batchSize {
		end := start + batchSize
		if end > len(missingKeys) {
			end = len(missingKeys)
		}
		batch := missingKeys[start:end]

		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			for _, key := range batch {
				if err := txn.Set([]byte(p.syncQueueKey(key)), nil); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return added, err
		}
		added += len(batch)
	}

	logx.Infof("同步队列索引重建完成 [prefix=%s, 补充条目: %d]", p.prefix, added)
	return added, nil
}

// syncToOtherDB 同步到其他数据库（修复死循环问题 + 立即同步）
func (p *PrefixedBadgerDB[T]) syncToOtherDB() {
	defer p.wg.Done()
	// 捕获 BadgerDB 内部可能产生的 nil pointer panic（如 memtable 轮换期间的竞态），
	// 防止意外崩溃导致整个服务退出。同步 goroutine 退出后，服务仍可正常运行，
	// 服务重启时 syncOnce 会重新启动同步 goroutine。
	defer func() {
		if r := recover(); r != nil {
			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()
			logx.Errorf("syncToOtherDB panic recovered, sync goroutine exiting [prefix=%s]: %v\n%s",
				p.prefix, r, string(debug.Stack()))
		}
	}()

	config := p.manager.config
	if p.disposition != nil {
		p.syncWithDisposition()
		return
	}
	if config.SyncFlushThreshold > 0 {
		p.syncAdaptive()
		return
	}
	interval := config.SyncInterval
	minInterval := config.SyncMinInterval
	maxInterval := config.SyncMaxInterval

	//  启动后立即检查一次
	p.syncLock.RLock()
	hasDB := p.syncDB
	p.syncLock.RUnlock()

	if hasDB {
		// 启动时重建同步队列索引（兼容旧版本升级）
		if rebuilt, err := p.rebuildSyncQueue(); err != nil {
			logx.Errorf("同步队列索引重建失败 [prefix=%s]: %v", p.prefix, err)
		} else if rebuilt > 0 {
			logx.Infof("同步队列索引已重建 [prefix=%s, 补充: %d]", p.prefix, rebuilt)
		}

		pendingCount, err := p.GetPendingSyncCount()
		if err == nil && pendingCount > 0 {
			logx.Infof("启动时发现待同步数据 [prefix=%s, count=%d], 立即执行同步", p.prefix, pendingCount)

			// 初始化 pendingCountCache，避免 ticker 因 cache=0 跳过同步
			p.pendingCountMutex.Lock()
			p.pendingCountCache = pendingCount
			p.pendingCountMutex.Unlock()

			p.syncMutex.Lock()
			p.syncInProgress = true
			p.syncMutex.Unlock()

			start := time.Now()
			if _, err := p.processSyncQueue(); err != nil {
			}
			duration := time.Since(start)

			p.pendingCountMutex.RLock()
			remainingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			logx.Infof("初始同步完成 [prefix=%s, 处理: %d, 剩余: %d, 耗时: %v]",
				p.prefix, pendingCount, remainingCount, duration)

			//  如果还有剩余数据,缩短间隔
			if remainingCount > 0 {
				interval = minInterval
			}
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			p.syncLock.RLock()
			hasDB := p.syncDB
			p.syncLock.RUnlock()

			if !hasDB {
				continue
			}

			// 用 pendingCountCache 替代全表扫描，避免大数据量下超时阻塞
			p.pendingCountMutex.RLock()
			pendingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			if pendingCount <= 0 {
				interval = min(interval*2, maxInterval)
				ticker.Reset(interval)
				continue
			}

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()
				logx.Infof("上次同步未完成，跳过本次 [prefix=%s]", p.prefix)
				continue
			}
			p.syncInProgress = true
			p.syncMutex.Unlock()

			start := time.Now()

			synced, err := p.processSyncQueue()
			if err != nil {
				logx.Errorf("同步失败 [prefix=%s]: %v", p.prefix, err)
			}

			duration := time.Since(start)

			p.pendingCountMutex.RLock()
			remainingCount := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			//  动态调整间隔
			if remainingCount > 0 {
				interval = minInterval
				if synced == 0 {
					// trigger case 已在处理这批数据，ticker 空转，不重复触发
					ticker.Reset(interval)
					continue
				}
				p.triggerSync() // 还有数据，立即再触发一次
			} else if duration < interval/2 {
				interval = max(interval/2, minInterval)
			} else if duration > interval {
				interval = min(duration*2, maxInterval)
			}

			ticker.Reset(interval)
			if synced > 0 {
				logx.Infof("同步完成 [prefix=%s, 同步: %d, 剩余: %d, 耗时: %v, 下次间隔: %v]",
					p.prefix, synced, remainingCount, duration, interval)
			}

		case <-p.syncTrigger:
			// 写入数据后立即触发同步（不受 ticker 间隔限制）
			p.syncLock.RLock()
			hasDB := p.syncDB
			p.syncLock.RUnlock()

			if !hasDB {
				continue
			}

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()
				continue
			}
			p.syncInProgress = true
			p.syncMutex.Unlock()

			// 短暂等待让窗口期内的小写入能合并到同一个 batch（减少小事务）
			if d := p.manager.config.SyncBatchDelay; d > 0 {
				time.Sleep(d)
			}

			synced, err := p.processSyncQueue()
			if err != nil {
				logx.Errorf("触发同步失败 [prefix=%s]: %v", p.prefix, err)
			}

			p.syncMutex.Lock()
			p.syncInProgress = false
			p.syncMutex.Unlock()

			p.pendingCountMutex.RLock()
			remaining := p.pendingCountCache
			p.pendingCountMutex.RUnlock()

			if synced > 0 {
				logx.Infof("触发同步完成 [prefix=%s, 同步: %d, 剩余: %d]", p.prefix, synced, remaining)
			}
			// 若还有数据，继续触发直到消费完
			if remaining > 0 && synced > 0 {
				p.triggerSync()
			}

		case <-p.closeCh:
			//  优化：添加超时保护，避免无限等待
			logx.Infof("收到关闭信号 [prefix=%s]", p.prefix)

			p.syncMutex.Lock()
			if p.syncInProgress {
				p.syncMutex.Unlock()

				// 等待同步完成，最多等待 10 秒
				logx.Infof("等待当前同步操作完成 [prefix=%s]", p.prefix)
				timeout := time.After(10 * time.Second)
				ticker := time.NewTicker(100 * time.Millisecond)
				defer ticker.Stop()

				for {
					select {
					case <-timeout:
						logx.Errorf("等待同步完成超时（10秒），强制退出 [prefix=%s]", p.prefix)
						return
					case <-ticker.C:
						p.syncMutex.Lock()
						if !p.syncInProgress {
							p.syncMutex.Unlock()
							logx.Infof("同步操作已完成 [prefix=%s]", p.prefix)
							logx.Infof("syncToOtherDB 退出 [prefix=%s]", p.prefix)
							return
						}
						p.syncMutex.Unlock()
					}
				}
			} else {
				p.syncMutex.Unlock()
			}

			logx.Infof("syncToOtherDB 退出 [prefix=%s]", p.prefix)
			return
		}
	}
}

// processSyncQueue 执行一轮同步，返回实际同步成功数和错误
func (p *PrefixedBadgerDB[T]) processSyncQueue() (synced int, err error) {
	return p.processSyncQueueContext(context.Background(), p.manager.config.SyncBatchSize)
}

func (p *PrefixedBadgerDB[T]) recordSyncMetrics(synced int, err error, duration time.Duration) {
	p.syncMetricsMu.Lock()
	defer p.syncMetricsMu.Unlock()
	p.syncMetrics.Attempts++
	p.syncMetrics.LastDuration = duration
	p.syncMetrics.TotalDuration += duration
	if err != nil {
		p.syncMetrics.Failures++
	}
	if synced > 0 {
		p.syncMetrics.SyncedItems += uint64(synced)
		if err == nil {
			p.syncMetrics.LastSuccessAt = time.Now().UTC()
		}
	}
}

// GetSyncMetrics 返回后台同步指标快照。
func (p *PrefixedBadgerDB[T]) GetSyncMetrics() SyncMetrics {
	p.syncMetricsMu.RLock()
	defer p.syncMetricsMu.RUnlock()
	return p.syncMetrics
}

// GetPendingSyncCount 通过同步队列索引快速统计待同步条数（O(K)，无需反序列化）
func (p *PrefixedBadgerDB[T]) GetPendingSyncCount() (int, error) {
	count := 0
	sqPrefix := p.syncQueuePrefix()

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 只需遍历 key，不读 value
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(sqPrefix)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
			count++
		}
		return nil
	})

	return count, err
}

// GetCachedPendingSyncCount 返回由写入和同步事务维护的 O(1) 待同步计数。
// 它适合高频背压判断；运维对账仍应使用 GetPendingSyncCount 扫描同步索引。
func (p *PrefixedBadgerDB[T]) GetCachedPendingSyncCount() int {
	p.pendingCountMutex.RLock()
	defer p.pendingCountMutex.RUnlock()
	return p.pendingCountCache
}

// deleteOrphanSyncQueueKeys 在事务内复核并发重新写入状态后安全清理残留队列索引，返回已确认删除键和最小未删除键。
func (p *PrefixedBadgerDB[T]) deleteOrphanSyncQueueKeys(sqKeys []string) (map[string]bool, string) {
	if len(sqKeys) == 0 {
		return nil, ""
	}
	removed := make(map[string]bool, len(sqKeys))
	minFailed := ""
	const chunkSize = 1000
	for start := 0; start < len(sqKeys); start += chunkSize {
		end := start + chunkSize
		if end > len(sqKeys) {
			end = len(sqKeys)
		}
		batch := sqKeys[start:end]
		batchRemoved := make([]string, 0, len(batch))
		var batchSkipped []string
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			batchRemoved = batchRemoved[:0]
			batchSkipped = batchSkipped[:0]
			for _, sqKey := range batch {
				dataKey := p.dataKeyFromSyncQueueKey(sqKey)
				if item, getErr := txn.Get([]byte(dataKey)); getErr == nil {
					var wrapper SyncQueueItem[T]
					if valErr := item.Value(func(val []byte) error {
						return json.Unmarshal(val, &wrapper)
					}); valErr != nil || (!wrapper.IsSynced && !wrapper.HandedOff) {
						batchSkipped = append(batchSkipped, sqKey)
						continue
					}
				} else if !errors.Is(getErr, badger.ErrKeyNotFound) {
					return getErr
				}
				if delErr := txn.Delete([]byte(sqKey)); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
					return delErr
				}
				batchRemoved = append(batchRemoved, sqKey)
			}
			return nil
		})
		if err != nil {
			for _, k := range batch {
				if minFailed == "" || k < minFailed {
					minFailed = k
				}
			}
			continue
		}
		for _, k := range batchRemoved {
			removed[k] = true
		}
		for _, k := range batchSkipped {
			if minFailed == "" || k < minFailed {
				minFailed = k
			}
		}
	}
	return removed, minFailed
}

// getUnsyncedBatch 通过同步队列索引获取未同步数据（O(K)，K=待同步条数）
func (p *PrefixedBadgerDB[T]) getUnsyncedBatch(limit int) ([]*SyncQueueItem[T], error) {
	var items []*SyncQueueItem[T]
	var orphanSQKeys []string // 数据已同步或已删除，但队列条目残留
	sqPrefix := p.syncQueuePrefix()
	seekKey, gen := p.beginSyncQueueScan()
	wrappedFirstSQKey := ""

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 同步队列 value 为空，仅遍历 key
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		count := 0
		scanFrom := func(startKey string, upperBound string) error {
			for it.Seek([]byte(startKey)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
				if count >= limit {
					break
				}

				sqKey := string(it.Item().Key())
				if upperBound != "" && sqKey >= upperBound {
					break
				}
				dataKey := p.dataKeyFromSyncQueueKey(sqKey)

				// 读取实际数据条目
				dataItem, err := txn.Get([]byte(dataKey))
				if err != nil {
					// 数据 key 已被物理删除，同步队列条目为孤儿
					orphanSQKeys = append(orphanSQKeys, sqKey)
					continue
				}

				err = dataItem.Value(func(val []byte) error {
					var wrapper SyncQueueItem[T]
					if err := json.Unmarshal(val, &wrapper); err != nil {
						return fmt.Errorf("反序列化待同步数据失败 [key=%s]: %w", dataKey, err)
					}

					// 防御性检查：数据已标记为已同步但队列条目残留
					if wrapper.IsSynced || wrapper.HandedOff {
						orphanSQKeys = append(orphanSQKeys, sqKey)
						return nil
					}

					if wrapper.Item != nil {
						if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
							hook.NewModel()
						}
					}
					wrapper.fromSyncQueue = true
					wrapper.scanGen = gen
					wrapper.scanSQKey = sqKey
					wrapper.readProof = &syncQueueReadProof{database: p.manager.db, key: dataKey, version: dataItem.Version(), updatedAt: wrapper.UpdatedAt, encodingHash: sha256.Sum256(val)}
					items = append(items, &wrapper)
					if upperBound != "" && wrappedFirstSQKey == "" {
						wrappedFirstSQKey = sqKey
					}
					count++
					return nil
				})

				if err != nil {
					return err
				}
			}
			return nil
		}

		if scanErr := scanFrom(seekKey, ""); scanErr != nil {
			return scanErr
		}
		if count == 0 && seekKey > sqPrefix {
			return scanFrom(sqPrefix, seekKey)
		}
		return nil
	})

	if wrappedFirstSQKey != "" {
		p.noteSyncQueueWrapAround(gen, wrappedFirstSQKey)
	}
	if err != nil || len(items) == 0 {
		p.finishSyncQueueScan(gen, "")
	}

	// 异步清理孤儿队列条目
	if len(orphanSQKeys) > 0 {
		go func(keys []string) {
			_, _ = p.deleteOrphanSyncQueueKeys(keys)
		}(orphanSQKeys)
	}

	return items, err
}

// syncNextUnsyncedBatchContext 将队列索引扫描、单次加锁值读取与远端同步合为一次按键加锁流程，避免重复读取与计算摘要。
func (p *PrefixedBadgerDB[T]) syncNextUnsyncedBatchContext(ctx context.Context, batchSize int, target WriteBehindTarget[T]) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if batchSize <= 0 {
		return 0, ErrInvalidSyncLimit
	}

	for {
		synced, retryStale, err := p.syncNextUnsyncedBatchAttempt(ctx, batchSize, target)
		if err != nil || !retryStale {
			return synced, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

func (p *PrefixedBadgerDB[T]) syncNextUnsyncedBatchAttempt(ctx context.Context, batchSize int, target WriteBehindTarget[T]) (int, bool, error) {
	sqPrefix := p.syncQueuePrefix()
	seekKey, gen := p.beginSyncQueueScan()
	wrappedFirstSQKey := ""
	capHint := batchSize
	if pending := p.GetCachedPendingSyncCount(); pending > 0 && pending < capHint {
		capHint = pending
	} else if pending <= 0 && capHint > 16 {
		capHint = 16
	}
	candidateSQKeys := make([]string, 0, capHint)
	candidateDataKeys := make([]string, 0, capHint)

	// Phase A：仅轻量扫描 \x00sq: 键收集候选集，不在无锁阶段重复点查数据键；存在性与状态统一在 Phase B 锁内核验。
	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(sqPrefix)
		it := txn.NewIterator(opts)
		defer it.Close()

		scanFrom := func(startKey string, upperBound string) error {
			for it.Seek([]byte(startKey)); it.ValidForPrefix([]byte(sqPrefix)); it.Next() {
				if len(candidateDataKeys) >= batchSize {
					break
				}
				sqKey := string(it.Item().Key())
				if upperBound != "" && sqKey >= upperBound {
					break
				}
				candidateSQKeys = append(candidateSQKeys, sqKey)
				candidateDataKeys = append(candidateDataKeys, p.dataKeyFromSyncQueueKey(sqKey))
				if upperBound != "" && wrappedFirstSQKey == "" {
					wrappedFirstSQKey = sqKey
				}
			}
			return nil
		}

		if scanErr := scanFrom(seekKey, ""); scanErr != nil {
			return scanErr
		}
		if len(candidateDataKeys) == 0 && seekKey > sqPrefix {
			return scanFrom(sqPrefix, seekKey)
		}
		return nil
	})
	if err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("获取未同步数据失败: %w", err)
	}
	if wrappedFirstSQKey != "" {
		p.noteSyncQueueWrapAround(gen, wrappedFirstSQKey)
	}
	if len(candidateDataKeys) == 0 {
		p.finishSyncQueueScan(gen, "")
		return 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, err
	}

	p.syncLock.RLock()
	syncDB := p.syncDB
	if target == nil {
		target = p.syncTarget
	}
	p.syncLock.RUnlock()
	if !syncDB {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("未开启 syncDB")
	}

	// Phase B：仅获取一次按键同步锁并在锁内打开一次 View 读取正文和生成读证明。
	unlock := p.lockSyncKeys(candidateDataKeys)
	defer unlock()

	items := make([]*SyncQueueItem[T], 0, len(candidateDataKeys))
	wrappers := make([]SyncQueueItem[T], len(candidateDataKeys))
	proofs := make([]syncQueueReadProof, len(candidateDataKeys))
	var staleSQKeys []string
	err = p.manager.db.View(func(txn *badger.Txn) error {
		for idx, dataKey := range candidateDataKeys {
			sqKey := candidateSQKeys[idx]
			dataItem, getErr := txn.Get([]byte(dataKey))
			if getErr != nil {
				if errors.Is(getErr, badger.ErrKeyNotFound) {
					staleSQKeys = append(staleSQKeys, sqKey)
					continue
				}
				return getErr
			}
			if valErr := dataItem.Value(func(val []byte) error {
				wrapper := &wrappers[idx]
				if unmarshalErr := json.Unmarshal(val, wrapper); unmarshalErr != nil {
					return fmt.Errorf("反序列化待同步数据失败 [key=%s]: %w", dataKey, unmarshalErr)
				}
				if wrapper.IsSynced || wrapper.HandedOff {
					staleSQKeys = append(staleSQKeys, sqKey)
					return nil
				}
				if wrapper.Item != nil {
					if hook, ok := any(wrapper.Item).(types.IModelNewHook); ok {
						hook.NewModel()
					}
				}
				wrapper.fromSyncQueue = true
				wrapper.scanGen = gen
				wrapper.scanSQKey = sqKey
				proof := &proofs[idx]
				*proof = syncQueueReadProof{
					database:     p.manager.db,
					key:          dataKey,
					version:      dataItem.Version(),
					updatedAt:    wrapper.UpdatedAt,
					encodingHash: sha256.Sum256(val),
				}
				wrapper.readProof = proof
				items = append(items, wrapper)
				return nil
			}); valErr != nil {
				return valErr
			}
		}
		return nil
	})
	if err != nil {
		p.finishSyncQueueScan(gen, "")
		return 0, false, fmt.Errorf("获取未同步数据失败: %w", err)
	}

	removedStale, minFailedStaleSQKey := p.deleteOrphanSyncQueueKeys(staleSQKeys)
	cursor := &syncQueueCursorState{
		gen:           gen,
		scannedSQKeys: candidateSQKeys,
		preRemoved:    removedStale,
		limitSQKey:    minFailedStaleSQKey,
	}
	defer cursor.cancel(p.finishSyncQueueScan)

	if len(items) == 0 {
		cursor.finish(p.finishSyncQueueScan, nil)
		// 若本轮采集的候选键全部为孤儿/已同步旧索引且已顺利清理，则推进游标继续下一批，避免误判无进展。
		return 0, len(removedStale) > 0 && minFailedStaleSQKey == "", nil
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}

	// Phase C：在同一按键锁内直接执行同步和确认，不再调用 currentSyncItems 重做读核验。
	logx.Infof("开始同步 [prefix=%s, 数量: %d]", p.prefix, len(items))
	confirmedKeys, err := p.syncBatchLocked(ctx, items, target, cursor)
	successCount := len(confirmedKeys)
	if err != nil {
		logx.Errorf("批量同步失败 [prefix=%s, 已确认=%d]: %v", p.prefix, successCount, err)
		return successCount, false, err
	}
	if successCount == 0 {
		logx.Errorf("同步未确认任何数据 [prefix=%s, 待同步: %d]", p.prefix, len(items))
		return 0, false, nil
	}
	if successCount < len(items) {
		logx.Infof("同步部分完成 [prefix=%s, 成功: %d/%d]", p.prefix, successCount, len(items))
		return successCount, false, nil
	}
	logx.Infof("同步成功 [prefix=%s, 成功: %d/%d]", p.prefix, successCount, len(items))
	return successCount, false, nil
}

func (p *PrefixedBadgerDB[T]) cursorStateForItems(items []*SyncQueueItem[T]) *syncQueueCursorState {
	if len(items) == 0 {
		return nil
	}
	var gen uint64
	scanned := make([]string, 0, len(items))
	for _, wrapper := range items {
		if wrapper == nil || !wrapper.fromSyncQueue || wrapper.scanGen == 0 || wrapper.scanSQKey == "" {
			return nil
		}
		if gen == 0 {
			gen = wrapper.scanGen
		} else if wrapper.scanGen != gen {
			return nil
		}
		scanned = append(scanned, wrapper.scanSQKey)
	}
	if !p.isScanActiveForGen(gen) {
		return nil
	}
	return &syncQueueCursorState{
		gen:           gen,
		scannedSQKeys: scanned,
	}
}

// 完整的批量同步实现（包含错误处理）
func (p *PrefixedBadgerDB[T]) syncBatch(items []*SyncQueueItem[T]) ([]string, error) {
	return p.syncBatchContext(context.Background(), items)
}

func (p *PrefixedBadgerDB[T]) syncBatchContext(ctx context.Context, items []*SyncQueueItem[T]) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	p.syncLock.RLock()
	target := p.syncTarget
	if !p.syncDB {
		p.syncLock.RUnlock()
		return nil, fmt.Errorf("未开启 syncDB")
	}
	p.syncLock.RUnlock()

	cursor := p.cursorStateForItems(items)
	defer cursor.cancel(p.finishSyncQueueScan)

	keys := make([]string, 0, len(items))
	for _, wrapper := range items {
		if wrapper != nil && wrapper.Key != "" {
			keys = append(keys, wrapper.Key)
		}
	}
	unlock := p.lockSyncKeys(keys)
	defer unlock()

	currentItems, err := p.currentSyncItems(items)
	if err != nil {
		return nil, err
	}
	items = currentItems
	if len(items) == 0 {
		return nil, nil
	}
	return p.syncBatchLocked(ctx, items, target, cursor)
}

func (p *PrefixedBadgerDB[T]) syncBatchLocked(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T], cursor *syncQueueCursorState) ([]string, error) {
	if target != nil {
		return p.syncBatchWithTargetContextCursor(ctx, items, target, cursor)
	}

	// 按「操作类型 + 目标 DB 名」双维分组，确保每个事务只操作同一个库。
	// 若所有 item 的 GetRemoteDBName() 结果相同，行为等同于原来的单分组逻辑。
	type groupKey struct {
		op     OpType
		dbName string
	}
	groups := make(map[groupKey][]*SyncQueueItem[T])
	groupOrder := make([]groupKey, 0) // 保留插入顺序，使处理顺序可预测

	for _, wrapper := range items {
		setHashCode(wrapper.Item)

		dbName := ""
		if idb, ok := any(wrapper.Item).(types.IDBName); ok {
			dbName = idb.GetRemoteDBName()
			if dbName == "" {
				dbName = idb.GetLocalDBName()
			}
		}
		key := groupKey{op: wrapper.Op, dbName: dbName}
		if _, exists := groups[key]; !exists {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], wrapper)
	}

	// 构建快照时间戳映射，用于 CAS 检查防止并发写入被错误标记为已同步
	snapshotTimes := make(map[string]time.Time, len(items))
	proofs := make(map[string]*syncQueueReadProof, len(items))
	for _, wrapper := range items {
		snapshotTimes[wrapper.Key] = wrapper.UpdatedAt
		if wrapper.readProof != nil {
			proofs[wrapper.Key] = wrapper.readProof
		}
	}

	successKeys := make([]string, 0, len(items))
	asyncDeleteCandidates := make([]syncAfterDeleteCandidate[T], 0)
	for _, key := range groupOrder {
		if err := ctx.Err(); err != nil {
			confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
			if confirmErr != nil {
				return confirmedKeys, errors.Join(err, confirmErr)
			}
			return confirmedKeys, err
		}
		groupItems := groups[key]

		// 在 isTansaction=false 时完成路由：getDataAction 设置 searchItem.Model → GetDBName 读取
		// GetRemoteDBName() → 若库名变化则 m.db=nil → ensureValidConnection 建立新连接。
		// 之后传给批量函数，批量函数直接使用已路由的 action，无需再次路由。
		groupAction := p.getDataAction(groupItems[0].Item)
		if groupAction == nil {
			logx.Errorf("未找到同步操作对象 [db=%s, op=%s]", key.dbName, key.op)
			continue
		}
		if _, err := groupAction.GetModelDB(groupItems[0].Item); err != nil {
			if isFatalSyncError(err) {
				confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
				if confirmErr != nil {
					return confirmedKeys, errors.Join(err, confirmErr)
				}
				return confirmedKeys, err
			}
			logx.Infow("persistence_batch_fallback",
				logx.Field("database", key.dbName),
				logx.Field("operation", key.op),
				logx.Field("fallback", "individual"),
				logx.Field("error", err),
			)
			func() {
				sema := getSyncSema(groupAction, groupItems[0].Item)
				if sema != nil {
					sema <- struct{}{}
					defer func() { <-sema }()
				}
				switch key.op {
				case OpInsert:
					successKeys = append(successKeys, p.insertItemsOneByOne(groupItems)...)
				case OpUpdate:
					successKeys = append(successKeys, p.updateItemsOneByOne(groupItems)...)
				case OpDelete:
					successKeys = append(successKeys, p.deleteItemsOneByOne(groupItems, groupAction)...)
				}
			}()
			p.onSyncAfter(groupItems)
			continue
		}

		fatalObserver := newFatalSyncActionObserver(groupAction)
		func() {
			sema := getSyncSema(groupAction, groupItems[0].Item)
			if sema != nil {
				sema <- struct{}{}
				defer func() { <-sema }()
			}

			switch key.op {
			case OpInsert:
				keys := p.batchInsertWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
				asyncDeleteCandidates = append(asyncDeleteCandidates, p.collectSyncAfterDeleteCandidates(groupItems, keys)...)
			case OpUpdate:
				keys := p.batchUpdateWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
				asyncDeleteCandidates = append(asyncDeleteCandidates, p.collectSyncAfterDeleteCandidates(groupItems, keys)...)
			case OpDelete:
				keys := p.batchDeleteWithErrorHandling(groupItems, fatalObserver.action())
				successKeys = append(successKeys, keys...)
			}
		}()
		if fatalErr := fatalObserver.err(); fatalErr != nil {
			confirmedKeys, confirmErr := p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
			if confirmErr != nil {
				return confirmedKeys, errors.Join(fatalErr, confirmErr)
			}
			return confirmedKeys, fatalErr
		}
		p.onSyncAfter(groupItems)
	}

	return p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, asyncDeleteCandidates, cursor, proofs)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTarget(items []*SyncQueueItem[T], target WriteBehindTarget[T]) ([]string, error) {
	return p.syncBatchWithTargetContext(context.Background(), items, target)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTargetContext(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T]) ([]string, error) {
	cursor := p.cursorStateForItems(items)
	defer cursor.cancel(p.finishSyncQueueScan)
	return p.syncBatchWithTargetContextCursor(ctx, items, target, cursor)
}

func (p *PrefixedBadgerDB[T]) syncBatchWithTargetContextCursor(ctx context.Context, items []*SyncQueueItem[T], target WriteBehindTarget[T], cursor *syncQueueCursorState) ([]string, error) {
	snapshotTimes := make(map[string]time.Time, len(items))
	proofs := make(map[string]*syncQueueReadProof, len(items))
	for _, wrapper := range items {
		if wrapper != nil && wrapper.Key != "" {
			snapshotTimes[wrapper.Key] = wrapper.UpdatedAt
			if wrapper.readProof != nil {
				proofs[wrapper.Key] = wrapper.readProof
			}
		}
	}
	result, err := target.SyncBatch(ctx, items)
	if result == nil || len(result.ConfirmedKeys) == 0 {
		if result != nil && len(result.DeadKeys) > 0 {
			logx.Infow("write_behind_dead_keys_observed",
				logx.Field("prefix", p.prefix),
				logx.Field("count", len(result.DeadKeys)),
			)
		}
		return nil, err
	}
	candidates := p.collectSyncAfterDeleteCandidates(items, result.ConfirmedKeys)
	confirmed, confirmErr := p.confirmSyncSuccessWithCursor(result.ConfirmedKeys, snapshotTimes, candidates, cursor, proofs)
	if confirmErr != nil {
		return confirmed, errors.Join(err, confirmErr)
	}
	if len(result.DeadKeys) > 0 {
		logx.Infow("write_behind_dead_keys_observed",
			logx.Field("prefix", p.prefix),
			logx.Field("count", len(result.DeadKeys)),
		)
	}
	return confirmed, err
}

// lockSyncKeys 使同一数据键的远端同步与强制本地删除串行。
// 分片锁避免为每个业务键长期保留 mutex；按分片序号排序后加锁可避免批量同步死锁。
func (p *PrefixedBadgerDB[T]) lockSyncKeys(keys []string) func() {
	return p.lockSyncKeyStripes(keys, false)
}

// lockSyncKeyStripes独立组target共享条带读锁；同key由持久前序和实际在途ID隔离，强制删除仍取排他锁。
func (p *PrefixedBadgerDB[T]) lockSyncKeyStripes(keys []string, independent bool) func() {
	indexes := make([]int, 0, len(keys))
	seen := make(map[int]struct{}, len(keys))
	for _, key := range keys {
		index := syncKeyLockIndex(key)
		if _, ok := seen[index]; ok {
			continue
		}
		seen[index] = struct{}{}
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if independent {
			p.syncKeyLocks[index].RLock()
		} else {
			p.syncKeyLocks[index].Lock()
		}
	}
	return func() {
		for index := len(indexes) - 1; index >= 0; index-- {
			if independent {
				p.syncKeyLocks[indexes[index]].RUnlock()
			} else {
				p.syncKeyLocks[indexes[index]].Unlock()
			}
		}
	}
}

func syncKeyLockIndex(key string) int {
	const offset32 = uint32(2166136261)
	const prime32 = uint32(16777619)
	hash := offset32
	for index := 0; index < len(key); index++ {
		hash ^= uint32(key[index])
		hash *= prime32
	}
	return int(hash % syncKeyLockStripeCount)
}

// currentSyncItems 在获得按键同步锁后重新校验 Badger 中的当前事实。
// 键已被 ForceDeleteLocal 删除或快照已过期时，不得再把旧快照写入远端。
func (p *PrefixedBadgerDB[T]) currentSyncItems(items []*SyncQueueItem[T]) ([]*SyncQueueItem[T], error) {
	current := make([]*SyncQueueItem[T], 0, len(items))
	err := p.manager.db.View(func(txn *badger.Txn) error {
		for _, snapshot := range items {
			if snapshot == nil || snapshot.Key == "" {
				continue
			}
			if !snapshot.fromSyncQueue {
				current = append(current, snapshot)
				continue
			}
			entry, err := txn.Get([]byte(snapshot.Key))
			if err == badger.ErrKeyNotFound {
				continue
			}
			if err != nil {
				return err
			}
			// 原件身份和实际编码均核验，不能仅凭MVCC号跳过坏原件读取。
			var wrapper SyncQueueItem[T]
			unchanged := false
			if err := entry.Value(func(value []byte) error {
				if snapshot.readProof.matches(p.manager.db, snapshot.Key, entry.Version(), snapshot.UpdatedAt, value) && !snapshot.IsSynced && !snapshot.HandedOff {
					unchanged = true
					return nil
				}
				return json.Unmarshal(value, &wrapper)
			}); err != nil {
				return fmt.Errorf("反序列化当前同步数据失败 [key=%s]: %w", snapshot.Key, err)
			}
			if unchanged {
				current = append(current, snapshot)
				continue
			}

			if wrapper.IsSynced || wrapper.HandedOff || !wrapper.UpdatedAt.Equal(snapshot.UpdatedAt) {
				continue
			}
			current = append(current, snapshot)
		}
		return nil
	})
	return current, err
}

func (p *PrefixedBadgerDB[T]) confirmSyncSuccess(successKeys []string, snapshotTimes map[string]time.Time, candidates []syncAfterDeleteCandidate[T], proofs ...map[string]*syncQueueReadProof) ([]string, error) {
	return p.confirmSyncSuccessWithCursor(successKeys, snapshotTimes, candidates, nil, proofs...)
}

func (p *PrefixedBadgerDB[T]) confirmSyncSuccessWithCursor(successKeys []string, snapshotTimes map[string]time.Time, candidates []syncAfterDeleteCandidate[T], cursor *syncQueueCursorState, proofs ...map[string]*syncQueueReadProof) ([]string, error) {
	if len(successKeys) == 0 {
		return successKeys, nil
	}
	// 在获取 Badger 写锁前先判定 IsSyncAfterDelete 候选项，防止测试或业务钩子内重入存储写锁产生死锁。
	directDeleteItems := make(map[string]*T)
	if len(candidates) > 0 && !p.IsClosed() {
		for _, candidate := range candidates {
			if candidate.Key == "" || candidate.Item == nil {
				continue
			}
			needDelete, handled := p.shouldSyncAfterDeleteCandidate(candidate)
			if handled && needDelete {
				directDeleteItems[candidate.Key] = candidate.Item
			}
		}
	}
	confirmedKeys, removedPending, deletedItems, err := p.batchConfirmSyncedStatusWithDirectDeleteCursor(successKeys, snapshotTimes, directDeleteItems, cursor, proofs...)
	if err != nil {
		logx.Errorf("更新同步状态失败（下次循环将重试这些记录）[prefix=%s]: %v", p.prefix, err)
		return nil, err
	}
	p.incrementPendingCount(-removedPending)
	if len(deletedItems) > 0 {
		p.syncMetricsMu.Lock()
		p.syncMetrics.MetadataLocal.Attempts++
		p.syncMetrics.MetadataLocal.Committed++
		p.syncMetrics.MetadataLocal.Items += uint64(len(deletedItems))
		if len(deletedItems) > p.syncMetrics.MetadataLocal.MaxItems {
			p.syncMetrics.MetadataLocal.MaxItems = len(deletedItems)
		}
		p.syncMetricsMu.Unlock()
		p.onSyncAfterDeleteMu.RLock()
		fn := p.onSyncAfterDeleteFn
		p.onSyncAfterDeleteMu.RUnlock()
		if fn != nil {
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						logx.Errorf("执行 OnSyncAfterDelete 回调发生恐慌 [model=%T]: %v", *new(T), recovered)
					}
				}()
				fn(deletedItems)
			}()
		}
	}
	return confirmedKeys, nil
}

func (p *PrefixedBadgerDB[T]) collectConfirmedDeleteCandidates(candidates []syncAfterDeleteCandidate[T], confirmedKeys []string) []syncAfterDeleteCandidate[T] {
	confirmed := make(map[string]struct{}, len(confirmedKeys))
	for _, key := range confirmedKeys {
		confirmed[key] = struct{}{}
	}
	result := make([]syncAfterDeleteCandidate[T], 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := confirmed[candidate.Key]; ok {
			result = append(result, candidate)
		}
	}
	return result
}

func (p *PrefixedBadgerDB[T]) collectSyncAfterDeleteCandidates(items []*SyncQueueItem[T], successKeys []string) []syncAfterDeleteCandidate[T] {
	if len(items) == 0 || len(successKeys) == 0 {
		return nil
	}
	// Item 固定为 *T 指针类型；先通过零值指针判定是否实现 ISyncAfterDelete[T]，未实现则直接跳过 map/slice 分配。
	var zeroPtr *T
	if _, ok := any(zeroPtr).(ISyncAfterDelete[T]); !ok {
		return nil
	}
	var successSet map[string]struct{}
	if len(successKeys) > 1 {
		successSet = make(map[string]struct{}, len(successKeys))
		for _, key := range successKeys {
			successSet[key] = struct{}{}
		}
	}

	candidates := make([]syncAfterDeleteCandidate[T], 0, len(successKeys))
	for _, wrapper := range items {
		if wrapper == nil || wrapper.Item == nil {
			continue
		}
		if len(successKeys) == 1 {
			if wrapper.Key != successKeys[0] {
				continue
			}
		} else if _, ok := successSet[wrapper.Key]; !ok {
			continue
		}
		candidates = append(candidates, syncAfterDeleteCandidate[T]{
			Key:       wrapper.Key,
			Item:      wrapper.Item,
			UpdatedAt: wrapper.UpdatedAt,
		})
	}
	return candidates
}

func (p *PrefixedBadgerDB[T]) scheduleSyncAfterDelete(candidates []syncAfterDeleteCandidate[T]) {
	if len(candidates) == 0 {
		return
	}
	queueLen, added, updated := p.enqueueSyncAfterDeleteCandidates(candidates)
	if queueLen >= syncAfterDeleteQueueStep {
		level := queueLen / syncAfterDeleteQueueStep
		if queueLen%syncAfterDeleteQueueStep != 0 {
			level++
		}
		p.sadQueueMu.Lock()
		shouldLog := level > p.sadQueueLogLevel
		if shouldLog {
			p.sadQueueLogLevel = level
		}
		p.sadQueueMu.Unlock()
		if shouldLog {
			logx.Infof("异步删除队列积压 [prefix=%s, pending=%d, added=%d, updated=%d]", p.prefix, queueLen, added, updated)
		}
	}
	select {
	case p.sadTrigger <- struct{}{}:
	default:
	}
}

func (p *PrefixedBadgerDB[T]) enqueueSyncAfterDeleteCandidates(candidates []syncAfterDeleteCandidate[T]) (queueLen, added, updated int) {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()

	for _, candidate := range candidates {
		if candidate.Key == "" || candidate.Item == nil {
			continue
		}
		existing, exists := p.sadQueueItems[candidate.Key]
		if exists {
			if candidate.UpdatedAt.Before(existing.UpdatedAt) {
				continue
			}
			updated++
			p.sadQueueItems[candidate.Key] = candidate
			continue
		}
		p.sadQueueOrder = append(p.sadQueueOrder, candidate.Key)
		p.sadQueueItems[candidate.Key] = candidate
		added++
	}

	return len(p.sadQueueOrder), added, updated
}

func (p *PrefixedBadgerDB[T]) startSyncAfterDeleteWorker() {
	p.sadOnce.Do(func() {
		p.wg.Add(1)
		go p.runSyncAfterDeleteWorker()
	})
}

func (p *PrefixedBadgerDB[T]) runSyncAfterDeleteWorker() {
	defer p.wg.Done()

	for {
		select {
		case <-p.closeCh:
			return
		case <-p.sadTrigger:
			if !p.waitSyncAfterDeleteCoalesce() {
				return
			}
			for {
				batch := p.takeSyncAfterDeleteBatch(syncAfterDeleteBatchSize)
				if len(batch) == 0 {
					break
				}
				batchStart := time.Now()
				processed, deleted := p.processSyncAfterDelete(batch)
				remaining := p.getSyncAfterDeleteQueueLength()
				if duration := time.Since(batchStart); duration > syncAfterDeleteSlowBatch {
					logx.Infof("异步删除批处理较慢 [prefix=%s, batch=%d, deleted=%d, remaining=%d, cost=%v]", p.prefix, processed, deleted, remaining, duration)
				}
			}
		}
	}
}

func (p *PrefixedBadgerDB[T]) waitSyncAfterDeleteCoalesce() bool {
	if syncAfterDeleteCoalesce <= 0 {
		return true
	}
	timer := time.NewTimer(syncAfterDeleteCoalesce)
	defer timer.Stop()

	select {
	case <-p.closeCh:
		return false
	case <-timer.C:
		return true
	}
}

func (p *PrefixedBadgerDB[T]) takeSyncAfterDeleteBatch(limit int) []syncAfterDeleteCandidate[T] {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()

	if len(p.sadQueueOrder) == 0 {
		return nil
	}
	if limit <= 0 || limit > len(p.sadQueueOrder) {
		limit = len(p.sadQueueOrder)
	}

	keys := append([]string(nil), p.sadQueueOrder[:limit]...)
	batch := make([]syncAfterDeleteCandidate[T], 0, len(keys))
	for _, key := range keys {
		candidate, ok := p.sadQueueItems[key]
		if !ok {
			continue
		}
		batch = append(batch, candidate)
		delete(p.sadQueueItems, key)
	}
	remaining := len(p.sadQueueOrder) - limit
	copy(p.sadQueueOrder, p.sadQueueOrder[limit:])
	for index := remaining; index < len(p.sadQueueOrder); index++ {
		p.sadQueueOrder[index] = ""
	}
	p.sadQueueOrder = p.sadQueueOrder[:remaining]
	if len(p.sadQueueOrder) < syncAfterDeleteQueueStep {
		p.sadQueueLogLevel = 0
	}
	return batch
}

func (p *PrefixedBadgerDB[T]) getSyncAfterDeleteQueueLength() int {
	p.sadQueueMu.Lock()
	defer p.sadQueueMu.Unlock()
	return len(p.sadQueueOrder)
}

func (p *PrefixedBadgerDB[T]) processSyncAfterDelete(candidates []syncAfterDeleteCandidate[T]) (processed, deleted int) {
	if len(candidates) == 0 || p.IsClosed() {
		return 0, 0
	}
	toDelete := make([]syncAfterDeleteCandidate[T], 0, len(candidates))
	for _, candidate := range candidates {
		if p.IsClosed() {
			return processed, deleted
		}
		if candidate.Item == nil {
			continue
		}
		processed++

		needDelete, handled := p.shouldSyncAfterDeleteCandidate(candidate)
		if handled && needDelete {
			toDelete = append(toDelete, candidate)
		}
	}
	if len(toDelete) == 0 {
		return processed, 0
	}
	for start := 0; start < len(toDelete); start += syncAfterDeleteTxnChunkSize {
		if p.IsClosed() {
			return processed, deleted
		}
		end := start + syncAfterDeleteTxnChunkSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		deleted += p.deleteSyncedKeysBatch(toDelete[start:end])
	}
	return processed, deleted
}

func (p *PrefixedBadgerDB[T]) shouldSyncAfterDeleteCandidate(candidate syncAfterDeleteCandidate[T]) (needDelete bool, handled bool) {
	syncAfterDelete, ok := any(candidate.Item).(ISyncAfterDelete[T])
	if !ok {
		return false, false
	}

	start := time.Now()
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logx.Errorf("IsSyncAfterDelete 执行发生恐慌 [key=%s, model=%T]: %v", candidate.Key, candidate.Item, recovered)
				needDelete = false
			}
		}()
		needDelete = syncAfterDelete.IsSyncAfterDelete()
	}()
	if cost := time.Since(start); cost > 200*time.Millisecond {
		logx.Infof("IsSyncAfterDelete 执行较慢 [key=%s, cost=%v]", candidate.Key, cost)
	}
	return needDelete, true
}

func (p *PrefixedBadgerDB[T]) deleteSyncedKeysBatch(candidates []syncAfterDeleteCandidate[T]) int {
	if len(candidates) == 0 || p.IsClosed() {
		return 0
	}
	deleted := 0
	var deletedItems []*T
	err := p.updateWriteBehindTransactionKind(localCommitMetadata, len(candidates), func(txn *badger.Txn) error {
		deleted = 0
		deletedItems = deletedItems[:0]
		for _, candidate := range candidates {
			if _, sqErr := txn.Get([]byte(p.syncQueueKey(candidate.Key))); sqErr == nil {
				continue
			} else if sqErr != badger.ErrKeyNotFound {
				return sqErr
			}
			item, err := txn.Get([]byte(candidate.Key))
			if err != nil {
				if err == badger.ErrKeyNotFound {
					continue
				}
				return err
			}

			var wrapper SyncQueueItem[T]
			if err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, &wrapper)
			}); err != nil {
				return err
			}

			if wrapper.IsDeleted || wrapper.HandedOff || !wrapper.IsSynced {
				continue
			}
			if !wrapper.UpdatedAt.Equal(candidate.UpdatedAt) {
				continue
			}

			if err := txn.Delete([]byte(candidate.Key)); err != nil {
				return err
			}
			deleted++
			if candidate.Item != nil {
				deletedItems = append(deletedItems, candidate.Item)
			}
		}
		return nil
	})
	if err != nil {
		if len(candidates) > 1 {
			// 大批或个别损坏条目触发事务失败时二分隔离，避免好条目重复逐条刷盘。
			mid := len(candidates) / 2
			return p.deleteSyncedKeysBatch(candidates[:mid]) + p.deleteSyncedKeysBatch(candidates[mid:])
		}
		logx.Errorf("异步删除本地同步缓存失败 [%s]: %v", candidates[0].Key, err)
		return 0
	}
	if len(deletedItems) > 0 {
		p.onSyncAfterDeleteMu.RLock()
		fn := p.onSyncAfterDeleteFn
		p.onSyncAfterDeleteMu.RUnlock()
		if fn != nil {
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						logx.Errorf("执行 OnSyncAfterDelete 回调发生恐慌 [model=%T]: %v", *new(T), recovered)
					}
				}()
				fn(deletedItems)
			}()
		}
	}
	return deleted
}

func (p *PrefixedBadgerDB[T]) onSyncAfter(items []*SyncQueueItem[T]) {
	if len(items) == 0 {
		return
	}
	if iosa, ok := any(items[0].Item).(IOnSyncAfter[T]); ok {
		//如果异常不影响主流程，可以忽略错误
		// defer func() {
		// 	if err := recover(); err != nil {
		// 		logx.Errorf("执行 OnSyncAfter 发生恐慌: %v", err)
		// 	}
		// }()
		err := iosa.OnSyncAfter(items)
		if err != nil {
			logx.Errorf("执行 OnSyncAfter 失败: %v", err)
		}
	}
}
func setHashCode(item any) {
	if item == nil {
		return
	}
	if rowCode, ok := item.(types.IRowCode); ok {
		hash := rowCode.GetHash()
		if hash == "" {
			logx.Errorf("IRowCode GetHash 返回空字符串，可能导致 key 生成失败")
		}
		rowCode.SetHashcode(hash)
	}
}

func isFatalSyncError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	message := strings.ToLower(err.Error())
	fatalMessages := []string{
		"transaction has already been committed",
		"transaction has already been rolled back",
		"rows are closed",
		"bad connection",
		"invalid connection",
		"commands out of sync",
		"broken pipe",
		"connection reset by peer",
		"connection refused",
		"connection is already closed",
		"database is closed",
		"context canceled",
		"context deadline exceeded",
	}
	for _, fatalMessage := range fatalMessages {
		if strings.Contains(message, fatalMessage) {
			return true
		}
	}
	return false
}

type fatalSyncActionObserver struct {
	types.IDataAction
	fatalErr error
}

type fatalSyncExistsActionObserver struct {
	*fatalSyncActionObserver
	exists func(interface{}) (bool, error)
}

func newFatalSyncActionObserver(action types.IDataAction) *fatalSyncActionObserver {
	return &fatalSyncActionObserver{IDataAction: action}
}

func (o *fatalSyncActionObserver) capture(err error) error {
	if o.fatalErr == nil && isFatalSyncError(err) {
		o.fatalErr = err
	}
	return err
}

func (o *fatalSyncActionObserver) action() types.IDataAction {
	if existsAction, ok := o.IDataAction.(interface {
		Exists(interface{}) (bool, error)
	}); ok {
		return &fatalSyncExistsActionObserver{fatalSyncActionObserver: o, exists: existsAction.Exists}
	}
	return o
}

func (o *fatalSyncActionObserver) err() error         { return o.fatalErr }
func (o *fatalSyncActionObserver) Transaction() error { return o.capture(o.IDataAction.Transaction()) }
func (o *fatalSyncActionObserver) Insert(data interface{}) error {
	return o.capture(o.IDataAction.Insert(data))
}
func (o *fatalSyncActionObserver) Update(data interface{}) error {
	return o.capture(o.IDataAction.Update(data))
}
func (o *fatalSyncActionObserver) Delete(data interface{}) error {
	return o.capture(o.IDataAction.Delete(data))
}
func (o *fatalSyncActionObserver) Commit() error   { return o.capture(o.IDataAction.Commit()) }
func (o *fatalSyncActionObserver) Rollback() error { return o.capture(o.IDataAction.Rollback()) }
func (o *fatalSyncExistsActionObserver) Exists(data interface{}) (bool, error) {
	exists, err := o.exists(data)
	return exists, o.capture(err)
}

func (p *PrefixedBadgerDB[T]) syncStopped() bool {
	select {
	case <-p.closeCh:
		return true
	default:
		return false
	}
}

// 批量插入（使用事务）
func (p *PrefixedBadgerDB[T]) batchInsertWithErrorHandling(items []*SyncQueueItem[T], syncAction types.IDataAction) []string {
	if len(items) == 0 {
		return nil
	}
	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}
	successKeys := make([]string, 0, len(items))

	//  开启事务（批量操作）
	if err := syncAction.Transaction(); err != nil {
		if isFatalSyncError(err) {
			logx.Errorf("开启事务遇到致命错误，取消批量插入: %v", err)
			return nil
		}
		logx.Infow("persistence_transaction_fallback",
			logx.Field("operation", "insert"),
			logx.Field("fallback", "individual"),
			logx.Field("error", err),
		)
		return p.insertItemsOneByOneWithAction(items, syncAction)
	}

	// 在事务中逐条插入
	hasError := false
	fatalError := false
insertLoop:
	for _, wrapper := range items {
		if p.syncStopped() {
			logx.Infof("实例已关闭，停止批量插入 [prefix=%s]", p.prefix)
			break
		}
		if wrapper.Item == nil {
			continue
		}
		//  先检查数据是否存在（如果支持）
		shouldUpdate := false
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止批量插入 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break insertLoop
			}
			if err == nil && exists {
				shouldUpdate = true
				logx.Infof("数据已存在，直接更新 [%s]", wrapper.Key)
			}
		}
		var err error
		if shouldUpdate {
			// 直接更新
			err = syncAction.Update(wrapper.Item)
		} else {
			// 尝试插入
			err = syncAction.Insert(wrapper.Item)
		}
		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止批量插入 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break
			}

			//  处理主键/唯一索引冲突 - 尝试更新
			if strings.Contains(err.Error(), "Duplicate entry") ||
				strings.Contains(err.Error(), "Error 1062") ||
				strings.Contains(err.Error(), "duplicate key") ||
				strings.Contains(err.Error(), "UNIQUE constraint failed") {

				logx.Infof("插入冲突（唯一索引），尝试更新 [%s]: %v", wrapper.Key, err)

				//  尝试更新
				updateErr := syncAction.Update(wrapper.Item)
				if updateErr == nil {
					wrapper.IsSynced = true

					successKeys = append(successKeys, wrapper.Key)
					logx.Infof(" 插入冲突，更新成功 [%s]", wrapper.Key)
					continue
				}
				if isFatalSyncError(updateErr) {
					logx.Errorf("插入冲突后更新遇到致命错误，停止批量插入 [%s]: %v", wrapper.Key, updateErr)
					hasError = true
					fatalError = true
					break insertLoop
				}

				//  更新也失败，详细记录错误
				logx.Errorf("插入冲突后更新失败 [%s]: 插入错误=%v, 更新错误=%v", wrapper.Key, err, updateErr)
				hasError = true
				continue
			}

			// 其他错误
			logx.Errorf("插入失败 [%s]: %v", wrapper.Key, err)
			hasError = true
			continue
		}

		wrapper.IsSynced = true

		// 插入成功且不需要物理删除
		successKeys = append(successKeys, wrapper.Key)
	}
	if fatalError {
		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("致命错误后回滚失败: %v", rollbackErr)
		}
		return nil
	}

	//  提交事务
	if err := syncAction.Commit(); err != nil {
		logx.Infow("persistence_commit_fallback",
			logx.Field("operation", "insert"),
			logx.Field("fallback", "rollback_then_individual"),
			logx.Field("error", err),
		)

		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("回滚失败: %v", rollbackErr)
			if isFatalSyncError(rollbackErr) {
				return nil
			}
		}
		if isFatalSyncError(err) {
			return nil
		}

		//  降级为逐条处理（会重试插入->更新）
		successKeys = p.insertItemsOneByOneWithAction(items, syncAction)
	}

	if hasError {
		logx.Errorf("批量插入部分失败，成功: %d, 总数: %d",
			len(successKeys), len(items))
	} else {
		logx.Infof(" 批量插入完成，成功: %d, 总数: %d",
			len(successKeys), len(items))
	}

	return successKeys //  只返回需要更新同步状态的 keys
}

// 带超时的批量更新
func (p *PrefixedBadgerDB[T]) batchUpdateWithErrorHandling(items []*SyncQueueItem[T], syncAction types.IDataAction) []string {
	if len(items) == 0 {
		return nil
	}
	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}
	successKeys := make([]string, 0, len(items))

	//  开启事务
	if err := syncAction.Transaction(); err != nil {
		if isFatalSyncError(err) {
			logx.Errorf("开启事务遇到致命错误，取消批量更新: %v", err)
			return nil
		}
		logx.Infow("persistence_transaction_fallback",
			logx.Field("operation", "update"),
			logx.Field("fallback", "individual"),
			logx.Field("error", err),
		)
		return p.updateItemsOneByOneWithAction(items, syncAction)
	}

	//  确保事务一定被提交或回滚
	committed := false
	defer func() {
		if !committed {
			logx.Errorf("检测到未提交的事务，自动回滚")
			syncAction.Rollback()
		}
	}()

	hasError := false
	fatalError := false

	// 在事务中逐条更新
updateLoop:
	for _, wrapper := range items {
		if wrapper.Item == nil {
			continue
		}
		shouldInsert := true
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止批量更新 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break updateLoop
			}
			if err == nil && exists {
				shouldInsert = false
				logx.Infof("数据已存在，直接更新 [%s]", wrapper.Key)
			}
		}

		var err error
		if shouldInsert {
			err = syncAction.Insert(wrapper.Item)
		} else {
			err = syncAction.Update(wrapper.Item)
		}

		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止批量更新 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break
			}

			//  处理 shouldInsert 路径的插入冲突 — 降级为更新
			if shouldInsert &&
				(strings.Contains(err.Error(), "Duplicate entry") ||
					strings.Contains(err.Error(), "Error 1062") ||
					strings.Contains(err.Error(), "duplicate key") ||
					strings.Contains(err.Error(), "UNIQUE constraint failed")) {
				logx.Infof("shouldInsert 插入冲突，降级为更新 [%s]: %v", wrapper.Key, err)
				updateErr := syncAction.Update(wrapper.Item)
				if updateErr == nil {
					successKeys = append(successKeys, wrapper.Key)
					continue
				}
				if isFatalSyncError(updateErr) {
					logx.Errorf("插入冲突后更新遇到致命错误，停止批量更新 [%s]: %v", wrapper.Key, updateErr)
					hasError = true
					fatalError = true
					break updateLoop
				}
				logx.Errorf("降级更新也失败 [%s]: %v", wrapper.Key, updateErr)
				hasError = true
				continue
			}

			if strings.Contains(err.Error(), "record not found") ||
				strings.Contains(err.Error(), "no rows") {
				logx.Infof("记录不存在，尝试插入 [%s]", wrapper.Key)

				err = syncAction.Insert(wrapper.Item)
				if err == nil {
					successKeys = append(successKeys, wrapper.Key)
					continue
				}
				if isFatalSyncError(err) {
					logx.Errorf("记录不存在后插入遇到致命错误，停止批量更新 [%s]: %v", wrapper.Key, err)
					hasError = true
					fatalError = true
					break updateLoop
				}

				if strings.Contains(err.Error(), "duplicate key") ||
					strings.Contains(err.Error(), "UNIQUE constraint failed") {
					logx.Debugw("persistence_conflict_retry",
						logx.Field("operation", "update"),
						logx.Field("key", wrapper.Key),
					)
					err = syncAction.Update(wrapper.Item)
					if err == nil {
						successKeys = append(successKeys, wrapper.Key)
						continue
					}
					if isFatalSyncError(err) {
						logx.Errorf("插入冲突后重试更新遇到致命错误，停止批量更新 [%s]: %v", wrapper.Key, err)
						hasError = true
						fatalError = true
						break updateLoop
					}
				}

				logx.Errorf("插入失败 [%s]: %v", wrapper.Key, err)
				hasError = true
				continue
			}

			logx.Errorf("更新失败 [%s]: %v", wrapper.Key, err)
			hasError = true
			continue
		}

		wrapper.IsSynced = true

		successKeys = append(successKeys, wrapper.Key)
	}

	//  提交或回滚事务
	if hasError {
		logx.Errorf("批量更新遇到错误，回滚事务")
		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("回滚失败: %v", rollbackErr)
			if isFatalSyncError(rollbackErr) {
				committed = true
				return nil
			}
		}
		committed = true
		if fatalError {
			return nil
		}
		return p.updateItemsOneByOneWithAction(items, syncAction)
	}

	if err := syncAction.Commit(); err != nil {
		logx.Errorf("提交事务失败: %v", err)
		committed = true

		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("回滚失败: %v", rollbackErr)
			if isFatalSyncError(rollbackErr) {
				return nil
			}
		}
		if isFatalSyncError(err) {
			return nil
		}

		return p.updateItemsOneByOneWithAction(items, syncAction)
	}

	committed = true

	if hasError {
		logx.Errorf("批量更新部分失败，成功: %d, 总数: %d",
			len(successKeys), len(items))
	}

	return successKeys
}

// 批量删除（使用事务）- 增强版
func (p *PrefixedBadgerDB[T]) batchDeleteWithErrorHandling(items []*SyncQueueItem[T], syncAction types.IDataAction) []string {
	if len(items) == 0 {
		return nil
	}

	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}

	successKeys := make([]string, 0, len(items))

	//  开启事务（批量操作）
	if err := syncAction.Transaction(); err != nil {
		if isFatalSyncError(err) {
			logx.Errorf("开启事务遇到致命错误，取消批量删除: %v", err)
			return nil
		}
		logx.Infow("persistence_transaction_fallback",
			logx.Field("operation", "delete"),
			logx.Field("fallback", "individual"),
			logx.Field("error", err),
		)
		return p.deleteItemsOneByOne(items, syncAction)
	}

	// 在事务中逐条删除
	hasError := false
	fatalError := false
deleteLoop:
	for _, wrapper := range items {
		if wrapper.Item == nil {
			continue
		}

		//  删除前检查数据是否存在
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止批量删除 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break deleteLoop
			}
			if err == nil && !exists {
				logx.Infof("数据不存在，跳过删除 [%s]", wrapper.Key)
				successKeys = append(successKeys, wrapper.Key)
				continue
			}

		}

		err := syncAction.Delete(wrapper.Item)

		if err == nil {
			// 事务内 Delete 返回 nil 即视为成功，不在未提交事务内做 Exists 验证
			// （Exists 走独立连接，看不到未提交删除，会产生误报导致无限重试）
			successKeys = append(successKeys, wrapper.Key)
			wrapper.IsSynced = true
		}

		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止批量删除 [%s]: %v", wrapper.Key, err)
				hasError = true
				fatalError = true
				break
			}
			//  处理记录不存在 - 视为成功
			if strings.Contains(err.Error(), "record not found") ||
				strings.Contains(err.Error(), "no rows") {
				logx.Infof("删除目标不存在，跳过 [%s]", wrapper.Key)
				successKeys = append(successKeys, wrapper.Key)
				continue
			}

			logx.Errorf("删除失败 [%s]: %v", wrapper.Key, err)
			hasError = true
			continue
		}
	}
	if fatalError {
		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("致命错误后回滚失败: %v", rollbackErr)
		}
		return nil
	}

	//  提交事务
	if err := syncAction.Commit(); err != nil {
		logx.Infow("persistence_commit_fallback",
			logx.Field("operation", "delete"),
			logx.Field("fallback", "rollback_then_individual"),
			logx.Field("error", err),
		)

		if rollbackErr := syncAction.Rollback(); rollbackErr != nil {
			logx.Errorf("回滚失败: %v", rollbackErr)
			if isFatalSyncError(rollbackErr) {
				return nil
			}
		}
		if isFatalSyncError(err) {
			return nil
		}

		successKeys = p.deleteItemsOneByOne(items, syncAction)
	}
	// 注意：不在 Commit 后再做 Exists 复核。
	// Commit 后事务已结束，Exists 能看到最终状态；但存在两种死循环场景：
	//   1. 业务使用软删除（写 deleted_at），Exists 不过滤该字段 → 永远返回 true
	//   2. Delete 命中 0 行但未报错（删除条件与主键不完全匹配）→ Commit 成功但数据未变，Exists 返回 true
	// 以上两种情况都会导致 key 永远留在队列、每秒重试，形成死循环。
	// Delete() + Commit() 均返回 nil 即视为远端删除成功。
	// 并发重写场景由新写入自身的 sync 队列条目负责处理，此处无需额外检测。

	// 物理删除本地缓存
	for _, key := range successKeys {
		if err := p.delete(key, false); err != nil {
			logx.Errorf("物理删除本地缓存失败 [%s]: %v", key, err)
		}
	}

	if hasError {
		logx.Errorf("批量删除部分失败，成功: %d/%d", len(successKeys), len(items))
	} else {
		logx.Infof(" 批量删除完成，成功: %d/%d", len(successKeys), len(items))
	}

	return successKeys
}

// 逐条插入（无事务）- 增强错误处理
func (p *PrefixedBadgerDB[T]) insertItemsOneByOne(items []*SyncQueueItem[T]) []string {
	return p.insertItemsOneByOneWithAction(items, nil)
}

func (p *PrefixedBadgerDB[T]) insertItemsOneByOneWithAction(items []*SyncQueueItem[T], fallbackAction types.IDataAction) []string {
	successKeys := make([]string, 0, len(items))
	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}
insertOneByOneLoop:
	for _, wrapper := range items {
		if p.syncStopped() {
			logx.Infof("实例已关闭，停止逐条插入 [prefix=%s]", p.prefix)
			break
		}
		if wrapper.Item == nil {
			continue
		}

		wrapper.IsSynced = false
		wrapper.HandedOff = false
		syncAction := fallbackAction
		if syncAction == nil {
			syncAction = p.getDataAction(wrapper.Item)
		}

		//  先检查数据是否存在（如果支持）
		shouldUpdate := false
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止逐条插入 [%s]: %v", wrapper.Key, err)
				break insertOneByOneLoop
			}
			if err == nil && exists {
				shouldUpdate = true
				logx.Infof("数据已存在，直接更新 [%s]", wrapper.Key)
			}
		}
		var err error
		if shouldUpdate {
			// 直接更新
			err = syncAction.Update(wrapper.Item)
		} else {
			// 尝试插入
			err = syncAction.Insert(wrapper.Item)
		}
		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止逐条插入 [%s]: %v", wrapper.Key, err)
				break
			}
			//  处理主键/唯一索引冲突 - 尝试更新
			if strings.Contains(err.Error(), "Duplicate entry") ||
				strings.Contains(err.Error(), "Error 1062") ||
				strings.Contains(err.Error(), "duplicate key") ||
				strings.Contains(err.Error(), "UNIQUE constraint failed") {

				logx.Infof("插入冲突（唯一索引），尝试更新 [%s]: %v", wrapper.Key, err)

				updateErr := syncAction.Update(wrapper.Item)
				if updateErr == nil {
					wrapper.IsSynced = true

					successKeys = append(successKeys, wrapper.Key)
					logx.Infof(" 插入冲突，更新成功 [%s]", wrapper.Key)
					continue
				}
				if isFatalSyncError(updateErr) {
					logx.Errorf("插入冲突后更新遇到致命错误，停止逐条插入 [%s]: %v", wrapper.Key, updateErr)
					break insertOneByOneLoop
				}

				logx.Errorf("插入冲突后更新失败 [%s]: 插入错误=%v, 更新错误=%v", wrapper.Key, err, updateErr)
				continue
			}

			logx.Errorf("插入失败 [%s]: %v", wrapper.Key, err)
			continue
		}

		wrapper.IsSynced = true

		successKeys = append(successKeys, wrapper.Key)
	}

	logx.Infof(" 逐条插入完成，成功: %d/%d", len(successKeys), len(items))
	return successKeys
}

// 逐条更新（无事务）
func (p *PrefixedBadgerDB[T]) updateItemsOneByOne(items []*SyncQueueItem[T]) []string {
	return p.updateItemsOneByOneWithAction(items, nil)
}

func (p *PrefixedBadgerDB[T]) updateItemsOneByOneWithAction(items []*SyncQueueItem[T], fallbackAction types.IDataAction) []string {
	successKeys := make([]string, 0, len(items))
	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}
updateOneByOneLoop:
	for _, wrapper := range items {
		if p.syncStopped() {
			logx.Infof("实例已关闭，停止逐条更新 [prefix=%s]", p.prefix)
			break
		}
		if wrapper.Item == nil {
			continue
		}
		wrapper.IsSynced = false
		wrapper.HandedOff = false
		syncAction := fallbackAction
		if syncAction == nil {
			syncAction = p.getDataAction(wrapper.Item)
		}

		//  先检查数据是否存在（如果支持）
		shouldUpdate := false
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止逐条更新 [%s]: %v", wrapper.Key, err)
				break updateOneByOneLoop
			}
			if err == nil && exists {
				shouldUpdate = true
				logx.Infof("数据已存在，直接更新 [%s]", wrapper.Key)
			}
		}

		var err error
		if shouldUpdate {
			// 直接更新
			err = syncAction.Update(wrapper.Item)
		} else {
			// 尝试插入
			err = syncAction.Insert(wrapper.Item)
		}
		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止逐条更新 [%s]: %v", wrapper.Key, err)
				break
			}
			//  处理记录不存在 - 尝试插入
			if strings.Contains(err.Error(), "record not found") ||
				strings.Contains(err.Error(), "no rows") {
				logx.Infof("记录不存在，尝试插入 [%s]", wrapper.Key)

				err = syncAction.Insert(wrapper.Item)
				if err == nil {
					successKeys = append(successKeys, wrapper.Key)
					continue
				}
				if isFatalSyncError(err) {
					logx.Errorf("记录不存在后插入遇到致命错误，停止逐条更新 [%s]: %v", wrapper.Key, err)
					break updateOneByOneLoop
				}

				// 插入也失败（可能是主键冲突，再尝试更新）
				if strings.Contains(err.Error(), "duplicate key") ||
					strings.Contains(err.Error(), "UNIQUE constraint failed") {
					logx.Debugw("persistence_conflict_retry",
						logx.Field("operation", "update"),
						logx.Field("key", wrapper.Key),
					)
					err = syncAction.Update(wrapper.Item)
					if err == nil {
						successKeys = append(successKeys, wrapper.Key)
						continue
					}
					if isFatalSyncError(err) {
						logx.Errorf("插入冲突后重试更新遇到致命错误，停止逐条更新 [%s]: %v", wrapper.Key, err)
						break updateOneByOneLoop
					}
				}

				logx.Errorf("插入失败 [%s]: %v", wrapper.Key, err)
				continue
			}

			logx.Errorf("更新失败 [%s]: %v", wrapper.Key, err)
			continue
		}
		wrapper.IsSynced = true
		successKeys = append(successKeys, wrapper.Key)

	}

	return successKeys
}

// 逐条删除（无事务）
func (p *PrefixedBadgerDB[T]) deleteItemsOneByOne(items []*SyncQueueItem[T], syncAction types.IDataAction) []string {
	successKeys := make([]string, 0, len(items))
	//  检查是否支持 Exists 方法
	type IExists interface {
		Exists(data interface{}) (bool, error)
	}
deleteOneByOneLoop:
	for _, wrapper := range items {
		if p.syncStopped() {
			logx.Infof("实例已关闭，停止逐条删除 [prefix=%s]", p.prefix)
			break
		}
		if wrapper.Item == nil {
			continue
		}
		if existsChecker, ok := syncAction.(IExists); ok {
			exists, err := existsChecker.Exists(wrapper.Item)
			if isFatalSyncError(err) {
				logx.Errorf("检查数据是否存在遇到致命错误，停止逐条删除 [%s]: %v", wrapper.Key, err)
				break deleteOneByOneLoop
			}
			if err == nil && !exists {
				logx.Infof("数据不存在，跳过删除 [%s]", wrapper.Key)
				successKeys = append(successKeys, wrapper.Key)
				continue
			}
		}
		wrapper.IsSynced = false
		wrapper.HandedOff = false
		err := syncAction.Delete(wrapper.Item)

		if err != nil {
			if isFatalSyncError(err) {
				logx.Errorf("致命同步错误，停止逐条删除 [%s]: %v", wrapper.Key, err)
				break
			}
			//  处理记录不存在 - 视为成功
			if strings.Contains(err.Error(), "record not found") ||
				strings.Contains(err.Error(), "no rows") {
				logx.Infof("删除目标不存在，跳过 [%s]", wrapper.Key)
				successKeys = append(successKeys, wrapper.Key)

				// 物理删除本地缓存
				if err1 := p.delete(wrapper.Key, false); err1 != nil {
					logx.Errorf("物理删除本地缓存失败 [%s]: %v", wrapper.Key, err1)
				}
				continue
			}

			//  处理 WHERE 条件缺失 - 这是编程错误
			if strings.Contains(err.Error(), "WHERE conditions required") {
				logx.Errorf("删除条件缺失 [%s]，需要检查 Delete 实现: %v", wrapper.Key, err)
				// 不加入成功列表，等待重试
				continue
			}

			logx.Errorf("删除失败 [%s]: %v", wrapper.Key, err)
			continue
		}

		// 删除成功
		successKeys = append(successKeys, wrapper.Key)
		wrapper.IsSynced = true
		// 物理删除本地缓存
		if err1 := p.delete(wrapper.Key, false); err1 != nil {
			logx.Errorf("物理删除本地缓存失败 [%s]: %v", wrapper.Key, err1)
		}
	}

	return successKeys
}

// 批量更新同步状态（CAS 模式，避免覆盖）
func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatus(keys []string, snapshotTimes map[string]time.Time) error {
	_, err := p.batchUpdateSyncedStatusKeys(keys, snapshotTimes)
	return err
}

func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatusCount(keys []string, snapshotTimes map[string]time.Time) (int, error) {
	confirmedKeys, err := p.batchUpdateSyncedStatusKeys(keys, snapshotTimes)
	return len(confirmedKeys), err
}

func (p *PrefixedBadgerDB[T]) batchUpdateSyncedStatusKeys(keys []string, snapshotTimes map[string]time.Time) ([]string, error) {
	confirmed, _, err := p.batchConfirmSyncedStatus(keys, snapshotTimes)
	return confirmed, err
}

// batchConfirmSyncedStatus 分开返回幂等确认和实际移除的 pending；旧 ACK 不得重复扣减计数。
func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatus(keys []string, snapshotTimes map[string]time.Time, proofs ...map[string]*syncQueueReadProof) ([]string, int, error) {
	confirmedKeys, removedPending, _, err := p.batchConfirmSyncedStatusWithDirectDelete(keys, snapshotTimes, nil, proofs...)
	return confirmedKeys, removedPending, err
}

func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatusWithDirectDelete(keys []string, snapshotTimes map[string]time.Time, directDeleteItems map[string]*T, proofs ...map[string]*syncQueueReadProof) ([]string, int, []*T, error) {
	return p.batchConfirmSyncedStatusWithDirectDeleteCursor(keys, snapshotTimes, directDeleteItems, nil, proofs...)
}

func (p *PrefixedBadgerDB[T]) batchConfirmSyncedStatusWithDirectDeleteCursor(keys []string, snapshotTimes map[string]time.Time, directDeleteItems map[string]*T, cursor *syncQueueCursorState, proofs ...map[string]*syncQueueReadProof) ([]string, int, []*T, error) {
	if len(keys) == 0 {
		return nil, 0, nil, nil
	}
	removeQueue := func(txn *badger.Txn, key string) (bool, error) {
		queueKey := []byte(p.syncQueueKey(key))
		if _, err := txn.Get(queueKey); err != nil {
			if err == badger.ErrKeyNotFound {
				return false, nil
			}
			return false, err
		}
		return true, txn.Delete(queueKey)
	}

	now := time.Now()
	stamp, stampErr := json.Marshal(now)

	// ErrConflict 时最多重试 3 次（业务层并发写同一 key 时需要重试）
	const maxRetries = 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		confirmedKeys := make([]string, 0, len(keys))
		removedPending := 0
		var deletedItems []*T
		var removedSQKeys map[string]bool
		err := p.updateWriteBehindTransaction(func(txn *badger.Txn) error {
			confirmedKeys = confirmedKeys[:0]
			removedPending = 0
			deletedItems = deletedItems[:0]
			removedSQKeys = make(map[string]bool, len(keys))
			// Badger事务内待写项的Version为readTs，不能将已改写的重复key误认原MVCC版本。
			written := make(map[string]bool, len(keys))
			for _, key := range keys {
				sqKey := p.syncQueueKey(key)
				item, err := txn.Get([]byte(key))
				if err != nil {
					if err == badger.ErrKeyNotFound {
						// 远程删除成功后本地数据已物理移除，清理队列并计为确认。
						removed, err := removeQueue(txn, key)
						if err != nil {
							return err
						}
						if removed {
							removedPending++
						}
						removedSQKeys[sqKey] = true
						confirmedKeys = append(confirmedKeys, key)
						continue
					}
					logx.Errorf("获取key失败 [%s]: %v", key, err)
					continue
				}

				if directItem := directDeleteItems[key]; directItem != nil {
					proofMatched := false
					if len(proofs) > 0 && !written[key] {
						if snapTime, ok := snapshotTimes[key]; ok && proofs[0][key].matchesMetadataOnly(p.manager.db, key, item.Version(), snapTime) {
							proofMatched = true
						}
					}
					if !proofMatched {
						var wrapper SyncQueueItem[T]
						if err = item.Value(func(val []byte) error {
							return json.Unmarshal(val, &wrapper)
						}); err != nil {
							logx.Errorf("反序列化失败 [%s]: %v", key, err)
							continue
						}
						if wrapper.IsSynced || wrapper.HandedOff {
							if delErr := txn.Delete([]byte(sqKey)); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
								return delErr
							}
							removedSQKeys[sqKey] = true
							continue
						}
						if snapTime, ok := snapshotTimes[key]; ok && !wrapper.UpdatedAt.IsZero() && !wrapper.UpdatedAt.Equal(snapTime) {
							logx.Infof(" CAS 不匹配，跳过立即删除 [%s]: 快照=%v, 当前=%v", key, snapTime, wrapper.UpdatedAt)
							continue
						}
					}
					if err := txn.Delete([]byte(key)); err != nil {
						return err
					}
					written[key] = true
					removed, err := removeQueue(txn, key)
					if err != nil {
						return err
					}
					if removed {
						removedPending++
					}
					removedSQKeys[sqKey] = true
					confirmedKeys = append(confirmedKeys, key)
					deletedItems = append(deletedItems, directItem)
					continue
				}

				var wrapper SyncQueueItem[T]
				var data []byte
				fast := false
				if err = item.Value(func(val []byte) error {
					if len(proofs) > 0 && !written[key] && stampErr == nil {
						if version, ok := snapshotTimes[key]; ok && proofs[0][key].matches(p.manager.db, key, item.Version(), version, val) {
							data, fast = markPlainSyncEnvelopeWithStamp(val, stamp)
							if fast {
								return nil
							}
						}
					}
					return json.Unmarshal(val, &wrapper)
				}); err != nil {
					logx.Errorf("反序列化失败 [%s]: %v", key, err)
					continue
				}

				if !fast {
					// 已同步，清理队列条目后跳过
					if wrapper.IsSynced || wrapper.HandedOff {
						if delErr := txn.Delete([]byte(sqKey)); delErr != nil && !errors.Is(delErr, badger.ErrKeyNotFound) {
							return delErr
						}
						removedSQKeys[sqKey] = true
						continue
					}

					// CAS 检查：如果数据在快照后被更新，保留 IsSynced=false 让下次循环重新同步
					if snapTime, ok := snapshotTimes[key]; ok && !wrapper.UpdatedAt.IsZero() && !wrapper.UpdatedAt.Equal(snapTime) {
						logx.Infof(" CAS 不匹配，跳过标记 [%s]: 快照=%v, 当前=%v", key, snapTime, wrapper.UpdatedAt)
						continue
					}

					wrapper.IsSynced = true
					wrapper.SyncedAt = now

					data, err = json.Marshal(&wrapper)
					if err != nil {
						logx.Errorf("序列化失败 [%s]: %v", key, err)
						continue
					}

				}
				if err := txn.Set([]byte(key), data); err != nil {
					return err // 把错误传播出去触发整体回滚
				}
				written[key] = true
				// 同步成功，删除同步队列索引条目
				removed, err := removeQueue(txn, key)
				if err != nil {
					return err
				}
				if removed {
					removedPending++
				}
				removedSQKeys[sqKey] = true
				confirmedKeys = append(confirmedKeys, key)
			}
			return nil
		})

		if err == nil {
			cursor.finish(p.finishSyncQueueScan, removedSQKeys)
			return confirmedKeys, removedPending, deletedItems, nil
		}

		// 并发冲突：重试
		if err == badger.ErrConflict && attempt < maxRetries-1 {
			logx.Infof(" 更新同步状态冲突，重试 [%d/%d] prefix=%s", attempt+1, maxRetries, p.prefix)
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
			continue
		}

		return nil, 0, nil, err
	}
	return nil, 0, nil, nil
}

func (p *PrefixedBadgerDB[T]) Count() (int, error) {
	count := 0

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(p.prefix)); it.ValidForPrefix([]byte(p.prefix)); it.Next() {
			count++
		}
		return nil
	})

	return count, err
}
func (p *PrefixedBadgerDB[T]) CountByPrefix(subPrefix string) (int, error) {
	count := 0
	fullPrefix := p.prefix + subPrefix

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true //  需要读取值来判断是否删除
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(fullPrefix)); it.ValidForPrefix([]byte(fullPrefix)); it.Next() {
			item := it.Item()

			//  解析数据，检查是否已删除
			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return err
				}

				// 只统计未删除的数据
				if !wrapper.IsDeleted {
					count++
				}
				return nil
			})

			if err != nil {
				logx.Errorf("解析数据失败: %v", err)
				continue
			}
		}
		return nil
	})

	return count, err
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

// CheckAndEnforceLimit 检查并执行数量限制
func (p *PrefixedBadgerDB[T]) CheckAndEnforceLimit(model *T) error {
	// 检查模型是否实现了 IAutoLimit 接口

	limitConfig, ok := any(model).(IAutoLimit[T])
	if !ok {
		return nil // 未实现接口,不执行限制
	}

	filterPrefix, maxCount, sortField, descending := limitConfig.GetLimitConfig()
	if maxCount <= 0 {
		return nil // 无限制
	}

	// 统计当前数量
	currentCount, err := p.CountByPrefix(filterPrefix)
	if err != nil {
		return fmt.Errorf("统计数量失败: %w", err)
	}

	if currentCount <= maxCount {
		return nil // 未超过限制
	}

	// 需要删除的数量
	deleteCount := currentCount - maxCount
	logx.Infof("数据超限 [prefix=%s, current=%d, max=%d, delete=%d]",
		p.prefix+filterPrefix, currentCount, maxCount, deleteCount)

	// 获取需要删除的旧数据
	keysToDelete, err := p.getOldestKeys(filterPrefix, deleteCount, sortField, descending)
	if err != nil {
		return fmt.Errorf("获取旧数据失败: %w", err)
	}

	if len(keysToDelete) == 0 {
		return nil
	}

	// 批量删除
	if err := p.batchDelete(keysToDelete); err != nil {
		return fmt.Errorf("批量删除失败: %w", err)
	}

	logx.Infof("自动清理完成 [prefix=%s, deleted=%d]", p.prefix+filterPrefix, len(keysToDelete))
	return nil
}

// 获取最旧的数据key列表
func (p *PrefixedBadgerDB[T]) getOldestKeys(filterPrefix string, count int, sortField string, descending bool) ([]string, error) {
	type itemWithKey struct {
		key       string
		sortValue interface{}
		timestamp time.Time
	}

	fullPrefix := p.prefix + filterPrefix
	items := make([]itemWithKey, 0)

	err := p.manager.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek([]byte(fullPrefix)); it.ValidForPrefix([]byte(fullPrefix)); it.Next() {
			item := it.Item()
			key := string(item.Key())

			err := item.Value(func(val []byte) error {
				var wrapper SyncQueueItem[T]
				if err := json.Unmarshal(val, &wrapper); err != nil {
					return err
				}

				// 跳过已删除的数据
				if wrapper.IsDeleted {
					return nil
				}

				// 提取排序字段值
				var sortValue interface{}
				var timestamp time.Time

				if wrapper.Item != nil {
					// 使用反射获取排序字段
					v := reflect.ValueOf(wrapper.Item)
					if v.Kind() == reflect.Ptr {
						v = v.Elem()
					}

					if v.Kind() == reflect.Struct {
						field := v.FieldByName(sortField)
						if field.IsValid() {
							sortValue = field.Interface()
							// 如果是时间类型
							if t, ok := sortValue.(time.Time); ok {
								timestamp = t
							}
						}
					}
				}

				// 如果没有找到排序字段,使用创建时间
				if timestamp.IsZero() {
					timestamp = wrapper.CreatedAt
				}

				items = append(items, itemWithKey{
					key:       key,
					sortValue: sortValue,
					timestamp: timestamp,
				})
				return nil
			})

			if err != nil {
				logx.Errorf("解析数据失败: %v", err)
				continue
			}
		}
		return nil
	})

	if err != nil {
		return nil, err
	}

	// 排序(根据时间戳)
	if descending {
		// 降序: 保留最新的,删除最旧的
		for i := 0; i < len(items); i++ {
			for j := i + 1; j < len(items); j++ {
				if items[i].timestamp.Before(items[j].timestamp) {
					items[i], items[j] = items[j], items[i]
				}
			}
		}
	} else {
		// 升序: 保留最旧的,删除最新的
		for i := 0; i < len(items); i++ {
			for j := i + 1; j < len(items); j++ {
				if items[i].timestamp.After(items[j].timestamp) {
					items[i], items[j] = items[j], items[i]
				}
			}
		}
	}

	// 取需要删除的key
	deleteCount := count
	if deleteCount > len(items) {
		deleteCount = len(items)
	}

	keys := make([]string, deleteCount)
	for i := 0; i < deleteCount; i++ {
		keys[i] = items[len(items)-deleteCount+i].key
	}

	return keys, nil
}

// 在 Set 方法后自动检查限制
func (p *PrefixedBadgerDB[T]) SetWithAutoLimit(item *T, ttl time.Duration, fn ...func(wrapper *SyncQueueItem[T])) error {
	err := p.Set(item, ttl, fn...)
	if err != nil {
		return err
	}

	// 异步检查并执行限制
	go func() {
		if err := p.CheckAndEnforceLimit(item); err != nil {
			logx.Errorf("自动限制检查失败: %v", err)
		}
	}()

	return nil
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
