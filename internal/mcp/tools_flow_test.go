package mcp_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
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
	waitStatus    string
	listRunsErr   error
	getRunErr     error
	addNodesErr   error
	addNodesResp  *mcp.FlowRunInfo
}

func (f *stubFlowController) CreateAndStart(_ context.Context, req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	f.createCalls.Add(1)
	f.lastCreate = req
	f.activeRun = "run-stub-1"
	var orig *string
	if sid := strings.TrimSpace(req.OriginSessionID); sid != "" {
		orig = &sid
	}
	f.runInfo = mcp.FlowRunInfo{
		ID:              "run-stub-1",
		OriginSessionID: orig,
		Title:           req.Title,
		CurrentWave:     1,
		TotalWaves:      len(req.Nodes),
		Status:          "running",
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
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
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
	if f.getRunErr != nil {
		return mcp.FlowRunInfo{}, f.getRunErr
	}
	out := f.runInfo
	out.ID = runID
	return out, nil
}

func (f *stubFlowController) WaitRun(_ context.Context, runID string, timeout time.Duration, _ bool) (mcp.FlowRunInfo, error) {
	f.lastWaitDur = timeout
	out := f.runInfo
	out.ID = runID
	if f.waitStatus != "" {
		out.Status = f.waitStatus
	} else {
		out.Status = "completed"
	}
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

	// 1. Preset & read_only gating (and package-level ListTools remains isolated at 8 built-ins including ace_search).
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
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 8 {
		t.Fatalf("package-level mcp.ListTools must remain 8 built-ins, got %d", pkgCount)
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

func TestFlowMCPNodeActionSkipValidationAndWaitHint(t *testing.T) {
	origAct := "s-act"
	fc := &stubFlowController{
		activeRun: "run-skip-1",
		runInfo: mcp.FlowRunInfo{
			OriginSessionID: &origAct,
			Title:           "Skip validation",
			Status:          "running",
			Nodes: []mcp.FlowNodeInfo{
				{ID: "exec-run", WaveIndex: 1, Kind: "exec", Title: "Running exec", Status: "running"},
				{ID: "agent-fail", WaveIndex: 1, Kind: "agent", Title: "Failed agent", Status: "failed"},
			},
		},
	}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithFlowController(fc))
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	proj := "demo-proj"
	if err := srv.RegisterSession("s-act", "tok-s-act", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "s-act",
			PrimaryProjectID: &proj,
			WorktreePath:     "/tmp/wt",
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// (a) skip without reason or with a whitespace-only reason is rejected with zero NodeAction calls.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"missing_reason", map[string]any{"run_id": "run-skip-1", "node_id": "agent-fail", "action": "skip"}},
		{"blank_reason", map[string]any{"run_id": "run-skip-1", "node_id": "agent-fail", "action": "skip", "reason": " \t\n "}},
	} {
		res := callMCPToolRPC(t, srv, "s-act", "ace_flow_node_action", tc.args)
		if !res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "reason is required for skip") {
			t.Fatalf("%s: expected reason validation error, got %+v", tc.name, res)
		}
	}
	if fc.actionCalls.Load() != 0 {
		t.Fatalf("rejected skip calls invoked NodeAction %d times, want 0", fc.actionCalls.Load())
	}

	// (b) skip on a running exec node is rejected with an actionable ace_flow_wait error and zero NodeAction calls.
	runSkip := callMCPToolRPC(t, srv, "s-act", "ace_flow_node_action", map[string]any{
		"run_id":  "run-skip-1",
		"node_id": "exec-run",
		"action":  "skip",
		"reason":  "trying to skip running exec",
	})
	if !runSkip.IsError || len(runSkip.Content) == 0 ||
		!strings.Contains(runSkip.Content[0].Text, "cannot skip running exec node exec-run") ||
		!strings.Contains(runSkip.Content[0].Text, "ace_flow_wait") {
		t.Fatalf("skip running exec node: expected actionable ace_flow_wait error, got %+v", runSkip)
	}
	if fc.actionCalls.Load() != 0 {
		t.Fatalf("skip running exec node invoked NodeAction %d times, want 0", fc.actionCalls.Load())
	}

	// Positive: skipping a failed agent node forwards the trimmed reason to NodeAction.
	okSkip := callMCPToolRPC(t, srv, "s-act", "ace_flow_node_action", map[string]any{
		"run_id":  "run-skip-1",
		"node_id": "agent-fail",
		"action":  "skip",
		"reason":  "  superseded by retry  ",
	})
	if okSkip.IsError {
		t.Fatalf("positive skip failed: %s", okSkip.Content[0].Text)
	}
	if fc.actionCalls.Load() != 1 || fc.lastAction.RunID != "run-skip-1" || fc.lastAction.NodeID != "agent-fail" ||
		fc.lastAction.Action != "skip" || fc.lastAction.Reason != "superseded by retry" {
		t.Fatalf("unexpected NodeAction request: calls=%d last=%+v", fc.actionCalls.Load(), fc.lastAction)
	}

	// (c) ace_flow_wait annotates active runs (running/queued) and omits the fields for terminal runs.
	for _, active := range []string{"running", "queued"} {
		fc.waitStatus = active
		wRes := callMCPToolRPC(t, srv, "s-act", "ace_flow_wait", map[string]any{"run_id": "run-skip-1", "timeout_sec": 5})
		if wRes.IsError || fc.lastWaitDur != 5*time.Second {
			t.Fatalf("ace_flow_wait(%s) failed: dur=%s res=%+v", active, fc.lastWaitDur, wRes)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(wRes.Content[0].Text), &fields); err != nil {
			t.Fatalf("decode active wait fields(%s): %v", active, err)
		}
		var info mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(wRes.Content[0].Text), &info); err != nil {
			t.Fatalf("decode active wait info(%s): %v", active, err)
		}
		if _, ok := fields["wait_elapsed"]; !ok {
			t.Fatalf("active wait(%s) missing wait_elapsed: %s", active, wRes.Content[0].Text)
		}
		if _, ok := fields["still_running"]; !ok {
			t.Fatalf("active wait(%s) missing still_running: %s", active, wRes.Content[0].Text)
		}
		if _, ok := fields["hint"]; !ok {
			t.Fatalf("active wait(%s) missing hint: %s", active, wRes.Content[0].Text)
		}
		if !info.WaitElapsed || !info.StillRunning || info.Status != active || !strings.Contains(info.Hint, "ace_flow_wait") {
			t.Fatalf("active wait(%s) annotation = %+v, want wait_elapsed/still_running/ace_flow_wait hint", active, info)
		}
	}
	fc.waitStatus = ""
	termRes := callMCPToolRPC(t, srv, "s-act", "ace_flow_wait", map[string]any{"run_id": "run-skip-1", "timeout_sec": 5})
	if termRes.IsError {
		t.Fatalf("terminal ace_flow_wait failed: %s", termRes.Content[0].Text)
	}
	var termFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(termRes.Content[0].Text), &termFields); err != nil {
		t.Fatalf("decode terminal wait fields: %v", err)
	}
	var termInfo mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(termRes.Content[0].Text), &termInfo); err != nil {
		t.Fatalf("decode terminal wait info: %v", err)
	}
	for _, key := range []string{"wait_elapsed", "still_running", "hint"} {
		if _, ok := termFields[key]; ok {
			t.Fatalf("terminal wait must omit %q, got %s", key, termRes.Content[0].Text)
		}
	}
	if termInfo.Status != "completed" || termInfo.WaitElapsed || termInfo.StillRunning || termInfo.Hint != "" {
		t.Fatalf("unexpected terminal wait info: %+v", termInfo)
	}
}

func TestFlowMCPAddNodesGuardsAndRoundTrip(t *testing.T) {
	origAct := "s-act"
	fc := &stubFlowController{
		activeRun: "run-active-1",
		runInfo:   mcp.FlowRunInfo{OriginSessionID: &origAct},
	}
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
	fc.addNodesErr = nil

	// Finding 2 & 12: resolveFlowRunIDForMutation fails closed on ListRuns/GetRun errors
	// and cross-session OriginSessionID ownership mismatches across all mutating flow tools.
	addBefore := fc.addNodesCalls.Load()
	actBefore := fc.actionCalls.Load()
	canBefore := fc.cancelCalls.Load()

	// 1) ListRuns error with omitted run_id must NOT fall back to ActiveRunForSession.
	fc.listRunsErr = errors.New("db list_runs unavailable")
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"ace_flow_add_nodes", validArgs},
		{"ace_flow_node_action", map[string]any{"node_id": "n-agent", "action": "ack"}},
		{"ace_flow_cancel", map[string]any{}},
	} {
		res := call("s-act", tc.tool, tc.args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, "db list_runs unavailable") {
			t.Fatalf("%s with ListRuns error must fail closed: %+v", tc.tool, res)
		}
	}
	fc.listRunsErr = nil

	// 2) GetRun error on explicit run_id (and omitted run_id on add_nodes) must fail closed.
	fc.getRunErr = errors.New("db get_run unavailable")
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"ace_flow_add_nodes", map[string]any{"run_id": "run-explicit-9", "nodes": validArgs["nodes"]}},
		{"ace_flow_add_nodes", validArgs},
		{"ace_flow_node_action", map[string]any{"run_id": "run-explicit-9", "node_id": "n-agent", "action": "ack"}},
		{"ace_flow_cancel", map[string]any{"run_id": "run-explicit-9"}},
	} {
		res := call("s-act", tc.tool, tc.args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, "db get_run unavailable") {
			t.Fatalf("%s with GetRun error must fail closed: %+v", tc.tool, res)
		}
	}
	fc.getRunErr = nil

	// 3) Explicit run_id owned by another session, nil OriginSessionID, or empty
	// OriginSessionID must be denied fail-closed by policy (Finding 5; S9: 0 mutations).
	otherOwner := "s-other-owner"
	emptyOwner := "   "
	for _, ownerCase := range []struct {
		label string
		orig  *string
	}{
		{"cross_session", &otherOwner},
		{"nil_origin", nil},
		{"empty_origin", &emptyOwner},
	} {
		fc.runInfo.OriginSessionID = ownerCase.orig
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"ace_flow_add_nodes", map[string]any{"run_id": "run-other-1", "nodes": validArgs["nodes"]}},
			{"ace_flow_node_action", map[string]any{"run_id": "run-other-1", "node_id": "n-agent", "action": "ack"}},
			{"ace_flow_cancel", map[string]any{"run_id": "run-other-1"}},
		} {
			res := call("s-act", tc.tool, tc.args)
			if !res.IsError || !strings.Contains(res.Content[0].Text, "run_id denied by policy: flow run does not belong to this session") {
				t.Fatalf("%s (%s) must be denied fail-closed: %+v", tc.tool, ownerCase.label, res)
			}
		}
	}
	fc.runInfo.OriginSessionID = &origAct
	if fc.addNodesCalls.Load() != addBefore || fc.actionCalls.Load() != actBefore || fc.cancelCalls.Load() != canBefore {
		t.Fatalf("fail-closed mutation rejections had side effects: add=%d->%d act=%d->%d cancel=%d->%d",
			addBefore, fc.addNodesCalls.Load(), actBefore, fc.actionCalls.Load(), canBefore, fc.cancelCalls.Load())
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
		{"archived_session_retention_hours", 8760},
		{"swarm_retention_hours", 2160},
		{"swarm_max_retained_runs", 500},
		{"blob_gc_grace_hours", 2160},
		{"checkpoint_retention_hours", 2160},
		{"cache_retention_hours", 2160},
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
	facSchema, ok := settingsUpdateProps["full_auto_consolidate"].(map[string]any)
	if !ok {
		t.Fatalf("ace_settings_update schema missing full_auto_consolidate property: %+v", settingsUpdateProps)
	}
	if facSchema["type"] != "boolean" {
		t.Fatalf("ace_settings_update schema[full_auto_consolidate] = %+v, want type=boolean", facSchema)
	}
	if desc, _ := facSchema["description"].(string); strings.TrimSpace(desc) == "" {
		t.Fatalf("ace_settings_update schema[full_auto_consolidate] missing non-empty description: %+v", facSchema)
	}
	if !strings.Contains(settingsUpdateDef.Description, "full_auto_consolidate") {
		t.Fatalf("ace_settings_update description missing full_auto_consolidate: %q", settingsUpdateDef.Description)
	}
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 8 {
		t.Fatalf("package-level mcp.ListTools must remain 8 built-ins, got %d", pkgCount)
	}
	// Full daemon tool stack (8 core built-ins including ace_macro + 7 flow + 8 workspace admin = 23).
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
		"ace_search",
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
		"ace_search",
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
			wantText := ds.wantText
			if ds.sid == "s-worker" && tc.name == "ace_session_projects_set" {
				wantText = `tool "ace_session_projects_set" is disabled for flow worker`
			}
			r := call(ds.sid, tc.name, tc.args)
			if !r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, wantText) {
				t.Fatalf("%s should reject %s with %q, got %+v", ds.label, tc.name, wantText, r)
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
		"theme":                            "tokyo-night",
		"ui_language":                      "ja",
		"agent_language":                   "en",
		"default_mode":                     "ask_plan",
		"default_unattended":               true,
		"send_key":                         "ctrl_enter",
		"thinking_display":                 "always_expanded",
		"font_scale":                       "comfortable",
		"code_wrap":                        true,
		"hide_flow_sessions":               false,
		"notify_browser":                   true,
		"notify_sound":                     true,
		"max_warm_workers":                 4,
		"light_concurrency":                6,
		"heavy_concurrency":                2,
		"flow_session_retention_hours":     48,
		"flow_node_retention_hours":        336,
		"flow_node_auto_dismiss_hours":     12,
		"session_auto_archive_hours":       720,
		"archived_session_retention_hours": 1440,
		"swarm_retention_hours":            72,
		"swarm_max_retained_runs":          25,
		"blob_gc_grace_hours":              96,
		"checkpoint_retention_hours":       120,
		"cache_retention_hours":            36,
		"full_auto_consolidate":            true,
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
		gotPatch.FullAutoConsolidate == nil || !*gotPatch.FullAutoConsolidate ||
		gotPatch.ArchivedSessionRetentionHours == nil || *gotPatch.ArchivedSessionRetentionHours != 1440 ||
		gotPatch.SwarmRetentionHours == nil || *gotPatch.SwarmRetentionHours != 72 ||
		gotPatch.SwarmMaxRetainedRuns == nil || *gotPatch.SwarmMaxRetainedRuns != 25 ||
		gotPatch.BlobGCGraceHours == nil || *gotPatch.BlobGCGraceHours != 96 ||
		gotPatch.CheckpointRetentionHours == nil || *gotPatch.CheckpointRetentionHours != 120 ||
		gotPatch.CacheRetentionHours == nil || *gotPatch.CacheRetentionHours != 36 ||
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
		"swarm_max_retained_runs":      0,
	}); r.IsError {
		t.Fatalf("ace_settings_update partial retention zero failed: %+v", r)
	}
	if stub.lastSettingsPatch.FlowSessionRetentionHours == nil || *stub.lastSettingsPatch.FlowSessionRetentionHours != 0 ||
		stub.lastSettingsPatch.SessionAutoArchiveHours == nil || *stub.lastSettingsPatch.SessionAutoArchiveHours != 0 ||
		stub.lastSettingsPatch.SwarmMaxRetainedRuns == nil || *stub.lastSettingsPatch.SwarmMaxRetainedRuns != 0 ||
		stub.lastSettingsPatch.SwarmRetentionHours != nil ||
		stub.lastSettingsPatch.FlowNodeRetentionHours != nil || stub.lastSettingsPatch.FlowNodeAutoDismissHours != nil {
		t.Fatalf("unexpected partial retention zero patch: %+v", stub.lastSettingsPatch)
	}
	if r := call("s-act", "ace_settings_update", map[string]any{"full_auto_consolidate": true}); r.IsError {
		t.Fatalf("ace_settings_update full_auto_consolidate failed: %+v", r)
	}
	if stub.lastSettingsPatch.FullAutoConsolidate == nil || !*stub.lastSettingsPatch.FullAutoConsolidate ||
		stub.lastSettingsPatch.AutoAdjudicate != nil || stub.lastSettingsPatch.AutoMacroSynthesis != nil {
		t.Fatalf("unexpected full_auto_consolidate-only patch: %+v", stub.lastSettingsPatch)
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

type stubSwarmController struct {
	mu sync.Mutex

	startCalls     atomic.Int64
	waitCalls      atomic.Int64
	getCalls       atomic.Int64
	listCalls      atomic.Int64
	controlCalls   atomic.Int64
	postCalls      atomic.Int64
	readBoardCalls atomic.Int64

	lastStart              mcp.SwarmStartRequest
	lastWaitRunID          string
	lastWaitTimeout        time.Duration
	lastGetRunID           string
	lastGetIncludeEntries  bool
	lastGetSinceSeq        int64
	lastGetLimit           int
	lastListActiveOnly     bool
	lastListOriginSession  string
	lastListLimit          int
	lastControl            mcp.SwarmControlRequest
	lastPostSessionID      string
	lastPostEntry          mcp.SwarmEntryInput
	lastReadBoardSessionID string
	lastReadBoardSinceSeq  int64
	lastReadBoardLimit     int

	startResp    *mcp.SwarmRunInfo
	waitResp     *mcp.SwarmRunInfo
	waitBlankID  bool
	getResp      *mcp.SwarmRunInfo
	listResp     []mcp.SwarmRunSummary
	controlResp  *mcp.SwarmRunInfo
	postResp     *mcp.SwarmBoardEntry
	boardEntries []mcp.SwarmBoardEntry
	boardNextSeq int64
	err          error
}

func (s *stubSwarmController) totalCalls() int64 {
	return s.startCalls.Load() +
		s.waitCalls.Load() +
		s.getCalls.Load() +
		s.listCalls.Load() +
		s.controlCalls.Load() +
		s.postCalls.Load() +
		s.readBoardCalls.Load()
}

func (s *stubSwarmController) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *stubSwarmController) StartRun(_ context.Context, req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	s.startCalls.Add(1)
	s.mu.Lock()
	s.lastStart = req
	resp := s.startResp
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	if resp != nil {
		return *resp, nil
	}
	return mcp.SwarmRunInfo{
		ID:            "swarm-stub-1",
		Kind:          req.Kind,
		Preset:        req.Preset,
		IsolationMode: req.IsolationMode,
		Title:         req.Title,
		Goal:          req.Goal,
		WorktreePath:  req.WorktreePath,
		DiffRef:       req.DiffRef,
		Status:        "running",
		Members:       []mcp.SwarmMemberInfo{},
	}, nil
}

func (s *stubSwarmController) WaitRun(_ context.Context, runID string, timeout time.Duration) (mcp.SwarmRunInfo, error) {
	s.waitCalls.Add(1)
	s.mu.Lock()
	s.lastWaitRunID = runID
	s.lastWaitTimeout = timeout
	resp := s.waitResp
	blankID := s.waitBlankID
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	if resp != nil {
		out := *resp
		if !blankID {
			out.ID = runID
		}
		return out, nil
	}
	return mcp.SwarmRunInfo{
		ID:      runID,
		Status:  "completed",
		Members: []mcp.SwarmMemberInfo{},
	}, nil
}

func (s *stubSwarmController) GetRun(_ context.Context, runID string, includeEntries bool, sinceSeq int64, limit int) (mcp.SwarmRunInfo, error) {
	s.getCalls.Add(1)
	s.mu.Lock()
	s.lastGetRunID = runID
	s.lastGetIncludeEntries = includeEntries
	s.lastGetSinceSeq = sinceSeq
	s.lastGetLimit = limit
	resp := s.getResp
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	if resp != nil {
		out := *resp
		out.ID = runID
		return out, nil
	}
	return mcp.SwarmRunInfo{
		ID:      runID,
		Status:  "running",
		Members: []mcp.SwarmMemberInfo{},
	}, nil
}

func (s *stubSwarmController) ListRuns(_ context.Context, activeOnly bool, originSessionID string, limit int) ([]mcp.SwarmRunSummary, error) {
	s.listCalls.Add(1)
	s.mu.Lock()
	s.lastListActiveOnly = activeOnly
	s.lastListOriginSession = originSessionID
	s.lastListLimit = limit
	resp := s.listResp
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return []mcp.SwarmRunSummary{{
		ID:            "swarm-stub-1",
		Kind:          "review",
		IsolationMode: "blind",
		Title:         "Stub Swarm",
		Status:        "running",
		MemberCount:   3,
		DoneCount:     1,
	}}, nil
}

func (s *stubSwarmController) ControlRun(_ context.Context, req mcp.SwarmControlRequest) (mcp.SwarmRunInfo, error) {
	s.controlCalls.Add(1)
	s.mu.Lock()
	s.lastControl = req
	resp := s.controlResp
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	if resp != nil {
		out := *resp
		out.ID = req.RunID
		return out, nil
	}
	status := "running"
	if req.Action == "cancel" {
		status = "cancelled"
	}
	return mcp.SwarmRunInfo{
		ID:      req.RunID,
		Status:  status,
		Members: []mcp.SwarmMemberInfo{},
	}, nil
}

func (s *stubSwarmController) PostEntry(_ context.Context, sessionID string, entry mcp.SwarmEntryInput) (mcp.SwarmBoardEntry, error) {
	s.postCalls.Add(1)
	s.mu.Lock()
	s.lastPostSessionID = sessionID
	s.lastPostEntry = entry
	resp := s.postResp
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return mcp.SwarmBoardEntry{}, err
	}
	if resp != nil {
		return *resp, nil
	}
	return mcp.SwarmBoardEntry{
		Seq:             1,
		RunID:           "swarm-stub-1",
		MemberID:        "member-1",
		EntryKind:       entry.EntryKind,
		Severity:        entry.Severity,
		Category:        entry.Category,
		FilePath:        entry.FilePath,
		LineStart:       entry.LineStart,
		LineEnd:         entry.LineEnd,
		Symbol:          entry.Symbol,
		Title:           entry.Title,
		Detail:          entry.Detail,
		EvidenceSnippet: entry.EvidenceSnippet,
		SuggestedFix:    entry.SuggestedFix,
		Confidence:      entry.Confidence,
		CreatedAt:       1700002000,
	}, nil
}

func (s *stubSwarmController) ReadBoard(_ context.Context, sessionID string, sinceSeq int64, limit int) ([]mcp.SwarmBoardEntry, int64, error) {
	s.readBoardCalls.Add(1)
	s.mu.Lock()
	s.lastReadBoardSessionID = sessionID
	s.lastReadBoardSinceSeq = sinceSeq
	s.lastReadBoardLimit = limit
	entries := s.boardEntries
	nextSeq := s.boardNextSeq
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	return entries, nextSeq, nil
}

