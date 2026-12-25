package flow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
)

type recordingSink struct {
	mu       sync.Mutex
	resolved []string
}

func (s *recordingSink) Name() string                                           { return "rec" }
func (s *recordingSink) Deliver(_ context.Context, _ notify.Notification) error { return nil }
func (s *recordingSink) Resolve(_ context.Context, key string) error {
	s.mu.Lock()
	s.resolved = append(s.resolved, key)
	s.mu.Unlock()
	return nil
}
func (s *recordingSink) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range s.resolved {
		if k == key {
			n++
		}
	}
	return n
}

func setupFlowEnv(t *testing.T, clock config.Clock) (string, *db.Store, *notify.EventBus, *notify.OutboxWorker, *recordingSink) {
	t.Helper()
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		d := filepath.Join(base, k)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		t.Setenv(k, d)
	}
	bs, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "db", "core.db"), bs, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	bus := notify.NewEventBus(64)
	sink := &recordingSink{}
	ob, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clock))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	return base, store, bus, ob, sink
}

type barrierAgentRunner struct {
	fn      func(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error)
	active  atomic.Int32
	maxSeen atomic.Int32
}

func (b *barrierAgentRunner) RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
	cur := b.active.Add(1)
	for {
		old := b.maxSeen.Load()
		if cur <= old || b.maxSeen.CompareAndSwap(old, cur) {
			break
		}
	}
	defer b.active.Add(-1)
	return b.fn(ctx, req)
}

func (b *barrierAgentRunner) ActiveWorkerCount() int {
	return int(b.active.Load())
}

func makeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
}

func releaseFIFO(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo %s: %v", path, err)
	}
	if _, werr := f.WriteString("go\n"); werr != nil {
		if cerr := f.Close(); cerr != nil {
			t.Fatalf("fifo write/close: %v / %v", werr, cerr)
		}
		t.Fatalf("fifo write: %v", werr)
	}
	if cerr := f.Close(); cerr != nil {
		t.Fatalf("fifo close: %v", cerr)
	}
}

func requireESRCH(t *testing.T, pid int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tk := time.NewTicker(5 * time.Millisecond)
	defer tk.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pid %d still alive after timeout (err=%v)", pid, err)
		case <-tk.C:
		}
	}
}

