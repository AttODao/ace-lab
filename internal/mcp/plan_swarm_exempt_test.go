package mcp_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

// exemptFixture wires a flow+swarm server plus an act-mode session whose profile opts into
// the bounded follow-up exemption with plan_swarm_exempt_max_files = exemptMax.
type exemptFixture struct {
	t    *testing.T
	srv  *mcp.Server
	fc   *stubFlowController
	sc   *stubSwarmController
	st   *mcp.SessionState
	sid  string
	wt   string
	proj string
}

func newExemptFixture(t *testing.T, sid string, exemptMax int) *exemptFixture {
	t.Helper()
	fc := &stubFlowController{}
	sc := &stubSwarmController{}
	srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}),
		mcp.WithFlowController(fc), mcp.WithSwarmController(sc))
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	wt := t.TempDir()
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		if err := os.WriteFile(filepath.Join(wt, name), []byte("package demo\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	pid := "demo-proj"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile: config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
			WorkflowPolicy: config.WorkflowPolicyConfig{
				RequirePlanAboveFiles:    3,
				MaxSameErrorBeforeReplan: 2,
				ReviewStrictness:         "standard",
				PlanSwarmExemptMaxFiles:  exemptMax,
			},
		},
		TurnSeq:     1,
		Interactive: true,
	}
	if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
		t.Fatalf("RegisterSession %s: %v", sid, err)
	}
	return &exemptFixture{t: t, srv: srv, fc: fc, sc: sc, st: st, sid: sid, wt: wt, proj: pid}
}

// seedLaunch runs a fresh plan swarm and creates a flow whose agent node declares targets,
// then advances to the next act turn so no swarm credit survives.
func (f *exemptFixture) seedLaunch(targets ...string) {
	f.t.Helper()
	f.sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-" + f.sid, Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
	res := callMCPToolRPC(f.t, f.srv, f.sid, "ace_swarm_start", map[string]any{
		"goal": "scope the implementation", "preset": "plan", "wait": false,
	})
	if res.IsError {
		f.t.Fatalf("ace_swarm_start(plan) = %+v, want success", res)
	}
	createArgs := map[string]any{
		"title": "実装フロー",
		"nodes": []map[string]any{{
			"id": "impl", "kind": "agent", "title": "実装", "prompt_spec": "implement the change",
			"target_paths": targets,
		}},
	}
	if res := callMCPToolRPC(f.t, f.srv, f.sid, "ace_flow_create", createArgs); res.IsError {
		f.t.Fatalf("ace_flow_create = %+v, want success", res)
	}
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		f.t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
}

func (f *exemptFixture) addNodes(targets []string, agentNodes int) mcp.CallToolResult {
	f.t.Helper()
	nodes := make([]map[string]any, 0, agentNodes+1)
	for i := 0; i < agentNodes; i++ {
		node := map[string]any{
			"id":          "fix" + string(rune('a'+i)),
			"kind":        "agent",
			"title":       "修正",
			"prompt_spec": "fix the review findings",
		}
		if targets != nil {
			node["target_paths"] = targets
		}
		nodes = append(nodes, node)
	}
	nodes = append(nodes, map[string]any{
		"id": "verify", "kind": "exec", "title": "検証", "prompt_spec": "go build ./...",
	})
	return callMCPToolRPC(f.t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "run-stub-1",
		"nodes":  nodes,
	})
}

func (f *exemptFixture) flowTargets(runID string) map[string]bool {
	if fs := f.st.FlowScopes[runID]; fs != nil {
		return fs.ActiveTargetPaths
	}
	return nil
}

func (f *exemptFixture) flowAgentGen(runID string) int {
	if fs := f.st.FlowScopes[runID]; fs != nil {
		return fs.AgentFlowGen
	}
	return 0
}

