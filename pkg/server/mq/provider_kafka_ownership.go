// 本文件在 KafkaProvider 上兼容提供 Core 持续归属存储（基于 Redis 租约与目录）及 SubscribeOwnedBatch：
// 不加入共享 Kafka ConsumerGroup（避免非租约持有者分到分区后消息长期滞留），改为仅由持有至少一个归属键的实例直接消费对应起始位点（kgo.ConsumePartitions），
// 按归属键维护 Redis 位点账本并向 Broker 提交所有已登记键的最安全最小连续前缀位点。
package mq

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
)

func (p *KafkaProvider) requireOwnerRedis(ctx context.Context) (*RedisStreamProvider, ownership.Store, error) {
	if p == nil {
		return nil, nil, ErrNotConnected
	}
	p.mu.RLock()
	closed := p.closed
	ownerRedis := p.ownerRedis
	p.mu.RUnlock()
	if closed {
		return nil, nil, ErrNotConnected
	}
	if ownerRedis == nil {
		return nil, nil, ownership.ErrUnsupported
	}
	store, err := ownerRedis.OwnershipStore(ctx)
	if err != nil {
		return nil, nil, err
	}
	return ownerRedis, store, nil
}

func (p *KafkaProvider) SupportsScopedOwnership() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	has := !p.closed && p.ownerRedis != nil
	p.mu.RUnlock()
	return has
}

func (p *KafkaProvider) OwnershipStore(ctx context.Context) (ownership.Store, error) {
	_, store, err := p.requireOwnerRedis(ctx)
	return store, err
}

func (p *KafkaProvider) ProvisionOwnership(ctx context.Context, manifest ownership.Manifest, epochFloor int64) error {
	manifest = manifest.Normalize()
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	if err := r.ProvisionOwnership(ctx, manifest, epochFloor); err != nil {
		return err
	}
	// 清空同 Scope 旧的每键位点哈希，保证干净重建时从当前 Topic 起始位点消费。
	base := r.ownershipBase(manifest.Scope)
	iter := r.client.Scan(ctx, 0, base+":koff:*", 200).Iterator()
	var delKeys []string
	for iter.Next(ctx) {
		delKeys = append(delKeys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return ownershipRedisError(err)
	}
	if len(delKeys) > 0 {
		if err := r.client.Del(ctx, delKeys...).Err(); err != nil {
			return ownershipRedisError(err)
		}
	}
	return nil
}

func (p *KafkaProvider) RecoverOwnership(ctx context.Context, manifest ownership.Manifest, epochFloor int64) error {
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	return r.RecoverOwnership(ctx, manifest, epochFloor)
}

func (p *KafkaProvider) RegisterOwnershipKey(ctx context.Context, m ownership.Manifest, key string) error {
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	return r.RegisterOwnershipKey(ctx, m, key)
}

func (p *KafkaProvider) MigrateOwnershipKeys(ctx context.Context, from, to ownership.Manifest, sqlFloor int64) error {
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	return r.MigrateOwnershipKeys(ctx, from, to, sqlFloor)
}

func (p *KafkaProvider) BindOwnership(ctx context.Context, m ownership.Manifest) error {
	m = m.Normalize()
	if err := m.Validate(); err != nil {
		return err
	}
	r, store, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	actual, err := store.(*redisOwnershipStore).manifest(ctx, m.Scope)
	if err != nil {
		return err
	}
	if actual.Fingerprint() != m.Fingerprint() {
		return ownership.ErrUnknown
	}
	for _, subject := range m.Subjects {
		if err := p.ensureTopic(ctx, p.topicForSubject(subject), nil); err != nil {
			return err
		}
	}
	// 在 Redis 元数据锁里登记 owner-mode marker（Kafka 不存在 Redis XStream/XPENDING，直接绑定标记）
	base := r.ownershipBase(m.Scope)
	marker := ownedRedisMarker(m)
	pipe := r.client.TxPipeline()
	for _, subject := range m.Subjects {
		pipe.Set(ctx, r.ownerLockKey(subject, m.Group), marker, 0)
	}
	pipe.HSet(ctx, base+":meta", "enabled", "1")
	_, err = pipe.Exec(ctx)
	return ownershipRedisError(err)
}

func (p *KafkaProvider) UnbindOwnership(ctx context.Context, m ownership.Manifest) error {
	m = m.Normalize()
	if err := m.Validate(); err != nil {
		return err
	}
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	return r.UnbindOwnership(ctx, m)
}

const (
	defaultOwnedMaxBufferedMessages int   = 8192
	defaultOwnedMaxBufferedBytes    int64 = 64 << 20
	ownedEnvelopeFixedOverhead            = 256
)

var errOwnedAckAfterBatchOnly = errors.New("ownership: ack only after batch success")

func ownedAckErrFn() error {
	return errOwnedAckAfterBatchOnly
}

func ownedEnvelopeApproxBytes(dataLen int, subject, topic string) int64 {
	if dataLen < 0 {
		dataLen = 0
	}
	return int64(ownedEnvelopeFixedOverhead + dataLen + len(subject) + len(topic))
}

type ownedFetchClient interface {
	PollEachPartition(context.Context, func(kgo.FetchTopicPartition))
	PauseFetchTopics(...string) []string
	ResumeFetchTopics(...string)
	Close()
}

type kgoOwnedFetchClient struct {
	cl *kgo.Client
}

func (c *kgoOwnedFetchClient) PollEachPartition(ctx context.Context, fn func(kgo.FetchTopicPartition)) {
	fetches := c.cl.PollFetches(ctx)
	if ctx.Err() != nil {
		return
	}
	fetches.EachPartition(fn)
}

func (c *kgoOwnedFetchClient) PauseFetchTopics(topics ...string) []string {
	return c.cl.PauseFetchTopics(topics...)
}

func (c *kgoOwnedFetchClient) ResumeFetchTopics(topics ...string) {
	c.cl.ResumeFetchTopics(topics...)
}

func (c *kgoOwnedFetchClient) Close() {
	c.cl.Close()
}

func defaultNewOwnedFetchClient(
	brokers []string,
	desired map[string]map[int32]kgo.Offset,
	fetchMaxBytes int32,
) (ownedFetchClient, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(brokers...),
		kgo.ConsumePartitions(desired),
	}
	if fetchMaxBytes > 0 {
		opts = append(opts, kgo.FetchMaxBytes(fetchMaxBytes))
	}
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &kgoOwnedFetchClient{cl: cl}, nil
}

