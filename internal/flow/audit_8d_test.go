package flow_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
)

type customWTExecutor struct {
	wt string
}

func (c *customWTExecutor) Kind() string { return "custom_wt" }
func (c *customWTExecutor) Execute(ctx context.Context, nctx flow.NodeExecContext) flow.NodeOutcome {
	if err := nctx.RecordWorktree(ctx, c.wt); err != nil {
		return flow.NodeOutcome{Status: "failed", Err: err}
	}
	return flow.NodeOutcome{Status: "done"}
}
func (c *customWTExecutor) Steer(context.Context, string, flow.NodeView, string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, flow.ErrNodeNotSteerable
}
func (c *customWTExecutor) Stop(context.Context, string, flow.NodeView) error { return nil }

type recordingExecBackend struct {
	mu       sync.Mutex
	seenWT   string
	seenArgv []string
	seenEnv  map[string]string
	blockCh  chan struct{}
	started  chan struct{}
	failOnce bool
}

func (b *recordingExecBackend) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	b.seenWT = req.WorktreePath
	b.seenArgv = append([]string(nil), req.Argv...)
	if len(req.Env) > 0 {
		b.seenEnv = make(map[string]string, len(req.Env))
		for k, v := range req.Env {
			b.seenEnv[k] = v
		}
	} else {
		b.seenEnv = nil
	}
	fail := b.failOnce
	b.failOnce = false
	started := b.started
	block := b.blockCh
	b.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusCanceled, Err: ctx.Err()}, nil
		}
	}
	if fail {
		return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusFailed, ExitCode: 1, Stderr: "boom"}, nil
	}
	return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed}, nil
}

func (b *recordingExecBackend) StopSession(context.Context, string) error { return nil }

type recordingAgentRunner struct {
	mu          sync.Mutex
	stoppedSIDs []string
}

func (r *recordingAgentRunner) RunAgentNode(context.Context, flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
	return flow.AgentNodeResult{}, nil
}
func (r *recordingAgentRunner) SteerAgentNode(context.Context, string, string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, nil
}
func (r *recordingAgentRunner) StopAgentNode(_ context.Context, sid string) error {
	r.mu.Lock()
	r.stoppedSIDs = append(r.stoppedSIDs, sid)
	r.mu.Unlock()
	return nil
}
func (r *recordingAgentRunner) ActiveWorkerCount() int { return 0 }

