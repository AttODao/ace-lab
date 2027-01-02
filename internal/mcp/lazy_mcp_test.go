package mcp_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
)

func hashToolDefs(t *testing.T, defs []mcp.ToolDefinition) string {
	t.Helper()
	b, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal ToolDefinitions: %v", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestLazyMCPSchemasDefaultBitIdenticalAndFrozenPrefix(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	// Default LazyMCPSchemas == false must omit ace_tool_describe and ace_tool_invoke
	// and preserve the exact existing 8 built-in tools in DefaultRegistry.
	wantDefault := []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}
	gotDefault := toolDefNames(mcp.ListTools(stdProf))
	if !reflect.DeepEqual(gotDefault, wantDefault) {
		t.Fatalf("default ListTools = %v, want %v", gotDefault, wantDefault)
	}

	flowCtrl := &stubFlowController{}
	var customDeferredCalls atomic.Int64
	srv, _, _, sid, _, _ := setupMCPFixture(t, stdProf, false, &stubExec{},
		mcp.WithFlowController(flowCtrl),
		mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: "http://127.0.0.1:8080"}),
		mcp.WithExtraTools(mcp.ToolSpec{
			Name: "ace_custom_probe",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{
					Name:        "ace_custom_probe",
					Description: "Custom probe tool for testing lazy dispatch.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"msg": map[string]any{"type": "string"},
						},
						"required": []string{"msg"},
					},
				}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, rawArgs json.RawMessage) (string, bool) {
				customDeferredCalls.Add(1)
				var a struct {
					Msg string `json:"msg"`
				}
				if err := json.Unmarshal(rawArgs, &a); err != nil {
					return "bad args: " + err.Error(), true
				}
				return "probe:" + a.Msg, false
			},
		}),
	)

	// With LazyMCPSchemas == false, calling ace_tool_describe or ace_tool_invoke must fail closed with 0 side effects.
	fullDefs := srv.ListToolsForSession(sid)
	fullNames := toolDefNames(fullDefs)
	if slices.Contains(fullNames, "ace_tool_describe") || slices.Contains(fullNames, "ace_tool_invoke") {
		t.Fatalf("lazy meta-tools leaked when LazyMCPSchemas=false: %v", fullNames)
	}
	resDesc := callMCPTool(t, srv, sid, "ace_tool_describe", map[string]any{})
	if !resDesc.IsError {
		t.Fatalf("ace_tool_describe should fail when LazyMCPSchemas=false, got: %s", resultText(t, resDesc))
	}
	resInv := callMCPTool(t, srv, sid, "ace_tool_invoke", map[string]any{"name": "ace_custom_probe", "arguments": map[string]any{"msg": "hi"}})
	if !resInv.IsError {
		t.Fatalf("ace_tool_invoke should fail when LazyMCPSchemas=false, got: %s", resultText(t, resInv))
	}
	if customDeferredCalls.Load() != 0 {
		t.Fatalf("S9 violation: customDeferredCalls = %d, want 0 after rejected ace_tool_invoke", customDeferredCalls.Load())
	}
}

