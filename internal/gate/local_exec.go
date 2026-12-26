package gate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/oklog/ulid/v2"
)

type localTrackedJob struct {
	trackedJob
	stoppedByCaller bool
}

// LocalExecutor runs commands under 3 isolated semaphore classes (light, heavy, device:<name>)
// with injectable Clock auto-detach timers and synchronous PGID cleanup on cancellation.
type LocalExecutor struct {
	cfg          config.ExecutionConfig
	clock        config.Clock
	store        *db.Store
	bus          *notify.EventBus
	hooks        ExecutorHooks
	sigtermGrace time.Duration

	lightSem             chan struct{}
	heavySem             chan struct{}
	mu                   sync.Mutex
	deviceSems           map[string]chan struct{}
	jobs                 map[string]*localTrackedJob
	onWaitingExecCleared func(sessionID, leaseID string)
	isTurnActive         func(sessionID string) bool
}

// LocalOption configures LocalExecutor.
type LocalOption func(*LocalExecutor)

// WithLocalClock injects a deterministic Clock.
func WithLocalClock(clock config.Clock) LocalOption {
	return func(e *LocalExecutor) {
		if clock != nil {
			e.clock = clock
		}
	}
}

// WithLocalStore attaches the SQLite store for waiting_exec transitions and event recording.
func WithLocalStore(store *db.Store) LocalOption {
	return func(e *LocalExecutor) { e.store = store }
}

// WithLocalEventBus attaches EventBus for detached job completion wake events.
func WithLocalEventBus(bus *notify.EventBus) LocalOption {
	return func(e *LocalExecutor) { e.bus = bus }
}

// WithLocalHooks installs deterministic lifecycle callbacks.
func WithLocalHooks(hooks ExecutorHooks) LocalOption {
	return func(e *LocalExecutor) { e.hooks = hooks }
}

// WithLocalSIGTERMGrace configures SIGTERM wait before SIGKILL escalation.
func WithLocalSIGTERMGrace(d time.Duration) LocalOption {
	return func(e *LocalExecutor) {
		if d > 0 {
			e.sigtermGrace = d
		}
	}
}

