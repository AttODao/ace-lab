package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

func seedFlowWorkerSession(t *testing.T, store *db.Store, sessionID string, turnCount int, nowUnix int64) {
	t.Helper()
	if err := insertFlowWorkerSession(store, sessionID, turnCount, nowUnix); err != nil {
		t.Fatalf("seed session %s: %v", sessionID, err)
	}
}

func insertFlowWorkerSession(store *db.Store, sessionID string, turnCount int, nowUnix int64) error {
	_, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(
			id, title, source, task_kind, mode, unattended_mode, worktree_path,
			role_id, engine_id, model_id, behavior_profile_id,
			attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
		) VALUES (?, ?, 'flow', 'general', 'act', 0, '', 'implementer', 'fake', 'fake-m', 'default', 'running', ?, 0, 0, ?);`,
		sessionID, sessionID, turnCount, nowUnix,
	)
	return err
}

func bindFlowNodeWorkerSession(t *testing.T, store *db.Store, runID, nodeID, sessionID string, nowUnix int64) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(),
		`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE run_id = ? AND id = ?;`,
		sessionID, nowUnix, runID, nodeID,
	); err != nil {
		t.Fatalf("bind worker_session_id (%s, %s) -> %s: %v", runID, nodeID, sessionID, err)
	}
}

func countTableRows(t *testing.T, store *db.Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := store.Reader().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

func TestFlowEnginePeerMailboxTriModalAuthScrubbingAndAuditEvents(t *testing.T) {
	clk := config.NewFakeClock(time.Unix(1700000000, 0))
	_, store, bus, _, _ := setupFlowEnv(t, clk)
	ctx := context.Background()

	eng, err := NewFlowEngine(store, WithClock(clk), WithEventBus(bus))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-peer-1",
		Title: "Peer Mailbox Test",
		Nodes: []NodeSpec{
			{ID: "w1", Kind: NodeKindAgent, Title: "W1", PromptSpec: "work 1"},
			{ID: "w2", Kind: NodeKindAgent, Title: "W2", PromptSpec: "work 2"},
			{ID: "w3", Kind: NodeKindAgent, Title: "W3", PromptSpec: "work 3"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	s1 := flowExecSessionID(rv.ID, "w1")
	s2 := flowExecSessionID(rv.ID, "w2")
	sOther := "sess-unrelated"
	seedFlowWorkerSession(t, store, s1, 2, clk.Now().Unix())
	seedFlowWorkerSession(t, store, s2, 1, clk.Now().Unix())
	seedFlowWorkerSession(t, store, sOther, 1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w1", s1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w2", s2, clk.Now().Unix())
	// w3 intentionally has NULL worker_session_id.

	sub := bus.Subscribe(32)
	defer sub.Close()

	// --- Negative / S9 tests: every rejection must leave 0 rows in flow_mailbox_messages and 0 events ---
	unauthSends := []struct {
		name     string
		callerID string
		fromID   string
		toID     string
	}{
		{"empty_caller", "", "w1", "w2"},
		{"wrong_peer_session", s2, "w1", "w2"},
		{"unrelated_session", sOther, "w1", "w2"},
		{"unbound_from_node", s1, "w3", "w2"},
	}
	for _, tc := range unauthSends {
		if _, serr := eng.SendPeerMessage(ctx, tc.callerID, rv.ID, tc.fromID, tc.toID, "", "hi", 3); !errors.Is(serr, ErrPeerMailboxUnauthorized) {
			t.Fatalf("SendPeerMessage(%s) err = %v, want ErrPeerMailboxUnauthorized", tc.name, serr)
		}
	}
	if _, rerr := eng.ReadPeerMailbox(ctx, s1, rv.ID, "w2", "", 10); !errors.Is(rerr, ErrPeerMailboxUnauthorized) {
		t.Fatalf("ReadPeerMailbox cross-node err = %v, want ErrPeerMailboxUnauthorized", rerr)
	}
	if _, rerr := eng.ReadPeerMailbox(ctx, s1, rv.ID, "w3", "", 10); !errors.Is(rerr, ErrPeerMailboxUnauthorized) {
		t.Fatalf("ReadPeerMailbox unbound node err = %v, want ErrPeerMailboxUnauthorized", rerr)
	}
	if _, serr := eng.SendPeerMessage(ctx, s1, "run-missing", "w1", "w2", "", "hi", 3); !errors.Is(serr, ErrFlowRunNotFound) {
		t.Fatalf("SendPeerMessage unknown run err = %v, want ErrFlowRunNotFound", serr)
	}
	if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w-missing", "", "hi", 3); !errors.Is(serr, ErrFlowNodeNotFound) {
		t.Fatalf("SendPeerMessage unknown to_node err = %v, want ErrFlowNodeNotFound", serr)
	}

	invalidBodies := []struct {
		name    string
		fromID  string
		toID    string
		verdict string
		body    string
	}{
		{"self_send", "w1", "w1", "", "self"},
		{"blank_body", "w1", "w2", "", "   \n\t"},
		{"oversize_body", "w1", "w2", "", strings.Repeat("b", db.MaxPeerMailboxBodyBytes+1)},
		{"invalid_utf8", "w1", "w2", "", string([]byte{0xff, 0xfe, 'x'})},
		{"invisible_zwsp", "w1", "w2", "", "safe\u200btext"},
		{"invisible_bidi", "w1", "w2", "", "safe\u202etext"},
		{"bad_verdict", "w1", "w2", "LGTM", "looks ok"},
	}
	for _, tc := range invalidBodies {
		if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, tc.fromID, tc.toID, tc.verdict, tc.body, 3); !errors.Is(serr, ErrPeerMailboxInvalid) {
			t.Fatalf("SendPeerMessage(%s) err = %v, want ErrPeerMailboxInvalid", tc.name, serr)
		}
	}

	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_mailbox_messages;`); got != 0 {
		t.Fatalf("S9 violation: rejected sends left %d mailbox rows, want 0", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`); got != 0 {
		t.Fatalf("S9 violation: rejected sends left %d audit events, want 0", got)
	}

	// --- Positive: secret scrubbing, verdict normalization, inbox read, and audit event ---
	const rawSecret = "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	clk.Advance(5 * time.Second)
	m1, err := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "conditional_go", "please check token "+rawSecret+" in handler", 3)
	if err != nil {
		t.Fatalf("SendPeerMessage m1: %v", err)
	}
	if m1.RoundTrip != 1 || m1.Verdict != "CONDITIONAL_GO" {
		t.Fatalf("m1 = %+v, want round_trip=1 verdict=CONDITIONAL_GO", m1)
	}
	if strings.Contains(m1.Body, rawSecret) {
		t.Fatalf("secret leaked into persisted peer mailbox body: %q", m1.Body)
	}

	// Verify audit event persisted in events table and published on bus.
	var (
		evSessionID string
		evTurnSeq   int
		evLayer     int
		evSummary   string
		evPayload   string
	)
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT session_id, turn_seq, layer, summary_text, COALESCE(payload_json, '') FROM events WHERE kind = 'peer_mailbox_message';`,
	).Scan(&evSessionID, &evTurnSeq, &evLayer, &evSummary, &evPayload); err != nil {
		t.Fatalf("query peer_mailbox_message event: %v", err)
	}
	if evSessionID != s1 || evTurnSeq != 2 || evLayer != 2 {
		t.Fatalf("event header = (sid=%s, turn=%d, layer=%d), want (%s, 2, 2)", evSessionID, evTurnSeq, evLayer, s1)
	}
	if strings.Contains(evSummary, rawSecret) || strings.Contains(evPayload, rawSecret) {
		t.Fatalf("secret leaked into audit event summary/payload: %q / %q", evSummary, evPayload)
	}
	var payloadMap map[string]any
	if err := json.Unmarshal([]byte(evPayload), &payloadMap); err != nil {
		t.Fatalf("unmarshal audit payload: %v", err)
	}
	if payloadMap["id"] != m1.ID || payloadMap["from_node_id"] != "w1" || payloadMap["to_node_id"] != "w2" || payloadMap["verdict"] != "CONDITIONAL_GO" {
		t.Fatalf("unexpected audit payload: %+v", payloadMap)
	}
	select {
	case ev := <-sub.C():
		if ev.Kind != "peer_mailbox_message" || ev.SessionID != s1 || ev.Seq <= 0 {
			t.Fatalf("unexpected bus event: %+v", ev)
		}
	default:
		t.Fatal("expected peer_mailbox_message event on EventBus")
	}

	// w2 reads its inbox and sees m1.
	inboxW2, err := eng.ReadPeerMailbox(ctx, s2, rv.ID, "w2", "", 10)
	if err != nil {
		t.Fatalf("ReadPeerMailbox w2: %v", err)
	}
	if len(inboxW2) != 1 || inboxW2[0].ID != m1.ID || inboxW2[0].Body != m1.Body {
		t.Fatalf("w2 inbox = %+v, want [%s]", inboxW2, m1.ID)
	}

	// Complete remaining exchanges up to round_trip = 3, then assert 4th fails with 0 extra rows/events.
	for i, step := range []struct {
		sid, from, to, verdict string
		wantRT                 int
	}{
		{s2, "w2", "w1", "", 1},
		{s1, "w1", "w2", "", 2},
		{s2, "w2", "w1", "NO_GO", 2},
		{s1, "w1", "w2", "", 3},
		{s2, "w2", "w1", "GO", 3},
	} {
		clk.Advance(time.Second)
		got, serr := eng.SendPeerMessage(ctx, step.sid, rv.ID, step.from, step.to, step.verdict, fmt.Sprintf("step %d", i), 3)
		if serr != nil || got.RoundTrip != step.wantRT {
			t.Fatalf("step %d (%s->%s) = (%+v, %v), want rt=%d", i, step.from, step.to, got, serr, step.wantRT)
		}
	}
	if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "over cap", 3); !errors.Is(serr, ErrPeerRoundTripCapExceeded) {
		t.Fatalf("over-cap send err = %v, want ErrPeerRoundTripCapExceeded", serr)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_mailbox_messages;`); got != 6 {
		t.Fatalf("S9 violation: mailbox rows after cap rejection = %d, want 6", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`); got != 6 {
		t.Fatalf("S9 violation: audit events after cap rejection = %d, want 6", got)
	}
}

