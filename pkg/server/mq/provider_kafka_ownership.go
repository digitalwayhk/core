// 本文件在 KafkaProvider 上兼容提供 Core 持续归属存储（基于 Redis 租约与目录）及 SubscribeOwnedBatch，
// 让 Funds/Quotations/Gateway 在切换 Redpanda 后无缝延续持续归属与 WS 引用协调语义。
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
	r, _, err := p.requireOwnerRedis(ctx)
	if err != nil {
		return err
	}
	return r.ProvisionOwnership(ctx, manifest, epochFloor)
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

type kafkaOwnedEnvelope struct {
	msg        *Message
	scopeKey   string
	topic      string
	partition  int32
	offset     int64
	epoch      int32
}

type kafkaOwnedReader struct {
	provider        *KafkaProvider
	options         OwnedReliableOptions
	handler         func(context.Context, ownership.Credential, []*Message) error
	topicToSubject  map[string]string
	cl              *kgo.Client
	ctx             context.Context
	cancel          context.CancelFunc

	mu         sync.Mutex
	known      map[string]bool
	byScope    map[string][]*kafkaOwnedEnvelope
	inflight   map[string]int64
	trackers   map[string]map[int32]*kafkaPartitionTracker
	directoryNext int
	directoryAt   time.Time

	wakeMu   sync.Mutex
	wakeSubs map[chan struct{}]struct{}
	wg       sync.WaitGroup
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
		provider:       p,
		options:        options,
		handler:        handler,
		topicToSubject: topicToSubject,
		ctx:            readerCtx,
		cancel:         readerCancel,
		known:          known,
		byScope:        make(map[string][]*kafkaOwnedEnvelope),
		inflight:       make(map[string]int64),
		trackers:       make(map[string]map[int32]*kafkaPartitionTracker),
		wakeSubs:       make(map[chan struct{}]struct{}),
	}

	cl, err := kgo.NewClient(
		kgo.SeedBrokers(p.brokers...),
		kgo.ConsumerGroup(m.Group),
		kgo.ConsumeTopics(topics...),
		kgo.DisableAutoCommit(),
		kgo.FetchMaxBytes(p.cfg.FetchMaxBytes),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
	)
	if err != nil {
		readerCancel()
		return nil, err
	}
	reader.cl = cl
	reader.wg.Add(1)
	go reader.pollLoop()

	stopKey := "ownership|" + m.Scope + "|" + options.InstanceID + "|" + options.SessionID
	stop := p.registerSubscription(stopKey, func() {
		readerCancel()
		cl.Close()
		reader.wg.Wait()
	})

	runtime, err := ownership.StartRuntime(ctx, store, ownership.Options{
		Manifest:        m,
		InstanceID:      options.InstanceID,
		SessionID:       options.SessionID,
		MaxOwned:        options.MaxOwned,
		Activate:        options.Activate,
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
	page, err := registry.ListKeys(ctx, r.options.Manifest, next, policy.PageSize)
	if err != nil {
		return err
	}
	r.mu.Lock()
	for _, k := range page.Keys {
		r.known[k] = true
	}
	r.directoryNext = page.Next
	r.directoryAt = time.Now().Add(policy.RefreshInterval)
	r.mu.Unlock()
	return nil
}

func (r *kafkaOwnedReader) pollLoop() {
	defer r.wg.Done()
	for {
		fetches := r.cl.PollFetches(r.ctx)
		if r.ctx.Err() != nil {
			return
		}
		var arrived bool
		fetches.EachPartition(func(fp kgo.FetchTopicPartition) {
			subject := r.topicToSubject[fp.Topic]
			if subject == "" || len(fp.Records) == 0 {
				return
			}
			r.mu.Lock()
			ptMap := r.trackers[fp.Topic]
			if ptMap == nil {
				ptMap = make(map[int32]*kafkaPartitionTracker)
				r.trackers[fp.Topic] = ptMap
			}
			tr := ptMap[fp.Partition]
			if tr == nil {
				tr = newKafkaPartitionTracker(fp.Topic, fp.Partition)
				ptMap[fp.Partition] = tr
			}
			tr.enqueueBatch(fp.Records)
			r.mu.Unlock()

			for _, rec := range fp.Records {
				msg := &Message{
					ID:      kafkaRecordID(rec),
					Subject: subject,
					Data:    rec.Value,
					Ack:     func() error { return errors.New("ownership: ack only after batch success") },
				}
				scopeKey, err := r.options.Key(msg)
				if err != nil || scopeKey == "" {
					// 无法解析 scope key 的坏消息直接跳过位点防止永久卡死
					tr.markDoneOffsets([]int64{rec.Offset})
					continue
				}
				env := &kafkaOwnedEnvelope{
					msg:       msg,
					scopeKey:  scopeKey,
					topic:     fp.Topic,
					partition: fp.Partition,
					offset:    rec.Offset,
					epoch:     rec.LeaderEpoch,
				}
				r.mu.Lock()
				r.byScope[scopeKey] = append(r.byScope[scopeKey], env)
				r.mu.Unlock()
				arrived = true
			}
		})
		if arrived {
			r.signalWakeup()
		}
	}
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
	queued := r.byScope[c.Key]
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
	r.inflight[c.Key] = int64(len(selected))
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.inflight, c.Key)
		r.mu.Unlock()
	}()

	msgs := make([]*Message, len(selected))
	for i, s := range selected {
		msgs[i] = s.msg
	}
	if err := r.handler(ctx, c, msgs); err != nil {
		return false, err
	}

	// 从队列移除并推进分区连续前缀位点
	r.mu.Lock()
	cur := r.byScope[c.Key]
	if len(cur) >= len(selected) {
		rem := len(cur) - len(selected)
		copy(cur, cur[len(selected):])
		for i := rem; i < len(cur); i++ {
			cur[i] = nil
		}
		if rem == 0 {
			delete(r.byScope, c.Key)
		} else {
			r.byScope[c.Key] = cur[:rem]
		}
	}
	byPart := make(map[string]map[int32][]int64)
	for _, s := range selected {
		pm := byPart[s.topic]
		if pm == nil {
			pm = make(map[int32][]int64)
			byPart[s.topic] = pm
		}
		pm[s.partition] = append(pm[s.partition], s.offset)
	}
	commitOffsets := make(map[string]map[int32]kgo.EpochOffset)
	for topic, pm := range byPart {
		for part, offs := range pm {
			sort.Slice(offs, func(i, j int) bool { return offs[i] < offs[j] })
			if tr := r.trackers[topic][part]; tr != nil && tr.markDoneOffsets(offs) {
				if eo, ok := tr.takeCommit(); ok {
					if commitOffsets[topic] == nil {
						commitOffsets[topic] = make(map[int32]kgo.EpochOffset)
					}
					commitOffsets[topic][part] = eo
				}
			}
		}
	}
	r.mu.Unlock()

	if len(commitOffsets) > 0 {
		commitCtx := ctx
		if commitCtx.Err() != nil {
			var cancel context.CancelFunc
			commitCtx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
		}
		r.cl.CommitOffsetsSync(commitCtx, commitOffsets, nil)
	}
	return true, nil
}

func (r *kafkaOwnedReader) observe(ctx context.Context, c ownership.Credential) (ownership.Observation, error) {
	if err := r.refreshDirectory(ctx); err != nil {
		return ownership.Observation{}, err
	}
	r.mu.Lock()
	queued := int64(len(r.byScope[c.Key]))
	inflight := r.inflight[c.Key]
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
