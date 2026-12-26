package mcp_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type stubFlowController struct {
	createCalls atomic.Int64
	actionCalls atomic.Int64
	cancelCalls atomic.Int64
	lastCreate  mcp.FlowCreateRequest
	lastAction  mcp.FlowNodeActionRequest
	lastWaitDur time.Duration
	activeRun   string
	runInfo     mcp.FlowRunInfo
}

func (f *stubFlowController) CreateAndStart(_ context.Context, req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	f.createCalls.Add(1)
	f.lastCreate = req
	f.activeRun = "run-stub-1"
	f.runInfo = mcp.FlowRunInfo{
		ID:          "run-stub-1",
		Title:       req.Title,
		CurrentWave: 1,
		TotalWaves:  len(req.Nodes),
		Status:      "running",
	}
	return f.runInfo, nil
}

func (f *stubFlowController) ListRuns(_ context.Context, activeOnly bool, originSessionID string) ([]mcp.FlowRunSummary, error) {
	var orig *string
	if originSessionID != "" {
		v := originSessionID
		orig = &v
	}
	return []mcp.FlowRunSummary{{
		ID:              "run-stub-1",
		OriginSessionID: orig,
		Title:           "Stub Flow",
		CurrentWave:     1,
		TotalWaves:      2,
		Status:          "running",
	}}, nil
}

func (f *stubFlowController) GetRun(_ context.Context, runID string) (mcp.FlowRunInfo, error) {
	out := f.runInfo
	out.ID = runID
	return out, nil
}

func (f *stubFlowController) WaitRun(_ context.Context, runID string, timeout time.Duration, _ bool) (mcp.FlowRunInfo, error) {
	f.lastWaitDur = timeout
	out := f.runInfo
	out.ID = runID
	out.Status = "completed"
	return out, nil
}

func (f *stubFlowController) NodeAction(_ context.Context, req mcp.FlowNodeActionRequest) (mcp.FlowNodeActionResult, error) {
	f.actionCalls.Add(1)
	f.lastAction = req
	return mcp.FlowNodeActionResult{
		RunID:    req.RunID,
		NodeID:   req.NodeID,
		Action:   req.Action,
		Delivery: "steer",
	}, nil
}

func (f *stubFlowController) CancelRun(_ context.Context, _ string) error {
	f.cancelCalls.Add(1)
	f.runInfo.Status = "cancelled"
	return nil
}

func (f *stubFlowController) ActiveRunForSession(_ context.Context, _ string) (string, error) {
	return f.activeRun, nil
}

