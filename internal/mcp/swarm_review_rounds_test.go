package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		mcp.WithSwarmReviewPolicyProvider(func(string, string) config.SwarmReviewPolicy {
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

// multiFlowStubController models multiple independent Flow runs per session for scoped
// review, multi-active-flow fail-closed guards, and FlowScopes isolation tests.
type multiFlowStubController struct {
	mu            sync.Mutex
	createCalls   atomic.Int64
	addNodesCalls atomic.Int64
	actionCalls   atomic.Int64
	cancelCalls   atomic.Int64
	nextID        int
	activeRun     string
	runs          map[string]mcp.FlowRunInfo
	summaries     map[string]mcp.FlowRunSummary
	runOrder      []string
	listRunsErr   error
	getRunErr     error
	getRunErrID   string
	onCreate      func(req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error)
}

func newMultiFlowStubController() *multiFlowStubController {
	return &multiFlowStubController{
		runs:      make(map[string]mcp.FlowRunInfo),
		summaries: make(map[string]mcp.FlowRunSummary),
	}
}

func (f *multiFlowStubController) putRun(info mcp.FlowRunInfo, primaryProjID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.runs[info.ID]; !exists {
		f.runOrder = append(f.runOrder, info.ID)
	}
	f.runs[info.ID] = info
	var pidPtr *string
	if primaryProjID != "" {
		pid := primaryProjID
		pidPtr = &pid
	}
	f.summaries[info.ID] = mcp.FlowRunSummary{
		ID:               info.ID,
		PrimaryProjectID: pidPtr,
		OriginSessionID:  info.OriginSessionID,
		Title:            info.Title,
		CurrentWave:      info.CurrentWave,
		TotalWaves:       info.TotalWaves,
		Status:           info.Status,
	}
	if info.Status == "running" || info.Status == "queued" {
		f.activeRun = info.ID
	}
}

func (f *multiFlowStubController) CreateAndStart(_ context.Context, req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	f.createCalls.Add(1)
	f.mu.Lock()
	hook := f.onCreate
	f.mu.Unlock()
	if hook != nil {
		return hook(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := fmt.Sprintf("flow-run-%d", f.nextID)
	orig := req.OriginSessionID
	nodes := make([]mcp.FlowNodeInfo, len(req.Nodes))
	for i, n := range req.Nodes {
		var npid *string
		if n.ProjectID != "" {
			p := n.ProjectID
			npid = &p
		}
		nodes[i] = mcp.FlowNodeInfo{
			ID:        n.ID,
			WaveIndex: 1,
			Kind:      n.Kind,
			ProjectID: npid,
			RepoPath:  n.RepoPath,
			Title:     n.Title,
			Status:    "running",
		}
	}
	info := mcp.FlowRunInfo{
		ID:              id,
		OriginSessionID: &orig,
		Title:           req.Title,
		CurrentWave:     1,
		TotalWaves:      1,
		Status:          "running",
		Nodes:           nodes,
		Edges:           req.Edges,
	}
	f.runOrder = append(f.runOrder, id)
	f.runs[id] = info
	f.summaries[id] = mcp.FlowRunSummary{
		ID:               id,
		PrimaryProjectID: req.PrimaryProjectID,
		OriginSessionID:  &orig,
		Title:            req.Title,
		CurrentWave:      1,
		TotalWaves:       1,
		Status:           "running",
	}
	f.activeRun = id
	return info, nil
}

func (f *multiFlowStubController) AddNodes(_ context.Context, req mcp.FlowAddNodesRequest) (mcp.FlowRunInfo, error) {
	f.addNodesCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.runs[req.RunID]
	if !ok {
		return mcp.FlowRunInfo{}, fmt.Errorf("unknown flow run %q", req.RunID)
	}
	for _, n := range req.Nodes {
		var npid *string
		if n.ProjectID != "" {
			p := n.ProjectID
			npid = &p
		}
		info.Nodes = append(info.Nodes, mcp.FlowNodeInfo{
			ID:        n.ID,
			WaveIndex: info.TotalWaves + 1,
			Kind:      n.Kind,
			ProjectID: npid,
			RepoPath:  n.RepoPath,
			Title:     n.Title,
			Status:    "queued",
		})
	}
	info.TotalWaves++
	f.runs[req.RunID] = info
	return info, nil
}

func (f *multiFlowStubController) ListRuns(_ context.Context, activeOnly bool, originSessionID string) ([]mcp.FlowRunSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	var out []mcp.FlowRunSummary
	for _, id := range f.runOrder {
		s := f.summaries[id]
		if originSessionID != "" && (s.OriginSessionID == nil || *s.OriginSessionID != originSessionID) {
			continue
		}
		if activeOnly && s.Status != "running" && s.Status != "queued" {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (f *multiFlowStubController) GetRun(_ context.Context, runID string) (mcp.FlowRunInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getRunErr != nil && (f.getRunErrID == "" || f.getRunErrID == runID) {
		return mcp.FlowRunInfo{}, f.getRunErr
	}
	info, ok := f.runs[runID]
	if !ok {
		return mcp.FlowRunInfo{}, fmt.Errorf("unknown flow run %q", runID)
	}
	return info, nil
}

func (f *multiFlowStubController) WaitRun(_ context.Context, runID string, _ time.Duration, _ bool) (mcp.FlowRunInfo, error) {
	return f.GetRun(context.Background(), runID)
}

func (f *multiFlowStubController) NodeAction(_ context.Context, req mcp.FlowNodeActionRequest) (mcp.FlowNodeActionResult, error) {
	f.actionCalls.Add(1)
	return mcp.FlowNodeActionResult{RunID: req.RunID, NodeID: req.NodeID, Action: req.Action, Status: "ok"}, nil
}

func (f *multiFlowStubController) CancelRun(_ context.Context, runID string) error {
	f.cancelCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if info, ok := f.runs[runID]; ok {
		info.Status = "cancelled"
		f.runs[runID] = info
	}
	if s, ok := f.summaries[runID]; ok {
		s.Status = "cancelled"
		f.summaries[runID] = s
	}
	return nil
}

func (f *multiFlowStubController) ActiveRunForSession(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeRun, nil
}

type blockingSwarmController struct {
	stubSwarmController
	onStart func(req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error)
}

func (b *blockingSwarmController) StartRun(ctx context.Context, req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	if b.onStart != nil {
		b.startCalls.Add(1)
		return b.onStart(req)
	}
	return b.stubSwarmController.StartRun(ctx, req)
}

type scopedSwarmFixture struct {
	t       *testing.T
	srv     *mcp.Server
	store   *db.Store
	fc      *multiFlowStubController
	sc      *blockingSwarmController
	st      *mcp.SessionState
	sid     string
	dataDir string
	repoA   string
	repoB   string
}

func newScopedSwarmFixture(t *testing.T, mode string, exemptMax int, polFn mcp.SwarmReviewPolicyProvider) *scopedSwarmFixture {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cfgDir := filepath.Join(base, "cfg")
	dataDir := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")
	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	for _, d := range []string{home, cfgDir, dataDir, runDir, repoA, repoB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	now := time.Now().Unix()
	for _, p := range []struct{ id, mono, root string }{
		{"proj-a", "PA", repoA},
		{"proj-b", "PB", repoB},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
			VALUES (?, ?, 'app', ?, ?, 'aqua', ?);`, p.id, p.mono, p.id, p.root, now); err != nil {
			t.Fatalf("insert project %s: %v", p.id, err)
		}
	}
	sid := "01JSCOPEDTESTSESSION000001"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, linked_project_ids, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, 'proj-a', '["proj-b"]', 'Scoped Test', 'interactive', ?, 'eng', 'mdl', 'prof', ?);`,
		sid, repoA, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:   dataDir,
		Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	}, policy.WithConfigDir(cfgDir), policy.WithHomeDir(home))

	fc := newMultiFlowStubController()
	sc := &blockingSwarmController{}
	opts := []mcp.Option{
		mcp.WithFlowController(fc),
		mcp.WithSwarmController(sc),
	}
	if polFn != nil {
		opts = append(opts, mcp.WithSwarmReviewPolicyProvider(polFn))
	}
	srv := mcp.NewServer(store, blobStore, broker, opts...)
	if errs := srv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("unexpected ExtraToolErrors: %v", errs)
	}

	primaryPID := "proj-a"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:          sid,
			PrimaryProjectID:   &primaryPID,
			WorktreePath:       repoA,
			LinkedProjectPaths: []string{repoB},
			Mode:               mode,
			EditStrategyMode:   edit.ModeFuzzy4Stage,
		},
		LinkedProjectIDs: []string{"proj-b"},
		Profile: config.ModelBehaviorProfile{
			ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
			EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
			WorkflowPolicy: config.WorkflowPolicyConfig{
				PlanSwarmExemptMaxFiles: exemptMax,
			},
		},
		TurnSeq:     1,
		Interactive: true,
	}
	if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	canonA, err := broker.ResolveCanonicalPath("", repoA)
	if err != nil {
		t.Fatalf("ResolveCanonicalPath repoA: %v", err)
	}
	canonB, err := broker.ResolveCanonicalPath("", repoB)
	if err != nil {
		t.Fatalf("ResolveCanonicalPath repoB: %v", err)
	}
	return &scopedSwarmFixture{
		t: t, srv: srv, store: store, fc: fc, sc: sc, st: st,
		sid: sid, dataDir: dataDir, repoA: canonA, repoB: canonB,
	}
}

func (f *scopedSwarmFixture) mkManagedWT(projID, name string) string {
	f.t.Helper()
	dir := filepath.Join(f.dataDir, "worktrees", projID, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatalf("mkdir worktree %s: %v", dir, err)
	}
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		f.t.Fatalf("EvalSymlinks %s: %v", dir, err)
	}
	return canon
}

func (f *scopedSwarmFixture) startSwarm(runID, kind, preset, status string, digest json.RawMessage, extra map[string]any) mcp.CallToolResult {
	f.t.Helper()
	orig := f.sid
	f.sc.startResp = &mcp.SwarmRunInfo{
		ID:              runID,
		OriginSessionID: &orig,
		Kind:            kind,
		Preset:          preset,
		Status:          status,
		Digest:          digest,
		Members:         []mcp.SwarmMemberInfo{},
	}
	args := map[string]any{"goal": "scoped swarm", "wait": false}
	if kind != "" {
		args["kind"] = kind
	}
	if preset != "" {
		args["preset"] = preset
	}
	for k, v := range extra {
		args[k] = v
	}
	return callMCPToolRPC(f.t, f.srv, f.sid, "ace_swarm_start", args)
}

// (a) Single turn with 2 projects (proj-a + proj-b): proj-a review R1/R2 or clean early-stop
// NEVER blocks proj-b review R1/R2; proj-a plan NEVER unlocks proj-b flow and NEVER blocks proj-b plan.
func TestSwarmReviewRoundsMultiProjectIsolation(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 2}
	})

	// Review max-rounds on proj-a must not block proj-b.
	rA1 := decodeSwarmRunInfo(t, f.startSwarm("rev-a-1", "review", "review", "done", findingsReviewDigest(2), map[string]any{"primary_project_id": "proj-a"}))
	if rA1.ReviewRoundStatus == nil || rA1.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+f.repoA || rA1.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("proj-a R1 status = %+v", rA1.ReviewRoundStatus)
	}
	rA2 := decodeSwarmRunInfo(t, f.startSwarm("rev-a-2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"primary_project_id": "proj-a"}))
	if rA2.ReviewRoundStatus == nil || rA2.ReviewRoundStatus.RoundCompleted != 2 || rA2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("proj-a R2 status = %+v", rA2.ReviewRoundStatus)
	}
	if res := f.startSwarm("rev-a-3", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "2/2") {
		t.Fatalf("proj-a R3 must be blocked at max rounds: %+v", res)
	}

	// Same turn: proj-b starts R1 and R2 independently, and clean early-stop on proj-b does not leak.
	rB1 := decodeSwarmRunInfo(t, f.startSwarm("rev-b-1", "review", "review", "done", findingsReviewDigest(1), map[string]any{"primary_project_id": "proj-b"}))
	if rB1.ReviewRoundStatus == nil || rB1.ReviewRoundStatus.ScopeKey != "wt:proj-b:"+f.repoB || rB1.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("proj-b R1 status = %+v", rB1.ReviewRoundStatus)
	}
	rB2 := decodeSwarmRunInfo(t, f.startSwarm("rev-b-2", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}))
	if rB2.ReviewRoundStatus == nil || rB2.ReviewRoundStatus.RoundCompleted != 2 || rB2.ReviewRoundStatus.StopReason != "zero_actionable_findings" {
		t.Fatalf("proj-b R2 status = %+v", rB2.ReviewRoundStatus)
	}

	// Clean early-stop on proj-a plan never blocks proj-b plan and never unlocks proj-b flow.
	pA1 := decodeSwarmRunInfo(t, f.startSwarm("plan-a-1", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}))
	if pA1.ReviewRoundStatus == nil || pA1.ReviewRoundStatus.ScopeKey != "plan:proj-a" || pA1.ReviewRoundStatus.StopReason != "zero_actionable_findings" {
		t.Fatalf("proj-a plan status = %+v", pA1.ReviewRoundStatus)
	}
	if res := f.startSwarm("plan-a-2", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "early stop") {
		t.Fatalf("proj-a plan R2 must early-stop: %+v", res)
	}
	// proj-b flow denied with 0 creates even though proj-a has a clean plan.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title":              "B実装",
		"primary_project_id": "proj-b",
		"nodes":              []map[string]any{{"id": "impl-b", "kind": "agent", "title": "B", "prompt_spec": "implement b"}},
	}); !res.IsError || f.fc.createCalls.Load() != 0 {
		t.Fatalf("proj-a plan must never unlock proj-b flow: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
	// Multi-project flow referencing both proj-a and proj-b must fail without consuming proj-a plan.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "A+B実装",
		"nodes": []map[string]any{
			{"id": "impl-a", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "implement a"},
			{"id": "impl-b", "kind": "agent", "project_id": "proj-b", "title": "B", "prompt_spec": "implement b"},
		},
	}); !res.IsError || f.fc.createCalls.Load() != 0 {
		t.Fatalf("multi-project flow without proj-b plan must fail with 0 creates: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
	// proj-b plan is NOT blocked by proj-a clean early-stop.
	pB1 := decodeSwarmRunInfo(t, f.startSwarm("plan-b-1", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}))
	if pB1.ReviewRoundStatus == nil || pB1.ReviewRoundStatus.ScopeKey != "plan:proj-b" {
		t.Fatalf("proj-b plan status = %+v", pB1.ReviewRoundStatus)
	}
	// Now multi-project flow succeeds because both proj-a and proj-b have unconsumed clean plans!
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "A+B実装",
		"nodes": []map[string]any{
			{"id": "impl-a", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "implement a"},
			{"id": "impl-b", "kind": "agent", "project_id": "proj-b", "title": "B", "prompt_spec": "implement b"},
		},
	}); res.IsError || f.fc.createCalls.Load() != 1 {
		t.Fatalf("multi-project flow with both plans should succeed: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
}

// (b) Single turn with 2 distinct Flows or 2 manual worktrees in the SAME project:
// completely isolated review rounds & clean flags.
func TestSwarmReviewRoundsSameProjectFlowAndWorktreeIsolation(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	orig := f.sid
	pid := "proj-a"
	wtF1 := f.mkManagedWT("proj-a", "flow-alpha-impl")
	wtF2 := f.mkManagedWT("proj-a", "flow-beta-impl")
	wtM1 := f.mkManagedWT("proj-a", "manual-wt-1")
	wtM2 := f.mkManagedWT("proj-a", "manual-wt-2")

	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-alpha", OriginSessionID: &orig, Title: "Alpha", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &pid, WorktreePath: wtF1, Status: "done"}},
	}, "proj-a")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-beta", OriginSessionID: &orig, Title: "Beta", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &pid, WorktreePath: wtF2, Status: "done"}},
	}, "proj-a")

	// Flow alpha clean early-stop must NOT affect flow beta.
	a1 := decodeSwarmRunInfo(t, f.startSwarm("rev-alpha-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtF1}))
	if a1.ReviewRoundStatus == nil || a1.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-alpha" {
		t.Fatalf("flow-alpha scope key = %+v", a1.ReviewRoundStatus)
	}
	if res := f.startSwarm("rev-alpha-2", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtF1}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "early stop") {
		t.Fatalf("flow-alpha R2 must early-stop: %+v", res)
	}
	b1 := decodeSwarmRunInfo(t, f.startSwarm("rev-beta-1", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wtF2}))
	if b1.ReviewRoundStatus == nil || b1.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-beta" || b1.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("flow-beta R1 status = %+v", b1.ReviewRoundStatus)
	}
	b2 := decodeSwarmRunInfo(t, f.startSwarm("rev-beta-2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wtF2}))
	if b2.ReviewRoundStatus == nil || b2.ReviewRoundStatus.RoundCompleted != 2 || b2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("flow-beta R2 status = %+v", b2.ReviewRoundStatus)
	}

	// Manual worktrees wtM1 and wtM2 in the SAME project stay isolated too.
	m1r1 := decodeSwarmRunInfo(t, f.startSwarm("rev-m1-1", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wtM1}))
	if m1r1.ReviewRoundStatus == nil || m1r1.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+wtM1 {
		t.Fatalf("wtM1 R1 status = %+v", m1r1.ReviewRoundStatus)
	}
	decodeSwarmRunInfo(t, f.startSwarm("rev-m1-2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wtM1}))
	if res := f.startSwarm("rev-m1-3", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtM1}); !res.IsError {
		t.Fatalf("wtM1 R3 must be blocked at max rounds: %+v", res)
	}
	m2r1 := decodeSwarmRunInfo(t, f.startSwarm("rev-m2-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtM2}))
	if m2r1.ReviewRoundStatus == nil || m2r1.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+wtM2 || m2r1.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("wtM2 R1 must be completely isolated from wtM1: %+v", m2r1.ReviewRoundStatus)
	}
}

// (c) Anti-bypass: Flow fix-wave worktree churn (.../<flowID>-impl -> .../<flowID>-fix_r1)
// AND unique integration repo_path unify into the SAME review scope so impl_rounds=2 blocks R3.
func TestSwarmReviewRoundsFlowWorktreeChurnAntiBypass(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	orig := f.sid
	pid := "proj-a"
	wtInteg := f.mkManagedWT("proj-a", "integ-shared")
	wtImpl := f.mkManagedWT("proj-a", "flow-churn1-impl")
	wtFixR1 := f.mkManagedWT("proj-a", "flow-churn1-fix_r1")
	wtFixR2 := f.mkManagedWT("proj-a", "flow-churn1-fix_r2")

	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-churn1", OriginSessionID: &orig, Title: "Churn Flow", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{
			ID: "impl", Kind: "agent", ProjectID: &pid, RepoPath: wtInteg, WorktreePath: wtImpl, Status: "done",
		}},
	}, "proj-a")

	r1 := decodeSwarmRunInfo(t, f.startSwarm("churn-r1", "review", "review", "done", findingsReviewDigest(2), map[string]any{"worktree_path": wtImpl}))
	if r1.ReviewRoundStatus == nil || r1.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-churn1" || r1.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("R1 status = %+v", r1.ReviewRoundStatus)
	}
	// Fix-wave worktree (not even registered in GetRun yet) matches by "<flowRunID>-" basename prefix!
	r2 := decodeSwarmRunInfo(t, f.startSwarm("churn-r2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wtFixR1}))
	if r2.ReviewRoundStatus == nil || r2.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-churn1" || r2.ReviewRoundStatus.RoundCompleted != 2 || r2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("R2 fix-wave worktree must unify to same scope: %+v", r2.ReviewRoundStatus)
	}
	beforeCalls := f.sc.startCalls.Load()
	// R3 on another fix-wave worktree is blocked.
	if res := f.startSwarm("churn-r3a", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtFixR2}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "2/2") {
		t.Fatalf("R3 on fix_r2 worktree must be blocked: %+v", res)
	}
	// R3 on the integration worktree uniquely referenced as RepoPath is ALSO unified and blocked!
	if res := f.startSwarm("churn-r3b", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtInteg}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "2/2") {
		t.Fatalf("R3 on unique integration repo_path must be blocked: %+v", res)
	}
	if f.sc.startCalls.Load() != beforeCalls {
		t.Fatalf("blocked R3 attempts leaked StartRun calls: %d -> %d", beforeCalls, f.sc.startCalls.Load())
	}

	// Skipping cancelled runs: cancelling flow-churn1 and adding active flow-churn2 on wtInteg
	// binds wtInteg cleanly to flow-churn2.
	if err := f.fc.CancelRun(context.Background(), "flow-churn1"); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-churn2", OriginSessionID: &orig, Title: "Replacement Flow", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{
			ID: "impl", Kind: "agent", ProjectID: &pid, RepoPath: wtInteg, Status: "running",
		}},
	}, "proj-a")
	rNew := decodeSwarmRunInfo(t, f.startSwarm("churn-new-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtInteg}))
	if rNew.ReviewRoundStatus == nil || rNew.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-churn2" || rNew.ReviewRoundStatus.RoundCompleted != 1 {
		t.Fatalf("wtInteg after cancelling flow-churn1 should map to flow-churn2: %+v", rNew.ReviewRoundStatus)
	}
}

