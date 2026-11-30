// 本文件复用SharedKeys的原组有界PEL/新读取；按稳定范围键形成真实批次。
package mq

import (
	"context"
	"errors"
	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type ownedSubjectScanSlot struct {
	fetchMu  sync.Mutex
	metaMu   sync.Mutex
	gen      uint64
	dirty    bool
	at       time.Time
	read     bool
	rows     []redis.XMessage
	consumed map[string]bool
}

type ownedInspectSlot struct {
	fetchMu      sync.Mutex
	metaMu       sync.Mutex
	gen          uint64
	dirty        bool
	at           time.Time
	last         string
	pendingCount int64
	unread       []redis.XMessage
	skipUnread   bool
	consumed     map[string]bool
}

type redisOwnedReader struct {
	pendingMu       sync.Mutex
	pending         map[string]map[string]redisOwnedPendingHint
	provider        *RedisStreamProvider
	options         OwnedReliableOptions
	handler         func(context.Context, ownership.Credential, []*Message) error
	metrics         *redisReliableSubscriptionMetrics
	mu              sync.Mutex
	cursors         map[string]int
	inflight        map[string]int64
	directoryMu     sync.Mutex
	directory       map[string]bool
	directoryNext   int
	directoryAt     time.Time
	scanSlots       map[string]*ownedSubjectScanSlot
	inspectSlots    map[string]*ownedInspectSlot
	streamToSubject map[string]string
	wakeMu          sync.Mutex
	wakeSubs        map[chan struct{}]struct{}
}

func newRedisOwnedReader(p *RedisStreamProvider, o OwnedReliableOptions, h func(context.Context, ownership.Credential, []*Message) error, m *redisReliableSubscriptionMetrics) *redisOwnedReader {
	known := map[string]bool{}
	for _, key := range o.Manifest.Keys {
		known[key] = true
	}
	scanSlots := make(map[string]*ownedSubjectScanSlot, len(o.Manifest.Subjects))
	inspectSlots := make(map[string]*ownedInspectSlot, len(o.Manifest.Subjects))
	streamToSubject := make(map[string]string, len(o.Manifest.Subjects))
	for _, subject := range o.Manifest.Subjects {
		scanSlots[subject] = &ownedSubjectScanSlot{dirty: true}
		inspectSlots[subject] = &ownedInspectSlot{dirty: true}
		streamToSubject[p.streamKey(subject)] = subject
	}
	return &redisOwnedReader{
		pending:         map[string]map[string]redisOwnedPendingHint{},
		directory:       known,
		provider:        p,
		options:         o,
		handler:         h,
		metrics:         m,
		cursors:         map[string]int{},
		inflight:        map[string]int64{},
		scanSlots:       scanSlots,
		inspectSlots:    inspectSlots,
		streamToSubject: streamToSubject,
		wakeSubs:        map[chan struct{}]struct{}{},
	}
}

func (r *redisOwnedReader) subscribeWakeup() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	r.wakeMu.Lock()
	r.wakeSubs[ch] = struct{}{}
	r.wakeMu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.wakeMu.Lock()
			delete(r.wakeSubs, ch)
			r.wakeMu.Unlock()
		})
	}
}

func (r *redisOwnedReader) onStreamWake(streamKey string) {
	if subject, ok := r.streamToSubject[streamKey]; ok {
		r.invalidateSubject(subject)
	}
	r.wakeMu.Lock()
	subs := make([]chan struct{}, 0, len(r.wakeSubs))
	for ch := range r.wakeSubs {
		subs = append(subs, ch)
	}
	r.wakeMu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (r *redisOwnedReader) invalidateSubject(subject string) {
	if slot := r.scanSlots[subject]; slot != nil {
		slot.metaMu.Lock()
		slot.dirty = true
		slot.metaMu.Unlock()
	}
	if slot := r.inspectSlots[subject]; slot != nil {
		slot.metaMu.Lock()
		slot.dirty = true
		slot.metaMu.Unlock()
	}
}

func (r *redisOwnedReader) invalidateMessageSubjects(messages []*Message) {
	if len(messages) == 0 {
		return
	}
	seen := make(map[string]struct{}, 4)
	for _, msg := range messages {
		if _, ok := seen[msg.Subject]; ok {
			continue
		}
		seen[msg.Subject] = struct{}{}
		r.invalidateSubject(msg.Subject)
	}
}

func (r *redisOwnedReader) scanCacheTTL(empty bool) time.Duration {
	if strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_OWNED_SCAN")) == "1" {
		return 0
	}
	timing := r.options.Manifest.Timing
	if timing.Lease < 2*time.Second || timing.Poll < 50*time.Millisecond {
		return 0
	}
	if empty {
		ttl := timing.Renew / 2
		minTarget := max(timing.Poll, time.Second)
		if minTarget < ttl {
			return minTarget
		}
		if ttl < timing.Poll {
			return timing.Poll
		}
		return ttl
	}
	ttl := timing.Poll / 2
	if ttl > 50*time.Millisecond {
		ttl = 50 * time.Millisecond
	}
	return ttl
}

