package mcp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type swarmReviewFixture struct {
	srv   *mcp.Server
	fc    *stubFlowController
	sc    *stubSwarmController
	admin *stubWorkspaceAdminController
	st    *mcp.SessionState
	sid   string
	wt    string
}

func newSwarmReviewFixture(t *testing.T, planRounds, implRounds int, mode string, withAdmin bool) *swarmReviewFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cfgDir := filepath.Join(base, "cfg")
	dataDir := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")
	wt := filepath.Join(base, "wt")
	for _, d := range []string{home, cfgDir, dataDir, runDir, wt} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:   dataDir,
		Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	}, policy.WithConfigDir(cfgDir), policy.WithHomeDir(home))

	fc := &stubFlowController{}
	sc := &stubSwarmController{}
	admin := &stubWorkspaceAdminController{}
	opts := []mcp.Option{
		mcp.WithFlowController(fc),
		mcp.WithSwarmController(sc),
		mcp.WithSwarmReviewPolicyProvider(func(string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: planRounds, ImplRounds: implRounds}
		}),
	}
	if withAdmin {
		opts = append(opts, mcp.WithWorkspaceAdminController(admin))
	}
	srv := mcp.NewServer(nil, nil, broker, opts...)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}
	preset := "orchestrator"
	if withAdmin {
		preset = "standard"
	}
	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: preset},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
	}
	sid := fmt.Sprintf("swarm-review-%d-%d-%s-%v", planRounds, implRounds, mode, withAdmin)
	pid := "proj-review-rounds"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			Mode:             mode,
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     prof,
		TurnSeq:     1,
		Interactive: true,
	}
	if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	return &swarmReviewFixture{srv: srv, fc: fc, sc: sc, admin: admin, st: st, sid: sid, wt: wt}
}

func reviewDigestWithStatus(status string, findings ...map[string]string) json.RawMessage {
	if findings == nil {
		findings = []map[string]string{}
	}
	payload := map[string]any{"consensus_findings": findings}
	if status != "" {
		payload["status"] = status
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return raw
}

func reviewDigest(findings ...map[string]string) json.RawMessage {
	return reviewDigestWithStatus("done", findings...)
}

func actionableFinding(severity string) map[string]string {
	return map[string]string{"severity": severity, "verification_status": "verified"}
}

func cleanReviewDigest() json.RawMessage {
	return reviewDigest()
}

func findingsReviewDigest(n int) json.RawMessage {
	findings := make([]map[string]string, 0, n)
	for i := 0; i < n; i++ {
		findings = append(findings, actionableFinding("p1"))
	}
	return reviewDigest(findings...)
}

func decodeSwarmRunInfo(t *testing.T, res mcp.CallToolResult) mcp.SwarmRunInfo {
	t.Helper()
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("expected swarm run info, got %+v", res)
	}
	var info mcp.SwarmRunInfo
	if err := json.Unmarshal([]byte(res.Content[0].Text), &info); err != nil {
		t.Fatalf("decode swarm run info: %v (text=%q)", err, res.Content[0].Text)
	}
	return info
}

func (f *swarmReviewFixture) startSwarm(t *testing.T, args map[string]any) mcp.CallToolResult {
	t.Helper()
	return callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", args)
}

func (f *swarmReviewFixture) startTerminalSwarm(t *testing.T, runID, kind, preset, status string, digest json.RawMessage) mcp.SwarmRunInfo {
	t.Helper()
	f.sc.startResp = &mcp.SwarmRunInfo{
		ID:      runID,
		Kind:    kind,
		Preset:  preset,
		Status:  status,
		Digest:  digest,
		Members: []mcp.SwarmMemberInfo{},
	}
	args := map[string]any{"goal": "review scope", "wait": false}
	if kind != "" {
		args["kind"] = kind
	}
	if preset != "" {
		args["preset"] = preset
	}
	res := f.startSwarm(t, args)
	if res.IsError {
		t.Fatalf("ace_swarm_start(%s/%s) failed: %+v", kind, preset, res)
	}
	return decodeSwarmRunInfo(t, res)
}

