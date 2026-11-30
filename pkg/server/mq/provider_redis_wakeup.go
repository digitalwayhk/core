// 本文件提供每个 RedisStreamProvider 共享的阻塞 XREAD 唤醒提示，减少 keyed 与 ownership 的空转轮询；
// 唤醒仅作为有新消息到达的提示，实际读取与 ACK 仍走原带 fence Lua 脚本。
package mq

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const redisWakeupBlockInterval = time.Second

type redisWakeupSub struct {
	streams []string
	ch      chan struct{}
	onWake  func(stream string)
}

type redisStreamWakeup struct {
	mu           sync.Mutex
	closed       bool
	running      bool
	dirty        bool
	closeCh      chan struct{}
	readCancel   context.CancelFunc
	subs         map[*redisWakeupSub]struct{}
	byStream     map[string]map[*redisWakeupSub]struct{}
	lastID       map[string]string
	wg           sync.WaitGroup
}

func newRedisStreamWakeup() *redisStreamWakeup {
	return &redisStreamWakeup{
		closeCh:  make(chan struct{}),
		subs:     make(map[*redisWakeupSub]struct{}),
		byStream: make(map[string]map[*redisWakeupSub]struct{}),
		lastID:   make(map[string]string),
	}
}

func redisWakeupEnabled() bool {
	return strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_POLL")) != "1"
}

func (r *RedisStreamProvider) ensureWakeup() *redisStreamWakeup {
	if r == nil || !redisWakeupEnabled() {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.blockingClient == nil {
		return nil
	}
	if r.wakeup == nil {
		r.wakeup = newRedisStreamWakeup()
	}
	if r.wakeup.closed {
		return nil
	}
	return r.wakeup
}

// watchStreams 订阅一组 stream 键的唤醒提示；返回的 channel 为 nil 表示退回纯定时轮询。
func (r *RedisStreamProvider) watchStreams(streams []string, onWake func(stream string)) (<-chan struct{}, func()) {
	w := r.ensureWakeup()
	if w == nil || len(streams) == 0 {
		return nil, func() {}
	}
	dedup := make([]string, 0, len(streams))
	seen := make(map[string]struct{}, len(streams))
	for _, s := range streams {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		dedup = append(dedup, s)
	}
	if len(dedup) == 0 {
		return nil, func() {}
	}

	sub := &redisWakeupSub{
		streams: dedup,
		ch:      make(chan struct{}, 1),
		onWake:  onWake,
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, func() {}
	}
	w.subs[sub] = struct{}{}
	addedNew := false
	for _, s := range dedup {
		set := w.byStream[s]
		if set == nil {
			set = make(map[*redisWakeupSub]struct{})
			w.byStream[s] = set
			w.lastID[s] = "$"
			addedNew = true
		}
		set[sub] = struct{}{}
	}
	if addedNew {
		w.dirty = true
		if w.readCancel != nil {
			w.readCancel()
		}
	}
	if !w.running {
		w.running = true
		w.wg.Add(1)
		go w.loop(r)
	}
	w.mu.Unlock()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			w.mu.Lock()
			if _, ok := w.subs[sub]; !ok {
				w.mu.Unlock()
				return
			}
			delete(w.subs, sub)
			removedAny := false
			for _, s := range sub.streams {
				if set := w.byStream[s]; set != nil {
					delete(set, sub)
					if len(set) == 0 {
						delete(w.byStream, s)
						delete(w.lastID, s)
						removedAny = true
					}
				}
			}
			if removedAny {
				w.dirty = true
				if w.readCancel != nil {
					w.readCancel()
				}
			}
			w.mu.Unlock()
		})
	}
	return sub.ch, stop
}

func (w *redisStreamWakeup) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.closeCh)
		if w.readCancel != nil {
			w.readCancel()
		}
	}
	w.mu.Unlock()
}

func (w *redisStreamWakeup) wait() {
	if w == nil {
		return
	}
	w.wg.Wait()
}

func (w *redisStreamWakeup) loop(r *RedisStreamProvider) {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		if w.closed || len(w.byStream) == 0 {
			w.running = false
			w.readCancel = nil
			w.mu.Unlock()
			return
		}
		streams := make([]string, 0, len(w.byStream))
		for s := range w.byStream {
			streams = append(streams, s)
		}
		sort.Strings(streams)
		ids := make([]string, len(streams))
		for i, s := range streams {
			id := w.lastID[s]
			if id == "" {
				id = "$"
			}
			ids[i] = id
		}
		args := append(append([]string(nil), streams...), ids...)
		readCtx, cancel := context.WithTimeout(context.Background(), redisWakeupBlockInterval+time.Second)
		w.readCancel = cancel
		w.dirty = false
		blocking := r.blockingClient
		w.mu.Unlock()

		if blocking == nil {
			cancel()
			return
		}
		entries, err := blocking.XRead(readCtx, &redis.XReadArgs{
			Streams: args,
			Count:   64,
			Block:   redisWakeupBlockInterval,
		}).Result()
		cancel()

		w.mu.Lock()
		if w.closed {
			w.running = false
			w.readCancel = nil
			w.mu.Unlock()
			return
		}
		dirty := w.dirty
		var callbacks []func()
		if len(entries) > 0 {
			callbacks = w.dispatchLocked(entries)
		}
		w.mu.Unlock()
		for _, fn := range callbacks {
			fn()
		}

		if len(entries) > 0 {
			// 高流量下合并短窗口内的连续 XADD 通知，保留 <1ms 首次唤醒的同时将阻塞读频率封顶在 ~100/s。
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-w.closeCh:
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		if err == nil || errors.Is(err, redis.Nil) || dirty {
			continue
		}
		if readCtx.Err() != nil {
			continue
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-w.closeCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (w *redisStreamWakeup) dispatchLocked(entries []redis.XStream) []func() {
	notified := make(map[*redisWakeupSub]struct{})
	var callbacks []func()
	for _, stream := range entries {
		if len(stream.Messages) == 0 {
			continue
		}
		if _, watched := w.byStream[stream.Stream]; watched {
			if len(stream.Messages) >= 64 {
				// 突发流量写满批次时直接跳到当前尾部，避免唤醒器落后追赶放大读取。
				w.lastID[stream.Stream] = "$"
			} else {
				w.lastID[stream.Stream] = stream.Messages[len(stream.Messages)-1].ID
			}
		}
		for sub := range w.byStream[stream.Stream] {
			if sub.onWake != nil {
				fn := sub.onWake
				s := stream.Stream
				callbacks = append(callbacks, func() { fn(s) })
			}
			notified[sub] = struct{}{}
		}
	}
	for sub := range notified {
		select {
		case sub.ch <- struct{}{}:
		default:
		}
	}
	return callbacks
}
