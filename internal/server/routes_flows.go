package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
)

func (s *Server) registerFlowRoutes() {
	s.mux.HandleFunc("GET /api/v1/flows", s.handleListFlows)
	s.mux.HandleFunc("POST /api/v1/flows", s.handleCreateFlow)
	s.mux.HandleFunc("GET /api/v1/flows/{run_id}", s.handleGetFlow)
	s.mux.HandleFunc("DELETE /api/v1/flows/{run_id}", s.handleDeleteFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/steer", s.handleSteerFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/ack", s.handleAckFlowNode)
}

type flowSummaryView struct {
	ID               string  `json:"id"`
	PrimaryProjectID *string `json:"primary_project_id"`
	Title            string  `json:"title"`
	CurrentWave      int     `json:"current_wave"`
	TotalWaves       int     `json:"total_waves"`
	Status           string  `json:"status"`
	CreatedAt        int64   `json:"created_at"`
	FinishedAt       *int64  `json:"finished_at,omitempty"`
}

func (s *Server) listFlowSummaries(ctx context.Context, activeOnly bool) ([]flowSummaryView, error) {
	q := `SELECT id, primary_project_id, title, current_wave, total_waves, status, created_at, finished_at FROM flow_runs`
	if activeOnly {
		q += ` WHERE status IN ('queued', 'running', 'failed')`
	}
	q += ` ORDER BY created_at DESC LIMIT 100;`
	rows, err := s.store.Reader().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_runs: %w", err)
	}
	out := []flowSummaryView{}
	for rows.Next() {
		var fv flowSummaryView
		var proj sql.NullString
		var fin sql.NullInt64
		if serr := rows.Scan(&fv.ID, &proj, &fv.Title, &fv.CurrentWave, &fv.TotalWaves, &fv.Status, &fv.CreatedAt, &fin); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fv.PrimaryProjectID = nullStrPtr(proj)
		if fin.Valid {
			v := fin.Int64
			fv.FinishedAt = &v
		}
		out = append(out, fv)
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

func (s *Server) handleListFlows(w http.ResponseWriter, r *http.Request) {
	flows, err := s.listFlowSummaries(r.Context(), false)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"flows": flows})
}

type flowEdgeJSON struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type flowNodeJSON struct {
	ID                      string  `json:"id"`
	RunID                   string  `json:"run_id"`
	WaveIndex               int     `json:"wave_index"`
	Kind                    string  `json:"kind"`
	ProjectID               *string `json:"project_id"`
	RepoPath                string  `json:"repo_path,omitempty"`
	WorktreePath            string  `json:"worktree_path,omitempty"`
	LockClass               string  `json:"lock_class"`
	Backend                 string  `json:"backend,omitempty"`
	ResourceLock            string  `json:"resource_lock,omitempty"`
	Title                   string  `json:"title"`
	PromptSpec              string  `json:"prompt_spec"`
	WorkerSessionID         *string `json:"worker_session_id,omitempty"`
	Status                  string  `json:"status"`
	ResolutionState         string  `json:"resolution_state"`
	ConsecutiveGateFailures int     `json:"consecutive_gate_failures"`
	CompletedOrder          *int64  `json:"completed_order,omitempty"`
	ErrorSummary            string  `json:"error_summary,omitempty"`
	UpdatedAt               int64   `json:"updated_at"`
}

type flowRunJSON struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	CurrentWave int            `json:"current_wave"`
	TotalWaves  int            `json:"total_waves"`
	Status      string         `json:"status"`
	CreatedAt   int64          `json:"created_at"`
	FinishedAt  *int64         `json:"finished_at,omitempty"`
	Nodes       []flowNodeJSON `json:"nodes"`
	Edges       []flowEdgeJSON `json:"edges"`
}

func toFlowNodeJSON(n flow.NodeView) flowNodeJSON {
	return flowNodeJSON{
		ID:                      n.ID,
		RunID:                   n.RunID,
		WaveIndex:               n.WaveIndex,
		Kind:                    n.Kind,
		ProjectID:               n.ProjectID,
		RepoPath:                n.RepoPath,
		WorktreePath:            n.WorktreePath,
		LockClass:               n.LockClass,
		Backend:                 n.Backend,
		ResourceLock:            n.ResourceLock,
		Title:                   n.Title,
		PromptSpec:              n.PromptSpec,
		WorkerSessionID:         n.WorkerSessionID,
		Status:                  n.Status,
		ResolutionState:         n.ResolutionState,
		ConsecutiveGateFailures: n.ConsecutiveGateFailures,
		CompletedOrder:          n.CompletedOrder,
		ErrorSummary:            n.ErrorSummary,
		UpdatedAt:               n.UpdatedAt,
	}
}

