package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// SessionRecord describes a new row to insert into sessions.
type SessionRecord struct {
	ID                string
	PrimaryProjectID  *string
	LinkedProjectIDs  []string
	ParentSessionID   *string
	ActiveFlowRunID   *string
	FlowNodeID        *string
	Title             string
	Source            string
	TaskKind          string
	Mode              string
	UnattendedMode    bool
	WorktreePath      string
	GitBranch         *string
	RoleID            string
	EngineID          string
	ModelID           string
	Effort            string
	BehaviorProfileID string
	AttentionState    string
	UpdatedAt         int64

	PlanSwarmReviewRounds *int
	ImplSwarmReviewRounds *int
}

// nullableSQLInt converts a nullable int override pointer into a driver value.
func nullableSQLInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// InsertSessionTx inserts a session row inside tx with schema-consistent defaults.
func (s *Store) InsertSessionTx(ctx context.Context, tx *sql.Tx, rec SessionRecord) error {
	linkedJSON := "[]"
	if len(rec.LinkedProjectIDs) > 0 {
		raw, err := json.Marshal(dedupLinkedProjects(rec.LinkedProjectIDs, rec.PrimaryProjectID))
		if err != nil {
			return fmt.Errorf("db: marshal session linked_project_ids: %w", err)
		}
		linkedJSON = string(raw)
	}
	taskKind := rec.TaskKind
	if taskKind == "" {
		taskKind = "general"
	}
	mode := rec.Mode
	if mode == "" {
		mode = "act"
	}
	roleID := rec.RoleID
	if roleID == "" {
		roleID = "implementer"
	}
	attention := rec.AttentionState
	if attention == "" {
		attention = "running"
	}
	unattended := 0
	if rec.UnattendedMode {
		unattended = 1
	}
	updatedAt := rec.UpdatedAt
	if updatedAt == 0 && s.clock != nil {
		updatedAt = s.clock.Now().Unix()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, parent_session_id,
			active_flow_run_id, flow_node_id, title, source, task_kind, mode,
			unattended_mode, worktree_path, git_branch, role_id, engine_id,
			model_id, effort, behavior_profile_id, attention_state, updated_at,
			plan_swarm_review_rounds, impl_swarm_review_rounds
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		rec.ID, rec.PrimaryProjectID, linkedJSON, rec.ParentSessionID,
		rec.ActiveFlowRunID, rec.FlowNodeID, rec.Title, rec.Source, taskKind, mode,
		unattended, rec.WorktreePath, rec.GitBranch, roleID, rec.EngineID,
		rec.ModelID, rec.Effort, rec.BehaviorProfileID, attention, updatedAt,
		nullableSQLInt(rec.PlanSwarmReviewRounds), nullableSQLInt(rec.ImplSwarmReviewRounds),
	); err != nil {
		return fmt.Errorf("db: insert session %s: %w", rec.ID, err)
	}
	if err := SyncSessionProjectTokensTx(ctx, tx, rec.ID); err != nil {
		return err
	}
	return nil
}

// ProjectTokensStringForSessionTx renders the space-separated "proj:<MONOGRAM>" token list of a
// session from session_project_tokens, primary project first. It returns "proj:GENERAL" when the
// session is projectless, matching the historical events_fts.project_tokens shape.
func ProjectTokensStringForSessionTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	if tx == nil {
		return "", errors.New("db: nil tx")
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT 'proj:' || spt.project_mono
		FROM session_project_tokens spt
		WHERE spt.session_id = ?
		ORDER BY spt.project_mono ASC;`, sessionID)
	if err != nil {
		return "", fmt.Errorf("db: query session_project_tokens for %s: %w", sessionID, err)
	}
	var tokens []string
	for rows.Next() {
		var tok string
		if serr := rows.Scan(&tok); serr != nil {
			return "", errors.Join(fmt.Errorf("db: scan session_project_token: %w", serr), rows.Close())
		}
		tokens = append(tokens, tok)
	}
	if rerr := rows.Err(); rerr != nil {
		return "", errors.Join(fmt.Errorf("db: iterate session_project_tokens: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return "", fmt.Errorf("db: close session_project_tokens rows: %w", cerr)
	}
	if len(tokens) == 0 {
		return GeneralProjectToken, nil
	}
	// Primary project monogram first, remaining linked monograms sorted for determinism.
	var primaryMono string
	perr := tx.QueryRowContext(ctx, `
		SELECT p.monogram
		FROM sessions s
		JOIN projects p ON p.id = s.primary_project_id
		WHERE s.id = ?;`, sessionID).Scan(&primaryMono)
	if perr != nil && !errors.Is(perr, sql.ErrNoRows) {
		return "", fmt.Errorf("db: query primary project monogram for %s: %w", sessionID, perr)
	}
	primaryTok := "proj:" + primaryMono
	ordered := make([]string, 0, len(tokens))
	if primaryMono != "" {
		for _, tok := range tokens {
			if tok == primaryTok {
				ordered = append(ordered, tok)
				break
			}
		}
	}
	for _, tok := range tokens {
		if tok != primaryTok {
			ordered = append(ordered, tok)
		}
	}
	return strings.Join(ordered, " "), nil
}

// SyncSessionProjectTokensTx recomputes and replaces the session_project_tokens rows of
// sessionID from sessions.primary_project_id, sessions.linked_project_ids, and projects.monogram.
// Project filters therefore never rewrite historical events_fts rows when a session is promoted
// or its linked projects change.
func SyncSessionProjectTokensTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if tx == nil {
		return errors.New("db: nil tx")
	}
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("db: empty session id for session_project_tokens")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_project_tokens WHERE session_id = ?;`, sessionID); err != nil {
		return fmt.Errorf("db: clear session_project_tokens for %s: %w", sessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
		SELECT s.id, COALESCE((SELECT p.monogram FROM projects p WHERE p.id = s.primary_project_id), 'GENERAL')
		FROM sessions s
		WHERE s.id = ?;`, sessionID); err != nil {
		return fmt.Errorf("db: insert primary session_project_tokens for %s: %w", sessionID, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
		SELECT s.id, p.monogram
		FROM sessions s
		JOIN json_each(CASE WHEN s.linked_project_ids IS NOT NULL
		                         AND json_valid(s.linked_project_ids)
		                         AND json_type(s.linked_project_ids) = 'array'
		                    THEN s.linked_project_ids ELSE '[]' END) j
		JOIN projects p ON p.id = j.value
		WHERE s.id = ?;`, sessionID); err != nil {
		return fmt.Errorf("db: insert linked session_project_tokens for %s: %w", sessionID, err)
	}
	return nil
}

