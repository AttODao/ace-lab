package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/oklog/ulid/v2"
)

// AgentNodeRequest supplies execution context for an agent node.
type AgentNodeRequest struct {
	RunID            string
	NodeID           string
	ProjectID        string
	WorktreePath     string
	SessionID        string
	Prompt           string
	Attempt          int
	ErrorExcerpt     string
	Strikes          int
	EngineID         string
	ModelID          string
	Effort           string
	FallbackEngineID string
	FallbackModelID  string
	FallbackEffort   string
	// BeforeTurn, when non-nil, is invoked right after the flow worker session row is ready
	// and BEFORE MCP session registration / ACP turn execution starts (so mid-turn peer
	// mailbox calls observe the persisted flow_nodes.worker_session_id).
	BeforeTurn func(ctx context.Context, sessionID string) error
	// AfterTurn, when non-nil, is invoked by ACPAgentNodeRunner right after RunTurn
	// succeeds and BEFORE StopSession releases the ACP worker (for checkpoint capture).
	AfterTurn func(ctx context.Context, res AgentNodeResult) error
}

// AgentNodeResult captures the outcome of an agent node turn.
type AgentNodeResult struct {
	SessionID string
	Summary   string
	Failed    bool
	Error     string
}

// AgentNodeRunner executes, steers, and stops agent nodes while releasing ACP worker slots cleanly.
type AgentNodeRunner interface {
	RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error)
	SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error)
	StopAgentNode(ctx context.Context, sessionID string) error
	ActiveWorkerCount() int
}

type activeAgentSession struct {
	supportsMidTurnSteer bool
	engineKind           string
}

type acpWorkerManager interface {
	RegisterSession(cfg acp.SessionConfig) error
	RunTurn(ctx context.Context, req acp.TurnRequest) (acp.TurnResult, error)
	Steer(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error)
	StopSession(ctx context.Context, sessionID string) error
	ActiveWarmWorkers() int
}

type activeTurnChecker interface {
	ActiveTurnSnapshot(sessionID string) (*acp.TurnTrace, bool)
}

type promptQueueDeleter interface {
	DeleteQueuedPrompt(ctx context.Context, sessionID, queueID string) error
}

type sessionDeleter interface {
	DeleteSession(context.Context, string) error
}

// ACPAgentNodeRunner adapts acp.WorkerManager so every agent node captures checkpoints via
// AfterTurn, immediately releases its ACP worker slot via StopSession, and deletes finished
// flow sessions when the manager implements sessionDeleter.
type ACPAgentNodeRunner struct {
	Manager *acp.WorkerManager
	Build   func(req AgentNodeRequest) acp.SessionConfig

	acp acpWorkerManager // optional test override; defaults to Manager when nil

	mu             sync.Mutex
	activeSessions map[string]activeAgentSession
}

func (r *ACPAgentNodeRunner) workerManager() acpWorkerManager {
	if r.acp != nil {
		return r.acp
	}
	if r.Manager != nil {
		return r.Manager
	}
	return nil
}

func (r *ACPAgentNodeRunner) trackActiveSession(sessionID string, meta activeAgentSession) {
	r.mu.Lock()
	if r.activeSessions == nil {
		r.activeSessions = make(map[string]activeAgentSession)
	}
	r.activeSessions[sessionID] = meta
	r.mu.Unlock()
}

func (r *ACPAgentNodeRunner) untrackActiveSession(sessionID string) {
	r.mu.Lock()
	delete(r.activeSessions, sessionID)
	r.mu.Unlock()
}

func (r *ACPAgentNodeRunner) lookupActiveSession(sessionID string) (activeAgentSession, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, ok := r.activeSessions[sessionID]
	return meta, ok
}

// RunAgentNode executes one ACP turn, runs optional req.AfterTurn before teardown,
// releases the worker slot via StopSession, and deletes the finished session when
// the manager implements sessionDeleter (joining any teardown error).
func (r *ACPAgentNodeRunner) RunAgentNode(ctx context.Context, req AgentNodeRequest) (out AgentNodeResult, retErr error) {
	mgr := r.workerManager()
	if mgr == nil || r.Build == nil {
		return AgentNodeResult{}, errors.New("flow: ACPAgentNodeRunner requires Manager and Build")
	}
	scfg := r.Build(req)
	if scfg.SessionID == "" {
		scfg.SessionID = req.SessionID
	}
	if strings.TrimSpace(scfg.FlowRunID) == "" {
		scfg.FlowRunID = strings.TrimSpace(req.RunID)
	}
	if strings.TrimSpace(scfg.FlowNodeID) == "" {
		scfg.FlowNodeID = strings.TrimSpace(req.NodeID)
	}
	if req.BeforeTurn != nil {
		if berr := req.BeforeTurn(ctx, scfg.SessionID); berr != nil {
			return AgentNodeResult{SessionID: scfg.SessionID, Failed: true, Error: berr.Error()}, berr
		}
	}
	if err := mgr.RegisterSession(scfg); err != nil {
		return AgentNodeResult{}, err
	}
	r.trackActiveSession(scfg.SessionID, activeAgentSession{
		supportsMidTurnSteer: scfg.EngineSpec.SupportsMidTurnSteer,
		engineKind:           scfg.EngineSpec.Kind,
	})
	defer func() {
		r.untrackActiveSession(scfg.SessionID)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := mgr.StopSession(cleanupCtx, scfg.SessionID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			retErr = errors.Join(retErr, fmt.Errorf("flow: stop agent session %s: %w", scfg.SessionID, serr))
		}
		if d, ok := mgr.(sessionDeleter); ok {
			if derr := d.DeleteSession(cleanupCtx, scfg.SessionID); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: delete agent session %s: %w", scfg.SessionID, derr))
			}
		}
	}()
	remStrikes := 3 - req.Strikes
	if remStrikes < 0 {
		remStrikes = 0
	}
	reanchorVars := map[string]string{
		"worktree_path":     scfg.WorktreePath,
		"remaining_strikes": strconv.Itoa(remStrikes),
	}
	if strings.TrimSpace(req.ProjectID) != "" {
		reanchorVars["project_monograms"] = strings.TrimSpace(req.ProjectID)
	}
	turnReq := acp.TurnRequest{
		SessionID:    scfg.SessionID,
		TurnSeq:      req.Attempt + 1,
		UserPrompt:   req.Prompt,
		ReanchorVars: reanchorVars,
	}
	if req.Attempt > 0 || req.Strikes > 0 {
		turnReq.EffortOverride = acp.EscalateEffortLevel(scfg.Effort)
	}
	tr, err := mgr.RunTurn(ctx, turnReq)
	if err != nil {
		return AgentNodeResult{SessionID: scfg.SessionID, Failed: true, Error: err.Error()}, err
	}
	out = AgentNodeResult{SessionID: scfg.SessionID, Summary: tr.AssistantText}
	if req.AfterTurn != nil {
		if aerr := req.AfterTurn(ctx, out); aerr != nil {
			out.Failed = true
			out.Error = aerr.Error()
			return out, aerr
		}
	}
	return out, nil
}