// NewLocalExecutor constructs a LocalExecutor with 3 isolated semaphore classes.
func NewLocalExecutor(cfg config.ExecutionConfig, opts ...LocalOption) *LocalExecutor {
	if cfg.LightConcurrency < 1 {
		cfg.LightConcurrency = 4
	}
	if cfg.HeavyConcurrency < 1 {
		cfg.HeavyConcurrency = 1
	}
	if cfg.QueueWaitTimeoutS < 1 {
		cfg.QueueWaitTimeoutS = 60
	}
	if cfg.SyncExecTimeoutS < 1 {
		cfg.SyncExecTimeoutS = 180
	}
	if cfg.ActivityTimeoutS < 1 {
		cfg.ActivityTimeoutS = 180
	}
	e := &LocalExecutor{
		cfg:          cfg,
		clock:        config.RealClock{},
		sigtermGrace: DefaultExecCancelGrace,
		lightSem:     make(chan struct{}, cfg.LightConcurrency),
		heavySem:     make(chan struct{}, cfg.HeavyConcurrency),
		deviceSems:   make(map[string]chan struct{}),
		jobs:         make(map[string]*localTrackedJob),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *LocalExecutor) semaphoreFor(lockClass string) (chan struct{}, string) {
	lc := strings.TrimSpace(lockClass)
	if lc == "" || lc == "light" {
		return e.lightSem, "light"
	}
	if lc == "heavy" {
		return e.heavySem, "heavy"
	}
	if strings.HasPrefix(lc, "device:") {
		e.mu.Lock()
		defer e.mu.Unlock()
		sem, ok := e.deviceSems[lc]
		if !ok {
			sem = make(chan struct{}, 1)
			e.deviceSems[lc] = sem
		}
		return sem, lc
	}
	return e.lightSem, "light"
}

func (e *LocalExecutor) registerJob(tj *localTrackedJob) {
	e.mu.Lock()
	e.jobs[tj.id] = tj
	e.mu.Unlock()
}

func (e *LocalExecutor) unregisterJob(id string) bool {
	e.mu.Lock()
	var stopped bool
	if tj, ok := e.jobs[id]; ok {
		stopped = tj.stoppedByCaller
		delete(e.jobs, id)
	}
	e.mu.Unlock()
	return stopped
}

// StopSession cancels every active or queued job belonging to sessionID and blocks until
// each child PGID has terminated and its semaphore slot has been released.
func (e *LocalExecutor) StopSession(_ context.Context, sessionID string) error {
	e.mu.Lock()
	var targets []*localTrackedJob
	for _, tj := range e.jobs {
		if tj.sessionID == sessionID {
			tj.stoppedByCaller = true
			targets = append(targets, tj)
		}
	}
	e.mu.Unlock()

	for _, tj := range targets {
		tj.cancel()
	}
	for _, tj := range targets {
		<-tj.done
	}
	return nil
}

// StopAll cancels every tracked active, queued, or detached local job and waits until
// all PGIDs exit or ctx expires.
func (e *LocalExecutor) StopAll(ctx context.Context) error {
	e.mu.Lock()
	targets := make([]*localTrackedJob, 0, len(e.jobs))
	for _, tj := range e.jobs {
		tj.stoppedByCaller = true
		targets = append(targets, tj)
	}
	e.mu.Unlock()
	for _, tj := range targets {
		tj.cancel()
	}
	for _, tj := range targets {
		select {
		case <-tj.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Shutdown aliases StopAll to terminate all tracked local jobs on daemon teardown.
func (e *LocalExecutor) Shutdown(ctx context.Context) error {
	return e.StopAll(ctx)
}

// SubmitOrRun executes req under its lock class semaphore, detaching automatically on
// queue_wait_timeout_s or sync_exec_timeout_s via the injectable Clock.
func (e *LocalExecutor) SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error) {
	if strings.TrimSpace(req.Cmd) == "" {
		return ExecOutcome{Status: ExecStatusFailed, Err: errors.New("gate: empty command")}, errors.New("gate: empty command")
	}
	jobID := req.JobID
	if jobID == "" {
		jobID = ulid.Make().String()
	}
	req.JobID = jobID
	sem, lockClass := e.semaphoreFor(req.LockClass)
	req.LockClass = lockClass

	jobCtx, jobCancel := context.WithCancel(context.Background())
	tj := &localTrackedJob{
		trackedJob: trackedJob{
			id:        jobID,
			sessionID: req.SessionID,
			cancel:    jobCancel,
			done:      make(chan struct{}),
		},
	}
	e.registerJob(tj)

	// Bridge caller ctx cancellation strictly until detach happens.
	stopBridge := context.AfterFunc(ctx, func() {
		if !tj.detached.Load() {
			jobCancel()
		}
	})

	finishJob := func(out ExecOutcome) {
		stopBridge()
		jobCancel()
		stoppedByCaller := e.unregisterJob(jobID)
		if tj.detached.Load() {
			canceledByStop := stoppedByCaller
			e.clearSessionWaitingExecWithOutcome(req.SessionID, jobID, canceledByStop)
		}
		if e.hooks.OnCompleted != nil {
			e.hooks.OnCompleted(jobID, out)
		}
		if tj.detached.Load() {
			e.publishCompletion(req.SessionID, out)
		}
		close(tj.done)
	}

	detachedReady := make(chan struct{})
	var detachedReadyOnce sync.Once
	markDetachedReady := func() {
		detachedReadyOnce.Do(func() { close(detachedReady) })
	}

	// Fast non-blocking acquire avoids registering queue wait timer when a slot is free.
	acquired := false
	select {
	case sem <- struct{}{}:
		acquired = true
	default:
	}

	if !acquired {
		qTimer := e.clock.After(time.Duration(e.cfg.QueueWaitTimeoutS) * time.Second)
		if e.hooks.OnQueued != nil {
			e.hooks.OnQueued(jobID, lockClass)
		}
		select {
		case sem <- struct{}{}:
			// Semaphore acquired.
		case <-jobCtx.Done():
			out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
			finishJob(out)
			return out, context.Canceled
		case <-qTimer:
			tj.detached.Store(true)
			stopBridge()
			e.markSessionWaitingExec(req.SessionID, jobID)
			markDetachedReady()
			if e.hooks.OnDetached != nil {
				e.hooks.OnDetached(jobID, ExecStatusDetachedQueued)
			}
			go func() {
				var out ExecOutcome
				select {
				case sem <- struct{}{}:
					out = e.runWithSemaphore(jobCtx, req, sem)
				case <-jobCtx.Done():
					out = ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
				}
				<-detachedReady
				finishJob(out)
			}()
			return ExecOutcome{JobID: jobID, Status: ExecStatusDetachedQueued}, nil
		}
	}

	// Semaphore is held. Start execution in a goroutine so sync_exec_timeout_s can detach
	// without killing the running child process.
	resultCh := make(chan ExecOutcome, 1)
	startedCh := make(chan struct{})
	var startOnce sync.Once
	markStarted := func() {
		startOnce.Do(func() { close(startedCh) })
	}

	var handoffMu sync.Mutex
	handedOff := false
	finishedEarly := false

	go func() {
		out := e.runWithSemaphoreHook(jobCtx, req, sem, markStarted)
		handoffMu.Lock()
		wasDetached := handedOff
		if !wasDetached {
			finishedEarly = true
		}
		handoffMu.Unlock()
		resultCh <- out
		if wasDetached {
			<-detachedReady
			finishJob(out)
		}
	}()

	// Wait until the process either completes early or fork+exec has started before arming
	// the sync_exec_timeout_s timer so tests observing OnStarted can advance FakeClock deterministically.
	var syncTimer <-chan time.Time
	select {
	case out := <-resultCh:
		finishJob(out)
		return out, out.Err
	case <-startedCh:
		syncTimer = e.clock.After(time.Duration(e.cfg.SyncExecTimeoutS) * time.Second)
		if e.hooks.OnSyncTimerArmed != nil {
			e.hooks.OnSyncTimerArmed(jobID)
		}
	}

	select {
	case out := <-resultCh:
		finishJob(out)
		return out, out.Err
	case <-syncTimer:
		handoffMu.Lock()
		if finishedEarly {
			handoffMu.Unlock()
			out := <-resultCh
			finishJob(out)
			return out, out.Err
		}
		handedOff = true
		tj.detached.Store(true)
		handoffMu.Unlock()
		stopBridge()
		e.markSessionWaitingExec(req.SessionID, jobID)
		markDetachedReady()
		if e.hooks.OnDetached != nil {
			e.hooks.OnDetached(jobID, ExecStatusDetachedRunning)
		}
		return ExecOutcome{JobID: jobID, Status: ExecStatusDetachedRunning}, nil
	}
}

func (e *LocalExecutor) runWithSemaphore(ctx context.Context, req ExecRequest, sem chan struct{}) ExecOutcome {
	return e.runWithSemaphoreHook(ctx, req, sem, nil)
}

func (e *LocalExecutor) runWithSemaphoreHook(ctx context.Context, req ExecRequest, sem chan struct{}, onStarted func()) ExecOutcome {
	defer func() { <-sem }()
	argv := req.Argv
	if len(argv) == 0 {
		argv = []string{"sh", "-lc", req.Cmd}
	}
	return runShellProcessWithEnv(
		ctx,
		req.JobID,
		req.WorktreePath,
		argv,
		req.Env,
		e.clock,
		time.Duration(e.cfg.ActivityTimeoutS)*time.Second,
		0,
		e.sigtermGrace,
		func(pid int) {
			if onStarted != nil {
				onStarted()
			}
			if e.hooks.OnStarted != nil {
				e.hooks.OnStarted(req.JobID, req.LockClass, pid)
			}
		},
		e.hooks.OnOutput,
		e.hooks.OnActivityRearmed,
		false,
	)
}

// SetOnWaitingExecCleared registers a thread-safe callback invoked outside the executor
// lock whenever a detached job atomically clears a session's waiting_exec state to idle.
func (e *LocalExecutor) SetOnWaitingExecCleared(fn func(sessionID, leaseID string)) {
	e.mu.Lock()
	e.onWaitingExecCleared = fn
	e.mu.Unlock()
}

// SetIsTurnActive registers a thread-safe predicate queried outside the executor lock
// when a detached job finishes to detect whether an originating ACP turn is still active.
func (e *LocalExecutor) SetIsTurnActive(fn func(sessionID string) bool) {
	e.mu.Lock()
	e.isTurnActive = fn
	e.mu.Unlock()
}

func (e *LocalExecutor) markSessionWaitingExec(sessionID, jobID string) {
	if e.store == nil || sessionID == "" {
		return
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
		jobID, e.clock.Now().Unix(), sessionID,
	); err != nil {
		return
	}
}

func (e *LocalExecutor) clearSessionWaitingExec(sessionID, jobID string) {
	e.clearSessionWaitingExecWithOutcome(sessionID, jobID, false)
}

func (e *LocalExecutor) clearSessionWaitingExecWithOutcome(sessionID, jobID string, canceledByStop bool) {
	if e.store == nil || sessionID == "" {
		return
	}
	if canceledByStop {
		if _, err := e.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
			sessionID, jobID,
		); err != nil {
			return
		}
		return
	}

	e.mu.Lock()
	isTurnActive := e.isTurnActive
	onCleared := e.onWaitingExecCleared
	e.mu.Unlock()

	if isTurnActive != nil && isTurnActive(sessionID) {
		var turnCount, userTurnEpoch int64
		err := e.store.Writer().QueryRowContext(context.Background(),
			`UPDATE sessions SET attention_state = 'running', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND execution_lease_id = ? AND attention_state = 'waiting_exec' RETURNING turn_count, user_turn_epoch;`,
			e.clock.Now().Unix(), sessionID, jobID,
		).Scan(&turnCount, &userTurnEpoch)
		if err == nil {
			if !isTurnActive(sessionID) {
				idleRes, ierr := e.store.Writer().ExecContext(context.Background(),
					`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ? AND user_turn_epoch = ? AND execution_lease_id IS NULL;`,
					e.clock.Now().Unix(), sessionID, turnCount, userTurnEpoch,
				)
				if ierr != nil {
					return
				}
				idleAffected, irerr := idleRes.RowsAffected()
				if irerr == nil && idleAffected > 0 && onCleared != nil {
					onCleared(sessionID, jobID)
				}
			}
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return
		}
		if _, cerr := e.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
			sessionID, jobID,
		); cerr != nil {
			return
		}
		return
	}

	res, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND execution_lease_id = ? AND attention_state = 'waiting_exec';`,
		e.clock.Now().Unix(), sessionID, jobID,
	)
	if err != nil {
		return
	}
	affected, rerr := res.RowsAffected()
	if rerr != nil {
		return
	}
	if affected > 0 {
		if onCleared != nil {
			onCleared(sessionID, jobID)
		}
		return
	}
	if _, cerr := e.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
		sessionID, jobID,
	); cerr != nil {
		return
	}
}

func (e *LocalExecutor) publishCompletion(sessionID string, out ExecOutcome) {
	if e.bus == nil {
		return
	}
	e.bus.Publish(notify.Event{
		SessionID: sessionID,
		Kind:      "exec_completed",
		Summary:   fmt.Sprintf("job %s finished with status %s (exit %d)", out.JobID, out.Status, out.ExitCode),
		Payload:   out.JobID,
		CreatedAt: e.clock.Now().Unix(),
	})
}
