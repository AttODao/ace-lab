package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/oklog/ulid/v2"
)

type projectView struct {
	ID                  string   `json:"id"`
	Monogram            string   `json:"monogram"`
	CategoryGlyph       string   `json:"category_glyph"`
	DisplayName         string   `json:"display_name"`
	RootPath            string   `json:"root_path"`
	CapabilityTags      []string `json:"capability_tags"`
	AccentToken         string   `json:"accent_token"`
	PinnedRank          *int     `json:"pinned_rank"`
	SessionCount        int      `json:"session_count"`
	NeedsAttentionCount int      `json:"needs_attention_count"`
}

type generalBucketView struct {
	ID                  *string `json:"id"`
	Monogram            string  `json:"monogram"`
	DisplayName         string  `json:"display_name"`
	AccentToken         string  `json:"accent_token"`
	SessionCount        int     `json:"session_count"`
	NeedsAttentionCount int     `json:"needs_attention_count"`
}

type sessionRow struct {
	ID                      string
	PrimaryProjectID        *string
	LinkedProjectIDs        string
	ParentSessionID         *string
	ActiveFlowRunID         *string
	FlowNodeID              *string
	Title                   string
	Source                  string
	TaskKind                string
	Mode                    string
	UnattendedMode          bool
	WorktreePath            string
	GitBranch               *string
	RoleID                  string
	EngineID                string
	ModelID                 string
	BehaviorProfileID       string
	ACPSessionRef           *string
	FrozenPrefixSHA256      *string
	UserTurnEpoch           int
	PrunedUpToTurn          int
	AttentionState          string
	AttentionSummary        *string
	ExecutionLeaseID        *string
	ConsecutiveGateFailures int
	ReproEvidenceRef        *string
	TurnCount               int
	ContextUsagePct         int
	LastEventSeq            int64
	UpdatedAt               int64
}

type sessionView struct {
	ID                      string   `json:"id"`
	PrimaryProjectID        *string  `json:"primary_project_id"`
	LinkedProjectIDs        []string `json:"linked_project_ids"`
	ParentSessionID         *string  `json:"parent_session_id,omitempty"`
	ActiveFlowRunID         *string  `json:"active_flow_run_id,omitempty"`
	FlowNodeID              *string  `json:"flow_node_id,omitempty"`
	Monogram                string   `json:"monogram"`
	DisplayName             string   `json:"display_name"`
	AccentToken             string   `json:"accent_token"`
	Title                   string   `json:"title"`
	Source                  string   `json:"source"`
	TaskKind                string   `json:"task_kind"`
	Mode                    string   `json:"mode"`
	UnattendedMode          bool     `json:"unattended_mode"`
	WorktreePath            string   `json:"worktree_path"`
	GitBranch               *string  `json:"git_branch"`
	RoleID                  string   `json:"role_id"`
	EngineID                string   `json:"engine_id"`
	ModelID                 string   `json:"model_id"`
	BehaviorProfileID       string   `json:"behavior_profile_id"`
	ACPSessionRef           *string  `json:"acp_session_ref,omitempty"`
	FrozenPrefixSHA256      *string  `json:"frozen_prefix_sha256,omitempty"`
	AttentionState          string   `json:"attention_state"`
	AttentionSummary        *string  `json:"attention_summary,omitempty"`
	ExecutionLeaseID        *string  `json:"execution_lease_id,omitempty"`
	ConsecutiveGateFailures int      `json:"consecutive_gate_failures"`
	ReproEvidenceRef        *string  `json:"repro_evidence_ref,omitempty"`
	TurnCount               int      `json:"turn_count"`
	ContextUsagePct         int      `json:"context_usage_pct"`
	LastEventSeq            int64    `json:"last_event_seq"`
	UpdatedAt               int64    `json:"updated_at"`
	Archived                bool     `json:"archived,omitempty"`
}

type eventView struct {
	Seq               int64  `json:"seq"`
	SessionID         string `json:"session_id"`
	TurnSeq           int    `json:"turn_seq"`
	Layer             int    `json:"layer"`
	Kind              string `json:"kind"`
	SummaryText       string `json:"summary_text"`
	ErrorOrCmdExcerpt string `json:"error_or_cmd_excerpt,omitempty"`
	PayloadJSON       string `json:"payload_json,omitempty"`
	PayloadBlobSHA256 string `json:"payload_blob_sha256,omitempty"`
	CreatedAt         int64  `json:"created_at"`
}

type checkpointView struct {
	SessionID               string   `json:"session_id"`
	TurnSeq                 int      `json:"turn_seq"`
	UserPromptRaw           string   `json:"user_prompt_raw"`
	PreTreeSHA              *string  `json:"pre_tree_sha"`
	PostTreeSHA             *string  `json:"post_tree_sha"`
	AgentCreatedUntracked   []string `json:"agent_created_untracked"`
	SkippedPaths            []string `json:"skipped_paths"`
	ChangedFilesText        string   `json:"changed_files_text"`
	VerificationStatus      string   `json:"verification_status"`
	ReviewVerdictJSON       *string  `json:"review_verdict_json,omitempty"`
	AutonomousDecisionsJSON string   `json:"autonomous_decisions_json"`
	VisualManifestSHA256    *string  `json:"visual_manifest_sha256,omitempty"`
	EvidenceBlobHashes      []string `json:"evidence_blob_hashes"`
	CreatedAt               int64    `json:"created_at"`
}

type promptQueueView struct {
	ID               string   `json:"id"`
	SessionID        string   `json:"session_id"`
	Mode             string   `json:"mode"`
	Content          string   `json:"content"`
	AttachmentHashes []string `json:"attachment_hashes"`
	Position         int      `json:"position"`
	CreatedAt        int64    `json:"created_at"`
}

type handoffCardView struct {
	ID         string                 `json:"id"`
	SessionID  string                 `json:"session_id"`
	Status     string                 `json:"status"`
	Card       mcp.HandoffCardPayload `json:"card"`
	CreatedAt  int64                  `json:"created_at"`
	ResolvedAt *int64                 `json:"resolved_at,omitempty"`
}

func (s *Server) scanSessionRow(scanner interface{ Scan(...any) error }) (sessionRow, error) {
	var r sessionRow
	var primary, parent, activeRun, flowNode, gitBranch, acpRef, frozenSHA, attnSum, leaseID, reproRef sql.NullString
	var unattended int
	err := scanner.Scan(
		&r.ID, &primary, &r.LinkedProjectIDs, &parent, &activeRun, &flowNode,
		&r.Title, &r.Source, &r.TaskKind, &r.Mode, &unattended,
		&r.WorktreePath, &gitBranch, &r.RoleID, &r.EngineID, &r.ModelID, &r.BehaviorProfileID,
		&acpRef, &frozenSHA, &r.UserTurnEpoch, &r.PrunedUpToTurn,
		&r.AttentionState, &attnSum, &leaseID, &r.ConsecutiveGateFailures, &reproRef,
		&r.TurnCount, &r.ContextUsagePct, &r.LastEventSeq, &r.UpdatedAt,
	)
	if err != nil {
		return sessionRow{}, err
	}
	r.PrimaryProjectID = nullStrPtr(primary)
	r.ParentSessionID = nullStrPtr(parent)
	r.ActiveFlowRunID = nullStrPtr(activeRun)
	r.FlowNodeID = nullStrPtr(flowNode)
	r.GitBranch = nullStrPtr(gitBranch)
	r.ACPSessionRef = nullStrPtr(acpRef)
	r.FrozenPrefixSHA256 = nullStrPtr(frozenSHA)
	r.AttentionSummary = nullStrPtr(attnSum)
	r.ExecutionLeaseID = nullStrPtr(leaseID)
	r.ReproEvidenceRef = nullStrPtr(reproRef)
	r.UnattendedMode = unattended != 0
	return r, nil
}

const sessionSelectCols = `
	id, primary_project_id, linked_project_ids, parent_session_id, active_flow_run_id, flow_node_id,
	title, source, task_kind, mode, unattended_mode,
	worktree_path, git_branch, role_id, engine_id, model_id, behavior_profile_id,
	acp_session_ref, frozen_prefix_sha256, user_turn_epoch, pruned_up_to_turn,
	attention_state, attention_summary, execution_lease_id, consecutive_gate_failures, repro_evidence_ref,
	turn_count, context_usage_pct, last_event_seq, updated_at`

func (s *Server) loadSessionRow(ctx context.Context, sessionID string) (sessionRow, error) {
	row := s.store.Reader().QueryRowContext(ctx,
		`SELECT `+sessionSelectCols+` FROM sessions WHERE id = ?;`,
		sessionID,
	)
	r, err := s.scanSessionRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRow{}, fmt.Errorf("%w: %s", db.ErrSessionNotFound, sessionID)
	}
	return r, err
}

