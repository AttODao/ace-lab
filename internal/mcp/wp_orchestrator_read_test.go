package mcp_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

var (
	orchestratorCoreTools = []string{
		"ace_edit", "ace_exec", "ace_fact_append", "ace_macro",
		"ace_read", "ace_request_handoff", "ace_search", "ace_shell",
	}
	orchestratorFlowTools = []string{
		"ace_flow_add_nodes", "ace_flow_cancel", "ace_flow_create", "ace_flow_get",
		"ace_flow_list", "ace_flow_node_action", "ace_flow_wait",
	}
	orchestratorSwarmTools = []string{
		"ace_swarm_control", "ace_swarm_get", "ace_swarm_list", "ace_swarm_start", "ace_swarm_wait",
	}
	orchestratorSessionLinkTools = []string{
		"ace_session_projects_set",
	}
	workspaceAdminTools = []string{
		"ace_project_config_get", "ace_project_config_set", "ace_project_delete",
		"ace_project_list", "ace_project_upsert",
		"ace_settings_get", "ace_settings_update",
	}
)

func sortedToolNames(groups ...[]string) []string {
	out := make([]string, 0, 32)
	for _, g := range groups {
		out = append(out, g...)
	}
	sort.Strings(out)
	return out
}

func toolNamesOf(srv *mcp.Server, profile config.ModelBehaviorProfile) []string {
	defs := srv.ListTools(profile)
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func newFullToolTableServer(t *testing.T, opts ...mcp.Option) *mcp.Server {
	t.Helper()
	base := []mcp.Option{
		mcp.WithFlowController(&stubFlowController{}),
		mcp.WithSwarmController(&stubSwarmController{}),
		mcp.WithWorkspaceAdminController(&stubWorkspaceAdminController{}),
	}
	srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}), append(base, opts...)...)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	return srv
}

