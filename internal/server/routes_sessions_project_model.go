package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/BurntSushi/toml"
	"github.com/oklog/ulid/v2"
)

type patchModelRequest struct {
	ModelID           string  `json:"model_id"`
	EngineID          string  `json:"engine_id"`
	BehaviorProfileID string  `json:"behavior_profile_id"`
	Effort            *string `json:"effort"`
	DryRun            bool    `json:"dry_run"`
}

func (s *Server) handlePatchSessionModel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req patchModelRequest
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	reqModel := strings.TrimSpace(req.ModelID)
	if reqModel == "" && req.Effort == nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "model_id or effort is required")
		return
	}

	// The level-1 per-session state-transition mutex serialises the model switch against
	// concurrent send / rewind / delete / project promotion so exactly one transition wins
	// and a rejected switch leaves zero partial mutations. The critical section ends before
	// stopSessionResources because tearing down a live worker is long-running work.
	stopResources := false
	terr := s.coordinator().WithTransition(ctx, id, func(tctx context.Context) error {
		s.applySessionModelPatch(tctx, w, id, req, reqModel, &stopResources)
		return nil
	})
	if terr != nil {
		writeJSONError(w, http.StatusRequestTimeout, "request_canceled", "request canceled while waiting for the session state transition lock")
		return
	}
	if stopResources {
		s.stopSessionResources(ctx, id)
	}
}

// applySessionModelPatch validates and applies a PATCH /api/v1/sessions/{id}/model request
// while the caller holds the per-session state-transition mutex. It writes the HTTP response
// itself and sets *stopResources when the caller must tear down the session's live worker
// resources after the mutex has been released.
func (s *Server) applySessionModelPatch(ctx context.Context, w http.ResponseWriter, id string, req patchModelRequest, reqModel string, stopResources *bool) {
	row, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}

	modelID := reqModel
	if modelID == "" {
		modelID = row.ModelID
	}
	if disallowed, derr := s.isModelDisallowed(modelID); derr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
		return
	} else if disallowed {
		writeJSONError(w, http.StatusUnprocessableEntity, "disallowed_model", fmt.Sprintf("model %q is disallowed by routing policy", modelID))
		return
	}

	effBundle := s.effectiveBundle()
	reqEngine := strings.TrimSpace(req.EngineID)
	reqProf := strings.TrimSpace(req.BehaviorProfileID)
	engineID := row.EngineID
	profID := row.BehaviorProfileID
	if reqModel != "" {
		if reqEngine != "" {
			engineID = reqEngine
			if reqProf == "" && (reqModel != row.ModelID || engineID != row.EngineID) {
				if cat, hasCat := effBundle.FindModelCatalogEntry(engineID, modelID); hasCat && strings.TrimSpace(cat.BehaviorProfile) != "" {
					profID = strings.TrimSpace(cat.BehaviorProfile)
				}
			}
		} else if reqModel != row.ModelID {
			if cat, hasCat := effBundle.FindModelCatalogEntry("", modelID); hasCat {
				if strings.TrimSpace(cat.Engine) != "" {
					engineID = strings.TrimSpace(cat.Engine)
				}
				if reqProf == "" && strings.TrimSpace(cat.BehaviorProfile) != "" {
					profID = strings.TrimSpace(cat.BehaviorProfile)
				}
			}
		}
	} else if reqEngine != "" {
		engineID = reqEngine
	}
	if reqProf != "" {
		profID = reqProf
	}
	if _, ok := s.bundle.Engines.Engines[engineID]; !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "unknown_engine", fmt.Sprintf("unknown engine_id %q", engineID))
		return
	}
	if _, ok := s.EffectiveProfileByID(profID); !ok {
		if reqProf == "" {
			if eff := s.EffectiveProfile(profID, engineID, modelID); eff.ProfileID != "" {
				if _, eok := s.EffectiveProfileByID(eff.ProfileID); eok {
					profID = eff.ProfileID
					ok = true
				}
			}
		}
		if !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_profile", fmt.Sprintf("unknown behavior_profile_id %q", profID))
			return
		}
	}
	effProf := s.EffectiveProfile(profID, engineID, modelID)
	if row.Mode == "act" && effProf.EditStrategy.Mode == "read_only" {
		profName := effProf.ProfileID
		if profName == "" {
			profName = profID
		}
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_profile", fmt.Sprintf("behavior_profile %q is read_only and cannot be used in act mode", profName))
		return
	}

	cat, hasCat := effBundle.FindModelCatalogEntry(engineID, modelID)
	var nextEffort string
	if req.Effort != nil {
		val := strings.TrimSpace(*req.Effort)
		if val != "" {
			if !config.IsValidEffortLevel(val) {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_effort", fmt.Sprintf("invalid effort %q", val))
				return
			}
			if hasCat && (len(cat.Efforts) == 0 || !slices.Contains(cat.Efforts, val)) {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_effort", fmt.Sprintf("effort %q is not supported by model %q", val, modelID))
				return
			}
			nextEffort = val
		} else if hasCat && len(cat.Efforts) > 0 {
			nextEffort = strings.TrimSpace(cat.DefaultEffort)
		}
	} else {
		if hasCat {
			if len(cat.Efforts) == 0 {
				nextEffort = ""
			} else if row.Effort != "" && slices.Contains(cat.Efforts, row.Effort) {
				nextEffort = row.Effort
			} else {
				nextEffort = strings.TrimSpace(cat.DefaultEffort)
			}
		} else {
			nextEffort = row.Effort
		}
	}

	modelTupleSame := row.EngineID == engineID && row.ModelID == modelID && row.BehaviorProfileID == profID
	kvPreserved := modelTupleSame
	prefixRebuilt := !modelTupleSame
	if req.DryRun {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"dry_run":             true,
			"kv_preserved":        kvPreserved,
			"prefix_rebuilt":      prefixRebuilt,
			"engine_id":           engineID,
			"model_id":            modelID,
			"behavior_profile_id": profID,
			"effort":              nextEffort,
		})
		return
	}
	if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
		writeJSONError(w, http.StatusConflict, "session_busy", "cannot switch model while session is "+row.AttentionState)
		return
	}

	nowUnix := s.clock.Now().Unix()
	publishSessionUpdated := func(summary string) {
		payloadBytes, merr := json.Marshal(map[string]any{
			"engine_id":           engineID,
			"model_id":            modelID,
			"behavior_profile_id": profID,
			"effort":              nextEffort,
		})
		if merr != nil {
			s.reportErr(merr)
			return
		}
		s.bus.Publish(notifyEventFromRecord(0, id, row.TurnCount, 1, "session_updated", summary, string(payloadBytes), nowUnix))
	}

	if modelTupleSame {
		if row.Effort != nextEffort {
			res, uerr := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET effort = ?, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
				nextEffort, nowUnix, id,
			)
			if uerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
				return
			}
			affected, aerr := res.RowsAffected()
			if aerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
				return
			}
			if affected == 0 {
				cur, lerr := s.loadSessionRow(ctx, id)
				if errors.Is(lerr, db.ErrSessionNotFound) {
					writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
					return
				}
				if lerr != nil {
					writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
					return
				}
				writeJSONError(w, http.StatusConflict, "session_busy", "cannot switch model while session is "+cur.AttentionState)
				return
			}
			if s.acp != nil {
				if uerr := s.acp.UpdateSessionEffort(ctx, id, nextEffort); uerr != nil {
					s.reportErr(uerr)
				}
			}
			publishSessionUpdated(fmt.Sprintf("Effort updated to %s.", nextEffort))
		}
	} else {
		res, uerr := s.store.Writer().ExecContext(ctx, `
			UPDATE sessions
			SET engine_id = ?, model_id = ?, behavior_profile_id = ?, effort = ?,
			    acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
			WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
			engineID, modelID, profID, nextEffort, nowUnix, id,
		)
		if uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", aerr.Error())
			return
		}
		if affected == 0 {
			cur, lerr := s.loadSessionRow(ctx, id)
			if errors.Is(lerr, db.ErrSessionNotFound) {
				writeJSONError(w, http.StatusNotFound, "not_found", "session not found")
				return
			}
			if lerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", lerr.Error())
				return
			}
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot switch model while session is "+cur.AttentionState)
			return
		}
		// Tear down the live worker only after the caller releases the transition mutex.
		*stopResources = true
		summary := fmt.Sprintf("Model switched to %s (%s); prefix rebuilt.", modelID, engineID)
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: summary,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		publishSessionUpdated(summary)
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":          id,
		"kv_preserved":        kvPreserved,
		"prefix_rebuilt":      prefixRebuilt,
		"engine_id":           engineID,
		"model_id":            modelID,
		"behavior_profile_id": profID,
		"effort":              nextEffort,
	})
}

type optionalField struct {
	Set    bool
	IsNull bool
	Raw    json.RawMessage
}

func (o *optionalField) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	o.IsNull = bytes.Equal(trimmed, []byte("null"))
	o.Raw = append(o.Raw[:0], trimmed...)
	return nil
}

func decodeStrictJSONBytes(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func (s *Server) handlePatchSessionProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		PrimaryProjectID optionalField `json:"primary_project_id"`
		LinkedProjectIDs optionalField `json:"linked_project_ids"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}

	var primaryPtr *string
	if req.PrimaryProjectID.Set && !req.PrimaryProjectID.IsNull {
		var pid string
		if err := json.Unmarshal(req.PrimaryProjectID.Raw, &pid); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid primary_project_id: "+err.Error())
			return
		}
		if trimmed := strings.TrimSpace(pid); trimmed != "" {
			primaryPtr = &trimmed
		}
	}

	var linked []string
	if req.LinkedProjectIDs.Set {
		if req.LinkedProjectIDs.IsNull {
			linked = []string{}
		} else {
			if err := json.Unmarshal(req.LinkedProjectIDs.Raw, &linked); err != nil {
				writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid linked_project_ids: "+err.Error())
				return
			}
			if linked == nil {
				linked = []string{}
			}
		}
	}

	// The level-1 per-session state-transition mutex serialises the project transition
	// against concurrent send / rewind / delete / model switching so exactly one transition
	// wins and a rejected update leaves zero partial mutations.
	terr := s.coordinator().WithTransition(ctx, id, func(tctx context.Context) error {
		res, status, code, uerr := s.updateSessionProjects(tctx, id, primaryPtr, req.PrimaryProjectID.Set, linked, req.LinkedProjectIDs.Set)
		if uerr != nil {
			if status == 0 {
				status = http.StatusInternalServerError
			}
			if code == "" {
				code = "internal_error"
			}
			writeJSONError(w, status, code, uerr.Error())
			return nil
		}
		s.writeJSON(w, http.StatusOK, res)
		return nil
	})
	if terr != nil {
		writeJSONError(w, http.StatusRequestTimeout, "request_canceled", "request canceled while waiting for the session state transition lock")
		return
	}
}

// validateSessionProjectRefsInTx verifies that every referenced project exists, returning
// db.ErrProjectNotFound for the first unknown id. Project ownership itself is indexed by
// session_project_tokens, which SyncSessionProjectTokensTx and the sessions_project_tokens_au
// trigger keep in lockstep, so no events_fts rows are touched here.
func validateSessionProjectRefsInTx(ctx context.Context, tx *sql.Tx, primaryID sql.NullString, linkedIDs []string) error {
	if primaryID.Valid && primaryID.String != "" {
		if err := ensureProjectExistsInTx(ctx, tx, primaryID.String); err != nil {
			return err
		}
	}
	for _, lid := range linkedIDs {
		if err := ensureProjectExistsInTx(ctx, tx, lid); err != nil {
			return err
		}
	}
	return nil
}

// ensureProjectExistsInTx returns db.ErrProjectNotFound when projectID is absent from projects.
func ensureProjectExistsInTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	var mono string
	if err := tx.QueryRowContext(ctx, `SELECT monogram FROM projects WHERE id = ?;`, projectID).Scan(&mono); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", db.ErrProjectNotFound, projectID)
		}
		return fmt.Errorf("server: lookup project %s: %w", projectID, err)
	}
	return nil
}