func TestPlanSwarmExemptBoundedFollowUpS1ToS9(t *testing.T) {
	const gateMsg = `ace_swarm_start (preset="plan" or preset="explore")`

	// S1: a single agent follow-up that only re-touches active flow target files is exempt
	// once per option, including duplicate spellings of the same canonical path.
	t.Run("S1_exempts_single_agent_followup_on_active_targets", func(t *testing.T) {
		f := newExemptFixture(t, "s1-exempt", 4)
		f.seedLaunch("a.go", "b.go")
		if len(f.flowTargets("run-stub-1")) != 2 {
			t.Fatalf("ActiveTargetPaths = %v, want 2 recorded targets", f.flowTargets("run-stub-1"))
		}
		res := f.addNodes([]string{"a.go", "b.go", "./a.go"}, 1)
		if res.IsError {
			t.Fatalf("exempt follow-up = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("addNodesCalls = %d, want 1", f.fc.addNodesCalls.Load())
		}
		if f.fc.lastAddNodes.Nodes[0].TargetPaths == nil {
			t.Fatal("normalized add_nodes node lost target_paths")
		}
	})

	// S2: a follow-up touching any new untouched file is rejected with 0 flow side effects.
	t.Run("S2_rejects_new_untouched_file", func(t *testing.T) {
		f := newExemptFixture(t, "s2-newfile", 4)
		f.seedLaunch("a.go")
		before := f.fc.addNodesCalls.Load()
		res := f.addNodes([]string{"a.go", "c.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("new-file follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != before {
			t.Fatalf("denied follow-up leaked AddNodes calls: %d -> %d", before, f.fc.addNodesCalls.Load())
		}
	})

	// S3: more than one kind="agent" node is never exempt.
	t.Run("S3_rejects_multiple_agent_nodes", func(t *testing.T) {
		f := newExemptFixture(t, "s3-multi", 4)
		f.seedLaunch("a.go", "b.go")
		res := f.addNodes([]string{"a.go"}, 2)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("multi-agent follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("multi-agent denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
	})

	// S4: an agent node without target_paths is never exempt.
	t.Run("S4_rejects_empty_target_paths", func(t *testing.T) {
		f := newExemptFixture(t, "s4-empty", 4)
		f.seedLaunch("a.go")
		res := f.addNodes(nil, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("empty target_paths follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("empty target_paths denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
	})

	// S5: distinct canonical targets over plan_swarm_exempt_max_files are rejected even when
	// every path is active.
	t.Run("S5_rejects_targets_over_max_files_bound", func(t *testing.T) {
		f := newExemptFixture(t, "s5-bound", 2)
		f.seedLaunch("a.go", "b.go", "c.go")
		res := f.addNodes([]string{"a.go", "b.go", "c.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("over-bound follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("over-bound denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
		// Exactly MaxFiles distinct targets stays allowed (boundary).
		if res := f.addNodes([]string{"a.go", "b.go"}, 1); res.IsError {
			t.Fatalf("boundary follow-up = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("boundary addNodesCalls = %d, want 1", f.fc.addNodesCalls.Load())
		}
	})

	// S6: ace_flow_create is never exempt, even with target_paths and active targets.
	t.Run("S6_never_exempts_flow_create", func(t *testing.T) {
		f := newExemptFixture(t, "s6-create", 4)
		f.seedLaunch("a.go")
		createArgs := map[string]any{
			"title": "追加入力フロー",
			"nodes": []map[string]any{{
				"id": "impl2", "kind": "agent", "title": "再実装", "prompt_spec": "re-implement",
				"target_paths": []string{"a.go"},
			}},
		}
		res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", createArgs)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("ace_flow_create with target_paths = %+v, want plan-swarm denial", res)
		}
		if f.fc.createCalls.Load() != 1 {
			t.Fatalf("create denial leaked CreateAndStart calls: %d, want 1 (seed only)", f.fc.createCalls.Load())
		}
	})

	// S7: plan_swarm_exempt_max_files = 0 (the default) keeps the gate fail-closed.
	t.Run("S7_default_zero_stays_fail_closed", func(t *testing.T) {
		f := newExemptFixture(t, "s7-zero", 0)
		f.seedLaunch("a.go", "b.go")
		res := f.addNodes([]string{"a.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("zero-opt-in follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("zero-opt-in denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
	})

	// S8: the exemption requires recorded active flow targets; EditedFiles alone never unlocks
	// it, and a blank target_paths entry fails closed at normalization.
	t.Run("S8_requires_active_flow_targets_and_rejects_blank_entries", func(t *testing.T) {
		f := newExemptFixture(t, "s8-edited", 4)
		f.seedLaunch()
		f.st.EditedFiles["internal/mcp/server.go"] = true
		before := f.fc.addNodesCalls.Load()
		res := f.addNodes([]string{"a.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("follow-up without active flow targets = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != before {
			t.Fatalf("no-active-target denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
		blank := f.addNodes([]string{"a.go", "  "}, 1)
		if !blank.IsError || !strings.Contains(blank.Content[0].Text, "target_paths[1] must be non-empty") {
			t.Fatalf("blank target_paths entry = %+v, want normalization rejection", blank)
		}
		if f.fc.addNodesCalls.Load() != before {
			t.Fatalf("blank-entry denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
	})

	// S9: ResetSessionAfterRewind clears the active flow target set, so a post-rewind follow-up
	// is denied again with 0 side effects.
	t.Run("S9_rewind_clears_active_flow_targets", func(t *testing.T) {
		f := newExemptFixture(t, "s9-rewind", 4)
		f.seedLaunch("a.go", "b.go")
		if len(f.flowTargets("run-stub-1")) != 2 {
			t.Fatalf("pre-rewind ActiveTargetPaths = %v, want 2", f.flowTargets("run-stub-1"))
		}
		if !f.srv.ResetSessionAfterRewind(f.sid, 1) {
			t.Fatal("ResetSessionAfterRewind failed")
		}
		if len(f.st.FlowScopes) != 0 || len(f.flowTargets("run-stub-1")) != 0 {
			t.Fatalf("rewind kept FlowScopes = %v", f.st.FlowScopes)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2, act) failed")
		}
		res := f.addNodes([]string{"a.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("post-rewind follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("post-rewind denial leaked AddNodes calls: %d", f.fc.addNodesCalls.Load())
		}
	})
}

// seedExecOnlyLaunch creates an exec-only flow that declares target_paths, then advances to
// the next act turn. An exec-only wave must never record active flow targets nor set
// AgentFlowGen, so it can never unlock the kind="agent" follow-up exemption.
func (f *exemptFixture) seedExecOnlyLaunch(targets ...string) {
	f.t.Helper()
	createArgs := map[string]any{
		"title": "検証フロー",
		"nodes": []map[string]any{{
			"id": "verify", "kind": "exec", "title": "検証", "prompt_spec": "go build ./...",
			"target_paths": targets,
		}},
	}
	if res := callMCPToolRPC(f.t, f.srv, f.sid, "ace_flow_create", createArgs); res.IsError {
		f.t.Fatalf("exec-only ace_flow_create = %+v, want success", res)
	}
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		f.t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
}

// TestPlanSwarmExemptHardenedFollowUpNegatives pins the negative regressions of the bounded
// follow-up exemption: an exec-only flow, or main-session EditedFiles, must never unlock
// kind="agent" nodes, while a genuine follow-up on recorded agent-flow targets still works.
func TestPlanSwarmExemptHardenedFollowUpNegatives(t *testing.T) {
	const gateMsg = `ace_swarm_start (preset="plan" or preset="explore")`

	// N1: an exec-only ace_flow_create carrying target_paths must not arm the exemption.
	t.Run("N1_exec_only_create_targets_never_unlock_agent_followup", func(t *testing.T) {
		f := newExemptFixture(t, "n1-exec-only", 4)
		f.seedExecOnlyLaunch("a.go", "b.go")
		if len(f.flowTargets("run-stub-1")) != 0 {
			t.Fatalf("exec-only flow recorded ActiveTargetPaths = %v, want none", f.flowTargets("run-stub-1"))
		}
		if f.flowAgentGen("run-stub-1") != 0 {
			t.Fatalf("exec-only flow set AgentFlowGen = %d, want 0", f.flowAgentGen("run-stub-1"))
		}
		res := f.addNodes([]string{"a.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("agent follow-up after exec-only flow = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("exec-only deny leaked AddNodes calls: %d, want 0", f.fc.addNodesCalls.Load())
		}
	})

	// N2: main-session EditedFiles alone must never widen the exemption set.
	t.Run("N2_edited_files_alone_never_unlock_exemption", func(t *testing.T) {
		f := newExemptFixture(t, "n2-edited-files", 4)
		f.seedLaunch("a.go")
		f.st.EditedFiles["c.go"] = true
		res := f.addNodes([]string{"c.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("EditedFiles-only follow-up = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("EditedFiles-only deny leaked AddNodes calls: %d, want 0", f.fc.addNodesCalls.Load())
		}
	})

	// N3: a legitimate single-agent follow-up on recorded agent-flow targets succeeds once a
	// Plan-Swarm-authorized agent flow has been launched in this session.
	t.Run("N3_followup_on_active_flow_targets_after_agent_flow_succeeds", func(t *testing.T) {
		f := newExemptFixture(t, "n3-followup-ok", 4)
		f.seedLaunch("a.go", "b.go")
		if f.flowAgentGen("run-stub-1") <= 0 {
			t.Fatalf("AgentFlowGen = %d, want > 0 after a plan-authorized agent flow", f.flowAgentGen("run-stub-1"))
		}
		if len(f.flowTargets("run-stub-1")) != 2 {
			t.Fatalf("ActiveTargetPaths = %v, want 2 recorded agent-flow targets", f.flowTargets("run-stub-1"))
		}
		res := f.addNodes([]string{"b.go"}, 1)
		if res.IsError {
			t.Fatalf("legitimate follow-up on active flow targets = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("addNodesCalls = %d, want 1", f.fc.addNodesCalls.Load())
		}
	})

	// N4: a bounded single-file exempt follow-up must NEVER arm per-turn agent-flow credit.
	// After one exempt ace_flow_add_nodes succeeds in turn N, a second ace_flow_add_nodes in
	// the SAME turn N that touches an untouched file or carries 2 agent nodes is denied again
	// with 0 additional AddNodes side effects; only a repeated bounded single-file follow-up
	// stays allowed.
	t.Run("N4_exempt_followup_never_escalates_same_turn", func(t *testing.T) {
		f := newExemptFixture(t, "n4-no-escalation", 4)
		f.seedLaunch("a.go", "b.go")
		turnGenBefore := f.st.TurnGen
		if f.flowAgentGen("run-stub-1") == turnGenBefore {
			t.Fatalf("precondition: AgentFlowGen = %d, want stale generation before turn %d", f.flowAgentGen("run-stub-1"), turnGenBefore)
		}
		if res := f.addNodes([]string{"a.go"}, 1); res.IsError {
			t.Fatalf("bounded 1-file exempt follow-up = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("addNodesCalls = %d, want 1 after the exempt follow-up", f.fc.addNodesCalls.Load())
		}
		if f.flowAgentGen("run-stub-1") == turnGenBefore {
			t.Fatalf("exempt follow-up armed AgentFlowGen = %d, want it left stale (%d)", f.flowAgentGen("run-stub-1"), turnGenBefore-1)
		}
		// Same turn, untouched file: still denied.
		untouched := f.addNodes([]string{"a.go", "c.go"}, 1)
		if !untouched.IsError || !strings.Contains(untouched.Content[0].Text, gateMsg) {
			t.Fatalf("same-turn untouched-file follow-up = %+v, want plan-swarm denial", untouched)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("same-turn untouched-file denial leaked AddNodes calls: %d, want 1", f.fc.addNodesCalls.Load())
		}
		// Same turn, two agent nodes on active targets: still denied.
		twoAgents := f.addNodes([]string{"a.go"}, 2)
		if !twoAgents.IsError || !strings.Contains(twoAgents.Content[0].Text, gateMsg) {
			t.Fatalf("same-turn multi-agent follow-up = %+v, want plan-swarm denial", twoAgents)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("same-turn multi-agent denial leaked AddNodes calls: %d, want 1", f.fc.addNodesCalls.Load())
		}
		// A repeated bounded single-file follow-up on active targets still succeeds.
		if res := f.addNodes([]string{"b.go"}, 1); res.IsError {
			t.Fatalf("repeated bounded follow-up on active targets = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 2 {
			t.Fatalf("addNodesCalls = %d, want 2 after the repeated bounded follow-up", f.fc.addNodesCalls.Load())
		}
	})

	// Regression (Finding 4 & 11): unauthorized caller n.RepoPath is rejected fail-closed
	// by ace_flow_create with zero controller calls and zero leaked ActiveTargetPaths.
	t.Run("unauthorized_repo_path_never_widens_target_paths", func(t *testing.T) {
		f := newExemptFixture(t, "s-unauth-repopath", 4)
		outsideDir := t.TempDir()
		f.sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-unauth-rp", Kind: "plan", Preset: "plan", Status: "done", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
			"goal": "plan repo path guard", "preset": "plan", "wait": false,
		}); res.IsError {
			t.Fatalf("plan swarm failed: %+v", res)
		}
		res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Unauthorized repo_path target test",
			"nodes": []map[string]any{{
				"id":           "impl",
				"kind":         "agent",
				"title":        "Implement",
				"prompt_spec":  "impl",
				"repo_path":    outsideDir,
				"target_paths": []string{"secret.txt"},
			}},
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, "repo_path denied by policy") {
			t.Fatalf("unauthorized repo_path must be rejected fail-closed: %+v", res)
		}
		if f.fc.createCalls.Load() != 0 {
			t.Fatalf("unauthorized repo_path leaked CreateAndStart calls: %d, want 0", f.fc.createCalls.Load())
		}
		if got := f.flowTargets("run-stub-1"); len(got) != 0 {
			t.Fatalf("unauthorized repo_path leaked ActiveTargetPaths = %v, want empty", got)
		}
	})
}

// TestFlowCreateResetsActiveFlowTargetPaths proves a brand-new ace_flow_create run replaces
// the recorded active flow target set for that run ID, so FlowScopes[runID].ActiveTargetPaths
// strictly reflects that flow run's kind="agent" target_paths.
func TestFlowCreateResetsActiveFlowTargetPaths(t *testing.T) {
	const gateMsg = `ace_swarm_start (preset="plan" or preset="explore")`

	// startAgentFlow runs a plan swarm in the CURRENT turn and creates an agent flow with the
	// given target_paths (nil = no target_paths), leaving the turn generation untouched.
	startAgentFlow := func(t *testing.T, f *exemptFixture, runID string, targets []string) {
		t.Helper()
		f.sc.startResp = &mcp.SwarmRunInfo{ID: runID, Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
			"goal": "scope the next flow", "preset": "plan", "wait": false,
		}); res.IsError {
			t.Fatalf("ace_swarm_start(plan) = %+v, want success", res)
		}
		node := map[string]any{
			"id": "impl", "kind": "agent", "title": "実装", "prompt_spec": "implement the change",
		}
		if targets != nil {
			node["target_paths"] = targets
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "次のフロー",
			"nodes": []map[string]any{node},
		}); res.IsError {
			t.Fatalf("ace_flow_create = %+v, want success", res)
		}
	}

	// R1: the new run's targets replace the previous run's targets entirely.
	t.Run("R1_new_flow_create_replaces_previous_targets", func(t *testing.T) {
		f := newExemptFixture(t, "r1-reset", 4)
		f.seedLaunch("a.go", "b.go")
		if len(f.flowTargets("run-stub-1")) != 2 {
			t.Fatalf("precondition ActiveTargetPaths = %v, want 2 recorded targets", f.flowTargets("run-stub-1"))
		}
		startAgentFlow(t, f, "swarm2-r1-reset", []string{"c.go"})
		keys := make([]string, 0, len(f.flowTargets("run-stub-1")))
		for p := range f.flowTargets("run-stub-1") {
			keys = append(keys, p)
		}
		if len(keys) != 1 || !strings.HasSuffix(keys[0], "c.go") {
			t.Fatalf("ActiveTargetPaths = %v, want exactly the new run's c.go target", keys)
		}
		// The next turn's exemption follows the new run only: a superseded target is denied
		// while the active run's target stays exempt.
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3, act) failed")
		}
		stale := f.addNodes([]string{"a.go"}, 1)
		if !stale.IsError || !strings.Contains(stale.Content[0].Text, gateMsg) {
			t.Fatalf("follow-up on a superseded run target = %+v, want plan-swarm denial", stale)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("superseded-target denial leaked AddNodes calls: %d, want 0", f.fc.addNodesCalls.Load())
		}
		if res := f.addNodes([]string{"c.go"}, 1); res.IsError {
			t.Fatalf("follow-up on the active run target = %+v, want success", res)
		}
		if f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("addNodesCalls = %d, want 1", f.fc.addNodesCalls.Load())
		}
	})

	// R2: a new run that declares no agent targets clears the set entirely.
	t.Run("R2_new_flow_create_without_agent_targets_clears_set", func(t *testing.T) {
		f := newExemptFixture(t, "r2-reset-empty", 4)
		f.seedLaunch("a.go", "b.go")
		startAgentFlow(t, f, "swarm2-r2-reset", nil)
		if len(f.flowTargets("run-stub-1")) != 0 {
			t.Fatalf("ActiveTargetPaths = %v, want the set cleared by the new target_paths-free run", f.flowTargets("run-stub-1"))
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3, act) failed")
		}
		res := f.addNodes([]string{"a.go"}, 1)
		if !res.IsError || !strings.Contains(res.Content[0].Text, gateMsg) {
			t.Fatalf("follow-up after target_paths-free flow = %+v, want plan-swarm denial", res)
		}
		if f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("cleared-target denial leaked AddNodes calls: %d, want 0", f.fc.addNodesCalls.Load())
		}
	})
}

// TestFlowAddNodesTargetPathsSchemaAdvertised pins the optional target_paths schema on both
// flow node input schemas so MCP clients can discover the bounded exemption input.
func TestFlowAddNodesTargetPathsSchemaAdvertised(t *testing.T) {
	f := newExemptFixture(t, "schema-targets", 4)
	for _, tool := range []string{"ace_flow_create", "ace_flow_add_nodes"} {
		var found bool
		for _, def := range f.srv.ListTools(f.st.Profile) {
			if def.Name != tool {
				continue
			}
			found = true
			props := def.InputSchema["properties"].(map[string]any)
			nodes := props["nodes"].(map[string]any)
			items := nodes["items"].(map[string]any)
			nodeProps := items["properties"].(map[string]any)
			tp, ok := nodeProps["target_paths"].(map[string]any)
			if !ok {
				t.Fatalf("%s node schema missing target_paths", tool)
			}
			if tp["type"] != "array" {
				t.Fatalf("%s target_paths type = %v, want array", tool, tp["type"])
			}
			itemSchema, ok := tp["items"].(map[string]any)
			if !ok || itemSchema["type"] != "string" {
				t.Fatalf("%s target_paths items = %v, want string items", tool, tp["items"])
			}
		}
		if !found {
			t.Fatalf("%s missing from orchestrator tool table", tool)
		}
	}
}

// (h) Multi-active-flow omitted run_id fail-closed on mutating flow tools, AND FlowScopes
// isolation for ActiveTargetPaths (Flow 2 cannot borrow Flow 1 targets, creating Flow 2
// does not wipe Flow 1 targets).
func TestMultiActiveFlowGuardsAndTargetPathsIsolation(t *testing.T) {
	const gateMsg = `ace_swarm_start (preset="plan" or preset="explore")`
	f := newScopedSwarmFixture(t, "act", 4, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		if err := os.WriteFile(filepath.Join(f.repoA, name), []byte("package demo\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// Launch Flow 1 with target_paths=["a.go"].
	if res := f.startSwarm("plan-f1", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
		t.Fatalf("plan-f1 failed: %+v", res)
	}
	c1 := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー1",
		"nodes": []map[string]any{{
			"id": "impl1", "kind": "agent", "title": "実装1", "prompt_spec": "impl 1",
			"target_paths": []string{"a.go"},
		}},
	})
	if c1.IsError {
		t.Fatalf("flow 1 create failed: %+v", c1)
	}

	// Launch a fresh plan and Flow 2 with target_paths=["b.go"].
	if res := f.startSwarm("plan-f2", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
		t.Fatalf("plan-f2 failed: %+v", res)
	}
	c2 := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー2",
		"nodes": []map[string]any{{
			"id": "impl2", "kind": "agent", "title": "実装2", "prompt_spec": "impl 2",
			"target_paths": []string{"b.go"},
		}},
	})
	if c2.IsError {
		t.Fatalf("flow 2 create failed: %+v", c2)
	}

	// Creating Flow 2 must NOT wipe Flow 1's ActiveTargetPaths!
	if fs1 := f.st.FlowScopes["flow-run-1"]; fs1 == nil || len(fs1.ActiveTargetPaths) != 1 {
		t.Fatalf("creating flow-run-2 wiped flow-run-1 targets: %+v", fs1)
	}
	if fs2 := f.st.FlowScopes["flow-run-2"]; fs2 == nil || len(fs2.ActiveTargetPaths) != 1 {
		t.Fatalf("flow-run-2 targets missing: %+v", fs2)
	}

	// Multi-active-flow fail-closed guard: omitting run_id on mutating flow tools must fail with 0 side effects.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"nodes": []map[string]any{{"id": "x", "kind": "exec", "title": "X", "prompt_spec": "true"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "specify run_id explicitly") {
		t.Fatalf("omitted run_id add_nodes with 2 active flows must fail closed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_node_action", map[string]any{
		"node_id": "impl1", "action": "steer", "text": "hi",
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "specify run_id explicitly") {
		t.Fatalf("omitted run_id node_action with 2 active flows must fail closed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_cancel", map[string]any{}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "specify run_id explicitly") {
		t.Fatalf("omitted run_id cancel with 2 active flows must fail closed: %+v", res)
	}
	if f.fc.addNodesCalls.Load() != 0 || f.fc.actionCalls.Load() != 0 || f.fc.cancelCalls.Load() != 0 {
		t.Fatalf("ambiguous multi-flow calls caused side effects: add=%d action=%d cancel=%d",
			f.fc.addNodesCalls.Load(), f.fc.actionCalls.Load(), f.fc.cancelCalls.Load())
	}

	// Advance to Turn 2 so only bounded ActiveTargetPaths exemption applies.
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}

	// Flow 2 CANNOT borrow Flow 1's target a.go!
	borrow := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-2",
		"nodes": []map[string]any{{
			"id": "fix-borrow", "kind": "agent", "title": "借用不可", "prompt_spec": "fix a",
			"target_paths": []string{"a.go"},
		}},
	})
	if !borrow.IsError || !strings.Contains(borrow.Content[0].Text, gateMsg) || f.fc.addNodesCalls.Load() != 0 {
		t.Fatalf("flow-run-2 must not borrow flow-run-1 target a.go: calls=%d res=%+v", f.fc.addNodesCalls.Load(), borrow)
	}

	// Flow 1 retains its own target a.go and succeeds!
	okF1 := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes": []map[string]any{{
			"id": "fix-f1", "kind": "agent", "title": "F1修正", "prompt_spec": "fix a",
			"target_paths": []string{"a.go"},
		}},
	})
	if okF1.IsError || f.fc.addNodesCalls.Load() != 1 {
		t.Fatalf("flow-run-1 bounded follow-up on a.go failed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), okF1)
	}

	// Flow 2 succeeds on its own target b.go!
	okF2 := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-2",
		"nodes": []map[string]any{{
			"id": "fix-f2", "kind": "agent", "title": "F2修正", "prompt_spec": "fix b",
			"target_paths": []string{"b.go"},
		}},
	})
	if okF2.IsError || f.fc.addNodesCalls.Load() != 2 {
		t.Fatalf("flow-run-2 bounded follow-up on b.go failed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), okF2)
	}

	// Explicit run_id on node_action & cancel works even with 2 active flows.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_node_action", map[string]any{
		"run_id": "flow-run-1", "node_id": "impl1", "action": "steer", "text": "go",
	}); res.IsError || f.fc.actionCalls.Load() != 1 {
		t.Fatalf("explicit run_id node_action failed: calls=%d res=%+v", f.fc.actionCalls.Load(), res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_cancel", map[string]any{"run_id": "flow-run-2"}); res.IsError || f.fc.cancelCalls.Load() != 1 {
		t.Fatalf("explicit run_id cancel failed: calls=%d res=%+v", f.fc.cancelCalls.Load(), res)
	}
}