func callMCPToolRPC(t *testing.T, srv *mcp.Server, sid, name string, args any) mcp.CallToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args for %s: %v", name, err)
	}
	params, err := json.Marshal(map[string]any{
		"name":      name,
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		t.Fatalf("marshal params for %s: %v", name, err)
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
		t.Fatalf("unexpected result type %T for %s", resp.Result, name)
	}
	return res
}

func listMCPToolNamesRPC(t *testing.T, srv *mcp.Server, sid string) []string {
	t.Helper()
	resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if resp.Error != nil {
		t.Fatalf("unexpected tools/list RPC error for %s: %+v", sid, resp.Error)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result type %T", resp.Result)
	}
	defs, ok := resMap["tools"].([]mcp.ToolDefinition)
	if !ok {
		t.Fatalf("unexpected tools/list tools field type %T", resMap["tools"])
	}
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}

func makeSwarmLenses(n int) []map[string]any {
	lenses := make([]map[string]any, n)
	for i := range n {
		lenses[i] = map[string]any{
			"id":           fmt.Sprintf("lens-%d", i+1),
			"title":        fmt.Sprintf("Lens %d", i+1),
			"prompt_focus": fmt.Sprintf("focus %d", i+1),
		}
	}
	return lenses
}

func TestSwarmMCPVisibilityAndWiring(t *testing.T) {
	parentSwarmTools := []string{
		"ace_swarm_control",
		"ace_swarm_get",
		"ace_swarm_list",
		"ace_swarm_start",
		"ace_swarm_wait",
	}
	workerOnlySwarmTools := []string{
		"ace_swarm_board",
		"ace_swarm_post",
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	toolNames := func(defs []mcp.ToolDefinition) []string {
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = d.Name
		}
		return out
	}

	broker := policy.NewBroker(&config.DaemonConfig{})
	sc := &stubSwarmController{}
	fc := &stubFlowController{}

	// Wiring checks: nil rejection, idempotent SetSwarmController, WithSwarmController(nil), package-level untouched.
	baseSrv := mcp.NewServer(nil, nil, broker)
	if err := baseSrv.SetSwarmController(nil); err == nil {
		t.Fatal("expected SetSwarmController(nil) to fail")
	}
	if err := baseSrv.SetSwarmController(sc); err != nil {
		t.Fatalf("SetSwarmController: %v", err)
	}
	if err := baseSrv.SetSwarmController(sc); err != nil {
		t.Fatalf("second SetSwarmController should be idempotent, got: %v", err)
	}
	nilOptSrv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(nil))
	if errs := nilOptSrv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("WithSwarmController(nil) ExtraToolErrors = %v", errs)
	}
	if names := toolNames(nilOptSrv.ListTools(stdProf)); slices.Contains(names, "ace_swarm_start") {
		t.Fatalf("WithSwarmController(nil) unexpectedly registered swarm tools: %v", names)
	}
	if pkgCount := len(mcp.ListTools(stdProf)); pkgCount != 8 {
		t.Fatalf("package-level mcp.ListTools must remain 8 built-ins, got %d", pkgCount)
	}

	srv := mcp.NewServer(nil, nil, broker,
		mcp.WithFlowController(fc),
		mcp.WithSwarmController(sc),
	)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	if minNames := toolNames(srv.ListTools(minProf)); slices.Contains(minNames, "ace_swarm_start") || slices.Contains(minNames, "ace_swarm_list") {
		t.Fatalf("minimal preset must hide parent swarm tools, got %v", minNames)
	}

	wt := t.TempDir()
	proj := "demo-proj"
	reg := func(sid string, mutate func(*mcp.SessionState)) {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &proj,
				WorktreePath:     wt,
				Mode:             "act",
				EditStrategyMode: edit.ModeFuzzy4Stage,
			},
			Profile:     stdProf,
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

	reg("s-parent-ask", func(st *mcp.SessionState) {
		st.Policy.Mode = "ask_plan"
	})
	reg("s-parent-act", nil)
	reg("s-flow-worker", func(st *mcp.SessionState) {
		st.IsFlowWorker = true
		st.Interactive = false
	})
	reg("s-swarm-blind", func(st *mcp.SessionState) {
		st.IsSwarmWorker = true
		st.SwarmIsolationMode = "blind"
		st.Interactive = false
	})
	reg("s-swarm-shared", func(st *mcp.SessionState) {
		st.IsSwarmWorker = true
		st.SwarmIsolationMode = "shared_board"
		st.Interactive = false
	})

	// 1a. Parent interactive sessions (ask_plan & act): expose start/wait/get/list/control, hide post & board.
	for _, sid := range []string{"s-parent-ask", "s-parent-act"} {
		names := listMCPToolNamesRPC(t, srv, sid)
		if !slices.IsSorted(names) {
			t.Fatalf("%s tools/list not sorted: %v", sid, names)
		}
		if direct := toolNames(srv.ListToolsForSession(sid)); !slices.Equal(names, direct) {
			t.Fatalf("%s RPC tools/list %v != ListToolsForSession %v", sid, names, direct)
		}
		for _, want := range parentSwarmTools {
			if !slices.Contains(names, want) {
				t.Fatalf("%s missing %s: %v", sid, want, names)
			}
		}
		for _, hidden := range workerOnlySwarmTools {
			if slices.Contains(names, hidden) {
				t.Fatalf("%s must hide %s: %v", sid, hidden, names)
			}
			if r := callMCPToolRPC(t, srv, sid, hidden, map[string]any{"entry_kind": "note", "title": "blocked"}); !r.IsError {
				t.Fatalf("%s should refuse %s: %+v", sid, hidden, r)
			}
		}
	}

	// 1b. Flow worker (IsFlowWorker=true): hides and refuses all ace_swarm_* tools with 0 controller calls.
	flowWorkerNames := listMCPToolNamesRPC(t, srv, "s-flow-worker")
	for _, tool := range append(slices.Clone(parentSwarmTools), workerOnlySwarmTools...) {
		if slices.Contains(flowWorkerNames, tool) {
			t.Fatalf("flow worker must hide %s: %v", tool, flowWorkerNames)
		}
		if r := callMCPToolRPC(t, srv, "s-flow-worker", tool, map[string]any{}); !r.IsError {
			t.Fatalf("flow worker should refuse %s: %+v", tool, r)
		}
	}

	// 1c. Blind swarm worker: exposes ONLY ace_macro, ace_read, ace_search, ace_shell, ace_swarm_post; refuses everything else.
	wantBlind := []string{"ace_macro", "ace_read", "ace_search", "ace_shell", "ace_swarm_post"}
	if got := listMCPToolNamesRPC(t, srv, "s-swarm-blind"); !slices.Equal(got, wantBlind) {
		t.Fatalf("blind swarm worker tools = %v, want %v", got, wantBlind)
	}
	blindDenied := []string{
		"ace_swarm_board",
		"ace_swarm_start",
		"ace_swarm_wait",
		"ace_swarm_get",
		"ace_swarm_list",
		"ace_swarm_control",
		"ace_edit",
		"ace_exec",
		"ace_fact_append",
		"ace_request_handoff",
		"ace_flow_create",
		"ace_flow_add_nodes",
		"ace_flow_list",
		"ace_flow_get",
		"ace_flow_wait",
		"ace_flow_node_action",
		"ace_flow_cancel",
	}
	for _, tool := range blindDenied {
		if r := callMCPToolRPC(t, srv, "s-swarm-blind", tool, map[string]any{}); !r.IsError {
			t.Fatalf("blind swarm worker should refuse %s: %+v", tool, r)
		}
	}

	// 1d. Shared-board swarm worker: additionally exposes and allows ace_swarm_board with delta cursor.
	wantShared := []string{"ace_macro", "ace_read", "ace_search", "ace_shell", "ace_swarm_board", "ace_swarm_post"}
	if got := listMCPToolNamesRPC(t, srv, "s-swarm-shared"); !slices.Equal(got, wantShared) {
		t.Fatalf("shared_board swarm worker tools = %v, want %v", got, wantShared)
	}
	for _, tool := range []string{"ace_swarm_start", "ace_edit", "ace_exec", "ace_fact_append", "ace_request_handoff", "ace_flow_create"} {
		if r := callMCPToolRPC(t, srv, "s-swarm-shared", tool, map[string]any{}); !r.IsError {
			t.Fatalf("shared_board swarm worker should refuse %s: %+v", tool, r)
		}
	}
	if sc.totalCalls() != 0 || fc.createCalls.Load() != 0 || fc.addNodesCalls.Load() != 0 || fc.actionCalls.Load() != 0 || fc.cancelCalls.Load() != 0 {
		t.Fatalf("refused visibility calls caused side effects: swarm=%d flow_create=%d", sc.totalCalls(), fc.createCalls.Load())
	}

	sc.boardEntries = []mcp.SwarmBoardEntry{{
		Seq:       5,
		RunID:     "swarm-stub-1",
		MemberID:  "lens-1",
		EntryKind: "finding",
		Severity:  "P1",
		Title:     "Race on shared map",
		CreatedAt: 1700002100,
	}}
	sc.boardNextSeq = 7
	boardRes := callMCPToolRPC(t, srv, "s-swarm-shared", "ace_swarm_board", map[string]any{
		"since_seq": 4,
		"limit":     12,
	})
	if boardRes.IsError {
		t.Fatalf("shared_board ace_swarm_board failed: %+v", boardRes)
	}
	if sc.readBoardCalls.Load() != 1 || sc.lastReadBoardSessionID != "s-swarm-shared" || sc.lastReadBoardSinceSeq != 4 || sc.lastReadBoardLimit != 12 {
		t.Fatalf("unexpected ReadBoard args: calls=%d sid=%q since=%d limit=%d", sc.readBoardCalls.Load(), sc.lastReadBoardSessionID, sc.lastReadBoardSinceSeq, sc.lastReadBoardLimit)
	}
	var boardOut struct {
		Entries []mcp.SwarmBoardEntry `json:"entries"`
		NextSeq int64                 `json:"next_seq"`
	}
	if err := json.Unmarshal([]byte(boardRes.Content[0].Text), &boardOut); err != nil {
		t.Fatalf("decode ace_swarm_board response: %v", err)
	}
	if boardOut.NextSeq != 7 || len(boardOut.Entries) != 1 || boardOut.Entries[0].Seq != 5 || boardOut.Entries[0].Title != "Race on shared map" {
		t.Fatalf("unexpected ace_swarm_board payload: %+v", boardOut)
	}
}

func TestSwarmMCPStartValidation(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	roProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}

	wt := t.TempDir()
	proj := "demo-proj"
	reg := func(sid, mode string, prof config.ModelBehaviorProfile) {
		t.Helper()
		if err := srv.RegisterSession(sid, "tok-"+sid, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &proj,
				WorktreePath:     wt,
				Mode:             mode,
				EditStrategyMode: prof.EditStrategy.Mode,
			},
			Profile:     prof,
			TurnSeq:     1,
			Interactive: true,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}
	reg("s-ask", "ask_plan", stdProf)
	reg("s-act", "act", stdProf)
	reg("s-ro", "ask_plan", roProf)

	// 1. All rejections must produce 0 controller calls.
	badStartCases := []struct {
		name     string
		args     map[string]any
		wantText string
	}{
		{"missing_goal", map[string]any{"goal": "   "}, "goal is required"},
		{"invalid_kind", map[string]any{"goal": "audit", "kind": "deploy"}, "invalid kind"},
		{"invalid_isolation_mode", map[string]any{"goal": "audit", "isolation_mode": "open"}, "invalid isolation_mode"},
		{"worker_count_zero", map[string]any{"goal": "audit", "worker_count": 0}, "worker_count must be >= 1"},
		{"worker_count_negative", map[string]any{"goal": "audit", "worker_count": -1}, "worker_count must be >= 1"},
		{"timeout_negative", map[string]any{"goal": "audit", "timeout_sec": -5}, "timeout_sec must be >= 0"},
		{"max_cost_negative", map[string]any{"goal": "audit", "max_cost_usd": -0.5}, "max_cost_usd"},
		{"quorum_negative", map[string]any{"goal": "audit", "quorum": -1}, "quorum must be >= 0"},
		{"wait_timeout_zero", map[string]any{"goal": "audit", "wait_timeout_sec": 0}, "wait_timeout_sec must be in 1..300"},
		{"wait_timeout_over_max", map[string]any{"goal": "audit", "wait_timeout_sec": 301}, "wait_timeout_sec must be in 1..300"},
		{"unknown_field", map[string]any{"goal": "audit", "bogus": true}, "unknown field"},
		{"lens_invalid_effort", map[string]any{"goal": "audit", "lenses": []map[string]any{{"id": "l1", "effort": "turbo"}}}, "invalid effort"},
		{"anchor_invalid_effort", map[string]any{"goal": "audit", "anchor": map[string]any{"id": "a1", "effort": "ultra"}}, "invalid effort"},
		{"lens_negative_steps", map[string]any{"goal": "audit", "lenses": []map[string]any{{"id": "l1", "max_tool_steps": -1}}}, "max_tool_steps"},
		{"duplicate_lens_id", map[string]any{"goal": "audit", "lenses": []map[string]any{{"id": "dup"}, {"id": "dup"}}}, "duplicate lens id"},
		{"anchor_dup_lens_id", map[string]any{"goal": "audit", "lenses": []map[string]any{{"id": "m1"}}, "anchor": map[string]any{"id": "m1"}}, "duplicates a lens id"},
	}
	for _, tc := range badStartCases {
		r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", tc.args)
		if !r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, tc.wantText) {
			t.Fatalf("case %s: expected error containing %q, got %+v", tc.name, tc.wantText, r)
		}
	}

	// Review cap <= 5 enforced across ALL 6 trigger paths for both worker_count=6 and len(lenses)==6.
	reviewTriggers := []struct {
		name  string
		extra map[string]any
	}{
		{"preset_review", map[string]any{"preset": "review"}},
		{"preset_final_review", map[string]any{"preset": "final_review"}},
		{"kind_review", map[string]any{"kind": "review"}},
		{"custom_diff_ref", map[string]any{"kind": "custom", "diff_ref": "HEAD~1..HEAD"}},
		{"custom_blind", map[string]any{"kind": "custom", "isolation_mode": "blind"}},
		{"custom_anchor_adjudicates", map[string]any{"kind": "custom", "anchor_adjudicates": true}},
	}
	for _, trig := range reviewTriggers {
		wcArgs := map[string]any{"goal": "review diff", "worker_count": 6}
		for k, v := range trig.extra {
			wcArgs[k] = v
		}
		if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", wcArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "exceeds maximum 5") {
			t.Fatalf("%s with worker_count=6 should be rejected: %+v", trig.name, r)
		}

		lensArgs := map[string]any{"goal": "review diff", "lenses": makeSwarmLenses(6)}
		for k, v := range trig.extra {
			lensArgs[k] = v
		}
		if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", lensArgs); !r.IsError || !strings.Contains(r.Content[0].Text, "exceeds maximum 5") {
			t.Fatalf("%s with 6 lenses should be rejected: %+v", trig.name, r)
		}
	}
	if sc.totalCalls() != 0 {
		t.Fatalf("rejected ace_swarm_start calls caused side effects: %d", sc.totalCalls())
	}

	// 2. Defaults: wait=true, wait_timeout_sec=120 (below the 180s ACP tool timeout); allowed in ask_plan, act, and read_only modes.
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_start", map[string]any{
		"goal": "  map the architecture  ",
	}); r.IsError {
		t.Fatalf("ask_plan ace_swarm_start failed: %+v", r)
	}
	if sc.startCalls.Load() != 1 ||
		sc.lastStart.OriginSessionID != "s-ask" ||
		sc.lastStart.PrimaryProjectID == nil || *sc.lastStart.PrimaryProjectID != "demo-proj" ||
		sc.lastStart.WorktreePath != wt ||
		sc.lastStart.Goal != "map the architecture" ||
		!sc.lastStart.Wait || sc.lastStart.WaitTimeoutSec != mcp.DefaultSwarmWaitTimeoutSec {
		t.Fatalf("unexpected ask_plan default StartRun req: calls=%d req=%+v", sc.startCalls.Load(), sc.lastStart)
	}

	if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", map[string]any{
		"goal": "background explore",
		"wait": false,
	}); r.IsError {
		t.Fatalf("act ace_swarm_start wait=false failed: %+v", r)
	}
	if sc.lastStart.OriginSessionID != "s-act" || sc.lastStart.Wait || sc.lastStart.WaitTimeoutSec != mcp.DefaultSwarmWaitTimeoutSec {
		t.Fatalf("unexpected wait=false StartRun req: %+v", sc.lastStart)
	}
	if mcp.DefaultSwarmWaitTimeoutSec != 120 {
		t.Fatalf("DefaultSwarmWaitTimeoutSec = %d, want 120", mcp.DefaultSwarmWaitTimeoutSec)
	}

	if r := callMCPToolRPC(t, srv, "s-ro", "ace_swarm_start", map[string]any{
		"goal":             "read-only inspect",
		"wait":             true,
		"wait_timeout_sec": 45,
	}); r.IsError {
		t.Fatalf("read_only ace_swarm_start failed: %+v", r)
	}
	if !sc.lastStart.Wait || sc.lastStart.WaitTimeoutSec != 45 {
		t.Fatalf("unexpected explicit wait_timeout_sec StartRun req: %+v", sc.lastStart)
	}

	// 3. Review cap positive boundary: worker_count 1..5 and 5 lenses allowed; explore with worker_count=6 allowed.
	for wc := 1; wc <= 5; wc++ {
		r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_start", map[string]any{
			"preset":       "review",
			"goal":         "review patch",
			"worker_count": wc,
		})
		if r.IsError || sc.lastStart.WorkerCount == nil || *sc.lastStart.WorkerCount != wc {
			t.Fatalf("review swarm worker_count=%d should succeed: req=%+v res=%+v", wc, sc.lastStart, r)
		}
	}
	fiveLenses := makeSwarmLenses(5)
	for i, eff := range []string{"low", "medium", "high", "xhigh", "max"} {
		fiveLenses[i]["effort"] = " " + eff + " "
	}
	if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", map[string]any{
		"kind":   "review",
		"goal":   "five lens review",
		"lenses": fiveLenses,
		"anchor": map[string]any{
			"id":     " anchor-1 ",
			"engine": " engine-a ",
			"model":  " model-a ",
			"effort": " high ",
		},
	}); r.IsError {
		t.Fatalf("review swarm with 5 lenses + valid efforts failed: %+v", r)
	}
	if len(sc.lastStart.Lenses) != 5 || sc.lastStart.Lenses[0].Effort != "low" || sc.lastStart.Lenses[4].Effort != "max" ||
		sc.lastStart.Anchor == nil || sc.lastStart.Anchor.ID != "anchor-1" || sc.lastStart.Anchor.Engine != "engine-a" ||
		sc.lastStart.Anchor.Model != "model-a" || sc.lastStart.Anchor.Effort != "high" {
		t.Fatalf("unexpected normalized lenses/anchor: lenses=%+v anchor=%+v", sc.lastStart.Lenses, sc.lastStart.Anchor)
	}

	if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_start", map[string]any{
		"kind":         "explore",
		"goal":         "broad exploration",
		"worker_count": 6,
		"lenses":       makeSwarmLenses(6),
	}); r.IsError {
		t.Fatalf("explore swarm with worker_count=6 should succeed: %+v", r)
	}
	if sc.lastStart.Kind != "explore" || sc.lastStart.WorkerCount == nil || *sc.lastStart.WorkerCount != 6 || len(sc.lastStart.Lenses) != 6 {
		t.Fatalf("unexpected explore StartRun req: %+v", sc.lastStart)
	}
}

func TestSwarmMCPWaitGetList(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	wt := t.TempDir()
	proj := "demo-proj"
	if err := srv.RegisterSession("s-ask", "tok-ask", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "s-ask",
			PrimaryProjectID: &proj,
			WorktreePath:     wt,
			Mode:             "ask_plan",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession s-ask: %v", err)
	}

	// Rejections with 0 calls across wait/get/list.
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_wait", map[string]any{"run_id": "  "}); !r.IsError || !strings.Contains(r.Content[0].Text, "run_id is required") {
		t.Fatalf("missing run_id should reject ace_swarm_wait: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_wait", map[string]any{"run_id": "sw-1", "timeout_sec": 0}); !r.IsError || !strings.Contains(r.Content[0].Text, "timeout_sec") {
		t.Fatalf("timeout_sec=0 should reject ace_swarm_wait: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_wait", map[string]any{"run_id": "sw-1", "timeout_sec": 301}); !r.IsError || !strings.Contains(r.Content[0].Text, "timeout_sec") {
		t.Fatalf("timeout_sec=301 should reject ace_swarm_wait: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_get", map[string]any{"run_id": ""}); !r.IsError || !strings.Contains(r.Content[0].Text, "run_id is required") {
		t.Fatalf("missing run_id should reject ace_swarm_get: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_get", map[string]any{"run_id": "sw-1", "since_seq": -1}); !r.IsError || !strings.Contains(r.Content[0].Text, "since_seq") {
		t.Fatalf("negative since_seq should reject ace_swarm_get: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_get", map[string]any{"run_id": "sw-1", "limit": -2}); !r.IsError || !strings.Contains(r.Content[0].Text, "limit") {
		t.Fatalf("negative limit should reject ace_swarm_get: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_list", map[string]any{"limit": -1}); !r.IsError || !strings.Contains(r.Content[0].Text, "limit") {
		t.Fatalf("negative limit should reject ace_swarm_list: %+v", r)
	}
	if sc.totalCalls() != 0 {
		t.Fatalf("rejected wait/get/list calls caused side effects: %d", sc.totalCalls())
	}

	// Positive round-trips for wait (default + explicit timeout), get (limit clamping), list (origin_session_only + clamping).
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_wait", map[string]any{"run_id": "sw-1"}); r.IsError {
		t.Fatalf("ace_swarm_wait default failed: %+v", r)
	}
	if sc.lastWaitRunID != "sw-1" || sc.lastWaitTimeout != 120*time.Second {
		t.Fatalf("unexpected default WaitRun args: id=%q timeout=%s", sc.lastWaitRunID, sc.lastWaitTimeout)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_wait", map[string]any{"run_id": "sw-2", "timeout_sec": 30}); r.IsError {
		t.Fatalf("ace_swarm_wait explicit failed: %+v", r)
	}
	if sc.lastWaitRunID != "sw-2" || sc.lastWaitTimeout != 30*time.Second {
		t.Fatalf("unexpected explicit WaitRun args: id=%q timeout=%s", sc.lastWaitRunID, sc.lastWaitTimeout)
	}

	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_get", map[string]any{
		"run_id":          "sw-1",
		"include_entries": true,
		"since_seq":       5,
		"limit":           999,
	}); r.IsError {
		t.Fatalf("ace_swarm_get failed: %+v", r)
	}
	if sc.lastGetRunID != "sw-1" || !sc.lastGetIncludeEntries || sc.lastGetSinceSeq != 5 || sc.lastGetLimit != mcp.MaxSwarmBoardLimit {
		t.Fatalf("unexpected GetRun args: id=%q inc=%v since=%d limit=%d", sc.lastGetRunID, sc.lastGetIncludeEntries, sc.lastGetSinceSeq, sc.lastGetLimit)
	}

	lRes := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_list", map[string]any{
		"active_only":         true,
		"origin_session_only": true,
		"limit":               500,
	})
	if lRes.IsError {
		t.Fatalf("ace_swarm_list failed: %+v", lRes)
	}
	if !sc.lastListActiveOnly || sc.lastListOriginSession != "s-ask" || sc.lastListLimit != mcp.MaxSwarmBoardLimit {
		t.Fatalf("unexpected ListRuns args: active=%v origin=%q limit=%d", sc.lastListActiveOnly, sc.lastListOriginSession, sc.lastListLimit)
	}
	var listOut struct {
		Swarms []mcp.SwarmRunSummary `json:"swarms"`
	}
	if err := json.Unmarshal([]byte(lRes.Content[0].Text), &listOut); err != nil {
		t.Fatalf("decode ace_swarm_list response: %v", err)
	}
	if len(listOut.Swarms) != 1 || listOut.Swarms[0].ID != "swarm-stub-1" {
		t.Fatalf("unexpected ace_swarm_list payload: %+v", listOut)
	}

	// Controller errors surface cleanly.
	sc.setErr(errors.New("simulated swarm failure"))
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"ace_swarm_start", map[string]any{"goal": "x"}},
		{"ace_swarm_wait", map[string]any{"run_id": "sw-1"}},
		{"ace_swarm_get", map[string]any{"run_id": "sw-1"}},
		{"ace_swarm_list", map[string]any{}},
	} {
		if r := callMCPToolRPC(t, srv, "s-ask", tc.tool, tc.args); !r.IsError || !strings.Contains(r.Content[0].Text, "simulated swarm failure") {
			t.Fatalf("%s expected controller error, got %+v", tc.tool, r)
		}
	}
}

