package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMQConfigApplyDefaults_EmptyStruct 验证零值 MQConfig 补充后所有默认值正确。
func TestMQConfigApplyDefaults_EmptyStruct(t *testing.T) {
	var m MQConfig
	m.ApplyDefaults()

	assert.Equal(t, "off", m.Mode)
	assert.Equal(t, "redis-stream", m.Provider)
	assert.Equal(t, 3, m.Retry.RetryCount)
	assert.Equal(t, 100*time.Millisecond, m.Retry.InitialDelay)
	assert.Equal(t, 5*time.Second, m.Retry.MaxDelay)
	assert.Equal(t, "digitalway.core.deadletter", m.DeadLetter.Topic)
	assert.Equal(t, "digitalway-core", m.RedisStream.Prefix)
	assert.Equal(t, int32(16<<20), m.Kafka.FetchMaxBytes)
	assert.Equal(t, int32(1<<20), m.Kafka.FetchMaxPartitionBytes)
	assert.Equal(t, 500*time.Millisecond, m.Kafka.FetchMaxWait)
	assert.Equal(t, 0, m.Kafka.MaxConcurrentFetches)
	assert.Equal(t, 8192, m.Kafka.OwnedMaxBufferedMessages)
	assert.Equal(t, int64(64<<20), m.Kafka.OwnedMaxBufferedBytes)
	assert.Equal(t, "digitalway-core", m.NATSJetStream.StreamPrefix)
	assert.Equal(t, "core", m.NATSJetStream.DurablePrefix)
	assert.Equal(t, "dual-write", m.Switch.Strategy)
	assert.Equal(t, 30*time.Second, m.Switch.DualWriteDuration)
}

// TestMQConfigApplyDefaults_PreserveExistingValues 验证已设置的值不被覆盖。
func TestMQConfigApplyDefaults_PreserveExistingValues(t *testing.T) {
	m := MQConfig{Mode: "on", Provider: "nats-jetstream"}
	m.ApplyDefaults()

	assert.Equal(t, "on", m.Mode)
	assert.Equal(t, "nats-jetstream", m.Provider)
	// 未设置的字段应补默认值
	assert.Equal(t, 3, m.Retry.RetryCount)
}

// TestMQConfigApplyDefaults_OldJSON 模拟旧配置不含 MQ 字段时解析后补默认值不 panic。
func TestMQConfigApplyDefaults_OldJSON(t *testing.T) {
	oldJSON := `{}`
	var m MQConfig
	require.NoError(t, json.Unmarshal([]byte(oldJSON), &m))
	assert.NotPanics(t, func() { m.ApplyDefaults() })
	assert.Equal(t, "off", m.Mode)
	assert.Equal(t, "redis-stream", m.Provider)
}

// TestMQConfigValidate_ValidModes 合法 mode 不报错。
func TestMQConfigValidate_ValidModes(t *testing.T) {
	for _, mode := range []string{"off", "auto", "on"} {
		m := MQConfig{Mode: mode, Provider: "redis-stream"}
		if mode == "on" {
			m.Usage = []string{"event-stream"}
		}
		assert.NoError(t, m.Validate(), "mode=%s", mode)
	}
}

// TestMQConfigValidate_InvalidMode 非法 mode 返回 error。
func TestMQConfigValidate_InvalidMode(t *testing.T) {
	m := MQConfig{Mode: "enabled", Provider: "redis-stream"}
	assert.Error(t, m.Validate())
}

// TestMQConfigValidate_CustomProvider 自定义 provider 留给已注册 factory 解析。
func TestMQConfigValidate_CustomProvider(t *testing.T) {
	m := MQConfig{Mode: "auto", Provider: "pulsar"}
	assert.NoError(t, m.Validate())
}

// TestMQConfigValidate_NATSRequiresURL Mode=on + Provider=nats-jetstream 但无 URL 时报错。
func TestMQConfigValidate_NATSRequiresURL(t *testing.T) {
	m := MQConfig{Mode: "on", Provider: "nats-jetstream", Usage: []string{"event-stream"}}
	assert.Error(t, m.Validate())

	m.NATSJetStream.URL = "nats://127.0.0.1:4222"
	assert.NoError(t, m.Validate())
}

