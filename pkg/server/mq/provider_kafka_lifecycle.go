// 本文件实现 KafkaProvider 的统一消息生命周期能力（Topic 创建与策略冻结、偏移量/容量/组滞后观测、安全有界回收）。
package mq

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
)

var kafkaLifecycleOwnerSequence atomic.Uint64

// kafkaOldestTimestampEntry 缓存某个分区当前 startOffset 对应的首条消息时间戳，
// 避免每轮 InspectLifecycle 重复调用 ListOffsetsAfterMilli(0) 与未到期的 cutoff 查询。
type kafkaOldestTimestampEntry struct {
	startOffset int64
	firstOffset int64
	timestampMs int64
}

func (p *KafkaProvider) LifecycleCapabilities() LifecycleCapabilities {
	return LifecycleCapabilities{
		PublishAck:       PublishAckBrokerPersisted,
		RequiredGroups:   true,
		NoRequiredGroups: true,
		Retry:            true,
		DeadLetter:       true,
		SafeReclaim:      true,
		RetainedMessages: true,
		RetainedBytes:    true,
		Pending:          true,
		Lag:              true,
		OldestAge:        true,
	}
}

func (p *KafkaProvider) EnsureLifecycle(ctx context.Context, policy LifecyclePolicy) error {
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	p.mu.RUnlock()
	if closed || adm == nil {
		return ErrNotConnected
	}
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return err
	}
	fp := policy.Fingerprint()
	p.lifecycleMu.Lock()
	if p.policies == nil {
		p.policies = make(map[string]LifecyclePolicy)
	}
	if existing, ok := p.policies[policy.Subject]; ok && existing.Fingerprint() != fp {
		p.lifecycleMu.Unlock()
		return fmt.Errorf("%w: subject %q conflicts with declared lifecycle", ErrLifecyclePolicyConflict, policy.Subject)
	}
	p.policies[policy.Subject] = policy
	p.lifecycleMu.Unlock()

	topic := p.topicForSubject(policy.Subject)
	cleanup := "delete"
	segBytes := "67108864"
	// policy.Retention.MinAge 是 Core 安全回收前的最小保留下限，由 ReclaimLifecycle 执行；
	// 不得覆写 broker topic（含 DLQ）自身的 retention.ms，避免与集群保留上限或人工策略冲突。
	configs := map[string]*string{
		"cleanup.policy": &cleanup,
		"segment.bytes":  &segBytes,
	}
	if err := p.ensureTopic(ctx, topic, configs); err != nil {
		return err
	}
	if dlq := strings.TrimSpace(policy.Retry.DeadLetterSubject); dlq != "" {
		if err := p.ensureTopic(ctx, p.topicForSubject(dlq), configs); err != nil {
			return err
		}
	}

	// 若策略声明了 StartFromNew 且消费组尚无位点记录，则从当前末尾初始化该组游标。
	var startNewGroups []ConsumerGroupRequirement
	for _, g := range policy.RequiredGroups {
		if g.Start == StartFromNew {
			startNewGroups = append(startNewGroups, g)
		}
	}
	if len(startNewGroups) > 0 {
		ends, err := adm.ListEndOffsets(ctx, topic)
		if err == nil {
			for _, g := range startNewGroups {
				committed, ferr := adm.FetchOffsetsForTopics(ctx, g.Name, topic)
				if ferr != nil {
					continue
				}
				needsInit := true
				committed.Each(func(o kadm.OffsetResponse) {
					if o.Offset.At >= 0 {
						needsInit = false
					}
				})
				if needsInit {
					if tmap := ends[topic]; len(tmap) > 0 {
						_, _ = adm.CommitOffsets(ctx, g.Name, ends.Offsets())
					}
				}
			}
		}
	}
	return nil
}

func (p *KafkaProvider) cachedLogDirs(ctx context.Context) kadm.DescribedAllLogDirs {
	p.logDirsMu.Lock()
	if !p.logDirsAt.IsZero() && time.Since(p.logDirsAt) <= 1500*time.Millisecond && p.logDirs != nil {
		cached := p.logDirs
		p.logDirsMu.Unlock()
		return cached
	}
	p.logDirsMu.Unlock()

	v, err, _ := p.logDirGroup.Do("all-log-dirs", func() (any, error) {
		p.mu.RLock()
		adm := p.admin
		p.mu.RUnlock()
		if adm == nil {
			return nil, ErrNotConnected
		}
		dirs, err := adm.DescribeAllLogDirs(ctx, nil)
		if err != nil {
			return nil, err
		}
		p.logDirsMu.Lock()
		p.logDirs = dirs
		p.logDirsAt = time.Now()
		p.logDirsMu.Unlock()
		return dirs, nil
	})
	if err != nil || v == nil {
		return nil
	}
	return v.(kadm.DescribedAllLogDirs)
}