type peerRecordingManager struct {
	mu         sync.Mutex
	events     []string
	registered acp.SessionConfig
	onRunTurn  func(ctx context.Context, req acp.TurnRequest) (acp.TurnResult, error)
}

func (m *peerRecordingManager) RegisterSession(cfg acp.SessionConfig) error {
	m.mu.Lock()
	m.registered = cfg
	m.events = append(m.events, "register:"+cfg.SessionID)
	m.mu.Unlock()
	return nil
}

func (m *peerRecordingManager) RunTurn(ctx context.Context, req acp.TurnRequest) (acp.TurnResult, error) {
	m.mu.Lock()
	m.events = append(m.events, "run_turn:"+req.SessionID)
	fn := m.onRunTurn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return acp.TurnResult{SessionID: req.SessionID, AssistantText: "done"}, nil
}

func (m *peerRecordingManager) Steer(_ context.Context, _, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, nil
}

func (m *peerRecordingManager) StopSession(_ context.Context, sid string) error {
	m.mu.Lock()
	m.events = append(m.events, "stop:"+sid)
	m.mu.Unlock()
	return nil
}

func (m *peerRecordingManager) ActiveWarmWorkers() int { return 0 }

func TestBeforeTurnPersistsWorkerSessionIDBeforeMCPAndTurnStarts(t *testing.T) {
	clk := config.NewFakeClock(time.Unix(1700001000, 0))
	_, store, bus, _, _ := setupFlowEnv(t, clk)
	ctx := context.Background()

	var eng *FlowEngine
	mgr := &peerRecordingManager{}
	var midTurnSendErr error
	var midTurnInboxCount int

	runner := &ACPAgentNodeRunner{
		acp: mgr,
		Build: func(req AgentNodeRequest) acp.SessionConfig {
			// Simulate daemonFlowAgentRunner committing the sessions row before RunAgentNode / BeforeTurn.
			if serr := insertFlowWorkerSession(store, req.SessionID, 1, clk.Now().Unix()); serr != nil {
				t.Errorf("insert flow worker session %s: %v", req.SessionID, serr)
			}
			return acp.SessionConfig{
				SessionID:    req.SessionID,
				WorktreePath: req.WorktreePath,
			}
		},
	}

	var err error
	eng, err = NewFlowEngine(store, WithClock(clk), WithEventBus(bus), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-preturn",
		Title: "Pre-turn Worker Session Wiring",
		Nodes: []NodeSpec{
			{ID: "sender", Kind: NodeKindAgent, Title: "Sender", PromptSpec: "send peer msg"},
			{ID: "receiver", Kind: NodeKindAgent, Title: "Receiver", PromptSpec: "receive peer msg"},
		},
		Edges: []EdgeSpec{{From: "sender", To: "receiver"}},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	mgr.onRunTurn = func(tctx context.Context, treq acp.TurnRequest) (acp.TurnResult, error) {
		switch treq.SessionID {
		case flowExecSessionID(rv.ID, "sender"):
			// Mid-turn: worker_session_id MUST already be persisted in flow_nodes!
			nv, nerr := eng.checkNodeExists(tctx, rv.ID, "sender")
			if nerr != nil {
				return acp.TurnResult{}, nerr
			}
			if nv.WorkerSessionID == nil || *nv.WorkerSessionID != treq.SessionID {
				return acp.TurnResult{}, fmt.Errorf("mid-turn worker_session_id = %v, want %q", nv.WorkerSessionID, treq.SessionID)
			}
			_, midTurnSendErr = eng.SendPeerMessage(tctx, treq.SessionID, rv.ID, "sender", "receiver", "GO", "mid-turn hello", 3)
			if midTurnSendErr != nil {
				return acp.TurnResult{}, midTurnSendErr
			}
		case flowExecSessionID(rv.ID, "receiver"):
			msgs, rerr := eng.ReadPeerMailbox(tctx, treq.SessionID, rv.ID, "receiver", "", 10)
			if rerr != nil {
				return acp.TurnResult{}, rerr
			}
			midTurnInboxCount = len(msgs)
		}
		return acp.TurnResult{SessionID: treq.SessionID, AssistantText: "ok"}, nil
	}

	out, err := eng.ExecuteRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if out.Status != "completed" {
		t.Fatalf("ExecuteRun status = %q, want completed (nodes=%+v)", out.Status, out.Nodes)
	}
	if midTurnSendErr != nil {
		t.Fatalf("mid-turn SendPeerMessage failed: %v", midTurnSendErr)
	}
	if midTurnInboxCount != 1 {
		t.Fatalf("mid-turn receiver inbox count = %d, want 1", midTurnInboxCount)
	}

	mgr.mu.Lock()
	lastCfg := mgr.registered
	mgr.mu.Unlock()
	if lastCfg.FlowRunID != rv.ID || lastCfg.FlowNodeID != "receiver" {
		t.Fatalf("SessionConfig Flow identity = (%q, %q), want (%q, %q)", lastCfg.FlowRunID, lastCfg.FlowNodeID, rv.ID, "receiver")
	}

	// Negative / S9: BeforeTurn failure aborts BEFORE RegisterSession and RunTurn.
	failMgr := &peerRecordingManager{}
	failRunner := &ACPAgentNodeRunner{
		acp: failMgr,
		Build: func(req AgentNodeRequest) acp.SessionConfig {
			return acp.SessionConfig{SessionID: req.SessionID}
		},
	}
	boom := errors.New("before-turn boom")
	_, berr := failRunner.RunAgentNode(ctx, AgentNodeRequest{
		RunID:     "run-abort",
		NodeID:    "n-abort",
		SessionID: "flow:run-abort:n-abort",
		Prompt:    "noop",
		BeforeTurn: func(_ context.Context, _ string) error {
			return boom
		},
	})
	if !errors.Is(berr, boom) {
		t.Fatalf("RunAgentNode BeforeTurn error = %v, want %v", berr, boom)
	}
	failMgr.mu.Lock()
	gotEvents := slices.Clone(failMgr.events)
	failMgr.mu.Unlock()
	if len(gotEvents) != 0 {
		t.Fatalf("S9 violation: BeforeTurn failure still invoked manager calls: %v", gotEvents)
	}
}

func TestFlowEnginePeerMailboxTerminalStatusRejection(t *testing.T) {
	clk := config.NewFakeClock(time.Unix(1700001000, 0))
	_, store, bus, _, _ := setupFlowEnv(t, clk)
	ctx := context.Background()

	eng, err := NewFlowEngine(store, WithClock(clk), WithEventBus(bus))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-term-peer",
		Title: "Terminal Rejection Test",
		Nodes: []NodeSpec{
			{ID: "w1", Kind: NodeKindAgent, Title: "W1", PromptSpec: "p1"},
			{ID: "w2", Kind: NodeKindAgent, Title: "W2", PromptSpec: "p2"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	s1 := flowExecSessionID(rv.ID, "w1")
	s2 := flowExecSessionID(rv.ID, "w2")
	seedFlowWorkerSession(t, store, s1, 1, clk.Now().Unix())
	seedFlowWorkerSession(t, store, s2, 1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w1", s1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w2", s2, clk.Now().Unix())

	setRunStatus := func(st string) {
		t.Helper()
		if _, uerr := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = ? WHERE id = ?;`, st, rv.ID); uerr != nil {
			t.Fatalf("set run status %q: %v", st, uerr)
		}
	}
	setNodeStatus := func(nid, st string) {
		t.Helper()
		if _, uerr := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = ? WHERE run_id = ? AND id = ?;`, st, rv.ID, nid); uerr != nil {
			t.Fatalf("set node %s status %q: %v", nid, st, uerr)
		}
	}

	// 1. Terminal flow_runs statuses reject both SendPeerMessage and ReadPeerMailbox.
	for _, runSt := range []string{"completed", "done", "failed", "cancelled", "skipped"} {
		setRunStatus(runSt)
		setNodeStatus("w1", "running")
		setNodeStatus("w2", "running")
		if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "hi", 3); !errors.Is(serr, ErrInvalidNodeState) {
			t.Fatalf("SendPeerMessage(run=%s) err = %v, want ErrInvalidNodeState", runSt, serr)
		}
		if _, rerr := eng.ReadPeerMailbox(ctx, s2, rv.ID, "w2", "", 10); !errors.Is(rerr, ErrInvalidNodeState) {
			t.Fatalf("ReadPeerMailbox(run=%s) err = %v, want ErrInvalidNodeState", runSt, rerr)
		}
	}

	// 2. Active run + terminal caller node (fromNode / readerNode) rejects Send and Read.
	setRunStatus("running")
	for _, nodeSt := range []string{"done", "failed", "infra_error", "skipped", "canceled", "cancelled"} {
		setNodeStatus("w1", nodeSt)
		setNodeStatus("w2", "running")
		if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "from terminal", 3); !errors.Is(serr, ErrInvalidNodeState) {
			t.Fatalf("SendPeerMessage(from=%s) err = %v, want ErrInvalidNodeState", nodeSt, serr)
		}
		if _, rerr := eng.ReadPeerMailbox(ctx, s1, rv.ID, "w1", "", 10); !errors.Is(rerr, ErrInvalidNodeState) {
			t.Fatalf("ReadPeerMailbox(reader=%s) err = %v, want ErrInvalidNodeState", nodeSt, rerr)
		}
	}

	// 3. Active run + active caller + terminal recipient node rejects SendPeerMessage.
	setNodeStatus("w1", "running")
	for _, toSt := range []string{"done", "failed", "infra_error", "skipped", "canceled", "cancelled"} {
		setNodeStatus("w2", toSt)
		if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "to terminal", 3); !errors.Is(serr, ErrInvalidNodeState) {
			t.Fatalf("SendPeerMessage(to=%s) err = %v, want ErrInvalidNodeState", toSt, serr)
		}
	}

	// S9: zero rows persisted across all terminal rejections.
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_mailbox_messages;`); got != 0 {
		t.Fatalf("S9 violation: terminal rejections left %d mailbox rows, want 0", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`); got != 0 {
		t.Fatalf("S9 violation: terminal rejections left %d audit events, want 0", got)
	}
}