// RebuildSessionProjectTokens recomputes every session_project_tokens row in one writer
// transaction. It is a repair helper for databases whose project links changed outside the
// regular write paths.
func (s *Store) RebuildSessionProjectTokens(ctx context.Context) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RebuildSessionProjectTokens tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if err := rebuildSessionProjectTokensTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RebuildSessionProjectTokens tx: %w", err)
	}
	return nil
}

// rebuildSessionProjectTokensTx clears and repopulates session_project_tokens from the
// sessions and projects tables inside tx.
func rebuildSessionProjectTokensTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_project_tokens;`); err != nil {
		return fmt.Errorf("db: clear session_project_tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
		SELECT s.id, COALESCE((SELECT p.monogram FROM projects p WHERE p.id = s.primary_project_id), 'GENERAL')
		FROM sessions s;`); err != nil {
		return fmt.Errorf("db: rebuild primary session_project_tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO session_project_tokens(session_id, project_mono)
		SELECT s.id, p.monogram
		FROM sessions s
		JOIN json_each(CASE WHEN s.linked_project_ids IS NOT NULL
		                         AND json_valid(s.linked_project_ids)
		                         AND json_type(s.linked_project_ids) = 'array'
		                    THEN s.linked_project_ids ELSE '[]' END) j
		JOIN projects p ON p.id = j.value;`); err != nil {
		return fmt.Errorf("db: rebuild linked session_project_tokens: %w", err)
	}
	return nil
}

// InsertSession inserts a session row in its own writer transaction.
func (s *Store) InsertSession(ctx context.Context, rec SessionRecord) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin InsertSession tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if err := s.InsertSessionTx(ctx, tx, rec); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit InsertSession tx: %w", err)
	}
	return nil
}

// PromoteSessionParams describes a project promotion or linked-project update.
type PromoteSessionParams struct {
	SessionID        string
	PrimaryProjectID *string
	LinkedProjectIDs []string
	WorktreePath     string
	GitBranch        *string
	SummaryText      string
	NowUnix          int64
}

func validateProjectTransition(curPtr, newPtr *string) error {
	switch {
	case curPtr == nil && newPtr != nil:
		// Allowed: NULL -> P promotion.
		return nil
	case curPtr == nil && newPtr == nil:
		// Allowed: update linked_project_ids on General session.
		return nil
	case curPtr != nil && newPtr != nil && *curPtr == *newPtr:
		// Allowed: update linked_project_ids on same project.
		return nil
	default:
		// Forbidden: P -> NULL or P1 -> P2.
		return fmt.Errorf("%w: cannot transition primary project", ErrInvalidProjectTransition)
	}
}

func dedupLinkedProjects(linked []string, primary *string) []string {
	out := make([]string, 0, len(linked))
	seen := make(map[string]bool, len(linked))
	for _, lid := range linked {
		if lid == "" || seen[lid] || (primary != nil && lid == *primary) {
			continue
		}
		seen[lid] = true
		out = append(out, lid)
	}
	return out
}

// PromoteSessionProjectTx atomically updates a session's primary_project_id (NULL->P only),
// linked_project_ids, worktree_path, git_branch, rewrites all historical events_fts project_tokens,
// and records a state_delta event. Filesystem worktree/scratch handling lives outside Layer 1.
func (s *Store) PromoteSessionProjectTx(ctx context.Context, p PromoteSessionParams) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin PromoteSessionProjectTx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var curPrimary sql.NullString
	var curLinked string
	var curAttention string
	var curWorktree string
	var curBranch sql.NullString
	var curTurnCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT primary_project_id, linked_project_ids, attention_state, worktree_path, git_branch, turn_count
		FROM sessions WHERE id = ?;`, p.SessionID,
	).Scan(&curPrimary, &curLinked, &curAttention, &curWorktree, &curBranch, &curTurnCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrSessionNotFound, p.SessionID)
		}
		return fmt.Errorf("db: query session for promote: %w", err)
	}

	if curAttention == "running" || curAttention == "waiting_exec" {
		return fmt.Errorf("%w: state=%s", ErrSessionBusyCannotPromote, curAttention)
	}

	var curPtr *string
	if curPrimary.Valid && curPrimary.String != "" {
		v := curPrimary.String
		curPtr = &v
	}
	var newPtr *string
	if p.PrimaryProjectID != nil && *p.PrimaryProjectID != "" {
		v := *p.PrimaryProjectID
		newPtr = &v
	}

	if err := validateProjectTransition(curPtr, newPtr); err != nil {
		return err
	}

	var newPrimary sql.NullString
	if newPtr != nil {
		newPrimary = sql.NullString{String: *newPtr, Valid: true}
	}
	dedupLinked := dedupLinkedProjects(p.LinkedProjectIDs, newPtr)
	linkedBytes, err := json.Marshal(dedupLinked)
	if err != nil {
		return fmt.Errorf("db: marshal linked_project_ids: %w", err)
	}
	linkedJSON := string(linkedBytes)

	newTokens, err := resolveProjectTokensTx(ctx, tx, newPrimary, linkedJSON)
	if err != nil {
		return err
	}

	newWorktree := curWorktree
	if p.WorktreePath != "" {
		newWorktree = p.WorktreePath
	}
	newBranch := curBranch
	if p.GitBranch != nil {
		newBranch = sql.NullString{String: *p.GitBranch, Valid: *p.GitBranch != ""}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET primary_project_id = ?, linked_project_ids = ?, worktree_path = ?, git_branch = ?, updated_at = ?
		WHERE id = ?;`,
		newPrimary, linkedJSON, newWorktree, newBranch, p.NowUnix, p.SessionID,
	); err != nil {
		return fmt.Errorf("db: update promoted session: %w", err)
	}

	// Project ownership lives in session_project_tokens, so historical events_fts rows never
	// need to be rewritten when a session is promoted or its linked projects change.
	if err := SyncSessionProjectTokensTx(ctx, tx, p.SessionID); err != nil {
		return err
	}

	summary := p.SummaryText
	if summary == "" {
		summary = "Session project updated: " + newTokens
	}
	if _, err := s.InsertEventTx(ctx, tx, EventRecord{
		SessionID:   p.SessionID,
		TurnSeq:     curTurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		CreatedAt:   p.NowUnix,
	}); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit PromoteSessionProjectTx: %w", err)
	}
	return nil
}

// ConsumeHandoffCard performs an atomic CAS transition pending -> answered for (sessionID, cardID)
// and resolves any matching unresolved outbox_notifications in the same transaction.
func (s *Store) ConsumeHandoffCard(ctx context.Context, sessionID, cardID string, nowUnix int64) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin ConsumeHandoffCard tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE handoff_cards
		SET status = 'answered', resolved_at = ?
		WHERE id = ? AND session_id = ? AND status = 'pending';`,
		nowUnix, cardID, sessionID,
	)
	if err != nil {
		return fmt.Errorf("db: update handoff_cards CAS: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: handoff CAS rows affected: %w", err)
	}
	if n == 0 {
		var status string
		qerr := tx.QueryRowContext(ctx,
			`SELECT status FROM handoff_cards WHERE id = ? AND session_id = ?;`,
			cardID, sessionID,
		).Scan(&status)
		if errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrHandoffNotFound, cardID)
		}
		if qerr != nil {
			return fmt.Errorf("db: inspect handoff_cards status: %w", qerr)
		}
		return fmt.Errorf("%w: status=%s", ErrHandoffAlreadyConsumed, status)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE outbox_notifications
		SET resolved_at = ?
		WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, "session:"+sessionID,
	); err != nil {
		return fmt.Errorf("db: resolve session outbox notifications: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit ConsumeHandoffCard tx: %w", err)
	}
	return nil
}

