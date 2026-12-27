package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/oklog/ulid/v2"
)

func (s *Server) registerOpsRoutes() {
	s.mux.HandleFunc("GET /api/v1/ops", s.handleGetOps)
	s.mux.HandleFunc("POST /api/v1/ops/gc", s.handleOpsGC)
	s.mux.HandleFunc("POST /api/v1/ops/reflect", s.handleOpsReflect)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/review", s.handleSessionReview)
	s.mux.HandleFunc("POST /api/v1/proposals/{id}/approve", s.handleApproveProposal)
	s.mux.HandleFunc("POST /api/v1/proposals/{id}/reject", s.handleRejectProposal)
	s.mux.HandleFunc("POST /api/v1/incidents/ingest", s.handleIngestIncident)
	s.mux.HandleFunc("POST /api/v1/facts/{sha}/undo", s.handleUndoFact)
	s.mux.HandleFunc("POST /api/v1/skills/trial", s.handleMountTrialSkill)
}

type incidentView struct {
	JobID            string  `json:"job_id"`
	LastFingerprint  *string `json:"last_fingerprint,omitempty"`
	LastSeverity     int     `json:"last_severity"`
	CooldownSec      int64   `json:"cooldown_sec"`
	LastAlertedAt    *int64  `json:"last_alerted_at,omitempty"`
	RollingSessionID *string `json:"rolling_session_id,omitempty"`
}

type reversibleFactView struct {
	ProjectID string `json:"project_id"`
	SHA       string `json:"sha"`
	Subject   string `json:"subject"`
	Timestamp int64  `json:"timestamp"`
}

type modelCatalogItemView struct {
	ModelID              string   `json:"model_id"`
	DisplayName          string   `json:"display_name"`
	EngineID             string   `json:"engine_id"`
	BehaviorProfileID    string   `json:"behavior_profile_id"`
	Efforts              []string `json:"efforts"`
	DefaultEffort        string   `json:"default_effort"`
	SupportsMidTurnSteer bool     `json:"supports_mid_turn_steer"`
	Vision               bool     `json:"vision"`
}

type effectiveOverrideView struct {
	EngineID          string `json:"engine_id"`
	ModelID           string `json:"model_id"`
	BehaviorProfileID string `json:"behavior_profile_id"`
	Effort            string `json:"effort"`
	BaselineRole      string `json:"baseline_role"`
}

func (s *Server) availableModelViews(bundle *config.Bundle) []modelCatalogItemView {
	if bundle == nil {
		return []modelCatalogItemView{}
	}
	entries := bundle.ResolvedModelCatalog()
	out := make([]modelCatalogItemView, 0, len(entries))
	for _, entry := range entries {
		displayName := strings.TrimSpace(entry.DisplayName)
		if displayName == "" {
			displayName = entry.Model
		}
		efforts := entry.Efforts
		if efforts == nil {
			efforts = []string{}
		}
		vision := entry.Vision != nil && *entry.Vision
		supportsSteer := bundle.Engines.Engines[entry.Engine].SupportsMidTurnSteer
		out = append(out, modelCatalogItemView{
			ModelID:              entry.Model,
			DisplayName:          displayName,
			EngineID:             entry.Engine,
			BehaviorProfileID:    entry.BehaviorProfile,
			Efforts:              efforts,
			DefaultEffort:        entry.DefaultEffort,
			SupportsMidTurnSteer: supportsSteer,
			Vision:               vision,
		})
	}
	return out
}

