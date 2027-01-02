package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
)

func openTestStore(t *testing.T) (*Store, *blobs.Store, *config.FakeClock) {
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

	blobStore, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700000000, 0))
	store, err := Open(context.Background(), filepath.Join(base, "db", "core.db"), blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return store, blobStore, clk
}

func seedProject(t *testing.T, s *Store, id, mono string) {
	t.Helper()
	if _, err := s.Writer().ExecContext(context.Background(), `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, ?, 'app', ?, '/tmp/repo', 'blue', 1700000000);`,
		id, mono, id,
	); err != nil {
		t.Fatalf("seedProject %s: %v", id, err)
	}
}

func seedSession(t *testing.T, s *Store, id string, primaryProjectID *string, title, attentionState string) {
	t.Helper()
	var primary sql.NullString
	var branch sql.NullString
	wt := filepath.Join(t.TempDir(), "wt-"+id)
	if primaryProjectID != nil {
		primary = sql.NullString{String: *primaryProjectID, Valid: true}
		branch = sql.NullString{String: "ace/" + id, Valid: true}
	}
	if _, err := s.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, worktree_path, git_branch,
			engine_id, model_id, behavior_profile_id, attention_state, updated_at
		) VALUES (?, ?, '[]', ?, 'interactive', ?, ?, 'eng', 'mod', 'prof', ?, 1700000000);`,
		id, primary, title, wt, branch, attentionState,
	); err != nil {
		t.Fatalf("seedSession %s: %v", id, err)
	}
}

func strPtr(s string) *string { return &s }

func TestSQLitePragmasDriverAndEventSummaryCap(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	var jm string
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&jm); err != nil {
		t.Fatalf("writer journal_mode: %v", err)
	}
	if !strings.EqualFold(jm, "wal") {
		t.Fatalf("journal_mode = %q, want wal", jm)
	}
	var wfk, rfk, rqo int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&wfk); err != nil {
		t.Fatalf("writer foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&rfk); err != nil {
		t.Fatalf("reader foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&rqo); err != nil {
		t.Fatalf("reader query_only: %v", err)
	}
	if wfk != 1 || rfk != 1 || rqo != 1 {
		t.Fatalf("unexpected pragmas: writerFK=%d readerFK=%d readerQO=%d", wfk, rfk, rqo)
	}

	// Orphan events.session_id must fail with FK constraint error.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO events(session_id, turn_seq, layer, kind, summary_text, created_at)
		VALUES ('orphan-session', 1, 1, 'user', 'hi', 1700000000);`); err == nil {
		t.Fatal("expected FK constraint failure for orphan events.session_id")
	}

	seedSession(t, store, "s1", nil, "cap-test", "idle")
	now := clk.Now().Unix()

	// Exactly 16384 bytes succeeds.
	okSeq, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s1",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "assistant",
		SummaryText: strings.Repeat("a", MaxEventSummaryBytes),
		CreatedAt:   now,
	})
	if err != nil || okSeq <= 0 {
		t.Fatalf("16384B InsertEvent failed: seq=%d err=%v", okSeq, err)
	}

	// 16385 bytes rejected with ErrEventSummaryTooLarge and 0 extra rows committed.
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s1",
		TurnSeq:     2,
		Layer:       1,
		Kind:        "assistant",
		SummaryText: strings.Repeat("b", MaxEventSummaryBytes+1),
		CreatedAt:   now + 1,
	}); !errors.Is(err, ErrEventSummaryTooLarge) {
		t.Fatalf("16385B err = %v, want ErrEventSummaryTooLarge", err)
	}

	var evCount, ftsCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events;`).Scan(&evCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events_fts;`).Scan(&ftsCount); err != nil {
		t.Fatalf("count events_fts: %v", err)
	}
	if evCount != 1 || ftsCount != 1 {
		t.Fatalf("counts after rejected 16385B insert: events=%d events_fts=%d, want 1 and 1", evCount, ftsCount)
	}

	// Verify OpenReadOnlyArchive enforces query_only=1 on an independent immutable pool.
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	archWriter, err := sql.Open(DriverName, sqliteFileURI(archivePath, "_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("open temp archive writer: %v", err)
	}
	if _, err := archWriter.ExecContext(ctx, `CREATE TABLE archived_notes(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO archived_notes VALUES (1, 'frozen');`); err != nil {
		if cerr := archWriter.Close(); cerr != nil {
			t.Errorf("close temp archive writer: %v", cerr)
		}
		t.Fatalf("seed temp archive: %v", err)
	}
	if err := archWriter.Close(); err != nil {
		t.Fatalf("close temp archive writer: %v", err)
	}
	if err := os.Chmod(archivePath, 0o444); err != nil {
		t.Fatalf("chmod archive 0444: %v", err)
	}
	archPool, err := OpenReadOnlyArchive(ctx, archivePath)
	if err != nil {
		t.Fatalf("OpenReadOnlyArchive: %v", err)
	}
	t.Cleanup(func() {
		if cerr := archPool.Close(); cerr != nil {
			t.Errorf("archPool.Close: %v", cerr)
		}
	})
	var body string
	if err := archPool.QueryRowContext(ctx, `SELECT body FROM archived_notes WHERE id = 1;`).Scan(&body); err != nil || body != "frozen" {
		t.Fatalf("archive read = (%q, %v), want frozen", body, err)
	}
	if _, err := archPool.ExecContext(ctx, `INSERT INTO archived_notes VALUES (2, 'tamper');`); err == nil {
		t.Fatal("expected archive pool to reject writes")
	}
}

func TestSQLiteConcurrentMixedWritersAndReadersZeroBusy(t *testing.T) {
	store, blobStore, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	// Reader pool must reject writes via query_only=1.
	if _, err := store.Reader().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('ro-fail', 'ROF', 'app', 'ro', '/tmp', 'red', 1);`); err == nil {
		t.Fatal("expected reader pool to reject write under query_only=1")
	}

	seedProject(t, store, "pf", "PF")
	seedProject(t, store, "df", "DF")
	seedSession(t, store, "s-ev", strPtr("pf"), "concurrent events", "idle")
	for i := range 5 {
		sid := fmt.Sprintf("s-promo-%d", i)
		seedSession(t, store, sid, nil, fmt.Sprintf("promo %d", i), "idle")
	}
	for i := range 5 {
		cid := fmt.Sprintf("c-cas-%d", i)
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
			VALUES (?, 's-ev', 'pending', '{}', ?);`, cid, now); err != nil {
			t.Fatalf("seed handoff %s: %v", cid, err)
		}
	}

	const writers = 20
	const readers = 20
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, writers+readers)

	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			switch idx % 4 {
			case 0:
				_, err := store.InsertEvent(ctx, EventRecord{
					SessionID:   "s-ev",
					TurnSeq:     idx,
					Layer:       1,
					Kind:        "assistant",
					SummaryText: fmt.Sprintf("event payload %d 充電上限", idx),
					CreatedAt:   now + int64(idx),
				})
				if err != nil {
					errCh <- fmt.Errorf("writer insert %d: %w", idx, err)
				}
			case 1:
				sid := fmt.Sprintf("s-promo-%d", (idx/4)%5)
				err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
					SessionID:        sid,
					PrimaryProjectID: strPtr("pf"),
					LinkedProjectIDs: []string{"df"},
					WorktreePath:     "/wt/" + sid,
					GitBranch:        strPtr("ace/" + sid),
					NowUnix:          now + int64(idx),
				})
				if err != nil && !errors.Is(err, ErrInvalidProjectTransition) {
					errCh <- fmt.Errorf("writer promote %d: %w", idx, err)
				}
			case 2:
				cid := fmt.Sprintf("c-cas-%d", (idx/4)%5)
				err := store.ConsumeHandoffCard(ctx, "s-ev", cid, now+int64(idx))
				if err != nil && !errors.Is(err, ErrHandoffAlreadyConsumed) {
					errCh <- fmt.Errorf("writer cas %d: %w", idx, err)
				}
			case 3:
				if _, err := store.GCUnreferencedBlobs(ctx, now, DefaultBlobGCGraceSec); err != nil {
					errCh <- fmt.Errorf("writer gc %d: %w", idx, err)
				}
			}
		}(i)
	}

	for i := range readers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			if idx%2 == 0 {
				if _, err := store.SearchEvents(ctx, "PF", "充電上限"); err != nil {
					errCh <- fmt.Errorf("reader search %d: %w", idx, err)
				}
			} else {
				var count int
				if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions;`).Scan(&count); err != nil {
					errCh <- fmt.Errorf("reader count %d: %w", idx, err)
				}
			}
		}(i)
	}

	close(startCh)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent DB error (must have 0 SQLITE_BUSY): %v", err)
	}

	// Verify exact post-run insert count (indices 0,4,8,12,16 => 5 events from case 0 + 5 state_delta from 5 promotions).
	var insertEvents, stateDeltaEvents int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'assistant';`).Scan(&insertEvents); err != nil {
		t.Fatalf("count assistant events: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'state_delta';`).Scan(&stateDeltaEvents); err != nil {
		t.Fatalf("count state_delta events: %v", err)
	}
	if insertEvents != 5 || stateDeltaEvents != 5 {
		t.Fatalf("post-run counts: assistant=%d state_delta=%d, want 5 and 5", insertEvents, stateDeltaEvents)
	}

	// 20-goroutine blobs.Put concurrency + inode preservation on pre-existing CAS file + 0 tmp residue.
	payload := bytes.Repeat([]byte("sqlite-blobs-race-test-payload-!"), 1024)
	preRec, err := blobStore.PutBytes(ctx, payload, "text/plain")
	if err != nil {
		t.Fatalf("pre-seed blob: %v", err)
	}
	absBlob, err := blobStore.AbsPath(preRec.StorageRelPath)
	if err != nil {
		t.Fatalf("AbsPath: %v", err)
	}
	stBefore, err := os.Stat(absBlob)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}
	inoBefore := stBefore.Sys().(*syscall.Stat_t).Ino

	blobStartCh := make(chan struct{})
	var bwg sync.WaitGroup
	bErrCh := make(chan error, 20)
	for range 20 {
		bwg.Add(1)
		go func() {
			defer bwg.Done()
			<-blobStartCh
			rec, perr := blobStore.PutBytes(ctx, payload, "text/plain")
			if perr != nil {
				bErrCh <- perr
				return
			}
			if !rec.Existed || rec.SHA256 != preRec.SHA256 {
				bErrCh <- fmt.Errorf("unexpected rec: %+v", rec)
			}
		}()
	}
	close(blobStartCh)
	bwg.Wait()
	close(bErrCh)
	for err := range bErrCh {
		t.Fatalf("concurrent blob Put error: %v", err)
	}

	stAfter, err := os.Stat(absBlob)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if inoAfter := stAfter.Sys().(*syscall.Stat_t).Ino; inoAfter != inoBefore {
		t.Fatalf("existing CAS inode changed: before=%d after=%d", inoBefore, inoAfter)
	}
	tmpEntries, err := os.ReadDir(filepath.Join(blobStore.Root(), "tmp"))
	if err != nil {
		t.Fatalf("readdir blobs/tmp: %v", err)
	}
	if len(tmpEntries) != 0 {
		t.Fatalf("leftover blobs/tmp files: %v", tmpEntries)
	}
}

func TestSessionDeleteCascadesAndFlowNullSweep(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "pf", "PF")
	seedSession(t, store, "parent", strPtr("pf"), "parent session", "idle")
	seedSession(t, store, "child", strPtr("pf"), "child session", "idle")

	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET parent_session_id = 'parent' WHERE id = 'child';`); err != nil {
		t.Fatalf("link child: %v", err)
	}
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{SessionID: "parent", TurnSeq: 1, UserPromptRaw: "hi", CreatedAt: now}); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES ('h1', 'parent', 'pending', '{}', ?);`, now); err != nil {
		t.Fatalf("seed handoff: %v", err)
	}
	if _, err := store.InsertEvent(ctx, EventRecord{SessionID: "parent", TurnSeq: 1, Layer: 1, Kind: "user", SummaryText: "parent event", CreatedAt: now}); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	if err := store.InsertPromptQueueItem(ctx, PromptQueueRecord{ID: "q1", SessionID: "parent", Mode: "queue", Content: "next", Position: 1, CreatedAt: now}); err != nil {
		t.Fatalf("seed prompt_queue: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, origin_session_id, title, status, created_at)
		VALUES ('run1', 'pf', 'parent', 'flow', 'running', ?);`, now); err != nil {
		t.Fatalf("seed flow_run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, title, worker_session_id, status, updated_at)
		VALUES ('node1', 'run1', 'n1', 'parent', 'running', ?);`, now); err != nil {
		t.Fatalf("seed flow_node: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json)
		VALUES ('dedup1', 'session:parent', 1, 'parent', '{}');`); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO incident_fingerprints(job_id, rolling_session_id) VALUES ('job1', 'parent');`); err != nil {
		t.Fatalf("seed incident: %v", err)
	}

	if err := store.DeleteSession(ctx, "parent"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	// Verify CASCADE deletions including events_ad -> events_fts.
	for _, tbl := range []string{"checkpoints", "handoff_cards", "events", "events_fts", "prompt_queue"} {
		var c int
		if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl+" WHERE session_id = 'parent';").Scan(&c); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if c != 0 {
			t.Fatalf("%s still has %d rows for deleted parent", tbl, c)
		}
	}

	// Verify SET NULL references.
	for _, q := range []struct{ name, sql string }{
		{"child.parent_session_id", "SELECT parent_session_id FROM sessions WHERE id = 'child';"},
		{"flow_runs.origin_session_id", "SELECT origin_session_id FROM flow_runs WHERE id = 'run1';"},
		{"flow_nodes.worker_session_id", "SELECT worker_session_id FROM flow_nodes WHERE id = 'node1';"},
		{"outbox_notifications.session_id", "SELECT session_id FROM outbox_notifications WHERE event_dedup_key = 'dedup1';"},
		{"incident_fingerprints.rolling_session_id", "SELECT rolling_session_id FROM incident_fingerprints WHERE job_id = 'job1';"},
	} {
		var v sql.NullString
		if err := store.Reader().QueryRowContext(ctx, q.sql).Scan(&v); err != nil {
			t.Fatalf("query %s: %v", q.name, err)
		}
		if v.Valid {
			t.Fatalf("%s = %q, want NULL", q.name, v.String)
		}
	}

	// DeleteFlowNode clears sessions.flow_node_id.
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET active_flow_run_id = 'run1', flow_node_id = 'node1' WHERE id = 'child';`); err != nil {
		t.Fatalf("bind child to node1: %v", err)
	}
	if err := store.DeleteFlowNode(ctx, "node1"); err != nil {
		t.Fatalf("DeleteFlowNode: %v", err)
	}
	var fnRef, runRef sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT active_flow_run_id, flow_node_id FROM sessions WHERE id = 'child';`).Scan(&runRef, &fnRef); err != nil {
		t.Fatalf("query child flow refs: %v", err)
	}
	if fnRef.Valid {
		t.Fatalf("child.flow_node_id = %q, want NULL after DeleteFlowNode", fnRef.String)
	}
	if !runRef.Valid || runRef.String != "run1" {
		t.Fatalf("child.active_flow_run_id = %v, want run1", runRef)
	}

	// DeleteFlowRun clears both active_flow_run_id and flow_node_id.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES ('node2', 'run1', 'n2', 'pending', ?);`, now); err != nil {
		t.Fatalf("seed node2: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET active_flow_run_id = 'run1', flow_node_id = 'node2' WHERE id = 'child';`); err != nil {
		t.Fatalf("bind child to node2: %v", err)
	}
	if err := store.DeleteFlowRun(ctx, "run1"); err != nil {
		t.Fatalf("DeleteFlowRun: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT active_flow_run_id, flow_node_id FROM sessions WHERE id = 'child';`).Scan(&runRef, &fnRef); err != nil {
		t.Fatalf("query child flow refs after run delete: %v", err)
	}
	if runRef.Valid || fnRef.Valid {
		t.Fatalf("expected both flow refs NULL after DeleteFlowRun, got run=%v node=%v", runRef, fnRef)
	}
}

func TestFTS5QueryBuilderTrigramShortFallbackAndInjectionSafety(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	expr, short := BuildFTS5MatchQuery("GENERAL", "充電上限")
	if expr != `project_tokens:"proj:GENERAL" AND "充電上限"` || len(short) != 0 {
		t.Fatalf("BuildFTS5MatchQuery = (%q, %v)", expr, short)
	}

	seedProject(t, store, "pf", "PF")
	seedProject(t, store, "pfa", "PFA")
	seedSession(t, store, "s-gen", nil, "偏微分方程式の解答シート", "idle")
	seedSession(t, store, "s-pf", strPtr("pf"), "PF UI 改修", "idle")
	seedSession(t, store, "s-pfa", strPtr("pfa"), "PFA UI 改修", "idle")

	if _, err := store.InsertEvent(ctx, EventRecord{SessionID: "s-gen", TurnSeq: 1, Layer: 1, Kind: "assistant", SummaryText: "充電上限の調査 X", CreatedAt: now}); err != nil {
		t.Fatalf("insert gen event 1: %v", err)
	}
	if _, err := store.InsertEvent(ctx, EventRecord{SessionID: "s-gen", TurnSeq: 2, Layer: 1, Kind: "assistant", SummaryText: "カエル1人称カメラ", CreatedAt: now + 1}); err != nil {
		t.Fatalf("insert gen event 2: %v", err)
	}
	if _, err := store.InsertEvent(ctx, EventRecord{SessionID: "s-pf", TurnSeq: 1, Layer: 1, Kind: "assistant", SummaryText: "充電 UI QuickSettings.qml charge_control_limit", CreatedAt: now + 2}); err != nil {
		t.Fatalf("insert pf event: %v", err)
	}
	if _, err := store.InsertEvent(ctx, EventRecord{SessionID: "s-pfa", TurnSeq: 1, Layer: 1, Kind: "assistant", SummaryText: "充電 UI charge_control_limit", CreatedAt: now + 3}); err != nil {
		t.Fatalf("insert pfa event: %v", err)
	}

	// Standard trigram Japanese & ASCII search.
	hits, err := store.SearchEvents(ctx, "GENERAL", "充電上限")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-gen" {
		t.Fatalf("GENERAL 充電上限 = (%+v, %v), want 1 hit s-gen", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "カエル1人称カメラ")
	if err != nil || len(hits) != 1 {
		t.Fatalf("GENERAL カエル1人称カメラ = (%d, %v), want 1", len(hits), err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "QuickSettings.qml")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-pf" {
		t.Fatalf("PF QuickSettings.qml = (%+v, %v), want 1 hit s-pf", hits, err)
	}
	// Exact project token boundary prevents PF matching PFA.
	hits, err = store.SearchEvents(ctx, "PF", "charge_control_limit")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-pf" {
		t.Fatalf("PF charge_control_limit leaked PFA: hits=%+v err=%v", hits, err)
	}

	// <3 rune short-query fallback: "充電" (2 CJK runes), "UI" (2 ASCII), "X" (1 byte).
	hits, err = store.SearchEvents(ctx, "GENERAL", "充電")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-gen" {
		t.Fatalf("short CJK GENERAL 充電 = (%+v, %v), want 1 s-gen", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "UI")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-pf" {
		t.Fatalf("short ASCII PF UI = (%+v, %v), want 1 s-pf", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "ALL", "X")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-gen" {
		t.Fatalf("short ALL X = (%+v, %v), want 1 s-gen", hits, err)
	}

	// Adversarial FTS5 quote-escaping & column-filter injection vectors.
	adversarial := []string{
		`proj:PF" OR "a`,
		`title:secret`,
		`unclosed "quote`,
		`NEAR(a, b)`,
		`***`,
	}
	for _, q := range adversarial {
		hits, err = store.SearchEvents(ctx, "GENERAL", q)
		if err != nil {
			t.Fatalf("adversarial query %q errored: %v", q, err)
		}
		for _, h := range hits {
			if h.SessionID == "s-pf" || h.SessionID == "s-pfa" {
				t.Fatalf("adversarial query %q leaked %s into GENERAL", q, h.SessionID)
			}
		}
	}

	// Checkpoint changed_files_text sync + session title sync + RebuildFTS parity.
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{SessionID: "s-pf", TurnSeq: 1, UserPromptRaw: "fix", CreatedAt: now}); err != nil {
		t.Fatalf("UpsertCheckpoint: %v", err)
	}
	if err := store.UpdateCheckpointChangedFiles(ctx, "s-pf", 1, "shell/components/Panel.qml"); err != nil {
		t.Fatalf("UpdateCheckpointChangedFiles: %v", err)
	}
	if err := store.UpdateSessionTitle(ctx, "s-gen", "改題されたシート", now+10); err != nil {
		t.Fatalf("UpdateSessionTitle: %v", err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "Panel.qml")
	if err != nil || len(hits) != 1 {
		t.Fatalf("Panel.qml sync failed: hits=%+v err=%v", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "改題されたシート")
	if err != nil || len(hits) != 2 {
		t.Fatalf("title sync failed: got %d hits err=%v, want 2", len(hits), err)
	}
	if err := store.RebuildFTS(ctx); err != nil {
		t.Fatalf("RebuildFTS: %v", err)
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "改題されたシート")
	if err != nil || len(hits) != 2 {
		t.Fatalf("post-RebuildFTS title hits = %d err=%v, want 2", len(hits), err)
	}

	// UpsertCheckpoint must sync events_fts.changed_files_text immediately inside the same tx
	// without calling UpdateCheckpointChangedFiles or RebuildFTS.
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s-pf",
		TurnSeq:     2,
		Layer:       1,
		Kind:        "assistant",
		SummaryText: "checkpoint sync probe",
		CreatedAt:   now + 20,
	}); err != nil {
		t.Fatalf("insert turn 2 event: %v", err)
	}
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{
		SessionID:        "s-pf",
		TurnSeq:          2,
		UserPromptRaw:    "initial upsert",
		ChangedFilesText: "internal/upsert/initial.go",
		CreatedAt:        now + 21,
	}); err != nil {
		t.Fatalf("UpsertCheckpoint initial: %v", err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "internal/upsert/initial.go")
	if err != nil || len(hits) != 1 || hits[0].TurnSeq != 2 {
		t.Fatalf("UpsertCheckpoint initial FTS sync failed: hits=%+v err=%v", hits, err)
	}
	// Conflict update must replace the FTS-indexed path immediately as well.
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{
		SessionID:        "s-pf",
		TurnSeq:          2,
		UserPromptRaw:    "updated upsert",
		ChangedFilesText: "internal/upsert/replaced.go",
		CreatedAt:        now + 22,
	}); err != nil {
		t.Fatalf("UpsertCheckpoint replace: %v", err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "internal/upsert/initial.go")
	if err != nil || len(hits) != 0 {
		t.Fatalf("stale path remained in FTS after UpsertCheckpoint replace: hits=%+v err=%v", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "internal/upsert/replaced.go")
	if err != nil || len(hits) != 1 || hits[0].TurnSeq != 2 {
		t.Fatalf("UpsertCheckpoint replace FTS sync failed: hits=%+v err=%v", hits, err)
	}
}

func TestProjectlessPromotionTxFTS5AndTransitionGuards(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "pf", "PF")
	seedProject(t, store, "df", "DF")
	seedSession(t, store, "s-gn", nil, "充電上限調査", "idle")
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s-gn",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "user",
		SummaryText: "充電上限スライダ sysfs 調査",
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("insert initial event: %v", err)
	}

	hits, err := store.SearchEvents(ctx, "GENERAL", "充電上限")
	if err != nil || len(hits) != 1 {
		t.Fatalf("pre-promo GENERAL hits = %d err=%v, want 1", len(hits), err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "充電上限")
	if err != nil || len(hits) != 0 {
		t.Fatalf("pre-promo PF hits = %d err=%v, want 0", len(hits), err)
	}

	// Non-existent project rolls back cleanly.
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
		SessionID:        "s-gn",
		PrimaryProjectID: strPtr("INVALID"),
		WorktreePath:     "/wt/bad",
		GitBranch:        strPtr("ace/s-gn"),
		NowUnix:          now + 1,
	}); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("invalid project err = %v, want ErrProjectNotFound", err)
	}
	var prim sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT primary_project_id FROM sessions WHERE id = 's-gn';`).Scan(&prim); err != nil {
		t.Fatalf("check rollback: %v", err)
	}
	if prim.Valid {
		t.Fatalf("primary_project_id mutated after rollback: %v", prim)
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "充電上限")
	if err != nil || len(hits) != 1 {
		t.Fatalf("post-rollback GENERAL hits = %d err=%v, want 1", len(hits), err)
	}

	// Busy guards: running and waiting_exec must return ErrSessionBusyCannotPromote.
	for _, busyState := range []string{"running", "waiting_exec"} {
		if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = ? WHERE id = 's-gn';`, busyState); err != nil {
			t.Fatalf("set state %s: %v", busyState, err)
		}
		if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
			SessionID:        "s-gn",
			PrimaryProjectID: strPtr("pf"),
			NowUnix:          now + 2,
		}); !errors.Is(err, ErrSessionBusyCannotPromote) {
			t.Fatalf("state %s err = %v, want ErrSessionBusyCannotPromote", busyState, err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = 'idle' WHERE id = 's-gn';`); err != nil {
		t.Fatalf("restore idle: %v", err)
	}

	// Valid NULL -> pf promotion with linked ["df"].
	newWT := "/wt/pf/s-gn"
	newBranch := "ace/s-gn"
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
		SessionID:        "s-gn",
		PrimaryProjectID: strPtr("pf"),
		LinkedProjectIDs: []string{"df"},
		WorktreePath:     newWT,
		GitBranch:        &newBranch,
		NowUnix:          now + 3,
	}); err != nil {
		t.Fatalf("PromoteSessionProjectTx valid: %v", err)
	}

	var linkedJSON, wt string
	var br sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT primary_project_id, linked_project_ids, worktree_path, git_branch FROM sessions WHERE id = 's-gn';`).Scan(&prim, &linkedJSON, &wt, &br); err != nil {
		t.Fatalf("query promoted session: %v", err)
	}
	if !prim.Valid || prim.String != "pf" || linkedJSON != `["df"]` || wt != newWT || !br.Valid || br.String != newBranch {
		t.Fatalf("unexpected promoted row: prim=%v linked=%s wt=%s br=%v", prim, linkedJSON, wt, br)
	}

	hits, err = store.SearchEvents(ctx, "GENERAL", "充電上限")
	if err != nil || len(hits) != 0 {
		t.Fatalf("post-promo GENERAL hits = %d err=%v, want 0", len(hits), err)
	}
	hits, err = store.SearchEvents(ctx, "PF", "充電上限")
	if err != nil || len(hits) != 2 {
		t.Fatalf("post-promo PF hits = %d err=%v, want 2", len(hits), err)
	}
	hits, err = store.SearchEvents(ctx, "DF", "充電上限")
	if err != nil || len(hits) != 2 {
		t.Fatalf("post-promo DF hits = %d err=%v, want 2", len(hits), err)
	}

	// Demotion PF -> NULL and re-homing PF -> DF rejected with ErrInvalidProjectTransition.
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{SessionID: "s-gn", PrimaryProjectID: nil, NowUnix: now + 4}); !errors.Is(err, ErrInvalidProjectTransition) {
		t.Fatalf("demotion err = %v, want ErrInvalidProjectTransition", err)
	}
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{SessionID: "s-gn", PrimaryProjectID: strPtr("df"), NowUnix: now + 4}); !errors.Is(err, ErrInvalidProjectTransition) {
		t.Fatalf("rehome err = %v, want ErrInvalidProjectTransition", err)
	}

	// Updating linked_project_ids on existing PF session succeeds and updates events_fts.
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
		SessionID:        "s-gn",
		PrimaryProjectID: strPtr("pf"),
		LinkedProjectIDs: []string{},
		NowUnix:          now + 5,
	}); err != nil {
		t.Fatalf("update linked_project_ids: %v", err)
	}
	hits, err = store.SearchEvents(ctx, "DF", "充電上限")
	if err != nil || len(hits) != 0 {
		t.Fatalf("post-unlink DF hits = %d err=%v, want 0", len(hits), err)
	}
}

func TestHandoffCardConcurrent20GoroutineCASRace(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedSession(t, store, "s-h", nil, "handoff", "handoff")
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
		VALUES ('card-1', 's-h', 'pending', '{}', ?);`, now); err != nil {
		t.Fatalf("seed handoff card: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json)
		VALUES ('ev-h', 'session:s-h', 1, 's-h', '{}');`); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	// Wrong session returns ErrHandoffNotFound.
	if err := store.ConsumeHandoffCard(ctx, "other-session", "card-1", now); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("IDOR err = %v, want ErrHandoffNotFound", err)
	}

	const n = 20
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			errs[idx] = store.ConsumeHandoffCard(ctx, "s-h", "card-1", now+10)
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	okCount := 0
	conflictCount := 0
	for i, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrHandoffAlreadyConsumed):
			conflictCount++
		default:
			t.Fatalf("goroutine %d unexpected err: %v", i, err)
		}
	}
	if okCount != 1 || conflictCount != 19 {
		t.Fatalf("CAS results: ok=%d alreadyConsumed=%d, want 1 and 19", okCount, conflictCount)
	}

	var status string
	var resolvedAt sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT status, resolved_at FROM handoff_cards WHERE id = 'card-1';`).Scan(&status, &resolvedAt); err != nil {
		t.Fatalf("query handoff card: %v", err)
	}
	if status != "answered" || !resolvedAt.Valid || resolvedAt.Int64 != now+10 {
		t.Fatalf("handoff row = (%q, %v), want answered @ %d", status, resolvedAt, now+10)
	}
	var outboxResolved sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = 'ev-h';`).Scan(&outboxResolved); err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	if !outboxResolved.Valid {
		t.Fatal("expected outbox_notifications.resolved_at to be set on CAS consume")
	}
}

func TestCASZstdBlobDedupAnd14DayUnreferencedGC(t *testing.T) {
	store, blobStore, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	// 64 KiB repetitive text/plain stored twice -> zstd, < 4 KiB, bare 64-hex, single row.
	bigText := bytes.Repeat([]byte("repetitive-log-line-for-zstd-dedup\n"), 1900)
	rec1, err := blobStore.PutBytes(ctx, bigText, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes bigText 1: %v", err)
	}
	if rec1.Compression != blobs.CompressionZstd || !blobs.IsBareSHA256Hex(rec1.SHA256) {
		t.Fatalf("unexpected bigText rec: %+v", rec1)
	}
	abs1, err := blobStore.AbsPath(rec1.StorageRelPath)
	if err != nil {
		t.Fatalf("AbsPath: %v", err)
	}
	st, err := os.Stat(abs1)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.Size() >= 4096 {
		t.Fatalf("zstd size = %d, want < 4096", st.Size())
	}
	if err := store.RecordAttachment(ctx, rec1, now); err != nil {
		t.Fatalf("RecordAttachment 1: %v", err)
	}
	rec2, err := blobStore.PutBytes(ctx, bigText, "text/plain")
	if err != nil {
		t.Fatalf("PutBytes bigText 2: %v", err)
	}
	if err := store.RecordAttachment(ctx, rec2, now); err != nil {
		t.Fatalf("RecordAttachment 2: %v", err)
	}
	var attCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, rec1.SHA256).Scan(&attCount); err != nil {
		t.Fatalf("count attachments: %v", err)
	}
	if attCount != 1 {
		t.Fatalf("attachments count = %d, want 1", attCount)
	}
	roundTrip, err := blobStore.Get(rec1.StorageRelPath, rec1.Compression)
	if err != nil || !bytes.Equal(roundTrip, bigText) {
		t.Fatalf("roundTrip mismatch: err=%v len=%d", err, len(roundTrip))
	}

	// 24 KiB image/png -> compression == "none".
	pngData := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 3072)
	pngRec, err := blobStore.PutBytes(ctx, pngData, "image/png")
	if err != nil {
		t.Fatalf("PutBytes png: %v", err)
	}
	if pngRec.Compression != blobs.CompressionNone {
		t.Fatalf("png compression = %q, want none", pngRec.Compression)
	}

	// Seed 7 blobs covering all 5 live reference sources + 15d unreferenced + 2d unreferenced.
	age15d := now - 15*86400
	age2d := now - 2*86400
	mkBlob := func(tag string, createdAt int64) blobs.Record {
		rec, perr := blobStore.PutBytes(ctx, []byte("gc-blob-"+tag), "text/plain")
		if perr != nil {
			t.Fatalf("mkBlob %s: %v", tag, perr)
		}
		if err := store.RecordAttachment(ctx, rec, createdAt); err != nil {
			t.Fatalf("RecordAttachment %s: %v", tag, err)
		}
		return rec
	}

	b1 := mkBlob("1-event", age15d)
	b2 := mkBlob("2-cp-manifest", age15d)
	b3 := mkBlob("3-cp-evidence-arr", age15d)
	b4 := mkBlob("4-queue-arr", age15d)
	b5 := mkBlob("5-flow-node-manifest", age15d)
	b6 := mkBlob("6-unref-old", age15d)
	b7 := mkBlob("7-unref-fresh", age2d)

	seedProject(t, store, "pf", "PF")
	seedSession(t, store, "s-gc", strPtr("pf"), "gc", "idle")

	prefixedB1 := "sha256:" + b1.SHA256
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:         "s-gc",
		TurnSeq:           1,
		Layer:             1,
		Kind:              "evidence",
		SummaryText:       "ev",
		PayloadBlobSHA256: &prefixedB1,
		CreatedAt:         age15d,
	}); err != nil {
		t.Fatalf("insert event ref b1: %v", err)
	}

	prefixedB2 := "sha256:" + b2.SHA256
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{
		SessionID:            "s-gc",
		TurnSeq:              1,
		UserPromptRaw:        "cp",
		VisualManifestSHA256: &prefixedB2,
		EvidenceBlobHashes:   []string{"sha256:" + b3.SHA256},
		CreatedAt:            age15d,
	}); err != nil {
		t.Fatalf("upsert checkpoint ref b2/b3: %v", err)
	}
	// Verify DB stored bare 64-hex (zero "sha256:" prefix).
	var storedEvJSON, storedManifest string
	if err := store.Reader().QueryRowContext(ctx, `SELECT visual_manifest_sha256, evidence_blob_hashes_json FROM checkpoints WHERE session_id = 's-gc' AND turn_seq = 1;`).Scan(&storedManifest, &storedEvJSON); err != nil {
		t.Fatalf("query checkpoint hashes: %v", err)
	}
	if storedManifest != b2.SHA256 {
		t.Fatalf("stored visual_manifest_sha256 = %q, want bare %q", storedManifest, b2.SHA256)
	}
	var parsedEv []string
	if err := json.Unmarshal([]byte(storedEvJSON), &parsedEv); err != nil || len(parsedEv) != 1 || parsedEv[0] != b3.SHA256 {
		t.Fatalf("stored evidence_blob_hashes_json = %q, want bare [%q]", storedEvJSON, b3.SHA256)
	}

	if err := store.InsertPromptQueueItem(ctx, PromptQueueRecord{
		ID:               "pq-gc",
		SessionID:        "s-gc",
		Mode:             "queue",
		Content:          "attach",
		AttachmentHashes: []string{"sha256:" + b4.SHA256},
		Position:         1,
		CreatedAt:        age15d,
	}); err != nil {
		t.Fatalf("insert prompt_queue ref b4: %v", err)
	}
	var storedQueueHashes string
	if err := store.Reader().QueryRowContext(ctx, `SELECT attachment_hashes FROM prompt_queue WHERE id = 'pq-gc';`).Scan(&storedQueueHashes); err != nil {
		t.Fatalf("query prompt_queue hashes: %v", err)
	}
	if storedQueueHashes != `["`+b4.SHA256+`"]` {
		t.Fatalf("stored attachment_hashes = %q, want bare %q", storedQueueHashes, b4.SHA256)
	}

	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('r-gc', 'pf', 'gc', 'done', ?);`, age15d); err != nil {
		t.Fatalf("seed flow_run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO flow_nodes(id, run_id, title, status, visual_manifest_sha256, updated_at) VALUES ('fn-gc', 'r-gc', 'gc', 'done', ?, ?);`, b5.SHA256, age15d); err != nil {
		t.Fatalf("seed flow_node ref b5: %v", err)
	}

	deleted, err := store.GCUnreferencedBlobs(ctx, now, DefaultBlobGCGraceSec)
	if err != nil {
		t.Fatalf("GCUnreferencedBlobs: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("GC deleted = %d, want 1 (only Blob 6)", deleted)
	}

	// Only b6 removed from DB and disk.
	var b6Count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, b6.SHA256).Scan(&b6Count); err != nil {
		t.Fatalf("query b6: %v", err)
	}
	if b6Count != 0 {
		t.Fatalf("expected b6 removed from attachments")
	}
	if _, err := blobStore.Get(b6.StorageRelPath, b6.Compression); !errors.Is(err, blobs.ErrBlobNotFound) {
		t.Fatalf("expected b6 removed from disk, got err=%v", err)
	}

	// Blobs 1,2,3,4,5,7 remain intact in DB and readable from disk.
	for _, keep := range []blobs.Record{b1, b2, b3, b4, b5, b7} {
		var c int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, keep.SHA256).Scan(&c); err != nil {
			t.Fatalf("query keep %s: %v", keep.SHA256, err)
		}
		if c != 1 {
			t.Fatalf("live/grace blob %s missing from attachments", keep.SHA256)
		}
		if _, err := blobStore.Get(keep.StorageRelPath, keep.Compression); err != nil {
			t.Fatalf("live/grace blob %s unreadable from disk: %v", keep.SHA256, err)
		}
	}
}

func TestGCUnreferencedBlobsProtectsMultiAttachmentPayloadJSONAndAtomicQueuePosition(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := Open(ctx, filepath.Join(tmp, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	now := int64(2_000_000_000)
	oldTS := now - DefaultBlobGCGraceSec - 3600

	putOld := func(content string) blobs.Record {
		t.Helper()
		rec, perr := blobStore.PutBytes(ctx, []byte(content), "image/png")
		if perr != nil {
			t.Fatalf("PutBytes(%s): %v", content, perr)
		}
		if rerr := store.RecordAttachment(ctx, rec, oldTS); rerr != nil {
			t.Fatalf("RecordAttachment(%s): %v", content, rerr)
		}
		return rec
	}

	b1 := putOld("multi-attach-1")
	b2 := putOld("multi-attach-2")
	b3 := putOld("multi-attach-3")
	bOrphan := putOld("multi-attach-orphan")

	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "s-multi",
		Title:             "Multi Attach",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      tmp,
		RoleID:            "implementer",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "default",
		AttentionState:    "idle",
		UpdatedAt:         oldTS,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}

	payloadBytes, merr := json.Marshal(map[string]any{
		"attachment_hashes": []string{b1.SHA256, b2.SHA256, b3.SHA256},
	})
	if merr != nil {
		t.Fatalf("marshal payload: %v", merr)
	}
	payloadStr := string(payloadBytes)
	b1Copy := b1.SHA256
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:         "s-multi",
		TurnSeq:           1,
		Layer:             1,
		Kind:              "user_message",
		SummaryText:       "three images",
		PayloadJSON:       &payloadStr,
		PayloadBlobSHA256: &b1Copy,
		CreatedAt:         oldTS,
	}); err != nil {
		t.Fatalf("InsertEvent multi: %v", err)
	}

	// Also seed non-array and malformed payload_json rows to verify SQL json_valid/json_type guards.
	badJSON := "{not-valid-json"
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s-multi",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: "malformed json guard",
		PayloadJSON: &badJSON,
		CreatedAt:   oldTS,
	}); err != nil {
		t.Fatalf("InsertEvent malformed: %v", err)
	}
	scalarJSON := `{"attachment_hashes":"not-an-array"}`
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s-multi",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: "scalar attachment_hashes guard",
		PayloadJSON: &scalarJSON,
		CreatedAt:   oldTS,
	}); err != nil {
		t.Fatalf("InsertEvent scalar: %v", err)
	}

	deleted, err := store.GCUnreferencedBlobs(ctx, now, DefaultBlobGCGraceSec)
	if err != nil {
		t.Fatalf("GCUnreferencedBlobs: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("GC deleted = %d, want 1 (only bOrphan)", deleted)
	}
	for _, keep := range []blobs.Record{b1, b2, b3} {
		var c int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, keep.SHA256).Scan(&c); err != nil || c != 1 {
			t.Fatalf("expected attachment %s to survive GC, count=%d err=%v", keep.SHA256, c, err)
		}
		if _, err := blobStore.Get(keep.StorageRelPath, keep.Compression); err != nil {
			t.Fatalf("expected blob %s readable on disk: %v", keep.SHA256, err)
		}
	}
	var orphanCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, bOrphan.SHA256).Scan(&orphanCount); err != nil || orphanCount != 0 {
		t.Fatalf("expected orphan blob deleted, count=%d err=%v", orphanCount, err)
	}

	// Verify InsertPromptQueueItem computes position atomically across concurrent inserts.
	var wg sync.WaitGroup
	errCh := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errCh <- store.InsertPromptQueueItem(ctx, PromptQueueRecord{
				ID:        fmt.Sprintf("pq-atomic-%d", idx),
				SessionID: "s-multi",
				Mode:      "queue",
				Content:   fmt.Sprintf("prompt-%d", idx),
				CreatedAt: now,
			})
		}(i)
	}
	wg.Wait()
	close(errCh)
	for ierr := range errCh {
		if ierr != nil {
			t.Fatalf("concurrent InsertPromptQueueItem: %v", ierr)
		}
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT position FROM prompt_queue WHERE session_id = 's-multi' ORDER BY position ASC;`)
	if err != nil {
		t.Fatalf("query prompt_queue positions: %v", err)
	}
	var gotPos []int
	for rows.Next() {
		var p int
		if serr := rows.Scan(&p); serr != nil {
			t.Fatalf("scan pos: %v", serr)
		}
		gotPos = append(gotPos, p)
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatalf("rows err: %v", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close rows: %v", cerr)
	}
	wantPos := []int{1, 2, 3, 4, 5}
	if len(gotPos) != len(wantPos) {
		t.Fatalf("positions = %v, want %v", gotPos, wantPos)
	}
	for i := range wantPos {
		if gotPos[i] != wantPos[i] {
			t.Fatalf("positions = %v, want %v", gotPos, wantPos)
		}
	}
}

func TestMigrationV1ToV2SessionsEffortAndInsertRoundTrip(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v1.db")

	// 1. Seed a realistic v1 SQLite database WITHOUT sessions.effort and with an existing session row.
	legacySQL := strings.Replace(schemaV1SQL, "    effort                    TEXT NOT NULL DEFAULT '',\n", "", 1)
	if legacySQL == schemaV1SQL {
		t.Fatal("failed to strip effort column from schemaV1SQL for v1 fixture")
	}
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v1 fixture: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close rawDB: %v", cerr)
		}
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, legacySQL); err != nil {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close rawDB: %v", cerr)
		}
		t.Fatalf("apply legacy v1 schema: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, 1700000000);`); err != nil {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close rawDB: %v", cerr)
		}
		t.Fatalf("record v1 migration: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(
			id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, behavior_profile_id, attention_state, updated_at
		) VALUES ('s-legacy', '[]', 'Legacy Session', 'web', '/tmp/wt', 'eng', 'mod-v1', 'prof', 'idle', 1700000000);`); err != nil {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close rawDB: %v", cerr)
		}
		t.Fatalf("seed legacy session: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// 2. Open with db.Open -> must apply migration v2, preserve existing row with effort='', and record version 2.
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700001000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v1 -> v2): %v", err)
	}

	var migCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version IN (1, 2);`).Scan(&migCount); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("query schema_migrations: %v", err)
	}
	if migCount != 2 {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("schema_migrations count for versions 1,2 = %d, want 2", migCount)
	}

	var legacyTitle, legacyEffort string
	if err := store.Reader().QueryRowContext(ctx, `SELECT title, effort FROM sessions WHERE id = 's-legacy';`).Scan(&legacyTitle, &legacyEffort); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("query migrated legacy session: %v", err)
	}
	if legacyTitle != "Legacy Session" || legacyEffort != "" {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("legacy session = (%q, %q), want ('Legacy Session', '')", legacyTitle, legacyEffort)
	}

	// 3. Verify InsertSessionTx / InsertSession round-trips Effort accurately.
	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "s-effort-high",
		Title:             "High Effort Session",
		Source:            "web",
		WorktreePath:      "/tmp/wt-high",
		RoleID:            "implementer",
		EngineID:          "eng",
		ModelID:           "mod-v2",
		Effort:            "high",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         1700001001,
	}); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("InsertSession high effort: %v", err)
	}
	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "s-effort-empty",
		Title:             "Effortless Session",
		Source:            "web",
		WorktreePath:      "/tmp/wt-empty",
		RoleID:            "fast",
		EngineID:          "eng",
		ModelID:           "mod-v2-none",
		Effort:            "",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         1700001002,
	}); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("InsertSession empty effort: %v", err)
	}

	var gotHigh, gotEmpty string
	if err := store.Reader().QueryRowContext(ctx, `SELECT effort FROM sessions WHERE id = 's-effort-high';`).Scan(&gotHigh); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("read s-effort-high: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT effort FROM sessions WHERE id = 's-effort-empty';`).Scan(&gotEmpty); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("read s-effort-empty: %v", err)
	}
	if gotHigh != "high" || gotEmpty != "" {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("round-trip efforts = (%q, %q), want ('high', '')", gotHigh, gotEmpty)
	}

	// 4. Delete migration v2 record (keeping sessions.effort column) and reopen to prove idempotent table_info check.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 2;`); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
		t.Fatalf("delete v2 marker: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before reopen: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open idempotent v2 reopen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened store: %v", cerr)
		}
	})
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 2;`).Scan(&migCount); err != nil {
		t.Fatalf("recheck v2 marker: %v", err)
	}
	if migCount != 1 {
		t.Fatalf("v2 marker count after idempotent reopen = %d, want 1", migCount)
	}
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT effort FROM sessions WHERE id = 's-effort-high';`).Scan(&gotHigh); err != nil {
		t.Fatalf("recheck s-effort-high after reopen: %v", err)
	}
	if gotHigh != "high" {
		t.Fatalf("s-effort-high after reopen = %q, want high", gotHigh)
	}
}

func TestPurgeExpiredFlowSessionsExactBoundaryAndGuards(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")

	baseUnix := clk.Now().Unix()
	nowUnix := baseUnix + FlowSessionRetentionSec
	if FlowSessionRetentionSec != 259200 {
		t.Fatalf("FlowSessionRetentionSec = %d, want 259200", FlowSessionRetentionSec)
	}

	// Seed a flow run and nodes to verify worker_session_id ON DELETE SET NULL and active_flow_run_id guard.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, title, current_wave, total_waves, status, created_at)
		VALUES ('run-1', 'p1', 'Run 1', 1, 1, 'completed', ?);`, baseUnix,
	); err != nil {
		t.Fatalf("seed flow_run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, updated_at)
		VALUES ('n-src', 'run-1', 1, 'agent', 'p1', 'Node Src', 'done', ?),
		       ('n-ref', 'run-1', 1, 'agent', 'p1', 'Node Ref', 'done', ?);`,
		baseUnix, baseUnix,
	); err != nil {
		t.Fatalf("seed flow_nodes: %v", err)
	}

	insertSess := func(rec SessionRecord) {
		t.Helper()
		if err := store.InsertSession(ctx, rec); err != nil {
			t.Fatalf("InsertSession %s: %v", rec.ID, err)
		}
	}

	// 1. Age 259199s (1 second below 3-day cutoff) -> MUST be kept.
	insertSess(SessionRecord{
		ID:                "s-keep-boundary",
		PrimaryProjectID:  strPtr("p1"),
		Title:             "keep at 259199s",
		Source:            "flow",
		WorktreePath:      "/tmp/wt-keep",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - (FlowSessionRetentionSec - 1),
	})

	// 2. Age 259200s (exact 3-day cutoff), source='flow' -> MUST be deleted.
	insertSess(SessionRecord{
		ID:                "s-del-boundary",
		PrimaryProjectID:  strPtr("p1"),
		FlowNodeID:        strPtr("n-src"),
		Title:             "delete at 259200s",
		Source:            "flow",
		WorktreePath:      "/tmp/wt-del-boundary",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec,
	})

	// 3. Age > 3d, source != 'flow' but non-empty flow_node_id -> MUST be deleted.
	insertSess(SessionRecord{
		ID:                "s-del-nodeid",
		PrimaryProjectID:  nil,
		FlowNodeID:        strPtr("n-ref"),
		Title:             "delete by flow_node_id",
		Source:            "interactive",
		WorktreePath:      "/tmp/wt-del-nodeid",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "needs_attention",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec - 42,
	})

	// 4. Normal web user session with active_flow_run_id set and flow_node_id NULL, older than 3d -> MUST NEVER be deleted.
	insertSess(SessionRecord{
		ID:                "s-keep-web-origin",
		PrimaryProjectID:  strPtr("p1"),
		ActiveFlowRunID:   strPtr("run-1"),
		FlowNodeID:        nil,
		Title:             "normal web origin session",
		Source:            "web",
		WorktreePath:      "/tmp/wt-web",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec - 999,
	})

	// 5. Normal web session with whitespace-only flow_node_id -> MUST NEVER be deleted.
	insertSess(SessionRecord{
		ID:                "s-keep-web-blank-node",
		PrimaryProjectID:  strPtr("p1"),
		FlowNodeID:        strPtr("   "),
		Title:             "web whitespace flow_node_id",
		Source:            "web",
		WorktreePath:      "/tmp/wt-web-blank",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec - 999,
	})

	// 6. Active flow sessions (running & waiting_exec), older than 3d -> MUST NEVER be deleted.
	insertSess(SessionRecord{
		ID:                "s-keep-running",
		PrimaryProjectID:  strPtr("p1"),
		FlowNodeID:        strPtr("n-src"),
		Title:             "running flow session",
		Source:            "flow",
		WorktreePath:      "/tmp/wt-running",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "running",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec - 500,
	})
	insertSess(SessionRecord{
		ID:                "s-keep-waiting",
		PrimaryProjectID:  strPtr("p1"),
		FlowNodeID:        strPtr("n-ref"),
		Title:             "waiting_exec flow session",
		Source:            "flow",
		WorktreePath:      "/tmp/wt-waiting",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "waiting_exec",
		UpdatedAt:         nowUnix - FlowSessionRetentionSec - 500,
	})

	// Attach FK-cascaded child rows + flow_nodes.worker_session_id + outbox_notifications to s-del-boundary & s-del-nodeid.
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:         "s-del-boundary",
		TurnSeq:           1,
		Layer:             1,
		Kind:              "assistant_msg",
		SummaryText:       "ephemeral flow output xyzunique",
		ErrorOrCmdExcerpt: "go test ./...",
		CreatedAt:         baseUnix,
	}); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, created_at)
		VALUES ('s-del-boundary', 1, 'prompt', ?);`, baseUnix,
	); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
		VALUES ('hc-1', 's-del-boundary', 'pending', '{}', ?);`, baseUnix,
	); err != nil {
		t.Fatalf("insert handoff_card: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO prompt_queue(id, session_id, mode, content, position, created_at)
		VALUES ('pq-1', 's-del-boundary', 'act', 'queued text', 1, ?);`, baseUnix,
	); err != nil {
		t.Fatalf("insert prompt_queue: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET worker_session_id = 's-del-boundary' WHERE id = 'n-src';`); err != nil {
		t.Fatalf("bind n-src worker_session_id: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET worker_session_id = 's-del-nodeid' WHERE id = 'n-ref';`); err != nil {
		t.Fatalf("bind n-ref worker_session_id: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json)
		VALUES ('d-1', 'session:s-del-boundary', 1, 's-del-boundary', '{}'),
		       ('d-2', 'session:s-del-nodeid', 1, 's-del-nodeid', '{}'),
		       ('d-3', 'session:s-keep-web-origin', 1, 's-keep-web-origin', '{}');`,
	); err != nil {
		t.Fatalf("insert outbox rows: %v", err)
	}

	// Verify FTS row exists prior to purge.
	var ftsBefore int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events_fts WHERE session_id = 's-del-boundary';`).Scan(&ftsBefore); err != nil {
		t.Fatalf("count events_fts before: %v", err)
	}
	if ftsBefore != 1 {
		t.Fatalf("events_fts count before = %d, want 1", ftsBefore)
	}

	// retentionSec <= 0 must default to FlowSessionRetentionSec.
	purged, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, 0)
	if err != nil {
		t.Fatalf("PurgeExpiredFlowSessions: %v", err)
	}
	if len(purged) != 2 {
		t.Fatalf("len(purged) = %d (%+v), want 2", len(purged), purged)
	}
	if purged[0].ID != "s-del-boundary" || purged[0].PrimaryProjectID == nil || *purged[0].PrimaryProjectID != "p1" || purged[0].WorktreePath != "/tmp/wt-del-boundary" {
		t.Fatalf("purged[0] = %+v, want s-del-boundary/p1//tmp/wt-del-boundary", purged[0])
	}
	if purged[1].ID != "s-del-nodeid" || purged[1].PrimaryProjectID != nil || purged[1].WorktreePath != "/tmp/wt-del-nodeid" {
		t.Fatalf("purged[1] = %+v, want s-del-nodeid/nil//tmp/wt-del-nodeid", purged[1])
	}

	// Assert exact surviving session set.
	rows, err := store.Reader().QueryContext(ctx, `SELECT id FROM sessions ORDER BY id ASC;`)
	if err != nil {
		t.Fatalf("query surviving sessions: %v", err)
	}
	var surviving []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			t.Fatalf("scan surviving session: %v", errors.Join(serr, cerr))
		}
		surviving = append(surviving, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("iterate surviving sessions: %v", errors.Join(rerr, cerr))
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close surviving sessions: %v", cerr)
	}
	wantSurviving := []string{
		"s-keep-boundary",
		"s-keep-running",
		"s-keep-waiting",
		"s-keep-web-blank-node",
		"s-keep-web-origin",
	}
	if strings.Join(surviving, ",") != strings.Join(wantSurviving, ",") {
		t.Fatalf("surviving sessions = %v, want %v", surviving, wantSurviving)
	}

	// Assert FK cascades + events_ad FTS trigger.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"events", `SELECT COUNT(*) FROM events WHERE session_id = 's-del-boundary';`},
		{"events_fts", `SELECT COUNT(*) FROM events_fts WHERE session_id = 's-del-boundary';`},
		{"checkpoints", `SELECT COUNT(*) FROM checkpoints WHERE session_id = 's-del-boundary';`},
		{"handoff_cards", `SELECT COUNT(*) FROM handoff_cards WHERE session_id = 's-del-boundary';`},
		{"prompt_queue", `SELECT COUNT(*) FROM prompt_queue WHERE session_id = 's-del-boundary';`},
	} {
		var cnt int
		if err := store.Reader().QueryRowContext(ctx, tc.sql).Scan(&cnt); err != nil {
			t.Fatalf("check %s: %v", tc.name, err)
		}
		if cnt != 0 {
			t.Fatalf("%s count for purged session = %d, want 0", tc.name, cnt)
		}
	}

	// Assert flow_nodes.worker_session_id cleared via ON DELETE SET NULL.
	for _, nid := range []string{"n-src", "n-ref"} {
		var wsid sql.NullString
		if err := store.Reader().QueryRowContext(ctx, `SELECT worker_session_id FROM flow_nodes WHERE id = ?;`, nid).Scan(&wsid); err != nil {
			t.Fatalf("query worker_session_id for %s: %v", nid, err)
		}
		if wsid.Valid {
			t.Fatalf("flow_nodes(%s).worker_session_id = %q, want NULL", nid, wsid.String)
		}
	}

	// Assert outbox_notifications resolved for purged sessions and untouched for kept session.
	for _, key := range []string{"session:s-del-boundary", "session:s-del-nodeid"} {
		var resAt sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = ?;`, key).Scan(&resAt); err != nil {
			t.Fatalf("query outbox %s: %v", key, err)
		}
		if !resAt.Valid || resAt.Int64 != nowUnix {
			t.Fatalf("outbox(%s).resolved_at = %+v, want %d", key, resAt, nowUnix)
		}
	}
	var keptResAt sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = 'session:s-keep-web-origin';`).Scan(&keptResAt); err != nil {
		t.Fatalf("query kept outbox: %v", err)
	}
	if keptResAt.Valid {
		t.Fatalf("kept outbox resolved_at = %d, want NULL", keptResAt.Int64)
	}

	// Re-running purge at the same timestamp must be a no-op.
	again, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, FlowSessionRetentionSec)
	if err != nil {
		t.Fatalf("second PurgeExpiredFlowSessions: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second purge returned %d rows, want 0", len(again))
	}
}

func TestPurgeExpiredFlowSessionsActiveRunGuards(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")

	baseUnix := clk.Now().Unix()
	nowUnix := baseUnix + FlowSessionRetentionSec
	expiredTS := nowUnix - FlowSessionRetentionSec - 100

	type runFixture struct {
		runID          string
		tag            string
		initialStatus  string
		terminalStatus string
	}
	runs := []runFixture{
		{runID: "run-guard-q1", tag: "q1", initialStatus: "queued", terminalStatus: "completed"},
		{runID: "run-guard-r1", tag: "r1", initialStatus: "running", terminalStatus: "failed"},
		{runID: "run-guard-r2", tag: "r2", initialStatus: "running", terminalStatus: "cancelled"},
	}

	allSessionIDs := make([]string, 0, len(runs)*3)
	for _, rf := range runs {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, primary_project_id, title, current_wave, total_waves, status, created_at)
			VALUES (?, 'p1', ?, 1, 1, ?, ?);`,
			rf.runID, rf.runID, rf.initialStatus, baseUnix,
		); err != nil {
			t.Fatalf("seed flow_run %s: %v", rf.runID, err)
		}

		workerNodeID := "n-" + rf.tag + "-worker"
		nodeRefID := "n-" + rf.tag + "-node"
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, updated_at)
			VALUES (?, ?, 1, 'agent', 'p1', 'Worker Ref Node', 'done', ?),
			       (?, ?, 1, 'agent', 'p1', 'Flow Node Ref', 'done', ?);`,
			workerNodeID, rf.runID, baseUnix,
			nodeRefID, rf.runID, baseUnix,
		); err != nil {
			t.Fatalf("seed flow_nodes for %s: %v", rf.runID, err)
		}

		// Exercise all 3 active-run linkage paths in isolation:
		// 1) sessions.active_flow_run_id only (flow_node_id NULL, no worker_session_id ref)
		// 2) flow_nodes.worker_session_id only (active_flow_run_id NULL, flow_node_id NULL)
		// 3) flow_nodes.id = sessions.flow_node_id only (active_flow_run_id NULL, worker_session_id NULL)
		sActive := "s-" + rf.tag + "-active"
		sWorker := "s-" + rf.tag + "-worker"
		sNode := "s-" + rf.tag + "-node"

		for _, rec := range []SessionRecord{
			{ID: sActive, PrimaryProjectID: strPtr("p1"), ActiveFlowRunID: strPtr(rf.runID), Title: sActive, Source: "flow", WorktreePath: "/tmp/wt-" + sActive, EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: expiredTS},
			{ID: sWorker, PrimaryProjectID: strPtr("p1"), Title: sWorker, Source: "flow", WorktreePath: "/tmp/wt-" + sWorker, EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: expiredTS},
			{ID: sNode, PrimaryProjectID: strPtr("p1"), FlowNodeID: strPtr(nodeRefID), Title: sNode, Source: "flow", WorktreePath: "/tmp/wt-" + sNode, EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: expiredTS},
		} {
			if err := store.InsertSession(ctx, rec); err != nil {
				t.Fatalf("InsertSession %s: %v", rec.ID, err)
			}
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json)
				VALUES (?, ?, 1, ?, '{}');`,
				"ev-"+rec.ID, "session:"+rec.ID, rec.ID,
			); err != nil {
				t.Fatalf("seed outbox %s: %v", rec.ID, err)
			}
			allSessionIDs = append(allSessionIDs, rec.ID)
		}

		if _, err := store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET worker_session_id = ? WHERE id = ?;`,
			sWorker, workerNodeID,
		); err != nil {
			t.Fatalf("bind worker_session_id %s -> %s: %v", workerNodeID, sWorker, err)
		}
	}

	listSessions := func() []string {
		t.Helper()
		rows, err := store.Reader().QueryContext(ctx, `SELECT id FROM sessions ORDER BY id ASC;`)
		if err != nil {
			t.Fatalf("query sessions: %v", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				cerr := rows.Close()
				t.Fatalf("scan session id: %v", errors.Join(serr, cerr))
			}
			ids = append(ids, id)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr := rows.Close()
			t.Fatalf("iterate sessions: %v", errors.Join(rerr, cerr))
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close session rows: %v", cerr)
		}
		return ids
	}

	assertOutboxState := func(sid string, wantResolved bool) {
		t.Helper()
		var resAt sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = ?;`,
			"session:"+sid,
		).Scan(&resAt); err != nil {
			t.Fatalf("query outbox %s: %v", sid, err)
		}
		if wantResolved {
			if !resAt.Valid || resAt.Int64 != nowUnix {
				t.Fatalf("outbox(%s).resolved_at = %+v, want %d", sid, resAt, nowUnix)
			}
		} else if resAt.Valid {
			t.Fatalf("outbox(%s).resolved_at = %d, want NULL", sid, resAt.Int64)
		}
	}

	// 1. While all 3 runs are queued/running, ZERO expired idle flow worker sessions may be purged.
	purgedActive, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, FlowSessionRetentionSec)
	if err != nil {
		t.Fatalf("PurgeExpiredFlowSessions while active: %v", err)
	}
	if len(purgedActive) != 0 {
		t.Fatalf("purged while runs active = %+v, want empty", purgedActive)
	}
	if got := listSessions(); len(got) != len(allSessionIDs) {
		t.Fatalf("surviving sessions while active = %v (len %d), want %d", got, len(got), len(allSessionIDs))
	}
	for _, sid := range allSessionIDs {
		assertOutboxState(sid, false)
	}

	// 2. Transition each run sequentially to completed / failed / cancelled and verify exact 3-path purge.
	remaining := map[string]bool{}
	for _, sid := range allSessionIDs {
		remaining[sid] = true
	}
	for _, rf := range runs {
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = ?, finished_at = ? WHERE id = ?;`,
			rf.terminalStatus, baseUnix, rf.runID,
		); err != nil {
			t.Fatalf("transition %s -> %s: %v", rf.runID, rf.terminalStatus, err)
		}

		purged, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, FlowSessionRetentionSec)
		if err != nil {
			t.Fatalf("PurgeExpiredFlowSessions after %s=%s: %v", rf.runID, rf.terminalStatus, err)
		}
		gotIDs := make([]string, len(purged))
		for i, p := range purged {
			gotIDs[i] = p.ID
		}
		wantIDs := []string{"s-" + rf.tag + "-active", "s-" + rf.tag + "-node", "s-" + rf.tag + "-worker"}
		if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
			t.Fatalf("purged after %s=%s: got %v, want %v", rf.runID, rf.terminalStatus, gotIDs, wantIDs)
		}

		for _, sid := range wantIDs {
			delete(remaining, sid)
			assertOutboxState(sid, true)
		}
		for sid := range remaining {
			assertOutboxState(sid, false)
		}
		if gotSurviving := listSessions(); len(gotSurviving) != len(remaining) {
			t.Fatalf("surviving sessions after %s=%s: got %v, want %d remaining", rf.runID, rf.terminalStatus, gotSurviving, len(remaining))
		}

		var wsid sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT worker_session_id FROM flow_nodes WHERE id = ?;`,
			"n-"+rf.tag+"-worker",
		).Scan(&wsid); err != nil {
			t.Fatalf("query worker_session_id for n-%s-worker: %v", rf.tag, err)
		}
		if wsid.Valid {
			t.Fatalf("flow_nodes(n-%s-worker).worker_session_id = %q, want NULL", rf.tag, wsid.String)
		}
	}

	if got := listSessions(); len(got) != 0 {
		t.Fatalf("expected 0 sessions after all runs terminal, got %v", got)
	}
}

func TestAutoArchiveExpiredSessionsBoundaryAndGuards(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")

	const retentionSec int64 = 48 * 3600 // 172800s
	baseUnix := clk.Now().Unix()
	nowUnix := baseUnix + retentionSec

	for _, fr := range []struct{ id, status string }{
		{"run-queued", "queued"},
		{"run-running", "running"},
		{"run-completed", "completed"},
		{"run-failed", "failed"},
		{"run-cancelled", "cancelled"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, primary_project_id, title, current_wave, total_waves, status, created_at)
			VALUES (?, 'p1', ?, 1, 1, ?, ?);`, fr.id, fr.id, fr.status, baseUnix,
		); err != nil {
			t.Fatalf("seed flow_run %s: %v", fr.id, err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, updated_at)
		VALUES ('n-1', 'run-completed', 1, 'agent', 'p1', 'Node 1', 'done', ?);`, baseUnix,
	); err != nil {
		t.Fatalf("seed flow_node: %v", err)
	}

	mkSess := func(id, source, state string, runID, nodeID *string, updatedAt int64) SessionRecord {
		return SessionRecord{
			ID:                id,
			PrimaryProjectID:  strPtr("p1"),
			ActiveFlowRunID:   runID,
			FlowNodeID:        nodeID,
			Title:             id,
			Source:            source,
			WorktreePath:      "/tmp/wt-" + id,
			EngineID:          "eng",
			ModelID:           "mod",
			BehaviorProfileID: "prof",
			AttentionState:    state,
			UpdatedAt:         updatedAt,
		}
	}

	oldTS := nowUnix - retentionSec - 500
	cases := []struct {
		rec            SessionRecord
		wantStateAfter string
	}{
		// Exact boundary: 1s below retention stays idle; exact retention transitions to archived.
		{mkSess("s-keep-boundary", "web", "idle", nil, nil, nowUnix-(retentionSec-1)), "idle"},
		{mkSess("s-arch-boundary", "web", "idle", nil, nil, nowUnix-retentionSec), "archived"},
		{mkSess("s-arch-blank-node", "interactive", "idle", nil, strPtr("   "), oldTS-10), "archived"},
		// Guards: source='flow' and non-empty flow_node_id MUST NOT be archived.
		{mkSess("s-guard-flow-src", "flow", "idle", nil, nil, oldTS), "idle"},
		{mkSess("s-guard-flow-node", "web", "idle", nil, strPtr("n-1"), oldTS), "idle"},
		// Guards: non-idle attention states MUST NOT be archived.
		{mkSess("s-guard-running", "web", "running", nil, nil, oldTS), "running"},
		{mkSess("s-guard-waiting", "web", "waiting_exec", nil, nil, oldTS), "waiting_exec"},
		{mkSess("s-guard-blocked", "web", "blocked", nil, nil, oldTS), "blocked"},
		{mkSess("s-guard-handoff", "web", "handoff", nil, nil, oldTS), "handoff"},
		{mkSess("s-guard-errored", "web", "errored", nil, nil, oldTS), "errored"},
		{mkSess("s-guard-archived", "web", "archived", nil, nil, oldTS), "archived"},
		// Guards: idle sessions pointing to queued/running flow_runs MUST NOT be archived.
		{mkSess("s-guard-run-queued", "web", "idle", strPtr("run-queued"), nil, oldTS), "idle"},
		{mkSess("s-guard-run-running", "web", "idle", strPtr("run-running"), nil, oldTS), "idle"},
		// Guards: pending prompt_queue item and active flow_runs linked via origin_session_id MUST NOT be archived.
		{mkSess("s-guard-prompt-queue", "web", "idle", nil, nil, oldTS), "idle"},
		{mkSess("s-guard-origin-queued", "web", "idle", nil, nil, oldTS), "idle"},
		{mkSess("s-guard-origin-running-finished-ref", "web", "idle", strPtr("run-completed"), nil, oldTS), "idle"},
		// Terminal flow runs (completed/failed/cancelled, including origin_session_id linkage): idle sessions MUST be archived.
		{mkSess("s-arch-origin-completed", "web", "idle", nil, nil, oldTS-4), "archived"},
		{mkSess("s-arch-run-completed", "web", "idle", strPtr("run-completed"), nil, oldTS-1), "archived"},
		{mkSess("s-arch-run-failed", "web", "idle", strPtr("run-failed"), nil, oldTS-2), "archived"},
		{mkSess("s-arch-run-cancelled", "web", "idle", strPtr("run-cancelled"), nil, oldTS-3), "archived"},
	}
	for _, tc := range cases {
		if err := store.InsertSession(ctx, tc.rec); err != nil {
			t.Fatalf("InsertSession %s: %v", tc.rec.ID, err)
		}
	}

	if err := store.InsertPromptQueueItem(ctx, PromptQueueRecord{
		ID:        "pq-guard-1",
		SessionID: "s-guard-prompt-queue",
		Mode:      "queue",
		Content:   "queued user prompt",
		Position:  1,
		CreatedAt: baseUnix,
	}); err != nil {
		t.Fatalf("InsertPromptQueueItem pq-guard-1: %v", err)
	}
	for _, fr := range []struct{ id, originSID, status string }{
		{"run-origin-queued", "s-guard-origin-queued", "queued"},
		{"run-origin-running", "s-guard-origin-running-finished-ref", "running"},
		{"run-origin-completed", "s-arch-origin-completed", "completed"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at)
			VALUES (?, 'p1', ?, ?, 1, 1, ?, ?);`,
			fr.id, fr.originSID, fr.id, fr.status, baseUnix,
		); err != nil {
			t.Fatalf("seed origin flow_run %s: %v", fr.id, err)
		}
	}

	preResolvedAt := baseUnix - 77
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json, resolved_at)
		VALUES ('aa-open-1', 'session:s-arch-boundary', 1, 's-arch-boundary', '{}', NULL),
		       ('aa-prev-1', 'session:s-arch-boundary', 1, 's-arch-boundary', '{}', ?),
		       ('aa-open-2', 'session:s-arch-run-completed', 1, 's-arch-run-completed', '{}', NULL),
		       ('aa-open-3', 'session:s-arch-origin-completed', 1, 's-arch-origin-completed', '{}', NULL),
		       ('aa-keep-1', 'session:s-keep-boundary', 1, 's-keep-boundary', '{}', NULL),
		       ('aa-keep-2', 'session:s-guard-flow-src', 1, 's-guard-flow-src', '{}', NULL),
		       ('aa-keep-3', 'session:s-guard-handoff', 1, 's-guard-handoff', '{}', NULL),
		       ('aa-keep-4', 'session:s-guard-archived', 1, 's-guard-archived', '{}', NULL),
		       ('aa-keep-5', 'session:s-guard-run-running', 1, 's-guard-run-running', '{}', NULL),
		       ('aa-keep-6', 'session:s-guard-prompt-queue', 1, 's-guard-prompt-queue', '{}', NULL),
		       ('aa-keep-7', 'session:s-guard-origin-queued', 1, 's-guard-origin-queued', '{}', NULL),
		       ('aa-keep-8', 'session:s-guard-origin-running-finished-ref', 1, 's-guard-origin-running-finished-ref', '{}', NULL);`,
		preResolvedAt,
	); err != nil {
		t.Fatalf("seed outbox_notifications: %v", err)
	}

	// 1. retentionSec <= 0 returns (nil, nil) with 0 DB mutations.
	for _, disabledTTL := range []int64{0, -1, -3600} {
		got, err := store.AutoArchiveExpiredSessions(ctx, nowUnix, disabledTTL)
		if err != nil || got != nil {
			t.Fatalf("AutoArchiveExpiredSessions(ttl=%d) = (%v, %v), want (nil, nil)", disabledTTL, got, err)
		}
	}
	for _, tc := range cases {
		var st string
		var upd int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, tc.rec.ID).Scan(&st, &upd); err != nil {
			t.Fatalf("check disabled state %s: %v", tc.rec.ID, err)
		}
		if st != tc.rec.AttentionState || upd != tc.rec.UpdatedAt {
			t.Fatalf("session %s mutated when retentionSec <= 0: got (%q, %d), want (%q, %d)",
				tc.rec.ID, st, upd, tc.rec.AttentionState, tc.rec.UpdatedAt)
		}
	}
	var unresolvedBefore int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox_notifications WHERE resolved_at IS NULL;`).Scan(&unresolvedBefore); err != nil {
		t.Fatalf("count unresolved outbox before: %v", err)
	}
	if unresolvedBefore != 11 {
		t.Fatalf("unresolved outbox count before = %d, want 11", unresolvedBefore)
	}

	// 2. Run auto-archive with positive retentionSec and verify exact archived IDs, preserved updated_at, and outbox resolution.
	archived, err := store.AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		t.Fatalf("AutoArchiveExpiredSessions: %v", err)
	}
	wantArchived := []string{
		"s-arch-blank-node",
		"s-arch-boundary",
		"s-arch-origin-completed",
		"s-arch-run-cancelled",
		"s-arch-run-completed",
		"s-arch-run-failed",
	}
	if strings.Join(archived, ",") != strings.Join(wantArchived, ",") {
		t.Fatalf("archived = %v, want %v", archived, wantArchived)
	}

	for _, tc := range cases {
		var st string
		var upd int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, tc.rec.ID).Scan(&st, &upd); err != nil {
			t.Fatalf("query session %s after archive: %v", tc.rec.ID, err)
		}
		if st != tc.wantStateAfter {
			t.Fatalf("session %s attention_state = %q, want %q", tc.rec.ID, st, tc.wantStateAfter)
		}
		if upd != tc.rec.UpdatedAt {
			t.Fatalf("session %s updated_at overwritten: got %d, want original %d", tc.rec.ID, upd, tc.rec.UpdatedAt)
		}
	}

	for _, dedupKey := range []string{"aa-open-1", "aa-open-2", "aa-open-3"} {
		var resAt sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = ?;`, dedupKey).Scan(&resAt); err != nil {
			t.Fatalf("query outbox %s: %v", dedupKey, err)
		}
		if !resAt.Valid || resAt.Int64 != nowUnix {
			t.Fatalf("outbox(%s).resolved_at = %+v, want %d", dedupKey, resAt, nowUnix)
		}
	}
	var prevRes sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = 'aa-prev-1';`).Scan(&prevRes); err != nil {
		t.Fatalf("query aa-prev-1: %v", err)
	}
	if !prevRes.Valid || prevRes.Int64 != preResolvedAt {
		t.Fatalf("already-resolved outbox aa-prev-1 overwritten: got %+v, want %d", prevRes, preResolvedAt)
	}
	for _, dedupKey := range []string{"aa-keep-1", "aa-keep-2", "aa-keep-3", "aa-keep-4", "aa-keep-5", "aa-keep-6", "aa-keep-7", "aa-keep-8"} {
		var resAt sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = ?;`, dedupKey).Scan(&resAt); err != nil {
			t.Fatalf("query kept outbox %s: %v", dedupKey, err)
		}
		if resAt.Valid {
			t.Fatalf("kept outbox(%s).resolved_at = %d, want NULL", dedupKey, resAt.Int64)
		}
	}

	// 3. Idempotent on second call at the same timestamp.
	again, err := store.AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		t.Fatalf("second AutoArchiveExpiredSessions: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second AutoArchiveExpiredSessions returned %v, want empty", again)
	}

	// 4. Once pending prompt_queue items are drained and origin-linked flow_runs finish, those sessions auto-archive cleanly.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM prompt_queue WHERE id = 'pq-guard-1';`); err != nil {
		t.Fatalf("delete pq-guard-1: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = 'run-origin-queued';`, baseUnix); err != nil {
		t.Fatalf("complete run-origin-queued: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-origin-running';`, baseUnix); err != nil {
		t.Fatalf("fail run-origin-running: %v", err)
	}
	unblocked, err := store.AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		t.Fatalf("AutoArchiveExpiredSessions after unblocking: %v", err)
	}
	wantUnblocked := []string{
		"s-guard-origin-queued",
		"s-guard-origin-running-finished-ref",
		"s-guard-prompt-queue",
	}
	if strings.Join(unblocked, ",") != strings.Join(wantUnblocked, ",") {
		t.Fatalf("unblocked archived = %v, want %v", unblocked, wantUnblocked)
	}
	for _, sid := range wantUnblocked {
		var st string
		var upd int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, sid).Scan(&st, &upd); err != nil {
			t.Fatalf("query unblocked session %s: %v", sid, err)
		}
		if st != "archived" || upd != oldTS {
			t.Fatalf("unblocked session %s = (%q, %d), want ('archived', %d)", sid, st, upd, oldTS)
		}
	}
	for _, dedupKey := range []string{"aa-keep-6", "aa-keep-7", "aa-keep-8"} {
		var resAt sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = ?;`, dedupKey).Scan(&resAt); err != nil {
			t.Fatalf("query unblocked outbox %s: %v", dedupKey, err)
		}
		if !resAt.Valid || resAt.Int64 != nowUnix {
			t.Fatalf("unblocked outbox(%s).resolved_at = %+v, want %d", dedupKey, resAt, nowUnix)
		}
	}
}

func validTestProposal(dedupKey string) KnowledgeProposal {
	return KnowledgeProposal{
		SourceKind:      "gate_recovery",
		SourceDedupKey:  dedupKey,
		Dimension:       "INV",
		TargetKind:      "rule",
		TargetPath:      "docs/rules/sqlite.md",
		Title:           "Enforce SQLite foreign keys",
		Cue:             "When opening a SQLite connection pool",
		Lesson:          "Always set PRAGMA foreign_keys = ON on both writer and reader pools.",
		ProposedContent: "- Enforce PRAGMA foreign_keys = ON on every pool.\n",
	}
}

func TestKnowledgeProposalsCRUDDedupListAndReview(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	baseNow := clk.Now().Unix()

	// 1. Insert with minimal required fields -> auto ULID, default timestamps/enums/JSON.
	inserted, id1, err := store.InsertKnowledgeProposal(ctx, validTestProposal("dedup:gate:1"))
	if err != nil {
		t.Fatalf("InsertKnowledgeProposal initial: %v", err)
	}
	if !inserted || len(id1) != 26 {
		t.Fatalf("InsertKnowledgeProposal = (inserted=%v, id=%q), want (true, 26-char ULID)", inserted, id1)
	}

	got, err := store.GetKnowledgeProposal(ctx, id1)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal(%s): %v", id1, err)
	}
	if got.ID != id1 || got.ProjectID != nil || got.SessionID != nil ||
		got.SourceKind != "gate_recovery" || got.SourceDedupKey != "dedup:gate:1" ||
		got.Dimension != "INV" || got.TargetKind != "rule" ||
		got.TargetPath != "docs/rules/sqlite.md" || got.Title != "Enforce SQLite foreign keys" ||
		got.EvidenceJSON != "{}" || got.Confidence != "medium" ||
		got.LintStatus != "pending" || got.LintReport != "" ||
		got.CriticVerdict != "pending" || got.CriticNotes != "" ||
		got.Status != "pending" || got.AppliedRef != nil ||
		got.CreatedAt != baseNow || got.ResolvedAt != nil ||
		got.AdjudicatedBy != "" || got.AdjudicatedAt != nil || got.AdjudicationJSON != "{}" {
		t.Fatalf("GetKnowledgeProposal mismatch: %+v", got)
	}

	// Verify JSON tags match all 25 schema columns verbatim.
	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(KnowledgeProposal): %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawJSON, &rawMap); err != nil {
		t.Fatalf("json.Unmarshal(KnowledgeProposal): %v", err)
	}
	wantCols := []string{
		"id", "project_id", "session_id", "source_kind", "source_dedup_key",
		"dimension", "target_kind", "target_path", "title", "cue", "lesson",
		"evidence_json", "confidence", "proposed_content",
		"lint_status", "lint_report", "critic_verdict", "critic_notes",
		"status", "applied_ref", "created_at", "resolved_at",
		"adjudicated_by", "adjudicated_at", "adjudication_json",
	}
	if len(rawMap) != len(wantCols) {
		t.Fatalf("JSON field count = %d, want %d: %v", len(rawMap), len(wantCols), rawMap)
	}
	for _, col := range wantCols {
		if _, ok := rawMap[col]; !ok {
			t.Fatalf("missing JSON tag %q in marshaled KnowledgeProposal", col)
		}
	}

	// 2. Duplicate source_dedup_key returns (false, existingID, nil) cleanly without mutating DB.
	dup := validTestProposal("dedup:gate:1")
	dup.Title = "Duplicate title that must not overwrite"
	dupInserted, dupID, err := store.InsertKnowledgeProposal(ctx, dup)
	if err != nil {
		t.Fatalf("InsertKnowledgeProposal duplicate: %v", err)
	}
	if dupInserted || dupID != id1 {
		t.Fatalf("duplicate insert = (inserted=%v, id=%q), want (false, %q)", dupInserted, dupID, id1)
	}
	var totalCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&totalCount); err != nil {
		t.Fatalf("count proposals: %v", err)
	}
	if totalCount != 1 {
		t.Fatalf("row count after dedup = %d, want 1", totalCount)
	}

	// 3. GetKnowledgeProposal on missing ID returns ErrProposalNotFound.
	if _, err := store.GetKnowledgeProposal(ctx, "nonexistent-id"); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("GetKnowledgeProposal missing err = %v, want ErrProposalNotFound", err)
	}

	// 4. UpdateKnowledgeProposalReview updates review fields and guards errors.
	if err := store.UpdateKnowledgeProposalReview(ctx, id1, "passed", "all checks clean", "pass", "verified invariant"); err != nil {
		t.Fatalf("UpdateKnowledgeProposalReview: %v", err)
	}
	afterRev, err := store.GetKnowledgeProposal(ctx, id1)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after review: %v", err)
	}
	if afterRev.LintStatus != "passed" || afterRev.LintReport != "all checks clean" ||
		afterRev.CriticVerdict != "pass" || afterRev.CriticNotes != "verified invariant" {
		t.Fatalf("review fields mismatch: %+v", afterRev)
	}
	if err := store.UpdateKnowledgeProposalReview(ctx, "missing-id", "passed", "", "pass", ""); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("UpdateKnowledgeProposalReview missing err = %v, want ErrProposalNotFound", err)
	}
	if err := store.UpdateKnowledgeProposalReview(ctx, id1, "bogus", "bad", "pass", "bad"); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("UpdateKnowledgeProposalReview invalid lint_status err = %v, want ErrInvalidProposal", err)
	}
	if err := store.UpdateKnowledgeProposalReview(ctx, id1, "passed", "bad", "bogus", "bad"); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("UpdateKnowledgeProposalReview invalid critic_verdict err = %v, want ErrInvalidProposal", err)
	}
	stillClean, err := store.GetKnowledgeProposal(ctx, id1)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal post-reject: %v", err)
	}
	if stillClean.LintReport != "all checks clean" || stillClean.CriticNotes != "verified invariant" {
		t.Fatalf("rejected review update mutated row: %+v", stillClean)
	}

	// 5. ListKnowledgeProposals: ordering (created_at DESC, id DESC), status filter, default/cap limits.
	pA := validTestProposal("dedup:order:a")
	pA.ID = "01ORDERAAAAAAAAAAAAAAAAAAA"
	pA.CreatedAt = baseNow + 10
	pA.Status = "approved"
	if ok, _, err := store.InsertKnowledgeProposal(ctx, pA); err != nil || !ok {
		t.Fatalf("insert pA: ok=%v err=%v", ok, err)
	}
	pB := validTestProposal("dedup:order:b")
	pB.ID = "01ORDERBBBBBBBBBBBBBBBBBBB"
	pB.CreatedAt = baseNow + 10
	pB.Status = "approved"
	if ok, _, err := store.InsertKnowledgeProposal(ctx, pB); err != nil || !ok {
		t.Fatalf("insert pB: ok=%v err=%v", ok, err)
	}

	allRows, err := store.ListKnowledgeProposals(ctx, "", 10)
	if err != nil {
		t.Fatalf("ListKnowledgeProposals all: %v", err)
	}
	if len(allRows) != 3 || allRows[0].ID != pB.ID || allRows[1].ID != pA.ID || allRows[2].ID != id1 {
		t.Fatalf("unexpected order: got [%s, %s, %s], want [%s, %s, %s]",
			allRows[0].ID, allRows[1].ID, allRows[2].ID, pB.ID, pA.ID, id1)
	}

	approvedRows, err := store.ListKnowledgeProposals(ctx, "approved", 10)
	if err != nil {
		t.Fatalf("ListKnowledgeProposals approved: %v", err)
	}
	if len(approvedRows) != 2 || approvedRows[0].ID != pB.ID || approvedRows[1].ID != pA.ID {
		t.Fatalf("approvedRows = %+v, want [pB, pA]", approvedRows)
	}
	rejectedRows, err := store.ListKnowledgeProposals(ctx, "rejected", 10)
	if err != nil || len(rejectedRows) != 0 {
		t.Fatalf("rejectedRows = (%d, %v), want (0, nil)", len(rejectedRows), err)
	}
	if _, err := store.ListKnowledgeProposals(ctx, "invalid_status", 10); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("ListKnowledgeProposals invalid filter err = %v, want ErrInvalidProposal", err)
	}

	for i := range 205 {
		p := validTestProposal(fmt.Sprintf("dedup:bulk:%03d", i))
		p.CreatedAt = baseNow + 100 + int64(i)
		if ok, _, err := store.InsertKnowledgeProposal(ctx, p); err != nil || !ok {
			t.Fatalf("bulk insert %d: ok=%v err=%v", i, ok, err)
		}
	}
	defList, err := store.ListKnowledgeProposals(ctx, "", 0)
	if err != nil {
		t.Fatalf("ListKnowledgeProposals default limit: %v", err)
	}
	if len(defList) != 50 {
		t.Fatalf("default limit len = %d, want 50", len(defList))
	}
	capList, err := store.ListKnowledgeProposals(ctx, "", 500)
	if err != nil {
		t.Fatalf("ListKnowledgeProposals capped limit: %v", err)
	}
	if len(capList) != 200 {
		t.Fatalf("capped limit len = %d, want 200", len(capList))
	}
}

func TestKnowledgeProposalsCASTransitionAndConcurrentRace(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	inserted, id, err := store.InsertKnowledgeProposal(ctx, validTestProposal("dedup:cas:seq"))
	if err != nil || !inserted {
		t.Fatalf("InsertKnowledgeProposal: ok=%v err=%v", inserted, err)
	}

	// Missing ID -> ErrProposalNotFound.
	if _, err := store.TransitionKnowledgeProposalStatus(ctx, "missing-id", "pending", "approved", nil); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("missing transition err = %v, want ErrProposalNotFound", err)
	}
	// Invalid status enum -> ErrInvalidProposal.
	if _, err := store.TransitionKnowledgeProposalStatus(ctx, id, "bogus", "approved", nil); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("invalid fromStatus err = %v, want ErrInvalidProposal", err)
	}
	if _, err := store.TransitionKnowledgeProposalStatus(ctx, id, "pending", "bogus", nil); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("invalid toStatus err = %v, want ErrInvalidProposal", err)
	}

	// Valid CAS: pending -> approved sets resolved_at from clock.
	clk.Advance(42 * time.Second)
	approveTS := clk.Now().Unix()
	approved, err := store.TransitionKnowledgeProposalStatus(ctx, id, "pending", "approved", nil)
	if err != nil {
		t.Fatalf("pending->approved: %v", err)
	}
	if approved.Status != "approved" || approved.AppliedRef != nil || approved.ResolvedAt == nil || *approved.ResolvedAt != approveTS {
		t.Fatalf("approved proposal = %+v, want status=approved resolved_at=%d", approved, approveTS)
	}

	// Double resolve from pending -> rejected returns ErrProposalAlreadyResolved with 0 mutations.
	if _, err := store.TransitionKnowledgeProposalStatus(ctx, id, "pending", "rejected", nil); !errors.Is(err, ErrProposalAlreadyResolved) {
		t.Fatalf("double resolve err = %v, want ErrProposalAlreadyResolved", err)
	}

	// Valid CAS: approved -> applied sets applied_ref and updates resolved_at.
	clk.Advance(18 * time.Second)
	applyTS := clk.Now().Unix()
	ref := "commit:deadbeef"
	applied, err := store.TransitionKnowledgeProposalStatus(ctx, id, "approved", "applied", &ref)
	if err != nil {
		t.Fatalf("approved->applied: %v", err)
	}
	if applied.Status != "applied" || applied.AppliedRef == nil || *applied.AppliedRef != ref ||
		applied.ResolvedAt == nil || *applied.ResolvedAt != applyTS {
		t.Fatalf("applied proposal = %+v, want status=applied ref=%q resolved_at=%d", applied, ref, applyTS)
	}

	// Transitioning back to pending clears resolved_at and applied_ref.
	reopened, err := store.TransitionKnowledgeProposalStatus(ctx, id, "applied", "pending", nil)
	if err != nil {
		t.Fatalf("applied->pending: %v", err)
	}
	if reopened.Status != "pending" || reopened.ResolvedAt != nil || reopened.AppliedRef != nil {
		t.Fatalf("reopened proposal = %+v, want status=pending resolved_at=nil applied_ref=nil", reopened)
	}

	// 20-goroutine concurrent CAS race: exactly 1 succeeds, 19 return ErrProposalAlreadyResolved.
	insertedRace, raceID, err := store.InsertKnowledgeProposal(ctx, validTestProposal("dedup:cas:race"))
	if err != nil || !insertedRace {
		t.Fatalf("InsertKnowledgeProposal race: ok=%v err=%v", insertedRace, err)
	}
	const n = 20
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			target := "approved"
			if idx%2 == 1 {
				target = "rejected"
			}
			_, errs[idx] = store.TransitionKnowledgeProposalStatus(ctx, raceID, "pending", target, nil)
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	okCount := 0
	conflictCount := 0
	for i, cerr := range errs {
		switch {
		case cerr == nil:
			okCount++
		case errors.Is(cerr, ErrProposalAlreadyResolved):
			conflictCount++
		default:
			t.Fatalf("goroutine %d unexpected err: %v", i, cerr)
		}
	}
	if okCount != 1 || conflictCount != n-1 {
		t.Fatalf("CAS race results: ok=%d alreadyResolved=%d, want 1 and %d", okCount, conflictCount, n-1)
	}
}

func TestKnowledgeProposalsValidationCheckConstraintsAndFKSetNull(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	// 1. Go-level validation rejects invalid enums, missing required fields, and invalid JSON with 0 rows committed.
	invalidCases := []struct {
		name   string
		mutate func(*KnowledgeProposal)
	}{
		{"invalid_source_kind", func(p *KnowledgeProposal) { p.SourceKind = "unknown_source" }},
		{"empty_dedup_key", func(p *KnowledgeProposal) { p.SourceDedupKey = "   " }},
		{"invalid_dimension", func(p *KnowledgeProposal) { p.Dimension = "GEN" }},
		{"invalid_target_kind", func(p *KnowledgeProposal) { p.TargetKind = "binary" }},
		{"empty_target_path", func(p *KnowledgeProposal) { p.TargetPath = "" }},
		{"empty_title", func(p *KnowledgeProposal) { p.Title = "" }},
		{"empty_lesson", func(p *KnowledgeProposal) { p.Lesson = "  " }},
		{"empty_proposed_content", func(p *KnowledgeProposal) { p.ProposedContent = "\n\t" }},
		{"invalid_evidence_json", func(p *KnowledgeProposal) { p.EvidenceJSON = "{broken" }},
		{"invalid_confidence", func(p *KnowledgeProposal) { p.Confidence = "extreme" }},
		{"invalid_lint_status", func(p *KnowledgeProposal) { p.LintStatus = "warn" }},
		{"invalid_critic_verdict", func(p *KnowledgeProposal) { p.CriticVerdict = "maybe" }},
		{"invalid_status", func(p *KnowledgeProposal) { p.Status = "archived" }},
	}
	for _, tc := range invalidCases {
		p := validTestProposal("dedup:invalid:" + tc.name)
		tc.mutate(&p)
		if ins, id, err := store.InsertKnowledgeProposal(ctx, p); !errors.Is(err, ErrInvalidProposal) || ins || id != "" {
			t.Fatalf("%s: got (ins=%v, id=%q, err=%v), want (false, \"\", ErrInvalidProposal)", tc.name, ins, id, err)
		}
	}

	// 2. Direct SQL CHECK constraints must also reject every invalid enum at the SQLite layer.
	sqlInvalidChecks := []struct {
		name string
		sql  string
	}{
		{"source_kind", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at) VALUES ('ck1','bad','k1','INV','rule','a','t','l','c',1);`},
		{"dimension", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at) VALUES ('ck2','gate_recovery','k2','BAD','rule','a','t','l','c',1);`},
		{"target_kind", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at) VALUES ('ck3','gate_recovery','k3','INV','bad','a','t','l','c',1);`},
		{"confidence", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, confidence, proposed_content, created_at) VALUES ('ck4','gate_recovery','k4','INV','rule','a','t','l','bad','c',1);`},
		{"lint_status", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, lint_status, created_at) VALUES ('ck5','gate_recovery','k5','INV','rule','a','t','l','c','bad',1);`},
		{"critic_verdict", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, critic_verdict, created_at) VALUES ('ck6','gate_recovery','k6','INV','rule','a','t','l','c','bad',1);`},
		{"status", `INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, status, created_at) VALUES ('ck7','gate_recovery','k7','INV','rule','a','t','l','c','bad',1);`},
	}
	for _, tc := range sqlInvalidChecks {
		if _, err := store.Writer().ExecContext(ctx, tc.sql); err == nil {
			t.Fatalf("expected SQLite CHECK constraint failure for %s", tc.name)
		}
	}

	// 3. FK enforcement rejects non-existent project_id and session_id.
	badProj := validTestProposal("dedup:fk:bad-proj")
	badProj.ProjectID = strPtr("no-such-project")
	if _, _, err := store.InsertKnowledgeProposal(ctx, badProj); err == nil {
		t.Fatal("expected FK failure for nonexistent project_id")
	}
	badSess := validTestProposal("dedup:fk:bad-sess")
	badSess.SessionID = strPtr("no-such-session")
	if _, _, err := store.InsertKnowledgeProposal(ctx, badSess); err == nil {
		t.Fatal("expected FK failure for nonexistent session_id")
	}

	var countAfterRejects int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&countAfterRejects); err != nil {
		t.Fatalf("count after rejects: %v", err)
	}
	if countAfterRejects != 0 {
		t.Fatalf("rows committed after rejected inserts = %d, want 0", countAfterRejects)
	}

	// 4. FK ON DELETE SET NULL for both session_id and project_id.
	seedProject(t, store, "proj-kp", "KP")
	seedSession(t, store, "sess-kp", strPtr("proj-kp"), "kp session", "idle")

	p := validTestProposal("dedup:fk:setnull")
	p.ProjectID = strPtr("proj-kp")
	p.SessionID = strPtr("sess-kp")
	p.EvidenceJSON = `{"turn":1}`
	p.CreatedAt = now
	ok, propID, err := store.InsertKnowledgeProposal(ctx, p)
	if err != nil || !ok {
		t.Fatalf("insert FK-linked proposal: ok=%v err=%v", ok, err)
	}

	// Deleting session sets session_id = NULL while preserving project_id and proposal row.
	if err := store.DeleteSession(ctx, "sess-kp"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	afterSessDel, err := store.GetKnowledgeProposal(ctx, propID)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after session delete: %v", err)
	}
	if afterSessDel.SessionID != nil {
		t.Fatalf("session_id after DeleteSession = %q, want nil", *afterSessDel.SessionID)
	}
	if afterSessDel.ProjectID == nil || *afterSessDel.ProjectID != "proj-kp" {
		t.Fatalf("project_id after DeleteSession = %v, want proj-kp", afterSessDel.ProjectID)
	}

	// Deleting project sets project_id = NULL while preserving proposal row.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM projects WHERE id = 'proj-kp';`); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	afterProjDel, err := store.GetKnowledgeProposal(ctx, propID)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after project delete: %v", err)
	}
	if afterProjDel.ProjectID != nil || afterProjDel.SessionID != nil {
		t.Fatalf("after project delete: project_id=%v session_id=%v, want nil, nil", afterProjDel.ProjectID, afterProjDel.SessionID)
	}
}

func TestMigrationV2ToV3KnowledgeProposalsIdempotent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v2.db")

	// 1. Seed a realistic pre-existing v2 database (schema_migrations 1 & 2, NO knowledge_proposals table).
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v2 fixture: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("create schema_migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV1SQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v1/v2 base schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, 1700000000), (2, 1700000001);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("record v1/v2 migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p-v2', 'PV2', 'app', 'Legacy Proj', '/tmp/legacy', 'blue', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy project: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, effort, behavior_profile_id, attention_state, updated_at
		) VALUES ('s-v2', 'p-v2', '[]', 'Legacy V2 Session', 'web', '/tmp/wt', 'eng', 'mod', 'high', 'prof', 'idle', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy session: %v", errors.Join(err, cerr))
	}
	// Verify knowledge_proposals does not exist yet in the v2 fixture.
	var preTableCount int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'knowledge_proposals';`).Scan(&preTableCount); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("check pre-migration table: %v", errors.Join(err, cerr))
	}
	if preTableCount != 0 {
		cerr := rawDB.Close()
		t.Fatalf("pre-migration knowledge_proposals count = %d, want 0 (close err=%v)", preTableCount, cerr)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// 2. Open with db.Open -> must apply migration v3, create table & index, enforce pragmas.
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700002000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v2 -> v3): %v", err)
	}

	var migCount, idxCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3;`).Scan(&migCount); err != nil {
		cerr := store.Close()
		t.Fatalf("query migration v3: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_knowledge_proposals_status';`).Scan(&idxCount); err != nil {
		cerr := store.Close()
		t.Fatalf("query index: %v", errors.Join(err, cerr))
	}
	if migCount != 1 || idxCount != 1 {
		cerr := store.Close()
		t.Fatalf("post-migration counts: migV3=%d idx=%d, want 1 and 1 (close err=%v)", migCount, idxCount, cerr)
	}

	// Reader pool must remain query_only=1 and foreign_keys=1 on migrated DB.
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM knowledge_proposals;`); err == nil {
		cerr := store.Close()
		t.Fatalf("expected reader pool to reject writes on knowledge_proposals (close err=%v)", cerr)
	}

	// Insert a proposal linked to pre-existing project & session.
	p := validTestProposal("dedup:mig:v3")
	p.ProjectID = strPtr("p-v2")
	p.SessionID = strPtr("s-v2")
	ok, propID, err := store.InsertKnowledgeProposal(ctx, p)
	if err != nil || !ok {
		cerr := store.Close()
		t.Fatalf("insert proposal on migrated DB: ok=%v err=%v", ok, errors.Join(err, cerr))
	}

	// 3. Remove version 3 marker while keeping knowledge_proposals table/data and reopen to prove idempotency.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 3;`); err != nil {
		cerr := store.Close()
		t.Fatalf("delete v3 marker: %v", errors.Join(err, cerr))
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before idempotent reopen: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open idempotent v3 reopen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened store: %v", cerr)
		}
	})

	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3;`).Scan(&migCount); err != nil {
		t.Fatalf("recheck v3 marker: %v", err)
	}
	if migCount != 1 {
		t.Fatalf("v3 marker count after idempotent reopen = %d, want 1", migCount)
	}
	preserved, err := reopened.GetKnowledgeProposal(ctx, propID)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after idempotent reopen: %v", err)
	}
	if preserved.ID != propID || preserved.ProjectID == nil || *preserved.ProjectID != "p-v2" ||
		preserved.SessionID == nil || *preserved.SessionID != "s-v2" {
		t.Fatalf("preserved proposal mismatch: %+v", preserved)
	}
}

func assertDBUserSettingsEqual(t *testing.T, got, want config.UserSettings) {
	t.Helper()
	if got.Theme != want.Theme ||
		got.UILanguage != want.UILanguage ||
		got.AgentLanguage != want.AgentLanguage ||
		got.DefaultMode != want.DefaultMode ||
		got.DefaultUnattended != want.DefaultUnattended ||
		got.SendKey != want.SendKey ||
		got.ThinkingDisplay != want.ThinkingDisplay ||
		got.FontScale != want.FontScale ||
		got.CodeWrap != want.CodeWrap ||
		got.HideFlowSessions != want.HideFlowSessions ||
		got.NotifyBrowser != want.NotifyBrowser ||
		got.NotifySound != want.NotifySound ||
		got.FlowSessionRetentionHours != want.FlowSessionRetentionHours ||
		got.FlowNodeRetentionHours != want.FlowNodeRetentionHours ||
		got.FlowNodeAutoDismissHours != want.FlowNodeAutoDismissHours ||
		got.SessionAutoArchiveHours != want.SessionAutoArchiveHours ||
		got.AutoAdjudicate != want.AutoAdjudicate ||
		got.AutoMacroSynthesis != want.AutoMacroSynthesis ||
		got.PruneIdleEpochs != want.PruneIdleEpochs {
		t.Fatalf("UserSettings scalar mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	if got.FeatureModels == nil {
		t.Fatal("FeatureModels is nil, want non-nil map")
	}
	if len(got.FeatureModels) != len(want.FeatureModels) {
		t.Fatalf("FeatureModels len = %d (%+v), want %d (%+v)", len(got.FeatureModels), got.FeatureModels, len(want.FeatureModels), want.FeatureModels)
	}
	for k, wv := range want.FeatureModels {
		gv, ok := got.FeatureModels[k]
		if !ok || !gv.Equal(wv) {
			t.Fatalf("FeatureModels[%q] = (%+v, %v), want (%+v, true)", k, gv, ok, wv)
		}
	}
}

func TestAppSettingsMigrationV4AndUserSettingsCRUD(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	// 1. Verify migration v4 applied, app_settings table created, and pragmas enforced.
	var migV4Count, tblCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4;`).Scan(&migV4Count); err != nil {
		t.Fatalf("query migration v4: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'app_settings';`).Scan(&tblCount); err != nil {
		t.Fatalf("query app_settings table: %v", err)
	}
	if migV4Count != 1 || tblCount != 1 {
		t.Fatalf("fresh Open v4 state: migV4=%d table=%d, want 1 and 1", migV4Count, tblCount)
	}

	var writerFK, readerFK, readerQO int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
		t.Fatalf("writer foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
		t.Fatalf("reader foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
		t.Fatalf("reader query_only: %v", err)
	}
	if writerFK != 1 || readerFK != 1 || readerQO != 1 {
		t.Fatalf("pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
	}

	// Reader pool must reject writes to app_settings and commit 0 rows.
	if _, err := store.Reader().ExecContext(ctx, `INSERT INTO app_settings(key, value_json, updated_at) VALUES ('ro_test', '{}', 1);`); err == nil {
		t.Fatal("expected reader pool to reject write to app_settings under query_only=1")
	}
	var rowCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings;`).Scan(&rowCount); err != nil {
		t.Fatalf("count app_settings after rejected reader write: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("app_settings row count = %d, want 0", rowCount)
	}

	// 2. LoadUserSettings on empty table returns (DefaultUserSettings(), false, nil).
	gotEmpty, found, err := store.LoadUserSettings(ctx)
	if err != nil || found {
		t.Fatalf("LoadUserSettings(empty) = (found=%v, err=%v), want (false, nil)", found, err)
	}
	assertDBUserSettingsEqual(t, gotEmpty, config.DefaultUserSettings())

	// 3. SaveUserSettings -> LoadUserSettings roundtrip preserving HideFlowSessions:false, CodeWrap:true,
	// custom Theme, and FeatureModels overrides (while stripping unknown slots / empty-model entries).
	toSave := config.UserSettings{
		Theme:                     "tokyo-night",
		UILanguage:                "ja",
		AgentLanguage:             "en",
		DefaultMode:               "ask_plan",
		DefaultUnattended:         true,
		SendKey:                   "ctrl_enter",
		ThinkingDisplay:           "always_expanded",
		FontScale:                 "comfortable",
		CodeWrap:                  true,
		HideFlowSessions:          false,
		NotifyBrowser:             true,
		NotifySound:               true,
		FlowSessionRetentionHours: 48,
		FlowNodeRetentionHours:    240,
		FlowNodeAutoDismissHours:  12,
		SessionAutoArchiveHours:   168,
		FeatureModels: map[string]config.FeatureModelOverride{
			config.FeatureSlotChat:      {Engine: " eng-main ", Model: " model-chat ", BehaviorProfile: " prof-chat ", Effort: " high "},
			config.FeatureSlotArchitect: {Model: "model-arch"},
			config.FeatureSlotFlowAgent: {Engine: "eng-main", Model: "   "},
			"unknown_slot":              {Engine: "eng-main", Model: "model-ignored"},
		},
	}
	if err := store.SaveUserSettings(ctx, toSave, 0); err != nil {
		t.Fatalf("SaveUserSettings(nowUnix=0): %v", err)
	}
	var savedAt int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT updated_at FROM app_settings WHERE key = ?;`, UserSettingsKey).Scan(&savedAt); err != nil {
		t.Fatalf("query updated_at: %v", err)
	}
	if savedAt != clk.Now().Unix() {
		t.Fatalf("updated_at = %d, want %d", savedAt, clk.Now().Unix())
	}

	gotSaved, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings(saved) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	wantSaved := config.UserSettings{
		Theme:                     "tokyo-night",
		UILanguage:                "ja",
		AgentLanguage:             "en",
		DefaultMode:               "ask_plan",
		DefaultUnattended:         true,
		SendKey:                   "ctrl_enter",
		ThinkingDisplay:           "always_expanded",
		FontScale:                 "comfortable",
		CodeWrap:                  true,
		HideFlowSessions:          false,
		NotifyBrowser:             true,
		NotifySound:               true,
		FlowSessionRetentionHours: 48,
		FlowNodeRetentionHours:    240,
		FlowNodeAutoDismissHours:  12,
		SessionAutoArchiveHours:   168,
		FeatureModels: map[string]config.FeatureModelOverride{
			config.FeatureSlotChat:      {Engine: "eng-main", Model: "model-chat", BehaviorProfile: "prof-chat", Effort: "high"},
			config.FeatureSlotArchitect: {Model: "model-arch"},
		},
	}
	assertDBUserSettingsEqual(t, gotSaved, wantSaved)

	// Upsert with explicit nowUnix updates existing row in place and normalizes out-of-range retention fields to 0.
	updatedSettings := wantSaved
	updatedSettings.Theme = "catppuccin-mocha"
	updatedSettings.FlowSessionRetentionHours = config.MaxUserFlowSessionRetentionHours
	updatedSettings.FlowNodeRetentionHours = config.MaxUserFlowNodeRetentionHours + 1
	updatedSettings.FlowNodeAutoDismissHours = config.MaxUserFlowNodeAutoDismissHours
	updatedSettings.SessionAutoArchiveHours = 720
	if err := store.SaveUserSettings(ctx, updatedSettings, clk.Now().Unix()+42); err != nil {
		t.Fatalf("SaveUserSettings(update): %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT updated_at FROM app_settings WHERE key = ?;`, UserSettingsKey).Scan(&savedAt); err != nil {
		t.Fatalf("query updated_at after update: %v", err)
	}
	if savedAt != clk.Now().Unix()+42 {
		t.Fatalf("updated_at after update = %d, want %d", savedAt, clk.Now().Unix()+42)
	}
	gotUpdated, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings(updated) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	wantUpdated := updatedSettings
	wantUpdated.FlowNodeRetentionHours = 0
	assertDBUserSettingsEqual(t, gotUpdated, wantUpdated)

	// 4. Partial and legacy pre-v7 JSON rows preserve HideFlowSessions:true and learning defaults
	// (auto_adjudicate=true, auto_macro_synthesis=true, prune_idle_epochs=0) while keeping explicit legacy values.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE app_settings SET value_json = ? WHERE key = ?;`,
		`{"theme":"gruvbox-dark","code_wrap":true}`,
		UserSettingsKey,
	); err != nil {
		t.Fatalf("seed partial JSON: %v", err)
	}
	gotPartial, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings(partial) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	wantPartial := config.DefaultUserSettings()
	wantPartial.Theme = "gruvbox-dark"
	wantPartial.CodeWrap = true
	assertDBUserSettingsEqual(t, gotPartial, wantPartial)
	if !gotPartial.HideFlowSessions {
		t.Fatal("partial JSON LoadUserSettings: HideFlowSessions = false, want true default")
	}
	if !gotPartial.AutoAdjudicate || !gotPartial.AutoMacroSynthesis || gotPartial.PruneIdleEpochs != 0 {
		t.Fatalf("partial JSON LoadUserSettings learning defaults = (auto_adjudicate=%v, auto_macro_synthesis=%v, prune_idle_epochs=%d), want (true, true, 0)",
			gotPartial.AutoAdjudicate, gotPartial.AutoMacroSynthesis, gotPartial.PruneIdleEpochs)
	}

	// Realistic legacy pre-v7 JSON containing explicit pre-v7 settings (including false booleans)
	// while omitting auto_adjudicate, auto_macro_synthesis, and prune_idle_epochs.
	legacyV6JSON := `{"theme":"tokyo-night","ui_language":"ja","agent_language":"en","default_mode":"ask_plan","default_unattended":true,"send_key":"ctrl_enter","thinking_display":"always_expanded","font_scale":"comfortable","code_wrap":true,"hide_flow_sessions":false,"notify_browser":true,"notify_sound":false,"flow_session_retention_hours":48,"flow_node_retention_hours":120,"flow_node_auto_dismiss_hours":12,"session_auto_archive_hours":168,"feature_models":{}}`
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE app_settings SET value_json = ? WHERE key = ?;`,
		legacyV6JSON,
		UserSettingsKey,
	); err != nil {
		t.Fatalf("seed legacy v6 JSON: %v", err)
	}
	gotLegacy, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings(legacy v6) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	if !gotLegacy.AutoAdjudicate || !gotLegacy.AutoMacroSynthesis || gotLegacy.PruneIdleEpochs != 0 {
		t.Fatalf("legacy v6 JSON learning defaults = (auto_adjudicate=%v, auto_macro_synthesis=%v, prune_idle_epochs=%d), want (true, true, 0)",
			gotLegacy.AutoAdjudicate, gotLegacy.AutoMacroSynthesis, gotLegacy.PruneIdleEpochs)
	}
	if gotLegacy.HideFlowSessions || gotLegacy.FlowSessionRetentionHours != 48 || gotLegacy.Theme != "tokyo-night" {
		t.Fatalf("legacy v6 JSON explicit fields disturbed: %+v", gotLegacy)
	}

	// Explicit SaveUserSettings -> LoadUserSettings round-trip of v7 learning fields + PruneIdleEpochs bounds.
	learningCustom := config.DefaultUserSettings()
	learningCustom.AutoAdjudicate = false
	learningCustom.AutoMacroSynthesis = false
	learningCustom.PruneIdleEpochs = 60
	if err := store.SaveUserSettings(ctx, learningCustom, clk.Now().Unix()+50); err != nil {
		t.Fatalf("SaveUserSettings(learningCustom): %v", err)
	}
	gotLearning, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings(learningCustom) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	assertDBUserSettingsEqual(t, gotLearning, learningCustom)

	for _, badEpochs := range []int{-1, 5, 9, 1001} {
		outOfRange := learningCustom
		outOfRange.PruneIdleEpochs = badEpochs
		if err := store.SaveUserSettings(ctx, outOfRange, clk.Now().Unix()+51); err != nil {
			t.Fatalf("SaveUserSettings(prune_idle_epochs=%d): %v", badEpochs, err)
		}
		gotNorm, fNorm, lerr := store.LoadUserSettings(ctx)
		if lerr != nil || !fNorm || gotNorm.PruneIdleEpochs != 0 {
			t.Fatalf("LoadUserSettings(prune_idle_epochs=%d) = (found=%v, epochs=%d, err=%v), want (true, 0, nil)",
				badEpochs, fNorm, gotNorm.PruneIdleEpochs, lerr)
		}
	}

	// Malformed JSON in DB fails cleanly with a decode error.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE app_settings SET value_json = ? WHERE key = ?;`,
		`{invalid-json`,
		UserSettingsKey,
	); err != nil {
		t.Fatalf("seed malformed JSON: %v", err)
	}
	gotBad, foundBad, errBad := store.LoadUserSettings(ctx)
	if errBad == nil || foundBad {
		t.Fatalf("LoadUserSettings(malformed) = (found=%v, err=%v), want (false, non-nil err)", foundBad, errBad)
	}
	assertDBUserSettingsEqual(t, gotBad, config.DefaultUserSettings())

	// 5. DeleteUserSettings clears stored settings so next LoadUserSettings returns defaults with found=false.
	if err := store.SaveUserSettings(ctx, wantSaved, clk.Now().Unix()+100); err != nil {
		t.Fatalf("SaveUserSettings before delete: %v", err)
	}
	if err := store.DeleteUserSettings(ctx); err != nil {
		t.Fatalf("DeleteUserSettings: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings WHERE key = ?;`, UserSettingsKey).Scan(&rowCount); err != nil {
		t.Fatalf("count app_settings after delete: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("app_settings row count after delete = %d, want 0", rowCount)
	}
	gotAfterDelete, found, err := store.LoadUserSettings(ctx)
	if err != nil || found {
		t.Fatalf("LoadUserSettings(after delete) = (found=%v, err=%v), want (false, nil)", found, err)
	}
	assertDBUserSettingsEqual(t, gotAfterDelete, config.DefaultUserSettings())

	// Deleting again when already empty is a clean no-op.
	if err := store.DeleteUserSettings(ctx); err != nil {
		t.Fatalf("DeleteUserSettings(idempotent empty): %v", err)
	}
}

func TestMigrationV3ToV4AppSettingsIdempotent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v3.db")

	// 1. Seed a pre-existing v3 database (schema_migrations 1..3, NO app_settings table).
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v3 fixture: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("create schema_migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV1SQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v1/v2 base schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV3KnowledgeProposalsSQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v3 schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, 1700000000), (2, 1700000001), (3, 1700000002);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("record v1..v3 migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p-v3', 'PV3', 'app', 'Legacy V3 Proj', '/tmp/legacy-v3', 'blue', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy v3 project: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, effort, behavior_profile_id, attention_state, updated_at
		) VALUES ('s-v3', 'p-v3', '[]', 'Legacy V3 Session', 'web', '/tmp/wt-v3', 'eng', 'mod', 'high', 'prof', 'idle', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy v3 session: %v", errors.Join(err, cerr))
	}
	var preTableCount int
	if err := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'app_settings';`).Scan(&preTableCount); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("check pre-migration app_settings: %v", errors.Join(err, cerr))
	}
	if preTableCount != 0 {
		cerr := rawDB.Close()
		t.Fatalf("pre-migration app_settings count = %d, want 0 (close err=%v)", preTableCount, cerr)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// 2. Open with db.Open -> must apply migration v4, create app_settings, and enforce pragmas.
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700003000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v3 -> v4): %v", err)
	}

	var migV4Count, tblCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4;`).Scan(&migV4Count); err != nil {
		cerr := store.Close()
		t.Fatalf("query migration v4: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'app_settings';`).Scan(&tblCount); err != nil {
		cerr := store.Close()
		t.Fatalf("query app_settings table: %v", errors.Join(err, cerr))
	}
	if migV4Count != 1 || tblCount != 1 {
		cerr := store.Close()
		t.Fatalf("post-migration v4 counts: migV4=%d table=%d, want 1 and 1 (close err=%v)", migV4Count, tblCount, cerr)
	}

	var writerFK, readerFK, readerQO int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
		cerr := store.Close()
		t.Fatalf("writer foreign_keys on migrated DB: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
		cerr := store.Close()
		t.Fatalf("reader foreign_keys on migrated DB: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
		cerr := store.Close()
		t.Fatalf("reader query_only on migrated DB: %v", errors.Join(err, cerr))
	}
	if writerFK != 1 || readerFK != 1 || readerQO != 1 {
		cerr := store.Close()
		t.Fatalf("migrated pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d (close err=%v)", writerFK, readerFK, readerQO, cerr)
	}

	// Reader pool must reject writes to app_settings on the migrated DB.
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM app_settings;`); err == nil {
		cerr := store.Close()
		t.Fatalf("expected reader pool to reject writes on app_settings (close err=%v)", cerr)
	}

	// Persist custom settings on the upgraded DB.
	saved := config.DefaultUserSettings()
	saved.Theme = "catppuccin-mocha"
	saved.CodeWrap = true
	saved.HideFlowSessions = false
	saved.FeatureModels[config.FeatureSlotChat] = config.FeatureModelOverride{
		Engine: "eng",
		Model:  "model-v4",
		Effort: "medium",
	}
	if err := store.SaveUserSettings(ctx, saved, clk.Now().Unix()); err != nil {
		cerr := store.Close()
		t.Fatalf("SaveUserSettings on v4 DB: %v", errors.Join(err, cerr))
	}

	// 3. Remove version 4 marker while keeping app_settings table/data, then reopen to prove idempotency.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 4;`); err != nil {
		cerr := store.Close()
		t.Fatalf("delete v4 marker: %v", errors.Join(err, cerr))
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before idempotent reopen: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open idempotent v4 reopen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened store: %v", cerr)
		}
	})

	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4;`).Scan(&migV4Count); err != nil {
		t.Fatalf("recheck v4 marker: %v", err)
	}
	if migV4Count != 1 {
		t.Fatalf("v4 marker count after idempotent reopen = %d, want 1", migV4Count)
	}

	gotReopened, found, err := reopened.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings after idempotent reopen = (found=%v, err=%v), want (true, nil)", found, err)
	}
	assertDBUserSettingsEqual(t, gotReopened, saved)

	var sessTitle string
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 's-v3';`).Scan(&sessTitle); err != nil {
		t.Fatalf("query legacy v3 session after v4 reopen: %v", err)
	}
	if sessTitle != "Legacy V3 Session" {
		t.Fatalf("legacy v3 session title = %q, want %q", sessTitle, "Legacy V3 Session")
	}
}

const legacyV3KnowledgeProposalsSQL = `
CREATE TABLE IF NOT EXISTS knowledge_proposals (
    id               TEXT PRIMARY KEY,
    project_id       TEXT REFERENCES projects(id) ON DELETE SET NULL,
    session_id       TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    source_kind      TEXT NOT NULL CHECK(source_kind IN ('gate_recovery','review_finding','three_strike','manual_reflect')),
    source_dedup_key TEXT NOT NULL UNIQUE,
    dimension        TEXT NOT NULL CHECK(dimension IN ('INV','DOM')),
    target_kind      TEXT NOT NULL CHECK(target_kind IN ('gate','model_profile','rule','skill','fact')),
    target_path      TEXT NOT NULL,
    title            TEXT NOT NULL,
    cue              TEXT NOT NULL DEFAULT '',
    lesson           TEXT NOT NULL,
    evidence_json    TEXT NOT NULL DEFAULT '{}',
    confidence       TEXT NOT NULL DEFAULT 'medium' CHECK(confidence IN ('high','medium','low')),
    proposed_content TEXT NOT NULL,
    lint_status      TEXT NOT NULL DEFAULT 'pending' CHECK(lint_status IN ('pending','passed','failed')),
    lint_report      TEXT NOT NULL DEFAULT '',
    critic_verdict   TEXT NOT NULL DEFAULT 'pending' CHECK(critic_verdict IN ('pending','pass','fail','skipped')),
    critic_notes     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected','applied')),
    applied_ref      TEXT,
    created_at       INTEGER NOT NULL,
    resolved_at      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_knowledge_proposals_status ON knowledge_proposals(status, created_at DESC);
`

func TestMigrationV4ToV5KnowledgeProposalsSourcesAndIdempotency(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v4.db")

	// 1. Build a pre-existing v4 database with the legacy 4-value source_kind CHECK constraint.
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v4 fixture: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("create schema_migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV1SQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v1 base schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, legacyV3KnowledgeProposalsSQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply legacy v3 knowledge_proposals schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV4AppSettingsSQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v4 app_settings schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, 1700000000), (2, 1700000001), (3, 1700000002), (4, 1700000003);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("record v1..v4 migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p-v4', 'PV4', 'app', 'Legacy V4 Proj', '/tmp/legacy-v4', 'blue', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy v4 project: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(
			id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, effort, behavior_profile_id, attention_state, updated_at
		) VALUES ('s-v4', 'p-v4', '[]', 'Legacy V4 Session', 'web', '/tmp/wt-v4', 'eng', 'mod', 'high', 'prof', 'idle', 1700000000);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy v4 session: %v", errors.Join(err, cerr))
	}
	// Seed existing v4 rows: one with valid project_id/session_id and resolved metadata, one with NULL FKs.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO knowledge_proposals (
			id, project_id, session_id, source_kind, source_dedup_key,
			dimension, target_kind, target_path, title, cue, lesson,
			evidence_json, confidence, proposed_content,
			lint_status, lint_report, critic_verdict, critic_notes,
			status, applied_ref, created_at, resolved_at
		) VALUES
		(
			'kp-legacy-1', 'p-v4', 's-v4', 'gate_recovery', 'dedup:legacy:1',
			'INV', 'rule', '.ace/rules/legacy.md', 'Legacy Rule', 'legacy cue', 'Legacy lesson',
			'{"turn":1}', 'high', 'Never regress.',
			'passed', 'lint ok', 'pass', 'critic ok',
			'applied', 'commit:abc123', 1700000100, 1700000200
		),
		(
			'kp-legacy-2', NULL, NULL, 'manual_reflect', 'dedup:legacy:2',
			'DOM', 'fact', '.ace/facts.md', 'Legacy Fact', '', 'Global domain fact',
			'{}', 'medium', 'Fact body.',
			'pending', '', 'pending', '',
			'pending', NULL, 1700000150, NULL
		);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed legacy knowledge_proposals: %v", errors.Join(err, cerr))
	}
	// Prove legacy v4 CHECK constraint rejects the new source_kind before migration.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at)
		VALUES ('pre-check-fail','tool_failure','dedup:pre:fail','INV','rule','a','t','l','c',1);`); err == nil {
		cerr := rawDB.Close()
		t.Fatalf("expected legacy v4 CHECK constraint to reject tool_failure before migration (close err=%v)", cerr)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// Seed a legacy row with orphaned project_id/session_id (with foreign_keys=0) to prove v5 CASE guard sanitizes dangling refs.
	orphanDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=foreign_keys(0)"))
	if err != nil {
		t.Fatalf("sql.Open orphan seed conn: %v", err)
	}
	if _, err := orphanDB.ExecContext(ctx, `
		INSERT INTO knowledge_proposals (
			id, project_id, session_id, source_kind, source_dedup_key,
			dimension, target_kind, target_path, title, cue, lesson,
			evidence_json, confidence, proposed_content,
			lint_status, lint_report, critic_verdict, critic_notes,
			status, applied_ref, created_at, resolved_at
		) VALUES (
			'kp-legacy-orphan', 'deleted-proj', 'deleted-sess', 'three_strike', 'dedup:legacy:orphan',
			'INV', 'gate', '.ace/gates.toml', 'Orphaned Legacy Row', 'cue', 'Lesson preserved',
			'{"legacy":true}', 'low', 'Gate rule',
			'pending', '', 'skipped', 'n/a',
			'pending', NULL, 1700000175, NULL
		);`); err != nil {
		cerr := orphanDB.Close()
		t.Fatalf("seed orphaned legacy proposal: %v", errors.Join(err, cerr))
	}
	if err := orphanDB.Close(); err != nil {
		t.Fatalf("close orphanDB: %v", err)
	}

	// 2. Open with db.Open -> must apply migration v5 atomically, preserving rows, index, and pragmas.
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700004000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v4 -> v5): %v", err)
	}

	var migV5Count, idxCount, tmpTableCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 5;`).Scan(&migV5Count); err != nil {
		cerr := store.Close()
		t.Fatalf("query migration v5: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_knowledge_proposals_status';`).Scan(&idxCount); err != nil {
		cerr := store.Close()
		t.Fatalf("query status index: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'knowledge_proposals_v5_new';`).Scan(&tmpTableCount); err != nil {
		cerr := store.Close()
		t.Fatalf("query staging table: %v", errors.Join(err, cerr))
	}
	if migV5Count != 1 || idxCount != 1 || tmpTableCount != 0 {
		cerr := store.Close()
		t.Fatalf("post-v5 schema state: migV5=%d idx=%d staging=%d, want 1, 1, 0 (close err=%v)", migV5Count, idxCount, tmpTableCount, cerr)
	}

	var writerFK, readerFK, readerQO int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
		cerr := store.Close()
		t.Fatalf("writer foreign_keys: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
		cerr := store.Close()
		t.Fatalf("reader foreign_keys: %v", errors.Join(err, cerr))
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
		cerr := store.Close()
		t.Fatalf("reader query_only: %v", errors.Join(err, cerr))
	}
	if writerFK != 1 || readerFK != 1 || readerQO != 1 {
		cerr := store.Close()
		t.Fatalf("pragmas after v5: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1 (close err=%v)", writerFK, readerFK, readerQO, cerr)
	}
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM knowledge_proposals;`); err == nil {
		cerr := store.Close()
		t.Fatalf("expected reader query_only=1 to reject writes on knowledge_proposals (close err=%v)", cerr)
	}

	// Verify all 3 pre-existing rows survived with exact fields.
	got1, err := store.GetKnowledgeProposal(ctx, "kp-legacy-1")
	if err != nil {
		cerr := store.Close()
		t.Fatalf("GetKnowledgeProposal kp-legacy-1: %v", errors.Join(err, cerr))
	}
	if got1.ProjectID == nil || *got1.ProjectID != "p-v4" ||
		got1.SessionID == nil || *got1.SessionID != "s-v4" ||
		got1.SourceKind != "gate_recovery" ||
		got1.AppliedRef == nil || *got1.AppliedRef != "commit:abc123" ||
		got1.ResolvedAt == nil || *got1.ResolvedAt != 1700000200 ||
		got1.Status != "applied" || got1.LintStatus != "passed" || got1.CriticVerdict != "pass" {
		cerr := store.Close()
		t.Fatalf("kp-legacy-1 fields mismatch after v5 migration: %+v (close err=%v)", got1, cerr)
	}
	got2, err := store.GetKnowledgeProposal(ctx, "kp-legacy-2")
	if err != nil {
		cerr := store.Close()
		t.Fatalf("GetKnowledgeProposal kp-legacy-2: %v", errors.Join(err, cerr))
	}
	if got2.ProjectID != nil || got2.SessionID != nil || got2.SourceKind != "manual_reflect" || got2.Dimension != "DOM" {
		cerr := store.Close()
		t.Fatalf("kp-legacy-2 fields mismatch after v5 migration: %+v (close err=%v)", got2, cerr)
	}
	gotOrphan, err := store.GetKnowledgeProposal(ctx, "kp-legacy-orphan")
	if err != nil {
		cerr := store.Close()
		t.Fatalf("GetKnowledgeProposal kp-legacy-orphan: %v", errors.Join(err, cerr))
	}
	if gotOrphan.ProjectID != nil || gotOrphan.SessionID != nil || gotOrphan.SourceKind != "three_strike" || gotOrphan.Lesson != "Lesson preserved" {
		cerr := store.Close()
		t.Fatalf("kp-legacy-orphan fields mismatch after v5 migration: %+v (close err=%v)", gotOrphan, cerr)
	}

	// 3. Insert and query all 6 new source_kind values cleanly.
	newSourceKinds := []string{
		"tool_failure",
		"human_unlock",
		"visual_failure",
		"handoff_error",
		"flow_repair",
		"post_apply_rollback",
	}
	newIDs := make(map[string]string, len(newSourceKinds))
	for i, sk := range newSourceKinds {
		p := validTestProposal("dedup:v5:" + sk)
		p.ProjectID = strPtr("p-v4")
		p.SessionID = strPtr("s-v4")
		p.SourceKind = sk
		p.Title = "Signal " + sk
		p.CreatedAt = clk.Now().Unix() + int64(i)
		ins, id, ierr := store.InsertKnowledgeProposal(ctx, p)
		if ierr != nil || !ins || id == "" {
			cerr := store.Close()
			t.Fatalf("InsertKnowledgeProposal(%s) = (ins=%v, id=%q, err=%v)", sk, ins, id, errors.Join(ierr, cerr))
		}
		fetched, gerr := store.GetKnowledgeProposal(ctx, id)
		if gerr != nil {
			cerr := store.Close()
			t.Fatalf("GetKnowledgeProposal(%s): %v", sk, errors.Join(gerr, cerr))
		}
		if fetched.SourceKind != sk || fetched.Title != "Signal "+sk {
			cerr := store.Close()
			t.Fatalf("fetched %s mismatch: %+v (close err=%v)", sk, fetched, cerr)
		}
		newIDs[sk] = id
	}

	// 4. Reject invalid source_kind via both Go validation and SQLite CHECK with 0 extra rows committed.
	var countBeforeInvalid int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&countBeforeInvalid); err != nil {
		cerr := store.Close()
		t.Fatalf("count before invalid: %v", errors.Join(err, cerr))
	}
	if countBeforeInvalid != 9 {
		cerr := store.Close()
		t.Fatalf("row count before invalid = %d, want 9 (close err=%v)", countBeforeInvalid, cerr)
	}
	badP := validTestProposal("dedup:v5:invalid")
	badP.SourceKind = "not_a_valid_signal"
	if ins, id, err := store.InsertKnowledgeProposal(ctx, badP); !errors.Is(err, ErrInvalidProposal) || ins || id != "" {
		cerr := store.Close()
		t.Fatalf("Go validation invalid source_kind = (ins=%v, id=%q, err=%v), want ErrInvalidProposal (close err=%v)", ins, id, err, cerr)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at)
		VALUES ('ck-v5-bad','not_a_valid_signal','dedup:v5:sqlbad','INV','rule','a','t','l','c',1);`); err == nil {
		cerr := store.Close()
		t.Fatalf("expected SQLite CHECK constraint to reject invalid source_kind after v5 (close err=%v)", cerr)
	}
	var countAfterInvalid int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&countAfterInvalid); err != nil {
		cerr := store.Close()
		t.Fatalf("count after invalid: %v", errors.Join(err, cerr))
	}
	if countAfterInvalid != countBeforeInvalid {
		cerr := store.Close()
		t.Fatalf("row count mutated after rejected inserts: got %d want %d (close err=%v)", countAfterInvalid, countBeforeInvalid, cerr)
	}

	// 5. Remove version 5 marker and reopen to prove migration v5 is idempotent and preserves all rows.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 5;`); err != nil {
		cerr := store.Close()
		t.Fatalf("delete v5 marker: %v", errors.Join(err, cerr))
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before idempotent v5 reopen: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open idempotent v5 reopen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened v5 store: %v", cerr)
		}
	})

	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 5;`).Scan(&migV5Count); err != nil {
		t.Fatalf("recheck v5 marker: %v", err)
	}
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_knowledge_proposals_status';`).Scan(&idxCount); err != nil {
		t.Fatalf("recheck status index: %v", err)
	}
	if migV5Count != 1 || idxCount != 1 {
		t.Fatalf("after idempotent v5 reopen: migV5=%d idx=%d, want 1, 1", migV5Count, idxCount)
	}
	var countAfterReopen int
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&countAfterReopen); err != nil {
		t.Fatalf("count after reopen: %v", err)
	}
	if countAfterReopen != 9 {
		t.Fatalf("row count after idempotent v5 reopen = %d, want 9", countAfterReopen)
	}
	for _, sk := range newSourceKinds {
		got, err := reopened.GetKnowledgeProposal(ctx, newIDs[sk])
		if err != nil {
			t.Fatalf("GetKnowledgeProposal(%s) after reopen: %v", sk, err)
		}
		if got.SourceKind != sk {
			t.Fatalf("reopened %s source_kind = %q, want %q", sk, got.SourceKind, sk)
		}
	}

	// Verify FK ON DELETE SET NULL still holds on the rebuilt v5 table.
	if err := reopened.DeleteSession(ctx, "s-v4"); err != nil {
		t.Fatalf("DeleteSession s-v4: %v", err)
	}
	afterSessDel, err := reopened.GetKnowledgeProposal(ctx, "kp-legacy-1")
	if err != nil {
		t.Fatalf("GetKnowledgeProposal kp-legacy-1 after DeleteSession: %v", err)
	}
	if afterSessDel.SessionID != nil || afterSessDel.ProjectID == nil || *afterSessDel.ProjectID != "p-v4" {
		t.Fatalf("kp-legacy-1 after DeleteSession: project_id=%v session_id=%v, want p-v4, nil", afterSessDel.ProjectID, afterSessDel.SessionID)
	}
}

func TestMigrationV3ToV5KnowledgeProposalsSources(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v3-to-v5.db")

	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v3 fixture: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("create schema_migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, schemaV1SQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply v1 schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, legacyV3KnowledgeProposalsSQL); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("apply legacy v3 schema: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, 1700000000), (2, 1700000001), (3, 1700000002);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("record v1..v3 migrations: %v", errors.Join(err, cerr))
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, created_at)
		VALUES ('kp-v3-keep','review_finding','dedup:v3:keep','INV','rule','.ace/rules/v3.md','V3 Rule','V3 lesson','V3 content',1700000050);`); err != nil {
		cerr := rawDB.Close()
		t.Fatalf("seed v3 proposal: %v", errors.Join(err, cerr))
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700005000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v3 -> v5): %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close v3->v5 store: %v", cerr)
		}
	})

	var mig45 int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version IN (4, 5);`).Scan(&mig45); err != nil {
		t.Fatalf("query v4/v5 markers: %v", err)
	}
	if mig45 != 2 {
		t.Fatalf("v4/v5 migration count = %d, want 2", mig45)
	}
	kept, err := store.GetKnowledgeProposal(ctx, "kp-v3-keep")
	if err != nil {
		t.Fatalf("GetKnowledgeProposal kp-v3-keep: %v", err)
	}
	if kept.SourceKind != "review_finding" || kept.Title != "V3 Rule" {
		t.Fatalf("v3 proposal mismatch after v5 upgrade: %+v", kept)
	}
	p := validTestProposal("dedup:v3to5:rollback")
	p.SourceKind = "post_apply_rollback"
	ins, id, err := store.InsertKnowledgeProposal(ctx, p)
	if err != nil || !ins || id == "" {
		t.Fatalf("insert post_apply_rollback on v3->v5 DB: ins=%v id=%q err=%v", ins, id, err)
	}
}

func TestReadAttachmentBlobRoundTripAndNilStore(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	// 1. Small uncompressed blob round-trip.
	smallData := []byte("hello multi-signal attachment payload")
	smallRec, err := store.PutAndRecordBlob(ctx, smallData, "text/plain")
	if err != nil {
		t.Fatalf("PutAndRecordBlob small: %v", err)
	}
	gotMIME, gotData, err := store.ReadAttachmentBlob(ctx, smallRec.SHA256)
	if err != nil {
		t.Fatalf("ReadAttachmentBlob small: %v", err)
	}
	if gotMIME != "text/plain" || !bytes.Equal(gotData, smallData) {
		t.Fatalf("small ReadAttachmentBlob = (%q, %q), want (%q, %q)", gotMIME, gotData, "text/plain", smallData)
	}

	// Prefixed digests normalize cleanly.
	gotMIMEPref, gotDataPref, err := store.ReadAttachmentBlob(ctx, "cas:sha256:"+smallRec.SHA256)
	if err != nil {
		t.Fatalf("ReadAttachmentBlob prefixed: %v", err)
	}
	if gotMIMEPref != "text/plain" || !bytes.Equal(gotDataPref, smallData) {
		t.Fatalf("prefixed ReadAttachmentBlob mismatch: mime=%q len=%d", gotMIMEPref, len(gotDataPref))
	}

	// 2. Large (>16 KiB) zstd-compressed blob round-trip.
	largeData := bytes.Repeat([]byte(`{"signal":"visual_failure","detail":"overflow"}`), 512)
	largeRec, err := store.PutAndRecordBlob(ctx, largeData, "application/json")
	if err != nil {
		t.Fatalf("PutAndRecordBlob large: %v", err)
	}
	if largeRec.Compression != blobs.CompressionZstd {
		t.Fatalf("largeRec.Compression = %q, want %q", largeRec.Compression, blobs.CompressionZstd)
	}
	gotLargeMIME, gotLargeData, err := store.ReadAttachmentBlob(ctx, largeRec.SHA256)
	if err != nil {
		t.Fatalf("ReadAttachmentBlob large: %v", err)
	}
	if gotLargeMIME != "application/json" || !bytes.Equal(gotLargeData, largeData) {
		t.Fatalf("large ReadAttachmentBlob mismatch: mime=%q len=%d want len=%d", gotLargeMIME, len(gotLargeData), len(largeData))
	}

	// 3. Invalid digest and missing attachment errors.
	if _, _, err := store.ReadAttachmentBlob(ctx, "not-a-sha256"); !errors.Is(err, blobs.ErrInvalidSHA256) {
		t.Fatalf("invalid sha256 err = %v, want ErrInvalidSHA256", err)
	}
	missingSHA := strings.Repeat("a", 64)
	if _, _, err := store.ReadAttachmentBlob(ctx, missingSHA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing attachment err = %v, want sql.ErrNoRows", err)
	}

	// 4. Store opened with nil blobStore returns ErrNilBlobStore.
	nilStore, err := Open(ctx, filepath.Join(t.TempDir(), "nil-blobs.db"), nil)
	if err != nil {
		t.Fatalf("Open nil blobStore: %v", err)
	}
	t.Cleanup(func() {
		if cerr := nilStore.Close(); cerr != nil {
			t.Errorf("close nilStore: %v", cerr)
		}
	})
	if _, _, err := nilStore.ReadAttachmentBlob(ctx, smallRec.SHA256); !errors.Is(err, ErrNilBlobStore) {
		t.Fatalf("nil blobStore ReadAttachmentBlob err = %v, want ErrNilBlobStore", err)
	}
}

type tableColumnInfo struct {
	name       string
	colType    string
	notNull    int
	defaultVal sql.NullString
}

func queryTableColumnInfo(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table, column string) (tableColumnInfo, bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return tableColumnInfo{}, false, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	var (
		found bool
		info  tableColumnInfo
	)
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); serr != nil {
			cerr := rows.Close()
			return tableColumnInfo{}, false, errors.Join(fmt.Errorf("scan pragma table_info(%s): %w", table, serr), cerr)
		}
		if name == column {
			found = true
			info = tableColumnInfo{
				name:       name,
				colType:    colType,
				notNull:    notNull,
				defaultVal: defaultVal,
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return tableColumnInfo{}, false, errors.Join(fmt.Errorf("rows pragma table_info(%s): %w", table, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return tableColumnInfo{}, false, fmt.Errorf("close pragma table_info(%s): %w", table, cerr)
	}
	return info, found, nil
}

func assertBoolSetEqual(t *testing.T, label string, got, want map[string]bool) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil map, want non-nil map %v", label, want)
	}
	if len(got) != len(want) {
		t.Fatalf("%s: len = %d (%v), want %d (%v)", label, len(got), got, len(want), want)
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok || gv != wv {
			t.Fatalf("%s: key %q = (%v, present=%v), want (%v, true); full got=%v", label, k, gv, ok, wv, got)
		}
	}
}

func isolateTestXDGEnv(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	return tmp
}

func TestMigrationV6ProjectsDefaultLinksAndTombstones(t *testing.T) {
	t.Run("fresh_open_v6", func(t *testing.T) {
		store, _, clk := openTestStore(t)
		ctx := context.Background()

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			t.Fatalf("writer foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			t.Fatalf("reader foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			t.Fatalf("reader query_only: %v", err)
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			t.Fatalf("pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			t.Fatalf("query schema_migrations: %v", err)
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			t.Fatalf("schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var v6AppliedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 6;`).Scan(&v6AppliedAt); err != nil {
			t.Fatalf("query v6 applied_at: %v", err)
		}
		if v6AppliedAt != clk.Now().Unix() {
			t.Fatalf("v6 applied_at = %d, want %d", v6AppliedAt, clk.Now().Unix())
		}

		colInfo, found, err := queryTableColumnInfo(ctx, store.Reader(), "projects", "default_linked_project_ids")
		if err != nil {
			t.Fatalf("queryTableColumnInfo(projects.default_linked_project_ids): %v", err)
		}
		if !found || colInfo.colType != "TEXT" || colInfo.notNull != 1 || !colInfo.defaultVal.Valid || colInfo.defaultVal.String != "'[]'" {
			t.Fatalf("projects.default_linked_project_ids column = (found=%v, %+v), want TEXT NOT NULL DEFAULT '[]'", found, colInfo)
		}

		// Inserting a project without specifying default_linked_project_ids must default to '[]'.
		seedProject(t, store, "p-fresh", "PFR")
		var gotDefault string
		if err := store.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-fresh';`).Scan(&gotDefault); err != nil {
			t.Fatalf("query p-fresh default_linked_project_ids: %v", err)
		}
		if gotDefault != "[]" {
			t.Fatalf("p-fresh default_linked_project_ids = %q, want %q", gotDefault, "[]")
		}

		// Explicit non-empty JSON array round-trips cleanly.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, default_linked_project_ids, accent_token, created_at)
			VALUES ('p-linked', 'PLK', 'app', 'Linked Project', '/tmp/linked', '["p-fresh"]', 'green', 1700000001);`); err != nil {
			t.Fatalf("insert p-linked: %v", err)
		}
		var gotLinked string
		if err := store.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-linked';`).Scan(&gotLinked); err != nil {
			t.Fatalf("query p-linked default_linked_project_ids: %v", err)
		}
		if gotLinked != `["p-fresh"]` {
			t.Fatalf("p-linked default_linked_project_ids = %q, want %q", gotLinked, `["p-fresh"]`)
		}

		// Reader pool must reject writes to default_linked_project_ids and leave the row unchanged.
		if _, err := store.Reader().ExecContext(ctx, `UPDATE projects SET default_linked_project_ids = '["tamper"]' WHERE id = 'p-fresh';`); err == nil {
			t.Fatal("expected reader pool to reject UPDATE on projects.default_linked_project_ids")
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-fresh';`).Scan(&gotDefault); err != nil {
			t.Fatalf("recheck p-fresh default_linked_project_ids: %v", err)
		}
		if gotDefault != "[]" {
			t.Fatalf("p-fresh default_linked_project_ids mutated after rejected reader write: got %q, want %q", gotDefault, "[]")
		}
	})

	t.Run("upgrade_v5_to_v6_idempotent", func(t *testing.T) {
		ctx := context.Background()
		tmp := isolateTestXDGEnv(t)
		dbPath := filepath.Join(tmp, "legacy-v5.db")

		// 1. Seed a pre-existing v5 SQLite database where projects lacks default_linked_project_ids.
		rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
		if err != nil {
			t.Fatalf("sql.Open v5 fixture: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("create schema_migrations: %v", errors.Join(err, cerr))
		}
		if _, err := rawDB.ExecContext(ctx, schemaV1SQL); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("apply v1 base schema: %v", errors.Join(err, cerr))
		}
		if _, err := rawDB.ExecContext(ctx, schemaV3KnowledgeProposalsSQL); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("apply v3/v5 knowledge_proposals schema: %v", errors.Join(err, cerr))
		}
		if _, err := rawDB.ExecContext(ctx, schemaV4AppSettingsSQL); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("apply v4 app_settings schema: %v", errors.Join(err, cerr))
		}
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO schema_migrations(version, applied_at)
			VALUES (1, 1700000000), (2, 1700000001), (3, 1700000002), (4, 1700000003), (5, 1700000004);`); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("record v1..v5 migrations: %v", errors.Join(err, cerr))
		}
		if _, foundPre, qerr := queryTableColumnInfo(ctx, rawDB, "projects", "default_linked_project_ids"); qerr != nil || foundPre {
			cerr := rawDB.Close()
			t.Fatalf("pre-migration default_linked_project_ids = (found=%v, err=%v), want (false, nil)", foundPre, errors.Join(qerr, cerr))
		}
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, created_at)
			VALUES
				('p-v5-alpha', 'PVA', 'app', 'Legacy Alpha', '/tmp/legacy-alpha', '["go","sqlite"]', 'blue', 1, 1700000010),
				('p-v5-beta', 'PVB', 'lib', 'Legacy Beta', '/tmp/legacy-beta', '[]', 'green', NULL, 1700000020);`); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("seed v5 projects: %v", errors.Join(err, cerr))
		}
		var unusedCol string
		if err := rawDB.QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-v5-alpha';`).Scan(&unusedCol); err == nil {
			cerr := rawDB.Close()
			t.Fatalf("expected v5 projects table to lack default_linked_project_ids before migration (close err=%v)", cerr)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}

		// 2. Open with db.Open -> must apply migration v6 and preserve existing projects with default '[]'.
		blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		clk1 := config.NewFakeClock(time.Unix(1700006000, 0))
		store, err := Open(ctx, dbPath, blobStore, WithClock(clk1))
		if err != nil {
			t.Fatalf("db.Open (v5 -> v6): %v", err)
		}

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("writer foreign_keys after v6: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("reader foreign_keys after v6: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			cerr := store.Close()
			t.Fatalf("reader query_only after v6: %v", errors.Join(err, cerr))
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			cerr := store.Close()
			t.Fatalf("pragmas after v6: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1 (close err=%v)", writerFK, readerFK, readerQO, cerr)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			cerr := store.Close()
			t.Fatalf("query schema_migrations after v6: %v", errors.Join(err, cerr))
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			cerr := store.Close()
			t.Fatalf("post-v6 schema_migrations = (max=%d, count=%d), want (%d, %d) (close err=%v)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion, cerr)
		}
		colInfo, foundPost, err := queryTableColumnInfo(ctx, store.Reader(), "projects", "default_linked_project_ids")
		if err != nil {
			cerr := store.Close()
			t.Fatalf("queryTableColumnInfo post-v6: %v", errors.Join(err, cerr))
		}
		if !foundPost || colInfo.colType != "TEXT" || colInfo.notNull != 1 || !colInfo.defaultVal.Valid || colInfo.defaultVal.String != "'[]'" {
			cerr := store.Close()
			t.Fatalf("post-v6 column = (found=%v, %+v), want TEXT NOT NULL DEFAULT '[]' (close err=%v)", foundPost, colInfo, cerr)
		}

		var (
			mono, glyph, displayName, rootPath, capTags, accent, defaultLinks string
			pinnedRank                                                        sql.NullInt64
			createdAt                                                         int64
		)
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, created_at, default_linked_project_ids
			FROM projects WHERE id = 'p-v5-alpha';`).Scan(&mono, &glyph, &displayName, &rootPath, &capTags, &accent, &pinnedRank, &createdAt, &defaultLinks); err != nil {
			cerr := store.Close()
			t.Fatalf("query p-v5-alpha after v6: %v", errors.Join(err, cerr))
		}
		if mono != "PVA" || glyph != "app" || displayName != "Legacy Alpha" || rootPath != "/tmp/legacy-alpha" ||
			capTags != `["go","sqlite"]` || accent != "blue" || !pinnedRank.Valid || pinnedRank.Int64 != 1 ||
			createdAt != 1700000010 || defaultLinks != "[]" {
			cerr := store.Close()
			t.Fatalf("p-v5-alpha mismatch after v6: mono=%q glyph=%q name=%q root=%q tags=%q accent=%q pinned=%+v created=%d links=%q (close err=%v)",
				mono, glyph, displayName, rootPath, capTags, accent, pinnedRank, createdAt, defaultLinks, cerr)
		}
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, created_at, default_linked_project_ids
			FROM projects WHERE id = 'p-v5-beta';`).Scan(&mono, &glyph, &displayName, &rootPath, &capTags, &accent, &pinnedRank, &createdAt, &defaultLinks); err != nil {
			cerr := store.Close()
			t.Fatalf("query p-v5-beta after v6: %v", errors.Join(err, cerr))
		}
		if mono != "PVB" || glyph != "lib" || displayName != "Legacy Beta" || rootPath != "/tmp/legacy-beta" ||
			capTags != "[]" || accent != "green" || pinnedRank.Valid || createdAt != 1700000020 || defaultLinks != "[]" {
			cerr := store.Close()
			t.Fatalf("p-v5-beta mismatch after v6: mono=%q glyph=%q name=%q root=%q tags=%q accent=%q pinned=%+v created=%d links=%q (close err=%v)",
				mono, glyph, displayName, rootPath, capTags, accent, pinnedRank, createdAt, defaultLinks, cerr)
		}

		// Set custom default_linked_project_ids on p-v5-alpha so we prove idempotent re-application preserves custom values.
		if _, err := store.Writer().ExecContext(ctx, `
			UPDATE projects SET default_linked_project_ids = '["p-v5-beta"]' WHERE id = 'p-v5-alpha';`); err != nil {
			cerr := store.Close()
			t.Fatalf("update p-v5-alpha default_linked_project_ids: %v", errors.Join(err, cerr))
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close store after v5->v6 upgrade: %v", err)
		}

		// 3. Normal reopen (v6 marker already recorded) must be a clean no-op.
		reopenedNormal, err := Open(ctx, dbPath, blobStore, WithClock(clk1))
		if err != nil {
			t.Fatalf("db.Open normal v6 reopen: %v", err)
		}
		var alphaLinks, betaLinks string
		if err := reopenedNormal.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-v5-alpha';`).Scan(&alphaLinks); err != nil {
			cerr := reopenedNormal.Close()
			t.Fatalf("query p-v5-alpha on normal reopen: %v", errors.Join(err, cerr))
		}
		if err := reopenedNormal.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-v5-beta';`).Scan(&betaLinks); err != nil {
			cerr := reopenedNormal.Close()
			t.Fatalf("query p-v5-beta on normal reopen: %v", errors.Join(err, cerr))
		}
		if alphaLinks != `["p-v5-beta"]` || betaLinks != "[]" {
			cerr := reopenedNormal.Close()
			t.Fatalf("normal reopen links = (alpha=%q, beta=%q), want ('[\"p-v5-beta\"]', '[]') (close err=%v)", alphaLinks, betaLinks, cerr)
		}

		// 4. Delete version 6 marker (keeping the column) and reopen to prove applyMigrationV6ProjectsDefaultLinks is idempotent.
		if _, err := reopenedNormal.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 6;`); err != nil {
			cerr := reopenedNormal.Close()
			t.Fatalf("delete v6 marker: %v", errors.Join(err, cerr))
		}
		if err := reopenedNormal.Close(); err != nil {
			t.Fatalf("close reopenedNormal before idempotent v6 reopen: %v", err)
		}

		clk2 := config.NewFakeClock(time.Unix(1700006500, 0))
		reopenedIdem, err := Open(ctx, dbPath, blobStore, WithClock(clk2))
		if err != nil {
			t.Fatalf("db.Open idempotent v6 reopen: %v", err)
		}
		t.Cleanup(func() {
			if cerr := reopenedIdem.Close(); cerr != nil {
				t.Errorf("close reopenedIdem: %v", cerr)
			}
		})

		var v6Count int
		var v6AppliedAt int64
		if err := reopenedIdem.Reader().QueryRowContext(ctx, `SELECT COUNT(*), MAX(applied_at) FROM schema_migrations WHERE version = 6;`).Scan(&v6Count, &v6AppliedAt); err != nil {
			t.Fatalf("recheck v6 marker: %v", err)
		}
		if v6Count != 1 || v6AppliedAt != clk2.Now().Unix() {
			t.Fatalf("after idempotent v6 reopen: count=%d applied_at=%d, want 1 and %d", v6Count, v6AppliedAt, clk2.Now().Unix())
		}
		if err := reopenedIdem.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-v5-alpha';`).Scan(&alphaLinks); err != nil {
			t.Fatalf("recheck p-v5-alpha after idempotent reopen: %v", err)
		}
		if err := reopenedIdem.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = 'p-v5-beta';`).Scan(&betaLinks); err != nil {
			t.Fatalf("recheck p-v5-beta after idempotent reopen: %v", err)
		}
		if alphaLinks != `["p-v5-beta"]` || betaLinks != "[]" {
			t.Fatalf("after idempotent v6 reopen: links = (alpha=%q, beta=%q), want ('[\"p-v5-beta\"]', '[]')", alphaLinks, betaLinks)
		}
	})

	t.Run("deleted_project_tombstones", func(t *testing.T) {
		ctx := context.Background()
		tmp := isolateTestXDGEnv(t)

		blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		dbPath := filepath.Join(tmp, "db", "core.db")
		clk := config.NewFakeClock(time.Unix(1700007000, 0))
		store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}

		// 1. Unset key returns an empty non-nil map and creates no row.
		var rowCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rowCount); err != nil {
			cerr := store.Close()
			t.Fatalf("count unset tombstones: %v", errors.Join(err, cerr))
		}
		if rowCount != 0 {
			cerr := store.Close()
			t.Fatalf("unset app_settings row count = %d, want 0 (close err=%v)", rowCount, cerr)
		}
		unsetIDs, err := store.LoadDeletedProjectIDs(ctx)
		if err != nil {
			cerr := store.Close()
			t.Fatalf("LoadDeletedProjectIDs(unset): %v", errors.Join(err, cerr))
		}
		assertBoolSetEqual(t, "unset deleted project IDs", unsetIDs, map[string]bool{})

		// 2. Save unsorted IDs (with false, blank, whitespace, and duplicate-after-trim entries) using clock fallback (nowUnix=0).
		if err := store.SaveDeletedProjectIDs(ctx, map[string]bool{
			"proj-zeta":    true,
			"proj-alpha":   true,
			"proj-mid":     true,
			"  proj-beta ": true,
			"proj-alpha ":  true,
			"proj-ignored": false,
			"":             true,
			"   ":          true,
		}, 0); err != nil {
			cerr := store.Close()
			t.Fatalf("SaveDeletedProjectIDs initial: %v", errors.Join(err, cerr))
		}

		var rawJSON string
		var updatedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT value_json, updated_at FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rawJSON, &updatedAt); err != nil {
			cerr := store.Close()
			t.Fatalf("query raw tombstones row: %v", errors.Join(err, cerr))
		}
		const wantInitialJSON = `["proj-alpha","proj-beta","proj-mid","proj-zeta"]`
		if rawJSON != wantInitialJSON || updatedAt != clk.Now().Unix() {
			cerr := store.Close()
			t.Fatalf("persisted tombstones = (%q, updated_at=%d), want (%q, %d) (close err=%v)",
				rawJSON, updatedAt, wantInitialJSON, clk.Now().Unix(), cerr)
		}

		loaded, err := store.LoadDeletedProjectIDs(ctx)
		if err != nil {
			cerr := store.Close()
			t.Fatalf("LoadDeletedProjectIDs initial: %v", errors.Join(err, cerr))
		}
		assertBoolSetEqual(t, "initial round-trip", loaded, map[string]bool{
			"proj-alpha": true,
			"proj-beta":  true,
			"proj-mid":   true,
			"proj-zeta":  true,
		})

		// 3. Remove specific IDs (via delete and false value) and verify persistence across close/reopen.
		delete(loaded, "proj-beta")
		loaded["proj-mid"] = false
		explicitTS := clk.Now().Unix() + 42
		if err := store.SaveDeletedProjectIDs(ctx, loaded, explicitTS); err != nil {
			cerr := store.Close()
			t.Fatalf("SaveDeletedProjectIDs remove subset: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT value_json, updated_at FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rawJSON, &updatedAt); err != nil {
			cerr := store.Close()
			t.Fatalf("query updated tombstones row: %v", errors.Join(err, cerr))
		}
		if rawJSON != `["proj-alpha","proj-zeta"]` || updatedAt != explicitTS {
			cerr := store.Close()
			t.Fatalf("after removal row = (%q, updated_at=%d), want ('[\"proj-alpha\",\"proj-zeta\"]', %d) (close err=%v)",
				rawJSON, updatedAt, explicitTS, cerr)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close store before tombstone reopen: %v", err)
		}

		reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
		if err != nil {
			t.Fatalf("db.Open tombstone reopen: %v", err)
		}
		t.Cleanup(func() {
			if cerr := reopened.Close(); cerr != nil {
				t.Errorf("close reopened tombstone store: %v", cerr)
			}
		})

		afterReopen, err := reopened.LoadDeletedProjectIDs(ctx)
		if err != nil {
			t.Fatalf("LoadDeletedProjectIDs after reopen: %v", err)
		}
		assertBoolSetEqual(t, "after removal and reopen", afterReopen, map[string]bool{
			"proj-alpha": true,
			"proj-zeta":  true,
		})

		// 4. Clearing all IDs (both empty map and nil map) persists '[]' cleanly.
		clearTS := clk.Now().Unix() + 84
		if err := reopened.SaveDeletedProjectIDs(ctx, map[string]bool{}, clearTS); err != nil {
			t.Fatalf("SaveDeletedProjectIDs(empty): %v", err)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT value_json, updated_at FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rawJSON, &updatedAt); err != nil {
			t.Fatalf("query cleared tombstones row: %v", err)
		}
		if rawJSON != "[]" || updatedAt != clearTS {
			t.Fatalf("cleared row = (%q, updated_at=%d), want ('[]', %d)", rawJSON, updatedAt, clearTS)
		}
		afterClear, err := reopened.LoadDeletedProjectIDs(ctx)
		if err != nil {
			t.Fatalf("LoadDeletedProjectIDs(cleared): %v", err)
		}
		assertBoolSetEqual(t, "after clear empty map", afterClear, map[string]bool{})

		nilTS := clk.Now().Unix() + 90
		if err := reopened.SaveDeletedProjectIDs(ctx, nil, nilTS); err != nil {
			t.Fatalf("SaveDeletedProjectIDs(nil): %v", err)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT value_json, updated_at FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rawJSON, &updatedAt); err != nil {
			t.Fatalf("query nil-cleared tombstones row: %v", err)
		}
		if rawJSON != "[]" || updatedAt != nilTS {
			t.Fatalf("nil-cleared row = (%q, updated_at=%d), want ('[]', %d)", rawJSON, updatedAt, nilTS)
		}
		afterNilClear, err := reopened.LoadDeletedProjectIDs(ctx)
		if err != nil {
			t.Fatalf("LoadDeletedProjectIDs(nil-cleared): %v", err)
		}
		assertBoolSetEqual(t, "after clear nil map", afterNilClear, map[string]bool{})

		// 5. Negative controls: reader query_only rejects tampering; malformed JSON errors cleanly and can be overwritten.
		if _, err := reopened.Reader().ExecContext(ctx, `UPDATE app_settings SET value_json = '["tamper"]' WHERE key = ?;`, DeletedProjectsKey); err == nil {
			t.Fatal("expected reader pool to reject UPDATE on app_settings deleted_project_ids_v1")
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT value_json FROM app_settings WHERE key = ?;`, DeletedProjectsKey).Scan(&rawJSON); err != nil {
			t.Fatalf("recheck value_json after rejected reader write: %v", err)
		}
		if rawJSON != "[]" {
			t.Fatalf("value_json mutated after rejected reader write: got %q, want %q", rawJSON, "[]")
		}

		if _, err := reopened.Writer().ExecContext(ctx, `UPDATE app_settings SET value_json = '{bad-json' WHERE key = ?;`, DeletedProjectsKey); err != nil {
			t.Fatalf("inject malformed tombstones JSON: %v", err)
		}
		badMap, badErr := reopened.LoadDeletedProjectIDs(ctx)
		if badErr == nil || badMap != nil {
			t.Fatalf("LoadDeletedProjectIDs(malformed) = (%v, %v), want (nil, non-nil error)", badMap, badErr)
		}

		recoverTS := clk.Now().Unix() + 120
		if err := reopened.SaveDeletedProjectIDs(ctx, map[string]bool{"proj-recovered": true}, recoverTS); err != nil {
			t.Fatalf("SaveDeletedProjectIDs recovery: %v", err)
		}
		recovered, err := reopened.LoadDeletedProjectIDs(ctx)
		if err != nil {
			t.Fatalf("LoadDeletedProjectIDs recovery: %v", err)
		}
		assertBoolSetEqual(t, "after recovery", recovered, map[string]bool{"proj-recovered": true})
	})
}

func TestAppSettingJSONGenericCRUDAndReaderRejection(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	type samplePayload struct {
		Enabled bool     `json:"enabled"`
		Limit   int      `json:"limit"`
		Tags    []string `json:"tags"`
	}

	// Verify writer/reader pragmas before CRUD.
	var writerFK, readerFK, readerQO int
	if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
		t.Fatalf("writer foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
		t.Fatalf("reader foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
		t.Fatalf("reader query_only: %v", err)
	}
	if writerFK != 1 || readerFK != 1 || readerQO != 1 {
		t.Fatalf("pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
	}

	// 1. Missing key returns (false, nil) without mutating dst.
	sentinel := samplePayload{Enabled: true, Limit: 7, Tags: []string{"keep"}}
	got := sentinel
	found, err := store.LoadAppSettingJSON(ctx, "missing_key_v1", &got)
	if err != nil || found {
		t.Fatalf("LoadAppSettingJSON(missing) = (found=%v, err=%v), want (false, nil)", found, err)
	}
	if got.Enabled != sentinel.Enabled || got.Limit != sentinel.Limit || len(got.Tags) != 1 || got.Tags[0] != "keep" {
		t.Fatalf("dst mutated on missing key: got=%+v", got)
	}

	// 2. SaveAppSettingJSON inserts, trims key, stamps updated_at from clock, and round-trips via LoadAppSettingJSON.
	firstVal := samplePayload{Enabled: true, Limit: 42, Tags: []string{"alpha", "beta"}}
	if err := store.SaveAppSettingJSON(ctx, "  custom_setting_v1  ", firstVal); err != nil {
		t.Fatalf("SaveAppSettingJSON(first): %v", err)
	}
	var savedAt int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT updated_at FROM app_settings WHERE key = 'custom_setting_v1';`).Scan(&savedAt); err != nil {
		t.Fatalf("query updated_at: %v", err)
	}
	if savedAt != clk.Now().Unix() {
		t.Fatalf("updated_at = %d, want %d", savedAt, clk.Now().Unix())
	}

	var loaded samplePayload
	found, err = store.LoadAppSettingJSON(ctx, "custom_setting_v1", &loaded)
	if err != nil || !found {
		t.Fatalf("LoadAppSettingJSON(first) = (found=%v, err=%v), want (true, nil)", found, err)
	}
	if !loaded.Enabled || loaded.Limit != 42 || len(loaded.Tags) != 2 || loaded.Tags[0] != "alpha" || loaded.Tags[1] != "beta" {
		t.Fatalf("loaded mismatch: got=%+v want=%+v", loaded, firstVal)
	}

	// 3. Upsert existing key in place updates value_json and updated_at while preserving unrelated keys.
	otherVal := map[string]string{"mode": "strict"}
	if err := store.SaveAppSettingJSON(ctx, "other_setting_v1", otherVal); err != nil {
		t.Fatalf("SaveAppSettingJSON(other): %v", err)
	}
	clk.Advance(90 * time.Second)
	updatedVal := samplePayload{Enabled: false, Limit: 99, Tags: []string{}}
	if err := store.SaveAppSettingJSON(ctx, "custom_setting_v1", updatedVal); err != nil {
		t.Fatalf("SaveAppSettingJSON(upsert): %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT updated_at FROM app_settings WHERE key = 'custom_setting_v1';`).Scan(&savedAt); err != nil {
		t.Fatalf("query updated_at after upsert: %v", err)
	}
	if savedAt != clk.Now().Unix() {
		t.Fatalf("updated_at after upsert = %d, want %d", savedAt, clk.Now().Unix())
	}
	loaded = samplePayload{Enabled: true, Limit: -1, Tags: []string{"stale"}}
	found, err = store.LoadAppSettingJSON(ctx, "custom_setting_v1", &loaded)
	if err != nil || !found || loaded.Enabled || loaded.Limit != 99 || len(loaded.Tags) != 0 {
		t.Fatalf("LoadAppSettingJSON(upsert) = (found=%v, err=%v, val=%+v)", found, err, loaded)
	}

	// 4. Error/rejection modes with 0 mutations.
	var countBeforeRejects int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings;`).Scan(&countBeforeRejects); err != nil {
		t.Fatalf("count before rejects: %v", err)
	}
	if countBeforeRejects != 2 {
		t.Fatalf("count before rejects = %d, want 2", countBeforeRejects)
	}
	for _, badKey := range []string{"", "   ", "\t\n"} {
		if f, lerr := store.LoadAppSettingJSON(ctx, badKey, &loaded); lerr == nil || f {
			t.Fatalf("LoadAppSettingJSON(%q) = (found=%v, err=%v), want (false, err)", badKey, f, lerr)
		}
		if serr := store.SaveAppSettingJSON(ctx, badKey, firstVal); serr == nil {
			t.Fatalf("SaveAppSettingJSON(%q) succeeded, want err", badKey)
		}
		if derr := store.DeleteAppSettingKey(ctx, badKey); derr == nil {
			t.Fatalf("DeleteAppSettingKey(%q) succeeded, want err", badKey)
		}
	}
	if f, lerr := store.LoadAppSettingJSON(ctx, "custom_setting_v1", nil); lerr == nil || f {
		t.Fatalf("LoadAppSettingJSON(nil dst) = (found=%v, err=%v), want (false, err)", f, lerr)
	}
	if serr := store.SaveAppSettingJSON(ctx, "unmarshalable_v1", make(chan int)); serr == nil {
		t.Fatal("SaveAppSettingJSON(chan) succeeded, want marshal error")
	}

	// Reader pool MUST reject INSERT, UPDATE, and DELETE on app_settings with 0 mutations.
	if _, err := store.Reader().ExecContext(ctx, `INSERT INTO app_settings(key, value_json, updated_at) VALUES ('ro_ins', '{}', 1);`); err == nil {
		t.Fatal("expected reader pool to reject INSERT into app_settings")
	}
	if _, err := store.Reader().ExecContext(ctx, `UPDATE app_settings SET value_json = '{}' WHERE key = 'custom_setting_v1';`); err == nil {
		t.Fatal("expected reader pool to reject UPDATE on app_settings")
	}
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM app_settings WHERE key = 'custom_setting_v1';`); err == nil {
		t.Fatal("expected reader pool to reject DELETE on app_settings")
	}
	var countAfterRejects int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings;`).Scan(&countAfterRejects); err != nil {
		t.Fatalf("count after rejects: %v", err)
	}
	if countAfterRejects != countBeforeRejects {
		t.Fatalf("app_settings row count mutated after rejections: got %d want %d", countAfterRejects, countBeforeRejects)
	}

	// Corrupt JSON returns decode error with found=false.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO app_settings(key, value_json, updated_at) VALUES ('corrupt_v1', '{broken-json', 1);`); err != nil {
		t.Fatalf("seed corrupt_v1: %v", err)
	}
	if f, lerr := store.LoadAppSettingJSON(ctx, "corrupt_v1", &loaded); lerr == nil || f {
		t.Fatalf("LoadAppSettingJSON(corrupt) = (found=%v, err=%v), want (false, err)", f, lerr)
	}

	// 5. DeleteAppSettingKey deletes target key cleanly, is idempotent on missing key, and preserves other keys.
	if err := store.DeleteAppSettingKey(ctx, "  custom_setting_v1 "); err != nil {
		t.Fatalf("DeleteAppSettingKey(custom_setting_v1): %v", err)
	}
	if f, lerr := store.LoadAppSettingJSON(ctx, "custom_setting_v1", &loaded); lerr != nil || f {
		t.Fatalf("LoadAppSettingJSON after delete = (found=%v, err=%v), want (false, nil)", f, lerr)
	}
	if err := store.DeleteAppSettingKey(ctx, "custom_setting_v1"); err != nil {
		t.Fatalf("DeleteAppSettingKey(idempotent missing): %v", err)
	}
	var gotOther map[string]string
	found, err = store.LoadAppSettingJSON(ctx, "other_setting_v1", &gotOther)
	if err != nil || !found || gotOther["mode"] != "strict" {
		t.Fatalf("other_setting_v1 disturbed after delete: found=%v err=%v val=%+v", found, err, gotOther)
	}
}

func assertProposalEqual(t *testing.T, label string, got, want KnowledgeProposal) {
	t.Helper()
	ptrStrEq := func(a, b *string) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return *a == *b
	}
	ptrIntEq := func(a, b *int64) bool {
		if a == nil || b == nil {
			return a == nil && b == nil
		}
		return *a == *b
	}
	if got.ID != want.ID ||
		!ptrStrEq(got.ProjectID, want.ProjectID) ||
		!ptrStrEq(got.SessionID, want.SessionID) ||
		got.SourceKind != want.SourceKind ||
		got.SourceDedupKey != want.SourceDedupKey ||
		got.Dimension != want.Dimension ||
		got.TargetKind != want.TargetKind ||
		got.TargetPath != want.TargetPath ||
		got.Title != want.Title ||
		got.Cue != want.Cue ||
		got.Lesson != want.Lesson ||
		got.EvidenceJSON != want.EvidenceJSON ||
		got.Confidence != want.Confidence ||
		got.ProposedContent != want.ProposedContent ||
		got.LintStatus != want.LintStatus ||
		got.LintReport != want.LintReport ||
		got.CriticVerdict != want.CriticVerdict ||
		got.CriticNotes != want.CriticNotes ||
		got.Status != want.Status ||
		!ptrStrEq(got.AppliedRef, want.AppliedRef) ||
		got.CreatedAt != want.CreatedAt ||
		!ptrIntEq(got.ResolvedAt, want.ResolvedAt) ||
		got.AdjudicatedBy != want.AdjudicatedBy ||
		!ptrIntEq(got.AdjudicatedAt, want.AdjudicatedAt) ||
		got.AdjudicationJSON != want.AdjudicationJSON {
		t.Fatalf("%s mismatch:\n got=%+v\nwant=%+v", label, got, want)
	}
}

func TestUpdatePendingKnowledgeProposalTriModalAndReaderRejection(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p-upd", "UPD")
	seedSession(t, store, "s-upd", strPtr("p-upd"), "proposal edit session", "idle")

	seed := validTestProposal("dedup:upd:pending")
	seed.ProjectID = strPtr("p-upd")
	seed.SessionID = strPtr("s-upd")
	seed.Cue = "initial cue"
	seed.EvidenceJSON = `{"turn":3}`
	seed.CriticVerdict = "pass"
	seed.CriticNotes = "looks solid"
	seed.CreatedAt = clk.Now().Unix()
	ok, id, err := store.InsertKnowledgeProposal(ctx, seed)
	if err != nil || !ok {
		t.Fatalf("InsertKnowledgeProposal: ok=%v err=%v", ok, err)
	}
	before, err := store.GetKnowledgeProposal(ctx, id)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal initial: %v", err)
	}

	// 1. Normal mode: pending update modifies editable fields and preserves all immutable fields.
	edit1 := KnowledgeProposalEdit{
		Title:           "Updated Pending Rule",
		Cue:             "internal/db/**",
		Lesson:          "Always assert zero mutations on rejected updates.",
		Confidence:      "high",
		ProposedContent: "# Updated Rule\nCheck every error.\n",
		LintStatus:      "passed",
		LintReport:      "0 errors, 0 warnings",
	}
	got1, err := store.UpdatePendingKnowledgeProposal(ctx, id, edit1)
	if err != nil {
		t.Fatalf("UpdatePendingKnowledgeProposal(edit1): %v", err)
	}
	want1 := before
	want1.Title = edit1.Title
	want1.Cue = edit1.Cue
	want1.Lesson = edit1.Lesson
	want1.Confidence = edit1.Confidence
	want1.ProposedContent = edit1.ProposedContent
	want1.LintStatus = edit1.LintStatus
	want1.LintReport = edit1.LintReport
	assertProposalEqual(t, "returned edit1", got1, want1)

	reloaded1, err := store.GetKnowledgeProposal(ctx, id)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after edit1: %v", err)
	}
	assertProposalEqual(t, "persisted edit1", reloaded1, want1)

	// Clearing optional Cue/LintReport and switching lint_status/confidence works cleanly.
	edit2 := KnowledgeProposalEdit{
		Title:           "Refined Pending Rule",
		Cue:             "",
		Lesson:          "Keep rule lines <= 60.",
		Confidence:      "low",
		ProposedContent: "# Refined\nShort rule.\n",
		LintStatus:      "failed",
		LintReport:      "",
	}
	got2, err := store.UpdatePendingKnowledgeProposal(ctx, id, edit2)
	if err != nil {
		t.Fatalf("UpdatePendingKnowledgeProposal(edit2): %v", err)
	}
	want2 := want1
	want2.Title = edit2.Title
	want2.Cue = edit2.Cue
	want2.Lesson = edit2.Lesson
	want2.Confidence = edit2.Confidence
	want2.ProposedContent = edit2.ProposedContent
	want2.LintStatus = edit2.LintStatus
	want2.LintReport = edit2.LintReport
	assertProposalEqual(t, "returned edit2", got2, want2)

	// 2. Missing proposal -> ErrProposalNotFound with 0 mutations to existing rows.
	if _, err := store.UpdatePendingKnowledgeProposal(ctx, "no-such-proposal-id", edit1); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("UpdatePendingKnowledgeProposal(missing) = %v, want ErrProposalNotFound", err)
	}

	// 3. Invalid inputs -> ErrInvalidProposal with 0 mutations to the pending row.
	invalidEdits := []struct {
		name string
		edit KnowledgeProposalEdit
	}{
		{"empty_title", KnowledgeProposalEdit{Title: "", Lesson: "L", Confidence: "medium", LintStatus: "pending"}},
		{"whitespace_title", KnowledgeProposalEdit{Title: "   \t ", Lesson: "L", Confidence: "medium", LintStatus: "pending"}},
		{"empty_lesson", KnowledgeProposalEdit{Title: "T", Lesson: "", Confidence: "medium", LintStatus: "pending"}},
		{"whitespace_lesson", KnowledgeProposalEdit{Title: "T", Lesson: "\n  ", Confidence: "medium", LintStatus: "pending"}},
		{"empty_confidence", KnowledgeProposalEdit{Title: "T", Lesson: "L", Confidence: "", LintStatus: "pending"}},
		{"bad_confidence", KnowledgeProposalEdit{Title: "T", Lesson: "L", Confidence: "certain", LintStatus: "pending"}},
		{"empty_lint_status", KnowledgeProposalEdit{Title: "T", Lesson: "L", Confidence: "high", LintStatus: ""}},
		{"bad_lint_status", KnowledgeProposalEdit{Title: "T", Lesson: "L", Confidence: "high", LintStatus: "warn"}},
	}
	for _, tc := range invalidEdits {
		if _, err := store.UpdatePendingKnowledgeProposal(ctx, id, tc.edit); !errors.Is(err, ErrInvalidProposal) {
			t.Fatalf("UpdatePendingKnowledgeProposal(%s) = %v, want ErrInvalidProposal", tc.name, err)
		}
		afterBad, gerr := store.GetKnowledgeProposal(ctx, id)
		if gerr != nil {
			t.Fatalf("GetKnowledgeProposal after %s: %v", tc.name, gerr)
		}
		assertProposalEqual(t, "zero mutation after "+tc.name, afterBad, want2)
	}

	// 4. Reader pool rejection: direct UPDATE/DELETE on knowledge_proposals fails with 0 mutations.
	if _, err := store.Reader().ExecContext(ctx, `UPDATE knowledge_proposals SET title = 'tamper' WHERE id = ?;`, id); err == nil {
		t.Fatal("expected reader pool to reject UPDATE on knowledge_proposals")
	}
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM knowledge_proposals WHERE id = ?;`, id); err == nil {
		t.Fatal("expected reader pool to reject DELETE on knowledge_proposals")
	}
	afterReaderReject, err := store.GetKnowledgeProposal(ctx, id)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal after reader rejection: %v", err)
	}
	assertProposalEqual(t, "zero mutation after reader rejection", afterReaderReject, want2)

	// 5. Already-resolved proposals (approved, rejected, applied) -> ErrProposalAlreadyResolved with 0 mutations.
	resolvedStatuses := []string{"approved", "rejected", "applied"}
	for _, targetStatus := range resolvedStatuses {
		p := validTestProposal("dedup:upd:resolved:" + targetStatus)
		p.CreatedAt = clk.Now().Unix()
		ins, rid, ierr := store.InsertKnowledgeProposal(ctx, p)
		if ierr != nil || !ins {
			t.Fatalf("InsertKnowledgeProposal(%s): ok=%v err=%v", targetStatus, ins, ierr)
		}
		clk.Advance(10 * time.Second)
		if targetStatus == "applied" {
			if _, terr := store.TransitionKnowledgeProposalStatus(ctx, rid, "pending", "approved", nil); terr != nil {
				t.Fatalf("transition pending->approved: %v", terr)
			}
			ref := "commit:1234567"
			if _, terr := store.TransitionKnowledgeProposalStatus(ctx, rid, "approved", "applied", &ref); terr != nil {
				t.Fatalf("transition approved->applied: %v", terr)
			}
		} else {
			if _, terr := store.TransitionKnowledgeProposalStatus(ctx, rid, "pending", targetStatus, nil); terr != nil {
				t.Fatalf("transition pending->%s: %v", targetStatus, terr)
			}
		}
		snap, gerr := store.GetKnowledgeProposal(ctx, rid)
		if gerr != nil {
			t.Fatalf("snapshot %s: %v", targetStatus, gerr)
		}
		if _, uerr := store.UpdatePendingKnowledgeProposal(ctx, rid, edit1); !errors.Is(uerr, ErrProposalAlreadyResolved) {
			t.Fatalf("UpdatePendingKnowledgeProposal(%s) = %v, want ErrProposalAlreadyResolved", targetStatus, uerr)
		}
		afterResolved, gerr := store.GetKnowledgeProposal(ctx, rid)
		if gerr != nil {
			t.Fatalf("reload %s after rejected update: %v", targetStatus, gerr)
		}
		assertProposalEqual(t, "zero mutation on "+targetStatus, afterResolved, snap)
	}

	// 6. Concurrent update vs status transition: zero SQLITE_BUSY and clean CAS semantics.
	raceSeed := validTestProposal("dedup:upd:race")
	insRace, raceID, err := store.InsertKnowledgeProposal(ctx, raceSeed)
	if err != nil || !insRace {
		t.Fatalf("InsertKnowledgeProposal(race): ok=%v err=%v", insRace, err)
	}
	const updaters = 10
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, updaters+1)

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startCh
		if _, terr := store.TransitionKnowledgeProposalStatus(ctx, raceID, "pending", "approved", nil); terr != nil {
			errCh <- fmt.Errorf("transition: %w", terr)
		}
	}()
	for i := range updaters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			upd := edit1
			upd.Title = fmt.Sprintf("Race Title %d", idx)
			if _, uerr := store.UpdatePendingKnowledgeProposal(ctx, raceID, upd); uerr != nil && !errors.Is(uerr, ErrProposalAlreadyResolved) {
				errCh <- fmt.Errorf("updater %d: %w", idx, uerr)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		t.Fatalf("concurrent UpdatePendingKnowledgeProposal error: %v", cerr)
	}
	finalRace, err := store.GetKnowledgeProposal(ctx, raceID)
	if err != nil || finalRace.Status != "approved" {
		t.Fatalf("finalRace = (%+v, %v), want status=approved", finalRace, err)
	}
}

func TestUpsertCheckpointPreservesAutonomousDecisions(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedSession(t, store, "s-auto", nil, "autonomous checkpoint preservation", "idle")

	queryRow := func(turnSeq int) (promptRaw, changedFiles, verStatus, decisions string) {
		t.Helper()
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT user_prompt_raw, changed_files_text, verification_status, autonomous_decisions_json
			FROM checkpoints
			WHERE session_id = 's-auto' AND turn_seq = ?;`,
			turnSeq,
		).Scan(&promptRaw, &changedFiles, &verStatus, &decisions); err != nil {
			t.Fatalf("query checkpoint turn %d: %v", turnSeq, err)
		}
		return promptRaw, changedFiles, verStatus, decisions
	}

	// 1. UpsertCheckpointAutonomousDecisions inserts a new checkpoint row when none existed.
	firstDecisions := `[{"decision":"keep_wal","reason":"zero sqlite busy"}]`
	if err := store.UpsertCheckpointAutonomousDecisions(ctx, "s-auto", 1, "initial prompt", firstDecisions, now); err != nil {
		t.Fatalf("UpsertCheckpointAutonomousDecisions(create): %v", err)
	}
	promptRaw, _, _, gotDecisions := queryRow(1)
	if promptRaw != "initial prompt" || gotDecisions != firstDecisions {
		t.Fatalf("after create: prompt=%q decisions=%q, want %q and %q", promptRaw, gotDecisions, "initial prompt", firstDecisions)
	}

	// 2. UpsertCheckpointAutonomousDecisions updates autonomous_decisions_json on conflict.
	updatedDecisions := `[{"decision":"keep_wal","reason":"zero sqlite busy"},{"decision":"skip_flaky_retry","reason":"deterministic"}]`
	if err := store.UpsertCheckpointAutonomousDecisions(ctx, "s-auto", 1, "ignored on conflict", updatedDecisions, now+1); err != nil {
		t.Fatalf("UpsertCheckpointAutonomousDecisions(update): %v", err)
	}
	_, _, _, gotDecisions = queryRow(1)
	if gotDecisions != updatedDecisions {
		t.Fatalf("after conflict update: decisions=%q, want %q", gotDecisions, updatedDecisions)
	}

	// Invalid JSON must be rejected with zero mutation to the stored JSON array.
	if err := store.UpsertCheckpointAutonomousDecisions(ctx, "s-auto", 1, "bad", "{not-json", now+2); err == nil {
		t.Fatal("expected error for invalid autonomous_decisions_json")
	}
	_, _, _, gotDecisions = queryRow(1)
	if gotDecisions != updatedDecisions {
		t.Fatalf("after invalid JSON rejection: decisions=%q, want %q", gotDecisions, updatedDecisions)
	}

	// 3. Subsequent UpsertCheckpoint with empty AutonomousDecisionsJSON preserves stored decisions intact.
	if err := store.UpsertCheckpoint(ctx, CheckpointRecord{
		SessionID:               "s-auto",
		TurnSeq:                 1,
		UserPromptRaw:           "turn 1 upsert",
		ChangedFilesText:        "internal/db/blobs_gc.go",
		VerificationStatus:      "passed",
		AutonomousDecisionsJSON: "",
		CreatedAt:               now + 3,
	}); err != nil {
		t.Fatalf("UpsertCheckpoint(empty decisions): %v", err)
	}
	_, changedFiles, verStatus, gotDecisions := queryRow(1)
	if gotDecisions != updatedDecisions {
		t.Fatalf("UpsertCheckpoint reset decisions to %q, want %q", gotDecisions, updatedDecisions)
	}
	if changedFiles != "internal/db/blobs_gc.go" || verStatus != "passed" {
		t.Fatalf("UpsertCheckpoint fields mismatch: changed=%q status=%q", changedFiles, verStatus)
	}

	// 4. Subsequent UpsertTurnCheckpoint with empty AutonomousDecisionsJSON preserves stored decisions intact.
	if err := store.UpsertTurnCheckpoint(ctx, CheckpointRecord{
		SessionID:               "s-auto",
		TurnSeq:                 1,
		UserPromptRaw:           "turn 1 full checkpoint",
		ChangedFilesText:        "internal/db/db_test.go",
		VerificationStatus:      "passed",
		AutonomousDecisionsJSON: "",
		CreatedAt:               now + 4,
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint(empty decisions): %v", err)
	}
	promptRaw, changedFiles, verStatus, gotDecisions = queryRow(1)
	if gotDecisions != updatedDecisions {
		t.Fatalf("UpsertTurnCheckpoint reset decisions to %q, want %q", gotDecisions, updatedDecisions)
	}
	if promptRaw != "turn 1 full checkpoint" || changedFiles != "internal/db/db_test.go" || verStatus != "passed" {
		t.Fatalf("UpsertTurnCheckpoint fields mismatch: prompt=%q changed=%q status=%q", promptRaw, changedFiles, verStatus)
	}
}

func TestConcurrentInsertPromptQueueItemZeroBusy(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedSession(t, store, "s-pq-race", nil, "concurrent prompt queue", "idle")

	const workers = 10
	type wantItem struct {
		mode    string
		content string
	}
	expected := make(map[string]wantItem, workers)
	for i := range workers {
		mode := "queue"
		if i%2 == 1 {
			mode = "steer"
		}
		id := fmt.Sprintf("pq-race-%02d", i)
		expected[id] = wantItem{
			mode:    mode,
			content: fmt.Sprintf("concurrent prompt payload %02d", i),
		}
	}

	startCh := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("pq-race-%02d", idx)
			item := expected[id]
			<-startCh
			if err := store.InsertPromptQueueItem(ctx, PromptQueueRecord{
				ID:        id,
				SessionID: "s-pq-race",
				Mode:      item.mode,
				Content:   item.content,
				CreatedAt: now + int64(idx),
			}); err != nil {
				errCh <- fmt.Errorf("worker %d (%s): %w", idx, id, err)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent InsertPromptQueueItem error (must have 0 SQLITE_BUSY): %v", err)
	}

	rows, err := store.Reader().QueryContext(ctx, `
		SELECT id, mode, content, position
		FROM prompt_queue
		WHERE session_id = 's-pq-race'
		ORDER BY position ASC;`)
	if err != nil {
		t.Fatalf("query prompt_queue: %v", err)
	}
	seenIDs := make(map[string]struct{}, workers)
	var gotPositions []int
	for rows.Next() {
		var id, mode, content string
		var pos int
		if serr := rows.Scan(&id, &mode, &content, &pos); serr != nil {
			if cerr := rows.Close(); cerr != nil {
				t.Errorf("close rows on scan error: %v", cerr)
			}
			t.Fatalf("scan prompt_queue row: %v", serr)
		}
		gotPositions = append(gotPositions, pos)
		want, ok := expected[id]
		if !ok {
			t.Fatalf("unexpected prompt_queue id %q", id)
		}
		if _, dup := seenIDs[id]; dup {
			t.Fatalf("duplicate prompt_queue id %q", id)
		}
		seenIDs[id] = struct{}{}
		if mode != want.mode || content != want.content {
			t.Fatalf("row %s = (mode=%q, content=%q), want (mode=%q, content=%q)", id, mode, content, want.mode, want.content)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close rows on rows.Err: %v", cerr)
		}
		t.Fatalf("rows.Err: %v", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close rows: %v", cerr)
	}

	if len(gotPositions) != workers || len(seenIDs) != workers {
		t.Fatalf("row count=%d unique=%d, want %d", len(gotPositions), len(seenIDs), workers)
	}
	for i := range workers {
		if gotPositions[i] != i+1 {
			t.Fatalf("positions = %v, want exact gapless 1..%d", gotPositions, workers)
		}
	}
}

func TestMigrationV7LearningLoopSchemaUpgradeAndIdempotency(t *testing.T) {
	t.Run("fresh_open_v7", func(t *testing.T) {
		store, _, clk := openTestStore(t)
		ctx := context.Background()

		if CurrentSchemaVersion < 7 {
			t.Fatalf("CurrentSchemaVersion = %d, want >= 7", CurrentSchemaVersion)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			t.Fatalf("query schema_migrations: %v", err)
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			t.Fatalf("schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var v7AppliedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 7;`).Scan(&v7AppliedAt); err != nil {
			t.Fatalf("query v7 applied_at: %v", err)
		}
		if v7AppliedAt != clk.Now().Unix() {
			t.Fatalf("v7 applied_at = %d, want %d", v7AppliedAt, clk.Now().Unix())
		}

		for _, tbl := range []string{"activity_epochs", "knowledge_items", "tool_macros", "tool_command_log"} {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?;`, tbl).Scan(&c); err != nil {
				t.Fatalf("check table %s: %v", tbl, err)
			}
			if c != 1 {
				t.Fatalf("table %s count = %d, want 1", tbl, c)
			}
		}
		for _, idx := range []string{"idx_knowledge_items_scope_status", "idx_tool_macros_scope_status", "idx_tool_command_log_proj_mined"} {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?;`, idx).Scan(&c); err != nil {
				t.Fatalf("check index %s: %v", idx, err)
			}
			if c != 1 {
				t.Fatalf("index %s count = %d, want 1", idx, c)
			}
		}

		for _, col := range []struct {
			name    string
			colType string
			notNull int
		}{
			{"adjudicated_by", "TEXT", 1},
			{"adjudicated_at", "INTEGER", 0},
			{"adjudication_json", "TEXT", 1},
		} {
			info, found, err := queryTableColumnInfo(ctx, store.Reader(), "knowledge_proposals", col.name)
			if err != nil {
				t.Fatalf("queryTableColumnInfo(%s): %v", col.name, err)
			}
			if !found || info.colType != col.colType || info.notNull != col.notNull {
				t.Fatalf("knowledge_proposals.%s = (found=%v, %+v), want type=%s notNull=%d", col.name, found, info, col.colType, col.notNull)
			}
		}

		// critic_verdict CHECK must remain strictly ('pending','pass','fail','skipped').
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, critic_verdict, created_at)
			VALUES ('kp-bad-cv','gate_recovery','dedup:v7:badcv','INV','rule','a','t','l','c','deferred',1);`); err == nil {
			t.Fatal("expected SQLite CHECK constraint to reject invalid critic_verdict 'deferred'")
		}
	})

	t.Run("upgrade_v6_to_v7_idempotent", func(t *testing.T) {
		ctx := context.Background()
		tmp := isolateTestXDGEnv(t)
		dbPath := filepath.Join(tmp, "legacy-v6.db")

		rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
		if err != nil {
			t.Fatalf("sql.Open v6 fixture: %v", err)
		}
		for _, ddl := range []string{
			`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`,
			schemaV1SQL,
			schemaV3KnowledgeProposalsSQL,
			schemaV4AppSettingsSQL,
			schemaV6ProjectsDefaultLinksSQL,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (1,1700000000),(2,1700000001),(3,1700000002),(4,1700000003),(5,1700000004),(6,1700000005);`,
			`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at) VALUES ('p-v6', 'PV6', 'app', 'V6 Proj', '/tmp/v6', 'blue', 1700000000);`,
			`INSERT INTO knowledge_proposals(id, project_id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, critic_verdict, created_at) VALUES ('kp-v6-1', 'p-v6', 'gate_recovery', 'dedup:v6:1', 'INV', 'rule', '.ace/rules/v6.md', 'V6 Rule', 'V6 lesson', 'V6 content', 'pending', 1700000010);`,
			`INSERT INTO knowledge_proposals(id, project_id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, critic_verdict, critic_notes, created_at) VALUES ('kp-v6-2', 'p-v6', 'manual_reflect', 'dedup:v6:2', 'DOM', 'fact', '.ace/facts.md', 'V6 Skipped Fact', 'V6 skipped lesson', 'V6 skipped content', 'skipped', 'legacy skipped critic', 1700000020);`,
		} {
			if _, execErr := rawDB.ExecContext(ctx, ddl); execErr != nil {
				cerr := rawDB.Close()
				t.Fatalf("seed v6 DDL failed: %v", errors.Join(execErr, cerr))
			}
		}
		for _, col := range []string{"adjudicated_by", "adjudicated_at", "adjudication_json"} {
			_, foundPre, colErr := queryTableColumnInfo(ctx, rawDB, "knowledge_proposals", col)
			if colErr != nil {
				cerr := rawDB.Close()
				t.Fatalf("pre-v7 queryTableColumnInfo(%s): %v", col, errors.Join(colErr, cerr))
			}
			if foundPre {
				cerr := rawDB.Close()
				t.Fatalf("expected v6 fixture to lack knowledge_proposals.%s before upgrade (close err=%v)", col, cerr)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}

		blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		clk1 := config.NewFakeClock(time.Unix(1700007000, 0))
		store, err := Open(ctx, dbPath, blobStore, WithClock(clk1))
		if err != nil {
			t.Fatalf("db.Open (v6 -> v7): %v", err)
		}

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("writer foreign_keys after v7: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("reader foreign_keys after v7: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			cerr := store.Close()
			t.Fatalf("reader query_only after v7: %v", errors.Join(err, cerr))
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			cerr := store.Close()
			t.Fatalf("pragmas after v7 upgrade: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1 (close err=%v)", writerFK, readerFK, readerQO, cerr)
		}

		for _, col := range []struct {
			name    string
			colType string
			notNull int
		}{
			{"adjudicated_by", "TEXT", 1},
			{"adjudicated_at", "INTEGER", 0},
			{"adjudication_json", "TEXT", 1},
		} {
			info, foundPost, colErr := queryTableColumnInfo(ctx, store.Reader(), "knowledge_proposals", col.name)
			if colErr != nil {
				cerr := store.Close()
				t.Fatalf("post-v7 queryTableColumnInfo(%s): %v", col.name, errors.Join(colErr, cerr))
			}
			if !foundPost || info.colType != col.colType || info.notNull != col.notNull {
				cerr := store.Close()
				t.Fatalf("upgraded knowledge_proposals.%s = (found=%v, %+v), want type=%s notNull=%d (close err=%v)",
					col.name, foundPost, info, col.colType, col.notNull, cerr)
			}
		}

		gotPending, err := store.GetKnowledgeProposal(ctx, "kp-v6-1")
		if err != nil {
			cerr := store.Close()
			t.Fatalf("GetKnowledgeProposal kp-v6-1: %v", errors.Join(err, cerr))
		}
		if gotPending.CriticVerdict != "pending" || gotPending.Status != "pending" ||
			gotPending.AdjudicatedBy != "" || gotPending.AdjudicatedAt != nil || gotPending.AdjudicationJSON != "{}" {
			cerr := store.Close()
			t.Fatalf("migrated v6 pending proposal mismatch = %+v (close err=%v)", gotPending, cerr)
		}

		gotSkipped, err := store.GetKnowledgeProposal(ctx, "kp-v6-2")
		if err != nil {
			cerr := store.Close()
			t.Fatalf("GetKnowledgeProposal kp-v6-2: %v", errors.Join(err, cerr))
		}
		if gotSkipped.CriticVerdict != "skipped" || gotSkipped.CriticNotes != "legacy skipped critic" ||
			gotSkipped.Status != "pending" || gotSkipped.AdjudicatedBy != "" ||
			gotSkipped.AdjudicatedAt != nil || gotSkipped.AdjudicationJSON != "{}" {
			cerr := store.Close()
			t.Fatalf("migrated v6 skipped proposal mismatch = %+v (close err=%v)", gotSkipped, cerr)
		}

		// critic_verdict CHECK constraint must remain enforced on upgraded v6->v7 DB with 0 mutations on rejection.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO knowledge_proposals(id, source_kind, source_dedup_key, dimension, target_kind, target_path, title, lesson, proposed_content, critic_verdict, created_at)
			VALUES ('kp-v6-bad-cv','gate_recovery','dedup:v6:badcv','INV','rule','a','t','l','c','deferred',1);`); err == nil {
			cerr := store.Close()
			t.Fatalf("expected upgraded v6->v7 CHECK constraint to reject critic_verdict='deferred' (close err=%v)", cerr)
		}
		var propCountAfterReject int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM knowledge_proposals;`).Scan(&propCountAfterReject); err != nil {
			cerr := store.Close()
			t.Fatalf("count knowledge_proposals after CHECK reject: %v", errors.Join(err, cerr))
		}
		if propCountAfterReject != 2 {
			cerr := store.Close()
			t.Fatalf("knowledge_proposals count after CHECK reject = %d, want 2 (close err=%v)", propCountAfterReject, cerr)
		}

		// Record adjudication and activity epoch, then remove v7 marker and reopen to prove idempotency.
		if err := store.RecordProposalAdjudication(ctx, "kp-v6-1", "approved", "pass", "auto_critic", `{"score":95}`, 1700007010); err != nil {
			cerr := store.Close()
			t.Fatalf("RecordProposalAdjudication: %v", errors.Join(err, cerr))
		}
		if _, err := store.AdvanceActivityEpoch(ctx, "project:p-v6", 5, 1700007011); err != nil {
			cerr := store.Close()
			t.Fatalf("AdvanceActivityEpoch: %v", errors.Join(err, cerr))
		}
		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 7;`); err != nil {
			cerr := store.Close()
			t.Fatalf("delete v7 marker: %v", errors.Join(err, cerr))
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close store before v7 idempotent reopen: %v", err)
		}

		clk2 := config.NewFakeClock(time.Unix(1700007500, 0))
		reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk2))
		if err != nil {
			t.Fatalf("db.Open idempotent v7 reopen: %v", err)
		}
		t.Cleanup(func() {
			if cerr := reopened.Close(); cerr != nil {
				t.Errorf("close reopened v7 store: %v", cerr)
			}
		})

		gotAfter, err := reopened.GetKnowledgeProposal(ctx, "kp-v6-1")
		if err != nil {
			t.Fatalf("GetKnowledgeProposal after v7 idempotent reopen: %v", err)
		}
		if gotAfter.Status != "approved" || gotAfter.CriticVerdict != "pass" ||
			gotAfter.AdjudicatedBy != "auto_critic" || gotAfter.AdjudicatedAt == nil ||
			*gotAfter.AdjudicatedAt != 1700007010 || gotAfter.AdjudicationJSON != `{"score":95}` {
			t.Fatalf("proposal adjudication lost across idempotent v7 reopen: %+v", gotAfter)
		}
		gotSkippedAfter, err := reopened.GetKnowledgeProposal(ctx, "kp-v6-2")
		if err != nil {
			t.Fatalf("GetKnowledgeProposal(kp-v6-2) after v7 idempotent reopen: %v", err)
		}
		if gotSkippedAfter.CriticVerdict != "skipped" || gotSkippedAfter.CriticNotes != "legacy skipped critic" ||
			gotSkippedAfter.AdjudicatedAt != nil {
			t.Fatalf("skipped proposal lost across idempotent v7 reopen: %+v", gotSkippedAfter)
		}
		ep, err := reopened.GetActivityEpoch(ctx, "project:p-v6")
		if err != nil || ep != 5 {
			t.Fatalf("GetActivityEpoch after idempotent reopen = (%d, %v), want (5, nil)", ep, err)
		}
	})
}

func TestV7ActivityEpochsAndProposalAdjudicationCAS(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	// 1. Activity epochs: missing -> 0, monotonic isolation across global and project:<id> scopes,
	// invalid inputs rejected with 0 mutations, reader query_only enforced, and concurrent -race increments.
	ep0, err := store.GetActivityEpoch(ctx, "global")
	if err != nil || ep0 != 0 {
		t.Fatalf("GetActivityEpoch(missing) = (%d, %v), want (0, nil)", ep0, err)
	}
	ep1, err := store.AdvanceActivityEpoch(ctx, "global", 3, now)
	if err != nil || ep1 != 3 {
		t.Fatalf("AdvanceActivityEpoch(+3) = (%d, %v), want (3, nil)", ep1, err)
	}
	ep2, err := store.AdvanceActivityEpoch(ctx, "global", 5, now+10)
	if err != nil || ep2 != 8 {
		t.Fatalf("AdvanceActivityEpoch(+5) = (%d, %v), want (8, nil)", ep2, err)
	}
	ep3, err := store.AdvanceActivityEpoch(ctx, "global", 0, now+20)
	if err != nil || ep3 != 8 {
		t.Fatalf("AdvanceActivityEpoch(+0) = (%d, %v), want (8, nil)", ep3, err)
	}
	if _, err := store.AdvanceActivityEpoch(ctx, "   ", 1, now); err == nil {
		t.Fatal("expected error for empty scope")
	}
	if _, err := store.AdvanceActivityEpoch(ctx, "global", -1, now); err == nil {
		t.Fatal("expected error for negative delta")
	}
	if _, err := store.Reader().ExecContext(ctx, `UPDATE activity_epochs SET epoch = 999 WHERE scope = 'global';`); err == nil {
		t.Fatal("expected reader pool to reject write on activity_epochs")
	}
	gotEp, err := store.GetActivityEpoch(ctx, "global")
	if err != nil || gotEp != 8 {
		t.Fatalf("GetActivityEpoch after rejections = (%d, %v), want (8, nil)", gotEp, err)
	}

	// Independent project:<id> scopes start at 0 and advance monotonically without interfering with global.
	if epP1Init, gerr := store.GetActivityEpoch(ctx, "project:p-ep-1"); gerr != nil || epP1Init != 0 {
		t.Fatalf("GetActivityEpoch(project:p-ep-1) = (%d, %v), want (0, nil)", epP1Init, gerr)
	}
	if epP1A, aerr := store.AdvanceActivityEpoch(ctx, "project:p-ep-1", 1, now+21); aerr != nil || epP1A != 1 {
		t.Fatalf("AdvanceActivityEpoch(project:p-ep-1, +1) = (%d, %v), want (1, nil)", epP1A, aerr)
	}
	if epP1B, aerr := store.AdvanceActivityEpoch(ctx, "project:p-ep-1", 4, now+22); aerr != nil || epP1B != 5 {
		t.Fatalf("AdvanceActivityEpoch(project:p-ep-1, +4) = (%d, %v), want (5, nil)", epP1B, aerr)
	}
	if epGCheck, gerr := store.GetActivityEpoch(ctx, "global"); gerr != nil || epGCheck != 8 {
		t.Fatalf("global epoch mutated by project scope = (%d, %v), want (8, nil)", epGCheck, gerr)
	}
	if epP2Init, gerr := store.GetActivityEpoch(ctx, "project:p-ep-2"); gerr != nil || epP2Init != 0 {
		t.Fatalf("GetActivityEpoch(project:p-ep-2) = (%d, %v), want (0, nil)", epP2Init, gerr)
	}

	// Concurrent -race increments across global, project:p-ep-1, and project:p-ep-2 alongside concurrent readers.
	type scopeSpec struct {
		scope string
		base  int64
		delta int64
	}
	raceScopes := []scopeSpec{
		{scope: "global", base: 8, delta: 1},
		{scope: "project:p-ep-1", base: 5, delta: 2},
		{scope: "project:p-ep-2", base: 0, delta: 3},
	}
	const perScopeWorkers = 10
	const epochReaders = 10
	epResults := make([][]int64, len(raceScopes))
	for i := range raceScopes {
		epResults[i] = make([]int64, perScopeWorkers)
	}
	epStartCh := make(chan struct{})
	epErrCh := make(chan error, len(raceScopes)*perScopeWorkers+epochReaders)
	var epWG sync.WaitGroup
	for sIdx, spec := range raceScopes {
		for w := range perScopeWorkers {
			epWG.Add(1)
			go func(si, wi int, sc scopeSpec) {
				defer epWG.Done()
				<-epStartCh
				val, aerr := store.AdvanceActivityEpoch(ctx, sc.scope, sc.delta, now+30+int64(wi))
				if aerr != nil {
					epErrCh <- fmt.Errorf("advance %s[%d]: %w", sc.scope, wi, aerr)
					return
				}
				epResults[si][wi] = val
			}(sIdx, w, spec)
		}
	}
	for r := range epochReaders {
		epWG.Add(1)
		go func(ri int) {
			defer epWG.Done()
			<-epStartCh
			sc := raceScopes[ri%len(raceScopes)]
			val, gerr := store.GetActivityEpoch(ctx, sc.scope)
			if gerr != nil {
				epErrCh <- fmt.Errorf("reader %s[%d]: %w", sc.scope, ri, gerr)
				return
			}
			if val < sc.base {
				epErrCh <- fmt.Errorf("reader %s[%d]: epoch %d regressed below base %d", sc.scope, ri, val, sc.base)
			}
		}(r)
	}
	close(epStartCh)
	epWG.Wait()
	close(epErrCh)
	for rerr := range epErrCh {
		t.Fatalf("concurrent AdvanceActivityEpoch error (must have 0 SQLITE_BUSY): %v", rerr)
	}
	for sIdx, spec := range raceScopes {
		gotVals := slices.Clone(epResults[sIdx])
		slices.Sort(gotVals)
		for wi := range perScopeWorkers {
			want := spec.base + int64(wi+1)*spec.delta
			if gotVals[wi] != want {
				t.Fatalf("concurrent %s sorted epochs[%d] = %d (all=%v), want %d", spec.scope, wi, gotVals[wi], gotVals, want)
			}
		}
		wantFinal := spec.base + int64(perScopeWorkers)*spec.delta
		gotFinal, gerr := store.GetActivityEpoch(ctx, spec.scope)
		if gerr != nil || gotFinal != wantFinal {
			t.Fatalf("final GetActivityEpoch(%s) = (%d, %v), want (%d, nil)", spec.scope, gotFinal, gerr, wantFinal)
		}
	}

	// 2. Proposal adjudication validation, deferral retry window, and 20-goroutine CAS race.
	seedProject(t, store, "p-adj-1", "PA1")
	seedProject(t, store, "p-adj-2", "PA2")

	mkProp := func(dedup string, proj *string, createdAt int64) string {
		t.Helper()
		p := validTestProposal(dedup)
		p.ProjectID = proj
		p.CreatedAt = createdAt
		ins, id, ierr := store.InsertKnowledgeProposal(ctx, p)
		if ierr != nil || !ins {
			t.Fatalf("InsertKnowledgeProposal(%s): ins=%v err=%v", dedup, ins, ierr)
		}
		return id
	}

	idFreshP1 := mkProp("dedup:adj:fresh1", strPtr("p-adj-1"), now+1)
	idDeferDue := mkProp("dedup:adj:defer-due", strPtr("p-adj-1"), now+2)
	idDeferFuture := mkProp("dedup:adj:defer-future", strPtr("p-adj-1"), now+3)
	idDeferFail := mkProp("dedup:adj:defer-fail", strPtr("p-adj-1"), now+4)
	idDeferHuman := mkProp("dedup:adj:defer-human", strPtr("p-adj-1"), now+5)
	idDeferBadRetry := mkProp("dedup:adj:defer-bad-retry", strPtr("p-adj-1"), now+6)
	idAlreadyApproved := mkProp("dedup:adj:already-approved", strPtr("p-adj-1"), now+7)
	idFreshP2 := mkProp("dedup:adj:fresh2", strPtr("p-adj-2"), now+8)
	idFreshGlobal := mkProp("dedup:adj:global", nil, now+9)

	// Validation rejections cause 0 mutations.
	if err := store.RecordProposalAdjudication(ctx, idFreshP1, "bogus", "pass", "auto", `{}`, now); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("invalid status err = %v, want ErrInvalidProposal", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idFreshP1, "approved", "bogus", "auto", `{}`, now); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("invalid critic_verdict err = %v, want ErrInvalidProposal", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idFreshP1, "approved", "pass", "auto", `{bad`, now); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("invalid adjudication_json err = %v, want ErrInvalidProposal", err)
	}
	if err := store.RecordProposalAdjudication(ctx, "missing-prop", "approved", "pass", "auto", `{}`, now); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("missing prop err = %v, want ErrProposalNotFound", err)
	}

	// Record deferrals while keeping status = 'pending', plus one resolved row that must never reappear.
	if err := store.RecordProposalAdjudication(ctx, idDeferDue, "pending", "pass", "auto", fmt.Sprintf(`{"outcome":"defer_dirty_worktree","retry_after_unix":%d}`, now+100), now+10); err != nil {
		t.Fatalf("defer due: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferFuture, "pending", "pass", "auto", fmt.Sprintf(`{"outcome":"defer_dirty_worktree","retry_after_unix":%d}`, now+101), now+10); err != nil {
		t.Fatalf("defer future: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferFail, "pending", "fail", "auto", fmt.Sprintf(`{"outcome":"defer_dirty_worktree","retry_after_unix":%d}`, now+50), now+10); err != nil {
		t.Fatalf("defer fail: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferHuman, "pending", "pass", "auto", fmt.Sprintf(`{"outcome":"defer_human","retry_after_unix":%d}`, now+50), now+10); err != nil {
		t.Fatalf("defer human: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferBadRetry, "pending", "pass", "auto", `{"outcome":"defer_dirty_worktree","retry_after_unix":"soon"}`, now+10); err != nil {
		t.Fatalf("defer bad retry: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idAlreadyApproved, "approved", "pass", "auto", `{"outcome":"auto_approve"}`, now+10); err != nil {
		t.Fatalf("already approved: %v", err)
	}

	// Verify deferred pending row keeps resolved_at == nil.
	gotDeferDue, err := store.GetKnowledgeProposal(ctx, idDeferDue)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal(deferDue): %v", err)
	}
	if gotDeferDue.Status != "pending" || gotDeferDue.ResolvedAt != nil || gotDeferDue.AdjudicatedAt == nil || *gotDeferDue.AdjudicatedAt != now+10 {
		t.Fatalf("deferred pending row mismatch: %+v", gotDeferDue)
	}

	// Before retry_after_unix (now+99 < now+100): ONLY unadjudicated [idFreshP1] is returned (defer_dirty_worktree skipped).
	p1Before, err := store.ListUnadjudicatedProposals(ctx, "p-adj-1", 50, now+99)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(p-adj-1, now+99): %v", err)
	}
	if len(p1Before) != 1 || p1Before[0].ID != idFreshP1 {
		t.Fatalf("p1Before = %+v, want [%s]", p1Before, idFreshP1)
	}

	// At exact boundary now+100: [idFreshP1, idDeferDue] returned (idDeferFuture at now+101 still skipped).
	p1Due, err := store.ListUnadjudicatedProposals(ctx, "p-adj-1", 50, now+100)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(p-adj-1, now+100): %v", err)
	}
	if len(p1Due) != 2 || p1Due[0].ID != idFreshP1 || p1Due[1].ID != idDeferDue {
		t.Fatalf("p1Due = %+v, want [%s, %s]", p1Due, idFreshP1, idDeferDue)
	}

	// At now+101: [idFreshP1, idDeferDue, idDeferFuture] returned (fail/human/bad-retry/approved remain excluded).
	p1After, err := store.ListUnadjudicatedProposals(ctx, "p-adj-1", 50, now+101)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(p-adj-1, now+101): %v", err)
	}
	if len(p1After) != 3 || p1After[0].ID != idFreshP1 || p1After[1].ID != idDeferDue || p1After[2].ID != idDeferFuture {
		t.Fatalf("p1After = %+v, want [%s, %s, %s]", p1After, idFreshP1, idDeferDue, idDeferFuture)
	}

	// Unfiltered projectID at now+100 returns p-adj-1 due + p-adj-2 + global (4 total).
	allDue, err := store.ListUnadjudicatedProposals(ctx, "", 50, now+100)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(all): %v", err)
	}
	if len(allDue) != 4 || allDue[0].ID != idFreshP1 || allDue[1].ID != idDeferDue || allDue[2].ID != idFreshP2 || allDue[3].ID != idFreshGlobal {
		t.Fatalf("allDue len=%d, want 4 ([%s, %s, %s, %s])", len(allDue), idFreshP1, idDeferDue, idFreshP2, idFreshGlobal)
	}

	// Concurrent 20-goroutine CAS race resolving idDeferDue: exactly 1 succeeds, 19 get ErrProposalAlreadyResolved.
	const n = 20
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			target := "approved"
			if idx%2 == 1 {
				target = "rejected"
			}
			errs[idx] = store.RecordProposalAdjudication(ctx, idDeferDue, target, "pass", "auto_race", `{"outcome":"resolved"}`, now+200)
		}(i)
	}
	close(startCh)
	wg.Wait()

	okCount, alreadyCount := 0, 0
	for i, cerr := range errs {
		switch {
		case cerr == nil:
			okCount++
		case errors.Is(cerr, ErrProposalAlreadyResolved):
			alreadyCount++
		default:
			t.Fatalf("goroutine %d unexpected err: %v", i, cerr)
		}
	}
	if okCount != 1 || alreadyCount != n-1 {
		t.Fatalf("adjudication CAS race = (ok=%d, already=%d), want (1, %d)", okCount, alreadyCount, n-1)
	}
	resolved, err := store.GetKnowledgeProposal(ctx, idDeferDue)
	if err != nil {
		t.Fatalf("GetKnowledgeProposal(resolved): %v", err)
	}
	if resolved.ResolvedAt == nil || *resolved.ResolvedAt != now+200 {
		t.Fatalf("resolved.ResolvedAt = %v, want %d", resolved.ResolvedAt, now+200)
	}
}

func TestListUnadjudicatedProposalsIncludeDeferredHuman(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "p-dh-1", "PDH1")
	seedProject(t, store, "p-dh-2", "PDH2")

	mkProp := func(dedup string, proj *string, createdAt int64) string {
		t.Helper()
		p := validTestProposal(dedup)
		p.ProjectID = proj
		p.CreatedAt = createdAt
		ins, id, err := store.InsertKnowledgeProposal(ctx, p)
		if err != nil || !ins {
			t.Fatalf("InsertKnowledgeProposal(%s): ins=%v err=%v", dedup, ins, err)
		}
		return id
	}

	idFresh := mkProp("dedup:dh:fresh", strPtr("p-dh-1"), now+1)
	idDeferHuman1 := mkProp("dedup:dh:human1", strPtr("p-dh-1"), now+2)
	idDeferHuman2 := mkProp("dedup:dh:human2", strPtr("p-dh-2"), now+3)
	idApproved := mkProp("dedup:dh:approved", strPtr("p-dh-1"), now+4)
	idRejected := mkProp("dedup:dh:rejected", strPtr("p-dh-1"), now+5)
	idApplied := mkProp("dedup:dh:applied", strPtr("p-dh-1"), now+6)
	idDeferFuture := mkProp("dedup:dh:defer-future", strPtr("p-dh-1"), now+7)

	if err := store.RecordProposalAdjudication(ctx, idDeferHuman1, "pending", "pass", "auto", `{"outcome":"defer_human","reason":"needs human"}`, now+10); err != nil {
		t.Fatalf("defer_human p-dh-1: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferHuman2, "pending", "fail", "auto", `{"outcome":"defer_human"}`, now+10); err != nil {
		t.Fatalf("defer_human p-dh-2: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idApproved, "approved", "pass", "auto", `{"outcome":"auto_approve"}`, now+10); err != nil {
		t.Fatalf("approved: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idRejected, "rejected", "fail", "auto", `{"outcome":"reject"}`, now+10); err != nil {
		t.Fatalf("rejected: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idApplied, "applied", "pass", "auto", `{"outcome":"applied"}`, now+10); err != nil {
		t.Fatalf("applied: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, idDeferFuture, "pending", "pass", "auto", fmt.Sprintf(`{"outcome":"defer_dirty_worktree","retry_after_unix":%d}`, now+1000), now+10); err != nil {
		t.Fatalf("defer future: %v", err)
	}

	idsOf := func(props []KnowledgeProposal) []string {
		t.Helper()
		out := make([]string, 0, len(props))
		for _, p := range props {
			out = append(out, p.ID)
		}
		return out
	}
	assertIDs := func(label string, props []KnowledgeProposal, want ...string) {
		t.Helper()
		got := idsOf(props)
		if !slices.Equal(got, want) {
			t.Fatalf("%s ids = %v, want %v", label, got, want)
		}
	}

	// 1. Legacy listing skips defer_human rows entirely (global and per-project).
	legacyGlobal, err := store.ListUnadjudicatedProposals(ctx, "", 50, now+50)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(global): %v", err)
	}
	assertIDs("legacy global", legacyGlobal, idFresh)

	legacyProj, err := store.ListUnadjudicatedProposals(ctx, "p-dh-1", 50, now+50)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposals(p-dh-1): %v", err)
	}
	assertIDs("legacy p-dh-1", legacyProj, idFresh)

	// 2. includeDeferredHuman=false behaves identically to the legacy call.
	optFalse, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 50, now+50, false)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(false): %v", err)
	}
	assertIDs("opts false global", optFalse, idFresh)

	// 3. includeDeferredHuman=true returns defer_human rows, still excluding resolved and future-backoff rows.
	optGlobal, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 50, now+50, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(true, global): %v", err)
	}
	assertIDs("opts true global", optGlobal, idFresh, idDeferHuman1, idDeferHuman2)

	optProj1, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "p-dh-1", 50, now+50, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(true, p-dh-1): %v", err)
	}
	assertIDs("opts true p-dh-1", optProj1, idFresh, idDeferHuman1)

	optProj2, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "p-dh-2", 50, now+50, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(true, p-dh-2): %v", err)
	}
	assertIDs("opts true p-dh-2", optProj2, idDeferHuman2)

	// 4. Once the dirty-worktree backoff elapses, the deferred row joins the defer_human rows.
	optLater, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 50, now+1000, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(true, later): %v", err)
	}
	assertIDs("opts true later global", optLater, idFresh, idDeferHuman1, idDeferHuman2, idDeferFuture)

	// 5. Resolved rows stay excluded even with includeDeferredHuman=true and a far-future now.
	optFar, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "p-dh-1", 50, now+100000, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(true, far): %v", err)
	}
	assertIDs("opts true far p-dh-1", optFar, idFresh, idDeferHuman1, idDeferFuture)
	for _, excluded := range []string{idApproved, idRejected, idApplied} {
		for _, p := range optFar {
			if p.ID == excluded {
				t.Fatalf("resolved proposal %s leaked into opts true result", excluded)
			}
		}
	}
}

func TestV7KnowledgeItemsLifecycleUsageStaleAndPurge(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "p-ki", "PKI")
	insP, propID, err := store.InsertKnowledgeProposal(ctx, validTestProposal("dedup:ki:src"))
	if err != nil || !insP {
		t.Fatalf("InsertKnowledgeProposal: ins=%v err=%v", insP, err)
	}

	// 1. Upsert, Get, JSON tag completeness (all 27 columns), and invalid rejections.
	baseItem := KnowledgeItem{
		ID:               "ki-1",
		Scope:            "project:p-ki",
		ProjectID:        strPtr("p-ki"),
		ItemKind:         "path_gated_rule",
		Origin:           "auto_adjudicated",
		SourceProposalID: &propID,
		StorageRef:       ".ace/rules/db.md",
		ContentSHA256:    strings.Repeat("a", 64),
		Title:            "DB Rule",
		Content:          "Always check rows.Err()",
		CueOrPathsJSON:   `["internal/db/**"]`,
		AnchorTokensJSON: `["rows.Err"]`,
		CreatedEpoch:     10,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := store.UpsertKnowledgeItem(ctx, baseItem); err != nil {
		t.Fatalf("UpsertKnowledgeItem(ki-1): %v", err)
	}
	got, err := store.GetKnowledgeItem(ctx, "ki-1")
	if err != nil {
		t.Fatalf("GetKnowledgeItem(ki-1): %v", err)
	}
	if got.ID != "ki-1" || got.Status != "active" || got.Pinned || got.CreatedEpoch != 10 ||
		got.SourceProposalID == nil || *got.SourceProposalID != propID {
		t.Fatalf("GetKnowledgeItem mismatch: %+v", got)
	}
	rawJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(KnowledgeItem): %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawJSON, &rawMap); err != nil {
		t.Fatalf("json.Unmarshal(KnowledgeItem): %v", err)
	}
	if len(rawMap) != 27 {
		t.Fatalf("KnowledgeItem JSON field count = %d, want 27: %v", len(rawMap), rawMap)
	}

	if err := store.UpsertKnowledgeItem(ctx, KnowledgeItem{ID: "bad", Scope: "s", ItemKind: "bogus", Origin: "manual", ContentSHA256: "x"}); !errors.Is(err, ErrInvalidKnowledgeItem) {
		t.Fatalf("invalid item_kind err = %v, want ErrInvalidKnowledgeItem", err)
	}
	if _, err := store.GetKnowledgeItem(ctx, "no-such-ki"); !errors.Is(err, ErrKnowledgeItemNotFound) {
		t.Fatalf("missing GetKnowledgeItem err = %v, want ErrKnowledgeItemNotFound", err)
	}

	// 2. RecordKnowledgeItemUsage atomic updates (including simultaneous opportunity+hit).
	if err := store.RecordKnowledgeItemUsage(ctx, "ki-1", 12, true, true, false, false, false, now+1); err != nil {
		t.Fatalf("RecordKnowledgeItemUsage(opp miss): %v", err)
	}
	if err := store.RecordKnowledgeItemUsage(ctx, "ki-1", 15, true, true, true, true, false, now+2); err != nil {
		t.Fatalf("RecordKnowledgeItemUsage(opp+hit): %v", err)
	}
	afterUse, err := store.GetKnowledgeItem(ctx, "ki-1")
	if err != nil {
		t.Fatalf("GetKnowledgeItem after usage: %v", err)
	}
	if afterUse.InjectCount != 2 || afterUse.OpportunityCount != 2 || afterUse.HitCount != 1 ||
		afterUse.HelpfulCount != 1 || afterUse.HarmfulCount != 0 ||
		afterUse.LastInjectedEpoch != 15 || afterUse.LastHitEpoch != 15 || afterUse.LastHitOpportunity != 2 {
		t.Fatalf("usage fields mismatch: %+v", afterUse)
	}

	// 3. Pin, Archive, Restore lifecycle.
	if err := store.SetKnowledgeItemPinned(ctx, "ki-1", true, now+3); err != nil {
		t.Fatalf("SetKnowledgeItemPinned: %v", err)
	}
	if err := store.ArchiveKnowledgeItem(ctx, "ki-1", "stale_test", now+4); err != nil {
		t.Fatalf("ArchiveKnowledgeItem: %v", err)
	}
	archived, err := store.GetKnowledgeItem(ctx, "ki-1")
	if err != nil {
		t.Fatalf("GetKnowledgeItem archived: %v", err)
	}
	if archived.Status != "archived" || archived.ArchiveReason != "stale_test" || archived.ArchivedAt == nil || *archived.ArchivedAt != now+4 || !archived.Pinned {
		t.Fatalf("archived mismatch: %+v", archived)
	}
	if err := store.RestoreKnowledgeItem(ctx, "ki-1", 40, now+5); err != nil {
		t.Fatalf("RestoreKnowledgeItem: %v", err)
	}
	restored, err := store.GetKnowledgeItem(ctx, "ki-1")
	if err != nil {
		t.Fatalf("GetKnowledgeItem restored: %v", err)
	}
	if restored.Status != "active" || restored.ArchiveReason != "" || restored.ArchivedAt != nil ||
		restored.LastHitEpoch != 40 || restored.LastHitOpportunity != 2 || restored.HarmfulCount != 0 {
		t.Fatalf("restored mismatch: %+v", restored)
	}

	// 4. Stale detection exact boundaries across origins, pinning, path-gated vs always-on, and harmful circuit-breaker.
	seedItemInScope := func(scope string, it KnowledgeItem) {
		t.Helper()
		it.Scope = scope
		it.ContentSHA256 = strings.Repeat("b", 64)
		it.Content = "body"
		it.CreatedAt = now
		it.UpdatedAt = now
		if err := store.UpsertKnowledgeItem(ctx, it); err != nil {
			t.Fatalf("UpsertKnowledgeItem(%s): %v", it.ID, err)
		}
	}
	seedItem := func(it KnowledgeItem) {
		t.Helper()
		seedItemInScope("scope:stale", it)
	}

	// (c) Protected origins ('manual','config','human_approved') and pinned=1 MUST NEVER be returned as stale,
	// even when both idle far past idleEpochs AND net-harmful (harmful_count >= 3 && harmful_count > helpful_count).
	seedItem(KnowledgeItem{ID: "st-manual", ItemKind: "always_on_fact", Origin: "manual", CreatedEpoch: 1, HarmfulCount: 5, HelpfulCount: 0})
	seedItem(KnowledgeItem{ID: "st-config", ItemKind: "always_on_rule", Origin: "config", CreatedEpoch: 1, HarmfulCount: 5, HelpfulCount: 0})
	seedItem(KnowledgeItem{ID: "st-human", ItemKind: "path_gated_rule", Origin: "human_approved", OpportunityCount: 50, LastHitOpportunity: 0, HarmfulCount: 5, HelpfulCount: 0})
	seedItem(KnowledgeItem{ID: "st-pinned", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Pinned: true, CreatedEpoch: 1, HarmfulCount: 5, HelpfulCount: 0})
	seedItem(KnowledgeItem{ID: "st-arch", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "archived", CreatedEpoch: 1})

	// (a) path_gated_rule / path_gated_fact decay against (opportunity_count - last_hit_opportunity) >= idleEpochs, NOT raw curEpoch:
	// - Old CreatedEpoch/LastHitEpoch=1 at curEpoch=100 (raw delta=99 >= 10), but opp delta=9 < 10 => NOT stale.
	seedItem(KnowledgeItem{ID: "st-pgr-ok", ItemKind: "path_gated_rule", Origin: "auto_adjudicated", CreatedEpoch: 1, LastHitEpoch: 1, OpportunityCount: 19, LastHitOpportunity: 10})
	seedItem(KnowledgeItem{ID: "st-pgf-ok", ItemKind: "path_gated_fact", Origin: "auto_adjudicated", CreatedEpoch: 1, LastHitEpoch: 1, OpportunityCount: 9, LastHitOpportunity: 0})
	// - Fresh CreatedEpoch/LastHitEpoch=99 at curEpoch=100 (raw delta=1 < 10), but opp delta=10 >= 10 => STALE.
	seedItem(KnowledgeItem{ID: "st-pgr-stale", ItemKind: "path_gated_rule", Origin: "auto_adjudicated", CreatedEpoch: 99, LastHitEpoch: 99, OpportunityCount: 25, LastHitOpportunity: 15})
	seedItem(KnowledgeItem{ID: "st-pgf-stale", ItemKind: "path_gated_fact", Origin: "auto_adjudicated", CreatedEpoch: 99, LastHitEpoch: 99, OpportunityCount: 20, LastHitOpportunity: 10})

	// (b) always_on_fact / tool_macro decay against (curEpoch - max(created_epoch, last_hit_epoch)) >= idleEpochs:
	// - Both last_hit_epoch > created_epoch AND created_epoch > last_hit_epoch (never hit yet) branches.
	seedItem(KnowledgeItem{ID: "st-aof-ok-hit", ItemKind: "always_on_fact", Origin: "auto_adjudicated", CreatedEpoch: 1, LastHitEpoch: 91})
	seedItem(KnowledgeItem{ID: "st-aof-ok-created", ItemKind: "always_on_fact", Origin: "auto_adjudicated", CreatedEpoch: 91, LastHitEpoch: 0})
	seedItem(KnowledgeItem{ID: "st-aof-stale-created", ItemKind: "always_on_fact", Origin: "auto_adjudicated", CreatedEpoch: 90, LastHitEpoch: 0})
	seedItem(KnowledgeItem{ID: "st-tm-ok", ItemKind: "tool_macro", Origin: "auto_macro", CreatedEpoch: 1, LastHitEpoch: 91})
	seedItem(KnowledgeItem{ID: "st-tm-stale", ItemKind: "tool_macro", Origin: "auto_macro", CreatedEpoch: 1, LastHitEpoch: 90})

	// (d) Harmful circuit-breaker exact boundaries: harmful_count >= 3 && harmful_count > helpful_count.
	seedItem(KnowledgeItem{ID: "st-harm-below", ItemKind: "always_on_rule", Origin: "auto_adjudicated", CreatedEpoch: 99, HarmfulCount: 2, HelpfulCount: 0})
	seedItem(KnowledgeItem{ID: "st-harm-tie", ItemKind: "skill", Origin: "auto_adjudicated", CreatedEpoch: 99, HarmfulCount: 3, HelpfulCount: 3})
	seedItem(KnowledgeItem{ID: "st-harm-bad", ItemKind: "always_on_rule", Origin: "auto_adjudicated", CreatedEpoch: 99, HarmfulCount: 3, HelpfulCount: 2})

	stale, err := store.ListStaleKnowledgeItems(ctx, "scope:stale", 100, 10)
	if err != nil {
		t.Fatalf("ListStaleKnowledgeItems: %v", err)
	}
	gotIDs := make(map[string]bool, len(stale))
	for _, it := range stale {
		gotIDs[it.ID] = true
	}
	assertBoolSetEqual(t, "stale items (idle=10)", gotIDs, map[string]bool{
		"st-pgr-stale":         true,
		"st-pgf-stale":         true,
		"st-aof-stale-created": true,
		"st-tm-stale":          true,
		"st-harm-bad":          true,
	})

	// idleEpochs == 0 disables idle pruning but still catches net-harmful auto items; archiving clears circuit-breaker.
	harmOnly, err := store.ListStaleKnowledgeItems(ctx, "scope:stale", 100, 0)
	if err != nil {
		t.Fatalf("ListStaleKnowledgeItems(idle=0): %v", err)
	}
	if len(harmOnly) != 1 || harmOnly[0].ID != "st-harm-bad" {
		t.Fatalf("harmOnly = %+v, want [st-harm-bad]", harmOnly)
	}
	if err := store.ArchiveKnowledgeItem(ctx, harmOnly[0].ID, "harmful_circuit_breaker", now+10); err != nil {
		t.Fatalf("ArchiveKnowledgeItem(st-harm-bad): %v", err)
	}
	harmArchived, err := store.GetKnowledgeItem(ctx, "st-harm-bad")
	if err != nil || harmArchived.Status != "archived" || harmArchived.ArchiveReason != "harmful_circuit_breaker" {
		t.Fatalf("archived harmful item = (%+v, %v), want archived/harmful_circuit_breaker", harmArchived, err)
	}
	harmAfterArchive, err := store.ListStaleKnowledgeItems(ctx, "scope:stale", 100, 0)
	if err != nil || len(harmAfterArchive) != 0 {
		t.Fatalf("ListStaleKnowledgeItems after harmful archival = (%+v, %v), want empty", harmAfterArchive, err)
	}

	// Negative curEpoch must fail cleanly.
	if _, err := store.ListStaleKnowledgeItems(ctx, "scope:stale", -1, 10); !errors.Is(err, ErrInvalidKnowledgeItem) {
		t.Fatalf("ListStaleKnowledgeItems(curEpoch=-1) err = %v, want ErrInvalidKnowledgeItem", err)
	}

	// 5. PurgeExpiredArchivedKnowledgeItems deletes ONLY unpinned archived items past hardGCEpochs within target scope.
	seedItem(KnowledgeItem{ID: "gc-pin", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "archived", Pinned: true, CreatedEpoch: 1})
	seedItem(KnowledgeItem{ID: "gc-fresh", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "archived", CreatedEpoch: 50, LastInjectedEpoch: 81})
	seedItem(KnowledgeItem{ID: "gc-due", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "archived", CreatedEpoch: 50, LastHitEpoch: 80})
	seedItem(KnowledgeItem{ID: "gc-active-old", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "active", CreatedEpoch: 1})
	seedItemInScope("scope:other", KnowledgeItem{ID: "gc-other-scope", ItemKind: "always_on_fact", Origin: "auto_adjudicated", Status: "archived", CreatedEpoch: 1})

	purged0, err := store.PurgeExpiredArchivedKnowledgeItems(ctx, "scope:stale", 100, 0)
	if err != nil || purged0 != 0 {
		t.Fatalf("PurgeExpiredArchivedKnowledgeItems(disabled) = (%d, %v), want (0, nil)", purged0, err)
	}
	if _, err := store.PurgeExpiredArchivedKnowledgeItems(ctx, "scope:stale", -1, 20); !errors.Is(err, ErrInvalidKnowledgeItem) {
		t.Fatalf("PurgeExpiredArchivedKnowledgeItems(curEpoch=-1) err = %v, want ErrInvalidKnowledgeItem", err)
	}
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM knowledge_items WHERE id = 'gc-due';`); err == nil {
		t.Fatal("expected reader pool to reject DELETE on knowledge_items")
	}
	purged, err := store.PurgeExpiredArchivedKnowledgeItems(ctx, "scope:stale", 100, 20)
	if err != nil || purged != 2 { // st-arch (created=1) + gc-due (last_hit=80)
		t.Fatalf("PurgeExpiredArchivedKnowledgeItems = (%d, %v), want (2, nil)", purged, err)
	}
	for _, survivor := range []string{"gc-pin", "gc-fresh", "gc-active-old", "st-harm-bad", "gc-other-scope"} {
		if _, err := store.GetKnowledgeItem(ctx, survivor); err != nil {
			t.Fatalf("item %s should survive PurgeExpiredArchivedKnowledgeItems: %v", survivor, err)
		}
	}
	for _, gone := range []string{"st-arch", "gc-due"} {
		if _, err := store.GetKnowledgeItem(ctx, gone); !errors.Is(err, ErrKnowledgeItemNotFound) {
			t.Fatalf("%s should be purged, got err=%v", gone, err)
		}
	}

	// 6. FK semantics: deleting proposal sets source_proposal_id = NULL; deleting project cascades knowledge_items.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM knowledge_proposals WHERE id = ?;`, propID); err != nil {
		t.Fatalf("delete source proposal: %v", err)
	}
	afterPropDel, err := store.GetKnowledgeItem(ctx, "ki-1")
	if err != nil || afterPropDel.SourceProposalID != nil {
		t.Fatalf("after proposal delete: item=%+v err=%v, want SourceProposalID=nil", afterPropDel, err)
	}
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM projects WHERE id = 'p-ki';`); err != nil {
		t.Fatalf("delete project p-ki: %v", err)
	}
	if _, err := store.GetKnowledgeItem(ctx, "ki-1"); !errors.Is(err, ErrKnowledgeItemNotFound) {
		t.Fatalf("ki-1 should cascade delete with project, got err=%v", err)
	}
}

func TestV7ToolMacrosAndCommandLogMiningPrune(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "p-tm", "PTM")
	seedSession(t, store, "s-tm", strPtr("p-tm"), "macro session", "idle")

	// 1. ToolMacro upsert, get by ID/name, list, JSON tag count (19), run/pin/status, validation.
	m1 := ToolMacro{
		ID:                "tm-1",
		Scope:             "project:p-tm",
		ProjectID:         strPtr("p-tm"),
		Name:              "go_test_db",
		Description:       "Run DB unit tests",
		Runner:            "exec",
		ReadOnly:          true,
		ParamsSchemaJSON:  `[{"name":"pkg","type":"string"}]`,
		StepsJSON:         `[{"cmd":"go test ./internal/db"}]`,
		FingerprintSHA256: strings.Repeat("c", 64),
		CreatedEpoch:      5,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := store.UpsertToolMacro(ctx, m1); err != nil {
		t.Fatalf("UpsertToolMacro(tm-1): %v", err)
	}
	gotByID, err := store.GetToolMacroByID(ctx, "tm-1")
	if err != nil {
		t.Fatalf("GetToolMacroByID: %v", err)
	}
	gotByName, err := store.GetToolMacroByName(ctx, "project:p-tm", "go_test_db")
	if err != nil {
		t.Fatalf("GetToolMacroByName: %v", err)
	}
	if gotByID.ID != gotByName.ID || !gotByID.ReadOnly || gotByID.Status != "active" || gotByID.Pinned {
		t.Fatalf("macro lookup mismatch: byID=%+v byName=%+v", gotByID, gotByName)
	}
	rawMacroJSON, err := json.Marshal(gotByID)
	if err != nil {
		t.Fatalf("json.Marshal(ToolMacro): %v", err)
	}
	var macroMap map[string]any
	if err := json.Unmarshal(rawMacroJSON, &macroMap); err != nil {
		t.Fatalf("json.Unmarshal(ToolMacro): %v", err)
	}
	if len(macroMap) != 19 {
		t.Fatalf("ToolMacro JSON field count = %d, want 19: %v", len(macroMap), macroMap)
	}

	// Upsert conflict on (scope, name) with different ID updates in place and preserves stable id.
	m1Dup := m1
	m1Dup.ID = "tm-1-other"
	m1Dup.Description = "Run DB unit tests v2"
	m1Dup.UpdatedAt = now + 5
	if err := store.UpsertToolMacro(ctx, m1Dup); err != nil {
		t.Fatalf("UpsertToolMacro(conflict scope+name): %v", err)
	}
	afterConflict, err := store.GetToolMacroByName(ctx, "project:p-tm", "go_test_db")
	if err != nil || afterConflict.ID != "tm-1" || afterConflict.Description != "Run DB unit tests v2" {
		t.Fatalf("after (scope,name) conflict upsert: macro=%+v err=%v", afterConflict, err)
	}

	// Run counters, pin, status archive & restore.
	if err := store.RecordToolMacroRun(ctx, "tm-1", 12, true, now+10); err != nil {
		t.Fatalf("RecordToolMacroRun(ok): %v", err)
	}
	if err := store.RecordToolMacroRun(ctx, "tm-1", 14, false, now+11); err != nil {
		t.Fatalf("RecordToolMacroRun(fail): %v", err)
	}
	if err := store.SetToolMacroPinned(ctx, "tm-1", true, now+12); err != nil {
		t.Fatalf("SetToolMacroPinned: %v", err)
	}
	if err := store.SetToolMacroStatus(ctx, "tm-1", "archived", 15, now+13); err != nil {
		t.Fatalf("SetToolMacroStatus(archived): %v", err)
	}
	archM, err := store.GetToolMacroByID(ctx, "tm-1")
	if err != nil || archM.Status != "archived" || !archM.Pinned || archM.RunCount != 2 || archM.SuccessCount != 1 || archM.FailCount != 1 || archM.LastUsedEpoch != 14 {
		t.Fatalf("archived macro mismatch: %+v err=%v", archM, err)
	}
	if err := store.SetToolMacroStatus(ctx, "tm-1", "active", 30, now+14); err != nil {
		t.Fatalf("SetToolMacroStatus(active): %v", err)
	}
	restoredM, err := store.GetToolMacroByID(ctx, "tm-1")
	if err != nil || restoredM.Status != "active" || restoredM.LastUsedEpoch != 30 {
		t.Fatalf("restored macro mismatch: %+v err=%v", restoredM, err)
	}
	listedM, err := store.ListToolMacros(ctx, "project:p-tm", "active")
	if err != nil || len(listedM) != 1 || listedM[0].ID != "tm-1" {
		t.Fatalf("ListToolMacros = (%+v, %v), want [tm-1]", listedM, err)
	}

	// Validation & missing errors.
	if err := store.UpsertToolMacro(ctx, ToolMacro{ID: "bad", Scope: "s", Name: "n", Runner: "bogus", StepsJSON: "[]", FingerprintSHA256: "f"}); !errors.Is(err, ErrInvalidToolMacro) {
		t.Fatalf("invalid runner err = %v, want ErrInvalidToolMacro", err)
	}
	if _, err := store.GetToolMacroByID(ctx, "missing-tm"); !errors.Is(err, ErrToolMacroNotFound) {
		t.Fatalf("missing macro err = %v, want ErrToolMacroNotFound", err)
	}
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM tool_macros;`); err == nil {
		t.Fatal("expected reader pool to reject DELETE on tool_macros")
	}

	// 2. ToolCommandLog: append across interactive + flow sessions, survives BOTH DeleteSession AND
	// PurgeExpiredFlowSessions (no FK to sessions!), list unmined, mark mined & prune by age and row cap.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, title, status, created_at, finished_at)
		VALUES ('run-tm-done', 'p-tm', 'macro flow run', 'done', ?, ?);`,
		now-FlowSessionRetentionSec-100, now-FlowSessionRetentionSec-50,
	); err != nil {
		t.Fatalf("seed flow_run for flow session cleanup: %v", err)
	}
	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "s-tm-flow",
		PrimaryProjectID:  strPtr("p-tm"),
		ActiveFlowRunID:   strPtr("run-tm-done"),
		FlowNodeID:        strPtr("node-tm-done"),
		Title:             "expired flow worker",
		Source:            "flow",
		WorktreePath:      filepath.Join(t.TempDir(), "wt-flow"),
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         now - FlowSessionRetentionSec - 10,
	}); err != nil {
		t.Fatalf("InsertSession(s-tm-flow): %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, title, worker_session_id, status, updated_at)
		VALUES ('node-tm-done', 'run-tm-done', 'n1', 's-tm-flow', 'done', ?);`,
		now-FlowSessionRetentionSec-50,
	); err != nil {
		t.Fatalf("seed flow_node for flow session cleanup: %v", err)
	}

	for i := range 6 {
		sessID := "s-tm"
		runner := "shell"
		if i >= 3 {
			sessID = "s-tm-flow"
			runner = "exec"
		}
		entry := ToolCommandLogEntry{
			SessionID:    sessID,
			ProjectID:    strPtr("p-tm"),
			TurnSeq:      i + 1,
			Runner:       runner,
			CommandText:  fmt.Sprintf("go test ./pkg/%d", i),
			StructuralFP: "fp-go-test",
			IsError:      i == 5,
			CreatedAt:    now + int64(i*100),
		}
		if err := store.AppendToolCommandLog(ctx, entry); err != nil {
			t.Fatalf("AppendToolCommandLog(%d): %v", i, err)
		}
	}
	if err := store.AppendToolCommandLog(ctx, ToolCommandLogEntry{SessionID: "", Runner: "shell", CommandText: "ls", StructuralFP: "fp"}); !errors.Is(err, ErrInvalidToolCommandLog) {
		t.Fatalf("empty session_id err = %v, want ErrInvalidToolCommandLog", err)
	}

	// Delete interactive session via DeleteSession AND purge expired flow session via PurgeExpiredFlowSessions.
	if err := store.DeleteSession(ctx, "s-tm"); err != nil {
		t.Fatalf("DeleteSession(s-tm): %v", err)
	}
	purgedFlowSess, err := store.PurgeExpiredFlowSessions(ctx, now, FlowSessionRetentionSec)
	if err != nil || len(purgedFlowSess) != 1 || purgedFlowSess[0].ID != "s-tm-flow" {
		t.Fatalf("PurgeExpiredFlowSessions = (%+v, %v), want [s-tm-flow]", purgedFlowSess, err)
	}
	var remainingSessions int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id IN ('s-tm', 's-tm-flow');`).Scan(&remainingSessions); err != nil {
		t.Fatalf("count deleted sessions: %v", err)
	}
	if remainingSessions != 0 {
		t.Fatalf("remaining deleted sessions = %d, want 0", remainingSessions)
	}

	// All 6 tool_command_log entries from both deleted sessions must survive intact for ListUnminedToolCommands.
	unmined, err := store.ListUnminedToolCommands(ctx, "p-tm", 20)
	if err != nil || len(unmined) != 6 {
		t.Fatalf("ListUnminedToolCommands after session cleanup = (len=%d, err=%v), want 6", len(unmined), err)
	}
	if unmined[0].SessionID != "s-tm" || unmined[3].SessionID != "s-tm-flow" || unmined[5].SessionID != "s-tm-flow" {
		t.Fatalf("tool_command_log session_ids disturbed after session cleanup: %+v", unmined)
	}
	rawLogJSON, err := json.Marshal(unmined[0])
	if err != nil {
		t.Fatalf("json.Marshal(ToolCommandLogEntry): %v", err)
	}
	var logMap map[string]any
	if err := json.Unmarshal(rawLogJSON, &logMap); err != nil {
		t.Fatalf("json.Unmarshal(ToolCommandLogEntry): %v", err)
	}
	if len(logMap) != 10 {
		t.Fatalf("ToolCommandLogEntry JSON field count = %d, want 10: %v", len(logMap), logMap)
	}

	// Step A: Mark rows 0 and 1 mined WITHOUT age/row pruning -> 0 rows deleted, only rows 2..5 remain unmined.
	if err := store.MarkToolCommandsMinedAndPrune(ctx, []int64{unmined[0].ID, unmined[1].ID}, now+600, 0, 0); err != nil {
		t.Fatalf("MarkToolCommandsMinedAndPrune(mark only): %v", err)
	}
	var totalLogs int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&totalLogs); err != nil {
		t.Fatalf("count tool_command_log after mark: %v", err)
	}
	if totalLogs != 6 {
		t.Fatalf("total tool_command_log after mark-only = %d, want 6", totalLogs)
	}
	unminedAfterMark, err := store.ListUnminedToolCommands(ctx, "p-tm", 20)
	if err != nil || len(unminedAfterMark) != 4 || unminedAfterMark[0].ID != unmined[2].ID || unminedAfterMark[3].ID != unmined[5].ID {
		t.Fatalf("unminedAfterMark = (%+v, %v), want 4 entries [id=%d..%d]", unminedAfterMark, err, unmined[2].ID, unmined[5].ID)
	}

	// Step B: Age prune only (cutoff = now+600 - 500 = now+100 => deletes created_at <= now+100: rows 0 & 1; keeps row 2 at now+200..row 5 at now+500).
	if err := store.MarkToolCommandsMinedAndPrune(ctx, nil, now+600, 500, 0); err != nil {
		t.Fatalf("MarkToolCommandsMinedAndPrune(age prune): %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&totalLogs); err != nil {
		t.Fatalf("count tool_command_log after age prune: %v", err)
	}
	if totalLogs != 4 {
		t.Fatalf("total tool_command_log after age prune = %d, want 4", totalLogs)
	}

	// Step C: Mark row 2 mined and apply row cap maxRows=3 -> keeps newest 3 rows (3, 4, 5).
	if err := store.MarkToolCommandsMinedAndPrune(ctx, []int64{unmined[2].ID}, now+650, 0, 3); err != nil {
		t.Fatalf("MarkToolCommandsMinedAndPrune(row cap): %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&totalLogs); err != nil {
		t.Fatalf("count tool_command_log after row cap: %v", err)
	}
	if totalLogs != 3 {
		t.Fatalf("total tool_command_log after row cap = %d, want 3", totalLogs)
	}
	remainingUnmined, err := store.ListUnminedToolCommands(ctx, "p-tm", 20)
	if err != nil || len(remainingUnmined) != 3 || remainingUnmined[0].ID != unmined[3].ID || remainingUnmined[2].ID != unmined[5].ID {
		t.Fatalf("remainingUnmined = (%+v, %v), want [id=%d..%d]", remainingUnmined, err, unmined[3].ID, unmined[5].ID)
	}

	// Reader pool must reject mutations on tool_command_log with 0 rows affected.
	if _, err := store.Reader().ExecContext(ctx, `DELETE FROM tool_command_log;`); err == nil {
		t.Fatal("expected reader pool to reject DELETE on tool_command_log")
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&totalLogs); err != nil {
		t.Fatalf("recount tool_command_log after reader rejection: %v", err)
	}
	if totalLogs != 3 {
		t.Fatalf("tool_command_log mutated after reader rejection: got %d, want 3", totalLogs)
	}

	// Deleting project cascades tool_macros and tool_command_log.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM projects WHERE id = 'p-tm';`); err != nil {
		t.Fatalf("delete project p-tm: %v", err)
	}
	var remMacros, remCmds int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_macros;`).Scan(&remMacros); err != nil {
		t.Fatalf("count tool_macros after project delete: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&remCmds); err != nil {
		t.Fatalf("count tool_command_log after project delete: %v", err)
	}
	if remMacros != 0 || remCmds != 0 {
		t.Fatalf("after project delete: tool_macros=%d tool_command_log=%d, want 0, 0", remMacros, remCmds)
	}
}

func TestCountExecutedFlowNodesTriModal(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "p-cnt", "PCNT")
	for _, runID := range []string{"run-mix", "run-other", "run-zero", "run-empty"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, primary_project_id, title, status, created_at)
			VALUES (?, 'p-cnt', ?, 'done', ?);`, runID, runID, now); err != nil {
			t.Fatalf("seed flow_run %s: %v", runID, err)
		}
	}

	seedNode := func(id, runID, status string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_nodes(id, run_id, title, status, updated_at)
			VALUES (?, ?, ?, ?, ?);`, id, runID, id, status, now); err != nil {
			t.Fatalf("seed flow_node %s: %v", id, err)
		}
	}

	// Normal mode: run-mix has all 7 node statuses; ONLY done/failed/infra_error count (2 + 1 + 1 = 4).
	seedNode("n-done-1", "run-mix", "done")
	seedNode("n-done-2", "run-mix", "done")
	seedNode("n-fail-1", "run-mix", "failed")
	seedNode("n-infra-1", "run-mix", "infra_error")
	seedNode("n-queued-1", "run-mix", "queued")
	seedNode("n-running-1", "run-mix", "running")
	seedNode("n-skipped-1", "run-mix", "skipped")
	seedNode("n-canceled-1", "run-mix", "canceled")

	// Separate run with executed nodes must not bleed into run-mix.
	seedNode("o-done-1", "run-other", "done")
	seedNode("o-done-2", "run-other", "done")
	seedNode("o-fail-1", "run-other", "failed")

	// Zero-executed run with only non-executed statuses.
	seedNode("z-queued", "run-zero", "queued")
	seedNode("z-running", "run-zero", "running")
	seedNode("z-skipped", "run-zero", "skipped")
	seedNode("z-canceled", "run-zero", "canceled")

	gotMix, err := store.CountExecutedFlowNodes(ctx, "run-mix")
	if err != nil || gotMix != 4 {
		t.Fatalf("CountExecutedFlowNodes(run-mix) = (%d, %v), want (4, nil)", gotMix, err)
	}
	gotTrimmed, err := store.CountExecutedFlowNodes(ctx, "  run-mix \t")
	if err != nil || gotTrimmed != 4 {
		t.Fatalf("CountExecutedFlowNodes(trimmed run-mix) = (%d, %v), want (4, nil)", gotTrimmed, err)
	}
	gotOther, err := store.CountExecutedFlowNodes(ctx, "run-other")
	if err != nil || gotOther != 3 {
		t.Fatalf("CountExecutedFlowNodes(run-other) = (%d, %v), want (3, nil)", gotOther, err)
	}
	gotZero, err := store.CountExecutedFlowNodes(ctx, "run-zero")
	if err != nil || gotZero != 0 {
		t.Fatalf("CountExecutedFlowNodes(run-zero) = (%d, %v), want (0, nil)", gotZero, err)
	}
	gotEmpty, err := store.CountExecutedFlowNodes(ctx, "run-empty")
	if err != nil || gotEmpty != 0 {
		t.Fatalf("CountExecutedFlowNodes(run-empty) = (%d, %v), want (0, nil)", gotEmpty, err)
	}

	// Boundary mode: non-existent runID returns (0, nil).
	gotMissing, err := store.CountExecutedFlowNodes(ctx, "run-does-not-exist")
	if err != nil || gotMissing != 0 {
		t.Fatalf("CountExecutedFlowNodes(missing) = (%d, %v), want (0, nil)", gotMissing, err)
	}

	// Error modes: empty/whitespace runID returns ErrFlowRunNotFound; canceled context fails cleanly.
	for _, badID := range []string{"", "   ", "\t\n"} {
		c, cerr := store.CountExecutedFlowNodes(ctx, badID)
		if !errors.Is(cerr, ErrFlowRunNotFound) || c != 0 {
			t.Fatalf("CountExecutedFlowNodes(%q) = (%d, %v), want (0, ErrFlowRunNotFound)", badID, c, cerr)
		}
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if c, cerr := store.CountExecutedFlowNodes(canceledCtx, "run-mix"); !errors.Is(cerr, context.Canceled) || c != 0 {
		t.Fatalf("CountExecutedFlowNodes(canceled ctx) = (%d, %v), want (0, context.Canceled)", c, cerr)
	}
}

func TestMigrationV8SwarmQuotaAndBlobGC(t *testing.T) {
	v8Tables := []string{"quota_usage_hourly", "swarm_runs", "swarm_members", "swarm_entries"}
	v8Indexes := []string{
		"idx_quota_usage_hourly_hour",
		"idx_swarm_runs_origin_status",
		"idx_swarm_runs_status_created",
		"idx_swarm_members_run_status",
		"idx_swarm_entries_run_seq",
	}
	v8FlowNodeCols := []string{
		"engine_id",
		"model_id",
		"effort",
		"fallback_engine_id",
		"fallback_model_id",
		"fallback_effort",
	}

	t.Run("fresh_open_v8", func(t *testing.T) {
		store, _, clk := openTestStore(t)
		ctx := context.Background()

		if CurrentSchemaVersion < 9 {
			t.Fatalf("CurrentSchemaVersion = %d, want >= 9", CurrentSchemaVersion)
		}

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			t.Fatalf("writer foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			t.Fatalf("reader foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			t.Fatalf("reader query_only: %v", err)
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			t.Fatalf("pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			t.Fatalf("query schema_migrations: %v", err)
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			t.Fatalf("schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var v8AppliedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 8;`).Scan(&v8AppliedAt); err != nil {
			t.Fatalf("query v8 applied_at: %v", err)
		}
		if v8AppliedAt != clk.Now().Unix() {
			t.Fatalf("v8 applied_at = %d, want %d", v8AppliedAt, clk.Now().Unix())
		}

		for _, tbl := range v8Tables {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?;`, tbl).Scan(&c); err != nil {
				t.Fatalf("check table %s: %v", tbl, err)
			}
			if c != 1 {
				t.Fatalf("table %s count = %d, want 1", tbl, c)
			}
		}
		for _, idx := range v8Indexes {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?;`, idx).Scan(&c); err != nil {
				t.Fatalf("check index %s: %v", idx, err)
			}
			if c != 1 {
				t.Fatalf("index %s count = %d, want 1", idx, c)
			}
		}
		for _, col := range v8FlowNodeCols {
			info, found, err := queryTableColumnInfo(ctx, store.Reader(), "flow_nodes", col)
			if err != nil {
				t.Fatalf("queryTableColumnInfo(flow_nodes.%s): %v", col, err)
			}
			if !found || info.colType != "TEXT" || info.notNull != 1 || !info.defaultVal.Valid || info.defaultVal.String != "''" {
				t.Fatalf("flow_nodes.%s = (found=%v, %+v), want TEXT NOT NULL DEFAULT ''", col, found, info)
			}
		}

		// CHECK constraints must reject invalid swarm enum values with 0 mutations.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_runs(id, kind, title, goal, status, created_at)
			VALUES ('sr-bad-kind', 'invalid', 't', 'g', 'queued', 1);`); err == nil {
			t.Fatal("expected CHECK constraint to reject invalid swarm_runs.kind")
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_runs(id, kind, title, goal, status, created_at)
			VALUES ('sr-bad-status', 'review', 't', 'g', 'bogus', 1);`); err == nil {
			t.Fatal("expected CHECK constraint to reject invalid swarm_runs.status")
		}
		var runCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_runs;`).Scan(&runCount); err != nil {
			t.Fatalf("count swarm_runs after CHECK rejects: %v", err)
		}
		if runCount != 0 {
			t.Fatalf("swarm_runs count after CHECK rejects = %d, want 0", runCount)
		}
	})

	t.Run("upgrade_v7_to_v8_idempotent", func(t *testing.T) {
		ctx := context.Background()
		tmp := isolateTestXDGEnv(t)
		dbPath := filepath.Join(tmp, "legacy-v7.db")

		rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
		if err != nil {
			t.Fatalf("sql.Open v7 fixture: %v", err)
		}
		for _, ddl := range []string{
			`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`,
			schemaV1SQL,
			schemaV3KnowledgeProposalsSQL,
			schemaV4AppSettingsSQL,
			schemaV6ProjectsDefaultLinksSQL,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_by TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_at INTEGER;`,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudication_json TEXT NOT NULL DEFAULT '{}';`,
			schemaV7LearningLoopSQL,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (1,1700000000),(2,1700000001),(3,1700000002),(4,1700000003),(5,1700000004),(6,1700000005),(7,1700000006);`,
			`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at) VALUES ('p-v7', 'PV7', 'app', 'V7 Proj', '/tmp/v7', 'blue', 1700000000);`,
			`INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('run-v7', 'p-v7', 'Legacy V7 Flow', 'done', 1700000010);`,
			`INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES ('node-v7-1', 'run-v7', 'Legacy Node', 'done', 1700000015);`,
		} {
			if _, execErr := rawDB.ExecContext(ctx, ddl); execErr != nil {
				cerr := rawDB.Close()
				t.Fatalf("seed v7 DDL failed: %v", errors.Join(execErr, cerr))
			}
		}
		for _, col := range v8FlowNodeCols {
			_, foundPre, colErr := queryTableColumnInfo(ctx, rawDB, "flow_nodes", col)
			if colErr != nil {
				cerr := rawDB.Close()
				t.Fatalf("pre-v8 queryTableColumnInfo(%s): %v", col, errors.Join(colErr, cerr))
			}
			if foundPre {
				cerr := rawDB.Close()
				t.Fatalf("expected v7 fixture to lack flow_nodes.%s before upgrade (close err=%v)", col, cerr)
			}
		}
		for _, tbl := range v8Tables {
			var c int
			if qerr := rawDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?;`, tbl).Scan(&c); qerr != nil {
				cerr := rawDB.Close()
				t.Fatalf("pre-v8 check table %s: %v", tbl, errors.Join(qerr, cerr))
			}
			if c != 0 {
				cerr := rawDB.Close()
				t.Fatalf("expected v7 fixture to lack table %s before upgrade, got count=%d (close err=%v)", tbl, c, cerr)
			}
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}

		blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		clk1 := config.NewFakeClock(time.Unix(1700008000, 0))
		store, err := Open(ctx, dbPath, blobStore, WithClock(clk1))
		if err != nil {
			t.Fatalf("db.Open (v7 -> v8): %v", err)
		}

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("writer foreign_keys after v8: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			cerr := store.Close()
			t.Fatalf("reader foreign_keys after v8: %v", errors.Join(err, cerr))
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			cerr := store.Close()
			t.Fatalf("reader query_only after v8: %v", errors.Join(err, cerr))
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			cerr := store.Close()
			t.Fatalf("pragmas after v8: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1 (close err=%v)", writerFK, readerFK, readerQO, cerr)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			cerr := store.Close()
			t.Fatalf("query schema_migrations after v8: %v", errors.Join(err, cerr))
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			cerr := store.Close()
			t.Fatalf("post-v8 schema_migrations = (max=%d, count=%d), want (%d, %d) (close err=%v)",
				maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion, cerr)
		}

		var (
			runID, title, status                             string
			engID, modID, effort, fbEngID, fbModID, fbEffort string
			updatedAt                                        int64
		)
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT run_id, title, status, updated_at, engine_id, model_id, effort, fallback_engine_id, fallback_model_id, fallback_effort
			FROM flow_nodes WHERE id = 'node-v7-1';`).Scan(
			&runID, &title, &status, &updatedAt,
			&engID, &modID, &effort, &fbEngID, &fbModID, &fbEffort,
		); err != nil {
			cerr := store.Close()
			t.Fatalf("query migrated node-v7-1: %v", errors.Join(err, cerr))
		}
		if runID != "run-v7" || title != "Legacy Node" || status != "done" || updatedAt != 1700000015 ||
			engID != "" || modID != "" || effort != "" || fbEngID != "" || fbModID != "" || fbEffort != "" {
			cerr := store.Close()
			t.Fatalf("migrated node-v7-1 mismatch: run=%q title=%q status=%q updated=%d cols=(%q,%q,%q,%q,%q,%q) (close err=%v)",
				runID, title, status, updatedAt, engID, modID, effort, fbEngID, fbModID, fbEffort, cerr)
		}

		// Populate v8 columns and tables, remove version 8 marker, and reopen to verify idempotency.
		if _, err := store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET engine_id = 'eng-1', model_id = 'mod-1', effort = 'high',
			    fallback_engine_id = 'eng-2', fallback_model_id = 'mod-2', fallback_effort = 'medium'
			WHERE id = 'node-v7-1';`); err != nil {
			cerr := store.Close()
			t.Fatalf("update node-v7-1 v8 cols: %v", errors.Join(err, cerr))
		}
		if err := store.AddQuotaUsageHourly(ctx, "idem-bucket", 1700006400, QuotaUsageTotals{Requests: 3, OutputTokens: 120, EstimatedUSD: 0.25}, 1700008010); err != nil {
			cerr := store.Close()
			t.Fatalf("AddQuotaUsageHourly before idempotent reopen: %v", errors.Join(err, cerr))
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_runs(id, primary_project_id, kind, title, goal, status, created_at)
			VALUES ('sr-idem', 'p-v7', 'review', 'Idem Swarm', 'Verify idempotency', 'done', 1700008015);`); err != nil {
			cerr := store.Close()
			t.Fatalf("seed swarm_runs before idempotent reopen: %v", errors.Join(err, cerr))
		}
		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 8;`); err != nil {
			cerr := store.Close()
			t.Fatalf("delete v8 marker: %v", errors.Join(err, cerr))
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close store before v8 idempotent reopen: %v", err)
		}

		clk2 := config.NewFakeClock(time.Unix(1700008500, 0))
		reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk2))
		if err != nil {
			t.Fatalf("db.Open idempotent v8 reopen: %v", err)
		}
		t.Cleanup(func() {
			if cerr := reopened.Close(); cerr != nil {
				t.Errorf("close reopened v8 store: %v", cerr)
			}
		})

		var v8ReappliedAt int64
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 8;`).Scan(&v8ReappliedAt); err != nil {
			t.Fatalf("query reapplied v8 marker: %v", err)
		}
		if v8ReappliedAt != 1700008500 {
			t.Fatalf("reapplied v8 applied_at = %d, want 1700008500", v8ReappliedAt)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `
			SELECT engine_id, model_id, effort, fallback_engine_id, fallback_model_id, fallback_effort
			FROM flow_nodes WHERE id = 'node-v7-1';`).Scan(
			&engID, &modID, &effort, &fbEngID, &fbModID, &fbEffort,
		); err != nil {
			t.Fatalf("query node-v7-1 after idempotent reopen: %v", err)
		}
		if engID != "eng-1" || modID != "mod-1" || effort != "high" ||
			fbEngID != "eng-2" || fbModID != "mod-2" || fbEffort != "medium" {
			t.Fatalf("node-v7-1 v8 cols lost after idempotent reopen: (%q,%q,%q,%q,%q,%q)",
				engID, modID, effort, fbEngID, fbModID, fbEffort)
		}
		gotQuota, err := reopened.QueryQuotaUsageWindow(ctx, "idem-bucket", 1700006400, 1700010000)
		if err != nil {
			t.Fatalf("QueryQuotaUsageWindow after idempotent reopen: %v", err)
		}
		if gotQuota.Requests != 3 || gotQuota.OutputTokens != 120 || gotQuota.EstimatedUSD != 0.25 {
			t.Fatalf("quota data lost after idempotent reopen: %+v", gotQuota)
		}
		var srTitle string
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT title FROM swarm_runs WHERE id = 'sr-idem';`).Scan(&srTitle); err != nil {
			t.Fatalf("query sr-idem after idempotent reopen: %v", err)
		}
		if srTitle != "Idem Swarm" {
			t.Fatalf("sr-idem title = %q, want %q", srTitle, "Idem Swarm")
		}
	})

	t.Run("hourly_quota_accumulate_query_and_prune", func(t *testing.T) {
		store, _, clk := openTestStore(t)
		ctx := context.Background()

		// Error modes: empty/whitespace bucket rejected with 0 mutations; reader pool rejects writes.
		for _, badBucket := range []string{"", "   ", "\t\n"} {
			if err := store.AddQuotaUsageHourly(ctx, badBucket, 1700000400, QuotaUsageTotals{Requests: 1}, 1700000401); err == nil {
				t.Fatalf("AddQuotaUsageHourly(%q) = nil, want error", badBucket)
			}
			if _, err := store.QueryQuotaUsageWindow(ctx, badBucket, 1700000400, 1700004000); err == nil {
				t.Fatalf("QueryQuotaUsageWindow(%q) = nil, want error", badBucket)
			}
		}
		if _, err := store.Reader().ExecContext(ctx, `
			INSERT INTO quota_usage_hourly(bucket, hour_unix, updated_at) VALUES ('ro-fail', 1700000400, 1700000400);`); err == nil {
			t.Fatal("expected reader pool to reject INSERT into quota_usage_hourly")
		}
		var initRows int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_usage_hourly;`).Scan(&initRows); err != nil {
			t.Fatalf("count quota_usage_hourly after rejections: %v", err)
		}
		if initRows != 0 {
			t.Fatalf("quota_usage_hourly rows after rejections = %d, want 0", initRows)
		}

		const (
			h0 = int64(1700000400)
			h1 = h0 + 3600
			h2 = h0 + 7200
			h3 = h0 + 10800
		)

		// Seed h0 (uses clock fallback nowUnix=0), h1 (two sequential calls accumulating same bucket/hour),
		// h2 (8 concurrent goroutines accumulating atomically), h3 (upper boundary), and bucket-b (isolation).
		if err := store.AddQuotaUsageHourly(ctx, "bucket-a", h0, QuotaUsageTotals{
			Requests: 1, UncachedInputTokens: 100, CachedInputTokens: 20, OutputTokens: 30, ReasoningTokens: 5, EstimatedUSD: 0.0625,
		}, 0); err != nil {
			t.Fatalf("AddQuotaUsageHourly(bucket-a, h0): %v", err)
		}
		var h0UpdatedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT updated_at FROM quota_usage_hourly WHERE bucket = 'bucket-a' AND hour_unix = ?;`, h0).Scan(&h0UpdatedAt); err != nil {
			t.Fatalf("query h0 updated_at: %v", err)
		}
		if h0UpdatedAt != clk.Now().Unix() {
			t.Fatalf("h0 updated_at = %d, want fake clock %d", h0UpdatedAt, clk.Now().Unix())
		}

		if err := store.AddQuotaUsageHourly(ctx, "bucket-a", h1, QuotaUsageTotals{
			Requests: 2, UncachedInputTokens: 1000, CachedInputTokens: 200, OutputTokens: 300, ReasoningTokens: 50, EstimatedUSD: 0.25,
		}, h1+10); err != nil {
			t.Fatalf("AddQuotaUsageHourly(bucket-a, h1 #1): %v", err)
		}
		if err := store.AddQuotaUsageHourly(ctx, "  bucket-a ", h1, QuotaUsageTotals{
			Requests: 5, UncachedInputTokens: 400, CachedInputTokens: 800, OutputTokens: 150, ReasoningTokens: 25, EstimatedUSD: 0.5,
		}, h1+20); err != nil {
			t.Fatalf("AddQuotaUsageHourly(bucket-a, h1 #2): %v", err)
		}

		const workers = 8
		startCh := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				errCh <- store.AddQuotaUsageHourly(ctx, "bucket-a", h2, QuotaUsageTotals{
					Requests: 1, UncachedInputTokens: 50, CachedInputTokens: 10, OutputTokens: 25, ReasoningTokens: 5, EstimatedUSD: 0.125,
				}, h2+int64(idx+1))
			}(i)
		}
		close(startCh)
		wg.Wait()
		close(errCh)
		for aerr := range errCh {
			if aerr != nil {
				t.Fatalf("concurrent AddQuotaUsageHourly(bucket-a, h2): %v", aerr)
			}
		}

		if err := store.AddQuotaUsageHourly(ctx, "bucket-a", h3, QuotaUsageTotals{
			Requests: 9, UncachedInputTokens: 900, CachedInputTokens: 90, OutputTokens: 90, ReasoningTokens: 9, EstimatedUSD: 2.0,
		}, h3+5); err != nil {
			t.Fatalf("AddQuotaUsageHourly(bucket-a, h3): %v", err)
		}
		if err := store.AddQuotaUsageHourly(ctx, "bucket-b", h1, QuotaUsageTotals{
			Requests: 4, UncachedInputTokens: 4000, CachedInputTokens: 0, OutputTokens: 500, ReasoningTokens: 0, EstimatedUSD: 4.0,
		}, h1+30); err != nil {
			t.Fatalf("AddQuotaUsageHourly(bucket-b, h1): %v", err)
		}

		// Verify half-open [h1, h3) sums h1 (accumulated) + h2 (concurrent) ONLY (excludes h0, h3, bucket-b).
		gotMid, err := store.QueryQuotaUsageWindow(ctx, "bucket-a", h1, h3)
		if err != nil {
			t.Fatalf("QueryQuotaUsageWindow([h1, h3)): %v", err)
		}
		wantMid := QuotaUsageTotals{
			Requests:            2 + 5 + workers,
			UncachedInputTokens: 1000 + 400 + workers*50,
			CachedInputTokens:   200 + 800 + workers*10,
			OutputTokens:        300 + 150 + workers*25,
			ReasoningTokens:     50 + 25 + workers*5,
			EstimatedUSD:        0.25 + 0.5 + float64(workers)*0.125,
		}
		if gotMid != wantMid {
			t.Fatalf("QueryQuotaUsageWindow(bucket-a, [h1,h3)) = %+v, want %+v", gotMid, wantMid)
		}

		// Verify single-hour [h1, h2), empty [h1, h1), inverted [h3, h1), and bucket-b isolation.
		gotH1, err := store.QueryQuotaUsageWindow(ctx, "bucket-a", h1, h2)
		if err != nil {
			t.Fatalf("QueryQuotaUsageWindow([h1, h2)): %v", err)
		}
		wantH1 := QuotaUsageTotals{Requests: 7, UncachedInputTokens: 1400, CachedInputTokens: 1000, OutputTokens: 450, ReasoningTokens: 75, EstimatedUSD: 0.75}
		if gotH1 != wantH1 {
			t.Fatalf("QueryQuotaUsageWindow(bucket-a, [h1,h2)) = %+v, want %+v", gotH1, wantH1)
		}
		gotEmpty, err := store.QueryQuotaUsageWindow(ctx, "bucket-a", h1, h1)
		if err != nil || gotEmpty != (QuotaUsageTotals{}) {
			t.Fatalf("QueryQuotaUsageWindow([h1,h1)) = (%+v, %v), want zero", gotEmpty, err)
		}
		gotInverted, err := store.QueryQuotaUsageWindow(ctx, "bucket-a", h3, h1)
		if err != nil || gotInverted != (QuotaUsageTotals{}) {
			t.Fatalf("QueryQuotaUsageWindow([h3,h1)) = (%+v, %v), want zero", gotInverted, err)
		}
		gotB, err := store.QueryQuotaUsageWindow(ctx, "bucket-b", h0, h3+1)
		if err != nil {
			t.Fatalf("QueryQuotaUsageWindow(bucket-b): %v", err)
		}
		wantB := QuotaUsageTotals{Requests: 4, UncachedInputTokens: 4000, OutputTokens: 500, EstimatedUSD: 4.0}
		if gotB != wantB {
			t.Fatalf("QueryQuotaUsageWindow(bucket-b) = %+v, want %+v", gotB, wantB)
		}

		// Prune strictly older than cutoff: cutoff=h0 deletes 0; cutoff=h1 deletes ONLY h0 (keeps h1!).
		pruned0, err := store.PruneQuotaUsageHourly(ctx, h0)
		if err != nil || pruned0 != 0 {
			t.Fatalf("PruneQuotaUsageHourly(h0) = (%d, %v), want (0, nil)", pruned0, err)
		}
		pruned1, err := store.PruneQuotaUsageHourly(ctx, h1)
		if err != nil || pruned1 != 1 {
			t.Fatalf("PruneQuotaUsageHourly(h1) = (%d, %v), want (1, nil)", pruned1, err)
		}
		gotAfterPrune1, err := store.QueryQuotaUsageWindow(ctx, "bucket-a", h0, h3+1)
		if err != nil {
			t.Fatalf("QueryQuotaUsageWindow after prune(h1): %v", err)
		}
		wantAfterPrune1 := QuotaUsageTotals{
			Requests:            wantMid.Requests + 9,
			UncachedInputTokens: wantMid.UncachedInputTokens + 900,
			CachedInputTokens:   wantMid.CachedInputTokens + 90,
			OutputTokens:        wantMid.OutputTokens + 90,
			ReasoningTokens:     wantMid.ReasoningTokens + 9,
			EstimatedUSD:        wantMid.EstimatedUSD + 2.0,
		}
		if gotAfterPrune1 != wantAfterPrune1 {
			t.Fatalf("bucket-a after prune(h1) = %+v, want %+v", gotAfterPrune1, wantAfterPrune1)
		}

		// Cutoff=h2 deletes both bucket-a@h1 and bucket-b@h1 (2 rows), leaving only bucket-a@h2 and bucket-a@h3.
		pruned2, err := store.PruneQuotaUsageHourly(ctx, h2)
		if err != nil || pruned2 != 2 {
			t.Fatalf("PruneQuotaUsageHourly(h2) = (%d, %v), want (2, nil)", pruned2, err)
		}
		var remainingRows int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_usage_hourly;`).Scan(&remainingRows); err != nil {
			t.Fatalf("count remaining quota_usage_hourly: %v", err)
		}
		if remainingRows != 2 {
			t.Fatalf("remaining quota_usage_hourly rows = %d, want 2", remainingRows)
		}
	})

	t.Run("swarm_blob_gc_and_cascade_cleanup", func(t *testing.T) {
		store, blobStore, _ := openTestStore(t)
		ctx := context.Background()

		const (
			now      = int64(2_000_000_000)
			graceSec = int64(DefaultBlobGCGraceSec)
			oldTS    = now - graceSec - 3600
			recentTS = now - graceSec + 60
		)

		putBlob := func(content string, createdAt int64) blobs.Record {
			t.Helper()
			rec, err := blobStore.PutBytes(ctx, []byte(content), "text/plain")
			if err != nil {
				t.Fatalf("PutBytes(%s): %v", content, err)
			}
			if err := store.RecordAttachment(ctx, rec, createdAt); err != nil {
				t.Fatalf("RecordAttachment(%s): %v", content, err)
			}
			return rec
		}

		bEntry := putBlob("swarm-entry-payload-run1", oldTS)
		bSpill1 := putBlob("swarm-member-spill-1-run1", oldTS)
		bSpill2 := putBlob("swarm-member-spill-2-run1", oldTS)
		bKeepEntry := putBlob("swarm-entry-payload-keep", oldTS)
		bKeepSpill := putBlob("swarm-member-spill-keep", oldTS)
		bOrphanOld := putBlob("swarm-orphan-old", oldTS)
		bOrphanRecent := putBlob("swarm-orphan-recent", recentTS)

		spilledRun1JSON, err := NormalizeHashListJSON([]string{"sha256:" + bSpill1.SHA256, bSpill2.SHA256})
		if err != nil {
			t.Fatalf("NormalizeHashListJSON(run1): %v", err)
		}
		spilledKeepJSON, err := NormalizeHashListJSON([]string{bKeepSpill.SHA256})
		if err != nil {
			t.Fatalf("NormalizeHashListJSON(keep): %v", err)
		}

		for _, runID := range []string{"run-gc-1", "run-gc-keep"} {
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO swarm_runs(id, kind, title, goal, status, created_at)
				VALUES (?, 'review', ?, 'GC verification', 'done', ?);`, runID, runID, oldTS); err != nil {
				t.Fatalf("seed swarm_runs(%s): %v", runID, err)
			}
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_members(run_id, member_id, title, role_kind, engine_id, model_id, status, spilled_blob_hashes_json)
			VALUES ('run-gc-1', 'm-1', 'Lens 1', 'lens', 'eng', 'mod', 'done', ?);`, spilledRun1JSON); err != nil {
			t.Fatalf("seed swarm_members(run-gc-1): %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_entries(run_id, member_id, entry_kind, title, payload_blob_sha256, created_at)
			VALUES ('run-gc-1', 'm-1', 'finding', 'Entry 1', ?, ?);`, bEntry.SHA256, oldTS); err != nil {
			t.Fatalf("seed swarm_entries(run-gc-1): %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_members(run_id, member_id, title, role_kind, engine_id, model_id, status, spilled_blob_hashes_json)
			VALUES ('run-gc-keep', 'm-keep', 'Anchor', 'anchor', 'eng', 'mod', 'done', ?);`, spilledKeepJSON); err != nil {
			t.Fatalf("seed swarm_members(run-gc-keep): %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_entries(run_id, member_id, entry_kind, title, payload_blob_sha256, created_at)
			VALUES ('run-gc-keep', 'm-keep', 'adjudication', 'Keep Entry', ?, ?);`, bKeepEntry.SHA256, oldTS); err != nil {
			t.Fatalf("seed swarm_entries(run-gc-keep): %v", err)
		}

		// FK constraints must reject orphan run_id and nonexistent payload_blob_sha256.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_members(run_id, member_id, title, role_kind, engine_id, model_id, status)
			VALUES ('no-such-run', 'm-x', 'Orphan', 'lens', 'eng', 'mod', 'queued');`); err == nil {
			t.Fatal("expected FK failure for orphan swarm_members.run_id")
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_entries(run_id, member_id, entry_kind, payload_blob_sha256, created_at)
			VALUES ('run-gc-1', 'm-1', 'note', ?, ?);`, strings.Repeat("f", 64), oldTS); err == nil {
			t.Fatal("expected FK failure for nonexistent swarm_entries.payload_blob_sha256")
		}

		assertBlobPresent := func(label string, rec blobs.Record) {
			t.Helper()
			var c int
			if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, rec.SHA256).Scan(&c); qerr != nil {
				t.Fatalf("query attachment %s: %v", label, qerr)
			}
			if c != 1 {
				t.Fatalf("blob %s (%s) count = %d, want 1", label, rec.SHA256, c)
			}
			if _, gerr := blobStore.Get(rec.StorageRelPath, rec.Compression); gerr != nil {
				t.Fatalf("blob %s unreadable on disk: %v", label, gerr)
			}
		}
		assertBlobRemoved := func(label string, rec blobs.Record) {
			t.Helper()
			var c int
			if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, rec.SHA256).Scan(&c); qerr != nil {
				t.Fatalf("query removed attachment %s: %v", label, qerr)
			}
			if c != 0 {
				t.Fatalf("blob %s (%s) count = %d, want 0", label, rec.SHA256, c)
			}
			if _, gerr := blobStore.Get(rec.StorageRelPath, rec.Compression); !errors.Is(gerr, blobs.ErrBlobNotFound) {
				t.Fatalf("blob %s still on disk, got err=%v want ErrBlobNotFound", label, gerr)
			}
		}

		// Pass 1: GC must preserve all Swarm-referenced blobs (entry payload + member spilled hashes) and recent orphan,
		// deleting ONLY bOrphanOld.
		deleted1, err := store.GCUnreferencedBlobs(ctx, now, graceSec)
		if err != nil {
			t.Fatalf("GCUnreferencedBlobs pass 1: %v", err)
		}
		if deleted1 != 1 {
			t.Fatalf("GCUnreferencedBlobs pass 1 deleted = %d, want 1 (bOrphanOld only)", deleted1)
		}
		assertBlobRemoved("bOrphanOld", bOrphanOld)
		assertBlobPresent("bEntry", bEntry)
		assertBlobPresent("bSpill1", bSpill1)
		assertBlobPresent("bSpill2", bSpill2)
		assertBlobPresent("bKeepEntry", bKeepEntry)
		assertBlobPresent("bKeepSpill", bKeepSpill)
		assertBlobPresent("bOrphanRecent", bOrphanRecent)

		// Pass 2: Deleting run-gc-1 cascades to swarm_members and swarm_entries for run-gc-1 only.
		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM swarm_runs WHERE id = 'run-gc-1';`); err != nil {
			t.Fatalf("delete swarm_runs(run-gc-1): %v", err)
		}
		var remMembersRun1, remEntriesRun1, remMembersKeep, remEntriesKeep int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_members WHERE run_id = 'run-gc-1';`).Scan(&remMembersRun1); err != nil {
			t.Fatalf("count run-gc-1 members: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_entries WHERE run_id = 'run-gc-1';`).Scan(&remEntriesRun1); err != nil {
			t.Fatalf("count run-gc-1 entries: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_members WHERE run_id = 'run-gc-keep';`).Scan(&remMembersKeep); err != nil {
			t.Fatalf("count run-gc-keep members: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_entries WHERE run_id = 'run-gc-keep';`).Scan(&remEntriesKeep); err != nil {
			t.Fatalf("count run-gc-keep entries: %v", err)
		}
		if remMembersRun1 != 0 || remEntriesRun1 != 0 || remMembersKeep != 1 || remEntriesKeep != 1 {
			t.Fatalf("cascade counts = (run1 members=%d entries=%d, keep members=%d entries=%d), want (0, 0, 1, 1)",
				remMembersRun1, remEntriesRun1, remMembersKeep, remEntriesKeep)
		}

		// Pass 3: Within graceSec (exact cutoff == oldTS), released blobs remain protected.
		deletedGrace, err := store.GCUnreferencedBlobs(ctx, oldTS+graceSec, graceSec)
		if err != nil {
			t.Fatalf("GCUnreferencedBlobs at grace boundary: %v", err)
		}
		if deletedGrace != 0 {
			t.Fatalf("GCUnreferencedBlobs at grace boundary deleted = %d, want 0", deletedGrace)
		}
		assertBlobPresent("bEntry-within-grace", bEntry)
		assertBlobPresent("bSpill1-within-grace", bSpill1)
		assertBlobPresent("bSpill2-within-grace", bSpill2)

		// Pass 4: After graceSec, all 3 blobs formerly referenced by run-gc-1 are collected from DB and disk,
		// while run-gc-keep's blobs and bOrphanRecent remain untouched.
		deleted2, err := store.GCUnreferencedBlobs(ctx, now, graceSec)
		if err != nil {
			t.Fatalf("GCUnreferencedBlobs pass 2: %v", err)
		}
		if deleted2 != 3 {
			t.Fatalf("GCUnreferencedBlobs pass 2 deleted = %d, want 3 (bEntry, bSpill1, bSpill2)", deleted2)
		}
		assertBlobRemoved("bEntry", bEntry)
		assertBlobRemoved("bSpill1", bSpill1)
		assertBlobRemoved("bSpill2", bSpill2)
		assertBlobPresent("bKeepEntry", bKeepEntry)
		assertBlobPresent("bKeepSpill", bKeepSpill)
		assertBlobPresent("bOrphanRecent", bOrphanRecent)
	})
}

// v9Queryer is the shared subset of *sql.DB and *sql.Tx used by the v9 schema assertions.
type v9Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func v9TableDDL(t *testing.T, q v9Queryer, table string) string {
	t.Helper()
	var ddl sql.NullString
	if err := q.QueryRowContext(context.Background(),
		`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?;`, table).Scan(&ddl); err != nil {
		t.Fatalf("query sqlite_master DDL for %s: %v", table, err)
	}
	if !ddl.Valid {
		t.Fatalf("sqlite_master has no table named %s", table)
	}
	return ddl.String
}

// v9UnquotedDDL strips identifier quoting so REFERENCES clauses can be compared verbatim,
// because ALTER TABLE ... RENAME TO rewrites the reference as "flow_nodes"(run_id, id).
func v9UnquotedDDL(ddl string) string {
	return strings.ReplaceAll(ddl, `"`, "")
}

func v9PrimaryKeyColumns(t *testing.T, q v9Queryer, table string) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		t.Fatalf("pragma table_info(%s): %v", table, err)
	}
	type pkCol struct {
		ordinal int
		name    string
	}
	var pkCols []pkCol
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); serr != nil {
			cerr := rows.Close()
			t.Fatalf("scan pragma table_info(%s): %v (close err=%v)", table, serr, cerr)
		}
		if pk > 0 {
			pkCols = append(pkCols, pkCol{ordinal: pk, name: name})
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("iterate pragma table_info(%s): %v (close err=%v)", table, rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close pragma table_info(%s): %v", table, cerr)
	}
	slices.SortFunc(pkCols, func(a, b pkCol) int { return a.ordinal - b.ordinal })
	names := make([]string, 0, len(pkCols))
	for _, col := range pkCols {
		names = append(names, col.name)
	}
	return names
}

func v9ForeignKeyCheckRows(t *testing.T, q v9Queryer) int {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), `PRAGMA foreign_key_check;`)
	if err != nil {
		t.Fatalf("pragma foreign_key_check: %v", err)
	}
	count := 0
	for rows.Next() {
		count++
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("iterate pragma foreign_key_check: %v (close err=%v)", rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close pragma foreign_key_check: %v", cerr)
	}
	return count
}

func TestMigrationV9FlowNodesCompositePK(t *testing.T) {
	v9FlowNodeColumns := []string{
		"id", "run_id", "wave_index", "node_kind", "project_id", "repo_path", "worktree_path",
		"lock_class", "resource_lock", "title", "prompt_spec", "worker_session_id", "status",
		"resolution_state", "consecutive_gate_failures", "review_verdict_json",
		"visual_manifest_sha256", "completed_order", "error_summary", "updated_at",
		"engine_id", "model_id", "effort", "fallback_engine_id", "fallback_model_id",
		"fallback_effort",
	}
	v9MetaColumns := []string{
		"run_id", "node_id", "backend", "argv_json", "env_json", "started_at", "finished_at",
		"exit_code", "output_excerpt", "git_branch",
	}

	t.Run("fresh_open_v9", func(t *testing.T) {
		store, _, clk := openTestStore(t)
		ctx := context.Background()

		if CurrentSchemaVersion < 9 {
			t.Fatalf("CurrentSchemaVersion = %d, want >= 9", CurrentSchemaVersion)
		}

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			t.Fatalf("writer foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			t.Fatalf("reader foreign_keys: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			t.Fatalf("reader query_only: %v", err)
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			t.Fatalf("pragmas mismatch: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			t.Fatalf("query schema_migrations: %v", err)
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			t.Fatalf("schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var v9AppliedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 9;`).Scan(&v9AppliedAt); err != nil {
			t.Fatalf("query v9 applied_at: %v", err)
		}
		if v9AppliedAt != clk.Now().Unix() {
			t.Fatalf("v9 applied_at = %d, want %d", v9AppliedAt, clk.Now().Unix())
		}

		if got := v9PrimaryKeyColumns(t, store.Reader(), "flow_nodes"); !slices.Equal(got, []string{"run_id", "id"}) {
			t.Fatalf("flow_nodes primary key = %v, want [run_id id]", got)
		}
		if got := v9PrimaryKeyColumns(t, store.Reader(), "flow_edges"); !slices.Equal(got, []string{"run_id", "from_node_id", "to_node_id"}) {
			t.Fatalf("flow_edges primary key = %v, want [run_id from_node_id to_node_id]", got)
		}
		for _, col := range v9FlowNodeColumns {
			if _, found, err := queryTableColumnInfo(ctx, store.Reader(), "flow_nodes", col); err != nil {
				t.Fatalf("queryTableColumnInfo(flow_nodes.%s): %v", col, err)
			} else if !found {
				t.Fatalf("flow_nodes.%s missing after migration v9", col)
			}
		}

		var idxCount int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_flow_nodes_run_status';`).Scan(&idxCount); err != nil {
			t.Fatalf("check idx_flow_nodes_run_status: %v", err)
		}
		if idxCount != 1 {
			t.Fatalf("idx_flow_nodes_run_status count = %d, want 1", idxCount)
		}

		for _, leftover := range []string{"flow_nodes_v9_new", "flow_edges_v9_new", "flow_node_meta_v9_new"} {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?;`, leftover).Scan(&c); err != nil {
				t.Fatalf("check leftover %s: %v", leftover, err)
			}
			if c != 0 {
				t.Fatalf("leftover staging object %s count = %d, want 0", leftover, c)
			}
		}

		// db.Open must never create flow_node_meta; only flow.NewFlowEngine does.
		var metaTables int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'flow_node_meta';`).Scan(&metaTables); err != nil {
			t.Fatalf("check flow_node_meta absence: %v", err)
		}
		if metaTables != 0 {
			t.Fatalf("flow_node_meta table count = %d, want 0 (db.Open must not create it)", metaTables)
		}

		// SQLite must have rewritten the staging table references to flow_nodes on RENAME TO.
		edgesDDL := v9UnquotedDDL(v9TableDDL(t, store.Reader(), "flow_edges"))
		if got := strings.Count(edgesDDL, "REFERENCES flow_nodes(run_id, id)"); got != 2 {
			t.Fatalf("flow_edges DDL has %d composite REFERENCES flow_nodes(run_id, id) clauses, want 2:\n%s", got, edgesDDL)
		}
		if strings.Contains(edgesDDL, "flow_nodes_v9_new") {
			t.Fatalf("flow_edges DDL still references staging table:\n%s", edgesDDL)
		}
		if strings.Contains(edgesDDL, "REFERENCES flow_nodes(id)") {
			t.Fatalf("flow_edges DDL still has single-column REFERENCES flow_nodes(id):\n%s", edgesDDL)
		}

		if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
			t.Fatalf("PRAGMA foreign_key_check returned %d row(s), want 0", got)
		}
	})

	t.Run("duplicate_node_ids_across_runs", func(t *testing.T) {
		store, _, _ := openTestStore(t)
		ctx := context.Background()

		for _, runID := range []string{"runA", "runB"} {
			if _, err := store.Writer().ExecContext(ctx,
				`INSERT INTO flow_runs(id, title, status, created_at) VALUES (?, ?, 'running', 1700000000);`,
				runID, "run "+runID); err != nil {
				t.Fatalf("seed flow_runs %s: %v", runID, err)
			}
			for _, nodeID := range []string{"verify", "done"} {
				if _, err := store.Writer().ExecContext(ctx, `
					INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, status, resolution_state, consecutive_gate_failures, updated_at)
					VALUES (?, ?, 1, 'agent', ?, 'pending', 'unresolved', 0, 1700000000);`,
					nodeID, runID, nodeID); err != nil {
					t.Fatalf("seed flow_nodes (%s, %s): %v", runID, nodeID, err)
				}
			}
			if _, err := store.Writer().ExecContext(ctx,
				`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES (?, 'verify', 'done');`, runID); err != nil {
				t.Fatalf("seed flow_edges %s: %v", runID, err)
			}
		}

		var nodeCount, edgeCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
			t.Fatalf("count flow_nodes: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edgeCount); err != nil {
			t.Fatalf("count flow_edges: %v", err)
		}
		if nodeCount != 4 || edgeCount != 2 {
			t.Fatalf("rows = (flow_nodes=%d, flow_edges=%d), want (4, 2)", nodeCount, edgeCount)
		}

		// The same node ID is shared by runA and runB, but repeating it inside one run must fail.
		if _, err := store.Writer().ExecContext(ctx,
			`INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES ('verify', 'runA', 'dup', 'pending', 1700000000);`); err == nil {
			t.Fatal("expected SQLite to reject duplicate (run_id, id) = ('runA','verify')")
		} else if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Fatalf("duplicate (run_id, id) error = %v, want UNIQUE constraint failed", err)
		}

		// An edge may only reference nodes that live in the same run.
		if _, err := store.Writer().ExecContext(ctx,
			`INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES ('onlyA', 'runA', 'onlyA', 'pending', 1700000000);`); err != nil {
			t.Fatalf("seed flow_nodes (runA, onlyA): %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES ('runB', 'onlyA', 'done');`); err == nil {
			t.Fatal("expected composite FK to reject cross-run edge ('runB','onlyA','done')")
		} else if !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			t.Fatalf("cross-run edge error = %v, want FOREIGN KEY constraint failed", err)
		}

		if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
			t.Fatalf("PRAGMA foreign_key_check returned %d row(s), want 0", got)
		}

		// Deleting one run must cascade only through that run's nodes and edges.
		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM flow_runs WHERE id = 'runA';`); err != nil {
			t.Fatalf("delete flow_runs runA: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
			t.Fatalf("count flow_nodes after cascade: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edgeCount); err != nil {
			t.Fatalf("count flow_edges after cascade: %v", err)
		}
		if nodeCount != 2 || edgeCount != 1 {
			t.Fatalf("post-cascade rows = (flow_nodes=%d, flow_edges=%d), want (2, 1)", nodeCount, edgeCount)
		}
		var runANodes int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE run_id = 'runA';`).Scan(&runANodes); err != nil {
			t.Fatalf("count runA flow_nodes: %v", err)
		}
		if runANodes != 0 {
			t.Fatalf("runA flow_nodes after cascade = %d, want 0", runANodes)
		}
		if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
			t.Fatalf("PRAGMA foreign_key_check after cascade returned %d row(s), want 0", got)
		}
	})

	t.Run("upgrade_v8_to_v9_with_flow_node_meta", func(t *testing.T) {
		ctx := context.Background()
		tmp := isolateTestXDGEnv(t)
		dbPath := filepath.Join(tmp, "legacy-v8.db")

		rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
		if err != nil {
			t.Fatalf("sql.Open v8 fixture: %v", err)
		}
		for _, ddl := range []string{
			`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`,
			schemaV1SQL,
			schemaV3KnowledgeProposalsSQL,
			schemaV4AppSettingsSQL,
			schemaV5KnowledgeProposalsSourcesSQL,
			schemaV6ProjectsDefaultLinksSQL,
			schemaV7LearningLoopSQL,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_by TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_at INTEGER;`,
			`ALTER TABLE knowledge_proposals ADD COLUMN adjudication_json TEXT NOT NULL DEFAULT '{}';`,
			schemaV8SwarmAndQuotaSQL,
			`ALTER TABLE flow_nodes ADD COLUMN engine_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE flow_nodes ADD COLUMN model_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE flow_nodes ADD COLUMN effort TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE flow_nodes ADD COLUMN fallback_engine_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE flow_nodes ADD COLUMN fallback_model_id TEXT NOT NULL DEFAULT '';`,
			`ALTER TABLE flow_nodes ADD COLUMN fallback_effort TEXT NOT NULL DEFAULT '';`,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (1,1700000000),(2,1700000001),(3,1700000002),(4,1700000003),(5,1700000004),(6,1700000005),(7,1700000006),(8,1700000007);`,
			`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at) VALUES ('p-v8', 'PV8', 'app', 'V8 Proj', '/tmp/v8', 'blue', 1700000000);`,
			`INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('run-v8-a', 'p-v8', 'V8 Run A', 'running', 1700000000);`,
			`INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('run-v8-b', 'p-v8', 'V8 Run B', 'running', 1700000001);`,
			`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, resolution_state, consecutive_gate_failures, updated_at, engine_id, model_id, effort, fallback_engine_id, fallback_model_id, fallback_effort) VALUES ('node-a1', 'run-v8-a', 1, 'agent', 'p-v8', 'Node A1', 'done', 'unresolved', 0, 1700000010, 'eng-a', 'mod-a', 'high', 'eng-f', 'mod-f', 'low');`,
			`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, resolution_state, consecutive_gate_failures, updated_at) VALUES ('node-a2', 'run-v8-a', 2, 'exec', 'p-v8', 'Node A2', 'pending', 'unresolved', 0, 1700000011);`,
			`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, resolution_state, consecutive_gate_failures, updated_at) VALUES ('node-b1', 'run-v8-b', 1, 'agent', 'p-v8', 'Node B1', 'running', 'unresolved', 0, 1700000012);`,
			`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, resolution_state, consecutive_gate_failures, updated_at) VALUES ('node-b2', 'run-v8-b', 2, 'select', 'p-v8', 'Node B2', 'pending', 'unresolved', 0, 1700000013);`,
			`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES ('run-v8-a', 'node-a1', 'node-a2');`,
			`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES ('run-v8-b', 'node-b1', 'node-b2');`,
			`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES ('run-v8-b', 'node-a1', 'node-b2');`,
			`CREATE TABLE flow_node_meta (run_id TEXT NOT NULL REFERENCES flow_runs(id) ON DELETE CASCADE, node_id TEXT NOT NULL REFERENCES flow_nodes(id) ON DELETE CASCADE, backend TEXT NOT NULL DEFAULT '', PRIMARY KEY (run_id, node_id));`,
			`INSERT INTO flow_node_meta(run_id, node_id, backend) VALUES ('run-v8-a', 'node-a1', 'local');`,
			`INSERT INTO flow_node_meta(run_id, node_id, backend) VALUES ('run-v8-b', 'node-b1', 'offload');`,
			`INSERT INTO flow_node_meta(run_id, node_id, backend) VALUES ('run-v8-b', 'node-a1', 'stale-cross-run');`,
		} {
			if _, execErr := rawDB.ExecContext(ctx, ddl); execErr != nil {
				cerr := rawDB.Close()
				t.Fatalf("seed v8 DDL failed: %v", errors.Join(execErr, cerr))
			}
		}

		// Confirm the fixture really is a v8 DB: single-column node PK and single-column FKs.
		var preMaxVer int
		if err := rawDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations;`).Scan(&preMaxVer); err != nil {
			cerr := rawDB.Close()
			t.Fatalf("query fixture MAX(version): %v", errors.Join(err, cerr))
		}
		if preMaxVer != 8 {
			cerr := rawDB.Close()
			t.Fatalf("v8 fixture MAX(version) = %d, want 8 (close err=%v)", preMaxVer, cerr)
		}
		if got := v9PrimaryKeyColumns(t, rawDB, "flow_nodes"); !slices.Equal(got, []string{"id"}) {
			cerr := rawDB.Close()
			t.Fatalf("v8 fixture flow_nodes primary key = %v, want [id] (close err=%v)", got, cerr)
		}
		legacyEdgesDDL := v9UnquotedDDL(v9TableDDL(t, rawDB, "flow_edges"))
		if !strings.Contains(legacyEdgesDDL, "REFERENCES flow_nodes(id)") {
			cerr := rawDB.Close()
			t.Fatalf("v8 fixture flow_edges DDL lacks REFERENCES flow_nodes(id):\n%s (close err=%v)", legacyEdgesDDL, cerr)
		}
		legacyMetaDDL := v9TableDDL(t, rawDB, "flow_node_meta")
		if !strings.Contains(legacyMetaDDL, "REFERENCES flow_nodes(id)") {
			cerr := rawDB.Close()
			t.Fatalf("v8 fixture flow_node_meta DDL lacks REFERENCES flow_nodes(id):\n%s (close err=%v)", legacyMetaDDL, cerr)
		}
		if got := v9ForeignKeyCheckRows(t, rawDB); got != 0 {
			cerr := rawDB.Close()
			t.Fatalf("v8 fixture PRAGMA foreign_key_check returned %d row(s), want 0 (close err=%v)", got, cerr)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatalf("close rawDB: %v", err)
		}

		blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		clk := config.NewFakeClock(time.Unix(1700009000, 0))
		store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
		if err != nil {
			t.Fatalf("db.Open (v8 -> v9): %v", err)
		}
		closed := false
		defer func() {
			if closed {
				return
			}
			if cerr := store.Close(); cerr != nil {
				t.Errorf("store.Close: %v", cerr)
			}
		}()

		var writerFK, readerFK, readerQO int
		if err := store.Writer().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
			t.Fatalf("writer foreign_keys after v9: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
			t.Fatalf("reader foreign_keys after v9: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
			t.Fatalf("reader query_only after v9: %v", err)
		}
		if writerFK != 1 || readerFK != 1 || readerQO != 1 {
			t.Fatalf("pragmas after v9 upgrade: writerFK=%d readerFK=%d readerQO=%d, want 1, 1, 1", writerFK, readerFK, readerQO)
		}

		var maxVer, migCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
			t.Fatalf("query schema_migrations after v9: %v", err)
		}
		if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
			t.Fatalf("post-upgrade schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var v9AppliedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 9;`).Scan(&v9AppliedAt); err != nil {
			t.Fatalf("query v9 applied_at: %v", err)
		}
		if v9AppliedAt != clk.Now().Unix() {
			t.Fatalf("v9 applied_at = %d, want %d", v9AppliedAt, clk.Now().Unix())
		}

		if got := v9PrimaryKeyColumns(t, store.Reader(), "flow_nodes"); !slices.Equal(got, []string{"run_id", "id"}) {
			t.Fatalf("upgraded flow_nodes primary key = %v, want [run_id id]", got)
		}
		if got := v9PrimaryKeyColumns(t, store.Reader(), "flow_node_meta"); !slices.Equal(got, []string{"run_id", "node_id"}) {
			t.Fatalf("upgraded flow_node_meta primary key = %v, want [run_id node_id]", got)
		}
		for _, col := range v9MetaColumns {
			if _, found, err := queryTableColumnInfo(ctx, store.Reader(), "flow_node_meta", col); err != nil {
				t.Fatalf("queryTableColumnInfo(flow_node_meta.%s): %v", col, err)
			} else if !found {
				t.Fatalf("flow_node_meta.%s missing after migration v9", col)
			}
		}

		upgradedEdgesDDL := v9UnquotedDDL(v9TableDDL(t, store.Reader(), "flow_edges"))
		if got := strings.Count(upgradedEdgesDDL, "REFERENCES flow_nodes(run_id, id)"); got != 2 {
			t.Fatalf("upgraded flow_edges DDL has %d composite REFERENCES flow_nodes(run_id, id) clauses, want 2:\n%s", got, upgradedEdgesDDL)
		}
		if strings.Contains(upgradedEdgesDDL, "flow_nodes_v9_new") || strings.Contains(upgradedEdgesDDL, "REFERENCES flow_nodes(id)") {
			t.Fatalf("upgraded flow_edges DDL is not fully rewritten:\n%s", upgradedEdgesDDL)
		}
		upgradedMetaDDL := v9UnquotedDDL(v9TableDDL(t, store.Reader(), "flow_node_meta"))
		if got := strings.Count(upgradedMetaDDL, "REFERENCES flow_nodes(run_id, id)"); got != 1 {
			t.Fatalf("upgraded flow_node_meta DDL has %d composite REFERENCES flow_nodes(run_id, id) clauses, want 1:\n%s", got, upgradedMetaDDL)
		}
		if strings.Contains(upgradedMetaDDL, "flow_nodes_v9_new") || strings.Contains(upgradedMetaDDL, "REFERENCES flow_nodes(id)") {
			t.Fatalf("upgraded flow_node_meta DDL is not fully rewritten:\n%s", upgradedMetaDDL)
		}

		var idxCount int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_flow_nodes_run_status';`).Scan(&idxCount); err != nil {
			t.Fatalf("check idx_flow_nodes_run_status after v9: %v", err)
		}
		if idxCount != 1 {
			t.Fatalf("idx_flow_nodes_run_status count after v9 = %d, want 1", idxCount)
		}
		for _, leftover := range []string{"flow_nodes_v9_new", "flow_edges_v9_new", "flow_node_meta_v9_new"} {
			var c int
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?;`, leftover).Scan(&c); err != nil {
				t.Fatalf("check leftover %s after v9: %v", leftover, err)
			}
			if c != 0 {
				t.Fatalf("leftover staging object %s count after v9 = %d, want 0", leftover, c)
			}
		}
		if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
			t.Fatalf("post-upgrade PRAGMA foreign_key_check returned %d row(s), want 0", got)
		}

		// Row preservation: the cross-run edge and the cross-run flow_node_meta row are the only
		// rows dropped, because they cannot satisfy the new composite foreign keys.
		var nodeCount, edgeCount, metaCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
			t.Fatalf("count upgraded flow_nodes: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edgeCount); err != nil {
			t.Fatalf("count upgraded flow_edges: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_node_meta;`).Scan(&metaCount); err != nil {
			t.Fatalf("count upgraded flow_node_meta: %v", err)
		}
		if nodeCount != 4 || edgeCount != 2 || metaCount != 2 {
			t.Fatalf("upgraded rows = (flow_nodes=%d, flow_edges=%d, flow_node_meta=%d), want (4, 2, 2)", nodeCount, edgeCount, metaCount)
		}

		var (
			waveIndex  int
			nodeKind   string
			projectID  sql.NullString
			title      string
			status     string
			updatedAt  int64
			engineID   string
			modelID    string
			effort     string
			fbEngineID string
			fbModelID  string
			fbEffort   string
		)
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT wave_index, node_kind, project_id, title, status, updated_at,
			       engine_id, model_id, effort, fallback_engine_id, fallback_model_id, fallback_effort
			FROM flow_nodes WHERE run_id = 'run-v8-a' AND id = 'node-a1';`).Scan(
			&waveIndex, &nodeKind, &projectID, &title, &status, &updatedAt,
			&engineID, &modelID, &effort, &fbEngineID, &fbModelID, &fbEffort); err != nil {
			t.Fatalf("query migrated flow_nodes run-v8-a/node-a1: %v", err)
		}
		if waveIndex != 1 || nodeKind != "agent" || !projectID.Valid || projectID.String != "p-v8" ||
			title != "Node A1" || status != "done" || updatedAt != 1700000010 ||
			engineID != "eng-a" || modelID != "mod-a" || effort != "high" ||
			fbEngineID != "eng-f" || fbModelID != "mod-f" || fbEffort != "low" {
			t.Fatalf("migrated node-a1 mismatch: wave=%d kind=%q project=%+v title=%q status=%q updatedAt=%d engine=%q model=%q effort=%q fallback=(%q,%q,%q)",
				waveIndex, nodeKind, projectID, title, status, updatedAt, engineID, modelID, effort, fbEngineID, fbModelID, fbEffort)
		}

		var crossRunEdges, staleMeta int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_edges WHERE run_id = 'run-v8-b' AND from_node_id = 'node-a1';`).Scan(&crossRunEdges); err != nil {
			t.Fatalf("count cross-run flow_edges: %v", err)
		}
		if crossRunEdges != 0 {
			t.Fatalf("cross-run flow_edges rows after v9 = %d, want 0", crossRunEdges)
		}
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_node_meta WHERE backend = 'stale-cross-run';`).Scan(&staleMeta); err != nil {
			t.Fatalf("count stale flow_node_meta rows: %v", err)
		}
		if staleMeta != 0 {
			t.Fatalf("cross-run flow_node_meta rows after v9 = %d, want 0", staleMeta)
		}

		var (
			backend       string
			argvJSON      string
			envJSON       string
			startedAt     int64
			finishedAt    int64
			exitCode      sql.NullInt64
			outputExcerpt string
			gitBranch     string
		)
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT backend, argv_json, env_json, started_at, finished_at, exit_code, output_excerpt, git_branch
			FROM flow_node_meta WHERE run_id = 'run-v8-a' AND node_id = 'node-a1';`).Scan(
			&backend, &argvJSON, &envJSON, &startedAt, &finishedAt, &exitCode, &outputExcerpt, &gitBranch); err != nil {
			t.Fatalf("query migrated flow_node_meta run-v8-a/node-a1: %v", err)
		}
		if backend != "local" || argvJSON != "" || envJSON != "" || startedAt != 0 || finishedAt != 0 ||
			exitCode.Valid || outputExcerpt != "" || gitBranch != "" {
			t.Fatalf("migrated flow_node_meta defaults mismatch: backend=%q argv=%q env=%q startedAt=%d finishedAt=%d exitCode=%+v output=%q branch=%q",
				backend, argvJSON, envJSON, startedAt, finishedAt, exitCode, outputExcerpt, gitBranch)
		}

		// A second run may now reuse node-a1 in both flow_nodes and flow_node_meta.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, status, resolution_state, consecutive_gate_failures, updated_at)
			VALUES ('node-a1', 'run-v8-b', 3, 'agent', 'Node A1 in B', 'pending', 'unresolved', 0, 1700000020);`); err != nil {
			t.Fatalf("insert duplicate node id node-a1 into run-v8-b: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_node_meta(run_id, node_id, backend, argv_json, env_json, started_at, finished_at, exit_code, output_excerpt, git_branch)
			VALUES ('run-v8-b', 'node-a1', 'local', '["go","test"]', '{}', 1700000030, 1700000031, 0, 'ok', 'ace/v9');`); err != nil {
			t.Fatalf("insert duplicate flow_node_meta row for run-v8-b/node-a1: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_node_meta(run_id, node_id, backend) VALUES ('run-v8-b', 'node-a1', 'dup');`); err == nil {
			t.Fatal("expected SQLite to reject duplicate flow_node_meta (run_id, node_id) = ('run-v8-b','node-a1')")
		} else if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			t.Fatalf("duplicate flow_node_meta error = %v, want UNIQUE constraint failed", err)
		}

		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM flow_runs WHERE id = 'run-v8-a';`); err != nil {
			t.Fatalf("delete flow_runs run-v8-a: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
			t.Fatalf("count flow_nodes after cascade: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edgeCount); err != nil {
			t.Fatalf("count flow_edges after cascade: %v", err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_node_meta;`).Scan(&metaCount); err != nil {
			t.Fatalf("count flow_node_meta after cascade: %v", err)
		}
		if nodeCount != 3 || edgeCount != 1 || metaCount != 2 {
			t.Fatalf("post-cascade rows = (flow_nodes=%d, flow_edges=%d, flow_node_meta=%d), want (3, 1, 2)", nodeCount, edgeCount, metaCount)
		}
		if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
			t.Fatalf("post-cascade PRAGMA foreign_key_check returned %d row(s), want 0", got)
		}

		if err := store.Close(); err != nil {
			t.Fatalf("close store before reopen: %v", err)
		}
		closed = true

		// Reopening must be idempotent: v9 is recorded once and never re-applied.
		reopened, err := Open(ctx, dbPath, blobStore, WithClock(config.NewFakeClock(time.Unix(1700009100, 0))))
		if err != nil {
			t.Fatalf("db.Open reopen after v9: %v", err)
		}
		defer func() {
			if cerr := reopened.Close(); cerr != nil {
				t.Errorf("reopened.Close: %v", cerr)
			}
		}()

		var reopenMaxVer, reopenMigCount, reopenV9Count int
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&reopenMaxVer, &reopenMigCount); err != nil {
			t.Fatalf("query schema_migrations after reopen: %v", err)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 9;`).Scan(&reopenV9Count); err != nil {
			t.Fatalf("count v9 marker after reopen: %v", err)
		}
		if reopenMaxVer != CurrentSchemaVersion || reopenMigCount != CurrentSchemaVersion || reopenV9Count != 1 {
			t.Fatalf("reopen schema_migrations = (max=%d, count=%d, v9=%d), want (%d, %d, 1)", reopenMaxVer, reopenMigCount, reopenV9Count, CurrentSchemaVersion, CurrentSchemaVersion)
		}
		var reopenedV9AppliedAt int64
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version = 9;`).Scan(&reopenedV9AppliedAt); err != nil {
			t.Fatalf("query v9 applied_at after reopen: %v", err)
		}
		if reopenedV9AppliedAt != clk.Now().Unix() {
			t.Fatalf("v9 applied_at after reopen = %d, want %d (migration must not re-run)", reopenedV9AppliedAt, clk.Now().Unix())
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
			t.Fatalf("count flow_nodes after reopen: %v", err)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edgeCount); err != nil {
			t.Fatalf("count flow_edges after reopen: %v", err)
		}
		if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_node_meta;`).Scan(&metaCount); err != nil {
			t.Fatalf("count flow_node_meta after reopen: %v", err)
		}
		if nodeCount != 3 || edgeCount != 1 || metaCount != 2 {
			t.Fatalf("post-reopen rows = (flow_nodes=%d, flow_edges=%d, flow_node_meta=%d), want (3, 1, 2)", nodeCount, edgeCount, metaCount)
		}
		if got := v9PrimaryKeyColumns(t, reopened.Reader(), "flow_nodes"); !slices.Equal(got, []string{"run_id", "id"}) {
			t.Fatalf("post-reopen flow_nodes primary key = %v, want [run_id id]", got)
		}
		if got := v9PrimaryKeyColumns(t, reopened.Reader(), "flow_node_meta"); !slices.Equal(got, []string{"run_id", "node_id"}) {
			t.Fatalf("post-reopen flow_node_meta primary key = %v, want [run_id node_id]", got)
		}
		reopenedMetaDDL := v9UnquotedDDL(v9TableDDL(t, reopened.Reader(), "flow_node_meta"))
		if !strings.Contains(reopenedMetaDDL, "REFERENCES flow_nodes(run_id, id)") {
			t.Fatalf("post-reopen flow_node_meta DDL lacks composite reference:\n%s", reopenedMetaDDL)
		}
		var reopenedOutput string
		if err := reopened.Reader().QueryRowContext(ctx, `
			SELECT output_excerpt FROM flow_node_meta WHERE run_id = 'run-v8-b' AND node_id = 'node-a1';`).Scan(&reopenedOutput); err != nil {
			t.Fatalf("query flow_node_meta after reopen: %v", err)
		}
		if reopenedOutput != "ok" {
			t.Fatalf("flow_node_meta.output_excerpt after reopen = %q, want \"ok\"", reopenedOutput)
		}
		if got := v9ForeignKeyCheckRows(t, reopened.Reader()); got != 0 {
			t.Fatalf("post-reopen PRAGMA foreign_key_check returned %d row(s), want 0", got)
		}
	})
}

// TestPurgeExpiredFlowSessionsReusedNodeIDFromOlderRun proves that an active run reusing the
// logical node id "impl" no longer blocks purging an expired session owned by an older completed
// run whose node also used "impl".
func TestPurgeExpiredFlowSessionsReusedNodeIDFromOlderRun(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")

	baseUnix := clk.Now().Unix()
	nowUnix := baseUnix + FlowSessionRetentionSec
	expiredTS := nowUnix - FlowSessionRetentionSec - 100

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, title, current_wave, total_waves, status, created_at, finished_at)
		VALUES ('run-old', 'p1', 'Old Run', 1, 1, 'completed', ?, ?),
		       ('run-new', 'p1', 'New Run', 1, 1, 'running', ?, NULL);`,
		baseUnix, baseUnix, baseUnix,
	); err != nil {
		t.Fatalf("seed flow_runs: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, updated_at)
		VALUES ('impl', 'run-old', 1, 'agent', 'p1', 'Old impl', 'done', ?),
		       ('impl', 'run-new', 1, 'agent', 'p1', 'New impl', 'running', ?);`,
		baseUnix, baseUnix,
	); err != nil {
		t.Fatalf("seed reused-id flow_nodes: %v", err)
	}

	if err := store.InsertSession(ctx, SessionRecord{
		ID: "s-old", PrimaryProjectID: strPtr("p1"), ActiveFlowRunID: strPtr("run-old"),
		FlowNodeID: strPtr("impl"), Title: "s-old", Source: "flow",
		WorktreePath: "/tmp/wt-s-old", EngineID: "eng", ModelID: "mod",
		BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: expiredTS,
	}); err != nil {
		t.Fatalf("InsertSession s-old: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, session_id, payload_json)
		VALUES ('ev-s-old', 'session:s-old', 1, 's-old', '{}');`); err != nil {
		t.Fatalf("seed outbox s-old: %v", err)
	}

	purged, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, FlowSessionRetentionSec)
	if err != nil {
		t.Fatalf("PurgeExpiredFlowSessions: %v", err)
	}
	if len(purged) != 1 || purged[0].ID != "s-old" {
		t.Fatalf("purged = %+v, want exactly [s-old]", purged)
	}

	var surviving int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = 's-old';`).Scan(&surviving); err != nil {
		t.Fatalf("count s-old: %v", err)
	}
	if surviving != 0 {
		t.Fatalf("s-old rows after purge = %d, want 0", surviving)
	}
	var resolvedAt sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = 'session:s-old';`).Scan(&resolvedAt); err != nil {
		t.Fatalf("query outbox session:s-old: %v", err)
	}
	if !resolvedAt.Valid || resolvedAt.Int64 != nowUnix {
		t.Fatalf("outbox(s-old).resolved_at = %+v, want %d", resolvedAt, nowUnix)
	}

	// The active run's reused-id node must survive the purge untouched.
	var activeNodes int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM flow_nodes WHERE run_id = 'run-new' AND id = 'impl' AND status = 'running';`).Scan(&activeNodes); err != nil {
		t.Fatalf("count run-new impl node: %v", err)
	}
	if activeNodes != 1 {
		t.Fatalf("run-new/impl nodes after purge = %d, want 1", activeNodes)
	}
	var oldNodes int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM flow_nodes WHERE run_id = 'run-old' AND id = 'impl';`).Scan(&oldNodes); err != nil {
		t.Fatalf("count run-old impl node: %v", err)
	}
	if oldNodes != 1 {
		t.Fatalf("run-old/impl nodes after purge = %d, want 1", oldNodes)
	}
}

// TestDeleteFlowRunAndNodeForRunPreserveOtherRunWorkerSession proves DeleteFlowRun and
// DeleteFlowNodeForRun never clear flow_node_id on an unattached session
// (active_flow_run_id IS NULL) that another run still claims as its worker session, while the
// owning run still clears it.
func TestDeleteFlowRunAndNodeForRunPreserveOtherRunWorkerSession(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")
	now := clk.Now().Unix()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, title, status, created_at)
		VALUES ('run-a', 'p1', 'Run A', 'completed', ?),
		       ('run-b', 'p1', 'Run B', 'running', ?),
		       ('run-c', 'p1', 'Run C', 'completed', ?);`,
		now, now, now,
	); err != nil {
		t.Fatalf("seed flow_runs: %v", err)
	}
	for _, rec := range []SessionRecord{
		{ID: "s-shared", PrimaryProjectID: strPtr("p1"), FlowNodeID: strPtr("impl"), Title: "s-shared", Source: "flow", WorktreePath: "/tmp/wt-s-shared", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: now},
		{ID: "s-free", PrimaryProjectID: strPtr("p1"), FlowNodeID: strPtr("impl"), Title: "s-free", Source: "flow", WorktreePath: "/tmp/wt-s-free", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: now},
		{ID: "s-foreign", PrimaryProjectID: strPtr("p1"), ActiveFlowRunID: strPtr("run-b"), FlowNodeID: strPtr("impl"), Title: "s-foreign", Source: "flow", WorktreePath: "/tmp/wt-s-foreign", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: now},
	} {
		if err := store.InsertSession(ctx, rec); err != nil {
			t.Fatalf("InsertSession %s: %v", rec.ID, err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, worker_session_id, status, updated_at)
		VALUES ('impl', 'run-a', 1, 'agent', 'p1', 'Run A impl', NULL, 'done', ?),
		       ('impl', 'run-b', 1, 'agent', 'p1', 'Run B impl', 's-shared', 'running', ?),
		       ('impl', 'run-c', 1, 'agent', 'p1', 'Run C impl', 's-foreign', 'done', ?);`,
		now, now, now,
	); err != nil {
		t.Fatalf("seed flow_nodes: %v", err)
	}

	flowNodeID := func(sid string) sql.NullString {
		t.Helper()
		var v sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT flow_node_id FROM sessions WHERE id = ?;`, sid).Scan(&v); err != nil {
			t.Fatalf("query sessions.flow_node_id for %s: %v", sid, err)
		}
		return v
	}
	activeRunID := func(sid string) sql.NullString {
		t.Helper()
		var v sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT active_flow_run_id FROM sessions WHERE id = ?;`, sid).Scan(&v); err != nil {
			t.Fatalf("query sessions.active_flow_run_id for %s: %v", sid, err)
		}
		return v
	}
	flowNodeCount := func(runID string) int {
		t.Helper()
		var c int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_nodes WHERE run_id = ?;`, runID).Scan(&c); err != nil {
			t.Fatalf("count flow_nodes for %s: %v", runID, err)
		}
		return c
	}

	// 1. DeleteFlowRun(run-a): s-shared is still claimed by run-b's worker_session_id, so it keeps
	// its flow_node_id; s-free is claimed by nobody and is cleared.
	if err := store.DeleteFlowRun(ctx, "run-a"); err != nil {
		t.Fatalf("DeleteFlowRun run-a: %v", err)
	}
	if got := flowNodeCount("run-a"); got != 0 {
		t.Fatalf("run-a flow_nodes after DeleteFlowRun = %d, want 0", got)
	}
	if got := flowNodeID("s-shared"); !got.Valid || got.String != "impl" {
		t.Fatalf("s-shared.flow_node_id after DeleteFlowRun(run-a) = %+v, want impl", got)
	}
	if got := activeRunID("s-shared"); got.Valid {
		t.Fatalf("s-shared.active_flow_run_id after DeleteFlowRun(run-a) = %q, want NULL", got.String)
	}
	if got := flowNodeID("s-free"); got.Valid {
		t.Fatalf("s-free.flow_node_id after DeleteFlowRun(run-a) = %q, want NULL", got.String)
	}
	if got := flowNodeID("s-foreign"); !got.Valid || got.String != "impl" {
		t.Fatalf("s-foreign.flow_node_id after DeleteFlowRun(run-a) = %+v, want impl", got)
	}

	// 2. DeleteFlowNodeForRun(run-c, impl): s-shared is untouched, s-foreign is cleared because it
	// is run-c's node worker_session_id (active_flow_run_id stays run-b).
	if err := store.DeleteFlowNodeForRun(ctx, "run-c", "impl"); err != nil {
		t.Fatalf("DeleteFlowNodeForRun run-c/impl: %v", err)
	}
	if got := flowNodeCount("run-c"); got != 0 {
		t.Fatalf("run-c flow_nodes after DeleteFlowNodeForRun = %d, want 0", got)
	}
	if got := flowNodeID("s-shared"); !got.Valid || got.String != "impl" {
		t.Fatalf("s-shared.flow_node_id after DeleteFlowNodeForRun(run-c, impl) = %+v, want impl", got)
	}
	if got := flowNodeID("s-foreign"); got.Valid {
		t.Fatalf("s-foreign.flow_node_id after DeleteFlowNodeForRun(run-c, impl) = %q, want NULL", got.String)
	}
	if got := activeRunID("s-foreign"); !got.Valid || got.String != "run-b" {
		t.Fatalf("s-foreign.active_flow_run_id after DeleteFlowNodeForRun(run-c, impl) = %+v, want run-b", got)
	}

	// 3. Positive control: deleting the owning run's node clears s-shared.flow_node_id.
	if err := store.DeleteFlowNodeForRun(ctx, "run-b", "impl"); err != nil {
		t.Fatalf("DeleteFlowNodeForRun run-b/impl: %v", err)
	}
	if got := flowNodeCount("run-b"); got != 0 {
		t.Fatalf("run-b flow_nodes after DeleteFlowNodeForRun = %d, want 0", got)
	}
	if got := flowNodeID("s-shared"); got.Valid {
		t.Fatalf("s-shared.flow_node_id after DeleteFlowNodeForRun(run-b, impl) = %q, want NULL", got.String)
	}
}

// TestMigrationV9SanitizesLegacyFlowNodeOrphans proves the v9 flow_nodes rebuild sanitizes
// pre-existing dangling nullable foreign keys (project_id / worker_session_id /
// visual_manifest_sha256) to NULL and drops rows whose run_id no longer resolves, instead of
// failing db.Open.
func TestMigrationV9SanitizesLegacyFlowNodeOrphans(t *testing.T) {
	ctx := context.Background()
	tmp := isolateTestXDGEnv(t)
	dbPath := filepath.Join(tmp, "legacy-v8-orphans.db")

	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v8 fixture: %v", err)
	}
	for _, ddl := range []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`,
		schemaV1SQL,
		schemaV3KnowledgeProposalsSQL,
		schemaV4AppSettingsSQL,
		schemaV5KnowledgeProposalsSourcesSQL,
		schemaV6ProjectsDefaultLinksSQL,
		schemaV7LearningLoopSQL,
		`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_by TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_at INTEGER;`,
		`ALTER TABLE knowledge_proposals ADD COLUMN adjudication_json TEXT NOT NULL DEFAULT '{}';`,
		schemaV8SwarmAndQuotaSQL,
		`ALTER TABLE flow_nodes ADD COLUMN engine_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE flow_nodes ADD COLUMN model_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE flow_nodes ADD COLUMN effort TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE flow_nodes ADD COLUMN fallback_engine_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE flow_nodes ADD COLUMN fallback_model_id TEXT NOT NULL DEFAULT '';`,
		`ALTER TABLE flow_nodes ADD COLUMN fallback_effort TEXT NOT NULL DEFAULT '';`,
		`INSERT INTO schema_migrations(version, applied_at) VALUES (1,1700000000),(2,1700000001),(3,1700000002),(4,1700000003),(5,1700000004),(6,1700000005),(7,1700000006),(8,1700000007);`,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at) VALUES ('p-v8', 'PV8', 'app', 'V8 Proj', '/tmp/v8', 'blue', 1700000000);`,
		`INSERT INTO sessions(id, primary_project_id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at) VALUES ('s-v8', 'p-v8', 'V8 Session', 'flow', '/tmp/wt-v8', 'eng', 'mod', 'prof', 1700000000);`,
		`INSERT INTO attachments(sha256, mime_type, byte_size, storage_rel_path, created_at) VALUES ('att-v8', 'application/json', 12, 'blobs/att-v8', 1700000000);`,
		`INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('run-v8-a', 'p-v8', 'V8 Run A', 'completed', 1700000000);`,
		`INSERT INTO flow_runs(id, primary_project_id, title, status, created_at) VALUES ('run-v8-c', 'p-v8', 'V8 Run C', 'completed', 1700000002);`,
		`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, prompt_spec, worker_session_id, status, resolution_state, consecutive_gate_failures, visual_manifest_sha256, updated_at, engine_id, model_id, effort, fallback_engine_id, fallback_model_id, fallback_effort) VALUES ('node-ok', 'run-v8-a', 1, 'agent', 'p-v8', 'Node OK', 'spec-ok', 's-v8', 'done', 'unresolved', 0, 'att-v8', 1700000010, 'eng-a', 'mod-a', 'high', 'eng-f', 'mod-f', 'low');`,
	} {
		if _, execErr := rawDB.ExecContext(ctx, ddl); execErr != nil {
			cerr := rawDB.Close()
			t.Fatalf("seed v8 DDL failed: %v", errors.Join(execErr, cerr))
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB: %v", err)
	}

	// Dangling FKs can only be seeded with foreign_keys=0, mirroring the v5 orphan fixture.
	orphanDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=foreign_keys(0)"))
	if err != nil {
		t.Fatalf("sql.Open orphan seed conn: %v", err)
	}
	for _, dml := range []string{
		`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, prompt_spec, worker_session_id, status, resolution_state, consecutive_gate_failures, visual_manifest_sha256, updated_at) VALUES ('node-orphan', 'run-v8-c', 1, 'agent', 'deleted-proj', 'Orphan Node', 'spec-orphan', 'deleted-sess', 'done', 'unresolved', 0, 'deadbeef-sha', 1700000020);`,
		`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status, updated_at) VALUES ('node-no-run', 'deleted-run', 1, 'agent', 'p-v8', 'Node Without Run', 'pending', 1700000030);`,
	} {
		if _, execErr := orphanDB.ExecContext(ctx, dml); execErr != nil {
			cerr := orphanDB.Close()
			t.Fatalf("seed orphaned v8 flow_nodes row: %v", errors.Join(execErr, cerr))
		}
	}
	if err := orphanDB.Close(); err != nil {
		t.Fatalf("close orphanDB: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700009500, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open (v8 -> v9) with legacy orphans: %v", err)
	}
	closed := false
	defer func() {
		if closed {
			return
		}
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()

	if got := v9PrimaryKeyColumns(t, store.Reader(), "flow_nodes"); !slices.Equal(got, []string{"run_id", "id"}) {
		t.Fatalf("upgraded flow_nodes primary key = %v, want [run_id id]", got)
	}
	if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
		t.Fatalf("post-upgrade PRAGMA foreign_key_check returned %d row(s), want 0", got)
	}

	// The dangling-run_id row is dropped; the two resolvable rows survive.
	var nodeCount, noRunCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodeCount); err != nil {
		t.Fatalf("count upgraded flow_nodes: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM flow_nodes WHERE id = 'node-no-run';`).Scan(&noRunCount); err != nil {
		t.Fatalf("count node-no-run: %v", err)
	}
	if nodeCount != 2 || noRunCount != 0 {
		t.Fatalf("upgraded flow_nodes = %d rows with %d node-no-run rows, want 2 and 0", nodeCount, noRunCount)
	}

	// Valid nullable FKs are preserved verbatim.
	var (
		okProject, okWorker, okManifest sql.NullString
		okTitle, okPrompt               string
		okUpdatedAt                     int64
		okEngine, okModel, okEffort     string
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT project_id, worker_session_id, visual_manifest_sha256, title, prompt_spec, updated_at,
		       engine_id, model_id, effort
		FROM flow_nodes WHERE run_id = 'run-v8-a' AND id = 'node-ok';`).Scan(
		&okProject, &okWorker, &okManifest, &okTitle, &okPrompt, &okUpdatedAt,
		&okEngine, &okModel, &okEffort); err != nil {
		t.Fatalf("query migrated node-ok: %v", err)
	}
	if !okProject.Valid || okProject.String != "p-v8" ||
		!okWorker.Valid || okWorker.String != "s-v8" ||
		!okManifest.Valid || okManifest.String != "att-v8" ||
		okTitle != "Node OK" || okPrompt != "spec-ok" || okUpdatedAt != 1700000010 ||
		okEngine != "eng-a" || okModel != "mod-a" || okEffort != "high" {
		t.Fatalf("migrated node-ok mismatch: project=%+v worker=%+v manifest=%+v title=%q prompt=%q updatedAt=%d engine=%q model=%q effort=%q",
			okProject, okWorker, okManifest, okTitle, okPrompt, okUpdatedAt, okEngine, okModel, okEffort)
	}

	// Dangling nullable FKs are sanitized to NULL while every other column survives.
	var (
		orphProject, orphWorker, orphManifest sql.NullString
		orphTitle, orphPrompt, orphStatus     string
		orphUpdatedAt                         int64
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT project_id, worker_session_id, visual_manifest_sha256, title, prompt_spec, status, updated_at
		FROM flow_nodes WHERE run_id = 'run-v8-c' AND id = 'node-orphan';`).Scan(
		&orphProject, &orphWorker, &orphManifest, &orphTitle, &orphPrompt, &orphStatus,
		&orphUpdatedAt); err != nil {
		t.Fatalf("query migrated node-orphan: %v", err)
	}
	if orphProject.Valid || orphWorker.Valid || orphManifest.Valid {
		t.Fatalf("orphaned FKs not sanitized: project=%+v worker=%+v manifest=%+v, want all NULL",
			orphProject, orphWorker, orphManifest)
	}
	if orphTitle != "Orphan Node" || orphPrompt != "spec-orphan" || orphStatus != "done" || orphUpdatedAt != 1700000020 {
		t.Fatalf("node-orphan non-FK columns mismatch: title=%q prompt=%q status=%q updatedAt=%d",
			orphTitle, orphPrompt, orphStatus, orphUpdatedAt)
	}
}

func TestMigrationV10PasskeysAndSharedDrafts(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	if CurrentSchemaVersion < 10 {
		t.Fatalf("CurrentSchemaVersion = %d, want >= 10", CurrentSchemaVersion)
	}

	// 1. Passkey CRUD lifecycle.
	if cnt, err := store.CountPasskeys(ctx); err != nil || cnt != 0 {
		t.Fatalf("initial CountPasskeys = (%d, %v), want (0, nil)", cnt, err)
	}
	pk := PasskeyRecord{
		ID:            "cred-id-1",
		Name:          "Laptop Touch ID",
		PublicKeyCOSE: []byte{0xa1, 0x01, 0x02},
		Alg:           -7,
		AAGUID:        "00000000-0000-0000-0000-000000000000",
		Transports:    []string{"internal", "hybrid"},
		SignCount:     1,
		CreatedAt:     1700000100,
	}
	if err := store.CreatePasskey(ctx, pk); err != nil {
		t.Fatalf("CreatePasskey: %v", err)
	}
	if cnt, err := store.CountPasskeys(ctx); err != nil || cnt != 1 {
		t.Fatalf("CountPasskeys after create = (%d, %v), want (1, nil)", cnt, err)
	}
	gotPK, found, err := store.GetPasskey(ctx, "cred-id-1")
	if err != nil || !found || gotPK.Name != "Laptop Touch ID" || gotPK.SignCount != 1 || len(gotPK.Transports) != 2 {
		t.Fatalf("GetPasskey = (%+v, found=%v, err=%v)", gotPK, found, err)
	}
	if renamed, err := store.RenamePasskey(ctx, "cred-id-1", "Work Key"); err != nil || !renamed {
		t.Fatalf("RenamePasskey = (%v, %v), want (true, nil)", renamed, err)
	}
	if err := store.UpdatePasskeyUsage(ctx, "cred-id-1", 5, 1700000200); err != nil {
		t.Fatalf("UpdatePasskeyUsage: %v", err)
	}
	listPK, err := store.ListPasskeys(ctx)
	if err != nil || len(listPK) != 1 || listPK[0].Name != "Work Key" || listPK[0].SignCount != 5 || listPK[0].LastUsedAt == nil || *listPK[0].LastUsedAt != 1700000200 {
		t.Fatalf("ListPasskeys after update = (%+v, err=%v)", listPK, err)
	}
	if deleted, err := store.DeletePasskey(ctx, "cred-id-1"); err != nil || !deleted {
		t.Fatalf("DeletePasskey = (%v, %v), want (true, nil)", deleted, err)
	}
	if cnt, err := store.CountPasskeys(ctx); err != nil || cnt != 0 {
		t.Fatalf("CountPasskeys after delete = (%d, %v), want (0, nil)", cnt, err)
	}

	// 2. Prompt draft CRUD: preserves original created_at & orders deterministically by created_at DESC, id ASC.
	if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-older",
		PayloadJSON: `{"id":"draft-older","text":"first"}`,
		CreatedAt:   1000,
		UpdatedAt:   1000,
	}); err != nil {
		t.Fatalf("UpsertPromptDraft older: %v", err)
	}
	if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-newer",
		PayloadJSON: `{"id":"draft-newer","text":"second"}`,
		CreatedAt:   2000,
		UpdatedAt:   2000,
	}); err != nil {
		t.Fatalf("UpsertPromptDraft newer: %v", err)
	}
	// Editing draft-older bumps updated_at but must preserve created_at=1000 and keep draft-newer first!
	if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-older",
		PayloadJSON: `{"id":"draft-older","text":"first edited"}`,
		CreatedAt:   9999,
		UpdatedAt:   5000,
	}); err != nil {
		t.Fatalf("UpsertPromptDraft older update: %v", err)
	}
	// Stale updated_at must NOT overwrite newer content.
	if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-older",
		PayloadJSON: `{"id":"draft-older","text":"stale"}`,
		CreatedAt:   1000,
		UpdatedAt:   3000,
	}); err != nil {
		t.Fatalf("UpsertPromptDraft stale: %v", err)
	}
	drafts, err := store.ListPromptDrafts(ctx, 50)
	if err != nil || len(drafts) != 2 {
		t.Fatalf("ListPromptDrafts = (%+v, %v), want len 2", drafts, err)
	}
	if drafts[0].ID != "draft-newer" || drafts[1].ID != "draft-older" || drafts[1].CreatedAt != 1000 || !strings.Contains(drafts[1].PayloadJSON, "first edited") {
		t.Fatalf("prompt drafts order/content mismatch: %+v", drafts)
	}
	if deleted, err := store.DeletePromptDraft(ctx, "draft-older"); err != nil || !deleted {
		t.Fatalf("DeletePromptDraft = (%v, %v), want (true, nil)", deleted, err)
	}

	// 3. Session unsent reply inputs CRUD.
	if err := store.UpsertSessionDraftInput(ctx, SessionDraftInputRecord{
		SessionID:       "sess-1",
		Text:            "unsent reply v1",
		AttachmentsJSON: `[]`,
		UpdatedAt:       2000,
	}); err != nil {
		t.Fatalf("UpsertSessionDraftInput v1: %v", err)
	}
	// Stale write ignored.
	if err := store.UpsertSessionDraftInput(ctx, SessionDraftInputRecord{
		SessionID:       "sess-1",
		Text:            "stale reply",
		AttachmentsJSON: `[]`,
		UpdatedAt:       1500,
	}); err != nil {
		t.Fatalf("UpsertSessionDraftInput stale: %v", err)
	}
	inputs, err := store.ListSessionDraftInputs(ctx, 100)
	if err != nil || len(inputs) != 1 || inputs[0].SessionID != "sess-1" || inputs[0].Text != "unsent reply v1" {
		t.Fatalf("ListSessionDraftInputs = (%+v, %v)", inputs, err)
	}
	if deleted, err := store.DeleteSessionDraftInput(ctx, "sess-1"); err != nil || !deleted {
		t.Fatalf("DeleteSessionDraftInput = (%v, %v), want (true, nil)", deleted, err)
	}
}

func TestStorageRetentionDBHelpers(t *testing.T) {
	store, blobStore, clk := openTestStore(t)
	ctx := context.Background()
	nowUnix := clk.Now().Unix()

	// 1. UserSettings round-trip for the 5 new retention fields.
	us := config.DefaultUserSettings()
	us.ArchivedSessionRetentionHours = 720
	us.SwarmRetentionHours = 48
	us.BlobGCGraceHours = 96
	us.CheckpointRetentionHours = 120
	us.CacheRetentionHours = 24
	if err := store.SaveUserSettings(ctx, us, nowUnix); err != nil {
		t.Fatalf("SaveUserSettings: %v", err)
	}
	loaded, found, err := store.LoadUserSettings(ctx)
	if err != nil || !found {
		t.Fatalf("LoadUserSettings = (found=%v, err=%v)", found, err)
	}
	if loaded.ArchivedSessionRetentionHours != 720 ||
		loaded.SwarmRetentionHours != 48 ||
		loaded.BlobGCGraceHours != 96 ||
		loaded.CheckpointRetentionHours != 120 ||
		loaded.CacheRetentionHours != 24 {
		t.Fatalf("loaded storage retention fields mismatch: %+v", loaded)
	}

	// 2. PurgeExpiredArchivedSessions honors TTL and active-work guards.
	insertSess := func(id, state, wt, branch string, updatedAt int64) {
		t.Helper()
		var brPtr *string
		if branch != "" {
			b := branch
			brPtr = &b
		}
		if err := store.InsertSession(ctx, SessionRecord{
			ID: id, Title: id, Source: "web", WorktreePath: wt, GitBranch: brPtr,
			EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
			AttentionState: state, UpdatedAt: updatedAt,
		}); err != nil {
			t.Fatalf("InsertSession %s: %v", id, err)
		}
	}
	oldAt := nowUnix - 100*3600
	freshAt := nowUnix - 10*3600
	insertSess("arch-expired", "archived", "/tmp/wt-exp", "ace/arch-expired", oldAt)
	insertSess("arch-fresh", "archived", "/tmp/wt-fresh", "ace/arch-fresh", freshAt)
	insertSess("idle-old", "idle", "/tmp/wt-idle", "", oldAt)
	insertSess("arch-queued", "archived", "/tmp/wt-queued", "", oldAt)
	insertSess("arch-active-flow", "archived", "/tmp/wt-flow", "", oldAt)
	insertSess("arch-active-swarm", "archived", "/tmp/wt-swarm", "", oldAt)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
		VALUES ('pq-1', 'arch-queued', 'act', 'pending prompt', '[]', 1, ?);`, nowUnix); err != nil {
		t.Fatalf("insert prompt_queue: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, title, origin_session_id, current_wave, total_waves, status, created_at)
		VALUES ('fr-active', 'Active Flow', 'arch-active-flow', 1, 1, 'running', ?);`, nowUnix); err != nil {
		t.Fatalf("insert active flow_run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO swarm_runs(id, origin_session_id, kind, preset, title, goal, status, created_at)
		VALUES ('sw-active', 'arch-active-swarm', 'review', 'review', 'Active Swarm', 'goal', 'running', ?);`, nowUnix); err != nil {
		t.Fatalf("insert active swarm_run: %v", err)
	}

	// Retention <= 0 is disabled (0 rows purged).
	if purged, err := store.PurgeExpiredArchivedSessions(ctx, nowUnix, 0); err != nil || len(purged) != 0 {
		t.Fatalf("PurgeExpiredArchivedSessions(0) = (%+v, %v), want empty", purged, err)
	}
	// Retention 72h purges ONLY arch-expired.
	purged, err := store.PurgeExpiredArchivedSessions(ctx, nowUnix, 72*3600)
	if err != nil {
		t.Fatalf("PurgeExpiredArchivedSessions(72h): %v", err)
	}
	if len(purged) != 1 || purged[0].ID != "arch-expired" || purged[0].WorktreePath != "/tmp/wt-exp" || purged[0].GitBranch == nil || *purged[0].GitBranch != "ace/arch-expired" {
		t.Fatalf("PurgeExpiredArchivedSessions(72h) = %+v, want [arch-expired]", purged)
	}

	// 3. ListLiveSessionIDs and ListLiveWorktreePaths reflect surviving rows.
	liveIDs, err := store.ListLiveSessionIDs(ctx)
	if err != nil {
		t.Fatalf("ListLiveSessionIDs: %v", err)
	}
	if liveIDs["arch-expired"] || !liveIDs["arch-fresh"] || !liveIDs["idle-old"] || !liveIDs["arch-queued"] {
		t.Fatalf("ListLiveSessionIDs = %+v", liveIDs)
	}
	liveWTs, err := store.ListLiveWorktreePaths(ctx)
	if err != nil {
		t.Fatalf("ListLiveWorktreePaths: %v", err)
	}
	if slices.Contains(liveWTs, "/tmp/wt-exp") || !slices.Contains(liveWTs, "/tmp/wt-fresh") || !slices.Contains(liveWTs, "/tmp/wt-idle") {
		t.Fatalf("ListLiveWorktreePaths = %v", liveWTs)
	}

	// 4. GCOrphanedBlobFiles deletes only old untracked blob files.
	trackedBlob, err := blobStore.PutBytes(ctx, []byte("tracked-blob-payload"), "text/plain")
	if err != nil {
		t.Fatalf("blobStore.PutBytes tracked: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO attachments(sha256, mime_type, byte_size, compression, storage_rel_path, created_at)
		VALUES (?, ?, ?, ?, ?, ?);`,
		trackedBlob.SHA256, trackedBlob.MIMEType, trackedBlob.ByteSize, trackedBlob.Compression, trackedBlob.StorageRelPath, nowUnix-200*3600,
	); err != nil {
		t.Fatalf("insert tracked attachment: %v", err)
	}
	trackedPath := filepath.Join(blobStore.Root(), filepath.FromSlash(trackedBlob.StorageRelPath))
	oldTime := time.Unix(nowUnix-100*3600, 0).UTC()
	freshTime := time.Unix(nowUnix-2*3600, 0).UTC()
	if err := os.Chtimes(trackedPath, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes tracked blob: %v", err)
	}
	orphanOld, err := blobStore.PutBytes(ctx, []byte("orphan-old-blob-payload"), "text/plain")
	if err != nil {
		t.Fatalf("blobStore.PutBytes orphanOld: %v", err)
	}
	orphanOldPath := filepath.Join(blobStore.Root(), filepath.FromSlash(orphanOld.StorageRelPath))
	if err := os.Chtimes(orphanOldPath, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes orphanOld: %v", err)
	}
	orphanFresh, err := blobStore.PutBytes(ctx, []byte("orphan-fresh-blob-payload"), "text/plain")
	if err != nil {
		t.Fatalf("blobStore.PutBytes orphanFresh: %v", err)
	}
	orphanFreshPath := filepath.Join(blobStore.Root(), filepath.FromSlash(orphanFresh.StorageRelPath))
	if err := os.Chtimes(orphanFreshPath, freshTime, freshTime); err != nil {
		t.Fatalf("chtimes orphanFresh: %v", err)
	}

	delCount, delBytes, err := store.GCOrphanedBlobFiles(ctx, nowUnix, 24*3600)
	if err != nil {
		t.Fatalf("GCOrphanedBlobFiles: %v", err)
	}
	if delCount != 1 || delBytes <= 0 {
		t.Fatalf("GCOrphanedBlobFiles = (%d, %d), want (1, >0)", delCount, delBytes)
	}
	if _, serr := os.Stat(orphanOldPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected orphanOldPath removed, err=%v", serr)
	}
	if _, serr := os.Stat(orphanFreshPath); serr != nil {
		t.Fatalf("expected orphanFreshPath preserved, err=%v", serr)
	}
	if _, serr := os.Stat(trackedPath); serr != nil {
		t.Fatalf("expected trackedBlob preserved, err=%v", serr)
	}

	// 5. PruneResolvedOutbox deletes only old resolved rows and preserves pending & fresh resolved.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO outbox_notifications(event_dedup_key, external_upsert_key, tier, payload_json, resolved_at) VALUES
		('k-old-res', 'u1', 1, '{}', ?),
		('k-fresh-res', 'u2', 1, '{}', ?),
		('k-old-pend', 'u3', 1, '{}', NULL);`,
		oldAt, freshAt); err != nil {
		t.Fatalf("insert outbox fixtures: %v", err)
	}
	prunedOutbox, err := store.PruneResolvedOutbox(ctx, nowUnix-48*3600)
	if err != nil || prunedOutbox != 1 {
		t.Fatalf("PruneResolvedOutbox = (%d, %v), want (1, nil)", prunedOutbox, err)
	}

	// 6. CheckpointWAL succeeds cleanly.
	if err := store.CheckpointWAL(ctx); err != nil {
		t.Fatalf("CheckpointWAL: %v", err)
	}
}

// TestAutoArchivedSessionPurgeHonorsArchiveTimestamp proves that a session auto-archived while
// archived_session_retention_hours <= session_auto_archive_hours is NOT purged on the next
// janitor tick (its preserved updated_at is far older than the archive retention window) and is
// purged only once nowUnix - archivedAt >= archivedRetentionSec.
func TestAutoArchivedSessionPurgeHonorsArchiveTimestamp(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p1", "P1")
	baseUnix := clk.Now().Unix()

	const (
		autoArchiveRetentionSec int64 = 48 * 3600
		archivedRetentionSec    int64 = 24 * 3600 // <= auto-archive retention: the purge-on-next-tick trap
	)
	oldTS := baseUnix - autoArchiveRetentionSec - 3600 // idle far longer than the archive retention window

	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "sess-auto-archived",
		PrimaryProjectID:  strPtr("p1"),
		Title:             "auto archived session",
		Source:            "web",
		WorktreePath:      "/tmp/wt-auto-archived",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         oldTS,
	}); err != nil {
		t.Fatalf("InsertSession sess-auto-archived: %v", err)
	}

	archiveAt := baseUnix + 10
	archived, err := store.AutoArchiveExpiredSessions(ctx, archiveAt, autoArchiveRetentionSec)
	if err != nil {
		t.Fatalf("AutoArchiveExpiredSessions: %v", err)
	}
	if len(archived) != 1 || archived[0] != "sess-auto-archived" {
		t.Fatalf("AutoArchiveExpiredSessions = %v, want [sess-auto-archived]", archived)
	}

	// sessions.updated_at MUST be preserved by auto-archive.
	var state string
	var updatedAt int64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, updated_at FROM sessions WHERE id = 'sess-auto-archived';`,
	).Scan(&state, &updatedAt); err != nil {
		t.Fatalf("query auto-archived session: %v", err)
	}
	if state != "archived" || updatedAt != oldTS {
		t.Fatalf("auto-archived session = (%q, %d), want ('archived', %d)", state, updatedAt, oldTS)
	}

	// The auto-archive ledger must stamp the archive instant in the same transaction.
	ledger := map[string]int64{}
	found, err := store.LoadAppSettingJSON(ctx, sessionAutoArchivedAtKey, &ledger)
	if err != nil || !found {
		t.Fatalf("LoadAppSettingJSON(%s) = (found=%v, err=%v)", sessionAutoArchivedAtKey, found, err)
	}
	if ledger["sess-auto-archived"] != archiveAt {
		t.Fatalf("auto-archive ledger = %+v, want sess-auto-archived=%d", ledger, archiveAt)
	}

	// Next tick: the archived retention window is much shorter than the stale updated_at age, yet
	// the session was archived moments ago, so it MUST NOT be purged.
	for _, now := range []int64{archiveAt + 1, archiveAt + archivedRetentionSec - 1} {
		purged, perr := store.PurgeExpiredArchivedSessions(ctx, now, archivedRetentionSec)
		if perr != nil {
			t.Fatalf("PurgeExpiredArchivedSessions(now=%d): %v", now, perr)
		}
		if len(purged) != 0 {
			t.Fatalf("PurgeExpiredArchivedSessions(now=%d) = %+v, want none", now, purged)
		}
		var live int
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = 'sess-auto-archived';`).Scan(&live); qerr != nil {
			t.Fatalf("count surviving session (now=%d): %v", now, qerr)
		}
		if live != 1 {
			t.Fatalf("session row count (now=%d) = %d, want 1", now, live)
		}
	}

	// Only once nowUnix - archivedAt >= archivedRetentionSec may it be purged.
	purged, err := store.PurgeExpiredArchivedSessions(ctx, archiveAt+archivedRetentionSec, archivedRetentionSec)
	if err != nil {
		t.Fatalf("PurgeExpiredArchivedSessions(final): %v", err)
	}
	if len(purged) != 1 || purged[0].ID != "sess-auto-archived" {
		t.Fatalf("PurgeExpiredArchivedSessions(final) = %+v, want [sess-auto-archived]", purged)
	}

	// The purged session ID must be pruned from the auto-archive ledger.
	var ledgerRows int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM app_settings WHERE key = ?;`, sessionAutoArchivedAtKey,
	).Scan(&ledgerRows); err != nil {
		t.Fatalf("count auto-archive ledger rows: %v", err)
	}
	if ledgerRows != 0 {
		t.Fatalf("auto-archive ledger row count = %d, want 0 after purge", ledgerRows)
	}
}

// TestGCOrphanedBlobFilesProtectsCASReferences proves that orphan-file GC never unlinks a CAS
// blob still referenced by swarm_entries.payload_blob_sha256 or
// swarm_members.spilled_blob_hashes_json even when the attachments row is missing, while still
// pruning a genuinely unreferenced aged orphan.
func TestGCOrphanedBlobFilesProtectsCASReferences(t *testing.T) {
	store, blobStore, clk := openTestStore(t)
	ctx := context.Background()
	nowUnix := clk.Now().Unix()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO swarm_runs(id, primary_project_id, kind, title, goal, worktree_path, status, created_at)
		VALUES ('swarm-gc-1', NULL, 'review', 'swarm gc 1', 'goal', '', 'done', ?);`, nowUnix,
	); err != nil {
		t.Fatalf("seed swarm_runs: %v", err)
	}

	putAgedBlob := func(payload string) (blobs.Record, string) {
		t.Helper()
		rec, err := blobStore.PutBytes(ctx, []byte(payload), "text/plain")
		if err != nil {
			t.Fatalf("blobStore.PutBytes(%q): %v", payload, err)
		}
		fullPath := filepath.Join(blobStore.Root(), filepath.FromSlash(rec.StorageRelPath))
		oldTime := time.Unix(nowUnix-100*3600, 0).UTC()
		if err := os.Chtimes(fullPath, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %s: %v", fullPath, err)
		}
		return rec, fullPath
	}

	// None of these blobs has an attachments row, so all three look like crash orphans to GC.
	memberBlob, memberPath := putAgedBlob("swarm-member-spilled-payload")
	entryBlob, entryPath := putAgedBlob("swarm-entry-payload-blob")
	_, orphanPath := putAgedBlob("true-unreferenced-orphan-payload")

	memberHashes, err := NormalizeHashListJSON([]string{memberBlob.SHA256})
	if err != nil {
		t.Fatalf("NormalizeHashListJSON: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO swarm_members(run_id, member_id, title, role_kind, engine_id, model_id, status, spilled_blob_hashes_json)
		VALUES ('swarm-gc-1', 'm-1', 'Member 1', 'lens', 'eng', 'mod', 'done', ?);`,
		memberHashes,
	); err != nil {
		t.Fatalf("seed swarm_members: %v", err)
	}

	// swarm_entries.payload_blob_sha256 carries a FK to attachments, so a dangling reference can
	// only be seeded with foreign_keys=0, mirroring the other orphan fixtures in this suite.
	orphanDB, err := sql.Open(DriverName, sqliteFileURI(store.dbPath, "_pragma=foreign_keys(0)"))
	if err != nil {
		t.Fatalf("sql.Open orphan seed conn: %v", err)
	}
	if _, err := orphanDB.ExecContext(ctx, `
		INSERT INTO swarm_entries(run_id, member_id, entry_kind, payload_blob_sha256, created_at)
		VALUES ('swarm-gc-1', 'm-1', 'finding', ?, ?);`, entryBlob.SHA256, nowUnix,
	); err != nil {
		cerr := orphanDB.Close()
		t.Fatalf("seed swarm_entries: %v", errors.Join(err, cerr))
	}
	if cerr := orphanDB.Close(); cerr != nil {
		t.Fatalf("close orphan seed conn: %v", cerr)
	}

	delCount, delBytes, err := store.GCOrphanedBlobFiles(ctx, nowUnix, 24*3600)
	if err != nil {
		t.Fatalf("GCOrphanedBlobFiles: %v", err)
	}
	if delCount != 1 || delBytes <= 0 {
		t.Fatalf("GCOrphanedBlobFiles = (%d, %d), want (1, >0) (only the true orphan)", delCount, delBytes)
	}
	if _, serr := os.Stat(memberPath); serr != nil {
		t.Fatalf("expected swarm_members.spilled_blob_hashes_json blob preserved: %v", serr)
	}
	if _, serr := os.Stat(entryPath); serr != nil {
		t.Fatalf("expected swarm_entries.payload_blob_sha256 blob preserved: %v", serr)
	}
	if _, serr := os.Stat(orphanPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected unreferenced aged orphan blob removed, err=%v", serr)
	}
}

// TestListLiveWorktreePathsIncludesSwarmRuns proves live swarm run worktrees are protected from
// worktree cleanup alongside session and flow node worktrees.
func TestListLiveWorktreePathsIncludesSwarmRuns(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	nowUnix := clk.Now().Unix()

	seedProject(t, store, "p1", "P1")
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, primary_project_id, title, current_wave, total_waves, status, created_at)
		VALUES ('run-wt-1', 'p1', 'run wt 1', 1, 1, 'running', ?);`, nowUnix,
	); err != nil {
		t.Fatalf("seed flow_runs: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, worktree_path, title, status, updated_at)
		VALUES ('n-wt-1', 'run-wt-1', 1, 'agent', 'p1', '/tmp/wt-flow-node', 'Node wt', 'done', ?);`, nowUnix,
	); err != nil {
		t.Fatalf("seed flow_nodes: %v", err)
	}
	if err := store.InsertSession(ctx, SessionRecord{
		ID:                "sess-wt-1",
		PrimaryProjectID:  strPtr("p1"),
		Title:             "session worktree",
		Source:            "web",
		WorktreePath:      "/tmp/wt-session",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "running",
		UpdatedAt:         nowUnix,
	}); err != nil {
		t.Fatalf("InsertSession sess-wt-1: %v", err)
	}
	for _, sr := range []struct{ id, wt string }{
		{"swarm-wt-1", "/tmp/wt-swarm-run"},
		{"swarm-wt-empty", ""},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO swarm_runs(id, primary_project_id, kind, title, goal, worktree_path, status, created_at)
			VALUES (?, 'p1', 'review', ?, 'goal', ?, 'running', ?);`, sr.id, sr.id, sr.wt, nowUnix,
		); err != nil {
			t.Fatalf("seed swarm_runs %s: %v", sr.id, err)
		}
	}

	paths, err := store.ListLiveWorktreePaths(ctx)
	if err != nil {
		t.Fatalf("ListLiveWorktreePaths: %v", err)
	}
	for _, want := range []string{"/tmp/wt-session", "/tmp/wt-flow-node", "/tmp/wt-swarm-run"} {
		if !slices.Contains(paths, want) {
			t.Fatalf("ListLiveWorktreePaths = %v, missing %q", paths, want)
		}
	}
	if slices.Contains(paths, "") {
		t.Fatalf("ListLiveWorktreePaths = %v, must not contain an empty worktree path", paths)
	}
}

// mustBeginTx starts a writer transaction that is rolled back at test cleanup unless committed.
func mustBeginTx(t *testing.T, s *Store) *sql.Tx {
	t.Helper()
	tx, err := s.Writer().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	t.Cleanup(func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			t.Errorf("rollback tx: %v", rerr)
		}
	})
	return tx
}

func TestSchemaV11SessionCreateIdempotencyAndConsumedDrafts(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	// --- 1. Fresh open reaches the current schema version and materializes the table plus both indexes. ---
	if CurrentSchemaVersion != 16 {
		t.Fatalf("CurrentSchemaVersion = %d, want 16", CurrentSchemaVersion)
	}
	var (
		maxVer   int
		migCount int
	)
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
		t.Fatalf("schema_migrations = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
	}
	var tableSQL string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'session_create_idempotency';`).Scan(&tableSQL); err != nil {
		t.Fatalf("query session_create_idempotency DDL: %v", err)
	}
	for _, want := range []string{
		"idempotency_key", "session_id", "draft_id", "request_hash", "created_at",
		"REFERENCES sessions(id) ON DELETE CASCADE",
	} {
		if !strings.Contains(tableSQL, want) {
			t.Fatalf("session_create_idempotency DDL missing %q: %s", want, tableSQL)
		}
	}
	idxRows, err := store.Reader().QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'session_create_idempotency';`)
	if err != nil {
		t.Fatalf("query session_create_idempotency indexes: %v", err)
	}
	indexNames := make([]string, 0, 2)
	for idxRows.Next() {
		var name string
		if serr := idxRows.Scan(&name); serr != nil {
			t.Fatalf("scan index name: %v", serr)
		}
		indexNames = append(indexNames, name)
	}
	if rerr := idxRows.Err(); rerr != nil {
		t.Fatalf("iterate index names: %v", rerr)
	}
	if cerr := idxRows.Close(); cerr != nil {
		t.Fatalf("close index rows: %v", cerr)
	}
	for _, want := range []string{
		"idx_session_create_idempotency_session",
		"idx_session_create_idempotency_hash_created",
	} {
		if !slices.Contains(indexNames, want) {
			t.Fatalf("session_create_idempotency indexes = %v, missing %q", indexNames, want)
		}
	}

	countIdem := func() int {
		t.Helper()
		var n int
		if cerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM session_create_idempotency;`).Scan(&n); cerr != nil {
			t.Fatalf("count session_create_idempotency: %v", cerr)
		}
		return n
	}
	countIdemFor := func(sessionID string) int {
		t.Helper()
		var n int
		if cerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM session_create_idempotency WHERE session_id = ?;`, sessionID).Scan(&n); cerr != nil {
			t.Fatalf("count session_create_idempotency for %s: %v", sessionID, cerr)
		}
		return n
	}
	countDrafts := func() int {
		t.Helper()
		var n int
		if cerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM prompt_drafts;`).Scan(&n); cerr != nil {
			t.Fatalf("count prompt_drafts: %v", cerr)
		}
		return n
	}
	setTurnCount := func(id string, n int) {
		t.Helper()
		if _, uerr := store.Writer().ExecContext(ctx,
			`UPDATE sessions SET turn_count = ? WHERE id = ?;`, n, id); uerr != nil {
			t.Fatalf("update turn_count %s: %v", id, uerr)
		}
	}

	// --- 2. Recording deduplicated keys and resolving them (reader pool and tx). ---
	seedSession(t, store, "sess-idem-1", nil, "idem one", "running")
	seedSession(t, store, "sess-idem-2", nil, "idem two", "idle")
	setTurnCount("sess-idem-1", 1)

	recTx := mustBeginTx(t, store)
	if rerr := store.RecordSessionCreateIdempotencyTx(ctx, recTx, "sess-idem-1", "draft-consumed", "hash-abc",
		[]string{" key-1 ", "key-2", "key-1", "", "   "}, 1700000500); rerr != nil {
		t.Fatalf("RecordSessionCreateIdempotencyTx: %v", rerr)
	}
	if cerr := recTx.Commit(); cerr != nil {
		t.Fatalf("commit record tx: %v", cerr)
	}
	if n := countIdem(); n != 2 {
		t.Fatalf("session_create_idempotency rows = %d, want 2 (trimmed + deduplicated)", n)
	}

	// A consumed-draft key is recorded for the session that consumed it.
	consumeTx := mustBeginTx(t, store)
	if rerr := store.RecordSessionCreateIdempotencyTx(ctx, consumeTx, "sess-idem-1", "draft-consumed", "hash-consume",
		[]string{"draft:draft-consumed"}, 1700000600); rerr != nil {
		t.Fatalf("RecordSessionCreateIdempotencyTx draft key: %v", rerr)
	}
	if cerr := consumeTx.Commit(); cerr != nil {
		t.Fatalf("commit draft key tx: %v", cerr)
	}

	// A request hash without any client key falls back to the synthetic "session:<id>" key.
	hashOnlyTx := mustBeginTx(t, store)
	if rerr := store.RecordSessionCreateIdempotencyTx(ctx, hashOnlyTx, "sess-idem-2", "", "hash-only", nil, 1700000700); rerr != nil {
		t.Fatalf("RecordSessionCreateIdempotencyTx hash-only: %v", rerr)
	}
	if cerr := hashOnlyTx.Commit(); cerr != nil {
		t.Fatalf("commit hash-only tx: %v", cerr)
	}

	// No keys and no request hash is a no-op.
	noopTx := mustBeginTx(t, store)
	if rerr := store.RecordSessionCreateIdempotencyTx(ctx, noopTx, "sess-idem-2", "", "  ", []string{"", "   "}, 1700000800); rerr != nil {
		t.Fatalf("RecordSessionCreateIdempotencyTx no-op: %v", rerr)
	}
	if cerr := noopTx.Commit(); cerr != nil {
		t.Fatalf("commit no-op tx: %v", cerr)
	}
	if n := countIdem(); n != 4 {
		t.Fatalf("session_create_idempotency rows = %d, want 4 (2 client keys + draft key + synthetic key)", n)
	}
	if rerr := store.RecordSessionCreateIdempotencyTx(ctx, nil, "sess-idem-1", "", "hash-x", []string{"k"}, 1700000801); rerr == nil {
		t.Fatal("RecordSessionCreateIdempotencyTx(nil tx) = nil error, want error")
	}

	if sid, found, lerr := store.LookupSessionCreateIdempotency(ctx, []string{"  ", "nope", " key-2 "}); lerr != nil || !found || sid != "sess-idem-1" {
		t.Fatalf("LookupSessionCreateIdempotency hit = (%q, %v, %v), want (sess-idem-1, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupSessionCreateIdempotency(ctx, []string{"nope", "", "   "}); lerr != nil || found || sid != "" {
		t.Fatalf("LookupSessionCreateIdempotency miss = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupSessionCreateIdempotency(ctx, []string{"session:sess-idem-2"}); lerr != nil || !found || sid != "sess-idem-2" {
		t.Fatalf("LookupSessionCreateIdempotency synthetic key = (%q, %v, %v), want (sess-idem-2, true, nil)", sid, found, lerr)
	}
	lookTx := mustBeginTx(t, store)
	if sid, found, lerr := store.LookupSessionCreateIdempotencyTx(ctx, lookTx, []string{"key-1"}); lerr != nil || !found || sid != "sess-idem-1" {
		t.Fatalf("LookupSessionCreateIdempotencyTx hit = (%q, %v, %v), want (sess-idem-1, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupSessionCreateIdempotencyTx(ctx, lookTx, []string{"absent"}); lerr != nil || found || sid != "" {
		t.Fatalf("LookupSessionCreateIdempotencyTx miss = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	if _, _, lerr := store.LookupSessionCreateIdempotencyTx(ctx, nil, []string{"key-1"}); lerr == nil {
		t.Fatal("LookupSessionCreateIdempotencyTx(nil tx) = nil error, want error")
	}
	if rerr := lookTx.Rollback(); rerr != nil {
		t.Fatalf("rollback lookup tx: %v", rerr)
	}
	// --- 3. Request-hash lookups honor attention_state, turn_count, and the time window. ---
	seedSession(t, store, "sess-run-1", nil, "run one", "running")
	seedSession(t, store, "sess-wait-2", nil, "wait two", "waiting_exec")
	seedSession(t, store, "sess-idle-3", nil, "idle three", "idle")
	seedSession(t, store, "sess-turn2-4", nil, "turn two", "running")
	seedSession(t, store, "sess-stale-5", nil, "stale five", "running")
	setTurnCount("sess-run-1", 1)
	setTurnCount("sess-wait-2", 1)
	setTurnCount("sess-idle-3", 1)
	setTurnCount("sess-turn2-4", 2)
	setTurnCount("sess-stale-5", 1)

	recordHash := func(key, sessionID, hash string, createdAt int64) {
		t.Helper()
		tx := mustBeginTx(t, store)
		if rerr := store.RecordSessionCreateIdempotencyTx(ctx, tx, sessionID, "", hash, []string{key}, createdAt); rerr != nil {
			t.Fatalf("RecordSessionCreateIdempotencyTx %s: %v", key, rerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			t.Fatalf("commit record %s tx: %v", key, cerr)
		}
	}
	recordHash("k-run", "sess-run-1", "hash-run", 1700000900)
	recordHash("k-wait", "sess-wait-2", "hash-wait", 1700000900)
	recordHash("k-idle", "sess-idle-3", "hash-idle", 1700000900)
	recordHash("k-turn2", "sess-turn2-4", "hash-turn2", 1700000900)
	recordHash("k-stale", "sess-stale-5", "hash-stale", 1000)
	// Two live first-turn sessions share a hash: the newest created_at must win.
	recordHash("k-dup-old", "sess-wait-2", "hash-dup", 1700000950)
	recordHash("k-dup-new", "sess-run-1", "hash-dup", 1700001000)

	hashTx := mustBeginTx(t, store)
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-run", 1700000800); lerr != nil || !found || sid != "sess-run-1" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(running) = (%q, %v, %v), want (sess-run-1, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-wait", 1700000800); lerr != nil || !found || sid != "sess-wait-2" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(waiting_exec) = (%q, %v, %v), want (sess-wait-2, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-dup", 1700000800); lerr != nil || !found || sid != "sess-run-1" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(duplicate hash) = (%q, %v, %v), want (sess-run-1, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-idle", 1700000800); lerr != nil || found || sid != "" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(idle) = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-turn2", 1700000800); lerr != nil || found || sid != "" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(turn_count>1) = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-stale", 1700000800); lerr != nil || found || sid != "" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(expired) = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	// The same row is found once the window is widened, proving created_at is the filter.
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "hash-stale", 0); lerr != nil || !found || sid != "sess-stale-5" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(wide window) = (%q, %v, %v), want (sess-stale-5, true, nil)", sid, found, lerr)
	}
	if sid, found, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, hashTx, "   ", 0); lerr != nil || found || sid != "" {
		t.Fatalf("LookupRecentActiveSessionByRequestHashTx(empty hash) = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	if _, _, lerr := store.LookupRecentActiveSessionByRequestHashTx(ctx, nil, "hash-run", 0); lerr == nil {
		t.Fatal("LookupRecentActiveSessionByRequestHashTx(nil tx) = nil error, want error")
	}
	if rerr := hashTx.Rollback(); rerr != nil {
		t.Fatalf("rollback hash tx: %v", rerr)
	}

	// --- 4. DeletePromptDraftTx reports affected rows inside tx. ---
	if uerr := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-tx-delete",
		PayloadJSON: `{"id":"draft-tx-delete","text":"consume me"}`,
		CreatedAt:   1700001000,
		UpdatedAt:   1700001000,
	}); uerr != nil {
		t.Fatalf("UpsertPromptDraft draft-tx-delete: %v", uerr)
	}
	delTx := mustBeginTx(t, store)
	deleted, derr := store.DeletePromptDraftTx(ctx, delTx, "draft-tx-delete")
	if derr != nil || !deleted {
		t.Fatalf("DeletePromptDraftTx = (%v, %v), want (true, nil)", deleted, derr)
	}
	if cerr := delTx.Commit(); cerr != nil {
		t.Fatalf("commit draft delete tx: %v", cerr)
	}
	delAgainTx := mustBeginTx(t, store)
	deleted, derr = store.DeletePromptDraftTx(ctx, delAgainTx, "draft-tx-delete")
	if derr != nil || deleted {
		t.Fatalf("DeletePromptDraftTx second = (%v, %v), want (false, nil)", deleted, derr)
	}
	if cerr := delAgainTx.Commit(); cerr != nil {
		t.Fatalf("commit second draft delete tx: %v", cerr)
	}
	if _, derr := store.DeletePromptDraftTx(ctx, nil, "draft-tx-delete"); derr == nil {
		t.Fatal("DeletePromptDraftTx(nil tx) = nil error, want error")
	}
	if n := countDrafts(); n != 0 {
		t.Fatalf("prompt_drafts rows = %d, want 0 after tx delete", n)
	}

	// --- 5. Consumed drafts are never resurrected; unconsumed drafts upsert normally. ---
	consumed, applied, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          "draft-consumed",
		PayloadJSON: `{"id":"draft-consumed","text":"already sent"}`,
		CreatedAt:   1700002000,
		UpdatedAt:   1700002000,
	})
	if uerr != nil || consumed != "sess-idem-1" || applied {
		t.Fatalf("UpsertPromptDraftIfNotConsumed(consumed) = (%q, %v, %v), want (sess-idem-1, false, nil)", consumed, applied, uerr)
	}
	if n := countDrafts(); n != 0 {
		t.Fatalf("prompt_drafts rows after consumed upsert = %d, want 0", n)
	}
	// UpsertPromptDraft delegates, so it also refuses to resurrect the consumed draft.
	if uerr := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-consumed",
		PayloadJSON: `{"id":"draft-consumed","text":"delegated"}`,
		CreatedAt:   1700002001,
		UpdatedAt:   1700002001,
	}); uerr != nil {
		t.Fatalf("UpsertPromptDraft(consumed): %v", uerr)
	}
	if n := countDrafts(); n != 0 {
		t.Fatalf("prompt_drafts rows after delegated consumed upsert = %d, want 0", n)
	}
	if consumed, applied, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          "draft-fresh",
		PayloadJSON: `{"id":"draft-fresh","text":"v1"}`,
		CreatedAt:   1700002100,
		UpdatedAt:   1700002100,
	}); uerr != nil || consumed != "" || !applied {
		t.Fatalf("UpsertPromptDraftIfNotConsumed(fresh) = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, uerr)
	}
	// Equal updated_at applies and overwrites the existing row.
	if consumed, applied, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          "draft-fresh",
		PayloadJSON: `{"id":"draft-fresh","text":"v1-eq"}`,
		CreatedAt:   1700002100,
		UpdatedAt:   1700002100,
	}); uerr != nil || consumed != "" || !applied {
		t.Fatalf("UpsertPromptDraftIfNotConsumed(equal) = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, uerr)
	}
	// Stale updated_at still must not overwrite newer content and reports applied=false.
	if consumed, applied, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          "draft-fresh",
		PayloadJSON: `{"id":"draft-fresh","text":"stale"}`,
		CreatedAt:   1700002100,
		UpdatedAt:   1700001000,
	}); uerr != nil || consumed != "" || applied {
		t.Fatalf("UpsertPromptDraftIfNotConsumed(stale) = (%q, %v, %v), want (\"\", false, nil)", consumed, applied, uerr)
	}
	drafts, lerr := store.ListPromptDrafts(ctx, 50)
	if lerr != nil || len(drafts) != 1 || drafts[0].ID != "draft-fresh" || !strings.Contains(drafts[0].PayloadJSON, `"v1-eq"`) {
		t.Fatalf("ListPromptDrafts = (%+v, %v), want single draft-fresh v1-eq", drafts, lerr)
	}
	// Input validation is preserved.
	if _, _, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{ID: "  ", PayloadJSON: `{}`}); uerr == nil {
		t.Fatal("UpsertPromptDraftIfNotConsumed(empty id) = nil error, want error")
	}
	if _, _, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{ID: "draft-bad-json", PayloadJSON: "not-json"}); uerr == nil {
		t.Fatal("UpsertPromptDraftIfNotConsumed(invalid JSON) = nil error, want error")
	}

	// --- 6. Deleting the owning session cascades its idempotency rows. ---
	var fkOn int
	if qerr := store.Writer().QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fkOn); qerr != nil {
		t.Fatalf("pragma foreign_keys: %v", qerr)
	}
	if fkOn != 1 {
		t.Fatalf("writer foreign_keys = %d, want 1", fkOn)
	}
	if before := countIdemFor("sess-idem-1"); before == 0 {
		t.Fatal("expected sess-idem-1 to own session_create_idempotency rows before delete")
	}
	if derr := store.DeleteSession(ctx, "sess-idem-1"); derr != nil {
		t.Fatalf("DeleteSession sess-idem-1: %v", derr)
	}
	if after := countIdemFor("sess-idem-1"); after != 0 {
		t.Fatalf("session_create_idempotency rows for sess-idem-1 after cascade = %d, want 0", after)
	}
	if other := countIdemFor("sess-idem-2"); other == 0 {
		t.Fatal("cascade removed unrelated sess-idem-2 idempotency rows")
	}
	if sid, found, lerr := store.LookupSessionCreateIdempotency(ctx, []string{"key-1"}); lerr != nil || found || sid != "" {
		t.Fatalf("LookupSessionCreateIdempotency after cascade = (%q, %v, %v), want (\"\", false, nil)", sid, found, lerr)
	}
	// The consuming session is gone, so the draft is no longer reported as consumed.
	if consumed, applied, uerr := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          "draft-consumed",
		PayloadJSON: `{"id":"draft-consumed","text":"after cascade"}`,
		CreatedAt:   1700003000,
		UpdatedAt:   1700003000,
	}); uerr != nil || consumed != "" || !applied {
		t.Fatalf("UpsertPromptDraftIfNotConsumed after cascade = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, uerr)
	}
}

func TestUpsertPromptDraftStalePreservesBlobRefs(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	shaA := strings.Repeat("a", 64)
	shaB := strings.Repeat("b", 64)
	shaC := strings.Repeat("c", 64)
	for i, sha := range []string{shaA, shaB, shaC} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO attachments(sha256, mime_type, byte_size, compression, storage_rel_path, created_at)
			VALUES (?, 'text/plain', 16, 'none', ?, 1700000000);`,
			sha, fmt.Sprintf("blobs/%d/%s", i, sha),
		); err != nil {
			t.Fatalf("seed attachment %s: %v", sha, err)
		}
	}

	readDraftBlobRefs := func(draftID string) []string {
		t.Helper()
		rows, err := store.Reader().QueryContext(ctx, `
			SELECT sha256 FROM blob_refs
			WHERE owner_kind = ? AND owner_id = ?
			ORDER BY sha256 ASC;`, BlobRefOwnerPromptDraft, draftID)
		if err != nil {
			t.Fatalf("query blob_refs: %v", err)
		}
		var out []string
		for rows.Next() {
			var sha string
			if serr := rows.Scan(&sha); serr != nil {
				if cerr := rows.Close(); cerr != nil {
					t.Errorf("close blob_refs after scan error: %v", cerr)
				}
				t.Fatalf("scan blob_refs: %v", serr)
			}
			out = append(out, sha)
		}
		if rerr := rows.Err(); rerr != nil {
			if cerr := rows.Close(); cerr != nil {
				t.Errorf("close blob_refs after iterate error: %v", cerr)
			}
			t.Fatalf("iterate blob_refs: %v", rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close blob_refs: %v", cerr)
		}
		return out
	}

	const draftID = "draft-stale-blobrefs"
	freshPayload := fmt.Sprintf(`{"id":%q,"text":"newer","attachments":[{"sha256":%q},{"sha256":%q}]}`, draftID, shaA, shaB)
	consumed, applied, err := store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          draftID,
		PayloadJSON: freshPayload,
		CreatedAt:   2000,
		UpdatedAt:   2000,
	})
	if err != nil || consumed != "" || !applied {
		t.Fatalf("fresh upsert = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, err)
	}
	if refs := readDraftBlobRefs(draftID); len(refs) != 2 || refs[0] != shaA || refs[1] != shaB {
		t.Fatalf("blob_refs after fresh upsert = %v, want [%s %s]", refs, shaA, shaB)
	}

	// Equal updated_at applies and updates payload + blob_refs.
	eqPayload := fmt.Sprintf(`{"id":%q,"text":"equal-ts","attachments":[{"sha256":%q},{"sha256":%q}]}`, draftID, shaA, shaB)
	consumed, applied, err = store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          draftID,
		PayloadJSON: eqPayload,
		CreatedAt:   2000,
		UpdatedAt:   2000,
	})
	if err != nil || consumed != "" || !applied {
		t.Fatalf("equal upsert = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, err)
	}

	// Stale upsert with empty attachments must return applied=false and drop 0 blob_refs.
	staleEmptyPayload := fmt.Sprintf(`{"id":%q,"text":"stale-empty","attachments":[]}`, draftID)
	consumed, applied, err = store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          draftID,
		PayloadJSON: staleEmptyPayload,
		CreatedAt:   2000,
		UpdatedAt:   1000,
	})
	if err != nil || consumed != "" || applied {
		t.Fatalf("stale empty upsert = (%q, %v, %v), want (\"\", false, nil)", consumed, applied, err)
	}
	if refs := readDraftBlobRefs(draftID); len(refs) != 2 || refs[0] != shaA || refs[1] != shaB {
		t.Fatalf("blob_refs after stale empty upsert = %v, want [%s %s]", refs, shaA, shaB)
	}

	// Stale upsert with a different digest must not replace or drop newer blob_refs.
	staleOtherPayload := fmt.Sprintf(`{"id":%q,"text":"stale-other","attachments":[{"sha256":%q}]}`, draftID, shaC)
	consumed, applied, err = store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          draftID,
		PayloadJSON: staleOtherPayload,
		CreatedAt:   2000,
		UpdatedAt:   1500,
	})
	if err != nil || consumed != "" || applied {
		t.Fatalf("stale other upsert = (%q, %v, %v), want (\"\", false, nil)", consumed, applied, err)
	}
	if refs := readDraftBlobRefs(draftID); len(refs) != 2 || refs[0] != shaA || refs[1] != shaB {
		t.Fatalf("blob_refs after stale other upsert = %v, want [%s %s]", refs, shaA, shaB)
	}

	drafts, lerr := store.ListPromptDrafts(ctx, 10)
	if lerr != nil || len(drafts) != 1 || drafts[0].UpdatedAt != 2000 || drafts[0].PayloadJSON != eqPayload {
		t.Fatalf("ListPromptDrafts after stale writes = (%+v, %v), want unchanged equal-ts payload", drafts, lerr)
	}

	// Newer upsert applies and updates blob_refs to shaC only.
	newerPayload := fmt.Sprintf(`{"id":%q,"text":"newest","attachments":[{"sha256":%q}]}`, draftID, shaC)
	consumed, applied, err = store.UpsertPromptDraftIfNotConsumed(ctx, PromptDraftRecord{
		ID:          draftID,
		PayloadJSON: newerPayload,
		CreatedAt:   2000,
		UpdatedAt:   3000,
	})
	if err != nil || consumed != "" || !applied {
		t.Fatalf("newer upsert = (%q, %v, %v), want (\"\", true, nil)", consumed, applied, err)
	}
	if refs := readDraftBlobRefs(draftID); len(refs) != 1 || refs[0] != shaC {
		t.Fatalf("blob_refs after newer upsert = %v, want [%s]", refs, shaC)
	}
}

func TestUpdateSessionTitleIfMatch(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedSession(t, store, "s-cas", nil, "Original CAS Title", "idle")
	if _, err := store.InsertEvent(ctx, EventRecord{
		SessionID:   "s-cas",
		TurnSeq:     1,
		Layer:       1,
		Kind:        "user_message",
		SummaryText: "cas title event payload",
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}

	// Mismatched expectedTitle -> 0-row no-op, returns (false, nil), no FTS change.
	updated, err := store.UpdateSessionTitleIfMatch(ctx, "s-cas", "Wrong Expected Title", "Should Not Apply", now+1)
	if err != nil || updated {
		t.Fatalf("UpdateSessionTitleIfMatch(mismatch) = (%v, %v), want (false, nil)", updated, err)
	}
	var curTitle string
	if err := store.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 's-cas';`).Scan(&curTitle); err != nil {
		t.Fatalf("query title after mismatch: %v", err)
	}
	if curTitle != "Original CAS Title" {
		t.Fatalf("title after mismatch = %q, want %q", curTitle, "Original CAS Title")
	}
	hits, err := store.SearchEvents(ctx, "GENERAL", "Should Not Apply")
	if err != nil || len(hits) != 0 {
		t.Fatalf("events_fts updated on mismatch: hits=%+v err=%v", hits, err)
	}

	// Matching expectedTitle on non-archived session -> updates sessions.title and events_fts.title, returns (true, nil).
	updated, err = store.UpdateSessionTitleIfMatch(ctx, "s-cas", "Original CAS Title", "Matched CAS Title", now+2)
	if err != nil || !updated {
		t.Fatalf("UpdateSessionTitleIfMatch(match) = (%v, %v), want (true, nil)", updated, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 's-cas';`).Scan(&curTitle); err != nil {
		t.Fatalf("query title after match: %v", err)
	}
	if curTitle != "Matched CAS Title" {
		t.Fatalf("title after match = %q, want %q", curTitle, "Matched CAS Title")
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "Matched CAS Title")
	if err != nil || len(hits) != 1 || hits[0].SessionID != "s-cas" {
		t.Fatalf("events_fts missing updated title: hits=%+v err=%v", hits, err)
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "Original CAS Title")
	if err != nil || len(hits) != 0 {
		t.Fatalf("events_fts kept stale title: hits=%+v err=%v", hits, err)
	}

	// Archived session -> 0-row no-op, returns (false, nil), no FTS change.
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_state = 'archived' WHERE id = 's-cas';`); err != nil {
		t.Fatalf("archive session: %v", err)
	}
	updated, err = store.UpdateSessionTitleIfMatch(ctx, "s-cas", "Matched CAS Title", "Archived Clobber Title", now+3)
	if err != nil || updated {
		t.Fatalf("UpdateSessionTitleIfMatch(archived) = (%v, %v), want (false, nil)", updated, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = 's-cas';`).Scan(&curTitle); err != nil {
		t.Fatalf("query title after archived attempt: %v", err)
	}
	if curTitle != "Matched CAS Title" {
		t.Fatalf("title after archived attempt = %q, want %q", curTitle, "Matched CAS Title")
	}
	hits, err = store.SearchEvents(ctx, "GENERAL", "Archived Clobber Title")
	if err != nil || len(hits) != 0 {
		t.Fatalf("events_fts updated for archived session: hits=%+v err=%v", hits, err)
	}

	// Non-existent session -> 0-row no-op, returns (false, nil).
	updated, err = store.UpdateSessionTitleIfMatch(ctx, "no-such-session", "Any", "Other", now+4)
	if err != nil || updated {
		t.Fatalf("UpdateSessionTitleIfMatch(missing) = (%v, %v), want (false, nil)", updated, err)
	}
}

// v12FixtureBlob writes one CAS blob file for a legacy-schema fixture and returns its record.
// The matching attachments row is inserted separately with raw SQL so the fixture database keeps
// the exact historical schema (attachments exists, blob_refs does not).
func v12FixtureBlob(t *testing.T, blobStore *blobs.Store, content string) blobs.Record {
	t.Helper()
	rec, err := blobStore.PutBytes(context.Background(), []byte(content), "image/png")
	if err != nil {
		t.Fatalf("PutBytes(%s): %v", content, err)
	}
	return rec
}

// applyMigrationsUpToForTest replays dbMigrations up to and including maxVersion against rawDB,
// recording every version in schema_migrations exactly like applyMigrations does, so a test can
// materialize a genuine historical schema state and then prove db.Open migrates it forward.
func applyMigrationsUpToForTest(t *testing.T, rawDB *sql.DB, maxVersion int) {
	t.Helper()
	ctx := context.Background()
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	applied := 0
	for _, m := range dbMigrations {
		if m.version > maxVersion {
			break
		}
		tx, err := rawDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin migration v%d: %v", m.version, err)
		}
		if aerr := m.apply(ctx, tx); aerr != nil {
			if rerr := tx.Rollback(); rerr != nil {
				t.Fatalf("migration v%d apply: %v (rollback: %v)", m.version, aerr, rerr)
			}
			t.Fatalf("migration v%d apply: %v", m.version, aerr)
		}
		if _, ierr := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?);`,
			m.version, int64(1700000000+m.version),
		); ierr != nil {
			if rerr := tx.Rollback(); rerr != nil {
				t.Fatalf("record migration v%d: %v (rollback: %v)", m.version, ierr, rerr)
			}
			t.Fatalf("record migration v%d: %v", m.version, ierr)
		}
		if cerr := tx.Commit(); cerr != nil {
			t.Fatalf("commit migration v%d: %v", m.version, cerr)
		}
		applied++
	}
	if applied != maxVersion {
		t.Fatalf("applied %d migrations up to v%d, want %d", applied, maxVersion, maxVersion)
	}
}

func TestSchemaV12BlobRefsNineTableBackfillAnd14DayGC(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v11.db")
	oldTS := int64(1700000000)

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}

	// --- 1. Materialize a genuine v11 database (migrations v1..v11 only). ---
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v11 fixture: %v", err)
	}
	t.Cleanup(func() {
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close v11 fixture: %v", cerr)
		}
	})
	applyMigrationsUpToForTest(t, rawDB, 11)

	var preMaxVer, preV12Tables int
	if qerr := rawDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations;`).Scan(&preMaxVer); qerr != nil {
		t.Fatalf("query fixture MAX(version): %v", qerr)
	}
	if preMaxVer != 11 {
		t.Fatalf("v11 fixture MAX(version) = %d, want 11", preMaxVer)
	}
	if qerr := rawDB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('blob_refs', 'session_project_tokens', 'event_short_tokens');`,
	).Scan(&preV12Tables); qerr != nil {
		t.Fatalf("check pre-v12 tables: %v", qerr)
	}
	if preV12Tables != 0 {
		t.Fatalf("v11 fixture already has %d v12 table(s), want 0", preV12Tables)
	}
	// --- 2. Seed blob files plus one row per blob-referencing table in the v11 shape. ---
	recEvent := v12FixtureBlob(t, blobStore, "v12-event-scalar")
	recEventJSON := v12FixtureBlob(t, blobStore, "v12-event-payload-json")
	recCkptScalar := v12FixtureBlob(t, blobStore, "v12-checkpoint-scalar")
	recCkptJSON := v12FixtureBlob(t, blobStore, "v12-checkpoint-evidence-json")
	recNode := v12FixtureBlob(t, blobStore, "v12-flow-node")
	recQueue := v12FixtureBlob(t, blobStore, "v12-prompt-queue")
	recEntry := v12FixtureBlob(t, blobStore, "v12-swarm-entry")
	recMember := v12FixtureBlob(t, blobStore, "v12-swarm-member")
	recDraftBare := v12FixtureBlob(t, blobStore, "v12-draft-bare")
	recDraftSha := v12FixtureBlob(t, blobStore, "v12-draft-sha256-prefix")
	recDraftCas := v12FixtureBlob(t, blobStore, "v12-draft-cas-prefix")
	recCardBare := v12FixtureBlob(t, blobStore, "v12-card-bare")
	recCardSha := v12FixtureBlob(t, blobStore, "v12-card-sha256-prefix")
	recCardCas := v12FixtureBlob(t, blobStore, "v12-card-cas-prefix")
	recPropBare := v12FixtureBlob(t, blobStore, "v12-proposal-bare")
	recPropSha := v12FixtureBlob(t, blobStore, "v12-proposal-sha256-prefix")
	recPropCas := v12FixtureBlob(t, blobStore, "v12-proposal-cas-prefix")
	recOrphan := v12FixtureBlob(t, blobStore, "v12-unreferenced-orphan")

	referenced := []blobs.Record{
		recEvent, recEventJSON, recCkptScalar, recCkptJSON, recNode, recQueue,
		recEntry, recMember, recDraftBare, recDraftSha, recDraftCas,
		recCardBare, recCardSha, recCardCas, recPropBare, recPropSha, recPropCas,
	}

	seedExec := func(label, query string, args ...any) {
		t.Helper()
		if _, eerr := rawDB.ExecContext(ctx, query, args...); eerr != nil {
			t.Fatalf("seed v11 %s: %v", label, eerr)
		}
	}
	for i, rec := range append([]blobs.Record{recOrphan}, referenced...) {
		seedExec(fmt.Sprintf("attachment-%d", i), `
			INSERT INTO attachments(sha256, mime_type, byte_size, compression, storage_rel_path, created_at)
			VALUES (?, ?, ?, ?, ?, ?);`,
			rec.SHA256, rec.MIMEType, rec.ByteSize, rec.Compression, rec.StorageRelPath, oldTS)
	}
	seedExec("project", `INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p-v12', 'PV12', 'app', 'V12 Fixture', '/tmp/v12', 'blue', ?);`, oldTS)
	seedExec("session", `INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path,
		engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES ('s-v12', 'p-v12', '[]', 'V12 Fixture Session', 'interactive', '/tmp/v12', 'eng', 'mod', 'prof', 'idle', ?);`, oldTS)
	seedExec("event", `
		INSERT INTO events(session_id, turn_seq, layer, kind, summary_text, payload_json, payload_blob_sha256, created_at)
		VALUES ('s-v12', 1, 1, 'user_message', 'v12 fixture event', ?, ?, ?);`,
		fmt.Sprintf(`{"attachment_hashes":["sha256:%s"]}`, recEventJSON.SHA256), recEvent.SHA256, oldTS)
	seedExec("events_fts", `
		INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		SELECT seq, session_id, 'proj:PV12', 'V12 Fixture Session', summary_text, error_or_cmd_excerpt, '' FROM events;`)
	seedExec("checkpoint", `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, visual_manifest_sha256, evidence_blob_hashes_json, created_at)
		VALUES ('s-v12', 1, 'v12 prompt', ?, ?, ?);`,
		recCkptScalar.SHA256, fmt.Sprintf(`["cas:sha256:%s"]`, recCkptJSON.SHA256), oldTS)
	seedExec("flow_run", `INSERT INTO flow_runs(id, primary_project_id, origin_session_id, title, status, created_at)
		VALUES ('run-v12', 'p-v12', 's-v12', 'V12 Flow', 'running', ?);`, oldTS)
	seedExec("flow_node", `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, project_id, title, status,
			resolution_state, consecutive_gate_failures, visual_manifest_sha256, updated_at)
		VALUES ('node-v12', 'run-v12', 1, 'agent', 'p-v12', 'V12 Node', 'done', 'unresolved', 0, ?, ?);`,
		recNode.SHA256, oldTS)
	seedExec("prompt_queue", `
		INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
		VALUES ('pq-v12', 's-v12', 'queue', 'v12 queued prompt', ?, 1, ?);`,
		fmt.Sprintf(`["%s"]`, recQueue.SHA256), oldTS)
	seedExec("swarm_run", `INSERT INTO swarm_runs(id, origin_session_id, primary_project_id, kind, title, goal, status, created_at)
		VALUES ('sw-v12', 's-v12', 'p-v12', 'review', 'V12 Swarm', 'goal', 'done', ?);`, oldTS)
	seedExec("swarm_member", `
		INSERT INTO swarm_members(run_id, member_id, title, role_kind, engine_id, model_id, status,
			spilled_blob_hashes_json, started_at)
		VALUES ('sw-v12', 'lens-1', 'Lens 1', 'lens', 'eng', 'mod', 'done', ?, ?);`,
		fmt.Sprintf(`["sha256:%s"]`, recMember.SHA256), oldTS)
	seedExec("swarm_entry", `
		INSERT INTO swarm_entries(run_id, member_id, entry_kind, severity, title, detail, payload_blob_sha256, created_at)
		VALUES ('sw-v12', 'lens-1', 'finding', 'P1', 'Finding', 'detail', ?, ?);`,
		recEntry.SHA256, oldTS)
	seedExec("prompt_draft", `
		INSERT INTO prompt_drafts(id, primary_project_id, payload_json, created_at, updated_at)
		VALUES ('draft-v12', 'p-v12', ?, ?, ?);`,
		fmt.Sprintf(`{"text":"draft","attachments":["%s","sha256:%s","cas:sha256:%s"]}`,
			recDraftBare.SHA256, recDraftSha.SHA256, recDraftCas.SHA256), oldTS, oldTS)
	seedExec("handoff_card", `
		INSERT INTO handoff_cards(id, session_id, status, card_json, created_at)
		VALUES ('card-v12', 's-v12', 'pending', ?, ?);`,
		fmt.Sprintf(`{"evidence":["%s","sha256:%s","cas:sha256:%s"]}`,
			recCardBare.SHA256, recCardSha.SHA256, recCardCas.SHA256), oldTS)
	seedExec("knowledge_proposal", `
		INSERT INTO knowledge_proposals(id, project_id, session_id, source_kind, source_dedup_key, dimension,
			target_kind, target_path, title, cue, lesson, evidence_json, proposed_content, created_at)
		VALUES ('kp-v12', 'p-v12', 's-v12', 'manual_reflect', 'dedup-v12', 'INV', 'fact', 'docs/spec.md',
			'V12 Proposal', 'v12 cue', 'v12 lesson', ?, 'v12 content', ?);`,
		fmt.Sprintf(`{"blobs":["%s","sha256:%s","cas:sha256:%s"]}`,
			recPropBare.SHA256, recPropSha.SHA256, recPropCas.SHA256), oldTS)

	var eventSeq int64
	if qerr := rawDB.QueryRowContext(ctx, `SELECT seq FROM events WHERE session_id = 's-v12';`).Scan(&eventSeq); qerr != nil {
		t.Fatalf("query fixture event seq: %v", qerr)
	}
	if cerr := rawDB.Close(); cerr != nil {
		t.Fatalf("close v11 fixture: %v", cerr)
	}
	// --- 3. Reopen through db.Open so migration v12 runs and backfills blob_refs. ---
	now := oldTS + DefaultBlobGCGraceSec + 3600
	clk := config.NewFakeClock(time.Unix(now, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open v11 fixture: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close migrated store: %v", cerr)
		}
	})

	var maxVer, migCount int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); qerr != nil {
		t.Fatalf("query schema_migrations after upgrade: %v", qerr)
	}
	if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion {
		t.Fatalf("schema_migrations after upgrade = (max=%d, count=%d), want (%d, %d)", maxVer, migCount, CurrentSchemaVersion, CurrentSchemaVersion)
	}

	blobRefsFor := func(ownerKind string) int {
		t.Helper()
		var n int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM blob_refs WHERE owner_kind = ?;`, ownerKind).Scan(&n); qerr != nil {
			t.Fatalf("count blob_refs for %s: %v", ownerKind, qerr)
		}
		return n
	}
	for kind, want := range map[string]int{
		BlobRefOwnerEvent:             2,
		BlobRefOwnerCheckpoint:        2,
		BlobRefOwnerFlowNode:          1,
		BlobRefOwnerPromptQueue:       1,
		BlobRefOwnerSwarmEntry:        1,
		BlobRefOwnerSwarmMember:       1,
		BlobRefOwnerPromptDraft:       3,
		BlobRefOwnerHandoffCard:       3,
		BlobRefOwnerKnowledgeProposal: 3,
	} {
		if got := blobRefsFor(kind); got != want {
			t.Fatalf("blob_refs rows for %s = %d, want %d", kind, got, want)
		}
	}
	var totalRefs int
	if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM blob_refs;`).Scan(&totalRefs); qerr != nil {
		t.Fatalf("count blob_refs: %v", qerr)
	}
	if totalRefs != len(referenced) {
		t.Fatalf("blob_refs total = %d, want %d", totalRefs, len(referenced))
	}
	for _, rec := range referenced {
		var n int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM blob_refs WHERE sha256 = ?;`, rec.SHA256).Scan(&n); qerr != nil {
			t.Fatalf("count blob_refs for %s: %v", rec.SHA256, qerr)
		}
		if n == 0 {
			t.Fatalf("blob_refs missing normalized digest %s", rec.SHA256)
		}
	}
	var ftsTitle, ftsTokens string
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT title, project_tokens FROM events_fts WHERE rowid = ?;`, eventSeq).Scan(&ftsTitle, &ftsTokens); qerr != nil {
		t.Fatalf("query events_fts row %d: %v", eventSeq, qerr)
	}
	if ftsTitle != "" || ftsTokens != "" {
		t.Fatalf("events_fts(rowid=%d) title=%q project_tokens=%q after v12 migration, want both blank",
			eventSeq, ftsTitle, ftsTokens)
	}

	// --- 4. GC after the 14-day grace window reclaims only the unreferenced orphan. ---
	deleted, err := store.GCUnreferencedBlobs(ctx, now, DefaultBlobGCGraceSec)
	if err != nil {
		t.Fatalf("first GCUnreferencedBlobs: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("first GC deleted = %d, want 1 (only the unreferenced orphan)", deleted)
	}
	for _, rec := range referenced {
		var n int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, rec.SHA256).Scan(&n); qerr != nil || n != 1 {
			t.Fatalf("referenced attachment %s count=%d err=%v, want 1", rec.SHA256, n, qerr)
		}
		if _, gerr := blobStore.Get(rec.StorageRelPath, rec.Compression); gerr != nil {
			t.Fatalf("referenced blob %s unreadable on disk after GC: %v", rec.SHA256, gerr)
		}
	}
	var orphanRows int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, recOrphan.SHA256).Scan(&orphanRows); qerr != nil || orphanRows != 0 {
		t.Fatalf("orphan attachment rows = %d err=%v, want 0", orphanRows, qerr)
	}
	if _, gerr := blobStore.Get(recOrphan.StorageRelPath, recOrphan.Compression); gerr == nil {
		t.Fatalf("orphan blob %s still readable on disk after GC", recOrphan.SHA256)
	}
	// --- 5. Deleting owner rows cascades cleanly out of blob_refs so a later GC reclaims the blobs. ---
	storeExec := func(label, query string) {
		t.Helper()
		if _, eerr := store.Writer().ExecContext(ctx, query); eerr != nil {
			t.Fatalf("delete %s: %v", label, eerr)
		}
	}
	storeExec("prompt_drafts", `DELETE FROM prompt_drafts WHERE id = 'draft-v12';`)
	if got := blobRefsFor(BlobRefOwnerPromptDraft); got != 0 {
		t.Fatalf("blob_refs for %s = %d after deleting its owner row, want 0", BlobRefOwnerPromptDraft, got)
	}
	storeExec("handoff_cards", `DELETE FROM handoff_cards WHERE id = 'card-v12';`)
	if got := blobRefsFor(BlobRefOwnerHandoffCard); got != 0 {
		t.Fatalf("blob_refs for %s = %d after deleting its owner row, want 0", BlobRefOwnerHandoffCard, got)
	}
	storeExec("knowledge_proposals", `DELETE FROM knowledge_proposals WHERE id = 'kp-v12';`)
	if got := blobRefsFor(BlobRefOwnerKnowledgeProposal); got != 0 {
		t.Fatalf("blob_refs for %s = %d after deleting its owner row, want 0", BlobRefOwnerKnowledgeProposal, got)
	}
	storeExec("sessions", `DELETE FROM sessions WHERE id = 's-v12';`)
	for _, kind := range []string{BlobRefOwnerEvent, BlobRefOwnerCheckpoint, BlobRefOwnerPromptQueue} {
		if got := blobRefsFor(kind); got != 0 {
			t.Fatalf("blob_refs for %s = %d after sessions cascade, want 0", kind, got)
		}
	}
	storeExec("flow_runs", `DELETE FROM flow_runs WHERE id = 'run-v12';`)
	if got := blobRefsFor(BlobRefOwnerFlowNode); got != 0 {
		t.Fatalf("blob_refs for %s = %d after flow_runs cascade, want 0", BlobRefOwnerFlowNode, got)
	}
	storeExec("swarm_runs", `DELETE FROM swarm_runs WHERE id = 'sw-v12';`)
	for _, kind := range []string{BlobRefOwnerSwarmEntry, BlobRefOwnerSwarmMember} {
		if got := blobRefsFor(kind); got != 0 {
			t.Fatalf("blob_refs for %s = %d after swarm_runs cascade, want 0", kind, got)
		}
	}
	var remainingRefs int
	if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM blob_refs;`).Scan(&remainingRefs); qerr != nil {
		t.Fatalf("count remaining blob_refs: %v", qerr)
	}
	if remainingRefs != 0 {
		t.Fatalf("blob_refs remaining after owner deletions = %d, want 0", remainingRefs)
	}

	deleted, err = store.GCUnreferencedBlobs(ctx, now, DefaultBlobGCGraceSec)
	if err != nil {
		t.Fatalf("second GCUnreferencedBlobs: %v", err)
	}
	if deleted != len(referenced) {
		t.Fatalf("second GC deleted = %d, want %d", deleted, len(referenced))
	}
	for _, rec := range referenced {
		var n int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM attachments WHERE sha256 = ?;`, rec.SHA256).Scan(&n); qerr != nil || n != 0 {
			t.Fatalf("reclaimed attachment %s count=%d err=%v, want 0", rec.SHA256, n, qerr)
		}
		if _, gerr := blobStore.Get(rec.StorageRelPath, rec.Compression); gerr == nil {
			t.Fatalf("reclaimed blob %s still readable on disk", rec.SHA256)
		}
	}
}

func TestUpdateAppSettingJSONConcurrent20GoroutinesZeroLostUpdates(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	const (
		key     = "v12_concurrent_map_v1"
		workers = 20
	)

	if err := store.SaveAppSettingJSON(ctx, key, map[string]string{}); err != nil {
		t.Fatalf("SaveAppSettingJSON seed: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			field := fmt.Sprintf("k-%02d", idx)
			value := fmt.Sprintf("v-%02d", idx)
			errCh <- store.UpdateAppSettingJSON(ctx, key, func(existing []byte, found bool) (any, bool, error) {
				cur := map[string]string{}
				if found {
					if jerr := json.Unmarshal(existing, &cur); jerr != nil {
						return nil, false, jerr
					}
				}
				cur[field] = value
				return cur, true, nil
			})
		}(i)
	}
	wg.Wait()
	close(errCh)
	for ierr := range errCh {
		if ierr != nil {
			t.Fatalf("concurrent UpdateAppSettingJSON: %v", ierr)
		}
	}

	var got map[string]string
	found, err := store.LoadAppSettingJSON(ctx, key, &got)
	if err != nil || !found {
		t.Fatalf("LoadAppSettingJSON = (found=%v, err=%v), want (true, nil)", found, err)
	}
	if len(got) != workers {
		t.Fatalf("map size = %d, want %d (lost updates): %v", len(got), workers, got)
	}
	for i := 0; i < workers; i++ {
		field := fmt.Sprintf("k-%02d", i)
		want := fmt.Sprintf("v-%02d", i)
		if got[field] != want {
			t.Fatalf("map[%q] = %q, want %q", field, got[field], want)
		}
	}
	var updatedAt int64
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT updated_at FROM app_settings WHERE key = ?;`, key).Scan(&updatedAt); qerr != nil {
		t.Fatalf("query app_settings updated_at: %v", qerr)
	}
	if updatedAt != clk.Now().Unix() {
		t.Fatalf("app_settings.updated_at = %d, want %d", updatedAt, clk.Now().Unix())
	}

	// Returning next == nil removes the key, and a missing key reports found == false.
	if err := store.UpdateAppSettingJSON(ctx, key, func([]byte, bool) (any, bool, error) {
		return nil, true, nil
	}); err != nil {
		t.Fatalf("UpdateAppSettingJSON delete: %v", err)
	}
	var afterDelete map[string]string
	found, err = store.LoadAppSettingJSON(ctx, key, &afterDelete)
	if err != nil || found {
		t.Fatalf("LoadAppSettingJSON after delete = (found=%v, err=%v), want (false, nil)", found, err)
	}
	if err := store.UpdateAppSettingJSON(ctx, key, func(existing []byte, hasRow bool) (any, bool, error) {
		if hasRow {
			return nil, false, fmt.Errorf("unexpected existing row %q", string(existing))
		}
		return map[string]string{"fresh": "1"}, true, nil
	}); err != nil {
		t.Fatalf("UpdateAppSettingJSON recreate: %v", err)
	}
	var recreated map[string]string
	found, err = store.LoadAppSettingJSON(ctx, key, &recreated)
	if err != nil || !found || recreated["fresh"] != "1" || len(recreated) != 1 {
		t.Fatalf("LoadAppSettingJSON after recreate = (%v, found=%v, err=%v), want map[fresh:1]",
			recreated, found, err)
	}
}

func TestSchemaV12FTS5DecouplingAndShortTokenSearchParity(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "pv12", "PV12")
	seedSession(t, store, "s-v12-main", strPtr("pv12"), "初期タイトル", "idle")
	seedSession(t, store, "s-v12-gen", nil, "一般セッション", "idle")
	seedSession(t, store, "s-v12-arch", strPtr("pv12"), "アーカイブ済み", "archived")
	seedSession(t, store, "s-v12-side", strPtr("pv12"), "サイド調査", "idle")
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET source = 'side_session', parent_session_id = 's-v12-main'
		WHERE id = 's-v12-side';`); err != nil {
		t.Fatalf("mark side session: %v", err)
	}

	insertEvent := func(sessionID string, turnSeq int, summary string, ts int64) int64 {
		t.Helper()
		seq, ierr := store.InsertEvent(ctx, EventRecord{
			SessionID:   sessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "user_message",
			SummaryText: summary,
			CreatedAt:   ts,
		})
		if ierr != nil {
			t.Fatalf("InsertEvent(%s, %q): %v", sessionID, summary, ierr)
		}
		return seq
	}
	seqMain1 := insertEvent("s-v12-main", 1, "認証 timeout の調査", now)
	seqMain2 := insertEvent("s-v12-main", 2, "設定 DB UI の更新", now+1)
	seqGen := insertEvent("s-v12-gen", 1, "認証設定の整理", now+2)
	seqArch := insertEvent("s-v12-arch", 1, "認証の履歴", now+3)
	seqSide := insertEvent("s-v12-side", 1, "認証のサイド確認", now+4)
	allSeqs := []int64{seqMain1, seqMain2, seqGen, seqArch, seqSide}

	// --- 1. events_fts carries no denormalized title or project_tokens. ---
	assertFTSMetadataBlank := func(stage string) {
		t.Helper()
		for _, seq := range allSeqs {
			var title, tokens string
			if qerr := store.Reader().QueryRowContext(ctx,
				`SELECT title, project_tokens FROM events_fts WHERE rowid = ?;`, seq).Scan(&title, &tokens); qerr != nil {
				t.Fatalf("%s: query events_fts row %d: %v", stage, seq, qerr)
			}
			if title != "" || tokens != "" {
				t.Fatalf("%s: events_fts(rowid=%d) title=%q project_tokens=%q, want both blank",
					stage, seq, title, tokens)
			}
		}
	}
	assertFTSMetadataBlank("after inserts")

	// --- 2. event_short_tokens indexes every 1-2 rune token of the event text. ---
	for _, tc := range []struct {
		token string
		seq   int64
	}{
		{"認", seqMain1}, {"認証", seqMain1}, {"設", seqMain2}, {"設定", seqMain2},
		{"db", seqMain2}, {"ui", seqMain2}, {"設定", seqGen}, {"認証", seqArch}, {"認証", seqSide},
	} {
		var n int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event_short_tokens WHERE token = ? AND event_seq = ?;`,
			tc.token, tc.seq).Scan(&n); qerr != nil {
			t.Fatalf("query event_short_tokens(%q, %d): %v", tc.token, tc.seq, qerr)
		}
		if n != 1 {
			t.Fatalf("event_short_tokens(%q, %d) rows = %d, want 1", tc.token, tc.seq, n)
		}
	}
	var totalShortTokens int
	if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM event_short_tokens;`).Scan(&totalShortTokens); qerr != nil {
		t.Fatalf("count event_short_tokens: %v", qerr)
	}
	if totalShortTokens == 0 {
		t.Fatal("event_short_tokens is empty after InsertEvent")
	}

	searchSeqs := func(project, query string) []int64 {
		t.Helper()
		hits, serr := store.SearchEvents(ctx, project, query)
		if serr != nil {
			t.Fatalf("SearchEvents(%s, %q): %v", project, query, serr)
		}
		out := make([]int64, 0, len(hits))
		for _, h := range hits {
			out = append(out, h.Seq)
		}
		slices.Sort(out)
		return out
	}
	// --- 3. Exact hit sets for 1-rune, 2-rune CJK, 2-letter acronyms, and mixed short+long queries. ---
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"認", []int64{seqMain1, seqGen, seqArch, seqSide}},
		{"認証", []int64{seqMain1, seqGen, seqArch, seqSide}},
		{"設定", []int64{seqMain2, seqGen}},
		{"DB", []int64{seqMain2}},
		{"UI", []int64{seqMain2}},
		{"認証 timeout", []int64{seqMain1}},
		{"設定 UI", []int64{seqMain2}},
	} {
		got := searchSeqs("ALL", tc.query)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("SearchEvents(ALL, %q) seqs = %v, want %v", tc.query, got, tc.want)
		}
	}
	if got := searchSeqs("PV12", "認証"); !slices.Equal(got, []int64{seqMain1, seqArch, seqSide}) {
		t.Fatalf("SearchEvents(PV12, 認証) seqs = %v, want %v", got, []int64{seqMain1, seqArch, seqSide})
	}
	// Projectless sessions are reachable through the relational session_project_tokens index.
	if got := searchSeqs("GENERAL", "認証設定"); !slices.Equal(got, []int64{seqGen}) {
		t.Fatalf("pre-promotion SearchEvents(GENERAL, 認証設定) seqs = %v, want %v", got, []int64{seqGen})
	}

	// --- 4. UpdateSessionTitle never rewrites events_fts; title search reads live sessions.title. ---
	if err := store.UpdateSessionTitle(ctx, "s-v12-main", "改題後のタイトル", now+10); err != nil {
		t.Fatalf("UpdateSessionTitle: %v", err)
	}
	assertFTSMetadataBlank("after UpdateSessionTitle")
	if got := searchSeqs("PV12", "改題後"); !slices.Equal(got, []int64{seqMain1, seqMain2}) {
		t.Fatalf("post-rename SearchEvents(PV12, 改題後) seqs = %v, want %v",
			got, []int64{seqMain1, seqMain2})
	}
	if got := searchSeqs("PV12", "初期タイトル"); len(got) != 0 {
		t.Fatalf("post-rename SearchEvents(PV12, 初期タイトル) seqs = %v, want none", got)
	}

	// --- 5. PromoteSessionProjectTx switches GENERAL -> 0 hits and PV12 -> exact hits without
	//        rewriting events_fts. ---
	if err := store.PromoteSessionProjectTx(ctx, PromoteSessionParams{
		SessionID:        "s-v12-gen",
		PrimaryProjectID: strPtr("pv12"),
		WorktreePath:     "/wt/pv12/s-v12-gen",
		GitBranch:        strPtr("ace/s-v12-gen"),
		NowUnix:          now + 20,
	}); err != nil {
		t.Fatalf("PromoteSessionProjectTx: %v", err)
	}
	assertFTSMetadataBlank("after PromoteSessionProjectTx")
	tokRows, err := store.Reader().QueryContext(ctx,
		`SELECT project_mono FROM session_project_tokens WHERE session_id = 's-v12-gen' ORDER BY project_mono;`)
	if err != nil {
		t.Fatalf("query session_project_tokens: %v", err)
	}
	var monos []string
	for tokRows.Next() {
		var mono string
		if serr := tokRows.Scan(&mono); serr != nil {
			t.Fatalf("scan session_project_tokens: %v", serr)
		}
		monos = append(monos, mono)
	}
	if rerr := tokRows.Err(); rerr != nil {
		t.Fatalf("iterate session_project_tokens: %v", rerr)
	}
	if cerr := tokRows.Close(); cerr != nil {
		t.Fatalf("close session_project_tokens rows: %v", cerr)
	}
	if !slices.Equal(monos, []string{"PV12"}) {
		t.Fatalf("session_project_tokens for s-v12-gen = %v, want [PV12]", monos)
	}
	if got := searchSeqs("GENERAL", "認証設定"); len(got) != 0 {
		t.Fatalf("post-promotion SearchEvents(GENERAL, 認証設定) seqs = %v, want none", got)
	}
	hits, err := store.SearchEvents(ctx, "PV12", "認証設定")
	if err != nil {
		t.Fatalf("post-promotion SearchEvents(PV12, 認証設定): %v", err)
	}
	if len(hits) != 1 || hits[0].Seq != seqGen {
		t.Fatalf("post-promotion SearchEvents(PV12, 認証設定) = %+v, want 1 hit seq=%d", hits, seqGen)
	}
	if hits[0].ProjectTokens != "proj:PV12" {
		t.Fatalf("post-promotion hit ProjectTokens = %q, want proj:PV12", hits[0].ProjectTokens)
	}
	if got := searchSeqs("PV12", "認証"); !slices.Equal(got, []int64{seqMain1, seqGen, seqArch, seqSide}) {
		t.Fatalf("post-promotion SearchEvents(PV12, 認証) seqs = %v, want %v",
			got, []int64{seqMain1, seqGen, seqArch, seqSide})
	}

	// --- 6. Side-session exclusion and include_archive isolation stay server-side: the db layer
	//        keeps returning archived and side-session hits with their row state untouched. ---
	if got := searchSeqs("ALL", "認証"); !slices.Equal(got, []int64{seqMain1, seqGen, seqArch, seqSide}) {
		t.Fatalf("SearchEvents(ALL, 認証) seqs = %v, want %v",
			got, []int64{seqMain1, seqGen, seqArch, seqSide})
	}
	var archState, sideSource string
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT attention_state FROM sessions WHERE id = 's-v12-arch';`).Scan(&archState); qerr != nil {
		t.Fatalf("query archived session state: %v", qerr)
	}
	if archState != "archived" {
		t.Fatalf("s-v12-arch attention_state = %q, want archived", archState)
	}
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT source FROM sessions WHERE id = 's-v12-side';`).Scan(&sideSource); qerr != nil {
		t.Fatalf("query side session source: %v", qerr)
	}
	if sideSource != "side_session" {
		t.Fatalf("s-v12-side source = %q, want side_session", sideSource)
	}
}

// v13SessionPinnedColumn inspects PRAGMA table_info(sessions) for the pinned_at column.
func v13SessionPinnedColumn(t *testing.T, q v9Queryer, label string) (present bool, notNull int, colType string) {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), `PRAGMA table_info(sessions);`)
	if err != nil {
		t.Fatalf("%s: pragma table_info(sessions): %v", label, err)
	}
	for rows.Next() {
		var (
			cid        int
			name       string
			typ        string
			nn         int
			defaultVal sql.NullString
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &typ, &nn, &defaultVal, &pk); serr != nil {
			cerr := rows.Close()
			t.Fatalf("%s: scan pragma table_info(sessions): %v (close=%v)", label, serr, cerr)
		}
		if name == "pinned_at" {
			present, notNull, colType = true, nn, typ
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("%s: iterate pragma table_info(sessions): %v (close=%v)", label, rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("%s: close pragma table_info(sessions): %v", label, cerr)
	}
	return present, notNull, colType
}

// TestSchemaV13SessionPinMigrationAndStore upgrades a genuine v12 database through db.Open so
// migration 0013_session_pin is the only writer of sessions.pinned_at, then proves the column is
// nullable and backward compatible, the reopen is idempotent, and SetSessionPinned toggles pins
// without touching updated_at (a later re-pin keeps the original pinned_at).
func TestSchemaV13SessionPinMigrationAndStore(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v12.db")
	oldTS := int64(1700000000)

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}

	// --- 1. Materialize a genuine v12 database (migrations v1..v12 only). ---
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v12 fixture: %v", err)
	}
	fixtureClosed := false
	t.Cleanup(func() {
		if fixtureClosed {
			return
		}
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close v12 fixture: %v", cerr)
		}
	})
	applyMigrationsUpToForTest(t, rawDB, 12)
	// Migration v1 replays the current sessions DDL, so drop the v13 column again to reconstruct
	// the genuine historical v12 state (a sessions table without pinned_at) before db.Open.
	if _, derr := rawDB.ExecContext(ctx, `ALTER TABLE sessions DROP COLUMN pinned_at;`); derr != nil {
		t.Fatalf("drop pinned_at to reconstruct historical v12 fixture: %v", derr)
	}

	if present, _, _ := v13SessionPinnedColumn(t, rawDB, "v12 fixture"); present {
		t.Fatal("v12 fixture sessions already has pinned_at; fixture must predate migration 0013")
	}
	if _, eerr := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES ('s-v13-pin', NULL, '[]', 'V13 Pin Fixture', 'web', '/tmp/v13', 'eng', 'mod', 'prof', 'idle', ?);`,
		oldTS); eerr != nil {
		t.Fatalf("seed v12 session: %v", eerr)
	}
	if cerr := rawDB.Close(); cerr != nil {
		t.Fatalf("close v12 fixture: %v", cerr)
	}
	fixtureClosed = true

	// --- 2. Reopen through db.Open so migration v13 adds sessions.pinned_at. ---
	clk := config.NewFakeClock(time.Unix(oldTS+100, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open v12 fixture: %v", err)
	}
	storeClosed := false
	t.Cleanup(func() {
		if storeClosed {
			return
		}
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close migrated store: %v", cerr)
		}
	})

	var maxVer, migCount, v13Count int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); qerr != nil {
		t.Fatalf("query schema_migrations after upgrade: %v", qerr)
	}
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 13;`).Scan(&v13Count); qerr != nil {
		t.Fatalf("count migration v13 marker: %v", qerr)
	}
	if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion || v13Count != 1 {
		t.Fatalf("schema_migrations after upgrade = (max=%d, count=%d, v13=%d), want (%d, %d, 1)",
			maxVer, migCount, v13Count, CurrentSchemaVersion, CurrentSchemaVersion)
	}
	present, notNull, colType := v13SessionPinnedColumn(t, store.Reader(), "post-v13")
	if !present || notNull != 0 || !strings.EqualFold(colType, "INTEGER") {
		t.Fatalf("post-v13 sessions.pinned_at = (present=%v, notnull=%d, type=%q), want (true, 0, INTEGER)",
			present, notNull, colType)
	}
	if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
		t.Fatalf("post-v13 PRAGMA foreign_key_check returned %d row(s), want 0", got)
	}

	var prePinned sql.NullInt64
	var preUpdated int64
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT pinned_at, updated_at FROM sessions WHERE id = 's-v13-pin';`).Scan(&prePinned, &preUpdated); qerr != nil {
		t.Fatalf("query pre-existing session after upgrade: %v", qerr)
	}
	if prePinned.Valid {
		t.Fatalf("pre-existing session pinned_at = %d, want NULL", prePinned.Int64)
	}
	if preUpdated != oldTS {
		t.Fatalf("pre-existing session updated_at = %d, want %d (migration must not touch rows)", preUpdated, oldTS)
	}

	readSession := func(label string) (sql.NullInt64, int64) {
		t.Helper()
		var pinned sql.NullInt64
		var updated int64
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT pinned_at, updated_at FROM sessions WHERE id = 's-v13-pin';`).Scan(&pinned, &updated); qerr != nil {
			t.Fatalf("%s: query session pin state: %v", label, qerr)
		}
		return pinned, updated
	}

	// --- 3. SetSessionPinned: pin, idempotent re-pin, unpin, unknown session. ---
	pinTS := oldTS + 500
	if perr := store.SetSessionPinned(ctx, "s-v13-pin", true, pinTS); perr != nil {
		t.Fatalf("SetSessionPinned(pin): %v", perr)
	}
	pinned, updated := readSession("after pin")
	if !pinned.Valid || pinned.Int64 != pinTS {
		t.Fatalf("pinned_at after pin = %v, want %d", pinned, pinTS)
	}
	if updated != oldTS {
		t.Fatalf("updated_at after pin = %d, want %d (pin must not touch updated_at)", updated, oldTS)
	}

	if perr := store.SetSessionPinned(ctx, "s-v13-pin", true, pinTS+250); perr != nil {
		t.Fatalf("SetSessionPinned(re-pin): %v", perr)
	}
	pinned, updated = readSession("after re-pin")
	if !pinned.Valid || pinned.Int64 != pinTS {
		t.Fatalf("pinned_at after re-pin = %v, want original %d (re-pin must be idempotent)", pinned, pinTS)
	}
	if updated != oldTS {
		t.Fatalf("updated_at after re-pin = %d, want %d", updated, oldTS)
	}

	if perr := store.SetSessionPinned(ctx, "s-v13-pin", false, pinTS+500); perr != nil {
		t.Fatalf("SetSessionPinned(unpin): %v", perr)
	}
	pinned, updated = readSession("after unpin")
	if pinned.Valid {
		t.Fatalf("pinned_at after unpin = %d, want NULL", pinned.Int64)
	}
	if updated != oldTS {
		t.Fatalf("updated_at after unpin = %d, want %d (unpin must not touch updated_at)", updated, oldTS)
	}
	// Unpinning an already unpinned session stays idempotent.
	if perr := store.SetSessionPinned(ctx, "s-v13-pin", false, pinTS+900); perr != nil {
		t.Fatalf("SetSessionPinned(unpin twice): %v", perr)
	}
	if pinned, _ := readSession("after double unpin"); pinned.Valid {
		t.Fatalf("pinned_at after double unpin = %d, want NULL", pinned.Int64)
	}

	for _, pinFlag := range []bool{true, false} {
		uerr := store.SetSessionPinned(ctx, "s-v13-unknown", pinFlag, pinTS)
		if uerr == nil {
			t.Fatalf("SetSessionPinned(unknown, pinned=%v) returned nil, want ErrSessionNotFound", pinFlag)
		}
		if !errors.Is(uerr, ErrSessionNotFound) {
			t.Fatalf("SetSessionPinned(unknown, pinned=%v) err = %v, want ErrSessionNotFound", pinFlag, uerr)
		}
		if !strings.Contains(uerr.Error(), "s-v13-unknown") {
			t.Fatalf("SetSessionPinned(unknown, pinned=%v) err = %v, want session id in message", pinFlag, uerr)
		}
	}

	// --- 4. Reopen idempotently: v13 is recorded once, the column stays, and pins survive. ---
	if perr := store.SetSessionPinned(ctx, "s-v13-pin", true, pinTS+1000); perr != nil {
		t.Fatalf("SetSessionPinned(pin before reopen): %v", perr)
	}
	if cerr := store.Close(); cerr != nil {
		t.Fatalf("close migrated store before reopen: %v", cerr)
	}
	storeClosed = true

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(config.NewFakeClock(time.Unix(oldTS+9100, 0))))
	if err != nil {
		t.Fatalf("db.Open v13 reopen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened store: %v", cerr)
		}
	})

	var reopenMaxVer, reopenMigCount, reopenV13Count int
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&reopenMaxVer, &reopenMigCount); qerr != nil {
		t.Fatalf("query schema_migrations after reopen: %v", qerr)
	}
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 13;`).Scan(&reopenV13Count); qerr != nil {
		t.Fatalf("count v13 marker after reopen: %v", qerr)
	}
	if reopenMaxVer != CurrentSchemaVersion || reopenMigCount != CurrentSchemaVersion || reopenV13Count != 1 {
		t.Fatalf("reopen schema_migrations = (max=%d, count=%d, v13=%d), want (%d, %d, 1)",
			reopenMaxVer, reopenMigCount, reopenV13Count, CurrentSchemaVersion, CurrentSchemaVersion)
	}
	if present, notNull, _ := v13SessionPinnedColumn(t, reopened.Reader(), "post-reopen"); !present || notNull != 0 {
		t.Fatalf("post-reopen sessions.pinned_at = (present=%v, notnull=%d), want (true, 0)", present, notNull)
	}
	if got := v9ForeignKeyCheckRows(t, reopened.Reader()); got != 0 {
		t.Fatalf("post-reopen PRAGMA foreign_key_check returned %d row(s), want 0", got)
	}
	var reopenPinned sql.NullInt64
	var reopenUpdated int64
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT pinned_at, updated_at FROM sessions WHERE id = 's-v13-pin';`).Scan(&reopenPinned, &reopenUpdated); qerr != nil {
		t.Fatalf("query pin state after reopen: %v", qerr)
	}
	if !reopenPinned.Valid || reopenPinned.Int64 != pinTS+1000 {
		t.Fatalf("pinned_at after reopen = %v, want %d", reopenPinned, pinTS+1000)
	}
	if reopenUpdated != oldTS {
		t.Fatalf("updated_at after reopen = %d, want %d", reopenUpdated, oldTS)
	}

	// --- 5. Auto-archiving skips pinned sessions while still archiving expired idle peers. ---
	if _, ierr := reopened.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES ('s-v13-unpinned-idle', NULL, '[]', 'V13 Unpinned Idle Fixture', 'web', '/tmp/v13-unpinned', 'eng', 'mod', 'prof', 'idle', ?);`,
		oldTS); ierr != nil {
		t.Fatalf("seed unpinned idle session: %v", ierr)
	}
	archivedIDs, aerr := reopened.AutoArchiveExpiredSessions(ctx, oldTS+9100, 100)
	if aerr != nil {
		t.Fatalf("AutoArchiveExpiredSessions: %v", aerr)
	}
	if !slices.Equal(archivedIDs, []string{"s-v13-unpinned-idle"}) {
		t.Fatalf("AutoArchiveExpiredSessions = %v, want [s-v13-unpinned-idle] (pinned sessions must be skipped)", archivedIDs)
	}
	var pinnedState string
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT attention_state FROM sessions WHERE id = 's-v13-pin';`).Scan(&pinnedState); qerr != nil {
		t.Fatalf("query pinned session attention_state after auto-archive: %v", qerr)
	}
	if pinnedState != "idle" {
		t.Fatalf("pinned expired session attention_state = %q, want %q (auto-archive must skip pinned sessions)", pinnedState, "idle")
	}
	var peerState string
	var peerPinned sql.NullInt64
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT attention_state, pinned_at FROM sessions WHERE id = 's-v13-unpinned-idle';`).Scan(&peerState, &peerPinned); qerr != nil {
		t.Fatalf("query unpinned peer after auto-archive: %v", qerr)
	}
	if peerState != "archived" {
		t.Fatalf("unpinned expired session attention_state = %q, want %q", peerState, "archived")
	}
	if peerPinned.Valid {
		t.Fatalf("auto-archived unpinned session pinned_at = %d, want NULL", peerPinned.Int64)
	}
}

// TestSchemaV12ProjectMonogramRenameUpdatesSessionProjectTokens proves that renaming a project
// monogram through raw SQL (no Go helper involved) immediately rewrites session_project_tokens
// for every session bound to that project, primary or linked, so project-filtered search flips
// from the old monogram to the new one without touching events_fts.
func TestSchemaV12ProjectMonogramRenameUpdatesSessionProjectTokens(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	now := clk.Now().Unix()

	seedProject(t, store, "p1", "AAA")
	seedProject(t, store, "p2", "CCC")
	seedSession(t, store, "s-mono-primary", strPtr("p1"), "主要セッション", "idle")
	seedSession(t, store, "s-mono-linked", strPtr("p2"), "関連セッション", "idle")
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET linked_project_ids = '["p1"]' WHERE id = 's-mono-linked';`); err != nil {
		t.Fatalf("link p1 to s-mono-linked: %v", err)
	}

	insertEvent := func(sessionID string, turnSeq int, summary string, ts int64) int64 {
		t.Helper()
		seq, ierr := store.InsertEvent(ctx, EventRecord{
			SessionID:   sessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "user_message",
			SummaryText: summary,
			CreatedAt:   ts,
		})
		if ierr != nil {
			t.Fatalf("InsertEvent(%s, %q): %v", sessionID, summary, ierr)
		}
		return seq
	}
	seqPrimary := insertEvent("s-mono-primary", 1, "認証ログの監査", now)
	seqLinked := insertEvent("s-mono-linked", 1, "認証の関連調査", now+1)

	searchSeqs := func(project, query string) []int64 {
		t.Helper()
		hits, serr := store.SearchEvents(ctx, project, query)
		if serr != nil {
			t.Fatalf("SearchEvents(%s, %q): %v", project, query, serr)
		}
		out := make([]int64, 0, len(hits))
		for _, h := range hits {
			out = append(out, h.Seq)
		}
		slices.Sort(out)
		return out
	}
	projectMonos := func(sessionID string) []string {
		t.Helper()
		rows, qerr := store.Reader().QueryContext(ctx,
			`SELECT project_mono FROM session_project_tokens WHERE session_id = ? ORDER BY project_mono;`, sessionID)
		if qerr != nil {
			t.Fatalf("query session_project_tokens for %s: %v", sessionID, qerr)
		}
		var monos []string
		for rows.Next() {
			var mono string
			if serr := rows.Scan(&mono); serr != nil {
				t.Fatalf("scan session_project_tokens for %s: %v", sessionID, serr)
			}
			monos = append(monos, mono)
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("iterate session_project_tokens for %s: %v", sessionID, rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close session_project_tokens for %s: %v", sessionID, cerr)
		}
		return monos
	}

	// --- 1. Before the rename both sessions resolve to AAA, and the linked session keeps the
	//        unrelated CCC token of its primary project. ---
	if monos := projectMonos("s-mono-primary"); !slices.Equal(monos, []string{"AAA"}) {
		t.Fatalf("pre-rename session_project_tokens(s-mono-primary) = %v, want [AAA]", monos)
	}
	if monos := projectMonos("s-mono-linked"); !slices.Equal(monos, []string{"AAA", "CCC"}) {
		t.Fatalf("pre-rename session_project_tokens(s-mono-linked) = %v, want [AAA CCC]", monos)
	}
	if got := searchSeqs("AAA", "認証"); !slices.Equal(got, []int64{seqPrimary, seqLinked}) {
		t.Fatalf("pre-rename SearchEvents(AAA, 認証) seqs = %v, want %v", got, []int64{seqPrimary, seqLinked})
	}
	if got := searchSeqs("BBB", "認証"); len(got) != 0 {
		t.Fatalf("pre-rename SearchEvents(BBB, 認証) seqs = %v, want none", got)
	}
	if got := searchSeqs("CCC", "認証"); !slices.Equal(got, []int64{seqLinked}) {
		t.Fatalf("pre-rename SearchEvents(CCC, 認証) seqs = %v, want %v", got, []int64{seqLinked})
	}

	// --- 2. A raw-SQL monogram rename rewrites session_project_tokens atomically. ---
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE projects SET monogram = 'BBB' WHERE id = 'p1';`); err != nil {
		t.Fatalf("raw-SQL UPDATE projects SET monogram: %v", err)
	}
	if monos := projectMonos("s-mono-primary"); !slices.Equal(monos, []string{"BBB"}) {
		t.Fatalf("post-rename session_project_tokens(s-mono-primary) = %v, want [BBB]", monos)
	}
	if monos := projectMonos("s-mono-linked"); !slices.Equal(monos, []string{"BBB", "CCC"}) {
		t.Fatalf("post-rename session_project_tokens(s-mono-linked) = %v, want [BBB CCC]", monos)
	}
	var staleRows int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_project_tokens WHERE project_mono = 'AAA';`).Scan(&staleRows); qerr != nil {
		t.Fatalf("count stale session_project_tokens rows: %v", qerr)
	}
	if staleRows != 0 {
		t.Fatalf("session_project_tokens still holds %d AAA rows after the rename, want 0", staleRows)
	}

	// --- 3. Search flips immediately: BBB hits both sessions, AAA hits nothing, CCC is intact. ---
	if got := searchSeqs("BBB", "認証"); !slices.Equal(got, []int64{seqPrimary, seqLinked}) {
		t.Fatalf("post-rename SearchEvents(BBB, 認証) seqs = %v, want %v", got, []int64{seqPrimary, seqLinked})
	}
	if got := searchSeqs("AAA", "認証"); len(got) != 0 {
		t.Fatalf("post-rename SearchEvents(AAA, 認証) seqs = %v, want none", got)
	}
	if got := searchSeqs("CCC", "認証"); !slices.Equal(got, []int64{seqLinked}) {
		t.Fatalf("post-rename SearchEvents(CCC, 認証) seqs = %v, want %v", got, []int64{seqLinked})
	}
	hits, err := store.SearchEvents(ctx, "BBB", "認証ログ")
	if err != nil {
		t.Fatalf("post-rename SearchEvents(BBB, 認証ログ): %v", err)
	}
	if len(hits) != 1 || hits[0].Seq != seqPrimary {
		t.Fatalf("post-rename SearchEvents(BBB, 認証ログ) = %+v, want 1 hit seq=%d", hits, seqPrimary)
	}
	if hits[0].ProjectTokens != "proj:BBB" {
		t.Fatalf("post-rename hit ProjectTokens = %q, want proj:BBB", hits[0].ProjectTokens)
	}

	// --- 4. events_fts keeps carrying no project metadata across the rename. ---
	for _, seq := range []int64{seqPrimary, seqLinked} {
		var title, tokens string
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT title, project_tokens FROM events_fts WHERE rowid = ?;`, seq).Scan(&title, &tokens); qerr != nil {
			t.Fatalf("query events_fts row %d: %v", seq, qerr)
		}
		if title != "" || tokens != "" {
			t.Fatalf("events_fts(rowid=%d) title=%q project_tokens=%q, want both blank", seq, title, tokens)
		}
	}
}

// TestSchemaV12ProjectMonogramRenamePreservesGeneralTokens proves the rename trigger is
// symmetric with the project-delete trigger: renaming a project whose monogram happens to be
// the reserved GENERAL must not strip the GENERAL tokens of unassigned sessions.
func TestSchemaV12ProjectMonogramRenamePreservesGeneralTokens(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	seedProject(t, store, "p-gen", "GENERAL")
	seedSession(t, store, "s-unassigned", nil, "未割当セッション", "idle")
	seedSession(t, store, "s-gen-owned", strPtr("p-gen"), "GENERAL 所有セッション", "idle")

	sessionTokens := func(sessionID string) []string {
		t.Helper()
		rows, qerr := store.Reader().QueryContext(ctx,
			`SELECT project_mono FROM session_project_tokens WHERE session_id = ? ORDER BY project_mono;`, sessionID)
		if qerr != nil {
			t.Fatalf("query session_project_tokens for %s: %v", sessionID, qerr)
		}
		var monos []string
		for rows.Next() {
			var mono string
			if serr := rows.Scan(&mono); serr != nil {
				t.Fatalf("scan session_project_tokens for %s: %v", sessionID, serr)
			}
			monos = append(monos, mono)
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("iterate session_project_tokens for %s: %v", sessionID, rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close session_project_tokens for %s: %v", sessionID, cerr)
		}
		return monos
	}

	if got := sessionTokens("s-unassigned"); !slices.Equal(got, []string{"GENERAL"}) {
		t.Fatalf("pre-rename session_project_tokens(s-unassigned) = %v, want [GENERAL]", got)
	}
	if got := sessionTokens("s-gen-owned"); !slices.Equal(got, []string{"GENERAL"}) {
		t.Fatalf("pre-rename session_project_tokens(s-gen-owned) = %v, want [GENERAL]", got)
	}

	// A raw-SQL rename away from GENERAL rewrites only the owning session's token.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE projects SET monogram = 'REN' WHERE id = 'p-gen';`); err != nil {
		t.Fatalf("raw-SQL UPDATE projects SET monogram: %v", err)
	}
	if got := sessionTokens("s-unassigned"); !slices.Equal(got, []string{"GENERAL"}) {
		t.Fatalf("post-rename session_project_tokens(s-unassigned) = %v, want [GENERAL]", got)
	}
	if got := sessionTokens("s-gen-owned"); !slices.Equal(got, []string{"REN"}) {
		t.Fatalf("post-rename session_project_tokens(s-gen-owned) = %v, want [REN]", got)
	}
}

// v14ColumnInfo inspects PRAGMA table_info(table) for the named column.
func v14ColumnInfo(t *testing.T, q v9Queryer, table, column, label string) (present bool, notNull int, colType string) {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), fmt.Sprintf(`PRAGMA table_info(%s);`, table))
	if err != nil {
		t.Fatalf("%s: pragma table_info(%s): %v", label, table, err)
	}
	for rows.Next() {
		var (
			cid        int
			name       string
			typ        string
			nn         int
			defaultVal sql.NullString
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &typ, &nn, &defaultVal, &pk); serr != nil {
			cerr := rows.Close()
			t.Fatalf("%s: scan pragma table_info(%s): %v (close=%v)", label, table, serr, cerr)
		}
		if name == column {
			present, notNull, colType = true, nn, typ
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("%s: iterate pragma table_info(%s): %v (close=%v)", label, table, rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("%s: close pragma table_info(%s): %v", label, table, cerr)
	}
	return present, notNull, colType
}

// TestSchemaV14SwarmReviewRoundsMigration upgrades a genuine v13 database through db.Open so
// migration 0014_swarm_review_rounds is the only writer of the four nullable round columns,
// then proves NULL round-trips for pre-existing rows, NULL/0/N/-1 round-trip, migration reopen
// stays idempotent, and the reader pool stays read-only.
func TestSchemaV14SwarmReviewRoundsMigration(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-v13.db")
	oldTS := int64(1700000000)

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}

	// --- 1. Materialize a genuine v13 database (migrations v1..v13 only). ---
	rawDB, err := sql.Open(DriverName, sqliteFileURI(dbPath, "_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"))
	if err != nil {
		t.Fatalf("sql.Open v13 fixture: %v", err)
	}
	fixtureClosed := false
	t.Cleanup(func() {
		if fixtureClosed {
			return
		}
		if cerr := rawDB.Close(); cerr != nil {
			t.Errorf("close v13 fixture: %v", cerr)
		}
	})
	applyMigrationsUpToForTest(t, rawDB, 13)

	// Migration v1 replays the current DDL, so drop the v14 columns to reconstruct the genuine
	// historical v13 state (projects and sessions without the four round columns) before db.Open.
	dropStmts := []string{
		`ALTER TABLE projects DROP COLUMN plan_swarm_review_rounds;`,
		`ALTER TABLE projects DROP COLUMN impl_swarm_review_rounds;`,
		`ALTER TABLE sessions DROP COLUMN plan_swarm_review_rounds;`,
		`ALTER TABLE sessions DROP COLUMN impl_swarm_review_rounds;`,
	}
	for _, stmt := range dropStmts {
		if _, derr := rawDB.ExecContext(ctx, stmt); derr != nil {
			t.Fatalf("drop v14 column (%s) to reconstruct historical v13 fixture: %v", stmt, derr)
		}
	}
	roundCols := []struct {
		table  string
		column string
	}{
		{"projects", "plan_swarm_review_rounds"},
		{"projects", "impl_swarm_review_rounds"},
		{"sessions", "plan_swarm_review_rounds"},
		{"sessions", "impl_swarm_review_rounds"},
	}
	for _, c := range roundCols {
		if present, _, _ := v14ColumnInfo(t, rawDB, c.table, c.column, "v13 fixture"); present {
			t.Fatalf("v13 fixture %s already has %s; fixture must predate migration 0014", c.table, c.column)
		}
	}
	if _, eerr := rawDB.ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p-v14', 'VFE', 'app', 'V14 Fixture', '/tmp/v14', 'aqua', ?);`,
		oldTS); eerr != nil {
		t.Fatalf("seed v13 project: %v", eerr)
	}
	if _, eerr := rawDB.ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES ('s-v14', 'p-v14', '[]', 'V14 Session Fixture', 'web', '/tmp/v14', 'eng', 'mod', 'prof', 'idle', ?);`,
		oldTS); eerr != nil {
		t.Fatalf("seed v13 session: %v", eerr)
	}
	if cerr := rawDB.Close(); cerr != nil {
		t.Fatalf("close v13 fixture: %v", cerr)
	}
	fixtureClosed = true

	// --- 2. Reopen through db.Open so migration v14 adds the four round columns. ---
	clk := config.NewFakeClock(time.Unix(oldTS+100, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open v13 fixture: %v", err)
	}
	storeClosed := false
	t.Cleanup(func() {
		if storeClosed {
			return
		}
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close migrated store: %v", cerr)
		}
	})

	var maxVer, migCount, v14Count int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); qerr != nil {
		t.Fatalf("query schema_migrations after upgrade: %v", qerr)
	}
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 14;`).Scan(&v14Count); qerr != nil {
		t.Fatalf("count migration v14 marker: %v", qerr)
	}
	if maxVer != CurrentSchemaVersion || migCount != CurrentSchemaVersion || v14Count != 1 {
		t.Fatalf("schema_migrations after upgrade = (max=%d, count=%d, v14=%d), want (%d, %d, 1)",
			maxVer, migCount, v14Count, CurrentSchemaVersion, CurrentSchemaVersion)
	}
	for _, c := range roundCols {
		present, notNull, colType := v14ColumnInfo(t, store.Reader(), c.table, c.column, "post-v14")
		if !present || notNull != 0 || !strings.EqualFold(colType, "INTEGER") {
			t.Fatalf("post-v14 %s.%s = (present=%v, notnull=%d, type=%q), want (true, 0, INTEGER)",
				c.table, c.column, present, notNull, colType)
		}
	}
	if got := v9ForeignKeyCheckRows(t, store.Reader()); got != 0 {
		t.Fatalf("post-v14 PRAGMA foreign_key_check returned %d row(s), want 0", got)
	}

	// --- 3. Existing rows default to NULL on all four columns. ---
	var pPlan, pImpl, sPlan, sImpl sql.NullInt64
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'p-v14';`).Scan(&pPlan, &pImpl); qerr != nil {
		t.Fatalf("query pre-existing project after upgrade: %v", qerr)
	}
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM sessions WHERE id = 's-v14';`).Scan(&sPlan, &sImpl); qerr != nil {
		t.Fatalf("query pre-existing session after upgrade: %v", qerr)
	}
	if pPlan.Valid || pImpl.Valid || sPlan.Valid || sImpl.Valid {
		t.Fatalf("pre-existing round values = project(%v,%v) session(%v,%v), want all NULL",
			pPlan, pImpl, sPlan, sImpl)
	}

	// --- 4. Round-trip NULL / 0 / N / -1 through both tables. ---
	readProjectRounds := func(label string) (sql.NullInt64, sql.NullInt64) {
		t.Helper()
		var plan, impl sql.NullInt64
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'p-v14';`).Scan(&plan, &impl); qerr != nil {
			t.Fatalf("%s: query project rounds: %v", label, qerr)
		}
		return plan, impl
	}
	readSessionRounds := func(label string) (sql.NullInt64, sql.NullInt64) {
		t.Helper()
		var plan, impl sql.NullInt64
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM sessions WHERE id = 's-v14';`).Scan(&plan, &impl); qerr != nil {
			t.Fatalf("%s: query session rounds: %v", label, qerr)
		}
		return plan, impl
	}

	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE projects SET plan_swarm_review_rounds = 0, impl_swarm_review_rounds = -1 WHERE id = 'p-v14';`); uerr != nil {
		t.Fatalf("update project rounds to (0, -1): %v", uerr)
	}
	pPlan, pImpl = readProjectRounds("after project update (0, -1)")
	if !pPlan.Valid || pPlan.Int64 != 0 || !pImpl.Valid || pImpl.Int64 != -1 {
		t.Fatalf("project rounds after update = (%v, %v), want (0, -1)", pPlan, pImpl)
	}

	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE projects SET plan_swarm_review_rounds = NULL, impl_swarm_review_rounds = 3 WHERE id = 'p-v14';`); uerr != nil {
		t.Fatalf("update project rounds to (NULL, 3): %v", uerr)
	}
	pPlan, pImpl = readProjectRounds("after project update (NULL, 3)")
	if pPlan.Valid || !pImpl.Valid || pImpl.Int64 != 3 {
		t.Fatalf("project rounds after update = (%v, %v), want (NULL, 3)", pPlan, pImpl)
	}

	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET plan_swarm_review_rounds = 7, impl_swarm_review_rounds = 0 WHERE id = 's-v14';`); uerr != nil {
		t.Fatalf("update session rounds to (7, 0): %v", uerr)
	}
	sPlan, sImpl = readSessionRounds("after session update (7, 0)")
	if !sPlan.Valid || sPlan.Int64 != 7 || !sImpl.Valid || sImpl.Int64 != 0 {
		t.Fatalf("session rounds after update = (%v, %v), want (7, 0)", sPlan, sImpl)
	}

	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET plan_swarm_review_rounds = -1, impl_swarm_review_rounds = NULL WHERE id = 's-v14';`); uerr != nil {
		t.Fatalf("update session rounds to (-1, NULL): %v", uerr)
	}
	sPlan, sImpl = readSessionRounds("after session update (-1, NULL)")
	if !sPlan.Valid || sPlan.Int64 != -1 || sImpl.Valid {
		t.Fatalf("session rounds after update = (%v, %v), want (-1, NULL)", sPlan, sImpl)
	}

	// --- 5. Reader pool stays read-only after migration. ---
	var readerQO int
	if qerr := store.Reader().QueryRowContext(ctx, `PRAGMA query_only;`).Scan(&readerQO); qerr != nil {
		t.Fatalf("reader query_only: %v", qerr)
	}
	if readerQO != 1 {
		t.Fatalf("reader query_only = %d, want 1", readerQO)
	}
	if _, werr := store.Reader().ExecContext(ctx,
		`UPDATE projects SET plan_swarm_review_rounds = 1 WHERE id = 'p-v14';`); werr == nil {
		t.Fatal("expected reader pool to reject write to projects.plan_swarm_review_rounds under query_only=1")
	}

	// --- 6. Reopen idempotently: v14 recorded once and stored rounds survive. ---
	if cerr := store.Close(); cerr != nil {
		t.Fatalf("close migrated store before reopen: %v", cerr)
	}
	storeClosed = true
	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open reopened v14 fixture: %v", err)
	}
	reopenClosed := false
	t.Cleanup(func() {
		if reopenClosed {
			return
		}
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close reopened store: %v", cerr)
		}
	})

	var reopenMaxVer, reopenMigCount, reopenV14Count int
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&reopenMaxVer, &reopenMigCount); qerr != nil {
		t.Fatalf("query schema_migrations after reopen: %v", qerr)
	}
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 14;`).Scan(&reopenV14Count); qerr != nil {
		t.Fatalf("count migration v14 after reopen: %v", qerr)
	}
	if reopenMaxVer != CurrentSchemaVersion || reopenMigCount != CurrentSchemaVersion || reopenV14Count != 1 {
		t.Fatalf("schema_migrations after reopen = (max=%d, count=%d, v14=%d), want (%d, %d, 1)",
			reopenMaxVer, reopenMigCount, reopenV14Count, CurrentSchemaVersion, CurrentSchemaVersion)
	}
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = 'p-v14';`).Scan(&pPlan, &pImpl); qerr != nil {
		t.Fatalf("query project rounds after reopen: %v", qerr)
	}
	if pPlan.Valid || !pImpl.Valid || pImpl.Int64 != 3 {
		t.Fatalf("project rounds after reopen = (%v, %v), want (NULL, 3)", pPlan, pImpl)
	}
	if qerr := reopened.Reader().QueryRowContext(ctx,
		`SELECT plan_swarm_review_rounds, impl_swarm_review_rounds FROM sessions WHERE id = 's-v14';`).Scan(&sPlan, &sImpl); qerr != nil {
		t.Fatalf("query session rounds after reopen: %v", qerr)
	}
	if !sPlan.Valid || sPlan.Int64 != -1 || sImpl.Valid {
		t.Fatalf("session rounds after reopen = (%v, %v), want (-1, NULL)", sPlan, sImpl)
	}
	if cerr := reopened.Close(); cerr != nil {
		t.Fatalf("close reopened store: %v", cerr)
	}
	reopenClosed = true
}

func TestSessionDraftInputTombstoneSemantics(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	// Live draft is visible before any tombstone.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-tomb",
		Text:            "live draft",
		AttachmentsJSON: `[]`,
		UpdatedAt:       2000,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied v1 = (%v, %v), want (true, nil)", applied, err)
	}
	inputs, err := store.ListSessionDraftInputs(ctx, 100)
	if err != nil || len(inputs) != 1 || inputs[0].SessionID != "sess-tomb" || inputs[0].Text != "live draft" {
		t.Fatalf("ListSessionDraftInputs before clear = (%+v, %v), want sess-tomb live draft", inputs, err)
	}

	// Clear writes an empty tombstone row that hides the row from ListSessionDraftInputs.
	deleted, effective, applied, err := store.ClearSessionDraftInput(ctx, "sess-tomb", 3000, false)
	if err != nil || !applied || !deleted || effective != 3000 {
		t.Fatalf("ClearSessionDraftInput = (%v, %v, %v, %v), want (true, 3000, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err := store.GetSessionDraftInput(ctx, "sess-tomb")
	if err != nil || !found || rec.Text != "" || rec.AttachmentsJSON != "[]" || rec.UpdatedAt != 3000 {
		t.Fatalf("GetSessionDraftInput tombstone = (%+v, %v, %v), want empty row at 3000", rec, found, err)
	}
	inputs, err = store.ListSessionDraftInputs(ctx, 100)
	if err != nil || len(inputs) != 0 {
		t.Fatalf("ListSessionDraftInputs after tombstone = (%+v, %v), want empty", inputs, err)
	}

	// Stale PUTs (< and == tombstone timestamp) are rejected.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-tomb",
		Text:            "older",
		AttachmentsJSON: `[]`,
		UpdatedAt:       2999,
	}); err != nil || applied {
		t.Fatalf("stale PUT (< tombstone) = (%v, %v), want (false, nil)", applied, err)
	}
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-tomb",
		Text:            "equal",
		AttachmentsJSON: `[]`,
		UpdatedAt:       3000,
	}); err != nil || applied {
		t.Fatalf("stale PUT (== tombstone) = (%v, %v), want (false, nil)", applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-tomb")
	if err != nil || !found || rec.Text != "" || rec.UpdatedAt != 3000 {
		t.Fatalf("GetSessionDraftInput after stale PUTs = (%+v, %v, %v), want untouched tombstone", rec, found, err)
	}

	// Newer PUT supersedes the tombstone.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-tomb",
		Text:            "resurrected",
		AttachmentsJSON: `[]`,
		UpdatedAt:       3001,
	}); err != nil || !applied {
		t.Fatalf("newer PUT (> tombstone) = (%v, %v), want (true, nil)", applied, err)
	}
	inputs, err = store.ListSessionDraftInputs(ctx, 100)
	if err != nil || len(inputs) != 1 || inputs[0].Text != "resurrected" || inputs[0].UpdatedAt != 3001 {
		t.Fatalf("ListSessionDraftInputs after newer PUT = (%+v, %v), want resurrected at 3001", inputs, err)
	}

	// Stale non-forced ClearSessionDraftInput is rejected without touching the newer row.
	deleted, effective, applied, err = store.ClearSessionDraftInput(ctx, "sess-tomb", 2500, false)
	if err != nil || applied || deleted || effective != 3001 {
		t.Fatalf("stale ClearSessionDraftInput = (%v, %v, %v, %v), want (false, 3001, false, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-tomb")
	if err != nil || !found || rec.Text != "resurrected" || rec.UpdatedAt != 3001 {
		t.Fatalf("GetSessionDraftInput after stale clear = (%+v, %v, %v), want untouched newer row", rec, found, err)
	}

	// Forced clear advances past a client-ahead existing timestamp.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-tomb",
		Text:            "client-ahead",
		AttachmentsJSON: `[]`,
		UpdatedAt:       9000,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied client-ahead = (%v, %v), want (true, nil)", applied, err)
	}
	deleted, effective, applied, err = store.ClearSessionDraftInput(ctx, "sess-tomb", 4000, true)
	if err != nil || !applied || !deleted || effective != 9001 {
		t.Fatalf("forced ClearSessionDraftInput = (%v, %v, %v, %v), want (true, 9001, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-tomb")
	if err != nil || !found || rec.Text != "" || rec.AttachmentsJSON != "[]" || rec.UpdatedAt != 9001 {
		t.Fatalf("GetSessionDraftInput after forced clear = (%+v, %v, %v), want empty row at 9001", rec, found, err)
	}

	// Clearing a missing session still records a tombstone with applied=true, deleted=false.
	deleted, effective, applied, err = store.ClearSessionDraftInput(ctx, "sess-missing", 3100, false)
	if err != nil || !applied || deleted || effective != 3100 {
		t.Fatalf("ClearSessionDraftInput missing = (%v, %v, %v, %v), want (false, 3100, true, nil)", deleted, effective, applied, err)
	}

	// More than 100 newer tombstones must not crowd live drafts out of ListSessionDraftInputs(100).
	for i := 0; i < 150; i++ {
		sid := fmt.Sprintf("tomb-%03d", i)
		if _, _, applied, err := store.ClearSessionDraftInput(ctx, sid, int64(100000+i), false); err != nil || !applied {
			t.Fatalf("ClearSessionDraftInput(%s) = applied=%v err=%v, want applied", sid, applied, err)
		}
	}
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "live-1",
		Text:            "still here",
		AttachmentsJSON: `[]`,
		UpdatedAt:       500,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied live-1 = (%v, %v), want (true, nil)", applied, err)
	}
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "live-att-only",
		Text:            "",
		AttachmentsJSON: `[{"id":"att-1","name":"file.txt","sha256":"` + strings.Repeat("a", 64) + `"}]`,
		UpdatedAt:       400,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied live-att-only = (%v, %v), want (true, nil)", applied, err)
	}
	inputs, err = store.ListSessionDraftInputs(ctx, 100)
	if err != nil || len(inputs) != 2 {
		t.Fatalf("ListSessionDraftInputs(100) with tombstones = (%+v, %v), want 2 live drafts", inputs, err)
	}
	if inputs[0].SessionID != "live-1" || inputs[1].SessionID != "live-att-only" {
		t.Fatalf("ListSessionDraftInputs(100) live drafts = %q, %q, want live-1, live-att-only", inputs[0].SessionID, inputs[1].SessionID)
	}
}

func TestSessionDraftInputClearMatchingAndOverflowGuard(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-match",
		Text:            "matching text",
		AttachmentsJSON: `[]`,
		UpdatedAt:       1000,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied = (%v, %v), want (true, nil)", applied, err)
	}
	if _, _, _, err := store.ClearMatchingSessionDraftInput(ctx, "  ", "matching text", 5000); err == nil {
		t.Fatal("ClearMatchingSessionDraftInput(empty session) = nil error, want error")
	}
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-match", "", 5000); err != nil || deleted || applied || effective != 0 {
		t.Fatalf("ClearMatchingSessionDraftInput empty content = (%v, %v, %v, %v), want (false, 0, false, nil)", deleted, effective, applied, err)
	}
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-missing", "matching text", 5000); err != nil || deleted || applied || effective != 0 {
		t.Fatalf("ClearMatchingSessionDraftInput missing = (%v, %v, %v, %v), want (false, 0, false, nil)", deleted, effective, applied, err)
	}
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-match", "different text", 5000); err != nil || deleted || applied || effective != 1000 {
		t.Fatalf("ClearMatchingSessionDraftInput non-matching = (%v, %v, %v, %v), want (false, 1000, false, nil)", deleted, effective, applied, err)
	}
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-match", "  matching text  ", 5000); err != nil || !deleted || !applied || effective != 5000 {
		t.Fatalf("ClearMatchingSessionDraftInput matching = (%v, %v, %v, %v), want (true, 5000, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err := store.GetSessionDraftInput(ctx, "sess-match")
	if err != nil || !found || rec.Text != "" || rec.AttachmentsJSON != "[]" || rec.UpdatedAt != 5000 {
		t.Fatalf("GetSessionDraftInput after matching clear = (%+v, %v, %v), want empty tombstone at 5000", rec, found, err)
	}

	// A concurrent edit with different text is preserved and blocks a stale send clear.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-match",
		Text:            "concurrent edit",
		AttachmentsJSON: `[]`,
		UpdatedAt:       9000,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied concurrent = (%v, %v), want (true, nil)", applied, err)
	}
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-match", "stale content", 9500); err != nil || deleted || applied || effective != 9000 {
		t.Fatalf("ClearMatchingSessionDraftInput concurrent = (%v, %v, %v, %v), want (false, 9000, false, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-match")
	if err != nil || !found || rec.Text != "concurrent edit" || rec.UpdatedAt != 9000 {
		t.Fatalf("GetSessionDraftInput after concurrent mismatch = (%+v, %v, %v), want preserved edit", rec, found, err)
	}
	// Matching clear with a clock behind the stored row advances past it.
	if deleted, effective, applied, err := store.ClearMatchingSessionDraftInput(ctx, "sess-match", "concurrent edit", 100); err != nil || !deleted || !applied || effective != 9001 {
		t.Fatalf("ClearMatchingSessionDraftInput clock-behind = (%v, %v, %v, %v), want (true, 9001, true, nil)", deleted, effective, applied, err)
	}

	// Forced ClearSessionDraftInput guards against int64 overflow at math.MaxInt64.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-overflow",
		Text:            "max ts draft",
		AttachmentsJSON: `[]`,
		UpdatedAt:       math.MaxInt64,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied max = (%v, %v), want (true, nil)", applied, err)
	}
	deleted, effective, applied, err := store.ClearSessionDraftInput(ctx, "sess-overflow", 1000, true)
	if err != nil || !applied || !deleted || effective != math.MaxInt64 {
		t.Fatalf("ClearSessionDraftInput max overflow = (%v, %v, %v, %v), want (true, MaxInt64, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-overflow")
	if err != nil || !found || rec.Text != "" || rec.UpdatedAt != math.MaxInt64 {
		t.Fatalf("GetSessionDraftInput after max overflow clear = (%+v, %v, %v), want tombstone at MaxInt64", rec, found, err)
	}
}

func TestDeletePromptDraftIfNotNewer(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()
	seed := func(id string, updatedAt int64) {
		t.Helper()
		if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
			ID:          id,
			PayloadJSON: `{"id":"` + id + `","text":"draft"}`,
			CreatedAt:   1000,
			UpdatedAt:   updatedAt,
		}); err != nil {
			t.Fatalf("UpsertPromptDraft(%s): %v", id, err)
		}
	}
	seed("draft-cond", 2000)

	// Stale delete is rejected and keeps the row.
	deleted, effective, applied, err := store.DeletePromptDraftIfNotNewer(ctx, "draft-cond", 1500, false)
	if err != nil || deleted || applied || effective != 2000 {
		t.Fatalf("stale DeletePromptDraftIfNotNewer = (%v, %v, %v, %v), want (false, 2000, false, nil)", deleted, effective, applied, err)
	}
	if rows, lerr := store.ListPromptDrafts(ctx, 10); lerr != nil || len(rows) != 1 || rows[0].ID != "draft-cond" {
		t.Fatalf("ListPromptDrafts after stale delete = (%+v, %v), want draft-cond", rows, lerr)
	}

	// Newer delete removes the row with the caller timestamp.
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-cond", 2500, false)
	if err != nil || !deleted || !applied || effective != 2500 {
		t.Fatalf("newer DeletePromptDraftIfNotNewer = (%v, %v, %v, %v), want (true, 2500, true, nil)", deleted, effective, applied, err)
	}

	// Missing draft reports applied=true, deleted=false at the caller timestamp.
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-gone", 3000, false)
	if err != nil || deleted || !applied || effective != 3000 {
		t.Fatalf("missing DeletePromptDraftIfNotNewer = (%v, %v, %v, %v), want (false, 3000, true, nil)", deleted, effective, applied, err)
	}

	// Forced delete advances past an equal-or-newer stored timestamp.
	seed("draft-force-eq", 4000)
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-force-eq", 4000, true)
	if err != nil || !deleted || !applied || effective != 4001 {
		t.Fatalf("forced DeletePromptDraftIfNotNewer equal = (%v, %v, %v, %v), want (true, 4001, true, nil)", deleted, effective, applied, err)
	}
	seed("draft-force-new", 4000)
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-force-new", 5000, true)
	if err != nil || !deleted || !applied || effective != 5000 {
		t.Fatalf("forced DeletePromptDraftIfNotNewer newer = (%v, %v, %v, %v), want (true, 5000, true, nil)", deleted, effective, applied, err)
	}
	if _, _, _, derr := store.DeletePromptDraftIfNotNewer(ctx, " ", 5000, false); derr == nil {
		t.Fatal("DeletePromptDraftIfNotNewer(empty id) = nil error, want error")
	}
}

func TestForcedDraftTimestampSaturationAtMaxDraftUpdatedAtMs(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()

	// Forced ClearSessionDraftInput on an existing row already at the cap saturates at the cap
	// instead of emitting MaxDraftUpdatedAtMs+1, and blocks equal-ms resurrection.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-cap-clear",
		Text:            "cap draft",
		AttachmentsJSON: `[]`,
		UpdatedAt:       MaxDraftUpdatedAtMs,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied cap clear = (%v, %v), want (true, nil)", applied, err)
	}
	deleted, effective, applied, err := store.ClearSessionDraftInput(ctx, "sess-cap-clear", 1000, true)
	if err != nil || !applied || !deleted || effective != MaxDraftUpdatedAtMs {
		t.Fatalf("ClearSessionDraftInput cap saturation = (%v, %v, %v, %v), want (true, MaxDraftUpdatedAtMs, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err := store.GetSessionDraftInput(ctx, "sess-cap-clear")
	if err != nil || !found || rec.Text != "" || rec.AttachmentsJSON != "[]" || rec.UpdatedAt != MaxDraftUpdatedAtMs {
		t.Fatalf("GetSessionDraftInput after cap clear = (%+v, %v, %v), want tombstone at MaxDraftUpdatedAtMs", rec, found, err)
	}
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-cap-clear",
		Text:            "equal-ms resurrection",
		AttachmentsJSON: `[]`,
		UpdatedAt:       MaxDraftUpdatedAtMs,
	}); err != nil || applied {
		t.Fatalf("UpsertSessionDraftInputApplied equal-ms at cap = (%v, %v), want (false, nil)", applied, err)
	}

	// Caller nowMs above the cap is clamped (missing row records an applied tombstone at the cap).
	deleted, effective, applied, err = store.ClearSessionDraftInput(ctx, "sess-cap-missing", MaxDraftUpdatedAtMs+5000, true)
	if err != nil || !applied || deleted || effective != MaxDraftUpdatedAtMs {
		t.Fatalf("ClearSessionDraftInput missing over-cap = (%v, %v, %v, %v), want (false, MaxDraftUpdatedAtMs, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-cap-missing")
	if err != nil || !found || rec.UpdatedAt != MaxDraftUpdatedAtMs {
		t.Fatalf("GetSessionDraftInput after over-cap missing clear = (%+v, %v, %v), want tombstone at MaxDraftUpdatedAtMs", rec, found, err)
	}

	// ClearMatchingSessionDraftInput on an existing row at the cap saturates at the cap.
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-cap-match",
		Text:            "cap matching",
		AttachmentsJSON: `[]`,
		UpdatedAt:       MaxDraftUpdatedAtMs,
	}); err != nil || !applied {
		t.Fatalf("UpsertSessionDraftInputApplied cap match = (%v, %v), want (true, nil)", applied, err)
	}
	deleted, effective, applied, err = store.ClearMatchingSessionDraftInput(ctx, "sess-cap-match", "cap matching", 1000)
	if err != nil || !applied || !deleted || effective != MaxDraftUpdatedAtMs {
		t.Fatalf("ClearMatchingSessionDraftInput cap saturation = (%v, %v, %v, %v), want (true, MaxDraftUpdatedAtMs, true, nil)", deleted, effective, applied, err)
	}
	rec, found, err = store.GetSessionDraftInput(ctx, "sess-cap-match")
	if err != nil || !found || rec.Text != "" || rec.UpdatedAt != MaxDraftUpdatedAtMs {
		t.Fatalf("GetSessionDraftInput after cap matching clear = (%+v, %v, %v), want tombstone at MaxDraftUpdatedAtMs", rec, found, err)
	}
	if applied, err := store.UpsertSessionDraftInputApplied(ctx, SessionDraftInputRecord{
		SessionID:       "sess-cap-match",
		Text:            "equal-ms resurrection",
		AttachmentsJSON: `[]`,
		UpdatedAt:       MaxDraftUpdatedAtMs,
	}); err != nil || applied {
		t.Fatalf("UpsertSessionDraftInputApplied equal-ms after cap matching clear = (%v, %v), want (false, nil)", applied, err)
	}

	// Forced DeletePromptDraftIfNotNewer on an existing prompt draft at the cap saturates at the cap.
	if err := store.UpsertPromptDraft(ctx, PromptDraftRecord{
		ID:          "draft-cap",
		PayloadJSON: `{"id":"draft-cap","text":"cap draft"}`,
		CreatedAt:   1000,
		UpdatedAt:   MaxDraftUpdatedAtMs,
	}); err != nil {
		t.Fatalf("UpsertPromptDraft draft-cap: %v", err)
	}
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-cap", 1000, true)
	if err != nil || !applied || !deleted || effective != MaxDraftUpdatedAtMs {
		t.Fatalf("DeletePromptDraftIfNotNewer cap saturation = (%v, %v, %v, %v), want (true, MaxDraftUpdatedAtMs, true, nil)", deleted, effective, applied, err)
	}
	if rows, lerr := store.ListPromptDrafts(ctx, 10); lerr != nil || len(rows) != 0 {
		t.Fatalf("ListPromptDrafts after cap delete = (%+v, %v), want empty", rows, lerr)
	}
	// Forced delete of a missing prompt draft clamps an over-cap caller timestamp to the cap.
	deleted, effective, applied, err = store.DeletePromptDraftIfNotNewer(ctx, "draft-cap-missing", MaxDraftUpdatedAtMs+5000, true)
	if err != nil || !applied || deleted || effective != MaxDraftUpdatedAtMs {
		t.Fatalf("DeletePromptDraftIfNotNewer missing over-cap = (%v, %v, %v, %v), want (false, MaxDraftUpdatedAtMs, true, nil)", deleted, effective, applied, err)
	}
}
