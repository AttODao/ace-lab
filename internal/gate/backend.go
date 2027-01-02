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
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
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
	ExecStatusPolicyDenied    ExecStatus = "policy_denied"
	ExecStatusDetachedQueued  ExecStatus = "detached_queued"
	ExecStatusDetachedRunning ExecStatus = "detached_running"
	ExecStatusCanceled        ExecStatus = "canceled"
)

// Well-known ExecOutcome.InfraReason values returned by offload lease brokers.
const (
	InfraReasonHostOfflineNoWake = "HOST_OFFLINE_NO_WAKE"
	InfraReasonPausedByHuman     = "PAUSED_BY_HUMAN"
	InfraReasonDrainingHuman     = "DRAINING_HUMAN"
	InfraReasonDrainingAuto      = "DRAINING_AUTO"
	InfraReasonDrainingReboot    = "DRAINING_REBOOT"
)

// ExecRequest describes a command submitted to LocalExecutor, HttpOffloadBroker, or custom backends.
type ExecRequest struct {
	JobID        string
	SessionID    string
	Cmd          string
	Argv         []string          // optional direct argv executed without sh -lc when non-empty
	Env          map[string]string // optional extra environment variables
	WorktreePath string
	Backend      string            // "default" | "local" | "offload" | custom registered name
	LockClass    string            // "light" | "heavy" | "device:<name>"
	Kind         string            // "offload" | "flow"
	Metadata     map[string]string // optional lease metadata
	// NoWake requests non-waking offload lease acquisition (wake=false) that fails fast
	// on offline/HTTP 503 without WoL polling.
	NoWake bool
	// NoDetach disables clock-driven auto-detach for blocking callers (such as Flow exec
	// nodes) that must observe the final outcome of the command in the same call instead of
	// receiving ExecStatusDetachedQueued/ExecStatusDetachedRunning. When true, queue waits
	// block on semaphore acquisition rather than arming queue_wait_timeout_s, and the
	// synchronous wait blocks on command completion rather than arming sync_exec_timeout_s.
	// Caller ctx cancellation and activity_timeout_s still apply normally.
	NoDetach bool
	// Sandbox optionally overrides the executor's default OS-native subprocess isolation policy.
	Sandbox *procutil.SandboxPolicy
}