// syncSessionProjectTokensForSessionsTx recomputes session_project_tokens for each session so
// project filtering and search stay correct after a project rename or deletion. Historical
// events_fts rows are never rewritten: events_fts.project_tokens stays blank and every project
// filter resolves through session_project_tokens at query time.
func syncSessionProjectTokensForSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string) error {
	for _, sid := range sessionIDs {
		if err := db.SyncSessionProjectTokensTx(ctx, tx, sid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) refreshLiveLinkedPolicyForSessions(ctx context.Context, sessionIDs []string) {
	if len(sessionIDs) == 0 || (s.mcp == nil && s.acp == nil) {
		return
	}
	for _, sid := range sessionIDs {
		row, err := s.loadSessionRow(ctx, sid)
		if err != nil {
			if !errors.Is(err, db.ErrSessionNotFound) {
				s.reportErr(err)
			}
			continue
		}
		pctx := s.buildPolicyContext(ctx, row)
		if s.mcp != nil {
			s.mcp.UpdateSessionPolicy(sid, func(pc *policy.SessionContext) {
				pc.LinkedProjectPaths = pctx.LinkedProjectPaths
			})
		}
		if s.acp != nil {
			s.acp.UpdateSessionPolicyContext(sid, func(pc *policy.SessionContext) {
				pc.LinkedProjectPaths = pctx.LinkedProjectPaths
			})
		}
	}
}

func (s *Server) updateSessionLinkedProjectsTx(ctx context.Context, id string, curPrimary *string, effectiveLinked []string, nowUnix int64) (int, string, error) {
	linkedBytes, merr := json.Marshal(effectiveLinked)
	if merr != nil {
		return http.StatusInternalServerError, "internal_error", merr
	}
	tx, terr := s.store.Writer().BeginTx(ctx, nil)
	if terr != nil {
		return http.StatusInternalServerError, "db_error", terr
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()

	var txPrimary sql.NullString
	if qerr := tx.QueryRowContext(ctx, `SELECT primary_project_id FROM sessions WHERE id = ?;`, id).Scan(&txPrimary); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			return http.StatusNotFound, "not_found", fmt.Errorf("%w: %s", db.ErrSessionNotFound, id)
		}
		return http.StatusInternalServerError, "db_error", qerr
	}
	var txPrimaryPtr *string
	if txPrimary.Valid && txPrimary.String != "" {
		v := txPrimary.String
		txPrimaryPtr = &v
	}
	if (txPrimaryPtr == nil) != (curPrimary == nil) || (txPrimaryPtr != nil && curPrimary != nil && *txPrimaryPtr != *curPrimary) {
		return http.StatusConflict, "session_conflict", errors.New("session primary_project_id changed concurrently")
	}

	if tokErr := validateSessionProjectRefsInTx(ctx, tx, txPrimary, effectiveLinked); tokErr != nil {
		if errors.Is(tokErr, db.ErrProjectNotFound) {
			return http.StatusUnprocessableEntity, "unknown_project", tokErr
		}
		return http.StatusInternalServerError, "db_error", tokErr
	}
	if _, uerr := tx.ExecContext(ctx,
		`UPDATE sessions SET linked_project_ids = ?, updated_at = ? WHERE id = ?;`,
		string(linkedBytes), nowUnix, id,
	); uerr != nil {
		return http.StatusInternalServerError, "db_error", uerr
	}
	if serr := db.SyncSessionProjectTokensTx(ctx, tx, id); serr != nil {
		return http.StatusInternalServerError, "db_error", serr
	}
	if cerr := tx.Commit(); cerr != nil {
		return http.StatusInternalServerError, "db_error", cerr
	}
	committed = true
	return http.StatusOK, "", nil
}

func (s *Server) validatedScratchImportDir(cand string) string {
	trimmed := strings.TrimSpace(cand)
	if trimmed == "" || strings.TrimSpace(s.cfg.DataDir) == "" {
		return ""
	}
	scratchRoot := filepath.Clean(filepath.Join(s.cfg.DataDir, "scratch"))
	resolvedRoot := scratchRoot
	if evalRoot, err := filepath.EvalSymlinks(scratchRoot); err == nil {
		resolvedRoot = filepath.Clean(evalRoot)
	}
	cleanCand := filepath.Clean(trimmed)
	info, lerr := os.Lstat(cleanCand)
	if errors.Is(lerr, os.ErrNotExist) {
		if isStrictWithinPath(cleanCand, scratchRoot) || isStrictWithinPath(cleanCand, resolvedRoot) {
			return cleanCand
		}
		return ""
	}
	if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ""
	}
	evalCand, err := filepath.EvalSymlinks(cleanCand)
	if err != nil {
		return ""
	}
	evalCand = filepath.Clean(evalCand)
	if !isStrictWithinPath(evalCand, resolvedRoot) {
		return ""
	}
	return evalCand
}

func (s *Server) updateSessionProjects(ctx context.Context, sessionID string, primaryPtr *string, hasPrimary bool, linkedIDs []string, hasLinked bool) (map[string]any, int, string, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil, http.StatusBadRequest, "bad_request", errors.New("session_id is required")
	}
	if !hasPrimary && !hasLinked {
		return nil, http.StatusBadRequest, "bad_request", errors.New("primary_project_id or linked_project_ids is required")
	}

	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			return nil, http.StatusNotFound, "not_found", err
		}
		return nil, http.StatusInternalServerError, "db_error", err
	}
	if isSideSessionRow(row) {
		return nil, http.StatusUnprocessableEntity, "side_session_read_only", errors.New("side sessions inherit projects from their parent session and cannot be modified directly")
	}

	var curPrimary *string
	if row.PrimaryProjectID != nil && *row.PrimaryProjectID != "" {
		v := *row.PrimaryProjectID
		curPrimary = &v
	}
	var newPrimary *string
	if hasPrimary {
		if primaryPtr != nil && strings.TrimSpace(*primaryPtr) != "" {
			v := strings.TrimSpace(*primaryPtr)
			newPrimary = &v
		}
	} else {
		newPrimary = curPrimary
	}

	switch {
	case curPrimary == nil && newPrimary != nil:
	case curPrimary == nil && newPrimary == nil:
	case curPrimary != nil && newPrimary != nil && *curPrimary == *newPrimary:
	default:
		return nil, http.StatusUnprocessableEntity, "invalid_project_transition", errors.New("cannot demote or re-home primary_project_id")
	}

	promoted := curPrimary == nil && newPrimary != nil
	// Active turn guard: never invalidate a live worker CWD mid-turn during primary promotion.
	// Read-only linked_project_ids updates without promotion are allowed live mid-turn.
	if promoted && (row.AttentionState == "running" || row.AttentionState == "waiting_exec") {
		return nil, http.StatusConflict, "session_busy", errors.New("cannot promote or change project while session is " + row.AttentionState)
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	if newPrimary != nil {
		if _, ok := projMap[*newPrimary]; !ok {
			return nil, http.StatusUnprocessableEntity, "unknown_project", fmt.Errorf("unknown primary_project_id %q", *newPrimary)
		}
	}

	var effectiveLinked []string
	if hasLinked {
		seen := make(map[string]bool, len(linkedIDs))
		effectiveLinked = make([]string, 0, len(linkedIDs))
		for _, rawLid := range linkedIDs {
			lid := strings.TrimSpace(rawLid)
			if lid == "" {
				continue
			}
			if _, ok := projMap[lid]; !ok {
				return nil, http.StatusUnprocessableEntity, "unknown_project", fmt.Errorf("unknown linked_project_id %q", lid)
			}
			if (newPrimary != nil && lid == *newPrimary) || seen[lid] {
				continue
			}
			seen[lid] = true
			effectiveLinked = append(effectiveLinked, lid)
		}
	} else {
		var curLinked []string
		if row.LinkedProjectIDs != "" && row.LinkedProjectIDs != "[]" {
			if jerr := json.Unmarshal([]byte(row.LinkedProjectIDs), &curLinked); jerr != nil {
				curLinked = nil
			}
		}
		seen := make(map[string]bool, len(curLinked))
		effectiveLinked = make([]string, 0, len(curLinked))
		for _, rawLid := range curLinked {
			lid := strings.TrimSpace(rawLid)
			if lid == "" || (newPrimary != nil && lid == *newPrimary) || seen[lid] {
				continue
			}
			if _, ok := projMap[lid]; !ok {
				continue
			}
			seen[lid] = true
			effectiveLinked = append(effectiveLinked, lid)
		}
	}

	nowUnix := s.clock.Now().Unix()
	importedFiles := []string{}
	skippedSymlinks := []string{}

	if promoted {
		pv := projMap[*newPrimary]
		scratchDir := strings.TrimSpace(row.WorktreePath)
		if scratchDir == "" {
			scratchDir = s.scratchDirForSession(id)
		}
		scratchDir = s.validatedScratchImportDir(scratchDir)
		var promoteOpts ship.PromoteOptions
		if s.worktreeIncludeFn != nil {
			expectedWT := ship.PromotedWorktreePath(s.worktreesRoot(), *newPrimary, id)
			incOpts, ierr := s.worktreeIncludeFn(*newPrimary, pv.RootPath, expectedWT)
			if ierr != nil {
				return nil, http.StatusUnprocessableEntity, "worktree_prepare_failed", ierr
			}
			promoteOpts.WorktreeInclude = incOpts
		}
		wtRes, perr := ship.PreparePromotedWorktreeWithOptions(ctx, pv.RootPath, s.worktreesRoot(), *newPrimary, id, scratchDir, promoteOpts)
		if perr != nil {
			return nil, http.StatusUnprocessableEntity, "worktree_prepare_failed", perr
		}
		newWorktree := wtRes.WorktreePath
		branch := wtRes.Branch
		newBranch := &branch
		importedFiles = wtRes.ImportedFiles
		skippedSymlinks = wtRes.SkippedSymlinks

		beforeSeq := s.latestEventSeq(ctx, id)
		if err := s.store.PromoteSessionProjectTx(ctx, db.PromoteSessionParams{
			SessionID:        id,
			PrimaryProjectID: newPrimary,
			LinkedProjectIDs: effectiveLinked,
			WorktreePath:     newWorktree,
			GitBranch:        newBranch,
			NowUnix:          nowUnix,
		}); err != nil {
			if newWorktree != "" {
				s.removeManagedWorktree(ctx, pv.RootPath, newWorktree, branch)
			}
			switch {
			case errors.Is(err, db.ErrSessionNotFound):
				return nil, http.StatusNotFound, "not_found", err
			case errors.Is(err, db.ErrSessionBusyCannotPromote):
				return nil, http.StatusConflict, "session_busy", err
			case errors.Is(err, db.ErrInvalidProjectTransition), errors.Is(err, db.ErrProjectNotFound):
				return nil, http.StatusUnprocessableEntity, "invalid_project_transition", err
			default:
				return nil, http.StatusInternalServerError, "db_error", err
			}
		}

		s.publishEventsAfter(ctx, id, beforeSeq)
		s.stopSessionResources(ctx, id)
		if rerr := s.removeSessionScratchDir(id); rerr != nil {
			s.reportErr(rerr)
		}
	} else {
		if st, code, uerr := s.updateSessionLinkedProjectsTx(ctx, id, curPrimary, effectiveLinked, nowUnix); uerr != nil {
			return nil, st, code, uerr
		}
	}

	updated, err := s.loadSessionRow(ctx, id)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	sv := s.toSessionView(updated, projMap)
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
		if s.bus != nil {
			payloadBytes, merr := json.Marshal(map[string]any{
				"primary_project_id": sv.PrimaryProjectID,
				"linked_project_ids": sv.LinkedProjectIDs,
				"monogram":           sv.Monogram,
				"display_name":       sv.DisplayName,
				"accent_token":       sv.AccentToken,
			})
			if merr != nil {
				s.reportErr(merr)
			} else {
				s.bus.Publish(notifyEventFromRecord(0, id, updated.TurnCount, 1, "session_updated", "Session linked projects updated.", string(payloadBytes), nowUnix))
			}
		}
	}

	return map[string]any{
		"session":          sv,
		"imported_files":   importedFiles,
		"skipped_symlinks": skippedSymlinks,
		"git_branch":       updated.GitBranch,
	}, http.StatusOK, "", nil
}

var (
	projectIDRE                = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	projectMonogramRE          = regexp.MustCompile(`^[A-Z]{2,3}$`)
	reservedProjectIDs         = map[string]bool{"all": true, "general": true, "global": true}
	validProjectCategoryGlyphs = map[string]bool{"os": true, "app": true, "hw": true, "game": true, "personal": true}
	validProjectAccentTokens   = map[string]bool{"aqua": true, "yellow": true, "blue": true, "orange": true, "green": true, "purple": true, "red": true, "neutral": true}
)

func (s *Server) registerProjectRoutes() {
	s.mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	s.mux.HandleFunc("POST /api/v1/projects", s.handleCreateProject)
	s.mux.HandleFunc("PATCH /api/v1/projects/{id}", s.handlePatchProject)
	s.mux.HandleFunc("DELETE /api/v1/projects/{id}", s.handleDeleteProject)
	s.mux.HandleFunc("GET /api/v1/projects/{id}/config", s.handleGetProjectConfig)
	s.mux.HandleFunc("PUT /api/v1/projects/{id}/config", s.handlePutProjectConfig)
}

func validateProjectID(id string) error {
	if !projectIDRE.MatchString(id) {
		return fmt.Errorf("invalid project id %q (must match ^[a-z0-9][a-z0-9._-]{0,63}$)", id)
	}
	if reservedProjectIDs[id] {
		return fmt.Errorf("project id %q is reserved", id)
	}
	return nil
}

func validateProjectMonogram(monogram string) error {
	if !projectMonogramRE.MatchString(monogram) {
		return fmt.Errorf("invalid monogram %q (must match ^[A-Z]{2,3}$)", monogram)
	}
	if monogram == "GN" {
		return errors.New(`monogram "GN" is reserved for Projectless General`)
	}
	return nil
}

func rawSlugFromText(text string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if b.Len() > 0 && !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-._")
	if len(slug) > 64 {
		slug = strings.TrimRight(slug[:64], "-._")
	}
	return slug
}

func slugifyProjectID(displayName, rootPath string, existing map[string]projectView) string {
	base := rawSlugFromText(displayName)
	if base == "" && strings.TrimSpace(rootPath) != "" {
		base = rawSlugFromText(filepath.Base(rootPath))
	}
	if base == "" {
		base = "project"
	}
	if validateProjectID(base) == nil {
		if _, taken := existing[base]; !taken {
			return base
		}
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf("-%d", n)
		prefix := base
		if len(prefix)+len(suffix) > 64 {
			prefix = strings.TrimRight(prefix[:64-len(suffix)], "-._")
			if prefix == "" {
				prefix = "p"
			}
		}
		cand := prefix + suffix
		if validateProjectID(cand) == nil {
			if _, taken := existing[cand]; !taken {
				return cand
			}
		}
	}
}

func splitMonogramWords(s string) []string {
	var words []string
	var cur []rune
	var prev rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToUpper(string(cur)))
			cur = cur[:0]
		}
	}
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			if len(cur) > 0 && unicode.IsUpper(r) && unicode.IsLower(prev) {
				flush()
			}
			cur = append(cur, unicode.ToUpper(r))
			prev = r
			continue
		}
		flush()
		prev = 0
	}
	flush()
	return words
}

