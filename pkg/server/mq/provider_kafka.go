// 本文件实现基于 franz-go 的原生 Redpanda / Kafka 高性能 MQProvider，
// 支持幂等批量生产、同键有序与跨键并发可靠消费、连续前缀位点提交及生命周期容量治理。
package mq

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"golang.org/x/sync/singleflight"
)

const (
	kafkaHeaderOrderingKey    = "ordering_key"
	kafkaHeaderIdempotencyKey = "idempotency_key"
	kafkaHeaderSubject        = "subject"
)

// KafkaProvider 是面向 Kafka / Redpanda 的 Core 原生 MQProvider。
type KafkaProvider struct {
	providerName string
	cfg          config.KafkaMQConfig
	brokers      []string
	prefix       string

	mu            sync.RWMutex
	connected     bool
	closed        bool
	producer      *kgo.Client
	adminClient   *kgo.Client
	admin         *kadm.Client
	ownerRedis    *RedisStreamProvider
	subs          map[string]context.CancelFunc
	subSeq        atomic.Uint64
	topicReady    sync.Map // topic -> struct{}
	subjectTopics sync.Map // subject -> topic
	topicGroup    singleflight.Group

	lifecycleMu      sync.RWMutex
	policies         map[string]LifecyclePolicy
	lifecycleMetrics lifecycleProviderMetrics
	logDirsMu        sync.Mutex
	logDirsAt        time.Time
	logDirs          kadm.DescribedAllLogDirs
	logDirGroup      singleflight.Group
	oldestTsMu       sync.Mutex
	oldestTs         map[string]map[int32]kafkaOldestTimestampEntry

	deliveryMetrics struct {
		published                        atomic.Int64
		publishFailed                    atomic.Int64
		acked                            atomic.Int64
		ackFailed                        atomic.Int64
		scheduled                        atomic.Int64
		handlerCalls                     atomic.Int64
		handlerNanos                     atomic.Int64
		batchCalls                       atomic.Int64
		batchMessages                    atomic.Int64
		batchAcked                       atomic.Int64
		batchFailed                      atomic.Int64
		batchPeak                        atomic.Int64
		inflight                         atomic.Int64
		peakInflight                     atomic.Int64
		consumerQueuedMessages           atomic.Int64
		consumerQueuedBytes              atomic.Int64
		consumerPrefetchCapacity         atomic.Int64
		consumerBackpressurePauses       atomic.Int64
		consumerPartitionIsolationPauses atomic.Int64
		consumerPausedPartitions         atomic.Int64
		blockedKeys                      atomic.Int64
		ownedBackpressurePauses          atomic.Int64
		ownedQueuedMessages              atomic.Int64
		ownedQueuedBytes                 atomic.Int64
	}

	wg sync.WaitGroup
}

var (
	_ MQProvider                          = (*KafkaProvider)(nil)
	_ BatchMQProvider                     = (*KafkaProvider)(nil)
	_ AtomicKeyedBatchMQProvider          = (*KafkaProvider)(nil)
	_ ReliableMQProvider                  = (*KafkaProvider)(nil)
	_ KeyedReliableMQProvider             = (*KafkaProvider)(nil)
	_ OrderedReliableMQProvider           = (*KafkaProvider)(nil)
	_ SharedKeyReliableMQProvider         = (*KafkaProvider)(nil)
	_ SharedKeyBatchReliableMQProvider    = (*KafkaProvider)(nil)
	_ LifecycleMQProvider                 = (*KafkaProvider)(nil)
	_ LifecycleConformanceProvider        = (*KafkaProvider)(nil)
	_ lifecycleWorkerProvider             = (*KafkaProvider)(nil)
	_ lifecycleWorkerReleaser             = (*KafkaProvider)(nil)
	_ OwnedReliableMQProvider             = (*KafkaProvider)(nil)
	_ DynamicOwnedReliableMQProvider      = (*KafkaProvider)(nil)
	_ observability.RuntimeMetricProvider = (*KafkaProvider)(nil)
)

