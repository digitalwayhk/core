// 本文件实现 KafkaProvider 的统一消息生命周期能力（Topic 创建与策略冻结、偏移量/容量/组滞后观测、安全有界回收）。
package mq

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
)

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
	if existing, ok := p.policies[policy.Subject]; ok && existing.Fingerprint() != fp {
		p.lifecycleMu.Unlock()
		return fmt.Errorf("%w: subject %q conflicts with declared lifecycle", ErrLifecyclePolicyConflict, policy.Subject)
	}
	p.policies[policy.Subject] = policy
	p.lifecycleMu.Unlock()

	topic := p.topicForSubject(policy.Subject)
	cleanup := "delete"
	segBytes := "67108864"
	configs := map[string]*string{
		"cleanup.policy": &cleanup,
		"segment.bytes":  &segBytes,
	}
	if policy.Retention.MinAge > 0 {
		retMs := strconv.FormatInt(max(int64(1000), policy.Retention.MinAge.Milliseconds()), 10)
		configs["retention.ms"] = &retMs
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

func (p *KafkaProvider) InspectLifecycle(ctx context.Context, policy LifecyclePolicy) (LifecycleSnapshot, error) {
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	p.mu.RUnlock()
	if closed || adm == nil {
		return LifecycleSnapshot{}, ErrNotConnected
	}
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return LifecycleSnapshot{}, err
	}
	p.lifecycleMu.RLock()
	if existing, ok := p.policies[policy.Subject]; ok && existing.Fingerprint() != policy.Fingerprint() {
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
	var retainedMsgs int64
	partitions := make([]int32, 0, len(topicEnds))
	for part, endOff := range topicEnds {
		if endOff.Err != nil {
			continue
		}
		startOff := topicStarts[part]
		if startOff.Err != nil {
			continue
		}
		partitions = append(partitions, part)
		if endOff.Offset > startOff.Offset {
			retainedMsgs += endOff.Offset - startOff.Offset
		}
	}
	sort.Slice(partitions, func(i, j int) bool { return partitions[i] < partitions[j] })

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
			Name:               reqGroup.Name,
			State:              LifecycleStateOK,
			Pending:            &zeroPending,
			Lag:                &groupLag,
			CompletedFrontier:  strconv.FormatInt(groupCompleted, 10),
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

	oldestAge := time.Duration(0)
	if retainedMsgs > 0 {
		// 可选快速估算首条记录时间
		minTsResp, tsErr := adm.ListOffsetsAfterMilli(ctx, 0, topic)
		if tsErr == nil {
			var minTs int64
			for _, lo := range minTsResp[topic] {
				if lo.Err == nil && lo.Timestamp > 0 && (minTs == 0 || lo.Timestamp < minTs) {
					minTs = lo.Timestamp
				}
			}
			if minTs > 0 {
				if age := time.Since(time.UnixMilli(minTs)); age > 0 {
					oldestAge = age
				}
			}
		}
	}

	return LifecycleSnapshot{
		Subject:           policy.Subject,
		PolicyFingerprint: policy.Fingerprint(),
		ObservedAt:        time.Now(),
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

func (p *KafkaProvider) ReclaimLifecycle(ctx context.Context, policy LifecyclePolicy, snapshot LifecycleSnapshot) (ReclaimResult, error) {
	started := time.Now()
	p.mu.RLock()
	adm := p.admin
	closed := p.closed
	p.mu.RUnlock()
	if closed || adm == nil {
		return ReclaimResult{}, ErrNotConnected
	}
	policy = policy.Normalize()
	if err := policy.Validate(); err != nil {
		return ReclaimResult{}, err
	}
	if policy.Mode != LifecycleModeEnforce {
		return ReclaimResult{}, nil
	}
	if snapshot.PolicyFingerprint != "" && snapshot.PolicyFingerprint != policy.Fingerprint() {
		return ReclaimResult{}, fmt.Errorf("%w: subject %q", ErrLifecyclePolicyConflict, policy.Subject)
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
	partitions := make([]int32, 0, len(topicEnds))
	for part, endOff := range topicEnds {
		if endOff.Err == nil && topicStarts[part].Err == nil {
			partitions = append(partitions, part)
		}
	}
	sort.Slice(partitions, func(i, j int) bool { return partitions[i] < partitions[j] })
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
		expiredResp, lerr := adm.ListOffsetsAfterMilli(ctx, cutoffMs, topic)
		if lerr != nil {
			return ReclaimResult{}, lerr
		}
		for _, part := range partitions {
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