func TestSwarmMCPControlPostAndBoard(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	wt := t.TempDir()
	proj := "demo-proj"
	reg := func(sid string, mutate func(*mcp.SessionState)) {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &proj,
				WorktreePath:     wt,
				Mode:             "act",
				EditStrategyMode: edit.ModeFuzzy4Stage,
			},
			Profile:     stdProf,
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
	reg("s-act", nil)
	reg("s-ask", func(st *mcp.SessionState) { st.Policy.Mode = "ask_plan" })
	reg("s-flow", func(st *mcp.SessionState) { st.IsFlowWorker = true; st.Interactive = false })
	reg("s-blind", func(st *mcp.SessionState) {
		st.IsSwarmWorker = true
		st.SwarmIsolationMode = "blind"
		st.Interactive = false
	})
	reg("s-empty-iso", func(st *mcp.SessionState) {
		st.IsSwarmWorker = true
		st.SwarmIsolationMode = ""
		st.Interactive = false
	})
	reg("s-shared", func(st *mcp.SessionState) {
		st.IsSwarmWorker = true
		st.SwarmIsolationMode = "shared_board"
		st.Interactive = false
	})

	// 1. ace_swarm_control rejections (0 calls).
	badControlCases := []struct {
		sid      string
		args     map[string]any
		wantText string
	}{
		{"s-act", map[string]any{"run_id": "", "action": "cancel"}, "run_id is required"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": ""}, "unsupported action"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "pause"}, "unsupported action"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "steer"}, "text is required for steer"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "steer", "text": "   "}, "text is required for steer"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "add_member"}, "member is required for add_member"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "add_member", "member": map[string]any{"id": "m2", "effort": "extreme"}}, "invalid effort"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "add_member", "member": map[string]any{"id": "m2", "max_tool_steps": -1}}, "max_tool_steps"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "cancel_member"}, "member_id is required for cancel_member"},
		{"s-act", map[string]any{"run_id": "sw-1", "action": "cancel", "extra": 1}, "unknown field"},
		{"s-flow", map[string]any{"run_id": "sw-1", "action": "cancel"}, "disabled for flow worker"},
		{"s-blind", map[string]any{"run_id": "sw-1", "action": "cancel"}, "disabled for swarm worker"},
		{"s-shared", map[string]any{"run_id": "sw-1", "action": "cancel"}, "disabled for swarm worker"},
	}
	for _, tc := range badControlCases {
		if r := callMCPToolRPC(t, srv, tc.sid, "ace_swarm_control", tc.args); !r.IsError || !strings.Contains(r.Content[0].Text, tc.wantText) {
			t.Fatalf("ace_swarm_control(%s, %v) want %q, got %+v", tc.sid, tc.args, tc.wantText, r)
		}
	}

	// 2. ace_swarm_post rejections (0 calls): non-swarm sessions + invalid fields.
	for _, sid := range []string{"s-act", "s-ask", "s-flow"} {
		if r := callMCPToolRPC(t, srv, sid, "ace_swarm_post", map[string]any{"entry_kind": "note", "title": "hi"}); !r.IsError {
			t.Fatalf("non-swarm session %s should refuse ace_swarm_post: %+v", sid, r)
		}
	}
	badPostCases := []struct {
		args     map[string]any
		wantText string
	}{
		{map[string]any{"entry_kind": "", "title": "x"}, "invalid entry_kind"},
		{map[string]any{"entry_kind": "bug", "title": "x"}, "invalid entry_kind"},
		{map[string]any{"entry_kind": "finding", "severity": "P3", "title": "x"}, "invalid severity"},
		{map[string]any{"entry_kind": "finding", "severity": "critical", "title": "x"}, "invalid severity"},
		{map[string]any{"entry_kind": "finding", "confidence": "certain", "title": "x"}, "invalid confidence"},
		{map[string]any{"entry_kind": "note", "title": "   ", "detail": " "}, "title or detail is required"},
		{map[string]any{"entry_kind": "finding", "title": "x", "line_start": -1}, "line_start and line_end must be >= 0"},
		{map[string]any{"entry_kind": "finding", "title": "x", "line_start": 20, "line_end": 10}, "line_end must be >= line_start"},
		{map[string]any{"entry_kind": "note", "title": "x", "unknown": true}, "unknown field"},
	}
	for _, tc := range badPostCases {
		if r := callMCPToolRPC(t, srv, "s-blind", "ace_swarm_post", tc.args); !r.IsError || !strings.Contains(r.Content[0].Text, tc.wantText) {
			t.Fatalf("ace_swarm_post(%v) want %q, got %+v", tc.args, tc.wantText, r)
		}
	}

	// 3. ace_swarm_board rejections (0 calls): blind worker, empty isolation, non-swarm sessions, bad args.
	for _, sid := range []string{"s-blind", "s-empty-iso", "s-act", "s-ask", "s-flow"} {
		if r := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{}); !r.IsError {
			t.Fatalf("session %s should refuse ace_swarm_board: %+v", sid, r)
		}
	}
	if r := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{"since_seq": -1}); !r.IsError || !strings.Contains(r.Content[0].Text, "since_seq") {
		t.Fatalf("negative since_seq should reject ace_swarm_board: %+v", r)
	}
	if r := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{"extra": true}); !r.IsError || !strings.Contains(r.Content[0].Text, "unknown field") {
		t.Fatalf("unknown field should reject ace_swarm_board: %+v", r)
	}
	if sc.totalCalls() != 0 {
		t.Fatalf("rejected control/post/board calls caused side effects: %d", sc.totalCalls())
	}

	// 4. Positive ace_swarm_control round-trips for all 4 actions across ask_plan & act.
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_control", map[string]any{
		"run_id":    " sw-1 ",
		"action":    "steer",
		"member_id": " lens-1 ",
		"text":      " focus on lock ordering ",
	}); r.IsError || sc.lastControl.RunID != "sw-1" || sc.lastControl.Action != "steer" || sc.lastControl.MemberID != "lens-1" || sc.lastControl.Text != "focus on lock ordering" {
		t.Fatalf("steer failed: last=%+v res=%+v", sc.lastControl, r)
	}
	if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_control", map[string]any{
		"run_id": "sw-1",
		"action": "add_member",
		"member": map[string]any{
			"id":             " lens-extra ",
			"title":          " Extra Lens ",
			"role":           " reviewer ",
			"engine":         " engine-b ",
			"model":          " model-b ",
			"effort":         " xhigh ",
			"prompt_focus":   " check sql ",
			"max_tool_steps": 10,
		},
	}); r.IsError || sc.lastControl.Member == nil || sc.lastControl.Member.ID != "lens-extra" || sc.lastControl.Member.Effort != "xhigh" || sc.lastControl.Member.MaxToolSteps != 10 {
		t.Fatalf("add_member failed: last=%+v res=%+v", sc.lastControl, r)
	}
	if r := callMCPToolRPC(t, srv, "s-act", "ace_swarm_control", map[string]any{
		"run_id":    "sw-1",
		"action":    "cancel_member",
		"member_id": "lens-2",
	}); r.IsError || sc.lastControl.Action != "cancel_member" || sc.lastControl.MemberID != "lens-2" {
		t.Fatalf("cancel_member failed: last=%+v res=%+v", sc.lastControl, r)
	}
	if r := callMCPToolRPC(t, srv, "s-ask", "ace_swarm_control", map[string]any{
		"run_id": "sw-1",
		"action": "cancel",
	}); r.IsError || sc.lastControl.Action != "cancel" || !strings.Contains(r.Content[0].Text, `"status":"cancelled"`) {
		t.Fatalf("cancel failed: last=%+v res=%+v", sc.lastControl, r)
	}

	// 5. Positive ace_swarm_post across all entry kinds, severities, and confidences on blind & shared_board.
	validPosts := []struct {
		sid        string
		kind       string
		severity   string
		confidence string
	}{
		{"s-blind", "finding", "P0", "high"},
		{"s-blind", "note", "info", "medium"},
		{"s-shared", "question", "", "low"},
		{"s-shared", "answer", "P2", ""},
		{"s-blind", "claim", "P1", "high"},
		{"s-shared", "adjudication", "P1", "high"},
	}
	for _, vp := range validPosts {
		r := callMCPToolRPC(t, srv, vp.sid, "ace_swarm_post", map[string]any{
			"entry_kind":       vp.kind,
			"severity":         vp.severity,
			"confidence":       vp.confidence,
			"category":         "concurrency",
			"file_path":        "internal/mcp/tools_swarm.go",
			"line_start":       10,
			"line_end":         20,
			"symbol":           "toolSwarmStart",
			"title":            "Verified " + vp.kind,
			"detail":           "Detailed explanation",
			"evidence_snippet": "if x < 0 { ... }",
			"suggested_fix":    "add guard",
		})
		if r.IsError {
			t.Fatalf("ace_swarm_post(%+v) failed: %+v", vp, r)
		}
		if sc.lastPostSessionID != vp.sid || sc.lastPostEntry.EntryKind != vp.kind || sc.lastPostEntry.Severity != vp.severity || sc.lastPostEntry.Confidence != vp.confidence || sc.lastPostEntry.LineStart != 10 || sc.lastPostEntry.LineEnd != 20 {
			t.Fatalf("unexpected PostEntry args for %+v: sid=%q entry=%+v", vp, sc.lastPostSessionID, sc.lastPostEntry)
		}
	}

	// 6. Positive ace_swarm_board for shared_board: empty default, delta cursor, clamping, and error propagation.
	sc.boardEntries = nil
	sc.boardNextSeq = 0
	emptyBoard := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{})
	if emptyBoard.IsError || emptyBoard.Content[0].Text != `{"entries":[],"next_seq":0}` {
		t.Fatalf("default empty ace_swarm_board = %+v, want {\"entries\":[],\"next_seq\":0}", emptyBoard)
	}
	if sc.lastReadBoardSinceSeq != 0 || sc.lastReadBoardLimit != mcp.DefaultSwarmBoardLimit {
		t.Fatalf("unexpected default ReadBoard cursor: since=%d limit=%d", sc.lastReadBoardSinceSeq, sc.lastReadBoardLimit)
	}

	sc.boardEntries = []mcp.SwarmBoardEntry{
		{Seq: 4, RunID: "sw-1", MemberID: "lens-1", EntryKind: "note", Title: "Checked parser", CreatedAt: 1700002200},
		{Seq: 9, RunID: "sw-1", MemberID: "lens-2", EntryKind: "finding", Severity: "P1", Title: "Missing nil check", CreatedAt: 1700002205},
	}
	sc.boardNextSeq = 9
	deltaBoard := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{"since_seq": 3, "limit": 10})
	if deltaBoard.IsError {
		t.Fatalf("delta ace_swarm_board failed: %+v", deltaBoard)
	}
	var gotBoard struct {
		Entries []mcp.SwarmBoardEntry `json:"entries"`
		NextSeq int64                 `json:"next_seq"`
	}
	if err := json.Unmarshal([]byte(deltaBoard.Content[0].Text), &gotBoard); err != nil {
		t.Fatalf("decode delta ace_swarm_board: %v", err)
	}
	if gotBoard.NextSeq != 9 || len(gotBoard.Entries) != 2 || gotBoard.Entries[0].Seq != 4 || gotBoard.Entries[1].Seq != 9 {
		t.Fatalf("unexpected delta board payload: %+v", gotBoard)
	}
	if r := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{"limit": 0}); r.IsError || sc.lastReadBoardLimit != 1 {
		t.Fatalf("limit=0 should clamp to 1: limit=%d res=%+v", sc.lastReadBoardLimit, r)
	}
	if r := callMCPToolRPC(t, srv, "s-shared", "ace_swarm_board", map[string]any{"limit": 999}); r.IsError || sc.lastReadBoardLimit != mcp.MaxSwarmBoardLimit {
		t.Fatalf("limit=999 should clamp to %d: limit=%d res=%+v", mcp.MaxSwarmBoardLimit, sc.lastReadBoardLimit, r)
	}

	sc.setErr(errors.New("simulated control/board error"))
	for _, tc := range []struct {
		sid  string
		tool string
		args map[string]any
	}{
		{"s-act", "ace_swarm_control", map[string]any{"run_id": "sw-1", "action": "cancel"}},
		{"s-blind", "ace_swarm_post", map[string]any{"entry_kind": "note", "title": "x"}},
		{"s-shared", "ace_swarm_board", map[string]any{}},
	} {
		if r := callMCPToolRPC(t, srv, tc.sid, tc.tool, tc.args); !r.IsError || !strings.Contains(r.Content[0].Text, "simulated control/board error") {
			t.Fatalf("%s expected controller error, got %+v", tc.tool, r)
		}
	}
}

func TestFlowMCPNodeModelAndFallbackOverrides(t *testing.T) {
	origModel := "s-model"
	fc := &stubFlowController{
		activeRun: "run-model-1",
		runInfo:   mcp.FlowRunInfo{OriginSessionID: &origModel},
	}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithFlowController(fc))

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	// 1. Verify all 6 model/fallback fields appear in both ace_flow_create and ace_flow_add_nodes schemas.
	wantEffortEnum := []string{"low", "medium", "high", "xhigh", "max"}
	for _, def := range srv.ListTools(stdProf) {
		if def.Name != "ace_flow_create" && def.Name != "ace_flow_add_nodes" {
			continue
		}
		props, ok := def.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing properties map", def.Name)
		}
		nodesSchema, ok := props["nodes"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing nodes schema", def.Name)
		}
		itemsSchema, ok := nodesSchema["items"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing nodes.items schema", def.Name)
		}
		nodeProps, ok := itemsSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing nodes.items.properties", def.Name)
		}
		for _, field := range []string{"engine", "model", "effort", "fallback_engine", "fallback_model", "fallback_effort"} {
			propSchema, ok := nodeProps[field].(map[string]any)
			if !ok {
				t.Fatalf("%s nodes.items.properties missing %q", def.Name, field)
			}
			if field == "effort" || field == "fallback_effort" {
				enumVals, ok := propSchema["enum"].([]string)
				if !ok || !slices.Equal(enumVals, wantEffortEnum) {
					t.Fatalf("%s %s enum = %v, want %v", def.Name, field, propSchema["enum"], wantEffortEnum)
				}
			}
		}
	}

	wt := t.TempDir()
	proj := "demo-proj"
	if err := srv.RegisterSession("s-act", "tok-act", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "s-act",
			PrimaryProjectID: &proj,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession s-act: %v", err)
	}

	// 2. Reject invalid effort and fallback_effort on BOTH ace_flow_create and ace_flow_add_nodes with 0 calls.
	badEffortCases := []struct {
		name     string
		node     map[string]any
		wantText string
	}{
		{
			name:     "invalid_effort",
			node:     map[string]any{"id": "n-bad-e", "title": "Bad Effort", "prompt_spec": "work", "effort": "turbo"},
			wantText: "invalid effort",
		},
		{
			name:     "uppercase_effort",
			node:     map[string]any{"id": "n-bad-uc", "title": "Uppercase Effort", "prompt_spec": "work", "effort": "HIGH"},
			wantText: "invalid effort",
		},
		{
			name:     "invalid_fallback_effort",
			node:     map[string]any{"id": "n-bad-fe", "title": "Bad Fallback Effort", "prompt_spec": "work", "effort": "high", "fallback_effort": "super"},
			wantText: "invalid fallback_effort",
		},
	}
	for _, tc := range badEffortCases {
		rCreate := callMCPToolRPC(t, srv, "s-act", "ace_flow_create", map[string]any{
			"title": "Reject " + tc.name,
			"nodes": []map[string]any{
				{"id": "n-ok", "title": "OK", "prompt_spec": "ok", "effort": "low", "fallback_effort": "medium"},
				tc.node,
			},
		})
		if !rCreate.IsError || !strings.Contains(rCreate.Content[0].Text, tc.wantText) {
			t.Fatalf("ace_flow_create(%s) want %q, got %+v", tc.name, tc.wantText, rCreate)
		}

		rAdd := callMCPToolRPC(t, srv, "s-act", "ace_flow_add_nodes", map[string]any{
			"run_id": "run-model-1",
			"nodes": []map[string]any{
				{"id": "n-ok", "title": "OK", "prompt_spec": "ok", "effort": "high", "fallback_effort": "xhigh"},
				tc.node,
			},
		})
		if !rAdd.IsError || !strings.Contains(rAdd.Content[0].Text, tc.wantText) {
			t.Fatalf("ace_flow_add_nodes(%s) want %q, got %+v", tc.name, tc.wantText, rAdd)
		}
	}
	if fc.createCalls.Load() != 0 || fc.addNodesCalls.Load() != 0 {
		t.Fatalf("rejected flow effort calls caused side effects: create=%d add_nodes=%d", fc.createCalls.Load(), fc.addNodesCalls.Load())
	}

	// 3. Positive pass-through (with trimming) for all 6 fields across all 5 canonical effort levels.
	createNodes := make([]map[string]any, len(wantEffortEnum))
	for i, eff := range wantEffortEnum {
		fbEff := wantEffortEnum[(i+1)%len(wantEffortEnum)]
		createNodes[i] = map[string]any{
			"id":              fmt.Sprintf("n-create-%d", i+1),
			"kind":            "agent",
			"title":           fmt.Sprintf("Node %d", i+1),
			"prompt_spec":     "implement step",
			"engine":          fmt.Sprintf(" engine-p-%d ", i+1),
			"model":           fmt.Sprintf(" model-p-%d ", i+1),
			"effort":          " " + eff + " ",
			"fallback_engine": fmt.Sprintf(" engine-f-%d ", i+1),
			"fallback_model":  fmt.Sprintf(" model-f-%d ", i+1),
			"fallback_effort": " " + fbEff + " ",
		}
	}
	if r := callMCPToolRPC(t, srv, "s-act", "ace_flow_create", map[string]any{
		"title": "Model Overrides Flow",
		"nodes": createNodes,
	}); r.IsError {
		t.Fatalf("ace_flow_create with model/fallback fields failed: %+v", r)
	}
	if fc.createCalls.Load() != 1 || len(fc.lastCreate.Nodes) != len(wantEffortEnum) {
		t.Fatalf("unexpected CreateAndStart state: calls=%d nodes=%+v", fc.createCalls.Load(), fc.lastCreate.Nodes)
	}
	for i, eff := range wantEffortEnum {
		fbEff := wantEffortEnum[(i+1)%len(wantEffortEnum)]
		got := fc.lastCreate.Nodes[i]
		if got.Engine != fmt.Sprintf("engine-p-%d", i+1) ||
			got.Model != fmt.Sprintf("model-p-%d", i+1) ||
			got.Effort != eff ||
			got.FallbackEngine != fmt.Sprintf("engine-f-%d", i+1) ||
			got.FallbackModel != fmt.Sprintf("model-f-%d", i+1) ||
			got.FallbackEffort != fbEff {
			t.Fatalf("ace_flow_create node[%d] = %+v, want trimmed model/fallback fields (effort=%s fallback_effort=%s)", i, got, eff, fbEff)
		}
	}

	fc.addNodesResp = &mcp.FlowRunInfo{
		ID:     "run-model-1",
		Title:  "Model Overrides Flow",
		Status: "running",
		Nodes: []mcp.FlowNodeInfo{{
			ID:             "n-add-1",
			WaveIndex:      2,
			Kind:           "agent",
			Title:          "Added Agent",
			Status:         "queued",
			Engine:         "engine-a",
			Model:          "model-a",
			Effort:         "xhigh",
			FallbackEngine: "engine-b",
			FallbackModel:  "model-b",
			FallbackEffort: "max",
		}},
	}
	rAddOK := callMCPToolRPC(t, srv, "s-act", "ace_flow_add_nodes", map[string]any{
		"run_id": "run-model-1",
		"nodes": []map[string]any{{
			"id":              "n-add-1",
			"kind":            "agent",
			"title":           "Added Agent",
			"prompt_spec":     "verify and refine",
			"engine":          " engine-a ",
			"model":           " model-a ",
			"effort":          " xhigh ",
			"fallback_engine": " engine-b ",
			"fallback_model":  " model-b ",
			"fallback_effort": " max ",
		}},
	})
	if rAddOK.IsError {
		t.Fatalf("ace_flow_add_nodes with model/fallback fields failed: %+v", rAddOK)
	}
	if fc.addNodesCalls.Load() != 1 || len(fc.lastAddNodes.Nodes) != 1 {
		t.Fatalf("unexpected AddNodes state: calls=%d nodes=%+v", fc.addNodesCalls.Load(), fc.lastAddNodes.Nodes)
	}
	gotAdd := fc.lastAddNodes.Nodes[0]
	if gotAdd.Engine != "engine-a" || gotAdd.Model != "model-a" || gotAdd.Effort != "xhigh" ||
		gotAdd.FallbackEngine != "engine-b" || gotAdd.FallbackModel != "model-b" || gotAdd.FallbackEffort != "max" {
		t.Fatalf("ace_flow_add_nodes node[0] = %+v, want exact trimmed model/fallback overrides", gotAdd)
	}
	var decodedRun mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(rAddOK.Content[0].Text), &decodedRun); err != nil {
		t.Fatalf("decode ace_flow_add_nodes response: %v", err)
	}
	if len(decodedRun.Nodes) != 1 || decodedRun.Nodes[0].Engine != "engine-a" || decodedRun.Nodes[0].Model != "model-a" ||
		decodedRun.Nodes[0].Effort != "xhigh" || decodedRun.Nodes[0].FallbackEngine != "engine-b" ||
		decodedRun.Nodes[0].FallbackModel != "model-b" || decodedRun.Nodes[0].FallbackEffort != "max" {
		t.Fatalf("unexpected decoded FlowNodeInfo model/fallback fields: %+v", decodedRun.Nodes)
	}
}

