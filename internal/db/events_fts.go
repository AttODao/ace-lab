package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
)

// maxEventShortTokensPerEvent caps how many distinct 1-2 rune tokens are indexed per event so
// event_short_tokens stays bounded for very long summaries.
const maxEventShortTokensPerEvent = 512

func quoteFTS5Phrase(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	return `"` + strings.ReplaceAll(clean, `"`, `""`) + `"`
}

// searchTerms splits userQuery on whitespace into >=3-rune FTS5 terms and <3-rune short terms.
func searchTerms(userQuery string) (longTerms, shortTerms []string) {
	for _, term := range strings.Fields(userQuery) {
		clean := strings.ReplaceAll(term, "\x00", "")
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) >= 3 {
			longTerms = append(longTerms, clean)
		} else {
			shortTerms = append(shortTerms, clean)
		}
	}
	return longTerms, shortTerms
}

// BuildFTS5MatchQuery returns an injection-safe FTS5 MATCH expression and any <3-rune
// terms requiring parameterized instr(lower(...), lower(?)) > 0 filtering.
//
// The project_tokens:"proj:<mono>" clause exists for archived_events_fts in archive.db, whose
// frozen rows still carry the denormalized project_tokens column. Live core.db search never
// uses this expression: Store.SearchEvents filters project ownership relationally through
// session_project_tokens because events_fts.project_tokens is blank since schema v12.
func BuildFTS5MatchQuery(projectMono, userQuery string) (ftsExpr string, shortTerms []string) {
	var clauses []string
	if projectMono != "" && projectMono != "ALL" {
		clauses = append(clauses, "project_tokens:"+quoteFTS5Phrase("proj:"+projectMono))
	}
	longTerms, shortTerms := searchTerms(userQuery)
	for _, term := range longTerms {
		clauses = append(clauses, quoteFTS5Phrase(term))
	}
	return strings.Join(clauses, " AND "), shortTerms
}

// isIndexableShortTerm reports whether every rune of term is a letter or digit, meaning
// event_short_tokens indexing covers it exactly (no punctuation substring fallback needed).
func isIndexableShortTerm(term string) bool {
	if term == "" {
		return false
	}
	for _, r := range term {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// ExtractShortSearchTokens returns lowercased 1-rune and 2-rune tokens for every maximal
// letter/digit run found in inputs, deduplicated in first-seen order and capped at
// maxEventShortTokensPerEvent (512) distinct tokens per event. Within that cap a 1-2 rune
// alphanumeric query term is exactly one of these tokens when and only when it occurs as a
// substring of the input text, so indexed short-term search keeps full instr() substring parity.
// Beyond the cap the index is truncated on purpose to bound event_short_tokens growth: an event
// with more than 512 distinct short tokens is only matched through the live sessions.title
// fallback predicate in Store.SearchEvents, not through event_short_tokens.
func ExtractShortSearchTokens(inputs ...string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, 64)
	full := false
	add := func(tok string) {
		if full || seen[tok] {
			return
		}
		if len(out) >= maxEventShortTokensPerEvent {
			full = true
			return
		}
		seen[tok] = true
		out = append(out, tok)
	}
	for _, input := range inputs {
		if input == "" || full {
			continue
		}
		run := make([]rune, 0, 32)
		flush := func() {
			for i := 0; i < len(run) && !full; i++ {
				add(string(run[i : i+1]))
				if i+1 < len(run) {
					add(string(run[i : i+2]))
				}
			}
			run = run[:0]
		}
		for _, r := range strings.ToLower(input) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				run = append(run, r)
				continue
			}
			flush()
			if full {
				break
			}
		}
		flush()
	}
	return out
}

