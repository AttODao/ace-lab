// Package gate implements LocalExecutor (3-class semaphores with clock-driven auto-detach),
// HttpOffloadBroker (HTTP offload lease broker API + offload CLI exit-code classification),
// and the Tier 4 GateRunner (pre-policy, gates, visual checks, 2-stage reviewer, post_apply_probes).
package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/oklog/ulid/v2"
)

const (
	// DefaultOffloadPollInterval is the default WoL status polling interval.
	DefaultOffloadPollInterval = 5 * time.Second
	// DefaultExecCancelGrace bounds SIGTERM wait before SIGKILL escalation.
	DefaultExecCancelGrace = 500 * time.Millisecond
	// maxCapturedOutputBytes bounds buffered stdout/stderr per exec invocation.
	maxCapturedOutputBytes = 1 << 20
)

// ExecStatus classifies the outcome of an ExecutionBackend command.
type ExecStatus string

const (
	ExecStatusPassed          ExecStatus = "passed"
	ExecStatusFailed          ExecStatus = "failed"
	ExecStatusInfraError      ExecStatus = "infra_error"
	ExecStatusDetachedQueued  ExecStatus = "detached_queued"
	ExecStatusDetachedRunning ExecStatus = "detached_running"
	ExecStatusCanceled        ExecStatus = "canceled"
)

// ExecRequest describes a command submitted to LocalExecutor or HttpOffloadBroker.
type ExecRequest struct {
	JobID        string
	SessionID    string
	Cmd          string
	WorktreePath string
	Backend      string            // "default" | "local" | "offload"
	LockClass    string            // "light" | "heavy" | "device:<name>"
	Kind         string            // "offload" | "flow"
	Metadata     map[string]string // optional lease metadata
}

// ExecOutcome captures the result of an ExecutionBackend invocation.
type ExecOutcome struct {
	JobID       string
	Status      ExecStatus
	ExitCode    int
	Output      string
	Stderr      string
	InfraReason string
	Err         error
}

// ExecutionBackend submits commands without occupying ACP worker slots on detach/exec.
type ExecutionBackend interface {
	SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error)
	StopSession(ctx context.Context, sessionID string) error
}

// ExecutorHooks provides deterministic synchronization callbacks for tests and observability.
type ExecutorHooks struct {
	OnQueued           func(jobID, lockClass string)
	OnStarted          func(jobID, lockClass string, pid int)
	OnOutput           func(jobID string)
	OnActivityRearmed  func(jobID string, remaining time.Duration)
	OnSyncTimerArmed   func(jobID string)
	OnDetached         func(jobID string, status ExecStatus)
	OnHeartbeatArmed   func(jobID, leaseID string)
	OnCompleted        func(jobID string, out ExecOutcome)
	OnWoLPollTickArmed func(jobID string)
}

