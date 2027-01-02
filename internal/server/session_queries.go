package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
)

// archiveGeneralMonogram is the monogram used by General (no-project) archive rows; it is never
// resolved through the project monogram index so General rows never inherit project overrides.
const archiveGeneralMonogram = "GN"

type projectView struct {
	ID                      string   `json:"id"`
	Monogram                string   `json:"monogram"`
	CategoryGlyph           string   `json:"category_glyph"`
	DisplayName             string   `json:"display_name"`
	RootPath                string   `json:"root_path"`
	CapabilityTags          []string `json:"capability_tags"`
	AccentToken             string   `json:"accent_token"`
	PinnedRank              *int     `json:"pinned_rank"`
	DefaultLinkedProjectIDs []string `json:"default_linked_project_ids"`
	PlanSwarmReviewRounds   *int     `json:"plan_swarm_review_rounds"`
	ImplSwarmReviewRounds   *int     `json:"impl_swarm_review_rounds"`
	SessionCount            int      `json:"session_count"`
	NeedsAttentionCount     int      `json:"needs_attention_count"`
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
	Effort                  string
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
	PinnedAt                *int64
	PlanSwarmReviewRounds   *int
	ImplSwarmReviewRounds   *int
}

type sessionView struct {
	ID                             string   `json:"id"`
	PrimaryProjectID               *string  `json:"primary_project_id"`
	LinkedProjectIDs               []string `json:"linked_project_ids"`
	ParentSessionID                *string  `json:"parent_session_id,omitempty"`
	ActiveFlowRunID                *string  `json:"active_flow_run_id,omitempty"`
	FlowNodeID                     *string  `json:"flow_node_id,omitempty"`
	Monogram                       string   `json:"monogram"`
	DisplayName                    string   `json:"display_name"`
	AccentToken                    string   `json:"accent_token"`
	Title                          string   `json:"title"`
	Source                         string   `json:"source"`
	TaskKind                       string   `json:"task_kind"`
	Mode                           string   `json:"mode"`
	UnattendedMode                 bool     `json:"unattended_mode"`
	WorktreePath                   string   `json:"worktree_path"`
	GitBranch                      *string  `json:"git_branch"`
	RoleID                         string   `json:"role_id"`
	EngineID                       string   `json:"engine_id"`
	ModelID                        string   `json:"model_id"`
	Effort                         string   `json:"effort"`
	BehaviorProfileID              string   `json:"behavior_profile_id"`
	ACPSessionRef                  *string  `json:"acp_session_ref,omitempty"`
	FrozenPrefixSHA256             *string  `json:"frozen_prefix_sha256,omitempty"`
	AttentionState                 string   `json:"attention_state"`
	AttentionSummary               *string  `json:"attention_summary,omitempty"`
	ExecutionLeaseID               *string  `json:"execution_lease_id,omitempty"`
	ConsecutiveGateFailures        int      `json:"consecutive_gate_failures"`
	ReproEvidenceRef               *string  `json:"repro_evidence_ref,omitempty"`
	TurnCount                      int      `json:"turn_count"`
	ContextUsagePct                int      `json:"context_usage_pct"`
	LastEventSeq                   int64    `json:"last_event_seq"`
	UpdatedAt                      int64    `json:"updated_at"`
	Pinned                         bool     `json:"pinned"`
	PinnedAt                       *int64   `json:"pinned_at,omitempty"`
	Archived                       bool     `json:"archived,omitempty"`
	PlanSwarmReviewRounds          *int     `json:"plan_swarm_review_rounds"`
	ImplSwarmReviewRounds          *int     `json:"impl_swarm_review_rounds"`
	EffectivePlanSwarmReviewRounds int      `json:"effective_plan_swarm_review_rounds"`
	EffectiveImplSwarmReviewRounds int      `json:"effective_impl_swarm_review_rounds"`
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
	var pinnedAt, planRounds, implRounds sql.NullInt64
	err := scanner.Scan(
		&r.ID, &primary, &r.LinkedProjectIDs, &parent, &activeRun, &flowNode,
		&r.Title, &r.Source, &r.TaskKind, &r.Mode, &unattended,
		&r.WorktreePath, &gitBranch, &r.RoleID, &r.EngineID, &r.ModelID, &r.Effort, &r.BehaviorProfileID,
		&acpRef, &frozenSHA, &r.UserTurnEpoch, &r.PrunedUpToTurn,
		&r.AttentionState, &attnSum, &leaseID, &r.ConsecutiveGateFailures, &reproRef,
		&r.TurnCount, &r.ContextUsagePct, &r.LastEventSeq, &r.UpdatedAt, &pinnedAt,
		&planRounds, &implRounds,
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
	if pinnedAt.Valid && pinnedAt.Int64 > 0 {
		v := pinnedAt.Int64
		r.PinnedAt = &v
	}
	r.PlanSwarmReviewRounds = nullIntPtr(planRounds)
	r.ImplSwarmReviewRounds = nullIntPtr(implRounds)
	return r, nil
}

const sessionSelectCols = `
	id, primary_project_id, linked_project_ids, parent_session_id, active_flow_run_id, flow_node_id,
	title, source, task_kind, mode, unattended_mode,
	worktree_path, git_branch, role_id, engine_id, model_id, effort, behavior_profile_id,
	acp_session_ref, frozen_prefix_sha256, user_turn_epoch, pruned_up_to_turn,
	attention_state, attention_summary, execution_lease_id, consecutive_gate_failures, repro_evidence_ref,
	turn_count, context_usage_pct, last_event_seq, updated_at, pinned_at,
	plan_swarm_review_rounds, impl_swarm_review_rounds`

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

func nullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func sameNullableInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func nullableIntArg(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// ResolveSessionSwarmReviewPolicyForProject resolves the live plan/implementation Swarm
// review round policy for sessionID scoped to targetProjectID using session > target
// project > global precedence. When targetProjectID is empty, it falls back to the
// session row's primary_project_id. Missing or empty session rows fail open to the
// global policy (or targetProjectID's overrides when targetProjectID is explicitly supplied).
func (s *Server) ResolveSessionSwarmReviewPolicyForProject(sessionID, targetProjectID string) config.SwarmReviewPolicy {
	if s == nil {
		return config.ResolveSwarmReviewPolicy(config.DefaultUserSettings(), nil, nil, nil, nil)
	}
	cur, _ := s.CurrentSettings()
	sid := strings.TrimSpace(sessionID)
	projID := strings.TrimSpace(targetProjectID)
	if s.store == nil || (sid == "" && projID == "") {
		return config.ResolveSwarmReviewPolicy(cur, nil, nil, nil, nil)
	}
	var primary sql.NullString
	var sessionPlan, sessionImpl sql.NullInt64
	if sid != "" {
		err := s.store.Reader().QueryRowContext(context.Background(), `
			SELECT primary_project_id, plan_swarm_review_rounds, impl_swarm_review_rounds
			FROM sessions
			WHERE id = ?;`, sid,
		).Scan(&primary, &sessionPlan, &sessionImpl)
		if err != nil {
			// Fail open when the session row is missing or unreadable
			// (for example an ephemeral worker session with no DB row).
			primary = sql.NullString{}
			sessionPlan = sql.NullInt64{}
			sessionImpl = sql.NullInt64{}
		}
	}
	if projID == "" && primary.Valid {
		projID = strings.TrimSpace(primary.String)
	}
	var projectPlan, projectImpl *int
	if projID != "" {
		var pp, pi sql.NullInt64
		perr := s.store.Reader().QueryRowContext(context.Background(), `
			SELECT plan_swarm_review_rounds, impl_swarm_review_rounds
			FROM projects
			WHERE id = ?;`, projID,
		).Scan(&pp, &pi)
		if perr == nil {
			projectPlan = nullIntPtr(pp)
			projectImpl = nullIntPtr(pi)
		}
	}
	return config.ResolveSwarmReviewPolicy(cur, projectPlan, projectImpl, nullIntPtr(sessionPlan), nullIntPtr(sessionImpl))
}

// ResolveSessionSwarmReviewPolicy resolves the live plan/implementation Swarm review round
// policy for sessionID using session > primary project > global precedence.
func (s *Server) ResolveSessionSwarmReviewPolicy(sessionID string) config.SwarmReviewPolicy {
	return s.ResolveSessionSwarmReviewPolicyForProject(sessionID, "")
}

func (s *Server) loadProjectMap(ctx context.Context) (map[string]projectView, []projectView, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, default_linked_project_ids, plan_swarm_review_rounds, impl_swarm_review_rounds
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
		var pinned, planRounds, implRounds sql.NullInt64
		var defaultLinkedJSON sql.NullString
		if serr := rows.Scan(&pv.ID, &pv.Monogram, &pv.CategoryGlyph, &pv.DisplayName, &pv.RootPath, &tagsJSON, &pv.AccentToken, &pinned, &defaultLinkedJSON, &planRounds, &implRounds); serr != nil {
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

func toSessionViewWithSettings(r sessionRow, projects map[string]projectView, cur config.UserSettings) sessionView {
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
	var projPlan, projImpl *int
	if r.PrimaryProjectID != nil && *r.PrimaryProjectID != "" {
		if pv, ok := projects[*r.PrimaryProjectID]; ok {
			monogram = pv.Monogram
			displayName = pv.DisplayName
			accentToken = pv.AccentToken
			projPlan = pv.PlanSwarmReviewRounds
			projImpl = pv.ImplSwarmReviewRounds
		} else {
			monogram = strings.ToUpper(*r.PrimaryProjectID)
			displayName = *r.PrimaryProjectID
		}
	}
	pol := config.ResolveSwarmReviewPolicy(cur, projPlan, projImpl, r.PlanSwarmReviewRounds, r.ImplSwarmReviewRounds)
	isPinned := r.AttentionState != "archived" && r.PinnedAt != nil && *r.PinnedAt > 0
	var pinnedAt *int64
	if isPinned {
		pinnedAt = r.PinnedAt
	}
	return sessionView{
		ID:                             r.ID,
		PrimaryProjectID:               r.PrimaryProjectID,
		LinkedProjectIDs:               linked,
		ParentSessionID:                r.ParentSessionID,
		ActiveFlowRunID:                r.ActiveFlowRunID,
		FlowNodeID:                     r.FlowNodeID,
		Monogram:                       monogram,
		DisplayName:                    displayName,
		AccentToken:                    accentToken,
		Title:                          r.Title,
		Source:                         r.Source,
		TaskKind:                       r.TaskKind,
		Mode:                           r.Mode,
		UnattendedMode:                 r.UnattendedMode,
		WorktreePath:                   r.WorktreePath,
		GitBranch:                      r.GitBranch,
		RoleID:                         r.RoleID,
		EngineID:                       r.EngineID,
		ModelID:                        r.ModelID,
		Effort:                         r.Effort,
		BehaviorProfileID:              r.BehaviorProfileID,
		ACPSessionRef:                  r.ACPSessionRef,
		FrozenPrefixSHA256:             r.FrozenPrefixSHA256,
		AttentionState:                 r.AttentionState,
		AttentionSummary:               r.AttentionSummary,
		ExecutionLeaseID:               r.ExecutionLeaseID,
		ConsecutiveGateFailures:        r.ConsecutiveGateFailures,
		ReproEvidenceRef:               r.ReproEvidenceRef,
		TurnCount:                      r.TurnCount,
		ContextUsagePct:                r.ContextUsagePct,
		LastEventSeq:                   r.LastEventSeq,
		UpdatedAt:                      r.UpdatedAt,
		Pinned:                         isPinned,
		PinnedAt:                       pinnedAt,
		Archived:                       r.AttentionState == "archived",
		PlanSwarmReviewRounds:          r.PlanSwarmReviewRounds,
		ImplSwarmReviewRounds:          r.ImplSwarmReviewRounds,
		EffectivePlanSwarmReviewRounds: pol.PlanRounds,
		EffectiveImplSwarmReviewRounds: pol.ImplRounds,
	}
}

func (s *Server) toSessionView(r sessionRow, projects map[string]projectView) sessionView {
	var cur config.UserSettings
	if s != nil {
		cur, _ = s.CurrentSettings()
	} else {
		cur = config.DefaultUserSettings()
	}
	return toSessionViewWithSettings(r, projects, cur)
}

// sessionOrderByClause mirrors the sidebar/list total order: non-archived rows first, then
// pinned rows (newest pin first), then updated_at DESC, id ASC. Archived rows are never treated
// as pinned even if a stale pinned_at ever survived, and they always sort last.
const sessionOrderByClause = `ORDER BY CASE WHEN attention_state != 'archived' THEN 0 ELSE 1 END ASC, ` +
	`CASE WHEN attention_state != 'archived' AND pinned_at IS NOT NULL AND pinned_at > 0 THEN 0 ELSE 1 END ASC, ` +
	`CASE WHEN attention_state != 'archived' AND pinned_at IS NOT NULL AND pinned_at > 0 THEN pinned_at ELSE 0 END DESC, ` +
	`updated_at DESC, id ASC;`

// queryRunner is the read surface shared by *sql.DB (s.store.Reader()) and
// *sql.Tx so the session and event queries below can run either standalone or
// inside one read-only snapshot transaction.
type queryRunner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Server) queryAllSessions(ctx context.Context) ([]sessionRow, error) {
	return s.queryAllSessionsWith(ctx, s.store.Reader())
}

func (s *Server) queryAllSessionsWith(ctx context.Context, q queryRunner) ([]sessionRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+sessionSelectCols+` FROM sessions `+sessionOrderByClause,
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

func scanEventRows(rows *sql.Rows) ([]eventView, error) {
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

func (s *Server) hydrateAssistantText(ctx context.Context, summaryText string, payloadJSON *string, payloadBlobSHA *string) string {
	if payloadBlobSHA != nil {
		if sha := strings.TrimSpace(*payloadBlobSHA); sha != "" && s.blobs != nil {
			if _, data, err := s.readAttachmentBlob(ctx, sha); err == nil && len(data) > 0 {
				return string(data)
			} else if err != nil && !errors.Is(err, context.Canceled) {
				s.reportErr(err)
			}
		}
	}
	if payloadJSON != nil {
		if raw := strings.TrimSpace(*payloadJSON); raw != "" {
			var parsed struct {
				FullText string `json:"full_text"`
			}
			if jerr := json.Unmarshal([]byte(raw), &parsed); jerr == nil && parsed.FullText != "" {
				return parsed.FullText
			}
		}
	}
	return summaryText
}

func (s *Server) hydrateEventViews(ctx context.Context, events []eventView) {
	for i := range events {
		if events[i].Kind != "assistant_message" {
			continue
		}
		var payloadJSON, payloadBlobSHA *string
		if events[i].PayloadJSON != "" {
			pj := events[i].PayloadJSON
			payloadJSON = &pj
		}
		if events[i].PayloadBlobSHA256 != "" {
			sha := events[i].PayloadBlobSHA256
			payloadBlobSHA = &sha
		}
		events[i].SummaryText = s.hydrateAssistantText(ctx, events[i].SummaryText, payloadJSON, payloadBlobSHA)
	}
}

func (s *Server) queryEventsAfter(ctx context.Context, afterSeq int64, limit int) ([]eventView, error) {
	events, err := s.queryEventsAfterWith(ctx, s.store.Reader(), afterSeq, limit)
	if err != nil {
		return nil, err
	}
	s.hydrateEventViews(ctx, events)
	return events, nil
}

// queryEventsAfterWith runs the events delta query against q without hydrating
// assistant payload text. Hydration touches the reader pool for attachment
// lookups, so callers that hold a read-only snapshot transaction hydrate after
// that transaction is finished rather than borrowing a second connection.
func (s *Server) queryEventsAfterWith(ctx context.Context, q queryRunner, afterSeq int64, limit int) ([]eventView, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := q.QueryContext(ctx, `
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
	events, err := scanEventRows(rows)
	if err != nil {
		return nil, err
	}
	return events, nil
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
	events, err := scanEventRows(rows)
	if err != nil {
		return nil, err
	}
	s.hydrateEventViews(ctx, events)
	return events, nil
}

func (s *Server) querySessionEventsPage(ctx context.Context, sessionID string, afterSeq, beforeSeq int64, limit int) ([]eventView, bool, error) {
	if limit <= 0 {
		limit = 200
	}
	fetchLimit := limit + 1
	var rows *sql.Rows
	var err error
	reverse := false
	switch {
	case afterSeq > 0:
		rows, err = s.store.Reader().QueryContext(ctx, `
			SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
			FROM events
			WHERE session_id = ? AND seq > ?
			ORDER BY seq ASC
			LIMIT ?;`,
			sessionID, afterSeq, fetchLimit,
		)
	case beforeSeq > 0:
		reverse = true
		rows, err = s.store.Reader().QueryContext(ctx, `
			SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
			FROM events
			WHERE session_id = ? AND seq < ?
			ORDER BY seq DESC
			LIMIT ?;`,
			sessionID, beforeSeq, fetchLimit,
		)
	default:
		reverse = true
		rows, err = s.store.Reader().QueryContext(ctx, `
			SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at
			FROM events
			WHERE session_id = ?
			ORDER BY seq DESC
			LIMIT ?;`,
			sessionID, fetchLimit,
		)
	}
	if err != nil {
		return nil, false, err
	}
	events, err := scanEventRows(rows)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if len(events) > limit {
		hasMore = true
		events = events[:limit]
	}
	if reverse {
		slices.Reverse(events)
	}
	s.hydrateEventViews(ctx, events)
	return events, hasMore, nil
}

func (s *Server) readAttachmentBlob(ctx context.Context, sha string) (mimeType string, data []byte, err error) {
	if s.blobs == nil {
		return "", nil, errors.New("blob store not configured")
	}
	var compression, relPath string
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT mime_type, compression, storage_rel_path FROM attachments WHERE sha256 = ?;`,
		sha,
	).Scan(&mimeType, &compression, &relPath); err != nil {
		return "", nil, err
	}
	data, err = s.blobs.Get(relPath, compression)
	if err != nil {
		return "", nil, err
	}
	return mimeType, data, nil
}

func (s *Server) openAttachmentBlob(ctx context.Context, sha string) (mimeType string, rc io.ReadCloser, err error) {
	if s.blobs == nil {
		return "", nil, errors.New("blob store not configured")
	}
	var compression, relPath string
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT mime_type, compression, storage_rel_path FROM attachments WHERE sha256 = ?;`,
		sha,
	).Scan(&mimeType, &compression, &relPath); err != nil {
		return "", nil, err
	}
	rc, err = s.blobs.OpenReader(relPath, compression)
	if err != nil {
		return "", nil, err
	}
	return mimeType, rc, nil
}

func isFlowWorkerSessionRow(r sessionRow) bool {
	return r.Source == "flow" || (r.FlowNodeID != nil && strings.TrimSpace(*r.FlowNodeID) != "")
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

func (s *Server) queryArchiveSessions(ctx context.Context, projectFilter, userQuery string, excludeFlow bool) ([]sessionView, error) {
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
		if excludeFlow {
			where = append(where, "COALESCE(a.source, '') != 'flow'")
		}
		where = append(where, "COALESCE(a.source, '') != 'side_session'")
		sqlText = `
			SELECT DISTINCT a.id, a.source, a.model, a.title, a.project_tokens, a.updated_at
			FROM archived_sessions a
			JOIN archived_events_fts f ON f.session_id = a.id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY a.updated_at DESC
			LIMIT 200;`
	} else {
		whereClause := "WHERE COALESCE(source, '') != 'side_session'"
		if excludeFlow {
			whereClause = "WHERE COALESCE(source, '') NOT IN ('flow', 'side_session')"
		}
		sqlText = `
			SELECT id, source, model, title, project_tokens, updated_at
			FROM archived_sessions
			` + whereClause + `
			ORDER BY updated_at DESC
			LIMIT 200;`
	}

	rows, err := archPool.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("server: query archive pool: %w", err)
	}
	var out []sessionView
	curArchiveSettings, _ := s.CurrentSettings()
	// Archive rows carry no review-round overrides, but the archive view still resolves the
	// effective policy (project overrides by monogram + global settings) instead of reporting
	// global-only values.
	archiveProjects := map[string]projectView{}
	if projMap, _, perr := s.loadProjectMap(ctx); perr != nil {
		s.reportErr(perr)
	} else if len(projMap) > 0 {
		archiveProjects = projMap
	}
	archiveProjByMono := make(map[string]projectView, len(archiveProjects))
	if len(archiveProjects) > 0 {
		// Build the monogram index deterministically (sorted project IDs, first claim wins) and
		// never index an empty monogram or the General "GN" default, so a General archive row can
		// never accidentally inherit another project's review-round overrides.
		archiveProjIDs := make([]string, 0, len(archiveProjects))
		for pid := range archiveProjects {
			archiveProjIDs = append(archiveProjIDs, pid)
		}
		sort.Strings(archiveProjIDs)
		for _, pid := range archiveProjIDs {
			pv := archiveProjects[pid]
			mono := strings.TrimSpace(pv.Monogram)
			if mono == "" || mono == archiveGeneralMonogram {
				continue
			}
			if _, exists := archiveProjByMono[mono]; exists {
				continue
			}
			archiveProjByMono[mono] = pv
		}
	}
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
		mono := archiveGeneralMonogram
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
		var projPlan, projImpl *int
		if mono != archiveGeneralMonogram {
			if pv, ok := archiveProjByMono[mono]; ok {
				projPlan = pv.PlanSwarmReviewRounds
				projImpl = pv.ImplSwarmReviewRounds
			}
		}
		archivePol := config.ResolveSwarmReviewPolicy(curArchiveSettings, projPlan, projImpl, nil, nil)
		out = append(out, sessionView{
			ID:                             id,
			LinkedProjectIDs:               []string{},
			Monogram:                       mono,
			DisplayName:                    displayName,
			AccentToken:                    accent,
			Title:                          title,
			Source:                         source,
			ModelID:                        model,
			AttentionState:                 "archived",
			UpdatedAt:                      updatedAt,
			Archived:                       true,
			EffectivePlanSwarmReviewRounds: archivePol.PlanRounds,
			EffectiveImplSwarmReviewRounds: archivePol.ImplRounds,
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
		ORDER BY created_at DESC, id DESC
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