func TestLazyMCPSchemasListDescribeInvokeAndPrefixStability(t *testing.T) {
	var lazyProf config.ModelBehaviorProfile
	lazyProf.ToolPreset.Preset = "standard"
	lazyProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	lazyProf.LazyMCPSchemas = true

	flowCtrl := &stubFlowController{}
	var customDeferredCalls atomic.Int64
	srv, _, _, sid, _, _ := setupMCPFixture(t, lazyProf, false, &stubExec{},
		mcp.WithFlowController(flowCtrl),
		mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: "http://127.0.0.1:8080"}),
		mcp.WithExtraTools(mcp.ToolSpec{
			Name: "ace_custom_probe",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{
					Name:        "ace_custom_probe",
					Description: "Custom probe tool for lazy dispatch verification. Extra details omitted in 1-line summary.",
					InputSchema: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"msg": map[string]any{"type": "string"},
						},
						"required": []string{"msg"},
					},
				}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, rawArgs json.RawMessage) (string, bool) {
				customDeferredCalls.Add(1)
				var a struct {
					Msg string `json:"msg"`
				}
				if err := json.Unmarshal(rawArgs, &a); err != nil {
					return "bad args: " + err.Error(), true
				}
				return "probe:" + a.Msg, false
			},
		}),
	)

	// 1. Top-level tools/list exposes ONLY the frozen core subset + ace_tool_describe + ace_tool_invoke.
	initialDefs := srv.ListToolsForSession(sid)
	initialHash := hashToolDefs(t, initialDefs)
	gotNames := toolDefNames(initialDefs)
	wantNames := []string{
		"ace_edit",
		"ace_exec",
		"ace_flow_create",
		"ace_read",
		"ace_search",
		"ace_shell",
		"ace_tool_describe",
		"ace_tool_invoke",
		"ace_web_fetch",
		"ace_web_search",
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("lazy tools/list = %v, want %v", gotNames, wantNames)
	}

	// Verify ace_tool_describe embeds the compact 1-line deferred catalog in its description.
	var descDef mcp.ToolDefinition
	for _, d := range initialDefs {
		if d.Name == "ace_tool_describe" {
			descDef = d
			break
		}
	}
	if strings.Contains(descDef.Description, "\n") {
		t.Fatalf("ace_tool_describe description must be compact single-line, got %q", descDef.Description)
	}
	for _, expectedDeferred := range []string{"ace_custom_probe", "ace_fact_append", "ace_flow_list", "ace_flow_wait", "ace_macro", "ace_request_handoff"} {
		if !strings.Contains(descDef.Description, expectedDeferred) {
			t.Fatalf("ace_tool_describe description missing deferred tool %q: %q", expectedDeferred, descDef.Description)
		}
	}
	if strings.Contains(descDef.Description, "ace_swarm_post") || strings.Contains(descDef.Description, "ace_parent_context") {
		t.Fatalf("ace_tool_describe description leaked unauthorized tool: %q", descDef.Description)
	}

	// 2. ace_tool_describe with empty/omitted name returns compact 1-line-per-tool catalog.
	catRes := callMCPTool(t, srv, sid, "ace_tool_describe", map[string]any{})
	if catRes.IsError {
		t.Fatalf("ace_tool_describe({}) failed: %s", resultText(t, catRes))
	}
	catText := resultText(t, catRes)
	if !strings.Contains(catText, "ace_custom_probe: Custom probe tool for lazy dispatch verification.") {
		t.Fatalf("catalog missing compact summary for ace_custom_probe:\n%s", catText)
	}
	if strings.Contains(catText, "ace_read:") || strings.Contains(catText, "ace_tool_invoke:") {
		t.Fatalf("catalog must exclude core and meta tools:\n%s", catText)
	}

	// 3. ace_tool_describe(name) returns full JSON ToolDefinition for authorized deferred tool.
	oneRes := callMCPTool(t, srv, sid, "ace_tool_describe", map[string]any{"name": "ace_custom_probe"})
	if oneRes.IsError {
		t.Fatalf("ace_tool_describe(ace_custom_probe) failed: %s", resultText(t, oneRes))
	}
	var gotDef mcp.ToolDefinition
	if err := json.Unmarshal([]byte(resultText(t, oneRes)), &gotDef); err != nil {
		t.Fatalf("unmarshal ace_tool_describe result: %v", err)
	}
	if gotDef.Name != "ace_custom_probe" || gotDef.InputSchema["type"] != "object" {
		t.Fatalf("unexpected described definition: %+v", gotDef)
	}

	// 4. ace_tool_describe rejects unknown, core, meta, and unauthorized tools fail-closed.
	for _, bad := range []string{"ace_nonexistent", "ace_read", "ace_tool_invoke", "ace_tool_describe", "ace_swarm_post", "ace_parent_context"} {
		res := callMCPTool(t, srv, sid, "ace_tool_describe", map[string]any{"name": bad})
		if !res.IsError {
			t.Fatalf("ace_tool_describe(%q) should fail closed, got %s", bad, resultText(t, res))
		}
	}

	// 5. ace_tool_invoke dispatches authorized deferred tool through the standard handler path.
	invRes := callMCPTool(t, srv, sid, "ace_tool_invoke", map[string]any{
		"name":      "ace_custom_probe",
		"arguments": map[string]any{"msg": "hello"},
	})
	if invRes.IsError {
		t.Fatalf("ace_tool_invoke(ace_custom_probe) failed: %s", resultText(t, invRes))
	}
	if got := resultText(t, invRes); got != "probe:hello" {
		t.Fatalf("ace_tool_invoke output = %q, want %q", got, "probe:hello")
	}
	if customDeferredCalls.Load() != 1 {
		t.Fatalf("customDeferredCalls = %d, want 1", customDeferredCalls.Load())
	}

	// Also invoke a built-in deferred controller tool (ace_flow_list) via ace_tool_invoke.
	listRes := callMCPTool(t, srv, sid, "ace_tool_invoke", map[string]any{
		"name":      "ace_flow_list",
		"arguments": map[string]any{},
	})
	if listRes.IsError {
		t.Fatalf("ace_tool_invoke(ace_flow_list) failed: %s", resultText(t, listRes))
	}

	// 6. Negative & S9 tests for ace_tool_invoke: recursion, core tools, unauthorized tools, invalid args -> 0 side effects!
	callsBefore := customDeferredCalls.Load()
	rejectCases := []struct {
		name string
		args map[string]any
	}{
		{"recursive_invoke", map[string]any{"name": "ace_tool_invoke", "arguments": map[string]any{"name": "ace_custom_probe", "arguments": map[string]any{"msg": "x"}}}},
		{"meta_describe", map[string]any{"name": "ace_tool_describe", "arguments": map[string]any{}}},
		{"core_tool_read", map[string]any{"name": "ace_read", "arguments": map[string]any{"path": "README.md"}}},
		{"unknown_tool", map[string]any{"name": "ace_does_not_exist", "arguments": map[string]any{}}},
		{"unauthorized_swarm_post", map[string]any{"name": "ace_swarm_post", "arguments": map[string]any{"title": "hi"}}},
		{"unauthorized_parent_context", map[string]any{"name": "ace_parent_context", "arguments": map[string]any{}}},
		{"non_object_arguments", map[string]any{"name": "ace_custom_probe", "arguments": []string{"not-an-object"}}},
		{"empty_name", map[string]any{"name": "", "arguments": map[string]any{}}},
	}
	for _, tc := range rejectCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			res := callMCPTool(t, srv, sid, "ace_tool_invoke", tc.args)
			if !res.IsError {
				t.Fatalf("ace_tool_invoke(%s) should fail closed, got %s", tc.name, resultText(t, res))
			}
		})
	}
	if customDeferredCalls.Load() != callsBefore {
		t.Fatalf("S9 violation: customDeferredCalls changed from %d to %d on rejected invocations", callsBefore, customDeferredCalls.Load())
	}

	// 7. KV-cache prefix stability: tools/list MUST stay bit-identical across turns after describe/invoke calls!
	if !srv.AdvanceTurn(sid, 2) {
		t.Fatalf("AdvanceTurn(2) failed")
	}
	afterHash := hashToolDefs(t, srv.ListToolsForSession(sid))
	if afterHash != initialHash {
		t.Fatalf("KV-cache frozen_prefix drift: tools/list hash changed %s -> %s after describe/invoke", initialHash, afterHash)
	}
}