func (s *Server) handleGetOps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT job_id, last_fingerprint, last_severity, cooldown_sec, last_alerted_at, rolling_session_id
		FROM incident_fingerprints
		ORDER BY COALESCE(last_alerted_at, 0) DESC, job_id ASC;`,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	incidents := []incidentView{}
	for rows.Next() {
		var iv incidentView
		var fp, roll sql.NullString
		var lastAlert sql.NullInt64
		if serr := rows.Scan(&iv.JobID, &fp, &iv.LastSeverity, &iv.CooldownSec, &lastAlert, &roll); serr != nil {
			cerr := rows.Close()
			writeJSONError(w, http.StatusInternalServerError, "db_error", errors.Join(serr, cerr).Error())
			return
		}
		iv.LastFingerprint = nullStrPtr(fp)
		iv.RollingSessionID = nullStrPtr(roll)
		if lastAlert.Valid {
			v := lastAlert.Int64
			iv.LastAlertedAt = &v
		}
		incidents = append(incidents, iv)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		writeJSONError(w, http.StatusInternalServerError, "db_error", errors.Join(rerr, cerr).Error())
		return
	}
	if cerr := rows.Close(); cerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}

	facts := s.scanReversibleFacts(ctx)
	proposals, err := s.store.ListKnowledgeProposals(ctx, "", 50)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if proposals == nil {
		proposals = []db.KnowledgeProposal{}
	}
	audits := make(map[string]acp.EngineAuditReport)
	for role, binding := range s.bundle.Routing.Roles {
		if eng, ok := s.bundle.Engines.Engines[binding.Engine]; ok {
			if prof, pok := s.bundle.Profiles[binding.BehaviorProfile]; pok {
				audits[string(role)] = acp.AuditEnginePassthrough(eng, prof)
			}
		}
	}

	curSettings, _ := s.CurrentSettings()
	effectiveOverrides := make(map[string]effectiveOverrideView)
	for _, slot := range config.AllFeatureSlots {
		eff, _, overridden, _, ok := config.ResolveFeatureBinding(&s.bundle, curSettings, slot)
		if !ok || !overridden {
			continue
		}
		baselineRole, _ := config.BaselineRoleForFeatureSlot(slot)
		effort := strings.TrimSpace(eff.DefaultEffort)
		if effort == "" {
			effort = s.resolveDefaultEffort(eff.Engine, eff.Model, &eff)
		}
		effectiveOverrides[slot] = effectiveOverrideView{
			EngineID:          eff.Engine,
			ModelID:           eff.Model,
			BehaviorProfileID: eff.BehaviorProfile,
			Effort:            effort,
			BaselineRole:      string(baselineRole),
		}
	}

	stale := s.cfg.StaleTerms
	if stale == nil {
		stale = []string{}
	}
	gf := s.cfg.GrandfatheredSkills
	if gf == nil {
		gf = []string{}
	}
	jobs := s.cfg.ScheduledJobs
	if jobs == nil {
		jobs = []config.ScheduledJobConfig{}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"incidents":           incidents,
		"reversible_facts":    facts,
		"knowledge_proposals": proposals,
		"scheduled_jobs":      jobs,
		"engine_inspector": map[string]any{
			"engines":             s.bundle.Engines.Engines,
			"routing":             s.bundle.Routing,
			"profiles":            s.bundle.Profiles,
			"audits":              audits,
			"available_models":    s.availableModelViews(&s.bundle),
			"effective_overrides": effectiveOverrides,
		},
		"knowledge_flags": map[string]any{
			"knowledge_dir":        s.cfg.KnowledgeDir,
			"vendor_skills_dir":    s.cfg.VendorSkillsDir,
			"stale_terms":          stale,
			"grandfathered_skills": gf,
		},
	})
}

func inspectGitChangedFiles(ctx context.Context, wt string) ([]string, int) {
	wt = strings.TrimSpace(wt)
	if wt == "" {
		return nil, 0
	}
	var files []string
	seen := make(map[string]struct{})
	addFile := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			files = append(files, p)
		}
	}

	if out, err := exec.CommandContext(ctx, "git", "-C", wt, "diff", "--name-only", "HEAD").Output(); err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
			addFile(strings.TrimRight(line, "\r"))
		}
	}

	linesChanged := 0
	if out, err := exec.CommandContext(ctx, "git", "-C", wt, "diff", "--numstat", "HEAD").Output(); err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) < 3 {
				continue
			}
			if added, aerr := strconv.Atoi(strings.TrimSpace(parts[0])); aerr == nil && added > 0 {
				linesChanged += added
			}
			if deleted, derr := strconv.Atoi(strings.TrimSpace(parts[1])); derr == nil && deleted > 0 {
				linesChanged += deleted
			}
		}
	}

	if len(files) == 0 {
		if out, err := exec.CommandContext(ctx, "git", "-C", wt, "status", "--short").Output(); err == nil {
			for _, rawLine := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
				line := strings.TrimRight(rawLine, "\r")
				if len(line) <= 3 {
					continue
				}
				pathPart := strings.TrimSpace(line[3:])
				if idx := strings.LastIndex(pathPart, " -> "); idx >= 0 {
					pathPart = strings.TrimSpace(pathPart[idx+4:])
				}
				pathPart = strings.Trim(pathPart, `"`)
				addFile(pathPart)
			}
		}
	}
	return files, linesChanged
}