type kafkaOwnedEnvelope struct {
	msg         *Message
	scopeKey    string
	topic       string
	partition   int32
	offset      int64
	epoch       int32
	approxBytes int64
}

type ownedKeyCursor struct {
	key         string
	queue       []*kafkaOwnedEnvelope
	queuedBytes int64
	inflight    int64
	trackers    map[string]map[int32]*kafkaPartitionTracker
	maxEnqueued map[string]map[int32]int64
	dirty       bool
	lastSeen    time.Time
}

type kafkaOwnedReader struct {
	provider       *KafkaProvider
	options        OwnedReliableOptions
	handler        func(context.Context, ownership.Credential, []*Message) error
	topics         []string
	topicToSubject map[string]string
	base           string
	ownerRedis     *RedisStreamProvider
	newFetchClient func([]string, map[string]map[int32]kgo.Offset, int32) (ownedFetchClient, error)

	ctx     context.Context
	cancel  context.CancelFunc
	ctrlCh  chan struct{}
	drainCh chan struct{}

	mu                 sync.Mutex
	known              map[string]bool
	localOwned         map[string]*ownedKeyCursor
	fetchCursor        map[string]map[int32]int64
	totalQueued        int64
	totalQueuedBytes   int64
	highMsgs           int64
	lowMsgs            int64
	highBytes          int64
	lowBytes           int64
	directoryNext      int
	directoryAt        time.Time
	lastFlush          time.Time
	reopenNeeded       bool
	clientCancel       context.CancelFunc
	lastGroupCommitted map[string]map[int32]int64
	hasGroupCommitted  map[string]map[int32]bool

	flushMu  sync.Mutex
	wakeMu   sync.Mutex
	wakeSubs map[chan struct{}]struct{}
	wg       sync.WaitGroup
}

func ownedKoffRedisKey(base, key string) string {
	return base + ":koff:" + ownershipDigest(key)
}

func ownedTopicPartField(topic string, partition int32) string {
	return topic + ":" + strconv.FormatInt(int64(partition), 10)
}

func parseOwnedTopicPartField(field string) (string, int32, bool) {
	idx := strings.LastIndexByte(field, ':')
	if idx <= 0 || idx+1 >= len(field) {
		return "", 0, false
	}
	part64, err := strconv.ParseInt(field[idx+1:], 10, 32)
	if err != nil || part64 < 0 {
		return "", 0, false
	}
	return field[:idx], int32(part64), true
}

