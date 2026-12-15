package oltp

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type changingHashRecord struct {
	ID       uint `gorm:"primaryKey"`
	Name     string
	Hashcode string `gorm:"column:hashcode;uniqueIndex"`
}

func (record *changingHashRecord) Equals(other interface{}) bool {
	model, ok := other.(types.IModel)
	return ok && model.GetID() == record.ID
}

func (record *changingHashRecord) GetID() uint                 { return record.ID }
func (record *changingHashRecord) SetID(id uint)               { record.ID = id }
func (record *changingHashRecord) GetHash() string             { return record.Hashcode }
func (record *changingHashRecord) SetHashcode(hashcode string) { record.Hashcode = hashcode }

// TestUpdateDataUsesIDWhenHashChanges 验证具有 ID 的模型在哈希改变后仍能定位并更新原记录。
func TestUpdateDataUsesIDWhenHashChanges(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&changingHashRecord{}))
	require.NoError(t, db.Create(&changingHashRecord{ID: 1, Name: "old", Hashcode: "old-hash"}).Error)

	changed := &changingHashRecord{ID: 1, Name: "new", Hashcode: "new-hash"}
	require.NoError(t, updateData(db, changed))

	var stored changingHashRecord
	require.NoError(t, db.First(&stored, 1).Error)
	require.Equal(t, "new", stored.Name)
	require.Equal(t, "new-hash", stored.Hashcode)
}

type scopedLoadRecord struct {
	ID        uint `gorm:"primaryKey"`
	AccountID string
	Name      string
}

func (*scopedLoadRecord) ScopesHandler() func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB { return db }
}

// TestLoadSkipCountExecutesOneSelect 验证业务热路径显式放弃总数时不再执行 COUNT 往返。
func TestLoadSkipCountExecutesOneSelect(t *testing.T) {
	var statements bytes.Buffer
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.New(
		log.New(&statements, "", 0),
		logger.Config{SlowThreshold: time.Second, LogLevel: logger.Info},
	)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&scopedLoadRecord{}))
	require.NoError(t, db.Create(&scopedLoadRecord{AccountID: "account-a", Name: "first"}).Error)
	statements.Reset()

	query := &types.SearchItem{Page: 1, Size: 1, Total: 99, Model: &scopedLoadRecord{}, SkipCount: true}
	query.AddWhereN("Name", "first")
	query.AddSortN("AccountID", false)
	var rows []*scopedLoadRecord
	require.NoError(t, load(db, query, &rows))
	require.Len(t, rows, 1)
	require.Zero(t, query.Total, "skip-count query must not claim a full result total")

	sql := strings.ToUpper(statements.String())
	require.NotContains(t, sql, "COUNT(")
	require.Equal(t, 1, strings.Count(sql, "SELECT"), statements.String())
}

type filteredScopeRecord struct {
	ID        uint `gorm:"primaryKey"`
	AccountID string
	Name      string
}

func (filteredScopeRecord) TableName() string { return "filtered_scope_records" }

func (*filteredScopeRecord) ScopesHandler() func(*gorm.DB) *gorm.DB {
	// 返回带 Where 的 clone==0 DB，验证 Count 与 Find 不会互相污染 Statement
	return func(db *gorm.DB) *gorm.DB {
		return db.Where("account_id = ?", "account-a")
	}
}

type nilScopeRecord struct {
	ID   uint `gorm:"primaryKey"`
	Name string
}

func (*nilScopeRecord) ScopesHandler() func(*gorm.DB) *gorm.DB {
	return nil
}

type customTableScopeRecord struct {
	ID   uint `gorm:"primaryKey"`
	Name string
}

func (*customTableScopeRecord) ScopesHandler() func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		return db.Table("custom_scoped_records")
	}
}

// TestApplyPaginateBoundaries 验证 applyPaginate 与原 paginate 边界语义完全一致并直接写入 Offset/Limit。
func TestApplyPaginateBoundaries(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&scopedLoadRecord{}))
	for i := 1; i <= 15; i++ {
		require.NoError(t, db.Create(&scopedLoadRecord{ID: uint(i), AccountID: "a", Name: "n"}).Error)
	}

	var pageZero []scopedLoadRecord
	require.NoError(t, applyPaginate(db.Model(&scopedLoadRecord{}), 0, 0).Order("id ASC").Find(&pageZero).Error)
	require.Len(t, pageZero, 10, "size<=0 应沿用默认页大小 10")
	require.Equal(t, uint(1), pageZero[0].ID)

	var negativePage []scopedLoadRecord
	require.NoError(t, applyPaginate(db.Model(&scopedLoadRecord{}), -3, -5).Order("id ASC").Find(&negativePage).Error)
	require.Len(t, negativePage, 10, "负页码与负页大小应回退到第 1 页与默认 10")
	require.Equal(t, uint(1), negativePage[0].ID)

	var pageTwo []scopedLoadRecord
	require.NoError(t, applyPaginate(db.Model(&scopedLoadRecord{}), 2, 5).Order("id ASC").Find(&pageTwo).Error)
	require.Len(t, pageTwo, 5)
	require.Equal(t, uint(6), pageTwo[0].ID)
	require.Equal(t, uint(10), pageTwo[4].ID)

	// 验证 size > DefaultMaxPageSize(5000) 被上限截断为 5000
	require.Equal(t, 5000, types.DefaultMaxPageSize)
	drySQL := db.Session(&gorm.Session{DryRun: true})
	stmt := applyPaginate(drySQL.Model(&scopedLoadRecord{}), 1, 9999).Find(&pageZero).Statement
	require.Contains(t, strings.ToUpper(stmt.SQL.String()), "LIMIT 5000")
}

