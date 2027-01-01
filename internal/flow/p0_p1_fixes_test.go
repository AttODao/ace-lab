package flow_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
)

type countingResolveSink struct {
	mu       sync.Mutex
	resolved map[string]int
}

func (s *countingResolveSink) Name() string { return "counting" }
func (s *countingResolveSink) Deliver(_ context.Context, _ notify.Notification) error {
	return nil
}
func (s *countingResolveSink) Resolve(_ context.Context, key string) error {
	s.mu.Lock()
	if s.resolved == nil {
		s.resolved = make(map[string]int)
	}
	s.resolved[key]++
	s.mu.Unlock()
	return nil
}
func (s *countingResolveSink) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolved[key]
}

type perNodeExecBackend struct {
	mu          sync.Mutex
	failNodes   map[string]bool
	executedIDs []string
	wtBySession map[string]string
}

func (b *perNodeExecBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.executedIDs = append(b.executedIDs, req.SessionID)
	if b.wtBySession == nil {
		b.wtBySession = make(map[string]string)
	}
	b.wtBySession[req.SessionID] = req.WorktreePath
	if b.failNodes[req.Cmd] {
		return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "boom"}, nil
	}
	return gate.ExecOutcome{Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
}

func (b *perNodeExecBackend) StopSession(_ context.Context, _ string) error { return nil }

func initGitRepoForFlowTest(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")
}

func TestSkipNodeResolvesOutboxAndResumeRunHydratesWorktree(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	clock := config.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	repoDir := filepath.Join(tmp, "repo")
	initGitRepoForFlowTest(t, repoDir)
	wtRoot := filepath.Join(tmp, "worktrees")
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES ('p1', 'P1', 'app', 'Proj1', ?, '[]', 'aqua', ?);`,
		repoDir, clock.Now().Unix(),
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	sink := &countingResolveSink{}
	outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clock))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	be := &perNodeExecBackend{failNodes: map[string]bool{"fail-cmd": true}}
	agents := &recordingAgentRunner{}

	eng1, err := flow.NewFlowEngine(store,
		flow.WithClock(clock),
		flow.WithWorktreesRoot(wtRoot),
		flow.WithBackend(be),
		flow.WithAgentRunner(agents),
		flow.WithOutbox(outbox),
		flow.WithAutoRepair(false),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine 1: %v", err)
	}

	rv, err := eng1.CreateRun(ctx, flow.RunSpec{
		ID:    "run-resume-wt",
		Title: "Resume WT",
		Nodes: []flow.NodeSpec{
			{ID: "n-agent", Kind: flow.NodeKindAgent, ProjectID: "p1", RepoPath: repoDir, Title: "Agent", PromptSpec: "work"},
			{ID: "n-fail", Kind: flow.NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Fail", PromptSpec: "fail-cmd", DependsOn: []string{"n-agent"}},
			{ID: "n-down", Kind: flow.NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Downstream", PromptSpec: "pass-cmd", DependsOn: []string{"n-fail"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng1.ExecuteRun(ctx, rv.ID); err == nil {
		t.Fatal("expected initial ExecuteRun to fail at n-fail")
	}

	// Verify n-fail created an unresolved outbox row.
	var unresolvedBefore int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = 'flow_node:n-fail' AND resolved_at IS NULL;`,
	).Scan(&unresolvedBefore); err != nil || unresolvedBefore != 1 {
		t.Fatalf("unresolved outbox before skip = %d, want 1 (err=%v)", unresolvedBefore, err)
	}

	// SkipNode must clear outbox notifications immediately.
	if err := eng1.SkipNode(ctx, rv.ID, "n-fail"); err != nil {
		t.Fatalf("SkipNode: %v", err)
	}
	var unresolvedAfter int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = 'flow_node:n-fail' AND resolved_at IS NULL;`,
	).Scan(&unresolvedAfter); err != nil || unresolvedAfter != 0 {
		t.Fatalf("unresolved outbox after skip = %d, want 0 (err=%v)", unresolvedAfter, err)
	}
	if sink.count("flow_node:n-fail") != 1 {
		t.Fatalf("sink resolve count after skip = %d, want 1", sink.count("flow_node:n-fail"))
	}

	// Fresh FlowEngine simulates restart (no in-memory ar.nodeWT): ResumeRun must hydrate worktree_path from SQLite.
	be2 := &perNodeExecBackend{failNodes: map[string]bool{}}
	eng2, err := flow.NewFlowEngine(store,
		flow.WithClock(clock),
		flow.WithWorktreesRoot(wtRoot),
		flow.WithBackend(be2),
		flow.WithOutbox(outbox),
		flow.WithAutoRepair(false),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine 2: %v", err)
	}
	if err := eng2.ResumeRun(ctx, rv.ID); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}

	finalRV, err := eng2.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if finalRV.Status != "completed" {
		t.Fatalf("final run status = %q, want completed", finalRV.Status)
	}
	wantWT := filepath.Join(wtRoot, "p1", rv.ID+"-n-agent")
	be2.mu.Lock()
	gotWT := be2.wtBySession["flow:"+rv.ID+":n-down"]
	be2.mu.Unlock()
	if gotWT != wantWT {
		t.Fatalf("resumed downstream worktree = %q, want hydrated %q", gotWT, wantWT)
	}
}

func TestResumeRunDoesNotRerunFailedSiblingBranch(t *testing.T) {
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

	be := &perNodeExecBackend{failNodes: map[string]bool{"fail-a1": true, "fail-b1": true}}
	eng, err := flow.NewFlowEngine(store, flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-two-branch",
		Title: "Two Branches",
		Nodes: []flow.NodeSpec{
			{ID: "a1", Kind: flow.NodeKindExec, Title: "A1", PromptSpec: "fail-a1"},
			{ID: "a2", Kind: flow.NodeKindExec, Title: "A2", PromptSpec: "ok-a2", DependsOn: []string{"a1"}},
			{ID: "b1", Kind: flow.NodeKindExec, Title: "B1", PromptSpec: "fail-b1"},
			{ID: "b2", Kind: flow.NodeKindExec, Title: "B2", PromptSpec: "ok-b2", DependsOn: []string{"b1"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
		t.Fatal("expected initial run to fail")
	}

	// Fix a1 only, retry a1, then ResumeRun.
	be.mu.Lock()
	delete(be.failNodes, "fail-a1")
	be.executedIDs = nil
	be.mu.Unlock()

	if _, err := eng.RetryNode(ctx, rv.ID, "a1"); err != nil {
		t.Fatalf("RetryNode(a1): %v", err)
	}
	be.mu.Lock()
	be.executedIDs = nil
	be.mu.Unlock()

	if err := eng.ResumeRun(ctx, rv.ID); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}
	be.mu.Lock()
	ran := append([]string(nil), be.executedIDs...)
	be.mu.Unlock()
	if len(ran) != 1 || ran[0] != "flow:run-two-branch:a2" {
		t.Fatalf("ResumeRun executed = %v, want only [flow:run-two-branch:a2]", ran)
	}
	after, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	statusByID := make(map[string]string, len(after.Nodes))
	for _, n := range after.Nodes {
		statusByID[n.ID] = n.Status
	}
	if statusByID["a1"] != "done" || statusByID["a2"] != "done" || statusByID["b1"] != "failed" || statusByID["b2"] != "queued" {
		t.Fatalf("unexpected statuses after ResumeRun: %+v", statusByID)
	}
	if after.Status != "failed" {
		t.Fatalf("run status = %q, want failed (b1 still failed)", after.Status)
	}
}

type funcExecBackend struct {
	fn       func(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error)
	stopFn   func(ctx context.Context, sessionID string) error
	calls    atomic.Int64
	stopHits atomic.Int64
}

func (b *funcExecBackend) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.calls.Add(1)
	if b.fn != nil {
		return b.fn(ctx, req)
	}
	return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
}

func (b *funcExecBackend) StopSession(ctx context.Context, sessionID string) error {
	b.stopHits.Add(1)
	if b.stopFn != nil {
		return b.stopFn(ctx, sessionID)
	}
	return nil
}

type funcAgentRunner struct {
	fn     func(ctx context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error)
	calls  atomic.Int64
	active atomic.Int32
}

func (r *funcAgentRunner) RunAgentNode(ctx context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
	r.calls.Add(1)
	r.active.Add(1)
	defer r.active.Add(-1)
	if r.fn != nil {
		return r.fn(ctx, req)
	}
	return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "agent ok"}, nil
}

func (r *funcAgentRunner) SteerAgentNode(context.Context, string, string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{Mode: "steer"}, nil
}

func (r *funcAgentRunner) StopAgentNode(context.Context, string) error { return nil }

func (r *funcAgentRunner) ActiveWorkerCount() int { return int(r.active.Load()) }

type funcSelector struct {
	fn    func(ctx context.Context, req gate.SelectionRequest) (gate.SelectionResult, error)
	calls atomic.Int64
}

func (s *funcSelector) Select(ctx context.Context, req gate.SelectionRequest) (gate.SelectionResult, error) {
	s.calls.Add(1)
	return s.fn(ctx, req)
}

func openIsolatedFlowTestStore(t *testing.T, clock config.Clock) (string, *db.Store) {
	t.Helper()
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		d := filepath.Join(base, k)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		t.Setenv(k, d)
	}
	var opts []db.Option
	if clock != nil {
		opts = append(opts, db.WithClock(clock))
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "core.db"), nil, opts...)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	var writerFK, readerFK int
	if err := store.Writer().QueryRowContext(context.Background(), `PRAGMA foreign_keys;`).Scan(&writerFK); err != nil || writerFK != 1 {
		t.Fatalf("writer PRAGMA foreign_keys = %d, want 1 (err=%v)", writerFK, err)
	}
	if err := store.Reader().QueryRowContext(context.Background(), `PRAGMA foreign_keys;`).Scan(&readerFK); err != nil || readerFK != 1 {
		t.Fatalf("reader PRAGMA foreign_keys = %d, want 1 (err=%v)", readerFK, err)
	}
	return base, store
}

type flowTableCounts struct {
	runs  int
	nodes int
	edges int
	meta  int
}

func countFlowTables(t *testing.T, store *db.Store) flowTableCounts {
	t.Helper()
	ctx := context.Background()
	var c flowTableCounts
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs;`).Scan(&c.runs); err != nil {
		t.Fatalf("count flow_runs: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&c.nodes); err != nil {
		t.Fatalf("count flow_nodes: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&c.edges); err != nil {
		t.Fatalf("count flow_edges: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_node_meta;`).Scan(&c.meta); err != nil {
		t.Fatalf("count flow_node_meta: %v", err)
	}
	return c
}

func requireNodeByID(t *testing.T, rv flow.RunView, id string) flow.NodeView {
	t.Helper()
	for _, nv := range rv.Nodes {
		if nv.ID == id {
			return nv
		}
	}
	t.Fatalf("node %q not found in run %q (nodes=%d)", id, rv.ID, len(rv.Nodes))
	return flow.NodeView{}
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s after %s", desc, timeout)
	}
}

func waitEventSummary(t *testing.T, sub *notify.Subscription, want string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatalf("event subscription closed before receiving %q", want)
			}
			if ev.Summary == want {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for event summary %q after %s", want, timeout)
		}
	}
}

