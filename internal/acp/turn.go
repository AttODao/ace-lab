package acp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
)

const (
	contextPressureThresholdPct   = 85
	contextPressureAdvisoryPrefix = "<system-state-delta>context_pressure:"
)

type contextPressureState struct {
	acpSessionID string
	notified     bool
}

var (
	contextPressureMu     sync.Mutex
	contextPressureStates = make(map[weak.Pointer[managedSession]]*contextPressureState)
)

func cleanupContextPressureState(wp weak.Pointer[managedSession]) {
	contextPressureMu.Lock()
	delete(contextPressureStates, wp)
	contextPressureMu.Unlock()
}

// clearContextPressureState drops the per-session context pressure notification state so a
// replayed session re-evaluates pressure from scratch.
func clearContextPressureState(ms *managedSession) {
	if ms == nil {
		return
	}
	wp := weak.Make(ms)
	contextPressureMu.Lock()
	delete(contextPressureStates, wp)
	contextPressureMu.Unlock()
}

// effectiveContextPressureThresholdPct returns the profile-configured handoff threshold
// when it is in 1..99, otherwise the default 85% pressure threshold.
func effectiveContextPressureThresholdPct(cfg SessionConfig) int {
	if pct := cfg.Profile.ContextPolicy.HandoffThresholdPct; pct >= 1 && pct <= 99 {
		return pct
	}
	return contextPressureThresholdPct
}

// formatContextPressureDelta renders the advisory delta for the effective threshold.
func formatContextPressureDelta(thresholdPct int) string {
	return fmt.Sprintf(
		"<system-state-delta>context_pressure: %d%% window used — prefer ace_macro/targeted ace_read and prepare clean checkpoint or /handoff summary</system-state-delta>",
		thresholdPct)
}

func getOrCreateContextPressureStateLocked(ms *managedSession) *contextPressureState {
	wp := weak.Make(ms)
	st, ok := contextPressureStates[wp]
	if !ok {
		st = &contextPressureState{}
		contextPressureStates[wp] = st
		runtime.AddCleanup(ms, cleanupContextPressureState, wp)
	}
	return st
}

func alreadyHasContextPressureDelta(deltas []string) bool {
	for _, d := range deltas {
		if strings.HasPrefix(strings.TrimSpace(d), contextPressureAdvisoryPrefix) {
			return true
		}
	}
	return false
}

func recordTurnContextPressure(ms *managedSession, acpSID string, contextPct int) {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	thresholdPct := effectiveContextPressureThresholdPct(ms.cfg)
	ms.mu.Unlock()
	sid := strings.TrimSpace(acpSID)
	shouldQueue := false
	contextPressureMu.Lock()
	st := getOrCreateContextPressureStateLocked(ms)
	if st.acpSessionID != "" && sid != "" && st.acpSessionID != sid {
		st.notified = false
	}
	if sid != "" {
		st.acpSessionID = sid
	}
	if contextPct > 0 && contextPct < thresholdPct {
		st.notified = false
	} else if contextPct >= thresholdPct && !st.notified {
		st.notified = true
		shouldQueue = true
	}
	contextPressureMu.Unlock()

	if !shouldQueue {
		return
	}
	ms.mu.Lock()
	if !alreadyHasContextPressureDelta(ms.pendingDeltas) {
		ms.pendingDeltas = append(ms.pendingDeltas, formatContextPressureDelta(thresholdPct))
	}
	ms.mu.Unlock()
}

