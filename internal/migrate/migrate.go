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
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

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
	CorruptRanges       []string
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
	fs.Usage = func() {}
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

func isCorruptSQLiteError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "corrupt") ||
		strings.Contains(lower, "malformed") ||
		strings.Contains(lower, "database disk image")
}

func copyFileReadOnly(srcPath, dstPath string) (retErr error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("migrate: open %s: %w", srcPath, err)
	}
	defer func() {
		if cerr := in.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close %s: %w", srcPath, cerr))
		}
	}()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("migrate: create staged copy %s: %w", dstPath, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		cerr := out.Close()
		return errors.Join(fmt.Errorf("migrate: copy %s -> %s: %w", srcPath, dstPath, err), cerr)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("migrate: close staged copy %s: %w", dstPath, err)
	}
	return nil
}

func nonEmptyFileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir() && info.Size() > 0, nil
}

func openReadOnlySQLite(ctx context.Context, srcPath string) (*sql.DB, func() error, error) {
	absPath, err := filepath.Abs(srcPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: abs %s: %w", srcPath, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat source DB %s: %w", absPath, err)
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("migrate: source DB %s is a directory", absPath)
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: resolve symlinks %s: %w", absPath, err)
	}

	hasWAL, err := nonEmptyFileExists(realPath + "-wal")
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat wal %s-wal: %w", realPath, err)
	}
	hasJournal, err := nonEmptyFileExists(realPath + "-journal")
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat journal %s-journal: %w", realPath, err)
	}

	if hasWAL || hasJournal {
		stagingDir, merr := os.MkdirTemp("", "ace-migrate-src-*")
		if merr != nil {
			return nil, nil, fmt.Errorf("migrate: create staging dir: %w", merr)
		}
		if cerr := os.Chmod(stagingDir, 0o700); cerr != nil {
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(fmt.Errorf("migrate: chmod staging dir: %w", cerr), rerr)
		}
		stagedDB := filepath.Join(stagingDir, "source.db")
		if cerr := copyFileReadOnly(realPath, stagedDB); cerr != nil {
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(cerr, rerr)
		}
		if hasWAL {
			if cerr := copyFileReadOnly(realPath+"-wal", stagedDB+"-wal"); cerr != nil {
				rerr := os.RemoveAll(stagingDir)
				return nil, nil, errors.Join(cerr, rerr)
			}
		}
		if hasJournal {
			if cerr := copyFileReadOnly(realPath+"-journal", stagedDB+"-journal"); cerr != nil {
				rerr := os.RemoveAll(stagingDir)
				return nil, nil, errors.Join(cerr, rerr)
			}
		}
		// Open staged copy with write access first so SQLite replays/recovers uncheckpointed
		// WAL or rollback-journal frames, then lock the single connection to query_only = 1.
		dsn := sqliteFileURI(stagedDB, "_pragma=busy_timeout(5000)")
		pool, oerr := sql.Open(DriverName, dsn)
		if oerr != nil {
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(fmt.Errorf("migrate: open staged DB %s: %w", stagedDB, oerr), rerr)
		}
		pool.SetMaxOpenConns(1)
		pool.SetMaxIdleConns(1)
		var name sql.NullString
		if serr := pool.QueryRowContext(ctx, "SELECT name FROM sqlite_master LIMIT 1;").Scan(&name); serr != nil && !errors.Is(serr, sql.ErrNoRows) {
			cerr := pool.Close()
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(fmt.Errorf("migrate: recover staged DB %s: %w", absPath, serr), cerr, rerr)
		}
		if _, perr := pool.ExecContext(ctx, "PRAGMA query_only = 1;"); perr != nil {
			cerr := pool.Close()
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(fmt.Errorf("migrate: set query_only on staged DB %s: %w", absPath, perr), cerr, rerr)
		}
		var qo int
		if qerr := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); qerr != nil || qo != 1 {
			cerr := pool.Close()
			rerr := os.RemoveAll(stagingDir)
			if qerr != nil {
				return nil, nil, errors.Join(fmt.Errorf("migrate: verify query_only on staged DB %s: %w", absPath, qerr), cerr, rerr)
			}
			return nil, nil, errors.Join(fmt.Errorf("migrate: staged source %s query_only = %d, want 1", absPath, qo), cerr, rerr)
		}
		closer := func() error {
			cerr := pool.Close()
			rerr := os.RemoveAll(stagingDir)
			return errors.Join(cerr, rerr)
		}
		return pool, closer, nil
	}

	// No non-empty companion -wal or -journal: open directly with immutable=1 so SQLite
	// never creates -shm or -wal in the source directory (whether 0555 or 0755).
	immDSN := sqliteFileURI(realPath, "mode=ro&immutable=1&_pragma=query_only(1)")
	pool, oerr := sql.Open(DriverName, immDSN)
	if oerr != nil {
		return nil, nil, fmt.Errorf("migrate: open read-only %s: %w", absPath, oerr)
	}
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	var qo int
	if qerr := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); qerr != nil {
		cerr := pool.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: verify query_only %s: %w", absPath, qerr), cerr)
	}
	if qo != 1 {
		cerr := pool.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: source %s query_only = %d, want 1", absPath, qo), cerr)
	}
	var name sql.NullString
	if serr := pool.QueryRowContext(ctx, "SELECT name FROM sqlite_master LIMIT 1;").Scan(&name); serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		cerr := pool.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: probe source %s: %w", absPath, serr), cerr)
	}
	return pool, pool.Close, nil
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

	// Guard against overwriting any source database via --out-archive-db.
	if err := checkOutputSourceCollision(archivePath, opts.StateDBPath, opts.RunsDBPath, opts.KanbanDBPath); err != nil {
		return report, err
	}

	// Open all source DBs read-only and read their contents before writing any output files.
	stateDB, closeState, err := openReadOnlySQLite(ctx, opts.StateDBPath)
	if err != nil {
		return report, err
	}
	defer func() {
		if cerr := closeState(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close state.db: %w", cerr))
		}
	}()

	sessions, msgsBySession, corruptRanges, err := readStateDB(ctx, stateDB)
	if err != nil {
		return report, err
	}
	report.CorruptRanges = corruptRanges

	var runs []flowRunRow
	var nodes []flowNodeRow
	var edges []flowEdgeRow
	var flowEvents []flowEventRow
	if strings.TrimSpace(opts.RunsDBPath) != "" {
		runsDB, closeRuns, rerr := openReadOnlySQLite(ctx, opts.RunsDBPath)
		if rerr != nil {
			return report, rerr
		}
		runs, nodes, edges, flowEvents, err = readRunsDB(ctx, runsDB)
		cerr := closeRuns()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close runs.db: %w", cerr))
		}
		if err != nil {
			return report, err
		}
	}

	var kanbanTasks []kanbanTaskRow
	if strings.TrimSpace(opts.KanbanDBPath) != "" {
		kanbanDB, closeKanban, kerr := openReadOnlySQLite(ctx, opts.KanbanDBPath)
		if kerr != nil {
			return report, kerr
		}
		kanbanTasks, err = readKanbanDB(ctx, kanbanDB)
		cerr := closeKanban()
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
		delete(msgsBySession, s.id)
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

	counts, err := writeArchiveDB(ctx, tmpArchive, keptSessions, keptMessages, runs, nodes, edges, flowEvents, kanbanTasks)
	if err != nil {
		return report, err
	}
	report.SessionsArchived = counts.sessions
	report.MessagesArchived = counts.messages
	report.FlowRunsArchived = counts.flowRuns
	report.FlowNodesArchived = counts.flowNodes
	report.FlowEdgesArchived = counts.flowEdges
	report.FlowEventsArchived = counts.flowEvents
	report.KanbanTasksArchived = counts.kanbanTasks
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

	if err := os.Chmod(tmpJSONL, 0o600); err != nil {
		return report, fmt.Errorf("migrate: chmod 0600 %s: %w", tmpJSONL, err)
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

func checkOutputSourceCollision(archivePath string, sourcePaths ...string) error {
	outInfo, err := os.Stat(archivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("migrate: stat out-archive-db %s: %w", archivePath, err)
	}
	for _, src := range sourcePaths {
		if strings.TrimSpace(src) == "" {
			continue
		}
		srcInfo, serr := os.Stat(src)
		if serr != nil {
			continue
		}
		if os.SameFile(outInfo, srcInfo) {
			return fmt.Errorf("migrate: --out-archive-db (%s) must not overwrite source DB (%s)", archivePath, src)
		}
	}
	return nil
}

func sanitizeNullFloat(nf sql.NullFloat64) sql.NullFloat64 {
	if !nf.Valid || math.IsNaN(nf.Float64) || math.IsInf(nf.Float64, 0) {
		return sql.NullFloat64{}
	}
	return nf
}

func sanitizeRequiredFloat(nf sql.NullFloat64) float64 {
	if !nf.Valid || math.IsNaN(nf.Float64) || math.IsInf(nf.Float64, 0) {
		return 0.0
	}
	return nf.Float64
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
			colExpr(cols, "run_id", "NULL"),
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
			var runID sql.NullString
			if serr := rows.Scan(&runID, &r.sessionID, &r.project, &r.title, &r.repoPath, &r.baseRef, &r.status, &r.createdAt, &r.updatedAt, &r.finishedAt); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow run: %w", serr), cerr2)
			}
			if !runID.Valid || strings.TrimSpace(runID.String) == "" {
				continue
			}
			r.runID = runID.String
			r.createdAt = sanitizeNullFloat(r.createdAt)
			r.updatedAt = sanitizeNullFloat(r.updatedAt)
			r.finishedAt = sanitizeNullFloat(r.finishedAt)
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
			colExpr(cols, "node_id", "NULL"),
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
			var nodeID sql.NullString
			if serr := rows.Scan(&nodeID, &n.runID, &n.project, &n.title, &n.kind, &n.adapter, &n.modelHint, &n.status, &n.startedAt, &n.finishedAt, &n.updatedAt, &n.metaJSON); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow node: %w", serr), cerr2)
			}
			if !nodeID.Valid || strings.TrimSpace(nodeID.String) == "" {
				continue
			}
			n.nodeID = nodeID.String
			n.startedAt = sanitizeNullFloat(n.startedAt)
			n.finishedAt = sanitizeNullFloat(n.finishedAt)
			n.updatedAt = sanitizeNullFloat(n.updatedAt)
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
			colExpr(cols, "src_node_id", "NULL"),
			colExpr(cols, "dst_node_id", "NULL"),
			colExpr(cols, "run_id", "NULL"),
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
			var srcNodeID, dstNodeID, runID sql.NullString
			if serr := rows.Scan(&srcNodeID, &dstNodeID, &runID, &e.edgeKind); serr != nil {
				cerr2 := rows.Close()
				return nil, nil, nil, nil, errors.Join(fmt.Errorf("migrate: scan flow edge: %w", serr), cerr2)
			}
			if !srcNodeID.Valid || strings.TrimSpace(srcNodeID.String) == "" ||
				!dstNodeID.Valid || strings.TrimSpace(dstNodeID.String) == "" ||
				!runID.Valid || strings.TrimSpace(runID.String) == "" {
				continue
			}
			e.srcNodeID = srcNodeID.String
			e.dstNodeID = dstNodeID.String
			e.runID = runID.String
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
		seenEventIDs := make(map[string]bool, len(rawRows))
		for _, m := range rawRows {
			if id := strings.TrimSpace(anyToString(m["event_id"])); id != "" {
				seenEventIDs[id] = true
			}
		}
		synthCounter := 1
		for _, m := range rawRows {
			evID := strings.TrimSpace(anyToString(m["event_id"]))
			if evID == "" {
				for {
					cand := fmt.Sprintf("evt-%d", synthCounter)
					synthCounter++
					if !seenEventIDs[cand] {
						evID = cand
						seenEventIDs[evID] = true
						break
					}
				}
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
			tid := strings.TrimSpace(anyToString(row["task_id"]))
			if tid == "" {
				continue
			}
			grouped[tid] = append(grouped[tid], row)
		}
		related[tbl] = grouped
	}

	var out []kanbanTaskRow
	for _, m := range taskMaps {
		id := strings.TrimSpace(anyToString(m["id"]))
		if id == "" {
			continue
		}
		title := anyToNullString(m["title"])
		body := anyToNullString(m["body"])
		description := anyToNullString(m["description"])
		hasRelated := len(related["task_runs"][id]) > 0 ||
			len(related["task_comments"][id]) > 0 ||
			len(related["task_events"][id]) > 0 ||
			len(related["task_links"][id]) > 0 ||
			len(related["task_attachments"][id]) > 0
		if strings.TrimSpace(title.String) == "" &&
			strings.TrimSpace(body.String) == "" &&
			strings.TrimSpace(description.String) == "" &&
			!hasRelated {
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
			switch v := vals[i].(type) {
			case []byte:
				if utf8.Valid(v) {
					rec[c] = string(v)
				} else {
					rec[c] = append([]byte(nil), v...)
				}
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					rec[c] = nil
				} else {
					rec[c] = v
				}
			case float32:
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					rec[c] = nil
				} else {
					rec[c] = v
				}
			default:
				rec[c] = v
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
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return sql.NullFloat64{}
		}
		return sql.NullFloat64{Float64: x, Valid: true}
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return sql.NullFloat64{}
		}
		return sql.NullFloat64{Float64: f, Valid: true}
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
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return sql.NullInt64{}
		}
		return sql.NullInt64{Int64: int64(x), Valid: true}
	default:
		return sql.NullInt64{}
	}
}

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

	var fk int
	if err := archDB.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
		return counts, fmt.Errorf("migrate: verify archive foreign_keys: %w", err)
	}
	if fk != 1 {
		return counts, fmt.Errorf("migrate: archive foreign_keys = %d, want 1", fk)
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
			return counts, fmt.Errorf("migrate: insert archived_session %s: %w", s.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_session %s: %w", s.id, aerr)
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
			return counts, fmt.Errorf("migrate: insert archived_message %d: %w", m.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_message %d: %w", m.id, aerr)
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
			return counts, fmt.Errorf("migrate: insert archived_events_fts msg %d: %w", m.id, err)
		}
	}

	for _, r := range runs {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO archived_flow_runs(
				run_id, session_id, project, title, repo_path, base_ref, status, created_at, updated_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(run_id) DO NOTHING;`,
			r.runID, r.sessionID, r.project, r.title, r.repoPath, r.baseRef, r.status, r.createdAt, r.updatedAt, r.finishedAt,
		)
		if err != nil {
			return counts, fmt.Errorf("migrate: insert archived_flow_run %s: %w", r.runID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_flow_run %s: %w", r.runID, aerr)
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
			return counts, fmt.Errorf("migrate: insert archived_flow_node %s: %w", n.nodeID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_flow_node %s: %w", n.nodeID, aerr)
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
			return counts, fmt.Errorf("migrate: insert archived_flow_edge %s->%s: %w", e.srcNodeID, e.dstNodeID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_flow_edge %s->%s: %w", e.srcNodeID, e.dstNodeID, aerr)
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
			return counts, fmt.Errorf("migrate: insert archived_flow_event %s: %w", ev.eventID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_flow_event %s: %w", ev.eventID, aerr)
		}
		counts.flowEvents += int(affected)
	}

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
			return counts, fmt.Errorf("migrate: insert archived_kanban_task %s: %w", t.id, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return counts, fmt.Errorf("migrate: rows affected archived_kanban_task %s: %w", t.id, aerr)
		}
		counts.kanbanTasks += int(affected)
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