func TestAddNodesRejectionsZeroSideEffects(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC))
	_, store := openIsolatedFlowTestStore(t, clock)

	be := &funcExecBackend{}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	baseRun, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-add-base",
		Title: "Base Run",
		Nodes: []flow.NodeSpec{
			{ID: "base-1", Kind: flow.NodeKindExec, Title: "Base 1", PromptSpec: "ok-1"},
			{ID: "base-2", Kind: flow.NodeKindExec, Title: "Base 2", PromptSpec: "ok-2", DependsOn: []string{"base-1"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun base: %v", err)
	}
	if _, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-add-other",
		Title: "Other Run",
		Nodes: []flow.NodeSpec{
			{ID: "other-global-1", Kind: flow.NodeKindExec, Title: "Other 1", PromptSpec: "ok"},
		},
	}); err != nil {
		t.Fatalf("CreateRun other: %v", err)
	}
	cancelledRun, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-add-cancelled",
		Title: "Cancelled Run",
		Nodes: []flow.NodeSpec{
			{ID: "canc-1", Kind: flow.NodeKindExec, Title: "Canc 1", PromptSpec: "ok"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun cancelled: %v", err)
	}
	if err := eng.CancelRun(ctx, cancelledRun.ID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}

	baseline := countFlowTables(t, store)
	if baseline != (flowTableCounts{runs: 3, nodes: 4, edges: 1, meta: 4}) {
		t.Fatalf("unexpected baseline counts: %+v", baseline)
	}

	cases := []struct {
		name       string
		runID      string
		nodes      []flow.NodeSpec
		extraEdges []flow.EdgeSpec
		wantErr    error
	}{
		{
			name:  "unknown_run_id",
			runID: "run-does-not-exist",
			nodes: []flow.NodeSpec{
				{ID: "unk-run-node", Kind: flow.NodeKindExec, Title: "Unk", PromptSpec: "ok"},
			},
			wantErr: flow.ErrFlowRunNotFound,
		},
		{
			name:  "cancelled_run",
			runID: cancelledRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "canc-new", Kind: flow.NodeKindExec, Title: "New", PromptSpec: "ok"},
			},
			wantErr: flow.ErrInvalidNodeState,
		},
		{
			name:    "empty_nodes_slice",
			runID:   baseRun.ID,
			nodes:   nil,
			wantErr: flow.ErrInvalidNodeSpec,
		},
		{
			name:  "duplicate_node_id_in_batch",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "dup-batch", Kind: flow.NodeKindExec, Title: "A", PromptSpec: "ok"},
				{ID: "dup-batch", Kind: flow.NodeKindExec, Title: "B", PromptSpec: "ok"},
			},
			wantErr: flow.ErrInvalidNodeSpec,
		},
		{
			name:  "duplicate_node_id_in_same_run",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "base-1", Kind: flow.NodeKindExec, Title: "Dup Same", PromptSpec: "ok"},
			},
			wantErr: flow.ErrInvalidNodeSpec,
		},
		{
			name:  "edge_referencing_unknown_node_in_depends_on",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "n-bad-dep", Kind: flow.NodeKindExec, Title: "Bad Dep", PromptSpec: "ok", DependsOn: []string{"ghost-node"}},
			},
			wantErr: flow.ErrInvalidNodeSpec,
		},
		{
			name:  "edge_referencing_unknown_node_in_extra_edges",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "n-bad-extra", Kind: flow.NodeKindExec, Title: "Bad Extra", PromptSpec: "ok"},
			},
			extraEdges: []flow.EdgeSpec{{From: "ghost-node", To: "n-bad-extra"}},
			wantErr:    flow.ErrInvalidNodeSpec,
		},
		{
			name:  "extra_edge_targeting_existing_node",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "n-back-edge", Kind: flow.NodeKindExec, Title: "Back Edge", PromptSpec: "ok", DependsOn: []string{"base-2"}},
			},
			extraEdges: []flow.EdgeSpec{{From: "n-back-edge", To: "base-1"}},
			wantErr:    flow.ErrInvalidNodeSpec,
		},
		{
			name:  "self_loop_on_new_node",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "n-self", Kind: flow.NodeKindExec, Title: "Self", PromptSpec: "ok", DependsOn: []string{"n-self"}},
			},
			wantErr: flow.ErrFlowCycleDetected,
		},
		{
			name:  "cycle_involving_existing_and_new_nodes",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "n-cyc-1", Kind: flow.NodeKindExec, Title: "Cyc 1", PromptSpec: "ok", DependsOn: []string{"base-2", "n-cyc-2"}},
				{ID: "n-cyc-2", Kind: flow.NodeKindExec, Title: "Cyc 2", PromptSpec: "ok", DependsOn: []string{"n-cyc-1"}},
			},
			wantErr: flow.ErrFlowCycleDetected,
		},
		{
			name:  "select_node_with_zero_upstreams",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "sel-zero", Kind: flow.NodeKindSelect, Title: "Sel 0"},
			},
			wantErr: flow.ErrInvalidNodeSpec,
		},
		{
			name:  "select_node_with_one_upstream",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "sel-one", Kind: flow.NodeKindSelect, Title: "Sel 1", DependsOn: []string{"base-2"}},
			},
			wantErr: flow.ErrInvalidNodeSpec,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, injectedLive, addErr := eng.AddNodes(ctx, tc.runID, tc.nodes, tc.extraEdges)
			if !errors.Is(addErr, tc.wantErr) {
				t.Fatalf("AddNodes err = %v, want errors.Is(_, %v)", addErr, tc.wantErr)
			}
			if injectedLive {
				t.Fatal("injectedLive = true on rejected AddNodes, want false")
			}
			gotCounts := countFlowTables(t, store)
			if gotCounts != baseline {
				t.Fatalf("SQLite row counts mutated after rejection: got %+v, want %+v", gotCounts, baseline)
			}
			if be.calls.Load() != 0 {
				t.Fatalf("exec backend calls = %d after rejection, want 0", be.calls.Load())
			}
			rvAfter, gerr := eng.GetRun(ctx, baseRun.ID)
			if gerr != nil {
				t.Fatalf("GetRun baseRun: %v", gerr)
			}
			if rvAfter.Status != "queued" || rvAfter.TotalWaves != 2 || rvAfter.FinishedAt != nil {
				t.Fatalf("baseRun mutated after rejection: status=%q totalWaves=%d finishedAt=%v", rvAfter.Status, rvAfter.TotalWaves, rvAfter.FinishedAt)
			}
		})
	}

	// Schema v9 keys flow_nodes by (run_id, id), so distinct runs may reuse a logical node ID.
	t.Run("reuse_node_id_from_other_run_allowed", func(t *testing.T) {
		if _, _, addErr := eng.AddNodes(ctx, baseRun.ID, []flow.NodeSpec{
			{ID: "other-global-1", Kind: flow.NodeKindExec, Title: "Reused Global", PromptSpec: "ok"},
		}, nil); addErr != nil {
			t.Fatalf("AddNodes reusing node id from other run: %v", addErr)
		}
		var count int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_nodes WHERE run_id = ? AND id = 'other-global-1';`, baseRun.ID).Scan(&count); err != nil {
			t.Fatalf("count reused flow_nodes row: %v", err)
		}
		if count != 1 {
			t.Fatalf("reused flow_nodes rows = %d, want 1", count)
		}
	})
}

func TestAddNodesOnCompletedRunReopensAndResumes(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store := openIsolatedFlowTestStore(t, clock)

	var mu sync.Mutex
	var executed []string
	be := &funcExecBackend{
		fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			mu.Lock()
			executed = append(executed, req.SessionID)
			mu.Unlock()
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
		},
	}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-add-completed",
		Title: "Completed Run Follow-up",
		Nodes: []flow.NodeSpec{
			{ID: "c1", Kind: flow.NodeKindExec, Title: "Initial", PromptSpec: "cmd-1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	doneRV, err := eng.ExecuteRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if doneRV.Status != "completed" || doneRV.TotalWaves != 1 || doneRV.FinishedAt == nil || *doneRV.FinishedAt != t0.Unix() {
		t.Fatalf("initial completed run = (status=%q waves=%d finished=%v), want (completed, 1, %d)", doneRV.Status, doneRV.TotalWaves, doneRV.FinishedAt, t0.Unix())
	}

	clock.Advance(60 * time.Second)
	addedRV, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
		{ID: "c2", Kind: flow.NodeKindExec, Title: "Follow-up 2", PromptSpec: "cmd-2", DependsOn: []string{"c1"}},
		{ID: "c3", Kind: flow.NodeKindExec, Title: "Follow-up 3", PromptSpec: "cmd-3", DependsOn: []string{"c2"}},
	}, nil)
	if err != nil {
		t.Fatalf("AddNodes on completed run: %v", err)
	}
	if injectedLive {
		t.Fatal("injectedLive = true on completed inactive run, want false")
	}
	if addedRV.Status != "queued" {
		t.Fatalf("status after AddNodes = %q, want queued", addedRV.Status)
	}
	if addedRV.FinishedAt != nil {
		t.Fatalf("finished_at after AddNodes = %v, want nil", *addedRV.FinishedAt)
	}
	if addedRV.TotalWaves != 3 {
		t.Fatalf("total_waves after AddNodes = %d, want 3", addedRV.TotalWaves)
	}
	if n2 := requireNodeByID(t, addedRV, "c2"); n2.Status != "queued" || n2.WaveIndex != 2 {
		t.Fatalf("c2 = (status=%q wave=%d), want (queued, 2)", n2.Status, n2.WaveIndex)
	}
	if n3 := requireNodeByID(t, addedRV, "c3"); n3.Status != "queued" || n3.WaveIndex != 3 {
		t.Fatalf("c3 = (status=%q wave=%d), want (queued, 3)", n3.Status, n3.WaveIndex)
	}

	var dbStatus string
	var dbTotalWaves int
	var dbFinished sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, total_waves, finished_at FROM flow_runs WHERE id = ?;`, rv.ID,
	).Scan(&dbStatus, &dbTotalWaves, &dbFinished); err != nil {
		t.Fatalf("query flow_runs row: %v", err)
	}
	if dbStatus != "queued" || dbTotalWaves != 3 || dbFinished.Valid {
		t.Fatalf("DB flow_runs = (status=%q waves=%d finishedValid=%v), want (queued, 3, false)", dbStatus, dbTotalWaves, dbFinished.Valid)
	}

	mu.Lock()
	executed = nil
	mu.Unlock()

	if err := eng.ResumeRun(ctx, rv.ID); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}
	mu.Lock()
	ran := slices.Clone(executed)
	mu.Unlock()
	wantRan := []string{"flow:run-add-completed:c2", "flow:run-add-completed:c3"}
	if !slices.Equal(ran, wantRan) {
		t.Fatalf("ResumeRun executed = %v, want %v", ran, wantRan)
	}

	finalRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun final: %v", err)
	}
	if finalRV.Status != "completed" || finalRV.TotalWaves != 3 || finalRV.CurrentWave != 3 {
		t.Fatalf("final run = (status=%q currentWave=%d totalWaves=%d), want (completed, 3, 3)", finalRV.Status, finalRV.CurrentWave, finalRV.TotalWaves)
	}
	if finalRV.FinishedAt == nil || *finalRV.FinishedAt != t0.Add(60*time.Second).Unix() {
		t.Fatalf("final finished_at = %v, want %d", finalRV.FinishedAt, t0.Add(60*time.Second).Unix())
	}
	for _, id := range []string{"c1", "c2", "c3"} {
		if nv := requireNodeByID(t, finalRV, id); nv.Status != "done" {
			t.Fatalf("node %s status = %q, want done", id, nv.Status)
		}
	}
}

func TestAddNodesOnFailedRunReopenSemantics(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)

	t.Run("case_A_dependent_on_failed_node_stays_failed", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		_, store := openIsolatedFlowTestStore(t, clock)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "fail-fa1" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "fa1 failed"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-fail-case-a",
			Title: "Failed Case A",
			Nodes: []flow.NodeSpec{
				{ID: "fa1", Kind: flow.NodeKindExec, Title: "FA1", PromptSpec: "fail-fa1"},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected ExecuteRun to fail on fa1")
		}
		beforeAdd, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun before add: %v", err)
		}
		if beforeAdd.Status != "failed" || beforeAdd.FinishedAt == nil {
			t.Fatalf("beforeAdd = (status=%q finished=%v), want (failed, non-nil)", beforeAdd.Status, beforeAdd.FinishedAt)
		}
		origFinished := *beforeAdd.FinishedAt

		callsBefore := be.calls.Load()
		afterAdd, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
			{ID: "fa2", Kind: flow.NodeKindExec, Title: "FA2", PromptSpec: "ok-fa2", DependsOn: []string{"fa1"}},
		}, nil)
		if err != nil {
			t.Fatalf("AddNodes case A: %v", err)
		}
		if injectedLive {
			t.Fatal("injectedLive = true on failed run, want false")
		}
		if afterAdd.Status != "failed" {
			t.Fatalf("status after AddNodes = %q, want failed (must not reopen)", afterAdd.Status)
		}
		if afterAdd.FinishedAt == nil || *afterAdd.FinishedAt != origFinished {
			t.Fatalf("finished_at after AddNodes = %v, want preserved %d", afterAdd.FinishedAt, origFinished)
		}
		if afterAdd.TotalWaves != 2 {
			t.Fatalf("total_waves = %d, want 2", afterAdd.TotalWaves)
		}
		if fa2 := requireNodeByID(t, afterAdd, "fa2"); fa2.Status != "queued" || fa2.WaveIndex != 2 {
			t.Fatalf("fa2 = (status=%q wave=%d), want (queued, 2)", fa2.Status, fa2.WaveIndex)
		}
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun on blocked failed run: %v", err)
		}
		if be.calls.Load() != callsBefore {
			t.Fatalf("ResumeRun executed %d nodes on blocked dependent, want 0", be.calls.Load()-callsBefore)
		}
	})

	t.Run("case_B_independent_node_reopens_and_preserves_failed", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		_, store := openIsolatedFlowTestStore(t, clock)
		var mu sync.Mutex
		var executed []string
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				mu.Lock()
				executed = append(executed, req.SessionID)
				mu.Unlock()
				if req.Cmd == "fail-fb1" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "fb1 failed"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "fb2 ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-fail-case-b",
			Title: "Failed Case B",
			Nodes: []flow.NodeSpec{
				{ID: "fb1", Kind: flow.NodeKindExec, Title: "FB1", PromptSpec: "fail-fb1"},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected ExecuteRun to fail on fb1")
		}

		afterAdd, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
			{ID: "fb2", Kind: flow.NodeKindExec, Title: "FB2", PromptSpec: "ok-fb2"},
		}, nil)
		if err != nil {
			t.Fatalf("AddNodes case B: %v", err)
		}
		if injectedLive {
			t.Fatal("injectedLive = true on failed run, want false")
		}
		if afterAdd.Status != "queued" || afterAdd.FinishedAt != nil {
			t.Fatalf("afterAdd = (status=%q finished=%v), want (queued, nil)", afterAdd.Status, afterAdd.FinishedAt)
		}

		mu.Lock()
		executed = nil
		mu.Unlock()
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun case B: %v", err)
		}
		mu.Lock()
		ran := slices.Clone(executed)
		mu.Unlock()
		if !slices.Equal(ran, []string{"flow:run-fail-case-b:fb2"}) {
			t.Fatalf("ResumeRun executed = %v, want [flow:run-fail-case-b:fb2]", ran)
		}
		afterResume, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun after ResumeRun: %v", err)
		}
		if fb1 := requireNodeByID(t, afterResume, "fb1"); fb1.Status != "failed" {
			t.Fatalf("fb1 status = %q, want preserved failed", fb1.Status)
		}
		if fb2 := requireNodeByID(t, afterResume, "fb2"); fb2.Status != "done" {
			t.Fatalf("fb2 status = %q, want done", fb2.Status)
		}
		if afterResume.Status != "failed" || afterResume.FinishedAt == nil {
			t.Fatalf("afterResume = (status=%q finished=%v), want (failed, non-nil)", afterResume.Status, afterResume.FinishedAt)
		}
	})

	t.Run("case_C_multihop_select_reopens_and_completes_selection", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		_, store := openIsolatedFlowTestStore(t, clock)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "fail-probe" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "probe failed"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "probe passed"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-fail-case-c",
			Title: "Failed Case C Multi-hop Select",
			Nodes: []flow.NodeSpec{
				{ID: "p-fail", Kind: flow.NodeKindExec, Title: "Fail Branch", PromptSpec: "fail-probe"},
				{ID: "p-pass", Kind: flow.NodeKindExec, Title: "Pass Branch", PromptSpec: "pass-probe"},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial run to fail on p-fail")
		}

		// Only sel-c is unblocked (via multi-hop isFailSkippable over hop-fail-1 -> hop-fail-2);
		// both hop-fail-1 and hop-fail-2 are blocked by p-fail.
		afterAdd, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
			{ID: "hop-fail-1", Kind: flow.NodeKindExec, Title: "Hop 1", PromptSpec: "must-not-run-1", DependsOn: []string{"p-fail"}},
			{ID: "hop-fail-2", Kind: flow.NodeKindExec, Title: "Hop 2", PromptSpec: "must-not-run-2", DependsOn: []string{"hop-fail-1"}},
			{ID: "sel-c", Kind: flow.NodeKindSelect, Title: "Select Winner", DependsOn: []string{"hop-fail-2", "p-pass"}},
		}, nil)
		if err != nil {
			t.Fatalf("AddNodes case C: %v", err)
		}
		if injectedLive {
			t.Fatal("injectedLive = true on failed run, want false")
		}
		if afterAdd.Status != "queued" || afterAdd.FinishedAt != nil || afterAdd.TotalWaves != 4 {
			t.Fatalf("afterAdd = (status=%q finished=%v totalWaves=%d), want (queued, nil, 4)", afterAdd.Status, afterAdd.FinishedAt, afterAdd.TotalWaves)
		}

		callsBeforeResume := be.calls.Load()
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun case C: %v", err)
		}
		if be.calls.Load() != callsBeforeResume {
			t.Fatalf("ResumeRun executed %d failed-branch hop nodes, want 0", be.calls.Load()-callsBeforeResume)
		}

		finalRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun final case C: %v", err)
		}
		if finalRV.Status != "completed" || finalRV.FinishedAt == nil {
			t.Fatalf("final case C = (status=%q finished=%v), want (completed, non-nil)", finalRV.Status, finalRV.FinishedAt)
		}
		for _, hopID := range []string{"hop-fail-1", "hop-fail-2"} {
			nv := requireNodeByID(t, finalRV, hopID)
			if nv.Status != "skipped" || nv.ErrorSummary != "["+flow.SkipActorAutoCascade+"] upstream probe failed" || nv.ResolutionState != flow.ResolutionSuperseded {
				t.Fatalf("node %s = (status=%q err=%q res=%q), want (skipped, [auto_cascade] upstream probe failed, superseded)", hopID, nv.Status, nv.ErrorSummary, nv.ResolutionState)
			}
		}
		if pFail := requireNodeByID(t, finalRV, "p-fail"); pFail.Status != "failed" || pFail.ResolutionState != flow.ResolutionSuperseded {
			t.Fatalf("p-fail = (status=%q res=%q), want (failed, superseded)", pFail.Status, pFail.ResolutionState)
		}
		if pPass := requireNodeByID(t, finalRV, "p-pass"); pPass.Status != "done" {
			t.Fatalf("p-pass status = %q, want done", pPass.Status)
		}
		selNode := requireNodeByID(t, finalRV, "sel-c")
		if selNode.Status != "done" {
			t.Fatalf("sel-c status = %q, want done", selNode.Status)
		}
		var selVerdict gate.SelectionResult
		if err := json.Unmarshal([]byte(selNode.ReviewVerdictJSON), &selVerdict); err != nil {
			t.Fatalf("unmarshal sel-c review_verdict_json: %v (raw=%q)", err, selNode.ReviewVerdictJSON)
		}
		if selVerdict.ChosenID != "p-pass" || !selVerdict.ZeroToken {
			t.Fatalf("sel-c verdict = %+v, want ChosenID=p-pass ZeroToken=true", selVerdict)
		}
	})
}