func (m *WorkerManager) checkDBContextPressure(ctx context.Context, ms *managedSession, sessionID string) bool {
	if m == nil || m.store == nil || ms == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	ms.mu.Lock()
	ephemeral := ms.cfg.Ephemeral
	thresholdPct := effectiveContextPressureThresholdPct(ms.cfg)
	curACPSID := strings.TrimSpace(ms.acpSessionID)
	ms.mu.Unlock()
	if ephemeral {
		return false
	}

	contextPressureMu.Lock()
	st := getOrCreateContextPressureStateLocked(ms)
	if st.acpSessionID != "" && curACPSID != "" && st.acpSessionID != curACPSID {
		st.notified = false
	}
	already := st.notified
	contextPressureMu.Unlock()
	if already {
		return false
	}

	var pct int
	if err := m.store.Reader().QueryRowContext(ctx,
		`SELECT context_usage_pct FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&pct); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		return false
	}
	if pct < thresholdPct {
		return false
	}

	contextPressureMu.Lock()
	st = getOrCreateContextPressureStateLocked(ms)
	if st.notified {
		contextPressureMu.Unlock()
		return false
	}
	st.notified = true
	if curACPSID != "" {
		st.acpSessionID = curACPSID
	}
	contextPressureMu.Unlock()
	return true
}

// WaitTurnDone blocks until any currently running turn for sessionID completes
// or ctx is canceled. Returns nil immediately if no turn is active.
func (m *WorkerManager) WaitTurnDone(ctx context.Context, sessionID string) error {
	ms, err := m.getSession(sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return nil
		}
		return err
	}
	for {
		ms.mu.Lock()
		running := ms.running
		done := ms.turnDone
		ms.mu.Unlock()
		if !running || done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func contextWithClockTimeout(parent context.Context, clk config.Clock, d time.Duration) (context.Context, context.CancelFunc, *atomic.Bool) {
	timedOut := &atomic.Bool{}
	if d <= 0 {
		ctx, cancel := context.WithCancel(parent)
		return ctx, cancel, timedOut
	}
	if _, isReal := clk.(config.RealClock); isReal || clk == nil {
		ctx, cancel := context.WithTimeout(parent, d)
		return ctx, cancel, timedOut
	}
	ctx, cancel := context.WithCancel(parent)
	ch := clk.After(d)
	go func() {
		select {
		case <-ch:
			timedOut.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel, timedOut
}

// RunTurn checks QuotaGuard, runs Middleware PrePrompt, appends <system-state-delta> / <reanchor>,
// executes session/prompt with at most 1 retry on crash/empty-SUCCESS/inline-poison/-32603,
// parses <autonomous-decision> blocks, and runs Middleware PostResponse.
func (m *WorkerManager) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	ms, err := m.getSession(req.SessionID)
	if err != nil {
		return TurnResult{}, err
	}
	m.mu.Lock()
	if m.sessions[req.SessionID] != ms {
		m.mu.Unlock()
		return TurnResult{}, fmt.Errorf("%w: %s", ErrSessionNotFound, req.SessionID)
	}
	ms.mu.Lock()
	if ms.running {
		ms.mu.Unlock()
		m.mu.Unlock()
		return TurnResult{}, ErrAlreadyRunning
	}
	cfg := ms.cfg
	turnCtx, turnCancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	ms.running = true
	ms.turnCancel = turnCancel
	ms.turnDone = doneCh
	ms.preToolDenyTurn = req.TurnSeq
	ms.preToolDenyCounts = nil
	ms.lastToolFailed = false
	ms.lastToolName = ""
	ms.dirtyEditedPaths = make(map[string]struct{})
	ms.stopNudgeFiredTurn = 0
	m.clearReviewerPinLocked(ms)
	clearedTurnEndPermit := m.clearTurnEndPinLocked(ms)
	pendingDeltas := append([]string(nil), ms.pendingDeltas...)
	ms.pendingDeltas = nil
	var drainedTouched []string
	if len(ms.pendingTouchedPaths) > 0 {
		drainedTouched = make([]string, 0, len(ms.pendingTouchedPaths))
		for p := range ms.pendingTouchedPaths {
			drainedTouched = append(drainedTouched, p)
		}
		sort.Strings(drainedTouched)
		ms.pendingTouchedPaths = make(map[string]struct{})
	}
	tracker := ms.knowledgeTracker
	ms.mu.Unlock()
	m.mu.Unlock()

	if clearedTurnEndPermit != nil {
		clearedTurnEndPermit.release(m)
	}

	primaryCfg := cfg
	// activeCfg tracks the candidate config currently in effect so deferred bookkeeping never
	// depends on the loop-local cfg that is reassigned on every fallback candidate.
	activeCfg := primaryCfg
	candidates := buildTurnCandidates(primaryCfg)
	switchedToFallback := false
	var activePermit *subprocPermit
	deltasDispatched := false
	ms.steerMu.Lock()
	ms.acceptingSteer = false
	ms.attemptSteers = nil
	ms.steerMu.Unlock()
	defer func() {
		if turnCtx.Err() == nil && !activeCfg.Ephemeral {
			m.persistTurnToolOutcomes(turnCtx, ms, activeCfg, req.TurnSeq)
		}
		turnCancel()
		if switchedToFallback {
			// A fallback candidate mutated ms.cfg (engine/model/profile, and Fallbacks=nil).
			// Always detach the fallback driver and restore the pristine primary config so the
			// session keeps its primary candidate and remaining fallbacks on the next turn,
			// including for ephemeral sessions that never had a persisted row.
			ms.mu.Lock()
			fbDrv := ms.driver
			fbSID := ms.acpSessionID
			ms.mu.Unlock()
			if fbDrv != nil {
				if derr := m.detachOrCancelDriver(ms, fbDrv, fbSID); derr != nil {
					log.Printf("acp: detach fallback driver for %s: %v", primaryCfg.SessionID, derr)
				}
			}
			ms.mu.Lock()
			ms.cfg = primaryCfg
			ms.acpSessionID = ""
			ms.frozenPrefixSHA256 = ""
			ms.mu.Unlock()
		}
		ms.steerMu.Lock()
		ms.acceptingSteer = false
		ms.attemptSteers = nil
		ms.steerMu.Unlock()
		ms.mu.Lock()
		if !deltasDispatched && len(pendingDeltas) > 0 {
			ms.pendingDeltas = append(pendingDeltas, ms.pendingDeltas...)
		}
		if !deltasDispatched && len(drainedTouched) > 0 {
			if ms.pendingTouchedPaths == nil {
				ms.pendingTouchedPaths = make(map[string]struct{}, len(drainedTouched))
			}
			for _, p := range drainedTouched {
				ms.pendingTouchedPaths[p] = struct{}{}
			}
		}
		ms.running = false
		ms.turnCancel = nil
		ms.turnDone = nil
		ms.activeTurn = nil
		// Clear the per-turn tool step budget so the next turn starts from a clean slate.
		ms.turnMaxToolSteps = 0
		ms.turnToolSteps = 0
		ms.turnDeadline = time.Time{}
		ms.turnWrapUpMargin = 0
		ms.turnCtl = nil
		hasHeldPinPermit := ms.turnEndPermit != nil || ms.adoptedPinPermit != nil
		ms.mu.Unlock()
		if hasHeldPinPermit {
			m.preemptIdlePinnedForWaitersForLane(activeCfg.SubprocessLane)
		}
		close(doneCh)
	}()
	defer func() {
		if activePermit != nil {
			activePermit.release(m)
			activePermit = nil
		}
	}()
	var activeExecCancel context.CancelFunc
	clearExecCancel := func() {
		if activeExecCancel != nil {
			activeExecCancel()
			activeExecCancel = nil
		}
	}
	defer clearExecCancel()

	if req.BeforeTurn != nil {
		if err := req.BeforeTurn(turnCtx, cfg.SessionID); err != nil {
			return TurnResult{}, err
		}
	}

	var (
		promptPrepared     bool
		userText           string
		sections           []string
		stateDeltaAppended bool
	)
	prepareTurnPrompt := func() error {
		if promptPrepared {
			return nil
		}
		userText = req.UserPrompt
		if m.middleware != nil {
			var merr error
			userText, merr = m.middleware.RunPrePrompt(turnCtx, cfg.Profile.WorkflowPolicy.Middleware, MiddlewareContext{
				SessionID: cfg.SessionID,
				TurnSeq:   req.TurnSeq,
				RoleID:    string(cfg.RoleID),
				ModelID:   cfg.ModelID,
			}, userText)
			if merr != nil {
				return merr
			}
		}
		if turnCtx.Err() != nil {
			return turnCtx.Err()
		}

		// Collect append-only state deltas (mode switches, newly matched paths: rules, unattended mode).
		if !cfg.Ephemeral && !alreadyHasContextPressureDelta(pendingDeltas) && m.store != nil {
			if m.checkDBContextPressure(turnCtx, ms, cfg.SessionID) {
				pendingDeltas = append(pendingDeltas, formatContextPressureDelta(effectiveContextPressureThresholdPct(cfg)))
			}
		}
		var deltaParts []string
		deltaParts = append(deltaParts, pendingDeltas...)
		deltaParts = append(deltaParts, req.StateDeltas...)

		mergedTouched := make([]string, 0, len(drainedTouched)+len(req.TouchedPaths))
		seenTouched := make(map[string]struct{}, len(drainedTouched)+len(req.TouchedPaths))
		for _, raw := range drainedTouched {
			if rel, ok := normalizeWorktreeRelPath(cfg.WorktreePath, raw); ok {
				if _, exists := seenTouched[rel]; !exists {
					seenTouched[rel] = struct{}{}
					mergedTouched = append(mergedTouched, rel)
				}
			}
		}
		for _, raw := range req.TouchedPaths {
			if rel, ok := normalizeWorktreeRelPath(cfg.WorktreePath, raw); ok {
				if _, exists := seenTouched[rel]; !exists {
					seenTouched[rel] = struct{}{}
					mergedTouched = append(mergedTouched, rel)
				}
			}
		}
		if len(mergedTouched) > 0 && tracker != nil {
			newRules, rerr := tracker.MatchNewRules(mergedTouched)
			if rerr != nil {
				return rerr
			}
			if ruleBlock := knowledge.FormatRuleStateDelta(newRules); ruleBlock != "" {
				deltaParts = append(deltaParts, ruleBlock)
			}
		}

		sections = nil
		stateDeltaAppended = false
		if len(deltaParts) > 0 {
			stateDeltaAppended = true
			var plain []string
			for _, dp := range deltaParts {
				if strings.HasPrefix(strings.TrimSpace(dp), "<system-state-delta") {
					sections = append(sections, strings.TrimSpace(dp))
				} else {
					plain = append(plain, dp)
				}
			}
			if blk := FormatSystemStateDelta(plain...); blk != "" {
				sections = append(sections, blk)
			}
		}
		ms.mu.Lock()
		unattendedPre := ms.cfg.UnattendedMode
		ms.mu.Unlock()
		if unattendedPre {
			stateDeltaAppended = true
			sections = append(sections, UnattendedDeltaBlock())
		}
		if reanchor := FormatReanchor(cfg.Profile.PromptOverlay.DynamicTailReanchor, resolveReanchorVars(cfg, req)); reanchor != "" {
			sections = append(sections, reanchor)
		}
		if langBlock := formatResponseLanguageBlockWithUI(cfg.AgentLanguage, cfg.UILanguage); langBlock != "" {
			sections = append(sections, langBlock)
		}
		if req.SwarmReviewPolicy != nil && TopLevelOrchestrationPreset(cfg.Profile) && !cfg.Ephemeral {
			sections = append(sections, formatSwarmReviewPolicyTag(*req.SwarmReviewPolicy, req.LinkedProjectSwarmReviewPolicies))
		}
		if stateDeltaAppended && m.store != nil && !cfg.Ephemeral {
			deltaSummary := strings.Join(deltaParts, "; ")
			if deltaSummary == "" {
				deltaSummary = "unattended mode active"
			}
			deltaSummary = procutil.TruncateUTF8Bytes(deltaSummary, db.MaxEventSummaryBytes)
			nowUnix := m.clock.Now().Unix()
			deltaSeq, err := m.store.InsertEvent(turnCtx, db.EventRecord{
				SessionID:   cfg.SessionID,
				TurnSeq:     req.TurnSeq,
				Layer:       1,
				Kind:        "state_delta",
				SummaryText: deltaSummary,
				CreatedAt:   nowUnix,
			})
			if err != nil {
				return fmt.Errorf("acp: record state_delta event: %w", err)
			}
			if m.bus != nil {
				m.bus.Publish(notify.Event{
					Seq:       deltaSeq,
					SessionID: cfg.SessionID,
					TurnSeq:   req.TurnSeq,
					Layer:     1,
					Kind:      "state_delta",
					Summary:   deltaSummary,
					CreatedAt: nowUnix,
				})
			}
		}
		promptPrepared = true
		return nil
	}

	buildPrompt := func(replayPrefix string, carriedSteers []string) string {
		var parts []string
		if replayPrefix != "" {
			parts = append(parts, replayPrefix)
		}
		parts = append(parts, sections...)
		parts = append(parts, userText)
		if len(carriedSteers) > 0 {
			parts = append(parts, "[User mid-turn steer]: "+strings.Join(carriedSteers, "\n"))
		}
		return strings.Join(parts, "\n\n")
	}

	// lastPromptRes and buildErrResult preserve partial per-turn telemetry (assistant text,
	// tool calls and finalized trace) on deadline/cancel/error returns after drv.Prompt.
	var lastPromptRes SessionPromptResult
	buildErrResult := func(r SessionPromptResult) TurnResult {
		out := TurnResult{SessionID: req.SessionID, AssistantText: r.Text, ToolCalls: r.ToolCalls}
		if r.ToolCalls > 0 || r.Usage != nil {
			out.Trace = m.finalizeTurnTrace(ms, r.Text, r.Usage)
		}
		return out
	}
	var (
		lastErr          error
		fallbackReason   string
		prevCandidateCfg SessionConfig
		traceStarted     bool
		retries          int
		nonQuotaRetries  int
		// noFallbackReplay latches when a candidate already executed side-effecting tool calls,
		// forbidding any further replay of this turn on another fallback candidate.
		noFallbackReplay bool
	)
	effectiveMaxSteps := primaryCfg.MaxToolSteps
	if req.MaxToolStepsOverride > 0 {
		effectiveMaxSteps = req.MaxToolStepsOverride
	}

	for candIdx, candCfg := range candidates {
		cfg = candCfg
		activeCfg = candCfg
		hasNextFallback := candIdx+1 < len(candidates)
		if candIdx > 0 {
			if activePermit != nil {
				activePermit.release(m)
				activePermit = nil
			}
			ms.mu.Lock()
			staleDrv := ms.driver
			staleSID := ms.acpSessionID
			ms.mu.Unlock()
			if staleDrv != nil {
				if derr := m.detachOrCancelDriver(ms, staleDrv, staleSID); derr != nil {
					log.Printf("acp: detach failed driver for %s: %v", primaryCfg.SessionID, derr)
				}
			}
			ms.mu.Lock()
			ms.cfg = candCfg
			ms.acpSessionID = ""
			ms.frozenPrefixSHA256 = ""
			ms.mu.Unlock()
			switchedToFallback = true
			m.recordFallbackActivation(turnCtx, primaryCfg, req.TurnSeq, prevCandidateCfg, candCfg, candIdx, fallbackReason)
		}
		prevCandidateCfg = candCfg

		if m.quota != nil {
			if hasNextFallback {
				st, qerr := m.quota.CheckBeforeTurn(turnCtx, cfg.EngineID, cfg.ModelID)
				if turnCtx.Err() != nil {
					return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
				}
				if qerr != nil || !st.Allowed {
					if qerr != nil {
						lastErr = qerr
					} else {
						lastErr = fmt.Errorf("%w: %s", quota.ErrQuotaExhausted, strings.TrimSpace(st.Reason))
					}
					fallbackReason = lastErr.Error()
					continue
				}
			} else {
				if _, qerr := quota.WaitUntilAvailable(turnCtx, m.quota, cfg.EngineID, cfg.ModelID, m.buildQuotaWaitOptionsFor(cfg.SessionID, req.TurnSeq, cfg.EngineID, cfg.ModelID, cfg.Ephemeral)); qerr != nil {
					if turnCtx.Err() != nil {
						return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
					}
					return TurnResult{SessionID: req.SessionID}, qerr
				}
			}
		}
		if turnCtx.Err() != nil {
			return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
		}

		if len(cfg.EngineSpec.PreTurnCommand) > 0 {
			if perr := runEnginePreTurnCommand(turnCtx, cfg.EngineID, cfg.EngineSpec, cfg.WorktreePath, m.clock); perr != nil {
				if turnCtx.Err() != nil {
					return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
				}
				if hasNextFallback {
					lastErr = perr
					fallbackReason = perr.Error()
					continue
				}
				return TurnResult{SessionID: req.SessionID}, perr
			}
		}
		if turnCtx.Err() != nil {
			return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
		}

		if perr := prepareTurnPrompt(); perr != nil {
			if turnCtx.Err() != nil {
				return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
			}
			return TurnResult{SessionID: req.SessionID}, perr
		}

		var replayPrefix string
		candNonQuotaRetries := 0
		quotaWaitRetries := 0
		isSubproc := strings.TrimSpace(cfg.EngineSpec.Kind) != OpenAIHTTPDriverKind
		borrowedAdopted := false
		if isSubproc {
			var perr error
			activePermit, borrowedAdopted, perr = m.takeOrAcquireTurnPermit(turnCtx, ms, cfg.SubprocessDepth, cfg.SubprocessLane)
			if perr != nil {
				if turnCtx.Err() != nil {
					return TurnResult{SessionID: req.SessionID}, turnCtx.Err()
				}
				if hasNextFallback {
					lastErr = perr
					fallbackReason = perr.Error()
					continue
				}
				return TurnResult{SessionID: req.SessionID}, perr
			}
		}
		clearExecCancel()
		execCtx := turnCtx
		var execTimedOut *atomic.Bool
		var turnDeadline time.Time
		if req.TurnTimeout > 0 {
			var execCancel context.CancelFunc
			execCtx, execCancel, execTimedOut = contextWithClockTimeout(turnCtx, m.clock, req.TurnTimeout)
			activeExecCancel = execCancel
			if _, isReal := m.clock.(config.RealClock); isReal || m.clock == nil {
				if dl, ok := execCtx.Deadline(); ok {
					turnDeadline = dl
				}
			} else {
				turnDeadline = m.clock.Now().Add(req.TurnTimeout)
			}
		} else if dl, ok := execCtx.Deadline(); ok {
			turnDeadline = dl
		}
		execCtxErr := func() error {
			if execTimedOut != nil && execTimedOut.Load() {
				return context.DeadlineExceeded
			}
			if err := execCtx.Err(); err != nil {
				return err
			}
			return turnCtx.Err()
		}
		if !traceStarted {
			m.beginTurnTrace(ms, cfg.SessionID, req.TurnSeq)
			traceStarted = true
		} else {
			m.resetTurnTrace(ms, cfg.SessionID)
		}
		// Effective soft-deadline wrap-up margin for this candidate: the per-turn override
		// wins over the session config so bounded/swarm workers get a tighter wrap-up window
		// when needed.
		effectiveWrapUp := cfg.WrapUpMargin
		if req.WrapUpMarginOverride > 0 {
			effectiveWrapUp = req.WrapUpMarginOverride
		}
		ms.mu.Lock()
		if ms.activeTurn != nil {
			ms.activeTurn.planRecorded = false
		}
		ms.turnToolSteps = 0
		ms.turnMaxToolSteps = effectiveMaxSteps
		ms.turnDeadline = turnDeadline
		ms.turnWrapUpMargin = effectiveWrapUp
		// One shared TurnController per turn candidate: the PreToolUse hook path and the
		// in-process openai_http loop both delegate their step budget, soft-deadline
		// wrap-up gate, and usage accounting to it.
		ms.turnCtl = NewTurnController(TurnBudget{
			MaxToolSteps:  effectiveMaxSteps,
			Deadline:      turnDeadline,
			WrapUpMargin:  effectiveWrapUp,
			IsSwarmWorker: cfg.Visibility != nil && cfg.Visibility.IsSwarmWorker,
			Now:           m.clock.Now,
		})
		ms.mu.Unlock()

		if req.OnTurnExecutionStart != nil {
			req.OnTurnExecutionStart(turnDeadline)
		}

		candEffortOverride := req.EffortOverride
		if candIdx > 0 {
			candEffortOverride = ""
			if req.TurnSeq > 1 {
				replayPrefix = m.prepareReplay(execCtx, ms, cfg, req)
			}
		}

		for iteration := 0; ; iteration++ {
			// Clear per-attempt prompt telemetry so a later attempt that fails without
			// reporting usage/tool calls never surfaces stale assistant text from an earlier attempt.
			lastPromptRes = SessionPromptResult{}
			var retrySteers []string
			if iteration > 0 {
				m.resetTurnTrace(ms, cfg.SessionID)
				ms.mu.Lock()
				ms.lastToolFailed = false
				ms.stopNudgeFiredTurn = 0
				ms.turnToolSteps = 0
				if ms.turnCtl != nil {
					// A retried attempt starts from a clean step budget while keeping the
					// turn's usage totals and absolute deadline.
					ms.turnCtl.ResetSteps()
				}
				ms.mu.Unlock()
				ms.steerMu.Lock()
				if len(ms.attemptSteers) > 0 {
					retrySteers = append([]string(nil), ms.attemptSteers...)
				}
				ms.steerMu.Unlock()
				if len(retrySteers) > 0 {
					m.RecordMidTurnSteer(cfg.SessionID, retrySteers...)
				}
			}
			forceNew := iteration > 0 || candIdx > 0
			drv, acpSID, prefixSHA, startedFresh, derr := m.ensureDriver(execCtx, ms, forceNew, candEffortOverride)
			if derr != nil {
				lastErr = derr
				if eerr := execCtxErr(); eerr != nil {
					return TurnResult{SessionID: req.SessionID}, eerr
				}
				if candNonQuotaRetries == 0 && isRetryableTurnErr(derr) {
					if isSubproc && activePermit == nil && borrowedAdopted {
						ms.mu.Lock()
						staleDrv := ms.driver
						ms.mu.Unlock()
						if staleDrv != nil {
							m.closePoisonedDriver(execCtx, ms, staleDrv)
						}
						reacq, aerr := m.acquireSubprocessPermitHandle(execCtx, cfg.SubprocessDepth, cfg.SubprocessLane)
						if aerr != nil {
							if eerr := execCtxErr(); eerr != nil {
								return TurnResult{SessionID: req.SessionID}, eerr
							}
							if hasNextFallback {
								lastErr = aerr
								break
							}
							return TurnResult{SessionID: req.SessionID}, aerr
						}
						activePermit = reacq
						borrowedAdopted = false
					}
					candNonQuotaRetries++
					nonQuotaRetries++
					retries++
					replayPrefix = m.prepareReplay(execCtx, ms, cfg, req)
					continue
				}
				break
			}
			if iteration == 0 && startedFresh && replayPrefix == "" && req.TurnSeq > 1 {
				hasReplayInput := len(req.History) > 0 || strings.TrimSpace(req.CompactionSummary) != ""
				if !hasReplayInput {
					ms.mu.Lock()
					hasReplayInput = len(ms.history) > 0
					ms.mu.Unlock()
				}
				if hasReplayInput {
					replayPrefix = m.prepareReplay(execCtx, ms, cfg, req)
				}
			}
			if eerr := execCtxErr(); eerr != nil {
				serr := m.detachOrCancelDriver(ms, drv, acpSID)
				return TurnResult{SessionID: req.SessionID}, errors.Join(eerr, serr)
			}
			if cfg.Ephemeral {
				var ephemeralSteers []string
				ms.mu.Lock()
				if len(ms.ephemeralSteerQueue) > 0 {
					ephemeralSteers = ms.ephemeralSteerQueue
					ms.ephemeralSteerQueue = nil
				}
				ms.mu.Unlock()
				if len(ephemeralSteers) > 0 {
					retrySteers = append(retrySteers, ephemeralSteers...)
					ms.steerMu.Lock()
					ms.attemptSteers = append(ms.attemptSteers, ephemeralSteers...)
					ms.steerMu.Unlock()
				}
			}
			fullPrompt := buildPrompt(replayPrefix, retrySteers)
			// Guarantee StaticPrefix delivery on engines that never advertise systemPrompt.append
			// (for example agy-acp): inject the frozen prefix in-band once per fresh ACP session.
			// Later turns of the same session skip this so the prefix is never duplicated.
			if staticPrefix := strings.TrimSpace(cfg.StaticPrefix); startedFresh && staticPrefix != "" {
				if insp, ok := drv.(SystemPromptAppendInspector); ok && !insp.SystemPromptAppendConfirmed() {
					fullPrompt = "<ace-system-instructions>\n" + cfg.StaticPrefix + "\n</ace-system-instructions>\n\n" + fullPrompt
				}
			}
			blocks := make([]PromptContentBlock, 0, 1+len(req.Images))
			blocks = append(blocks, PromptContentBlock{Type: "text", Text: fullPrompt})
			blocks = append(blocks, req.Images...)

			deltasDispatched = true
			ms.steerMu.Lock()
			ms.acceptingSteer = true
			ms.turnSeq = req.TurnSeq
			ms.steerMu.Unlock()

			if tos, ok := drv.(interface {
				SetTurnOptions(turnSeq, maxToolSteps int, maxCostUSD float64)
			}); ok {
				maxSteps := cfg.MaxToolSteps
				if req.MaxToolStepsOverride > 0 {
					maxSteps = req.MaxToolStepsOverride
				}
				maxCost := cfg.MaxCostUSD
				if req.MaxCostUSDOverride > 0 {
					maxCost = req.MaxCostUSDOverride
				}
				tos.SetTurnOptions(req.TurnSeq, maxSteps, maxCost)
			}
			if twu, ok := drv.(interface{ SetTurnWrapUpMargin(time.Duration) }); ok {
				twu.SetTurnWrapUpMargin(effectiveWrapUp)
			}

			res, perr := drv.Prompt(execCtx, acpSID, blocks)
			if perr != nil && (res.ToolCalls > 0 || res.Usage != nil) {
				lastPromptRes = res
			}
			// hasExecutedTools records whether this candidate already executed side-effecting
			// tool calls: res.ToolCalls is the driver-reported count and activeTurnHasToolCalls
			// is a belt-and-braces check of the streamed tool_call notifications for drivers
			// that report a zero-value result. It gates BOTH the no-replay latch below and the
			// empty-success / inline-API-error promotion further down: a turn that already ran
			// tools must never be replayed through a fallback candidate or a fresh-session
			// retry, because that would re-run those side effects.
			hasExecutedTools := res.ToolCalls > 0 || m.activeTurnHasToolCalls(ms)
			// Universal no-replay latch: once this candidate already executed side-effecting
			// tool calls, NO mid-turn error (HTTP 5xx, stream disconnect, tool error, worker
			// crash, 429 with no quota guard, ...) may advance to a fallback candidate, retry
			// the turn on a fresh session, or preserve steers for such a replay.
			if perr != nil && hasExecutedTools {
				noFallbackReplay = true
			}
			// Fallback <plan> detection for drivers that do not stream live updates through
			// handleDriverUpdate (the in-process openai_http driver records plans itself).
			if isSubproc {
				m.recordPlanBlockFallback(ms, req.SessionID, res.Text)
			}
			if perr == nil {
				// Both promotions are gated on !hasExecutedTools: promoting a turn that already
				// streamed tool calls into ErrEmptySuccess / ErrInlineAPIError would replay the
				// original prompt and re-run those side effects. Such turns are handled by the
				// in-place post-tool continuation below instead.
				if !hasExecutedTools && strings.TrimSpace(res.Text) == "" && res.StopReason != "max_cost_usd" && res.StopReason != "quota_exceeded" {
					perr = ErrEmptySuccess
				} else if !hasExecutedTools {
					if tok, poisoned := DetectInlineAPIError(res.Text); poisoned {
						perr = fmt.Errorf("%w: matched %q", ErrInlineAPIError, tok)
					}
				}
			}
			if perr != nil {
				if eerr := execCtxErr(); eerr != nil {
					serr := m.detachOrCancelDriver(ms, drv, acpSID)
					return buildErrResult(res), errors.Join(eerr, serr)
				}

				if m.quota != nil && isRuntimeQuotaOr429Err(perr, res.Text) {
					// noFallbackReplay is latched right after drv.Prompt whenever this candidate
					// already executed side-effecting tool calls. In that case we must neither
					// advance to a fallback candidate nor retry the turn on a fresh session, but
					// the session is still owed the full runtime-429 cleanup below.
					if hasNextFallback || noFallbackReplay {
						if noFallbackReplay {
							// Queued mid-turn steers must not be replayed on a fresh session.
							m.discardSteersForTurn(execCtx, ms, cfg, acpSID)
						} else {
							m.preserveSteersForRetry(execCtx, ms, cfg, acpSID)
						}
						m.closePoisonedDriver(execCtx, ms, drv)
						if isSubproc {
							if activePermit != nil {
								activePermit.release(m)
								activePermit = nil
							} else if borrowedAdopted {
								m.releaseAdoptedPinPermit(ms, drv)
								borrowedAdopted = false
							}
						}
						if inv, ok := m.quota.(quota.CacheInvalidator); ok {
							inv.InvalidateCache()
						}
						st, checkErr := m.quota.CheckBeforeTurn(execCtx, cfg.EngineID, cfg.ModelID)
						if eerr := execCtxErr(); eerr != nil {
							return buildErrResult(res), eerr
						}
						if checkErr == nil {
							bucket := strings.TrimSpace(st.Bucket)
							if bucket == "" {
								bucket = cfg.EngineID
							}
							m.quota.Record429(bucket)
						}
						lastErr = perr
						break
					}
					// Belt-and-braces guard: the branch above already returns for any candidate
					// that executed side-effecting tool calls (noFallbackReplay), so a quota wait
					// plus fresh-session retry can only happen when replaying is side-effect free.
					if quotaWaitRetries < 5 && !noFallbackReplay && res.ToolCalls == 0 {
						midWaitOpts := m.buildQuotaWaitOptionsFor(cfg.SessionID, req.TurnSeq, cfg.EngineID, cfg.ModelID, cfg.Ephemeral)
						if midWaitOpts.WaitOnExhaustion {
							m.preserveSteersForRetry(execCtx, ms, cfg, acpSID)
							m.closePoisonedDriver(execCtx, ms, drv)
							if isSubproc {
								if activePermit != nil {
									activePermit.release(m)
									activePermit = nil
								} else if borrowedAdopted {
									m.releaseAdoptedPinPermit(ms, drv)
									borrowedAdopted = false
								}
							}

							if inv, ok := m.quota.(quota.CacheInvalidator); ok {
								inv.InvalidateCache()
							}
							st, checkErr := m.quota.CheckBeforeTurn(execCtx, cfg.EngineID, cfg.ModelID)
							if eerr := execCtxErr(); eerr != nil {
								return buildErrResult(res), eerr
							}
							if checkErr == nil {
								bucket := strings.TrimSpace(st.Bucket)
								if bucket == "" {
									bucket = cfg.EngineID
								}
								m.quota.Record429(bucket)
							}
							if _, qerr := quota.WaitUntilAvailable(execCtx, m.quota, cfg.EngineID, cfg.ModelID, midWaitOpts); qerr != nil {
								if eerr := execCtxErr(); eerr != nil {
									return buildErrResult(res), eerr
								}
								return buildErrResult(res), qerr
							}
							if eerr := execCtxErr(); eerr != nil {
								return buildErrResult(res), eerr
							}
							if isSubproc {
								reacq, aerr := m.acquireSubprocessPermitHandle(execCtx, cfg.SubprocessDepth, cfg.SubprocessLane)
								if aerr != nil {
									if eerr := execCtxErr(); eerr != nil {
										return buildErrResult(res), eerr
									}
									if hasNextFallback {
										lastErr = aerr
										break
									}
									return buildErrResult(res), aerr
								}
								activePermit = reacq
							}
							quotaWaitRetries++
							retries++
							replayPrefix = m.prepareReplay(execCtx, ms, cfg, req)
							continue
						}
					}
				}

				if isRetryableTurnErr(perr) {
					// Steers are only preserved when the turn may be replayed on this candidate
					// or a fallback one; after side-effecting tool calls (noFallbackReplay) the
					// queued steers must be discarded instead of being delivered twice.
					if !noFallbackReplay && (candNonQuotaRetries == 0 || hasNextFallback) {
						m.preserveSteersForRetry(execCtx, ms, cfg, acpSID)
					} else {
						m.discardSteersForTurn(execCtx, ms, cfg, acpSID)
					}
					m.closePoisonedDriver(execCtx, ms, drv)
				} else {
					if serr := m.detachOrCancelDriver(ms, drv, acpSID); serr != nil {
						perr = errors.Join(perr, serr)
					}
				}

				lastErr = perr
				// Same-candidate retry (ErrWorkerCrashed, RPC -32603, HTTP 5xx/disconnect, 429
				// without a quota guard) replays the prompt on a fresh session, so it is
				// forbidden once this turn already executed side-effecting tool calls.
				if !noFallbackReplay && candNonQuotaRetries == 0 && isRetryableTurnErr(perr) {
					if isSubproc && activePermit == nil && borrowedAdopted {
						reacq, aerr := m.acquireSubprocessPermitHandle(execCtx, cfg.SubprocessDepth, cfg.SubprocessLane)
						if aerr != nil {
							if eerr := execCtxErr(); eerr != nil {
								return buildErrResult(res), eerr
							}
							if hasNextFallback {
								lastErr = aerr
								break
							}
							return buildErrResult(res), aerr
						}
						activePermit = reacq
						borrowedAdopted = false
					}
					candNonQuotaRetries++
					nonQuotaRetries++
					retries++
					replayPrefix = m.prepareReplay(execCtx, ms, cfg, req)
					continue
				}
				break
			}

			ms.mu.Lock()
			if ms.activeTurn != nil && res.Text != "" && res.Text == ms.activeTurn.rawText.String() && ms.activeTurn.text.Len() > 0 {
				res.Text = ms.activeTurn.text.String()
			}
			ms.mu.Unlock()

			// Bounded in-place auto-continuation: a live subprocess ACP engine (for example
			// agy-acp aborting on a transient HTTP 404 NOT_FOUND in the middle of a tool loop,
			// or rendering "Agent execution terminated due to error." as an assistant message
			// chunk after tool calls) can end a turn with perr == nil after executing tool
			// calls. Instead of returning a silent empty success or surfacing a transient
			// banner as the final answer, issue a bounded set of recovery prompts on the SAME
			// live session. The original user prompt is never replayed and the driver is never
			// closed before the continuation.
			contFailed := false
			if execCtxErr() == nil {
				activeToolCount := m.activeTurnToolCallCount(ms)
				postToolText, postToolByteStart, hasPostToolBoundary := m.activeTurnPostToolText(ms)
				decision := evaluatePostToolContinuation(cfg, acpSID, res, activeToolCount, postToolText, postToolByteStart, hasPostToolBoundary, m.sessionLastToolName(ms))
				// Error-recovery state is sticky across continuation attempts: an attempt that
				// returns empty text or another transient banner must never downgrade the
				// bounded error-recovery budget to the single empty-text continuation, and must
				// never clear the error-recovery flag that decides the exhaustion failure.
				inErrorRecovery := decision.IsErrorRecovery
				maxAttempts := decision.MaxAttempts
				if inErrorRecovery && maxAttempts < maxErrorPostToolContinuations {
					maxAttempts = maxErrorPostToolContinuations
				}
				lastErrorReason := decision.Reason
				recovered := false
				// pendingErrorContinuation marks a synthetic error-recovery decision that the
				// continuation tail set explicitly (a transient banner, an explicit error stop
				// reason, or empty text inside error recovery). Pre-tool prose that survives a
				// banner rollback must never let a stale re-evaluation short-circuit attempt 2.
				pendingErrorContinuation := false
				for attempt := 0; attempt < maxAttempts; attempt++ {
					if !decision.Continue {
						break
					}
					if eerr := execCtxErr(); eerr != nil {
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						return buildErrResult(res), errors.Join(eerr, serr)
					}
					waitDur := emptyPostToolContinuationBackoff * time.Duration(attempt+1)
					skipBackoff := false
					if dl, ok := execCtx.Deadline(); ok && time.Until(dl) <= 5*time.Second {
						skipBackoff = true
					}
					if !skipBackoff {
						select {
						case <-m.clock.After(waitDur):
						case <-execCtx.Done():
						}
					}
					// Re-check the execution context immediately after the wait: a turn that
					// timed out or was canceled must abort without logging a spurious recovery
					// warning or issuing a prompt.
					if eerr := execCtxErr(); eerr != nil {
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						return buildErrResult(res), errors.Join(eerr, serr)
					}
					// Re-snapshot assistant text that streamed while waiting: the driver-reported
					// snapshot is stale, and a delayed stream is exactly the natural recovery that
					// must never be continued (or failed) on a stale verdict.
					ms.mu.Lock()
					if ms.activeTurn != nil && ms.activeTurn.text.Len() > len(res.Text) {
						res.Text = ms.activeTurn.text.String()
					}
					ms.mu.Unlock()
					// Re-snapshot the live post-tool boundary and re-evaluate the decision after
					// the backoff wait: assistant text that streamed while waiting must neither
					// be truncated nor continued on a stale boundary, and a recovery class that
					// became visible during the wait must be honoured.
					activeToolCount = m.activeTurnToolCallCount(ms)
					postToolText, postToolByteStart, hasPostToolBoundary = m.activeTurnPostToolText(ms)
					freshDecision := evaluatePostToolContinuation(cfg, acpSID, res, activeToolCount, postToolText, postToolByteStart, hasPostToolBoundary, m.sessionLastToolName(ms))
					if freshDecision.Continue {
						decision = freshDecision
					} else if !pendingErrorContinuation {
						// A decision re-evaluated on the fresh boundary may no longer need a
						// continuation (delayed streamed text proved the turn recovered): never
						// issue a prompt on a stale verdict, and never let a natural recovery fall
						// into an exhausted failure.
						recovered = true
						break
					}
					if decision.IsErrorRecovery {
						inErrorRecovery = true
						lastErrorReason = decision.Reason
						if maxAttempts < maxErrorPostToolContinuations {
							maxAttempts = maxErrorPostToolContinuations
						}
					}
					effectiveTools := res.ToolCalls
					if effectiveTools <= 0 {
						effectiveTools = activeToolCount
					}
					log.Printf("acp: session %s ended after %d tool calls (stop_reason=%q, reason=%s); issuing in-place recovery continuation %d/%d",
						cfg.SessionID, effectiveTools, res.StopReason, decision.Reason, attempt+1, maxAttempts)
					if m.bus != nil {
						m.bus.PublishEphemeral(notify.Event{
							SessionID: cfg.SessionID,
							Kind:      "warning",
							Summary: fmt.Sprintf("engine ended after %d tool calls (stop_reason=%q, reason=%s); issuing in-place recovery continuation %d/%d",
								effectiveTools, res.StopReason, decision.Reason, attempt+1, maxAttempts),
							CreatedAt: m.clock.Now().Unix(),
						})
					}
					nowMS := m.clock.Now().UnixMilli()
					needSep := false
					pendingSep := false
					preFollowTextLen := 0
					preFollowRawLen := 0
					preFollowToolCount := 0
					ms.mu.Lock()
					if decision.StripBanner {
						// Drop the transient error banner before continuing so it can never be
						// merged into the final answer or re-injected by the rawText comparison.
						// The rolled-back active turn text is the authoritative clean prefix: it
						// still carries any pre-tool streamed prose even when the driver-reported
						// text was purely the banner or drifted from the stream.
						cleanActiveText := ""
						if ms.activeTurn != nil {
							if hasPostToolBoundary && ms.activeTurn.rollbackPostToolText(postToolByteStart) {
								cleanActiveText = ms.activeTurn.text.String()
							} else if !hasPostToolBoundary {
								ms.activeTurn.text.Reset()
								ms.activeTurn.rawText.Reset()
							}
						}
						res.Text = cleanPostToolBannerPrefix(res.Text, postToolText, cleanActiveText, hasPostToolBoundary)
					}
					needSep = res.Text != "" && !strings.HasSuffix(res.Text, "\n\n")
					if ms.activeTurn != nil {
						if ms.activeTurn.text.Len() == 0 && res.Text != "" {
							ms.activeTurn.text.WriteString(res.Text)
						}
						if needSep && !strings.HasSuffix(ms.activeTurn.text.String(), "\n\n") {
							ms.activeTurn.closeThinkingSpan(nowMS)
							ms.activeTurn.phase = "streaming"
							stepID, textOffset := ms.activeTurn.appendSeparator("\n\n")
							ms.activeTurn.updateSeq++
							pendingSep = true
							m.publishStreamDeltaChecked(cfg.SessionID, ms.activeTurn.turnSeq, cfg.Ephemeral, StreamDeltaPayload{
								UpdateSeq:  ms.activeTurn.updateSeq,
								DeltaKind:  "text_delta",
								Phase:      ms.activeTurn.phase,
								Text:       "\n\n",
								ThinkingMS: ms.activeTurn.currentThinkingMS(nowMS),
								StepID:     stepID,
								TextOffset: textOffset,
								TSMS:       nowMS,
							})
						}
						preFollowTextLen = ms.activeTurn.text.Len()
						preFollowRawLen = ms.activeTurn.rawText.Len()
						preFollowToolCount = len(ms.activeTurn.tools)
					}
					ms.mu.Unlock()

					contBlocks := []PromptContentBlock{{
						Type: "text",
						Text: emptyPostToolContinuationPrompt,
					}}
					cres, cerr := drv.Prompt(execCtx, acpSID, contBlocks)
					if cerr != nil {
						// A failed continuation must surface as a real turn failure: keep the
						// partial telemetry, undo the speculative separator, and route through the
						// candidate-loop error exit so the session is marked errored instead of
						// silently reporting an empty success.
						res.ToolCalls += cres.ToolCalls
						if cres.Usage != nil {
							res.Usage = cres.Usage
						}
						m.rollbackPendingSep(ms, pendingSep, res.Text)
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						if eerr := execCtxErr(); eerr != nil {
							return buildErrResult(res), errors.Join(eerr, serr)
						}
						noFallbackReplay = true
						lastPromptRes = res
						lastErr = errors.Join(cerr, serr)
						contFailed = true
						break
					}
					// Account for the continuation first: its tool calls, its usage, and always
					// its stop reason (even when empty) so a stale error stop reason never
					// lingers on a turn the continuation recovered.
					res.ToolCalls += cres.ToolCalls
					if cres.Usage != nil {
						res.Usage = cres.Usage
					}
					res.StopReason = cres.StopReason
					if isSubproc {
						m.recordPlanBlockFallback(ms, req.SessionID, cres.Text)
					}
					// Isolate this continuation's OWN output: the newly streamed slice when the
					// driver echoed the raw streamed text, otherwise the driver-reported text.
					contText := cres.Text
					ms.mu.Lock()
					if ms.activeTurn != nil {
						curText := ms.activeTurn.text.String()
						curRaw := ms.activeTurn.rawText.String()
						if preFollowTextLen <= len(curText) && preFollowRawLen <= len(curRaw) {
							streamedText := curText[preFollowTextLen:]
							streamedRaw := curRaw[preFollowRawLen:]
							if streamedText != "" && cres.Text == streamedRaw {
								contText = streamedText
							}
						}
					}
					ms.mu.Unlock()
					// A continuation that ran its own tool call can only emit a banner after that
					// tool step: its pre-tool prose is legitimate answer text. Without a new tool
					// step the whole continuation output is the banner candidate. The decision is
					// made on the tool-call count delta (not on the post-tool boundary alone) so
					// that a continuation which streamed NO new tool keeps contText as its banner
					// candidate even when preFollowTextLen == 0 or needSep == false, and so that a
					// continuation which DID stream a new tool but reported its text only through
					// the non-streamed cres.Text is never clobbered to an empty candidate.
					afterPostToolText, afterPostToolByteStart, _ := m.activeTurnPostToolText(ms)
					afterToolCount := m.activeTurnToolCallCount(ms)
					contRanTools := afterToolCount > preFollowToolCount
					contBannerCandidate := contText
					if contRanTools && (afterPostToolText != "" || afterPostToolByteStart > preFollowTextLen) {
						contBannerCandidate = afterPostToolText
					}
					if isTerminalNonRecoverableStopReason(cres.StopReason) {
						// A deliberate terminal stop (cost cap, quota, cancel, tool-step cap,
						// loop guard, deadline wrap-up, refusal) during recovery is the engine's
						// final word: keep whatever usable text it produced and stop cleanly
						// instead of failing the turn as exhausted.
						if strings.TrimSpace(contText) != "" {
							ms.mu.Lock()
							res.Text = mergeContinuationTextInto(ms, res.Text, contText, needSep, preFollowTextLen, nowMS)
							ms.mu.Unlock()
						} else {
							m.rollbackPendingSep(ms, pendingSep, res.Text)
						}
						pendingSep = false
						recovered = true
						break
					}
					if isPermanentInlinePostToolBanner(contBannerCandidate) {
						// A permanent banner (quota/credits, authentication, permission, or a
						// 400/401/403/429/CANCELLED/FAILED_PRECONDITION client error) surfaced on
						// the continuation: retrying can never help, so strip it and fail the turn.
						// This holds even when the continuation was originally triggered by an
						// empty_text decision (not an error recovery): otherwise the turn would
						// return err == nil with empty text and hide a real authentication/quota
						// failure behind a silent success.
						res.Text = m.rollbackContinuationBanner(ms, res.Text, needSep, pendingSep, preFollowTextLen, contRanTools, afterPostToolByteStart, nowMS)
						pendingSep = false
						inErrorRecovery = true
						recovered = false
						lastErrorReason = scrubEngineFailureReason(contBannerCandidate)
						break
					}
					if contBannerReason, contHasBanner := isRecoverableInlinePostToolBanner(contBannerCandidate); contHasBanner {
						// The continuation emitted another transient banner. Strip it so it is
						// never merged into the final answer, keep the error-recovery budget, and
						// spend another attempt (the loop bound stops us once it is exhausted).
						res.Text = m.rollbackContinuationBanner(ms, res.Text, needSep, pendingSep, preFollowTextLen, contRanTools, afterPostToolByteStart, nowMS)
						pendingSep = false
						inErrorRecovery = true
						lastErrorReason = contBannerReason
						if maxAttempts < maxErrorPostToolContinuations {
							maxAttempts = maxErrorPostToolContinuations
						}
						pendingErrorContinuation = true
						decision = postToolContinuationDecision{
							Continue:        true,
							MaxAttempts:     maxErrorPostToolContinuations,
							IsErrorRecovery: true,
							StripBanner:     false,
							Reason:          contBannerReason,
						}
						continue
					}
					if isExplicitErrorStopReason(cres.StopReason) {
						// The continuation itself ended with an explicit error stop reason: keep
						// any usable non-banner text and spend another recovery attempt.
						if strings.TrimSpace(contText) != "" {
							ms.mu.Lock()
							res.Text = mergeContinuationTextInto(ms, res.Text, contText, needSep, preFollowTextLen, nowMS)
							ms.mu.Unlock()
						} else {
							m.rollbackPendingSep(ms, pendingSep, res.Text)
						}
						pendingSep = false
						inErrorRecovery = true
						lastErrorReason = "stop_reason=" + cres.StopReason
						if maxAttempts < maxErrorPostToolContinuations {
							maxAttempts = maxErrorPostToolContinuations
						}
						pendingErrorContinuation = true
						decision = postToolContinuationDecision{
							Continue:        true,
							MaxAttempts:     maxErrorPostToolContinuations,
							IsErrorRecovery: true,
							StripBanner:     false,
							Reason:          lastErrorReason,
						}
						continue
					}
					if strings.TrimSpace(contText) == "" {
						m.rollbackPendingSep(ms, pendingSep, res.Text)
						pendingSep = false
						if inErrorRecovery {
							// Empty text on a recovery attempt keeps the error-recovery loop
							// alive: pre-tool prose in res.Text must never short-circuit attempt 2.
							pendingErrorContinuation = true
							decision = postToolContinuationDecision{
								Continue:        true,
								MaxAttempts:     maxErrorPostToolContinuations,
								IsErrorRecovery: true,
								StripBanner:     false,
								Reason:          lastErrorReason,
							}
							continue
						}
						// Initial silent empty completion stays bounded to a single attempt.
						break
					}
					// Usable non-banner text with a non-error stop reason: the engine recovered.
					ms.mu.Lock()
					res.Text = mergeContinuationTextInto(ms, res.Text, contText, needSep, preFollowTextLen, nowMS)
					ms.mu.Unlock()
					pendingSep = false
					recovered = true
					break
				}
				if !contFailed && inErrorRecovery && !recovered {
					// The recovery budget is exhausted while the turn still ends in an explicit
					// error stop reason, a transient inline error banner, or empty continuation
					// text. Never return that as a silent success: fail the turn through the
					// errored session cleanup path.
					serr := m.detachOrCancelDriver(ms, drv, acpSID)
					noFallbackReplay = true
					lastPromptRes = res
					lastErr = fmt.Errorf("acp: post-tool recovery continuation exhausted (%s)", lastErrorReason)
					if serr != nil {
						lastErr = errors.Join(lastErr, serr)
					}
					contFailed = true
				}
			}
			if contFailed {
				break
			}

			// Post-turn safety net: drain any steer messages that arrived after the last hook
			// invocation (or on an engine that did not fire PostInvocation/Stop) and deliver them
			// via an immediate follow-up session/prompt so nothing is stranded on disk.
			var unconsumedSteers []string
			const maxSteerFollowups = 5
			if cfg.EngineSpec.SupportsMidTurnSteer && cfg.SteerDir != "" && acpSID != "" && strings.TrimSpace(cfg.EngineSpec.Kind) != OpenAIHTTPDriverKind {
				closedSteerWindow := false
				pendingSep := false
				for i := 0; i < maxSteerFollowups; i++ {
					if eerr := execCtxErr(); eerr != nil {
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						return buildErrResult(res), errors.Join(eerr, serr)
					}
					ms.steerMu.Lock()
					leftover, derr := DrainSteerQueueForContinuation(execCtx, cfg.SteerDir, acpSID)
					if derr != nil {
						ms.acceptingSteer = false
						ms.steerMu.Unlock()
						closedSteerWindow = true
						if eerr := execCtxErr(); eerr != nil {
							serr := m.detachOrCancelDriver(ms, drv, acpSID)
							return buildErrResult(res), errors.Join(eerr, serr)
						}
						if m.bus != nil {
							m.bus.PublishEphemeral(notify.Event{
								SessionID: cfg.SessionID,
								Kind:      "warning",
								Summary:   derr.Error(),
								CreatedAt: m.clock.Now().Unix(),
							})
						}
						break
					}
					if len(leftover) == 0 {
						ms.acceptingSteer = false
						ms.steerMu.Unlock()
						closedSteerWindow = true
						break
					}
					for _, item := range leftover {
						if t := strings.TrimSpace(item); t != "" {
							ms.attemptSteers = append(ms.attemptSteers, t)
						}
					}
					ms.steerMu.Unlock()

					nowMS := m.clock.Now().UnixMilli()
					needSep := res.Text != "" && !strings.HasSuffix(res.Text, "\n\n")
					ms.mu.Lock()
					if ms.activeTurn != nil {
						if ms.activeTurn.text.Len() == 0 && res.Text != "" {
							ms.activeTurn.text.WriteString(res.Text)
						}
						if needSep && !strings.HasSuffix(ms.activeTurn.text.String(), "\n\n") {
							ms.activeTurn.closeThinkingSpan(nowMS)
							ms.activeTurn.phase = "streaming"
							stepID, textOffset := ms.activeTurn.appendSeparator("\n\n")
							ms.activeTurn.updateSeq++
							pendingSep = true
							m.publishStreamDeltaChecked(cfg.SessionID, ms.activeTurn.turnSeq, cfg.Ephemeral, StreamDeltaPayload{
								UpdateSeq:  ms.activeTurn.updateSeq,
								DeltaKind:  "text_delta",
								Phase:      ms.activeTurn.phase,
								Text:       "\n\n",
								ThinkingMS: ms.activeTurn.currentThinkingMS(nowMS),
								StepID:     stepID,
								TextOffset: textOffset,
								TSMS:       nowMS,
							})
						}
					}
					ms.mu.Unlock()
					m.RecordMidTurnSteer(cfg.SessionID, leftover...)

					ms.mu.Lock()
					preFollowTextLen := 0
					preFollowRawLen := 0
					if ms.activeTurn != nil {
						preFollowTextLen = ms.activeTurn.text.Len()
						preFollowRawLen = ms.activeTurn.rawText.Len()
					}
					ms.mu.Unlock()

					followBlocks := []PromptContentBlock{{
						Type: "text",
						Text: "[User mid-turn steer]: " + strings.Join(leftover, "\n"),
					}}
					fres, ferr := drv.Prompt(execCtx, acpSID, followBlocks)
					if ferr != nil {
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						if eerr := execCtxErr(); eerr != nil {
							return buildErrResult(res), errors.Join(eerr, serr)
						}
						return buildErrResult(res), errors.Join(ferr, serr)
					}
					if strings.TrimSpace(fres.Text) != "" {
						followText := fres.Text
						ms.mu.Lock()
						if ms.activeTurn != nil {
							curText := ms.activeTurn.text.String()
							curRaw := ms.activeTurn.rawText.String()
							if preFollowTextLen <= len(curText) && preFollowRawLen <= len(curRaw) {
								streamedFollowText := curText[preFollowTextLen:]
								streamedFollowRaw := curRaw[preFollowRawLen:]
								if streamedFollowText != "" && fres.Text == streamedFollowRaw {
									followText = streamedFollowText
								}
							}
						}
						if needSep {
							res.Text = res.Text + "\n\n" + followText
						} else {
							res.Text = res.Text + followText
						}
						pendingSep = false
						if ms.activeTurn != nil {
							if ms.activeTurn.text.Len() == preFollowTextLen {
								ms.activeTurn.text.WriteString(followText)
							} else if ms.activeTurn.text.String() != res.Text {
								ms.activeTurn.text.Reset()
								ms.activeTurn.text.WriteString(res.Text)
							}
						}
						ms.mu.Unlock()
					}
					res.ToolCalls += fres.ToolCalls
					if fres.Usage != nil {
						res.Usage = fres.Usage
					}
					if fres.StopReason != "" {
						res.StopReason = fres.StopReason
					}
				}
				if pendingSep {
					ms.mu.Lock()
					if ms.activeTurn != nil {
						if !ms.activeTurn.rollbackSeparator("\n\n") && ms.activeTurn.text.String() != res.Text {
							ms.activeTurn.text.Reset()
							ms.activeTurn.text.WriteString(res.Text)
							maxOff := utf16Len(res.Text)
							for si := range ms.activeTurn.steps {
								if ms.activeTurn.steps[si].Kind == "steer" && ms.activeTurn.steps[si].TextOffset > maxOff {
									ms.activeTurn.steps[si].TextOffset = maxOff
								}
							}
						}
					}
					ms.mu.Unlock()
				}
				if !closedSteerWindow {
					ms.steerMu.Lock()
					ms.acceptingSteer = false
					// Only continuation-eligible steers may surface as unconsumed: ephemeral
					// wrap-up steers (NoContinueOnStop) are discarded here instead of leaking
					// into UnconsumedSteers.
					remaining, derr := DrainSteerQueueForContinuation(context.WithoutCancel(turnCtx), cfg.SteerDir, acpSID)
					ms.steerMu.Unlock()
					if derr != nil {
						if m.bus != nil {
							m.bus.PublishEphemeral(notify.Event{
								SessionID: cfg.SessionID,
								Kind:      "warning",
								Summary:   derr.Error(),
								CreatedAt: m.clock.Now().Unix(),
							})
						}
					} else if len(remaining) > 0 {
						unconsumedSteers = remaining
					}
				}
			} else {
				ms.steerMu.Lock()
				ms.acceptingSteer = false
				if drainer, ok := drv.(pendingSteerDrainer); ok && acpSID != "" {
					if remaining := drainer.DrainPendingSteers(acpSID); len(remaining) > 0 {
						unconsumedSteers = remaining
					}
				}
				ms.steerMu.Unlock()
			}

			assistantText := res.Text
			ms.mu.Lock()
			if ms.activeTurn != nil && assistantText != "" && assistantText == ms.activeTurn.rawText.String() && ms.activeTurn.text.Len() > 0 {
				assistantText = ms.activeTurn.text.String()
			}
			unattendedNow := ms.cfg.UnattendedMode
			ms.mu.Unlock()
			var decisions []AutonomousDecision
			var decErrs []string
			if unattendedNow {
				decisions, decErrs = ParseAutonomousDecisions(assistantText)
			}
			preMiddlewareText := assistantText
			if m.middleware != nil {
				var merr error
				assistantText, merr = m.middleware.RunPostResponse(execCtx, cfg.Profile.WorkflowPolicy.Middleware, MiddlewareContext{
					SessionID: cfg.SessionID,
					TurnSeq:   req.TurnSeq,
					RoleID:    string(cfg.RoleID),
					ModelID:   cfg.ModelID,
				}, assistantText)
				if merr != nil {
					if eerr := execCtxErr(); eerr != nil {
						return buildErrResult(res), eerr
					}
					return buildErrResult(res), merr
				}
			}
			rewritten := assistantText != preMiddlewareText
			if eerr := execCtxErr(); eerr != nil {
				return buildErrResult(res), eerr
			}
			if m.store != nil && !cfg.Ephemeral && len(decisions) > 0 {
				decJSON, merr := json.Marshal(decisions)
				if merr != nil {
					return buildErrResult(res), fmt.Errorf("acp: marshal autonomous decisions: %w", merr)
				}
				if uerr := m.store.UpsertCheckpointAutonomousDecisions(turnCtx, cfg.SessionID, req.TurnSeq, req.UserPrompt, string(decJSON), m.clock.Now().Unix()); uerr != nil && !errors.Is(uerr, db.ErrSessionNotFound) {
					return buildErrResult(res), fmt.Errorf("acp: persist autonomous decisions: %w", uerr)
				}
			}
			ms.mu.Lock()
			ms.history = append(ms.history, TurnRecord{
				TurnSeq:    req.TurnSeq,
				UserPrompt: req.UserPrompt,
				Assistant:  assistantText,
			})
			ms.mu.Unlock()
			ms.replanTracker.Reset()
			if !cfg.Ephemeral {
				m.persistTurnToolOutcomes(turnCtx, ms, cfg, req.TurnSeq)
			}
			trace := m.finalizeTurnTrace(ms, assistantText, res.Usage, rewritten)
			if trace != nil {
				recordTurnContextPressure(ms, acpSID, trace.ContextPct)
			}
			if cfg.PinOnTurnEnd && drv != nil {
				m.pinTurnEndDriver(ms, drv, activePermit)
				activePermit = nil
			}
			effUsed := cfg.Effort
			if candEffortOverride != "" {
				effUsed = candEffortOverride
			}
			return TurnResult{
				SessionID:           cfg.SessionID,
				EngineID:            cfg.EngineID,
				ModelID:             cfg.ModelID,
				Effort:              effUsed,
				FallbackIndex:       candIdx,
				FallbackReason:      fallbackReason,
				ACPSessionID:        acpSID,
				FrozenPrefixSHA256:  prefixSHA,
				AssistantText:       assistantText,
				ToolCalls:           res.ToolCalls,
				StopReason:          res.StopReason,
				Retries:             retries,
				AutonomousDecisions: decisions,
				DecisionErrors:      decErrs,
				PromptSent:          fullPrompt,
				StateDeltaAppended:  stateDeltaAppended,
				Trace:               trace,
				UnconsumedSteers:    unconsumedSteers,
			}, nil
		}

		// Inner candidate loop exited with an error. Release any permit and execution timer
		// before trying the next fallback.
		eerr := execCtxErr()
		clearExecCancel()
		if activePermit != nil {
			activePermit.release(m)
			activePermit = nil
		}
		if eerr != nil {
			return buildErrResult(lastPromptRes), eerr
		}
		if hasNextFallback && lastErr != nil && !noFallbackReplay {
			ms.mu.Lock()
			ms.turnDeadline = time.Time{}
			ms.mu.Unlock()
			fallbackReason = lastErr.Error()
			continue
		}
		break
	}

	if turnCtx.Err() != nil {
		return buildErrResult(lastPromptRes), turnCtx.Err()
	}
	if errors.Is(lastErr, context.Canceled) {
		return buildErrResult(lastPromptRes), lastErr
	}
	// Transition session to errored only on non-canceled failure while still active.
	ms.mu.Lock()
	if ms.driver == nil {
		ms.acpSessionID = ""
		ms.frozenPrefixSHA256 = ""
	}
	ms.mu.Unlock()
	if m.store != nil && !primaryCfg.Ephemeral {
		if turnCtx.Err() != nil {
			return buildErrResult(lastPromptRes), turnCtx.Err()
		}
		if errors.Is(lastErr, context.Canceled) {
			return buildErrResult(lastPromptRes), lastErr
		}
		dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
		defer dbCancel()
		if _, uerr := m.store.Writer().ExecContext(dbCtx,
			`UPDATE sessions
			SET attention_state = CASE WHEN source = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '' THEN attention_state ELSE 'errored' END,
			    attention_summary = CASE WHEN source = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '' THEN attention_summary ELSE ? END,
			    acp_session_ref = NULL,
			    frozen_prefix_sha256 = NULL,
			    updated_at = ?
			WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
			lastErr.Error(), m.clock.Now().Unix(), primaryCfg.SessionID,
		); uerr != nil {
			return TurnResult{SessionID: req.SessionID}, errors.Join(lastErr, fmt.Errorf("acp: mark session errored: %w", uerr))
		}
	}
	if nonQuotaRetries > 0 {
		return buildErrResult(lastPromptRes), fmt.Errorf("%w: %w", ErrRetryLimitReached, lastErr)
	}
	return buildErrResult(lastPromptRes), lastErr
}

