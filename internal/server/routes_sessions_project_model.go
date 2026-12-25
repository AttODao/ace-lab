package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/ship"
)

func (s *Server) handlePatchSessionModel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		ModelID           string `json:"model_id"`
		EngineID          string `json:"engine_id"`
		BehaviorProfileID string `json:"behavior_profile_id"`
		DryRun            bool   `json:"dry_run"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	modelID := strings.TrimSpace(req.ModelID)
	if modelID == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "model_id is required")
		return
	}
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if disallowed, derr := s.isModelDisallowed(modelID); derr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
		return
	} else if disallowed {
		writeJSONError(w, http.StatusUnprocessableEntity, "disallowed_model", fmt.Sprintf("model %q is disallowed by routing policy", modelID))
		return
	}

	engineID := row.EngineID
	if strings.TrimSpace(req.EngineID) != "" {
		engineID = strings.TrimSpace(req.EngineID)
	}
	if _, ok := s.bundle.Engines.Engines[engineID]; !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_engine", fmt.Sprintf("unknown engine_id %q", engineID))
		return
	}
	profID := row.BehaviorProfileID
	if strings.TrimSpace(req.BehaviorProfileID) != "" {
		profID = strings.TrimSpace(req.BehaviorProfileID)
	}
	if _, ok := s.bundle.Profiles[profID]; !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_profile", fmt.Sprintf("unknown behavior_profile_id %q", profID))
		return
	}

	kvPreserved := engineID == row.EngineID && modelID == row.ModelID && profID == row.BehaviorProfileID
	prefixRebuilt := !kvPreserved
	if req.DryRun {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"dry_run":             true,
			"kv_preserved":        kvPreserved,
			"prefix_rebuilt":      prefixRebuilt,
			"engine_id":           engineID,
			"model_id":            modelID,
			"behavior_profile_id": profID,
		})
		return
	}
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		writeJSONError(w, http.StatusConflict, "session_busy", "cannot switch model while session is "+row.AttentionState)
		return
	}

	nowUnix := s.clock.Now().Unix()
	if prefixRebuilt {
		s.stopSessionResources(ctx, id)
		if _, uerr := s.store.Writer().ExecContext(ctx, `
			UPDATE sessions
			SET engine_id = ?, model_id = ?, behavior_profile_id = ?,
			    acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
			WHERE id = ?;`,
			engineID, modelID, profID, nowUnix, id,
		); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: fmt.Sprintf("Model switched to %s (%s); prefix rebuilt.", modelID, engineID),
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":          id,
		"kv_preserved":        kvPreserved,
		"prefix_rebuilt":      prefixRebuilt,
		"engine_id":           engineID,
		"model_id":            modelID,
		"behavior_profile_id": profID,
	})
}

func (s *Server) handlePatchSessionProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		PrimaryProjectID *string  `json:"primary_project_id"`
		LinkedProjectIDs []string `json:"linked_project_ids"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}

	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	// Active turn guard: never invalidate a live worker CWD mid-turn.
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		writeJSONError(w, http.StatusConflict, "session_busy", "cannot promote or change project while session is "+row.AttentionState)
		return
	}

	var curPrimary *string
	if row.PrimaryProjectID != nil && *row.PrimaryProjectID != "" {
		v := *row.PrimaryProjectID
		curPrimary = &v
	}
	var newPrimary *string
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		v := strings.TrimSpace(*req.PrimaryProjectID)
		newPrimary = &v
	}

	switch {
	case curPrimary == nil && newPrimary != nil:
	case curPrimary == nil && newPrimary == nil:
	case curPrimary != nil && newPrimary != nil && *curPrimary == *newPrimary:
	default:
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project_transition", "cannot demote or re-home primary_project_id")
		return
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if newPrimary != nil {
		if _, ok := projMap[*newPrimary]; !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown primary_project_id %q", *newPrimary))
			return
		}
	}
	for _, lid := range req.LinkedProjectIDs {
		if lid != "" {
			if _, ok := projMap[lid]; !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown linked_project_id %q", lid))
				return
			}
		}
	}

	var newWorktree string
	var newBranch *string
	importedFiles := []string{}
	skippedSymlinks := []string{}
	promoted := curPrimary == nil && newPrimary != nil

	if promoted {
		s.stopSessionResources(ctx, id)
		pv := projMap[*newPrimary]
		scratchDir := row.WorktreePath
		if scratchDir == "" {
			scratchDir = s.scratchDirForSession(id)
		}
		wtRes, perr := ship.PreparePromotedWorktree(ctx, pv.RootPath, s.worktreesRoot(), *newPrimary, id, scratchDir)
		if perr != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "worktree_prepare_failed", perr.Error())
			return
		}
		newWorktree = wtRes.WorktreePath
		branch := wtRes.Branch
		newBranch = &branch
		importedFiles = wtRes.ImportedFiles
		skippedSymlinks = wtRes.SkippedSymlinks
	}

	beforeSeq := s.latestEventSeq(ctx, id)
	nowUnix := s.clock.Now().Unix()
	if err := s.store.PromoteSessionProjectTx(ctx, db.PromoteSessionParams{
		SessionID:        id,
		PrimaryProjectID: newPrimary,
		LinkedProjectIDs: req.LinkedProjectIDs,
		WorktreePath:     newWorktree,
		GitBranch:        newBranch,
		NowUnix:          nowUnix,
	}); err != nil {
		if promoted && newWorktree != "" {
			if pv, ok := projMap[*newPrimary]; ok {
				branch := ""
				if newBranch != nil {
					branch = *newBranch
				}
				s.removeManagedWorktree(ctx, pv.RootPath, newWorktree, branch)
			}
		}
		switch {
		case errors.Is(err, db.ErrSessionBusyCannotPromote):
			writeJSONError(w, http.StatusConflict, "session_busy", err.Error())
		case errors.Is(err, db.ErrInvalidProjectTransition), errors.Is(err, db.ErrProjectNotFound):
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_project_transition", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		}
		return
	}

	s.publishEventsAfter(ctx, id, beforeSeq)

	if promoted {
		if rerr := s.removeSessionScratchDir(id); rerr != nil {
			s.reportErr(rerr)
		}
	}

	updated, err := s.loadSessionRow(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !promoted {
		pctx := s.buildPolicyContext(ctx, updated)
		if s.mcp != nil {
			s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
				pc.LinkedProjectPaths = pctx.LinkedProjectPaths
			})
		}
		if s.acp != nil {
			s.acp.UpdateSessionPolicyContext(id, func(pc *policy.SessionContext) {
				pc.LinkedProjectPaths = pctx.LinkedProjectPaths
			})
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"session":          toSessionView(updated, projMap),
		"imported_files":   importedFiles,
		"skipped_symlinks": skippedSymlinks,
		"git_branch":       updated.GitBranch,
	})
}
