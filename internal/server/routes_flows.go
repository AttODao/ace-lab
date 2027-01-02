package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/procutil"
)

func (s *Server) registerFlowRoutes() {
	s.mux.HandleFunc("GET /api/v1/flows", s.handleListFlows)
	s.mux.HandleFunc("POST /api/v1/flows", s.handleCreateFlow)
	s.mux.HandleFunc("GET /api/v1/flows/{run_id}", s.handleGetFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes", s.handleAddFlowNodes)
	s.mux.HandleFunc("GET /api/v1/flows/{run_id}/nodes/{node_id}", s.handleGetFlowNodeDetail)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/cancel", s.handleCancelFlow)
	s.mux.HandleFunc("DELETE /api/v1/flows/{run_id}", s.handleDeleteFlow)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/action", s.handleFlowNodeAction)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/steer", s.handleSteerFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/ack", s.handleAckFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/retry", s.handleRetryFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/skip", s.handleSkipFlowNode)
	s.mux.HandleFunc("POST /api/v1/flows/{run_id}/nodes/{node_id}/cancel", s.handleCancelFlowNode)
}

type flowSummaryView struct {
	ID                          string  `json:"id"`
	PrimaryProjectID            *string `json:"primary_project_id"`
	OriginSessionID             *string `json:"origin_session_id,omitempty"`
	OriginSessionTitle          string  `json:"origin_session_title,omitempty"`
	OriginSessionAttentionState string  `json:"origin_session_attention_state,omitempty"`
	Title                       string  `json:"title"`
	MaxPeerRoundTrips           int     `json:"max_peer_round_trips,omitempty"`
	CurrentWave                 int     `json:"current_wave"`
	TotalWaves                  int     `json:"total_waves"`
	Status                      string  `json:"status"`
	HasUnresolvedFailed         bool    `json:"has_unresolved_failed,omitempty"`
	CreatedAt                   int64   `json:"created_at"`
	FinishedAt                  *int64  `json:"finished_at,omitempty"`
}

// listFlowSummaries lists recent flow runs without an origin-session filter.
func (s *Server) listFlowSummaries(ctx context.Context, activeOnly bool) ([]flowSummaryView, error) {
	return s.listFlowSummariesByOriginSession(ctx, activeOnly, "")
}

// flowRunBlockingUnresolvedFailedSQL is the single source of truth for "blocking-only"
// flow failure semantics: a run is attention-worthy only when the run itself failed, its
// origin session is absent or itself blocked/errored, and at least one failed/infra_error
// node is still unresolved.
const flowRunBlockingUnresolvedFailedSQL = `(flow_runs.status = 'failed'
		AND (flow_runs.origin_session_id IS NULL
		     OR TRIM(flow_runs.origin_session_id) = ''
		     OR s.id IS NULL
		     OR s.attention_state IN ('blocked', 'errored'))
		AND EXISTS (
			SELECT 1 FROM flow_nodes fn
			WHERE fn.run_id = flow_runs.id
			  AND fn.status IN ('failed', 'infra_error')
			  AND fn.resolution_state = 'unresolved'
		))`

func (s *Server) listFlowSummariesByOriginSession(ctx context.Context, activeOnly bool, originSessionID string) ([]flowSummaryView, error) {
	originSessionID = strings.TrimSpace(originSessionID)
	q := `SELECT flow_runs.id, flow_runs.primary_project_id, flow_runs.origin_session_id,
		COALESCE(s.title, ''), COALESCE(s.attention_state, ''), flow_runs.title, flow_runs.max_peer_round_trips, flow_runs.current_wave, flow_runs.total_waves, flow_runs.status,
		` + flowRunBlockingUnresolvedFailedSQL + `,
		flow_runs.created_at, flow_runs.finished_at
	FROM flow_runs
	LEFT JOIN sessions s ON s.id = TRIM(flow_runs.origin_session_id)`
	var conds []string
	var args []any
	if originSessionID != "" {
		conds = append(conds, `flow_runs.origin_session_id = ?`)
		args = append(args, originSessionID)
	}
	if activeOnly {
		conds = append(conds, `(flow_runs.status IN ('queued', 'running') OR `+flowRunBlockingUnresolvedFailedSQL+`)`)
	}
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	q += ` ORDER BY flow_runs.created_at DESC, flow_runs.rowid DESC LIMIT 100;`
	rows, err := s.store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_runs: %w", err)
	}
	out := []flowSummaryView{}
	for rows.Next() {
		var fv flowSummaryView
		var proj, originSID sql.NullString
		var originSessionTitle, originAttentionState string
		var hasUnresolved int
		var fin sql.NullInt64
		if serr := rows.Scan(&fv.ID, &proj, &originSID, &originSessionTitle, &originAttentionState, &fv.Title, &fv.MaxPeerRoundTrips, &fv.CurrentWave, &fv.TotalWaves, &fv.Status, &hasUnresolved, &fv.CreatedAt, &fin); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fv.HasUnresolvedFailed = hasUnresolved != 0
		fv.PrimaryProjectID = nullStrPtr(proj)
		fv.OriginSessionID = nullStrPtr(originSID)
		fv.OriginSessionTitle = originSessionTitle
		fv.OriginSessionAttentionState = originAttentionState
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

func (s *Server) listFlowsWithGraph(ctx context.Context, originSessionID string) ([]flowRunJSON, error) {
	originSessionID = strings.TrimSpace(originSessionID)
	q := `
		SELECT flow_runs.id, flow_runs.primary_project_id, flow_runs.origin_session_id,
		       COALESCE(s.title, ''), COALESCE(s.attention_state, ''),
		       CASE WHEN s.id IS NULL THEN 0 ELSE 1 END,
		       flow_runs.title, flow_runs.max_peer_round_trips, flow_runs.current_wave, flow_runs.total_waves,
		       flow_runs.status, flow_runs.created_at, flow_runs.finished_at
		FROM flow_runs
		LEFT JOIN sessions s ON s.id = TRIM(flow_runs.origin_session_id)`
	var queryArgs []any
	if originSessionID != "" {
		q += ` WHERE flow_runs.origin_session_id = ?`
		queryArgs = append(queryArgs, originSessionID)
	}
	q += `
		ORDER BY flow_runs.created_at DESC, flow_runs.rowid DESC
		LIMIT 100;`
	rows, err := s.store.Reader().QueryContext(ctx, q, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("server: query flow_runs: %w", err)
	}
	runs := []flowRunJSON{}
	idxByID := make(map[string]int)
	var args []any
	for rows.Next() {
		var fr flowRunJSON
		var proj, originSID sql.NullString
		var originSessionTitle, originAttentionState string
		var originSessionExists int
		var fin sql.NullInt64
		if serr := rows.Scan(&fr.ID, &proj, &originSID, &originSessionTitle, &originAttentionState, &originSessionExists, &fr.Title, &fr.MaxPeerRoundTrips, &fr.CurrentWave, &fr.TotalWaves, &fr.Status, &fr.CreatedAt, &fin); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fr.PrimaryProjectID = nullStrPtr(proj)
		fr.OriginSessionID = nullStrPtr(originSID)
		fr.OriginSessionTitle = originSessionTitle
		fr.OriginSessionAttentionState = originAttentionState
		fr.originSessionExists = originSessionExists != 0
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
			       COALESCE(n.engine_id, ''), COALESCE(n.model_id, ''), COALESCE(n.effort, ''),
			       COALESCE(n.fallback_engine_id, ''), COALESCE(n.fallback_model_id, ''), COALESCE(n.fallback_effort, ''),
			       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
			       n.completed_order, n.error_summary, n.updated_at,
			       m.started_at, m.finished_at, m.exit_code, COALESCE(m.git_branch, '')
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
			       COALESCE(n.engine_id, ''), COALESCE(n.model_id, ''), COALESCE(n.effort, ''),
			       COALESCE(n.fallback_engine_id, ''), COALESCE(n.fallback_model_id, ''), COALESCE(n.fallback_effort, ''),
			       n.worker_session_id, n.status, n.resolution_state, n.consecutive_gate_failures,
			       n.completed_order, n.error_summary, n.updated_at,
			       NULL, NULL, NULL, ''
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
		var compOrder, startedAt, finishedAt, exitCode sql.NullInt64
		if serr := nrows.Scan(
			&fn.ID, &fn.RunID, &fn.WaveIndex, &fn.Kind, &projID, &repoPath, &wtPath,
			&fn.LockClass, &fn.Backend, &resLock, &fn.Title, &fn.PromptSpec,
			&fn.Engine, &fn.Model, &fn.Effort,
			&fn.FallbackEngine, &fn.FallbackModel, &fn.FallbackEffort,
			&workerSID, &fn.Status, &fn.ResolutionState, &fn.ConsecutiveGateFailures,
			&compOrder, &errSum, &fn.UpdatedAt,
			&startedAt, &finishedAt, &exitCode, &fn.GitBranch,
		); serr != nil {
			cerr := nrows.Close()
			return nil, errors.Join(serr, cerr)
		}
		fn.PromptSpec = procutil.ScrubSecrets(fn.PromptSpec)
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
			fn.ErrorSummary = procutil.ScrubSecrets(errSum.String)
		}
		if startedAt.Valid && startedAt.Int64 > 0 {
			v := startedAt.Int64
			fn.StartedAt = &v
		}
		if finishedAt.Valid && finishedAt.Int64 > 0 {
			v := finishedAt.Int64
			fn.FinishedAt = &v
		}
		if exitCode.Valid {
			v := int(exitCode.Int64)
			fn.ExitCode = &v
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
	for i := range runs {
		runs[i].HasUnresolvedFailed = flowRunHasBlockingUnresolvedFailure(
			runs[i].Status, runs[i].OriginSessionID, runs[i].originSessionExists, runs[i].OriginSessionAttentionState, runs[i].Nodes,
		)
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
	originSessionID := strings.TrimSpace(r.URL.Query().Get("origin_session_id"))
	if includeGraph {
		flows, err := s.listFlowsWithGraph(r.Context(), originSessionID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"flows": flows})
		return
	}
	flows, err := s.listFlowSummariesByOriginSession(r.Context(), false, originSessionID)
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
	ID                      string            `json:"id"`
	RunID                   string            `json:"run_id"`
	WaveIndex               int               `json:"wave_index"`
	Kind                    string            `json:"kind"`
	ProjectID               *string           `json:"project_id"`
	RepoPath                string            `json:"repo_path,omitempty"`
	WorktreePath            string            `json:"worktree_path,omitempty"`
	LockClass               string            `json:"lock_class"`
	Backend                 string            `json:"backend,omitempty"`
	ResourceLock            string            `json:"resource_lock,omitempty"`
	Title                   string            `json:"title"`
	PromptSpec              string            `json:"prompt_spec"`
	Engine                  string            `json:"engine,omitempty"`
	Model                   string            `json:"model,omitempty"`
	Effort                  string            `json:"effort,omitempty"`
	FallbackEngine          string            `json:"fallback_engine,omitempty"`
	FallbackModel           string            `json:"fallback_model,omitempty"`
	FallbackEffort          string            `json:"fallback_effort,omitempty"`
	WorkerSessionID         *string           `json:"worker_session_id,omitempty"`
	Status                  string            `json:"status"`
	ResolutionState         string            `json:"resolution_state"`
	ConsecutiveGateFailures int               `json:"consecutive_gate_failures"`
	CompletedOrder          *int64            `json:"completed_order,omitempty"`
	ErrorSummary            string            `json:"error_summary,omitempty"`
	UpdatedAt               int64             `json:"updated_at"`
	StartedAt               *int64            `json:"started_at,omitempty"`
	FinishedAt              *int64            `json:"finished_at,omitempty"`
	ExitCode                *int              `json:"exit_code,omitempty"`
	OutputExcerpt           string            `json:"output_excerpt,omitempty"`
	GitBranch               string            `json:"git_branch,omitempty"`
	ReviewVerdictJSON       string            `json:"review_verdict_json,omitempty"`
	Argv                    []string          `json:"argv,omitempty"`
	Env                     map[string]string `json:"env,omitempty"`
}

type flowRunJSON struct {
	ID                          string         `json:"id"`
	PrimaryProjectID            *string        `json:"primary_project_id"`
	OriginSessionID             *string        `json:"origin_session_id,omitempty"`
	OriginSessionTitle          string         `json:"origin_session_title,omitempty"`
	OriginSessionAttentionState string         `json:"origin_session_attention_state,omitempty"`
	Title                       string         `json:"title"`
	MaxPeerRoundTrips           int            `json:"max_peer_round_trips,omitempty"`
	CurrentWave                 int            `json:"current_wave"`
	TotalWaves                  int            `json:"total_waves"`
	Status                      string         `json:"status"`
	HasUnresolvedFailed         bool           `json:"has_unresolved_failed,omitempty"`
	CreatedAt                   int64          `json:"created_at"`
	FinishedAt                  *int64         `json:"finished_at,omitempty"`
	Nodes                       []flowNodeJSON `json:"nodes"`
	Edges                       []flowEdgeJSON `json:"edges"`

	// originSessionExists records whether the JOINed origin session row actually exists.
	// It is intentionally unexported so it never leaks into the JSON API while still
	// letting flowRunHasBlockingUnresolvedFailure mirror the SQL predicate exactly.
	originSessionExists bool
}

// flowRunHasBlockingUnresolvedFailure mirrors flowRunBlockingUnresolvedFailedSQL in pure Go:
// a flow run blocks its origin session only when the run itself failed, the origin session row
// is absent or itself blocked/errored, and at least one failed/infra_error node is unresolved.
// originSessionExists must report whether the origin session row actually exists (SQL `s.id IS
// NULL` is false), because a dangling origin_session_id counts as "absent" in SQL too.
func flowRunHasBlockingUnresolvedFailure(status string, originSessionID *string, originSessionExists bool, originAttentionState string, nodes []flowNodeJSON) bool {
	if strings.ToLower(strings.TrimSpace(status)) != "failed" {
		return false
	}
	if originSessionID != nil && strings.TrimSpace(*originSessionID) != "" && originSessionExists {
		att := strings.ToLower(strings.TrimSpace(originAttentionState))
		if att != "blocked" && att != "errored" {
			return false
		}
	}
	for _, n := range nodes {
		if (n.Status == "failed" || n.Status == "infra_error") && n.ResolutionState == flow.ResolutionUnresolved {
			return true
		}
	}
	return false
}

var flowNodeSafeEnvKeys = map[string]bool{
	"CI":       true,
	"TERM":     true,
	"LANG":     true,
	"LC_ALL":   true,
	"TZ":       true,
	"GOFLAGS":  true,
	"NO_COLOR": true,
}

func isSensitiveFlowCLIFlag(arg string) bool {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "--token", "--password", "--api-key", "--secret":
		return true
	default:
		return false
	}
}

func hasSensitiveFlowCLIFlagPrefix(arg string) bool {
	lower := strings.ToLower(strings.TrimSpace(arg))
	return strings.HasPrefix(lower, "--token=") ||
		strings.HasPrefix(lower, "--password=") ||
		strings.HasPrefix(lower, "--api-key=") ||
		strings.HasPrefix(lower, "--secret=")
}

func scrubFlowNodeArgv(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	out := make([]string, len(argv))
	redactNext := false
	for i, arg := range argv {
		if redactNext {
			if arg != "" {
				out[i] = "[REDACTED]"
			} else {
				out[i] = ""
			}
			redactNext = false
			continue
		}
		if hasSensitiveFlowCLIFlagPrefix(arg) {
			if eqIdx := strings.IndexByte(arg, '='); eqIdx >= 0 {
				arg = arg[:eqIdx+1] + "[REDACTED]"
			}
		}
		out[i] = procutil.ScrubSecrets(arg)
		if isSensitiveFlowCLIFlag(arg) {
			redactNext = true
		}
	}
	return out
}

func redactFlowNodeEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if flowNodeSafeEnvKeys[k] {
			out[k] = procutil.ScrubSecrets(v)
		} else {
			out[k] = "[REDACTED]"
		}
	}
	return out
}