// ExecOutcome captures the result of an ExecutionBackend invocation.
type ExecOutcome struct {
	JobID       string
	Status      ExecStatus
	ExitCode    int
	Output      string
	Stderr      string
	InfraReason string
	// InfraError marks an infrastructure-level refusal that must never be counted as a
	// code strike (for example a dirty-worktree offload rejection).
	InfraError bool
	// ErrSummary is a concise human-readable failure summary for logs and handoff cards.
	ErrSummary string
	Err        error
	// ExecutedBackend records the backend that actually ran the request (for example "local"
	// after an offload no-wake local fallback).
	ExecutedBackend string
	// RoutingReason records why the router selected the executed backend.
	RoutingReason string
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

// ExecutionRouter routes "local", "offload", "default", and custom registered backend requests.
type ExecutionRouter struct {
	Local   ExecutionBackend
	Offload ExecutionBackend
	// AutoOffloadPatterns overrides config.DefaultAutoOffloadPatterns when non-nil.
	AutoOffloadPatterns []string
	mu                  sync.RWMutex
	Extra               map[string]ExecutionBackend
}

// Register attaches a custom ExecutionBackend under name (or updates Local/Offload for those names).
// The reserved name "default" is rejected to prevent shadowing default routing.
func (r *ExecutionRouter) Register(name string, b ExecutionBackend) {
	if r == nil || b == nil {
		return
	}
	k := strings.TrimSpace(name)
	if k == "" || k == "default" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch k {
	case "local":
		r.Local = b
	case "offload":
		r.Offload = b
	default:
		if r.Extra == nil {
			r.Extra = make(map[string]ExecutionBackend)
		}
		r.Extra[k] = b
	}
}

// SubmitOrRun dispatches req to Local, Offload, or a registered Extra backend based on req.Backend.
// For "default" routing it auto-offloads heavy lock classes and commands matching the configured
// auto-offload patterns, recording the executed backend and routing reason on the outcome.
func (r *ExecutionRouter) SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error) {
	backendName := strings.TrimSpace(req.Backend)
	r.mu.RLock()
	local := r.Local
	offload := r.Offload
	patterns := r.AutoOffloadPatterns
	var custom ExecutionBackend
	if backendName != "" && backendName != "default" && backendName != "local" && backendName != "offload" {
		custom = r.Extra[backendName]
	}
	r.mu.RUnlock()
	if patterns == nil {
		patterns = config.DefaultAutoOffloadPatterns()
	}

	switch backendName {
	case "offload":
		if offload == nil {
			return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "offload backend not configured"}, nil
		}
		out, err := offload.SubmitOrRun(ctx, req)
		if req.NoWake && local != nil && err == nil && out.Status == ExecStatusInfraError && out.InfraReason == InfraReasonHostOfflineNoWake {
			fb, ferr := local.SubmitOrRun(ctx, req)
			if fb.ExecutedBackend == "" {
				fb.ExecutedBackend = "local"
			}
			if fb.RoutingReason == "" {
				fb.RoutingReason = "offload_no_wake_fallback"
			}
			return fb, ferr
		}
		if out.ExecutedBackend == "" {
			out.ExecutedBackend = "offload"
		}
		if out.RoutingReason == "" {
			out.RoutingReason = "explicit_offload"
		}
		return out, err
	case "local":
		if local == nil {
			return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "local backend not configured"}, nil
		}
		out, err := local.SubmitOrRun(ctx, req)
		if out.ExecutedBackend == "" {
			out.ExecutedBackend = "local"
		}
		if out.RoutingReason == "" {
			out.RoutingReason = "explicit_local"
		}
		return out, err
	case "", "default":
		effectiveCmd := strings.TrimSpace(req.Cmd)
		if effectiveCmd == "" && len(req.Argv) > 0 {
			effectiveCmd = strings.Join(req.Argv, " ")
		}
		isHeavy := strings.EqualFold(strings.TrimSpace(req.LockClass), "heavy")
		matchedPattern := config.MatchAutoOffloadCommand(effectiveCmd, patterns)
		if offload != nil && (isHeavy || matchedPattern) {
			reason := "auto_offload_pattern"
			if isHeavy {
				reason = "lock_class=heavy"
			}
			out, err := offload.SubmitOrRun(ctx, req)
			if req.NoWake && local != nil && err == nil && out.Status == ExecStatusInfraError && out.InfraReason == InfraReasonHostOfflineNoWake {
				fb, ferr := local.SubmitOrRun(ctx, req)
				fb.ExecutedBackend = "local"
				fb.RoutingReason = "offload_no_wake_fallback"
				return fb, ferr
			}
			if out.ExecutedBackend == "" {
				out.ExecutedBackend = "offload"
			}
			if out.RoutingReason == "" {
				out.RoutingReason = reason
			}
			return out, err
		}
		if local != nil {
			out, err := local.SubmitOrRun(ctx, req)
			reason := "default_local"
			if offload == nil {
				reason = "offload_unconfigured"
			}
			if out.ExecutedBackend == "" {
				out.ExecutedBackend = "local"
			}
			if out.RoutingReason == "" {
				out.RoutingReason = reason
			}
			return out, err
		}
		if offload != nil {
			out, err := offload.SubmitOrRun(ctx, req)
			if out.ExecutedBackend == "" {
				out.ExecutedBackend = "offload"
			}
			if out.RoutingReason == "" {
				out.RoutingReason = "only_offload"
			}
			return out, err
		}
		return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: "no execution backend configured"}, nil
	default:
		if custom != nil {
			out, err := custom.SubmitOrRun(ctx, req)
			if out.ExecutedBackend == "" {
				out.ExecutedBackend = backendName
			}
			if out.RoutingReason == "" {
				out.RoutingReason = "explicit_custom"
			}
			return out, err
		}
		return ExecOutcome{JobID: req.JobID, Status: ExecStatusInfraError, InfraReason: fmt.Sprintf("backend %q not configured", req.Backend)}, nil
	}
}

func dedupeBackends(in []ExecutionBackend) []ExecutionBackend {
	out := make([]ExecutionBackend, 0, len(in))
	seen := make(map[any]struct{}, len(in))
	for _, b := range in {
		if b == nil {
			continue
		}
		if reflect.TypeOf(b).Comparable() {
			if _, ok := seen[b]; ok {
				continue
			}
			seen[b] = struct{}{}
		}
		out = append(out, b)
	}
	return out
}

