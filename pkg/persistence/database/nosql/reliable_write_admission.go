// Package nosql 提供 ReliableWriteStore 的并发、积压和磁盘背压控制。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrWriteRejectedConcurrency 表示单实例可靠写入并发已达上限。
	ErrWriteRejectedConcurrency = errors.New("可靠写入并发已达上限")
	// ErrWriteRejectedPending 表示可靠写入 pending 已达到容量或持续时间上限。
	ErrWriteRejectedPending = errors.New("可靠写入积压已达上限")
	// ErrWriteRejectedDisk 表示 Badger 原生磁盘大小已达到硬上限。
	ErrWriteRejectedDisk = errors.New("可靠写入磁盘已达上限")
)

// WriteAdmissionMetrics 描述准入尝试、累计耗时及三类背压拒绝次数。
type WriteAdmissionMetrics struct {
	Attempts            uint64
	TotalDuration       time.Duration
	RejectedConcurrency uint64
	RejectedPending     uint64
	RejectedDisk        uint64
}

// WriteAdmissionController 在进入 Group Commit 前执行可靠写入容量准入。
type WriteAdmissionController struct {
	attempts            atomic.Uint64
	totalNanos          atomic.Int64
	sem                 chan struct{}
	config              WriteAdmissionConfig
	backlogActive       atomic.Bool
	backlogMu           sync.Mutex
	backlogAt           time.Time
	rejectedConcurrency atomic.Uint64
	rejectedPending     atomic.Uint64
	rejectedDisk        atomic.Uint64
}

func newWriteAdmissionController(config WriteAdmissionConfig) *WriteAdmissionController {
	if config.MaxConcurrent <= 0 {
		config.MaxConcurrent = 1
	}
	if config.AcquireTimeout <= 0 {
		config.AcquireTimeout = time.Millisecond
	}
	return &WriteAdmissionController{
		sem:    make(chan struct{}, config.MaxConcurrent),
		config: config,
	}
}

// HasHardDiskLimit 返回是否启用了 Badger 磁盘字节数硬上限检查。
func (controller *WriteAdmissionController) HasHardDiskLimit() bool {
	return controller != nil && controller.config.HardDiskBytes > 0
}

// Acquire 检查 pending 和磁盘边界后获取一个并发写入槽位。
func (controller *WriteAdmissionController) Acquire(
	ctx context.Context,
	pending int,
	diskBytes int64,
	now time.Time,
) (func(), error) {
	if controller == nil {
		return func() {}, nil
	}
	if err := controller.acquireFast(ctx, pending, diskBytes, now); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(controller.releaseFast)
	}, nil
}

func (controller *WriteAdmissionController) acquireFast(
	ctx context.Context,
	pending int,
	diskBytes int64,
	now time.Time,
) error {
	if controller == nil {
		return nil
	}
	started := time.Now()
	controller.attempts.Add(1)
	defer func() { controller.totalNanos.Add(time.Since(started).Nanoseconds()) }()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if controller.config.HardDiskBytes > 0 && diskBytes >= controller.config.HardDiskBytes {
		controller.rejectedDisk.Add(1)
		return fmt.Errorf("%w: bytes=%d limit=%d", ErrWriteRejectedDisk, diskBytes, controller.config.HardDiskBytes)
	}
	if controller.config.HardPending > 0 && pending >= controller.config.HardPending {
		controller.rejectedPending.Add(1)
		return fmt.Errorf("%w: pending=%d hard_limit=%d", ErrWriteRejectedPending, pending, controller.config.HardPending)
	}
	if controller.backlogExpired(pending, now) {
		controller.rejectedPending.Add(1)
		return fmt.Errorf("%w: pending=%d soft_limit=%d duration=%s",
			ErrWriteRejectedPending,
			pending,
			controller.config.SoftPending,
			controller.config.MaxBacklogDuration,
		)
	}
	// 无竞争快路径避免创建 timer 与闭包。
	select {
	case controller.sem <- struct{}{}:
		return nil
	default:
	}
	timeout := controller.config.AcquireTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx.Err()
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case controller.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		controller.rejectedConcurrency.Add(1)
		return fmt.Errorf("%w: timeout=%s", ErrWriteRejectedConcurrency, timeout)
	}
}

func (controller *WriteAdmissionController) releaseFast() {
	if controller == nil {
		return
	}
	select {
	case <-controller.sem:
	default:
	}
}

// Metrics 返回当前准入控制器的无锁累计指标。
func (controller *WriteAdmissionController) Metrics() WriteAdmissionMetrics {
	if controller == nil {
		return WriteAdmissionMetrics{}
	}
	return WriteAdmissionMetrics{
		Attempts: controller.attempts.Load(), TotalDuration: time.Duration(controller.totalNanos.Load()), RejectedConcurrency: controller.rejectedConcurrency.Load(),
		RejectedPending: controller.rejectedPending.Load(),
		RejectedDisk:    controller.rejectedDisk.Load(),
	}
}

func (controller *WriteAdmissionController) backlogExpired(pending int, now time.Time) bool {
	if controller.config.SoftPending <= 0 {
		return false
	}
	if pending < controller.config.SoftPending {
		if !controller.backlogActive.Load() {
			return false
		}
		controller.backlogMu.Lock()
		controller.backlogAt = time.Time{}
		controller.backlogActive.Store(false)
		controller.backlogMu.Unlock()
		return false
	}
	controller.backlogMu.Lock()
	defer controller.backlogMu.Unlock()
	if controller.backlogAt.IsZero() {
		controller.backlogAt = now
		controller.backlogActive.Store(true)
		return false
	}
	return controller.config.MaxBacklogDuration > 0 && now.Sub(controller.backlogAt) >= controller.config.MaxBacklogDuration
}