func (f *swarmReviewFixture) waitTerminalSwarm(t *testing.T, runID, kind, preset, status string, digest json.RawMessage) mcp.SwarmRunInfo {
	t.Helper()
	origin := f.sid
	f.sc.waitResp = &mcp.SwarmRunInfo{
		ID:              runID,
		OriginSessionID: &origin,
		Kind:            kind,
		Preset:          preset,
		Status:          status,
		Digest:          digest,
		Members:         []mcp.SwarmMemberInfo{},
	}
	res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": runID, "timeout_sec": 5})
	if res.IsError {
		t.Fatalf("ace_swarm_wait(%s) failed: %+v", runID, res)
	}
	return decodeSwarmRunInfo(t, res)
}

func agentFlowCreate(t *testing.T, f *swarmReviewFixture) mcp.CallToolResult {
	t.Helper()
	return callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "実装フロー",
		"nodes": []map[string]any{{
			"id": "impl", "kind": "agent", "title": "実装", "prompt_spec": "implement the change",
		}},
	})
}

func TestSwarmReviewRoundsPlanPolicy(t *testing.T) {
	t.Run("S1_plan_rounds_zero_skips_gate_blocks_plan_allows_explore", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 0, 2, "act", false)
		// The plan-swarm gate is skipped entirely even without any prior swarm credit.
		if res := agentFlowCreate(t, f); res.IsError {
			t.Fatalf("ace_flow_create with plan_rounds=0 should skip gate: %+v", res)
		}
		if res := f.startSwarm(t, map[string]any{"goal": "plan it", "preset": "plan", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "plan_swarm_review_rounds=0") ||
			!strings.Contains(res.Content[0].Text, "skip plan review") {
			t.Fatalf("plan start with plan_rounds=0 should be refused: %+v", res)
		}
		f.sc.startResp = &mcp.SwarmRunInfo{ID: "swarm-explore-0", Kind: "explore", Preset: "explore", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := f.startSwarm(t, map[string]any{"goal": "explore it", "preset": "explore", "wait": false}); res.IsError {
			t.Fatalf("explore start with plan_rounds=0 must stay allowed: %+v", res)
		}
	})

	t.Run("S1b_explore_swarm_with_plan_rounds_zero_reports_disabled", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 0, 2, "act", false)
		info := f.startTerminalSwarm(t, "explore-disabled-1", "explore", "explore", "done", findingsReviewDigest(2))
		rs := info.ReviewRoundStatus
		if rs == nil {
			t.Fatal("terminal explore swarm missing review_round_status")
		}
		if rs.ConfiguredMaxRounds != 0 || rs.ShouldContinue || rs.StopReason != "disabled" {
			t.Fatalf("explore swarm under plan_rounds=0 must report stop_reason=disabled: %+v", rs)
		}
	})

	t.Run("S1c_empty_digest_object_is_unknown_not_clean", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, 2, "act", false)
		info := f.startTerminalSwarm(t, "plan-empty-digest", "plan", "plan", "done", json.RawMessage(`{}`))
		rs := info.ReviewRoundStatus
		if rs == nil {
			t.Fatal("terminal plan swarm missing review_round_status")
		}
		if rs.ActionableFindings != -1 {
			t.Fatalf("empty {} digest must not be classified as clean 0 findings: %+v", rs)
		}
		if !rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("empty {} digest must stay unknown/continuing: %+v", rs)
		}
	})

	t.Run("S1d_non_done_zero_finding_digest_is_unknown_not_clean", func(t *testing.T) {
		// Every non-"done" digest status with zero findings must stay unknown: it neither
		// clears PlanSwarmClean nor satisfies the plan round gate.
		for _, status := range []string{"partial_done", "failed", "timed_out", "degraded", ""} {
			f := newSwarmReviewFixture(t, 3, 2, "act", false)
			info := f.startTerminalSwarm(t, "plan-nondone-"+status, "plan", "plan", "partial_done",
				reviewDigestWithStatus(status))
			rs := info.ReviewRoundStatus
			if rs == nil {
				t.Fatalf("status=%q: terminal plan swarm missing review_round_status", status)
			}
			if rs.ActionableFindings != -1 {
				t.Fatalf("status=%q zero-finding digest must stay unknown: %+v", status, rs)
			}
			if !rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
				t.Fatalf("status=%q zero-finding digest must keep continuing: %+v", status, rs)
			}
			if res := agentFlowCreate(t, f); !res.IsError {
				t.Fatalf("status=%q zero-finding digest must not unlock the plan gate: %+v", status, res)
			}
			if res := f.startSwarm(t, map[string]any{"goal": "again", "preset": "plan", "wait": false}); res.IsError {
				t.Fatalf("status=%q zero-finding digest must not early-stop further plan rounds: %+v", status, res)
			}
		}
	})

	t.Run("S1e_non_done_digest_with_actionable_findings_stays_known", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, 2, "act", false)
		info := f.startTerminalSwarm(t, "plan-partial-findings", "plan", "plan", "partial_done",
			reviewDigestWithStatus("partial_done", actionableFinding("p1"), actionableFinding("p2")))
		rs := info.ReviewRoundStatus
		if rs == nil || rs.ActionableFindings != 2 || !rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("partial_done digest with 2 actionable findings must be reported: %+v", rs)
		}
	})

	t.Run("S2_plan_rounds_default_one_keeps_existing_gate", func(t *testing.T) {
		srv := mcp.NewServer(nil, nil, policy.NewBroker(&config.DaemonConfig{}), mcp.WithFlowController(&stubFlowController{}), mcp.WithSwarmController(&stubSwarmController{}))
		pid := "proj-default"
		wt := t.TempDir()
		st := &mcp.SessionState{
			Policy:  policy.SessionContext{SessionID: "s2-default", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
			Profile: config.ModelBehaviorProfile{ToolPreset: config.ToolPresetConfig{Preset: "orchestrator"}, EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage}},
			TurnSeq: 1, Interactive: true,
		}
		if err := srv.RegisterSession("s2-default", "tok-s2-default", st); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		res := callMCPToolRPC(t, srv, "s2-default", "ace_flow_create", map[string]any{
			"title": "実装フロー",
			"nodes": []map[string]any{{"id": "impl", "kind": "agent", "title": "実装", "prompt_spec": "implement"}},
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, `ace_swarm_start (preset="plan" or preset="explore")`) {
			t.Fatalf("default plan_rounds=1 must block uncredited launch: %+v", res)
		}
	})

	t.Run("S3_plan_rounds_three_early_stop_and_max_rounds", func(t *testing.T) {
		// Round 1 with zero actionable findings unlocks the gate immediately.
		fClean := newSwarmReviewFixture(t, 3, 2, "act", false)
		info := fClean.startTerminalSwarm(t, "plan-clean-1", "plan", "plan", "done", cleanReviewDigest())
		rs := info.ReviewRoundStatus
		if rs == nil {
			t.Fatal("terminal plan swarm missing review_round_status")
		}
		if rs.Phase != "plan" || rs.ConfiguredMaxRounds != 3 || rs.RoundCompleted != 1 || rs.ActionableFindings != 0 ||
			rs.ShouldContinue || rs.StopReason != "zero_actionable_findings" {
			t.Fatalf("unexpected clean plan status: %+v", rs)
		}
		if res := fClean.startSwarm(t, map[string]any{"goal": "again", "preset": "plan", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "0 actionable findings") ||
			!strings.Contains(res.Content[0].Text, "early stop") {
			t.Fatalf("plan start after clean round must early-stop: %+v", res)
		}
		if res := agentFlowCreate(t, fClean); res.IsError {
			t.Fatalf("clean plan round 1 must unlock ace_flow_create: %+v", res)
		}

		// Findings on rounds 1 and 2 keep the gate blocked; round 3 reaches the max.
		fMax := newSwarmReviewFixture(t, 3, 2, "act", false)
		info1 := fMax.startTerminalSwarm(t, "plan-f1", "plan", "plan", "done", findingsReviewDigest(2))
		if rs := info1.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 1 || rs.ActionableFindings != 2 ||
			!rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("unexpected round1 findings status: %+v", info1.ReviewRoundStatus)
		}
		resGate := agentFlowCreate(t, fMax)
		if !resGate.IsError || !strings.Contains(resGate.Content[0].Text, "1/3") ||
			!strings.Contains(resGate.Content[0].Text, "2 actionable findings") ||
			!strings.Contains(resGate.Content[0].Text, "stops early when 0 actionable findings remain") {
			t.Fatalf("round 1 findings gate denial missing details: %+v", resGate)
		}
		info2 := fMax.startTerminalSwarm(t, "plan-f2", "plan", "plan", "done", findingsReviewDigest(1))
		if rs := info2.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || rs.ActionableFindings != 1 ||
			!rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("unexpected round2 status: %+v", info2.ReviewRoundStatus)
		}
		if res := agentFlowCreate(t, fMax); !res.IsError || !strings.Contains(res.Content[0].Text, "2/3") {
			t.Fatalf("round 2 findings must still block gate: %+v", res)
		}
		info3 := fMax.startTerminalSwarm(t, "plan-f3", "plan", "plan", "done", findingsReviewDigest(1))
		if rs := info3.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 3 || rs.ConfiguredMaxRounds != 3 ||
			rs.ShouldContinue || rs.StopReason != "max_rounds" {
			t.Fatalf("unexpected round3 max status: %+v", info3.ReviewRoundStatus)
		}
		if res := fMax.startSwarm(t, map[string]any{"goal": "again", "preset": "plan", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "3/3") || !strings.Contains(res.Content[0].Text, "maximum") {
			t.Fatalf("plan start at max rounds must be refused: %+v", res)
		}
		if res := agentFlowCreate(t, fMax); res.IsError {
			t.Fatalf("configured max rounds must unlock gate: %+v", res)
		}

		// Round 2 clean also unlocks immediately.
		fMid := newSwarmReviewFixture(t, 3, 2, "act", false)
		fMid.startTerminalSwarm(t, "plan-mid-1", "explore", "explore", "done", findingsReviewDigest(1))
		if res := agentFlowCreate(t, fMid); !res.IsError {
			t.Fatalf("explore findings round 1 must block gate: %+v", res)
		}
		midInfo := fMid.startTerminalSwarm(t, "plan-mid-2", "plan", "plan", "done", reviewDigest(
			map[string]string{"severity": "info", "verification_status": "verified"},
			map[string]string{"severity": "p1", "verification_status": "refuted"},
		))
		if rs := midInfo.ReviewRoundStatus; rs == nil || rs.ActionableFindings != 0 || rs.StopReason != "zero_actionable_findings" {
			t.Fatalf("info/refuted-only digest must be clean: %+v", midInfo.ReviewRoundStatus)
		}
		if res := agentFlowCreate(t, fMid); res.IsError {
			t.Fatalf("clean round 2 must unlock gate: %+v", res)
		}

		// ace_swarm_wait promotions count and attach review_round_status too.
		fWait := newSwarmReviewFixture(t, 3, 2, "act", false)
		fWait.sc.startResp = &mcp.SwarmRunInfo{ID: "plan-wait-1", Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}
		if res := fWait.startSwarm(t, map[string]any{"goal": "wait plan", "preset": "plan", "wait": false}); res.IsError {
			t.Fatalf("running plan start failed: %+v", res)
		}
		waitInfo := fWait.waitTerminalSwarm(t, "plan-wait-1", "plan", "plan", "done", findingsReviewDigest(1))
		if rs := waitInfo.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 1 || rs.ActionableFindings != 1 ||
			!rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("wait promotion missing round status: %+v", waitInfo.ReviewRoundStatus)
		}
		// Replaying the same burned run id must not increment rounds again.
		replay := fWait.waitTerminalSwarm(t, "plan-wait-1", "plan", "plan", "done", findingsReviewDigest(1))
		if replay.ReviewRoundStatus != nil {
			t.Fatalf("burned run replay must not emit round status: %+v", replay.ReviewRoundStatus)
		}
	})

	t.Run("S4_plan_rounds_unlimited_blocks_until_zero_findings", func(t *testing.T) {
		f := newSwarmReviewFixture(t, config.SwarmReviewRoundsUnlimited, 2, "act", false)
		info1 := f.startTerminalSwarm(t, "plan-unl-1", "plan", "plan", "done", findingsReviewDigest(2))
		if rs := info1.ReviewRoundStatus; rs == nil || rs.ConfiguredMaxRounds != -1 || rs.RoundCompleted != 1 ||
			rs.ActionableFindings != 2 || !rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
			t.Fatalf("unexpected unlimited round1 status: %+v", info1.ReviewRoundStatus)
		}
		resGate := agentFlowCreate(t, f)
		if !resGate.IsError || !strings.Contains(resGate.Content[0].Text, "unlimited") ||
			!strings.Contains(resGate.Content[0].Text, "0 actionable findings") {
			t.Fatalf("unlimited findings round must block gate: %+v", resGate)
		}
		info2 := f.startTerminalSwarm(t, "plan-unl-2", "plan", "plan", "done", cleanReviewDigest())
		if rs := info2.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || rs.StopReason != "zero_actionable_findings" || rs.ShouldContinue {
			t.Fatalf("unexpected unlimited clean status: %+v", info2.ReviewRoundStatus)
		}
		if res := f.startSwarm(t, map[string]any{"goal": "third", "preset": "plan", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "early stop") {
			t.Fatalf("unlimited clean must early-stop further rounds: %+v", res)
		}
		if res := agentFlowCreate(t, f); res.IsError {
			t.Fatalf("unlimited clean round must unlock gate immediately: %+v", res)
		}
	})

	t.Run("S5_ask_plan_to_act_carry_preserves_clean_and_rounds", func(t *testing.T) {
		// Findings round survives the ask_plan->act crossing.
		f := newSwarmReviewFixture(t, 3, 2, "ask_plan", false)
		f.startTerminalSwarm(t, "plan-ask-1", "plan", "plan", "done", findingsReviewDigest(1))
		f.srv.UpdateSessionPolicy(f.sid, func(p *policy.SessionContext) { p.Mode = "act" })
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2, act) failed")
		}
		resGate := agentFlowCreate(t, f)
		if !resGate.IsError || !strings.Contains(resGate.Content[0].Text, "1/3") {
			t.Fatalf("carried plan rounds state lost across ask_plan->act: %+v", resGate)
		}
		info2 := f.startTerminalSwarm(t, "plan-ask-2", "plan", "plan", "done", cleanReviewDigest())
		if rs := info2.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || rs.StopReason != "zero_actionable_findings" {
			t.Fatalf("round2 after carry should be clean round 2: %+v", info2.ReviewRoundStatus)
		}
		if res := agentFlowCreate(t, f); res.IsError {
			t.Fatalf("clean round after carry must unlock gate: %+v", res)
		}

		// Clean state also survives the crossing and unlocks immediately.
		fClean := newSwarmReviewFixture(t, 3, 2, "ask_plan", false)
		fClean.startTerminalSwarm(t, "plan-ask-clean-1", "plan", "plan", "done", cleanReviewDigest())
		fClean.srv.UpdateSessionPolicy(fClean.sid, func(p *policy.SessionContext) { p.Mode = "act" })
		fClean.srv.AdvanceTurnWithMode(fClean.sid, 2, "act")
		if res := agentFlowCreate(t, fClean); res.IsError {
			t.Fatalf("carried clean plan state must unlock gate: %+v", res)
		}
	})
}