func (s *Server) loadProjectMap(ctx context.Context) (map[string]projectView, []projectView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank
		FROM projects
		ORDER BY CASE WHEN pinned_rank IS NULL THEN 1 ELSE 0 END ASC, pinned_rank ASC, id ASC;`)
	if err != nil {
		return nil, nil, fmt.Errorf("server: query projects: %w", err)
	}
	var list []projectView
	byID := make(map[string]projectView)
	for rows.Next() {
		var pv projectView
		var tagsJSON string
		var pinned sql.NullInt64
		if serr := rows.Scan(&pv.ID, &pv.Monogram, &pv.CategoryGlyph, &pv.DisplayName, &pv.RootPath, &tagsJSON, &pv.AccentToken, &pinned); serr != nil {
			cerr := rows.Close()
			return nil, nil, errors.Join(serr, cerr)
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
		byID[pv.ID] = pv
		list = append(list, pv)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, nil, errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, nil, cerr
	}
	return byID, list, nil
}

func toSessionView(r sessionRow, projects map[string]projectView) sessionView {
	var linked []string
	if r.LinkedProjectIDs != "" {
		if err := json.Unmarshal([]byte(r.LinkedProjectIDs), &linked); err != nil {
			linked = []string{}
		}
	}
	if linked == nil {
		linked = []string{}
	}
	monogram := "GN"
	displayName := "General"
	accentToken := "neutral"
	if r.PrimaryProjectID != nil && *r.PrimaryProjectID != "" {
		if pv, ok := projects[*r.PrimaryProjectID]; ok {
			monogram = pv.Monogram
			displayName = pv.DisplayName
			accentToken = pv.AccentToken
		} else {
			monogram = strings.ToUpper(*r.PrimaryProjectID)
			displayName = *r.PrimaryProjectID
		}
	}
	return sessionView{
		ID:                      r.ID,
		PrimaryProjectID:        r.PrimaryProjectID,
		LinkedProjectIDs:        linked,
		ParentSessionID:         r.ParentSessionID,
		ActiveFlowRunID:         r.ActiveFlowRunID,
		FlowNodeID:              r.FlowNodeID,
		Monogram:                monogram,
		DisplayName:             displayName,
		AccentToken:             accentToken,
		Title:                   r.Title,
		Source:                  r.Source,
		TaskKind:                r.TaskKind,
		Mode:                    r.Mode,
		UnattendedMode:          r.UnattendedMode,
		WorktreePath:            r.WorktreePath,
		GitBranch:               r.GitBranch,
		RoleID:                  r.RoleID,
		EngineID:                r.EngineID,
		ModelID:                 r.ModelID,
		BehaviorProfileID:       r.BehaviorProfileID,
		ACPSessionRef:           r.ACPSessionRef,
		FrozenPrefixSHA256:      r.FrozenPrefixSHA256,
		AttentionState:          r.AttentionState,
		AttentionSummary:        r.AttentionSummary,
		ExecutionLeaseID:        r.ExecutionLeaseID,
		ConsecutiveGateFailures: r.ConsecutiveGateFailures,
		ReproEvidenceRef:        r.ReproEvidenceRef,
		TurnCount:               r.TurnCount,
		ContextUsagePct:         r.ContextUsagePct,
		LastEventSeq:            r.LastEventSeq,
		UpdatedAt:               r.UpdatedAt,
		Archived:                r.AttentionState == "archived",
	}
}

func (s *Server) queryAllSessions(ctx context.Context) ([]sessionRow, error) {
	rows, err := s.store.Reader().QueryContext(ctx,
		`SELECT `+sessionSelectCols+` FROM sessions ORDER BY updated_at DESC, id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("server: query sessions: %w", err)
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

func (s *Server) queryEventsAfter(ctx context.Context, afterSeq int64, limit int) ([]eventView, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
		FROM events
		WHERE seq > ?
		ORDER BY seq ASC
		LIMIT ?;`,
		afterSeq, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("server: query events after %d: %w", afterSeq, err)
	}
	var out []eventView
	for rows.Next() {
		var ev eventView
		var payload, blobSHA sql.NullString
		if serr := rows.Scan(&ev.Seq, &ev.SessionID, &ev.TurnSeq, &ev.Layer, &ev.Kind, &ev.SummaryText, &ev.ErrorOrCmdExcerpt, &payload, &blobSHA, &ev.CreatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if payload.Valid {
			ev.PayloadJSON = payload.String
		}
		if blobSHA.Valid {
			ev.PayloadBlobSHA256 = blobSHA.String
		}
		out = append(out, ev)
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

func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	projMap, projList, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	rows, err := s.queryAllSessions(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	general := generalBucketView{
		ID:          nil,
		Monogram:    "GN",
		DisplayName: "General",
		AccentToken: "neutral",
	}
	needsAttn := []sessionView{}
	activeNow := []sessionView{}
	recent := []sessionView{}
	offloadLeases := []map[string]string{}
	runningCount := 0

	projCounts := make(map[string]int)
	projAttn := make(map[string]int)
	for _, r := range rows {
		sv := toSessionView(r, projMap)
		if r.ExecutionLeaseID != nil && *r.ExecutionLeaseID != "" {
			offloadLeases = append(offloadLeases, map[string]string{
				"session_id": r.ID,
				"lease_id":   *r.ExecutionLeaseID,
			})
		}
		isAttn := r.AttentionState == "handoff" || r.AttentionState == "blocked" || r.AttentionState == "errored"
		if r.AttentionState == "running" || r.AttentionState == "waiting_exec" {
			runningCount++
		}
		if r.PrimaryProjectID == nil || *r.PrimaryProjectID == "" {
			general.SessionCount++
			if isAttn {
				general.NeedsAttentionCount++
			}
		} else {
			projCounts[*r.PrimaryProjectID]++
			if isAttn {
				projAttn[*r.PrimaryProjectID]++
			}
		}
		switch r.AttentionState {
		case "handoff", "blocked", "errored":
			needsAttn = append(needsAttn, sv)
		case "running", "waiting_exec":
			activeNow = append(activeNow, sv)
		case "archived":
			// Excluded from active sidebar hydration.
		default:
			recent = append(recent, sv)
		}
	}
	for i := range projList {
		projList[i].SessionCount = projCounts[projList[i].ID]
		projList[i].NeedsAttentionCount = projAttn[projList[i].ID]
	}
	if projList == nil {
		projList = []projectView{}
	}

	eventsDelta, err := s.queryEventsAfter(ctx, afterSeq, 500)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if eventsDelta == nil {
		eventsDelta = []eventView{}
	}
	var latestSeq int64
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events;`).Scan(&latestSeq); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", "failed to query latest seq")
		return
	}

	flows, err := s.listFlowSummaries(ctx, true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var quotaSnap []quota.Status
	if s.quota != nil {
		quotaSnap = s.quota.Snapshot()
	}
	if quotaSnap == nil {
		quotaSnap = []quota.Status{}
	}

	warmWorkers := 0
	if s.acp != nil {
		warmWorkers = s.acp.ActiveWarmWorkers()
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"projects":       projList,
		"general_bucket": general,
		"workers_summary": map[string]int{
			"warm":     warmWorkers,
			"max_warm": s.cfg.MaxWarmWorkers,
			"running":  runningCount,
		},
		"quota":          quotaSnap,
		"offload_leases": offloadLeases,
		"sessions": map[string]any{
			"needs_attention": needsAttn,
			"active_now":      activeNow,
			"recent":          recent,
		},
		"active_flows": flows,
		"events_delta": eventsDelta,
		"latest_seq":   latestSeq,
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectFilter := strings.TrimSpace(r.URL.Query().Get("project"))
	if projectFilter == "" {
		projectFilter = "ALL"
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	includeArchive := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_archive")); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1":
			includeArchive = true
		case "false", "0":
			includeArchive = false
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid include_archive value")
			return
		}
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	allRows, err := s.queryAllSessions(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var matchedIDs map[string]bool
	if query != "" {
		hits, serr := s.store.SearchEvents(ctx, projectFilter, query)
		if serr != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", serr.Error())
			return
		}
		matchedIDs = make(map[string]bool, len(hits))
		for _, h := range hits {
			matchedIDs[h.SessionID] = true
		}
	}

	results := []sessionView{}
	for _, row := range allRows {
		if !includeArchive && row.AttentionState == "archived" {
			continue
		}
		sv := toSessionView(row, projMap)
		if matchedIDs != nil {
			if !matchedIDs[row.ID] {
				continue
			}
		} else if projectFilter != "ALL" {
			if projectFilter == "GENERAL" {
				if row.PrimaryProjectID != nil && *row.PrimaryProjectID != "" {
					continue
				}
			} else if !sessionMatchesMonogram(sv, projectFilter, projMap) {
				continue
			}
		}
		results = append(results, sv)
	}

	if includeArchive && s.store.Archive() != nil {
		archViews, aerr := s.queryArchiveSessions(ctx, projectFilter, query)
		if aerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "archive_error", aerr.Error())
			return
		}
		results = append(results, archViews...)
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].UpdatedAt != results[j].UpdatedAt {
			return results[i].UpdatedAt > results[j].UpdatedAt
		}
		return results[i].ID < results[j].ID
	})
	s.writeJSON(w, http.StatusOK, map[string]any{
		"sessions": results,
	})
}

func sessionMatchesMonogram(sv sessionView, mono string, projMap map[string]projectView) bool {
	if sv.Monogram == mono {
		return true
	}
	for _, lid := range sv.LinkedProjectIDs {
		if pv, ok := projMap[lid]; ok && pv.Monogram == mono {
			return true
		}
	}
	return false
}