func (m *WorkerManager) recordFallbackActivation(ctx context.Context, primaryCfg SessionConfig, turnSeq int, fromCfg, toCfg SessionConfig, fallbackIdx int, reason string) {
	if m == nil {
		return
	}
	trimmedReason := strings.TrimSpace(reason)
	if len(trimmedReason) > 240 {
		trimmedReason = procutil.TruncateUTF8Bytes(trimmedReason, 240)
	}
	target := toCfg.ModelID
	if toCfg.EngineID != "" {
		target = toCfg.EngineID + "/" + toCfg.ModelID
	}
	if toCfg.Effort != "" {
		target += " (" + toCfg.Effort + ")"
	}
	from := fromCfg.ModelID
	if fromCfg.EngineID != "" {
		from = fromCfg.EngineID + "/" + fromCfg.ModelID
	}
	summary := fmt.Sprintf("Model fallback #%d: %s -> %s", fallbackIdx, from, target)
	if trimmedReason != "" {
		summary += " (" + trimmedReason + ")"
	}
	summary = procutil.TruncateUTF8Bytes(summary, db.MaxEventSummaryBytes)
	nowUnix := time.Now().Unix()
	if m.clock != nil {
		nowUnix = m.clock.Now().Unix()
	}
	var seq int64
	if m.store != nil && !primaryCfg.Ephemeral {
		insertedSeq, err := m.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   primaryCfg.SessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: summary,
			CreatedAt:   nowUnix,
		})
		if err != nil {
			log.Printf("acp: record fallback activation event for %s: %v", primaryCfg.SessionID, err)
		} else {
			seq = insertedSeq
		}
	}
	if m.bus != nil {
		m.bus.Publish(notify.Event{
			Seq:       seq,
			SessionID: primaryCfg.SessionID,
			TurnSeq:   turnSeq,
			Layer:     1,
			Kind:      "state_delta",
			Summary:   summary,
			CreatedAt: nowUnix,
		})
	}
}