// (d) Anti-bypass: wait=false concurrent/repeated ace_swarm_start on the same scope is capped
// by in-flight reservations; StartRun error and cancel/fail revoke release reservation cleanly.
func TestSwarmReviewRoundsAtomicInFlightReservation(t *testing.T) {
	// 1. Sequential wait=false in-flight capping, StartRun rollback, and cancel/fail revoke.
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	if res := f.startSwarm("rev-if-1", "review", "review", "running", nil, nil); res.IsError {
		t.Fatalf("in-flight R1 failed: %+v", res)
	}
	if res := f.startSwarm("rev-if-2", "review", "review", "running", nil, nil); res.IsError {
		t.Fatalf("in-flight R2 failed: %+v", res)
	}
	beforeCalls := f.sc.startCalls.Load()
	if res := f.startSwarm("rev-if-3", "review", "review", "running", nil, nil); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "2/2") {
		t.Fatalf("3rd in-flight review must be capped by InFlightRunIDs: %+v", res)
	}
	if f.sc.startCalls.Load() != beforeCalls {
		t.Fatalf("capped 3rd review leaked StartRun calls: %d -> %d", beforeCalls, f.sc.startCalls.Load())
	}

	// Complete R1 (with findings), then cancel R2 -> releases 1 slot without decrementing R1!
	orig := f.sid
	f.sc.waitResp = &mcp.SwarmRunInfo{
		ID: "rev-if-1", OriginSessionID: &orig, Kind: "review", Preset: "review",
		Status: "done", Digest: findingsReviewDigest(1), Members: []mcp.SwarmMemberInfo{},
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "rev-if-1", "timeout_sec": 5}); res.IsError {
		t.Fatalf("wait R1 failed: %+v", res)
	}
	// Cancel R2 twice (verify idempotency and non-negative rounds).
	for i := 0; i < 2; i++ {
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_control", map[string]any{"run_id": "rev-if-2", "action": "cancel"}); res.IsError {
			t.Fatalf("cancel R2 (%d) failed: %+v", i, res)
		}
	}
	// StartRun error on replacement R2 must roll back pending reservation so retry succeeds.
	f.sc.setErr(errors.New("transient start error"))
	if res := f.startSwarm("rev-if-err", "review", "review", "running", nil, nil); !res.IsError {
		t.Fatalf("expected StartRun error to propagate: %+v", res)
	}
	f.sc.setErr(nil)
	// Retry replacement R2 now succeeds and reaches 2/2!
	r2 := decodeSwarmRunInfo(t, f.startSwarm("rev-if-2b", "review", "review", "done", findingsReviewDigest(1), nil))
	if r2.ReviewRoundStatus == nil || r2.ReviewRoundStatus.RoundCompleted != 2 || r2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("replacement R2 after cancel+rollback status = %+v", r2.ReviewRoundStatus)
	}

	// 2. Concurrent goroutines racing on impl_rounds=1 with channel barrier (zero time.Sleep).
	fc2 := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	var startSeq atomic.Int64
	fc2.sc.onStart = func(req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
		n := startSeq.Add(1)
		if n == 1 {
			close(entered)
			<-release
		}
		return mcp.SwarmRunInfo{
			ID: fmt.Sprintf("conc-rev-%d", n), Kind: "review", Preset: "review",
			Status: "running", Members: []mcp.SwarmMemberInfo{},
		}, nil
	}
	var wg sync.WaitGroup
	wg.Add(2)
	resCh := make(chan mcp.CallToolResult, 2)
	go func() {
		defer wg.Done()
		resCh <- callMCPToolRPC(t, fc2.srv, fc2.sid, "ace_swarm_start", map[string]any{
			"goal": "race 1", "preset": "review", "wait": false,
		})
	}()
	<-entered // Wait deterministically until goroutine 1 is inside StartRun.
	go func() {
		defer wg.Done()
		resCh <- callMCPToolRPC(t, fc2.srv, fc2.sid, "ace_swarm_start", map[string]any{
			"goal": "race 2", "preset": "review", "wait": false,
		})
	}()
	// Goroutine 2 must fail fast before goroutine 1 even exits StartRun.
	firstRes := <-resCh
	close(release)
	secondRes := <-resCh
	wg.Wait()
	if !firstRes.IsError || secondRes.IsError {
		t.Fatalf("expected second goroutine blocked while first succeeded; first=%+v second=%+v", firstRes, secondRes)
	}
	if fc2.sc.startCalls.Load() != 1 {
		t.Fatalf("concurrent race leaked StartRun calls: %d, want 1", fc2.sc.startCalls.Load())
	}
}