type trackedJob struct {
	id        string
	sessionID string
	cancel    context.CancelFunc
	done      chan struct{}
	detached  atomic.Bool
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

	lightSem   chan struct{}
	heavySem   chan struct{}
	mu         sync.Mutex
	deviceSems map[string]chan struct{}
	jobs       map[string]*trackedJob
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
		jobs:         make(map[string]*trackedJob),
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

func (e *LocalExecutor) registerJob(tj *trackedJob) {
	e.mu.Lock()
	e.jobs[tj.id] = tj
	e.mu.Unlock()
}

func (e *LocalExecutor) unregisterJob(id string) {
	e.mu.Lock()
	delete(e.jobs, id)
	e.mu.Unlock()
}

// StopSession cancels every active or queued job belonging to sessionID and blocks until
// each child PGID has terminated and its semaphore slot has been released.
func (e *LocalExecutor) StopSession(_ context.Context, sessionID string) error {
	e.mu.Lock()
	var targets []*trackedJob
	for _, tj := range e.jobs {
		if tj.sessionID == sessionID {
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
	targets := make([]*trackedJob, 0, len(e.jobs))
	for _, tj := range e.jobs {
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
	tj := &trackedJob{
		id:        jobID,
		sessionID: req.SessionID,
		cancel:    jobCancel,
		done:      make(chan struct{}),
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
		e.unregisterJob(jobID)
		if tj.detached.Load() {
			e.clearSessionWaitingExec(req.SessionID, jobID)
		}
		if e.hooks.OnCompleted != nil {
			e.hooks.OnCompleted(jobID, out)
		}
		if tj.detached.Load() {
			e.publishCompletion(req.SessionID, out)
		}
		close(tj.done)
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
			acquired = true
		case <-jobCtx.Done():
			out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
			finishJob(out)
			return out, context.Canceled
		case <-qTimer:
			tj.detached.Store(true)
			stopBridge()
			e.markSessionWaitingExec(req.SessionID, jobID)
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
	return runShellProcess(
		ctx,
		req.JobID,
		req.WorktreePath,
		[]string{"sh", "-lc", req.Cmd},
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

func (e *LocalExecutor) markSessionWaitingExec(sessionID, jobID string) {
	if e.store == nil || sessionID == "" {
		return
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = ?, updated_at = ? WHERE id = ?;`,
		jobID, e.clock.Now().Unix(), sessionID,
	); err != nil {
		return
	}
}

func (e *LocalExecutor) clearSessionWaitingExec(sessionID, jobID string) {
	if e.store == nil || sessionID == "" {
		return
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET execution_lease_id = NULL, updated_at = ? WHERE id = ? AND execution_lease_id = ?;`,
		e.clock.Now().Unix(), sessionID, jobID,
	); err != nil {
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

// HttpOffloadBroker implements the HTTP offload lease broker API (GET /v1/status, POST /v1/leases,
// ttl_sec/3 POST /v1/leases/{id}/heartbeat, DELETE /v1/leases/{id}) and offload CLI execution.
type HttpOffloadBroker struct {
	cfg          config.ExecutionConfig
	clock        config.Clock
	pollInterval time.Duration
	client       *http.Client
	hooks        ExecutorHooks
	sigtermGrace time.Duration

	mu   sync.Mutex
	jobs map[string]*trackedJob
}

// OffloadOption configures HttpOffloadBroker.
type OffloadOption func(*HttpOffloadBroker)

// WithOffloadClock injects a deterministic Clock.
func WithOffloadClock(clock config.Clock) OffloadOption {
	return func(b *HttpOffloadBroker) {
		if clock != nil {
			b.clock = clock
		}
	}
}

// WithOffloadPollInterval overrides the WoL GET /v1/status poll interval.
func WithOffloadPollInterval(d time.Duration) OffloadOption {
	return func(b *HttpOffloadBroker) {
		if d > 0 {
			b.pollInterval = d
		}
	}
}

// WithOffloadHTTPClient injects a custom HTTP client.
func WithOffloadHTTPClient(client *http.Client) OffloadOption {
	return func(b *HttpOffloadBroker) {
		if client != nil {
			b.client = client
		}
	}
}

// WithOffloadHooks installs deterministic lifecycle callbacks.
func WithOffloadHooks(hooks ExecutorHooks) OffloadOption {
	return func(b *HttpOffloadBroker) { b.hooks = hooks }
}

// WithOffloadSIGTERMGrace configures SIGTERM wait before SIGKILL escalation.
func WithOffloadSIGTERMGrace(d time.Duration) OffloadOption {
	return func(b *HttpOffloadBroker) {
		if d > 0 {
			b.sigtermGrace = d
		}
	}
}

// NewHttpOffloadBroker constructs an HttpOffloadBroker from cfg.
func NewHttpOffloadBroker(cfg config.ExecutionConfig, opts ...OffloadOption) *HttpOffloadBroker {
	if strings.TrimSpace(cfg.OffloadCommand) == "" {
		cfg.OffloadCommand = "offload run"
	}
	if cfg.OffloadLeaseTTLSec < 15 {
		cfg.OffloadLeaseTTLSec = 120
	}
	if cfg.OffloadWoLGraceSec < 5 {
		cfg.OffloadWoLGraceSec = 600
	}
	if cfg.ActivityTimeoutS < 1 {
		cfg.ActivityTimeoutS = 180
	}
	b := &HttpOffloadBroker{
		cfg:          cfg,
		clock:        config.RealClock{},
		pollInterval: DefaultOffloadPollInterval,
		client:       &http.Client{Timeout: 15 * time.Second},
		sigtermGrace: DefaultExecCancelGrace,
		jobs:         make(map[string]*trackedJob),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// StopSession cancels every active offload job for sessionID and blocks until each child PGID
// is dead and its broker DELETE /v1/leases/{id} request has completed synchronously.
func (b *HttpOffloadBroker) StopSession(_ context.Context, sessionID string) error {
	b.mu.Lock()
	var targets []*trackedJob
	for _, tj := range b.jobs {
		if tj.sessionID == sessionID {
			targets = append(targets, tj)
		}
	}
	b.mu.Unlock()

	for _, tj := range targets {
		tj.cancel()
	}
	for _, tj := range targets {
		<-tj.done
	}
	return nil
}

// StopAll cancels every active offload job and waits for PGID termination and DELETE /v1/leases/{id}
// release or ctx expiry.
func (b *HttpOffloadBroker) StopAll(ctx context.Context) error {
	b.mu.Lock()
	targets := make([]*trackedJob, 0, len(b.jobs))
	for _, tj := range b.jobs {
		targets = append(targets, tj)
	}
	b.mu.Unlock()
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

// Shutdown aliases StopAll to terminate all offload jobs and release leases on daemon teardown.
func (b *HttpOffloadBroker) Shutdown(ctx context.Context) error {
	return b.StopAll(ctx)
}

// SubmitOrRun acquires an HTTP offload lease (handling 423/503/WoL), heartbeats at ttl_sec/3,
// executes offload_command -- sh -lc <cmd>, classifies exit codes 75/78/255 as infra_error,
// and synchronously releases the lease before returning.
func (b *HttpOffloadBroker) SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error) {
	if strings.TrimSpace(req.Cmd) == "" {
		err := errors.New("gate: empty offload command")
		return ExecOutcome{Status: ExecStatusFailed, Err: err}, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(b.cfg.OffloadBrokerURL), "/")
	if baseURL == "" {
		err := errors.New("gate: offload_broker_url not configured")
		return ExecOutcome{Status: ExecStatusInfraError, InfraReason: err.Error(), Err: err}, nil
	}

	jobID := req.JobID
	if jobID == "" {
		jobID = ulid.Make().String()
	}
	req.JobID = jobID

	jobCtx, jobCancel := context.WithCancel(context.Background())
	tj := &trackedJob{
		id:        jobID,
		sessionID: req.SessionID,
		cancel:    jobCancel,
		done:      make(chan struct{}),
	}
	b.mu.Lock()
	b.jobs[jobID] = tj
	b.mu.Unlock()

	stopBridge := context.AfterFunc(ctx, jobCancel)
	defer func() {
		stopBridge()
		jobCancel()
		b.mu.Lock()
		delete(b.jobs, jobID)
		b.mu.Unlock()
		close(tj.done)
	}()

	leaseID := ulid.Make().String()
	kind := req.Kind
	if kind == "" {
		kind = "offload"
	}
	acquired, adoptedLeaseID, infraReason, aerr := b.acquireLeaseWithWoL(jobCtx, baseURL, jobID, leaseID, kind, req)
	if adoptedLeaseID != "" {
		leaseID = adoptedLeaseID
	}
	if aerr != nil {
		if jobCtx.Err() != nil {
			out := ExecOutcome{JobID: jobID, Status: ExecStatusCanceled, Err: context.Canceled}
			if b.hooks.OnCompleted != nil {
				b.hooks.OnCompleted(jobID, out)
			}
			return out, context.Canceled
		}
		out := ExecOutcome{JobID: jobID, Status: ExecStatusInfraError, InfraReason: infraReason}
		if b.hooks.OnCompleted != nil {
			b.hooks.OnCompleted(jobID, out)
		}
		return out, nil
	}
	if !acquired {
		out := ExecOutcome{JobID: jobID, Status: ExecStatusInfraError, InfraReason: infraReason}
		if b.hooks.OnCompleted != nil {
			b.hooks.OnCompleted(jobID, out)
		}
		return out, nil
	}

	hbCtx, hbCancel := context.WithCancel(jobCtx)
	hbDone := make(chan struct{})
	hbInterval := time.Duration(b.cfg.OffloadLeaseTTLSec) * time.Second / 3
	if hbInterval < time.Millisecond {
		hbInterval = time.Millisecond
	}
	hbTicker := b.clock.NewTicker(hbInterval)
	go func() {
		defer close(hbDone)
		defer hbTicker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-hbTicker.C():
				b.sendHeartbeat(hbCtx, baseURL, leaseID)
			}
		}
	}()
	if b.hooks.OnHeartbeatArmed != nil {
		b.hooks.OnHeartbeatArmed(jobID, leaseID)
	}

	// Guaranteed synchronous cleanup: stop heartbeat, wait for child exit, DELETE lease.
	defer func() {
		hbCancel()
		<-hbDone
		b.releaseLease(baseURL, leaseID)
	}()

	baseArgv := strings.Fields(b.cfg.OffloadCommand)
	if len(baseArgv) == 0 {
		baseArgv = []string{"offload", "run"}
	}
	argv := make([]string, 0, len(baseArgv)+4)
	argv = append(argv, baseArgv...)
	argv = append(argv, "--", "sh", "-lc", req.Cmd)

	out := runShellProcess(
		jobCtx,
		jobID,
		req.WorktreePath,
		argv,
		b.clock,
		time.Duration(b.cfg.ActivityTimeoutS)*time.Second,
		0,
		b.sigtermGrace,
		func(pid int) {
			if b.hooks.OnStarted != nil {
				b.hooks.OnStarted(jobID, req.LockClass, pid)
			}
		},
		b.hooks.OnOutput,
		b.hooks.OnActivityRearmed,
		true,
	)
	if b.hooks.OnCompleted != nil {
		b.hooks.OnCompleted(jobID, out)
	}
	if out.Status == ExecStatusCanceled {
		return out, context.Canceled
	}
	return out, nil
}

func (b *HttpOffloadBroker) acquireLeaseWithWoL(
	ctx context.Context,
	baseURL, jobID, leaseID, kind string,
	req ExecRequest,
) (bool, string, string, error) {
	deadline := b.clock.Now().Add(time.Duration(b.cfg.OffloadWoLGraceSec) * time.Second)
	meta := req.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	payload := struct {
		LeaseID  string            `json:"lease_id"`
		Kind     string            `json:"kind"`
		Owner    string            `json:"owner"`
		TTLSec   int               `json:"ttl_sec"`
		Wake     bool              `json:"wake"`
		Metadata map[string]string `json:"metadata"`
	}{
		LeaseID:  leaseID,
		Kind:     kind,
		Owner:    "ace-lab:" + jobID,
		TTLSec:   b.cfg.OffloadLeaseTTLSec,
		Wake:     true,
		Metadata: meta,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return false, "", "marshal lease request failed", err
	}

	var ticker config.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		statusCode, bodyStr, perr := b.doLeasePost(ctx, baseURL+"/v1/leases", bodyBytes)
		if perr != nil {
			return false, "", "broker lease request failed: " + perr.Error(), perr
		}
		if statusCode >= 200 && statusCode < 300 {
			adopted := leaseID
			var lr struct {
				LeaseID string `json:"lease_id"`
			}
			if strings.TrimSpace(bodyStr) != "" {
				if jerr := json.Unmarshal([]byte(bodyStr), &lr); jerr == nil && strings.TrimSpace(lr.LeaseID) != "" {
					adopted = strings.TrimSpace(lr.LeaseID)
				}
			}
			return true, adopted, "", nil
		}
		if statusCode == http.StatusLocked {
			return false, "", "PAUSED_BY_HUMAN", nil
		}
		if statusCode == http.StatusServiceUnavailable {
			upper := strings.ToUpper(bodyStr)
			if strings.Contains(upper, "DRAINING_HUMAN") {
				return false, "", "DRAINING_HUMAN", nil
			}
			if strings.Contains(upper, "DRAINING_AUTO") {
				return false, "", "DRAINING_AUTO", nil
			}
			// HOST_OFFLINE or wake-in-progress: poll GET /v1/status until host reports ready
			// WITHOUT re-POSTing /v1/leases on every tick.
			if !b.clock.Now().Before(deadline) {
				return false, "", "HOST_OFFLINE_WOL_TIMEOUT", nil
			}
			if ticker == nil {
				ticker = b.clock.NewTicker(b.pollInterval)
				if b.hooks.OnWoLPollTickArmed != nil {
					b.hooks.OnWoLPollTickArmed(jobID)
				}
			}
			ready := false
			for !ready {
				select {
				case <-ctx.Done():
					return false, "", "canceled", ctx.Err()
				case <-ticker.C():
					if !b.clock.Now().Before(deadline) {
						return false, "", "HOST_OFFLINE_WOL_TIMEOUT", nil
					}
					state, httpCode, reason := b.pollStatus(ctx, baseURL)
					if httpCode == http.StatusLocked || state == "paused" {
						if reason == "" {
							reason = "PAUSED_BY_HUMAN"
						}
						return false, "", reason, nil
					}
					if state == "draining" || strings.HasPrefix(reason, "DRAINING_") {
						if reason == "" {
							reason = "DRAINING_HUMAN"
						}
						return false, "", reason, nil
					}
					if isOffloadReadyState(state) {
						ready = true
					}
				}
			}
			continue
		}
		return false, "", fmt.Sprintf("broker HTTP %d: %s", statusCode, strings.TrimSpace(bodyStr)), nil
	}
}

func isOffloadReadyState(state string) bool {
	switch state {
	case "ready", "online", "idle", "active":
		return true
	default:
		return false
	}
}

func (b *HttpOffloadBroker) doLeasePost(ctx context.Context, endpoint string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 16384))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return resp.StatusCode, string(raw), errors.Join(rerr, cerr)
	}
	return resp.StatusCode, string(raw), nil
}

func (b *HttpOffloadBroker) pollStatus(ctx context.Context, baseURL string) (state string, httpStatus int, reason string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/status", nil)
	if err != nil {
		return "", 0, ""
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return "", 0, ""
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 16384))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return "", resp.StatusCode, ""
	}
	httpStatus = resp.StatusCode
	if httpStatus == http.StatusLocked {
		return "paused", httpStatus, "PAUSED_BY_HUMAN"
	}
	var body struct {
		State  string `json:"state"`
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	if jerr := json.Unmarshal(raw, &body); jerr == nil {
		state = strings.ToLower(strings.TrimSpace(body.State))
		codeUpper := strings.ToUpper(strings.TrimSpace(body.Code))
		switch codeUpper {
		case "PAUSED_BY_HUMAN":
			return "paused", httpStatus, "PAUSED_BY_HUMAN"
		case "DRAINING_HUMAN", "DRAINING_AUTO":
			return "draining", httpStatus, codeUpper
		}
		if body.Reason != "" {
			reason = body.Reason
		}
	}
	upperRaw := strings.ToUpper(string(raw))
	if state == "" {
		switch {
		case strings.Contains(upperRaw, "PAUSED_BY_HUMAN"):
			return "paused", httpStatus, "PAUSED_BY_HUMAN"
		case strings.Contains(upperRaw, "DRAINING_HUMAN"):
			return "draining", httpStatus, "DRAINING_HUMAN"
		case strings.Contains(upperRaw, "DRAINING_AUTO"):
			return "draining", httpStatus, "DRAINING_AUTO"
		}
	}
	return state, httpStatus, reason
}

func (b *HttpOffloadBroker) sendHeartbeat(ctx context.Context, baseURL, leaseID string) {
	body, err := json.Marshal(struct {
		TTLSec int `json:"ttl_sec"`
	}{TTLSec: b.cfg.OffloadLeaseTTLSec})
	if err != nil {
		return
	}
	endpoint := baseURL + "/v1/leases/" + url.PathEscape(leaseID) + "/heartbeat"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			return
		}
		return
	}
	if err := resp.Body.Close(); err != nil {
		return
	}
}

func (b *HttpOffloadBroker) releaseLease(baseURL, leaseID string) {
	relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint := baseURL + "/v1/leases/" + url.PathEscape(leaseID)
	req, err := http.NewRequestWithContext(relCtx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			return
		}
		return
	}
	if err := resp.Body.Close(); err != nil {
		return
	}
}

// ExecutionRouter routes "local", "offload", and "default" requests to the appropriate backend.
type ExecutionRouter struct {
	Local   ExecutionBackend
	Offload ExecutionBackend
}

// SubmitOrRun dispatches req to Local or Offload based on req.Backend.
func (r *ExecutionRouter) SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error) {
	switch req.Backend {
	case "offload":
		if r.Offload == nil {
			return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "offload backend not configured"}, nil
		}
		return r.Offload.SubmitOrRun(ctx, req)
	case "local":
		if r.Local == nil {
			return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "local backend not configured"}, nil
		}
		return r.Local.SubmitOrRun(ctx, req)
	default:
		if r.Offload != nil {
			return r.Offload.SubmitOrRun(ctx, req)
		}
		if r.Local != nil {
			return r.Local.SubmitOrRun(ctx, req)
		}
		return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "no execution backend configured"}, nil
	}
}