func deriveUniqueMonogram(displayName, projectID string, used map[string]string) string {
	isAvail := func(m string) bool {
		if !projectMonogramRE.MatchString(m) || m == "GN" {
			return false
		}
		_, taken := used[m]
		return !taken
	}

	var candidates []string
	addCand := func(m string) {
		if projectMonogramRE.MatchString(m) && m != "GN" {
			candidates = append(candidates, m)
		}
	}
	collectFrom := func(src string) {
		words := splitMonogramWords(src)
		if len(words) >= 2 {
			addCand(string([]byte{words[0][0], words[1][0]}))
		}
		if len(words) >= 3 {
			addCand(string([]byte{words[0][0], words[1][0], words[2][0]}))
		}
		if len(words) >= 2 && len(words[1]) >= 2 {
			addCand(string([]byte{words[0][0], words[1][0], words[1][1]}))
		}
		if len(words) >= 2 && len(words[0]) >= 2 {
			addCand(string([]byte{words[0][0], words[0][1], words[1][0]}))
		}
		var letters []byte
		for _, w := range words {
			for i := 0; i < len(w); i++ {
				letters = append(letters, w[i])
			}
		}
		if len(letters) >= 2 {
			addCand(string(letters[:2]))
		}
		if len(letters) >= 3 {
			addCand(string(letters[:3]))
		}
		if len(letters) >= 2 {
			addCand(string([]byte{letters[0], letters[len(letters)-1]}))
		}
		if len(letters) >= 2 {
			for c := byte('A'); c <= 'Z'; c++ {
				addCand(string([]byte{letters[0], letters[1], c}))
			}
		}
		if len(letters) == 1 {
			for c := byte('A'); c <= 'Z'; c++ {
				addCand(string([]byte{letters[0], c}))
			}
		}
	}
	collectFrom(displayName)
	collectFrom(projectID)
	for _, cand := range candidates {
		if isAvail(cand) {
			return cand
		}
	}
	for a := byte('A'); a <= 'Z'; a++ {
		for b := byte('A'); b <= 'Z'; b++ {
			cand := string([]byte{a, b})
			if isAvail(cand) {
				return cand
			}
		}
	}
	for a := byte('A'); a <= 'Z'; a++ {
		for b := byte('A'); b <= 'Z'; b++ {
			for c := byte('A'); c <= 'Z'; c++ {
				cand := string([]byte{a, b, c})
				if isAvail(cand) {
					return cand
				}
			}
		}
	}
	return "PRJ"
}

func normalizeCapabilityTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, t := range tags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func isSameOrWithinPath(cand, dir string) bool {
	if cand == "" || dir == "" {
		return false
	}
	cleanCand := filepath.Clean(cand)
	cleanDir := filepath.Clean(dir)
	if cleanCand == cleanDir {
		return true
	}
	if cleanDir == string(filepath.Separator) {
		return strings.HasPrefix(cleanCand, string(filepath.Separator))
	}
	return strings.HasPrefix(cleanCand, cleanDir+string(filepath.Separator))
}

func isStrictWithinPath(cand, dir string) bool {
	if cand == "" || dir == "" {
		return false
	}
	cleanCand := filepath.Clean(cand)
	cleanDir := filepath.Clean(dir)
	if cleanCand == cleanDir {
		return false
	}
	if cleanDir == string(filepath.Separator) {
		return strings.HasPrefix(cleanCand, string(filepath.Separator))
	}
	return strings.HasPrefix(cleanCand, cleanDir+string(filepath.Separator))
}

func (s *Server) canonicalDirVariants(dir string) []string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil
	}
	clean := filepath.Clean(trimmed)
	variants := []string{clean}
	seen := map[string]bool{clean: true}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		c := filepath.Clean(p)
		if !seen[c] {
			seen[c] = true
			variants = append(variants, c)
		}
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		add(eval)
	}
	if s.policy != nil {
		if canon, err := s.policy.ResolveCanonicalPath("", clean); err == nil {
			add(canon)
		}
	}
	return variants
}

