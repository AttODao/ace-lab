package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
)

func seedFlowRunAndNodes(t *testing.T, store *Store, runID string, nodeIDs []string) {
	t.Helper()
	ctx := context.Background()
	now := store.clock.Now().Unix()
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_runs(id, title, status, created_at) VALUES (?, ?, 'running', ?);`,
		runID, "Run "+runID, now,
	); err != nil {
		t.Fatalf("seed flow_run %s: %v", runID, err)
	}
	for _, nid := range nodeIDs {
		if _, err := store.Writer().ExecContext(ctx,
			`INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES (?, ?, ?, 'running', ?);`,
			nid, runID, "Node "+nid, now,
		); err != nil {
			t.Fatalf("seed flow_node (%s, %s): %v", runID, nid, err)
		}
	}
}

func countPeerMailboxRows(t *testing.T, store *Store) int {
	t.Helper()
	var n int
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM flow_mailbox_messages;`).Scan(&n); err != nil {
		t.Fatalf("count flow_mailbox_messages: %v", err)
	}
	return n
}

func TestSchemaV16PeerMailboxMigrationAndIdempotency(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "core.db")
	blobStore, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700000000, 0))
	store, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	if CurrentSchemaVersion != 16 {
		t.Fatalf("CurrentSchemaVersion = %d, want 16", CurrentSchemaVersion)
	}
	var maxVer, migCount, v16Count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations;`).Scan(&maxVer, &migCount); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 16;`).Scan(&v16Count); err != nil {
		t.Fatalf("query v16 count: %v", err)
	}
	if maxVer != 16 || migCount != 16 || v16Count != 1 {
		t.Fatalf("schema_migrations = (max=%d, count=%d, v16=%d), want (16, 16, 1)", maxVer, migCount, v16Count)
	}

	for _, idx := range []string{"idx_flow_mailbox_run_to", "idx_flow_mailbox_pair"} {
		var name string
		if err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?;`, idx).Scan(&name); err != nil {
			t.Fatalf("expected index %s to exist: %v", idx, err)
		}
	}

	// Verify CHECK constraints directly on SQLite table.
	seedFlowRunAndNodes(t, store, "run-chk", []string{"a", "b"})
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_mailbox_messages(id, run_id, from_node_id, to_node_id, round_trip, verdict, body, created_at)
		 VALUES ('m-bad-rt', 'run-chk', 'a', 'b', 0, '', 'hi', 1700000000);`); err == nil {
		t.Fatal("expected CHECK(round_trip >= 1) failure, got nil")
	}
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_mailbox_messages(id, run_id, from_node_id, to_node_id, round_trip, verdict, body, created_at)
		 VALUES ('m-bad-v', 'run-chk', 'a', 'b', 1, 'MAYBE', 'hi', 1700000000);`); err == nil {
		t.Fatal("expected CHECK(verdict IN ...) failure, got nil")
	}
	if got := countPeerMailboxRows(t, store); got != 0 {
		t.Fatalf("S9 violation: CHECK rejections left %d rows, want 0", got)
	}

	// Replay migration v16 idempotently.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 16;`); err != nil {
		t.Fatalf("delete v16 marker: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	reopened, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("reopen idempotent v16: %v", err)
	}
	defer func() {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("reopened.Close: %v", cerr)
		}
	}()
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 16;`).Scan(&v16Count); err != nil {
		t.Fatalf("reopened v16 count: %v", err)
	}
	if v16Count != 1 {
		t.Fatalf("reopened v16 count = %d, want 1", v16Count)
	}

	// Verify flow_runs.max_peer_round_trips exists with default 0 on fresh/migrated DB.
	var defaultCap int
	if err := reopened.Reader().QueryRowContext(ctx, `SELECT max_peer_round_trips FROM flow_runs WHERE id = 'run-chk';`).Scan(&defaultCap); err != nil {
		t.Fatalf("query flow_runs.max_peer_round_trips: %v", err)
	}
	if defaultCap != 0 {
		t.Fatalf("default flow_runs.max_peer_round_trips = %d, want 0", defaultCap)
	}

	// Simulate upgrade from v15 (flow_runs without max_peer_round_trips column) -> v16.
	if _, err := reopened.Writer().ExecContext(ctx, `ALTER TABLE flow_runs DROP COLUMN max_peer_round_trips;`); err != nil {
		t.Fatalf("drop flow_runs.max_peer_round_trips: %v", err)
	}
	if _, err := reopened.Writer().ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = 16;`); err != nil {
		t.Fatalf("delete v16 marker for upgrade sim: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close before v15->v16 sim: %v", err)
	}
	upgraded, err := Open(ctx, dbPath, blobStore, WithClock(clk))
	if err != nil {
		t.Fatalf("Open v15->v16 upgrade: %v", err)
	}
	defer func() {
		if cerr := upgraded.Close(); cerr != nil {
			t.Errorf("upgraded.Close: %v", cerr)
		}
	}()
	if err := upgraded.Reader().QueryRowContext(ctx, `SELECT max_peer_round_trips FROM flow_runs WHERE id = 'run-chk';`).Scan(&defaultCap); err != nil {
		t.Fatalf("query upgraded flow_runs.max_peer_round_trips: %v", err)
	}
	if defaultCap != 0 {
		t.Fatalf("upgraded flow_runs.max_peer_round_trips = %d, want 0", defaultCap)
	}
}

