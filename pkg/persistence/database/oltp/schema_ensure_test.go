package oltp

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
)

type ensureTestRecord struct {
	ID       uint   `gorm:"primarykey"`
	Hashcode string `gorm:"column:hashcode;type:varchar(255);uniqueIndex"`
	Name     string
}

func (*ensureTestRecord) GetLocalDBName() string  { return "ensure_test_db" }
func (*ensureTestRecord) GetRemoteDBName() string { return "ensure_test_db" }

type mockMinimalDataAction struct {
	loadedModels []interface{}
}

func (m *mockMinimalDataAction) Transaction() error { return nil }
func (m *mockMinimalDataAction) Load(item *types.SearchItem, result interface{}) error {
	m.loadedModels = append(m.loadedModels, item.Model)
	return nil
}
func (m *mockMinimalDataAction) Insert(interface{}) error                    { return nil }
func (m *mockMinimalDataAction) Update(interface{}) error                    { return nil }
func (m *mockMinimalDataAction) Delete(interface{}) error                    { return nil }
func (m *mockMinimalDataAction) Raw(string, interface{}) error               { return nil }
func (m *mockMinimalDataAction) Exec(string, interface{}) error              { return nil }
func (m *mockMinimalDataAction) GetModelDB(interface{}) (interface{}, error) { return nil, nil }
func (m *mockMinimalDataAction) Commit() error                               { return nil }
func (m *mockMinimalDataAction) GetRunDB() interface{}                       { return nil }
func (m *mockMinimalDataAction) Rollback() error                             { return nil }

func TestEnsureModelsFallbackAndValidation(t *testing.T) {
	require.Error(t, EnsureModels(nil, &ensureTestRecord{}))

	mock := &mockMinimalDataAction{}
	require.Error(t, EnsureModels(mock, ensureTestRecord{}))

	rec := &ensureTestRecord{}
	require.NoError(t, EnsureModels(mock, rec))
	require.Len(t, mock.loadedModels, 1)
	require.Same(t, rec, mock.loadedModels[0])
}

func TestEnsureModelsSQLiteRunsDuringServerInitAndRejectsTx(t *testing.T) {
	workDir := t.TempDir()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
		ClearTableCache()
		sharedSqliteInstances = sync.Map{}
	})

	config.BeginServerInitialization()
	t.Cleanup(config.EndServerInitialization)

	action := GetSharedSqliteInstance("ensure_init_window")
	t.Cleanup(func() { _ = action.DeleteDB() })

	// 确认 GetLocalDBName 使用自定义 db 目录下的 sqlite 实例。
	require.NoError(t, EnsureModels(action, &ensureTestRecord{}))

	var count int64
	db, err := action.GetModelDB(&ensureTestRecord{})
	require.NoError(t, err)
	require.NotNil(t, db)
	require.NoError(t, action.db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='ensure_test_record'").Scan(&count).Error)
	require.Equal(t, int64(1), count)

	// 事务中禁止调用 EnsureModelSchema / EnsureModels。
	require.NoError(t, action.Transaction())
	t.Cleanup(func() { _ = action.Rollback() })
	err = EnsureModels(action, &ensureTestRecord{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "forbidden in business transaction")

	mysqlAction := NewMySQL(&Config{Database: "test_db"})
	require.NoError(t, mysqlAction.Transaction())
	err = EnsureModels(mysqlAction, &ensureTestRecord{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "forbidden in business transaction")
}

func TestSqliteStrictSchemaFailsClosedUntilEnsureModels(t *testing.T) {
	t.Cleanup(func() {
		SetStrictSchema(false)
		ClearTableCache()
	})

	dbPath := filepath.Join(t.TempDir(), "strict.ldb")
	action := NewFixedSqlite(dbPath)
	action.StrictSchema = true

	rec := &ensureTestRecord{Hashcode: "h1", Name: "alpha"}
	var list []*ensureTestRecord

	err := action.Load(&types.SearchItem{Page: 1, Size: 10, Model: &ensureTestRecord{}}, &list)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	err = action.Insert(rec)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	err = action.Update(rec)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	err = action.Delete(rec)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	_, err = action.ExistsByID(&ensureTestRecord{}, 1)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	// 先通过 EnsureModels 完成预热。
	require.NoError(t, EnsureModels(action, &ensureTestRecord{}))

	// Clone 应继承 StrictSchema 语义，且在已预热表上正常执行 CRUD。
	cloned := action.Clone().(*Sqlite)
	require.True(t, cloned.StrictSchema)

	require.NoError(t, cloned.Insert(rec))
	exists, err := cloned.ExistsByHashcode(&ensureTestRecord{}, "h1")
	require.NoError(t, err)
	require.True(t, exists)

	require.NoError(t, cloned.Load(&types.SearchItem{Page: 1, Size: 10, Model: &ensureTestRecord{}}, &list))
	require.Len(t, list, 1)
	require.Equal(t, "alpha", list[0].Name)
}

func TestGlobalStrictSchemaToggle(t *testing.T) {
	prev := StrictSchemaEnabled()
	SetStrictSchema(true)
	t.Cleanup(func() {
		SetStrictSchema(prev)
		ClearTableCache()
	})

	action := NewFixedSqlite(filepath.Join(t.TempDir(), "global_strict.ldb"))
	var list []*ensureTestRecord
	err := action.Load(&types.SearchItem{Page: 1, Size: 10, Model: &ensureTestRecord{}}, &list)
	require.ErrorIs(t, err, ErrSchemaNotInitialized)

	require.NoError(t, EnsureModels(action, &ensureTestRecord{}))
	require.NoError(t, action.Load(&types.SearchItem{Page: 1, Size: 10, Model: &ensureTestRecord{}}, &list))
}
