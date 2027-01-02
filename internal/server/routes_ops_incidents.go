package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/oklog/ulid/v2"
)

func (s *Server) registerOpsRoutes() {
	s.mux.HandleFunc("GET /api/v1/ops", s.handleGetOps)
	s.mux.HandleFunc("POST /api/v1/ops/gc", s.handleOpsGC)
	s.mux.HandleFunc("POST /api/v1/ops/reflect", s.handleOpsReflect)
	s.mux.HandleFunc("POST /api/v1/ops/consolidate", s.handleOpsConsolidate)
	s.mux.HandleFunc("GET /api/v1/ops/consolidate/status", s.handleOpsConsolidateStatus)
	s.mux.HandleFunc("GET /api/v1/ops/knowledge-items", s.handleListKnowledgeItems)
	s.mux.HandleFunc("POST /api/v1/ops/knowledge-items/{id}/pin", s.handlePinKnowledgeItem)
	s.mux.HandleFunc("POST /api/v1/ops/knowledge-items/{id}/archive", s.handleArchiveKnowledgeItem)
	s.mux.HandleFunc("POST /api/v1/ops/knowledge-items/{id}/restore", s.handleRestoreKnowledgeItem)
	s.mux.HandleFunc("GET /api/v1/ops/macros", s.handleListMacros)
	s.mux.HandleFunc("POST /api/v1/ops/macros/{id}/pin", s.handlePinMacro)
	s.mux.HandleFunc("POST /api/v1/ops/macros/{id}/archive", s.handleArchiveMacro)
	s.mux.HandleFunc("POST /api/v1/ops/macros/{id}/restore", s.handleRestoreMacro)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/review", s.handleSessionReview)
	s.mux.HandleFunc("POST /api/v1/proposals/{id}/approve", s.handleApproveProposal)
	s.mux.HandleFunc("POST /api/v1/proposals/{id}/reject", s.handleRejectProposal)
	s.mux.HandleFunc("PATCH /api/v1/proposals/{id}", s.handlePatchProposal)
	s.mux.HandleFunc("POST /api/v1/incidents/ingest", s.handleIngestIncident)
	s.mux.HandleFunc("POST /api/v1/incidents/{job_id}/resolve", s.handleResolveIncident)
	s.mux.HandleFunc("POST /api/v1/facts/{sha}/undo", s.handleUndoFact)
	s.mux.HandleFunc("POST /api/v1/skills/trial", s.handleMountTrialSkill)

	s.mux.HandleFunc("GET /api/v1/profiles", s.handleListProfiles)
	s.mux.HandleFunc("PATCH /api/v1/profiles/{id}", s.handlePatchProfile)
	s.mux.HandleFunc("DELETE /api/v1/profiles/{id}/override", s.handleDeleteProfileOverride)

	s.mux.HandleFunc("GET /api/v1/tasks", s.handleListTasks)
	s.mux.HandleFunc("PATCH /api/v1/tasks/{id}", s.handlePatchTask)
	s.mux.HandleFunc("DELETE /api/v1/tasks/{id}/override", s.handleDeleteTaskOverride)
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/run", s.handleRunTask)

	s.mux.HandleFunc("GET /api/v1/knowledge", s.handleGetKnowledge)
	s.mux.HandleFunc("POST /api/v1/knowledge/facts", s.handlePostKnowledgeFact)
	s.mux.HandleFunc("DELETE /api/v1/knowledge/global-facts/{id}", s.handleDeleteGlobalFact)
	s.mux.HandleFunc("PUT /api/v1/knowledge/owner-profile", s.handlePutOwnerProfile)
	s.mux.HandleFunc("PUT /api/v1/knowledge/rules/{name}", s.handlePutKnowledgeRule)
	s.mux.HandleFunc("DELETE /api/v1/knowledge/rules/{name}", s.handleDeleteKnowledgeRule)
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
	ReadOnly             bool     `json:"read_only,omitempty"`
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
		readOnly := false
		if entry.BehaviorProfile != "" {
			if prof, ok := bundle.Profiles[entry.BehaviorProfile]; ok {
				readOnly = prof.EditStrategy.Mode == "read_only"
			} else if effProf := s.EffectiveProfile(entry.BehaviorProfile, entry.Engine, entry.Model); effProf.EditStrategy.Mode == "read_only" {
				readOnly = true
			}
		} else if effProf := s.EffectiveProfile("", entry.Engine, entry.Model); effProf.EditStrategy.Mode == "read_only" {
			readOnly = true
		}
		out = append(out, modelCatalogItemView{
			ModelID:              entry.Model,
			DisplayName:          displayName,
			EngineID:             entry.Engine,
			BehaviorProfileID:    entry.BehaviorProfile,
			Efforts:              efforts,
			DefaultEffort:        entry.DefaultEffort,
			SupportsMidTurnSteer: supportsSteer,
			Vision:               vision,
			ReadOnly:             readOnly,
		})
	}
	return out
}

func (s *Server) queryIncidents(ctx context.Context) ([]incidentView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT job_id, last_fingerprint, last_severity, cooldown_sec, last_alerted_at, rolling_session_id
		FROM incident_fingerprints
		ORDER BY COALESCE(last_alerted_at, 0) DESC, job_id ASC;`,
	)
	if err != nil {
		return nil, err
	}
	incidents := []incidentView{}
	for rows.Next() {
		var iv incidentView
		var fp, roll sql.NullString
		var lastAlert sql.NullInt64
		if serr := rows.Scan(&iv.JobID, &fp, &iv.LastSeverity, &iv.CooldownSec, &lastAlert, &roll); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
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
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	return incidents, nil
}

func (s *Server) buildRoleAudits() map[string]acp.EngineAuditReport {
	audits := make(map[string]acp.EngineAuditReport)
	for role, binding := range s.bundle.Routing.Roles {
		if eng, ok := s.bundle.Engines.Engines[binding.Engine]; ok {
			if prof, pok := s.EffectiveProfileByID(binding.BehaviorProfile); pok {
				audits[string(role)] = acp.AuditEnginePassthrough(eng, prof)
			}
		}
	}
	return audits
}

func (s *Server) buildEffectiveOverrideViews(bundle *config.Bundle, curSettings config.UserSettings) map[string]effectiveOverrideView {
	if bundle == nil {
		b := s.effectiveBundle()
		bundle = &b
	}
	effectiveOverrides := make(map[string]effectiveOverrideView)
	for _, slot := range config.AllFeatureSlots {
		eff, _, overridden, _, ok := config.ResolveFeatureBinding(bundle, curSettings, slot)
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
	return effectiveOverrides
}

func (s *Server) handleGetOps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	incidents, err := s.queryIncidents(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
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
	effProfiles := s.EffectiveProfilesMap()
	effBundle := s.effectiveBundleWith(effProfiles)
	audits := s.buildRoleAudits()
	curSettings, _ := s.CurrentSettings()
	effectiveOverrides := s.buildEffectiveOverrideViews(&effBundle, curSettings)

	stale := s.cfg.StaleTerms
	if stale == nil {
		stale = []string{}
	}
	gf := s.cfg.GrandfatheredSkills
	if gf == nil {
		gf = []string{}
	}
	jobs := s.buildScheduledJobViews(incidents)

	s.writeJSON(w, http.StatusOK, map[string]any{
		"incidents":           incidents,
		"reversible_facts":    facts,
		"knowledge_proposals": proposals,
		"scheduled_jobs":      jobs,
		"quota_buckets":       s.quotaBucketsTelemetry(ctx),
		"engine_inspector": map[string]any{
			"engines":             s.bundle.Engines.Engines,
			"routing":             s.bundle.Routing,
			"profiles":            effProfiles,
			"audits":              audits,
			"available_models":    s.availableModelViews(&effBundle),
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

	prof := s.EffectiveProfile(row.BehaviorProfileID, row.EngineID, row.ModelID)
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

	completedReviewRunID, completedReviewFP := s.completedReviewSwarmReuse(ctx, row.ID, row.WorktreePath)
	// Capture the same base-"" (HEAD) worktree delta snapshot the review swarm stamped its
	// digest fingerprint with, so Stage B2 cross-run dedup can compare fingerprints.
	var deltaSnap *ship.WorktreeDeltaSnapshot
	if wt := strings.TrimSpace(row.WorktreePath); wt != "" {
		if snap, serr := ship.CaptureWorktreeDeltaSnapshot(ctx, wt, ""); serr == nil && snap != nil {
			deltaSnap = snap
		}
	}
	primaryPID := ""
	if row.PrimaryProjectID != nil {
		primaryPID = strings.TrimSpace(*row.PrimaryProjectID)
	}
	pol := s.ResolveSessionSwarmReviewPolicyForProject(row.ID, primaryPID)
	res, err := s.gateRunner.Run(ctx, gate.GateRunRequest{
		SessionID:                  row.ID,
		TurnSeq:                    max(row.TurnCount, 1),
		WorktreePath:               row.WorktreePath,
		RepoConfig:                 repoCfg,
		Profile:                    prof,
		PolicyContext:              &pctx,
		ChangedFiles:               changedFiles,
		ChangedLines:               changedLines,
		DeltaSnapshot:              deltaSnap,
		CompletedReviewSwarmRunID:  completedReviewRunID,
		CompletedReviewFingerprint: completedReviewFP,
		ImplSwarmReviewRounds:      &pol.ImplRounds,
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

// reflectEmptyReadRoot returns an isolated, empty directory that is safe to expose as the
// read-only worktree root of a reflect critic session when no KnowledgeDir is configured.
// Falling back to DataDir would expose <dataDir>/credentials and <dataDir>/db as readable
// roots, so the fallback stays under RuntimeDir (or os.TempDir() as a last resort).
func (s *Server) reflectEmptyReadRoot() string {
	base := strings.TrimSpace(s.cfg.RuntimeDir)
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "reflect-empty")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		dir = filepath.Join(os.TempDir(), "ace-reflect-empty")
		if merr := os.MkdirAll(dir, 0o700); merr != nil {
			return ""
		}
	}
	return dir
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
				revProf, pok := s.EffectiveProfileByID(revBinding.BehaviorProfile)
				if !pok {
					revProf = s.EffectiveProfile(revBinding.BehaviorProfile, revBinding.Engine, revBinding.Model)
					pok = revProf.ProfileID != ""
				}
				if pok {
					aceBin := s.resolveACEBinary()
					worktreePath := strings.TrimSpace(s.cfg.KnowledgeDir)
					if worktreePath == "" {
						worktreePath = s.reflectEmptyReadRoot()
					}
					critic = &gate.ACPReviewer{
						Manager:             s.acp,
						MCP:                 s.mcp,
						FeatureSlot:         config.FeatureSlotReflect,
						FallbackFeatureSlot: config.FeatureSlotReview,
						BundleProvider: func() *config.Bundle {
							b := s.effectiveBundle()
							return &b
						},
						SettingsProvider: func() config.UserSettings {
							st, _ := s.CurrentSettings()
							return st
						},
						StaticPrefixBuilder: func(profile config.ModelBehaviorProfile, _, _ string) string {
							return strings.TrimSpace(profile.PromptOverlay.StaticPrefixAddendum)
						},
						BaseCfg: acp.SessionConfig{
							EngineID:     revBinding.Engine,
							EngineSpec:   engSpec,
							ModelID:      revBinding.Model,
							Effort:       s.resolveDefaultEffort(revBinding.Engine, revBinding.Model, &revBinding),
							RoleID:       config.RoleReviewer,
							Profile:      revProf,
							StaticPrefix: strings.TrimSpace(revProf.PromptOverlay.StaticPrefixAddendum),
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

func (s *Server) resolveProjectRootForGate(_ context.Context, projectID string) (string, error) {
	if pc, ok := s.projectConfigByID(projectID); ok {
		return strings.TrimSpace(pc.RootPath), nil
	}
	return "", nil
}

func (s *Server) applyProposalDeps() gate.ApplyProposalDeps {
	return gate.ApplyProposalDeps{
		Store:             s.store,
		KnowledgeDir:      s.cfg.KnowledgeDir,
		ConfigDir:         s.configDir,
		LinterOptions:     s.knowledgeLinterOptions(),
		Clock:             s.clock,
		ProjectRootLookup: s.resolveProjectRootForGate,
	}
}

func (s *Server) handleApproveProposal(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	ctx := r.Context()
	if ctx.Err() != nil {
		writeJSONError(w, http.StatusRequestTimeout, "request_canceled", ctx.Err().Error())
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))

	applyCtx, applyCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer applyCancel()

	s.knowledgeMu.Lock()
	res, err := gate.ApplyApprovedProposal(applyCtx, s.applyProposalDeps(), id, "human", false)
	s.knowledgeMu.Unlock()
	if err != nil {
		switch {
		case errors.Is(err, db.ErrProposalNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, db.ErrProposalAlreadyResolved):
			writeJSONError(w, http.StatusConflict, "proposal_already_resolved", err.Error())
		case errors.Is(err, gate.ErrProposalLintFailed):
			writeJSONError(w, http.StatusUnprocessableEntity, "proposal_lint_failed", err.Error())
		case errors.Is(err, db.ErrInvalidProposal):
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", err.Error())
		case errors.Is(err, gate.ErrProposalApplyNotAllowed):
			writeJSONError(w, http.StatusUnprocessableEntity, "proposal_apply_not_allowed", err.Error())
		case errors.Is(err, knowledge.ErrKnowledgeDirUnset),
			errors.Is(err, knowledge.ErrInvalidRuleName),
			errors.Is(err, knowledge.ErrSymlinkRejected),
			errors.Is(err, knowledge.ErrInvalidFactEntry),
			errors.Is(err, knowledge.ErrKnowledgeBudgetExceeded),
			errors.Is(err, knowledge.ErrStaleTermFound),
			errors.Is(err, knowledge.ErrSecretMarkerFound),
			errors.Is(err, knowledge.ErrTempPathFound),
			errors.Is(err, knowledge.ErrBrokenMarkdownLink),
			errors.Is(err, knowledge.ErrVendorSkillWritable),
			errors.Is(err, glob.ErrInvalidGlob):
			writeKnowledgeError(w, err)
		default:
			writeJSONError(w, http.StatusInternalServerError, "proposal_apply_error", err.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusOK, res.Proposal)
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

func (s *Server) pruneCheckpointsWithRetention(ctx context.Context, retentionSec int64) (int, error) {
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
		pruned, gerr := s.checkpoints.GCRefsWithRetention(ctx, repoPath, t.sessionID, retentionSec)
		if gerr != nil {
			s.reportErr(gerr)
			continue
		}
		prunedTotal += len(pruned)
	}

	// Difference-set orphan checkpoint ref sweep: enumerate every ref under refs/ace/cp/
	// once per deduplicated git repository (via git rev-parse --git-common-dir) across all
	// registered projects and live worktrees, skipping any ref present in checkpoints.
	activeRefs := make(map[string]struct{})
	cpRows, cpErr := s.store.Reader().QueryContext(ctx, `SELECT session_id, turn_seq FROM checkpoints;`)
	if cpErr != nil {
		return prunedTotal, cpErr
	}
	for cpRows.Next() {
		var sid string
		var turnSeq int
		if serr := cpRows.Scan(&sid, &turnSeq); serr != nil {
			cerr := cpRows.Close()
			return prunedTotal, errors.Join(serr, cerr)
		}
		if strings.TrimSpace(sid) != "" {
			activeRefs[ship.CheckpointRefName(sid, turnSeq)] = struct{}{}
		}
	}
	if rerr := cpRows.Err(); rerr != nil {
		cerr := cpRows.Close()
		return prunedTotal, errors.Join(rerr, cerr)
	}
	if cerr := cpRows.Close(); cerr != nil {
		return prunedTotal, cerr
	}

	seenCommon := make(map[string]bool)
	sweepOrphanRefs := func(rawDir string) {
		cand := strings.TrimSpace(rawDir)
		if cand == "" {
			return
		}
		st, stErr := os.Stat(cand)
		if stErr != nil || !st.IsDir() {
			return
		}
		commonDir, rerr := gitlock.ResolveGitCommonDir(ctx, cand)
		if rerr != nil || strings.TrimSpace(commonDir) == "" {
			return
		}
		canon := filepath.Clean(commonDir)
		if eval, eerr := filepath.EvalSymlinks(canon); eerr == nil && eval != "" {
			canon = filepath.Clean(eval)
		}
		if seenCommon[canon] {
			return
		}
		seenCommon[canon] = true
		orphanPruned, gerr := s.checkpoints.GCOrphanRefs(ctx, cand, activeRefs, retentionSec)
		if gerr != nil {
			if !errors.Is(gerr, context.Canceled) {
				s.reportErr(gerr)
			}
			return
		}
		prunedTotal += len(orphanPruned)
	}

	for _, t := range targets {
		sweepOrphanRefs(t.worktree)
		sweepOrphanRefs(t.projectRoot)
	}
	if projectRoots, prErr := listProjectRoots(ctx, s.store); prErr != nil {
		if !errors.Is(prErr, context.Canceled) {
			s.reportErr(fmt.Errorf("server: list project roots for orphan checkpoint GC: %w", prErr))
		}
	} else {
		for _, rp := range projectRoots {
			sweepOrphanRefs(rp)
		}
	}
	for _, pc := range s.cfg.Projects {
		sweepOrphanRefs(pc.RootPath)
	}
	if liveWTs, wtErr := s.store.ListLiveWorktreePaths(ctx); wtErr != nil {
		if !errors.Is(wtErr, context.Canceled) {
			s.reportErr(fmt.Errorf("server: list live worktrees for orphan checkpoint GC: %w", wtErr))
		}
	} else {
		for _, wt := range liveWTs {
			sweepOrphanRefs(wt)
		}
	}

	return prunedTotal, nil
}

func resolveGoBuildCacheDir() string {
	if v := strings.TrimSpace(os.Getenv("GOCACHE")); v != "" {
		if strings.EqualFold(v, "off") {
			return ""
		}
		return filepath.Clean(v)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "go-build")
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return filepath.Join(filepath.Clean(home), ".cache", "go-build")
	}
	return ""
}

// StorageGCReport summarizes reclaimed storage items across blobs, checkpoints, caches,
// orphaned directories, resolved outbox rows, and FTS5/WAL maintenance.
type StorageGCReport struct {
	BlobsDeleted        int   `json:"blobs_deleted"`
	StaleUploadsDeleted int   `json:"stale_uploads_deleted"`
	OrphanBlobsDeleted  int   `json:"orphan_blobs_deleted"`
	OrphanBlobsBytes    int64 `json:"orphan_blobs_bytes"`
	CheckpointsPruned   int   `json:"checkpoints_pruned"`
	FTSRebuilt          bool  `json:"fts_rebuilt"`
	OutboxPruned        int64 `json:"outbox_pruned"`
	GoCachePrunedFiles  int   `json:"gocache_pruned_files"`
	GoCachePrunedBytes  int64 `json:"gocache_pruned_bytes"`
	CachePrunedFiles    int   `json:"cache_pruned_files"`
	CachePrunedBytes    int64 `json:"cache_pruned_bytes"`
	OrphanDirsPruned    int   `json:"orphan_dirs_pruned"`
	OrphanDirsBytes     int64 `json:"orphan_dirs_bytes"`
}

func (s *Server) pruneConfiguredCacheDirs(goCacheDir string, maxAge time.Duration, now time.Time) (int, int64) {
	if len(s.cfg.CachePruneDirs) == 0 || maxAge <= 0 {
		return 0, 0
	}
	seen := make(map[string]bool)
	if goCacheDir != "" {
		seen[filepath.Clean(goCacheDir)] = true
	}

	var totalFiles int
	var totalBytes int64
	for _, rawDir := range s.cfg.CachePruneDirs {
		expanded := procutil.ExpandHomePath(rawDir)
		if expanded == "" || seen[expanded] {
			continue
		}
		if blocked, _ := config.IsProtectedCachePrunePath(&s.cfg, expanded); blocked {
			continue
		}
		if procutil.IsUnsafeCachePruneRoot(expanded) {
			continue
		}
		seen[expanded] = true
		pf, pb, perr := procutil.PruneCacheDir(expanded, maxAge, now)
		if perr != nil && !errors.Is(perr, os.ErrNotExist) {
			s.reportErr(fmt.Errorf("server: prune cache dir %s: %w", expanded, perr))
		}
		totalFiles += pf
		totalBytes += pb
	}
	return totalFiles, totalBytes
}

func listProjectRoots(ctx context.Context, store *db.Store) (map[string]string, error) {
	if store == nil {
		return nil, nil
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT id, root_path FROM projects;`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for rows.Next() {
		var id, rootPath string
		if serr := rows.Scan(&id, &rootPath); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if strings.TrimSpace(id) != "" && strings.TrimSpace(rootPath) != "" {
			out[strings.TrimSpace(id)] = strings.TrimSpace(rootPath)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	return out, nil
}

func resolveGitRepoAndCommonDir(ctx context.Context, repoHint, cand string) (repoDir, commonDir string) {
	tryDir := func(dir string) (string, string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return "", ""
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return "", ""
		}
		absDir = filepath.Clean(absDir)
		cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-common-dir")
		cmd.Dir = absDir
		out, err := cmd.Output()
		if err != nil {
			return "", ""
		}
		common := strings.TrimSpace(string(out))
		if common == "" {
			return "", ""
		}
		if !filepath.IsAbs(common) {
			common = filepath.Join(absDir, common)
		}
		return absDir, filepath.Clean(common)
	}
	if rd, cd := tryDir(repoHint); rd != "" && cd != "" && rd != cand {
		return rd, cd
	}
	if _, cd := tryDir(cand); cd != "" {
		parent := filepath.Clean(filepath.Dir(cd))
		if parent != "" && parent != cand {
			if rd, cd2 := tryDir(parent); rd != "" && cd2 != "" && rd != cand {
				return rd, cd2
			}
		}
	}
	return "", ""
}

// PruneOrphanManagedWorktrees removes expired managed git worktree directories under
// <worktreesRoot>/<project_id>/<entry> that are not referenced by any live session or
// flow node in SQLite, using git worktree remove --force under the repository ref lock.
func PruneOrphanManagedWorktrees(
	ctx context.Context,
	worktreesRoot string,
	liveWorktrees []string,
	projectRoots map[string]string,
	maxAge time.Duration,
	now time.Time,
) (int, int64, error) {
	worktreesRoot = strings.TrimSpace(worktreesRoot)
	if worktreesRoot == "" || maxAge <= 0 {
		return 0, 0, nil
	}
	absRoot, err := filepath.Abs(worktreesRoot)
	if err != nil {
		return 0, 0, fmt.Errorf("server: abs worktrees root %s: %w", worktreesRoot, err)
	}
	absRoot = filepath.Clean(absRoot)
	st, err := os.Lstat(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("server: lstat worktrees root %s: %w", absRoot, err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return 0, 0, nil
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("server: eval symlinks worktrees root %s: %w", absRoot, err)
	}
	realRoot = filepath.Clean(realRoot)

	liveSet := make(map[string]bool, len(liveWorktrees)*2)
	liveList := make([]string, 0, len(liveWorktrees)*2)
	for _, wt := range liveWorktrees {
		wt = strings.TrimSpace(wt)
		if wt == "" {
			continue
		}
		if ap, aerr := filepath.Abs(wt); aerr == nil {
			ap = filepath.Clean(ap)
			if !liveSet[ap] {
				liveSet[ap] = true
				liveList = append(liveList, ap)
			}
			if rp, rerr := filepath.EvalSymlinks(ap); rerr == nil {
				rp = filepath.Clean(rp)
				if !liveSet[rp] {
					liveSet[rp] = true
					liveList = append(liveList, rp)
				}
			}
		}
	}

	protectedRoots := make(map[string]bool, len(projectRoots)*2)
	for _, rp := range projectRoots {
		rp = strings.TrimSpace(rp)
		if rp == "" {
			continue
		}
		if ap, aerr := filepath.Abs(rp); aerr == nil {
			ap = filepath.Clean(ap)
			protectedRoots[ap] = true
			if eval, eerr := filepath.EvalSymlinks(ap); eerr == nil {
				protectedRoots[filepath.Clean(eval)] = true
			}
		}
	}

	isLiveOrProtected := func(cand, realCand string) bool {
		if liveSet[cand] || liveSet[realCand] || protectedRoots[cand] || protectedRoots[realCand] {
			return true
		}
		candPrefix := cand + string(filepath.Separator)
		realPrefix := realCand + string(filepath.Separator)
		for _, lw := range liveList {
			if strings.HasPrefix(lw, candPrefix) || strings.HasPrefix(lw, realPrefix) {
				return true
			}
		}
		return false
	}

	projEntries, err := os.ReadDir(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("server: read worktrees root %s: %w", absRoot, err)
	}

	var pruned int
	var prunedBytes int64
	var errs []error
	for _, projEntry := range projEntries {
		projName := projEntry.Name()
		if projName == "" || projName == "_scratch" || strings.HasPrefix(projName, ".") {
			continue
		}
		projDir := filepath.Join(absRoot, projName)
		pst, pErr := os.Lstat(projDir)
		if pErr != nil || pst.Mode()&os.ModeSymlink != 0 || !pst.IsDir() {
			continue
		}
		children, cErr := os.ReadDir(projDir)
		if cErr != nil {
			if !errors.Is(cErr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("server: read project worktrees dir %s: %w", projDir, cErr))
			}
			continue
		}
		repoHint := projectRoots[projName]
		for _, child := range children {
			childName := child.Name()
			if childName == "" || strings.HasPrefix(childName, ".") {
				continue
			}
			cand := filepath.Clean(filepath.Join(projDir, childName))
			if cand == absRoot || !strings.HasPrefix(cand, absRoot+string(filepath.Separator)) {
				continue
			}
			cst, cstErr := os.Lstat(cand)
			if cstErr != nil {
				if !errors.Is(cstErr, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("server: lstat worktree candidate %s: %w", cand, cstErr))
				}
				continue
			}
			if cst.Mode()&os.ModeSymlink != 0 || !cst.IsDir() {
				continue
			}
			realCand, rcErr := filepath.EvalSymlinks(cand)
			if rcErr != nil {
				if !errors.Is(rcErr, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("server: eval symlinks worktree %s: %w", cand, rcErr))
				}
				continue
			}
			realCand = filepath.Clean(realCand)
			if realCand == realRoot || !strings.HasPrefix(realCand, realRoot+string(filepath.Separator)) {
				continue
			}
			if isLiveOrProtected(cand, realCand) {
				continue
			}
			newest, size, ageErr := procutil.SubtreeAgeAndBytes(cand)
			if ageErr != nil {
				if !errors.Is(ageErr, os.ErrNotExist) {
					errs = append(errs, fmt.Errorf("server: inspect worktree %s: %w", cand, ageErr))
				}
				continue
			}
			if now.Sub(newest) <= maxAge {
				continue
			}

			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			repoDir, commonDir := resolveGitRepoAndCommonDir(cleanCtx, repoHint, cand)
			var rmErr error
			if repoDir != "" && commonDir != "" {
				rmErr = gitlock.WithRepoRefLock(cleanCtx, commonDir, func() error {
					rmCmd := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", "--", cand)
					rmCmd.Dir = repoDir
					if _, werr := rmCmd.CombinedOutput(); werr != nil {
						if oerr := procutil.RemoveTreeRelaxingPerms(cand); oerr != nil {
							return fmt.Errorf("server: remove orphan worktree %s: %w", cand, oerr)
						}
						pruneCmd := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
						pruneCmd.Dir = repoDir
						if pout, perr := pruneCmd.CombinedOutput(); perr != nil {
							return fmt.Errorf("server: git worktree prune %s: %w: %s", repoDir, perr, strings.TrimSpace(string(pout)))
						}
					}
					return nil
				})
			} else {
				rmErr = procutil.RemoveTreeRelaxingPerms(cand)
			}
			cancel()
			if rmErr != nil {
				errs = append(errs, rmErr)
				continue
			}
			pruned++
			prunedBytes += size
		}
		if rem, rerr := os.ReadDir(projDir); rerr == nil && len(rem) == 0 {
			if rmErr := os.Remove(projDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("server: remove empty project worktrees dir %s: %w", projDir, rmErr))
			}
		}
	}
	return pruned, prunedBytes, errors.Join(errs...)
}