// SteerAgentNode delivers mid-turn steering to an actively running agent node without
// falling back to prompt_queue; if the worker is not actively steerable it returns
// ErrNodeNotSteerable with zero rows left in prompt_queue.
func (r *ACPAgentNodeRunner) SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error) {
	mgr := r.workerManager()
	if mgr == nil {
		return acp.DeliveryResult{}, errors.New("flow: ACPAgentNodeRunner requires Manager")
	}
	if atc, ok := mgr.(activeTurnChecker); ok {
		if _, active := atc.ActiveTurnSnapshot(sessionID); !active {
			return acp.DeliveryResult{}, fmt.Errorf("%w: session %s has no active turn", ErrNodeNotSteerable, sessionID)
		}
	}
	if meta, tracked := r.lookupActiveSession(sessionID); tracked {
		isStdio := meta.engineKind == "" || meta.engineKind == acp.DefaultDriverKind
		if isStdio && !meta.supportsMidTurnSteer {
			return acp.DeliveryResult{}, fmt.Errorf("%w: session %s engine does not support mid-turn steer", ErrNodeNotSteerable, sessionID)
		}
	}
	deliv, err := mgr.Steer(ctx, sessionID, text)
	if err != nil {
		if errors.Is(err, acp.ErrSessionNotFound) {
			return acp.DeliveryResult{}, fmt.Errorf("%w: %w", ErrNodeNotSteerable, err)
		}
		if strings.Contains(err.Error(), "insert prompt_queue") {
			return acp.DeliveryResult{}, fmt.Errorf("%w: session %s is not actively steerable: %w", ErrNodeNotSteerable, sessionID, err)
		}
		if atc, ok := mgr.(activeTurnChecker); ok {
			if _, stillActive := atc.ActiveTurnSnapshot(sessionID); !stillActive {
				return acp.DeliveryResult{}, fmt.Errorf("%w: session %s turn ended before steer: %w", ErrNodeNotSteerable, sessionID, err)
			}
		}
		return acp.DeliveryResult{}, err
	}
	if deliv.Mode != "steer" {
		var cleanupErr error
		if deliv.Mode == "queue" && strings.TrimSpace(deliv.QueueID) != "" {
			if dq, ok := mgr.(promptQueueDeleter); ok {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				dqErr := dq.DeleteQueuedPrompt(cleanupCtx, sessionID, deliv.QueueID)
				cancel()
				if dqErr != nil {
					cleanupErr = fmt.Errorf("flow: remove fallback prompt_queue item %s for %s: %w", deliv.QueueID, sessionID, dqErr)
				}
			}
		}
		baseErr := fmt.Errorf("%w: session %s not actively steerable (mode=%s)", ErrNodeNotSteerable, sessionID, deliv.Mode)
		return acp.DeliveryResult{}, errors.Join(baseErr, cleanupErr)
	}
	return deliv, nil
}

// StopAgentNode stops an active agent session via acp.WorkerManager.StopSession.
func (r *ACPAgentNodeRunner) StopAgentNode(ctx context.Context, sessionID string) error {
	mgr := r.workerManager()
	if mgr == nil {
		return errors.New("flow: ACPAgentNodeRunner requires Manager")
	}
	return mgr.StopSession(ctx, sessionID)
}

// ActiveWorkerCount returns the number of warm ACP workers currently alive.
func (r *ACPAgentNodeRunner) ActiveWorkerCount() int {
	mgr := r.workerManager()
	if mgr == nil {
		return 0
	}
	return mgr.ActiveWarmWorkers()
}

type agentNodeExecutor struct {
	e *FlowEngine
}

func (a *agentNodeExecutor) Kind() string { return NodeKindAgent }

func (a *agentNodeExecutor) Execute(ctx context.Context, nctx NodeExecContext) NodeOutcome {
	e := a.e
	spec := nctx.Spec
	runID := nctx.RunID

	wtPath := ""
	if strings.TrimSpace(e.worktreesRoot) != "" {
		if spec.RepoPath != "" {
			proj := spec.ProjectID
			if proj == "" {
				proj = "default"
			}
			wt, werr := nctx.AllocateNodeWorktree(ctx, spec.RepoPath, proj)
			if werr != nil {
				return NodeOutcome{Status: "failed", ErrSummary: werr.Error(), Err: werr}
			}
			wtPath = wt
			if nctx.RecordWorktree != nil {
				if err := nctx.RecordWorktree(ctx, wtPath); err != nil {
					return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
				}
			}
			if wtPath != "" {
				if err := e.recordNodeGitBranch(context.Background(), runID, spec.ID, captureWorktreeBranch(ctx, wtPath)); err != nil {
					return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
				}
			}
		} else {
			wt, werr := e.allocateScratchWorktree(runID, spec.ID)
			if werr != nil {
				return NodeOutcome{Status: "failed", ErrSummary: werr.Error(), Err: werr}
			}
			wtPath = wt
			if nctx.RecordWorktree != nil {
				if err := nctx.RecordWorktree(ctx, wtPath); err != nil {
					return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
				}
			}
		}
	}
	if e.agents == nil {
		return NodeOutcome{Status: "done"}
	}

	var preSnap *ship.PreTurnSnapshot
	var projPtr *string
	if spec.ProjectID != "" {
		p := spec.ProjectID
		projPtr = &p
	}
	sessID := flowExecSessionID(runID, spec.ID)
	if e.checkpoints != nil && spec.RepoPath != "" && wtPath != "" {
		snap, serr := e.checkpoints.CapturePreTurn(ctx, ship.PreTurnRequest{
			SessionID:        sessID,
			PrimaryProjectID: projPtr,
			WorktreePath:     wtPath,
			TurnSeq:          1,
		})
		if serr != nil {
			return NodeOutcome{Status: "failed", ErrSummary: serr.Error(), Err: serr}
		}
		preSnap = &snap
	}

	persistWorkerSessionID := func(cbCtx context.Context, targetSID string) error {
		if strings.TrimSpace(targetSID) == "" {
			targetSID = sessID
		}
		exists, eerr := e.sessionExists(cbCtx, targetSID)
		if eerr != nil {
			return eerr
		}
		if exists {
			if _, uerr := e.store.Writer().ExecContext(cbCtx,
				`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
				targetSID, e.clock.Now().Unix(), spec.ID, runID,
			); uerr != nil {
				return fmt.Errorf("flow: persist worker_session_id: %w", uerr)
			}
		}
		return nil
	}

	var afterCalled bool
	captureNodeCP := func(cbCtx context.Context, res AgentNodeResult) error {
		afterCalled = true
		targetSID := res.SessionID
		if targetSID == "" {
			targetSID = sessID
		}
		exists, eerr := e.sessionExists(cbCtx, targetSID)
		if eerr != nil {
			return eerr
		}
		if exists {
			if _, uerr := e.store.Writer().ExecContext(context.Background(),
				`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
				targetSID, e.clock.Now().Unix(), spec.ID, runID,
			); uerr != nil {
				return fmt.Errorf("flow: persist worker_session_id: %w", uerr)
			}
			if e.checkpoints != nil && spec.RepoPath != "" && wtPath != "" {
				if _, cerr := e.checkpoints.CaptureCheckpoint(cbCtx, ship.CaptureCheckpointRequest{
					SessionID:        targetSID,
					PrimaryProjectID: projPtr,
					WorktreePath:     wtPath,
					TurnSeq:          1,
					UserPromptRaw:    spec.PromptSpec,
					PreSnapshot:      preSnap,
				}); cerr != nil {
					return cerr
				}
			}
		}
		return nil
	}

	engineID := strings.TrimSpace(spec.EngineID)
	modelID := strings.TrimSpace(spec.ModelID)
	effort := strings.TrimSpace(spec.Effort)
	fallbackEngineID := strings.TrimSpace(spec.FallbackEngineID)
	fallbackModelID := strings.TrimSpace(spec.FallbackModelID)
	fallbackEffort := strings.TrimSpace(spec.FallbackEffort)
	strikes := 0
	if e != nil && e.store != nil {
		nv, gerr := e.checkNodeExists(ctx, runID, spec.ID)
		if gerr != nil {
			if ctx.Err() != nil {
				return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: ctx.Err()}
			}
			if !errors.Is(gerr, ErrFlowRunNotFound) && !errors.Is(gerr, ErrFlowNodeNotFound) {
				return NodeOutcome{Status: "failed", ErrSummary: gerr.Error(), OutputExcerpt: gerr.Error(), Err: gerr}
			}
		} else {
			if nv.ConsecutiveGateFailures > 0 {
				strikes = nv.ConsecutiveGateFailures
			}
			engineID = firstNonEmpty(engineID, nv.EngineID)
			modelID = firstNonEmpty(modelID, nv.ModelID)
			effort = firstNonEmpty(effort, nv.Effort)
			fallbackEngineID = firstNonEmpty(fallbackEngineID, nv.FallbackEngineID)
			fallbackModelID = firstNonEmpty(fallbackModelID, nv.FallbackModelID)
			fallbackEffort = firstNonEmpty(fallbackEffort, nv.FallbackEffort)
		}
	}

	res, aerr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
		RunID:            runID,
		NodeID:           spec.ID,
		ProjectID:        spec.ProjectID,
		WorktreePath:     wtPath,
		SessionID:        sessID,
		Prompt:           spec.PromptSpec,
		Strikes:          strikes,
		EngineID:         engineID,
		ModelID:          modelID,
		Effort:           effort,
		FallbackEngineID: fallbackEngineID,
		FallbackModelID:  fallbackModelID,
		FallbackEffort:   fallbackEffort,
		BeforeTurn:       persistWorkerSessionID,
		AfterTurn:        captureNodeCP,
	})
	if aerr != nil || res.Failed {
		if ctx.Err() != nil {
			return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: ctx.Err()}
		}
		msg := res.Error
		if msg == "" && aerr != nil {
			msg = aerr.Error()
		}
		if aerr == nil {
			aerr = errors.New(msg)
		}
		return NodeOutcome{Status: "failed", ErrSummary: msg, OutputExcerpt: msg, AddStrike: true, Err: aerr}
	}
	if !afterCalled {
		if cerr := captureNodeCP(context.Background(), res); cerr != nil {
			return NodeOutcome{Status: "failed", ErrSummary: cerr.Error(), OutputExcerpt: cerr.Error(), Err: cerr}
		}
	}
	return NodeOutcome{Status: "done", OutputExcerpt: res.Summary}
}

