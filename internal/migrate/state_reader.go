package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type sourceSession struct {
	id             string
	source         sql.NullString
	model          sql.NullString
	title          sql.NullString
	startedAt      sql.NullFloat64
	endedAt        sql.NullFloat64
	endReason      sql.NullString
	lastActivityAt sql.NullFloat64
	messageCount   sql.NullInt64
}

type sourceMessage struct {
	id              int64
	sessionID       string
	role            string
	content         sql.NullString
	toolCalls       sql.NullString
	toolCallID      sql.NullString
	timestamp       float64
	displayMetadata sql.NullString
	active          int64
	compacted       int64
}

type archivedMessage struct {
	id          int64
	sessionID   string
	role        string
	content     string
	toolCalls   sql.NullString
	timestamp   float64
	active      int64
	compacted   int64
	rescuedTier int
}

func rescueMessage(m sourceMessage) (content string, tier int, rec *unrecoveredRecord) {
	if !m.content.Valid {
		return "", 0, nil
	}
	raw := m.content.String
	if !strings.HasPrefix(raw, WithheldPrefix) {
		return raw, 0, nil
	}

	if m.displayMetadata.Valid && strings.TrimSpace(m.displayMetadata.String) != "" {
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal([]byte(m.displayMetadata.String), &rawMap); err == nil {
			if rawWP, ok := rawMap["withheld_prompt"]; ok {
				var wp string
				if uerr := json.Unmarshal(rawWP, &wp); uerr == nil && strings.TrimSpace(wp) != "" {
					return wp, 1, nil
				}
			}
			if rawDT, ok := rawMap["display_text"]; ok {
				var dt string
				if uerr := json.Unmarshal(rawDT, &dt); uerr == nil && strings.TrimSpace(dt) != "" {
					return dt, 2, nil
				}
			}
		}
	}

	var rawMeta *string
	if m.displayMetadata.Valid {
		v := m.displayMetadata.String
		rawMeta = &v
	}
	rec = &unrecoveredRecord{
		MessageID:   m.id,
		SessionID:   m.sessionID,
		Timestamp:   m.timestamp,
		RawContent:  raw,
		RawMetadata: rawMeta,
	}
	placeholder := fmt.Sprintf("[UNRECOVERED_WITHHELD_MESSAGE id=%d logged=%s]", m.id, UnrecoveredFilename)
	return placeholder, 3, rec
}

