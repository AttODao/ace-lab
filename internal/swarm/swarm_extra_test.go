package swarm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/mcp"
)

func TestMergePromptFocusWithExtra(t *testing.T) {
	cases := []struct {
		name  string
		focus string
		extra string
		want  string
	}{
		{"both_empty", "", "", ""},
		{"focus_only", "Check auth", "", "Check auth"},
		{"extra_only", "", "Inspect token expiry", "Inspect token expiry"},
		{"both_distinct", "Check auth", "Inspect token expiry", "Check auth\n\nInspect token expiry"},
		{"trims_whitespace", "  Check auth  ", "  Inspect token expiry  ", "Check auth\n\nInspect token expiry"},
		{"dedup_identical", "Check auth", "Check auth", "Check auth"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MergePromptFocusWithExtra(tc.focus, tc.extra); got != tc.want {
				t.Fatalf("MergePromptFocusWithExtra(%q, %q) = %q, want %q", tc.focus, tc.extra, got, tc.want)
			}
		})
	}
}

func TestSwarmWorkerExtrasSharedGoalWrittenOnceAndDeltaAppended(t *testing.T) {
	var (
		mu    sync.Mutex
		calls = make(map[string]fakeTurnCall)
	)
	h := newTestSwarmHarness(t, func(_ context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		mu.Lock()
		calls[call.SessionID] = call
		mu.Unlock()
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}, nil)

	const sharedGoal = "Audit Phase 2 authentication, proxy trust boundaries, and lazy MCP dispatch."
	includeAnchor := false
	info, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          sharedGoal,
		WorktreePath:  h.repoDir,
		IncludeAnchor: &includeAnchor,
		WorkerExtras: []SwarmWorkerExtra{
			{ID: "lens-a", Extra: "Verify non-loopback auth_token_file os.Lstat symlink rejection."},
			{ID: "lens-b", Title: "Proxy & Lazy Audit", Extra: "Verify trusted_proxies CIDR parsing and ace_tool_invoke fail-closed paths."},
		},
	})
	if err != nil {
		t.Fatalf("StartRun with worker_extras: %v", err)
	}
	doneInfo, err := h.engine.WaitRun(context.Background(), info.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("WaitRun: %v", err)
	}
	if !IsTerminalRunStatus(doneInfo.Status) {
		t.Fatalf("status = %q, want terminal", doneInfo.Status)
	}
	if len(doneInfo.Members) != 2 {
		t.Fatalf("len(Members) = %d, want 2", len(doneInfo.Members))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("captured %d member turns, want 2", len(calls))
	}

	var firstPrefix string
	for _, m := range doneInfo.Members {
		sid := "swarm-" + info.ID + "-" + m.MemberID
		call, ok := calls[sid]
		if !ok {
			t.Fatalf("missing turn call for member %s (%s)", m.MemberID, sid)
		}
		// Shared goal appears EXACTLY ONCE in StaticPrefix (KV-cache prefix sharing across workers).
		if got := strings.Count(call.StaticPrefix, sharedGoal); got != 1 {
			t.Fatalf("member %s StaticPrefix contains sharedGoal %d times, want 1", m.MemberID, got)
		}
		if firstPrefix == "" {
			firstPrefix = call.StaticPrefix
		} else if call.StaticPrefix != firstPrefix {
			t.Fatalf("member %s StaticPrefix drifted from peer prefix (breaks KV-cache sharing)", m.MemberID)
		}
		// Shared goal MUST NOT be duplicated in the per-worker PromptText tail.
		if strings.Contains(call.PromptText, sharedGoal) {
			t.Fatalf("member %s PromptText duplicated sharedGoal:\n%s", m.MemberID, call.PromptText)
		}
		switch m.MemberID {
		case "lens-a":
			wantFocus := "Check correctness\n\nVerify non-loopback auth_token_file os.Lstat symlink rejection."
			if m.PromptFocus != wantFocus {
				t.Fatalf("lens-a PromptFocus = %q, want %q", m.PromptFocus, wantFocus)
			}
			if !strings.Contains(call.PromptText, "Verify non-loopback auth_token_file os.Lstat symlink rejection.") {
				t.Fatalf("lens-a PromptText missing extra delta:\n%s", call.PromptText)
			}
			if strings.Contains(call.PromptText, "trusted_proxies") {
				t.Fatalf("lens-a PromptText leaked lens-b extra:\n%s", call.PromptText)
			}
		case "lens-b":
			if m.Title != "Proxy & Lazy Audit" {
				t.Fatalf("lens-b Title = %q, want %q", m.Title, "Proxy & Lazy Audit")
			}
			wantFocus := "Check security\n\nVerify trusted_proxies CIDR parsing and ace_tool_invoke fail-closed paths."
			if m.PromptFocus != wantFocus {
				t.Fatalf("lens-b PromptFocus = %q, want %q", m.PromptFocus, wantFocus)
			}
			if !strings.Contains(call.PromptText, "Verify trusted_proxies CIDR parsing and ace_tool_invoke fail-closed paths.") {
				t.Fatalf("lens-b PromptText missing extra delta:\n%s", call.PromptText)
			}
		default:
			t.Fatalf("unexpected member id %q", m.MemberID)
		}
	}
}