func TestLazyMCPSchemasForcedOffForSwarmWorkerAndSideSession(t *testing.T) {
	var lazyProf config.ModelBehaviorProfile
	lazyProf.ToolPreset.Preset = "standard"
	lazyProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	lazyProf.LazyMCPSchemas = true

	var blockedHandlerCalls atomic.Int64
	srv, _, _, _, _, _ := setupMCPFixture(t, lazyProf, false, &stubExec{},
		mcp.WithSwarmController(&lazyStubSwarmController{}),
		mcp.WithParentContextProvider(&lazyStubParentContextProvider{}),
		mcp.WithExtraTools(mcp.ToolSpec{
			Name: "ace_custom_secret",
			BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{
					Name:        "ace_custom_secret",
					Description: "Should never be callable by swarm or side sessions.",
					InputSchema: map[string]any{"type": "object"},
				}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
				blockedHandlerCalls.Add(1)
				return "secret", false
			},
		}),
	)

	// Swarm worker with shared_board: LazyMCPSchemas MUST be forced false; swarm allowlist preserved intact.
	swarmCtx := mcp.ToolVisibilityContext{
		Profile:            lazyProf,
		IsSwarmWorker:      true,
		SwarmIsolationMode: "shared_board",
	}
	swarmNames := toolDefNames(srv.ListToolsForContext(swarmCtx))
	wantSwarm := []string{"ace_macro", "ace_read", "ace_search", "ace_shell", "ace_swarm_board", "ace_swarm_post"}
	if !reflect.DeepEqual(swarmNames, wantSwarm) {
		t.Fatalf("swarm worker tools with LazyMCPSchemas=true = %v, want %v", swarmNames, wantSwarm)
	}

	// Side session: LazyMCPSchemas MUST be forced false; ace_parent_context and read-only allowlist preserved intact.
	sideCtx := mcp.ToolVisibilityContext{
		Profile:       lazyProf,
		IsSideSession: true,
	}
	sideNames := toolDefNames(srv.ListToolsForContext(sideCtx))
	wantSide := []string{"ace_parent_context", "ace_read", "ace_search", "ace_shell", "ace_swarm_get", "ace_swarm_list"}
	if !reflect.DeepEqual(sideNames, wantSide) {
		t.Fatalf("side session tools with LazyMCPSchemas=true = %v, want %v", sideNames, wantSide)
	}

	// Register real swarm and side sessions and verify calling ace_tool_describe / ace_tool_invoke fails closed with 0 side effects.
	for _, tc := range []struct {
		sid   string
		state *mcp.SessionState
	}{
		{
			sid: "swarm-lazy-test",
			state: &mcp.SessionState{
				Profile:            lazyProf,
				IsSwarmWorker:      true,
				SwarmIsolationMode: "shared_board",
			},
		},
		{
			sid: "side-lazy-test",
			state: &mcp.SessionState{
				Profile:       lazyProf,
				IsSideSession: true,
			},
		},
	} {
		tok, err := mcp.GenerateIPCToken()
		if err != nil {
			t.Fatalf("GenerateIPCToken: %v", err)
		}
		if err := srv.RegisterSession(tc.sid, tok, tc.state); err != nil {
			t.Fatalf("RegisterSession(%s): %v", tc.sid, err)
		}
		if res := callMCPTool(t, srv, tc.sid, "ace_tool_describe", map[string]any{}); !res.IsError {
			t.Fatalf("%s: ace_tool_describe should be denied, got %s", tc.sid, resultText(t, res))
		}
		if res := callMCPTool(t, srv, tc.sid, "ace_tool_invoke", map[string]any{"name": "ace_custom_secret", "arguments": map[string]any{}}); !res.IsError {
			t.Fatalf("%s: ace_tool_invoke should be denied, got %s", tc.sid, resultText(t, res))
		}
	}
	if blockedHandlerCalls.Load() != 0 {
		t.Fatalf("S9 violation: blockedHandlerCalls = %d, want 0", blockedHandlerCalls.Load())
	}
}