func (p *KafkaProvider) SubscribeOwnedBatch(
	ctx context.Context,
	options OwnedReliableOptions,
	handler func(context.Context, ownership.Credential, []*Message) error,
) (*ownership.Runtime, error) {
	options.Manifest = options.Manifest.Normalize()
	m := options.Manifest
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if handler == nil || options.Key == nil || options.Activate == nil || options.InstanceID == "" || options.SessionID == "" || (options.Due == nil && !options.NoDueTasks) || (options.Due != nil && options.NoDueTasks) {
		return nil, ownership.ErrUnknown
	}
	if options.MaxOwned == 0 {
		options.MaxOwned = 4
	}
	r, store, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return nil, err
	}
	actual, err := store.(*redisOwnershipStore).manifest(ctx, m.Scope)
	if err != nil {
		return nil, err
	}
	if actual.Fingerprint() != m.Fingerprint() {
		return nil, ownership.ErrUnknown
	}
	topics := make([]string, 0, len(m.Subjects))
	topicToSubject := make(map[string]string, len(m.Subjects))
	for _, subject := range m.Subjects {
		marker, err := r.client.Get(ctx, r.ownerLockKey(subject, m.Group)).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, err
		}
		if err == nil && marker != "" && marker != ownedRedisMarker(m) {
			return nil, ErrReliableGroupModeConflict
		}
		t := p.topicForSubject(subject)
		if err := p.ensureTopic(ctx, t, nil); err != nil {
			return nil, err
		}
		topics = append(topics, t)
		topicToSubject[t] = subject
	}

	known := make(map[string]bool, len(m.Keys))
	for _, k := range m.Keys {
		known[k] = true
	}

	readerCtx, readerCancel := context.WithCancel(context.Background())
	reader := &kafkaOwnedReader{
		provider:           p,
		options:            options,
		handler:            handler,
		topics:             topics,
		topicToSubject:     topicToSubject,
		base:               r.ownershipBase(m.Scope),
		ownerRedis:         r,
		ctx:                readerCtx,
		cancel:             readerCancel,
		ctrlCh:             make(chan struct{}, 1),
		drainCh:            make(chan struct{}, 1),
		known:              known,
		localOwned:         make(map[string]*ownedKeyCursor),
		fetchCursor:        make(map[string]map[int32]int64),
		lastGroupCommitted: make(map[string]map[int32]int64),
		hasGroupCommitted:  make(map[string]map[int32]bool),
		wakeSubs:           make(map[chan struct{}]struct{}),
	}
	reader.mu.Lock()
	reader.configureBackpressureLimitsLocked()
	reader.mu.Unlock()
	if err := reader.refreshDirectory(ctx); err != nil {
		readerCancel()
		return nil, err
	}

	reader.wg.Add(2)
	go reader.pollLoop()
	go reader.flushLoop()

	stopKey := "ownership|" + m.Scope + "|" + options.InstanceID + "|" + options.SessionID
	stop := p.registerSubscription(stopKey, func() {
		readerCancel()
		reader.triggerClientReopen()
		reader.wg.Wait()
	})

	runtime, err := ownership.StartRuntime(ctx, store, ownership.Options{
		Manifest:        m,
		InstanceID:      options.InstanceID,
		SessionID:       options.SessionID,
		MaxOwned:        options.MaxOwned,
		Activate:        reader.activate,
		Restore:         options.Restore,
		Step:            reader.step,
		Observe:         reader.observe,
		SubscribeWakeup: reader.subscribeWakeup,
	})
	if err != nil {
		stop()
		return nil, err
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		<-runtime.Done()
		stop()
	}()
	return runtime, nil
}

