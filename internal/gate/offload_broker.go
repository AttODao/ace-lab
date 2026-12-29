package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/oklog/ulid/v2"
)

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
	argv := make([]string, 0, len(baseArgv)+4+len(req.Argv))
	argv = append(argv, baseArgv...)
	if len(req.Argv) > 0 {
		argv = append(argv, "--")
		argv = append(argv, req.Argv...)
	} else {
		argv = append(argv, "--", "sh", "-lc", req.Cmd)
	}

	out := runShellProcessWithEnv(
		jobCtx,
		jobID,
		req.WorktreePath,
		argv,
		req.Env,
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