func TestLazyMCPSchemasRespectsProfileVisibilityBounds(t *testing.T) {
	// Read-only + minimal + LazyMCPSchemas=true:
	// - ace_edit is omitted from core tools
	// - ace_fact_append is disabled in read_only (cannot be described or invoked!)
	// - ace_request_handoff is disabled in read_only (cannot be described or invoked!)
	var roMinProf config.ModelBehaviorProfile
	roMinProf.ToolPreset.Preset = "minimal"
	roMinProf.EditStrategy.Mode = edit.ModeReadOnly
	roMinProf.LazyMCPSchemas = true

	srv, _, _, sid, _, _ := setupMCPFixture(t, roMinProf, false, &stubExec{})
	got := toolDefNames(srv.ListToolsForSession(sid))
	want := []string{"ace_exec", "ace_read", "ace_search", "ace_shell", "ace_tool_describe", "ace_tool_invoke"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read_only minimal lazy tools = %v, want %v", got, want)
	}
	for _, hidden := range []string{"ace_edit", "ace_fact_append", "ace_request_handoff", "ace_web_search"} {
		if res := callMCPTool(t, srv, sid, "ace_tool_describe", map[string]any{"name": hidden}); !res.IsError {
			t.Fatalf("ace_tool_describe(%q) in read_only minimal should fail closed", hidden)
		}
		if res := callMCPTool(t, srv, sid, "ace_tool_invoke", map[string]any{"name": hidden, "arguments": map[string]any{}}); !res.IsError {
			t.Fatalf("ace_tool_invoke(%q) in read_only minimal should fail closed", hidden)
		}
	}
}

type lazyStubSwarmController struct {
	startCalls atomic.Int64
	lastReq    mcp.SwarmStartRequest
}

func (c *lazyStubSwarmController) StartRun(_ context.Context, req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	c.startCalls.Add(1)
	c.lastReq = req
	return mcp.SwarmRunInfo{
		ID:     "swarm-stub-1",
		Status: "done",
		Goal:   req.Goal,
	}, nil
}
func (*lazyStubSwarmController) WaitRun(context.Context, string, time.Duration) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (*lazyStubSwarmController) GetRun(context.Context, string, bool, int64, int) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (*lazyStubSwarmController) ListRuns(context.Context, bool, string, int) ([]mcp.SwarmRunSummary, error) {
	return nil, nil
}
func (*lazyStubSwarmController) ControlRun(context.Context, mcp.SwarmControlRequest) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, nil
}
func (*lazyStubSwarmController) PostEntry(context.Context, string, mcp.SwarmEntryInput) (mcp.SwarmBoardEntry, error) {
	return mcp.SwarmBoardEntry{}, nil
}
func (*lazyStubSwarmController) ReadBoard(context.Context, string, int64, int) ([]mcp.SwarmBoardEntry, int64, error) {
	return nil, 0, nil
}