func (s *Server) handleSessionReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		ChangedFiles []string `json:"changed_files"`
		ChangedLines int      `json:"changed_lines"`
		Force        *bool    `json:"force"`
	}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	if body.ChangedLines < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "changed_lines must be non-negative")
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if s.gateRunner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "reviewer_unavailable", "gate runner not configured")
		return
	}

	changedFiles := make([]string, 0, len(body.ChangedFiles))
	for _, f := range body.ChangedFiles {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			changedFiles = append(changedFiles, trimmed)
		}
	}
	changedLines := body.ChangedLines
	if len(changedFiles) == 0 && strings.TrimSpace(row.WorktreePath) != "" {
		inspectedFiles, inspectedLines := inspectGitChangedFiles(ctx, row.WorktreePath)
		changedFiles = inspectedFiles
		if changedLines == 0 {
			changedLines = inspectedLines
		}
	}

	var repoCfg config.ProjectRepoConfig
	if wt := strings.TrimSpace(row.WorktreePath); wt != "" {
		loadedCfg, lerr := config.LoadProjectRepoConfig(filepath.Join(wt, ".ace", "project.toml"))
		if lerr != nil && !errors.Is(lerr, os.ErrNotExist) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project_config", lerr.Error())
			return
		}
		if lerr == nil {
			repoCfg = loadedCfg
		}
	}

	prof := s.bundle.Profiles[row.BehaviorProfileID]
	force := true
	if body.Force != nil {
		force = *body.Force
	}
	if force {
		prof.WorkflowPolicy.ReviewStrictness = "mandatory"
	}

	pctx := s.buildPolicyContext(ctx, row)
	pctx.Mode = "ask_plan"
	pctx.EditStrategyMode = "read_only"
	pctx.BlockShellFileMutation = true

	res, err := s.gateRunner.Run(ctx, gate.GateRunRequest{
		SessionID:     row.ID,
		TurnSeq:       max(row.TurnCount, 1),
		WorktreePath:  row.WorktreePath,
		RepoConfig:    repoCfg,
		Profile:       prof,
		PolicyContext: &pctx,
		ChangedFiles:  changedFiles,
		ChangedLines:  changedLines,
	})
	if err != nil &&
		!errors.Is(err, gate.ErrReviewerBlocked) &&
		!errors.Is(err, gate.ErrGateFailed) &&
		!errors.Is(err, gate.ErrVisualCheckBlocked) &&
		!errors.Is(err, gate.ErrTooManySubsystems) &&
		!errors.Is(err, gate.ErrMissingReproProof) {
		writeJSONError(w, http.StatusInternalServerError, "review_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":          row.ID,
		"verification_status": res.VerificationStatus,
		"review_verdict":      res.ReviewVerdict,
	})
}

func (s *Server) handleOpsReflect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID string `json:"project_id"`
		SessionID string `json:"session_id"`
		Limit     int    `json:"limit"`
	}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	if body.Limit < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "limit must be non-negative")
		return
	}
	ctx := r.Context()
	kopts := knowledge.LinterOptionsFromConfig(&s.cfg, nil)
	kopts.Clock = s.clock
	var critic gate.Reviewer
	if !s.fixtureMode && s.acp != nil {
		if revBinding, ok := s.bundle.Routing.Roles[config.RoleReviewer]; ok {
			if engSpec, eok := s.bundle.Engines.Engines[revBinding.Engine]; eok {
				if revProf, pok := s.bundle.Profiles[revBinding.BehaviorProfile]; pok {
					aceBin := s.resolveACEBinary()
					worktreePath := s.cfg.KnowledgeDir
					if strings.TrimSpace(worktreePath) == "" {
						worktreePath = s.cfg.DataDir
					}
					critic = &gate.ACPReviewer{
						Manager: s.acp,
						MCP:     s.mcp,
						BaseCfg: acp.SessionConfig{
							EngineID:     revBinding.Engine,
							EngineSpec:   engSpec,
							ModelID:      revBinding.Model,
							Effort:       s.resolveDefaultEffort(revBinding.Engine, revBinding.Model, &revBinding),
							RoleID:       config.RoleReviewer,
							Profile:      revProf,
							WorktreePath: worktreePath,
							ACECommand:   aceBin,
							HookBinary:   aceBin,
							IPCSock:      filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
							RuntimeDir:   s.cfg.RuntimeDir,
							Mode:         "ask_plan",
							PolicyContext: policy.SessionContext{
								WorktreePath:           worktreePath,
								Mode:                   "ask_plan",
								EditStrategyMode:       "read_only",
								BlockShellFileMutation: true,
							},
						},
					}
				}
			}
		}
	}
	summary, err := gate.ReflectFromHistory(ctx, s.store, gate.ReflectOptions{
		ProjectID:     strings.TrimSpace(body.ProjectID),
		SessionID:     strings.TrimSpace(body.SessionID),
		MaxProposals:  body.Limit,
		KnowledgeDir:  s.cfg.KnowledgeDir,
		LinterOptions: kopts,
		Critic:        critic,
		Clock:         s.clock,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "reflect_error", err.Error())
		return
	}
	createdProposals := make([]db.KnowledgeProposal, 0, len(summary.InsertedProposalIDs))
	for _, pid := range summary.InsertedProposalIDs {
		p, gerr := s.store.GetKnowledgeProposal(ctx, pid)
		if gerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
			return
		}
		createdProposals = append(createdProposals, p)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"created":       summary.ProposalsInserted,
		"skipped_dedup": summary.ProposalsDeduped,
		"kept_base":     summary.KeepBase,
		"lint_failed":   summary.LintFailedCount,
		"proposals":     createdProposals,
		"signals_seen": map[string]int{
			"review_findings": summary.ReviewFindingsSeen,
			"gate_recoveries": summary.GateRecoveriesSeen,
			"tool_failures":   summary.ToolFailuresSeen,
			"human_unlocks":   summary.HumanUnlocksSeen,
			"visual_failures": summary.VisualFailuresSeen,
			"handoff_errors":  summary.HandoffErrorsSeen,
			"flow_repairs":    summary.FlowRepairsSeen,
			"rollbacks":       summary.RollbacksSeen,
		},
	})
}

