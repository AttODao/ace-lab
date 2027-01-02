package gate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

type dynamicSem struct {
	mu     sync.Mutex
	limit  int
	inUse  int
	notify chan struct{}
}

func newDynamicSem(limit int) *dynamicSem {
	if limit < 1 {
		limit = 1
	}
	return &dynamicSem{limit: limit, notify: make(chan struct{})}
}

func (s *dynamicSem) TryAcquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse < s.limit {
		s.inUse++
		return true
	}
	return false
}

func (s *dynamicSem) Acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		if s.inUse < s.limit {
			s.inUse++
			s.mu.Unlock()
			return nil
		}
		ch := s.notify
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

type semAcquireResult int

const (
	semAcquired semAcquireResult = iota
	semCanceled
	semTimedOut
)

func (s *dynamicSem) acquireOrTimeout(ctx context.Context, timeoutCh <-chan time.Time) semAcquireResult {
	if ctx.Err() != nil {
		return semCanceled
	}
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return semCanceled
		}
		if s.inUse < s.limit {
			s.inUse++
			s.mu.Unlock()
			return semAcquired
		}
		ch := s.notify
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return semCanceled
		case <-timeoutCh:
			return semTimedOut
		case <-ch:
		}
	}
}

func (s *dynamicSem) Release() {
	s.mu.Lock()
	if s.inUse > 0 {
		s.inUse--
	}
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
}

func (s *dynamicSem) SetLimit(n int) {
	if n < 1 {
		return
	}
	s.mu.Lock()
	prev := s.limit
	s.limit = n
	if n > prev {
		close(s.notify)
		s.notify = make(chan struct{})
	}
	s.mu.Unlock()
}

func (s *dynamicSem) Limit() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

type localTrackedJob struct {
	trackedJob
	stoppedByCaller bool
}