func kafkaTopicOffsetBounds(topicStarts, topicEnds map[int32]kadm.ListedOffset) (int64, []int32, error) {
	var retainedMsgs int64
	sawErr := false
	partitions := make([]int32, 0, len(topicEnds))
	for part, endOff := range topicEnds {
		if endOff.Err != nil {
			sawErr = true
			continue
		}
		startOff := topicStarts[part]
		if startOff.Err != nil {
			sawErr = true
			continue
		}
		partitions = append(partitions, part)
		if endOff.Offset > startOff.Offset {
			retainedMsgs += endOff.Offset - startOff.Offset
		}
	}
	sort.Slice(partitions, func(i, j int) bool { return partitions[i] < partitions[j] })
	if len(partitions) == 0 && sawErr {
		return 0, nil, fmt.Errorf("%w: kafka partition offsets unavailable", ErrLifecycleStateUncertain)
	}
	return retainedMsgs, partitions, nil
}

func (p *KafkaProvider) kafkaRetainedBytes(ctx context.Context, topic string, partitions []int32) int64 {
	var retainedBytes int64
	dirs := p.cachedLogDirs(ctx)
	for _, bdir := range dirs {
		for _, d := range bdir {
			if d.Err != nil {
				continue
			}
			for _, part := range partitions {
				if pinfo, ok := d.Topics.Lookup(topic, part); ok && pinfo.Size > 0 {
					retainedBytes += pinfo.Size
				}
			}
		}
	}
	// Divide replica multiplication or report 0 gracefully when empty
	if rf := int64(p.effectiveReplicationFactor()); rf > 1 && retainedBytes > 0 {
		retainedBytes = retainedBytes / rf
	}
	return retainedBytes
}

func (p *KafkaProvider) invalidateOldestTs(topic string, partitions ...int32) {
	p.oldestTsMu.Lock()
	defer p.oldestTsMu.Unlock()
	if p.oldestTs == nil {
		return
	}
	if len(partitions) == 0 {
		delete(p.oldestTs, topic)
		return
	}
	byPart := p.oldestTs[topic]
	if byPart == nil {
		return
	}
	for _, part := range partitions {
		delete(byPart, part)
	}
	if len(byPart) == 0 {
		delete(p.oldestTs, topic)
	}
}

func (p *KafkaProvider) resolveOldestAge(
	ctx context.Context,
	adm *kadm.Client,
	topic string,
	partitions []int32,
	topicStarts, topicEnds map[int32]kadm.ListedOffset,
	retainedMsgs int64,
) time.Duration {
	if retainedMsgs <= 0 {
		p.invalidateOldestTs(topic)
		return 0
	}

	nonEmpty := make(map[int32]struct{}, len(partitions))
	for _, part := range partitions {
		if topicEnds[part].Offset > topicStarts[part].Offset {
			nonEmpty[part] = struct{}{}
		}
	}
	if len(nonEmpty) == 0 {
		p.invalidateOldestTs(topic)
		return 0
	}

	needLookup := false
	p.oldestTsMu.Lock()
	if p.oldestTs == nil {
		p.oldestTs = make(map[string]map[int32]kafkaOldestTimestampEntry)
	}
	byPart := p.oldestTs[topic]
	for part := range byPart {
		if _, ok := nonEmpty[part]; !ok {
			delete(byPart, part)
		}
	}
	for part := range nonEmpty {
		startOff := topicStarts[part]
		if startOff.Timestamp > 0 {
			if byPart == nil {
				byPart = make(map[int32]kafkaOldestTimestampEntry, len(nonEmpty))
				p.oldestTs[topic] = byPart
			}
			byPart[part] = kafkaOldestTimestampEntry{
				startOffset: startOff.Offset,
				firstOffset: startOff.Offset,
				timestampMs: startOff.Timestamp,
			}
			continue
		}
		if entry, ok := byPart[part]; !ok || entry.startOffset != startOff.Offset {
			needLookup = true
		}
	}
	p.oldestTsMu.Unlock()

	if needLookup {
		minTsResp, tsErr := adm.ListOffsetsAfterMilli(ctx, 0, topic)
		if tsErr == nil {
			p.oldestTsMu.Lock()
			if p.oldestTs == nil {
				p.oldestTs = make(map[string]map[int32]kafkaOldestTimestampEntry)
			}
			byPart = p.oldestTs[topic]
			if byPart == nil {
				byPart = make(map[int32]kafkaOldestTimestampEntry, len(nonEmpty))
				p.oldestTs[topic] = byPart
			}
			for part := range nonEmpty {
				startAt := topicStarts[part].Offset
				if entry, ok := byPart[part]; ok && entry.startOffset == startAt {
					continue
				}
				lo, ok := minTsResp.Lookup(topic, part)
				if !ok || lo.Err != nil || lo.Offset < 0 {
					continue
				}
				ts := lo.Timestamp
				if ts < 0 {
					ts = 0
				}
				byPart[part] = kafkaOldestTimestampEntry{
					startOffset: startAt,
					firstOffset: lo.Offset,
					timestampMs: ts,
				}
			}
			p.oldestTsMu.Unlock()
		}
	}

	var minTs int64
	p.oldestTsMu.Lock()
	byPart = p.oldestTs[topic]
	for part := range nonEmpty {
		if entry, ok := byPart[part]; ok && entry.startOffset == topicStarts[part].Offset && entry.timestampMs > 0 {
			if minTs == 0 || entry.timestampMs < minTs {
				minTs = entry.timestampMs
			}
		}
	}
	p.oldestTsMu.Unlock()
	if minTs <= 0 {
		return 0
	}
	if age := time.Since(time.UnixMilli(minTs)); age > 0 {
		return age
	}
	return 0
}

