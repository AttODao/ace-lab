package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type peerSendCall struct {
	callerSessionID string
	runID           string
	fromNodeID      string
	toNodeID        string
	verdict         string
	body            string
	maxRoundTrips   int
}

type peerReadCall struct {
	callerSessionID string
	runID           string
	nodeID          string
	sinceID         string
	limit           int
}

type stubPeerMailboxProvider struct {
	sendCalls atomic.Int64
	readCalls atomic.Int64

	mu       sync.Mutex
	lastSend peerSendCall
	lastRead peerReadCall
	sendResp db.PeerMailboxMessage
	sendErr  error
	readResp []db.PeerMailboxMessage
	readErr  error
}

func (p *stubPeerMailboxProvider) SendPeerMessage(_ context.Context, callerSessionID, runID, fromNodeID, toNodeID, verdict, body string, maxRoundTrips int) (db.PeerMailboxMessage, error) {
	p.sendCalls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastSend = peerSendCall{
		callerSessionID: callerSessionID,
		runID:           runID,
		fromNodeID:      fromNodeID,
		toNodeID:        toNodeID,
		verdict:         verdict,
		body:            body,
		maxRoundTrips:   maxRoundTrips,
	}
	if p.sendErr != nil {
		return db.PeerMailboxMessage{}, p.sendErr
	}
	if p.sendResp.ID != "" {
		return p.sendResp, nil
	}
	return db.PeerMailboxMessage{
		ID:         "01JPEERMSG0000000000000001",
		RunID:      runID,
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
		RoundTrip:  1,
		Verdict:    verdict,
		Body:       body,
		CreatedAt:  1700000001,
	}, nil
}

func (p *stubPeerMailboxProvider) ReadPeerMailbox(_ context.Context, callerSessionID, runID, nodeID, sinceID string, limit int) ([]db.PeerMailboxMessage, error) {
	p.readCalls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastRead = peerReadCall{
		callerSessionID: callerSessionID,
		runID:           runID,
		nodeID:          nodeID,
		sinceID:         sinceID,
		limit:           limit,
	}
	if p.readErr != nil {
		return nil, p.readErr
	}
	return slices.Clone(p.readResp), nil
}

func toolNameSet(defs []mcp.ToolDefinition) map[string]bool {
	out := make(map[string]bool, len(defs))
	for _, d := range defs {
		out[d.Name] = true
	}
	return out
}

func TestPeerMailboxRegistrationConditionalOnProvider(t *testing.T) {
	broker := policy.NewBroker(&config.DaemonConfig{})
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	// Without provider, ace_peer_send and ace_peer_inbox must NOT be registered.
	srv := mcp.NewServer(nil, nil, broker)
	flowVis := mcp.ToolVisibilityContext{Profile: stdProf, IsFlowWorker: true}
	namesBefore := toolNameSet(srv.ListToolsForContext(flowVis))
	if namesBefore["ace_peer_send"] || namesBefore["ace_peer_inbox"] {
		t.Fatalf("peer mailbox tools leaked when provider is nil: %v", namesBefore)
	}

	// Nil provider rejected.
	if err := srv.SetPeerMailboxProvider(nil); err == nil {
		t.Fatal("SetPeerMailboxProvider(nil) succeeded, want error")
	}

	// Attaching provider registers both tools idempotently.
	stub := &stubPeerMailboxProvider{}
	if err := srv.SetPeerMailboxProvider(stub); err != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", err)
	}
	if err := srv.SetPeerMailboxProvider(stub); err != nil {
		t.Fatalf("second SetPeerMailboxProvider should be idempotent: %v", err)
	}
	namesAfter := toolNameSet(srv.ListToolsForContext(flowVis))
	if !namesAfter["ace_peer_send"] || !namesAfter["ace_peer_inbox"] {
		t.Fatalf("expected ace_peer_send and ace_peer_inbox for flow worker, got %v", namesAfter)
	}
}