type sqlQueryLoadRecord struct {
	ID        uint `gorm:"primaryKey"`
	AccountID string
	Name      string
}

func (*sqlQueryLoadRecord) SearchSQL() string {
	return "SELECT id, account_id, name FROM scoped_load_records"
}

// TestLoadMarksTruncationAndResetsOnReuse 验证在标准/IScopes/IDBSQL路径下超出 DefaultMaxPageSize 的真实截断标记与复用清零。
func TestLoadMarksTruncationAndResetsOnReuse(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&scopedLoadRecord{}, &filteredScopeRecord{}))

	const totalRows = types.DefaultMaxPageSize + 1
	records := make([]scopedLoadRecord, totalRows)
	scopedRecords := make([]filteredScopeRecord, totalRows)
	for i := 0; i < totalRows; i++ {
		records[i] = scopedLoadRecord{ID: uint(i + 1), AccountID: "a", Name: "n"}
		scopedRecords[i] = filteredScopeRecord{ID: uint(i + 1), AccountID: "account-a", Name: "n"}
	}
	require.NoError(t, db.CreateInBatches(records, 500).Error)
	require.NoError(t, db.CreateInBatches(scopedRecords, 500).Error)

	// 1. 非 IScopes + Count：请求 5001 命中 5001 条 -> Truncated=true 且返回 5000 条
	q := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &scopedLoadRecord{}}
	var got []*scopedLoadRecord
	require.NoError(t, load(db, q, &got))
	require.Len(t, got, types.DefaultMaxPageSize)
	require.EqualValues(t, totalRows, q.Total)
	require.True(t, q.Truncated)
	require.Contains(t, q.TruncatedMessage, "5000")

	// 复用同一个 SearchItem 进行非截断小页查询时必须清零 Truncated
	q.Size = 10
	got = nil
	require.NoError(t, load(db, q, &got))
	require.Len(t, got, 10)
	require.False(t, q.Truncated)
	require.Empty(t, q.TruncatedMessage)

	// 2. 非 IScopes + SkipCount：满限 5000 行时 Truncated=true；少于 5000 行时不误报
	qSkipFull := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &scopedLoadRecord{}, SkipCount: true}
	var gotSkip []*scopedLoadRecord
	require.NoError(t, load(db, qSkipFull, &gotSkip))
	require.Len(t, gotSkip, types.DefaultMaxPageSize)
	require.True(t, qSkipFull.Truncated)

	qSkipSmall := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &scopedLoadRecord{}, SkipCount: true}
	qSkipSmall.AddWhereNS("ID", "<=", 15)
	var gotSmall []*scopedLoadRecord
	require.NoError(t, load(db, qSkipSmall, &gotSmall))
	require.Len(t, gotSmall, 15)
	require.False(t, qSkipSmall.Truncated)

	// 3. IScopes + Count & SkipCount
	qScoped := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &filteredScopeRecord{}}
	var gotScoped []*filteredScopeRecord
	require.NoError(t, load(db, qScoped, &gotScoped))
	require.Len(t, gotScoped, types.DefaultMaxPageSize)
	require.EqualValues(t, totalRows, qScoped.Total)
	require.True(t, qScoped.Truncated)

	qScopedSkip := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &filteredScopeRecord{}, SkipCount: true}
	var gotScopedSkip []*filteredScopeRecord
	require.NoError(t, load(db, qScopedSkip, &gotScopedSkip))
	require.Len(t, gotScopedSkip, types.DefaultMaxPageSize)
	require.True(t, qScopedSkip.Truncated)

	// 4. IDBSQL (sqlload)
	qSQL := &types.SearchItem{Page: 1, Size: types.DefaultMaxPageSize + 1, Model: &sqlQueryLoadRecord{}}
	var gotSQL []*sqlQueryLoadRecord
	require.NoError(t, load(db, qSQL, &gotSQL))
	require.Len(t, gotSQL, types.DefaultMaxPageSize)
	require.EqualValues(t, totalRows, qSQL.Total)
	require.True(t, qSQL.Truncated)
}