func TestFlowAndSwarmSchemaDescriptionsGuideContinuityAndLanguage(t *testing.T) {
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker,
		mcp.WithFlowController(&stubFlowController{}),
		mcp.WithSwarmController(&stubSwarmController{}),
	)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	defs := srv.ListTools(stdProf)
	findTool := func(name string) mcp.ToolDefinition {
		t.Helper()
		for _, d := range defs {
			if d.Name == name {
				return d
			}
		}
		t.Fatalf("tool %q missing from %d listed standard tools", name, len(defs))
		return mcp.ToolDefinition{}
	}
	// schemaObject walks nested schema objects by key, failing loudly when a step is absent.
	schemaObject := func(def mcp.ToolDefinition, path ...string) map[string]any {
		t.Helper()
		cur := def.InputSchema
		if cur == nil {
			t.Fatalf("%s: nil InputSchema for path %v", def.Name, path)
		}
		for _, key := range path {
			next, ok := cur[key].(map[string]any)
			if !ok {
				t.Fatalf("%s: schema path %v missing object at %q (have %+v)", def.Name, path, key, cur)
			}
			cur = next
		}
		return cur
	}
	// propDescription reads properties.<path...>.description exactly as advertised to workers.
	propDescription := func(def mcp.ToolDefinition, path ...string) string {
		t.Helper()
		full := append([]string{"properties"}, path...)
		obj := schemaObject(def, full...)
		desc, ok := obj["description"].(string)
		if !ok {
			t.Fatalf("%s: schema path properties.%v has no string description: %+v", def.Name, path, obj)
		}
		return desc
	}
	requireSubstrings := func(label, desc string, wants ...string) {
		t.Helper()
		if strings.TrimSpace(desc) == "" {
			t.Fatalf("%s: description must be non-empty", label)
		}
		for _, want := range wants {
			if !strings.Contains(desc, want) {
				t.Fatalf("%s: description %q missing %q", label, desc, want)
			}
		}
	}

	// 1. Flow tool descriptions steer one continuous DAG with explicit depends_on edges and localized titles.
	createDef := findTool("ace_flow_create")
	addNodesDef := findTool("ace_flow_add_nodes")
	requireSubstrings("ace_flow_create.description", createDef.Description,
		"ace_flow_add_nodes", "depends_on", "title", "configured or conversation language")
	requireSubstrings("ace_flow_add_nodes.description", addNodesDef.Description,
		"ace_flow_create", "depends_on", "titles", "configured or conversation language")
	requireSubstrings("ace_flow_create.properties.title", propDescription(createDef, "title"),
		"title", "configured or conversation language")

	// 2. nodes[].title carries the language rule and nodes[].depends_on carries the explicit-linking rule.
	for _, def := range []mcp.ToolDefinition{createDef, addNodesDef} {
		nodeTitleDesc := propDescription(def, "nodes", "items", "properties", "title")
		requireSubstrings(def.Name+".nodes[].title", nodeTitleDesc, "node title", "configured or conversation language")
		dependsDesc := propDescription(def, "nodes", "items", "properties", "depends_on")
		requireSubstrings(def.Name+".nodes[].depends_on", dependsDesc, "Upstream node IDs", "link nodes explicitly")
	}

	// 3. Swarm run title plus lens/anchor member titles use the configured or conversation language.
	swarmDef := findTool("ace_swarm_start")
	requireSubstrings("ace_swarm_start.properties.title", propDescription(swarmDef, "title"),
		"swarm run", "configured or conversation language")
	requireSubstrings("ace_swarm_start.properties.lenses.items.properties.title",
		propDescription(swarmDef, "lenses", "items", "properties", "title"),
		"member title", "configured or conversation language")
	requireSubstrings("ace_swarm_start.properties.anchor.properties.title",
		propDescription(swarmDef, "anchor", "properties", "title"),
		"member title", "configured or conversation language")
}

func TestFlowWaitDefinitionAdvertisesTimeoutHint(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithFlowController(&stubFlowController{}))
	const sid = "s-flow-wait-def"
	if err := srv.RegisterSession(sid, "tok-flow-wait-def", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: t.TempDir(),
			Mode:         "act",
		},
		Profile: stdProf,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}
	resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if resp.Error != nil {
		t.Fatalf("tools/list error: %+v", resp.Error)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result type %T", resp.Result)
	}
	defs, ok := resMap["tools"].([]mcp.ToolDefinition)
	if !ok {
		t.Fatalf("unexpected tools/list tools field type %T", resMap["tools"])
	}
	var def *mcp.ToolDefinition
	for _, d := range defs {
		if d.Name == "ace_flow_wait" {
			copied := d
			def = &copied
			break
		}
	}
	if def == nil {
		t.Fatalf("ace_flow_wait missing from standard tools/list (%d tools)", len(defs))
	}
	for _, want := range []string{"default 120s", "<= 150", "180s"} {
		if !strings.Contains(def.Description, want) {
			t.Fatalf("ace_flow_wait description %q missing hint %q", def.Description, want)
		}
	}
	props, ok := def.InputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected ace_flow_wait properties type %T", def.InputSchema["properties"])
	}
	tsProp, ok := props["timeout_sec"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected timeout_sec schema type %T", props["timeout_sec"])
	}
	if got := tsProp["maximum"]; got != mcp.MaxFlowWaitTimeoutSec {
		t.Fatalf("timeout_sec maximum = %v, want %d", got, mcp.MaxFlowWaitTimeoutSec)
	}
	if mcp.MaxFlowWaitTimeoutSec != 300 || mcp.DefaultFlowWaitTimeoutSec != 120 {
		t.Fatalf("flow wait bounds drifted: max=%d default=%d", mcp.MaxFlowWaitTimeoutSec, mcp.DefaultFlowWaitTimeoutSec)
	}
	desc, ok := tsProp["description"].(string)
	if !ok {
		t.Fatalf("timeout_sec description type %T, want string", tsProp["description"])
	}
	for _, want := range []string{"default 120", "<= 150", "180s"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("timeout_sec description %q missing hint %q", desc, want)
		}
	}
}

// TestTruncateOutputByteOnlyCapEmitsByteBanner covers a >16 KiB single-line output: exactly one
// byte-cap banner (never "Truncated 0 lines"), output inside the inline cap, and a CAS blob that
// round-trips byte-for-byte.
func TestTruncateOutputByteOnlyCapEmitsByteBanner(t *testing.T) {
	ctx := context.Background()
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 40
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, store, blobStore, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
	content := strings.Repeat("A", 40000)
	if len(content) <= blobs.ZstdThresholdBytes {
		t.Fatalf("fixture content %d bytes must exceed %d", len(content), blobs.ZstdThresholdBytes)
	}
	if err := os.WriteFile(filepath.Join(wt, "single_line.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write single_line.txt: %v", err)
	}
	sum := sha256.Sum256([]byte(content))
	wantSHA := hex.EncodeToString(sum[:])

	res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "single_line.txt", "mode": "raw"})
	if res.IsError {
		t.Fatalf("ace_read single_line.txt failed: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	wantBanner := fmt.Sprintf("[Truncated output (%d bytes); full output stored in cas:sha256:%s]", len(content), wantSHA)
	if !strings.Contains(text, wantBanner) {
		t.Fatalf("byte-cap banner %q missing (output len=%d, bannerCount=%d)", wantBanner, len(text), strings.Count(text, "[Truncated "))
	}
	if strings.Contains(text, "Truncated 0 lines") {
		t.Fatalf("byte-only truncation emitted \"Truncated 0 lines\" (bannerCount=%d)", strings.Count(text, "[Truncated "))
	}
	if got := strings.Count(text, "[Truncated "); got != 1 {
		t.Fatalf("banner count = %d, want exactly 1", got)
	}
	if len(text) > blobs.ZstdThresholdBytes {
		t.Fatalf("inline output = %d bytes, want <= %d", len(text), blobs.ZstdThresholdBytes)
	}
	if !utf8.ValidString(text) {
		t.Fatal("byte-capped output is not valid UTF-8")
	}
	if !strings.HasPrefix(text, "AAAA") || !strings.HasSuffix(text, "AAAA") {
		t.Fatalf("byte-capped output lost head/tail content (len=%d)", len(text))
	}

	var relPath, comp string
	var byteSize int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT storage_rel_path, compression, byte_size FROM attachments WHERE sha256 = ?;`, wantSHA).
		Scan(&relPath, &comp, &byteSize); err != nil {
		t.Fatalf("query attachment %s: %v", wantSHA, err)
	}
	if comp != blobs.CompressionZstd || byteSize != len(content) {
		t.Fatalf("attachment comp=%q size=%d, want %q/%d", comp, byteSize, blobs.CompressionZstd, len(content))
	}
	raw, err := blobStore.Get(relPath, comp)
	if err != nil {
		t.Fatalf("blobStore.Get(%s, %s): %v", relPath, comp, err)
	}
	if string(raw) != content {
		t.Fatalf("CAS blob mismatch: got %d bytes, want %d bytes", len(raw), len(content))
	}
}

// TestTruncateOutputCombinedLineAndByteCapEmitsSingleBanner covers a >250-line output whose kept
// head+tail lines still exceed 16 KiB: exactly one complete banner, never two and never sliced.
func TestTruncateOutputCombinedLineAndByteCapEmitsSingleBanner(t *testing.T) {
	ctx := context.Background()
	const (
		maxLines   = 250
		headLines  = maxLines / 2
		tailLines  = maxLines - headLines
		totalLines = 300
		omitted    = totalLines - headLines - tailLines
	)
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = maxLines
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, store, blobStore, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
	lines := make([]string, totalLines)
	for i := range lines {
		lines[i] = fmt.Sprintf("L%03d:%s", i, strings.Repeat("W", 195)) // 200 bytes per line
	}
	content := strings.Join(lines, "\n")
	if len(content) <= 40*1024 {
		t.Fatalf("fixture content %d bytes must exceed 40 KiB", len(content))
	}
	if err := os.WriteFile(filepath.Join(wt, "combined.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write combined.txt: %v", err)
	}
	sum := sha256.Sum256([]byte(content))
	wantSHA := hex.EncodeToString(sum[:])

	res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "combined.txt", "mode": "raw"})
	if res.IsError {
		t.Fatalf("ace_read combined.txt failed: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	wantBanner := fmt.Sprintf("[Truncated %d lines (%d bytes); full output stored in cas:sha256:%s]", omitted, len(content), wantSHA)
	if got := strings.Count(text, "[Truncated "); got != 1 {
		t.Fatalf("banner count = %d, want exactly 1 (len=%d)", got, len(text))
	}
	if !strings.Contains(text, wantBanner) {
		t.Fatalf("combined banner %q missing (len=%d)", wantBanner, len(text))
	}
	if strings.Contains(text, "Truncated 0 lines") {
		t.Fatal("combined truncation emitted \"Truncated 0 lines\"")
	}
	if len(text) > blobs.ZstdThresholdBytes {
		t.Fatalf("inline output = %d bytes, want <= %d", len(text), blobs.ZstdThresholdBytes)
	}
	if !utf8.ValidString(text) {
		t.Fatal("combined output is not valid UTF-8")
	}
	if !strings.HasPrefix(text, lines[0][:50]) {
		t.Fatalf("head content lost: output does not start with first line prefix")
	}
	if !strings.HasSuffix(text, lines[totalLines-1]) {
		t.Fatalf("tail content lost: output does not end with last line %q", lines[totalLines-1][:6])
	}

	var relPath, comp string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`, wantSHA).
		Scan(&relPath, &comp); err != nil {
		t.Fatalf("query attachment %s: %v", wantSHA, err)
	}
	raw, err := blobStore.Get(relPath, comp)
	if err != nil {
		t.Fatalf("blobStore.Get(%s, %s): %v", relPath, comp, err)
	}
	if string(raw) != content {
		t.Fatalf("CAS blob mismatch: got %d bytes, want %d bytes", len(raw), len(content))
	}
}

// TestTruncateOutputCombinedCapNeverSlicesBanner pins the head block just under half the inline
// budget so that slicing the already-joined output (head + banner + tail) would cut the banner in
// half; the banner must stay verbatim while the kept head lines survive intact.
func TestTruncateOutputCombinedCapNeverSlicesBanner(t *testing.T) {
	const (
		maxLines   = 250
		headLines  = maxLines / 2
		tailLines  = maxLines - headLines
		totalLines = 300
		omitted    = totalLines - headLines - tailLines
	)
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = maxLines
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, _, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})

	tail := make([]string, tailLines)
	for i := range tail {
		tail[i] = fmt.Sprintf("T%03d:%s", i, strings.Repeat("Y", 295)) // 300 bytes per line
	}
	middle := make([]string, omitted)
	for i := range middle {
		middle[i] = fmt.Sprintf("M%03d:%s", i, strings.Repeat("X", 195)) // 200 bytes per line
	}
	middleSrc := strings.Join(middle, "\n")
	buildHead := func(headTotal int) []string {
		head := make([]string, headLines)
		for i := 0; i < headLines-1; i++ {
			head[i] = fmt.Sprintf("H%03d", i)
		}
		prefix := len(strings.Join(head[:headLines-1], "\n")) + 1
		if headTotal-prefix < 1 {
			t.Fatalf("invalid headTotal %d (prefix %d)", headTotal, prefix)
		}
		head[headLines-1] = strings.Repeat("P", headTotal-prefix)
		return head
	}

	headTotal := 8000
	var content, headSrc, tailSrc, wantBanner string
	var headBudget int
	for range 8 {
		headSrc = strings.Join(buildHead(headTotal), "\n")
		tailSrc = strings.Join(tail, "\n")
		content = headSrc + "\n" + middleSrc + "\n" + tailSrc
		sum := sha256.Sum256([]byte(content))
		wantBanner = fmt.Sprintf("[Truncated %d lines (%d bytes); full output stored in cas:sha256:%s]",
			omitted, len(content), hex.EncodeToString(sum[:]))
		headBudget = (blobs.ZstdThresholdBytes - len(wantBanner) - 2) / 2
		if len(headSrc) == headBudget-40 {
			break
		}
		headTotal = headBudget - 40
	}
	if len(headSrc) != headBudget-40 {
		t.Fatalf("fixture head sizing did not converge: headSrc=%d headBudget=%d", len(headSrc), headBudget)
	}
	if len(content) <= blobs.ZstdThresholdBytes {
		t.Fatalf("fixture content %d bytes must exceed %d", len(content), blobs.ZstdThresholdBytes)
	}
	if err := os.WriteFile(filepath.Join(wt, "banner_guard.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write banner_guard.txt: %v", err)
	}

	res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "banner_guard.txt", "mode": "raw"})
	if res.IsError {
		t.Fatalf("ace_read banner_guard.txt failed: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	if got := strings.Count(text, "[Truncated "); got != 1 {
		t.Fatalf("banner count = %d, want exactly 1 (len=%d)", got, len(text))
	}
	if !strings.Contains(text, wantBanner) {
		t.Fatalf("banner %q was sliced or altered (len=%d)", wantBanner, len(text))
	}
	if len(text) > blobs.ZstdThresholdBytes {
		t.Fatalf("inline output = %d bytes, want <= %d", len(text), blobs.ZstdThresholdBytes)
	}
	if !utf8.ValidString(text) {
		t.Fatal("combined output is not valid UTF-8")
	}
	if !strings.HasPrefix(text, headSrc) {
		t.Fatalf("head block (%d bytes, budget %d) must survive intact", len(headSrc), headBudget)
	}
	if !strings.HasSuffix(text, tail[tailLines-1]) {
		t.Fatalf("tail content lost: output does not end with last tail line %q", tail[tailLines-1][:6])
	}
	if !strings.Contains(tailSrc, tail[tailLines-1]) {
		t.Fatal("fixture tail block does not contain its last line")
	}
}

// TestTruncateOutputLineOnlyCapPreservesHeadAndTail covers 500 short lines (>16 KiB raw) that line
// truncate down to a head+tail+banner block still inside the 16 KiB budget: every kept line must
// survive intact instead of being byte-sliced.
func TestTruncateOutputLineOnlyCapPreservesHeadAndTail(t *testing.T) {
	const (
		maxLines   = 250
		headLines  = maxLines / 2
		tailLines  = maxLines - headLines
		totalLines = 500
		omitted    = totalLines - maxLines
	)
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = maxLines
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, _, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
	lines := make([]string, totalLines)
	for i := range lines {
		lines[i] = fmt.Sprintf("S%04d %s", i, strings.Repeat("s", 34)) // 40 bytes per line
	}
	content := strings.Join(lines, "\n")
	if len(content) <= blobs.ZstdThresholdBytes {
		t.Fatalf("fixture content %d bytes must exceed %d", len(content), blobs.ZstdThresholdBytes)
	}
	sum := sha256.Sum256([]byte(content))
	wantSHA := hex.EncodeToString(sum[:])
	wantBanner := fmt.Sprintf("[Truncated %d lines (%d bytes); full output stored in cas:sha256:%s]", omitted, len(content), wantSHA)
	kept := make([]string, 0, headLines+1+tailLines)
	kept = append(kept, lines[:headLines]...)
	kept = append(kept, wantBanner)
	kept = append(kept, lines[totalLines-tailLines:]...)
	wantOut := strings.Join(kept, "\n")
	if len(wantOut) > blobs.ZstdThresholdBytes {
		t.Fatalf("fixture head+tail+banner = %d bytes must fit %d to exercise the line-only path", len(wantOut), blobs.ZstdThresholdBytes)
	}
	if err := os.WriteFile(filepath.Join(wt, "short_lines.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write short_lines.txt: %v", err)
	}

	res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "short_lines.txt", "mode": "raw"})
	if res.IsError {
		t.Fatalf("ace_read short_lines.txt failed: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	outLines := strings.Split(text, "\n")
	if len(outLines) != headLines+1+tailLines {
		t.Fatalf("returned line count = %d, want %d (head %d + banner + tail %d)",
			len(outLines), headLines+1+tailLines, headLines, tailLines)
	}
	if outLines[headLines] != wantBanner {
		t.Fatalf("banner line = %q, want %q", outLines[headLines], wantBanner)
	}
	if got := strings.Count(text, "[Truncated "); got != 1 {
		t.Fatalf("banner count = %d, want exactly 1", got)
	}
	if text != wantOut {
		t.Fatalf("line-only truncation altered kept lines: got %d bytes, want %d bytes", len(text), len(wantOut))
	}
	if len(text) > blobs.ZstdThresholdBytes {
		t.Fatalf("inline output = %d bytes, want <= %d", len(text), blobs.ZstdThresholdBytes)
	}
}

// TestSwarmStartLinkedProjectAuthorization covers ace_swarm_start authorization against a linked
// project: an authorized linked project_id + worktree_path under its root succeeds, while an
// unauthorized project_id and an out-of-root worktree_path are rejected with 0 StartRun calls.
func TestSwarmStartLinkedProjectAuthorization(t *testing.T) {
	ctx := context.Background()
	const (
		linkedPID = "linked-proj"
		linkedSID = "01JLINKEDSESSION0000000001"
	)
	sc := &stubSwarmController{}
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 40
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, store, _, _, _, wt := setupMCPFixture(t, prof, false, &stubExec{}, mcp.WithSwarmController(sc))
	linkedRoot := filepath.Join(filepath.Dir(wt), "linked-proj")
	outsideRoot := filepath.Join(filepath.Dir(wt), "outside-proj")
	for _, d := range []string{linkedRoot, outsideRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	now := time.Now().Unix()
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, 'LK', 'app', 'linked', ?, 'aqua', ?);`, linkedPID, linkedRoot, now); err != nil {
		t.Fatalf("insert linked project: %v", err)
	}
	primaryPID := "proj-1"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, ?, ?, 'Linked MCP Test', 'interactive', ?, 'eng', 'mdl', 'prof', ?);`,
		linkedSID, primaryPID, `["`+linkedPID+`"]`, wt, now); err != nil {
		t.Fatalf("insert linked session: %v", err)
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srv.RegisterSession(linkedSID, tok, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:          linkedSID,
			PrimaryProjectID:   &primaryPID,
			WorktreePath:       wt,
			LinkedProjectPaths: []string{linkedRoot},
			Mode:               "act",
			EditStrategyMode:   edit.ModeFuzzy4Stage,
		},
		Profile:     prof,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", linkedSID, err)
	}

	// 1. Unauthorized project_id: denied by policy with 0 controller calls.
	rDenied := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit unauthorized project",
		"primary_project_id": "not-linked-proj",
	})
	if !rDenied.IsError || len(rDenied.Content) == 0 ||
		!strings.Contains(rDenied.Content[0].Text, "primary_project_id denied by policy") ||
		!strings.Contains(rDenied.Content[0].Text, "not authorized") {
		t.Fatalf("unauthorized primary_project_id must be denied: %+v", rDenied)
	}
	if got := sc.startCalls.Load(); got != 0 {
		t.Fatalf("denied ace_swarm_start made %d StartRun calls, want 0", got)
	}
	if got := sc.totalCalls(); got != 0 {
		t.Fatalf("denied ace_swarm_start made %d controller calls, want 0", got)
	}

	// 2. Authorized linked project_id + worktree_path under the linked project root succeeds.
	canonLinked, err := filepath.EvalSymlinks(linkedRoot)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", linkedRoot, err)
	}
	rOK := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit linked project",
		"primary_project_id": linkedPID,
		"worktree_path":      linkedRoot,
	})
	if rOK.IsError {
		t.Fatalf("authorized linked project ace_swarm_start failed: %+v", rOK)
	}
	if got := sc.startCalls.Load(); got != 1 {
		t.Fatalf("StartRun calls = %d, want 1", got)
	}
	if sc.lastStart.PrimaryProjectID == nil || *sc.lastStart.PrimaryProjectID != linkedPID {
		t.Fatalf("StartRun primary project = %v, want %q", sc.lastStart.PrimaryProjectID, linkedPID)
	}
	if sc.lastStart.WorktreePath != canonLinked {
		t.Fatalf("StartRun worktree = %q, want %q", sc.lastStart.WorktreePath, canonLinked)
	}
	if sc.lastStart.OriginSessionID != linkedSID || sc.lastStart.Goal != "audit linked project" {
		t.Fatalf("unexpected StartRun request: %+v", sc.lastStart)
	}
	var decoded mcp.SwarmRunInfo
	if err := json.Unmarshal([]byte(rOK.Content[0].Text), &decoded); err != nil {
		t.Fatalf("decode ace_swarm_start response: %v", err)
	}
	if decoded.ID != "swarm-stub-1" || decoded.WorktreePath != canonLinked {
		t.Fatalf("unexpected swarm run info: %+v", decoded)
	}

	// 3. Authorized linked project_id without worktree_path resolves the linked project root.
	rResolved := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit resolved linked root",
		"primary_project_id": linkedPID,
	})
	if rResolved.IsError {
		t.Fatalf("linked project root resolution failed: %+v", rResolved)
	}
	if got := sc.startCalls.Load(); got != 2 {
		t.Fatalf("StartRun calls = %d, want 2", got)
	}
	if sc.lastStart.WorktreePath != linkedRoot {
		t.Fatalf("resolved worktree = %q, want linked root %q", sc.lastStart.WorktreePath, linkedRoot)
	}

	// 4. Linked project_id with a worktree_path outside every allowed root is denied with no new call.
	rOutside := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit outside path",
		"primary_project_id": linkedPID,
		"worktree_path":      outsideRoot,
	})
	if !rOutside.IsError || len(rOutside.Content) == 0 ||
		!strings.Contains(rOutside.Content[0].Text, "worktree_path denied by policy") {
		t.Fatalf("worktree_path outside linked roots must be denied: %+v", rOutside)
	}
	if got := sc.startCalls.Load(); got != 2 {
		t.Fatalf("StartRun calls after outside-path denial = %d, want 2", got)
	}
}