func (s *Server) queryArchiveSessions(ctx context.Context, projectFilter, userQuery string) ([]sessionView, error) {
	archPool := s.store.Archive()
	if archPool == nil {
		return nil, nil
	}
	ftsExpr, shortTerms := db.BuildFTS5MatchQuery(projectFilter, userQuery)
	var args []any
	var sqlText string
	if ftsExpr != "" || len(shortTerms) > 0 {
		var where []string
		if ftsExpr != "" {
			where = append(where, "archived_events_fts MATCH ?")
			args = append(args, ftsExpr)
		}
		if projectFilter != "" && projectFilter != "ALL" {
			where = append(where, "instr(' ' || f.project_tokens || ' ', ?) > 0")
			args = append(args, " proj:"+projectFilter+" ")
		}
		for _, st := range shortTerms {
			where = append(where, "instr(lower(COALESCE(a.title, '') || ' ' || COALESCE(f.summary_text, '') || ' ' || COALESCE(f.error_or_cmd_excerpt, '') || ' ' || COALESCE(f.changed_files_text, '')), lower(?)) > 0")
			args = append(args, st)
		}
		sqlText = `
			SELECT DISTINCT a.id, a.source, a.model, a.title, a.project_tokens, a.updated_at
			FROM archived_sessions a
			JOIN archived_events_fts f ON f.session_id = a.id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY a.updated_at DESC
			LIMIT 200;`
	} else {
		sqlText = `
			SELECT id, source, model, title, project_tokens, updated_at
			FROM archived_sessions
			ORDER BY updated_at DESC
			LIMIT 200;`
	}

	rows, err := archPool.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("server: query archive pool: %w", err)
	}
	var out []sessionView
	for rows.Next() {
		var id, source, model, title, projTokens string
		var updatedAt int64
		var nullTitle, nullModel, nullSource sql.NullString
		if serr := rows.Scan(&id, &nullSource, &nullModel, &nullTitle, &projTokens, &updatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if nullSource.Valid {
			source = nullSource.String
		}
		if nullModel.Valid {
			model = nullModel.String
		}
		if nullTitle.Valid {
			title = nullTitle.String
		}
		mono := "GN"
		displayName := "General"
		accent := "neutral"
		for _, tok := range strings.Fields(projTokens) {
			if rest, ok := strings.CutPrefix(tok, "proj:"); ok && rest != "" && rest != "GENERAL" {
				mono = rest
				displayName = rest
				accent = "blue"
				break
			}
		}
		out = append(out, sessionView{
			ID:               id,
			LinkedProjectIDs: []string{},
			Monogram:         mono,
			DisplayName:      displayName,
			AccentToken:      accent,
			Title:            title,
			Source:           source,
			ModelID:          model,
			AttentionState:   "archived",
			UpdatedAt:        updatedAt,
			Archived:         true,
		})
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

func (s *Server) isModelDisallowed(modelID string) (bool, error) {
	for _, pat := range s.bundle.Routing.DisallowModels {
		ok, err := glob.MatchGlobstar(pat, modelID)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PrimaryProjectID *string  `json:"primary_project_id"`
		LinkedProjectIDs []string `json:"linked_project_ids"`
		Title            string   `json:"title"`
		Mode             string   `json:"mode"`
		UnattendedMode   bool     `json:"unattended_mode"`
		TaskKind         string   `json:"task_kind"`
		RoleID           string   `json:"role_id"`
		InitialMessage   *string  `json:"initial_message"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	ctx := r.Context()

	mode := req.Mode
	if mode == "" {
		mode = "act"
	}
	if mode != "act" && mode != "ask_plan" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_mode", "mode must be act or ask_plan")
		return
	}
	taskKind := req.TaskKind
	if taskKind == "" {
		taskKind = "general"
	}
	roleID := req.RoleID
	if roleID == "" {
		roleID = string(config.RoleImplementer)
	}
	binding, ok := s.findRoleBinding(roleID)
	if !ok {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_role", fmt.Sprintf("unknown role %q", roleID))
		return
	}
	if disallowed, derr := s.isModelDisallowed(binding.Model); derr != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_error", derr.Error())
		return
	} else if disallowed {
		writeJSONError(w, http.StatusUnprocessableEntity, "disallowed_model", fmt.Sprintf("model %q is disallowed", binding.Model))
		return
	}

	hasInitMsg := req.InitialMessage != nil && strings.TrimSpace(*req.InitialMessage) != ""
	if hasInitMsg && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new turn dispatch")
		return
	}

	// Validate quota BEFORE creating any DB rows or scratch directories (S9 hygiene).
	if hasInitMsg && s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, binding.Engine, binding.Model); qerr != nil {
			writeJSONError(w, http.StatusTooManyRequests, "quota_exhausted", qerr.Error())
			return
		}
	}

	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var primaryPtr *string
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		if _, exists := projMap[pid]; !exists {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown primary_project_id %q", pid))
			return
		}
		primaryPtr = &pid
	}
	dedupLinked := make([]string, 0, len(req.LinkedProjectIDs))
	seenLinked := make(map[string]bool)
	for _, lid := range req.LinkedProjectIDs {
		lid = strings.TrimSpace(lid)
		if lid == "" || seenLinked[lid] || (primaryPtr != nil && lid == *primaryPtr) {
			continue
		}
		if _, exists := projMap[lid]; !exists {
			writeJSONError(w, http.StatusUnprocessableEntity, "unknown_project", fmt.Sprintf("unknown linked_project_id %q", lid))
			return
		}
		seenLinked[lid] = true
		dedupLinked = append(dedupLinked, lid)
	}
	linkedJSONBytes, err := json.Marshal(dedupLinked)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}

	sessionID := ulid.Make().String()
	title := strings.TrimSpace(req.Title)
	if title == "" {
		if primaryPtr == nil {
			title = "General"
		} else {
			title = projMap[*primaryPtr].DisplayName
		}
	}

	var worktreePath string
	var gitBranch sql.NullString
	committed := false
	if primaryPtr == nil {
		worktreePath = s.scratchDirForSession(sessionID)
		if err := os.MkdirAll(worktreePath, 0o700); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "io_error", "failed to create scratch directory: "+err.Error())
			return
		}
		defer func() {
			if !committed {
				if remErr := os.RemoveAll(worktreePath); remErr != nil {
					s.reportErr(remErr)
				}
			}
		}()
	} else {
		pv := projMap[*primaryPtr]
		worktreePath = pv.RootPath
		gitBranch = sql.NullString{String: "ace/" + sessionID, Valid: true}
	}

	nowUnix := s.clock.Now().Unix()
	unattendedInt := 0
	if req.UnattendedMode {
		unattendedInt = 1
	}
	var primarySQL sql.NullString
	if primaryPtr != nil {
		primarySQL = sql.NullString{String: *primaryPtr, Valid: true}
	}
	attnState := "idle"
	turnCount := 0
	if hasInitMsg {
		turnCount = 1
		if !s.fixtureMode && s.acp != nil {
			attnState = "running"
		}
	}

	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, task_kind, mode, unattended_mode,
			worktree_path, git_branch, role_id, engine_id, model_id, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, ?, ?, 'web', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?);`,
		sessionID, primarySQL, string(linkedJSONBytes), title, taskKind, mode, unattendedInt,
		worktreePath, gitBranch, roleID, binding.Engine, binding.Model, binding.BehaviorProfile,
		attnState, turnCount, nowUnix,
	); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", "failed to create session: "+err.Error())
		return
	}

	summary := "Session created"
	evTurnSeq := 0
	evKind := "state_delta"
	if hasInitMsg {
		summary = truncateUTF8Bytes(strings.TrimSpace(*req.InitialMessage), db.MaxEventSummaryBytes)
		evTurnSeq = 1
		evKind = "user_message"
	}
	seq, err := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:   sessionID,
		TurnSeq:     evTurnSeq,
		Layer:       1,
		Kind:        evKind,
		SummaryText: summary,
		CreatedAt:   nowUnix,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	committed = true

	row, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.bus.Publish(notifyEventFromRecord(seq, sessionID, evTurnSeq, 1, evKind, summary, "", nowUnix))

	if hasInitMsg && !s.fixtureMode && s.acp != nil {
		s.dispatchTurnAsync(row, strings.TrimSpace(*req.InitialMessage))
	}

	s.writeJSON(w, http.StatusCreated, toSessionView(row, projMap))
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	events, err := s.querySessionEvents(ctx, id, afterSeq, 200)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	checkpoints, err := s.querySessionCheckpoints(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	queue, err := s.queryPromptQueue(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	pendingCard, err := s.queryPendingHandoffCard(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"session":      toSessionView(row, projMap),
		"events":       events,
		"checkpoints":  checkpoints,
		"handoff_card": pendingCard,
		"prompt_queue": queue,
	})
}

func (s *Server) querySessionEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]eventView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
		FROM events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC
		LIMIT ?;`,
		sessionID, afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	out := []eventView{}
	for rows.Next() {
		var ev eventView
		var payload, blobSHA sql.NullString
		if serr := rows.Scan(&ev.Seq, &ev.SessionID, &ev.TurnSeq, &ev.Layer, &ev.Kind, &ev.SummaryText, &ev.ErrorOrCmdExcerpt, &payload, &blobSHA, &ev.CreatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if payload.Valid {
			ev.PayloadJSON = payload.String
		}
		if blobSHA.Valid {
			ev.PayloadBlobSHA256 = blobSHA.String
		}
		out = append(out, ev)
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

func (s *Server) querySessionCheckpoints(ctx context.Context, sessionID string) ([]checkpointView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT session_id, turn_seq, user_prompt_raw, pre_tree_sha, post_tree_sha,
		       agent_created_untracked_json, skipped_paths_json, changed_files_text,
		       verification_status, review_verdict_json, autonomous_decisions_json,
		       visual_manifest_sha256, evidence_blob_hashes_json, created_at
		FROM checkpoints
		WHERE session_id = ?
		ORDER BY turn_seq DESC
		LIMIT 50;`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	out := []checkpointView{}
	for rows.Next() {
		var cp checkpointView
		var pre, post, rev, vis sql.NullString
		var untrackedJSON, skippedJSON, hashesJSON string
		if serr := rows.Scan(
			&cp.SessionID, &cp.TurnSeq, &cp.UserPromptRaw, &pre, &post,
			&untrackedJSON, &skippedJSON, &cp.ChangedFilesText,
			&cp.VerificationStatus, &rev, &cp.AutonomousDecisionsJSON,
			&vis, &hashesJSON, &cp.CreatedAt,
		); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		cp.PreTreeSHA = nullStrPtr(pre)
		cp.PostTreeSHA = nullStrPtr(post)
		cp.ReviewVerdictJSON = nullStrPtr(rev)
		cp.VisualManifestSHA256 = nullStrPtr(vis)
		if jerr := json.Unmarshal([]byte(untrackedJSON), &cp.AgentCreatedUntracked); jerr != nil {
			cp.AgentCreatedUntracked = []string{}
		}
		if jerr := json.Unmarshal([]byte(skippedJSON), &cp.SkippedPaths); jerr != nil {
			cp.SkippedPaths = []string{}
		}
		if jerr := json.Unmarshal([]byte(hashesJSON), &cp.EvidenceBlobHashes); jerr != nil {
			cp.EvidenceBlobHashes = []string{}
		}
		if cp.AgentCreatedUntracked == nil {
			cp.AgentCreatedUntracked = []string{}
		}
		if cp.SkippedPaths == nil {
			cp.SkippedPaths = []string{}
		}
		if cp.EvidenceBlobHashes == nil {
			cp.EvidenceBlobHashes = []string{}
		}
		out = append(out, cp)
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

func (s *Server) queryPromptQueue(ctx context.Context, sessionID string) ([]promptQueueView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, session_id, mode, content, attachment_hashes, position, created_at
		FROM prompt_queue
		WHERE session_id = ?
		ORDER BY position ASC, created_at ASC;`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	out := []promptQueueView{}
	for rows.Next() {
		var pq promptQueueView
		var hashesJSON string
		if serr := rows.Scan(&pq.ID, &pq.SessionID, &pq.Mode, &pq.Content, &hashesJSON, &pq.Position, &pq.CreatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(serr, cerr)
		}
		if jerr := json.Unmarshal([]byte(hashesJSON), &pq.AttachmentHashes); jerr != nil {
			pq.AttachmentHashes = []string{}
		}
		if pq.AttachmentHashes == nil {
			pq.AttachmentHashes = []string{}
		}
		out = append(out, pq)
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

func (s *Server) queryPendingHandoffCard(ctx context.Context, sessionID string) (*handoffCardView, error) {
	var id, status, cardJSON string
	var createdAt int64
	var resolved sql.NullInt64
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT id, status, card_json, created_at, resolved_at
		FROM handoff_cards
		WHERE session_id = ? AND status = 'pending'
		ORDER BY created_at DESC
		LIMIT 1;`,
		sessionID,
	).Scan(&id, &status, &cardJSON, &createdAt, &resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var payload mcp.HandoffCardPayload
	if jerr := json.Unmarshal([]byte(cardJSON), &payload); jerr != nil {
		return nil, fmt.Errorf("server: decode handoff card %s: %w", id, jerr)
	}
	var resPtr *int64
	if resolved.Valid {
		v := resolved.Int64
		resPtr = &v
	}
	return &handoffCardView{
		ID:         id,
		SessionID:  sessionID,
		Status:     status,
		Card:       payload,
		CreatedAt:  createdAt,
		ResolvedAt: resPtr,
	}, nil
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Title            *string `json:"title"`
		Mode             *string `json:"mode"`
		UnattendedMode   *bool   `json:"unattended_mode"`
		ReproEvidenceRef *string `json:"repro_evidence_ref"`
		AttentionState   *string `json:"attention_state"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	nowUnix := s.clock.Now().Unix()
	if req.Mode != nil && *req.Mode != "act" && *req.Mode != "ask_plan" {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_mode", "mode must be act or ask_plan")
		return
	}
	if req.AttentionState != nil {
		if *req.AttentionState != "archived" && *req.AttentionState != "idle" {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_attention_state", "attention_state must be archived or idle")
			return
		}
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			writeJSONError(w, http.StatusConflict, "session_busy", "cannot change attention_state while session is "+row.AttentionState)
			return
		}
		if row.AttentionState == "blocked" && *req.AttentionState == "idle" {
			writeJSONError(w, http.StatusConflict, "session_locked", "blocked session requires POST /api/v1/sessions/{id}/unlock")
			return
		}
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "title must not be blank")
			return
		}
		if err := s.store.UpdateSessionTitle(ctx, id, title, nowUnix); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	if req.Mode != nil {
		if _, err := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET mode = ?, updated_at = ? WHERE id = ?;`, *req.Mode, nowUnix, id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if s.acp != nil {
			if err := s.acp.SetSessionMode(id, *req.Mode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
				s.reportErr(err)
			}
		}
		if s.mcp != nil {
			s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
				pc.Mode = *req.Mode
			})
		}
		if _, err := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "state_delta",
			SummaryText: "Mode switched to " + *req.Mode,
			CreatedAt:   nowUnix,
		}); err != nil {
			s.reportErr(err)
		}
	}
	if req.UnattendedMode != nil {
		val := 0
		if *req.UnattendedMode {
			val = 1
		}
		if _, err := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET unattended_mode = ?, updated_at = ? WHERE id = ?;`, val, nowUnix, id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
		if s.acp != nil {
			if err := s.acp.SetUnattendedMode(id, *req.UnattendedMode); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
				s.reportErr(err)
			}
		}
	}
	if req.ReproEvidenceRef != nil {
		if _, err := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET repro_evidence_ref = ?, updated_at = ? WHERE id = ?;`, *req.ReproEvidenceRef, nowUnix, id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}
	if req.AttentionState != nil {
		if _, err := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = ?, updated_at = ? WHERE id = ?;`, *req.AttentionState, nowUnix, id); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
			return
		}
	}

	updated, err := s.loadSessionRow(ctx, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	projMap, _, err := s.loadProjectMap(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, toSessionView(updated, projMap))
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	stopCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	s.stopSessionResources(stopCtx, id)
	if err := s.store.DeleteSession(ctx, id); err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	// Clean up scratch/<id> strictly inside <data_dir>/scratch/.
	if err := s.removeSessionScratchDir(id); err != nil {
		s.reportErr(err)
	}
	// Clean up ephemeral trial skills directory for this session.
	if s.cfg.RuntimeDir != "" && !strings.ContainsAny(id, `/\`) && id != "." && id != ".." {
		if err := knowledge.CleanupTrialSkills(s.cfg.RuntimeDir, id); err != nil {
			s.reportErr(err)
		}
	}
	// Prune managed git worktree when it resides strictly inside <data_dir>/worktrees/.
	if row.PrimaryProjectID != nil && row.WorktreePath != "" {
		wtRoot := s.worktreesRoot()
		cleanWT := filepath.Clean(row.WorktreePath)
		cleanRoot := filepath.Clean(wtRoot)
		if strings.HasPrefix(cleanWT, cleanRoot+string(filepath.Separator)) {
			branch := ""
			if row.GitBranch != nil {
				branch = *row.GitBranch
			}
			if pc, ok := s.projectConfigByID(*row.PrimaryProjectID); ok && pc.RootPath != "" {
				s.removeManagedWorktree(ctx, pc.RootPath, cleanWT, branch)
			} else if rmErr := os.RemoveAll(cleanWT); rmErr != nil {
				s.reportErr(rmErr)
			}
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"deleted":    true,
		"session_id": id,
	})
}

func (s *Server) removeManagedWorktree(ctx context.Context, repoPath, worktreePath, branch string) {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	gitCommonDir := filepath.Join(repoPath, ".git")
	revCmd := exec.CommandContext(cleanCtx, "git", "rev-parse", "--git-common-dir")
	revCmd.Dir = repoPath
	if out, err := revCmd.Output(); err == nil {
		raw := strings.TrimSpace(string(out))
		if raw != "" {
			if filepath.IsAbs(raw) {
				gitCommonDir = raw
			} else {
				gitCommonDir = filepath.Join(repoPath, raw)
			}
		}
	}

	lerr := gitlock.WithRepoRefLock(cleanCtx, gitCommonDir, func() error {
		rmCmd := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", "--", worktreePath)
		rmCmd.Dir = repoPath
		if out, rerr := rmCmd.CombinedOutput(); rerr != nil {
			s.reportErr(fmt.Errorf("server: git worktree remove %s: %v: %s", worktreePath, rerr, strings.TrimSpace(string(out))))
			if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
				s.reportErr(rmErr)
			}
			pruneCmd := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
			pruneCmd.Dir = repoPath
			if pout, perr := pruneCmd.CombinedOutput(); perr != nil {
				s.reportErr(fmt.Errorf("server: git worktree prune: %v: %s", perr, strings.TrimSpace(string(pout))))
			}
		}
		if strings.TrimSpace(branch) != "" {
			bcmd := exec.CommandContext(cleanCtx, "git", "branch", "-D", "--", branch)
			bcmd.Dir = repoPath
			if out, berr := bcmd.CombinedOutput(); berr != nil {
				s.reportErr(fmt.Errorf("server: git branch -D %s: %v: %s", branch, berr, strings.TrimSpace(string(out))))
			}
		}
		return nil
	})
	if lerr != nil {
		s.reportErr(fmt.Errorf("server: worktree cleanup lock: %w", lerr))
	}
}

func (s *Server) removeSessionScratchDir(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" || sessionID == "." || sessionID == ".." || strings.ContainsAny(sessionID, `/\`) {
		return nil
	}
	scratchRoot := filepath.Clean(filepath.Join(s.cfg.DataDir, "scratch"))
	target := filepath.Clean(filepath.Join(scratchRoot, sessionID))
	if !strings.HasPrefix(target, scratchRoot+string(filepath.Separator)) {
		return fmt.Errorf("server: refusing to remove scratch path outside root: %s", target)
	}
	return os.RemoveAll(target)
}

func (s *Server) getOrCreateIPCToken(sessionID string) (token string, created bool, err error) {
	s.ipcTokenMu.Lock()
	defer s.ipcTokenMu.Unlock()
	if tok, ok := s.ipcTokens[sessionID]; ok && tok != "" {
		return tok, false, nil
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		return "", false, err
	}
	s.ipcTokens[sessionID] = tok
	return tok, true, nil
}

func (s *Server) clearIPCToken(sessionID string) {
	s.ipcTokenMu.Lock()
	delete(s.ipcTokens, sessionID)
	s.ipcTokenMu.Unlock()
}

func (s *Server) clearAllIPCTokens() []string {
	s.ipcTokenMu.Lock()
	ids := make([]string, 0, len(s.ipcTokens))
	for id := range s.ipcTokens {
		ids = append(ids, id)
		delete(s.ipcTokens, id)
	}
	s.ipcTokenMu.Unlock()
	return ids
}

func (s *Server) stopSessionResources(ctx context.Context, sessionID string) {
	if s.acp != nil {
		if err := s.acp.StopSession(ctx, sessionID); err != nil && !errors.Is(err, acp.ErrSessionNotFound) {
			s.reportErr(err)
		}
	}
	if s.backend != nil {
		if err := s.backend.StopSession(ctx, sessionID); err != nil {
			s.reportErr(err)
		}
	}
	if s.mcp != nil {
		s.mcp.UnregisterSession(sessionID)
	}
	s.clearIPCToken(sessionID)
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Content          string   `json:"content"`
		Delivery         string   `json:"delivery"`
		Mode             *string  `json:"mode"`
		UnattendedMode   *bool    `json:"unattended_mode"`
		AttachmentHashes []string `json:"attachment_hashes"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "content must not be empty")
		return
	}
	delivery := req.Delivery
	if delivery == "" {
		delivery = "send"
	}
	if delivery != "send" && delivery != "steer" && delivery != "queue" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "delivery must be send, steer, or queue")
		return
	}
	if req.Mode != nil && *req.Mode != "act" && *req.Mode != "ask_plan" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "mode must be act or ask_plan")
		return
	}

	normHashes := make([]string, 0, len(req.AttachmentHashes))
	for _, h := range req.AttachmentHashes {
		norm, herr := blobs.NormalizeSHA256Hex(h)
		if herr != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_attachment_hash", herr.Error())
			return
		}
		normHashes = append(normHashes, norm)
	}

	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	// Enforce QuotaGuard before accepting any turn/steer/send.
	if delivery == "send" && s.IsDraining() {
		writeJSONError(w, http.StatusServiceUnavailable, "draining", "server is draining; refusing new turn dispatch")
		return
	}
	if s.quota != nil {
		if _, qerr := s.quota.CheckBeforeTurn(ctx, row.EngineID, row.ModelID); qerr != nil {
			writeJSONError(w, http.StatusTooManyRequests, "quota_exhausted", qerr.Error())
			return
		}
	}

	nowUnix := s.clock.Now().Unix()
	if req.Mode != nil && *req.Mode != row.Mode {
		if _, uerr := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET mode = ?, updated_at = ? WHERE id = ?;`, *req.Mode, nowUnix, id); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if s.acp != nil {
			if serr := s.acp.SetSessionMode(id, *req.Mode); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				s.reportErr(serr)
			}
		}
		if s.mcp != nil {
			s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
				pc.Mode = *req.Mode
			})
		}
		row.Mode = *req.Mode
	}
	if req.UnattendedMode != nil && *req.UnattendedMode != row.UnattendedMode {
		val := 0
		if *req.UnattendedMode {
			val = 1
		}
		if _, uerr := s.store.Writer().ExecContext(ctx, `UPDATE sessions SET unattended_mode = ?, updated_at = ? WHERE id = ?;`, val, nowUnix, id); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if s.acp != nil {
			if serr := s.acp.SetUnattendedMode(id, *req.UnattendedMode); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				s.reportErr(serr)
			}
		}
		row.UnattendedMode = *req.UnattendedMode
	}

	switch delivery {
	case "queue":
		qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery": "queue",
			"queue_id": qid,
			"status":   "queued",
		})
		return

	case "steer":
		if s.acp != nil {
			dr, serr := s.acp.Steer(ctx, id, content)
			if serr == nil {
				if dr.Mode == "steer" {
					if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
						SessionID:   id,
						TurnSeq:     row.TurnCount,
						Layer:       1,
						Kind:        "user_steer",
						SummaryText: content,
						CreatedAt:   nowUnix,
					}); eerr != nil {
						s.reportErr(eerr)
					}
					s.writeJSON(w, http.StatusOK, map[string]any{
						"delivery": "steer",
						"status":   "steered",
					})
					return
				}
				if len(normHashes) > 0 && dr.QueueID != "" {
					if hb, herr := json.Marshal(normHashes); herr == nil {
						if _, uerr := s.store.Writer().ExecContext(ctx,
							`UPDATE prompt_queue SET attachment_hashes = ? WHERE id = ?;`,
							string(hb), dr.QueueID,
						); uerr != nil {
							s.reportErr(uerr)
						}
					} else {
						s.reportErr(herr)
					}
				}
				s.writeJSON(w, http.StatusAccepted, map[string]any{
					"delivery":        "queue",
					"downgraded_from": "steer",
					"queue_id":        dr.QueueID,
					"status":          "queued",
				})
				return
			}
			if !errors.Is(serr, acp.ErrSessionNotFound) {
				writeJSONError(w, http.StatusInternalServerError, "steer_error", serr.Error())
				return
			}
		}
		// Engine not registered/running or mid-turn steer unsupported: auto-downgrade to prompt_queue.
		qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
		if qerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
			return
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery":        "queue",
			"downgraded_from": "steer",
			"queue_id":        qid,
			"status":          "queued",
		})
		return

	default: // "send"
		if !s.fixtureMode && s.acp != nil {
			// Acquire the turn slot atomically via writer CAS so concurrent POST /messages
			// serialize cleanly and fall back to prompt_queue when busy.
			res, uerr := s.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_state = 'running', turn_count = turn_count + 1, updated_at = ? WHERE id = ? AND attention_state NOT IN ('running', 'waiting_exec');`,
				nowUnix, id,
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
				qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
				if qerr != nil {
					writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
					return
				}
				s.writeJSON(w, http.StatusAccepted, map[string]any{
					"delivery": "queue",
					"queue_id": qid,
					"status":   "queued",
				})
				return
			}
			newTurn := row.TurnCount + 1
			seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   id,
				TurnSeq:     newTurn,
				Layer:       1,
				Kind:        "user_message",
				SummaryText: content,
				CreatedAt:   nowUnix,
			})
			if eerr != nil {
				if _, rerr := s.store.Writer().ExecContext(ctx,
					`UPDATE sessions SET attention_state = ?, turn_count = ?, updated_at = ? WHERE id = ?;`,
					row.AttentionState, row.TurnCount, nowUnix, id,
				); rerr != nil {
					s.reportErr(rerr)
				}
				writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
				return
			}
			row.TurnCount = newTurn
			row.AttentionState = "running"
			s.dispatchTurnAsync(row, content)
			s.writeJSON(w, http.StatusAccepted, map[string]any{
				"delivery":  "send",
				"event_seq": seq,
				"status":    "accepted",
			})
			return
		}

		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" {
			qid, qerr := s.enqueuePrompt(ctx, id, "queue", content, normHashes, nowUnix)
			if qerr != nil {
				writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
				return
			}
			s.writeJSON(w, http.StatusAccepted, map[string]any{
				"delivery": "queue",
				"queue_id": qid,
				"status":   "queued",
			})
			return
		}
		seq, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   id,
			TurnSeq:     row.TurnCount + 1,
			Layer:       1,
			Kind:        "user_message",
			SummaryText: content,
			CreatedAt:   nowUnix,
		})
		if eerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", eerr.Error())
			return
		}
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET turn_count = turn_count + 1, updated_at = ? WHERE id = ?;`,
			nowUnix, id,
		); uerr != nil {
			writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
			return
		}
		if s.fixtureMode {
			if _, aerr := s.recordAndPublishEvent(ctx, db.EventRecord{
				SessionID:   id,
				TurnSeq:     row.TurnCount + 1,
				Layer:       1,
				Kind:        "assistant_message",
				SummaryText: "Fixture acknowledgment: " + content,
				CreatedAt:   nowUnix,
			}); aerr != nil {
				s.reportErr(aerr)
			}
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"delivery":  "send",
			"event_seq": seq,
			"status":    "accepted",
		})
	}
}

func (s *Server) enqueuePrompt(ctx context.Context, sessionID, mode, content string, hashes []string, nowUnix int64) (string, error) {
	var nextPos int
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?;`,
		sessionID,
	).Scan(&nextPos); err != nil {
		return "", err
	}
	qid := ulid.Make().String()
	if err := s.store.InsertPromptQueueItem(ctx, db.PromptQueueRecord{
		ID:               qid,
		SessionID:        sessionID,
		Mode:             mode,
		Content:          content,
		AttachmentHashes: hashes,
		Position:         nextPos,
		CreatedAt:        nowUnix,
	}); err != nil {
		return "", err
	}
	return qid, nil
}

