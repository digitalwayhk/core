// 本文件实现有界key调度、原PEL页游标及有限已知ID提示，保留fence与成功后ACK。
package mq

import (
	"context"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

func redisKeyedMinPollInterval() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("CORE_MQ_KEYED_MIN_POLL_MS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 && parsed <= 250 {
			return time.Duration(parsed) * time.Millisecond
		}
	}
	return 4 * time.Millisecond
}

func redisKeyedSharedStealIdleMs() int64 {
	if raw := strings.TrimSpace(os.Getenv("CORE_MQ_SHARED_STEAL_IDLE_MS")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed >= 0 {
			return parsed
		}
	}
	return 0
}

func redisKeyedSharedPrefetchBodyCache() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("CORE_MQ_SHARED_PREFETCH_BODY_CACHE")), "true")
}

func redisKeyedSharedPrefetchBodyMaxBytes() int64 {
	const defaultMaxBytes int64 = 8 << 20
	if raw := strings.TrimSpace(os.Getenv("CORE_MQ_SHARED_PREFETCH_BODY_MAX_BYTES")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return defaultMaxBytes
}

func redisKeyedMaxIdlePollInterval(wakeupEnabled bool) time.Duration {
	if raw := strings.TrimSpace(os.Getenv("CORE_MQ_IDLE_MAX_POLL_MS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 50 && parsed <= 5000 {
			return time.Duration(parsed) * time.Millisecond
		}
	}
	if wakeupEnabled {
		return time.Second
	}
	return 250 * time.Millisecond
}

func redisKeyedRenewInterval(options ReliableSubscribeOptions) time.Duration {
	if strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_RENEW")) == "1" {
		return 50 * time.Millisecond
	}
	interval := ownerLeaseTTL(options) / 10
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	return interval
}

func isReliableOwnerLostErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "RELIABLE_OWNER_LOST")
}

func redisReliableReadQuota(window, currentPending int64, policy *LifecyclePolicy) (int64, bool) {
	requested := window - currentPending
	if policy != nil && policy.Retry.MaxAckPending > 0 {
		remaining := int64(policy.Retry.MaxAckPending) - currentPending
		if remaining <= 0 {
			return 0, false
		}
		if requested <= 0 || remaining < requested {
			requested = remaining
		}
	}
	if requested <= 0 {
		return 0, false
	}
	return requested, true
}

// owner 校验与 PEL 认领/新消息读取必须在同一 Redis 命令内完成。
const redisKeyedClaimScript = `
if redis.call("GET", KEYS[2]) ~= ARGV[2] then
  return redis.error_reply("RELIABLE_OWNER_LOST")
end
return redis.call("XAUTOCLAIM", KEYS[1], ARGV[1], ARGV[2], 0, ARGV[3], "COUNT", ARGV[4])
`

const redisKeyedReadScript = `
if redis.call("GET", KEYS[2]) ~= ARGV[2] then
  return redis.error_reply("RELIABLE_OWNER_LOST")
end
return redis.call("XREADGROUP", "GROUP", ARGV[1], ARGV[2], "COUNT", ARGV[3], "STREAMS", KEYS[1], ">")
`

const redisKeyedReadWithPendingScript = `
if redis.call("GET", KEYS[2]) ~= ARGV[2] then
  return redis.error_reply("RELIABLE_OWNER_LOST")
end
local info = redis.call("XPENDING", KEYS[1], ARGV[1])
local pending = tonumber(info[1]) or 0
local cap = tonumber(ARGV[3]) or 0
local maxAck = tonumber(ARGV[4]) or 0
if maxAck > 0 and maxAck < cap then
  cap = maxAck
end
local count = cap - pending
if count <= 0 then
  return {{KEYS[1], {}}, {"__core_meta:" .. tostring(pending) .. ":0:0", {}}}
end
local wasEmpty = pending == 0 and 1 or 0
local res = redis.call("XREADGROUP", "GROUP", ARGV[1], ARGV[2], "COUNT", count, "STREAMS", KEYS[1], ">")
local rows = {}
if res and #res > 0 and res[1][2] then
  rows = res[1][2]
end
return {{KEYS[1], rows}, {"__core_meta:" .. tostring(pending) .. ":" .. tostring(wasEmpty) .. ":" .. tostring(count), {}}}
`

const redisSharedReadWithPendingScript = `
if redis.call("GET", KEYS[2]) ~= ARGV[3] then
  return redis.error_reply("SHARED_GROUP_MODE_LOST")
end
local info = redis.call("XPENDING", KEYS[1], ARGV[1])
local pending = tonumber(info[1]) or 0
local cap = tonumber(ARGV[4]) or 0
local maxAck = tonumber(ARGV[5]) or 0
if maxAck > 0 and maxAck < cap then
  cap = maxAck
end
local count = cap - pending
if count <= 0 then
  return {{KEYS[1], {}}, {"__core_meta:" .. tostring(pending) .. ":0:0", {}}}
end
local wasEmpty = pending == 0 and 1 or 0
local res = redis.call("XREADGROUP", "GROUP", ARGV[1], ARGV[2], "COUNT", count, "STREAMS", KEYS[1], ">")
local rows = {}
if res and #res > 0 and res[1][2] then
  rows = res[1][2]
end
return {{KEYS[1], rows}, {"__core_meta:" .. tostring(pending) .. ":" .. tostring(wasEmpty) .. ":" .. tostring(count), {}}}
`