func (s *Server) collectHomeDirVariants() []string {
	var rawHomes []string
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		rawHomes = append(rawHomes, h)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		rawHomes = append(rawHomes, h)
	}
	if s.policy != nil {
		if h, err := s.policy.ResolveCanonicalPath("", "~"); err == nil && strings.TrimSpace(h) != "" && h != "~" {
			rawHomes = append(rawHomes, h)
		}
	}
	var out []string
	seen := make(map[string]bool)
	for _, h := range rawHomes {
		for _, v := range s.canonicalDirVariants(h) {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

func expandTildeAgainstHomes(raw string, homeDirs []string) []string {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		out := make([]string, 0, len(homeDirs))
		for _, h := range homeDirs {
			if raw == "~" {
				out = append(out, h)
			} else {
				out = append(out, filepath.Join(h, raw[2:]))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{raw}
}

func staticLiteralDirPrefix(pattern string) string {
	slash := filepath.ToSlash(strings.TrimSpace(pattern))
	if slash == "" {
		return ""
	}
	wcIdx := strings.IndexAny(slash, "*?[")
	var literal string
	if wcIdx == -1 {
		literal = slash
	} else {
		head := slash[:wcIdx]
		lastSlash := strings.LastIndexByte(head, '/')
		if lastSlash < 0 {
			return ""
		}
		literal = head[:lastSlash+1]
	}
	cleaned := filepath.Clean(filepath.FromSlash(literal))
	if !filepath.IsAbs(cleaned) || cleaned == string(filepath.Separator) {
		return ""
	}
	return cleaned
}

func (s *Server) validateProjectRootPath(rawPath string) (string, error) {
	raw := strings.TrimSpace(rawPath)
	if raw == "" {
		return "", errors.New("root_path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("root_path must not contain NUL bytes")
	}
	clean := filepath.Clean(raw)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("root_path %q must be an absolute path", raw)
	}
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("root_path %q must be an existing directory: %w", clean, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root_path %q must be a directory", clean)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("root_path %q cannot be resolved: %w", clean, err)
	}
	resolved = filepath.Clean(resolved)
	rinfo, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("resolved root_path %q cannot be accessed: %w", resolved, err)
	}
	if !rinfo.IsDir() {
		return "", fmt.Errorf("resolved root_path %q must be a directory", resolved)
	}

	checkPaths := []string{resolved}
	if clean != resolved {
		checkPaths = append(checkPaths, clean)
	}
	homeDirs := s.collectHomeDirVariants()

	osSensitiveRoots := []string{"/etc", "/proc", "/sys", "/dev", "/run", "/root"}
	credSubdirs := []string{".ssh", ".gnupg", ".aws", filepath.Join(".config", "gcloud"), ".kube"}

	for _, cand := range checkPaths {
		if cand == string(filepath.Separator) {
			return "", errors.New("root_path cannot be filesystem root")
		}
		for _, h := range homeDirs {
			if cand == h {
				return "", errors.New("root_path cannot be home directory")
			}
			if isStrictWithinPath(h, cand) {
				return "", fmt.Errorf("root_path %q cannot be an ancestor of home directory", resolved)
			}
			for _, sub := range credSubdirs {
				for _, credPath := range s.canonicalDirVariants(filepath.Join(h, sub)) {
					if !filepath.IsAbs(credPath) || credPath == string(filepath.Separator) {
						continue
					}
					if isSameOrWithinPath(cand, credPath) || isStrictWithinPath(credPath, cand) {
						return "", fmt.Errorf("root_path %q cannot reference sensitive credential directory %s", resolved, sub)
					}
				}
			}
		}
		for _, osDir := range osSensitiveRoots {
			for _, sens := range s.canonicalDirVariants(osDir) {
				if !filepath.IsAbs(sens) || sens == string(filepath.Separator) {
					continue
				}
				if isSameOrWithinPath(cand, sens) || isStrictWithinPath(sens, cand) {
					return "", fmt.Errorf("root_path %q cannot reference sensitive system path %s", resolved, sens)
				}
			}
		}
	}

	strictProtected := []struct {
		label string
		dir   string
	}{
		{"runtime_dir", s.cfg.RuntimeDir},
		{"config_dir", s.configDir},
		{"knowledge_dir", s.cfg.KnowledgeDir},
		{"vendor_skills_dir", s.cfg.VendorSkillsDir},
	}
	for _, sp := range strictProtected {
		for _, pd := range s.canonicalDirVariants(sp.dir) {
			if !filepath.IsAbs(pd) || pd == string(filepath.Separator) {
				continue
			}
			for _, cand := range checkPaths {
				if isSameOrWithinPath(cand, pd) || isStrictWithinPath(pd, cand) {
					return "", fmt.Errorf("root_path %q conflicts with protected daemon %s", resolved, sp.label)
				}
			}
		}
	}

	for _, dd := range s.canonicalDirVariants(s.cfg.DataDir) {
		if !filepath.IsAbs(dd) || dd == string(filepath.Separator) {
			continue
		}
		wsDir := filepath.Join(dd, "workspace")
		wsVariants := s.canonicalDirVariants(wsDir)
		for _, cand := range checkPaths {
			if cand == dd || isStrictWithinPath(dd, cand) {
				return "", fmt.Errorf("root_path %q conflicts with protected daemon data_dir", resolved)
			}
			for _, wv := range wsVariants {
				if cand == wv {
					return "", fmt.Errorf("root_path %q cannot be workspace root directory", resolved)
				}
			}
			if isStrictWithinPath(cand, dd) && !isStrictWithinPath(cand, wsDir) {
				return "", fmt.Errorf("root_path %q cannot reside inside protected daemon data_dir", resolved)
			}
		}
	}

	protectedFiles := []struct {
		label string
		path  string
	}{
		{"auth_token_file", s.cfg.AuthTokenFile},
		{"archive_db_path", s.cfg.ArchiveDBPath},
		{"webpush_vapid_private_key_file", s.cfg.Notifications.WebPushVAPIDPrivateKeyFile},
	}
	for _, secPath := range s.cfg.InboundWebhookSecretFiles() {
		label := "inbound_webhook_secret_file"
		switch secPath {
		case strings.TrimSpace(s.cfg.ForgejoWebhookSecretFile):
			label = "forgejo_webhook_secret_file"
		case strings.TrimSpace(s.cfg.GitHubWebhookSecretFile):
			label = "github_webhook_secret_file"
		case strings.TrimSpace(s.cfg.GitLabWebhookSecretFile):
			label = "gitlab_webhook_secret_file"
		case strings.TrimSpace(s.cfg.GenericWebhookSecretFile):
			label = "generic_webhook_secret_file"
		}
		protectedFiles = append(protectedFiles, struct {
			label string
			path  string
		}{label, secPath})
	}
	for _, wh := range s.cfg.Notifications.Webhooks {
		if strings.TrimSpace(wh.HMACSecretFile) != "" {
			protectedFiles = append(protectedFiles, struct {
				label string
				path  string
			}{"webhook_hmac_secret_file", wh.HMACSecretFile})
		}
	}
	for _, pf := range protectedFiles {
		trimmed := strings.TrimSpace(pf.path)
		if trimmed == "" {
			continue
		}
		for _, ep := range expandTildeAgainstHomes(trimmed, homeDirs) {
			for _, fv := range s.canonicalDirVariants(ep) {
				if filepath.IsAbs(fv) && fv != string(filepath.Separator) {
					for _, cand := range checkPaths {
						if isSameOrWithinPath(cand, fv) || isStrictWithinPath(fv, cand) {
							return "", fmt.Errorf("root_path %q conflicts with protected daemon %s", resolved, pf.label)
						}
					}
				}
				parent := filepath.Dir(fv)
				for _, pv := range s.canonicalDirVariants(parent) {
					if !filepath.IsAbs(pv) || pv == string(filepath.Separator) {
						continue
					}
					for _, cand := range checkPaths {
						if isSameOrWithinPath(cand, pv) || isStrictWithinPath(pv, cand) {
							return "", fmt.Errorf("root_path %q conflicts with protected daemon %s directory", resolved, pf.label)
						}
					}
				}
			}
		}
	}

	denyGlobs := s.cfg.Approvals.DenyGlobs
	if len(denyGlobs) == 0 {
		denyGlobs = config.DefaultDenyGlobs
	}
	probePaths := make([]string, 0, len(checkPaths)*3)
	for _, cand := range checkPaths {
		probePaths = append(probePaths,
			cand,
			filepath.Join(cand, ".ace", "project.toml"),
			filepath.Join(cand, "id_rsa"),
		)
	}
	for _, pat := range denyGlobs {
		for _, ep := range expandTildeAgainstHomes(pat, homeDirs) {
			if prefix := staticLiteralDirPrefix(ep); prefix != "" {
				for _, pv := range s.canonicalDirVariants(prefix) {
					if !filepath.IsAbs(pv) || pv == string(filepath.Separator) {
						continue
					}
					for _, cand := range checkPaths {
						if isSameOrWithinPath(cand, pv) || isStrictWithinPath(pv, cand) {
							return "", fmt.Errorf("root_path %q is denied by approvals policy (%s)", resolved, pat)
						}
					}
				}
			}
			slashPat := filepath.ToSlash(ep)
			for _, probe := range probePaths {
				matched, merr := glob.MatchGlobstar(slashPat, filepath.ToSlash(probe))
				if merr != nil {
					return "", fmt.Errorf("invalid deny glob %q: %w", pat, merr)
				}
				if matched {
					return "", fmt.Errorf("root_path %q is denied by approvals policy (%s)", resolved, pat)
				}
			}
		}
	}
	return resolved, nil
}

func (s *Server) listProjectsWithCounts(ctx context.Context) ([]projectView, error) {
	_, projList, err := s.loadProjectMap(ctx)
	if err != nil {
		return nil, err
	}
	if projList == nil {
		projList = []projectView{}
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT primary_project_id,
		       COUNT(*),
		       COALESCE(SUM(CASE WHEN attention_state IN ('handoff', 'blocked', 'errored')
		                          AND source != 'flow'
		                          AND TRIM(COALESCE(flow_node_id, '')) = ''
		                     THEN 1 ELSE 0 END), 0)
		FROM sessions
		WHERE primary_project_id IS NOT NULL
		  AND primary_project_id != ''
		  AND attention_state != 'archived'
		GROUP BY primary_project_id;`)
	if err != nil {
		return nil, fmt.Errorf("server: query project session counts: %w", err)
	}
	projCounts := make(map[string]int)
	projAttn := make(map[string]int)
	for rows.Next() {
		var pid string
		var cnt, attn int
		if serr := rows.Scan(&pid, &cnt, &attn); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		projCounts[pid] = cnt
		projAttn[pid] = attn
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	for i := range projList {
		projList[i].SessionCount = projCounts[projList[i].ID]
		projList[i].NeedsAttentionCount = projAttn[projList[i].ID]
	}
	return projList, nil
}

func (s *Server) publishProjectsUpdated(ctx context.Context, nowUnix int64) {
	if s.bus == nil {
		return
	}
	projList, err := s.listProjectsWithCounts(ctx)
	if err != nil {
		s.reportErr(fmt.Errorf("server: load projects for projects_updated: %w", err))
		return
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"projects": projList,
	})
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal projects_updated payload: %w", err))
		return
	}
	s.bus.Publish(notify.Event{
		Seq:       0,
		Kind:      "projects_updated",
		Summary:   "Projects updated.",
		Payload:   string(payloadBytes),
		CreatedAt: nowUnix,
	})
}

func (s *Server) loadProjectRowByID(ctx context.Context, id string) (projectView, bool, error) {
	var pv projectView
	var tagsJSON string
	var pinned, planRounds, implRounds sql.NullInt64
	var defaultLinkedJSON sql.NullString
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, default_linked_project_ids, plan_swarm_review_rounds, impl_swarm_review_rounds
		FROM projects
		WHERE id = ?;`, id,
	).Scan(&pv.ID, &pv.Monogram, &pv.CategoryGlyph, &pv.DisplayName, &pv.RootPath, &tagsJSON, &pv.AccentToken, &pinned, &defaultLinkedJSON, &planRounds, &implRounds)
	if errors.Is(err, sql.ErrNoRows) {
		return projectView{}, false, nil
	}
	if err != nil {
		return projectView{}, false, fmt.Errorf("server: query project %s: %w", id, err)
	}
	if tagsJSON != "" {
		if jerr := json.Unmarshal([]byte(tagsJSON), &pv.CapabilityTags); jerr != nil {
			pv.CapabilityTags = []string{}
		}
	}
	if pv.CapabilityTags == nil {
		pv.CapabilityTags = []string{}
	}
	if pinned.Valid {
		v := int(pinned.Int64)
		pv.PinnedRank = &v
	}
	pv.PlanSwarmReviewRounds = nullIntPtr(planRounds)
	pv.ImplSwarmReviewRounds = nullIntPtr(implRounds)
	if defaultLinkedJSON.Valid && strings.TrimSpace(defaultLinkedJSON.String) != "" {
		var rawLinked []string
		if jerr := json.Unmarshal([]byte(defaultLinkedJSON.String), &rawLinked); jerr == nil {
			seen := make(map[string]bool, len(rawLinked))
			cleaned := make([]string, 0, len(rawLinked))
			for _, lid := range rawLinked {
				lid = strings.TrimSpace(lid)
				if lid == "" || lid == pv.ID || seen[lid] {
					continue
				}
				seen[lid] = true
				cleaned = append(cleaned, lid)
			}
			pv.DefaultLinkedProjectIDs = cleaned
		}
	}
	if pv.DefaultLinkedProjectIDs == nil {
		pv.DefaultLinkedProjectIDs = []string{}
	}
	return pv, true, nil
}

type projectUpsertParams struct {
	ID                       string
	RequireExisting          bool
	Monogram                 *string
	CategoryGlyph            *string
	DisplayName              *string
	RootPath                 *string
	CapabilityTags           *[]string
	AccentToken              *string
	HasPinnedRank            bool
	PinnedRank               *int
	DefaultLinkedProjectIDs  *[]string
	HasPlanSwarmReviewRounds bool
	PlanSwarmReviewRounds    *int
	HasImplSwarmReviewRounds bool
	ImplSwarmReviewRounds    *int
}

type resolvedProjectRecord struct {
	id                    string
	monogram              string
	categoryGlyph         string
	displayName           string
	rootPath              string
	tags                  []string
	accentToken           string
	pinnedRank            *int
	defaultLinked         []string
	planSwarmReviewRounds *int
	implSwarmReviewRounds *int
}

func (s *Server) resolveUpsertProjectRecord(projMap map[string]projectView, req projectUpsertParams, requireNew bool) (resolvedProjectRecord, int, string, error) {
	rawID := strings.TrimSpace(req.ID)
	var existing projectView
	var exists bool
	if req.RequireExisting {
		if rawID == "" {
			return resolvedProjectRecord{}, http.StatusBadRequest, "bad_request", errors.New("project id is required")
		}
		existing, exists = projMap[rawID]
		if !exists {
			return resolvedProjectRecord{}, http.StatusNotFound, "not_found", fmt.Errorf("project %q not found", rawID)
		}
	} else if rawID != "" {
		if err := validateProjectID(rawID); err != nil {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_project_id", err
		}
		existing, exists = projMap[rawID]
		if requireNew && exists {
			return resolvedProjectRecord{}, http.StatusConflict, "already_exists", fmt.Errorf("project %q already exists", rawID)
		}
	}

	var rec resolvedProjectRecord
	if !exists {
		if req.RootPath == nil || strings.TrimSpace(*req.RootPath) == "" {
			return resolvedProjectRecord{}, http.StatusBadRequest, "bad_request", errors.New("root_path is required")
		}
		resolved, verr := s.validateProjectRootPath(*req.RootPath)
		if verr != nil {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_root_path", verr
		}
		rec.rootPath = resolved
	} else if req.RootPath != nil {
		if strings.TrimSpace(*req.RootPath) == "" {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_root_path", errors.New("root_path must not be empty")
		}
		resolved, verr := s.validateProjectRootPath(*req.RootPath)
		if verr != nil {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_root_path", verr
		}
		rec.rootPath = resolved
	} else {
		rec.rootPath = existing.RootPath
	}

	rec.id = rawID
	if rec.id == "" {
		dnHint := ""
		if req.DisplayName != nil {
			dnHint = strings.TrimSpace(*req.DisplayName)
		}
		rec.id = slugifyProjectID(dnHint, rec.rootPath, projMap)
	}

	if !exists {
		if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
			rec.displayName = strings.TrimSpace(*req.DisplayName)
		} else {
			base := filepath.Base(rec.rootPath)
			if base == "" || base == "." || base == string(filepath.Separator) {
				base = rec.id
			}
			rec.displayName = base
		}
	} else if req.DisplayName != nil {
		dn := strings.TrimSpace(*req.DisplayName)
		if dn == "" {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_display_name", errors.New("display_name must not be empty")
		}
		rec.displayName = dn
	} else {
		rec.displayName = existing.DisplayName
	}

	usedMonograms := make(map[string]string, len(projMap))
	for pid, pv := range projMap {
		if pid == rec.id {
			continue
		}
		usedMonograms[pv.Monogram] = pid
	}

	if !exists {
		if req.Monogram != nil && strings.TrimSpace(*req.Monogram) != "" {
			mono := strings.TrimSpace(*req.Monogram)
			if err := validateProjectMonogram(mono); err != nil {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_monogram", err
			}
			if otherID, taken := usedMonograms[mono]; taken {
				return resolvedProjectRecord{}, http.StatusConflict, "monogram_conflict", fmt.Errorf("monogram %q is already used by project %q", mono, otherID)
			}
			rec.monogram = mono
		} else {
			rec.monogram = deriveUniqueMonogram(rec.displayName, rec.id, usedMonograms)
		}
	} else if req.Monogram != nil {
		mono := strings.TrimSpace(*req.Monogram)
		if err := validateProjectMonogram(mono); err != nil {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_monogram", err
		}
		if otherID, taken := usedMonograms[mono]; taken {
			return resolvedProjectRecord{}, http.StatusConflict, "monogram_conflict", fmt.Errorf("monogram %q is already used by project %q", mono, otherID)
		}
		rec.monogram = mono
	} else {
		rec.monogram = existing.Monogram
	}

	if !exists {
		if req.CategoryGlyph != nil && strings.TrimSpace(*req.CategoryGlyph) != "" {
			cg := strings.TrimSpace(*req.CategoryGlyph)
			if !validProjectCategoryGlyphs[cg] {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_category_glyph", fmt.Errorf("invalid category_glyph %q", cg)
			}
			rec.categoryGlyph = cg
		} else {
			rec.categoryGlyph = "app"
		}
	} else if req.CategoryGlyph != nil {
		cg := strings.TrimSpace(*req.CategoryGlyph)
		if !validProjectCategoryGlyphs[cg] {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_category_glyph", fmt.Errorf("invalid category_glyph %q", cg)
		}
		rec.categoryGlyph = cg
	} else {
		rec.categoryGlyph = existing.CategoryGlyph
	}

	if !exists {
		if req.AccentToken != nil && strings.TrimSpace(*req.AccentToken) != "" {
			at := strings.TrimSpace(*req.AccentToken)
			if !validProjectAccentTokens[at] {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_accent_token", fmt.Errorf("invalid accent_token %q", at)
			}
			rec.accentToken = at
		} else {
			rec.accentToken = "aqua"
		}
	} else if req.AccentToken != nil {
		at := strings.TrimSpace(*req.AccentToken)
		if !validProjectAccentTokens[at] {
			return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_accent_token", fmt.Errorf("invalid accent_token %q", at)
		}
		rec.accentToken = at
	} else {
		rec.accentToken = existing.AccentToken
	}

	if req.CapabilityTags != nil {
		rec.tags = normalizeCapabilityTags(*req.CapabilityTags)
	} else if exists {
		rec.tags = append([]string{}, existing.CapabilityTags...)
	} else {
		rec.tags = []string{}
	}

	if req.HasPinnedRank {
		if req.PinnedRank != nil {
			v := *req.PinnedRank
			rec.pinnedRank = &v
		}
	} else if exists && existing.PinnedRank != nil {
		v := *existing.PinnedRank
		rec.pinnedRank = &v
	}

	if req.HasPlanSwarmReviewRounds {
		if req.PlanSwarmReviewRounds != nil {
			if !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Errorf("invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds)
			}
			v := *req.PlanSwarmReviewRounds
			rec.planSwarmReviewRounds = &v
		}
	} else if exists && existing.PlanSwarmReviewRounds != nil {
		v := *existing.PlanSwarmReviewRounds
		rec.planSwarmReviewRounds = &v
	}

	if req.HasImplSwarmReviewRounds {
		if req.ImplSwarmReviewRounds != nil {
			if !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Errorf("invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds)
			}
			v := *req.ImplSwarmReviewRounds
			rec.implSwarmReviewRounds = &v
		}
	} else if exists && existing.ImplSwarmReviewRounds != nil {
		v := *existing.ImplSwarmReviewRounds
		rec.implSwarmReviewRounds = &v
	}

	if req.DefaultLinkedProjectIDs != nil {
		seen := make(map[string]bool, len(*req.DefaultLinkedProjectIDs))
		rec.defaultLinked = make([]string, 0, len(*req.DefaultLinkedProjectIDs))
		for _, rawLid := range *req.DefaultLinkedProjectIDs {
			lid := strings.TrimSpace(rawLid)
			if lid == "" {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_default_linked_project", errors.New("default_linked_project_ids must not contain empty project id")
			}
			if lid == rec.id {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "invalid_default_linked_project", fmt.Errorf("default_linked_project_ids cannot include self (%q)", rec.id)
			}
			if _, ok := projMap[lid]; !ok {
				return resolvedProjectRecord{}, http.StatusUnprocessableEntity, "unknown_project", fmt.Errorf("unknown default_linked_project_id %q", lid)
			}
			if !seen[lid] {
				seen[lid] = true
				rec.defaultLinked = append(rec.defaultLinked, lid)
			}
		}
	} else if exists {
		rec.defaultLinked = append([]string{}, existing.DefaultLinkedProjectIDs...)
	} else {
		rec.defaultLinked = []string{}
	}

	return rec, http.StatusOK, "", nil
}

func jsonArrayContainsID(rawJSON, targetID string) (bool, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "[]" {
		return false, nil
	}
	var items []string
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return false, err
	}
	for _, item := range items {
		if strings.TrimSpace(item) == targetID {
			return true, nil
		}
	}
	return false, nil
}

func isProjectBusyTx(ctx context.Context, tx *sql.Tx, projectID string) (bool, string, error) {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return false, "", nil
	}

	sRows, err := tx.QueryContext(ctx, `
		SELECT id, primary_project_id, linked_project_ids
		FROM sessions
		WHERE attention_state IN ('running', 'waiting_exec');`)
	if err != nil {
		return false, "", err
	}
	for sRows.Next() {
		var sid string
		var primary sql.NullString
		var linkedJSON string
		if serr := sRows.Scan(&sid, &primary, &linkedJSON); serr != nil {
			cerr := sRows.Close()
			return false, "", errors.Join(serr, cerr)
		}
		if primary.Valid && strings.TrimSpace(primary.String) == pid {
			if cerr := sRows.Close(); cerr != nil {
				return false, "", cerr
			}
			return true, fmt.Sprintf("active session %s uses project %q", sid, pid), nil
		}
		contains, perr := jsonArrayContainsID(linkedJSON, pid)
		if perr != nil {
			cerr := sRows.Close()
			return false, "", errors.Join(perr, cerr)
		}
		if contains {
			if cerr := sRows.Close(); cerr != nil {
				return false, "", cerr
			}
			return true, fmt.Sprintf("active session %s links project %q", sid, pid), nil
		}
	}
	if rerr := sRows.Err(); rerr != nil {
		cerr := sRows.Close()
		return false, "", errors.Join(rerr, cerr)
	}
	if cerr := sRows.Close(); cerr != nil {
		return false, "", cerr
	}

	fRows, err := tx.QueryContext(ctx, `
		SELECT id, primary_project_id, linked_project_ids
		FROM flow_runs
		WHERE status IN ('queued', 'running');`)
	if err != nil {
		return false, "", err
	}
	for fRows.Next() {
		var runID string
		var primary sql.NullString
		var linkedJSON string
		if serr := fRows.Scan(&runID, &primary, &linkedJSON); serr != nil {
			cerr := fRows.Close()
			return false, "", errors.Join(serr, cerr)
		}
		if primary.Valid && strings.TrimSpace(primary.String) == pid {
			if cerr := fRows.Close(); cerr != nil {
				return false, "", cerr
			}
			return true, fmt.Sprintf("active flow run %s uses project %q", runID, pid), nil
		}
		contains, perr := jsonArrayContainsID(linkedJSON, pid)
		if perr != nil {
			cerr := fRows.Close()
			return false, "", errors.Join(perr, cerr)
		}
		if contains {
			if cerr := fRows.Close(); cerr != nil {
				return false, "", cerr
			}
			return true, fmt.Sprintf("active flow run %s links project %q", runID, pid), nil
		}
	}
	if rerr := fRows.Err(); rerr != nil {
		cerr := fRows.Close()
		return false, "", errors.Join(rerr, cerr)
	}
	if cerr := fRows.Close(); cerr != nil {
		return false, "", cerr
	}

	var nodeID string
	nerr := tx.QueryRowContext(ctx, `
		SELECT id
		FROM flow_nodes
		WHERE project_id = ?
		  AND status IN ('queued', 'running')
		LIMIT 1;`, pid,
	).Scan(&nodeID)
	if nerr == nil {
		return true, fmt.Sprintf("active flow node %s uses project %q", nodeID, pid), nil
	}
	if !errors.Is(nerr, sql.ErrNoRows) {
		return false, "", nerr
	}
	return false, "", nil
}