// DeleteSession deletes a session row relying on SQLite FK CASCADE, events_ad trigger, and SET NULL.
func (s *Store) DeleteSession(ctx context.Context, sessionID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteSession tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?;`, sessionID)
	if err != nil {
		return fmt.Errorf("db: delete session %s: %w", sessionID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete session rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteSession tx: %w", err)
	}
	return nil
}

// DeleteFlowNode clears sessions.flow_node_id references transactionally before deleting nodeID.
//
// Deprecated: flow_nodes is keyed by (run_id, id), so a bare nodeID is ambiguous across runs.
// Prefer DeleteFlowNodeForRun, which scopes both the session cleanup and the delete to one run.
func (s *Store) DeleteFlowNode(ctx context.Context, nodeID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteFlowNode tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET flow_node_id = NULL WHERE flow_node_id = ?;`, nodeID); err != nil {
		return fmt.Errorf("db: clear sessions.flow_node_id: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM flow_nodes WHERE id = ?;`, nodeID)
	if err != nil {
		return fmt.Errorf("db: delete flow_node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete flow_node rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteFlowNode tx: %w", err)
	}
	return nil
}

// DeleteFlowNodeForRun clears sessions.flow_node_id references for runID before deleting the
// (runID, nodeID) flow_nodes row. Sessions belonging to a different active_flow_run_id that
// happen to reference the same logical node id are left untouched, and an unattached session
// (active_flow_run_id IS NULL) is only cleared when no other run claims it as its worker session.
func (s *Store) DeleteFlowNodeForRun(ctx context.Context, runID, nodeID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteFlowNodeForRun tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET flow_node_id = NULL
		WHERE (flow_node_id = ?
		       AND (active_flow_run_id = ?
		            OR (active_flow_run_id IS NULL
		                AND NOT EXISTS (
		                    SELECT 1 FROM flow_nodes other
		                    WHERE other.run_id != ? AND other.worker_session_id = sessions.id
		                ))))
		   OR id IN (
			SELECT worker_session_id FROM flow_nodes
			WHERE run_id = ? AND id = ? AND worker_session_id IS NOT NULL
		   );`,
		nodeID, runID, runID, runID, nodeID,
	); err != nil {
		return fmt.Errorf("db: clear sessions.flow_node_id for run %s node %s: %w", runID, nodeID, err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID)
	if err != nil {
		return fmt.Errorf("db: delete flow_node %s/%s: %w", runID, nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete flow_node rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s/%s", ErrFlowNodeNotFound, runID, nodeID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteFlowNodeForRun tx: %w", err)
	}
	return nil
}

// DeleteFlowRun clears sessions.active_flow_run_id and sessions.flow_node_id references before deleting runID.
// Only sessions tied to runID (by active_flow_run_id, by worker_session_id, or by an unattached
// flow_node_id belonging to runID's nodes) are cleared, so other runs sharing the same logical
// node ids keep their flow_node_id. An unattached session (active_flow_run_id IS NULL) that
// another run still claims as its worker session is never cleared.
func (s *Store) DeleteFlowRun(ctx context.Context, runID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteFlowRun tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET active_flow_run_id = NULL, flow_node_id = NULL
		WHERE active_flow_run_id = ?
		   OR (active_flow_run_id IS NULL
		       AND flow_node_id IN (SELECT id FROM flow_nodes WHERE run_id = ?)
		       AND NOT EXISTS (
		           SELECT 1 FROM flow_nodes other
		           WHERE other.run_id != ? AND other.worker_session_id = sessions.id
		       ))
		   OR id IN (SELECT worker_session_id FROM flow_nodes WHERE run_id = ? AND worker_session_id IS NOT NULL);`,
		runID, runID, runID, runID,
	); err != nil {
		return fmt.Errorf("db: clear sessions flow refs: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM flow_runs WHERE id = ?;`, runID)
	if err != nil {
		return fmt.Errorf("db: delete flow_run %s: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete flow_run rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowRunNotFound, runID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteFlowRun tx: %w", err)
	}
	return nil
}

// FlowSessionRetentionSec is the default 3-day TTL (259200s) for inactive flow-created sessions.
const FlowSessionRetentionSec int64 = 3 * 86400

// ExpiredFlowSession identifies a purged flow-created session for post-commit cleanup.
type ExpiredFlowSession struct {
	ID               string
	PrimaryProjectID *string
	WorktreePath     string
}

// PurgeExpiredFlowSessions deletes inactive flow-created sessions (source='flow' or non-empty flow_node_id)
// whose updated_at <= nowUnix - retentionSec and that do not belong to any active (queued/running) flow_run,
// resolving their outbox_notifications in the same transaction.
// Normal user sessions (source != 'flow' and empty/NULL flow_node_id) are never matched, even when
// active_flow_run_id is populated.
func (s *Store) PurgeExpiredFlowSessions(ctx context.Context, nowUnix, retentionSec int64) (purged []ExpiredFlowSession, retErr error) {
	if retentionSec <= 0 {
		retentionSec = FlowSessionRetentionSec
	}
	cutoff := nowUnix - retentionSec

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("db: begin PurgeExpiredFlowSessions tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	rows, err := tx.QueryContext(ctx, `
		SELECT id, primary_project_id, COALESCE(worktree_path, '')
		FROM sessions
		WHERE (source = 'flow' OR (flow_node_id IS NOT NULL AND trim(flow_node_id) != ''))
		  AND attention_state NOT IN ('running', 'waiting_exec')
		  AND updated_at <= ?
		  AND (active_flow_run_id IS NULL OR NOT EXISTS (
			SELECT 1 FROM flow_runs r
			WHERE r.id = sessions.active_flow_run_id
			  AND r.status IN ('queued', 'running')
		  ))
		  AND NOT EXISTS (
			SELECT 1 FROM flow_nodes fn
			JOIN flow_runs r ON r.id = fn.run_id
			WHERE (fn.worker_session_id = sessions.id
			       OR (fn.id = sessions.flow_node_id
			           AND (sessions.active_flow_run_id IS NULL
			                OR fn.run_id = sessions.active_flow_run_id)))
			  AND r.status IN ('queued', 'running')
		  )
		ORDER BY id ASC;`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("db: query expired flow sessions: %w", err)
	}
	var candidates []ExpiredFlowSession
	for rows.Next() {
		var cand ExpiredFlowSession
		var primaryProj sql.NullString
		if serr := rows.Scan(&cand.ID, &primaryProj, &cand.WorktreePath); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan expired flow session: %w", serr), cerr)
		}
		if primaryProj.Valid && primaryProj.String != "" {
			v := primaryProj.String
			cand.PrimaryProjectID = &v
		}
		candidates = append(candidates, cand)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate expired flow sessions: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close expired flow session rows: %w", cerr)
	}

	for _, cand := range candidates {
		res, derr := tx.ExecContext(ctx, `
			DELETE FROM sessions
			WHERE id = ?
			  AND (source = 'flow' OR (flow_node_id IS NOT NULL AND trim(flow_node_id) != ''))
			  AND attention_state NOT IN ('running', 'waiting_exec')
			  AND updated_at <= ?
			  AND (active_flow_run_id IS NULL OR NOT EXISTS (
				SELECT 1 FROM flow_runs r
				WHERE r.id = sessions.active_flow_run_id
				  AND r.status IN ('queued', 'running')
			  ))
			  AND NOT EXISTS (
				SELECT 1 FROM flow_nodes fn
				JOIN flow_runs r ON r.id = fn.run_id
				WHERE (fn.worker_session_id = sessions.id
				       OR (fn.id = sessions.flow_node_id
				           AND (sessions.active_flow_run_id IS NULL
				                OR fn.run_id = sessions.active_flow_run_id)))
				  AND r.status IN ('queued', 'running')
			  );`,
			cand.ID, cutoff,
		)
		if derr != nil {
			return nil, fmt.Errorf("db: delete expired flow session %s: %w", cand.ID, derr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return nil, fmt.Errorf("db: expired flow session rows affected %s: %w", cand.ID, aerr)
		}
		if n != 1 {
			continue
		}
		if _, uerr := tx.ExecContext(ctx, `
			UPDATE outbox_notifications
			SET resolved_at = ?
			WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
			nowUnix, "session:"+cand.ID,
		); uerr != nil {
			return nil, fmt.Errorf("db: resolve outbox for expired flow session %s: %w", cand.ID, uerr)
		}
		purged = append(purged, cand)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db: commit PurgeExpiredFlowSessions tx: %w", err)
	}
	return purged, nil
}

// sessionAutoArchivedAtKey is the app_settings key holding a JSON map of
// session ID -> unix timestamp recording when AutoArchiveExpiredSessions flipped the
// session into attention_state='archived'.
//
// Auto-archiving deliberately preserves sessions.updated_at (activity timestamps stay
// truthful), so the archived-session purge cannot use updated_at alone as the retention
// anchor: a session that was idle for a long time and archived moments ago would look
// immediately expired. This ledger supplies the effective archive timestamp.
const sessionAutoArchivedAtKey = "session_auto_archived_at_v1"

// loadSessionAutoArchivedAtTx reads the auto-archive timestamp ledger inside tx.
// A missing row or an undecodable payload yields an empty map so a corrupt value can
// never wedge the auto-archive/purge janitors.
func loadSessionAutoArchivedAtTx(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	var raw string
	qerr := tx.QueryRowContext(ctx, `SELECT value_json FROM app_settings WHERE key = ?;`, sessionAutoArchivedAtKey).Scan(&raw)
	if errors.Is(qerr, sql.ErrNoRows) {
		return map[string]int64{}, nil
	}
	if qerr != nil {
		return nil, fmt.Errorf("db: load %s: %w", sessionAutoArchivedAtKey, qerr)
	}
	out := map[string]int64{}
	if uerr := json.Unmarshal([]byte(raw), &out); uerr != nil || out == nil {
		return map[string]int64{}, nil
	}
	return out, nil
}

// saveSessionAutoArchivedAtTx persists the auto-archive timestamp ledger inside tx,
// deleting the row when the ledger is empty.
func saveSessionAutoArchivedAtTx(ctx context.Context, tx *sql.Tx, nowUnix int64, ledger map[string]int64) error {
	if len(ledger) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?;`, sessionAutoArchivedAtKey); err != nil {
			return fmt.Errorf("db: clear %s: %w", sessionAutoArchivedAtKey, err)
		}
		return nil
	}
	payload, err := json.Marshal(ledger)
	if err != nil {
		return fmt.Errorf("db: marshal %s: %w", sessionAutoArchivedAtKey, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_settings(key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;`,
		sessionAutoArchivedAtKey, string(payload), nowUnix,
	); err != nil {
		return fmt.Errorf("db: save %s: %w", sessionAutoArchivedAtKey, err)
	}
	return nil
}