// LocalExecutor runs commands under 3 isolated semaphore classes (light, heavy, device:<name>)
// with injectable Clock auto-detach timers and synchronous PGID cleanup on cancellation.
type LocalExecutor struct {
	cfg            config.ExecutionConfig
	clock          config.Clock
	store          *db.Store
	bus            *notify.EventBus
	hooks          ExecutorHooks
	sigtermGrace   time.Duration
	defaultSandbox *procutil.SandboxPolicy
	sentinelProxy  *procutil.SentinelProxy

	lightSem                  *dynamicSem
	heavySem                  *dynamicSem
	mu                        sync.Mutex
	deviceSems                map[string]*dynamicSem
	jobs                      map[string]*localTrackedJob
	onWaitingExecCleared      func(sessionID, leaseID string)
	isTurnActive              func(sessionID string) bool
	onSessionAttentionChanged func(sessionID, attentionState string)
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

// WithLocalSandbox configures a default OS-native SandboxPolicy applied when ExecRequest.Sandbox is nil.
func WithLocalSandbox(policy *procutil.SandboxPolicy) LocalOption {
	return func(e *LocalExecutor) {
		if policy == nil {
			e.defaultSandbox = nil
			return
		}
		cloned := cloneSandboxPolicy(*policy)
		e.defaultSandbox = &cloned
	}
}

// WithLocalSentinelProxy attaches a shared SentinelProxy whose proxy and sentinel token env vars
// are injected into every sandboxed child executed by LocalExecutor.
func WithLocalSentinelProxy(proxy *procutil.SentinelProxy) LocalOption {
	return func(e *LocalExecutor) {
		e.sentinelProxy = proxy
	}
}

// LoadCredentialMaskSpecs reads each configured SecretFile from disk (trimming trailing CR/LF) and
// converts it into a procutil.CredentialMaskSpec without leaking secret contents in errors.
func LoadCredentialMaskSpecs(masks []config.CredentialMaskConfig) ([]procutil.CredentialMaskSpec, error) {
	specs := make([]procutil.CredentialMaskSpec, 0, len(masks))
	for i, m := range masks {
		envVar := strings.TrimSpace(m.EnvVar)
		secretFile := strings.TrimSpace(m.SecretFile)
		if secretFile == "" {
			return nil, fmt.Errorf("gate: credential_masks[%d] (%s) missing secret_file", i, envVar)
		}
		raw, err := os.ReadFile(secretFile)
		if err != nil {
			return nil, fmt.Errorf("gate: read credential_masks[%d] (%s) secret_file %q: %w", i, envVar, secretFile, err)
		}
		val := strings.TrimRight(string(raw), "\r\n")
		if val == "" {
			return nil, fmt.Errorf("gate: credential_masks[%d] (%s) secret_file %q is empty", i, envVar, secretFile)
		}
		specs = append(specs, procutil.CredentialMaskSpec{
			EnvVar:       envVar,
			AllowedHosts: slices.Clone(m.AllowedHosts),
			RealValue:    val,
		})
	}
	return specs, nil
}

// StartSentinelProxyFromConfig resolves sb.CredentialMasks and starts either a Unix-socket
// SentinelProxy (when sb.SentinelUnixSocket is configured) or a loopback TCP SentinelProxy.
// Returns (nil, nil) when sb.CredentialMasks is empty.
func StartSentinelProxyFromConfig(sb config.SandboxConfig, opts ...procutil.SentinelProxyOptions) (*procutil.SentinelProxy, error) {
	if len(sb.CredentialMasks) == 0 {
		return nil, nil
	}
	specs, err := LoadCredentialMaskSpecs(sb.CredentialMasks)
	if err != nil {
		return nil, err
	}
	if sock := strings.TrimSpace(sb.SentinelUnixSocket); sock != "" {
		if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
			return nil, fmt.Errorf("gate: create sentinel unix socket dir %q: %w", filepath.Dir(sock), err)
		}
		if info, lerr := os.Lstat(sock); lerr == nil {
			if info.Mode()&os.ModeSocket == 0 {
				return nil, fmt.Errorf("gate: sentinel unix socket path %q exists and is not a socket", sock)
			}
			if rerr := os.Remove(sock); rerr != nil {
				return nil, fmt.Errorf("gate: remove stale sentinel unix socket %q: %w", sock, rerr)
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, fmt.Errorf("gate: stat sentinel unix socket %q: %w", sock, lerr)
		}
		return procutil.StartSentinelUnixProxy(sock, specs, opts...)
	}
	return procutil.StartSentinelProxy(specs, opts...)
}

func cloneSandboxPolicy(p procutil.SandboxPolicy) procutil.SandboxPolicy {
	p.ExtraWritablePaths = append([]string(nil), p.ExtraWritablePaths...)
	p.DeniedReadPaths = append([]string(nil), p.DeniedReadPaths...)
	if p.SentinelEnv != nil {
		p.SentinelEnv = maps.Clone(p.SentinelEnv)
	}
	return p
}

// perJobSentinelUnixSocketPath derives a unique per-job Unix socket path from the configured base
// socket path and jobID while keeping sun_path safely below OS limits (104B macOS / 108B Linux).
func perJobSentinelUnixSocketPath(sock, jobID string) string {
	dir := filepath.Dir(sock)
	base := strings.TrimSuffix(filepath.Base(sock), ".sock")
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "sentinel"
	}
	safeJobID := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(jobID)
	cand := filepath.Join(dir, fmt.Sprintf("%s-%s.sock", base, safeJobID))
	const maxUnixSocketPathBytes = 100
	if len(cand) <= maxUnixSocketPathBytes {
		return cand
	}
	sum := sha256.Sum256([]byte(base + "\x00" + jobID))
	return filepath.Join(dir, fmt.Sprintf("s-%x.sock", sum[:6]))
}

func (e *LocalExecutor) effectiveSandboxPolicy(req ExecRequest) (procutil.SandboxPolicy, bool) {
	var p procutil.SandboxPolicy
	var active bool
	if req.Sandbox != nil {
		p = cloneSandboxPolicy(*req.Sandbox)
		if strings.TrimSpace(p.WorktreePath) == "" {
			p.WorktreePath = req.WorktreePath
		}
		active = p.Mode != "" && p.Mode != procutil.SandboxModeOff
	} else if e.defaultSandbox != nil {
		p = cloneSandboxPolicy(*e.defaultSandbox)
		if strings.TrimSpace(p.WorktreePath) == "" {
			p.WorktreePath = req.WorktreePath
		}
		active = p.Mode != "" && p.Mode != procutil.SandboxModeOff
	} else {
		mode := e.cfg.Sandbox.EffectiveMode()
		if mode == "off" {
			return procutil.SandboxPolicy{}, false
		}
		extraDenied := make([]string, 0, len(e.cfg.Sandbox.DeniedReadPaths)+len(e.cfg.Sandbox.CredentialMasks))
		extraDenied = append(extraDenied, e.cfg.Sandbox.DeniedReadPaths...)
		for _, cm := range e.cfg.Sandbox.CredentialMasks {
			if sf := strings.TrimSpace(cm.SecretFile); sf != "" {
				extraDenied = append(extraDenied, sf)
			}
		}
		p = procutil.SandboxPolicy{
			Mode:               procutil.SandboxMode(mode),
			Backend:            procutil.SandboxBackend(e.cfg.Sandbox.EffectiveBackend()),
			WorktreePath:       req.WorktreePath,
			DeniedReadPaths:    procutil.DefaultDeniedHostReadPaths("", extraDenied),
			AllowNetwork:       e.cfg.Sandbox.EffectiveAllowNetwork(),
			FailIfUnavailable:  e.cfg.Sandbox.EffectiveFailIfUnavailable(),
			SentinelUnixSocket: strings.TrimSpace(e.cfg.Sandbox.SentinelUnixSocket),
		}
		active = true
	}
	if active && len(p.SentinelEnv) == 0 && e.sentinelProxy != nil {
		p.SentinelEnv = e.sentinelProxy.ChildEnvMap()
	}
	return p, active
}