func TestMQConfigValidate_UnimplementedProviders(t *testing.T) {
	for _, provider := range []string{"kafka", "rabbitmq", "rocketmq"} {
		t.Run(provider, func(t *testing.T) {
			err := (&MQConfig{Mode: "auto", Provider: provider, Usage: []string{"event-stream"}}).Validate()
			assert.NoError(t, err, "provider 是否可构建应由已注册 factory 或 BuildManager 决定")
		})
	}
}

func TestMQConfigValidate_UnsupportedUsage(t *testing.T) {
	for _, usage := range []string{"unknown", "transport", "websocket", "delayed-task"} {
		t.Run(usage, func(t *testing.T) {
			err := (&MQConfig{Mode: "auto", Provider: "redis-stream", Usage: []string{usage}}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "mq.usage")
		})
	}
}

func TestMQConfigValidate_UnimplementedCapabilities(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*MQConfig)
		fieldPath string
	}{
		{name: "request reply", configure: func(m *MQConfig) { m.RequestReply.Enable = true }, fieldPath: "mq.requestReply.enable"},
		{name: "retry", configure: func(m *MQConfig) { m.Retry.Enable = true }, fieldPath: "mq.retry.enable"},
		{name: "dead letter", configure: func(m *MQConfig) { m.DeadLetter.Enable = true }, fieldPath: "mq.deadLetter.enable"},
		{name: "dynamic switch", configure: func(m *MQConfig) { m.Switch.AllowDynamicSwitch = true }, fieldPath: "mq.switch.allowDynamicSwitch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := MQConfig{Mode: "auto", Provider: "redis-stream", Usage: []string{"event-stream"}}
			tt.configure(&m)
			err := m.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.fieldPath)
			assert.Contains(t, err.Error(), "not implemented")
		})
	}
}

func TestMQConfigValidate_ModeOffAllowsLegacyFields(t *testing.T) {
	m := MQConfig{
		Mode:         "off",
		Provider:     "kafka",
		Usage:        []string{"transport", "websocket", "delayed-task"},
		RequestReply: MQRequestReplyConfig{Enable: true},
		Retry:        MQRetryConfig{Enable: true},
		DeadLetter:   MQDeadLetterConfig{Enable: true},
		Switch:       MQSwitchConfig{AllowDynamicSwitch: true, Strategy: "legacy"},
	}
	assert.NoError(t, m.Validate())
}

