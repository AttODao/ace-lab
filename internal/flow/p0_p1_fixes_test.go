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
			name:  "duplicate_global_node_id_from_other_run",
			runID: baseRun.ID,
			nodes: []flow.NodeSpec{
				{ID: "other-global-1", Kind: flow.NodeKindExec, Title: "Dup Global", PromptSpec: "ok"},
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
			if nv.Status != "skipped" || nv.ErrorSummary != "upstream probe failed" || nv.ResolutionState != flow.ResolutionSuperseded {
				t.Fatalf("node %s = (status=%q err=%q res=%q), want (skipped, upstream probe failed, superseded)", hopID, nv.Status, nv.ErrorSummary, nv.ResolutionState)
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