func TestPeerMailboxVisibilityGuardsListAndCallZeroSideEffects(t *testing.T) {
	broker := policy.NewBroker(&config.DaemonConfig{})
	stub := &stubPeerMailboxProvider{}
	srv := mcp.NewServer(nil, nil, broker, mcp.WithPeerMailboxProvider(stub))
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	roProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}

	// Bare ListTools(profile) must hide flow-worker-only tools.
	bareNames := toolNameSet(srv.ListTools(stdProf))
	if bareNames["ace_peer_send"] || bareNames["ace_peer_inbox"] {
		t.Fatalf("ListTools(stdProf) exposed flow-worker-only tools: %v", bareNames)
	}

	cases := []struct {
		name           string
		sid            string
		state          func() *mcp.SessionState
		wantSendListed bool
		wantInbxListed bool
	}{
		{
			name: "standard_interactive",
			sid:  "sess-std",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:      policy.SessionContext{SessionID: "sess-std", Mode: "act"},
					Profile:     stdProf,
					Interactive: true,
					FlowRunID:   "run-1",
					FlowNodeID:  "n1",
				}
			},
			wantSendListed: false,
			wantInbxListed: false,
		},
		{
			name: "swarm_worker_even_with_flow_flag",
			sid:  "sess-swarm",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:             policy.SessionContext{SessionID: "sess-swarm", Mode: "act"},
					Profile:            stdProf,
					IsFlowWorker:       true,
					IsSwarmWorker:      true,
					SwarmIsolationMode: "shared_board",
					FlowRunID:          "run-1",
					FlowNodeID:         "n1",
				}
			},
			wantSendListed: false,
			wantInbxListed: false,
		},
		{
			name: "side_session_even_with_flow_flag",
			sid:  "sess-side",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:          policy.SessionContext{SessionID: "sess-side", Mode: "ask_plan"},
					Profile:         roProf,
					IsFlowWorker:    true,
					IsSideSession:   true,
					ParentSessionID: "sess-std",
					FlowRunID:       "run-1",
					FlowNodeID:      "n1",
				}
			},
			wantSendListed: false,
			wantInbxListed: false,
		},
		{
			name: "ephemeral_flow_worker",
			sid:  "sess-eph",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:                policy.SessionContext{SessionID: "sess-eph", Mode: "act"},
					Profile:               stdProf,
					IsFlowWorker:          true,
					EphemeralNoSessionRow: true,
					FlowRunID:             "run-1",
					FlowNodeID:            "n1",
				}
			},
			wantSendListed: false,
			wantInbxListed: false,
		},
		{
			name: "readonly_flow_worker",
			sid:  "sess-ro-flow",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:       policy.SessionContext{SessionID: "sess-ro-flow", Mode: "act"},
					Profile:      roProf,
					IsFlowWorker: true,
					FlowRunID:    "run-1",
					FlowNodeID:   "n1",
				}
			},
			wantSendListed: false,
			wantInbxListed: true,
		},
		{
			name: "valid_flow_worker",
			sid:  "sess-flow-ok",
			state: func() *mcp.SessionState {
				return &mcp.SessionState{
					Policy:       policy.SessionContext{SessionID: "sess-flow-ok", Mode: "act"},
					Profile:      stdProf,
					IsFlowWorker: true,
					FlowRunID:    "run-1",
					FlowNodeID:   "n1",
				}
			},
			wantSendListed: true,
			wantInbxListed: true,
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := "tok-" + tc.sid
			if err := srv.RegisterSession(tc.sid, tok, tc.state()); err != nil {
				t.Fatalf("RegisterSession(%s): %v", tc.sid, err)
			}
			listed := toolNameSet(srv.ListToolsForSession(tc.sid))
			if listed["ace_peer_send"] != tc.wantSendListed {
				t.Fatalf("tools/list ace_peer_send = %v, want %v", listed["ace_peer_send"], tc.wantSendListed)
			}
			if listed["ace_peer_inbox"] != tc.wantInbxListed {
				t.Fatalf("tools/list ace_peer_inbox = %v, want %v", listed["ace_peer_inbox"], tc.wantInbxListed)
			}

			beforeSend := stub.sendCalls.Load()
			sendRes, err := srv.CallToolInProcess(ctx, tc.sid, tok, "ace_peer_send",
				json.RawMessage(`{"to_node_id":"n2","body":"hello"}`))
			if err != nil {
				t.Fatalf("CallToolInProcess ace_peer_send transport err: %v", err)
			}
			if tc.wantSendListed {
				if sendRes.IsError || stub.sendCalls.Load() != beforeSend+1 {
					t.Fatalf("expected ace_peer_send success: res=%+v calls=%d", sendRes, stub.sendCalls.Load()-beforeSend)
				}
			} else {
				if !sendRes.IsError || stub.sendCalls.Load() != beforeSend {
					t.Fatalf("S9 violation on ace_peer_send: isErr=%v deltaCalls=%d res=%+v",
						sendRes.IsError, stub.sendCalls.Load()-beforeSend, sendRes)
				}
			}

			beforeRead := stub.readCalls.Load()
			inbxRes, err := srv.CallToolInProcess(ctx, tc.sid, tok, "ace_peer_inbox", json.RawMessage(`{}`))
			if err != nil {
				t.Fatalf("CallToolInProcess ace_peer_inbox transport err: %v", err)
			}
			if tc.wantInbxListed {
				if inbxRes.IsError || stub.readCalls.Load() != beforeRead+1 {
					t.Fatalf("expected ace_peer_inbox success: res=%+v calls=%d", inbxRes, stub.readCalls.Load()-beforeRead)
				}
			} else {
				if !inbxRes.IsError || stub.readCalls.Load() != beforeRead {
					t.Fatalf("S9 violation on ace_peer_inbox: isErr=%v deltaCalls=%d res=%+v",
						inbxRes.IsError, stub.readCalls.Load()-beforeRead, inbxRes)
				}
			}
		})
	}
}

