// 本文件属于框架持续归属运行时，取消和关闭都等待实际回调退出。
package ownership

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Runtime 管理固定上限的归属worker；不是应用侧调度器。
type Runtime struct {
	store                  Store
	options                Options
	ctx                    context.Context
	cancel                 context.CancelFunc
	done                   chan struct{}
	active                 atomic.Int64
	ready                  atomic.Int64
	inflight               atomic.Int64
	acquired               atomic.Uint64
	revoked                atomic.Uint64
	unknown                atomic.Uint64
	directoryErrors        atomic.Uint64
	directoryKeys          atomic.Int64
	renewFailures          atomic.Uint64
	executionRevocations   atomic.Uint64
	observationRevocations atomic.Uint64
	stalledRevocations     atomic.Uint64
	activationFailures     atomic.Uint64
	restoreFailures        atomic.Uint64
	restoreNanos           atomic.Uint64
	statusMu               sync.RWMutex
	status                 map[string]*runtimeKeyProgress
}

// StartRuntime 校验合同并启动有限归属工作者。
func StartRuntime(ctx context.Context, store Store, options Options) (*Runtime, error) {
	options.Manifest = options.Manifest.Normalize()
	if err := options.Manifest.Validate(); err != nil {
		return nil, err
	}
	if store == nil || options.InstanceID == "" || options.SessionID == "" || options.MaxOwned <= 0 || options.MaxOwned > 64 || options.Activate == nil || options.Observe == nil {
		return nil, ErrUnknown
	}
	if options.GroupWork == nil {
		if options.Step == nil {
			return nil, ErrUnknown
		}
	} else {
		work := *options.GroupWork
		if options.Step != nil || work.NextGroups == nil || work.StepGroup == nil {
			return nil, ErrUnknown
		}
		if err := work.Budget.valid(options.InstanceID, options.Manifest.Service); err != nil {
			return nil, err
		}
		options.GroupWork = &work
	}
	if options.Manifest.DynamicKeys != nil {
		if _, ok := store.(KeyRegistry); !ok {
			return nil, ErrUnsupported
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &Runtime{store: store, options: options, ctx: ctx, cancel: cancel, done: make(chan struct{}), status: map[string]*runtimeKeyProgress{}}
	go r.run()
	return r, nil
}

// Close 停止准入并等待真实工作者退出，ctx只约束调用方等待。
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.cancel()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done 在所有真实回调退出后关闭。
func (r *Runtime) Done() <-chan struct{} { return r.done }

type runtimeResult struct {
	key string
	err error
}

func (r *Runtime) run() {
	defer close(r.done)
	var workers sync.WaitGroup
	defer workers.Wait()
	results := make(chan runtimeResult, r.options.MaxOwned)
	running := map[string]bool{}
	cooldown := map[string]time.Time{}
	cursor := 0
	keys := append([]string(nil), r.options.Manifest.Keys...)
	r.directoryKeys.Store(int64(len(keys)))
	directoryNext := 0
	var refreshAt time.Time
	ticker := time.NewTicker(r.options.Manifest.Timing.Poll)
	defer ticker.Stop()
	for r.ctx.Err() == nil {
		if policy := r.options.Manifest.DynamicKeys; policy != nil && !time.Now().Before(refreshAt) {
			probe, stop := context.WithTimeout(r.ctx, r.options.Manifest.Timing.Renew)
			page, err := r.store.(KeyRegistry).ListKeys(probe, r.options.Manifest, directoryNext, policy.PageSize)
			stop()
			refreshAt = time.Now().Add(policy.RefreshInterval)
			if err != nil {
				r.directoryErrors.Add(1)
			} else if page.Next != directoryNext+len(page.Keys) || page.Total > policy.MaxKeys || page.Next > page.Total {
				r.directoryErrors.Add(1)
			} else {
				keys = append(keys, page.Keys...)
				directoryNext = page.Next
				r.directoryKeys.Store(int64(len(keys)))
			}
		}
		for draining := true; draining; {
			select {
			case result := <-results:
				delete(running, result.key)
				if result.err != nil {
					cooldown[result.key] = time.Now().Add(r.options.Manifest.Timing.Stall)
				}
			default:
				draining = false
			}
		}
		for checked := 0; checked < len(keys) && len(running) < r.options.MaxOwned && r.ctx.Err() == nil; checked++ {
			key := keys[cursor%len(keys)]
			cursor++
			if running[key] || time.Now().Before(cooldown[key]) {
				continue
			}
			request := Credential{Scope: r.options.Manifest.Scope, Key: key, Service: r.options.Manifest.Service, InstanceID: r.options.InstanceID, SessionID: r.options.SessionID}
			ctx, stop := context.WithTimeout(r.ctx, r.options.Manifest.Timing.Renew)
			c, err := r.store.Acquire(ctx, request, r.options.Manifest.Timing.Lease)
			stop()
			if err != nil {
				continue
			}
			running[key] = true
			r.active.Add(1)
			r.acquired.Add(1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer r.active.Add(-1)
				err := r.runKey(c)
				results <- runtimeResult{c.Key, err}
			}()
		}
		select {
		case <-r.ctx.Done():
			return
		case result := <-results:
			delete(running, result.key)
			if result.err != nil {
				cooldown[result.key] = time.Now().Add(r.options.Manifest.Timing.Stall)
			}
		case <-ticker.C:
		}
	}
}

func (r *Runtime) runKey(c Credential) (result error) {
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	var stageSince, lastProgress atomic.Int64
	var lastStepFailed atomic.Bool
	lastProgress.Store(time.Now().UnixNano())
	keyProgress := &runtimeKeyProgress{context: ctx, credential: c, stageSince: &stageSince}
	var groupWork *groupWorkLease
	if r.options.GroupWork != nil {
		groupWork = &groupWorkLease{r: r, c: c, ctx: ctx, cancel: cancel, progress: &lastProgress, failed: &lastStepFailed, confirmed: &keyProgress.confirmed, budget: r.options.GroupWork.Budget, notify: make(chan struct{}, 1), running: map[*groupWorkJob]struct{}{}}
		keyProgress.groupWork = groupWork
	}

	r.statusMu.Lock()
	r.status[c.Key] = keyProgress
	r.statusMu.Unlock()
	defer func() {
		r.statusMu.Lock()
		if r.status[c.Key] == keyProgress {
			delete(r.status, c.Key)
		}
		r.statusMu.Unlock()
	}()
	watchDone := make(chan struct{})
	readyState := &runtimeReadyState{}
	go func() {
		defer close(watchDone)
		defer readyState.lose(r)
		r.watchKey(ctx, c, cancel, &stageSince, &lastProgress, &lastStepFailed, readyState)
	}()
	defer func() { cancel(); <-watchDone }()
	if groupWork != nil {
		if err := groupWork.budget.attach(groupWork); err != nil {
			return err
		}
		defer groupWork.finish()
	}

	stage := func(callback func(context.Context) error) (err error) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.inflight.Add(1)
		defer r.inflight.Add(-1)
		stageSince.Store(time.Now().UnixNano())
		defer stageSince.Store(0)
		workCtx, stop := context.WithTimeout(ctx, r.options.Manifest.Timing.Execution)
		defer stop()
		timeout := time.AfterFunc(r.options.Manifest.Timing.Execution, func() { r.executionRevocations.Add(1); r.revoked.Add(1); cancel() })
		defer timeout.Stop()
		defer func() {
			if recover() != nil {
				err = fmt.Errorf("ownership callback panic")
			}
		}()
		err = callback(workCtx)
		if workCtx.Err() != nil {
			return workCtx.Err()
		}
		return err
	}
	if err := stage(func(ctx context.Context) error { return r.options.Activate(ctx, c) }); err != nil {
		r.activationFailures.Add(1)
		return err
	}
	var revision int64
	restore := func() error {
		query, stop := context.WithTimeout(ctx, r.options.Manifest.Timing.Renew)
		snapshot, err := r.store.References(query, c.Scope, c.Key)
		stop()
		if err != nil {
			return err
		}
		if snapshot.Revision < revision {
			return ErrStaleSnapshot
		}
		if snapshot.Revision == revision {
			return nil
		}
		if r.options.Restore != nil {
			if groupWork != nil {
				groupWork.jobs.Wait()
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			started := time.Now()
			if err := stage(func(ctx context.Context) error { return r.options.Restore(ctx, c, snapshot) }); err != nil {
				r.restoreFailures.Add(1)
				r.restoreNanos.Add(uint64(time.Since(started)))
				return err
			}
			r.restoreNanos.Add(uint64(time.Since(started)))
		}
		revision = snapshot.Revision
		return nil
	}
	if err := restore(); err != nil {
		return err
	}
	query, stop := context.WithTimeout(ctx, r.options.Manifest.Timing.Renew)
	err := r.store.Ready(query, c)
	stop()
	if err != nil {
		return err
	}
	readyState.mu.Lock()
	if readyState.lost || ctx.Err() != nil {
		readyState.mu.Unlock()
		return ErrFenced
	}
	readyState.ready = true
	r.ready.Add(1)
	readyState.mu.Unlock()
	if groupWork != nil {
		return r.runGroupWork(groupWork, stage, restore)
	}
	var lastRestoreAt time.Time
	revStore, hasRevStore := r.store.(ReferenceRevisionStore)
	useRevGate := hasRevStore && strings.TrimSpace(os.Getenv("CORE_MQ_LEGACY_OWNED_REFS")) != "1"
	var wakeup <-chan struct{}
	if r.options.SubscribeWakeup != nil {
		var stopWakeup func()
		wakeup, stopWakeup = r.options.SubscribeWakeup()
		if stopWakeup != nil {
			defer stopWakeup()
		}
	}
	idleStreak := 0
	for ctx.Err() == nil {
		if lastRestoreAt.IsZero() || time.Since(lastRestoreAt) >= r.options.Manifest.Timing.Renew {
			if err := restore(); err != nil {
				return err
			}
			lastRestoreAt = time.Now()
		} else if r.options.Restore != nil {
			needFull := !useRevGate || revision <= 0
			if !needFull {
				query, stop := context.WithTimeout(ctx, r.options.Manifest.Timing.Renew)
				seq, seqErr := revStore.ReferenceRevision(query, c.Scope)
				stop()
				if seqErr != nil {
					needFull = true
				} else if seq < revision {
					return ErrStaleSnapshot
				} else if seq != revision {
					needFull = true
				}
			}
			if needFull {
				if err := restore(); err != nil {
					return err
				}
				lastRestoreAt = time.Now()
			}
		}
		if wakeup != nil {
			select {
			case _, ok := <-wakeup:
				if !ok {
					wakeup = nil
				}
			default:
			}
		}
		progress := false
		err := stage(func(ctx context.Context) error { var err error; progress, err = r.options.Step(ctx, c); return err })
		lastStepFailed.Store(err != nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if progress && err == nil {
			idleStreak = 0
			lastProgress.Store(time.Now().UnixNano())
			keyProgress.confirmed.Store(time.Now().UnixNano())
			continue
		}
		if err == nil {
			idleStreak++
		} else {
			idleStreak = 0
		}
		// 失败保留原工作，有限退避；不能增加goroutine越过本key屏障，也不能被在途唤醒旁路。
		timer := time.NewTimer(ownershipPollDelayWithWakeup(r.options.Manifest.Timing, idleStreak, wakeup != nil))
		if err != nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case _, ok := <-wakeup:
			timer.Stop()
			if !ok {
				wakeup = nil
			} else {
				idleStreak = 0
			}
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func (r *Runtime) watchKey(ctx context.Context, c Credential, cancel context.CancelFunc, stageSince, lastProgress *atomic.Int64, lastStepFailed *atomic.Bool, readyState *runtimeReadyState) {
	timing := r.options.Manifest.Timing
	ticker := time.NewTicker(min(timing.Renew, timing.Execution/2))
	defer ticker.Stop()
	lastKnown := time.Now()
	// 资格时钟不代表业务确认；长暂停解除后仍给真实可执行工作完整的原stall窗口。
	var eligibleSince time.Time
	wasBlockedOnly := false
	defer func() {
		release, stop := context.WithTimeout(context.Background(), timing.Renew)
		defer stop()
		_ = r.store.Release(release, c)
	}()
	defer readyState.lose(r)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now := time.Now()
		since := stageSince.Load()
		if since > 0 && now.Sub(time.Unix(0, since)) >= timing.Execution {
			r.revoked.Add(1)
			r.executionRevocations.Add(1)
			cancel()
			return
		}
		probe, stop := context.WithTimeout(ctx, timing.Renew)
		observation, err := r.observe(probe, c)
		stop()
		if err != nil || observation.At.IsZero() || observation.At.After(now.Add(timing.Renew)) || time.Since(observation.At) > timing.Observation {
			observation = Observation{At: now, Delivered: -1, Unread: -1, Queued: -1, Due: -1}
		}
		// 新组模式必须显示真实在途，不能用业务BlockedDue掩盖仍执行的子工作。
		r.statusMu.RLock()
		state := r.status[c.Key]
		r.statusMu.RUnlock()
		if state != nil && state.groupWork != nil && state.credential.Same(c) {
			active, _ := state.groupWork.execution()
			if observation.Delivered >= 0 && active > observation.Delivered {
				observation.Delivered = active
			}
		}
		allowBlocked := !lastStepFailed.Load()
		blockedOnly := allowBlocked && observation.onlyBlockedDue()
		if blockedOnly {
			wasBlockedOnly = true
		} else if wasBlockedOnly && observation.Known() {
			if observation.HasWork() {
				eligibleSince = time.Now()
			}
			wasBlockedOnly = false
		}
		// 显式全阻挡不把短Step查询冒充可执行消息；不合作回调仍由上方原Execution保护撤销。
		if since > 0 && observation.Delivered == 0 && !blockedOnly {
			observation.Delivered = 1
		}
		if observation.Known() || observation.CapacityBlocked {
			lastKnown = time.Now()
			if !observation.HasWork() {
				lastProgress.Store(time.Now().UnixNano())
			}
		} else {
			r.unknown.Add(1)
		}
		progressAt := time.Unix(0, lastProgress.Load())
		if eligibleSince.After(progressAt) {
			progressAt = eligibleSince
		}
		if err := observation.check(time.Now(), progressAt, lastKnown, timing, allowBlocked); err != nil {
			if errors.Is(err, ErrStalled) {
				r.stalledRevocations.Add(1)
			} else {
				r.observationRevocations.Add(1)
			}
			r.revoked.Add(1)
			cancel()
			return
		}
		renew, stop := context.WithTimeout(ctx, timing.Renew)
		err = r.store.Renew(renew, c, timing.Lease)
		stop()
		if err != nil {
			r.renewFailures.Add(1)
			r.revoked.Add(1)
			cancel()
			return
		}
	}
}
