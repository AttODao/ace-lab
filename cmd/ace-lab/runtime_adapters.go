package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/server"
)

type executionStack struct {
	broker     *policy.Broker
	quotaGuard quota.Guard
	execRouter *backendRouter
	mcpSrv     *mcp.Server
	acpMgr     *acp.WorkerManager
}

func buildExecutionStack(bundle config.Bundle, configDir string, store *db.Store, blobStore *blobs.Store, bus *notify.EventBus) (*executionStack, error) {
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(configDir))
	qg := quota.NewGuardFromConfig(bundle.Daemon.Quota, bundle.Engines, config.RealClock{})

	var localOpts []gate.LocalOption
	if store != nil {
		localOpts = append(localOpts, gate.WithLocalStore(store))
	}
	if bus != nil {
		localOpts = append(localOpts, gate.WithLocalEventBus(bus))
	}
	execRouter := newBackendRouter(map[string]gate.ExecutionBackend{
		"local":   gate.NewLocalExecutor(bundle.Daemon.Execution, localOpts...),
		"offload": gate.NewHttpOffloadBroker(bundle.Daemon.Execution),
	})

	mcpOpts := []mcp.Option{
		mcp.WithExecSubmitter(&mcpExecAdapter{backend: execRouter, store: store}),
		mcp.WithKnowledgeOptions(knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil)),
	}
	if bus != nil {
		mcpOpts = append(mcpOpts, mcp.WithEventPublisher(&mcpEventAdapter{bus: bus}))
	}
	mcpSrv := mcp.NewServer(store, blobStore, broker, mcpOpts...)

	var mws []acp.Middleware
	for _, spec := range bundle.Daemon.Middleware {
		mw, merr := acp.NewMiddlewareFromSpec(spec)
		if merr != nil {
			return nil, merr
		}
		mws = append(mws, mw)
	}
	acpOpts := []acp.ManagerOption{
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithQuotaGuard(qg),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithMiddlewareChain(acp.NewMiddlewareChain(mws...)),
		acp.WithManagerLimits(
			bundle.Daemon.MaxWarmWorkers,
			time.Duration(bundle.Daemon.IdleTTLSec)*time.Second,
			time.Duration(bundle.Daemon.Execution.ActivityTimeoutS)*time.Second,
			0, 0,
		),
	}
	if bus != nil {
		acpOpts = append(acpOpts, acp.WithEventBus(bus))
	}
	acpMgr := acp.NewWorkerManager(acpOpts...)

	return &executionStack{
		broker:     broker,
		quotaGuard: qg,
		execRouter: execRouter,
		mcpSrv:     mcpSrv,
		acpMgr:     acpMgr,
	}, nil
}