func canDirectAdmitDistinctRows(rows []redis.XMessage, window int64) bool {
	if len(rows) == 0 || int64(len(rows)) > window {
		return false
	}
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		k := string(redisMessageData(row.Values["ordering_key"]))
		if k == "" {
			return false
		}
		if _, dup := seen[k]; dup {
			return false
		}
		seen[k] = struct{}{}
	}
	return true
}

func groupDirectBatchRows(rows []redis.XMessage, window int64, batchLimit int) (heads []redis.XMessage, tailsByKey map[string]*reliableKeyedBatchTails, overflow []redis.XMessage, ok bool) {
	if len(rows) == 0 || int64(len(rows)) > window || batchLimit <= 1 {
		return nil, nil, nil, false
	}
	tailsByKey = make(map[string]*reliableKeyedBatchTails)
	heads = make([]redis.XMessage, 0, len(rows))
	for _, row := range rows {
		k := string(redisMessageData(row.Values["ordering_key"]))
		if k == "" {
			return nil, nil, nil, false
		}
		entry, exists := tailsByKey[k]
		if !exists {
			tailsByKey[k] = &reliableKeyedBatchTails{}
			heads = append(heads, row)
			continue
		}
		if 1+len(entry.ids) < batchLimit {
			entry.ids = append(entry.ids, row.ID)
			entry.data = append(entry.data, redisMessageData(row.Values["data"]))
		} else {
			overflow = append(overflow, row)
		}
	}
	return heads, tailsByKey, overflow, true
}

func (r *RedisStreamProvider) readReliableKeyedWithPending(ctx context.Context, key, subject string, options ReliableSubscribeOptions, window int64) (rows []redis.XMessage, pendingBefore int64, wasEmpty bool, requested int64, err error) {
	if options.scopeMarker != "" {
		pending, err := r.client.XPending(ctx, key, options.Group).Result()
		if err != nil {
			return nil, 0, false, 0, err
		}
		requested, ok := redisReliableReadQuota(window, pending.Count, options.lifecycle)
		if !ok {
			return nil, pending.Count, pending.Count == 0, 0, nil
		}
		streams, err := r.readReliableKeyed(ctx, key, subject, options, requested)
		if err != nil {
			return nil, pending.Count, pending.Count == 0, requested, err
		}
		for _, st := range streams {
			rows = append(rows, st.Messages...)
		}
		return rows, pending.Count, pending.Count == 0, requested, nil
	}
	maxAck := int64(0)
	if options.lifecycle != nil && options.lifecycle.Retry.MaxAckPending > 0 {
		maxAck = int64(options.lifecycle.Retry.MaxAckPending)
	}
	script := redisKeyedReadWithPendingScript
	args := []interface{}{key, r.ownerLockKey(subject, options.Group), options.Group, options.Consumer, window, maxAck}
	if options.SharedKeys {
		script = redisSharedReadWithPendingScript
		args = []interface{}{key, r.ownerLockKey(subject, options.Group), options.Group, options.Consumer, redisSharedMarker(options), sharedRedisWindow(options), maxAck}
	}
	streams, err := r.evalXStreamSliceScript(ctx, script, 2, args...)
	if err != nil {
		return nil, 0, false, 0, err
	}
	for _, st := range streams {
		if strings.HasPrefix(st.Stream, "__core_meta:") {
			parts := strings.Split(strings.TrimPrefix(st.Stream, "__core_meta:"), ":")
			if len(parts) == 3 {
				pendingBefore, _ = strconv.ParseInt(parts[0], 10, 64)
				wasEmpty = parts[1] == "1"
				requested, _ = strconv.ParseInt(parts[2], 10, 64)
			}
			continue
		}
		rows = append(rows, st.Messages...)
	}
	return rows, pendingBefore, wasEmpty, requested, nil
}

func (r *RedisStreamProvider) claimReliableKeyed(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64) ([]redis.XMessage, string, error) {
	return r.claimReliableKeyedSkipping(ctx, key, subject, options, cursor, count, nil)
}

// claimReliableKeyedSkipping只省去本会话已持有key屏障后的已知正文，仍逐页观察原PEL和推进原游标。
func (r *RedisStreamProvider) claimReliableKeyedSkipping(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64, skipped []string) ([]redis.XMessage, string, error) {
	return r.claimReliableKeyedPage(ctx, key, subject, options, cursor, count, skipped, false)
}

// claimReliableKeyedPage可返回已知PEL的纯ID占位；原XPENDING页仍完整返回，提示不能冒充ACK。
func (r *RedisStreamProvider) claimReliableKeyedPage(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64, skipped []string, includeKnown bool) ([]redis.XMessage, string, error) {
	return r.claimReliableKeyedPageMode(ctx, key, subject, options, cursor, count, skipped, includeKnown, false)
}

// claimReliableKeyedPageMode 的 identityOnly 仅用于无 scope 的 keyed 订阅循环：新PEL项只返回 ordering_key 提示，正文延迟到候选准入时读取。
func (r *RedisStreamProvider) claimReliableKeyedPageMode(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64, skipped []string, includeKnown, identityOnly bool) ([]redis.XMessage, string, error) {
	return r.claimReliableKeyedPageModeWithOwner(ctx, key, subject, options, cursor, count, skipped, includeKnown, identityOnly, redisKeyedSharedStealIdleMs() > 0)
}

