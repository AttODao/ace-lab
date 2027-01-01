package gate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/visual"
)

const (
	// DefaultReviewDiffLineThreshold triggers 2-stage reviewer when changedLines >= 150.
	DefaultReviewDiffLineThreshold = 150
)

// Sentinel errors returned by GateRunner.
var (
	ErrTooManySubsystems        = errors.New("gate: diff spans more than max_subsystems_per_wave")
	ErrMissingReproProof        = errors.New("gate: bugfix missing repro_evidence_ref")
	ErrWorktreeDeltaUnavailable = errors.New("gate: worktree delta snapshot unavailable")
	ErrUnsafePreApplyRef        = errors.New("gate: unsafe pre_apply_ref rejected before rollback execution")
	ErrGateFailed               = errors.New("gate: mechanical gate failed")
	ErrReviewerBlocked          = errors.New("gate: reviewer findings unresolved after 2 rounds")
	ErrVisualCheckBlocked       = errors.New("gate: visual inspection blocked after 2 rounds")
	ErrProposalLintFailed       = errors.New("gate: cannot apply proposal with failed lint status")
	ErrProposalApplyNotAllowed  = errors.New("gate: proposal target cannot be applied by this actor")
	ErrConsolidationInProgress  = errors.New("gate: consolidation already in progress")
)

// GateRunRequest defines one Tier 4 GateRunner evaluation pass.
type GateRunRequest struct {
	SessionID        string
	TurnSeq          int
	TaskKind         string // "bugfix" | "feature" | "general"
	ReproEvidenceRef string
	WorktreePath     string
	BaseSHA          string
	HeadSHA          string
	ChangedFiles     []string
	ChangedLines     int
	RepoConfig       config.ProjectRepoConfig
	Profile          config.ModelBehaviorProfile
	PolicyContext    *policy.SessionContext
	VisualInputs     []visual.CheckInput
	ReviewerVision   bool
	VLMInspector     visual.VLMInspector
	AutoReturnFn     func(ctx context.Context, source string, round int, findings []string) error
	MiddlewareText   string
	OnProbeStarted   func(probeName string, pid int)
	// DeltaSnapshot optionally supplies a pre-captured post-turn worktree delta so the gate
	// reuses its changed paths, diff line total, and workspace fingerprint instead of
	// re-running git diff and filesystem walks for the review threshold, sensitive_globs,
	// and visual trigger_globs.
	// CompletedReviewSwarmRunID and CompletedReviewFingerprint identify a previously
	// completed clean review/final_review swarm run and its workspace fingerprint so the
	// 2-stage reviewer can reuse it instead of launching a duplicate swarm on the same workspace.
	CompletedReviewSwarmRunID  string
	CompletedReviewFingerprint string
	DeltaSnapshot              *ship.WorktreeDeltaSnapshot
	// ImplSwarmReviewRounds optionally overrides the resolved implementation Swarm review
	// round policy (0 = skip swarms, 1..50 = finite cap, -1 = unlimited until zero findings).
	// nil falls back to the settingsProvider()-resolved policy, or
	// config.DefaultImplSwarmReviewRounds when no settings provider is wired.
	ImplSwarmReviewRounds *int
}

// GateRunResult summarizes the complete Tier 4 gate evaluation.
type GateRunResult struct {
	VerificationStatus string // "passed" | "failed" | "rolled_back" | "infra_error"
	AttentionState     string // "" | "blocked" | "handoff"
	MatchedSubsystems  []string
	GateOutcomes       []ExecOutcome
	VisualResult       *visual.EvaluationResult
	ReviewVerdict      ReviewVerdictRecord
	ProbeOutcomes      []ProbeOutcome
	ReplanTriggered    bool
	ReplanFingerprint  string
	ReplanDelta        string
	HandoffCardIDs     []string
	MiddlewareOutput   string
	Err                error
}

// GateOption configures GateRunner.
type GateOption func(*GateRunner)

// WithGateStore attaches SQLite store for strikes, attention_state, checkpoints, and handoff cards.
func WithGateStore(store *db.Store) GateOption {
	return func(g *GateRunner) { g.store = store }
}

// WithGateBlobs attaches CAS blob store for VisualEvidence manifests and diffs.
func WithGateBlobs(bs *blobs.Store) GateOption {
	return func(g *GateRunner) { g.blobs = bs }
}

// WithGatePolicy attaches Policy Broker for 3-Strike accounting.
func WithGatePolicy(broker *policy.Broker) GateOption {
	return func(g *GateRunner) { g.policy = broker }
}

// WithGateEventBus attaches EventBus for Tier 1 handoffs and gate events.
func WithGateEventBus(bus *notify.EventBus) GateOption {
	return func(g *GateRunner) { g.bus = bus }
}

// WithGateOutbox attaches OutboxWorker for Tier 1 handoff notifications.
func WithGateOutbox(ob *notify.OutboxWorker) GateOption {
	return func(g *GateRunner) { g.outbox = ob }
}

// WithGateReviewer attaches a 2-stage adversarial reviewer implementation.
func WithGateReviewer(r Reviewer) GateOption {
	return func(g *GateRunner) { g.reviewer = r }
}

// WithGateMiddleware attaches an acp.MiddlewareChain.
func WithGateMiddleware(chain *acp.MiddlewareChain) GateOption {
	return func(g *GateRunner) { g.middleware = chain }
}

// WithGateClock injects a deterministic Clock.
func WithGateClock(clock config.Clock) GateOption {
	return func(g *GateRunner) {
		if clock != nil {
			g.clock = clock
		}
	}
}

// WithGateKnowledgeDir attaches an optional knowledgeDir for pre-linting captured review proposals.
func WithGateKnowledgeDir(dir string) GateOption {
	return func(g *GateRunner) { g.knowledgeDir = strings.TrimSpace(dir) }
}

// WithGateLinterOptions configures knowledge.LinterOptions for pre-linting captured review proposals.
func WithGateLinterOptions(opts knowledge.LinterOptions) GateOption {
	return func(g *GateRunner) { g.linterOpts = opts }
}

// WithGateLearningConfig configures LearningConfig for Stage 2 adaptive effort escalation.
func WithGateLearningConfig(cfg config.LearningConfig) GateOption {
	return func(g *GateRunner) { g.learningCfg = cfg }
}

// WithSwarmReviewer attaches a lens-only review swarm runner that runs concurrently with
// Stage 1 of the 2-stage adversarial review. Its findings are surfaced to Stage 2 only as
// untrusted candidates, and swarm errors or timeouts never fail the gate closed.
func WithSwarmReviewer(r SwarmReviewRunner) GateOption {
	return func(g *GateRunner) { g.swarmReviewer = r }
}

// WithSettingsProvider attaches a live user settings provider used to read
// review_swarm_enabled. A nil provider means the review swarm is enabled.
func WithSettingsProvider(fn func() config.UserSettings) GateOption {
	return func(g *GateRunner) { g.settingsProvider = fn }
}

// WithOnAttentionChanged registers a callback invoked after the gate successfully
// commits an attention_state transition for a non-flow-worker session. It is called
// with the session ID and the new attention_state value, and is never invoked when
// the UPDATE affected zero rows (for example a flow worker session the gate is not
// allowed to overwrite).
func WithOnAttentionChanged(fn func(sessionID, attentionState string)) GateOption {
	return func(g *GateRunner) { g.onAttentionChanged = fn }
}

type replanEntry struct {
	maxSame int
	tracker *acp.ReplanTracker
}

// GateRunner orchestrates pre-gate policy, [[gates]], [[visual_checks]],
// 2-stage adversarial reviewer, workflow_policy.middleware, replan tracking, and [[post_apply_probes]].
type GateRunner struct {
	backend      ExecutionBackend
	store        *db.Store
	blobs        *blobs.Store
	policy       *policy.Broker
	bus          *notify.EventBus
	outbox       *notify.OutboxWorker
	reviewer     Reviewer
	middleware   *acp.MiddlewareChain
	clock        config.Clock
	knowledgeDir string
	linterOpts   knowledge.LinterOptions
	learningCfg  config.LearningConfig

	// swarmReviewer optionally runs a lens-only review swarm concurrently with Stage 1.
	swarmReviewer SwarmReviewRunner
	// settingsProvider optionally supplies live user settings (for review_swarm_enabled).
	settingsProvider func() config.UserSettings
	// onAttentionChanged is optionally invoked after an attention_state transition is committed.
	onAttentionChanged func(sessionID, attentionState string)

	mu      sync.Mutex
	replans map[string]replanEntry
}

// NewGateRunner constructs a Tier 4 GateRunner.
func NewGateRunner(backend ExecutionBackend, opts ...GateOption) *GateRunner {
	if backend == nil {
		backend = NewLocalExecutor(config.ExecutionConfig{})
	}
	g := &GateRunner{
		backend: backend,
		clock:   config.RealClock{},
		replans: make(map[string]replanEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

func (g *GateRunner) resetReplanTracker(sessionID string) {
	g.mu.Lock()
	entry, ok := g.replans[sessionID]
	g.mu.Unlock()
	if ok {
		entry.tracker.Reset()
	}
}

func (g *GateRunner) replanTrackerFor(sessionID string, maxSame int) *acp.ReplanTracker {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.replans[sessionID]
	if !ok || entry.maxSame != maxSame {
		entry = replanEntry{
			maxSame: maxSame,
			tracker: acp.NewReplanTracker(maxSame),
		}
		g.replans[sessionID] = entry
	}
	return entry.tracker
}

// EvaluatePrePolicy enforces max_subsystems_per_wave and reproduce_before_fix.
func EvaluatePrePolicy(repoCfg config.ProjectRepoConfig, taskKind, reproEvidenceRef string, changedFiles []string) ([]string, error) {
	subSet := make(map[string]bool)
	for _, file := range changedFiles {
		for name, patterns := range repoCfg.SubsystemGlobs {
			for _, pat := range patterns {
				ok, err := glob.MatchGlobstar(pat, file)
				if err != nil {
					return nil, fmt.Errorf("gate: invalid subsystem glob %s=%q: %w", name, pat, err)
				}
				if ok {
					subSet[name] = true
					break
				}
			}
		}
	}
	subs := make([]string, 0, len(subSet))
	for s := range subSet {
		subs = append(subs, s)
	}
	sort.Strings(subs)

	if repoCfg.Policy.MaxSubsystemsPerWave > 0 && len(subs) > repoCfg.Policy.MaxSubsystemsPerWave {
		return subs, fmt.Errorf("%w: touched %d (%s), max %d",
			ErrTooManySubsystems, len(subs), strings.Join(subs, ","), repoCfg.Policy.MaxSubsystemsPerWave)
	}
	if repoCfg.Policy.ReproduceBeforeFix && taskKind == "bugfix" && strings.TrimSpace(reproEvidenceRef) == "" {
		return subs, ErrMissingReproProof
	}
	return subs, nil
}

// resolveGateDelta resolves the single post-turn worktree delta snapshot for one gate pass.
//
// When the request already carries a DeltaSnapshot it is reused verbatim. Otherwise, if the
// caller supplied neither changed files nor changed lines and WorktreePath is a usable git
// worktree, exactly one ship.CaptureWorktreeDeltaSnapshot is captured and shared by every
// downstream check (150-line review threshold, sensitive_globs, visual trigger_globs, and the
// 2-stage reviewer). Caller-supplied values always win.
//
// A failed capture inside a real git worktree is returned as an error so the gate fails closed
// instead of silently grading an empty delta. A worktree without a `.git` marker (the plain
// temp directories used by unit tests) keeps the previous lenient behaviour and leaves the
// request untouched.
func resolveGateDelta(ctx context.Context, req GateRunRequest) (GateRunRequest, *ship.WorktreeDeltaSnapshot, error) {
	snap := req.DeltaSnapshot
	worktreePath := strings.TrimSpace(req.WorktreePath)
	needDelta := len(req.ChangedFiles) == 0 && req.ChangedLines == 0
	// Cross-run review-swarm dedup compares the completed review swarm's fingerprint with a
	// fresh worktree delta snapshot, so a request carrying CompletedReviewFingerprint must
	// capture one even when the caller already supplied changed files/lines.
	needDedupSnapshot := strings.TrimSpace(req.CompletedReviewFingerprint) != ""
	if snap == nil && worktreePath != "" && (needDelta || needDedupSnapshot) {
		// Swarm digests compute their workspace fingerprint against base "" (HEAD), so a
		// dedup snapshot captured without an explicit BaseSHA uses the same base and the
		// fingerprints match on an unchanged worktree.
		captured, cerr := ship.CaptureWorktreeDeltaSnapshot(ctx, worktreePath, req.BaseSHA)
		if cerr != nil {
			if hasGitWorktreeMarker(worktreePath) {
				return req, nil, fmt.Errorf("%w: capture worktree delta for %s: %w",
					ErrWorktreeDeltaUnavailable, worktreePath, cerr)
			}
		} else {
			snap = captured
		}
	}
	if snap == nil {
		return req, nil, nil
	}
	req.DeltaSnapshot = snap
	if len(req.ChangedFiles) == 0 && len(snap.ChangedPaths) > 0 {
		req.ChangedFiles = snap.CloneChangedPaths()
	}
	if req.ChangedLines == 0 && snap.DiffTotalLines > 0 {
		req.ChangedLines = snap.DiffTotalLines
	}
	return req, snap, nil
}

// Run executes the full Tier 4 gate sequence.
func (g *GateRunner) Run(ctx context.Context, req GateRunRequest) (GateRunResult, error) {
	res := GateRunResult{
		VerificationStatus: "passed",
		ReviewVerdict:      ReviewVerdictRecord{Verdict: "skipped"},
	}

	req, _, deltaErr := resolveGateDelta(ctx, req)
	if deltaErr != nil {
		// Fail closed: grading an empty delta would silently pass gates, the reviewer
		// threshold, and sensitive_globs checks against a worktree we could not measure.
		res.VerificationStatus = "infra_error"
		res.Err = deltaErr
		g.applyStrikeAndReplan(ctx, req, policy.GateInfraError, "", &res)
		return res, deltaErr
	}

	if g.middleware != nil && req.MiddlewareText != "" {
		pre, merr := g.middleware.RunPrePrompt(ctx, req.Profile.WorkflowPolicy.Middleware, acp.MiddlewareContext{
			SessionID: req.SessionID,
			TurnSeq:   req.TurnSeq,
			RoleID:    string(config.RoleImplementer),
		}, req.MiddlewareText)
		if merr != nil {
			res.VerificationStatus = "failed"
			res.Err = merr
			return res, merr
		}
		res.MiddlewareOutput = pre
	}

	subs, perr := EvaluatePrePolicy(req.RepoConfig, req.TaskKind, req.ReproEvidenceRef, req.ChangedFiles)
	res.MatchedSubsystems = subs
	if perr != nil {
		res.VerificationStatus = "failed"
		res.Err = perr
		g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, perr.Error(), &res)
		return res, perr
	}

	// Execute mechanical [[gates]].
	gateSummaryParts := make([]string, 0, len(req.RepoConfig.Gates))
	for _, gs := range req.RepoConfig.Gates {
		out, oerr := g.backend.SubmitOrRun(ctx, ExecRequest{
			SessionID:    req.SessionID,
			Cmd:          gs.Cmd,
			WorktreePath: req.WorktreePath,
			Backend:      gs.Backend,
			LockClass:    gs.LockClass,
			Kind:         "flow",
		})
		res.GateOutcomes = append(res.GateOutcomes, out)
		if oerr != nil && out.Status == "" {
			res.VerificationStatus = "infra_error"
			res.Err = oerr
			g.applyStrikeAndReplan(ctx, req, policy.GateInfraError, "", &res)
			return res, oerr
		}
		switch out.Status {
		case ExecStatusPassed:
			gateSummaryParts = append(gateSummaryParts, gs.Name+" pass")
		case ExecStatusDetachedQueued, ExecStatusDetachedRunning:
			res.VerificationStatus = "waiting_exec"
			res.AttentionState = "waiting_exec"
			return res, nil
		case ExecStatusInfraError:
			res.VerificationStatus = "infra_error"
			res.Err = fmt.Errorf("gate %s infra_error: %s", gs.Name, out.InfraReason)
			g.applyStrikeAndReplan(ctx, req, policy.GateInfraError, "", &res)
			return res, res.Err
		case ExecStatusCanceled:
			res.VerificationStatus = "failed"
			res.Err = context.Canceled
			return res, context.Canceled
		default:
			errMsg := strings.TrimSpace(out.Stderr + "\n" + out.Output)
			if errMsg == "" {
				errMsg = fmt.Sprintf("gate %s exited %d", gs.Name, out.ExitCode)
			}
			res.VerificationStatus = "failed"
			res.Err = fmt.Errorf("%w: %s (exit %d)", ErrGateFailed, gs.Name, out.ExitCode)
			g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, errMsg, &res)
			return res, res.Err
		}
	}

	// Reconcile [[visual_checks]] from req.RepoConfig.VisualChecks with req.VisualInputs so
	// non-matching trigger_globs skip cleanly and triggered missing artifacts fail closed.
	visualInputs := reconcileVisualInputs(req)
	if len(visualInputs) > 0 {
		eval := visual.NewEvaluator(g.blobs, g.store, g.clock)
		vRes, verr := eval.RunChecks(ctx, req.BaseSHA, req.HeadSHA, strings.Join(gateSummaryParts, " · "), visualInputs)
		if verr != nil {
			res.VerificationStatus = "infra_error"
			res.Err = verr
			g.applyStrikeAndReplan(ctx, req, policy.GateInfraError, "", &res)
			return res, verr
		}
		res.VisualResult = &vRes
		if err := eval.PersistCheckpointEvidence(ctx, req.SessionID, req.TurnSeq, vRes); err != nil {
			res.VerificationStatus = "infra_error"
			res.Err = err
			return res, err
		}
		if vRes.OverallStatus == visual.StatusInfraError {
			res.VerificationStatus = "infra_error"
			if vRes.StrikeIncrement > 0 {
				g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, "visual check infra_error (fail_with_strike)", &res)
			} else {
				g.applyStrikeAndReplan(ctx, req, policy.GateInfraError, "", &res)
			}
			res.Err = errors.New("gate: visual check infra_error")
			return res, res.Err
		}
		if vRes.OverallStatus == visual.StatusFailed {
			res.VerificationStatus = "failed"
			if vRes.Blocked {
				res.AttentionState = "blocked"
				g.setSessionAttention(ctx, req.SessionID, "blocked", "visual inspection unresolved after 2 rounds")
				res.Err = ErrVisualCheckBlocked
			} else {
				res.Err = fmt.Errorf("%w: visual checks failed", ErrGateFailed)
			}
			g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, "visual check failed", &res)
			return res, res.Err
		}
	}

	// Determine whether 2-stage adversarial reviewer fires.
	needReview, rerr := ShouldTriggerReview(req.RepoConfig.Policy.SensitiveGlobs, req.Profile.WorkflowPolicy.ReviewStrictness, req.ChangedFiles, req.ChangedLines)
	if rerr != nil {
		res.VerificationStatus = "failed"
		res.Err = rerr
		return res, rerr
	}
	if needReview && g.reviewer != nil {
		rv, blocked, err := g.runTwoStageReview(ctx, req)
		res.ReviewVerdict = rv
		g.persistReviewVerdict(ctx, req.SessionID, req.TurnSeq, rv)
		if g.store != nil && (len(rv.Findings) > 0 || len(rv.ResolvedFindings) > 0) {
			if _, cerr := CaptureReviewFindingsAsProposals(
				ctx, g.store, req.SessionID, req.TurnSeq, nil, req.ChangedFiles, rv, g.knowledgeDir, g.linterOpts,
			); cerr != nil {
				if err != nil {
					err = errors.Join(err, cerr)
				} else {
					res.VerificationStatus = "failed"
					res.Err = cerr
					return res, cerr
				}
			}
		}
		if err != nil {
			res.VerificationStatus = "failed"
			res.Err = err
			if blocked {
				res.AttentionState = "blocked"
				g.setSessionAttention(ctx, req.SessionID, "blocked", err.Error())
			}
			g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, err.Error(), &res)
			return res, err
		}
	}

	// Execute [[post_apply_probes]] with strict {pre_apply_ref} token validation and timeout rollback.
	for _, probe := range req.RepoConfig.PostApplyProbes {
		po, cardID, perr := g.runPostApplyProbe(ctx, req.SessionID, req.TurnSeq, req.WorktreePath, probe, req.OnProbeStarted)
		res.ProbeOutcomes = append(res.ProbeOutcomes, po)
		if cardID != "" {
			res.HandoffCardIDs = append(res.HandoffCardIDs, cardID)
		}
		if po.VerificationStatus == "rolled_back" {
			res.VerificationStatus = "rolled_back"
			res.Err = perr
			g.applyStrikeAndReplan(ctx, req, policy.GateCodeFailure, po.Error, &res)
			return res, perr
		}
		if po.VerificationStatus == "failed" {
			res.VerificationStatus = "failed"
			res.AttentionState = "handoff"
			res.Err = perr
			return res, perr
		}
	}

	if g.middleware != nil && res.MiddlewareOutput != "" {
		post, merr := g.middleware.RunPostResponse(ctx, req.Profile.WorkflowPolicy.Middleware, acp.MiddlewareContext{
			SessionID: req.SessionID,
			TurnSeq:   req.TurnSeq,
			RoleID:    string(config.RoleImplementer),
		}, res.MiddlewareOutput)
		if merr != nil {
			res.VerificationStatus = "failed"
			res.Err = merr
			return res, merr
		}
		res.MiddlewareOutput = post
	}

	g.applyStrikeAndReplan(ctx, req, policy.GatePassed, "", &res)
	return res, nil
}

func (g *GateRunner) applyStrikeAndReplan(
	ctx context.Context,
	req GateRunRequest,
	outcome policy.GateOutcome,
	rawErr string,
	res *GateRunResult,
) {
	if g.policy != nil && req.PolicyContext != nil {
		g.policy.RecordGateOutcome(req.PolicyContext, outcome)
	}
	if g.store != nil && req.SessionID != "" {
		switch outcome {
		case policy.GatePassed:
			if _, err := g.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET consecutive_gate_failures = 0, updated_at = ? WHERE id = ?;`,
				g.clock.Now().Unix(), req.SessionID,
			); err != nil {
				return
			}
		case policy.GateCodeFailure:
			if _, err := g.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET consecutive_gate_failures = consecutive_gate_failures + 1, updated_at = ? WHERE id = ?;`,
				g.clock.Now().Unix(), req.SessionID,
			); err != nil {
				return
			}
			var strikes int
			if qerr := g.store.Reader().QueryRowContext(ctx,
				`SELECT consecutive_gate_failures FROM sessions WHERE id = ?;`,
				req.SessionID,
			).Scan(&strikes); qerr == nil && strikes >= 3 {
				res.AttentionState = "blocked"
				g.setSessionAttention(ctx, req.SessionID, "blocked", "3-strike edit hard lock active")
			}
		case policy.GateInfraError:
			// Intentionally do not increment consecutive_gate_failures.
		}
	}
	if outcome == policy.GatePassed {
		g.resetReplanTracker(req.SessionID)
		return
	}
	if outcome == policy.GateCodeFailure && rawErr != "" && req.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan > 0 {
		tracker := g.replanTrackerFor(req.SessionID, req.Profile.WorkflowPolicy.MaxSameErrorBeforeReplan)
		trig, fp, delta := tracker.RecordFailure(rawErr, req.WorktreePath)
		res.ReplanTriggered = trig
		res.ReplanFingerprint = fp
		res.ReplanDelta = delta
		if trig {
			if req.PolicyContext != nil {
				req.PolicyContext.ReplanRequired = true
			}
			if g.store != nil && req.SessionID != "" {
				if _, err := g.store.InsertEvent(ctx, db.EventRecord{
					SessionID:   req.SessionID,
					TurnSeq:     req.TurnSeq,
					Layer:       1,
					Kind:        "state_delta",
					SummaryText: delta,
					CreatedAt:   g.clock.Now().Unix(),
				}); err != nil {
					return
				}
			}
		}
	}
}

