// 本文件提供 Redis 生命周期扫描前的跨周期租约与轻量容量读取。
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

func (r *RedisStreamProvider) releaseLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) error {
	return redisOwnerReleaseScript.Run(ctx, r.client, []string{r.lifecycleOwnerKey(policy.Subject)}, owner).Err()
}

func (r *RedisStreamProvider) acquireLifecycleRound(ctx context.Context, policy LifecyclePolicy, owner string) (context.Context, bool, error) {
	if r == nil || r.client == nil {
		return ctx, false, ErrNotConnected
	}
	key := r.lifecycleOwnerKey(policy.Subject)
	current, err := r.client.Get(ctx, key).Result()
	if err != nil && err != redis.Nil {
		return ctx, false, err
	}
	if err == nil && current != owner {
		return ctx, false, nil
	}
	acquired := 0
	if err == redis.Nil {
		ok, acquireErr := r.client.SetNX(ctx, key, owner, lifecycleWorkerLeaseTTL(policy)).Result()
		err = acquireErr
		if ok {
			acquired = 1
		}
	} else {
		// GET 仅过滤 standby；续约仍原子复核，不能依赖前一个读操作的结果。
		acquired, err = redisOwnerRefreshScript.Run(ctx, r.client, []string{key}, owner, lifecycleWorkerLeaseTTL(policy).Milliseconds()).Int()
	}
	if err != nil || acquired != 1 {
		return ctx, false, err
	}
	lease := lifecycleRoundLease{provider: r, subject: policy.Subject, owner: owner}
	return context.WithValue(ctx, lifecycleRoundKey{}, lease), true, nil
}

func (r *RedisStreamProvider) inspectLifecycleCapacity(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
	if r == nil || r.client == nil {
		return LifecycleSnapshot{}, ErrNotConnected
	}
	if policy.Reclaim.Interval > 0 && strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_LIFECYCLE_SNAPSHOT")) != "1" {
		if snapshot, ok := r.readCachedLifecycleCapacity(ctx, policy); ok {
			return snapshot, nil
		}
	}
	// 快照缺失或过期时 fail-closed 回退到直接探测。XLEN 对不存在的 key 返回零，必须另行确认类型和策略。
	pipe := r.client.Pipeline()
	kind := pipe.Type(ctx, r.streamKey(policy.Subject))
	fingerprint := pipe.HGet(ctx, r.lifecycleMetaKey(policy.Subject), "fingerprint")
	count := pipe.XLen(ctx, r.streamKey(policy.Subject))
	size := pipe.MemoryUsage(ctx, r.streamKey(policy.Subject))
	if _, err := pipe.Exec(ctx); err != nil {
		return LifecycleSnapshot{}, err
	}
	if kind.Val() != "stream" {
		return LifecycleSnapshot{}, ErrLifecycleStateUncertain
	}
	if fingerprint.Val() != policy.Fingerprint() {
		return LifecycleSnapshot{}, fmt.Errorf("%w: capacity fingerprint", ErrLifecyclePolicyConflict)
	}
	retained, bytes := count.Val(), size.Val()
	return LifecycleSnapshot{Subject: policy.Subject, PolicyFingerprint: policy.Fingerprint(), ObservedAt: time.Now(), State: LifecycleStatePartial, RetainedMessages: &retained, RetainedBytes: &bytes}, nil
}

func (r *RedisStreamProvider) readCachedLifecycleCapacity(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, bool) {
	snapKey := r.lifecycleCapacitySnapshotKey(policy.Subject)
	pipe := r.client.Pipeline()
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
	if (len(parts) != 3 && len(parts) != 4) || parts[0] != policy.Fingerprint() {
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
	// 4 段新格式由 owner 以 4*Interval 写入；3 段旧格式（滚动升级中的旧 owner）以 2*Interval 写入。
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
		// 超过新鲜度预算：回退到直接探测（fail-closed），不把陈旧值交给发布闸门。
		return LifecycleSnapshot{}, false
	}
	return LifecycleSnapshot{
		Subject:           policy.Subject,
		PolicyFingerprint: policy.Fingerprint(),
		ObservedAt:        time.Now().Add(-age),
		State:             LifecycleStatePartial,
		RetainedMessages:  &retained,
		RetainedBytes:     &bytes,
	}, true
}