func safeScratchSegment(sessionID string) string {
	var b strings.Builder
	b.Grow(len(sessionID))
	for i := 0; i < len(sessionID); i++ {
		c := sessionID[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "flow-node"
	}
	return out
}

func buildNotificationSinks(cfg config.NotificationsConfig) ([]notify.NotificationSink, error) {
	return notify.NewSinkRegistry().Build(cfg, notify.SinkBuildDeps{
		Clock: config.RealClock{},
	})
}

type backendRouter struct {
	backends map[string]gate.ExecutionBackend
}

func newBackendRouter(backends map[string]gate.ExecutionBackend) *backendRouter {
	copied := make(map[string]gate.ExecutionBackend, len(backends))
	for k, v := range backends {
		if v != nil {
			copied[k] = v
		}
	}
	return &backendRouter{backends: copied}
}

func (r *backendRouter) orderedBackendNames() []string {
	names := make([]string, 0, len(r.backends))
	for k := range r.backends {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (r *backendRouter) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	if b, ok := r.backends[req.Backend]; ok && b != nil {
		return b.SubmitOrRun(ctx, req)
	}
	if b, ok := r.backends["local"]; ok && b != nil {
		return b.SubmitOrRun(ctx, req)
	}
	return gate.ExecOutcome{}, errors.New("backendRouter: no local execution backend registered")
}

func (r *backendRouter) StopSession(ctx context.Context, sessionID string) error {
	var errs []error
	for _, name := range r.orderedBackendNames() {
		if err := r.backends[name].StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *backendRouter) StopAll(ctx context.Context) error {
	var errs []error
	for _, name := range r.orderedBackendNames() {
		if stopper, ok := r.backends[name].(interface{ StopAll(context.Context) error }); ok {
			if err := stopper.StopAll(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (r *backendRouter) Shutdown(ctx context.Context) error {
	return r.StopAll(ctx)
}

type lazyRewindController struct {
	srv atomic.Pointer[server.Server]
}

func (c *lazyRewindController) KillWorker(ctx context.Context, sessionID string) error {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindWorkerController().KillWorker(ctx, sessionID)
	}
	return nil
}

func (c *lazyRewindController) ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindWorkerController().ReplaySession(ctx, sessionID, uptoTurn)
	}
	return nil
}

func (c *lazyRewindController) RunStage2Handoff(ctx context.Context, sessionID string) (string, string, error) {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindHandoffRunner().RunStage2Handoff(ctx, sessionID)
	}
	return "", "", errors.New("server not initialized for handoff")
}

type daemonFlowAgentRunner struct {
	inner   *flow.ACPAgentNodeRunner
	store   *db.Store
	mcpSrv  *mcp.Server
	bundle  config.Bundle
	ipcSock string
	aceBin  string

	mu     sync.Mutex
	tokens map[string]string
}

func newDaemonFlowAgentRunner(store *db.Store, mgr *acp.WorkerManager, mcpSrv *mcp.Server, bundle config.Bundle, ipcSock, aceBin string) *daemonFlowAgentRunner {
	r := &daemonFlowAgentRunner{
		store:   store,
		mcpSrv:  mcpSrv,
		bundle:  bundle,
		ipcSock: ipcSock,
		aceBin:  aceBin,
		tokens:  make(map[string]string),
	}
	r.inner = &flow.ACPAgentNodeRunner{
		Manager: mgr,
		Build:   r.buildSessionConfig,
	}
	return r
}

func (d *daemonFlowAgentRunner) buildSessionConfig(req flow.AgentNodeRequest) acp.SessionConfig {
	binding := d.bundle.Routing.Roles[config.RoleImplementer]
	engSpec := d.bundle.Engines.Engines[binding.Engine]
	prof := d.bundle.Profiles[binding.BehaviorProfile]
	var projPtr *string
	if strings.TrimSpace(req.ProjectID) != "" {
		pid := strings.TrimSpace(req.ProjectID)
		projPtr = &pid
	}
	d.mu.Lock()
	tok := d.tokens[req.SessionID]
	d.mu.Unlock()
	pctx := policy.SessionContext{
		SessionID:               req.SessionID,
		PrimaryProjectID:        projPtr,
		WorktreePath:            req.WorktreePath,
		Mode:                    "act",
		EditStrategyMode:        prof.EditStrategy.Mode,
		BlockShellFileMutation:  prof.EditStrategy.BlockShellFileMutation,
		ConsecutiveGateFailures: req.Strikes,
	}
	return acp.SessionConfig{
		SessionID:     req.SessionID,
		EngineID:      binding.Engine,
		EngineSpec:    engSpec,
		ModelID:       binding.Model,
		RoleID:        config.RoleImplementer,
		Profile:       prof,
		WorktreePath:  req.WorktreePath,
		StaticPrefix:  prof.PromptOverlay.StaticPrefixAddendum,
		ACECommand:    d.aceBin,
		HookBinary:    d.aceBin,
		IPCSock:       d.ipcSock,
		IPCToken:      tok,
		RuntimeDir:    d.bundle.Daemon.RuntimeDir,
		Mode:          "act",
		PolicyContext: pctx,
	}
}

func (d *daemonFlowAgentRunner) RunAgentNode(ctx context.Context, req flow.AgentNodeRequest) (res flow.AgentNodeResult, retErr error) {
	binding, ok := d.bundle.Routing.Roles[config.RoleImplementer]
	if !ok {
		return flow.AgentNodeResult{}, errors.New("daemon: missing implementer role binding for flow agent node")
	}
	prof := d.bundle.Profiles[binding.BehaviorProfile]
	worktree := strings.TrimSpace(req.WorktreePath)
	if worktree == "" {
		dataDir := strings.TrimSpace(d.bundle.Daemon.DataDir)
		if dataDir == "" {
			dataDir = defaultDataDir()
		}
		scratchRoot := filepath.Clean(filepath.Join(dataDir, "scratch"))
		worktree = filepath.Clean(filepath.Join(scratchRoot, safeScratchSegment(req.SessionID)))
		if !strings.HasPrefix(worktree, scratchRoot+string(filepath.Separator)) {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: invalid flow scratch path for session %q", req.SessionID)
		}
		if merr := os.MkdirAll(worktree, 0o700); merr != nil {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: mkdir flow scratch %s: %w", worktree, merr)
		}
		req.WorktreePath = worktree
	}
	var projPtr *string
	if strings.TrimSpace(req.ProjectID) != "" {
		pid := strings.TrimSpace(req.ProjectID)
		projPtr = &pid
	}
	turnSeq := req.Attempt + 1
	if d.store != nil {
		var runIDPtr, nodeIDPtr *string
		if rid := strings.TrimSpace(req.RunID); rid != "" {
			runIDPtr = &rid
		}
		if nid := strings.TrimSpace(req.NodeID); nid != "" {
			nodeIDPtr = &nid
		}
		title := req.SessionID
		if runIDPtr != nil || nodeIDPtr != nil {
			title = "flow:" + req.RunID + ":" + req.NodeID
		}
		if _, ierr := d.store.Writer().ExecContext(ctx, `
			INSERT OR IGNORE INTO sessions(
				id, primary_project_id, linked_project_ids, active_flow_run_id, flow_node_id,
				title, source, task_kind, mode, unattended_mode,
				worktree_path, role_id, engine_id, model_id, behavior_profile_id,
				attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
			) VALUES (?, ?, '[]', ?, ?, ?, 'flow', 'general', 'act', 0, ?, ?, ?, ?, ?, 'running', ?, 0, 0, ?);`,
			req.SessionID, projPtr, runIDPtr, nodeIDPtr,
			title, worktree, string(config.RoleImplementer), binding.Engine, binding.Model, binding.BehaviorProfile,
			turnSeq, time.Now().Unix(),
		); ierr != nil {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: ensure flow session %s: %w", req.SessionID, ierr)
		}
		defer func() {
			uCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, uerr := d.store.Writer().ExecContext(uCtx,
				`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running';`,
				time.Now().Unix(), req.SessionID,
			); uerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("daemon: finalize flow session %s: %w", req.SessionID, uerr))
			}
		}()
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		return flow.AgentNodeResult{}, err
	}
	if d.mcpSrv != nil {
		if rerr := d.mcpSrv.RegisterSession(req.SessionID, tok, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:               req.SessionID,
				PrimaryProjectID:        projPtr,
				WorktreePath:            worktree,
				Mode:                    "act",
				EditStrategyMode:        prof.EditStrategy.Mode,
				BlockShellFileMutation:  prof.EditStrategy.BlockShellFileMutation,
				ConsecutiveGateFailures: req.Strikes,
			},
			Profile: prof,
			TurnSeq: turnSeq,
		}); rerr != nil {
			return flow.AgentNodeResult{}, rerr
		}
		defer d.mcpSrv.UnregisterSession(req.SessionID)
	}
	d.mu.Lock()
	d.tokens[req.SessionID] = tok
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.tokens, req.SessionID)
		d.mu.Unlock()
	}()
	return d.inner.RunAgentNode(ctx, req)
}

