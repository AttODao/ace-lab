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
	"sort"
	"strings"
	"sync"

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

	candidates, cpCount, fnCount, revSeen, recSeen, err := harvestReflectionCandidates(ctx, store, opts)
	if err != nil {
		return summary, err
	}
	summary.ScannedCheckpoints = cpCount
	summary.ScannedFlowNodes = fnCount
	summary.ReviewFindingsSeen = revSeen
	summary.GateRecoveriesSeen = recSeen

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
	sessionStrikes    int
}

func harvestReflectionCandidates(
	ctx context.Context,
	store *db.Store,
	opts ReflectOptions,
) (candidates []proposalInput, cpCount, fnCount, revSeen, recSeen int, err error) {
	cpRows, err := queryCheckpointsForReflect(ctx, store, opts)
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	cpCount = len(cpRows)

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
					return nil, cpCount, fnCount, revSeen, recSeen, fmt.Errorf("gate: decode checkpoint review_verdict_json (%s:%d): %w", row.sessionID, row.turnSeq, jerr)
				}
				tagged := collectTaggedReviewFindings(rv)
				for _, item := range tagged {
					revSeen++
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
						return nil, cpCount, fnCount, revSeen, recSeen, err
					}
					recSeen++
					candidates = append(candidates, cand)
					failedStreak = nil
				}
			}
		}
	}

	// 2. Harvest flow_nodes.review_verdict_json findings.
	fnCandidates, scannedFN, fnRevSeen, err := harvestFlowNodeReviews(ctx, store, opts)
	if err != nil {
		return nil, cpCount, scannedFN, revSeen, recSeen, err
	}
	fnCount = scannedFN
	revSeen += fnRevSeen
	candidates = append(candidates, fnCandidates...)
	return candidates, cpCount, fnCount, revSeen, recSeen, nil
}

func queryCheckpointsForReflect(ctx context.Context, store *db.Store, opts ReflectOptions) ([]checkpointReflectRow, error) {
	query := `
		SELECT c.session_id, c.turn_seq, c.user_prompt_raw, c.changed_files_text,
		       c.verification_status, COALESCE(c.review_verdict_json, ''), c.created_at,
		       s.primary_project_id, COALESCE(s.consecutive_gate_failures, 0)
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
			&proj, &r.sessionStrikes,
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
	lesson = normalizeSingleLine(lesson)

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
		EvidenceObj: map[string]any{
			"source":                    sourceKind,
			"session_id":                passRow.sessionID,
			"failed_turns":              failedTurns,
			"failed_statuses":           failedStatuses,
			"passed_turn":               passRow.turnSeq,
			"consecutive_gate_failures": passRow.sessionStrikes,
			"error_excerpts":            excerpts,
			"changed_files":             allFiles,
		},
		ChangedFiles: allFiles,
		Confidence:   confidence,
		FactKind:     "invariant",
	}, nil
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
	if sourceKind == "gate_recovery" || sourceKind == "three_strike" {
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
