package observability_test

import (
	"context"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type fakeProvider struct {
	name     string
	gauges   map[string]float64
	counters map[string]float64
}

func (p *fakeProvider) ComponentName() string { return p.name }
func (p *fakeProvider) RuntimeMetricSnapshot(context.Context) observability.RuntimeComponentSnapshot {
	return observability.RuntimeComponentSnapshot{
		Component: p.name,
		State:     "ok",
		Gauges:    p.gauges,
		Counters:  p.counters,
	}
}

func TestCollectorExportsWhitelistedProviderCounters(t *testing.T) {
	reg := prometheus.NewRegistry()
	p := &fakeProvider{name: "mq", counters: map[string]float64{"reclaimed_total": 3, "message_id_123": 9}}
	c := observability.NewComponentCollector("shop-order", []observability.RuntimeMetricProvider{p})
	require.NoError(t, reg.Register(c))

	mfs, err := reg.Gather()
	require.NoError(t, err)
	found := false
	for _, mf := range mfs {
		if mf.GetName() != "core_component_counter" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["name"] == "reclaimed_total" {
				found = true
				require.Equal(t, 3.0, metric.GetCounter().GetValue())
			}
			require.NotEqual(t, "message_id_123", labels["name"])
		}
	}
	require.True(t, found)
}

func TestCollectorExportsProviderGauges(t *testing.T) {
	reg := prometheus.NewRegistry()
	p := &fakeProvider{name: "pending", gauges: map[string]float64{"depth": 3, "evil_sql": 9}}
	c := observability.NewComponentCollector("shop-order", []observability.RuntimeMetricProvider{p})
	require.NoError(t, reg.Register(c))

	mfs, err := reg.Gather()
	require.NoError(t, err)
	var depth float64
	found := false
	for _, mf := range mfs {
		if mf.GetName() != "core_component_gauge" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["component"] == "pending" && labels["name"] == "depth" {
				found = true
				depth = m.GetGauge().GetValue()
			}
			require.NotEqual(t, "evil_sql", labels["name"])
		}
	}
	require.True(t, found)
	require.Equal(t, 3.0, depth)
}

// TestCollectorExportsAdmissionRejections 验证三类背压事实可观测，同时继续过滤高基数名称。
func TestCollectorExportsAdmissionRejections(t *testing.T) {
	expected := map[string]float64{
		"admission_rejected_concurrency_total": 2,
		"admission_rejected_pending_total":     3,
		"admission_rejected_disk_total":        4,
	}
	values := map[string]float64{"request_id_123": 99}
	for name, value := range expected {
		values[name] = value
	}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("shop-order", []observability.RuntimeMetricProvider{
		&fakeProvider{name: "write_path", gauges: values},
	})))
	families, err := registry.Gather()
	require.NoError(t, err)
	actual := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "core_component_gauge" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "name" {
					actual[label.GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
	}
	require.Equal(t, expected, actual)
}

func TestCollectorExportsReliableQueueAndClocks(t *testing.T) {
	gauges := map[string]float64{"prefetch_capacity": 8, "prefetched_messages": 3, "queued_work": 1}
	counters := map[string]float64{
		"reliable_new_read_total": 2, "reliable_reclaim_read_total": 3,
		"reliable_publish_to_read_seconds_total": 0.2, "reliable_schedule_wait_seconds_total": 0.1,
		"reliable_handler_seconds_total": 0.01, "reliable_pel_wait_seconds_total": 0.03,
		"reliable_pel_wait_samples_total": 2, "reliable_scheduled_total": 2, "reliable_handler_calls_total": 2,
	}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("service", []observability.RuntimeMetricProvider{
		&fakeProvider{name: "mq", gauges: gauges, counters: counters},
	})))
	families, err := registry.Gather()
	require.NoError(t, err)
	actualGauges, actualCounters := map[string]float64{}, map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "name" {
					if metric.Counter != nil {
						actualCounters[label.GetValue()] = metric.GetCounter().GetValue()
					} else if metric.Gauge != nil {
						actualGauges[label.GetValue()] = metric.GetGauge().GetValue()
					}
				}
			}
		}
	}
	require.Equal(t, gauges, actualGauges)
	require.Equal(t, counters, actualCounters)
}