func (s *Server) upsertProject(ctx context.Context, req projectUpsertParams, requireNew bool) (projectView, []projectView, int, string, error) {
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", err
	}

	rec, st, code, verr := s.resolveUpsertProjectRecord(projMap, req, requireNew)
	if verr != nil {
		return projectView{}, nil, st, code, verr
	}

	tagsJSON, err := json.Marshal(rec.tags)
	if err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "internal_error", err
	}
	defaultLinkedJSON, err := json.Marshal(rec.defaultLinked)
	if err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "internal_error", err
	}
	var pinnedVal any
	if rec.pinnedRank != nil {
		pinnedVal = *rec.pinnedRank
	}
	var planRoundsVal any
	if rec.planSwarmReviewRounds != nil {
		planRoundsVal = *rec.planSwarmReviewRounds
	}
	var implRoundsVal any
	if rec.implSwarmReviewRounds != nil {
		implRoundsVal = *rec.implSwarmReviewRounds
	}

	nowUnix := s.clock.Now().Unix()
	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", err
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()

	var prevMono string
	var prevRoot string
	rowExistsInTx := true
	if qerr := tx.QueryRowContext(ctx, `SELECT monogram, root_path FROM projects WHERE id = ?;`, rec.id).Scan(&prevMono, &prevRoot); errors.Is(qerr, sql.ErrNoRows) {
		rowExistsInTx = false
	} else if qerr != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", qerr
	}
	if req.RequireExisting && !rowExistsInTx {
		return projectView{}, nil, http.StatusNotFound, "not_found", fmt.Errorf("project %q not found", rec.id)
	}
	if requireNew && rowExistsInTx {
		return projectView{}, nil, http.StatusConflict, "already_exists", fmt.Errorf("project %q already exists", rec.id)
	}
	var rerootedPrimarySessions []string
	if rowExistsInTx && prevRoot != rec.rootPath {
		busy, reason, berr := isProjectBusyTx(ctx, tx, rec.id)
		if berr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", berr
		}
		if busy {
			return projectView{}, nil, http.StatusConflict, "project_busy", fmt.Errorf("cannot change root_path for project %q: %s", rec.id, reason)
		}

		wtRoot := filepath.Clean(s.worktreesRoot())
		wtRootResolved := wtRoot
		if evalRoot, rerr := filepath.EvalSymlinks(wtRoot); rerr == nil {
			wtRootResolved = filepath.Clean(evalRoot)
		} else if strings.TrimSpace(s.cfg.DataDir) != "" {
			if evalData, derr := filepath.EvalSymlinks(filepath.Clean(s.cfg.DataDir)); derr == nil {
				wtRootResolved = filepath.Clean(filepath.Join(evalData, "worktrees"))
			}
		}

		pRows, perr := tx.QueryContext(ctx, `SELECT id, worktree_path FROM sessions WHERE primary_project_id = ?;`, rec.id)
		if perr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", perr
		}
		for pRows.Next() {
			var sid, wt string
			if serr := pRows.Scan(&sid, &wt); serr != nil {
				cerr := pRows.Close()
				return projectView{}, nil, http.StatusInternalServerError, "db_error", errors.Join(serr, cerr)
			}
			if trimmedWT := strings.TrimSpace(wt); trimmedWT != "" {
				cleanWT := filepath.Clean(trimmedWT)
				inWorktrees := isStrictWithinPath(cleanWT, wtRoot) || isStrictWithinPath(cleanWT, wtRootResolved)
				if !inWorktrees {
					if evalWT, rerr := filepath.EvalSymlinks(cleanWT); rerr == nil {
						evalClean := filepath.Clean(evalWT)
						inWorktrees = isStrictWithinPath(evalClean, wtRoot) || isStrictWithinPath(evalClean, wtRootResolved)
					}
				}
				if inWorktrees {
					if cerr := pRows.Close(); cerr != nil {
						return projectView{}, nil, http.StatusInternalServerError, "db_error", cerr
					}
					return projectView{}, nil, http.StatusConflict, "project_busy", errors.New("cannot change project root_path while managed worktrees exist")
				}
			}
			rerootedPrimarySessions = append(rerootedPrimarySessions, sid)
		}
		if rerr := pRows.Err(); rerr != nil {
			cerr := pRows.Close()
			return projectView{}, nil, http.StatusInternalServerError, "db_error", errors.Join(rerr, cerr)
		}
		if cerr := pRows.Close(); cerr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", cerr
		}
	}

	var monoOwner string
	if merr := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE monogram = ? AND id != ?;`, rec.monogram, rec.id).Scan(&monoOwner); merr == nil {
		return projectView{}, nil, http.StatusConflict, "monogram_conflict", fmt.Errorf("monogram %q is already used by project %q", rec.monogram, monoOwner)
	} else if !errors.Is(merr, sql.ErrNoRows) {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", merr
	}

	for _, lid := range rec.defaultLinked {
		var cnt int
		if cerr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?;`, lid).Scan(&cnt); cerr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", cerr
		}
		if cnt == 0 {
			return projectView{}, nil, http.StatusUnprocessableEntity, "unknown_project", fmt.Errorf("unknown default_linked_project_id %q", lid)
		}
	}

	if !rowExistsInTx {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, default_linked_project_ids, plan_swarm_review_rounds, impl_swarm_review_rounds, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			rec.id, rec.monogram, rec.categoryGlyph, rec.displayName, rec.rootPath, string(tagsJSON), rec.accentToken, pinnedVal, string(defaultLinkedJSON), planRoundsVal, implRoundsVal, nowUnix,
		); err != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", fmt.Errorf("server: insert project %s: %w", rec.id, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE projects
			SET monogram = ?, category_glyph = ?, display_name = ?, root_path = ?, capability_tags = ?, accent_token = ?, pinned_rank = ?, default_linked_project_ids = ?, plan_swarm_review_rounds = ?, impl_swarm_review_rounds = ?
			WHERE id = ?;`,
			rec.monogram, rec.categoryGlyph, rec.displayName, rec.rootPath, string(tagsJSON), rec.accentToken, pinnedVal, string(defaultLinkedJSON), planRoundsVal, implRoundsVal, rec.id,
		); err != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", fmt.Errorf("server: update project %s: %w", rec.id, err)
		}
		if prevRoot != rec.rootPath && len(rerootedPrimarySessions) > 0 {
			if _, uerr := tx.ExecContext(ctx, `
				UPDATE sessions
				SET worktree_path = ?, acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
				WHERE primary_project_id = ?;`,
				rec.rootPath, nowUnix, rec.id,
			); uerr != nil {
				return projectView{}, nil, http.StatusInternalServerError, "db_error", fmt.Errorf("server: re-root sessions for project %s: %w", rec.id, uerr)
			}
		}
	}

	var affectedSessions []string
	var linkedPathSessions []string
	if rowExistsInTx && (prevMono != rec.monogram || prevRoot != rec.rootPath) {
		srows, serr := tx.QueryContext(ctx, `SELECT id, primary_project_id, linked_project_ids FROM sessions;`)
		if serr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", serr
		}
		for srows.Next() {
			var sid string
			var primary sql.NullString
			var linkedJSON string
			if scErr := srows.Scan(&sid, &primary, &linkedJSON); scErr != nil {
				cerr := srows.Close()
				return projectView{}, nil, http.StatusInternalServerError, "db_error", errors.Join(scErr, cerr)
			}
			matchesPrimary := primary.Valid && primary.String == rec.id
			matchesLinked := false
			if linkedJSON != "" && linkedJSON != "[]" {
				var linked []string
				if jerr := json.Unmarshal([]byte(linkedJSON), &linked); jerr == nil && slices.Contains(linked, rec.id) {
					matchesLinked = true
				}
			}
			if matchesPrimary || matchesLinked {
				affectedSessions = append(affectedSessions, sid)
			}
			if matchesLinked {
				linkedPathSessions = append(linkedPathSessions, sid)
			}
		}
		if rerr := srows.Err(); rerr != nil {
			cerr := srows.Close()
			return projectView{}, nil, http.StatusInternalServerError, "db_error", errors.Join(rerr, cerr)
		}
		if cerr := srows.Close(); cerr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", cerr
		}
		if prevMono != rec.monogram && len(affectedSessions) > 0 {
			if ferr := syncSessionProjectTokensForSessionsTx(ctx, tx, affectedSessions); ferr != nil {
				return projectView{}, nil, http.StatusInternalServerError, "db_error", ferr
			}
		}
	}

	deleted, derr := s.store.LoadDeletedProjectIDsTx(ctx, tx)
	if derr != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", derr
	}
	if deleted[rec.id] {
		delete(deleted, rec.id)
		if serr := s.store.SaveDeletedProjectIDsTx(ctx, tx, deleted, nowUnix); serr != nil {
			return projectView{}, nil, http.StatusInternalServerError, "db_error", serr
		}
	}

	if err := tx.Commit(); err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", err
	}
	committed = true

	for _, sid := range rerootedPrimarySessions {
		s.stopSessionResources(ctx, sid)
	}
	if rowExistsInTx && prevRoot != rec.rootPath && len(linkedPathSessions) > 0 {
		s.refreshLiveLinkedPolicyForSessions(ctx, linkedPathSessions)
	}

	projList, err := s.listProjectsWithCounts(ctx)
	if err != nil {
		return projectView{}, nil, http.StatusInternalServerError, "db_error", err
	}
	var updatedProj projectView
	for _, pv := range projList {
		if pv.ID == rec.id {
			updatedProj = pv
			break
		}
	}
	s.publishProjectsUpdated(ctx, nowUnix)

	status := http.StatusOK
	if !rowExistsInTx {
		status = http.StatusCreated
	}
	return updatedProj, projList, status, "", nil
}

func pruneIDFromJSONArray(rawJSON, targetID string) (string, bool, error) {
	if strings.TrimSpace(rawJSON) == "" || rawJSON == "[]" {
		return rawJSON, false, nil
	}
	var items []string
	if err := json.Unmarshal([]byte(rawJSON), &items); err != nil {
		return rawJSON, false, err
	}
	filtered := make([]string, 0, len(items))
	changed := false
	for _, item := range items {
		if strings.TrimSpace(item) == targetID {
			changed = true
			continue
		}
		filtered = append(filtered, item)
	}
	if !changed {
		return rawJSON, false, nil
	}
	b, err := json.Marshal(filtered)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

func pruneProjectIDFromTableJSONColumnTx(ctx context.Context, tx *sql.Tx, selectSQL, updateSQL, targetID string) ([]string, error) {
	type rowUpdate struct {
		id      string
		newJSON string
	}
	rows, err := tx.QueryContext(ctx, selectSQL)
	if err != nil {
		return nil, err
	}
	var updates []rowUpdate
	var changedIDs []string
	for rows.Next() {
		var rowID, rawJSON string
		if serr := rows.Scan(&rowID, &rawJSON); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		newJSON, changed, perr := pruneIDFromJSONArray(rawJSON, targetID)
		if perr != nil {
			cerr := rows.Close()
			return nil, errors.Join(perr, cerr)
		}
		if changed {
			updates = append(updates, rowUpdate{id: rowID, newJSON: newJSON})
			changedIDs = append(changedIDs, rowID)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	for _, upd := range updates {
		if _, err := tx.ExecContext(ctx, updateSQL, upd.newJSON, upd.id); err != nil {
			return nil, err
		}
	}
	return changedIDs, nil
}

func (s *Server) deleteProject(ctx context.Context, id string) ([]projectView, int, string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, http.StatusBadRequest, "bad_request", errors.New("project id is required")
	}

	nowUnix := s.clock.Now().Unix()
	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	committed := false
	var createdScratchDirs []string
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
			for _, dir := range createdScratchDirs {
				if remErr := os.RemoveAll(dir); remErr != nil {
					s.reportErr(remErr)
				}
			}
		}
	}()

	var prevProjRoot string
	if qerr := tx.QueryRowContext(ctx, `SELECT root_path FROM projects WHERE id = ?;`, id).Scan(&prevProjRoot); errors.Is(qerr, sql.ErrNoRows) {
		return nil, http.StatusNotFound, "not_found", fmt.Errorf("project %q not found", id)
	} else if qerr != nil {
		return nil, http.StatusInternalServerError, "db_error", qerr
	}

	busy, reason, berr := isProjectBusyTx(ctx, tx, id)
	if berr != nil {
		return nil, http.StatusInternalServerError, "db_error", berr
	}
	if busy {
		return nil, http.StatusConflict, "project_busy", fmt.Errorf("cannot delete project %q: %s", id, reason)
	}

	type detachedPrimarySession struct {
		id           string
		worktreePath string
		gitBranch    string
	}
	var detachedPrimary []detachedPrimarySession
	var ftsSessionIDs []string
	ftsSeen := make(map[string]bool)
	pRows, err := tx.QueryContext(ctx, `SELECT id, worktree_path, git_branch FROM sessions WHERE primary_project_id = ?;`, id)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	for pRows.Next() {
		var sid, wt string
		var br sql.NullString
		if serr := pRows.Scan(&sid, &wt, &br); serr != nil {
			cerr := pRows.Close()
			return nil, http.StatusInternalServerError, "db_error", errors.Join(serr, cerr)
		}
		branch := ""
		if br.Valid {
			branch = br.String
		}
		detachedPrimary = append(detachedPrimary, detachedPrimarySession{
			id:           sid,
			worktreePath: wt,
			gitBranch:    branch,
		})
		if !ftsSeen[sid] {
			ftsSeen[sid] = true
			ftsSessionIDs = append(ftsSessionIDs, sid)
		}
	}
	if rerr := pRows.Err(); rerr != nil {
		cerr := pRows.Close()
		return nil, http.StatusInternalServerError, "db_error", errors.Join(rerr, cerr)
	}
	if cerr := pRows.Close(); cerr != nil {
		return nil, http.StatusInternalServerError, "db_error", cerr
	}

	for _, ds := range detachedPrimary {
		scratchDir := s.scratchDirForSession(ds.id)
		_, statErr := os.Stat(scratchDir)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return nil, http.StatusInternalServerError, "io_error", fmt.Errorf("server: stat scratch directory %s: %w", scratchDir, statErr)
		}
		if merr := os.MkdirAll(scratchDir, 0o700); merr != nil {
			return nil, http.StatusInternalServerError, "io_error", fmt.Errorf("server: create scratch directory %s: %w", scratchDir, merr)
		}
		if errors.Is(statErr, os.ErrNotExist) {
			createdScratchDirs = append(createdScratchDirs, scratchDir)
		}
		if _, uerr := tx.ExecContext(ctx, `
			UPDATE sessions
			SET primary_project_id = NULL, git_branch = NULL, worktree_path = ?,
			    acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
			WHERE id = ?;`,
			scratchDir, nowUnix, ds.id,
		); uerr != nil {
			return nil, http.StatusInternalServerError, "db_error", uerr
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?;`, id); err != nil {
		return nil, http.StatusInternalServerError, "db_error", fmt.Errorf("server: delete project %s: %w", id, err)
	}

	prunedSessionIDs, err := pruneProjectIDFromTableJSONColumnTx(
		ctx, tx,
		`SELECT id, linked_project_ids FROM sessions WHERE linked_project_ids != '[]' AND linked_project_ids != '';`,
		`UPDATE sessions SET linked_project_ids = ? WHERE id = ?;`,
		id,
	)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	for _, sid := range prunedSessionIDs {
		if !ftsSeen[sid] {
			ftsSeen[sid] = true
			ftsSessionIDs = append(ftsSessionIDs, sid)
		}
	}

	if _, err := pruneProjectIDFromTableJSONColumnTx(
		ctx, tx,
		`SELECT id, default_linked_project_ids FROM projects WHERE default_linked_project_ids != '[]' AND default_linked_project_ids != '';`,
		`UPDATE projects SET default_linked_project_ids = ? WHERE id = ?;`,
		id,
	); err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}

	if _, err := pruneProjectIDFromTableJSONColumnTx(
		ctx, tx,
		`SELECT id, linked_project_ids FROM flow_runs WHERE linked_project_ids != '[]' AND linked_project_ids != '';`,
		`UPDATE flow_runs SET linked_project_ids = ? WHERE id = ?;`,
		id,
	); err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}

	if len(ftsSessionIDs) > 0 {
		if ferr := syncSessionProjectTokensForSessionsTx(ctx, tx, ftsSessionIDs); ferr != nil {
			return nil, http.StatusInternalServerError, "db_error", ferr
		}
	}

	deleted, derr := s.store.LoadDeletedProjectIDsTx(ctx, tx)
	if derr != nil {
		return nil, http.StatusInternalServerError, "db_error", derr
	}
	deleted[id] = true
	if serr := s.store.SaveDeletedProjectIDsTx(ctx, tx, deleted, nowUnix); serr != nil {
		return nil, http.StatusInternalServerError, "db_error", serr
	}

	if err := tx.Commit(); err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	committed = true

	wtRoot := filepath.Clean(s.worktreesRoot())
	wtRootResolved := wtRoot
	if evalRoot, rerr := filepath.EvalSymlinks(wtRoot); rerr == nil {
		wtRootResolved = filepath.Clean(evalRoot)
	}
	for _, ds := range detachedPrimary {
		s.stopSessionResources(ctx, ds.id)
		prevWT := strings.TrimSpace(ds.worktreePath)
		if prevWT == "" {
			continue
		}
		cleanWT := filepath.Clean(prevWT)
		if !isStrictWithinPath(cleanWT, wtRoot) && !isStrictWithinPath(cleanWT, wtRootResolved) {
			continue
		}
		if evalWT, rerr := filepath.EvalSymlinks(cleanWT); rerr == nil {
			if !isStrictWithinPath(filepath.Clean(evalWT), wtRootResolved) {
				continue
			}
		}
		s.removeManagedWorktree(ctx, prevProjRoot, cleanWT, ds.gitBranch)
	}

	if len(prunedSessionIDs) > 0 {
		s.refreshLiveLinkedPolicyForSessions(ctx, prunedSessionIDs)
	}

	projList, err := s.listProjectsWithCounts(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	s.publishProjectsUpdated(ctx, nowUnix)
	return projList, http.StatusOK, "", nil
}