// (e) Anti-bypass: PlanSwarmConsumed prevents reusing 1 plan swarm for a 2nd distinct
// ace_flow_create in the same turn (while ace_flow_add_nodes on Flow 1 succeeds).
func TestPlanSwarmConsumedBlocksSecondFlowCreate(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	if res := f.startSwarm("plan-once-1", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
		t.Fatalf("plan-once-1 failed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー1",
		"nodes": []map[string]any{{"id": "impl1", "kind": "agent", "title": "実装1", "prompt_spec": "impl 1"}},
	}); res.IsError {
		t.Fatalf("first ace_flow_create failed: %+v", res)
	}
	// Same-turn ace_flow_add_nodes on Flow 1 succeeds.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes":  []map[string]any{{"id": "fix1", "kind": "agent", "title": "修正1", "prompt_spec": "fix 1"}},
	}); res.IsError {
		t.Fatalf("same-turn add_nodes on flow-run-1 failed: %+v", res)
	}
	// Same-turn 2nd distinct ace_flow_create must be DENIED with 0 extra creates!
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー2",
		"nodes": []map[string]any{{"id": "impl2", "kind": "agent", "title": "実装2", "prompt_spec": "impl 2"}},
	}); !res.IsError || f.fc.createCalls.Load() != 1 {
		t.Fatalf("consumed plan must block 2nd ace_flow_create: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
	// If a fresh planning cycle fails in StartRun, Consumed stays true (S9 rollback).
	f.sc.setErr(errors.New("plan start failure"))
	if res := f.startSwarm("plan-once-err", "plan", "plan", "running", nil, nil); !res.IsError {
		t.Fatalf("expected error from StartRun: %+v", res)
	}
	f.sc.setErr(nil)
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー2失敗後",
		"nodes": []map[string]any{{"id": "impl2b", "kind": "agent", "title": "実装2b", "prompt_spec": "impl 2b"}},
	}); !res.IsError || f.fc.createCalls.Load() != 1 {
		t.Fatalf("failed fresh plan start must keep 2nd create blocked: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
	// A successful fresh planning cycle on the consumed scope unlocks Flow 2!
	if res := f.startSwarm("plan-once-2", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
		t.Fatalf("fresh plan-once-2 on consumed scope failed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "フロー2成功",
		"nodes": []map[string]any{{"id": "impl2c", "kind": "agent", "title": "実装2c", "prompt_spec": "impl 2c"}},
	}); res.IsError || f.fc.createCalls.Load() != 2 {
		t.Fatalf("2nd ace_flow_create after fresh plan failed: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
}

// (f) Scoped ace_edit and ace_flow_add_nodes invalidate Clean ONLY on the touched scope
// without resetting RoundsCompleted or clearing other scopes.
func TestScopedCleanInvalidationPreservesOtherScopesAndRounds(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 2}
	})
	// 1. Scoped ace_edit clears Clean on proj-a (repoA) only, never proj-b (repoB).
	decodeSwarmRunInfo(t, f.startSwarm("sc-rev-a1", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}))
	decodeSwarmRunInfo(t, f.startSwarm("sc-rev-b1", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}))

	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_edit", map[string]any{
		"path": "edited_in_a.txt", "action": "create", "content": "changed\n",
	}); res.IsError {
		t.Fatalf("ace_edit in proj-a failed: %+v", res)
	}
	// proj-a can run R2 (reaching 2/2, preserving R1 count!), while proj-b STILL early-stops!
	rA2 := decodeSwarmRunInfo(t, f.startSwarm("sc-rev-a2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"primary_project_id": "proj-a"}))
	if rA2.ReviewRoundStatus == nil || rA2.ReviewRoundStatus.RoundCompleted != 2 || rA2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("proj-a post-edit R2 should preserve round count and hit 2/2: %+v", rA2.ReviewRoundStatus)
	}
	if res := f.startSwarm("sc-rev-b2", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "early stop") {
		t.Fatalf("proj-b Clean must stay intact after ace_edit in proj-a: %+v", res)
	}

	// 2. Scoped ace_flow_add_nodes on flow-1 clears Clean ONLY on flow-1, never flow-2.
	orig := f.sid
	pid := "proj-a"
	wt1 := f.mkManagedWT("proj-a", "flow-c1-impl")
	wt2 := f.mkManagedWT("proj-a", "flow-c2-impl")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-c1", OriginSessionID: &orig, Title: "C1", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &pid, WorktreePath: wt1, Status: "done"}},
	}, "proj-a")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-c2", OriginSessionID: &orig, Title: "C2", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "impl", Kind: "agent", ProjectID: &pid, WorktreePath: wt2, Status: "done"}},
	}, "proj-a")
	decodeSwarmRunInfo(t, f.startSwarm("fc1-rev-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wt1}))
	decodeSwarmRunInfo(t, f.startSwarm("fc2-rev-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wt2}))

	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-c1",
		"nodes":  []map[string]any{{"id": "fix1", "kind": "agent", "title": "修正", "prompt_spec": "fix c1"}},
	}); res.IsError {
		t.Fatalf("add_nodes on flow-c1 failed: %+v", res)
	}
	// flow-c1 can now run R2 (reaching 2/2), while flow-c2 STILL early-stops!
	fc1r2 := decodeSwarmRunInfo(t, f.startSwarm("fc1-rev-2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": wt1}))
	if fc1r2.ReviewRoundStatus == nil || fc1r2.ReviewRoundStatus.RoundCompleted != 2 || fc1r2.ReviewRoundStatus.StopReason != "max_rounds" {
		t.Fatalf("flow-c1 R2 after add_nodes = %+v, want 2/2 max_rounds", fc1r2.ReviewRoundStatus)
	}
	if res := f.startSwarm("fc2-rev-2", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wt2}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "early stop") {
		t.Fatalf("flow-c2 Clean must stay intact after add_nodes on flow-c1: %+v", res)
	}
}

// (g) Target-project policy precedence forwarding and unauthorized project denial with 0 side effects (S9).
func TestSwarmReviewPolicyTargetProjectAndAuthS9(t *testing.T) {
	var mu sync.Mutex
	var observedTargets []string
	f := newScopedSwarmFixture(t, "act", 0, func(_, targetProjectID string) config.SwarmReviewPolicy {
		mu.Lock()
		observedTargets = append(observedTargets, targetProjectID)
		mu.Unlock()
		if targetProjectID == "proj-b" {
			return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 3}
		}
		return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 0}
	})

	// Unauthorized project on ace_swarm_start is denied BEFORE policy/round checks with 0 side effects.
	if res := f.startSwarm("unauth-sw", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-unauth"}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "primary_project_id denied by policy") {
		t.Fatalf("unauthorized swarm project must fail closed before policy check: %+v", res)
	}
	// Unauthorized project on ace_flow_create (both primary_project_id and node project_id).
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title":              "不正P",
		"primary_project_id": "proj-unauth",
		"nodes":              []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "do"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "primary_project_id denied by policy") {
		t.Fatalf("unauthorized flow primary_project_id must fail closed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "不正ノードP",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "project_id": "proj-unauth", "title": "N1", "prompt_spec": "do"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "project_id denied by policy") {
		t.Fatalf("unauthorized flow node project_id must fail closed: %+v", res)
	}
	if f.sc.startCalls.Load() != 0 || f.fc.createCalls.Load() != 0 || len(f.st.PlanScopes) != 0 || len(f.st.ReviewScopes) != 0 {
		t.Fatalf("unauthorized denials leaked side effects: swarm=%d create=%d plans=%v reviews=%v",
			f.sc.startCalls.Load(), f.fc.createCalls.Load(), f.st.PlanScopes, f.st.ReviewScopes)
	}

	// Policy forwarding: proj-a has plan=0, impl=0; proj-b has plan=2, impl=3.
	if res := f.startSwarm("rev-a-dis", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "impl_swarm_review_rounds=0") {
		t.Fatalf("proj-a impl_rounds=0 must block review: %+v", res)
	}
	// proj-a flow skips plan gate (plan_rounds=0).
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "A実装",
		"nodes": []map[string]any{{"id": "a1", "kind": "agent", "project_id": "proj-a", "title": "A1", "prompt_spec": "impl a"}},
	}); res.IsError {
		t.Fatalf("proj-a plan_rounds=0 should skip gate: %+v", res)
	}
	// Unauthorized node project_id on ace_flow_add_nodes must fail closed with 0 AddNodes calls.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes":  []map[string]any{{"id": "bad", "kind": "agent", "project_id": "proj-unauth", "title": "Bad", "prompt_spec": "nope"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "project_id denied by policy") || f.fc.addNodesCalls.Load() != 0 {
		t.Fatalf("unauthorized add_nodes project_id must fail closed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
	}

	// proj-b enforces plan_rounds=2 and impl_rounds=3.
	rB := decodeSwarmRunInfo(t, f.startSwarm("rev-b-pol", "review", "review", "done", findingsReviewDigest(1), map[string]any{"primary_project_id": "proj-b"}))
	if rB.ReviewRoundStatus == nil || rB.ReviewRoundStatus.ConfiguredMaxRounds != 3 || !rB.ReviewRoundStatus.ShouldContinue {
		t.Fatalf("proj-b review should use target policy impl_rounds=3: %+v", rB.ReviewRoundStatus)
	}
	pB1 := decodeSwarmRunInfo(t, f.startSwarm("plan-b-pol-1", "plan", "plan", "done", findingsReviewDigest(1), map[string]any{"primary_project_id": "proj-b"}))
	if pB1.ReviewRoundStatus == nil || pB1.ReviewRoundStatus.ConfiguredMaxRounds != 2 || !pB1.ReviewRoundStatus.ShouldContinue {
		t.Fatalf("proj-b plan should use target policy plan_rounds=2: %+v", pB1.ReviewRoundStatus)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title":              "B実装",
		"primary_project_id": "proj-b",
		"nodes":              []map[string]any{{"id": "b1", "kind": "agent", "title": "B1", "prompt_spec": "impl b"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "1/2") {
		t.Fatalf("proj-b flow must require 2/2 or clean plan: %+v", res)
	}
	mu.Lock()
	seenB := false
	for _, tp := range observedTargets {
		if tp == "proj-b" {
			seenB = true
			break
		}
	}
	mu.Unlock()
	if !seenB {
		t.Fatalf("policy provider never received targetProjectID=proj-b: %v", observedTargets)
	}
}

// (i) Per-scope ask_plan->act carry-forward, 1-hop act->act carry-forward, stale scope
// pruning, and ResetSessionAfterRewind full clear (with CreditedSwarmRunIDs preserved).
func TestScopedCarryForwardPruningAndRewind(t *testing.T) {
	f := newScopedSwarmFixture(t, "ask_plan", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 3, ImplRounds: 2}
	})

	// Turn 1 (ask_plan): proj-a finishes clean R1; proj-b finishes R1 with 2 findings.
	decodeSwarmRunInfo(t, f.startSwarm("ask-a-1", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}))
	decodeSwarmRunInfo(t, f.startSwarm("ask-b-1", "plan", "plan", "done", findingsReviewDigest(2), map[string]any{"primary_project_id": "proj-b"}))

	// Cross ask_plan -> act (Turn 2): both scopes carry forward preserving Clean & RoundsCompleted.
	f.srv.UpdateSessionPolicy(f.sid, func(p *policy.SessionContext) { p.Mode = "act" })
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
	// proj-a clean scope unlocks immediately; proj-b findings scope still reports 1/3.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "A実装",
		"nodes": []map[string]any{{"id": "a1", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "impl a"}},
	}); res.IsError {
		t.Fatalf("carried clean ask_plan scope for proj-a should unlock: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title":              "B実装",
		"primary_project_id": "proj-b",
		"nodes":              []map[string]any{{"id": "b1", "kind": "agent", "title": "B", "prompt_spec": "impl b"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "1/3") {
		t.Fatalf("carried findings ask_plan scope for proj-b should report 1/3: %+v", res)
	}

	// Turn 3 (act): proj-a was consumed and proj-b already hopped once -> both pruned!
	if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
		t.Fatal("AdvanceTurnWithMode(3, act) failed")
	}
	if len(f.st.PlanScopes) != 0 {
		t.Fatalf("expired/consumed PlanScopes must be pruned on turn 3: %+v", f.st.PlanScopes)
	}
	// FlowScopes preserved across turns!
	if len(f.st.FlowScopes) != 1 {
		t.Fatalf("FlowScopes must be preserved across turns: %+v", f.st.FlowScopes)
	}

	// Turn 3 -> Turn 4: 1-hop act->act carry-forward preserves PlanScope RoundsCompleted/Clean
	// and preserves active InFlightRunIDs on both PlanScopes and ReviewScopes (Finding 9).
	if res := f.startSwarm("act-plan-3", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}); res.IsError {
		t.Fatalf("act-plan-3 failed: %+v", res)
	}
	if res := f.startSwarm("act-rev-3", "review", "review", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}); res.IsError {
		t.Fatalf("act-rev-3 failed: %+v", res)
	}
	if !f.srv.AdvanceTurnWithMode(f.sid, 4, "act") {
		t.Fatal("AdvanceTurnWithMode(4, act) failed")
	}
	ps := f.st.PlanScopes["plan:proj-a"]
	if ps == nil || !ps.CarriedOnce || ps.RoundsCompleted != 1 || ps.LastActionableCount != 0 || !ps.Clean || len(ps.InFlightRunIDs) != 0 {
		t.Fatalf("act->act carried PlanScope state = %+v", ps)
	}
	rs := f.st.ReviewScopes["wt:proj-b:"+f.repoB]
	if rs == nil || !rs.CarriedOnce || rs.RoundsCompleted != 0 || rs.LastActionableCount != -1 || rs.Clean || len(rs.InFlightRunIDs) != 0 {
		t.Fatalf("act->act carried ReviewScope state = %+v", rs)
	}
	// Turn 5: both 1-hop carried scopes (with no active InFlightRunIDs) expire and are pruned.
	if !f.srv.AdvanceTurnWithMode(f.sid, 5, "act") {
		t.Fatal("AdvanceTurnWithMode(5, act) failed")
	}
	if len(f.st.PlanScopes) != 0 || len(f.st.ReviewScopes) != 0 {
		t.Fatalf("expired scopes not pruned on turn 5: plan=%v review=%v", f.st.PlanScopes, f.st.ReviewScopes)
	}

	// ResetSessionAfterRewind clears PlanScopes, ReviewScopes, FlowScopes, SwarmRunScopes
	// completely while preserving CreditedSwarmRunIDs.
	decodeSwarmRunInfo(t, f.startSwarm("pre-rewind-1", "plan", "plan", "done", cleanReviewDigest(), nil))
	if !f.srv.ResetSessionAfterRewind(f.sid, 1) {
		t.Fatal("ResetSessionAfterRewind failed")
	}
	if len(f.st.PlanScopes) != 0 || len(f.st.ReviewScopes) != 0 || len(f.st.FlowScopes) != 0 || len(f.st.SwarmRunScopes) != 0 {
		t.Fatalf("rewind failed to clear scoped state: plan=%v review=%v flow=%v bindings=%v",
			f.st.PlanScopes, f.st.ReviewScopes, f.st.FlowScopes, f.st.SwarmRunScopes)
	}
	if !f.st.CreditedSwarmRunIDs["pre-rewind-1"] || !f.st.CreditedSwarmRunIDs["ask-a-1"] {
		t.Fatalf("rewind must preserve CreditedSwarmRunIDs: %v", f.st.CreditedSwarmRunIDs)
	}
	// Replaying pre-rewind-1 via ace_swarm_wait must NOT re-credit any scope.
	orig := f.sid
	f.sc.waitResp = &mcp.SwarmRunInfo{
		ID: "pre-rewind-1", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
		Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "pre-rewind-1", "timeout_sec": 5}); res.IsError {
		t.Fatalf("post-rewind wait replay snapshot failed: %+v", res)
	}
	if len(f.st.PlanScopes) != 0 {
		t.Fatalf("post-rewind replay of burned run ID re-created PlanScopes: %+v", f.st.PlanScopes)
	}
}

