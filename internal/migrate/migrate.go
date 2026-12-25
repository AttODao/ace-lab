// Package migrate implements the read-only legacy archive importer (import-hermes)
// producing a frozen 0444 SQLite archive with FTS5 trigram indexing and an atomic
// 5-field unrecovered-message JSONL audit log.
package migrate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/oklog/ulid/v2"
	_ "modernc.org/sqlite"
)

const (
	// DriverName is the database/sql driver registered by modernc.org/sqlite.
	DriverName = "sqlite"
	// WithheldPrefix marks legacy withheld message placeholders eligible for 3-tier rescue.
	WithheldPrefix = "[Message withheld:"
	// UnrecoveredFilename is the JSONL audit log written inside outDataDir.
	UnrecoveredFilename = "migration-unrecovered.jsonl"
	// DefaultArchiveFilename is the default frozen archive filename inside <outDataDir>/db/.
	DefaultArchiveFilename = "hermes-archive.db"
	// DefaultProjectTokens assigns imported legacy sessions to Projectless General.
	DefaultProjectTokens = "proj:GENERAL"
)

// ImportOptions configures a single idempotent import-hermes run.
type ImportOptions struct {
	StateDBPath  string
	RunsDBPath   string
	KanbanDBPath string
	OutDataDir   string
	OutArchiveDB string
}

// ImportReport summarizes rows read, excluded, rescued, and archived.
type ImportReport struct {
	ArchiveDBPath       string
	UnrecoveredPath     string
	SessionsTotal       int
	SessionsArchived    int
	SessionsExcluded    int
	MessagesArchived    int
	RescuedTier1        int
	RescuedTier2        int
	RescuedTier3        int
	FlowRunsArchived    int
	FlowNodesArchived   int
	FlowEdgesArchived   int
	FlowEventsArchived  int
	KanbanTasksArchived int
}

type unrecoveredRecord struct {
	MessageID   int64   `json:"message_id"`
	SessionID   string  `json:"session_id"`
	Timestamp   float64 `json:"timestamp"`
	RawContent  string  `json:"raw_content"`
	RawMetadata *string `json:"raw_metadata"`
}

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

type flowRunRow struct {
	runID      string
	sessionID  sql.NullString
	project    sql.NullString
	title      sql.NullString
	repoPath   sql.NullString
	baseRef    sql.NullString
	status     sql.NullString
	createdAt  sql.NullFloat64
	updatedAt  sql.NullFloat64
	finishedAt sql.NullFloat64
}

type flowNodeRow struct {
	nodeID     string
	runID      sql.NullString
	project    sql.NullString
	title      sql.NullString
	kind       sql.NullString
	adapter    sql.NullString
	modelHint  sql.NullString
	status     sql.NullString
	startedAt  sql.NullFloat64
	finishedAt sql.NullFloat64
	updatedAt  sql.NullFloat64
	metaJSON   sql.NullString
}

type flowEdgeRow struct {
	srcNodeID string
	dstNodeID string
	runID     string
	edgeKind  sql.NullString
}

type flowEventRow struct {
	eventID     string
	runID       sql.NullString
	nodeID      sql.NullString
	ts          sql.NullFloat64
	kind        sql.NullString
	payloadJSON string
}

type kanbanTaskRow struct {
	id              string
	title           sql.NullString
	body            sql.NullString
	assignee        sql.NullString
	status          sql.NullString
	createdAt       sql.NullInt64
	rawJSON         string
	runsJSON        string
	commentsJSON    string
	eventsJSON      string
	linksJSON       string
	attachmentsJSON string
}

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

// RunCLI parses import-hermes CLI flags, executes ImportHermes, and writes a summary line.
func RunCLI(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("import-hermes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDB := fs.String("hermes-state-db", "", "path to legacy state.db (read-only)")
	runsDB := fs.String("hermes-runs-db", "", "optional path to legacy runs.db (read-only)")
	kanbanDB := fs.String("hermes-kanban-db", "", "optional path to legacy kanban.db (read-only)")
	outDataDir := fs.String("out-data-dir", "", "output ace-lab data directory")
	outArchiveDB := fs.String("out-archive-db", "", "optional output archive DB path (default <out-data-dir>/db/hermes-archive.db)")
	showHelp := fs.Bool("help", false, "show import-hermes help")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeCLIUsage(stdout)
		}
		return err
	}
	if *showHelp {
		return writeCLIUsage(stdout)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("migrate import-hermes: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	report, err := ImportHermes(context.Background(), ImportOptions{
		StateDBPath:  *stateDB,
		RunsDBPath:   *runsDB,
		KanbanDBPath: *kanbanDB,
		OutDataDir:   *outDataDir,
		OutArchiveDB: *outArchiveDB,
	})
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(
		stdout,
		"Archived %d/%d sessions (%d excluded), %d messages (rescued tier1=%d tier2=%d tier3=%d), %d flow runs, %d kanban tasks -> %s\n",
		report.SessionsArchived, report.SessionsTotal, report.SessionsExcluded,
		report.MessagesArchived, report.RescuedTier1, report.RescuedTier2, report.RescuedTier3,
		report.FlowRunsArchived, report.KanbanTasksArchived, report.ArchiveDBPath,
	)
	return werr
}