func TestAudit8DFlowCustomAncestorWorktreeRetryCASAndRepairStop(t *testing.T) {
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

	wantWT := filepath.Join(tmp, "custom-wt")
	be := &recordingExecBackend{}
	agents := &recordingAgentRunner{}
	eng, err := flow.NewFlowEngine(store, flow.WithBackend(be), flow.WithAgentRunner(agents), flow.WithNodeExecutor(&customWTExecutor{wt: wantWT}))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. Custom non-agent ancestor worktree inheritance into downstream exec node.
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		Title: "Custom WT Flow",
		Nodes: []flow.NodeSpec{
			{ID: "n-custom", Kind: "custom_wt", Title: "Prepare WT"},
			{ID: "n-exec", Kind: flow.NodeKindExec, Title: "Run Tests", PromptSpec: "echo ok", DependsOn: []string{"n-custom"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// RetryNode must reject "queued" node.
	if _, rerr := eng.RetryNode(ctx, rv.ID, "n-exec"); !errors.Is(rerr, flow.ErrInvalidNodeState) {
		t.Fatalf("RetryNode(queued) err = %v, want ErrInvalidNodeState", rerr)
	}

	if _, err := eng.ExecuteRun(ctx, rv.ID); err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	be.mu.Lock()
	gotWT := be.seenWT
	be.mu.Unlock()
	if gotWT != wantWT {
		t.Fatalf("exec node worktree = %q, want inherited %q", gotWT, wantWT)
	}

	// 2. RetryNode tracked in activeRuns so StopNode cancels it cleanly and stops "-repair" agent session.
	be2 := &recordingExecBackend{failOnce: true}
	agents2 := &recordingAgentRunner{}
	eng2, err := flow.NewFlowEngine(store, flow.WithBackend(be2), flow.WithAgentRunner(agents2))
	if err != nil {
		t.Fatalf("NewFlowEngine2: %v", err)
	}
	rv2, err := eng2.CreateRun(ctx, flow.RunSpec{
		Title: "Retry Cancel Flow",
		Nodes: []flow.NodeSpec{
			{ID: "n-exec-2", Kind: flow.NodeKindExec, Title: "Build", PromptSpec: "echo build"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun2: %v", err)
	}
	if _, err := eng2.ExecuteRun(ctx, rv2.ID); err == nil {
		t.Fatal("expected first run to fail")
	}

	be2.mu.Lock()
	be2.started = make(chan struct{}, 1)
	be2.blockCh = make(chan struct{})
	be2.mu.Unlock()

	retryDone := make(chan error, 1)
	go func() {
		_, rerr := eng2.RetryNode(context.Background(), rv2.ID, "n-exec-2")
		retryDone <- rerr
	}()
	<-be2.started

	// Concurrent second RetryNode while first is active must be rejected.
	if _, rerr := eng2.RetryNode(ctx, rv2.ID, "n-exec-2"); !errors.Is(rerr, flow.ErrInvalidNodeState) {
		t.Fatalf("concurrent RetryNode err = %v, want ErrInvalidNodeState", rerr)
	}

	// StopNode must cancel the in-flight RetryNode and call StopAgentNode on the "-repair" session.
	if err := eng2.StopNode(ctx, rv2.ID, "n-exec-2"); err != nil {
		t.Fatalf("StopNode during RetryNode: %v", err)
	}
	if rerr := <-retryDone; rerr == nil {
		t.Fatal("expected canceled RetryNode error after StopNode")
	}

	agents2.mu.Lock()
	stopped := append([]string(nil), agents2.stoppedSIDs...)
	agents2.mu.Unlock()
	wantRepairSID := "flow:" + rv2.ID + ":n-exec-2-repair"
	foundRepair := false
	for _, s := range stopped {
		if s == wantRepairSID {
			foundRepair = true
			break
		}
	}
	if !foundRepair {
		t.Fatalf("expected execNodeExecutor.Stop to stop repair session %q, got %v", wantRepairSID, stopped)
	}
}

func TestAudit8DCancelRunDuringRetryOnCompletedRunAndRestartArgvEnv(t *testing.T) {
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

	// 1. CancelRun during an in-flight RetryNode on a "skipped" node in a previously "completed" run.
	be := &recordingExecBackend{}
	eng, err := flow.NewFlowEngine(store, flow.WithBackend(be))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		Title: "Completed Run Retry Cancel",
		Nodes: []flow.NodeSpec{
			{ID: "n-a", Kind: flow.NodeKindExec, Title: "A", PromptSpec: "echo a"},
			{ID: "n-b", Kind: flow.NodeKindExec, Title: "B", PromptSpec: "echo b", DependsOn: []string{"n-a"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := eng.SkipNode(ctx, rv.ID, "n-b"); err != nil {
		t.Fatalf("SkipNode(n-b): %v", err)
	}
	doneRV, err := eng.ExecuteRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if doneRV.Status != "completed" {
		t.Fatalf("run status = %q, want completed", doneRV.Status)
	}

	be.mu.Lock()
	be.started = make(chan struct{}, 1)
	be.blockCh = make(chan struct{})
	be.mu.Unlock()

	retryDone := make(chan error, 1)
	go func() {
		_, rerr := eng.RetryNode(context.Background(), rv.ID, "n-b")
		retryDone <- rerr
	}()
	<-be.started

	if err := eng.CancelRun(ctx, rv.ID); err != nil {
		t.Fatalf("CancelRun during in-flight RetryNode on completed run: %v", err)
	}
	if rerr := <-retryDone; rerr == nil {
		t.Fatal("expected canceled error from RetryNode after CancelRun")
	}
	finalRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after CancelRun: %v", err)
	}
	if finalRV.Status != "cancelled" {
		t.Fatalf("final run status = %q, want cancelled", finalRV.Status)
	}

	// 2. Persisted argv_json & env_json in flow_node_meta survive FlowEngine restart on RetryNode.
	beFail := &recordingExecBackend{failOnce: true}
	engA, err := flow.NewFlowEngine(store, flow.WithBackend(beFail))
	if err != nil {
		t.Fatalf("NewFlowEngine A: %v", err)
	}
	rvPersist, err := engA.CreateRun(ctx, flow.RunSpec{
		Title: "Persist Argv Env",
		Nodes: []flow.NodeSpec{
			{
				ID:         "n-repro",
				Kind:       flow.NodeKindExec,
				Backend:    "local",
				Title:      "Repro",
				PromptSpec: "fallback-shell-cmd",
				Argv:       []string{"/usr/bin/env", "repro-arg"},
				Env:        map[string]string{"ACE_FORGEJO_REPO": "org/repo", "ACE_FORGEJO_RUN_ID": "42"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun persist: %v", err)
	}
	if _, err := engA.ExecuteRun(ctx, rvPersist.ID); err == nil {
		t.Fatal("expected initial run to fail")
	}

	// Simulate daemon restart with a brand new FlowEngine (empty in-memory nodeMeta).
	beRestart := &recordingExecBackend{}
	engB, err := flow.NewFlowEngine(store, flow.WithBackend(beRestart))
	if err != nil {
		t.Fatalf("NewFlowEngine B: %v", err)
	}
	nv, err := engB.RetryNode(ctx, rvPersist.ID, "n-repro")
	if err != nil {
		t.Fatalf("RetryNode after restart: %v", err)
	}
	if nv.Status != "done" {
		t.Fatalf("retried node status = %q, want done", nv.Status)
	}
	beRestart.mu.Lock()
	gotArgv := append([]string(nil), beRestart.seenArgv...)
	gotEnv := beRestart.seenEnv
	beRestart.mu.Unlock()
	if len(gotArgv) != 2 || gotArgv[0] != "/usr/bin/env" || gotArgv[1] != "repro-arg" {
		t.Fatalf("restarted RetryNode Argv = %v, want [/usr/bin/env repro-arg]", gotArgv)
	}
	if gotEnv["ACE_FORGEJO_REPO"] != "org/repo" || gotEnv["ACE_FORGEJO_RUN_ID"] != "42" {
		t.Fatalf("restarted RetryNode Env = %v, want ACE_FORGEJO_REPO & ACE_FORGEJO_RUN_ID preserved", gotEnv)
	}
}