type projectRepoConfigJSON struct {
	Policy          repoPolicyConfigJSON     `json:"policy"`
	SubsystemGlobs  map[string][]string      `json:"subsystem_globs"`
	Gates           []gateSpecJSON           `json:"gates"`
	VisualChecks    []visualCheckSpecJSON    `json:"visual_checks"`
	PostApplyProbes []postApplyProbeSpecJSON `json:"post_apply_probes"`
}

type repoPolicyConfigJSON struct {
	MaxSubsystemsPerWave int      `json:"max_subsystems_per_wave"`
	ReproduceBeforeFix   bool     `json:"reproduce_before_fix"`
	SensitiveGlobs       []string `json:"sensitive_globs"`
}

type gateSpecJSON struct {
	Name      string `json:"name"`
	Cmd       string `json:"cmd"`
	Backend   string `json:"backend"`
	LockClass string `json:"lock_class"`
}

type visualCheckSpecJSON struct {
	Name              string                `json:"name"`
	CaptureKind       string                `json:"capture_kind"`
	Backend           string                `json:"backend"`
	LockClass         string                `json:"lock_class"`
	Target            string                `json:"target"`
	TriggerGlobs      []string              `json:"trigger_globs"`
	Viewports         []string              `json:"viewports"`
	PresentationMode  string                `json:"presentation_mode"`
	BaselinePolicy    string                `json:"baseline_policy"`
	MaxPixelDiffRatio float64               `json:"max_pixel_diff_ratio"`
	OnInfraError      string                `json:"on_infra_error"`
	DOMInvariants     domInvariantsSpecJSON `json:"dom_invariants"`
	VLMSelfInspect    bool                  `json:"vlm_self_inspect"`
	MaxVLMImages      int                   `json:"max_vlm_images"`
	VLMMaxDimensionPx int                   `json:"vlm_max_dimension_px"`
}

type domInvariantsSpecJSON struct {
	NoHorizontalOverflow bool    `json:"no_horizontal_overflow"`
	MinTouchTargetPx     int     `json:"min_touch_target_px"`
	MinInlineControlPx   int     `json:"min_inline_control_px"`
	CheckClippedZeroSize bool    `json:"check_clipped_zero_size"`
	OSKNoOcclusion       bool    `json:"osk_no_occlusion"`
	MinWCAGContrast      float64 `json:"min_wcag_contrast"`
}

type postApplyProbeSpecJSON struct {
	Name          string `json:"name"`
	PreCaptureCmd string `json:"pre_capture_cmd"`
	ApplyCmd      string `json:"apply_cmd"`
	ProbeCmd      string `json:"probe_cmd"`
	RollbackCmd   string `json:"rollback_cmd"`
	TimeoutSec    int    `json:"timeout_sec"`
}

func toProjectRepoConfigJSON(cfg config.ProjectRepoConfig) projectRepoConfigJSON {
	sensitive := cfg.Policy.SensitiveGlobs
	if sensitive == nil {
		sensitive = []string{}
	}
	subsystems := make(map[string][]string, len(cfg.SubsystemGlobs))
	for k, v := range cfg.SubsystemGlobs {
		if v == nil {
			subsystems[k] = []string{}
		} else {
			subsystems[k] = append([]string{}, v...)
		}
	}
	gates := make([]gateSpecJSON, len(cfg.Gates))
	for i, g := range cfg.Gates {
		gates[i] = gateSpecJSON{
			Name:      g.Name,
			Cmd:       g.Cmd,
			Backend:   g.Backend,
			LockClass: g.LockClass,
		}
	}
	checks := make([]visualCheckSpecJSON, len(cfg.VisualChecks))
	for i, vc := range cfg.VisualChecks {
		triggers := vc.TriggerGlobs
		if triggers == nil {
			triggers = []string{}
		}
		vps := vc.Viewports
		if vps == nil {
			vps = []string{}
		}
		checks[i] = visualCheckSpecJSON{
			Name:              vc.Name,
			CaptureKind:       vc.CaptureKind,
			Backend:           vc.Backend,
			LockClass:         vc.LockClass,
			Target:            vc.Target,
			TriggerGlobs:      append([]string{}, triggers...),
			Viewports:         append([]string{}, vps...),
			PresentationMode:  vc.PresentationMode,
			BaselinePolicy:    vc.BaselinePolicy,
			MaxPixelDiffRatio: vc.MaxPixelDiffRatio,
			OnInfraError:      vc.OnInfraError,
			DOMInvariants: domInvariantsSpecJSON{
				NoHorizontalOverflow: vc.DOMInvariants.NoHorizontalOverflow,
				MinTouchTargetPx:     vc.DOMInvariants.MinTouchTargetPx,
				MinInlineControlPx:   vc.DOMInvariants.MinInlineControlPx,
				CheckClippedZeroSize: vc.DOMInvariants.CheckClippedZeroSize,
				OSKNoOcclusion:       vc.DOMInvariants.OSKNoOcclusion,
				MinWCAGContrast:      vc.DOMInvariants.MinWCAGContrast,
			},
			VLMSelfInspect:    vc.VLMSelfInspect,
			MaxVLMImages:      vc.MaxVLMImages,
			VLMMaxDimensionPx: vc.VLMMaxDimensionPx,
		}
	}
	probes := make([]postApplyProbeSpecJSON, len(cfg.PostApplyProbes))
	for i, p := range cfg.PostApplyProbes {
		probes[i] = postApplyProbeSpecJSON{
			Name:          p.Name,
			PreCaptureCmd: p.PreCaptureCmd,
			ApplyCmd:      p.ApplyCmd,
			ProbeCmd:      p.ProbeCmd,
			RollbackCmd:   p.RollbackCmd,
			TimeoutSec:    p.TimeoutSec,
		}
	}
	return projectRepoConfigJSON{
		Policy: repoPolicyConfigJSON{
			MaxSubsystemsPerWave: cfg.Policy.MaxSubsystemsPerWave,
			ReproduceBeforeFix:   cfg.Policy.ReproduceBeforeFix,
			SensitiveGlobs:       append([]string{}, sensitive...),
		},
		SubsystemGlobs:  subsystems,
		Gates:           gates,
		VisualChecks:    checks,
		PostApplyProbes: probes,
	}
}

