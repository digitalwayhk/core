package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// MQConfig 消息队列配置。默认 Mode=off 不初始化，显式 Mode=auto 自动检测，Mode=on 强制启用。
type MQConfig struct {
	Mode          string                `json:",optional"` // off | auto | on
	Provider      string                `json:",optional"` // redis-stream | nats-jetstream | kafka | rabbitmq | rocketmq
	Usage         []string              `json:",optional"` // event-stream | transport | websocket | delayed-task
	RequestReply  MQRequestReplyConfig  `json:",optional"`
	Retry         MQRetryConfig         `json:",optional"`
	DeadLetter    MQDeadLetterConfig    `json:",optional"`
	Switch        MQSwitchConfig        `json:",optional"`
	RedisStream   RedisStreamMQConfig   `json:",optional"`
	NATSJetStream NATSJetStreamMQConfig `json:",optional"`
	Kafka         KafkaMQConfig         `json:",optional"`
	RabbitMQ      RabbitMQConfig        `json:",optional"`
	RocketMQ      RocketMQConfig        `json:",optional"`
}

// MQRequestReplyConfig MQ 同步 request/reply 配置。
type MQRequestReplyConfig struct {
	Enable  bool          `json:",optional"`
	Timeout time.Duration `json:",optional"`
}

// MQRetryConfig MQ 消息重试配置。
type MQRetryConfig struct {
	Enable       bool          `json:",optional"`
	RetryCount   int           `json:",optional"`
	InitialDelay time.Duration `json:",optional"`
	MaxDelay     time.Duration `json:",optional"`
}

// MQDeadLetterConfig 死信队列配置。
type MQDeadLetterConfig struct {
	Enable bool   `json:",optional"`
	Topic  string `json:",optional"`
}

// MQSwitchConfig MQ 动态切换配置。
type MQSwitchConfig struct {
	AllowDynamicSwitch bool          `json:",optional"`
	Strategy           string        `json:",optional"` // drain | dual-write | maintenance
	TargetProvider     string        `json:",optional"`
	DualWriteDuration  time.Duration `json:",optional"`
	// RollbackOnFailure 开启动态切换时默认 true。使用指针以区分"未设置"和"显式 false"。
	RollbackOnFailure *bool `json:",optional"`
}

const (
	DefaultRedisStreamCommandPoolSize      = 8
	DefaultRedisStreamBlockingReadPoolSize = 16
)

// RedisStreamShardConfig 描述单个 Redis Streams 物理分片及其匹配的主题规则。
type RedisStreamShardConfig struct {
	Name                 string   `json:",optional"`
	Addr                 string   `json:",optional"`
	DB                   int      `json:",optional"`
	Prefix               string   `json:",optional"`
	CommandPoolSize      int      `json:",optional"`
	BlockingReadPoolSize int      `json:",optional"`
	ClientName           string   `json:",optional"`
	Subjects             []string `json:",optional"`
	SubjectPrefixes      []string `json:",optional"`
}

// RedisStreamMQConfig Redis Streams 连接配置。
type RedisStreamMQConfig struct {
	Addr                 string                   `json:",optional"`
	DB                   int                      `json:",optional"`
	Prefix               string                   `json:",optional"`
	CommandPoolSize      int                      `json:",optional"`
	BlockingReadPoolSize int                      `json:",optional"`
	ClientName           string                   `json:",optional"`
	DefaultShard         string                   `json:",optional"`
	Shards               []RedisStreamShardConfig `json:",optional"`
}