// syncEventShortTokensTx replaces the event_short_tokens rows of seq with tokens extracted from
// inputs, so 1-2 rune searches hit the index instead of scanning every event row.
func syncEventShortTokensTx(ctx context.Context, tx *sql.Tx, seq int64, inputs ...string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM event_short_tokens WHERE event_seq = ?;`, seq); err != nil {
		return fmt.Errorf("db: clear event_short_tokens for %d: %w", seq, err)
	}
	tokens := ExtractShortSearchTokens(inputs...)
	const chunk = 64
	for start := 0; start < len(tokens); start += chunk {
		end := start + chunk
		if end > len(tokens) {
			end = len(tokens)
		}
		batch := tokens[start:end]
		var sb strings.Builder
		sb.WriteString(`INSERT OR IGNORE INTO event_short_tokens(token, event_seq) VALUES `)
		args := make([]any, 0, len(batch)*2)
		for i, tok := range batch {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("(?, ?)")
			args = append(args, tok, seq)
		}
		sb.WriteString(";")
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("db: insert event_short_tokens for %d: %w", seq, err)
		}
	}
	return nil
}

// resyncEventShortTokensForTurnTx recomputes event_short_tokens for every event of a
// (sessionID, turnSeq) pair after checkpoints.changed_files_text changed.
func resyncEventShortTokensForTurnTx(ctx context.Context, tx *sql.Tx, sessionID string, turnSeq int, changedFilesText string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, summary_text, error_or_cmd_excerpt
		FROM events
		WHERE session_id = ? AND turn_seq = ?;`,
		sessionID, turnSeq,
	)
	if err != nil {
		return fmt.Errorf("db: query events for short token resync: %w", err)
	}
	type eventText struct {
		seq     int64
		summary string
		excerpt string
	}
	var batch []eventText
	for rows.Next() {
		var e eventText
		if serr := rows.Scan(&e.seq, &e.summary, &e.excerpt); serr != nil {
			return errors.Join(fmt.Errorf("db: scan event for short token resync: %w", serr), rows.Close())
		}
		batch = append(batch, e)
	}
	if rerr := rows.Err(); rerr != nil {
		return errors.Join(fmt.Errorf("db: iterate events for short token resync: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return fmt.Errorf("db: close event short token resync rows: %w", cerr)
	}
	for _, e := range batch {
		if err := syncEventShortTokensTx(ctx, tx, e.seq, e.summary, e.excerpt, changedFilesText); err != nil {
			return err
		}
	}
	return nil
}

// rebuildEventShortTokensTx clears and repopulates event_short_tokens from the core tables.
func rebuildEventShortTokensTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM event_short_tokens;`); err != nil {
		return fmt.Errorf("db: clear event_short_tokens: %w", err)
	}
	type eventText struct {
		seq     int64
		summary string
		excerpt string
		changed string
	}
	var lastSeq int64
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.seq, e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, '')
			FROM events e
			LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq
			WHERE e.seq > ?
			ORDER BY e.seq ASC
			LIMIT 500;`, lastSeq)
		if err != nil {
			return fmt.Errorf("db: query events for short token rebuild: %w", err)
		}
		var batch []eventText
		for rows.Next() {
			var e eventText
			if serr := rows.Scan(&e.seq, &e.summary, &e.excerpt, &e.changed); serr != nil {
				return errors.Join(fmt.Errorf("db: scan event for short token rebuild: %w", serr), rows.Close())
			}
			batch = append(batch, e)
		}
		if rerr := rows.Err(); rerr != nil {
			return errors.Join(fmt.Errorf("db: iterate events for short token rebuild: %w", rerr), rows.Close())
		}
		if cerr := rows.Close(); cerr != nil {
			return fmt.Errorf("db: close event short token rebuild rows: %w", cerr)
		}
		if len(batch) == 0 {
			return nil
		}
		for _, e := range batch {
			if err := syncEventShortTokensTx(ctx, tx, e.seq, e.summary, e.excerpt, e.changed); err != nil {
				return err
			}
			lastSeq = e.seq
		}
	}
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

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?;`, ev.SessionID).Scan(&exists); err != nil {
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

	var changedFiles string
	if err := tx.QueryRowContext(ctx,
		`SELECT changed_files_text FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		ev.SessionID, ev.TurnSeq,
	).Scan(&changedFiles); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("db: query checkpoint changed_files_text: %w", err)
	}

	// events_fts no longer denormalizes session title or project ownership: title searches read
	// live sessions.title and project filters read session_project_tokens.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		VALUES (?, ?, '', '', ?, ?, ?);`,
		seq, ev.SessionID, ev.SummaryText, ev.ErrorOrCmdExcerpt, changedFiles,
	); err != nil {
		return 0, fmt.Errorf("db: insert events_fts: %w", err)
	}

	if err := syncEventShortTokensTx(ctx, tx, seq, ev.SummaryText, ev.ErrorOrCmdExcerpt, changedFiles); err != nil {
		return 0, err
	}

	var rawRefs []string
	if blobSHA.Valid {
		rawRefs = append(rawRefs, blobSHA.String)
	}
	if payloadJSON.Valid {
		rawRefs = append(rawRefs, payloadJSON.String)
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerEvent, eventBlobRefOwnerID(seq), rawRefs, ev.CreatedAt); err != nil {
		return 0, err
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

// UpdateSessionTitle updates sessions.title atomically. events_fts.title is intentionally left
// blank: title searches read the live sessions.title column, so renames never rewrite FTS rows.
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
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateSessionTitle tx: %w", err)
	}
	return nil
}