func (s *Server) pruneOrphanStorageDirs(ctx context.Context, maxAge time.Duration, now time.Time) (int, int64) {
	if s.store == nil || maxAge <= 0 {
		return 0, 0
	}
	liveSessionIDs, err := s.store.ListLiveSessionIDs(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.reportErr(fmt.Errorf("server: list live sessions for orphan prune: %w", err))
		}
		return 0, 0
	}
	liveSessionNames := make(map[string]bool, len(liveSessionIDs)*2)
	for sid := range liveSessionIDs {
		liveSessionNames[sid] = true
		liveSessionNames[acp.SanitizeSessionID(sid)] = true
	}

	var totalDirs int
	var totalBytes int64
	pruneRoot := func(root string, live map[string]bool) {
		if strings.TrimSpace(root) == "" {
			return
		}
		n, b, perr := procutil.PruneOrphanSubdirs(root, live, maxAge, now)
		if perr != nil && !errors.Is(perr, os.ErrNotExist) {
			s.reportErr(fmt.Errorf("server: prune orphan dirs under %s: %w", root, perr))
		}
		totalDirs += n
		totalBytes += b
	}

	if dd := strings.TrimSpace(s.cfg.DataDir); dd != "" {
		pruneRoot(filepath.Join(dd, "scratch"), liveSessionNames)
		flowScratchRoot := filepath.Join(dd, "worktrees", "_scratch")
		liveWTs, werr := s.store.ListLiveWorktreePaths(ctx)
		if werr != nil {
			if !errors.Is(werr, context.Canceled) {
				s.reportErr(fmt.Errorf("server: list live worktrees for orphan prune: %w", werr))
			}
		} else {
			cleanFlowScratch := filepath.Clean(flowScratchRoot)
			liveFlowScratch := make(map[string]bool)
			for _, wt := range liveWTs {
				cleanWT := filepath.Clean(wt)
				if strings.HasPrefix(cleanWT, cleanFlowScratch+string(filepath.Separator)) {
					rel, rerr := filepath.Rel(cleanFlowScratch, cleanWT)
					if rerr == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
						first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
						if first != "" {
							liveFlowScratch[first] = true
						}
					}
				}
			}
			pruneRoot(flowScratchRoot, liveFlowScratch)
			projectRoots, prErr := listProjectRoots(ctx, s.store)
			if prErr != nil && !errors.Is(prErr, context.Canceled) {
				s.reportErr(fmt.Errorf("server: list project roots for orphan worktree prune: %w", prErr))
			}
			wtN, wtB, wtErr := PruneOrphanManagedWorktrees(ctx, filepath.Join(dd, "worktrees"), liveWTs, projectRoots, maxAge, now)
			if wtErr != nil && !errors.Is(wtErr, os.ErrNotExist) {
				s.reportErr(fmt.Errorf("server: prune orphan managed worktrees: %w", wtErr))
			}
			totalDirs += wtN
			totalBytes += wtB
		}
	}
	if rd := strings.TrimSpace(s.cfg.RuntimeDir); rd != "" {
		pruneRoot(filepath.Join(rd, "add-dirs"), liveSessionNames)
		pruneRoot(filepath.Join(rd, "ephemeral"), liveSessionNames)
	}
	return totalDirs, totalBytes
}

// RunStorageGC executes CAS blob GC, stale upload & orphan blob sweep, checkpoint ref GC,
// optional FTS5 rebuild, resolved outbox pruning, Go & configured cache directory pruning,
// orphan scratch/runtime cleanup, and SQLite WAL checkpoint using live UserSettings.
func (s *Server) RunStorageGC(ctx context.Context, rebuildFTS bool) (StorageGCReport, error) {
	releaseGC, err := s.acquireGCLock(ctx)
	if err != nil {
		return StorageGCReport{}, err
	}
	defer releaseGC()

	now := s.clock.Now()
	nowUnix := now.Unix()
	curSettings, _ := s.CurrentSettings()

	blobGraceSec := config.EffectiveBlobGCGraceSec(curSettings)
	cpRetentionSec := config.EffectiveCheckpointRetentionSec(curSettings, s.cfg.Ship)
	cacheRetention := time.Duration(config.EffectiveCacheRetentionSec(curSettings)) * time.Second

	var rep StorageGCReport
	blobsDeleted, err := s.store.GCUnreferencedBlobs(ctx, nowUnix, blobGraceSec)
	if err != nil {
		return rep, err
	}
	rep.BlobsDeleted = blobsDeleted

	if s.blobs != nil {
		staleDeleted, serr := s.blobs.SweepStaleUploads(blobs.DefaultStaleUploadMaxAge, now)
		if serr != nil && !errors.Is(serr, os.ErrNotExist) {
			s.reportErr(fmt.Errorf("server: sweep stale blob uploads: %w", serr))
		}
		rep.StaleUploadsDeleted = staleDeleted
	}

	orphanDeleted, orphanBytes, oerr := s.store.GCOrphanedBlobFiles(ctx, nowUnix, blobGraceSec)
	if oerr != nil && !errors.Is(oerr, context.Canceled) {
		s.reportErr(fmt.Errorf("server: gc orphaned blob files: %w", oerr))
	}
	rep.OrphanBlobsDeleted = orphanDeleted
	rep.OrphanBlobsBytes = orphanBytes

	checkpointsPruned, err := s.pruneCheckpointsWithRetention(ctx, cpRetentionSec)
	if err != nil {
		return rep, err
	}
	rep.CheckpointsPruned = checkpointsPruned

	if rebuildFTS {
		if err := s.store.RebuildFTS(ctx); err != nil {
			return rep, err
		}
		rep.FTSRebuilt = true
	}

	outboxRetentionSec := blobGraceSec
	if outboxRetentionSec < 7*86400 {
		outboxRetentionSec = 7 * 86400
	}
	if outboxPruned, perr := s.store.PruneResolvedOutbox(ctx, nowUnix-outboxRetentionSec); perr != nil && !errors.Is(perr, context.Canceled) {
		s.reportErr(fmt.Errorf("server: prune resolved outbox: %w", perr))
	} else {
		rep.OutboxPruned = outboxPruned
	}

	goCacheDir := resolveGoBuildCacheDir()
	if goCacheDir != "" {
		prunedFiles, prunedBytes, perr := procutil.PruneGoBuildCache(goCacheDir, cacheRetention, now)
		if perr != nil && !errors.Is(perr, os.ErrNotExist) {
			s.reportErr(fmt.Errorf("server: prune go build cache: %w", perr))
		}
		rep.GoCachePrunedFiles = prunedFiles
		rep.GoCachePrunedBytes = prunedBytes
	}

	rep.CachePrunedFiles, rep.CachePrunedBytes = s.pruneConfiguredCacheDirs(goCacheDir, cacheRetention, now)
	rep.OrphanDirsPruned, rep.OrphanDirsBytes = s.pruneOrphanStorageDirs(ctx, cacheRetention, now)

	if cerr := s.store.CheckpointWAL(ctx); cerr != nil && !errors.Is(cerr, context.Canceled) {
		s.reportErr(fmt.Errorf("server: wal checkpoint: %w", cerr))
	}
	return rep, nil
}