func (s *Server) markSessionErrored(sessionID, summary string) {
	summary = truncateUTF8Bytes(summary, 512)
	if _, uerr := s.store.Writer().ExecContext(context.Background(),
		`UPDATE sessions SET attention_state = 'errored', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
		summary, s.clock.Now().Unix(), sessionID,
	); uerr != nil {
		s.reportErr(uerr)
	}
}

func (s *Server) dispatchTurnAsync(row sessionRow, prompt string) {
	engSpec, ok := s.bundle.Engines.Engines[row.EngineID]
	if !ok {
		err := fmt.Errorf("server: unknown engine %q for session %s", row.EngineID, row.ID)
		s.reportErr(err)
		s.markSessionErrored(row.ID, err.Error())
		return
	}
	prof := s.bundle.Profiles[row.BehaviorProfileID]
	pctx := s.buildPolicyContext(s.bgCtx, row)
	ipcToken, created, err := s.getOrCreateIPCToken(row.ID)
	if err != nil {
		s.reportErr(err)
		s.markSessionErrored(row.ID, err.Error())
		return
	}
	if s.mcp != nil {
		if created {
			if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
				Policy:  pctx,
				Profile: prof,
				TurnSeq: row.TurnCount,
			}); rerr != nil {
				s.clearIPCToken(row.ID)
				s.reportErr(rerr)
				s.markSessionErrored(row.ID, rerr.Error())
				return
			}
		} else {
			if !s.mcp.AdvanceTurn(row.ID, row.TurnCount) {
				if rerr := s.mcp.RegisterSession(row.ID, ipcToken, &mcp.SessionState{
					Policy:  pctx,
					Profile: prof,
					TurnSeq: row.TurnCount,
				}); rerr != nil {
					s.reportErr(rerr)
					s.markSessionErrored(row.ID, rerr.Error())
					return
				}
			} else {
				s.mcp.UpdateSessionPolicy(row.ID, func(pc *policy.SessionContext) {
					*pc = pctx
				})
			}
		}
	}
	aceBin := s.aceBinary
	if aceBin == "" {
		if exe, xerr := os.Executable(); xerr == nil {
			aceBin = exe
		} else {
			aceBin = "ace-lab"
		}
	}
	ipcSock := filepath.Join(s.cfg.RuntimeDir, "ipc.sock")
	var callbacks acp.WorkerCallbacks
	if s.onACPUpdate != nil {
		sid := row.ID
		fn := s.onACPUpdate
		callbacks.OnUpdate = func(ev acp.UpdateEvent) {
			fn(sid, ev)
		}
	}
	if rerr := s.acp.RegisterSession(acp.SessionConfig{
		SessionID:      row.ID,
		EngineID:       row.EngineID,
		EngineSpec:     engSpec,
		ModelID:        row.ModelID,
		RoleID:         config.RoleID(row.RoleID),
		Profile:        prof,
		WorktreePath:   row.WorktreePath,
		StaticPrefix:   prof.PromptOverlay.StaticPrefixAddendum,
		ACECommand:     aceBin,
		HookBinary:     aceBin,
		IPCSock:        ipcSock,
		IPCToken:       ipcToken,
		RuntimeDir:     s.cfg.RuntimeDir,
		Mode:           row.Mode,
		UnattendedMode: row.UnattendedMode,
		PolicyContext:  pctx,
		Callbacks:      callbacks,
	}); rerr != nil {
		if created {
			if s.mcp != nil {
				s.mcp.UnregisterSession(row.ID)
			}
			s.clearIPCToken(row.ID)
		}
		s.reportErr(rerr)
		s.markSessionErrored(row.ID, rerr.Error())
		return
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		curTurn := row.TurnCount
		curPrompt := prompt
		for {
			res, terr := s.acp.RunTurn(s.bgCtx, acp.TurnRequest{
				SessionID:  row.ID,
				TurnSeq:    curTurn,
				UserPrompt: curPrompt,
			})
			nowUnix := s.clock.Now().Unix()
			if terr != nil {
				if s.bgCtx.Err() == nil && !errors.Is(terr, context.Canceled) {
					if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
						SessionID:   row.ID,
						TurnSeq:     curTurn,
						Layer:       1,
						Kind:        "error",
						SummaryText: terr.Error(),
						CreatedAt:   nowUnix,
					}); eerr != nil {
						s.reportErr(eerr)
					}
					s.markSessionErrored(row.ID, terr.Error())
				}
				return
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     curTurn,
				Layer:       1,
				Kind:        "assistant_message",
				SummaryText: res.AssistantText,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				s.reportErr(eerr)
			}

			// Stop draining when shutting down or when session transitioned away from running.
			if s.IsDraining() || s.bgCtx.Err() != nil {
				return
			}
			var attnState string
			if qerr := s.store.Reader().QueryRowContext(context.Background(),
				`SELECT attention_state FROM sessions WHERE id = ?;`, row.ID,
			).Scan(&attnState); qerr != nil {
				s.reportErr(qerr)
				return
			}
			if attnState != "running" {
				return
			}

			nextPrompt, ok, derr := s.acp.DequeueNextPrompt(s.bgCtx, row.ID)
			if derr != nil {
				s.reportErr(derr)
				break
			}
			if !ok {
				break
			}
			if s.quota != nil {
				if _, qerr := s.quota.CheckBeforeTurn(s.bgCtx, row.EngineID, row.ModelID); qerr != nil {
					if _, uerr := s.store.Writer().ExecContext(context.Background(),
						`UPDATE sessions SET attention_state = 'blocked', attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
						qerr.Error(), s.clock.Now().Unix(), row.ID,
					); uerr != nil {
						s.reportErr(uerr)
					}
					return
				}
			}
			curTurn++
			nextNow := s.clock.Now().Unix()
			if _, uerr := s.store.Writer().ExecContext(context.Background(),
				`UPDATE sessions SET turn_count = ?, updated_at = ? WHERE id = ?;`,
				curTurn, nextNow, row.ID,
			); uerr != nil {
				s.reportErr(uerr)
				break
			}
			if _, eerr := s.recordAndPublishEvent(context.Background(), db.EventRecord{
				SessionID:   row.ID,
				TurnSeq:     curTurn,
				Layer:       1,
				Kind:        "user_message",
				SummaryText: nextPrompt,
				CreatedAt:   nextNow,
			}); eerr != nil {
				s.reportErr(eerr)
			}
			if s.mcp != nil {
				s.mcp.AdvanceTurn(row.ID, curTurn)
			}
			curPrompt = nextPrompt
		}
		if _, uerr := s.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE id = ? AND attention_state = 'running';`,
			s.clock.Now().Unix(), row.ID,
		); uerr != nil {
			s.reportErr(uerr)
		}
	}()
}

// handleHandoffReply enforces the exact 5-step security sequence:
// 1. Scoped lookup (IDOR -> 404; non-pending -> 409)
// 2. Server-stored quick_replies / free_text auth (400; DisallowUnknownFields blocks forged verify_probe)
// 3. Policy Broker Check #2 BEFORE SQLite CAS (422 leaves card pending & 0 probe executions)
// 4. Atomic SQLite CAS pending -> answered (409 on replay/race & 0 probe executions)
// 5. Direct non-shell exec.CommandContext(ctx, argv[0], argv[1:]...) (non-zero exit blocks completion)
func (s *Server) handleHandoffReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := r.PathValue("id")
	var req struct {
		CardID         string `json:"card_id"`
		ReplyID        string `json:"reply_id"`
		FreeText       string `json:"free_text"`
		RunVerifyProbe *bool  `json:"run_verify_probe"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if strings.TrimSpace(req.CardID) == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "card_id is required")
		return
	}

	// Step 1: Scoped lookup by (card_id, session_id). Cross-session IDOR returns 404.
	var status, cardJSON string
	err := s.store.Reader().QueryRowContext(ctx,
		`SELECT status, card_json FROM handoff_cards WHERE id = ? AND session_id = ?;`,
		req.CardID, sessionID,
	).Scan(&status, &cardJSON)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "handoff card not found for session")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if status != "pending" {
		writeJSONError(w, http.StatusConflict, "already_consumed", fmt.Sprintf("handoff card already %s", status))
		return
	}

	var card mcp.HandoffCardPayload
	if jerr := json.Unmarshal([]byte(cardJSON), &card); jerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "corrupt_card", "failed to decode stored handoff card")
		return
	}

	// Step 2: Validate reply_id XOR free_text against server-stored card definition.
	hasReplyID := strings.TrimSpace(req.ReplyID) != ""
	hasFreeText := strings.TrimSpace(req.FreeText) != ""
	if hasReplyID == hasFreeText {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "exactly one of reply_id or free_text must be provided")
		return
	}

	var replyText string
	var shouldRunProbe bool
	if hasReplyID {
		var matched *mcp.QuickReply
		for i := range card.QuickReplies {
			if card.QuickReplies[i].ID == req.ReplyID {
				matched = &card.QuickReplies[i]
				break
			}
		}
		if matched == nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_reply_id", fmt.Sprintf("reply_id %q not found on handoff card", req.ReplyID))
			return
		}
		if matched.RunVerifyProbe && (matched.Intent != "confirm" || matched.ActionMode != "send") {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "stored quick reply improperly requests verify_probe")
			return
		}
		if req.RunVerifyProbe != nil {
			if *req.RunVerifyProbe {
				if matched.Intent != "confirm" || matched.ActionMode != "send" || !matched.RunVerifyProbe {
					writeJSONError(w, http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden for this quick reply")
					return
				}
			} else if matched.Intent == "confirm" && matched.ActionMode == "send" && matched.RunVerifyProbe {
				writeJSONError(w, http.StatusBadRequest, "probe_bypass_rejected", "cannot disable required verify_probe on confirm reply")
				return
			}
		}
		replyText = matched.ReplyText
		shouldRunProbe = matched.RunVerifyProbe
	} else {
		if req.RunVerifyProbe != nil && *req.RunVerifyProbe {
			writeJSONError(w, http.StatusBadRequest, "probe_not_allowed", "run_verify_probe=true is forbidden with free_text")
			return
		}
		replyText = strings.TrimSpace(req.FreeText)
		shouldRunProbe = false
	}

	// Load session row for Policy Broker context.
	row, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	pctx := s.buildPolicyContext(ctx, row)

	// Step 3: Policy Broker Check #2 STRICTLY BEFORE atomic SQLite CAS.
	var resolvedArgv []string
	var probeTimeout time.Duration
	if shouldRunProbe {
		if card.VerifyProbe == nil || strings.TrimSpace(card.VerifyProbe.Cmd) == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "missing verify_probe command on card")
			return
		}
		resolvedArgv, err = s.policy.ValidateReadOnlyProbe(pctx, card.VerifyProbe.Cmd)
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "policy_denied", "verify_probe rejected by policy: "+err.Error())
			return
		}
		if card.VerifyProbe.TimeoutSec > 0 {
			probeTimeout = time.Duration(card.VerifyProbe.TimeoutSec) * time.Second
		} else {
			probeTimeout = DefaultHandoffProbeTimeout
		}
	}

	// Step 4: Atomic SQLite CAS transition pending -> answered.
	nowUnix := s.clock.Now().Unix()
	if cerr := s.store.ConsumeHandoffCard(ctx, sessionID, req.CardID, nowUnix); cerr != nil {
		if errors.Is(cerr, db.ErrHandoffNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", cerr.Error())
			return
		}
		if errors.Is(cerr, db.ErrHandoffAlreadyConsumed) {
			writeJSONError(w, http.StatusConflict, "already_consumed", cerr.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", cerr.Error())
		return
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+sessionID); rerr != nil {
		s.reportErr(rerr)
	}

	// Step 5: Direct non-shell execution of validated probe argv (never /bin/sh -c).
	resp := map[string]any{
		"card_id":    req.CardID,
		"status":     "answered",
		"reply_text": replyText,
		"probe_ran":  shouldRunProbe,
	}
	if !shouldRunProbe {
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ? AND attention_state = 'handoff';`,
			nowUnix, sessionID,
		); uerr != nil {
			s.reportErr(uerr)
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "handoff_reply",
			SummaryText: replyText,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		s.writeJSON(w, http.StatusOK, resp)
		return
	}

	if s.onProbeExec != nil {
		s.onProbeExec(append([]string(nil), resolvedArgv...))
	}
	probeRes, perr := execDirectProbe(ctx, pctx.WorktreePath, resolvedArgv, probeTimeout)
	stdoutStr := string(probeRes.Stdout)
	stderrStr := string(probeRes.Stderr)
	resp["probe_exit_code"] = probeRes.ExitCode
	resp["probe_stdout"] = stdoutStr
	resp["probe_stderr"] = stderrStr

	if perr != nil || probeRes.ExitCode != 0 {
		excerpt := strings.TrimSpace(stderrStr)
		if excerpt == "" {
			excerpt = strings.TrimSpace(stdoutStr)
		}
		if perr != nil {
			if excerpt != "" {
				excerpt += ": "
			}
			excerpt += perr.Error()
		}
		resp["verification_status"] = "failed"
		resp["completion_blocked"] = true
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'blocked', attention_summary = ?, updated_at = ? WHERE id = ?;`,
			fmt.Sprintf("verify_probe failed (exit %d)", probeRes.ExitCode), nowUnix, sessionID,
		); uerr != nil {
			s.reportErr(uerr)
		}
		if _, uerr := s.store.Writer().ExecContext(ctx, `
			UPDATE checkpoints SET verification_status = 'failed'
			WHERE session_id = ? AND turn_seq = (SELECT MAX(turn_seq) FROM checkpoints WHERE session_id = ?);`,
			sessionID, sessionID,
		); uerr != nil {
			s.reportErr(uerr)
		}
		summary := fmt.Sprintf("verify_probe failed (exit %d): %s", probeRes.ExitCode, excerpt)
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:         sessionID,
			TurnSeq:           row.TurnCount,
			Layer:             1,
			Kind:              "probe_result",
			SummaryText:       summary,
			ErrorOrCmdExcerpt: excerpt,
			CreatedAt:         nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	} else {
		resp["verification_status"] = "passed"
		resp["completion_blocked"] = false
		if _, uerr := s.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ?;`,
			nowUnix, sessionID,
		); uerr != nil {
			s.reportErr(uerr)
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "handoff_reply",
			SummaryText: replyText,
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
		if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     row.TurnCount,
			Layer:       1,
			Kind:        "probe_result",
			SummaryText: "verify_probe passed: " + strings.TrimSpace(stdoutStr),
			CreatedAt:   nowUnix,
		}); eerr != nil {
			s.reportErr(eerr)
		}
	}
	s.writeJSON(w, http.StatusOK, resp)
}

func execDirectProbe(ctx context.Context, worktreePath string, argv []string, timeout time.Duration) (policy.ProbeResult, error) {
	if len(argv) == 0 {
		return policy.ProbeResult{ExitCode: -1}, errors.New("empty probe argv")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	proc := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	if worktreePath != "" {
		proc.Dir = worktreePath
	}
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.Cancel = func() error {
		if proc.Process == nil {
			return nil
		}
		err := syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	proc.WaitDelay = 500 * time.Millisecond
	var stdoutBuf, stderrBuf bytes.Buffer
	proc.Stdout = &stdoutBuf
	proc.Stderr = &stderrBuf

	runErr := proc.Run()
	res := policy.ProbeResult{
		Argv:   argv,
		Stdout: stdoutBuf.Bytes(),
		Stderr: stderrBuf.Bytes(),
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		res.ExitCode = -1
		return res, runErr
	}
	return res, nil
}

func (s *Server) handleStopSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	stopCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	s.stopSessionResources(stopCtx, id)

	nowUnix := s.clock.Now().Unix()
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec');`,
		nowUnix, id,
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   id,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: "Session stopped by user; prompt_queue preserved.",
		CreatedAt:   nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"stopped":    true,
		"session_id": id,
	})
}