// UpdateSessionTitleIfMatch atomically updates sessions.title only when the session still
// matches expectedTitle and is not archived. events_fts.title stays blank because title search
// reads live sessions.title.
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
		seq       int64
		sessionID string
		summary   string
		excerpt   string
		changed   string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT e.seq, e.session_id, e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, '')
		FROM events e
		LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq
		ORDER BY e.seq ASC;`)
	if err != nil {
		return fmt.Errorf("db: query events for RebuildFTS: %w", err)
	}
	var batch []pendingRow
	for rows.Next() {
		var r pendingRow
		if err := rows.Scan(&r.seq, &r.sessionID, &r.summary, &r.excerpt, &r.changed); err != nil {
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
		// project_tokens and title stay blank by design: project filtering reads
		// session_project_tokens and title matching reads live sessions.title.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
			VALUES (?, ?, '', '', ?, ?, ?);`,
			r.seq, r.sessionID, r.summary, r.excerpt, r.changed,
		); err != nil {
			return fmt.Errorf("db: insert rebuilt events_fts row %d: %w", r.seq, err)
		}
	}
	if err := rebuildEventShortTokensTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events_fts(events_fts) VALUES('optimize');`); err != nil {
		return fmt.Errorf("db: optimize events_fts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RebuildFTS tx: %w", err)
	}
	return nil
}

// SearchEvents matches events by live session title, FTS5 trigram content, and the indexed
// event_short_tokens lookup for <3-rune terms, narrowing by project through the relational
// session_project_tokens index. Each term is evaluated independently so cross-field queries
// (one term in the session title, another in the event body) still match.
func (s *Store) SearchEvents(ctx context.Context, projectMono, userQuery string) ([]SearchHit, error) {
	longTerms, shortTerms := searchTerms(userQuery)
	var where []string
	var args []any

	if projectMono != "" && projectMono != "ALL" {
		where = append(where, "EXISTS (SELECT 1 FROM session_project_tokens spt WHERE spt.session_id = s.id AND spt.project_mono = ?)")
		args = append(args, projectMono)
	}
	for _, term := range longTerms {
		where = append(where, "(e.seq IN (SELECT rowid FROM events_fts WHERE events_fts MATCH ?) OR instr(lower(s.title), lower(?)) > 0)")
		args = append(args, quoteFTS5Phrase(term), term)
	}
	for _, term := range shortTerms {
		if isIndexableShortTerm(term) {
			where = append(where, "(e.seq IN (SELECT event_seq FROM event_short_tokens WHERE token = ?) OR instr(lower(s.title), lower(?)) > 0)")
			args = append(args, strings.ToLower(term), term)
			continue
		}
		// Punctuation-bearing short terms are not represented in event_short_tokens, so they fall
		// back to a parameterized substring scan to preserve exact search parity.
		where = append(where, "instr(lower(s.title || ' ' || e.summary_text || ' ' || e.error_or_cmd_excerpt || ' ' || COALESCE(cp.changed_files_text, '')), lower(?)) > 0")
		args = append(args, term)
	}

	var b strings.Builder
	b.WriteString(`
		SELECT e.seq, e.session_id, e.turn_seq, e.kind, s.title,
		       COALESCE((
		           SELECT group_concat(tok, ' ') FROM (
		               SELECT 'proj:' || spt.project_mono AS tok
		               FROM session_project_tokens spt
		               WHERE spt.session_id = s.id
		               ORDER BY CASE WHEN spt.project_mono = COALESCE(
		                                (SELECT p.monogram FROM projects p WHERE p.id = s.primary_project_id),
		                                'GENERAL') THEN 0 ELSE 1 END, spt.project_mono
		           )
		       ), ''),
		       e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, ''), e.created_at
		FROM events e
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
