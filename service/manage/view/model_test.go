// 本文件验证 Manage View 查询元数据到持久化 SearchItem 的类型转换。
package view

import (
	"reflect"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestSearchItemToSearchItemConvertsJSONNumberToDecimal(t *testing.T) {
	search := (&SearchItem{
		View: &ViewModel{Fields: []*FieldModel{{
			Field:     "price",
			PropField: "Price",
			Type:      "decimal",
			FieldType: reflect.TypeOf(decimal.Decimal{}),
		}}},
		WhereList: []*SearchWhere{{
			Name:   "price",
			Symbol: ">",
			Value:  float64(15),
		}},
	}).ToSearchItem()

	require.Len(t, search.WhereList, 1)
	where := search.WhereList[0]
	require.Equal(t, "Price", where.Column)
	require.Equal(t, ">", where.Symbol)
	value, ok := where.Value.(decimal.Decimal)
	require.True(t, ok)
	require.True(t, value.Equal(decimal.NewFromInt(15)))
}

func TestSearchItemToSearchItemPreservesTimeAndCollectionFilters(t *testing.T) {
	stamp := time.Date(2026, time.November, 25, 7, 2, 3, 456789000, time.UTC)
	ids := []interface{}{"9007199254740993", "9007199254740994"}
	search := (&SearchItem{
		View: &ViewModel{Fields: []*FieldModel{
			{Field: "eventWhen", PropField: "OccurredAt", Type: "datetime", FieldType: reflect.TypeOf(stamp), DataTimeType: DataTimeTypeModel{IsDate: true}},
			{Field: "ref", PropField: "ReferenceID", Type: "uint", FieldType: reflect.TypeFor[uint]()},
		}},
		WhereList: []*SearchWhere{
			{Name: "eventWhen", Symbol: ">=", Value: stamp},
			{Name: "eventWhen", Symbol: "<=", Value: "2026-11-25 07:02:03.456789"},
			{Name: "ref", Symbol: "in", Value: ids},
		},
	}).ToSearchItem()

	require.Equal(t, "OccurredAt", search.WhereList[0].Column)
	require.Equal(t, stamp, search.WhereList[0].Value)
	require.Equal(t, "OccurredAt", search.WhereList[1].Column)
	require.Equal(t, stamp, search.WhereList[1].Value)
	require.Equal(t, "ReferenceID", search.WhereList[2].Column)
	require.Equal(t, ids, search.WhereList[2].Value)
}
