// 本文件实现 write-behind 批量远端 SQL 执行、致命错误观测及逐条降级重试。
package nosql

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
)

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

func (o *fatalSyncActionObserver) err() error { return o.fatalErr }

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

func (o *fatalSyncActionObserver) Commit() error { return o.capture(o.IDataAction.Commit()) }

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
