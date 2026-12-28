package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type stubFlowController struct {
	createCalls   atomic.Int64
	addNodesCalls atomic.Int64
	actionCalls   atomic.Int64
	cancelCalls   atomic.Int64
	lastCreate    mcp.FlowCreateRequest
	lastAddNodes  mcp.FlowAddNodesRequest
	lastAction    mcp.FlowNodeActionRequest
	lastWaitDur   time.Duration
	activeRun     string
	runInfo       mcp.FlowRunInfo
	addNodesErr   error
	addNodesResp  *mcp.FlowRunInfo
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

func (f *stubFlowController) AddNodes(_ context.Context, req mcp.FlowAddNodesRequest) (mcp.FlowRunInfo, error) {
	f.addNodesCalls.Add(1)
	f.lastAddNodes = req
	if f.addNodesErr != nil {
		return mcp.FlowRunInfo{}, f.addNodesErr
	}
	if f.addNodesResp != nil {
		out := *f.addNodesResp
		out.ID = req.RunID
		return out, nil
	}
	nodes := make([]mcp.FlowNodeInfo, len(req.Nodes))
	for i, n := range req.Nodes {
		nodes[i] = mcp.FlowNodeInfo{
			ID:        n.ID,
			WaveIndex: i + 1,
			Kind:      n.Kind,
			Title:     n.Title,
			Status:    "queued",
		}
	}
	return mcp.FlowRunInfo{
		ID:          req.RunID,
		Title:       f.runInfo.Title,
		CurrentWave: 1,
		TotalWaves:  len(req.Nodes),
		Status:      "queued",
		Nodes:       nodes,
		Edges:       req.Edges,
	}, nil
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

	// 1. Preset & read_only gating (and package-level ListTools remains isolated at 7 built-ins).
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: "fuzzy_4stage"},
	}
	if names := toolNames(srv.ListTools(minProf)); slices.Contains(names, "ace_flow_create") || slices.Contains(names, "ace_flow_add_nodes") || slices.Contains(names, "ace_flow_list") {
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
	if slices.Contains(roNames, "ace_flow_create") || slices.Contains(roNames, "ace_flow_add_nodes") || slices.Contains(roNames, "ace_flow_node_action") || slices.Contains(roNames, "ace_flow_cancel") {
		t.Fatalf("read_only standard profile must not expose mutating flow tools: %v", roNames)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: "fuzzy_4stage"},
	}
	stdTools := srv.ListTools(stdProf)
	stdNames := toolNames(stdTools)
	for _, want := range []string{"ace_flow_add_nodes", "ace_flow_cancel", "ace_flow_create", "ace_flow_get", "ace_flow_list", "ace_flow_node_action", "ace_flow_wait"} {
		if !slices.Contains(stdNames, want) {
			t.Fatalf("standard profile missing %s: %v", want, stdNames)
		}
	}
	for _, def := range stdTools {
		if def.Name != "ace_flow_create" && def.Name != "ace_flow_add_nodes" {
			continue
		}
		props, _ := def.InputSchema["properties"].(map[string]any)
		nodesSchema, _ := props["nodes"].(map[string]any)
		itemsSchema, _ := nodesSchema["items"].(map[string]any)
		nodeReq, _ := itemsSchema["required"].([]string)
		if !slices.Equal(nodeReq, []string{"id", "title"}) {
			t.Fatalf("%s nodes.items.required = %v, want [id title]", def.Name, nodeReq)
		}
	}
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 7 {
		t.Fatalf("package-level mcp.ListTools must remain 7 built-ins, got %d", pkgCount)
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
	reg("s-act", "act", 0, false)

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
	if r := call("s-worker", "ace_flow_node_action", map[string]any{"run_id": "run-1", "node_id": "impl", "action": "retry"}); !r.IsError || !strings.Contains(r.Content[0].Text, "flow worker") {
		t.Fatalf("flow worker should reject ace_flow_node_action: %+v", r)
	}
	if r := call("s-locked", "ace_flow_node_action", map[string]any{"run_id": "run-1", "node_id": "impl", "action": "retry"}); !r.IsError || !strings.Contains(r.Content[0].Text, "3-strike") {
		t.Fatalf("3-strike lock should reject ace_flow_node_action: %+v", r)
	}
	if r := call("s-ask", "ace_flow_cancel", map[string]any{}); !r.IsError {
		t.Fatalf("ask_plan should reject ace_flow_cancel: %+v", r)
	}
	if r := call("s-worker", "ace_flow_cancel", map[string]any{"run_id": "run-1"}); !r.IsError || !strings.Contains(r.Content[0].Text, "flow worker") {
		t.Fatalf("flow worker should reject ace_flow_cancel: %+v", r)
	}
	if r := call("s-locked", "ace_flow_cancel", map[string]any{"run_id": "run-1"}); !r.IsError || !strings.Contains(r.Content[0].Text, "3-strike") {
		t.Fatalf("3-strike lock should reject ace_flow_cancel: %+v", r)
	}
	// prompt_spec validation by node kind on ace_flow_create.
	if r := call("s-act", "ace_flow_create", map[string]any{
		"title": "Missing agent prompt",
		"nodes": []map[string]any{{"id": "a1", "kind": "agent", "title": "Agent"}},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec") {
		t.Fatalf("agent without prompt_spec should be rejected: %+v", r)
	}
	if r := call("s-act", "ace_flow_create", map[string]any{
		"title": "Missing default-agent prompt",
		"nodes": []map[string]any{{"id": "a2", "title": "Default Agent", "prompt_spec": "   "}},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec") {
		t.Fatalf("default agent kind with blank prompt_spec should be rejected: %+v", r)
	}
	if r := call("s-act", "ace_flow_create", map[string]any{
		"title": "Missing exec prompt and argv",
		"nodes": []map[string]any{{"id": "e1", "kind": "exec", "title": "Exec"}},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec or argv") {
		t.Fatalf("exec without prompt_spec or argv should be rejected: %+v", r)
	}
	if r := call("s-act", "ace_flow_create", map[string]any{
		"title": "Blank exec argv",
		"nodes": []map[string]any{{"id": "e2", "kind": "exec", "title": "Exec", "argv": []string{"  "}}},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec or argv") {
		t.Fatalf("exec with blank argv[0] and empty prompt_spec should be rejected: %+v", r)
	}
	if fc.createCalls.Load() != 0 || fc.actionCalls.Load() != 0 || fc.cancelCalls.Load() != 0 {
		t.Fatalf("rejected calls caused side effects: create=%d action=%d cancel=%d", fc.createCalls.Load(), fc.actionCalls.Load(), fc.cancelCalls.Load())
	}

	// 3. Positive full lifecycle round-trip from act-mode chat session.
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

	// Positive prompt_spec edge cases: exec with argv only + select with empty prompt_spec.
	cArgvSelect := call("s-act", "ace_flow_create", map[string]any{
		"title": "Probe and select",
		"nodes": []map[string]any{
			{"id": "p1", "kind": "exec", "title": "Probe 1", "argv": []string{"go", "test", "./..."}},
			{"id": "p2", "kind": "exec", "title": "Probe 2", "prompt_spec": "go vet ./..."},
			{"id": "sel", "kind": "select", "title": "Select winner", "depends_on": []string{"p1", "p2"}},
		},
	})
	if cArgvSelect.IsError {
		t.Fatalf("ace_flow_create with exec argv and promptless select failed: %+v", cArgvSelect)
	}
	if len(fc.lastCreate.Nodes) != 3 ||
		fc.lastCreate.Nodes[0].Kind != "exec" || !slices.Equal(fc.lastCreate.Nodes[0].Argv, []string{"go", "test", "./..."}) ||
		fc.lastCreate.Nodes[2].Kind != "select" || fc.lastCreate.Nodes[2].PromptSpec != "" {
		t.Fatalf("unexpected CreateAndStart argv/select nodes: %+v", fc.lastCreate.Nodes)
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

func TestFlowMCPAddNodesGuardsAndRoundTrip(t *testing.T) {
	fc := &stubFlowController{activeRun: "run-active-1"}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithFlowController(fc))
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
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	findTool := func(defs []mcp.ToolDefinition, name string) (mcp.ToolDefinition, bool) {
		for _, d := range defs {
			if d.Name == name {
				return d, true
			}
		}
		return mcp.ToolDefinition{}, false
	}
	if _, ok := findTool(srv.ListTools(minProf), "ace_flow_add_nodes"); ok {
		t.Fatal("minimal preset must hide ace_flow_add_nodes")
	}
	if _, ok := findTool(srv.ListTools(roProf), "ace_flow_add_nodes"); ok {
		t.Fatal("read_only profile must hide ace_flow_add_nodes")
	}
	def, ok := findTool(srv.ListTools(stdProf), "ace_flow_add_nodes")
	if !ok {
		t.Fatal("standard profile missing ace_flow_add_nodes")
	}
	reqFields, _ := def.InputSchema["required"].([]string)
	if !slices.Equal(reqFields, []string{"nodes"}) {
		t.Fatalf("ace_flow_add_nodes required = %v, want [nodes]", reqFields)
	}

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
	reg := func(sid, mode, editMode string, strikes int, flowWorker bool) {
		t.Helper()
		if err := srv.RegisterSession(sid, "tok-"+sid, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:               sid,
				PrimaryProjectID:        &proj,
				WorktreePath:            "/tmp/wt",
				Mode:                    mode,
				EditStrategyMode:        editMode,
				ConsecutiveGateFailures: strikes,
			},
			Profile:      stdProf,
			TurnSeq:      1,
			IsFlowWorker: flowWorker,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	reg("s-ask", "ask_plan", edit.ModeFuzzy4Stage, 0, false)
	reg("s-ro", "act", edit.ModeReadOnly, 0, false)
	reg("s-locked", "act", edit.ModeFuzzy4Stage, 3, false)
	reg("s-worker", "act", edit.ModeFuzzy4Stage, 0, true)
	reg("s-act", "act", edit.ModeFuzzy4Stage, 0, false)

	validArgs := map[string]any{
		"nodes": []map[string]any{
			{"id": "extra-impl", "title": "Extra Impl", "prompt_spec": "do more"},
		},
	}

	// Refusals: ask_plan, read-only, 3-strike lock, flow worker, empty nodes, unsupported kind, unknown field, missing active run.
	if r := call("s-ask", "ace_flow_add_nodes", validArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "ask_plan") {
		t.Fatalf("ask_plan should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-ro", "ace_flow_add_nodes", validArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "read-only") {
		t.Fatalf("ModeReadOnly should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-locked", "ace_flow_add_nodes", validArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "3-strike") {
		t.Fatalf("3-strike lock should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-worker", "ace_flow_add_nodes", validArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "flow worker") {
		t.Fatalf("flow worker should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-act", "ace_flow_add_nodes", map[string]any{"nodes": []map[string]any{}}); !r.IsError || !strings.Contains(r.Content[0].Text, "non-empty") {
		t.Fatalf("empty nodes should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-act", "ace_flow_add_nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "bad-k", "kind": "unknown_kind", "title": "Bad", "prompt_spec": "noop"},
		},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "unsupported kind") {
		t.Fatalf("unsupported kind should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-act", "ace_flow_add_nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "bad-agent", "kind": "agent", "title": "Missing prompt"},
		},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec") {
		t.Fatalf("agent without prompt_spec should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-act", "ace_flow_add_nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "bad-exec", "kind": "exec", "title": "Missing exec cmd"},
		},
	}); !r.IsError || !strings.Contains(r.Content[0].Text, "prompt_spec or argv") {
		t.Fatalf("exec without prompt_spec or argv should reject ace_flow_add_nodes: %+v", r)
	}
	if r := call("s-act", "ace_flow_add_nodes", map[string]any{
		"nodes":       validArgs["nodes"],
		"unknown_key": true,
	}); !r.IsError {
		t.Fatalf("unknown field should reject ace_flow_add_nodes: %+v", r)
	}
	fc.activeRun = ""
	if r := call("s-act", "ace_flow_add_nodes", validArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "run_id is required") {
		t.Fatalf("missing active run should reject ace_flow_add_nodes: %+v", r)
	}
	if fc.addNodesCalls.Load() != 0 {
		t.Fatalf("refused ace_flow_add_nodes calls caused side effects: count=%d", fc.addNodesCalls.Load())
	}

	// Happy path 1: default run_id via ActiveRunForSession, default kind="agent", default start=true, telemetry JSON round-trip.
	fc.activeRun = "run-active-1"
	tsStart := int64(1700001000)
	tsFinish := int64(1700001015)
	ecZero := 0
	fc.addNodesResp = &mcp.FlowRunInfo{
		ID:          "run-active-1",
		Title:       "Active Flow",
		CurrentWave: 2,
		TotalWaves:  3,
		Status:      "running",
		Nodes: []mcp.FlowNodeInfo{
			{
				ID:         "n-agent",
				WaveIndex:  2,
				Kind:       "agent",
				Title:      "Agent Step",
				Status:     "done",
				StartedAt:  &tsStart,
				FinishedAt: &tsFinish,
				GitBranch:  "ace/flow-run-active-1-n-agent",
			},
			{
				ID:         "n-exec",
				WaveIndex:  3,
				Kind:       "exec",
				Title:      "Exec Step",
				Status:     "done",
				StartedAt:  &tsStart,
				FinishedAt: &tsFinish,
				ExitCode:   &ecZero,
			},
		},
		Edges: []mcp.FlowEdgeSpec{{From: "n-agent", To: "n-exec"}},
	}
	r1 := call("s-act", "ace_flow_add_nodes", map[string]any{
		"nodes": []map[string]any{
			{"id": "n-agent", "title": "Agent Step", "prompt_spec": "implement"},
			{"id": "n-exec", "kind": "exec", "title": "Exec Step", "prompt_spec": "go test ./..."},
		},
		"edges": []map[string]any{
			{"from": "n-agent", "to": "n-exec"},
		},
	})
	if r1.IsError {
		t.Fatalf("ace_flow_add_nodes default run_id failed: %s", r1.Content[0].Text)
	}
	if fc.addNodesCalls.Load() != 1 ||
		fc.lastAddNodes.RunID != "run-active-1" ||
		!fc.lastAddNodes.Start ||
		len(fc.lastAddNodes.Nodes) != 2 ||
		fc.lastAddNodes.Nodes[0].Kind != "agent" ||
		fc.lastAddNodes.Nodes[1].Kind != "exec" ||
		len(fc.lastAddNodes.Edges) != 1 ||
		fc.lastAddNodes.Edges[0] != (mcp.FlowEdgeSpec{From: "n-agent", To: "n-exec"}) {
		t.Fatalf("unexpected default AddNodes request: calls=%d req=%+v", fc.addNodesCalls.Load(), fc.lastAddNodes)
	}
	var gotInfo mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(r1.Content[0].Text), &gotInfo); err != nil {
		t.Fatalf("decode add_nodes response: %v", err)
	}
	if gotInfo.ID != "run-active-1" || len(gotInfo.Nodes) != 2 ||
		gotInfo.Nodes[0].StartedAt == nil || *gotInfo.Nodes[0].StartedAt != tsStart ||
		gotInfo.Nodes[0].FinishedAt == nil || *gotInfo.Nodes[0].FinishedAt != tsFinish ||
		gotInfo.Nodes[0].GitBranch != "ace/flow-run-active-1-n-agent" ||
		gotInfo.Nodes[1].ExitCode == nil || *gotInfo.Nodes[1].ExitCode != 0 {
		t.Fatalf("unexpected decoded telemetry in FlowRunInfo: %+v", gotInfo)
	}

	// Happy path 2: explicit run_id, start=false, kind="select" without prompt_spec, and kind="exec" with argv only.
	fc.addNodesResp = nil
	r2 := call("s-act", "ace_flow_add_nodes", map[string]any{
		"run_id": "run-explicit-9",
		"start":  false,
		"nodes": []map[string]any{
			{"id": "sel-1", "kind": "select", "title": "Pick winner", "depends_on": []string{"p1", "p2"}},
			{"id": "ex-argv", "kind": "exec", "title": "Verify argv", "argv": []string{"go", "vet", "./..."}, "depends_on": []string{"sel-1"}},
		},
	})
	if r2.IsError {
		t.Fatalf("ace_flow_add_nodes explicit run_id failed: %s", r2.Content[0].Text)
	}
	if fc.addNodesCalls.Load() != 2 ||
		fc.lastAddNodes.RunID != "run-explicit-9" ||
		fc.lastAddNodes.Start ||
		len(fc.lastAddNodes.Nodes) != 2 ||
		fc.lastAddNodes.Nodes[0].Kind != "select" ||
		fc.lastAddNodes.Nodes[0].PromptSpec != "" ||
		!slices.Equal(fc.lastAddNodes.Nodes[0].DependsOn, []string{"p1", "p2"}) ||
		fc.lastAddNodes.Nodes[1].Kind != "exec" ||
		fc.lastAddNodes.Nodes[1].PromptSpec != "" ||
		!slices.Equal(fc.lastAddNodes.Nodes[1].Argv, []string{"go", "vet", "./..."}) {
		t.Fatalf("unexpected explicit AddNodes request: calls=%d req=%+v", fc.addNodesCalls.Load(), fc.lastAddNodes)
	}

	// Controller error surfaces cleanly with IsError=true.
	fc.addNodesErr = errors.New("simulated add_nodes failure")
	rErr := call("s-act", "ace_flow_add_nodes", validArgs)
	if !rErr.IsError || !strings.Contains(rErr.Content[0].Text, "simulated add_nodes failure") {
		t.Fatalf("expected controller error surfaced, got %+v", rErr)
	}
}

type stubWorkspaceAdminController struct {
	mu sync.Mutex

	getSettingsCalls        atomic.Int64
	updateSettingsCalls     atomic.Int64
	listProjectsCalls       atomic.Int64
	upsertProjectCalls      atomic.Int64
	deleteProjectCalls      atomic.Int64
	getProjectConfigCalls   atomic.Int64
	setProjectConfigCalls   atomic.Int64
	setSessionProjectsCalls atomic.Int64

	lastSettingsPatch  mcp.SettingsPatchRequest
	lastProjectUpsert  mcp.ProjectUpsertRequest
	lastDeleteID       string
	lastGetConfigID    string
	lastSetConfig      mcp.ProjectConfigSetRequest
	lastSessionProject mcp.SessionProjectsSetRequest

	err error
}

func (a *stubWorkspaceAdminController) totalMutatingCalls() int64 {
	return a.updateSettingsCalls.Load() +
		a.upsertProjectCalls.Load() +
		a.deleteProjectCalls.Load() +
		a.setProjectConfigCalls.Load() +
		a.setSessionProjectsCalls.Load()
}

func (a *stubWorkspaceAdminController) setErr(err error) {
	a.mu.Lock()
	a.err = err
	a.mu.Unlock()
}

func (a *stubWorkspaceAdminController) currentErr() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err
}

func (a *stubWorkspaceAdminController) GetSettings(_ context.Context) (any, error) {
	a.getSettingsCalls.Add(1)
	if err := a.currentErr(); err != nil {
		return nil, err
	}
	return map[string]any{"revision": 3, "theme": "everforest-dark"}, nil
}

func (a *stubWorkspaceAdminController) UpdateSettings(_ context.Context, req mcp.SettingsPatchRequest) (any, error) {
	a.updateSettingsCalls.Add(1)
	a.mu.Lock()
	a.lastSettingsPatch = req
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{"updated": true, "reset": req.Reset}, nil
}

func (a *stubWorkspaceAdminController) ListProjects(_ context.Context) (any, error) {
	a.listProjectsCalls.Add(1)
	if err := a.currentErr(); err != nil {
		return nil, err
	}
	return map[string]any{
		"projects": []map[string]any{{"id": "proj-alpha", "root_path": "/workspace/proj-alpha"}},
	}, nil
}

func (a *stubWorkspaceAdminController) UpsertProject(_ context.Context, req mcp.ProjectUpsertRequest) (any, error) {
	a.upsertProjectCalls.Add(1)
	a.mu.Lock()
	a.lastProjectUpsert = req
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{"project_id": req.ID, "status": "upserted"}, nil
}

func (a *stubWorkspaceAdminController) DeleteProject(_ context.Context, projectID string) (any, error) {
	a.deleteProjectCalls.Add(1)
	a.mu.Lock()
	a.lastDeleteID = projectID
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{"deleted_id": projectID}, nil
}

func (a *stubWorkspaceAdminController) GetProjectConfig(_ context.Context, projectID string) (any, error) {
	a.getProjectConfigCalls.Add(1)
	a.mu.Lock()
	a.lastGetConfigID = projectID
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{"project_id": projectID, "raw_toml": "[policy]\nmax_subsystems_per_wave = 2\n"}, nil
}

func (a *stubWorkspaceAdminController) SetProjectConfig(_ context.Context, req mcp.ProjectConfigSetRequest) (any, error) {
	a.setProjectConfigCalls.Add(1)
	a.mu.Lock()
	a.lastSetConfig = req
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{"project_id": req.ProjectID, "saved": true}, nil
}

func (a *stubWorkspaceAdminController) SetSessionProjects(_ context.Context, req mcp.SessionProjectsSetRequest) (any, error) {
	a.setSessionProjectsCalls.Add(1)
	a.mu.Lock()
	a.lastSessionProject = req
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"caller_session_id": req.CallerSessionID,
		"target_session_id": req.TargetSessionID,
	}, nil
}

func TestWorkspaceAdminMCPTools(t *testing.T) {
	allAdminTools := []string{
		"ace_project_config_get",
		"ace_project_config_set",
		"ace_project_delete",
		"ace_project_list",
		"ace_project_upsert",
		"ace_session_projects_set",
		"ace_settings_get",
		"ace_settings_update",
	}
	readAdminTools := []string{
		"ace_project_config_get",
		"ace_project_list",
		"ace_settings_get",
	}
	writeAdminTools := []string{
		"ace_project_config_set",
		"ace_project_delete",
		"ace_project_upsert",
		"ace_session_projects_set",
		"ace_settings_update",
	}

	toolNames := func(defs []mcp.ToolDefinition) []string {
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = d.Name
		}
		return out
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	roStdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker)

	// 1. All 8 tools must be absent before SetWorkspaceAdminController.
	beforeNames := toolNames(srv.ListTools(stdProf))
	for _, name := range allAdminTools {
		if slices.Contains(beforeNames, name) {
			t.Fatalf("tool %s unexpectedly present before SetWorkspaceAdminController: %v", name, beforeNames)
		}
	}
	if err := srv.SetWorkspaceAdminController(nil); err == nil {
		t.Fatal("expected SetWorkspaceAdminController(nil) to fail")
	}
	if afterNil := toolNames(srv.ListTools(stdProf)); len(afterNil) != len(beforeNames) {
		t.Fatalf("failed SetWorkspaceAdminController(nil) mutated registry: got %v, want %v", afterNil, beforeNames)
	}

	// Register controller via SetWorkspaceAdminController and verify idempotency on second call.
	stub := &stubWorkspaceAdminController{}
	if err := srv.SetWorkspaceAdminController(stub); err != nil {
		t.Fatalf("SetWorkspaceAdminController: %v", err)
	}
	if err := srv.SetWorkspaceAdminController(stub); err != nil {
		t.Fatalf("second SetWorkspaceAdminController should be idempotent, got: %v", err)
	}

	// Verify WithWorkspaceAdminController option works (including nil no-op).
	srvOptNil := mcp.NewServer(nil, nil, broker, mcp.WithWorkspaceAdminController(nil))
	if errs := srvOptNil.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("WithWorkspaceAdminController(nil) ExtraToolErrors = %v", errs)
	}
	if names := toolNames(srvOptNil.ListTools(stdProf)); slices.Contains(names, "ace_settings_get") {
		t.Fatalf("WithWorkspaceAdminController(nil) unexpectedly registered admin tools: %v", names)
	}
	srvOpt := mcp.NewServer(nil, nil, broker, mcp.WithWorkspaceAdminController(stub))
	if errs := srvOpt.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("WithWorkspaceAdminController ExtraToolErrors = %v", errs)
	}
	if names := toolNames(srvOpt.ListTools(stdProf)); !slices.Contains(names, "ace_settings_get") || !slices.Contains(names, "ace_session_projects_set") {
		t.Fatalf("WithWorkspaceAdminController missing admin tools: %v", names)
	}

	// 2. All 8 tools present and lexicographically sorted in standard profile; package-level untouched.
	stdTools := srv.ListTools(stdProf)
	stdNames := toolNames(stdTools)
	if !slices.IsSorted(stdNames) {
		t.Fatalf("srv.ListTools(stdProf) not lexicographically sorted: %v", stdNames)
	}
	for _, name := range allAdminTools {
		if !slices.Contains(stdNames, name) {
			t.Fatalf("srv.ListTools(stdProf) missing %s: %v", name, stdNames)
		}
	}
	var settingsUpdateDef mcp.ToolDefinition
	var foundSettingsUpdateDef bool
	for _, def := range stdTools {
		if def.Name == "ace_settings_update" {
			settingsUpdateDef = def
			foundSettingsUpdateDef = true
			break
		}
	}
	if !foundSettingsUpdateDef {
		t.Fatal("ace_settings_update tool definition missing from standard profile")
	}
	settingsUpdateProps, _ := settingsUpdateDef.InputSchema["properties"].(map[string]any)
	for _, tc := range []struct {
		field   string
		wantMax int
	}{
		{"flow_session_retention_hours", 2160},
		{"flow_node_retention_hours", 2160},
		{"flow_node_auto_dismiss_hours", 720},
		{"session_auto_archive_hours", 8760},
	} {
		propSchema, ok := settingsUpdateProps[tc.field].(map[string]any)
		if !ok {
			t.Fatalf("ace_settings_update schema missing retention property %q: %+v", tc.field, settingsUpdateProps)
		}
		if propSchema["type"] != "integer" || propSchema["minimum"] != 0 || propSchema["maximum"] != tc.wantMax {
			t.Fatalf("ace_settings_update schema[%q] = %+v, want type=integer minimum=0 maximum=%d", tc.field, propSchema, tc.wantMax)
		}
		desc, _ := propSchema["description"].(string)
		if strings.TrimSpace(desc) == "" {
			t.Fatalf("ace_settings_update schema[%q] missing non-empty description: %+v", tc.field, propSchema)
		}
		if !strings.Contains(settingsUpdateDef.Description, tc.field) {
			t.Fatalf("ace_settings_update description missing %q: %q", tc.field, settingsUpdateDef.Description)
		}
	}
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 7 {
		t.Fatalf("package-level mcp.ListTools must remain 7 built-ins, got %d", pkgCount)
	}
	// Full daemon tool stack (7 core built-ins including ace_macro + 7 flow + 8 workspace admin = 22).
	fullSrv := mcp.NewServer(nil, nil, broker,
		mcp.WithFlowController(&stubFlowController{}),
		mcp.WithWorkspaceAdminController(stub),
	)
	fullStdNames := toolNames(fullSrv.ListTools(stdProf))
	wantFullStd := []string{
		"ace_edit",
		"ace_exec",
		"ace_fact_append",
		"ace_flow_add_nodes",
		"ace_flow_cancel",
		"ace_flow_create",
		"ace_flow_get",
		"ace_flow_list",
		"ace_flow_node_action",
		"ace_flow_wait",
		"ace_macro",
		"ace_project_config_get",
		"ace_project_config_set",
		"ace_project_delete",
		"ace_project_list",
		"ace_project_upsert",
		"ace_read",
		"ace_request_handoff",
		"ace_session_projects_set",
		"ace_settings_get",
		"ace_settings_update",
		"ace_shell",
	}
	if !slices.Equal(fullStdNames, wantFullStd) {
		t.Fatalf("full daemon standard tools (%d) = %v, want %d (%v)", len(fullStdNames), fullStdNames, len(wantFullStd), wantFullStd)
	}
	fullRONames := toolNames(fullSrv.ListTools(roStdProf))
	wantFullRO := []string{
		"ace_exec",
		"ace_fact_append",
		"ace_flow_get",
		"ace_flow_list",
		"ace_flow_wait",
		"ace_macro",
		"ace_project_config_get",
		"ace_project_list",
		"ace_read",
		"ace_request_handoff",
		"ace_settings_get",
		"ace_shell",
	}
	if !slices.Equal(fullRONames, wantFullRO) {
		t.Fatalf("full daemon read_only standard tools (%d) = %v, want %d (%v)", len(fullRONames), fullRONames, len(wantFullRO), wantFullRO)
	}
	minNames := toolNames(srv.ListTools(minProf))
	for _, name := range allAdminTools {
		if slices.Contains(minNames, name) {
			t.Fatalf("minimal preset must not expose %s: %v", name, minNames)
		}
	}

	// 3. Read-only profile only exposes the 3 read tools and blocks all 5 mutating tools.
	roNames := toolNames(srv.ListTools(roStdProf))
	if !slices.IsSorted(roNames) {
		t.Fatalf("srv.ListTools(roStdProf) not lexicographically sorted: %v", roNames)
	}
	for _, name := range readAdminTools {
		if !slices.Contains(roNames, name) {
			t.Fatalf("read_only standard profile missing %s: %v", name, roNames)
		}
	}
	for _, name := range writeAdminTools {
		if slices.Contains(roNames, name) {
			t.Fatalf("read_only standard profile must not expose %s: %v", name, roNames)
		}
	}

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

	regSession := func(sid string, prof config.ModelBehaviorProfile, mutate func(*mcp.SessionState)) {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				WorktreePath:     "/tmp/wt",
				Mode:             "act",
				EditStrategyMode: prof.EditStrategy.Mode,
			},
			Profile:     prof,
			TurnSeq:     1,
			Interactive: true,
		}
		if mutate != nil {
			mutate(st)
		}
		if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	regSession("s-ro", roStdProf, nil)
	regSession("s-ro-runtime", stdProf, func(st *mcp.SessionState) {
		st.Policy.EditStrategyMode = edit.ModeReadOnly
	})
	regSession("s-ask", stdProf, func(st *mcp.SessionState) {
		st.Policy.Mode = "ask_plan"
	})
	regSession("s-locked", stdProf, func(st *mcp.SessionState) {
		st.Policy.ConsecutiveGateFailures = 3
	})
	regSession("s-replan", stdProf, func(st *mcp.SessionState) {
		st.Policy.ReplanRequired = true
	})
	regSession("s-worker", stdProf, func(st *mcp.SessionState) {
		st.IsFlowWorker = true
	})
	regSession("s-noninteractive", stdProf, func(st *mcp.SessionState) {
		st.Interactive = false
	})
	regSession("s-min", minProf, nil)
	regSession("s-act", stdProf, nil)

	mutatingSamples := []struct {
		name string
		args map[string]any
	}{
		{"ace_settings_update", map[string]any{"theme": "tokyo-night"}},
		{"ace_project_upsert", map[string]any{"id": "proj-alpha", "root_path": "/workspace/proj-alpha"}},
		{"ace_project_delete", map[string]any{"id": "proj-alpha"}},
		{"ace_project_config_set", map[string]any{"project_id": "proj-alpha", "raw_toml": "[policy]\n"}},
		{"ace_session_projects_set", map[string]any{"linked_project_ids": []string{"proj-beta"}}},
	}

	deniedSessions := []struct {
		sid      string
		label    string
		wantText string
	}{
		{"s-ro", "EditStrategy.Mode=read_only", "disabled"},
		{"s-ro-runtime", "Policy.EditStrategyMode=read_only", policy.ErrReadOnlyMode.Error()},
		{"s-ask", "Policy.Mode=ask_plan", policy.ErrReadOnlyMode.Error()},
		{"s-locked", "Policy.ConsecutiveGateFailures=3", policy.ErrEditHardLocked.Error()},
		{"s-replan", "Policy.ReplanRequired=true", policy.ErrReplanRequired.Error()},
		{"s-worker", "IsFlowWorker=true", "workspace admin mutations are denied for flow worker sessions"},
		{"s-noninteractive", "Interactive=false", "workspace admin mutations require an interactive session"},
	}

	for _, ds := range deniedSessions {
		for _, tc := range mutatingSamples {
			r := call(ds.sid, tc.name, tc.args)
			if !r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, ds.wantText) {
				t.Fatalf("%s should reject %s with %q, got %+v", ds.label, tc.name, ds.wantText, r)
			}
		}
	}
	if r := call("s-min", "ace_settings_get", map[string]any{}); !r.IsError {
		t.Fatalf("minimal preset should reject ace_settings_get, got %+v", r)
	}
	if stub.totalMutatingCalls() != 0 || stub.getSettingsCalls.Load() != 0 {
		t.Fatalf("rejected calls caused side effects: mutating=%d getSettings=%d", stub.totalMutatingCalls(), stub.getSettingsCalls.Load())
	}

	// Read-only profile can call all 3 read tools cleanly.
	if r := call("s-ro", "ace_settings_get", map[string]any{}); r.IsError || !strings.Contains(r.Content[0].Text, `"revision":3`) {
		t.Fatalf("read_only ace_settings_get failed: %+v", r)
	}
	if r := call("s-ro", "ace_project_list", map[string]any{}); r.IsError || !strings.Contains(r.Content[0].Text, `"proj-alpha"`) {
		t.Fatalf("read_only ace_project_list failed: %+v", r)
	}
	if r := call("s-ro", "ace_project_config_get", map[string]any{"project_id": "proj-alpha"}); r.IsError || stub.lastGetConfigID != "proj-alpha" {
		t.Fatalf("read_only ace_project_config_get failed: id=%q res=%+v", stub.lastGetConfigID, r)
	}

	// 4. Positive dispatch and argument parsing for all 8 tools.
	if r := call("s-act", "ace_settings_get", map[string]any{}); r.IsError || stub.getSettingsCalls.Load() != 2 {
		t.Fatalf("ace_settings_get failed: calls=%d res=%+v", stub.getSettingsCalls.Load(), r)
	}

	// ace_settings_update: scalar pointers, concurrency ints, retention ints, feature_models override + explicit null clear, reset.
	updRes := call("s-act", "ace_settings_update", map[string]any{
		"theme":                        "tokyo-night",
		"ui_language":                  "ja",
		"agent_language":               "en",
		"default_mode":                 "ask_plan",
		"default_unattended":           true,
		"send_key":                     "ctrl_enter",
		"thinking_display":             "always_expanded",
		"font_scale":                   "comfortable",
		"code_wrap":                    true,
		"hide_flow_sessions":           false,
		"notify_browser":               true,
		"notify_sound":                 true,
		"max_warm_workers":             4,
		"light_concurrency":            6,
		"heavy_concurrency":            2,
		"flow_session_retention_hours": 48,
		"flow_node_retention_hours":    336,
		"flow_node_auto_dismiss_hours": 12,
		"session_auto_archive_hours":   720,
		"feature_models": map[string]any{
			"chat": map[string]any{
				"engine":           "engine-a",
				"model":            "model-a",
				"behavior_profile": "prof-a",
				"effort":           "high",
			},
			"architect": nil,
		},
		"reset": false,
	})
	if updRes.IsError {
		t.Fatalf("ace_settings_update failed: %+v", updRes)
	}
	gotPatch := stub.lastSettingsPatch
	if gotPatch.Theme == nil || *gotPatch.Theme != "tokyo-night" ||
		gotPatch.UILanguage == nil || *gotPatch.UILanguage != "ja" ||
		gotPatch.AgentLanguage == nil || *gotPatch.AgentLanguage != "en" ||
		gotPatch.DefaultMode == nil || *gotPatch.DefaultMode != "ask_plan" ||
		gotPatch.DefaultUnattended == nil || !*gotPatch.DefaultUnattended ||
		gotPatch.SendKey == nil || *gotPatch.SendKey != "ctrl_enter" ||
		gotPatch.ThinkingDisplay == nil || *gotPatch.ThinkingDisplay != "always_expanded" ||
		gotPatch.FontScale == nil || *gotPatch.FontScale != "comfortable" ||
		gotPatch.CodeWrap == nil || !*gotPatch.CodeWrap ||
		gotPatch.HideFlowSessions == nil || *gotPatch.HideFlowSessions ||
		gotPatch.NotifyBrowser == nil || !*gotPatch.NotifyBrowser ||
		gotPatch.NotifySound == nil || !*gotPatch.NotifySound ||
		gotPatch.MaxWarmWorkers == nil || *gotPatch.MaxWarmWorkers != 4 ||
		gotPatch.LightConcurrency == nil || *gotPatch.LightConcurrency != 6 ||
		gotPatch.HeavyConcurrency == nil || *gotPatch.HeavyConcurrency != 2 ||
		gotPatch.FlowSessionRetentionHours == nil || *gotPatch.FlowSessionRetentionHours != 48 ||
		gotPatch.FlowNodeRetentionHours == nil || *gotPatch.FlowNodeRetentionHours != 336 ||
		gotPatch.FlowNodeAutoDismissHours == nil || *gotPatch.FlowNodeAutoDismissHours != 12 ||
		gotPatch.SessionAutoArchiveHours == nil || *gotPatch.SessionAutoArchiveHours != 720 ||
		gotPatch.Reset {
		t.Fatalf("unexpected SettingsPatchRequest: %+v", gotPatch)
	}
	chatOv, hasChat := gotPatch.FeatureModels["chat"]
	archOv, hasArch := gotPatch.FeatureModels["architect"]
	if !hasChat || chatOv == nil || chatOv.Engine != "engine-a" || chatOv.Model != "model-a" || chatOv.BehaviorProfile != "prof-a" || chatOv.Effort != "high" {
		t.Fatalf("unexpected chat FeatureModelOverride: has=%v ov=%+v", hasChat, chatOv)
	}
	if !hasArch || archOv != nil {
		t.Fatalf("expected architect clear key with nil pointer, got has=%v ov=%+v", hasArch, archOv)
	}
	// Partial retention zero-reset distinguishes explicit 0 from omitted (nil) fields.
	if r := call("s-act", "ace_settings_update", map[string]any{
		"flow_session_retention_hours": 0,
		"session_auto_archive_hours":   0,
	}); r.IsError {
		t.Fatalf("ace_settings_update partial retention zero failed: %+v", r)
	}
	if stub.lastSettingsPatch.FlowSessionRetentionHours == nil || *stub.lastSettingsPatch.FlowSessionRetentionHours != 0 ||
		stub.lastSettingsPatch.SessionAutoArchiveHours == nil || *stub.lastSettingsPatch.SessionAutoArchiveHours != 0 ||
		stub.lastSettingsPatch.FlowNodeRetentionHours != nil || stub.lastSettingsPatch.FlowNodeAutoDismissHours != nil {
		t.Fatalf("unexpected partial retention zero patch: %+v", stub.lastSettingsPatch)
	}
	if r := call("s-act", "ace_settings_update", map[string]any{"reset": true}); r.IsError || !stub.lastSettingsPatch.Reset ||
		stub.lastSettingsPatch.FlowSessionRetentionHours != nil || stub.lastSettingsPatch.FlowNodeRetentionHours != nil ||
		stub.lastSettingsPatch.FlowNodeAutoDismissHours != nil || stub.lastSettingsPatch.SessionAutoArchiveHours != nil {
		t.Fatalf("ace_settings_update reset=true failed: patch=%+v res=%+v", stub.lastSettingsPatch, r)
	}

	// ace_project_list
	if r := call("s-act", "ace_project_list", map[string]any{}); r.IsError || stub.listProjectsCalls.Load() != 2 {
		t.Fatalf("ace_project_list failed: calls=%d res=%+v", stub.listProjectsCalls.Load(), r)
	}

	// ace_project_upsert: full upsert, partial upsert (nil slices), explicit empty slice clear, and missing id rejection.
	if r := call("s-act", "ace_project_upsert", map[string]any{"id": "   "}); !r.IsError || stub.upsertProjectCalls.Load() != 0 {
		t.Fatalf("blank id must be rejected with 0 calls: calls=%d res=%+v", stub.upsertProjectCalls.Load(), r)
	}
	if r := call("s-act", "ace_project_upsert", map[string]any{
		"id":                         "proj-beta",
		"monogram":                   "PB",
		"category_glyph":             "code",
		"display_name":               "Project Beta",
		"root_path":                  "/workspace/proj-beta",
		"accent_token":               "sage",
		"capability_tags":            []string{"go", "web"},
		"pinned_rank":                2,
		"default_linked_project_ids": []string{"proj-alpha"},
	}); r.IsError {
		t.Fatalf("ace_project_upsert full failed: %+v", r)
	}
	gotUp := stub.lastProjectUpsert
	if gotUp.ID != "proj-beta" || gotUp.Monogram != "PB" || gotUp.CategoryGlyph != "code" ||
		gotUp.DisplayName != "Project Beta" || gotUp.RootPath != "/workspace/proj-beta" || gotUp.AccentToken != "sage" ||
		gotUp.PinnedRank == nil || *gotUp.PinnedRank != 2 ||
		gotUp.CapabilityTags == nil || !slices.Equal(*gotUp.CapabilityTags, []string{"go", "web"}) ||
		gotUp.DefaultLinkedProjectIDs == nil || !slices.Equal(*gotUp.DefaultLinkedProjectIDs, []string{"proj-alpha"}) {
		t.Fatalf("unexpected ProjectUpsertRequest: %+v", gotUp)
	}
	if r := call("s-act", "ace_project_upsert", map[string]any{"id": "proj-beta", "display_name": "Beta Renamed"}); r.IsError {
		t.Fatalf("ace_project_upsert partial failed: %+v", r)
	}
	if stub.lastProjectUpsert.CapabilityTags != nil || stub.lastProjectUpsert.DefaultLinkedProjectIDs != nil || stub.lastProjectUpsert.PinnedRank != nil {
		t.Fatalf("omitted pointer fields should be nil on partial upsert: %+v", stub.lastProjectUpsert)
	}
	if r := call("s-act", "ace_project_upsert", map[string]any{
		"id":                         "proj-beta",
		"capability_tags":            []string{},
		"default_linked_project_ids": []string{},
	}); r.IsError {
		t.Fatalf("ace_project_upsert explicit clear failed: %+v", r)
	}
	if stub.lastProjectUpsert.CapabilityTags == nil || len(*stub.lastProjectUpsert.CapabilityTags) != 0 ||
		stub.lastProjectUpsert.DefaultLinkedProjectIDs == nil || len(*stub.lastProjectUpsert.DefaultLinkedProjectIDs) != 0 {
		t.Fatalf("expected non-nil empty slices on explicit clear, got %+v", stub.lastProjectUpsert)
	}

	// ace_project_delete
	if r := call("s-act", "ace_project_delete", map[string]any{"id": ""}); !r.IsError || stub.deleteProjectCalls.Load() != 0 {
		t.Fatalf("blank delete id must be rejected with 0 calls: calls=%d res=%+v", stub.deleteProjectCalls.Load(), r)
	}
	if r := call("s-act", "ace_project_delete", map[string]any{"id": "proj-beta"}); r.IsError || stub.lastDeleteID != "proj-beta" {
		t.Fatalf("ace_project_delete failed: id=%q res=%+v", stub.lastDeleteID, r)
	}

	// ace_project_config_get
	if r := call("s-act", "ace_project_config_get", map[string]any{"project_id": ""}); !r.IsError || stub.getProjectConfigCalls.Load() != 1 {
		t.Fatalf("blank project_id must be rejected with no extra calls: calls=%d res=%+v", stub.getProjectConfigCalls.Load(), r)
	}
	if r := call("s-act", "ace_project_config_get", map[string]any{"project_id": "proj-alpha"}); r.IsError || stub.lastGetConfigID != "proj-alpha" {
		t.Fatalf("ace_project_config_get failed: id=%q res=%+v", stub.lastGetConfigID, r)
	}

	// ace_project_config_set: rejects neither / both / unknown field; accepts raw_toml and structured config.
	if r := call("s-act", "ace_project_config_set", map[string]any{"project_id": "proj-alpha"}); !r.IsError {
		t.Fatalf("expected error when neither raw_toml nor config is set: %+v", r)
	}
	if r := call("s-act", "ace_project_config_set", map[string]any{
		"project_id": "proj-alpha",
		"raw_toml":   "[policy]\n",
		"config":     map[string]any{},
	}); !r.IsError {
		t.Fatalf("expected error when both raw_toml and config are set: %+v", r)
	}
	if r := call("s-act", "ace_project_config_set", map[string]any{
		"project_id": "proj-alpha",
		"config":     map[string]any{"unknown_section": true},
	}); !r.IsError {
		t.Fatalf("expected error on unknown config field: %+v", r)
	}
	if stub.setProjectConfigCalls.Load() != 0 {
		t.Fatalf("invalid ace_project_config_set calls caused side effects: %d", stub.setProjectConfigCalls.Load())
	}

	if r := call("s-act", "ace_project_config_set", map[string]any{
		"project_id": "proj-alpha",
		"raw_toml":   "[policy]\nmax_subsystems_per_wave = 3\n",
	}); r.IsError {
		t.Fatalf("ace_project_config_set raw_toml failed: %+v", r)
	}
	if stub.lastSetConfig.ProjectID != "proj-alpha" || stub.lastSetConfig.RawTOML == nil ||
		*stub.lastSetConfig.RawTOML != "[policy]\nmax_subsystems_per_wave = 3\n" || stub.lastSetConfig.Config != nil {
		t.Fatalf("unexpected raw_toml SetProjectConfig req: %+v", stub.lastSetConfig)
	}

	if r := call("s-act", "ace_project_config_set", map[string]any{
		"project_id": "proj-alpha",
		"config": map[string]any{
			"policy": map[string]any{
				"max_subsystems_per_wave": 2,
				"reproduce_before_fix":    true,
				"sensitive_globs":         []string{"secrets/**"},
			},
			"subsystem_globs": map[string]any{
				"mcp": []string{"internal/mcp/**"},
			},
			"gates": []map[string]any{
				{"name": "unit", "cmd": "go test ./...", "backend": "local", "lock_class": "light"},
			},
			"visual_checks": []map[string]any{
				{
					"name":                 "home",
					"capture_kind":         "playwright",
					"backend":              "local",
					"lock_class":           "light",
					"target":               "http://127.0.0.1:8080",
					"trigger_globs":        []string{"web/**"},
					"viewports":            []string{"1280x720"},
					"presentation_mode":    "before_after",
					"baseline_policy":      "none",
					"max_pixel_diff_ratio": 0.02,
					"on_infra_error":       "block_no_strike",
					"dom_invariants": map[string]any{
						"no_horizontal_overflow":  true,
						"min_touch_target_px":     44,
						"min_inline_control_px":   24,
						"check_clipped_zero_size": true,
						"osk_no_occlusion":        true,
						"min_wcag_contrast":       4.5,
					},
					"vlm_self_inspect":     true,
					"max_vlm_images":       3,
					"vlm_max_dimension_px": 1024,
				},
			},
			"post_apply_probes": []map[string]any{
				{
					"name":            "health",
					"pre_capture_cmd": "true",
					"apply_cmd":       "true",
					"probe_cmd":       "true",
					"rollback_cmd":    "true",
					"timeout_sec":     15,
				},
			},
		},
	}); r.IsError {
		t.Fatalf("ace_project_config_set structured config failed: %+v", r)
	}
	gotCfg := stub.lastSetConfig.Config
	if stub.lastSetConfig.RawTOML != nil || gotCfg == nil ||
		gotCfg.Policy.MaxSubsystemsPerWave != 2 || !gotCfg.Policy.ReproduceBeforeFix ||
		!slices.Equal(gotCfg.Policy.SensitiveGlobs, []string{"secrets/**"}) ||
		!slices.Equal(gotCfg.SubsystemGlobs["mcp"], []string{"internal/mcp/**"}) ||
		len(gotCfg.Gates) != 1 || gotCfg.Gates[0].Name != "unit" || gotCfg.Gates[0].LockClass != "light" ||
		len(gotCfg.VisualChecks) != 1 || gotCfg.VisualChecks[0].DOMInvariants.MinTouchTargetPx != 44 || gotCfg.VisualChecks[0].DOMInvariants.MinWCAGContrast != 4.5 ||
		len(gotCfg.PostApplyProbes) != 1 || gotCfg.PostApplyProbes[0].TimeoutSec != 15 {
		t.Fatalf("unexpected structured ProjectRepoConfig: %+v", gotCfg)
	}

	// ace_session_projects_set: empty args and foreign session_id rejected with 0 calls;
	// CallerSessionID preserved; default & self session_id; HasPrimary / HasLinked.
	if r := call("s-act", "ace_session_projects_set", map[string]any{}); !r.IsError || stub.setSessionProjectsCalls.Load() != 0 {
		t.Fatalf("empty ace_session_projects_set should be rejected with 0 calls: calls=%d res=%+v", stub.setSessionProjectsCalls.Load(), r)
	}
	if r := call("s-act", "ace_session_projects_set", map[string]any{
		"session_id":         "other-session",
		"primary_project_id": "proj-alpha",
		"linked_project_ids": []string{"proj-beta"},
	}); !r.IsError || len(r.Content) == 0 || r.Content[0].Text != "ace_session_projects_set: cannot modify another session's projects" || stub.setSessionProjectsCalls.Load() != 0 {
		t.Fatalf("foreign session_id must be rejected with 0 calls: calls=%d res=%+v", stub.setSessionProjectsCalls.Load(), r)
	}
	if r := call("s-act", "ace_session_projects_set", map[string]any{
		"linked_project_ids": []string{"proj-alpha", "proj-beta"},
	}); r.IsError {
		t.Fatalf("ace_session_projects_set linked-only failed: %+v", r)
	}
	gotSP := stub.lastSessionProject
	if gotSP.CallerSessionID != "s-act" || gotSP.TargetSessionID != "s-act" ||
		gotSP.HasPrimary || gotSP.PrimaryProjectID != nil ||
		!gotSP.HasLinked || !slices.Equal(gotSP.LinkedProjectIDs, []string{"proj-alpha", "proj-beta"}) {
		t.Fatalf("unexpected linked-only SessionProjectsSetRequest: %+v", gotSP)
	}

	if r := call("s-act", "ace_session_projects_set", map[string]any{
		"session_id":         "s-act",
		"primary_project_id": "proj-alpha",
		"linked_project_ids": []string{},
	}); r.IsError {
		t.Fatalf("ace_session_projects_set explicit self session_id failed: %+v", r)
	}
	gotSP = stub.lastSessionProject
	if gotSP.CallerSessionID != "s-act" || gotSP.TargetSessionID != "s-act" ||
		!gotSP.HasPrimary || gotSP.PrimaryProjectID == nil || *gotSP.PrimaryProjectID != "proj-alpha" ||
		!gotSP.HasLinked || len(gotSP.LinkedProjectIDs) != 0 {
		t.Fatalf("unexpected explicit-self SessionProjectsSetRequest: %+v", gotSP)
	}

	if r := call("s-act", "ace_session_projects_set", map[string]any{
		"primary_project_id": nil,
	}); r.IsError {
		t.Fatalf("ace_session_projects_set explicit null primary failed: %+v", r)
	}
	gotSP = stub.lastSessionProject
	if gotSP.CallerSessionID != "s-act" || gotSP.TargetSessionID != "s-act" ||
		!gotSP.HasPrimary || gotSP.PrimaryProjectID != nil || gotSP.HasLinked {
		t.Fatalf("unexpected null-primary SessionProjectsSetRequest: %+v", gotSP)
	}

	// 5. Controller errors surface cleanly with IsError=true across all 8 tools.
	stub.setErr(errors.New("simulated controller failure"))
	errCases := []struct {
		name string
		args map[string]any
	}{
		{"ace_settings_get", map[string]any{}},
		{"ace_settings_update", map[string]any{"theme": "gruvbox-dark"}},
		{"ace_project_list", map[string]any{}},
		{"ace_project_upsert", map[string]any{"id": "proj-alpha"}},
		{"ace_project_delete", map[string]any{"id": "proj-alpha"}},
		{"ace_project_config_get", map[string]any{"project_id": "proj-alpha"}},
		{"ace_project_config_set", map[string]any{"project_id": "proj-alpha", "raw_toml": "[policy]\n"}},
		{"ace_session_projects_set", map[string]any{"linked_project_ids": []string{"proj-alpha"}}},
	}
	for _, tc := range errCases {
		r := call("s-act", tc.name, tc.args)
		if !r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, "simulated controller failure") {
			t.Fatalf("expected controller error for %s, got %+v", tc.name, r)
		}
	}
}
