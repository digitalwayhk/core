package manage

import (
	"errors"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"

	st "github.com/digitalwayhk/core/pkg/server/types"
)

type Operation[T pt.IModel] struct {
	list     *entity.ModelList[T]
	instance interface{}
	Model    *T `json:"model"`
}

func unwrapManageOwner(instance interface{}) interface{} {
	for instance != nil {
		prh, ok := instance.(st.IPackRouterHook)
		if !ok {
			break
		}
		next := prh.GetInstance()
		if next == nil || next == instance {
			break
		}
		instance = next
	}
	return instance
}

func NewOperation[T pt.IModel](instance interface{}) Operation[T] {
	return Operation[T]{
		instance: unwrapManageOwner(instance),
	}
}

func (own *Operation[T]) initList() {
	if gl, ok := own.instance.(IGetModelList); ok {
		l := gl.GetList()
		own.list, _ = l.(*entity.ModelList[T])
	}
}

func resolveManageRouterOwner(boundInstance *interface{}, self st.IRouter, instance interface{}) (interface{}, bool) {
	owner := unwrapManageOwner(*boundInstance)
	if owner == nil {
		owner = unwrapManageOwner(instance)
	}
	if *boundInstance == nil && instance != nil && instance != self && owner != nil && owner != self {
		*boundInstance = owner
		return owner, true
	}
	return owner, false
}

func (own *Operation[T]) resolveNewOwner(self st.IRouter, instance interface{}) (interface{}, bool) {
	owner, boundInPlace := resolveManageRouterOwner(&own.instance, self, instance)
	if boundInPlace {
		own.initList()
	}
	return owner, boundInPlace
}

// Clean 归还池前释放请求模型与列表引用。
func (own *Operation[T]) Clean() {
	own.list = nil
	own.Model = nil
}

func (own *Operation[T]) New(instance interface{}) st.IRouter {
	owner, boundInPlace := own.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := &Operation[T]{
		instance: owner,
	}
	next.initList()
	return next
}
func (own *Operation[T]) Parse(req st.IRequest) error {
	own.initList()
	if ms, ok := own.instance.(IManageService); ok {
		err := ms.ParseBefore(own, req)
		if err != nil {
			return err
		}
	}
	model := own.list.NewItem()
	err := req.Bind(model)
	if err != nil {
		return err
	}
	own.Model = model
	if ms, ok := own.instance.(IManageService); ok {
		err := ms.ParseAfter(own, req)
		if err != nil {
			return err
		}
	}
	return nil
}
func (own *Operation[T]) Validation(req st.IRequest) error {
	return nil
}
func (own *Operation[T]) ValidationBefore(sender interface{}, req st.IRequest) (error, bool) {
	if ms, ok := own.instance.(IManageService); ok {
		err, stop := ms.ValidationBefore(sender, req)
		if err != nil {
			return err, true
		}
		return err, stop
	}
	return nil, false
}
func (own *Operation[T]) ValidationAfter(sender interface{}, req st.IRequest) error {
	if ms, ok := own.instance.(IManageService); ok {
		err := ms.ValidationAfter(sender, req)
		if err != nil {
			return err
		}
	}
	return nil
}
func (own *Operation[T]) Do(req st.IRequest) (interface{}, error) {
	return own.Model, nil
}
func (own *Operation[T]) RouterInfo() *st.RouterInfo {
	return RouterInfo(own)
}
func (own *Operation[T]) GetInstance() interface{} {
	return own.instance
}

func loadManageTargetByID[T pt.IModel](list *entity.ModelList[T], id uint, model *T) (*T, error) {
	if list == nil {
		return nil, errors.New("model list is not initialized")
	}
	item := list.GetSearchItem()
	item.AddWhereN("Id", id)
	item.SkipCount = true
	item.Page = 1
	item.Size = 2
	item.Model = model
	if err := list.LoadList(item); err != nil {
		return nil, err
	}
	rows := list.ToArray()
	if len(rows) == 0 {
		return nil, newRecordNotFoundError()
	}
	if len(rows) > 1 {
		return nil, newRecordAmbiguousError()
	}
	return rows[0], nil
}

func resolveManageOldItem[T pt.IModel](op *Operation[T], sender interface{}, req st.IRequest) (*T, error) {
	if op.Model == nil {
		return nil, newRecordIDRequiredError()
	}
	if resolver, ok := op.instance.(IManageTargetResolver[T]); ok {
		old, err := resolver.ResolveManageTarget(sender, op.Model, req)
		if err != nil {
			return nil, err
		}
		if old == nil {
			return nil, newRecordNotFoundError()
		}
		return old, nil
	}
	id := (*op.Model).GetID()
	if id == 0 {
		return nil, newRecordIDRequiredError()
	}
	if op.list == nil {
		op.initList()
	}
	return loadManageTargetByID(op.list, id, op.Model)
}