func TestAddNodesLiveInjectionIntoActiveExecuteRun(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC))
	_, store := openIsolatedFlowTestStore(t, clock)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	startedB := make(chan struct{})
	var mu sync.Mutex
	var order []string

	be := &funcExecBackend{
		fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			switch req.Cmd {
			case "cmd-A":
				close(startedA)
				select {
				case <-releaseA:
				case <-runCtx.Done():
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
				}
				mu.Lock()
				order = append(order, "A")
				mu.Unlock()
			case "cmd-B":
				mu.Lock()
				order = append(order, "B")
				mu.Unlock()
				close(startedB)
			}
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: req.Cmd}, nil
		},
	}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-live-inject",
		Title: "Live Injection",
		Nodes: []flow.NodeSpec{
			{ID: "A", Kind: flow.NodeKindExec, Title: "Node A", PromptSpec: "cmd-A"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	type execResult struct {
		rv  flow.RunView
		err error
	}
	execCh := make(chan execResult, 1)
	go func() {
		out, eerr := eng.ExecuteRun(ctx, rv.ID)
		execCh <- execResult{rv: out, err: eerr}
	}()

	waitSignal(t, startedA, "node A start", 5*time.Second)

	addedRV, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
		{ID: "B", Kind: flow.NodeKindExec, Title: "Node B", PromptSpec: "cmd-B", DependsOn: []string{"A"}},
	}, nil)
	if err != nil {
		t.Fatalf("AddNodes live injection: %v", err)
	}
	if !injectedLive {
		t.Fatal("injectedLive = false during active ExecuteRun, want true")
	}
	if addedRV.TotalWaves != 2 {
		t.Fatalf("addedRV.TotalWaves = %d, want 2", addedRV.TotalWaves)
	}
	if bView := requireNodeByID(t, addedRV, "B"); bView.WaveIndex != 2 || bView.Status != "queued" {
		t.Fatalf("B after AddNodes = (wave=%d status=%q), want (2, queued)", bView.WaveIndex, bView.Status)
	}
	select {
	case <-startedB:
		t.Fatal("node B started before dependency A was released")
	default:
	}

	close(releaseA)

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	var res execResult
	select {
	case res = <-execCh:
	case <-timer.C:
		t.Fatal("timed out waiting for ExecuteRun with live-injected node B")
	}
	if res.err != nil {
		t.Fatalf("ExecuteRun err = %v, want nil", res.err)
	}
	if res.rv.Status != "completed" || res.rv.TotalWaves != 2 || res.rv.CurrentWave != 2 || res.rv.FinishedAt == nil {
		t.Fatalf("final run = (status=%q curWave=%d totalWaves=%d finished=%v), want (completed, 2, 2, non-nil)", res.rv.Status, res.rv.CurrentWave, res.rv.TotalWaves, res.rv.FinishedAt)
	}
	for _, id := range []string{"A", "B"} {
		if nv := requireNodeByID(t, res.rv, id); nv.Status != "done" {
			t.Fatalf("node %s status = %q, want done", id, nv.Status)
		}
	}
	mu.Lock()
	gotOrder := slices.Clone(order)
	mu.Unlock()
	if !slices.Equal(gotOrder, []string{"A", "B"}) {
		t.Fatalf("execution order = %v, want [A B]", gotOrder)
	}
}

func TestUnboundedDoneQueueConcurrent75NodesAndCancelRun(t *testing.T) {
	ctx := context.Background()
	const nodeCount = 75

	t.Run("cancel_mid_flight_75_concurrent_nodes", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC))
		_, store := openIsolatedFlowTestStore(t, clock)

		var started atomic.Int64
		allStarted := make(chan struct{})
		be := &funcExecBackend{
			fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if started.Add(1) == nodeCount {
					close(allStarted)
				}
				<-runCtx.Done()
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled, Err: runCtx.Err()}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		nodes := make([]flow.NodeSpec, nodeCount)
		for i := range nodes {
			nodes[i] = flow.NodeSpec{
				ID:         fmt.Sprintf("mpsc-canc-%02d", i),
				Kind:       flow.NodeKindExec,
				Title:      fmt.Sprintf("Node %02d", i),
				PromptSpec: fmt.Sprintf("cmd-%02d", i),
			}
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-mpsc-cancel-75",
			Title: "MPSC 75 Cancel",
			Nodes: nodes,
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		type execResult struct {
			rv  flow.RunView
			err error
		}
		execCh := make(chan execResult, 1)
		go func() {
			out, eerr := eng.ExecuteRun(ctx, rv.ID)
			execCh <- execResult{rv: out, err: eerr}
		}()

		waitSignal(t, allStarted, "all 75 nodes started", 15*time.Second)

		if err := eng.CancelRun(ctx, rv.ID); err != nil {
			t.Fatalf("CancelRun: %v", err)
		}

		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		var res execResult
		select {
		case res = <-execCh:
		case <-timer.C:
			t.Fatal("ExecuteRun deadlocked after CancelRun with 75 concurrent nodes")
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("ExecuteRun err = %v, want context.Canceled", res.err)
		}
		after, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun after cancel: %v", err)
		}
		if after.Status != "cancelled" || after.FinishedAt == nil {
			t.Fatalf("after cancel = (status=%q finished=%v), want (cancelled, non-nil)", after.Status, after.FinishedAt)
		}
		if len(after.Nodes) != nodeCount {
			t.Fatalf("node count = %d, want %d", len(after.Nodes), nodeCount)
		}
		for _, nv := range after.Nodes {
			if nv.Status != "canceled" {
				t.Fatalf("node %s status = %q, want canceled", nv.ID, nv.Status)
			}
		}
	})

	t.Run("complete_all_75_concurrent_nodes_simultaneously", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 10, 5, 30, 0, 0, time.UTC))
		_, store := openIsolatedFlowTestStore(t, clock)

		var started atomic.Int64
		allStarted := make(chan struct{})
		be := &funcExecBackend{
			fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if started.Add(1) == nodeCount {
					close(allStarted)
				}
				select {
				case <-allStarted:
				case <-runCtx.Done():
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		nodes := make([]flow.NodeSpec, nodeCount)
		for i := range nodes {
			nodes[i] = flow.NodeSpec{
				ID:         fmt.Sprintf("mpsc-ok-%02d", i),
				Kind:       flow.NodeKindExec,
				Title:      fmt.Sprintf("OK %02d", i),
				PromptSpec: fmt.Sprintf("ok-%02d", i),
			}
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-mpsc-ok-75",
			Title: "MPSC 75 Complete",
			Nodes: nodes,
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		type execResult struct {
			rv  flow.RunView
			err error
		}
		execCh := make(chan execResult, 1)
		go func() {
			out, eerr := eng.ExecuteRun(ctx, rv.ID)
			execCh <- execResult{rv: out, err: eerr}
		}()

		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		var res execResult
		select {
		case res = <-execCh:
		case <-timer.C:
			t.Fatal("ExecuteRun deadlocked completing 75 concurrent nodes")
		}
		if res.err != nil {
			t.Fatalf("ExecuteRun err = %v, want nil", res.err)
		}
		if res.rv.Status != "completed" || len(res.rv.Nodes) != nodeCount {
			t.Fatalf("final run = (status=%q nodes=%d), want (completed, %d)", res.rv.Status, len(res.rv.Nodes), nodeCount)
		}
		if be.calls.Load() != nodeCount {
			t.Fatalf("backend calls = %d, want %d", be.calls.Load(), nodeCount)
		}
		for _, nv := range res.rv.Nodes {
			if nv.Status != "done" {
				t.Fatalf("node %s status = %q, want done", nv.ID, nv.Status)
			}
		}
	})
}

func TestMidRunSkipNodeWakeUpUnblocksDependent(t *testing.T) {
	ctx := context.Background()

	t.Run("skip_failed_node_mid_execute_run_wakes_scheduler", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC))
		_, store := openIsolatedFlowTestStore(t, clock)
		bus := notify.NewEventBus(128)
		sub := bus.Subscribe(128)
		defer sub.Close()

		startedA := make(chan struct{})
		releaseA := make(chan struct{})
		var cCalls atomic.Int64

		be := &funcExecBackend{
			fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				switch req.Cmd {
				case "block-A":
					close(startedA)
					select {
					case <-releaseA:
					case <-runCtx.Done():
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
					}
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "A ok"}, nil
				case "fail-B":
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "B failed"}, nil
				case "run-C":
					cCalls.Add(1)
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "C ok"}, nil
				default:
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				}
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithEventBus(bus), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-skip-wake-1",
			Title: "Mid-Run Skip Failed",
			Nodes: []flow.NodeSpec{
				{ID: "A", Kind: flow.NodeKindExec, Title: "A", PromptSpec: "block-A"},
				{ID: "B", Kind: flow.NodeKindExec, Title: "B", PromptSpec: "fail-B"},
				{ID: "C", Kind: flow.NodeKindExec, Title: "C", PromptSpec: "run-C", DependsOn: []string{"B"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		type execResult struct {
			rv  flow.RunView
			err error
		}
		execCh := make(chan execResult, 1)
		go func() {
			out, eerr := eng.ExecuteRun(ctx, rv.ID)
			execCh <- execResult{rv: out, err: eerr}
		}()

		waitSignal(t, startedA, "node A start", 5*time.Second)
		waitEventSummary(t, sub, "flow run-skip-wake-1 node B failed", 5*time.Second)

		if cCalls.Load() != 0 {
			t.Fatalf("C started before SkipNode(B): calls=%d", cCalls.Load())
		}
		if err := eng.SkipNode(ctx, rv.ID, "B"); err != nil {
			t.Fatalf("SkipNode(B): %v", err)
		}

		// C must wake and complete BEFORE A is released, proving SkipNode woke the active scheduler.
		waitEventSummary(t, sub, "flow run-skip-wake-1 node C done", 5*time.Second)
		if cCalls.Load() != 1 {
			t.Fatalf("C calls after SkipNode(B) = %d, want 1", cCalls.Load())
		}

		close(releaseA)
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		var res execResult
		select {
		case res = <-execCh:
		case <-timer.C:
			t.Fatal("timed out waiting for ExecuteRun after mid-run SkipNode")
		}
		if res.err != nil {
			t.Fatalf("ExecuteRun err = %v, want nil", res.err)
		}
		if res.rv.Status != "completed" {
			t.Fatalf("final run status = %q, want completed", res.rv.Status)
		}
		if requireNodeByID(t, res.rv, "A").Status != "done" ||
			requireNodeByID(t, res.rv, "B").Status != "skipped" ||
			requireNodeByID(t, res.rv, "C").Status != "done" {
			t.Fatalf("unexpected node statuses: %+v", res.rv.Nodes)
		}
	})

	t.Run("skip_prefailed_and_queued_nodes_via_state_transitions_wake", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 10, 6, 30, 0, 0, time.UTC))
		_, store := openIsolatedFlowTestStore(t, clock)
		bus := notify.NewEventBus(128)
		sub := bus.Subscribe(128)
		defer sub.Close()

		startedA := make(chan struct{})
		releaseA := make(chan struct{})
		var cCalls, qCalls, dCalls atomic.Int64

		be := &funcExecBackend{
			fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				switch req.Cmd {
				case "fail-B":
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "B failed"}, nil
				case "block-A":
					close(startedA)
					select {
					case <-releaseA:
					case <-runCtx.Done():
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
					}
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				case "run-C":
					cCalls.Add(1)
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				case "run-Q":
					qCalls.Add(1)
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				case "run-D":
					dCalls.Add(1)
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				default:
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0}, nil
				}
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithEventBus(bus), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-skip-wake-2",
			Title: "Mid-Run Skip Pre-Failed And Queued",
			Nodes: []flow.NodeSpec{
				{ID: "B", Kind: flow.NodeKindExec, Title: "B", PromptSpec: "fail-B"},
				{ID: "C", Kind: flow.NodeKindExec, Title: "C", PromptSpec: "run-C", DependsOn: []string{"B"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail on B")
		}
		if _, injected, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
			{ID: "A", Kind: flow.NodeKindExec, Title: "A", PromptSpec: "block-A"},
			{ID: "Q", Kind: flow.NodeKindExec, Title: "Q", PromptSpec: "run-Q", DependsOn: []string{"A"}},
			{ID: "D", Kind: flow.NodeKindExec, Title: "D", PromptSpec: "run-D", DependsOn: []string{"Q"}},
		}, nil); err != nil || injected {
			t.Fatalf("AddNodes: err=%v injected=%v, want nil, false", err, injected)
		}

		resumeErrCh := make(chan error, 1)
		go func() {
			resumeErrCh <- eng.ResumeRun(ctx, rv.ID)
		}()

		// B has no active goroutine; once A is blocked, the scheduler is strictly parked on wakeCh.
		waitSignal(t, startedA, "node A start during ResumeRun", 5*time.Second)

		if err := eng.SkipNode(ctx, rv.ID, "B"); err != nil {
			t.Fatalf("SkipNode(B) during active ResumeRun: %v", err)
		}
		waitEventSummary(t, sub, "flow run-skip-wake-2 node C done", 5*time.Second)
		if cCalls.Load() != 1 {
			t.Fatalf("C calls = %d, want 1", cCalls.Load())
		}

		// Also skip queued node Q (waiting on A); D must NOT start until A completes.
		if err := eng.SkipNode(ctx, rv.ID, "Q"); err != nil {
			t.Fatalf("SkipNode(Q) during active ResumeRun: %v", err)
		}
		if dCalls.Load() != 0 {
			t.Fatalf("D started prematurely while A was still blocked: calls=%d", dCalls.Load())
		}

		close(releaseA)
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case rerr := <-resumeErrCh:
			if rerr != nil {
				t.Fatalf("ResumeRun err = %v, want nil", rerr)
			}
		case <-timer.C:
			t.Fatal("timed out waiting for ResumeRun after SkipNode")
		}

		if qCalls.Load() != 0 {
			t.Fatalf("skipped queued node Q executed %d times, want 0", qCalls.Load())
		}
		if dCalls.Load() != 1 {
			t.Fatalf("downstream node D executed %d times, want 1", dCalls.Load())
		}
		finalRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun final: %v", err)
		}
		if finalRV.Status != "completed" {
			t.Fatalf("final status = %q, want completed", finalRV.Status)
		}
		for id, want := range map[string]string{"A": "done", "B": "skipped", "C": "done", "Q": "skipped", "D": "done"} {
			if got := requireNodeByID(t, finalRV, id).Status; got != want {
				t.Fatalf("node %s status = %q, want %q", id, got, want)
			}
		}
	})
}