func writeCLIUsage(w io.Writer) error {
	_, err := fmt.Fprintln(w, `Usage: ace-migrate import-hermes \
  --hermes-state-db <path/to/state.db> \
  [--hermes-runs-db <path/to/runs.db>] \
  [--hermes-kanban-db <path/to/kanban.db>] \
  --out-data-dir <path/to/ace-lab-data> \
  [--out-archive-db <path/to/ace-lab-data/db/hermes-archive.db>]`)
	return err
}

func sqliteFileURI(absPath, query string) string {
	esc := strings.ReplaceAll(absPath, "%", "%25")
	esc = strings.ReplaceAll(esc, "?", "%3f")
	esc = strings.ReplaceAll(esc, "#", "%23")
	return "file:" + esc + "?" + query
}

func isReadOnlyOpenError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "readonly") ||
		strings.Contains(lower, "read-only") ||
		strings.Contains(lower, "cantopen") ||
		strings.Contains(lower, "unable to open")
}

func openReadOnlySQLite(ctx context.Context, srcPath string) (*sql.DB, error) {
	absPath, err := filepath.Abs(srcPath)
	if err != nil {
		return nil, fmt.Errorf("migrate: abs %s: %w", srcPath, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("migrate: stat source DB %s: %w", absPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("migrate: source DB %s is a directory", absPath)
	}

	probe := func(dsn string) (*sql.DB, error) {
		pool, oerr := sql.Open(DriverName, dsn)
		if oerr != nil {
			return nil, oerr
		}
		pool.SetMaxOpenConns(1)
		pool.SetMaxIdleConns(1)
		var qo int
		if qerr := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); qerr != nil {
			cerr := pool.Close()
			return nil, errors.Join(qerr, cerr)
		}
		if qo != 1 {
			cerr := pool.Close()
			return nil, errors.Join(fmt.Errorf("migrate: source %s query_only = %d, want 1", absPath, qo), cerr)
		}
		var name sql.NullString
		if serr := pool.QueryRowContext(ctx, "SELECT name FROM sqlite_master LIMIT 1;").Scan(&name); serr != nil && !errors.Is(serr, sql.ErrNoRows) {
			cerr := pool.Close()
			return nil, errors.Join(serr, cerr)
		}
		return pool, nil
	}

	primaryDSN := sqliteFileURI(absPath, "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	pool, err := probe(primaryDSN)
	if err == nil {
		return pool, nil
	}
	if !isReadOnlyOpenError(err) {
		return nil, fmt.Errorf("migrate: open read-only %s: %w", absPath, err)
	}
	immDSN := sqliteFileURI(absPath, "mode=ro&immutable=1&_pragma=query_only(1)")
	pool, immErr := probe(immDSN)
	if immErr != nil {
		return nil, fmt.Errorf("migrate: open read-only %s (immutable fallback failed after %v): %w", absPath, err, immErr)
	}
	return pool, nil
}

func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?;`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("migrate: check table %s: %w", name, err)
	}
	return true, nil
}

func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	// Only fixed, trusted table names are passed to PRAGMA table_info.
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+");")
	if err != nil {
		return nil, fmt.Errorf("migrate: table_info %s: %w", table, err)
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan table_info %s: %w", table, serr), cerr)
		}
		cols[name] = true
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate table_info %s: %w", table, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("migrate: close table_info %s: %w", table, cerr)
	}
	return cols, nil
}

func colExpr(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

// ImportHermes imports legacy state.db (and optional runs.db and kanban.db) read-only into an
// atomic 0444 SQLite archive plus an atomic 5-field migration-unrecovered.jsonl audit log.
func ImportHermes(ctx context.Context, opts ImportOptions) (report ImportReport, retErr error) {
	if strings.TrimSpace(opts.StateDBPath) == "" {
		return report, errors.New("migrate: --hermes-state-db is required")
	}
	if strings.TrimSpace(opts.OutDataDir) == "" {
		return report, errors.New("migrate: --out-data-dir is required")
	}

	absOutDataDir, err := filepath.Abs(opts.OutDataDir)
	if err != nil {
		return report, fmt.Errorf("migrate: abs out-data-dir: %w", err)
	}
	archivePath := strings.TrimSpace(opts.OutArchiveDB)
	if archivePath == "" {
		archivePath = filepath.Join(absOutDataDir, "db", DefaultArchiveFilename)
	} else {
		archivePath, err = filepath.Abs(archivePath)
		if err != nil {
			return report, fmt.Errorf("migrate: abs out-archive-db: %w", err)
		}
	}
	unrecoveredPath := filepath.Join(absOutDataDir, UnrecoveredFilename)
	report.ArchiveDBPath = archivePath
	report.UnrecoveredPath = unrecoveredPath

	// Open all source DBs read-only and read their contents before writing any output files.
	stateDB, err := openReadOnlySQLite(ctx, opts.StateDBPath)
	if err != nil {
		return report, err
	}
	defer func() {
		if cerr := stateDB.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close state.db: %w", cerr))
		}
	}()

	sessions, msgsBySession, err := readStateDB(ctx, stateDB)
	if err != nil {
		return report, err
	}

	var runs []flowRunRow
	var nodes []flowNodeRow
	var edges []flowEdgeRow
	var flowEvents []flowEventRow
	if strings.TrimSpace(opts.RunsDBPath) != "" {
		runsDB, rerr := openReadOnlySQLite(ctx, opts.RunsDBPath)
		if rerr != nil {
			return report, rerr
		}
		runs, nodes, edges, flowEvents, err = readRunsDB(ctx, runsDB)
		cerr := runsDB.Close()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close runs.db: %w", cerr))
		}
		if err != nil {
			return report, err
		}
	}

	var kanbanTasks []kanbanTaskRow
	if strings.TrimSpace(opts.KanbanDBPath) != "" {
		kanbanDB, kerr := openReadOnlySQLite(ctx, opts.KanbanDBPath)
		if kerr != nil {
			return report, kerr
		}
		kanbanTasks, err = readKanbanDB(ctx, kanbanDB)
		cerr := kanbanDB.Close()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close kanban.db: %w", cerr))
		}
		if err != nil {
			return report, err
		}
	}

	// Filter stub sessions and apply deterministic 3-tier rescue to preserved sessions.
	var keptSessions []sourceSession
	var keptMessages []archivedMessage
	var unrecovered []unrecoveredRecord
	report.SessionsTotal = len(sessions)

	for _, s := range sessions {
		rawMsgs := msgsBySession[s.id]
		if len(rawMsgs) == 0 {
			report.SessionsExcluded++
			continue
		}

		var candidateMsgs []archivedMessage
		var candidateUnrec []unrecoveredRecord
		t1, t2, t3 := 0, 0, 0
		substantiveTurns := 0

		for _, m := range rawMsgs {
			rescued, tier, rec := rescueMessage(m)
			if tier == 1 {
				t1++
			} else if tier == 2 {
				t2++
			} else if tier == 3 && rec != nil {
				t3++
				candidateUnrec = append(candidateUnrec, *rec)
			}
			if m.role == "assistant" && (strings.TrimSpace(rescued) != "" || (m.toolCalls.Valid && strings.TrimSpace(m.toolCalls.String) != "")) {
				substantiveTurns++
			}
			candidateMsgs = append(candidateMsgs, archivedMessage{
				id:          m.id,
				sessionID:   m.sessionID,
				role:        m.role,
				content:     rescued,
				toolCalls:   m.toolCalls,
				timestamp:   m.timestamp,
				active:      m.active,
				compacted:   m.compacted,
				rescuedTier: tier,
			})
		}

		isOrphanKanban := s.source.Valid && s.source.String == "kanban" &&
			s.endReason.Valid && (s.endReason.String == "ws_orphan_reap" || s.endReason.String == "startup_orphan_reap") &&
			substantiveTurns == 0
		if isOrphanKanban {
			report.SessionsExcluded++
			continue
		}

		keptSessions = append(keptSessions, s)
		keptMessages = append(keptMessages, candidateMsgs...)
		unrecovered = append(unrecovered, candidateUnrec...)
		report.RescuedTier1 += t1
		report.RescuedTier2 += t2
		report.RescuedTier3 += t3
	}

	sort.Slice(unrecovered, func(i, j int) bool {
		return unrecovered[i].MessageID < unrecovered[j].MessageID
	})

	report.SessionsArchived = len(keptSessions)
	report.MessagesArchived = len(keptMessages)
	report.FlowRunsArchived = len(runs)
	report.FlowNodesArchived = len(nodes)
	report.FlowEdgesArchived = len(edges)
	report.FlowEventsArchived = len(flowEvents)
	report.KanbanTasksArchived = len(kanbanTasks)

	// Create output directories before staging atomic temp files.
	if err := os.MkdirAll(absOutDataDir, 0o700); err != nil {
		return report, fmt.Errorf("migrate: mkdir out-data-dir %s: %w", absOutDataDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o700); err != nil {
		return report, fmt.Errorf("migrate: mkdir archive dir %s: %w", filepath.Dir(archivePath), err)
	}

	runID := ulid.Make().String()
	tmpArchive := archivePath + ".tmp-" + runID
	tmpJSONL := unrecoveredPath + ".tmp-" + runID
	archiveCommitted := false
	jsonlCommitted := false
	defer func() {
		if !archiveCommitted {
			removeIfExists(tmpArchive, &retErr)
			removeIfExists(tmpArchive+"-journal", &retErr)
			removeIfExists(tmpArchive+"-wal", &retErr)
			removeIfExists(tmpArchive+"-shm", &retErr)
		}
		if !jsonlCommitted {
			removeIfExists(tmpJSONL, &retErr)
		}
	}()

	if err := writeArchiveDB(ctx, tmpArchive, keptSessions, keptMessages, runs, nodes, edges, flowEvents, kanbanTasks); err != nil {
		return report, err
	}
	if err := writeUnrecoveredJSONL(tmpJSONL, unrecovered); err != nil {
		return report, err
	}
	if err := os.Chmod(tmpArchive, 0o444); err != nil {
		return report, fmt.Errorf("migrate: chmod 0444 %s: %w", tmpArchive, err)
	}
	if err := os.Rename(tmpArchive, archivePath); err != nil {
		return report, fmt.Errorf("migrate: rename archive %s -> %s: %w", tmpArchive, archivePath, err)
	}
	archiveCommitted = true
	if err := syncDir(filepath.Dir(archivePath)); err != nil {
		return report, err
	}

	if err := os.Rename(tmpJSONL, unrecoveredPath); err != nil {
		return report, fmt.Errorf("migrate: rename jsonl %s -> %s: %w", tmpJSONL, unrecoveredPath, err)
	}
	jsonlCommitted = true
	if err := syncDir(filepath.Dir(unrecoveredPath)); err != nil {
		return report, err
	}
	return report, nil
}

func removeIfExists(path string, retErr *error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		*retErr = errors.Join(*retErr, fmt.Errorf("migrate: cleanup temp %s: %w", path, err))
	}
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("migrate: open dir for fsync %s: %w", dir, err)
	}
	serr := f.Sync()
	cerr := f.Close()
	if serr != nil || cerr != nil {
		return errors.Join(
			wrapIfErr(serr, "migrate: fsync dir %s", dir),
			wrapIfErr(cerr, "migrate: close dir %s", dir),
		)
	}
	return nil
}

func wrapIfErr(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf(format+": %w", append(args, err)...)
}

func rescueMessage(m sourceMessage) (content string, tier int, rec *unrecoveredRecord) {
	if !m.content.Valid {
		return "", 0, nil
	}
	raw := m.content.String
	if !strings.HasPrefix(raw, WithheldPrefix) {
		return raw, 0, nil
	}

	var meta struct {
		WithheldPrompt *string `json:"withheld_prompt"`
		DisplayText    *string `json:"display_text"`
	}
	if m.displayMetadata.Valid && strings.TrimSpace(m.displayMetadata.String) != "" {
		if err := json.Unmarshal([]byte(m.displayMetadata.String), &meta); err == nil {
			if meta.WithheldPrompt != nil && strings.TrimSpace(*meta.WithheldPrompt) != "" {
				return *meta.WithheldPrompt, 1, nil
			}
			if meta.DisplayText != nil && strings.TrimSpace(*meta.DisplayText) != "" {
				return *meta.DisplayText, 2, nil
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

func readStateDB(ctx context.Context, stateDB *sql.DB) ([]sourceSession, map[string][]sourceMessage, error) {
	hasSessions, err := tableExists(ctx, stateDB, "sessions")
	if err != nil {
		return nil, nil, err
	}
	if !hasSessions {
		return nil, nil, errors.New("migrate: state.db missing required sessions table")
	}
	hasMessages, err := tableExists(ctx, stateDB, "messages")
	if err != nil {
		return nil, nil, err
	}
	if !hasMessages {
		return nil, nil, errors.New("migrate: state.db missing required messages table")
	}

	sessCols, err := tableColumns(ctx, stateDB, "sessions")
	if err != nil {
		return nil, nil, err
	}
	sessSQL := fmt.Sprintf(`
		SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s
		FROM sessions
		ORDER BY id ASC;`,
		colExpr(sessCols, "id", "''"),
		colExpr(sessCols, "source", "NULL"),
		colExpr(sessCols, "model", "NULL"),
		colExpr(sessCols, "title", "NULL"),
		colExpr(sessCols, "started_at", "NULL"),
		colExpr(sessCols, "ended_at", "NULL"),
		colExpr(sessCols, "end_reason", "NULL"),
		colExpr(sessCols, "last_activity_at", "NULL"),
		colExpr(sessCols, "message_count", "NULL"),
	)
	sRows, err := stateDB.QueryContext(ctx, sessSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: query state.db sessions: %w", err)
	}
	var sessions []sourceSession
	for sRows.Next() {
		var s sourceSession
		if serr := sRows.Scan(&s.id, &s.source, &s.model, &s.title, &s.startedAt, &s.endedAt, &s.endReason, &s.lastActivityAt, &s.messageCount); serr != nil {
			cerr := sRows.Close()
			return nil, nil, errors.Join(fmt.Errorf("migrate: scan session: %w", serr), cerr)
		}
		sessions = append(sessions, s)
	}
	if rerr := sRows.Err(); rerr != nil {
		cerr := sRows.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: iterate sessions: %w", rerr), cerr)
	}
	if cerr := sRows.Close(); cerr != nil {
		return nil, nil, fmt.Errorf("migrate: close sessions rows: %w", cerr)
	}

	msgCols, err := tableColumns(ctx, stateDB, "messages")
	if err != nil {
		return nil, nil, err
	}
	msgSQL := fmt.Sprintf(`
		SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s
		FROM messages
		ORDER BY session_id ASC, id ASC;`,
		colExpr(msgCols, "id", "rowid"),
		colExpr(msgCols, "session_id", "''"),
		colExpr(msgCols, "role", "''"),
		colExpr(msgCols, "content", "NULL"),
		colExpr(msgCols, "tool_calls", "NULL"),
		colExpr(msgCols, "tool_call_id", "NULL"),
		colExpr(msgCols, "timestamp", "0.0"),
		colExpr(msgCols, "display_metadata", "NULL"),
		colExpr(msgCols, "active", "1"),
		colExpr(msgCols, "compacted", "0"),
	)
	mRows, err := stateDB.QueryContext(ctx, msgSQL)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: query state.db messages: %w", err)
	}
	msgsBySession := make(map[string][]sourceMessage)
	for mRows.Next() {
		var m sourceMessage
		var role sql.NullString
		var ts sql.NullFloat64
		var active sql.NullInt64
		var compacted sql.NullInt64
		if serr := mRows.Scan(&m.id, &m.sessionID, &role, &m.content, &m.toolCalls, &m.toolCallID, &ts, &m.displayMetadata, &active, &compacted); serr != nil {
			cerr := mRows.Close()
			return nil, nil, errors.Join(fmt.Errorf("migrate: scan message: %w", serr), cerr)
		}
		if role.Valid {
			m.role = role.String
		}
		if ts.Valid {
			m.timestamp = ts.Float64
		}
		if active.Valid {
			m.active = active.Int64
		} else {
			m.active = 1
		}
		if compacted.Valid {
			m.compacted = compacted.Int64
		}
		msgsBySession[m.sessionID] = append(msgsBySession[m.sessionID], m)
	}
	if rerr := mRows.Err(); rerr != nil {
		cerr := mRows.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: iterate messages: %w", rerr), cerr)
	}
	if cerr := mRows.Close(); cerr != nil {
		return nil, nil, fmt.Errorf("migrate: close messages rows: %w", cerr)
	}
	return sessions, msgsBySession, nil
}

func readRunsDB(ctx context.Context, runsDB *sql.DB) ([]flowRunRow, []flowNodeRow, []flowEdgeRow, []flowEventRow, error) {
	var runs []flowRunRow
	if ok, err := tableExists(ctx, runsDB, "runs"); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		cols, cerr := tableColumns(ctx, runsDB, "runs")
		if cerr != nil {
			return nil, nil, nil, nil, cerr
		}
		q := fmt.Sprintf(`
			SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s
			FROM runs
			ORDER BY %s ASC;`,
			colExpr(cols, "run_id", "''"),
			colExpr(cols, "session_id", "NULL"),
			colExpr(cols, "project", "NULL"),
			colExpr(cols, "title", "NULL"),
			colExpr(cols, "repo_path", "NULL"),
			colExpr(cols, "base_ref", "NULL"),
			colExpr(cols, "status", "NULL"),
			colExpr(cols, "created_at", "NULL"),
			colExpr(cols, "updated_at", "NULL"),
			colExpr(cols, "finished_at", "NULL"),
			colExpr(cols, "run_id", "rowid"),
		)
		rows, qerr := runsDB.QueryContext(ctx, q)
		if qerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: query runs.db runs: %w", qerr)
		}
		for rows.Next() {
			var r flowRunRow
			if serr := rows.Scan(&r.runID, &r.sessionID, &r.project, &r.title, &r.repoPath, &r.baseRef, &r.status, &r.createdAt, &r.updatedAt, &r.finishedAt); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow run: %w", serr), cerr2)
			}
			runs = append(runs, r)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr2 := rows.Close()
			return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: iterate flow runs: %w", rerr), cerr2)
		}
		if cerr2 := rows.Close(); cerr2 != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: close flow runs rows: %w", cerr2)
		}
	}

	var nodes []flowNodeRow
	if ok, err := tableExists(ctx, runsDB, "nodes"); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		cols, cerr := tableColumns(ctx, runsDB, "nodes")
		if cerr != nil {
			return nil, nil, nil, nil, cerr
		}
		q := fmt.Sprintf(`
			SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s
			FROM nodes
			ORDER BY %s ASC;`,
			colExpr(cols, "node_id", "''"),
			colExpr(cols, "run_id", "NULL"),
			colExpr(cols, "project", "NULL"),
			colExpr(cols, "title", "NULL"),
			colExpr(cols, "kind", "NULL"),
			colExpr(cols, "adapter", "NULL"),
			colExpr(cols, "model_hint", "NULL"),
			colExpr(cols, "status", "NULL"),
			colExpr(cols, "started_at", "NULL"),
			colExpr(cols, "finished_at", "NULL"),
			colExpr(cols, "updated_at", "NULL"),
			colExpr(cols, "meta_json", "NULL"),
			colExpr(cols, "node_id", "rowid"),
		)
		rows, qerr := runsDB.QueryContext(ctx, q)
		if qerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: query runs.db nodes: %w", qerr)
		}
		for rows.Next() {
			var n flowNodeRow
			if serr := rows.Scan(&n.nodeID, &n.runID, &n.project, &n.title, &n.kind, &n.adapter, &n.modelHint, &n.status, &n.startedAt, &n.finishedAt, &n.updatedAt, &n.metaJSON); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow node: %w", serr), cerr2)
			}
			nodes = append(nodes, n)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr2 := rows.Close()
			return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: iterate flow nodes: %w", rerr), cerr2)
		}
		if cerr2 := rows.Close(); cerr2 != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: close flow nodes rows: %w", cerr2)
		}
	}

	var edges []flowEdgeRow
	if ok, err := tableExists(ctx, runsDB, "edges"); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		cols, cerr := tableColumns(ctx, runsDB, "edges")
		if cerr != nil {
			return nil, nil, nil, nil, cerr
		}
		q := fmt.Sprintf(`
			SELECT %s, %s, %s, %s
			FROM edges
			ORDER BY %s ASC, %s ASC, %s ASC;`,
			colExpr(cols, "src_node_id", "''"),
			colExpr(cols, "dst_node_id", "''"),
			colExpr(cols, "run_id", "''"),
			colExpr(cols, "edge_kind", "NULL"),
			colExpr(cols, "run_id", "rowid"),
			colExpr(cols, "src_node_id", "rowid"),
			colExpr(cols, "dst_node_id", "rowid"),
		)
		rows, qerr := runsDB.QueryContext(ctx, q)
		if qerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: query runs.db edges: %w", qerr)
		}
		for rows.Next() {
			var e flowEdgeRow
			if serr := rows.Scan(&e.srcNodeID, &e.dstNodeID, &e.runID, &e.edgeKind); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow edge: %w", serr), cerr2)
			}
			edges = append(edges, e)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr2 := rows.Close()
			return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: iterate flow edges: %w", rerr), cerr2)
		}
		if cerr2 := rows.Close(); cerr2 != nil {
			return nil, nil, nil, nil, fmt.Errorf("migrate: close flow edges rows: %w", cerr2)
		}
	}

	var events []flowEventRow
	if ok, err := tableExists(ctx, runsDB, "events"); err != nil {
		return nil, nil, nil, nil, err
	} else if ok {
		rawRows, rerr := readTableAsMaps(ctx, runsDB, "events")
		if rerr != nil {
			return nil, nil, nil, nil, rerr
		}
		for idx, m := range rawRows {
			evID := anyToString(m["event_id"])
			if evID == "" {
				evID = fmt.Sprintf("evt-%d", idx+1)
			}
			encoded, merr := json.Marshal(m)
			if merr != nil {
				return nil, nil, nil, nil, fmt.Errorf("migrate: marshal flow event %s: %w", evID, merr)
			}
			events = append(events, flowEventRow{
				eventID:     evID,
				runID:       anyToNullString(m["run_id"]),
				nodeID:      anyToNullString(m["node_id"]),
				ts:          anyToNullFloat(m["ts"]),
				kind:        anyToNullString(m["kind"]),
				payloadJSON: string(encoded),
			})
		}
		sort.Slice(events, func(i, j int) bool {
			return events[i].eventID < events[j].eventID
		})
	}
	return runs, nodes, edges, events, nil
}

func readKanbanDB(ctx context.Context, kanbanDB *sql.DB) ([]kanbanTaskRow, error) {
	ok, err := tableExists(ctx, kanbanDB, "tasks")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	taskMaps, err := readTableAsMaps(ctx, kanbanDB, "tasks")
	if err != nil {
		return nil, err
	}
	related := make(map[string]map[string][]map[string]any)
	for _, tbl := range []string{"task_runs", "task_comments", "task_events", "task_links", "task_attachments"} {
		exists, terr := tableExists(ctx, kanbanDB, tbl)
		if terr != nil {
			return nil, terr
		}
		if !exists {
			continue
		}
		tblRows, rerr := readTableAsMaps(ctx, kanbanDB, tbl)
		if rerr != nil {
			return nil, rerr
		}
		grouped := make(map[string][]map[string]any)
		for _, row := range tblRows {
			tid := anyToString(row["task_id"])
			if tid == "" {
				continue
			}
			grouped[tid] = append(grouped[tid], row)
		}
		related[tbl] = grouped
	}

	var out []kanbanTaskRow
	for _, m := range taskMaps {
		id := anyToString(m["id"])
		if id == "" {
			continue
		}
		title := anyToNullString(m["title"])
		body := anyToNullString(m["body"])
		if strings.TrimSpace(title.String) == "" && strings.TrimSpace(body.String) == "" {
			continue
		}
		rawJSON, merr := json.Marshal(m)
		if merr != nil {
			return nil, fmt.Errorf("migrate: marshal kanban task %s: %w", id, merr)
		}
		runsJSON, err := marshalRelated(related["task_runs"][id])
		if err != nil {
			return nil, err
		}
		commentsJSON, err := marshalRelated(related["task_comments"][id])
		if err != nil {
			return nil, err
		}
		eventsJSON, err := marshalRelated(related["task_events"][id])
		if err != nil {
			return nil, err
		}
		linksJSON, err := marshalRelated(related["task_links"][id])
		if err != nil {
			return nil, err
		}
		attachmentsJSON, err := marshalRelated(related["task_attachments"][id])
		if err != nil {
			return nil, err
		}
		out = append(out, kanbanTaskRow{
			id:              id,
			title:           title,
			body:            body,
			assignee:        anyToNullString(m["assignee"]),
			status:          anyToNullString(m["status"]),
			createdAt:       anyToNullInt(m["created_at"]),
			rawJSON:         string(rawJSON),
			runsJSON:        runsJSON,
			commentsJSON:    commentsJSON,
			eventsJSON:      eventsJSON,
			linksJSON:       linksJSON,
			attachmentsJSON: attachmentsJSON,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].id < out[j].id
	})
	return out, nil
}

func readTableAsMaps(ctx context.Context, db *sql.DB, table string) ([]map[string]any, error) {
	// Only fixed, trusted table names are passed here.
	rows, err := db.QueryContext(ctx, "SELECT * FROM "+table+";")
	if err != nil {
		return nil, fmt.Errorf("migrate: query %s: %w", table, err)
	}
	cols, err := rows.Columns()
	if err != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: columns %s: %w", table, err), cerr)
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if serr := rows.Scan(ptrs...); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan %s: %w", table, serr), cerr)
		}
		rec := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				rec[c] = string(b)
			} else {
				rec[c] = vals[i]
			}
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate %s: %w", table, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("migrate: close %s rows: %w", table, cerr)
	}
	return out, nil
}

func marshalRelated(items []map[string]any) (string, error) {
	if len(items) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("migrate: marshal related rows: %w", err)
	}
	return string(b), nil
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func anyToNullString(v any) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: anyToString(v), Valid: true}
}

func anyToNullFloat(v any) sql.NullFloat64 {
	switch x := v.(type) {
	case float64:
		return sql.NullFloat64{Float64: x, Valid: true}
	case float32:
		return sql.NullFloat64{Float64: float64(x), Valid: true}
	case int64:
		return sql.NullFloat64{Float64: float64(x), Valid: true}
	case int:
		return sql.NullFloat64{Float64: float64(x), Valid: true}
	default:
		return sql.NullFloat64{}
	}
}

func anyToNullInt(v any) sql.NullInt64 {
	switch x := v.(type) {
	case int64:
		return sql.NullInt64{Int64: x, Valid: true}
	case int:
		return sql.NullInt64{Int64: int64(x), Valid: true}
	case float64:
		return sql.NullInt64{Int64: int64(x), Valid: true}
	default:
		return sql.NullInt64{}
	}
}

func sessionUpdatedAt(s sourceSession) int64 {
	if s.lastActivityAt.Valid && s.lastActivityAt.Float64 > 0 {
		return int64(s.lastActivityAt.Float64)
	}
	if s.endedAt.Valid && s.endedAt.Float64 > 0 {
		return int64(s.endedAt.Float64)
	}
	if s.startedAt.Valid && s.startedAt.Float64 > 0 {
		return int64(s.startedAt.Float64)
	}
	return 0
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
) (retErr error) {
	dsn := sqliteFileURI(tmpPath, "_pragma=journal_mode(DELETE)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)")
	archDB, err := sql.Open(DriverName, dsn)
	if err != nil {
		return fmt.Errorf("migrate: open temp archive %s: %w", tmpPath, err)
	}
	archDB.SetMaxOpenConns(1)
	archDB.SetMaxIdleConns(1)
	defer func() {
		if cerr := archDB.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close temp archive %s: %w", tmpPath, cerr))
		}
	}()

	var fk int
	if err := archDB.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
		return fmt.Errorf("migrate: verify archive foreign_keys: %w", err)
	}
	if fk != 1 {
		return fmt.Errorf("migrate: archive foreign_keys = %d, want 1", fk)
	}

	if _, err := archDB.ExecContext(ctx, archiveSchemaSQL); err != nil {
		return fmt.Errorf("migrate: create archive schema: %w", err)
	}

	tx, err := archDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrate: begin archive tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("migrate: rollback archive tx: %w", rerr))
			}
		}
	}()

	titleBySession := make(map[string]string, len(sessions))
	msgCountBySession := make(map[string]int, len(sessions))
	for _, m := range messages {
		msgCountBySession[m.sessionID]++
	}

	for _, s := range sessions {
		if s.title.Valid {
			titleBySession[s.id] = s.title.String
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_sessions(
				id, source, model, title, project_tokens, started_at, ended_at, end_reason, message_count, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			s.id, s.source, s.model, s.title, DefaultProjectTokens,
			s.startedAt, s.endedAt, s.endReason, msgCountBySession[s.id], sessionUpdatedAt(s),
		); err != nil {
			return fmt.Errorf("migrate: insert archived_session %s: %w", s.id, err)
		}
	}

	for _, m := range messages {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_messages(
				id, session_id, role, content, tool_calls, timestamp, active, compacted, rescued_tier
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			m.id, m.sessionID, m.role, m.content, m.toolCalls, m.timestamp, m.active, m.compacted, m.rescuedTier,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_message %d: %w", m.id, err)
		}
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

	for _, r := range runs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_runs(
				run_id, session_id, project, title, repo_path, base_ref, status, created_at, updated_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			r.runID, r.sessionID, r.project, r.title, r.repoPath, r.baseRef, r.status, r.createdAt, r.updatedAt, r.finishedAt,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_flow_run %s: %w", r.runID, err)
		}
	}

	for _, n := range nodes {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_nodes(
				node_id, run_id, project, title, kind, adapter, model_hint, status, started_at, finished_at, updated_at, meta_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			n.nodeID, n.runID, n.project, n.title, n.kind, n.adapter, n.modelHint, n.status, n.startedAt, n.finishedAt, n.updatedAt, n.metaJSON,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_flow_node %s: %w", n.nodeID, err)
		}
	}

	for _, e := range edges {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_edges(src_node_id, dst_node_id, run_id, edge_kind)
			VALUES (?, ?, ?, ?);`,
			e.srcNodeID, e.dstNodeID, e.runID, e.edgeKind,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_flow_edge %s->%s: %w", e.srcNodeID, e.dstNodeID, err)
		}
	}

	for _, ev := range events {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_events(event_id, run_id, node_id, ts, kind, payload_json)
			VALUES (?, ?, ?, ?, ?, ?);`,
			ev.eventID, ev.runID, ev.nodeID, ev.ts, ev.kind, ev.payloadJSON,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_flow_event %s: %w", ev.eventID, err)
		}
	}

	for _, t := range kanbanTasks {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archived_kanban_tasks(
				id, title, body, assignee, status, created_at, raw_json,
				runs_json, comments_json, events_json, links_json, attachments_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			t.id, t.title, t.body, t.assignee, t.status, t.createdAt, t.rawJSON,
			t.runsJSON, t.commentsJSON, t.eventsJSON, t.linksJSON, t.attachmentsJSON,
		); err != nil {
			return fmt.Errorf("migrate: insert archived_kanban_task %s: %w", t.id, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO archived_events_fts(archived_events_fts) VALUES('optimize');`); err != nil {
		return fmt.Errorf("migrate: optimize archived_events_fts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate: commit archive tx: %w", err)
	}
	committed = true

	if _, err := archDB.ExecContext(ctx, `VACUUM;`); err != nil {
		return fmt.Errorf("migrate: vacuum archive: %w", err)
	}
	return nil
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
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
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