func TestSwarmPerLensExtraAndMergedWorkerExtras(t *testing.T) {
	var (
		mu    sync.Mutex
		calls = make(map[string]fakeTurnCall)
	)
	h := newTestSwarmHarness(t, func(_ context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		mu.Lock()
		calls[call.SessionID] = call
		mu.Unlock()
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}, nil)

	const sharedGoal = "Inspect config validation and MCP tool dispatch."
	includeAnchor := false
	info, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "explore",
		Goal:          sharedGoal,
		WorktreePath:  h.repoDir,
		IncludeAnchor: &includeAnchor,
		Lenses: []SwarmLensSpec{
			{ID: "cfg", Title: "Config Lens", PromptFocus: "Read internal/config", Extra: "Check LSPServerConfig bounds."},
			{ID: "mcp", Title: "MCP Lens", PromptFocus: "Read internal/mcp"},
		},
		WorkerExtras: []SwarmWorkerExtra{
			{ID: "mcp", Extra: "Check ace_tool_invoke recursion guard."},
		},
	})
	if err != nil {
		t.Fatalf("StartRun with lens.Extra + worker_extras: %v", err)
	}
	doneInfo, err := h.engine.WaitRun(context.Background(), info.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("WaitRun: %v", err)
	}
	if len(doneInfo.Members) != 2 {
		t.Fatalf("len(Members) = %d, want 2", len(doneInfo.Members))
	}

	mu.Lock()
	defer mu.Unlock()
	for _, m := range doneInfo.Members {
		sid := "swarm-" + info.ID + "-" + m.MemberID
		call := calls[sid]
		if strings.Contains(call.PromptText, sharedGoal) {
			t.Fatalf("member %s PromptText duplicated sharedGoal", m.MemberID)
		}
		switch m.MemberID {
		case "cfg":
			want := "Read internal/config\n\nCheck LSPServerConfig bounds."
			if m.PromptFocus != want {
				t.Fatalf("cfg PromptFocus = %q, want %q", m.PromptFocus, want)
			}
		case "mcp":
			want := "Read internal/mcp\n\nCheck ace_tool_invoke recursion guard."
			if m.PromptFocus != want {
				t.Fatalf("mcp PromptFocus = %q, want %q", m.PromptFocus, want)
			}
		default:
			t.Fatalf("unexpected member %q", m.MemberID)
		}
	}
}