func (a *agentNodeExecutor) Steer(ctx context.Context, runID string, nv NodeView, text string) (acp.DeliveryResult, error) {
	if nv.Status != "running" {
		return acp.DeliveryResult{}, fmt.Errorf("%w: node=%s kind=%s status=%s", ErrNodeNotSteerable, nv.ID, nv.Kind, nv.Status)
	}
	if a.e.agents == nil {
		return acp.DeliveryResult{}, errors.New("flow: no AgentNodeRunner configured")
	}
	sid := flowExecSessionID(runID, nv.ID)
	if nv.WorkerSessionID != nil && *nv.WorkerSessionID != "" {
		sid = *nv.WorkerSessionID
	}
	return a.e.agents.SteerAgentNode(ctx, sid, text)
}

func (a *agentNodeExecutor) Stop(ctx context.Context, runID string, nv NodeView) error {
	var errs []error
	if a.e.agents != nil {
		sid := flowExecSessionID(runID, nv.ID)
		if nv.WorkerSessionID != nil && *nv.WorkerSessionID != "" {
			sid = *nv.WorkerSessionID
		}
		if serr := a.e.agents.StopAgentNode(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			errs = append(errs, serr)
		}
	}
	if a.e.backend != nil {
		if serr := a.e.backend.StopSession(ctx, flowExecSessionID(runID, nv.ID)); serr != nil {
			errs = append(errs, serr)
		}
	}
	return errors.Join(errs...)
}

func isExecFailureAutoRepairable(spec NodeSpec, exitCode int, msg string) (bool, string) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec.LockClass)), "device:") {
		return false, "device-locked remote exec failure is not auto-repairable"
	}
	if exitCode == 126 || exitCode == 127 {
		return false, fmt.Sprintf("exit %d (command not found or not executable) is not auto-repairable", exitCode)
	}
	if exitCode < 0 || exitCode == 255 {
		return false, fmt.Sprintf("exit %d (signal, timeout, or remote transport failure) is not auto-repairable", exitCode)
	}
	low := strings.ToLower(msg)
	if exitCode == -1 || strings.Contains(low, "activity timeout") || strings.Contains(low, "exec timeout") {
		return false, "timeout/signal failure is not auto-repairable"
	}
	if strings.HasPrefix(low, "fail\t") {
		return true, ""
	}
	for _, codeMarker := range []string{
		"--- fail:",
		"\nfail\t",
		"panic:",
		"[build failed]",
		"syntax error",
	} {
		if strings.Contains(low, codeMarker) {
			return true, ""
		}
	}
	if strings.Contains(low, "cd:") && (strings.Contains(low, "no such file or directory") || strings.Contains(low, "can't cd to")) {
		return false, "missing working directory in exec script is not auto-repairable"
	}
	for _, opMarker := range []string{
		"nothing to commit, working tree clean",
		"nothing added to commit",
		"rebase-merge",
		"middle of another rebase",
		"you are currently rebasing",
		"permission denied (publickey)",
		"fatal: authentication failed",
		"fatal: could not read from remote repository",
		"! [rejected]",
		"non-fast-forward",
		"error: failed to push some refs",
		"not_found: branch",
		"not found on remote",
		"remote rejected",
		"offload: remote connection lost",
		"connection refused",
		"connection timed out",
		"connection reset by peer",
		"could not resolve hostname",
		"no route to host",
		"broken pipe",
		"context deadline exceeded",
		"error: patch failed:",
		"patch does not apply",
		"with conflicts",
		"cannot rebase:",
		"you have unstaged changes",
		"not a git repository",
		"already checked out at",
		"invalid reference:",
		"merge conflict",
		"error: no valid patches in input",
	} {
		if strings.Contains(low, opMarker) {
			return false, "operational/remote git failure is not auto-repairable"
		}
	}
	return true, ""
}

