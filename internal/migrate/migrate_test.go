package migrate_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/migrate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/server"
	_ "modernc.org/sqlite"
)

func isolateMigrateEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	return base
}

func execSQLOrFatal(t *testing.T, conn *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(stmt, args...); err != nil {
		t.Fatalf("exec SQL failed: %v\nstmt: %s", err, stmt)
	}
}

func openSeedDB(t *testing.T, path string, wal bool) *sql.DB {
	t.Helper()
	mode := "DELETE"
	if wal {
		mode = "WAL"
	}
	dsn := "file:" + path + "?_pragma=journal_mode(" + mode + ")&_pragma=foreign_keys(1)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open seed db %s: %v", path, err)
	}
	conn.SetMaxOpenConns(1)
	return conn
}

func closeDBOrFatal(t *testing.T, conn *sql.DB, label string) {
	t.Helper()
	if err := conn.Close(); err != nil {
		t.Fatalf("close %s: %v", label, err)
	}
}

func seedRealisticLegacyDBs(t *testing.T, dir string, walState bool) (statePath, runsPath, kanbanPath string) {
	t.Helper()
	statePath = filepath.Join(dir, "state.db")
	runsPath = filepath.Join(dir, "runs.db")
	kanbanPath = filepath.Join(dir, "kanban.db")

	stateDB := openSeedDB(t, statePath, walState)
	execSQLOrFatal(t, stateDB, `
		CREATE TABLE sessions (
			id TEXT,
			source TEXT,
			model TEXT,
			title TEXT,
			started_at REAL,
			ended_at REAL,
			last_activity_at REAL,
			message_count INTEGER,
			end_reason TEXT
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT,
			role TEXT,
			content TEXT,
			tool_calls TEXT,
			tool_call_id TEXT,
			timestamp REAL,
			display_metadata TEXT,
			active INTEGER,
			compacted INTEGER
		);
	`)

	// Session s-rescue: normal turns, NULL content tool turn, non-prefix substring, Tier 1, Tier 2, Tier 3a (NULL), Tier 3b (corrupt JSON).
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-rescue", "interactive", "demo-model-1", "充電上限の履歴", 1700000100.25, 1700000200.5, 1700000300.75, 7, "completed",
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		10, "s-rescue", "user", "充電上限の履歴を確認", nil, nil, 1700000101.1, nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		11, "s-rescue", "tool", nil, nil, "tc-1", 1700000102.2, nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		12, "s-rescue", "assistant", "Discussing [Message withheld: policy] behavior", nil, nil, 1700000103.3, nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		101, "s-rescue", "user", "[Message withheld: policy]", nil, nil, 1700000104.4, `{"withheld_prompt":"secret-free prompt 1","display_text":"fallback 1"}`, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		102, "s-rescue", "user", "[Message withheld: policy]", nil, nil, 1700000105.5, "{\"withheld_prompt\":\"  \\t\\n \",\"display_text\":\"tier2 充電上限 recovered\"}", 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		103, "s-rescue", "user", "[Message withheld: policy]", nil, nil, 1700000106.6, nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		104, "s-rescue", "user", "[Message withheld: policy]", nil, nil, 1700000107.7, "{bad", 1, 0,
	)

	// Active kanban session with 12 substantive messages -> MUST be preserved.
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-kanban-active", "kanban", "demo-model-2", "Real kanban task session", 1700000400.0, 1700000500.0, 1700000550.0, 12, "completed",
	)
	for i := 1; i <= 12; i++ {
		role := "user"
		content := "task turn"
		if i%2 == 0 {
			role = "assistant"
			content = "substantive answer"
		}
		execSQLOrFatal(t, stateDB,
			`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			200+i, "s-kanban-active", role, content, nil, nil, 1700000400.0+float64(i), nil, 1, 0,
		)
	}

	// Empty stub session (header falsely claims message_count=5, actual=0) -> excluded.
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-empty-header-lie", "interactive", nil, "Ghost session", 1700000600.0, nil, nil, 5, nil,
	)

	// Orphan kanban reap stubs with 0 substantive assistant turns -> excluded.
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-orphan-ws", "kanban", nil, "WS orphan", 1700000700.0, 1700000710.0, 1700000710.0, 1, "ws_orphan_reap",
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		301, "s-orphan-ws", "user", "unanswered prompt", nil, nil, 1700000701.0, nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-orphan-startup", "kanban", nil, "Startup orphan", 1700000800.0, 1700000810.0, 1700000810.0, 1, "startup_orphan_reap",
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		302, "s-orphan-startup", "assistant", "   ", nil, nil, 1700000801.0, nil, 1, 0,
	)

	// Edge case: ws_orphan_reap with content=NULL, tool_calls!="" substantive assistant turn -> MUST be preserved.
	// Bind real math.NaN() and math.Inf(-1) onto kept session & message to verify archive sanitization.
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"s-orphan-with-work", "kanban", "demo-model-3", "Interrupted after tool call", math.NaN(), math.Inf(-1), nil, 2, "ws_orphan_reap",
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		401, "s-orphan-with-work", "user", "start work", nil, nil, math.NaN(), nil, 1, 0,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		402, "s-orphan-with-work", "assistant", nil, `[{"id":"tc-9","name":"ace_read"}]`, nil, 1700000902.0, nil, 1, 0,
	)

	// Nullable legacy ID rows and non-finite REAL must be skipped/sanitized safely without crashing.
	execSQLOrFatal(t, stateDB,
		`INSERT INTO sessions(id, source, model, title, started_at, ended_at, last_activity_at, message_count, end_reason) VALUES (NULL, 'cli', NULL, 'Null ID session', 9e999, NULL, NULL, 1, NULL)`,
	)
	execSQLOrFatal(t, stateDB,
		`INSERT INTO messages(id, session_id, role, content, tool_calls, tool_call_id, timestamp, display_metadata, active, compacted) VALUES (499, NULL, 'user', 'orphan null session_id', NULL, NULL, 9e999, NULL, 1, 0)`,
	)

	if walState {
		execSQLOrFatal(t, stateDB, `PRAGMA wal_checkpoint(FULL);`)
	}
	closeDBOrFatal(t, stateDB, "state.db")

	runsDB := openSeedDB(t, runsPath, false)
	execSQLOrFatal(t, runsDB, `
		CREATE TABLE runs (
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
		CREATE TABLE nodes (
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
		CREATE TABLE edges (
			src_node_id TEXT,
			dst_node_id TEXT,
			run_id TEXT,
			edge_kind TEXT
		);
		CREATE TABLE events (
			event_id TEXT PRIMARY KEY,
			run_id TEXT,
			node_id TEXT,
			ts REAL,
			kind TEXT,
			detail TEXT
		);
		INSERT INTO runs VALUES ('run-1', 's-kanban-active', 'demo', 'Build wave', '/repo', 'main', 'completed', 1700001000.5, 1700001010.5, 1700001020.5);
		INSERT INTO nodes VALUES ('node-1', 'run-1', 'demo', 'Implement', 'agent', 'acp', 'm1', 'done', 1700001001.0, 1700001005.0, 1700001005.0, '{}');
		INSERT INTO nodes VALUES ('node-2', 'run-1', 'demo', 'Verify', 'exec', 'offload', '', 'done', 1700001006.0, 1700001010.0, 1700001010.0, '{}');
		INSERT INTO edges VALUES ('node-1', 'node-2', 'run-1', 'depends_on');
		INSERT INTO edges VALUES ('node-1', 'node-2', 'run-1', 'depends_on');
		INSERT INTO edges VALUES (NULL, 'node-2', 'run-1', 'depends_on');
		INSERT INTO events VALUES ('ev-1', 'run-1', 'node-2', 1700001010.25, 'done', 'exit=0');
	`)
	closeDBOrFatal(t, runsDB, "runs.db")

	kanbanDB := openSeedDB(t, kanbanPath, false)
	execSQLOrFatal(t, kanbanDB, `
		CREATE TABLE tasks (
			id TEXT PRIMARY KEY,
			title TEXT,
			body TEXT,
			description TEXT,
			assignee TEXT,
			status TEXT,
			created_at INTEGER,
			score REAL
		);
		CREATE TABLE task_runs (
			id TEXT PRIMARY KEY,
			task_id TEXT,
			status TEXT
		);
		CREATE TABLE task_comments (
			id TEXT PRIMARY KEY,
			task_id TEXT,
			author TEXT,
			body TEXT
		);
		CREATE TABLE task_attachments (
			id TEXT PRIMARY KEY,
			task_id TEXT,
			payload BLOB
		);
		INSERT INTO tasks VALUES ('task-empty', '   ', '', '', 'worker', 'pending', 1700002001, 0.0);
		INSERT INTO task_runs VALUES ('tr-1', 'task-1', 'ok');
		INSERT INTO task_comments VALUES ('tc-1', 'task-1', 'owner', 'verified');
	`)
	execSQLOrFatal(t, kanbanDB,
		`INSERT INTO tasks(id, title, body, description, assignee, status, created_at, score) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"task-1", "Fix slider", "Details here", nil, "worker", "done", 1700002000, math.NaN(),
	)
	execSQLOrFatal(t, kanbanDB,
		`INSERT INTO tasks(id, title, body, description, assignee, status, created_at, score) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"task-desc-only", "   ", "", "Recovered from description only", "worker", "open", 1700002002, math.Inf(-1),
	)
	execSQLOrFatal(t, kanbanDB,
		`INSERT INTO task_attachments(id, task_id, payload) VALUES (?, ?, ?)`,
		"ta-bin-1", "task-1", []byte{0xff, 0xfe, 0x00, 0x80, 0x42},
	)
	closeDBOrFatal(t, kanbanDB, "kanban.db")
	return statePath, runsPath, kanbanPath
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestMigrateImportHermesRealSchema3TierRescueNonDestructiveKanbanAnd5FieldJSONL(t *testing.T) {
	tmp := isolateMigrateEnv(t)
	srcDir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	statePath, runsPath, kanbanPath := seedRealisticLegacyDBs(t, srcDir, false)
	outDir := filepath.Join(tmp, "out")

	report, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath:  statePath,
		RunsDBPath:   runsPath,
		KanbanDBPath: kanbanPath,
		OutDataDir:   outDir,
	})
	if err != nil {
		t.Fatalf("ImportHermes failed: %v", err)
	}

	if report.SessionsTotal != 6 || report.SessionsArchived != 3 || report.SessionsExcluded != 3 {
		t.Fatalf("unexpected session counts: %+v", report)
	}
	if report.RescuedTier1 != 1 || report.RescuedTier2 != 1 || report.RescuedTier3 != 2 {
		t.Fatalf("unexpected rescue counts: %+v", report)
	}
	if report.FlowRunsArchived != 1 || report.FlowNodesArchived != 2 || report.FlowEdgesArchived != 1 || report.FlowEventsArchived != 1 {
		t.Fatalf("unexpected flow archive counts: %+v", report)
	}
	if report.KanbanTasksArchived != 2 {
		t.Fatalf("expected 2 non-empty kanban tasks archived, got %d", report.KanbanTasksArchived)
	}

	info, err := os.Stat(report.ArchiveDBPath)
	if err != nil {
		t.Fatalf("stat archive: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("archive perm = %04o, want 0444", info.Mode().Perm())
	}

	// Open archive read-only and assert exact rescued contents, session filtering, and kanban/flow rows.
	arch, err := db.OpenReadOnlyArchive(context.Background(), report.ArchiveDBPath)
	if err != nil {
		t.Fatalf("OpenReadOnlyArchive: %v", err)
	}
	defer closeDBOrFatal(t, arch, "archive")

	var keptIDs []string
	sRows, err := arch.Query(`SELECT id FROM archived_sessions ORDER BY id ASC;`)
	if err != nil {
		t.Fatalf("query archived_sessions: %v", err)
	}
	for sRows.Next() {
		var id string
		if serr := sRows.Scan(&id); serr != nil {
			cerr := sRows.Close()
			t.Fatalf("scan session id: %v (close: %v)", serr, cerr)
		}
		keptIDs = append(keptIDs, id)
	}
	if rerr := sRows.Err(); rerr != nil {
		cerr := sRows.Close()
		t.Fatalf("iterate archived_sessions: %v (close: %v)", rerr, cerr)
	}
	if cerr := sRows.Close(); cerr != nil {
		t.Fatalf("close archived_sessions rows: %v", cerr)
	}
	if strings.Join(keptIDs, ",") != "s-kanban-active,s-orphan-with-work,s-rescue" {
		t.Fatalf("kept sessions = %v, want [s-kanban-active s-orphan-with-work s-rescue]", keptIDs)
	}

	wantMsgs := map[int64]struct {
		content string
		tier    int
	}{
		10:  {"充電上限の履歴を確認", 0},
		11:  {"", 0},
		12:  {"Discussing [Message withheld: policy] behavior", 0},
		101: {"secret-free prompt 1", 1},
		102: {"tier2 充電上限 recovered", 2},
		103: {"[UNRECOVERED_WITHHELD_MESSAGE id=103 logged=migration-unrecovered.jsonl]", 3},
		104: {"[UNRECOVERED_WITHHELD_MESSAGE id=104 logged=migration-unrecovered.jsonl]", 3},
	}
	for id, want := range wantMsgs {
		var gotContent string
		var gotTier int
		if qerr := arch.QueryRow(`SELECT content, rescued_tier FROM archived_messages WHERE id = ?;`, id).Scan(&gotContent, &gotTier); qerr != nil {
			t.Fatalf("query archived_message %d: %v", id, qerr)
		}
		if gotContent != want.content || gotTier != want.tier {
			t.Fatalf("msg %d: got (%q, tier=%d), want (%q, tier=%d)", id, gotContent, gotTier, want.content, want.tier)
		}
	}

	// Verify 5-field JSONL has 0600 permissions and contains exact 2 lines (id=103, id=104) with all 5 keys present.
	jsonlInfo, err := os.Stat(report.UnrecoveredPath)
	if err != nil {
		t.Fatalf("stat unrecovered jsonl: %v", err)
	}
	if jsonlInfo.Mode().Perm() != 0o600 {
		t.Fatalf("unrecovered jsonl perm = %04o, want 0600", jsonlInfo.Mode().Perm())
	}
	jsonlBytes, err := os.ReadFile(report.UnrecoveredPath)
	if err != nil {
		t.Fatalf("read unrecovered jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(jsonlBytes), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("unrecovered jsonl lines = %d, want 2:\n%s", len(lines), string(jsonlBytes))
	}
	mandatoryKeys := []string{"message_id", "session_id", "timestamp", "raw_content", "raw_metadata"}
	for idx, line := range lines {
		var obj map[string]any
		if uerr := json.Unmarshal([]byte(line), &obj); uerr != nil {
			t.Fatalf("decode jsonl line %d: %v", idx, uerr)
		}
		for _, k := range mandatoryKeys {
			if _, ok := obj[k]; !ok {
				t.Fatalf("jsonl line %d missing mandatory field %q: %s", idx, k, line)
			}
		}
		if idx == 0 {
			if obj["message_id"] != float64(103) || obj["session_id"] != "s-rescue" || obj["raw_metadata"] != nil {
				t.Fatalf("unexpected line 0 payload: %s", line)
			}
		} else {
			if obj["message_id"] != float64(104) || obj["session_id"] != "s-rescue" || obj["raw_metadata"] != "{bad" {
				t.Fatalf("unexpected line 1 payload: %s", line)
			}
		}
	}

	// Verify kanban related JSON aggregation, binary BLOB base64 preservation, and fallback updated_at on s-orphan-with-work.
	var commentsJSON, runsJSON, attachmentsJSON string
	if qerr := arch.QueryRow(`SELECT comments_json, runs_json, attachments_json FROM archived_kanban_tasks WHERE id = 'task-1';`).Scan(&commentsJSON, &runsJSON, &attachmentsJSON); qerr != nil {
		t.Fatalf("query archived_kanban_tasks: %v", qerr)
	}
	if !strings.Contains(commentsJSON, `"verified"`) || !strings.Contains(runsJSON, `"tr-1"`) {
		t.Fatalf("unexpected kanban aggregation comments=%s runs=%s", commentsJSON, runsJSON)
	}
	wantB64 := base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0x00, 0x80, 0x42})
	if !strings.Contains(attachmentsJSON, wantB64) {
		t.Fatalf("attachments_json missing base64 binary BLOB %q: %s", wantB64, attachmentsJSON)
	}
	var orphanUpdatedAt int64
	var orphanStarted, orphanEnded sql.NullFloat64
	if qerr := arch.QueryRow(`SELECT started_at, ended_at, updated_at FROM archived_sessions WHERE id = 's-orphan-with-work';`).Scan(&orphanStarted, &orphanEnded, &orphanUpdatedAt); qerr != nil {
		t.Fatalf("query s-orphan-with-work: %v", qerr)
	}
	if orphanStarted.Valid || orphanEnded.Valid {
		t.Fatalf("expected NaN/Inf started_at/ended_at sanitized to NULL, got started=%+v ended=%+v", orphanStarted, orphanEnded)
	}
	if orphanUpdatedAt != 1700000902 {
		t.Fatalf("s-orphan-with-work updated_at = %d, want 1700000902 (max message timestamp fallback)", orphanUpdatedAt)
	}
	var msg401TS float64
	if qerr := arch.QueryRow(`SELECT timestamp FROM archived_messages WHERE id = 401;`).Scan(&msg401TS); qerr != nil {
		t.Fatalf("query msg 401 timestamp: %v", qerr)
	}
	if msg401TS != 0.0 {
		t.Fatalf("msg 401 NaN timestamp = %v, want 0.0", msg401TS)
	}
	var task1Raw, descOnlyRaw string
	if qerr := arch.QueryRow(`SELECT raw_json FROM archived_kanban_tasks WHERE id = 'task-1';`).Scan(&task1Raw); qerr != nil {
		t.Fatalf("query task-1 raw_json: %v", qerr)
	}
	if !strings.Contains(task1Raw, `"score":null`) {
		t.Fatalf("task-1 NaN score not sanitized to null: %s", task1Raw)
	}
	if qerr := arch.QueryRow(`SELECT raw_json FROM archived_kanban_tasks WHERE id = 'task-desc-only';`).Scan(&descOnlyRaw); qerr != nil {
		t.Fatalf("query task-desc-only raw_json: %v", qerr)
	}
	if !strings.Contains(descOnlyRaw, `"Recovered from description only"`) || !strings.Contains(descOnlyRaw, `"score":null`) {
		t.Fatalf("task-desc-only not preserved/sanitized as expected: %s", descOnlyRaw)
	}

	// Verify FTS5 trigram match succeeds on Tier 2 rescued Japanese text.
	var ftsHits int
	if qerr := arch.QueryRow(`SELECT COUNT(*) FROM archived_events_fts WHERE archived_events_fts MATCH '"tier2" AND "充電上限"';`).Scan(&ftsHits); qerr != nil {
		t.Fatalf("fts5 query failed: %v", qerr)
	}
	if ftsHits != 1 {
		t.Fatalf("fts5 hits = %d, want 1", ftsHits)
	}

	// Verify optional runs.db and kanban.db may be omitted cleanly.
	outMin := filepath.Join(tmp, "out-minimal")
	minRep, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath: statePath,
		OutDataDir:  outMin,
	})
	if err != nil {
		t.Fatalf("minimal ImportHermes (no runs/kanban) failed: %v", err)
	}
	if minRep.SessionsArchived != 3 || minRep.FlowRunsArchived != 0 || minRep.KanbanTasksArchived != 0 {
		t.Fatalf("unexpected minimal report: %+v", minRep)
	}

	// Verify CLI empty-metadata '{}' Tier 3 case produces raw_metadata == "{}" and 0 silent drops.
	cliSrc := filepath.Join(tmp, "cli-src")
	if err := os.MkdirAll(cliSrc, 0o700); err != nil {
		t.Fatalf("mkdir cliSrc: %v", err)
	}
	emptyMetaDB := filepath.Join(cliSrc, "state.db")
	edb := openSeedDB(t, emptyMetaDB, false)
	execSQLOrFatal(t, edb, `
		CREATE TABLE sessions (id TEXT PRIMARY KEY, source TEXT, title TEXT, started_at REAL, message_count INTEGER);
		CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, role TEXT, content TEXT, timestamp REAL, display_metadata TEXT, active INTEGER, compacted INTEGER);
		INSERT INTO sessions VALUES ('s-e', 'cli', 'Empty meta', 1700000000.0, 1);
		INSERT INTO messages VALUES (501, 's-e', 'user', '[Message withheld: policy]', 1700000001.0, '{}', 1, 0);
	`)
	closeDBOrFatal(t, edb, "emptyMetaDB")
	var cliOut, cliErr bytes.Buffer
	outEmpty := filepath.Join(tmp, "out-empty")
	if err := migrate.RunCLI([]string{"--hermes-state-db", emptyMetaDB, "--out-data-dir", outEmpty}, &cliOut, &cliErr); err != nil {
		t.Fatalf("migrate.RunCLI failed: %v stderr=%s", err, cliErr.String())
	}
	if !strings.Contains(cliOut.String(), "tier3=1") {
		t.Fatalf("expected tier3=1 in CLI output, got %q", cliOut.String())
	}
	emptyJSONLPath := filepath.Join(outEmpty, migrate.UnrecoveredFilename)
	emptyInfo, err := os.Stat(emptyJSONLPath)
	if err != nil {
		t.Fatalf("stat out-empty jsonl: %v", err)
	}
	if emptyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("out-empty jsonl perm = %04o, want 0600", emptyInfo.Mode().Perm())
	}
	emptyJSONLBytes, err := os.ReadFile(emptyJSONLPath)
	if err != nil {
		t.Fatalf("read out-empty jsonl: %v", err)
	}
	var emptyObj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(emptyJSONLBytes), &emptyObj); err != nil {
		t.Fatalf("unmarshal out-empty jsonl: %v", err)
	}
	if emptyObj["raw_metadata"] != "{}" {
		t.Fatalf("out-empty raw_metadata = %#v, want \"{}\"", emptyObj["raw_metadata"])
	}
	emptyArch, err := db.OpenReadOnlyArchive(context.Background(), filepath.Join(outEmpty, "db", migrate.DefaultArchiveFilename))
	if err != nil {
		t.Fatalf("open out-empty archive: %v", err)
	}
	defer closeDBOrFatal(t, emptyArch, "out-empty archive")
	var emptyMsgContent string
	if err := emptyArch.QueryRow(`SELECT content FROM archived_messages WHERE id = 501;`).Scan(&emptyMsgContent); err != nil {
		t.Fatalf("query out-empty archived_messages id=501: %v", err)
	}
	wantPlaceholder := "[UNRECOVERED_WITHHELD_MESSAGE id=501 logged=migration-unrecovered.jsonl]"
	if emptyMsgContent != wantPlaceholder {
		t.Fatalf("out-empty msg 501 = %q, want %q", emptyMsgContent, wantPlaceholder)
	}
}

func TestMigrateImportHermesReadOnly0555SourceDirIdempotent2xRerunAndArchiveIsolation(t *testing.T) {
	tmp := isolateMigrateEnv(t)
	srcDir := filepath.Join(tmp, "ro-src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir ro-src: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(srcDir, 0o755); err != nil {
			t.Errorf("restore ro-src 0755: %v", err)
		}
	})

	// Use WAL mode on state.db to genuinely exercise immutable=1 fallback under 0555 parent dir.
	statePath, runsPath, kanbanPath := seedRealisticLegacyDBs(t, srcDir, true)
	for _, p := range []string{statePath, runsPath, kanbanPath} {
		if err := os.Chmod(p, 0o444); err != nil {
			t.Fatalf("chmod 0444 %s: %v", p, err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Errorf("restore 0644 %s: %v", p, err)
			}
		})
	}
	if err := os.Chmod(srcDir, 0o555); err != nil {
		t.Fatalf("chmod 0555 ro-src: %v", err)
	}

	preEntries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatalf("readdir ro-src before: %v", err)
	}
	preHashes := make(map[string]string, len(preEntries))
	preMtimes := make(map[string]time.Time, len(preEntries))
	for _, ent := range preEntries {
		fp := filepath.Join(srcDir, ent.Name())
		preHashes[ent.Name()] = sha256File(t, fp)
		info, serr := os.Stat(fp)
		if serr != nil {
			t.Fatalf("stat %s: %v", fp, serr)
		}
		preMtimes[ent.Name()] = info.ModTime()
	}

	outDir := filepath.Join(tmp, "out")
	rep1, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath:  statePath,
		RunsDBPath:   runsPath,
		KanbanDBPath: kanbanPath,
		OutDataDir:   outDir,
	})
	if err != nil {
		t.Fatalf("run 1 against 0555 WAL source failed: %v", err)
	}

	// Verify 2nd consecutive run against frozen 0444 archive + existing JSONL succeeds with 0 EACCES & 0 dup lines.
	rep2, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath:  statePath,
		RunsDBPath:   runsPath,
		KanbanDBPath: kanbanPath,
		OutDataDir:   outDir,
	})
	if err != nil {
		t.Fatalf("run 2 idempotent rerun failed: %v", err)
	}
	if rep1.SessionsArchived != rep2.SessionsArchived || rep1.MessagesArchived != rep2.MessagesArchived ||
		rep1.RescuedTier3 != rep2.RescuedTier3 {
		t.Fatalf("2x rerun counts diverged: run1=%+v run2=%+v", rep1, rep2)
	}

	info, err := os.Stat(rep2.ArchiveDBPath)
	if err != nil {
		t.Fatalf("stat archive after run 2: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("archive perm after run 2 = %04o, want 0444", info.Mode().Perm())
	}

	// Zero leftover .tmp-* files in outDir or db/.
	for _, checkDir := range []string{outDir, filepath.Dir(rep2.ArchiveDBPath)} {
		ents, rerr := os.ReadDir(checkDir)
		if rerr != nil {
			t.Fatalf("readdir %s: %v", checkDir, rerr)
		}
		for _, ent := range ents {
			if strings.Contains(ent.Name(), ".tmp-") {
				t.Fatalf("leftover temp file in %s: %s", checkDir, ent.Name())
			}
		}
	}

	jsonlBytes, err := os.ReadFile(rep2.UnrecoveredPath)
	if err != nil {
		t.Fatalf("read jsonl after run 2: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(jsonlBytes), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (no duplicates) after 2x rerun, got %d:\n%s", len(lines), string(jsonlBytes))
	}

	// Open rep2.ArchiveDBPath read-only and assert exact row counts across ALL 8 tables (zero duplicates on rerun).
	arch2, err := db.OpenReadOnlyArchive(context.Background(), rep2.ArchiveDBPath)
	if err != nil {
		t.Fatalf("OpenReadOnlyArchive after run 2: %v", err)
	}
	defer closeDBOrFatal(t, arch2, "archive2")
	wantCounts := map[string]int{
		"archived_sessions":     3,
		"archived_messages":     21,
		"archived_events_fts":   21,
		"archived_flow_runs":    1,
		"archived_flow_nodes":   2,
		"archived_flow_edges":   1,
		"archived_flow_events":  1,
		"archived_kanban_tasks": 2,
	}
	for tbl, want := range wantCounts {
		var got int
		if qerr := arch2.QueryRow("SELECT COUNT(*) FROM " + tbl + ";").Scan(&got); qerr != nil {
			t.Fatalf("count %s after run 2: %v", tbl, qerr)
		}
		if got != want {
			t.Fatalf("table %s count after run 2 = %d, want %d", tbl, got, want)
		}
	}

	// Assert source directory contents, hashes, and mtimes are 100% unchanged.
	postEntries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatalf("readdir ro-src after: %v", err)
	}
	if len(postEntries) != len(preEntries) {
		t.Fatalf("source dir entry count changed: before=%d after=%d", len(preEntries), len(postEntries))
	}
	for _, ent := range postEntries {
		fp := filepath.Join(srcDir, ent.Name())
		if sha256File(t, fp) != preHashes[ent.Name()] {
			t.Fatalf("source file %s hash changed", ent.Name())
		}
		info, serr := os.Stat(fp)
		if serr != nil {
			t.Fatalf("stat %s after: %v", fp, serr)
		}
		if !info.ModTime().Equal(preMtimes[ent.Name()]) {
			t.Fatalf("source file %s mtime changed: before=%v after=%v", ent.Name(), preMtimes[ent.Name()], info.ModTime())
		}
	}

	// Mount generated 0444 archive DB in real server.Handler and verify include_archive isolation.
	blobDir := filepath.Join(outDir, "blobs")
	blobStore, err := blobs.NewStore(blobDir)
	if err != nil {
		t.Fatalf("NewStore blobs: %v", err)
	}
	coreDBPath := filepath.Join(outDir, "db", "core.db")
	store, err := db.Open(context.Background(), coreDBPath, blobStore, db.WithArchiveDBPath(rep2.ArchiveDBPath))
	if err != nil {
		t.Fatalf("db.Open with archive: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Fatalf("close core store: %v", cerr)
		}
	}()

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:        outDir,
			RuntimeDir:     filepath.Join(tmp, "run"),
			ArchiveDBPath:  rep2.ArchiveDBPath,
			MaxWarmWorkers: 2,
		},
		Engines: config.EnginesConfig{Engines: map[string]config.EngineSpec{}},
		Routing: config.RoutingConfig{Roles: map[config.RoleID]config.RoleBinding{}},
	}
	srv, err := server.New(server.Options{
		Bundle: bundle,
		Store:  store,
		Blobs:  blobStore,
		Bus:    notify.NewEventBus(64),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Without include_archive -> 0 rows.
	for _, queryURL := range []string{
		ts.URL + "/api/v1/sessions?q=%E5%85%85%E9%9B%BB%E4%B8%8A%E9%99%90",
		ts.URL + "/api/v1/sessions?include_archive=false&q=%E5%85%85%E9%9B%BB%E4%B8%8A%E9%99%90",
	} {
		resp, gerr := http.Get(queryURL)
		if gerr != nil {
			t.Fatalf("GET %s: %v", queryURL, gerr)
		}
		var payload struct {
			Sessions []struct {
				ID string `json:"id"`
			} `json:"sessions"`
		}
		derr := json.NewDecoder(resp.Body).Decode(&payload)
		cerr := resp.Body.Close()
		if derr != nil || cerr != nil {
			t.Fatalf("decode/close response: derr=%v cerr=%v", derr, cerr)
		}
		if resp.StatusCode != http.StatusOK || len(payload.Sessions) != 0 {
			t.Fatalf("GET %s: status=%d sessions=%v, want 200 with 0 rows", queryURL, resp.StatusCode, payload.Sessions)
		}
	}

	// With include_archive=true -> finds rescued Tier 2 Japanese session via immutable RO archive pool.
	resp, err := http.Get(ts.URL + "/api/v1/sessions?include_archive=true&q=tier2+%E5%85%85%E9%9B%BB%E4%B8%8A%E9%99%90")
	if err != nil {
		t.Fatalf("GET include_archive=true: %v", err)
	}
	var payload struct {
		Sessions []struct {
			ID       string `json:"id"`
			Archived bool   `json:"archived"`
		} `json:"sessions"`
	}
	derr := json.NewDecoder(resp.Body).Decode(&payload)
	cerr := resp.Body.Close()
	if derr != nil || cerr != nil {
		t.Fatalf("decode/close archive response: derr=%v cerr=%v", derr, cerr)
	}
	if resp.StatusCode != http.StatusOK || len(payload.Sessions) != 1 || payload.Sessions[0].ID != "s-rescue" || !payload.Sessions[0].Archived {
		t.Fatalf("GET include_archive=true: status=%d sessions=%+v, want [s-rescue archived=true]", resp.StatusCode, payload.Sessions)
	}
}

func copyFileBytes(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, b, mode); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func TestMigrateImportHermesUncheckpointedWALIn0555And0755WithoutMutation(t *testing.T) {
	tmp := isolateMigrateEnv(t)

	// 1. Build a WAL-mode state.db with wal_autocheckpoint=0 so committed rows exist ONLY in state.db-wal.
	buildDir := filepath.Join(tmp, "wal-build")
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		t.Fatalf("mkdir wal-build: %v", err)
	}
	buildState := filepath.Join(buildDir, "state.db")
	wdb := openSeedDB(t, buildState, true)
	execSQLOrFatal(t, wdb, `PRAGMA wal_autocheckpoint = 0;`)
	execSQLOrFatal(t, wdb, `
		CREATE TABLE sessions (id TEXT PRIMARY KEY, source TEXT, title TEXT, started_at REAL, message_count INTEGER);
		CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, role TEXT, content TEXT, timestamp REAL, display_metadata TEXT, active INTEGER, compacted INTEGER);
	`)
	execSQLOrFatal(t, wdb, `PRAGMA wal_checkpoint(TRUNCATE);`)
	// Insert WAL-only committed transaction (never checkpointed!).
	tx, err := wdb.Begin()
	if err != nil {
		t.Fatalf("begin wal tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO sessions VALUES ('s-wal-only', 'interactive', 'WAL Only Session', 1700005000.0, 2);`); err != nil {
		t.Fatalf("insert wal session: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO messages VALUES (901, 's-wal-only', 'user', '[Message withheld: policy]', 1700005001.0, '{"withheld_prompt":12345,"display_text":"tier2 despite non-string withheld_prompt"}', 1, 0);`); err != nil {
		t.Fatalf("insert wal msg 901: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO messages VALUES (902, 's-wal-only', 'assistant', 'wal-only reply', 1700005002.0, NULL, 1, 0);`); err != nil {
		t.Fatalf("insert wal msg 902: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit wal tx: %v", err)
	}

	walInfo, err := os.Stat(buildState + "-wal")
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("expected non-empty state.db-wal before copy: info=%v err=%v", walInfo, err)
	}

	// Copy ONLY state.db + state.db-wal (NO -shm) into a 0555 directory while wdb is still open (so it cannot checkpoint on close).
	roDir := filepath.Join(tmp, "ro-wal-0555")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatalf("mkdir ro-wal-0555: %v", err)
	}
	t.Cleanup(func() {
		if cerr := os.Chmod(roDir, 0o755); cerr != nil {
			t.Errorf("restore ro-wal-0555 0755: %v", cerr)
		}
	})
	roState := filepath.Join(roDir, "state.db")
	roWAL := roState + "-wal"
	copyFileBytes(t, buildState, roState, 0o444)
	copyFileBytes(t, buildState+"-wal", roWAL, 0o444)
	t.Cleanup(func() {
		for _, p := range []string{roState, roWAL} {
			if cerr := os.Chmod(p, 0o644); cerr != nil {
				t.Errorf("restore %s 0644: %v", p, cerr)
			}
		}
	})
	closeDBOrFatal(t, wdb, "wal-build state.db")

	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatalf("chmod 0555 ro-wal-0555: %v", err)
	}
	preHashDB := sha256File(t, roState)
	preHashWAL := sha256File(t, roWAL)

	linkState := filepath.Join(tmp, "link-state.db")
	if err := os.Symlink(roState, linkState); err != nil {
		t.Fatalf("symlink link-state.db: %v", err)
	}

	outDir := filepath.Join(tmp, "out-wal-0555")
	rep, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath: linkState,
		OutDataDir:  outDir,
	})
	if err != nil {
		t.Fatalf("ImportHermes against 0555 uncheckpointed WAL failed: %v", err)
	}
	if rep.SessionsArchived != 1 || rep.MessagesArchived != 2 || rep.RescuedTier2 != 1 {
		t.Fatalf("unexpected WAL recovery report: %+v", rep)
	}

	// Verify 100% of WAL-only rows were recovered and independent field decoding rescued Tier 2.
	arch, err := db.OpenReadOnlyArchive(context.Background(), rep.ArchiveDBPath)
	if err != nil {
		t.Fatalf("open wal archive: %v", err)
	}
	var got901, got902 string
	if err := arch.QueryRow(`SELECT content FROM archived_messages WHERE id = 901;`).Scan(&got901); err != nil {
		t.Fatalf("query msg 901: %v", err)
	}
	if err := arch.QueryRow(`SELECT content FROM archived_messages WHERE id = 902;`).Scan(&got902); err != nil {
		t.Fatalf("query msg 902: %v", err)
	}
	closeDBOrFatal(t, arch, "wal archive")
	if got901 != "tier2 despite non-string withheld_prompt" || got902 != "wal-only reply" {
		t.Fatalf("unexpected recovered WAL messages: 901=%q 902=%q", got901, got902)
	}

	// Verify zero files added or modified in 0555 source dir.
	ents, err := os.ReadDir(roDir)
	if err != nil {
		t.Fatalf("readdir ro-wal-0555: %v", err)
	}
	if len(ents) != 2 {
		t.Fatalf("ro-wal-0555 entry count = %d, want 2 (no -shm created)", len(ents))
	}
	if sha256File(t, roState) != preHashDB || sha256File(t, roWAL) != preHashWAL {
		t.Fatalf("ro-wal-0555 source files mutated during import")
	}

	// 2. Verify a 0755 WAL-header DB without -wal creates ZERO -shm or -wal in the 0755 source dir.
	rwDir := filepath.Join(tmp, "rw-wal-0755")
	if err := os.MkdirAll(rwDir, 0o755); err != nil {
		t.Fatalf("mkdir rw-wal-0755: %v", err)
	}
	rwState, _, _ := seedRealisticLegacyDBs(t, rwDir, true)
	for _, sidecar := range []string{rwState + "-wal", rwState + "-shm"} {
		if _, serr := os.Stat(sidecar); serr == nil {
			if rerr := os.Remove(sidecar); rerr != nil {
				t.Fatalf("remove sidecar %s: %v", sidecar, rerr)
			}
		}
	}
	preRWEnts, err := os.ReadDir(rwDir)
	if err != nil {
		t.Fatalf("readdir rw-wal-0755 before: %v", err)
	}
	if _, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath: rwState,
		OutDataDir:  filepath.Join(tmp, "out-rw-0755"),
	}); err != nil {
		t.Fatalf("ImportHermes against 0755 WAL-header DB failed: %v", err)
	}
	postRWEnts, err := os.ReadDir(rwDir)
	if err != nil {
		t.Fatalf("readdir rw-wal-0755 after: %v", err)
	}
	if len(postRWEnts) != len(preRWEnts) {
		t.Fatalf("0755 source dir entry count changed: before=%d after=%d (must not create -shm/-wal)", len(preRWEnts), len(postRWEnts))
	}

	// 3. Verify --out-archive-db collision guard rejects overwriting a source DB.
	if _, err := migrate.ImportHermes(context.Background(), migrate.ImportOptions{
		StateDBPath:  rwState,
		OutDataDir:   filepath.Join(tmp, "out-collide"),
		OutArchiveDB: rwState,
	}); err == nil || !strings.Contains(err.Error(), "must not overwrite source DB") {
		t.Fatalf("expected source/output collision error, got: %v", err)
	}
}