func toFlowNodeJSON(n flow.NodeView) flowNodeJSON {
	var startedAt, finishedAt *int64
	if n.StartedAt > 0 {
		v := n.StartedAt
		startedAt = &v
	}
	if n.FinishedAt > 0 {
		v := n.FinishedAt
		finishedAt = &v
	}
	var exitCode *int
	if n.ExitCode != nil {
		v := *n.ExitCode
		exitCode = &v
	}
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
		PromptSpec:              procutil.ScrubSecrets(n.PromptSpec),
		Engine:                  n.EngineID,
		Model:                   n.ModelID,
		Effort:                  n.Effort,
		FallbackEngine:          n.FallbackEngineID,
		FallbackModel:           n.FallbackModelID,
		FallbackEffort:          n.FallbackEffort,
		WorkerSessionID:         n.WorkerSessionID,
		Status:                  n.Status,
		ResolutionState:         n.ResolutionState,
		ConsecutiveGateFailures: n.ConsecutiveGateFailures,
		CompletedOrder:          n.CompletedOrder,
		ErrorSummary:            procutil.ScrubSecrets(n.ErrorSummary),
		UpdatedAt:               n.UpdatedAt,
		StartedAt:               startedAt,
		FinishedAt:              finishedAt,
		ExitCode:                exitCode,
		OutputExcerpt:           procutil.ScrubSecrets(n.OutputExcerpt),
		GitBranch:               n.GitBranch,
		ReviewVerdictJSON:       procutil.ScrubSecrets(n.ReviewVerdictJSON),
		Argv:                    scrubFlowNodeArgv(n.Argv),
		Env:                     redactFlowNodeEnv(n.Env),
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
		ID:                rv.ID,
		PrimaryProjectID:  rv.PrimaryProjectID,
		OriginSessionID:   rv.OriginSessionID,
		Title:             rv.Title,
		MaxPeerRoundTrips: rv.MaxPeerRoundTrips,
		CurrentWave:       rv.CurrentWave,
		TotalWaves:        rv.TotalWaves,
		Status:            rv.Status,
		CreatedAt:         rv.CreatedAt,
		FinishedAt:        rv.FinishedAt,
		Nodes:             nodes,
		Edges:             edges,
	}
}

