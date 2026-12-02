package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// TestSymbolConstants_Values 验证常量值与预期字符串完全匹配。
func TestSymbolConstants_Values(t *testing.T) {
	assert.Equal(t, "isnull", SymbolIsNull)
	assert.Equal(t, "isnotnull", SymbolIsNotNull)
	assert.Equal(t, "like", SymbolLike)
	assert.Equal(t, "notlike", SymbolNotLike)
	assert.Equal(t, "left", SymbolLeft)
	assert.Equal(t, "right", SymbolRight)
	assert.Equal(t, "in", SymbolIn)
	assert.Equal(t, "notin", SymbolNotIn)
	assert.Equal(t, "between", SymbolBetween)
}

// TestSymbolMap_ContainsAllSymbols 验证 symbolMap 包含所有常量 key。
func TestSymbolMap_ContainsAllSymbols(t *testing.T) {
	symbols := []string{
		SymbolIsNull, SymbolIsNotNull,
		SymbolLike, SymbolNotLike,
		SymbolLeft, SymbolRight,
		SymbolIn, SymbolNotIn,
		SymbolBetween,
	}
	for _, sym := range symbols {
		_, ok := symbolMap[sym]
		assert.True(t, ok, "symbolMap missing key: %s", sym)
	}
}

// TestWhereItem_LikeSetsSymbol 验证 WhereItem.Like() 使用常量而非硬编码字符串。
func TestWhereItem_LikeSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.Like()
	assert.Equal(t, SymbolLike, w.Symbol)
}

// TestWhereItem_NotLikeSetsSymbol 验证 WhereItem.NotLike() 使用常量。
func TestWhereItem_NotLikeSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.NotLike()
	assert.Equal(t, SymbolNotLike, w.Symbol)
}

// TestWhereItem_InSetsSymbol 验证 WhereItem.In() 使用常量。
func TestWhereItem_InSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.In()
	assert.Equal(t, SymbolIn, w.Symbol)
}

// TestWhereItem_NotInSetsSymbol 验证 WhereItem.NotIn() 使用常量。
func TestWhereItem_NotInSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.NotIn()
	assert.Equal(t, SymbolNotIn, w.Symbol)
}

// TestWhereItem_BetweenSetsSymbol 验证 WhereItem.Between() 使用常量。
func TestWhereItem_BetweenSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.Between()
	assert.Equal(t, SymbolBetween, w.Symbol)
}

// TestWhereItem_IsNullSetsSymbol 验证 WhereItem.IsNull() 使用常量。
func TestWhereItem_IsNullSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.IsNull()
	assert.Equal(t, SymbolIsNull, w.Symbol)
}

// TestWhereItem_IsNotNullSetsSymbol 验证 WhereItem.IsNotNull() 使用常量。
func TestWhereItem_IsNotNullSetsSymbol(t *testing.T) {
	w := &WhereItem{}
	w.IsNotNull()
	assert.Equal(t, SymbolIsNotNull, w.Symbol)
}

type searchItemTestModel struct {
	UserID   uint   `gorm:"column:user_id"`
	Custom   string `gorm:"column:custom_col_name"`
	Created  int64
	Sequence uint64
}

func TestSearchItem_WhereOrderGroupAndColumnCache(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{SingularTable: true},
	})
	require.NoError(t, err)

	si := (&SearchItem{Model: &searchItemTestModel{}}).SetDB(db)
	si.AddWhereN("UserID", 42)
	si.AddWhereNS("Custom", SymbolIn, []string{"a", "b"})
	si.AddWhereNS("Sequence", SymbolBetween, []interface{}{1, 10})
	si.OrWhereN("Created", 99)
	si.AddSortN("Created", true)
	si.AddSortN("UserID", false)
	si.AddGroup("UserID", "Custom")

	assert.Equal(t, "`user_id`", si.GetColumnName("UserID"))
	assert.Equal(t, "`custom_col_name`", si.GetColumnName("Custom"))

	whereSQL, args := si.Where(db)
	assert.Equal(t, "`user_id` = ? AND `custom_col_name` IN ? AND `sequence` BETWEEN ? AND ? OR `created` = ?", whereSQL)
	assert.Equal(t, []interface{}{42, []string{"a", "b"}, 1, 10, 99}, args)
	assert.Equal(t, "`created` DESC,`user_id`", si.Order())
	assert.Equal(t, "`user_id`,`custom_col_name`", si.Group())

	// Cached column lookups in hot paths should avoid repeating GORM statement parses.
	allocs := testing.AllocsPerRun(50, func() {
		col := si.GetColumnName("Custom")
		if col != "`custom_col_name`" {
			t.Fatal(col)
		}
	})
	assert.Zero(t, allocs)
}
