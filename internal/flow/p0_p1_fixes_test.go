package flow_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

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