func (g *GateRunner) setSessionAttention(ctx context.Context, sessionID, state, summary string) {
	if g.store == nil || sessionID == "" {
		return
	}
	// Flow worker sessions own their attention_state inside the flow engine, so the
	// WHERE clause narrows the write to user-facing sessions and leaves flow workers
	// untouched instead of clobbering them from the gate path. Archived sessions are
	// terminal and must never be revived by a late gate verdict; the guard is written
	// NULL-safe (`COALESCE(attention_state, '') != 'archived'`) so a legacy row with a
	// NULL state is never treated as non-archived by accident, and it matches the
	// predicate documented in docs/design.md verbatim. Running/waiting_exec stay
	// writable because post-turn gates legitimately run during an active turn.
	res, err := g.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = ?, attention_summary = ?, updated_at = ? WHERE id = ? AND COALESCE(attention_state, '') != 'archived' AND COALESCE(source, '') != 'flow' AND TRIM(COALESCE(flow_node_id, '')) = '';`,
		state, summary, g.clock.Now().Unix(), sessionID,
	)
	if err != nil {
		log.Printf("gate: setSessionAttention session=%s state=%s: %v", sessionID, state, err)
		return
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		log.Printf("gate: setSessionAttention session=%s rows affected: %v", sessionID, aerr)
		return
	}
	if affected > 0 && g.onAttentionChanged != nil {
		g.onAttentionChanged(sessionID, state)
	}
}

func (g *GateRunner) persistReviewVerdict(ctx context.Context, sessionID string, turnSeq int, rv ReviewVerdictRecord) {
	if g.store == nil || sessionID == "" {
		return
	}
	raw, err := json.Marshal(rv)
	if err != nil {
		return
	}
	if _, uerr := g.store.Writer().ExecContext(ctx,
		`UPDATE checkpoints SET review_verdict_json = ? WHERE session_id = ? AND turn_seq = ?;`,
		string(raw), sessionID, turnSeq,
	); uerr != nil {
		return
	}
}

// ReflectOptions configures offline contrastive reflection over core.db history.
type ReflectOptions struct {
	SessionID     string
	ProjectID     string
	SinceUnix     int64
	MaxProposals  int
	KnowledgeDir  string
	LinterOptions knowledge.LinterOptions
	Critic        Reviewer
	Clock         config.Clock
}

// ReflectSummary reports signals scanned and proposals captured by ReflectFromHistory.
type ReflectSummary struct {
	KeepBase            bool     `json:"keep_base"`
	ScannedCheckpoints  int      `json:"scanned_checkpoints"`
	ScannedFlowNodes    int      `json:"scanned_flow_nodes"`
	ReviewFindingsSeen  int      `json:"review_findings_seen"`
	GateRecoveriesSeen  int      `json:"gate_recoveries_seen"`
	ToolFailuresSeen    int      `json:"tool_failures_seen"`
	HumanUnlocksSeen    int      `json:"human_unlocks_seen"`
	VisualFailuresSeen  int      `json:"visual_failures_seen"`
	HandoffErrorsSeen   int      `json:"handoff_errors_seen"`
	FlowRepairsSeen     int      `json:"flow_repairs_seen"`
	RollbacksSeen       int      `json:"rollbacks_seen"`
	ProposalsInserted   int      `json:"proposals_inserted"`
	ProposalsDeduped    int      `json:"proposals_deduped"`
	LintFailedCount     int      `json:"lint_failed_count"`
	CriticPassedCount   int      `json:"critic_passed_count"`
	CriticFailedCount   int      `json:"critic_failed_count"`
	InsertedProposalIDs []string `json:"inserted_proposal_ids,omitempty"`
}

type proposalInput struct {
	ProjectID      *string
	SessionID      *string
	SourceKind     string
	SourceDedupKey string
	Dimension      string
	TargetKind     string
	TargetPath     string
	Lesson         string
	TitlePrefix    string
	EvidenceRef    string
	EvidenceObj    map[string]any
	ChangedFiles   []string
	Confidence     string
	FactKind       string
}

type taggedReviewFinding struct {
	text  string
	state string // "resolved" | "unresolved"
}

func collectTaggedReviewFindings(rv ReviewVerdictRecord) []taggedReviewFinding {
	seen := make(map[string]bool, len(rv.ResolvedFindings)+len(rv.Findings))
	out := make([]taggedReviewFinding, 0, len(rv.ResolvedFindings)+len(rv.Findings))
	for _, raw := range rv.ResolvedFindings {
		s := normalizeSingleLine(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, taggedReviewFinding{text: s, state: "resolved"})
	}
	for _, raw := range rv.Findings {
		s := normalizeSingleLine(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, taggedReviewFinding{text: s, state: "unresolved"})
	}
	return out
}

func lookupSessionContext(ctx context.Context, store *db.Store, sessionID string) (sessPtr *string, projPtr *string, err error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil, nil
	}
	var primaryProj sql.NullString
	qerr := store.Reader().QueryRowContext(ctx,
		`SELECT primary_project_id FROM sessions WHERE id = ?;`, sid,
	).Scan(&primaryProj)
	if errors.Is(qerr, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if qerr != nil {
		return nil, nil, fmt.Errorf("gate: lookup session %s: %w", sid, qerr)
	}
	sCopy := sid
	sessPtr = &sCopy
	if primaryProj.Valid && strings.TrimSpace(primaryProj.String) != "" {
		pCopy := strings.TrimSpace(primaryProj.String)
		projPtr = &pCopy
	}
	return sessPtr, projPtr, nil
}

// CaptureReviewFindingsAsProposals converts every finding discovered during 2-stage adversarial review
// (both unresolved Findings and caught-and-fixed ResolvedFindings) into pre-linted pending
// knowledge_proposals rows without mutating any file on disk.
func CaptureReviewFindingsAsProposals(
	ctx context.Context,
	store *db.Store,
	sessionID string,
	turnSeq int,
	projectID *string,
	changedFiles []string,
	rv ReviewVerdictRecord,
	knowledgeDir string,
	linterOpts ...knowledge.LinterOptions,
) (int, error) {
	if store == nil {
		return 0, errors.New("gate: nil db store")
	}
	tagged := collectTaggedReviewFindings(rv)
	if len(tagged) == 0 {
		return 0, nil
	}

	var opts knowledge.LinterOptions
	if len(linterOpts) > 0 {
		opts = linterOpts[0]
	}

	sessPtr, lookedUpProj, err := lookupSessionContext(ctx, store, sessionID)
	if err != nil {
		return 0, err
	}
	projPtr := projectID
	if projPtr == nil {
		projPtr = lookedUpProj
	}

	insertedCount := 0
	for _, item := range tagged {
		conf := "medium"
		if item.state == "resolved" {
			conf = "high"
		}
		dedupKey := reviewFindingDedupKey(sessionID, turnSeq, item.text)
		evRef := sanitizeEvidenceRef(fmt.Sprintf("review:%s:t%d", strings.TrimSpace(sessionID), turnSeq))
		prop := buildValidatedProposal(proposalInput{
			ProjectID:      projPtr,
			SessionID:      sessPtr,
			SourceKind:     "review_finding",
			SourceDedupKey: dedupKey,
			Lesson:         item.text,
			TitlePrefix:    "Review lesson",
			EvidenceRef:    evRef,
			EvidenceObj: map[string]any{
				"source":        "checkpoint_review",
				"session_id":    sessionID,
				"turn_seq":      turnSeq,
				"verdict":       rv.Verdict,
				"stage1":        rv.Stage1,
				"stage2":        rv.Stage2,
				"rounds":        rv.Rounds,
				"finding_state": item.state,
				"changed_files": changedFiles,
			},
			ChangedFiles: changedFiles,
			Confidence:   conf,
			FactKind:     "review_lesson",
		}, knowledgeDir, opts, 0)
		prop.CriticVerdict = "skipped"

		inserted, _, ierr := store.InsertKnowledgeProposal(ctx, prop)
		if ierr != nil {
			return insertedCount, fmt.Errorf("gate: capture review finding proposal: %w", ierr)
		}
		if inserted {
			insertedCount++
		}
	}
	return insertedCount, nil
}

// ReflectFromHistory performs offline contrastive reflection over core.db history, harvesting:
//   - review findings (both findings and resolved_findings) from checkpoints.review_verdict_json
//     and flow_nodes.review_verdict_json, and
//   - gate failure->pass recovery pairs (and 3-strike recoveries) from checkpoints/sessions.
//
// It defaults to KEEP_BASE (0 proposals inserted when no actionable signals exist),
// pre-validates every proposal with internal/knowledge linters without mutating disk files,
// deduplicates idempotently via source_dedup_key, and optionally invokes opts.Critic with
// EvidenceDataBoundaryPrompt.
func ReflectFromHistory(ctx context.Context, store *db.Store, opts ReflectOptions) (ReflectSummary, error) {
	if store == nil {
		return ReflectSummary{}, errors.New("gate: nil db store")
	}
	summary := ReflectSummary{KeepBase: true}

	candidates, counts, err := harvestReflectionCandidates(ctx, store, opts)
	if err != nil {
		return summary, err
	}
	summary.ScannedCheckpoints = counts.scannedCheckpoints
	summary.ScannedFlowNodes = counts.scannedFlowNodes
	summary.ReviewFindingsSeen = counts.reviewFindingsSeen
	summary.GateRecoveriesSeen = counts.gateRecoveriesSeen
	summary.ToolFailuresSeen = counts.toolFailuresSeen
	summary.HumanUnlocksSeen = counts.humanUnlocksSeen
	summary.VisualFailuresSeen = counts.visualFailuresSeen
	summary.HandoffErrorsSeen = counts.handoffErrorsSeen
	summary.FlowRepairsSeen = counts.flowRepairsSeen
	summary.RollbacksSeen = counts.rollbacksSeen

	if len(candidates) == 0 {
		return summary, nil
	}

	var createdAt int64
	if opts.Clock != nil {
		createdAt = opts.Clock.Now().Unix()
	}

	for _, cand := range candidates {
		if opts.MaxProposals > 0 && summary.ProposalsInserted >= opts.MaxProposals {
			break
		}
		prop := buildValidatedProposal(cand, opts.KnowledgeDir, opts.LinterOptions, createdAt)
		if opts.Critic == nil {
			prop.CriticVerdict = "skipped"
		} else {
			prop.CriticVerdict = "pending"
		}
		inserted, propID, ierr := store.InsertKnowledgeProposal(ctx, prop)
		if ierr != nil {
			return summary, fmt.Errorf("gate: insert reflected proposal %s: %w", cand.SourceDedupKey, ierr)
		}
		if !inserted {
			summary.ProposalsDeduped++
			continue
		}
		summary.ProposalsInserted++
		summary.KeepBase = false
		summary.InsertedProposalIDs = append(summary.InsertedProposalIDs, propID)
		if prop.LintStatus == "failed" {
			summary.LintFailedCount++
		}

		if opts.Critic != nil {
			sessID := "reflect"
			if prop.SessionID != nil && *prop.SessionID != "" {
				sessID = *prop.SessionID
			}
			criticPrompt := buildCriticPrompt(prop)
			cResp, cerr := opts.Critic.Review(ctx, ReviewerRequest{
				SessionID:    sessID,
				Stage:        1,
				Round:        0,
				ChangedFiles: cand.ChangedFiles,
				Prompt:       criticPrompt,
			})
			if cerr != nil {
				return summary, fmt.Errorf("gate: critic review proposal %s: %w", propID, cerr)
			}
			verdict := "fail"
			if cResp.Verdict == "pass" {
				verdict = "pass"
				summary.CriticPassedCount++
			} else {
				summary.CriticFailedCount++
			}
			notes := strings.Join(dedupStrings(cResp.Findings), "; ")
			if uerr := store.UpdateKnowledgeProposalReview(ctx, propID, prop.LintStatus, prop.LintReport, verdict, notes); uerr != nil {
				return summary, fmt.Errorf("gate: persist critic verdict for proposal %s: %w", propID, uerr)
			}
		}
	}
	return summary, nil
}

func buildCriticPrompt(p db.KnowledgeProposal) string {
	return fmt.Sprintf(
		"%s\n\nCritique the following candidate knowledge proposal extracted from operational history.\n"+
			"Verify that it is accurate, non-speculative, free of secrets or /tmp paths, and appropriate for %s (%s -> %s).\n"+
			"Title: %s\nCue: %s\nLesson: %s\nProposedContent: %s\nLintStatus: %s\nLintReport: %s\nEvidenceJSON: %s\n"+
			"Reply JSON {\"verdict\":\"pass\"|\"fail\",\"findings\":[...]}.",
		EvidenceDataBoundaryPrompt, p.Dimension, p.TargetKind, p.TargetPath,
		p.Title, p.Cue, p.Lesson, p.ProposedContent, p.LintStatus, p.LintReport, p.EvidenceJSON,
	)
}

type checkpointReflectRow struct {
	sessionID         string
	turnSeq           int
	userPrompt        string
	changedFilesText  string
	verification      string
	reviewVerdictJSON string
	createdAt         int64
	projectID         *string
	worktreePath      string
	sessionStrikes    int
}

type harvestCounts struct {
	scannedCheckpoints int
	scannedFlowNodes   int
	reviewFindingsSeen int
	gateRecoveriesSeen int
	toolFailuresSeen   int
	humanUnlocksSeen   int
	visualFailuresSeen int
	handoffErrorsSeen  int
	flowRepairsSeen    int
	rollbacksSeen      int
}

func harvestReflectionCandidates(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
) ([]proposalInput, harvestCounts, error) {
	var candidates []proposalInput
	var counts harvestCounts

	cpRows, err := queryCheckpointsForReflect(ctx, store, opts)
	if err != nil {
		return nil, counts, err
	}
	counts.scannedCheckpoints = len(cpRows)

	maxPassedTurnBySession, err := queryMaxPassedTurnBySession(ctx, store, opts)
	if err != nil {
		return nil, counts, err
	}

	// Group checkpoints by session in turn_seq ascending order.
	var sessOrder []string
	bySess := make(map[string][]checkpointReflectRow)
	for _, row := range cpRows {
		if _, exists := bySess[row.sessionID]; !exists {
			sessOrder = append(sessOrder, row.sessionID)
		}
		bySess[row.sessionID] = append(bySess[row.sessionID], row)
	}

	for _, sid := range sessOrder {
		rows := bySess[sid]
		lastPassedIdx := -1
		for idx, row := range rows {
			if row.verification == "passed" {
				lastPassedIdx = idx
			}
		}
		var failedStreak []checkpointReflectRow
		for idx, row := range rows {
			changedFiles := parseChangedFilesText(row.changedFilesText)
			// 1a. Harvest checkpoint review findings (both findings AND resolved_findings).
			if strings.TrimSpace(row.reviewVerdictJSON) != "" {
				var rv ReviewVerdictRecord
				if jerr := json.Unmarshal([]byte(row.reviewVerdictJSON), &rv); jerr != nil {
					return nil, counts, fmt.Errorf("gate: decode checkpoint review_verdict_json (%s:%d): %w", row.sessionID, row.turnSeq, jerr)
				}
				tagged := collectTaggedReviewFindings(rv)
				for _, item := range tagged {
					counts.reviewFindingsSeen++
					conf := "medium"
					if item.state == "resolved" {
						conf = "high"
					}
					sCopy := row.sessionID
					candidates = append(candidates, proposalInput{
						ProjectID:      row.projectID,
						SessionID:      &sCopy,
						SourceKind:     "review_finding",
						SourceDedupKey: reviewFindingDedupKey(row.sessionID, row.turnSeq, item.text),
						Lesson:         item.text,
						TitlePrefix:    "Review lesson",
						EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("review:%s:t%d", row.sessionID, row.turnSeq)),
						EvidenceObj: map[string]any{
							"source":        "checkpoint_review",
							"session_id":    row.sessionID,
							"turn_seq":      row.turnSeq,
							"verdict":       rv.Verdict,
							"rounds":        rv.Rounds,
							"finding_state": item.state,
							"changed_files": changedFiles,
						},
						ChangedFiles: changedFiles,
						Confidence:   conf,
						FactKind:     "review_lesson",
					})
				}
			}

			// 1b. Track gate failure -> pass contrastive pairs and 3-strike recoveries.
			switch row.verification {
			case "failed", "rolled_back":
				failedStreak = append(failedStreak, row)
			case "passed":
				if len(failedStreak) > 0 || (row.sessionStrikes >= 3 && idx == lastPassedIdx) {
					cand, err := buildGateRecoveryCandidate(ctx, store, failedStreak, row, changedFiles)
					if err != nil {
						return nil, counts, err
					}
					counts.gateRecoveriesSeen++
					candidates = append(candidates, cand)
					failedStreak = nil
				}
			}
		}
	}

	// 2. Harvest flow_nodes.review_verdict_json findings.
	fnCandidates, scannedFN, fnRevSeen, err := harvestFlowNodeReviews(ctx, store, opts)
	if err != nil {
		return nil, counts, err
	}
	counts.scannedFlowNodes += scannedFN
	counts.reviewFindingsSeen += fnRevSeen
	candidates = append(candidates, fnCandidates...)

	// 3. Harvest recurring tool failures (MCP / ACP native / PreToolUse + TurnTrace fallback).
	tfCandidates, tfSeen, err := harvestToolFailures(ctx, store, opts, maxPassedTurnBySession)
	if err != nil {
		return nil, counts, err
	}
	counts.toolFailuresSeen = tfSeen
	candidates = append(candidates, tfCandidates...)

	// 4. Harvest non-trivial human 3-strike unlock guidance.
	huCandidates, huSeen, err := harvestHumanUnlocks(ctx, store, opts, maxPassedTurnBySession)
	if err != nil {
		return nil, counts, err
	}
	counts.humanUnlocksSeen = huSeen
	candidates = append(candidates, huCandidates...)

	// 5. Harvest Stage B2 DOM invariant violations and Stage B3 VLM findings from visual manifests.
	visCandidates, visSeen, err := harvestVisualFailures(ctx, store, opts)
	if err != nil {
		return nil, counts, err
	}
	counts.visualFailuresSeen = visSeen
	candidates = append(candidates, visCandidates...)

	// 6. Harvest post-apply rollbacks and handoff/probe errors.
	hpCandidates, handoffErrSeen, rollbackSeen, err := harvestHandoffAndProbeFailures(ctx, store, opts, cpRows, maxPassedTurnBySession)
	if err != nil {
		return nil, counts, err
	}
	counts.handoffErrorsSeen = handoffErrSeen
	counts.rollbacksSeen = rollbackSeen
	candidates = append(candidates, hpCandidates...)

	// 7. Harvest auto-repaired flow exec gate failures.
	frCandidates, frScanned, frSeen, err := harvestFlowRepairs(ctx, store, opts)
	if err != nil {
		return nil, counts, err
	}
	counts.scannedFlowNodes += frScanned
	counts.flowRepairsSeen = frSeen
	candidates = append(candidates, frCandidates...)

	return candidates, counts, nil
}

func queryCheckpointsForReflect(ctx context.Context, store *db.Store, opts ReflectOptions) ([]checkpointReflectRow, error) {
	query := `
		SELECT c.session_id, c.turn_seq, c.user_prompt_raw, c.changed_files_text,
		       c.verification_status, COALESCE(c.review_verdict_json, ''), c.created_at,
		       s.primary_project_id, COALESCE(s.worktree_path, ''), COALESCE(s.consecutive_gate_failures, 0)
		FROM checkpoints c
		LEFT JOIN sessions s ON s.id = c.session_id
		WHERE 1=1`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND c.session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND s.primary_project_id = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND c.created_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY c.session_id ASC, c.turn_seq ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("gate: query checkpoints for reflect: %w", err)
	}
	var out []checkpointReflectRow
	for rows.Next() {
		var r checkpointReflectRow
		var proj sql.NullString
		if serr := rows.Scan(
			&r.sessionID, &r.turnSeq, &r.userPrompt, &r.changedFilesText,
			&r.verification, &r.reviewVerdictJSON, &r.createdAt,
			&proj, &r.worktreePath, &r.sessionStrikes,
		); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan checkpoint for reflect: %w", serr), cerr)
		}
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			r.projectID = &p
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate checkpoints for reflect: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close checkpoint reflect rows: %w", cerr)
	}
	return out, nil
}

func harvestFlowNodeReviews(ctx context.Context, store *db.Store, opts ReflectOptions) ([]proposalInput, int, int, error) {
	query := `
		SELECT id, run_id, project_id, worker_session_id, title, COALESCE(review_verdict_json, '')
		FROM flow_nodes
		WHERE review_verdict_json IS NOT NULL AND trim(review_verdict_json) != '' AND node_kind != 'select'`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND worker_session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND project_id = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND updated_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY updated_at ASC, id ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("gate: query flow_nodes for reflect: %w", err)
	}
	var out []proposalInput
	scanned := 0
	seenFindings := 0
	for rows.Next() {
		var (
			nodeID     string
			runID      string
			projID     sql.NullString
			workerSess sql.NullString
			title      string
			rawVerdict string
		)
		if serr := rows.Scan(&nodeID, &runID, &projID, &workerSess, &title, &rawVerdict); serr != nil {
			cerr := rows.Close()
			return nil, scanned, seenFindings, errors.Join(fmt.Errorf("gate: scan flow_node for reflect: %w", serr), cerr)
		}
		scanned++
		var rv ReviewVerdictRecord
		if jerr := json.Unmarshal([]byte(rawVerdict), &rv); jerr != nil {
			cerr := rows.Close()
			return nil, scanned, seenFindings, errors.Join(fmt.Errorf("gate: decode flow_node review_verdict_json (%s): %w", nodeID, jerr), cerr)
		}
		var projPtr, sessPtr *string
		if projID.Valid && strings.TrimSpace(projID.String) != "" {
			p := strings.TrimSpace(projID.String)
			projPtr = &p
		}
		if workerSess.Valid && strings.TrimSpace(workerSess.String) != "" {
			s := strings.TrimSpace(workerSess.String)
			sessPtr = &s
		}
		for _, item := range collectTaggedReviewFindings(rv) {
			seenFindings++
			conf := "medium"
			if item.state == "resolved" {
				conf = "high"
			}
			out = append(out, proposalInput{
				ProjectID:      projPtr,
				SessionID:      sessPtr,
				SourceKind:     "review_finding",
				SourceDedupKey: fmt.Sprintf("review:flow:%s:%s", nodeID, sha256Prefix(item.text)),
				Lesson:         item.text,
				TitlePrefix:    "Flow review lesson",
				EvidenceRef:    sanitizeEvidenceRef("flow:" + nodeID),
				EvidenceObj: map[string]any{
					"source":        "flow_node_review",
					"flow_run_id":   runID,
					"flow_node_id":  nodeID,
					"node_title":    title,
					"verdict":       rv.Verdict,
					"rounds":        rv.Rounds,
					"finding_state": item.state,
				},
				Confidence: conf,
				FactKind:   "review_lesson",
			})
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, scanned, seenFindings, errors.Join(fmt.Errorf("gate: iterate flow_nodes for reflect: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, scanned, seenFindings, fmt.Errorf("gate: close flow_node reflect rows: %w", cerr)
	}
	return out, scanned, seenFindings, nil
}

func buildGateRecoveryCandidate(
	ctx context.Context,
	store *db.Store,
	failedStreak []checkpointReflectRow,
	passRow checkpointReflectRow,
	passFiles []string,
) (proposalInput, error) {
	sourceKind := "gate_recovery"
	confidence := "medium"
	titlePrefix := "Gate recovery"
	if len(failedStreak) >= 3 || passRow.sessionStrikes >= 3 {
		sourceKind = "three_strike"
		confidence = "high"
		titlePrefix = "Three-strike recovery"
	}

	var failedTurns []int
	var failedStatuses []string
	allFiles := append([]string(nil), passFiles...)
	var excerpts []string
	for _, fr := range failedStreak {
		failedTurns = append(failedTurns, fr.turnSeq)
		failedStatuses = append(failedStatuses, fr.verification)
		allFiles = append(allFiles, parseChangedFilesText(fr.changedFilesText)...)
		evExcerpts, err := lookupTurnErrorExcerpts(ctx, store, fr.sessionID, fr.turnSeq)
		if err != nil {
			return proposalInput{}, err
		}
		excerpts = append(excerpts, evExcerpts...)
	}
	allFiles = dedupStrings(allFiles)
	excerpts = dedupStrings(excerpts)

	minTurn := 0
	if len(failedStreak) > 0 {
		minTurn = failedStreak[0].turnSeq
	}
	replanTriggered, err := hasReplanStateDelta(ctx, store, passRow.sessionID, minTurn, passRow.turnSeq)
	if err != nil {
		return proposalInput{}, err
	}
	if replanTriggered {
		confidence = "high"
	}

	var lesson string
	switch {
	case len(excerpts) > 0:
		lesson = fmt.Sprintf("Verify gate invariant after recovery (turn %d): %s", passRow.turnSeq, excerpts[0])
	case len(failedStreak) > 0:
		firstFail := failedStreak[0]
		scope := "changed targets"
		if len(allFiles) > 0 {
			scope = strings.Join(allFiles[:min(3, len(allFiles))], ", ")
		}
		lesson = fmt.Sprintf("Resolved %s gate failure from turn %d to pass on turn %d for %s", firstFail.verification, firstFail.turnSeq, passRow.turnSeq, scope)
	default:
		lesson = fmt.Sprintf("Recovered after %d consecutive gate failures on turn %d; re-run mechanical gates before handoff", passRow.sessionStrikes, passRow.turnSeq)
	}
	lesson = sanitizeReflectedLesson(lesson, passRow.worktreePath)

	evidenceObj := map[string]any{
		"source":                    sourceKind,
		"session_id":                passRow.sessionID,
		"failed_turns":              failedTurns,
		"failed_statuses":           failedStatuses,
		"passed_turn":               passRow.turnSeq,
		"consecutive_gate_failures": passRow.sessionStrikes,
		"error_excerpts":            excerpts,
		"changed_files":             allFiles,
	}
	if replanTriggered {
		evidenceObj["replan_triggered"] = true
	}

	sCopy := passRow.sessionID
	dedupSeed := fmt.Sprintf("%s|%v|%s", lesson, failedTurns, strings.Join(allFiles, ","))
	return proposalInput{
		ProjectID:      passRow.projectID,
		SessionID:      &sCopy,
		SourceKind:     sourceKind,
		SourceDedupKey: fmt.Sprintf("%s:%s:%d:%s", sourceKind, passRow.sessionID, passRow.turnSeq, sha256Prefix(dedupSeed)),
		Lesson:         lesson,
		TitlePrefix:    titlePrefix,
		EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("%s:%s:t%d", sourceKind, passRow.sessionID, passRow.turnSeq)),
		EvidenceObj:    evidenceObj,
		ChangedFiles:   allFiles,
		Confidence:     confidence,
		FactKind:       "invariant",
	}, nil
}

func hasReplanStateDelta(ctx context.Context, store *db.Store, sessionID string, minTurn, maxTurn int) (bool, error) {
	var count int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM events
		WHERE session_id = ?
		  AND kind = 'state_delta'
		  AND turn_seq >= ? AND turn_seq <= ?
		  AND instr(summary_text, 'Identical error fingerprint ') > 0;`,
		sessionID, minTurn, maxTurn,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("gate: query replan state_delta (%s:%d-%d): %w", sessionID, minTurn, maxTurn, err)
	}
	return count > 0, nil
}