// archivedSessionIDSetTx returns the set of session IDs currently in attention_state='archived'.
func archivedSessionIDSetTx(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE attention_state = 'archived';`)
	if err != nil {
		return nil, fmt.Errorf("db: query archived session ids: %w", err)
	}
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan archived session id: %w", serr), cerr)
		}
		out[id] = true
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate archived session ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close archived session id rows: %w", cerr)
	}
	return out, nil
}

// reconcileAutoArchivedTimestampsTx builds the next auto-archive timestamp ledger inside tx:
// entries survive only for sessions that are still archived (pruning purged, deleted, and
// unarchived IDs), and every session archived in the current pass is stamped with nowUnix.
func reconcileAutoArchivedTimestampsTx(ctx context.Context, tx *sql.Tx, prev map[string]int64, archivedNow []string, nowUnix int64) (map[string]int64, error) {
	stillArchived, err := archivedSessionIDSetTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	next := make(map[string]int64, len(prev))
	for id, ts := range prev {
		if stillArchived[id] {
			next[id] = ts
		}
	}
	for _, id := range archivedNow {
		next[id] = nowUnix
	}
	return next, nil
}

// autoArchivedTimestampsEqual reports whether two auto-archive ledgers hold identical entries.
func autoArchivedTimestampsEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for id, ts := range a {
		other, ok := b[id]
		if !ok || other != ts {
			return false
		}
	}
	return true
}

// AutoArchiveExpiredSessions transitions non-flow, non-pinned idle sessions whose updated_at <= nowUnix - retentionSec
// (without pending prompt_queue items and without an active queued/running flow run via active_flow_run_id
// or origin_session_id) to attention_state='archived' without overwriting updated_at, resolving any open
// outbox_notifications for each archived session in the same transaction. The archive timestamp of every
// archived session is recorded in the app_settings "session_auto_archived_at_v1" ledger (pruning IDs that
// are no longer archived) so PurgeExpiredArchivedSessions can measure retention from the archive instant.
// When retentionSec <= 0, auto-archiving is disabled and it returns (nil, nil) with zero DB mutations.
// Pinned sessions (pinned_at IS NULL OR pinned_at <= 0 required) are always skipped so a pinned session
// is never silently archived and an archived+pinned row can never arise from automatic expiry.
func (s *Store) AutoArchiveExpiredSessions(ctx context.Context, nowUnix, retentionSec int64) (archived []string, retErr error) {
	if retentionSec <= 0 {
		return nil, nil
	}
	cutoff := nowUnix - retentionSec

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("db: begin AutoArchiveExpiredSessions tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	autoArchivedAt, err := loadSessionAutoArchivedAtTx(ctx, tx)
	if err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id
		FROM sessions
		WHERE source != 'flow'
		  AND (flow_node_id IS NULL OR trim(flow_node_id) = '')
		  AND attention_state = 'idle'
		  AND (pinned_at IS NULL OR pinned_at <= 0)
		  AND updated_at <= ?
		  AND NOT EXISTS (
			SELECT 1 FROM prompt_queue pq
			WHERE pq.session_id = sessions.id
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM flow_runs r
			WHERE (r.id = sessions.active_flow_run_id OR r.origin_session_id = sessions.id)
			  AND r.status IN ('queued', 'running')
		  )
		ORDER BY id ASC;`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("db: query expired idle sessions: %w", err)
	}
	var candidates []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan expired idle session: %w", serr), cerr)
		}
		candidates = append(candidates, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate expired idle sessions: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close expired idle session rows: %w", cerr)
	}

	for _, id := range candidates {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE sessions
			SET attention_state = 'archived'
			WHERE id = ?
			  AND source != 'flow'
			  AND (flow_node_id IS NULL OR trim(flow_node_id) = '')
			  AND attention_state = 'idle'
			  AND (pinned_at IS NULL OR pinned_at <= 0)
			  AND updated_at <= ?
			  AND NOT EXISTS (
				SELECT 1 FROM prompt_queue pq
				WHERE pq.session_id = sessions.id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM flow_runs r
				WHERE (r.id = sessions.active_flow_run_id OR r.origin_session_id = sessions.id)
				  AND r.status IN ('queued', 'running')
			  );`,
			id, cutoff,
		)
		if uerr != nil {
			return nil, fmt.Errorf("db: auto-archive session %s: %w", id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return nil, fmt.Errorf("db: auto-archive session rows affected %s: %w", id, aerr)
		}
		if n != 1 {
			continue
		}
		if _, oerr := tx.ExecContext(ctx, `
			UPDATE outbox_notifications
			SET resolved_at = ?
			WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
			nowUnix, "session:"+id,
		); oerr != nil {
			return nil, fmt.Errorf("db: resolve outbox for auto-archived session %s: %w", id, oerr)
		}
		archived = append(archived, id)
	}

	nextAutoArchived, err := reconcileAutoArchivedTimestampsTx(ctx, tx, autoArchivedAt, archived, nowUnix)
	if err != nil {
		return nil, err
	}
	if !autoArchivedTimestampsEqual(autoArchivedAt, nextAutoArchived) {
		if serr := saveSessionAutoArchivedAtTx(ctx, tx, nowUnix, nextAutoArchived); serr != nil {
			return nil, serr
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db: commit AutoArchiveExpiredSessions tx: %w", err)
	}
	return archived, nil
}

