// 本文件实现 Plain 模式后台确认与前台批写共享 BatchCommitter FIFO 的同事务合并提交。
package nosql

import (
	"context"
	"time"

	"github.com/dgraph-io/badger/v4"
)

// plainWriteBehindConfirmation 封装一次普通 write-behind 确认事务，允许与相邻前台写合并为单次 db.Update。
type plainWriteBehindConfirmation struct {
	apply     func(txn *badger.Txn, fgWritten map[string]struct{}) error
	items     int
	queuedAt  time.Time
	commitErr error
	done      bool
	// onMetrics 由提交方在直接提交或合并提交后记录 ConfirmationLocal 指标。
	onMetrics func(lockWait, duration time.Duration, err error)
}

func (b *BatchCommitter[T]) submitPlainConfirmation(cmd *plainWriteBehindConfirmation) error {
	if cmd == nil {
		return nil
	}
	cmd.queuedAt = time.Now()
	ch := getBatchRespChan()
	result, err := b.queueLocalRequest(context.Background(), batchCommitRequest[T]{
		plainConfirm: cmd,
		queuedAt:     cmd.queuedAt,
		result:       ch,
	})
	if err != nil {
		putBatchRespChan(ch)
		return err
	}
	resp := <-result
	putBatchRespChan(result)
	return resp.err
}