func TestFlowNodeTelemetryAgentExecSelectANSIAndUTF8(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	base, store := openIsolatedFlowTestStore(t, clock)

	repoDir := filepath.Join(base, "repo")
	initGitRepoForFlowTest(t, repoDir)
	wtRoot := filepath.Join(base, "worktrees")
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES ('p1', 'P1', 'app', 'Proj1', ?, '[]', 'aqua', ?);`,
		repoDir, clock.Now().Unix(),
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	agents := &funcAgentRunner{
		fn: func(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
			clock.Advance(5 * time.Second)
			if req.NodeID == "ag-1" {
				return flow.AgentNodeResult{
					SessionID: req.SessionID,
					Summary:   "\x1b[32magent\x1b[0m \x1b]0;term-title\x07done \x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\ 日本語",
				}, nil
			}
			return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "agent 2 ok"}, nil
		},
	}

	longUTF8Output := "\x1b[1;34mHEAD_BEGIN\x1b[0m \x1b]0;osc-head\x07" +
		strings.Repeat("日本語テスト🚀", 900) +
		"\x1b[31mTAIL_END\x1b[0m\x1b]2;osc-tail\x1b\\"

	be := &funcExecBackend{
		fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			clock.Advance(5 * time.Second)
			if req.Cmd == "cmd-ex-1" {
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: longUTF8Output}, nil
			}
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ex2 clean"}, nil
		},
	}

	sel := &funcSelector{
		fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
			clock.Advance(7 * time.Second)
			return gate.SelectionResult{
				ChosenID:    "ex-2",
				ChosenLabel: "B",
				LabelMap:    map[string]string{"A": "ex-1", "B": "ex-2"},
				Why:         "\x1b[33mbetter diff\x1b[0m",
				ZeroToken:   false,
			}, nil
		},
	}

	eng, err := flow.NewFlowEngine(store,
		flow.WithClock(clock),
		flow.WithWorktreesRoot(wtRoot),
		flow.WithAgentRunner(agents),
		flow.WithBackend(be),
		flow.WithSelector(sel),
		flow.WithAutoRepair(false),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-telemetry",
		Title: "Telemetry Check",
		Nodes: []flow.NodeSpec{
			{ID: "ag-1", Kind: flow.NodeKindAgent, ProjectID: "p1", RepoPath: repoDir, Title: "Agent 1", PromptSpec: "work 1"},
			{ID: "ex-1", Kind: flow.NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Exec 1", PromptSpec: "cmd-ex-1", DependsOn: []string{"ag-1"}},
			{ID: "ag-2", Kind: flow.NodeKindAgent, ProjectID: "p1", RepoPath: repoDir, Title: "Agent 2", PromptSpec: "work 2"},
			{ID: "ex-2", Kind: flow.NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Exec 2", PromptSpec: "cmd-ex-2", DependsOn: []string{"ag-2"}},
			{ID: "sel-1", Kind: flow.NodeKindSelect, Title: "Select", PromptSpec: "pick best", DependsOn: []string{"ex-1", "ex-2"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}

	// Re-open fresh engine on the same SQLite store to verify persistence across restarts.
	engReload, err := flow.NewFlowEngine(store, flow.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine reload: %v", err)
	}
	got, err := engReload.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun reload: %v", err)
	}
	if got.Status != "completed" {
		t.Fatalf("run status = %q, want completed", got.Status)
	}

	ag1 := requireNodeByID(t, got, "ag-1")
	if ag1.StartedAt < t0.Unix() || ag1.FinishedAt < ag1.StartedAt+5 {
		t.Fatalf("ag-1 timestamps = (%d, %d), want started>=%d and finished>=started+5", ag1.StartedAt, ag1.FinishedAt, t0.Unix())
	}
	if ag1.ExitCode != nil {
		t.Fatalf("ag-1 exit_code = %d, want nil", *ag1.ExitCode)
	}
	if ag1.GitBranch != "ace/flow-run-telemetry-ag-1" {
		t.Fatalf("ag-1 git_branch = %q, want ace/flow-run-telemetry-ag-1", ag1.GitBranch)
	}
	if ag1.OutputExcerpt != "agent done link 日本語" {
		t.Fatalf("ag-1 output_excerpt = %q, want %q", ag1.OutputExcerpt, "agent done link 日本語")
	}

	ex1 := requireNodeByID(t, got, "ex-1")
	if ex1.StartedAt < t0.Unix() || ex1.FinishedAt < ex1.StartedAt+5 {
		t.Fatalf("ex-1 timestamps = (%d, %d), want started>=%d and finished>=started+5", ex1.StartedAt, ex1.FinishedAt, t0.Unix())
	}
	if ex1.ExitCode == nil || *ex1.ExitCode != 0 {
		t.Fatalf("ex-1 exit_code = %v, want 0", ex1.ExitCode)
	}
	if ex1.GitBranch != "ace/flow-run-telemetry-ag-1" {
		t.Fatalf("ex-1 git_branch = %q, want ace/flow-run-telemetry-ag-1", ex1.GitBranch)
	}
	if len(ex1.OutputExcerpt) > 8192 || len(ex1.OutputExcerpt) < 8000 {
		t.Fatalf("ex-1 output_excerpt len = %d, want in [8000, 8192]", len(ex1.OutputExcerpt))
	}
	if !utf8.ValidString(ex1.OutputExcerpt) || strings.ContainsRune(ex1.OutputExcerpt, utf8.RuneError) {
		t.Fatal("ex-1 output_excerpt contains invalid UTF-8 or replacement rune")
	}
	if strings.Contains(ex1.OutputExcerpt, "\x1b") || strings.Contains(ex1.OutputExcerpt, "osc-head") || strings.Contains(ex1.OutputExcerpt, "osc-tail") {
		t.Fatalf("ex-1 output_excerpt retained ANSI escape or OSC payload: %q", ex1.OutputExcerpt)
	}
	if !strings.Contains(ex1.OutputExcerpt, "\n… [truncated] …\n") {
		t.Fatal("ex-1 output_excerpt missing truncation marker")
	}
	if !strings.HasPrefix(ex1.OutputExcerpt, "HEAD_BEGIN 日本語テスト🚀") {
		t.Fatalf("ex-1 output_excerpt unexpected prefix: %q", ex1.OutputExcerpt[:min(64, len(ex1.OutputExcerpt))])
	}
	if !strings.HasSuffix(ex1.OutputExcerpt, "日本語テスト🚀TAIL_END") {
		t.Fatalf("ex-1 output_excerpt unexpected suffix: %q", ex1.OutputExcerpt[max(0, len(ex1.OutputExcerpt)-64):])
	}

	sel1 := requireNodeByID(t, got, "sel-1")
	if sel1.StartedAt < t0.Unix() || sel1.FinishedAt != sel1.StartedAt+7 {
		t.Fatalf("sel-1 timestamps = (%d, %d), want started>=%d and finished==started+7", sel1.StartedAt, sel1.FinishedAt, t0.Unix())
	}
	if sel1.ExitCode != nil {
		t.Fatalf("sel-1 exit_code = %d, want nil", *sel1.ExitCode)
	}
	if sel1.GitBranch != "ace/flow-run-telemetry-ag-2" {
		t.Fatalf("sel-1 git_branch = %q, want winning branch ace/flow-run-telemetry-ag-2", sel1.GitBranch)
	}
	wantSelExcerpt := "chosen=ex-2 (zero_token=false): better diff"
	if sel1.OutputExcerpt != wantSelExcerpt {
		t.Fatalf("sel-1 output_excerpt = %q, want %q", sel1.OutputExcerpt, wantSelExcerpt)
	}
	var selVerdict gate.SelectionResult
	if err := json.Unmarshal([]byte(sel1.ReviewVerdictJSON), &selVerdict); err != nil {
		t.Fatalf("unmarshal sel-1 review_verdict_json: %v", err)
	}
	if selVerdict.ChosenID != "ex-2" {
		t.Fatalf("sel-1 chosen_id = %q, want ex-2", selVerdict.ChosenID)
	}
}

func TestRetryNodeClearsErrorSummaryAndUpdatesTelemetry(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store := openIsolatedFlowTestStore(t, clock)

	var attempt atomic.Int32
	be := &funcExecBackend{
		fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			if attempt.Add(1) == 1 {
				clock.Advance(3 * time.Second)
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 42, Stderr: "\x1b[31mbuild error\x1b[0m"}, nil
			}
			clock.Advance(9 * time.Second)
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "\x1b[32mretry passed\x1b[0m"}, nil
		},
	}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-retry-telemetry",
		Title: "Retry Telemetry",
		Nodes: []flow.NodeSpec{
			{ID: "r1", Kind: flow.NodeKindExec, Title: "Retry Target", PromptSpec: "make test"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
		t.Fatal("expected first attempt to fail")
	}

	failedRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after failure: %v", err)
	}
	r1Fail := requireNodeByID(t, failedRV, "r1")
	if r1Fail.Status != "failed" || r1Fail.ErrorSummary != "\x1b[31mbuild error\x1b[0m" {
		t.Fatalf("r1 after fail = (status=%q err=%q)", r1Fail.Status, r1Fail.ErrorSummary)
	}
	if r1Fail.StartedAt != t0.Unix() || r1Fail.FinishedAt != t0.Add(3*time.Second).Unix() {
		t.Fatalf("r1 fail timestamps = (%d, %d), want (%d, %d)", r1Fail.StartedAt, r1Fail.FinishedAt, t0.Unix(), t0.Add(3*time.Second).Unix())
	}
	if r1Fail.ExitCode == nil || *r1Fail.ExitCode != 42 || r1Fail.OutputExcerpt != "build error" {
		t.Fatalf("r1 fail telemetry = (exit=%v excerpt=%q), want (42, %q)", r1Fail.ExitCode, r1Fail.OutputExcerpt, "build error")
	}

	clock.Advance(100 * time.Second)
	t1 := clock.Now()
	retriedNV, err := eng.RetryNode(ctx, rv.ID, "r1")
	if err != nil {
		t.Fatalf("RetryNode: %v", err)
	}
	if retriedNV.Status != "done" || retriedNV.ResolutionState != flow.ResolutionSuperseded || retriedNV.ErrorSummary != "" {
		t.Fatalf("RetryNode return = (status=%q res=%q err=%q), want (done, superseded, empty)", retriedNV.Status, retriedNV.ResolutionState, retriedNV.ErrorSummary)
	}
	if retriedNV.StartedAt != t1.Unix() || retriedNV.FinishedAt != t1.Add(9*time.Second).Unix() {
		t.Fatalf("RetryNode timestamps = (%d, %d), want (%d, %d)", retriedNV.StartedAt, retriedNV.FinishedAt, t1.Unix(), t1.Add(9*time.Second).Unix())
	}
	if retriedNV.ExitCode == nil || *retriedNV.ExitCode != 0 || retriedNV.OutputExcerpt != "retry passed" {
		t.Fatalf("RetryNode telemetry = (exit=%v excerpt=%q), want (0, %q)", retriedNV.ExitCode, retriedNV.OutputExcerpt, "retry passed")
	}

	afterRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after retry: %v", err)
	}
	r1Done := requireNodeByID(t, afterRV, "r1")
	if r1Done.ErrorSummary != "" || r1Done.StartedAt != t1.Unix() || r1Done.FinishedAt != t1.Add(9*time.Second).Unix() || r1Done.ExitCode == nil || *r1Done.ExitCode != 0 || r1Done.OutputExcerpt != "retry passed" {
		t.Fatalf("GetRun r1 after retry = %+v", r1Done)
	}
	var dbErrSum sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT error_summary FROM flow_nodes WHERE id = 'r1' AND run_id = ?;`, rv.ID).Scan(&dbErrSum); err != nil {
		t.Fatalf("query error_summary: %v", err)
	}
	if dbErrSum.Valid {
		t.Fatalf("DB error_summary = %q, want NULL", dbErrSum.String)
	}
}

