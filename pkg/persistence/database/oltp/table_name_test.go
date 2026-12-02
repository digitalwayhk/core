package oltp

import (
	"reflect"
	"testing"

	"gorm.io/gorm/schema"
)

type customTableNameRecord struct{}

func (*customTableNameRecord) TableName() string { return "custom_records" }

type defaultTableNameRecord struct{}

// TestModelTableNameHonorsGORMTableName 锁定自动建表、验证和缓存使用同一张真实表。
func TestModelTableNameHonorsGORMTableName(t *testing.T) {
	namer := schema.NamingStrategy{SingularTable: true}
	if got := modelTableName(namer, reflect.TypeOf(customTableNameRecord{})); got != "custom_records" {
		t.Fatalf("自定义 TableName 未生效: got=%q", got)
	}
	if got := modelTableName(namer, reflect.TypeOf(defaultTableNameRecord{})); got != "default_table_name_record" {
		t.Fatalf("默认命名不一致: got=%q", got)
	}
	// 验证不同 NamingStrategy 配置共享缓存键时不会互相污染。
	plural := schema.NamingStrategy{SingularTable: false, TablePrefix: "t_"}
	if got := modelTableName(plural, reflect.TypeOf(defaultTableNameRecord{})); got != "t_default_table_name_records" {
		t.Fatalf("带前缀命名不一致: got=%q", got)
	}
	// 验证指针/值 NamingStrategy 与重复调用稳定命中且零分配。
	var namerIface schema.Namer = &schema.NamingStrategy{SingularTable: true}
	modelType := reflect.TypeOf(defaultTableNameRecord{})
	if got := modelTableName(namerIface, modelType); got != "default_table_name_record" {
		t.Fatalf("缓存命名不一致: got=%q", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if got := modelTableName(namerIface, modelType); got != "default_table_name_record" {
			t.Fatalf("缓存命名不一致: got=%q", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("cached modelTableName allocs=%v, want 0", allocs)
	}
}