// isTransientExecInfraError reports whether an exec infra_error reason is a transient
// offload/network/timeout condition worth an immediate bounded retry. Human pauses, drain
// states, missing configuration and dirty worktrees are never transient.
func isTransientExecInfraError(reason string) bool {
	low := strings.ToLower(strings.TrimSpace(reason))
	if low == "" {
		return false
	}
	for _, marker := range []string{
		"paused_by_human",
		"draining_human",
		"draining_auto",
		"draining_reboot",
		"host_offline_no_wake",
		"not configured",
		"dirty worktree",
	} {
		if strings.Contains(low, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"activity timeout",
		"exec timeout",
		"offload exit 75",
		"offload exit 255",
		"connection refused",
		"connection reset",
		"i/o timeout",
		"temporary failure",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

type execNodeExecutor struct {
	e *FlowEngine
}

func (x *execNodeExecutor) Kind() string { return NodeKindExec }

func (x *execNodeExecutor) Execute(ctx context.Context, nctx NodeExecContext) NodeOutcome {
	e := x.e
	spec := nctx.Spec
	runID := nctx.RunID

	if e.backend == nil {
		err := errors.New("flow: no ExecutionBackend configured for exec node")
		return NodeOutcome{Status: "infra_error", ErrSummary: err.Error(), Err: err}
	}
	execWT := nctx.ResolveExecWorktree(ctx)
	if execWT == "" && strings.TrimSpace(e.worktreesRoot) != "" {
		wt, werr := e.allocateScratchWorktree(runID, spec.ID)
		if werr != nil {
			return NodeOutcome{Status: "failed", ErrSummary: werr.Error(), Err: werr}
		}
		execWT = wt
	}
	if execWT != "" {
		if nctx.RecordWorktree != nil {
			if err := nctx.RecordWorktree(ctx, execWT); err != nil {
				return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
			}
		}
		if err := e.recordNodeGitBranch(context.Background(), runID, spec.ID, captureWorktreeBranch(ctx, execWT)); err != nil {
			return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
		}
	}
	execSID := flowExecSessionID(runID, spec.ID)
	hadFailure := false
	var lastFailMsg string
	var lastStrikes int
	var lastRepairSID string
	infraAttempts := 0
	for {
		out, berr := e.backend.SubmitOrRun(ctx, gate.ExecRequest{
			JobID:        ulid.Make().String(),
			SessionID:    execSID,
			Cmd:          spec.PromptSpec,
			Argv:         spec.Argv,
			Env:          spec.Env,
			WorktreePath: execWT,
			Backend:      spec.Backend,
			LockClass:    spec.LockClass,
			Kind:         "flow",
			NoDetach:     true,
		})
		if berr != nil && out.Status == "" {
			return NodeOutcome{Status: "infra_error", ErrSummary: berr.Error(), OutputExcerpt: berr.Error(), Err: berr}
		}
		ec := out.ExitCode
		combined := strings.TrimSpace(out.Output + "\n" + out.Stderr)
		switch out.Status {
		case gate.ExecStatusPassed:
			if hadFailure {
				if terr := e.recordFlowRepairTelemetry(context.Background(), runID, spec, lastFailMsg, lastStrikes, lastRepairSID); terr != nil {
					return NodeOutcome{Status: "failed", ErrSummary: terr.Error(), ExitCode: &ec, OutputExcerpt: combined, Err: terr}
				}
				return NodeOutcome{Status: "superseded_done", ExitCode: &ec, OutputExcerpt: combined}
			}
			return NodeOutcome{Status: "done", ExitCode: &ec, OutputExcerpt: combined}
		case gate.ExecStatusInfraError:
			if isTransientExecInfraError(out.InfraReason) && infraAttempts < 2 && ctx.Err() == nil {
				// Transient offload/network/timeout condition: retry immediately without
				// sleeping so FakeClock tests never stall on a blocking timer.
				infraAttempts++
				continue
			}
			baseErr := fmt.Errorf("flow: exec node %s infra_error: %s", spec.ID, out.InfraReason)
			return NodeOutcome{Status: "infra_error", ErrSummary: out.InfraReason, ExitCode: &ec, OutputExcerpt: combined, Err: baseErr}
		case gate.ExecStatusCanceled:
			return NodeOutcome{Status: "canceled", ErrSummary: "canceled", ExitCode: &ec, OutputExcerpt: combined, Err: context.Canceled}
		case gate.ExecStatusDetachedQueued, gate.ExecStatusDetachedRunning:
			// Exec nodes request NoDetach, so a detached job means the backend ignored it.
			// Stop the detached session before returning infra_error and never fall through
			// to default ("exit 0") and spawn a concurrent repair agent in the same worktree.
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			stopErr := e.backend.StopSession(stopCtx, execSID)
			stopCancel()
			retErr := fmt.Errorf("flow: exec node %s detached unexpectedly (%s)", spec.ID, out.Status)
			if stopErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("flow: stop detached exec session %s: %w", execSID, stopErr))
			}
			return NodeOutcome{
				Status:        "infra_error",
				ErrSummary:    fmt.Sprintf("exec backend detached unexpectedly (%s)", out.Status),
				ExitCode:      &ec,
				OutputExcerpt: combined,
				Err:           retErr,
			}
		default:
			hadFailure = true
			msg := strings.TrimSpace(out.Stderr + "\n" + out.Output)
			if msg == "" {
				msg = fmt.Sprintf("exit %d", out.ExitCode)
			}
			strikes, rerr := e.recordNodeFailure(context.Background(), runID, spec.ID, "failed", msg, true)
			if rerr != nil {
				return NodeOutcome{Status: "failed", ErrSummary: msg, ExitCode: &ec, OutputExcerpt: combined, Err: rerr, AlreadyRecorded: true}
			}
			lastFailMsg = msg
			lastStrikes = strikes
			if repairable, skipReason := isExecFailureAutoRepairable(spec, ec, msg); !repairable {
				return NodeOutcome{
					Status:          "failed",
					ErrSummary:      msg,
					ExitCode:        &ec,
					OutputExcerpt:   combined,
					Err:             fmt.Errorf("flow: exec node %s failed (%s): %s", spec.ID, skipReason, msg),
					AlreadyRecorded: true,
				}
			}
			if !e.autoRepair || strikes >= 3 || e.agents == nil || ctx.Err() != nil {
				return NodeOutcome{
					Status:          "failed",
					ErrSummary:      msg,
					ExitCode:        &ec,
					OutputExcerpt:   combined,
					Err:             fmt.Errorf("flow: exec node %s failed: %s", spec.ID, msg),
					AlreadyRecorded: true,
				}
			}
			repairSID := flowExecSessionID(runID, spec.ID+"-repair")
			repairTurnSeq := max(strikes, 1)
			repairPrompt := fmt.Sprintf("Repair failed exec node %s (strike %d/3):\n%s", spec.ID, strikes, msg)
			var projPtr *string
			if spec.ProjectID != "" {
				p := spec.ProjectID
				projPtr = &p
			}
			var preSnap *ship.PreTurnSnapshot
			var afterCalled bool
			var captureRepairCP func(cbCtx context.Context, res AgentNodeResult) error
			if e.checkpoints != nil && execWT != "" {
				snap, serr := e.checkpoints.CapturePreTurn(ctx, ship.PreTurnRequest{
					SessionID:        repairSID,
					PrimaryProjectID: projPtr,
					WorktreePath:     execWT,
					TurnSeq:          repairTurnSeq,
				})
				if serr != nil {
					if ctx.Err() != nil {
						return NodeOutcome{Status: "canceled", ErrSummary: "canceled", ExitCode: &ec, OutputExcerpt: combined, Err: ctx.Err()}
					}
					if !errors.Is(serr, ship.ErrGitCommandFailed) {
						return NodeOutcome{Status: "failed", ErrSummary: serr.Error(), ExitCode: &ec, OutputExcerpt: combined, Err: serr, AlreadyRecorded: true}
					}
				} else {
					preSnap = &snap
				}
				captureRepairCP = func(cbCtx context.Context, res AgentNodeResult) error {
					afterCalled = true
					if e.store == nil {
						return nil
					}
					targetSID := strings.TrimSpace(res.SessionID)
					if targetSID == "" {
						targetSID = repairSID
					}
					exists, eerr := e.sessionExists(cbCtx, targetSID)
					if eerr != nil || !exists {
						return eerr
					}
					_, cerr := e.checkpoints.CaptureCheckpoint(cbCtx, ship.CaptureCheckpointRequest{
						SessionID:        targetSID,
						PrimaryProjectID: projPtr,
						WorktreePath:     execWT,
						TurnSeq:          repairTurnSeq,
						UserPromptRaw:    repairPrompt,
						PreSnapshot:      preSnap,
					})
					return cerr
				}
			}
			repairEngineID := strings.TrimSpace(spec.EngineID)
			repairModelID := strings.TrimSpace(spec.ModelID)
			repairEffort := strings.TrimSpace(spec.Effort)
			repairFallbackEngineID := strings.TrimSpace(spec.FallbackEngineID)
			repairFallbackModelID := strings.TrimSpace(spec.FallbackModelID)
			repairFallbackEffort := strings.TrimSpace(spec.FallbackEffort)
			if e != nil && e.store != nil {
				rv, gerr := e.GetRun(ctx, runID)
				if gerr != nil {
					if ctx.Err() != nil {
						return NodeOutcome{Status: "canceled", ErrSummary: "canceled", ExitCode: &ec, OutputExcerpt: combined, Err: ctx.Err()}
					}
					if !errors.Is(gerr, ErrFlowRunNotFound) {
						return NodeOutcome{
							Status:          "failed",
							ErrSummary:      gerr.Error(),
							ExitCode:        &ec,
							OutputExcerpt:   combined,
							Err:             fmt.Errorf("flow: exec node %s resolve repair routing: %w", spec.ID, gerr),
							AlreadyRecorded: true,
						}
					}
				} else {
					byID := make(map[string]NodeView, len(rv.Nodes))
					for _, nv := range rv.Nodes {
						byID[nv.ID] = nv
					}
					if curNV, ok := byID[spec.ID]; ok {
						repairEngineID = firstNonEmpty(repairEngineID, curNV.EngineID)
						repairModelID = firstNonEmpty(repairModelID, curNV.ModelID)
						repairEffort = firstNonEmpty(repairEffort, curNV.Effort)
						repairFallbackEngineID = firstNonEmpty(repairFallbackEngineID, curNV.FallbackEngineID)
						repairFallbackModelID = firstNonEmpty(repairFallbackModelID, curNV.FallbackModelID)
						repairFallbackEffort = firstNonEmpty(repairFallbackEffort, curNV.FallbackEffort)
					}
					if upAgent, ok := findUpstreamAgentNode(spec.ID, byID, rv.Edges); ok {
						e.mu.Lock()
						upMeta, hasUpMeta := e.nodeMeta[nodeMetaKey(runID, upAgent.ID)]
						e.mu.Unlock()
						repairEngineID = firstNonEmpty(repairEngineID, upAgent.EngineID)
						repairModelID = firstNonEmpty(repairModelID, upAgent.ModelID)
						repairEffort = firstNonEmpty(repairEffort, upAgent.Effort)
						repairFallbackEngineID = firstNonEmpty(repairFallbackEngineID, upAgent.FallbackEngineID)
						repairFallbackModelID = firstNonEmpty(repairFallbackModelID, upAgent.FallbackModelID)
						repairFallbackEffort = firstNonEmpty(repairFallbackEffort, upAgent.FallbackEffort)
						if hasUpMeta {
							repairEngineID = firstNonEmpty(repairEngineID, upMeta.EngineID)
							repairModelID = firstNonEmpty(repairModelID, upMeta.ModelID)
							repairEffort = firstNonEmpty(repairEffort, upMeta.Effort)
							repairFallbackEngineID = firstNonEmpty(repairFallbackEngineID, upMeta.FallbackEngineID)
							repairFallbackModelID = firstNonEmpty(repairFallbackModelID, upMeta.FallbackModelID)
							repairFallbackEffort = firstNonEmpty(repairFallbackEffort, upMeta.FallbackEffort)
						}
					}
				}
			}
			lastRepairSID = repairSID
			repRes, agentErr := e.agents.RunAgentNode(ctx, AgentNodeRequest{
				RunID:            runID,
				NodeID:           spec.ID + "-repair",
				ProjectID:        spec.ProjectID,
				WorktreePath:     execWT,
				SessionID:        repairSID,
				Prompt:           repairPrompt,
				Attempt:          strikes,
				ErrorExcerpt:     msg,
				Strikes:          strikes,
				EngineID:         repairEngineID,
				ModelID:          repairModelID,
				Effort:           repairEffort,
				FallbackEngineID: repairFallbackEngineID,
				FallbackModelID:  repairFallbackModelID,
				FallbackEffort:   repairFallbackEffort,
				AfterTurn:        captureRepairCP,
			})
			if strings.TrimSpace(repRes.SessionID) != "" {
				lastRepairSID = strings.TrimSpace(repRes.SessionID)
			}
			if ctx.Err() != nil {
				return NodeOutcome{Status: "canceled", ErrSummary: "canceled", ExitCode: &ec, OutputExcerpt: combined, Err: ctx.Err()}
			}
			if agentErr != nil || repRes.Failed {
				return NodeOutcome{
					Status:          "failed",
					ErrSummary:      msg,
					ExitCode:        &ec,
					OutputExcerpt:   combined,
					Err:             fmt.Errorf("flow: exec node %s failed (repair error): %s", spec.ID, msg),
					AlreadyRecorded: true,
				}
			}
			if captureRepairCP != nil && !afterCalled {
				if cerr := captureRepairCP(context.Background(), repRes); cerr != nil {
					return NodeOutcome{
						Status:          "failed",
						ErrSummary:      cerr.Error(),
						ExitCode:        &ec,
						OutputExcerpt:   combined,
						Err:             fmt.Errorf("flow: exec node %s repair checkpoint: %w", spec.ID, cerr),
						AlreadyRecorded: true,
					}
				}
			}
		}
	}
}

func (e *FlowEngine) recordFlowRepairTelemetry(ctx context.Context, runID string, spec NodeSpec, lastFailMsg string, lastStrikes int, lastRepairSID string) error {
	if e == nil || e.store == nil {
		return nil
	}
	repairExists := false
	if strings.TrimSpace(lastRepairSID) != "" {
		exists, eerr := e.sessionExists(ctx, lastRepairSID)
		if eerr != nil {
			return eerr
		}
		if exists {
			repairExists = true
			if _, uerr := e.store.Writer().ExecContext(ctx, `
				UPDATE checkpoints SET verification_status = 'passed'
				WHERE session_id = ? AND turn_seq = (SELECT MAX(turn_seq) FROM checkpoints WHERE session_id = ?);`,
				lastRepairSID, lastRepairSID,
			); uerr != nil {
				return fmt.Errorf("flow: mark repair checkpoint passed for %s: %w", lastRepairSID, uerr)
			}
		}
	}

	targetSID := ""
	if repairExists {
		targetSID = lastRepairSID
	} else {
		var originSID sql.NullString
		qerr := e.store.Reader().QueryRowContext(ctx,
			`SELECT origin_session_id FROM flow_runs WHERE id = ?;`, runID,
		).Scan(&originSID)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("flow: query origin_session_id for %s: %w", runID, qerr)
		}
		if originSID.Valid {
			cand := strings.TrimSpace(originSID.String)
			if cand != "" {
				originExists, oerr := e.sessionExists(ctx, cand)
				if oerr != nil {
					return oerr
				}
				if originExists {
					targetSID = cand
				}
			}
		}
	}
	if targetSID == "" {
		return nil
	}

	excerpt := procutil.TruncateUTF8Bytes(procutil.ScrubSecrets(strings.TrimSpace(lastFailMsg)), 512)
	turnSeq := max(lastStrikes, 1)
	payloadBytes, merr := json.Marshal(struct {
		RunID           string `json:"run_id"`
		NodeID          string `json:"node_id"`
		ProjectID       string `json:"project_id"`
		Cmd             string `json:"cmd"`
		Strikes         int    `json:"strikes"`
		ErrorExcerpt    string `json:"error_excerpt"`
		RepairSessionID string `json:"repair_session_id"`
	}{
		RunID:           runID,
		NodeID:          spec.ID,
		ProjectID:       spec.ProjectID,
		Cmd:             procutil.ScrubSecrets(spec.PromptSpec),
		Strikes:         lastStrikes,
		ErrorExcerpt:    excerpt,
		RepairSessionID: lastRepairSID,
	})
	if merr != nil {
		return fmt.Errorf("flow: marshal flow_repair payload: %w", merr)
	}
	payloadStr := string(payloadBytes)
	summary := fmt.Sprintf("flow exec node %s repaired after %d strike(s)", spec.ID, lastStrikes)
	nowUnix := e.clock.Now().Unix()
	seq, ierr := e.store.InsertEvent(ctx, db.EventRecord{
		SessionID:         targetSID,
		TurnSeq:           turnSeq,
		Layer:             2,
		Kind:              "flow_repair",
		SummaryText:       summary,
		ErrorOrCmdExcerpt: excerpt,
		PayloadJSON:       &payloadStr,
		CreatedAt:         nowUnix,
	})
	if ierr != nil && !errors.Is(ierr, db.ErrSessionNotFound) {
		return fmt.Errorf("flow: insert flow_repair event: %w", ierr)
	}
	if ierr == nil && e.bus != nil {
		e.bus.Publish(notify.Event{
			Seq:       seq,
			SessionID: targetSID,
			TurnSeq:   turnSeq,
			Layer:     2,
			Kind:      "flow_repair",
			Summary:   summary,
			Payload:   payloadStr,
			CreatedAt: nowUnix,
		})
	}
	return nil
}

