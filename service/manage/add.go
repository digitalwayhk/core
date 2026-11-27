package manage

import (
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
)

type Add[T pt.IModel] struct {
	Operation[T]
}

func NewAdd[T pt.IModel](instance interface{}) *Add[T] {
	return &Add[T]{
		Operation: NewOperation[T](instance),
	}
}
func (own *Add[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := own.Operation.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := NewAdd[T](owner)
	next.initList()
	return next
}
func (own *Add[T]) Validation(req types.IRequest) error {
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
func setModelID(model interface{}, id uint) {
	if im, ok := model.(pt.IModel); ok {
		if im.GetID() == 0 {
			im.SetID(id)
		}
	}
}
func (own *Add[T]) Do(req types.IRequest) (interface{}, error) {
	if add, ok := own.instance.(IManageService); ok {
		data, err, stop := add.DoBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}
	setModelID(own.Model, req.NewID())
	uid, uname := req.GetUser()
	if uid != "" {
		utils.SetPropertyValue(own.Model, "CreatedUser", uid)
	}
	if uname != "" {
		utils.SetPropertyValue(own.Model, "CreatedUserName", uname)
	}
	err := own.list.Add(own.Model)
	if err != nil {
		return nil, err
	}
	err = own.list.Save()
	if err != nil {
		return nil, err
	}
	if add, ok := own.instance.(IManageService); ok {
		data, err := add.DoAfter(own, req)
		if data != nil {
			return data, err
		}
	}
	return own.Model, err
}
func (own *Add[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
