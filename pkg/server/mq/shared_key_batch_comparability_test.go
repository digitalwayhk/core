// 本文件保护原公开选项的可比较属性，不以更新API基线掩盖结构体兼容破坏。
package mq

import (
	"github.com/stretchr/testify/require"
	"reflect"
	"testing"
)

// TestSharedKeyBatchPreservesOptionsComparability 验证原组批量交付对应的成功、失败或兼容边界。
func TestSharedKeyBatchPreservesOptionsComparability(t *testing.T) {
	require.True(t, reflect.TypeOf(ReliableSubscribeOptions{}).Comparable())
}
