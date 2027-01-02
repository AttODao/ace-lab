package swarm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
)

const interruptedByRestartSummary = "interrupted by daemon restart"

// Store provides SQLite persistence for swarm_runs, swarm_members, and swarm_entries.
type Store struct {
	db    *db.Store
	clock config.Clock
}

// NewStore constructs a swarm persistence Store backed by s and clock.
func NewStore(s *db.Store, clock config.Clock) *Store {
	if clock == nil {
		clock = config.RealClock{}
	}
	return &Store{db: s, clock: clock}
}

func (s *Store) ensureDB() error {
	if s == nil || s.db == nil {
		return errors.New("swarm: store not configured")
	}
	return nil
}

func nullableStrPtr(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*p)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func nullableInt64Ptr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func normalizeMemberRow(runID string, m MemberRow) (MemberRow, error) {
	if strings.TrimSpace(m.RunID) == "" {
		m.RunID = runID
	} else if runID != "" && m.RunID != runID {
		return MemberRow{}, fmt.Errorf("%w: member %q run_id %q does not match %q", ErrSwarmInvalidSpec, m.MemberID, m.RunID, runID)
	}
	m.RunID = strings.TrimSpace(m.RunID)
	m.MemberID = strings.TrimSpace(m.MemberID)
	if m.RunID == "" || m.MemberID == "" {
		return MemberRow{}, fmt.Errorf("%w: member run_id and member_id are required", ErrSwarmInvalidSpec)
	}
	if strings.TrimSpace(m.RoleKind) == "" {
		m.RoleKind = RoleLens
	}
	if strings.TrimSpace(m.Status) == "" {
		m.Status = MemberQueued
	}
	if strings.TrimSpace(m.Phase) == "" {
		m.Phase = "phase1"
	}
	if strings.TrimSpace(m.SpilledBlobHashesJSON) == "" {
		m.SpilledBlobHashesJSON = "[]"
	}
	return m, nil
}