func TestSwarmWorkerExtrasCapValidationAndZeroSideEffects(t *testing.T) {
	var turnCalls atomic.Int64
	h := newTestSwarmHarness(t, func(_ context.Context, _ fakeTurnCall) (acp.SessionPromptResult, error) {
		turnCalls.Add(1)
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}, nil)

	fiveExtras := []SwarmWorkerExtra{
		{ID: "w1", Extra: "delta 1"},
		{ID: "w2", Extra: "delta 2"},
		{ID: "w3", Extra: "delta 3"},
		{ID: "w4", Extra: "delta 4"},
		{ID: "w5", Extra: "delta 5"},
	}
	sixExtras := append(append([]SwarmWorkerExtra(nil), fiveExtras...), SwarmWorkerExtra{ID: "w6", Extra: "delta 6"})

	// Negative 1: review swarm with anchor enabled + 5 worker_extras = 6 total > 5 hard cap -> ErrSwarmCapExceeded.
	includeAnchor := true
	if _, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          "Review cap check with anchor",
		WorktreePath:  h.repoDir,
		IncludeAnchor: &includeAnchor,
		WorkerExtras:  fiveExtras,
	}); !errors.Is(err, ErrSwarmCapExceeded) {
		t.Fatalf("review 5 worker_extras + anchor err = %v, want ErrSwarmCapExceeded", err)
	}

	// Negative 2: review swarm without anchor + 6 worker_extras = 6 > 5 hard cap -> ErrSwarmCapExceeded.
	noAnchor := false
	if _, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          "Review cap check without anchor",
		WorktreePath:  h.repoDir,
		IncludeAnchor: &noAnchor,
		WorkerExtras:  sixExtras,
	}); !errors.Is(err, ErrSwarmCapExceeded) {
		t.Fatalf("review 6 worker_extras err = %v, want ErrSwarmCapExceeded", err)
	}

	// Negative 3: duplicate IDs in worker_extras -> ErrSwarmInvalidSpec.
	if _, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "explore",
		Goal:          "Dup ID check",
		WorktreePath:  h.repoDir,
		IncludeAnchor: &noAnchor,
		WorkerExtras: []SwarmWorkerExtra{
			{ID: "dup", Extra: "one"},
			{ID: "dup", Extra: "two"},
		},
	}); !errors.Is(err, ErrSwarmInvalidSpec) {
		t.Fatalf("duplicate worker_extras ID err = %v, want ErrSwarmInvalidSpec", err)
	}

	// Negative 4: combined lenses + non-matching worker_extras exceeding review cap (3 + 2 + 1 anchor = 6 > 5).
	if _, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          "Combined cap check",
		WorktreePath:  h.repoDir,
		IncludeAnchor: &includeAnchor,
		Lenses: []SwarmLensSpec{
			{ID: "l1"},
			{ID: "l2"},
			{ID: "l3"},
		},
		WorkerExtras: []SwarmWorkerExtra{
			{ID: "e1", Extra: "extra 1"},
			{ID: "e2", Extra: "extra 2"},
		},
	}); !errors.Is(err, ErrSwarmCapExceeded) {
		t.Fatalf("combined lenses+worker_extras+anchor err = %v, want ErrSwarmCapExceeded", err)
	}

	// S9: zero turns launched and zero persisted swarm_runs after rejected requests.
	if turnCalls.Load() != 0 {
		t.Fatalf("S9 violation: turnCalls = %d, want 0 after rejected starts", turnCalls.Load())
	}
	runs, err := h.engine.ListRuns(context.Background(), false, "", 20)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("S9 violation: persisted %d swarm_runs after rejected starts, want 0", len(runs))
	}

	// Boundary positive: review swarm with 4 worker_extras + 1 anchor = 5 total workers == exact cap -> allowed!
	info, err := h.engine.StartRun(context.Background(), mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          "Exact review boundary check",
		WorktreePath:  h.repoDir,
		IncludeAnchor: &includeAnchor,
		WorkerExtras:  fiveExtras[:4],
	})
	if err != nil {
		t.Fatalf("review 4 worker_extras + 1 anchor failed: %v", err)
	}
	doneInfo, err := h.engine.WaitRun(context.Background(), info.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("WaitRun boundary: %v", err)
	}
	if len(doneInfo.Members) != 5 {
		t.Fatalf("boundary len(Members) = %d, want 5 (4 lenses + 1 anchor)", len(doneInfo.Members))
	}
}
