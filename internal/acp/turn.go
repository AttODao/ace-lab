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
	contextPressureThresholdPct  = 85
	contextPressureAdvisoryDelta = "<system-state-delta>context_pressure: 85% window used — prefer ace_macro/targeted ace_read and prepare clean checkpoint or /handoff summary</system-state-delta>"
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
		if strings.TrimSpace(d) == contextPressureAdvisoryDelta {
			return true
		}
	}
	return false
}

func recordTurnContextPressure(ms *managedSession, acpSID string, contextPct int) {
	if ms == nil {
		return
	}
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
	if contextPct > 0 && contextPct < contextPressureThresholdPct {
		st.notified = false
	} else if contextPct >= contextPressureThresholdPct && !st.notified {
		st.notified = true
		shouldQueue = true
	}
	contextPressureMu.Unlock()

	if !shouldQueue {
		return
	}
	ms.mu.Lock()
	if !alreadyHasContextPressureDelta(ms.pendingDeltas) {
		ms.pendingDeltas = append(ms.pendingDeltas, contextPressureAdvisoryDelta)
	}
	ms.mu.Unlock()
}

func (m *WorkerManager) checkDBContextPressure(ctx context.Context, ms *managedSession, sessionID string) bool {
	if m == nil || m.store == nil || ms == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	ms.mu.Lock()
	ephemeral := ms.cfg.Ephemeral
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
	if pct < contextPressureThresholdPct {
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
				pendingDeltas = append(pendingDeltas, contextPressureAdvisoryDelta)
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
				hasHistory := len(req.History) > 0
				if !hasHistory {
					ms.mu.Lock()
					hasHistory = len(ms.history) > 0
					ms.mu.Unlock()
				}
				if hasHistory {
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
			// Universal no-replay latch: once this candidate already executed side-effecting
			// tool calls, NO mid-turn error (HTTP 5xx, stream disconnect, tool error, worker
			// crash, 429 with no quota guard, ...) may advance to a fallback candidate, retry
			// the turn on a fresh session, or preserve steers for such a replay, because that
			// would replay the prompt and re-run those side effects. res.ToolCalls is the
			// driver-reported count; activeTurnHasToolCalls is a belt-and-braces check of the
			// streamed tool_call notifications for drivers that report a zero-value result.
			if perr != nil && (res.ToolCalls > 0 || m.activeTurnHasToolCalls(ms)) {
				noFallbackReplay = true
			}
			// Fallback <plan> detection for drivers that do not stream live updates through
			// handleDriverUpdate (the in-process openai_http driver records plans itself).
			if isSubproc {
				m.recordPlanBlockFallback(ms, req.SessionID, res.Text)
			}
			if perr == nil {
				if strings.TrimSpace(res.Text) == "" && res.ToolCalls == 0 && res.StopReason != "max_cost_usd" && res.StopReason != "quota_exceeded" {
					perr = ErrEmptySuccess
				} else if res.ToolCalls == 0 {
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
			// agy-acp aborting on a transient HTTP 404 NOT_FOUND in the middle of a tool loop)
			// can end a turn with perr == nil after executing tool calls while producing no
			// final assistant text. Instead of returning a silent empty success, issue exactly
			// one recovery prompt on the SAME live session. The original user prompt is never
			// replayed and the driver is never closed before the continuation.
			if turnCtx.Err() == nil && needsEmptyPostToolContinuation(cfg, acpSID, res) {
				log.Printf("acp: session %s ended after %d tool calls without final text (stop_reason=%q); issuing in-place continuation", cfg.SessionID, res.ToolCalls, res.StopReason)
				if m.bus != nil {
					m.bus.PublishEphemeral(notify.Event{
						SessionID: cfg.SessionID,
						Kind:      "warning",
						Summary:   fmt.Sprintf("engine ended after %d tool calls without a final response; issuing one in-place recovery continuation", res.ToolCalls),
						CreatedAt: m.clock.Now().Unix(),
					})
				}
				skipBackoff := false
				if dl, ok := turnCtx.Deadline(); ok && time.Until(dl) <= 5*time.Second {
					skipBackoff = true
				}
				if !skipBackoff {
					select {
					case <-m.clock.After(emptyPostToolContinuationBackoff):
					case <-turnCtx.Done():
						serr := m.detachOrCancelDriver(ms, drv, acpSID)
						return buildErrResult(res), errors.Join(turnCtx.Err(), serr)
					}
				}
				nowMS := m.clock.Now().UnixMilli()
				needSep := res.Text != "" && !strings.HasSuffix(res.Text, "\n\n")
				pendingSep := false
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
				preFollowTextLen := 0
				preFollowRawLen := 0
				if ms.activeTurn != nil {
					preFollowTextLen = ms.activeTurn.text.Len()
					preFollowRawLen = ms.activeTurn.rawText.Len()
				}
				ms.mu.Unlock()

				contBlocks := []PromptContentBlock{{
					Type: "text",
					Text: emptyPostToolContinuationPrompt,
				}}
				cres, cerr := drv.Prompt(turnCtx, acpSID, contBlocks)
				if cerr != nil {
					serr := m.detachOrCancelDriver(ms, drv, acpSID)
					if turnCtx.Err() != nil {
						return buildErrResult(res), errors.Join(turnCtx.Err(), serr)
					}
					return buildErrResult(res), errors.Join(cerr, serr)
				}
				if strings.TrimSpace(cres.Text) != "" {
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
					if needSep {
						res.Text = res.Text + "\n\n" + contText
					} else {
						res.Text = res.Text + contText
					}
					pendingSep = false
					if ms.activeTurn != nil {
						if ms.activeTurn.text.Len() == preFollowTextLen {
							ms.activeTurn.text.WriteString(contText)
						} else if ms.activeTurn.text.String() != res.Text {
							ms.activeTurn.text.Reset()
							ms.activeTurn.text.WriteString(res.Text)
						}
					}
					ms.mu.Unlock()
				}
				res.ToolCalls += cres.ToolCalls
				if cres.Usage != nil {
					res.Usage = cres.Usage
				}
				if cres.StopReason != "" {
					res.StopReason = cres.StopReason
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
				if isSubproc {
					m.recordPlanBlockFallback(ms, req.SessionID, cres.Text)
				}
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
	// Transition session to errored only on non-canceled failure while still active.
	ms.mu.Lock()
	if ms.driver == nil {
		ms.acpSessionID = ""
		ms.frozenPrefixSHA256 = ""
	}
	ms.mu.Unlock()
	if m.store != nil && !primaryCfg.Ephemeral {
		if _, uerr := m.store.Writer().ExecContext(turnCtx,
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
	if ms == nil {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.activeTurn == nil {
		return false
	}
	return len(ms.activeTurn.tools) > 0
}

func isRetryableTurnErr(err error) bool {
	if errors.Is(err, ErrWorkerCrashed) || errors.Is(err, ErrEmptySuccess) || errors.Is(err, ErrInlineAPIError) {
		return true
	}
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == -32603 {
		return true
	}
	return false
}

// emptyPostToolContinuationBackoff bounds the wait before the single in-place recovery
// continuation issued when a live subprocess ACP engine ends a turn right after a tool
// loop without producing final assistant text.
const emptyPostToolContinuationBackoff = 1 * time.Second

// emptyPostToolContinuationPrompt is the recovery prompt for that in-place continuation.
// The original user prompt is never replayed: the engine resumes from the last completed
// tool step on the same live session.
const emptyPostToolContinuationPrompt = "[System recovery]: The previous step ended after tool execution without producing a final response (likely a transient upstream error). Continue from your last completed step without repeating already-executed tool calls, and complete the task or provide your final answer."

// isTerminalNonRecoverableStopReason reports whether a driver stop reason means the turn
// ended deliberately (cost cap, quota, cancel, tool-step cap, loop guard, deadline
// wrap-up, refusal) and therefore must never be revived by an in-place continuation.
func isTerminalNonRecoverableStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "max_cost_usd", "quota_exceeded", "cancelled", "canceled", "max_tool_steps", "loop_guard", "deadline_wrapup", "refusal":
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

// needsEmptyPostToolContinuation reports whether the just-finished turn must be continued
// in place on the same live ACP session. It applies only to live non-openai_http drivers
// with a real ACP session id, after at least one executed tool call, when the engine
// produced no final text (or declared an explicit error stop reason) and the stop reason
// is not terminal/non-recoverable.
func needsEmptyPostToolContinuation(cfg SessionConfig, acpSID string, res SessionPromptResult) bool {
	if strings.TrimSpace(cfg.EngineSpec.Kind) == OpenAIHTTPDriverKind {
		return false
	}
	if acpSID == "" || res.ToolCalls <= 0 {
		return false
	}
	if isTerminalNonRecoverableStopReason(res.StopReason) {
		return false
	}
	return strings.TrimSpace(res.Text) == "" || isExplicitErrorStopReason(res.StopReason)
}

func (m *WorkerManager) prepareReplay(ctx context.Context, ms *managedSession, cfg SessionConfig, req TurnRequest) string {
	history := req.History
	if len(history) == 0 {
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
			pruned = history
		}
	}
	var gitStatus, gitDiffStat string
	if cfg.WorktreePath != "" {
		gitStatus = runQuietGit(ctx, cfg.WorktreePath, "status", "--short")
		gitDiffStat = runQuietGit(ctx, cfg.WorktreePath, "diff", "--stat")
	}
	return FormatReplayContext(pruned, gitStatus, gitDiffStat)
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
