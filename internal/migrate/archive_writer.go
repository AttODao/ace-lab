package migrate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
)

const archiveSchemaSQL = `
CREATE TABLE archived_sessions (
	id TEXT PRIMARY KEY,
	source TEXT,
	model TEXT,
	title TEXT,
	project_tokens TEXT NOT NULL DEFAULT 'proj:GENERAL',
	started_at REAL,
	ended_at REAL,
	end_reason TEXT,
	message_count INTEGER,
	updated_at INTEGER NOT NULL
);

CREATE TABLE archived_messages (
	id INTEGER PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES archived_sessions(id),
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	tool_calls TEXT,
	timestamp REAL NOT NULL,
	active INTEGER NOT NULL,
	compacted INTEGER NOT NULL,
	rescued_tier INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_archived_messages_session ON archived_messages(session_id);

CREATE VIRTUAL TABLE archived_events_fts USING fts5(
	session_id UNINDEXED,
	project_tokens,
	title,
	summary_text,
	error_or_cmd_excerpt,
	changed_files_text,
	tokenize = 'trigram'
);

CREATE TABLE archived_flow_runs (
	run_id TEXT PRIMARY KEY,
	session_id TEXT,
	project TEXT,
	title TEXT,
	repo_path TEXT,
	base_ref TEXT,
	status TEXT,
	created_at REAL,
	updated_at REAL,
	finished_at REAL
);

CREATE TABLE archived_flow_nodes (
	node_id TEXT PRIMARY KEY,
	run_id TEXT,
	project TEXT,
	title TEXT,
	kind TEXT,
	adapter TEXT,
	model_hint TEXT,
	status TEXT,
	started_at REAL,
	finished_at REAL,
	updated_at REAL,
	meta_json TEXT
);

CREATE TABLE archived_flow_edges (
	src_node_id TEXT NOT NULL,
	dst_node_id TEXT NOT NULL,
	run_id TEXT NOT NULL,
	edge_kind TEXT,
	PRIMARY KEY (run_id, src_node_id, dst_node_id)
);

CREATE TABLE archived_flow_events (
	event_id TEXT PRIMARY KEY,
	run_id TEXT,
	node_id TEXT,
	ts REAL,
	kind TEXT,
	payload_json TEXT NOT NULL
);

CREATE TABLE archived_kanban_tasks (
	id TEXT PRIMARY KEY,
	title TEXT,
	body TEXT,
	assignee TEXT,
	status TEXT,
	created_at INTEGER,
	raw_json TEXT NOT NULL,
	runs_json TEXT NOT NULL DEFAULT '[]',
	comments_json TEXT NOT NULL DEFAULT '[]',
	events_json TEXT NOT NULL DEFAULT '[]',
	links_json TEXT NOT NULL DEFAULT '[]',
	attachments_json TEXT NOT NULL DEFAULT '[]'
);
`

func sessionUpdatedAt(s sourceSession, maxMsgTS float64) int64 {
	if s.lastActivityAt.Valid && s.lastActivityAt.Float64 > 0 {
		return int64(s.lastActivityAt.Float64)
	}
	if s.endedAt.Valid && s.endedAt.Float64 > 0 {
		return int64(s.endedAt.Float64)
	}
	if s.startedAt.Valid && s.startedAt.Float64 > 0 {
		return int64(s.startedAt.Float64)
	}
	if !math.IsNaN(maxMsgTS) && !math.IsInf(maxMsgTS, 0) && maxMsgTS > 0 {
		return int64(maxMsgTS)
	}
	return 0
}

type archiveWriteCounts struct {
	sessions    int
	messages    int
	flowRuns    int
	flowNodes   int
	flowEdges   int
	flowEvents  int
	kanbanTasks int
}