func (s *Server) handleOpsGC(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	rep, err := s.RunStorageGC(r.Context(), true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gc_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, rep)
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

// incidentNotificationKind maps an incident job ID to a coarse notification kind so
// external sinks (webhooks, desktop, push) can route and style alerts without
// hard-coding deployment-specific job IDs.
func incidentNotificationKind(jobID string, severity int) string {
	switch {
	case strings.HasPrefix(jobID, "host-report"):
		return "host_alert"
	case jobID == "forgejo-action-failure":
		return "ci_failure"
	case jobID == "wishlist":
		return "price_watch"
	case strings.HasPrefix(jobID, "morning-brief"):
		return "brief"
	case strings.HasPrefix(jobID, "nix-updates"):
		return "pr_review"
	case severity >= 2:
		return "job_failed"
	default:
		return "cron"
	}
}

// incidentNotificationTitle builds a concise single-line notification title of the
// form "[<job_id>] <first non-empty summary line>", truncated cleanly to 120 runes.
// Callers pass an already secret-scrubbed summary so the title never leaks tokens.
func incidentNotificationTitle(jobID, summary string) string {
	first := ""
	for _, line := range strings.Split(summary, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			first = trimmed
			break
		}
	}
	return procutil.TruncateRunes(fmt.Sprintf("[%s] %s", jobID, first), 120)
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
	scrubbedSummary := procutil.ScrubSecrets(summary)
	notifType := "warn"
	if severity >= 2 {
		notifType = "error"
	}
	payload := map[string]any{
		"type":        notifType,
		"kind":        incidentNotificationKind(jobID, severity),
		"source":      jobID,
		"title":       incidentNotificationTitle(jobID, scrubbedSummary),
		"body":        scrubbedSummary,
		"job_id":      jobID,
		"fingerprint": fingerprint,
		"severity":    severity,
		"summary":     scrubbedSummary,
	}
	if projectID != nil && strings.TrimSpace(*projectID) != "" {
		payload["project_id"] = *projectID
	}
	payloadBytes, merr := json.Marshal(payload)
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
	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	nowUnix := s.clock.Now().Unix()
	if strings.HasPrefix(sha, "global:") {
		matchedItemIDs := s.collectMatchingGlobalFactItemIDs(ctx, sha, nowUnix)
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
		s.recordHarmfulForKnowledgeItems(ctx, matchedItemIDs, nowUnix)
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

	matchedItemIDs := s.collectMatchingProjectFactItemIDs(ctx, wt, sha)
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
	s.recordHarmfulForKnowledgeItems(ctx, matchedItemIDs, nowUnix)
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

type profileBoundModelView struct {
	EngineID    string `json:"engine_id"`
	ModelID     string `json:"model_id"`
	DisplayName string `json:"display_name"`
}

type profileView struct {
	ProfileID      string                           `json:"profile_id"`
	Baseline       config.ModelBehaviorProfile      `json:"baseline"`
	Effective      config.ModelBehaviorProfile      `json:"effective"`
	Overridden     bool                             `json:"overridden"`
	BoundModels    []profileBoundModelView          `json:"bound_models"`
	AssignedRoles  []string                         `json:"assigned_roles"`
	IsBaseTemplate bool                             `json:"is_base_template"`
	Audits         map[string]acp.EngineAuditReport `json:"audits"`
}

type patchPromptOverlay struct {
	StaticPrefixAddendum *string `json:"static_prefix_addendum"`
	DynamicTailReanchor  *string `json:"dynamic_tail_reanchor"`
}

type patchEditStrategy struct {
	Mode                   *string `json:"mode"`
	MaxSingleEditLines     *int    `json:"max_single_edit_lines"`
	BlockShellFileMutation *bool   `json:"block_shell_file_mutation"`
}

type patchToolPreset struct {
	Preset               *string `json:"preset"`
	ToolOutputMaxLines   *int    `json:"tool_output_max_lines"`
	NativeShellDenyFatal *bool   `json:"native_shell_deny_fatal"`
	ShellRTKCompress     *bool   `json:"shell_rtk_compress"`
}

type patchContextPolicy struct {
	PruneAfterTurns      *int  `json:"prune_after_turns"`
	HandoffThresholdPct  *int  `json:"handoff_threshold_pct"`
	ContextWindowTokens  *int  `json:"context_window_tokens"`
	MaxActiveSkills      *int  `json:"max_active_skills"`
	SubtaskPrefixSharing *bool `json:"subtask_prefix_sharing"`
}

type patchEnginePassthrough struct {
	ReasoningTraceMode  *string `json:"reasoning_trace_mode"`
	CacheHintMode       *string `json:"cache_hint_mode"`
	ForceToolChoiceAuto *bool   `json:"force_tool_choice_auto"`
	DisableNativeTools  *bool   `json:"disable_native_tools"`
}

type patchWorkflowPolicy struct {
	RequirePlanAboveFiles    *int      `json:"require_plan_above_files"`
	MaxSameErrorBeforeReplan *int      `json:"max_same_error_before_replan"`
	ReviewStrictness         *string   `json:"review_strictness"`
	Middleware               *[]string `json:"middleware"`
}

type patchProfileRequest struct {
	MatchPatterns     *[]string               `json:"match_patterns"`
	PromptOverlay     *patchPromptOverlay     `json:"prompt_overlay"`
	EditStrategy      *patchEditStrategy      `json:"edit_strategy"`
	ToolPreset        *patchToolPreset        `json:"tool_preset"`
	ContextPolicy     *patchContextPolicy     `json:"context_policy"`
	EnginePassthrough *patchEnginePassthrough `json:"engine_passthrough"`
	WorkflowPolicy    *patchWorkflowPolicy    `json:"workflow_policy"`
}

func (s *Server) middlewareIDSet() map[string]bool {
	mwIDs := make(map[string]bool, len(s.cfg.Middleware))
	for _, mw := range s.cfg.Middleware {
		if id := strings.TrimSpace(mw.ID); id != "" {
			mwIDs[id] = true
		}
	}
	return mwIDs
}

func (s *Server) sortedMiddlewareIDs() []string {
	mwSet := s.middlewareIDSet()
	ids := make([]string, 0, len(mwSet))
	for id := range mwSet {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func profilesEqual(a, b config.ModelBehaviorProfile) bool {
	return a.ProfileID == b.ProfileID &&
		a.Inherits == b.Inherits &&
		slices.Equal(a.MatchPatterns, b.MatchPatterns) &&
		a.PromptOverlay == b.PromptOverlay &&
		a.EditStrategy == b.EditStrategy &&
		a.ToolPreset == b.ToolPreset &&
		a.ContextPolicy == b.ContextPolicy &&
		a.EnginePassthrough == b.EnginePassthrough &&
		a.WorkflowPolicy.RequirePlanAboveFiles == b.WorkflowPolicy.RequirePlanAboveFiles &&
		a.WorkflowPolicy.MaxSameErrorBeforeReplan == b.WorkflowPolicy.MaxSameErrorBeforeReplan &&
		a.WorkflowPolicy.ReviewStrictness == b.WorkflowPolicy.ReviewStrictness &&
		slices.Equal(a.WorkflowPolicy.Middleware, b.WorkflowPolicy.Middleware)
}

func (s *Server) profileWritableBindingReason(effBundle *config.Bundle, profileID string, curSettings config.UserSettings) (string, bool) {
	writableRoles := []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast}
	for _, role := range writableRoles {
		if b, ok := s.bundle.Routing.Roles[role]; ok && b.BehaviorProfile == profileID {
			return "roles." + string(role), true
		}
	}
	for _, m := range s.bundle.Routing.Models {
		if m.BehaviorProfile == profileID {
			return fmt.Sprintf("models(%s/%s)", m.Engine, m.Model), true
		}
	}
	for _, slot := range config.AllFeatureSlots {
		if ov, ok := curSettings.FeatureModels[slot]; ok && strings.TrimSpace(ov.Model) != "" {
			if strings.TrimSpace(ov.BehaviorProfile) == profileID {
				return "feature_models." + slot, true
			}
			if eff, _, overridden, _, resolvedOK := config.ResolveFeatureBinding(effBundle, curSettings, slot); resolvedOK && overridden && eff.BehaviorProfile == profileID {
				return "feature_models." + slot, true
			}
		}
	}
	return "", false
}

func (s *Server) buildProfileView(effBundle *config.Bundle, profileID string, base, eff config.ModelBehaviorProfile, overridden bool, curSettings config.UserSettings, catalog []modelCatalogItemView) profileView {
	boundModels := make([]profileBoundModelView, 0)
	seenModels := make(map[[2]string]bool)
	addBoundModel := func(engineID, modelID, displayName string) {
		if engineID == "" && modelID == "" {
			return
		}
		key := [2]string{engineID, modelID}
		if seenModels[key] {
			return
		}
		seenModels[key] = true
		dn := strings.TrimSpace(displayName)
		if dn == "" {
			if cat, ok := effBundle.FindModelCatalogEntry(engineID, modelID); ok && strings.TrimSpace(cat.DisplayName) != "" {
				dn = strings.TrimSpace(cat.DisplayName)
			} else {
				dn = modelID
			}
		}
		boundModels = append(boundModels, profileBoundModelView{
			EngineID:    engineID,
			ModelID:     modelID,
			DisplayName: dn,
		})
	}

	for _, m := range catalog {
		if m.BehaviorProfileID == profileID {
			addBoundModel(m.EngineID, m.ModelID, m.DisplayName)
		}
	}

	roleKeys := make([]string, 0, len(s.bundle.Routing.Roles))
	for role := range s.bundle.Routing.Roles {
		roleKeys = append(roleKeys, string(role))
	}
	slices.Sort(roleKeys)

	assignedRoles := make([]string, 0)
	seenRoles := make(map[string]bool)
	addRole := func(r string) {
		if r == "" || seenRoles[r] {
			return
		}
		seenRoles[r] = true
		assignedRoles = append(assignedRoles, r)
	}

	for _, role := range config.AllRequiredRoles {
		if b, ok := s.bundle.Routing.Roles[role]; ok && b.BehaviorProfile == profileID {
			addRole(string(role))
			addBoundModel(b.Engine, b.Model, "")
		}
	}
	for _, rk := range roleKeys {
		b := s.bundle.Routing.Roles[config.RoleID(rk)]
		if b.BehaviorProfile == profileID {
			addRole(rk)
			addBoundModel(b.Engine, b.Model, "")
		}
	}

	optKeys := make([]string, 0, len(s.bundle.Routing.OptionalProfiles))
	for k := range s.bundle.Routing.OptionalProfiles {
		optKeys = append(optKeys, k)
	}
	slices.Sort(optKeys)
	for _, k := range optKeys {
		b := s.bundle.Routing.OptionalProfiles[k]
		if b.BehaviorProfile == profileID {
			addBoundModel(b.Engine, b.Model, "")
		}
	}

	for _, slot := range config.AllFeatureSlots {
		effBind, _, isOv, _, ok := config.ResolveFeatureBinding(effBundle, curSettings, slot)
		if !ok || !isOv || effBind.BehaviorProfile != profileID {
			continue
		}
		addRole(slot)
		addBoundModel(effBind.Engine, effBind.Model, "")
	}

	sort.Slice(boundModels, func(i, j int) bool {
		if boundModels[i].EngineID != boundModels[j].EngineID {
			return boundModels[i].EngineID < boundModels[j].EngineID
		}
		return boundModels[i].ModelID < boundModels[j].ModelID
	})

	audits := make(map[string]acp.EngineAuditReport)
	for _, bm := range boundModels {
		if _, done := audits[bm.EngineID]; done {
			continue
		}
		if eng, ok := s.bundle.Engines.Engines[bm.EngineID]; ok {
			audits[bm.EngineID] = acp.AuditEnginePassthrough(eng, eff)
		}
	}

	return profileView{
		ProfileID:      profileID,
		Baseline:       cloneModelBehaviorProfile(base),
		Effective:      cloneModelBehaviorProfile(eff),
		Overridden:     overridden,
		BoundModels:    boundModels,
		AssignedRoles:  assignedRoles,
		IsBaseTemplate: len(boundModels) == 0 && len(assignedRoles) == 0,
		Audits:         audits,
	}
}

func (s *Server) handleListProfiles(w http.ResponseWriter, _ *http.Request) {
	curSettings, _ := s.CurrentSettings()

	s.profilesMu.RLock()
	ids := make([]string, 0, len(s.bundle.Profiles))
	effProfiles := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
	overriddenIDs := make(map[string]bool, len(s.profileOverrides))
	for id, base := range s.bundle.Profiles {
		ids = append(ids, id)
		if ov, ok := s.profileOverrides[id]; ok {
			effProfiles[id] = cloneModelBehaviorProfile(ov)
			overriddenIDs[id] = true
		} else {
			effProfiles[id] = cloneModelBehaviorProfile(base)
		}
	}
	s.profilesMu.RUnlock()

	slices.Sort(ids)
	effBundle := s.effectiveBundleWith(effProfiles)
	catalog := s.availableModelViews(&effBundle)
	profiles := make([]profileView, 0, len(ids))
	for _, id := range ids {
		profiles = append(profiles, s.buildProfileView(&effBundle, id, s.bundle.Profiles[id], effProfiles[id], overriddenIDs[id], curSettings, catalog))
	}

	engines := s.bundle.Engines.Engines
	if engines == nil {
		engines = map[string]config.EngineSpec{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"profiles":            profiles,
		"engines":             engines,
		"routing":             s.bundle.Routing,
		"audits":              s.buildRoleAudits(),
		"available_models":    catalog,
		"effective_overrides": s.buildEffectiveOverrideViews(&effBundle, curSettings),
		"middleware_ids":      s.sortedMiddlewareIDs(),
	})
}

func (s *Server) handlePatchProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req patchProfileRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	base, exists := s.bundle.Profiles[id]
	if !exists {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("behavior profile %q not found", id))
		return
	}

	s.settingsWriteMu.Lock()
	defer s.settingsWriteMu.Unlock()

	curSettings, _ := s.CurrentSettings()
	mwIDs := s.middlewareIDSet()

	s.profilesMu.Lock()
	cand := cloneModelBehaviorProfile(base)
	if ov, ok := s.profileOverrides[id]; ok {
		cand = cloneModelBehaviorProfile(ov)
	}

	if req.MatchPatterns != nil {
		cand.MatchPatterns = slices.Clone(*req.MatchPatterns)
	}
	if req.PromptOverlay != nil {
		if req.PromptOverlay.StaticPrefixAddendum != nil {
			cand.PromptOverlay.StaticPrefixAddendum = *req.PromptOverlay.StaticPrefixAddendum
		}
		if req.PromptOverlay.DynamicTailReanchor != nil {
			cand.PromptOverlay.DynamicTailReanchor = *req.PromptOverlay.DynamicTailReanchor
		}
	}
	if req.EditStrategy != nil {
		if req.EditStrategy.Mode != nil {
			cand.EditStrategy.Mode = *req.EditStrategy.Mode
		}
		if req.EditStrategy.MaxSingleEditLines != nil {
			cand.EditStrategy.MaxSingleEditLines = *req.EditStrategy.MaxSingleEditLines
		}
		if req.EditStrategy.BlockShellFileMutation != nil {
			cand.EditStrategy.BlockShellFileMutation = *req.EditStrategy.BlockShellFileMutation
		}
	}
	if req.ToolPreset != nil {
		if req.ToolPreset.Preset != nil {
			cand.ToolPreset.Preset = *req.ToolPreset.Preset
		}
		if req.ToolPreset.ToolOutputMaxLines != nil {
			cand.ToolPreset.ToolOutputMaxLines = *req.ToolPreset.ToolOutputMaxLines
		}
		if req.ToolPreset.NativeShellDenyFatal != nil {
			cand.ToolPreset.NativeShellDenyFatal = *req.ToolPreset.NativeShellDenyFatal
		}
		if req.ToolPreset.ShellRTKCompress != nil {
			cand.ToolPreset.ShellRTKCompress = *req.ToolPreset.ShellRTKCompress
		}
	}
	if req.ContextPolicy != nil {
		if req.ContextPolicy.PruneAfterTurns != nil {
			cand.ContextPolicy.PruneAfterTurns = *req.ContextPolicy.PruneAfterTurns
		}
		if req.ContextPolicy.HandoffThresholdPct != nil {
			cand.ContextPolicy.HandoffThresholdPct = *req.ContextPolicy.HandoffThresholdPct
		}
		if req.ContextPolicy.ContextWindowTokens != nil {
			cand.ContextPolicy.ContextWindowTokens = *req.ContextPolicy.ContextWindowTokens
		}
		if req.ContextPolicy.MaxActiveSkills != nil {
			cand.ContextPolicy.MaxActiveSkills = *req.ContextPolicy.MaxActiveSkills
		}
		if req.ContextPolicy.SubtaskPrefixSharing != nil {
			cand.ContextPolicy.SubtaskPrefixSharing = *req.ContextPolicy.SubtaskPrefixSharing
		}
	}
	if req.EnginePassthrough != nil {
		if req.EnginePassthrough.ReasoningTraceMode != nil {
			cand.EnginePassthrough.ReasoningTraceMode = *req.EnginePassthrough.ReasoningTraceMode
		}
		if req.EnginePassthrough.CacheHintMode != nil {
			cand.EnginePassthrough.CacheHintMode = *req.EnginePassthrough.CacheHintMode
		}
		if req.EnginePassthrough.ForceToolChoiceAuto != nil {
			cand.EnginePassthrough.ForceToolChoiceAuto = *req.EnginePassthrough.ForceToolChoiceAuto
		}
		if req.EnginePassthrough.DisableNativeTools != nil {
			cand.EnginePassthrough.DisableNativeTools = *req.EnginePassthrough.DisableNativeTools
		}
	}
	if req.WorkflowPolicy != nil {
		if req.WorkflowPolicy.RequirePlanAboveFiles != nil {
			cand.WorkflowPolicy.RequirePlanAboveFiles = *req.WorkflowPolicy.RequirePlanAboveFiles
		}
		if req.WorkflowPolicy.MaxSameErrorBeforeReplan != nil {
			cand.WorkflowPolicy.MaxSameErrorBeforeReplan = *req.WorkflowPolicy.MaxSameErrorBeforeReplan
		}
		if req.WorkflowPolicy.ReviewStrictness != nil {
			cand.WorkflowPolicy.ReviewStrictness = *req.WorkflowPolicy.ReviewStrictness
		}
		if req.WorkflowPolicy.Middleware != nil {
			cand.WorkflowPolicy.Middleware = slices.Clone(*req.WorkflowPolicy.Middleware)
		}
	}

	if base.ProfileID != "" {
		cand.ProfileID = base.ProfileID
	} else {
		cand.ProfileID = id
	}
	cand.Inherits = base.Inherits

	if err := config.ValidateProfile(&cand, mwIDs); err != nil {
		s.profilesMu.Unlock()
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", err.Error())
		return
	}
	if cand.EditStrategy.Mode == "read_only" {
		curEffProfiles := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
		for k, bp := range s.bundle.Profiles {
			if ov, ok := s.profileOverrides[k]; ok {
				curEffProfiles[k] = cloneModelBehaviorProfile(ov)
			} else {
				curEffProfiles[k] = cloneModelBehaviorProfile(bp)
			}
		}
		curEffBundle := s.effectiveBundleWith(curEffProfiles)
		if binding, bound := s.profileWritableBindingReason(&curEffBundle, id, curSettings); bound {
			s.profilesMu.Unlock()
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile",
				fmt.Sprintf("behavior_profile %q cannot be set to read_only while bound to %s", id, binding))
			return
		}
	}

	overridden := !profilesEqual(cand, base)

	ctx := r.Context()
	nextOverrides, persistErr := updateAppSettingMap(ctx, s.store, profileOverridesSettingKey, func(cur map[string]config.ModelBehaviorProfile) {
		if overridden {
			cur[id] = cloneModelBehaviorProfile(cand)
			return
		}
		delete(cur, id)
	})
	if persistErr != nil {
		s.profilesMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "db_error", persistErr.Error())
		return
	}
	s.profileOverrides = nextOverrides
	s.profilesMu.Unlock()

	effBundle := s.effectiveBundle()
	view := s.buildProfileView(&effBundle, id, base, cand, overridden, curSettings, s.availableModelViews(&effBundle))
	s.writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteProfileOverride(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	base, exists := s.bundle.Profiles[id]
	if !exists {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("behavior profile %q not found", id))
		return
	}

	s.settingsWriteMu.Lock()
	defer s.settingsWriteMu.Unlock()

	curSettings, _ := s.CurrentSettings()

	s.profilesMu.Lock()
	if base.EditStrategy.Mode == "read_only" {
		curEffProfiles := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
		for k, bp := range s.bundle.Profiles {
			if ov, ok := s.profileOverrides[k]; ok {
				curEffProfiles[k] = cloneModelBehaviorProfile(ov)
			} else {
				curEffProfiles[k] = cloneModelBehaviorProfile(bp)
			}
		}
		curEffBundle := s.effectiveBundleWith(curEffProfiles)
		if binding, bound := s.profileWritableBindingReason(&curEffBundle, id, curSettings); bound {
			s.profilesMu.Unlock()
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile",
				fmt.Sprintf("behavior_profile %q cannot revert to read_only while bound to %s", id, binding))
			return
		}
	}
	ctx := r.Context()
	nextOverrides, persistErr := updateAppSettingMap(ctx, s.store, profileOverridesSettingKey, func(cur map[string]config.ModelBehaviorProfile) {
		delete(cur, id)
	})
	if persistErr != nil {
		s.profilesMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "db_error", persistErr.Error())
		return
	}
	s.profileOverrides = nextOverrides
	s.profilesMu.Unlock()

	effBundle := s.effectiveBundle()
	view := s.buildProfileView(&effBundle, id, base, base, false, curSettings, s.availableModelViews(&effBundle))
	s.writeJSON(w, http.StatusOK, view)
}