// TestCollectorExportsCapacityRefreshReasons只导出固定9项容量诊断，不接纳动态Subject/用户/消息指标名。
func TestCollectorExportsCapacityRefreshReasons(t *testing.T) {
	expected := map[string]float64{
		"publish_rejected_reason_not_observed_total": 1, "publish_rejected_reason_stale_total": 2, "publish_rejected_reason_state_total": 3,
		"publish_rejected_reason_messages_missing_total": 4, "publish_rejected_reason_bytes_missing_total": 5, "publish_rejected_reason_hard_reached_total": 6,
		"capacity_refresh_attempt_total": 7, "capacity_refresh_success_total": 8, "capacity_refresh_fail_total": 9,
	}
	values := map[string]float64{"subject.dynamic-user-123": 99}
	for k, v := range expected {
		values[k] = v
	}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("service", []observability.RuntimeMetricProvider{&fakeProvider{name: "mq", counters: values}})))
	families, err := registry.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "core_component_counter" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				require.NotContains(t, l.GetValue(), "dynamic-user")
				if l.GetName() == "name" {
					got[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	require.Equal(t, expected, got)
}

// TestCollectorRejectsDynamicOwnershipNames只接收固定名称，不因补白名单允许按用户/消息扩展名称。
func TestCollectorRejectsDynamicOwnershipNames(t *testing.T) {
	provider := &fakeProvider{name: "ownership", gauges: map[string]float64{"ownership_active": 2, "ownership_directory_keys:user-A": 64, "ownership_user_123": 9}, counters: map[string]float64{"ownership_revoked_total": 3, "ownership_revoked_user_123_total": 9, "ownership_message_123_total": 9}}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("fixture", []observability.RuntimeMetricProvider{provider})))
	families, err := registry.Gather()
	require.NoError(t, err)
	seen := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "name" {
					if m.Gauge != nil {
						seen[label.GetValue()] = m.GetGauge().GetValue()
					} else {
						seen[label.GetValue()] = m.GetCounter().GetValue()
					}
				}
			}
		}
	}
	require.Equal(t, map[string]float64{"ownership_active": 2, "ownership_revoked_total": 3}, seen)
}

func TestCollectorExportsOwnedBackpressureMetrics(t *testing.T) {
	provider := &fakeProvider{
		name: "mq",
		gauges: map[string]float64{
			"owned_queued_messages":        42,
			"owned_queued_bytes":           65536,
			"owned_queued_messages:user-1": 99,
		},
		counters: map[string]float64{
			"owned_backpressure_pauses_total":        3,
			"owned_backpressure_pauses_user_1_total": 99,
		},
	}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("trades", []observability.RuntimeMetricProvider{provider})))
	families, err := registry.Gather()
	require.NoError(t, err)
	gotGauges := map[string]float64{}
	gotCounters := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "name" {
					if m.Gauge != nil {
						gotGauges[label.GetValue()] = m.GetGauge().GetValue()
					} else if m.Counter != nil {
						gotCounters[label.GetValue()] = m.GetCounter().GetValue()
					}
				}
			}
		}
	}
	require.Equal(t, map[string]float64{
		"owned_queued_messages": 42,
		"owned_queued_bytes":    65536,
	}, gotGauges)
	require.Equal(t, map[string]float64{
		"owned_backpressure_pauses_total": 3,
	}, gotCounters)
}

func TestCollectorExportsKafkaConsumerBackpressureMetrics(t *testing.T) {
	provider := &fakeProvider{
		name: "mq",
		gauges: map[string]float64{
			"prefetched_messages":        12,
			"queued_work":                12,
			"prefetch_capacity":          64,
			"consumer_queued_bytes":      16384,
			"blocked_keys":               1,
			"consumer_paused_partitions": 1,
			"consumer_queued_bytes:p0":   99,
		},
		counters: map[string]float64{
			"consumer_backpressure_pauses_total":        2,
			"consumer_partition_isolation_pauses_total": 1,
			"consumer_paused_partition_0_total":         99,
		},
	}
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(observability.NewComponentCollector("positions", []observability.RuntimeMetricProvider{provider})))
	families, err := registry.Gather()
	require.NoError(t, err)
	gotGauges := map[string]float64{}
	gotCounters := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "name" {
					if m.Gauge != nil {
						gotGauges[label.GetValue()] = m.GetGauge().GetValue()
					} else if m.Counter != nil {
						gotCounters[label.GetValue()] = m.GetCounter().GetValue()
					}
				}
			}
		}
	}
	require.Equal(t, map[string]float64{
		"prefetched_messages":        12,
		"queued_work":                12,
		"prefetch_capacity":          64,
		"consumer_queued_bytes":      16384,
		"blocked_keys":               1,
		"consumer_paused_partitions": 1,
	}, gotGauges)
	require.Equal(t, map[string]float64{
		"consumer_backpressure_pauses_total":        2,
		"consumer_partition_isolation_pauses_total": 1,
	}, gotCounters)
}
