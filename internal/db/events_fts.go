package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
)

func quoteFTS5Phrase(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	return `"` + strings.ReplaceAll(clean, `"`, `""`) + `"`
}

// BuildFTS5MatchQuery returns an injection-safe FTS5 MATCH expression and any <3-rune
// terms requiring parameterized instr(lower(...), lower(?)) > 0 filtering.
func BuildFTS5MatchQuery(projectMono, userQuery string) (ftsExpr string, shortTerms []string) {
	var clauses []string
	if projectMono != "" && projectMono != "ALL" {
		clauses = append(clauses, "project_tokens:"+quoteFTS5Phrase("proj:"+projectMono))
	}
	for _, term := range strings.Fields(userQuery) {
		clean := strings.ReplaceAll(term, "\x00", "")
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) >= 3 {
			clauses = append(clauses, quoteFTS5Phrase(clean))
		} else {
			shortTerms = append(shortTerms, clean)
		}
	}
	return strings.Join(clauses, " AND "), shortTerms
}

// EventRecord represents a row to insert into events and events_fts.
type EventRecord struct {
	SessionID         string
	TurnSeq           int
	Layer             int
	Kind              string
	SummaryText       string
	ErrorOrCmdExcerpt string
	PayloadJSON       *string
	PayloadBlobSHA256 *string
	CreatedAt         int64
}

// SearchHit represents an event matched by SearchEvents.
type SearchHit struct {
	Seq               int64
	SessionID         string
	TurnSeq           int
	Kind              string
	Title             string
	ProjectTokens     string
	SummaryText       string
	ErrorOrCmdExcerpt string
	ChangedFilesText  string
	CreatedAt         int64
}

func resolveProjectTokensTx(ctx context.Context, tx *sql.Tx, primaryID sql.NullString, linkedJSON string) (string, error) {
	var tokens []string
	seen := make(map[string]bool)
	addTok := func(tok string) {
		if !seen[tok] {
			seen[tok] = true
			tokens = append(tokens, tok)
		}
	}

	if !primaryID.Valid || primaryID.String == "" {
		addTok(GeneralProjectToken)
	} else {
		var mono string
		if err := tx.QueryRowContext(ctx, `SELECT monogram FROM projects WHERE id = ?;`, primaryID.String).Scan(&mono); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("%w: %s", ErrProjectNotFound, primaryID.String)
			}
			return "", fmt.Errorf("db: lookup primary project %s: %w", primaryID.String, err)
		}
		addTok("proj:" + mono)
	}

	if linkedJSON != "" && linkedJSON != "[]" {
		var linked []string
		if err := json.Unmarshal([]byte(linkedJSON), &linked); err != nil {
			return "", fmt.Errorf("db: decode linked_project_ids: %w", err)
		}
		for _, lid := range linked {
			var mono string
			if err := tx.QueryRowContext(ctx, `SELECT monogram FROM projects WHERE id = ?;`, lid).Scan(&mono); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return "", fmt.Errorf("%w: %s", ErrProjectNotFound, lid)
				}
				return "", fmt.Errorf("db: lookup linked project %s: %w", lid, err)
			}
			addTok("proj:" + mono)
		}
	}
	return strings.Join(tokens, " "), nil
}