// updateAppSettingMap applies mutate to the persisted JSON object stored under key inside one
// immediate app_settings transaction, deleting the key when the map becomes empty, and returns
// the merged map so in-memory caches converge with SQLite instead of clobbering concurrent
// writers with a stale whole-map overwrite.
func updateAppSettingMap[V any](ctx context.Context, store *db.Store, key string, mutate func(map[string]V)) (map[string]V, error) {
	merged := map[string]V{}
	err := store.UpdateAppSettingJSON(ctx, key, func(existing []byte, found bool) (any, bool, error) {
		if found && len(bytes.TrimSpace(existing)) > 0 {
			decoded := map[string]V{}
			if jerr := json.Unmarshal(existing, &decoded); jerr != nil {
				return nil, false, fmt.Errorf("decode %s: %w", key, jerr)
			}
			merged = decoded
		}
		mutate(merged)
		if len(merged) == 0 {
			return nil, true, nil
		}
		return merged, true, nil
	})
	if err != nil {
		return nil, err
	}
	return merged, nil
}

type scheduledJobView struct {
	ID                  string                        `json:"id"`
	Kind                string                        `json:"kind"`
	Schedule            string                        `json:"schedule"`
	BaselineSchedule    string                        `json:"baseline_schedule"`
	Trigger             string                        `json:"trigger"`
	Role                config.RoleID                 `json:"role"`
	Command             []string                      `json:"command"`
	Description         string                        `json:"description"`
	BaselineDescription string                        `json:"baseline_description"`
	Enabled             bool                          `json:"enabled"`
	BaselineEnabled     bool                          `json:"baseline_enabled"`
	Overridden          bool                          `json:"overridden"`
	Runnable            bool                          `json:"runnable"`
	Running             bool                          `json:"running"`
	LastRun             *config.ScheduledJobRunRecord `json:"last_run,omitempty"`
	Incident            *incidentView                 `json:"incident,omitempty"`
}

func (s *Server) findScheduledJob(id string) (config.ScheduledJobConfig, bool) {
	for _, j := range s.cfg.ScheduledJobs {
		if j.ID == id {
			return j, true
		}
	}
	return config.ScheduledJobConfig{}, false
}

func (s *Server) buildScheduledJobView(job config.ScheduledJobConfig, incidentByJob map[string]incidentView) scheduledJobView {
	s.taskMu.RLock()
	ov, hasOv := s.taskOverrides[job.ID]
	lastRun, hasLastRun := s.taskRuns[job.ID]
	s.taskMu.RUnlock()

	s.taskRunMu.Lock()
	running := s.activeTaskRuns[job.ID]
	s.taskRunMu.Unlock()

	effSchedule := job.Schedule
	effDescription := job.Description
	effEnabled := job.Enabled
	overridden := false
	if hasOv {
		if ov.Schedule != nil {
			effSchedule = *ov.Schedule
			overridden = true
		}
		if ov.Description != nil {
			effDescription = *ov.Description
			overridden = true
		}
		if ov.Enabled != nil {
			effEnabled = *ov.Enabled
			overridden = true
		}
	}
	cmd := slices.Clone(job.Command)
	if cmd == nil {
		cmd = []string{}
	}
	var lastRunPtr *config.ScheduledJobRunRecord
	if hasLastRun {
		recCopy := lastRun
		lastRunPtr = &recCopy
	}
	var incPtr *incidentView
	if iv, ok := incidentByJob[job.ID]; ok {
		ivCopy := iv
		incPtr = &ivCopy
	}
	return scheduledJobView{
		ID:                  job.ID,
		Kind:                job.Kind,
		Schedule:            effSchedule,
		BaselineSchedule:    job.Schedule,
		Trigger:             job.Trigger,
		Role:                job.Role,
		Command:             cmd,
		Description:         effDescription,
		BaselineDescription: job.Description,
		Enabled:             effEnabled,
		BaselineEnabled:     job.Enabled,
		Overridden:          overridden,
		Runnable:            len(job.Command) > 0,
		Running:             running,
		LastRun:             lastRunPtr,
		Incident:            incPtr,
	}
}

func (s *Server) buildScheduledJobViews(incidents []incidentView) []scheduledJobView {
	incidentByJob := make(map[string]incidentView, len(incidents))
	for _, iv := range incidents {
		incidentByJob[iv.JobID] = iv
	}
	out := make([]scheduledJobView, 0, len(s.cfg.ScheduledJobs))
	for _, job := range s.cfg.ScheduledJobs {
		out = append(out, s.buildScheduledJobView(job, incidentByJob))
	}
	return out
}

func (s *Server) incidentMapForJob(ctx context.Context, jobID string) map[string]incidentView {
	out := make(map[string]incidentView, 1)
	var iv incidentView
	var fp, roll sql.NullString
	var lastAlert sql.NullInt64
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT job_id, last_fingerprint, last_severity, cooldown_sec, last_alerted_at, rolling_session_id
		FROM incident_fingerprints
		WHERE job_id = ?;`,
		jobID,
	).Scan(&iv.JobID, &fp, &iv.LastSeverity, &iv.CooldownSec, &lastAlert, &roll)
	if err == nil {
		iv.LastFingerprint = nullStrPtr(fp)
		iv.RollingSessionID = nullStrPtr(roll)
		if lastAlert.Valid {
			v := lastAlert.Int64
			iv.LastAlertedAt = &v
		}
		out[iv.JobID] = iv
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.reportErr(err)
	}
	return out
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	incidents, err := s.queryIncidents(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"scheduled_jobs": s.buildScheduledJobViews(incidents),
		"incidents":      incidents,
	})
}

func (s *Server) handlePatchTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Enabled     *bool   `json:"enabled"`
		Schedule    *string `json:"schedule"`
		Description *string `json:"description"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	job, exists := s.findScheduledJob(id)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scheduled job %q not found", id))
		return
	}
	if req.Schedule != nil {
		trimmedSchedule := strings.TrimSpace(*req.Schedule)
		if job.Kind == "webhook" {
			if trimmedSchedule != "" {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_schedule", "webhook tasks cannot have a cron schedule")
				return
			}
		} else if trimmedSchedule != "" || job.Kind == "cron" || strings.TrimSpace(job.Schedule) != "" {
			if err := config.ValidateCronSchedule(*req.Schedule); err != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_schedule", err.Error())
				return
			}
		}
	}

	s.taskMu.Lock()
	nextOv := cloneScheduledJobOverride(s.taskOverrides[id])
	if req.Enabled != nil {
		v := *req.Enabled
		nextOv.Enabled = &v
	}
	if req.Schedule != nil {
		v := strings.TrimSpace(*req.Schedule)
		nextOv.Schedule = &v
	}
	if req.Description != nil {
		v := *req.Description
		nextOv.Description = &v
	}
	if nextOv.Enabled != nil && *nextOv.Enabled == job.Enabled {
		nextOv.Enabled = nil
	}
	if nextOv.Schedule != nil && *nextOv.Schedule == job.Schedule {
		nextOv.Schedule = nil
	}
	if nextOv.Description != nil && *nextOv.Description == job.Description {
		nextOv.Description = nil
	}

	clearOverride := nextOv.Enabled == nil && nextOv.Schedule == nil && nextOv.Description == nil

	ctx := r.Context()
	nextMap, persistErr := updateAppSettingMap(ctx, s.store, scheduledJobOverridesSettingKey, func(cur map[string]config.ScheduledJobOverride) {
		if clearOverride {
			delete(cur, id)
			return
		}
		cur[id] = cloneScheduledJobOverride(nextOv)
	})
	if persistErr != nil {
		s.taskMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "db_error", persistErr.Error())
		return
	}
	s.taskOverrides = nextMap
	s.taskMu.Unlock()

	view := s.buildScheduledJobView(job, s.incidentMapForJob(ctx, id))
	s.writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteTaskOverride(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	job, exists := s.findScheduledJob(id)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scheduled job %q not found", id))
		return
	}

	s.taskMu.Lock()
	ctx := r.Context()
	nextMap, persistErr := updateAppSettingMap(ctx, s.store, scheduledJobOverridesSettingKey, func(cur map[string]config.ScheduledJobOverride) {
		delete(cur, id)
	})
	if persistErr != nil {
		s.taskMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "db_error", persistErr.Error())
		return
	}
	s.taskOverrides = nextMap
	s.taskMu.Unlock()

	view := s.buildScheduledJobView(job, s.incidentMapForJob(ctx, id))
	s.writeJSON(w, http.StatusOK, view)
}

func (s *Server) effectiveScheduledJob(job config.ScheduledJobConfig) config.ScheduledJobConfig {
	eff := job
	eff.Command = slices.Clone(job.Command)
	s.taskMu.RLock()
	if ov, ok := s.taskOverrides[job.ID]; ok {
		if ov.Enabled != nil {
			eff.Enabled = *ov.Enabled
		}
		if ov.Schedule != nil {
			eff.Schedule = *ov.Schedule
		}
		if ov.Description != nil {
			eff.Description = *ov.Description
		}
	}
	s.taskMu.RUnlock()
	return eff
}