// Validate 校验显式池预算、客户端标识与多分片路由配置；零值由构造器默认化，拒绝客户端不能表达的范围。
func (r RedisStreamMQConfig) Validate() error {
	for name, value := range map[string]int{"commandPoolSize": r.CommandPoolSize, "blockingReadPoolSize": r.BlockingReadPoolSize} {
		if value < 0 || int64(value) > int64(1<<31-1) {
			return fmt.Errorf("mq.redisStream.%s must be 0 or a positive int32", name)
		}
	}
	if strings.ContainsAny(strings.TrimSpace(r.ClientName), " \t\r\n") {
		return fmt.Errorf("mq.redisStream.clientName must not contain whitespace")
	}
	if len(r.Shards) == 0 {
		return nil
	}
	shardNames := make(map[string]struct{}, len(r.Shards))
	subjects := make(map[string]string)
	prefixes := make(map[string]string)
	for i, shard := range r.Shards {
		name := strings.TrimSpace(shard.Name)
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			return fmt.Errorf("mq.redisStream.shards[%d].name must be non-empty without whitespace", i)
		}
		if _, dup := shardNames[name]; dup {
			return fmt.Errorf("mq.redisStream.shards[%d].name %q is duplicated", i, name)
		}
		shardNames[name] = struct{}{}
		if strings.TrimSpace(shard.Addr) == "" {
			return fmt.Errorf("mq.redisStream.shards[%d].addr is required", i)
		}
		if shard.DB < 0 {
			return fmt.Errorf("mq.redisStream.shards[%d].db must be >= 0", i)
		}
		for poolName, value := range map[string]int{"commandPoolSize": shard.CommandPoolSize, "blockingReadPoolSize": shard.BlockingReadPoolSize} {
			if value < 0 || int64(value) > int64(1<<31-1) {
				return fmt.Errorf("mq.redisStream.shards[%d].%s must be 0 or a positive int32", i, poolName)
			}
		}
		if strings.ContainsAny(strings.TrimSpace(shard.ClientName), " \t\r\n") {
			return fmt.Errorf("mq.redisStream.shards[%d].clientName must not contain whitespace", i)
		}
		for _, subject := range shard.Subjects {
			s := strings.TrimSpace(subject)
			if s == "" {
				return fmt.Errorf("mq.redisStream.shards[%d].subjects must not contain empty subject", i)
			}
			if prev, dup := subjects[s]; dup {
				return fmt.Errorf("mq.redisStream subject %q assigned to both %q and %q", s, prev, name)
			}
			subjects[s] = name
		}
		for _, pfx := range shard.SubjectPrefixes {
			p := strings.TrimSpace(pfx)
			if p == "" {
				return fmt.Errorf("mq.redisStream.shards[%d].subjectPrefixes must not contain empty prefix", i)
			}
			if prev, dup := prefixes[p]; dup {
				return fmt.Errorf("mq.redisStream subjectPrefix %q assigned to both %q and %q", p, prev, name)
			}
			prefixes[p] = name
		}
	}
	defaultShard := r.ResolveDefaultShard()
	if defaultShard == "" {
		return fmt.Errorf("mq.redisStream.defaultShard is required when multiple shards are configured")
	}
	if _, ok := shardNames[defaultShard]; !ok {
		return fmt.Errorf("mq.redisStream.defaultShard %q not found in shards", defaultShard)
	}
	return nil
}

// ResolveDefaultShard 返回主分片（home shard）名称；单分片未显式指定时默认取该分片。
func (r RedisStreamMQConfig) ResolveDefaultShard() string {
	if def := strings.TrimSpace(r.DefaultShard); def != "" {
		return def
	}
	if len(r.Shards) == 1 {
		return strings.TrimSpace(r.Shards[0].Name)
	}
	return ""
}

// ResolveHomeShardConfig 解析用于单端辅助连接（如控制面内部通知）的主分片配置；
// 未启用多主分片时返回规范化后的顶层 RedisStreamMQConfig。
func (r RedisStreamMQConfig) ResolveHomeShardConfig() (RedisStreamMQConfig, error) {
	if err := r.Validate(); err != nil {
		return RedisStreamMQConfig{}, err
	}
	basePrefix := strings.TrimSpace(r.Prefix)
	if basePrefix == "" {
		basePrefix = "digitalway-core"
	}
	if len(r.Shards) == 0 {
		out := r
		out.Addr = strings.TrimSpace(r.Addr)
		out.Prefix = basePrefix
		out.ClientName = strings.TrimSpace(r.ClientName)
		out.DefaultShard = ""
		out.Shards = nil
		return out, nil
	}
	homeName := r.ResolveDefaultShard()
	for _, s := range r.Shards {
		if strings.TrimSpace(s.Name) != homeName {
			continue
		}
		prefix := strings.TrimSpace(s.Prefix)
		if prefix == "" {
			prefix = basePrefix
		}
		cmdPool := s.CommandPoolSize
		if cmdPool == 0 {
			cmdPool = r.CommandPoolSize
		}
		blkPool := s.BlockingReadPoolSize
		if blkPool == 0 {
			blkPool = r.BlockingReadPoolSize
		}
		clientName := strings.TrimSpace(s.ClientName)
		if clientName == "" {
			clientName = strings.TrimSpace(r.ClientName)
		}
		if clientName != "" {
			clientName = clientName + "/" + homeName
		}
		return RedisStreamMQConfig{
			Addr:                 strings.TrimSpace(s.Addr),
			DB:                   s.DB,
			Prefix:               prefix,
			CommandPoolSize:      cmdPool,
			BlockingReadPoolSize: blkPool,
			ClientName:           clientName,
		}, nil
	}
	return RedisStreamMQConfig{}, fmt.Errorf("mq.redisStream.defaultShard %q not found in shards", homeName)
}