func toFlowRunJSON(rv flow.RunView) flowRunJSON {
	nodes := make([]flowNodeJSON, len(rv.Nodes))
	for i, n := range rv.Nodes {
		nodes[i] = toFlowNodeJSON(n)
	}
	edges := make([]flowEdgeJSON, len(rv.Edges))
	for i, e := range rv.Edges {
		edges[i] = flowEdgeJSON{From: e.From, To: e.To}
	}
	return flowRunJSON{
		ID:          rv.ID,
		Title:       rv.Title,
		CurrentWave: rv.CurrentWave,
		TotalWaves:  rv.TotalWaves,
		Status:      rv.Status,
		CreatedAt:   rv.CreatedAt,
		FinishedAt:  rv.FinishedAt,
		Nodes:       nodes,
		Edges:       edges,
	}
}

func (s *Server) isAllowedRepoPath(repoPath string) bool {
	cand := filepath.Clean(repoPath)
	if !filepath.IsAbs(cand) {
		return false
	}
	for _, pc := range s.cfg.Projects {
		if pc.RootPath == "" {
			continue
		}
		cleanRoot := filepath.Clean(pc.RootPath)
		if cand == cleanRoot {
			return true
		}
		if evalCand, err1 := filepath.EvalSymlinks(cand); err1 == nil {
			if evalRoot, err2 := filepath.EvalSymlinks(cleanRoot); err2 == nil && evalCand == evalRoot {
				return true
			}
		}
	}
	wtRoot := filepath.Clean(s.worktreesRoot())
	if strings.HasPrefix(cand, wtRoot+string(filepath.Separator)) {
		check := cand
		for {
			if evalCheck, err := filepath.EvalSymlinks(check); err == nil {
				evalWT := wtRoot
				if er, err2 := filepath.EvalSymlinks(wtRoot); err2 == nil {
					evalWT = er
				}
				return strings.HasPrefix(evalCheck, evalWT+string(filepath.Separator)) || evalCheck == evalWT
			}
			if _, lerr := os.Lstat(check); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
				return false
			}
			parent := filepath.Dir(check)
			if parent == check {
				break
			}
			check = parent
		}
		return false
	}
	return false
}

func (s *Server) handleCreateFlow(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct {
		ID               string   `json:"id"`
		PrimaryProjectID *string  `json:"primary_project_id"`
		LinkedProjectIDs []string `json:"linked_project_ids"`
		OriginSessionID  *string  `json:"origin_session_id"`
		Title            string   `json:"title"`
		Start            bool     `json:"start"`
		Nodes            []struct {
			ID           string   `json:"id"`
			Kind         string   `json:"kind"`
			ProjectID    string   `json:"project_id"`
			RepoPath     string   `json:"repo_path"`
			LockClass    string   `json:"lock_class"`
			Backend      string   `json:"backend"`
			Title        string   `json:"title"`
			PromptSpec   string   `json:"prompt_spec"`
			ResourceLock string   `json:"resource_lock"`
			DependsOn    []string `json:"depends_on"`
		} `json:"nodes"`
		Edges []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"edges"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Start && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new flow start")
		return
	}
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		if _, ok := s.projectConfigByID(pid); !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown primary_project_id %q", pid))
			return
		}
		req.PrimaryProjectID = &pid
	}
	for _, lid := range req.LinkedProjectIDs {
		lid = strings.TrimSpace(lid)
		if lid == "" {
			continue
		}
		if _, ok := s.projectConfigByID(lid); !ok {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown linked_project_id %q", lid))
			return
		}
	}
	if req.OriginSessionID != nil && strings.TrimSpace(*req.OriginSessionID) != "" {
		osid := strings.TrimSpace(*req.OriginSessionID)
		if _, serr := s.loadSessionRow(r.Context(), osid); serr != nil {
			if errors.Is(serr, db.ErrSessionNotFound) {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_origin_session", fmt.Sprintf("origin_session_id %q not found", osid))
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "db_error", serr.Error())
			return
		}
		req.OriginSessionID = &osid
	}
	if trimmedID := strings.TrimSpace(req.ID); trimmedID != "" {
		var exists int
		if qerr := s.store.Reader().QueryRowContext(r.Context(), `SELECT COUNT(*) FROM flow_runs WHERE id = ?;`, trimmedID).Scan(&exists); qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		if exists > 0 {
			writeJSONError(w, http.StatusConflict, "already_exists", fmt.Sprintf("flow run %q already exists", trimmedID))
			return
		}
		req.ID = trimmedID
	}

	nodes := make([]flow.NodeSpec, len(req.Nodes))
	for i, n := range req.Nodes {
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" && req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
			pid = strings.TrimSpace(*req.PrimaryProjectID)
		}
		var projCfg config.ProjectConfig
		hasProjCfg := false
		if pid != "" {
			pc, ok := s.projectConfigByID(pid)
			if !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("node %q references unknown project_id %q", n.ID, pid))
				return
			}
			projCfg = pc
			hasProjCfg = true
		}
		repoPath := strings.TrimSpace(n.RepoPath)
		if repoPath == "" && hasProjCfg && strings.TrimSpace(projCfg.RootPath) != "" {
			repoPath = strings.TrimSpace(projCfg.RootPath)
		}
		if repoPath != "" && !s.isAllowedRepoPath(repoPath) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_repo_path", fmt.Sprintf("node %q repo_path must match a configured project or managed worktree", n.ID))
			return
		}
		nodes[i] = flow.NodeSpec{
			ID:           n.ID,
			Kind:         n.Kind,
			ProjectID:    pid,
			RepoPath:     repoPath,
			LockClass:    n.LockClass,
			Backend:      n.Backend,
			Title:        n.Title,
			PromptSpec:   n.PromptSpec,
			ResourceLock: n.ResourceLock,
			DependsOn:    n.DependsOn,
		}
	}
	edges := make([]flow.EdgeSpec, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = flow.EdgeSpec{From: e.From, To: e.To}
	}
	rv, err := s.flow.CreateRun(r.Context(), flow.RunSpec{
		ID:               req.ID,
		PrimaryProjectID: req.PrimaryProjectID,
		LinkedProjectIDs: req.LinkedProjectIDs,
		OriginSessionID:  req.OriginSessionID,
		Title:            req.Title,
		Nodes:            nodes,
		Edges:            edges,
	})
	if err != nil {
		if errors.Is(err, flow.ErrFlowCycleDetected) {
			writeJSONError(w, http.StatusUnprocessableEntity, "cycle_detected", err.Error())
			return
		}
		if errors.Is(err, flow.ErrInvalidNodeSpec) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_node_spec", err.Error())
			return
		}
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			writeJSONError(w, http.StatusConflict, "already_exists", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
		return
	}
	if req.Start {
		runID := rv.ID
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			if _, eerr := s.flow.ExecuteRun(s.bgCtx, runID); eerr != nil && !errors.Is(eerr, context.Canceled) {
				s.reportErr(eerr)
			}
		}()
	}
	s.writeJSON(w, http.StatusCreated, toFlowRunJSON(rv))
}