func (x *execNodeExecutor) Steer(_ context.Context, _ string, nv NodeView, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, fmt.Errorf("%w: node=%s kind=%s status=%s", ErrNodeNotSteerable, nv.ID, nv.Kind, nv.Status)
}

func (x *execNodeExecutor) Stop(ctx context.Context, runID string, nv NodeView) error {
	var errs []error
	if x.e.backend != nil {
		if serr := x.e.backend.StopSession(ctx, flowExecSessionID(runID, nv.ID)); serr != nil {
			errs = append(errs, serr)
		}
	}
	if x.e.agents != nil {
		if serr := x.e.agents.StopAgentNode(ctx, flowExecSessionID(runID, nv.ID+"-repair")); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			errs = append(errs, serr)
		}
	}
	return errors.Join(errs...)
}

type selectNodeExecutor struct {
	e       *FlowEngine
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

var _ NodeExecutor = (*selectNodeExecutor)(nil)

func (s *selectNodeExecutor) Kind() string { return NodeKindSelect }

func (s *selectNodeExecutor) Execute(ctx context.Context, nctx NodeExecContext) NodeOutcome {
	e := s.e
	spec := nctx.Spec
	runID := nctx.RunID

	execCtx, cancel := context.WithCancel(ctx)
	key := nodeMetaKey(runID, spec.ID)
	s.mu.Lock()
	if s.cancels == nil {
		s.cancels = make(map[string]context.CancelFunc)
	}
	s.cancels[key] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.cancels, key)
		s.mu.Unlock()
	}()

	rv, err := e.GetRun(execCtx, runID)
	if err != nil {
		if execCtx.Err() != nil {
			return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: execCtx.Err()}
		}
		return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
	}

	byID := make(map[string]NodeView, len(rv.Nodes))
	for _, nv := range rv.Nodes {
		byID[nv.ID] = nv
	}
	var upstreams []NodeView
	seen := make(map[string]bool)
	for _, edge := range rv.Edges {
		if edge.To != spec.ID || seen[edge.From] {
			continue
		}
		seen[edge.From] = true
		if nv, ok := byID[edge.From]; ok {
			upstreams = append(upstreams, nv)
		}
	}
	if len(upstreams) < 2 {
		err := fmt.Errorf("%w: select node %s requires at least 2 upstream dependencies, got %d", ErrInvalidNodeSpec, spec.ID, len(upstreams))
		return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
	}

	var passing []NodeView
	passingByID := make(map[string]NodeView, len(upstreams))
	for _, nv := range upstreams {
		if nv.Status == "done" {
			passing = append(passing, nv)
			passingByID[nv.ID] = nv
		}
	}
	if len(passing) == 0 {
		err := fmt.Errorf("%w: select node %s has 0 passing upstream candidates", ErrNoPassingCandidates, spec.ID)
		return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
	}

	if len(passing) == 1 {
		winner := passing[0]
		winnerWT := resolveBranchWorktree(winner.ID, byID, rv.Edges)
		if winnerWT != "" {
			if nctx.RecordWorktree != nil {
				if werr := nctx.RecordWorktree(execCtx, winnerWT); werr != nil {
					return NodeOutcome{Status: "failed", ErrSummary: werr.Error(), Err: werr}
				}
			}
			if berr := e.recordNodeGitBranch(context.Background(), runID, spec.ID, captureWorktreeBranch(execCtx, winnerWT)); berr != nil {
				return NodeOutcome{Status: "failed", ErrSummary: berr.Error(), Err: berr}
			}
		}
		selRes := gate.SelectionResult{
			ChosenID:    winner.ID,
			ChosenLabel: "A",
			LabelMap:    map[string]string{"A": winner.ID},
			Why:         "single passing candidate selected with 0 tokens",
			ZeroToken:   true,
		}
		if perr := e.persistSelectionResult(runID, spec.ID, selRes); perr != nil {
			return NodeOutcome{Status: "failed", ErrSummary: perr.Error(), Err: perr}
		}
		return NodeOutcome{
			Status:        "done",
			OutputExcerpt: fmt.Sprintf("chosen=%s (zero_token=%v): %s", selRes.ChosenID, selRes.ZeroToken, selRes.Why),
		}
	}

	if e.quotaRemainingFn != nil {
		remaining, qerr := e.quotaRemainingFn(execCtx)
		if qerr != nil {
			if execCtx.Err() != nil {
				return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: execCtx.Err()}
			}
			err := fmt.Errorf("%w: %w", ErrSelectQuotaBelowThreshold, qerr)
			return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
		}
		if math.IsNaN(remaining) || remaining < DefaultSelectMinQuotaRatio {
			err := fmt.Errorf("%w: remaining=%.3f min=%.2f", ErrSelectQuotaBelowThreshold, remaining, DefaultSelectMinQuotaRatio)
			return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
		}
	}
	if e.selector == nil {
		err := fmt.Errorf("%w: select node %s requires a configured selector", ErrSelectorNotConfigured, spec.ID)
		return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
	}

	candidates := make([]gate.SelectionCandidate, 0, len(passing))
	for _, nv := range passing {
		candWT := resolveBranchWorktree(nv.ID, byID, rv.Edges)
		candidates = append(candidates, gate.SelectionCandidate{
			ID:              nv.ID,
			DiffSummary:     captureCandidateDiffSummary(execCtx, candWT),
			GateSummary:     nv.Title + " (" + nv.Status + ")",
			ArtifactExcerpt: buildCandidateArtifactExcerpt(execCtx, nv, byID, rv.Edges, candWT),
		})
	}
	prompt := spec.PromptSpec
	if strings.TrimSpace(prompt) == "" {
		prompt = spec.Title
	}
	selRes, serr := e.selector.Select(execCtx, gate.SelectionRequest{
		TaskKey:    flowExecSessionID(runID, spec.ID),
		Prompt:     prompt,
		Candidates: candidates,
	})
	if serr != nil {
		if execCtx.Err() != nil {
			return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: execCtx.Err()}
		}
		return NodeOutcome{Status: "failed", ErrSummary: serr.Error(), Err: serr}
	}
	if execCtx.Err() != nil {
		return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: execCtx.Err()}
	}

	winner, ok := passingByID[selRes.ChosenID]
	if !ok {
		err := fmt.Errorf("%w: selector returned %q outside passing candidate set", gate.ErrInvalidSelectionChoice, selRes.ChosenID)
		return NodeOutcome{Status: "failed", ErrSummary: err.Error(), Err: err}
	}
	winnerWT := resolveBranchWorktree(winner.ID, byID, rv.Edges)
	if winnerWT != "" {
		if nctx.RecordWorktree != nil {
			if werr := nctx.RecordWorktree(execCtx, winnerWT); werr != nil {
				return NodeOutcome{Status: "failed", ErrSummary: werr.Error(), Err: werr}
			}
		}
		if berr := e.recordNodeGitBranch(context.Background(), runID, spec.ID, captureWorktreeBranch(execCtx, winnerWT)); berr != nil {
			return NodeOutcome{Status: "failed", ErrSummary: berr.Error(), Err: berr}
		}
	}
	if perr := e.persistSelectionResult(runID, spec.ID, selRes); perr != nil {
		return NodeOutcome{Status: "failed", ErrSummary: perr.Error(), Err: perr}
	}
	return NodeOutcome{
		Status:        "done",
		OutputExcerpt: fmt.Sprintf("chosen=%s (zero_token=%v): %s", selRes.ChosenID, selRes.ZeroToken, selRes.Why),
	}
}