// RoutingFingerprint 计算规范化后的分片路由表 SHA256 指纹，用于跨进程一致性和 fail-closed 校验。
// 注意：ClientName 与池大小不改变数据路由拓扑，不计入指纹；Addr/DB/Prefix/Subjects/SubjectPrefixes/DefaultShard 计入指纹。
func (r RedisStreamMQConfig) RoutingFingerprint() string {
	type canonicalShard struct {
		Name            string   `json:"name"`
		Addr            string   `json:"addr"`
		DB              int      `json:"db"`
		Prefix          string   `json:"prefix"`
		Subjects        []string `json:"subjects"`
		SubjectPrefixes []string `json:"subjectPrefixes"`
	}
	type canonicalTable struct {
		DefaultShard string           `json:"defaultShard"`
		Shards       []canonicalShard `json:"shards"`
	}
	basePrefix := strings.TrimSpace(r.Prefix)
	if basePrefix == "" {
		basePrefix = "digitalway-core"
	}
	shards := make([]canonicalShard, 0, len(r.Shards))
	for _, shard := range r.Shards {
		prefix := strings.TrimSpace(shard.Prefix)
		if prefix == "" {
			prefix = basePrefix
		}
		subs := make([]string, 0, len(shard.Subjects))
		for _, s := range shard.Subjects {
			subs = append(subs, strings.TrimSpace(s))
		}
		sort.Strings(subs)
		pfxs := make([]string, 0, len(shard.SubjectPrefixes))
		for _, p := range shard.SubjectPrefixes {
			pfxs = append(pfxs, strings.TrimSpace(p))
		}
		sort.Strings(pfxs)
		shards = append(shards, canonicalShard{
			Name:            strings.TrimSpace(shard.Name),
			Addr:            strings.TrimSpace(shard.Addr),
			DB:              shard.DB,
			Prefix:          prefix,
			Subjects:        subs,
			SubjectPrefixes: pfxs,
		})
	}
	sort.Slice(shards, func(i, j int) bool { return shards[i].Name < shards[j].Name })
	raw, _ := json.Marshal(canonicalTable{
		DefaultShard: r.ResolveDefaultShard(),
		Shards:       shards,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// NATSJetStreamMQConfig NATS JetStream 连接配置。
type NATSJetStreamMQConfig struct {
	URL           string `json:",optional"`
	StreamPrefix  string `json:",optional"`
	DurablePrefix string `json:",optional"`
}

// KafkaMQConfig Kafka / Redpanda 连接配置。
type KafkaMQConfig struct {
	Brokers                  []string      `json:",optional"`
	Prefix                   string        `json:",optional"`
	DefaultPartitions        int           `json:",optional"`
	ReplicationFactor        int16         `json:",optional"`
	ProducerLinger           time.Duration `json:",optional"`
	MaxMessageBytes          int32         `json:",optional"`
	FetchMaxBytes            int32         `json:",optional"`
	FetchMaxPartitionBytes   int32         `json:",optional"`
	FetchMaxWait             time.Duration `json:",optional"`
	MaxConcurrentFetches     int           `json:",optional"`
	OwnedMaxBufferedMessages int           `json:",optional"`
	OwnedMaxBufferedBytes    int64         `json:",optional"`
	OwnershipRedisAddr       string        `json:",optional"`
	OwnershipRedisDB         int           `json:",optional"`
}

// RabbitMQConfig RabbitMQ 连接配置。
type RabbitMQConfig struct {
	URL      string `json:",optional"`
	Exchange string `json:",optional"`
}

// RocketMQConfig RocketMQ 连接配置。
type RocketMQConfig struct {
	NameServers []string `json:",optional"`
	Group       string   `json:",optional"`
}

// ApplyDefaults 为 MQConfig 补充缺失的默认值。
func (m *MQConfig) ApplyDefaults() {
	if m.Mode == "" {
		m.Mode = "off"
	}
	if m.Provider == "" {
		m.Provider = "redis-stream"
	}
	if len(m.Usage) == 0 {
		m.Usage = []string{"event-stream"}
	}
	if m.RequestReply.Timeout == 0 {
		m.RequestReply.Timeout = 5 * time.Second
	}
	if m.Retry.RetryCount == 0 {
		m.Retry.RetryCount = 3
	}
	if m.Retry.InitialDelay == 0 {
		m.Retry.InitialDelay = 100 * time.Millisecond
	}
	if m.Retry.MaxDelay == 0 {
		m.Retry.MaxDelay = 5 * time.Second
	}
	if m.DeadLetter.Topic == "" {
		m.DeadLetter.Topic = "digitalway.core.deadletter"
	}
	if m.Switch.Strategy == "" {
		m.Switch.Strategy = "dual-write"
	}
	if m.Switch.DualWriteDuration == 0 {
		m.Switch.DualWriteDuration = 30 * time.Second
	}
	// 开启动态切换时，RollbackOnFailure 默认为 true
	if m.Switch.AllowDynamicSwitch && m.Switch.RollbackOnFailure == nil {
		t := true
		m.Switch.RollbackOnFailure = &t
	}
	if m.RedisStream.CommandPoolSize == 0 {
		m.RedisStream.CommandPoolSize = DefaultRedisStreamCommandPoolSize
	}
	if m.RedisStream.BlockingReadPoolSize == 0 {
		m.RedisStream.BlockingReadPoolSize = DefaultRedisStreamBlockingReadPoolSize
	}
	if m.RedisStream.Prefix == "" {
		m.RedisStream.Prefix = "digitalway-core"
	}
	if m.NATSJetStream.StreamPrefix == "" {
		m.NATSJetStream.StreamPrefix = "digitalway-core"
	}
	if m.NATSJetStream.DurablePrefix == "" {
		m.NATSJetStream.DurablePrefix = "core"
	}
	if m.Kafka.Prefix == "" {
		m.Kafka.Prefix = "digitalway-core"
	}
	if m.Kafka.DefaultPartitions == 0 {
		m.Kafka.DefaultPartitions = 24
	}
	if m.Kafka.ProducerLinger == 0 {
		m.Kafka.ProducerLinger = time.Millisecond
	}
	if m.Kafka.MaxMessageBytes == 0 {
		m.Kafka.MaxMessageBytes = 8 << 20
	}
	if m.Kafka.FetchMaxBytes == 0 {
		m.Kafka.FetchMaxBytes = 16 << 20
	}
	if m.Kafka.FetchMaxPartitionBytes == 0 {
		m.Kafka.FetchMaxPartitionBytes = 1 << 20
	}
	if m.Kafka.FetchMaxWait == 0 {
		m.Kafka.FetchMaxWait = 500 * time.Millisecond
	}
	// MaxConcurrentFetches 零值表示按活跃 broker 自适应无上限并发（透传 franz-go -1），
	// 避免固定阈值 < len(brokers) 导致低流量 broker 饥饿。
	if m.Kafka.OwnedMaxBufferedMessages == 0 {
		m.Kafka.OwnedMaxBufferedMessages = 8192
	}
	if m.Kafka.OwnedMaxBufferedBytes == 0 {
		m.Kafka.OwnedMaxBufferedBytes = 64 << 20
	}
}

// Validate 校验 MQConfig 中的字段合法性。
func (m *MQConfig) Validate() error {
	switch m.Mode {
	case "off", "auto", "on":
	default:
		return fmt.Errorf("mq.mode=%q is invalid; use off, auto, or on", m.Mode)
	}
	if m.Mode == "off" {
		return nil
	}
	if m.Provider == "" || m.Provider == "redis-stream" {
		if err := m.RedisStream.Validate(); err != nil {
			return err
		}
	}
	if m.Mode == "on" && len(m.Usage) == 0 {
		return errors.New("mq.usage is required when mq.mode is on")
	}
	for _, usage := range m.Usage {
		if usage != "event-stream" {
			return fmt.Errorf("mq.usage contains unsupported value %q; only event-stream is implemented", usage)
		}
	}
	if m.Mode == "on" {
		switch m.Provider {
		case "nats-jetstream":
			if m.NATSJetStream.URL == "" {
				return errors.New("mq.natsJetStream.url is required when provider=nats-jetstream and mode=on")
			}
		case "kafka", "redpanda":
			if len(m.Kafka.Brokers) == 0 {
				return fmt.Errorf("mq.kafka.brokers is required when provider=%s and mode=on", m.Provider)
			}
		}
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.DefaultPartitions < 0 {
		return fmt.Errorf("mq.kafka.defaultPartitions=%d cannot be negative", m.Kafka.DefaultPartitions)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.FetchMaxBytes < 0 {
		return fmt.Errorf("mq.kafka.fetchMaxBytes=%d cannot be negative", m.Kafka.FetchMaxBytes)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.FetchMaxPartitionBytes < 0 {
		return fmt.Errorf("mq.kafka.fetchMaxPartitionBytes=%d cannot be negative", m.Kafka.FetchMaxPartitionBytes)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.FetchMaxWait < 0 {
		return fmt.Errorf("mq.kafka.fetchMaxWait=%s cannot be negative", m.Kafka.FetchMaxWait)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.FetchMaxWait > 0 && m.Kafka.FetchMaxWait < 10*time.Millisecond {
		return fmt.Errorf("mq.kafka.fetchMaxWait=%s must be >= 10ms", m.Kafka.FetchMaxWait)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.FetchMaxWait.Milliseconds() > int64(1<<31-1) {
		return fmt.Errorf("mq.kafka.fetchMaxWait=%s exceeds max int32 milliseconds", m.Kafka.FetchMaxWait)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.MaxConcurrentFetches < 0 {
		return fmt.Errorf("mq.kafka.maxConcurrentFetches=%d cannot be negative", m.Kafka.MaxConcurrentFetches)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.OwnedMaxBufferedMessages < 0 {
		return fmt.Errorf("mq.kafka.ownedMaxBufferedMessages=%d cannot be negative", m.Kafka.OwnedMaxBufferedMessages)
	}
	if (m.Provider == "kafka" || m.Provider == "redpanda") && m.Kafka.OwnedMaxBufferedBytes < 0 {
		return fmt.Errorf("mq.kafka.ownedMaxBufferedBytes=%d cannot be negative", m.Kafka.OwnedMaxBufferedBytes)
	}
	if m.RequestReply.Enable {
		return fmt.Errorf("mq.requestReply.enable=%t is not implemented; remove it or set it to false", m.RequestReply.Enable)
	}
	if m.Retry.Enable {
		return fmt.Errorf("mq.retry.enable=%t is not implemented; remove it or set it to false", m.Retry.Enable)
	}
	if m.DeadLetter.Enable {
		return fmt.Errorf("mq.deadLetter.enable=%t is not implemented; remove it or set it to false", m.DeadLetter.Enable)
	}
	if m.Switch.AllowDynamicSwitch {
		return fmt.Errorf("mq.switch.allowDynamicSwitch=%t is not implemented; remove it or set it to false", m.Switch.AllowDynamicSwitch)
	}
	// 空字符串表示"未配置，使用 ApplyDefaults 后的默认值"
	switch m.Switch.Strategy {
	case "", "drain", "dual-write", "maintenance":
	default:
		return fmt.Errorf("mq.switch.strategy=%q is invalid; use drain, dual-write, or maintenance", m.Switch.Strategy)
	}
	return nil
}
