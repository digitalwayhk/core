// 本文件验证 oltp 后台清理与统计路径不再触发同步强制 runtime.GC()。
package oltp

import (
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWave8H_OLTPCleanupAndStatsDoNotForceGC(t *testing.T) {
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)

	// 稳定 GC 基线。
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	// 首次建立基线，随后制造 >30% 堆增长再调用两次 performSmartGC。
	performSmartGC()
	spike := make([]byte, 16*1024*1024)
	spike[0] = 1
	performSmartGC()
	performSmartGC()
	runtime.KeepAlive(spike)

	var afterSmart runtime.MemStats
	runtime.ReadMemStats(&afterSmart)
	require.Equal(t, before.NumGC, afterSmart.NumGC, "performSmartGC 不得强制触发 runtime.GC()")

	var beforeStats runtime.MemStats
	runtime.ReadMemStats(&beforeStats)
	for range 3 {
		logCleanupStats()
	}
	var afterStats runtime.MemStats
	runtime.ReadMemStats(&afterStats)
	require.Equal(t, beforeStats.NumGC, afterStats.NumGC, "logCleanupStats 不得强制触发 runtime.GC()")
}
