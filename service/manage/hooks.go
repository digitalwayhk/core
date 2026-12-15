package manage

import (
	persistencetypes "github.com/digitalwayhk/core/pkg/persistence/types"
	servertypes "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage/view"
)

// ISubmitHook 为 Submit 状态转换提供类型安全的可选 Hook。
// 未实现该接口时，Submit 继续回退到通用 DoBefore 生命周期。
type ISubmitHook[T persistencetypes.IModel] interface {
	OnSubmit(item *T, req servertypes.IRequest) error
}

// IReleaseHook 为 Release 状态转换提供类型安全的可选 Hook。
// 未实现该接口时，Release 继续回退到通用 DoBefore 生命周期。
type IReleaseHook[T persistencetypes.IModel] interface {
	OnRelease(item *T, req servertypes.IRequest) error
}

// IManageTargetResolver 允许按业务键或分片键寻址的 Manage 控制器接管 Edit、Remove 和 Submit 的目标旧记录定位，
// 替代框架默认仅按主键值（id）的查询，避免分片本地自增 ID 跨分片碰撞引发误改或误删。
//
// 调用时机与契约：
//   - Edit / Remove：在 Validation 阶段（ValidationBefore 通过且 Model != nil 之后、默认 GetID() != 0 校验之前）调用；
//     返回值写入 operation.OldItem，随后继续执行 ValidationAfter。
//   - Submit：在 Do 阶段（Model != nil 校验之后、默认 GetID() != 0 校验之前）调用；
//     返回值作为目标记录传给 ISubmitHook[T].OnSubmit（或回退 DoBefore / State 变更 / DoAfter）。
//   - 返回 (nil, nil) 时按目标不存在处理，框架返回标准 404（record not found）；
//   - 返回非 nil error 时原样透传（支持 PublicError）。
type IManageTargetResolver[T persistencetypes.IModel] interface {
	ResolveManageTarget(sender interface{}, model *T, req servertypes.IRequest) (*T, error)
}

// IDoBefore 定义 ManageService 可选的细粒度前置 Hook。
// 业务基座嵌入 HookedManageService 后，只需要在最终 Manage 或中间基座重写关心的方法。
type IDoBefore[T persistencetypes.IModel] interface {
	OnDoBefore(sender interface{}, req servertypes.IRequest) (interface{}, error, bool)
	OnViewBefore(operation *View[T], req servertypes.IRequest) (interface{}, error, bool)
	OnAddBefore(operation *Add[T], req servertypes.IRequest) (interface{}, error, bool)
	OnEditBefore(operation *Edit[T], req servertypes.IRequest) (interface{}, error, bool)
	OnRemoveBefore(operation *Remove[T], req servertypes.IRequest) (interface{}, error, bool)
	OnSearchBefore(operation *Search[T], req servertypes.IRequest) (interface{}, error, bool)
}

// IDoAfter 定义 ManageService 可选的细粒度后置 Hook。
// 返回 nil 表示继续使用框架默认返回值或查询结果。
type IDoAfter[T persistencetypes.IModel] interface {
	OnDoAfter(sender interface{}, req servertypes.IRequest) (interface{}, error)
	OnViewAfter(operation *View[T], req servertypes.IRequest) (interface{}, error)
	OnAddAfter(operation *Add[T], req servertypes.IRequest) (interface{}, error)
	OnEditAfter(operation *Edit[T], req servertypes.IRequest) (interface{}, error)
	OnRemoveAfter(operation *Remove[T], req servertypes.IRequest) (interface{}, error)
	OnSearchAfter(operation *Search[T], result *view.TableData, req servertypes.IRequest) (interface{}, error)
}

// HookedManageService 是 ManageService 的可选辅助基类。
// 它只负责把框架粗粒度 Do/Search Hook 分派到细粒度 On... 方法，不改变 ManageService 的默认语义。
type HookedManageService[T persistencetypes.IModel] struct {
	*ManageService[T]
	owner interface{}
}

func NewHookedManageService[T persistencetypes.IModel](owner interface{}) *HookedManageService[T] {
	return &HookedManageService[T]{
		ManageService: NewManageService[T](owner),
		owner:         owner,
	}
}

func (own *HookedManageService[T]) DoBefore(sender interface{}, req servertypes.IRequest) (data interface{}, err error, stop bool) {
	hook := own.beforeHook()
	if data, err, stop = hook.OnDoBefore(sender, req); stop || err != nil {
		return data, err, stop
	}
	switch operation := sender.(type) {
	case *View[T]:
		return hook.OnViewBefore(operation, req)
	case *Add[T]:
		return hook.OnAddBefore(operation, req)
	case *Edit[T]:
		return hook.OnEditBefore(operation, req)
	case *Remove[T]:
		return hook.OnRemoveBefore(operation, req)
	default:
		return nil, nil, false
	}
}

func (own *HookedManageService[T]) DoAfter(sender interface{}, req servertypes.IRequest) (data interface{}, err error) {
	hook := own.afterHook()
	if data, err = hook.OnDoAfter(sender, req); data != nil || err != nil {
		return data, err
	}
	switch operation := sender.(type) {
	case *View[T]:
		return hook.OnViewAfter(operation, req)
	case *Add[T]:
		return hook.OnAddAfter(operation, req)
	case *Edit[T]:
		return hook.OnEditAfter(operation, req)
	case *Remove[T]:
		return hook.OnRemoveAfter(operation, req)
	default:
		return nil, nil
	}
}

func (own *HookedManageService[T]) SearchBefore(sender interface{}, req servertypes.IRequest) (interface{}, error, bool) {
	if operation, ok := sender.(*Search[T]); ok {
		return own.beforeHook().OnSearchBefore(operation, req)
	}
	return nil, nil, false
}

func (own *HookedManageService[T]) SearchAfter(sender interface{}, result *view.TableData, req servertypes.IRequest) (interface{}, error) {
	data, err := own.ManageService.SearchAfter(sender, result, req)
	if err != nil {
		return nil, err
	}
	if current, ok := data.(*view.TableData); ok {
		result = current
	}
	if operation, ok := sender.(*Search[T]); ok {
		if custom, customErr := own.afterHook().OnSearchAfter(operation, result, req); custom != nil || customErr != nil {
			return custom, customErr
		}
	}
	return result, nil
}

func (own *HookedManageService[T]) beforeHook() IDoBefore[T] {
	if own != nil && own.owner != nil {
		if hook, ok := own.owner.(IDoBefore[T]); ok {
			return hook
		}
	}
	return own
}

func (own *HookedManageService[T]) afterHook() IDoAfter[T] {
	if own != nil && own.owner != nil {
		if hook, ok := own.owner.(IDoAfter[T]); ok {
			return hook
		}
	}
	return own
}

func (own *HookedManageService[T]) OnDoBefore(interface{}, servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnViewBefore(*View[T], servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnAddBefore(*Add[T], servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnEditBefore(*Edit[T], servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnRemoveBefore(*Remove[T], servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnSearchBefore(*Search[T], servertypes.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *HookedManageService[T]) OnDoAfter(interface{}, servertypes.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *HookedManageService[T]) OnViewAfter(*View[T], servertypes.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *HookedManageService[T]) OnAddAfter(*Add[T], servertypes.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *HookedManageService[T]) OnEditAfter(*Edit[T], servertypes.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *HookedManageService[T]) OnRemoveAfter(*Remove[T], servertypes.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *HookedManageService[T]) OnSearchAfter(*Search[T], *view.TableData, servertypes.IRequest) (interface{}, error) {
	return nil, nil
}
