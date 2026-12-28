package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestRecoverInterruptedSessionsResetsRunningAndWaitingExecAndClearsLease(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	seed := func(id, state, lease string) {
		t.Helper()
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                id,
			Title:             id,
			Source:            "web",
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      tmp,
			RoleID:            "implementer",
			EngineID:          "eng",
			ModelID:           "mod",
			BehaviorProfileID: "default",
			AttentionState:    state,
			UpdatedAt:         100,
		}); err != nil {
			t.Fatalf("InsertSession(%s): %v", id, err)
		}
		if lease != "" {
			if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET execution_lease_id = ? WHERE id = ?;`, lease, id); err != nil {
				t.Fatalf("set lease(%s): %v", id, err)
			}
		}
	}
	seed("s-run", "running", "lease-1")
	seed("s-wait", "waiting_exec", "lease-2")
	seed("s-blocked", "blocked", "")
	seed("s-archived", "archived", "")

	if err := recoverInterruptedSessions(ctx, store, 500); err != nil {
		t.Fatalf("recoverInterruptedSessions: %v", err)
	}

	check := func(id, wantState string, wantLeaseValid bool) {
		t.Helper()
		var st string
		var lease sql.NullString
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, execution_lease_id FROM sessions WHERE id = ?;`, id).Scan(&st, &lease); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if st != wantState || lease.Valid != wantLeaseValid {
			t.Fatalf("session %s = (state=%q, leaseValid=%v), want (%q, %v)", id, st, lease.Valid, wantState, wantLeaseValid)
		}
	}
	check("s-run", "idle", false)
	check("s-wait", "idle", false)
	check("s-blocked", "blocked", false)
	check("s-archived", "archived", false)
}

func makeTestAdapterBundle(tmpDir, knowledgeDir string) config.Bundle {
	prof := config.ModelBehaviorProfile{
		ProfileID: "test-prof",
	}
	prof.PromptOverlay.StaticPrefixAddendum = "Base static prefix."
	prof.EditStrategy.Mode = "fuzzy_4stage"
	prof.EditStrategy.MaxSingleEditLines = 200
	return config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      filepath.Join(tmpDir, "data"),
			RuntimeDir:   filepath.Join(tmpDir, "run"),
			KnowledgeDir: knowledgeDir,
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"test-eng": {
					Kind:    "acp_stdio",
					Command: "ace-fake-acp",
				},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleReviewer: {
					Engine:          "test-eng",
					Model:           "test-model",
					BehaviorProfile: "test-prof",
				},
				config.RoleImplementer: {
					Engine:          "test-eng",
					Model:           "test-model",
					BehaviorProfile: "test-prof",
				},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"test-prof": prof,
		},
	}
}

