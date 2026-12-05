package oltp

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var _ types.IDBName = (*testDynamicDBModel)(nil)

type testDynamicDBModel struct {
	remote string
	local  string
}

func (m *testDynamicDBModel) GetLocalDBName() string  { return m.local }
func (m *testDynamicDBModel) GetRemoteDBName() string { return m.remote }

func TestMySQLResolveDBNameFailClosedAndValidation(t *testing.T) {
	m := NewMySQL(&Config{})
	m.Name = "cached_fallback_db"

	_, err := m.resolveDBName(&testDynamicDBModel{remote: "__unbound_market__"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unbound")

	_, err = m.resolveDBName(&testDynamicDBModel{})
	require.Error(t, err, "implementing IDBName with empty name must fail closed without falling back to m.Name")

	_, err = m.resolveDBName(&testDynamicDBModel{remote: "bad`name; DROP DATABASE mysql;--"})
	require.Error(t, err)

	got, err := m.resolveDBName(&testDynamicDBModel{remote: "tenant_db-01"})
	require.NoError(t, err)
	require.Equal(t, "tenant_db-01", got)

	got, err = m.resolveDBName(nil)
	require.NoError(t, err)
	require.Equal(t, "cached_fallback_db", got)

	require.Equal(t, "", m.GetSyncPoolKey(&testDynamicDBModel{remote: "__unbound_market__"}))
}

func TestMySQLCloneResetsTransactionStateAndDeleteDBRejectsInvalidName(t *testing.T) {
	src := NewMySQL(&Config{})
	src.Name = "orders_db"
	src.isTansaction = true
	src.txDBName = "orders_db"
	src.txOptions = &sql.TxOptions{Isolation: sql.LevelReadCommitted}

	cloned := src.Clone().(*MySQL)
	require.False(t, cloned.isTansaction)
	require.Empty(t, cloned.txDBName)
	require.Nil(t, cloned.tx)
	require.Nil(t, cloned.txOptions)
	require.Equal(t, "orders_db", cloned.Name)

	require.NoError(t, validateMySQLDBName("valid_db-01"))
	require.Error(t, validateMySQLDBName(strings.Repeat("a", 65)))
	require.NoError(t, validateMySQLCharset("utf8mb4"))
	require.Error(t, validateMySQLCharset(""))
	require.Error(t, validateMySQLCharset("utf8mb4; DROP TABLE users"))
	require.Error(t, validateMySQLCharset(strings.Repeat("a", 33)))

	empty := NewMySQL(&Config{})
	require.Error(t, empty.DeleteDB())
	empty.Name = "bad`db"
	require.Error(t, empty.DeleteDB())
}

func TestMySQLErrorHandlerDoesNotReplayInTransaction(t *testing.T) {
	m := NewMySQL(&Config{})
	m.Name = "tx_db"
	m.isTansaction = true

	replayed := false
	cause := errors.New("Table 'tx_db.foo' doesn't exist")
	err := m.errorHandler(cause, &transactionProbe{}, func(*gorm.DB, interface{}) error {
		replayed = true
		return nil
	})
	require.ErrorIs(t, err, cause)
	require.False(t, replayed)
}

func TestSQLiteClonePreservesMmapSizeAndRollbackResetsFlag(t *testing.T) {
	base := NewFixedSqlite(fmt.Sprintf("sqlite_clone_mmap_%d", time.Now().UnixNano()))
	t.Cleanup(func() { _ = base.DeleteDB() })
	base.MmapSize = 64 << 20
	require.NoError(t, base.Transaction())
	require.NoError(t, base.Rollback())
	require.False(t, base.isTansaction)

	cloned := base.Clone().(*Sqlite)
	require.Equal(t, int64(64<<20), cloned.MmapSize)
	require.False(t, cloned.isTansaction)
}
