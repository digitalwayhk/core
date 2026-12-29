// 本文件使用 franz-go 内置 kfake 多 broker 模拟集群确定性验证：
// - 默认自适应并发（MaxConcurrentFetches=0 -> franz-go -1）与 FetchMaxWait=500ms 消除 3+ broker 低流量饥饿；
// - 仅提供单一 seed 地址时仍自动发现并并发拉取全部多 broker 分区；
// - 显式 MaxConcurrentFetches=2 触发低流量第 3 broker 饥饿时，尾延迟被 FetchMaxWait 严格封顶，且环境变量设为 3 或 auto 可即时消除饥饿。
package mq

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type fetchWireObserver struct {
	mu        sync.Mutex
	seenNodes map[int32]int
	maxWaits  []int32
}

func newFetchWireObserver() *fetchWireObserver {
	return &fetchWireObserver{
		seenNodes: make(map[int32]int),
	}
}

func (o *fetchWireObserver) record(node int32, maxWaitMillis int32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if node >= 0 {
		o.seenNodes[node]++
	}
	o.maxWaits = append(o.maxWaits, maxWaitMillis)
}

func (o *fetchWireObserver) uniqueNodes() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.seenNodes)
}

func (o *fetchWireObserver) seenNodeSet() map[int32]bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[int32]bool, len(o.seenNodes))
	for node := range o.seenNodes {
		out[node] = true
	}
	return out
}

func (o *fetchWireObserver) maxWaitsSnapshot() []int32 {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]int32, len(o.maxWaits))
	copy(out, o.maxWaits)
	return out
}

func clearKafkaFetchEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envKafkaFetchMaxBytes, "")
	t.Setenv(envKafkaFetchMaxPartitionBytes, "")
	t.Setenv(envKafkaFetchMaxWait, "")
	t.Setenv(envKafkaMaxConcurrentFetches, "")
}

func newMultiBrokerFetchTestCluster(t *testing.T, numBrokers int, topic string) (*kfake.Cluster, *fetchWireObserver) {
	t.Helper()
	cluster, err := kfake.NewCluster(
		kfake.NumBrokers(numBrokers),
		kfake.AllowAutoTopicCreation(),
		kfake.SeedTopics(int32(numBrokers), topic),
	)
	require.NoError(t, err)
	t.Cleanup(cluster.Close)

	// kfake 默认随机分配 partition leader，显式固定分区 p -> broker p 以保证 100% 确定性。
	for p := int32(0); p < int32(numBrokers); p++ {
		require.NoError(t, cluster.MoveTopicPartition(topic, p, p))
	}

	obs := newFetchWireObserver()
	cluster.ControlKey(int16(kmsg.Fetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		if freq, ok := req.(*kmsg.FetchRequest); ok {
			obs.record(cluster.CurrentNode(), freq.MaxWaitMillis)
		}
		return nil, nil, false
	})
	return cluster, obs
}

func newTestPartitionProducer(t *testing.T, brokers []string) *kgo.Client {
	t.Helper()
	prod, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
	)
	require.NoError(t, err)
	t.Cleanup(prod.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, prod.Ping(ctx))
	return prod
}

func produceToPartition(t *testing.T, prod *kgo.Client, topic string, partition int32, key, val string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := &kgo.Record{
		Topic:     topic,
		Partition: partition,
		Key:       []byte(key),
		Value:     []byte(val),
	}
	require.NoError(t, prod.ProduceSync(ctx, rec).FirstErr())
}

