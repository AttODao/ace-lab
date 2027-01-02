package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestFlowRoutesMaxPeerRoundTripsPropagationAndEnforcement(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	ctx := context.Background()

	// 1. Negative / S9: POST /api/v1/flows rejects max_peer_round_trips < 0 and > 50 with HTTP 400 and 0 rows persisted.
	for _, badCap := range []int{-1, db.MaxPeerMailboxRoundTrips + 1} {
		st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
			"id":                   fmt.Sprintf("flow-bad-cap-%d", badCap),
			"title":                "Invalid Peer Cap",
			"max_peer_round_trips": badCap,
			"nodes": []map[string]any{
				{"id": "w1", "kind": "agent", "title": "W1", "prompt_spec": "p1"},
			},
		})
		if st != http.StatusBadRequest {
			t.Fatalf("POST /api/v1/flows(max_peer_round_trips=%d) status = %d, want 400 body=%s", badCap, st, string(raw))
		}
		assertAPIErrorEnvelope(t, raw, "bad_request")
	}
	var runCount int
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs;`).Scan(&runCount); err != nil {
		t.Fatalf("count flow_runs: %v", err)
	}
	if runCount != 0 {
		t.Fatalf("S9 violation: rejected POST /api/v1/flows created %d rows, want 0", runCount)
	}

	// 2. Positive: POST /api/v1/flows with max_peer_round_trips=2 persists and surfaces across all flow GET responses.
	st, raw := env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":                   "flow-peer-cap2",
		"title":                "Peer Cap 2 Flow",
		"max_peer_round_trips": 2,
		"nodes": []map[string]any{
			{"id": "w1", "kind": "agent", "title": "W1", "prompt_spec": "implement"},
			{"id": "w2", "kind": "agent", "title": "W2", "prompt_spec": "review"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v1/flows(cap=2) status = %d, want 201 body=%s", st, string(raw))
	}
	var created flowRunJSON
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("unmarshal created flow: %v", err)
	}
	if created.MaxPeerRoundTrips != 2 {
		t.Fatalf("POST response max_peer_round_trips = %d, want 2", created.MaxPeerRoundTrips)
	}

	// GET /api/v1/flows/{run_id}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows/flow-peer-cap2", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/flows/flow-peer-cap2 status = %d, want 200 body=%s", st, string(raw))
	}
	var gotSingle flowRunJSON
	if err := json.Unmarshal(raw, &gotSingle); err != nil {
		t.Fatalf("unmarshal GET flow: %v", err)
	}
	if gotSingle.MaxPeerRoundTrips != 2 {
		t.Fatalf("GET /api/v1/flows/{run_id} max_peer_round_trips = %d, want 2", gotSingle.MaxPeerRoundTrips)
	}

	// GET /api/v1/flows (summaries)
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/flows status = %d, want 200 body=%s", st, string(raw))
	}
	var listResp struct {
		Flows []flowSummaryView `json:"flows"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("unmarshal GET /api/v1/flows: %v", err)
	}
	if len(listResp.Flows) != 1 || listResp.Flows[0].MaxPeerRoundTrips != 2 {
		t.Fatalf("GET /api/v1/flows summaries = %+v, want max_peer_round_trips=2", listResp.Flows)
	}

	// GET /api/v1/flows?include_graph=true
	st, raw = env.doJSON(http.MethodGet, "/api/v1/flows?include_graph=true", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/flows?include_graph=true status = %d, want 200 body=%s", st, string(raw))
	}
	var graphResp struct {
		Flows []flowRunJSON `json:"flows"`
	}
	if err := json.Unmarshal(raw, &graphResp); err != nil {
		t.Fatalf("unmarshal GET /api/v1/flows?include_graph=true: %v", err)
	}
	if len(graphResp.Flows) != 1 || graphResp.Flows[0].MaxPeerRoundTrips != 2 {
		t.Fatalf("GET /api/v1/flows?include_graph=true = %+v, want max_peer_round_trips=2", graphResp.Flows)
	}

	// 3. End-to-end cap=2 enforcement via FlowEngine.SendPeerMessage AND MCP ace_peer_send.
	if err := env.mcpSrv.SetPeerMailboxProvider(env.flowEng); err != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", err)
	}
	now := env.clock.Now().Unix()
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	workers := []struct {
		nodeID, sid, tok string
	}{
		{"w1", "flow:flow-peer-cap2:w1", "tok-w1"},
		{"w2", "flow:flow-peer-cap2:w2", "tok-w2"},
	}
	for _, wk := range workers {
		if _, err := env.store.Writer().ExecContext(ctx, `
			INSERT INTO sessions(
				id, title, source, task_kind, mode, unattended_mode, worktree_path,
				role_id, engine_id, model_id, behavior_profile_id,
				attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
			) VALUES (?, ?, 'flow', 'general', 'act', 0, '', 'implementer', 'fake', 'fake-m', 'default-prof', 'running', 1, 0, 0, ?);`,
			wk.sid, wk.sid, now,
		); err != nil {
			t.Fatalf("seed session %s: %v", wk.sid, err)
		}
		if _, err := env.store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE run_id = 'flow-peer-cap2' AND id = ?;`,
			wk.sid, now, wk.nodeID,
		); err != nil {
			t.Fatalf("bind worker_session_id %s: %v", wk.nodeID, err)
		}
		if err := env.mcpSrv.RegisterSession(wk.sid, wk.tok, &mcp.SessionState{
			Policy:       policy.SessionContext{SessionID: wk.sid, Mode: "act"},
			Profile:      stdProf,
			IsFlowWorker: true,
			FlowRunID:    "flow-peer-cap2",
			FlowNodeID:   wk.nodeID,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", wk.sid, err)
		}
	}

	// Round trip 1 via ace_peer_send (w1->w2) and SendPeerMessage (w2->w1).
	res1, err := env.mcpSrv.CallToolInProcess(ctx, workers[0].sid, workers[0].tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"w2","body":"rt1 from w1"}`))
	if err != nil || res1.IsError {
		t.Fatalf("rt1 ace_peer_send = (%+v, %v), want ok", res1, err)
	}
	if m, serr := env.flowEng.SendPeerMessage(ctx, workers[1].sid, "flow-peer-cap2", "w2", "w1", "CONDITIONAL_GO", "rt1 reply", 0); serr != nil || m.RoundTrip != 1 {
		t.Fatalf("rt1 SendPeerMessage = (%+v, %v), want rt=1", m, serr)
	}

	// Round trip 2 via ace_peer_send (w1->w2) and ace_peer_send (w2->w1).
	res2a, err := env.mcpSrv.CallToolInProcess(ctx, workers[0].sid, workers[0].tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"w2","body":"rt2 from w1"}`))
	if err != nil || res2a.IsError {
		t.Fatalf("rt2a ace_peer_send = (%+v, %v), want ok", res2a, err)
	}
	res2b, err := env.mcpSrv.CallToolInProcess(ctx, workers[1].sid, workers[1].tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"w1","body":"rt2 reply","verdict":"GO"}`))
	if err != nil || res2b.IsError {
		t.Fatalf("rt2b ace_peer_send = (%+v, %v), want ok", res2b, err)
	}

	// Round trip 3 MUST be rejected via BOTH ace_peer_send and SendPeerMessage(..., 0) with S9 0 extra rows.
	res3, err := env.mcpSrv.CallToolInProcess(ctx, workers[0].sid, workers[0].tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"w2","body":"rt3 blocked"}`))
	if err != nil || !res3.IsError || !strings.Contains(res3.Content[0].Text, "round-trip cap exceeded") {
		t.Fatalf("rt3 ace_peer_send = (%+v, %v), want round-trip cap exceeded error", res3, err)
	}
	if _, serr := env.flowEng.SendPeerMessage(ctx, workers[0].sid, "flow-peer-cap2", "w1", "w2", "", "rt3 blocked direct", 0); !errors.Is(serr, flow.ErrPeerRoundTripCapExceeded) {
		t.Fatalf("rt3 SendPeerMessage err = %v, want ErrPeerRoundTripCapExceeded", serr)
	}

	var msgCount, evCount int
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_mailbox_messages;`).Scan(&msgCount); err != nil {
		t.Fatalf("count flow_mailbox_messages: %v", err)
	}
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'peer_mailbox_message';`).Scan(&evCount); err != nil {
		t.Fatalf("count peer_mailbox_message events: %v", err)
	}
	if msgCount != 4 || evCount != 4 {
		t.Fatalf("S9 violation: counts after cap=2 rejection = (msgs=%d, events=%d), want (4, 4)", msgCount, evCount)
	}

	// 4. Omitting max_peer_round_trips defaults to 0 (effective cap = 3).
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"id":    "flow-peer-default",
		"title": "Default Peer Cap Flow",
		"nodes": []map[string]any{
			{"id": "w1", "kind": "agent", "title": "W1", "prompt_spec": "p1"},
			{"id": "w2", "kind": "agent", "title": "W2", "prompt_spec": "p2"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST default cap status = %d, want 201 body=%s", st, string(raw))
	}
	var defCreated flowRunJSON
	if err := json.Unmarshal(raw, &defCreated); err != nil {
		t.Fatalf("unmarshal default flow: %v", err)
	}
	if defCreated.MaxPeerRoundTrips != 0 {
		t.Fatalf("default flow max_peer_round_trips = %d, want 0", defCreated.MaxPeerRoundTrips)
	}
}