func (s *Server) handleRunTask(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	if s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "server_draining", "server is draining; refusing task run")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	job, exists := s.findScheduledJob(id)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("scheduled job %q not found", id))
		return
	}
	if len(job.Command) == 0 || strings.TrimSpace(job.Command[0]) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "task_not_runnable", fmt.Sprintf("scheduled job %q has no runnable command", id))
		return
	}

	s.taskRunMu.Lock()
	if s.activeTaskRuns == nil {
		s.activeTaskRuns = make(map[string]bool)
	}
	if s.activeTaskRuns[id] {
		s.taskRunMu.Unlock()
		writeJSONError(w, http.StatusConflict, "task_already_running", fmt.Sprintf("scheduled job %q is already running", id))
		return
	}
	s.activeTaskRuns[id] = true
	s.taskRunMu.Unlock()
	defer func() {
		s.taskRunMu.Lock()
		delete(s.activeTaskRuns, id)
		s.taskRunMu.Unlock()
	}()

	s.bgWG.Add(1)
	defer s.bgWG.Done()
	if s.IsDraining() || s.bgCtx.Err() != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "server_draining", "server is draining; refusing task run")
		return
	}

	effectiveJob := s.effectiveScheduledJob(job)
	var (
		runCtx context.Context
		cancel context.CancelFunc
	)
	if effectiveJob.TimeoutS > 0 {
		runCtx, cancel = context.WithTimeout(s.bgCtx, time.Duration(effectiveJob.TimeoutS)*time.Second)
	} else {
		// Default 0 applies no artificial wall-clock cap; cancellation still flows from bgCtx.
		runCtx, cancel = context.WithCancel(s.bgCtx)
	}
	defer cancel()

	startedAt := s.clock.Now()
	var (
		exitCode  int
		rawOutput string
		status    string
	)
	switch {
	case s.taskRunner != nil:
		var runErr error
		exitCode, rawOutput, runErr = s.taskRunner(runCtx, effectiveJob)
		switch {
		case runErr != nil:
			if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				status = "timeout"
			} else {
				status = "failed"
			}
			if exitCode == 0 {
				exitCode = -1
			}
			if rawOutput == "" {
				rawOutput = runErr.Error()
			}
		case exitCode != 0:
			status = "failed"
		default:
			status = "ok"
		}
	case s.fixtureMode:
		exitCode = 0
		status = "ok"
		rawOutput = "fixture run ok: " + job.ID
	default:
		cmd := exec.CommandContext(runCtx, effectiveJob.Command[0], effectiveJob.Command[1:]...)
		cmd.Dir = s.cfg.DataDir
		procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
		buf := procutil.NewCappedBuffer(16384 + 64)
		cmd.Stdout = buf
		cmd.Stderr = buf
		runErr := cmd.Run()
		rawOutput = buf.String()
		if runErr == nil {
			exitCode = 0
			status = "ok"
		} else {
			var exitErr *exec.ExitError
			switch {
			case errors.Is(runCtx.Err(), context.DeadlineExceeded):
				exitCode = -1
				status = "timeout"
			case errors.As(runErr, &exitErr):
				exitCode = exitErr.ExitCode()
				status = "failed"
			default:
				exitCode = -1
				status = "failed"
				if rawOutput == "" {
					rawOutput = runErr.Error()
				}
			}
		}
	}

	cleaned := procutil.ScrubSecrets(rawOutput)
	if !utf8.ValidString(cleaned) {
		cleaned = strings.ToValidUTF8(cleaned, "\uFFFD")
	}
	excerpt := procutil.TruncateUTF8Bytes(cleaned, 16384)

	finishedAt := s.clock.Now()
	durMS := finishedAt.Sub(startedAt).Milliseconds()
	if durMS < 0 {
		durMS = 0
	}
	rec := config.ScheduledJobRunRecord{
		JobID:         id,
		StartedAt:     startedAt.Unix(),
		FinishedAt:    finishedAt.Unix(),
		DurationMS:    durMS,
		ExitCode:      exitCode,
		Status:        status,
		OutputExcerpt: excerpt,
	}

	persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer persistCancel()

	s.taskMu.Lock()
	nextRuns, persistErr := updateAppSettingMap(persistCtx, s.store, scheduledJobRunsSettingKey, func(cur map[string]config.ScheduledJobRunRecord) {
		cur[id] = rec
	})
	if persistErr != nil {
		s.taskMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "db_error", persistErr.Error())
		return
	}
	s.taskRuns = nextRuns
	s.taskMu.Unlock()

	s.writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleResolveIncident(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	ctx := r.Context()
	jobID := strings.TrimSpace(r.PathValue("job_id"))
	if jobID == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "incident not found")
		return
	}
	_, known := s.findScheduledJob(jobID)
	if !known {
		var count int
		if err := s.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM incident_fingerprints WHERE job_id = ?;`,
			jobID,
		).Scan(&count); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		known = count > 0
	}
	if !known {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("incident or job %q not found", jobID))
		return
	}
	status, alerted, dedup, rollingSID, resolved, err := s.ingestIncident(ctx, jobID, "", "Resolved by operator", 0, nil, 0)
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

type projectFactsGroupView struct {
	ProjectID   string                     `json:"project_id"`
	Monogram    string                     `json:"monogram"`
	DisplayName string                     `json:"display_name"`
	Facts       []knowledge.ParsedFactView `json:"facts"`
}

func writeKnowledgeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, knowledge.ErrFactUndoNotFound), errors.Is(err, os.ErrNotExist):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, knowledge.ErrConfigManagedRule):
		writeJSONError(w, http.StatusConflict, "config_managed_rule", err.Error())
	case errors.Is(err, knowledge.ErrFactUndoScopeViolation):
		writeJSONError(w, http.StatusBadRequest, "invalid_fact_id", err.Error())
	case errors.Is(err, knowledge.ErrInvalidRuleName):
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_rule_name", err.Error())
	case errors.Is(err, knowledge.ErrEmptyOwnerProfile):
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_owner_profile", err.Error())
	case errors.Is(err, knowledge.ErrKnowledgeDirUnset):
		writeJSONError(w, http.StatusUnprocessableEntity, "knowledge_dir_unset", err.Error())
	case errors.Is(err, knowledge.ErrSymlinkRejected):
		writeJSONError(w, http.StatusUnprocessableEntity, "symlink_rejected", err.Error())
	case errors.Is(err, knowledge.ErrInvalidFactEntry):
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_fact", err.Error())
	case errors.Is(err, knowledge.ErrKnowledgeBudgetExceeded),
		errors.Is(err, knowledge.ErrStaleTermFound),
		errors.Is(err, knowledge.ErrSecretMarkerFound),
		errors.Is(err, knowledge.ErrTempPathFound),
		errors.Is(err, knowledge.ErrBrokenMarkdownLink),
		errors.Is(err, knowledge.ErrVendorSkillWritable),
		errors.Is(err, glob.ErrInvalidGlob):
		writeJSONError(w, http.StatusUnprocessableEntity, "knowledge_lint_failed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "knowledge_error", err.Error())
	}
}

func (s *Server) knowledgeLinterOptions() knowledge.LinterOptions {
	kopts := knowledge.LinterOptionsFromConfig(&s.cfg, nil)
	kopts.Clock = s.clock
	return kopts
}

// knowledgeLoadOptions threads the plugin-bundled OWNER_PROFILE.md candidate into every
// knowledge read/write so ops and knowledge handlers follow the same 3-tier Tier-0
// precedence (knowledgeDir -> OwnerProfileFile -> configDir) as session prompt assembly.
func (s *Server) knowledgeLoadOptions() knowledge.LoadOptions {
	return knowledge.LoadOptions{OwnerProfileFile: strings.TrimSpace(s.cfg.OwnerProfileFile)}
}

func (s *Server) handleGetKnowledge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	proposals, err := s.store.ListKnowledgeProposals(ctx, "", 100)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if proposals == nil {
		proposals = []db.KnowledgeProposal{}
	}

	nowUnix := s.clock.Now().Unix()
	kopts := s.knowledgeLinterOptions()

	s.knowledgeMu.Lock()
	globalFacts, gerr := knowledge.ListGlobalFacts(s.cfg.KnowledgeDir, nowUnix)
	inv, ierr := knowledge.ReadKnowledgeInventory(s.cfg.KnowledgeDir, s.configDir, s.cfg.VendorSkillsDir, kopts, s.knowledgeLoadOptions())
	s.knowledgeMu.Unlock()

	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "knowledge_error", gerr.Error())
		return
	}
	if globalFacts == nil {
		globalFacts = []knowledge.GlobalFactView{}
	}
	if ierr != nil {
		writeJSONError(w, http.StatusInternalServerError, "knowledge_error", ierr.Error())
		return
	}

	_, projList, perr := s.loadProjectMap(ctx)
	if perr != nil {
		s.reportErr(perr)
	}
	if len(projList) == 0 {
		deleted, derr := s.store.LoadDeletedProjectIDs(ctx)
		if derr != nil {
			s.reportErr(derr)
		} else {
			for _, pc := range s.cfg.Projects {
				if deleted[strings.TrimSpace(pc.ID)] {
					continue
				}
				projList = append(projList, projectView{
					ID:          pc.ID,
					Monogram:    pc.Monogram,
					DisplayName: pc.DisplayName,
					RootPath:    pc.RootPath,
				})
			}
		}
	}

	projectFacts := make([]projectFactsGroupView, 0, len(projList))
	for _, pv := range projList {
		pf, lerr := knowledge.ListProjectFacts(pv.RootPath)
		if lerr != nil {
			s.reportErr(lerr)
			pf = []knowledge.ParsedFactView{}
		}
		if pf == nil {
			pf = []knowledge.ParsedFactView{}
		}
		projectFacts = append(projectFacts, projectFactsGroupView{
			ProjectID:   pv.ID,
			Monogram:    pv.Monogram,
			DisplayName: pv.DisplayName,
			Facts:       pf,
		})
	}

	reversibleFacts := s.scanReversibleFacts(ctx)
	stale := s.cfg.StaleTerms
	if stale == nil {
		stale = []string{}
	}
	gf := s.cfg.GrandfatheredSkills
	if gf == nil {
		gf = []string{}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"proposals":        proposals,
		"global_facts":     globalFacts,
		"project_facts":    projectFacts,
		"reversible_facts": reversibleFacts,
		"owner_profile":    inv.OwnerProfile,
		"rules":            inv.Rules,
		"skills":           inv.Skills,
		"lint":             inv.Lint,
		"flags": map[string]any{
			"knowledge_dir":        s.cfg.KnowledgeDir,
			"vendor_skills_dir":    s.cfg.VendorSkillsDir,
			"stale_terms":          stale,
			"grandfathered_skills": gf,
		},
	})
}

func (s *Server) handlePostKnowledgeFact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope       string `json:"scope"`
		ProjectID   string `json:"project_id"`
		Entry       string `json:"entry"`
		Cue         string `json:"cue"`
		Kind        string `json:"kind"`
		Confidence  string `json:"confidence"`
		EvidenceRef string `json:"evidence_ref"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope != "global" && scope != "project" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_scope", fmt.Sprintf("invalid scope %q (must be \"global\" or \"project\")", req.Scope))
		return
	}
	meta := knowledge.FactMetadata{
		Cue:         req.Cue,
		EvidenceRef: req.EvidenceRef,
		Kind:        req.Kind,
		Confidence:  req.Confidence,
	}
	kopts := s.knowledgeLinterOptions()
	ctx := r.Context()

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	if scope == "global" {
		kdir := strings.TrimSpace(s.cfg.KnowledgeDir)
		if kdir == "" {
			writeKnowledgeError(w, knowledge.ErrKnowledgeDirUnset)
			return
		}
		ref, err := knowledge.AppendStructuredGlobalFact(ctx, kdir, req.Entry, meta, kopts)
		if err != nil {
			writeKnowledgeError(w, err)
			return
		}
		s.writeJSON(w, http.StatusCreated, map[string]any{
			"scope": "global",
			"ref":   ref,
			"id":    ref,
			"path":  knowledge.GlobalFactsFileName,
		})
		return
	}

	pid := strings.TrimSpace(req.ProjectID)
	if pid == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project", "project_id is required when scope is \"project\"")
		return
	}
	pc, ok := s.projectConfigByID(pid)
	if !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown project_id %q", pid))
		return
	}
	if strings.TrimSpace(pc.RootPath) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project", fmt.Sprintf("project %q has no root_path configured", pid))
		return
	}
	if _, stErr := os.Stat(filepath.Join(pc.RootPath, ".git")); stErr != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project", fmt.Sprintf("project %q root_path is not a git repository", pid))
		return
	}
	sha, err := knowledge.AppendStructuredFact(ctx, pc.RootPath, req.Entry, meta, kopts)
	if err != nil {
		writeKnowledgeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"scope":      "project",
		"project_id": pid,
		"ref":        sha,
		"commit_sha": sha,
		"path":       knowledge.FactsFileRelPath,
	})
}

func (s *Server) handleDeleteGlobalFact(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()
	s.knowledgeMu.Lock()
	matchedItemIDs := s.collectMatchingGlobalFactItemIDs(ctx, id, nowUnix)
	err := knowledge.DeleteGlobalFact(ctx, s.cfg.KnowledgeDir, id)
	s.knowledgeMu.Unlock()
	if err != nil {
		writeKnowledgeError(w, err)
		return
	}
	s.recordHarmfulForKnowledgeItems(ctx, matchedItemIDs, nowUnix)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      id,
	})
}

func (s *Server) handlePutOwnerProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	kopts := s.knowledgeLinterOptions()

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	if err := knowledge.WriteOwnerProfile(s.cfg.KnowledgeDir, s.configDir, req.Content, kopts, s.knowledgeLoadOptions()); err != nil {
		writeKnowledgeError(w, err)
		return
	}
	inv, err := knowledge.ReadKnowledgeInventory(s.cfg.KnowledgeDir, s.configDir, s.cfg.VendorSkillsDir, kopts, s.knowledgeLoadOptions())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "knowledge_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, inv.OwnerProfile)
}

