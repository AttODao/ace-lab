package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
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

type flowSyncStubDriver struct {
	promptText string
	toolCalls  int
	promptErr  error
	proceed    <-chan struct{}
}

func (d *flowSyncStubDriver) PID() int            { return 0 }
func (d *flowSyncStubDriver) LastUsed() time.Time { return time.Now() }
func (d *flowSyncStubDriver) Touch()              {}
func (d *flowSyncStubDriver) Close()              {}
func (d *flowSyncStubDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "flow-sync-acp-1", nil
}
func (d *flowSyncStubDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *flowSyncStubDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *flowSyncStubDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	if d.proceed != nil {
		select {
		case <-d.proceed:
		case <-ctx.Done():
			return acp.SessionPromptResult{}, ctx.Err()
		}
	}
	if d.promptErr != nil {
		return acp.SessionPromptResult{}, d.promptErr
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: d.promptText, ToolCalls: d.toolCalls}, nil
}
func (d *flowSyncStubDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *flowSyncStubDriver) CancelSession(string) error                          { return nil }

func newFlowSessionSyncFixture(t *testing.T, driver *flowSyncStubDriver) (*daemonFlowAgentRunner, *db.Store, *notify.EventBus, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	configDir := filepath.Join(homeDir, ".config", "ace-lab")
	xdgDataDir := filepath.Join(homeDir, ".local", "share")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	worktreeDir := filepath.Join(tmp, "wt")

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_DATA_HOME", xdgDataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	for _, dir := range []string{homeDir, configDir, xdgDataDir, dataDir, runDir, worktreeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	prof := config.ModelBehaviorProfile{
		ProfileID: "std-prof",
		EditStrategy: config.EditStrategyConfig{
			Mode:               "acp_native",
			MaxSingleEditLines: 200,
		},
		ToolPreset: config.ToolPresetConfig{
			Preset:             "standard",
			ToolOutputMaxLines: 200,
		},
		ContextPolicy: config.ContextPolicyConfig{
			PruneAfterTurns:     6,
			HandoffThresholdPct: 75,
			MaxActiveSkills:     3,
		},
		EnginePassthrough: config.EnginePassthroughConfig{
			ReasoningTraceMode: "preserve_all",
			CacheHintMode:      "implicit_prefix",
		},
		WorkflowPolicy: config.WorkflowPolicyConfig{
			RequirePlanAboveFiles:    3,
			MaxSameErrorBeforeReplan: 2,
			ReviewStrictness:         "strict",
		},
	}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:    dataDir,
			RuntimeDir: runDir,
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub": {Kind: "flow_sync_stub"},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"std-prof": prof},
	}

	bus := notify.NewEventBus(64)
	broker := policy.NewBroker(&bundle.Daemon)
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithDriverFactory("flow_sync_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return driver, nil
		}),
	)
	t.Cleanup(func() {
		acpMgr.Shutdown(context.Background())
	})

	runner := newDaemonFlowAgentRunner(store, bus, acpMgr, mcpSrv, bundle, configDir, filepath.Join(runDir, "ipc.sock"), "ace-lab")
	return runner, store, bus, worktreeDir
}