// IsBuiltinKafkaProvider 报告 provider 是否为 Core 内置 Kafka/Redpanda 实现。
func IsBuiltinKafkaProvider(provider MQProvider) bool {
	_, ok := provider.(*KafkaProvider)
	return ok
}

// NewKafkaProviderWithConfig 根据配置创建 Kafka/Redpanda Provider。
func NewKafkaProviderWithConfig(providerName string, cfg config.KafkaMQConfig) (*KafkaProvider, error) {
	name := strings.ToLower(strings.TrimSpace(providerName))
	if name == "" {
		name = "kafka"
	}
	if name != "kafka" && name != "redpanda" {
		return nil, fmt.Errorf("kafka mq: unsupported provider name %q", providerName)
	}
	brokers := make([]string, 0, len(cfg.Brokers))
	for _, b := range cfg.Brokers {
		if trimmed := strings.TrimSpace(b); trimmed != "" {
			brokers = append(brokers, trimmed)
		}
	}
	if len(brokers) == 0 {
		return nil, errors.New("kafka mq: at least one broker is required")
	}
	prefix := strings.TrimSpace(cfg.Prefix)
	if prefix == "" {
		prefix = "digitalway-core"
	}
	if cfg.DefaultPartitions <= 0 {
		cfg.DefaultPartitions = 24
	}
	if cfg.ProducerLinger <= 0 {
		cfg.ProducerLinger = time.Millisecond
	}
	if cfg.MaxMessageBytes <= 0 {
		cfg.MaxMessageBytes = 8 << 20
	}
	if cfg.FetchMaxBytes <= 0 {
		cfg.FetchMaxBytes = 16 << 20
	}
	if cfg.FetchMaxPartitionBytes <= 0 {
		cfg.FetchMaxPartitionBytes = 1 << 20
	}
	if cfg.FetchMaxWait <= 0 {
		cfg.FetchMaxWait = defaultKafkaFetchMaxWait
	} else if cfg.FetchMaxWait < minKafkaFetchMaxWait {
		cfg.FetchMaxWait = minKafkaFetchMaxWait
	} else if cfg.FetchMaxWait > maxKafkaFetchMaxWait {
		cfg.FetchMaxWait = maxKafkaFetchMaxWait
	}
	if cfg.MaxConcurrentFetches < 0 {
		cfg.MaxConcurrentFetches = 0
	}
	if cfg.OwnedMaxBufferedMessages <= 0 {
		cfg.OwnedMaxBufferedMessages = 8192
	}
	if cfg.OwnedMaxBufferedBytes <= 0 {
		cfg.OwnedMaxBufferedBytes = 64 << 20
	}
	return &KafkaProvider{
		providerName: name,
		cfg:          cfg,
		brokers:      brokers,
		prefix:       prefix,
		subs:         make(map[string]context.CancelFunc),
		policies:     make(map[string]LifecyclePolicy),
		oldestTs:     make(map[string]map[int32]kafkaOldestTimestampEntry),
	}, nil
}

func (p *KafkaProvider) Name() string          { return p.providerName }
func (p *KafkaProvider) ComponentName() string { return "mq" }