func (s *Server) handleStopAllWorkers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Arm          bool   `json:"arm"`
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	if req.Arm && strings.TrimSpace(req.ConfirmToken) != "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "specify either arm or confirm_token, not both")
		return
	}

	now := s.clock.Now()
	if req.Arm {
		tok, err := generateHexToken(32)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		s.stopTokenMu.Lock()
		for k, exp := range s.stopTokens {
			if !now.Before(exp) {
				delete(s.stopTokens, k)
			}
		}
		s.stopTokens[tok] = now.Add(DefaultStopAllTokenTTL)
		s.stopTokenMu.Unlock()

		active := 0
		if s.acp != nil {
			active = s.acp.ActiveWarmWorkers()
		}
		s.writeJSON(w, http.StatusAccepted, map[string]any{
			"confirm_token":  tok,
			"expires_in_sec": int(DefaultStopAllTokenTTL.Seconds()),
			"active_workers": active,
		})
		return
	}

	provided := strings.TrimSpace(req.ConfirmToken)
	if provided == "" {
		writeJSONError(w, http.StatusForbidden, "invalid_confirm_token", "confirm_token is required")
		return
	}
	var matchedKey string
	s.stopTokenMu.Lock()
	for k, exp := range s.stopTokens {
		if !now.Before(exp) {
			delete(s.stopTokens, k)
			continue
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(k)) == 1 {
			matchedKey = k
			delete(s.stopTokens, k)
			break
		}
	}
	s.stopTokenMu.Unlock()
	if matchedKey == "" {
		writeJSONError(w, http.StatusForbidden, "invalid_confirm_token", "confirm_token invalid, expired, or already used")
		return
	}

	stoppedWorkers := 0
	if s.acp != nil {
		stoppedWorkers = s.acp.ActiveWarmWorkers()
	}
	rows, err := s.queryAllSessions(ctx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	var stopWG sync.WaitGroup
	for _, row := range rows {
		if row.AttentionState == "running" || row.AttentionState == "waiting_exec" || (row.ExecutionLeaseID != nil && *row.ExecutionLeaseID != "") {
			stopWG.Add(1)
			go func(sid string) {
				defer stopWG.Done()
				s.stopSessionResources(stopCtx, sid)
			}(row.ID)
		}
	}
	if s.flow != nil {
		frows, ferr := s.store.Reader().QueryContext(ctx, `SELECT id FROM flow_runs WHERE status IN ('queued', 'running');`)
		if ferr != nil {
			s.reportErr(ferr)
		} else {
			var runIDs []string
			for frows.Next() {
				var rid string
				if serr := frows.Scan(&rid); serr != nil {
					s.reportErr(serr)
					break
				}
				runIDs = append(runIDs, rid)
			}
			if rerr := frows.Err(); rerr != nil {
				s.reportErr(rerr)
			}
			if cerr := frows.Close(); cerr != nil {
				s.reportErr(cerr)
			}
			for _, rid := range runIDs {
				stopWG.Add(1)
				go func(runID string) {
					defer stopWG.Done()
					if cerr := s.flow.CancelRun(stopCtx, runID); cerr != nil && !errors.Is(cerr, flow.ErrInvalidNodeState) && !errors.Is(cerr, flow.ErrFlowRunNotFound) {
						s.reportErr(cerr)
					}
				}(rid)
			}
		}
	}
	stopWG.Wait()
	if s.acp != nil {
		s.acp.StopAll(stopCtx)
	}
	for _, sid := range s.clearAllIPCTokens() {
		if s.mcp != nil {
			s.mcp.UnregisterSession(sid)
		}
	}
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL, updated_at = ? WHERE attention_state IN ('running', 'waiting_exec');`,
		now.Unix(),
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"stopped":         true,
		"stopped_workers": stoppedWorkers,
	})
}

func (s *Server) handleUnlockSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		Guidance string `json:"guidance"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	guidance := strings.TrimSpace(req.Guidance)
	if guidance == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "guidance must not be blank")
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	nowUnix := s.clock.Now().Unix()
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET consecutive_gate_failures = 0, attention_state = 'idle', attention_summary = NULL, updated_at = ? WHERE id = ?;`,
		nowUnix, id,
	); uerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", uerr.Error())
		return
	}
	if s.mcp != nil {
		s.mcp.UpdateSessionPolicy(id, func(pc *policy.SessionContext) {
			pc.ConsecutiveGateFailures = 0
			pc.ReplanRequired = false
		})
	}
	delta := acp.FormatSystemStateDelta("3-Strike lock cleared by user. Guidance: " + guidance)
	if s.acp != nil {
		if uerr := s.acp.UnlockSession(id, delta); uerr != nil && !errors.Is(uerr, acp.ErrSessionNotFound) {
			s.reportErr(uerr)
		}
	}
	if _, rerr := s.resolveOutbox(ctx, "session:"+id); rerr != nil {
		s.reportErr(rerr)
	}
	if _, eerr := s.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:   id,
		TurnSeq:     row.TurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: delta,
		CreatedAt:   nowUnix,
	}); eerr != nil {
		s.reportErr(eerr)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"unlocked":                  true,
		"session_id":                id,
		"consecutive_gate_failures": 0,
		"state_delta":               delta,
	})
}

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
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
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

	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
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
		// Reap any idle warm worker so it does not keep the old scratch CWD.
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
		// Roll back created worktree and branch best-effort if DB transaction failed.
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

func (s *Server) latestEventSeq(ctx context.Context, sessionID string) int64 {
	var seq int64
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?;`,
		sessionID,
	).Scan(&seq); err != nil {
		s.reportErr(err)
		return 0
	}
	return seq
}