func insertMemberExec(ctx context.Context, exec sqlExecer, m MemberRow) error {
	_, err := exec.ExecContext(ctx, `
		INSERT INTO swarm_members(
			run_id, member_id, title, role_kind, engine_id, model_id, effort,
			behavior_profile_id, prompt_focus, status, phase, tool_calls,
			input_tokens, cached_input_tokens, output_tokens, est_cost_usd,
			summary_text, error_summary, spilled_blob_hashes_json, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		m.RunID, m.MemberID, m.Title, m.RoleKind, m.EngineID, m.ModelID, m.Effort,
		m.BehaviorProfileID, m.PromptFocus, m.Status, m.Phase, m.ToolCalls,
		m.InputTokens, m.CachedInputTokens, m.OutputTokens, m.EstCostUSD,
		m.SummaryText, m.ErrorSummary, m.SpilledBlobHashesJSON,
		nullableInt64Ptr(m.StartedAt), nullableInt64Ptr(m.FinishedAt),
	)
	if err != nil {
		return fmt.Errorf("swarm: insert member %s/%s: %w", m.RunID, m.MemberID, err)
	}
	return nil
}

// CreateRun transactionally inserts a swarm_runs record and its initial swarm_members rows.
func (s *Store) CreateRun(ctx context.Context, run RunRow, members []MemberRow) (retErr error) {
	if err := s.ensureDB(); err != nil {
		return err
	}
	run.ID = strings.TrimSpace(run.ID)
	if run.ID == "" || strings.TrimSpace(run.Kind) == "" || strings.TrimSpace(run.Goal) == "" {
		return fmt.Errorf("%w: run id, kind, and goal are required", ErrSwarmInvalidSpec)
	}
	if strings.TrimSpace(run.IsolationMode) == "" {
		run.IsolationMode = IsolationBlind
	}
	if strings.TrimSpace(run.Status) == "" {
		run.Status = StatusQueued
	}
	if strings.TrimSpace(run.DigestJSON) == "" {
		run.DigestJSON = "{}"
	}
	if run.CreatedAt <= 0 {
		run.CreatedAt = s.clock.Now().Unix()
	}

	normMembers := make([]MemberRow, len(members))
	for i, m := range members {
		nm, err := normalizeMemberRow(run.ID, m)
		if err != nil {
			return err
		}
		normMembers[i] = nm
	}

	tx, err := s.db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("swarm: begin CreateRun tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("swarm: rollback CreateRun tx: %w", rerr))
			}
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO swarm_runs(
			id, origin_session_id, primary_project_id, kind, preset, isolation_mode,
			title, goal, worktree_path, base_head_sha, diff_ref, status,
			quorum, max_cost_usd, est_cost_usd, anchor_adjudicated, digest_json,
			error_summary, created_at, started_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		run.ID, nullableStrPtr(run.OriginSessionID), nullableStrPtr(run.PrimaryProjectID),
		run.Kind, run.Preset, run.IsolationMode, run.Title, run.Goal,
		run.WorktreePath, run.BaseHeadSHA, run.DiffRef, run.Status,
		run.Quorum, run.MaxCostUSD, run.EstCostUSD, boolToInt(run.AnchorAdjudicated),
		run.DigestJSON, run.ErrorSummary, run.CreatedAt,
		nullableInt64Ptr(run.StartedAt), nullableInt64Ptr(run.FinishedAt),
	); err != nil {
		return fmt.Errorf("swarm: insert run %s: %w", run.ID, err)
	}

	for _, nm := range normMembers {
		if err := insertMemberExec(ctx, tx, nm); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("swarm: commit CreateRun tx: %w", err)
	}
	committed = true
	return nil
}

// InsertMember inserts a single swarm_members row for an existing swarm run.
func (s *Store) InsertMember(ctx context.Context, m MemberRow) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	nm, err := normalizeMemberRow("", m)
	if err != nil {
		return err
	}
	return insertMemberExec(ctx, s.db.Writer(), nm)
}

// GetRun returns the full SwarmRunInfo snapshot including all members and optional board entries.
// Returns ErrSwarmNotFound when runID does not exist.
func (s *Store) GetRun(ctx context.Context, runID string, includeEntries bool, sinceSeq int64, limit int) (mcp.SwarmRunInfo, error) {
	if err := s.ensureDB(); err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	var (
		info       mcp.SwarmRunInfo
		originSID  sql.NullString
		primaryPID sql.NullString
		anchorAdj  int
		digestJSON string
		startedAt  sql.NullInt64
		finishedAt sql.NullInt64
	)
	err := s.db.Reader().QueryRowContext(ctx, `
		SELECT id, origin_session_id, primary_project_id, kind, preset, isolation_mode,
		       title, goal, worktree_path, base_head_sha, diff_ref, status,
		       quorum, max_cost_usd, est_cost_usd, anchor_adjudicated, digest_json,
		       error_summary, created_at, started_at, finished_at
		FROM swarm_runs
		WHERE id = ?;`,
		runID,
	).Scan(
		&info.ID, &originSID, &primaryPID, &info.Kind, &info.Preset, &info.IsolationMode,
		&info.Title, &info.Goal, &info.WorktreePath, &info.BaseHeadSHA, &info.DiffRef, &info.Status,
		&info.Quorum, &info.MaxCostUSD, &info.EstCostUSD, &anchorAdj, &digestJSON,
		&info.ErrorSummary, &info.CreatedAt, &startedAt, &finishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: %s", ErrSwarmNotFound, runID)
	}
	if err != nil {
		return mcp.SwarmRunInfo{}, fmt.Errorf("swarm: query run %s: %w", runID, err)
	}
	if originSID.Valid && strings.TrimSpace(originSID.String) != "" {
		v := originSID.String
		info.OriginSessionID = &v
	}
	if primaryPID.Valid && strings.TrimSpace(primaryPID.String) != "" {
		v := primaryPID.String
		info.PrimaryProjectID = &v
	}
	info.AnchorAdjudicated = anchorAdj != 0
	if trimmedDigest := strings.TrimSpace(digestJSON); trimmedDigest != "" && trimmedDigest != "{}" && json.Valid([]byte(trimmedDigest)) {
		info.Digest = json.RawMessage(trimmedDigest)
	}
	if startedAt.Valid {
		v := startedAt.Int64
		info.StartedAt = &v
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		info.FinishedAt = &v
	}

	rows, err := s.db.Reader().QueryContext(ctx, `
		SELECT member_id, title, role_kind, engine_id, model_id, effort, prompt_focus,
		       status, phase, tool_calls, input_tokens, cached_input_tokens, output_tokens,
		       est_cost_usd, summary_text, error_summary, started_at, finished_at
		FROM swarm_members
		WHERE run_id = ?
		ORDER BY CASE WHEN role_kind = 'anchor' THEN 1 ELSE 0 END ASC, member_id ASC;`,
		runID,
	)
	if err != nil {
		return mcp.SwarmRunInfo{}, fmt.Errorf("swarm: query members for %s: %w", runID, err)
	}
	info.Members = make([]mcp.SwarmMemberInfo, 0)
	for rows.Next() {
		var (
			m     mcp.SwarmMemberInfo
			mStAt sql.NullInt64
			mFnAt sql.NullInt64
		)
		if serr := rows.Scan(
			&m.MemberID, &m.Title, &m.RoleKind, &m.EngineID, &m.ModelID, &m.Effort, &m.PromptFocus,
			&m.Status, &m.Phase, &m.ToolCalls, &m.InputTokens, &m.CachedInputTokens, &m.OutputTokens,
			&m.EstCostUSD, &m.SummaryText, &m.ErrorSummary, &mStAt, &mFnAt,
		); serr != nil {
			cerr := rows.Close()
			return mcp.SwarmRunInfo{}, errors.Join(fmt.Errorf("swarm: scan member for %s: %w", runID, serr), cerr)
		}
		if mStAt.Valid {
			v := mStAt.Int64
			m.StartedAt = &v
		}
		if mFnAt.Valid {
			v := mFnAt.Int64
			m.FinishedAt = &v
		}
		info.Members = append(info.Members, m)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return mcp.SwarmRunInfo{}, errors.Join(fmt.Errorf("swarm: iterate members for %s: %w", runID, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return mcp.SwarmRunInfo{}, fmt.Errorf("swarm: close member rows for %s: %w", runID, cerr)
	}

	if includeEntries {
		entries, _, err := s.ListEntries(ctx, runID, sinceSeq, limit)
		if err != nil {
			return mcp.SwarmRunInfo{}, err
		}
		info.Entries = entries
	}
	return info, nil
}

// ListRuns returns summarized swarm runs ordered newest-first, optionally filtered by active status and origin session.
func (s *Store) ListRuns(ctx context.Context, activeOnly bool, originSessionID string, limit int) ([]mcp.SwarmRunSummary, error) {
	if err := s.ensureDB(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = mcp.DefaultSwarmBoardLimit
	}
	var (
		conds []string
		args  []any
	)
	if activeOnly {
		conds = append(conds, "r.status IN ('queued','running','adjudicating','synthesizing')")
	}
	if orig := strings.TrimSpace(originSessionID); orig != "" {
		conds = append(conds, "r.origin_session_id = ?")
		args = append(args, orig)
	}

	var q strings.Builder
	q.WriteString(`
		SELECT r.id, r.origin_session_id, r.primary_project_id, r.worktree_path, r.kind, r.preset,
		       r.isolation_mode, r.title, r.status,
		       (SELECT COUNT(*) FROM swarm_members m WHERE m.run_id = r.id) AS member_count,
		       (SELECT COUNT(*) FROM swarm_members m WHERE m.run_id = r.id AND m.status = 'done') AS done_count,
		       r.est_cost_usd, r.anchor_adjudicated, r.created_at, r.finished_at
		FROM swarm_runs r`)
	if len(conds) > 0 {
		q.WriteString(" WHERE ")
		q.WriteString(strings.Join(conds, " AND "))
	}
	q.WriteString(" ORDER BY r.created_at DESC, r.id DESC LIMIT ?;")
	args = append(args, limit)

	rows, err := s.db.Reader().QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("swarm: list runs: %w", err)
	}
	out := make([]mcp.SwarmRunSummary, 0)
	for rows.Next() {
		var (
			sum        mcp.SwarmRunSummary
			originSID  sql.NullString
			primaryPID sql.NullString
			anchorAdj  int
			finishedAt sql.NullInt64
		)
		if serr := rows.Scan(
			&sum.ID, &originSID, &primaryPID, &sum.WorktreePath, &sum.Kind, &sum.Preset,
			&sum.IsolationMode, &sum.Title, &sum.Status,
			&sum.MemberCount, &sum.DoneCount,
			&sum.EstCostUSD, &anchorAdj, &sum.CreatedAt, &finishedAt,
		); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("swarm: scan run summary: %w", serr), cerr)
		}
		if originSID.Valid && strings.TrimSpace(originSID.String) != "" {
			v := originSID.String
			sum.OriginSessionID = &v
		}
		if primaryPID.Valid && strings.TrimSpace(primaryPID.String) != "" {
			v := primaryPID.String
			sum.PrimaryProjectID = &v
		}
		sum.AnchorAdjudicated = anchorAdj != 0
		if finishedAt.Valid {
			v := finishedAt.Int64
			sum.FinishedAt = &v
		}
		out = append(out, sum)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("swarm: iterate run summaries: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("swarm: close run summary rows: %w", cerr)
	}
	return out, nil
}

// UpdateRunStatus updates a swarm run's status, error summary, and optional start/finish timestamps.
func (s *Store) UpdateRunStatus(ctx context.Context, runID, status, errSummary string, startedAt, finishedAt *int64) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	res, err := s.db.Writer().ExecContext(ctx, `
		UPDATE swarm_runs
		SET status = ?,
		    error_summary = ?,
		    started_at = COALESCE(?, started_at),
		    finished_at = COALESCE(?, finished_at)
		WHERE id = ?;`,
		status, errSummary, nullableInt64Ptr(startedAt), nullableInt64Ptr(finishedAt), runID,
	)
	if err != nil {
		return fmt.Errorf("swarm: update run status %s: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("swarm: update run status rows affected %s: %w", runID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSwarmNotFound, runID)
	}
	return nil
}

// UpdateRunFinal writes the terminal status, cost, anchor adjudication flag, digest JSON,
// error summary, and completion timestamp for a swarm run.
func (s *Store) UpdateRunFinal(ctx context.Context, runID, status string, estCostUSD float64, anchorAdjudicated bool, digestJSON, errSummary string, finishedAt int64) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	if strings.TrimSpace(digestJSON) == "" {
		digestJSON = "{}"
	}
	if finishedAt <= 0 {
		finishedAt = s.clock.Now().Unix()
	}
	res, err := s.db.Writer().ExecContext(ctx, `
		UPDATE swarm_runs
		SET status = ?,
		    est_cost_usd = ?,
		    anchor_adjudicated = ?,
		    digest_json = ?,
		    error_summary = ?,
		    finished_at = ?
		WHERE id = ?;`,
		status, estCostUSD, boolToInt(anchorAdjudicated), digestJSON, errSummary, finishedAt, runID,
	)
	if err != nil {
		return fmt.Errorf("swarm: update run final %s: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("swarm: update run final rows affected %s: %w", runID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSwarmNotFound, runID)
	}
	return nil
}

// UpdateMemberProgress updates live and terminal progress fields for a single swarm member
// without clobbering spilled_blob_hashes_json or immutable member identity fields.
func (s *Store) UpdateMemberProgress(ctx context.Context, runID, memberID string, m MemberRow) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	phase := strings.TrimSpace(m.Phase)
	res, err := s.db.Writer().ExecContext(ctx, `
		UPDATE swarm_members
		SET status = ?,
		    phase = CASE WHEN ? <> '' THEN ? ELSE phase END,
		    tool_calls = ?,
		    input_tokens = ?,
		    cached_input_tokens = ?,
		    output_tokens = ?,
		    est_cost_usd = ?,
		    summary_text = ?,
		    error_summary = ?,
		    started_at = COALESCE(?, started_at),
		    finished_at = COALESCE(?, finished_at)
		WHERE run_id = ? AND member_id = ?;`,
		m.Status, phase, phase, m.ToolCalls,
		m.InputTokens, m.CachedInputTokens, m.OutputTokens, m.EstCostUSD,
		m.SummaryText, m.ErrorSummary,
		nullableInt64Ptr(m.StartedAt), nullableInt64Ptr(m.FinishedAt),
		runID, memberID,
	)
	if err != nil {
		return fmt.Errorf("swarm: update member progress %s/%s: %w", runID, memberID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("swarm: update member progress rows affected %s/%s: %w", runID, memberID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s/%s", ErrSwarmMemberNotFound, runID, memberID)
	}
	return nil
}

// AppendMemberSpilledBlob validates sha256 via blobs.NormalizeSHA256Hex and appends the
// deduplicated canonical bare 64-hex hash to swarm_members.spilled_blob_hashes_json in a writer tx.
func (s *Store) AppendMemberSpilledBlob(ctx context.Context, runID, memberID, sha256 string) (retErr error) {
	if err := s.ensureDB(); err != nil {
		return err
	}
	normHex, err := blobs.NormalizeSHA256Hex(sha256)
	if err != nil {
		return fmt.Errorf("swarm: invalid spilled blob sha256: %w", err)
	}

	tx, err := s.db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("swarm: begin AppendMemberSpilledBlob tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("swarm: rollback AppendMemberSpilledBlob tx: %w", rerr))
			}
		}
	}()

	var rawJSON string
	var memberStartedAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT spilled_blob_hashes_json, COALESCE(started_at, 0) FROM swarm_members WHERE run_id = ? AND member_id = ?;`,
		runID, memberID,
	).Scan(&rawJSON, &memberStartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s/%s", ErrSwarmMemberNotFound, runID, memberID)
	}
	if err != nil {
		return fmt.Errorf("swarm: read spilled_blob_hashes_json %s/%s: %w", runID, memberID, err)
	}

	var hashes []string
	if trimmed := strings.TrimSpace(rawJSON); trimmed != "" {
		if jerr := json.Unmarshal([]byte(trimmed), &hashes); jerr != nil {
			return fmt.Errorf("swarm: decode spilled_blob_hashes_json %s/%s: %w", runID, memberID, jerr)
		}
	}
	if !slices.Contains(hashes, normHex) {
		hashes = append(hashes, normHex)
		encoded, merr := json.Marshal(hashes)
		if merr != nil {
			return fmt.Errorf("swarm: encode spilled_blob_hashes_json %s/%s: %w", runID, memberID, merr)
		}
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE swarm_members SET spilled_blob_hashes_json = ? WHERE run_id = ? AND member_id = ?;`,
			string(encoded), runID, memberID,
		); uerr != nil {
			return fmt.Errorf("swarm: update spilled_blob_hashes_json %s/%s: %w", runID, memberID, uerr)
		}
		// The swarm_members_blob_refs_au trigger already rewrites the ledger for the JSON array,
		// and this explicit sync keeps blob_refs authoritative inside the same transaction.
		if serr := db.SyncBlobRefsTx(ctx, tx, db.BlobRefOwnerSwarmMember, runID+"#"+memberID, []string{string(encoded)}, memberStartedAt); serr != nil {
			return serr
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("swarm: commit AppendMemberSpilledBlob tx: %w", err)
	}
	committed = true
	return nil
}

// InsertEntry persists a structured swarm_entries board record and returns the stored entry with its assigned seq.
func (s *Store) InsertEntry(ctx context.Context, e mcp.SwarmEntryInput, verificationStatus string, createdAt int64) (mcp.SwarmBoardEntry, error) {
	if err := s.ensureDB(); err != nil {
		return mcp.SwarmBoardEntry{}, err
	}
	runID := strings.TrimSpace(e.RunID)
	memberID := strings.TrimSpace(e.MemberID)
	entryKind := strings.TrimSpace(e.EntryKind)
	if runID == "" || memberID == "" || entryKind == "" {
		return mcp.SwarmBoardEntry{}, fmt.Errorf("%w: entry run_id, member_id, and entry_kind are required", ErrSwarmInvalidSpec)
	}
	confidence := strings.TrimSpace(e.Confidence)
	if confidence == "" {
		confidence = "medium"
	}
	verStatus := strings.TrimSpace(verificationStatus)
	if verStatus == "" {
		verStatus = VerifyUnverified
	}
	var payloadBlob sql.NullString
	if rawSHA := strings.TrimSpace(e.PayloadBlobSHA256); rawSHA != "" {
		normHex, err := blobs.NormalizeSHA256Hex(rawSHA)
		if err != nil {
			return mcp.SwarmBoardEntry{}, fmt.Errorf("%w: payload_blob_sha256: %w", ErrSwarmInvalidSpec, err)
		}
		payloadBlob = sql.NullString{String: normHex, Valid: true}
	}
	if createdAt <= 0 {
		createdAt = s.clock.Now().Unix()
	}

	res, err := s.db.Writer().ExecContext(ctx, `
		INSERT INTO swarm_entries(
			run_id, member_id, entry_kind, severity, category, file_path,
			line_start, line_end, symbol, title, detail, evidence_snippet,
			suggested_fix, confidence, verification_status, payload_blob_sha256, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		runID, memberID, entryKind, e.Severity, e.Category, e.FilePath,
		e.LineStart, e.LineEnd, e.Symbol, e.Title, e.Detail, e.EvidenceSnippet,
		e.SuggestedFix, confidence, verStatus, payloadBlob, createdAt,
	)
	if err != nil {
		return mcp.SwarmBoardEntry{}, fmt.Errorf("swarm: insert entry for %s/%s: %w", runID, memberID, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return mcp.SwarmBoardEntry{}, fmt.Errorf("swarm: last insert id for %s/%s: %w", runID, memberID, err)
	}

	return mcp.SwarmBoardEntry{
		Seq:                seq,
		RunID:              runID,
		MemberID:           memberID,
		EntryKind:          entryKind,
		Severity:           e.Severity,
		Category:           e.Category,
		FilePath:           e.FilePath,
		LineStart:          e.LineStart,
		LineEnd:            e.LineEnd,
		Symbol:             e.Symbol,
		Title:              e.Title,
		Detail:             e.Detail,
		EvidenceSnippet:    e.EvidenceSnippet,
		SuggestedFix:       e.SuggestedFix,
		Confidence:         confidence,
		VerificationStatus: verStatus,
		CreatedAt:          createdAt,
	}, nil
}

// ListEntries returns swarm_entries for runID with seq > sinceSeq ordered ascending,
// along with the next pagination cursor (the max returned seq, or sinceSeq when empty).
func (s *Store) ListEntries(ctx context.Context, runID string, sinceSeq int64, limit int) ([]mcp.SwarmBoardEntry, int64, error) {
	if err := s.ensureDB(); err != nil {
		return nil, 0, err
	}
	if sinceSeq < 0 {
		sinceSeq = 0
	}
	if limit <= 0 {
		limit = mcp.DefaultSwarmBoardLimit
	}

	rows, err := s.db.Reader().QueryContext(ctx, `
		SELECT seq, run_id, member_id, entry_kind, severity, category, file_path,
		       line_start, line_end, symbol, title, detail, evidence_snippet,
		       suggested_fix, confidence, verification_status, created_at
		FROM swarm_entries
		WHERE run_id = ? AND seq > ?
		ORDER BY seq ASC
		LIMIT ?;`,
		runID, sinceSeq, limit,
	)
	if err != nil {
		return nil, sinceSeq, fmt.Errorf("swarm: list entries for %s: %w", runID, err)
	}
	entries := make([]mcp.SwarmBoardEntry, 0)
	nextSeq := sinceSeq
	for rows.Next() {
		var e mcp.SwarmBoardEntry
		if serr := rows.Scan(
			&e.Seq, &e.RunID, &e.MemberID, &e.EntryKind, &e.Severity, &e.Category, &e.FilePath,
			&e.LineStart, &e.LineEnd, &e.Symbol, &e.Title, &e.Detail, &e.EvidenceSnippet,
			&e.SuggestedFix, &e.Confidence, &e.VerificationStatus, &e.CreatedAt,
		); serr != nil {
			cerr := rows.Close()
			return nil, sinceSeq, errors.Join(fmt.Errorf("swarm: scan entry for %s: %w", runID, serr), cerr)
		}
		if e.Seq > nextSeq {
			nextSeq = e.Seq
		}
		entries = append(entries, e)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, sinceSeq, errors.Join(fmt.Errorf("swarm: iterate entries for %s: %w", runID, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, sinceSeq, fmt.Errorf("swarm: close entry rows for %s: %w", runID, cerr)
	}
	return entries, nextSeq, nil
}

// UpdateEntryVerification updates verification_status on a single swarm_entries row.
func (s *Store) UpdateEntryVerification(ctx context.Context, seq int64, status string) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	res, err := s.db.Writer().ExecContext(ctx,
		`UPDATE swarm_entries SET verification_status = ? WHERE seq = ?;`,
		status, seq,
	)
	if err != nil {
		return fmt.Errorf("swarm: update entry verification seq %d: %w", seq, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("swarm: update entry verification rows affected seq %d: %w", seq, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: entry seq %d", ErrSwarmNotFound, seq)
	}
	return nil
}

// DeleteRun deletes a swarm run (cascading to swarm_members and swarm_entries).
// Returns ErrSwarmNotFound when no matching run exists.
func (s *Store) DeleteRun(ctx context.Context, runID string) error {
	if err := s.ensureDB(); err != nil {
		return err
	}
	res, err := s.db.Writer().ExecContext(ctx, `DELETE FROM swarm_runs WHERE id = ?;`, runID)
	if err != nil {
		return fmt.Errorf("swarm: delete run %s: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("swarm: delete run rows affected %s: %w", runID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSwarmNotFound, runID)
	}
	return nil
}

// RecoverInterrupted marks all non-terminal swarm_runs and swarm_members as failed
// with "interrupted by daemon restart" and returns the number of recovered runs.
func (s *Store) RecoverInterrupted(ctx context.Context, nowUnix int64) (recovered int, retErr error) {
	if err := s.ensureDB(); err != nil {
		return 0, err
	}
	if nowUnix <= 0 {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("swarm: begin RecoverInterrupted tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("swarm: rollback RecoverInterrupted tx: %w", rerr))
			}
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		UPDATE swarm_members
		SET status = ?,
		    error_summary = ?,
		    finished_at = COALESCE(finished_at, ?)
		WHERE status IN (?, ?, ?);`,
		MemberFailed, interruptedByRestartSummary, nowUnix,
		MemberQueued, MemberRunning, MemberAdjudicating,
	); err != nil {
		return 0, fmt.Errorf("swarm: recover interrupted members: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE swarm_runs
		SET status = ?,
		    error_summary = ?,
		    finished_at = COALESCE(finished_at, ?)
		WHERE status IN (?, ?, ?, ?);`,
		StatusFailed, interruptedByRestartSummary, nowUnix,
		StatusQueued, StatusRunning, StatusAdjudicating, StatusSynthesizing,
	)
	if err != nil {
		return 0, fmt.Errorf("swarm: recover interrupted runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("swarm: recover interrupted runs affected: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("swarm: commit RecoverInterrupted tx: %w", err)
	}
	committed = true
	return int(n), nil
}

// PruneExpiredRuns deletes terminal swarm_runs whose COALESCE(finished_at, created_at) < cutoffUnix.
func (s *Store) PruneExpiredRuns(ctx context.Context, cutoffUnix int64) (int64, error) {
	if err := s.ensureDB(); err != nil {
		return 0, err
	}
	res, err := s.db.Writer().ExecContext(ctx, `
		DELETE FROM swarm_runs
		WHERE status IN (?, ?, ?, ?)
		  AND COALESCE(finished_at, created_at) < ?;`,
		StatusDone, StatusPartialDone, StatusFailed, StatusCanceled, cutoffUnix,
	)
	if err != nil {
		return 0, fmt.Errorf("swarm: prune expired runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("swarm: prune expired runs affected: %w", err)
	}
	return n, nil
}

// PruneExcessRuns deletes terminal swarm_runs beyond the newest keepCount terminal runs
// (ordered by COALESCE(finished_at, created_at) DESC, created_at DESC, id DESC).
// Active runs are never deleted and do not consume slots in keepCount; foreign-key
// ON DELETE CASCADE cleans up swarm_members and swarm_entries for removed runs.
func (s *Store) PruneExcessRuns(ctx context.Context, keepCount int) (int64, error) {
	return s.PruneExcessRunsExcluding(ctx, keepCount, "")
}

// PruneExcessRunsExcluding deletes terminal swarm_runs beyond the newest keepCount terminal runs
// (ordered by COALESCE(finished_at, created_at) DESC, created_at DESC, id DESC), while
// unconditionally preserving active runs and excludeRunID (when non-empty).
func (s *Store) PruneExcessRunsExcluding(ctx context.Context, keepCount int, excludeRunID string) (int64, error) {
	if err := s.ensureDB(); err != nil {
		return 0, err
	}
	if keepCount <= 0 {
		return 0, nil
	}
	excludeID := strings.TrimSpace(excludeRunID)
	var (
		res sql.Result
		err error
	)
	if excludeID != "" {
		res, err = s.db.Writer().ExecContext(ctx, `
			DELETE FROM swarm_runs
			WHERE status IN (?, ?, ?, ?)
			  AND id <> ?
			  AND id NOT IN (
			    SELECT id FROM swarm_runs
			    WHERE status IN (?, ?, ?, ?)
			    ORDER BY COALESCE(finished_at, created_at) DESC, created_at DESC, id DESC
			    LIMIT ?
			  );`,
			StatusDone, StatusPartialDone, StatusFailed, StatusCanceled,
			excludeID,
			StatusDone, StatusPartialDone, StatusFailed, StatusCanceled, keepCount,
		)
	} else {
		res, err = s.db.Writer().ExecContext(ctx, `
			DELETE FROM swarm_runs
			WHERE status IN (?, ?, ?, ?)
			  AND id NOT IN (
			    SELECT id FROM swarm_runs
			    WHERE status IN (?, ?, ?, ?)
			    ORDER BY COALESCE(finished_at, created_at) DESC, created_at DESC, id DESC
			    LIMIT ?
			  );`,
			StatusDone, StatusPartialDone, StatusFailed, StatusCanceled,
			StatusDone, StatusPartialDone, StatusFailed, StatusCanceled, keepCount,
		)
	}
	if err != nil {
		return 0, fmt.Errorf("swarm: prune excess runs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("swarm: prune excess runs affected: %w", err)
	}
	return n, nil
}