func (p *KafkaProvider) Connect(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrNotConnected
	}
	if p.connected && p.producer != nil && p.adminClient != nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rf := p.effectiveReplicationFactor()
	prodOpts := []kgo.Opt{
		kgo.SeedBrokers(p.brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchMaxBytes(p.cfg.MaxMessageBytes),
		kgo.ProducerLinger(p.cfg.ProducerLinger),
		kgo.ProducerBatchCompression(kgo.SnappyCompression(), kgo.NoCompression()),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.AllowAutoTopicCreation(),
		kgo.RetryTimeout(30 * time.Second),
		kgo.RecordDeliveryTimeout(30 * time.Second),
	}
	prod, err := kgo.NewClient(prodOpts...)
	if err != nil {
		return fmt.Errorf("%s: init producer client: %w", p.providerName, err)
	}
	if err := prod.Ping(ctx); err != nil {
		prod.Close()
		return fmt.Errorf("%s: ping brokers: %w", p.providerName, err)
	}

	adminClient, err := kgo.NewClient(
		kgo.SeedBrokers(p.brokers...),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		prod.Close()
		return fmt.Errorf("%s: init admin client: %w", p.providerName, err)
	}
	adm := kadm.NewClient(adminClient)

	var ownerRedis *RedisStreamProvider
	if addr := strings.TrimSpace(p.cfg.OwnershipRedisAddr); addr != "" {
		ownerRedis = NewRedisStreamProviderWithConfig(config.RedisStreamMQConfig{
			Addr:                 addr,
			DB:                   p.cfg.OwnershipRedisDB,
			Prefix:               p.prefix,
			CommandPoolSize:      16,
			BlockingReadPoolSize: 2,
		})
		if err := ownerRedis.Connect(ctx); err != nil {
			adminClient.Close()
			prod.Close()
			return fmt.Errorf("%s: connect ownership redis %s: %w", p.providerName, addr, err)
		}
	}
	_ = rf

	p.producer = prod
	p.adminClient = adminClient
	p.admin = adm
	p.ownerRedis = ownerRedis
	p.connected = true
	return nil
}

func (p *KafkaProvider) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.connected = false
	cancels := make([]context.CancelFunc, 0, len(p.subs))
	for _, c := range p.subs {
		cancels = append(cancels, c)
	}
	p.subs = make(map[string]context.CancelFunc)
	prod := p.producer
	adminClient := p.adminClient
	ownerRedis := p.ownerRedis
	p.producer = nil
	p.adminClient = nil
	p.admin = nil
	p.ownerRedis = nil
	p.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	p.wg.Wait()

	if prod != nil {
		prod.Close()
	}
	if adminClient != nil {
		adminClient.Close()
	}
	if ownerRedis != nil {
		_ = ownerRedis.Close()
	}
	p.oldestTsMu.Lock()
	p.oldestTs = nil
	p.oldestTsMu.Unlock()
	return nil
}