func TestPeerMailboxAuthenticatedIdentityAntiSpoofingAndValidation(t *testing.T) {
	broker := policy.NewBroker(&config.DaemonConfig{})
	stub := &stubPeerMailboxProvider{
		readResp: []db.PeerMailboxMessage{
			{ID: "01JMSG1", RunID: "run-auth", FromNodeID: "peer-b", ToNodeID: "peer-a", RoundTrip: 1, Verdict: "GO", Body: "approved", CreatedAt: 1700000010},
		},
	}
	srv := mcp.NewServer(nil, nil, broker, mcp.WithPeerMailboxProvider(stub))
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	ctx := context.Background()

	// 1. Missing authenticated identity fields fail closed with 0 provider calls (S9).
	missingIdentities := []struct {
		sid   string
		state func() *mcp.SessionState
	}{
		{"missing-run", func() *mcp.SessionState {
			return &mcp.SessionState{Policy: policy.SessionContext{SessionID: "missing-run", Mode: "act"}, Profile: stdProf, IsFlowWorker: true, FlowNodeID: "peer-a"}
		}},
		{"missing-node", func() *mcp.SessionState {
			return &mcp.SessionState{Policy: policy.SessionContext{SessionID: "missing-node", Mode: "act"}, Profile: stdProf, IsFlowWorker: true, FlowRunID: "run-auth"}
		}},
		{"missing-sid", func() *mcp.SessionState {
			return &mcp.SessionState{Policy: policy.SessionContext{SessionID: "", Mode: "act"}, Profile: stdProf, IsFlowWorker: true, FlowRunID: "run-auth", FlowNodeID: "peer-a"}
		}},
	}
	for _, tc := range missingIdentities {
		tok := "tok-" + tc.sid
		if err := srv.RegisterSession(tc.sid, tok, tc.state()); err != nil {
			t.Fatalf("RegisterSession(%s): %v", tc.sid, err)
		}
		if res, err := srv.CallToolInProcess(ctx, tc.sid, tok, "ace_peer_send", json.RawMessage(`{"to_node_id":"peer-b","body":"hi"}`)); err != nil || !res.IsError {
			t.Fatalf("%s ace_peer_send = (%+v, %v), want error", tc.sid, res, err)
		}
		if res, err := srv.CallToolInProcess(ctx, tc.sid, tok, "ace_peer_inbox", json.RawMessage(`{}`)); err != nil || !res.IsError {
			t.Fatalf("%s ace_peer_inbox = (%+v, %v), want error", tc.sid, res, err)
		}
	}
	if stub.sendCalls.Load() != 0 || stub.readCalls.Load() != 0 {
		t.Fatalf("S9 violation: missing identity made provider calls send=%d read=%d", stub.sendCalls.Load(), stub.readCalls.Load())
	}

	// 2. Register authenticated Flow worker session.
	const sid = "flow:run-auth:peer-a"
	const tok = "tok-peer-a"
	if err := srv.RegisterSession(sid, tok, &mcp.SessionState{
		Policy:       policy.SessionContext{SessionID: sid, Mode: "act"},
		Profile:      stdProf,
		IsFlowWorker: true,
		FlowRunID:    "run-auth",
		FlowNodeID:   "peer-a",
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Spoofed identity fields and invalid arguments fail closed with 0 provider calls (S9).
	badSendArgs := []string{
		`{"to_node_id":"peer-b","body":"hi","run_id":"run-evil"}`,
		`{"to_node_id":"peer-b","body":"hi","from_node_id":"peer-evil"}`,
		`{"to_node_id":"peer-a","body":"self"}`,
		`{"to_node_id":"","body":"hi"}`,
		`{"to_node_id":"peer-b","body":"   "}`,
		`{"to_node_id":"peer-b","body":"` + strings.Repeat("x", db.MaxPeerMailboxBodyBytes+1) + `"}`,
		`{"to_node_id":"peer-b","body":"hi","verdict":"MAYBE"}`,
	}
	for _, raw := range badSendArgs {
		res, err := srv.CallToolInProcess(ctx, sid, tok, "ace_peer_send", json.RawMessage(raw))
		if err != nil || !res.IsError {
			t.Fatalf("ace_peer_send(%s) = (%+v, %v), want error", raw, res, err)
		}
	}
	badInboxArgs := []string{
		`{"run_id":"run-evil"}`,
		`{"node_id":"peer-b"}`,
		`{"limit":-1}`,
	}
	for _, raw := range badInboxArgs {
		res, err := srv.CallToolInProcess(ctx, sid, tok, "ace_peer_inbox", json.RawMessage(raw))
		if err != nil || !res.IsError {
			t.Fatalf("ace_peer_inbox(%s) = (%+v, %v), want error", raw, res, err)
		}
	}
	if stub.sendCalls.Load() != 0 || stub.readCalls.Load() != 0 {
		t.Fatalf("S9 violation: spoofed/invalid calls hit provider send=%d read=%d", stub.sendCalls.Load(), stub.readCalls.Load())
	}

	// 3. Positive ace_peer_send derives run_id, from_node_id, callerSessionID solely from SessionState.
	sendRes, err := srv.CallToolInProcess(ctx, sid, tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"peer-b","body":"review ready","verdict":"CONDITIONAL_GO"}`))
	if err != nil || sendRes.IsError {
		t.Fatalf("ace_peer_send positive = (%+v, %v)", sendRes, err)
	}
	stub.mu.Lock()
	gotSend := stub.lastSend
	stub.mu.Unlock()
	if gotSend.callerSessionID != sid || gotSend.runID != "run-auth" || gotSend.fromNodeID != "peer-a" ||
		gotSend.toNodeID != "peer-b" || gotSend.verdict != "CONDITIONAL_GO" || gotSend.body != "review ready" {
		t.Fatalf("unexpected provider SendPeerMessage args: %+v", gotSend)
	}

	// 4. Positive ace_peer_inbox derives run_id, node_id, callerSessionID solely from SessionState.
	inbxRes, err := srv.CallToolInProcess(ctx, sid, tok, "ace_peer_inbox",
		json.RawMessage(`{"since_id":"01JMSG0","limit":10}`))
	if err != nil || inbxRes.IsError {
		t.Fatalf("ace_peer_inbox positive = (%+v, %v)", inbxRes, err)
	}
	var decoded mcp.PeerInboxResponse
	if uerr := json.Unmarshal([]byte(inbxRes.Content[0].Text), &decoded); uerr != nil {
		t.Fatalf("unmarshal ace_peer_inbox response: %v", uerr)
	}
	if len(decoded.Messages) != 1 || decoded.Messages[0].ID != "01JMSG1" || decoded.NextSinceID != "01JMSG1" {
		t.Fatalf("unexpected inbox response: %+v", decoded)
	}
	stub.mu.Lock()
	gotRead := stub.lastRead
	stub.mu.Unlock()
	if gotRead.callerSessionID != sid || gotRead.runID != "run-auth" || gotRead.nodeID != "peer-a" ||
		gotRead.sinceID != "01JMSG0" || gotRead.limit != 10 {
		t.Fatalf("unexpected provider ReadPeerMailbox args: %+v", gotRead)
	}

	// 5. Provider error propagates as MCP tool error.
	stub.mu.Lock()
	stub.sendErr = errors.Join(db.ErrPeerRoundTripCapExceeded, errors.New("limit reached"))
	stub.mu.Unlock()
	capRes, err := srv.CallToolInProcess(ctx, sid, tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"peer-b","body":"too many"}`))
	if err != nil || !capRes.IsError || !strings.Contains(capRes.Content[0].Text, "round-trip cap exceeded") {
		t.Fatalf("provider cap error = (%+v, %v), want error containing round-trip cap exceeded", capRes, err)
	}
}