func TestPeerMailboxTriModalRoundTripCapPaginationAndCascade(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()

	seedFlowRunAndNodes(t, store, "run-1", []string{"n1", "n2", "n3"})
	seedFlowRunAndNodes(t, store, "run-2", []string{"n1", "n2"})

	// Negative / Boundary / S9: invalid inputs must fail and leave 0 rows.
	invalidCases := []struct {
		name string
		msg  PeerMailboxMessage
	}{
		{"empty_run", PeerMailboxMessage{RunID: "", FromNodeID: "n1", ToNodeID: "n2", Body: "hi"}},
		{"empty_from", PeerMailboxMessage{RunID: "run-1", FromNodeID: "", ToNodeID: "n2", Body: "hi"}},
		{"empty_to", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "", Body: "hi"}},
		{"self_send", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n1", Body: "hi"}},
		{"empty_body", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n2", Body: "   "}},
		{"oversize_body", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n2", Body: strings.Repeat("x", MaxPeerMailboxBodyBytes+1)}},
		{"invalid_utf8", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n2", Body: string([]byte{0xff, 0xfe, 'a'})}},
		{"invalid_verdict", PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n2", Verdict: "SHIP_IT", Body: "hi"}},
	}
	for _, tc := range invalidCases {
		if _, err := store.InsertPeerMailboxMessage(ctx, tc.msg, 3); !errors.Is(err, ErrInvalidPeerMailboxMessage) {
			t.Fatalf("InsertPeerMailboxMessage(%s) err = %v, want ErrInvalidPeerMailboxMessage", tc.name, err)
		}
	}
	// FK violations must fail with 0 rows inserted.
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{RunID: "run-missing", FromNodeID: "n1", ToNodeID: "n2", Body: "hi"}, 3); err == nil {
		t.Fatal("expected FK failure for unknown run_id")
	}
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{RunID: "run-1", FromNodeID: "n1", ToNodeID: "n-missing", Body: "hi"}, 3); err == nil {
		t.Fatal("expected FK failure for unknown to_node_id")
	}
	if got := countPeerMailboxRows(t, store); got != 0 {
		t.Fatalf("S9 violation: invalid inserts left %d rows, want 0", got)
	}

	// Positive: exact boundary body size (16 KiB) succeeds, plus full 3 round-trips between {n1, n2}.
	exact16K := strings.Repeat("a", MaxPeerMailboxBodyBytes)
	exchanges := []struct {
		from, to, verdict, body string
		wantRT                  int
	}{
		{"n1", "n2", "", exact16K, 1},
		{"n2", "n1", "conditional_go", "please tighten edge check", 1},
		{"n1", "n2", "", "updated edge check", 2},
		{"n2", "n1", "NO_GO", "still missing test", 2},
		{"n1", "n2", "", "added test", 3},
		{"n2", "n1", "GO", "looks good", 3},
	}
	var idsToN2 []string
	for i, ex := range exchanges {
		clk.Advance(time.Second)
		got, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
			RunID:      "run-1",
			FromNodeID: ex.from,
			ToNodeID:   ex.to,
			Verdict:    ex.verdict,
			Body:       ex.body,
		}, 0) // 0 defaults to DefaultPeerMailboxMaxRoundTrips (3)
		if err != nil {
			t.Fatalf("exchange[%d] (%s->%s) failed: %v", i, ex.from, ex.to, err)
		}
		if got.RoundTrip != ex.wantRT {
			t.Fatalf("exchange[%d] round_trip = %d, want %d", i, got.RoundTrip, ex.wantRT)
		}
		if got.Verdict != strings.ToUpper(ex.verdict) {
			t.Fatalf("exchange[%d] verdict = %q, want %q", i, got.Verdict, strings.ToUpper(ex.verdict))
		}
		if ex.to == "n2" {
			idsToN2 = append(idsToN2, got.ID)
		}
	}

	// 4th send in EITHER direction between {n1, n2} is rejected with ErrPeerRoundTripCapExceeded and 0 rows added.
	beforeCapCount := countPeerMailboxRows(t, store)
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-1", FromNodeID: "n1", ToNodeID: "n2", Body: "over cap 1",
	}, 3); !errors.Is(err, ErrPeerRoundTripCapExceeded) {
		t.Fatalf("4th n1->n2 err = %v, want ErrPeerRoundTripCapExceeded", err)
	}
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-1", FromNodeID: "n2", ToNodeID: "n1", Body: "over cap 2",
	}, 3); !errors.Is(err, ErrPeerRoundTripCapExceeded) {
		t.Fatalf("4th n2->n1 err = %v, want ErrPeerRoundTripCapExceeded", err)
	}
	if got := countPeerMailboxRows(t, store); got != beforeCapCount {
		t.Fatalf("S9 violation: cap rejections changed row count from %d to %d", beforeCapCount, got)
	}

	// Independent pair {n1, n3} and separate run-2 {n1, n2} remain unaffected by run-1 {n1, n2} cap.
	m13, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-1", FromNodeID: "n1", ToNodeID: "n3", Body: "hello n3",
	}, 3)
	if err != nil || m13.RoundTrip != 1 {
		t.Fatalf("run-1 n1->n3 = (%+v, %v), want round_trip=1", m13, err)
	}
	mRun2, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-2", FromNodeID: "n1", ToNodeID: "n2", Body: "hello run-2",
	}, 3)
	if err != nil || mRun2.RoundTrip != 1 {
		t.Fatalf("run-2 n1->n2 = (%+v, %v), want round_trip=1", mRun2, err)
	}

	// Unilateral spam {n1 -> n3} is also capped at maxRoundTrips (2 more allowed, 4th rejected).
	for rt := 2; rt <= 3; rt++ {
		m, serr := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
			RunID: "run-1", FromNodeID: "n1", ToNodeID: "n3", Body: fmt.Sprintf("spam %d", rt),
		}, 3)
		if serr != nil || m.RoundTrip != rt {
			t.Fatalf("unilateral n1->n3 #%d = (%+v, %v), want rt=%d", rt, m, serr, rt)
		}
	}
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-1", FromNodeID: "n1", ToNodeID: "n3", Body: "spam 4",
	}, 3); !errors.Is(err, ErrPeerRoundTripCapExceeded) {
		t.Fatalf("unilateral 4th n1->n3 err = %v, want ErrPeerRoundTripCapExceeded", err)
	}

	// Pagination via sinceID and limit.
	page1, err := store.ListPeerMailboxMessages(ctx, "run-1", "n2", "", 2)
	if err != nil {
		t.Fatalf("ListPeerMailboxMessages page1: %v", err)
	}
	if len(page1) != 2 || page1[0].ID != idsToN2[0] || page1[1].ID != idsToN2[1] {
		t.Fatalf("page1 = %+v, want IDs %v", page1, idsToN2[:2])
	}
	page2, err := store.ListPeerMailboxMessages(ctx, "run-1", "n2", page1[1].ID, 10)
	if err != nil {
		t.Fatalf("ListPeerMailboxMessages page2: %v", err)
	}
	if len(page2) != 1 || page2[0].ID != idsToN2[2] {
		t.Fatalf("page2 = %+v, want ID %s", page2, idsToN2[2])
	}
	// Empty inbox returns non-nil empty slice.
	emptyPage, err := store.ListPeerMailboxMessages(ctx, "run-1", "n2", idsToN2[2], 10)
	if err != nil || emptyPage == nil || len(emptyPage) != 0 {
		t.Fatalf("emptyPage = (%#v, %v), want non-nil empty slice", emptyPage, err)
	}

	// CASCADE delete on flow_nodes(run-1, n3) removes only n3 messages.
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM flow_nodes WHERE run_id = 'run-1' AND id = 'n3';`); err != nil {
		t.Fatalf("delete flow_node n3: %v", err)
	}
	n3Inbox, err := store.ListPeerMailboxMessages(ctx, "run-1", "n3", "", 10)
	if err != nil || len(n3Inbox) != 0 {
		t.Fatalf("post-node-delete n3 inbox = (%+v, %v), want 0", n3Inbox, err)
	}
	// run-1 n2 messages still intact (3) + run-1 n1 messages (3) + run-2 (1) = 7.
	if got := countPeerMailboxRows(t, store); got != 7 {
		t.Fatalf("rows after deleting n3 = %d, want 7", got)
	}

	// CASCADE delete on flow_runs(run-1) removes all run-1 messages, leaving run-2 intact (1).
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM flow_runs WHERE id = 'run-1';`); err != nil {
		t.Fatalf("delete flow_run run-1: %v", err)
	}
	if got := countPeerMailboxRows(t, store); got != 1 {
		t.Fatalf("rows after deleting run-1 = %d, want 1 (run-2 only)", got)
	}
	run2Inbox, err := store.ListPeerMailboxMessages(ctx, "run-2", "n2", "", 10)
	if err != nil || len(run2Inbox) != 1 || run2Inbox[0].ID != mRun2.ID {
		t.Fatalf("run-2 inbox after deleting run-1 = (%+v, %v), want %s", run2Inbox, err, mRun2.ID)
	}
}