// Finding 3: FlowScopeState per-target AuthorizedTargets fixes plan_rounds=0 escalation,
// empty-ProjectID wildcard, worktree pivot, and multi-project same-turn add_nodes.
func TestFlowScopePerTargetAuthorizationAndNoEscalation(t *testing.T) {
	// (a) plan_rounds=0 linked proj-b must NEVER escalate to primary proj-a (plan_rounds=1).
	f := newScopedSwarmFixture(t, "act", 0, func(_, projID string) config.SwarmReviewPolicy {
		if projID == "proj-b" {
			return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 1}
		}
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	createRes := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "proj-b のみ",
		"nodes": []map[string]any{
			{"id": "b1", "kind": "agent", "project_id": "proj-b", "title": "B", "prompt_spec": "impl b"},
		},
	})
	if createRes.IsError {
		t.Fatalf("plan_rounds=0 proj-b create failed: %+v", createRes)
	}
	var runInfo mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(createRes.Content[0].Text), &runInfo); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if fs := f.st.FlowScopes[runInfo.ID]; fs == nil || len(fs.AuthorizedTargets) != 0 {
		t.Fatalf("plan_rounds=0 create must not populate AuthorizedTargets: %+v", fs)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": runInfo.ID,
		"nodes":  []map[string]any{{"id": "a1", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "escalate to a"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("plan_rounds=0 linked project escalated to proj-a: %+v", res)
	}
	if f.fc.addNodesCalls.Load() != 0 {
		t.Fatalf("escalated add_nodes leaked calls: %d", f.fc.addNodesCalls.Load())
	}

	// (b) Worktree-scoped plan:proj-a:/wt/task-1 must NOT allow pivoting to /wt/task-2 on add_nodes.
	fWT := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	wt1 := fWT.mkManagedWT("proj-a", "task-1")
	wt2 := fWT.mkManagedWT("proj-a", "task-2")
	decodeSwarmRunInfo(t, fWT.startSwarm("plan-wt1", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"worktree_path": wt1}))
	crWT := callMCPToolRPC(t, fWT.srv, fWT.sid, "ace_flow_create", map[string]any{
		"title": "WT1実装",
		"nodes": []map[string]any{{"id": "w1", "kind": "agent", "repo_path": wt1, "title": "W1", "prompt_spec": "impl wt1"}},
	})
	if crWT.IsError {
		t.Fatalf("wt1 flow create failed: %+v", crWT)
	}
	var wtRun mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(crWT.Content[0].Text), &wtRun); err != nil {
		t.Fatalf("decode wt1 run: %v", err)
	}
	if res := callMCPToolRPC(t, fWT.srv, fWT.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": wtRun.ID,
		"nodes":  []map[string]any{{"id": "w1b", "kind": "agent", "repo_path": wt1, "title": "W1b", "prompt_spec": "follow wt1"}},
	}); res.IsError {
		t.Fatalf("same-turn add_nodes on authorized wt1 failed: %+v", res)
	}
	if res := callMCPToolRPC(t, fWT.srv, fWT.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": wtRun.ID,
		"nodes":  []map[string]any{{"id": "w2", "kind": "agent", "repo_path": wt2, "title": "W2", "prompt_spec": "pivot wt2"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("pivot from wt1 to unplanned wt2 must be denied: %+v", res)
	}
	if fWT.fc.addNodesCalls.Load() != 1 {
		t.Fatalf("wt2 pivot leaked AddNodes calls: %d, want 1", fWT.fc.addNodesCalls.Load())
	}

	// (c) Multi-project Flow planned for BOTH proj-a and proj-b allows same-turn waves on BOTH.
	fMulti := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	decodeSwarmRunInfo(t, fMulti.startSwarm("plan-ma", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}))
	decodeSwarmRunInfo(t, fMulti.startSwarm("plan-mb", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}))
	crMulti := callMCPToolRPC(t, fMulti.srv, fMulti.sid, "ace_flow_create", map[string]any{
		"title": "A+B実装",
		"nodes": []map[string]any{
			{"id": "a1", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "impl a"},
			{"id": "b1", "kind": "agent", "project_id": "proj-b", "title": "B", "prompt_spec": "impl b"},
		},
	})
	if crMulti.IsError {
		t.Fatalf("multi-project create failed: %+v", crMulti)
	}
	var multiRun mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(crMulti.Content[0].Text), &multiRun); err != nil {
		t.Fatalf("decode multi run: %v", err)
	}
	if res := callMCPToolRPC(t, fMulti.srv, fMulti.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": multiRun.ID,
		"nodes": []map[string]any{
			{"id": "a2", "kind": "agent", "project_id": "proj-a", "title": "A2", "prompt_spec": "wave2 a"},
			{"id": "b2", "kind": "agent", "project_id": "proj-b", "title": "B2", "prompt_spec": "wave2 b"},
		},
	}); res.IsError {
		t.Fatalf("multi-project same-turn add_nodes for both proj-a and proj-b failed: %+v", res)
	}
}

// Finding 4: reviewScopeBelongsToFlow enforces strict project boundary on flow:/wt: scopes
// and rejects unrelated project-root reviews (no tgtRoots fallback) for both auth and Clean clearing.
func TestReviewScopeStrictProjectAndExistingPathsBoundary(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	orig := f.sid
	pidA, pidB := "proj-a", "proj-b"
	wtA := f.mkManagedWT("proj-a", "flow-mp-a")
	wtB := f.mkManagedWT("proj-b", "flow-mp-b")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-mp", OriginSessionID: &orig, Title: "Multi-Proj", Status: "running",
		Nodes: []mcp.FlowNodeInfo{
			{ID: "na", Kind: "agent", ProjectID: &pidA, WorktreePath: wtA, Status: "done"},
			{ID: "nb", Kind: "agent", ProjectID: &pidB, WorktreePath: wtB, Status: "done"},
		},
	}, "proj-a")

	revA := decodeSwarmRunInfo(t, f.startSwarm("rev-mp-a1", "review", "review", "done", findingsReviewDigest(1), map[string]any{
		"primary_project_id": "proj-a", "worktree_path": wtA,
	}))
	if revA.ReviewRoundStatus == nil || revA.ReviewRoundStatus.ScopeKey != "flow:proj-a:flow-mp" {
		t.Fatalf("expected flow:proj-a:flow-mp, got %+v", revA.ReviewRoundStatus)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-mp",
		"nodes":  []map[string]any{{"id": "fix-b", "kind": "agent", "project_id": "proj-b", "title": "Fix B", "prompt_spec": "fix b"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("proj-a review scope illegally authorized proj-b add_nodes: %+v", res)
	}
	if f.fc.addNodesCalls.Load() != 0 {
		t.Fatalf("cross-project review denial leaked AddNodes: %d", f.fc.addNodesCalls.Load())
	}

	decodeSwarmRunInfo(t, f.startSwarm("rev-mp-b-clean", "review", "review", "done", cleanReviewDigest(), map[string]any{
		"primary_project_id": "proj-b", "worktree_path": wtB,
	}))
	decodeSwarmRunInfo(t, f.startSwarm("rev-root-a-clean", "review", "review", "done", cleanReviewDigest(), map[string]any{
		"primary_project_id": "proj-a", "worktree_path": f.repoA,
	}))
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-mp",
		"nodes":  []map[string]any{{"id": "fix-a", "kind": "agent", "project_id": "proj-a", "repo_path": wtA, "title": "Fix A", "prompt_spec": "fix a"}},
	}); res.IsError {
		t.Fatalf("proj-a fix wave failed: %+v", res)
	}
	if rsB := f.st.ReviewScopes["flow:proj-b:flow-mp"]; rsB == nil || !rsB.Clean {
		t.Fatalf("proj-a add_nodes cleared proj-b Clean: %+v", rsB)
	}
	if rsRoot := f.st.ReviewScopes["wt:proj-a:"+f.repoA]; rsRoot == nil || !rsRoot.Clean {
		t.Fatalf("wtA add_nodes cleared unrelated repoA Clean: %+v", rsRoot)
	}

	f.srv.AdvanceTurnWithMode(f.sid, 2, "act")
	decodeSwarmRunInfo(t, f.startSwarm("rev-root-a-t2", "review", "review", "done", findingsReviewDigest(1), map[string]any{
		"primary_project_id": "proj-a", "worktree_path": f.repoA,
	}))
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-mp",
		"nodes":  []map[string]any{{"id": "fix-a2", "kind": "agent", "project_id": "proj-a", "title": "Fix A2", "prompt_spec": "fix a2"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("unrelated repoA review illegally authorized wtA-only flow: %+v", res)
	}
}