func (r *redisOwnedReader) observeCacheTTL() time.Duration {
	if strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_OWNED_SCAN")) == "1" {
		return 0
	}
	timing := r.options.Manifest.Timing
	if timing.Lease < 2*time.Second || timing.Poll < 50*time.Millisecond {
		return 0
	}
	ttl := timing.Renew / 2
	if ttl > 1500*time.Millisecond {
		ttl = 1500 * time.Millisecond
	}
	return ttl
}

func (r *redisOwnedReader) subscribeOptions() ReliableSubscribeOptions {
	return ReliableSubscribeOptions{Group: r.options.Manifest.Group, Consumer: r.options.InstanceID + ":" + r.options.SessionID, SharedKeys: true, KeyConcurrency: 1, Count: r.options.Manifest.PendingWindow(), scopeMarker: ownedRedisMarker(r.options.Manifest), scopeMessageLimit: r.options.Manifest.MaxMessageBytes}
}

func (r *redisOwnedReader) subjectMessages(ctx context.Context, subject string, read bool) ([]redis.XMessage, error) {
	return r.subjectMessagesForKey(ctx, "", subject, read)
}

func (r *redisOwnedReader) subjectMessagesForKey(ctx context.Context, consumerKey, subject string, read bool) ([]redis.XMessage, error) {
	slot := r.scanSlots[subject]
	if slot == nil || consumerKey == "" || strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_OWNED_SCAN")) == "1" {
		if slot != nil && read {
			slot.metaMu.Lock()
			slot.dirty = true
			slot.metaMu.Unlock()
		}
		if inspect := r.inspectSlots[subject]; inspect != nil && read {
			inspect.metaMu.Lock()
			inspect.dirty = true
			inspect.metaMu.Unlock()
		}
		return r.fetchSubjectMessages(ctx, subject, read)
	}

	slot.fetchMu.Lock()
	defer slot.fetchMu.Unlock()

	slot.metaMu.Lock()
	if !slot.dirty && slot.gen > 0 && !slot.consumed[consumerKey] && (!read || slot.read) {
		ttl := r.scanCacheTTL(len(slot.rows) == 0)
		if ttl > 0 && time.Since(slot.at) <= ttl {
			slot.consumed[consumerKey] = true
			rows := slot.rows
			slot.metaMu.Unlock()
			return rows, nil
		}
	}
	slot.dirty = false
	slot.metaMu.Unlock()

	if inspect := r.inspectSlots[subject]; inspect != nil && read {
		inspect.metaMu.Lock()
		inspect.dirty = true
		inspect.metaMu.Unlock()
	}

	rows, err := r.fetchSubjectMessages(ctx, subject, read)
	if err != nil {
		slot.metaMu.Lock()
		slot.dirty = true
		slot.metaMu.Unlock()
		return nil, err
	}

	slot.metaMu.Lock()
	if !slot.dirty {
		slot.gen++
		slot.at = time.Now()
		slot.read = read
		slot.rows = rows
		slot.consumed = map[string]bool{consumerKey: true}
	}
	slot.metaMu.Unlock()
	return rows, nil
}

func (r *redisOwnedReader) inspectSubjectForKey(ctx context.Context, consumerKey, subject string) (string, int64, []redis.XMessage, bool, error) {
	slot := r.inspectSlots[subject]
	if slot == nil || consumerKey == "" || strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_OWNED_SCAN")) == "1" {
		return r.inspectSubject(ctx, subject, -1, 0)
	}
	slot.fetchMu.Lock()
	defer slot.fetchMu.Unlock()

	slot.metaMu.Lock()
	ttl := r.observeCacheTTL()
	if ttl > 0 && !slot.dirty && slot.gen > 0 && !slot.consumed[consumerKey] && time.Since(slot.at) <= ttl {
		slot.consumed[consumerKey] = true
		last, pendingCount, unread, skip := slot.last, slot.pendingCount, slot.unread, slot.skipUnread
		slot.metaMu.Unlock()
		return last, pendingCount, unread, skip, nil
	}
	slot.dirty = false
	slot.metaMu.Unlock()

	last, pendingCount, unread, skip, err := r.inspectSubject(ctx, subject, -1, 0)
	if err != nil {
		slot.metaMu.Lock()
		slot.dirty = true
		slot.metaMu.Unlock()
		return "", 0, nil, false, err
	}
	slot.metaMu.Lock()
	if !slot.dirty {
		slot.gen++
		slot.at = time.Now()
		slot.last = last
		slot.pendingCount = pendingCount
		slot.unread = unread
		slot.skipUnread = skip
		slot.consumed = map[string]bool{consumerKey: true}
	}
	slot.metaMu.Unlock()
	return last, pendingCount, unread, skip, nil
}

