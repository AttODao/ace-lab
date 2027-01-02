package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type capturePeerProvider struct {
	mu      sync.Mutex
	runID   string
	fromID  string
	toID    string
	session string
}

func (c *capturePeerProvider) SendPeerMessage(_ context.Context, callerSessionID, runID, fromNodeID, toNodeID, verdict, body string, _ int) (db.PeerMailboxMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = callerSessionID
	c.runID = runID
	c.fromID = fromNodeID
	c.toID = toNodeID
	return db.PeerMailboxMessage{
		ID:         "01JACPPEER0000000000000001",
		RunID:      runID,
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
		RoundTrip:  1,
		Verdict:    verdict,
		Body:       body,
		CreatedAt:  1700000001,
	}, nil
}

func (c *capturePeerProvider) ReadPeerMailbox(_ context.Context, _, _, _, _ string, _ int) ([]db.PeerMailboxMessage, error) {
	return []db.PeerMailboxMessage{}, nil
}

func TestACPBindSessionPropagatesFlowIdentityAndRunTurnBeforeTurnHook(t *testing.T) {
	broker := policy.NewBroker(&config.DaemonConfig{})
	prov := &capturePeerProvider{}
	mcpSrv := mcp.NewServer(nil, nil, broker, mcp.WithPeerMailboxProvider(prov))
	mgr := acp.NewWorkerManager()

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	const sid = "flow:run-acp-1:node-a"
	const tok = "tok-acp-peer"
	if err := mgr.BindSessionWithMCP(mcpSrv, acp.SessionConfig{
		SessionID:  sid,
		IPCToken:   tok,
		Profile:    stdProf,
		FlowRunID:  "  run-acp-1  ",
		FlowNodeID: "  node-a  ",
		Visibility: &mcp.ToolVisibilityContext{
			Profile:      stdProf,
			IsFlowWorker: true,
		},
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	// Authenticated FlowRunID and FlowNodeID must be visible to MCP tool dispatch without tool args.
	res, err := mcpSrv.CallToolInProcess(context.Background(), sid, tok, "ace_peer_send",
		json.RawMessage(`{"to_node_id":"node-b","body":"hello from acp","verdict":"GO"}`))
	if err != nil || res.IsError {
		t.Fatalf("ace_peer_send via BindSessionWithMCP = (%+v, %v)", res, err)
	}
	prov.mu.Lock()
	gotSession, gotRun, gotFrom, gotTo := prov.session, prov.runID, prov.fromID, prov.toID
	prov.mu.Unlock()
	if gotSession != sid || gotRun != "run-acp-1" || gotFrom != "node-a" || gotTo != "node-b" {
		t.Fatalf("propagated identity = (%q, %q, %q, %q), want (%q, %q, %q, %q)",
			gotSession, gotRun, gotFrom, gotTo, sid, "run-acp-1", "node-a", "node-b")
	}

	// TurnRequest.BeforeTurn runs before driver execution and aborts turn on error.
	var calledSID string
	sentinel := errors.New("abort before turn")
	_, terr := mgr.RunTurn(context.Background(), acp.TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "should abort",
		BeforeTurn: func(_ context.Context, sessionID string) error {
			calledSID = sessionID
			return sentinel
		},
	})
	if !errors.Is(terr, sentinel) {
		t.Fatalf("RunTurn BeforeTurn err = %v, want %v", terr, sentinel)
	}
	if calledSID != sid {
		t.Fatalf("BeforeTurn called with sessionID = %q, want %q", calledSID, sid)
	}
}