func (s *Server) publishEventsAfter(ctx context.Context, sessionID string, afterSeq int64) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, COALESCE(payload_json, ''), created_at
		FROM events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC;`,
		sessionID, afterSeq,
	)
	if err != nil {
		s.reportErr(err)
		return
	}
	var events []notifyEventAlias
	for rows.Next() {
		var ev notifyEventAlias
		if serr := rows.Scan(&ev.Seq, &ev.SessionID, &ev.TurnSeq, &ev.Layer, &ev.Kind, &ev.Summary, &ev.Payload, &ev.CreatedAt); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return
		}
		events = append(events, ev)
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
		return
	}
	for _, ev := range events {
		s.bus.Publish(ev)
	}
}

func (s *Server) handleRewindSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct {
		TurnSeq int    `json:"turn_seq"`
		Mode    string `json:"mode"`
	}
	if !decodeStrictJSON(w, r, &req, false) {
		return
	}
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	if ship.RewindMode(req.Mode) != ship.RewindPreview && (row.AttentionState == "running" || row.AttentionState == "waiting_exec") {
		writeJSONError(w, http.StatusConflict, "session_busy", "cannot rewind while session is "+row.AttentionState)
		return
	}
	cpMgr := s.checkpoints
	if cpMgr == nil {
		cpMgr = ship.NewCheckpointManager(
			s.store,
			s.cfg.RuntimeDir,
			ship.WithClock(s.clock),
			ship.WithWorkerController(s.NewRewindWorkerController()),
			ship.WithContextHandoffRunner(s.NewRewindHandoffRunner()),
		)
	}
	beforeSeq := s.latestEventSeq(ctx, id)
	res, rerr := cpMgr.Rewind(ctx, ship.RewindRequest{
		SessionID:        id,
		PrimaryProjectID: row.PrimaryProjectID,
		WorktreePath:     row.WorktreePath,
		TurnSeq:          req.TurnSeq,
		Mode:             ship.RewindMode(req.Mode),
	})
	if rerr != nil {
		switch {
		case errors.Is(rerr, ship.ErrInvalidRewindMode):
			writeJSONError(w, http.StatusBadRequest, "invalid_rewind_mode", rerr.Error())
		case errors.Is(rerr, ship.ErrCheckpointNotFound):
			writeJSONError(w, http.StatusNotFound, "not_found", rerr.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "rewind_error", rerr.Error())
		}
		return
	}
	s.publishEventsAfter(ctx, id, beforeSeq)
	s.writeJSON(w, http.StatusOK, res)
}

type serverRewindWorkerController struct {
	srv *Server
}

func (c serverRewindWorkerController) KillWorker(ctx context.Context, sessionID string) error {
	c.srv.stopSessionResources(ctx, sessionID)
	return nil
}

func (c serverRewindWorkerController) ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error {
	return c.srv.replaySessionForRewind(ctx, sessionID, uptoTurn)
}

type serverRewindHandoffRunner struct {
	srv *Server
}

func (r serverRewindHandoffRunner) RunStage2Handoff(ctx context.Context, sessionID string) (string, string, error) {
	res, err := r.srv.performHandoff(ctx, sessionID)
	if err != nil {
		return "", "", err
	}
	return res.SuccessorSessionID, res.Summary, nil
}

// NewRewindWorkerController returns a ship.WorkerController backed by this Server.
func (s *Server) NewRewindWorkerController() ship.WorkerController {
	return serverRewindWorkerController{srv: s}
}

// NewRewindHandoffRunner returns a ship.ContextHandoffRunner backed by this Server.
func (s *Server) NewRewindHandoffRunner() ship.ContextHandoffRunner {
	return serverRewindHandoffRunner{srv: s}
}

func (s *Server) buildTurnRecordsFromEvents(ctx context.Context, sessionID string, maxTurn int, hasMaxTurn bool) ([]acp.TurnRecord, error) {
	events, err := s.querySessionEvents(ctx, sessionID, 0, 500)
	if err != nil {
		return nil, err
	}
	byTurn := make(map[int]*acp.TurnRecord)
	var order []int
	get := func(turnSeq int) *acp.TurnRecord {
		tr, ok := byTurn[turnSeq]
		if !ok {
			tr = &acp.TurnRecord{TurnSeq: turnSeq}
			byTurn[turnSeq] = tr
			order = append(order, turnSeq)
		}
		return tr
	}
	for _, ev := range events {
		if hasMaxTurn && ev.TurnSeq > maxTurn {
			continue
		}
		tr := get(ev.TurnSeq)
		switch ev.Kind {
		case "user_message":
			if tr.UserPrompt == "" {
				tr.UserPrompt = ev.SummaryText
			} else {
				tr.UserPrompt += "\n" + ev.SummaryText
			}
		case "assistant_message":
			if tr.Assistant == "" {
				tr.Assistant = ev.SummaryText
			} else {
				tr.Assistant += "\n" + ev.SummaryText
			}
		case "tool_group", "tool_result", "tool_output":
			text := ev.SummaryText
			if ev.PayloadBlobSHA256 != "" && s.blobs != nil {
				var relPath, comp string
				if qerr := s.store.Reader().QueryRowContext(ctx,
					`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`,
					ev.PayloadBlobSHA256,
				).Scan(&relPath, &comp); qerr == nil {
					if raw, gerr := s.blobs.Get(relPath, comp); gerr == nil {
						text = string(raw)
					}
				}
			} else if ev.PayloadJSON != "" {
				text = ev.PayloadJSON
			}
			tr.ToolOutputs = append(tr.ToolOutputs, acp.ToolOutput{
				ToolName:  ev.Kind,
				Content:   text,
				CASSHA256: ev.PayloadBlobSHA256,
			})
		default:
			if tr.UserPrompt == "" && ev.TurnSeq == 0 {
				tr.UserPrompt = ev.SummaryText
			}
		}
	}
	sort.Ints(order)
	turns := make([]acp.TurnRecord, 0, len(order))
	for _, ts := range order {
		turns = append(turns, *byTurn[ts])
	}
	return turns, nil
}

func (s *Server) replaySessionForRewind(ctx context.Context, sessionID string, uptoTurn int) error {
	row, err := s.loadSessionRow(ctx, sessionID)
	if err != nil {
		return err
	}
	turns, err := s.buildTurnRecordsFromEvents(ctx, sessionID, uptoTurn, true)
	if err != nil {
		return err
	}
	pruneAfter := 4
	if prof, ok := s.bundle.Profiles[row.BehaviorProfileID]; ok && prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, uptoTurn+1, pruneAfter, s.blobs, s.store, s.clock.Now().Unix())
	if perr != nil {
		return perr
	}
	replayDelta := acp.FormatReplayContext(pruned, "", "")
	if _, uerr := s.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET acp_session_ref = NULL, frozen_prefix_sha256 = NULL, turn_count = ?, updated_at = ? WHERE id = ?;`,
		uptoTurn, s.clock.Now().Unix(), sessionID,
	); uerr != nil {
		return uerr
	}
	if s.acp != nil {
		if rerr := s.acp.ResetSessionForReplay(ctx, sessionID, pruned, replayDelta); rerr != nil && !errors.Is(rerr, acp.ErrSessionNotFound) {
			return rerr
		}
	}
	return nil
}