func querySessionAttentionState(t *testing.T, store *db.Store, sessionID string) string {
	t.Helper()
	var state string
	if err := store.Reader().QueryRow(
		`SELECT attention_state FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&state); err != nil {
		t.Fatalf("query attention_state for %s: %v", sessionID, err)
	}
	return state
}

func decodeFlowReason(t *testing.T, payload string) string {
	t.Helper()
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		t.Fatalf("unmarshal session_updated payload %q: %v", payload, err)
	}
	return body.Reason
}

type observedFlowLifecycleEvent struct {
	ev      notify.Event
	dbState string
}

func startFlowLifecycleObserver(t *testing.T, bus *notify.EventBus, store *db.Store, sid string, proceed chan struct{}) (*notify.Subscription, func() []observedFlowLifecycleEvent) {
	t.Helper()
	sub := bus.Subscribe(64)
	var (
		mu          sync.Mutex
		observed    []observedFlowLifecycleEvent
		runningOnce sync.Once
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sub.C() {
			if ev.SessionID != sid {
				continue
			}
			if ev.Kind != "session_updated" && ev.Kind != "assistant_message" && ev.Kind != "error" {
				continue
			}
			var state string
			if qerr := store.Reader().QueryRow(
				`SELECT attention_state FROM sessions WHERE id = ?;`, sid,
			).Scan(&state); qerr != nil {
				t.Errorf("observer query attention_state on %s: %v", ev.Kind, qerr)
			}
			mu.Lock()
			observed = append(observed, observedFlowLifecycleEvent{ev: ev, dbState: state})
			mu.Unlock()
			if ev.Kind == "session_updated" && ev.Payload == `{"reason":"flow_running"}` {
				runningOnce.Do(func() { close(proceed) })
			}
		}
	}()
	finish := func() []observedFlowLifecycleEvent {
		sub.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		return append([]observedFlowLifecycleEvent(nil), observed...)
	}
	return sub, finish
}

func TestDaemonFlowAgentRunnerSessionSyncAndB5Ordering(t *testing.T) {
	t.Run("non_empty_summary_is_idle_when_assistant_message_arrives", func(t *testing.T) {
		proceed := make(chan struct{})
		driver := &flowSyncStubDriver{
			promptText: "Flow node completed successfully.",
			proceed:    proceed,
		}
		runner, store, bus, worktreeDir := newFlowSessionSyncFixture(t, driver)

		const sid = "flow-sync-summary-1"
		sub, finish := startFlowLifecycleObserver(t, bus, store, sid, proceed)
		defer sub.Close()

		res, err := runner.RunAgentNode(context.Background(), flow.AgentNodeRequest{
			SessionID:    sid,
			WorktreePath: worktreeDir,
			Prompt:       "Implement feature X",
		})
		if err != nil {
			t.Fatalf("RunAgentNode: %v", err)
		}
		if res.Summary != "Flow node completed successfully." {
			t.Fatalf("res.Summary = %q, want %q", res.Summary, "Flow node completed successfully.")
		}

		got := finish()
		if len(got) != 2 {
			t.Fatalf("expected 2 lifecycle events [flow_running, assistant_message], got %+v", got)
		}
		if got[0].ev.Seq != 0 || got[0].ev.Kind != "session_updated" || got[0].ev.Layer != 1 ||
			got[0].ev.Summary != "Flow session started." || decodeFlowReason(t, got[0].ev.Payload) != "flow_running" ||
			got[0].dbState != "running" {
			t.Fatalf("unexpected start event: %+v", got[0])
		}
		if got[1].ev.Kind != "assistant_message" || got[1].ev.Seq <= 0 || got[1].ev.Summary != "Flow node completed successfully." ||
			got[1].dbState != "idle" {
			t.Fatalf("B5 violated or unexpected assistant event: %+v", got[1])
		}
		if finalState := querySessionAttentionState(t, store, sid); finalState != "idle" {
			t.Fatalf("final attention_state = %q, want \"idle\"", finalState)
		}
	})

	t.Run("empty_summary_finalizes_idle_and_emits_flow_idle", func(t *testing.T) {
		proceed := make(chan struct{})
		driver := &flowSyncStubDriver{
			promptText: "",
			toolCalls:  1,
			proceed:    proceed,
		}
		runner, store, bus, worktreeDir := newFlowSessionSyncFixture(t, driver)

		const sid = "flow-sync-empty-1"
		sub, finish := startFlowLifecycleObserver(t, bus, store, sid, proceed)
		defer sub.Close()

		res, err := runner.RunAgentNode(context.Background(), flow.AgentNodeRequest{
			SessionID:    sid,
			WorktreePath: worktreeDir,
			Prompt:       "Run silent step",
		})
		if err != nil {
			t.Fatalf("RunAgentNode empty summary: %v", err)
		}
		if res.Summary != "" {
			t.Fatalf("res.Summary = %q, want empty", res.Summary)
		}

		got := finish()
		if len(got) != 2 {
			t.Fatalf("expected 2 lifecycle events [flow_running, flow_idle], got %+v", got)
		}
		if got[0].ev.Seq != 0 || got[0].ev.Kind != "session_updated" || decodeFlowReason(t, got[0].ev.Payload) != "flow_running" || got[0].dbState != "running" {
			t.Fatalf("unexpected start event: %+v", got[0])
		}
		if got[1].ev.Seq != 0 || got[1].ev.Kind != "session_updated" || got[1].ev.Layer != 1 ||
			got[1].ev.Summary != "Flow session finished." || decodeFlowReason(t, got[1].ev.Payload) != "flow_idle" ||
			got[1].dbState != "idle" {
			t.Fatalf("unexpected idle event: %+v", got[1])
		}
		var terminalEventCount int
		if err := store.Reader().QueryRow(
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind IN ('assistant_message', 'error');`, sid,
		).Scan(&terminalEventCount); err != nil {
			t.Fatalf("count terminal events: %v", err)
		}
		if terminalEventCount != 0 {
			t.Fatalf("terminal event count for empty summary = %d, want 0", terminalEventCount)
		}
		if finalState := querySessionAttentionState(t, store, sid); finalState != "idle" {
			t.Fatalf("final attention_state = %q, want \"idle\"", finalState)
		}
	})

	t.Run("after_turn_error_is_idle_when_error_event_arrives", func(t *testing.T) {
		proceed := make(chan struct{})
		wantErr := errors.New("simulated checkpoint error")
		driver := &flowSyncStubDriver{
			promptText: "Turn succeeded before checkpoint failed",
			proceed:    proceed,
		}
		runner, store, bus, worktreeDir := newFlowSessionSyncFixture(t, driver)

		const sid = "flow-sync-afterturn-error-1"
		sub, finish := startFlowLifecycleObserver(t, bus, store, sid, proceed)
		defer sub.Close()

		_, err := runner.RunAgentNode(context.Background(), flow.AgentNodeRequest{
			SessionID:    sid,
			WorktreePath: worktreeDir,
			Prompt:       "Trigger AfterTurn failure",
			AfterTurn: func(context.Context, flow.AgentNodeResult) error {
				return wantErr
			},
		})
		if err == nil || !errors.Is(err, wantErr) {
			t.Fatalf("RunAgentNode err = %v, want wrapping %v", err, wantErr)
		}

		got := finish()
		if len(got) != 2 {
			t.Fatalf("expected 2 lifecycle events [flow_running, error], got %+v", got)
		}
		if got[0].ev.Seq != 0 || got[0].ev.Kind != "session_updated" || decodeFlowReason(t, got[0].ev.Payload) != "flow_running" || got[0].dbState != "running" {
			t.Fatalf("unexpected start event: %+v", got[0])
		}
		if got[1].ev.Kind != "error" || got[1].ev.Seq <= 0 || got[1].dbState != "idle" {
			t.Fatalf("B5 violated or unexpected error event: %+v", got[1])
		}
		if finalState := querySessionAttentionState(t, store, sid); finalState != "idle" {
			t.Fatalf("final attention_state = %q, want \"idle\"", finalState)
		}
	})

	t.Run("driver_error_preserves_errored_when_error_event_arrives", func(t *testing.T) {
		proceed := make(chan struct{})
		wantErr := errors.New("simulated flow driver boom")
		driver := &flowSyncStubDriver{
			promptErr: wantErr,
			proceed:   proceed,
		}
		runner, store, bus, worktreeDir := newFlowSessionSyncFixture(t, driver)

		const sid = "flow-sync-driver-error-1"
		sub, finish := startFlowLifecycleObserver(t, bus, store, sid, proceed)
		defer sub.Close()

		_, err := runner.RunAgentNode(context.Background(), flow.AgentNodeRequest{
			SessionID:    sid,
			WorktreePath: worktreeDir,
			Prompt:       "Trigger driver failure",
		})
		if err == nil || !errors.Is(err, wantErr) {
			t.Fatalf("RunAgentNode err = %v, want wrapping %v", err, wantErr)
		}

		got := finish()
		if len(got) != 2 {
			t.Fatalf("expected 2 lifecycle events [flow_running, error], got %+v", got)
		}
		if got[0].ev.Seq != 0 || got[0].ev.Kind != "session_updated" || decodeFlowReason(t, got[0].ev.Payload) != "flow_running" || got[0].dbState != "running" {
			t.Fatalf("unexpected start event: %+v", got[0])
		}
		if got[1].ev.Kind != "error" || got[1].ev.Seq <= 0 || got[1].dbState != "errored" {
			t.Fatalf("expected errored DB state preserved when driver fails, got %+v", got[1])
		}
		if finalState := querySessionAttentionState(t, store, sid); finalState != "errored" {
			t.Fatalf("final attention_state = %q, want \"errored\"", finalState)
		}
	})
}