func (s *selectNodeExecutor) Steer(_ context.Context, _ string, nv NodeView, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, fmt.Errorf("%w: node=%s kind=%s status=%s", ErrNodeNotSteerable, nv.ID, nv.Kind, nv.Status)
}

func (s *selectNodeExecutor) Stop(_ context.Context, runID string, nv NodeView) error {
	s.mu.Lock()
	cancel := s.cancels[nodeMetaKey(runID, nv.ID)]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	s.e.mu.Lock()
	ar := s.e.activeRuns[runID]
	s.e.mu.Unlock()
	if ar != nil {
		ar.mu.Lock()
		nodeCancel := ar.nodeCancels[nv.ID]
		ar.mu.Unlock()
		if nodeCancel != nil {
			nodeCancel()
		}
	}
	return nil
}

func resolveBranchWorktree(nodeID string, nodesByID map[string]NodeView, edges []EdgeSpec) string {
	if nv, ok := nodesByID[nodeID]; ok && strings.TrimSpace(nv.WorktreePath) != "" {
		return nv.WorktreePath
	}
	parents := make(map[string][]string, len(edges))
	for _, edge := range edges {
		parents[edge.To] = append(parents[edge.To], edge.From)
	}
	visited := map[string]bool{nodeID: true}
	queue := append([]string(nil), parents[nodeID]...)
	fallbackWT := ""
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		nv, ok := nodesByID[cur]
		if ok {
			if strings.TrimSpace(nv.WorktreePath) != "" {
				if nv.Kind == NodeKindAgent || nv.Kind == NodeKindSelect {
					return nv.WorktreePath
				}
				if fallbackWT == "" {
					fallbackWT = nv.WorktreePath
				}
			}
			if nv.Kind == NodeKindSelect {
				continue
			}
		}
		queue = append(queue, parents[cur]...)
	}
	return fallbackWT
}