func (d *daemonFlowAgentRunner) SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error) {
	return d.inner.SteerAgentNode(ctx, sessionID, text)
}

func (d *daemonFlowAgentRunner) StopAgentNode(ctx context.Context, sessionID string) error {
	if d.mcpSrv != nil {
		d.mcpSrv.UnregisterSession(sessionID)
	}
	return d.inner.StopAgentNode(ctx, sessionID)
}

func (d *daemonFlowAgentRunner) ActiveWorkerCount() int {
	return d.inner.ActiveWorkerCount()
}

type mcpExecAdapter struct {
	backend gate.ExecutionBackend
	store   *db.Store
}

func (a *mcpExecAdapter) SubmitOrRun(ctx context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	wt := strings.TrimSpace(req.WorktreePath)
	if wt == "" && a.store != nil && strings.TrimSpace(req.SessionID) != "" {
		var dbWT string
		if qerr := a.store.Reader().QueryRowContext(ctx, `SELECT worktree_path FROM sessions WHERE id = ?;`, req.SessionID).Scan(&dbWT); qerr == nil {
			wt = dbWT
		}
	}
	out, err := a.backend.SubmitOrRun(ctx, gate.ExecRequest{
		SessionID:    req.SessionID,
		WorktreePath: wt,
		Cmd:          req.Cmd,
		Backend:      req.Backend,
		LockClass:    req.LockClass,
		Kind:         "offload",
	})
	var parts []string
	if out.Output != "" {
		parts = append(parts, out.Output)
	}
	if out.Stderr != "" {
		parts = append(parts, out.Stderr)
	}
	if out.Status == gate.ExecStatusInfraError && strings.TrimSpace(out.InfraReason) != "" {
		parts = append(parts, out.InfraReason)
	}
	combined := strings.Join(parts, "\n")
	if out.Output != "" && out.Stderr != "" && strings.HasSuffix(out.Output, "\n") {
		combined = out.Output + out.Stderr
		if out.Status == gate.ExecStatusInfraError && strings.TrimSpace(out.InfraReason) != "" {
			combined += "\n" + out.InfraReason
		}
	}
	var retErr error
	if out.Status == "" {
		retErr = err
	}
	return mcp.ExecResult{
		Status:   string(out.Status),
		ExitCode: out.ExitCode,
		Output:   combined,
		JobID:    out.JobID,
	}, retErr
}

type mcpEventAdapter struct {
	bus *notify.EventBus
}

func (a *mcpEventAdapter) Publish(ev mcp.EventNotification) {
	if a.bus == nil {
		return
	}
	a.bus.Publish(notify.Event{
		Seq:       ev.Seq,
		SessionID: ev.SessionID,
		TurnSeq:   ev.TurnSeq,
		Kind:      ev.Kind,
		Summary:   ev.Summary,
		Payload:   ev.Payload,
		CreatedAt: time.Now().Unix(),
	})
}