// Finding 5: conflicting preset/kind rejected, explore enforces PlanRounds when != 0,
// and Consumed cycle reset clears all fields in applySwarmCreditLocked.
func TestExploreConflictBudgetAndConsumedCycleReset(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 1}
	})
	for _, tc := range []struct{ preset, kind string }{
		{"plan", "explore"},
		{"explore", "plan"},
	} {
		res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
			"goal": "conflicting", "preset": tc.preset, "kind": tc.kind, "wait": false,
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, "conflicting preset and kind") {
			t.Fatalf("preset=%q kind=%q must be rejected: %+v", tc.preset, tc.kind, res)
		}
	}
	if f.sc.startCalls.Load() != 0 {
		t.Fatalf("conflicting preset/kind leaked StartRun calls: %d", f.sc.startCalls.Load())
	}

	decodeSwarmRunInfo(t, f.startSwarm("exp-1", "explore", "explore", "done", findingsReviewDigest(1), nil))
	decodeSwarmRunInfo(t, f.startSwarm("exp-2", "explore", "explore", "done", findingsReviewDigest(1), nil))
	if res := f.startSwarm("exp-3", "explore", "explore", "done", findingsReviewDigest(1), nil); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "2/2") {
		t.Fatalf("3rd explore under PlanRounds=2 must be capped: %+v", res)
	}

	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Flow 1",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl 1"}},
	}); res.IsError {
		t.Fatalf("Flow 1 create failed: %+v", res)
	}
	if res := f.startSwarm("cyc2-r1", "explore", "explore", "running", nil, nil); res.IsError {
		t.Fatalf("Cycle 2 R1 explore failed: %+v", res)
	}
	orig := f.sid
	f.sc.waitResp = &mcp.SwarmRunInfo{
		ID: "cyc2-r1", OriginSessionID: &orig, Kind: "explore", Preset: "explore",
		Status: "done", Digest: findingsReviewDigest(1), Members: []mcp.SwarmMemberInfo{},
	}
	wRes := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "cyc2-r1", "timeout_sec": 5})
	if wRes.IsError {
		t.Fatalf("wait Cycle 2 R1 failed: %+v", wRes)
	}
	wInfo := decodeSwarmRunInfo(t, wRes)
	if wInfo.ReviewRoundStatus == nil || wInfo.ReviewRoundStatus.RoundCompleted != 1 || wInfo.ReviewRoundStatus.StopReason != "continue_findings_remain" {
		t.Fatalf("Cycle 2 R1 must reset rounds to 1/2: %+v", wInfo.ReviewRoundStatus)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Flow 2",
		"nodes": []map[string]any{{"id": "n2", "kind": "agent", "title": "N2", "prompt_spec": "impl 2"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "1/2") {
		t.Fatalf("Flow 2 must stay blocked at 1/2 after Cycle 2 R1 findings: %+v", res)
	}
}

// Finding 6: subdirectory worktree_path normalizes to Git worktree top-level root.
func TestGitWorktreeRootNormalizationAntiSubdirBypass(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	if err := os.MkdirAll(filepath.Join(f.repoA, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir repoA/.git: %v", err)
	}
	sub1 := filepath.Join(f.repoA, "pkg", "sub1")
	sub2 := filepath.Join(f.repoA, "pkg", "sub2")
	for _, d := range []string{sub1, sub2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	r1 := decodeSwarmRunInfo(t, f.startSwarm("git-rev-1", "review", "review", "done", findingsReviewDigest(1), map[string]any{
		"worktree_path": sub1,
	}))
	if r1.ReviewRoundStatus == nil || r1.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+f.repoA {
		t.Fatalf("sub1 review scope key = %+v, want wt:proj-a:%s", r1.ReviewRoundStatus, f.repoA)
	}
	if res := f.startSwarm("git-rev-2", "review", "review", "done", cleanReviewDigest(), map[string]any{
		"worktree_path": sub2,
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "1/1") {
		t.Fatalf("sub2 review bypassed Git worktree root cap: %+v", res)
	}

	wt := f.mkManagedWT("proj-a", "wt-git")
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /fake/gitdir\n"), 0o600); err != nil {
		t.Fatalf("write wt/.git: %v", err)
	}
	wtSub1 := filepath.Join(wt, "a", "b")
	wtSub2 := filepath.Join(wt, "c", "d")
	for _, d := range []string{wtSub1, wtSub2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	p1 := decodeSwarmRunInfo(t, f.startSwarm("git-plan-1", "plan", "plan", "done", cleanReviewDigest(), map[string]any{
		"worktree_path": wtSub1,
	}))
	if p1.ReviewRoundStatus == nil || p1.ReviewRoundStatus.ScopeKey != "plan:proj-a:"+wt {
		t.Fatalf("wtSub1 plan scope key = %+v, want plan:proj-a:%s", p1.ReviewRoundStatus, wt)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "WT sub2",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "repo_path": wtSub2, "title": "N1", "prompt_spec": "impl"}},
	}); res.IsError {
		t.Fatalf("wtSub2 flow create should match normalized wt plan scope: %+v", res)
	}

	fEdit := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 2}
	})
	if err := os.MkdirAll(filepath.Join(fEdit.repoA, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir fEdit repoA/.git: %v", err)
	}
	eSub1 := filepath.Join(fEdit.repoA, "s1")
	eSub2 := filepath.Join(fEdit.repoA, "s2")
	for _, d := range []string{eSub1, eSub2} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	decodeSwarmRunInfo(t, fEdit.startSwarm("ge-rev-1", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": eSub1}))
	if res := callMCPToolRPC(t, fEdit.srv, fEdit.sid, "ace_edit", map[string]any{
		"path": filepath.Join("s2", "edit.txt"), "action": "create", "content": "x\n",
	}); res.IsError {
		t.Fatalf("ace_edit in s2 failed: %+v", res)
	}
	r2 := decodeSwarmRunInfo(t, fEdit.startSwarm("ge-rev-2", "review", "review", "done", findingsReviewDigest(1), map[string]any{"worktree_path": eSub1}))
	if r2.ReviewRoundStatus == nil || r2.ReviewRoundStatus.RoundCompleted != 2 {
		t.Fatalf("edit in sibling subdir s2 failed to invalidate clean review from s1: %+v", r2.ReviewRoundStatus)
	}
}

// Finding 7: PendingSwarmStarts keeps pre-StartRun reservations strictly separate from
// committed PlanScopes/ReviewScopes (zero ghost scopes, no pre-StartRun gate bypass,
// and concurrent failure rollback safety).
func TestPendingSwarmStartsZeroGhostScopesAndConcurrentRollback(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	entered := make(chan struct{})
	release := make(chan struct{})
	f.sc.onStart = func(req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
		close(entered)
		<-release
		return mcp.SwarmRunInfo{}, errors.New("start failed")
	}

	resCh := make(chan mcp.CallToolResult, 1)
	go func() {
		resCh <- callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
			"goal": "pending plan", "preset": "plan", "wait": false,
		})
	}()
	<-entered

	// While StartRun is still in flight: PlanScopes must have ZERO ghost entries,
	// ace_flow_create must be DENIED, and a 2nd ace_swarm_start must be capped by PendingSwarmStarts!
	if len(f.st.PlanScopes) != 0 {
		t.Fatalf("pre-StartRun created ghost PlanScopes: %+v", f.st.PlanScopes)
	}
	if len(f.st.PendingSwarmStarts["plan|plan:proj-a"]) != 1 {
		t.Fatalf("PendingSwarmStarts missing active reservation: %+v", f.st.PendingSwarmStarts)
	}
	if flowRes := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Pre-StartRun bypass attempt",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); !flowRes.IsError || !strings.Contains(flowRes.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("pre-StartRun pending reservation bypassed plan gate: %+v", flowRes)
	}
	if capRes := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
		"goal": "concurrent 2nd", "preset": "plan", "wait": false,
	}); !capRes.IsError || !strings.Contains(capRes.Content[0].Text, "1/1") {
		t.Fatalf("2nd concurrent plan start must be capped by PendingSwarmStarts: %+v", capRes)
	}

	close(release)
	startRes := <-resCh
	if !startRes.IsError {
		t.Fatalf("expected StartRun error propagated: %+v", startRes)
	}
	if len(f.st.PendingSwarmStarts) != 0 || len(f.st.PlanScopes) != 0 {
		t.Fatalf("failed StartRun leaked pending/ghost scopes: pending=%+v plans=%+v", f.st.PendingSwarmStarts, f.st.PlanScopes)
	}

	// Non-allowlisted terminal status ("failed") must also leave zero ghost scopes.
	f.sc.onStart = nil
	if res := f.startSwarm("plan-failed-1", "plan", "plan", "failed", nil, nil); res.IsError {
		t.Fatalf("unexpected RPC error for failed snapshot: %+v", res)
	}
	if len(f.st.PendingSwarmStarts) != 0 || len(f.st.PlanScopes) != 0 {
		t.Fatalf("non-allowlisted status left ghost scopes: pending=%+v plans=%+v", f.st.PendingSwarmStarts, f.st.PlanScopes)
	}

	// Concurrent failure ordering under PlanRounds=2: G1 succeeds while G2 fails -> G1's scope stays intact.
	f2 := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 1}
	})
	g2Entered := make(chan struct{})
	g2Release := make(chan struct{})
	var seq atomic.Int64
	f2.sc.onStart = func(req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
		n := seq.Add(1)
		if n == 1 {
			return mcp.SwarmRunInfo{ID: "conc-ok-1", Kind: "plan", Preset: "plan", Status: "running", Members: []mcp.SwarmMemberInfo{}}, nil
		}
		close(g2Entered)
		<-g2Release
		return mcp.SwarmRunInfo{}, errors.New("g2 failed")
	}
	if res := callMCPToolRPC(t, f2.srv, f2.sid, "ace_swarm_start", map[string]any{"goal": "g1", "preset": "plan", "wait": false}); res.IsError {
		t.Fatalf("g1 failed: %+v", res)
	}
	g2Done := make(chan mcp.CallToolResult, 1)
	go func() {
		g2Done <- callMCPToolRPC(t, f2.srv, f2.sid, "ace_swarm_start", map[string]any{"goal": "g2", "preset": "plan", "wait": false})
	}()
	<-g2Entered
	close(g2Release)
	if r := <-g2Done; !r.IsError {
		t.Fatalf("expected g2 error: %+v", r)
	}
	ps := f2.st.PlanScopes["plan:proj-a"]
	if ps == nil || ps.RunID != "conc-ok-1" || !ps.InFlightRunIDs["conc-ok-1"] || len(f2.st.PendingSwarmStarts) != 0 {
		t.Fatalf("g2 failure corrupted g1 scope: ps=%+v pending=%+v", ps, f2.st.PendingSwarmStarts)
	}
}

// Finding 8: atomic toolFlowCreate plan consumption latch prevents concurrent double-consume,
// rolls back on CreateAndStart error (S9), and snapshots gateTurnGen against concurrent turn advance.
func TestAtomicFlowCreatePlanLatchAndGateTurnGenSnapshot(t *testing.T) {
	// 1. Concurrent ace_flow_create race + gateTurnGen snapshot across turn advance.
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	decodeSwarmRunInfo(t, f.startSwarm("plan-latch-1", "plan", "plan", "done", cleanReviewDigest(), nil))
	entered := make(chan struct{})
	release := make(chan struct{})
	f.fc.onCreate = func(req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
		close(entered)
		<-release
		orig := req.OriginSessionID
		pid := "proj-a"
		info := mcp.FlowRunInfo{
			ID: "flow-latched-1", OriginSessionID: &orig, Title: req.Title, Status: "running",
			Nodes: []mcp.FlowNodeInfo{{ID: "n1", Kind: "agent", ProjectID: &pid, Status: "running"}},
		}
		f.fc.putRun(info, pid)
		return info, nil
	}

	g1Done := make(chan mcp.CallToolResult, 1)
	go func() {
		g1Done <- callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow G1",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl 1"}},
		})
	}()
	<-entered

	// Concurrent G2 must be blocked immediately by PendingConsumeCount > 0 (zero extra CreateAndStart calls!).
	g2Res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Flow G2 race",
		"nodes": []map[string]any{{"id": "n2", "kind": "agent", "title": "N2", "prompt_spec": "impl 2"}},
	})
	if !g2Res.IsError || !strings.Contains(g2Res.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("concurrent ace_flow_create bypassed atomic latch: %+v", g2Res)
	}
	if f.fc.createCalls.Load() != 1 {
		t.Fatalf("concurrent ace_flow_create leaked CreateAndStart calls: %d, want 1", f.fc.createCalls.Load())
	}

	// Advance turn concurrently while G1 is inside CreateAndStart: TurnGen moves 1 -> 2.
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
	close(release)
	if r1 := <-g1Done; r1.IsError {
		t.Fatalf("G1 CreateAndStart failed: %+v", r1)
	}
	// AuthorizedTargets MUST be stamped at gateTurnGen=1 (NOT TurnGen=2), so Turn 2 add_nodes is denied!
	fs := f.st.FlowScopes["flow-latched-1"]
	if fs == nil || fs.AuthorizedTargets["plan:proj-a"] != 1 {
		t.Fatalf("FlowScopes AuthorizedTargets = %+v, want plan:proj-a at gateTurnGen=1", fs)
	}
	if addRes := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-latched-1",
		"nodes":  []map[string]any{{"id": "n3", "kind": "agent", "title": "N3", "prompt_spec": "turn2 wave"}},
	}); !addRes.IsError || !strings.Contains(addRes.Content[0].Text, "ace_swarm_start") {
		t.Fatalf("turn 2 add_nodes should not inherit turn 1 gateTurnGen: %+v", addRes)
	}

	// 2. S9 rollback on CreateAndStart error releases PendingConsumeCount so retry succeeds.
	fErr := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	decodeSwarmRunInfo(t, fErr.startSwarm("plan-rollback-1", "plan", "plan", "done", cleanReviewDigest(), nil))
	fErr.fc.onCreate = func(req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
		return mcp.FlowRunInfo{}, errors.New("transient create error")
	}
	if res := callMCPToolRPC(t, fErr.srv, fErr.sid, "ace_flow_create", map[string]any{
		"title": "Fail once",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); !res.IsError {
		t.Fatalf("expected transient create error: %+v", res)
	}
	if ps := fErr.st.PlanScopes["plan:proj-a"]; ps == nil || ps.PendingConsumeCount != 0 || ps.Consumed {
		t.Fatalf("CreateAndStart failure leaked latch/consumed state: %+v", ps)
	}
	fErr.fc.onCreate = nil
	if res := callMCPToolRPC(t, fErr.srv, fErr.sid, "ace_flow_create", map[string]any{
		"title": "Retry succeeds",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); res.IsError {
		t.Fatalf("retry after rolled-back CreateAndStart error failed: %+v", res)
	}
}

// Finding 9: 1-hop act->act carry-forward preserves PlanScope RoundsCompleted/Clean/LastActionableCount
// (so plan_rounds=2 and -1 carried credits work), and scopes with active InFlightRunIDs are
// NEVER wiped or deleted across turn advances.
func TestActToActCarryForwardAndCrossTurnInFlightRetention(t *testing.T) {
	// 1. plan_rounds=2 clean R1 carries across 1-hop act->act and unlocks immediately.
	f2 := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 1}
	})
	decodeSwarmRunInfo(t, f2.startSwarm("act2-clean-1", "plan", "plan", "done", cleanReviewDigest(), nil))
	if !f2.srv.AdvanceTurnWithMode(f2.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
	if res := callMCPToolRPC(t, f2.srv, f2.sid, "ace_flow_create", map[string]any{
		"title": "Carried clean plan_rounds=2",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); res.IsError {
		t.Fatalf("1-hop act->act carried clean plan_rounds=2 must unlock: %+v", res)
	}

	// 2. plan_rounds=-1 (unlimited) clean R1 carries across 1-hop act->act and unlocks immediately.
	fUnl := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: config.SwarmReviewRoundsUnlimited, ImplRounds: 1}
	})
	decodeSwarmRunInfo(t, fUnl.startSwarm("act-unl-clean", "plan", "plan", "done", cleanReviewDigest(), nil))
	if !fUnl.srv.AdvanceTurnWithMode(fUnl.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2, act) failed")
	}
	if res := callMCPToolRPC(t, fUnl.srv, fUnl.sid, "ace_flow_create", map[string]any{
		"title": "Carried clean unlimited",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); res.IsError {
		t.Fatalf("1-hop act->act carried clean unlimited plan must unlock: %+v", res)
	}

	// 3. Cross-turn InFlightRunIDs retention on BOTH PlanScopes and ReviewScopes (even past turn 3).
	fIF := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
	})
	if res := fIF.startSwarm("if-plan-1", "plan", "plan", "running", nil, nil); res.IsError {
		t.Fatalf("start in-flight plan failed: %+v", res)
	}
	if res := fIF.startSwarm("if-rev-1", "review", "review", "running", nil, nil); res.IsError {
		t.Fatalf("start in-flight review failed: %+v", res)
	}
	// Advance Turn 1 -> 2 -> 3 while both swarms remain running.
	fIF.srv.AdvanceTurnWithMode(fIF.sid, 2, "act")
	fIF.srv.AdvanceTurnWithMode(fIF.sid, 3, "act")
	// On Turn 3: expired Gen=0 must NOT unlock ace_flow_create, YET InFlightRunIDs MUST still
	// cap new ace_swarm_start calls on both plan and review scopes!
	if res := callMCPToolRPC(t, fIF.srv, fIF.sid, "ace_flow_create", map[string]any{
		"title": "Expired in-flight plan cannot unlock",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); !res.IsError {
		t.Fatalf("expired cross-turn in-flight plan should not unlock create: %+v", res)
	}
	if res := fIF.startSwarm("if-plan-2", "plan", "plan", "running", nil, nil); !res.IsError || !strings.Contains(res.Content[0].Text, "1/1") {
		t.Fatalf("cross-turn in-flight plan must still cap new plan start: %+v", res)
	}
	if res := fIF.startSwarm("if-rev-2", "review", "review", "running", nil, nil); !res.IsError || !strings.Contains(res.Content[0].Text, "1/1") {
		t.Fatalf("cross-turn in-flight review must still cap new review start: %+v", res)
	}
}