func TestPeerMailboxConcurrentCapEnforcement(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()
	seedFlowRunAndNodes(t, store, "run-conc", []string{"w1", "w2"})

	const (
		maxRT   = 3
		workers = 16
	)
	var (
		wg       sync.WaitGroup
		startCh  = make(chan struct{})
		okAtoB   atomic.Int32
		okBtoA   atomic.Int32
		capErrs  atomic.Int32
		otherErr atomic.Int32
	)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			from, to := "w1", "w2"
			if idx%2 == 1 {
				from, to = "w2", "w1"
			}
			_, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
				RunID:      "run-conc",
				FromNodeID: from,
				ToNodeID:   to,
				Body:       fmt.Sprintf("concurrent msg %d", idx),
			}, maxRT)
			switch {
			case err == nil:
				if from == "w1" {
					okAtoB.Add(1)
				} else {
					okBtoA.Add(1)
				}
			case errors.Is(err, ErrPeerRoundTripCapExceeded):
				capErrs.Add(1)
			default:
				otherErr.Add(1)
				t.Errorf("unexpected concurrent insert error: %v", err)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if otherErr.Load() != 0 {
		t.Fatalf("unexpected non-cap errors: %d", otherErr.Load())
	}
	if okAtoB.Load() != maxRT || okBtoA.Load() != maxRT {
		t.Fatalf("concurrent successes: w1->w2=%d, w2->w1=%d, want %d each", okAtoB.Load(), okBtoA.Load(), maxRT)
	}
	if capErrs.Load() != workers-2*maxRT {
		t.Fatalf("cap errors = %d, want %d", capErrs.Load(), workers-2*maxRT)
	}
	if total := countPeerMailboxRows(t, store); total != 2*maxRT {
		t.Fatalf("persisted rows = %d, want %d", total, 2*maxRT)
	}
}