func (m *WorkerManager) buildQuotaWaitOptionsFor(sessionID string, turnSeq int, engineID, modelID string, ephemeral bool) quota.WaitOptions {
	var lastResetKey string
	opts := quota.WaitOptions{
		WaitOnExhaustion: m.quotaWait.WaitOnExhaustion,
		PollInterval:     time.Duration(m.quotaWait.WaitPollIntervalS) * time.Second,
		MaxWait:          time.Duration(m.quotaWait.MaxWaitS) * time.Second,
		Clock:            m.clock,
		Sleep:            m.quotaWaitSleep,
		OnWait: func(st quota.Status, nextCheck time.Time, attempt int) {
			if ephemeral {
				return
			}
			if m.quotaWaitCallback != nil {
				m.quotaWaitCallback(sessionID, st, nextCheck, attempt)
			}
			if m.bus == nil {
				return
			}
			resetKey := ""
			if st.ResetAt != nil {
				resetKey = st.ResetAt.UTC().Format(time.RFC3339)
			}
			if attempt == 1 || resetKey != lastResetKey {
				lastResetKey = resetKey
				bucket := strings.TrimSpace(st.Bucket)
				if bucket == "" {
					bucket = "quota"
				}
				var summary string
				if resetKey != "" {
					summary = fmt.Sprintf("waiting for quota recovery (%s; reset at %s)", bucket, resetKey)
				} else {
					summary = fmt.Sprintf("waiting for quota recovery (%s; next check at %s)", bucket, nextCheck.UTC().Format(time.RFC3339))
				}
				summary = procutil.TruncateUTF8Bytes(summary, db.MaxEventSummaryBytes)
				nowUnix := time.Now().Unix()
				if m.clock != nil {
					nowUnix = m.clock.Now().Unix()
				}
				m.bus.Publish(notify.Event{
					SessionID: sessionID,
					TurnSeq:   turnSeq,
					Layer:     1,
					Kind:      "status",
					Summary:   summary,
					CreatedAt: nowUnix,
				})
			}
		},
	}
	if insp, ok := m.quota.(quota.BucketPolicyInspector); ok {
		if pol, found := insp.InspectBucketPolicy(engineID, modelID); found {
			opts.WaitOnExhaustion = pol.WaitOnExhaustion
		}
	}
	return opts
}