func TestMQConfigValidate_RejectedErrorsIncludeValue(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*MQConfig)
		want      string
	}{
		{name: "mode", configure: func(m *MQConfig) { m.Mode = "legacy" }, want: `"legacy"`},
		{name: "usage", configure: func(m *MQConfig) { m.Usage = []string{"transport"} }, want: `"transport"`},
		{name: "request reply", configure: func(m *MQConfig) { m.RequestReply.Enable = true }, want: "true"},
		{name: "retry", configure: func(m *MQConfig) { m.Retry.Enable = true }, want: "true"},
		{name: "dead letter", configure: func(m *MQConfig) { m.DeadLetter.Enable = true }, want: "true"},
		{name: "dynamic switch", configure: func(m *MQConfig) { m.Switch.AllowDynamicSwitch = true }, want: "true"},
		{name: "strategy", configure: func(m *MQConfig) { m.Switch.Strategy = "legacy" }, want: `"legacy"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg MQConfig
			cfg.ApplyDefaults()
			cfg.Mode = "auto"
			tt.configure(&cfg)
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestMQConfigApplyDefaults_ExplicitModes 验证只有显式配置才启用自动探测或强制连接。
func TestMQConfigApplyDefaults_ExplicitModes(t *testing.T) {
	for _, mode := range []string{"off", "auto", "on"} {
		cfg := MQConfig{Mode: mode}
		cfg.ApplyDefaults()
		require.Equal(t, mode, cfg.Mode)
		require.NoError(t, cfg.Validate())
	}
}

// TestMQConfigSwitchConfig_RollbackOnFailure_WhenDynamicSwitchEnabled
// 验证 AllowDynamicSwitch=true 时 RollbackOnFailure 默认为 true 指针。
func TestMQConfigSwitchConfig_RollbackOnFailure_WhenDynamicSwitchEnabled(t *testing.T) {
	m := MQConfig{
		Switch: MQSwitchConfig{AllowDynamicSwitch: true},
	}
	m.ApplyDefaults()
	require.NotNil(t, m.Switch.RollbackOnFailure)
	assert.True(t, *m.Switch.RollbackOnFailure)
}

// TestMQConfigSwitchConfig_RollbackOnFailure_WhenDynamicSwitchDisabled
// 验证 AllowDynamicSwitch=false 时 RollbackOnFailure 不被设置。
func TestMQConfigSwitchConfig_RollbackOnFailure_WhenDynamicSwitchDisabled(t *testing.T) {
	var m MQConfig
	m.ApplyDefaults()
	assert.Nil(t, m.Switch.RollbackOnFailure)
}

// TestMQConfigValidate_SwitchInvalidStrategy Switch.Strategy 非法时报错。
func TestMQConfigValidate_SwitchInvalidStrategy(t *testing.T) {
	m := MQConfig{
		Mode:     "auto",
		Provider: "redis-stream",
		Switch: MQSwitchConfig{
			Strategy: "bad-strategy",
		},
	}
	assert.Error(t, m.Validate())
}

// TestMQConfigValidate_SwitchValidStrategies 合法 strategy 不报错。
func TestMQConfigValidate_SwitchValidStrategies(t *testing.T) {
	for _, strategy := range []string{"drain", "dual-write", "maintenance"} {
		m := MQConfig{
			Mode:     "auto",
			Provider: "redis-stream",
			Switch: MQSwitchConfig{
				Strategy: strategy,
			},
		}
		assert.NoError(t, m.Validate(), "strategy=%s", strategy)
	}
}

func TestRedisStreamShardConfigValidationAndFingerprint(t *testing.T) {
	valid := MQConfig{
		Mode:     "on",
		Provider: "redis-stream",
		Usage:    []string{"event-stream"},
		RedisStream: RedisStreamMQConfig{
			ClientName:   "gateway-1",
			DefaultShard: "home",
			Shards: []RedisStreamShardConfig{
				{Name: "home", Addr: "127.0.0.1:6381"},
				{Name: "edge", Addr: "127.0.0.1:6382", Subjects: []string{"users.projection.updated"}, SubjectPrefixes: []string{"quotations."}},
			},
		},
	}
	valid.ApplyDefaults()
	require.NoError(t, valid.Validate())
	require.NotEmpty(t, valid.RedisStream.RoutingFingerprint())

	sameTopologyDifferentClient := valid.RedisStream
	sameTopologyDifferentClient.ClientName = "user-service-1"
	sameTopologyDifferentClient.CommandPoolSize = 32
	require.Equal(t, valid.RedisStream.RoutingFingerprint(), sameTopologyDifferentClient.RoutingFingerprint())

	differentSubject := valid.RedisStream
	differentSubject.Shards = append([]RedisStreamShardConfig(nil), valid.RedisStream.Shards...)
	differentSubject.Shards[1].Subjects = []string{"trades.order.updated"}
	require.NotEqual(t, valid.RedisStream.RoutingFingerprint(), differentSubject.RoutingFingerprint())

	cases := []struct {
		name string
		cfg  RedisStreamMQConfig
	}{
		{
			name: "whitespace client name",
			cfg:  RedisStreamMQConfig{ClientName: "bad name"},
		},
		{
			name: "duplicate shard name",
			cfg: RedisStreamMQConfig{
				DefaultShard: "home",
				Shards:       []RedisStreamShardConfig{{Name: "home", Addr: "a:1"}, {Name: "home", Addr: "b:1"}},
			},
		},
		{
			name: "missing addr",
			cfg: RedisStreamMQConfig{
				DefaultShard: "home",
				Shards:       []RedisStreamShardConfig{{Name: "home"}},
			},
		},
		{
			name: "negative db",
			cfg: RedisStreamMQConfig{
				DefaultShard: "home",
				Shards:       []RedisStreamShardConfig{{Name: "home", Addr: "a:1", DB: -1}},
			},
		},
		{
			name: "duplicate subject",
			cfg: RedisStreamMQConfig{
				DefaultShard: "home",
				Shards: []RedisStreamShardConfig{
					{Name: "home", Addr: "a:1", Subjects: []string{"s1"}},
					{Name: "edge", Addr: "b:1", Subjects: []string{"s1"}},
				},
			},
		},
		{
			name: "duplicate prefix",
			cfg: RedisStreamMQConfig{
				DefaultShard: "home",
				Shards: []RedisStreamShardConfig{
					{Name: "home", Addr: "a:1", SubjectPrefixes: []string{"quotations."}},
					{Name: "edge", Addr: "b:1", SubjectPrefixes: []string{"quotations."}},
				},
			},
		},
		{
			name: "missing defaultShard for multi shard",
			cfg: RedisStreamMQConfig{
				Shards: []RedisStreamShardConfig{{Name: "home", Addr: "a:1"}, {Name: "edge", Addr: "b:1"}},
			},
		},
		{
			name: "unknown defaultShard",
			cfg: RedisStreamMQConfig{
				DefaultShard: "missing",
				Shards:       []RedisStreamShardConfig{{Name: "home", Addr: "a:1"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, tc.cfg.Validate())
		})
	}
}

func TestRedisStreamMQConfigResolveHomeShardConfig(t *testing.T) {
	t.Run("unsharded returns normalized top-level config", func(t *testing.T) {
		cfg := RedisStreamMQConfig{
			Addr:       " 127.0.0.1:6379 ",
			DB:         2,
			ClientName: " user ",
		}
		got, err := cfg.ResolveHomeShardConfig()
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:6379", got.Addr)
		require.Equal(t, 2, got.DB)
		require.Equal(t, "digitalway-core", got.Prefix)
		require.Equal(t, "user", got.ClientName)
		require.Nil(t, got.Shards)
	})

	t.Run("multi-shard resolves home shard even with empty top-level addr", func(t *testing.T) {
		cfg := RedisStreamMQConfig{
			Prefix:       " bitzoom:full-e4:event ",
			ClientName:   "gateway",
			DefaultShard: "home",
			Shards: []RedisStreamShardConfig{
				{Name: "edge", Addr: "127.0.0.1:6382", Subjects: []string{"users.projection.updated"}},
				{Name: "home", Addr: " 127.0.0.1:6381 ", DB: 3, Prefix: " custom:home ", ClientName: "gateway-home", CommandPoolSize: 32},
			},
		}
		got, err := cfg.ResolveHomeShardConfig()
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:6381", got.Addr)
		require.Equal(t, 3, got.DB)
		require.Equal(t, "custom:home", got.Prefix)
		require.Equal(t, "gateway-home/home", got.ClientName)
		require.Equal(t, 32, got.CommandPoolSize)
		require.Nil(t, got.Shards)
	})

	t.Run("multi-shard falls back to top-level prefix and clientName", func(t *testing.T) {
		cfg := RedisStreamMQConfig{
			Prefix:               "app:event",
			ClientName:           "position",
			CommandPoolSize:      64,
			BlockingReadPoolSize: 24,
			DefaultShard:         "home",
			Shards: []RedisStreamShardConfig{
				{Name: "home", Addr: "127.0.0.1:6381"},
				{Name: "flow", Addr: "127.0.0.1:6383", Subjects: []string{"trades.order.updated"}},
			},
		}
		got, err := cfg.ResolveHomeShardConfig()
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:6381", got.Addr)
		require.Equal(t, 0, got.DB)
		require.Equal(t, "app:event", got.Prefix)
		require.Equal(t, "position/home", got.ClientName)
		require.Equal(t, 64, got.CommandPoolSize)
		require.Equal(t, 24, got.BlockingReadPoolSize)
	})

	t.Run("single shard defaults defaultShard", func(t *testing.T) {
		cfg := RedisStreamMQConfig{
			Shards: []RedisStreamShardConfig{{Name: "solo", Addr: "127.0.0.1:6381"}},
		}
		got, err := cfg.ResolveHomeShardConfig()
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:6381", got.Addr)
		require.Equal(t, "digitalway-core", got.Prefix)
		require.Equal(t, "", got.ClientName)
	})

	t.Run("invalid config returns error", func(t *testing.T) {
		cfg := RedisStreamMQConfig{
			DefaultShard: "missing",
			Shards:       []RedisStreamShardConfig{{Name: "home", Addr: "127.0.0.1:6381"}},
		}
		_, err := cfg.ResolveHomeShardConfig()
		require.Error(t, err)
	})
}

func TestMQConfigValidate_KafkaOwnedBackpressure(t *testing.T) {
	t.Run("negative ownedMaxBufferedMessages rejected for kafka", func(t *testing.T) {
		var m MQConfig
		m.ApplyDefaults()
		m.Mode = "on"
		m.Provider = "kafka"
		m.Usage = []string{"event-stream"}
		m.Kafka.Brokers = []string{"127.0.0.1:9092"}
		m.Kafka.OwnedMaxBufferedMessages = -1
		err := m.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ownedMaxBufferedMessages")
	})

	t.Run("negative ownedMaxBufferedBytes rejected for redpanda", func(t *testing.T) {
		var m MQConfig
		m.ApplyDefaults()
		m.Mode = "auto"
		m.Provider = "redpanda"
		m.Usage = []string{"event-stream"}
		m.Kafka.Brokers = []string{"127.0.0.1:9092"}
		m.Kafka.OwnedMaxBufferedBytes = -10
		err := m.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ownedMaxBufferedBytes")
	})

	t.Run("negative fetch bounds rejected for kafka and redpanda", func(t *testing.T) {
		cases := []struct {
			name     string
			provider string
			mutate   func(*MQConfig)
			want     string
		}{
			{
				name:     "fetchMaxBytes",
				provider: "kafka",
				mutate:   func(m *MQConfig) { m.Kafka.FetchMaxBytes = -1 },
				want:     "fetchMaxBytes",
			},
			{
				name:     "fetchMaxPartitionBytes",
				provider: "redpanda",
				mutate:   func(m *MQConfig) { m.Kafka.FetchMaxPartitionBytes = -1 },
				want:     "fetchMaxPartitionBytes",
			},
			{
				name:     "fetchMaxWait negative",
				provider: "kafka",
				mutate:   func(m *MQConfig) { m.Kafka.FetchMaxWait = -1 * time.Millisecond },
				want:     "fetchMaxWait",
			},
			{
				name:     "fetchMaxWait below 10ms",
				provider: "redpanda",
				mutate:   func(m *MQConfig) { m.Kafka.FetchMaxWait = 5 * time.Millisecond },
				want:     "fetchMaxWait",
			},
			{
				name:     "fetchMaxWait exceeds int32 ms",
				provider: "kafka",
				mutate:   func(m *MQConfig) { m.Kafka.FetchMaxWait = time.Duration(int64(1<<31)) * time.Millisecond },
				want:     "fetchMaxWait",
			},
			{
				name:     "maxConcurrentFetches",
				provider: "kafka",
				mutate:   func(m *MQConfig) { m.Kafka.MaxConcurrentFetches = -1 },
				want:     "maxConcurrentFetches",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var m MQConfig
				m.ApplyDefaults()
				m.Mode = "on"
				m.Provider = tc.provider
				m.Usage = []string{"event-stream"}
				m.Kafka.Brokers = []string{"127.0.0.1:9092"}
				tc.mutate(&m)
				err := m.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})

	t.Run("valid fetch bounds accepted for kafka and redpanda", func(t *testing.T) {
		cases := []struct {
			name                 string
			provider             string
			fetchMaxWait         time.Duration
			maxConcurrentFetches int
		}{
			{
				name:                 "default auto concurrency and 500ms wait",
				provider:             "kafka",
				fetchMaxWait:         500 * time.Millisecond,
				maxConcurrentFetches: 0,
			},
			{
				name:                 "minimum 10ms wait and explicit cap 3",
				provider:             "redpanda",
				fetchMaxWait:         10 * time.Millisecond,
				maxConcurrentFetches: 3,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var m MQConfig
				m.ApplyDefaults()
				m.Mode = "on"
				m.Provider = tc.provider
				m.Usage = []string{"event-stream"}
				m.Kafka.Brokers = []string{"127.0.0.1:9092"}
				m.Kafka.FetchMaxWait = tc.fetchMaxWait
				m.Kafka.MaxConcurrentFetches = tc.maxConcurrentFetches
				require.NoError(t, m.Validate())
			})
		}
	})
}