// Finding 10: revokeSwarmPlanCredit preserves Gen and picks the lexicographically smallest
// remaining run ID when another run remains in-flight on the same scope.
func TestRevokeSwarmPlanCreditPreservesRemainingInFlightRuns(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 2}
	})
	// Launch 2 in-flight plan runs: "plan-a" then "plan-b" (so ps.RunID == "plan-b").
	if res := f.startSwarm("plan-a", "plan", "plan", "running", nil, nil); res.IsError {
		t.Fatalf("plan-a failed: %+v", res)
	}
	if res := f.startSwarm("plan-b", "plan", "plan", "running", nil, nil); res.IsError {
		t.Fatalf("plan-b failed: %+v", res)
	}
	// Cancel "plan-b" (the latest RunID): ps.Gen must stay intact and ps.RunID must fall back to "plan-a".
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_control", map[string]any{"run_id": "plan-b", "action": "cancel"}); res.IsError {
		t.Fatalf("cancel plan-b failed: %+v", res)
	}
	ps := f.st.PlanScopes["plan:proj-a"]
	if ps == nil || ps.Gen != f.st.TurnGen || ps.RunID != "plan-a" || len(ps.InFlightRunIDs) != 1 || !ps.InFlightRunIDs["plan-a"] {
		t.Fatalf("cancelling plan-b corrupted remaining plan-a scope: %+v", ps)
	}
	// Cancel "plan-a": now no in-flight runs and 0 completed rounds -> Gen zeroes cleanly.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_control", map[string]any{"run_id": "plan-a", "action": "cancel"}); res.IsError {
		t.Fatalf("cancel plan-a failed: %+v", res)
	}
	if ps.Gen != 0 || ps.RunID != "" || len(ps.InFlightRunIDs) != 0 {
		t.Fatalf("cancelling final plan-a did not reset empty scope: %+v", ps)
	}

	// Same check for 2 in-flight review runs.
	if res := f.startSwarm("rev-a", "review", "review", "running", nil, nil); res.IsError {
		t.Fatalf("rev-a failed: %+v", res)
	}
	if res := f.startSwarm("rev-b", "review", "review", "running", nil, nil); res.IsError {
		t.Fatalf("rev-b failed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_control", map[string]any{"run_id": "rev-b", "action": "cancel"}); res.IsError {
		t.Fatalf("cancel rev-b failed: %+v", res)
	}
	rs := f.st.ReviewScopes["wt:proj-a:"+f.repoA]
	if rs == nil || rs.Gen != f.st.TurnGen || rs.RunID != "rev-a" || len(rs.InFlightRunIDs) != 1 || !rs.InFlightRunIDs["rev-a"] {
		t.Fatalf("cancelling rev-b corrupted remaining rev-a scope: %+v", rs)
	}
}

// Finding 12: resolveReviewScopeKey skips Rule (b) fail-closed on ListRuns or non-cancelled GetRun errors.
func TestResolveReviewScopeKeyFailClosedOnControllerErrors(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 3}
	})
	orig := f.sid
	pid := "proj-a"
	integWT := f.mkManagedWT("proj-a", "integ-shared")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-r1", OriginSessionID: &orig, Title: "R1", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "n1", Kind: "agent", ProjectID: &pid, RepoPath: integWT, Status: "done"}},
	}, "proj-a")
	f.fc.putRun(mcp.FlowRunInfo{
		ID: "flow-r2", OriginSessionID: &orig, Title: "R2", Status: "running",
		Nodes: []mcp.FlowNodeInfo{{ID: "n2", Kind: "agent", ProjectID: &pid, RepoPath: integWT, Status: "done"}},
	}, "proj-a")

	// 1. If GetRun fails for flow-r2 (non-cancelled), Rule (b) must NOT erroneously collapse
	// integWT onto flow-r1 — it must fall back safely to wt:proj-a:<integWT>.
	f.fc.getRunErrID = "flow-r2"
	f.fc.getRunErr = errors.New("simulated get_run failure")
	info1 := decodeSwarmRunInfo(t, f.startSwarm("rev-err-get", "review", "review", "done", findingsReviewDigest(1), map[string]any{
		"worktree_path": integWT,
	}))
	if info1.ReviewRoundStatus == nil || info1.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+integWT {
		t.Fatalf("GetRun error should skip Rule (b) and fall back to wt scope, got %+v", info1.ReviewRoundStatus)
	}
	f.fc.getRunErr = nil
	f.fc.getRunErrID = ""

	// 2. If ListRuns fails (even with a cached FlowScope), Rule (b) must also be skipped fail-closed.
	f.st.FlowScopes["flow-r1"] = &mcp.FlowScopeState{
		RunID: "flow-r1", ProjectID: "proj-a", RepoPaths: map[string]bool{integWT: true},
	}
	f.fc.listRunsErr = errors.New("simulated list_runs failure")
	info2 := decodeSwarmRunInfo(t, f.startSwarm("rev-err-list", "review", "review", "done", findingsReviewDigest(1), map[string]any{
		"worktree_path": integWT,
	}))
	if info2.ReviewRoundStatus == nil || info2.ReviewRoundStatus.ScopeKey != "wt:proj-a:"+integWT {
		t.Fatalf("ListRuns error should skip Rule (b) and fall back to wt scope, got %+v", info2.ReviewRoundStatus)
	}
}

// R2 Finding 1: carried-forward PlanScopeState must NEVER lock out new plan/explore swarms
// in subsequent turns (both ask_plan turn 2+ and act turn 2 after unconsumed explore/plan),
// while still enforcing Clean/max-rounds within the same TurnGen and counting active InFlightRunIDs.
func TestR2CarriedPlanScopeDoesNotLockOutSubsequentTurns(t *testing.T) {
	t.Run("ask_plan_turn2_not_locked_out_and_still_carries_to_act", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "ask_plan", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		info1 := decodeSwarmRunInfo(t, f.startSwarm("ask-t1", "plan", "plan", "done", cleanReviewDigest(), nil))
		if info1.ReviewRoundStatus == nil || info1.ReviewRoundStatus.RoundCompleted != 1 {
			t.Fatalf("turn 1 plan status = %+v, want RoundCompleted=1", info1.ReviewRoundStatus)
		}
		// Same turn: early-stop still enforced.
		if res := f.startSwarm("ask-t1-dup", "plan", "plan", "done", cleanReviewDigest(), nil); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "early stop") {
			t.Fatalf("same-turn 2nd plan must still early-stop: %+v", res)
		}
		// Advance to turn 2 still in ask_plan: MUST NOT be locked out!
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "ask_plan") {
			t.Fatal("AdvanceTurnWithMode(2, ask_plan) failed")
		}
		info2 := decodeSwarmRunInfo(t, f.startSwarm("ask-t2", "plan", "plan", "done", cleanReviewDigest(), nil))
		if info2.ReviewRoundStatus == nil || info2.ReviewRoundStatus.RoundCompleted != 1 {
			t.Fatalf("turn 2 ask_plan fresh cycle status = %+v, want RoundCompleted=1", info2.ReviewRoundStatus)
		}
		if ps := f.st.PlanScopes["plan:proj-a"]; ps == nil || ps.LastRunGen != 2 || !ps.FromAskPlan {
			t.Fatalf("turn 2 PlanScopeState = %+v, want LastRunGen=2 FromAskPlan=true", ps)
		}
		// Turn 3 switch to act: carried credit still unlocks ace_flow_create with 0 new swarms!
		f.srv.UpdateSessionPolicy(f.sid, func(p *policy.SessionContext) { p.Mode = "act" })
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3, act) failed")
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Carried from ask_plan turn 2",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
		}); res.IsError || f.fc.createCalls.Load() != 1 {
			t.Fatalf("carried ask_plan credit failed to unlock flow: calls=%d res=%+v", f.fc.createCalls.Load(), res)
		}
	})

	t.Run("act_unconsumed_explore_turn1_allows_fresh_plan_turn2_while_counting_inflight", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		decodeSwarmRunInfo(t, f.startSwarm("act-exp-1", "explore", "explore", "done", cleanReviewDigest(), nil))
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2, act) failed")
		}
		// Turn 2 fresh plan MUST NOT be locked out by turn 1's carried clean explore.
		info2 := decodeSwarmRunInfo(t, f.startSwarm("act-plan-2", "plan", "plan", "done", cleanReviewDigest(), nil))
		if info2.ReviewRoundStatus == nil || info2.ReviewRoundStatus.RoundCompleted != 1 {
			t.Fatalf("turn 2 fresh plan status = %+v, want RoundCompleted=1", info2.ReviewRoundStatus)
		}
		if ps := f.st.PlanScopes["plan:proj-a"]; ps == nil || ps.CarriedOnce || ps.LastRunGen != 2 {
			t.Fatalf("turn 2 fresh plan must reset CarriedOnce and set LastRunGen=2: %+v", ps)
		}

		// Active InFlightRunIDs from a prior turn MUST still cap new starts in the next turn.
		f2 := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f2.startSwarm("act-if-1", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start act-if-1 failed: %+v", res)
		}
		if !f2.srv.AdvanceTurnWithMode(f2.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2, act) failed")
		}
		if res := f2.startSwarm("act-if-2", "plan", "plan", "done", cleanReviewDigest(), nil); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "1/1") {
			t.Fatalf("active in-flight run from turn 1 must still cap turn 2 start: %+v", res)
		}
		if f2.sc.startCalls.Load() != 1 {
			t.Fatalf("capped start leaked StartRun calls: %d, want 1", f2.sc.startCalls.Load())
		}
	})
}