// TestTruncateOutputMaxLinesOneUsesFullTailBudget covers maxLines == 1, where no head line is kept:
// the banner must lead the output with no spurious blank line and the tail line must consume the
// full inline byte budget instead of wasting half of it on an empty head.
func TestTruncateOutputMaxLinesOneUsesFullTailBudget(t *testing.T) {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 1
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, _, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
	content := "FIRST-LINE-HEADER\n" + strings.Repeat("B", 40000)
	if len(content) <= blobs.ZstdThresholdBytes {
		t.Fatalf("fixture content %d bytes must exceed %d", len(content), blobs.ZstdThresholdBytes)
	}
	if err := os.WriteFile(filepath.Join(wt, "two_lines.txt"), []byte(content), 0o600); err != nil {
		t.Fatalf("write two_lines.txt: %v", err)
	}

	res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "two_lines.txt", "mode": "raw"})
	if res.IsError {
		t.Fatalf("ace_read two_lines.txt failed: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	if strings.HasPrefix(text, "\n") {
		t.Fatal("maxLines=1 output has a spurious leading blank line")
	}
	if !strings.HasPrefix(text, "[Truncated ") {
		t.Fatalf("maxLines=1 output must start with the banner, got prefix %q", text[:40])
	}
	if got := strings.Count(text, "[Truncated "); got != 1 {
		t.Fatalf("banner count = %d, want exactly 1", got)
	}
	if len(text) > blobs.ZstdThresholdBytes {
		t.Fatalf("inline output = %d bytes, want <= %d", len(text), blobs.ZstdThresholdBytes)
	}
	if len(text) <= blobs.ZstdThresholdBytes*3/4 {
		t.Fatalf("inline output = %d bytes, want > %d so the tail gets the full budget",
			len(text), blobs.ZstdThresholdBytes*3/4)
	}
	if !utf8.ValidString(text) {
		t.Fatal("maxLines=1 truncated output is not valid UTF-8")
	}
	if !strings.HasSuffix(text, "BBBB") {
		t.Fatalf("maxLines=1 output lost the kept tail line (len=%d)", len(text))
	}
}