// discardSteersForTurn closes the mid-turn steer window and drops any queued steers
// without preserving them for a retry, because the turn must never be replayed.
func (m *WorkerManager) discardSteersForTurn(turnCtx context.Context, ms *managedSession, cfg SessionConfig, acpSID string) {
	ms.steerMu.Lock()
	ms.acceptingSteer = false
	cerr := CleanupSteerQueueOnly(context.WithoutCancel(turnCtx), cfg.RuntimeDir, cfg.SteerDir, acpSID)
	ms.steerMu.Unlock()
	if cerr != nil && m.bus != nil {
		m.bus.PublishEphemeral(notify.Event{
			SessionID: cfg.SessionID,
			Kind:      "warning",
			Summary:   cerr.Error(),
			CreatedAt: m.clock.Now().Unix(),
		})
	}
}

func (m *WorkerManager) preserveSteersForRetry(turnCtx context.Context, ms *managedSession, cfg SessionConfig, acpSID string) {
	var traceSteers []string
	ms.mu.Lock()
	if ms.activeTurn != nil {
		for _, step := range ms.activeTurn.steps {
			if step.Kind == "steer" {
				if t := strings.TrimSpace(step.Text); t != "" {
					traceSteers = append(traceSteers, t)
				}
			}
		}
	}
	ms.mu.Unlock()

	ms.steerMu.Lock()
	ms.acceptingSteer = false
	if len(traceSteers) > len(ms.attemptSteers) {
		prefixMatch := true
		for i := range ms.attemptSteers {
			if traceSteers[i] != ms.attemptSteers[i] {
				prefixMatch = false
				break
			}
		}
		if prefixMatch {
			ms.attemptSteers = append(ms.attemptSteers, traceSteers[len(ms.attemptSteers):]...)
		} else if len(ms.attemptSteers) == 0 {
			ms.attemptSteers = append(ms.attemptSteers, traceSteers...)
		}
	}
	var drainErr error
	if cfg.EngineSpec.SupportsMidTurnSteer && cfg.SteerDir != "" && acpSID != "" && strings.TrimSpace(cfg.EngineSpec.Kind) != OpenAIHTTPDriverKind {
		var undrained []string
		undrained, drainErr = DrainSteerQueueForContinuation(context.WithoutCancel(turnCtx), cfg.SteerDir, acpSID)
		for _, item := range undrained {
			if t := strings.TrimSpace(item); t != "" {
				ms.attemptSteers = append(ms.attemptSteers, t)
			}
		}
	}
	ms.steerMu.Unlock()
	if drainErr != nil && m.bus != nil {
		m.bus.PublishEphemeral(notify.Event{
			SessionID: cfg.SessionID,
			Kind:      "warning",
			Summary:   drainErr.Error(),
			CreatedAt: m.clock.Now().Unix(),
		})
	}
}

