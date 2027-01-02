// 本文件提供 KafkaProvider 生命周期扫描前的跨实例租约协调与轻量容量读取。
// 当配置 ownerRedis 时复用 Redis 租约脚本与共享容量快照实现单一 owner 扫描、standby 零 Kafka RPC；
// 未配置 ownerRedis 时优雅降级为本实例直接获得轮次租约并执行轻量 Kafka 偏移量容量探测。
package mq

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func (p *KafkaProvider) kafkaLifecycleOwnerKey(r *RedisStreamProvider, subject string) string {
	return r.prefix + ":kafka:lifecycle:" + redisLifecycleSubjectHash(subject) + ":owner"
}

func (p *KafkaProvider) kafkaLifecycleCapacitySnapshotKey(r *RedisStreamProvider, subject string) string {
	return r.prefix + ":kafka:lifecycle:" + redisLifecycleSubjectHash(subject) + ":capacity"
}

func (p *KafkaProvider) releaseLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) error {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if ownerRedis == nil || ownerRedis.client == nil {
		return nil
	}
	return redisOwnerReleaseScript.Run(ctx, ownerRedis.client, []string{p.kafkaLifecycleOwnerKey(ownerRedis, policy.Subject)}, owner).Err()
}

func (p *KafkaProvider) acquireLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) (context.Context, bool, error) {
	if p == nil {
		return ctx, false, ErrNotConnected
	}
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed || adm == nil {
		return ctx, false, ErrNotConnected
	}
	policy = policy.Normalize()
	if ownerRedis == nil {
		lease := lifecycleRoundLease{provider: p, subject: policy.Subject, owner: owner}
		return context.WithValue(ctx, lifecycleRoundKey{}, lease), true, nil
	}
	if ownerRedis.client == nil {
		return ctx, false, ErrNotConnected
	}

	key := p.kafkaLifecycleOwnerKey(ownerRedis, policy.Subject)
	current, err := ownerRedis.client.Get(ctx, key).Result()
	if err != nil && err != redis.Nil {
		return ctx, false, err
	}
	if err == nil && current != owner {
		return ctx, false, nil
	}
	acquired := 0
	if err == redis.Nil {
		ok, acquireErr := ownerRedis.client.SetNX(ctx, key, owner, lifecycleWorkerLeaseTTL(policy)).Result()
		err = acquireErr
		if ok {
			acquired = 1
		}
	} else {
		// GET 仅过滤 standby；续约仍原子复核，不能依赖前一个读操作的结果。
		acquired, err = redisOwnerRefreshScript.Run(ctx, ownerRedis.client, []string{key}, owner, lifecycleWorkerLeaseTTL(policy).Milliseconds()).Int()
	}
	if err != nil || acquired != 1 {
		return ctx, false, err
	}
	lease := lifecycleRoundLease{provider: p, subject: policy.Subject, owner: owner}
	return context.WithValue(ctx, lifecycleRoundKey{}, lease), true, nil
}

func (p *KafkaProvider) inspectLifecycleCapacity(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
	if p == nil {
		return LifecycleSnapshot{}, ErrNotConnected
	}
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed || adm == nil {
		return LifecycleSnapshot{}, ErrNotConnected
	}
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return LifecycleSnapshot{}, err
	}
	fp := policy.Fingerprint()
	p.lifecycleMu.RLock()
	if existing, ok := p.policies[policy.Subject]; ok && existing.Fingerprint() != fp {
		p.lifecycleMu.RUnlock()
		return LifecycleSnapshot{}, fmt.Errorf("%w: subject %q", ErrLifecyclePolicyConflict, policy.Subject)
	}
	p.lifecycleMu.RUnlock()

	if ownerRedis != nil && ownerRedis.client != nil &&
		policy.Reclaim.Interval > 0 &&
		strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_LIFECYCLE_SNAPSHOT")) != "1" {
		if snapshot, ok := p.readCachedKafkaLifecycleCapacity(ctx, ownerRedis, policy, fp); ok {
			return snapshot, nil
		}
	}

	// 快照缺失、过期或未配置 ownerRedis 时，回退到轻量 Kafka 偏移量容量探测（不拉消费组位点，不调 ListOffsetsAfterMilli(0)）。
	topic := p.topicForSubject(policy.Subject)
	starts, err := adm.ListStartOffsets(ctx, topic)
	if err != nil {
		return LifecycleSnapshot{}, err
	}
	ends, err := adm.ListEndOffsets(ctx, topic)
	if err != nil {
		return LifecycleSnapshot{}, err
	}
	retained, partitions, err := kafkaTopicOffsetBounds(starts[topic], ends[topic])
	if err != nil {
		return LifecycleSnapshot{}, err
	}
	bytes := p.kafkaRetainedBytes(ctx, topic, partitions)
	return LifecycleSnapshot{
		Subject:           policy.Subject,
		PolicyFingerprint: fp,
		ObservedAt:        time.Now(),
		State:             LifecycleStatePartial,
		RetainedMessages:  &retained,
		RetainedBytes:     &bytes,
	}, nil
}

func (p *KafkaProvider) readCachedKafkaLifecycleCapacity(
	ctx context.Context,
	ownerRedis *RedisStreamProvider,
	policy LifecyclePolicy,
	fingerprint string,
) (LifecycleSnapshot, bool) {
	snapKey := p.kafkaLifecycleCapacitySnapshotKey(ownerRedis, policy.Subject)
	pipe := ownerRedis.client.Pipeline()
	valCmd := pipe.Get(ctx, snapKey)
	ttlCmd := pipe.PTTL(ctx, snapKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return LifecycleSnapshot{}, false
	}
	raw, err := valCmd.Result()
	if err != nil {
		return LifecycleSnapshot{}, false
	}
	remaining, err := ttlCmd.Result()
	if err != nil || remaining <= 0 {
		return LifecycleSnapshot{}, false
	}
	parts := strings.Split(raw, "|")
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != fingerprint {
		return LifecycleSnapshot{}, false
	}
	retained, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || retained < 0 {
		return LifecycleSnapshot{}, false
	}
	bytes, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || bytes < 0 {
		return LifecycleSnapshot{}, false
	}
	// 年龄 = 写入时的总 TTL - 剩余 PTTL，只依赖 Redis 单一时钟，避免 owner/standby 主机时钟偏差。
	total := lifecycleSnapshotFreshness(policy.Reclaim.Interval)
	if len(parts) == 4 {
		if _, err := strconv.ParseInt(parts[3], 10, 64); err != nil {
			return LifecycleSnapshot{}, false
		}
		total = lifecycleSnapshotTTL(policy.Reclaim.Interval)
	}
	age := total - remaining
	if age < 0 {
		age = 0
	}
	if age > lifecycleSnapshotFreshness(policy.Reclaim.Interval) {
		return LifecycleSnapshot{}, false
	}
	return LifecycleSnapshot{
		Subject:           policy.Subject,
		PolicyFingerprint: fingerprint,
		ObservedAt:        time.Now().Add(-age),
		State:             LifecycleStatePartial,
		RetainedMessages:  &retained,
		RetainedBytes:     &bytes,
	}, true
}