func TestFlowMCPToolsPresetsGuardsAndRoundTrip(t *testing.T) {
	fc := &stubFlowController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithFlowController(fc))
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	toolNames := func(defs []mcp.ToolDefinition) []string {
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = d.Name
		}
		return out
	}

	// 1. Preset & read_only gating (and package-level ListTools remains isolated at 6 built-ins).
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: "fuzzy_4stage"},
	}
	if names := toolNames(srv.ListTools(minProf)); slices.Contains(names, "ace_flow_create") || slices.Contains(names, "ace_flow_list") {
		t.Fatalf("minimal preset must not expose ace_flow_* tools, got %v", names)
	}

	roStdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: "read_only"},
	}
	roNames := toolNames(srv.ListTools(roStdProf))
	if !slices.Contains(roNames, "ace_flow_get") || !slices.Contains(roNames, "ace_flow_list") || !slices.Contains(roNames, "ace_flow_wait") {
		t.Fatalf("read_only standard profile missing read-only flow tools: %v", roNames)
	}
	if slices.Contains(roNames, "ace_flow_create") || slices.Contains(roNames, "ace_flow_node_action") || slices.Contains(roNames, "ace_flow_cancel") {
		t.Fatalf("read_only standard profile must not expose mutating flow tools: %v", roNames)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: "fuzzy_4stage"},
	}
	stdNames := toolNames(srv.ListTools(stdProf))
	for _, want := range []string{"ace_flow_cancel", "ace_flow_create", "ace_flow_get", "ace_flow_list", "ace_flow_node_action", "ace_flow_wait"} {
		if !slices.Contains(stdNames, want) {
			t.Fatalf("standard profile missing %s: %v", want, stdNames)
		}
	}
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 6 {
		t.Fatalf("package-level mcp.ListTools must remain 6 built-ins, got %d", pkgCount)
	}

	// Helper to invoke MCP tool via HandleRPC.
	call := func(sid, name string, args any) mcp.CallToolResult {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		params, err := json.Marshal(map[string]any{
			"name":      name,
			"arguments": json.RawMessage(rawArgs),
		})
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  params,
		})
		if resp.Error != nil {
			t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
		}
		res, ok := resp.Result.(mcp.CallToolResult)
		if !ok {
			t.Fatalf("unexpected result type %T", resp.Result)
		}
		return res
	}

	proj := "demo-proj"
	reg := func(sid, mode string, strikes int, flowWorker bool) {
		t.Helper()
		if err := srv.RegisterSession(sid, "tok-"+sid, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:               sid,
				PrimaryProjectID:        &proj,
				WorktreePath:            "/tmp/wt",
				Mode:                    mode,
				EditStrategyMode:        "fuzzy_4stage",
				ConsecutiveGateFailures: strikes,
			},
			Profile:      stdProf,
			TurnSeq:      1,
			IsFlowWorker: flowWorker,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	// 2. Rejections must produce zero controller side effects (S9).
	reg("s-ask", "ask_plan", 0, false)
	reg("s-locked", "act", 3, false)
	reg("s-worker", "act", 0, true)

	createArgs := map[string]any{
		"title": "Build feature",
		"nodes": []map[string]any{
			{"id": "impl", "kind": "agent", "title": "Implement", "prompt_spec": "do it"},
		},
	}
	if r := call("s-ask", "ace_flow_create", createArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "ask_plan") {
		t.Fatalf("ask_plan should reject ace_flow_create: %+v", r)
	}
	if r := call("s-locked", "ace_flow_create", createArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "3-strike") {
		t.Fatalf("3-strike lock should reject ace_flow_create: %+v", r)
	}
	if r := call("s-worker", "ace_flow_create", createArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "flow worker") {
		t.Fatalf("flow worker should reject recursive ace_flow_create: %+v", r)
	}
	if r := call("s-ask", "ace_flow_node_action", map[string]any{"node_id": "impl", "action": "retry"}); !r.IsError {
		t.Fatalf("ask_plan should reject ace_flow_node_action: %+v", r)
	}
	if r := call("s-ask", "ace_flow_cancel", map[string]any{}); !r.IsError {
		t.Fatalf("ask_plan should reject ace_flow_cancel: %+v", r)
	}
	if fc.createCalls.Load() != 0 || fc.actionCalls.Load() != 0 || fc.cancelCalls.Load() != 0 {
		t.Fatalf("rejected calls caused side effects: create=%d action=%d cancel=%d", fc.createCalls.Load(), fc.actionCalls.Load(), fc.cancelCalls.Load())
	}

	// 3. Positive full lifecycle round-trip from act-mode chat session.
	reg("s-act", "act", 0, false)
	cRes := call("s-act", "ace_flow_create", createArgs)
	if cRes.IsError {
		t.Fatalf("ace_flow_create failed: %s", cRes.Content[0].Text)
	}
	if fc.lastCreate.OriginSessionID != "s-act" || fc.lastCreate.PrimaryProjectID == nil || *fc.lastCreate.PrimaryProjectID != "demo-proj" || !fc.lastCreate.Start {
		t.Fatalf("unexpected CreateAndStart req: %+v", fc.lastCreate)
	}
	if len(fc.lastCreate.Nodes) != 1 || fc.lastCreate.Nodes[0].ProjectID != "demo-proj" {
		t.Fatalf("expected node project_id inherited from session, got %+v", fc.lastCreate.Nodes)
	}

	// ace_flow_list, ace_flow_get, ace_flow_wait default run_id to ActiveRunForSession.
	lRes := call("s-act", "ace_flow_list", map[string]any{"origin_session_only": true})
	if lRes.IsError || !strings.Contains(lRes.Content[0].Text, "run-stub-1") {
		t.Fatalf("ace_flow_list failed: %+v", lRes)
	}
	gRes := call("s-act", "ace_flow_get", map[string]any{})
	if gRes.IsError || !strings.Contains(gRes.Content[0].Text, `"id":"run-stub-1"`) {
		t.Fatalf("ace_flow_get failed: %+v", gRes)
	}
	wRes := call("s-act", "ace_flow_wait", map[string]any{"timeout_sec": 15})
	if wRes.IsError || fc.lastWaitDur != 15*time.Second || !strings.Contains(wRes.Content[0].Text, `"status":"completed"`) {
		t.Fatalf("ace_flow_wait failed: dur=%s res=%+v", fc.lastWaitDur, wRes)
	}
	if badW := call("s-act", "ace_flow_wait", map[string]any{"timeout_sec": 999}); !badW.IsError {
		t.Fatalf("expected timeout_sec=999 rejected: %+v", badW)
	}

	// ace_flow_node_action validation + steer round-trip.
	if badSteer := call("s-act", "ace_flow_node_action", map[string]any{"node_id": "impl", "action": "steer"}); !badSteer.IsError {
		t.Fatalf("expected steer without text rejected: %+v", badSteer)
	}
	aRes := call("s-act", "ace_flow_node_action", map[string]any{"node_id": "impl", "action": "steer", "text": "check edge case"})
	if aRes.IsError || fc.lastAction.RunID != "run-stub-1" || fc.lastAction.Text != "check edge case" {
		t.Fatalf("ace_flow_node_action failed: last=%+v res=%+v", fc.lastAction, aRes)
	}

	canRes := call("s-act", "ace_flow_cancel", map[string]any{})
	if canRes.IsError || fc.cancelCalls.Load() != 1 || !strings.Contains(canRes.Content[0].Text, `"status":"cancelled"`) {
		t.Fatalf("ace_flow_cancel failed: calls=%d res=%+v", fc.cancelCalls.Load(), canRes)
	}
}