func TestFailClosedKnowledgeLoadingAcrossAdapters(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_and_valid_knowledge_dir_succeed", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "cfg")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatalf("mkdir cfgDir: %v", err)
		}

		// Missing KnowledgeDir should succeed cleanly with base static prefix and no rules.
		missingBundle := makeTestAdapterBundle(tmp, filepath.Join(tmp, "nonexistent-knowledge"))
		cfg, err := newDaemonReviewerBaseConfigWithProfile(missingBundle, cfgDir, "", "ace-lab", "", nil)
		if err != nil {
			t.Fatalf("newDaemonReviewerBaseConfigWithProfile(missing knowledge dir): %v", err)
		}
		if cfg.RoleID != config.RoleReviewer {
			t.Fatalf("RoleID = %q, want %q", cfg.RoleID, config.RoleReviewer)
		}
		if cfg.WorktreePath != missingBundle.Daemon.RuntimeDir || cfg.PolicyContext.WorktreePath != missingBundle.Daemon.RuntimeDir {
			t.Fatalf("fallback WorktreePath = (%q, %q), want %q", cfg.WorktreePath, cfg.PolicyContext.WorktreePath, missingBundle.Daemon.RuntimeDir)
		}
		if cfg.Profile.EditStrategy.Mode != "read_only" || cfg.Profile.EditStrategy.MaxSingleEditLines != 0 {
			t.Fatalf("reviewer edit strategy = (%q, %d), want (read_only, 0)", cfg.Profile.EditStrategy.Mode, cfg.Profile.EditStrategy.MaxSingleEditLines)
		}
		if !strings.Contains(cfg.StaticPrefix, "Base static prefix.") {
			t.Fatalf("StaticPrefix missing base addendum: %q", cfg.StaticPrefix)
		}
		if len(cfg.KnowledgeRules) != 0 {
			t.Fatalf("KnowledgeRules len = %d, want 0", len(cfg.KnowledgeRules))
		}

		// Valid KnowledgeDir with OWNER_PROFILE.md + unconditional & path-gated rules succeeds,
		// and explicit workDir loads repository .ace/facts.md into StaticPrefix.
		validKnowDir := filepath.Join(tmp, "valid-knowledge")
		rulesDir := filepath.Join(validKnowDir, "rules")
		wtDir := filepath.Join(tmp, "valid-wt")
		if err := os.MkdirAll(rulesDir, 0o700); err != nil {
			t.Fatalf("mkdir valid rulesDir: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(wtDir, ".ace"), 0o700); err != nil {
			t.Fatalf("mkdir valid .ace dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(validKnowDir, "OWNER_PROFILE.md"), []byte("Owner standing guidance."), 0o600); err != nil {
			t.Fatalf("write OWNER_PROFILE.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(rulesDir, "always.md"), []byte("Always verify outputs."), 0o600); err != nil {
			t.Fatalf("write always.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(rulesDir, "go-style.md"), []byte("---\npaths:\n  - \"**/*.go\"\n---\nCheck every Go error.\n"), 0o600); err != nil {
			t.Fatalf("write go-style.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wtDir, ".ace", "facts.md"), []byte("- Repo invariant: run gofmt.\n"), 0o600); err != nil {
			t.Fatalf("write .ace/facts.md: %v", err)
		}
		validBundle := makeTestAdapterBundle(tmp, validKnowDir)
		cfgValid, err := newDaemonReviewerBaseConfigWithProfile(validBundle, cfgDir, "", "ace-lab", wtDir, nil)
		if err != nil {
			t.Fatalf("newDaemonReviewerBaseConfigWithProfile(valid knowledge dir): %v", err)
		}
		if cfgValid.WorktreePath != wtDir || cfgValid.PolicyContext.WorktreePath != wtDir {
			t.Fatalf("explicit WorktreePath = (%q, %q), want %q", cfgValid.WorktreePath, cfgValid.PolicyContext.WorktreePath, wtDir)
		}
		if !strings.Contains(cfgValid.StaticPrefix, "Owner standing guidance.") || !strings.Contains(cfgValid.StaticPrefix, "Always verify outputs.") || !strings.Contains(cfgValid.StaticPrefix, "Repo invariant: run gofmt.") {
			t.Fatalf("StaticPrefix missing loaded knowledge: %q", cfgValid.StaticPrefix)
		}
		if len(cfgValid.KnowledgeRules) != 1 || cfgValid.KnowledgeRules[0].Name != "go-style" {
			t.Fatalf("KnowledgeRules = %+v, want single go-style rule", cfgValid.KnowledgeRules)
		}
		if len(cfgValid.KnowledgeRules[0].Paths) != 1 || cfgValid.KnowledgeRules[0].Paths[0] != "**/*.go" {
			t.Fatalf("KnowledgeRules[0].Paths = %v, want [**/*.go]", cfgValid.KnowledgeRules[0].Paths)
		}
	})

	t.Run("broken_rule_file_fails_closed", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "cfg")
		wtDir := filepath.Join(tmp, "wt")
		knowDir := filepath.Join(tmp, "knowledge")
		rulesDir := filepath.Join(knowDir, "rules")
		for _, dir := range []string{cfgDir, wtDir, rulesDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
		// Dangling symlink at rules/bad.md triggers a deterministic read failure in
		// knowledge.LoadSessionKnowledge regardless of process UID.
		if err := os.Symlink(filepath.Join(knowDir, "missing-rule-target.md"), filepath.Join(rulesDir, "bad.md")); err != nil {
			t.Fatalf("symlink rules/bad.md: %v", err)
		}

		bundle := makeTestAdapterBundle(tmp, knowDir)
		mgr := acp.NewWorkerManager()
		t.Cleanup(func() {
			mgr.Shutdown(context.Background())
		})

		store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() {
			if cerr := store.Close(); cerr != nil {
				t.Errorf("close store: %v", cerr)
			}
		})

		if _, err := newDaemonReviewerBaseConfigWithProfile(bundle, cfgDir, "", "ace-lab", wtDir, nil); err == nil {
			t.Fatalf("newDaemonReviewerBaseConfigWithProfile succeeded with broken rules/bad.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "load reviewer session knowledge") {
			t.Fatalf("unexpected base config error: %v", err)
		}

		rev := newDaemonReviewer(bundle, mgr, nil, cfgDir, "", "ace-lab")
		if rev == nil {
			t.Fatalf("newDaemonReviewer returned nil for valid reviewer binding")
		}
		if _, err := rev.Review(ctx, gate.ReviewerRequest{
			SessionID:    "s-rev-fail",
			Stage:        1,
			Round:        1,
			WorktreePath: wtDir,
			Prompt:       "review diff",
		}); err == nil {
			t.Fatalf("daemonReviewer.Review succeeded with broken rules/bad.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "reviewer base config") {
			t.Fatalf("unexpected reviewer error: %v", err)
		}

		sel := newDaemonFlowSelector(bundle, mgr, nil, cfgDir, "", "ace-lab")
		if sel == nil {
			t.Fatalf("newDaemonFlowSelector returned nil for valid reviewer binding")
		}
		if _, err := sel.Select(ctx, gate.SelectionRequest{
			TaskKey: "sel-fail",
			Prompt:  "choose candidate",
		}); err == nil {
			t.Fatalf("daemonFlowSelector.Select succeeded with broken rules/bad.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "flow selector base config") {
			t.Fatalf("unexpected selector error: %v", err)
		}

		runner := newDaemonFlowAgentRunner(store, nil, mgr, nil, bundle, cfgDir, "", "ace-lab")
		if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
			RunID:        "run-fail",
			NodeID:       "node-fail",
			SessionID:    "s-flow-fail",
			WorktreePath: wtDir,
			Prompt:       "implement change",
		}); err == nil {
			t.Fatalf("daemonFlowAgentRunner.RunAgentNode succeeded with broken rules/bad.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "load flow session knowledge") {
			t.Fatalf("unexpected flow agent runner error: %v", err)
		}

		// Empty WorktreePath must fail closed BEFORE creating the scratch directory.
		scratchSessionID := "s-flow-scratch-fail"
		if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
			RunID:        "run-scratch-fail",
			NodeID:       "node-scratch-fail",
			SessionID:    scratchSessionID,
			WorktreePath: "",
			Prompt:       "implement change",
		}); err == nil {
			t.Fatalf("daemonFlowAgentRunner.RunAgentNode(empty worktree) succeeded with broken rules/bad.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "load flow session knowledge") {
			t.Fatalf("unexpected flow agent runner error: %v", err)
		}
		scratchDir := filepath.Join(bundle.Daemon.DataDir, "scratch", safeScratchSegment(scratchSessionID))
		if _, serr := os.Stat(scratchDir); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("scratch dir %s stat err = %v, want os.ErrNotExist after fail-closed knowledge load", scratchDir, serr)
		}

		var sessionCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions;`).Scan(&sessionCount); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if sessionCount != 0 {
			t.Fatalf("sessions row count after fail-closed rejection = %d, want 0", sessionCount)
		}
		if got := runner.ActiveWorkerCount(); got != 0 {
			t.Fatalf("ActiveWorkerCount after fail-closed rejection = %d, want 0", got)
		}
		if got := mgr.SessionNewCount(); got != 0 {
			t.Fatalf("SessionNewCount after fail-closed rejection = %d, want 0", got)
		}
	})

	t.Run("worktree_dangling_facts_fails_closed_even_with_clean_knowledge_dir", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "cfg")
		knowDir := filepath.Join(tmp, "clean-knowledge")
		wtDir := filepath.Join(tmp, "wt-bad-facts")
		wtAceDir := filepath.Join(wtDir, ".ace")
		for _, dir := range []string{cfgDir, knowDir, wtAceDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
		if err := os.WriteFile(filepath.Join(knowDir, "OWNER_PROFILE.md"), []byte("Clean owner profile."), 0o600); err != nil {
			t.Fatalf("write clean OWNER_PROFILE.md: %v", err)
		}
		// Dangling symlink at <worktree>/.ace/facts.md must fail closed for reviewer
		// even when KnowledgeDir itself is clean.
		if err := os.Symlink(filepath.Join(wtDir, "missing-facts-target.md"), filepath.Join(wtAceDir, "facts.md")); err != nil {
			t.Fatalf("symlink .ace/facts.md: %v", err)
		}

		bundle := makeTestAdapterBundle(tmp, knowDir)
		mgr := acp.NewWorkerManager()
		t.Cleanup(func() {
			mgr.Shutdown(context.Background())
		})

		rev := newDaemonReviewer(bundle, mgr, nil, cfgDir, "", "ace-lab")
		if rev == nil {
			t.Fatalf("newDaemonReviewer returned nil for valid reviewer binding")
		}
		if _, err := rev.Review(ctx, gate.ReviewerRequest{
			SessionID:    "s-rev-bad-wt-facts",
			Stage:        1,
			Round:        1,
			WorktreePath: wtDir,
			Prompt:       "review diff",
		}); err == nil {
			t.Fatalf("daemonReviewer.Review succeeded with dangling worktree .ace/facts.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "reviewer base config") || !strings.Contains(err.Error(), "project facts") {
			t.Fatalf("unexpected reviewer error for dangling worktree .ace/facts.md: %v", err)
		}
		if got := mgr.SessionNewCount(); got != 0 {
			t.Fatalf("SessionNewCount after dangling worktree facts rejection = %d, want 0", got)
		}

		// Pre-existing scratch dir with dangling .ace/facts.md must also fail closed when req.WorktreePath is empty.
		store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() {
			if cerr := store.Close(); cerr != nil {
				t.Errorf("close store: %v", cerr)
			}
		})
		scratchSID := "s-scratch-bad-facts"
		scratchAceDir := filepath.Join(bundle.Daemon.DataDir, "scratch", safeScratchSegment(scratchSID), ".ace")
		if err := os.MkdirAll(scratchAceDir, 0o700); err != nil {
			t.Fatalf("mkdir scratch .ace: %v", err)
		}
		if err := os.Symlink(filepath.Join(tmp, "missing-scratch-facts.md"), filepath.Join(scratchAceDir, "facts.md")); err != nil {
			t.Fatalf("symlink scratch .ace/facts.md: %v", err)
		}
		runner := newDaemonFlowAgentRunner(store, nil, mgr, nil, bundle, cfgDir, "", "ace-lab")
		if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
			RunID:        "run-scratch-facts",
			NodeID:       "node-scratch-facts",
			SessionID:    scratchSID,
			WorktreePath: "",
			Prompt:       "implement change",
		}); err == nil {
			t.Fatalf("daemonFlowAgentRunner.RunAgentNode succeeded with dangling scratch .ace/facts.md, want non-nil error")
		} else if !strings.Contains(err.Error(), "load flow session knowledge") || !strings.Contains(err.Error(), "project facts") {
			t.Fatalf("unexpected flow runner error for dangling scratch .ace/facts.md: %v", err)
		}
		var sessionCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions;`).Scan(&sessionCount); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if sessionCount != 0 {
			t.Fatalf("sessions row count after dangling scratch facts rejection = %d, want 0", sessionCount)
		}
		if got := mgr.SessionNewCount(); got != 0 {
			t.Fatalf("SessionNewCount after dangling scratch facts rejection = %d, want 0", got)
		}
	})
}