func (m *WorkerManager) closePoisonedDriver(turnCtx context.Context, ms *managedSession, drv EngineDriver) {
	// Poisoned/crashed driver: detach all sessions sharing drv and close immediately.
	var detached []detachedSession
	var otherSessions []*managedSession
	var toRelease []*subprocPermit
	hadBound := false
	m.mu.Lock()
	for _, other := range m.sessions {
		if other == nil {
			continue
		}
		other.mu.Lock()
		if other.driver == drv {
			hadBound = true
			if other != ms {
				otherSessions = append(otherSessions, other)
				detached = append(detached, detachedSession{
					runtimeDir:   other.cfg.RuntimeDir,
					steerDir:     other.cfg.SteerDir,
					sessionID:    other.cfg.SessionID,
					acpSessionID: other.acpSessionID,
				})
			}
			m.clearReviewerPinLocked(other)
			other.driver = nil
			other.acpSessionID = ""
		}
		if other.turnEndPinDrv == drv && (other.turnEndPinned || other.turnEndPermit != nil) {
			if p := m.clearTurnEndPinLocked(other); p != nil {
				toRelease = append(toRelease, p)
			}
		}
		if other.adoptedPinDrv == drv && (other.adoptedPinCount > 0 || other.adoptedPinPermit != nil) {
			if p := m.clearAdoptedPinLocked(other); p != nil {
				toRelease = append(toRelease, p)
			}
		}
		if other.spawnedPermit != nil && other.spawnedPermitDrv == drv {
			toRelease = append(toRelease, other.spawnedPermit)
			other.spawnedPermit = nil
			other.spawnedPermitDrv = nil
			other.spawnedAttached = false
		}
		other.mu.Unlock()
	}
	delete(m.driverRefs, drv)
	capVal := m.subprocessCapLocked()
	m.mu.Unlock()
	for _, other := range otherSessions {
		other.steerMu.Lock()
		other.acceptingSteer = false
		other.steerMu.Unlock()
	}
	drv.Close()
	for _, p := range toRelease {
		p.releaseWithCap(capVal)
	}
	if hadBound {
		m.publishWorkersUpdated()
	}
	m.cleanupDetached(turnCtx, detached)
}

func isRuntimeQuotaOr429Err(err error, respText string) bool {
	needles := []string{
		"429",
		"resource_exhausted",
		"rate_limit_error",
		"quota exceeded",
		"quota_exhausted",
	}
	matches := func(s string) bool {
		if s == "" {
			return false
		}
		low := strings.ToLower(s)
		for _, needle := range needles {
			if strings.Contains(low, needle) {
				return true
			}
		}
		return false
	}
	if err != nil && matches(err.Error()) {
		return true
	}
	return matches(respText)
}

func (m *WorkerManager) detachOrCancelDriver(ms *managedSession, drv EngineDriver, acpSID string) error {
	m.mu.Lock()
	ms.mu.Lock()
	cfg := ms.cfg
	if acpSID == "" {
		acpSID = ms.acpSessionID
	}
	detached := false
	if ms.driver == drv {
		ms.driver = nil
		ms.acpSessionID = ""
		detached = true
	}
	ms.mu.Unlock()
	refs, anyRunning := m.syncDriverRefsLocked(drv)
	shouldClose := detached && refs == 0 && !anyRunning
	m.mu.Unlock()

	var errs []error
	if detached && drv != nil {
		if shouldClose {
			drv.Close()
		} else if serr := drv.CancelSession(acpSID); serr != nil && !errors.Is(serr, ErrWorkerClosed) {
			errs = append(errs, serr)
		}
		m.publishWorkersUpdated()
	}
	ms.steerMu.Lock()
	ms.acceptingSteer = false
	if acpSID != "" {
		if cerr := CleanupSteerQueueOnly(context.Background(), cfg.RuntimeDir, cfg.SteerDir, acpSID); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	ms.steerMu.Unlock()
	return errors.Join(errs...)
}

func formatResponseLanguageBlock(lang string) string {
	return formatResponseLanguageBlockWithUI(lang, "")
}

func formatResponseLanguageBlockWithUI(agentLang, uiLang string) string {
	switch strings.TrimSpace(agentLang) {
	case "ja":
		return "<response-language>\nWrite final user-facing responses and user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in natural Japanese. Keep code, identifiers, node IDs, prompt_spec instructions, logs, commit messages, and other structured JSON fields in English unless asked otherwise.\n</response-language>"
	case "en":
		return "<response-language>\nWrite final user-facing responses and user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in clear, concise English.\n</response-language>"
	default:
		switch strings.TrimSpace(agentLang) {
		case "", "default":
		default:
			// Unknown non-empty agent language: fail closed instead of falling through to uiLang.
			return ""
		}
		switch strings.TrimSpace(uiLang) {
		case "ja":
			return "<response-language>\nWrite user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in natural Japanese.\n</response-language>"
		case "en":
			return "<response-language>\nWrite user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in clear, concise English.\n</response-language>"
		default:
			return ""
		}
	}
}

func formatSwarmReviewPolicyTag(base config.SwarmReviewPolicy, linked []ProjectSwarmReviewPolicy) string {
	baseText := fmt.Sprintf("plan_rounds=%s | impl_rounds=%s (stop early when 0 actionable findings remain)",
		config.FormatSwarmReviewRounds(base.PlanRounds),
		config.FormatSwarmReviewRounds(base.ImplRounds))
	if len(linked) == 0 {
		return "<swarm-review-policy>" + baseText + "</swarm-review-policy>"
	}
	seen := make(map[string]struct{}, len(linked))
	overrides := make([]ProjectSwarmReviewPolicy, 0, len(linked))
	for _, entry := range linked {
		pid := strings.TrimSpace(entry.ProjectID)
		if pid == "" || entry.Policy == base {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		overrides = append(overrides, ProjectSwarmReviewPolicy{
			ProjectID: pid,
			Policy:    entry.Policy,
		})
	}
	if len(overrides) == 0 {
		return "<swarm-review-policy>" + baseText + "</swarm-review-policy>"
	}
	sort.Slice(overrides, func(i, j int) bool {
		return overrides[i].ProjectID < overrides[j].ProjectID
	})
	var b strings.Builder
	b.WriteString("<swarm-review-policy>")
	b.WriteString(baseText)
	b.WriteString("; per-scope overrides: ")
	for i, ov := range overrides {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s(plan=%s,impl=%s)",
			ov.ProjectID,
			config.FormatSwarmReviewRounds(ov.Policy.PlanRounds),
			config.FormatSwarmReviewRounds(ov.Policy.ImplRounds))
	}
	b.WriteString("</swarm-review-policy>")
	return b.String()
}

func resolveReanchorVars(cfg SessionConfig, req TurnRequest) map[string]string {
	remaining := 3 - cfg.PolicyContext.ConsecutiveGateFailures
	if remaining < 0 {
		remaining = 0
	}
	vars := map[string]string{
		"project_monograms": "GN",
		"worktree_path":     "none",
		"target_paths":      "none",
		"gate_names":        "none",
		"remaining_strikes": strconv.Itoa(remaining),
	}
	if cfg.PolicyContext.PrimaryProjectID != nil && strings.TrimSpace(*cfg.PolicyContext.PrimaryProjectID) != "" {
		vars["project_monograms"] = strings.TrimSpace(*cfg.PolicyContext.PrimaryProjectID)
	}
	if strings.TrimSpace(cfg.WorktreePath) != "" {
		vars["worktree_path"] = strings.TrimSpace(cfg.WorktreePath)
	}
	if len(req.TouchedPaths) > 0 {
		var clean []string
		for _, p := range req.TouchedPaths {
			if tp := strings.TrimSpace(p); tp != "" {
				clean = append(clean, tp)
			}
		}
		if len(clean) > 0 {
			vars["target_paths"] = strings.Join(clean, ", ")
		}
	}
	for k, v := range req.ReanchorVars {
		if strings.TrimSpace(v) != "" {
			vars[k] = strings.TrimSpace(v)
		}
	}
	return vars
}

// activeTurnHasToolCalls reports whether the live turn state already recorded at least one
// tool call for the running turn. It backs the no-replay latch as a belt-and-braces signal:
// a subprocess driver can surface a mid-turn error whose SessionPromptResult carries no
// ToolCalls even though the streamed tool_call notifications already ran side-effecting tools.
func (m *WorkerManager) activeTurnHasToolCalls(ms *managedSession) bool {
	return m.activeTurnToolCallCount(ms) > 0
}

// activeTurnToolCallCount reports how many tool calls the live turn trace already recorded.
func (m *WorkerManager) activeTurnToolCallCount(ms *managedSession) int {
	if ms == nil {
		return 0
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.activeTurn == nil {
		return 0
	}
	return len(ms.activeTurn.tools)
}

// activeTurnPostToolText reports the assistant text produced after the last streamed tool
// step of the running turn, its byte offset, and whether a tool step exists at all.
func (m *WorkerManager) activeTurnPostToolText(ms *managedSession) (string, int, bool) {
	if ms == nil {
		return "", 0, false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.activeTurn == nil {
		return "", 0, false
	}
	return ms.activeTurn.postToolTextSuffix()
}

func isRetryableTurnErr(err error) bool {
	if errors.Is(err, ErrWorkerCrashed) || errors.Is(err, ErrEmptySuccess) || errors.Is(err, ErrInlineAPIError) || errors.Is(err, ErrContextLengthExceeded) {
		return true
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32603 {
		return true
	}
	return false
}

// emptyPostToolContinuationBackoff bounds the wait before the first in-place recovery
// continuation issued when a live subprocess ACP engine ends a turn right after a tool
// loop without producing final assistant text. Attempt N waits backoff * (N+1).
const emptyPostToolContinuationBackoff = 1 * time.Second

// maxEmptyPostToolContinuations bounds the number of in-place continuations issued for a
// silent empty post-tool completion with a normal stop reason (end_turn): exactly one, so a
// permanently mute engine can never loop.
const maxEmptyPostToolContinuations = 1

// maxErrorPostToolContinuations bounds the number of in-place continuations issued when the
// turn ended with an explicit error stop reason or a transient inline provider/transport
// error banner (for example agy-acp rendering "⚠ NOT_FOUND (code 404)" or "Agent execution
// terminated due to error." as assistant text after tool calls).
const maxErrorPostToolContinuations = 2

// emptyPostToolContinuationPrompt is the recovery prompt for that in-place continuation.
// The original user prompt is never replayed: the engine resumes from the last completed
// tool step on the same live session.
const emptyPostToolContinuationPrompt = "[System recovery]: The previous step ended after tool execution without producing a final response (likely a transient upstream error). Continue from your last completed step without repeating already-executed tool calls, and complete the task or provide your final answer."

// isTerminalNonRecoverableStopReason reports whether a driver stop reason means the turn
// ended deliberately (cost cap, quota, cancel, tool-step cap, loop guard, deadline
// wrap-up, refusal) and therefore must never be revived by an in-place continuation.
func isTerminalNonRecoverableStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "max_cost_usd", "quota_exceeded", "cancelled", "canceled", "max_tool_steps", "loop_guard", "deadline_wrapup", "refusal", "max_tokens", "length", "content_filter":
		return true
	default:
		return false
	}
}

// isTerminalSelfContainedTool reports whether name is a terminal self-contained
// MCP tool (handoff request or swarm post) that concludes the turn deliberately.
func isTerminalSelfContainedTool(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	if idx := strings.LastIndex(low, "__"); idx >= 0 {
		low = low[idx+len("__"):]
	}
	switch low {
	case "ace_request_handoff", "ace_swarm_post":
		return true
	default:
		return false
	}
}

// isExplicitErrorStopReason reports whether the driver stop reason itself declares an
// abnormal end (transient upstream/transport failure) even when text was streamed.
func isExplicitErrorStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "error", "failed", "aborted", "internal_error", "transport_error":
		return true
	default:
		return false
	}
}

// postToolContinuationDecision is the verdict for one bounded in-place post-tool
// continuation decision on the same live ACP session.
type postToolContinuationDecision struct {
	// Continue reports whether another in-place recovery prompt must be issued.
	Continue bool
	// MaxAttempts bounds the continuation budget for this recovery class.
	MaxAttempts int
	// IsErrorRecovery marks a turn that ended with an explicit error stop reason or a
	// recoverable inline error banner. Exhausting that budget must surface an error instead
	// of a silent success.
	IsErrorRecovery bool
	// StripBanner reports that the trailing inline error banner must be rolled back from the
	// live turn trace and trimmed from the accumulated assistant text before continuing.
	StripBanner bool
	// Reason is the human-readable trigger ("empty_text", the scrubbed banner, or
	// "stop_reason=<value>") recorded in logs, warning events, and the exhaustion error.
	Reason string
}

