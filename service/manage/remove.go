package manage

import (
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/types"
)

type Remove[T pt.IModel] struct {
	Operation[T]
	Ids     []uint `json:"ids"`
	OldItem *T
}

func NewRemove[T pt.IModel](instance interface{}) *Remove[T] {
	return &Remove[T]{
		Operation: NewOperation[T](instance),
	}
}

// Clean 归还池前释放待删除旧记录和批量 ID 引用。
func (own *Remove[T]) Clean() {
	own.Operation.Clean()
	own.OldItem = nil
	own.Ids = nil
}

func (own *Remove[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := own.Operation.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := NewRemove[T](owner)
	next.initList()
	return next
}
func (own *Remove[T]) Validation(req types.IRequest) error {
	err, stop := own.Operation.ValidationBefore(own, req)
	if err != nil {
		return err
	}
	if stop {
		return err
	}
	if own.Model == nil {
		return newRecordIDRequiredError()
	}
	id := (*own.Model).GetID()
	if id == 0 {
		return newRecordIDRequiredError()
	}
	old, err := own.list.SearchId(id, func(si *pt.SearchItem) {
		si.Model = own.Model
	})
	if err != nil {
		return err
	}
	if old == nil {
		return newRecordNotFoundError()
	}
	own.OldItem = old
	err = own.Operation.ValidationAfter(own, req)
	return err
}
func modelRemoveValid(item interface{}) error {
	// model := item.(models.Model)
	// if model.State > 0 {
	// 	return errors.New("model state >0 can not remove")
	// }
	return nil
}
func (own *Remove[T]) Do(req types.IRequest) (interface{}, error) {
	if remove, ok := own.instance.(IManageService); ok {
		data, err, stop := remove.DoBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}
	item := own.OldItem
	if item == nil {
		item = own.Model
	}
	err := own.list.Remove(item)
	if err != nil {
		return nil, err
	}
	err = own.list.Save()
	if err != nil {
		return nil, err
	}
	if remove, ok := own.instance.(IManageService); ok {
		data, err := remove.DoAfter(own, req)
		return data, err
	}
	return own.Model, err
}
func (own *Remove[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