type stubExecBackend struct {
	outcome gate.ExecOutcome
	err     error
}

func (s *stubExecBackend) SubmitOrRun(_ context.Context, _ gate.ExecRequest) (gate.ExecOutcome, error) {
	return s.outcome, s.err
}

func (s *stubExecBackend) StopSession(_ context.Context, _ string) error {
	return nil
}

func TestMCPExecAdapterErrorPropagation(t *testing.T) {
	ctx := context.Background()

	t.Run("canceled_propagates_error", func(t *testing.T) {
		adapter := &mcpExecAdapter{
			backend: &stubExecBackend{
				outcome: gate.ExecOutcome{
					Status:   gate.ExecStatusCanceled,
					ExitCode: -1,
					Output:   "partial output",
				},
				err: context.Canceled,
			},
		}
		res, err := adapter.SubmitOrRun(ctx, mcp.ExecRequest{
			SessionID:    "s-cancel",
			WorktreePath: t.TempDir(),
			Cmd:          "go test ./...",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SubmitOrRun error = %v, want context.Canceled", err)
		}
		if res.Status != string(gate.ExecStatusCanceled) || res.ExitCode != -1 || res.Output != "partial output" {
			t.Fatalf("SubmitOrRun result = %+v, want status=canceled exit=-1 output=%q", res, "partial output")
		}
	})

	t.Run("infra_error_propagates_error", func(t *testing.T) {
		infraErr := errors.New("offload broker paused")
		adapter := &mcpExecAdapter{
			backend: &stubExecBackend{
				outcome: gate.ExecOutcome{
					Status:      gate.ExecStatusInfraError,
					ExitCode:    75,
					Output:      "broker stdout\n",
					Stderr:      "broker stderr",
					InfraReason: "PAUSED_BY_HUMAN",
				},
				err: infraErr,
			},
		}
		res, err := adapter.SubmitOrRun(ctx, mcp.ExecRequest{
			SessionID:    "s-infra",
			WorktreePath: t.TempDir(),
			Cmd:          "go test ./...",
			Backend:      "offload",
		})
		if !errors.Is(err, infraErr) {
			t.Fatalf("SubmitOrRun error = %v, want %v", err, infraErr)
		}
		if res.Status != string(gate.ExecStatusInfraError) || res.ExitCode != 75 {
			t.Fatalf("SubmitOrRun result = %+v, want status=infra_error exit=75", res)
		}
		wantOut := "broker stdout\nbroker stderr\nPAUSED_BY_HUMAN"
		if res.Output != wantOut {
			t.Fatalf("SubmitOrRun Output = %q, want %q", res.Output, wantOut)
		}
	})

	t.Run("nonzero_exit_error_returns_failed_result_with_nil_error", func(t *testing.T) {
		cmdErr := exec.Command("sh", "-c", "exit 7").Run()
		var exitErr *exec.ExitError
		if !errors.As(cmdErr, &exitErr) || exitErr.ExitCode() != 7 {
			t.Fatalf("expected *exec.ExitError with code 7, got %v", cmdErr)
		}
		adapter := &mcpExecAdapter{
			backend: &stubExecBackend{
				outcome: gate.ExecOutcome{
					Status:   gate.ExecStatusFailed,
					ExitCode: 7,
					Output:   "FAIL pkg/foo\n",
					Stderr:   "assertion failed",
				},
				err: cmdErr,
			},
		}
		res, err := adapter.SubmitOrRun(ctx, mcp.ExecRequest{
			SessionID:    "s-fail",
			WorktreePath: t.TempDir(),
			Cmd:          "go test ./...",
		})
		if err != nil {
			t.Fatalf("SubmitOrRun returned unexpected error for *exec.ExitError: %v", err)
		}
		if res.Status != string(gate.ExecStatusFailed) || res.ExitCode != 7 {
			t.Fatalf("SubmitOrRun result = %+v, want status=failed exit=7", res)
		}
		wantOut := "FAIL pkg/foo\nassertion failed"
		if res.Output != wantOut {
			t.Fatalf("SubmitOrRun Output = %q, want %q", res.Output, wantOut)
		}
	})

	t.Run("failed_with_non_exit_error_propagates", func(t *testing.T) {
		synthErr := errors.New("backend transport failure")
		wtDir := t.TempDir()
		adapter := &mcpExecAdapter{
			backend: &stubExecBackend{
				outcome: gate.ExecOutcome{
					Status: gate.ExecStatusFailed,
				},
				err: synthErr,
			},
		}
		if _, err := adapter.SubmitOrRun(ctx, mcp.ExecRequest{
			SessionID:    "s-synth",
			WorktreePath: wtDir,
			Cmd:          "go test ./...",
		}); !errors.Is(err, synthErr) {
			t.Fatalf("SubmitOrRun error = %v, want %v", err, synthErr)
		}

		// Empty output on non-ExitError reports exact "ace_exec: <err>" through mcp.Server.
		broker := policy.NewBroker(&config.DaemonConfig{})
		srv := mcp.NewServer(nil, nil, broker, mcp.WithExecSubmitter(adapter))
		if err := srv.RegisterSession("s-synth", "tok-synth", &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:    "s-synth",
				WorktreePath: wtDir,
				Mode:         "act",
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		resp := srv.HandleRPC(ctx, "s-synth", mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"ace_exec","arguments":{"cmd":"go test ./..."}}`),
		})
		if resp.Error != nil {
			t.Fatalf("HandleRPC protocol error: %+v", resp.Error)
		}
		callRes, ok := resp.Result.(mcp.CallToolResult)
		if !ok || !callRes.IsError || len(callRes.Content) != 1 {
			t.Fatalf("unexpected ace_exec CallToolResult: %#v", resp.Result)
		}
		if want := "ace_exec: backend transport failure"; callRes.Content[0].Text != want {
			t.Fatalf("ace_exec text = %q, want %q", callRes.Content[0].Text, want)
		}
	})

	t.Run("activity_timeout_preserves_stdout_stderr_and_error_via_mcp_server", func(t *testing.T) {
		timeoutErr := errors.New("gate: activity timeout")
		wtDir := t.TempDir()
		adapter := &mcpExecAdapter{
			backend: &stubExecBackend{
				outcome: gate.ExecOutcome{
					Status:      gate.ExecStatusFailed,
					ExitCode:    -1,
					Output:      "captured stdout before stall\n",
					Stderr:      "captured stderr before stall",
					InfraReason: "activity timeout",
				},
				err: timeoutErr,
			},
		}

		res, err := adapter.SubmitOrRun(ctx, mcp.ExecRequest{
			SessionID:    "s-timeout",
			WorktreePath: wtDir,
			Cmd:          "go test ./...",
		})
		if !errors.Is(err, timeoutErr) {
			t.Fatalf("SubmitOrRun error = %v, want %v", err, timeoutErr)
		}
		if res.Status != string(gate.ExecStatusFailed) || res.ExitCode != -1 {
			t.Fatalf("SubmitOrRun result = %+v, want status=failed exit=-1", res)
		}
		wantCombined := "captured stdout before stall\ncaptured stderr before stall\nactivity timeout"
		if res.Output != wantCombined {
			t.Fatalf("SubmitOrRun Output = %q, want %q", res.Output, wantCombined)
		}

		broker := policy.NewBroker(&config.DaemonConfig{})
		srv := mcp.NewServer(nil, nil, broker, mcp.WithExecSubmitter(adapter))
		if err := srv.RegisterSession("s-timeout", "tok-timeout", &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:    "s-timeout",
				WorktreePath: wtDir,
				Mode:         "act",
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		resp := srv.HandleRPC(ctx, "s-timeout", mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("2"),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"ace_exec","arguments":{"cmd":"go test ./..."}}`),
		})
		if resp.Error != nil {
			t.Fatalf("HandleRPC protocol error: %+v", resp.Error)
		}
		callRes, ok := resp.Result.(mcp.CallToolResult)
		if !ok || !callRes.IsError || len(callRes.Content) != 1 {
			t.Fatalf("unexpected ace_exec CallToolResult: %#v", resp.Result)
		}
		wantText := "ace_exec: gate: activity timeout\n" + wantCombined
		if callRes.Content[0].Text != wantText {
			t.Fatalf("ace_exec text = %q, want %q", callRes.Content[0].Text, wantText)
		}
	})
}