func lookupTurnErrorExcerpts(ctx context.Context, store *db.Store, sessionID string, turnSeq int) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT COALESCE(error_or_cmd_excerpt, ''), COALESCE(summary_text, '')
		FROM events
		WHERE session_id = ? AND turn_seq = ?
		  AND (trim(error_or_cmd_excerpt) != '' OR kind = 'state_delta')
		ORDER BY seq DESC
		LIMIT 3;`,
		sessionID, turnSeq,
	)
	if err != nil {
		return nil, fmt.Errorf("gate: query turn error excerpts (%s:%d): %w", sessionID, turnSeq, err)
	}
	var out []string
	for rows.Next() {
		var excerpt, summary string
		if serr := rows.Scan(&excerpt, &summary); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan turn error excerpt: %w", serr), cerr)
		}
		if s := normalizeSingleLine(excerpt); s != "" {
			out = append(out, s)
		} else if s := normalizeSingleLine(summary); s != "" {
			out = append(out, s)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate turn error excerpts: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close turn error excerpt rows: %w", cerr)
	}
	return out, nil
}

func buildValidatedProposal(in proposalInput, knowledgeDir string, linterOpts knowledge.LinterOptions, createdAt int64) db.KnowledgeProposal {
	lesson := normalizeSingleLine(in.Lesson)
	dimension, targetKind, targetPath := classifyProposal(lesson, in.SourceKind)
	if in.Dimension != "" {
		dimension = in.Dimension
	}
	if in.TargetKind != "" {
		targetKind = in.TargetKind
	}
	if in.TargetPath != "" {
		targetPath = in.TargetPath
	}
	cue := deriveCueFromFiles(in.ChangedFiles)
	conf := in.Confidence
	if conf == "" {
		conf = "medium"
	}
	factKind := in.FactKind
	if factKind == "" {
		factKind = "review_lesson"
	}
	meta := knowledge.FactMetadata{
		Cue:         cue,
		EvidenceRef: sanitizeEvidenceRef(in.EvidenceRef),
		Kind:        factKind,
		Confidence:  conf,
	}

	var lintErrs []string
	var lintWarnings []string
	if err := knowledge.LintFactEntry(lesson, linterOpts); err != nil {
		lintErrs = append(lintErrs, err.Error())
	}
	formatted, ferr := knowledge.FormatStructuredFact(lesson, meta)
	if ferr != nil {
		lintErrs = append(lintErrs, ferr.Error())
	} else if formatted != lesson {
		if err := knowledge.LintFactEntry(formatted, linterOpts); err != nil {
			lintErrs = append(lintErrs, err.Error())
		}
	}
	if strings.TrimSpace(knowledgeDir) != "" {
		rep, kerr := knowledge.LintKnowledgeDir(knowledgeDir, linterOpts)
		if kerr != nil {
			lintErrs = append(lintErrs, kerr.Error())
		} else {
			if rerr := rep.Err(); rerr != nil {
				lintErrs = append(lintErrs, rerr.Error())
			}
			for _, w := range rep.Warnings {
				lintWarnings = append(lintWarnings, fmt.Sprintf("%s [%s]: %s", w.Path, w.Rule, w.Message))
			}
		}
	}

	lintErrs = dedupStrings(lintErrs)
	proposedContent := formatted
	if strings.TrimSpace(proposedContent) == "" {
		proposedContent = formatFallbackFact(lesson, meta)
	}

	lintStatus := "passed"
	lintReport := "ok"
	if len(lintErrs) > 0 {
		lintStatus = "failed"
		lintReport = strings.Join(lintErrs, "; ")
	} else if len(lintWarnings) > 0 {
		lintReport = "ok; warnings: " + strings.Join(lintWarnings, "; ")
	}

	evidenceJSON := "{}"
	if in.EvidenceObj != nil {
		if raw, merr := json.Marshal(in.EvidenceObj); merr == nil {
			evidenceJSON = string(raw)
		}
	}

	titlePrefix := strings.TrimSpace(in.TitlePrefix)
	if titlePrefix == "" {
		titlePrefix = "Lesson"
	}
	title := titlePrefix + ": " + truncateRunes(lesson, 90)

	return db.KnowledgeProposal{
		ProjectID:       in.ProjectID,
		SessionID:       in.SessionID,
		SourceKind:      in.SourceKind,
		SourceDedupKey:  in.SourceDedupKey,
		Dimension:       dimension,
		TargetKind:      targetKind,
		TargetPath:      targetPath,
		Title:           title,
		Cue:             cue,
		Lesson:          lesson,
		EvidenceJSON:    evidenceJSON,
		Confidence:      conf,
		ProposedContent: proposedContent,
		LintStatus:      lintStatus,
		LintReport:      lintReport,
		Status:          "pending",
		CreatedAt:       createdAt,
	}
}

func classifyProposal(lesson, sourceKind string) (dimension, targetKind, targetPath string) {
	if sourceKind == "gate_recovery" || sourceKind == "three_strike" || sourceKind == "post_apply_rollback" {
		return "INV", "gate", ".ace/project.toml"
	}
	lower := strings.ToLower(lesson)

	ruleKeywords := []string{
		"lock", "mutex", "flock", "deadlock", "race", "shutdown", "graceful",
		"fd leak", "goroutine", "security", "boundary", "injection", "csp", "uid",
		"xss", "csrf", "symlink", "traversal", "permission", "auth", "secret",
		"read_only", "readonly", "sandbox", "foreign_keys", "query_only",
	}
	for _, kw := range ruleKeywords {
		if strings.Contains(lower, kw) {
			return "INV", "rule", "rules/invariants.md"
		}
	}

	invFactKeywords := []string{
		"lint", "golangci", "gofmt", "test", "gate", "compile", "build",
		"vet", "panic", "nil pointer", "swallowed error", "rollback", "timeout",
		"cleanup", "leak", "speculative", "time.sleep", "t.skip",
	}
	for _, kw := range invFactKeywords {
		if strings.Contains(lower, kw) {
			return "INV", "fact", knowledge.FactsFileRelPath
		}
	}

	return "DOM", "fact", knowledge.FactsFileRelPath
}

func deriveCueFromFiles(files []string) string {
	var clean []string
	seen := make(map[string]bool, len(files))
	for _, raw := range files {
		p := strings.TrimSpace(filepath.ToSlash(raw))
		if p == "" || strings.Contains(p, "/tmp/") || strings.ContainsAny(p, "[]*?\r\n\x00") {
			continue
		}
		p = strings.TrimPrefix(path.Clean(p), "./")
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		clean = append(clean, p)
	}
	if len(clean) == 0 {
		return ""
	}
	sort.Strings(clean)
	if len(clean) == 1 {
		d := path.Dir(clean[0])
		if d == "." || d == "/" {
			if glob.ValidateGlob(clean[0]) == nil {
				return clean[0]
			}
			return ""
		}
		cue := d + "/**"
		if glob.ValidateGlob(cue) == nil {
			return cue
		}
		return ""
	}

	var common []string
	for i, f := range clean {
		d := path.Dir(f)
		var segs []string
		if d != "." && d != "/" {
			segs = strings.Split(d, "/")
		}
		if i == 0 {
			common = segs
			continue
		}
		limit := min(len(common), len(segs))
		k := 0
		for k < limit && common[k] == segs[k] {
			k++
		}
		common = common[:k]
	}
	if len(common) > 0 {
		cue := strings.Join(common, "/") + "/**"
		if glob.ValidateGlob(cue) == nil {
			return cue
		}
	}
	d := path.Dir(clean[0])
	if d != "." && d != "/" {
		cue := d + "/**"
		if glob.ValidateGlob(cue) == nil {
			return cue
		}
	}
	if glob.ValidateGlob(clean[0]) == nil {
		return clean[0]
	}
	return ""
}

func parseChangedFilesText(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ' ' || r == '\t'
	})
	return dedupStrings(fields)
}

func reviewFindingDedupKey(sessionID string, turnSeq int, lesson string) string {
	return fmt.Sprintf("review:%s:%d:%s", strings.TrimSpace(sessionID), turnSeq, sha256Prefix(lesson))
}

func formatFallbackFact(lesson string, meta knowledge.FactMetadata) string {
	var parts []string
	if meta.Cue != "" {
		parts = append(parts, "[cue: "+meta.Cue+"]")
	}
	if meta.EvidenceRef != "" {
		parts = append(parts, "[ev: "+meta.EvidenceRef+"]")
	}
	if meta.Kind != "" {
		parts = append(parts, "[kind: "+meta.Kind+"]")
	}
	if meta.Confidence != "" {
		parts = append(parts, "[conf: "+meta.Confidence+"]")
	}
	parts = append(parts, lesson)
	return strings.Join(parts, " ")
}

func normalizeSingleLine(s string) string {
	replaced := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	return strings.TrimSpace(strings.Join(strings.Fields(replaced), " "))
}

func sanitizeEvidenceRef(ref string) string {
	return strings.NewReplacer("[", "_", "]", "_", "\r", "", "\n", "").Replace(strings.TrimSpace(ref))
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func sha256Prefix(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func sha256Hex12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

var (
	reflectANSIRE     = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\))")
	reflectTempPathRE = regexp.MustCompile("(?:/var/tmp|/var/folders|/tmp)/[^\\s\"'`" + ",:;)\\]}]*")
	reflectBearerRE   = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	reflectSKTokenRE  = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]+`)
	reflectGHPTokenRE = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]+`)
	safeProfileIDRE   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// sanitizeReflectedLesson scrubs ANSI escapes, control bytes, absolute stripPaths prefixes,
// ephemeral /tmp / /var/tmp / /var/folders paths, and obvious Bearer/sk-/ghp_ credentials while
// preserving real knowledge secret markers (AGE-SECRET-KEY-1, -----BEGIN, /run/secrets/, .ssh/id_)
// so buildValidatedProposal's pre-linter still flags them with lint_status = "failed".
func sanitizeReflectedLesson(raw string, stripPaths ...string) string {
	s := reflectANSIRE.ReplaceAllString(raw, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, s)

	if len(stripPaths) > 0 {
		sorted := make([]string, 0, len(stripPaths))
		for _, p := range stripPaths {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			clean := strings.TrimRight(filepath.Clean(trimmed), "/")
			if clean == "" || clean == "/" || clean == "." {
				continue
			}
			sorted = append(sorted, clean)
		}
		sort.Slice(sorted, func(i, j int) bool {
			return len(sorted[i]) > len(sorted[j])
		})
		for _, p := range sorted {
			s = strings.ReplaceAll(s, p+"/", "./")
			s = strings.ReplaceAll(s, p, "./")
			slashP := filepath.ToSlash(p)
			if slashP != p {
				s = strings.ReplaceAll(s, slashP+"/", "./")
				s = strings.ReplaceAll(s, slashP, "./")
			}
		}
	}

	s = reflectTempPathRE.ReplaceAllString(s, "<tmp>")
	s = reflectBearerRE.ReplaceAllString(s, "<REDACTED>")
	s = reflectSKTokenRE.ReplaceAllString(s, "<REDACTED>")
	s = reflectGHPTokenRE.ReplaceAllString(s, "<REDACTED>")
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}

type sessionTurnKey struct {
	sessionID string
	turnSeq   int
}

type sessionToolKey struct {
	sessionID string
	toolName  string
}

func queryMaxPassedTurnBySession(ctx context.Context, store *db.Store, opts ReflectOptions) (map[string]int, error) {
	query := `
		SELECT c.session_id, MAX(c.turn_seq)
		FROM checkpoints c
		LEFT JOIN sessions s ON s.id = c.session_id
		WHERE c.verification_status = 'passed'`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND c.session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND s.primary_project_id = ?`
		args = append(args, pid)
	}
	query += ` GROUP BY c.session_id;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("gate: query max passed checkpoint turns: %w", err)
	}
	out := make(map[string]int)
	for rows.Next() {
		var sid string
		var maxTurn int
		if serr := rows.Scan(&sid, &maxTurn); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan max passed checkpoint turn: %w", serr), cerr)
		}
		out[sid] = maxTurn
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate max passed checkpoint turns: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close max passed checkpoint turn rows: %w", cerr)
	}
	return out, nil
}

var transientToolErrorSubstrings = []string{
	"context canceled",
	"context cancelled",
	"deadline exceeded",
	"infra_error",
	"quota_exhausted",
	"429",
	"503",
	"host_offline",
	"paused_by_human",
	"draining",
	"interrupted by daemon restart",
}

// mcpWrapperToolNames lists raw MCP wrapper tool names whose tool_failure rows
// duplicate the inner ace_* tool failure rows recorded for the same call.
var mcpWrapperToolNames = map[string]bool{
	"call_mcp_tool": true,
	"mcp_tool":      true,
	"use_mcp_tool":  true,
}

// isMCPWrapperToolName reports whether toolName is a raw MCP wrapper tool
// (matched case-insensitively) that must not seed duplicate tool_failure proposals.
func isMCPWrapperToolName(toolName string) bool {
	return mcpWrapperToolNames[strings.ToLower(strings.TrimSpace(toolName))]
}

func isTransientToolError(category, errText string) bool {
	lowerCat := strings.ToLower(category)
	lowerErr := strings.ToLower(errText)
	for _, tok := range transientToolErrorSubstrings {
		if strings.Contains(lowerCat, tok) || strings.Contains(lowerErr, tok) {
			return true
		}
	}
	return false
}

func classifyReflectedToolFailure(toolName, rawOut string) string {
	tool := strings.ToLower(strings.TrimSpace(toolName))
	lower := strings.ToLower(rawOut)
	switch {
	case strings.Contains(lower, "policy: denied") ||
		strings.Contains(lower, "errpolicydenied") ||
		strings.Contains(lower, "outside scratch") ||
		strings.Contains(lower, "outside projectless scratch") ||
		strings.Contains(lower, "read-only mode") ||
		strings.Contains(lower, "hard locked") ||
		strings.Contains(lower, "hard lock"):
		return "policy_denied"
	case strings.Contains(lower, "stale hashline") ||
		strings.Contains(lower, "hash mismatch"):
		return "edit_stale_hashline"
	case strings.Contains(lower, "ambiguous match") ||
		strings.Contains(lower, "multiple matches"):
		return "edit_ambiguous_match"
	case strings.Contains(lower, "no match") ||
		strings.Contains(lower, "fuzzy match"):
		return "edit_no_match"
	case strings.Contains(lower, "exceeds line limit") ||
		strings.Contains(lower, "max_single_edit_lines"):
		return "edit_line_limit"
	case strings.Contains(lower, "plan required") ||
		strings.Contains(lower, "<plan>"):
		return "plan_required"
	case strings.Contains(lower, "[exit ") ||
		strings.Contains(lower, "status failed") ||
		strings.Contains(lower, "exit code") ||
		strings.Contains(lower, "exit status"):
		return "exec_nonzero"
	case tool == "ace_exec" || tool == "ace_shell" || tool == "bash" || tool == "run_command":
		return "exec_nonzero"
	default:
		return "tool_error"
	}
}

func isBuildTestExecToolOrError(toolName, category, errText string) bool {
	if category == "exec_nonzero" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "ace_exec", "ace_shell", "bash", "shell", "exec", "run_command":
		return true
	}
	lower := strings.ToLower(errText)
	for _, kw := range []string{
		"go test", "go build", "golangci", "gofmt", "compile", "lint",
		"nix ", "nix-", "flake", "git ", "exit status", "[exit ", "exit code",
		"cargo ", "npm ", "pytest", "make ", "test fail", "build fail",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func routeToolFailureClassification(
	toolName, category, errText, behaviorProfileID string,
	occurrences, distinctSessions int,
) (dimension, targetKind, targetPath string) {
	switch category {
	case "edit_stale_hashline", "edit_ambiguous_match", "edit_no_match", "edit_line_limit":
		bp := strings.TrimSpace(behaviorProfileID)
		if bp != "" && safeProfileIDRE.MatchString(bp) && !strings.Contains(bp, "..") {
			return "INV", "model_profile", fmt.Sprintf("models/%s.toml", bp)
		}
		return "INV", "model_profile", "models/default.toml"
	case "policy_denied", "plan_required":
		return "INV", "rule", "rules/tool-hygiene.md"
	}
	if isBuildTestExecToolOrError(toolName, category, errText) {
		return "INV", "fact", knowledge.FactsFileRelPath
	}
	if occurrences >= 3 && distinctSessions >= 2 {
		return "DOM", "skill", "skills/tool-usage/SKILL.md"
	}
	return "DOM", "fact", knowledge.FactsFileRelPath
}

type toolFailEventPayload struct {
	Source       string `json:"source"`
	Tool         string `json:"tool"`
	Category     string `json:"category"`
	ErrorPreview string `json:"error_preview"`
	Fingerprint  string `json:"fingerprint"`
	TurnSeq      int    `json:"turn_seq"`
	WorktreePath string `json:"worktree_path"`
}

type toolFailObservation struct {
	sessionID         string
	turnSeq           int
	projectID         *string
	worktreePath      string
	behaviorProfileID string
	toolName          string
	category          string
	errPreview        string
	source            string
}

type toolFailGroupKey struct {
	projOrGlobal string
	toolName     string
	category     string
	fp           string
}

type toolFailGroup struct {
	key               toolFailGroupKey
	projectID         *string
	occurrences       int
	distinctSessions  map[string]bool
	sessionOrder      []string
	minTurnBySession  map[string]int
	sampleErr         string
	sampleWorktree    string
	behaviorProfileID string
	sources           map[string]bool
}

func queryToolFailEvents(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
) (observations []toolFailObservation, turnsWithFail map[sessionTurnKey]bool, recoveredMaxTurn map[sessionToolKey]int, hasRecoveredTool map[sessionToolKey]bool, err error) {
	query := `
		SELECT e.session_id, e.turn_seq, e.kind, e.summary_text, e.error_or_cmd_excerpt,
		       COALESCE(e.payload_json, ''), s.primary_project_id, COALESCE(s.worktree_path, ''),
		       COALESCE(s.behavior_profile_id, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.kind IN ('tool_failure', 'tool_recovery')`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND e.session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND s.primary_project_id = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND e.created_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY e.created_at ASC, e.seq ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("gate: query tool_failure events: %w", err)
	}

	turnsWithFail = make(map[sessionTurnKey]bool)
	recoveredMaxTurn = make(map[sessionToolKey]int)
	hasRecoveredTool = make(map[sessionToolKey]bool)

	for rows.Next() {
		var (
			sid        string
			turnSeq    int
			kind       string
			summary    string
			excerpt    string
			rawPayload string
			proj       sql.NullString
			wt         string
			profileID  string
		)
		if serr := rows.Scan(&sid, &turnSeq, &kind, &summary, &excerpt, &rawPayload, &proj, &wt, &profileID); serr != nil {
			cerr := rows.Close()
			return nil, nil, nil, nil, errors.Join(fmt.Errorf("gate: scan tool_failure event: %w", serr), cerr)
		}
		var payload toolFailEventPayload
		if strings.TrimSpace(rawPayload) != "" {
			if jerr := json.Unmarshal([]byte(rawPayload), &payload); jerr != nil {
				payload = toolFailEventPayload{}
			}
		}
		toolName := strings.TrimSpace(payload.Tool)
		if toolName == "" {
			toolName = "unknown"
		}
		if kind == "tool_recovery" {
			key := sessionToolKey{sessionID: sid, toolName: toolName}
			if !hasRecoveredTool[key] || turnSeq > recoveredMaxTurn[key] {
				recoveredMaxTurn[key] = turnSeq
				hasRecoveredTool[key] = true
			}
			continue
		}

		turnsWithFail[sessionTurnKey{sessionID: sid, turnSeq: turnSeq}] = true

		errPreview := strings.TrimSpace(payload.ErrorPreview)
		if errPreview == "" {
			errPreview = strings.TrimSpace(excerpt)
		}
		if errPreview == "" {
			errPreview = strings.TrimSpace(summary)
		}
		worktree := strings.TrimSpace(payload.WorktreePath)
		if worktree == "" {
			worktree = strings.TrimSpace(wt)
		}
		category := strings.TrimSpace(payload.Category)
		if category == "" {
			category = classifyReflectedToolFailure(toolName, errPreview)
		}
		var projPtr *string
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			projPtr = &p
		}
		src := strings.TrimSpace(payload.Source)
		if src == "" {
			src = "event"
		}
		observations = append(observations, toolFailObservation{
			sessionID:         sid,
			turnSeq:           turnSeq,
			projectID:         projPtr,
			worktreePath:      worktree,
			behaviorProfileID: strings.TrimSpace(profileID),
			toolName:          toolName,
			category:          category,
			errPreview:        errPreview,
			source:            src,
		})
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, nil, nil, nil, errors.Join(fmt.Errorf("gate: iterate tool_failure events: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, nil, nil, nil, fmt.Errorf("gate: close tool_failure event rows: %w", cerr)
	}
	return observations, turnsWithFail, recoveredMaxTurn, hasRecoveredTool, nil
}

func appendTurnTraceToolFailFallback(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
	turnsWithFail map[sessionTurnKey]bool,
	recoveredMaxTurn map[sessionToolKey]int,
	hasRecoveredTool map[sessionToolKey]bool,
	observations []toolFailObservation,
) ([]toolFailObservation, error) {
	amQuery := `
		SELECT e.session_id, e.turn_seq, e.payload_json, s.primary_project_id,
		       COALESCE(s.worktree_path, ''), COALESCE(s.behavior_profile_id, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.kind = 'assistant_message'
		  AND e.payload_json IS NOT NULL
		  AND trim(e.payload_json) != ''`
	var amArgs []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		amQuery += ` AND e.session_id = ?`
		amArgs = append(amArgs, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		amQuery += ` AND s.primary_project_id = ?`
		amArgs = append(amArgs, pid)
	}
	if opts.SinceUnix > 0 {
		amQuery += ` AND e.created_at >= ?`
		amArgs = append(amArgs, opts.SinceUnix)
	}
	amQuery += ` ORDER BY e.created_at ASC, e.seq ASC;`

	amRows, err := store.Reader().QueryContext(ctx, amQuery, amArgs...)
	if err != nil {
		return nil, fmt.Errorf("gate: query assistant_message fallback for tool failures: %w", err)
	}
	for amRows.Next() {
		var (
			sid        string
			turnSeq    int
			rawPayload string
			proj       sql.NullString
			wt         string
			profileID  string
		)
		if serr := amRows.Scan(&sid, &turnSeq, &rawPayload, &proj, &wt, &profileID); serr != nil {
			cerr := amRows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan assistant_message fallback: %w", serr), cerr)
		}
		if turnsWithFail[sessionTurnKey{sessionID: sid, turnSeq: turnSeq}] {
			continue
		}
		var trace acp.TurnTrace
		if jerr := json.Unmarshal([]byte(rawPayload), &trace); jerr != nil || len(trace.ToolCalls) == 0 {
			continue
		}
		var projPtr *string
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			projPtr = &p
		}
		failedInTurn := make(map[string]bool)
		for _, tc := range trace.ToolCalls {
			toolName := strings.TrimSpace(tc.Name)
			if toolName == "" {
				toolName = strings.TrimSpace(tc.Title)
			}
			if toolName == "" {
				toolName = "unknown"
			}
			switch tc.Status {
			case "failed":
				failedInTurn[toolName] = true
				errPreview := strings.TrimSpace(tc.OutputPreview)
				if errPreview == "" {
					errPreview = strings.TrimSpace(tc.InputPreview)
				}
				if errPreview == "" {
					errPreview = strings.TrimSpace(tc.Title)
				}
				observations = append(observations, toolFailObservation{
					sessionID:         sid,
					turnSeq:           turnSeq,
					projectID:         projPtr,
					worktreePath:      strings.TrimSpace(wt),
					behaviorProfileID: strings.TrimSpace(profileID),
					toolName:          toolName,
					category:          classifyReflectedToolFailure(toolName, errPreview),
					errPreview:        errPreview,
					source:            "turn_trace_fallback",
				})
			case "completed":
				if failedInTurn[toolName] {
					key := sessionToolKey{sessionID: sid, toolName: toolName}
					if !hasRecoveredTool[key] || turnSeq > recoveredMaxTurn[key] {
						recoveredMaxTurn[key] = turnSeq
						hasRecoveredTool[key] = true
					}
				}
			}
		}
	}
	if rerr := amRows.Err(); rerr != nil {
		cerr := amRows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate assistant_message fallback: %w", rerr), cerr)
	}
	if cerr := amRows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close assistant_message fallback rows: %w", cerr)
	}
	return observations, nil
}

func harvestToolFailures(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
	maxPassedTurnBySession map[string]int,
) ([]proposalInput, int, error) {
	observations, turnsWithFail, recoveredMaxTurn, hasRecoveredTool, err := queryToolFailEvents(ctx, store, opts)
	if err != nil {
		return nil, 0, err
	}
	observations, err = appendTurnTraceToolFailFallback(ctx, store, opts, turnsWithFail, recoveredMaxTurn, hasRecoveredTool, observations)
	if err != nil {
		return nil, 0, err
	}

	var groupOrder []toolFailGroupKey
	groups := make(map[toolFailGroupKey]*toolFailGroup)
	for _, obs := range observations {
		if isMCPWrapperToolName(obs.toolName) {
			continue
		}
		if isTransientToolError(obs.category, obs.errPreview) {
			continue
		}
		projOrGlobal := "global"
		if obs.projectID != nil && *obs.projectID != "" {
			projOrGlobal = *obs.projectID
		}
		fp := acp.NormalizeErrorFingerprint(sanitizeReflectedLesson(obs.errPreview, obs.worktreePath), obs.worktreePath)
		gk := toolFailGroupKey{
			projOrGlobal: projOrGlobal,
			toolName:     obs.toolName,
			category:     obs.category,
			fp:           fp,
		}
		grp, exists := groups[gk]
		if !exists {
			grp = &toolFailGroup{
				key:               gk,
				projectID:         obs.projectID,
				distinctSessions:  make(map[string]bool),
				minTurnBySession:  make(map[string]int),
				sampleErr:         obs.errPreview,
				sampleWorktree:    obs.worktreePath,
				behaviorProfileID: obs.behaviorProfileID,
				sources:           make(map[string]bool),
			}
			groups[gk] = grp
			groupOrder = append(groupOrder, gk)
		}
		grp.occurrences++
		grp.sources[obs.source] = true
		if !grp.distinctSessions[obs.sessionID] {
			grp.distinctSessions[obs.sessionID] = true
			grp.sessionOrder = append(grp.sessionOrder, obs.sessionID)
			grp.minTurnBySession[obs.sessionID] = obs.turnSeq
		} else if obs.turnSeq < grp.minTurnBySession[obs.sessionID] {
			grp.minTurnBySession[obs.sessionID] = obs.turnSeq
		}
		if grp.behaviorProfileID == "" && obs.behaviorProfileID != "" {
			grp.behaviorProfileID = obs.behaviorProfileID
		}
	}

	var out []proposalInput
	seen := 0
	for _, gk := range groupOrder {
		grp := groups[gk]
		if grp.occurrences < 2 {
			continue
		}
		cleanErr := sanitizeReflectedLesson(grp.sampleErr, grp.sampleWorktree)
		if cleanErr == "" {
			cleanErr = fmt.Sprintf("%s failed with %s", gk.toolName, gk.category)
		}

		recovered := false
		for _, sid := range grp.sessionOrder {
			minTurn := grp.minTurnBySession[sid]
			rKey := sessionToolKey{sessionID: sid, toolName: gk.toolName}
			if hasRecoveredTool[rKey] && recoveredMaxTurn[rKey] >= minTurn {
				recovered = true
				break
			}
			if maxPassed, ok := maxPassedTurnBySession[sid]; ok && maxPassed >= minTurn {
				recovered = true
				break
			}
		}

		distinctSessCount := len(grp.distinctSessions)
		conf := "medium"
		if recovered || grp.occurrences >= 3 || distinctSessCount >= 2 {
			conf = "high"
		}

		dim, targetKind, targetPath := routeToolFailureClassification(
			gk.toolName, gk.category, cleanErr, grp.behaviorProfileID,
			grp.occurrences, distinctSessCount,
		)

		lesson := sanitizeReflectedLesson(
			fmt.Sprintf("Avoid recurring %s %s failure (%dx): %s", gk.toolName, gk.category, grp.occurrences, truncateRunes(cleanErr, 220)),
			grp.sampleWorktree,
		)
		var sessPtr *string
		if len(grp.sessionOrder) > 0 {
			sCopy := grp.sessionOrder[len(grp.sessionOrder)-1]
			sessPtr = &sCopy
		}
		sourceList := make([]string, 0, len(grp.sources))
		for s := range grp.sources {
			sourceList = append(sourceList, s)
		}
		sort.Strings(sourceList)

		factKind := "invariant"
		if dim == "DOM" {
			factKind = "hypothesis"
		}
		seen++
		out = append(out, proposalInput{
			ProjectID:      grp.projectID,
			SessionID:      sessPtr,
			SourceKind:     "tool_failure",
			SourceDedupKey: fmt.Sprintf("tool_failure:%s:%s:%s:%s", gk.projOrGlobal, gk.toolName, gk.category, gk.fp),
			Dimension:      dim,
			TargetKind:     targetKind,
			TargetPath:     targetPath,
			Lesson:         lesson,
			TitlePrefix:    "Tool failure lesson",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("tool_failure:%s:%s", gk.toolName, gk.fp)),
			EvidenceObj: map[string]any{
				"source":            "tool_failure",
				"sources":           sourceList,
				"tool":              gk.toolName,
				"category":          gk.category,
				"fingerprint":       gk.fp,
				"occurrences":       grp.occurrences,
				"distinct_sessions": distinctSessCount,
				"recovered":         recovered,
				"session_ids":       grp.sessionOrder,
				"sample_error":      cleanErr,
			},
			Confidence: conf,
			FactKind:   factKind,
		})
	}
	return out, seen, nil
}

const humanUnlockGuidancePrefix = "3-Strike lock cleared by user. Guidance: "

// humanUnlockGuidancePrefixes lists every state_delta copy prefix written by
// POST /api/v1/sessions/{id}/unlock: the 3-strike wording when the session was unlocked
// at >= 3 strikes, and the generic unlock wording otherwise. Harvesting accepts both so
// non-3-strike unlocks whose payload_json is absent are still collected.
var humanUnlockGuidancePrefixes = []string{
	humanUnlockGuidancePrefix,
	"Session lock cleared by user. Guidance: ",
}

var trivialUnlockGuidance = map[string]bool{
	"ok":       true,
	"retry":    true,
	"continue": true,
	"unlock":   true,
	"resume":   true,
	"fixed":    true,
	"done":     true,
}

