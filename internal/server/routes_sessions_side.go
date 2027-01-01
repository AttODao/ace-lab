package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

func isSideSessionRow(row sessionRow) bool {
	return row.Source == "side_session"
}

func (s *Server) findSideSessionForParent(ctx context.Context, parentID string) (sessionRow, bool, error) {
	row := s.store.Reader().QueryRowContext(ctx,
		`SELECT `+sessionSelectCols+` FROM sessions WHERE parent_session_id = ? AND source = 'side_session' ORDER BY updated_at DESC LIMIT 1;`,
		parentID,
	)
	r, err := s.scanSessionRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRow{}, false, nil
	}
	if err != nil {
		return sessionRow{}, false, err
	}
	return r, true, nil
}

func (s *Server) listSideSessionsForParent(ctx context.Context, parentID string) ([]sessionRow, error) {
	rows, err := s.store.Reader().QueryContext(ctx,
		`SELECT `+sessionSelectCols+` FROM sessions WHERE parent_session_id = ? AND source = 'side_session' ORDER BY updated_at DESC, id ASC;`,
		parentID,
	)
	if err != nil {
		return nil, err
	}
	var out []sessionRow
	for rows.Next() {
		r, serr := s.scanSessionRow(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		out = append(out, r)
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

func (s *Server) deleteSideSessionsForParent(ctx context.Context, parentID string) (int, error) {
	sides, err := s.listSideSessionsForParent(ctx, parentID)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, side := range sides {
		stopCtx, cancel := context.WithTimeout(ctx, stopSessionSLATimeout)
		s.stopSessionResources(stopCtx, side.ID)
		cancel()

		if derr := s.store.DeleteSession(ctx, side.ID); derr != nil {
			if errors.Is(derr, db.ErrSessionNotFound) {
				s.deleteAutoTitleGen(side.ID)
				continue
			}
			return deleted, derr
		}
		s.deleteAutoTitleGen(side.ID)
		if s.acp != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if derr := s.acp.DeleteSession(cleanupCtx, side.ID); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
				s.reportErr(derr)
			}
			cleanupCancel()
		}
		s.publishSessionUpdated(side.ID, "deleted", s.clock.Now().Unix())

		// Clean only side-session-owned runtime artifacts; never touch parent's worktree or git branch.
		if strings.TrimSpace(s.cfg.RuntimeDir) != "" {
			if addDir, _ := acp.SessionSkillsAddDir(s.cfg.RuntimeDir, side.ID); addDir != "" {
				if rerr := removeReadOnlyDirTree(addDir); rerr != nil {
					s.reportErr(rerr)
				}
			}
			var acpRef string
			if side.ACPSessionRef != nil {
				acpRef = strings.TrimSpace(*side.ACPSessionRef)
			}
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if cerr := acp.CleanupSessionRuntimeDir(cleanupCtx, s.cfg.RuntimeDir, "", side.ID, acpRef); cerr != nil {
				s.reportErr(cerr)
			}
			cleanupCancel()
			if !strings.ContainsAny(side.ID, `/\`) && side.ID != "." && side.ID != ".." {
				if terr := knowledge.CleanupTrialSkills(s.cfg.RuntimeDir, side.ID); terr != nil {
					s.reportErr(terr)
				}
			}
		}
		if _, derr := s.store.DeleteSessionDraftInput(ctx, side.ID); derr != nil {
			s.reportErr(derr)
		}
		deleted++
	}
	return deleted, nil
}

func (s *Server) resolveSideSessionBinding(parent sessionRow) (engineID, modelID, effort, profileID string) {
	var binding config.RoleBinding
	var ok bool
	if slotRes, found := s.EffectiveFeatureSlot(config.FeatureSlotSideSession); found &&
		strings.TrimSpace(slotRes.Effective.Engine) != "" &&
		strings.TrimSpace(slotRes.Effective.Model) != "" {
		if _, exists := s.bundle.Engines.Engines[slotRes.Effective.Engine]; exists {
			binding = slotRes.Effective
			ok = true
		}
	}
	if !ok {
		if slotRes, found := s.EffectiveFeatureSlot(config.FeatureSlotChat); found &&
			strings.TrimSpace(slotRes.Effective.Engine) != "" &&
			strings.TrimSpace(slotRes.Effective.Model) != "" {
			if _, exists := s.bundle.Engines.Engines[slotRes.Effective.Engine]; exists {
				binding = slotRes.Effective
				ok = true
			}
		}
	}
	if ok {
		engineID = binding.Engine
		modelID = binding.Model
		profileID = binding.BehaviorProfile
		effort = strings.TrimSpace(binding.DefaultEffort)
		if effort == "" {
			effort = s.resolveDefaultEffort(engineID, modelID, &binding)
		}
	} else {
		engineID = parent.EngineID
		modelID = parent.ModelID
		effort = parent.Effort
		profileID = parent.BehaviorProfileID
	}
	if profileID == "" {
		if eff := s.EffectiveProfile("", engineID, modelID); eff.ProfileID != "" {
			profileID = eff.ProfileID
		} else {
			profileID = parent.BehaviorProfileID
		}
	}
	return engineID, modelID, effort, profileID
}

func equalOptionalStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func (s *Server) syncSideSessionFromParentAndSlot(ctx context.Context, side, parent sessionRow) (sessionRow, error) {
	if side.AttentionState == "running" || side.AttentionState == "waiting_exec" {
		return side, nil
	}
	engineID, modelID, effort, profileID := s.resolveSideSessionBinding(parent)
	linkedJSON := parent.LinkedProjectIDs
	if strings.TrimSpace(linkedJSON) == "" {
		linkedJSON = "[]"
	}
	modelChanged := side.EngineID != engineID || side.ModelID != modelID || side.Effort != effort || side.BehaviorProfileID != profileID
	parentChanged := !equalOptionalStringPtr(side.PrimaryProjectID, parent.PrimaryProjectID) ||
		side.LinkedProjectIDs != linkedJSON ||
		side.WorktreePath != parent.WorktreePath ||
		!equalOptionalStringPtr(side.GitBranch, parent.GitBranch)
	modeFixNeeded := side.Mode != "ask_plan" || side.UnattendedMode
	if !modelChanged && !parentChanged && !modeFixNeeded {
		return side, nil
	}
	nowUnix := s.clock.Now().Unix()
	var primaryVal, branchVal any
	if parent.PrimaryProjectID != nil && strings.TrimSpace(*parent.PrimaryProjectID) != "" {
		primaryVal = strings.TrimSpace(*parent.PrimaryProjectID)
	}
	if parent.GitBranch != nil && strings.TrimSpace(*parent.GitBranch) != "" {
		branchVal = strings.TrimSpace(*parent.GitBranch)
	}
	resetACP := modelChanged || side.WorktreePath != parent.WorktreePath
	var (
		res sql.Result
		err error
	)
	if resetACP {
		res, err = s.store.Writer().ExecContext(ctx, `
			UPDATE sessions
			SET primary_project_id = ?, linked_project_ids = ?, worktree_path = ?, git_branch = ?,
			    mode = 'ask_plan', unattended_mode = 0,
			    engine_id = ?, model_id = ?, effort = ?, behavior_profile_id = ?,
			    acp_session_ref = NULL, frozen_prefix_sha256 = NULL, updated_at = ?
			WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
			primaryVal, linkedJSON, parent.WorktreePath, branchVal,
			engineID, modelID, effort, profileID, nowUnix, side.ID,
		)
	} else {
		res, err = s.store.Writer().ExecContext(ctx, `
			UPDATE sessions
			SET primary_project_id = ?, linked_project_ids = ?, worktree_path = ?, git_branch = ?,
			    mode = 'ask_plan', unattended_mode = 0,
			    engine_id = ?, model_id = ?, effort = ?, behavior_profile_id = ?,
			    updated_at = ?
			WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
			primaryVal, linkedJSON, parent.WorktreePath, branchVal,
			engineID, modelID, effort, profileID, nowUnix, side.ID,
		)
	}
	if err != nil {
		return side, err
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return side, aerr
	}
	if resetACP && affected > 0 {
		stopCtx, cancel := context.WithTimeout(ctx, stopSessionSLATimeout)
		s.stopSessionResources(stopCtx, side.ID)
		cancel()
	}
	reloaded, lerr := s.loadSessionRow(ctx, side.ID)
	if lerr != nil {
		return side, lerr
	}
	return reloaded, nil
}

func (s *Server) handleGetSideSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	parent, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if isSideSessionRow(parent) {
		writeJSONError(w, http.StatusUnprocessableEntity, "nested_side_session_forbidden", "cannot inspect a side session on another side session")
		return
	}
	curSettings, _ := s.CurrentSettings()
	slotView := s.buildFeatureSlotView(curSettings, config.FeatureSlotSideSession)
	sideRow, found, err := s.findSideSessionForParent(ctx, parent.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if !found {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"exists":            false,
			"parent_session_id": parent.ID,
			"configured_slot":   slotView,
			"events":            []eventView{},
		})
		return
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	events, _, err := s.querySessionEventsPage(ctx, sideRow.ID, 0, 0, 200)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	resp := map[string]any{
		"exists":            true,
		"parent_session_id": parent.ID,
		"session":           s.toSessionView(sideRow, projMap),
		"events":            events,
		"configured_slot":   slotView,
	}
	if s.acp != nil {
		if snap, active := s.acp.ActiveTurnSnapshot(sideRow.ID); active {
			resp["active_turn"] = snap
		}
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateOrGetSideSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Reset bool `json:"reset"`
	}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	parent, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if isSideSessionRow(parent) {
		writeJSONError(w, http.StatusUnprocessableEntity, "nested_side_session_forbidden", "cannot create a side session on another side session")
		return
	}
	if parent.AttentionState == "archived" {
		writeJSONError(w, http.StatusConflict, "session_archived", "cannot create a side session for an archived session")
		return
	}

	var (
		sideRow    sessionRow
		statusCode int
		createdNew bool
		errStatus  int
		errCode    string
		errMsg     string
	)
	func() {
		s.sideSessionMu.Lock()
		defer s.sideSessionMu.Unlock()

		reloadedParent, err := s.loadSessionRow(ctx, id)
		if err != nil {
			if errors.Is(err, db.ErrSessionNotFound) {
				errStatus, errCode, errMsg = http.StatusNotFound, "not_found", "session not found"
				return
			}
			errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", err.Error()
			return
		}
		parent = reloadedParent
		if isSideSessionRow(parent) {
			errStatus, errCode, errMsg = http.StatusUnprocessableEntity, "nested_side_session_forbidden", "cannot create a side session on another side session"
			return
		}
		if parent.AttentionState == "archived" {
			errStatus, errCode, errMsg = http.StatusConflict, "session_archived", "cannot create a side session for an archived session"
			return
		}

		if req.Reset {
			if _, derr := s.deleteSideSessionsForParent(ctx, parent.ID); derr != nil {
				errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", derr.Error()
				return
			}
		} else {
			existing, found, ferr := s.findSideSessionForParent(ctx, parent.ID)
			if ferr != nil {
				errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", ferr.Error()
				return
			}
			if found {
				if existing.AttentionState != "running" && existing.AttentionState != "waiting_exec" {
					synced, serr := s.syncSideSessionFromParentAndSlot(ctx, existing, parent)
					if serr != nil {
						errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", serr.Error()
						return
					}
					existing = synced
				}
				sideRow = existing
				statusCode = http.StatusOK
				return
			}
		}

		var parsedParentLinked []string
		if parent.LinkedProjectIDs != "" && parent.LinkedProjectIDs != "[]" {
			if jerr := json.Unmarshal([]byte(parent.LinkedProjectIDs), &parsedParentLinked); jerr != nil {
				parsedParentLinked = []string{}
			}
		}
		if parsedParentLinked == nil {
			parsedParentLinked = []string{}
		}
		engineID, modelID, effort, profileID := s.resolveSideSessionBinding(parent)
		sideID := ulid.Make().String()
		parentID := parent.ID
		nowUnix := s.clock.Now().Unix()

		if ierr := s.store.InsertSession(ctx, db.SessionRecord{
			ID:                sideID,
			PrimaryProjectID:  parent.PrimaryProjectID,
			LinkedProjectIDs:  parsedParentLinked,
			ParentSessionID:   &parentID,
			Title:             "Side: " + parent.Title,
			Source:            "side_session",
			TaskKind:          "side_session",
			Mode:              "ask_plan",
			UnattendedMode:    false,
			WorktreePath:      parent.WorktreePath,
			GitBranch:         parent.GitBranch,
			RoleID:            string(config.RoleImplementer),
			EngineID:          engineID,
			ModelID:           modelID,
			Effort:            effort,
			BehaviorProfileID: profileID,
			AttentionState:    "idle",
			UpdatedAt:         nowUnix,
		}); ierr != nil {
			errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", "failed to create side session: "+ierr.Error()
			return
		}
		loaded, lerr := s.loadSessionRow(ctx, sideID)
		if lerr != nil {
			errStatus, errCode, errMsg = http.StatusInternalServerError, "db_error", lerr.Error()
			return
		}
		sideRow = loaded
		statusCode = http.StatusCreated
		createdNew = true
	}()
	if errStatus != 0 {
		writeJSONError(w, errStatus, errCode, errMsg)
		return
	}

	curSettings, _ := s.CurrentSettings()
	slotView := s.buildFeatureSlotView(curSettings, config.FeatureSlotSideSession)
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	events := []eventView{}
	if !createdNew {
		loadedEvents, _, eerr := s.querySessionEventsPage(ctx, sideRow.ID, 0, 0, 200)
		if eerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
			return
		}
		events = loadedEvents
	}
	resp := map[string]any{
		"exists":            true,
		"parent_session_id": parent.ID,
		"session":           s.toSessionView(sideRow, projMap),
		"events":            events,
		"configured_slot":   slotView,
	}
	if !createdNew && s.acp != nil {
		if snap, active := s.acp.ActiveTurnSnapshot(sideRow.ID); active {
			resp["active_turn"] = snap
		}
	}
	s.writeJSON(w, statusCode, resp)
}

func (s *Server) handleDeleteSideSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	parent, ok := s.requireSession(ctx, w, id)
	if !ok {
		return
	}
	if isSideSessionRow(parent) {
		writeJSONError(w, http.StatusUnprocessableEntity, "nested_side_session_forbidden", "cannot delete a side session on another side session")
		return
	}
	s.sideSessionMu.Lock()
	deleted, err := s.deleteSideSessionsForParent(ctx, parent.ID)
	s.sideSessionMu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"deleted_count": deleted,
	})
}

var _ mcp.ParentContextProvider = (*Server)(nil)

type parentContextGate struct {
	Name      string `json:"name"`
	Cmd       string `json:"cmd"`
	Backend   string `json:"backend,omitempty"`
	LockClass string `json:"lock_class,omitempty"`
}

type parentContextProjectDetail struct {
	ID             string              `json:"id"`
	Role           string              `json:"role"`
	Monogram       string              `json:"monogram"`
	DisplayName    string              `json:"display_name"`
	RootPath       string              `json:"root_path"`
	CapabilityTags []string            `json:"capability_tags"`
	AccentToken    string              `json:"accent_token"`
	Gates          []parentContextGate `json:"gates"`
}

type parentContextFlowNode struct {
	ID           string `json:"id"`
	WaveIndex    int    `json:"wave_index"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	WorktreePath string `json:"worktree_path,omitempty"`
	ErrorSummary string `json:"error_summary,omitempty"`
}

type parentContextFlowRun struct {
	ID          string                  `json:"id"`
	Title       string                  `json:"title"`
	Status      string                  `json:"status"`
	CurrentWave int                     `json:"current_wave"`
	TotalWaves  int                     `json:"total_waves"`
	CreatedAt   int64                   `json:"created_at"`
	FinishedAt  *int64                  `json:"finished_at,omitempty"`
	Nodes       []parentContextFlowNode `json:"nodes"`
}

func (s *Server) scopedParentProjects(ctx context.Context, parent sessionRow) ([]projectView, []parentContextProjectDetail, error) {
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		return nil, nil, err
	}
	type scopedEntry struct {
		id   string
		role string
	}
	var ordered []scopedEntry
	seen := make(map[string]bool)
	if parent.PrimaryProjectID != nil && strings.TrimSpace(*parent.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*parent.PrimaryProjectID)
		seen[pid] = true
		ordered = append(ordered, scopedEntry{id: pid, role: "primary"})
	}
	if parent.LinkedProjectIDs != "" && parent.LinkedProjectIDs != "[]" {
		var linked []string
		if jerr := json.Unmarshal([]byte(parent.LinkedProjectIDs), &linked); jerr == nil {
			for _, raw := range linked {
				lid := strings.TrimSpace(raw)
				if lid == "" || seen[lid] {
					continue
				}
				seen[lid] = true
				ordered = append(ordered, scopedEntry{id: lid, role: "linked"})
			}
		}
	}
	views := make([]projectView, 0, len(ordered))
	details := make([]parentContextProjectDetail, 0, len(ordered))
	for _, entry := range ordered {
		pv, ok := projMap[entry.id]
		if !ok {
			pc, found := s.projectConfigByID(entry.id)
			if !found {
				continue
			}
			tags := pc.CapabilityTags
			if tags == nil {
				tags = []string{}
			}
			pv = projectView{
				ID:             pc.ID,
				Monogram:       pc.Monogram,
				CategoryGlyph:  pc.CategoryGlyph,
				DisplayName:    pc.DisplayName,
				RootPath:       pc.RootPath,
				CapabilityTags: tags,
				AccentToken:    pc.AccentToken,
			}
		}
		views = append(views, pv)
		gates := []parentContextGate{}
		if strings.TrimSpace(pv.RootPath) != "" {
			if rcfg, lerr := config.LoadProjectRepoConfig(filepath.Join(pv.RootPath, ".ace", "project.toml")); lerr == nil && len(rcfg.Gates) > 0 {
				for _, g := range rcfg.Gates {
					gates = append(gates, parentContextGate{
						Name:      g.Name,
						Cmd:       g.Cmd,
						Backend:   g.Backend,
						LockClass: g.LockClass,
					})
				}
			}
		}
		tags := pv.CapabilityTags
		if tags == nil {
			tags = []string{}
		}
		details = append(details, parentContextProjectDetail{
			ID:             pv.ID,
			Role:           entry.role,
			Monogram:       pv.Monogram,
			DisplayName:    pv.DisplayName,
			RootPath:       pv.RootPath,
			CapabilityTags: tags,
			AccentToken:    pv.AccentToken,
			Gates:          gates,
		})
	}
	return views, details, nil
}

// InspectParentContext implements mcp.ParentContextProvider, returning read-only context
// strictly scoped to req.ParentSessionID and its primary/linked projects, flows, and swarms.
func (s *Server) InspectParentContext(ctx context.Context, req mcp.ParentContextRequest) (any, error) {
	parentID := strings.TrimSpace(req.ParentSessionID)
	if parentID == "" {
		return nil, errors.New("parent_session_id is required")
	}
	parent, err := s.loadSessionRow(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if isSideSessionRow(parent) {
		return nil, errors.New("nested side session inspection is forbidden")
	}

	section := strings.TrimSpace(req.Section)
	if section == "" {
		section = "overview"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = mcp.DefaultParentContextLimit
	}
	if limit > mcp.MaxParentContextLimit {
		limit = mcp.MaxParentContextLimit
	}

	switch section {
	case "overview":
		projViews, _, err := s.scopedParentProjects(ctx, parent)
		if err != nil {
			return nil, err
		}
		recentRaw, _, err := s.querySessionEventsPage(ctx, parent.ID, 0, 0, 12)
		if err != nil {
			return nil, err
		}
		recent := make([]map[string]any, 0, len(recentRaw))
		for _, ev := range recentRaw {
			recent = append(recent, map[string]any{
				"seq":          ev.Seq,
				"turn_seq":     ev.TurnSeq,
				"kind":         ev.Kind,
				"summary_text": procutil.TruncateUTF8Bytes(ev.SummaryText, 800),
				"created_at":   ev.CreatedAt,
			})
		}
		flows, err := s.listFlowSummariesByOriginSession(ctx, false, parent.ID)
		if err != nil {
			return nil, err
		}
		swarms := []mcp.SwarmRunSummary{}
		if s.swarm != nil {
			if listed, serr := s.swarm.ListRuns(ctx, false, parent.ID, 20); serr == nil && len(listed) > 0 {
				swarms = listed
			}
		}
		pendingCard, err := s.queryPendingHandoffCard(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"parent_session": map[string]any{
				"id":                parent.ID,
				"title":             parent.Title,
				"mode":              parent.Mode,
				"attention_state":   parent.AttentionState,
				"attention_summary": parent.AttentionSummary,
				"turn_count":        parent.TurnCount,
				"engine_id":         parent.EngineID,
				"model_id":          parent.ModelID,
				"worktree_path":     parent.WorktreePath,
				"git_branch":        parent.GitBranch,
			},
			"projects":      projViews,
			"recent_events": recent,
			"flows":         flows,
			"swarms":        swarms,
			"handoff_card":  pendingCard,
		}, nil

	case "events":
		events, hasMore, err := s.querySessionEventsPage(ctx, parent.ID, req.AfterSeq, 0, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"parent_session_id": parent.ID,
			"section":           "events",
			"events":            events,
			"has_more":          hasMore,
		}, nil

	case "checkpoints":
		cps, err := s.querySessionCheckpoints(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		if len(cps) > limit {
			cps = cps[:limit]
		}
		return map[string]any{
			"parent_session_id": parent.ID,
			"section":           "checkpoints",
			"checkpoints":       cps,
		}, nil

	case "projects":
		_, details, err := s.scopedParentProjects(ctx, parent)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"parent_session_id": parent.ID,
			"section":           "projects",
			"projects":          details,
		}, nil

	case "flows":
		graphRuns, err := s.listFlowsWithGraph(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		if len(graphRuns) > limit {
			graphRuns = graphRuns[:limit]
		}
		out := make([]parentContextFlowRun, 0, len(graphRuns))
		for _, gr := range graphRuns {
			nodes := make([]parentContextFlowNode, 0, len(gr.Nodes))
			for _, n := range gr.Nodes {
				nodes = append(nodes, parentContextFlowNode{
					ID:           n.ID,
					WaveIndex:    n.WaveIndex,
					Kind:         n.Kind,
					Title:        n.Title,
					Status:       n.Status,
					WorktreePath: n.WorktreePath,
					ErrorSummary: n.ErrorSummary,
				})
			}
			out = append(out, parentContextFlowRun{
				ID:          gr.ID,
				Title:       gr.Title,
				Status:      gr.Status,
				CurrentWave: gr.CurrentWave,
				TotalWaves:  gr.TotalWaves,
				CreatedAt:   gr.CreatedAt,
				FinishedAt:  gr.FinishedAt,
				Nodes:       nodes,
			})
		}
		return map[string]any{
			"parent_session_id": parent.ID,
			"section":           "flows",
			"flows":             out,
		}, nil

	case "swarms":
		if s.swarm == nil {
			return map[string]any{
				"parent_session_id": parent.ID,
				"section":           "swarms",
				"swarms":            []any{},
			}, nil
		}
		runs, err := s.swarm.ListRuns(ctx, false, parent.ID, limit)
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(runs))
		for i, sum := range runs {
			if i < 5 {
				if detail, gerr := s.swarm.GetRun(ctx, sum.ID, true, 0, 20); gerr == nil {
					out = append(out, detail)
					continue
				}
			}
			out = append(out, sum)
		}
		return map[string]any{
			"parent_session_id": parent.ID,
			"section":           "swarms",
			"swarms":            out,
		}, nil

	default:
		return nil, fmt.Errorf("invalid parent context section %q", section)
	}
}

func (s *Server) buildSideSessionSystemPrompt(_ context.Context, _ sessionRow, parentRow sessionRow) string {
	var b strings.Builder
	b.WriteString("## Side Session Mode (Strictly Read-Only)\n")
	b.WriteString("You are a read-only Side Session attached strictly to parent session ")
	b.WriteString(parentRow.ID)
	if title := strings.TrimSpace(parentRow.Title); title != "" {
		b.WriteString(" (\"")
		b.WriteString(title)
		b.WriteString("\")")
	}
	b.WriteString(".\n")
	b.WriteString("- Scope: You may ONLY inspect this parent session, its primary and linked projects, its flows, and its swarms.\n")
	b.WriteString("- Available read-only tools: ace_parent_context, ace_read, ace_shell (read-only), ace_flow_list, ace_flow_get, ace_swarm_list, ace_swarm_get.\n")
	b.WriteString("- Hard restrictions: You CANNOT edit files, write to disk, mutate git state, launch or cancel flows/swarms, change settings, or execute implementation work.\n")
	b.WriteString("- Purpose: Help the user inspect progress, diagnose failures or stalls, explain code/logs/flows/swarms, and plan safe guidance or interventions to send to the parent session.")
	return b.String()
}