func (s *Server) handleGetFlow(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	runID := r.PathValue("run_id")
	rv, err := s.flow.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, flow.ErrFlowRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, toFlowRunJSON(rv))
}

func (s *Server) handleDeleteFlow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	runID := r.PathValue("run_id")
	if s.flow != nil {
		if err := s.flow.CancelRun(ctx, runID); err != nil {
			if errors.Is(err, flow.ErrFlowRunNotFound) {
				writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
				return
			}
			if !errors.Is(err, flow.ErrInvalidNodeState) {
				writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
				return
			}
		}
	}
	if err := s.store.DeleteFlowRun(ctx, runID); err != nil {
		if errors.Is(err, db.ErrFlowRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"run_id":  runID,
	})
}

func (s *Server) handleSteerFlowNode(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	ctx := r.Context()
	runID := r.PathValue("run_id")
	nodeID := r.PathValue("node_id")
	var req struct {
		Action string `json:"action"`
		Text   string `json:"text"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "steer"
	}
	switch action {
	case "steer":
		if strings.TrimSpace(req.Text) == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "text is required for steer action")
			return
		}
		dr, err := s.flow.SteerNode(ctx, runID, nodeID, req.Text)
		if err != nil {
			s.writeFlowNodeErr(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"action":   "steer",
			"delivery": dr.Mode,
			"queue_id": dr.QueueID,
		})
	case "retry":
		nv, err := s.flow.RetryNode(ctx, runID, nodeID)
		if err != nil {
			s.writeFlowNodeErr(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"action": "retry",
			"node":   toFlowNodeJSON(nv),
		})
	case "skip":
		if err := s.flow.SkipNode(ctx, runID, nodeID); err != nil {
			s.writeFlowNodeErr(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"action":  "skip",
			"skipped": true,
			"node_id": nodeID,
		})
	case "cancel":
		if err := s.flow.StopNode(ctx, runID, nodeID); err != nil {
			s.writeFlowNodeErr(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"action":   "cancel",
			"canceled": true,
			"node_id":  nodeID,
		})
	default:
		writeJSONError(w, http.StatusBadRequest, "bad_request", "action must be steer, retry, skip, or cancel")
	}
}

func (s *Server) handleAckFlowNode(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	runID := r.PathValue("run_id")
	nodeID := r.PathValue("node_id")
	if err := s.flow.AckNode(r.Context(), runID, nodeID); err != nil {
		s.writeFlowNodeErr(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"acked":            true,
		"run_id":           runID,
		"node_id":          nodeID,
		"resolution_state": flow.ResolutionAcked,
	})
}

func (s *Server) writeFlowNodeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, flow.ErrFlowRunNotFound), errors.Is(err, flow.ErrFlowNodeNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, flow.ErrNodeNotSteerable), errors.Is(err, flow.ErrInvalidNodeState):
		writeJSONError(w, http.StatusConflict, "invalid_node_state", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
	}
}