func readStateDB(ctx context.Context, stateDB *sql.DB) ([]sourceSession, map[string][]sourceMessage, []string, error) {
	hasSessions, err := tableExists(ctx, stateDB, "sessions")
	if err != nil {
		return nil, nil, nil, err
	}
	if !hasSessions {
		return nil, nil, nil, errors.New("migrate: state.db missing required sessions table")
	}
	hasMessages, err := tableExists(ctx, stateDB, "messages")
	if err != nil {
		return nil, nil, nil, err
	}
	if !hasMessages {
		return nil, nil, nil, errors.New("migrate: state.db missing required messages table")
	}

	sessCols, err := tableColumns(ctx, stateDB, "sessions")
	if err != nil {
		return nil, nil, nil, err
	}
	sessSQL := fmt.Sprintf(`
		SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s
		FROM sessions
		ORDER BY %s ASC;`,
		colExpr(sessCols, "id", "NULL"),
		colExpr(sessCols, "source", "NULL"),
		colExpr(sessCols, "model", "NULL"),
		colExpr(sessCols, "title", "NULL"),
		colExpr(sessCols, "started_at", "NULL"),
		colExpr(sessCols, "ended_at", "NULL"),
		colExpr(sessCols, "end_reason", "NULL"),
		colExpr(sessCols, "last_activity_at", "NULL"),
		colExpr(sessCols, "message_count", "NULL"),
		colExpr(sessCols, "id", "rowid"),
	)
	sRows, err := stateDB.QueryContext(ctx, sessSQL)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate: query state.db sessions: %w", err)
	}
	var sessions []sourceSession
	for sRows.Next() {
		var s sourceSession
		var id sql.NullString
		if serr := sRows.Scan(&id, &s.source, &s.model, &s.title, &s.startedAt, &s.endedAt, &s.endReason, &s.lastActivityAt, &s.messageCount); serr != nil {
			cerr := sRows.Close()
			return nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan session: %w", serr), cerr)
		}
		if !id.Valid || strings.TrimSpace(id.String) == "" {
			continue
		}
		s.id = id.String
		s.startedAt = sanitizeNullFloat(s.startedAt)
		s.endedAt = sanitizeNullFloat(s.endedAt)
		s.lastActivityAt = sanitizeNullFloat(s.lastActivityAt)
		sessions = append(sessions, s)
	}
	if rerr := sRows.Err(); rerr != nil {
		cerr := sRows.Close()
		return nil, nil, nil, errors.Join(fmt.Errorf("migrate: iterate sessions: %w", rerr), cerr)
	}
	if cerr := sRows.Close(); cerr != nil {
		return nil, nil, nil, fmt.Errorf("migrate: close sessions rows: %w", cerr)
	}

	msgCols, err := tableColumns(ctx, stateDB, "messages")
	if err != nil {
		return nil, nil, nil, err
	}
	orderCol := colExpr(msgCols, "id", "rowid")
	selectList := fmt.Sprintf(
		"%s, %s, %s, %s, %s, %s, %s, %s, %s, %s",
		colExpr(msgCols, "id", "rowid"),
		colExpr(msgCols, "session_id", "NULL"),
		colExpr(msgCols, "role", "NULL"),
		colExpr(msgCols, "content", "NULL"),
		colExpr(msgCols, "tool_calls", "NULL"),
		colExpr(msgCols, "tool_call_id", "NULL"),
		colExpr(msgCols, "timestamp", "0.0"),
		colExpr(msgCols, "display_metadata", "NULL"),
		colExpr(msgCols, "active", "1"),
		colExpr(msgCols, "compacted", "0"),
	)
	msgSQL := fmt.Sprintf("SELECT %s FROM messages ORDER BY %s ASC;", selectList, orderCol)
	msgsBySession, err := scanMessagesQuery(ctx, stateDB, msgSQL)
	var corruptRanges []string
	if err != nil {
		if !isCorruptSQLiteError(err) {
			return nil, nil, nil, err
		}
		msgsBySession, corruptRanges, err = salvageMessagesByRowID(ctx, stateDB, selectList)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return sessions, msgsBySession, corruptRanges, nil
}

func scanMessageRow(rows *sql.Rows) (sourceMessage, bool, error) {
	var m sourceMessage
	var id sql.NullInt64
	var sessionID sql.NullString
	var role sql.NullString
	var ts sql.NullFloat64
	var active sql.NullInt64
	var compacted sql.NullInt64
	if serr := rows.Scan(&id, &sessionID, &role, &m.content, &m.toolCalls, &m.toolCallID, &ts, &m.displayMetadata, &active, &compacted); serr != nil {
		return m, false, serr
	}
	if !id.Valid || !sessionID.Valid || strings.TrimSpace(sessionID.String) == "" {
		return m, false, nil
	}
	m.id = id.Int64
	m.sessionID = sessionID.String
	if role.Valid {
		m.role = role.String
	}
	m.timestamp = sanitizeRequiredFloat(ts)
	if active.Valid {
		m.active = active.Int64
	} else {
		m.active = 1
	}
	if compacted.Valid {
		m.compacted = compacted.Int64
	}
	return m, true, nil
}

func scanMessagesQuery(ctx context.Context, stateDB *sql.DB, query string) (map[string][]sourceMessage, error) {
	mRows, err := stateDB.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("migrate: query state.db messages: %w", err)
	}
	msgsBySession := make(map[string][]sourceMessage)
	for mRows.Next() {
		m, ok, serr := scanMessageRow(mRows)
		if serr != nil {
			cerr := mRows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan message: %w", serr), cerr)
		}
		if !ok {
			continue
		}
		msgsBySession[m.sessionID] = append(msgsBySession[m.sessionID], m)
	}
	if rerr := mRows.Err(); rerr != nil {
		cerr := mRows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate messages: %w", rerr), cerr)
	}
	if cerr := mRows.Close(); cerr != nil {
		return nil, fmt.Errorf("migrate: close messages rows: %w", cerr)
	}
	return msgsBySession, nil
}

