// 本文件提供框架级模型存储预热入口 oltp.EnsureModels 及可选的严格模式开关。
package oltp

import (
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"

	"github.com/digitalwayhk/core/pkg/persistence/types"
)

// ErrSchemaNotInitialized 表示严格模式下请求访问了尚未通过 EnsureStorage/EnsureModels 预热的模型表。
var ErrSchemaNotInitialized = errors.New("model storage is not initialized")

var strictSchemaEnabled atomic.Bool

// SetStrictSchema 开启或关闭全局严格结构模式。
// 开启后，运行时请求期的 CRUD 读写遇到未预热模型表将直接 fail-closed 报错，
// 不再静默触发建表或加性补列 DDL，从而在测试和启动阶段第一时间暴露漏调 EnsureStorage() 的问题。
func SetStrictSchema(enabled bool) {
	strictSchemaEnabled.Store(enabled)
}

// StrictSchemaEnabled 返回当前全局是否启用了严格结构模式。
func StrictSchemaEnabled() bool {
	return strictSchemaEnabled.Load()
}

// EnsureModels 在服务启动阶段（接受请求及开启业务事务之前）显式完成全部模型表的建库、建表与加性补列预热。
// 建议各服务的 models 组合根在 EnsureStorage() 中统一调用本方法，替代手工拼接假 Load 查询的样板代码。
func EnsureModels(action types.IDataAction, models ...interface{}) error {
	if action == nil {
		return errors.New("data action is nil")
	}
	if len(models) == 0 {
		return nil
	}
	for _, model := range models {
		if err := ensureSingleModel(action, model); err != nil {
			return err
		}
	}
	return nil
}

func ensureSingleModel(action types.IDataAction, model interface{}) error {
	if model == nil {
		return errors.New("model is nil")
	}
	if _, isSQLView := model.(types.IDBSQL); isSQLView {
		return nil
	}
	if ensurer, ok := action.(types.ISchemaEnsurer); ok {
		return ensurer.EnsureModelSchema(model)
	}
	if db, ok := action.(types.IDataBase); ok {
		return db.HasTable(model)
	}

	// 兼容只实现基础 IDataAction 的测试替身或自定义适配器。
	modelType := reflect.TypeOf(model)
	if modelType == nil || modelType.Kind() != reflect.Ptr || modelType.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("model 必须是结构体指针，当前类型: %T", model)
	}
	result := reflect.New(reflect.SliceOf(modelType)).Interface()
	return action.Load(&types.SearchItem{
		Page:  1,
		Size:  1,
		Model: model,
	}, result)
}