// R2 Findings 2 & 6: Flow consumption must NEVER drop active InFlightRunIDs or prematurely
// burn wait=false review runs, AND pre-consume wait=false plan swarms completing later via
// ace_swarm_wait must release+burn WITHOUT resurrecting Consumed=false.
func TestR2InFlightRetentionAndNonResurrectingConsumedSwarms(t *testing.T) {
	t.Run("plan_inflight_retained_and_wait_never_resurrects_consumed_plan", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("plan-if-1", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start plan-if-1 failed: %+v", res)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow 1",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl 1"}},
		}); res.IsError {
			t.Fatalf("Flow 1 create failed: %+v", res)
		}
		ps := f.st.PlanScopes["plan:proj-a"]
		if ps == nil || !ps.Consumed || !ps.InFlightRunIDs["plan-if-1"] || !ps.ConsumedRunIDs["plan-if-1"] {
			t.Fatalf("consumed in-flight plan must retain InFlightRunIDs & ConsumedRunIDs: %+v", ps)
		}
		// While plan-if-1 is still in-flight, plan_rounds=1 blocks a concurrent 2nd start!
		if res := f.startSwarm("plan-if-2", "plan", "plan", "running", nil, nil); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "1/1") {
			t.Fatalf("concurrent plan start while consumed run is still in-flight must be capped: %+v", res)
		}
		// When plan-if-1 finishes via ace_swarm_wait: releases InFlightRunIDs, burns runID,
		// and does NOT resurrect ps.Consumed=false (2nd ace_flow_create stays BLOCKED!).
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "plan-if-1", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
			Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "plan-if-1", "timeout_sec": 5}); res.IsError {
			t.Fatalf("ace_swarm_wait(plan-if-1) failed: %+v", res)
		}
		if ps.InFlightRunIDs["plan-if-1"] || ps.ConsumedRunIDs["plan-if-1"] || !ps.Consumed || !f.st.CreditedSwarmRunIDs["plan-if-1"] {
			t.Fatalf("post-wait plan-if-1 state mismatch: ps=%+v credited=%v", ps, f.st.CreditedSwarmRunIDs)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow 2 blocked",
			"nodes": []map[string]any{{"id": "n2", "kind": "agent", "title": "N2", "prompt_spec": "impl 2"}},
		}); !res.IsError || f.fc.createCalls.Load() != 1 {
			t.Fatalf("pre-consume wait=false completion must NOT resurrect consumed plan: calls=%d res=%+v", f.fc.createCalls.Load(), res)
		}
		// Now that plan-if-1 is released, a BRAND-NEW plan swarm starts cleanly and unlocks Flow 2!
		if res := f.startSwarm("plan-fresh-3", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
			t.Fatalf("fresh post-wait plan swarm failed: %+v", res)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow 2 ok",
			"nodes": []map[string]any{{"id": "n2b", "kind": "agent", "title": "N2b", "prompt_spec": "impl 2b"}},
		}); res.IsError || f.fc.createCalls.Load() != 2 {
			t.Fatalf("Flow 2 after brand-new plan failed: calls=%d res=%+v", f.fc.createCalls.Load(), res)
		}
	})

	t.Run("review_inflight_retained_and_wait_counts_rounds_clean_without_recredit", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1}
		})
		if res := f.startSwarm("plan-r", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
			t.Fatalf("plan failed: %+v", res)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow R",
			"nodes": []map[string]any{{"id": "impl", "kind": "agent", "title": "Impl", "prompt_spec": "impl"}},
		}); res.IsError {
			t.Fatalf("create failed: %+v", res)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2) failed")
		}
		if res := f.startSwarm("rev-if-1", "review", "review", "running", nil, nil); res.IsError {
			t.Fatalf("start rev-if-1 failed: %+v", res)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
			"run_id": "flow-run-1",
			"nodes":  []map[string]any{{"id": "fix1", "kind": "agent", "title": "Fix", "prompt_spec": "fix"}},
		}); res.IsError {
			t.Fatalf("add_nodes failed: %+v", res)
		}
		rs := f.st.ReviewScopes["wt:proj-a:"+f.repoA]
		if rs == nil || !rs.Consumed || !rs.InFlightRunIDs["rev-if-1"] || f.st.CreditedSwarmRunIDs["rev-if-1"] {
			t.Fatalf("consumed in-flight review must stay in InFlightRunIDs unburned: rs=%+v scopes=%v credited=%v", rs, f.st.ReviewScopes, f.st.CreditedSwarmRunIDs)
		}
		// Concurrent 2nd review while rev-if-1 is still in-flight must be blocked by impl_rounds=1.
		if res := f.startSwarm("rev-if-2", "review", "review", "running", nil, nil); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "1/1") {
			t.Fatalf("concurrent review while consumed review is in-flight must be capped: %+v", res)
		}
		// Completing rev-if-1 via ace_swarm_wait counts RoundsCompleted++ and Clean, releases
		// InFlightRunIDs, burns rev-if-1, and keeps Consumed=true so it cannot carry to turn 3.
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "rev-if-1", OriginSessionID: &orig, Kind: "review", Preset: "review",
			Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
		}
		wInfo := decodeSwarmRunInfo(t, callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "rev-if-1", "timeout_sec": 5}))
		if wInfo.ReviewRoundStatus == nil || wInfo.ReviewRoundStatus.RoundCompleted != 1 || wInfo.ReviewRoundStatus.StopReason != "zero_actionable_findings" {
			t.Fatalf("wait on consumed review must still count round & clean: %+v", wInfo.ReviewRoundStatus)
		}
		if rs.RoundsCompleted != 1 || !rs.Clean || !rs.Consumed || rs.InFlightRunIDs["rev-if-1"] || !f.st.CreditedSwarmRunIDs["rev-if-1"] {
			t.Fatalf("post-wait review state mismatch: rs=%+v credited=%v", rs, f.st.CreditedSwarmRunIDs)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3) failed")
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
			"run_id": "flow-run-1",
			"nodes":  []map[string]any{{"id": "fix2", "kind": "agent", "title": "Fix2", "prompt_spec": "fix2"}},
		}); !res.IsError || f.fc.addNodesCalls.Load() != 1 {
			t.Fatalf("consumed review must NOT carry into turn 3: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
		}
	})
}

// R2 Finding 3: planSwarmExemptAllowed must verify each canonical target_paths entry stays
// inside the target node's own worktree boundary (both pathHasDirPrefix and CheckPathAccess).
func TestR2PlanSwarmExemptWorktreeBoundaryEnforced(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 4, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	fileA := filepath.Join(f.repoA, "a.go")
	fileB := filepath.Join(f.repoB, "b.go")
	for _, p := range []string{fileA, fileB} {
		if err := os.WriteFile(p, []byte("package demo\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	if res := f.startSwarm("plan-a", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a"}); res.IsError {
		t.Fatalf("plan-a failed: %+v", res)
	}
	if res := f.startSwarm("plan-b", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b"}); res.IsError {
		t.Fatalf("plan-b failed: %+v", res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Multi-project flow",
		"nodes": []map[string]any{
			{"id": "na", "kind": "agent", "project_id": "proj-a", "title": "A", "prompt_spec": "a", "target_paths": []string{"a.go"}},
			{"id": "nb", "kind": "agent", "project_id": "proj-b", "title": "B", "prompt_spec": "b", "target_paths": []string{"b.go"}},
		},
	}); res.IsError {
		t.Fatalf("multi-project create failed: %+v", res)
	}
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2) failed")
	}

	// Cross-project absolute path and ../ traversal to repoB/b.go while targeting proj-a MUST FAIL!
	for _, tc := range []struct {
		name   string
		target string
	}{
		{"abs_other_project", fileB},
		{"rel_traversal_other_project", "../repo-b/b.go"},
	} {
		res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
			"run_id": "flow-run-1",
			"nodes": []map[string]any{{
				"id":           "fix-cross-" + tc.name,
				"kind":         "agent",
				"project_id":   "proj-a",
				"title":        "Cross-project escape",
				"prompt_spec":  "fix",
				"target_paths": []string{tc.target},
			}},
		})
		if !res.IsError || f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("%s must NOT bypass plan gate for proj-a: calls=%d res=%+v", tc.name, f.fc.addNodesCalls.Load(), res)
		}
	}

	// Positive controls: in-boundary active target on proj-a AND on proj-b both succeed.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes": []map[string]any{{
			"id": "fix-a", "kind": "agent", "project_id": "proj-a", "title": "Fix A", "prompt_spec": "fix a", "target_paths": []string{"a.go"},
		}},
	}); res.IsError || f.fc.addNodesCalls.Load() != 1 {
		t.Fatalf("in-boundary exempt follow-up on proj-a failed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes": []map[string]any{{
			"id": "fix-b", "kind": "agent", "project_id": "proj-b", "title": "Fix B", "prompt_spec": "fix b", "target_paths": []string{"b.go"},
		}},
	}); res.IsError || f.fc.addNodesCalls.Load() != 2 {
		t.Fatalf("in-boundary exempt follow-up on proj-b failed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
	}
}

// R2 Finding 4: worktree_path and repo_path policy checks must be strictly bound to the
// target project_id's own root and managed worktrees (LinkedProjectPaths = nil).
func TestR2ProjectScopedWorktreeAndRepoPathBinding(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
	})
	wtA := f.mkManagedWT("proj-a", "wt-a")
	wtB := f.mkManagedWT("proj-b", "wt-b")

	// Negative swarm starts: proj-a paired with repoB/wtB, omitted primary paired with repoB, proj-b paired with repoA/wtA.
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"primary_a_with_repo_b", map[string]any{"primary_project_id": "proj-a", "worktree_path": f.repoB}},
		{"omitted_primary_with_repo_b", map[string]any{"worktree_path": f.repoB}},
		{"primary_a_with_wt_b", map[string]any{"primary_project_id": "proj-a", "worktree_path": wtB}},
		{"primary_b_with_repo_a", map[string]any{"primary_project_id": "proj-b", "worktree_path": f.repoA}},
		{"primary_b_with_wt_a", map[string]any{"primary_project_id": "proj-b", "worktree_path": wtA}},
	} {
		res := f.startSwarm("bad-"+tc.name, "plan", "plan", "done", cleanReviewDigest(), tc.extra)
		if !res.IsError || !strings.Contains(res.Content[0].Text, "worktree_path denied by policy") {
			t.Fatalf("%s must be denied fail-closed: %+v", tc.name, res)
		}
	}
	if f.sc.startCalls.Load() != 0 || len(f.st.PlanScopes) != 0 {
		t.Fatalf("rejected cross-project worktree_path leaked side effects: calls=%d scopes=%v", f.sc.startCalls.Load(), f.st.PlanScopes)
	}

	// Positive swarm starts: matching managed worktrees for proj-a and proj-b both succeed.
	if res := f.startSwarm("ok-wt-a", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-a", "worktree_path": wtA}); res.IsError {
		t.Fatalf("proj-a with own managed wtA failed: %+v", res)
	}
	if res := f.startSwarm("ok-wt-b", "plan", "plan", "done", cleanReviewDigest(), map[string]any{"primary_project_id": "proj-b", "worktree_path": wtB}); res.IsError {
		t.Fatalf("proj-b with own managed wtB failed: %+v", res)
	}

	// Negative flow create: project_id mismatch with repo_path rejected with 0 CreateAndStart calls.
	for _, tc := range []struct {
		name string
		pid  string
		rp   string
	}{
		{"create_proj_a_repo_b", "proj-a", f.repoB},
		{"create_proj_a_wt_b", "proj-a", wtB},
		{"create_proj_b_repo_a", "proj-b", f.repoA},
		{"create_proj_b_wt_a", "proj-b", wtA},
	} {
		res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": tc.name,
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "project_id": tc.pid, "repo_path": tc.rp, "title": "N", "prompt_spec": "impl"}},
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, "repo_path denied by policy") {
			t.Fatalf("%s must be denied fail-closed: %+v", tc.name, res)
		}
	}
	if f.fc.createCalls.Load() != 0 {
		t.Fatalf("rejected cross-project repo_path leaked CreateAndStart calls: %d", f.fc.createCalls.Load())
	}

	// Positive flow create on own managed worktree succeeds, then cross-project add_nodes repo_path fails closed.
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Legit WT A",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "project_id": "proj-a", "repo_path": wtA, "title": "N", "prompt_spec": "impl"}},
	}); res.IsError || f.fc.createCalls.Load() != 1 {
		t.Fatalf("legit proj-a + wtA create failed: calls=%d res=%+v", f.fc.createCalls.Load(), res)
	}
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes":  []map[string]any{{"id": "n2", "kind": "agent", "project_id": "proj-a", "repo_path": wtB, "title": "Bad", "prompt_spec": "impl"}},
	}); !res.IsError || !strings.Contains(res.Content[0].Text, "repo_path denied by policy") || f.fc.addNodesCalls.Load() != 0 {
		t.Fatalf("cross-project repo_path on add_nodes must fail closed: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
	}
}

// R2 Finding 7: ResetSessionAfterRewind must burn ALL in-flight/bound run IDs and guard
// concurrent StartRun calls with RewindEpoch so zero credit leaks across a rewind.
func TestR2RewindBurnsInFlightAndGuardsConcurrentStartRun(t *testing.T) {
	t.Run("rewind_burns_all_inflight_plan_and_review_runs", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("pre-rw-plan", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start pre-rw-plan failed: %+v", res)
		}
		if res := f.startSwarm("pre-rw-rev", "review", "review", "running", nil, nil); res.IsError {
			t.Fatalf("start pre-rw-rev failed: %+v", res)
		}
		if !f.srv.ResetSessionAfterRewind(f.sid, 1) {
			t.Fatal("ResetSessionAfterRewind failed")
		}
		if !f.st.CreditedSwarmRunIDs["pre-rw-plan"] || !f.st.CreditedSwarmRunIDs["pre-rw-rev"] {
			t.Fatalf("rewind must burn all pre-rewind in-flight runs: %v", f.st.CreditedSwarmRunIDs)
		}
		orig := f.sid
		for _, tc := range []struct{ id, kind, preset string }{
			{"pre-rw-plan", "plan", "plan"},
			{"pre-rw-rev", "review", "review"},
		} {
			f.sc.waitResp = &mcp.SwarmRunInfo{
				ID: tc.id, OriginSessionID: &orig, Kind: tc.kind, Preset: tc.preset,
				Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
			}
			if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": tc.id, "timeout_sec": 5}); res.IsError {
				t.Fatalf("wait(%s) failed: %+v", tc.id, res)
			}
		}
		if len(f.st.PlanScopes) != 0 || len(f.st.ReviewScopes) != 0 {
			t.Fatalf("post-rewind waits leaked scopes: plan=%v review=%v", f.st.PlanScopes, f.st.ReviewScopes)
		}
	})

	t.Run("concurrent_start_run_racing_rewind_is_burned_and_grants_zero_credit", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		entered := make(chan struct{})
		release := make(chan struct{})
		orig := f.sid
		f.sc.onStart = func(_ mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
			close(entered)
			<-release
			return mcp.SwarmRunInfo{
				ID: "race-rw-plan", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
				Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
			}, nil
		}
		done := make(chan mcp.CallToolResult, 1)
		go func() {
			done <- callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_start", map[string]any{
				"goal": "racing rewind", "preset": "plan", "wait": false,
			})
		}()
		<-entered
		if !f.srv.ResetSessionAfterRewind(f.sid, 1) {
			t.Fatal("ResetSessionAfterRewind failed")
		}
		close(release)
		res := <-done
		if res.IsError {
			t.Fatalf("racing StartRun returned error: %+v", res)
		}
		if !f.st.CreditedSwarmRunIDs["race-rw-plan"] || len(f.st.PlanScopes) != 0 {
			t.Fatalf("racing StartRun must be burned and leak 0 PlanScopes: scopes=%v credited=%v", f.st.PlanScopes, f.st.CreditedSwarmRunIDs)
		}
		if createRes := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Should be blocked",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
		}); !createRes.IsError || f.fc.createCalls.Load() != 0 {
			t.Fatalf("post-rewind flow create must stay blocked: calls=%d res=%+v", f.fc.createCalls.Load(), createRes)
		}
	})
}