func insertArchivedSessionsAndMessagesTx(
	ctx context.Context,
	tx *sql.Tx,
	sessions []sourceSession,
	messages []archivedMessage,
	counts *archiveWriteCounts,
) error {
	titleBySession := make(map[string]string, len(sessions))
	msgCountBySession := make(map[string]int, len(sessions))
	maxMsgTSBySession := make(map[string]float64, len(sessions))
	for _, m := range messages {
		msgCountBySession[m.sessionID]++
		if !math.IsNaN(m.timestamp) && !math.IsInf(m.timestamp, 0) && m.timestamp > maxMsgTSBySession[m.sessionID] {
			maxMsgTSBySession[m.sessionID] = m.timestamp
		}
	}

	for _, s := range sessions {
		if s.title.Valid {
			titleBySession[s.id] = s.title.String
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_sessions(
				id, source, model, title, project_tokens, started_at, ended_at, end_reason, message_count, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING;`,
			s.id, s.source, s.model, s.title, DefaultProjectTokens,
			s.startedAt, s.endedAt, s.endReason, msgCountBySession[s.id], sessionUpdatedAt(s, maxMsgTSBySession[s.id]),
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_session %s: %w", s.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_session %s: %w", s.id, aerr)
		}
		counts.sessions += int(affected)
	}

	for _, m := range messages {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_messages(
				id, session_id, role, content, tool_calls, timestamp, active, compacted, rescued_tier
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING;`,
			m.id, m.sessionID, m.role, m.content, m.toolCalls, m.timestamp, m.active, m.compacted, m.rescuedTier,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_message %d: %w", m.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_message %d: %w", m.id, aerr)
		}
		if affected == 0 {
			continue
		}
		counts.messages += int(affected)
		excerpt := ""
		if m.toolCalls.Valid {
			excerpt = m.toolCalls.String
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_events_fts(
				session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text
			) VALUES (?, ?, ?, ?, ?, '');`,
			m.sessionID, DefaultProjectTokens, titleBySession[m.sessionID], m.content, excerpt,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_events_fts msg %d: %w", m.id, err)
		}
	}
	return nil
}

func insertArchivedFlowsTx(
	ctx context.Context,
	tx *sql.Tx,
	runs []flowRunRow,
	nodes []flowNodeRow,
	edges []flowEdgeRow,
	events []flowEventRow,
	counts *archiveWriteCounts,
) error {
	for _, r := range runs {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_runs(
				run_id, session_id, project, title, repo_path, base_ref, status, created_at, updated_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(run_id) DO NOTHING;`,
			r.runID, r.sessionID, r.project, r.title, r.repoPath, r.baseRef, r.status, r.createdAt, r.updatedAt, r.finishedAt,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_flow_run %s: %w", r.runID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_flow_run %s: %w", r.runID, aerr)
		}
		counts.flowRuns += int(affected)
	}

	for _, n := range nodes {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_nodes(
				node_id, run_id, project, title, kind, adapter, model_hint, status, started_at, finished_at, updated_at, meta_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(node_id) DO NOTHING;`,
			n.nodeID, n.runID, n.project, n.title, n.kind, n.adapter, n.modelHint, n.status, n.startedAt, n.finishedAt, n.updatedAt, n.metaJSON,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_flow_node %s: %w", n.nodeID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_flow_node %s: %w", n.nodeID, aerr)
		}
		counts.flowNodes += int(affected)
	}

	for _, e := range edges {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_edges(src_node_id, dst_node_id, run_id, edge_kind)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(run_id, src_node_id, dst_node_id) DO NOTHING;`,
			e.srcNodeID, e.dstNodeID, e.runID, e.edgeKind,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_flow_edge %s->%s: %w", e.srcNodeID, e.dstNodeID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_flow_edge %s->%s: %w", e.srcNodeID, e.dstNodeID, aerr)
		}
		counts.flowEdges += int(affected)
	}

	for _, ev := range events {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_events(event_id, run_id, node_id, ts, kind, payload_json)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(event_id) DO NOTHING;`,
			ev.eventID, ev.runID, ev.nodeID, ev.ts, ev.kind, ev.payloadJSON,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_flow_event %s: %w", ev.eventID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_flow_event %s: %w", ev.eventID, aerr)
		}
		counts.flowEvents += int(affected)
	}
	return nil
}

func insertArchivedKanbanTx(ctx context.Context, tx *sql.Tx, kanbanTasks []kanbanTaskRow, counts *archiveWriteCounts) error {
	for _, t := range kanbanTasks {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_kanban_tasks(
				id, title, body, assignee, status, created_at, raw_json,
				runs_json, comments_json, events_json, links_json, attachments_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING;`,
			t.id, t.title, t.body, t.assignee, t.status, t.createdAt, t.rawJSON,
			t.runsJSON, t.commentsJSON, t.eventsJSON, t.linksJSON, t.attachmentsJSON,
		)
		if err != nil {
			return fmt.Errorf("migrate: insert archived_kanban_task %s: %w", t.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("migrate: rows affected archived_kanban_task %s: %w", t.id, aerr)
		}
		counts.kanbanTasks += int(affected)
	}
	return nil
}