func TestOrchestratorPresetToolTableMembershipAndCounts(t *testing.T) {
	srv := newFullToolTableServer(t)

	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	emptyProf := stdProf
	emptyProf.ToolPreset.Preset = ""
	whitespaceProf := stdProf
	whitespaceProf.ToolPreset.Preset = "   "
	unknownProf := stdProf
	unknownProf.ToolPreset.Preset = "unknown-future-preset"
	orchProf := stdProf
	orchProf.ToolPreset.Preset = "orchestrator"
	paddedOrchProf := stdProf
	paddedOrchProf.ToolPreset.Preset = " orchestrator "
	codingProf := stdProf
	codingProf.ToolPreset.Preset = "coding"
	minProf := stdProf
	minProf.ToolPreset.Preset = "minimal"

	wantOrch := sortedToolNames(orchestratorCoreTools, orchestratorFlowTools, orchestratorSwarmTools, orchestratorSessionLinkTools)
	wantStd := sortedToolNames(orchestratorCoreTools, orchestratorFlowTools, orchestratorSwarmTools, orchestratorSessionLinkTools, workspaceAdminTools)
	if len(wantOrch) != 21 {
		t.Fatalf("orchestrator expectation built with %d tools, want 21", len(wantOrch))
	}
	if len(wantStd) != 28 {
		t.Fatalf("standard expectation built with %d tools, want 28", len(wantStd))
	}
	if len(workspaceAdminTools) != 7 {
		t.Fatalf("workspaceAdminTools built with %d tools, want 7", len(workspaceAdminTools))
	}

	// "orchestrator" (including surrounding whitespace) exposes exactly 8 core + 7 flow + 5 coordinator swarm + ace_session_projects_set = 21 tools.
	if got := toolNamesOf(srv, orchProf); !reflect.DeepEqual(got, wantOrch) {
		t.Fatalf("orchestrator tools = %v, want %v", got, wantOrch)
	}
	if got := toolNamesOf(srv, paddedOrchProf); !reflect.DeepEqual(got, wantOrch) {
		t.Fatalf("padded orchestrator tools = %v, want %v", got, wantOrch)
	}
	// "standard" stays 100% backward-compatible (28 tools including the 7 workspace-admin tools + ace_session_projects_set).
	if got := toolNamesOf(srv, stdProf); !reflect.DeepEqual(got, wantStd) {
		t.Fatalf("standard tools = %v, want %v", got, wantStd)
	}
	// Empty, whitespace-only, and unrecognized presets all fall back to "standard".
	if got := toolNamesOf(srv, emptyProf); !reflect.DeepEqual(got, wantStd) {
		t.Fatalf("default-preset tools = %v, want %v", got, wantStd)
	}
	if got := toolNamesOf(srv, whitespaceProf); !reflect.DeepEqual(got, wantStd) {
		t.Fatalf("whitespace-preset tools = %v, want %v", got, wantStd)
	}
	if got := toolNamesOf(srv, unknownProf); !reflect.DeepEqual(got, wantStd) {
		t.Fatalf("unknown-preset tools = %v, want %v", got, wantStd)
	}
	// "coding" stays exactly the 8 core tools and omits ace_session_projects_set as well as flow/swarm/admin tools.
	if got := toolNamesOf(srv, codingProf); !reflect.DeepEqual(got, sortedToolNames(orchestratorCoreTools)) {
		t.Fatalf("coding tools = %v, want %v", got, sortedToolNames(orchestratorCoreTools))
	}
	// "minimal" stays core-only minus fact/macro, and never gains flow/swarm/session-link tools.
	minBanned := sortedToolNames(orchestratorFlowTools, orchestratorSwarmTools, orchestratorSessionLinkTools, workspaceAdminTools)
	for _, name := range toolNamesOf(srv, minProf) {
		if slices.Contains(minBanned, name) {
			t.Fatalf("minimal preset leaked restricted tool %q", name)
		}
	}
	// The 7 remaining workspace-admin tools are exactly the delta between standard and orchestrator.
	for _, name := range workspaceAdminTools {
		if slices.Contains(wantOrch, name) {
			t.Fatalf("workspace-admin tool %q must not be part of the orchestrator preset", name)
		}
	}

	// Web tools stay purely additive: 21 -> 23 for orchestrator, 28 -> 30 for standard.
	webSrv := newFullToolTableServer(t, mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: "http://127.0.0.1:9/search"}))
	if got := sortedToolNames(orchestratorCoreTools, orchestratorFlowTools, orchestratorSwarmTools, orchestratorSessionLinkTools, []string{"ace_web_fetch", "ace_web_search"}); !reflect.DeepEqual(toolNamesOf(webSrv, orchProf), got) {
		t.Fatalf("orchestrator+web tools = %v, want %v", toolNamesOf(webSrv, orchProf), got)
	}
	if got := len(toolNamesOf(webSrv, stdProf)); got != 30 {
		t.Fatalf("standard+web tool count = %d, want 30", got)
	}
}

func TestOrchestratorPresetRefusesWorkspaceAdminTools(t *testing.T) {
	admin := &stubWorkspaceAdminController{}
	srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}),
		mcp.WithFlowController(&stubFlowController{}),
		mcp.WithSwarmController(&stubSwarmController{}),
		mcp.WithWorkspaceAdminController(admin),
	)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	wt := t.TempDir()
	pid := "demo-proj"
	reg := func(sid, preset string) {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &pid,
				WorktreePath:     wt,
				Mode:             "act",
				EditStrategyMode: edit.ModeFuzzy4Stage,
			},
			Profile: config.ModelBehaviorProfile{
				ToolPreset:   config.ToolPresetConfig{Preset: preset},
				EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
			},
			TurnSeq:     1,
			Interactive: true,
		}
		if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}
	reg("orch-admin", "orchestrator")
	reg("std-admin", "standard")

	for _, name := range workspaceAdminTools {
		res := callMCPToolRPC(t, srv, "orch-admin", name, map[string]any{})
		if !res.IsError {
			t.Fatalf("orchestrator %s = %+v, want refusal", name, res)
		}
		if text := res.Content[0].Text; !strings.Contains(text, "disabled for this session profile") {
			t.Fatalf("orchestrator %s refusal text = %q, want disabled-for-profile message", name, text)
		}
	}
	if admin.totalMutatingCalls() != 0 || admin.getSettingsCalls.Load() != 0 ||
		admin.listProjectsCalls.Load() != 0 || admin.getProjectConfigCalls.Load() != 0 {
		t.Fatalf("orchestrator workspace-admin refusals leaked side effects: mut=%d settings=%d list=%d cfg=%d",
			admin.totalMutatingCalls(), admin.getSettingsCalls.Load(),
			admin.listProjectsCalls.Load(), admin.getProjectConfigCalls.Load())
	}
	// The same tools stay dispatchable on "standard".
	if res := callMCPToolRPC(t, srv, "std-admin", "ace_settings_get", map[string]any{}); res.IsError {
		t.Fatalf("standard ace_settings_get = %+v, want success", res)
	}
	if res := callMCPToolRPC(t, srv, "std-admin", "ace_project_list", map[string]any{}); res.IsError {
		t.Fatalf("standard ace_project_list = %+v, want success", res)
	}
}