func (r *kafkaOwnedReader) subscribeWakeup() (<-chan struct{}, func()) {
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

func (r *kafkaOwnedReader) signalWakeup() {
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

func (r *kafkaOwnedReader) triggerClientReopen() {
	r.mu.Lock()
	r.reopenNeeded = true
	cancel := r.clientCancel
	r.clientCancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case r.ctrlCh <- struct{}{}:
	default:
	}
}

func (r *kafkaOwnedReader) signalCtrl() {
	select {
	case r.ctrlCh <- struct{}{}:
	default:
	}
}

func (r *kafkaOwnedReader) signalDrain() {
	if r.drainCh == nil {
		return
	}
	select {
	case r.drainCh <- struct{}{}:
	default:
	}
}

func (r *kafkaOwnedReader) configureBackpressureLimitsLocked() {
	hiMsgs := int64(defaultOwnedMaxBufferedMessages)
	hiBytes := defaultOwnedMaxBufferedBytes
	var fetchMax int64
	if r.provider != nil {
		if r.provider.cfg.OwnedMaxBufferedMessages > 0 {
			hiMsgs = int64(r.provider.cfg.OwnedMaxBufferedMessages)
		}
		if r.provider.cfg.OwnedMaxBufferedBytes > 0 {
			hiBytes = r.provider.cfg.OwnedMaxBufferedBytes
		}
		if r.provider.cfg.FetchMaxBytes > 0 {
			fetchMax = int64(r.provider.cfg.FetchMaxBytes)
		}
	}
	if fetchMax > 0 && hiBytes < 2*fetchMax {
		hiBytes = 2 * fetchMax
	}
	if r.highMsgs <= 0 {
		r.highMsgs = hiMsgs
	}
	if r.lowMsgs <= 0 {
		r.lowMsgs = max(int64(1), r.highMsgs/2)
	}
	if r.highBytes <= 0 {
		r.highBytes = hiBytes
	}
	if r.lowBytes <= 0 {
		r.lowBytes = max(int64(1), r.highBytes/2)
	}
}

func (r *kafkaOwnedReader) addQueuedLocked(deltaMsgs, deltaBytes int64) {
	prevMsgs := r.totalQueued
	prevBytes := r.totalQueuedBytes
	r.totalQueued = max(int64(0), r.totalQueued+deltaMsgs)
	r.totalQueuedBytes = max(int64(0), r.totalQueuedBytes+deltaBytes)
	if r.provider != nil {
		if d := r.totalQueued - prevMsgs; d != 0 {
			r.provider.deliveryMetrics.ownedQueuedMessages.Add(d)
		}
		if d := r.totalQueuedBytes - prevBytes; d != 0 {
			r.provider.deliveryMetrics.ownedQueuedBytes.Add(d)
		}
	}
}

func (r *kafkaOwnedReader) refreshDirectory(ctx context.Context) error {
	policy := r.options.Manifest.DynamicKeys
	if policy == nil {
		return nil
	}
	r.mu.Lock()
	if time.Now().Before(r.directoryAt) {
		r.mu.Unlock()
		return nil
	}
	next := r.directoryNext
	r.mu.Unlock()

	_, store, err := r.provider.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	registry, ok := store.(ownership.KeyRegistry)
	if !ok {
		return ownership.ErrUnsupported
	}
	var loaded []string
	for {
		page, err := registry.ListKeys(ctx, r.options.Manifest, next, policy.PageSize)
		if err != nil {
			return err
		}
		loaded = append(loaded, page.Keys...)
		next = page.Next
		if page.Next >= page.Total || len(page.Keys) == 0 {
			break
		}
	}
	r.mu.Lock()
	for _, k := range loaded {
		r.known[k] = true
	}
	r.directoryNext = next
	r.directoryAt = time.Now().Add(policy.RefreshInterval)
	r.mu.Unlock()
	return nil
}

func (r *kafkaOwnedReader) activate(ctx context.Context, c ownership.Credential) error {
	if err := r.options.Activate(ctx, c); err != nil {
		return err
	}
	r.provider.mu.RLock()
	adm := r.provider.admin
	r.provider.mu.RUnlock()
	if adm == nil {
		return ErrNotConnected
	}
	koffKey := ownedKoffRedisKey(r.base, c.Key)
	redisOffsets, err := r.ownerRedis.client.HGetAll(ctx, koffKey).Result()
	if err != nil {
		return ownershipRedisError(err)
	}
	starts, err := adm.ListStartOffsets(ctx, r.topics...)
	if err != nil {
		return err
	}
	ends, err := adm.ListEndOffsets(ctx, r.topics...)
	if err != nil {
		return err
	}

	var groupCommitted kadm.OffsetResponses
	hasGroup := false
	needGroupFallback := false
	for _, topic := range r.topics {
		for part, endResp := range ends[topic] {
			if endResp.Err != nil {
				continue
			}
			if _, ok := redisOffsets[ownedTopicPartField(topic, part)]; !ok {
				needGroupFallback = true
				break
			}
		}
		if needGroupFallback {
			break
		}
	}
	if needGroupFallback {
		if fetched, ferr := adm.FetchOffsetsForTopics(ctx, r.options.Manifest.Group, r.topics...); ferr == nil {
			groupCommitted = fetched
			hasGroup = true
		}
	}

	ks := &ownedKeyCursor{
		key:         c.Key,
		trackers:    make(map[string]map[int32]*kafkaPartitionTracker, len(r.topics)),
		maxEnqueued: make(map[string]map[int32]int64, len(r.topics)),
		lastSeen:    time.Now(),
	}
	initHSet := make(map[string]any)
	for _, topic := range r.topics {
		topicStarts := starts[topic]
		topicEnds := ends[topic]
		tmap := make(map[int32]*kafkaPartitionTracker, len(topicEnds))
		emap := make(map[int32]int64, len(topicEnds))
		for part, endResp := range topicEnds {
			if endResp.Err != nil {
				continue
			}
			startResp := topicStarts[part]
			if startResp.Err != nil {
				continue
			}
			startOff := startResp.Offset
			endOff := endResp.Offset
			field := ownedTopicPartField(topic, part)
			nextOff := startOff
			if raw, ok := redisOffsets[field]; ok {
				if parsed, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
					nextOff = parsed
				}
			} else if hasGroup {
				if co, ok := groupCommitted.Lookup(topic, part); ok && co.Err == nil && co.At >= startOff {
					nextOff = co.At
				}
			}
			if nextOff < startOff || nextOff > endOff {
				nextOff = startOff
			}
			tmap[part] = newKafkaPartitionTrackerAt(topic, part, nextOff)
			emap[part] = nextOff - 1
			initHSet[field] = strconv.FormatInt(nextOff, 10)
		}
		ks.trackers[topic] = tmap
		ks.maxEnqueued[topic] = emap
	}
	if len(initHSet) > 0 {
		if err := r.ownerRedis.client.HSet(ctx, koffKey, initHSet).Err(); err != nil {
			return ownershipRedisError(err)
		}
	}

	var replaced bool
	r.mu.Lock()
	r.known[c.Key] = true
	if prev := r.localOwned[c.Key]; prev != nil && prev != ks {
		if n := int64(len(prev.queue)); n > 0 || prev.queuedBytes > 0 {
			r.addQueuedLocked(-n, -prev.queuedBytes)
			prev.queue = nil
			prev.queuedBytes = 0
			replaced = true
		}
	}
	r.localOwned[c.Key] = ks
	needReopen := r.clientCancel == nil
	if !needReopen {
		for topic, pm := range ks.maxEnqueued {
			fcTopic := r.fetchCursor[topic]
			for part, maxEnq := range pm {
				fc, ok := fcTopic[part]
				if !ok || (maxEnq+1) < fc {
					needReopen = true
					break
				}
			}
			if needReopen {
				break
			}
		}
	}
	var oldCancel context.CancelFunc
	if needReopen {
		r.reopenNeeded = true
		oldCancel = r.clientCancel
		r.clientCancel = nil
	}
	r.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if needReopen {
		r.signalCtrl()
	}
	if replaced {
		r.signalDrain()
	}
	_ = r.flushDirtyAndFrontier(ctx, true)
	return nil
}