// enrichFlowRunOriginTitle fills OriginSessionTitle and OriginSessionAttentionState from the
// origin session row when available, and always recomputes HasUnresolvedFailed so standalone
// flows (no origin session) are reported correctly too.
func (s *Server) enrichFlowRunOriginTitle(ctx context.Context, fr *flowRunJSON) {
	if fr == nil {
		return
	}
	if fr.OriginSessionID != nil && s.store != nil {
		sid := strings.TrimSpace(*fr.OriginSessionID)
		if sid != "" {
			var sessTitle, sessAttentionState string
			qerr := s.store.Reader().QueryRowContext(ctx,
				`SELECT COALESCE(title, ''), COALESCE(attention_state, '') FROM sessions WHERE id = ?`, sid).Scan(&sessTitle, &sessAttentionState)
			switch {
			case qerr == nil:
				fr.OriginSessionTitle = sessTitle
				fr.OriginSessionAttentionState = sessAttentionState
				fr.originSessionExists = true
			case errors.Is(qerr, sql.ErrNoRows):
				// best effort: session row may have been pruned; treated as absent in SQL too
				fr.originSessionExists = false
			default:
				s.reportErr(qerr)
			}
		}
	}
	fr.HasUnresolvedFailed = flowRunHasBlockingUnresolvedFailure(
		fr.Status, fr.OriginSessionID, fr.originSessionExists, fr.OriginSessionAttentionState, fr.Nodes,
	)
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

type flowNodeReqSpec struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind"`
	ProjectID      string            `json:"project_id"`
	RepoPath       string            `json:"repo_path"`
	LockClass      string            `json:"lock_class"`
	Backend        string            `json:"backend"`
	Title          string            `json:"title"`
	PromptSpec     string            `json:"prompt_spec"`
	Argv           []string          `json:"argv"`
	Env            map[string]string `json:"env"`
	ResourceLock   string            `json:"resource_lock"`
	DependsOn      []string          `json:"depends_on"`
	Engine         string            `json:"engine"`
	Model          string            `json:"model"`
	Effort         string            `json:"effort"`
	FallbackEngine string            `json:"fallback_engine"`
	FallbackModel  string            `json:"fallback_model"`
	FallbackEffort string            `json:"fallback_effort"`
}