func firstNonEmpty(primary, fallback string) string {
	if v := strings.TrimSpace(primary); v != "" {
		return v
	}
	return strings.TrimSpace(fallback)
}

func findUpstreamAgentNode(nodeID string, nodesByID map[string]NodeView, edges []EdgeSpec) (NodeView, bool) {
	parents := make(map[string][]string, len(edges))
	for _, edge := range edges {
		parents[edge.To] = append(parents[edge.To], edge.From)
	}
	visited := map[string]bool{nodeID: true}
	queue := append([]string(nil), parents[nodeID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		nv, ok := nodesByID[cur]
		if !ok {
			continue
		}
		if nv.Kind == NodeKindAgent {
			return nv, true
		}
		if nv.Kind == NodeKindSelect {
			continue
		}
		queue = append(queue, parents[cur]...)
	}
	return NodeView{}, false
}

func captureWorktreeBranch(ctx context.Context, wtPath string) string {
	wt := strings.TrimSpace(wtPath)
	if wt == "" {
		return ""
	}
	out, err := exec.CommandContext(ctx, "git", "-C", wt, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func buildCandidateArtifactExcerpt(ctx context.Context, nv NodeView, nodesByID map[string]NodeView, edges []EdgeSpec, wtPath string) string {
	var parts []string
	if nv.Kind == NodeKindExec {
		if agentNode, ok := findUpstreamAgentNode(nv.ID, nodesByID, edges); ok {
			if t := strings.TrimSpace(agentNode.Title); t != "" {
				parts = append(parts, "agent: "+t)
			}
			if p := strings.TrimSpace(agentNode.PromptSpec); p != "" {
				parts = append(parts, "summary: "+p)
			}
		}
		if br := captureWorktreeBranch(ctx, wtPath); br != "" {
			parts = append(parts, "branch: "+br)
		}
		if cmd := strings.TrimSpace(nv.PromptSpec); cmd != "" {
			parts = append(parts, "gate: "+cmd)
		}
		return strings.Join(parts, "\n")
	}
	if p := strings.TrimSpace(nv.PromptSpec); p != "" {
		parts = append(parts, p)
	} else if t := strings.TrimSpace(nv.Title); t != "" {
		parts = append(parts, t)
	}
	if br := captureWorktreeBranch(ctx, wtPath); br != "" {
		parts = append(parts, "branch: "+br)
	}
	return strings.Join(parts, "\n")
}

func captureCandidateDiffSummary(ctx context.Context, wtPath string) string {
	wt := strings.TrimSpace(wtPath)
	if wt == "" {
		return ""
	}
	var diffOut string
	if out, err := exec.CommandContext(ctx, "git", "-C", wt, "diff", "--stat", "HEAD").Output(); err == nil {
		diffOut = strings.TrimSpace(string(out))
	}
	var statusOut string
	if out, err := exec.CommandContext(ctx, "git", "-C", wt, "status", "--short").Output(); err == nil {
		raw := string(out)
		if strings.TrimSpace(raw) != "" {
			statusOut = strings.TrimRight(raw, "\r\n")
		}
	}
	if diffOut != "" || statusOut != "" {
		if diffOut == "" {
			return statusOut
		}
		var untracked []string
		for _, line := range strings.Split(statusOut, "\n") {
			if strings.HasPrefix(line, "?? ") {
				untracked = append(untracked, line)
			}
		}
		if len(untracked) > 0 {
			return diffOut + "\n" + strings.Join(untracked, "\n")
		}
		return diffOut
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", wt, "diff", "--stat", "HEAD~1..HEAD").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func (e *FlowEngine) persistSelectionResult(runID, nodeID string, res gate.SelectionResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("flow: marshal selection result for %s: %w", nodeID, err)
	}
	if _, err := e.store.Writer().ExecContext(context.Background(),
		`UPDATE flow_nodes SET review_verdict_json = ?, updated_at = ? WHERE id = ? AND run_id = ?;`,
		string(raw), e.clock.Now().Unix(), nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: persist review_verdict_json for %s: %w", nodeID, err)
	}
	return nil
}

func (e *FlowEngine) resolveExecWorktree(ctx context.Context, ar *activeRun, runID string, spec NodeSpec) string {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return spec.RepoPath
	}
	byID := make(map[string]NodeView, len(rv.Nodes))
	parents := make(map[string][]string, len(rv.Edges))
	for _, nv := range rv.Nodes {
		byID[nv.ID] = nv
	}
	for _, edge := range rv.Edges {
		parents[edge.To] = append(parents[edge.To], edge.From)
	}
	lookupWT := func(nodeID string, nv NodeView) string {
		wt := nv.WorktreePath
		if wt == "" && ar != nil {
			ar.mu.Lock()
			wt = ar.nodeWT[nodeID]
			ar.mu.Unlock()
		}
		return wt
	}
	// BFS backwards through ancestors to inherit worktree from nearest same-project/same-repo node.
	// NodeKindSelect acts as a selection barrier so unselected/losing branches are never traversed.
	visited := make(map[string]bool)
	queue := append([]string(nil), parents[spec.ID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if visited[cur] {
			continue
		}
		visited[cur] = true
		nv, ok := byID[cur]
		if ok {
			if nv.Kind == NodeKindSelect {
				if raw := strings.TrimSpace(nv.ReviewVerdictJSON); raw != "" {
					var selRes gate.SelectionResult
					if uerr := json.Unmarshal([]byte(raw), &selRes); uerr == nil && strings.TrimSpace(selRes.ChosenID) != "" {
						queue = append(queue, strings.TrimSpace(selRes.ChosenID))
						continue
					}
				}
				sameProj := (spec.ProjectID == "" && nv.ProjectID == nil) ||
					(nv.ProjectID != nil && *nv.ProjectID == spec.ProjectID) ||
					nv.ProjectID == nil
				sameRepo := spec.RepoPath == "" || nv.RepoPath == spec.RepoPath || nv.RepoPath == ""
				if sameProj && sameRepo {
					if wt := lookupWT(cur, nv); wt != "" {
						return wt
					}
				}
				continue
			}
			sameProj := (spec.ProjectID == "" && nv.ProjectID == nil) ||
				(nv.ProjectID != nil && *nv.ProjectID == spec.ProjectID) ||
				nv.ProjectID == nil
			sameRepo := spec.RepoPath == "" || nv.RepoPath == spec.RepoPath
			if sameProj && sameRepo {
				if wt := lookupWT(cur, nv); wt != "" {
					return wt
				}
			}
		}
		queue = append(queue, parents[cur]...)
	}
	return spec.RepoPath
}

func (e *FlowEngine) allocateScratchWorktree(runID, nodeID string) (string, error) {
	if err := validateSafeToken("run id", runID); err != nil {
		return "", err
	}
	if err := validateSafeToken("node id", nodeID); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(e.worktreesRoot)
	if err != nil {
		return "", fmt.Errorf("flow: abs worktreesRoot: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	scratchWT := filepath.Clean(filepath.Join(absRoot, "_scratch", runID+"-"+nodeID))
	if !strings.HasPrefix(scratchWT, absRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: scratch worktree path %q escapes worktreesRoot", ErrInvalidNodeSpec, scratchWT)
	}
	if err := os.MkdirAll(scratchWT, 0o700); err != nil {
		return "", fmt.Errorf("flow: create scratch dir %s: %w", scratchWT, err)
	}
	return scratchWT, nil
}

func (e *FlowEngine) allocateNodeWorktree(ctx context.Context, repoPath, projectID, runID, nodeID string) (string, error) {
	if err := validateSafeToken("project id", projectID); err != nil {
		return "", err
	}
	if err := validateSafeToken("run id", runID); err != nil {
		return "", err
	}
	if err := validateSafeToken("node id", nodeID); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(e.worktreesRoot)
	if err != nil {
		return "", fmt.Errorf("flow: abs worktreesRoot: %w", err)
	}
	wtPath := filepath.Clean(filepath.Join(absRoot, projectID, runID+"-"+nodeID))
	if !strings.HasPrefix(wtPath, absRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: worktree path %q escapes worktreesRoot", ErrInvalidNodeSpec, wtPath)
	}
	if info, serr := os.Stat(wtPath); serr == nil && info.IsDir() {
		return wtPath, nil
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-common-dir")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		if merr := os.MkdirAll(wtPath, 0o700); merr != nil {
			return "", merr
		}
		return wtPath, nil
	}
	common := strings.TrimSpace(string(out))
	if !filepath.IsAbs(common) {
		common = filepath.Join(repoPath, common)
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return "", err
	}
	cleanCommon := filepath.Clean(common)
	branch := "ace/flow-" + runID + "-" + nodeID
	if err := gitlock.WithRepoRefLock(ctx, cleanCommon, func() error {
		check := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
		check.Dir = repoPath
		var add *exec.Cmd
		if check.Run() == nil {
			add = exec.CommandContext(ctx, "git", "worktree", "add", wtPath, branch)
		} else {
			add = exec.CommandContext(ctx, "git", "worktree", "add", "-b", branch, wtPath, "HEAD")
		}
		add.Dir = repoPath
		if aout, aerr := add.CombinedOutput(); aerr != nil {
			return fmt.Errorf("flow: git worktree add %s: %w: %s", wtPath, aerr, strings.TrimSpace(string(aout)))
		}
		return nil
	}); err != nil {
		return "", err
	}
	if e.worktreeIncludeFn != nil {
		incOpts, ierr := e.worktreeIncludeFn(projectID, repoPath, wtPath)
		if ierr != nil {
			cleanupErr := cleanupFailedFlowWorktree(ctx, repoPath, cleanCommon, wtPath)
			return "", errors.Join(fmt.Errorf("flow: resolve worktreeinclude options for %s: %w", projectID, ierr), cleanupErr)
		}
		if incOpts != nil {
			if _, aerr := ship.ApplyWorktreeInclude(ctx, repoPath, wtPath, *incOpts); aerr != nil {
				cleanupErr := cleanupFailedFlowWorktree(ctx, repoPath, cleanCommon, wtPath)
				return "", errors.Join(fmt.Errorf("flow: apply worktreeinclude for %s: %w", projectID, aerr), cleanupErr)
			}
		}
	}
	return wtPath, nil
}

const flowWorktreeCleanupTimeout = 15 * time.Second

func cleanupFailedFlowWorktree(ctx context.Context, repoPath, gitCommonDir, wtPath string) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowWorktreeCleanupTimeout)
	defer cancel()

	return gitlock.WithRepoRefLock(cleanCtx, gitCommonDir, func() error {
		var innerErr error
		rm := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", wtPath)
		rm.Dir = repoPath
		if _, rerr := rm.CombinedOutput(); rerr != nil {
			if rmErr := os.RemoveAll(wtPath); rmErr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("flow: rollback remove worktree dir %s: %w", wtPath, rmErr))
			}
			prune := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
			prune.Dir = repoPath
			if pout, perr := prune.CombinedOutput(); perr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("flow: rollback worktree prune %s: %w: %s", wtPath, perr, strings.TrimSpace(string(pout))))
			}
		} else if _, serr := os.Lstat(wtPath); serr == nil {
			if rmErr := os.RemoveAll(wtPath); rmErr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("flow: rollback remove leftover worktree dir %s: %w", wtPath, rmErr))
			}
		}
		return innerErr
	})
}