func (p *KafkaProvider) InspectLifecycle(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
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

	topic := p.topicForSubject(policy.Subject)
	starts, err := adm.ListStartOffsets(ctx, topic)
	if err != nil {
		return LifecycleSnapshot{}, err
	}
	ends, err := adm.ListEndOffsets(ctx, topic)
	if err != nil {
		return LifecycleSnapshot{}, err
	}

	topicStarts := starts[topic]
	topicEnds := ends[topic]
	retainedMsgs, partitions, err := kafkaTopicOffsetBounds(topicStarts, topicEnds)
	if err != nil {
		return LifecycleSnapshot{}, err
	}
	retainedBytes := p.kafkaRetainedBytes(ctx, topic, partitions)

	var totalPending int64
	var totalBacklog int64
	groupSnapshots := make([]ConsumerGroupSnapshot, 0, len(policy.RequiredGroups))
	minGroupCommitted := make(map[int32]int64, len(partitions))
	for _, part := range partitions {
		endAt := topicEnds[part].Offset
		minGroupCommitted[part] = endAt
	}

	for _, reqGroup := range policy.RequiredGroups {
		committedResp, ferr := adm.FetchOffsetsForTopics(ctx, reqGroup.Name, topic)
		if ferr != nil {
			return LifecycleSnapshot{}, ferr
		}
		var groupLag int64
		var groupCompleted int64
		for _, part := range partitions {
			startAt := topicStarts[part].Offset
			endAt := topicEnds[part].Offset
			committedAt := startAt
			if c, ok := committedResp.Lookup(topic, part); ok && c.Err == nil && c.At > startAt {
				committedAt = c.At
			}
			if committedAt > endAt {
				committedAt = endAt
			}
			lag := max(int64(0), endAt-committedAt)
			groupLag += lag
			groupCompleted += committedAt
			if committedAt < minGroupCommitted[part] {
				minGroupCommitted[part] = committedAt
			}
		}
		if groupLag > totalBacklog {
			totalBacklog = groupLag
		}
		zeroPending := int64(0)
		groupSnapshots = append(groupSnapshots, ConsumerGroupSnapshot{
			Name:              reqGroup.Name,
			State:             LifecycleStateOK,
			Pending:           &zeroPending,
			Lag:               &groupLag,
			CompletedFrontier: strconv.FormatInt(groupCompleted, 10),
		})
	}

	safeFrontier := ""
	if len(policy.RequiredGroups) > 0 {
		hasReclaimable := false
		parts := make([]string, 0, len(partitions))
		for _, part := range partitions {
			startAt := topicStarts[part].Offset
			safeAt := minGroupCommitted[part]
			if safeAt > startAt {
				hasReclaimable = true
			}
			parts = append(parts, fmt.Sprintf("%d:%d", part, safeAt))
		}
		if hasReclaimable {
			safeFrontier = strings.Join(parts, ",")
		}
	} else if retainedMsgs > 0 {
		safeFrontier = "retained:" + strconv.FormatInt(retainedMsgs, 10)
	}

	oldestAge := p.resolveOldestAge(ctx, adm, topic, partitions, topicStarts, topicEnds, retainedMsgs)
	observedAt := time.Now()
	if _, coordinated := lifecycleLease(ctx, p, policy.Subject); coordinated &&
		ownerRedis != nil && ownerRedis.client != nil &&
		policy.Reclaim.Interval >= time.Millisecond &&
		strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_LIFECYCLE_SNAPSHOT")) != "1" {
		snapshotTTL := lifecycleSnapshotTTL(policy.Reclaim.Interval)
		payload := fmt.Sprintf("%s|%d|%d|%d", fp, retainedMsgs, retainedBytes, observedAt.UnixMilli())
		_ = ownerRedis.client.Set(ctx, p.kafkaLifecycleCapacitySnapshotKey(ownerRedis, policy.Subject), payload, snapshotTTL).Err()
	}

	return LifecycleSnapshot{
		Subject:           policy.Subject,
		PolicyFingerprint: fp,
		ObservedAt:        observedAt,
		State:             LifecycleStateOK,
		RetainedMessages:  &retainedMsgs,
		RetainedBytes:     &retainedBytes,
		BacklogMessages:   &totalBacklog,
		PendingMessages:   &totalPending,
		OldestAge:         &oldestAge,
		SafeFrontier:      safeFrontier,
		Groups:            groupSnapshots,
	}, nil
}