// PurgedArchivedSession identifies a deleted archived session for post-commit worktree,
// scratch, checkpoint ref, runtime dir, and worker cleanup.
type PurgedArchivedSession struct {
	ID               string
	PrimaryProjectID *string
	WorktreePath     string
	GitBranch        *string
	ACPSessionRef    *string
}

// archivedPurgeCandidate pairs a purgeable archived session row with its updated_at so the
// expiry decision can be made against the effective archive timestamp.
type archivedPurgeCandidate struct {
	PurgedArchivedSession
	updatedAt int64
}

// PurgeExpiredArchivedSessions transactionally deletes archived sessions whose effective
// archive timestamp (max(updated_at, auto-archived ledger stamp)) <= nowUnix - retentionSec
// and that have no pending prompt_queue items,
// no active (queued/running) flow runs (via active_flow_run_id or origin_session_id),
// and no active (queued/running/adjudicating/synthesizing) swarm runs, resolving open
// outbox_notifications in the same transaction.
// Purged, deleted, and unarchived session IDs are pruned from the auto-archived ledger in
// the same transaction.
// When retentionSec <= 0, auto-purging is disabled and it returns (nil, nil) with zero DB mutations.
func (s *Store) PurgeExpiredArchivedSessions(ctx context.Context, nowUnix, retentionSec int64) (purged []PurgedArchivedSession, retErr error) {
	if retentionSec <= 0 {
		return nil, nil
	}
	cutoff := nowUnix - retentionSec

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("db: begin PurgeExpiredArchivedSessions tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	autoArchivedAt, err := loadSessionAutoArchivedAtTx(ctx, tx)
	if err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, primary_project_id, COALESCE(worktree_path, ''), git_branch, acp_session_ref, updated_at
		FROM sessions
		WHERE attention_state = 'archived'
		  AND NOT EXISTS (
			SELECT 1 FROM prompt_queue pq
			WHERE pq.session_id = sessions.id
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM flow_runs r
			WHERE (r.id = sessions.active_flow_run_id OR r.origin_session_id = sessions.id)
			  AND r.status IN ('queued', 'running')
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM flow_nodes fn
			JOIN flow_runs r ON r.id = fn.run_id
			WHERE fn.worker_session_id = sessions.id
			  AND r.status IN ('queued', 'running')
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM swarm_runs sr
			WHERE sr.origin_session_id = sessions.id
			  AND sr.status IN ('queued', 'running', 'adjudicating', 'synthesizing')
			 )
			ORDER BY id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("db: query expired archived sessions: %w", err)
	}
	var candidates []archivedPurgeCandidate
	for rows.Next() {
		var cand archivedPurgeCandidate
		var primaryProj, gitBranch, acpRef sql.NullString
		if serr := rows.Scan(&cand.ID, &primaryProj, &cand.WorktreePath, &gitBranch, &acpRef, &cand.updatedAt); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan expired archived session: %w", serr), cerr)
		}
		// Auto-archiving preserves sessions.updated_at, so retention must be measured from the
		// later of updated_at and the recorded auto-archive stamp.
		effectiveArchivedAt := cand.updatedAt
		if autoTS, ok := autoArchivedAt[cand.ID]; ok && autoTS > effectiveArchivedAt {
			effectiveArchivedAt = autoTS
		}
		if effectiveArchivedAt > cutoff {
			continue
		}
		if primaryProj.Valid && primaryProj.String != "" {
			v := primaryProj.String
			cand.PrimaryProjectID = &v
		}
		if gitBranch.Valid && gitBranch.String != "" {
			v := gitBranch.String
			cand.GitBranch = &v
		}
		if acpRef.Valid && acpRef.String != "" {
			v := acpRef.String
			cand.ACPSessionRef = &v
		}
		candidates = append(candidates, cand)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate expired archived sessions: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close expired archived session rows: %w", cerr)
	}

	for _, cand := range candidates {
		res, derr := tx.ExecContext(ctx, `
			DELETE FROM sessions
			WHERE id = ?
			  AND attention_state = 'archived'
			  AND updated_at <= ?
			  AND NOT EXISTS (
				SELECT 1 FROM prompt_queue pq
				WHERE pq.session_id = sessions.id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM flow_runs r
				WHERE (r.id = sessions.active_flow_run_id OR r.origin_session_id = sessions.id)
				  AND r.status IN ('queued', 'running')
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM flow_nodes fn
				JOIN flow_runs r ON r.id = fn.run_id
				WHERE fn.worker_session_id = sessions.id
				  AND r.status IN ('queued', 'running')
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM swarm_runs sr
				WHERE sr.origin_session_id = sessions.id
				  AND sr.status IN ('queued', 'running', 'adjudicating', 'synthesizing')
			  );`,
			cand.ID, cutoff,
		)
		if derr != nil {
			return nil, fmt.Errorf("db: delete expired archived session %s: %w", cand.ID, derr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return nil, fmt.Errorf("db: expired archived session rows affected %s: %w", cand.ID, aerr)
		}
		if n != 1 {
			continue
		}
		if _, oerr := tx.ExecContext(ctx, `
			UPDATE outbox_notifications
			SET resolved_at = ?
			WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
			nowUnix, "session:"+cand.ID,
		); oerr != nil {
			return nil, fmt.Errorf("db: resolve outbox for expired archived session %s: %w", cand.ID, oerr)
		}
		purged = append(purged, cand.PurgedArchivedSession)
	}

	nextAutoArchived, err := reconcileAutoArchivedTimestampsTx(ctx, tx, autoArchivedAt, nil, nowUnix)
	if err != nil {
		return nil, err
	}
	if !autoArchivedTimestampsEqual(autoArchivedAt, nextAutoArchived) {
		if serr := saveSessionAutoArchivedAtTx(ctx, tx, nowUnix, nextAutoArchived); serr != nil {
			return nil, serr
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db: commit PurgeExpiredArchivedSessions tx: %w", err)
	}
	return purged, nil
}

// ListLiveSessionIDs returns the set of all session IDs currently persisted in core.db.
func (s *Store) ListLiveSessionIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT id FROM sessions;`)
	if err != nil {
		return nil, fmt.Errorf("db: list live session ids: %w", err)
	}
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan live session id: %w", serr), cerr)
		}
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			out[trimmed] = true
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate live session ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close live session id rows: %w", cerr)
	}
	return out, nil
}