func TestGetRunPreservesUnredactedEnvAndArgv(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
	_, store := openIsolatedFlowTestStore(t, clock)

	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	wantArgv := []string{"/usr/bin/env", "--token=ghp_1234567890abcdefghij1234", "Bearer raw-secret-token"}
	wantEnv := map[string]string{
		"GITHUB_TOKEN": "ghp_1234567890abcdefghij1234",
		"API_KEY":      "sk-abcdefghijkl12345678",
		"PLAIN_VAR":    "hello",
	}
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-unredacted",
		Title: "Unredacted Flow Meta",
		Nodes: []flow.NodeSpec{
			{
				ID:         "n-secret-meta",
				Kind:       flow.NodeKindExec,
				Backend:    "local",
				Title:      "Secret Args",
				PromptSpec: "echo noop",
				Argv:       wantArgv,
				Env:        wantEnv,
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	engFresh, err := flow.NewFlowEngine(store, flow.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine fresh: %v", err)
	}
	for label, e := range map[string]*flow.FlowEngine{"same": eng, "reloaded": engFresh} {
		got, gerr := e.GetRun(ctx, rv.ID)
		if gerr != nil {
			t.Fatalf("GetRun (%s): %v", label, gerr)
		}
		nv := requireNodeByID(t, got, "n-secret-meta")
		if !slices.Equal(nv.Argv, wantArgv) {
			t.Fatalf("GetRun (%s) Argv = %v, want unredacted %v", label, nv.Argv, wantArgv)
		}
		if !maps.Equal(nv.Env, wantEnv) {
			t.Fatalf("GetRun (%s) Env = %v, want unredacted %v", label, nv.Env, wantEnv)
		}
	}
}

func TestProjectlessExecNodeAllocatesScratchWorktree(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	base, store := openIsolatedFlowTestStore(t, clock)
	wtRoot := filepath.Join(base, "worktrees")
	wantScratch := filepath.Clean(filepath.Join(wtRoot, "_scratch", "run-scratch-s1"))

	var mu sync.Mutex
	var seenWT string
	be := &funcExecBackend{
		fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			mu.Lock()
			seenWT = req.WorktreePath
			mu.Unlock()
			info, serr := os.Stat(req.WorktreePath)
			if serr != nil || !info.IsDir() {
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("missing scratch dir %q: %v", req.WorktreePath, serr)}, nil
			}
			if werr := os.WriteFile(filepath.Join(req.WorktreePath, "probe.txt"), []byte("scratch-ok\n"), 0o600); werr != nil {
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: werr.Error()}, nil
			}
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "scratch ok"}, nil
		},
	}

	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithWorktreesRoot(wtRoot), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-scratch",
		Title: "Projectless Scratch",
		Nodes: []flow.NodeSpec{
			{ID: "s1", Kind: flow.NodeKindExec, ProjectID: "", RepoPath: "", Title: "Scratch Exec", PromptSpec: "echo scratch"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	doneRV, err := eng.ExecuteRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("ExecuteRun projectless exec: %v", err)
	}
	if doneRV.Status != "completed" {
		t.Fatalf("run status = %q, want completed", doneRV.Status)
	}
	mu.Lock()
	gotWT := seenWT
	mu.Unlock()
	if gotWT != wantScratch {
		t.Fatalf("backend received WorktreePath = %q, want %q", gotWT, wantScratch)
	}
	s1 := requireNodeByID(t, doneRV, "s1")
	if s1.ProjectID != nil || s1.RepoPath != "" || s1.WorktreePath != wantScratch || s1.Status != "done" {
		t.Fatalf("s1 = (proj=%v repo=%q wt=%q status=%q), want (nil, empty, %q, done)", s1.ProjectID, s1.RepoPath, s1.WorktreePath, s1.Status, wantScratch)
	}
	if s1.ExitCode == nil || *s1.ExitCode != 0 || s1.OutputExcerpt != "scratch ok" {
		t.Fatalf("s1 telemetry = (exit=%v excerpt=%q), want (0, scratch ok)", s1.ExitCode, s1.OutputExcerpt)
	}
	raw, err := os.ReadFile(filepath.Join(wantScratch, "probe.txt"))
	if err != nil || string(raw) != "scratch-ok\n" {
		t.Fatalf("scratch probe.txt = (%q, err=%v), want %q", string(raw), err, "scratch-ok\n")
	}
}

func TestGetRunLegacyFlowNodeWithoutMetaScansCleanly(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store := openIsolatedFlowTestStore(t, clock)

	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, linked_project_ids, title, current_wave, total_waves, status, created_at, finished_at)
		VALUES ('run-legacy-nometa', '[]', 'Legacy Run', 1, 1, 'completed', ?, ?);`,
		t0.Unix(), t0.Unix(),
	); err != nil {
		t.Fatalf("insert legacy flow_run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, lock_class, title, prompt_spec, status, resolution_state, consecutive_gate_failures, updated_at)
		VALUES ('legacy-n1', 'run-legacy-nometa', 1, 'exec', 'light', 'Legacy Node', 'echo legacy', 'done', 'unresolved', 0, ?);`,
		t0.Unix(),
	); err != nil {
		t.Fatalf("insert legacy flow_node: %v", err)
	}

	var metaCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_node_meta WHERE run_id = 'run-legacy-nometa';`).Scan(&metaCount); err != nil || metaCount != 0 {
		t.Fatalf("flow_node_meta count = %d, want 0 (err=%v)", metaCount, err)
	}

	got, err := eng.GetRun(ctx, "run-legacy-nometa")
	if err != nil {
		t.Fatalf("GetRun on legacy row without flow_node_meta: %v", err)
	}
	if got.ID != "run-legacy-nometa" || got.Status != "completed" || len(got.Nodes) != 1 {
		t.Fatalf("legacy GetRun = (id=%q status=%q nodes=%d)", got.ID, got.Status, len(got.Nodes))
	}
	nv := got.Nodes[0]
	if nv.ID != "legacy-n1" || nv.Title != "Legacy Node" || nv.Status != "done" || nv.Kind != flow.NodeKindExec {
		t.Fatalf("legacy node basic fields = %+v", nv)
	}
	if nv.Backend != "" || len(nv.Argv) != 0 || len(nv.Env) != 0 || nv.StartedAt != 0 || nv.FinishedAt != 0 || nv.ExitCode != nil || nv.OutputExcerpt != "" || nv.GitBranch != "" || nv.ReviewVerdictJSON != "" || nv.ErrorSummary != "" || nv.ProjectID != nil || nv.WorkerSessionID != nil || nv.CompletedOrder != nil {
		t.Fatalf("legacy node default meta/nullable fields unexpected: %+v", nv)
	}
}

type hookResolveSink struct {
	mu        sync.Mutex
	resolved  map[string]int
	onResolve func(key string)
}

func (s *hookResolveSink) Name() string { return "hook-resolve" }
func (s *hookResolveSink) Deliver(_ context.Context, _ notify.Notification) error {
	return nil
}
func (s *hookResolveSink) Resolve(_ context.Context, key string) error {
	s.mu.Lock()
	if s.resolved == nil {
		s.resolved = make(map[string]int)
	}
	s.resolved[key]++
	fn := s.onResolve
	s.mu.Unlock()
	if fn != nil {
		fn(key)
	}
	return nil
}
func (s *hookResolveSink) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolved[key]
}

func seedOriginSessionForFlowTest(t *testing.T, store *db.Store, base, sid string, now int64) {
	t.Helper()
	if err := store.InsertSession(context.Background(), db.SessionRecord{
		ID:                sid,
		Title:             "Origin Session " + sid,
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      base,
		RoleID:            "implementer",
		EngineID:          "eng-test",
		ModelID:           "model-test",
		BehaviorProfileID: "default-prof",
		AttentionState:    "idle",
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sid, err)
	}
}

func queryFlowMilestoneSummaries(t *testing.T, store *db.Store, sid, runID string) []string {
	t.Helper()
	rows, err := store.Reader().QueryContext(context.Background(),
		`SELECT summary_text FROM events WHERE session_id = ? AND kind = 'flow_progress' AND payload_json = ? ORDER BY seq ASC;`,
		sid, runID,
	)
	if err != nil {
		t.Fatalf("query milestone events for %s: %v", runID, err)
	}
	var out []string
	for rows.Next() {
		var s string
		if serr := rows.Scan(&s); serr != nil {
			cerr := rows.Close()
			t.Fatalf("scan milestone summary: %v (close: %v)", serr, cerr)
		}
		out = append(out, s)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		t.Fatalf("iterate milestone events: %v (close: %v)", rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close milestone rows: %v", cerr)
	}
	return out
}

func TestSkipNodeCompletesLastFailedNodeAndReopensBlockedRun(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)

	t.Run("skip_last_failed_node_completes_run_and_scrubs_outbox_secret", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-skip-complete"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		bus := notify.NewEventBus(128)
		sub := bus.Subscribe(128)
		defer sub.Close()

		sink := &countingResolveSink{}
		outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clock))
		if err != nil {
			t.Fatalf("NewOutboxWorker: %v", err)
		}
		secretStderr := "push failed https://alice:supersecret99@git.example.com/repo.git Bearer tok_secret_xyz ghp_1234567890abcdefghij1234 --token=flagsecret77"
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "fail-1" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: secretStderr}, nil
				}
				if req.Cmd == "fail-2" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "second failure"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithBackend(be),
			flow.WithEventBus(bus),
			flow.WithOutbox(outbox),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-skip-final",
			OriginSessionID: &originSID,
			Title:           "Skip Final Failed",
			Nodes: []flow.NodeSpec{
				{ID: "sf-ok", Kind: flow.NodeKindExec, Title: "OK", PromptSpec: "pass"},
				{ID: "sf-fail-1", Kind: flow.NodeKindExec, Title: "Fail 1", PromptSpec: "fail-1"},
				{ID: "sf-fail-2", Kind: flow.NodeKindExec, Title: "Fail 2", PromptSpec: "fail-2"},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail")
		}

		// Verify outbox payload scrubbed all secrets in recordNodeFailure.
		var outboxPayload string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT payload_json FROM outbox_notifications WHERE external_upsert_key = 'flow_node:sf-fail-1' ORDER BY id DESC LIMIT 1;`,
		).Scan(&outboxPayload); err != nil {
			t.Fatalf("query outbox payload: %v", err)
		}
		for _, rawSecret := range []string{"supersecret99", "tok_secret_xyz", "ghp_1234567890abcdefghij1234", "flagsecret77"} {
			if strings.Contains(outboxPayload, rawSecret) {
				t.Fatalf("outbox payload leaked raw secret %q: %s", rawSecret, outboxPayload)
			}
		}
		if !strings.Contains(outboxPayload, "[REDACTED]") {
			t.Fatalf("outbox payload missing [REDACTED] marker: %s", outboxPayload)
		}

		// Verify AckNode publishes "acked" progress text (not "superseded_done").
		if err := eng.AckNode(ctx, rv.ID, "sf-fail-1"); err != nil {
			t.Fatalf("AckNode(sf-fail-1): %v", err)
		}
		waitEventSummary(t, sub, "flow run-skip-final node sf-fail-1 acked", 5*time.Second)

		// Skipping the first failed node leaves sf-fail-2 unresolved, so run stays failed.
		if err := eng.SkipNode(ctx, rv.ID, "sf-fail-1"); err != nil {
			t.Fatalf("SkipNode(sf-fail-1): %v", err)
		}
		midRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun mid: %v", err)
		}
		if midRV.Status != "failed" {
			t.Fatalf("mid run status = %q, want failed (sf-fail-2 still failed)", midRV.Status)
		}

		// Skipping the last remaining failed node completes the run, auto-dismisses unresolved nodes, and persists milestone.
		clock.Advance(45 * time.Second)
		wantFinished := clock.Now().Unix()
		if err := eng.SkipNode(ctx, rv.ID, "sf-fail-2"); err != nil {
			t.Fatalf("SkipNode(sf-fail-2): %v", err)
		}
		waitEventSummary(t, sub, "flow run-skip-final completed", 5*time.Second)

		finalRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun final: %v", err)
		}
		if finalRV.Status != "completed" {
			t.Fatalf("final run status = %q, want completed", finalRV.Status)
		}
		if finalRV.FinishedAt == nil || *finalRV.FinishedAt != wantFinished {
			t.Fatalf("final finished_at = %v, want %d", finalRV.FinishedAt, wantFinished)
		}
		if n2 := requireNodeByID(t, finalRV, "sf-fail-2"); n2.Status != "skipped" || n2.ResolutionState != flow.ResolutionAutoDismissed {
			t.Fatalf("sf-fail-2 = (status=%q res=%q), want (skipped, auto_dismissed)", n2.Status, n2.ResolutionState)
		}
		wantMilestones := []string{
			"flow run-skip-final created (3 nodes)",
			"flow run-skip-final failed",
			"flow run-skip-final completed",
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantMilestones) {
			t.Fatalf("milestones = %v, want %v", got, wantMilestones)
		}
	})

	t.Run("skip_failed_node_reopens_run_when_downstream_queued_unblocked", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-skip-reopen"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "fail-a1" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "a1 failed"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "a2 ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-skip-reopen",
			OriginSessionID: &originSID,
			Title:           "Skip Reopen",
			Nodes: []flow.NodeSpec{
				{ID: "sr-1", Kind: flow.NodeKindExec, Title: "SR1", PromptSpec: "fail-a1"},
				{ID: "sr-2", Kind: flow.NodeKindExec, Title: "SR2", PromptSpec: "ok-a2", DependsOn: []string{"sr-1"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail at sr-1")
		}
		if err := eng.SkipNode(ctx, rv.ID, "sr-1"); err != nil {
			t.Fatalf("SkipNode(sr-1): %v", err)
		}
		reopened, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun reopened: %v", err)
		}
		if reopened.Status != "queued" || reopened.FinishedAt != nil {
			t.Fatalf("reopened = (status=%q finished=%v), want (queued, nil)", reopened.Status, reopened.FinishedAt)
		}
		wantPreResume := []string{
			"flow run-skip-reopen created (2 nodes)",
			"flow run-skip-reopen failed",
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantPreResume) {
			t.Fatalf("milestones after reopen = %v, want %v", got, wantPreResume)
		}
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}
		doneRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun done: %v", err)
		}
		if doneRV.Status != "completed" || doneRV.FinishedAt == nil {
			t.Fatalf("doneRV = (status=%q finished=%v), want (completed, non-nil)", doneRV.Status, doneRV.FinishedAt)
		}
		if requireNodeByID(t, doneRV, "sr-1").ResolutionState != flow.ResolutionAutoDismissed {
			t.Fatalf("sr-1 resolution = %q, want auto_dismissed", requireNodeByID(t, doneRV, "sr-1").ResolutionState)
		}
		if requireNodeByID(t, doneRV, "sr-2").Status != "done" {
			t.Fatalf("sr-2 status = %q, want done", requireNodeByID(t, doneRV, "sr-2").Status)
		}
	})

	t.Run("skip_node_waits_for_finalizing_active_run", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-skip-wait-fin"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		var f1Attempt atomic.Int32
		startedF1 := make(chan struct{})
		releaseF1 := make(chan struct{})
		be := &funcExecBackend{
			fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				switch req.Cmd {
				case "cmd-f1":
					if f1Attempt.Add(1) == 1 {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "f1 initial fail"}, nil
					}
					close(startedF1)
					select {
					case <-releaseF1:
					case <-runCtx.Done():
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
					}
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "f1 retry ok"}, nil
				default:
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "fail"}, nil
				}
			},
		}

		skipCtx, cancelSkip := context.WithCancel(ctx)
		defer cancelSkip()
		f2ResolveReached := make(chan struct{})
		f3ResolveReached := make(chan struct{})
		sink := &hookResolveSink{
			onResolve: func(key string) {
				switch key {
				case "flow_node:wf-f2":
					cancelSkip()
					close(f2ResolveReached)
				case "flow_node:wf-f3":
					close(f3ResolveReached)
				}
			},
		}
		outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clock))
		if err != nil {
			t.Fatalf("NewOutboxWorker: %v", err)
		}
		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithBackend(be),
			flow.WithOutbox(outbox),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-skip-wait-fin",
			OriginSessionID: &originSID,
			Title:           "Skip Waits Finalizing",
			Nodes: []flow.NodeSpec{
				{ID: "wf-f1", Kind: flow.NodeKindExec, Title: "F1", PromptSpec: "cmd-f1"},
				{ID: "wf-f2", Kind: flow.NodeKindExec, Title: "F2", PromptSpec: "cmd-f2"},
				{ID: "wf-f3", Kind: flow.NodeKindExec, Title: "F3", PromptSpec: "cmd-f3"},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial run to fail")
		}

		// RetryNode holds activeAR with finalizing=true while wf-f1 is blocked.
		retryErrCh := make(chan error, 1)
		go func() {
			_, rerr := eng.RetryNode(ctx, rv.ID, "wf-f1")
			retryErrCh <- rerr
		}()
		waitSignal(t, startedF1, "wf-f1 retry start", 5*time.Second)

		// Cancel skipCtx in Resolve hook so SkipNode deterministically hits select { case <-waitDone: case <-ctx.Done(): } while finalizing.
		if serr := eng.SkipNode(skipCtx, rv.ID, "wf-f2"); !errors.Is(serr, context.Canceled) {
			t.Fatalf("SkipNode(wf-f2) with canceled ctx while finalizing = %v, want context.Canceled", serr)
		}
		waitSignal(t, f2ResolveReached, "wf-f2 resolve reached", 5*time.Second)

		// Start uncanceled SkipNode(wf-f3) which blocks on <-waitDone until RetryNode finishes finalizing.
		skipF3ErrCh := make(chan error, 1)
		go func() {
			skipF3ErrCh <- eng.SkipNode(ctx, rv.ID, "wf-f3")
		}()
		waitSignal(t, f3ResolveReached, "wf-f3 resolve reached", 5*time.Second)

		close(releaseF1)

		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case rerr := <-retryErrCh:
			if rerr != nil {
				t.Fatalf("RetryNode(wf-f1): %v", rerr)
			}
		case <-timer.C:
			t.Fatal("timed out waiting for RetryNode(wf-f1)")
		}
		select {
		case serr := <-skipF3ErrCh:
			if serr != nil {
				t.Fatalf("SkipNode(wf-f3): %v", serr)
			}
		case <-timer.C:
			t.Fatal("timed out waiting for SkipNode(wf-f3)")
		}

		finalRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun final: %v", err)
		}
		if finalRV.Status != "completed" || finalRV.FinishedAt == nil {
			t.Fatalf("finalRV = (status=%q finished=%v), want (completed, non-nil)", finalRV.Status, finalRV.FinishedAt)
		}
		milestones := queryFlowMilestoneSummaries(t, store, originSID, rv.ID)
		completedCount := 0
		for _, m := range milestones {
			if m == "flow run-skip-wait-fin completed" {
				completedCount++
			}
		}
		if completedCount != 1 {
			t.Fatalf("completed milestone count = %d (milestones=%v), want 1", completedCount, milestones)
		}
		if sink.count("flow_node:wf-f2") != 1 || sink.count("flow_node:wf-f3") != 1 {
			t.Fatalf("sink resolve counts = (f2=%d f3=%d), want (1, 1)", sink.count("flow_node:wf-f2"), sink.count("flow_node:wf-f3"))
		}
	})
}