func (r *RedisStreamProvider) claimReliableKeyedPageModeWithOwner(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64, skipped []string, includeKnown, identityOnly, includeOwner bool) ([]redis.XMessage, string, error) {
	script := redisKeyedClaimScript
	args := []interface{}{options.Group, options.Consumer, cursor, count}
	if options.SharedKeys {
		script = redisSharedPendingScript
		if includeKnown {
			script = redisSharedPendingHintScript
			if identityOnly && options.scopeMarker == "" {
				script = redisSharedPendingOrderingScript
				if includeOwner {
					script = redisSharedPendingOrderingWithOwnerScript
				}
			}
		}
		args = []interface{}{options.Group, cursor, count, redisSharedMarker(options), len(skipped)}
		for _, id := range skipped {
			args = append(args, id)
		}
		if options.scopeMarker != "" {
			script = redisOwnedSizeBoundScript(script, true)
			args = append(args, options.scopeMessageLimit)
		}
	}
	keysAndArgs := append([]interface{}{key, r.ownerLockKey(subject, options.Group)}, args...)
	return r.evalXAutoClaimScript(ctx, script, 2, keysAndArgs...)
}

func (r *RedisStreamProvider) claimReliableKeyedHintPage(ctx context.Context, key, subject string, options ReliableSubscribeOptions, cursor string, count int64, skipped []string, includeOwner bool) ([]redisPendingHintRow, string, error) {
	script := redisSharedPendingOrderingFlatScript
	if includeOwner {
		script = redisSharedPendingOrderingWithOwnerFlatScript
	}
	args := make([]interface{}, 0, 5+len(skipped))
	args = append(args, options.Group, cursor, count, redisSharedMarker(options), len(skipped))
	for _, id := range skipped {
		args = append(args, id)
	}
	keysAndArgs := append([]interface{}{key, r.ownerLockKey(subject, options.Group)}, args...)
	raw, err := r.evalStringSliceScript(ctx, script, 2, keysAndArgs...)
	if err != nil {
		return nil, "0-0", err
	}
	return parseRedisPendingHintRows(raw, includeOwner)
}

func (r *RedisStreamProvider) resolveReliableKeyedHintRows(
	ctx context.Context,
	key string,
	options ReliableSubscribeOptions,
	cursor, next string,
	hintRows []redisPendingHintRow,
	known map[string]string,
	knownCap int64,
	tasks map[string]*redisKeyedTask,
	prefetchedBodies map[string]redis.XMessage,
	deletePrefetchedBody func(string),
	readTimes map[string]time.Time,
	sharedStealIdleMs int64,
	prefetchBodyCache bool,
) ([]redis.XMessage, map[string]*reliableKeyedBatchTails, int64, error) {
	seen := make(map[string]bool, len(hintRows))
	for _, row := range hintRows {
		seen[row.id] = true
	}
	cursorParsed := parseStreamIDMaybe(cursor)
	hasUpperBound := next != "0-0"
	nextParsed := parseStreamIDMaybe(next)
	inScannedWindow := func(id string) bool {
		if seen[id] {
			return false
		}
		m, seq, parseErr := parseStreamID(id)
		valid := parseErr == nil
		if compareParsedStreamID(id, valid, m, seq, cursorParsed) <= 0 {
			return false
		}
		return !hasUpperBound || compareParsedStreamID(id, valid, m, seq, nextParsed) <= 0
	}
	for id := range known {
		if inScannedWindow(id) {
			delete(known, id)
			deletePrefetchedBody(id)
		}
	}
	if prefetchBodyCache {
		for id := range prefetchedBodies {
			if inScannedWindow(id) {
				deletePrefetchedBody(id)
			}
		}
	}

	var candidateTails map[string]*reliableKeyedBatchTails
	if options.batchLimit > 0 {
		for id := range readTimes {
			if inScannedWindow(id) {
				delete(readTimes, id)
			}
		}
		if options.batchLimit > 1 {
			candidateTails = make(map[string]*reliableKeyedBatchTails)
		}
	}

	candidate := make(map[string]bool)
	skippedOrdering := make(map[string]bool)
	tailHasHint := make(map[string]bool)
	readyRows := make([]redis.XMessage, 0, len(hintRows))
	var hintIDs []string
	hintOrdering := make(map[string]string)
	var hintPositions []int
	for _, hrow := range hintRows {
		ordering := known[hrow.id]
		if ordering == "" {
			ordering = hrow.ordering
		}
		hintOrdering[hrow.id] = ordering
		if ordering == "" {
			return readyRows, candidateTails, 0, errors.New("redis-stream: pending hint identity missing")
		}
		if int64(len(known)) < knownCap && len(ordering) <= redisPendingHintMaxKeyBytes {
			known[hrow.id] = ordering
		}
		if tasks[ordering] != nil {
			continue
		}
		if candidate[ordering] {
			if skippedOrdering[ordering] {
				continue
			}
			if candidateTails != nil {
				entry := candidateTails[ordering]
				if entry == nil {
					entry = &reliableKeyedBatchTails{}
					candidateTails[ordering] = entry
				}
				if 1+len(entry.ids) < options.batchLimit {
					entry.ids = append(entry.ids, hrow.id)
					if prefetchBodyCache {
						if cached, ok := prefetchedBodies[hrow.id]; ok && string(redisMessageData(cached.Values["ordering_key"])) == ordering {
							if !tailHasHint[ordering] {
								entry.data = append(entry.data, redisMessageData(cached.Values["data"]))
							}
						} else {
							tailHasHint[ordering] = true
							entry.data = nil
						}
					} else {
						tailHasHint[ordering] = true
						entry.data = nil
					}
				}
			}
			continue
		}
		if sharedStealIdleMs > 0 {
			idleMs, idleErr := strconv.ParseInt(hrow.idleRaw, 10, 64)
			if hrow.owner != "" && hrow.owner != options.Consumer && idleErr == nil && idleMs >= 0 && idleMs < sharedStealIdleMs {
				candidate[ordering] = true
				skippedOrdering[ordering] = true
				continue
			}
		}
		var readyRow redis.XMessage
		if prefetchBodyCache {
			if cached, ok := prefetchedBodies[hrow.id]; ok && string(redisMessageData(cached.Values["ordering_key"])) == ordering {
				readyRow = cached
			} else {
				readyRow = redis.XMessage{ID: hrow.id}
				hintIDs = append(hintIDs, hrow.id)
				hintPositions = append(hintPositions, len(readyRows))
			}
		} else {
			readyRow = redis.XMessage{ID: hrow.id}
			hintIDs = append(hintIDs, hrow.id)
			hintPositions = append(hintPositions, len(readyRows))
		}
		candidate[ordering] = true
		readyRows = append(readyRows, readyRow)
	}
	var bodies int64
	if len(hintIDs) > 0 {
		restored, err := r.pendingBodies(ctx, key, hintIDs)
		bodies = int64(len(restored))
		if err != nil {
			return readyRows, candidateTails, bodies, err
		}
		for i, row := range restored {
			if string(redisMessageData(row.Values["ordering_key"])) != hintOrdering[row.ID] {
				return readyRows, candidateTails, bodies, errors.New("redis-stream: pending identity changed")
			}
			readyRows[hintPositions[i]] = row
		}
	}
	return readyRows, candidateTails, bodies, nil
}

