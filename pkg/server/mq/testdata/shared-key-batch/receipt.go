// 本文件定义与原事实同事务保存的测试回执，不引入框架业务表。
package main

type receipt struct {
	ID     string `gorm:"primaryKey;size:128"`
	Writes int
}

// TableName沿原测试应用持久表恢复，不新建第二份业务事实。
func (receipt) TableName() string { return "shared_batch_probe_receipts" }
