package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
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