func TestOrchestratorPresetSessionProjectsSetGuardsAndDispatch(t *testing.T) {
	admin := &stubWorkspaceAdminController{}
	srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}),
		mcp.WithFlowController(&stubFlowController{}),
		mcp.WithSwarmController(&stubSwarmController{}),
		mcp.WithWorkspaceAdminController(admin),
	)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	orchProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "orchestrator"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	orchROProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "orchestrator"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}
	stdProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	codingProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "coding"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	minProf := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "minimal"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}

	listNames := func(vctx mcp.ToolVisibilityContext) []string {
		defs := srv.ListToolsForContext(vctx)
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = d.Name
		}
		return out
	}

	// Visibility positive: interactive writable orchestrator exposes ace_session_projects_set.
	if names := listNames(mcp.ToolVisibilityContext{Profile: orchProf, Interactive: true}); !slices.Contains(names, "ace_session_projects_set") {
		t.Fatalf("interactive writable orchestrator context missing ace_session_projects_set: %v", names)
	}

	// Visibility negatives: read_only, flow worker, swarm worker, side session, ephemeral, coding, minimal omit it.
	hiddenContexts := []struct {
		name string
		vctx mcp.ToolVisibilityContext
	}{
		{"orchestrator_read_only", mcp.ToolVisibilityContext{Profile: orchROProf, Interactive: true}},
		{"orchestrator_flow_worker", mcp.ToolVisibilityContext{Profile: orchProf, IsFlowWorker: true}},
		{"orchestrator_swarm_blind", mcp.ToolVisibilityContext{Profile: orchProf, IsSwarmWorker: true, SwarmIsolationMode: "blind"}},
		{"orchestrator_swarm_shared", mcp.ToolVisibilityContext{Profile: orchProf, IsSwarmWorker: true, SwarmIsolationMode: "shared_board"}},
		{"orchestrator_side_session", mcp.ToolVisibilityContext{Profile: orchProf, IsSideSession: true, ParentSessionID: "orch-act"}},
		{"orchestrator_ephemeral", mcp.ToolVisibilityContext{Profile: orchProf, EphemeralNoSessionRow: true, Interactive: true}},
		{"standard_flow_worker", mcp.ToolVisibilityContext{Profile: stdProf, IsFlowWorker: true}},
		{"standard_ephemeral", mcp.ToolVisibilityContext{Profile: stdProf, EphemeralNoSessionRow: true, Interactive: true}},
		{"coding", mcp.ToolVisibilityContext{Profile: codingProf, Interactive: true}},
		{"minimal", mcp.ToolVisibilityContext{Profile: minProf, Interactive: true}},
	}
	for _, tc := range hiddenContexts {
		if names := listNames(tc.vctx); slices.Contains(names, "ace_session_projects_set") {
			t.Fatalf("%s unexpectedly exposed ace_session_projects_set: %v", tc.name, names)
		}
	}

	wt := t.TempDir()
	pid := "demo-proj"
	reg := func(sid string, prof config.ModelBehaviorProfile, mutate func(*mcp.SessionState)) {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sid,
				PrimaryProjectID: &pid,
				WorktreePath:     wt,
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

	reg("orch-act", orchProf, nil)
	reg("orch-ro-prof", orchROProf, nil)
	reg("orch-ro-pol", orchProf, func(st *mcp.SessionState) { st.Policy.EditStrategyMode = edit.ModeReadOnly })
	reg("orch-ask", orchProf, func(st *mcp.SessionState) { st.Policy.Mode = "ask_plan" })
	reg("orch-flow-worker", orchProf, func(st *mcp.SessionState) { st.IsFlowWorker = true })
	reg("orch-swarm-worker", orchProf, func(st *mcp.SessionState) { st.IsSwarmWorker = true; st.SwarmIsolationMode = "blind" })
	reg("orch-side", orchProf, func(st *mcp.SessionState) { st.IsSideSession = true; st.ParentSessionID = "orch-act" })
	reg("orch-ephemeral", orchProf, func(st *mcp.SessionState) { st.EphemeralNoSessionRow = true })
	reg("orch-noninteractive", orchProf, func(st *mcp.SessionState) { st.Interactive = false })
	reg("orch-locked", orchProf, func(st *mcp.SessionState) { st.Policy.ConsecutiveGateFailures = 3 })
	reg("orch-replan", orchProf, func(st *mcp.SessionState) { st.Policy.ReplanRequired = true })
	reg("std-ephemeral", stdProf, func(st *mcp.SessionState) { st.EphemeralNoSessionRow = true })

	// Runtime negatives first: verify zero side effects across every denied session class and IDOR.
	deniedDispatches := []struct {
		sid      string
		label    string
		args     map[string]any
		wantText string
	}{
		{"orch-ro-prof", "read_only profile", map[string]any{"linked_project_ids": []string{"linked-a"}}, "disabled for read-only session"},
		{"orch-ro-pol", "read_only policy", map[string]any{"linked_project_ids": []string{"linked-a"}}, policy.ErrReadOnlyMode.Error()},
		{"orch-ask", "ask_plan mode", map[string]any{"linked_project_ids": []string{"linked-a"}}, policy.ErrReadOnlyMode.Error()},
		{"orch-flow-worker", "IsFlowWorker", map[string]any{"linked_project_ids": []string{"linked-a"}}, "disabled for flow worker"},
		{"orch-swarm-worker", "IsSwarmWorker", map[string]any{"linked_project_ids": []string{"linked-a"}}, "disabled for swarm worker"},
		{"orch-side", "IsSideSession", map[string]any{"linked_project_ids": []string{"linked-a"}}, "disabled for read-only side session"},
		{"orch-ephemeral", "EphemeralNoSessionRow", map[string]any{"linked_project_ids": []string{"linked-a"}}, "disabled for ephemeral session"},
		{"orch-noninteractive", "!Interactive", map[string]any{"linked_project_ids": []string{"linked-a"}}, "workspace admin mutations require an interactive session"},
		{"orch-locked", "3-strike hard lock", map[string]any{"linked_project_ids": []string{"linked-a"}}, policy.ErrEditHardLocked.Error()},
		{"orch-replan", "ReplanRequired", map[string]any{"linked_project_ids": []string{"linked-a"}}, policy.ErrReplanRequired.Error()},
		{"orch-act", "cross-session IDOR", map[string]any{"session_id": "foreign-session", "linked_project_ids": []string{"linked-a"}}, "ace_session_projects_set: cannot modify another session's projects"},
	}
	for _, tc := range deniedDispatches {
		res := callMCPToolRPC(t, srv, tc.sid, "ace_session_projects_set", tc.args)
		if !res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, tc.wantText) {
			t.Fatalf("%s: ace_session_projects_set = %+v, want error containing %q", tc.label, res, tc.wantText)
		}
	}
	// Defense-in-depth check: checkWorkspaceAdminMutation directly rejects EphemeralNoSessionRow
	// on standard-preset mutating admin tools that are not filtered by isToolAllowedInContext.
	if res := callMCPToolRPC(t, srv, "std-ephemeral", "ace_settings_update", map[string]any{"theme": "tokyo-night"}); !res.IsError ||
		len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "workspace admin mutations are denied for ephemeral sessions") {
		t.Fatalf("std-ephemeral ace_settings_update = %+v, want ephemeral denial from checkWorkspaceAdminMutation", res)
	}
	if admin.totalMutatingCalls() != 0 {
		t.Fatalf("denied ace_session_projects_set/admin dispatches caused %d mutating calls, want 0", admin.totalMutatingCalls())
	}

	// Positive dispatch: interactive act orchestrator succeeds with implicit self and explicit self session_id.
	if res := callMCPToolRPC(t, srv, "orch-act", "ace_session_projects_set", map[string]any{
		"linked_project_ids": []string{"linked-a", "linked-b"},
	}); res.IsError {
		t.Fatalf("orchestrator interactive act ace_session_projects_set failed: %+v", res)
	}
	if admin.setSessionProjectsCalls.Load() != 1 {
		t.Fatalf("setSessionProjectsCalls = %d, want 1", admin.setSessionProjectsCalls.Load())
	}
	got := admin.lastSessionProject
	if got.CallerSessionID != "orch-act" || got.TargetSessionID != "orch-act" ||
		got.HasPrimary || got.PrimaryProjectID != nil ||
		!got.HasLinked || !slices.Equal(got.LinkedProjectIDs, []string{"linked-a", "linked-b"}) {
		t.Fatalf("unexpected linked-only request: %+v", got)
	}

	if res := callMCPToolRPC(t, srv, "orch-act", "ace_session_projects_set", map[string]any{
		"session_id":         "orch-act",
		"primary_project_id": "demo-proj",
		"linked_project_ids": []string{},
	}); res.IsError {
		t.Fatalf("orchestrator explicit self ace_session_projects_set failed: %+v", res)
	}
	if admin.setSessionProjectsCalls.Load() != 2 {
		t.Fatalf("setSessionProjectsCalls = %d, want 2", admin.setSessionProjectsCalls.Load())
	}
	got = admin.lastSessionProject
	if got.CallerSessionID != "orch-act" || got.TargetSessionID != "orch-act" ||
		!got.HasPrimary || got.PrimaryProjectID == nil || *got.PrimaryProjectID != "demo-proj" ||
		!got.HasLinked || len(got.LinkedProjectIDs) != 0 {
		t.Fatalf("unexpected explicit-self request: %+v", got)
	}
}