func (s *Server) handleApproveProposal(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	p, err := s.store.GetKnowledgeProposal(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrProposalNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if p.Status != "pending" {
		writeJSONError(w, http.StatusConflict, "proposal_already_resolved", fmt.Sprintf("proposal %s is already %s", id, p.Status))
		return
	}
	if p.LintStatus == "failed" {
		writeJSONError(w, http.StatusUnprocessableEntity, "proposal_lint_failed", "cannot approve proposal with failed lint status")
		return
	}

	switch p.TargetKind {
	case "fact":
		factKind := "hypothesis"
		if _, parsedMeta := knowledge.ParseStructuredFactLine(p.ProposedContent); parsedMeta.Kind != "" {
			factKind = parsedMeta.Kind
		} else {
			switch p.SourceKind {
			case "review_finding":
				factKind = "review_lesson"
			case "gate_recovery", "three_strike", "human_unlock", "visual_failure", "post_apply_rollback", "flow_repair":
				factKind = "invariant"
			default:
				if p.Dimension == "INV" {
					factKind = "invariant"
				}
			}
		}
		meta := knowledge.FactMetadata{
			Cue:         p.Cue,
			EvidenceRef: p.ID,
			Kind:        factKind,
			Confidence:  p.Confidence,
		}
		kopts := knowledge.LinterOptionsFromConfig(&s.cfg, nil)
		kopts.Clock = s.clock

		projRoot := ""
		if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
			if pc, ok := s.projectConfigByID(strings.TrimSpace(*p.ProjectID)); ok && pc.RootPath != "" {
				if _, stErr := os.Stat(filepath.Join(pc.RootPath, ".git")); stErr == nil {
					projRoot = pc.RootPath
				}
			}
		}
		knowledgeDir := strings.TrimSpace(s.cfg.KnowledgeDir)
		if projRoot == "" && knowledgeDir == "" {
			writeJSONError(w, http.StatusInternalServerError, "proposal_apply_error", "no project git repository or knowledge_dir configured for fact proposal")
			return
		}

		// Atomic CAS pending -> approved before any disk mutation to prevent double-apply.
		if _, cerr := s.store.TransitionKnowledgeProposalStatus(ctx, id, "pending", "approved", nil); cerr != nil {
			switch {
			case errors.Is(cerr, db.ErrProposalNotFound):
				writeJSONError(w, http.StatusNotFound, "not_found", cerr.Error())
			case errors.Is(cerr, db.ErrProposalAlreadyResolved):
				writeJSONError(w, http.StatusConflict, "proposal_already_resolved", cerr.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
			}
			return
		}

		var (
			appliedRef string
			applyErr   error
		)
		if projRoot != "" {
			appliedRef, applyErr = knowledge.AppendStructuredFact(ctx, projRoot, p.Lesson, meta, kopts)
		} else {
			appliedRef, applyErr = knowledge.AppendStructuredGlobalFact(ctx, knowledgeDir, p.Lesson, meta, kopts)
		}
		if applyErr != nil {
			revCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, revErr := s.store.TransitionKnowledgeProposalStatus(revCtx, id, "approved", "pending", nil); revErr != nil {
				applyErr = errors.Join(applyErr, fmt.Errorf("revert proposal status: %w", revErr))
			}
			writeJSONError(w, http.StatusInternalServerError, "proposal_apply_error", applyErr.Error())
			return
		}

		finalizeCtx, finalizeCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer finalizeCancel()
		updated, terr := s.store.TransitionKnowledgeProposalStatus(finalizeCtx, id, "approved", "applied", &appliedRef)
		if terr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", terr.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, updated)
		return

	case "rule", "skill", "gate", "model_profile":
		updated, cerr := s.store.TransitionKnowledgeProposalStatus(ctx, id, "pending", "approved", nil)
		if cerr != nil {
			switch {
			case errors.Is(cerr, db.ErrProposalNotFound):
				writeJSONError(w, http.StatusNotFound, "not_found", cerr.Error())
			case errors.Is(cerr, db.ErrProposalAlreadyResolved):
				writeJSONError(w, http.StatusConflict, "proposal_already_resolved", cerr.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
			}
			return
		}
		s.writeJSON(w, http.StatusOK, updated)
		return

	default:
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", fmt.Sprintf("unsupported target_kind %q", p.TargetKind))
		return
	}
}

func (s *Server) handleRejectProposal(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	updated, err := s.store.TransitionKnowledgeProposalStatus(r.Context(), id, "pending", "rejected", nil)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrProposalNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, db.ErrProposalAlreadyResolved):
			writeJSONError(w, http.StatusConflict, "proposal_already_resolved", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func (s *Server) pruneCheckpoints(ctx context.Context) (int, error) {
	if s.checkpoints == nil {
		return 0, nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT DISTINCT c.session_id, COALESCE(s.worktree_path, ''), COALESCE(p.root_path, '')
		FROM checkpoints c
		JOIN sessions s ON s.id = c.session_id
		LEFT JOIN projects p ON p.id = s.primary_project_id
		WHERE s.worktree_path != '' OR p.root_path != '';`,
	)
	if err != nil {
		return 0, err
	}
	type target struct {
		sessionID   string
		worktree    string
		projectRoot string
	}
	var targets []target
	for rows.Next() {
		var t target
		if serr := rows.Scan(&t.sessionID, &t.worktree, &t.projectRoot); serr != nil {
			cerr := rows.Close()
			return 0, errors.Join(serr, cerr)
		}
		targets = append(targets, t)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return 0, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return 0, cerr
	}

	prunedTotal := 0
	for _, t := range targets {
		repoPath := ""
		if t.worktree != "" {
			if _, stErr := os.Stat(filepath.Join(t.worktree, ".git")); stErr == nil {
				repoPath = t.worktree
			}
		}
		if repoPath == "" && t.projectRoot != "" {
			if _, stErr := os.Stat(filepath.Join(t.projectRoot, ".git")); stErr == nil {
				repoPath = t.projectRoot
			}
		}
		if repoPath == "" {
			continue
		}
		pruned, gerr := s.checkpoints.GCRefs(ctx, repoPath, t.sessionID)
		if gerr != nil {
			s.reportErr(gerr)
			continue
		}
		prunedTotal += len(pruned)
	}
	return prunedTotal, nil
}

func (s *Server) handleOpsGC(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	ctx := r.Context()
	blobsDeleted, err := s.store.GCUnreferencedBlobs(ctx, s.clock.Now().Unix(), db.DefaultBlobGCGraceSec)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gc_error", err.Error())
		return
	}
	checkpointsPruned, err := s.pruneCheckpoints(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gc_error", err.Error())
		return
	}
	if err := s.store.RebuildFTS(ctx); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gc_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"blobs_deleted":      blobsDeleted,
		"checkpoints_pruned": checkpointsPruned,
		"fts_rebuilt":        true,
	})
}

func (s *Server) scanReversibleFacts(ctx context.Context) []reversibleFactView {
	out := []reversibleFactView{}
	nowUnix := s.clock.Now().Unix()
	cutoff := nowUnix - knowledge.FactUndoMaxAgeSec

	globalFacts, gerr := knowledge.ListReversibleGlobalFacts(s.cfg.KnowledgeDir, nowUnix)
	if gerr != nil {
		s.reportErr(gerr)
	} else {
		for _, g := range globalFacts {
			sha := g.ID
			if !strings.HasPrefix(sha, "global:") {
				sha = "global:" + sha
			}
			out = append(out, reversibleFactView{
				ProjectID: "global",
				SHA:       sha,
				Subject:   g.Entry,
				Timestamp: g.CreatedAt,
			})
		}
	}

	type factProjectTarget struct {
		ID       string
		RootPath string
	}
	var targets []factProjectTarget
	if _, projList, perr := s.loadProjectMap(ctx); perr != nil {
		s.reportErr(perr)
	} else {
		for _, pv := range projList {
			targets = append(targets, factProjectTarget{ID: pv.ID, RootPath: pv.RootPath})
		}
	}
	if len(targets) == 0 {
		deleted, derr := s.store.LoadDeletedProjectIDs(ctx)
		if derr != nil {
			s.reportErr(derr)
		} else {
			for _, pc := range s.cfg.Projects {
				if deleted[strings.TrimSpace(pc.ID)] {
					continue
				}
				targets = append(targets, factProjectTarget{ID: pc.ID, RootPath: pc.RootPath})
			}
		}
	}

	for _, p := range targets {
		if p.RootPath == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(p.RootPath, ".git")); err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "log", "--since="+fmt.Sprintf("%d", cutoff), "--format=%H\t%ct\t%s", "--", knowledge.FactsFileRelPath)
		cmd.Dir = p.RootPath
		raw, err := cmd.Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) != 3 {
				continue
			}
			var ts int64
			if _, serr := fmt.Sscanf(parts[1], "%d", &ts); serr != nil {
				continue
			}
			if ts <= cutoff {
				continue
			}
			out = append(out, reversibleFactView{
				ProjectID: p.ID,
				SHA:       parts[0],
				Timestamp: ts,
				Subject:   parts[2],
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Timestamp != out[j].Timestamp {
			return out[i].Timestamp > out[j].Timestamp
		}
		return out[i].SHA > out[j].SHA
	})
	return out
}

func (s *Server) ingestIncident(ctx context.Context, jobID, fingerprint, summary string, severity int, projectID *string, cooldownSec int64) (status string, alerted bool, deduplicated bool, rollingSID string, resolvedCount int64, err error) {
	s.incidentMu.Lock()
	defer s.incidentMu.Unlock()

	nowUnix := s.clock.Now().Unix()
	if cooldownSec <= 0 {
		cooldownSec = DefaultIncidentCooldownSec
	}
	if fingerprint == "" {
		fingerprint = acp.NormalizeErrorFingerprint(summary)
	}
	if severity == 0 {
		if _, uerr := s.store.Writer().ExecContext(ctx, `
			INSERT INTO incident_fingerprints(job_id, last_fingerprint, last_severity, cooldown_sec)
			VALUES (?, ?, 0, ?)
			ON CONFLICT(job_id) DO UPDATE SET last_fingerprint = excluded.last_fingerprint, last_severity = 0, cooldown_sec = excluded.cooldown_sec;`,
			jobID, fingerprint, cooldownSec,
		); uerr != nil {
			return "", false, false, "", 0, uerr
		}
		cnt, rerr := s.resolveOutbox(ctx, "job:"+jobID)
		return "resolved", false, false, "", cnt, rerr
	}

	var prevFP sql.NullString
	var prevAlerted sql.NullInt64
	var prevRoll sql.NullString
	var prevCooldown int64
	qerr := s.store.Writer().QueryRowContext(ctx,
		`SELECT last_fingerprint, last_alerted_at, rolling_session_id, cooldown_sec FROM incident_fingerprints WHERE job_id = ?;`,
		jobID,
	).Scan(&prevFP, &prevAlerted, &prevRoll, &prevCooldown)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return "", false, false, "", 0, qerr
	}
	if qerr == nil && prevFP.Valid && prevFP.String == fingerprint && prevAlerted.Valid {
		cd := prevCooldown
		if cd <= 0 {
			cd = cooldownSec
		}
		if nowUnix-prevAlerted.Int64 < cd {
			return "deduplicated", false, true, prevRoll.String, 0, nil
		}
	}

	if prevRoll.Valid && prevRoll.String != "" {
		var turnCount int
		var acpRef sql.NullString
		eerr := s.store.Writer().QueryRowContext(ctx,
			`SELECT turn_count, acp_session_ref FROM sessions WHERE id = ?;`,
			prevRoll.String,
		).Scan(&turnCount, &acpRef)
		if eerr == nil {
			rollingSID = prevRoll.String
			if turnCount == 0 && !acpRef.Valid {
				if eng, mod, prof, eff, ok := s.resolveIncidentChatBinding(); ok {
					if _, uerr := s.store.Writer().ExecContext(ctx, `
						UPDATE sessions
						SET engine_id = ?, model_id = ?, effort = ?, behavior_profile_id = ?, updated_at = ?
						WHERE id = ? AND turn_count = 0 AND acp_session_ref IS NULL;`,
						eng, mod, eff, prof, nowUnix, rollingSID,
					); uerr != nil {
						return "", false, false, "", 0, uerr
					}
				}
			}
		} else if !errors.Is(eerr, sql.ErrNoRows) {
			return "", false, false, "", 0, eerr
		}
	}
	if rollingSID == "" {
		sid, cerr := s.createRollingIncidentSession(ctx, jobID, projectID, nowUnix)
		if cerr != nil {
			return "", false, false, "", 0, cerr
		}
		rollingSID = sid
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   rollingSID,
		TurnSeq:     0,
		Layer:       1,
		Kind:        "incident",
		SummaryText: fmt.Sprintf("[%s sev=%d] %s", jobID, severity, summary),
		CreatedAt:   nowUnix,
	}); eerr != nil {
		return "", false, false, "", 0, eerr
	}
	if _, uerr := s.store.Writer().ExecContext(ctx, `
		INSERT INTO incident_fingerprints(job_id, last_fingerprint, last_severity, cooldown_sec, last_alerted_at, rolling_session_id)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			last_fingerprint = excluded.last_fingerprint,
			last_severity = excluded.last_severity,
			cooldown_sec = excluded.cooldown_sec,
			last_alerted_at = excluded.last_alerted_at,
			rolling_session_id = excluded.rolling_session_id;`,
		jobID, fingerprint, severity, cooldownSec, nowUnix, rollingSID,
	); uerr != nil {
		return "", false, false, "", 0, uerr
	}
	payloadBytes, merr := json.Marshal(map[string]any{
		"job_id":      jobID,
		"fingerprint": fingerprint,
		"severity":    severity,
		"summary":     summary,
	})
	if merr != nil {
		return "", false, false, "", 0, merr
	}
	tier := 2
	if severity >= 2 {
		tier = 1
	}
	if s.outbox != nil {
		sidCopy := rollingSID
		if _, _, oerr := s.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     fmt.Sprintf("job:%s:%s:%d", jobID, fingerprint, nowUnix),
			ExternalUpsertKey: "job:" + jobID,
			Tier:              tier,
			SessionID:         &sidCopy,
			PayloadJSON:       string(payloadBytes),
		}); oerr != nil {
			return "", false, false, "", 0, oerr
		}
	} else {
		if _, oerr := s.store.Writer().ExecContext(ctx, `
			INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json, delivered_mask, resolved_at)
			VALUES (?, ?, ?, ?, ?, 0, NULL)
			ON CONFLICT(event_dedup_key) DO NOTHING;`,
			fmt.Sprintf("job:%s:%s:%d", jobID, fingerprint, nowUnix), "job:"+jobID, tier, rollingSID, string(payloadBytes),
		); oerr != nil {
			return "", false, false, "", 0, oerr
		}
	}
	return "alerted", true, false, rollingSID, 0, nil
}

func (s *Server) resolveIncidentChatBinding() (engineID, modelID, profID, effort string, ok bool) {
	b, _, _, _, effOK := s.EffectiveFeatureBinding(config.FeatureSlotChat)
	if !effOK {
		b, effOK = s.findRoleBinding(string(config.RoleImplementer))
	}
	if !effOK {
		return "", "", "", "", false
	}
	engineID = b.Engine
	modelID = b.Model
	profID = b.BehaviorProfile
	effort = strings.TrimSpace(b.DefaultEffort)
	if effort == "" {
		effort = s.resolveDefaultEffort(engineID, modelID, &b)
	}
	return engineID, modelID, profID, effort, true
}

func (s *Server) createRollingIncidentSession(ctx context.Context, jobID string, projectID *string, nowUnix int64) (string, error) {
	sid := ulid.Make().String()
	roleID := string(config.RoleImplementer)
	engineID := "default"
	modelID := "default"
	profID := "default"
	effort := ""
	if eng, mod, prof, eff, ok := s.resolveIncidentChatBinding(); ok {
		engineID = eng
		modelID = mod
		profID = prof
		effort = eff
	}
	var primaryPtr *string
	wt := s.scratchDirForSession(sid)
	if projectID != nil && *projectID != "" {
		v := *projectID
		primaryPtr = &v
		if pc, ok := s.projectConfigByID(v); ok && pc.RootPath != "" {
			wt = pc.RootPath
		}
	} else {
		if merr := os.MkdirAll(wt, 0o700); merr != nil {
			return "", fmt.Errorf("server: mkdir incident scratch: %w", merr)
		}
	}
	if err := s.store.InsertSession(ctx, db.SessionRecord{
		ID:                sid,
		PrimaryProjectID:  primaryPtr,
		Title:             "Ops: " + jobID,
		Source:            "incident",
		TaskKind:          "ops",
		Mode:              "ask_plan",
		WorktreePath:      wt,
		RoleID:            roleID,
		EngineID:          engineID,
		ModelID:           modelID,
		Effort:            effort,
		BehaviorProfileID: profID,
		AttentionState:    "idle",
		UpdatedAt:         nowUnix,
	}); err != nil {
		return "", err
	}
	return sid, nil
}

func (s *Server) handleIngestIncident(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JobID       string  `json:"job_id"`
		Fingerprint string  `json:"fingerprint"`
		Severity    *int    `json:"severity"`
		Summary     string  `json:"summary"`
		ProjectID   *string `json:"project_id"`
		CooldownSec int64   `json:"cooldown_sec"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	jobID := strings.TrimSpace(req.JobID)
	if jobID == "" || req.Severity == nil || *req.Severity < 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "job_id and non-negative severity are required")
		return
	}
	if req.ProjectID != nil && strings.TrimSpace(*req.ProjectID) != "" {
		pid := strings.TrimSpace(*req.ProjectID)
		if _, ok := s.projectConfigByID(pid); !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown project_id %q", pid))
			return
		}
		req.ProjectID = &pid
	}
	status, alerted, dedup, rollingSID, resolved, err := s.ingestIncident(
		r.Context(), jobID, strings.TrimSpace(req.Fingerprint), strings.TrimSpace(req.Summary),
		*req.Severity, req.ProjectID, req.CooldownSec,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":             status,
		"job_id":             jobID,
		"alerted":            alerted,
		"deduplicated":       dedup,
		"rolling_session_id": rollingSID,
		"resolved_outbox":    resolved,
	})
}

