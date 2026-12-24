// Package nosql 提供 ReliableWriteStore 跨请求可靠 Group Commit 能力。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/types"
)

var (
	// ErrWriteStoreClosed 表示可靠 store 或其 batcher 已停止接收新写入。
	ErrWriteStoreClosed = errors.New("可靠写入存储已关闭")
	// ErrInvalidBatchCommitResult 表示 commit 返回的前缀数量不符合批次契约。
	ErrInvalidBatchCommitResult = errors.New("可靠批提交结果无效")
)

const (
	plainConfirmPiggybackIdleLimit = 2 * time.Millisecond
	plainConfirmPiggybackWindow    = 200 * time.Microsecond
)

var batchRespChanPool = sync.Pool{
	New: func() any {
		return make(chan batchCommitResponse, 1)
	},
}

func getBatchRespChan() chan batchCommitResponse {
	return batchRespChanPool.Get().(chan batchCommitResponse)
}

func putBatchRespChan(ch chan batchCommitResponse) {
	if ch == nil {
		return
	}
	// 仅在调用方读完唯一响应后归还，防御性确保通道为空。
	select {
	case <-ch:
	default:
	}
	batchRespChanPool.Put(ch)
}

type batchCommitRequest[T types.IModel] struct {
	localCommit  func() error                  // 仅Core本地事务，不允许target/网络/应用回调。
	confirmation *writeBehindConfirmation[T]   // 仅相邻、同store、预算内的已退出target结果可合并。
	plainConfirm *plainWriteBehindConfirmation // Plain 模式确认命令，可与相邻前台写同事务合并。
	operations   []WriteOperation[T]
	queuedAt     time.Time
	result       chan batchCommitResponse
}

type batchCommitResponse struct {
	result BatchWriteResult
	err    error
}

// BatchCommitMetrics 描述 Group Commit 的提交、失败、批量和排队指标。
type BatchCommitMetrics struct {
	Submitted             uint64
	Committed             uint64
	Batches               uint64
	FailedBatches         uint64
	MaxBatchSize          int
	MaxQueueDepth         int
	TotalCommitDuration   time.Duration
	AverageCommitDuration time.Duration
	// TotalQueueWaitDuration 按操作累计从排队前到开始提交的等待；不是壁钟耗时。
	TotalQueueWaitDuration time.Duration
}

type batchCommitMetricState struct {
	submitted      atomic.Uint64
	committed      atomic.Uint64
	batches        atomic.Uint64
	failedBatches  atomic.Uint64
	maxBatchSize   atomic.Int64
	maxQueueDepth  atomic.Int64
	totalNanos     atomic.Int64
	queueWaitNanos atomic.Int64
}

// BatchCommitter 把短窗口内的并发 Save/Delete 请求合并为有序本地事务。
type BatchCommitter[T types.IModel] struct {
	config                 BatchCommitConfig
	commit                 func([]WriteOperation[T]) (BatchWriteResult, error)
	commitWithPlainConfirm func([]WriteOperation[T], []*plainWriteBehindConfirmation, bool) (BatchWriteResult, error)
	requests               chan batchCommitRequest[T]
	closing                chan struct{}
	foregroundClosing      chan struct{}
	done                   chan struct{}
	stateMu                sync.RWMutex
	closed                 bool
	localClosed            bool
	localSubmitters        sync.WaitGroup
	submitters             sync.WaitGroup
	closeOnce              sync.Once
	errMu                  sync.Mutex
	firstErr               error
	metrics                batchCommitMetricState
}

func newBatchCommitter[T types.IModel](
	config BatchCommitConfig,
	commit func([]WriteOperation[T]) (BatchWriteResult, error),
) *BatchCommitter[T] {
	if config.MaxBatch <= 0 {
		config.MaxBatch = 1
	}
	if config.CollectWindow <= 0 {
		config.CollectWindow = time.Millisecond
	}
	if config.MaxBatch > 1 && config.CollectBacklog <= 0 {
		config.CollectBacklog = 16
		if config.CollectBacklog >= config.MaxBatch {
			config.CollectBacklog = config.MaxBatch - 1
		}
	}
	if config.QueueCapacity < config.MaxBatch {
		config.QueueCapacity = config.MaxBatch
	}
	batcher := &BatchCommitter[T]{
		config:            config,
		commit:            commit,
		requests:          make(chan batchCommitRequest[T], config.QueueCapacity),
		closing:           make(chan struct{}),
		foregroundClosing: make(chan struct{}),
		done:              make(chan struct{}),
	}
	go batcher.run()
	return batcher
}