func TestOrchestratorPresetTriggersPlanSwarmGate(t *testing.T) {
	fc := &stubFlowController{}
	sc := &stubSwarmController{}
	srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}),
		mcp.WithFlowController(fc), mcp.WithSwarmController(sc))
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	wt := t.TempDir()
	pid := "demo-proj"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "orch-gate",
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile: config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "orchestrator"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
		},
		TurnSeq:     1,
		Interactive: true,
	}
	if err := srv.RegisterSession("orch-gate", "tok-orch-gate", st); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	createArgs := map[string]any{
		"title": "Implement orchestrated feature",
		"nodes": []map[string]any{{
			"id": "impl", "kind": "agent", "title": "Implement", "prompt_spec": "implement the change",
		}},
	}
	res := callMCPToolRPC(t, srv, "orch-gate", "ace_flow_create", createArgs)
	if !res.IsError || !strings.Contains(res.Content[0].Text, `ace_swarm_start (preset="plan" or preset="explore")`) {
		t.Fatalf("orchestrator ace_flow_create without swarm = %+v, want plan-swarm gate denial", res)
	}
	if fc.createCalls.Load() != 0 || sc.startCalls.Load() != 0 {
		t.Fatalf("gate denial leaked side effects: create=%d start=%d, want 0/0", fc.createCalls.Load(), sc.startCalls.Load())
	}

	sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-orch-gate", Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
	if sres := callMCPToolRPC(t, srv, "orch-gate", "ace_swarm_start", map[string]any{
		"goal": "scope the change", "preset": "plan", "wait": false,
	}); sres.IsError {
		t.Fatalf("orchestrator ace_swarm_start(plan) = %+v, want success", sres)
	}
	if res := callMCPToolRPC(t, srv, "orch-gate", "ace_flow_create", createArgs); res.IsError {
		t.Fatalf("orchestrator ace_flow_create after plan swarm = %+v, want success", res)
	}
	if fc.createCalls.Load() != 1 {
		t.Fatalf("orchestrator createCalls = %d, want 1", fc.createCalls.Load())
	}
}