func TestFlowDAGCycleRejectionAndTopologicalWaves(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	_, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// Cycle rejections: self-loop (A->A), 2-node (A<->B), 4-node (A->B->C->D->B).
	cycleSpecs := []struct {
		name string
		spec RunSpec
	}{
		{
			name: "self-loop",
			spec: RunSpec{
				Title: "self",
				Nodes: []NodeSpec{{ID: "A", Kind: NodeKindAgent, DependsOn: []string{"A"}}},
			},
		},
		{
			name: "2-node",
			spec: RunSpec{
				Title: "two",
				Nodes: []NodeSpec{
					{ID: "A", Kind: NodeKindAgent, DependsOn: []string{"B"}},
					{ID: "B", Kind: NodeKindAgent, DependsOn: []string{"A"}},
				},
			},
		},
		{
			name: "4-node",
			spec: RunSpec{
				Title: "four",
				Nodes: []NodeSpec{
					{ID: "A", Kind: NodeKindAgent},
					{ID: "B", Kind: NodeKindAgent, DependsOn: []string{"A", "D"}},
					{ID: "C", Kind: NodeKindAgent, DependsOn: []string{"B"}},
					{ID: "D", Kind: NodeKindAgent, DependsOn: []string{"C"}},
				},
			},
		},
	}
	for _, tc := range cycleSpecs {
		if _, err := eng.CreateRun(ctx, tc.spec); !errors.Is(err, ErrFlowCycleDetected) {
			t.Fatalf("%s expected ErrFlowCycleDetected, got %v", tc.name, err)
		}
	}

	// Diamond DAG (A -> {B, C} -> D): wave_index A=1, B=2, C=2, D=3; B and C run concurrently via barrier.
	var aDone, bEntered, cEntered, releaseBC atomic.Bool
	bReady := make(chan struct{})
	cReady := make(chan struct{})
	var dSawBoth atomic.Bool

	runner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			switch req.NodeID {
			case "A":
				aDone.Store(true)
			case "B":
				if !aDone.Load() {
					return AgentNodeResult{}, errors.New("B started before A finished")
				}
				bEntered.Store(true)
				close(bReady)
				<-cReady
				releaseBC.Store(true)
			case "C":
				if !aDone.Load() {
					return AgentNodeResult{}, errors.New("C started before A finished")
				}
				cEntered.Store(true)
				close(cReady)
				<-bReady
			case "D":
				dSawBoth.Store(bEntered.Load() && cEntered.Load() && releaseBC.Load())
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	eng2, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine 2: %v", err)
	}

	created, err := eng2.CreateRun(ctx, RunSpec{
		ID:    "run-diamond",
		Title: "diamond",
		Nodes: []NodeSpec{
			{ID: "A", Kind: NodeKindAgent, Title: "A"},
			{ID: "B", Kind: NodeKindAgent, Title: "B", DependsOn: []string{"A"}},
			{ID: "C", Kind: NodeKindAgent, Title: "C", DependsOn: []string{"A"}},
			{ID: "D", Kind: NodeKindAgent, Title: "D", DependsOn: []string{"B", "C"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun diamond: %v", err)
	}
	if created.TotalWaves != 3 {
		t.Fatalf("TotalWaves = %d, want 3", created.TotalWaves)
	}
	wantWaves := map[string]int{"A": 1, "B": 2, "C": 2, "D": 3}
	for _, nv := range created.Nodes {
		if nv.WaveIndex != wantWaves[nv.ID] {
			t.Fatalf("node %s wave_index = %d, want %d", nv.ID, nv.WaveIndex, wantWaves[nv.ID])
		}
	}

	final, err := eng2.ExecuteRun(ctx, "run-diamond")
	if err != nil {
		t.Fatalf("ExecuteRun diamond: %v", err)
	}
	if final.Status != "completed" || !dSawBoth.Load() {
		t.Fatalf("diamond did not honor concurrency/join barrier: status=%s dSawBoth=%v", final.Status, dSawBoth.Load())
	}
	var orders []int64
	for _, nv := range final.Nodes {
		if nv.CompletedOrder == nil {
			t.Fatalf("node %s missing completed_order", nv.ID)
		}
		orders = append(orders, *nv.CompletedOrder)
	}
	slices.Sort(orders)
	if !slices.Equal(orders, []int64{1, 2, 3, 4}) {
		t.Fatalf("completed_order = %v, want [1 2 3 4]", orders)
	}
}

func TestSemaphoreIsolationAndZeroACPHeldDuringExec(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	var (
		mu             sync.Mutex
		startedByClass = make(map[string]int)
		startedCh      = make(chan string, 16)
		queuedCh       = make(chan string, 8)
	)
	local := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  4,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 600,
		SyncExecTimeoutS:  600,
		ActivityTimeoutS:  600,
	},
		WithLocalClockOpt(clock),
		gate.WithLocalHooks(gate.ExecutorHooks{
			OnQueued: func(jobID, _ string) { queuedCh <- jobID },
			OnStarted: func(jobID, lockClass string, _ int) {
				mu.Lock()
				startedByClass[lockClass]++
				mu.Unlock()
				startedCh <- jobID
			},
		}),
	)

	var agentEnteredExecSawZero atomic.Bool
	agentSlotFree := make(chan struct{}, 1)
	agentSlotFree <- struct{}{}

	runner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			<-agentSlotFree
			defer func() { agentSlotFree <- struct{}{} }()
			return AgentNodeResult{SessionID: req.SessionID, Summary: "done"}, nil
		},
	}

	eng, err := NewFlowEngine(store,
		WithClock(clock),
		WithBackend(local),
		WithAgentRunner(runner),
		WithEventBus(bus),
		WithOutbox(ob),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// Verify agent node finishes and releases sole ACP worker slot BEFORE heavy exec runs,
	// allowing another session's agent turn to run and complete while heavySem stays held.
	heavyFIFO := filepath.Join(base, "heavy.fifo")
	makeFIFO(t, heavyFIFO)
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-zero-acp",
		Title: "zero acp",
		Nodes: []NodeSpec{
			{ID: "ag1", Kind: NodeKindAgent, Title: "agent"},
			{ID: "ex1", Kind: NodeKindExec, LockClass: "heavy", PromptSpec: "cat " + heavyFIFO, DependsOn: []string{"ag1"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun zero-acp: %v", err)
	}
	runDone := make(chan error, 1)
	go func() {
		_, rerr := eng.ExecuteRun(ctx, "run-zero-acp")
		runDone <- rerr
	}()
	if got := <-startedCh; got == "" {
		t.Fatal("expected heavy exec started")
	}
	agentEnteredExecSawZero.Store(runner.ActiveWorkerCount() == 0)
	if !agentEnteredExecSawZero.Load() {
		t.Fatalf("expected 0 ACP workers held during exec, got %d", runner.ActiveWorkerCount())
	}
	// Second agent turn acquires sole ACP slot and completes while heavySem is still held!
	if _, err := runner.RunAgentNode(ctx, AgentNodeRequest{SessionID: "other-sess", Prompt: "second"}); err != nil {
		t.Fatalf("second agent turn blocked by heavy exec: %v", err)
	}

	// Hold device:usb-01, verify 4 light + 1 device:usb-02 all enter execution concurrently while 2nd heavy waits queued.
	// Use a dedicated FIFO per concurrent process so POSIX EOF fan-out on shared FIFOs cannot race.
	usb1FIFO := filepath.Join(base, "usb1.fifo")
	usb2FIFO := filepath.Join(base, "usb2.fifo")
	heavy2FIFO := filepath.Join(base, "heavy2.fifo")
	makeFIFO(t, usb1FIFO)
	makeFIFO(t, usb2FIFO)
	makeFIFO(t, heavy2FIFO)
	lightFIFOs := make([]string, 4)
	for i := 0; i < 4; i++ {
		lightFIFOs[i] = filepath.Join(base, fmt.Sprintf("light-%d.fifo", i))
		makeFIFO(t, lightFIFOs[i])
	}

	var wg sync.WaitGroup
	submitHold := func(id, lc, fifo string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := local.SubmitOrRun(ctx, gate.ExecRequest{JobID: id, SessionID: "iso", Cmd: "cat " + fifo, LockClass: lc}); err != nil {
				t.Errorf("job %s failed: %v", id, err)
			}
		}()
	}
	submitHold("usb1", "device:usb-01", usb1FIFO)
	<-startedCh // usb1

	for i := 0; i < 4; i++ {
		submitHold(fmt.Sprintf("light-%d", i), "light", lightFIFOs[i])
	}
	submitHold("usb2", "device:usb-02", usb2FIFO)
	submitHold("heavy-2", "heavy", heavy2FIFO)

	// Wait until all 4 light + 1 usb2 enter execution simultaneously AND heavy-2 enters queue.
	for i := 0; i < 5; i++ {
		<-startedCh
	}
	if qid := <-queuedCh; qid != "heavy-2" {
		t.Fatalf("expected heavy-2 queued, got %q", qid)
	}
	mu.Lock()
	if startedByClass["light"] != 4 || startedByClass["device:usb-01"] != 1 || startedByClass["device:usb-02"] != 1 || startedByClass["heavy"] != 1 {
		mu.Unlock()
		t.Fatalf("unexpected concurrency counts: %+v", startedByClass)
	}
	mu.Unlock()

	// Release all FIFOs cleanly.
	releaseFIFO(t, usb1FIFO)
	releaseFIFO(t, usb2FIFO)
	for i := 0; i < 4; i++ {
		releaseFIFO(t, lightFIFOs[i])
	}
	releaseFIFO(t, heavyFIFO)
	releaseFIFO(t, heavy2FIFO)
	if err := <-runDone; err != nil {
		t.Fatalf("run-zero-acp err: %v", err)
	}
	wg.Wait()
}

func WithLocalClockOpt(clock config.Clock) gate.LocalOption {
	return gate.WithLocalClock(clock)
}

func TestFlowAndExecutorMidFlightCancelReleasesSemaphoresAndLeases(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	var acquireCount, deleteCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/leases":
			acquireCount.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && filepath.Base(r.URL.Path) == "heartbeat":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete:
			deleteCount.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	fakeOffload := filepath.Join(base, "fake-offload")
	if err := os.WriteFile(fakeOffload, []byte("#!/bin/sh\nif [ \"$1\" = run ]; then shift; fi\nif [ \"$1\" = -- ]; then shift; fi\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatalf("write fake-offload: %v", err)
	}

	localStarted := make(chan int, 8)
	localQueued := make(chan string, 8)
	local := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  4,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 600,
		SyncExecTimeoutS:  600,
		ActivityTimeoutS:  600,
	},
		gate.WithLocalClock(clock),
		gate.WithLocalHooks(gate.ExecutorHooks{
			OnQueued:  func(id, _ string) { localQueued <- id },
			OnStarted: func(_, _ string, pid int) { localStarted <- pid },
		}),
	)

	offloadStarted := make(chan int, 8)
	offload := gate.NewHttpOffloadBroker(config.ExecutionConfig{
		OffloadBrokerURL:   srv.URL,
		OffloadCommand:     fakeOffload + " run",
		OffloadLeaseTTLSec: 120,
		OffloadWoLGraceSec: 60,
		ActivityTimeoutS:   600,
	},
		gate.WithOffloadClock(clock),
		gate.WithOffloadHooks(gate.ExecutorHooks{
			OnStarted: func(_, _ string, pid int) { offloadStarted <- pid },
		}),
	)

	router := &gate.ExecutionRouter{Local: local, Offload: offload}
	eng, err := NewFlowEngine(store, WithClock(clock), WithBackend(router), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. Cancel Job 1 while queued on heavySem.
	holdFIFO := filepath.Join(base, "hold.fifo")
	makeFIFO(t, holdFIFO)
	holdDone := make(chan struct{})
	go func() {
		defer close(holdDone)
		if _, err := local.SubmitOrRun(ctx, gate.ExecRequest{JobID: "h0", SessionID: "s-h0", Cmd: "cat " + holdFIFO, LockClass: "heavy"}); err != nil {
			t.Errorf("h0 err: %v", err)
		}
	}()
	<-localStarted

	qDone := make(chan error, 1)
	go func() {
		_, err := local.SubmitOrRun(ctx, gate.ExecRequest{JobID: "q1", SessionID: "s-q1", Cmd: "echo hi", LockClass: "heavy"})
		qDone <- err
	}()
	if qid := <-localQueued; qid != "q1" {
		t.Fatalf("expected q1 queued, got %q", qid)
	}
	if err := local.StopSession(ctx, "s-q1"); err != nil {
		t.Fatalf("StopSession s-q1: %v", err)
	}
	if err := <-qDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled for q1, got %v", err)
	}
	releaseFIFO(t, holdFIFO)
	<-holdDone

	// 2. Cancel Job 2 mid-flight via FlowEngine.CancelRun on offload -> synchronous ESRCH AND deleteCount == acquireCount!
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-cancel",
		Title: "cancel offload",
		Nodes: []NodeSpec{
			{ID: "off-node", Kind: NodeKindExec, Backend: "offload", PromptSpec: "exec sleep 60"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-cancel: %v", err)
	}
	offDone := make(chan error, 1)
	go func() {
		_, rerr := eng.ExecuteRun(ctx, "run-cancel")
		offDone <- rerr
	}()
	pid := <-offloadStarted
	if err := eng.CancelRun(ctx, "run-cancel"); err != nil {
		t.Fatalf("eng.CancelRun run-cancel: %v", err)
	}
	// Assert synchronously at exact moment CancelRun returns: ESRCH and deleteCount == acquireCount.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("expected child pid %d to be ESRCH synchronously on CancelRun return, got %v", pid, err)
	}
	if deleteCount.Load() != acquireCount.Load() {
		t.Fatalf("lease leak on CancelRun return: delete=%d acquire=%d", deleteCount.Load(), acquireCount.Load())
	}
	if err := <-offDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("offload canceled run returned unexpected err: %v", err)
	}

	// 3. 5 consecutive mid-flight cancellations on heavy local executor -> Job 6 acquires heavySem and exits 0.
	for i := 0; i < 5; i++ {
		sid := fmt.Sprintf("cancel-%d", i)
		done := make(chan struct{})
		go func(s string, idx int) {
			defer close(done)
			out, serr := local.SubmitOrRun(ctx, gate.ExecRequest{JobID: fmt.Sprintf("c-%d", idx), SessionID: s, Cmd: "exec sleep 60", LockClass: "heavy"})
			if serr != nil && !errors.Is(serr, context.Canceled) {
				t.Errorf("canceled job %d unexpected err: %v (out=%+v)", idx, serr, out)
			}
		}(sid, i)
		cpid := <-localStarted
		if err := local.StopSession(ctx, sid); err != nil {
			t.Fatalf("StopSession %s: %v", sid, err)
		}
		requireESRCH(t, cpid)
		<-done
	}
	job6, err := local.SubmitOrRun(ctx, gate.ExecRequest{JobID: "job-6", SessionID: "s-6", Cmd: "echo ok6", LockClass: "heavy"})
	if err != nil || job6.Status != gate.ExecStatusPassed || job6.ExitCode != 0 {
		t.Fatalf("Job 6 failed (possible semaphore leak): out=%+v err=%v", job6, err)
	}
}