func isTrivialGuidance(g string) bool {
	trimmed := strings.TrimSpace(g)
	if utf8.RuneCountInString(trimmed) < 12 {
		return true
	}
	norm := strings.ToLower(strings.Trim(trimmed, " \t.!?,;:"))
	return trivialUnlockGuidance[norm]
}

func extractHumanUnlockGuidance(summaryText, rawPayload string) (guidance string, ok bool) {
	if strings.TrimSpace(rawPayload) != "" {
		var p struct {
			Kind     string `json:"kind"`
			Guidance string `json:"guidance"`
		}
		if jerr := json.Unmarshal([]byte(rawPayload), &p); jerr == nil && p.Kind == "human_unlock" {
			if g := strings.TrimSpace(p.Guidance); g != "" {
				return g, true
			}
			ok = true
		}
	}
	for _, prefix := range humanUnlockGuidancePrefixes {
		idx := strings.Index(summaryText, prefix)
		if idx < 0 {
			continue
		}
		rest := summaryText[idx+len(prefix):]
		if endIdx := strings.Index(rest, "</system-state-delta>"); endIdx >= 0 {
			rest = rest[:endIdx]
		}
		return strings.TrimSpace(rest), true
	}
	return "", ok
}

func harvestHumanUnlocks(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
	maxPassedTurnBySession map[string]int,
) ([]proposalInput, int, error) {
	query := `
		SELECT e.session_id, e.turn_seq, e.summary_text, COALESCE(e.payload_json, ''),
		       s.primary_project_id, COALESCE(s.worktree_path, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.kind = 'state_delta'`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND e.session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND s.primary_project_id = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND e.created_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY e.created_at ASC, e.seq ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("gate: query human_unlock events: %w", err)
	}
	var out []proposalInput
	seen := 0
	for rows.Next() {
		var (
			sid        string
			turnSeq    int
			summary    string
			rawPayload string
			proj       sql.NullString
			wt         string
		)
		if serr := rows.Scan(&sid, &turnSeq, &summary, &rawPayload, &proj, &wt); serr != nil {
			cerr := rows.Close()
			return nil, 0, errors.Join(fmt.Errorf("gate: scan human_unlock event: %w", serr), cerr)
		}
		rawGuidance, matched := extractHumanUnlockGuidance(summary, rawPayload)
		if !matched {
			continue
		}
		cleanGuidance := sanitizeReflectedLesson(rawGuidance, wt)
		if isTrivialGuidance(cleanGuidance) {
			continue
		}

		conf := "medium"
		laterPassed := false
		if maxPassed, ok := maxPassedTurnBySession[sid]; ok && maxPassed > turnSeq {
			conf = "high"
			laterPassed = true
		}

		var projPtr *string
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			projPtr = &p
		}
		sCopy := sid
		seen++
		out = append(out, proposalInput{
			ProjectID:      projPtr,
			SessionID:      &sCopy,
			SourceKind:     "human_unlock",
			SourceDedupKey: fmt.Sprintf("human_unlock:%s:%d:%s", sid, turnSeq, sha256Hex12(cleanGuidance)),
			Lesson:         cleanGuidance,
			TitlePrefix:    "Human unlock guidance",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("human_unlock:%s:t%d", sid, turnSeq)),
			EvidenceObj: map[string]any{
				"source":       "human_unlock",
				"session_id":   sid,
				"turn_seq":     turnSeq,
				"later_passed": laterPassed,
				"guidance":     cleanGuidance,
			},
			Confidence: conf,
			FactKind:   "review_lesson",
		})
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, 0, errors.Join(fmt.Errorf("gate: iterate human_unlock events: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, 0, fmt.Errorf("gate: close human_unlock event rows: %w", cerr)
	}
	return out, seen, nil
}

type visualManifestSource struct {
	sourceKind   string // "checkpoint" | "flow_node"
	sourceRef    string // "<sid>:<turn>" or "flow:<nodeID>"
	sessionID    string
	turnSeq      int
	flowRunID    string
	flowNodeID   string
	projectID    *string
	worktreePath string
	changedFiles []string
	manifestSHA  string
	manifest     visual.EvidenceManifestV2
}

type sessionCheckKey struct {
	sessionID string
	checkName string
}

type domViolationGroupKey struct {
	projOrGlobal string
	checkName    string
	code         string
	target       string
}

type domViolationGroup struct {
	key                   domViolationGroupKey
	projectID             *string
	sessionID             *string
	worktreePath          string
	changedFiles          []string
	sampleMessage         string
	sampleSelector        string
	sampleViewport        string
	occurrences           int
	seenSources           map[string]bool
	sourceRefs            []string
	contrastedByLaterPass bool
}

func queryVisualManifestSources(ctx context.Context, store *db.Store, opts ReflectOptions) ([]visualManifestSource, error) {
	var rawSources []visualManifestSource

	cpQuery := `
		SELECT c.session_id, c.turn_seq, c.visual_manifest_sha256, c.changed_files_text,
		       s.primary_project_id, COALESCE(s.worktree_path, '')
		FROM checkpoints c
		JOIN sessions s ON s.id = c.session_id
		WHERE c.visual_manifest_sha256 IS NOT NULL AND trim(c.visual_manifest_sha256) != ''`
	var cpArgs []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		cpQuery += ` AND c.session_id = ?`
		cpArgs = append(cpArgs, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		cpQuery += ` AND s.primary_project_id = ?`
		cpArgs = append(cpArgs, pid)
	}
	if opts.SinceUnix > 0 {
		cpQuery += ` AND c.created_at >= ?`
		cpArgs = append(cpArgs, opts.SinceUnix)
	}
	cpQuery += ` ORDER BY c.session_id ASC, c.turn_seq ASC;`

	cpRows, err := store.Reader().QueryContext(ctx, cpQuery, cpArgs...)
	if err != nil {
		return nil, fmt.Errorf("gate: query visual checkpoints: %w", err)
	}
	for cpRows.Next() {
		var (
			sid       string
			turnSeq   int
			sha       string
			filesText string
			proj      sql.NullString
			wt        string
		)
		if serr := cpRows.Scan(&sid, &turnSeq, &sha, &filesText, &proj, &wt); serr != nil {
			cerr := cpRows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan visual checkpoint: %w", serr), cerr)
		}
		var projPtr *string
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			projPtr = &p
		}
		rawSources = append(rawSources, visualManifestSource{
			sourceKind:   "checkpoint",
			sourceRef:    fmt.Sprintf("%s:%d", sid, turnSeq),
			sessionID:    sid,
			turnSeq:      turnSeq,
			projectID:    projPtr,
			worktreePath: strings.TrimSpace(wt),
			changedFiles: parseChangedFilesText(filesText),
			manifestSHA:  strings.TrimSpace(sha),
		})
	}
	if rerr := cpRows.Err(); rerr != nil {
		cerr := cpRows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate visual checkpoints: %w", rerr), cerr)
	}
	if cerr := cpRows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close visual checkpoint rows: %w", cerr)
	}

	fnQuery := `
		SELECT fn.id, fn.run_id, fn.project_id, fn.worker_session_id, fn.visual_manifest_sha256,
		       COALESCE(fn.worktree_path, ''), fr.primary_project_id, fr.origin_session_id
		FROM flow_nodes fn
		JOIN flow_runs fr ON fr.id = fn.run_id
		WHERE fn.visual_manifest_sha256 IS NOT NULL AND trim(fn.visual_manifest_sha256) != ''`
	var fnArgs []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		fnQuery += ` AND (fn.worker_session_id = ? OR fr.origin_session_id = ?)`
		fnArgs = append(fnArgs, sid, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		fnQuery += ` AND COALESCE(fn.project_id, fr.primary_project_id) = ?`
		fnArgs = append(fnArgs, pid)
	}
	if opts.SinceUnix > 0 {
		fnQuery += ` AND fn.updated_at >= ?`
		fnArgs = append(fnArgs, opts.SinceUnix)
	}
	fnQuery += ` ORDER BY fn.updated_at ASC, fn.id ASC;`

	fnRows, err := store.Reader().QueryContext(ctx, fnQuery, fnArgs...)
	if err != nil {
		return nil, fmt.Errorf("gate: query visual flow_nodes: %w", err)
	}
	for fnRows.Next() {
		var (
			nodeID     string
			runID      string
			nodeProj   sql.NullString
			workerSess sql.NullString
			sha        string
			wt         string
			runProj    sql.NullString
			originSess sql.NullString
		)
		if serr := fnRows.Scan(&nodeID, &runID, &nodeProj, &workerSess, &sha, &wt, &runProj, &originSess); serr != nil {
			cerr := fnRows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan visual flow_node: %w", serr), cerr)
		}
		var projPtr *string
		if nodeProj.Valid && strings.TrimSpace(nodeProj.String) != "" {
			p := strings.TrimSpace(nodeProj.String)
			projPtr = &p
		} else if runProj.Valid && strings.TrimSpace(runProj.String) != "" {
			p := strings.TrimSpace(runProj.String)
			projPtr = &p
		}
		sid := ""
		if workerSess.Valid && strings.TrimSpace(workerSess.String) != "" {
			sid = strings.TrimSpace(workerSess.String)
		} else if originSess.Valid && strings.TrimSpace(originSess.String) != "" {
			sid = strings.TrimSpace(originSess.String)
		}
		rawSources = append(rawSources, visualManifestSource{
			sourceKind:   "flow_node",
			sourceRef:    "flow:" + nodeID,
			sessionID:    sid,
			flowRunID:    runID,
			flowNodeID:   nodeID,
			projectID:    projPtr,
			worktreePath: strings.TrimSpace(wt),
			manifestSHA:  strings.TrimSpace(sha),
		})
	}
	if rerr := fnRows.Err(); rerr != nil {
		cerr := fnRows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate visual flow_nodes: %w", rerr), cerr)
	}
	if cerr := fnRows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close visual flow_node rows: %w", cerr)
	}
	return rawSources, nil
}

func harvestVisualFailures(ctx context.Context, store *db.Store, opts ReflectOptions) ([]proposalInput, int, error) {
	rawSources, err := queryVisualManifestSources(ctx, store, opts)
	if err != nil {
		return nil, 0, err
	}
	if len(rawSources) == 0 {
		return nil, 0, nil
	}

	var loaded []visualManifestSource
	maxPassedVisualTurn := make(map[sessionCheckKey]int)
	hasPassedVisualCheck := make(map[sessionCheckKey]bool)
	maxPassedVisualAny := make(map[string]int)
	hasPassedVisualAny := make(map[string]bool)

	for _, src := range rawSources {
		_, data, rerr := store.ReadAttachmentBlob(ctx, src.manifestSHA)
		if rerr != nil {
			if errors.Is(rerr, db.ErrNilBlobStore) {
				return nil, 0, nil
			}
			if errors.Is(rerr, sql.ErrNoRows) || errors.Is(rerr, blobs.ErrBlobNotFound) || errors.Is(rerr, blobs.ErrInvalidSHA256) {
				continue
			}
			return nil, 0, fmt.Errorf("gate: read visual manifest blob %s: %w", src.manifestSHA, rerr)
		}
		var manifest visual.EvidenceManifestV2
		if jerr := json.Unmarshal(data, &manifest); jerr != nil {
			return nil, 0, fmt.Errorf("gate: decode visual manifest %s: %w", src.manifestSHA, jerr)
		}
		src.manifest = manifest
		loaded = append(loaded, src)
		if src.sourceKind == "checkpoint" && src.sessionID != "" {
			for _, chk := range manifest.Checks {
				if chk.Status != visual.StatusPassed {
					continue
				}
				ck := sessionCheckKey{sessionID: src.sessionID, checkName: chk.CheckName}
				if !hasPassedVisualCheck[ck] || src.turnSeq > maxPassedVisualTurn[ck] {
					maxPassedVisualTurn[ck] = src.turnSeq
					hasPassedVisualCheck[ck] = true
				}
				if !hasPassedVisualAny[src.sessionID] || src.turnSeq > maxPassedVisualAny[src.sessionID] {
					maxPassedVisualAny[src.sessionID] = src.turnSeq
					hasPassedVisualAny[src.sessionID] = true
				}
			}
		}
	}

	var out []proposalInput
	seen := 0
	var domOrder []domViolationGroupKey
	domGroups := make(map[domViolationGroupKey]*domViolationGroup)

	for _, src := range loaded {
		var sessPtr *string
		if src.sessionID != "" {
			sCopy := src.sessionID
			sessPtr = &sCopy
		}
		projOrGlobal := "global"
		if src.projectID != nil && *src.projectID != "" {
			projOrGlobal = *src.projectID
		}

		for _, chk := range src.manifest.Checks {
			if chk.Status == visual.StatusInfraError || chk.Status == visual.StatusSkipped {
				continue
			}
			laterVisualPassed := false
			if src.sourceKind == "checkpoint" && src.sessionID != "" {
				ck := sessionCheckKey{sessionID: src.sessionID, checkName: chk.CheckName}
				if chk.CheckName != "" && hasPassedVisualCheck[ck] && maxPassedVisualTurn[ck] > src.turnSeq {
					laterVisualPassed = true
				} else if chk.CheckName == "" && hasPassedVisualAny[src.sessionID] && maxPassedVisualAny[src.sessionID] > src.turnSeq {
					laterVisualPassed = true
				}
			}

			if chk.VLMSelfInspection != nil {
				vlmProps := buildVisualVLMProposals(src, sessPtr, chk, laterVisualPassed)
				seen += len(vlmProps)
				out = append(out, vlmProps...)
			}

			for _, v := range chk.DOMInvariantViolations {
				code := strings.TrimSpace(v.Code)
				if code == "" {
					code = "dom_violation"
				}
				target := strings.TrimSpace(v.Selector)
				if target == "" {
					target = strings.TrimSpace(v.Viewport)
				}
				if target == "" {
					target = strings.TrimSpace(v.Kind)
				}
				gk := domViolationGroupKey{
					projOrGlobal: projOrGlobal,
					checkName:    chk.CheckName,
					code:         code,
					target:       target,
				}
				grp, exists := domGroups[gk]
				if !exists {
					grp = &domViolationGroup{
						key:            gk,
						projectID:      src.projectID,
						sessionID:      sessPtr,
						worktreePath:   src.worktreePath,
						changedFiles:   append([]string(nil), src.changedFiles...),
						sampleMessage:  sanitizeReflectedLesson(v.Message, src.worktreePath),
						sampleSelector: strings.TrimSpace(v.Selector),
						sampleViewport: strings.TrimSpace(v.Viewport),
						seenSources:    make(map[string]bool),
					}
					domGroups[gk] = grp
					domOrder = append(domOrder, gk)
				}
				if !grp.seenSources[src.sourceRef] {
					grp.seenSources[src.sourceRef] = true
					grp.sourceRefs = append(grp.sourceRefs, src.sourceRef)
					grp.occurrences++
				}
				if laterVisualPassed {
					grp.contrastedByLaterPass = true
				}
				if len(src.changedFiles) > 0 {
					grp.changedFiles = dedupStrings(append(grp.changedFiles, src.changedFiles...))
				}
			}
		}
	}

	domProps := buildVisualDOMProposals(domOrder, domGroups)
	seen += len(domProps)
	out = append(out, domProps...)
	return out, seen, nil
}

func buildVisualVLMProposals(
	src visualManifestSource,
	sessPtr *string,
	chk visual.CheckEvidence,
	laterVisualPassed bool,
) []proposalInput {
	var out []proposalInput
	seenVLM := make(map[string]bool)
	for _, raw := range chk.VLMSelfInspection.ResolvedFindings {
		clean := sanitizeReflectedLesson(raw, src.worktreePath)
		if clean == "" || seenVLM[clean] {
			continue
		}
		seenVLM[clean] = true
		out = append(out, proposalInput{
			ProjectID:      src.projectID,
			SessionID:      sessPtr,
			SourceKind:     "visual_failure",
			SourceDedupKey: fmt.Sprintf("visual_failure:vlm:%s:%s:%s", src.sourceRef, chk.CheckName, sha256Prefix(clean)),
			Dimension:      "INV",
			TargetKind:     "fact",
			TargetPath:     knowledge.FactsFileRelPath,
			Lesson:         clean,
			TitlePrefix:    "Visual VLM lesson",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("visual:%s:%s", src.sourceRef, chk.CheckName)),
			EvidenceObj: map[string]any{
				"source":        "visual_vlm",
				"source_kind":   src.sourceKind,
				"source_ref":    src.sourceRef,
				"check_name":    chk.CheckName,
				"finding_state": "resolved",
				"manifest_sha":  src.manifestSHA,
			},
			ChangedFiles: src.changedFiles,
			Confidence:   "high",
			FactKind:     "invariant",
		})
	}
	for _, raw := range chk.VLMSelfInspection.Findings {
		clean := sanitizeReflectedLesson(raw, src.worktreePath)
		if clean == "" || seenVLM[clean] {
			continue
		}
		seenVLM[clean] = true
		conf := "medium"
		if laterVisualPassed {
			conf = "high"
		}
		out = append(out, proposalInput{
			ProjectID:      src.projectID,
			SessionID:      sessPtr,
			SourceKind:     "visual_failure",
			SourceDedupKey: fmt.Sprintf("visual_failure:vlm:%s:%s:%s", src.sourceRef, chk.CheckName, sha256Prefix(clean)),
			Dimension:      "INV",
			TargetKind:     "fact",
			TargetPath:     knowledge.FactsFileRelPath,
			Lesson:         clean,
			TitlePrefix:    "Visual VLM lesson",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("visual:%s:%s", src.sourceRef, chk.CheckName)),
			EvidenceObj: map[string]any{
				"source":              "visual_vlm",
				"source_kind":         src.sourceKind,
				"source_ref":          src.sourceRef,
				"check_name":          chk.CheckName,
				"finding_state":       "unresolved",
				"later_visual_passed": laterVisualPassed,
				"manifest_sha":        src.manifestSHA,
			},
			ChangedFiles: src.changedFiles,
			Confidence:   conf,
			FactKind:     "invariant",
		})
	}
	return out
}

func buildVisualDOMProposals(domOrder []domViolationGroupKey, domGroups map[domViolationGroupKey]*domViolationGroup) []proposalInput {
	var out []proposalInput
	for _, gk := range domOrder {
		grp := domGroups[gk]
		if !grp.contrastedByLaterPass && grp.occurrences < 2 {
			continue
		}
		conf := "medium"
		if grp.contrastedByLaterPass || grp.occurrences >= 3 {
			conf = "high"
		}
		targetDesc := gk.target
		if targetDesc == "" {
			targetDesc = "page"
		}
		msgPart := grp.sampleMessage
		if msgPart == "" {
			msgPart = "keep layout and WCAG DOM invariants green"
		}
		lesson := sanitizeReflectedLesson(
			fmt.Sprintf("Enforce visual DOM invariant %s on %s (%s): %s", gk.code, targetDesc, gk.checkName, truncateRunes(msgPart, 200)),
			grp.worktreePath,
		)
		out = append(out, proposalInput{
			ProjectID:      grp.projectID,
			SessionID:      grp.sessionID,
			SourceKind:     "visual_failure",
			SourceDedupKey: fmt.Sprintf("visual_failure:dom:%s:%s:%s:%s", gk.projOrGlobal, gk.checkName, gk.code, sha256Prefix(gk.target)),
			Dimension:      "INV",
			TargetKind:     "rule",
			TargetPath:     "rules/visual-invariants.md",
			Lesson:         lesson,
			TitlePrefix:    "Visual DOM invariant",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("visual_dom:%s:%s", gk.checkName, gk.code)),
			EvidenceObj: map[string]any{
				"source":                   "visual_dom",
				"check_name":               gk.checkName,
				"code":                     gk.code,
				"selector":                 grp.sampleSelector,
				"viewport":                 grp.sampleViewport,
				"occurrences":              grp.occurrences,
				"contrasted_by_later_pass": grp.contrastedByLaterPass,
				"source_refs":              grp.sourceRefs,
			},
			ChangedFiles: grp.changedFiles,
			Confidence:   conf,
			FactKind:     "invariant",
		})
	}
	return out
}

type probeRollbackPayload struct {
	Kind        string `json:"kind"`
	Probe       string `json:"probe"`
	PreApplyRef string `json:"pre_apply_ref"`
	Reason      string `json:"reason"`
}

type handoffReplyPayload struct {
	Intent    string `json:"intent"`
	ReplyText string `json:"reply_text"`
	Reply     string `json:"reply"`
	Text      string `json:"text"`
}

func harvestHandoffAndProbeFailures(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
	cpRows []checkpointReflectRow,
	maxPassedTurnBySession map[string]int,
) ([]proposalInput, int, int, error) {
	query := `
		SELECT e.session_id, e.turn_seq, e.kind, e.summary_text, e.error_or_cmd_excerpt,
		       COALESCE(e.payload_json, ''), s.primary_project_id, COALESCE(s.worktree_path, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		WHERE e.kind IN ('handoff_reply', 'probe_result')`
	var args []any
	if sid := strings.TrimSpace(opts.SessionID); sid != "" {
		query += ` AND e.session_id = ?`
		args = append(args, sid)
	}
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND s.primary_project_id = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND e.created_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY e.created_at ASC, e.seq ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("gate: query handoff/probe events: %w", err)
	}

	var out []proposalInput
	handoffErrSeen := 0
	rollbacksSeen := 0
	rollbackEventsByTurn := make(map[sessionTurnKey]bool)

	for rows.Next() {
		var (
			sid        string
			turnSeq    int
			kind       string
			summary    string
			excerpt    string
			rawPayload string
			proj       sql.NullString
			wt         string
		)
		if serr := rows.Scan(&sid, &turnSeq, &kind, &summary, &excerpt, &rawPayload, &proj, &wt); serr != nil {
			cerr := rows.Close()
			return nil, 0, 0, errors.Join(fmt.Errorf("gate: scan handoff/probe event: %w", serr), cerr)
		}
		var projPtr *string
		if proj.Valid && strings.TrimSpace(proj.String) != "" {
			p := strings.TrimSpace(proj.String)
			projPtr = &p
		}
		sCopy := sid
		laterPassed := false
		conf := "medium"
		if maxPassed, ok := maxPassedTurnBySession[sid]; ok && maxPassed > turnSeq {
			laterPassed = true
			conf = "high"
		}

		switch kind {
		case "probe_result":
			var rb probeRollbackPayload
			isRollback := false
			if strings.TrimSpace(rawPayload) != "" {
				if jerr := json.Unmarshal([]byte(rawPayload), &rb); jerr == nil && rb.Kind == "post_apply_rollback" {
					isRollback = true
				}
			}
			if isRollback {
				rollbackEventsByTurn[sessionTurnKey{sessionID: sid, turnSeq: turnSeq}] = true
				reason := strings.TrimSpace(rb.Reason)
				if reason == "" {
					reason = strings.TrimSpace(excerpt)
				}
				if reason == "" {
					reason = strings.TrimSpace(summary)
				}
				probeName := strings.TrimSpace(rb.Probe)
				if probeName == "" {
					probeName = "post_apply_probe"
				}
				preRef := strings.TrimSpace(rb.PreApplyRef)
				lessonRaw := fmt.Sprintf("Prevent post_apply_probe %s rollback (%s): %s", probeName, preRef, reason)
				if preRef == "" {
					lessonRaw = fmt.Sprintf("Prevent post_apply_probe %s rollback: %s", probeName, reason)
				}
				lesson := sanitizeReflectedLesson(lessonRaw, wt)
				rollbacksSeen++
				out = append(out, proposalInput{
					ProjectID:      projPtr,
					SessionID:      &sCopy,
					SourceKind:     "post_apply_rollback",
					SourceDedupKey: fmt.Sprintf("post_apply_rollback:%s:%d:%s", sid, turnSeq, sha256Prefix(probeName+"|"+preRef)),
					Dimension:      "INV",
					TargetKind:     "gate",
					TargetPath:     ".ace/project.toml",
					Lesson:         lesson,
					TitlePrefix:    "Post-apply rollback lesson",
					EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("rollback:%s:t%d", sid, turnSeq)),
					EvidenceObj: map[string]any{
						"source":        "post_apply_rollback_event",
						"session_id":    sid,
						"turn_seq":      turnSeq,
						"probe":         probeName,
						"pre_apply_ref": preRef,
						"reason":        sanitizeReflectedLesson(reason, wt),
						"later_passed":  laterPassed,
					},
					Confidence: conf,
					FactKind:   "invariant",
				})
				continue
			}

			cleanExcerpt := sanitizeReflectedLesson(excerpt, wt)
			if cleanExcerpt == "" {
				continue
			}
			lesson := sanitizeReflectedLesson(
				fmt.Sprintf("Fix verification probe failure before handoff: %s", truncateRunes(cleanExcerpt, 220)),
				wt,
			)
			handoffErrSeen++
			out = append(out, proposalInput{
				ProjectID:      projPtr,
				SessionID:      &sCopy,
				SourceKind:     "handoff_error",
				SourceDedupKey: fmt.Sprintf("handoff_error:probe:%s:%d:%s", sid, turnSeq, sha256Prefix(cleanExcerpt)),
				Dimension:      "INV",
				TargetKind:     "fact",
				TargetPath:     knowledge.FactsFileRelPath,
				Lesson:         lesson,
				TitlePrefix:    "Probe failure lesson",
				EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("probe_error:%s:t%d", sid, turnSeq)),
				EvidenceObj: map[string]any{
					"source":       "probe_result_error",
					"session_id":   sid,
					"turn_seq":     turnSeq,
					"excerpt":      cleanExcerpt,
					"later_passed": laterPassed,
				},
				Confidence: conf,
				FactKind:   "invariant",
			})

		case "handoff_reply":
			if strings.TrimSpace(rawPayload) == "" {
				continue
			}
			var hp handoffReplyPayload
			if jerr := json.Unmarshal([]byte(rawPayload), &hp); jerr != nil {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(hp.Intent), "error") {
				continue
			}
			reply := strings.TrimSpace(hp.ReplyText)
			if reply == "" {
				reply = strings.TrimSpace(hp.Reply)
			}
			if reply == "" {
				reply = strings.TrimSpace(hp.Text)
			}
			if reply == "" {
				reply = strings.TrimSpace(summary)
			}
			cleanReply := sanitizeReflectedLesson(reply, wt)
			if utf8.RuneCountInString(cleanReply) < 12 {
				continue
			}
			handoffErrSeen++
			out = append(out, proposalInput{
				ProjectID:      projPtr,
				SessionID:      &sCopy,
				SourceKind:     "handoff_error",
				SourceDedupKey: fmt.Sprintf("handoff_error:reply:%s:%d:%s", sid, turnSeq, sha256Prefix(cleanReply)),
				TargetKind:     "fact",
				TargetPath:     knowledge.FactsFileRelPath,
				Lesson:         cleanReply,
				TitlePrefix:    "Handoff error lesson",
				EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("handoff_error:%s:t%d", sid, turnSeq)),
				EvidenceObj: map[string]any{
					"source":       "handoff_reply_error",
					"session_id":   sid,
					"turn_seq":     turnSeq,
					"intent":       hp.Intent,
					"reply":        cleanReply,
					"later_passed": laterPassed,
				},
				Confidence: conf,
				FactKind:   "review_lesson",
			})
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, 0, 0, errors.Join(fmt.Errorf("gate: iterate handoff/probe events: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, 0, 0, fmt.Errorf("gate: close handoff/probe event rows: %w", cerr)
	}

	cpRollbacks := buildCheckpointRollbackProposals(cpRows, rollbackEventsByTurn, maxPassedTurnBySession)
	rollbacksSeen += len(cpRollbacks)
	out = append(out, cpRollbacks...)
	return out, handoffErrSeen, rollbacksSeen, nil
}