// NewLocalExecutor constructs a LocalExecutor with 3 isolated semaphore classes.
func NewLocalExecutor(cfg config.ExecutionConfig, opts ...LocalOption) *LocalExecutor {
	if cfg.LightConcurrency < 1 {
		cfg.LightConcurrency = 4
	}
	if cfg.HeavyConcurrency < 1 {
		cfg.HeavyConcurrency = 1
	}
	// Zero disables the corresponding timeout (queue wait blocks on semaphore acquisition and
	// the synchronous wait blocks on command completion); only negative values are clamped to 0.
	if cfg.QueueWaitTimeoutS < 0 {
		cfg.QueueWaitTimeoutS = 0
	}
	if cfg.SyncExecTimeoutS < 0 {
		cfg.SyncExecTimeoutS = 0
	}
	if cfg.ActivityTimeoutS < 0 {
		cfg.ActivityTimeoutS = 0
	}
	e := &LocalExecutor{
		cfg:          cfg,
		clock:        config.RealClock{},
		sigtermGrace: DefaultExecCancelGrace,
		lightSem:     newDynamicSem(cfg.LightConcurrency),
		heavySem:     newDynamicSem(cfg.HeavyConcurrency),
		deviceSems:   make(map[string]*dynamicSem),
		jobs:         make(map[string]*localTrackedJob),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// SetConcurrencyLimits updates the live light and heavy semaphore concurrency limits.
// Non-positive values leave the corresponding limit unchanged.
func (e *LocalExecutor) SetConcurrencyLimits(light, heavy int) {
	if e == nil {
		return
	}
	if light > 0 && e.lightSem != nil {
		e.lightSem.SetLimit(light)
	}
	if heavy > 0 && e.heavySem != nil {
		e.heavySem.SetLimit(heavy)
	}
}

// ConcurrencyLimits returns the current live light and heavy semaphore concurrency limits.
func (e *LocalExecutor) ConcurrencyLimits() (light, heavy int) {
	if e == nil {
		return 0, 0
	}
	if e.lightSem != nil {
		light = e.lightSem.Limit()
	}
	if e.heavySem != nil {
		heavy = e.heavySem.Limit()
	}
	return light, heavy
}

func (e *LocalExecutor) semaphoreFor(lockClass string) (*dynamicSem, string) {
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
			sem = newDynamicSem(1)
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

func (e *LocalExecutor) unregisterJob(id string) {
	e.mu.Lock()
	delete(e.jobs, id)
	e.mu.Unlock()
}

// HasActiveSessionExec reports whether an active or queued local execution is currently
// tracked for sessionID / leaseID. When leaseID is provided and does not match an active
// entry owned by sessionID, it falls back to scanning active jobs for sessionID so a stale
// execution_lease_id or same-second lease rotation never falsely reports inactive while
// another job for the same session is running.
func (e *LocalExecutor) HasActiveSessionExec(sessionID, leaseID string) bool {
	if e == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	leaseID = strings.TrimSpace(leaseID)
	if sessionID == "" && leaseID == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if leaseID != "" {
		if tj, ok := e.jobs[leaseID]; ok && tj != nil && (sessionID == "" || tj.sessionID == sessionID) {
			return true
		}
	}
	if sessionID != "" {
		for _, tj := range e.jobs {
			if tj != nil && tj.sessionID == sessionID {
				return true
			}
		}
	}
	return false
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
	if strings.TrimSpace(req.Cmd) == "" && len(req.Argv) == 0 {
		return ExecOutcome{Status: ExecStatusFailed, Err: errors.New("gate: empty command")}, errors.New("gate: empty command")
	}
	jobID := req.JobID
	if jobID == "" {
		jobID = ulid.Make().String()
	}
	req.JobID = jobID

	// Resolve and apply OS-native subprocess isolation BEFORE acquiring a semaphore or
	// spawning any subprocess so fail-closed ErrSandboxUnavailable guarantees 0 spawns (S9).
	var jobSentinelProxy *procutil.SentinelProxy
	closeJobSentinel := func() error {
		if jobSentinelProxy == nil {
			return nil
		}
		p := jobSentinelProxy
		jobSentinelProxy = nil
		return p.Close()
	}
	if policy, active := e.effectiveSandboxPolicy(req); active {
		if len(policy.SentinelEnv) == 0 && e.sentinelProxy == nil && len(e.cfg.Sandbox.CredentialMasks) > 0 {
			jobSandboxCfg := e.cfg.Sandbox
			sock := strings.TrimSpace(jobSandboxCfg.SentinelUnixSocket)
			if sock == "" {
				sock = strings.TrimSpace(policy.SentinelUnixSocket)
			}
			if sock != "" {
				uniqueSock := perJobSentinelUnixSocketPath(sock, jobID)
				jobSandboxCfg.SentinelUnixSocket = uniqueSock
				policy.SentinelUnixSocket = uniqueSock
			}
			sp, serr := StartSentinelProxyFromConfig(jobSandboxCfg)
			if serr != nil {
				out := ExecOutcome{
					JobID:      jobID,
					Status:     ExecStatusPolicyDenied,
					ExitCode:   -1,
					ErrSummary: serr.Error(),
					Err:        serr,
				}
				return out, serr
			}
			jobSentinelProxy = sp
			policy.SentinelEnv = sp.ChildEnvMap()
		}
		baseArgv := req.Argv
		if len(baseArgv) == 0 {
			baseArgv = []string{"sh", "-lc", req.Cmd}
		}
		prepared, err := procutil.PrepareSandboxedCommand(policy, baseArgv[0], baseArgv[1:])
		if err != nil {
			if cerr := closeJobSentinel(); cerr != nil {
				err = errors.Join(err, cerr)
			}
			out := ExecOutcome{
				JobID:      jobID,
				Status:     ExecStatusPolicyDenied,
				ExitCode:   -1,
				ErrSummary: err.Error(),
				Err:        err,
			}
			return out, err
		}
		req.Argv = append([]string{prepared.Exe}, prepared.Args...)
		if len(prepared.ExtraEnv) > 0 {
			mergedEnv := make(map[string]string, len(req.Env)+len(prepared.ExtraEnv))
			for k, v := range req.Env {
				mergedEnv[k] = v
			}
			for k, v := range prepared.ExtraEnv {
				mergedEnv[k] = v
			}
			req.Env = mergedEnv
		}
	}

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
		if cerr := closeJobSentinel(); cerr != nil {
			log.Printf("gate: close job sentinel proxy for %s: %v", jobID, cerr)
		}
		if tj.detached.Load() {
			e.mu.Lock()
			canceledByStop := tj.stoppedByCaller
			e.mu.Unlock()
			e.clearSessionWaitingExecWithOutcome(req.SessionID, jobID, canceledByStop)
		}
		e.unregisterJob(jobID)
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
	if ctx.Err() != nil || jobCtx.Err() != nil {
		out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
		finishJob(out)
		return out, context.Canceled
	}
	if !sem.TryAcquire() {
		if req.NoDetach || e.cfg.QueueWaitTimeoutS <= 0 {
			// Blocking callers (or a disabled queue wait timeout) wait for a slot instead of
			// arming queue_wait_timeout_s and detaching, so the returned outcome always
			// reflects the real command result.
			if e.hooks.OnQueued != nil {
				e.hooks.OnQueued(jobID, lockClass)
			}
			if err := sem.Acquire(jobCtx); err != nil {
				out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
				finishJob(out)
				return out, context.Canceled
			}
		} else {
			qTimer := e.clock.After(time.Duration(e.cfg.QueueWaitTimeoutS) * time.Second)
			if e.hooks.OnQueued != nil {
				e.hooks.OnQueued(jobID, lockClass)
			}
			switch sem.acquireOrTimeout(jobCtx, qTimer) {
			case semAcquired:
				// Semaphore acquired.
			case semCanceled:
				out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
				finishJob(out)
				return out, context.Canceled
			case semTimedOut:
				tj.detached.Store(true)
				stopBridge()
				e.markSessionWaitingExec(req.SessionID, jobID)
				markDetachedReady()
				if e.hooks.OnDetached != nil {
					e.hooks.OnDetached(jobID, ExecStatusDetachedQueued)
				}
				go func() {
					var out ExecOutcome
					if err := sem.Acquire(jobCtx); err != nil {
						out = ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
					} else {
						out = e.runWithSemaphore(jobCtx, req, sem)
					}
					<-detachedReady
					finishJob(out)
				}()
				return ExecOutcome{JobID: jobID, Status: ExecStatusDetachedQueued}, nil
			}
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

	// Blocking callers never detach: wait for the child to finish without arming
	// sync_exec_timeout_s. Caller ctx cancellation (via stopBridge) and activity_timeout_s
	// inside runShellProcessWithEnv still apply normally.
	if req.NoDetach || e.cfg.SyncExecTimeoutS <= 0 {
		out := <-resultCh
		finishJob(out)
		return out, out.Err
	}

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

func (e *LocalExecutor) runWithSemaphore(ctx context.Context, req ExecRequest, sem *dynamicSem) ExecOutcome {
	return e.runWithSemaphoreHook(ctx, req, sem, nil)
}

func (e *LocalExecutor) runWithSemaphoreHook(ctx context.Context, req ExecRequest, sem *dynamicSem, onStarted func()) ExecOutcome {
	defer sem.Release()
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

// SetOnSessionAttentionChanged registers a thread-safe callback invoked outside the executor
// lock whenever the executor commits a session attention_state transition (waiting_exec,
// running, idle) on a session row.
func (e *LocalExecutor) SetOnSessionAttentionChanged(fn func(sessionID, attentionState string)) {
	e.mu.Lock()
	e.onSessionAttentionChanged = fn
	e.mu.Unlock()
}

// sessionAttentionChanged reads the attention callback under the executor lock so callers can
// invoke it outside e.mu.
func (e *LocalExecutor) sessionAttentionChanged() func(sessionID, attentionState string) {
	e.mu.Lock()
	fn := e.onSessionAttentionChanged
	e.mu.Unlock()
	return fn
}

const (
	attentionSQLRetryAttempts = 5
	attentionSQLRetryDelay    = 10 * time.Millisecond
)

func isTransientSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

const attentionSQLTimeout = 5 * time.Second

// execAttentionSQLWithRetry runs op up to attentionSQLRetryAttempts times, retrying only
// transient SQLite busy/locked errors via e.clock.After while honoring ctx cancellation.
// Non-busy errors (including sql.ErrNoRows) return immediately on the first attempt.
func (e *LocalExecutor) execAttentionSQLWithRetry(ctx context.Context, op func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for attempt := 0; attempt < attentionSQLRetryAttempts; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			if lastErr != nil {
				return lastErr
			}
			return cerr
		}
		lastErr = op(ctx)
		if lastErr == nil || !isTransientSQLiteBusyError(lastErr) {
			return lastErr
		}
		if attempt+1 < attentionSQLRetryAttempts {
			clk := e.clock
			if clk == nil {
				clk = config.RealClock{}
			}
			select {
			case <-ctx.Done():
				return lastErr
			case <-clk.After(attentionSQLRetryDelay):
			}
		}
	}
	return lastErr
}

func (e *LocalExecutor) markSessionWaitingExec(sessionID, jobID string) {
	if e.store == nil || sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), attentionSQLTimeout)
	defer cancel()
	var res sql.Result
	err := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
		var uerr error
		res, uerr = e.store.Writer().ExecContext(c,
			`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
			jobID, e.clock.Now().Unix(), sessionID,
		)
		return uerr
	})
	if err != nil {
		log.Printf("gate: mark session %s waiting_exec (lease %s) failed: %v", sessionID, jobID, err)
		return
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		log.Printf("gate: mark session %s waiting_exec (lease %s) rows affected: %v", sessionID, jobID, aerr)
		return
	}
	if affected == 0 {
		return
	}
	if onAttention := e.sessionAttentionChanged(); onAttention != nil {
		onAttention(sessionID, "waiting_exec")
	}
}

func (e *LocalExecutor) clearSessionWaitingExec(sessionID, jobID string) {
	e.clearSessionWaitingExecWithOutcome(sessionID, jobID, false)
}

func (e *LocalExecutor) clearSessionWaitingExecWithOutcome(sessionID, jobID string, canceledByStop bool) {
	if e.store == nil || sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), attentionSQLTimeout)
	defer cancel()
	if canceledByStop {
		if err := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
			_, uerr := e.store.Writer().ExecContext(c,
				`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
				sessionID, jobID,
			)
			return uerr
		}); err != nil {
			log.Printf("gate: clear canceled session %s execution lease %s failed: %v", sessionID, jobID, err)
		}
		return
	}

	e.mu.Lock()
	isTurnActive := e.isTurnActive
	onCleared := e.onWaitingExecCleared
	onAttention := e.onSessionAttentionChanged
	e.mu.Unlock()

	if isTurnActive != nil && isTurnActive(sessionID) {
		var turnCount, userTurnEpoch int64
		err := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
			return e.store.Writer().QueryRowContext(c,
				`UPDATE sessions SET attention_state = 'running', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND execution_lease_id = ? AND attention_state = 'waiting_exec' RETURNING turn_count, user_turn_epoch;`,
				e.clock.Now().Unix(), sessionID, jobID,
			).Scan(&turnCount, &userTurnEpoch)
		})
		if err == nil {
			if !isTurnActive(sessionID) {
				var idleRes sql.Result
				ierr := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
					var uerr error
					idleRes, uerr = e.store.Writer().ExecContext(c,
						`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running' AND turn_count = ? AND user_turn_epoch = ? AND execution_lease_id IS NULL;`,
						e.clock.Now().Unix(), sessionID, turnCount, userTurnEpoch,
					)
					return uerr
				})
				if ierr != nil {
					log.Printf("gate: dekker transition session %s running->idle (lease %s) failed: %v", sessionID, jobID, ierr)
					return
				}
				idleAffected, irerr := idleRes.RowsAffected()
				if irerr != nil {
					log.Printf("gate: dekker transition session %s running->idle (lease %s) rows affected: %v", sessionID, jobID, irerr)
					return
				}
				if idleAffected > 0 {
					// Emit attention idle before onCleared so a synchronous prompt
					// drain inside onCleared can never emit turn_running first.
					if onAttention != nil {
						onAttention(sessionID, "idle")
					}
					if onCleared != nil {
						onCleared(sessionID, jobID)
					}
				}
				return
			}
			// waiting_exec -> running succeeded while the originating turn is still active.
			if onAttention != nil {
				onAttention(sessionID, "running")
			}
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("gate: transition session %s waiting_exec->running (lease %s) failed: %v", sessionID, jobID, err)
			return
		}
		if cerr := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
			_, uerr := e.store.Writer().ExecContext(c,
				`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
				sessionID, jobID,
			)
			return uerr
		}); cerr != nil {
			log.Printf("gate: clear session %s execution lease %s (no waiting_exec row) failed: %v", sessionID, jobID, cerr)
		}
		return
	}

	var res sql.Result
	err := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
		var uerr error
		res, uerr = e.store.Writer().ExecContext(c,
			`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND execution_lease_id = ? AND attention_state = 'waiting_exec';`,
			e.clock.Now().Unix(), sessionID, jobID,
		)
		return uerr
	})
	if err != nil {
		log.Printf("gate: clear session %s waiting_exec->idle (lease %s) failed: %v", sessionID, jobID, err)
		return
	}
	affected, rerr := res.RowsAffected()
	if rerr != nil {
		log.Printf("gate: clear session %s waiting_exec->idle (lease %s) rows affected: %v", sessionID, jobID, rerr)
		return
	}
	if affected > 0 {
		// Emit attention idle before onCleared so a synchronous prompt drain
		// inside onCleared can never emit turn_running before idle.
		if onAttention != nil {
			onAttention(sessionID, "idle")
		}
		if onCleared != nil {
			onCleared(sessionID, jobID)
		}
		return
	}
	if cerr := e.execAttentionSQLWithRetry(ctx, func(c context.Context) error {
		_, uerr := e.store.Writer().ExecContext(c,
			`UPDATE sessions SET execution_lease_id = NULL WHERE id = ? AND execution_lease_id = ?;`,
			sessionID, jobID,
		)
		return uerr
	}); cerr != nil {
		log.Printf("gate: clear session %s execution lease %s failed: %v", sessionID, jobID, cerr)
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