// InsertEventTx validates summary size, normalizes optional blob SHA-256, and inserts into
// events and events_fts atomically within tx.
func (s *Store) InsertEventTx(ctx context.Context, tx *sql.Tx, ev EventRecord) (int64, error) {
	if len(ev.SummaryText) > MaxEventSummaryBytes {
		return 0, fmt.Errorf("%w: got %d bytes", ErrEventSummaryTooLarge, len(ev.SummaryText))
	}
	var blobSHA sql.NullString
	if ev.PayloadBlobSHA256 != nil && *ev.PayloadBlobSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(*ev.PayloadBlobSHA256)
		if err != nil {
			return 0, err
		}
		blobSHA = sql.NullString{String: norm, Valid: true}
	}
	var payloadJSON sql.NullString
	if ev.PayloadJSON != nil {
		payloadJSON = sql.NullString{String: *ev.PayloadJSON, Valid: true}
	}

	var title string
	var primaryID sql.NullString
	var linkedJSON string
	if err := tx.QueryRowContext(ctx,
		`SELECT title, primary_project_id, linked_project_ids FROM sessions WHERE id = ?;`,
		ev.SessionID,
	).Scan(&title, &primaryID, &linkedJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: %s", ErrSessionNotFound, ev.SessionID)
		}
		return 0, fmt.Errorf("db: query session for event: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO events(session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		ev.SessionID, ev.TurnSeq, ev.Layer, ev.Kind, ev.SummaryText, ev.ErrorOrCmdExcerpt, payloadJSON, blobSHA, ev.CreatedAt,
	)
	if err != nil {
		return 0, fmt.Errorf("db: insert event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db: event last insert id: %w", err)
	}

	projectTokens, err := resolveProjectTokensTx(ctx, tx, primaryID, linkedJSON)
	if err != nil {
		return 0, err
	}

	var changedFiles string
	if err := tx.QueryRowContext(ctx,
		`SELECT changed_files_text FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		ev.SessionID, ev.TurnSeq,
	).Scan(&changedFiles); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("db: query checkpoint changed_files_text: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		VALUES (?, ?, ?, ?, ?, ?, ?);`,
		seq, ev.SessionID, projectTokens, title, ev.SummaryText, ev.ErrorOrCmdExcerpt, changedFiles,
	); err != nil {
		return 0, fmt.Errorf("db: insert events_fts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET last_event_seq = CASE WHEN last_event_seq < ? THEN ? ELSE last_event_seq END,
		    updated_at = CASE WHEN updated_at < ? THEN ? ELSE updated_at END
		WHERE id = ?;`,
		seq, seq, ev.CreatedAt, ev.CreatedAt, ev.SessionID,
	); err != nil {
		return 0, fmt.Errorf("db: update session last_event_seq: %w", err)
	}
	return seq, nil
}

// InsertEvent inserts an event and its FTS5 index row in a single writer transaction.
func (s *Store) InsertEvent(ctx context.Context, ev EventRecord) (seq int64, retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("db: begin InsertEvent tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	seq, err = s.InsertEventTx(ctx, tx, ev)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db: commit InsertEvent tx: %w", err)
	}
	return seq, nil
}

// UpdateSessionTitle updates sessions.title and synchronizes events_fts.title atomically.
func (s *Store) UpdateSessionTitle(ctx context.Context, sessionID, title string, nowUnix int64) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateSessionTitle tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?;`, title, nowUnix, sessionID)
	if err != nil {
		return fmt.Errorf("db: update session title: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: rows affected title: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events_fts SET title = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ?);`, title, sessionID); err != nil {
		return fmt.Errorf("db: sync events_fts title: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateSessionTitle tx: %w", err)
	}
	return nil
}

// UpdateSessionTitleIfMatch atomically updates sessions.title and synchronizes events_fts.title
// only when the session still matches expectedTitle and is not archived.
func (s *Store) UpdateSessionTitleIfMatch(ctx context.Context, sessionID, expectedTitle, newTitle string, nowUnix int64) (updated bool, retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("db: begin UpdateSessionTitleIfMatch tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx,
		`UPDATE sessions SET title = ?, updated_at = ? WHERE id = ? AND title = ? AND attention_state != 'archived';`,
		newTitle, nowUnix, sessionID, expectedTitle,
	)
	if err != nil {
		return false, fmt.Errorf("db: update session title if match: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: rows affected title if match: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events_fts SET title = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ?);`, newTitle, sessionID); err != nil {
		return false, fmt.Errorf("db: sync events_fts title if match: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("db: commit UpdateSessionTitleIfMatch tx: %w", err)
	}
	return true, nil
}

// RebuildFTS clears, rebuilds, and optimizes events_fts from core tables in one transaction.
func (s *Store) RebuildFTS(ctx context.Context) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RebuildFTS tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `DELETE FROM events_fts;`); err != nil {
		return fmt.Errorf("db: clear events_fts: %w", err)
	}

	type pendingRow struct {
		seq        int64
		sessionID  string
		primaryID  sql.NullString
		linkedJSON string
		title      string
		summary    string
		excerpt    string
		changed    string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT e.seq, e.session_id, s.primary_project_id, s.linked_project_ids, s.title,
		       e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq
		ORDER BY e.seq ASC;`)
	if err != nil {
		return fmt.Errorf("db: query events for RebuildFTS: %w", err)
	}
	var batch []pendingRow
	for rows.Next() {
		var r pendingRow
		if err := rows.Scan(&r.seq, &r.sessionID, &r.primaryID, &r.linkedJSON, &r.title, &r.summary, &r.excerpt, &r.changed); err != nil {
			cerr := rows.Close()
			return errors.Join(fmt.Errorf("db: scan event for RebuildFTS: %w", err), cerr)
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		cerr := rows.Close()
		return errors.Join(fmt.Errorf("db: iterate events for RebuildFTS: %w", err), cerr)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("db: close RebuildFTS rows: %w", err)
	}

	for _, r := range batch {
		toks, err := resolveProjectTokensTx(ctx, tx, r.primaryID, r.linkedJSON)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
			VALUES (?, ?, ?, ?, ?, ?, ?);`,
			r.seq, r.sessionID, toks, r.title, r.summary, r.excerpt, r.changed,
		); err != nil {
			return fmt.Errorf("db: insert rebuilt events_fts row %d: %w", r.seq, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events_fts(events_fts) VALUES('optimize');`); err != nil {
		return fmt.Errorf("db: optimize events_fts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RebuildFTS tx: %w", err)
	}
	return nil
}

// SearchEvents queries events_fts with injection-safe quoting and <3-rune instr fallback.
func (s *Store) SearchEvents(ctx context.Context, projectMono, userQuery string) ([]SearchHit, error) {
	ftsExpr, shortTerms := BuildFTS5MatchQuery(projectMono, userQuery)
	var where []string
	var args []any

	if ftsExpr != "" {
		where = append(where, "events_fts MATCH ?")
		args = append(args, ftsExpr)
	}
	if projectMono != "" && projectMono != "ALL" {
		// Exact token boundary check prevents trigram substring collisions (e.g. proj:PF matching proj:PFA).
		where = append(where, "instr(' ' || f.project_tokens || ' ', ?) > 0")
		args = append(args, " proj:"+projectMono+" ")
	}
	for _, st := range shortTerms {
		where = append(where, "instr(lower(s.title || ' ' || e.summary_text || ' ' || e.error_or_cmd_excerpt || ' ' || COALESCE(cp.changed_files_text, '')), lower(?)) > 0")
		args = append(args, st)
	}

	var b strings.Builder
	b.WriteString(`
		SELECT e.seq, e.session_id, e.turn_seq, e.kind, s.title, f.project_tokens,
		       e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, ''), e.created_at
		FROM events_fts f
		JOIN events e ON e.seq = f.rowid
		JOIN sessions s ON s.id = e.session_id
		LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq`)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY e.seq DESC LIMIT 200;")

	rows, err := s.reader.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("db: search events: %w", err)
	}
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.Seq, &h.SessionID, &h.TurnSeq, &h.Kind, &h.Title, &h.ProjectTokens,
			&h.SummaryText, &h.ErrorOrCmdExcerpt, &h.ChangedFilesText, &h.CreatedAt); err != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan search hit: %w", err), cerr)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate search hits: %w", err), cerr)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("db: close search rows: %w", err)
	}
	return hits, nil
}