// StopSession stops active/queued jobs across both Local and Offload backends synchronously.
func (r *ExecutionRouter) StopSession(ctx context.Context, sessionID string) error {
	var errs []error
	if r.Local != nil {
		if err := r.Local.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	if r.Offload != nil {
		if err := r.Offload.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (cb *cappedBuffer) Write(p []byte) (int, error) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	rem := maxCapturedOutputBytes - cb.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			if _, err := cb.buf.Write(p); err != nil {
				return len(p), err
			}
		} else {
			if _, err := cb.buf.Write(p[:rem]); err != nil {
				return len(p), err
			}
		}
	}
	return len(p), nil
}

func (cb *cappedBuffer) String() string {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.buf.String()
}

func runShellProcess(
	ctx context.Context,
	jobID, dir string,
	argv []string,
	clock config.Clock,
	activityTimeout, execTimeout, sigtermGrace time.Duration,
	onStarted func(pid int),
	onOutput func(jobID string),
	onActivityRearmed func(jobID string, remaining time.Duration),
	isOffload bool,
) ExecOutcome {
	cmd := exec.Command(argv[0], argv[1:]...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = newExecSysProcAttr()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return ExecOutcome{JobID: jobID, Status: ExecStatusInfraError, InfraReason: err.Error(), Err: err}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		cerr := stdoutPipe.Close()
		return ExecOutcome{JobID: jobID, Status: ExecStatusInfraError, InfraReason: errors.Join(err, cerr).Error(), Err: err}
	}

	if err := cmd.Start(); err != nil {
		return ExecOutcome{
			JobID:       jobID,
			Status:      ExecStatusInfraError,
			InfraReason: err.Error(),
			Err:         err,
		}
	}
	pid := cmd.Process.Pid

	var stdoutBuf, stderrBuf cappedBuffer
	var lastAct atomic.Int64
	lastAct.Store(clock.Now().UnixNano())

	var pipeWG sync.WaitGroup
	drain := func(r io.Reader, dst *cappedBuffer) {
		defer pipeWG.Done()
		var tmp [4096]byte
		for {
			n, rerr := r.Read(tmp[:])
			if n > 0 {
				if _, werr := dst.Write(tmp[:n]); werr != nil {
					return
				}
				lastAct.Store(clock.Now().UnixNano())
				if onOutput != nil {
					onOutput(jobID)
				}
			}
			if rerr != nil {
				return
			}
		}
	}
	pipeWG.Add(2)
	go drain(stdoutPipe, &stdoutBuf)
	go drain(stderrPipe, &stderrBuf)

	waitDone := make(chan error, 1)
	go func() {
		pipeWG.Wait()
		waitDone <- cmd.Wait()
	}()

	// Arm activity and absolute execution timers BEFORE calling onStarted(pid) so
	// FakeClock tests advancing right after OnStarted never race timer registration.
	var actTimer <-chan time.Time
	if activityTimeout > 0 {
		actTimer = clock.After(activityTimeout)
	}
	var execTimer <-chan time.Time
	if execTimeout > 0 {
		execTimer = clock.After(execTimeout)
	}
	if onStarted != nil {
		onStarted(pid)
	}

	timedOut := false
	execTimedOut := false
	canceled := false
	var waitErr error

waitLoop:
	for {
		select {
		case waitErr = <-waitDone:
			break waitLoop
		case <-execTimer:
			timedOut = true
			execTimedOut = true
			waitErr = killProcessGroup(pid, clock, sigtermGrace, waitDone)
			break waitLoop
		case <-actTimer:
			elapsed := time.Duration(clock.Now().UnixNano() - lastAct.Load())
			if elapsed < activityTimeout {
				remaining := activityTimeout - elapsed
				actTimer = clock.After(remaining)
				if onActivityRearmed != nil {
					onActivityRearmed(jobID, remaining)
				}
				continue
			}
			timedOut = true
			waitErr = killProcessGroup(pid, clock, sigtermGrace, waitDone)
			break waitLoop
		case <-ctx.Done():
			canceled = true
			waitErr = killProcessGroup(pid, clock, sigtermGrace, waitDone)
			break waitLoop
		}
	}

	out := ExecOutcome{
		JobID:  jobID,
		Output: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}
	if canceled {
		out.Status = ExecStatusCanceled
		out.ExitCode = -1
		out.Err = context.Canceled
		return out
	}
	if timedOut {
		out.Status = ExecStatusFailed
		out.ExitCode = -1
		if execTimedOut {
			out.InfraReason = "exec timeout"
			out.Err = context.DeadlineExceeded
		} else {
			out.InfraReason = "activity timeout"
			out.Err = errors.New("gate: activity timeout")
		}
		return out
	}
	if waitErr == nil {
		out.Status = ExecStatusPassed
		out.ExitCode = 0
		return out
	}

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		out.ExitCode = exitErr.ExitCode()
		if isOffload && isOffloadInfraExitCode(out.ExitCode) {
			out.Status = ExecStatusInfraError
			out.InfraReason = fmt.Sprintf("offload exit %d", out.ExitCode)
			return out
		}
		out.Status = ExecStatusFailed
		out.Err = waitErr
		return out
	}
	out.Status = ExecStatusInfraError
	out.InfraReason = waitErr.Error()
	out.Err = waitErr
	return out
}