func TestRetryNodeNonLeafWithQueuedDownstreamReopensWithoutFailedMilestone(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)

	t.Run("linear_chain_retry_reopens_to_queued", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-retry-nonleaf"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		var failN1 atomic.Bool
		failN1.Store(true)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "cmd-n1" && failN1.Load() {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "n1 failed"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-retry-nonleaf",
			OriginSessionID: &originSID,
			Title:           "Retry Non-Leaf",
			Nodes: []flow.NodeSpec{
				{ID: "rnl-1", Kind: flow.NodeKindExec, Title: "N1", PromptSpec: "cmd-n1"},
				{ID: "rnl-2", Kind: flow.NodeKindExec, Title: "N2", PromptSpec: "cmd-n2", DependsOn: []string{"rnl-1"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail at rnl-1")
		}
		wantBeforeRetry := []string{
			"flow run-retry-nonleaf created (2 nodes)",
			"flow run-retry-nonleaf failed",
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantBeforeRetry) {
			t.Fatalf("milestones before retry = %v, want %v", got, wantBeforeRetry)
		}

		failN1.Store(false)
		retried, err := eng.RetryNode(ctx, rv.ID, "rnl-1")
		if err != nil {
			t.Fatalf("RetryNode(rnl-1): %v", err)
		}
		if retried.Status != "done" || retried.ResolutionState != flow.ResolutionSuperseded {
			t.Fatalf("retried rnl-1 = (status=%q res=%q), want (done, superseded)", retried.Status, retried.ResolutionState)
		}

		afterRetry, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun after retry: %v", err)
		}
		if afterRetry.Status != "queued" || afterRetry.FinishedAt != nil {
			t.Fatalf("afterRetry = (status=%q finished=%v), want (queued, nil)", afterRetry.Status, afterRetry.FinishedAt)
		}
		var dbStatus string
		var dbFinished sql.NullInt64
		if err := store.Reader().QueryRowContext(ctx, `SELECT status, finished_at FROM flow_runs WHERE id = ?;`, rv.ID).Scan(&dbStatus, &dbFinished); err != nil {
			t.Fatalf("query flow_runs: %v", err)
		}
		if dbStatus != "queued" || dbFinished.Valid {
			t.Fatalf("DB flow_runs = (status=%q finishedValid=%v), want (queued, false)", dbStatus, dbFinished.Valid)
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantBeforeRetry) {
			t.Fatalf("milestones after retry = %v, want zero new failed milestones (%v)", got, wantBeforeRetry)
		}

		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}
		finalRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun final: %v", err)
		}
		if finalRV.Status != "completed" || finalRV.FinishedAt == nil {
			t.Fatalf("finalRV = (status=%q finished=%v), want (completed, non-nil)", finalRV.Status, finalRV.FinishedAt)
		}
	})

	t.Run("select_downstream_with_fail_skippable_sibling_reopens_to_queued", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-retry-sel-reopen"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		var failA1 atomic.Bool
		failA1.Store(true)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				switch req.Cmd {
				case "cmd-a1":
					if failA1.Load() {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "a1 fail"}, nil
					}
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "a1 ok"}, nil
				case "cmd-b1":
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "b1 fail"}, nil
				default:
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
				}
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-retry-sel-reopen",
			OriginSessionID: &originSID,
			Title:           "Retry Select Reopen",
			Nodes: []flow.NodeSpec{
				{ID: "rs-a1", Kind: flow.NodeKindExec, Title: "A1", PromptSpec: "cmd-a1"},
				{ID: "rs-b1", Kind: flow.NodeKindExec, Title: "B1", PromptSpec: "cmd-b1"},
				{ID: "rs-b2", Kind: flow.NodeKindExec, Title: "B2", PromptSpec: "cmd-b2", DependsOn: []string{"rs-b1"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail")
		}
		// Add select node while both branches are failed; stays failed until rs-a1 is retried.
		if afterAdd, _, aerr := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
			{ID: "rs-sel", Kind: flow.NodeKindSelect, Title: "Sel", DependsOn: []string{"rs-a1", "rs-b2"}},
		}, nil); aerr != nil {
			t.Fatalf("AddNodes(rs-sel): %v", aerr)
		} else if afterAdd.Status != "failed" {
			t.Fatalf("afterAdd status = %q, want failed (both branches blocked)", afterAdd.Status)
		}

		failA1.Store(false)
		if _, err := eng.RetryNode(ctx, rv.ID, "rs-a1"); err != nil {
			t.Fatalf("RetryNode(rs-a1): %v", err)
		}
		afterRetry, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun after retry: %v", err)
		}
		if afterRetry.Status != "queued" || afterRetry.FinishedAt != nil {
			t.Fatalf("afterRetry = (status=%q finished=%v), want (queued, nil)", afterRetry.Status, afterRetry.FinishedAt)
		}
		wantMilestones := []string{
			"flow run-retry-sel-reopen created (3 nodes)",
			"flow run-retry-sel-reopen failed",
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantMilestones) {
			t.Fatalf("milestones after retry = %v, want %v", got, wantMilestones)
		}
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}
		doneRV, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun done: %v", err)
		}
		if doneRV.Status != "completed" {
			t.Fatalf("doneRV status = %q, want completed", doneRV.Status)
		}
	})

	t.Run("retry_leaving_zero_unblocked_queued_nodes_marks_failed", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		originSID := "sess-retry-still-blocked"
		seedOriginSessionForFlowTest(t, store, base, originSID, t0.Unix())

		var failX1 atomic.Bool
		failX1.Store(true)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				if req.Cmd == "cmd-x1" && failX1.Load() {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "x1 fail"}, nil
				}
				if req.Cmd == "cmd-x2" {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "x2 fail"}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:              "run-retry-still-blocked",
			OriginSessionID: &originSID,
			Title:           "Retry Still Blocked",
			Nodes: []flow.NodeSpec{
				{ID: "sb-x1", Kind: flow.NodeKindExec, Title: "X1", PromptSpec: "cmd-x1"},
				{ID: "sb-x2", Kind: flow.NodeKindExec, Title: "X2", PromptSpec: "cmd-x2"},
				{ID: "sb-x3", Kind: flow.NodeKindExec, Title: "X3", PromptSpec: "cmd-x3", DependsOn: []string{"sb-x1", "sb-x2"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial run to fail")
		}
		failX1.Store(false)
		if _, err := eng.RetryNode(ctx, rv.ID, "sb-x1"); err != nil {
			t.Fatalf("RetryNode(sb-x1): %v", err)
		}
		afterRetry, err := eng.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if afterRetry.Status != "failed" || afterRetry.FinishedAt == nil {
			t.Fatalf("afterRetry = (status=%q finished=%v), want (failed, non-nil)", afterRetry.Status, afterRetry.FinishedAt)
		}
		wantMilestones := []string{
			"flow run-retry-still-blocked created (3 nodes)",
			"flow run-retry-still-blocked failed",
			"flow run-retry-still-blocked failed",
		}
		if got := queryFlowMilestoneSummaries(t, store, originSID, rv.ID); !slices.Equal(got, wantMilestones) {
			t.Fatalf("milestones = %v, want %v", got, wantMilestones)
		}
	})
}

func TestAddNodesSelectJoiningExistingQueuedIntermediateReopensAndCompletes(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 3, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store := openIsolatedFlowTestStore(t, clock)

	be := &funcExecBackend{
		fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			if req.Cmd == "fail-probe" {
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "probe failed"}, nil
			}
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "probe passed"}, nil
		},
	}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-existing-hop-select",
		Title: "Existing Queued Hop Select",
		Nodes: []flow.NodeSpec{
			{ID: "eh-fail", Kind: flow.NodeKindExec, Title: "Fail Root", PromptSpec: "fail-probe"},
			{ID: "eh-hop", Kind: flow.NodeKindExec, Title: "Existing Queued Hop", PromptSpec: "must-not-run", DependsOn: []string{"eh-fail"}},
			{ID: "eh-pass", Kind: flow.NodeKindExec, Title: "Pass Branch", PromptSpec: "pass-probe"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
		t.Fatal("expected initial run to fail on eh-fail")
	}
	beforeAdd, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun before add: %v", err)
	}
	if beforeAdd.Status != "failed" || requireNodeByID(t, beforeAdd, "eh-hop").Status != "queued" {
		t.Fatalf("beforeAdd = (status=%q eh-hop=%q), want (failed, queued)", beforeAdd.Status, requireNodeByID(t, beforeAdd, "eh-hop").Status)
	}

	afterAdd, injectedLive, err := eng.AddNodes(ctx, rv.ID, []flow.NodeSpec{
		{ID: "eh-sel", Kind: flow.NodeKindSelect, Title: "Join Select", DependsOn: []string{"eh-hop", "eh-pass"}},
	}, nil)
	if err != nil {
		t.Fatalf("AddNodes(eh-sel): %v", err)
	}
	if injectedLive {
		t.Fatal("injectedLive = true on failed run, want false")
	}
	if afterAdd.Status != "queued" || afterAdd.FinishedAt != nil || afterAdd.TotalWaves != 3 {
		t.Fatalf("afterAdd = (status=%q finished=%v totalWaves=%d), want (queued, nil, 3)", afterAdd.Status, afterAdd.FinishedAt, afterAdd.TotalWaves)
	}

	callsBeforeResume := be.calls.Load()
	if err := eng.ResumeRun(ctx, rv.ID); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}
	if be.calls.Load() != callsBeforeResume {
		t.Fatalf("ResumeRun executed %d nodes on failed branch, want 0", be.calls.Load()-callsBeforeResume)
	}

	finalRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun final: %v", err)
	}
	if finalRV.Status != "completed" || finalRV.FinishedAt == nil {
		t.Fatalf("finalRV = (status=%q finished=%v), want (completed, non-nil)", finalRV.Status, finalRV.FinishedAt)
	}
	if hop := requireNodeByID(t, finalRV, "eh-hop"); hop.Status != "skipped" || hop.ErrorSummary != "["+flow.SkipActorAutoCascade+"] upstream probe failed" || hop.ResolutionState != flow.ResolutionSuperseded {
		t.Fatalf("eh-hop = (status=%q err=%q res=%q), want (skipped, [auto_cascade] upstream probe failed, superseded)", hop.Status, hop.ErrorSummary, hop.ResolutionState)
	}
	if pf := requireNodeByID(t, finalRV, "eh-fail"); pf.Status != "failed" || pf.ResolutionState != flow.ResolutionSuperseded {
		t.Fatalf("eh-fail = (status=%q res=%q), want (failed, superseded)", pf.Status, pf.ResolutionState)
	}
	selNode := requireNodeByID(t, finalRV, "eh-sel")
	if selNode.Status != "done" {
		t.Fatalf("eh-sel status = %q, want done", selNode.Status)
	}
	var verdict gate.SelectionResult
	if err := json.Unmarshal([]byte(selNode.ReviewVerdictJSON), &verdict); err != nil {
		t.Fatalf("unmarshal eh-sel verdict: %v", err)
	}
	if verdict.ChosenID != "eh-pass" || !verdict.ZeroToken {
		t.Fatalf("eh-sel verdict = %+v, want ChosenID=eh-pass ZeroToken=true", verdict)
	}
}