func (s *Server) handlePutKnowledgeRule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		Content string `json:"content"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	cleanName, nerr := knowledge.ValidateRuleName(name)
	if nerr != nil {
		writeKnowledgeError(w, nerr)
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_rule", "rule content must be non-empty")
		return
	}
	kopts := s.knowledgeLinterOptions()

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	if err := knowledge.WriteRule(s.cfg.KnowledgeDir, s.configDir, cleanName, req.Content, kopts, s.knowledgeLoadOptions()); err != nil {
		writeKnowledgeError(w, err)
		return
	}
	inv, err := knowledge.ReadKnowledgeInventory(s.cfg.KnowledgeDir, s.configDir, s.cfg.VendorSkillsDir, kopts, s.knowledgeLoadOptions())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "knowledge_error", err.Error())
		return
	}
	for _, rule := range inv.Rules {
		if rule.Name == cleanName {
			s.writeJSON(w, http.StatusOK, rule)
			return
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"name": cleanName,
	})
}

func (s *Server) handleDeleteKnowledgeRule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	cleanName, nerr := knowledge.ValidateRuleName(name)
	if nerr != nil {
		writeKnowledgeError(w, nerr)
		return
	}
	kopts := s.knowledgeLinterOptions()

	s.knowledgeMu.Lock()
	reverted, err := knowledge.DeleteRule(s.cfg.KnowledgeDir, s.configDir, cleanName, kopts, s.knowledgeLoadOptions())
	s.knowledgeMu.Unlock()
	if err != nil {
		writeKnowledgeError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":            true,
		"name":               cleanName,
		"reverted_to_config": reverted,
	})
}

func formatFallbackProposalContent(lesson string, meta knowledge.FactMetadata) string {
	var parts []string
	if cue := strings.TrimSpace(meta.Cue); cue != "" {
		parts = append(parts, "[cue: "+cue+"]")
	}
	if ev := strings.TrimSpace(meta.EvidenceRef); ev != "" {
		parts = append(parts, "[ev: "+ev+"]")
	}
	if kind := strings.TrimSpace(meta.Kind); kind != "" {
		parts = append(parts, "[kind: "+kind+"]")
	}
	if conf := strings.TrimSpace(meta.Confidence); conf != "" {
		parts = append(parts, "[conf: "+conf+"]")
	}
	parts = append(parts, lesson)
	return strings.Join(parts, " ")
}

func dedupLintStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func (s *Server) handlePatchProposal(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Title      *string `json:"title"`
		Cue        *string `json:"cue"`
		Lesson     *string `json:"lesson"`
		Confidence *string `json:"confidence"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	ctx := r.Context()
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

	title := p.Title
	if req.Title != nil {
		title = strings.TrimSpace(*req.Title)
	}
	if title == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", "title must not be empty")
		return
	}
	cue := p.Cue
	if req.Cue != nil {
		cue = strings.TrimSpace(*req.Cue)
	}
	lesson := p.Lesson
	if req.Lesson != nil {
		lesson = strings.TrimSpace(*req.Lesson)
	}
	if lesson == "" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", "lesson must not be empty")
		return
	}
	confidence := p.Confidence
	if req.Confidence != nil {
		confidence = strings.TrimSpace(*req.Confidence)
	}
	switch confidence {
	case "high", "medium", "low":
	default:
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", fmt.Sprintf("invalid confidence %q (must be high, medium, or low)", confidence))
		return
	}

	rawContent := strings.TrimSpace(p.ProposedContent)
	_, parsedMeta := knowledge.ParseStructuredFactLine("- " + strings.TrimPrefix(rawContent, "- "))
	if parsedMeta.EvidenceRef == "" && parsedMeta.Kind == "" {
		stripped := strings.TrimLeft(strings.TrimPrefix(rawContent, "- "), " \t")
		if oldCue := strings.TrimSpace(p.Cue); oldCue != "" {
			if rest, ok := strings.CutPrefix(stripped, "[cue: "+oldCue+"]"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
				_, parsedMeta = knowledge.ParseStructuredFactLine("- " + strings.TrimLeft(rest, " \t"))
			}
		}
	}
	factKind := parsedMeta.Kind
	if factKind == "" {
		switch p.SourceKind {
		case "review_finding":
			factKind = "review_lesson"
		case "gate_recovery", "three_strike", "human_unlock", "visual_failure", "post_apply_rollback", "flow_repair":
			factKind = "invariant"
		default:
			if p.Dimension == "INV" {
				factKind = "invariant"
			} else {
				factKind = "hypothesis"
			}
		}
	}
	meta := knowledge.FactMetadata{
		Cue:         cue,
		EvidenceRef: parsedMeta.EvidenceRef,
		Kind:        factKind,
		Confidence:  confidence,
	}

	kopts := s.knowledgeLinterOptions()
	var lintErrs []string
	if lerr := knowledge.LintFactEntry(lesson, kopts); lerr != nil {
		lintErrs = append(lintErrs, lerr.Error())
	}
	if strings.ContainsAny(cue, "*/") {
		if gerr := glob.ValidateGlob(cue); gerr != nil {
			lintErrs = append(lintErrs, fmt.Sprintf("invalid cue glob %q: %v", cue, gerr))
		}
	}
	formatted, ferr := knowledge.FormatStructuredFact(lesson, meta)
	if ferr != nil {
		lintErrs = append(lintErrs, ferr.Error())
	} else if formatted != lesson {
		if lerr := knowledge.LintFactEntry(formatted, kopts); lerr != nil {
			lintErrs = append(lintErrs, lerr.Error())
		}
	}
	proposedContent := formatted
	if strings.TrimSpace(proposedContent) == "" {
		proposedContent = formatFallbackProposalContent(lesson, meta)
	}
	if p.TargetKind == "rule" {
		if lines := max(knowledge.CountLines(proposedContent), knowledge.CountLines(lesson)); lines > knowledge.MaxRuleLines {
			lintErrs = append(lintErrs, fmt.Sprintf("rule_max_lines: %d lines exceeds limit %d", lines, knowledge.MaxRuleLines))
		}
	}

	lintErrs = dedupLintStrings(lintErrs)
	lintStatus := "passed"
	lintReport := "ok"
	if len(lintErrs) > 0 {
		lintStatus = "failed"
		lintReport = strings.Join(lintErrs, "; ")
	}

	updated, uerr := s.store.UpdatePendingKnowledgeProposal(ctx, id, db.KnowledgeProposalEdit{
		Title:           title,
		Cue:             cue,
		Lesson:          lesson,
		Confidence:      confidence,
		ProposedContent: proposedContent,
		LintStatus:      lintStatus,
		LintReport:      lintReport,
	})
	if uerr != nil {
		switch {
		case errors.Is(uerr, db.ErrProposalNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", uerr.Error())
		case errors.Is(uerr, db.ErrProposalAlreadyResolved):
			writeJSONError(w, http.StatusConflict, "proposal_already_resolved", uerr.Error())
		case errors.Is(uerr, db.ErrInvalidProposal):
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_proposal", uerr.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		}
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func (s *Server) effectiveLearningConfig() config.LearningConfig {
	base := s.cfg.Learning
	if base == (config.LearningConfig{}) {
		base = config.DefaultLearningConfig()
	}
	curSettings, _ := s.CurrentSettings()
	base.AutoAdjudicate = base.AutoAdjudicate && curSettings.AutoAdjudicate
	base.FullAutoConsolidate = base.AutoAdjudicate && (base.FullAutoConsolidate || curSettings.FullAutoConsolidate)
	base.AutoMacroSynthesis = base.AutoMacroSynthesis && curSettings.AutoMacroSynthesis
	if curSettings.PruneIdleEpochs > 0 {
		base.PruneIdleEpochs = curSettings.PruneIdleEpochs
	}
	return base
}

func (s *Server) buildDefaultProposalAdjudicator(lcfg config.LearningConfig) *gate.ProposalAdjudicator {
	if s.fixtureMode || s.acp == nil {
		return nil
	}
	revBinding, ok := s.bundle.Routing.Roles[config.RoleReviewer]
	if !ok {
		return nil
	}
	adjSlot, hasAdjSlot := s.EffectiveFeatureSlot(config.FeatureSlotAdjudicator)
	revSlot, hasRevSlot := s.EffectiveFeatureSlot(config.FeatureSlotReview)
	overrideEngine := strings.TrimSpace(lcfg.AdjudicatorEngine)
	overrideModel := strings.TrimSpace(lcfg.AdjudicatorModel)

	var (
		engineID       string
		modelID        string
		profileID      string
		effort         string
		explicitEffort bool
		fallbackSlot   config.ResolvedFeatureSlot
		hasFBSlot      bool
	)

	if hasAdjSlot && adjSlot.PrimaryOverridden {
		revBinding = adjSlot.Effective
		engineID = revBinding.Engine
		modelID = revBinding.Model
		profileID = revBinding.BehaviorProfile
		effort = strings.TrimSpace(revBinding.DefaultEffort)
		if effort == "" {
			effort = s.resolveDefaultEffort(engineID, modelID, &revBinding)
		} else {
			explicitEffort = true
		}
		fallbackSlot = adjSlot
		hasFBSlot = true
	} else {
		// With no explicit FeatureSlotAdjudicator override and no learning.adjudicator_engine/model
		// override, prefer the dynamic FeatureSlotReview binding so a user-configured review model
		// drives proposal adjudication instead of falling back to static RoleReviewer.
		if overrideEngine == "" && overrideModel == "" {
			if hasRevSlot && strings.TrimSpace(revSlot.Effective.Engine) != "" && strings.TrimSpace(revSlot.Effective.Model) != "" {
				revBinding = revSlot.Effective
			}
		}
		engineID = revBinding.Engine
		modelID = revBinding.Model
		profileID = revBinding.BehaviorProfile
		effort = s.resolveDefaultEffort(engineID, modelID, &revBinding)

		if overrideEngine != "" || overrideModel != "" {
			if overrideEngine != "" {
				engineID = overrideEngine
			}
			if overrideModel != "" {
				modelID = overrideModel
			}
			matched := false
			profileMatched := false
			var matchedBinding *config.RoleBinding
			for _, entry := range s.bundle.ResolvedModelCatalog() {
				if entry.Model != modelID {
					continue
				}
				if overrideEngine != "" && entry.Engine != engineID {
					continue
				}
				if overrideEngine == "" && strings.TrimSpace(entry.Engine) != "" {
					engineID = strings.TrimSpace(entry.Engine)
				}
				if bp := strings.TrimSpace(entry.BehaviorProfile); bp != "" {
					profileID = bp
					profileMatched = true
				}
				matched = true
				break
			}
			if !matched {
				optKeys := make([]string, 0, len(s.bundle.Routing.OptionalProfiles))
				for k := range s.bundle.Routing.OptionalProfiles {
					optKeys = append(optKeys, k)
				}
				slices.Sort(optKeys)
				for _, k := range optKeys {
					b := s.bundle.Routing.OptionalProfiles[k]
					if b.Model != modelID {
						continue
					}
					if overrideEngine != "" && b.Engine != engineID {
						continue
					}
					if overrideEngine == "" && strings.TrimSpace(b.Engine) != "" {
						engineID = strings.TrimSpace(b.Engine)
					}
					if bp := strings.TrimSpace(b.BehaviorProfile); bp != "" {
						profileID = bp
						profileMatched = true
					}
					bCopy := b
					bCopy.Engine = strings.TrimSpace(b.Engine)
					matchedBinding = &bCopy
					matched = true
					break
				}
			}
			if (!matched || !profileMatched) && (engineID != revBinding.Engine || modelID != revBinding.Model) {
				profileID = ""
			}
			if matchedBinding == nil && engineID == revBinding.Engine && modelID == revBinding.Model {
				matchedBinding = &revBinding
			}
			effort = s.resolveDefaultEffort(engineID, modelID, matchedBinding)
		}
		if overrideEffort := strings.TrimSpace(lcfg.AdjudicatorEffort); overrideEffort != "" {
			effort = strings.ToLower(overrideEffort)
			lcfg.AdjudicatorEffort = effort
		}
		if hasAdjSlot && (adjSlot.NoFallback || len(adjSlot.Fallbacks) > 0) {
			fallbackSlot = adjSlot
			hasFBSlot = true
		} else if overrideEngine == "" && overrideModel == "" && hasRevSlot {
			fallbackSlot = revSlot
			hasFBSlot = true
		}
	}

	var adjFallbacks []acp.FallbackCandidate
	if hasFBSlot && !fallbackSlot.NoFallback {
		adjFallbacks = s.buildFeatureFallbackCandidates(fallbackSlot, engineID, modelID, effort, knowledge.LoadedKnowledge{}, false, true, false)
		for i := range adjFallbacks {
			adjFallbacks[i].StaticPrefix = strings.TrimSpace(adjFallbacks[i].Profile.PromptOverlay.StaticPrefixAddendum)
		}
	}

	if disallowed, derr := s.isModelDisallowed(modelID); derr != nil || disallowed {
		return nil
	}

	engSpec, eok := s.bundle.Engines.Engines[engineID]
	if !eok {
		return nil
	}
	revProf, pok := s.EffectiveProfileByID(profileID)
	if !pok {
		revProf = s.EffectiveProfile(profileID, engineID, modelID)
		pok = revProf.ProfileID != ""
	}
	if !pok && revBinding.BehaviorProfile != "" && revBinding.BehaviorProfile != profileID {
		revProf, pok = s.EffectiveProfileByID(revBinding.BehaviorProfile)
		if !pok {
			revProf = s.EffectiveProfile(revBinding.BehaviorProfile, revBinding.Engine, revBinding.Model)
			pok = revProf.ProfileID != ""
		}
	}
	if !pok {
		return nil
	}
	revProf.EditStrategy.Mode = "read_only"
	revProf.EditStrategy.MaxSingleEditLines = 0
	revProf.EditStrategy.BlockShellFileMutation = true
	aceBin := s.resolveACEBinary()
	worktreePath := strings.TrimSpace(s.cfg.KnowledgeDir)
	if worktreePath == "" {
		worktreePath = strings.TrimSpace(s.cfg.DataDir)
	}
	if worktreePath == "" {
		worktreePath = strings.TrimSpace(s.cfg.RuntimeDir)
	}
	return &gate.ProposalAdjudicator{
		Manager: s.acp,
		BaseCfg: acp.SessionConfig{
			EngineID:        engineID,
			EngineSpec:      engSpec,
			ModelID:         modelID,
			Effort:          effort,
			RoleID:          config.RoleReviewer,
			Profile:         revProf,
			StaticPrefix:    strings.TrimSpace(revProf.PromptOverlay.StaticPrefixAddendum),
			WorktreePath:    worktreePath,
			ACECommand:      aceBin,
			HookBinary:      aceBin,
			IPCSock:         filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
			RuntimeDir:      s.cfg.RuntimeDir,
			KnowledgeDir:    s.cfg.KnowledgeDir,
			VendorSkillsDir: s.cfg.VendorSkillsDir,
			Mode:            "ask_plan",
			DisableAllTools: true,
			PolicyContext: policy.SessionContext{
				WorktreePath:           worktreePath,
				Mode:                   "ask_plan",
				EditStrategyMode:       "read_only",
				BlockShellFileMutation: true,
			},
			Fallbacks: adjFallbacks,
		},
		Store:             s.store,
		KnowledgeDir:      s.cfg.KnowledgeDir,
		ConfigDir:         s.configDir,
		LinterOptions:     s.knowledgeLinterOptions(),
		LearningConfig:    lcfg,
		Clock:             s.clock,
		ProjectRootLookup: s.resolveProjectRootForGate,
		ExplicitEffort:    explicitEffort,
	}
}

func (s *Server) resolveProposalAdjudicator(lcfg config.LearningConfig) *gate.ProposalAdjudicator {
	if ext := s.getProposalAdjudicator(); ext != nil {
		cp := *ext
		if cp.Store == nil {
			cp.Store = s.store
		}
		if strings.TrimSpace(cp.KnowledgeDir) == "" {
			cp.KnowledgeDir = s.cfg.KnowledgeDir
		}
		if strings.TrimSpace(cp.ConfigDir) == "" {
			cp.ConfigDir = s.configDir
		}
		if cp.Clock == nil {
			cp.Clock = s.clock
		}
		if cp.ProjectRootLookup == nil {
			cp.ProjectRootLookup = s.resolveProjectRootForGate
		}
		if cp.LinterOptions.Clock == nil {
			cp.LinterOptions = s.knowledgeLinterOptions()
		}
		if cp.LearningConfig == (config.LearningConfig{}) {
			cp.LearningConfig = lcfg
		}
		return &cp
	}
	return s.buildDefaultProposalAdjudicator(lcfg)
}

func (s *Server) initConsolidateJobLocked(req gate.ConsolidationRequest) (*consolidateJobStatus, consolidateJobStatus) {
	projectID := strings.TrimSpace(req.ProjectID)
	scope := "global"
	if projectID != "" {
		scope = "project:" + projectID
	}
	now := s.clock.Now().Unix()
	job := &consolidateJobStatus{
		JobID:      "cons-" + ulid.Make().String(),
		Status:     "running",
		ProjectID:  projectID,
		Scope:      scope,
		DryRun:     false,
		MaxBatches: req.MaxAdjudicateBatches,
		Phase:      "orient",
		StartedAt:  now,
		UpdatedAt:  now,
	}
	s.consolidateJob = job
	return job, cloneConsolidateJobStatus(job)
}

func (s *Server) updateConsolidateJobProgress(job *consolidateJobStatus, p gate.ConsolidationProgress) {
	s.consolidateMu.Lock()
	if s.consolidateJob != job || job.Status != "running" {
		s.consolidateMu.Unlock()
		return
	}
	now := s.clock.Now().Unix()
	if now < job.UpdatedAt {
		now = job.UpdatedAt
	}
	if phase := strings.TrimSpace(p.Phase); phase != "" {
		job.Phase = phase
	}
	if p.Batch > 0 {
		job.Batch = p.Batch
	}
	if p.MaxBatches > 0 {
		job.TotalBatches = p.MaxBatches
	}
	job.Inspected = p.Inspected
	job.Approved = p.Applied
	job.Rejected = p.Rejected
	job.Deferred = p.DeferredHuman + p.DeferredDirty
	job.UpdatedAt = now
	snap := cloneConsolidateJobStatus(job)
	s.consolidateMu.Unlock()

	s.publishConsolidationUpdated(snap)
}

func (s *Server) finalizeConsolidateJob(job *consolidateJobStatus, projectID string, rep gate.ConsolidationReport, err error) {
	s.consolidateMu.Lock()
	if s.consolidateJob != job {
		s.consolidateMu.Unlock()
		return
	}
	now := s.clock.Now().Unix()
	if now < job.UpdatedAt {
		now = job.UpdatedAt
	}
	if err != nil {
		job.Status = "failed"
		job.Error = procutil.ScrubSecrets(err.Error())
		job.Result = nil
	} else {
		resp := buildConsolidateResponse(projectID, rep)
		job.Status = "completed"
		job.Phase = "completed"
		job.Inspected = resp.Adjudication.Inspected
		job.Approved = resp.Approved
		job.Rejected = resp.Rejected
		job.Deferred = resp.Deferred
		job.Error = ""
		job.Result = &resp
	}
	job.UpdatedAt = now
	job.FinishedAt = now
	snap := cloneConsolidateJobStatus(job)
	s.consolidateMu.Unlock()

	s.publishConsolidationUpdated(snap)
}

func (s *Server) executeTrackedConsolidation(ctx context.Context, job *consolidateJobStatus, req gate.ConsolidationRequest) (rep gate.ConsolidationReport, runErr error) {
	finalized := false
	defer func() {
		if finalized {
			return
		}
		if r := recover(); r != nil {
			runErr = fmt.Errorf("consolidation panic: %s", procutil.ScrubSecrets(fmt.Sprint(r)))
			rep = gate.ConsolidationReport{}
			s.finalizeConsolidateJob(job, req.ProjectID, rep, runErr)
			return
		}
		termErr := errors.New("consolidation terminated unexpectedly")
		s.finalizeConsolidateJob(job, req.ProjectID, rep, termErr)
		if runErr == nil {
			runErr = termErr
		}
	}()

	lcfg := s.effectiveLearningConfig()
	deps := gate.ConsolidationDeps{
		Store:             s.store,
		Policy:            s.policy,
		Adjudicator:       s.resolveProposalAdjudicator(lcfg),
		KnowledgeDir:      s.cfg.KnowledgeDir,
		ConfigDir:         s.configDir,
		LinterOptions:     s.knowledgeLinterOptions(),
		LearningConfig:    lcfg,
		Clock:             s.clock,
		ProjectRootLookup: s.resolveProjectRootForGate,
		OnProgress: func(p gate.ConsolidationProgress) {
			s.updateConsolidateJobProgress(job, p)
		},
	}
	rep, runErr = gate.RunSleepTimeConsolidation(ctx, deps, req)
	finalized = true
	s.finalizeConsolidateJob(job, req.ProjectID, rep, runErr)
	return rep, runErr
}

// ErrServerDraining is returned when a mutating server operation is rejected because
// the server is draining or shutting down.
var ErrServerDraining = errors.New("server: draining")

// RunConsolidation executes the 4-phase sleep-time learning consolidation pipeline
// without holding s.knowledgeMu across reflection or ACP adjudicator calls.
// Non-dry-run invocations are strictly serialized (single-flight) via s.consolidateMu,
// returning ErrServerDraining while draining/shutting down or gate.ErrConsolidationInProgress
// if another live consolidation is active.
func (s *Server) RunConsolidation(ctx context.Context, req gate.ConsolidationRequest) (gate.ConsolidationReport, error) {
	if req.DryRun {
		lcfg := s.effectiveLearningConfig()
		deps := gate.ConsolidationDeps{
			Store:             s.store,
			Policy:            s.policy,
			Adjudicator:       s.resolveProposalAdjudicator(lcfg),
			KnowledgeDir:      s.cfg.KnowledgeDir,
			ConfigDir:         s.configDir,
			LinterOptions:     s.knowledgeLinterOptions(),
			LearningConfig:    lcfg,
			Clock:             s.clock,
			ProjectRootLookup: s.resolveProjectRootForGate,
		}
		return gate.RunSleepTimeConsolidation(ctx, deps, req)
	}

	s.consolidateMu.Lock()
	if s.IsDraining() || s.bgCtx.Err() != nil {
		s.consolidateMu.Unlock()
		return gate.ConsolidationReport{}, ErrServerDraining
	}
	if s.consolidateJob != nil && s.consolidateJob.Status == "running" {
		s.consolidateMu.Unlock()
		return gate.ConsolidationReport{}, gate.ErrConsolidationInProgress
	}
	job, initSnap := s.initConsolidateJobLocked(req)
	s.bgWG.Add(1)
	s.consolidateMu.Unlock()
	defer s.bgWG.Done()

	s.publishConsolidationUpdated(initSnap)
	runCtx, cancel := context.WithCancel(ctx)
	stopBG := context.AfterFunc(s.bgCtx, cancel)
	defer func() {
		stopBG()
		cancel()
	}()
	return s.executeTrackedConsolidation(runCtx, job, req)
}

type consolidateResponse struct {
	gate.ConsolidationReport
	Epoch             int64 `json:"epoch"`
	ProposalsCreated  int   `json:"proposals_created"`
	Approved          int   `json:"approved"`
	Rejected          int   `json:"rejected"`
	Deferred          int   `json:"deferred"`
	MacrosSynthesized int   `json:"macros_synthesized"`
	ItemsArchived     int   `json:"items_archived"`
	Revived           int   `json:"revived"`
}

type consolidateJobStatus struct {
	JobID          string               `json:"job_id,omitempty"`
	Status         string               `json:"status"` // "idle" | "running" | "completed" | "failed"
	AlreadyRunning bool                 `json:"already_running,omitempty"`
	ProjectID      string               `json:"project_id,omitempty"`
	Scope          string               `json:"scope,omitempty"`
	DryRun         bool                 `json:"dry_run,omitempty"`
	MaxBatches     int                  `json:"max_batches,omitempty"`
	Phase          string               `json:"phase,omitempty"`
	Batch          int                  `json:"batch,omitempty"`
	TotalBatches   int                  `json:"total_batches,omitempty"`
	Inspected      int                  `json:"inspected,omitempty"`
	Approved       int                  `json:"approved,omitempty"`
	Rejected       int                  `json:"rejected,omitempty"`
	Deferred       int                  `json:"deferred,omitempty"`
	StartedAt      int64                `json:"started_at,omitempty"`
	UpdatedAt      int64                `json:"updated_at,omitempty"`
	FinishedAt     int64                `json:"finished_at,omitempty"`
	Error          string               `json:"error,omitempty"`
	Result         *consolidateResponse `json:"result,omitempty"`
}

func buildConsolidateResponse(projectID string, rep gate.ConsolidationReport) consolidateResponse {
	epoch := rep.GlobalEpoch
	if strings.TrimSpace(projectID) != "" {
		epoch = rep.ProjectEpoch
	}
	return consolidateResponse{
		ConsolidationReport: rep,
		Epoch:               epoch,
		ProposalsCreated:    rep.ReflectSummary.ProposalsInserted,
		Approved:            rep.Adjudication.Applied,
		Rejected:            rep.Adjudication.Rejected,
		Deferred:            rep.Adjudication.DeferredHuman + rep.Adjudication.DeferredDirty,
		MacrosSynthesized:   rep.MacrosMined,
		ItemsArchived:       len(rep.ArchivedItemIDs),
		Revived:             rep.Adjudication.Revived,
	}
}

func cloneConsolidateResponse(src *consolidateResponse) *consolidateResponse {
	if src == nil {
		return nil
	}
	cp := *src
	cp.ReflectSummary.InsertedProposalIDs = slices.Clone(src.ReflectSummary.InsertedProposalIDs)
	cp.Adjudication.AppliedProposalIDs = slices.Clone(src.Adjudication.AppliedProposalIDs)
	cp.ArchivedItemIDs = slices.Clone(src.ArchivedItemIDs)
	cp.DeadPathArchivedItemIDs = slices.Clone(src.DeadPathArchivedItemIDs)
	cp.SkippedDirtyArchivalIDs = slices.Clone(src.SkippedDirtyArchivalIDs)
	cp.ArchivedMacroIDs = slices.Clone(src.ArchivedMacroIDs)
	return &cp
}

func cloneConsolidateJobStatus(src *consolidateJobStatus) consolidateJobStatus {
	if src == nil {
		return consolidateJobStatus{Status: "idle"}
	}
	cp := *src
	cp.AlreadyRunning = false
	cp.Result = cloneConsolidateResponse(src.Result)
	return cp
}

func (s *Server) publishConsolidationUpdated(snap consolidateJobStatus) {
	if s.bus == nil {
		return
	}
	snap.AlreadyRunning = false
	payloadBytes, err := json.Marshal(snap)
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal consolidation_updated payload: %w", err))
		return
	}
	summary := "Consolidation status updated."
	switch snap.Status {
	case "running":
		if snap.TotalBatches > 0 && snap.Batch > 0 {
			summary = fmt.Sprintf("Consolidation %s (batch %d/%d).", snap.Phase, snap.Batch, snap.TotalBatches)
		} else if snap.Phase != "" {
			summary = fmt.Sprintf("Consolidation %s.", snap.Phase)
		} else {
			summary = "Consolidation running."
		}
	case "completed":
		summary = "Consolidation completed."
	case "failed":
		summary = "Consolidation failed."
	}
	createdAt := snap.UpdatedAt
	if createdAt <= 0 {
		createdAt = s.clock.Now().Unix()
	}
	s.bus.Publish(notify.Event{
		Seq:       0,
		Kind:      "consolidation_updated",
		Summary:   summary,
		Payload:   string(payloadBytes),
		CreatedAt: createdAt,
	})
}

func (s *Server) handleOpsConsolidateStatus(w http.ResponseWriter, _ *http.Request) {
	s.consolidateMu.Lock()
	snap := cloneConsolidateJobStatus(s.consolidateJob)
	s.consolidateMu.Unlock()
	s.writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleOpsConsolidate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID  string `json:"project_id"`
		DryRun     bool   `json:"dry_run"`
		MaxBatches int    `json:"max_batches"`
		Async      bool   `json:"async"`
	}
	if !decodeStrictJSON(w, r, &body, true) {
		return
	}
	if body.MaxBatches < 0 || body.MaxBatches > 20 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "max_batches must be between 0 and 20")
		return
	}
	if body.Async && body.DryRun {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "async mode cannot be combined with dry_run")
		return
	}
	projectID := strings.TrimSpace(body.ProjectID)
	req := gate.ConsolidationRequest{
		ProjectID:            projectID,
		MaxAdjudicateBatches: body.MaxBatches,
		DryRun:               body.DryRun,
	}
	if body.Async {
		if s.IsDraining() || s.bgCtx.Err() != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "service_unavailable", "server is draining")
			return
		}
		s.consolidateMu.Lock()
		if s.IsDraining() || s.bgCtx.Err() != nil {
			s.consolidateMu.Unlock()
			writeJSONError(w, http.StatusServiceUnavailable, "service_unavailable", "server is draining")
			return
		}
		if s.consolidateJob != nil && s.consolidateJob.Status == "running" {
			snap := cloneConsolidateJobStatus(s.consolidateJob)
			s.consolidateMu.Unlock()
			snap.AlreadyRunning = true
			s.writeJSON(w, http.StatusAccepted, snap)
			return
		}
		job, initSnap := s.initConsolidateJobLocked(req)
		s.bgWG.Add(1)
		s.consolidateMu.Unlock()

		s.publishConsolidationUpdated(initSnap)
		go func() {
			defer s.bgWG.Done()
			if _, err := s.executeTrackedConsolidation(s.bgCtx, job, req); err != nil {
				s.reportErr(fmt.Errorf("ops consolidate: %w", err))
			}
		}()
		s.writeJSON(w, http.StatusAccepted, initSnap)
		return
	}

	// Dry-run consolidation is read-only and fast, so it stays bound to the request context.
	if body.DryRun {
		rep, err := s.RunConsolidation(r.Context(), req)
		s.writeConsolidateSyncResult(w, projectID, rep, err)
		return
	}

	// Synchronous consolidation is detached from the HTTP request context so an early
	// client disconnect cannot cancel an in-flight pass or log a spurious "context canceled".
	type consolidateOutcome struct {
		rep gate.ConsolidationReport
		err error
	}
	outcomeCh := make(chan consolidateOutcome, 1)
	handledCh := make(chan struct{})
	clientGoneCh := make(chan struct{})
	// The draining re-check and bgWG.Add(1) must be atomic with respect to Shutdown, which
	// holds s.consolidateMu while flipping draining/cancelling bgCtx and only then calls
	// s.bgWG.Wait(). An Add(1) outside the lock can race with that Wait (WaitGroup misuse).
	s.consolidateMu.Lock()
	if s.IsDraining() || s.bgCtx.Err() != nil {
		s.consolidateMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "service_unavailable", "server is draining")
		return
	}
	s.bgWG.Add(1)
	s.consolidateMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		rep, err := s.RunConsolidation(s.bgCtx, req)
		outcomeCh <- consolidateOutcome{rep: rep, err: err}
		select {
		case <-handledCh:
			// The handler still owns error reporting and the HTTP response.
		case <-clientGoneCh:
			// Nobody is waiting on the response anymore: report every real backend failure.
			// RunConsolidation(s.bgCtx, req) never touches the HTTP client socket, so a
			// disconnect artifact can never be mistaken for a consolidation failure.
			if s.shouldReportConsolidationErr(err) {
				s.reportErr(fmt.Errorf("ops consolidate: %w", err))
			}
		}
	}()

	select {
	case outcome := <-outcomeCh:
		close(handledCh)
		s.writeConsolidateSyncResult(w, projectID, outcome.rep, outcome.err)
	case <-r.Context().Done():
		close(clientGoneCh)
	}
}

