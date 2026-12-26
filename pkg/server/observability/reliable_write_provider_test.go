// 本文件验证 ReliableWriteProvider 对 O(1) 失败处置状态指标的白名单导出与未采集语义。
package observability_test

import (
	"context"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// TestReliableWriteProviderExportsDispositionGauges 验证新增三项低基数处置计数经 Collector 精确导出，
// 且空 Snapshot 返回 not_collected、未登记的高基数名称仍被白名单过滤。
func TestReliableWriteProviderExportsDispositionGauges(t *testing.T) {
	nilProvider := observability.ReliableWriteProvider{}
	nilSnap := nilProvider.RuntimeMetricSnapshot(context.Background())
	require.Equal(t, "pending", nilSnap.Component)
	require.Equal(t, "not_collected", nilSnap.State)
	require.Empty(t, nilSnap.Gauges)

	provider := observability.ReliableWriteProvider{
		Snapshot: func() observability.ReliableWriteMetricsSnapshot {
			return observability.ReliableWriteMetricsSnapshot{
				Pending:              12,
				DiskBytes:            4096,
				SyncFail:             3,
				DispositionPaused:    2,
				DispositionUnknown:   5,
				DispositionHandedOff: 7,
			}
		},
	}
	registry := prometheus.NewRegistry()
	collector := observability.NewComponentCollector("users", []observability.RuntimeMetricProvider{
		provider,
		&fakeProvider{
			name: "pending",
			gauges: map[string]float64{
				"disposition_record_id_123": 42,
			},
		},
	})
	require.NoError(t, registry.Register(collector))

	families, err := registry.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "core_component_gauge" {
			continue
		}
		for _, metric := range family.GetMetric() {
			var name string
			for _, label := range metric.GetLabel() {
				if label.GetName() == "name" {
					name = label.GetValue()
				}
			}
			require.NotEqual(t, "disposition_record_id_123", name)
			got[name] = metric.GetGauge().GetValue()
		}
	}
	require.Equal(t, map[string]float64{
		"depth":                  12,
		"disk_bytes":             4096,
		"sync_fail":              3,
		"disposition_paused":     2,
		"disposition_unknown":    5,
		"disposition_handed_off": 7,
	}, got)
}
