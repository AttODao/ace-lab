package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/oklog/ulid/v2"
)

type notifyEventAlias = notify.Event

func normalizeUploadMIME(ct string) string {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return "application/octet-stream"
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt == "" {
		return ""
	}
	return strings.ToLower(mt)
}

func isSafeInlineBlobMIME(mimeType string) bool {
	switch mimeType {
	case "image/png", "image/jpeg", "image/webp", "text/plain", "application/json", "application/pdf":
		return true
	default:
		return false
	}
}

func containsActiveMarkup(head []byte) bool {
	lower := strings.ToLower(string(head))
	return strings.Contains(lower, "<svg") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<script") ||
		strings.Contains(lower, "<!doctype html")
}

func matchesClaimedMagic(claimedMIME string, data []byte) bool {
	switch claimedMIME {
	case "image/png":
		return len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case "image/webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	case "application/pdf":
		return len(data) >= 5 && string(data[:5]) == "%PDF-"
	default:
		return true
	}
}

func effectiveBlobMIMEAndDisposition(sha, storedMIME string, data []byte) (servedMIME, disposition string) {
	normMIME := normalizeUploadMIME(storedMIME)
	if normMIME == "" {
		normMIME = "application/octet-stream"
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	detected := normalizeUploadMIME(http.DetectContentType(head))
	active := containsActiveMarkup(head)
	forceAttachment := !isSafeInlineBlobMIME(normMIME)

	switch normMIME {
	case "image/png", "image/jpeg", "image/webp", "application/pdf":
		if !matchesClaimedMagic(normMIME, data) || active {
			normMIME = "application/octet-stream"
			forceAttachment = true
		}
	case "image/svg+xml":
		forceAttachment = true
	default:
		if active {
			if strings.Contains(strings.ToLower(string(head)), "<svg") {
				normMIME = "image/svg+xml"
			} else if normMIME == "text/plain" || normMIME == "application/json" || detected == "text/html" {
				normMIME = "application/octet-stream"
			}
			forceAttachment = true
		} else if detected == "text/html" {
			normMIME = "application/octet-stream"
			forceAttachment = true
		}
	}

	if forceAttachment {
		ext := blobs.ExtensionForMIME(normMIME, blobs.CompressionNone)
		disposition = fmt.Sprintf(`attachment; filename="%s%s"`, sha, ext)
	}
	return normMIME, disposition
}

func (s *Server) handleUploadBlob(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}
	mimeType := normalizeUploadMIME(r.Header.Get("Content-Type"))
	if mimeType == "" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "invalid Content-Type header")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxBlobBodyBytes)
	rec, err := s.blobs.Put(r.Context(), r.Body, mimeType)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "blob exceeds 16 MiB limit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "blob_error", err.Error())
		return
	}
	if err := s.store.RecordAttachment(r.Context(), rec, s.clock.Now().Unix()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"sha256":           rec.SHA256,
		"mime_type":        rec.MIMEType,
		"byte_size":        rec.ByteSize,
		"compression":      rec.Compression,
		"storage_rel_path": rec.StorageRelPath,
	})
}

