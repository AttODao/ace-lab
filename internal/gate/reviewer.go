package gate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/oklog/ulid/v2"
)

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

// ReviewVerdictRecord summarizes the 2-stage adversarial review outcome stored on checkpoints.
type ReviewVerdictRecord struct {
	Triggered bool     `json:"triggered"`
	Stage1    string   `json:"stage1,omitempty"`
	Stage2    string   `json:"stage2,omitempty"`
	Rounds    int      `json:"rounds,omitempty"`
	Verdict   string   `json:"verdict"` // "pass" | "fail" | "skipped"
	Findings  []string `json:"findings,omitempty"`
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
	reanchorVars := map[string]string{
		"worktree_path":     cfg.WorktreePath,
		"target_paths":      strings.Join(req.ChangedFiles, ", "),
		"gate_names":        fmt.Sprintf("reviewer-stage-%d", req.Stage),
		"remaining_strikes": "3",
	}
	turnRes, err := a.Manager.RunTurn(ctx, acp.TurnRequest{
		SessionID:    cfg.SessionID,
		TurnSeq:      1,
		UserPrompt:   prompt,
		ReanchorVars: reanchorVars,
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
		ReanchorVars: map[string]string{
			"worktree_path":     cfg.WorktreePath,
			"gate_names":        "visual:" + req.CheckName,
			"remaining_strikes": "3",
		},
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
