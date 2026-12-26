package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/db"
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