func (r *kafkaOwnedReader) computeMinStartOffsetsLocked() (map[string]map[int32]kgo.Offset, map[string]map[int32]int64) {
	mins := make(map[string]map[int32]int64)
	for _, ks := range r.localOwned {
		for topic, pm := range ks.maxEnqueued {
			m := mins[topic]
			if m == nil {
				m = make(map[int32]int64, len(pm))
				mins[topic] = m
			}
			for part, maxEnq := range pm {
				nextOff := maxEnq + 1
				if cur, ok := m[part]; !ok || nextOff < cur {
					m[part] = nextOff
				}
			}
		}
	}
	desired := make(map[string]map[int32]kgo.Offset, len(mins))
	for topic, pm := range mins {
		km := make(map[int32]kgo.Offset, len(pm))
		for part, off := range pm {
			km[part] = kgo.NewOffset().At(off)
		}
		desired[topic] = km
	}
	return desired, mins
}

func (r *kafkaOwnedReader) waitBackpressure(clientCtx context.Context, cl ownedFetchClient) bool {
	r.mu.Lock()
	if r.ctx.Err() != nil || clientCtx.Err() != nil || r.reopenNeeded || len(r.localOwned) == 0 {
		r.mu.Unlock()
		return false
	}
	if r.highMsgs <= 0 || r.highBytes <= 0 {
		r.configureBackpressureLimitsLocked()
	}
	hiM, loM := r.highMsgs, r.lowMsgs
	hiB, loB := r.highBytes, r.lowBytes
	overHigh := (hiM > 0 && r.totalQueued >= hiM) || (hiB > 0 && r.totalQueuedBytes >= hiB)
	r.mu.Unlock()
	if !overHigh {
		return true
	}

	cl.PauseFetchTopics(r.topics...)
	if r.provider != nil {
		r.provider.deliveryMetrics.ownedBackpressurePauses.Add(1)
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		r.mu.Lock()
		if r.ctx.Err() != nil || clientCtx.Err() != nil || r.reopenNeeded || len(r.localOwned) == 0 {
			r.mu.Unlock()
			cl.ResumeFetchTopics(r.topics...)
			return false
		}
		belowLow := (hiM <= 0 || r.totalQueued <= loM) && (hiB <= 0 || r.totalQueuedBytes <= loB)
		r.mu.Unlock()
		if belowLow {
			cl.ResumeFetchTopics(r.topics...)
			return true
		}

		select {
		case <-r.ctx.Done():
			cl.ResumeFetchTopics(r.topics...)
			return false
		case <-clientCtx.Done():
			cl.ResumeFetchTopics(r.topics...)
			return false
		case <-r.ctrlCh:
			// Check reopenNeeded / owned==0 on loop top; keep ctrl signal lossless if spurious.
		case <-r.drainCh:
		case <-ticker.C:
		}
	}
}