func TestRetrySkippedNodeClearsCompletedOrderWhileRunningAndOnFailure(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store := openIsolatedFlowTestStore(t, clock)

	var attempt atomic.Int32
	startedRetryFail := make(chan struct{})
	releaseRetryFail := make(chan struct{})
	be := &funcExecBackend{
		fn: func(runCtx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
			if req.Cmd == "cmd-n1" {
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "n1 ok"}, nil
			}
			switch attempt.Add(1) {
			case 1:
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "initial fail"}, nil
			case 2:
				close(startedRetryFail)
				select {
				case <-releaseRetryFail:
				case <-runCtx.Done():
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled}, nil
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 2, Stderr: "retry fail"}, nil
			default:
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "retry pass"}, nil
			}
		},
	}
	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAutoRepair(false))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		ID:    "run-retry-skipped-order",
		Title: "Retry Skipped CompletedOrder",
		Nodes: []flow.NodeSpec{
			{ID: "rso-1", Kind: flow.NodeKindExec, Title: "N1", PromptSpec: "cmd-n1"},
			{ID: "rso-2", Kind: flow.NodeKindExec, Title: "N2", PromptSpec: "cmd-n2", DependsOn: []string{"rso-1"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
		t.Fatal("expected initial ExecuteRun to fail at rso-2")
	}
	if err := eng.SkipNode(ctx, rv.ID, "rso-2"); err != nil {
		t.Fatalf("SkipNode(rso-2): %v", err)
	}
	skippedRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after skip: %v", err)
	}
	n2Skipped := requireNodeByID(t, skippedRV, "rso-2")
	if n2Skipped.Status != "skipped" || n2Skipped.CompletedOrder == nil || *n2Skipped.CompletedOrder != 2 {
		t.Fatalf("rso-2 after skip = (status=%q completed_order=%v), want (skipped, 2)", n2Skipped.Status, n2Skipped.CompletedOrder)
	}

	retryCh := make(chan error, 1)
	go func() {
		_, rerr := eng.RetryNode(ctx, rv.ID, "rso-2")
		retryCh <- rerr
	}()
	waitSignal(t, startedRetryFail, "rso-2 retry running", 5*time.Second)

	// While running, completed_order MUST be NULL in SQLite and GetRun.
	var runStatusDB string
	var runOrderDB sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, completed_order FROM flow_nodes WHERE id = 'rso-2' AND run_id = ?;`, rv.ID,
	).Scan(&runStatusDB, &runOrderDB); err != nil {
		t.Fatalf("query running rso-2: %v", err)
	}
	if runStatusDB != "running" || runOrderDB.Valid {
		t.Fatalf("while running rso-2 = (status=%q completed_order_valid=%v val=%d), want (running, false)", runStatusDB, runOrderDB.Valid, runOrderDB.Int64)
	}

	close(releaseRetryFail)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case rerr := <-retryCh:
		if rerr == nil {
			t.Fatal("expected failed retry error for rso-2")
		}
	case <-timer.C:
		t.Fatal("timed out waiting for failing RetryNode(rso-2)")
	}

	// After failure, completed_order MUST remain NULL in SQLite and GetRun.
	var failStatusDB string
	var failOrderDB sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, completed_order FROM flow_nodes WHERE id = 'rso-2' AND run_id = ?;`, rv.ID,
	).Scan(&failStatusDB, &failOrderDB); err != nil {
		t.Fatalf("query failed rso-2: %v", err)
	}
	if failStatusDB != "failed" || failOrderDB.Valid {
		t.Fatalf("after failed retry rso-2 = (status=%q completed_order_valid=%v val=%d), want (failed, false)", failStatusDB, failOrderDB.Valid, failOrderDB.Int64)
	}
	failedRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after failed retry: %v", err)
	}
	if n2Failed := requireNodeByID(t, failedRV, "rso-2"); n2Failed.Status != "failed" || n2Failed.CompletedOrder != nil {
		t.Fatalf("GetRun rso-2 after fail = (status=%q completed_order=%v), want (failed, nil)", n2Failed.Status, n2Failed.CompletedOrder)
	}

	// Retrying to success reassigns a fresh Zone-0 completed_order.
	doneNV, err := eng.RetryNode(ctx, rv.ID, "rso-2")
	if err != nil {
		t.Fatalf("RetryNode(rso-2) pass: %v", err)
	}
	if doneNV.Status != "done" || doneNV.CompletedOrder == nil || *doneNV.CompletedOrder != 2 {
		t.Fatalf("rso-2 after passing retry = (status=%q completed_order=%v), want (done, 2)", doneNV.Status, doneNV.CompletedOrder)
	}
}

func TestCreateRunRejectsSelectFewerThanTwoUpstreamsAndProjectlessAgentExecSharesScratch(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 5, 0, 0, 0, time.UTC)

	t.Run("create_run_rejects_select_with_fewer_than_two_upstreams", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		_, store := openIsolatedFlowTestStore(t, clock)
		be := &funcExecBackend{}
		agents := &funcAgentRunner{}
		eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithBackend(be), flow.WithAgentRunner(agents))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		zeroCounts := flowTableCounts{}
		if got := countFlowTables(t, store); got != zeroCounts {
			t.Fatalf("initial counts = %+v, want all zero", got)
		}

		cases := []struct {
			name string
			spec flow.RunSpec
		}{
			{
				name: "zero_upstreams",
				spec: flow.RunSpec{
					ID:    "run-bad-sel-0",
					Title: "Select 0 Upstreams",
					Nodes: []flow.NodeSpec{
						{ID: "sel-0", Kind: flow.NodeKindSelect, Title: "Sel 0"},
					},
				},
			},
			{
				name: "one_upstream",
				spec: flow.RunSpec{
					ID:    "run-bad-sel-1",
					Title: "Select 1 Upstream",
					Nodes: []flow.NodeSpec{
						{ID: "up-1", Kind: flow.NodeKindExec, Title: "Up 1", PromptSpec: "echo ok"},
						{ID: "sel-1", Kind: flow.NodeKindSelect, Title: "Sel 1", DependsOn: []string{"up-1"}},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, cerr := eng.CreateRun(ctx, tc.spec); !errors.Is(cerr, flow.ErrInvalidNodeSpec) {
					t.Fatalf("CreateRun err = %v, want errors.Is(_, ErrInvalidNodeSpec)", cerr)
				}
				if got := countFlowTables(t, store); got != zeroCounts {
					t.Fatalf("SQLite row counts after rejected CreateRun = %+v, want %+v", got, zeroCounts)
				}
				if be.calls.Load() != 0 || agents.calls.Load() != 0 {
					t.Fatalf("side-effect calls after rejection = (exec=%d agent=%d), want (0, 0)", be.calls.Load(), agents.calls.Load())
				}
			})
		}
	})

	t.Run("projectless_agent_exec_share_same_scratch_dir", func(t *testing.T) {
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		wtRoot := filepath.Join(base, "worktrees")
		wantScratch := filepath.Clean(filepath.Join(wtRoot, "_scratch", "run-projless-chain-ag1"))

		var mu sync.Mutex
		var agentWT, execWT, execReadContent string

		agents := &funcAgentRunner{
			fn: func(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
				mu.Lock()
				agentWT = req.WorktreePath
				mu.Unlock()
				info, serr := os.Stat(req.WorktreePath)
				if serr != nil || !info.IsDir() {
					return flow.AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: fmt.Sprintf("missing scratch dir %q: %v", req.WorktreePath, serr)}, fmt.Errorf("missing scratch dir %q: %w", req.WorktreePath, serr)
				}
				if werr := os.WriteFile(filepath.Join(req.WorktreePath, "handoff.txt"), []byte("agent-to-exec-scratch\n"), 0o600); werr != nil {
					return flow.AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: werr.Error()}, werr
				}
				return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "agent scratch wrote handoff"}, nil
			},
		}
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				raw, rerr := os.ReadFile(filepath.Join(req.WorktreePath, "handoff.txt"))
				if rerr != nil {
					return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("read handoff.txt in %q: %v", req.WorktreePath, rerr)}, nil
				}
				mu.Lock()
				execWT = req.WorktreePath
				execReadContent = string(raw)
				mu.Unlock()
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "exec read handoff"}, nil
			},
		}

		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithWorktreesRoot(wtRoot),
			flow.WithAgentRunner(agents),
			flow.WithBackend(be),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:    "run-projless-chain",
			Title: "Projectless Agent To Exec",
			Nodes: []flow.NodeSpec{
				{ID: "ag1", Kind: flow.NodeKindAgent, ProjectID: "", RepoPath: "", Title: "Scratch Agent", PromptSpec: "write file"},
				{ID: "ex1", Kind: flow.NodeKindExec, ProjectID: "", RepoPath: "", Title: "Scratch Exec", PromptSpec: "cat handoff.txt", DependsOn: []string{"ag1"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		doneRV, err := eng.ExecuteRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if doneRV.Status != "completed" {
			t.Fatalf("run status = %q, want completed", doneRV.Status)
		}
		mu.Lock()
		gotAgentWT, gotExecWT, gotContent := agentWT, execWT, execReadContent
		mu.Unlock()
		if gotAgentWT != wantScratch {
			t.Fatalf("agent WorktreePath = %q, want %q", gotAgentWT, wantScratch)
		}
		if gotExecWT != wantScratch {
			t.Fatalf("exec WorktreePath = %q, want shared %q", gotExecWT, wantScratch)
		}
		if gotContent != "agent-to-exec-scratch\n" {
			t.Fatalf("exec read handoff.txt = %q, want %q", gotContent, "agent-to-exec-scratch\n")
		}
		agView := requireNodeByID(t, doneRV, "ag1")
		exView := requireNodeByID(t, doneRV, "ex1")
		if agView.WorktreePath != wantScratch || exView.WorktreePath != wantScratch || agView.ProjectID != nil || exView.ProjectID != nil {
			t.Fatalf("persisted views = (agWT=%q exWT=%q agProj=%v exProj=%v), want (%q, %q, nil, nil)", agView.WorktreePath, exView.WorktreePath, agView.ProjectID, exView.ProjectID, wantScratch, wantScratch)
		}
	})
}

