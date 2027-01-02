// 本文件使用 franz-go 内置 kfake 集群与可选真实 Redis 验证 KafkaProvider 生命周期优化：
// - EnsureLifecycle 不得以 policy.Retention.MinAge 覆写 broker topic（含 DLQ）的 retention.ms，同时 ReclaimLifecycle 仍严格按 MinAge 回收；
// - InspectLifecycle 复用已缓存的 startOffset 对应时间戳，避免每轮冗余 ListOffsetsAfterMilli(0)，并在回收推进后按需失效重查；
// - ownerRedis == nil 时优雅降级实现 lifecycleWorkerProvider / lifecycleWorkerReleaser；
// - 配置 ownerRedis 时多实例竞争单一 owner、standby 零 Kafka RPC 复用共享容量快照，以及失租 fencing 阻断 DeleteRecords。
package mq

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type kafkaLifecycleWireObserver struct {
	mu                   sync.Mutex
	createTopicConfigs   map[string]map[string]*string
	alterTopicConfigs    map[string]map[string]*string
	listOffsetsZeroCalls atomic.Int64
	listOffsetsPosCalls  atomic.Int64
	offsetFetchCalls     atomic.Int64
	deleteRecordsCalls   atomic.Int64
}

func newKafkaLifecycleWireObserver(cluster *kfake.Cluster) *kafkaLifecycleWireObserver {
	obs := &kafkaLifecycleWireObserver{
		createTopicConfigs: make(map[string]map[string]*string),
		alterTopicConfigs:  make(map[string]map[string]*string),
	}
	cluster.ControlKey(int16(kmsg.CreateTopics), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if r, ok := req.(*kmsg.CreateTopicsRequest); ok {
			obs.mu.Lock()
			for _, t := range r.Topics {
				cfgMap := make(map[string]*string, len(t.Configs))
				for _, c := range t.Configs {
					var v *string
					if c.Value != nil {
						cp := *c.Value
						v = &cp
					}
					cfgMap[c.Name] = v
				}
				obs.createTopicConfigs[t.Topic] = cfgMap
			}
			obs.mu.Unlock()
		}
		return nil, nil, false
	})
	cluster.ControlKey(int16(kmsg.IncrementalAlterConfigs), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if r, ok := req.(*kmsg.IncrementalAlterConfigsRequest); ok {
			obs.mu.Lock()
			for _, res := range r.Resources {
				if res.ResourceType != kmsg.ConfigResourceTypeTopic {
					continue
				}
				cfgMap := obs.alterTopicConfigs[res.ResourceName]
				if cfgMap == nil {
					cfgMap = make(map[string]*string)
					obs.alterTopicConfigs[res.ResourceName] = cfgMap
				}
				for _, c := range res.Configs {
					var v *string
					if c.Value != nil {
						cp := *c.Value
						v = &cp
					}
					cfgMap[c.Name] = v
				}
			}
			obs.mu.Unlock()
		}
		return nil, nil, false
	})
	cluster.ControlKey(int16(kmsg.ListOffsets), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if r, ok := req.(*kmsg.ListOffsetsRequest); ok {
			sawZero := false
			sawPos := false
			for _, t := range r.Topics {
				for _, p := range t.Partitions {
					switch {
					case p.Timestamp == 0:
						sawZero = true
					case p.Timestamp > 0:
						sawPos = true
					}
				}
			}
			if sawZero {
				obs.listOffsetsZeroCalls.Add(1)
			}
			if sawPos {
				obs.listOffsetsPosCalls.Add(1)
			}
		}
		return nil, nil, false
	})
	cluster.ControlKey(int16(kmsg.OffsetFetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		obs.offsetFetchCalls.Add(1)
		return nil, nil, false
	})
	cluster.ControlKey(int16(kmsg.DeleteRecords), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		obs.deleteRecordsCalls.Add(1)
		return nil, nil, false
	})
	return obs
}

