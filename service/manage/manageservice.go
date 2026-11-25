package manage

import (
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/locale"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/digitalwayhk/core/service/manage/view"
)

type IManageService interface {
	Routers() []st.IRouter
	ParseBefore(sender interface{}, req st.IRequest) error
	ParseAfter(sender interface{}, req st.IRequest) error
	ValidationBefore(sender interface{}, req st.IRequest) (error, bool)
	ValidationAfter(sender interface{}, req st.IRequest) error
	//add\edit\remove\submit\release 标准do操作的前置操作
	DoBefore(sender interface{}, req st.IRequest) (interface{}, error, bool)
	//add\edit\remove\submit\release 标准do操作的后置操作
	DoAfter(sender interface{}, req st.IRequest) (interface{}, error)
}
type IManageView interface {
	GetView() *view.ViewModel
	ViewModel(model *view.ViewModel)
	ViewFieldModel(model interface{}, field *view.FieldModel)
	ViewCommandModel(cmd *view.CommandModel)
	ViewChildModel(child *view.ViewChildModel)
}
type IManageSearch interface {
	SearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool)
	SearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error)
	ForeignSearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool)
	ForeignSearchAfter(sender interface{}, result *view.ForeigData, req st.IRequest) (interface{}, error)
	ChildSearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool)
	ChildSearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error)
	OnSearchData(list interface{}, total int64) *view.TableData
}
type IGetModelList interface {
	GetList() interface{}
}
type IGetModelListWhere interface {
	GetItemList(item *view.SearchItem) interface{}
}

// IRequestSet 保留用于兼容旧业务扩展。
// Deprecated: 已废弃，框架不再调用 SetReq；请使用各 hook 的 req 参数。
type IRequestSet interface {
	SetReq(req st.IRequest)
}
type IGetDefaultItems[T pt.IModel] interface {
	GetDefaultItems() []*T
}

// IGetDefaultItemsWithRequest 按当前请求生成默认管理项。
type IGetDefaultItemsWithRequest[T pt.IModel] interface {
	GetDefaultItemsWithRequest(req st.IRequest) []*T
}

type ManageService[T pt.IModel] struct {
	View    *View[T]
	Search  *Search[T]
	Add     *Add[T]
	Edit    *Edit[T]
	Remove  *Remove[T]
	Submit  *Submit[T]
	Release *Release[T]
	// Deprecated: 已废弃，仅保留用于源码兼容；请使用各 hook 的 req 参数。
	Req st.IRequest
}

func NewManageService[T pt.IModel](instance interface{}) *ManageService[T] {
	own := &ManageService[T]{}
	own.View = NewView[T](instance)
	own.Search = NewSearch[T](instance)
	own.Add = NewAdd[T](instance)
	own.Edit = NewEdit[T](instance)
	own.Remove = NewRemove[T](instance)
	own.Submit = NewSubmit[T](instance)
	own.Release = NewRelease[T](instance)
	return own
}
func (own *ManageService[T]) Routers() []st.IRouter {
	return []st.IRouter{
		own.View,
		own.Search,
		own.Add,
		own.Edit,
		own.Remove,
		own.Submit,
		own.Release,
	}
}

// GetView 根据模型及静态配置生成独立的默认语言视图，供查询做字段转换。
// View 请求的前置和后置 Hook 只作用于该请求自身的 View。
func (own *ManageService[T]) GetView() *view.ViewModel {
	if own.View == nil {
		return nil
	}
	model := new(T)
	if hook, ok := interface{}(model).(pt.IModelNewHook); ok {
		hook.NewModel()
	}
	mv, _ := own.View.instance.(IManageView)
	name := utils.GetTypeName(own.View.instance)
	vm := &view.ViewModel{Name: name, Title: name, ShowComvtp: true, AutoSearch: true}
	applyViewFields(vm, model, mv, locale.Default)
	return vm
}
func (own *ManageService[T]) GetList() interface{} {
	return entity.NewModelList[T](nil)
}
func (own *ManageService[T]) ParseBefore(sender interface{}, req st.IRequest) error {
	return nil
}
func (own *ManageService[T]) ParseAfter(sender interface{}, req st.IRequest) error {
	return nil
}
func (own *ManageService[T]) ValidationBefore(sender interface{}, req st.IRequest) (error, bool) {
	return nil, false
}
func (own *ManageService[T]) ValidationAfter(sender interface{}, req st.IRequest) error {
	return nil
}

func (own *ManageService[T]) DoBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}
func (own *ManageService[T]) DoAfter(sender interface{}, req st.IRequest) (interface{}, error) {
	return nil, nil
}

func (own *ManageService[T]) ViewModel(model *view.ViewModel) { model.AutoLoad = true }
func (own *ManageService[T]) ViewFieldModel(model interface{}, field *view.FieldModel) {

}
func (own *ManageService[T]) ViewCommandModel(cmd *view.CommandModel)   {}
func (own *ManageService[T]) ViewChildModel(child *view.ViewChildModel) {}

func (own *ManageService[T]) SearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}

func (own *ManageService[T]) SearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error) {
	// 默认数据只用于无筛选条件的第一页空表初始化。带条件查询或后续分页
	// 返回 0 行时，结果本身就是有效答案，不得据此重复写入全部默认数据。
	if search, ok := sender.(*Search[T]); ok && search.SearchItem != nil {
		if search.SearchItem.Page > 1 || len(search.SearchItem.WhereList) > 0 {
			return result, nil
		}
	}
	if result.Total == 0 {
		var items []*T
		instance := own.Search.GetInstance()
		if idg, ok := instance.(IGetDefaultItemsWithRequest[T]); ok {
			items = idg.GetDefaultItemsWithRequest(req)
		} else if idg, ok := instance.(IGetDefaultItems[T]); ok {
			items = idg.GetDefaultItems()
		}
		if len(items) > 0 {
			var list *entity.ModelList[T]
			if search, ok := sender.(*Search[T]); ok {
				list = search.modelList()
			}
			if list == nil {
				list, _ = own.GetList().(*entity.ModelList[T])
			}
			if list != nil {
				if err := list.Add(items...); err != nil {
					return nil, err
				}
				if err := list.Save(); err != nil {
					return nil, err
				}
				result.Rows = items
				result.Total = int64(len(items))
			}
		}
	}
	return result, nil
}

func (own *ManageService[T]) ForeignSearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}
func (own *ManageService[T]) ForeignSearchAfter(sender interface{}, result *view.ForeigData, req st.IRequest) (interface{}, error) {
	return result, nil
}
func (own *ManageService[T]) ChildSearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	return nil, nil, false
}
func (own *ManageService[T]) ChildSearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error) {
	return result, nil
}
func (own *ManageService[T]) OnSearchData(list interface{}, total int64) *view.TableData {
	data := &view.TableData{
		Rows:  list,
		Total: total,
	}
	return data
}

// SetReq 保留用于兼容旧业务扩展。
// Deprecated: 已废弃，框架不再调用；请使用各 hook 的 req 参数。
func (own *ManageService[T]) SetReq(req st.IRequest) {
	own.Req = req
}
