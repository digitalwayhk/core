package manage

import (
	"errors"
	"reflect"
	"sort"
	"strings"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/locale"
	types "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/digitalwayhk/core/service/manage/view"

	"github.com/zeromicro/go-zero/core/logx"
)

type View[T pt.IModel] struct {
	instance interface{}
	Model    *view.ViewModel
}

func NewView[T pt.IModel](instance interface{}) *View[T] {
	return &View[T]{
		instance: unwrapManageOwner(instance),
	}
}
func (own *View[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := resolveManageRouterOwner(&own.instance, own, instance)
	if boundInPlace {
		return own
	}
	return NewView[T](owner)
}

// Clean 归还池前释放请求生成的视图。
func (own *View[T]) Clean() { own.Model = nil }

func (own *View[T]) Parse(req types.IRequest) error {
	if ms, ok := own.instance.(IManageService); ok {
		err := ms.ParseBefore(own, req)
		if err != nil {
			return err
		}
	}
	return nil
}
func (own *View[T]) Validation(req types.IRequest) error {
	if _, ok := own.instance.(IManageService); !ok {
		return errors.New("instance is not IManageService")
	}
	return nil
}

func getViewModel(item interface{}) *view.ViewModel {
	if utils.IsPtr(item) {
		return item.(*view.ViewModel)
	}
	logx.Error("getViewModel item is not ptr")
	return nil
}
func (own *View[T]) Do(req types.IRequest) (interface{}, error) {
	list := entity.NewModelList[T](nil)
	if gl, ok := own.instance.(IGetModelList); ok {
		l := gl.GetList()
		if typed, ok := l.(*entity.ModelList[T]); ok && typed != nil {
			list = typed
		}
	}
	if view, ok := own.instance.(IManageService); ok {
		data, err, stop := view.DoBefore(own, req)
		if stop {
			//vm := getViewModel(data)
			//own.instance.(IManageView).ViewModel(vm)
			own.Model = getViewModel(data)
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}
	model := list.NewItem()
	current := locale.FromRequest(req)
	if service, ok := own.instance.(IManageService); ok {
		if _, ok := own.instance.(IManageView); ok {
			// 保留原有的第二次前置调用，仅在 View 请求执行。
			service.DoBefore(own, req)
		}
	}
	mv, vm := own.getmv(current)
	applyViewFields(vm, model, mv, current)
	if vm != nil {
		if title := localeViewTitle(own.instance, current); title != "" {
			vm.Title = title
		}
	}
	own.Model = vm
	if viewSvc, ok := own.instance.(IManageService); ok {
		data, err := viewSvc.DoAfter(own, req)
		if err != nil {
			return nil, err
		}
		if data != nil {
			return data, nil
		}
	}
	return own.Model, nil
}

func applyViewFields(vm *view.ViewModel, model interface{}, mv IManageView, current string) {
	vm.Fields = modelToFiled(model, mv, current)
	if mv != nil {
		vm.ChildModels = modelToChildModel(model, mv, current)
		mv.ViewModel(vm)
	}
}

func (own *View[T]) getmv(current string) (IManageView, *view.ViewModel) {
	vm := &view.ViewModel{}
	vm.ShowComvtp = true
	vm.AutoSearch = true
	if own.instance != nil {
		if mv, ok := own.instance.(IManageView); ok {
			if ms, ok := own.instance.(IManageService); ok {
				vm.Name = utils.GetTypeName(own.instance)
				vm.Title = vm.Name
				if explicitSvc := resolveManageServiceName(own.instance); explicitSvc != "" {
					vm.ServiceName = explicitSvc
				}
				vm.Commands = make([]*view.CommandModel, 0)
				vm.Fields = make([]*view.FieldModel, 0)
				for index, router := range ms.Routers() {
					info := router.RouterInfo()
					if info != nil && info.GetServiceName() != "" {
						vm.ServiceName = info.GetServiceName()
					}
					cmd := RouterToLocaleCommand(info, current)
					if cmd != nil {
						cmd.Index = index
						if mv != nil {
							mv.ViewCommandModel(cmd)
						}
						vm.Commands = append(vm.Commands, cmd)
					}
				}
				return mv, vm
			} else {
				msg := utils.GetTypeName(own.instance) + " instance is not IManageService"
				logx.Error(msg)
				return nil, nil
			}
		} else {
			msg := utils.GetTypeName(own.instance) + " instance is not IManageView"
			logx.Error(msg)
			return nil, nil
		}
	}
	return nil, vm
}
func (own *View[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
func (own *View[T]) GetInstance() interface{} {
	return own.instance
}

// getfieldname returns the field name, json name, and post type from a struct field.
func getfieldname(field *reflect.StructField) (string, string, string) {
	if field == nil {
		return "", "", ""
	}
	name := field.Name
	jname := field.Tag.Get("json")
	name1 := ""
	posttype := ""
	if jname != "" {
		if index := strings.Index(jname, ","); index > 0 {
			name1 = jname[0:index]
			posttype = jname[index+1:]
		} else {
			name1 = jname
		}
	}
	return name1, name, posttype
}

type collectedField struct {
	model   *view.FieldModel
	depth   int
	propKey string
	jsonKey string
}

// canonicalFieldKey 返回用于去重的规范 JSON 字段名（小写）。
// json:"-" 不参与 JSON 名称碰撞，仅通过 Go PropField 遮蔽处理。
func canonicalFieldKey(vfm *view.FieldModel) string {
	if vfm == nil {
		return ""
	}
	field := strings.TrimSpace(vfm.Field)
	if field == "-" {
		return ""
	}
	if idx := strings.Index(field, ","); idx >= 0 {
		field = strings.TrimSpace(field[:idx])
	}
	if field != "" {
		return strings.ToLower(field)
	}
	return strings.ToLower(strings.TrimSpace(vfm.PropField))
}

// walkModelFields 按与 utils.DeepForItem 一致的顺序枚举导出字段，并附带匿名嵌入深度。
func walkModelFields(item interface{}, fn func(field, parent reflect.StructField, kind utils.TypeKind, depth int)) {
	if item == nil || fn == nil {
		return
	}
	t := reflect.TypeOf(item)
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	visited := make(map[reflect.Type]bool)
	walkModelStruct(t, reflect.StructField{}, 0, fn, visited)
}

func walkModelStruct(stype reflect.Type, parent reflect.StructField, depth int, fn func(field, parent reflect.StructField, kind utils.TypeKind, depth int), visited map[reflect.Type]bool) {
	if stype == nil {
		return
	}
	if utils.IsTypeKind(stype, utils.Ptr) {
		stype = stype.Elem()
	}
	if stype.Kind() != reflect.Struct {
		return
	}
	if visited[stype] {
		return
	}
	visited[stype] = true
	defer func() { visited[stype] = false }()

	for i := 0; i < stype.NumField(); i++ {
		field := stype.Field(i)
		if !field.IsExported() {
			continue
		}
		if !field.Anonymous {
			fn(field, parent, utils.GetTypeKind(field.Type), depth)
		} else {
			elemType := field.Type
			if utils.IsTypeKind(field.Type, utils.Array) {
				elemType = field.Type.Elem()
			}
			walkModelStruct(elemType, field, depth+1, fn, visited)
		}
	}
}

func modelToFiled(model interface{}, mv IManageView, current string) []*view.FieldModel {
	collected := make([]*collectedField, 0)
	propIndex := make(map[string]int)
	jsonIndex := make(map[string]int)
	foreignItems := make(map[string]*view.ForeignModel)
	foreignDepth := make(map[string]int)

	removeCollected := func(idx int) {
		old := collected[idx]
		if old == nil {
			return
		}
		if old.propKey != "" && propIndex[old.propKey] == idx {
			delete(propIndex, old.propKey)
		}
		if old.jsonKey != "" && jsonIndex[old.jsonKey] == idx {
			delete(jsonIndex, old.jsonKey)
		}
		collected[idx] = nil
	}
	putCollected := func(idx int, entry *collectedField) {
		collected[idx] = entry
		if entry.propKey != "" {
			propIndex[entry.propKey] = idx
		}
		if entry.jsonKey != "" {
			jsonIndex[entry.jsonKey] = idx
		}
	}

	walkModelFields(model, func(field, parent reflect.StructField, kind utils.TypeKind, depth int) {
		if !field.IsExported() {
			return
		}
		if field.Name == "Valid" || field.Name == "Hashcode" || field.Name == "CreatedUser" || field.Name == "UpdatedUser" || field.Name == "ModelState" {
			return
		}
		elemType := field.Type
		for elemType.Kind() == reflect.Ptr {
			elemType = elemType.Elem()
		}
		typeName := elemType.Name()
		if typeName == "" {
			typeName = elemType.Kind().String()
		}
		isScalarPtr := kind == utils.Ptr &&
			elemType.Kind() != reflect.Struct &&
			elemType.Kind() != reflect.Slice &&
			elemType.Kind() != reflect.Array &&
			elemType.Kind() != reflect.Map
		if kind == utils.Base || isScalarPtr || ((kind == utils.Struct || kind == utils.Ptr) && (typeName == "Time" || typeName == "Decimal")) {
			vfm := getField(field, typeName, current)
			entry := &collectedField{
				model:   vfm,
				depth:   depth,
				propKey: vfm.PropField,
				jsonKey: canonicalFieldKey(vfm),
			}
			pIdx, hasProp := -1, false
			if entry.propKey != "" {
				pIdx, hasProp = propIndex[entry.propKey]
			}
			jIdx, hasJSON := -1, false
			if entry.jsonKey != "" {
				jIdx, hasJSON = jsonIndex[entry.jsonKey]
			}
			switch {
			case !hasProp && !hasJSON:
				idx := len(collected)
				collected = append(collected, nil)
				putCollected(idx, entry)
			case hasProp && (!hasJSON || pIdx == jIdx):
				if depth < collected[pIdx].depth {
					removeCollected(pIdx)
					putCollected(pIdx, entry)
				}
			case hasJSON && !hasProp:
				if depth < collected[jIdx].depth {
					removeCollected(jIdx)
					putCollected(jIdx, entry)
				}
			default:
				pDepth := collected[pIdx].depth
				jDepth := collected[jIdx].depth
				if depth < pDepth && depth < jDepth {
					target, drop := pIdx, jIdx
					if jIdx < pIdx {
						target, drop = jIdx, pIdx
					}
					removeCollected(target)
					removeCollected(drop)
					putCollected(target, entry)
				} else if depth < pDepth {
					removeCollected(pIdx)
				}
			}
		}
		if elemType.Kind() == reflect.Struct && typeName != "Time" && typeName != "Decimal" {
			name, fm := getForeignField(field, model)
			if name != "" && fm != nil {
				if prevDepth, exists := foreignDepth[name]; !exists || depth < prevDepth {
					foreignItems[name] = fm
					foreignDepth[name] = depth
				}
			}
		}
	})

	fields := make([]*view.FieldModel, 0, len(collected))
	for _, entry := range collected {
		if entry != nil && entry.model != nil {
			fields = append(fields, entry.model)
		}
	}
	count := len(fields)
	for index, item := range fields {
		if item.Type == "float64" || item.Type == "float32" || item.Type == "float" {
			item.Type = "decimal"
		}
		if item.Type == "decimal" {
			item.Precision = 4
			item.Min = 0
		}
		// if item.Type == "bool" {
		// 	item.Index = count + index
		// }
		if item.IsFieldOrTitle("CreatedAt") || item.IsFieldOrTitle("UpdatedAt") {
			item.Index = count + index + count
		}
		if item.IsFieldOrTitle("CreatedUserName") || item.IsFieldOrTitle("UpdatedUserName") {
			item.Index = count + index + count
		}
		if fn, ok := foreignItems[item.Field]; ok {
			item.Foreign = fn
		}
		if _, ok := model.(pt.IBaseModel); ok {
			if item.IsFieldOrTitle("state") {
				item.Disabled = true
			}
			if item.IsFieldOrTitle("CreatedUserName") || item.IsFieldOrTitle("UpdatedUserName") {
				item.IsEdit = false
			}
			if item.IsFieldOrTitle("code") && item.IsEdit {
				item.Required = true
			}
			if item.IsFieldOrTitle("CreatedAt") || item.IsFieldOrTitle("UpdatedAt") {
				item.IsEdit = false
			}
			if item.IsFieldOrTitle("TraceID") {
				item.Visible = false
			}
		}
		if mv != nil {
			mv.ViewFieldModel(model, item)
		}
	}

	sort.SliceStable(fields, func(i, j int) bool {
		return fields[i].Index < fields[j].Index
	})
	return fields
}
func getField(field reflect.StructField, typeName, current string) *view.FieldModel {
	vfm := &view.FieldModel{}
	vfm.Field, vfm.PropField, vfm.PostType = getfieldname(&field)
	vfm.Title = field.Name
	if title := commonFieldTitle(field.Name, current); title != "" {
		vfm.Title = title
	}
	vfm.IsSearch = true
	vfm.IsEdit = true
	vfm.Visible = true
	vfm.Sorter = true
	vfm.FieldType = field.Type
	if typeName == "Time" {
		vfm.DataTimeType.SetDate(true)
		vfm.Type = "datetime"
	} else {
		vfm.Type = strings.ToLower(typeName)
	}

	if field.Name == "ID" {
		vfm.IsKey = true
		vfm.IsSearch = false
		vfm.IsEdit = false
		vfm.Visible = false
		vfm.Sorter = false
	}
	if field.Name == "Icon" {
		vfm.IsSearch = false
		vfm.Sorter = false
	}
	if field.Name == "CreatedAt" || field.Name == "UpdatedAt" || field.Name == "CreatedUserName" || field.Name == "UpdatedUserName" {
		vfm.IsEdit = false
	}
	return vfm
}
func gormfield(key string, field reflect.StructField) string {
	value := field.Tag.Get("gorm")
	if value == "" {
		return ""
	}
	lowerKey := strings.ToLower(key)
	args := strings.Split(value, ";")
	for _, arg := range args {
		lowerArg := strings.ToLower(arg)
		index := strings.Index(lowerArg, lowerKey)
		if index >= 0 {
			name := arg[index+len(key):]
			return name
		}
	}
	return ""
}

var FOREIGNKEY = "foreignkey:"
var REFERENCES = "references:"

func getForeignField(field reflect.StructField, model interface{}) (string, *view.ForeignModel) {
	rawReferences := gormfield(REFERENCES, field)
	if rawReferences == "-" {
		return "", nil
	}
	rawForeignKey := gormfield(FOREIGNKEY, field)
	if rawForeignKey == "-" {
		return "", nil
	}
	explicitAssociation := rawReferences != "" || rawForeignKey != ""

	foreignkey := rawForeignKey
	if foreignkey == "" {
		foreignkey = "id"
	} else {
		foreignkey = strings.ToLower(foreignkey)
	}
	name := rawReferences
	if name == "" {
		name = field.Name + "ID"
	}
	oof, _, _ := getfieldname(&field)
	if oof == "-" {
		return "", nil
	}

	// 只有模型上实际存在对应的外键属性（显式 references: 或隐式 <Field>ID）时，
	// 才将其识别为 Manage 关联外键；普通结构体或指针字段（如运行时元信息）静默忽略。
	ff := utils.GetPropertyType(model, name)
	if ff == nil {
		if explicitAssociation {
			logx.Error(oof + "生成外键属性时异常:" + utils.GetTypeName(model) + "中未找到" + name + "字段,请确认references:中的字段是否正确,大小写必须一致！")
		}
		return "", nil
	}
	name, _, _ = getfieldname(ff)

	oneObjectType := field.Type
	for oneObjectType.Kind() == reflect.Ptr {
		oneObjectType = oneObjectType.Elem()
	}
	oneObjectTypeName := oneObjectType.Name()
	fm := &view.ForeignModel{
		IsFkey:             true,
		OneObjectTypeName:  oneObjectTypeName,
		OneObjectField:     oof,
		OneObjectName:      oneObjectTypeName,
		OneObjectFieldKey:  foreignkey,
		OneDisplayName:     "name",
		ManyObjectTypeName: utils.GetTypeName(model),
		ManyObjectName:     utils.GetTypeName(model),
		ManyObjectField:    field.Name,
		ManyObjectFieldKey: name,
	}
	fm.FModel = &view.ViewModel{
		Name:   fm.OneObjectTypeName,
		Title:  fm.OneObjectTypeName,
		Fields: make([]*view.FieldModel, 0),
	}
	fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "id", IsKey: true, Type: "string", IsSearch: false, Visible: false})
	// fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "code", Title: "编码", Type: "string", IsSearch: true, Visible: true, Sorter: true})
	fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "name", Title: "名称", Type: "string", IsSearch: true, Visible: true, Sorter: true})
	return name, fm
}
func GetForeignModel(field *view.FieldModel, relevanceModel interface{}, manyFieldKey, display string) *view.ForeignModel {
	fm := &view.ForeignModel{
		IsFkey:             true,
		OneObjectTypeName:  field.Type,
		OneObjectField:     field.Field,
		OneObjectName:      field.Type,
		OneObjectFieldKey:  "id",
		OneDisplayName:     display,
		ManyObjectTypeName: utils.GetTypeName(relevanceModel),
		ManyObjectName:     utils.GetTypeName(relevanceModel),
		ManyObjectField:    field.Field,
		ManyObjectFieldKey: manyFieldKey,
	}
	fm.FModel = &view.ViewModel{
		Name:   fm.OneObjectTypeName,
		Title:  fm.OneObjectTypeName,
		Fields: make([]*view.FieldModel, 0),
	}
	fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "id", IsKey: true, Type: "string", IsSearch: false, Visible: false})
	fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "code", Title: "编码", Type: "string", IsSearch: true, Visible: true, Sorter: true})
	fm.FModel.Fields = append(fm.FModel.Fields, &view.FieldModel{Field: "name", Title: "名称", Type: "string", IsSearch: true, Visible: true, Sorter: true})
	return fm
}
func modelToChildModel(model interface{}, mv IManageView, current string) []*view.ViewChildModel {
	childItems := make([]*view.ViewChildModel, 0)
	utils.DeepForItem(model, func(field, parent reflect.StructField, kind utils.TypeKind) {
		if kind == utils.Array {
			child := getChildModel(field, model, mv, current)
			if mv != nil {
				mv.ViewChildModel(child)
			}
			childItems = append(childItems, child)
		}
	})
	sort.SliceStable(childItems, func(i, j int) bool {
		return childItems[i].Sortindex < childItems[j].Sortindex
	})
	return childItems
}
func getChildModel(field reflect.StructField, model interface{}, mv IManageView, current string) *view.ViewChildModel {
	foreignkey := gormfield(FOREIGNKEY, field)

	vt := field.Type.Elem()
	obj := utils.NewInterfaceByType(vt)
	vm := &view.ViewChildModel{
		IsAdd:      true,
		IsEdit:     true,
		IsRemove:   true,
		IsSelect:   false,
		IsCheck:    true,
		ForeignKey: foreignkey,
		References: gormfield(REFERENCES, field),
	}
	vm.ViewModel = *getviewModel(obj, mv, field.Name, current)
	for _, f := range vm.ViewModel.Fields {
		if f.IsFieldOrTitle(foreignkey) {
			f.Visible = false
			f.IsSearch = false
		}
		if f.IsFieldOrTitle("CreatedAt") || f.IsFieldOrTitle("UpdatedAt") {
			f.Visible = false
			f.IsSearch = false
		}
	}
	vm.Name = field.Name
	vm.Visible = true
	if field.Name == "ReleaseRecord" {
		vm.Title = "发布记录"
		vm.IsAdd = false
		vm.IsEdit = false
		vm.IsRemove = false
		vm.IsCheck = false
		vm.Sortindex = 100
	}
	if mv != nil {
		mv.ViewChildModel(vm)
	}
	return vm
}
func getviewModel(instance interface{}, mv IManageView, name, current string) *view.ViewModel {
	vm := &view.ViewModel{}
	vm.Name = utils.GetTypeName(instance)
	vm.Title = name
	vm.Commands = make([]*view.CommandModel, 0)
	vm.Fields = modelToFiled(instance, mv, current)
	return vm
}