// Submit 接受一个可靠操作，并等待其所在本地事务得到明确结果。
func (b *BatchCommitter[T]) Submit(ctx context.Context, operation WriteOperation[T]) error {
	_, err := b.SubmitBatch(ctx, []WriteOperation[T]{operation})
	return err
}

// SubmitBatch 接受一个有序可靠操作组，并返回该操作组内已提交的连续前缀。
func (b *BatchCommitter[T]) SubmitBatch(
	ctx context.Context,
	operations []WriteOperation[T],
) (BatchWriteResult, error) {
	return b.submitBatchOwned(ctx, append([]WriteOperation[T](nil), operations...))
}

func (b *BatchCommitter[T]) submitBatchOwned(
	ctx context.Context,
	operations []WriteOperation[T],
) (BatchWriteResult, error) {
	if b == nil {
		return BatchWriteResult{}, ErrWriteStoreClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return BatchWriteResult{}, err
	}
	if len(operations) == 0 {
		return BatchWriteResult{}, nil
	}
	ch := getBatchRespChan()
	request := batchCommitRequest[T]{
		queuedAt:   time.Now(),
		operations: operations,
		result:     ch,
	}
	b.stateMu.RLock()
	if b.closed {
		b.stateMu.RUnlock()
		putBatchRespChan(ch)
		return BatchWriteResult{}, ErrWriteStoreClosed
	}
	b.submitters.Add(1)
	b.stateMu.RUnlock()
	select {
	case b.requests <- request:
		b.metrics.submitted.Add(uint64(len(request.operations)))
		updateReliableAtomicMax(&b.metrics.maxQueueDepth, int64(len(b.requests)))
		b.submitters.Done()
	case <-ctx.Done():
		b.submitters.Done()
		putBatchRespChan(ch)
		return BatchWriteResult{}, ctx.Err()
	case <-b.foregroundClosing:
		b.submitters.Done()
		putBatchRespChan(ch)
		return BatchWriteResult{}, ErrWriteStoreClosed
	}
	// 请求进入 channel 后必须等待提交结果，不能把已接受写入伪装为取消。
	response := <-request.result
	putBatchRespChan(request.result)
	return response.result, response.err
}