func (s *Server) handleUndoFact(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sha := r.PathValue("sha")
	var req struct {
		ProjectID    string `json:"project_id"`
		WorktreePath string `json:"worktree_path"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}

	if strings.HasPrefix(sha, "global:") {
		if err := knowledge.UndoGlobalFact(ctx, s.cfg.KnowledgeDir, sha, s.clock); err != nil {
			switch {
			case errors.Is(err, knowledge.ErrFactUndoTooOld), errors.Is(err, knowledge.ErrFactUndoScopeViolation):
				writeJSONError(w, http.StatusBadRequest, "fact_undo_rejected", err.Error())
			case errors.Is(err, knowledge.ErrFactUndoNotFound):
				writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, "fact_undo_error", err.Error())
			}
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"reverted":   true,
			"sha":        sha,
			"project_id": "global",
		})
		return
	}

	wt := ""
	if strings.TrimSpace(req.ProjectID) != "" {
		pc, ok := s.projectConfigByID(strings.TrimSpace(req.ProjectID))
		if !ok {
			writeJSONError(w, http.StatusNotFound, "not_found", "project not found")
			return
		}
		wt = pc.RootPath
	} else if strings.TrimSpace(req.WorktreePath) != "" {
		cand := filepath.Clean(req.WorktreePath)
		if !s.isAllowedRepoPath(cand) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "worktree_path must match a configured project or managed worktree")
			return
		}
		evalCand, err := filepath.EvalSymlinks(cand)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "worktree_path does not exist or cannot be resolved")
			return
		}
		wt = evalCand
	} else {
		if _, projList, perr := s.loadProjectMap(ctx); perr != nil {
			s.reportErr(perr)
		} else {
			for _, pv := range projList {
				if strings.TrimSpace(pv.RootPath) != "" {
					wt = pv.RootPath
					break
				}
			}
		}
		if wt == "" {
			deleted, derr := s.store.LoadDeletedProjectIDs(ctx)
			if derr != nil {
				s.reportErr(derr)
			} else {
				for _, pc := range s.cfg.Projects {
					if deleted[strings.TrimSpace(pc.ID)] {
						continue
					}
					if strings.TrimSpace(pc.RootPath) != "" {
						wt = pc.RootPath
						break
					}
				}
			}
		}
		if wt == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "project_id or worktree_path is required")
			return
		}
	}

	if err := knowledge.UndoFactCommit(ctx, wt, sha, s.clock); err != nil {
		switch {
		case errors.Is(err, knowledge.ErrFactUndoConflict):
			writeJSONError(w, http.StatusConflict, "fact_undo_conflict", err.Error())
		case errors.Is(err, knowledge.ErrFactUndoTooOld), errors.Is(err, knowledge.ErrFactUndoScopeViolation):
			writeJSONError(w, http.StatusBadRequest, "fact_undo_rejected", err.Error())
		default:
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"reverted": true,
		"sha":      sha,
	})
}

func (s *Server) handleMountTrialSkill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		SkillName string `json:"skill_name"`
		SrcDir    string `json:"src_dir"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if _, ok := s.requireSession(r.Context(), w, req.SessionID); !ok {
		return
	}
	mountedPath, err := knowledge.MountTrialSkill(s.cfg.RuntimeDir, req.SessionID, req.SkillName, req.SrcDir)
	if err != nil {
		switch {
		case errors.Is(err, knowledge.ErrInvalidTrialInput), errors.Is(err, knowledge.ErrSecretMarkerFound):
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_trial_skill", err.Error())
		default:
			writeJSONError(w, http.StatusBadRequest, "trial_mount_error", err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"session_id":   req.SessionID,
		"skill_name":   req.SkillName,
		"mounted_path": mountedPath,
	})
}
