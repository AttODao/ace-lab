package acp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

func TestSwarmReviewPolicyBaseOrchestrationInstructions(t *testing.T) {
	a := BaseOrchestrationInstructions(3)
	if a != BaseOrchestrationInstructions(3) {
		t.Fatal("BaseOrchestrationInstructions must be deterministic")
	}
	for _, want := range []string{
		"<swarm-review-policy>",
		"0 = skip",
		"N = up to N rounds",
		"unlimited = repeat until 0 actionable findings remain",
		"always stop early once 0 actionable findings remain",
		"independently per task/project/worktree scope",
		"within each scope",
	} {
		if !strings.Contains(a, want) {
			t.Fatalf("BaseOrchestrationInstructions(3) missing %q:\n%s", want, a)
		}
	}
	zero := BaseOrchestrationInstructions(0)
	if !strings.Contains(zero, "<swarm-review-policy>") || !strings.Contains(zero, "independently per task/project/worktree scope") {
		t.Fatalf("BaseOrchestrationInstructions(0) missing per-scope swarm review policy guidance:\n%s", zero)
	}
}

func TestSwarmReviewPolicyDynamicTailRendering(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	runCase := func(t *testing.T, sid string, mutate func(*config.ModelBehaviorProfile), ephemeral bool, pol *config.SwarmReviewPolicy) TurnResult {
		t.Helper()
		if !ephemeral {
			seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		}
		prof := defaultProfile()
		if mutate != nil {
			mutate(&prof)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Ephemeral:    ephemeral,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:         sid,
			TurnSeq:           1,
			UserPrompt:        "hello",
			SwarmReviewPolicy: pol,
		})
		if err != nil {
			t.Fatalf("RunTurn %s: %v", sid, err)
		}
		return res
	}

	t.Run("zero_and_finite_rounds", func(t *testing.T) {
		res := runCase(t, "s-swarm-pol-zero", nil, false, &config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 2})
		want := "<swarm-review-policy>plan_rounds=0 | impl_rounds=2 (stop early when 0 actionable findings remain)</swarm-review-policy>"
		if !strings.Contains(res.PromptSent, want) {
			t.Fatalf("prompt missing %q:\n%s", want, res.PromptSent)
		}
		res2 := runCase(t, "s-swarm-pol-finite", nil, false, &config.SwarmReviewPolicy{PlanRounds: 3, ImplRounds: 1})
		want2 := "<swarm-review-policy>plan_rounds=3 | impl_rounds=1 (stop early when 0 actionable findings remain)</swarm-review-policy>"
		if !strings.Contains(res2.PromptSent, want2) {
			t.Fatalf("prompt missing %q:\n%s", want2, res2.PromptSent)
		}
	})

	t.Run("unlimited_rounds", func(t *testing.T) {
		res := runCase(t, "s-swarm-pol-unlimited", nil, false, &config.SwarmReviewPolicy{
			PlanRounds: config.SwarmReviewRoundsUnlimited,
			ImplRounds: config.SwarmReviewRoundsUnlimited,
		})
		want := "<swarm-review-policy>plan_rounds=unlimited | impl_rounds=unlimited (stop early when 0 actionable findings remain)</swarm-review-policy>"
		if !strings.Contains(res.PromptSent, want) {
			t.Fatalf("prompt missing %q:\n%s", want, res.PromptSent)
		}
	})

	t.Run("nil_policy_omitted", func(t *testing.T) {
		res := runCase(t, "s-swarm-pol-nil", nil, false, nil)
		if strings.Contains(res.PromptSent, "<swarm-review-policy>") {
			t.Fatalf("nil policy must omit tail:\n%s", res.PromptSent)
		}
	})

	t.Run("non_orchestrator_omitted", func(t *testing.T) {
		res := runCase(t, "s-swarm-pol-minimal", func(p *config.ModelBehaviorProfile) {
			p.ToolPreset.Preset = "minimal"
		}, false, &config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 2})
		if strings.Contains(res.PromptSent, "<swarm-review-policy>") {
			t.Fatalf("non-orchestrator preset must omit tail:\n%s", res.PromptSent)
		}
	})

	t.Run("ephemeral_omitted", func(t *testing.T) {
		res := runCase(t, "s-swarm-pol-ephemeral", nil, true, &config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 2})
		if strings.Contains(res.PromptSent, "<swarm-review-policy>") {
			t.Fatalf("ephemeral session must omit tail:\n%s", res.PromptSent)
		}
	})

	t.Run("dynamic_tail_preserves_layer_a_prefix", func(t *testing.T) {
		const sid = "s-swarm-pol-prefix"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		prof := defaultProfile()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		t1, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:         sid,
			TurnSeq:           1,
			UserPrompt:        "turn 1",
			SwarmReviewPolicy: &config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 1},
		})
		if err != nil {
			t.Fatalf("Turn 1 failed: %v", err)
		}
		t2, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:         sid,
			TurnSeq:           2,
			UserPrompt:        "turn 2",
			SwarmReviewPolicy: &config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: config.SwarmReviewRoundsUnlimited},
		})
		if err != nil {
			t.Fatalf("Turn 2 failed: %v", err)
		}
		if t1.FrozenPrefixSHA256 == "" || t1.FrozenPrefixSHA256 != t2.FrozenPrefixSHA256 {
			t.Fatalf("dynamic tail changed Layer A frozen prefix: %q -> %q", t1.FrozenPrefixSHA256, t2.FrozenPrefixSHA256)
		}
		if !strings.Contains(t1.PromptSent, "<swarm-review-policy>plan_rounds=1 | impl_rounds=1") ||
			!strings.Contains(t2.PromptSent, "<swarm-review-policy>plan_rounds=0 | impl_rounds=unlimited") {
			t.Fatalf("per-turn tail not rendered dynamically:\nt1=%s\nt2=%s", t1.PromptSent, t2.PromptSent)
		}
	})

	runCaseWithLinked := func(t *testing.T, sid string, pol *config.SwarmReviewPolicy, linked []ProjectSwarmReviewPolicy) TurnResult {
		t.Helper()
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		prof := defaultProfile()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:                        sid,
			TurnSeq:                          1,
			UserPrompt:                       "hello",
			SwarmReviewPolicy:                pol,
			LinkedProjectSwarmReviewPolicies: linked,
		})
		if err != nil {
			t.Fatalf("RunTurn %s: %v", sid, err)
		}
		return res
	}

	t.Run("empty_or_identical_linked_policies_emit_legacy_line", func(t *testing.T) {
		base := &config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		want := "<swarm-review-policy>plan_rounds=1 | impl_rounds=2 (stop early when 0 actionable findings remain)</swarm-review-policy>"

		resEmpty := runCaseWithLinked(t, "s-swarm-pol-linked-empty", base, []ProjectSwarmReviewPolicy{})
		if !strings.Contains(resEmpty.PromptSent, want) {
			t.Fatalf("empty linked slice did not render exact legacy line %q:\n%s", want, resEmpty.PromptSent)
		}

		resIdentical := runCaseWithLinked(t, "s-swarm-pol-linked-same", base, []ProjectSwarmReviewPolicy{
			{ProjectID: "proj-a", Policy: *base},
			{ProjectID: "   ", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 0}},
			{ProjectID: "", Policy: config.SwarmReviewPolicy{PlanRounds: 4, ImplRounds: 5}},
		})
		if !strings.Contains(resIdentical.PromptSent, want) {
			t.Fatalf("identical/empty-id linked entries did not render exact legacy line %q:\n%s", want, resIdentical.PromptSent)
		}
		if strings.Contains(resIdentical.PromptSent, "per-scope overrides:") {
			t.Fatalf("identical/empty-id linked entries must not emit overrides:\n%s", resIdentical.PromptSent)
		}
	})

	t.Run("differing_linked_policies_sorted_and_deduplicated_deterministically", func(t *testing.T) {
		base := &config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		want := "<swarm-review-policy>plan_rounds=1 | impl_rounds=2 (stop early when 0 actionable findings remain); per-scope overrides: proj-a(plan=0,impl=3), proj-b(plan=unlimited,impl=1)</swarm-review-policy>"

		resOrder1 := runCaseWithLinked(t, "s-swarm-pol-linked-order1", base, []ProjectSwarmReviewPolicy{
			{ProjectID: " proj-b ", Policy: config.SwarmReviewPolicy{PlanRounds: config.SwarmReviewRoundsUnlimited, ImplRounds: 1}},
			{ProjectID: "proj-same", Policy: *base},
			{ProjectID: "proj-a", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 3}},
			{ProjectID: "proj-a", Policy: config.SwarmReviewPolicy{PlanRounds: 9, ImplRounds: 9}},
			{ProjectID: "   ", Policy: config.SwarmReviewPolicy{PlanRounds: 2, ImplRounds: 2}},
		})
		resOrder2 := runCaseWithLinked(t, "s-swarm-pol-linked-order2", base, []ProjectSwarmReviewPolicy{
			{ProjectID: "proj-a", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 3}},
			{ProjectID: "proj-b", Policy: config.SwarmReviewPolicy{PlanRounds: config.SwarmReviewRoundsUnlimited, ImplRounds: 1}},
			{ProjectID: "proj-same", Policy: *base},
		})
		if !strings.Contains(resOrder1.PromptSent, want) {
			t.Fatalf("order1 prompt missing %q:\n%s", want, resOrder1.PromptSent)
		}
		if !strings.Contains(resOrder2.PromptSent, want) {
			t.Fatalf("order2 prompt missing %q:\n%s", want, resOrder2.PromptSent)
		}
	})

	t.Run("nil_base_policy_with_linked_overrides_omitted", func(t *testing.T) {
		res := runCaseWithLinked(t, "s-swarm-pol-linked-nil-base", nil, []ProjectSwarmReviewPolicy{
			{ProjectID: "proj-a", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 3}},
		})
		if strings.Contains(res.PromptSent, "<swarm-review-policy>") {
			t.Fatalf("nil base policy must omit tail even with linked policies:\n%s", res.PromptSent)
		}
	})

	t.Run("linked_policy_changes_preserve_layer_a_prefix", func(t *testing.T) {
		const sid = "s-swarm-pol-linked-prefix"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		prof := defaultProfile()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		base := &config.SwarmReviewPolicy{PlanRounds: 1, ImplRounds: 2}
		t1, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:         sid,
			TurnSeq:           1,
			UserPrompt:        "turn 1",
			SwarmReviewPolicy: base,
			LinkedProjectSwarmReviewPolicies: []ProjectSwarmReviewPolicy{
				{ProjectID: "proj-a", Policy: config.SwarmReviewPolicy{PlanRounds: 0, ImplRounds: 3}},
			},
		})
		if err != nil {
			t.Fatalf("Turn 1 failed: %v", err)
		}
		t2, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:         sid,
			TurnSeq:           2,
			UserPrompt:        "turn 2",
			SwarmReviewPolicy: base,
			LinkedProjectSwarmReviewPolicies: []ProjectSwarmReviewPolicy{
				{ProjectID: "proj-b", Policy: config.SwarmReviewPolicy{PlanRounds: config.SwarmReviewRoundsUnlimited, ImplRounds: 0}},
			},
		})
		if err != nil {
			t.Fatalf("Turn 2 failed: %v", err)
		}
		if t1.FrozenPrefixSHA256 == "" || t1.FrozenPrefixSHA256 != t2.FrozenPrefixSHA256 {
			t.Fatalf("linked policy dynamic tail changed Layer A frozen prefix: %q -> %q", t1.FrozenPrefixSHA256, t2.FrozenPrefixSHA256)
		}
		want1 := "<swarm-review-policy>plan_rounds=1 | impl_rounds=2 (stop early when 0 actionable findings remain); per-scope overrides: proj-a(plan=0,impl=3)</swarm-review-policy>"
		want2 := "<swarm-review-policy>plan_rounds=1 | impl_rounds=2 (stop early when 0 actionable findings remain); per-scope overrides: proj-b(plan=unlimited,impl=0)</swarm-review-policy>"
		if !strings.Contains(t1.PromptSent, want1) || !strings.Contains(t2.PromptSent, want2) {
			t.Fatalf("linked policy dynamic tail not updated per turn:\nt1=%s\nt2=%s", t1.PromptSent, t2.PromptSent)
		}
	})
}