func (p *KafkaProvider) Health(ctx context.Context) error {
	if p == nil {
		return ErrNotConnected
	}
	p.mu.RLock()
	prod := p.producer
	closed := p.closed
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed || prod == nil {
		return ErrNotConnected
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := prod.Ping(ctx); err != nil {
		return err
	}
	if ownerRedis != nil {
		if err := ownerRedis.Health(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (p *KafkaProvider) effectiveReplicationFactor() int16 {
	rf := p.cfg.ReplicationFactor
	if rf <= 0 {
		rf = int16(min(3, len(p.brokers)))
	}
	if int(rf) > len(p.brokers) {
		rf = int16(len(p.brokers))
	}
	if rf <= 0 {
		rf = 1
	}
	return rf
}

func sanitizeKafkaSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_':
			b.WriteByte(c)
		default:
			b.WriteString("_x")
			b.WriteString(strconv.FormatInt(int64(c), 16))
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (p *KafkaProvider) topicForSubject(subject string) string {
	if cached, ok := p.subjectTopics.Load(subject); ok {
		return cached.(string)
	}
	topic := sanitizeKafkaSegment(p.prefix) + "." + sanitizeKafkaSegment(strings.TrimSpace(subject))
	actual, _ := p.subjectTopics.LoadOrStore(subject, topic)
	return actual.(string)
}

func (p *KafkaProvider) ensureTopic(ctx context.Context, topic string, configs map[string]*string) error {
	if len(configs) == 0 {
		if _, ok := p.topicReady.Load(topic); ok {
			return nil
		}
	}
	_, err, _ := p.topicGroup.Do(topic, func() (any, error) {
		p.mu.RLock()
		adm := p.admin
		p.mu.RUnlock()
		if adm == nil {
			return nil, ErrNotConnected
		}
		partitions := int32(p.cfg.DefaultPartitions)
		if partitions <= 0 {
			partitions = 24
		}
		rf := p.effectiveReplicationFactor()
		resp, err := adm.CreateTopic(ctx, partitions, rf, configs, topic)
		if err != nil {
			if errors.Is(err, kerr.TopicAlreadyExists) || errors.Is(resp.Err, kerr.TopicAlreadyExists) {
				if len(configs) > 0 {
					var alters []kadm.AlterConfig
					for k, v := range configs {
						alters = append(alters, kadm.AlterConfig{
							Op:    kadm.SetConfig,
							Name:  k,
							Value: v,
						})
					}
					_, _ = adm.AlterTopicConfigs(ctx, alters, topic)
				}
				p.topicReady.Store(topic, struct{}{})
				return nil, nil
			}
			// 再次核查是否已存在（并发创建）
			details, listErr := adm.ListTopics(ctx, topic)
			if listErr == nil && details.Has(topic) {
				p.topicReady.Store(topic, struct{}{})
				return nil, nil
			}
			return nil, err
		}
		p.topicReady.Store(topic, struct{}{})
		return nil, nil
	})
	return err
}

func (p *KafkaProvider) fillRecord(rec *kgo.Record, topic, subject string, data []byte, opts *PublishOptions) {
	headers := make([]kgo.RecordHeader, 0, 3)
	headers = append(headers, kgo.RecordHeader{Key: kafkaHeaderSubject, Value: []byte(subject)})
	rec.Topic = topic
	rec.Value = data
	if opts != nil {
		if opts.OrderingKey != "" {
			orderingKeyBytes := []byte(opts.OrderingKey)
			rec.Key = orderingKeyBytes
			headers = append(headers, kgo.RecordHeader{
				Key:   kafkaHeaderOrderingKey,
				Value: orderingKeyBytes,
			})
		}
		if opts.IdempotencyKey != "" {
			headers = append(headers, kgo.RecordHeader{
				Key:   kafkaHeaderIdempotencyKey,
				Value: []byte(opts.IdempotencyKey),
			})
		}
	}
	rec.Headers = headers
}

func (p *KafkaProvider) Publish(ctx context.Context, subject string, data []byte, opts *PublishOptions) error {
	p.mu.RLock()
	prod := p.producer
	closed := p.closed
	p.mu.RUnlock()
	if closed || prod == nil {
		return ErrNotConnected
	}
	if ctx == nil {
		ctx = context.Background()
	}
	topic := p.topicForSubject(subject)
	if err := p.ensureTopic(ctx, topic, nil); err != nil {
		p.deliveryMetrics.publishFailed.Add(1)
		return err
	}
	var rec kgo.Record
	p.fillRecord(&rec, topic, subject, data, opts)
	if err := prod.ProduceSync(ctx, &rec).FirstErr(); err != nil {
		p.deliveryMetrics.publishFailed.Add(1)
		return err
	}
	p.deliveryMetrics.published.Add(1)
	return nil
}

func (p *KafkaProvider) PublishBatch(ctx context.Context, items []BatchPublishItem) []error {
	errs := make([]error, len(items))
	if len(items) == 0 {
		return errs
	}
	p.mu.RLock()
	prod := p.producer
	closed := p.closed
	p.mu.RUnlock()
	if closed || prod == nil {
		for i := range errs {
			errs[i] = ErrNotConnected
		}
		return errs
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ensured := make(map[string]struct{}, 4)
	singleSubject := ""
	singleTopic := ""
	for _, item := range items {
		var t string
		if singleTopic != "" && item.Subject == singleSubject {
			t = singleTopic
		} else {
			t = p.topicForSubject(item.Subject)
			if singleTopic == "" {
				singleSubject = item.Subject
				singleTopic = t
			}
		}
		if _, ok := ensured[t]; !ok {
			if err := p.ensureTopic(ctx, t, nil); err != nil {
				for i := range errs {
					errs[i] = err
				}
				p.deliveryMetrics.publishFailed.Add(int64(len(items)))
				return errs
			}
			ensured[t] = struct{}{}
		}
	}

	recordBuf := make([]kgo.Record, len(items))
	records := make([]*kgo.Record, len(items))
	for i, item := range items {
		t := singleTopic
		if item.Subject != singleSubject {
			t = p.topicForSubject(item.Subject)
		}
		p.fillRecord(&recordBuf[i], t, item.Subject, item.Data, item.Options)
		records[i] = &recordBuf[i]
	}
	results := prod.ProduceSync(ctx, records...)
	blockedKeys := make(map[string]error)
	for i, res := range results {
		key := ""
		if items[i].Options != nil {
			key = items[i].Options.OrderingKey
		}
		if key != "" {
			if prev, blocked := blockedKeys[key]; blocked {
				errs[i] = prev
				continue
			}
		}
		if res.Err != nil {
			errs[i] = res.Err
			p.deliveryMetrics.publishFailed.Add(1)
			if key != "" {
				blockedKeys[key] = res.Err
			}
			continue
		}
		p.deliveryMetrics.published.Add(1)
	}
	return errs
}

// SupportsAtomicKeyedBatch 声明：Idempotent StickyKey 分区 + ProduceSync 保证同 OrderingKey 批量原子有序。
func (*KafkaProvider) SupportsAtomicKeyedBatch() bool { return true }

// SupportsKeyedReliableConcurrency 声明：支持 Partition 内按 OrderingKey 并发调度且严格同 Key 串行。
func (*KafkaProvider) SupportsKeyedReliableConcurrency() bool { return true }

// OrderedReliableInfo 返回标准 AT_LEAST_ONCE + ORDERING_KEY + BLOCK_SAME_KEY 能力声明。
func (*KafkaProvider) OrderedReliableInfo() OrderedReliableCapability {
	return DefaultOrderedReliableCapability()
}

// SharedKeyReliableInfo 返回共享消费组 + 跨实例分区分键分担能力声明。
func (*KafkaProvider) SharedKeyReliableInfo() SharedKeyReliableCapability {
	return DefaultSharedKeyReliableCapability()
}

func (p *KafkaProvider) Subscribe(ctx context.Context, subject string, handler func(*Message)) (func(), error) {
	if handler == nil {
		return nil, errors.New("kafka mq: handler is nil")
	}
	p.mu.Lock()
	if p.closed || p.producer == nil {
		p.mu.Unlock()
		return nil, ErrNotConnected
	}
	p.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	topic := p.topicForSubject(subject)
	if err := p.ensureTopic(ctx, topic, nil); err != nil {
		return nil, err
	}
	group := fmt.Sprintf("%s-ephemeral-%d-%d", p.prefix, time.Now().UnixNano(), p.subSeq.Add(1))
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(p.brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtEnd()),
	)
	if err != nil {
		return nil, err
	}
	subCtx, cancel := context.WithCancel(context.Background())
	key := fmt.Sprintf("sub:%d", p.subSeq.Add(1))
	stop := p.registerSubscription(key, func() {
		cancel()
		cl.Close()
	})
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer cl.Close()
		for {
			fetches := cl.PollFetches(subCtx)
			if subCtx.Err() != nil {
				return
			}
			fetches.EachRecord(func(rec *kgo.Record) {
				if rec == nil {
					return
				}
				handler(&Message{
					ID:      kafkaRecordID(rec),
					Subject: subject,
					Data:    rec.Value,
					Ack:     func() error { return nil },
				})
			})
		}
	}()
	return stop, nil
}

func (p *KafkaProvider) registerSubscription(key string, cancel context.CancelFunc) func() {
	p.mu.Lock()
	if p.subs == nil {
		p.subs = make(map[string]context.CancelFunc)
	}
	p.subs[key] = cancel
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.subs, key)
			p.mu.Unlock()
			cancel()
		})
	}
}

