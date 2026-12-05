package manage

import (
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/types"
)

type Release[T pt.IModel] struct {
	Operation[T]
}

func NewRelease[T pt.IModel](instance interface{}) *Release[T] {
	return &Release[T]{
		Operation: NewOperation[T](instance),
	}
}
func (own *Release[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := own.Operation.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := NewRelease[T](owner)
	next.initList()
	return next
}
func (own *Release[T]) Validation(req types.IRequest) error {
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
func (own *Release[T]) Do(req types.IRequest) (interface{}, error) {
	if own.Model == nil {
		return nil, newRecordIDRequiredError()
	}
	id := (*own.Model).GetID()
	if id == 0 {
		return nil, newRecordIDRequiredError()
	}

	// Prefer the typed IReleaseHook[T] over the generic DoBefore.
	if hook, ok := own.instance.(IReleaseHook[T]); ok {
		if err := hook.OnRelease(own.Model, req); err != nil {
			return nil, err
		}
	} else if release, ok := own.instance.(IManageService); ok {
		data, err, stop := release.DoBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}

	if err := own.list.Update(own.Model); err != nil {
		return nil, err
	}
	if err := own.list.Save(); err != nil {
		return nil, err
	}
	if release, ok := own.instance.(IManageService); ok {
		data, err := release.DoAfter(own, req)
		if err != nil || data != nil {
			return data, err
		}
	}
	return own.Model, nil
}

func (own *Release[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