type handoffResult struct {
	ParentSessionID    string `json:"parent_session_id"`
	SuccessorSessionID string `json:"successor_session_id"`
	PrunedTurns        int    `json:"pruned_turns"`
	Summary            string `json:"summary"`
}

func (s *Server) performHandoff(ctx context.Context, id string) (handoffResult, error) {
	row, err := s.loadSessionRow(ctx, id)
	if err != nil {
		return handoffResult{}, err
	}
	turns, err := s.buildTurnRecordsFromEvents(ctx, id, 0, false)
	if err != nil {
		return handoffResult{}, err
	}
	pruneAfter := 4
	if prof, ok := s.bundle.Profiles[row.BehaviorProfileID]; ok && prof.ContextPolicy.PruneAfterTurns > 0 {
		pruneAfter = prof.ContextPolicy.PruneAfterTurns
	}
	nowUnix := s.clock.Now().Unix()
	pruned, perr := acp.PruneHistoryStage1(ctx, turns, row.TurnCount+1, pruneAfter, s.blobs, s.store, nowUnix)
	if perr != nil {
		return handoffResult{}, perr
	}
	stage1 := acp.FormatReplayContext(pruned, "", "")
	summary := stage1

	if !s.fixtureMode && s.acp != nil {
		archBinding, ok := s.findRoleBinding(string(config.RoleArchitect))
		if ok {
			if engSpec, eok := s.bundle.Engines.Engines[archBinding.Engine]; eok {
				archProf := s.bundle.Profiles[archBinding.BehaviorProfile]
				archSID := "handoff-arch-" + ulid.Make().String()
				tok, terr := mcp.GenerateIPCToken()
				if terr != nil {
					return handoffResult{}, terr
				}
				archPolicy := s.buildPolicyContext(ctx, row)
				archPolicy.SessionID = archSID
				archPolicy.EditStrategyMode = "read_only"
				if s.mcp != nil {
					if rerr := s.mcp.RegisterSession(archSID, tok, &mcp.SessionState{
						Policy:  archPolicy,
						Profile: archProf,
						TurnSeq: 1,
					}); rerr != nil {
						return handoffResult{}, rerr
					}
					defer s.mcp.UnregisterSession(archSID)
				}
				aceBin := s.aceBinary
				if aceBin == "" {
					if exe, xerr := os.Executable(); xerr == nil {
						aceBin = exe
					} else {
						aceBin = "ace-lab"
					}
				}
				if rerr := s.acp.RegisterSession(acp.SessionConfig{
					SessionID:      archSID,
					EngineID:       archBinding.Engine,
					EngineSpec:     engSpec,
					ModelID:        archBinding.Model,
					RoleID:         config.RoleArchitect,
					Profile:        archProf,
					WorktreePath:   row.WorktreePath,
					StaticPrefix:   archProf.PromptOverlay.StaticPrefixAddendum,
					ACECommand:     aceBin,
					HookBinary:     aceBin,
					IPCSock:        filepath.Join(s.cfg.RuntimeDir, "ipc.sock"),
					IPCToken:       tok,
					RuntimeDir:     s.cfg.RuntimeDir,
					Mode:           "ask_plan",
					UnattendedMode: false,
					PolicyContext:  archPolicy,
				}); rerr != nil {
					return handoffResult{}, rerr
				}
				defer func() {
					stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2500*time.Millisecond)
					defer cancel()
					if serr := s.acp.StopSession(stopCtx, archSID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
						s.reportErr(serr)
					}
				}()
				handoffPrompt := "Produce a concise structured /handoff summary preserving active goals, decisions, modified files, and next actions:\n\n" + stage1
				tr, aerr := s.acp.RunTurn(ctx, acp.TurnRequest{
					SessionID:  archSID,
					TurnSeq:    1,
					UserPrompt: handoffPrompt,
				})
				if aerr != nil {
					return handoffResult{}, aerr
				}
				if strings.TrimSpace(tr.AssistantText) != "" {
					summary = tr.AssistantText + "\n\n" + stage1
				}
			}
		}
	}
	summary = truncateUTF8Bytes(summary, db.MaxEventSummaryBytes)

	succID := ulid.Make().String()
	worktree := row.WorktreePath
	var gitBranch sql.NullString
	var primarySQL sql.NullString
	committed := false
	if row.PrimaryProjectID == nil || *row.PrimaryProjectID == "" {
		worktree = s.scratchDirForSession(succID)
		if merr := os.MkdirAll(worktree, 0o700); merr != nil {
			return handoffResult{}, merr
		}
		defer func() {
			if !committed {
				if remErr := os.RemoveAll(worktree); remErr != nil {
					s.reportErr(remErr)
				}
			}
		}()
	} else {
		primarySQL = sql.NullString{String: *row.PrimaryProjectID, Valid: true}
		if row.GitBranch != nil {
			gitBranch = sql.NullString{String: *row.GitBranch, Valid: true}
		}
	}
	unattended := 0
	if row.UnattendedMode {
		unattended = 1
	}

	tx, err := s.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return handoffResult{}, err
	}
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				s.reportErr(rerr)
			}
		}
	}()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, parent_session_id, title, source, task_kind, mode, unattended_mode,
			worktree_path, git_branch, role_id, engine_id, model_id, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, ?, ?, ?, 'handoff', ?, ?, ?, ?, ?, ?, ?, ?, ?, 'idle', 0, 0, 0, ?);`,
		succID, primarySQL, row.LinkedProjectIDs, id, row.Title+" (handoff)", row.TaskKind, row.Mode, unattended,
		worktree, gitBranch, row.RoleID, row.EngineID, row.ModelID, row.BehaviorProfileID, nowUnix,
	); err != nil {
		return handoffResult{}, err
	}
	seq, err := s.store.InsertEventTx(ctx, tx, db.EventRecord{
		SessionID:   succID,
		TurnSeq:     0,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		CreatedAt:   nowUnix,
	})
	if err != nil {
		return handoffResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return handoffResult{}, err
	}
	committed = true
	s.bus.Publish(notifyEventFromRecord(seq, succID, 0, 1, "state_delta", summary, "", nowUnix))

	return handoffResult{
		ParentSessionID:    id,
		SuccessorSessionID: succID,
		PrunedTurns:        len(pruned),
		Summary:            summary,
	}, nil
}

func (s *Server) handleHandoffSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, &req, true) {
		return
	}
	res, err := s.performHandoff(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "handoff_error", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetEvidence(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := s.loadSessionRow(ctx, id); err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}

	var turnSeq int
	var verStatus string
	var manifestSHA sql.NullString
	var hashesJSON string
	var qerr error
	if rawTurn := strings.TrimSpace(r.URL.Query().Get("turn_seq")); rawTurn != "" {
		ts, perr := parsePositiveOrZeroInt(rawTurn)
		if perr != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid turn_seq")
			return
		}
		qerr = s.store.Reader().QueryRowContext(ctx, `
			SELECT turn_seq, verification_status, visual_manifest_sha256, evidence_blob_hashes_json
			FROM checkpoints
			WHERE session_id = ? AND turn_seq = ?;`,
			id, ts,
		).Scan(&turnSeq, &verStatus, &manifestSHA, &hashesJSON)
	} else {
		qerr = s.store.Reader().QueryRowContext(ctx, `
			SELECT turn_seq, verification_status, visual_manifest_sha256, evidence_blob_hashes_json
			FROM checkpoints
			WHERE session_id = ? AND visual_manifest_sha256 IS NOT NULL
			ORDER BY turn_seq DESC
			LIMIT 1;`,
			id,
		).Scan(&turnSeq, &verStatus, &manifestSHA, &hashesJSON)
	}
	if errors.Is(qerr, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no visual evidence found for session")
		return
	}
	if qerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "db_error", qerr.Error())
		return
	}
	if !manifestSHA.Valid || manifestSHA.String == "" {
		writeJSONError(w, http.StatusNotFound, "not_found", "checkpoint has no visual manifest")
		return
	}
	if s.blobs == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "blob store not configured")
		return
	}

	var relPath, comp string
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`,
		manifestSHA.String,
	).Scan(&relPath, &comp); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, "not_found", "manifest blob not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	raw, gerr := s.blobs.Get(relPath, comp)
	if gerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "blob_error", gerr.Error())
		return
	}
	var manifest visual.EvidenceManifestV2
	if jerr := json.Unmarshal(raw, &manifest); jerr != nil {
		writeJSONError(w, http.StatusInternalServerError, "corrupt_manifest", jerr.Error())
		return
	}
	var blobHashes []string
	if jerr := json.Unmarshal([]byte(hashesJSON), &blobHashes); jerr != nil {
		blobHashes = []string{}
	}
	if blobHashes == nil {
		blobHashes = []string{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"session_id":           id,
		"turn_seq":             turnSeq,
		"verification_status":  verStatus,
		"manifest_sha256":      manifestSHA.String,
		"evidence_blob_hashes": blobHashes,
		"manifest":             manifest,
	})
}

func parsePositiveOrZeroInt(s string) (int, error) {
	var v int
	if _, err := fmt.Sscanf(s, "%d", &v); err != nil || v < 0 {
		return 0, errors.New("invalid integer")
	}
	if fmt.Sprintf("%d", v) != s {
		return 0, errors.New("invalid integer")
	}
	return v, nil
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	v := ns.String
	return &v
}

func notifyEventFromRecord(seq int64, sessionID string, turnSeq, layer int, kind, summary, payload string, createdAt int64) (ev notifyEventAlias) {
	return notifyEventAlias{
		Seq:       seq,
		SessionID: sessionID,
		TurnSeq:   turnSeq,
		Layer:     layer,
		Kind:      kind,
		Summary:   summary,
		Payload:   payload,
		CreatedAt: createdAt,
	}
}
