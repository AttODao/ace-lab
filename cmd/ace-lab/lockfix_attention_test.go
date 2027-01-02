package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/server"
)

// lockfixAttentionRow is the attentive subset of one sessions row used by the lock
// lifecycle tests.
type lockfixAttentionRow struct {
	state   string
	strikes int
}

func readLockfixAttentionRow(t *testing.T, store *db.Store, sessionID string) lockfixAttentionRow {
	t.Helper()
	var row lockfixAttentionRow
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state, consecutive_gate_failures FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&row.state, &row.strikes); err != nil {
		t.Fatalf("query lockfix row %s: %v", sessionID, err)
	}
	return row
}

// seedLockfixSession inserts a minimal sessions row with an explicit 3-strike counter.
func seedLockfixSession(t *testing.T, store *db.Store, id, source string, flowNodeID *string, state string, strikes int, worktree string, updatedAt int64) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(id, flow_node_id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, attention_state, consecutive_gate_failures, updated_at)
		VALUES (?, ?, ?, ?, ?, 'e', 'm', 'p', ?, ?, ?);`,
		id, flowNodeID, id, source, worktree, state, strikes, updatedAt,
	); err != nil {
		t.Fatalf("seedLockfixSession(%s): %v", id, err)
	}
}

// TestRecoverInterruptedSessionsResetsStrikesForFlowWorkersOnly pins the strike-reset scope
// of daemon crash recovery on real SQLite: flow workers return to idle with strikes cleared,
// while interactive sessions keep their attention_state and 3-strike counter intact.
func TestRecoverInterruptedSessionsResetsStrikesForFlowWorkersOnly(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	const (
		seedTS    = int64(1000)
		recoverTS = int64(9000)
	)
	nodeID := "node-1"
	flowNode := "node-2"
	worktree := t.TempDir()

	// Flow worker sessions, identified by source='flow' or a non-empty flow_node_id.
	seedLockfixSession(t, store, "flow-running", "flow", nil, "running", 3, worktree, seedTS)
	seedLockfixSession(t, store, "flow-waiting", "flow", nil, "waiting_exec", 3, worktree, seedTS)
	seedLockfixSession(t, store, "flow-blocked", "flow", nil, "blocked", 3, worktree, seedTS)
	seedLockfixSession(t, store, "flow-handoff", "flow", nil, "handoff", 2, worktree, seedTS)
	seedLockfixSession(t, store, "node-errored", "web", &flowNode, "errored", 3, worktree, seedTS)
	seedLockfixSession(t, store, "node-running", "web", &nodeID, "running", 3, worktree, seedTS)
	// Legacy flow worker rows already parked in 'idle' with leftover strikes.
	seedLockfixSession(t, store, "flow-idle-stale", "flow", nil, "idle", 3, worktree, seedTS)
	seedLockfixSession(t, store, "node-idle-stale", "web", &flowNode, "idle", 2, worktree, seedTS)

	// Interactive sessions: their attention_state and strikes must survive recovery.
	seedLockfixSession(t, store, "web-running", "web", nil, "running", 3, worktree, seedTS)
	seedLockfixSession(t, store, "web-blocked", "web", nil, "blocked", 3, worktree, seedTS)
	seedLockfixSession(t, store, "web-handoff", "web", nil, "handoff", 2, worktree, seedTS)
	seedLockfixSession(t, store, "web-idle-stale", "web", nil, "idle", 3, worktree, seedTS)

	if err := recoverInterruptedSessions(ctx, store, recoverTS); err != nil {
		t.Fatalf("recoverInterruptedSessions: %v", err)
	}

	want := map[string]lockfixAttentionRow{
		"flow-running": {state: "idle", strikes: 0},
		"flow-waiting": {state: "idle", strikes: 0},
		"flow-blocked": {state: "idle", strikes: 0},
		"flow-handoff": {state: "idle", strikes: 0},
		"node-errored": {state: "idle", strikes: 0},
		"node-running": {state: "idle", strikes: 0},
		// Legacy idle flow worker rows lose their stale strikes too.
		"flow-idle-stale": {state: "idle", strikes: 0},
		"node-idle-stale": {state: "idle", strikes: 0},
		// web-running is turned idle because an interrupted turn cannot keep running...
		"web-running": {state: "idle", strikes: 3},
		// ...but its strike counter and the blocked/handoff states stay untouched.
		"web-blocked":    {state: "blocked", strikes: 3},
		"web-handoff":    {state: "handoff", strikes: 2},
		"web-idle-stale": {state: "idle", strikes: 3},
	}
	for id, wantRow := range want {
		if got := readLockfixAttentionRow(t, store, id); got != wantRow {
			t.Fatalf("session %s after recovery = %+v, want %+v", id, got, wantRow)
		}
	}
}

// TestFinalizeFlowSessionIdleResetsConsecutiveGateFailures drives a real RunAgentNode so the
// finalizeFlowSessionIdle defer fires, then verifies the flow worker's 3-strike counter is
// cleared while an unrelated interactive session keeps its lock untouched.
func TestFinalizeFlowSessionIdleResetsConsecutiveGateFailures(t *testing.T) {
	driver := &flowSyncStubDriver{promptText: "", toolCalls: 1}
	runner, store, _, worktreeDir := newFlowSessionSyncFixture(t, driver)
	ctx := context.Background()

	const (
		sid      = "flow-finalize-strikes"
		otherSID = "interactive-blocked"
		seedTS   = int64(1000)
	)
	seedLockfixSession(t, store, sid, "flow", nil, "blocked", 3, worktreeDir, seedTS)
	seedLockfixSession(t, store, otherSID, "web", nil, "blocked", 3, worktreeDir, seedTS)

	res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		SessionID:    sid,
		WorktreePath: worktreeDir,
		Prompt:       "Run silent step",
	})
	if err != nil {
		t.Fatalf("RunAgentNode: %v", err)
	}
	if res.Summary != "" {
		t.Fatalf("res.Summary = %q, want empty (finalize path)", res.Summary)
	}

	if got := readLockfixAttentionRow(t, store, sid); got != (lockfixAttentionRow{state: "idle", strikes: 0}) {
		t.Fatalf("flow worker after finalize = %+v, want {idle 0}", got)
	}
	if got := readLockfixAttentionRow(t, store, otherSID); got != (lockfixAttentionRow{state: "blocked", strikes: 3}) {
		t.Fatalf("interactive session after flow finalize = %+v, want unchanged {blocked 3}", got)
	}
}

type daemonStubExecBackend struct {
	active map[string]string // leaseID -> sessionID
}

func (b *daemonStubExecBackend) SubmitOrRun(context.Context, gate.ExecRequest) (gate.ExecOutcome, error) {
	return gate.ExecOutcome{Status: gate.ExecStatusPassed}, nil
}

func (b *daemonStubExecBackend) StopSession(context.Context, string) error { return nil }

func (b *daemonStubExecBackend) HasActiveSessionExec(sessionID, leaseID string) bool {
	if b == nil {
		return false
	}
	if leaseID != "" {
		sid, ok := b.active[leaseID]
		return ok && (sessionID == "" || sid == sessionID)
	}
	for _, sid := range b.active {
		if sid == sessionID {
			return true
		}
	}
	return false
}

// TestDaemonExecutionRouterHasActiveSessionExecAndAttentionReconciler verifies that the
// daemon's *gate.ExecutionRouter forwards HasActiveSessionExec across Local and Extra
// backends and that server.StartAttentionReconciler with the daemon's 30s/15s constants
// self-heals orphaned running/waiting_exec rows while protecting active leases.
func TestDaemonExecutionRouterHasActiveSessionExecAndAttentionReconciler(t *testing.T) {
	if daemonAttentionReconcileInterval != 30*time.Second || daemonAttentionReconcileGrace != 15*time.Second {
		t.Fatalf("daemon reconciler constants = (%v, %v), want (30s, 15s)",
			daemonAttentionReconcileInterval, daemonAttentionReconcileGrace)
	}

	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")
	for _, dir := range []string{homeDir, dataDir, runDir, repoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	t0 := time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)
	clk := config.NewFakeClock(t0)
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	localExec := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency: 2, HeavyConcurrency: 1, QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
	}, gate.WithLocalClock(clk), gate.WithLocalStore(store), gate.WithLocalEventBus(bus))
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := localExec.Shutdown(shutCtx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	})

	extra := &daemonStubExecBackend{active: map[string]string{"lease-live": "sess-live-exec"}}
	offload := &daemonStubExecBackend{active: map[string]string{"lease-offload-live": "sess-offload-live"}}
	router := &gate.ExecutionRouter{
		Local:   localExec,
		Offload: offload,
		Extra:   map[string]gate.ExecutionBackend{"custom": extra},
	}
	if !router.HasActiveSessionExec("sess-live-exec", "lease-live") {
		t.Fatal("ExecutionRouter.HasActiveSessionExec did not forward to Extra backend")
	}
	if !router.HasActiveSessionExec("sess-offload-live", "lease-offload-live") ||
		!router.HasActiveSessionExec("sess-offload-live", "") {
		t.Fatal("ExecutionRouter.HasActiveSessionExec did not forward to Offload backend")
	}
	if router.HasActiveSessionExec("sess-dead-exec", "lease-dead") ||
		router.HasActiveSessionExec("sess-offload-dead", "lease-offload-dead") {
		t.Fatal("ExecutionRouter.HasActiveSessionExec reported active for dead lease")
	}

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:    dataDir,
			RuntimeDir: runDir,
		},
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithHomeDir(homeDir))
	srv, err := server.New(server.Options{
		Bundle:  bundle,
		Store:   store,
		Policy:  broker,
		Bus:     bus,
		Backend: router,
		Clock:   clk,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	seedLockfixSession(t, store, "sess-orphan-run", "web", nil, "running", 0, repoDir, t0.Unix())
	seedLockfixSession(t, store, "sess-dead-exec", "web", nil, "waiting_exec", 0, repoDir, t0.Unix())
	seedLockfixSession(t, store, "sess-live-exec", "web", nil, "waiting_exec", 0, repoDir, t0.Unix())
	seedLockfixSession(t, store, "sess-offload-live", "web", nil, "waiting_exec", 0, repoDir, t0.Unix())
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET execution_lease_id = 'lease-dead' WHERE id = 'sess-dead-exec';`); err != nil {
		t.Fatalf("set dead lease: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET execution_lease_id = 'lease-live' WHERE id = 'sess-live-exec';`); err != nil {
		t.Fatalf("set live lease: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET execution_lease_id = 'lease-offload-live' WHERE id = 'sess-offload-live';`); err != nil {
		t.Fatalf("set offload live lease: %v", err)
	}

	recCtx, recCancel := context.WithCancel(ctx)
	defer recCancel()
	srv.StartAttentionReconciler(recCtx, daemonAttentionReconcileInterval, daemonAttentionReconcileGrace)

	// Advance FakeClock by 1 daemon reconciler interval (30s > 15s grace).
	clk.Advance(daemonAttentionReconcileInterval)

	reconciled := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(reconciled) < 2 {
		select {
		case ev := <-sub.C():
			if ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"reconciled_idle"`) {
				reconciled[ev.SessionID] = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for reconciled_idle events, got %v", reconciled)
		}
	}
	if !reconciled["sess-orphan-run"] || !reconciled["sess-dead-exec"] || reconciled["sess-live-exec"] || reconciled["sess-offload-live"] {
		t.Fatalf("unexpected reconciled set = %v", reconciled)
	}

	if got := readLockfixAttentionRow(t, store, "sess-orphan-run"); got.state != "idle" {
		t.Fatalf("sess-orphan-run state = %q, want idle", got.state)
	}
	if got := readLockfixAttentionRow(t, store, "sess-dead-exec"); got.state != "idle" {
		t.Fatalf("sess-dead-exec state = %q, want idle", got.state)
	}
	var deadLease sql.NullString
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT execution_lease_id FROM sessions WHERE id = 'sess-dead-exec';`,
	).Scan(&deadLease); err != nil {
		t.Fatalf("query sess-dead-exec lease: %v", err)
	}
	if deadLease.Valid {
		t.Fatalf("sess-dead-exec execution_lease_id = %q, want NULL", deadLease.String)
	}
	if got := readLockfixAttentionRow(t, store, "sess-live-exec"); got.state != "waiting_exec" {
		t.Fatalf("sess-live-exec state = %q, want untouched waiting_exec", got.state)
	}
	if got := readLockfixAttentionRow(t, store, "sess-offload-live"); got.state != "waiting_exec" {
		t.Fatalf("sess-offload-live state = %q, want untouched waiting_exec", got.state)
	}
}