// writeConsolidateSyncResult preserves the synchronous /api/v1/ops/consolidate HTTP
// contract (503 draining, 409 in progress, 500 error, 200 report).
func (s *Server) writeConsolidateSyncResult(w http.ResponseWriter, projectID string, rep gate.ConsolidationReport, err error) {
	if err != nil {
		if errors.Is(err, ErrServerDraining) {
			writeJSONError(w, http.StatusServiceUnavailable, "service_unavailable", "server is draining")
			return
		}
		if errors.Is(err, gate.ErrConsolidationInProgress) {
			writeJSONError(w, http.StatusConflict, "consolidate_in_progress", err.Error())
			return
		}
		if s.shouldReportConsolidationErr(err) {
			s.reportErr(fmt.Errorf("ops consolidate: %w", err))
		}
		writeJSONError(w, http.StatusInternalServerError, "consolidate_error", procutil.ScrubSecrets(err.Error()))
		return
	}
	s.writeJSON(w, http.StatusOK, buildConsolidateResponse(projectID, rep))
}

// shouldReportConsolidationErr reports whether a RunConsolidation backend error must be
// surfaced through s.reportErr. RunConsolidation(s.bgCtx, req) never writes to the HTTP
// client socket, so a benign client-disconnect artifact can never be the cause of its
// error: every real backend failure (including a bare io.EOF from a backend or store)
// must be reported. Only the shutdown sentinels, and context.Canceled caused by server
// shutdown, are expected noise.
func (s *Server) shouldReportConsolidationErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrServerDraining) || errors.Is(err, gate.ErrConsolidationInProgress) {
		return false
	}
	if errors.Is(err, context.Canceled) && (s.IsDraining() || s.bgCtx.Err() != nil) {
		return false
	}
	return true
}

func sha256Hex16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func (s *Server) findKnowledgeItemIDsByProposalID(ctx context.Context, propID string) []string {
	pid := strings.TrimSpace(propID)
	if pid == "" || s.store == nil {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id FROM knowledge_items WHERE source_proposal_id = ?;`, pid)
	if err != nil {
		s.reportErr(err)
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return ids
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return ids
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
	}
	return ids
}

func (s *Server) findKnowledgeItemIDsByAppliedRef(ctx context.Context, appliedRef string) []string {
	ref := strings.TrimSpace(appliedRef)
	if ref == "" || s.store == nil {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT ki.id
		FROM knowledge_items ki
		JOIN knowledge_proposals kp ON kp.id = ki.source_proposal_id
		WHERE kp.applied_ref = ?;`,
		ref,
	)
	if err != nil {
		s.reportErr(err)
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return ids
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return ids
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
	}
	return ids
}

func (s *Server) collectMatchingGlobalFactItemIDs(ctx context.Context, rawID string, nowUnix int64) []string {
	normID := strings.TrimSpace(rawID)
	if normID == "" {
		return nil
	}
	if !strings.HasPrefix(normID, "global:") {
		normID = "global:" + normID
	}
	var ids []string
	ids = append(ids, s.findKnowledgeItemIDsByAppliedRef(ctx, normID)...)
	facts, err := knowledge.ListGlobalFacts(s.cfg.KnowledgeDir, nowUnix)
	if err != nil {
		return ids
	}
	for _, gf := range facts {
		if gf.ID != normID {
			continue
		}
		if formatted, ferr := knowledge.FormatStructuredFact(gf.Entry, gf.Meta); ferr == nil && formatted != "" {
			ids = append(ids, "fact:"+sha256Hex16("- "+formatted))
		}
		if ev := strings.TrimSpace(gf.Meta.EvidenceRef); ev != "" {
			ids = append(ids, s.findKnowledgeItemIDsByProposalID(ctx, ev)...)
		}
		break
	}
	return ids
}

func (s *Server) collectMatchingProjectFactItemIDs(ctx context.Context, wt, sha string) []string {
	cleanSHA := strings.TrimSpace(sha)
	if cleanSHA == "" {
		return nil
	}
	var ids []string
	ids = append(ids, s.findKnowledgeItemIDsByAppliedRef(ctx, cleanSHA)...)
	if strings.TrimSpace(wt) != "" {
		cmd := exec.CommandContext(ctx, "git", "-C", wt, "show", "--format=", "--unified=0", cleanSHA, "--", knowledge.FactsFileRelPath)
		if out, err := cmd.Output(); err == nil {
			for _, rawLine := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
				if !strings.HasPrefix(rawLine, "+- ") {
					continue
				}
				bullet := strings.TrimSpace(strings.TrimPrefix(rawLine, "+"))
				if bullet != "" {
					ids = append(ids, "fact:"+sha256Hex16(bullet))
					_, meta := knowledge.ParseStructuredFactLine(bullet)
					if ev := strings.TrimSpace(meta.EvidenceRef); ev != "" {
						ids = append(ids, s.findKnowledgeItemIDsByProposalID(ctx, ev)...)
					}
				}
			}
		}
	}
	return ids
}

func (s *Server) recordHarmfulForKnowledgeItems(ctx context.Context, itemIDs []string, nowUnix int64) {
	if s.store == nil || len(itemIDs) == 0 {
		return
	}
	seen := make(map[string]bool, len(itemIDs))
	for _, rawID := range itemIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		item, err := s.store.GetKnowledgeItem(ctx, id)
		if err != nil {
			if !errors.Is(err, db.ErrKnowledgeItemNotFound) {
				s.reportErr(err)
			}
			continue
		}
		scope := strings.TrimSpace(item.Scope)
		if scope == "" {
			scope = "global"
		}
		curEpoch, eerr := s.store.GetActivityEpoch(ctx, scope)
		if eerr != nil {
			s.reportErr(eerr)
			curEpoch = 0
		}
		if uerr := s.store.RecordKnowledgeItemUsage(ctx, item.ID, curEpoch, false, false, false, false, true, nowUnix); uerr != nil && !errors.Is(uerr, db.ErrKnowledgeItemNotFound) {
			s.reportErr(uerr)
		}
	}
}

func normalizeOpsScope(rawProjectID string) (scope, epochScope, projectID string) {
	pid := strings.TrimSpace(rawProjectID)
	if pid == "" {
		return "", "global", ""
	}
	if pid == "global" {
		return "global", "global", ""
	}
	clean := strings.TrimPrefix(pid, "project:")
	if clean == "" {
		return "", "global", ""
	}
	sc := "project:" + clean
	return sc, sc, clean
}

func (s *Server) handleListKnowledgeItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	scope, epochScope, _ := normalizeOpsScope(r.URL.Query().Get("project_id"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && status != "active" && status != "archived" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "status must be active or archived")
		return
	}
	limit := 500
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		n, perr := strconv.Atoi(rawLimit)
		if perr != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "limit must be a positive integer")
			return
		}
		limit = n
	}

	globalEpoch, err := s.store.GetActivityEpoch(ctx, "global")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	epoch := globalEpoch
	if epochScope != "global" {
		epoch, err = s.store.GetActivityEpoch(ctx, epochScope)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}

	items, err := s.store.ListKnowledgeItems(ctx, scope, status, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if items == nil {
		items = []db.KnowledgeItem{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"epoch":        epoch,
		"global_epoch": globalEpoch,
		"items":        items,
	})
}