// Close 停止接收新请求，排空所有已接受请求，并返回首个 commit 错误。
func (b *BatchCommitter[T]) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.closeOnce.Do(func() {
		b.stateMu.Lock()
		if !b.closed {
			b.closed = true
			close(b.foregroundClosing)
		}
		b.localClosed = true
		close(b.closing)
		b.stateMu.Unlock()
		b.submitters.Wait()
		b.localSubmitters.Wait()
		close(b.requests)
	})
	select {
	case <-b.done:
		b.errMu.Lock()
		defer b.errMu.Unlock()
		return b.firstErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Metrics 返回 Group Commit 的无锁指标快照。
func (b *BatchCommitter[T]) Metrics() BatchCommitMetrics {
	if b == nil {
		return BatchCommitMetrics{}
	}
	batches := b.metrics.batches.Load()
	total := time.Duration(b.metrics.totalNanos.Load())
	average := time.Duration(0)
	if batches > 0 {
		average = total / time.Duration(batches)
	}
	return BatchCommitMetrics{
		Submitted:              b.metrics.submitted.Load(),
		Committed:              b.metrics.committed.Load(),
		Batches:                batches,
		FailedBatches:          b.metrics.failedBatches.Load(),
		MaxBatchSize:           int(b.metrics.maxBatchSize.Load()),
		MaxQueueDepth:          int(b.metrics.maxQueueDepth.Load()),
		TotalCommitDuration:    total,
		AverageCommitDuration:  average,
		TotalQueueWaitDuration: time.Duration(b.metrics.queueWaitNanos.Load()),
	}
}

func (b *BatchCommitter[T]) run() {
	defer close(b.done)
	var pending *batchCommitRequest[T]
	var lastForegroundCommitAt time.Time
	batch := make([]batchCommitRequest[T], 0, b.config.MaxBatch)
	plainConfirms := make([]batchCommitRequest[T], 0, 4)
	plainCmds := make([]*plainWriteBehindConfirmation, 0, 4)
	opsBuf := make([]WriteOperation[T], 0, b.config.MaxBatch)
	clearReqSlice := func(s []batchCommitRequest[T]) []batchCommitRequest[T] {
		for i := range s {
			s[i] = batchCommitRequest[T]{}
		}
		return s[:0]
	}
	for {
		var first batchCommitRequest[T]
		if pending != nil {
			first = *pending
			pending = nil
		} else {
			var ok bool
			first, ok = <-b.requests
			if !ok {
				return
			}
		}
		if first.confirmation != nil {
			pending = b.finishConfirmationBatch(first)
			continue
		}
		if first.localCommit != nil {
			b.finishLocalCommit(first)
			continue
		}
		batch = clearReqSlice(batch)
		plainConfirms = clearReqSlice(plainConfirms)
		plainCmds = plainCmds[:0]
		var local *batchCommitRequest[T]
		channelClosed := false
		totalOps := 0
		confirmFirst := false

		if first.plainConfirm != nil {
			confirmFirst = true
			plainConfirms = append(plainConfirms, first)
			drainLeadConfirmsAndFG := func() {
			drainLead:
				for len(batch) < b.config.MaxBatch && totalOps < b.config.MaxBatch {
					select {
					case request, ok := <-b.requests:
						if !ok {
							channelClosed = true
							break drainLead
						}
						if request.localCommit != nil || request.confirmation != nil {
							local = &request
							break drainLead
						}
						if request.plainConfirm != nil {
							if len(batch) == 0 {
								plainConfirms = append(plainConfirms, request)
								continue
							}
							local = &request
							break drainLead
						}
						batch = append(batch, request)
						totalOps += len(request.operations)
					default:
						break drainLead
					}
				}
			}
			drainLeadConfirmsAndFG()
			// 单 Actor SaveBatch(128) 回环时给确认微窗搭便车，消除额外 db.Update 与 2 次 msync；空闲期 0 等待。
			if !channelClosed && local == nil && len(batch) == 0 && b.commitWithPlainConfirm != nil &&
				!lastForegroundCommitAt.IsZero() && time.Since(lastForegroundCommitAt) < plainConfirmPiggybackIdleLimit {
				runtime.Gosched()
				drainLeadConfirmsAndFG()
				if !channelClosed && local == nil && len(batch) == 0 {
					timer := time.NewTimer(plainConfirmPiggybackWindow)
					select {
					case request, ok := <-b.requests:
						if !ok {
							channelClosed = true
						} else if request.localCommit != nil || request.confirmation != nil {
							local = &request
						} else if request.plainConfirm != nil {
							plainConfirms = append(plainConfirms, request)
						} else {
							batch = append(batch, request)
							totalOps += len(request.operations)
							drainLeadConfirmsAndFG()
						}
					case <-b.closing:
					case <-timer.C:
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
				}
			}
		} else {
			batch = append(batch, first)
			totalOps = len(first.operations)
			if b.config.MaxBatch > 1 && totalOps >= b.config.MaxBatch && b.commitWithPlainConfirm != nil {
				// 满批（如 SaveBatch(128)）仍非阻塞吸收紧邻队头的 plainConfirm 同事务提交，减少触发 piggyback 定时器。
				select {
				case request, ok := <-b.requests:
					if !ok {
						channelClosed = true
					} else if request.plainConfirm != nil {
						plainConfirms = append(plainConfirms, request)
					} else {
						local = &request
					}
				default:
				}
			} else if b.config.MaxBatch > 1 && totalOps < b.config.MaxBatch {
				runtime.Gosched()
			drain:
				for len(batch) < b.config.MaxBatch && totalOps < b.config.MaxBatch {
					select {
					case request, ok := <-b.requests:
						if !ok {
							channelClosed = true
							break drain
						}
						if request.localCommit != nil || request.confirmation != nil {
							local = &request
							break drain
						}
						if request.plainConfirm != nil {
							if b.commitWithPlainConfirm != nil {
								plainConfirms = append(plainConfirms, request)
								continue
							}
							local = &request
							break drain
						}
						batch = append(batch, request)
						totalOps += len(request.operations)
					default:
						break drain
					}
				}
				// 通道内就绪请求已在上方零等待合并；仅在积压达到阈值且未遇局部屏障/确认时才开启短窗继续凑批。
				if !channelClosed && local == nil && len(plainConfirms) == 0 && len(batch) < b.config.MaxBatch && totalOps < b.config.MaxBatch && len(batch)-1 >= b.config.CollectBacklog && b.config.CollectWindow > 0 {
					timer := time.NewTimer(b.config.CollectWindow)
				collect:
					for len(batch) < b.config.MaxBatch && totalOps < b.config.MaxBatch {
						select {
						case request, ok := <-b.requests:
							if !ok {
								channelClosed = true
								break collect
							}
							if request.localCommit != nil || request.confirmation != nil {
								local = &request
								break collect
							}
							if request.plainConfirm != nil {
								if b.commitWithPlainConfirm != nil {
									plainConfirms = append(plainConfirms, request)
									break collect
								}
								local = &request
								break collect
							}
							batch = append(batch, request)
							totalOps += len(request.operations)
						case <-timer.C:
							break collect
						}
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
				}
			}
		}

		for _, r := range plainConfirms {
			plainCmds = append(plainCmds, r.plainConfirm)
		}
		if len(batch) > 0 && len(plainConfirms) > 0 {
			opsBuf = b.finishBatchWithPlainConfirms(batch, plainConfirms, plainCmds, confirmFirst, opsBuf)
			lastForegroundCommitAt = time.Now()
		} else if len(batch) > 0 {
			opsBuf = b.finishBatchReuse(batch, opsBuf)
			lastForegroundCommitAt = time.Now()
		} else if len(plainConfirms) > 0 {
			b.finishPlainConfirmsOnly(plainConfirms, plainCmds)
		}
		for i := range plainCmds {
			plainCmds[i] = nil
		}
		if local != nil {
			pending = local
		}
		if channelClosed {
			return
		}
	}
}

func (b *BatchCommitter[T]) finishPlainConfirmsOnly(confirms []batchCommitRequest[T], cmds []*plainWriteBehindConfirmation) {
	if b.commitWithPlainConfirm == nil {
		for _, r := range confirms {
			r.result <- batchCommitResponse{err: ErrWriteStoreClosed}
		}
		return
	}
	_, err := b.commitPlainSafely(nil, cmds, true)
	for _, r := range confirms {
		if r.plainConfirm.done {
			r.result <- batchCommitResponse{err: r.plainConfirm.commitErr}
		} else {
			r.result <- batchCommitResponse{err: err}
		}
	}
}

func (b *BatchCommitter[T]) finishBatchWithPlainConfirms(
	batch []batchCommitRequest[T],
	confirms []batchCommitRequest[T],
	cmds []*plainWriteBehindConfirmation,
	confirmFirst bool,
	opsBuf []WriteOperation[T],
) []WriteOperation[T] {
	started := time.Now()
	totalOperations := 0
	for _, request := range batch {
		opLen := len(request.operations)
		totalOperations += opLen
		if !request.queuedAt.IsZero() {
			b.metrics.queueWaitNanos.Add(started.Sub(request.queuedAt).Nanoseconds() * int64(opLen))
		}
	}
	opsBuf = appendOpsInto(opsBuf, batch, totalOperations)
	result, err := b.commitPlainSafely(opsBuf, cmds, confirmFirst)
	allConfirmsDone := true
	for _, c := range cmds {
		if !c.done {
			allConfirmsDone = false
			break
		}
	}
	if err == nil && allConfirmsDone {
		duration := time.Since(started)
		b.recordAndReplyBatch(batch, totalOperations, result, nil, duration)
		for _, r := range confirms {
			r.result <- batchCommitResponse{err: r.plainConfirm.commitErr}
		}
		return clearOpsBuf(opsBuf)
	}
	// 合并事务发生任何错误时已整体回滚，严格按原 FIFO 顺序拆为独立事务回退，避免跨批错误污染。
	if confirmFirst {
		b.finishPlainConfirmsOnly(confirms, cmds)
		return b.finishBatchFromOps(batch, totalOperations, opsBuf, started)
	}
	opsBuf = b.finishBatchFromOps(batch, totalOperations, opsBuf, started)
	b.finishPlainConfirmsOnly(confirms, cmds)
	return opsBuf
}

func (b *BatchCommitter[T]) commitPlainSafely(ops []WriteOperation[T], cmds []*plainWriteBehindConfirmation, confirmFirst bool) (result BatchWriteResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = BatchWriteResult{}
			err = fmt.Errorf("可靠批提交 panic: %v", recovered)
			for _, c := range cmds {
				c.done = false
				c.commitErr = err
			}
		}
	}()
	return b.commitWithPlainConfirm(ops, cmds, confirmFirst)
}

func appendOpsInto[T types.IModel](opsBuf []WriteOperation[T], batch []batchCommitRequest[T], totalOperations int) []WriteOperation[T] {
	if cap(opsBuf) < totalOperations {
		opsBuf = make([]WriteOperation[T], 0, totalOperations)
	} else {
		opsBuf = opsBuf[:0]
	}
	for _, request := range batch {
		opsBuf = append(opsBuf, request.operations...)
	}
	return opsBuf
}

func clearOpsBuf[T types.IModel](opsBuf []WriteOperation[T]) []WriteOperation[T] {
	for i := range opsBuf {
		opsBuf[i] = WriteOperation[T]{}
	}
	return opsBuf[:0]
}

func (b *BatchCommitter[T]) finishBatch(batch []batchCommitRequest[T]) {
	_ = b.finishBatchReuse(batch, nil)
}

func (b *BatchCommitter[T]) finishBatchReuse(batch []batchCommitRequest[T], opsBuf []WriteOperation[T]) []WriteOperation[T] {
	started := time.Now()
	totalOperations := 0
	for _, request := range batch {
		opLen := len(request.operations)
		totalOperations += opLen
		if !request.queuedAt.IsZero() {
			b.metrics.queueWaitNanos.Add(started.Sub(request.queuedAt).Nanoseconds() * int64(opLen))
		}
	}
	opsBuf = appendOpsInto(opsBuf, batch, totalOperations)
	return b.finishBatchFromOps(batch, totalOperations, opsBuf, started)
}

func (b *BatchCommitter[T]) finishBatchFromOps(batch []batchCommitRequest[T], totalOperations int, opsBuf []WriteOperation[T], started time.Time) []WriteOperation[T] {
	result, err := b.commitOpsSafely(opsBuf)
	duration := time.Since(started)
	b.recordAndReplyBatch(batch, totalOperations, result, err, duration)
	return clearOpsBuf(opsBuf)
}

func (b *BatchCommitter[T]) recordAndReplyBatch(batch []batchCommitRequest[T], totalOperations int, result BatchWriteResult, err error, duration time.Duration) {
	b.metrics.batches.Add(1)
	b.metrics.totalNanos.Add(duration.Nanoseconds())
	updateReliableAtomicMax(&b.metrics.maxBatchSize, int64(totalOperations))
	if result.Committed < 0 || result.Committed > totalOperations || (err == nil && result.Committed != totalOperations) {
		err = fmt.Errorf("%w: committed=%d batch=%d", ErrInvalidBatchCommitResult, result.Committed, totalOperations)
		result.Committed = 0
	}
	if err != nil {
		b.metrics.failedBatches.Add(1)
		b.errMu.Lock()
		if b.firstErr == nil {
			b.firstErr = err
		}
		b.errMu.Unlock()
	}
	b.metrics.committed.Add(uint64(result.Committed))
	remaining := result.Committed
	for _, request := range batch {
		committed := remaining
		if committed > len(request.operations) {
			committed = len(request.operations)
		}
		remaining -= committed
		requestErr := err
		if committed == len(request.operations) {
			requestErr = nil
		}
		request.result <- batchCommitResponse{
			result: BatchWriteResult{Committed: committed},
			err:    requestErr,
		}
	}
}

func (b *BatchCommitter[T]) commitOpsSafely(operations []WriteOperation[T]) (result BatchWriteResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = BatchWriteResult{}
			err = fmt.Errorf("可靠批提交 panic: %v", recovered)
		}
	}()
	if b.commit == nil {
		return BatchWriteResult{}, errors.New("可靠批提交函数未配置")
	}
	return b.commit(operations)
}

func updateReliableAtomicMax(value *atomic.Int64, candidate int64) {
	for current := value.Load(); candidate > current; current = value.Load() {
		if value.CompareAndSwap(current, candidate) {
			return
		}
	}
}