func (r *kafkaOwnedReader) pollLoop() {
	defer r.wg.Done()
	var cl ownedFetchClient
	var clientCtx context.Context
	var clientCancel context.CancelFunc
	defer func() {
		if clientCancel != nil {
			clientCancel()
		}
		if cl != nil {
			cl.Close()
		}
		r.mu.Lock()
		if r.totalQueued > 0 || r.totalQueuedBytes > 0 {
			r.addQueuedLocked(-r.totalQueued, -r.totalQueuedBytes)
		}
		for _, ks := range r.localOwned {
			ks.queue = nil
			ks.queuedBytes = 0
		}
		r.mu.Unlock()
		fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.flushDirtyAndFrontier(fctx, true)
		fcancel()
	}()

	for {
		if r.ctx.Err() != nil {
			return
		}
		r.mu.Lock()
		needReopen := r.reopenNeeded
		ownedCount := len(r.localOwned)
		var desired map[string]map[int32]kgo.Offset
		var desiredInt map[string]map[int32]int64
		if (cl == nil || needReopen) && ownedCount > 0 {
			desired, desiredInt = r.computeMinStartOffsetsLocked()
			r.reopenNeeded = false
		} else if ownedCount == 0 {
			r.reopenNeeded = false
		}
		r.mu.Unlock()

		if ownedCount == 0 {
			if cl != nil {
				clientCancel()
				cl.Close()
				cl = nil
				clientCancel = nil
			}
			select {
			case <-r.ctx.Done():
				return
			case <-r.ctrlCh:
				continue
			}
		}

		if cl == nil || needReopen {
			if cl != nil {
				clientCancel()
				cl.Close()
				cl = nil
				clientCancel = nil
			}
			if len(desired) == 0 {
				select {
				case <-r.ctx.Done():
					return
				case <-r.ctrlCh:
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			newCtx, newCancel := context.WithCancel(r.ctx)
			createClient := r.newFetchClient
			if createClient == nil {
				createClient = defaultNewOwnedFetchClient
			}
			var brokers []string
			var fetchMaxBytes int32
			if r.provider != nil {
				brokers = r.provider.brokers
				fetchMaxBytes = r.provider.cfg.FetchMaxBytes
			}
			newCl, err := createClient(brokers, desired, fetchMaxBytes)
			if err != nil {
				newCancel()
				select {
				case <-r.ctx.Done():
					return
				case <-r.ctrlCh:
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			r.mu.Lock()
			if r.reopenNeeded || len(r.localOwned) == 0 {
				r.mu.Unlock()
				newCancel()
				newCl.Close()
				continue
			}
			r.fetchCursor = desiredInt
			r.clientCancel = newCancel
			r.mu.Unlock()
			cl = newCl
			clientCtx = newCtx
			clientCancel = newCancel
		}

		if !r.waitBackpressure(clientCtx, cl) {
			continue
		}
		type decodedRec struct {
			msg      *Message
			scopeKey string
			err      error
			offset   int64
			epoch    int32
		}
		var arrived bool
		cl.PollEachPartition(clientCtx, func(fp kgo.FetchTopicPartition) {
			subject := r.topicToSubject[fp.Topic]
			if subject == "" || len(fp.Records) == 0 {
				return
			}
			items := make([]decodedRec, len(fp.Records))
			for i, rec := range fp.Records {
				msg := &Message{
					ID:      kafkaRecordID(rec),
					Subject: subject,
					Data:    rec.Value,
					Ack:     ownedAckErrFn,
				}
				scopeKey, keyErr := r.options.Key(msg)
				items[i] = decodedRec{
					msg:      msg,
					scopeKey: scopeKey,
					err:      keyErr,
					offset:   rec.Offset,
					epoch:    rec.LeaderEpoch,
				}
			}

			r.mu.Lock()
			fc := r.fetchCursor[fp.Topic]
			if fc == nil {
				fc = make(map[int32]int64)
				r.fetchCursor[fp.Topic] = fc
			}
			lastItem := items[len(items)-1]
			if lastItem.offset+1 > fc[fp.Partition] {
				fc[fp.Partition] = lastItem.offset + 1
			}
			for _, ks := range r.localOwned {
				tmap := ks.trackers[fp.Topic]
				if tmap == nil {
					tmap = make(map[int32]*kafkaPartitionTracker)
					ks.trackers[fp.Topic] = tmap
				}
				tr := tmap[fp.Partition]
				if tr == nil {
					tr = newKafkaPartitionTracker(fp.Topic, fp.Partition)
					tmap[fp.Partition] = tr
				}
				emap := ks.maxEnqueued[fp.Topic]
				if emap == nil {
					emap = make(map[int32]int64)
					ks.maxEnqueued[fp.Topic] = emap
				}
				prevEnq, hasPrev := emap[fp.Partition]
				for _, item := range items {
					if hasPrev && item.offset <= prevEnq {
						continue
					}
					prevEnq = item.offset
					hasPrev = true
					emap[fp.Partition] = item.offset
					tr.enqueueOne(item.offset, item.epoch)
					if item.err != nil || item.scopeKey == "" || item.scopeKey != ks.key {
						if tr.markDoneOne(item.offset) {
							ks.dirty = true
						}
						continue
					}
					approx := ownedEnvelopeApproxBytes(len(item.msg.Data), item.msg.Subject, fp.Topic)
					ks.queue = append(ks.queue, &kafkaOwnedEnvelope{
						msg:         item.msg,
						scopeKey:    item.scopeKey,
						topic:       fp.Topic,
						partition:   fp.Partition,
						offset:      item.offset,
						epoch:       item.epoch,
						approxBytes: approx,
					})
					ks.queuedBytes += approx
					r.addQueuedLocked(1, approx)
					arrived = true
				}
			}
			r.mu.Unlock()
		})
		if r.ctx.Err() != nil {
			return
		}
		if arrived {
			r.signalWakeup()
		}
	}
}

func (r *kafkaOwnedReader) flushLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.evictStaleOwned()
			_ = r.flushDirtyAndFrontier(r.ctx, false)
		}
	}
}

func (r *kafkaOwnedReader) evictStaleOwned() {
	evictAfter := max(2*r.options.Manifest.Timing.Lease, 15*time.Second)
	now := time.Now()
	var oldCancel context.CancelFunc
	var signalClose bool
	var drained bool
	r.mu.Lock()
	for key, ks := range r.localOwned {
		if now.Sub(ks.lastSeen) > evictAfter {
			if n := int64(len(ks.queue)); n > 0 || ks.queuedBytes > 0 {
				r.addQueuedLocked(-n, -ks.queuedBytes)
				ks.queue = nil
				ks.queuedBytes = 0
				drained = true
			}
			delete(r.localOwned, key)
			if len(r.localOwned) == 0 {
				r.fetchCursor = make(map[string]map[int32]int64)
				drained = true
				if r.clientCancel != nil {
					r.reopenNeeded = true
					oldCancel = r.clientCancel
					r.clientCancel = nil
					signalClose = true
				}
			}
		}
	}
	r.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	if signalClose {
		r.signalCtrl()
	}
	if drained {
		r.signalDrain()
	}
}

func (r *kafkaOwnedReader) flushDirtyAndFrontier(ctx context.Context, force bool) error {
	if r.ownerRedis == nil || r.ownerRedis.client == nil {
		return nil
	}
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	if ctx == nil || ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}
	if err := r.refreshDirectory(ctx); err != nil && !force {
		return err
	}

	type dirtyKeyBatch struct {
		key    string
		fields map[string]any
	}
	var dirtyKeys []dirtyKeyBatch

	r.mu.Lock()
	now := time.Now()
	if !force && !r.lastFlush.IsZero() && now.Sub(r.lastFlush) < 200*time.Millisecond {
		r.mu.Unlock()
		return nil
	}
	for _, ks := range r.localOwned {
		if !ks.dirty {
			continue
		}
		fields := make(map[string]any)
		for topic, tmap := range ks.trackers {
			for part, tr := range tmap {
				if eo, ok := tr.takeCommit(); ok {
					fields[ownedTopicPartField(topic, part)] = strconv.FormatInt(eo.Offset, 10)
				}
			}
		}
		ks.dirty = false
		if len(fields) > 0 {
			dirtyKeys = append(dirtyKeys, dirtyKeyBatch{key: ks.key, fields: fields})
		}
	}
	knownList := make([]string, 0, len(r.known))
	for k := range r.known {
		knownList = append(knownList, k)
	}
	r.lastFlush = now
	r.mu.Unlock()

	if len(dirtyKeys) > 0 {
		pipe := r.ownerRedis.client.TxPipeline()
		for _, item := range dirtyKeys {
			pipe.HSet(ctx, ownedKoffRedisKey(r.base, item.key), item.fields)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return ownershipRedisError(err)
		}
	}
	if len(knownList) == 0 {
		return nil
	}

	pipe := r.ownerRedis.client.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(knownList))
	for i, k := range knownList {
		cmds[i] = pipe.HGetAll(ctx, ownedKoffRedisKey(r.base, k))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return ownershipRedisError(err)
	}

	safeMin := make(map[string]map[int32]int64)
	for i, cmd := range cmds {
		m, err := cmd.Result()
		if err != nil || len(m) == 0 {
			// 有已登记键尚未完成激活初始化时暂不推进消费组安全位点
			return nil
		}
		parsed := make(map[string]map[int32]int64)
		for field, raw := range m {
			topic, part, ok := parseOwnedTopicPartField(field)
			if !ok {
				continue
			}
			off, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil || off < 0 {
				continue
			}
			tm := parsed[topic]
			if tm == nil {
				tm = make(map[int32]int64)
				parsed[topic] = tm
			}
			tm[part] = off
		}
		if i == 0 {
			safeMin = parsed
			continue
		}
		for topic, sm := range safeMin {
			pm := parsed[topic]
			if pm == nil {
				delete(safeMin, topic)
				continue
			}
			for part, curMin := range sm {
				val, ok := pm[part]
				if !ok {
					delete(sm, part)
					continue
				}
				if val < curMin {
					sm[part] = val
				}
			}
		}
	}

	r.provider.mu.RLock()
	adm := r.provider.admin
	r.provider.mu.RUnlock()
	if adm == nil {
		return ErrNotConnected
	}

	var offs kadm.Offsets
	toCommit := make(map[string]map[int32]int64)
	r.mu.Lock()
	for topic, pm := range safeMin {
		prevTopic := r.lastGroupCommitted[topic]
		hasTopic := r.hasGroupCommitted[topic]
		for part, safeOff := range pm {
			already := hasTopic != nil && hasTopic[part]
			prevOff := int64(-1)
			if prevTopic != nil {
				prevOff = prevTopic[part]
			}
			if already && safeOff <= prevOff {
				continue
			}
			offs.AddOffset(topic, part, safeOff, -1)
			cm := toCommit[topic]
			if cm == nil {
				cm = make(map[int32]int64)
				toCommit[topic] = cm
			}
			cm[part] = safeOff
		}
	}
	r.mu.Unlock()

	if len(toCommit) == 0 {
		return nil
	}
	resps, err := adm.CommitOffsets(ctx, r.options.Manifest.Group, offs)
	if err != nil {
		return err
	}
	r.mu.Lock()
	for topic, cm := range toCommit {
		if r.lastGroupCommitted[topic] == nil {
			r.lastGroupCommitted[topic] = make(map[int32]int64)
		}
		if r.hasGroupCommitted[topic] == nil {
			r.hasGroupCommitted[topic] = make(map[int32]bool)
		}
		for part, off := range cm {
			if resp, ok := resps.Lookup(topic, part); ok && resp.Err != nil {
				continue
			}
			r.lastGroupCommitted[topic][part] = off
			r.hasGroupCommitted[topic][part] = true
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *kafkaOwnedReader) step(ctx context.Context, c ownership.Credential) (bool, error) {
	if err := r.refreshDirectory(ctx); err != nil {
		return false, err
	}
	maxBatch := r.options.Manifest.MaxBatch
	if maxBatch <= 0 {
		maxBatch = 64
	}
	r.mu.Lock()
	ks := r.localOwned[c.Key]
	if ks == nil {
		r.mu.Unlock()
		return false, ownership.ErrNotReady
	}
	ks.lastSeen = time.Now()
	queued := ks.queue
	if len(queued) == 0 {
		r.mu.Unlock()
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
		return due > 0, nil
	}
	take := min(len(queued), maxBatch)
	selected := append([]*kafkaOwnedEnvelope(nil), queued[:take]...)
	ks.inflight = int64(len(selected))
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		if cur := r.localOwned[c.Key]; cur == ks {
			ks.inflight = 0
		}
		r.mu.Unlock()
	}()

	msgs := make([]*Message, len(selected))
	for i, s := range selected {
		msgs[i] = s.msg
	}
	if err := r.handler(ctx, c, msgs); err != nil {
		return false, err
	}

	// 从本键队列移除并推进对应 (topic, partition) 连续前缀位点
	r.mu.Lock()
	var pop int
	var emptyAfter bool
	if r.localOwned[c.Key] == ks {
		cur := ks.queue
		pop = min(len(cur), len(selected))
		var freedBytes int64
		if pop > 0 {
			for i := 0; i < pop; i++ {
				freedBytes += cur[i].approxBytes
			}
			rem := len(cur) - pop
			copy(cur, cur[pop:])
			for i := rem; i < len(cur); i++ {
				cur[i] = nil
			}
			cur = cur[:rem]
			if len(cur) == 0 && cap(cur) > 256 {
				cur = nil
			} else if cap(cur) >= 1024 && len(cur)*4 <= cap(cur) {
				shrunk := make([]*kafkaOwnedEnvelope, len(cur))
				copy(shrunk, cur)
				cur = shrunk
			}
			ks.queue = cur
			ks.queuedBytes = max(int64(0), ks.queuedBytes-freedBytes)
			r.addQueuedLocked(-int64(pop), -freedBytes)
		}
		emptyAfter = len(ks.queue) == 0
		byPart := make(map[string]map[int32][]int64)
		for _, s := range selected {
			pm := byPart[s.topic]
			if pm == nil {
				pm = make(map[int32][]int64)
				byPart[s.topic] = pm
			}
			pm[s.partition] = append(pm[s.partition], s.offset)
		}
		for topic, pm := range byPart {
			for part, offs := range pm {
				sort.Slice(offs, func(i, j int) bool { return offs[i] < offs[j] })
				if tr := ks.trackers[topic][part]; tr != nil && tr.markDoneOffsets(offs) {
					ks.dirty = true
				}
			}
		}
	}
	r.mu.Unlock()
	if pop > 0 {
		r.signalDrain()
	}

	_ = r.flushDirtyAndFrontier(ctx, emptyAfter)
	return true, nil
}

func (r *kafkaOwnedReader) observe(ctx context.Context, c ownership.Credential) (ownership.Observation, error) {
	if err := r.refreshDirectory(ctx); err != nil {
		return ownership.Observation{}, err
	}
	r.mu.Lock()
	ks := r.localOwned[c.Key]
	var queued, inflight int64
	if ks != nil {
		ks.lastSeen = time.Now()
		queued = int64(len(ks.queue))
		inflight = ks.inflight
	}
	r.mu.Unlock()
	o := ownership.Observation{
		At:          time.Now(),
		WorkVisible: queued > 0 || inflight > 0,
		Delivered:   queued,
		Queued:      max(int64(0), queued-inflight),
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

var (
	_ = json.Marshal
	_ = strconv.Itoa
	_ = strings.TrimSpace
)