func (s *Server) handlePinKnowledgeItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "knowledge item id is required")
		return
	}
	var req struct {
		Pinned *bool `json:"pinned"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Pinned == nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "pinned boolean is required")
		return
	}
	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()
	if err := s.store.SetKnowledgeItemPinned(ctx, id, *req.Pinned, nowUnix); err != nil {
		switch {
		case errors.Is(err, db.ErrKnowledgeItemNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, db.ErrInvalidKnowledgeItem):
			writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		}
		return
	}
	if macroID, ok := strings.CutPrefix(id, "macro:"); ok && macroID != "" {
		if merr := s.store.SetToolMacroPinned(ctx, macroID, *req.Pinned, nowUnix); merr != nil && !errors.Is(merr, db.ErrToolMacroNotFound) {
			s.reportErr(merr)
		}
	}
	updated, err := s.store.GetKnowledgeItem(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleArchiveKnowledgeItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "knowledge item id is required")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "human_archived"
	}

	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	item, err := s.store.GetKnowledgeItem(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrKnowledgeItemNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	scope := strings.TrimSpace(item.Scope)
	if scope == "" {
		scope = "global"
	}
	curEpoch, eerr := s.store.GetActivityEpoch(ctx, scope)
	if eerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
		return
	}

	if rerr := s.removeKnowledgeItemArtifact(ctx, item, reason, curEpoch, nowUnix); rerr != nil {
		writeKnowledgeError(w, rerr)
		return
	}
	if item.Status != "archived" {
		if uerr := s.store.RecordKnowledgeItemUsage(ctx, item.ID, curEpoch, false, false, false, false, true, nowUnix); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
	}
	if aerr := s.store.ArchiveKnowledgeItem(ctx, item.ID, reason, nowUnix); aerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
		return
	}
	updated, gerr := s.store.GetKnowledgeItem(ctx, item.ID)
	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleRestoreKnowledgeItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "knowledge item id is required")
		return
	}
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()

	s.knowledgeMu.Lock()
	defer s.knowledgeMu.Unlock()

	item, err := s.store.GetKnowledgeItem(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrKnowledgeItemNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	scope := strings.TrimSpace(item.Scope)
	if scope == "" {
		scope = "global"
	}
	curEpoch, eerr := s.store.GetActivityEpoch(ctx, scope)
	if eerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
		return
	}

	if merr := s.restoreKnowledgeItemArtifact(ctx, item, curEpoch, nowUnix); merr != nil {
		writeKnowledgeError(w, merr)
		return
	}
	if rerr := s.store.RestoreKnowledgeItem(ctx, item.ID, curEpoch, nowUnix); rerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", rerr.Error())
		return
	}
	updated, gerr := s.store.GetKnowledgeItem(ctx, item.ID)
	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, updated)
}

func ruleNameFromKnowledgeItem(item db.KnowledgeItem) (string, bool) {
	ref := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(item.StorageRef)), "./")
	if rest, ok := strings.CutPrefix(ref, "rules/"); ok && rest != "" && !strings.Contains(rest, "/") {
		if clean, err := knowledge.ValidateRuleName(rest); err == nil {
			return clean, true
		}
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(item.ID), "rule:"); ok && rest != "" && !strings.Contains(rest, "/") {
		if clean, err := knowledge.ValidateRuleName(rest); err == nil {
			return clean, true
		}
	}
	return "", false
}

func skillSlugFromKnowledgeItem(item db.KnowledgeItem) string {
	if slug, ok := strings.CutPrefix(strings.TrimSpace(item.ID), "skill:"); ok && strings.TrimSpace(slug) != "" {
		return strings.TrimSpace(slug)
	}
	ref := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(item.StorageRef)), "./")
	if rest, ok := strings.CutPrefix(ref, "skills/"); ok {
		rest = strings.TrimSuffix(rest, "/SKILL.md")
		rest = strings.Trim(rest, "/")
		if rest != "" && !strings.Contains(rest, "/") {
			return rest
		}
	}
	return ""
}

func projectFactsContainsBullet(repoRoot, targetBullet string) bool {
	target := strings.TrimSpace(targetBullet)
	if target == "" || strings.TrimSpace(repoRoot) == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, knowledge.FactsFileRelPath))
	if err != nil {
		return false
	}
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(rawLine) == target {
			return true
		}
	}
	return false
}

func globalFactsContainsBullet(knowledgeDir, targetBullet string, nowUnix int64) bool {
	target := strings.TrimSpace(targetBullet)
	if target == "" || strings.TrimSpace(knowledgeDir) == "" {
		return false
	}
	facts, err := knowledge.ListGlobalFacts(knowledgeDir, nowUnix)
	if err != nil {
		return false
	}
	for _, gf := range facts {
		if formatted, ferr := knowledge.FormatStructuredFact(gf.Entry, gf.Meta); ferr == nil && "- "+formatted == target {
			return true
		}
		if strings.TrimSpace(gf.RawLine) == target {
			return true
		}
	}
	return false
}

func (s *Server) removeKnowledgeItemArtifact(ctx context.Context, item db.KnowledgeItem, reason string, curEpoch, nowUnix int64) error {
	switch item.ItemKind {
	case "path_gated_fact", "always_on_fact":
		if item.ProjectID != nil && strings.TrimSpace(*item.ProjectID) != "" {
			repoRoot, rerr := s.resolveProjectRootForGate(ctx, strings.TrimSpace(*item.ProjectID))
			if rerr != nil {
				return rerr
			}
			if repoRoot != "" {
				if _, stErr := os.Stat(filepath.Join(repoRoot, ".git")); stErr == nil {
					if _, _, remErr := knowledge.RemoveProjectFactLine(ctx, repoRoot, item.Content, reason, false); remErr != nil {
						return remErr
					}
				}
			}
			return nil
		}
		if strings.TrimSpace(s.cfg.KnowledgeDir) != "" {
			if _, remErr := knowledge.RemoveGlobalFactLine(s.cfg.KnowledgeDir, item.Content); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return remErr
			}
		}
		return nil

	case "path_gated_rule", "always_on_rule":
		if item.Origin == "config" || strings.TrimSpace(s.cfg.KnowledgeDir) == "" {
			return nil
		}
		ruleName, ok := ruleNameFromKnowledgeItem(item)
		if !ok {
			return nil
		}
		if _, derr := knowledge.DeleteRule(s.cfg.KnowledgeDir, s.configDir, ruleName, s.knowledgeLinterOptions(), s.knowledgeLoadOptions()); derr != nil {
			if errors.Is(derr, os.ErrNotExist) || errors.Is(derr, knowledge.ErrConfigManagedRule) {
				return nil
			}
			return derr
		}
		return nil

	case "skill":
		if item.Origin == "config" || strings.TrimSpace(s.cfg.KnowledgeDir) == "" {
			return nil
		}
		slug := skillSlugFromKnowledgeItem(item)
		if slug == "" {
			return nil
		}
		if derr := knowledge.DeleteSkillWithOptions(s.cfg.KnowledgeDir, s.configDir, slug, s.knowledgeLinterOptions(), s.knowledgeLoadOptions()); derr != nil && !errors.Is(derr, os.ErrNotExist) {
			return derr
		}
		return nil

	case "tool_macro":
		if macroID, ok := strings.CutPrefix(item.ID, "macro:"); ok && macroID != "" {
			if serr := s.store.SetToolMacroStatus(ctx, macroID, "archived", curEpoch, nowUnix); serr != nil && !errors.Is(serr, db.ErrToolMacroNotFound) {
				return serr
			}
		}
		return nil

	default:
		return nil
	}
}

func (s *Server) restoreKnowledgeItemArtifact(ctx context.Context, item db.KnowledgeItem, curEpoch, nowUnix int64) error {
	kopts := s.knowledgeLinterOptions()
	kopts.RequireCleanWorktree = false

	switch item.ItemKind {
	case "path_gated_fact", "always_on_fact":
		content := strings.TrimSpace(item.Content)
		if content == "" {
			return nil
		}
		entry, meta := knowledge.ParseStructuredFactLine(content)
		if strings.TrimSpace(entry) == "" {
			return nil
		}
		if item.ProjectID != nil && strings.TrimSpace(*item.ProjectID) != "" {
			repoRoot, rerr := s.resolveProjectRootForGate(ctx, strings.TrimSpace(*item.ProjectID))
			if rerr != nil {
				return rerr
			}
			if repoRoot != "" {
				if _, stErr := os.Stat(filepath.Join(repoRoot, ".git")); stErr == nil {
					if !projectFactsContainsBullet(repoRoot, content) {
						if _, aerr := knowledge.AppendStructuredFact(ctx, repoRoot, entry, meta, kopts); aerr != nil {
							return aerr
						}
					}
				}
			}
			return nil
		}
		if strings.TrimSpace(s.cfg.KnowledgeDir) != "" {
			if !globalFactsContainsBullet(s.cfg.KnowledgeDir, content, nowUnix) {
				if _, aerr := knowledge.AppendStructuredGlobalFact(ctx, s.cfg.KnowledgeDir, entry, meta, kopts); aerr != nil {
					return aerr
				}
			}
		}
		return nil

	case "path_gated_rule", "always_on_rule":
		if strings.TrimSpace(s.cfg.KnowledgeDir) == "" || strings.TrimSpace(item.Content) == "" {
			return nil
		}
		ruleName, ok := ruleNameFromKnowledgeItem(item)
		if !ok {
			return nil
		}
		return knowledge.WriteRule(s.cfg.KnowledgeDir, s.configDir, ruleName, item.Content, kopts, s.knowledgeLoadOptions())

	case "skill":
		if strings.TrimSpace(s.cfg.KnowledgeDir) == "" || strings.TrimSpace(item.Content) == "" {
			return nil
		}
		slug := skillSlugFromKnowledgeItem(item)
		if slug == "" {
			return nil
		}
		if _, werr := knowledge.WriteSkillWithOptions(s.cfg.KnowledgeDir, s.configDir, slug, item.Content, kopts, s.knowledgeLoadOptions()); werr != nil {
			return werr
		}
		return nil

	case "tool_macro":
		if macroID, ok := strings.CutPrefix(item.ID, "macro:"); ok && macroID != "" {
			if serr := s.store.SetToolMacroStatus(ctx, macroID, "active", curEpoch, nowUnix); serr != nil && !errors.Is(serr, db.ErrToolMacroNotFound) {
				return serr
			}
		}
		return nil

	default:
		return nil
	}
}

type opsMacroView struct {
	ID                string                  `json:"id"`
	Scope             string                  `json:"scope"`
	ProjectID         *string                 `json:"project_id"`
	Name              string                  `json:"name"`
	Description       string                  `json:"description"`
	Runner            string                  `json:"runner"`
	ReadOnly          bool                    `json:"read_only"`
	Origin            string                  `json:"origin"`
	ParamsSchemaJSON  string                  `json:"params_schema_json"`
	StepsJSON         string                  `json:"steps_json"`
	Params            []policy.MacroParamSpec `json:"params"`
	Steps             []string                `json:"steps"`
	FingerprintSHA256 string                  `json:"fingerprint_sha256,omitempty"`
	Status            string                  `json:"status"`
	Pinned            bool                    `json:"pinned"`
	CreatedEpoch      int64                   `json:"created_epoch"`
	LastUsedEpoch     int64                   `json:"last_used_epoch"`
	RunCount          int64                   `json:"run_count"`
	SuccessCount      int64                   `json:"success_count"`
	FailCount         int64                   `json:"fail_count"`
	CreatedAt         int64                   `json:"created_at"`
	UpdatedAt         int64                   `json:"updated_at"`
}

func gateRunnerForSpec(g config.GateSpec) string {
	lc := strings.TrimSpace(g.LockClass)
	be := strings.TrimSpace(g.Backend)
	if lc == "heavy" || strings.HasPrefix(lc, "device:") || be == "offload" {
		return "exec"
	}
	return "shell"
}

func parseOpsMacroParams(raw string) []policy.MacroParamSpec {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []policy.MacroParamSpec{}
	}
	var params []policy.MacroParamSpec
	if err := json.Unmarshal([]byte(trimmed), &params); err != nil || params == nil {
		return []policy.MacroParamSpec{}
	}
	return params
}

func parseOpsMacroSteps(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []string{}
	}
	var rawElems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawElems); err != nil {
		return []string{}
	}
	steps := make([]string, 0, len(rawElems))
	for _, elem := range rawElems {
		var s string
		if err := json.Unmarshal(elem, &s); err == nil {
			steps = append(steps, s)
			continue
		}
		var obj struct {
			Cmd string `json:"cmd"`
		}
		dec := json.NewDecoder(bytes.NewReader(elem))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&obj); err == nil && strings.TrimSpace(obj.Cmd) != "" {
			steps = append(steps, obj.Cmd)
		}
	}
	return steps
}

func (s *Server) lookupOpsMacroOrigin(ctx context.Context, macroID string) string {
	if s.store == nil || strings.TrimSpace(macroID) == "" {
		return "auto_macro"
	}
	item, err := s.store.GetKnowledgeItem(ctx, "macro:"+macroID)
	if err != nil {
		if !errors.Is(err, db.ErrKnowledgeItemNotFound) {
			s.reportErr(err)
		}
		return "auto_macro"
	}
	if orig := strings.TrimSpace(item.Origin); orig != "" {
		return orig
	}
	return "auto_macro"
}

func (s *Server) buildOpsMacroView(ctx context.Context, m db.ToolMacro) opsMacroView {
	return opsMacroView{
		ID:                m.ID,
		Scope:             m.Scope,
		ProjectID:         m.ProjectID,
		Name:              m.Name,
		Description:       m.Description,
		Runner:            m.Runner,
		ReadOnly:          m.ReadOnly,
		Origin:            s.lookupOpsMacroOrigin(ctx, m.ID),
		ParamsSchemaJSON:  m.ParamsSchemaJSON,
		StepsJSON:         m.StepsJSON,
		Params:            parseOpsMacroParams(m.ParamsSchemaJSON),
		Steps:             parseOpsMacroSteps(m.StepsJSON),
		FingerprintSHA256: m.FingerprintSHA256,
		Status:            m.Status,
		Pinned:            m.Pinned,
		CreatedEpoch:      m.CreatedEpoch,
		LastUsedEpoch:     m.LastUsedEpoch,
		RunCount:          m.RunCount,
		SuccessCount:      m.SuccessCount,
		FailCount:         m.FailCount,
		CreatedAt:         m.CreatedAt,
		UpdatedAt:         m.UpdatedAt,
	}
}

func (s *Server) loadProjectGateMacros(ctx context.Context, projectID, explicitWorktree string) []opsMacroView {
	type target struct {
		id       string
		rootPath string
	}
	var targets []target
	if pid := strings.TrimSpace(projectID); pid != "" {
		root := strings.TrimSpace(explicitWorktree)
		if root == "" {
			if pc, ok := s.projectConfigByID(pid); ok {
				root = strings.TrimSpace(pc.RootPath)
			}
		}
		if root != "" {
			targets = append(targets, target{id: pid, rootPath: root})
		}
	} else {
		_, projList, perr := s.loadProjectMap(ctx)
		if perr != nil {
			s.reportErr(perr)
		}
		if len(projList) == 0 {
			deleted, derr := s.store.LoadDeletedProjectIDs(ctx)
			if derr != nil {
				s.reportErr(derr)
			} else {
				for _, pc := range s.cfg.Projects {
					if deleted[strings.TrimSpace(pc.ID)] {
						continue
					}
					targets = append(targets, target{id: pc.ID, rootPath: strings.TrimSpace(pc.RootPath)})
				}
			}
		} else {
			for _, pv := range projList {
				targets = append(targets, target{id: pv.ID, rootPath: strings.TrimSpace(pv.RootPath)})
			}
		}
	}

	var out []opsMacroView
	seen := make(map[string]bool)
	for _, tgt := range targets {
		if tgt.rootPath == "" {
			continue
		}
		cfgPath := filepath.Join(tgt.rootPath, ".ace", "project.toml")
		repoCfg, err := config.LoadProjectRepoConfig(cfgPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				s.reportErr(err)
			}
			continue
		}
		sc := "project:" + tgt.id
		for _, g := range repoCfg.Gates {
			gName := strings.TrimSpace(g.Name)
			gCmd := strings.TrimSpace(g.Cmd)
			if gName == "" || gCmd == "" {
				continue
			}
			fullName := "gate:" + gName
			dedupKey := sc + "\x00" + fullName
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			stepsBytes, merr := json.Marshal([]string{gCmd})
			if merr != nil {
				s.reportErr(merr)
				continue
			}
			pidCopy := tgt.id
			out = append(out, opsMacroView{
				ID:               fullName,
				Scope:            sc,
				ProjectID:        &pidCopy,
				Name:             fullName,
				Description:      fmt.Sprintf("Project verification gate %q (%s)", gName, gCmd),
				Runner:           gateRunnerForSpec(g),
				ReadOnly:         false,
				Origin:           "config",
				ParamsSchemaJSON: "[]",
				StepsJSON:        string(stepsBytes),
				Params:           []policy.MacroParamSpec{},
				Steps:            []string{gCmd},
				Status:           "active",
				Pinned:           true,
			})
		}
	}
	return out
}

func (s *Server) handleListMacros(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rawProjectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	scope, epochScope, normalizedProjID := normalizeOpsScope(rawProjectID)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && status != "active" && status != "archived" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "status must be active or archived")
		return
	}

	epoch, err := s.store.GetActivityEpoch(ctx, epochScope)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	macros := make([]opsMacroView, 0)
	shadowed := make(map[string]bool)
	if (status == "" || status == "active") && rawProjectID != "global" {
		for _, gm := range s.loadProjectGateMacros(ctx, normalizedProjID, "") {
			shadowed[gm.Scope+"\x00"+gm.Name] = true
			macros = append(macros, gm)
		}
	}

	dbMacros, err := s.store.ListToolMacros(ctx, scope, status)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	for _, m := range dbMacros {
		if m.Status == "active" && shadowed[m.Scope+"\x00"+m.Name] {
			continue
		}
		macros = append(macros, s.buildOpsMacroView(ctx, m))
	}

	sort.Slice(macros, func(i, j int) bool {
		if macros[i].Pinned != macros[j].Pinned {
			return macros[i].Pinned
		}
		iCfg := macros[i].Origin == "config"
		jCfg := macros[j].Origin == "config"
		if iCfg != jCfg {
			return iCfg
		}
		if macros[i].Scope != macros[j].Scope {
			return macros[i].Scope < macros[j].Scope
		}
		if macros[i].Name != macros[j].Name {
			return macros[i].Name < macros[j].Name
		}
		return macros[i].ID < macros[j].ID
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"epoch":  epoch,
		"macros": macros,
	})
}

func (s *Server) handlePinMacro(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "macro id is required")
		return
	}
	if strings.HasPrefix(id, "gate:") {
		writeJSONError(w, http.StatusConflict, "config_managed_macro", "project.toml gate macros are pinned by configuration")
		return
	}
	var req struct {
		Pinned *bool `json:"pinned"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Pinned == nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "pinned boolean is required")
		return
	}
	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()
	if err := s.store.SetToolMacroPinned(ctx, id, *req.Pinned, nowUnix); err != nil {
		switch {
		case errors.Is(err, db.ErrToolMacroNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, db.ErrInvalidToolMacro):
			writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		}
		return
	}
	if kerr := s.store.SetKnowledgeItemPinned(ctx, "macro:"+id, *req.Pinned, nowUnix); kerr != nil && !errors.Is(kerr, db.ErrKnowledgeItemNotFound) {
		s.reportErr(kerr)
	}
	updated, err := s.store.GetToolMacroByID(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, s.buildOpsMacroView(ctx, updated))
}

func (s *Server) handleArchiveMacro(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "macro id is required")
		return
	}
	if strings.HasPrefix(id, "gate:") {
		writeJSONError(w, http.StatusConflict, "config_managed_macro", "project.toml gate macros cannot be archived")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "human_archived"
	}

	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()
	m, err := s.store.GetToolMacroByID(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrToolMacroNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	scope := strings.TrimSpace(m.Scope)
	if scope == "" {
		scope = "global"
	}
	curEpoch, eerr := s.store.GetActivityEpoch(ctx, scope)
	if eerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
		return
	}
	if serr := s.store.SetToolMacroStatus(ctx, id, "archived", curEpoch, nowUnix); serr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
		return
	}
	if m.Status != "archived" {
		if uerr := s.store.RecordKnowledgeItemUsage(ctx, "macro:"+id, curEpoch, false, false, false, false, true, nowUnix); uerr != nil && !errors.Is(uerr, db.ErrKnowledgeItemNotFound) {
			s.reportErr(uerr)
		}
	}
	if aerr := s.store.ArchiveKnowledgeItem(ctx, "macro:"+id, reason, nowUnix); aerr != nil && !errors.Is(aerr, db.ErrKnowledgeItemNotFound) {
		s.reportErr(aerr)
	}
	updated, gerr := s.store.GetToolMacroByID(ctx, id)
	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, s.buildOpsMacroView(ctx, updated))
}

func (s *Server) handleRestoreMacro(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "macro id is required")
		return
	}
	if strings.HasPrefix(id, "gate:") {
		writeJSONError(w, http.StatusConflict, "config_managed_macro", "project.toml gate macros are always active")
		return
	}
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	ctx := r.Context()
	nowUnix := s.clock.Now().Unix()
	m, err := s.store.GetToolMacroByID(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrToolMacroNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	scope := strings.TrimSpace(m.Scope)
	if scope == "" {
		scope = "global"
	}
	curEpoch, eerr := s.store.GetActivityEpoch(ctx, scope)
	if eerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
		return
	}
	if serr := s.store.SetToolMacroStatus(ctx, id, "active", curEpoch, nowUnix); serr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
		return
	}
	if rerr := s.store.RestoreKnowledgeItem(ctx, "macro:"+id, curEpoch, nowUnix); rerr != nil && !errors.Is(rerr, db.ErrKnowledgeItemNotFound) {
		s.reportErr(rerr)
	}
	updated, gerr := s.store.GetToolMacroByID(ctx, id)
	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", gerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, s.buildOpsMacroView(ctx, updated))
}