// ListLiveWorktreePaths returns all non-empty worktree_path values currently referenced
// by sessions, flow_nodes, or swarm_runs.
func (s *Store) ListLiveWorktreePaths(ctx context.Context) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT DISTINCT worktree_path FROM sessions WHERE worktree_path != ''
		UNION
		SELECT DISTINCT worktree_path FROM flow_nodes WHERE worktree_path IS NOT NULL AND worktree_path != ''
		UNION
		SELECT DISTINCT worktree_path FROM swarm_runs WHERE worktree_path != '';`,
	)
	if err != nil {
		return nil, fmt.Errorf("db: list live worktree paths: %w", err)
	}
	var out []string
	for rows.Next() {
		var p string
		if serr := rows.Scan(&p); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan live worktree path: %w", serr), cerr)
		}
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate live worktree paths: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close live worktree path rows: %w", cerr)
	}
	return out, nil
}

// CountExecutedFlowNodes returns the number of flow_nodes in runID whose status indicates
// execution occurred ('done', 'failed', or 'infra_error') from the read-only pool.
// Queued, running, skipped, and canceled nodes are excluded.
func (s *Store) CountExecutedFlowNodes(ctx context.Context, runID string) (int, error) {
	id := strings.TrimSpace(runID)
	if id == "" {
		return 0, fmt.Errorf("%w: empty run_id", ErrFlowRunNotFound)
	}
	var count int
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM flow_nodes
		WHERE run_id = ?
		  AND status IN ('done', 'failed', 'infra_error');`,
		id,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("db: count executed flow nodes for run %s: %w", id, err)
	}
	return count, nil
}