func TestStandardModelTemplatesSyncAndStrictDecode(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "xdg-run")
	for _, dir := range []string{homeDir, cfgHome, dataHome, runDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	examplesDir := filepath.Join("..", "..", "examples")
	modelNames := []string{"gemini", "deepseek", "claude", "gpt-codex", "local-small"}

	for _, name := range modelNames {
		key := "models/" + name + ".toml"
		tmpl, ok := defaultTemplates[key]
		if !ok {
			t.Fatalf("defaultTemplates missing key %q", key)
		}
		diskPath := filepath.Join(examplesDir, "models", name+".toml")
		diskBytes, err := os.ReadFile(diskPath)
		if err != nil {
			t.Fatalf("read %s: %v", diskPath, err)
		}
		if !bytes.Equal(diskBytes, []byte(tmpl)) {
			t.Fatalf("%s differs from defaultTemplates[%q] (disk=%d bytes, template=%d bytes)", diskPath, key, len(diskBytes), len(tmpl))
		}
	}

	examplesBundle, err := config.LoadConfigBundle(examplesDir)
	if err != nil {
		t.Fatalf("config.LoadConfigBundle(examples): %v", err)
	}
	for _, name := range modelNames {
		if _, ok := examplesBundle.Profiles[name]; !ok {
			t.Fatalf("examples bundle missing profile %q", name)
		}
	}
	var exOut, exErr bytes.Buffer
	if err := cmdCheckConfig([]string{"--config-dir", examplesDir}, &exOut, &exErr); err != nil {
		t.Fatalf("cmdCheckConfig(examples): %v (stderr=%q)", err, exErr.String())
	}
	if !strings.Contains(exOut.String(), "OK:") || exErr.Len() != 0 {
		t.Fatalf("cmdCheckConfig(examples) unexpected output: stdout=%q stderr=%q", exOut.String(), exErr.String())
	}

	initCfgDir := filepath.Join(tmp, "init-cfg")
	initDataDir := filepath.Join(tmp, "init-data")
	var initOut bytes.Buffer
	if err := cmdInit([]string{"--config-dir", initCfgDir, "--data-dir", initDataDir}, &initOut); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	for _, name := range modelNames {
		key := "models/" + name + ".toml"
		writtenPath := filepath.Join(initCfgDir, "models", name+".toml")
		writtenBytes, err := os.ReadFile(writtenPath)
		if err != nil {
			t.Fatalf("read initialized %s: %v", writtenPath, err)
		}
		if !bytes.Equal(writtenBytes, []byte(defaultTemplates[key])) {
			t.Fatalf("initialized %s differs from defaultTemplates[%q]", writtenPath, key)
		}
	}
	initBundle, err := config.LoadConfigBundle(initCfgDir)
	if err != nil {
		t.Fatalf("config.LoadConfigBundle(initCfgDir): %v", err)
	}
	for _, name := range modelNames {
		if _, ok := initBundle.Profiles[name]; !ok {
			t.Fatalf("initialized bundle missing profile %q", name)
		}
	}
	var chkOut, chkErr bytes.Buffer
	if err := cmdCheckConfig([]string{"--config-dir", initCfgDir}, &chkOut, &chkErr); err != nil {
		t.Fatalf("cmdCheckConfig(initCfgDir): %v (stderr=%q)", err, chkErr.String())
	}
	if !strings.Contains(chkOut.String(), "OK:") || chkErr.Len() != 0 {
		t.Fatalf("cmdCheckConfig(initCfgDir) unexpected output: stdout=%q stderr=%q", chkOut.String(), chkErr.String())
	}
}

func TestCoreDBPath(t *testing.T) {
	cases := []string{
		t.TempDir(),
		filepath.Join(string(filepath.Separator), "var", "lib", "ace-lab-test", "data"),
		"relative-data",
	}
	for _, dataDir := range cases {
		got := coreDBPath(dataDir)
		want := filepath.Join(dataDir, "db", "core.db")
		if got != want {
			t.Fatalf("coreDBPath(%q) = %q, want %q", dataDir, got, want)
		}
	}
}