func TestAceReadBatchPathsBatchModesAndCaps(t *testing.T) {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 4000
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage
	srv, _, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})

	writeFile := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wt, rel), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeFile("a.txt", "alpha line 1\nalpha line 2\n")
	writeFile("b.txt", "beta line 1\nbeta line 2\n")

	t.Run("single path backward compat", func(t *testing.T) {
		res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"path": "a.txt"})
		if res.IsError || res.Content[0].Text != "alpha line 1\nalpha line 2\n" {
			t.Fatalf("single-path raw read = %+v, want exact file content", res)
		}
		hash := callMCPTool(t, srv, sid, "ace_read", map[string]any{"path": "a.txt", "mode": "hashline"})
		if hash.IsError || !strings.Contains(hash.Content[0].Text, "alpha line 1") || !strings.Contains(hash.Content[0].Text, "|") {
			t.Fatalf("single-path hashline read = %+v, want line:hash4| text lines", hash)
		}
	})

	t.Run("batch happy path raw/hashline/outline", func(t *testing.T) {
		raw := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt", "b.txt"}})
		if raw.IsError {
			t.Fatalf("batch raw read = %+v, want success", raw)
		}
		want := "=== a.txt ===\nalpha line 1\nalpha line 2\n\n\n=== b.txt ===\nbeta line 1\nbeta line 2\n"
		if !strings.HasPrefix(raw.Content[0].Text, "=== a.txt ===\nalpha line 1\nalpha line 2") {
			t.Fatalf("batch raw prefix = %q", raw.Content[0].Text)
		}
		if !strings.Contains(raw.Content[0].Text, "\n\n=== b.txt ===\nbeta line 1") {
			t.Fatalf("batch raw blocks not separated by blank line: %q", raw.Content[0].Text)
		}
		if strings.Count(raw.Content[0].Text, "=== ") != 2 {
			t.Fatalf("batch raw header count != 2: %q", raw.Content[0].Text)
		}
		_ = want
		hash := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt", "b.txt"}, "mode": "hashline"})
		if hash.IsError || strings.Count(hash.Content[0].Text, "=== ") != 2 || !strings.Contains(hash.Content[0].Text, "|") {
			t.Fatalf("batch hashline read = %+v", hash)
		}
		outline := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt"}, "mode": "outline"})
		if outline.IsError || !strings.HasPrefix(outline.Content[0].Text, "=== a.txt ===") {
			t.Fatalf("batch outline read = %+v", outline)
		}
	})

	t.Run("mutual exclusion and shape validation", func(t *testing.T) {
		both := callMCPTool(t, srv, sid, "ace_read", map[string]any{"path": "a.txt", "paths": []string{"b.txt"}})
		if !both.IsError || !strings.Contains(both.Content[0].Text, "exactly one of path or paths") {
			t.Fatalf("both path and paths = %+v, want mutual-exclusion error", both)
		}
		neither := callMCPTool(t, srv, sid, "ace_read", map[string]any{})
		if !neither.IsError || !strings.Contains(neither.Content[0].Text, "exactly one of path or paths") {
			t.Fatalf("neither path nor paths = %+v, want required-one error", neither)
		}
		emptyList := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{}})
		if !emptyList.IsError || !strings.Contains(emptyList.Content[0].Text, "exactly one of path or paths") {
			t.Fatalf("empty paths = %+v, want required-one error", emptyList)
		}
		blank := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt", "   "}})
		if !blank.IsError || !strings.Contains(blank.Content[0].Text, "paths[1] must be non-empty") {
			t.Fatalf("blank batch entry = %+v, want blank-entry error", blank)
		}
		tooMany := make([]string, 21)
		for i := range tooMany {
			tooMany[i] = "a.txt"
		}
		many := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": tooMany})
		if !many.IsError || !strings.Contains(many.Content[0].Text, "at most 20 files") {
			t.Fatalf("21 batch paths = %+v, want >20 rejection", many)
		}
		if !strings.Contains(many.Content[0].Text, "got 21") {
			t.Fatalf("21 batch paths error = %q, want got 21 detail", many.Content[0].Text)
		}
	})

	t.Run("policy denied path inside batch fails closed with zero leakage", func(t *testing.T) {
		secretDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(secretDir, "secret.txt"), []byte("TOP-SECRET-CONTENT\n"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}
		denied := filepath.Join(secretDir, "secret.txt")
		res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt", denied}})
		if !res.IsError {
			t.Fatalf("batch with denied path = %+v, want fail-closed error", res)
		}
		if text := res.Content[0].Text; strings.Contains(text, "alpha line 1") || strings.Contains(text, "TOP-SECRET-CONTENT") {
			t.Fatalf("batch denial leaked file content: %q", text)
		}
		missing := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"a.txt", "missing.txt"}})
		if !missing.IsError || strings.Contains(missing.Content[0].Text, "alpha line 1") {
			t.Fatalf("batch with missing file = %+v, want fail-closed error without leakage", missing)
		}
	})

	t.Run("aggregate cap truncates cleanly", func(t *testing.T) {
		big := strings.Repeat("line payload\n", 600)
		writeFile("big1.txt", big)
		writeFile("big2.txt", big)
		writeFile("big3.txt", big)
		res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"big1.txt", "big2.txt", "big3.txt"}})
		if res.IsError {
			t.Fatalf("big batch read = %+v, want truncated success", res)
		}
		text := res.Content[0].Text
		if !strings.Contains(text, "batch truncated: aggregate cap reached (1200 lines / 65536 bytes)") {
			t.Fatalf("big batch missing truncation footer: %q", text[len(text)-200:])
		}
		if !strings.Contains(text, "=== big1.txt ===") {
			t.Fatalf("big batch dropped the first file: %q", text[:120])
		}
		if strings.Contains(text, "=== big3.txt ===") {
			t.Fatalf("big batch emitted a block past the aggregate cap")
		}
		if got := strings.Count(text, "\n"); got > 1210 {
			t.Fatalf("big batch line count = %d, want <= ~1200 + footer", got)
		}
	})

	t.Run("batch rejects more than 65536 bytes even inside line cap", func(t *testing.T) {
		wide := fmt.Sprintf("%s\n", strings.Repeat("x", 4096))
		for _, name := range []string{"w1.txt", "w2.txt"} {
			writeFile(name, strings.Repeat(wide, 10))
		}
		// 2 files x 10 lines x 4096 bytes = ~82KB with only ~22 lines: byte cap must trigger.
		res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{"w1.txt", "w2.txt"}})
		if res.IsError {
			t.Fatalf("wide batch read = %+v, want truncated success", res)
		}
		if !strings.Contains(res.Content[0].Text, "batch truncated: aggregate cap reached") {
			t.Fatalf("wide batch missing byte-cap truncation footer: %q", res.Content[0].Text[len(res.Content[0].Text)-200:])
		}
		if strings.Contains(res.Content[0].Text, "=== w2.txt ===") {
			t.Fatalf("wide batch emitted a block past the byte cap")
		}
	})
}