type flowEdgeReqSpec struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *Server) resolvesToReadOnlyProfile(engineID, modelID string) (string, bool) {
	if engineID == "" && modelID == "" {
		return "", false
	}
	resolvedModel := modelID
	if resolvedModel == "" && engineID != "" {
		if eff, _, _, _, ok := s.EffectiveFeatureBinding(config.FeatureSlotFlowAgent); ok && eff.Engine == engineID {
			resolvedModel = eff.Model
		} else if rb, ok := s.findRoleBinding(string(config.RoleImplementer)); ok && rb.Engine == engineID {
			resolvedModel = rb.Model
		}
	}
	pickRO := func(cur, cand string) string {
		if cur == "" || (cand != "" && cand < cur) {
			return cand
		}
		return cur
	}
	if resolvedModel == "" {
		effBundle := s.effectiveBundle()
		matchedAny := false
		var roProfile string
		for _, entry := range effBundle.ResolvedModelCatalog() {
			if entry.Engine != engineID {
				continue
			}
			matchedAny = true
			prof := s.EffectiveProfile(entry.BehaviorProfile, entry.Engine, entry.Model)
			if prof.EditStrategy.Mode != "read_only" {
				return "", false
			}
			name := prof.ProfileID
			if name == "" {
				name = entry.BehaviorProfile
			}
			roProfile = pickRO(roProfile, name)
		}
		if matchedAny {
			return roProfile, roProfile != ""
		}
		for _, rb := range s.bundle.Routing.Roles {
			if rb.Engine != engineID {
				continue
			}
			matchedAny = true
			prof := s.EffectiveProfile(rb.BehaviorProfile, rb.Engine, rb.Model)
			if prof.EditStrategy.Mode != "read_only" {
				return "", false
			}
			name := prof.ProfileID
			if name == "" {
				name = rb.BehaviorProfile
			}
			roProfile = pickRO(roProfile, name)
		}
		for _, rb := range s.bundle.Routing.OptionalProfiles {
			if rb.Engine != engineID {
				continue
			}
			matchedAny = true
			prof := s.EffectiveProfile(rb.BehaviorProfile, rb.Engine, rb.Model)
			if prof.EditStrategy.Mode != "read_only" {
				return "", false
			}
			name := prof.ProfileID
			if name == "" {
				name = rb.BehaviorProfile
			}
			roProfile = pickRO(roProfile, name)
		}
		if matchedAny {
			return roProfile, roProfile != ""
		}
		return "", false
	}

	effProf := s.EffectiveProfile("", engineID, resolvedModel)
	if effProf.EditStrategy.Mode == "read_only" {
		return effProf.ProfileID, true
	}
	if effProf.ProfileID != "" || effProf.EditStrategy.Mode != "" {
		return "", false
	}
	var roProfile string
	for _, rb := range s.bundle.Routing.Roles {
		if rb.Model != resolvedModel || (engineID != "" && rb.Engine != engineID) {
			continue
		}
		if prof, ok := s.EffectiveProfileByID(rb.BehaviorProfile); ok {
			if prof.EditStrategy.Mode != "read_only" {
				return "", false
			}
			name := prof.ProfileID
			if name == "" {
				name = rb.BehaviorProfile
			}
			roProfile = pickRO(roProfile, name)
		}
	}
	for _, rb := range s.bundle.Routing.OptionalProfiles {
		if rb.Model != resolvedModel || (engineID != "" && rb.Engine != engineID) {
			continue
		}
		if prof, ok := s.EffectiveProfileByID(rb.BehaviorProfile); ok {
			if prof.EditStrategy.Mode != "read_only" {
				return "", false
			}
			name := prof.ProfileID
			if name == "" {
				name = rb.BehaviorProfile
			}
			roProfile = pickRO(roProfile, name)
		}
	}
	return roProfile, roProfile != ""
}