func (r *RedisStreamProvider) readReliableKeyed(ctx context.Context, key, subject string, options ReliableSubscribeOptions, count int64) ([]redis.XStream, error) {
	script := redisKeyedReadScript
	args := []interface{}{options.Group, options.Consumer, count}
	if options.SharedKeys {
		script = redisSharedReadScript
		args = append(args, redisSharedMarker(options), sharedRedisWindow(options))
		if options.scopeMarker != "" {
			script = redisOwnedSizeBoundScript(script, false)
			args = append(args, options.scopeMessageLimit)
		}
	}
	keysAndArgs := append([]interface{}{key, r.ownerLockKey(subject, options.Group)}, args...)
	return r.evalXStreamSliceScript(ctx, script, 2, keysAndArgs...)
}

// readOwnedSubjectWithPending 在单次 Lua 调用中完成 XPENDING 预算扣减、XREADGROUP 读取和字节校验。
func (r *RedisStreamProvider) readOwnedSubjectWithPending(ctx context.Context, key, subject string, options ReliableSubscribeOptions, maxWindow int64) ([]redis.XStream, error) {
	return r.readReliableKeyed(ctx, key, subject, options, maxWindow)
}

type redisKeyedTask struct {
	work     reliableKeyedWork
	running  bool
	retryAt  time.Time
	sequence uint64
}