func (r *redisOwnedReader) fetchSubjectMessages(ctx context.Context, subject string, read bool) ([]redis.XMessage, error) {
	p := r.provider
	m := r.options.Manifest
	options := r.subscribeOptions()
	if err := r.refreshDirectory(ctx); err != nil {
		return nil, err
	}
	budget := m.PendingWindow()
	key := p.streamKey(subject)
	if m.DynamicKeys != nil {
		return r.dynamicSubjectMessages(ctx, subject, read)
	}
	scanStarted := time.Now()
	rows, _, err := r.pendingRows(ctx, subject, read)
	if err != nil {
		return nil, ownershipRedisError(err)
	}
	if read {
		observeRedisKeyedRead(ctx, scanStarted, time.Now(), "pending_scan", key, m.Group, rows)
	}
	if read && m.Window > 0 && budget > 0 {
		readStarted := time.Now()
		entries, err := p.readOwnedSubjectWithPending(ctx, key, subject, options, m.Window)
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, ownershipRedisError(err)
		}
		if len(entries) > 0 {
			readAt := time.Now()
			for _, stream := range entries {
				observeRedisKeyedRead(ctx, readStarted, readAt, "new", key, m.Group, stream.Messages)
				r.metrics.newRead.Add(int64(len(stream.Messages)))
				for _, row := range stream.Messages {
					r.metrics.publishToReadNanos.Add(redisMessageAge(row.ID, readAt).Nanoseconds())
				}
			}
			// 其他实例可能在首次PEL扫描与新读取之间推进游标；新读取只预取，
			// 必须重新扫描最早PEL，不能直接准入本次返回的后序消息。
			rows, _, err = r.pendingRows(ctx, subject, read)
			if err != nil {
				return nil, ownershipRedisError(err)
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return streamIDCompare(rows[i].ID, rows[j].ID) < 0 })
	return rows, nil
}

func (r *redisOwnedReader) selectMessages(subject, key string, rows []redis.XMessage) ([]*Message, error) {
	return r.mapMessages(subject, key, rows, true)
}

// 调度只准入最早前缀；观测必须连同被前序阻挡的工作一起计数。
func (r *redisOwnedReader) mapMessages(subject, key string, rows []redis.XMessage, ordered bool) ([]*Message, error) {
	r.directoryMu.Lock()
	known := make(map[string]bool, len(r.directory))
	for k, v := range r.directory {
		known[k] = v
	}
	r.directoryMu.Unlock()
	orderingScopes := map[string]string{}
	blocked := map[string]bool{}
	result := make([]*Message, 0, len(rows))
	registered := int64(0)
	for _, row := range rows {
		ordering := string(redisMessageData(row.Values["ordering_key"]))
		if ordering == "" {
			return nil, ownership.ErrUnknown
		}
		var data []byte
		if !redisPendingHint(row) {
			data = redisMessageData(row.Values["data"])
		}
		msg := &Message{ID: row.ID, Subject: subject, Data: data, Ack: func() error { return errors.New("ownership: ack only after batch success") }}
		scopeKey, err := r.pendingScope(subject, row)
		if err != nil || scopeKey == "" {
			return nil, ownership.ErrUnknown
		}
		if !known[scopeKey] {
			r.metrics.unregistered.Add(1)
			if ordered {
				blocked[ordering] = true
			}
			continue
		}
		registered++
		if ordered && registered > r.options.Manifest.Window {
			continue
		}
		if previous, ok := orderingScopes[ordering]; ordered && ok && previous != scopeKey {
			blocked[ordering] = true
		}
		if ordered && blocked[ordering] {
			continue
		}
		orderingScopes[ordering] = scopeKey
		if scopeKey == key {
			result = append(result, msg)
		}
	}
	return result, nil
}

