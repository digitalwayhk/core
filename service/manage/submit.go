package manage

import (
	"reflect"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/types"
)

// Submit 提交，用于确认数据设置完成，该状态数据不可修改
type Submit[T pt.IModel] struct {
	Operation[T]
}

func NewSubmit[T pt.IModel](instance interface{}) *Submit[T] {
	return &Submit[T]{
		Operation: NewOperation[T](instance),
	}
}
func (own *Submit[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := own.Operation.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := NewSubmit[T](owner)
	next.initList()
	return next
}
func (own *Submit[T]) Validation(req types.IRequest) error {
	err, stop := own.Operation.ValidationBefore(own, req)
	if err != nil {
		return err
	}
	if stop {
		return err
	}
	err = own.Operation.ValidationAfter(own, req)
	return err
}
func (own *Submit[T]) Do(req types.IRequest) (interface{}, error) {
	if own.Model == nil {
		return nil, newRecordIDRequiredError()
	}
	obm := getIModel(own.Model)
	if obm == nil || obm.GetID() == 0 {
		return nil, newRecordIDRequiredError()
	}
	model, err := own.list.SearchId(obm.GetID(), func(si *pt.SearchItem) {
		si.Model = own.Model
	})
	if err != nil {
		return nil, err
	}
	if model == nil {
		return nil, newRecordNotFoundError()
	}

	// Prefer the typed ISubmitHook[T] over the generic DoBefore to avoid
	// type assertions on sender inside the controller.
	if hook, ok := own.instance.(ISubmitHook[T]); ok {
		if err := hook.OnSubmit(model, req); err != nil {
			return nil, err
		}
	} else if submit, ok := own.instance.(IManageService); ok {
		data, err, stop := submit.DoBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}

	bm := getbaseModel(model)
	if bm != nil {
		if bm.State == 0 {
			bm.State = 1
			if err := own.list.Update(model); err != nil {
				return nil, err
			}
			if err := own.list.Save(); err != nil {
				return nil, err
			}
		}
	}
	if submit, ok := own.instance.(IManageService); ok {
		data, err := submit.DoAfter(own, req)
		if err != nil || data != nil {
			return data, err
		}
	}
	return model, nil
}
func getIModel(instance interface{}) pt.IModel {
	im, _ := instance.(pt.IModel)
	return im
}
func getbaseModel(instance interface{}) *entity.BaseModel {
	if bm, ok := instance.(*entity.BaseModel); ok {
		return bm
	}
	return findEmbeddedBaseModel(reflect.ValueOf(instance), make(map[reflect.Type]bool))
}

func findEmbeddedBaseModel(v reflect.Value, visited map[reflect.Type]bool) *entity.BaseModel {
	if !v.IsValid() {
		return nil
	}
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return nil
		}
		if v.CanInterface() {
			if bm, ok := v.Interface().(*entity.BaseModel); ok {
				return bm
			}
		}
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return nil
	}
	t := v.Type()
	if visited[t] {
		return nil
	}
	visited[t] = true
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.Anonymous {
			continue
		}
		fv := v.Field(i)
		if bm := findEmbeddedBaseModel(fv, visited); bm != nil {
			return bm
		}
	}
	return nil
}
func getorderModel(instance interface{}) *entity.BaseOrderModel {
	return instance.(*entity.BaseOrderModel)
}
func (own *Submit[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
