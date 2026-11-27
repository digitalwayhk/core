package manage

import (
	"reflect"

	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
)

type Edit[T pt.IModel] struct {
	Operation[T]
	OldItem    *T
	EditRecord interface{}
}

func NewEdit[T pt.IModel](instance interface{}) *Edit[T] {
	return &Edit[T]{
		Operation: NewOperation[T](instance),
	}
}

// Clean 归还池前释放旧记录和请求上下文引用。
func (own *Edit[T]) Clean() {
	own.Operation.Clean()
	own.OldItem = nil
	own.EditRecord = nil
}

func (own *Edit[T]) New(instance interface{}) types.IRouter {
	owner, boundInPlace := own.Operation.resolveNewOwner(own, instance)
	if boundInPlace {
		return own
	}
	next := NewEdit[T](owner)
	next.initList()
	return next
}
func (own *Edit[T]) Validation(req types.IRequest) error {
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
func modelEditValid(item interface{}) error {
	// model := item.(models.Model) //TODO: check interface 不能转换为基Struct
	// if model.State > 0 {
	// 	return errors.New("model state >0 can not edit")
	// }
	return nil
}
func (own *Edit[T]) Do(req types.IRequest) (interface{}, error) {
	if edit, ok := own.instance.(IManageService); ok {
		data, err, stop := edit.DoBefore(own, req)
		if stop {
			return data, err
		}
		if err != nil {
			return nil, err
		}
	}
	if own.Model == nil {
		return nil, newRecordIDRequiredError()
	}
	if own.OldItem == nil {
		return nil, newRecordNotFoundError()
	}
	uid, uname := req.GetUser()
	if uid != "" {
		utils.SetPropertyValue(own.Model, "UpdatedUser", uid)
		utils.SetPropertyValue(own.OldItem, "UpdatedUser", uid)
	}
	if uname != "" {
		utils.SetPropertyValue(own.Model, "UpdatedUserName", uname)
		utils.SetPropertyValue(own.OldItem, "UpdatedUserName", uname)
	}
	copyManageEditableFields(own.OldItem, own.Model)

	err := own.list.Update(own.OldItem)
	if err != nil {
		return nil, err
	}
	err = own.list.Save()
	if err != nil {
		return nil, err
	}
	if edit, ok := own.instance.(IManageService); ok {
		data, err := edit.DoAfter(own, req)
		if err != nil || data != nil {
			return data, err
		}
	}
	return own.Model, err
}

func copyManageEditableFields(dst, src interface{}) {
	dstVal := reflect.ValueOf(dst)
	srcVal := reflect.ValueOf(src)
	for dstVal.Kind() == reflect.Ptr && srcVal.Kind() == reflect.Ptr {
		if dstVal.IsNil() || srcVal.IsNil() {
			return
		}
		dstVal = dstVal.Elem()
		srcVal = srcVal.Elem()
	}
	if !dstVal.IsValid() || !srcVal.IsValid() || dstVal.Kind() != reflect.Struct || srcVal.Kind() != reflect.Struct || dstVal.Type() != srcVal.Type() {
		return
	}
	copyEditableStruct(dstVal, srcVal)
}

func copyEditableStruct(dstVal, srcVal reflect.Value) {
	st := dstVal.Type()
	for i := 0; i < st.NumField(); i++ {
		sf := st.Field(i)
		df := dstVal.Field(i)
		srf := srcVal.Field(i)
		if sf.Anonymous {
			if sf.Type.Kind() == reflect.Ptr {
				if srf.IsNil() {
					continue
				}
				if df.IsNil() {
					if !df.CanSet() {
						continue
					}
					df.Set(reflect.New(df.Type().Elem()))
				}
				if df.Elem().Kind() == reflect.Struct && srf.Elem().Kind() == reflect.Struct {
					copyEditableStruct(df.Elem(), srf.Elem())
				}
				continue
			}
			if sf.Type.Kind() == reflect.Struct {
				copyEditableStruct(df, srf)
			}
			continue
		}
		if !df.CanSet() {
			continue
		}
		if isManageNonEditableField(sf) {
			continue
		}
		if srf.Kind() == reflect.Ptr && srf.IsNil() {
			continue
		}
		if df.Type() == srf.Type() {
			df.Set(srf)
		}
	}
}

func isManageNonEditableField(sf reflect.StructField) bool {
	if sf.Tag.Get("json") == "-" {
		return true
	}
	switch sf.Name {
	case "ID", "TraceID", "Hashcode", "CreatedAt", "UpdatedAt",
		"CreatedUser", "CreatedUserName", "UpdatedUser", "UpdatedUserName", "ModelState":
		return true
	default:
		return false
	}
}

func (own *Edit[T]) RouterInfo() *types.RouterInfo {
	return RouterInfo(own)
}