func buildCheckpointRollbackProposals(
	cpRows []checkpointReflectRow,
	rollbackEventsByTurn map[sessionTurnKey]bool,
	maxPassedTurnBySession map[string]int,
) []proposalInput {
	var out []proposalInput
	for _, row := range cpRows {
		if row.verification != "rolled_back" {
			continue
		}
		if rollbackEventsByTurn[sessionTurnKey{sessionID: row.sessionID, turnSeq: row.turnSeq}] {
			continue
		}
		changedFiles := parseChangedFilesText(row.changedFilesText)
		laterPassed := false
		conf := "medium"
		if maxPassed, ok := maxPassedTurnBySession[row.sessionID]; ok && maxPassed > row.turnSeq {
			laterPassed = true
			conf = "high"
		}
		scope := "target deployment"
		if len(changedFiles) > 0 {
			scope = strings.Join(changedFiles[:min(3, len(changedFiles))], ", ")
		}
		lesson := sanitizeReflectedLesson(
			fmt.Sprintf("Verify post-apply health before apply for %s (turn %d rolled back)", scope, row.turnSeq),
			row.worktreePath,
		)
		sCopy := row.sessionID
		out = append(out, proposalInput{
			ProjectID:      row.projectID,
			SessionID:      &sCopy,
			SourceKind:     "post_apply_rollback",
			SourceDedupKey: fmt.Sprintf("post_apply_rollback:%s:%d:checkpoint", row.sessionID, row.turnSeq),
			Dimension:      "INV",
			TargetKind:     "gate",
			TargetPath:     ".ace/project.toml",
			Lesson:         lesson,
			TitlePrefix:    "Post-apply rollback lesson",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("rollback:%s:t%d", row.sessionID, row.turnSeq)),
			EvidenceObj: map[string]any{
				"source":        "checkpoint_rolled_back",
				"session_id":    row.sessionID,
				"turn_seq":      row.turnSeq,
				"changed_files": changedFiles,
				"later_passed":  laterPassed,
			},
			ChangedFiles: changedFiles,
			Confidence:   conf,
			FactKind:     "invariant",
		})
	}
	return out
}

type flowRepairKey struct {
	runID  string
	nodeID string
}

type flowRepairEventInfo struct {
	eventSessionID  string
	repairSessionID string
	projectID       string
	cmd             string
	strikes         int
	errorExcerpt    string
	worktreePath    string
}