func TestFlowNodeResolutionStateExact24hBoundaryAndOutboxAutoClear(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	_, store, bus, ob, sink := setupFlowEnv(t, clock)
	ctx := context.Background()

	eng, err := NewFlowEngine(store,
		WithClock(clock),
		WithBackend(gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))),
		WithEventBus(bus),
		WithOutbox(ob),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// Run 1: n1 fails initially, then RetryNode turns green -> superseded + outbox resolved + sink.Resolve.
	flagFile := filepath.Join(t.TempDir(), "allow-n1")
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "r-res",
		Title: "resolution",
		Nodes: []NodeSpec{
			{ID: "n1", Kind: NodeKindExec, PromptSpec: "test -f " + flagFile},
			{ID: "n2", Kind: NodeKindExec, PromptSpec: "exit 1"},
			{ID: "n3", Kind: NodeKindExec, PromptSpec: "exit 1"},
		},
	}); err != nil {
		t.Fatalf("CreateRun r-res: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, "r-res"); err == nil {
		t.Fatal("expected r-res initial run to fail")
	}

	// Node 1: fix & retry -> superseded.
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write flagFile: %v", err)
	}
	n1, err := eng.RetryNode(ctx, "r-res", "n1")
	if err != nil || n1.Status != "done" || n1.ResolutionState != ResolutionSuperseded {
		t.Fatalf("n1 expected done/superseded, got %+v err=%v", n1, err)
	}
	assertOutboxResolved(t, store, "flow_node:n1", true)
	if sink.count("flow_node:n1") != 1 {
		t.Fatalf("expected sink.Resolve(flow_node:n1) once, got %d", sink.count("flow_node:n1"))
	}

	// Node 2: manual ack -> acked.
	if err := eng.AckNode(ctx, "r-res", "n2"); err != nil {
		t.Fatalf("AckNode n2: %v", err)
	}
	rv, err := eng.GetRun(ctx, "r-res")
	if err != nil {
		t.Fatalf("GetRun r-res: %v", err)
	}
	for _, nv := range rv.Nodes {
		if nv.ID == "n2" && nv.ResolutionState != ResolutionAcked {
			t.Fatalf("n2 resolution_state = %q, want acked", nv.ResolutionState)
		}
	}
	assertOutboxResolved(t, store, "flow_node:n2", true)

	// Node 3: Exact 24h boundary (86399s stays unresolved, 86400s -> auto_dismissed).
	clock.Advance(86399 * time.Second)
	swept86399, err := eng.SweepExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredNodes 86399s: %v", err)
	}
	if len(swept86399) != 0 {
		t.Fatalf("expected 0 nodes swept at +86399s, got %v", swept86399)
	}
	assertOutboxResolved(t, store, "flow_node:n3", false)
	if sink.count("flow_node:n3") != 0 {
		t.Fatalf("expected 0 Resolve calls for n3 at +86399s, got %d", sink.count("flow_node:n3"))
	}

	clock.Advance(1 * time.Second) // exact +86400s
	swept86400, err := eng.SweepExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredNodes 86400s: %v", err)
	}
	if !slices.Equal(swept86400, []string{"n3"}) {
		t.Fatalf("expected [n3] swept at +86400s, got %v", swept86400)
	}
	assertOutboxResolved(t, store, "flow_node:n3", true)
	if sink.count("flow_node:n3") != 1 {
		t.Fatalf("expected 1 Resolve call for n3 at +86400s, got %d", sink.count("flow_node:n3"))
	}

	// Node 4: skipped failure ancestor auto-dismisses when parent flow_run reaches completed.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "r-parent",
		Title: "parent",
		Nodes: []NodeSpec{
			{ID: "n4", Kind: NodeKindExec, PromptSpec: "exit 1"},
			{ID: "n5", Kind: NodeKindExec, PromptSpec: "echo ok", DependsOn: []string{"n4"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun r-parent: %v", err)
	}
	if err := eng.SkipNode(ctx, "r-parent", "n4"); err != nil {
		t.Fatalf("SkipNode n4: %v", err)
	}
	if _, _, err := ob.Enqueue(ctx, notify.EnqueueParams{
		EventDedupKey:     "flow_node:n4:seed",
		ExternalUpsertKey: "flow_node:n4",
		Tier:              1,
		PayloadJSON:       `{"node":"n4"}`,
	}); err != nil {
		t.Fatalf("enqueue n4 outbox: %v", err)
	}
	finalParent, err := eng.ExecuteRun(ctx, "r-parent")
	if err != nil {
		t.Fatalf("ExecuteRun r-parent: %v", err)
	}
	if finalParent.Status != "completed" {
		t.Fatalf("r-parent status = %q, want completed", finalParent.Status)
	}
	var resState string
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolution_state FROM flow_nodes WHERE id = 'n4';`).Scan(&resState); err != nil || resState != ResolutionAutoDismissed {
		t.Fatalf("n4 resolution_state = %q err=%v, want auto_dismissed", resState, err)
	}
	assertOutboxResolved(t, store, "flow_node:n4", true)
}

func assertOutboxResolved(t *testing.T, store *db.Store, upsertKey string, wantResolved bool) {
	t.Helper()
	var resolved sql.NullInt64
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = ? LIMIT 1;`,
		upsertKey,
	).Scan(&resolved); err != nil {
		t.Fatalf("query outbox %s: %v", upsertKey, err)
	}
	if resolved.Valid != wantResolved {
		t.Fatalf("outbox %s resolved_at.Valid=%v, want %v (val=%d)", upsertKey, resolved.Valid, wantResolved, resolved.Int64)
	}
}