func (w projectRepoConfigJSON) toConfig() config.ProjectRepoConfig {
	out := config.ProjectRepoConfig{
		Policy: config.RepoPolicyConfig{
			MaxSubsystemsPerWave: w.Policy.MaxSubsystemsPerWave,
			ReproduceBeforeFix:   w.Policy.ReproduceBeforeFix,
			SensitiveGlobs:       w.Policy.SensitiveGlobs,
		},
		SubsystemGlobs: w.SubsystemGlobs,
	}
	if w.Gates != nil {
		out.Gates = make([]config.GateSpec, len(w.Gates))
		for i, g := range w.Gates {
			out.Gates[i] = config.GateSpec{
				Name:      g.Name,
				Cmd:       g.Cmd,
				Backend:   g.Backend,
				LockClass: g.LockClass,
			}
		}
	}
	if w.VisualChecks != nil {
		out.VisualChecks = make([]config.VisualCheckSpec, len(w.VisualChecks))
		for i, vc := range w.VisualChecks {
			out.VisualChecks[i] = config.VisualCheckSpec{
				Name:              vc.Name,
				CaptureKind:       vc.CaptureKind,
				Backend:           vc.Backend,
				LockClass:         vc.LockClass,
				Target:            vc.Target,
				TriggerGlobs:      vc.TriggerGlobs,
				Viewports:         vc.Viewports,
				PresentationMode:  vc.PresentationMode,
				BaselinePolicy:    vc.BaselinePolicy,
				MaxPixelDiffRatio: vc.MaxPixelDiffRatio,
				OnInfraError:      vc.OnInfraError,
				DOMInvariants: config.DOMInvariantsSpec{
					NoHorizontalOverflow: vc.DOMInvariants.NoHorizontalOverflow,
					MinTouchTargetPx:     vc.DOMInvariants.MinTouchTargetPx,
					MinInlineControlPx:   vc.DOMInvariants.MinInlineControlPx,
					CheckClippedZeroSize: vc.DOMInvariants.CheckClippedZeroSize,
					OSKNoOcclusion:       vc.DOMInvariants.OSKNoOcclusion,
					MinWCAGContrast:      vc.DOMInvariants.MinWCAGContrast,
				},
				VLMSelfInspect:    vc.VLMSelfInspect,
				MaxVLMImages:      vc.MaxVLMImages,
				VLMMaxDimensionPx: vc.VLMMaxDimensionPx,
			}
		}
	}
	if w.PostApplyProbes != nil {
		out.PostApplyProbes = make([]config.PostApplyProbeSpec, len(w.PostApplyProbes))
		for i, p := range w.PostApplyProbes {
			out.PostApplyProbes[i] = config.PostApplyProbeSpec{
				Name:          p.Name,
				PreCaptureCmd: p.PreCaptureCmd,
				ApplyCmd:      p.ApplyCmd,
				ProbeCmd:      p.ProbeCmd,
				RollbackCmd:   p.RollbackCmd,
				TimeoutSec:    p.TimeoutSec,
			}
		}
	}
	return out
}

func applyProjectRepoConfigDefaults(cfg *config.ProjectRepoConfig) {
	for i := range cfg.Gates {
		if cfg.Gates[i].Backend == "" {
			cfg.Gates[i].Backend = "default"
		}
		if cfg.Gates[i].LockClass == "" {
			cfg.Gates[i].LockClass = "light"
		}
	}
	for i := range cfg.VisualChecks {
		if cfg.VisualChecks[i].Backend == "" {
			cfg.VisualChecks[i].Backend = "default"
		}
		if cfg.VisualChecks[i].LockClass == "" {
			cfg.VisualChecks[i].LockClass = "heavy"
		}
		if cfg.VisualChecks[i].OnInfraError == "" {
			cfg.VisualChecks[i].OnInfraError = "block_no_strike"
		}
	}
}

func decodeStrictProjectRepoTOML(rawTOML string) (config.ProjectRepoConfig, error) {
	var cfg config.ProjectRepoConfig
	meta, err := toml.Decode(rawTOML, &cfg)
	if err != nil {
		return config.ProjectRepoConfig{}, fmt.Errorf("invalid TOML: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return config.ProjectRepoConfig{}, fmt.Errorf("%w: %s", config.ErrUnknownTOMLKeys, strings.Join(keys, ", "))
	}
	applyProjectRepoConfigDefaults(&cfg)
	if err := config.ValidateProjectRepoConfig(&cfg); err != nil {
		return config.ProjectRepoConfig{}, err
	}
	return cfg, nil
}

const maxProjectRepoConfigBytes int64 = 1 << 20

func isRootPathEscapeErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "escapes from parent")
}

func (s *Server) checkProjectConfigPolicy(projectID, resolvedRoot, cfgPath string, access policy.AccessKind) error {
	if s.policy == nil {
		return nil
	}
	pid := projectID
	pctx := policy.SessionContext{
		PrimaryProjectID: &pid,
		WorktreePath:     resolvedRoot,
		Mode:             "act",
	}
	return s.policy.CheckPathAccess(pctx, cfgPath, access)
}

func (s *Server) getProjectRepoConfig(ctx context.Context, projectID string) (map[string]any, int, string, error) {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return nil, http.StatusBadRequest, "bad_request", errors.New("project_id is required")
	}
	proj, found, err := s.loadProjectRowByID(ctx, pid)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	if !found {
		return nil, http.StatusNotFound, "not_found", fmt.Errorf("project %q not found", pid)
	}
	resolvedRoot, verr := s.validateProjectRootPath(proj.RootPath)
	if verr != nil {
		return nil, http.StatusUnprocessableEntity, "invalid_root_path", verr
	}
	cfgPath := filepath.Join(resolvedRoot, ".ace", "project.toml")

	var (
		resp   map[string]any
		status int
		code   string
		opErr  error
	)
	lockErr := gitlock.WithWorktreeLock(ctx, resolvedRoot, func() error {
		root, oerr := os.OpenRoot(resolvedRoot)
		if oerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: open project root: %w", oerr)
			return opErr
		}
		defer func() {
			if cerr := root.Close(); cerr != nil {
				s.reportErr(cerr)
			}
		}()

		aceInfo, lerr := root.Lstat(".ace")
		if errors.Is(lerr, os.ErrNotExist) {
			if perr := s.checkProjectConfigPolicy(proj.ID, resolvedRoot, cfgPath, policy.AccessRead); perr != nil {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", perr
				return opErr
			}
			resp = map[string]any{
				"project_id": proj.ID,
				"path":       cfgPath,
				"exists":     false,
				"raw_toml":   "",
				"config":     toProjectRepoConfigJSON(config.ProjectRepoConfig{}),
			}
			status = http.StatusOK
			return nil
		}
		if lerr != nil {
			if isRootPathEscapeErr(lerr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", lerr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", lerr
			return opErr
		}
		if aceInfo.Mode()&os.ModeSymlink != 0 {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace directory must not be a symlink")
			return opErr
		}
		if !aceInfo.IsDir() {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace must be a directory")
			return opErr
		}

		cfgInfo, lerr := root.Lstat(".ace/project.toml")
		if errors.Is(lerr, os.ErrNotExist) {
			if perr := s.checkProjectConfigPolicy(proj.ID, resolvedRoot, cfgPath, policy.AccessRead); perr != nil {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", perr
				return opErr
			}
			resp = map[string]any{
				"project_id": proj.ID,
				"path":       cfgPath,
				"exists":     false,
				"raw_toml":   "",
				"config":     toProjectRepoConfigJSON(config.ProjectRepoConfig{}),
			}
			status = http.StatusOK
			return nil
		}
		if lerr != nil {
			if isRootPathEscapeErr(lerr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", lerr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", lerr
			return opErr
		}
		if cfgInfo.Mode()&os.ModeSymlink != 0 {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml must not be a symlink")
			return opErr
		}
		if !cfgInfo.Mode().IsRegular() {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml must be a regular file")
			return opErr
		}

		if perr := s.checkProjectConfigPolicy(proj.ID, resolvedRoot, cfgPath, policy.AccessRead); perr != nil {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", perr
			return opErr
		}

		f, ferr := root.Open(".ace/project.toml")
		if ferr != nil {
			if isRootPathEscapeErr(ferr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", ferr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", ferr
			return opErr
		}
		closed := false
		defer func() {
			if !closed {
				if cerr := f.Close(); cerr != nil {
					s.reportErr(cerr)
				}
			}
		}()

		finfo, serr := f.Stat()
		if serr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", serr
			return opErr
		}
		if !finfo.Mode().IsRegular() {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml must be a regular file")
			return opErr
		}
		if finfo.Size() > maxProjectRepoConfigBytes {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml exceeds 1 MiB size limit")
			return opErr
		}

		rawBytes, rerr := io.ReadAll(io.LimitReader(f, maxProjectRepoConfigBytes+1))
		if rerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", rerr
			return opErr
		}
		closed = true
		if cerr := f.Close(); cerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", cerr
			return opErr
		}
		if int64(len(rawBytes)) > maxProjectRepoConfigBytes {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml exceeds 1 MiB size limit")
			return opErr
		}

		cfg, cerr := decodeStrictProjectRepoTOML(string(rawBytes))
		if cerr != nil {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", cerr
			return opErr
		}
		resp = map[string]any{
			"project_id": proj.ID,
			"path":       cfgPath,
			"exists":     true,
			"raw_toml":   string(rawBytes),
			"config":     toProjectRepoConfigJSON(cfg),
		}
		status = http.StatusOK
		return nil
	})
	if lockErr != nil {
		if opErr != nil {
			return nil, status, code, opErr
		}
		return nil, http.StatusInternalServerError, "io_error", fmt.Errorf("server: lock project root: %w", lockErr)
	}
	return resp, status, "", nil
}

func (s *Server) putProjectRepoConfig(ctx context.Context, projectID string, rawTOML *string, cfgObj *config.ProjectRepoConfig) (map[string]any, int, string, error) {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return nil, http.StatusBadRequest, "bad_request", errors.New("project_id is required")
	}
	proj, found, err := s.loadProjectRowByID(ctx, pid)
	if err != nil {
		return nil, http.StatusInternalServerError, "db_error", err
	}
	if !found {
		return nil, http.StatusNotFound, "not_found", fmt.Errorf("project %q not found", pid)
	}
	resolvedRoot, verr := s.validateProjectRootPath(proj.RootPath)
	if verr != nil {
		return nil, http.StatusUnprocessableEntity, "invalid_root_path", verr
	}
	if rawTOML == nil && cfgObj == nil {
		return nil, http.StatusBadRequest, "bad_request", errors.New("either raw_toml or config is required")
	}
	if rawTOML != nil && cfgObj != nil {
		return nil, http.StatusBadRequest, "bad_request", errors.New("specify either raw_toml or config, not both")
	}

	var cfg config.ProjectRepoConfig
	var rawText string
	if rawTOML != nil {
		decoded, derr := decodeStrictProjectRepoTOML(*rawTOML)
		if derr != nil {
			return nil, http.StatusUnprocessableEntity, "invalid_project_config", derr
		}
		cfg = decoded
		rawText = *rawTOML
	} else {
		cfg = *cfgObj
		applyProjectRepoConfigDefaults(&cfg)
		if err := config.ValidateProjectRepoConfig(&cfg); err != nil {
			return nil, http.StatusUnprocessableEntity, "invalid_project_config", err
		}
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
			return nil, http.StatusInternalServerError, "internal_error", fmt.Errorf("server: encode project.toml: %w", err)
		}
		rawText = buf.String()
		verified, derr := decodeStrictProjectRepoTOML(rawText)
		if derr != nil {
			return nil, http.StatusUnprocessableEntity, "invalid_project_config", derr
		}
		cfg = verified
	}

	if int64(len(rawText)) > maxProjectRepoConfigBytes {
		return nil, http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml exceeds 1 MiB size limit")
	}

	cfgPath := filepath.Join(resolvedRoot, ".ace", "project.toml")
	var (
		status int
		code   string
		opErr  error
	)
	lockErr := gitlock.WithWorktreeLock(ctx, resolvedRoot, func() error {
		root, oerr := os.OpenRoot(resolvedRoot)
		if oerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: open project root: %w", oerr)
			return opErr
		}
		defer func() {
			if cerr := root.Close(); cerr != nil {
				s.reportErr(cerr)
			}
		}()

		aceMissing := false
		if info, lerr := root.Lstat(".ace"); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace directory must not be a symlink")
				return opErr
			}
			if !info.IsDir() {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace must be a directory")
				return opErr
			}
		} else if errors.Is(lerr, os.ErrNotExist) {
			aceMissing = true
		} else {
			if isRootPathEscapeErr(lerr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", lerr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", lerr
			return opErr
		}

		if perr := s.checkProjectConfigPolicy(proj.ID, resolvedRoot, cfgPath, policy.AccessWrite); perr != nil {
			status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", perr
			return opErr
		}

		if aceMissing {
			if merr := root.Mkdir(".ace", 0o755); merr != nil {
				if isRootPathEscapeErr(merr) {
					status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", merr
					return opErr
				}
				status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: create .ace dir: %w", merr)
				return opErr
			}
			info, lerr2 := root.Lstat(".ace")
			if lerr2 != nil {
				status, code, opErr = http.StatusInternalServerError, "io_error", lerr2
				return opErr
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace must be a regular directory")
				return opErr
			}
		}

		fileMode := os.FileMode(0o644)
		if info, lerr := root.Lstat(".ace/project.toml"); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml must not be a symlink")
				return opErr
			}
			if !info.Mode().IsRegular() {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", errors.New(".ace/project.toml must be a regular file")
				return opErr
			}
			if perm := info.Mode().Perm(); perm != 0 {
				fileMode = perm
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			if isRootPathEscapeErr(lerr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", lerr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", lerr
			return opErr
		}

		tmpRel := ".ace/.project.toml.tmp-" + ulid.Make().String()
		tmpFile, terr := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileMode)
		if terr != nil {
			if isRootPathEscapeErr(terr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", terr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: create temp project.toml: %w", terr)
			return opErr
		}
		renamed := false
		closed := false
		defer func() {
			if !closed {
				if cerr := tmpFile.Close(); cerr != nil {
					s.reportErr(cerr)
				}
			}
			if !renamed {
				if rerr := root.Remove(tmpRel); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					s.reportErr(rerr)
				}
			}
		}()

		if cerr := tmpFile.Chmod(fileMode); cerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: chmod temp project.toml: %w", cerr)
			return opErr
		}
		if _, werr := tmpFile.WriteString(rawText); werr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: write temp project.toml: %w", werr)
			return opErr
		}
		if serr := tmpFile.Sync(); serr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: sync temp project.toml: %w", serr)
			return opErr
		}
		closed = true
		if cerr := tmpFile.Close(); cerr != nil {
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: close temp project.toml: %w", cerr)
			return opErr
		}
		if rerr := root.Rename(tmpRel, ".ace/project.toml"); rerr != nil {
			if isRootPathEscapeErr(rerr) {
				status, code, opErr = http.StatusUnprocessableEntity, "invalid_project_config", rerr
				return opErr
			}
			status, code, opErr = http.StatusInternalServerError, "io_error", fmt.Errorf("server: rename project.toml: %w", rerr)
			return opErr
		}
		renamed = true
		status = http.StatusOK
		return nil
	})
	if lockErr != nil {
		if opErr != nil {
			return nil, status, code, opErr
		}
		return nil, http.StatusInternalServerError, "io_error", fmt.Errorf("server: lock project root: %w", lockErr)
	}

	return map[string]any{
		"project_id": proj.ID,
		"path":       cfgPath,
		"exists":     true,
		"raw_toml":   rawText,
		"config":     toProjectRepoConfigJSON(cfg),
	}, http.StatusOK, "", nil
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projList, err := s.listProjectsWithCounts(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"projects": projList,
	})
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID                      string    `json:"id"`
		Monogram                string    `json:"monogram"`
		CategoryGlyph           string    `json:"category_glyph"`
		DisplayName             string    `json:"display_name"`
		RootPath                string    `json:"root_path"`
		CapabilityTags          *[]string `json:"capability_tags"`
		AccentToken             string    `json:"accent_token"`
		PinnedRank              *int      `json:"pinned_rank"`
		DefaultLinkedProjectIDs *[]string `json:"default_linked_project_ids"`
		PlanSwarmReviewRounds   *int      `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds   *int      `json:"impl_swarm_review_rounds"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.PlanSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.PlanSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid plan_swarm_review_rounds %d (must be -1 or 0..%d)", *req.PlanSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	if req.ImplSwarmReviewRounds != nil && !config.IsValidSwarmReviewRounds(*req.ImplSwarmReviewRounds) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid impl_swarm_review_rounds %d (must be -1 or 0..%d)", *req.ImplSwarmReviewRounds, config.MaxSwarmReviewRounds))
		return
	}
	params := projectUpsertParams{
		ID:                       req.ID,
		CapabilityTags:           req.CapabilityTags,
		HasPinnedRank:            req.PinnedRank != nil,
		PinnedRank:               req.PinnedRank,
		DefaultLinkedProjectIDs:  req.DefaultLinkedProjectIDs,
		HasPlanSwarmReviewRounds: req.PlanSwarmReviewRounds != nil,
		PlanSwarmReviewRounds:    req.PlanSwarmReviewRounds,
		HasImplSwarmReviewRounds: req.ImplSwarmReviewRounds != nil,
		ImplSwarmReviewRounds:    req.ImplSwarmReviewRounds,
	}
	if req.Monogram != "" {
		v := req.Monogram
		params.Monogram = &v
	}
	if req.CategoryGlyph != "" {
		v := req.CategoryGlyph
		params.CategoryGlyph = &v
	}
	if req.DisplayName != "" {
		v := req.DisplayName
		params.DisplayName = &v
	}
	if req.RootPath != "" {
		v := req.RootPath
		params.RootPath = &v
	}
	if req.AccentToken != "" {
		v := req.AccentToken
		params.AccentToken = &v
	}
	proj, projList, status, code, err := s.upsertProject(r.Context(), params, true)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"project":  proj,
		"projects": projList,
	})
}

