package gate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/oklog/ulid/v2"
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

var safePreApplyRefRE = regexp.MustCompile(`^[A-Za-z0-9._/:@+-]+$`)

// ValidatePreApplyRef enforces strict single-token safety for {pre_apply_ref} rollback substitution.
func ValidatePreApplyRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: empty ref", ErrUnsafePreApplyRef)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: leading '-' forbidden", ErrUnsafePreApplyRef)
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("%w: '..' forbidden", ErrUnsafePreApplyRef)
	}
	if !safePreApplyRefRE.MatchString(ref) {
		return fmt.Errorf("%w: invalid characters in %q", ErrUnsafePreApplyRef, ref)
	}
	return nil
}

// ReviewerRequest describes a clean-context 2-stage adversarial review invocation.
type ReviewerRequest struct {
	SessionID    string
	Stage        int // 1 or 2
	Round        int
	ChangedFiles []string
	ChangedLines int
	Prompt       string
}

// ReviewerResponse captures one adversarial review stage verdict.
type ReviewerResponse struct {
	Verdict  string   `json:"verdict"` // "pass" | "fail"
	Findings []string `json:"findings,omitempty"`
}

// Reviewer executes clean-context Read-Only 2-stage adversarial code reviews.
type Reviewer interface {
	Review(ctx context.Context, req ReviewerRequest) (ReviewerResponse, error)
}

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

// ProbeOutcome records the execution result of one [[post_apply_probes]] entry.
type ProbeOutcome struct {
	Name               string `json:"name"`
	PreApplyRef        string `json:"pre_apply_ref"`
	VerificationStatus string `json:"verification_status"` // "passed" | "rolled_back" | "failed"
	HandoffCardID      string `json:"handoff_card_id,omitempty"`
	Error              string `json:"error,omitempty"`
}

