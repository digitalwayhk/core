package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSearchItemValidateWhereRejectsInjectionPayloads(t *testing.T) {
	cases := []struct {
		name string
		item *SearchItem
	}{
		{
			name: "sql injection in symbol",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name", Symbol: "='1' OR 1=1 --", Value: "a"}}},
		},
		{
			name: "sql injection in relation",
			item: &SearchItem{WhereList: []*WhereItem{
				{Column: "name", Symbol: "=", Value: "a"},
				{Column: "code", Symbol: "=", Relation: "AND 1=1 UNION SELECT 1 --", Value: "b"},
			}},
		},
		{
			name: "sql injection in prefix",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name", Prefix: "(1=1) OR (", Suffix: ")", Value: "a"}}},
		},
		{
			name: "sql injection in suffix",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name", Suffix: ") OR 1=1 --", Value: "a"}}},
		},
		{
			name: "unbalanced opening parenthesis",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name", Prefix: "(", Value: "a"}}},
		},
		{
			name: "unbalanced closing parenthesis",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name", Suffix: ")", Value: "a"}}},
		},
		{
			name: "invalid column characters",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "name`; DROP TABLE users;--", Value: "a"}}},
		},
		{
			name: "between without two bounds",
			item: &SearchItem{WhereList: []*WhereItem{{Column: "id", Symbol: SymbolBetween, Value: []int{1}}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, tc.item.ValidateWhere())
			sql, args := tc.item.Where(nil)
			require.Equal(t, "1 = 0", sql)
			require.Empty(t, args)
		})
	}
}

func TestSearchItemWhereValidOperatorsAndTypedBetween(t *testing.T) {
	item := &SearchItem{
		WhereList: []*WhereItem{
			{Column: "tenant_id", Prefix: "(", Symbol: "=", Value: 1},
			{Column: "status", Relation: "or", Suffix: ")", Symbol: "<>", Value: "deleted"},
			{Column: "amount", Symbol: "between", Value: []int64{10, 20}},
			{Column: "notes", Symbol: SymbolIsNotNull},
		},
		SortList: []*SortItem{
			{Column: "created_at", IsDesc: true},
			{Column: "bad col; --", IsDesc: false},
		},
	}
	require.NoError(t, item.ValidateWhere())
	require.Error(t, item.ValidateSort())

	sql, args := item.Where(nil)
	require.Equal(t, "(tenant_id = ? OR status <> ?) AND amount BETWEEN ? AND ? AND notes IS NOT NULL", sql)
	require.Equal(t, []interface{}{1, "deleted", int64(10), int64(20)}, args)
	require.Equal(t, "created_at DESC", item.Order())

	item.AddGroup("tenant_id", "bad col;--", "status")
	require.Equal(t, "tenant_id,status", item.Group())

	ifaceBetween := &SearchItem{
		WhereList: []*WhereItem{
			{Column: "amount", Symbol: SymbolBetween, Value: []interface{}{int64(1), int64(2)}},
		},
	}
	require.NoError(t, ifaceBetween.ValidateWhere())
	bSQL, bArgs := ifaceBetween.Where(nil)
	require.Equal(t, "amount BETWEEN ? AND ?", bSQL)
	require.Equal(t, []interface{}{int64(1), int64(2)}, bArgs)
}