func (s *Server) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}
	sha := r.PathValue("sha256")
	if !blobs.IsBareSHA256Hex(sha) {
		writeJSONError(w, http.StatusBadRequest, "invalid_sha256", "blob identifier must match ^[0-9a-f]{64}$")
		return
	}
	var mimeType, compression, relPath string
	var byteSize int64
	err := s.store.Reader().QueryRowContext(r.Context(),
		`SELECT mime_type, byte_size, compression, storage_rel_path FROM attachments WHERE sha256 = ?;`,
		sha,
	).Scan(&mimeType, &byteSize, &compression, &relPath)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "blob not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	data, gerr := s.blobs.Get(relPath, compression)
	if gerr != nil {
		if errors.Is(gerr, blobs.ErrBlobNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "blob file missing")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "blob_error", gerr.Error())
		return
	}

	normMIME, disposition := effectiveBlobMIMEAndDisposition(sha, mimeType, data)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Type", normMIME)
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.WriteHeader(http.StatusOK)
	if _, werr := w.Write(data); werr != nil {
		s.reportErr(werr)
	}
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
		// Also verify symlink resolution stays strictly inside worktreesRoot when path exists.
		check := cand
		for {
			if evalCheck, err := filepath.EvalSymlinks(check); err == nil {
				evalWT := wtRoot
				if er, err2 := filepath.EvalSymlinks(wtRoot); err2 == nil {
					evalWT = er
				}
				return strings.HasPrefix(evalCheck, evalWT+string(filepath.Separator)) || evalCheck == evalWT
			}
			parent := filepath.Dir(check)
			if parent == check {
				break
			}
			check = parent
		}
		return true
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
		if pid != "" {
			if _, ok := s.projectConfigByID(pid); !ok {
				writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("node %q references unknown project_id %q", n.ID, pid))
				return
			}
		}
		repoPath := strings.TrimSpace(n.RepoPath)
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
			// Completed runs cannot be canceled, but deleting them is allowed.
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
	audits := make(map[string]acp.EngineAuditReport)
	for role, binding := range s.bundle.Routing.Roles {
		if eng, ok := s.bundle.Engines.Engines[binding.Engine]; ok {
			if prof, pok := s.bundle.Profiles[binding.BehaviorProfile]; pok {
				audits[string(role)] = acp.AuditEnginePassthrough(eng, prof)
			}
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

	s.writeJSON(w, http.StatusOK, map[string]any{
		"incidents":        incidents,
		"reversible_facts": facts,
		"engine_inspector": map[string]any{
			"engines":  s.bundle.Engines.Engines,
			"routing":  s.bundle.Routing,
			"profiles": s.bundle.Profiles,
			"audits":   audits,
		},
		"knowledge_flags": map[string]any{
			"knowledge_dir":        s.cfg.KnowledgeDir,
			"vendor_skills_dir":    s.cfg.VendorSkillsDir,
			"stale_terms":          stale,
			"grandfathered_skills": gf,
		},
	})
}

func (s *Server) scanReversibleFacts(ctx context.Context) []reversibleFactView {
	out := []reversibleFactView{}
	cutoff := s.clock.Now().Unix() - knowledge.FactUndoMaxAgeSec
	for _, p := range s.cfg.Projects {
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
		var exists int
		if eerr := s.store.Writer().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, prevRoll.String).Scan(&exists); eerr == nil && exists > 0 {
			rollingSID = prevRoll.String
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

func (s *Server) createRollingIncidentSession(ctx context.Context, jobID string, projectID *string, nowUnix int64) (string, error) {
	sid := ulid.Make().String()
	roleID := "implementer"
	engineID := "default"
	modelID := "default"
	profID := "default"
	if b, ok := s.findRoleBinding(roleID); ok {
		engineID = b.Engine
		modelID = b.Model
		profID = b.BehaviorProfile
	}
	var primarySQL sql.NullString
	wt := s.scratchDirForSession(sid)
	if projectID != nil && *projectID != "" {
		primarySQL = sql.NullString{String: *projectID, Valid: true}
		if pc, ok := s.projectConfigByID(*projectID); ok && pc.RootPath != "" {
			wt = pc.RootPath
		}
	} else {
		if merr := os.MkdirAll(wt, 0o700); merr != nil {
			return "", fmt.Errorf("server: mkdir incident scratch: %w", merr)
		}
	}
	if _, err := s.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, task_kind, mode, unattended_mode,
			worktree_path, role_id, engine_id, model_id, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, '[]', ?, 'incident', 'ops', 'ask_plan', 0, ?, ?, ?, ?, ?, 'idle', 0, 0, 0, ?);`,
		sid, primarySQL, "Ops: "+jobID, wt, roleID, engineID, modelID, profID, nowUnix,
	); err != nil {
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

func (s *Server) handleForgejoWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, MaxJSONBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "webhook body exceeds 1 MiB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read webhook body")
		return
	}

	if s.cfg.ForgejoWebhookSecretFile != "" {
		secPath := strings.TrimSpace(s.cfg.ForgejoWebhookSecretFile)
		if secPath == "" {
			writeJSONError(w, http.StatusInternalServerError, "config_error", "webhook secret file path must not be blank")
			return
		}
		secret, rerr := os.ReadFile(secPath)
		if rerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "config_error", "failed to read webhook secret file")
			return
		}
		trimmedSecret := bytes.TrimSpace(secret)
		if len(trimmedSecret) == 0 {
			writeJSONError(w, http.StatusInternalServerError, "config_error", "webhook secret file is empty")
			return
		}
		sig := strings.TrimSpace(r.Header.Get("X-Forgejo-Signature"))
		if sig == "" {
			sig = strings.TrimSpace(r.Header.Get("X-Gitea-Signature"))
		}
		if sig == "" {
			sig = strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
		}
		if sig != "" && !strings.HasPrefix(sig, "sha256=") {
			sig = "sha256=" + sig
		}
		if !notify.VerifyHMACSignature(trimmedSecret, body, sig) {
			writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "webhook HMAC-SHA256 verification failed")
			return
		}
	}

	var payload struct {
		Action     string `json:"action"`
		Conclusion string `json:"conclusion"`
		Repository struct {
			FullName string `json:"full_name"`
			Name     string `json:"name"`
		} `json:"repository"`
		WorkflowRun struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Status     string `json:"status"`
			HeadSHA    string `json:"head_sha"`
		} `json:"workflow_run"`
		Workflow string `json:"workflow"`
		Summary  string `json:"summary"`
	}
	if jerr := json.Unmarshal(body, &payload); jerr != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid webhook JSON: "+jerr.Error())
		return
	}
	deliveryID := strings.TrimSpace(r.Header.Get("X-Forgejo-Delivery"))
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(r.Header.Get("X-Gitea-Delivery"))
	}
	if deliveryID != "" {
		now := s.clock.Now()
		s.webhookMu.Lock()
		for k, exp := range s.webhookDeliveries {
			if !now.Before(exp) {
				delete(s.webhookDeliveries, k)
			}
		}
		if exp, seen := s.webhookDeliveries[deliveryID]; seen && now.Before(exp) {
			s.webhookMu.Unlock()
			s.writeJSON(w, http.StatusOK, map[string]any{
				"status":      "deduplicated",
				"delivery_id": deliveryID,
			})
			return
		}
		s.webhookDeliveries[deliveryID] = now.Add(DefaultWebhookDeliveryTTL)
		s.webhookMu.Unlock()
	}
	repo := strings.TrimSpace(payload.Repository.FullName)
	if repo == "" {
		repo = strings.TrimSpace(payload.Repository.Name)
	}
	if repo == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "repository name is required")
		return
	}
	wf := strings.TrimSpace(payload.WorkflowRun.Name)
	if wf == "" {
		wf = strings.TrimSpace(payload.Workflow)
	}
	if wf == "" {
		wf = "ci"
	}
	conclusion := strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Conclusion))
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.Conclusion))
	}
	if conclusion == "" {
		conclusion = strings.ToLower(strings.TrimSpace(payload.WorkflowRun.Status))
	}

	jobID := "forgejo:" + repo + ":" + wf
	if conclusion == "success" || conclusion == "passed" {
		_, _, _, _, resolved, ierr := s.ingestIncident(ctx, jobID, "ok", "CI passed", 0, nil, DefaultIncidentCooldownSec)
		if ierr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", ierr.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status":          "resolved",
			"incident_job_id": jobID,
			"resolved_outbox": resolved,
		})
		return
	}

	summary := strings.TrimSpace(payload.Summary)
	if summary == "" {
		summary = fmt.Sprintf("CI failure in %s workflow %s", repo, wf)
	}
	fp := "ci:" + repo + ":" + wf + ":" + payload.WorkflowRun.HeadSHA
	status, _, dedup, rollingSID, _, ierr := s.ingestIncident(ctx, jobID, fp, summary, 2, nil, DefaultIncidentCooldownSec)
	if ierr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", ierr.Error())
		return
	}
	if dedup {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status":             "deduplicated",
			"incident_job_id":    jobID,
			"rolling_session_id": rollingSID,
		})
		return
	}

	var flowRunID string
	if s.flow != nil {
		backend := "local"
		if strings.TrimSpace(s.cfg.Execution.OffloadBrokerURL) != "" {
			backend = "offload"
		}
		reproNodeID := "repro-" + strings.ToLower(ulid.Make().String())
		rv, ferr := s.flow.CreateRun(ctx, flow.RunSpec{
			OriginSessionID: &rollingSID,
			Title:           "CI Repro: " + repo + " / " + wf,
			Nodes: []flow.NodeSpec{
				{
					ID:         reproNodeID,
					Kind:       flow.NodeKindExec,
					LockClass:  "light",
					Backend:    backend,
					Title:      "Reproduce " + wf,
					PromptSpec: "echo ci-repro-queued",
				},
			},
		})
		if ferr != nil {
			s.reportErr(ferr)
		} else {
			flowRunID = rv.ID
			if !s.fixtureMode {
				runID := rv.ID
				s.bgWG.Add(1)
				go func() {
					defer s.bgWG.Done()
					if _, eerr := s.flow.ExecuteRun(s.bgCtx, runID); eerr != nil && !errors.Is(eerr, context.Canceled) {
						s.reportErr(eerr)
					}
				}()
			}
		}
	}
	s.writeJSON(w, http.StatusAccepted, map[string]any{
		"status":             status,
		"incident_job_id":    jobID,
		"rolling_session_id": rollingSID,
		"flow_run_id":        flowRunID,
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
		allowed := false
		for _, pc := range s.cfg.Projects {
			if pc.RootPath != "" && filepath.Clean(pc.RootPath) == cand {
				allowed = true
				break
			}
		}
		wtRoot := filepath.Clean(s.worktreesRoot())
		if strings.HasPrefix(cand, wtRoot+string(filepath.Separator)) {
			allowed = true
		}
		if !allowed {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "worktree_path must match a configured project or managed worktree")
			return
		}
		wt = cand
	} else if len(s.cfg.Projects) > 0 {
		wt = s.cfg.Projects[0].RootPath
	} else {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "project_id or worktree_path is required")
		return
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
	if _, err := s.loadSessionRow(r.Context(), req.SessionID); err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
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