// TestLoadScopedAndUnscopedEmptyWhereOrder 验证空 WhereList 不生成空 WHERE 且带 Scopes 的 Count/Find 相互隔离。
func TestLoadScopedAndUnscopedEmptyWhereOrder(t *testing.T) {
	var statements bytes.Buffer
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.New(
		log.New(&statements, "", 0),
		logger.Config{SlowThreshold: time.Second, LogLevel: logger.Info},
	)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&scopedLoadRecord{}, &filteredScopeRecord{}))
	require.NoError(t, db.Create(&scopedLoadRecord{ID: 1, AccountID: "a", Name: "beta"}).Error)
	require.NoError(t, db.Create(&scopedLoadRecord{ID: 2, AccountID: "a", Name: "alpha"}).Error)
	require.NoError(t, db.Create(&filteredScopeRecord{ID: 1, AccountID: "account-a", Name: "one"}).Error)
	require.NoError(t, db.Create(&filteredScopeRecord{ID: 2, AccountID: "account-b", Name: "two"}).Error)
	require.NoError(t, db.Create(&filteredScopeRecord{ID: 3, AccountID: "account-a", Name: "three"}).Error)

	// 1. IScopes + SkipCount + 空 WhereList + 显式排序
	statements.Reset()
	q1 := &types.SearchItem{Page: 1, Size: 10, Model: &scopedLoadRecord{}, SkipCount: true}
	q1.AddSortN("Name", false)
	var r1 []*scopedLoadRecord
	require.NoError(t, load(db, q1, &r1))
	require.Len(t, r1, 2)
	require.Equal(t, "alpha", r1[0].Name)
	sql1 := strings.ToUpper(statements.String())
	require.NotContains(t, sql1, " WHERE ")
	require.Contains(t, sql1, "ORDER BY")

	// 2. IScopes（返回带 Where 的 clone==0 DB）+ Count + Find 协同工作
	statements.Reset()
	q2 := &types.SearchItem{Page: 1, Size: 1, Model: &filteredScopeRecord{}, SkipCount: false}
	var r2 []*filteredScopeRecord
	require.NoError(t, load(db, q2, &r2))
	require.EqualValues(t, 2, q2.Total)
	require.Len(t, r2, 1)
	require.Equal(t, "account-a", r2[0].AccountID)
	require.Equal(t, uint(3), r2[0].ID, "默认排序 id DESC 应返回 account-a 最新一条")

	// 3. 非 IScopes + 空 WhereList
	statements.Reset()
	q3 := &types.SearchItem{Page: 1, Size: 10, Model: &changingHashRecord{}, SkipCount: true}
	require.NoError(t, db.AutoMigrate(&changingHashRecord{}))
	require.NoError(t, db.Create(&changingHashRecord{ID: 1, Name: "u1", Hashcode: "h1"}).Error)
	statements.Reset()
	var r3 []*changingHashRecord
	require.NoError(t, load(db, q3, &r3))
	require.Len(t, r3, 1)
	require.NotContains(t, strings.ToUpper(statements.String()), " WHERE ")
}

// TestDataScopesNilAndTableFallback 验证 createData/updateData/deleteData 内联 ScopesHandler 支持 nil 回退与自定义表作用域。
func TestDataScopesNilAndTableFallback(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&nilScopeRecord{}))
	require.NoError(t, db.Table("custom_scoped_records").AutoMigrate(&customTableScopeRecord{}))

	nilRec := &nilScopeRecord{ID: 1, Name: "init"}
	require.NoError(t, createData(db, nilRec))
	nilRec.Name = "updated"
	require.NoError(t, updateData(db, nilRec))
	var gotNil nilScopeRecord
	require.NoError(t, db.First(&gotNil, 1).Error)
	require.Equal(t, "updated", gotNil.Name)
	require.NoError(t, deleteData(db, nilRec))
	require.ErrorIs(t, db.First(&gotNil, 1).Error, gorm.ErrRecordNotFound)

	scopedRec := &customTableScopeRecord{ID: 10, Name: "scoped-init"}
	require.NoError(t, createData(db, scopedRec))
	scopedRec.Name = "scoped-updated"
	require.NoError(t, updateData(db, scopedRec))
	var gotScoped customTableScopeRecord
	require.NoError(t, db.Table("custom_scoped_records").First(&gotScoped, 10).Error)
	require.Equal(t, "scoped-updated", gotScoped.Name)
	require.NoError(t, deleteData(db, scopedRec))
	require.ErrorIs(t, db.Table("custom_scoped_records").First(&gotScoped, 10).Error, gorm.ErrRecordNotFound)
}
