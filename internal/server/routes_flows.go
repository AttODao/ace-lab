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

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
)

func (s *Server) registerFlowRoutes() {
	s.mux.HandleFunc("GET /api/v1/flows", s.handleListFlows)
	s.mux.HandleFunc("POST /api/v1/flows", s.handleCreateFlow)
	s.mux.HandleFunc("GET /api/v1/flows/{run_id}", s.handleGetFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/cancel", s.handleCancelFlow)
	s.mux.HandleFunc("DELETE /api/v1/flows/{run_id}", s.handleDeleteFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/steer", s.handleSteerFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/ack", s.handleAckFlowNode)
}

type flowSummaryView struct {
	ID               string  `json:"id"`
	PrimaryProjectID *string `json:"primary_project_id"`
	OriginSessionID  *string `json:"origin_session_id,omitempty"`
	Title            string  `json:"title"`
	CurrentWave      int     `json:"current_wave"`
	TotalWaves       int     `json:"total_waves"`
	Status           string  `json:"status"`
	CreatedAt        int64   `json:"created_at"`
	FinishedAt       *int64  `json:"finished_at,omitempty"`
}

func (s *Server) listFlowSummaries(ctx context.Context, activeOnly bool) ([]flowSummaryView, error) {
	q := `SELECT id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at FROM flow_runs`
	if activeOnly {
		q += ` WHERE status IN ('queued', 'running', 'failed')`
	}
	q += ` ORDER BY created_at DESC, rowid DESC LIMIT 100;`
	rows, err := s.store.Reader().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_runs: %w", err)
	}
	out := []flowSummaryView{}
	for rows.Next() {
		var fv flowSummaryView
		var proj, originSID sql.NullString
		var fin sql.NullInt64
		if serr := rows.Scan(&fv.ID, &proj, &originSID, &fv.Title, &fv.CurrentWave, &fv.TotalWaves, &fv.Status, &fv.CreatedAt, &fin); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fv.PrimaryProjectID = nullStrPtr(proj)
		fv.OriginSessionID = nullStrPtr(originSID)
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

func (s *Server) listFlowsWithGraph(ctx context.Context) ([]flowRunJSON, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at
		FROM flow_runs
		ORDER BY created_at DESC, rowid DESC
		LIMIT 100;`)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_runs: %w", err)
	}
	runs := []flowRunJSON{}
	idxByID := make(map[string]int)
	var args []any
	for rows.Next() {
		var fr flowRunJSON
		var proj, originSID sql.NullString
		var fin sql.NullInt64
		if serr := rows.Scan(&fr.ID, &proj, &originSID, &fr.Title, &fr.CurrentWave, &fr.TotalWaves, &fr.Status, &fr.CreatedAt, &fin); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fr.PrimaryProjectID = nullStrPtr(proj)
		fr.OriginSessionID = nullStrPtr(originSID)
		if fin.Valid {
			v := fin.Int64
			fr.FinishedAt = &v
		}
		fr.Nodes = []flowNodeJSON{}
		fr.Edges = []flowEdgeJSON{}
		idxByID[fr.ID] = len(runs)
		runs = append(runs, fr)
		args = append(args, fr.ID)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	if len(runs) == 0 {
		return runs, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(runs)), ",")
	var nodeSQL string
	if s.flow != nil {
		nodeSQL = `
			SELECT n.id, n.run_id, n.wave_index, n.node_kind, n.project_id, n.repo_path, n.worktree_path,
			       n.lock_class, COALESCE(m.backend, ''), n.resource_lock, n.title, n.prompt_spec,
			       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
			       n.completed_order, n.error_summary, n.updated_at
			FROM flow_nodes n
			LEFT JOIN flow_node_meta m ON m.run_id = n.run_id AND m.node_id = n.id
			WHERE n.run_id IN (` + placeholders + `)
			ORDER BY CASE WHEN n.completed_order IS NULL THEN 1 ELSE 0 END ASC,
			         n.completed_order ASC,
			         n.wave_index ASC,
			         n.id ASC;`
	} else {
		nodeSQL = `
			SELECT n.id, n.run_id, n.wave_index, n.node_kind, n.project_id, n.repo_path, n.worktree_path,
			       n.lock_class, '', n.resource_lock, n.title, n.prompt_spec,
			       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
			       n.completed_order, n.error_summary, n.updated_at
			FROM flow_nodes n
			WHERE n.run_id IN (` + placeholders + `)
			ORDER BY CASE WHEN n.completed_order IS NULL THEN 1 ELSE 0 END ASC,
			         n.completed_order ASC,
			         n.wave_index ASC,
			         n.id ASC;`
	}
	nrows, err := s.store.Reader().QueryContext(ctx, nodeSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_nodes: %w", err)
	}
	for nrows.Next() {
		var fn flowNodeJSON
		var projID, repoPath, wtPath, resLock, workerSID, errSum sql.NullString
		var compOrder sql.NullInt64
		if serr := nrows.Scan(
			&fn.ID, &fn.RunID, &fn.WaveIndex, &fn.Kind, &projID, &repoPath, &wtPath,
			&fn.LockClass, &fn.Backend, &resLock, &fn.Title, &fn.PromptSpec,
			&workerSID, &fn.Status, &fn.ResolutionState, &fn.ConsecutiveGateFailures,
			&compOrder, &errSum, &fn.UpdatedAt,
		); serr != nil {
			cerr := nrows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fn.ProjectID = nullStrPtr(projID)
		if repoPath.Valid {
			fn.RepoPath = repoPath.String
		}
		if wtPath.Valid {
			fn.WorktreePath = wtPath.String
		}
		if resLock.Valid {
			fn.ResourceLock = resLock.String
		}
		fn.WorkerSessionID = nullStrPtr(workerSID)
		if compOrder.Valid {
			v := compOrder.Int64
			fn.CompletedOrder = &v
		}
		if errSum.Valid {
			fn.ErrorSummary = errSum.String
		}
		if idx, ok := idxByID[fn.RunID]; ok {
			runs[idx].Nodes = append(runs[idx].Nodes, fn)
		}
	}
	if rerr := nrows.Err(); rerr != nil {
		cerr := nrows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := nrows.Close(); cerr != nil {
		return nil, cerr
	}

	edgeSQL := `
		SELECT run_id, from_node_id, to_node_id
		FROM flow_edges
		WHERE run_id IN (` + placeholders + `)
		ORDER BY run_id, from_node_id, to_node_id;`
	erows, err := s.store.Reader().QueryContext(ctx, edgeSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_edges: %w", err)
	}
	for erows.Next() {
		var runID, fromID, toID string
		if serr := erows.Scan(&runID, &fromID, &toID); serr != nil {
			cerr := erows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if idx, ok := idxByID[runID]; ok {
			runs[idx].Edges = append(runs[idx].Edges, flowEdgeJSON{From: fromID, To: toID})
		}
	}
	if rerr := erows.Err(); rerr != nil {
		cerr := erows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := erows.Close(); cerr != nil {
		return nil, cerr
	}
	return runs, nil
}

func (s *Server) handleListFlows(w http.ResponseWriter, r *http.Request) {
	includeGraph := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_graph")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			includeGraph = true
		case "false", "0":
			includeGraph = false
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid include_graph value")
			return
		}
	}
	if includeGraph {
		flows, err := s.listFlowsWithGraph(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"flows": flows})
		return
	}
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
	ID               string         `json:"id"`
	PrimaryProjectID *string        `json:"primary_project_id"`
	OriginSessionID  *string        `json:"origin_session_id,omitempty"`
	Title            string         `json:"title"`
	CurrentWave      int            `json:"current_wave"`
	TotalWaves       int            `json:"total_waves"`
	Status           string         `json:"status"`
	CreatedAt        int64          `json:"created_at"`
	FinishedAt       *int64         `json:"finished_at,omitempty"`
	Nodes            []flowNodeJSON `json:"nodes"`
	Edges            []flowEdgeJSON `json:"edges"`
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
		ID:               rv.ID,
		PrimaryProjectID: rv.PrimaryProjectID,
		OriginSessionID:  rv.OriginSessionID,
		Title:            rv.Title,
		CurrentWave:      rv.CurrentWave,
		TotalWaves:       rv.TotalWaves,
		Status:           rv.Status,
		CreatedAt:        rv.CreatedAt,
		FinishedAt:       rv.FinishedAt,
		Nodes:            nodes,
		Edges:            edges,
	}
}

func (s *Server) isAllowedRepoPath(repoPath string) bool {
	var projMap map[string]projectView
	if s.store != nil {
		if loaded, _, err := s.loadProjectMap(context.Background()); err == nil {
			projMap = loaded
		} else {
			s.reportErr(err)
		}
	}
	return s.isAllowedRepoPathWithProjects(repoPath, projMap)
}

func (s *Server) isAllowedRepoPathWithProjects(repoPath string, projMap map[string]projectView) bool {
	cand := filepath.Clean(repoPath)
	if !filepath.IsAbs(cand) {
		return false
	}
	matchesRoot := func(root string) bool {
		if strings.TrimSpace(root) == "" {
			return false
		}
		cleanRoot := filepath.Clean(root)
		if cand == cleanRoot {
			return true
		}
		if evalCand, err1 := filepath.EvalSymlinks(cand); err1 == nil {
			if evalRoot, err2 := filepath.EvalSymlinks(cleanRoot); err2 == nil && evalCand == evalRoot {
				return true
			}
		}
		return false
	}
	for _, pv := range projMap {
		if matchesRoot(pv.RootPath) {
			return true
		}
	}
	var deleted map[string]bool
	var deletedErr error
	if s.store != nil {
		deleted, deletedErr = s.store.LoadDeletedProjectIDs(context.Background())
		if deletedErr != nil {
			s.reportErr(deletedErr)
		}
	}
	if deletedErr == nil {
		for _, pc := range s.cfg.Projects {
			pid := strings.TrimSpace(pc.ID)
			if deleted[pid] {
				continue
			}
			if _, inDB := projMap[pid]; inDB {
				continue
			}
			if matchesRoot(pc.RootPath) {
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

func (s *Server) lookupProjectRootPath(pid string, projMap map[string]projectView) (string, bool) {
	if pv, ok := projMap[pid]; ok {
		return strings.TrimSpace(pv.RootPath), true
	}
	if pc, ok := s.projectConfigByID(pid); ok {
		return strings.TrimSpace(pc.RootPath), true
	}
	return "", false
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
	projMap, _, err := s.loadProjectMap(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		if _, ok := s.lookupProjectRootPath(pid, projMap); !ok {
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
		if _, ok := s.lookupProjectRootPath(lid, projMap); !ok {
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
		var projRoot string
		if pid != "" {
			rootPath, ok := s.lookupProjectRootPath(pid, projMap)
			if !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("node %q references unknown project_id %q", n.ID, pid))
				return
			}
			projRoot = rootPath
		}
		repoPath := strings.TrimSpace(n.RepoPath)
		if repoPath == "" && projRoot != "" {
			repoPath = projRoot
		}
		if repoPath != "" && !s.isAllowedRepoPathWithProjects(repoPath, projMap) {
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

func (s *Server) handleCancelFlow(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	ctx := r.Context()
	runID := r.PathValue("run_id")
	if err := s.flow.CancelRun(ctx, runID); err != nil {
		s.writeFlowNodeErr(w, err)
		return
	}
	rv, err := s.flow.GetRun(ctx, runID)
	if err != nil {
		s.writeFlowNodeErr(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, toFlowRunJSON(rv))
}

func (s *Server) handleDeleteFlow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	runID := r.PathValue("run_id")
	var rv flow.RunView
	var hasRun bool
	if s.flow != nil {
		if fetched, gerr := s.flow.GetRun(ctx, runID); gerr != nil {
			if errors.Is(gerr, flow.ErrFlowRunNotFound) {
				writeJSONError(w, http.StatusNotFound, "not_found", gerr.Error())
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "flow_error", gerr.Error())
			return
		} else {
			rv = fetched
			hasRun = true
		}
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
		if refreshed, gerr := s.flow.GetRun(ctx, runID); gerr == nil {
			rv = refreshed
			hasRun = true
		}
	}
	projMap, _, perr := s.loadProjectMap(ctx)
	if perr != nil {
		s.reportErr(perr)
	}
	if err := s.store.DeleteFlowRun(ctx, runID); err != nil {
		if errors.Is(err, db.ErrFlowRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if hasRun {
		s.cleanupFlowNodeWorktrees(ctx, runID, rv.Nodes, projMap)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"run_id":  runID,
	})
}

func (s *Server) cleanupFlowNodeWorktrees(ctx context.Context, runID string, nodes []flow.NodeView, projMap map[string]projectView) {
	wtRoot := filepath.Clean(s.worktreesRoot())
	if wtRoot == "" || wtRoot == "." || wtRoot == string(filepath.Separator) {
		return
	}
	prefix := wtRoot + string(filepath.Separator)
	seen := make(map[string]bool)
	for _, nv := range nodes {
		if strings.TrimSpace(nv.WorktreePath) == "" {
			continue
		}
		cleanWT := filepath.Clean(nv.WorktreePath)
		if !strings.HasPrefix(cleanWT, prefix) || seen[cleanWT] {
			continue
		}
		seen[cleanWT] = true
		repoPath := strings.TrimSpace(nv.RepoPath)
		if repoPath == "" && nv.ProjectID != nil && strings.TrimSpace(*nv.ProjectID) != "" {
			if rp, ok := s.lookupProjectRootPath(strings.TrimSpace(*nv.ProjectID), projMap); ok {
				repoPath = rp
			}
		}
		branch := "ace/flow-" + runID + "-" + nv.ID
		if repoPath != "" {
			if _, serr := os.Stat(filepath.Join(repoPath, ".git")); serr == nil {
				s.removeManagedWorktree(ctx, repoPath, cleanWT, branch)
				continue
			}
		}
		if rmErr := os.RemoveAll(cleanWT); rmErr != nil {
			s.reportErr(rmErr)
		}
	}
}

func (s *Server) hasQueuedFlowNodes(ctx context.Context, runID string) bool {
	if s.flow == nil {
		return false
	}
	rv, err := s.flow.GetRun(ctx, runID)
	if err != nil {
		return false
	}
	for _, nv := range rv.Nodes {
		if nv.Status == "queued" {
			return true
		}
	}
	return false
}

func (s *Server) launchResumeFlowAsync(runID string) {
	if s.flow == nil || s.IsDraining() {
		return
	}
	if !s.hasQueuedFlowNodes(s.bgCtx, runID) {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		if rerr := s.flow.ResumeRun(s.bgCtx, runID); rerr != nil && !errors.Is(rerr, context.Canceled) && !errors.Is(rerr, flow.ErrFlowRunAlreadyRunning) {
			s.reportErr(rerr)
		}
	}()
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
		type retryResult struct {
			nv  flow.NodeView
			err error
		}
		resCh := make(chan retryResult, 1)
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			nv, rerr := s.flow.RetryNode(s.bgCtx, runID, nodeID)
			if rerr == nil && nv.Status == "done" {
				s.launchResumeFlowAsync(runID)
			}
			resCh <- retryResult{nv: nv, err: rerr}
		}()
		select {
		case res := <-resCh:
			if res.err != nil {
				s.writeFlowNodeErr(w, res.err)
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"action": "retry",
				"node":   toFlowNodeJSON(res.nv),
			})
		case <-ctx.Done():
			return
		}
	case "skip":
		if err := s.flow.SkipNode(ctx, runID, nodeID); err != nil {
			s.writeFlowNodeErr(w, err)
			return
		}
		s.launchResumeFlowAsync(runID)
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
	case errors.Is(err, flow.ErrFlowRunAlreadyRunning):
		writeJSONError(w, http.StatusConflict, "flow_already_running", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
	}
}