func (s *Server) buildValidatedFlowNodeSpecs(w http.ResponseWriter, reqNodes []flowNodeReqSpec, defaultProjectID *string, projMap map[string]projectView) ([]flow.NodeSpec, bool) {
	nodes := make([]flow.NodeSpec, len(reqNodes))
	for i, n := range reqNodes {
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" && defaultProjectID != nil && strings.TrimSpace(*defaultProjectID) != "" {
			pid = strings.TrimSpace(*defaultProjectID)
		}
		var projRoot string
		if pid != "" {
			rootPath, ok := s.lookupProjectRootPath(pid, projMap)
			if !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("node %q references unknown project_id %q", n.ID, pid))
				return nil, false
			}
			projRoot = rootPath
		}
		repoPath := strings.TrimSpace(n.RepoPath)
		if repoPath == "" && projRoot != "" {
			repoPath = projRoot
		}
		if repoPath != "" && !s.isAllowedRepoPathWithProjects(repoPath, projMap) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_repo_path", fmt.Sprintf("node %q repo_path must match a configured project or managed worktree", n.ID))
			return nil, false
		}

		engineID := strings.TrimSpace(n.Engine)
		modelID := strings.TrimSpace(n.Model)
		effort := strings.TrimSpace(n.Effort)
		fallbackEngineID := strings.TrimSpace(n.FallbackEngine)
		fallbackModelID := strings.TrimSpace(n.FallbackModel)
		fallbackEffort := strings.TrimSpace(n.FallbackEffort)

		if effort != "" && !config.IsValidEffortLevel(effort) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q invalid effort %q", n.ID, effort))
			return nil, false
		}
		if fallbackEffort != "" && !config.IsValidEffortLevel(fallbackEffort) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q invalid fallback_effort %q", n.ID, fallbackEffort))
			return nil, false
		}
		if len(s.bundle.Engines.Engines) > 0 {
			if engineID != "" {
				if _, exists := s.bundle.Engines.Engines[engineID]; !exists {
					writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q references unknown engine %q", n.ID, engineID))
					return nil, false
				}
			}
			if fallbackEngineID != "" {
				if _, exists := s.bundle.Engines.Engines[fallbackEngineID]; !exists {
					writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q references unknown fallback_engine %q", n.ID, fallbackEngineID))
					return nil, false
				}
			}
		}
		if modelID != "" {
			if disallowed, derr := s.isModelDisallowed(modelID); derr != nil {
				writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
				return nil, false
			} else if disallowed {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q model %q is disallowed by routing policy", n.ID, modelID))
				return nil, false
			}
		}
		if fallbackModelID != "" {
			if disallowed, derr := s.isModelDisallowed(fallbackModelID); derr != nil {
				writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
				return nil, false
			} else if disallowed {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q fallback_model %q is disallowed by routing policy", n.ID, fallbackModelID))
				return nil, false
			}
		}
		kind := strings.TrimSpace(n.Kind)
		if kind == "" || kind == flow.NodeKindAgent {
			if roProf, isRO := s.resolvesToReadOnlyProfile(engineID, modelID); isRO {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q model/engine resolves to read_only behavior_profile %q", n.ID, roProf))
				return nil, false
			}
			if roProf, isRO := s.resolvesToReadOnlyProfile(fallbackEngineID, fallbackModelID); isRO {
				writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("node %q fallback model/engine resolves to read_only behavior_profile %q", n.ID, roProf))
				return nil, false
			}
		}

		nodes[i] = flow.NodeSpec{
			ID:               n.ID,
			Kind:             n.Kind,
			ProjectID:        pid,
			RepoPath:         repoPath,
			LockClass:        n.LockClass,
			Backend:          n.Backend,
			Title:            n.Title,
			PromptSpec:       n.PromptSpec,
			Argv:             n.Argv,
			Env:              n.Env,
			ResourceLock:     n.ResourceLock,
			DependsOn:        n.DependsOn,
			EngineID:         engineID,
			ModelID:          modelID,
			Effort:           effort,
			FallbackEngineID: fallbackEngineID,
			FallbackModelID:  fallbackModelID,
			FallbackEffort:   fallbackEffort,
		}
	}
	return nodes, true
}