func TestFlowEnginePeerMailboxAtomicAuditRollbackAndMaxPeerRoundTrips(t *testing.T) {
	clk := config.NewFakeClock(time.Unix(1700002000, 0))
	_, store, bus, _, _ := setupFlowEnv(t, clk)
	ctx := context.Background()

	eng, err := NewFlowEngine(store, WithClock(clk), WithEventBus(bus))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// Bounds validation on CreateRun: < 0 and > 50 rejected with 0 flow_runs rows (S9).
	for _, badCap := range []int{-1, db.MaxPeerMailboxRoundTrips + 1} {
		if _, cerr := eng.CreateRun(ctx, RunSpec{
			ID:                fmt.Sprintf("run-bad-cap-%d", badCap),
			Title:             "Bad Cap",
			MaxPeerRoundTrips: badCap,
			Nodes:             []NodeSpec{{ID: "w1", Kind: NodeKindAgent, Title: "W1", PromptSpec: "p1"}},
		}); !errors.Is(cerr, ErrInvalidNodeSpec) {
			t.Fatalf("CreateRun(max_peer_round_trips=%d) err = %v, want ErrInvalidNodeSpec", badCap, cerr)
		}
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_runs;`); got != 0 {
		t.Fatalf("S9 violation: rejected CreateRun left %d flow_runs rows, want 0", got)
	}

	// Create run with max_peer_round_trips = 2 and verify persistence.
	rv, err := eng.CreateRun(ctx, RunSpec{
		ID:                "run-cap-2",
		Title:             "Cap 2 Flow",
		MaxPeerRoundTrips: 2,
		Nodes: []NodeSpec{
			{ID: "w1", Kind: NodeKindAgent, Title: "W1", PromptSpec: "p1"},
			{ID: "w2", Kind: NodeKindAgent, Title: "W2", PromptSpec: "p2"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun(cap=2): %v", err)
	}
	if rv.MaxPeerRoundTrips != 2 {
		t.Fatalf("rv.MaxPeerRoundTrips = %d, want 2", rv.MaxPeerRoundTrips)
	}

	s1 := flowExecSessionID(rv.ID, "w1")
	s2 := flowExecSessionID(rv.ID, "w2")
	seedFlowWorkerSession(t, store, s1, 1, clk.Now().Unix())
	seedFlowWorkerSession(t, store, s2, 1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w1", s1, clk.Now().Unix())
	bindFlowNodeWorkerSession(t, store, rv.ID, "w2", s2, clk.Now().Unix())

	sub := bus.Subscribe(16)
	defer sub.Close()

	// Atomic rollback: trigger aborting events insert rolls back flow_mailbox_messages AND suppresses EventBus publish.
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER trg_flow_peer_audit_fail BEFORE INSERT ON events
		WHEN NEW.kind = 'peer_mailbox_message'
		BEGIN
			SELECT RAISE(ABORT, 'audit insert failed');
		END;`); err != nil {
		t.Fatalf("create audit fail trigger: %v", err)
	}
	if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "GO", "must rollback", 0); serr == nil {
		t.Fatal("expected SendPeerMessage error when audit insert fails, got nil")
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_mailbox_messages;`); got != 0 {
		t.Fatalf("S9 violation: mailbox rows after audit failure = %d, want 0", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`); got != 0 {
		t.Fatalf("S9 violation: audit rows after failure = %d, want 0", got)
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("S9 violation: EventBus published event on rolled-back send: %+v", ev)
	default:
	}

	if _, err := store.Writer().ExecContext(ctx, `DROP TRIGGER trg_flow_peer_audit_fail;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	// Explicit out-of-range maxRoundTrips rejected with 0 rows.
	for _, badCap := range []int{-1, db.MaxPeerMailboxRoundTrips + 1} {
		if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "bad cap", badCap); !errors.Is(serr, ErrPeerMailboxInvalid) {
			t.Fatalf("SendPeerMessage(maxRT=%d) err = %v, want ErrPeerMailboxInvalid", badCap, serr)
		}
	}

	// Passing maxRoundTrips=0 inherits flow_runs.max_peer_round_trips=2: RT 1 & 2 succeed, RT 3 rejected (S9).
	for i, step := range []struct {
		sid, from, to string
		wantRT        int
	}{
		{s1, "w1", "w2", 1},
		{s2, "w2", "w1", 1},
		{s1, "w1", "w2", 2},
		{s2, "w2", "w1", 2},
	} {
		got, serr := eng.SendPeerMessage(ctx, step.sid, rv.ID, step.from, step.to, "", fmt.Sprintf("rt-%d", i), 0)
		if serr != nil || got.RoundTrip != step.wantRT {
			t.Fatalf("step %d (%s->%s) = (%+v, %v), want rt=%d", i, step.from, step.to, got, serr, step.wantRT)
		}
	}
	if _, serr := eng.SendPeerMessage(ctx, s1, rv.ID, "w1", "w2", "", "rt-3 rejected", 0); !errors.Is(serr, ErrPeerRoundTripCapExceeded) {
		t.Fatalf("RT 3 err = %v, want ErrPeerRoundTripCapExceeded", serr)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM flow_mailbox_messages;`); got != 4 {
		t.Fatalf("S9 violation: mailbox rows after cap=2 rejection = %d, want 4", got)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`); got != 4 {
		t.Fatalf("S9 violation: audit events after cap=2 rejection = %d, want 4", got)
	}
}
