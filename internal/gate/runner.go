package gate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/visual"
)

const (
	// DefaultReviewDiffLineThreshold triggers 2-stage reviewer when changedLines >= 150.
	DefaultReviewDiffLineThreshold = 150
)

// Sentinel errors returned by GateRunner.
var (
	ErrTooManySubsystems  = errors.New("gate: diff spans more than max_subsystems_per_wave")
	ErrMissingReproProof  = errors.New("gate: bugfix missing repro_evidence_ref")
	ErrUnsafePreApplyRef  = errors.New("gate: unsafe pre_apply_ref rejected before rollback execution")
	ErrGateFailed         = errors.New("gate: mechanical gate failed")
	ErrReviewerBlocked    = errors.New("gate: reviewer findings unresolved after 2 rounds")
	ErrVisualCheckBlocked = errors.New("gate: visual inspection blocked after 2 rounds")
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

// Run executes the full Tier 4 gate sequence.
func (g *GateRunner) Run(ctx context.Context, req GateRunRequest) (GateRunResult, error) {
	res := GateRunResult{
		VerificationStatus: "passed",
		ReviewVerdict:      ReviewVerdictRecord{Verdict: "skipped"},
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
	if _, err := g.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = ?, attention_summary = ?, updated_at = ? WHERE id = ?;`,
		state, summary, g.clock.Now().Unix(), sessionID,
	); err != nil {
		return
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
	if idx := strings.Index(summaryText, humanUnlockGuidancePrefix); idx >= 0 {
		rest := summaryText[idx+len(humanUnlockGuidancePrefix):]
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