// batchLineCount mirrors the aggregate-cap line accounting used by ace_read batch assembly.
func batchLineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// TestAceReadBatchSkillHookFailClosedAndLargeFirstFile pins two batch ace_read invariants:
// a denied or missing path anywhere in paths[] must suppress every skill-hit callback, and a
// leading file larger than the aggregate cap must still return a usable truncated prefix.
func TestAceReadBatchSkillHookFailClosedAndLargeFirstFile(t *testing.T) {
	prof := config.ModelBehaviorProfile{}
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 4000
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage
	srv, _, _, sid, tok, wt := setupMCPFixture(t, prof, false, &stubExec{})

	var hits atomic.Int32
	srv.SetSkillHitHook(func(_ context.Context, _, _, _ string) { hits.Add(1) })

	skillsMount := filepath.Join(wt, "skills-mount")
	skillDir := filepath.Join(skillsMount, "go-testing")
	deniedDir := t.TempDir()
	for _, d := range []string{skillDir, deniedDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	write(skillFile, "# Go Testing Skill\n")
	write(filepath.Join(wt, "a.txt"), "alpha line 1\n")
	write(filepath.Join(deniedDir, "secret.txt"), "TOP-SECRET-CONTENT\n")
	write(filepath.Join(wt, "big.txt"), strings.Repeat("line payload\n", 1500))
	write(filepath.Join(wt, "wide.txt"), strings.Repeat(fmt.Sprintf("%s\n", strings.Repeat("x", 4096)), 20))

	pid := "proj-1"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			SkillsMountDir:   skillsMount,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     prof,
		TurnSeq:     1,
		Interactive: true,
	}
	if err := srv.RegisterSession(sid, tok, st); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	t.Run("denied or missing batch entry suppresses skill hit", func(t *testing.T) {
		denied := filepath.Join(deniedDir, "secret.txt")
		res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{skillFile, denied}})
		if !res.IsError {
			t.Fatalf("batch with denied path = %+v, want fail-closed error", res)
		}
		if hits.Load() != 0 {
			t.Fatalf("skillHitHook fired %d times on a denied batch, want 0", hits.Load())
		}
		missing := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{skillFile, "missing.txt"}})
		if !missing.IsError {
			t.Fatalf("batch with missing file = %+v, want fail-closed error", missing)
		}
		if hits.Load() != 0 {
			t.Fatalf("skillHitHook fired %d times on a missing-file batch, want 0", hits.Load())
		}
		// Positive controls: a successful single read and a successful batch each attribute once.
		single := callMCPTool(t, srv, sid, "ace_read", map[string]any{"path": skillFile})
		if single.IsError {
			t.Fatalf("single skill read = %+v, want success", single)
		}
		if hits.Load() != 1 {
			t.Fatalf("skillHitHook fired %d times after a successful single read, want 1", hits.Load())
		}
		batch := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{skillFile, "a.txt"}})
		if batch.IsError {
			t.Fatalf("batch with skill + valid file = %+v, want success", batch)
		}
		if hits.Load() != 2 {
			t.Fatalf("skillHitHook fired %d times after a successful batch, want 2", hits.Load())
		}
	})

	t.Run("large first file returns non-empty truncated prefix within caps", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			file string
			want string
		}{
			{"line cap", "big.txt", "line payload"},
			{"byte cap", "wide.txt", "xxxx"},
		} {
			res := callMCPTool(t, srv, sid, "ace_read", map[string]any{"paths": []string{tc.file, "a.txt"}})
			if res.IsError {
				t.Fatalf("%s: batch read = %+v, want truncated success", tc.name, res)
			}
			text := res.Content[0].Text
			if !strings.Contains(text, "=== "+tc.file+" ===") {
				t.Fatalf("%s: truncated batch dropped the file header: %q", tc.name, text[:min(len(text), 120)])
			}
			if !strings.Contains(text, "batch truncated: aggregate cap reached (1200 lines / 65536 bytes)") {
				t.Fatalf("%s: truncated batch missing footer: %q", tc.name, text[max(0, len(text)-200):])
			}
			if !strings.Contains(text, tc.want) {
				t.Fatalf("%s: truncated batch returned an empty body: %q", tc.name, text[:min(len(text), 200)])
			}
			if strings.Contains(text, "=== a.txt ===") {
				t.Fatalf("%s: truncated batch emitted a block past the aggregate cap", tc.name)
			}
			if lines := batchLineCount(text); lines > 1200 {
				t.Fatalf("%s: truncated batch lines = %d, want <= 1200", tc.name, lines)
			}
			if len(text) > 65536 {
				t.Fatalf("%s: truncated batch bytes = %d, want <= 65536", tc.name, len(text))
			}
		}
	})
}