func salvageMessagesByRowID(ctx context.Context, stateDB *sql.DB, selectList string) (map[string][]sourceMessage, []string, error) {
	msgsBySession := make(map[string][]sourceMessage)
	seenRowIDs := make(map[int64]bool)
	var maxFwdRowID int64
	var minRevRowID int64
	hasFwd := false

	scanDirection := func(query string, args ...any) (int64, bool, error) {
		rows, err := stateDB.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, false, err
		}
		var lastRID int64
		var gotAny bool
		for rows.Next() {
			var rid int64
			var id sql.NullInt64
			var sessionID sql.NullString
			var role sql.NullString
			var content sql.NullString
			var toolCalls sql.NullString
			var toolCallID sql.NullString
			var ts sql.NullFloat64
			var displayMeta sql.NullString
			var active sql.NullInt64
			var compacted sql.NullInt64
			if serr := rows.Scan(&rid, &id, &sessionID, &role, &content, &toolCalls, &toolCallID, &ts, &displayMeta, &active, &compacted); serr != nil {
				cerr := rows.Close()
				return lastRID, gotAny, errors.Join(serr, cerr)
			}
			lastRID = rid
			gotAny = true
			if seenRowIDs[rid] {
				continue
			}
			seenRowIDs[rid] = true
			if !id.Valid || !sessionID.Valid || strings.TrimSpace(sessionID.String) == "" {
				continue
			}
			m := sourceMessage{
				id:              id.Int64,
				sessionID:       sessionID.String,
				content:         content,
				toolCalls:       toolCalls,
				toolCallID:      toolCallID,
				timestamp:       sanitizeRequiredFloat(ts),
				displayMetadata: displayMeta,
				active:          1,
			}
			if role.Valid {
				m.role = role.String
			}
			if active.Valid {
				m.active = active.Int64
			}
			if compacted.Valid {
				m.compacted = compacted.Int64
			}
			msgsBySession[m.sessionID] = append(msgsBySession[m.sessionID], m)
		}
		rerr := rows.Err()
		cerr := rows.Close()
		return lastRID, gotAny, errors.Join(rerr, cerr)
	}

	fwdQ := fmt.Sprintf("SELECT rowid, %s FROM messages ORDER BY rowid ASC;", selectList)
	var fwdErr error
	maxFwdRowID, hasFwd, fwdErr = scanDirection(fwdQ)
	if fwdErr != nil && !isCorruptSQLiteError(fwdErr) {
		return nil, nil, fmt.Errorf("migrate: salvage forward messages: %w", fwdErr)
	}

	var revErr error
	if hasFwd {
		revQ := fmt.Sprintf("SELECT rowid, %s FROM messages WHERE rowid > ? ORDER BY rowid DESC;", selectList)
		minRevRowID, _, revErr = scanDirection(revQ, maxFwdRowID)
	} else {
		revQ := fmt.Sprintf("SELECT rowid, %s FROM messages ORDER BY rowid DESC;", selectList)
		minRevRowID, _, revErr = scanDirection(revQ)
	}
	if revErr != nil && !isCorruptSQLiteError(revErr) {
		return nil, nil, fmt.Errorf("migrate: salvage reverse messages: %w", revErr)
	}

	for sid := range msgsBySession {
		sort.Slice(msgsBySession[sid], func(i, j int) bool {
			return msgsBySession[sid][i].id < msgsBySession[sid][j].id
		})
	}
	var ranges []string
	if fwdErr != nil || revErr != nil {
		ranges = append(ranges, fmt.Sprintf("messages:rowid(%d..%d)", maxFwdRowID, minRevRowID))
	}
	return msgsBySession, ranges, nil
}
