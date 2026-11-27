package entity

import (
	"testing"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/stretchr/testify/require"
)

type nilTestModel struct {
	*Model
	Name string `json:"name"`
}

func (m *nilTestModel) NewModel() {
	if m.Model == nil {
		m.Model = NewModel()
	}
}

type panicLoadAction struct {
	types.IDataAction
}

func (*panicLoadAction) Load(*types.SearchItem, interface{}) error {
	panic("boom during load")
}

func TestModelListNilAndPanicGuards(t *testing.T) {
	var nilList *ModelList[nilTestModel]

	require.Error(t, nilList.LoadList(&types.SearchItem{Page: 1, Size: 10}))
	require.Error(t, nilList.PreLoadList(&types.SearchItem{Page: 1, Size: 10}))
	require.Error(t, nilList.ReLoadList())
	require.Error(t, nilList.load(nil))
	require.Error(t, nilList.searchHook(nil))

	empty := &ModelList[nilTestModel]{}
	require.Error(t, empty.load(nil))
	require.Error(t, empty.PreLoadList(nil))
	require.Error(t, empty.searchHook(nil))

	// hideEntity 为 nil 且 item.Model 为 nil 时，defer recover 捕获 panic 不得二次崩溃，且应返回非 nil error
	panicking := &ModelList[nilTestModel]{
		ada: &panicLoadAction{},
	}
	err := panicking.LoadList(&types.SearchItem{Page: 1, Size: 10})
	require.Error(t, err)

	// hideEntity 为 nil 但提供有效 Model，底层 Load panic 时同样不二次崩溃且透出 panic 信息
	model := &nilTestModel{}
	model.NewModel()
	err = panicking.LoadList(&types.SearchItem{Page: 1, Size: 10, Model: model})
	require.Error(t, err)
	require.Contains(t, err.Error(), "boom during load")
}