type lazyStubParentContextProvider struct{}

func (*lazyStubParentContextProvider) InspectParentContext(context.Context, mcp.ParentContextRequest) (any, error) {
	return map[string]any{"status": "ok"}, nil
}

func TestSwarmStartWorkerExtrasAndLensExtraMCPValidation(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	sc := &lazyStubSwarmController{}
	srv, _, _, sid, _, _ := setupMCPFixture(t, stdProf, false, &stubExec{}, mcp.WithSwarmController(sc))

	// 1. Verify ace_swarm_start inputSchema exposes worker_extras and lenses[].extra.
	var swarmDef mcp.ToolDefinition
	for _, d := range srv.ListToolsForSession(sid) {
		if d.Name == "ace_swarm_start" {
			swarmDef = d
			break
		}
	}
	props := swarmDef.InputSchema["properties"].(map[string]any)
	if _, ok := props["worker_extras"]; !ok {
		t.Fatalf("ace_swarm_start schema missing worker_extras")
	}
	lensesProp := props["lenses"].(map[string]any)
	lensItemProps := lensesProp["items"].(map[string]any)["properties"].(map[string]any)
	if _, ok := lensItemProps["extra"]; !ok {
		t.Fatalf("ace_swarm_start lenses item schema missing extra")
	}

	// 2. Negative & S9: duplicate worker_extras ID and review cap > 5 fail closed with 0 StartRun calls.
	dupRes := callMCPTool(t, srv, sid, "ace_swarm_start", map[string]any{
		"preset": "explore",
		"goal":   "Check dup",
		"worker_extras": []map[string]any{
			{"id": "w1", "extra": "a"},
			{"id": "w1", "extra": "b"},
		},
	})
	if !dupRes.IsError {
		t.Fatalf("duplicate worker_extras ID must fail closed")
	}
	overCapRes := callMCPTool(t, srv, sid, "ace_swarm_start", map[string]any{
		"preset":         "review",
		"goal":           "Check review cap",
		"include_anchor": true,
		"worker_extras": []map[string]any{
			{"id": "w1", "extra": "1"},
			{"id": "w2", "extra": "2"},
			{"id": "w3", "extra": "3"},
			{"id": "w4", "extra": "4"},
			{"id": "w5", "extra": "5"},
		},
	})
	if !overCapRes.IsError {
		t.Fatalf("review 5 worker_extras + anchor must fail closed")
	}
	if sc.startCalls.Load() != 0 {
		t.Fatalf("S9 violation: StartRun called %d times on rejected requests, want 0", sc.startCalls.Load())
	}

	// 3. Positive: normalized lenses[].extra and worker_extras are forwarded cleanly.
	okRes := callMCPTool(t, srv, sid, "ace_swarm_start", map[string]any{
		"preset": "explore",
		"goal":   "Inspect packages",
		"wait":   false,
		"lenses": []map[string]any{
			{"id": "l1", "extra": "  focus pkg A  "},
		},
		"worker_extras": []map[string]any{
			{"id": "l1", "title": "  Pkg A  ", "role": "  fast  ", "extra": "  extra delta  "},
		},
	})
	if okRes.IsError {
		t.Fatalf("valid ace_swarm_start with worker_extras failed: %s", resultText(t, okRes))
	}
	if sc.startCalls.Load() != 1 {
		t.Fatalf("StartRun calls = %d, want 1", sc.startCalls.Load())
	}
	if len(sc.lastReq.Lenses) != 1 || sc.lastReq.Lenses[0].Extra != "focus pkg A" {
		t.Fatalf("forwarded Lenses = %+v", sc.lastReq.Lenses)
	}
	if len(sc.lastReq.WorkerExtras) != 1 ||
		sc.lastReq.WorkerExtras[0].ID != "l1" ||
		sc.lastReq.WorkerExtras[0].Title != "Pkg A" ||
		sc.lastReq.WorkerExtras[0].Role != "fast" ||
		sc.lastReq.WorkerExtras[0].Extra != "extra delta" {
		t.Fatalf("forwarded WorkerExtras = %+v", sc.lastReq.WorkerExtras)
	}
}