// TestSwarmStartLinkedProjectRelativeWorktreeAndFailClosed covers ace_swarm_start against a linked
// project: a relative worktree_path must resolve against the linked project's root (not the
// caller's primary worktree), and a linked project whose root_path cannot be resolved (no DB row
// or empty root_path) must fail closed with 0 StartRun calls.
func TestSwarmStartLinkedProjectRelativeWorktreeAndFailClosed(t *testing.T) {
	ctx := context.Background()
	const (
		linkedPID = "linked-rel-proj"
		ghostPID  = "ghost-linked-proj"
		emptyPID  = "empty-root-proj"
		linkedSID = "01JLINKEDRELSESSION00000001"
	)
	sc := &stubSwarmController{}
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 40
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	srv, store, _, _, _, wt := setupMCPFixture(t, prof, false, &stubExec{}, mcp.WithSwarmController(sc))
	linkedRoot := filepath.Join(filepath.Dir(wt), "linked-rel")
	linkedSub := filepath.Join(linkedRoot, "sub")
	// Decoy directory with the same relative name inside the caller's own worktree: a relative
	// worktree_path for a linked project must never resolve here.
	callerSub := filepath.Join(wt, "sub")
	for _, d := range []string{linkedSub, callerSub} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	now := time.Now().Unix()
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, 'LR', 'app', 'linked rel', ?, 'aqua', ?);`, linkedPID, linkedRoot, now); err != nil {
		t.Fatalf("insert linked project: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, 'ER', 'app', 'empty root', '', 'aqua', ?);`, emptyPID, now); err != nil {
		t.Fatalf("insert empty-root project: %v", err)
	}
	primaryPID := "proj-1"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, ?, ?, 'Linked Rel MCP Test', 'interactive', ?, 'eng', 'mdl', 'prof', ?);`,
		linkedSID, primaryPID, `["`+linkedPID+`","`+ghostPID+`","`+emptyPID+`"]`, wt, now); err != nil {
		t.Fatalf("insert linked session: %v", err)
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srv.RegisterSession(linkedSID, tok, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:          linkedSID,
			PrimaryProjectID:   &primaryPID,
			WorktreePath:       wt,
			LinkedProjectPaths: []string{linkedRoot},
			Mode:               "act",
			EditStrategyMode:   edit.ModeFuzzy4Stage,
		},
		Profile:     prof,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", linkedSID, err)
	}

	// 1. Relative worktree_path resolves against the linked project root, not the caller worktree.
	canonLinkedSub, err := filepath.EvalSymlinks(linkedSub)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", linkedSub, err)
	}
	rRel := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit relative linked worktree",
		"primary_project_id": linkedPID,
		"worktree_path":      "sub",
	})
	if rRel.IsError {
		t.Fatalf("relative linked worktree ace_swarm_start failed: %+v", rRel)
	}
	if got := sc.startCalls.Load(); got != 1 {
		t.Fatalf("StartRun calls = %d, want 1", got)
	}
	if sc.lastStart.WorktreePath != canonLinkedSub {
		t.Fatalf("relative worktree = %q, want linked-project path %q (caller worktree is %q)",
			sc.lastStart.WorktreePath, canonLinkedSub, callerSub)
	}

	// 2. Linked project with no DB row fails closed with 0 additional StartRun calls.
	rGhost := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit ghost linked project",
		"primary_project_id": ghostPID,
	})
	if !rGhost.IsError || len(rGhost.Content) == 0 ||
		!strings.Contains(rGhost.Content[0].Text, "worktree_path could not be resolved for project") ||
		!strings.Contains(rGhost.Content[0].Text, ghostPID) {
		t.Fatalf("linked project without a DB row must fail closed: %+v", rGhost)
	}
	if got := sc.startCalls.Load(); got != 1 {
		t.Fatalf("StartRun calls after ghost-project failure = %d, want 1", got)
	}

	// 3. Linked project with an empty root_path fails closed with 0 additional StartRun calls.
	rEmpty := callMCPToolRPC(t, srv, linkedSID, "ace_swarm_start", map[string]any{
		"goal":               "audit empty-root linked project",
		"primary_project_id": emptyPID,
	})
	if !rEmpty.IsError || len(rEmpty.Content) == 0 ||
		!strings.Contains(rEmpty.Content[0].Text, "worktree_path could not be resolved for project") ||
		!strings.Contains(rEmpty.Content[0].Text, emptyPID) {
		t.Fatalf("linked project with an empty root_path must fail closed: %+v", rEmpty)
	}
	if got := sc.startCalls.Load(); got != 1 {
		t.Fatalf("StartRun calls after empty-root failure = %d, want 1", got)
	}
	if got := sc.totalCalls(); got != 1 {
		t.Fatalf("controller calls = %d, want 1 (rejected starts must have no side effects)", got)
	}
}

func TestSwarmPostOmittedEntryKindDefaultsToFinding(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	proj := "demo-proj"
	const sid = "s-blind-default-kind"
	if err := srv.RegisterSession(sid, "tok-"+sid, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &proj,
			WorktreePath:     t.TempDir(),
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:            stdProf,
		TurnSeq:            1,
		IsSwarmWorker:      true,
		SwarmIsolationMode: "blind",
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}

	// Explicit empty or invalid entry_kind must be rejected with 0 controller side effects.
	for _, badKind := range []string{"", "bogus"} {
		res := callMCPToolRPC(t, srv, sid, "ace_swarm_post", map[string]any{
			"entry_kind": badKind,
			"title":      "Invalid kind test",
		})
		if !res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "invalid entry_kind") {
			t.Fatalf("ace_swarm_post(entry_kind=%q) = %+v, want error containing %q", badKind, res, "invalid entry_kind")
		}
	}
	if got := sc.postCalls.Load(); got != 0 {
		t.Fatalf("rejected ace_swarm_post made %d PostEntry calls, want 0", got)
	}
	if got := sc.totalCalls(); got != 0 {
		t.Fatalf("rejected ace_swarm_post made %d total controller calls, want 0", got)
	}

	// Omitting entry_kind in JSON defaults cleanly to "finding".
	res := callMCPToolRPC(t, srv, sid, "ace_swarm_post", map[string]any{
		"severity":   "P1",
		"title":      "Omitted entry_kind finding",
		"detail":     "Defaults to finding when entry_kind is absent from JSON.",
		"confidence": "high",
	})
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("ace_swarm_post with omitted entry_kind failed: %+v", res)
	}
	if got := sc.postCalls.Load(); got != 1 {
		t.Fatalf("PostEntry calls = %d, want 1", got)
	}
	if sc.lastPostSessionID != sid {
		t.Fatalf("PostEntry sessionID = %q, want %q", sc.lastPostSessionID, sid)
	}
	if sc.lastPostEntry.EntryKind != "finding" {
		t.Fatalf("recorded EntryKind = %q, want %q", sc.lastPostEntry.EntryKind, "finding")
	}
	if sc.lastPostEntry.Severity != "P1" || sc.lastPostEntry.Confidence != "high" || sc.lastPostEntry.Title != "Omitted entry_kind finding" {
		t.Fatalf("unexpected recorded PostEntry input: %+v", sc.lastPostEntry)
	}

	var posted mcp.SwarmBoardEntry
	if err := json.Unmarshal([]byte(res.Content[0].Text), &posted); err != nil {
		t.Fatalf("unmarshal ace_swarm_post response: %v", err)
	}
	if posted.EntryKind != "finding" || posted.Title != "Omitted entry_kind finding" || posted.Severity != "P1" {
		t.Fatalf("returned SwarmBoardEntry = %+v, want EntryKind=finding Title=%q Severity=P1", posted, "Omitted entry_kind finding")
	}
}

func assertNoEmptySchemaEnums(t *testing.T, path string, node any) {
	t.Helper()
	switch v := node.(type) {
	case map[string]any:
		for key, child := range v {
			childPath := path + "." + key
			if key == "enum" {
				switch vals := child.(type) {
				case []string:
					if len(vals) == 0 {
						t.Fatalf("%s has empty enum slice", childPath)
					}
					for i, item := range vals {
						if item == "" {
							t.Fatalf("%s[%d] contains invalid empty string enum entry: %#v", childPath, i, vals)
						}
					}
				case []any:
					if len(vals) == 0 {
						t.Fatalf("%s has empty enum array", childPath)
					}
					for i, item := range vals {
						if s, ok := item.(string); ok && s == "" {
							t.Fatalf("%s[%d] contains invalid empty string enum entry: %#v", childPath, i, vals)
						}
					}
				default:
					t.Fatalf("%s has unexpected enum type %T", childPath, child)
				}
				continue
			}
			assertNoEmptySchemaEnums(t, childPath, child)
		}
	case []any:
		for i, item := range v {
			assertNoEmptySchemaEnums(t, fmt.Sprintf("%s[%d]", path, i), item)
		}
	}
}

func TestMCPToolSchemasNoEmptyEnumAndSwarmPostEmptyCompat(t *testing.T) {
	fc := &stubFlowController{}
	sc := &stubSwarmController{}
	admin := &stubWorkspaceAdminController{}
	pm := &stubPeerMailboxProvider{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker,
		mcp.WithFlowController(fc),
		mcp.WithSwarmController(sc),
		mcp.WithWorkspaceAdminController(admin),
		mcp.WithPeerMailboxProvider(pm),
	)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	visibilities := []struct {
		name  string
		tools []mcp.ToolDefinition
	}{
		{name: "list_tools_fuzzy", tools: srv.ListTools(stdProf)},
		{name: "list_tools_hashline", tools: srv.ListTools(config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeHashline},
		})},
		{name: "list_tools_v4a_apply_patch", tools: srv.ListTools(config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeV4AApplyPatch},
		})},
		{name: "list_tools_acp_native", tools: srv.ListTools(config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeACPNative},
		})},
		{name: "list_tools_readonly", tools: srv.ListTools(config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
		})},
		{name: "context_standard", tools: srv.ListToolsForContext(mcp.ToolVisibilityContext{
			Profile:     stdProf,
			Interactive: true,
		})},
		{name: "context_swarm_blind", tools: srv.ListToolsForContext(mcp.ToolVisibilityContext{
			Profile:            stdProf,
			IsSwarmWorker:      true,
			SwarmIsolationMode: "blind",
		})},
		{name: "context_swarm_shared_board", tools: srv.ListToolsForContext(mcp.ToolVisibilityContext{
			Profile:            stdProf,
			IsSwarmWorker:      true,
			SwarmIsolationMode: "shared_board",
		})},
		{name: "context_flow_worker", tools: srv.ListToolsForContext(mcp.ToolVisibilityContext{
			Profile:      stdProf,
			IsFlowWorker: true,
		})},
	}

	var sawSwarmPost, sawSettingsUpdate, sawPeerSend, sawPeerInbox bool
	for _, vis := range visibilities {
		if len(vis.tools) == 0 {
			t.Fatalf("visibility %q returned 0 tools", vis.name)
		}
		for _, def := range vis.tools {
			assertNoEmptySchemaEnums(t, vis.name+":"+def.Name, def.InputSchema)
			raw, err := json.Marshal(def.InputSchema)
			if err != nil {
				t.Fatalf("marshal schema for %s:%s: %v", vis.name, def.Name, err)
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal schema for %s:%s: %v", vis.name, def.Name, err)
			}
			assertNoEmptySchemaEnums(t, vis.name+":"+def.Name+"(json)", decoded)

			switch def.Name {
			case "ace_swarm_post":
				sawSwarmPost = true
				props, _ := def.InputSchema["properties"].(map[string]any)
				sevProp, _ := props["severity"].(map[string]any)
				if enumVals, ok := sevProp["enum"].([]string); !ok || !slices.Equal(enumVals, []string{"P0", "P1", "P2", "info"}) {
					t.Fatalf("ace_swarm_post severity enum = %#v, want [P0 P1 P2 info]", sevProp["enum"])
				}
				if desc, _ := sevProp["description"].(string); strings.TrimSpace(desc) == "" {
					t.Fatalf("ace_swarm_post severity missing description: %#v", sevProp)
				}
				confProp, _ := props["confidence"].(map[string]any)
				if enumVals, ok := confProp["enum"].([]string); !ok || !slices.Equal(enumVals, []string{"high", "medium", "low"}) {
					t.Fatalf("ace_swarm_post confidence enum = %#v, want [high medium low]", confProp["enum"])
				}
				if desc, _ := confProp["description"].(string); strings.TrimSpace(desc) == "" {
					t.Fatalf("ace_swarm_post confidence missing description: %#v", confProp)
				}
			case "ace_peer_send":
				sawPeerSend = true
				props, _ := def.InputSchema["properties"].(map[string]any)
				vProp, _ := props["verdict"].(map[string]any)
				if enumVals, ok := vProp["enum"].([]string); !ok || !slices.Equal(enumVals, []string{"GO", "CONDITIONAL_GO", "NO_GO"}) {
					t.Fatalf("ace_peer_send verdict enum = %#v, want [GO CONDITIONAL_GO NO_GO]", vProp["enum"])
				}
				if _, hasRunID := props["run_id"]; hasRunID {
					t.Fatalf("ace_peer_send must not expose spoofable run_id property: %#v", props)
				}
				if _, hasFrom := props["from_node_id"]; hasFrom {
					t.Fatalf("ace_peer_send must not expose spoofable from_node_id property: %#v", props)
				}
			case "ace_peer_inbox":
				sawPeerInbox = true
				props, _ := def.InputSchema["properties"].(map[string]any)
				if _, hasRunID := props["run_id"]; hasRunID {
					t.Fatalf("ace_peer_inbox must not expose spoofable run_id property: %#v", props)
				}
				if _, hasNode := props["node_id"]; hasNode {
					t.Fatalf("ace_peer_inbox must not expose spoofable node_id property: %#v", props)
				}
			case "ace_settings_update":
				sawSettingsUpdate = true
				props, _ := def.InputSchema["properties"].(map[string]any)
				fmProp, _ := props["feature_models"].(map[string]any)
				slotSchema, _ := fmProp["additionalProperties"].(map[string]any)
				slotProps, _ := slotSchema["properties"].(map[string]any)
				effortProp, _ := slotProps["effort"].(map[string]any)
				if _, hasEnum := effortProp["enum"]; hasEnum {
					t.Fatalf("ace_settings_update feature_models.*.effort must omit enum: %#v", effortProp)
				}
				if desc, _ := effortProp["description"].(string); !strings.Contains(desc, "empty string clears override") {
					t.Fatalf("ace_settings_update feature_models.*.effort description = %q, want empty-string clear doc", desc)
				}
				fbSchema, _ := slotProps["fallbacks"].(map[string]any)
				fbItems, _ := fbSchema["items"].(map[string]any)
				fbProps, _ := fbItems["properties"].(map[string]any)
				fbEffortProp, _ := fbProps["effort"].(map[string]any)
				if _, hasEnum := fbEffortProp["enum"]; hasEnum {
					t.Fatalf("ace_settings_update fallbacks[*].effort must omit enum: %#v", fbEffortProp)
				}
				if desc, _ := fbEffortProp["description"].(string); !strings.Contains(desc, "empty string clears override") {
					t.Fatalf("ace_settings_update fallbacks[*].effort description = %q, want empty-string clear doc", desc)
				}
			}
		}
	}
	if !sawSwarmPost || !sawSettingsUpdate || !sawPeerSend || !sawPeerInbox {
		t.Fatalf("expected to inspect ace_swarm_post (%v), ace_settings_update (%v), ace_peer_send (%v), and ace_peer_inbox (%v)",
			sawSwarmPost, sawSettingsUpdate, sawPeerSend, sawPeerInbox)
	}

	// Verify ace_swarm_post still accepts omitted and empty severity/confidence for backward compatibility.
	proj := "demo-proj"
	const sid = "s-blind-empty-compat"
	if err := srv.RegisterSession(sid, "tok-"+sid, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &proj,
			WorktreePath:     t.TempDir(),
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:            stdProf,
		TurnSeq:            1,
		IsSwarmWorker:      true,
		SwarmIsolationMode: "blind",
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}

	// 1. Omitted severity and confidence.
	resOmitted := callMCPToolRPC(t, srv, sid, "ace_swarm_post", map[string]any{
		"entry_kind": "note",
		"title":      "Omitted severity and confidence",
	})
	if resOmitted.IsError || len(resOmitted.Content) == 0 {
		t.Fatalf("ace_swarm_post with omitted severity/confidence failed: %+v", resOmitted)
	}
	if sc.postCalls.Load() != 1 || sc.lastPostEntry.Severity != "" || sc.lastPostEntry.Confidence != "" {
		t.Fatalf("unexpected PostEntry after omitted severity/confidence: calls=%d entry=%+v", sc.postCalls.Load(), sc.lastPostEntry)
	}

	// 2. Explicit empty severity and confidence.
	resEmpty := callMCPToolRPC(t, srv, sid, "ace_swarm_post", map[string]any{
		"entry_kind": "note",
		"severity":   "",
		"confidence": "",
		"title":      "Empty severity and confidence",
	})
	if resEmpty.IsError || len(resEmpty.Content) == 0 {
		t.Fatalf("ace_swarm_post with empty severity/confidence failed: %+v", resEmpty)
	}
	if sc.postCalls.Load() != 2 || sc.lastPostEntry.Severity != "" || sc.lastPostEntry.Confidence != "" {
		t.Fatalf("unexpected PostEntry after empty severity/confidence: calls=%d entry=%+v", sc.postCalls.Load(), sc.lastPostEntry)
	}

	// 3. Invalid non-empty severity/confidence are still rejected with 0 additional calls.
	for _, tc := range []struct {
		args     map[string]any
		wantText string
	}{
		{map[string]any{"entry_kind": "finding", "severity": "P3", "title": "bad sev"}, "invalid severity"},
		{map[string]any{"entry_kind": "finding", "confidence": "certain", "title": "bad conf"}, "invalid confidence"},
	} {
		r := callMCPToolRPC(t, srv, sid, "ace_swarm_post", tc.args)
		if !r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, tc.wantText) {
			t.Fatalf("ace_swarm_post(%v) = %+v, want error containing %q", tc.args, r, tc.wantText)
		}
	}
	if sc.postCalls.Load() != 2 || sc.totalCalls() != 2 {
		t.Fatalf("rejected ace_swarm_post caused side effects: post=%d total=%d", sc.postCalls.Load(), sc.totalCalls())
	}
}

// TestSwarmMCPBoardByteBoundedPagination covers S1-S9: deterministic byte-bounded
// pagination of ace_swarm_board responses below DefaultSwarmBoardMaxBytes.
func TestSwarmMCPBoardByteBoundedPagination(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	wt := t.TempDir()
	proj := "demo-proj"
	sid := "s-shared-page"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &proj,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:            stdProf,
		TurnSeq:            1,
		Interactive:        false,
		IsSwarmWorker:      true,
		SwarmIsolationMode: "shared_board",
	}
	if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
		t.Fatalf("RegisterSession %s: %v", sid, err)
	}

	type boardPayload struct {
		Entries []mcp.SwarmBoardEntry `json:"entries"`
		NextSeq int64                 `json:"next_seq"`
		HasMore bool                  `json:"has_more"`
	}
	decodeBoard := func(raw string) (boardPayload, map[string]json.RawMessage) {
		t.Helper()
		var bp boardPayload
		if err := json.Unmarshal([]byte(raw), &bp); err != nil {
			t.Fatalf("decode ace_swarm_board payload: %v (%s)", err, raw)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatalf("decode ace_swarm_board object: %v", err)
		}
		return bp, obj
	}
	mkEntry := func(seq int64, detailBytes int) mcp.SwarmBoardEntry {
		return mcp.SwarmBoardEntry{
			Seq: seq, RunID: "sw-1", MemberID: "lens-1", EntryKind: "finding",
			Severity: "P1", Title: fmt.Sprintf("Entry %d", seq),
			Detail: strings.Repeat("d", detailBytes), CreatedAt: 1700002000 + seq,
		}
	}

	// S9: budget constant and schema description advertise the byte-bounded contract.
	if mcp.DefaultSwarmBoardMaxBytes != 6144 {
		t.Fatalf("DefaultSwarmBoardMaxBytes = %d, want 6144", mcp.DefaultSwarmBoardMaxBytes)
	}
	listResp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/list",
	})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	listRes, listOK := listResp.Result.(map[string]any)
	if !listOK {
		t.Fatalf("unexpected tools/list result type %T", listResp.Result)
	}
	defs, defsOK := listRes["tools"].([]mcp.ToolDefinition)
	if !defsOK {
		t.Fatalf("unexpected tools/list tools field type %T", listRes["tools"])
	}
	boardDesc := ""
	for _, d := range defs {
		if d.Name == "ace_swarm_board" {
			boardDesc = d.Description
		}
	}
	for _, wantText := range []string{"byte-bounded", "has_more", "next_seq", "since_seq"} {
		if !strings.Contains(boardDesc, wantText) {
			t.Fatalf("ace_swarm_board description missing %q: %q", wantText, boardDesc)
		}
	}

	// S1/S2/S8: multi-entry board whose combined JSON far exceeds the byte budget.
	all := make([]mcp.SwarmBoardEntry, 0, 8)
	for i := 1; i <= 8; i++ {
		all = append(all, mkEntry(int64(i), 1200))
	}
	sc.boardEntries = all
	sc.boardNextSeq = 8
	res1 := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"since_seq": 0, "limit": 8})
	if res1.IsError {
		t.Fatalf("page1 ace_swarm_board failed: %+v", res1)
	}
	raw1 := res1.Content[0].Text
	if len(raw1) > mcp.DefaultSwarmBoardMaxBytes {
		t.Fatalf("page1 payload %d bytes exceeds budget %d", len(raw1), mcp.DefaultSwarmBoardMaxBytes)
	}
	p1, obj1 := decodeBoard(raw1)
	if string(obj1["has_more"]) != "true" || !p1.HasMore {
		t.Fatalf("page1 must emit has_more=true: %s", raw1)
	}
	if len(p1.Entries) == 0 || len(p1.Entries) >= len(all) {
		t.Fatalf("page1 must be a strict non-empty prefix, got %d of %d entries", len(p1.Entries), len(all))
	}
	for i, e := range p1.Entries {
		if e.Seq != all[i].Seq {
			t.Fatalf("page1 prefix mismatch at %d: seq=%d want %d", i, e.Seq, all[i].Seq)
		}
	}
	lastIncluded := p1.Entries[len(p1.Entries)-1]
	if p1.NextSeq != lastIncluded.Seq {
		t.Fatalf("page1 next_seq=%d want last included seq=%d", p1.NextSeq, lastIncluded.Seq)
	}

	// Drain remaining pages via since_seq=next_seq and check for gaps/duplicates.
	got := append([]mcp.SwarmBoardEntry{}, p1.Entries...)
	cursor := p1.NextSeq
	pages := 1
	for {
		remaining := make([]mcp.SwarmBoardEntry, 0, len(all))
		for _, e := range all {
			if e.Seq > cursor {
				remaining = append(remaining, e)
			}
		}
		if len(remaining) == 0 {
			t.Fatalf("drain stalled: has_more was set but cursor=%d has no remaining entries", cursor)
		}
		sc.boardEntries = remaining
		sc.boardNextSeq = remaining[len(remaining)-1].Seq
		res := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"since_seq": cursor, "limit": 8})
		if res.IsError {
			t.Fatalf("page %d ace_swarm_board failed: %+v", pages+1, res)
		}
		if sc.lastReadBoardSinceSeq != cursor {
			t.Fatalf("page %d ReadBoard since_seq=%d, want %d", pages+1, sc.lastReadBoardSinceSeq, cursor)
		}
		raw := res.Content[0].Text
		if len(raw) > mcp.DefaultSwarmBoardMaxBytes {
			t.Fatalf("page %d payload %d bytes exceeds budget %d", pages+1, len(raw), mcp.DefaultSwarmBoardMaxBytes)
		}
		p, obj := decodeBoard(raw)
		if len(p.Entries) == 0 {
			t.Fatalf("page %d returned no entries", pages+1)
		}
		got = append(got, p.Entries...)
		pages++
		if !p.HasMore {
			if _, present := obj["has_more"]; present {
				t.Fatalf("final page must omit has_more: %s", raw)
			}
			if p.NextSeq != remaining[len(remaining)-1].Seq {
				t.Fatalf("final page next_seq=%d want %d", p.NextSeq, remaining[len(remaining)-1].Seq)
			}
			break
		}
		if p.NextSeq != p.Entries[len(p.Entries)-1].Seq {
			t.Fatalf("page %d next_seq=%d want last included seq=%d", pages, p.NextSeq, p.Entries[len(p.Entries)-1].Seq)
		}
		cursor = p.NextSeq
		if pages > 16 {
			t.Fatalf("pagination did not converge after %d pages", pages)
		}
	}
	if pages < 2 {
		t.Fatalf("expected multi-page pagination, got %d page(s)", pages)
	}
	if len(got) != len(all) {
		t.Fatalf("collected %d entries across %d pages, want %d", len(got), pages, len(all))
	}
	for i, e := range got {
		if e.Seq != all[i].Seq {
			t.Fatalf("resumed entry %d seq=%d want %d (gap or duplicate)", i, e.Seq, all[i].Seq)
		}
	}
	// S3: a single entry larger than the budget is still returned (progress guarantee)
	// with next_seq equal to its own seq and has_more=true while more entries follow.
	bigEntry := mkEntry(100, mcp.DefaultSwarmBoardMaxBytes+200)
	sc.boardEntries = []mcp.SwarmBoardEntry{bigEntry, mkEntry(101, 10)}
	sc.boardNextSeq = 101
	resBig := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"limit": 8})
	if resBig.IsError {
		t.Fatalf("oversized single entry failed: %+v", resBig)
	}
	bigP, bigObj := decodeBoard(resBig.Content[0].Text)
	if len(bigP.Entries) != 1 || bigP.Entries[0].Seq != 100 || bigP.NextSeq != 100 || !bigP.HasMore {
		t.Fatalf("oversized entry page = %+v, want single seq=100 next_seq=100 has_more=true", bigP)
	}
	if string(bigObj["has_more"]) != "true" {
		t.Fatalf("oversized entry page must emit has_more=true: %s", resBig.Content[0].Text)
	}

	// S4: an oversized entry that is the last entry is returned with has_more omitted.
	sc.boardEntries = []mcp.SwarmBoardEntry{bigEntry}
	sc.boardNextSeq = 100
	resLast := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"limit": 8})
	if resLast.IsError {
		t.Fatalf("oversized last entry failed: %+v", resLast)
	}
	lastP, lastObj := decodeBoard(resLast.Content[0].Text)
	if len(lastP.Entries) != 1 || lastP.Entries[0].Seq != 100 || lastP.NextSeq != 100 || lastP.HasMore {
		t.Fatalf("oversized last entry page = %+v, want single seq=100 next_seq=100", lastP)
	}
	if _, present := lastObj["has_more"]; present {
		t.Fatalf("oversized last entry must omit has_more: %s", resLast.Content[0].Text)
	}

	// S5: an entry whose serialized payload exactly equals the budget is not truncated.
	exact := mkEntry(7, 64)
	for {
		blob, merr := json.Marshal(mcp.SwarmBoardResponse{Entries: []mcp.SwarmBoardEntry{exact}, NextSeq: 7})
		if merr != nil {
			t.Fatalf("marshal probe entry: %v", merr)
		}
		if len(blob) == mcp.DefaultSwarmBoardMaxBytes {
			break
		}
		if len(blob) > mcp.DefaultSwarmBoardMaxBytes {
			t.Fatalf("probe entry overshot budget: %d > %d", len(blob), mcp.DefaultSwarmBoardMaxBytes)
		}
		// Detail is a run of plain 'd' bytes, so each added byte grows the payload by one.
		exact.Detail += strings.Repeat("d", mcp.DefaultSwarmBoardMaxBytes-len(blob))
	}
	sc.boardEntries = []mcp.SwarmBoardEntry{exact}
	sc.boardNextSeq = 7
	resExact := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"limit": 8})
	if resExact.IsError {
		t.Fatalf("exact-budget entry failed: %+v", resExact)
	}
	exactP, exactObj := decodeBoard(resExact.Content[0].Text)
	if len(exactP.Entries) != 1 || exactP.Entries[0].Seq != 7 || exactP.NextSeq != 7 || exactP.HasMore {
		t.Fatalf("exact-budget page = %+v, want single seq=7 next_seq=7 without has_more", exactP)
	}
	if _, present := exactObj["has_more"]; present {
		t.Fatalf("exact-budget response must omit has_more: %s", resExact.Content[0].Text)
	}
	if len(resExact.Content[0].Text) != mcp.DefaultSwarmBoardMaxBytes {
		t.Fatalf("exact-budget payload = %d bytes, want %d", len(resExact.Content[0].Text), mcp.DefaultSwarmBoardMaxBytes)
	}

	// S6: small boards keep ReadBoard's next_seq and never emit has_more.
	sc.boardEntries = []mcp.SwarmBoardEntry{mkEntry(2, 10), mkEntry(5, 10)}
	sc.boardNextSeq = 5
	resSmall := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{"since_seq": 1, "limit": 10})
	if resSmall.IsError {
		t.Fatalf("small board failed: %+v", resSmall)
	}
	smallP, smallObj := decodeBoard(resSmall.Content[0].Text)
	if len(smallP.Entries) != 2 || smallP.NextSeq != 5 || smallP.HasMore {
		t.Fatalf("small board = %+v, want 2 entries next_seq=5 without has_more", smallP)
	}
	if _, present := smallObj["has_more"]; present {
		t.Fatalf("small board must omit has_more: %s", resSmall.Content[0].Text)
	}
	if sc.lastReadBoardSinceSeq != 1 || sc.lastReadBoardLimit != 10 {
		t.Fatalf("small board ReadBoard cursor: since=%d limit=%d", sc.lastReadBoardSinceSeq, sc.lastReadBoardLimit)
	}

	// S7: the empty-board payload stays byte-identical for existing callers/tests.
	sc.boardEntries = nil
	sc.boardNextSeq = 0
	resEmpty := callMCPToolRPC(t, srv, sid, "ace_swarm_board", map[string]any{})
	if resEmpty.IsError || resEmpty.Content[0].Text != `{"entries":[],"next_seq":0}` {
		t.Fatalf("empty ace_swarm_board = %+v, want {\"entries\":[],\"next_seq\":0}", resEmpty)
	}
}

func TestPlanSwarmGuardPerTurnFreshnessAndZeroWastedSwarms(t *testing.T) {
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	wt := t.TempDir()
	proj := "demo-proj"

	newGuardSrv := func(t *testing.T, withSwarm bool) (*mcp.Server, *stubFlowController, *stubSwarmController) {
		t.Helper()
		fc := &stubFlowController{}
		sc := &stubSwarmController{}
		broker := policy.NewBroker(&config.DaemonConfig{})
		opts := []mcp.Option{mcp.WithFlowController(fc)}
		if withSwarm {
			opts = append(opts, mcp.WithSwarmController(sc))
		}
		srv := mcp.NewServer(nil, nil, broker, opts...)
		if errs := srv.ExtraToolErrors(); len(errs) != 0 {
			t.Fatalf("unexpected ExtraToolErrors: %v", errs)
		}
		return srv, fc, sc
	}
	regGuard := func(t *testing.T, srv *mcp.Server, sid, mode string, mutate func(*mcp.SessionState)) *mcp.SessionState {
		t.Helper()
		pid := proj
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &pid,
				WorktreePath:     wt,
				Mode:             mode,
				EditStrategyMode: edit.ModeFuzzy4Stage,
			},
			Profile:     stdProf,
			TurnSeq:     1,
			Interactive: true,
		}
		if mutate != nil {
			mutate(st)
		}
		if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		return st
	}
	agentCreateArgs := func() map[string]any {
		return map[string]any{
			"title": "Implement guarded feature",
			"nodes": []map[string]any{{
				"id": "impl", "kind": "agent", "title": "Implement", "prompt_spec": "implement the change",
			}},
		}
	}
	execOnlyCreateArgs := func() map[string]any {
		return map[string]any{
			"title": "Exec-only prep wave",
			"nodes": []map[string]any{{
				"id": "prep", "kind": "exec", "title": "Prep", "prompt_spec": "go build ./...",
			}},
		}
	}
	agentAddNodesArgs := func(runID string) map[string]any {
		args := map[string]any{
			"nodes": []map[string]any{{
				"id": "fix1", "kind": "agent", "title": "Fix wave", "prompt_spec": "fix the review findings",
			}},
		}
		if runID != "" {
			args["run_id"] = runID
		}
		return args
	}
	startSwarmWithPreset := func(t *testing.T, srv *mcp.Server, sid, preset string) mcp.CallToolResult {
		t.Helper()
		return callMCPToolRPC(t, srv, sid, "ace_swarm_start", map[string]any{
			"goal":   "scope the change",
			"preset": preset,
			"wait":   false,
		})
	}
	mustBlock := func(t *testing.T, res mcp.CallToolResult, label string) {
		t.Helper()
		if !res.IsError || len(res.Content) == 0 {
			t.Fatalf("%s: expected plan-swarm gate denial, got %+v", label, res)
		}
		text := res.Content[0].Text
		for _, want := range []string{"ace_swarm_start", `preset="plan"`, `preset="explore"`, `kind="agent"`} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s: denial %q missing %q", label, text, want)
			}
		}
	}

	planKey := "plan:" + proj
	planScope := func(st *mcp.SessionState) *mcp.PlanScopeState {
		return st.PlanScopes[planKey]
	}
	reviewScope := func(st *mcp.SessionState) *mcp.ReviewScopeState {
		for _, rs := range st.ReviewScopes {
			if rs != nil {
				return rs
			}
		}
		return nil
	}
	flowAgentGen := func(st *mcp.SessionState) int {
		for _, fs := range st.FlowScopes {
			if fs != nil && fs.AgentFlowGen > 0 {
				return fs.AgentFlowGen
			}
		}
		return 0
	}

	// S1: a fresh act turn with no plan/explore swarm credit blocks every agent-bearing launch
	// (explicit kind and omitted kind, which normalizes to agent) with zero flow side effects.
	t.Run("S1_new_act_turn_blocks_agent_and_omitted_kind", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s1-act"
		st := regGuard(t, srv, sid, "act", nil)

		cases := []struct {
			name string
			args map[string]any
		}{
			{"explicit_agent_kind", agentCreateArgs()},
			{"omitted_kind_normalizes_to_agent", map[string]any{
				"title": "Omitted kind normalizes to agent",
				"nodes": []map[string]any{{
					"id": "impl", "title": "Implement", "prompt_spec": "implement the change",
				}},
			}},
		}
		for _, tc := range cases {
			mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", tc.args), tc.name)
		}
		if fc.createCalls.Load() != 0 || fc.addNodesCalls.Load() != 0 || fc.cancelCalls.Load() != 0 || fc.actionCalls.Load() != 0 {
			t.Fatalf("blocked ace_flow_create caused flow side effects: create=%d add=%d cancel=%d action=%d",
				fc.createCalls.Load(), fc.addNodesCalls.Load(), fc.cancelCalls.Load(), fc.actionCalls.Load())
		}
		if sc.totalCalls() != 0 {
			t.Fatalf("blocked ace_flow_create caused swarm calls: %d", sc.totalCalls())
		}
		if len(st.PlanScopes) != 0 || flowAgentGen(st) != 0 {
			t.Fatalf("blocked ace_flow_create mutated credit state: plans=%v agent=%d",
				st.PlanScopes, flowAgentGen(st))
		}
	})

	// S2: a same-turn plan/explore swarm unlocks ace_flow_create, classified from
	// StartRun's info.Kind/info.Preset even when the caller omits kind and preset.
	t.Run("S2_same_turn_plan_swarm_unlocks_flow_create", func(t *testing.T) {
		for _, tc := range []struct{ kind, preset string }{{"plan", "plan"}, {"explore", "explore"}} {
			srv, fc, sc := newGuardSrv(t, true)
			sid := "s2-" + tc.kind
			st := regGuard(t, srv, sid, "act", nil)

			mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "pre_swarm_"+tc.kind)

			sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-s2-" + tc.kind, Kind: tc.kind, Preset: tc.preset, Status: "running", Members: []mcp.SwarmMemberInfo{}}
			if res := callMCPToolRPC(t, srv, sid, "ace_swarm_start", map[string]any{"goal": "scope the change", "wait": false}); res.IsError {
				t.Fatalf("%s: ace_swarm_start failed: %+v", tc.kind, res)
			}
			if sc.lastStart.Kind != "" || sc.lastStart.Preset != "" {
				t.Fatalf("%s: caller must omit kind/preset, got kind=%q preset=%q", tc.kind, sc.lastStart.Kind, sc.lastStart.Preset)
			}
			if ps := planScope(st); ps == nil || ps.Gen != st.TurnGen || ps.Kind != tc.kind {
				t.Fatalf("%s: swarm credit not booked from info: ps=%+v turnGen=%d", tc.kind, ps, st.TurnGen)
			}

			if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
				t.Fatalf("%s: ace_flow_create after same-turn plan swarm failed: %+v", tc.kind, res)
			}
			if fc.createCalls.Load() != 1 || sc.startCalls.Load() != 1 {
				t.Fatalf("%s: createCalls=%d startCalls=%d, want 1/1", tc.kind, fc.createCalls.Load(), sc.startCalls.Load())
			}
		}
	})

	// S3: an ask_plan plan swarm carries forward across ask_plan turns, survives a UI mode
	// patch ask_plan -> act, unlocks the first act turn with zero wasted swarms, and the
	// following act follow-up reply is blocked again.
	t.Run("S3_ask_plan_carry_forward_across_multi_turn_and_ui_patch_act", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s3-ask-plan"
		st := regGuard(t, srv, sid, "ask_plan", nil)

		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("ask_plan ace_swarm_start failed: %+v", res)
		}
		if ps := planScope(st); ps == nil || !ps.FromAskPlan || ps.Gen != 1 || ps.Kind != "plan" {
			t.Fatalf("ask_plan credit not recorded: ps=%+v", ps)
		}

		// Turn 2 (still ask_plan): the unconsumed credit survives the turn hop.
		if !srv.AdvanceTurnWithMode(sid, 2, "ask_plan") {
			t.Fatal("AdvanceTurnWithMode(2, ask_plan) failed")
		}
		if ps := planScope(st); ps == nil || ps.Gen != st.TurnGen {
			t.Fatalf("ask_plan credit dropped on turn hop: ps=%+v turnGen=%d", ps, st.TurnGen)
		}

		// UI mode patch ask_plan -> act leaves the credit and the turn generation untouched.
		genBeforePatch := st.TurnGen
		if !srv.UpdateSessionPolicy(sid, func(p *policy.SessionContext) { p.Mode = "act" }) {
			t.Fatal("UpdateSessionPolicy(mode=act) failed")
		}
		if ps := planScope(st); st.Policy.Mode != "act" || st.TurnGen != genBeforePatch || ps == nil || ps.Gen != genBeforePatch {
			t.Fatalf("UI mode patch mutated generations: mode=%q turn=%d ps=%+v want %d",
				st.Policy.Mode, st.TurnGen, ps, genBeforePatch)
		}

		// Turn 3 (act): the ask_plan credit carries into the first act turn.
		if !srv.AdvanceTurnWithMode(sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3, act) failed")
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("act turn 3 ace_flow_create failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("act turn 3 createCalls=%d, want 1", fc.createCalls.Load())
		}
		if sc.startCalls.Load() != 1 {
			t.Fatalf("zero-wasted-swarm violated: startCalls=%d, want 1", sc.startCalls.Load())
		}
		if ps := planScope(st); ps == nil || !ps.Consumed {
			t.Fatalf("act turn 3 launch must consume the carried ask_plan credit: ps=%+v", ps)
		}

		// Turn 4 (act follow-up reply): no fresh swarm, so the launch is blocked again.
		if !srv.AdvanceTurnWithMode(sid, 4, "act") {
			t.Fatal("AdvanceTurnWithMode(4, act) failed")
		}
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "act_turn4_followup")
		if fc.createCalls.Load() != 1 || sc.startCalls.Load() != 1 {
			t.Fatalf("act turn 4 side effects: createCalls=%d startCalls=%d, want 1/1", fc.createCalls.Load(), sc.startCalls.Load())
		}
	})

	// S4: an unused explicit plan/explore swarm in act carries exactly one act->act hop and
	// then expires if still unused; an unused ask_plan->act credit crosses exactly one mode
	// boundary and never hops a second time.
	t.Run("S4_unused_plan_and_explore_carry_once_not_twice", func(t *testing.T) {
		// (a) unused plan credit carries one hop and unlocks turn 2.
		srvA, fcA, scA := newGuardSrv(t, true)
		stA := regGuard(t, srvA, "s4a-plan", "act", nil)
		if res := startSwarmWithPreset(t, srvA, "s4a-plan", "plan"); res.IsError {
			t.Fatalf("act ace_swarm_start(plan) failed: %+v", res)
		}
		if ps := planScope(stA); ps == nil || ps.FromAskPlan || ps.Kind != "plan" {
			t.Fatalf("act plan credit mislabeled: ps=%+v", ps)
		}
		srvA.AdvanceTurnWithMode("s4a-plan", 2, "act")
		if res := callMCPToolRPC(t, srvA, "s4a-plan", "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("carried plan credit must unlock turn 2: %+v", res)
		}
		if fcA.createCalls.Load() != 1 || scA.startCalls.Load() != 1 {
			t.Fatalf("turn 2 side effects: create=%d start=%d, want 1/1", fcA.createCalls.Load(), scA.startCalls.Load())
		}

		// (b) the same credit never carries a second act->act hop while still unused.
		srvB, fcB, scB := newGuardSrv(t, true)
		regGuard(t, srvB, "s4b-plan", "act", nil)
		if res := startSwarmWithPreset(t, srvB, "s4b-plan", "plan"); res.IsError {
			t.Fatalf("act ace_swarm_start(plan) failed: %+v", res)
		}
		srvB.AdvanceTurnWithMode("s4b-plan", 2, "act")
		srvB.AdvanceTurnWithMode("s4b-plan", 3, "act")
		mustBlock(t, callMCPToolRPC(t, srvB, "s4b-plan", "ace_flow_create", agentCreateArgs()), "unused_plan_turn3")
		if fcB.createCalls.Load() != 0 || scB.startCalls.Load() != 1 {
			t.Fatalf("turn 3 side effects: create=%d start=%d, want 0/1", fcB.createCalls.Load(), scB.startCalls.Load())
		}

		// (c) an unused explore credit in act carries forward once: it unlocks turn 2.
		srvC, fcC, _ := newGuardSrv(t, true)
		regGuard(t, srvC, "s4c-explore", "act", nil)
		if res := startSwarmWithPreset(t, srvC, "s4c-explore", "explore"); res.IsError {
			t.Fatalf("act ace_swarm_start(explore) failed: %+v", res)
		}
		srvC.AdvanceTurnWithMode("s4c-explore", 2, "act")
		if res := callMCPToolRPC(t, srvC, "s4c-explore", "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("carried explore credit must unlock turn 2: %+v", res)
		}
		if fcC.createCalls.Load() != 1 {
			t.Fatalf("explore carry turn 2 createCalls=%d, want 1", fcC.createCalls.Load())
		}

		// (d) the same unused explore credit never reaches turn 3.
		srvD, fcD, _ := newGuardSrv(t, true)
		regGuard(t, srvD, "s4d-explore", "act", nil)
		if res := startSwarmWithPreset(t, srvD, "s4d-explore", "explore"); res.IsError {
			t.Fatalf("act ace_swarm_start(explore) failed: %+v", res)
		}
		srvD.AdvanceTurnWithMode("s4d-explore", 2, "act")
		srvD.AdvanceTurnWithMode("s4d-explore", 3, "act")
		mustBlock(t, callMCPToolRPC(t, srvD, "s4d-explore", "ace_flow_create", agentCreateArgs()), "explore_turn3_expired")
		if fcD.createCalls.Load() != 0 {
			t.Fatalf("explore carry leaked a turn 3 create: %d", fcD.createCalls.Load())
		}

		// (e) an unused ask_plan credit crosses into the first act turn but must not hop a
		// second time into the following act turn.
		srvE, fcE, _ := newGuardSrv(t, true)
		stE := regGuard(t, srvE, "s4e-ask-plan", "ask_plan", nil)
		if res := startSwarmWithPreset(t, srvE, "s4e-ask-plan", "plan"); res.IsError {
			t.Fatalf("ask_plan ace_swarm_start(plan) failed: %+v", res)
		}
		if !srvE.UpdateSessionPolicy("s4e-ask-plan", func(p *policy.SessionContext) { p.Mode = "act" }) {
			t.Fatal("UpdateSessionPolicy(mode=act) failed")
		}
		srvE.AdvanceTurnWithMode("s4e-ask-plan", 2, "act")
		if ps := planScope(stE); ps == nil || ps.Gen != stE.TurnGen || ps.FromAskPlan {
			t.Fatalf("ask_plan->act carry misbooked: ps=%+v turn=%d", ps, stE.TurnGen)
		}
		srvE.AdvanceTurnWithMode("s4e-ask-plan", 3, "act")
		if ps := planScope(stE); ps != nil && ps.Gen == stE.TurnGen {
			t.Fatalf("ask_plan->act credit hopped a second time: ps=%+v turn=%d", ps, stE.TurnGen)
		}
		mustBlock(t, callMCPToolRPC(t, srvE, "s4e-ask-plan", "ace_flow_create", agentCreateArgs()), "ask_plan_act_turn3_expired")
		if fcE.createCalls.Load() != 0 {
			t.Fatalf("ask_plan->act carry leaked a second-hop create: %d", fcE.createCalls.Load())
		}
	})

	// S5: an unconsumed review swarm carries once and authorizes ace_flow_add_nodes only;
	// it never authorizes ace_flow_create and expires after the consuming wave.
	t.Run("S5_unconsumed_review_swarm_carries_once_for_add_nodes_only", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s5-review"
		st := regGuard(t, srv, sid, "act", nil)

		fc.runInfo.Nodes = []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &proj, WorktreePath: wt, Status: "done"}}
		sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-s5-review", Kind: "review", Preset: "review", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srv, sid, "review"); res.IsError {
			t.Fatalf("review ace_swarm_start failed: %+v", res)
		}
		if rs := reviewScope(st); rs == nil || rs.Gen != 1 || planScope(st) != nil {
			t.Fatalf("review credit misbooked: review=%+v plan=%+v", rs, planScope(st))
		}

		// The unconsumed review credit carries across exactly one turn advance.
		srv.AdvanceTurnWithMode(sid, 2, "act")

		// It never authorizes ace_flow_create.
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "review_create_denied")
		if fc.createCalls.Load() != 0 {
			t.Fatalf("review credit leaked a create: %d", fc.createCalls.Load())
		}

		// It authorizes a review-fix ace_flow_add_nodes wave.
		origS5 := sid
		fc.runInfo.OriginSessionID = &origS5
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")); res.IsError {
			t.Fatalf("carried review credit must unlock ace_flow_add_nodes: %+v", res)
		}
		if rs := reviewScope(st); fc.addNodesCalls.Load() != 1 || rs == nil || !rs.Consumed {
			t.Fatalf("add_nodes did not consume the review credit: calls=%d rs=%+v", fc.addNodesCalls.Load(), rs)
		}

		// A further turn advance drops the consumed review credit.
		srv.AdvanceTurnWithMode(sid, 3, "act")
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")), "review_consumed_add_nodes")
		if fc.addNodesCalls.Load() != 1 || fc.createCalls.Load() != 0 {
			t.Fatalf("post-consumption side effects: add=%d create=%d, want 1/0", fc.addNodesCalls.Load(), fc.createCalls.Load())
		}
	})

	// S6: a follow-up act reply after a completed flow blocks both ace_flow_create and
	// ace_flow_add_nodes until a fresh plan/explore swarm runs in the new turn.
	t.Run("S6_followup_act_reply_after_flow_blocks_both_create_and_add_nodes", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s6-followup"
		regGuard(t, srv, sid, "act", nil)

		sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-s6-1", Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("turn 1 plan swarm failed: %+v", res)
		}
		sc.startResp = nil
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("turn 1 ace_flow_create failed: %+v", res)
		}
		// Drive the run to a terminal completed state.
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_wait", map[string]any{"timeout_sec": 5}); res.IsError ||
			!strings.Contains(res.Content[0].Text, `"status":"completed"`) {
			t.Fatalf("ace_flow_wait failed: %+v", res)
		}
		fc.runInfo.Status = "completed"

		// A follow-up act reply opens a new turn generation with no fresh swarm.
		srv.AdvanceTurnWithMode(sid, 2, "act")

		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "followup_create")
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")), "followup_add_nodes_explicit_run")
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("")), "followup_add_nodes_default_run")
		if fc.createCalls.Load() != 1 || fc.addNodesCalls.Load() != 0 || fc.cancelCalls.Load() != 0 || fc.actionCalls.Load() != 0 {
			t.Fatalf("follow-up blocks had side effects: create=%d add=%d cancel=%d action=%d",
				fc.createCalls.Load(), fc.addNodesCalls.Load(), fc.cancelCalls.Load(), fc.actionCalls.Load())
		}
		if fc.runInfo.Status != "completed" {
			t.Fatalf("terminal run mutated: %q", fc.runInfo.Status)
		}

		// A fresh plan swarm in the follow-up turn re-grants credit for the same add_nodes call.
		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("turn 2 plan swarm failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")); res.IsError {
			t.Fatalf("ace_flow_add_nodes after fresh plan swarm failed: %+v", res)
		}
		if fc.addNodesCalls.Load() != 1 || fc.createCalls.Load() != 1 {
			t.Fatalf("post-regrant side effects: add=%d create=%d, want 1/1", fc.addNodesCalls.Load(), fc.createCalls.Load())
		}
	})

	// S7: same-turn fix waves and an exec-only prep wave never waste a swarm, and an
	// exec-only wave neither consumes plan credit nor sets AgentFlowGen.
	t.Run("S7_same_turn_fix_waves_and_exec_prep_wave_zero_wasted_swarms", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s7-waves"
		st := regGuard(t, srv, sid, "act", nil)

		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("plan swarm failed: %+v", res)
		}
		// Wave 0: exec-only prep wave is exempt and must not touch the credit ledger.
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", execOnlyCreateArgs()); res.IsError {
			t.Fatalf("exec-only prep wave failed: %+v", res)
		}
		if ps := planScope(st); (ps != nil && ps.Consumed) || flowAgentGen(st) != 0 {
			t.Fatalf("exec-only wave touched the ledger: ps=%+v agentFlowGen=%d", ps, flowAgentGen(st))
		}
		// Wave 1: the agent wave still consumes the same turn's plan credit.
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("agent wave after exec prep failed: %+v", res)
		}
		// Same-turn agent fix wave via ace_flow_add_nodes.
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")); res.IsError {
			t.Fatalf("same-turn fix wave failed: %+v", res)
		}
		if fc.createCalls.Load() != 2 || fc.addNodesCalls.Load() != 1 || sc.startCalls.Load() != 1 {
			t.Fatalf("same-turn wave counts: create=%d add=%d start=%d, want 2/1/1",
				fc.createCalls.Load(), fc.addNodesCalls.Load(), sc.startCalls.Load())
		}

		// Control: with no swarm credit at all, an exec-only wave grants nothing.
		srvC, fcC, scC := newGuardSrv(t, true)
		regGuard(t, srvC, "s7-exec-only", "act", nil)
		if res := callMCPToolRPC(t, srvC, "s7-exec-only", "ace_flow_create", execOnlyCreateArgs()); res.IsError {
			t.Fatalf("exec-only wave without credit failed: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srvC, "s7-exec-only", "ace_flow_create", agentCreateArgs()), "agent_after_creditless_exec")
		mustBlock(t, callMCPToolRPC(t, srvC, "s7-exec-only", "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")), "add_nodes_after_creditless_exec")
		if fcC.createCalls.Load() != 1 || fcC.addNodesCalls.Load() != 0 || scC.startCalls.Load() != 0 {
			t.Fatalf("creditless exec control side effects: create=%d add=%d start=%d, want 1/0/0",
				fcC.createCalls.Load(), fcC.addNodesCalls.Load(), scC.startCalls.Load())
		}
	})

	// S8: only allowlisted swarm statuses grant credit: failed/canceled/empty/unknown
	// snapshots grant nothing from ace_swarm_start or ace_swarm_wait, while done and
	// partial_done snapshots grant credit for the current turn.
	t.Run("S8_status_allowlist_grants_done_and_partial_done_only", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s8-status"
		st := regGuard(t, srv, sid, "act", nil)

		burned := map[string]bool{}
		for i, status := range []string{"failed", "canceled", "", "completed"} {
			startRunID := fmt.Sprintf("swarm-s8-start-%d", i)
			waitRunID := fmt.Sprintf("swarm-s8-wait-%d", i)
			origin := sid
			sc.startResp = &mcp.SwarmRunInfo{ID: startRunID, Kind: "explore", Preset: "explore", Status: status, Members: []mcp.SwarmMemberInfo{}}
			if res := startSwarmWithPreset(t, srv, sid, "explore"); res.IsError {
				t.Fatalf("start status=%q should still return a snapshot: %+v", status, res)
			}
			mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "start_"+status)

			sc.waitResp = &mcp.SwarmRunInfo{ID: waitRunID, OriginSessionID: &origin, Kind: "explore", Preset: "explore", Status: status, Members: []mcp.SwarmMemberInfo{}}
			if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": waitRunID, "timeout_sec": 5}); res.IsError {
				t.Fatalf("wait status=%q should still return a snapshot: %+v", status, res)
			}
			mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "wait_"+status)
			if ps := planScope(st); (ps != nil && ps.Gen != 0) || flowAgentGen(st) != 0 {
				t.Fatalf("status=%q booked credit: ps=%+v agent=%d", status, ps, flowAgentGen(st))
			}
			// Only a failed/canceled wait burns the run id (revoke); every other status burns
			// nothing, and no status ever grants credit.
			if status == "failed" || status == "canceled" {
				burned[waitRunID] = true
			}
			if len(st.CreditedSwarmRunIDs) != len(burned) {
				t.Fatalf("status=%q credited run ids=%v, want %v", status, st.CreditedSwarmRunIDs, burned)
			}
			for id := range burned {
				if !st.CreditedSwarmRunIDs[id] {
					t.Fatalf("status=%q run id %q not burned: %v", status, id, st.CreditedSwarmRunIDs)
				}
			}
			if st.CreditedSwarmRunIDs[startRunID] {
				t.Fatalf("status=%q start snapshot burned run id %q: %v", status, startRunID, st.CreditedSwarmRunIDs)
			}
		}
		if fc.createCalls.Load() != 0 {
			t.Fatalf("no-credit swarm statuses leaked creates: %d", fc.createCalls.Load())
		}

		// Positive control: an ace_swarm_wait snapshot with status "done" for a run started in
		// an earlier turn grants credit for the new turn.
		srv.AdvanceTurnWithMode(sid, 2, "act")
		doneOrigin := sid
		sc.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s8-wait-done", OriginSessionID: &doneOrigin, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": "swarm-s8-wait-done", "timeout_sec": 5}); res.IsError {
			t.Fatalf("ace_swarm_wait done failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("ace_flow_create after wait done failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("wait done createCalls=%d, want 1", fc.createCalls.Load())
		}

		// partial_done is credible from both ace_swarm_start and ace_swarm_wait.
		srvP, fcP, scP := newGuardSrv(t, true)
		const sidP = "s8-partial-done"
		regGuard(t, srvP, sidP, "act", nil)
		scP.startResp = &mcp.SwarmRunInfo{ID: "swarm-s8-start-partial", Kind: "plan", Preset: "plan", Status: "partial_done", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srvP, sidP, "plan"); res.IsError {
			t.Fatalf("start partial_done failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srvP, sidP, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("start partial_done must grant credit: %+v", res)
		}
		if fcP.createCalls.Load() != 1 {
			t.Fatalf("start partial_done createCalls=%d, want 1", fcP.createCalls.Load())
		}

		srvP.AdvanceTurnWithMode(sidP, 2, "act")
		originP := sidP
		scP.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s8-wait-partial", OriginSessionID: &originP, Kind: "explore", Preset: "explore", Status: "partial_done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvP, sidP, "ace_swarm_wait", map[string]any{"run_id": "swarm-s8-wait-partial", "timeout_sec": 5}); res.IsError {
			t.Fatalf("wait partial_done failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srvP, sidP, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("wait partial_done must grant credit: %+v", res)
		}
		if fcP.createCalls.Load() != 2 {
			t.Fatalf("wait partial_done createCalls=%d, want 2", fcP.createCalls.Load())
		}
	})

	// S9: a duplicate AdvanceTurnWithMode for the same turnSeq is idempotent (no TurnGen bump,
	// no dropped credit, no second per-turn reset), while a new turnSeq resets once and drops
	// the one-turn carry-forward.
	t.Run("S9_duplicate_same_turn_seq_advance_is_idempotent", func(t *testing.T) {
		srv, fc, _ := newGuardSrv(t, true)
		const sid = "s9-dup"
		st := regGuard(t, srv, sid, "act", nil)

		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("plan swarm failed: %+v", res)
		}
		if !srv.AdvanceTurnWithMode(sid, 5, "act") {
			t.Fatal("first AdvanceTurnWithMode(5, act) failed")
		}
		genAfterFirst := st.TurnGen

		// Mutate per-turn state so a second (bogus) reset would be observable.
		st.PlanRecorded = true
		st.ToolStepsUsed = 7
		st.SwarmPostCount = 3

		if !srv.AdvanceTurnWithMode(sid, 5, "act") {
			t.Fatal("duplicate AdvanceTurnWithMode(5, act) failed")
		}
		if st.TurnGen != genAfterFirst {
			t.Fatalf("duplicate same-turn-seq advance bumped TurnGen: %d -> %d", genAfterFirst, st.TurnGen)
		}
		if ps := planScope(st); ps == nil || ps.Gen != genAfterFirst {
			t.Fatalf("duplicate advance dropped the carried credit: ps=%+v want %d", ps, genAfterFirst)
		}
		if !st.PlanRecorded || st.ToolStepsUsed != 7 || st.SwarmPostCount != 3 {
			t.Fatalf("duplicate advance re-ran the per-turn reset: planRecorded=%v steps=%d posts=%d",
				st.PlanRecorded, st.ToolStepsUsed, st.SwarmPostCount)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("ace_flow_create after duplicate advance failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("createCalls=%d, want 1", fc.createCalls.Load())
		}

		// A genuinely new turnSeq resets once and drops the one-turn carry-forward.
		srvB, fcB, _ := newGuardSrv(t, true)
		const sidB = "s9-dup-next"
		stB := regGuard(t, srvB, sidB, "act", nil)
		if res := startSwarmWithPreset(t, srvB, sidB, "plan"); res.IsError {
			t.Fatalf("plan swarm failed: %+v", res)
		}
		srvB.AdvanceTurnWithMode(sidB, 5, "act")
		srvB.AdvanceTurnWithMode(sidB, 5, "act")
		genB := stB.TurnGen
		if !srvB.AdvanceTurnWithMode(sidB, 6, "act") {
			t.Fatal("AdvanceTurnWithMode(6, act) failed")
		}
		if stB.TurnGen != genB+1 {
			t.Fatalf("new turnSeq TurnGen=%d, want %d", stB.TurnGen, genB+1)
		}
		mustBlock(t, callMCPToolRPC(t, srvB, sidB, "ace_flow_create", agentCreateArgs()), "new_turnseq_drops_carry")
		if fcB.createCalls.Load() != 0 {
			t.Fatalf("new turnSeq leaked a create: %d", fcB.createCalls.Load())
		}
	})

	// S10: the guard is skipped when no swarm controller is wired and for ephemeral sessions,
	// without disturbing the pre-existing ephemeral swarm tool-visibility rules.
	t.Run("S10_nil_swarm_controller_and_ephemeral_session_skip_guard", func(t *testing.T) {
		// (a) no swarm controller wired: the gate is skipped entirely.
		srv, fc, _ := newGuardSrv(t, false)
		regGuard(t, srv, "s10-nil-swarm", "act", nil)
		if res := callMCPToolRPC(t, srv, "s10-nil-swarm", "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("agent flow without a swarm controller failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("nil swarm controller createCalls=%d, want 1", fc.createCalls.Load())
		}

		// (b) ephemeral session with a wired swarm controller: the gate is skipped and the
		// five swarm control tools stay hidden/refused.
		srvE, fcE, scE := newGuardSrv(t, true)
		const sidE = "s10-ephemeral"
		regGuard(t, srvE, sidE, "act", func(st *mcp.SessionState) {
			st.EphemeralNoSessionRow = true
			st.Interactive = false
		})
		if res := callMCPToolRPC(t, srvE, sidE, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("ephemeral agent flow failed: %+v", res)
		}
		if fcE.createCalls.Load() != 1 || scE.totalCalls() != 0 {
			t.Fatalf("ephemeral skip: create=%d swarm=%d, want 1/0", fcE.createCalls.Load(), scE.totalCalls())
		}
		names := listMCPToolNamesRPC(t, srvE, sidE)
		for _, hidden := range []string{"ace_swarm_start", "ace_swarm_wait", "ace_swarm_get", "ace_swarm_list", "ace_swarm_control"} {
			if slices.Contains(names, hidden) {
				t.Fatalf("ephemeral session exposes %s: %v", hidden, names)
			}
		}
		if res := callMCPToolRPC(t, srvE, sidE, "ace_swarm_start", map[string]any{"goal": "noop"}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "ephemeral") {
			t.Fatalf("ephemeral ace_swarm_start should be refused: %+v", res)
		}
		if scE.totalCalls() != 0 {
			t.Fatalf("ephemeral ace_swarm_start reached the controller: %d", scE.totalCalls())
		}
	})

	// S11: the flow tool descriptions advertise the pre-plan swarm requirement.
	t.Run("S11_tool_descriptions_advertise_pre_plan_swarm_requirement", func(t *testing.T) {
		srv, _, _ := newGuardSrv(t, true)
		defs := make(map[string]mcp.ToolDefinition)
		for _, def := range srv.ListTools(stdProf) {
			defs[def.Name] = def
		}
		for _, name := range []string{"ace_flow_create", "ace_flow_add_nodes"} {
			desc := defs[name].Description
			for _, want := range []string{"ace_swarm_start", `preset="plan"`, `preset="explore"`, "kind='agent'", "REQUIRES", "in the current turn"} {
				if !strings.Contains(desc, want) {
					t.Fatalf("%s description missing %q: %s", name, want, desc)
				}
			}
		}
		if desc := defs["ace_flow_create"].Description; !strings.Contains(desc, "exec-only/select-only waves") {
			t.Fatalf("ace_flow_create description must document the exec/select exemption: %s", desc)
		}
		if desc := defs["ace_flow_add_nodes"].Description; !strings.Contains(desc, "review/final_review swarm") {
			t.Fatalf("ace_flow_add_nodes description must document the review-swarm credit: %s", desc)
		}
	})

	// S12: replaying an already-credited run ID, or another session's run ID, through
	// ace_swarm_wait grants zero credit.
	t.Run("S12_wait_replay_and_cross_session_denied", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s12-replay"
		st := regGuard(t, srv, sid, "act", nil)

		// Turn 1: a completed plan run grants credit once and is recorded as credited.
		originS12 := sid
		sc.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s12-old", OriginSessionID: &originS12, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": "swarm-s12-old", "timeout_sec": 5}); res.IsError {
			t.Fatalf("first ace_swarm_wait failed: %+v", res)
		}
		if ps := planScope(st); ps == nil || ps.Gen != st.TurnGen || ps.RunID != "swarm-s12-old" || !st.CreditedSwarmRunIDs["swarm-s12-old"] {
			t.Fatalf("wait done credit not booked: ps=%+v turnGen=%d credited=%v", ps, st.TurnGen, st.CreditedSwarmRunIDs)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("turn 1 ace_flow_create failed: %+v", res)
		}

		// Turn 2: replaying the same completed run ID must not re-grant credit.
		srv.AdvanceTurnWithMode(sid, 2, "act")
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": "swarm-s12-old", "timeout_sec": 5}); res.IsError {
			t.Fatalf("replayed ace_swarm_wait should still return a snapshot: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "replayed_wait_run")
		if fc.createCalls.Load() != 1 {
			t.Fatalf("replayed wait run leaked creates: %d, want 1", fc.createCalls.Load())
		}

		// Another session's completed run ID grants nothing here either.
		const crossSID = "s12-cross"
		stCross := regGuard(t, srv, crossSID, "act", nil)
		foreignOrigin := sid
		sc.waitResp = &mcp.SwarmRunInfo{
			ID:              "swarm-s12-foreign",
			OriginSessionID: &foreignOrigin,
			Kind:            "plan",
			Preset:          "plan",
			Status:          "done",
			Members:         []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, srv, crossSID, "ace_swarm_wait", map[string]any{"run_id": "swarm-s12-foreign", "timeout_sec": 5}); res.IsError {
			t.Fatalf("cross-session ace_swarm_wait should still return a snapshot: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srv, crossSID, "ace_flow_create", agentCreateArgs()), "cross_session_wait_run")
		if len(stCross.PlanScopes) != 0 || len(stCross.CreditedSwarmRunIDs) != 0 {
			t.Fatalf("cross-session wait booked credit: plans=%v credited=%v",
				stCross.PlanScopes, stCross.CreditedSwarmRunIDs)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("cross-session wait leaked creates: %d, want 1", fc.createCalls.Load())
		}
	})

	// S13: a running-swarm credit issued by ace_swarm_start is revoked when the run is later
	// observed failed (ace_swarm_wait) or canceled (ace_swarm_control cancel).
	t.Run("S13_wait_failed_or_control_cancel_revokes_running_credit", func(t *testing.T) {
		// (a) ace_swarm_wait reports the run failed.
		srvA, fcA, scA := newGuardSrv(t, true)
		const sidA = "s13-wait-failed"
		stA := regGuard(t, srvA, sidA, "act", nil)
		scA.startResp = &mcp.SwarmRunInfo{ID: "swarm-s13-wait", Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srvA, sidA, "plan"); res.IsError {
			t.Fatalf("running plan swarm start failed: %+v", res)
		}
		if ps := planScope(stA); ps == nil || ps.Gen != stA.TurnGen || ps.RunID != "swarm-s13-wait" {
			t.Fatalf("running swarm credit not booked: ps=%+v turnGen=%d", ps, stA.TurnGen)
		}
		originA := sidA
		scA.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s13-wait", OriginSessionID: &originA, Kind: "plan", Preset: "plan", Status: "failed", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvA, sidA, "ace_swarm_wait", map[string]any{"run_id": "swarm-s13-wait", "timeout_sec": 5}); res.IsError {
			t.Fatalf("failed ace_swarm_wait should still return a snapshot: %+v", res)
		}
		if ps := planScope(stA); ps != nil && (ps.Gen != 0 || ps.RunID != "" || ps.Kind != "") {
			t.Fatalf("failed wait did not revoke credit: ps=%+v", ps)
		}
		mustBlock(t, callMCPToolRPC(t, srvA, sidA, "ace_flow_create", agentCreateArgs()), "wait_failed_revoked")
		if fcA.createCalls.Load() != 0 {
			t.Fatalf("revoked wait credit leaked creates: %d", fcA.createCalls.Load())
		}

		// The revoked run ID stays burned: re-waiting the same run as done grants nothing.
		scA.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s13-wait", OriginSessionID: &originA, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvA, sidA, "ace_swarm_wait", map[string]any{"run_id": "swarm-s13-wait", "timeout_sec": 5}); res.IsError {
			t.Fatalf("re-wait done should still return a snapshot: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srvA, sidA, "ace_flow_create", agentCreateArgs()), "revoked_run_replayed")
		if fcA.createCalls.Load() != 0 {
			t.Fatalf("replayed revoked run leaked creates: %d", fcA.createCalls.Load())
		}

		// (b) ace_swarm_control cancel.
		srvB, fcB, scB := newGuardSrv(t, true)
		const sidB = "s13-control-cancel"
		stB := regGuard(t, srvB, sidB, "act", nil)
		scB.startResp = &mcp.SwarmRunInfo{ID: "swarm-s13-cancel", Kind: "explore", Preset: "explore", Status: "queued", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srvB, sidB, "explore"); res.IsError {
			t.Fatalf("queued explore swarm start failed: %+v", res)
		}
		if ps := planScope(stB); ps == nil || ps.Gen != stB.TurnGen {
			t.Fatalf("queued swarm credit not booked: ps=%+v turnGen=%d", ps, stB.TurnGen)
		}
		if res := callMCPToolRPC(t, srvB, sidB, "ace_swarm_control", map[string]any{
			"run_id": "swarm-s13-cancel",
			"action": "cancel",
		}); res.IsError {
			t.Fatalf("ace_swarm_control cancel failed: %+v", res)
		}
		if ps := planScope(stB); ps != nil && (ps.Gen != 0 || ps.RunID != "" || ps.Kind != "") {
			t.Fatalf("control cancel did not revoke credit: ps=%+v", ps)
		}
		mustBlock(t, callMCPToolRPC(t, srvB, sidB, "ace_flow_create", agentCreateArgs()), "control_cancel_revoked")
		if fcB.createCalls.Load() != 0 {
			t.Fatalf("revoked control cancel credit leaked creates: %d", fcB.createCalls.Load())
		}
	})

	// S14: ResetSessionAfterRewind re-seats LastTurnSeq, advances TurnGen, and clears every
	// credit and per-turn counter so a post-rewind advance to a previously used turn number
	// is not treated as a duplicate.
	t.Run("S14_reset_session_after_rewind_prevents_last_turn_seq_collision", func(t *testing.T) {
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s14-rewind"
		st := regGuard(t, srv, sid, "act", nil)

		// Turn 2 carries an unused plan credit plus dirty per-turn state. The start snapshot is
		// terminal ("done"), so its run ID is burned in the credited-run ledger.
		sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-s14", Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("plan swarm failed: %+v", res)
		}
		srv.AdvanceTurnWithMode(sid, 2, "act")
		genBeforeRewind := st.TurnGen
		st.PlanRecorded = true
		st.ToolStepsUsed = 4
		st.SwarmPostCount = 2
		st.EditedFiles["internal/mcp/server.go"] = true
		st.FlowScopes["run-s14"] = &mcp.FlowScopeState{RunID: "run-s14", ProjectID: proj, AgentFlowGen: genBeforeRewind}

		if !srv.ResetSessionAfterRewind(sid, 1) {
			t.Fatal("ResetSessionAfterRewind failed")
		}
		if st.TurnGen != genBeforeRewind+1 {
			t.Fatalf("rewind TurnGen=%d, want %d", st.TurnGen, genBeforeRewind+1)
		}
		if st.TurnSeq != 1 || st.LastTurnSeq != 1 {
			t.Fatalf("rewind turn seats: turnSeq=%d lastTurnSeq=%d, want 1/1", st.TurnSeq, st.LastTurnSeq)
		}
		if len(st.PlanScopes) != 0 || len(st.ReviewScopes) != 0 || len(st.FlowScopes) != 0 || len(st.SwarmRunScopes) != 0 {
			t.Fatalf("rewind kept scoped state: plan=%v review=%v flow=%v bindings=%v",
				st.PlanScopes, st.ReviewScopes, st.FlowScopes, st.SwarmRunScopes)
		}
		if st.PlanRecorded || st.ToolStepsUsed != 0 || st.SwarmPostCount != 0 || len(st.EditedFiles) != 0 {
			t.Fatalf("rewind kept per-turn counters: planRecorded=%v steps=%d posts=%d edited=%v",
				st.PlanRecorded, st.ToolStepsUsed, st.SwarmPostCount, st.EditedFiles)
		}
		if !st.CreditedSwarmRunIDs["swarm-s14"] {
			t.Fatalf("rewind dropped the burned run-id ledger: %v", st.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "post_rewind_no_credit")
		if fc.createCalls.Load() != 0 {
			t.Fatalf("post-rewind launch leaked creates: %d", fc.createCalls.Load())
		}

		// The pre-rewind run ID cannot be replayed for fresh credit either.
		originS14 := sid
		sc.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s14", OriginSessionID: &originS14, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": "swarm-s14", "timeout_sec": 5}); res.IsError {
			t.Fatalf("post-rewind re-wait of the burned run failed: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "post_rewind_replayed_run")

		// Advancing to turn 2 again after the rewind must bump the generation (the pre-rewind
		// LastTurnSeq=2 must not swallow it as a duplicate) and a fresh swarm must unlock the turn.
		if !srv.AdvanceTurnWithMode(sid, 2, "act") {
			t.Fatal("post-rewind AdvanceTurnWithMode(2, act) failed")
		}
		if st.TurnGen != genBeforeRewind+2 {
			t.Fatalf("post-rewind AdvanceTurnWithMode(2) was swallowed as duplicate: TurnGen=%d, want %d",
				st.TurnGen, genBeforeRewind+2)
		}
		sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-s14b", Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("post-rewind plan swarm failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("post-rewind ace_flow_create after fresh swarm failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("post-rewind fresh createCalls=%d, want 1", fc.createCalls.Load())
		}
	})

	// S15: a wait=false ("running"/"queued") swarm never burns its run ID at start, so the
	// eventual ace_swarm_wait("done") promotes the plan credit exactly once into that turn's
	// generation and burns the run ID; every later replay is denied. A running swarm already
	// consumed by a Flow launch or add_nodes wave is burned at consumption and can never be
	// re-credited by a later wait.
	t.Run("S15_wait_false_running_across_turns_promotes_once_on_wait_done", func(t *testing.T) {
		// (a) brand-new running run: no burn at start, one promotion on wait done, no replay.
		srv, fc, sc := newGuardSrv(t, true)
		const sid = "s15-promote"
		st := regGuard(t, srv, sid, "act", nil)
		origin := sid
		const runID = "swarm-s15-promote"

		sc.startResp = &mcp.SwarmRunInfo{ID: runID, Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srv, sid, "plan"); res.IsError {
			t.Fatalf("running plan swarm start failed: %+v", res)
		}
		if ps := planScope(st); ps == nil || ps.Gen != st.TurnGen || ps.RunID != runID {
			t.Fatalf("running swarm credit not booked: ps=%+v turnGen=%d", ps, st.TurnGen)
		}
		if st.CreditedSwarmRunIDs[runID] {
			t.Fatalf("in-flight run %q must not be burned at start: %v", runID, st.CreditedSwarmRunIDs)
		}

		// Two turn hops expire the unused start credit.
		srv.AdvanceTurnWithMode(sid, 2, "act")
		srv.AdvanceTurnWithMode(sid, 3, "act")
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "expired_running_credit")

		// The completed run promotes into the current turn exactly once and burns its ID.
		sc.waitResp = &mcp.SwarmRunInfo{ID: runID, OriginSessionID: &origin, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": runID, "timeout_sec": 5}); res.IsError {
			t.Fatalf("ace_swarm_wait done failed: %+v", res)
		}
		if ps := planScope(st); ps == nil || ps.Gen != st.TurnGen || !st.CreditedSwarmRunIDs[runID] {
			t.Fatalf("wait done did not promote/burn: ps=%+v turnGen=%d credited=%v", ps, st.TurnGen, st.CreditedSwarmRunIDs)
		}
		if res := callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("ace_flow_create after wait done promotion failed: %+v", res)
		}
		if fc.createCalls.Load() != 1 {
			t.Fatalf("promoted wait done createCalls=%d, want 1", fc.createCalls.Load())
		}

		// A later turn replaying the burned run denies the launch with zero flow calls.
		srv.AdvanceTurnWithMode(sid, 4, "act")
		if res := callMCPToolRPC(t, srv, sid, "ace_swarm_wait", map[string]any{"run_id": runID, "timeout_sec": 5}); res.IsError {
			t.Fatalf("replayed ace_swarm_wait done should return a snapshot: %+v", res)
		}
		mustBlock(t, callMCPToolRPC(t, srv, sid, "ace_flow_create", agentCreateArgs()), "replayed_promoted_run")
		if fc.createCalls.Load() != 1 {
			t.Fatalf("replayed promoted run leaked creates: %d, want 1", fc.createCalls.Load())
		}

		// (b) a running plan swarm consumed by ace_flow_create in turn 1 keeps its
		// InFlightRunIDs slot and records ConsumedRunIDs (not prematurely dropped), so
		// ace_swarm_wait("done") in turn 2 releases+burns it WITHOUT resurrecting credit.
		srvB, fcB, scB := newGuardSrv(t, true)
		const sidB = "s15-consumed-plan"
		stB := regGuard(t, srvB, sidB, "act", nil)
		originB := sidB
		const runIDB = "swarm-s15-consumed-plan"

		scB.startResp = &mcp.SwarmRunInfo{ID: runIDB, Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := startSwarmWithPreset(t, srvB, sidB, "plan"); res.IsError {
			t.Fatalf("running plan swarm start failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srvB, sidB, "ace_flow_create", agentCreateArgs()); res.IsError {
			t.Fatalf("ace_flow_create consuming the running swarm failed: %+v", res)
		}
		if ps := planScope(stB); ps == nil || !ps.Consumed || !ps.InFlightRunIDs[runIDB] || !ps.ConsumedRunIDs[runIDB] || stB.CreditedSwarmRunIDs[runIDB] {
			t.Fatalf("consumed in-flight plan run %q state mismatch: ps=%+v credited=%v",
				runIDB, ps, stB.CreditedSwarmRunIDs)
		}
		srvB.AdvanceTurnWithMode(sidB, 2, "act")
		scB.waitResp = &mcp.SwarmRunInfo{ID: runIDB, OriginSessionID: &originB, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvB, sidB, "ace_swarm_wait", map[string]any{"run_id": runIDB, "timeout_sec": 5}); res.IsError {
			t.Fatalf("post-consumption ace_swarm_wait done should return a snapshot: %+v", res)
		}
		if ps := planScope(stB); !stB.CreditedSwarmRunIDs[runIDB] || (ps != nil && (ps.InFlightRunIDs[runIDB] || ps.ConsumedRunIDs[runIDB])) {
			t.Fatalf("post-wait consumed plan run %q not released/burned: ps=%+v credited=%v",
				runIDB, ps, stB.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srvB, sidB, "ace_flow_create", agentCreateArgs()), "consumed_plan_run_replayed")
		if fcB.createCalls.Load() != 1 {
			t.Fatalf("consumed plan run leaked creates: %d, want 1", fcB.createCalls.Load())
		}

		// (c) a running review swarm consumed by ace_flow_add_nodes in turn 1 keeps its
		// InFlightRunIDs slot and records ConsumedRunIDs (not prematurely burned), so
		// ace_swarm_wait("done") in turn 2 releases+burns it and reports ReviewRoundStatus
		// while keeping Consumed=true so it cannot unlock a second wave.
		srvC, fcC, scC := newGuardSrv(t, true)
		const sidC = "s15-consumed-review"
		stC := regGuard(t, srvC, sidC, "act", nil)
		originC := sidC
		const runIDC = "swarm-s15-consumed-review"

		fcC.runInfo.OriginSessionID = &originC
		fcC.runInfo.Nodes = []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &proj, WorktreePath: wt, Status: "done"}}
		scC.startResp = &mcp.SwarmRunInfo{ID: runIDC, Kind: "review", Preset: "review", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvC, sidC, "ace_swarm_start", map[string]any{
			"goal":   "review the change",
			"preset": "review",
			"wait":   false,
		}); res.IsError {
			t.Fatalf("running review swarm start failed: %+v", res)
		}
		if res := callMCPToolRPC(t, srvC, sidC, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")); res.IsError {
			t.Fatalf("ace_flow_add_nodes consuming the running review swarm failed: %+v", res)
		}
		if rs := reviewScope(stC); rs == nil || !rs.Consumed || !rs.InFlightRunIDs[runIDC] || !rs.ConsumedRunIDs[runIDC] || stC.CreditedSwarmRunIDs[runIDC] {
			t.Fatalf("consumed in-flight review run %q state mismatch: rs=%+v credited=%v",
				runIDC, rs, stC.CreditedSwarmRunIDs)
		}
		srvC.AdvanceTurnWithMode(sidC, 2, "act")
		scC.waitResp = &mcp.SwarmRunInfo{ID: runIDC, OriginSessionID: &originC, Kind: "review", Preset: "review", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		wResC := callMCPToolRPC(t, srvC, sidC, "ace_swarm_wait", map[string]any{"run_id": runIDC, "timeout_sec": 5})
		if wResC.IsError {
			t.Fatalf("post-consumption ace_swarm_wait done should return a snapshot: %+v", wResC)
		}
		if rs := reviewScope(stC); !stC.CreditedSwarmRunIDs[runIDC] || (rs != nil && (rs.InFlightRunIDs[runIDC] || rs.ConsumedRunIDs[runIDC] || !rs.Consumed)) {
			t.Fatalf("post-wait consumed review run %q state mismatch: rs=%+v credited=%v",
				runIDC, rs, stC.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srvC, sidC, "ace_flow_add_nodes", agentAddNodesArgs("run-stub-1")), "consumed_review_run_replayed")
		if fcC.addNodesCalls.Load() != 1 {
			t.Fatalf("consumed review run leaked add_nodes: %d, want 1", fcC.addNodesCalls.Load())
		}
	})

	// S16: ace_swarm_wait fails closed when the snapshot omits the run ID or the origin
	// session ID, so an anonymous snapshot can never mint plan credit.
	t.Run("S16_wait_empty_origin_or_empty_id_fails_closed", func(t *testing.T) {
		// (a) snapshot without an origin session ID.
		srvA, fcA, scA := newGuardSrv(t, true)
		const sidA = "s16-no-origin"
		stA := regGuard(t, srvA, sidA, "act", nil)
		scA.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s16-no-origin", Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvA, sidA, "ace_swarm_wait", map[string]any{"run_id": "swarm-s16-no-origin", "timeout_sec": 5}); res.IsError {
			t.Fatalf("originless ace_swarm_wait should still return a snapshot: %+v", res)
		}
		if len(stA.PlanScopes) != 0 || len(stA.CreditedSwarmRunIDs) != 0 {
			t.Fatalf("originless wait booked credit: plans=%v credited=%v",
				stA.PlanScopes, stA.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srvA, sidA, "ace_flow_create", agentCreateArgs()), "wait_without_origin")
		if fcA.createCalls.Load() != 0 {
			t.Fatalf("originless wait leaked creates: %d", fcA.createCalls.Load())
		}

		// (b) snapshot whose origin session matches but whose run ID is empty.
		srvB, fcB, scB := newGuardSrv(t, true)
		const sidB = "s16-no-id"
		stB := regGuard(t, srvB, sidB, "act", nil)
		originB := sidB
		scB.waitBlankID = true
		scB.waitResp = &mcp.SwarmRunInfo{ID: "", OriginSessionID: &originB, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvB, sidB, "ace_swarm_wait", map[string]any{"run_id": "swarm-s16-no-id", "timeout_sec": 5}); res.IsError {
			t.Fatalf("id-less ace_swarm_wait should still return a snapshot: %+v", res)
		}
		if len(stB.PlanScopes) != 0 || len(stB.CreditedSwarmRunIDs) != 0 {
			t.Fatalf("id-less wait booked credit: plans=%v credited=%v",
				stB.PlanScopes, stB.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srvB, sidB, "ace_flow_create", agentCreateArgs()), "wait_without_id")
		if fcB.createCalls.Load() != 0 {
			t.Fatalf("id-less wait leaked creates: %d", fcB.createCalls.Load())
		}

		// (c) a session with no configured session ID never accepts wait credit either.
		srvC, fcC, scC := newGuardSrv(t, true)
		stC := regGuard(t, srvC, "s16-no-caller-sid", "act", func(s *mcp.SessionState) { s.Policy.SessionID = "" })
		originC := "s16-no-caller-sid"
		scC.waitResp = &mcp.SwarmRunInfo{ID: "swarm-s16-no-caller", OriginSessionID: &originC, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, srvC, "s16-no-caller-sid", "ace_swarm_wait", map[string]any{"run_id": "swarm-s16-no-caller", "timeout_sec": 5}); res.IsError {
			t.Fatalf("callerless ace_swarm_wait should still return a snapshot: %+v", res)
		}
		if len(stC.PlanScopes) != 0 || len(stC.CreditedSwarmRunIDs) != 0 {
			t.Fatalf("callerless wait booked credit: plans=%v credited=%v", stC.PlanScopes, stC.CreditedSwarmRunIDs)
		}
		mustBlock(t, callMCPToolRPC(t, srvC, "s16-no-caller-sid", "ace_flow_create", agentCreateArgs()), "wait_without_caller_sid")
		if fcC.createCalls.Load() != 0 {
			t.Fatalf("callerless wait leaked creates: %d", fcC.createCalls.Load())
		}
	})
}