func (s *Server) handleCreateFlow(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct {
		ID                string            `json:"id"`
		PrimaryProjectID  *string           `json:"primary_project_id"`
		LinkedProjectIDs  []string          `json:"linked_project_ids"`
		OriginSessionID   *string           `json:"origin_session_id"`
		Title             string            `json:"title"`
		MaxPeerRoundTrips int               `json:"max_peer_round_trips"`
		Start             bool              `json:"start"`
		Nodes             []flowNodeReqSpec `json:"nodes"`
		Edges             []flowEdgeReqSpec `json:"edges"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.MaxPeerRoundTrips < 0 || req.MaxPeerRoundTrips > db.MaxPeerMailboxRoundTrips {
		writeJSONError(w, http.StatusBadRequest, "bad_request",
			fmt.Sprintf("max_peer_round_trips must be between 0 and %d, got %d", db.MaxPeerMailboxRoundTrips, req.MaxPeerRoundTrips))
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

	nodes, ok := s.buildValidatedFlowNodeSpecs(w, req.Nodes, req.PrimaryProjectID, projMap)
	if !ok {
		return
	}
	edges := make([]flow.EdgeSpec, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = flow.EdgeSpec{From: e.From, To: e.To}
	}
	rv, err := s.flow.CreateRun(r.Context(), flow.RunSpec{
		ID:                req.ID,
		PrimaryProjectID:  req.PrimaryProjectID,
		LinkedProjectIDs:  req.LinkedProjectIDs,
		OriginSessionID:   req.OriginSessionID,
		Title:             req.Title,
		MaxPeerRoundTrips: req.MaxPeerRoundTrips,
		Nodes:             nodes,
		Edges:             edges,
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
	out := toFlowRunJSON(rv)
	s.enrichFlowRunOriginTitle(r.Context(), &out)
	s.writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleAddFlowNodes(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct {
		Nodes []flowNodeReqSpec `json:"nodes"`
		Edges []flowEdgeReqSpec `json:"edges"`
		Start *bool             `json:"start"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	start := true
	if req.Start != nil {
		start = *req.Start
	}
	if start && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new flow node start")
		return
	}
	ctx := r.Context()
	runID := r.PathValue("run_id")
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	existingRun, err := s.flow.GetRun(ctx, runID)
	if err != nil {
		if errors.Is(err, flow.ErrFlowRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
		return
	}
	nodes, ok := s.buildValidatedFlowNodeSpecs(w, req.Nodes, existingRun.PrimaryProjectID, projMap)
	if !ok {
		return
	}
	edges := make([]flow.EdgeSpec, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = flow.EdgeSpec{From: e.From, To: e.To}
	}
	rv, injectedLive, err := s.flow.AddNodes(ctx, runID, nodes, edges)
	if err != nil {
		switch {
		case errors.Is(err, flow.ErrFlowRunNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		case errors.Is(err, flow.ErrInvalidNodeState):
			writeJSONError(w, http.StatusConflict, "invalid_node_state", err.Error())
		case errors.Is(err, flow.ErrFlowCycleDetected):
			writeJSONError(w, http.StatusUnprocessableEntity, "cycle_detected", err.Error())
		case errors.Is(err, flow.ErrInvalidNodeSpec):
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_node_spec", err.Error())
		case strings.Contains(err.Error(), "UNIQUE constraint failed"):
			writeJSONError(w, http.StatusConflict, "already_exists", err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
		}
		return
	}
	if start && !injectedLive {
		s.launchResumeFlowAsync(runID)
	}
	out := toFlowRunJSON(rv)
	s.enrichFlowRunOriginTitle(r.Context(), &out)
	s.writeJSON(w, http.StatusCreated, out)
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
	out := toFlowRunJSON(rv)
	s.enrichFlowRunOriginTitle(r.Context(), &out)
	s.writeJSON(w, http.StatusOK, out)
}

type flowNodeNeighborView struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Kind            string `json:"kind"`
	Status          string `json:"status"`
	ResolutionState string `json:"resolution_state"`
	WaveIndex       int    `json:"wave_index"`
}

type flowNodeWorkerSessionView struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	EngineID        string `json:"engine_id"`
	ModelID         string `json:"model_id"`
	Effort          string `json:"effort"`
	AttentionState  string `json:"attention_state"`
	TurnCount       int    `json:"turn_count"`
	ContextUsagePct int    `json:"context_usage_pct"`
	WorktreePath    string `json:"worktree_path"`
	UpdatedAt       int64  `json:"updated_at"`
}

type flowNodeEventView struct {
	Seq         int64  `json:"seq"`
	SessionID   string `json:"session_id"`
	TurnSeq     int    `json:"turn_seq"`
	Kind        string `json:"kind"`
	SummaryText string `json:"summary_text"`
	CreatedAt   int64  `json:"created_at"`
}

type flowNodeDetailResponse struct {
	Node            flowNodeJSON               `json:"node"`
	Run             flowSummaryView            `json:"run"`
	UpstreamNodes   []flowNodeNeighborView     `json:"upstream_nodes"`
	DownstreamNodes []flowNodeNeighborView     `json:"downstream_nodes"`
	WorkerSession   *flowNodeWorkerSessionView `json:"worker_session,omitempty"`
	RecentEvents    []flowNodeEventView        `json:"recent_events"`
	ChangedFiles    []string                   `json:"changed_files"`
	GitBranch       string                     `json:"git_branch,omitempty"`
}

func (s *Server) queryFlowNodeWorkerSession(ctx context.Context, candidates []string) (*flowNodeWorkerSessionView, string, error) {
	if len(candidates) == 0 {
		return nil, "", nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidates)), ",")
	args := make([]any, len(candidates))
	for i, c := range candidates {
		args[i] = c
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, title, engine_id, model_id, effort, attention_state, turn_count, context_usage_pct, worktree_path, COALESCE(git_branch, ''), updated_at
		FROM sessions
		WHERE id IN (`+placeholders+`);`,
		args...,
	)
	if err != nil {
		return nil, "", fmt.Errorf("server: query flow node worker session: %w", err)
	}
	type matchedSession struct {
		view      flowNodeWorkerSessionView
		gitBranch string
	}
	byID := make(map[string]matchedSession, len(candidates))
	for rows.Next() {
		var ms matchedSession
		if serr := rows.Scan(
			&ms.view.ID, &ms.view.Title, &ms.view.EngineID, &ms.view.ModelID, &ms.view.Effort,
			&ms.view.AttentionState, &ms.view.TurnCount, &ms.view.ContextUsagePct,
			&ms.view.WorktreePath, &ms.gitBranch, &ms.view.UpdatedAt,
		); serr != nil {
			cerr := rows.Close()
			return nil, "", errors.Join(serr, cerr)
		}
		byID[ms.view.ID] = ms
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, "", errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, "", cerr
	}
	for _, cid := range candidates {
		if ms, ok := byID[cid]; ok {
			v := ms.view
			return &v, ms.gitBranch, nil
		}
	}
	return nil, "", nil
}

func (s *Server) queryFlowNodeRecentEvents(ctx context.Context, candidates []string) ([]flowNodeEventView, error) {
	out := []flowNodeEventView{}
	if len(candidates) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidates)), ",")
	args := make([]any, len(candidates))
	for i, c := range candidates {
		args[i] = c
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, kind, summary_text, created_at
		FROM events
		WHERE session_id IN (`+placeholders+`)
		ORDER BY seq DESC
		LIMIT 15;`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("server: query flow node recent events: %w", err)
	}
	for rows.Next() {
		var ev flowNodeEventView
		if serr := rows.Scan(&ev.Seq, &ev.SessionID, &ev.TurnSeq, &ev.Kind, &ev.SummaryText, &ev.CreatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		ev.SummaryText = procutil.ScrubSecrets(ev.SummaryText)
		out = append(out, ev)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	slices.Reverse(out)
	return out, nil
}

func (s *Server) queryFlowNodeChangedFiles(ctx context.Context, candidates []string) ([]string, error) {
	out := []string{}
	if len(candidates) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidates)), ",")
	args := make([]any, len(candidates))
	for i, c := range candidates {
		args[i] = c
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT changed_files_text
		FROM checkpoints
		WHERE session_id IN (`+placeholders+`)
		ORDER BY turn_seq ASC, session_id ASC;`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("server: query flow node changed files: %w", err)
	}
	seen := make(map[string]bool)
	for rows.Next() {
		var raw string
		if serr := rows.Scan(&raw); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == '\n' || r == '\r' || r == ','
		}) {
			f := strings.TrimSpace(part)
			if f == "" || seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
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

func (s *Server) handleGetFlowNodeDetail(w http.ResponseWriter, r *http.Request) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	ctx := r.Context()
	runID := r.PathValue("run_id")
	nodeID := r.PathValue("node_id")
	rv, err := s.flow.GetRun(ctx, runID)
	if err != nil {
		if errors.Is(err, flow.ErrFlowRunNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "flow_error", err.Error())
		return
	}

	var targetNode flow.NodeView
	found := false
	nodeByID := make(map[string]flow.NodeView, len(rv.Nodes))
	for _, n := range rv.Nodes {
		nodeByID[n.ID] = n
		if n.ID == nodeID && n.RunID == runID {
			targetNode = n
			found = true
		}
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "not_found", fmt.Sprintf("flow node %q not found in run %q", nodeID, runID))
		return
	}

	upstreamNodes := []flowNodeNeighborView{}
	downstreamNodes := []flowNodeNeighborView{}
	seenUp := make(map[string]bool)
	seenDown := make(map[string]bool)
	for _, edge := range rv.Edges {
		if edge.To == nodeID && !seenUp[edge.From] {
			if src, ok := nodeByID[edge.From]; ok {
				seenUp[edge.From] = true
				upstreamNodes = append(upstreamNodes, flowNodeNeighborView{
					ID:              src.ID,
					Title:           src.Title,
					Kind:            src.Kind,
					Status:          src.Status,
					ResolutionState: src.ResolutionState,
					WaveIndex:       src.WaveIndex,
				})
			}
		}
		if edge.From == nodeID && !seenDown[edge.To] {
			if dst, ok := nodeByID[edge.To]; ok {
				seenDown[edge.To] = true
				downstreamNodes = append(downstreamNodes, flowNodeNeighborView{
					ID:              dst.ID,
					Title:           dst.Title,
					Kind:            dst.Kind,
					Status:          dst.Status,
					ResolutionState: dst.ResolutionState,
					WaveIndex:       dst.WaveIndex,
				})
			}
		}
	}

	candidates := make([]string, 0, 3)
	seenCand := make(map[string]bool, 3)
	addCandidate := func(sid string) {
		sid = strings.TrimSpace(sid)
		if sid == "" || seenCand[sid] {
			return
		}
		seenCand[sid] = true
		candidates = append(candidates, sid)
	}
	if targetNode.WorkerSessionID != nil {
		addCandidate(*targetNode.WorkerSessionID)
	}
	addCandidate("flow:" + runID + ":" + nodeID)
	addCandidate("flow:" + runID + ":" + nodeID + "-repair")

	workerSession, workerGitBranch, err := s.queryFlowNodeWorkerSession(ctx, candidates)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	recentEvents, err := s.queryFlowNodeRecentEvents(ctx, candidates)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	changedFiles, err := s.queryFlowNodeChangedFiles(ctx, candidates)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	gitBranch := strings.TrimSpace(targetNode.GitBranch)
	if gitBranch == "" {
		gitBranch = strings.TrimSpace(workerGitBranch)
	}

	s.writeJSON(w, http.StatusOK, flowNodeDetailResponse{
		Node: toFlowNodeJSON(targetNode),
		Run: flowSummaryView{
			ID:               rv.ID,
			PrimaryProjectID: rv.PrimaryProjectID,
			OriginSessionID:  rv.OriginSessionID,
			Title:            rv.Title,
			CurrentWave:      rv.CurrentWave,
			TotalWaves:       rv.TotalWaves,
			Status:           rv.Status,
			CreatedAt:        rv.CreatedAt,
			FinishedAt:       rv.FinishedAt,
		},
		UpstreamNodes:   upstreamNodes,
		DownstreamNodes: downstreamNodes,
		WorkerSession:   workerSession,
		RecentEvents:    recentEvents,
		ChangedFiles:    changedFiles,
		GitBranch:       gitBranch,
	})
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
	out := toFlowRunJSON(rv)
	s.enrichFlowRunOriginTitle(ctx, &out)
	s.writeJSON(w, http.StatusOK, out)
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
		branch := strings.TrimSpace(nv.GitBranch)
		if branch == "" {
			branch = "ace/flow-" + runID + "-" + nv.ID
		}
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

const (
	flowNodeActionSteer  = "steer"
	flowNodeActionAck    = "ack"
	flowNodeActionRetry  = "retry"
	flowNodeActionSkip   = "skip"
	flowNodeActionCancel = "cancel"
)

// flowNodeActionError carries an explicit HTTP status, envelope code, and message for node
// action validation and lifecycle refusals, so ExecuteNodeAction can stay transport-agnostic
// while handlers keep their exact status codes and error envelopes.
type flowNodeActionError struct {
	status int
	code   string
	msg    string
}

func (e *flowNodeActionError) Error() string { return e.msg }

func newNodeActionError(status int, code, msg string) *flowNodeActionError {
	return &flowNodeActionError{status: status, code: code, msg: msg}
}

// ExecuteNodeAction is the single dispatch point for every flow node action (steer, ack,
// retry, skip, cancel). It owns the shared input validation, the strict allowed action set,
// and secret scrubbing of steer text so the unified /action route and the per-action
// sub-routes share one implementation with zero duplicated checks.
func (s *Server) ExecuteNodeAction(ctx context.Context, runID, nodeID, action, text string) (map[string]any, error) {
	return s.executeNodeAction(ctx, runID, nodeID, action, text, "")
}

// executeNodeAction carries the optional skip reason alongside the shared node action inputs.
func (s *Server) executeNodeAction(ctx context.Context, runID, nodeID, action, text, reason string) (map[string]any, error) {
	if s.flow == nil {
		return nil, newNodeActionError(http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
	}
	runID = strings.TrimSpace(runID)
	nodeID = strings.TrimSpace(nodeID)
	action = strings.TrimSpace(action)
	if runID == "" {
		return nil, newNodeActionError(http.StatusBadRequest, "bad_request", "run_id is required")
	}
	if nodeID == "" {
		return nil, newNodeActionError(http.StatusBadRequest, "bad_request", "node_id is required")
	}
	switch action {
	case flowNodeActionSteer, flowNodeActionAck, flowNodeActionRetry, flowNodeActionSkip, flowNodeActionCancel:
	default:
		return nil, newNodeActionError(http.StatusBadRequest, "bad_request",
			"action must be one of steer, ack, retry, skip, or cancel")
	}
	// Steer text and skip reason are free-form user input persisted into the ACP steer queue
	// and node error_summary, so scrub credentials once here before any engine call.
	text = strings.TrimSpace(procutil.ScrubSecrets(text))
	reason = strings.TrimSpace(procutil.ScrubSecrets(reason))
	if action == flowNodeActionSteer && text == "" {
		return nil, newNodeActionError(http.StatusBadRequest, "bad_request", "text is required for steer action")
	}

	switch action {
	case flowNodeActionSteer:
		dr, err := s.flow.SteerNode(ctx, runID, nodeID, text)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"action":   flowNodeActionSteer,
			"delivery": dr.Mode,
			"queue_id": dr.QueueID,
		}, nil
	case flowNodeActionAck:
		if err := s.flow.AckNode(ctx, runID, nodeID); err != nil {
			return nil, err
		}
		return map[string]any{
			"acked":            true,
			"run_id":           runID,
			"node_id":          nodeID,
			"resolution_state": flow.ResolutionAcked,
		}, nil
	case flowNodeActionRetry:
		return s.executeFlowNodeRetry(ctx, runID, nodeID)
	case flowNodeActionSkip:
		if err := s.flow.SkipNodeWithReason(ctx, runID, nodeID, flow.SkipActorUI, reason); err != nil {
			return nil, err
		}
		s.launchResumeFlowAsync(runID)
		return map[string]any{
			"action":  flowNodeActionSkip,
			"skipped": true,
			"node_id": nodeID,
		}, nil
	default: // flowNodeActionCancel
		if err := s.flow.StopNode(ctx, runID, nodeID); err != nil {
			return nil, err
		}
		return map[string]any{
			"action":   flowNodeActionCancel,
			"canceled": true,
			"node_id":  nodeID,
		}, nil
	}
}

// executeFlowNodeRetry runs RetryNode on the background context so a client disconnect cannot
// abandon a half-applied retry, while still letting the caller bail out on ctx cancellation.
func (s *Server) executeFlowNodeRetry(ctx context.Context, runID, nodeID string) (map[string]any, error) {
	if s.IsDraining() {
		return nil, newNodeActionError(http.StatusServiceUnavailable, "draining", "server is draining; refusing flow node retry")
	}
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
			return nil, res.err
		}
		return map[string]any{
			"action": flowNodeActionRetry,
			"node":   toFlowNodeJSON(res.nv),
		}, nil
	case <-ctx.Done():
		return nil, context.Canceled
	}
}

// handleFlowNodeAction serves POST /api/v1/flows/{run_id}/nodes/{node_id}/action and requires
// an explicit "action" in the JSON body.
func (s *Server) handleFlowNodeAction(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, "", false)
}

// handleSteerFlowNode keeps the legacy /steer entrypoint semantics: an omitted body action
// defaults to "steer", and an explicit body action may still select retry, skip, or cancel.
func (s *Server) handleSteerFlowNode(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, flowNodeActionSteer, false)
}

// handleAckFlowNode keeps the legacy bodyless /ack call working (empty body allowed, while a
// non-object body such as literal null is still rejected with 400).
func (s *Server) handleAckFlowNode(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, flowNodeActionAck, true)
}

func (s *Server) handleRetryFlowNode(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, flowNodeActionRetry, true)
}

func (s *Server) handleSkipFlowNode(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, flowNodeActionSkip, true)
}

func (s *Server) handleCancelFlowNode(w http.ResponseWriter, r *http.Request) {
	s.dispatchFlowNodeAction(w, r, flowNodeActionCancel, true)
}

// dispatchFlowNodeAction decodes the shared {action, text} body exactly once and hands the
// request to ExecuteNodeAction. defaultAction applies when the body omits "action"; allowEmpty
// keeps bodyless sub-route calls working while still rejecting non-object bodies with 400.
func (s *Server) dispatchFlowNodeAction(w http.ResponseWriter, r *http.Request, defaultAction string, allowEmpty bool) {
	if s.flow == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "flow engine not configured")
		return
	}
	var req struct {
		Action string `json:"action"`
		Text   string `json:"text"`
		Reason string `json:"reason"`
	}
	if !decodeStrictJSON(w, r, &req, allowEmpty) {
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = defaultAction
	}
	body, err := s.executeNodeAction(r.Context(), r.PathValue("run_id"), r.PathValue("node_id"), action, req.Text, req.Reason)
	if err != nil {
		// A cancelled request context means the client is already gone; write nothing.
		if errors.Is(err, context.Canceled) {
			return
		}
		s.writeFlowNodeActionErr(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, body)
}

// writeFlowNodeActionErr renders node action failures, preferring the explicit status/code of
// flowNodeActionError and falling back to the shared flow engine error mapping.
func (s *Server) writeFlowNodeActionErr(w http.ResponseWriter, err error) {
	var ae *flowNodeActionError
	if errors.As(err, &ae) {
		writeJSONError(w, ae.status, ae.code, procutil.ScrubSecrets(ae.msg))
		return
	}
	s.writeFlowNodeErr(w, err)
}

func (s *Server) writeFlowNodeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "flow_error"
	switch {
	case errors.Is(err, flow.ErrFlowRunNotFound), errors.Is(err, flow.ErrFlowNodeNotFound):
		status = http.StatusNotFound
		code = "not_found"
	case errors.Is(err, flow.ErrNodeNotSteerable), errors.Is(err, flow.ErrInvalidNodeState):
		status = http.StatusConflict
		code = "invalid_node_state"
	case errors.Is(err, flow.ErrFlowRunAlreadyRunning):
		status = http.StatusConflict
		code = "flow_already_running"
	}
	msg := procutil.ScrubSecrets(err.Error())
	writeJSONError(w, status, code, msg)
}