func newKafkaLifecycleTestCluster(t *testing.T) (*kfake.Cluster, *kafkaLifecycleWireObserver) {
	t.Helper()
	cluster, err := kfake.NewCluster(
		kfake.NumBrokers(1),
		kfake.AllowAutoTopicCreation(),
	)
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	return cluster, newKafkaLifecycleWireObserver(cluster)
}

func commitKafkaGroupToEnd(t *testing.T, adm *kadm.Client, group, topic string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ends, err := adm.ListEndOffsets(ctx, topic)
	require.NoError(t, err)
	res, err := adm.CommitOffsets(ctx, group, ends.Offsets())
	require.NoError(t, err)
	require.NoError(t, res.Error())
}

func describeTopicRetentionMs(t *testing.T, adm *kadm.Client, topic string) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resps, err := adm.DescribeTopicConfigs(ctx, topic)
	require.NoError(t, err)
	rc, err := resps.On(topic, nil)
	require.NoError(t, err)
	for _, cfg := range rc.Configs {
		if cfg.Key == "retention.ms" && cfg.Value != nil {
			return *cfg.Value, true
		}
	}
	return "", false
}

// TestKafkaLifecycle_EnsureDoesNotOverwriteRetentionMsWithMinAge 验证 MinAge 仅作为 Core 回收下限，
// EnsureLifecycle 不向新建或已存在 topic（含 DLQ）写入 retention.ms，且 ReclaimLifecycle 仍按 MinAge 执行回收。
func TestKafkaLifecycle_EnsureDoesNotOverwriteRetentionMsWithMinAge(t *testing.T) {
	t.Run("new topic and dlq do not set retention.ms", func(t *testing.T) {
		cluster, obs := newKafkaLifecycleTestCluster(t)
		p := connectTestKafkaProvider(t, config.KafkaMQConfig{
			Brokers:           cluster.ListenAddrs(),
			Prefix:            "lc-new",
			DefaultPartitions: 2,
			ReplicationFactor: 1,
		})
		policy := LifecyclePolicy{
			Subject: "orders.created",
			Mode:    LifecycleModeObserve,
			RequiredGroups: []ConsumerGroupRequirement{
				{Name: "billing", Start: StartFromAllRetained},
			},
			Retention: RetentionPolicy{MinAge: 5 * time.Minute},
			Retry: RetryPolicy{
				MaxDeliveries:     3,
				DeadLetterSubject: "orders.created.dlq",
			},
			Reclaim: ReclaimBudget{Interval: time.Minute, BatchSize: 100, TimeBudget: 2 * time.Second},
		}.Normalize()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, p.EnsureLifecycle(ctx, policy))

		mainTopic := p.topicForSubject(policy.Subject)
		dlqTopic := p.topicForSubject(policy.Retry.DeadLetterSubject)
		obs.mu.Lock()
		mainCfg := obs.createTopicConfigs[mainTopic]
		dlqCfg := obs.createTopicConfigs[dlqTopic]
		obs.mu.Unlock()
		require.NotNil(t, mainCfg, "应创建主 topic")
		require.NotNil(t, dlqCfg, "应创建 DLQ topic")
		_, mainHasRet := mainCfg["retention.ms"]
		_, dlqHasRet := dlqCfg["retention.ms"]
		require.False(t, mainHasRet, "CreateTopics 主 topic 不得写入 retention.ms")
		require.False(t, dlqHasRet, "CreateTopics DLQ topic 不得写入 retention.ms")
	})

	t.Run("existing topics preserve broker retention.ms", func(t *testing.T) {
		for _, preset := range []string{"604800000", "-1"} {
			t.Run("retention_"+preset, func(t *testing.T) {
				cluster, obs := newKafkaLifecycleTestCluster(t)
				p := connectTestKafkaProvider(t, config.KafkaMQConfig{
					Brokers:           cluster.ListenAddrs(),
					Prefix:            "lc-keep",
					DefaultPartitions: 2,
					ReplicationFactor: 1,
				})
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()

				subject := "orders.existing"
				topic := p.topicForSubject(subject)
				val := preset
				_, err := p.admin.CreateTopic(ctx, 2, 1, map[string]*string{"retention.ms": &val}, topic)
				require.NoError(t, err)

				policy := LifecyclePolicy{
					Subject: subject,
					Mode:    LifecycleModeObserve,
					RequiredGroups: []ConsumerGroupRequirement{
						{Name: "billing", Start: StartFromAllRetained},
					},
					Retention: RetentionPolicy{MinAge: time.Minute},
					Reclaim:   ReclaimBudget{Interval: time.Minute, BatchSize: 100, TimeBudget: 2 * time.Second},
				}.Normalize()
				require.NoError(t, p.EnsureLifecycle(ctx, policy))

				obs.mu.Lock()
				alters := obs.alterTopicConfigs[topic]
				obs.mu.Unlock()
				if alters != nil {
					_, touched := alters["retention.ms"]
					require.False(t, touched, "IncrementalAlterConfigs 不得覆写既有 retention.ms")
				}
				actual, found := describeTopicRetentionMs(t, p.admin, topic)
				require.True(t, found)
				require.Equal(t, preset, actual, "broker 原 retention.ms 必须保持不变")
			})
		}
	})

	t.Run("reclaim still enforces MinAge and Observe mode", func(t *testing.T) {
		cluster, _ := newKafkaLifecycleTestCluster(t)
		p := connectTestKafkaProvider(t, config.KafkaMQConfig{
			Brokers:           cluster.ListenAddrs(),
			Prefix:            "lc-reclaim",
			DefaultPartitions: 2,
			ReplicationFactor: 1,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		subject := "orders.reclaim"
		topic := p.topicForSubject(subject)
		policyHour := LifecyclePolicy{
			Subject:        subject,
			Mode:           LifecycleModeEnforce,
			RequiredGroups: []ConsumerGroupRequirement{{Name: "g1", Start: StartFromAllRetained}},
			Retention:      RetentionPolicy{MinAge: time.Hour},
			Reclaim:        ReclaimBudget{Interval: time.Minute, BatchSize: 100, TimeBudget: 2 * time.Second},
		}.Normalize()
		require.NoError(t, p.EnsureLifecycle(ctx, policyHour))
		require.NoError(t, p.Publish(ctx, subject, []byte("m1"), &PublishOptions{OrderingKey: "k1"}))
		commitKafkaGroupToEnd(t, p.admin, "g1", topic)

		snap, err := p.InspectLifecycle(ctx, policyHour)
		require.NoError(t, err)
		res, err := p.ReclaimLifecycle(ctx, policyHour, snap)
		require.NoError(t, err)
		require.Zero(t, res.Reclaimed, "MinAge=1h 时不得回收新消息")

		observePolicy := policyHour
		observePolicy.Mode = LifecycleModeObserve
		res, err = p.ReclaimLifecycle(ctx, observePolicy, snap)
		require.NoError(t, err)
		require.Zero(t, res.Reclaimed, "Observe 模式不得回收消息")

		shortPolicy := LifecyclePolicy{
			Subject:        subject,
			Mode:           LifecycleModeEnforce,
			RequiredGroups: []ConsumerGroupRequirement{{Name: "g1", Start: StartFromAllRetained}},
			Retention:      RetentionPolicy{MinAge: time.Millisecond},
			Reclaim:        ReclaimBudget{Interval: time.Minute, BatchSize: 100, TimeBudget: 2 * time.Second},
		}.Normalize()
		time.Sleep(15 * time.Millisecond)
		snapShort := snap
		snapShort.PolicyFingerprint = shortPolicy.Fingerprint()
		res, err = p.ReclaimLifecycle(ctx, shortPolicy, snapShort)
		require.NoError(t, err)
		require.Equal(t, int64(1), res.Reclaimed, "MinAge 到期后 Enforce 应正常回收")
	})
}

// TestKafkaLifecycle_InspectReusesStartOffsetTimestampCache 验证 InspectLifecycle 对未变化的 startOffset
// 复用缓存时间戳，避免每轮冗余 ListOffsetsAfterMilli(0)，并在回收推进后按需失效与跳过未到期 cutoff 查询。
func TestKafkaLifecycle_InspectReusesStartOffsetTimestampCache(t *testing.T) {
	cluster, obs := newKafkaLifecycleTestCluster(t)
	p := connectTestKafkaProvider(t, config.KafkaMQConfig{
		Brokers:           cluster.ListenAddrs(),
		Prefix:            "lc-cache",
		DefaultPartitions: 4,
		ReplicationFactor: 1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	subject := "fills.cache"
	topic := p.topicForSubject(subject)
	policy := LifecyclePolicy{
		Subject:        subject,
		Mode:           LifecycleModeEnforce,
		RequiredGroups: []ConsumerGroupRequirement{{Name: "g1", Start: StartFromAllRetained}},
		Retention:      RetentionPolicy{MinAge: time.Hour},
		Reclaim:        ReclaimBudget{Interval: time.Minute, BatchSize: 100, TimeBudget: 2 * time.Second},
	}.Normalize()
	require.NoError(t, p.EnsureLifecycle(ctx, policy))

	prod := newTestPartitionProducer(t, cluster.ListenAddrs())
	produceToPartition(t, prod, topic, 0, "k0", "v0-0")
	produceToPartition(t, prod, topic, 1, "k1", "v1-0")
	time.Sleep(10 * time.Millisecond)

	// 首次 Inspect 触发一次 ListOffsets(ts=0)。
	snap1, err := p.InspectLifecycle(ctx, policy)
	require.NoError(t, err)
	require.NotNil(t, snap1.OldestAge)
	require.Greater(t, *snap1.OldestAge, time.Duration(0))
	require.Equal(t, int64(1), obs.listOffsetsZeroCalls.Load(), "首次 Inspect 应只发一次 ListOffsets(ts=0)")

	// 向同一批分区追加消息后再执行两次 Inspect，ts=0 增量应为 0。
	produceToPartition(t, prod, topic, 0, "k0", "v0-1")
	produceToPartition(t, prod, topic, 1, "k1", "v1-1")
	for i := 0; i < 2; i++ {
		snapN, inspErr := p.InspectLifecycle(ctx, policy)
		require.NoError(t, inspErr)
		require.NotNil(t, snapN.OldestAge)
		require.Greater(t, *snapN.OldestAge, time.Duration(0))
	}
	require.Equal(t, int64(1), obs.listOffsetsZeroCalls.Load(), "startOffset 未变时 Inspect 不得重复调用 ListOffsets(ts=0)")

	// 当已缓存全部非空分区 oldestTs > cutoffMs 时，ReclaimLifecycle 应跳过冗余 ListOffsets(cutoffMs)。
	commitKafkaGroupToEnd(t, p.admin, "g1", topic)
	posBefore := obs.listOffsetsPosCalls.Load()
	snapForHour, err := p.InspectLifecycle(ctx, policy)
	require.NoError(t, err)
	resHour, err := p.ReclaimLifecycle(ctx, policy, snapForHour)
	require.NoError(t, err)
	require.Zero(t, resHour.Reclaimed)
	require.Equal(t, posBefore, obs.listOffsetsPosCalls.Load(), "已缓存 oldestTs 明确未到期时应跳过 ListOffsets(cutoffMs)")

	// 删除分区 0 的首条记录以推进 startOffset。
	var delOffsets kadm.Offsets
	delOffsets.AddOffset(topic, 0, 1, -1)
	_, err = p.admin.DeleteRecords(ctx, delOffsets)
	require.NoError(t, err)
	p.invalidateOldestTs(topic, 0)

	// 推进后首次 Inspect 仅补查 1 次，随后再次 Inspect 增量为 0。
	_, err = p.InspectLifecycle(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, int64(2), obs.listOffsetsZeroCalls.Load(), "startOffset 推进后应重新查询一次时间戳")
	_, err = p.InspectLifecycle(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, int64(2), obs.listOffsetsZeroCalls.Load(), "缓存刷新后不得再次查询 ListOffsets(ts=0)")

	// 全部回收至空主题后，ts=0 查询增量为 0 且 OldestAge 为 0。
	var delAll kadm.Offsets
	delAll.AddOffset(topic, 0, 2, -1)
	delAll.AddOffset(topic, 1, 2, -1)
	_, err = p.admin.DeleteRecords(ctx, delAll)
	require.NoError(t, err)

	snapEmpty, err := p.InspectLifecycle(ctx, policy)
	require.NoError(t, err)
	require.NotNil(t, snapEmpty.RetainedMessages)
	require.Zero(t, *snapEmpty.RetainedMessages)
	require.NotNil(t, snapEmpty.OldestAge)
	require.Zero(t, *snapEmpty.OldestAge)
	require.Equal(t, int64(2), obs.listOffsetsZeroCalls.Load(), "空主题不得调用 ListOffsets(ts=0)")
}

// TestKafkaLifecycle_GracefulDegradeWithoutOwnerRedis 验证未配置 OwnershipRedisAddr 时
// KafkaProvider 仍实现 lifecycleWorkerProvider / lifecycleWorkerReleaser 并优雅降级运行。
func TestKafkaLifecycle_GracefulDegradeWithoutOwnerRedis(t *testing.T) {
	cluster, obs := newKafkaLifecycleTestCluster(t)
	p := connectTestKafkaProvider(t, config.KafkaMQConfig{
		Brokers:           cluster.ListenAddrs(),
		Prefix:            "lc-noredis",
		DefaultPartitions: 2,
		ReplicationFactor: 1,
	})
	var worker lifecycleWorkerProvider = p
	var releaser lifecycleWorkerReleaser = p
	require.NotNil(t, worker)
	require.NotNil(t, releaser)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	policy := LifecyclePolicy{
		Subject:        "trades.noredis",
		Mode:           LifecycleModeObserve,
		RequiredGroups: []ConsumerGroupRequirement{{Name: "g1", Start: StartFromAllRetained}},
		Retention:      RetentionPolicy{MinAge: time.Millisecond},
		Capacity:       CapacityPolicy{HardMessages: 100},
		Reclaim:        ReclaimBudget{Interval: 2 * time.Second, BatchSize: 50, TimeBudget: time.Second},
	}.Normalize()
	require.NoError(t, p.EnsureLifecycle(ctx, policy))
	require.NoError(t, p.Publish(ctx, policy.Subject, []byte("evt-1"), &PublishOptions{OrderingKey: "k1"}))

	ownedCtx, acquired, err := worker.acquireLifecycleRound(ctx, policy, "local-owner")
	require.NoError(t, err)
	require.True(t, acquired)
	_, hasLease := lifecycleLease(ownedCtx, p, policy.Subject)
	require.True(t, hasLease)
	require.NoError(t, releaser.releaseLifecycleRound(ctx, policy, "local-owner"))

	fetchBefore := obs.offsetFetchCalls.Load()
	zeroBefore := obs.listOffsetsZeroCalls.Load()
	capSnap, err := worker.inspectLifecycleCapacity(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, LifecycleStatePartial, capSnap.State)
	require.NotNil(t, capSnap.RetainedMessages)
	require.Equal(t, int64(1), *capSnap.RetainedMessages)
	require.NotNil(t, capSnap.RetainedBytes)
	require.Equal(t, fetchBefore, obs.offsetFetchCalls.Load(), "轻量容量探测不得拉取消费组位点")
	require.Equal(t, zeroBefore, obs.listOffsetsZeroCalls.Load(), "轻量容量探测不得调用 ListOffsets(ts=0)")

	cObserve := newLifecycleController()
	defer cObserve.stop()
	cObserve.entries[policy.Subject] = &lifecycleEntry{policy: policy, provider: p}
	require.NoError(t, cObserve.runOnce(ctx, policy.Subject))
	require.NoError(t, cObserve.allowPublish(policy.Subject))

	enforcePolicy := policy
	enforcePolicy.Mode = LifecycleModeEnforce
	commitKafkaGroupToEnd(t, p.admin, "g1", p.topicForSubject(policy.Subject))
	time.Sleep(10 * time.Millisecond)

	cEnforce := newLifecycleController()
	defer cEnforce.stop()
	cEnforce.entries[enforcePolicy.Subject] = &lifecycleEntry{policy: enforcePolicy, provider: p}
	require.NoError(t, cEnforce.runOnce(ctx, enforcePolicy.Subject))
}

// TestKafkaLifecycle_OwnerRedisMultiInstanceLeaseAndStandbyCapacity 使用真实 Redis 与 kfake 验证
// 多实例单一 owner 续租互斥、standby 零 Kafka RPC 复用共享容量快照、安全释放与失租 fencing。
func TestKafkaLifecycle_OwnerRedisMultiInstanceLeaseAndStandbyCapacity(t *testing.T) {
	redisAddr := strings.TrimSpace(os.Getenv("CORE_TEST_REDIS_ADDR"))
	if redisAddr == "" {
		t.Skip("NOT_RUN: CORE_TEST_REDIS_ADDR")
	}

	cluster, obs := newKafkaLifecycleTestCluster(t)
	prefix := fmt.Sprintf("core:kafkalc:%d", time.Now().UnixNano())
	cfg := config.KafkaMQConfig{
		Brokers:            cluster.ListenAddrs(),
		Prefix:             prefix,
		DefaultPartitions:  2,
		ReplicationFactor:  1,
		OwnershipRedisAddr: redisAddr,
	}

	const instances = 5
	providers := make([]*KafkaProvider, instances)
	controllers := make([]*lifecycleController, instances)
	for i := 0; i < instances; i++ {
		providers[i] = connectTestKafkaProvider(t, cfg)
		controllers[i] = newLifecycleController()
		defer controllers[i].stop()
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r := NewRedisStreamProviderWithConfig(config.RedisStreamMQConfig{
			Addr:                 redisAddr,
			Prefix:               prefix,
			CommandPoolSize:      4,
			BlockingReadPoolSize: 1,
		})
		if err := r.Connect(ctx); err != nil {
			return
		}
		defer r.Close()
		var keys []string
		iter := r.client.Scan(ctx, 0, prefix+":*", 200).Iterator()
		for iter.Next(ctx) {
			keys = append(keys, iter.Val())
		}
		if len(keys) > 0 {
			_ = r.client.Del(ctx, keys...).Err()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	policy := LifecyclePolicy{
		Subject:        "fills.leased",
		Mode:           LifecycleModeEnforce,
		RequiredGroups: []ConsumerGroupRequirement{{Name: "positions", Start: StartFromAllRetained}},
		Capacity:       CapacityPolicy{HardMessages: 1000},
		Reclaim:        ReclaimBudget{Interval: 2 * time.Second, BatchSize: 100, TimeBudget: time.Second},
	}.Normalize()
	require.NoError(t, providers[0].EnsureLifecycle(ctx, policy))
	require.NoError(t, providers[0].Publish(ctx, policy.Subject, []byte("payload-1"), &PublishOptions{OrderingKey: "k1"}))

	for i := 0; i < instances; i++ {
		controllers[i].entries[policy.Subject] = &lifecycleEntry{policy: policy, provider: providers[i]}
	}

	// 1. 并发执行 2 轮 runOnce：每轮仅 1 个 owner 发起 Kafka OffsetFetch，其余 4 个 standby 零 Kafka RPC。
	for round := 1; round <= 2; round++ {
		fetchBefore := obs.offsetFetchCalls.Load()
		zeroBefore := obs.listOffsetsZeroCalls.Load()
		var wg sync.WaitGroup
		errs := make([]error, instances)
		for i := 0; i < instances; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = controllers[i].runOnce(ctx, policy.Subject)
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		require.Equal(t, int64(1), obs.offsetFetchCalls.Load()-fetchBefore, "第 %d 轮只应由唯一 owner 调用 OffsetFetch", round)
		if round == 2 {
			require.Zero(t, obs.listOffsetsZeroCalls.Load()-zeroBefore, "第 2 轮应复用时间戳缓存")
		}
		for i := 0; i < instances; i++ {
			require.NoError(t, controllers[i].allowPublish(policy.Subject), "owner 与 standby 均应获得新鲜容量快照")
		}
	}

	// 2. 单独验证第 2 轮 standby inspectLifecycleCapacity 为零 Kafka RPC。
	ownerKey := providers[0].kafkaLifecycleOwnerKey(providers[0].ownerRedis, policy.Subject)
	ownerID, err := providers[0].ownerRedis.client.Get(ctx, ownerKey).Result()
	require.NoError(t, err)
	standbyIdx := -1
	for i := 0; i < instances; i++ {
		if controllers[i].owner != ownerID {
			standbyIdx = i
			break
		}
	}
	require.NotEqual(t, -1, standbyIdx)
	fetchBefore := obs.offsetFetchCalls.Load()
	zeroBefore := obs.listOffsetsZeroCalls.Load()
	capSnap, err := providers[standbyIdx].inspectLifecycleCapacity(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, LifecycleStatePartial, capSnap.State)
	require.NotNil(t, capSnap.RetainedMessages)
	require.Equal(t, int64(1), *capSnap.RetainedMessages)
	require.Equal(t, fetchBefore, obs.offsetFetchCalls.Load())
	require.Equal(t, zeroBefore, obs.listOffsetsZeroCalls.Load())

	// 3. 释放仅允许当前 owner；旧 owner 不得删除新 owner 租约。
	require.NoError(t, providers[standbyIdx].releaseLifecycleRound(ctx, policy, controllers[standbyIdx].owner))
	stillHeld, err := providers[0].ownerRedis.client.Get(ctx, ownerKey).Result()
	require.NoError(t, err)
	require.Equal(t, ownerID, stillHeld, "非 owner release 不得删除现 owner 租约")

	require.NoError(t, providers[0].releaseLifecycleRound(ctx, policy, ownerID))
	ownedCtx, acquired, err := providers[standbyIdx].acquireLifecycleRound(ctx, policy, "replacement-owner")
	require.NoError(t, err)
	require.True(t, acquired)

	// 4. 失租 fencing：先推进消费组使存在可回收消息，再篡改 owner 键，ReclaimLifecycle 必须返回 errLifecycleOwnerLost 且不删消息。
	commitKafkaGroupToEnd(t, providers[0].admin, "positions", providers[0].topicForSubject(policy.Subject))
	snap, err := providers[standbyIdx].InspectLifecycle(ownedCtx, policy)
	require.NoError(t, err)
	require.NotEmpty(t, snap.SafeFrontier)
	require.NoError(t, providers[0].ownerRedis.client.Set(ctx, ownerKey, "hijacker-owner", 30*time.Second).Err())

	delBefore := obs.deleteRecordsCalls.Load()
	_, err = providers[standbyIdx].ReclaimLifecycle(ownedCtx, policy, snap)
	require.ErrorIs(t, err, errLifecycleOwnerLost)
	require.Equal(t, 1, lifecycleFailureReason(err))
	require.Equal(t, delBefore, obs.deleteRecordsCalls.Load(), "失租后不得向 broker 发送 DeleteRecords")
}