func TestSwarmReviewRoundsImplPolicy(t *testing.T) {
	t.Run("S6_impl_rounds_zero_blocks_review_swarms", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 0, 0, "act", false)
		for _, args := range []map[string]any{
			{"goal": "review", "preset": "review", "wait": false},
			{"goal": "final", "preset": "final_review", "wait": false},
			{"goal": "kind review", "kind": "review", "wait": false},
			{"goal": "diff review", "kind": "custom", "diff_ref": "HEAD~1..HEAD", "wait": false},
		} {
			res := f.startSwarm(t, args)
			if !res.IsError || !strings.Contains(res.Content[0].Text, "impl_swarm_review_rounds=0") {
				t.Fatalf("impl_rounds=0 must block review swarm %v: %+v", args, res)
			}
		}
	})

	t.Run("S7_impl_rounds_two_cap_early_stop_and_clean_reset", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, 2, "act", false)
		info1 := f.startTerminalSwarm(t, "rev-1", "review", "review", "done", findingsReviewDigest(2))
		if rs := info1.ReviewRoundStatus; rs == nil || rs.Phase != "impl" || rs.ConfiguredMaxRounds != 2 ||
			rs.RoundCompleted != 1 || rs.ActionableFindings != 2 || !rs.ShouldContinue ||
			rs.StopReason != "continue_findings_remain" {
			t.Fatalf("unexpected review round1 status: %+v", info1.ReviewRoundStatus)
		}
		info2 := f.startTerminalSwarm(t, "rev-2", "review", "review", "done", findingsReviewDigest(1))
		if rs := info2.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || rs.ShouldContinue ||
			rs.StopReason != "max_rounds" {
			t.Fatalf("unexpected review round2 status: %+v", info2.ReviewRoundStatus)
		}
		if res := f.startSwarm(t, map[string]any{"goal": "review again", "preset": "review", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "2/2") || !strings.Contains(res.Content[0].Text, "maximum") {
			t.Fatalf("review start at max rounds must be refused: %+v", res)
		}

		// Early stop on clean review, then a successful edit clears ReviewSwarmClean while
		// keeping ReviewSwarmRoundsCompleted, allowing a post-edit review round.
		fEdit := newSwarmReviewFixture(t, 3, 2, "act", false)
		cleanInfo := fEdit.startTerminalSwarm(t, "rev-clean-1", "review", "review", "done", cleanReviewDigest())
		if rs := cleanInfo.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 1 || rs.StopReason != "zero_actionable_findings" || rs.ShouldContinue {
			t.Fatalf("unexpected clean review status: %+v", cleanInfo.ReviewRoundStatus)
		}
		if res := fEdit.startSwarm(t, map[string]any{"goal": "re-review", "preset": "review", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "early stop") {
			t.Fatalf("clean review must early-stop next review: %+v", res)
		}
		if res := callMCPToolRPC(t, fEdit.srv, fEdit.sid, "ace_edit", map[string]any{
			"path": "post_review.txt", "action": "create", "content": "fixed\n",
		}); res.IsError {
			t.Fatalf("post-review ace_edit failed: %+v", res)
		}
		round2 := fEdit.startTerminalSwarm(t, "rev-clean-2", "review", "review", "done", findingsReviewDigest(1))
		if rs := round2.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || rs.StopReason != "max_rounds" {
			t.Fatalf("post-edit review round should be round 2/2: %+v", round2.ReviewRoundStatus)
		}

		// A successful kind="agent" flow launch also clears ReviewSwarmClean while keeping
		// ReviewSwarmRoundsCompleted.
		fFlow := newSwarmReviewFixture(t, 0, 3, "act", false)
		fFlow.startTerminalSwarm(t, "flow-clean-1", "review", "review", "done", cleanReviewDigest())
		if res := agentFlowCreate(t, fFlow); res.IsError {
			t.Fatalf("agent flow after review failed: %+v", res)
		}
		round2Flow := fFlow.startTerminalSwarm(t, "flow-clean-2", "review", "review", "done", findingsReviewDigest(1))
		if rs := round2Flow.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 2 || !rs.ShouldContinue ||
			rs.StopReason != "continue_findings_remain" {
			t.Fatalf("post-flow review round should be round 2/3 continuing: %+v", round2Flow.ReviewRoundStatus)
		}
	})

	t.Run("S8b_impl_unlimited_non_done_zero_findings_never_early_stops", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, config.SwarmReviewRoundsUnlimited, "act", false)
		for i, status := range []string{"partial_done", "timed_out", "degraded", ""} {
			info := f.startTerminalSwarm(t, fmt.Sprintf("rev-partial-%d", i), "review", "review", "partial_done",
				reviewDigestWithStatus(status))
			rs := info.ReviewRoundStatus
			if rs == nil || rs.ActionableFindings != -1 || !rs.ShouldContinue || rs.StopReason != "continue_findings_remain" {
				t.Fatalf("status=%q zero-finding digest must not stop unlimited rounds: %+v", status, rs)
			}
			f.sc.startResp = &mcp.SwarmRunInfo{
				ID: fmt.Sprintf("rev-partial-next-%d", i), Kind: "review", Preset: "review", Status: "running",
				Members: []mcp.SwarmMemberInfo{},
			}
			if res := f.startSwarm(t, map[string]any{"goal": "more", "preset": "review", "wait": false}); res.IsError {
				t.Fatalf("status=%q zero-finding digest must not early-stop further review rounds: %+v", status, res)
			}
		}
	})

	t.Run("S8_impl_rounds_unlimited_continues_until_clean", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, config.SwarmReviewRoundsUnlimited, "act", false)
		for i := 1; i <= 3; i++ {
			info := f.startTerminalSwarm(t, fmt.Sprintf("rev-unl-%d", i), "review", "review", "done", findingsReviewDigest(1))
			rs := info.ReviewRoundStatus
			if rs == nil || rs.ConfiguredMaxRounds != -1 || rs.RoundCompleted != i || !rs.ShouldContinue ||
				rs.StopReason != "continue_findings_remain" {
				t.Fatalf("unexpected unlimited round %d status: %+v", i, rs)
			}
		}
		cleanInfo := f.startTerminalSwarm(t, "rev-unl-4", "review", "review", "done", cleanReviewDigest())
		if rs := cleanInfo.ReviewRoundStatus; rs == nil || rs.RoundCompleted != 4 || rs.ShouldContinue ||
			rs.StopReason != "zero_actionable_findings" {
			t.Fatalf("unexpected unlimited clean status: %+v", cleanInfo.ReviewRoundStatus)
		}
		if res := f.startSwarm(t, map[string]any{"goal": "more", "preset": "review", "wait": false}); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "early stop") {
			t.Fatalf("unlimited clean review must early-stop: %+v", res)
		}
	})

	t.Run("S9_settings_update_validation_and_schema", func(t *testing.T) {
		f := newSwarmReviewFixture(t, 3, 2, "act", true)
		for _, bad := range []int{-2, 51} {
			res := callMCPToolRPC(t, f.srv, f.sid, "ace_settings_update", map[string]any{"plan_swarm_review_rounds": bad})
			if !res.IsError || !strings.Contains(res.Content[0].Text, "invalid plan_swarm_review_rounds") {
				t.Fatalf("plan_swarm_review_rounds=%d should fail validation: %+v", bad, res)
			}
			res = callMCPToolRPC(t, f.srv, f.sid, "ace_settings_update", map[string]any{"impl_swarm_review_rounds": bad})
			if !res.IsError || !strings.Contains(res.Content[0].Text, "invalid impl_swarm_review_rounds") {
				t.Fatalf("impl_swarm_review_rounds=%d should fail validation: %+v", bad, res)
			}
		}
		if f.admin.updateSettingsCalls.Load() != 0 {
			t.Fatalf("invalid settings update reached admin: %d", f.admin.updateSettingsCalls.Load())
		}
		for _, good := range []int{-1, 0, 50} {
			res := callMCPToolRPC(t, f.srv, f.sid, "ace_settings_update", map[string]any{
				"plan_swarm_review_rounds": good,
				"impl_swarm_review_rounds": good,
			})
			if res.IsError {
				t.Fatalf("settings update %d failed: %+v", good, res)
			}
			if f.admin.lastSettingsPatch.PlanSwarmReviewRounds == nil || *f.admin.lastSettingsPatch.PlanSwarmReviewRounds != good ||
				f.admin.lastSettingsPatch.ImplSwarmReviewRounds == nil || *f.admin.lastSettingsPatch.ImplSwarmReviewRounds != good {
				t.Fatalf("settings patch lost review round values for %d: %+v", good, f.admin.lastSettingsPatch)
			}
		}
		def, ok := findToolByName(f.srv.ListTools(f.st.Profile), "ace_settings_update")
		if !ok {
			t.Fatal("ace_settings_update tool missing from standard profile")
		}
		props, _ := def.InputSchema["properties"].(map[string]any)
		for _, field := range []string{"plan_swarm_review_rounds", "impl_swarm_review_rounds"} {
			schema, _ := props[field].(map[string]any)
			if schema == nil || schema["type"] != "integer" || fmt.Sprint(schema["minimum"]) != "-1" || fmt.Sprint(schema["maximum"]) != "50" {
				t.Fatalf("%s schema = %+v, want integer -1..50", field, schema)
			}
		}
	})
}

func findToolByName(defs []mcp.ToolDefinition, name string) (mcp.ToolDefinition, bool) {
	for _, def := range defs {
		if def.Name == name {
			return def, true
		}
	}
	return mcp.ToolDefinition{}, false
}
