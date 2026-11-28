package entity

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/stretchr/testify/require"
)

type strictAdapterTestModel struct {
	*Model
	Title string `json:"title"`
}

func (m *strictAdapterTestModel) NewModel() {
	if m.Model == nil {
		m.Model = NewModel()
	}
}

func (*strictAdapterTestModel) GetLocalDBName() string  { return "strict_adapter_should_not_create" }
func (*strictAdapterTestModel) GetRemoteDBName() string { return "strict_adapter_should_not_create" }

func TestModelListRequireExplicitAdapterPreventsImplicitSQLiteFallback(t *testing.T) {
	workDir := t.TempDir()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
	})

	prev := RequireExplicitAdapterEnabled()
	SetRequireExplicitAdapter(true)
	t.Cleanup(func() {
		SetRequireExplicitAdapter(prev)
	})

	list := NewModelList[strictAdapterTestModel](nil)
	err = list.LoadList(&types.SearchItem{Page: 1, Size: 10, Model: &strictAdapterTestModel{Model: NewModel()}})
	require.ErrorIs(t, err, ErrExplicitAdapterRequired)

	_, err = list.SearchSum("ID")
	require.ErrorIs(t, err, ErrExplicitAdapterRequired)

	err = list.Add(&strictAdapterTestModel{Model: NewModel(), Title: "item"})
	require.ErrorIs(t, err, ErrExplicitAdapterRequired)

	_, err = list.GetDB()
	require.ErrorIs(t, err, ErrExplicitAdapterRequired)

	_, statErr := os.Stat(filepath.Join(workDir, "db"))
	require.True(t, os.IsNotExist(statErr), "strict explicit-adapter mode must not touch local db/")

	explicitPath := filepath.Join(workDir, "explicit.ldb")
	action := oltp.NewFixedSqlite(explicitPath)
	require.NoError(t, oltp.EnsureModels(action, &strictAdapterTestModel{Model: NewModel()}))

	explicitList := NewModelList[strictAdapterTestModel](action)
	require.NoError(t, explicitList.LoadList(&types.SearchItem{Page: 1, Size: 10, Model: &strictAdapterTestModel{Model: NewModel()}}))
}