func queryFlowRepairEvents(ctx context.Context, store *db.Store) (map[flowRepairKey]flowRepairEventInfo, error) {
	evRows, err := store.Reader().QueryContext(ctx, `
		SELECT e.session_id, COALESCE(e.error_or_cmd_excerpt, ''), COALESCE(e.payload_json, ''),
		       COALESCE(s.worktree_path, '')
		FROM events e
		LEFT JOIN sessions s ON s.id = e.session_id
		WHERE e.kind = 'flow_repair'
		ORDER BY e.created_at ASC, e.seq ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("gate: query flow_repair events: %w", err)
	}
	repairByNode := make(map[flowRepairKey]flowRepairEventInfo)
	for evRows.Next() {
		var (
			evSID      string
			excerpt    string
			rawPayload string
			wt         string
		)
		if serr := evRows.Scan(&evSID, &excerpt, &rawPayload, &wt); serr != nil {
			cerr := evRows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan flow_repair event: %w", serr), cerr)
		}
		if strings.TrimSpace(rawPayload) == "" {
			continue
		}
		var payload struct {
			RunID           string `json:"run_id"`
			NodeID          string `json:"node_id"`
			ProjectID       string `json:"project_id"`
			Cmd             string `json:"cmd"`
			Strikes         int    `json:"strikes"`
			ErrorExcerpt    string `json:"error_excerpt"`
			RepairSessionID string `json:"repair_session_id"`
		}
		if jerr := json.Unmarshal([]byte(rawPayload), &payload); jerr != nil {
			continue
		}
		runID := strings.TrimSpace(payload.RunID)
		nodeID := strings.TrimSpace(payload.NodeID)
		if runID == "" || nodeID == "" {
			continue
		}
		errEx := strings.TrimSpace(payload.ErrorExcerpt)
		if errEx == "" {
			errEx = strings.TrimSpace(excerpt)
		}
		repairByNode[flowRepairKey{runID: runID, nodeID: nodeID}] = flowRepairEventInfo{
			eventSessionID:  strings.TrimSpace(evSID),
			repairSessionID: strings.TrimSpace(payload.RepairSessionID),
			projectID:       strings.TrimSpace(payload.ProjectID),
			cmd:             strings.TrimSpace(payload.Cmd),
			strikes:         payload.Strikes,
			errorExcerpt:    errEx,
			worktreePath:    strings.TrimSpace(wt),
		}
	}
	if rerr := evRows.Err(); rerr != nil {
		cerr := evRows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate flow_repair events: %w", rerr), cerr)
	}
	if cerr := evRows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close flow_repair event rows: %w", cerr)
	}
	return repairByNode, nil
}

func harvestFlowRepairs(ctx context.Context, store *db.Store, opts ReflectOptions) ([]proposalInput, int, int, error) {
	repairByNode, err := queryFlowRepairEvents(ctx, store)
	if err != nil {
		return nil, 0, 0, err
	}

	query := `
		SELECT fn.id, fn.run_id, fn.project_id, fn.worker_session_id, fn.title, fn.prompt_spec,
		       COALESCE(fn.worktree_path, ''), fn.consecutive_gate_failures, COALESCE(fn.error_summary, ''),
		       fr.primary_project_id, fr.origin_session_id
		FROM flow_nodes fn
		JOIN flow_runs fr ON fr.id = fn.run_id
		WHERE fn.node_kind = 'exec'
		  AND fn.status = 'done'
		  AND fn.resolution_state = 'superseded'
		  AND fn.consecutive_gate_failures > 0`
	var args []any
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		query += ` AND COALESCE(fn.project_id, fr.primary_project_id) = ?`
		args = append(args, pid)
	}
	if opts.SinceUnix > 0 {
		query += ` AND fn.updated_at >= ?`
		args = append(args, opts.SinceUnix)
	}
	query += ` ORDER BY fn.updated_at ASC, fn.id ASC;`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("gate: query flow_nodes for flow_repair: %w", err)
	}

	type rawFlowRepairNode struct {
		nodeID     string
		runID      string
		projID     *string
		workerSess string
		originSess string
		title      string
		promptSpec string
		wt         string
		strikes    int
		errSummary string
	}
	var nodes []rawFlowRepairNode
	for rows.Next() {
		var (
			nodeID     string
			runID      string
			nodeProj   sql.NullString
			workerSess sql.NullString
			title      string
			promptSpec string
			wt         string
			strikes    int
			errSummary string
			runProj    sql.NullString
			originSess sql.NullString
		)
		if serr := rows.Scan(&nodeID, &runID, &nodeProj, &workerSess, &title, &promptSpec, &wt, &strikes, &errSummary, &runProj, &originSess); serr != nil {
			cerr := rows.Close()
			return nil, 0, 0, errors.Join(fmt.Errorf("gate: scan flow_repair node: %w", serr), cerr)
		}
		var projPtr *string
		if nodeProj.Valid && strings.TrimSpace(nodeProj.String) != "" {
			p := strings.TrimSpace(nodeProj.String)
			projPtr = &p
		} else if runProj.Valid && strings.TrimSpace(runProj.String) != "" {
			p := strings.TrimSpace(runProj.String)
			projPtr = &p
		}
		nodes = append(nodes, rawFlowRepairNode{
			nodeID:     nodeID,
			runID:      runID,
			projID:     projPtr,
			workerSess: strings.TrimSpace(workerSess.String),
			originSess: strings.TrimSpace(originSess.String),
			title:      strings.TrimSpace(title),
			promptSpec: strings.TrimSpace(promptSpec),
			wt:         strings.TrimSpace(wt),
			strikes:    strikes,
			errSummary: strings.TrimSpace(errSummary),
		})
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, 0, 0, errors.Join(fmt.Errorf("gate: iterate flow_repair nodes: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, 0, 0, fmt.Errorf("gate: close flow_repair node rows: %w", cerr)
	}

	filterSID := strings.TrimSpace(opts.SessionID)
	var out []proposalInput
	scanned := 0
	seen := 0
	for _, n := range nodes {
		evInfo, hasEv := repairByNode[flowRepairKey{runID: n.runID, nodeID: n.nodeID}]
		if filterSID != "" {
			matches := n.workerSess == filterSID || n.originSess == filterSID ||
				(hasEv && (evInfo.eventSessionID == filterSID || evInfo.repairSessionID == filterSID))
			if !matches {
				continue
			}
		}
		scanned++

		wt := n.wt
		if wt == "" && hasEv {
			wt = evInfo.worktreePath
		}
		cmd := n.promptSpec
		if hasEv && evInfo.cmd != "" {
			cmd = evInfo.cmd
		}
		errExcerpt := n.errSummary
		if hasEv && evInfo.errorExcerpt != "" {
			errExcerpt = evInfo.errorExcerpt
		}
		strikes := n.strikes
		if hasEv && evInfo.strikes > strikes {
			strikes = evInfo.strikes
		}
		cleanCmd := sanitizeReflectedLesson(cmd, wt)
		cleanExcerpt := sanitizeReflectedLesson(errExcerpt, wt)
		label := cleanCmd
		if label == "" {
			label = sanitizeReflectedLesson(n.title, wt)
		}
		if label == "" {
			label = n.nodeID
		}
		var lesson string
		if cleanExcerpt != "" {
			lesson = sanitizeReflectedLesson(
				fmt.Sprintf("Prevent flow exec gate failure on %s (%d strike(s)): %s", truncateRunes(label, 80), strikes, truncateRunes(cleanExcerpt, 200)),
				wt,
			)
		} else {
			lesson = sanitizeReflectedLesson(
				fmt.Sprintf("Verify flow exec gate %s after auto-repair (%d strike(s))", truncateRunes(label, 120), strikes),
				wt,
			)
		}

		var sessPtr *string
		for _, candSID := range []string{evInfo.repairSessionID, evInfo.eventSessionID, n.workerSess, n.originSess} {
			if candSID == "" {
				continue
			}
			lookedUpSess, _, lerr := lookupSessionContext(ctx, store, candSID)
			if lerr != nil {
				return nil, scanned, seen, lerr
			}
			if lookedUpSess != nil {
				sessPtr = lookedUpSess
				break
			}
		}

		projPtr := n.projID
		if projPtr == nil && hasEv && evInfo.projectID != "" {
			p := evInfo.projectID
			projPtr = &p
		}

		seen++
		out = append(out, proposalInput{
			ProjectID:      projPtr,
			SessionID:      sessPtr,
			SourceKind:     "flow_repair",
			SourceDedupKey: fmt.Sprintf("flow_repair:%s:%s", n.runID, n.nodeID),
			Dimension:      "INV",
			TargetKind:     "fact",
			TargetPath:     knowledge.FactsFileRelPath,
			Lesson:         lesson,
			TitlePrefix:    "Flow repair lesson",
			EvidenceRef:    sanitizeEvidenceRef(fmt.Sprintf("flow_repair:%s:%s", n.runID, n.nodeID)),
			EvidenceObj: map[string]any{
				"source":            "flow_repair",
				"flow_run_id":       n.runID,
				"flow_node_id":      n.nodeID,
				"node_title":        n.title,
				"cmd":               cleanCmd,
				"strikes":           strikes,
				"error_excerpt":     cleanExcerpt,
				"repair_session_id": evInfo.repairSessionID,
				"has_repair_event":  hasEv,
			},
			Confidence: "high",
			FactKind:   "invariant",
		})
	}
	return out, scanned, seen, nil
}

// ApplyProposalDeps supplies dependencies for shared proposal application.
type ApplyProposalDeps struct {
	Store             *db.Store
	KnowledgeDir      string
	ConfigDir         string
	LinterOptions     knowledge.LinterOptions
	Clock             config.Clock
	ProjectRootLookup func(ctx context.Context, projectID string) (string, error)
}

// ApplyProposalResult summarizes an applied or approved knowledge proposal.
type ApplyProposalResult struct {
	Proposal        db.KnowledgeProposal `json:"proposal"`
	AppliedRef      string               `json:"applied_ref,omitempty"`
	KnowledgeItemID string               `json:"knowledge_item_id,omitempty"`
	StorageRef      string               `json:"storage_ref,omitempty"`
	TargetPath      string               `json:"target_path,omitempty"`
}

type applyProposalOpts struct {
	ReviveItemID     string
	ExtraAnchors     []string
	RuleNameOverride string
	// AllowUnscopedAutoRule permits actor="auto_critic" to apply an auto rule that has no
	// project: frontmatter and/or no paths: globs. It is only set by the full-auto
	// adjudicator path; conservative adjudication and human applies keep requiring a
	// project-scoped, path-gated auto rule.
	AllowUnscopedAutoRule bool
	// AllowAutoSkill permits actor="auto_critic" to apply a skill proposal. It is only set by
	// the full-auto adjudicator path; human-approved applies and conservative adjudication keep
	// rejecting auto-applied skills with ErrProposalApplyNotAllowed.
	AllowAutoSkill bool
}

type proposalApplyPlan struct {
	applyFn          func(context.Context) (string, error)
	itemScope        string
	itemProjID       *string
	itemKind         string
	storageRef       string
	itemID           string
	itemBody         string
	itemTitle        string
	cueOrPaths       []string
	anchorSrc        string
	targetPath       string
	adjudicationJSON string
}

// ApplyApprovedProposal atomically transitions a pending proposal through pending -> approved -> applied
// (reverting approved -> pending on any disk failure), writes the target fact, rule, or skill to disk,
// and upserts the tracking knowledge_items row with origin "auto_adjudicated" (when actor == "auto_critic")
// or "human_approved".
func ApplyApprovedProposal(
	ctx context.Context,
	deps ApplyProposalDeps,
	proposalID, actor string,
	requireCleanWorktree bool,
) (ApplyProposalResult, error) {
	return applyApprovedProposalWithOpts(ctx, deps, proposalID, actor, requireCleanWorktree, applyProposalOpts{})
}

func applyApprovedProposalWithOpts(
	ctx context.Context,
	deps ApplyProposalDeps,
	proposalID, actor string,
	requireCleanWorktree bool,
	opts applyProposalOpts,
) (ApplyProposalResult, error) {
	if deps.Store == nil {
		return ApplyProposalResult{}, errors.New("gate: nil db store")
	}
	propID := strings.TrimSpace(proposalID)
	if propID == "" {
		return ApplyProposalResult{}, fmt.Errorf("%w: empty proposal id", db.ErrInvalidProposal)
	}
	clk := deps.Clock
	if clk == nil {
		clk = config.RealClock{}
	}
	nowUnix := clk.Now().Unix()

	p, err := deps.Store.GetKnowledgeProposal(ctx, propID)
	if err != nil {
		return ApplyProposalResult{}, err
	}
	if p.Status != "pending" {
		return ApplyProposalResult{}, fmt.Errorf("%w: proposal %s is already %s", db.ErrProposalAlreadyResolved, propID, p.Status)
	}
	if p.LintStatus == "failed" {
		return ApplyProposalResult{}, ErrProposalLintFailed
	}

	origin := "human_approved"
	isAuto := strings.TrimSpace(actor) == "auto_critic"
	if isAuto {
		origin = "auto_adjudicated"
	}

	switch p.TargetKind {
	case "gate", "model_profile":
		if isAuto {
			return ApplyProposalResult{}, fmt.Errorf("%w: %s cannot be auto-applied", ErrProposalApplyNotAllowed, p.TargetKind)
		}
		updated, cerr := deps.Store.TransitionKnowledgeProposalStatus(ctx, propID, "pending", "approved", nil)
		if cerr != nil {
			return ApplyProposalResult{}, cerr
		}
		return ApplyProposalResult{Proposal: updated, TargetPath: p.TargetPath}, nil

	case "fact", "rule", "skill":
		if isAuto && p.TargetKind == "skill" && !opts.AllowAutoSkill {
			return ApplyProposalResult{}, fmt.Errorf("%w: skill cannot be auto-applied", ErrProposalApplyNotAllowed)
		}
	default:
		return ApplyProposalResult{}, fmt.Errorf("%w: unsupported target_kind %q", db.ErrInvalidProposal, p.TargetKind)
	}

	plan, err := buildProposalApplyPlan(ctx, deps, p, isAuto, requireCleanWorktree, clk, opts)
	if err != nil {
		return ApplyProposalResult{}, err
	}
	return commitProposalApply(ctx, deps, propID, origin, nowUnix, opts, plan)
}

func buildProposalApplyPlan(
	ctx context.Context,
	deps ApplyProposalDeps,
	p db.KnowledgeProposal,
	isAuto bool,
	requireCleanWorktree bool,
	clk config.Clock,
	opts applyProposalOpts,
) (proposalApplyPlan, error) {
	kopts := deps.LinterOptions
	if kopts.Clock == nil {
		kopts.Clock = clk
	}
	kopts.RequireCleanWorktree = requireCleanWorktree
	knowledgeDir := strings.TrimSpace(deps.KnowledgeDir)

	var plan proposalApplyPlan
	plan.adjudicationJSON = p.AdjudicationJSON

	switch p.TargetKind {
	case "fact":
		factKind := deriveProposalFactKind(p)
		cue := strings.TrimSpace(p.Cue)
		if cue != "" && strings.ContainsAny(cue, "*/") && glob.ValidateGlob(cue) == nil && !knowledge.IsPathGatedFactCue(cue) {
			cue = ""
		}
		meta := knowledge.FactMetadata{
			Cue:         cue,
			EvidenceRef: p.ID,
			Kind:        factKind,
			Confidence:  p.Confidence,
		}
		projRoot := ""
		if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
			pid := strings.TrimSpace(*p.ProjectID)
			resolved, rerr := resolveProjectRoot(ctx, deps, pid)
			if rerr != nil {
				return proposalApplyPlan{}, rerr
			}
			if resolved != "" {
				if _, stErr := os.Stat(filepath.Join(resolved, ".git")); stErr == nil {
					projRoot = resolved
				}
			}
			if isAuto && projRoot == "" {
				return proposalApplyPlan{}, fmt.Errorf("gate: project %q has no git repository for auto fact apply", pid)
			}
		}
		if projRoot == "" && knowledgeDir == "" {
			return proposalApplyPlan{}, errors.New("gate: no project git repository or knowledge_dir configured for fact proposal")
		}
		entry := strings.TrimSpace(p.Lesson)
		if projRoot == "" {
			entry = knowledge.FormatGlobalFactText(p.Dimension, entry)
		}
		formatted, ferr := knowledge.FormatStructuredFact(entry, meta)
		if ferr != nil {
			return proposalApplyPlan{}, ferr
		}
		canonicalBullet := "- " + formatted
		contentSHA := sha256HexFull(canonicalBullet)
		plan.itemID = "fact:" + contentSHA[:16]
		plan.itemBody = canonicalBullet
		plan.itemTitle = procutil.TruncateUTF8Bytes(strings.TrimSpace(p.Title), 120)
		if plan.itemTitle == "" {
			plan.itemTitle = procutil.TruncateUTF8Bytes(entry, 120)
		}
		plan.itemKind = "always_on_fact"
		if cue != "" {
			plan.cueOrPaths = []string{cue}
			if knowledge.IsPathGatedFactCue(cue) {
				plan.itemKind = "path_gated_fact"
			}
		}
		plan.anchorSrc = entry + " " + cue
		if projRoot != "" {
			pid := strings.TrimSpace(*p.ProjectID)
			plan.itemScope = "project:" + pid
			plan.itemProjID = &pid
			plan.storageRef = knowledge.FactsFileRelPath
			plan.targetPath = knowledge.FactsFileRelPath
			plan.applyFn = func(runCtx context.Context) (string, error) {
				return knowledge.AppendStructuredFact(runCtx, projRoot, entry, meta, kopts)
			}
		} else {
			plan.itemScope = "global"
			plan.storageRef = knowledge.GlobalFactsFileName
			plan.targetPath = knowledge.GlobalFactsFileName
			plan.applyFn = func(runCtx context.Context) (string, error) {
				return knowledge.AppendStructuredGlobalFact(runCtx, knowledgeDir, entry, meta, kopts)
			}
		}

	case "rule":
		if knowledgeDir == "" {
			return proposalApplyPlan{}, knowledge.ErrKnowledgeDirUnset
		}
		ruleName, nerr := resolveProposalRuleName(p, opts.RuleNameOverride)
		if nerr != nil {
			return proposalApplyPlan{}, nerr
		}
		ruleContent := buildProposalRuleContent(p)
		doc := knowledge.ParseRuleFrontmatter(ruleName, ruleContent)
		if isAuto {
			if err := knowledge.LintAutoKnowledgeContent(ruleContent); err != nil {
				return proposalApplyPlan{}, err
			}
			if !opts.AllowUnscopedAutoRule {
				if doc.ProjectID == "" {
					return proposalApplyPlan{}, errors.New("gate: auto rule requires project frontmatter")
				}
				if err := knowledge.ValidateAutoRulePathGlobs(doc.Paths); err != nil {
					return proposalApplyPlan{}, err
				}
			} else if len(doc.Paths) > 0 {
				if err := knowledge.ValidateAutoRulePathGlobs(doc.Paths); err != nil {
					return proposalApplyPlan{}, err
				}
			}
		}
		plan.itemScope = "global"
		if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
			pid := strings.TrimSpace(*p.ProjectID)
			plan.itemScope = "project:" + pid
			plan.itemProjID = &pid
		}
		plan.itemKind = "always_on_rule"
		if len(doc.Paths) > 0 {
			plan.itemKind = "path_gated_rule"
			plan.cueOrPaths = doc.Paths
		}
		plan.storageRef = "rules/" + ruleName + ".md"
		plan.targetPath = plan.storageRef
		plan.itemID = "rule:" + ruleName + ".md"
		plan.itemBody = ruleContent
		plan.itemTitle = procutil.TruncateUTF8Bytes(strings.TrimSpace(p.Title), 120)
		plan.anchorSrc = doc.Body + " " + strings.Join(doc.Paths, " ")
		plan.applyFn = func(_ context.Context) (string, error) {
			if werr := knowledge.WriteRule(knowledgeDir, deps.ConfigDir, ruleName, ruleContent, kopts); werr != nil {
				return "", werr
			}
			return plan.storageRef, nil
		}

	case "skill":
		if knowledgeDir == "" {
			return proposalApplyPlan{}, knowledge.ErrKnowledgeDirUnset
		}
		slug := resolveProposalSkillSlug(p)
		skillContent := buildProposalSkillContent(p, slug)
		plan.itemScope = "global"
		if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
			pid := strings.TrimSpace(*p.ProjectID)
			plan.itemScope = "project:" + pid
			plan.itemProjID = &pid
		}
		plan.itemKind = "skill"
		plan.storageRef = "skills/" + slug + "/SKILL.md"
		plan.targetPath = plan.storageRef
		plan.itemID = "skill:" + slug
		plan.itemBody = skillContent
		plan.itemTitle = procutil.TruncateUTF8Bytes(strings.TrimSpace(p.Title), 120)
		plan.anchorSrc = p.Lesson + " " + p.Cue + " " + slug
		plan.applyFn = func(_ context.Context) (string, error) {
			if _, werr := knowledge.WriteSkillWithOptions(knowledgeDir, deps.ConfigDir, slug, skillContent, kopts); werr != nil {
				return "", werr
			}
			return plan.storageRef, nil
		}
	}
	return plan, nil
}

func commitProposalApply(
	ctx context.Context,
	deps ApplyProposalDeps,
	propID, origin string,
	nowUnix int64,
	opts applyProposalOpts,
	plan proposalApplyPlan,
) (ApplyProposalResult, error) {
	// Atomic CAS pending -> approved before any disk mutation to prevent double-apply.
	if _, cerr := deps.Store.TransitionKnowledgeProposalStatus(ctx, propID, "pending", "approved", nil); cerr != nil {
		return ApplyProposalResult{}, cerr
	}

	appliedRef, applyErr := plan.applyFn(ctx)
	if applyErr != nil {
		revCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, revErr := deps.Store.TransitionKnowledgeProposalStatus(revCtx, propID, "approved", "pending", nil); revErr != nil {
			return ApplyProposalResult{}, errors.Join(applyErr, fmt.Errorf("gate: revert proposal %s status: %w", propID, revErr))
		}
		return ApplyProposalResult{}, applyErr
	}

	finalizeCtx, finalizeCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finalizeCancel()
	updated, terr := deps.Store.TransitionKnowledgeProposalStatus(finalizeCtx, propID, "approved", "applied", &appliedRef)
	if terr != nil {
		return ApplyProposalResult{}, terr
	}

	curEpoch, eerr := deps.Store.GetActivityEpoch(finalizeCtx, plan.itemScope)
	if eerr != nil {
		return ApplyProposalResult{}, fmt.Errorf("gate: get activity epoch for %s: %w", plan.itemScope, eerr)
	}

	finalItemID := plan.itemID
	if reviveID := strings.TrimSpace(opts.ReviveItemID); reviveID != "" {
		if rerr := deps.Store.RestoreKnowledgeItem(finalizeCtx, reviveID, curEpoch, nowUnix); rerr != nil {
			return ApplyProposalResult{}, fmt.Errorf("gate: restore archived knowledge_item %s: %w", reviveID, rerr)
		}
		finalItemID = reviveID
	}

	cueJSON := "[]"
	if len(plan.cueOrPaths) > 0 {
		rawCue, merr := json.Marshal(plan.cueOrPaths)
		if merr != nil {
			return ApplyProposalResult{}, fmt.Errorf("gate: marshal cue_or_paths_json: %w", merr)
		}
		cueJSON = string(rawCue)
	}

	extraAnchors := append([]string(nil), opts.ExtraAnchors...)
	if strings.TrimSpace(plan.adjudicationJSON) != "" {
		var rec struct {
			AnchorTokens []string `json:"anchor_tokens"`
		}
		if jerr := json.Unmarshal([]byte(plan.adjudicationJSON), &rec); jerr == nil && len(rec.AnchorTokens) > 0 {
			extraAnchors = append(extraAnchors, rec.AnchorTokens...)
		}
	}
	anchors := mergeValidatedAnchorTokens(plan.anchorSrc, "", extraAnchors)
	anchorBytes, merr := json.Marshal(anchors)
	if merr != nil {
		return ApplyProposalResult{}, fmt.Errorf("gate: marshal anchor_tokens_json: %w", merr)
	}

	propIDCopy := propID
	item := db.KnowledgeItem{
		ID:               finalItemID,
		Scope:            plan.itemScope,
		ProjectID:        plan.itemProjID,
		ItemKind:         plan.itemKind,
		Origin:           origin,
		SourceProposalID: &propIDCopy,
		StorageRef:       plan.storageRef,
		ContentSHA256:    sha256HexFull(plan.itemBody),
		Title:            plan.itemTitle,
		Content:          plan.itemBody,
		CueOrPathsJSON:   cueJSON,
		AnchorTokensJSON: string(anchorBytes),
		Pinned:           false,
		Status:           "active",
		CreatedEpoch:     curEpoch,
		CreatedAt:        nowUnix,
		UpdatedAt:        nowUnix,
	}
	if uerr := deps.Store.UpsertKnowledgeItem(finalizeCtx, item); uerr != nil {
		return ApplyProposalResult{}, fmt.Errorf("gate: upsert knowledge_item %s: %w", finalItemID, uerr)
	}

	return ApplyProposalResult{
		Proposal:        updated,
		AppliedRef:      appliedRef,
		KnowledgeItemID: finalItemID,
		StorageRef:      plan.storageRef,
		TargetPath:      plan.targetPath,
	}, nil
}

func sha256HexFull(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func parseJSONStringSlice(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

func deriveProposalFactKind(p db.KnowledgeProposal) string {
	if _, parsedMeta := knowledge.ParseStructuredFactLine(p.ProposedContent); parsedMeta.Kind != "" {
		return parsedMeta.Kind
	}
	switch p.SourceKind {
	case "review_finding":
		return "review_lesson"
	case "gate_recovery", "three_strike", "human_unlock", "visual_failure", "post_apply_rollback", "flow_repair":
		return "invariant"
	default:
		if p.Dimension == "INV" {
			return "invariant"
		}
		return "hypothesis"
	}
}

func resolveProjectRoot(ctx context.Context, deps ApplyProposalDeps, projectID string) (string, error) {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return "", nil
	}
	if deps.ProjectRootLookup != nil {
		root, err := deps.ProjectRootLookup(ctx, pid)
		if err != nil {
			return "", fmt.Errorf("gate: resolve project root %s: %w", pid, err)
		}
		if strings.TrimSpace(root) != "" {
			return strings.TrimSpace(root), nil
		}
	}
	if deps.Store == nil {
		return "", nil
	}
	var rootPath string
	err := deps.Store.Reader().QueryRowContext(ctx, `SELECT root_path FROM projects WHERE id = ?;`, pid).Scan(&rootPath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("gate: query project root_path %s: %w", pid, err)
	}
	return strings.TrimSpace(rootPath), nil
}

func resolveProposalRuleName(p db.KnowledgeProposal, override string) (string, error) {
	if ov := strings.TrimSpace(override); ov != "" {
		return knowledge.ValidateRuleName(ov)
	}
	tp := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p.TargetPath)), "./")
	tp = strings.TrimPrefix(tp, "rules/")
	if tp != "" && !strings.Contains(tp, "/") {
		if clean, err := knowledge.ValidateRuleName(tp); err == nil {
			return clean, nil
		}
	}
	slug := slugifyIdentifier(p.Title, 32)
	if slug == "" {
		slug = "rule"
	}
	cand := fmt.Sprintf("rule-%s-%s", slug, sha256Prefix(p.ID)[:6])
	return knowledge.ValidateRuleName(cand)
}

func buildProposalRuleContent(p db.KnowledgeProposal) string {
	norm := strings.ReplaceAll(p.ProposedContent, "\r\n", "\n")
	if strings.HasPrefix(norm, "---\n") {
		if !strings.HasSuffix(norm, "\n") {
			norm += "\n"
		}
		return norm
	}
	var b strings.Builder
	hasProj := p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != ""
	cue := strings.TrimSpace(p.Cue)
	hasCueGlob := knowledge.IsPathGatedFactCue(cue)
	if hasProj || hasCueGlob {
		b.WriteString("---\n")
		if hasProj {
			fmt.Fprintf(&b, "project: %s\n", sanitizeYAMLScalarLine(*p.ProjectID))
		}
		if hasCueGlob {
			b.WriteString("paths:\n")
			fmt.Fprintf(&b, "  - %q\n", sanitizeYAMLScalarLine(cue))
		}
		b.WriteString("---\n")
	}
	title := normalizeSingleLine(p.Title)
	if title != "" {
		fmt.Fprintf(&b, "# %s\n\n", title)
	}
	body := strings.TrimSpace(p.Lesson)
	if body == "" {
		body = strings.TrimSpace(norm)
	}
	b.WriteString(body)
	b.WriteString("\n")
	return b.String()
}

func resolveProposalSkillSlug(p db.KnowledgeProposal) string {
	tp := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p.TargetPath)), "./")
	tp = strings.TrimPrefix(tp, "skills/")
	tp = strings.TrimSuffix(tp, "/SKILL.md")
	tp = strings.TrimSuffix(tp, "SKILL.md")
	tp = strings.Trim(tp, "/")
	if idx := strings.IndexByte(tp, '/'); idx > 0 {
		tp = tp[:idx]
	}
	slug := slugifyIdentifier(tp, 64)
	if slug == "" {
		slug = slugifyIdentifier(p.Title, 48)
	}
	if slug == "" {
		slug = "skill-" + sha256Prefix(p.ID)[:8]
	}
	return slug
}

func buildProposalSkillContent(p db.KnowledgeProposal, slug string) string {
	norm := strings.ReplaceAll(p.ProposedContent, "\r\n", "\n")
	if strings.HasPrefix(norm, "---\n") || strings.HasPrefix(norm, "# ") {
		if !strings.HasSuffix(norm, "\n") {
			norm += "\n"
		}
		return norm
	}
	desc := normalizeSingleLine(p.Title)
	if desc == "" {
		desc = normalizeSingleLine(p.Lesson)
	}
	desc = sanitizeYAMLScalarLine(truncateRunes(desc, 120))
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "name: %s\n", slug)
	fmt.Fprintf(&b, "description: %q\n", desc)
	if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
		fmt.Fprintf(&b, "project: %s\n", sanitizeYAMLScalarLine(*p.ProjectID))
	}
	b.WriteString("---\n")
	title := normalizeSingleLine(p.Title)
	if title == "" {
		title = slug
	}
	fmt.Fprintf(&b, "# %s\n\n## Trigger\n", title)
	if cue := strings.TrimSpace(p.Cue); cue != "" {
		fmt.Fprintf(&b, "When working with `%s` or related workflows:\n\n", cue)
	} else {
		b.WriteString("When handling this recurring operational workflow:\n\n")
	}
	body := strings.TrimSpace(p.Lesson)
	if body == "" {
		body = strings.TrimSpace(norm)
	}
	b.WriteString(body)
	b.WriteString("\n")
	return b.String()
}

func removeAutoKnowledgeArtifact(
	ctx context.Context,
	store *db.Store,
	knowledgeDir, configDir string,
	linterOpts knowledge.LinterOptions,
	repoRoot string,
	item db.KnowledgeItem,
	reason string,
	curEpoch int64,
	nowUnix int64,
) (skippedDirty bool, err error) {
	switch item.ItemKind {
	case "path_gated_fact", "always_on_fact":
		if item.ProjectID != nil && strings.TrimSpace(*item.ProjectID) != "" {
			if strings.TrimSpace(repoRoot) == "" {
				return false, nil
			}
			_, _, rerr := knowledge.RemoveProjectFactLine(ctx, repoRoot, item.Content, reason, true)
			if rerr != nil {
				if errors.Is(rerr, knowledge.ErrDirtyWorktreeForAutoFact) {
					return true, nil
				}
				return false, fmt.Errorf("gate: remove project fact line for %s: %w", item.ID, rerr)
			}
			return false, nil
		}
		if strings.TrimSpace(knowledgeDir) != "" {
			if _, rerr := knowledge.RemoveGlobalFactLine(knowledgeDir, item.Content); rerr != nil {
				return false, fmt.Errorf("gate: remove global fact line for %s: %w", item.ID, rerr)
			}
		}
		return false, nil

	case "path_gated_rule", "always_on_rule":
		ruleName, ok := extractAutoRuleNameFromRef(item.StorageRef)
		if !ok {
			if after, hasPref := strings.CutPrefix(item.ID, "rule:"); hasPref {
				if clean, verr := knowledge.ValidateRuleName(after); verr == nil && strings.HasPrefix(clean, "auto-") {
					ruleName = clean
					ok = true
				}
			}
		}
		if !ok || strings.TrimSpace(knowledgeDir) == "" {
			return false, nil
		}
		if _, derr := knowledge.DeleteRule(knowledgeDir, configDir, ruleName, linterOpts); derr != nil {
			if errors.Is(derr, os.ErrNotExist) || errors.Is(derr, knowledge.ErrConfigManagedRule) {
				return false, nil
			}
			return false, fmt.Errorf("gate: delete auto rule %s for %s: %w", ruleName, item.ID, derr)
		}
		return false, nil

	case "tool_macro":
		if store != nil {
			if macroID, ok := strings.CutPrefix(item.ID, "macro:"); ok && macroID != "" {
				if serr := store.SetToolMacroStatus(ctx, macroID, "archived", curEpoch, nowUnix); serr != nil && !errors.Is(serr, db.ErrToolMacroNotFound) {
					return false, fmt.Errorf("gate: archive tool_macro %s: %w", macroID, serr)
				}
			}
		}
		return false, nil

	default:
		return false, nil
	}
}

const (
	minMacroCommandBytes        = 24
	defaultMacroMinOccurrences  = 3
	defaultMaxActiveMacros      = 15
	defaultToolCommandRetention = 14 * 86400
	defaultToolCommandMaxRows   = 5000
)

type macroLexItem struct {
	isOp   bool
	text   string
	quoted bool
}

type macroCandidateRun struct {
	entry db.ToolCommandLogEntry
	items []macroLexItem
}

type macroCandidateGroup struct {
	key           string
	runner        string
	firstID       int64
	totalRuns     int
	successRuns   []macroCandidateRun
	distinctTurns map[sessionTurnKey]bool
}

var trivialMacroBinaries = map[string]bool{
	"ls":    true,
	"pwd":   true,
	"echo":  true,
	"cat":   true,
	"cd":    true,
	"true":  true,
	"false": true,
}

var disallowedMacroOperators = map[string]bool{
	"<":   true,
	">":   true,
	">>":  true,
	"<<":  true,
	"<<<": true,
	"&":   true,
	"\n":  true,
}

var disallowedMacroFlagPrefixes = []string{
	"--exec=",
	"--exec-path=",
	"--eval=",
	"--pre=",
	"--output=",
	"--out=",
	"--git-dir=",
	"--work-tree=",
	"--config-env=",
	"--upload-pack=",
	"--receive-pack=",
}

// MineToolMacros mines unmined tool_command_log entries for structurally recurring successful
// commands, generalizes variable argument slots into typed unquoted placeholders, dry-runs
// policy.RenderAndValidateMacroStep over every historical sample, upserts promoted tool_macros
// and matching knowledge_items rows, and marks processed commands mined with retention pruning.
func MineToolMacros(
	ctx context.Context,
	store *db.Store,
	broker *policy.Broker,
	projectID, repoRoot string,
	curEpoch int64,
	cfg config.LearningConfig,
	nowUnix int64,
) (int, error) {
	if store == nil {
		return 0, errors.New("gate: nil db store")
	}
	if broker == nil {
		return 0, errors.New("gate: nil policy broker")
	}

	minOcc := cfg.MacroMinOccurrences
	if minOcc <= 0 {
		minOcc = defaultMacroMinOccurrences
	}
	maxActive := cfg.MaxActiveMacrosPerProject
	if maxActive <= 0 {
		maxActive = defaultMaxActiveMacros
	}

	pid := strings.TrimSpace(projectID)
	scope := "global"
	var projPtr *string
	if pid != "" {
		scope = "project:" + pid
		pCopy := pid
		projPtr = &pCopy
	}

	entries, err := store.ListUnminedToolCommands(ctx, pid, 500)
	if err != nil {
		return 0, fmt.Errorf("gate: list unmined tool commands: %w", err)
	}
	if len(entries) == 0 {
		return 0, nil
	}

	allIDs, groupList := groupCommandsForMacroMining(entries)

	existingActive, err := store.ListToolMacros(ctx, scope, "active")
	if err != nil {
		return 0, fmt.Errorf("gate: list active tool_macros (%s): %w", scope, err)
	}
	existingByFP := make(map[string]bool, len(existingActive))
	existingNames := make(map[string]bool, len(existingActive))
	for _, m := range existingActive {
		existingByFP[m.FingerprintSHA256] = true
		existingNames[m.Name] = true
	}
	activeCount := len(existingActive)

	sctx := policy.SessionContext{
		SessionID:        "macro-miner",
		PrimaryProjectID: projPtr,
		WorktreePath:     strings.TrimSpace(repoRoot),
		Mode:             "act",
		EditStrategyMode: "fuzzy_4stage",
	}

	promoted := 0
	for _, grp := range groupList {
		if activeCount >= maxActive {
			break
		}
		succCount := len(grp.successRuns)
		if succCount < minOcc || len(grp.distinctTurns) < 2 {
			continue
		}
		if succCount*5 < grp.totalRuns*4 {
			continue
		}

		tmpl, params, sampleArgs, ok := synthesizeMacroTemplate(grp.successRuns)
		if !ok {
			continue
		}
		readOnly, valid := dryRunValidateMacroCandidate(broker, sctx, tmpl, params, sampleArgs)
		if !valid {
			continue
		}

		paramsBytes, merr := json.Marshal(params)
		if merr != nil {
			return promoted, fmt.Errorf("gate: marshal macro params schema: %w", merr)
		}
		stepsBytes, merr := json.Marshal([]string{tmpl})
		if merr != nil {
			return promoted, fmt.Errorf("gate: marshal macro steps: %w", merr)
		}
		fp := sha256HexFull(grp.runner + "\x00" + tmpl + "\x00" + string(paramsBytes))
		if existingByFP[fp] {
			continue
		}

		macroID := "tm-" + fp[:16]
		name := buildSynthesizedMacroName(grp.successRuns[0].items, fp, existingNames)
		desc := fmt.Sprintf("Auto-mined %s macro (%d/%d runs): %s", grp.runner, succCount, grp.totalRuns, truncateRunes(tmpl, 120))
		if uerr := persistSynthesizedMacro(ctx, store, macroPersistParams{
			macroID:     macroID,
			scope:       scope,
			projPtr:     projPtr,
			name:        name,
			desc:        desc,
			runner:      grp.runner,
			readOnly:    readOnly,
			paramsJSON:  string(paramsBytes),
			stepsJSON:   string(stepsBytes),
			fp:          fp,
			tmpl:        tmpl,
			curEpoch:    curEpoch,
			totalRuns:   int64(grp.totalRuns),
			successRuns: int64(succCount),
			nowUnix:     nowUnix,
		}); uerr != nil {
			return promoted, uerr
		}

		existingByFP[fp] = true
		existingNames[name] = true
		activeCount++
		promoted++
	}

	if merr := store.MarkToolCommandsMinedAndPrune(ctx, allIDs, nowUnix, defaultToolCommandRetention, defaultToolCommandMaxRows); merr != nil {
		return promoted, fmt.Errorf("gate: mark tool commands mined and prune: %w", merr)
	}
	return promoted, nil
}

type macroPersistParams struct {
	macroID     string
	scope       string
	projPtr     *string
	name        string
	desc        string
	runner      string
	readOnly    bool
	paramsJSON  string
	stepsJSON   string
	fp          string
	tmpl        string
	curEpoch    int64
	totalRuns   int64
	successRuns int64
	nowUnix     int64
}

func persistSynthesizedMacro(ctx context.Context, store *db.Store, in macroPersistParams) error {
	macro := db.ToolMacro{
		ID:                in.macroID,
		Scope:             in.scope,
		ProjectID:         in.projPtr,
		Name:              in.name,
		Description:       in.desc,
		Runner:            in.runner,
		ReadOnly:          in.readOnly,
		ParamsSchemaJSON:  in.paramsJSON,
		StepsJSON:         in.stepsJSON,
		FingerprintSHA256: in.fp,
		Status:            "active",
		Pinned:            false,
		CreatedEpoch:      in.curEpoch,
		LastUsedEpoch:     in.curEpoch,
		RunCount:          in.totalRuns,
		SuccessCount:      in.successRuns,
		FailCount:         in.totalRuns - in.successRuns,
		CreatedAt:         in.nowUnix,
		UpdatedAt:         in.nowUnix,
	}
	if uerr := store.UpsertToolMacro(ctx, macro); uerr != nil {
		return fmt.Errorf("gate: upsert synthesized tool_macro %s: %w", in.macroID, uerr)
	}

	anchors := knowledge.ExtractAnchorTokens(in.tmpl + " " + in.name)
	anchorBytes, merr := json.Marshal(anchors)
	if merr != nil {
		return fmt.Errorf("gate: marshal macro anchor_tokens: %w", merr)
	}
	ki := db.KnowledgeItem{
		ID:               "macro:" + in.macroID,
		Scope:            in.scope,
		ProjectID:        in.projPtr,
		ItemKind:         "tool_macro",
		Origin:           "auto_macro",
		StorageRef:       "tool_macros:" + in.macroID,
		ContentSHA256:    in.fp,
		Title:            in.name,
		Content:          in.tmpl,
		CueOrPathsJSON:   "[]",
		AnchorTokensJSON: string(anchorBytes),
		Pinned:           false,
		Status:           "active",
		CreatedEpoch:     in.curEpoch,
		CreatedAt:        in.nowUnix,
		UpdatedAt:        in.nowUnix,
	}
	if uerr := store.UpsertKnowledgeItem(ctx, ki); uerr != nil {
		return fmt.Errorf("gate: upsert macro knowledge_item %s: %w", ki.ID, uerr)
	}
	return nil
}

func groupCommandsForMacroMining(entries []db.ToolCommandLogEntry) ([]int64, []*macroCandidateGroup) {
	allIDs := make([]int64, 0, len(entries))
	groups := make(map[string]*macroCandidateGroup)
	var groupList []*macroCandidateGroup

	for _, e := range entries {
		allIDs = append(allIDs, e.ID)
		items, groupKey, ok := parseCommandForMacroMining(e.Runner, e.CommandText)
		if !ok {
			continue
		}
		grp, exists := groups[groupKey]
		if !exists {
			grp = &macroCandidateGroup{
				key:           groupKey,
				runner:        e.Runner,
				firstID:       e.ID,
				distinctTurns: make(map[sessionTurnKey]bool),
			}
			groups[groupKey] = grp
			groupList = append(groupList, grp)
		}
		grp.totalRuns++
		if !e.IsError {
			grp.successRuns = append(grp.successRuns, macroCandidateRun{entry: e, items: items})
			grp.distinctTurns[sessionTurnKey{sessionID: e.SessionID, turnSeq: e.TurnSeq}] = true
		}
	}

	sort.Slice(groupList, func(i, j int) bool {
		if len(groupList[i].successRuns) != len(groupList[j].successRuns) {
			return len(groupList[i].successRuns) > len(groupList[j].successRuns)
		}
		return groupList[i].firstID < groupList[j].firstID
	})
	return allIDs, groupList
}

func parseCommandForMacroMining(runner, rawCmd string) ([]macroLexItem, string, bool) {
	cmd := strings.TrimSpace(rawCmd)
	if len(cmd) < minMacroCommandBytes {
		return nil, "", false
	}
	if procutil.ScrubSecrets(cmd) != cmd {
		return nil, "", false
	}
	if err := knowledge.LintAutoKnowledgeContent(cmd); err != nil {
		return nil, "", false
	}
	if err := knowledge.LintFactEntry(cmd, knowledge.LinterOptions{}); err != nil {
		return nil, "", false
	}

	tokens, err := policy.LexShell(cmd)
	if err != nil || len(tokens) == 0 {
		return nil, "", false
	}

	items := make([]macroLexItem, 0, len(tokens))
	for _, tok := range tokens {
		switch tok.Kind {
		case policy.TokExpansion, policy.TokSubshell:
			return nil, "", false
		case policy.TokOperator:
			if disallowedMacroOperators[tok.Value] {
				return nil, "", false
			}
			items = append(items, macroLexItem{isOp: true, text: tok.Value})
		case policy.TokWord:
			if tok.JoinedPrev && len(items) > 0 && !items[len(items)-1].isOp {
				last := &items[len(items)-1]
				last.text += tok.Value
				last.quoted = last.quoted || tok.Quoted
			} else {
				items = append(items, macroLexItem{text: tok.Value, quoted: tok.Quoted})
			}
		}
	}
	if len(items) == 0 || isTrivialMacroCommand(items) {
		return nil, "", false
	}

	shape := make([]string, 0, len(items))
	segStart := 0
	for segStart <= len(items) {
		segEnd := segStart
		for segEnd < len(items) && !items[segEnd].isOp {
			segEnd++
		}
		seg := items[segStart:segEnd]
		cmdIdx, prefixShape, ok := peelMacroSegmentEnvPrefix(seg)
		if !ok || cmdIdx >= len(seg) {
			return nil, "", false
		}
		shape = append(shape, prefixShape...)
		segWordIdx := 0
		for _, it := range seg[cmdIdx:] {
			if segWordIdx == 0 {
				shape = append(shape, "CMD:"+it.text)
			} else if strings.HasPrefix(it.text, "--") {
				if hasDisallowedMacroFlagPrefix(it.text) {
					return nil, "", false
				}
				if eq := strings.IndexByte(it.text, '='); eq > 2 {
					shape = append(shape, "FLAG:"+it.text[:eq+1]+"<arg>")
				} else {
					shape = append(shape, "FLAG:"+it.text)
				}
			} else if strings.HasPrefix(it.text, "-") && len(it.text) > 1 {
				shape = append(shape, "FLAG:"+it.text)
			} else if segWordIdx == 1 && !it.quoted && isMacroSubcommandWord(it.text) {
				shape = append(shape, "SUB:"+it.text)
			} else {
				shape = append(shape, "<slot>")
			}
			segWordIdx++
		}
		if segEnd >= len(items) {
			break
		}
		shape = append(shape, "OP:"+items[segEnd].text)
		segStart = segEnd + 1
	}
	return items, runner + "\x00" + strings.Join(shape, "\x1f"), true
}

func hasDisallowedMacroFlagPrefix(tok string) bool {
	lowerFlag := strings.ToLower(tok)
	for _, badPref := range disallowedMacroFlagPrefixes {
		if strings.HasPrefix(lowerFlag, badPref) {
			return true
		}
	}
	return false
}

func isMacroEnvAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	name := word[:eq]
	if (name[0] < 'A' || name[0] > 'Z') && (name[0] < 'a' || name[0] > 'z') && name[0] != '_' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func hasMacroEnvSplitStringFlag(cur string) bool {
	if cur == "--split-string" || strings.HasPrefix(cur, "--split-string=") {
		return true
	}
	if strings.HasPrefix(cur, "-") && !strings.HasPrefix(cur, "--") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			switch cur[i] {
			case 'S':
				return true
			case 'u', 'C', 'P', 'a':
				return false
			}
		}
	}
	return false
}

func macroEnvFlagConsumesNext(cur string) bool {
	if strings.HasPrefix(cur, "--") {
		for _, lf := range []string{"--unset", "--chdir", "--altpath", "--argv0", "--env0-from"} {
			if cur == lf {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(cur, "-") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			if strings.IndexByte("uCPa", cur[i]) >= 0 {
				return i == len(cur)-1
			}
		}
	}
	return false
}

// peelMacroSegmentEnvPrefix skips leading KEY=VALUE assignments and env wrapper tokens
// within one operator-delimited segment (matching policy's env-peeling convention),
// returning the index of the real command token and fixed shape tokens for the peeled prefix.
func peelMacroSegmentEnvPrefix(seg []macroLexItem) (int, []string, bool) {
	idx := 0
	var prefixShape []string

	for idx < len(seg) && !seg[idx].isOp && isMacroEnvAssignment(seg[idx].text) {
		prefixShape = append(prefixShape, "ENV:"+seg[idx].text)
		idx++
	}

	for idx < len(seg) && !seg[idx].isOp && filepath.Base(seg[idx].text) == "env" {
		prefixShape = append(prefixShape, "ENVWRAP:"+seg[idx].text)
		idx++
		for idx < len(seg) && !seg[idx].isOp {
			cur := seg[idx].text
			if isMacroEnvAssignment(cur) {
				prefixShape = append(prefixShape, "ENV:"+cur)
				idx++
				continue
			}
			if cur == "--" {
				prefixShape = append(prefixShape, "ENVFLAG:--")
				idx++
				break
			}
			if hasMacroEnvSplitStringFlag(cur) {
				return 0, nil, false
			}
			if strings.HasPrefix(cur, "-") {
				if strings.HasPrefix(cur, "--") && hasDisallowedMacroFlagPrefix(cur) {
					return 0, nil, false
				}
				prefixShape = append(prefixShape, "ENVFLAG:"+cur)
				idx++
				if macroEnvFlagConsumesNext(cur) {
					if idx >= len(seg) || seg[idx].isOp {
						return 0, nil, false
					}
					prefixShape = append(prefixShape, "ENVARG:"+seg[idx].text)
					idx++
				}
				continue
			}
			break
		}
	}

	return idx, prefixShape, true
}

func isTrivialMacroCommand(items []macroLexItem) bool {
	hasOp := false
	wordCount := 0
	for _, it := range items {
		if it.isOp {
			hasOp = true
		} else {
			wordCount++
		}
	}
	if wordCount <= 1 {
		return true
	}
	if hasOp {
		return false
	}
	cmdIdx, _, ok := peelMacroSegmentEnvPrefix(items)
	if !ok || cmdIdx >= len(items) {
		return true
	}
	head := filepath.Base(items[cmdIdx].text)
	if trivialMacroBinaries[head] {
		return true
	}
	if head == "git" && cmdIdx+1 < len(items) && !items[cmdIdx+1].isOp {
		sub := items[cmdIdx+1].text
		if sub == "status" || sub == "diff" {
			return true
		}
	}
	return false
}

func isMacroSubcommandWord(s string) bool {
	if len(s) == 0 || len(s) > 32 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func synthesizeMacroTemplate(runs []macroCandidateRun) (string, []policy.MacroParamSpec, []map[string]string, bool) {
	if len(runs) == 0 || len(runs[0].items) == 0 {
		return "", nil, nil, false
	}
	nItems := len(runs[0].items)
	for _, r := range runs[1:] {
		if len(r.items) != nItems {
			return "", nil, nil, false
		}
	}

	parts := make([]string, 0, nItems)
	params := make([]policy.MacroParamSpec, 0)
	usedNames := make(map[string]int)
	sampleArgs := make([]map[string]string, len(runs))
	for r := range runs {
		sampleArgs[r] = make(map[string]string)
	}

	for i := 0; i < nItems; i++ {
		first := runs[0].items[i]
		if first.isOp {
			parts = append(parts, first.text)
			continue
		}
		allSame := true
		for r := 1; r < len(runs); r++ {
			if runs[r].items[i].isOp || runs[r].items[i].text != first.text {
				allSame = false
				break
			}
		}
		if allSame {
			if strings.Contains(first.text, "{{") || strings.Contains(first.text, "}}") {
				return "", nil, nil, false
			}
			parts = append(parts, formatMacroLiteralToken(first.text))
			continue
		}

		flagPrefix := ""
		vals := make([]string, len(runs))
		if strings.HasPrefix(first.text, "--") {
			if eq := strings.IndexByte(first.text, '='); eq > 2 {
				candPrefix := first.text[:eq+1]
				shared := true
				for r := 0; r < len(runs); r++ {
					if !strings.HasPrefix(runs[r].items[i].text, candPrefix) {
						shared = false
						break
					}
					vals[r] = runs[r].items[i].text[len(candPrefix):]
				}
				if shared {
					flagPrefix = candPrefix
				}
			}
		}
		if flagPrefix == "" {
			for r := 0; r < len(runs); r++ {
				vals[r] = runs[r].items[i].text
			}
		}
		for _, v := range vals {
			if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\r\n") {
				return "", nil, nil, false
			}
		}

		kind, baseName := inferMacroParamKind(vals)
		usedNames[baseName]++
		paramName := baseName
		if usedNames[baseName] > 1 {
			paramName = fmt.Sprintf("%s_%d", baseName, usedNames[baseName])
		}
		params = append(params, policy.MacroParamSpec{
			Name:     paramName,
			Kind:     kind,
			Required: true,
		})
		parts = append(parts, flagPrefix+"{{"+paramName+"}}")
		for r := range runs {
			sampleArgs[r][paramName] = vals[r]
		}
	}

	return strings.Join(parts, " "), params, sampleArgs, true
}

func formatMacroLiteralToken(val string) string {
	if val == "" {
		return "''"
	}
	needsQuote := false
	for i := 0; i < len(val); i++ {
		c := val[i]
		safe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '=' || c == '+' || c == ',' || c == '@'
		if !safe {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return val
	}
	return "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}

func inferMacroParamKind(vals []string) (kind string, baseName string) {
	allInt := true
	allPkgGlob := true
	anyPathLike := false
	allIdentNoSlash := true

	for _, v := range vals {
		if !isMacroIntVal(v) {
			allInt = false
		}
		if !isMacroPkgGlobVal(v) {
			allPkgGlob = false
		}
		if strings.Contains(v, "/") || strings.HasPrefix(v, ".") {
			anyPathLike = true
		}
		if !isMacroIdentNoSlashVal(v) {
			allIdentNoSlash = false
		}
	}
	switch {
	case allInt:
		return "int", "n"
	case allPkgGlob:
		return "pkg_glob", "pkg"
	case anyPathLike:
		return "rel_path", "path"
	case allIdentNoSlash:
		return "ident", "ident"
	default:
		return "rel_path", "path"
	}
}

func isMacroIntVal(s string) bool {
	if len(s) == 0 || len(s) > 9 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isMacroPkgGlobVal(s string) bool {
	if len(s) < 3 || !strings.HasPrefix(s, "./") {
		return false
	}
	for i := 2; i < len(s); i++ {
		c := s[i]
		isAlnum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '.' && c != '_' && c != '/' && c != '-' {
			return false
		}
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func isMacroIdentNoSlashVal(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	c0 := s[0]
	isFirstAlnum := (c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')
	if !isFirstAlnum {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		isAlnum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '_' && c != '.' && c != ':' && c != '-' {
			return false
		}
	}
	return !strings.Contains(s, "..")
}

func dryRunValidateMacroCandidate(
	broker *policy.Broker,
	sctx policy.SessionContext,
	tmpl string,
	params []policy.MacroParamSpec,
	sampleArgs []map[string]string,
) (readOnly bool, ok bool) {
	if err := policy.ValidateMacroTemplateStep(tmpl, params); err != nil {
		return false, false
	}
	for _, tryReadOnly := range []bool{true, false} {
		allPassed := true
		for _, args := range sampleArgs {
			if _, err := policy.RenderAndValidateMacroStep(broker, sctx, tmpl, params, args, tryReadOnly); err != nil {
				allPassed = false
				break
			}
		}
		if allPassed {
			return tryReadOnly, true
		}
	}
	return false, false
}

func buildSynthesizedMacroName(items []macroLexItem, fp string, existing map[string]bool) string {
	var baseParts []string
	cmdIdx := 0
	if peeled, _, ok := peelMacroSegmentEnvPrefix(items); ok && peeled < len(items) {
		cmdIdx = peeled
	}
	if cmdIdx < len(items) && !items[cmdIdx].isOp {
		if head := slugifyIdentifier(filepath.Base(items[cmdIdx].text), 16); head != "" {
			baseParts = append(baseParts, head)
		}
	}
	if cmdIdx+1 < len(items) && !items[cmdIdx+1].isOp && !strings.HasPrefix(items[cmdIdx+1].text, "-") && isMacroSubcommandWord(items[cmdIdx+1].text) {
		if sub := slugifyIdentifier(items[cmdIdx+1].text, 16); sub != "" {
			baseParts = append(baseParts, sub)
		}
	}
	prefix := strings.Join(baseParts, "-")
	if prefix == "" {
		prefix = "macro"
	}
	cand := fmt.Sprintf("%s-%s", prefix, fp[:6])
	if !existing[cand] {
		return cand
	}
	return fmt.Sprintf("%s-%s", prefix, fp[:10])
}

// ActivityEpochInput supplies turn-level execution evidence for advancing activity epochs
// and attributing knowledge_items opportunities, hits, helpfulness, and harmfulness.
type ActivityEpochInput struct {
	ProjectID         string
	TouchedPaths      []string
	EditedPaths       []string
	ExecutedCommands  []string
	AssistantText     string
	Succeeded         bool
	ThreeStrikeOrRoll bool
	InjectedItemIDs   []string
	NowUnix           int64
}

// ActivityEpochResult summarizes epoch advancement and knowledge_items usage updates.
type ActivityEpochResult struct {
	GlobalEpoch    int64    `json:"global_epoch"`
	ProjectEpoch   int64    `json:"project_epoch,omitempty"`
	ItemsEvaluated int      `json:"items_evaluated"`
	Opportunities  int      `json:"opportunities"`
	Hits           int      `json:"hits"`
	Helpful        int      `json:"helpful"`
	Harmful        int      `json:"harmful"`
	MatchedItemIDs []string `json:"matched_item_ids,omitempty"`
}

// AdvanceActivityEpochAndUsage advances global (and project, when set) activity epochs by +1
// and updates active knowledge_items usage counters with exact-glob opportunity tracking.
func AdvanceActivityEpochAndUsage(ctx context.Context, store *db.Store, in ActivityEpochInput) (ActivityEpochResult, error) {
	if store == nil {
		return ActivityEpochResult{}, errors.New("gate: nil db store")
	}

	globalEpoch, err := store.AdvanceActivityEpoch(ctx, "global", 1, in.NowUnix)
	if err != nil {
		return ActivityEpochResult{}, fmt.Errorf("gate: advance global activity epoch: %w", err)
	}
	res := ActivityEpochResult{GlobalEpoch: globalEpoch}

	type evalScope struct {
		scope string
		epoch int64
	}
	scopes := []evalScope{{scope: "global", epoch: globalEpoch}}

	if pid := strings.TrimSpace(in.ProjectID); pid != "" {
		projScope := "project:" + pid
		projEpoch, perr := store.AdvanceActivityEpoch(ctx, projScope, 1, in.NowUnix)
		if perr != nil {
			return res, fmt.Errorf("gate: advance project activity epoch (%s): %w", projScope, perr)
		}
		res.ProjectEpoch = projEpoch
		scopes = append(scopes, evalScope{scope: projScope, epoch: projEpoch})
	}

	editedPaths := normalizeRelativePaths(in.EditedPaths)
	touchedPaths := normalizeRelativePaths(append(append([]string(nil), in.TouchedPaths...), editedPaths...))
	injectedSet := make(map[string]bool, len(in.InjectedItemIDs))
	for _, id := range in.InjectedItemIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			injectedSet[trimmed] = true
		}
	}

	textAndCmdCorpus := strings.ToLower(in.AssistantText + "\n" + strings.Join(in.ExecutedCommands, "\n"))
	fullCorpus := strings.ToLower(strings.Join(touchedPaths, "\n") + "\n" + textAndCmdCorpus)

	for _, sc := range scopes {
		items, lerr := store.ListKnowledgeItems(ctx, sc.scope, "active", 1000)
		if lerr != nil {
			return res, fmt.Errorf("gate: list active knowledge_items (%s): %w", sc.scope, lerr)
		}
		for _, item := range items {
			res.ItemsEvaluated++
			injected := injectedSet[item.ID]
			anchors := parseJSONStringSlice(item.AnchorTokensJSON)

			switch item.ItemKind {
			case "path_gated_rule", "path_gated_fact":
				globs := parseJSONStringSlice(item.CueOrPathsJSON)
				matchedTouched, merr := matchesAnyGlobstar(globs, touchedPaths)
				if merr != nil {
					return res, merr
				}
				if !matchedTouched {
					if injected {
						if uerr := store.RecordKnowledgeItemUsage(ctx, item.ID, sc.epoch, true, false, false, false, false, in.NowUnix); uerr != nil {
							return res, fmt.Errorf("gate: record injected usage %s: %w", item.ID, uerr)
						}
					}
					continue
				}
				matchedEdited, eerr := matchesAnyGlobstar(globs, editedPaths)
				if eerr != nil {
					return res, eerr
				}
				anchorHit := anyAnchorInCorpus(anchors, textAndCmdCorpus)
				hit := false
				helpful := false
				harmful := false
				if in.ThreeStrikeOrRoll {
					harmful = true
				} else if (matchedEdited && in.Succeeded) || anchorHit {
					hit = true
					helpful = true
				}
				if uerr := store.RecordKnowledgeItemUsage(ctx, item.ID, sc.epoch, injected, true, hit, helpful, harmful, in.NowUnix); uerr != nil {
					return res, fmt.Errorf("gate: record tier2 usage %s: %w", item.ID, uerr)
				}
				res.Opportunities++
				res.MatchedItemIDs = append(res.MatchedItemIDs, item.ID)
				if hit {
					res.Hits++
				}
				if helpful {
					res.Helpful++
				}
				if harmful {
					res.Harmful++
				}

			case "always_on_fact":
				anchorHit := anyAnchorInCorpus(anchors, fullCorpus)
				hit := anchorHit
				helpful := anchorHit
				if uerr := store.RecordKnowledgeItemUsage(ctx, item.ID, sc.epoch, injected, true, hit, helpful, false, in.NowUnix); uerr != nil {
					return res, fmt.Errorf("gate: record tier3 usage %s: %w", item.ID, uerr)
				}
				res.Opportunities++
				if hit {
					res.Hits++
					res.MatchedItemIDs = append(res.MatchedItemIDs, item.ID)
				}
				if helpful {
					res.Helpful++
				}

			default:
				if injected {
					if uerr := store.RecordKnowledgeItemUsage(ctx, item.ID, sc.epoch, true, false, false, false, false, in.NowUnix); uerr != nil {
						return res, fmt.Errorf("gate: record injected usage %s: %w", item.ID, uerr)
					}
				}
			}
		}
	}
	return res, nil
}

func normalizeRelativePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(filepath.ToSlash(raw))
		p = strings.TrimPrefix(p, "./")
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func matchesAnyGlobstar(globs []string, paths []string) (bool, error) {
	if len(globs) == 0 || len(paths) == 0 {
		return false, nil
	}
	for _, pat := range globs {
		trimmedPat := strings.TrimSpace(pat)
		if trimmedPat == "" {
			continue
		}
		for _, cand := range paths {
			ok, err := glob.MatchGlobstar(trimmedPat, cand)
			if err != nil {
				return false, fmt.Errorf("gate: invalid knowledge item glob %q: %w", trimmedPat, err)
			}
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func anyAnchorInCorpus(anchors []string, lowerCorpus string) bool {
	if len(anchors) == 0 || lowerCorpus == "" {
		return false
	}
	for _, raw := range anchors {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if len(tok) < 2 {
			continue
		}
		if strings.Contains(lowerCorpus, tok) {
			return true
		}
	}
	return false
}

// ConsolidationProgress reports live phase transitions and cumulative adjudication counts
// during RunSleepTimeConsolidation.
type ConsolidationProgress struct {
	Phase           string `json:"phase"` // "orient" | "gather" | "adjudicate" | "prune"
	Batch           int    `json:"batch,omitempty"`
	MaxBatches      int    `json:"max_batches,omitempty"`
	Inspected       int    `json:"inspected,omitempty"`
	Applied         int    `json:"applied,omitempty"`
	Rejected        int    `json:"rejected,omitempty"`
	DeferredHuman   int    `json:"deferred_human,omitempty"`
	DeferredDirty   int    `json:"deferred_dirty,omitempty"`
	OmittedByCritic int    `json:"omitted_by_critic,omitempty"`
}

// ConsolidationDeps supplies stores, directories, policy broker, and adjudicator dependencies
// for the 4-phase sleep-time consolidation pipeline.
type ConsolidationDeps struct {
	Store             *db.Store
	Policy            *policy.Broker
	Adjudicator       *ProposalAdjudicator
	KnowledgeDir      string
	ConfigDir         string
	LinterOptions     knowledge.LinterOptions
	LearningConfig    config.LearningConfig
	Clock             config.Clock
	ProjectRootLookup func(ctx context.Context, projectID string) (string, error)
	OnProgress        func(ConsolidationProgress)
}

// ConsolidationRequest configures one RunSleepTimeConsolidation run.
type ConsolidationRequest struct {
	ProjectID            string
	RepoRoot             string
	SinceUnix            int64
	MaxProposals         int
	MaxAdjudicateBatches int
	DryRun               bool
}

const (
	maxConsolidationAdjudicateBatches    = 5
	maxConsolidationAdjudicateBatchesCap = 20
)

func resolveMaxConsolidationAdjudicateBatches(requested int) int {
	if requested <= 0 {
		return maxConsolidationAdjudicateBatches
	}
	if requested > maxConsolidationAdjudicateBatchesCap {
		return maxConsolidationAdjudicateBatchesCap
	}
	return requested
}

// ConsolidationReport summarizes all 4 phases of RunSleepTimeConsolidation.
type ConsolidationReport struct {
	DryRun                  bool               `json:"dry_run"`
	Scope                   string             `json:"scope"`
	GlobalEpoch             int64              `json:"global_epoch"`
	ProjectEpoch            int64              `json:"project_epoch,omitempty"`
	SyncedDiskItems         int                `json:"synced_disk_items,omitempty"`
	InitialPendingProposals int                `json:"initial_pending_proposals"`
	InitialActiveItems      int                `json:"initial_active_items"`
	InitialActiveMacros     int                `json:"initial_active_macros"`
	ReflectSummary          ReflectSummary     `json:"reflect_summary"`
	MacrosMined             int                `json:"macros_mined"`
	Adjudication            AdjudicationReport `json:"adjudication"`
	ArchivedItemIDs         []string           `json:"archived_item_ids,omitempty"`
	DeadPathArchivedItemIDs []string           `json:"dead_path_archived_item_ids,omitempty"`
	SkippedDirtyArchivalIDs []string           `json:"skipped_dirty_archival_ids,omitempty"`
	ArchivedMacroIDs        []string           `json:"archived_macro_ids,omitempty"`
	PurgedTombstones        int64              `json:"purged_tombstones"`
}

type consolidationScopeTarget struct {
	scope      string
	projectID  string
	repoRoot   string
	curEpoch   int64
	idleEpochs int
}

// RunSleepTimeConsolidation executes the 4-phase sleep-time learning consolidation pipeline:
//   - Phase 1 (Orient): backfill pre-existing on-disk knowledge into knowledge_items (when !DryRun),
//     then load current epochs and initial pending/active counts.
//   - Phase 2 (Gather Signal): run ReflectFromHistory and MineToolMacros.
//   - Phase 3 (Consolidate): drain pending proposals via ProposalAdjudicator in bounded batches
//     when AutoAdjudicate is enabled and !DryRun.
//   - Phase 4 (Prune & Index): archive stale/dead-path-grounding/harmful unpinned auto items
//     and stale unpinned auto tool_macros, then purge expired archived tombstones after 2*idleEpochs.
//
// When req.DryRun is true, ZERO disk, git, DB, or ACP mutations are performed.
func RunSleepTimeConsolidation(
	ctx context.Context,
	deps ConsolidationDeps,
	req ConsolidationRequest,
) (ConsolidationReport, error) {
	if deps.Store == nil {
		return ConsolidationReport{}, errors.New("gate: nil db store")
	}
	clk := deps.Clock
	if clk == nil {
		clk = config.RealClock{}
	}
	nowUnix := clk.Now().Unix()
	lcfg := normalizeLearningConfig(deps.LearningConfig)
	emitProgress := func(p ConsolidationProgress) {
		if deps.OnProgress != nil {
			deps.OnProgress(p)
		}
	}

	projectID := strings.TrimSpace(req.ProjectID)
	scope := "global"
	if projectID != "" {
		scope = "project:" + projectID
	}

	// Phase 1: Orient.
	emitProgress(ConsolidationProgress{Phase: "orient"})
	repoRoot := strings.TrimSpace(req.RepoRoot)
	if repoRoot == "" && projectID != "" {
		var rerr error
		repoRoot, rerr = resolveProjectRoot(ctx, ApplyProposalDeps{
			Store:             deps.Store,
			ProjectRootLookup: deps.ProjectRootLookup,
		}, projectID)
		if rerr != nil {
			return ConsolidationReport{}, rerr
		}
	}
	var syncedDiskItems int
	if !req.DryRun {
		var serr error
		syncedDiskItems, serr = syncDiskKnowledgeToLedger(ctx, deps, projectID, repoRoot)
		if serr != nil {
			return ConsolidationReport{}, fmt.Errorf("gate: sync disk knowledge to ledger: %w", serr)
		}
	}
	globalEpoch, err := deps.Store.GetActivityEpoch(ctx, "global")
	if err != nil {
		return ConsolidationReport{}, fmt.Errorf("gate: orient global epoch: %w", err)
	}
	var projectEpoch int64
	if projectID != "" {
		projectEpoch, err = deps.Store.GetActivityEpoch(ctx, scope)
		if err != nil {
			return ConsolidationReport{}, fmt.Errorf("gate: orient project epoch (%s): %w", scope, err)
		}
	}

	pendingProps, err := deps.Store.ListUnadjudicatedProposals(ctx, projectID, 200, nowUnix)
	if err != nil {
		return ConsolidationReport{}, fmt.Errorf("gate: orient unadjudicated proposals: %w", err)
	}
	initItems, err := deps.Store.ListKnowledgeItems(ctx, scope, "active", 1000)
	if err != nil {
		return ConsolidationReport{}, fmt.Errorf("gate: orient active items (%s): %w", scope, err)
	}
	initMacros, err := deps.Store.ListToolMacros(ctx, scope, "active")
	if err != nil {
		return ConsolidationReport{}, fmt.Errorf("gate: orient active macros (%s): %w", scope, err)
	}

	report := ConsolidationReport{
		DryRun:                  req.DryRun,
		Scope:                   scope,
		GlobalEpoch:             globalEpoch,
		ProjectEpoch:            projectEpoch,
		SyncedDiskItems:         syncedDiskItems,
		InitialPendingProposals: len(pendingProps),
		InitialActiveItems:      len(initItems),
		InitialActiveMacros:     len(initMacros),
		ReflectSummary:          ReflectSummary{KeepBase: true},
	}

	// Phase 2: Gather Signal (ReflectFromHistory + MineToolMacros).
	emitProgress(ConsolidationProgress{Phase: "gather"})
	reflectOpts := ReflectOptions{
		ProjectID:     projectID,
		SinceUnix:     req.SinceUnix,
		MaxProposals:  req.MaxProposals,
		KnowledgeDir:  deps.KnowledgeDir,
		LinterOptions: deps.LinterOptions,
		Clock:         clk,
	}
	if req.DryRun {
		_, counts, herr := harvestReflectionCandidates(ctx, deps.Store, reflectOpts)
		if herr != nil {
			return report, herr
		}
		report.ReflectSummary = ReflectSummary{
			KeepBase:           true,
			ScannedCheckpoints: counts.scannedCheckpoints,
			ScannedFlowNodes:   counts.scannedFlowNodes,
			ReviewFindingsSeen: counts.reviewFindingsSeen,
			GateRecoveriesSeen: counts.gateRecoveriesSeen,
			ToolFailuresSeen:   counts.toolFailuresSeen,
			HumanUnlocksSeen:   counts.humanUnlocksSeen,
			VisualFailuresSeen: counts.visualFailuresSeen,
			HandoffErrorsSeen:  counts.handoffErrorsSeen,
			FlowRepairsSeen:    counts.flowRepairsSeen,
			RollbacksSeen:      counts.rollbacksSeen,
		}
	} else {
		rsum, rerr := ReflectFromHistory(ctx, deps.Store, reflectOpts)
		if rerr != nil {
			return report, rerr
		}
		report.ReflectSummary = rsum

		if lcfg.AutoMacroSynthesis && deps.Policy != nil {
			if projectID != "" {
				mined, merr := MineToolMacros(ctx, deps.Store, deps.Policy, projectID, repoRoot, projectEpoch, lcfg, nowUnix)
				if merr != nil {
					return report, merr
				}
				report.MacrosMined += mined
			} else {
				targets, terr := buildConsolidationScopes(ctx, deps, "", "", globalEpoch, 0, lcfg)
				if terr != nil {
					return report, terr
				}
				for _, tgt := range targets {
					if tgt.projectID == "" {
						continue
					}
					mined, merr := MineToolMacros(ctx, deps.Store, deps.Policy, tgt.projectID, tgt.repoRoot, tgt.curEpoch, lcfg, nowUnix)
					if merr != nil {
						return report, merr
					}
					report.MacrosMined += mined
				}
			}
		}
	}

	// Phase 3: Consolidate (ProposalAdjudicator when AutoAdjudicate enabled && !DryRun).
	// Drain pre-existing pending backlogs in bounded batches, stopping immediately if a batch
	// makes zero progress or returns fewer proposals than the batch size.
	if lcfg.AutoAdjudicate && !req.DryRun && deps.Adjudicator != nil {
		batchLimit := deps.Adjudicator.MaxAdjudicateBatch
		if batchLimit <= 0 {
			batchLimit = DefaultMaxAdjudicateBatch
		}
		maxBatches := resolveMaxConsolidationAdjudicateBatches(req.MaxAdjudicateBatches)
		for batchIdx := 0; batchIdx < maxBatches; batchIdx++ {
			emitProgress(ConsolidationProgress{
				Phase:           "adjudicate",
				Batch:           batchIdx + 1,
				MaxBatches:      maxBatches,
				Inspected:       report.Adjudication.Inspected,
				Applied:         report.Adjudication.Applied,
				Rejected:        report.Adjudication.Rejected,
				DeferredHuman:   report.Adjudication.DeferredHuman,
				DeferredDirty:   report.Adjudication.DeferredDirty,
				OmittedByCritic: report.Adjudication.OmittedByCritic,
			})
			adjRep, aerr := deps.Adjudicator.Adjudicate(ctx, projectID)
			if aerr != nil {
				return report, aerr
			}
			if adjRep.SessionID != "" {
				report.Adjudication.SessionID = adjRep.SessionID
			}
			report.Adjudication.Inspected += adjRep.Inspected
			report.Adjudication.Applied += adjRep.Applied
			report.Adjudication.Revived += adjRep.Revived
			report.Adjudication.Superseded += adjRep.Superseded
			report.Adjudication.Rejected += adjRep.Rejected
			report.Adjudication.DeferredHuman += adjRep.DeferredHuman
			report.Adjudication.DeferredDirty += adjRep.DeferredDirty
			report.Adjudication.OmittedByCritic += adjRep.OmittedByCritic
			report.Adjudication.AppliedProposalIDs = append(report.Adjudication.AppliedProposalIDs, adjRep.AppliedProposalIDs...)
			emitProgress(ConsolidationProgress{
				Phase:           "adjudicate",
				Batch:           batchIdx + 1,
				MaxBatches:      maxBatches,
				Inspected:       report.Adjudication.Inspected,
				Applied:         report.Adjudication.Applied,
				Rejected:        report.Adjudication.Rejected,
				DeferredHuman:   report.Adjudication.DeferredHuman,
				DeferredDirty:   report.Adjudication.DeferredDirty,
				OmittedByCritic: report.Adjudication.OmittedByCritic,
			})
			if adjRep.Inspected > 0 {
				log.Printf(
					"gate: consolidation adjudicate batch %d/%d inspected=%d applied=%d rejected=%d deferred_human=%d deferred_dirty=%d omitted=%d",
					batchIdx+1, maxBatches, adjRep.Inspected, adjRep.Applied, adjRep.Rejected, adjRep.DeferredHuman, adjRep.DeferredDirty, adjRep.OmittedByCritic,
				)
			}

			progress := adjRep.Applied + adjRep.Revived + adjRep.Superseded + adjRep.Rejected + adjRep.DeferredHuman + adjRep.DeferredDirty
			if adjRep.Inspected == 0 || adjRep.Inspected < batchLimit || progress == 0 || adjRep.OmittedByCritic >= adjRep.Inspected {
				break
			}
		}
	}

	// Phase 4: Prune & Index.
	emitProgress(ConsolidationProgress{
		Phase:           "prune",
		Inspected:       report.Adjudication.Inspected,
		Applied:         report.Adjudication.Applied,
		Rejected:        report.Adjudication.Rejected,
		DeferredHuman:   report.Adjudication.DeferredHuman,
		DeferredDirty:   report.Adjudication.DeferredDirty,
		OmittedByCritic: report.Adjudication.OmittedByCritic,
	})
	targets, err := buildConsolidationScopes(ctx, deps, projectID, repoRoot, globalEpoch, projectEpoch, lcfg)
	if err != nil {
		return report, err
	}
	for _, tgt := range targets {
		if err := pruneConsolidationScope(ctx, deps, tgt, req.DryRun, nowUnix, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func normalizeLearningConfig(in config.LearningConfig) config.LearningConfig {
	def := config.DefaultLearningConfig()
	out := in
	if out.AutoApproveMinScore <= 0 {
		out.AutoApproveMinScore = def.AutoApproveMinScore
	}
	if out.PruneIdleEpochs <= 0 {
		out.PruneIdleEpochs = def.PruneIdleEpochs
	}
	if out.GlobalPruneIdleEpochs <= 0 {
		out.GlobalPruneIdleEpochs = def.GlobalPruneIdleEpochs
	}
	if out.MacroMinOccurrences <= 0 {
		out.MacroMinOccurrences = def.MacroMinOccurrences
	}
	if out.MaxActiveMacrosPerProject <= 0 {
		out.MaxActiveMacrosPerProject = def.MaxActiveMacrosPerProject
	}
	return out
}

type registeredProjectInfo struct {
	id       string
	rootPath string
}

func listRegisteredProjects(ctx context.Context, store *db.Store) ([]registeredProjectInfo, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT id, root_path FROM projects ORDER BY id ASC;`)
	if err != nil {
		return nil, fmt.Errorf("gate: query registered projects: %w", err)
	}
	var out []registeredProjectInfo
	for rows.Next() {
		var p registeredProjectInfo
		if serr := rows.Scan(&p.id, &p.rootPath); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("gate: scan registered project: %w", serr), cerr)
		}
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("gate: iterate registered projects: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("gate: close registered project rows: %w", cerr)
	}
	return out, nil
}