type dbBackedPeerMailboxProvider struct {
	store *db.Store
}

func (p *dbBackedPeerMailboxProvider) SendPeerMessage(ctx context.Context, _, runID, fromNodeID, toNodeID, verdict, body string, maxRoundTrips int) (db.PeerMailboxMessage, error) {
	if maxRoundTrips == 0 {
		var runCap int
		if err := p.store.Reader().QueryRowContext(ctx, `SELECT max_peer_round_trips FROM flow_runs WHERE id = ?;`, runID).Scan(&runCap); err != nil {
			return db.PeerMailboxMessage{}, err
		}
		if runCap > 0 {
			maxRoundTrips = runCap
		} else {
			maxRoundTrips = db.DefaultPeerMailboxMaxRoundTrips
		}
	}
	return p.store.InsertPeerMailboxMessage(ctx, db.PeerMailboxMessage{
		RunID:      runID,
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
		Verdict:    verdict,
		Body:       body,
	}, maxRoundTrips)
}

func (p *dbBackedPeerMailboxProvider) ReadPeerMailbox(ctx context.Context, _, runID, nodeID, sinceID string, limit int) ([]db.PeerMailboxMessage, error) {
	return p.store.ListPeerMailboxMessages(ctx, runID, nodeID, sinceID, limit)
}