// ReviewVerdictRecord summarizes the 2-stage adversarial review outcome stored on checkpoints.
type ReviewVerdictRecord struct {
	Triggered bool     `json:"triggered"`
	Stage1    string   `json:"stage1,omitempty"`
	Stage2    string   `json:"stage2,omitempty"`
	Rounds    int      `json:"rounds,omitempty"`
	Verdict   string   `json:"verdict"` // "pass" | "fail" | "skipped"
	Findings  []string `json:"findings,omitempty"`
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

type replanEntry struct {
	maxSame int
	tracker *acp.ReplanTracker
}

// GateRunner orchestrates pre-gate policy, [[gates]], [[visual_checks]],
// 2-stage adversarial reviewer, workflow_policy.middleware, replan tracking, and [[post_apply_probes]].
type GateRunner struct {
	backend    ExecutionBackend
	store      *db.Store
	blobs      *blobs.Store
	policy     *policy.Broker
	bus        *notify.EventBus
	outbox     *notify.OutboxWorker
	reviewer   Reviewer
	middleware *acp.MiddlewareChain
	clock      config.Clock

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

// ShouldTriggerReview reports whether changedLines >= 150, any file matches sensitive_globs,
// or review_strictness == "mandatory".
func ShouldTriggerReview(sensitiveGlobs []string, strictness string, changedFiles []string, changedLines int) (bool, error) {
	if strictness == "mandatory" {
		return true, nil
	}
	if changedLines >= DefaultReviewDiffLineThreshold {
		return true, nil
	}
	for _, file := range changedFiles {
		for _, pat := range sensitiveGlobs {
			ok, err := glob.MatchGlobstar(pat, file)
			if err != nil {
				return false, fmt.Errorf("gate: invalid sensitive glob %q: %w", pat, err)
			}
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func (g *GateRunner) runTwoStageReview(ctx context.Context, req GateRunRequest) (ReviewVerdictRecord, bool, error) {
	rv := ReviewVerdictRecord{Triggered: true, Verdict: "pass"}
	rounds := 0
	for {
		s1, err := g.reviewer.Review(ctx, ReviewerRequest{
			SessionID:    req.SessionID,
			Stage:        1,
			Round:        rounds,
			ChangedFiles: req.ChangedFiles,
			ChangedLines: req.ChangedLines,
			Prompt:       "Stage 1 adversarial review: verify spec consistency, reference integrity, and absence of speculative constants.",
		})
		if err != nil {
			rv.Verdict = "fail"
			rv.Stage1 = "fail"
			return rv, false, err
		}
		rv.Stage1 = s1.Verdict
		var findings []string
		if s1.Verdict != "pass" {
			findings = append(findings, s1.Findings...)
		} else {
			s2, err2 := g.reviewer.Review(ctx, ReviewerRequest{
				SessionID:    req.SessionID,
				Stage:        2,
				Round:        rounds,
				ChangedFiles: req.ChangedFiles,
				ChangedLines: req.ChangedLines,
				Prompt:       "Stage 2 adversarial review: verify graceful shutdown, locking, UID/CSP/type boundaries.",
			})
			if err2 != nil {
				rv.Verdict = "fail"
				rv.Stage2 = "fail"
				return rv, false, err2
			}
			rv.Stage2 = s2.Verdict
			if s2.Verdict != "pass" {
				findings = append(findings, s2.Findings...)
			}
		}
		if len(findings) == 0 && rv.Stage1 == "pass" && rv.Stage2 == "pass" {
			rv.Verdict = "pass"
			rv.Rounds = rounds
			return rv, false, nil
		}
		rv.Findings = findings
		rv.Rounds = rounds
		if rounds >= 2 || req.AutoReturnFn == nil {
			rv.Verdict = "fail"
			return rv, rounds >= 2, fmt.Errorf("%w: %s", ErrReviewerBlocked, strings.Join(findings, "; "))
		}
		rounds++
		if rerr := req.AutoReturnFn(ctx, "reviewer", rounds, findings); rerr != nil {
			rv.Verdict = "fail"
			return rv, false, rerr
		}
	}
}

func reconcileVisualInputs(req GateRunRequest) []visual.CheckInput {
	byName := make(map[string]visual.CheckInput, len(req.VisualInputs))
	order := make([]string, 0, len(req.VisualInputs))
	for _, vi := range req.VisualInputs {
		name := vi.Spec.Name
		if _, exists := byName[name]; !exists {
			order = append(order, name)
		}
		byName[name] = vi
	}
	prepare := func(vi visual.CheckInput) visual.CheckInput {
		if len(vi.ChangedFiles) == 0 && len(req.ChangedFiles) > 0 {
			vi.ChangedFiles = req.ChangedFiles
		}
		if vi.Inspector == nil && req.VLMInspector != nil {
			vi.Inspector = req.VLMInspector
		}
		if !vi.ReviewerVision && req.ReviewerVision {
			vi.ReviewerVision = true
		}
		if vi.AutoReturnFn == nil && req.AutoReturnFn != nil {
			fn := req.AutoReturnFn
			src := "visual:" + vi.Spec.Name
			vi.AutoReturnFn = func(ctx context.Context, round int, findings []string) ([]visual.CaptureInput, error) {
				return nil, fn(ctx, src, round, findings)
			}
		}
		return vi
	}

	out := make([]visual.CheckInput, 0, len(req.RepoConfig.VisualChecks)+len(req.VisualInputs))
	matched := make(map[string]bool, len(req.RepoConfig.VisualChecks))
	for _, vc := range req.RepoConfig.VisualChecks {
		if vi, ok := byName[vc.Name]; ok {
			if vi.Spec.Name == "" {
				vi.Spec = vc
			} else {
				if len(vi.Spec.TriggerGlobs) == 0 && len(vc.TriggerGlobs) > 0 {
					vi.Spec.TriggerGlobs = vc.TriggerGlobs
				}
				if vi.Spec.OnInfraError == "" && vc.OnInfraError != "" {
					vi.Spec.OnInfraError = vc.OnInfraError
				}
				if vi.Spec.CaptureKind == "" && vc.CaptureKind != "" {
					vi.Spec.CaptureKind = vc.CaptureKind
				}
				if vi.Spec.PresentationMode == "" && vc.PresentationMode != "" {
					vi.Spec.PresentationMode = vc.PresentationMode
				}
			}
			out = append(out, prepare(vi))
			matched[vc.Name] = true
			continue
		}
		out = append(out, prepare(visual.CheckInput{
			Spec:         vc,
			ChangedFiles: req.ChangedFiles,
			MissingJSON:  true,
		}))
		matched[vc.Name] = true
	}
	for _, name := range order {
		if matched[name] {
			continue
		}
		out = append(out, prepare(byName[name]))
	}
	return out
}

// RunPostApplyProbe executes pre_capture_cmd -> apply_cmd -> probe_cmd (bounded by timeout_sec)
// and safely validates {pre_apply_ref} before invoking rollback_cmd.
func (g *GateRunner) RunPostApplyProbe(
	ctx context.Context,
	sessionID, worktreePath string,
	probe config.PostApplyProbeSpec,
) (ProbeOutcome, string, error) {
	return g.runPostApplyProbe(ctx, sessionID, 0, worktreePath, probe, nil)
}

func (g *GateRunner) runPostApplyProbe(
	ctx context.Context,
	sessionID string,
	turnSeq int,
	worktreePath string,
	probe config.PostApplyProbeSpec,
	onProbeStarted func(probeName string, pid int),
) (ProbeOutcome, string, error) {
	po := ProbeOutcome{Name: probe.Name}

	// Step 1: capture pre_apply_ref. Strip at most a single trailing CRLF/LF so embedded
	// newline injection attempts ("v1\ntouch /tmp/pwn") remain intact and are rejected.
	preOut := runShellProcess(ctx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", probe.PreCaptureCmd}, g.clock, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
	if preOut.Status != ExecStatusPassed {
		po.VerificationStatus = "failed"
		po.Error = fmt.Sprintf("pre_capture_cmd failed (exit %d): %s", preOut.ExitCode, strings.TrimSpace(preOut.Stderr))
		cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, "", po.Error)
		po.HandoffCardID = cardID
		return po, cardID, errors.New(po.Error)
	}
	preRef := strings.TrimSuffix(preOut.Output, "\n")
	preRef = strings.TrimSuffix(preRef, "\r")
	po.PreApplyRef = preRef

	// Validate {pre_apply_ref} unconditionally before any apply/probe/rollback execution.
	if verr := ValidatePreApplyRef(preRef); verr != nil {
		po.VerificationStatus = "failed"
		po.Error = verr.Error()
		cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, "unsafe pre_apply_ref rejected before rollback execution: "+verr.Error())
		po.HandoffCardID = cardID
		return po, cardID, verr
	}

	// Step 2: apply_cmd.
	if strings.TrimSpace(probe.ApplyCmd) != "" {
		appOut := runShellProcess(ctx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", probe.ApplyCmd}, g.clock, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
		if appOut.Status != ExecStatusPassed {
			po.VerificationStatus = "failed"
			po.Error = fmt.Sprintf("apply_cmd failed (exit %d): %s", appOut.ExitCode, strings.TrimSpace(appOut.Stderr))
			cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, po.Error)
			po.HandoffCardID = cardID
			return po, cardID, errors.New(po.Error)
		}
	}

	// Step 3: probe_cmd with clock-driven timeout_sec and PGID enforcement.
	timeoutSec := probe.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	var startedCB func(int)
	if onProbeStarted != nil {
		startedCB = func(pid int) { onProbeStarted(probe.Name, pid) }
	}
	pOut := runShellProcess(
		ctx,
		ulid.Make().String(),
		worktreePath,
		[]string{"sh", "-lc", probe.ProbeCmd},
		g.clock,
		0,
		time.Duration(timeoutSec)*time.Second,
		DefaultExecCancelGrace,
		startedCB,
		nil,
		nil,
		false,
	)
	if pOut.Status == ExecStatusPassed {
		po.VerificationStatus = "passed"
		return po, "", nil
	}

	probeReason := fmt.Sprintf("probe_cmd failed (status=%s exit=%d)", pOut.Status, pOut.ExitCode)
	if errors.Is(pOut.Err, context.DeadlineExceeded) {
		probeReason = fmt.Sprintf("probe_cmd timed out after %ds", timeoutSec)
	}

	// Step 4: rollback_cmd using strictly validated single-token {pre_apply_ref} with bounded timeout.
	rollbackCmd := strings.ReplaceAll(probe.RollbackCmd, "{pre_apply_ref}", preRef)
	rbCtx, rbCancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer rbCancel()
	rbOut := runShellProcess(rbCtx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", rollbackCmd}, config.RealClock{}, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
	if rbOut.Status == ExecStatusPassed {
		po.VerificationStatus = "rolled_back"
		po.Error = probeReason + "; rolled back to " + preRef
		return po, "", errors.New(po.Error)
	}

	po.VerificationStatus = "failed"
	po.Error = fmt.Sprintf("%s; rollback_cmd failed (exit %d) for ref %s", probeReason, rbOut.ExitCode, preRef)
	cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, po.Error)
	po.HandoffCardID = cardID
	return po, cardID, errors.New(po.Error)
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

type probeQuickReply struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	ReplyText      string `json:"reply_text"`
	Intent         string `json:"intent"`
	ActionMode     string `json:"action_mode"`
	RunVerifyProbe bool   `json:"run_verify_probe"`
}

type probeHandoffCardPayload struct {
	CardID       string            `json:"card_id"`
	Title        string            `json:"title"`
	Reason       string            `json:"reason"`
	QuickReplies []probeQuickReply `json:"quick_replies"`
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func (g *GateRunner) emitProbeHandoffCard(ctx context.Context, sessionID string, turnSeq int, probeName, preApplyRef, reason string) string {
	cardID := ulid.Make().String()
	nowUnix := g.clock.Now().Unix()
	title := truncateRunes(fmt.Sprintf("Post-apply probe %s requires manual recovery", probeName), 120)
	payload := probeHandoffCardPayload{
		CardID: cardID,
		Title:  title,
		Reason: reason,
		QuickReplies: []probeQuickReply{
			{
				ID:             "recovered",
				Label:          "Recovered",
				ReplyText:      "Manual recovery completed for ref " + preApplyRef,
				Intent:         "confirm",
				ActionMode:     "send",
				RunVerifyProbe: false,
			},
			{
				ID:             "hold",
				Label:          "Hold",
				ReplyText:      "Pause session for manual inspection.",
				Intent:         "defer",
				ActionMode:     "send",
				RunVerifyProbe: false,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	if g.store != nil && sessionID != "" {
		if _, err := g.store.Writer().ExecContext(ctx,
			`INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES (?, ?, 'pending', ?, ?);`,
			cardID, sessionID, string(raw), nowUnix,
		); err != nil {
			return ""
		}
		payloadStr := string(raw)
		if _, err := g.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "handoff_card",
			SummaryText: title,
			PayloadJSON: &payloadStr,
			CreatedAt:   nowUnix,
		}); err != nil {
			return cardID
		}
		g.setSessionAttention(ctx, sessionID, "handoff", reason)
	}
	if g.outbox != nil {
		var sidPtr *string
		if sessionID != "" {
			s := sessionID
			sidPtr = &s
		}
		if _, _, err := g.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "handoff:" + cardID,
			ExternalUpsertKey: "session:" + sessionID,
			Tier:              1,
			SessionID:         sidPtr,
			PayloadJSON:       string(raw),
		}); err != nil {
			return cardID
		}
	}
	if g.bus != nil {
		g.bus.Publish(notify.Event{
			SessionID: sessionID,
			Kind:      "handoff",
			Summary:   reason,
			Payload:   string(raw),
			CreatedAt: nowUnix,
		})
	}
	return cardID
}

// ACPReviewer implements Reviewer using a fresh clean-context read_only session/new in internal/acp.
type ACPReviewer struct {
	Manager *acp.WorkerManager
	BaseCfg acp.SessionConfig
}

// Review starts a fresh clean-context read_only reviewer session (never session/fork,
// UnattendedMode=false) and parses a JSON verdict response.
func (a *ACPReviewer) Review(ctx context.Context, req ReviewerRequest) (resp ReviewerResponse, retErr error) {
	if a.Manager == nil {
		return ReviewerResponse{}, errors.New("gate: nil acp worker manager")
	}
	cfg := a.BaseCfg
	cfg.SessionID = fmt.Sprintf("rev-%s-s%d-r%d-%s", req.SessionID, req.Stage, req.Round, ulid.Make().String())
	cfg.RoleID = config.RoleReviewer
	cfg.UnattendedMode = false
	cfg.Profile.EditStrategy.Mode = "read_only"
	cfg.Profile.EditStrategy.MaxSingleEditLines = 0
	cfg.PolicyContext.EditStrategyMode = "read_only"
	cfg.PolicyContext.SessionID = cfg.SessionID
	if _, err := a.Manager.SpawnReviewerSession(ctx, cfg); err != nil {
		return ReviewerResponse{}, err
	}
	defer func() {
		if serr := a.Manager.StopSession(context.Background(), cfg.SessionID); serr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("gate: stop reviewer session: %w", serr))
		}
	}()

	prompt := fmt.Sprintf(
		"%s\nStage: %d Round: %d ChangedFiles: %s ChangedLines: %d\nReply JSON {\"verdict\":\"pass\"|\"fail\",\"findings\":[...]}.",
		req.Prompt, req.Stage, req.Round, strings.Join(req.ChangedFiles, ","), req.ChangedLines,
	)
	turnRes, err := a.Manager.RunTurn(ctx, acp.TurnRequest{
		SessionID:  cfg.SessionID,
		TurnSeq:    1,
		UserPrompt: prompt,
	})
	if err != nil {
		return ReviewerResponse{}, err
	}
	text := strings.TrimSpace(turnRes.AssistantText)
	var parsed ReviewerResponse
	if jerr := json.Unmarshal([]byte(text), &parsed); jerr != nil {
		return ReviewerResponse{Verdict: "fail", Findings: []string{text}}, nil
	}
	if parsed.Verdict != "pass" && parsed.Verdict != "fail" {
		return ReviewerResponse{Verdict: "fail", Findings: parsed.Findings}, nil
	}
	return parsed, nil
}

// ACPVLMInspector implements visual.VLMInspector using a clean-context reviewer session in internal/acp.
type ACPVLMInspector struct {
	Manager *acp.WorkerManager
	BaseCfg acp.SessionConfig
}

// Inspect starts a fresh clean-context reviewer session/new and submits image blocks.
func (a *ACPVLMInspector) Inspect(ctx context.Context, req visual.VLMRequest) (resp visual.VLMResponse, retErr error) {
	if a.Manager == nil {
		return visual.VLMResponse{}, errors.New("gate: nil acp worker manager")
	}
	cfg := a.BaseCfg
	cfg.SessionID = fmt.Sprintf("vlm-%s-r%d-%s", req.CheckName, req.Round, ulid.Make().String())
	cfg.RoleID = config.RoleReviewer
	cfg.UnattendedMode = false
	cfg.Profile.EditStrategy.Mode = "read_only"
	cfg.Profile.EditStrategy.MaxSingleEditLines = 0
	cfg.PolicyContext.EditStrategyMode = "read_only"
	cfg.PolicyContext.SessionID = cfg.SessionID
	if _, err := a.Manager.SpawnReviewerSession(ctx, cfg); err != nil {
		return visual.VLMResponse{}, err
	}
	defer func() {
		if serr := a.Manager.StopSession(context.Background(), cfg.SessionID); serr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("gate: stop vlm session: %w", serr))
		}
	}()

	blocks := make([]acp.PromptContentBlock, 0, len(req.Images))
	for _, img := range req.Images {
		blocks = append(blocks, acp.PromptContentBlock{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(img.Data),
			MIMEType: img.MIMEType,
		})
	}
	turnRes, err := a.Manager.RunTurn(ctx, acp.TurnRequest{
		SessionID:  cfg.SessionID,
		TurnSeq:    1,
		UserPrompt: fmt.Sprintf("Inspect visual check %q (round %d). Reply JSON {\"verdict\":\"pass\"|\"fail\",\"findings\":[...]}.", req.CheckName, req.Round),
		Images:     blocks,
	})
	if err != nil {
		return visual.VLMResponse{}, err
	}
	var parsed visual.VLMResponse
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(turnRes.AssistantText)), &parsed); jerr != nil {
		return visual.VLMResponse{Verdict: visual.VerdictFail, Findings: []string{turnRes.AssistantText}}, nil
	}
	if parsed.Verdict != visual.VerdictPass && parsed.Verdict != visual.VerdictFail {
		return visual.VLMResponse{Verdict: visual.VerdictFail, Findings: parsed.Findings}, nil
	}
	return parsed, nil
}
