// 本文件收敛 OLTP 适配器共享的连接句柄选择、连接清理、模型类型解析与缓存清理逻辑。
package oltp

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

// unwrapModelStructType 解析模型的底层结构体反射类型并返回指针解引用深度。
func unwrapModelStructType(model interface{}) (reflect.Type, int, error) {
	if model == nil {
		return nil, 0, errors.New("model 不能为 nil")
	}
	modelType := reflect.TypeOf(model)
	pointerDepth := 0
	finalType := modelType
	for finalType.Kind() == reflect.Ptr {
		finalType = finalType.Elem()
		pointerDepth++
	}
	if finalType.Kind() != reflect.Struct {
		return nil, pointerDepth, fmt.Errorf("model 必须是结构体或结构体指针，当前类型: %v", modelType)
	}
	return finalType, pointerDepth, nil
}

// clearTableCacheByPath 清理指定数据库路径或连接标识关联的全部表结构缓存。
func clearTableCacheByPath(dbPath string) {
	if dbPath == "" {
		return
	}
	tableCache.Range(func(key, _ interface{}) bool {
		if cacheKey, ok := key.(TableCacheKey); ok && cacheKey.DBPath == dbPath {
			tableCache.Delete(key)
		}
		return true
	})
}

// activeGormDB 返回当前活动连接：事务中优先返回 tx，否则返回常规 db。
func activeGormDB(db, tx *gorm.DB, inTx bool) *gorm.DB {
	if inTx && tx != nil {
		return tx
	}
	return db
}

// closeTxAndDB 回滚未提交事务并关闭底层连接句柄。
func closeTxAndDB(tx, db *gorm.DB) error {
	var lastError error
	if tx != nil {
		if rolledBack := tx.Rollback(); rolledBack != nil && rolledBack.Error != nil {
			logx.Errorf("回滚事务失败: %v", rolledBack.Error)
			lastError = rolledBack.Error
		}
	}
	if db != nil {
		if sqlDB, err := db.DB(); err == nil {
			if closeErr := sqlDB.Close(); closeErr != nil {
				logx.Errorf("关闭数据库连接失败: %v", closeErr)
				lastError = closeErr
			}
		}
	}
	return lastError
}

// prepareRowHashes 为单条模型或模型切片批量填充业务唯一哈希。
func prepareRowHashes(data interface{}) {
	if data == nil {
		return
	}
	if row, ok := data.(types.IRowCode); ok {
		row.SetHashcode(row.GetHash())
		return
	}
	v := reflect.ValueOf(data)
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		for i := 0; i < v.Len(); i++ {
			value := v.Index(i)
			if value.CanAddr() && value.Kind() != reflect.Ptr {
				prepareRowHashes(value.Addr().Interface())
			} else {
				prepareRowHashes(value.Interface())
			}
		}
	}
}