func (s *Server) handlePatchProject(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Monogram                *string       `json:"monogram"`
		CategoryGlyph           *string       `json:"category_glyph"`
		DisplayName             *string       `json:"display_name"`
		RootPath                *string       `json:"root_path"`
		CapabilityTags          *[]string     `json:"capability_tags"`
		AccentToken             *string       `json:"accent_token"`
		PinnedRank              optionalField `json:"pinned_rank"`
		DefaultLinkedProjectIDs *[]string     `json:"default_linked_project_ids"`
		PlanSwarmReviewRounds   optionalField `json:"plan_swarm_review_rounds"`
		ImplSwarmReviewRounds   optionalField `json:"impl_swarm_review_rounds"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	var pinnedPtr *int
	if req.PinnedRank.Set && !req.PinnedRank.IsNull {
		var rank int
		if err := json.Unmarshal(req.PinnedRank.Raw, &rank); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid pinned_rank: "+err.Error())
			return
		}
		pinnedPtr = &rank
	}
	var planRoundsPtr, implRoundsPtr *int
	if req.PlanSwarmReviewRounds.Set && !req.PlanSwarmReviewRounds.IsNull {
		var v int
		if err := json.Unmarshal(req.PlanSwarmReviewRounds.Raw, &v); err != nil || !config.IsValidSwarmReviewRounds(v) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid plan_swarm_review_rounds (must be -1 or 0..%d)", config.MaxSwarmReviewRounds))
			return
		}
		planRoundsPtr = &v
	}
	if req.ImplSwarmReviewRounds.Set && !req.ImplSwarmReviewRounds.IsNull {
		var v int
		if err := json.Unmarshal(req.ImplSwarmReviewRounds.Raw, &v); err != nil || !config.IsValidSwarmReviewRounds(v) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_review_rounds", fmt.Sprintf("invalid impl_swarm_review_rounds (must be -1 or 0..%d)", config.MaxSwarmReviewRounds))
			return
		}
		implRoundsPtr = &v
	}
	proj, projList, status, code, err := s.upsertProject(r.Context(), projectUpsertParams{
		ID:                       id,
		RequireExisting:          true,
		Monogram:                 req.Monogram,
		CategoryGlyph:            req.CategoryGlyph,
		DisplayName:              req.DisplayName,
		RootPath:                 req.RootPath,
		CapabilityTags:           req.CapabilityTags,
		AccentToken:              req.AccentToken,
		HasPinnedRank:            req.PinnedRank.Set,
		PinnedRank:               pinnedPtr,
		DefaultLinkedProjectIDs:  req.DefaultLinkedProjectIDs,
		HasPlanSwarmReviewRounds: req.PlanSwarmReviewRounds.Set,
		PlanSwarmReviewRounds:    planRoundsPtr,
		HasImplSwarmReviewRounds: req.ImplSwarmReviewRounds.Set,
		ImplSwarmReviewRounds:    implRoundsPtr,
	}, false)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"project":  proj,
		"projects": projList,
	})
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	projList, status, code, err := s.deleteProject(r.Context(), id)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    true,
		"project_id": id,
		"projects":   projList,
	})
}

func (s *Server) handleGetProjectConfig(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	res, status, code, err := s.getProjectRepoConfig(r.Context(), id)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePutProjectConfig(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		RawTOML *string       `json:"raw_toml"`
		Config  optionalField `json:"config"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	var cfgObj *config.ProjectRepoConfig
	if req.Config.Set && !req.Config.IsNull {
		var wire projectRepoConfigJSON
		if err := decodeStrictJSONBytes(req.Config.Raw, &wire); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid config payload: "+err.Error())
			return
		}
		converted := wire.toConfig()
		cfgObj = &converted
	}
	res, status, code, err := s.putProjectRepoConfig(r.Context(), id, req.RawTOML, cfgObj)
	if err != nil {
		if status == 0 {
			status = http.StatusInternalServerError
		}
		if code == "" {
			code = "internal_error"
		}
		writeJSONError(w, status, code, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, res)
}

type serverWorkspaceAdminController struct {
	s *Server
}

var _ mcp.WorkspaceAdminController = (*serverWorkspaceAdminController)(nil)

// NewWorkspaceAdminController returns an mcp.WorkspaceAdminController backed by this Server.
func (s *Server) NewWorkspaceAdminController() mcp.WorkspaceAdminController {
	return &serverWorkspaceAdminController{s: s}
}

func (c *serverWorkspaceAdminController) GetSettings(_ context.Context) (any, error) {
	cur, rev := c.s.CurrentSettings()
	return c.s.buildSettingsResponse(cur, rev), nil
}

func (c *serverWorkspaceAdminController) UpdateSettings(ctx context.Context, req mcp.SettingsPatchRequest) (any, error) {
	if req.Reset {
		return c.s.resetUserSettings(ctx)
	}
	patch := patchSettingsRequest{
		Theme:                         req.Theme,
		UILanguage:                    req.UILanguage,
		AgentLanguage:                 req.AgentLanguage,
		DefaultMode:                   req.DefaultMode,
		DefaultUnattended:             req.DefaultUnattended,
		SendKey:                       req.SendKey,
		ThinkingDisplay:               req.ThinkingDisplay,
		FontScale:                     req.FontScale,
		CodeWrap:                      req.CodeWrap,
		HideFlowSessions:              req.HideFlowSessions,
		NotifyBrowser:                 req.NotifyBrowser,
		NotifySound:                   req.NotifySound,
		NotifyLevel:                   req.NotifyLevel,
		NotifyDetail:                  req.NotifyDetail,
		MaxWarmWorkers:                req.MaxWarmWorkers,
		LightConcurrency:              req.LightConcurrency,
		HeavyConcurrency:              req.HeavyConcurrency,
		FlowSessionRetentionHours:     req.FlowSessionRetentionHours,
		FlowNodeRetentionHours:        req.FlowNodeRetentionHours,
		FlowNodeAutoDismissHours:      req.FlowNodeAutoDismissHours,
		SessionAutoArchiveHours:       req.SessionAutoArchiveHours,
		ArchivedSessionRetentionHours: req.ArchivedSessionRetentionHours,
		SwarmRetentionHours:           req.SwarmRetentionHours,
		SwarmMaxRetainedRuns:          req.SwarmMaxRetainedRuns,
		BlobGCGraceHours:              req.BlobGCGraceHours,
		CheckpointRetentionHours:      req.CheckpointRetentionHours,
		CacheRetentionHours:           req.CacheRetentionHours,
		AutoAdjudicate:                req.AutoAdjudicate,
		FullAutoConsolidate:           req.FullAutoConsolidate,
		AutoMacroSynthesis:            req.AutoMacroSynthesis,
		PruneIdleEpochs:               req.PruneIdleEpochs,
		ReviewSwarmEnabled:            req.ReviewSwarmEnabled,
		PlanSwarmReviewRounds:         req.PlanSwarmReviewRounds,
		ImplSwarmReviewRounds:         req.ImplSwarmReviewRounds,
		AutoTitleInterval:             req.AutoTitleInterval,
		PluginEnabled:                 req.PluginEnabled,
		FeatureModels:                 req.FeatureModels,
	}
	resp, _, _, err := c.s.applySettingsPatch(ctx, patch)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (c *serverWorkspaceAdminController) ListProjects(ctx context.Context) (any, error) {
	list, err := c.s.listProjectsWithCounts(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"projects": list}, nil
}

func (c *serverWorkspaceAdminController) UpsertProject(ctx context.Context, req mcp.ProjectUpsertRequest) (any, error) {
	params := projectUpsertParams{
		ID:                      req.ID,
		CapabilityTags:          req.CapabilityTags,
		HasPinnedRank:           req.PinnedRank != nil,
		PinnedRank:              req.PinnedRank,
		DefaultLinkedProjectIDs: req.DefaultLinkedProjectIDs,
	}
	if req.Monogram != "" {
		v := req.Monogram
		params.Monogram = &v
	}
	if req.CategoryGlyph != "" {
		v := req.CategoryGlyph
		params.CategoryGlyph = &v
	}
	if req.DisplayName != "" {
		v := req.DisplayName
		params.DisplayName = &v
	}
	if req.RootPath != "" {
		v := req.RootPath
		params.RootPath = &v
	}
	if req.AccentToken != "" {
		v := req.AccentToken
		params.AccentToken = &v
	}
	proj, list, _, _, err := c.s.upsertProject(ctx, params, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"project":  proj,
		"projects": list,
	}, nil
}

func (c *serverWorkspaceAdminController) DeleteProject(ctx context.Context, projectID string) (any, error) {
	list, _, _, err := c.s.deleteProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"deleted":    true,
		"project_id": strings.TrimSpace(projectID),
		"projects":   list,
	}, nil
}

func (c *serverWorkspaceAdminController) GetProjectConfig(ctx context.Context, projectID string) (any, error) {
	res, _, _, err := c.s.getProjectRepoConfig(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (c *serverWorkspaceAdminController) SetProjectConfig(ctx context.Context, req mcp.ProjectConfigSetRequest) (any, error) {
	res, _, _, err := c.s.putProjectRepoConfig(ctx, req.ProjectID, req.RawTOML, req.Config)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (c *serverWorkspaceAdminController) SetSessionProjects(ctx context.Context, req mcp.SessionProjectsSetRequest) (any, error) {
	callerSID := strings.TrimSpace(req.CallerSessionID)
	targetSID := strings.TrimSpace(req.TargetSessionID)
	if targetSID != "" && targetSID != callerSID {
		return nil, errors.New("cannot modify another session's projects")
	}
	if targetSID == "" {
		targetSID = callerSID
	}
	if targetSID == "" {
		return nil, errors.New("session_id is required")
	}
	res, _, _, err := c.s.updateSessionProjects(ctx, targetSID, req.PrimaryProjectID, req.HasPrimary, req.LinkedProjectIDs, req.HasLinked)
	if err != nil {
		return nil, err
	}
	return res, nil
}