// StopSession stops active/queued jobs across unique Local, Offload, and registered Extra backends.
func (r *ExecutionRouter) StopSession(ctx context.Context, sessionID string) error {
	r.mu.RLock()
	candidates := make([]ExecutionBackend, 0, 2+len(r.Extra))
	if r.Local != nil {
		candidates = append(candidates, r.Local)
	}
	if r.Offload != nil {
		candidates = append(candidates, r.Offload)
	}
	for _, b := range r.Extra {
		if b != nil {
			candidates = append(candidates, b)
		}
	}
	r.mu.RUnlock()

	var errs []error
	for _, b := range dedupeBackends(candidates) {
		if err := b.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// StopAll forwards StopAll(ctx) to unique Local, Offload, and Extra backends that implement it.
func (r *ExecutionRouter) StopAll(ctx context.Context) error {
	if r == nil {
		return nil
	}
	type stopAllBackend interface {
		StopAll(context.Context) error
	}
	r.mu.RLock()
	candidates := make([]ExecutionBackend, 0, 2+len(r.Extra))
	if r.Local != nil {
		candidates = append(candidates, r.Local)
	}
	if r.Offload != nil {
		candidates = append(candidates, r.Offload)
	}
	for _, b := range r.Extra {
		if b != nil {
			candidates = append(candidates, b)
		}
	}
	r.mu.RUnlock()

	var errs []error
	for _, b := range dedupeBackends(candidates) {
		if sa, ok := b.(stopAllBackend); ok {
			if err := sa.StopAll(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Shutdown forwards Shutdown(ctx) to unique Local, Offload, and Extra backends that implement it.
func (r *ExecutionRouter) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	type shutdownBackend interface {
		Shutdown(context.Context) error
	}
	r.mu.RLock()
	candidates := make([]ExecutionBackend, 0, 2+len(r.Extra))
	if r.Local != nil {
		candidates = append(candidates, r.Local)
	}
	if r.Offload != nil {
		candidates = append(candidates, r.Offload)
	}
	for _, b := range r.Extra {
		if b != nil {
			candidates = append(candidates, b)
		}
	}
	r.mu.RUnlock()

	var errs []error
	for _, b := range dedupeBackends(candidates) {
		if sb, ok := b.(shutdownBackend); ok {
			if err := sb.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// SetConcurrencyLimits forwards live light and heavy concurrency limit updates
// to unique Local and Extra backends that implement SetConcurrencyLimits(int, int).
func (r *ExecutionRouter) SetConcurrencyLimits(light, heavy int) {
	if r == nil {
		return
	}
	type concurrencyLimiter interface {
		SetConcurrencyLimits(int, int)
	}
	r.mu.RLock()
	candidates := make([]ExecutionBackend, 0, 1+len(r.Extra))
	if r.Local != nil {
		candidates = append(candidates, r.Local)
	}
	for _, b := range r.Extra {
		if b != nil {
			candidates = append(candidates, b)
		}
	}
	r.mu.RUnlock()

	for _, b := range dedupeBackends(candidates) {
		if cl, ok := b.(concurrencyLimiter); ok {
			cl.SetConcurrencyLimits(light, heavy)
		}
	}
}

// UnwrapBackends exposes unique non-nil Local, Offload, and Extra backends (Extra sorted by
// name) so daemon wiring (server.New) can reach the executors behind the router.
func (r *ExecutionRouter) UnwrapBackends() []ExecutionBackend {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	candidates := make([]ExecutionBackend, 0, 2+len(r.Extra))
	if r.Local != nil {
		candidates = append(candidates, r.Local)
	}
	if r.Offload != nil {
		candidates = append(candidates, r.Offload)
	}
	names := make([]string, 0, len(r.Extra))
	for name, b := range r.Extra {
		if b != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		candidates = append(candidates, r.Extra[name])
	}
	r.mu.RUnlock()
	return dedupeBackends(candidates)
}

// HasActiveSessionExec reports whether any unique child backend (Local, Offload, or Extra)
// currently tracks an active execution for sessionID / leaseID.
func (r *ExecutionRouter) HasActiveSessionExec(sessionID, leaseID string) bool {
	if r == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	leaseID = strings.TrimSpace(leaseID)
	if sessionID == "" && leaseID == "" {
		return false
	}
	type activeSessionExecChecker interface {
		HasActiveSessionExec(string, string) bool
	}
	for _, b := range r.UnwrapBackends() {
		if checker, ok := b.(activeSessionExecChecker); ok && checker.HasActiveSessionExec(sessionID, leaseID) {
			return true
		}
	}
	return false
}

// SetOnWaitingExecCleared forwards the detached-exec waiting_exec clearing hook to unique child
// backends that accept it, so a routed executor announces queue drains like an unwrapped one.
func (r *ExecutionRouter) SetOnWaitingExecCleared(fn func(sessionID, leaseID string)) {
	if r == nil {
		return
	}
	type waitingExecHook interface {
		SetOnWaitingExecCleared(func(string, string))
	}
	for _, b := range r.UnwrapBackends() {
		if hook, ok := b.(waitingExecHook); ok {
			hook.SetOnWaitingExecCleared(fn)
		}
	}
}

// SetIsTurnActive forwards the active-turn predicate to unique child backends that accept it, so
// detached exec completions re-park a still-running session in 'running' instead of 'idle'.
func (r *ExecutionRouter) SetIsTurnActive(fn func(sessionID string) bool) {
	if r == nil {
		return
	}
	type turnActiveHook interface {
		SetIsTurnActive(func(string) bool)
	}
	for _, b := range r.UnwrapBackends() {
		if hook, ok := b.(turnActiveHook); ok {
			hook.SetIsTurnActive(fn)
		}
	}
}

// SetOnSessionAttentionChanged forwards the attention_state observer to unique child backends
// that accept it so routed executors publish the same layer-1 notifications.
func (r *ExecutionRouter) SetOnSessionAttentionChanged(fn func(sessionID, attentionState string)) {
	if r == nil {
		return
	}
	type attentionHook interface {
		SetOnSessionAttentionChanged(func(string, string))
	}
	for _, b := range r.UnwrapBackends() {
		if hook, ok := b.(attentionHook); ok {
			hook.SetOnSessionAttentionChanged(fn)
		}
	}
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
	return runShellProcessWithEnv(ctx, jobID, dir, argv, nil, clock, activityTimeout, execTimeout, sigtermGrace, onStarted, onOutput, onActivityRearmed, isOffload)
}

func runShellProcessWithEnv(
	ctx context.Context,
	jobID, dir string,
	argv []string,
	extraEnv map[string]string,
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
	if len(extraEnv) > 0 {
		baseEnv := os.Environ()
		env := make([]string, 0, len(baseEnv)+len(extraEnv))
		for _, kv := range baseEnv {
			if eq := strings.IndexByte(kv, '='); eq > 0 {
				if _, override := extraEnv[kv[:eq]]; override {
					continue
				}
			}
			env = append(env, kv)
		}
		keys := make([]string, 0, len(extraEnv))
		for k := range extraEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+extraEnv[k])
		}
		cmd.Env = env
	}
	cmd.SysProcAttr = procutil.NewSysProcAttr()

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

	stdoutBuf := procutil.NewCappedBuffer(maxCapturedOutputBytes)
	stderrBuf := procutil.NewCappedBuffer(maxCapturedOutputBytes)
	var lastAct atomic.Int64
	lastAct.Store(clock.Now().UnixNano())

	var pipeWG sync.WaitGroup
	drain := func(r io.Reader, dst *procutil.CappedBuffer) {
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
	go drain(stdoutPipe, stdoutBuf)
	go drain(stderrPipe, stderrBuf)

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

	if sigtermGrace <= 0 {
		sigtermGrace = DefaultExecCancelGrace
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
			waitErr = procutil.KillProcessGroup(pid, clock.After, sigtermGrace, sigtermGrace, 2*time.Second, waitDone)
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
			waitErr = procutil.KillProcessGroup(pid, clock.After, sigtermGrace, sigtermGrace, 2*time.Second, waitDone)
			break waitLoop
		case <-ctx.Done():
			canceled = true
			waitErr = procutil.KillProcessGroup(pid, clock.After, sigtermGrace, sigtermGrace, 2*time.Second, waitDone)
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
		out.Status = ExecStatusInfraError
		out.InfraError = true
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
