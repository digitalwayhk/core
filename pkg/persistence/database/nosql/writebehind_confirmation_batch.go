// 本文件仅批量提交已有target结果；不在本地事务内调用target或应用回调。
package nosql

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"

	"github.com/dgraph-io/badger/v4"
)

const dispositionConfirmationMaxItems = 32
const dispositionConfirmationMaxBytes = 1 << 20

type jsonSizeCounter int

func (c *jsonSizeCounter) Write(p []byte) (int, error) {
	*c += jsonSizeCounter(len(p))
	return len(p), nil
}

// commitDispositionResults 在条数/编码字节预算内落地；真实事务失败不发布该块任何内存结果。
func (p *PrefixedBadgerDB[T]) commitDispositionResults(selected []WriteBehindFailureRecord[T], success map[string]bool, cause error, contexts ...context.Context) (int, []WriteBehindFailureRecord[T], error) {
	confirmed := 0
	var notify []WriteBehindFailureRecord[T]
	var resultErr error
	var cw jsonSizeCounter
	sizeEnc := json.NewEncoder(&cw)
	for start := 0; start < len(selected); {
		end, size := start, 0
		maxItems := dispositionConfirmationMaxItems
		if p.localConfirmationLimit > 0 && p.localConfirmationLimit < maxItems {
			maxItems = p.localConfirmationLimit
		}
		for end < len(selected) && end-start < maxItems {
			cw = 0
			if err := sizeEnc.Encode(&selected[end]); err != nil {
				return confirmed, notify, errors.Join(resultErr, err)
			}
			// Encode 末尾多 1 字节 '\n'；使用计数 Writer 避免为字节预算重复分配临时切片。
			encodedLen := int(cw) - 1
			if encodedLen < 0 {
				encodedLen = 0
			}
			// 包括生命周期原件、当前模型副本及索引开销；Badger还独立核验实际写集硬限。
			cost := 2*encodedLen + 4096
			if cause != nil {
				cost += len(cause.Error())
			}
			if end > start && size+cost > dispositionConfirmationMaxBytes {
				break
			}
			size += cost
			end++
		}
		n, notices, err := p.commitDispositionResultBlockBudget(selected[start:end], success, cause, size, contexts...)
		confirmed += n
		notify = append(notify, notices...)
		resultErr = errors.Join(resultErr, err)
		start = end
		// 每块归还元数据互斥及执行机会；不连续持锁覆盖整个积压。
		runtime.Gosched()
	}
	return confirmed, notify, resultErr
}

func (p *PrefixedBadgerDB[T]) commitDispositionResultBlock(selected []WriteBehindFailureRecord[T], success map[string]bool, cause error, contexts ...context.Context) (int, []WriteBehindFailureRecord[T], error) {
	return p.commitDispositionResultBlockBudget(selected, success, cause, 0, contexts...)
}

// commitDispositionResultBlockBudget复用上游已编码的同一快照预算，避免确认准备再次完整编码业务T。
func (p *PrefixedBadgerDB[T]) commitDispositionResultBlockBudget(selected []WriteBehindFailureRecord[T], success map[string]bool, cause error, budget int, contexts ...context.Context) (int, []WriteBehindFailureRecord[T], error) {
	return p.commitDispositionResultBlockWithDelete(selected, success, cause, budget, nil, nil, contexts...)
}

func (p *PrefixedBadgerDB[T]) commitDispositionResultBlockWithDelete(selected []WriteBehindFailureRecord[T], success map[string]bool, cause error, budget int, directDelete, directDeleteEvaluated map[string]bool, contexts ...context.Context) (int, []WriteBehindFailureRecord[T], error) {
	var ctx context.Context
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	// 在进入 FIFO 与持有 storageMu 之前完成 ISyncAfterDelete 预判定，防止业务钩子重入 store 导致死锁。
	if directDeleteEvaluated == nil && supportsSyncAfterDelete[T]() && !p.IsClosed() && !p.manager.db.IsClosed() && (ctx == nil || ctx.Err() == nil) {
		for i := range selected {
			r := &selected[i]
			if r.Snapshot == nil || r.Snapshot.Item == nil || !success[r.Snapshot.Key] || r.Snapshot.IsDeleted || r.Snapshot.HandedOff {
				continue
			}
			if directDeleteEvaluated == nil {
				directDeleteEvaluated = make(map[string]bool, len(selected))
			}
			needDelete, handled := p.shouldSyncAfterDeleteCandidate(syncAfterDeleteCandidate[T]{
				Key:       r.Snapshot.Key,
				Item:      r.Snapshot.Item,
				UpdatedAt: r.Snapshot.UpdatedAt,
			})
			if handled {
				directDeleteEvaluated[r.ID] = true
				if needDelete {
					if directDelete == nil {
						directDelete = make(map[string]bool, len(selected))
					}
					directDelete[r.ID] = true
				}
			}
		}
	}
	work := &writeBehindConfirmation[T]{
		store:                 p,
		ctx:                   ctx,
		selected:              selected,
		success:               success,
		cause:                 cause,
		directDelete:          directDelete,
		directDeleteEvaluated: directDeleteEvaluated,
		bytesBudget:           budget,
	}
	var err error
	if work.ctx != nil && p.localConfirmationSubmit != nil {
		// 完整编码预算在入队前计算，不能占用唯一提交worker；仍以同一原快照估算并保留实际Badger硬限。
		if work.bytesBudget <= 0 {
			work.bytesBudget, err = work.cost()
			if err != nil {
				return 0, nil, err
			}
		}
		err = p.localConfirmationSubmit(work)
	} else {
		err = p.updateWriteBehindTransactionKind(localCommitConfirmation, len(selected), func(txn *badger.Txn) error {
			groups := make(map[string]struct{}, len(selected))
			if e := work.apply(txn, groups); e != nil {
				return e
			}
			return p.deleteEmptyDispositionGroups(txn, groups)
		})
	}
	if errors.Is(err, badger.ErrTxnTooBig) && len(selected) > 1 {
		middle := len(selected) / 2
		n, left, e1 := p.commitDispositionResultBlockWithDelete(selected[:middle], success, cause, 0, directDelete, directDeleteEvaluated, contexts...)
		runtime.Gosched()
		m, right, e2 := p.commitDispositionResultBlockWithDelete(selected[middle:], success, cause, 0, directDelete, directDeleteEvaluated, contexts...)
		return n + m, append(left, right...), errors.Join(e1, e2)
	}
	if err != nil {
		return 0, nil, err
	}
	p.incrementPendingCount(-len(work.snapshots))
	if observer := p.disposition.confirmationObserver; observer != nil {
		observer(work.snapshots)
	}
	if len(work.inlineDeletedItems) > 0 {
		p.syncMetricsMu.Lock()
		p.syncMetrics.MetadataLocal.Attempts++
		p.syncMetrics.MetadataLocal.Committed++
		p.syncMetrics.MetadataLocal.Items += uint64(len(work.inlineDeletedItems))
		if len(work.inlineDeletedItems) > p.syncMetrics.MetadataLocal.MaxItems {
			p.syncMetrics.MetadataLocal.MaxItems = len(work.inlineDeletedItems)
		}
		p.syncMetricsMu.Unlock()
		p.invokeOnSyncAfterDelete(work.inlineDeletedItems)
	}
	if len(work.fallbackSnapshots) > 0 {
		p.scheduleSyncAfterDelete(p.collectSyncAfterDeleteCandidates(work.fallbackSnapshots, work.fallbackKeys))
	}
	return len(work.snapshots), work.notify, errors.Join(work.invalid, work.canceled)
}
