package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/oklog/ulid/v2"
)

// ErrDirtyWorktreeOffloadRejected is returned when execution.dirty_worktree_policy is
// "reject" and the offload request targets a git worktree with uncommitted changes.
var ErrDirtyWorktreeOffloadRejected = errors.New("gate: dirty worktree rejected for remote offload")

// dirtyWorktreeProbeTimeout bounds the read-only `git status --porcelain` probe used by the
// dirty-worktree offload safety contract.
const dirtyWorktreeProbeTimeout = 10 * time.Second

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
	// localFallback serves dirty-worktree_policy = "fallback_local" requests without ever
	// contacting the broker. It is built lazily from cfg when no explicit fallback is wired.
	localFallback ExecutionBackend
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

// WithOffloadLocalFallback injects the local executor used when
// execution.dirty_worktree_policy is "fallback_local" and the request targets a dirty git
// worktree. A nil fallback lazily constructs a NewLocalExecutor from the broker config.
func WithOffloadLocalFallback(local ExecutionBackend) OffloadOption {
	return func(b *HttpOffloadBroker) { b.localFallback = local }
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
	if cfg.ActivityTimeoutS < 0 {
		cfg.ActivityTimeoutS = 0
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

// Configured reports whether the broker has a non-empty offload_broker_url.
func (b *HttpOffloadBroker) Configured() bool {
	return b != nil && strings.TrimSpace(b.cfg.OffloadBrokerURL) != ""
}

// HasActiveSessionExec reports whether an active offload job (or local fallback job)
// is currently tracked for sessionID / leaseID. When leaseID is provided and does not match
// an active entry owned by sessionID, it falls back to scanning active jobs for sessionID
// so a stale execution_lease_id or same-second lease rotation never falsely reports inactive
// while another job for the same session is running.
func (b *HttpOffloadBroker) HasActiveSessionExec(sessionID, leaseID string) bool {
	if b == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	leaseID = strings.TrimSpace(leaseID)
	if sessionID == "" && leaseID == "" {
		return false
	}
	b.mu.Lock()
	if leaseID != "" {
		if tj, ok := b.jobs[leaseID]; ok && tj != nil && (sessionID == "" || tj.sessionID == sessionID) {
			b.mu.Unlock()
			return true
		}
	}
	if sessionID != "" {
		for _, tj := range b.jobs {
			if tj != nil && tj.sessionID == sessionID {
				b.mu.Unlock()
				return true
			}
		}
	}
	fallback := b.localFallback
	b.mu.Unlock()

	if fallback != nil {
		type activeSessionExecChecker interface {
			HasActiveSessionExec(string, string) bool
		}
		if checker, ok := fallback.(activeSessionExecChecker); ok {
			return checker.HasActiveSessionExec(sessionID, leaseID)
		}
	}
	return false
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
//
// Before any broker HTTP call it enforces execution.dirty_worktree_policy: a dirty git
// worktree either falls back to the local executor or is rejected outright, in both cases
// with zero lease acquisitions.
func (b *HttpOffloadBroker) SubmitOrRun(ctx context.Context, req ExecRequest) (ExecOutcome, error) {
	if strings.TrimSpace(req.Cmd) == "" {
		err := errors.New("gate: empty offload command")
		return ExecOutcome{Status: ExecStatusFailed, Err: err}, err
	}
	if out, handled, derr := b.applyDirtyWorktreePolicy(ctx, req); handled {
		return out, derr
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
	argv := buildOffloadArgv(req, baseArgv)

	out := runShellProcessWithEnv(
		jobCtx,
		jobID,
		req.WorktreePath,
		argv,
		offloadWorkspaceEnv(req),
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

// alreadyWrappedWithOffloadCommand reports whether req already carries the configured offload
// command wrapper (for example req.Cmd = "offload run -- ..." or req.Argv = ["offload","run",...]),
// so SubmitOrRun executes it directly instead of double-wrapping it.
func alreadyWrappedWithOffloadCommand(req ExecRequest, baseArgv []string) bool {
	if len(baseArgv) == 0 {
		return false
	}
	if len(req.Argv) > 0 {
		return hasArgvPrefix(req.Argv, baseArgv)
	}
	return hasArgvPrefix(strings.Fields(req.Cmd), baseArgv)
}

func hasArgvPrefix(argv, prefix []string) bool {
	if len(argv) < len(prefix) {
		return false
	}
	for i := range prefix {
		if argv[i] != prefix[i] {
			return false
		}
	}
	return true
}

// buildOffloadArgv assembles the argv handed to runShellProcessWithEnv. Already-wrapped
// requests run verbatim; all others are wrapped as `<baseArgv> -- <argv|sh -lc cmd>`.
func buildOffloadArgv(req ExecRequest, baseArgv []string) []string {
	if alreadyWrappedWithOffloadCommand(req, baseArgv) {
		if len(req.Argv) > 0 {
			argv := make([]string, 0, len(req.Argv))
			return append(argv, req.Argv...)
		}
		return []string{"sh", "-lc", req.Cmd}
	}
	argv := make([]string, 0, len(baseArgv)+4+len(req.Argv))
	argv = append(argv, baseArgv...)
	if len(req.Argv) > 0 {
		argv = append(argv, "--")
		argv = append(argv, req.Argv...)
		return argv
	}
	return append(argv, "--", "sh", "-lc", req.Cmd)
}

// offloadWorkspaceEnv returns the environment handed to the remote offload command. It always
// carries explicit workspace metadata (ACE_WORKTREE_PATH, ACE_SESSION_ID) so the remote side
// never has to infer the workspace from the command line.
func offloadWorkspaceEnv(req ExecRequest) map[string]string {
	env := make(map[string]string, len(req.Env)+2)
	for k, v := range req.Env {
		env[k] = v
	}
	env["ACE_WORKTREE_PATH"] = strings.TrimSpace(req.WorktreePath)
	env["ACE_SESSION_ID"] = strings.TrimSpace(req.SessionID)
	return env
}

// applyDirtyWorktreePolicy enforces execution.dirty_worktree_policy for a request whose
// WorktreePath is a git worktree with uncommitted changes. handled=false means the caller
// must continue with the normal remote lease and offload execution path.
//
// A dirty worktree AND an inconclusive probe (broken .git, git failure, timeout) are both
// treated as "not safe to offload", so a remote lease is never consumed for a worktree whose
// state is unknown. Neither branch performs any broker HTTP call.
func (b *HttpOffloadBroker) applyDirtyWorktreePolicy(ctx context.Context, req ExecRequest) (ExecOutcome, bool, error) {
	switch b.cfg.EffectiveOffloadDirtyWorktreePolicy() {
	case config.OffloadDirtyWorktreePolicyFallbackLocal, config.OffloadDirtyWorktreePolicyReject:
	default:
		return ExecOutcome{}, false, nil
	}
	worktreePath := strings.TrimSpace(req.WorktreePath)
	if worktreePath == "" {
		return ExecOutcome{}, false, nil
	}
	dirty, known := isDirtyGitWorktree(ctx, worktreePath)
	if known && !dirty {
		return ExecOutcome{}, false, nil
	}
	if b.cfg.EffectiveOffloadDirtyWorktreePolicy() == config.OffloadDirtyWorktreePolicyFallbackLocal {
		out, err := b.localFallbackBackend().SubmitOrRun(ctx, req)
		if out.ExecutedBackend == "" {
			out.ExecutedBackend = "local"
		}
		if out.RoutingReason == "" {
			out.RoutingReason = "dirty_worktree_fallback_local"
		}
		return out, true, err
	}
	return ExecOutcome{
		JobID:       req.JobID,
		Status:      ExecStatusInfraError,
		InfraReason: ErrDirtyWorktreeOffloadRejected.Error(),
		InfraError:  true,
		ErrSummary:  ErrDirtyWorktreeOffloadRejected.Error() + ": " + worktreePath,
		Err:         ErrDirtyWorktreeOffloadRejected,
	}, true, ErrDirtyWorktreeOffloadRejected
}

// localFallbackBackend returns the injected local fallback executor, lazily constructing a
// NewLocalExecutor from the broker configuration when none was wired.
func (b *HttpOffloadBroker) localFallbackBackend() ExecutionBackend {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.localFallback == nil {
		b.localFallback = NewLocalExecutor(b.cfg)
	}
	return b.localFallback
}

// isDirtyGitWorktree reports whether worktreePath is a git worktree with uncommitted changes.
// known=false means the probe could not determine the state: a `.git` marker exists (so the
// directory is meant to be a git worktree) but `git status` failed or timed out. Callers fail
// closed on an unknown probe instead of silently offloading a worktree whose state is unknown.
// A directory with no `.git` marker in its ancestor chain is not a git worktree at all and is
// reported as clean-and-known.
func isDirtyGitWorktree(ctx context.Context, worktreePath string) (dirty bool, known bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !hasGitWorktreeMarker(worktreePath) {
		return false, true
	}
	gctx, cancel := context.WithTimeout(ctx, dirtyWorktreeProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", "status", "--porcelain")
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		return false, false
	}
	return strings.TrimSpace(string(out)) != "", true
}

// hasGitWorktreeMarker reports whether worktreePath or one of its ancestors carries a `.git`
// entry, which is a directory in a primary checkout and a file in a linked worktree.
func hasGitWorktreeMarker(worktreePath string) bool {
	dir := filepath.Clean(worktreePath)
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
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
		Wake:     !req.NoWake,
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
			return false, "", InfraReasonPausedByHuman, nil
		}
		if statusCode == http.StatusServiceUnavailable {
			upper := strings.ToUpper(bodyStr)
			if strings.Contains(upper, "DRAINING_HUMAN") {
				return false, "", InfraReasonDrainingHuman, nil
			}
			if strings.Contains(upper, "DRAINING_AUTO") {
				return false, "", InfraReasonDrainingAuto, nil
			}
			if strings.Contains(upper, "DRAINING_REBOOT") {
				return false, "", InfraReasonDrainingReboot, nil
			}
			if req.NoWake {
				return false, "", InfraReasonHostOfflineNoWake, nil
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