func TestPeerMailboxMCPHonorsRunMaxPeerRoundTripsCap(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	clk := config.NewFakeClock(time.Unix(1700003000, 0))
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()

	now := clk.Now().Unix()
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_runs(id, title, max_peer_round_trips, status, created_at) VALUES ('run-mcp-cap2', 'MCP Cap 2', 2, 'running', ?);`, now); err != nil {
		t.Fatalf("seed flow_run: %v", err)
	}
	for _, nid := range []string{"peer-a", "peer-b"} {
		if _, err := store.Writer().ExecContext(ctx,
			`INSERT INTO flow_nodes(id, run_id, title, status, updated_at) VALUES (?, 'run-mcp-cap2', ?, 'running', ?);`, nid, nid, now); err != nil {
			t.Fatalf("seed flow_node %s: %v", nid, err)
		}
	}

	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker)
	if err := srv.SetPeerMailboxProvider(&dbBackedPeerMailboxProvider{store: store}); err != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", err)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	for _, p := range []struct {
		sid, tok, nodeID string
	}{
		{"flow:run-mcp-cap2:peer-a", "tok-a", "peer-a"},
		{"flow:run-mcp-cap2:peer-b", "tok-b", "peer-b"},
	} {
		if err := srv.RegisterSession(p.sid, p.tok, &mcp.SessionState{
			Policy:       policy.SessionContext{SessionID: p.sid, Mode: "act"},
			Profile:      stdProf,
			IsFlowWorker: true,
			FlowRunID:    "run-mcp-cap2",
			FlowNodeID:   p.nodeID,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", p.sid, err)
		}
	}

	// Round trips 1 and 2 succeed (4 messages).
	steps := []struct {
		sid, tok, to string
		wantRT       int
	}{
		{"flow:run-mcp-cap2:peer-a", "tok-a", "peer-b", 1},
		{"flow:run-mcp-cap2:peer-b", "tok-b", "peer-a", 1},
		{"flow:run-mcp-cap2:peer-a", "tok-a", "peer-b", 2},
		{"flow:run-mcp-cap2:peer-b", "tok-b", "peer-a", 2},
	}
	for i, st := range steps {
		raw := `{"to_node_id":"` + st.to + `","body":"msg"}`
		res, cerr := srv.CallToolInProcess(ctx, st.sid, st.tok, "ace_peer_send", json.RawMessage(raw))
		if cerr != nil || res.IsError {
			t.Fatalf("step %d ace_peer_send = (%+v, %v), want ok", i, res, cerr)
		}
		var msg db.PeerMailboxMessage
		if uerr := json.Unmarshal([]byte(res.Content[0].Text), &msg); uerr != nil {
			t.Fatalf("unmarshal step %d: %v", i, uerr)
		}
		if msg.RoundTrip != st.wantRT {
			t.Fatalf("step %d round_trip = %d, want %d", i, msg.RoundTrip, st.wantRT)
		}
	}

	// Round trip 3 is rejected by flow_runs.max_peer_round_trips=2 with S9 0 extra rows.
	overRes, err := srv.CallToolInProcess(ctx, "flow:run-mcp-cap2:peer-a", "tok-a", "ace_peer_send",
		json.RawMessage(`{"to_node_id":"peer-b","body":"rt3"}`))
	if err != nil || !overRes.IsError || !strings.Contains(overRes.Content[0].Text, "round-trip cap exceeded") {
		t.Fatalf("RT 3 ace_peer_send = (%+v, %v), want round-trip cap exceeded error", overRes, err)
	}
	var count int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_mailbox_messages;`).Scan(&count); err != nil {
		t.Fatalf("count mailbox rows: %v", err)
	}
	if count != 4 {
		t.Fatalf("S9 violation: mailbox row count after cap=2 rejection = %d, want 4", count)
	}
}