func kafkaRecordID(rec *kgo.Record) string {
	var buf [48]byte
	b := strconv.AppendInt(buf[:0], int64(rec.Partition), 10)
	b = append(b, '-')
	b = strconv.AppendInt(b, rec.Offset, 10)
	return string(b)
}

func kafkaRecordHeader(rec *kgo.Record, key string) string {
	for _, h := range rec.Headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	return ""
}

func (p *KafkaProvider) RuntimeMetricSnapshot(ctx context.Context) observability.RuntimeComponentSnapshot {
	if p == nil {
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	p.mu.RLock()
	closed := p.closed
	connected := p.connected
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed || !connected {
		return observability.RuntimeComponentSnapshot{Component: "mq", State: "unavailable"}
	}
	counters := p.lifecycleMetrics.snapshot()
	counters["reliable_ack_total"] = float64(p.deliveryMetrics.acked.Load())
	counters["reliable_ack_fail_total"] = float64(p.deliveryMetrics.ackFailed.Load())
	counters["reliable_scheduled_total"] = float64(p.deliveryMetrics.scheduled.Load())
	counters["reliable_handler_calls_total"] = float64(p.deliveryMetrics.handlerCalls.Load())
	counters["reliable_handler_seconds_total"] = float64(p.deliveryMetrics.handlerNanos.Load()) / 1e9
	counters["shared_key_batch_calls_total"] = float64(p.deliveryMetrics.batchCalls.Load())
	counters["shared_key_batch_messages_total"] = float64(p.deliveryMetrics.batchMessages.Load())
	counters["shared_key_batch_acked_messages_total"] = float64(p.deliveryMetrics.batchAcked.Load())
	counters["shared_key_batch_failures_total"] = float64(p.deliveryMetrics.batchFailed.Load())
	counters["consumer_backpressure_pauses_total"] = float64(p.deliveryMetrics.consumerBackpressurePauses.Load())
	counters["consumer_partition_isolation_pauses_total"] = float64(p.deliveryMetrics.consumerPartitionIsolationPauses.Load())
	counters["owned_backpressure_pauses_total"] = float64(p.deliveryMetrics.ownedBackpressurePauses.Load())
	gauges := map[string]float64{
		"handler_inflight":           float64(p.deliveryMetrics.inflight.Load()),
		"handler_peak":               float64(p.deliveryMetrics.peakInflight.Load()),
		"shared_key_batch_peak_size": float64(p.deliveryMetrics.batchPeak.Load()),
		"prefetched_messages":        float64(p.deliveryMetrics.consumerQueuedMessages.Load()),
		"queued_work":                float64(p.deliveryMetrics.consumerQueuedMessages.Load()),
		"prefetch_capacity":          float64(p.deliveryMetrics.consumerPrefetchCapacity.Load()),
		"consumer_queued_bytes":      float64(p.deliveryMetrics.consumerQueuedBytes.Load()),
		"blocked_keys":               float64(p.deliveryMetrics.blockedKeys.Load()),
		"consumer_paused_partitions": float64(p.deliveryMetrics.consumerPausedPartitions.Load()),
		"owned_queued_messages":      float64(p.deliveryMetrics.ownedQueuedMessages.Load()),
		"owned_queued_bytes":         float64(p.deliveryMetrics.ownedQueuedBytes.Load()),
	}
	_ = ownerRedis
	_ = redis.Nil
	return observability.RuntimeComponentSnapshot{
		Component: "mq",
		State:     "ok",
		Gauges:    gauges,
		Counters:  counters,
	}
}