func isOffloadInfraExitCode(code int) bool {
	return code == 75 || code == 78 || code == 255
}

func pgidAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return !errors.Is(err, syscall.ESRCH)
}

func killProcessGroup(pid int, clock config.Clock, sigtermGrace time.Duration, waitDone <-chan error) error {
	if pid <= 0 {
		return nil
	}
	if sigtermGrace <= 0 {
		sigtermGrace = DefaultExecCancelGrace
	}
	var waitErr error
	leaderReaped := false
	escalated := false

	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		escalated = true
		waitErr = errors.Join(waitErr, err)
	}

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()

	if !escalated {
		deadlineCh := clock.After(sigtermGrace)
		wallTimer := time.NewTimer(sigtermGrace)
		defer wallTimer.Stop()
		waitDoneCh := waitDone

		for {
			if waitDoneCh != nil {
				select {
				case waitErr = <-waitDoneCh:
					leaderReaped = true
					waitDoneCh = nil
				default:
				}
			}
			if leaderReaped && !pgidAlive(pid) {
				return waitErr
			}
			select {
			case waitErr = <-waitDoneCh:
				leaderReaped = true
				waitDoneCh = nil
			case <-deadlineCh:
				escalated = true
			case <-wallTimer.C:
				escalated = true
			case <-poll.C:
			}
			if escalated {
				break
			}
		}
	}

	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		waitErr = errors.Join(waitErr, err)
	}
	if !leaderReaped {
		if werr := <-waitDone; werr != nil {
			waitErr = errors.Join(waitErr, werr)
		}
	}
	reapTimer := time.NewTimer(2 * time.Second)
	defer reapTimer.Stop()
	for pgidAlive(pid) {
		select {
		case <-reapTimer.C:
			return errors.Join(waitErr, fmt.Errorf("gate: process group -%d survived SIGKILL reap window", pid))
		case <-poll.C:
		}
	}
	return waitErr
}