func (p *KafkaProvider) checkKafkaLifecycleOwner(ctx context.Context, ownerRedis *RedisStreamProvider, ownerKey, activeOwner string) error {
	if ownerRedis == nil || ownerRedis.client == nil {
		return nil
	}
	ok, err := redisOwnerCheckScript.Run(ctx, ownerRedis.client, []string{ownerKey}, activeOwner).Int()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if ok != 1 {
		return errLifecycleOwnerLost
	}
	return nil
}

func (p *KafkaProvider) ReclaimLifecycle(ctx context.Context, policy LifecyclePolicy, snapshot LifecycleSnapshot) (ReclaimResult, error) {
	started := time.Now()
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed || adm == nil {
		return ReclaimResult{}, ErrNotConnected
	}
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return ReclaimResult{}, err
	}
	if policy.Mode != LifecycleModeEnforce {
		return ReclaimResult{Duration: time.Since(started)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, policy.Reclaim.TimeBudget)
	defer cancel()
	if err := validateLifecycleSnapshot(policy, snapshot); err != nil {
		return ReclaimResult{}, err
	}
	if snapshot.SafeFrontier == "" && !snapshot.ObservedAt.IsZero() {
		return ReclaimResult{Duration: time.Since(started)}, nil
	}

	var ownerKey, activeOwner string
	if ownerRedis != nil && ownerRedis.client != nil {
		ownerKey = p.kafkaLifecycleOwnerKey(ownerRedis, policy.Subject)
		lease, coordinated := lifecycleLease(ctx, p, policy.Subject)
		if coordinated {
			activeOwner = lease.owner
			if err := p.checkKafkaLifecycleOwner(ctx, ownerRedis, ownerKey, activeOwner); err != nil {
				return ReclaimResult{}, err
			}
		} else {
			activeOwner = fmt.Sprintf("%d-%d", time.Now().UnixNano(), kafkaLifecycleOwnerSequence.Add(1))
			leaseTTL := max(time.Second, 3*policy.Reclaim.TimeBudget)
			acquired, err := ownerRedis.client.SetNX(ctx, ownerKey, activeOwner, leaseTTL).Result()
			if err != nil {
				return ReclaimResult{}, err
			}
			if !acquired {
				return ReclaimResult{Duration: time.Since(started)}, nil
			}
			defer func() {
				_ = redisOwnerReleaseScript.Run(ctx, ownerRedis.client, []string{ownerKey}, activeOwner).Err()
			}()
		}
	}

	topic := p.topicForSubject(policy.Subject)
	starts, err := adm.ListStartOffsets(ctx, topic)
	if err != nil {
		return ReclaimResult{}, err
	}
	ends, err := adm.ListEndOffsets(ctx, topic)
	if err != nil {
		return ReclaimResult{}, err
	}
	topicStarts := starts[topic]
	topicEnds := ends[topic]
	_, partitions, err := kafkaTopicOffsetBounds(topicStarts, topicEnds)
	if err != nil {
		return ReclaimResult{}, err
	}
	if len(partitions) == 0 {
		return ReclaimResult{Duration: time.Since(started)}, nil
	}

	safeCutoffs := make(map[int32]int64, len(partitions))
	for _, part := range partitions {
		safeCutoffs[part] = topicEnds[part].Offset
	}

	if len(policy.RequiredGroups) > 0 {
		for _, reqGroup := range policy.RequiredGroups {
			committedResp, ferr := adm.FetchOffsetsForTopics(ctx, reqGroup.Name, topic)
			if ferr != nil {
				return ReclaimResult{}, ferr
			}
			for _, part := range partitions {
				startAt := topicStarts[part].Offset
				cAt := startAt
				if c, ok := committedResp.Lookup(topic, part); ok && c.Err == nil && c.At > startAt {
					cAt = c.At
				}
				if cAt < safeCutoffs[part] {
					safeCutoffs[part] = cAt
				}
			}
		}
	}

	if policy.Retention.MinAge > 0 {
		cutoffMs := time.Now().Add(-policy.Retention.MinAge).UnixMilli()
		needCutoffQuery := false
		pendingParts := make(map[int32]struct{}, len(partitions))
		p.oldestTsMu.Lock()
		byPart := p.oldestTs[topic]
		for _, part := range partitions {
			startAt := topicStarts[part].Offset
			if safeCutoffs[part] <= startAt {
				continue
			}
			if entry, ok := byPart[part]; ok && entry.startOffset == startAt && entry.firstOffset == startAt && entry.timestampMs > cutoffMs {
				safeCutoffs[part] = startAt
				continue
			}
			pendingParts[part] = struct{}{}
			needCutoffQuery = true
		}
		p.oldestTsMu.Unlock()

		if needCutoffQuery {
			expiredResp, lerr := adm.ListOffsetsAfterMilli(ctx, cutoffMs, topic)
			if lerr != nil {
				return ReclaimResult{}, lerr
			}
			for part := range pendingParts {
				startAt := topicStarts[part].Offset
				endAt := topicEnds[part].Offset
				expAt := startAt
				if lo, ok := expiredResp.Lookup(topic, part); ok && lo.Err == nil {
					if lo.Offset >= 0 {
						expAt = lo.Offset
					} else {
						expAt = endAt
					}
				}
				if expAt < safeCutoffs[part] {
					safeCutoffs[part] = expAt
				}
			}
		}
	}

	budget := int64(policy.Reclaim.BatchSize)
	var deleteOffsets kadm.Offsets
	var expected int64
	exhausted := false
	for _, part := range partitions {
		startAt := topicStarts[part].Offset
		target := safeCutoffs[part]
		if target <= startAt {
			continue
		}
		delta := target - startAt
		if budget > 0 {
			remaining := budget - expected
			if remaining <= 0 {
				exhausted = true
				break
			}
			if delta > remaining {
				delta = remaining
				target = startAt + delta
				exhausted = true
			}
		}
		deleteOffsets.AddOffset(topic, part, target, -1)
		expected += delta
	}

	if expected == 0 {
		return ReclaimResult{Duration: time.Since(started)}, nil
	}
	if ownerRedis != nil && ownerRedis.client != nil {
		if err := p.checkKafkaLifecycleOwner(ctx, ownerRedis, ownerKey, activeOwner); err != nil {
			return ReclaimResult{}, err
		}
	}
	resps, derr := adm.DeleteRecords(ctx, deleteOffsets)
	if derr != nil {
		return ReclaimResult{}, derr
	}
	var reclaimed int64
	for _, r := range resps.Sorted() {
		if r.Err != nil {
			return ReclaimResult{Reclaimed: reclaimed, Duration: time.Since(started)}, r.Err
		}
		startAt := topicStarts[r.Partition].Offset
		if r.LowWatermark > startAt {
			reclaimed += r.LowWatermark - startAt
			p.invalidateOldestTs(topic, r.Partition)
		}
	}
	p.logDirsMu.Lock()
	p.logDirsAt = time.Time{}
	p.logDirsMu.Unlock()
	return ReclaimResult{
		Reclaimed:       reclaimed,
		Duration:        time.Since(started),
		BudgetExhausted: exhausted,
	}, nil
}