// evaluatePostToolContinuation decides whether a just-finished turn must be continued in
// place on the same live ACP session. It applies only to live non-openai_http drivers with
// a real ACP session id, after at least one executed tool call, when the engine produced no
// final text, declared an explicit error stop reason, or emitted a transient inline
// provider/transport error banner after the last tool step. Terminal/non-recoverable stop
// reasons and permanent error banners (quota/credits/auth/400/401/403/429) never continue.
func evaluatePostToolContinuation(cfg SessionConfig, acpSID string, res SessionPromptResult, activeToolCount int, postToolText string, postToolByteStart int, hasPostToolBoundary bool, lastToolName string) postToolContinuationDecision {
	if strings.TrimSpace(cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind || acpSID == "" {
		return postToolContinuationDecision{}
	}
	effectiveTools := res.ToolCalls
	if effectiveTools <= 0 {
		effectiveTools = activeToolCount
	}
	if effectiveTools <= 0 {
		return postToolContinuationDecision{}
	}
	if isTerminalNonRecoverableStopReason(res.StopReason) {
		return postToolContinuationDecision{}
	}
	candidateBannerText := res.Text
	if hasPostToolBoundary {
		// The driver streamed a tool step, so the post-tool suffix of the live turn trace is
		// the banner candidate. Only when the driver delivered no streamed text at all
		// (tool_call updates with zero text chunks, text supplied solely through the
		// non-streamed res.Text snapshot) must res.Text be inspected: otherwise a permanent
		// banner carried only in res.Text would escape the rejection below and be
		// auto-continued.
		if postToolText != "" || postToolByteStart > 0 {
			candidateBannerText = postToolText
		} else if strings.TrimSpace(res.Text) != "" {
			candidateBannerText = res.Text
		} else {
			candidateBannerText = postToolText
		}
	}
	if isPermanentInlinePostToolBanner(candidateBannerText) {
		// A permanent inline banner (quota/credits, authentication, permission, or a
		// 400/401/403/429/CANCELLED/FAILED_PRECONDITION client error) must never be
		// auto-continued, not even when the driver also reported an explicit error stop
		// reason.
		return postToolContinuationDecision{}
	}
	bannerReason, hasRecoverableBanner := isRecoverableInlinePostToolBanner(candidateBannerText)
	if hasRecoverableBanner && !hasPostToolBoundary {
		// No tool step was streamed for this turn, so candidateBannerText is the whole
		// driver-reported assistant text rather than a banner that arrived after a tool
		// loop. Such turns keep the pre-existing contract (never auto-continued and never
		// replayed): a stub or in-process driver that reports
		// "API Error: upstream overloaded_error (529)" with ToolCalls > 0 must stay a
		// successful turn instead of being revived or failed here.
		hasRecoverableBanner = false
		bannerReason = ""
	}
	explicitErrStop := isExplicitErrorStopReason(res.StopReason)
	if explicitErrStop || hasRecoverableBanner {
		reason := bannerReason
		if reason == "" {
			reason = "stop_reason=" + res.StopReason
		}
		return postToolContinuationDecision{
			Continue:        true,
			MaxAttempts:     maxErrorPostToolContinuations,
			IsErrorRecovery: true,
			StripBanner:     hasRecoverableBanner,
			Reason:          reason,
		}
	}
	if strings.TrimSpace(res.Text) == "" {
		if isTerminalSelfContainedTool(lastToolName) {
			// A terminal self-contained tool (handoff request or swarm post) ends the turn
			// deliberately: never spend a wait + recovery prompt on its empty-text end.
			return postToolContinuationDecision{}
		}
		return postToolContinuationDecision{
			Continue:    true,
			MaxAttempts: maxEmptyPostToolContinuations,
			Reason:      "empty_text",
		}
	}
	return postToolContinuationDecision{}
}

// cleanPostToolBannerPrefix returns the assistant text with the trailing inline error
// banner removed. The streamed post-tool suffix is cut when the driver-reported text still
// carries it, but the rolled-back active-turn text (cleanActiveText) is authoritative
// whenever the driver text drifted from the stream or was purely the banner: byteStart is a
// byte offset into the ACTIVE TURN text and is never applied to resText, so pre-tool prose
// survives and a mismatched boundary can never leak the banner into the final answer.
func cleanPostToolBannerPrefix(resText, postToolText, cleanActiveText string, hasPostToolBoundary bool) string {
	if !hasPostToolBoundary {
		return ""
	}
	if postToolText != "" {
		if strings.HasSuffix(resText, postToolText) {
			prefix := resText[:len(resText)-len(postToolText)]
			if prefix == "" && cleanActiveText != "" {
				// resText was purely the banner: fall back to the rolled-back active turn text,
				// which still holds any pre-tool streamed prose.
				return cleanActiveText
			}
			return prefix
		}
		if trimmedBanner := strings.TrimSpace(postToolText); trimmedBanner != "" {
			if idx := strings.LastIndex(resText, trimmedBanner); idx >= 0 {
				if prefix := resText[:idx]; prefix != "" || cleanActiveText == "" {
					return prefix
				}
				return cleanActiveText
			}
		}
	}
	return cleanActiveText
}

// rollbackPendingSep undoes the "\n\n" separator appended before an in-place follow-up
// prompt when that follow-up produced no text, restoring the live turn text to resText and
// keeping the text steps, sequence counters, and steer offsets in sync with it.
func (m *WorkerManager) rollbackPendingSep(ms *managedSession, pendingSep bool, resText string) {
	if !pendingSep || ms == nil {
		return
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.activeTurn == nil {
		return
	}
	if ms.activeTurn.rollbackSeparator("\n\n") || ms.activeTurn.text.String() == resText {
		return
	}
	ms.activeTurn.truncateTextTo(resText)
}

// mergeContinuationTextInto merges one in-place continuation's usable text into the
// accumulated assistant answer and keeps the live turn trace in sync. needSep appends the
// "\n\n" separator that was pre-rendered into the trace before the follow-up prompt, and
// preFollowTextLen is the trace text length captured at that point: when the continuation was
// not streamed, the text is appended through appendText so the UTF-16 text steps, the steer
// offsets, and textStepSeq stay aligned; when the trace drifted from the merged answer it is
// reconciled with truncateTextTo so later byte offsets never drift. The caller must hold ms.mu.
func mergeContinuationTextInto(ms *managedSession, resText, contText string, needSep bool, preFollowTextLen int, nowMS int64) string {
	merged := resText
	if contText != "" {
		if needSep {
			merged = merged + "\n\n" + contText
		} else {
			merged = merged + contText
		}
	}
	if ms == nil || ms.activeTurn == nil {
		return merged
	}
	if ms.activeTurn.text.Len() == preFollowTextLen {
		// Non-streamed continuation text: append it through the trace helper so the text
		// step, its UTF-16 offsets, and textStepSeq stay in sync with the accumulated text.
		// The separator decision was already made above, so no extra steer separator may be
		// injected here.
		ms.activeTurn.needSteerTextSep = false
		if contText != "" {
			ms.activeTurn.appendText(contText, nowMS)
		}
		if ms.activeTurn.text.String() != merged {
			ms.activeTurn.truncateTextTo(merged)
		}
		return merged
	}
	if ms.activeTurn.text.String() != merged {
		ms.activeTurn.truncateTextTo(merged)
	}
	return merged
}

// rollbackContinuationBanner drops an error banner that a follow-up continuation streamed as
// its own output, undoing the speculative "\n\n" separator when nothing usable survives. When
// the continuation itself ran a new tool call only its post-tool suffix is dropped (genuine
// pre-tool prose is kept and merged); otherwise the live trace is rolled back to
// preFollowTextLen. It returns the new accumulated answer text.
func (m *WorkerManager) rollbackContinuationBanner(ms *managedSession, resText string, needSep, pendingSep bool, preFollowTextLen int, contRanTools bool, byteStart int, nowMS int64) string {
	kept := ""
	ms.mu.Lock()
	if ms.activeTurn != nil && ms.activeTurn.text.Len() > preFollowTextLen {
		if contRanTools && byteStart >= preFollowTextLen && byteStart <= ms.activeTurn.text.Len() {
			if ms.activeTurn.rollbackPostToolText(byteStart) {
				kept = ms.activeTurn.text.String()[preFollowTextLen:]
			}
		} else if ms.activeTurn.rollbackPostToolText(preFollowTextLen) {
			kept = ""
		}
	}
	if kept != "" {
		resText = mergeContinuationTextInto(ms, resText, kept, needSep, preFollowTextLen, nowMS)
	}
	ms.mu.Unlock()
	if kept != "" {
		return resText
	}
	m.rollbackPendingSep(ms, pendingSep, resText)
	return resText
}

func (m *WorkerManager) prepareReplay(ctx context.Context, ms *managedSession, cfg SessionConfig, req TurnRequest) string {
	compactionSummary := strings.TrimSpace(req.CompactionSummary)
	history := req.History
	if len(history) == 0 && compactionSummary == "" {
		// Only fall back to the in-memory history when the caller supplied neither
		// post-boundary turns nor an explicit compaction boundary. `len(req.History) == 0`
		// next to a non-empty CompactionSummary means zero turns happened since the
		// boundary and must never re-expand stale cached history.
		ms.mu.Lock()
		history = append([]TurnRecord(nil), ms.history...)
		ms.mu.Unlock()
	}
	var pruned []TurnRecord
	if len(history) > 0 {
		p, err := PruneHistoryStage1(ctx, history, req.TurnSeq, cfg.Profile.ContextPolicy.PruneAfterTurns, m.blobs, m.store, m.clock.Now().Unix())
		if err == nil {
			pruned = p
		} else {
			log.Printf("acp: prepareReplay stage 1 prune failed, falling back to raw history: %v", err)
			pruned = history
		}
	}
	var gitStatus, gitDiffStat string
	if cfg.WorktreePath != "" {
		gitStatus = runQuietGit(ctx, cfg.WorktreePath, "status", "--short")
		gitDiffStat = runQuietGit(ctx, cfg.WorktreePath, "diff", "--stat")
	}
	var compaction, replay string
	if len(pruned) > 0 {
		// Post-boundary turns are replayed below, so the git snapshot is injected exactly
		// once inside the replay block and the compaction block stays summary-only.
		compaction = FormatCompactionContext(compactionSummary, "", "")
		replay = FormatReplayContext(pruned, gitStatus, gitDiffStat)
	} else {
		compaction = FormatCompactionContext(compactionSummary, gitStatus, gitDiffStat)
		if compaction == "" {
			replay = FormatReplayContext(nil, gitStatus, gitDiffStat)
		}
	}
	switch {
	case compaction == "":
		return replay
	case replay == "":
		return compaction
	default:
		return compaction + "\n" + replay
	}
}

func runQuietGit(ctx context.Context, dir string, args ...string) string {
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", args...)
	cmd.Dir = dir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return ""
	}
	return stdout.String()
}

func runEnginePreTurnCommand(ctx context.Context, engineID string, spec config.EngineSpec, cwd string, clock config.Clock) error {
	if len(spec.PreTurnCommand) == 0 {
		return nil
	}
	timeoutSec := spec.PreTurnTimeoutS
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	cmdCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	cmd := exec.Command(spec.PreTurnCommand[0], spec.PreTurnCommand[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.SysProcAttr = procutil.NewSysProcAttr()
	if len(spec.Env) > 0 {
		extra := make([]EnvPair, 0, len(spec.Env))
		for k, v := range spec.Env {
			extra = append(extra, EnvPair{Name: k, Value: v})
		}
		cmd.Env = mergeProcessEnv(os.Environ(), extra)
	}
	outBuf := &procutil.Ring64K{}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	cmd.WaitDelay = 500 * time.Millisecond

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("acp: pre_turn_command for engine %q start failed: %w", engineID, err)
	}
	pgid := cmd.Process.Pid

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		if err == nil {
			return nil
		}
		excerpt := strings.TrimSpace(procutil.TruncateUTF8Preview(strings.TrimSpace(outBuf.String()), 512))
		if excerpt != "" {
			return fmt.Errorf("acp: pre_turn_command for engine %q failed: %w (output: %s)", engineID, err, excerpt)
		}
		return fmt.Errorf("acp: pre_turn_command for engine %q failed: %w", engineID, err)
	case <-cmdCtx.Done():
		var after procutil.AfterFunc
		if clock != nil {
			after = clock.After
		}
		abortErr := cmdCtx.Err()
		if kerr := procutil.KillProcessGroup(pgid, after, 200*time.Millisecond, 200*time.Millisecond, 250*time.Millisecond, waitCh); kerr != nil {
			abortErr = errors.Join(abortErr, kerr)
		}
		excerpt := strings.TrimSpace(procutil.TruncateUTF8Preview(strings.TrimSpace(outBuf.String()), 512))
		if excerpt != "" {
			return fmt.Errorf("acp: pre_turn_command for engine %q aborted: %w (output: %s)", engineID, abortErr, excerpt)
		}
		return fmt.Errorf("acp: pre_turn_command for engine %q aborted: %w", engineID, abortErr)
	}
}

const (
	maxACPToolFailuresPerFingerprintPerTurn = 5
	maxACPToolErrorPreviewBytes             = 512
)

var (
	acpANSIEscapeRe  = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\))")
	acpTmpPathRe     = regexp.MustCompile(`(^|[\s"'` + "`" + `(=:,\[{])(?:/var/tmp|/var/folders|/tmp)/[^\s"'` + "`" + `,:;)\]}]*`)
	acpBearerTokenRe = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`)
	acpSKTokenRe     = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{3,}`)
	acpGHPTokenRe    = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]+`)
)

func sanitizeACPToolPreview(raw, worktreePath string) string {
	s := acpANSIEscapeRe.ReplaceAllString(raw, "")
	if trimmedWT := strings.TrimSpace(worktreePath); trimmedWT != "" {
		cleanWT := strings.TrimRight(filepath.Clean(trimmedWT), "/")
		if cleanWT != "" && cleanWT != "/" && cleanWT != "." {
			s = strings.ReplaceAll(s, cleanWT+"/", "./")
			s = strings.ReplaceAll(s, cleanWT, "./")
		}
	}
	s = acpTmpPathRe.ReplaceAllString(s, "${1}<tmp>")
	s = acpBearerTokenRe.ReplaceAllString(s, "Bearer <REDACTED>")
	s = acpSKTokenRe.ReplaceAllString(s, "<REDACTED>")
	s = acpGHPTokenRe.ReplaceAllString(s, "<REDACTED>")
	s = strings.Join(strings.Fields(s), " ")
	return procutil.TruncateUTF8Bytes(s, maxACPToolErrorPreviewBytes)
}

func (m *WorkerManager) persistTurnToolOutcomes(ctx context.Context, ms *managedSession, cfg SessionConfig, turnSeq int) {
	if m == nil || m.store == nil || ms == nil || cfg.Ephemeral {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	sid := strings.TrimSpace(cfg.SessionID)
	if sid == "" {
		return
	}

	ms.mu.Lock()
	var tools []TurnToolTrace
	if ms.activeTurn != nil && len(ms.activeTurn.tools) > 0 {
		tools = make([]TurnToolTrace, len(ms.activeTurn.tools))
		for i, tc := range ms.activeTurn.tools {
			tools[i] = cloneTurnToolTrace(tc)
		}
	}
	ms.mu.Unlock()

	if len(tools) == 0 {
		return
	}

	nowUnix := time.Now().Unix()
	if m.clock != nil {
		nowUnix = m.clock.Now().Unix()
	}

	failCounts := make(map[string]int)
	failedTools := make(map[string]bool)
	recoveredTools := make(map[string]bool)

	for _, tc := range tools {
		if ctx.Err() != nil {
			return
		}
		id := strings.TrimSpace(tc.ID)
		toolName := strings.TrimSpace(tc.Name)
		if toolName == "" {
			toolName = strings.TrimSpace(tc.Title)
		}
		lowerName := strings.ToLower(toolName)
		if strings.HasPrefix(id, "mcp-") || strings.HasPrefix(lowerName, "ace_") || strings.HasPrefix(lowerName, "mcp__ace__") ||
			lowerName == "call_mcp_tool" || lowerName == "mcp_tool" || lowerName == "use_mcp_tool" ||
			strings.HasPrefix(lowerName, "mcp__"+strings.ToLower(SwarmMCPServerName)+"__") {
			// Built-in MCP tools (and the wrapper calls that reach them) already record their
			// own outcomes; skipping here avoids duplicate tool_failure events.
			continue
		}
		if toolName == "" {
			toolName = "unknown"
		}

		switch tc.Status {
		case "failed":
			failedTools[toolName] = true
			rawErr := strings.TrimSpace(tc.OutputPreview)
			if rawErr == "" {
				rawErr = strings.TrimSpace(tc.InputPreview)
			}
			if rawErr == "" {
				rawErr = strings.TrimSpace(tc.Title)
			}
			errPreview := sanitizeACPToolPreview(rawErr, cfg.WorktreePath)
			fp := NormalizeErrorFingerprint(errPreview, cfg.WorktreePath)
			capKey := toolName + "\x00" + fp
			failCounts[capKey]++
			if failCounts[capKey] > maxACPToolFailuresPerFingerprintPerTurn {
				continue
			}

			payloadBytes, err := json.Marshal(struct {
				Source       string `json:"source"`
				Tool         string `json:"tool"`
				Category     string `json:"category"`
				ErrorPreview string `json:"error_preview"`
				Fingerprint  string `json:"fingerprint"`
				TurnSeq      int    `json:"turn_seq"`
				WorktreePath string `json:"worktree_path"`
			}{
				Source:       "acp_native",
				Tool:         toolName,
				Category:     "tool_error",
				ErrorPreview: errPreview,
				Fingerprint:  fp,
				TurnSeq:      turnSeq,
				WorktreePath: cfg.WorktreePath,
			})
			if err != nil {
				log.Printf("acp: marshal tool_failure payload for session %s tool %s: %v", sid, toolName, err)
				continue
			}
			payloadStr := string(payloadBytes)
			summary := procutil.TruncateUTF8Bytes(fmt.Sprintf("acp native tool %s failed", toolName), db.MaxEventSummaryBytes)
			seq, err := m.store.InsertEvent(ctx, db.EventRecord{
				SessionID:         sid,
				TurnSeq:           turnSeq,
				Layer:             2,
				Kind:              "tool_failure",
				SummaryText:       summary,
				ErrorOrCmdExcerpt: errPreview,
				PayloadJSON:       &payloadStr,
				CreatedAt:         nowUnix,
			})
			if err != nil {
				if !errors.Is(err, db.ErrSessionNotFound) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					log.Printf("acp: insert tool_failure event for session %s tool %s: %v", sid, toolName, err)
				}
				continue
			}
			if m.bus != nil {
				m.bus.Publish(notify.Event{
					Seq:       seq,
					SessionID: sid,
					TurnSeq:   turnSeq,
					Layer:     2,
					Kind:      "tool_failure",
					Summary:   summary,
					Payload:   payloadStr,
					CreatedAt: nowUnix,
				})
			}

		case "completed":
			if !failedTools[toolName] || recoveredTools[toolName] {
				continue
			}
			recoveredTools[toolName] = true
			payloadBytes, err := json.Marshal(struct {
				Source  string `json:"source"`
				Tool    string `json:"tool"`
				TurnSeq int    `json:"turn_seq"`
			}{
				Source:  "acp_native",
				Tool:    toolName,
				TurnSeq: turnSeq,
			})
			if err != nil {
				log.Printf("acp: marshal tool_recovery payload for session %s tool %s: %v", sid, toolName, err)
				continue
			}
			payloadStr := string(payloadBytes)
			summary := procutil.TruncateUTF8Bytes(fmt.Sprintf("acp native tool %s recovered", toolName), db.MaxEventSummaryBytes)
			seq, err := m.store.InsertEvent(ctx, db.EventRecord{
				SessionID:   sid,
				TurnSeq:     turnSeq,
				Layer:       2,
				Kind:        "tool_recovery",
				SummaryText: summary,
				PayloadJSON: &payloadStr,
				CreatedAt:   nowUnix,
			})
			if err != nil {
				if !errors.Is(err, db.ErrSessionNotFound) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					log.Printf("acp: insert tool_recovery event for session %s tool %s: %v", sid, toolName, err)
				}
				continue
			}
			if m.bus != nil {
				m.bus.Publish(notify.Event{
					Seq:       seq,
					SessionID: sid,
					TurnSeq:   turnSeq,
					Layer:     2,
					Kind:      "tool_recovery",
					Summary:   summary,
					Payload:   payloadStr,
					CreatedAt: nowUnix,
				})
			}
		}
	}
}

func isMCPToolName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	return strings.HasPrefix(low, "ace_") ||
		strings.HasPrefix(low, "mcp__ace__") ||
		strings.HasPrefix(low, "mcp__"+strings.ToLower(SwarmMCPServerName)+"__") ||
		low == "call_mcp_tool" ||
		low == "mcp_tool" ||
		low == "use_mcp_tool"
}

// recordPlanBlockOnce reports a <plan>...</plan> block observed by an in-process driver step
// unless the live stream path already reported one for the active turn. It clears
// PolicyContext.ReplanRequired and invokes planRecorder outside ms.mu.
func (m *WorkerManager) recordPlanBlockOnce(sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	m.mu.Lock()
	ms := m.sessions[sessionID]
	m.mu.Unlock()
	if ms != nil {
		ms.mu.Lock()
		if ms.activeTurn != nil {
			if ms.activeTurn.planRecorded {
				ms.mu.Unlock()
				return
			}
			ms.activeTurn.planRecorded = true
		}
		ms.cfg.PolicyContext.ReplanRequired = false
		ms.mu.Unlock()
	}
	planRec := m.planRecorder
	if planRec != nil {
		planRec(sessionID)
	}
}

// recordPlanBlockFallback reports a <plan>...</plan> block found in the completed turn text
// when live stream detection did not already report it for this turn. It clears
// PolicyContext.ReplanRequired and invokes planRecorder outside ms.mu.
func (m *WorkerManager) recordPlanBlockFallback(ms *managedSession, sessionID, text string) {
	if m == nil || ms == nil || !containsPlanBlock(text) {
		return
	}
	ms.mu.Lock()
	if ms.activeTurn != nil {
		if ms.activeTurn.planRecorded {
			ms.mu.Unlock()
			return
		}
		ms.activeTurn.planRecorded = true
	}
	ms.cfg.PolicyContext.ReplanRequired = false
	planRec := m.planRecorder
	ms.mu.Unlock()
	if planRec != nil {
		planRec(sessionID)
	}
}

func (m *WorkerManager) dispatchDriverUpdate(sessionID string, ev UpdateEvent) {
	if m != nil && ev.Kind != "fake_ready" {
		m.recordStreamSkillReadHits(sessionID, ev)
	}
	m.handleDriverUpdate(sessionID, ev)
	if m != nil && ev.Kind != "fake_ready" {
		m.recordStreamToolState(sessionID, ev)
	}
}

func (m *WorkerManager) recordStreamSkillReadHits(sessionID string, ev UpdateEvent) {
	ms, targetSID := m.resolveSessionForUpdate(sessionID, ev)
	if ms == nil || strings.TrimSpace(targetSID) == "" {
		return
	}
	if strings.TrimSpace(ev.Status) != "" && normalizeToolStatus(ev.Status) == "failed" {
		return
	}

	toolName := firstNonEmpty(ev.ToolName, ev.ToolTitle)
	toolKind := ""
	if ev.ToolKind != "" || toolName != "" {
		toolKind = normalizeToolKind(ev.ToolKind, toolName)
	}

	var alreadyRecorded map[string]struct{}
	alreadyHadSameRawInput := false
	rawInPreview := formatRawJSONPreview(ev.RawInput, MaxToolPreviewBytes)

	ms.mu.Lock()
	loading := ms.loadingSession
	if !loading && ms.activeTurn != nil {
		id := strings.TrimSpace(ev.ToolCallID)
		idx := -1
		if id != "" {
			if existingIdx, ok := ms.activeTurn.toolIndex[id]; ok {
				idx = existingIdx
			}
		} else if ev.Kind == "tool_call_update" && len(ms.activeTurn.tools) > 0 {
			idx = len(ms.activeTurn.tools) - 1
		}
		if idx >= 0 && idx < len(ms.activeTurn.tools) {
			tc := ms.activeTurn.tools[idx]
			if toolKind == "" || toolKind == "other" {
				toolKind = tc.Kind
				if toolKind == "" || toolKind == "other" {
					toolKind = normalizeToolKind("", firstNonEmpty(tc.Name, tc.Title))
				}
			}
			if rawInPreview != "" && tc.InputPreview == rawInPreview {
				alreadyHadSameRawInput = true
			}
			if len(tc.Locations) > 0 {
				alreadyRecorded = make(map[string]struct{}, len(tc.Locations))
				for _, loc := range tc.Locations {
					if p := strings.TrimSpace(loc.Path); p != "" {
						alreadyRecorded[p] = struct{}{}
					}
				}
			}
		}
	}
	ms.mu.Unlock()
	if loading || toolKind == "edit" {
		return
	}

	var readPaths []string
	seen := make(map[string]struct{})
	addPath := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		if _, prev := alreadyRecorded[p]; prev {
			return
		}
		seen[p] = struct{}{}
		readPaths = append(readPaths, p)
	}

	for _, loc := range ev.Locations {
		addPath(loc.Path)
	}
	if !alreadyHadSameRawInput && (toolKind == "read" || toolKind == "") && len(bytes.TrimSpace(ev.RawInput)) > 0 {
		if obj, ok := parsePreToolUseArgsMap(ev.RawInput); ok {
			if p := extractSkillReadPath(obj); p != "" {
				addPath(p)
			} else if inner, ok := extractNestedMCPArgs(obj); ok {
				if p := extractSkillReadPath(inner); p != "" {
					addPath(p)
				}
			}
		}
	}

	for _, rawPath := range readPaths {
		m.RecordSkillReadHit(context.Background(), targetSID, rawPath)
	}
}

func isMacroToolName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "ace_macro" ||
		low == "mcp__ace__ace_macro" ||
		low == "mcp__"+strings.ToLower(SwarmMCPServerName)+"__ace_macro"
}

func streamToolInputJSON(rawInput json.RawMessage, inputPreview string) string {
	trimmed := bytes.TrimSpace(rawInput)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err == nil {
				return strings.TrimSpace(s)
			}
		}
		return string(trimmed)
	}
	return strings.TrimSpace(inputPreview)
}

// SwarmMCPServerName and isBuiltInACEMCPServer are declared in protocol.go and hooks.go.

func isWrappedMCPMacroCall(toolName, argsJSON string) (isMacro bool, isRun bool) {
	low := strings.ToLower(strings.TrimSpace(toolName))
	if low != "call_mcp_tool" && low != "mcp_tool" && low != "use_mcp_tool" {
		return false, false
	}
	obj, ok := parsePreToolUseArgsMap(json.RawMessage(argsJSON))
	if !ok {
		return false, false
	}
	serverName := strings.ToLower(extractPreToolUseStringArg(obj, "ServerName", "serverName", "server_name", "server"))
	if serverName != "" && !isBuiltInACEMCPServer(serverName) {
		return false, false
	}
	innerTool := extractPreToolUseStringArg(obj, "ToolName", "toolName", "tool_name", "name")
	if !isMacroToolName(innerTool) {
		return false, false
	}
	if innerArgs, hasInner := extractNestedMCPArgs(obj); hasInner {
		return true, strings.EqualFold(extractPreToolUseStringArg(innerArgs, "action", "Action"), "run")
	}
	for _, k := range []string{"Arguments", "arguments", "Args", "args", "Input", "input"} {
		if raw, exists := obj[k]; exists {
			var rawStr string
			if err := json.Unmarshal(raw, &rawStr); err == nil {
				return true, isMacroRunAction(rawStr)
			}
		}
	}
	return true, false
}

func shouldClearLastToolFailedOnStreamComplete(toolName, toolKind, argsJSON string, hasMCPTraces bool) bool {
	if isMacroToolName(toolName) {
		return !hasMCPTraces && isMacroRunAction(argsJSON)
	}
	if isWrappedMacro, isRun := isWrappedMCPMacroCall(toolName, argsJSON); isWrappedMacro {
		return !hasMCPTraces && isRun
	}
	return toolKind == "execute" && (!isMCPToolName(toolName) || !hasMCPTraces)
}

func (m *WorkerManager) recordStreamToolState(sessionID string, ev UpdateEvent) {
	isToolEvent := ev.Kind == "tool_call" || ev.Kind == "tool_call_update"
	hasDiffBlock := false
	for _, blk := range ev.ToolBlocks {
		if blk.Type == "diff" && strings.TrimSpace(blk.Path) != "" {
			hasDiffBlock = true
			break
		}
	}
	if !isToolEvent && !hasDiffBlock {
		return
	}

	ms, targetSID := m.resolveSessionForUpdate(sessionID, ev)
	if ms == nil || strings.TrimSpace(targetSID) == "" {
		return
	}

	toolName := firstNonEmpty(ev.ToolName, ev.ToolTitle)
	toolKind := normalizeToolKind(ev.ToolKind, toolName)
	toolStatus := ""
	explicitStatus := ""
	if strings.TrimSpace(ev.Status) != "" {
		explicitStatus = normalizeToolStatus(ev.Status)
		toolStatus = explicitStatus
	}
	diffPath := ""
	inputPreview := ""
	hasMCPTraces := false

	ms.mu.Lock()
	loading := ms.loadingSession
	if !loading && ms.activeTurn != nil {
		id := strings.TrimSpace(ev.ToolCallID)
		idx := -1
		if id != "" {
			if existingIdx, ok := ms.activeTurn.toolIndex[id]; ok {
				idx = existingIdx
			}
		} else if ev.Kind == "tool_call_update" && len(ms.activeTurn.tools) > 0 {
			idx = len(ms.activeTurn.tools) - 1
		}
		if idx >= 0 && idx < len(ms.activeTurn.tools) {
			tc := ms.activeTurn.tools[idx]
			if tc.Name != "" || tc.Title != "" {
				toolName = firstNonEmpty(tc.Name, tc.Title)
			}
			if tc.Kind != "" {
				toolKind = tc.Kind
			}
			if tc.Status != "" {
				toolStatus = tc.Status
			}
			diffPath = strings.TrimSpace(tc.DiffPath)
			inputPreview = strings.TrimSpace(tc.InputPreview)
		}
		for _, tc := range ms.activeTurn.tools {
			if strings.HasPrefix(tc.ID, "mcp-") {
				hasMCPTraces = true
				break
			}
		}
	}
	ms.mu.Unlock()
	if loading {
		return
	}
	if toolStatus == "failed" || explicitStatus == "failed" {
		// A failed tool call must never be remembered as a terminal self-contained tool
		// (ace_swarm_post / ace_request_handoff), or it would suppress post-tool
		// continuation recovery and the stop-verification nudge. Clear it unconditionally:
		// a failed tool_call_update may carry no tool name at all, and a stale name from an
		// earlier call must still not survive.
		m.SetLastToolName(targetSID, "")
	} else if toolName != "" {
		m.SetLastToolName(targetSID, toolName)
	}

	if toolStatus != "failed" {
		if diffPath != "" {
			m.RecordEditedPath(targetSID, diffPath)
		}
		for _, blk := range ev.ToolBlocks {
			if blk.Type == "diff" && strings.TrimSpace(blk.Path) != "" {
				m.RecordEditedPath(targetSID, blk.Path)
			}
		}
		if toolKind == "edit" {
			for _, loc := range ev.Locations {
				if strings.TrimSpace(loc.Path) != "" {
					m.RecordEditedPath(targetSID, loc.Path)
				}
			}
			if len(bytes.TrimSpace(ev.RawInput)) > 0 {
				if obj, ok := parsePreToolUseArgsMap(ev.RawInput); ok {
					if p := extractSkillReadPath(obj); p != "" {
						m.RecordEditedPath(targetSID, p)
					} else if inner, ok := extractNestedMCPArgs(obj); ok {
						if p := extractSkillReadPath(inner); p != "" {
							m.RecordEditedPath(targetSID, p)
						}
					}
				}
			}
		}
	}

	switch explicitStatus {
	case "failed":
		m.SetLastToolFailed(targetSID, true)
	case "completed":
		argsJSON := streamToolInputJSON(ev.RawInput, inputPreview)
		if shouldClearLastToolFailedOnStreamComplete(toolName, toolKind, argsJSON, hasMCPTraces) {
			m.SetLastToolFailed(targetSID, false)
		}
	}
}