func (r *redisOwnedReader) step(ctx context.Context, c ownership.Credential) (bool, error) {
	m := r.options.Manifest
	r.mu.Lock()
	start := r.cursors[c.Key]
	r.cursors[c.Key] = (start + 1) % len(m.Subjects)
	r.mu.Unlock()
	var messages []*Message
	for i := 0; i < len(m.Subjects); i++ {
		idx := (start + i) % len(m.Subjects)
		subject := m.Subjects[idx]
		rows, err := r.subjectMessagesForKey(ctx, c.Key, subject, true)
		if err != nil {
			return false, err
		}
		selected, err := r.selectMessages(subject, c.Key, rows)
		if err != nil {
			return false, err
		}
		remaining := m.MaxBatch - len(messages)
		if len(selected) > remaining {
			selected = selected[:remaining]
		}
		messages = append(messages, selected...)
		if len(messages) >= m.MaxBatch {
			r.mu.Lock()
			r.cursors[c.Key] = (idx + 1) % len(m.Subjects)
			r.mu.Unlock()
			break
		}
	}
	if len(messages) == 0 {
		if r.options.Due == nil {
			return false, nil
		}
		due, err := r.options.Due(ctx, c)
		if err != nil {
			return false, err
		}
		if due < 0 {
			return false, ownership.ErrUnknown
		}
		if due == 0 {
			return false, nil
		}
	}
	if err := r.hydratePending(ctx, c, messages); err != nil {
		r.invalidateMessageSubjects(messages)
		return false, err
	}
	if err := r.claim(ctx, c, messages); err != nil {
		r.invalidateMessageSubjects(messages)
		return false, err
	}
	r.mu.Lock()
	r.inflight[c.Key] = int64(len(messages))
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.inflight, c.Key); r.mu.Unlock() }()
	err := r.runBatch(ctx, c, messages)
	r.invalidateMessageSubjects(messages)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *redisOwnedReader) observe(ctx context.Context, c ownership.Credential) (ownership.Observation, error) {
	o := ownership.Observation{At: time.Now()}
	m := r.options.Manifest
	for _, subject := range m.Subjects {
		rows, err := r.subjectMessagesForKey(ctx, c.Key, subject, false)
		if err != nil {
			return o, err
		}
		selected, err := r.mapMessages(subject, c.Key, rows, false)
		if err != nil {
			return o, err
		}
		if len(selected) > 0 {
			o.WorkVisible = true
		}
		last, pendingCount, unread, _, err := r.inspectSubjectForKey(ctx, c.Key, subject)
		if err != nil {
			return o, err
		}
		if pendingCount > int64(len(rows)) {
			o.Delivered = -1
			if m.DynamicKeys != nil {
				o.CapacityBlocked = true
			}
		} else if o.Delivered >= 0 {
			o.Delivered += int64(len(selected))
		}
		_ = last
		if int64(len(unread)) > m.PendingWindow() {
			visible, err := r.mapMessages(subject, c.Key, unread[:m.PendingWindow()], false)
			if err != nil {
				return o, err
			}
			if len(visible) > 0 {
				o.WorkVisible = true
			}
			o.Unread = -1
			if m.DynamicKeys != nil {
				o.CapacityBlocked = true
			}
		} else {
			selected, err := r.mapMessages(subject, c.Key, unread, false)
			if err != nil {
				return o, err
			}
			if o.Unread >= 0 {
				o.Unread += int64(len(selected))
			}
		}
	}
	r.mu.Lock()
	inflight := r.inflight[c.Key]
	r.mu.Unlock()
	if o.Delivered < 0 {
		o.Queued = -1
	} else {
		o.Queued = max(0, o.Delivered-inflight)
	}
	if r.options.Due != nil {
		due, err := r.options.Due(ctx, c)
		if err != nil {
			return o, err
		}
		if due < 0 {
			return o, ownership.ErrUnknown
		}
		o.Due = due
	}
	return o, nil
}

// refreshDirectory 每个发现间隔至多读一页；消息分类不逐条轮询整份目录。
func (r *redisOwnedReader) refreshDirectory(ctx context.Context) error {
	policy := r.options.Manifest.DynamicKeys
	if policy == nil {
		return nil
	}
	r.directoryMu.Lock()
	defer r.directoryMu.Unlock()
	if time.Now().Before(r.directoryAt) {
		return nil
	}
	store, err := r.provider.OwnershipStore(ctx)
	if err != nil {
		return err
	}
	registry, ok := store.(ownership.KeyRegistry)
	if !ok {
		return ownership.ErrUnsupported
	}
	page, err := registry.ListKeys(ctx, r.options.Manifest, r.directoryNext, policy.PageSize)
	if err != nil {
		return err
	}
	if page.Next != r.directoryNext+len(page.Keys) || page.Next > page.Total || page.Total > policy.MaxKeys {
		return ownership.ErrUnknown
	}
	for _, key := range page.Keys {
		r.directory[key] = true
	}
	r.directoryNext = page.Next
	r.directoryAt = time.Now().Add(policy.RefreshInterval)
	return nil
}