func buildConsolidationScopes(
	ctx context.Context,
	deps ConsolidationDeps,
	projectID, repoRoot string,
	globalEpoch, projectEpoch int64,
	lcfg config.LearningConfig,
) ([]consolidationScopeTarget, error) {
	if projectID != "" {
		return []consolidationScopeTarget{{
			scope:      "project:" + projectID,
			projectID:  projectID,
			repoRoot:   repoRoot,
			curEpoch:   projectEpoch,
			idleEpochs: lcfg.PruneIdleEpochs,
		}}, nil
	}

	targets := []consolidationScopeTarget{{
		scope:      "global",
		curEpoch:   globalEpoch,
		idleEpochs: lcfg.GlobalPruneIdleEpochs,
	}}
	projs, err := listRegisteredProjects(ctx, deps.Store)
	if err != nil {
		return nil, err
	}
	applyDeps := ApplyProposalDeps{
		Store:             deps.Store,
		ProjectRootLookup: deps.ProjectRootLookup,
	}
	for _, p := range projs {
		sc := "project:" + p.id
		ep, eerr := deps.Store.GetActivityEpoch(ctx, sc)
		if eerr != nil {
			return nil, fmt.Errorf("gate: get project epoch (%s): %w", sc, eerr)
		}
		root := strings.TrimSpace(p.rootPath)
		if deps.ProjectRootLookup != nil {
			if resolved, rerr := resolveProjectRoot(ctx, applyDeps, p.id); rerr != nil {
				return nil, rerr
			} else if resolved != "" {
				root = resolved
			}
		}
		targets = append(targets, consolidationScopeTarget{
			scope:      sc,
			projectID:  p.id,
			repoRoot:   root,
			curEpoch:   ep,
			idleEpochs: lcfg.PruneIdleEpochs,
		})
	}
	return targets, nil
}