func connectTestKafkaProvider(t *testing.T, cfg config.KafkaMQConfig) *KafkaProvider {
	t.Helper()
	p, err := NewKafkaProviderWithConfig("kafka", cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, p.Connect(ctx))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

type timedDelivery struct {
	payload string
	at      time.Time
}

func TestKafkaConsumer_ThreeBrokerDefaultEliminatesStarvation(t *testing.T) {
	clearKafkaFetchEnv(t)

	const (
		numBrokers = 3
		prefix     = "fetch3"
		subject    = "orders.events"
		topic      = prefix + "." + subject
	)
	cluster, obs := newMultiBrokerFetchTestCluster(t, numBrokers, topic)
	p := connectTestKafkaProvider(t, config.KafkaMQConfig{
		Brokers: cluster.ListenAddrs(),
		Prefix:  prefix,
	})
	prod := newTestPartitionProducer(t, cluster.ListenAddrs())

	delivered := make(chan timedDelivery, numBrokers)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stop, err := p.SubscribeReliable(ctx, subject, ReliableSubscribeOptions{
		Group:          "grp-default-3",
		SharedKeys:     true,
		KeyConcurrency: 4,
	}, func(msg *Message) error {
		delivered <- timedDelivery{payload: string(msg.Data), at: time.Now()}
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(stop)

	require.Eventually(t, func() bool {
		return obs.uniqueNodes() == numBrokers
	}, 5*time.Second, 10*time.Millisecond)

	waits := obs.maxWaitsSnapshot()
	require.NotEmpty(t, waits)
	for _, w := range waits {
		require.Equal(t, int32(500), w, "默认 FetchMaxWait 应为 500ms")
	}

	for part := int32(0); part < numBrokers; part++ {
		if part > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		payload := fmt.Sprintf("p%d", part)
		sentAt := time.Now()
		produceToPartition(t, prod, topic, part, payload, payload)

		select {
		case got := <-delivered:
			require.Equal(t, payload, got.payload)
			require.Less(t, got.at.Sub(sentAt), 300*time.Millisecond, "partition=%d 不应出现低流量饥饿延迟", part)
		case <-time.After(2 * time.Second):
			t.Fatalf("partition=%d 消息投递超时", part)
		}
	}
}

func TestKafkaConsumer_SingleSeedMultiBrokerAdaptsAutomatically(t *testing.T) {
	clearKafkaFetchEnv(t)

	const (
		numBrokers = 5
		prefix     = "fetch5"
		subject    = "positions.events"
		topic      = prefix + "." + subject
	)
	cluster, obs := newMultiBrokerFetchTestCluster(t, numBrokers, topic)
	singleSeed := []string{cluster.ListenAddrs()[0]}
	p := connectTestKafkaProvider(t, config.KafkaMQConfig{
		Brokers: singleSeed,
		Prefix:  prefix,
	})
	prod := newTestPartitionProducer(t, singleSeed)

	delivered := make(chan timedDelivery, numBrokers)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stop, err := p.SubscribeSharedKeyBatchReliable(ctx, subject, ReliableSubscribeOptions{
		Group:          "grp-single-seed-5",
		SharedKeys:     true,
		KeyConcurrency: 4,
	}, 4, func(_ context.Context, _ string, msgs []*Message) error {
		now := time.Now()
		for _, msg := range msgs {
			delivered <- timedDelivery{payload: string(msg.Data), at: now}
		}
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(stop)

	require.Eventually(t, func() bool {
		return obs.uniqueNodes() == numBrokers
	}, 5*time.Second, 10*time.Millisecond)

	for part := int32(0); part < numBrokers; part++ {
		if part > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		payload := fmt.Sprintf("b%d", part)
		sentAt := time.Now()
		produceToPartition(t, prod, topic, part, payload, payload)

		select {
		case got := <-delivered:
			require.Equal(t, payload, got.payload)
			require.Less(t, got.at.Sub(sentAt), 300*time.Millisecond, "single-seed partition=%d 不应发生饥饿", part)
		case <-time.After(2 * time.Second):
			t.Fatalf("single-seed partition=%d 消息投递超时", part)
		}
	}
}

func TestKafkaConsumer_ExplicitConcurrencyCapStarvationBoundedByFetchMaxWait(t *testing.T) {
	t.Run("explicit cap 2 starves third broker bounded by fetchMaxWait", func(t *testing.T) {
		clearKafkaFetchEnv(t)

		const (
			numBrokers = 3
			prefix     = "fetchcap2"
			subject    = "cap.events"
			topic      = prefix + "." + subject
			maxWait    = 1200 * time.Millisecond
		)
		cluster, obs := newMultiBrokerFetchTestCluster(t, numBrokers, topic)
		p := connectTestKafkaProvider(t, config.KafkaMQConfig{
			Brokers:              cluster.ListenAddrs(),
			Prefix:               prefix,
			MaxConcurrentFetches: 2,
			FetchMaxWait:         maxWait,
		})
		prod := newTestPartitionProducer(t, cluster.ListenAddrs())

		delivered := make(chan timedDelivery, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stop, err := p.SubscribeReliable(ctx, subject, ReliableSubscribeOptions{
			Group:          "grp-cap-2",
			SharedKeys:     true,
			KeyConcurrency: 4,
		}, func(msg *Message) error {
			delivered <- timedDelivery{payload: string(msg.Data), at: time.Now()}
			return nil
		})
		require.NoError(t, err)
		t.Cleanup(stop)

		require.Eventually(t, func() bool {
			return obs.uniqueNodes() == 2
		}, 5*time.Second, 5*time.Millisecond)

		time.Sleep(150 * time.Millisecond)
		require.Equal(t, 2, obs.uniqueNodes(), "显式上限 2 应阻止第 3 个 broker 立即发出 FetchRequest")

		seen := obs.seenNodeSet()
		starvedPart := int32(-1)
		for part := int32(0); part < numBrokers; part++ {
			if !seen[part] {
				starvedPart = part
				break
			}
		}
		require.NotEqual(t, int32(-1), starvedPart)

		sentAt := time.Now()
		produceToPartition(t, prod, topic, starvedPart, "starved", "starved")

		select {
		case got := <-delivered:
			latency := got.at.Sub(sentAt)
			require.Equal(t, "starved", got.payload)
			require.GreaterOrEqual(t, latency, 500*time.Millisecond, "显式上限 2 应确定性复现第 3 broker 饥饿等待")
			require.Less(t, latency, 2*time.Second, "饥饿尾延迟应被 FetchMaxWait=1200ms 封顶而非 5s")
		case <-time.After(4 * time.Second):
			t.Fatalf("starved partition=%d 消息投递超时", starvedPart)
		}

		require.Contains(t, obs.maxWaitsSnapshot(), int32(maxWait.Milliseconds()))
	})

	t.Run("env override 3 and auto eliminate starvation on capped config", func(t *testing.T) {
		for _, envVal := range []string{"3", "auto"} {
			t.Run("env_"+envVal, func(t *testing.T) {
				clearKafkaFetchEnv(t)
				t.Setenv(envKafkaMaxConcurrentFetches, envVal)

				const numBrokers = 3
				prefix := "fetchenv-" + envVal
				const subject = "env.events"
				topic := prefix + "." + subject

				cluster, obs := newMultiBrokerFetchTestCluster(t, numBrokers, topic)
				p := connectTestKafkaProvider(t, config.KafkaMQConfig{
					Brokers:              cluster.ListenAddrs(),
					Prefix:               prefix,
					MaxConcurrentFetches: 2,
					FetchMaxWait:         2 * time.Second,
				})
				prod := newTestPartitionProducer(t, cluster.ListenAddrs())

				delivered := make(chan timedDelivery, numBrokers)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				stop, err := p.SubscribeReliable(ctx, subject, ReliableSubscribeOptions{
					Group:          "grp-env-" + envVal,
					SharedKeys:     true,
					KeyConcurrency: 4,
				}, func(msg *Message) error {
					delivered <- timedDelivery{payload: string(msg.Data), at: time.Now()}
					return nil
				})
				require.NoError(t, err)
				t.Cleanup(stop)

				require.Eventually(t, func() bool {
					return obs.uniqueNodes() == numBrokers
				}, 5*time.Second, 10*time.Millisecond)

				for part := int32(0); part < numBrokers; part++ {
					if part > 0 {
						time.Sleep(50 * time.Millisecond)
					}
					payload := fmt.Sprintf("e-%s-p%d", envVal, part)
					sentAt := time.Now()
					produceToPartition(t, prod, topic, part, payload, payload)

					select {
					case got := <-delivered:
						require.Equal(t, payload, got.payload)
						require.Less(t, got.at.Sub(sentAt), 300*time.Millisecond, "env=%s partition=%d 不应发生饥饿", envVal, part)
					case <-time.After(2 * time.Second):
						t.Fatalf("env=%s partition=%d 消息投递超时", envVal, part)
					}
				}
			})
		}
	})
}
