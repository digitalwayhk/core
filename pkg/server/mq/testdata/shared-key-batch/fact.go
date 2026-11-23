// 本文件定义隔离测试的原事件幂等事实，不是Core默认业务模型。
package main

type fact struct {
	ID           string `gorm:"primaryKey;size:128"`
	OrderingKey  string `gorm:"size:64;uniqueIndex:key_seq"`
	Ordinal      int    `gorm:"uniqueIndex:key_seq"`
	Writes       int
	FirstRedisID string `gorm:"size:64"`
	Writer       string `gorm:"size:64"`
}

// TableName沿原测试应用持久表恢复，不新建第二份业务事实。
func (fact) TableName() string { return "shared_batch_probe_facts" }