// runReliableKeyedSubscriber 的 worker 生命周期属于一个 owner 会话，而非读取批次。
// 每 key 只保留最早未完成消息，其余消息留在 PEL；工作和失败屏障均受 window 限制。
func (r *RedisStreamProvider) runReliableKeyedSubscriber(
	ctx context.Context, key, subject string, options ReliableSubscribeOptions,
	handler func(*Message) error, metrics *redisReliableSubscriptionMetrics,
) {
	if options.SharedKeys {
		r.runReliableKeyedOwner(ctx, key, subject, options, handler, metrics)
		return
	}
	defer r.releaseOwner(context.Background(), subject, options)
	for ctx.Err() == nil {
		if r.refreshOwner(ctx, subject, options) {
			r.runReliableKeyedOwner(ctx, key, subject, options, handler, metrics)
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (r *RedisStreamProvider) runReliableKeyedOwner(
	parent context.Context, key, subject string, options ReliableSubscribeOptions,
	handler func(*Message) error, metrics *redisReliableSubscriptionMetrics,
) {
	ctx, cancel := context.WithCancel(parent)
	if metrics.redisReliableDeliveryMetrics == nil {
		metrics.redisReliableDeliveryMetrics = &r.deliveryMetrics
	}
	window := options.Count
	if window < int64(options.KeyConcurrency) {
		window = int64(options.KeyConcurrency)
	}
	if options.SharedKeys {
		window = sharedRedisWindow(options)
	}
	metrics.prefetchCapacity.Store(window)
	jobs := make(chan reliableKeyedWork)
	results := make(chan reliableKeyedFailure, options.KeyConcurrency)
	var workers sync.WaitGroup
	for i := 0; i < options.KeyConcurrency; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case work := <-jobs:
					if ctx.Err() != nil {
						return
					}
					err := work.run()
					select {
					case results <- reliableKeyedFailure{work: work, err: err}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	defer func() {
		cancel()
		// 无法强制终止不合作的业务 handler；不得遗弃它再重投同 key。
		workers.Wait()
		metrics.activeKeys.Store(0)
		metrics.blockedKeys.Store(0)
		metrics.pendingKeys.Store(0)
		metrics.queuedWork.Store(0)
	}()
	wakeCh, stopWake := r.watchStreams([]string{key}, nil)
	defer stopWake()
	minPoll := redisKeyedMinPollInterval()
	maxIdleDelay := redisKeyedMaxIdlePollInterval(wakeCh != nil)
	renewInterval := redisKeyedRenewInterval(options)
	sharedStealIdleMs := redisKeyedSharedStealIdleMs()
	prefetchBodyCache := redisKeyedSharedPrefetchBodyCache()
	prefetchBodyMaxBytes := redisKeyedSharedPrefetchBodyMaxBytes()
	pelKnownEmpty := false
	idlePolls := 0
	emptyPages := 0
	knownCap := window
	if options.SharedKeys && options.batchLimit > 1 {
		knownCap = 2 * window
	}
	var lastPollAt, lastRenewAt time.Time
	dirtyForPoll := true
	forceImmediatePoll := true
	tasks := make(map[string]*redisKeyedTask)
	readTimes := make(map[string]time.Time)
	cursor := "0-0"
	running := 0
	var sequence uint64
	// 只缓存ID→ordering key；不缓存正文，原PEL每页仍是权威。
	// 若显式开启 prefetchBodyCache，仅在会话内按流ID缓存本轮 XREADGROUP 已取回的不可变正文。
	known := make(map[string]string)
	prefetchedBodies := make(map[string]redis.XMessage)
	var prefetchedBodyBytes int64
	estimateMessageBytes := func(msg redis.XMessage) int64 {
		n := int64(len(msg.ID))
		for mk, mv := range msg.Values {
			n += int64(len(mk)) + int64(len(redisMessageData(mv)))
		}
		return n
	}
	deletePrefetchedBody := func(id string) {
		if old, exists := prefetchedBodies[id]; exists {
			prefetchedBodyBytes -= estimateMessageBytes(old)
			if prefetchedBodyBytes < 0 {
				prefetchedBodyBytes = 0
			}
			delete(prefetchedBodies, id)
		}
	}
	storePrefetchedBody := func(msg redis.XMessage) {
		if !options.SharedKeys || !prefetchBodyCache || int64(len(prefetchedBodies)) >= knownCap {
			return
		}
		sz := estimateMessageBytes(msg)
		deletePrefetchedBody(msg.ID)
		if prefetchBodyMaxBytes > 0 && prefetchedBodyBytes+sz > prefetchBodyMaxBytes {
			return
		}
		prefetchedBodies[msg.ID] = msg
		prefetchedBodyBytes += sz
	}
	forget := func(key string) {
		if task := tasks[key]; task != nil {
			delete(known, task.work.id)
			deletePrefetchedBody(task.work.id)
			for _, tid := range task.work.tailIDs {
				delete(known, tid)
				deletePrefetchedBody(tid)
				delete(readTimes, tid)
			}
			delete(tasks, key)
		}
	}
	remember := func(task *redisKeyedTask, id string) {
		if options.SharedKeys && int64(len(known)) < knownCap && len(task.work.key) <= redisPendingHintMaxKeyBytes {
			known[id] = task.work.key
		}
	}
	complete := func(result reliableKeyedFailure) {
		pelKnownEmpty = false
		idlePolls = 0
		emptyPages = 0
		task := tasks[result.work.key]
		running--
		task.running = false
		if result.err == nil {
			forget(result.work.key)
			// 此前扫过但因该 key 正在执行而跳过的旧消息必须先于后页消息。
			cursor = "0-0"
			dirtyForPoll = true
			return
		}
		if !options.SharedKeys && isReliableOwnerLostErr(result.err) {
			cancel()
			return
		}
		task.retryAt = time.Now().Add(redisReliableRetryDelay(result.err))
		r.logReliableKeyedFailure(subject, result)
	}
	for ctx.Err() == nil {
		for draining := true; draining; {
			select {
			case result := <-results:
				complete(result)
			default:
				draining = false
			}
		}
		if ctx.Err() != nil {
			return
		}
		blocked := int64(0)
		ready := make([]*redisKeyedTask, 0, len(tasks))
		delay := 100 * time.Millisecond
		if len(tasks) == 0 && idlePolls >= 3 {
			if idlePolls == 3 && maxIdleDelay > 150*time.Millisecond {
				delay = 150 * time.Millisecond
			} else if idlePolls == 4 && maxIdleDelay > 500*time.Millisecond {
				delay = 500 * time.Millisecond
			} else {
				delay = maxIdleDelay
			}
		}
		for _, task := range tasks {
			if !task.retryAt.IsZero() {
				blocked++
			}
			if remaining := time.Until(task.retryAt); !task.running && remaining > 0 && remaining < delay {
				delay = remaining
			}
			if !task.running && !time.Now().Before(task.retryAt) {
				ready = append(ready, task)
			}
		}
		// 已准入的 key 按准入顺序竞争空闲 worker，避免 map 遍历造成饥饿。
		sort.Slice(ready, func(i, j int) bool { return ready[i].sequence < ready[j].sequence })
		for _, task := range ready {
			if running < options.KeyConcurrency {
				if !task.retryAt.IsZero() {
					// ACK 可能已执行但响应丢失。只有仍在 PEL 中的工作才能重投。
					pending, err := r.client.XPendingExt(ctx, &redis.XPendingExtArgs{
						Stream: key, Group: options.Group, Start: task.work.id, End: task.work.id, Count: 1,
					}).Result()
					if err != nil {
						continue
					}
					if len(pending) == 0 {
						forget(task.work.key)
						cursor = "0-0"
						dirtyForPoll = true
						continue
					}
				}
				select {
				case jobs <- task.work:
					task.running = true
					running++
				case <-ctx.Done():
					return
				}
			}
		}
		metrics.activeKeys.Store(int64(running))
		metrics.pendingKeys.Store(int64(len(tasks)))
		metrics.blockedKeys.Store(blocked)
		metrics.queuedWork.Store(int64(len(tasks) - running))

		shouldPoll := forceImmediatePoll
		if !shouldPoll && dirtyForPoll {
			if minPoll <= 0 || lastPollAt.IsZero() || time.Since(lastPollAt) >= minPoll {
				shouldPoll = true
			}
		}
		// 会话内按租约预算节流续约，绝不因租约丢失而重新占用并确认旧工作。
		if !options.SharedKeys && (lastRenewAt.IsZero() || time.Since(lastRenewAt) >= renewInterval) {
			if !r.renewOwner(ctx, subject, options) {
				return
			}
			lastRenewAt = time.Now()
		}
		if !shouldPoll {
			waitDelay := delay
			if dirtyForPoll && minPoll > 0 && !lastPollAt.IsZero() {
				if rem := time.Until(lastPollAt.Add(minPoll)); rem <= 0 {
					forceImmediatePoll = true
					continue
				} else if rem < waitDelay {
					waitDelay = rem
				}
			}
			ok, pollNow, woke := waitRedisKeyed(ctx, results, wakeCh, complete, waitDelay)
			if !ok {
				return
			}
			if pollNow {
				dirtyForPoll = true
				if woke {
					idlePolls = 0
					if minPoll <= 0 || lastPollAt.IsZero() || time.Since(lastPollAt) >= minPoll {
						forceImmediatePoll = true
					}
				}
			}
			continue
		}

		lastPollAt = time.Now()
		dirtyForPoll = false
		forceImmediatePoll = false
		morePending := false
		admitted := false
		skippedClaimScan := false
		if int64(len(tasks)) < window {
			if pelKnownEmpty && cursor == "0-0" && len(tasks) == 0 {
				skippedClaimScan = true
			} else {
				startedAt := time.Now()
			var skipped []string
			if options.SharedKeys {
				for id := range known {
					skipped = append(skipped, id)
				}
			}
			var (
				pending        []redis.XMessage
				candidateTails map[string]*reliableKeyedBatchTails
				next           string
				bodies         int64
				err            error
				hintRows       []redisPendingHintRow
			)
			useFlatHints := options.SharedKeys && options.scopeMarker == ""
			if useFlatHints {
				hintRows, next, err = r.claimReliableKeyedHintPage(ctx, key, subject, options, cursor, window, skipped, sharedStealIdleMs > 0)
			} else {
				pending, next, err = r.claimReliableKeyedPageModeWithOwner(ctx, key, subject, options, cursor, window, skipped, options.SharedKeys, true, sharedStealIdleMs > 0)
			}
			readAt := time.Now()
			if err != nil {
				if !options.SharedKeys && isReliableOwnerLostErr(err) {
					return
				}
				dirtyForPoll = true
				if ok, pollNow, woke := waitRedisKeyed(ctx, results, wakeCh, complete, delay); !ok {
					return
				} else if pollNow && woke {
					idlePolls = 0
					if minPoll <= 0 || lastPollAt.IsZero() || time.Since(lastPollAt) >= minPoll {
						forceImmediatePoll = true
					}
				}
				continue
			}
			if useFlatHints {
				pending, candidateTails, bodies, err = r.resolveReliableKeyedHintRows(
					ctx, key, options, cursor, next, hintRows,
					known, knownCap, tasks, prefetchedBodies, deletePrefetchedBody,
					readTimes, sharedStealIdleMs, prefetchBodyCache,
				)
			} else {
				for _, row := range pending {
					if !redisPendingHint(row) {
						bodies++
					}
				}
				if options.SharedKeys {
				seen := make(map[string]bool, len(pending))
				for _, row := range pending {
					seen[row.ID] = true
				}
				cursorParsed := parseStreamIDMaybe(cursor)
				hasUpperBound := next != "0-0"
				nextParsed := parseStreamIDMaybe(next)
				inScannedWindow := func(id string) bool {
					if seen[id] {
						return false
					}
					m, seq, parseErr := parseStreamID(id)
					valid := parseErr == nil
					if compareParsedStreamID(id, valid, m, seq, cursorParsed) <= 0 {
						return false
					}
					return !hasUpperBound || compareParsedStreamID(id, valid, m, seq, nextParsed) <= 0
				}
				for id := range known {
					if inScannedWindow(id) {
						delete(known, id)
						deletePrefetchedBody(id)
					}
				}
				if prefetchBodyCache {
					for id := range prefetchedBodies {
						if inScannedWindow(id) {
							deletePrefetchedBody(id)
						}
					}
				}

				if options.batchLimit > 0 {
					for id := range readTimes {
						if inScannedWindow(id) {
							delete(readTimes, id)
						}
					}
					if options.batchLimit > 1 {
						candidateTails = make(map[string]*reliableKeyedBatchTails)
					}
				}
				candidate := make(map[string]bool)
				skippedOrdering := make(map[string]bool)
				tailHasHint := make(map[string]bool)
				readyRows := make([]redis.XMessage, 0, len(pending))
				var hintIDs []string
				hintOrdering := make(map[string]string)
				var hintPositions []int
				for _, row := range pending {
					ordering := known[row.ID]
					if !redisPendingHint(row) {
						ordering = string(redisMessageData(row.Values["ordering_key"]))
					} else if ordering == "" {
						ordering = string(redisMessageData(row.Values["ordering_key"]))
					}
					if redisPendingHint(row) {
						hintOrdering[row.ID] = ordering
					}
					if ordering == "" {
						err = errors.New("redis-stream: pending hint identity missing")
						break
					}
					if int64(len(known)) < knownCap && len(ordering) <= redisPendingHintMaxKeyBytes {
						known[row.ID] = ordering
					}
					if tasks[ordering] != nil {
						continue
					}
					if candidate[ordering] {
						if skippedOrdering[ordering] {
							continue
						}
						if candidateTails != nil {
							entry := candidateTails[ordering]
							if entry == nil {
								entry = &reliableKeyedBatchTails{}
								candidateTails[ordering] = entry
							}
							if 1+len(entry.ids) < options.batchLimit {
								entry.ids = append(entry.ids, row.ID)
								if redisPendingHint(row) {
									if prefetchBodyCache {
										if cached, ok := prefetchedBodies[row.ID]; ok && string(redisMessageData(cached.Values["ordering_key"])) == ordering {
											if !tailHasHint[ordering] {
												entry.data = append(entry.data, redisMessageData(cached.Values["data"]))
											}
										} else {
											tailHasHint[ordering] = true
											entry.data = nil
										}
									} else {
										tailHasHint[ordering] = true
										entry.data = nil
									}
								} else if !tailHasHint[ordering] {
									entry.data = append(entry.data, redisMessageData(row.Values["data"]))
								}
							}
						}
						continue
					}
					if sharedStealIdleMs > 0 {
						owner := string(redisMessageData(row.Values["__core_pending_owner"]))
						idleMs, idleErr := strconv.ParseInt(string(redisMessageData(row.Values["__core_pending_idle"])), 10, 64)
						if owner != "" && owner != options.Consumer && idleErr == nil && idleMs >= 0 && idleMs < sharedStealIdleMs {
							candidate[ordering] = true
							skippedOrdering[ordering] = true
							continue
						}
					}
					if redisPendingHint(row) {
						if prefetchBodyCache {
							if cached, ok := prefetchedBodies[row.ID]; ok && string(redisMessageData(cached.Values["ordering_key"])) == ordering {
								row = cached
							} else {
								hintIDs = append(hintIDs, row.ID)
								hintPositions = append(hintPositions, len(readyRows))
							}
						} else {
							hintIDs = append(hintIDs, row.ID)
							hintPositions = append(hintPositions, len(readyRows))
						}
					}
					candidate[ordering] = true
					readyRows = append(readyRows, row)
				}
				if err == nil && len(hintIDs) > 0 {
					var restored []redis.XMessage
					restored, err = r.pendingBodies(ctx, key, hintIDs)
					bodies += int64(len(restored))
					if err == nil {
						for i, row := range restored {
							if string(redisMessageData(row.Values["ordering_key"])) != hintOrdering[row.ID] {
								err = errors.New("redis-stream: pending identity changed")
								break
							}
							readyRows[hintPositions[i]] = row
						}
					}
				}
				pending = readyRows
			}
			}
				metrics.reclaimRead.Add(bodies)
				if err != nil {
					if !options.SharedKeys && isReliableOwnerLostErr(err) {
						return
					}
					dirtyForPoll = true
					if ok, pollNow, woke := waitRedisKeyed(ctx, results, wakeCh, complete, delay); !ok {
						return
					} else if pollNow && woke {
						forceImmediatePoll = true
						idlePolls = 0
					}
					continue
				}
				observeRedisKeyedRead(ctx, startedAt, readAt, "reclaim", key, options.Group, pending)
				for _, work := range r.reliableKeyedWorksWithBatch(ctx, key, subject, options, pending, candidateTails, handler) {
					if task, exists := tasks[work.key]; exists {
						remember(task, work.id)
						continue
					}
					if int64(len(tasks)) == window {
						// 没有准入的消息不能因推进 cursor 而被同 key 后页越过。
						next = "0-0"
						break
					}
					firstRead, fresh := readTimes[work.id]
					delete(readTimes, work.id)
					work = r.observeRedisKeyedWork(ctx, work, key, options.Group, firstRead, readAt, fresh, metrics)
					sequence++
					tasks[work.key] = &redisKeyedTask{work: work, sequence: sequence}
					remember(tasks[work.key], work.id)
					admitted = true
				}
				cursor = next
				if cursor == "" {
					cursor = "0-0"
				}
				morePending = cursor != "0-0"
			}
		}

		// PEL 与新读取合并为单次 Lua 调用；若读取前 PEL 为空且本地无活动/翻页状态，则直接准入首条按 key 任务。
		startedAt := time.Now()
		rows, pendingBefore, wasEmpty, requested, err := r.readReliableKeyedWithPending(ctx, key, subject, options, window)
		if err != nil {
			if !options.SharedKeys && isReliableOwnerLostErr(err) {
				return
			}
			pelKnownEmpty = false
			idlePolls = 0
		} else {
			metrics.prefetched.Store(pendingBefore + int64(len(rows)))
			if wasEmpty && len(rows) == 0 && len(tasks) == 0 && cursor == "0-0" {
				pelKnownEmpty = true
				idlePolls++
			} else {
				pelKnownEmpty = false
				idlePolls = 0
			}
			if len(rows) > 0 {
				readAt := time.Now()
				observeRedisKeyedRead(ctx, startedAt, readAt, "new", key, options.Group, rows)
				for _, message := range rows {
					metrics.newRead.Add(1)
					metrics.publishToReadNanos.Add(redisMessageAge(message.ID, readAt).Nanoseconds())
				}
				directAdmitted := false
				if wasEmpty && len(tasks) == 0 && cursor == "0-0" {
					if options.SharedKeys && options.batchLimit > 1 {
						if heads, tailsByKey, overflow, ok := groupDirectBatchRows(rows, window, options.batchLimit); ok {
							directAdmitted = true
							for _, work := range r.reliableKeyedWorksWithBatch(ctx, key, subject, options, heads, tailsByKey, handler) {
								if task, exists := tasks[work.key]; exists {
									remember(task, work.id)
									continue
								}
								if int64(len(tasks)) == window {
									break
								}
								work = r.observeRedisKeyedWork(ctx, work, key, options.Group, readAt, readAt, true, metrics)
								sequence++
								tasks[work.key] = &redisKeyedTask{work: work, sequence: sequence}
								remember(tasks[work.key], work.id)
								for _, tid := range work.tailIDs {
									remember(tasks[work.key], tid)
								}
								admitted = true
							}
							for _, extra := range overflow {
								k := string(redisMessageData(extra.Values["ordering_key"]))
								if int64(len(known)) < knownCap && len(k) <= redisPendingHintMaxKeyBytes {
									known[extra.ID] = k
								}
								if options.SharedKeys && prefetchBodyCache {
									storePrefetchedBody(extra)
								}
								if int64(len(readTimes)) < knownCap {
									readTimes[extra.ID] = readAt
								}
							}
							if len(overflow) > 0 || (int64(len(tasks)) < window && requested > 0 && int64(len(rows)) == requested) {
								dirtyForPoll = true
							}
						}
					} else if canDirectAdmitDistinctRows(rows, window) {
						directAdmitted = true
						for _, work := range r.reliableKeyedWorks(ctx, key, subject, options, rows, handler) {
							if task, exists := tasks[work.key]; exists {
								remember(task, work.id)
								continue
							}
							if int64(len(tasks)) == window {
								break
							}
							work = r.observeRedisKeyedWork(ctx, work, key, options.Group, readAt, readAt, true, metrics)
							sequence++
							tasks[work.key] = &redisKeyedTask{work: work, sequence: sequence}
							remember(tasks[work.key], work.id)
							admitted = true
						}
						if int64(len(tasks)) < window && requested > 0 && int64(len(rows)) == requested {
							dirtyForPoll = true
						}
					}
				}
				if !directAdmitted {
					for _, message := range rows {
						if int64(len(readTimes)) < knownCap {
							readTimes[message.ID] = readAt
						}
						if options.SharedKeys && prefetchBodyCache {
							ord := string(redisMessageData(message.Values["ordering_key"]))
							if ord != "" && len(ord) <= redisPendingHintMaxKeyBytes && int64(len(known)) < knownCap {
								known[message.ID] = ord
							}
							storePrefetchedBody(message)
						}
					}
					// 新消息也先进入 PEL，只有最早消息可准入，不能绕过旧 pending。
					cursor = "0-0"
					if len(tasks) == 0 && running < options.KeyConcurrency {
						forceImmediatePoll = true
					} else {
						dirtyForPoll = true
					}
					continue
				}
			} else if skippedClaimScan && !wasEmpty {
				// 若本地缓存认为 PEL 为空但本次检测到非空且未拉到新行，立即回扫 PEL。
				cursor = "0-0"
				forceImmediatePoll = true
				continue
			}
		}
		if morePending && int64(len(tasks)) < window {
			if admitted && running < options.KeyConcurrency {
				emptyPages = 0
				forceImmediatePoll = true
				continue
			}
			dirtyForPoll = true
			emptyPages++
			backoff := minPoll
			if backoff <= 0 {
				backoff = 4 * time.Millisecond
			}
			for shift := 1; shift < emptyPages && backoff < delay; shift++ {
				backoff *= 2
			}
			if backoff > delay {
				backoff = delay
			}
			ok, pollNow, woke := waitRedisKeyed(ctx, results, wakeCh, complete, backoff)
			if !ok {
				return
			}
			if pollNow && woke {
				idlePolls = 0
			}
			continue
		}
		if admitted {
			emptyPages = 0
		}
		if admitted && running < options.KeyConcurrency {
			continue
		}
		ok, pollNow, woke := waitRedisKeyed(ctx, results, wakeCh, complete, delay)
		if !ok {
			return
		}
		if pollNow {
			dirtyForPoll = true
			if woke {
				idlePolls = 0
				if minPoll <= 0 || lastPollAt.IsZero() || time.Since(lastPollAt) >= minPoll {
					forceImmediatePoll = true
				}
			}
		}
	}
}

func waitRedisKeyed(ctx context.Context, results <-chan reliableKeyedFailure, wake <-chan struct{}, complete func(reliableKeyedFailure), delay time.Duration) (bool, bool, bool) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, false, false
	case result := <-results:
		complete(result)
		return true, false, false
	case _, ok := <-wake:
		if !ok {
			// 唤醒通道已停止时退化为等待本次定时器到期。
			select {
			case <-ctx.Done():
				return false, false, false
			case result := <-results:
				complete(result)
				return true, false, false
			case <-timer.C:
				return true, true, false
			}
		}
		return true, true, true
	case <-timer.C:
		return true, true, false
	}
}