func TestPeerMailboxConcurrentMonotonicULIDCursorPolling(t *testing.T) {
	store, _, _ := openTestStore(t)
	ctx := context.Background()
	senders := []string{"s1", "s2", "s3", "s4"}
	seedFlowRunAndNodes(t, store, "run-cursor", append([]string{"hub"}, senders...))

	// Frozen FakeClock forces all 40 concurrent inserts into the exact same millisecond,
	// exercising monotonic ULID ordering strictly inside BEGIN IMMEDIATE.
	const msgsPerSender = 10
	const totalMsgs = 4 * msgsPerSender

	var (
		sendWG      sync.WaitGroup
		startCh     = make(chan struct{})
		sendersDone atomic.Bool
		committedMu sync.Mutex
		committed   = make(map[string]bool, totalMsgs)
	)
	for _, sender := range senders {
		sendWG.Add(1)
		go func(from string) {
			defer sendWG.Done()
			<-startCh
			for i := range msgsPerSender {
				msg, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
					RunID:      "run-cursor",
					FromNodeID: from,
					ToNodeID:   "hub",
					Body:       fmt.Sprintf("%s-%d", from, i),
				}, MaxPeerMailboxRoundTrips)
				if err != nil {
					t.Errorf("InsertPeerMailboxMessage(%s, %d): %v", from, i, err)
					return
				}
				committedMu.Lock()
				committed[msg.ID] = true
				committedMu.Unlock()
			}
		}(sender)
	}

	var (
		pollWG   sync.WaitGroup
		polled   []string
		pollErr  error
		polledMu sync.Mutex
	)
	pollWG.Add(1)
	go func() {
		defer pollWG.Done()
		<-startCh
		sinceID := ""
		for {
			doneBefore := sendersDone.Load()
			page, err := store.ListPeerMailboxMessages(ctx, "run-cursor", "hub", sinceID, 3)
			if err != nil {
				polledMu.Lock()
				pollErr = err
				polledMu.Unlock()
				return
			}
			for _, m := range page {
				if sinceID != "" && m.ID <= sinceID {
					polledMu.Lock()
					pollErr = fmt.Errorf("non-monotonic id %q after since_id %q", m.ID, sinceID)
					polledMu.Unlock()
					return
				}
				polled = append(polled, m.ID)
				sinceID = m.ID
			}
			if len(page) == 0 {
				if doneBefore {
					return
				}
				runtime.Gosched()
			}
		}
	}()

	close(startCh)
	sendWG.Wait()
	sendersDone.Store(true)
	pollWG.Wait()

	if pollErr != nil {
		t.Fatalf("cursor polling error: %v", pollErr)
	}
	if len(committed) != totalMsgs {
		t.Fatalf("committed count = %d, want %d", len(committed), totalMsgs)
	}
	if len(polled) != totalMsgs {
		t.Fatalf("polled count = %d, want %d (cursor skipped %d committed message(s))", len(polled), totalMsgs, totalMsgs-len(polled))
	}
	seen := make(map[string]bool, totalMsgs)
	for i, id := range polled {
		if i > 0 && polled[i-1] >= id {
			t.Fatalf("polled IDs not strictly increasing at index %d: %q >= %q", i, polled[i-1], id)
		}
		if seen[id] {
			t.Fatalf("duplicate polled ID %q", id)
		}
		if !committed[id] {
			t.Fatalf("polled unknown ID %q", id)
		}
		seen[id] = true
	}
}