// R2 Finding 8: PendingConsumeCount latch binds to the exact *PlanScopeState pointer and
// snapshots run IDs so rollback/commit across rewinds or turn advances never corrupts a
// new scope at the same map key and never drops pre-consume wait=false run IDs.
func TestR2PointerBoundPlanLatchAcrossRewindAndTurnAdvance(t *testing.T) {
	t.Run("rollback_and_commit_after_rewind_never_corrupt_new_scope", func(t *testing.T) {
		for _, returnErr := range []bool{true, false} {
			name := "commit"
			if returnErr {
				name = "rollback"
			}
			t.Run(name, func(t *testing.T) {
				f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
					return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
				})
				if res := f.startSwarm("plan-old", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
					t.Fatalf("plan-old failed: %+v", res)
				}
				oldPS := f.st.PlanScopes["plan:proj-a"]
				entered := make(chan struct{})
				release := make(chan struct{})
				f.fc.onCreate = func(req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
					close(entered)
					<-release
					if returnErr {
						return mcp.FlowRunInfo{}, errors.New("simulated create err")
					}
					orig := req.OriginSessionID
					return mcp.FlowRunInfo{ID: "stale-flow", OriginSessionID: &orig, Title: req.Title, Status: "running"}, nil
				}
				done := make(chan mcp.CallToolResult, 1)
				go func() {
					done <- callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
						"title": "Pre-rewind flow",
						"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
					})
				}()
				<-entered
				if !f.srv.ResetSessionAfterRewind(f.sid, 1) {
					t.Fatal("ResetSessionAfterRewind failed")
				}
				f.fc.onCreate = nil
				if res := f.startSwarm("plan-new", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
					t.Fatalf("plan-new failed: %+v", res)
				}
				newPS := f.st.PlanScopes["plan:proj-a"]
				if newPS == nil || newPS == oldPS {
					t.Fatalf("expected brand-new PlanScopeState pointer after rewind")
				}
				close(release)
				<-done
				if oldPS.PendingConsumeCount != 0 {
					t.Fatalf("old PlanScopeState latch not released: %d", oldPS.PendingConsumeCount)
				}
				if newPS.PendingConsumeCount != 0 || newPS.Consumed || newPS.RunID != "plan-new" {
					t.Fatalf("post-rewind PlanScopeState corrupted by pre-rewind %s: %+v", name, newPS)
				}
				if f.st.FlowScopes["stale-flow"] != nil {
					t.Fatalf("stale pre-rewind flow leaked into post-rewind FlowScopes: %+v", f.st.FlowScopes)
				}
				if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
					"title": "Post-rewind flow",
					"nodes": []map[string]any{{"id": "n2", "kind": "agent", "title": "N2", "prompt_spec": "impl 2"}},
				}); res.IsError {
					t.Fatalf("post-rewind ace_flow_create failed: %+v", res)
				}
			})
		}
	})

	t.Run("turn_advance_during_latched_create_still_marks_snapshotted_run_id", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("plan-latched", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start plan-latched failed: %+v", res)
		}
		entered := make(chan struct{})
		release := make(chan struct{})
		f.fc.onCreate = func(req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
			close(entered)
			<-release
			orig := req.OriginSessionID
			return mcp.FlowRunInfo{ID: "flow-latched", OriginSessionID: &orig, Title: req.Title, Status: "running"}, nil
		}
		done := make(chan mcp.CallToolResult, 1)
		go func() {
			done <- callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
				"title": "Latched flow",
				"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
			})
		}()
		<-entered
		// Advance turn twice so AdvanceTurnWithMode clears ps.RunID="" while keeping ps alive.
		f.srv.AdvanceTurnWithMode(f.sid, 2, "act")
		f.srv.AdvanceTurnWithMode(f.sid, 3, "act")
		close(release)
		if res := <-done; res.IsError {
			t.Fatalf("latched create failed: %+v", res)
		}
		ps := f.st.PlanScopes["plan:proj-a"]
		if ps == nil || ps.PendingConsumeCount != 0 || !ps.Consumed || !ps.ConsumedRunIDs["plan-latched"] {
			t.Fatalf("snapshotted runID not marked consumed across turn advance: %+v", ps)
		}
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "plan-latched", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
			Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "plan-latched", "timeout_sec": 5}); res.IsError {
			t.Fatalf("wait plan-latched failed: %+v", res)
		}
		f.fc.onCreate = nil
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Must stay blocked",
			"nodes": []map[string]any{{"id": "n2", "kind": "agent", "title": "N2", "prompt_spec": "impl 2"}},
		}); !res.IsError {
			t.Fatalf("wait on snapshotted consumed run must NOT resurrect plan credit: %+v", res)
		}
	})
}

// R2 Finding 9: recordFlowAddNodesSuccess invalidates ReviewScopes.Clean using POST-merge
// flow worktrees/repos so newly targeted worktrees also have stale Clean=true cleared.
func TestR2FlowAddNodesInvalidatesCleanOnPostMergePaths(t *testing.T) {
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 2}
	})
	wtNew := f.mkManagedWT("proj-a", "wt-new-target")
	wtOther := f.mkManagedWT("proj-a", "wt-unrelated")

	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
		"title": "Base flow",
		"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
	}); res.IsError {
		t.Fatalf("base create failed: %+v", res)
	}
	// Mark both wtNew and wtOther Clean=true via standalone worktree review swarms.
	if res := f.startSwarm("rev-new", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtNew}); res.IsError {
		t.Fatalf("rev-new failed: %+v", res)
	}
	if res := f.startSwarm("rev-other", "review", "review", "done", cleanReviewDigest(), map[string]any{"worktree_path": wtOther}); res.IsError {
		t.Fatalf("rev-other failed: %+v", res)
	}
	if !f.st.ReviewScopes["wt:proj-a:"+wtNew].Clean || !f.st.ReviewScopes["wt:proj-a:"+wtOther].Clean {
		t.Fatalf("precondition: both review scopes must start Clean=true")
	}
	// Add an agent node targeting wtNew: wtNew's Clean MUST become false, while wtOther stays Clean=true!
	if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
		"run_id": "flow-run-1",
		"nodes":  []map[string]any{{"id": "n2", "kind": "agent", "project_id": "proj-a", "repo_path": wtNew, "title": "Edit wtNew", "prompt_spec": "edit"}},
	}); res.IsError {
		t.Fatalf("add_nodes targeting wtNew failed: %+v", res)
	}
	if f.st.ReviewScopes["wt:proj-a:"+wtNew].Clean {
		t.Fatalf("post-merge newly targeted worktree review scope must have Clean invalidated")
	}
	if !f.st.ReviewScopes["wt:proj-a:"+wtOther].Clean {
		t.Fatalf("unrelated worktree review scope must retain Clean=true")
	}
}

// R2 Finding 10: applySwarmCreditLocked PlanRounds==0 terminal branch clears InFlightRunIDs
// so toggling plan_rounds 1 -> 0 -> 1 never leaks an in-flight slot.
func TestR2DynamicTogglePlanRoundsZeroClearsInFlightSlot(t *testing.T) {
	var planRounds atomic.Int32
	planRounds.Store(1)
	f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
		return config.SwarmReviewPolicy{PlanRounds: int(planRounds.Load()), ImplRounds: 2}
	})
	if res := f.startSwarm("plan-dyn-1", "plan", "plan", "running", nil, nil); res.IsError {
		t.Fatalf("start plan-dyn-1 failed: %+v", res)
	}
	if ps := f.st.PlanScopes["plan:proj-a"]; ps == nil || !ps.InFlightRunIDs["plan-dyn-1"] {
		t.Fatalf("precondition: plan-dyn-1 must be in-flight: %+v", ps)
	}
	planRounds.Store(0)
	orig := f.sid
	f.sc.waitResp = &mcp.SwarmRunInfo{
		ID: "plan-dyn-1", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
		Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
	}
	wInfo := decodeSwarmRunInfo(t, callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "plan-dyn-1", "timeout_sec": 5}))
	if wInfo.ReviewRoundStatus == nil || wInfo.ReviewRoundStatus.StopReason != "disabled" {
		t.Fatalf("expected disabled status on plan_rounds=0 wait: %+v", wInfo.ReviewRoundStatus)
	}
	if ps := f.st.PlanScopes["plan:proj-a"]; ps != nil && len(ps.InFlightRunIDs) != 0 {
		t.Fatalf("plan_rounds=0 terminal wait leaked InFlightRunIDs: %+v", ps.InFlightRunIDs)
	}
	// Toggle back to 1: a fresh plan swarm must succeed (0 leaked slots).
	planRounds.Store(1)
	if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
		t.Fatal("AdvanceTurnWithMode(2) failed")
	}
	if res := f.startSwarm("plan-dyn-2", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
		t.Fatalf("fresh plan after dynamic toggle 1->0->1 must succeed: %+v", res)
	}
}

// R2 Finding 11: applySwarmCreditLocked from ace_swarm_wait must preserve CarriedOnce
// (and keep FromAskPlan=false when already carried into act), preventing a 2-hop bypass.
func TestR2SwarmWaitPreservesCarriedOnceNoTwoHopBypass(t *testing.T) {
	t.Run("plan_act_carry_then_wait_cannot_hop_twice", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("plan-cw-1", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start plan-cw-1 failed: %+v", res)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2) failed")
		}
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "plan-cw-1", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
			Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "plan-cw-1", "timeout_sec": 5}); res.IsError {
			t.Fatalf("wait plan-cw-1 failed: %+v", res)
		}
		if ps := f.st.PlanScopes["plan:proj-a"]; ps == nil || !ps.CarriedOnce {
			t.Fatalf("ace_swarm_wait must preserve CarriedOnce=true: %+v", ps)
		}
		// Advance to turn 3: carried credit MUST expire (no 2-hop carry!).
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3) failed")
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Blocked 2-hop",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
		}); !res.IsError || f.fc.createCalls.Load() != 0 {
			t.Fatalf("wait-promoted carried plan must NOT hop a 2nd turn: calls=%d res=%+v", f.fc.createCalls.Load(), res)
		}
	})

	t.Run("ask_plan_carry_to_act_then_wait_cannot_hop_twice", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "ask_plan", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("plan-ask-cw", "plan", "plan", "running", nil, nil); res.IsError {
			t.Fatalf("start plan-ask-cw failed: %+v", res)
		}
		f.srv.UpdateSessionPolicy(f.sid, func(p *policy.SessionContext) { p.Mode = "act" })
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2, act) failed")
		}
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "plan-ask-cw", OriginSessionID: &orig, Kind: "plan", Preset: "plan",
			Status: "done", Digest: cleanReviewDigest(), Members: []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "plan-ask-cw", "timeout_sec": 5}); res.IsError {
			t.Fatalf("wait plan-ask-cw failed: %+v", res)
		}
		if ps := f.st.PlanScopes["plan:proj-a"]; ps == nil || !ps.CarriedOnce || ps.FromAskPlan {
			t.Fatalf("wait after ask_plan->act must preserve CarriedOnce=true & FromAskPlan=false: %+v", ps)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3, act) failed")
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Blocked 2-hop ask_plan",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
		}); !res.IsError || f.fc.createCalls.Load() != 0 {
			t.Fatalf("wait-promoted ask_plan->act credit must NOT hop into turn 3: calls=%d res=%+v", f.fc.createCalls.Load(), res)
		}
	})

	t.Run("review_carry_then_wait_cannot_hop_twice", func(t *testing.T) {
		f := newScopedSwarmFixture(t, "act", 0, func(_, _ string) config.SwarmReviewPolicy {
			return config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		})
		if res := f.startSwarm("plan-base", "plan", "plan", "done", cleanReviewDigest(), nil); res.IsError {
			t.Fatalf("plan-base failed: %+v", res)
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_create", map[string]any{
			"title": "Flow Rev",
			"nodes": []map[string]any{{"id": "n1", "kind": "agent", "title": "N1", "prompt_spec": "impl"}},
		}); res.IsError {
			t.Fatalf("create failed: %+v", res)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 2, "act") {
			t.Fatal("AdvanceTurnWithMode(2) failed")
		}
		if res := f.startSwarm("rev-cw-1", "review", "review", "running", nil, nil); res.IsError {
			t.Fatalf("start rev-cw-1 failed: %+v", res)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 3, "act") {
			t.Fatal("AdvanceTurnWithMode(3) failed")
		}
		orig := f.sid
		f.sc.waitResp = &mcp.SwarmRunInfo{
			ID: "rev-cw-1", OriginSessionID: &orig, Kind: "review", Preset: "review",
			Status: "done", Digest: findingsReviewDigest(1), Members: []mcp.SwarmMemberInfo{},
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_swarm_wait", map[string]any{"run_id": "rev-cw-1", "timeout_sec": 5}); res.IsError {
			t.Fatalf("wait rev-cw-1 failed: %+v", res)
		}
		if rs := f.st.ReviewScopes["wt:proj-a:"+f.repoA]; rs == nil || !rs.CarriedOnce {
			t.Fatalf("ace_swarm_wait must preserve review CarriedOnce=true: rs=%+v scopes=%v", rs, f.st.ReviewScopes)
		}
		if !f.srv.AdvanceTurnWithMode(f.sid, 4, "act") {
			t.Fatal("AdvanceTurnWithMode(4) failed")
		}
		if res := callMCPToolRPC(t, f.srv, f.sid, "ace_flow_add_nodes", map[string]any{
			"run_id": "flow-run-1",
			"nodes":  []map[string]any{{"id": "fix1", "kind": "agent", "title": "Fix", "prompt_spec": "fix"}},
		}); !res.IsError || f.fc.addNodesCalls.Load() != 0 {
			t.Fatalf("wait-promoted carried review must NOT hop into turn 4: calls=%d res=%+v", f.fc.addNodesCalls.Load(), res)
		}
	})
}
