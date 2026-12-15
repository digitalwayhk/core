package manage

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/locale"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/digitalwayhk/core/service/manage/view"
)

type Search[T pt.IModel] struct {
	instance   interface{}
	list       *entity.ModelList[T]
	SearchItem *view.SearchItem
	View       *view.ViewModel
}

func NewSearch[T pt.IModel](instance interface{}) *Search[T] {
	return &Search[T]{
		instance: unwrapManageOwner(instance),
	}
}
func (own *Search[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := resolveManageRouterOwner(&own.instance, own, instance)
	if boundInPlace {
		return own
	}
	return NewSearch[T](owner)
}

// Clean 归还池前释放查询及结果引用，下一请求重新获取 ModelList。
func (own *Search[T]) Clean() {
	own.list = nil
	own.SearchItem = nil
	own.View = nil
}

func (own *Search[T]) modelList() *entity.ModelList[T] {
	if own.list == nil {
		if owner, ok := own.instance.(IGetModelList); ok {
			own.list, _ = owner.GetList().(*entity.ModelList[T])
		}
	}
	return own.list
}

func (own *Search[T]) Parse(req types.IRequest) error {
	own.SearchItem = &view.SearchItem{}
	err := req.Bind(own.SearchItem)
	if err != nil {
		return err
	}
	if own.SearchItem.Parent != nil {
		item := own.modelList().NewItem()
		values, err := json.Marshal(own.SearchItem.Parent)
		if err != nil {
			return err
		}
		err = json.Unmarshal(values, item)
		own.SearchItem.Parent = item
		return err
	}
	return nil
}
func (own *Search[T]) Validation(req types.IRequest) error {
	if own.SearchItem == nil {
		return newValidationError("查询参数不能为空")
	}
	for _, w := range own.SearchItem.WhereList {
		if w == nil {
			return newValidationError("查询条件不合法: where item is nil")
		}
	}
	for _, s := range own.SearchItem.SortList {
		if s == nil {
			return newValidationError("排序字段不合法: sort item is nil")
		}
	}
	if own.SearchItem.Page == 0 {
		own.SearchItem.Page = 1
	}
	if own.SearchItem.Size == 0 {
		own.SearchItem.Size = 10
	}
	ps := own.SearchItem.ToSearchItem()
	if err := ps.ValidateWhere(); err != nil {
		return newValidationError("查询条件不合法: " + err.Error())
	}
	if err := ps.ValidateSort(); err != nil {
		return newValidationError("排序字段不合法: " + err.Error())
	}
	return nil
}

func searchView[T pt.IModel](owner any) *view.ViewModel {
	model := new(T)
	name := utils.GetTypeName(owner)
	schema := &view.ViewModel{
		Name: name, Title: name,
		Fields:      modelToFiled(model, nil, locale.Default),
		ChildModels: modelToChildModel(model, nil, locale.Default),
	}
	markUnpublishedFields(schema.Fields)
	for _, child := range schema.ChildModels {
		markUnpublishedFields(child.Fields)
	}
	return schema
}

// 保留内部查询的类型转换，同时让使用字段标志校验的 Search Hook 拒绝未发布字段。
func markUnpublishedFields(fields []*view.FieldModel) {
	for _, field := range fields {
		if field.Field == "-" {
			field.Visible, field.IsSearch, field.Sorter = false, false, false
		}
	}
}

func (own *Search[T]) Do(req types.IRequest) (interface{}, error) {
	if own.SearchItem == nil {
		return nil, newValidationError("查询参数不能为空")
	}
	list := own.modelList()
	if own.SearchItem.Field != nil && own.SearchItem.Foreign != nil {
		return own.foreignSearch(req)
	}
	own.View = searchView[T](own.instance)
	if own.SearchItem.Parent != nil && own.SearchItem.ChildModel != nil {
		return own.childSearch(req)
	}
	own.SearchItem.View = own.View
	if ms, ok := own.instance.(IManageSearch); ok {
		data, err, stop := ms.SearchBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}
	if list == nil {
		list = own.modelList()
	}
	if list == nil {
		return nil, errors.New("model list is not initialized")
	}
	item := own.SearchItem.ToSearchItem()
	item.Model = list.NewItem()
	if bm, ok := item.Model.(pt.IIsPreload); ok {
		item.IsPreload = bm.IsPreload()
	}
	err := list.LoadList(item)
	if err != nil {
		return nil, err
	}
	if ms, ok := own.instance.(IManageSearch); ok {
		data := ms.OnSearchData(list.ToArray(), item.Total)
		applySearchTruncation(data, item)
		return ms.SearchAfter(own, data, req)
	}
	return nil, err
}
func (own *Search[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
func (own *Search[T]) GetInstance() interface{} {
	return own.instance
}

func (own *Search[T]) foreignSearch(req types.IRequest) (interface{}, error) {
	if own.SearchItem == nil || own.SearchItem.Field == nil || own.SearchItem.Field.Foreign == nil || own.SearchItem.Foreign == nil {
		return nil, newValidationError("foreign search parameters are invalid")
	}
	if own.SearchItem.Field.Foreign.FModel != nil {
		own.View = own.SearchItem.Field.Foreign.FModel
		own.SearchItem.View = own.View
	}
	if ms, ok := own.instance.(IManageSearch); ok {
		data, err, stop := ms.ForeignSearchBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}

	ps := own.SearchItem.ToSearchItem()
	ps.Model = own.modelList().NewItem()
	typeName := utils.GetTypeName(ps.Model)
	if typeName != own.SearchItem.Foreign.ManyObjectTypeName {
		// 先按字段名/json标签查找，再按元素类型名查找
		nType := utils.GetPropertyType(own.SearchItem.Parent, own.SearchItem.Foreign.ManyObjectTypeName)
		if nType == nil {
			nType = utils.GetPropertyTypeByElemName(own.SearchItem.Parent, own.SearchItem.Foreign.ManyObjectTypeName)
		}
		if nType != nil {
			// 取切片元素类型（去除 []*）
			et := nType.Type
			if et.Kind() == reflect.Slice || et.Kind() == reflect.Array {
				et = et.Elem()
			}
			if et.Kind() == reflect.Ptr {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				ps.Model = utils.NewInterfaceByType(et)
			}
		}
	}
	sf := utils.GetPropertyType(ps.Model, own.SearchItem.Foreign.OneObjectField)
	if sf == nil {
		return nil, newValidationError("foreign search field is invalid")
	}
	elemPtrType := sf.Type
	if elemPtrType.Kind() == reflect.Struct {
		elemPtrType = reflect.PointerTo(elemPtrType)
	}
	if elemPtrType.Kind() != reflect.Ptr || elemPtrType.Elem().Kind() != reflect.Struct {
		return nil, newValidationError("foreign search field must reference a struct")
	}
	vf := elemPtrType.Elem()
	ps.Model = utils.NewInterfaceByType(vf)
	if imn, ok := ps.Model.(pt.IModelNewHook); ok {
		imn.NewModel()
	}
	if ish, ok := ps.Model.(pt.IModelSearchHook); ok {
		ws, err := ish.SearchWhere(ps.WhereList)
		if err != nil {
			return nil, err
		}
		for _, w := range ws {
			_ = utils.SetPropertyValue(ps.Model, w.Column, w.Value)
		}
		ps.WhereList = ws
	}
	sliceType := reflect.SliceOf(elemPtrType)
	// 修复：创建切片并获取其指针
	resultSlice := reflect.MakeSlice(sliceType, 0, ps.Size)
	resultPtr := reflect.New(sliceType)
	resultPtr.Elem().Set(resultSlice)
	result := resultPtr.Interface()

	list := own.modelList()
	if list == nil {
		return nil, errors.New("model list is not initialized")
	}
	var action pt.IDataAction = list.GetDBAdapter(ps)
	err := action.Load(ps, result)
	if err != nil {
		return nil, err
	}
	data := &view.ForeigData{
		Rows:  resultPtr.Elem().Interface(), // 取实际的切片值
		Total: ps.Total,
		Model: own.SearchItem.Foreign.FModel,
	}
	if ms, ok := own.instance.(IManageSearch); ok {
		return ms.ForeignSearchAfter(own, data, req)
	}
	return data, err
}

func (own *Search[T]) childSearch(req types.IRequest) (interface{}, error) {
	if own.SearchItem == nil || own.SearchItem.Parent == nil || own.SearchItem.ChildModel == nil || own.View == nil {
		return nil, newValidationError("child search parameters are invalid")
	}
	var trustedChild *view.ViewChildModel
	for _, child := range own.View.ChildModels {
		if child != nil && strings.EqualFold(child.Name, own.SearchItem.ChildModel.Name) {
			trustedChild = child
			break
		}
	}
	if trustedChild == nil {
		return nil, newValidationError("child model is not registered")
	}
	resolvedChild := *trustedChild
	if resolvedChild.ForeignKey == "" && own.SearchItem.ChildModel.ForeignKey != "" {
		if fkField := trustedChild.ViewModel.ViewField(own.SearchItem.ChildModel.ForeignKey); fkField != nil {
			if fkField.PropField != "" {
				resolvedChild.ForeignKey = fkField.PropField
			} else {
				resolvedChild.ForeignKey = fkField.Field
			}
		}
	}
	if resolvedChild.ForeignKey == "" {
		return nil, newValidationError("child model foreign key is invalid")
	}
	if resolvedChild.References == "" && own.SearchItem.ChildModel.References != "" {
		if refField := own.View.ViewField(own.SearchItem.ChildModel.References); refField != nil {
			if refField.PropField != "" {
				resolvedChild.References = refField.PropField
			} else {
				resolvedChild.References = refField.Field
			}
		} else {
			return nil, newValidationError("child model references field is invalid")
		}
	}
	own.SearchItem.ChildModel = &resolvedChild
	own.SearchItem.View = &resolvedChild.ViewModel
	if ms, ok := own.instance.(IManageSearch); ok {
		data, err, stop := ms.ChildSearchBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}

	childitem := own.SearchItem.ToSearchItem()
	parent := own.modelList().NewItem()
	values, err := json.Marshal(own.SearchItem.Parent)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(values, parent)
	if err != nil {
		return nil, err
	}
	var im pt.IModel = *parent
	if own.SearchItem.ChildModel.References == "" {
		childitem.AddWhereN(own.SearchItem.ChildModel.ForeignKey, im.GetID())
	} else {
		childitem.AddWhereN(own.SearchItem.ChildModel.ForeignKey, utils.GetPropertyValue(parent, own.SearchItem.ChildModel.References))
	}
	sf := utils.GetPropertyType(parent, own.SearchItem.ChildModel.Name)
	if sf == nil || (sf.Type.Kind() != reflect.Slice && sf.Type.Kind() != reflect.Array) {
		return nil, newValidationError("child model collection field is invalid")
	}
	vf := sf.Type.Elem()
	isStructElem := vf.Kind() == reflect.Struct || (vf.Kind() == reflect.Ptr && vf.Elem().Kind() == reflect.Struct)
	if !isStructElem {
		return nil, newValidationError("child model element type is invalid")
	}
	childitem.Model = utils.NewInterfaceByType(vf)
	if imn, ok := childitem.Model.(pt.IModelNewHook); ok {
		imn.NewModel()
	}
	if ish, ok := childitem.Model.(pt.IModelSearchHook); ok {
		ws, err := ish.SearchWhere(childitem.WhereList)
		if err != nil {
			return nil, err
		}
		for _, w := range ws {
			_ = utils.SetPropertyValue(childitem.Model, w.Column, w.Value)
		}
		childitem.WhereList = ws
	}
	sliceType := reflect.SliceOf(vf)
	// 修复：创建切片并获取其指针
	resultSlice := reflect.MakeSlice(sliceType, 0, childitem.Size)
	resultPtr := reflect.New(sliceType)
	resultPtr.Elem().Set(resultSlice)
	result := resultPtr.Interface()

	childitem.IsPreload = true
	list := own.modelList()
	if list == nil {
		return nil, errors.New("model list is not initialized")
	}
	var action pt.IDataAction = list.GetDBAdapter(childitem)
	err = action.Load(childitem, result)
	if err != nil {
		return nil, err
	}
	if ms, ok := own.instance.(IManageSearch); ok {
		data := ms.OnSearchData(resultPtr.Elem().Interface(), childitem.Total)
		applySearchTruncation(data, childitem)
		return ms.ChildSearchAfter(own, data, req)
	}
	return nil, err
}

func applySearchTruncation(data *view.TableData, item *pt.SearchItem) {
	if data == nil || item == nil || !item.Truncated {
		return
	}
	data.Truncated = true
	if data.TruncatedMessage == "" {
		data.TruncatedMessage = item.TruncatedMessage
	}
}