func pruneConsolidationScope(
	ctx context.Context,
	deps ConsolidationDeps,
	tgt consolidationScopeTarget,
	dryRun bool,
	nowUnix int64,
	report *ConsolidationReport,
) error {
	// Purge previously archived tombstones BEFORE archiving newly stale/dead-path items so
	// freshly archived items retain a revival tombstone window and DryRun matches live counts.
	hardGCEpochs := 2 * tgt.idleEpochs
	if hardGCEpochs > 0 {
		if dryRun {
			cnt, cerr := countExpiredArchivedKnowledgeItems(ctx, deps.Store, tgt.scope, tgt.curEpoch, hardGCEpochs)
			if cerr != nil {
				return cerr
			}
			report.PurgedTombstones += cnt
		} else {
			deleted, perr := deps.Store.PurgeExpiredArchivedKnowledgeItems(ctx, tgt.scope, tgt.curEpoch, hardGCEpochs)
			if perr != nil {
				return fmt.Errorf("gate: purge expired archived knowledge_items (%s): %w", tgt.scope, perr)
			}
			report.PurgedTombstones += deleted
		}
	}

	type archiveCandidate struct {
		item       db.KnowledgeItem
		reason     string
		isDeadPath bool
	}

	staleItems, err := deps.Store.ListStaleKnowledgeItems(ctx, tgt.scope, tgt.curEpoch, tgt.idleEpochs)
	if err != nil {
		return fmt.Errorf("gate: list stale knowledge_items (%s): %w", tgt.scope, err)
	}
	candByID := make(map[string]archiveCandidate, len(staleItems))
	var candOrder []string
	for _, item := range staleItems {
		reason := "stale_idle_epochs"
		if item.HarmfulCount >= 3 && item.HarmfulCount > item.HelpfulCount {
			reason = "net_harmful"
		}
		candByID[item.ID] = archiveCandidate{item: item, reason: reason}
		candOrder = append(candOrder, item.ID)
	}

	if tgt.repoRoot != "" {
		activeItems, aerr := deps.Store.ListKnowledgeItems(ctx, tgt.scope, "active", 1000)
		if aerr != nil {
			return fmt.Errorf("gate: list active knowledge_items for grounding (%s): %w", tgt.scope, aerr)
		}
		for _, item := range activeItems {
			if item.Pinned || (item.Origin != "auto_adjudicated" && item.Origin != "auto_macro") {
				continue
			}
			globs := parseJSONStringSlice(item.CueOrPathsJSON)
			if len(globs) == 0 {
				continue
			}
			if !knowledge.CheckFactPathGrounding(tgt.repoRoot, globs) {
				if _, exists := candByID[item.ID]; !exists {
					candOrder = append(candOrder, item.ID)
				}
				candByID[item.ID] = archiveCandidate{
					item:       item,
					reason:     "dead_path_grounding",
					isDeadPath: true,
				}
			}
		}
	}

	archivedMacroSet := make(map[string]bool)
	for _, id := range candOrder {
		cand := candByID[id]
		if dryRun {
			report.ArchivedItemIDs = append(report.ArchivedItemIDs, cand.item.ID)
			if cand.isDeadPath {
				report.DeadPathArchivedItemIDs = append(report.DeadPathArchivedItemIDs, cand.item.ID)
			}
			continue
		}
		skippedDirty, remErr := removeAutoKnowledgeArtifact(
			ctx, deps.Store, deps.KnowledgeDir, deps.ConfigDir, deps.LinterOptions,
			tgt.repoRoot, cand.item, cand.reason, tgt.curEpoch, nowUnix,
		)
		if remErr != nil {
			return remErr
		}
		if skippedDirty {
			report.SkippedDirtyArchivalIDs = append(report.SkippedDirtyArchivalIDs, cand.item.ID)
			continue
		}
		if aerr := deps.Store.ArchiveKnowledgeItem(ctx, cand.item.ID, cand.reason, nowUnix); aerr != nil {
			return fmt.Errorf("gate: archive knowledge_item %s: %w", cand.item.ID, aerr)
		}
		report.ArchivedItemIDs = append(report.ArchivedItemIDs, cand.item.ID)
		if cand.isDeadPath {
			report.DeadPathArchivedItemIDs = append(report.DeadPathArchivedItemIDs, cand.item.ID)
		}
		if cand.item.ItemKind == "tool_macro" {
			if mid, ok := strings.CutPrefix(cand.item.ID, "macro:"); ok && mid != "" {
				archivedMacroSet[mid] = true
				report.ArchivedMacroIDs = append(report.ArchivedMacroIDs, mid)
			}
		}
	}

	activeMacros, err := deps.Store.ListToolMacros(ctx, tgt.scope, "active")
	if err != nil {
		return fmt.Errorf("gate: list active tool_macros for prune (%s): %w", tgt.scope, err)
	}
	for _, m := range activeMacros {
		if m.Pinned || archivedMacroSet[m.ID] {
			continue
		}
		isAutoMacro := true
		if ki, kerr := deps.Store.GetKnowledgeItem(ctx, "macro:"+m.ID); kerr == nil {
			if ki.Pinned || (ki.Origin != "auto_macro" && ki.Origin != "auto_adjudicated") {
				isAutoMacro = false
			}
		} else if !errors.Is(kerr, db.ErrKnowledgeItemNotFound) {
			return fmt.Errorf("gate: lookup macro knowledge_item %s: %w", m.ID, kerr)
		}
		if !isAutoMacro {
			continue
		}
		lastActive := m.CreatedEpoch
		if m.LastUsedEpoch > lastActive {
			lastActive = m.LastUsedEpoch
		}
		isStale := tgt.idleEpochs > 0 && (tgt.curEpoch-lastActive) >= int64(tgt.idleEpochs)
		isHarmful := m.FailCount >= 3 && m.FailCount > m.SuccessCount
		if !isStale && !isHarmful {
			continue
		}
		if dryRun {
			report.ArchivedMacroIDs = append(report.ArchivedMacroIDs, m.ID)
			continue
		}
		reason := "stale_idle_epochs"
		if isHarmful {
			reason = "net_harmful"
		}
		if serr := deps.Store.SetToolMacroStatus(ctx, m.ID, "archived", tgt.curEpoch, nowUnix); serr != nil {
			return fmt.Errorf("gate: archive stale tool_macro %s: %w", m.ID, serr)
		}
		if aerr := deps.Store.ArchiveKnowledgeItem(ctx, "macro:"+m.ID, reason, nowUnix); aerr != nil && !errors.Is(aerr, db.ErrKnowledgeItemNotFound) {
			return fmt.Errorf("gate: archive companion knowledge_item for macro %s: %w", m.ID, aerr)
		}
		report.ArchivedMacroIDs = append(report.ArchivedMacroIDs, m.ID)
	}
	return nil
}

func countExpiredArchivedKnowledgeItems(ctx context.Context, store *db.Store, scope string, curEpoch int64, hardGCEpochs int) (int64, error) {
	var count int64
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM knowledge_items
		WHERE scope = ?
		  AND status = 'archived'
		  AND pinned = 0
		  AND (? - MAX(created_epoch, last_injected_epoch, last_hit_epoch)) >= ?;`,
		scope, curEpoch, hardGCEpochs,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("gate: count expired archived knowledge_items (%s): %w", scope, err)
	}
	return count, nil
}

var diskFactCommentRE = regexp.MustCompile(`<!--\s*ace-fact:[^>]*-->[ \t]*`)

type ledgerSyncState struct {
	store             *db.Store
	nowUnix           int64
	existingByScope   map[string]map[string]bool
	epochByScope      map[string]int64
	registeredProjSet map[string]bool
}

func (s *ledgerSyncState) hasContentSHA(ctx context.Context, scope, contentSHA string) (bool, error) {
	shas, loaded := s.existingByScope[scope]
	if !loaded {
		shas = make(map[string]bool)
		rows, err := s.store.Reader().QueryContext(ctx,
			`SELECT content_sha256 FROM knowledge_items WHERE scope = ?;`, scope,
		)
		if err != nil {
			return false, fmt.Errorf("gate: query knowledge_items sha (%s): %w", scope, err)
		}
		for rows.Next() {
			var h string
			if serr := rows.Scan(&h); serr != nil {
				cerr := rows.Close()
				return false, errors.Join(fmt.Errorf("gate: scan knowledge_items sha: %w", serr), cerr)
			}
			if h != "" {
				shas[h] = true
			}
		}
		if rerr := rows.Err(); rerr != nil {
			cerr := rows.Close()
			return false, errors.Join(fmt.Errorf("gate: iterate knowledge_items sha: %w", rerr), cerr)
		}
		if cerr := rows.Close(); cerr != nil {
			return false, fmt.Errorf("gate: close knowledge_items sha rows: %w", cerr)
		}
		s.existingByScope[scope] = shas
	}
	return shas[contentSHA], nil
}

func (s *ledgerSyncState) scopeEpoch(ctx context.Context, scope string) (int64, error) {
	if ep, ok := s.epochByScope[scope]; ok {
		return ep, nil
	}
	ep, err := s.store.GetActivityEpoch(ctx, scope)
	if err != nil {
		return 0, fmt.Errorf("gate: get activity epoch (%s): %w", scope, err)
	}
	s.epochByScope[scope] = ep
	return ep, nil
}

func (s *ledgerSyncState) upsertIfMissing(ctx context.Context, item db.KnowledgeItem, allowActiveRefresh bool) (bool, error) {
	if existing, err := s.store.GetKnowledgeItem(ctx, item.ID); err == nil {
		originFlippedConfig := (existing.Origin == "config") != (item.Origin == "config")
		if allowActiveRefresh && existing.Status == "active" && (existing.ContentSHA256 != item.ContentSHA256 || originFlippedConfig) {
			item.Status = "active"
			if item.Origin == "config" {
				item.Pinned = true
			} else if !originFlippedConfig {
				item.Pinned = existing.Pinned
				item.Origin = existing.Origin
			}
			item.SourceProposalID = existing.SourceProposalID
			item.CreatedEpoch = existing.CreatedEpoch
			item.CreatedAt = existing.CreatedAt
			item.UpdatedAt = s.nowUnix
			if uerr := s.store.UpsertKnowledgeItem(ctx, item); uerr != nil {
				return false, fmt.Errorf("gate: refresh knowledge_item %s: %w", item.ID, uerr)
			}
			if shas, ok := s.existingByScope[item.Scope]; ok {
				shas[item.ContentSHA256] = true
			}
			return true, nil
		}
		return false, nil
	} else if !errors.Is(err, db.ErrKnowledgeItemNotFound) {
		return false, fmt.Errorf("gate: check knowledge_item %s: %w", item.ID, err)
	}
	hasSHA, err := s.hasContentSHA(ctx, item.Scope, item.ContentSHA256)
	if err != nil {
		return false, err
	}
	if hasSHA {
		return false, nil
	}
	ep, err := s.scopeEpoch(ctx, item.Scope)
	if err != nil {
		return false, err
	}
	item.Status = "active"
	item.CreatedEpoch = ep
	item.CreatedAt = s.nowUnix
	item.UpdatedAt = s.nowUnix
	if err := s.store.UpsertKnowledgeItem(ctx, item); err != nil {
		return false, fmt.Errorf("gate: backfill knowledge_item %s: %w", item.ID, err)
	}
	s.existingByScope[item.Scope][item.ContentSHA256] = true
	return true, nil
}

// SyncDiskKnowledgeToLedger idempotently backfills pre-existing on-disk knowledge
// (global facts.md, rules/*.md, skills/*/SKILL.md, and registered projects' .ace/facts.md)
// into knowledge_items without clobbering existing active counters or archived tombstones.
func SyncDiskKnowledgeToLedger(ctx context.Context, deps ConsolidationDeps) (int, error) {
	return syncDiskKnowledgeToLedger(ctx, deps, "", "")
}

func syncDiskKnowledgeToLedger(ctx context.Context, deps ConsolidationDeps, filterProjectID, repoRootOverride string) (int, error) {
	if deps.Store == nil {
		return 0, errors.New("gate: nil db store")
	}
	clk := deps.Clock
	if clk == nil {
		clk = config.RealClock{}
	}
	projs, err := listRegisteredProjects(ctx, deps.Store)
	if err != nil {
		return 0, err
	}
	regSet := make(map[string]bool, len(projs))
	for _, p := range projs {
		regSet[p.id] = true
	}
	state := &ledgerSyncState{
		store:             deps.Store,
		nowUnix:           clk.Now().Unix(),
		existingByScope:   make(map[string]map[string]bool),
		epochByScope:      make(map[string]int64),
		registeredProjSet: regSet,
	}

	total := 0
	filterPID := strings.TrimSpace(filterProjectID)
	knowDir := strings.TrimSpace(deps.KnowledgeDir)
	if filterPID == "" && knowDir != "" {
		if okDir, derr := isNonSymlinkDir(knowDir); derr != nil {
			return total, derr
		} else if okDir {
			data, okFile, ferr := readRegularNonSymlinkFile(filepath.Join(knowDir, knowledge.GlobalFactsFileName))
			if ferr != nil {
				return total, ferr
			}
			if okFile {
				n, serr := syncDiskFactsContent(ctx, state, string(data), "global", nil, knowledge.GlobalFactsFileName)
				if serr != nil {
					return total, serr
				}
				total += n
			}
		}
	}

	nRules, rerr := syncDiskRulesDirs(ctx, state, knowDir, strings.TrimSpace(deps.ConfigDir), filterPID)
	if rerr != nil {
		return total, rerr
	}
	total += nRules

	nSkills, serr := syncDiskSkillsDir(ctx, state, knowDir, filterPID)
	if serr != nil {
		return total, serr
	}
	total += nSkills

	applyDeps := ApplyProposalDeps{Store: deps.Store, ProjectRootLookup: deps.ProjectRootLookup}
	for _, p := range projs {
		if filterPID != "" && p.id != filterPID {
			continue
		}
		root := strings.TrimSpace(p.rootPath)
		if filterPID != "" && strings.TrimSpace(repoRootOverride) != "" {
			root = strings.TrimSpace(repoRootOverride)
		} else if deps.ProjectRootLookup != nil {
			if resolved, lerr := resolveProjectRoot(ctx, applyDeps, p.id); lerr != nil {
				return total, lerr
			} else if resolved != "" {
				root = resolved
			}
		}
		if root == "" {
			continue
		}
		rawFacts, okFile, rerr := readProjectFactsFileSafe(root)
		if rerr != nil {
			return total, rerr
		}
		if !okFile {
			continue
		}
		pid := p.id
		n, ferr := syncDiskFactsContent(ctx, state, rawFacts, "project:"+pid, &pid, knowledge.FactsFileRelPath)
		if ferr != nil {
			return total, ferr
		}
		total += n
	}
	return total, nil
}

func isNonSymlinkDir(dir string) (bool, error) {
	if strings.TrimSpace(dir) == "" {
		return false, nil
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("gate: lstat dir %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, nil
	}
	return true, nil
}

func readRegularNonSymlinkFile(path string) ([]byte, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("gate: lstat file %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("gate: read file %s: %w", path, err)
	}
	return data, true, nil
}

func readProjectFactsFileSafe(projectRoot string) (content string, ok bool, retErr error) {
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", false, fmt.Errorf("gate: abs project root %s: %w", projectRoot, err)
	}
	st, err := os.Stat(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("gate: stat project root %s: %w", absRoot, err)
	}
	if !st.IsDir() {
		return "", false, nil
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("gate: open project root %s: %w", absRoot, err)
	}
	defer func() {
		if cerr := root.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("gate: close project root %s: %w", absRoot, cerr))
		}
	}()
	aceInfo, err := root.Lstat(".ace")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("gate: lstat %s/.ace: %w", absRoot, err)
	}
	if aceInfo.Mode()&os.ModeSymlink != 0 || !aceInfo.IsDir() {
		return "", false, nil
	}
	factsInfo, err := root.Lstat(knowledge.FactsFileRelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("gate: lstat %s/%s: %w", absRoot, knowledge.FactsFileRelPath, err)
	}
	if factsInfo.Mode()&os.ModeSymlink != 0 || !factsInfo.Mode().IsRegular() {
		return "", false, nil
	}
	data, err := root.ReadFile(knowledge.FactsFileRelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("gate: read %s/%s: %w", absRoot, knowledge.FactsFileRelPath, err)
	}
	return string(data), true, nil
}

func sameDiskDir(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}

func syncDiskFactsContent(ctx context.Context, state *ledgerSyncState, raw string, scope string, projectID *string, storageRef string) (int, error) {
	synced := 0
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	for _, line := range strings.Split(norm, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		withoutComment := diskFactCommentRE.ReplaceAllString(trimmed, "")
		afterBullet, ok := strings.CutPrefix(strings.TrimSpace(withoutComment), "- ")
		if !ok {
			continue
		}
		body := strings.TrimSpace(afterBullet)
		if body == "" {
			continue
		}
		canonical := "- " + body
		contentSHA := sha256HexFull(canonical)
		itemID := "fact:" + contentSHA[:16]

		text, meta := knowledge.ParseStructuredFactLine(canonical)
		title := procutil.TruncateUTF8Bytes(strings.TrimSpace(text), 120)
		if title == "" {
			title = procutil.TruncateUTF8Bytes(body, 120)
		}
		cue := strings.TrimSpace(meta.Cue)
		itemKind := "always_on_fact"
		cueJSON := "[]"
		if cue != "" {
			if knowledge.IsPathGatedFactCue(cue) {
				itemKind = "path_gated_fact"
			}
			cueBytes, merr := json.Marshal([]string{cue})
			if merr != nil {
				return synced, fmt.Errorf("gate: marshal disk fact cue %s: %w", itemID, merr)
			}
			cueJSON = string(cueBytes)
		}
		anchorSrc := strings.TrimSpace(text)
		if cue != "" {
			anchorSrc += " " + cue
		}
		anchors := knowledge.ExtractAnchorTokens(anchorSrc)
		if anchors == nil {
			anchors = []string{}
		}
		anchorBytes, merr := json.Marshal(anchors)
		if merr != nil {
			return synced, fmt.Errorf("gate: marshal disk fact anchors %s: %w", itemID, merr)
		}
		inserted, uerr := state.upsertIfMissing(ctx, db.KnowledgeItem{
			ID:               itemID,
			Scope:            scope,
			ProjectID:        projectID,
			ItemKind:         itemKind,
			Origin:           "manual",
			StorageRef:       storageRef,
			ContentSHA256:    contentSHA,
			Title:            title,
			Content:          canonical,
			CueOrPathsJSON:   cueJSON,
			AnchorTokensJSON: string(anchorBytes),
			Pinned:           strings.EqualFold(strings.TrimSpace(meta.Kind), "invariant"),
		}, false)
		if uerr != nil {
			return synced, uerr
		}
		if inserted {
			synced++
		}
	}
	return synced, nil
}

func syncDiskRulesDirs(ctx context.Context, state *ledgerSyncState, knowledgeDir, configDir, filterProjectID string) (int, error) {
	seen := make(map[string]bool)
	synced := 0
	type ruleSource struct {
		dir      string
		isConfig bool
	}
	sources := []ruleSource{{dir: knowledgeDir, isConfig: false}}
	if configDir != "" && !sameDiskDir(knowledgeDir, configDir) {
		sources = append(sources, ruleSource{dir: configDir, isConfig: true})
	}
	for _, src := range sources {
		if src.dir == "" {
			continue
		}
		okBase, berr := isNonSymlinkDir(src.dir)
		if berr != nil {
			return synced, berr
		}
		if !okBase {
			continue
		}
		rulesDir := filepath.Join(src.dir, "rules")
		okRulesDir, rerr := isNonSymlinkDir(rulesDir)
		if rerr != nil {
			return synced, rerr
		}
		if !okRulesDir {
			continue
		}
		entries, err := os.ReadDir(rulesDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return synced, fmt.Errorf("gate: read rules dir %s: %w", rulesDir, err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			if seen[name] {
				continue
			}
			fullPath := filepath.Join(rulesDir, name)
			data, okFile, ferr := readRegularNonSymlinkFile(fullPath)
			if ferr != nil {
				return synced, ferr
			}
			if !okFile {
				continue
			}
			seen[name] = true
			raw := string(data)
			if strings.TrimSpace(raw) == "" {
				continue
			}
			ruleName := strings.TrimSuffix(name, ".md")
			doc := knowledge.ParseRuleFrontmatter(ruleName, raw)
			scope := "global"
			var projPtr *string
			if doc.ProjectID != "" {
				if !state.registeredProjSet[doc.ProjectID] {
					continue
				}
				if filterProjectID != "" && doc.ProjectID != filterProjectID {
					continue
				}
				pid := doc.ProjectID
				scope = "project:" + pid
				projPtr = &pid
			} else if filterProjectID != "" {
				continue
			}
			itemKind := "always_on_rule"
			cueJSON := "[]"
			if len(doc.Paths) > 0 {
				itemKind = "path_gated_rule"
				cueBytes, merr := json.Marshal(doc.Paths)
				if merr != nil {
					return synced, fmt.Errorf("gate: marshal disk rule paths %s: %w", name, merr)
				}
				cueJSON = string(cueBytes)
			}
			origin := "manual"
			pinned := true
			if src.isConfig {
				origin = "config"
			} else if strings.EqualFold(parseDiskFrontmatterField(raw, "origin"), "auto") {
				origin = "auto_adjudicated"
				pinned = false
			}
			anchors := knowledge.ExtractAnchorTokens(doc.Body + " " + strings.Join(doc.Paths, " "))
			if anchors == nil {
				anchors = []string{}
			}
			anchorBytes, merr := json.Marshal(anchors)
			if merr != nil {
				return synced, fmt.Errorf("gate: marshal disk rule anchors %s: %w", name, merr)
			}
			slashName := filepath.ToSlash(name)
			inserted, uerr := state.upsertIfMissing(ctx, db.KnowledgeItem{
				ID:               "rule:" + slashName,
				Scope:            scope,
				ProjectID:        projPtr,
				ItemKind:         itemKind,
				Origin:           origin,
				StorageRef:       "rules/" + slashName,
				ContentSHA256:    sha256HexFull(raw),
				Title:            procutil.TruncateUTF8Bytes(extractMarkdownHeadingTitle(doc.Body, ruleName), 120),
				Content:          raw,
				CueOrPathsJSON:   cueJSON,
				AnchorTokensJSON: string(anchorBytes),
				Pinned:           pinned,
			}, true)
			if uerr != nil {
				return synced, uerr
			}
			if inserted {
				synced++
			}
		}
	}
	return synced, nil
}

func syncDiskSkillsDir(ctx context.Context, state *ledgerSyncState, knowledgeDir, filterProjectID string) (int, error) {
	if knowledgeDir == "" {
		return 0, nil
	}
	okKnow, kerr := isNonSymlinkDir(knowledgeDir)
	if kerr != nil || !okKnow {
		return 0, kerr
	}
	skillsDir := filepath.Join(knowledgeDir, "skills")
	okSkills, serr := isNonSymlinkDir(skillsDir)
	if serr != nil || !okSkills {
		return 0, serr
	}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("gate: read skills dir %s: %w", skillsDir, err)
	}
	synced := 0
	for _, e := range entries {
		slug := e.Name()
		if slug == "scripts" || slug == ".agents" || strings.HasPrefix(slug, ".") {
			continue
		}
		skillDir := filepath.Join(skillsDir, slug)
		okDir, derr := isNonSymlinkDir(skillDir)
		if derr != nil {
			return synced, derr
		}
		if !okDir {
			continue
		}
		skillPath := filepath.Join(skillDir, "SKILL.md")
		data, okFile, rerr := readRegularNonSymlinkFile(skillPath)
		if rerr != nil {
			return synced, rerr
		}
		if !okFile {
			continue
		}
		raw := string(data)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		doc := knowledge.ParseRuleFrontmatter(slug, raw)
		scope := "global"
		var projPtr *string
		if doc.ProjectID != "" {
			if !state.registeredProjSet[doc.ProjectID] {
				continue
			}
			if filterProjectID != "" && doc.ProjectID != filterProjectID {
				continue
			}
			pid := doc.ProjectID
			scope = "project:" + pid
			projPtr = &pid
		} else if filterProjectID != "" {
			continue
		}
		title := parseDiskFrontmatterField(raw, "name")
		if title == "" {
			title = extractMarkdownHeadingTitle(doc.Body, slug)
		}
		anchors := knowledge.ExtractAnchorTokens(slug + " " + doc.Body)
		if anchors == nil {
			anchors = []string{}
		}
		anchorBytes, merr := json.Marshal(anchors)
		if merr != nil {
			return synced, fmt.Errorf("gate: marshal disk skill anchors %s: %w", slug, merr)
		}
		inserted, uerr := state.upsertIfMissing(ctx, db.KnowledgeItem{
			ID:               "skill:" + slug,
			Scope:            scope,
			ProjectID:        projPtr,
			ItemKind:         "skill",
			Origin:           "manual",
			StorageRef:       "skills/" + slug + "/SKILL.md",
			ContentSHA256:    sha256HexFull(raw),
			Title:            procutil.TruncateUTF8Bytes(title, 120),
			Content:          raw,
			CueOrPathsJSON:   "[]",
			AnchorTokensJSON: string(anchorBytes),
			Pinned:           true,
		}, true)
		if uerr != nil {
			return synced, uerr
		}
		if inserted {
			synced++
		}
	}
	return synced, nil
}

func parseDiskFrontmatterField(raw, key string) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return ""
	}
	rest := norm[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			endIdx = len(rest) - len("\n---")
		} else {
			return ""
		}
	}
	prefix := strings.ToLower(strings.TrimSpace(key)) + ":"
	for _, line := range strings.Split(rest[:endIdx], "\n") {
		if strings.TrimLeft(line, " \t") != line {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
			continue
		}
		val := strings.TrimSpace(trimmed[len(prefix):])
		if val == "" {
			return ""
		}
		if val[0] == '"' || val[0] == '\'' {
			q := val[0]
			if end := strings.IndexByte(val[1:], q); end >= 0 {
				return strings.TrimSpace(val[1 : 1+end])
			}
			return strings.TrimSpace(strings.Trim(val, string(q)))
		}
		if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		return val
	}
	return ""
}

func extractMarkdownHeadingTitle(body, fallback string) string {
	norm := strings.ReplaceAll(body, "\r\n", "\n")
	for _, line := range strings.Split(norm, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if title := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); title != "" {
				return title
			}
		}
	}
	return fallback
}
