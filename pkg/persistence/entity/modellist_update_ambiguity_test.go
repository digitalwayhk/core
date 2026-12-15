package entity

import (
	"testing"

	persistencetypes "github.com/digitalwayhk/core/pkg/persistence/types"
	servertypes "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type ambiguousUpdateAction struct {
	rowsToReturn int
	lastSearch   *persistencetypes.SearchItem
}

func (*ambiguousUpdateAction) Transaction() error { return nil }
func (a *ambiguousUpdateAction) Load(item *persistencetypes.SearchItem, result interface{}) error {
	a.lastSearch = item
	items := result.(*[]*duplicateModelListItem)
	for i := 0; i < a.rowsToReturn; i++ {
		existing := &duplicateModelListItem{Model: NewModel()}
		existing.ID = 77
		*items = append(*items, existing)
	}
	return nil
}
func (*ambiguousUpdateAction) Insert(interface{}) error                    { return nil }
func (*ambiguousUpdateAction) Update(interface{}) error                    { return nil }
func (*ambiguousUpdateAction) Delete(interface{}) error                    { return nil }
func (*ambiguousUpdateAction) Raw(string, interface{}) error               { return nil }
func (*ambiguousUpdateAction) Exec(string, interface{}) error              { return nil }
func (*ambiguousUpdateAction) GetModelDB(interface{}) (interface{}, error) { return nil, nil }
func (*ambiguousUpdateAction) Commit() error                               { return nil }
func (*ambiguousUpdateAction) GetRunDB() interface{}                       { return nil }
func (*ambiguousUpdateAction) Rollback() error                             { return nil }

// TestModelListUpdateAmbiguousIDFailClosed 验证 Update 写前查旧行使用 Size=2 探测并在多行命中时 fail-closed 返回 409。
func TestModelListUpdateAmbiguousIDFailClosed(t *testing.T) {
	action := &ambiguousUpdateAction{rowsToReturn: 2}
	list := NewModelList[duplicateModelListItem](action)

	target := &duplicateModelListItem{Model: &Model{ID: 77}}
	err := list.Update(target)
	require.Error(t, err)
	require.NotNil(t, action.lastSearch)
	require.Equal(t, 1, action.lastSearch.Page)
	require.Equal(t, 2, action.lastSearch.Size)
	require.True(t, action.lastSearch.SkipCount)

	contract := servertypes.ResolvePublicError(err)
	require.Equal(t, servertypes.ErrorKindConflict, contract.Kind)
	require.Equal(t, servertypes.PublicCodeConflict, contract.Code)
	require.Equal(t, 409, contract.HTTPStatus)
	require.Equal(t, "record target is ambiguous", contract.Message)
	require.Empty(t, list.UpdateArray(), "ambiguous update must not queue item for Save")
}

// TestModelListUpdateSingleMatchSucceeds 验证唯一命中一行时 Update 仍正常入队。
func TestModelListUpdateSingleMatchSucceeds(t *testing.T) {
	action := &ambiguousUpdateAction{rowsToReturn: 1}
	list := NewModelList[duplicateModelListItem](action)

	target := &duplicateModelListItem{Model: &Model{ID: 77}}
	require.NoError(t, list.Update(target))
	require.Len(t, list.UpdateArray(), 1)
}