func writeArchiveDB(
	ctx context.Context,
	tmpPath string,
	sessions []sourceSession,
	messages []archivedMessage,
	runs []flowRunRow,
	nodes []flowNodeRow,
	edges []flowEdgeRow,
	events []flowEventRow,
	kanbanTasks []kanbanTaskRow,
) (counts archiveWriteCounts, retErr error) {
	dsn := sqliteFileURI(tmpPath, "_pragma=journal_mode(DELETE)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)")
	archDB, err := sql.Open(DriverName, dsn)
	if err != nil {
		return counts, fmt.Errorf("migrate: open temp archive %s: %w", tmpPath, err)
	}
	archDB.SetMaxOpenConns(1)
	archDB.SetMaxIdleConns(1)
	defer func() {
		if cerr := archDB.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close temp archive %s: %w", tmpPath, cerr))
		}
	}()

	if err := verifySQLitePragmas(ctx, archDB, tmpPath, false, true); err != nil {
		return counts, err
	}
	if _, err := archDB.ExecContext(ctx, archiveSchemaSQL); err != nil {
		return counts, fmt.Errorf("migrate: create archive schema: %w", err)
	}

	tx, err := archDB.BeginTx(ctx, nil)
	if err != nil {
		return counts, fmt.Errorf("migrate: begin archive tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("migrate: rollback archive tx: %w", rerr))
			}
		}
	}()

	if err := insertArchivedSessionsAndMessagesTx(ctx, tx, sessions, messages, &counts); err != nil {
		return counts, err
	}
	if err := insertArchivedFlowsTx(ctx, tx, runs, nodes, edges, events, &counts); err != nil {
		return counts, err
	}
	if err := insertArchivedKanbanTx(ctx, tx, kanbanTasks, &counts); err != nil {
		return counts, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO archived_events_fts(archived_events_fts) VALUES('optimize');`); err != nil {
		return counts, fmt.Errorf("migrate: optimize archived_events_fts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return counts, fmt.Errorf("migrate: commit archive tx: %w", err)
	}
	committed = true

	if _, err := archDB.ExecContext(ctx, `VACUUM;`); err != nil {
		return counts, fmt.Errorf("migrate: vacuum archive: %w", err)
	}
	return counts, nil
}

func writeUnrecoveredJSONL(tmpPath string, recs []unrecoveredRecord) (retErr error) {
	var buf bytes.Buffer
	for _, rec := range recs {
		b, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("migrate: marshal unrecovered msg %d: %w", rec.MessageID, err)
		}
		if _, err := buf.Write(b); err != nil {
			return fmt.Errorf("migrate: buffer unrecovered msg %d: %w", rec.MessageID, err)
		}
		if err := buf.WriteByte('\n'); err != nil {
			return fmt.Errorf("migrate: buffer newline msg %d: %w", rec.MessageID, err)
		}
	}
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("migrate: create temp jsonl %s: %w", tmpPath, err)
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		cerr := f.Close()
		return errors.Join(fmt.Errorf("migrate: write temp jsonl %s: %w", tmpPath, err), cerr)
	}
	if err := f.Sync(); err != nil {
		cerr := f.Close()
		return errors.Join(fmt.Errorf("migrate: fsync temp jsonl %s: %w", tmpPath, err), cerr)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("migrate: close temp jsonl %s: %w", tmpPath, err)
	}
	return nil
}