func TestPeerMailboxAtomicAuditEventAndRollback(t *testing.T) {
	store, _, clk := openTestStore(t)
	ctx := context.Background()
	seedFlowRunAndNodes(t, store, "run-audit", []string{"n1", "n2"})
	now := clk.Now().Unix()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(
			id, title, source, task_kind, mode, unattended_mode, worktree_path,
			role_id, engine_id, model_id, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES ('sess-audit-1', 'Audit Session', 'flow', 'general', 'act', 0, '', 'implementer', 'fake', 'fake-m', 'default', 'running', 4, 0, 0, ?);`,
		now,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Bounds checks: negative or > 50 maxRoundTrips rejected with 0 rows.
	for _, badCap := range []int{-1, MaxPeerMailboxRoundTrips + 1} {
		if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
			RunID: "run-audit", FromNodeID: "n1", ToNodeID: "n2", Body: "bad cap",
		}, badCap); !errors.Is(err, ErrInvalidPeerMailboxMessage) {
			t.Fatalf("InsertPeerMailboxMessage(cap=%d) err = %v, want ErrInvalidPeerMailboxMessage", badCap, err)
		}
	}

	// Negative 1: invalid audit FK session_id rolls back flow_mailbox_messages atomically (S9).
	badAudit := &PeerMailboxAuditEvent{
		SessionID: "sess-does-not-exist",
		Build: func(msg PeerMailboxMessage, turnSeq int) (EventRecord, error) {
			return EventRecord{
				SessionID:   "sess-does-not-exist",
				TurnSeq:     turnSeq,
				Layer:       2,
				Kind:        "peer_mailbox_message",
				SummaryText: "should rollback " + msg.ID,
				CreatedAt:   msg.CreatedAt,
			}, nil
		},
	}
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-audit", FromNodeID: "n1", ToNodeID: "n2", Body: "rollback on missing session",
	}, 3, badAudit); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("missing audit session err = %v, want ErrSessionNotFound", err)
	}
	if badAudit.EventSeq != 0 {
		t.Fatalf("rolled-back audit EventSeq = %d, want 0", badAudit.EventSeq)
	}
	if got := countPeerMailboxRows(t, store); got != 0 {
		t.Fatalf("S9 violation: mailbox rows after audit FK rollback = %d, want 0", got)
	}

	// Negative 2: SQLite trigger failure on events rolls back flow_mailbox_messages atomically (S9).
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER trg_abort_peer_audit BEFORE INSERT ON events
		WHEN NEW.kind = 'peer_mailbox_message'
		BEGIN
			SELECT RAISE(ABORT, 'injected audit failure');
		END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	trigAudit := &PeerMailboxAuditEvent{
		SessionID: "sess-audit-1",
		Build: func(msg PeerMailboxMessage, turnSeq int) (EventRecord, error) {
			return EventRecord{
				SessionID:   "sess-audit-1",
				TurnSeq:     turnSeq,
				Layer:       2,
				Kind:        "peer_mailbox_message",
				SummaryText: "trigger abort " + msg.ID,
				CreatedAt:   msg.CreatedAt,
			}, nil
		},
	}
	if _, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-audit", FromNodeID: "n1", ToNodeID: "n2", Body: "rollback on trigger",
	}, 3, trigAudit); err == nil {
		t.Fatal("expected trigger abort error, got nil")
	}
	if got := countPeerMailboxRows(t, store); got != 0 {
		t.Fatalf("S9 violation: mailbox rows after trigger rollback = %d, want 0", got)
	}
	var evCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`).Scan(&evCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if evCount != 0 {
		t.Fatalf("S9 violation: event rows after trigger rollback = %d, want 0", evCount)
	}

	// Drop trigger -> Positive: atomic commit writes both mailbox row and audit event with turn_seq=4.
	if _, err := store.Writer().ExecContext(ctx, `DROP TRIGGER trg_abort_peer_audit;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	okAudit := &PeerMailboxAuditEvent{
		SessionID: "sess-audit-1",
		Build: func(msg PeerMailboxMessage, turnSeq int) (EventRecord, error) {
			return EventRecord{
				SessionID:   "sess-audit-1",
				TurnSeq:     turnSeq,
				Layer:       2,
				Kind:        "peer_mailbox_message",
				SummaryText: "ok " + msg.ID,
				CreatedAt:   msg.CreatedAt,
			}, nil
		},
	}
	gotMsg, err := store.InsertPeerMailboxMessage(ctx, PeerMailboxMessage{
		RunID: "run-audit", FromNodeID: "n1", ToNodeID: "n2", Verdict: "GO", Body: "atomic commit",
	}, 3, okAudit)
	if err != nil {
		t.Fatalf("atomic insert failed: %v", err)
	}
	if okAudit.EventSeq <= 0 || okAudit.Event.TurnSeq != 4 || !strings.Contains(okAudit.Event.SummaryText, gotMsg.ID) {
		t.Fatalf("unexpected committed audit metadata: seq=%d ev=%+v msg=%+v", okAudit.EventSeq, okAudit.Event, gotMsg)
	}
	if got := countPeerMailboxRows(t, store); got != 1 {
		t.Fatalf("mailbox rows after commit = %d, want 1", got)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`).Scan(&evCount); err != nil {
		t.Fatalf("count events post-commit: %v", err)
	}
	if evCount != 1 {
		t.Fatalf("event rows after commit = %d, want 1", evCount)
	}
}