func TestSelectNodeWorktreeBarrierMultiProject(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)

	setupMultiProj := func(t *testing.T) (string, string, string, string, *db.Store, *config.FakeClock) {
		t.Helper()
		clock := config.NewFakeClock(t0)
		base, store := openIsolatedFlowTestStore(t, clock)
		repoA := filepath.Join(base, "repo-a")
		repoB := filepath.Join(base, "repo-b")
		initGitRepoForFlowTest(t, repoA)
		initGitRepoForFlowTest(t, repoB)
		wtRoot := filepath.Join(base, "worktrees")
		for _, p := range []struct {
			id, mono, name, root string
		}{
			{"proj-a", "PA", "Project A", repoA},
			{"proj-b", "PB", "Project B", repoB},
		} {
			if _, err := store.Writer().ExecContext(ctx,
				`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES (?, ?, 'app', ?, ?, '[]', 'aqua', ?);`,
				p.id, p.mono, p.name, p.root, clock.Now().Unix(),
			); err != nil {
				t.Fatalf("seed project %s: %v", p.id, err)
			}
		}
		return base, repoA, repoB, wtRoot, store, clock
	}

	t.Run("failed_probe_zero_token_select_blocks_losing_branch", func(t *testing.T) {
		_, repoA, repoB, wtRoot, store, clock := setupMultiProj(t)

		var mu sync.Mutex
		agentWT := make(map[string]string)
		execWT := make(map[string]string)

		agents := &funcAgentRunner{
			fn: func(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
				mu.Lock()
				agentWT[req.NodeID] = req.WorktreePath
				mu.Unlock()
				switch req.NodeID {
				case "prep-a1":
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "loser_a.txt"), []byte("loser-a\n"), 0o600); err != nil {
						return flow.AgentNodeResult{}, err
					}
					return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "prep-a1 done"}, nil
				case "probe-1":
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "probe1_loser.txt"), []byte("loser\n"), 0o600); err != nil {
						return flow.AgentNodeResult{}, err
					}
					return flow.AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "probe-1 failed"}, errors.New("probe-1 failed")
				case "probe-2":
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "probe2_winner.txt"), []byte("winner\n"), 0o600); err != nil {
						return flow.AgentNodeResult{}, err
					}
					return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "probe-2 ok"}, nil
				default:
					return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
				}
			},
		}

		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				mu.Lock()
				execWT[req.Cmd] = req.WorktreePath
				mu.Unlock()
				switch req.Cmd {
				case "cmd-verify-b":
					if _, err := os.Stat(filepath.Join(req.WorktreePath, "probe2_winner.txt")); err != nil {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("missing winner marker in %q: %v", req.WorktreePath, err)}, nil
					}
					if _, err := os.Stat(filepath.Join(req.WorktreePath, "probe1_loser.txt")); !errors.Is(err, os.ErrNotExist) {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("unexpected loser marker in %q", req.WorktreePath)}, nil
					}
				case "cmd-verify-a":
					if _, err := os.Stat(filepath.Join(req.WorktreePath, "loser_a.txt")); !errors.Is(err, os.ErrNotExist) {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("unexpected losing branch proj-a marker in %q", req.WorktreePath)}, nil
					}
					if _, err := os.Stat(filepath.Join(req.WorktreePath, "probe2_winner.txt")); !errors.Is(err, os.ErrNotExist) {
						return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: fmt.Sprintf("unexpected proj-b winner marker in %q", req.WorktreePath)}, nil
					}
				}
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}

		selStub := &funcSelector{
			fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
				return gate.SelectionResult{}, errors.New("selector must not be invoked when only 1 candidate passes")
			},
		}

		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithWorktreesRoot(wtRoot),
			flow.WithAgentRunner(agents),
			flow.WithBackend(be),
			flow.WithSelector(selStub),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		primaryProj := "proj-a"
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:               "run-sel-barrier-fail",
			PrimaryProjectID: &primaryProj,
			LinkedProjectIDs: []string{"proj-b"},
			Title:            "Multi-Project Select Barrier (Failed Probe)",
			Nodes: []flow.NodeSpec{
				{ID: "prep-a1", Kind: flow.NodeKindAgent, ProjectID: "proj-a", RepoPath: repoA, Title: "Losing Branch Prep A", PromptSpec: "prep-a1"},
				{ID: "probe-1", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 1 (fail)", PromptSpec: "probe-1", DependsOn: []string{"prep-a1"}},
				{ID: "probe-2", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 2 (win)", PromptSpec: "probe-2"},
				{ID: "sel", Kind: flow.NodeKindSelect, ProjectID: "proj-a", RepoPath: repoA, Title: "Select Winner", DependsOn: []string{"probe-1", "probe-2"}},
				{ID: "verify-b", Kind: flow.NodeKindExec, ProjectID: "proj-b", RepoPath: repoB, Title: "Verify B", PromptSpec: "cmd-verify-b", DependsOn: []string{"sel"}},
				{ID: "verify-a", Kind: flow.NodeKindExec, ProjectID: "proj-a", RepoPath: repoA, Title: "Verify A", PromptSpec: "cmd-verify-a", DependsOn: []string{"sel"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		doneRV, err := eng.ExecuteRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if doneRV.Status != "completed" {
			t.Fatalf("run status = %q, want completed", doneRV.Status)
		}
		if selStub.calls.Load() != 0 {
			t.Fatalf("selector calls = %d, want 0 (zero-token single passing candidate)", selStub.calls.Load())
		}

		mu.Lock()
		prepA1WT := agentWT["prep-a1"]
		probe1WT := agentWT["probe-1"]
		probe2WT := agentWT["probe-2"]
		gotVerifyBWT := execWT["cmd-verify-b"]
		gotVerifyAWT := execWT["cmd-verify-a"]
		mu.Unlock()

		wantProbe1WT := filepath.Join(wtRoot, "proj-b", rv.ID+"-probe-1")
		wantProbe2WT := filepath.Join(wtRoot, "proj-b", rv.ID+"-probe-2")
		if probe1WT != wantProbe1WT || probe2WT != wantProbe2WT || prepA1WT == "" {
			t.Fatalf("allocated agent worktrees = (prep-a1=%q probe-1=%q probe-2=%q), want probe-1=%q probe-2=%q", prepA1WT, probe1WT, probe2WT, wantProbe1WT, wantProbe2WT)
		}
		if gotVerifyBWT != probe2WT {
			t.Fatalf("verify-b worktree = %q, want winning probe-2 worktree %q (must not inherit failed probe-1 %q)", gotVerifyBWT, probe2WT, probe1WT)
		}
		if gotVerifyAWT != repoA {
			t.Fatalf("verify-a worktree = %q, want repoA %q (must not inherit losing prep-a1 %q or proj-b winner %q)", gotVerifyAWT, repoA, prepA1WT, probe2WT)
		}

		selNode := requireNodeByID(t, doneRV, "sel")
		var verdict gate.SelectionResult
		if err := json.Unmarshal([]byte(selNode.ReviewVerdictJSON), &verdict); err != nil {
			t.Fatalf("unmarshal sel review_verdict_json: %v", err)
		}
		if verdict.ChosenID != "probe-2" || !verdict.ZeroToken {
			t.Fatalf("sel verdict = %+v, want ChosenID=probe-2 ZeroToken=true", verdict)
		}

		engReload, err := flow.NewFlowEngine(store, flow.WithClock(clock))
		if err != nil {
			t.Fatalf("NewFlowEngine reload: %v", err)
		}
		reloaded, err := engReload.GetRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("GetRun reload: %v", err)
		}
		if reloaded.PrimaryProjectID == nil || *reloaded.PrimaryProjectID != "proj-a" {
			t.Fatalf("reloaded PrimaryProjectID = %v, want proj-a", reloaded.PrimaryProjectID)
		}
		if vb := requireNodeByID(t, reloaded, "verify-b"); vb.WorktreePath != probe2WT || vb.Status != "done" {
			t.Fatalf("persisted verify-b = (status=%q wt=%q), want (done, %q)", vb.Status, vb.WorktreePath, probe2WT)
		}
		if va := requireNodeByID(t, reloaded, "verify-a"); va.WorktreePath != repoA || va.Status != "done" {
			t.Fatalf("persisted verify-a = (status=%q wt=%q), want (done, %q)", va.Status, va.WorktreePath, repoA)
		}
	})

	t.Run("selector_picks_probe2_when_both_pass_blocks_losing_probe1", func(t *testing.T) {
		_, repoA, repoB, wtRoot, store, clock := setupMultiProj(t)

		var mu sync.Mutex
		agentWT := make(map[string]string)
		execWT := make(map[string]string)

		agents := &funcAgentRunner{
			fn: func(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
				mu.Lock()
				agentWT[req.NodeID] = req.WorktreePath
				mu.Unlock()
				if err := os.WriteFile(filepath.Join(req.WorktreePath, req.NodeID+".marker"), []byte(req.NodeID+"\n"), 0o600); err != nil {
					return flow.AgentNodeResult{}, err
				}
				return flow.AgentNodeResult{SessionID: req.SessionID, Summary: req.NodeID + " ok"}, nil
			},
		}

		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				mu.Lock()
				execWT[req.Cmd] = req.WorktreePath
				mu.Unlock()
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}

		selStub := &funcSelector{
			fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
				return gate.SelectionResult{
					ChosenID:    "probe-2",
					ChosenLabel: "B",
					LabelMap:    map[string]string{"A": "probe-1", "B": "probe-2"},
					Why:         "probe-2 is stronger",
					ZeroToken:   false,
				}, nil
			},
		}

		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithWorktreesRoot(wtRoot),
			flow.WithAgentRunner(agents),
			flow.WithBackend(be),
			flow.WithSelector(selStub),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		primaryProj := "proj-a"
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:               "run-sel-barrier-pick",
			PrimaryProjectID: &primaryProj,
			LinkedProjectIDs: []string{"proj-b"},
			Title:            "Multi-Project Select Barrier (Picked Probe 2)",
			Nodes: []flow.NodeSpec{
				{ID: "probe-1", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 1 (loses)", PromptSpec: "probe-1"},
				{ID: "probe-2", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 2 (wins)", PromptSpec: "probe-2"},
				{ID: "sel", Kind: flow.NodeKindSelect, ProjectID: "proj-a", RepoPath: repoA, Title: "Select Winner", DependsOn: []string{"probe-1", "probe-2"}},
				{ID: "verify-b", Kind: flow.NodeKindExec, ProjectID: "proj-b", RepoPath: repoB, Title: "Verify B", PromptSpec: "cmd-verify-b", DependsOn: []string{"sel"}},
				{ID: "verify-a", Kind: flow.NodeKindExec, ProjectID: "proj-a", RepoPath: repoA, Title: "Verify A", PromptSpec: "cmd-verify-a", DependsOn: []string{"sel"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		doneRV, err := eng.ExecuteRun(ctx, rv.ID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if doneRV.Status != "completed" {
			t.Fatalf("run status = %q, want completed", doneRV.Status)
		}
		if selStub.calls.Load() != 1 {
			t.Fatalf("selector calls = %d, want 1", selStub.calls.Load())
		}

		mu.Lock()
		probe1WT := agentWT["probe-1"]
		probe2WT := agentWT["probe-2"]
		gotVerifyBWT := execWT["cmd-verify-b"]
		gotVerifyAWT := execWT["cmd-verify-a"]
		mu.Unlock()

		if probe1WT == "" || probe2WT == "" || probe1WT == probe2WT {
			t.Fatalf("expected distinct non-empty probe worktrees, got probe-1=%q probe-2=%q", probe1WT, probe2WT)
		}
		if gotVerifyBWT != probe2WT {
			t.Fatalf("verify-b worktree = %q, want winning probe-2 worktree %q (not losing probe-1 %q)", gotVerifyBWT, probe2WT, probe1WT)
		}
		if gotVerifyAWT != repoA {
			t.Fatalf("verify-a worktree = %q, want repoA %q (not probe-1 %q or probe-2 %q)", gotVerifyAWT, repoA, probe1WT, probe2WT)
		}
	})

	t.Run("skipped_select_without_chosen_id_does_not_traverse_unselected_parents", func(t *testing.T) {
		_, repoA, repoB, wtRoot, store, clock := setupMultiProj(t)

		var mu sync.Mutex
		agentWT := make(map[string]string)
		execWT := make(map[string]string)

		agents := &funcAgentRunner{
			fn: func(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
				mu.Lock()
				agentWT[req.NodeID] = req.WorktreePath
				mu.Unlock()
				return flow.AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: req.NodeID + " failed"}, errors.New(req.NodeID + " failed")
			},
		}
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				mu.Lock()
				execWT[req.Cmd] = req.WorktreePath
				mu.Unlock()
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}

		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithWorktreesRoot(wtRoot),
			flow.WithAgentRunner(agents),
			flow.WithBackend(be),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		primaryProj := "proj-a"
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:               "run-sel-barrier-nochoice",
			PrimaryProjectID: &primaryProj,
			LinkedProjectIDs: []string{"proj-b"},
			Title:            "Select Barrier Without ChosenID",
			Nodes: []flow.NodeSpec{
				{ID: "probe-1", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 1 (fail)", PromptSpec: "probe-1"},
				{ID: "probe-2", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 2 (fail)", PromptSpec: "probe-2"},
				{ID: "sel", Kind: flow.NodeKindSelect, ProjectID: "proj-a", RepoPath: repoA, Title: "Select Barrier", DependsOn: []string{"probe-1", "probe-2"}},
				{ID: "verify-b", Kind: flow.NodeKindExec, ProjectID: "proj-b", RepoPath: repoB, Title: "Verify B", PromptSpec: "cmd-verify-b", DependsOn: []string{"sel"}},
				{ID: "verify-a", Kind: flow.NodeKindExec, ProjectID: "proj-a", RepoPath: repoA, Title: "Verify A", PromptSpec: "cmd-verify-a", DependsOn: []string{"sel"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, rv.ID); err == nil {
			t.Fatal("expected initial ExecuteRun to fail when both probes fail")
		}
		if err := eng.SkipNode(ctx, rv.ID, "sel"); err != nil {
			t.Fatalf("SkipNode(sel): %v", err)
		}
		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}

		mu.Lock()
		probe1WT := agentWT["probe-1"]
		probe2WT := agentWT["probe-2"]
		gotVerifyBWT := execWT["cmd-verify-b"]
		gotVerifyAWT := execWT["cmd-verify-a"]
		mu.Unlock()

		if probe1WT == "" || probe2WT == "" {
			t.Fatalf("expected failed probes to have allocated worktrees, got probe-1=%q probe-2=%q", probe1WT, probe2WT)
		}
		if gotVerifyBWT != repoB {
			t.Fatalf("verify-b after skipped select = %q, want repoB %q (must not traverse failed probe-1 %q or probe-2 %q)", gotVerifyBWT, repoB, probe1WT, probe2WT)
		}
		if gotVerifyAWT != repoA {
			t.Fatalf("verify-a after skipped select = %q, want repoA %q", gotVerifyAWT, repoA)
		}
	})

	t.Run("no_chosen_id_select_uses_matching_wt_as_barrier", func(t *testing.T) {
		base, repoA, repoB, wtRoot, store, clock := setupMultiProj(t)

		wtSelA := filepath.Join(base, "legacy-sel-a")
		wtProbe1 := filepath.Join(base, "legacy-probe-1")
		wtProbe2 := filepath.Join(base, "legacy-probe-2")
		for _, d := range []string{wtSelA, wtProbe1, wtProbe2} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}

		var mu sync.Mutex
		execWT := make(map[string]string)
		be := &funcExecBackend{
			fn: func(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
				mu.Lock()
				execWT[req.Cmd] = req.WorktreePath
				mu.Unlock()
				return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, ExitCode: 0, Output: "ok"}, nil
			},
		}

		eng, err := flow.NewFlowEngine(store,
			flow.WithClock(clock),
			flow.WithWorktreesRoot(wtRoot),
			flow.WithBackend(be),
			flow.WithAutoRepair(false),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		primaryProj := "proj-a"
		rv, err := eng.CreateRun(ctx, flow.RunSpec{
			ID:               "run-sel-barrier-legacy",
			PrimaryProjectID: &primaryProj,
			LinkedProjectIDs: []string{"proj-b"},
			Title:            "Legacy Select Without Verdict Barrier",
			Nodes: []flow.NodeSpec{
				{ID: "probe-1", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 1", PromptSpec: "probe-1"},
				{ID: "probe-2", Kind: flow.NodeKindAgent, ProjectID: "proj-b", RepoPath: repoB, Title: "Probe 2", PromptSpec: "probe-2"},
				{ID: "sel", Kind: flow.NodeKindSelect, ProjectID: "proj-a", RepoPath: repoA, Title: "Legacy Select", DependsOn: []string{"probe-1", "probe-2"}},
				{ID: "verify-b", Kind: flow.NodeKindExec, ProjectID: "proj-b", RepoPath: repoB, Title: "Verify B", PromptSpec: "cmd-verify-b", DependsOn: []string{"sel"}},
				{ID: "verify-a", Kind: flow.NodeKindExec, ProjectID: "proj-a", RepoPath: repoA, Title: "Verify A", PromptSpec: "cmd-verify-a", DependsOn: []string{"sel"}},
			},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		for _, u := range []struct {
			id, wt string
		}{
			{"probe-1", wtProbe1},
			{"probe-2", wtProbe2},
			{"sel", wtSelA},
		} {
			if _, err := store.Writer().ExecContext(ctx,
				`UPDATE flow_nodes SET status = 'done', worktree_path = ?, review_verdict_json = NULL, updated_at = ? WHERE id = ? AND run_id = ?;`,
				u.wt, clock.Now().Unix(), u.id, rv.ID,
			); err != nil {
				t.Fatalf("seed legacy done node %s: %v", u.id, err)
			}
		}

		if err := eng.ResumeRun(ctx, rv.ID); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}

		mu.Lock()
		gotVerifyBWT := execWT["cmd-verify-b"]
		gotVerifyAWT := execWT["cmd-verify-a"]
		mu.Unlock()

		if gotVerifyAWT != wtSelA {
			t.Fatalf("verify-a worktree = %q, want matching legacy select worktree %q", gotVerifyAWT, wtSelA)
		}
		if gotVerifyBWT != repoB {
			t.Fatalf("verify-b worktree = %q, want repoB %q (must not traverse unselected probe-1 %q or probe-2 %q)", gotVerifyBWT, repoB, wtProbe1, wtProbe2)
		}
	})
}
