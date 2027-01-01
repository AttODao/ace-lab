package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/ship"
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

var (
	fakeACPBinPath string
	fakeACPDir     string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ace-flow-fake-acp-*")
	if err != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "mkdtemp: %v\n", err); werr != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
	fakeACPDir = dir
	fakeACPBinPath = filepath.Join(dir, "ace-fake-acp")
	cmd := exec.Command("go", "build", "-o", fakeACPBinPath, "../../cmd/ace-fake-acp")
	if out, berr := cmd.CombinedOutput(); berr != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "build ace-fake-acp: %v\n%s\n", berr, string(out)); werr != nil {
			os.Exit(2)
		}
		if rerr := os.RemoveAll(dir); rerr != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
	code := m.Run()
	if rerr := os.RemoveAll(fakeACPDir); rerr != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "cleanup fake-acp dir: %v\n", rerr); werr != nil {
			os.Exit(2)
		}
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func buildFakeACP(t *testing.T, _ string) string {
	t.Helper()
	return fakeACPBinPath
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=file")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	runTestGit(t, dir, "init", "-b", "main")
	runTestGit(t, dir, "config", "user.email", "test@ace-lab.local")
	runTestGit(t, dir, "config", "user.name", "ace-lab-test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runTestGit(t, dir, "add", "README.md")
	runTestGit(t, dir, "commit", "-m", "initial commit")
}

func seedProjectAndSession(t *testing.T, store *db.Store, projID, sessID, wtPath string, now int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT OR IGNORE INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, ?, 'app', ?, ?, 'aqua', ?);`,
		projID, strings.ToUpper(projID[:min(3, len(projID))]), projID, wtPath, now,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, title, source, worktree_path, git_branch, engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES (?, ?, 'flow session', 'web', ?, ?, 'fake', 'fake-m', 'prof', 'idle', ?);`,
		sessID, projID, wtPath, "ace/"+sessID, now,
	); err != nil {
		t.Fatalf("insert session %s: %v", sessID, err)
	}
}

type barrierAgentRunner struct {
	fn      func(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error)
	calls   atomic.Int32
	active  atomic.Int32
	maxSeen atomic.Int32
}

func (b *barrierAgentRunner) RunAgentNode(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
	b.calls.Add(1)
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

func (b *barrierAgentRunner) SteerAgentNode(_ context.Context, _, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{Mode: "steer"}, nil
}

func (b *barrierAgentRunner) StopAgentNode(_ context.Context, _ string) error {
	return nil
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

func assertTableCount(t *testing.T, store *db.Store, table string, want int) {
	t.Helper()
	var got int
	if err := store.Reader().QueryRowContext(context.Background(), fmt.Sprintf(`SELECT COUNT(*) FROM %s;`, table)).Scan(&got); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if got != want {
		t.Fatalf("%s count = %d, want %d", table, got, want)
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

	// Cycle & unsafe token rejections must persist ZERO rows across all flow tables.
	invalidSpecs := []struct {
		name    string
		spec    RunSpec
		wantErr error
	}{
		{
			name:    "self-loop",
			wantErr: ErrFlowCycleDetected,
			spec:    RunSpec{Title: "self", Nodes: []NodeSpec{{ID: "A", Kind: NodeKindAgent, DependsOn: []string{"A"}}}},
		},
		{
			name:    "2-node",
			wantErr: ErrFlowCycleDetected,
			spec: RunSpec{
				Title: "two",
				Nodes: []NodeSpec{
					{ID: "A", Kind: NodeKindAgent, DependsOn: []string{"B"}},
					{ID: "B", Kind: NodeKindAgent, DependsOn: []string{"A"}},
				},
			},
		},
		{
			name:    "4-node",
			wantErr: ErrFlowCycleDetected,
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
		{
			name:    "path traversal node id",
			wantErr: ErrInvalidNodeSpec,
			spec:    RunSpec{Title: "bad", Nodes: []NodeSpec{{ID: "../evil", Kind: NodeKindAgent}}},
		},
		{
			name:    "slash in run id",
			wantErr: ErrInvalidNodeSpec,
			spec:    RunSpec{ID: "a/b", Title: "bad", Nodes: []NodeSpec{{ID: "A", Kind: NodeKindAgent}}},
		},
	}
	for _, tc := range invalidSpecs {
		if _, err := eng.CreateRun(ctx, tc.spec); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s expected %v, got %v", tc.name, tc.wantErr, err)
		}
	}
	for _, tbl := range []string{"flow_runs", "flow_nodes", "flow_edges", "flow_node_meta"} {
		assertTableCount(t, store, tbl, 0)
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
	eng2, err := NewFlowEngine(store,
		WithClock(clock),
		WithEventBus(bus),
		WithOutbox(ob),
		WithAgentRunner(runner),
		WithBackend(gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))),
	)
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

	// Strict 2-zone ordering mid-flight: hold Wave 1 'slow' while Wave 1 'fast1' and Wave 2 'fast2'
	// are already 'done', Wave 3 'fast3' is held 'running', and Wave 4 'tail' is still 'queued'.
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	fast3Entered := make(chan struct{})
	fast3Release := make(chan struct{})
	zoneRunner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			switch req.NodeID {
			case "slow":
				close(slowEntered)
				<-slowRelease
			case "fast3":
				close(fast3Entered)
				<-fast3Release
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	engZone, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(zoneRunner))
	if err != nil {
		t.Fatalf("NewFlowEngine zone: %v", err)
	}
	if _, err := engZone.CreateRun(ctx, RunSpec{
		ID:    "run-2zone",
		Title: "two zone ordering",
		Nodes: []NodeSpec{
			{ID: "slow", Kind: NodeKindAgent, Title: "slow"},
			{ID: "fast1", Kind: NodeKindAgent, Title: "fast1"},
			{ID: "fast2", Kind: NodeKindAgent, Title: "fast2", DependsOn: []string{"fast1"}},
			{ID: "fast3", Kind: NodeKindAgent, Title: "fast3", DependsOn: []string{"fast2"}},
			{ID: "tail", Kind: NodeKindAgent, Title: "tail", DependsOn: []string{"slow", "fast3"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-2zone: %v", err)
	}
	zoneDone := make(chan struct {
		rv  RunView
		err error
	}, 1)
	go func() {
		rv, rerr := engZone.ExecuteRun(ctx, "run-2zone")
		zoneDone <- struct {
			rv  RunView
			err error
		}{rv, rerr}
	}()
	<-slowEntered
	<-fast3Entered
	mid, err := engZone.GetRun(ctx, "run-2zone")
	if err != nil {
		t.Fatalf("GetRun mid-flight run-2zone: %v", err)
	}
	if len(mid.Nodes) != 5 {
		t.Fatalf("mid-flight nodes len = %d, want 5", len(mid.Nodes))
	}
	sawNil := false
	var midDoneOrders []int64
	midIDs := make([]string, 0, len(mid.Nodes))
	midByID := make(map[string]NodeView, len(mid.Nodes))
	for _, nv := range mid.Nodes {
		midIDs = append(midIDs, nv.ID)
		midByID[nv.ID] = nv
		if nv.CompletedOrder == nil {
			sawNil = true
			continue
		}
		if sawNil {
			t.Fatalf("2-zone violation: node %s (completed_order=%d) appeared after nil completed_order node in %v", nv.ID, *nv.CompletedOrder, midIDs)
		}
		midDoneOrders = append(midDoneOrders, *nv.CompletedOrder)
	}
	if !slices.Equal(midDoneOrders, []int64{1, 2}) {
		t.Fatalf("mid-flight completed_order = %v, want [1 2] (ids=%v)", midDoneOrders, midIDs)
	}
	wantMidIDs := []string{"fast1", "fast2", "slow", "fast3", "tail"}
	if !slices.Equal(midIDs, wantMidIDs) {
		t.Fatalf("mid-flight node order = %v, want %v", midIDs, wantMidIDs)
	}
	if midByID["slow"].WaveIndex != 1 || midByID["slow"].Status != "running" || midByID["slow"].CompletedOrder != nil {
		t.Fatalf("unexpected slow node mid-flight state: %+v", midByID["slow"])
	}
	if midByID["fast2"].WaveIndex != 2 || midByID["fast2"].Status != "done" || midByID["fast2"].CompletedOrder == nil {
		t.Fatalf("unexpected fast2 node mid-flight state: %+v", midByID["fast2"])
	}
	if midByID["tail"].WaveIndex != 4 || midByID["tail"].Status != "queued" || midByID["tail"].CompletedOrder != nil {
		t.Fatalf("unexpected tail node mid-flight state: %+v", midByID["tail"])
	}
	close(slowRelease)
	close(fast3Release)
	zoneOut := <-zoneDone
	if zoneOut.err != nil || zoneOut.rv.Status != "completed" {
		t.Fatalf("run-2zone failed: rv=%+v err=%v", zoneOut.rv, zoneOut.err)
	}
	var finalZoneOrders []int64
	for _, nv := range zoneOut.rv.Nodes {
		if nv.CompletedOrder == nil {
			t.Fatalf("final run-2zone node %s missing completed_order", nv.ID)
		}
		finalZoneOrders = append(finalZoneOrders, *nv.CompletedOrder)
	}
	if !slices.Equal(finalZoneOrders, []int64{1, 2, 3, 4, 5}) {
		t.Fatalf("final run-2zone completed_order = %v, want [1 2 3 4 5]", finalZoneOrders)
	}

	// Verify 0 ACP calls on exec nodes AND 0 consecutive_gate_failures on exec infra_error.
	beforeACPCalls := runner.calls.Load()
	noBackendEng, err := NewFlowEngine(store, WithClock(clock), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine noBackend: %v", err)
	}
	if _, err := noBackendEng.CreateRun(ctx, RunSpec{
		ID:    "run-exec-infra",
		Title: "exec infra",
		Nodes: []NodeSpec{{ID: "ex-infra", Kind: NodeKindExec, PromptSpec: "echo hi", Backend: "offload", ResourceLock: "lock-x"}},
	}); err != nil {
		t.Fatalf("CreateRun run-exec-infra: %v", err)
	}
	infraRV, infraErr := noBackendEng.ExecuteRun(ctx, "run-exec-infra")
	if infraErr == nil || infraRV.Status != "failed" {
		t.Fatalf("expected infra failure, got rv=%+v err=%v", infraRV, infraErr)
	}
	if runner.calls.Load() != beforeACPCalls {
		t.Fatalf("exec node invoked ACP runner: before=%d after=%d", beforeACPCalls, runner.calls.Load())
	}
	if infraRV.Nodes[0].Status != "infra_error" || infraRV.Nodes[0].ConsecutiveGateFailures != 0 {
		t.Fatalf("exec infra_error unexpected: %+v", infraRV.Nodes[0])
	}
	// Fresh engine instance reads resource_lock and backend persisted across restart.
	restartedEng, err := NewFlowEngine(store, WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine restart: %v", err)
	}
	reloaded, err := restartedEng.GetRun(ctx, "run-exec-infra")
	if err != nil {
		t.Fatalf("GetRun after restart: %v", err)
	}
	if reloaded.Nodes[0].ResourceLock != "lock-x" || reloaded.Nodes[0].Backend != "offload" {
		t.Fatalf("metadata lost across restart: %+v", reloaded.Nodes[0])
	}
}

func TestSemaphoreIsolationAndZeroACPHeldDuringExec(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	fakeACPBin := buildFakeACP(t, base)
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
		gate.WithLocalClock(clock),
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

	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithClock(clock),
		acp.WithManagerLimits(1, 0, 0, 0, 0),
	)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	acpRunner := &ACPAgentNodeRunner{
		Manager: mgr,
		Build: func(req AgentNodeRequest) acp.SessionConfig {
			return acp.SessionConfig{
				SessionID:      req.SessionID,
				EngineID:       "fake",
				EngineSpec:     config.EngineSpec{Command: fakeACPBin, SupportsMidTurnSteer: true},
				ModelID:        "fake-m",
				RoleID:         config.RoleImplementer,
				WorktreePath:   base,
				RuntimeDir:     filepath.Join(base, "rt"),
				SteerDir:       filepath.Join(base, "steer"),
				ACECommand:     fakeACPBin,
				HookBinary:     fakeACPBin,
				HookArgsPrefix: []string{"--run-hook"},
			}
		},
	}

	eng, err := NewFlowEngine(store,
		WithClock(clock),
		WithBackend(local),
		WithAgentRunner(acpRunner),
		WithEventBus(bus),
		WithOutbox(ob),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	heavyFIFO := filepath.Join(base, "heavy.fifo")
	makeFIFO(t, heavyFIFO)
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-zero-acp",
		Title: "zero acp",
		Nodes: []NodeSpec{
			{ID: "ag1", Kind: NodeKindAgent, Title: "agent", PromptSpec: "hello"},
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
	if acpRunner.ActiveWorkerCount() != 0 {
		t.Fatalf("expected 0 ACP workers held during exec, got %d", acpRunner.ActiveWorkerCount())
	}
	// Second real ACP turn acquires sole warm slot (MaxWarmWorkers = 1) while heavySem is held.
	if _, err := acpRunner.RunAgentNode(ctx, AgentNodeRequest{SessionID: "other-sess", Prompt: "second"}); err != nil {
		t.Fatalf("second real ACP turn blocked by heavy exec: %v", err)
	}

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
	<-startedCh
	for i := 0; i < 4; i++ {
		submitHold(fmt.Sprintf("light-%d", i), "light", lightFIFOs[i])
	}
	submitHold("usb2", "device:usb-02", usb2FIFO)
	submitHold("heavy-2", "heavy", heavy2FIFO)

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
			OnQueued:  func(jobID, _ string) { localQueued <- jobID },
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

	if err := eng.CancelRun(ctx, "missing-run"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("expected ErrFlowRunNotFound on missing CancelRun, got %v", err)
	}

	// Subtest 1: Cancel a flow node deterministically while queued on heavySem (OnQueued barrier, zero time.Sleep).
	blockerFIFO := filepath.Join(base, "heavy-blocker.fifo")
	makeFIFO(t, blockerFIFO)
	blockerDone := make(chan struct {
		out gate.ExecOutcome
		err error
	}, 1)
	go func() {
		out, berr := local.SubmitOrRun(ctx, gate.ExecRequest{
			JobID:     "heavy-blocker",
			SessionID: "blocker-sess",
			Cmd:       "cat " + blockerFIFO,
			LockClass: "heavy",
		})
		blockerDone <- struct {
			out gate.ExecOutcome
			err error
		}{out, berr}
	}()
	<-localStarted

	queuedMarker := filepath.Join(base, "queued-heavy-ran.marker")
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-queued-cancel",
		Title: "cancel queued heavy",
		Nodes: []NodeSpec{
			{ID: "q-heavy", Kind: NodeKindExec, Backend: "local", LockClass: "heavy", PromptSpec: "touch " + queuedMarker},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-queued-cancel: %v", err)
	}
	qRunDone := make(chan error, 1)
	go func() {
		_, rerr := eng.ExecuteRun(ctx, "run-queued-cancel")
		qRunDone <- rerr
	}()
	if qid := <-localQueued; qid == "" {
		t.Fatal("expected non-empty queued job ID on heavySem")
	}
	if err := eng.CancelRun(ctx, "run-queued-cancel"); err != nil {
		t.Fatalf("eng.CancelRun run-queued-cancel: %v", err)
	}
	if qerr := <-qRunDone; !errors.Is(qerr, context.Canceled) {
		t.Fatalf("expected context.Canceled for queued-cancel run, got %v", qerr)
	}
	if _, serr := os.Stat(queuedMarker); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("queued heavy node executed despite cancellation (stat err=%v)", serr)
	}
	qRV, err := eng.GetRun(ctx, "run-queued-cancel")
	if err != nil {
		t.Fatalf("GetRun run-queued-cancel: %v", err)
	}
	if qRV.Status != "cancelled" || qRV.FinishedAt == nil || len(qRV.Nodes) != 1 || qRV.Nodes[0].Status != "canceled" {
		t.Fatalf("unexpected run-queued-cancel state: %+v", qRV)
	}
	releaseFIFO(t, blockerFIFO)
	blockerOut := <-blockerDone
	if blockerOut.err != nil || blockerOut.out.Status != gate.ExecStatusPassed {
		t.Fatalf("heavy blocker failed: out=%+v err=%v", blockerOut.out, blockerOut.err)
	}

	// Subtest 2: Mid-flight CancelRun/StopSession kills child PGID (ESRCH) and releases lease DELETE synchronously.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-cancel",
		Title: "cancel offload",
		Nodes: []NodeSpec{
			{ID: "off-node", Kind: NodeKindExec, Backend: "offload", PromptSpec: "exec sleep 60"},
			{ID: "off-next", Kind: NodeKindExec, Backend: "local", PromptSpec: "echo never", DependsOn: []string{"off-node"}},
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

	// Duplicate concurrent ExecuteRun on same runID MUST be rejected with ErrFlowRunAlreadyRunning.
	if _, dupErr := eng.ExecuteRun(ctx, "run-cancel"); !errors.Is(dupErr, ErrFlowRunAlreadyRunning) {
		t.Fatalf("expected ErrFlowRunAlreadyRunning, got %v", dupErr)
	}

	if err := eng.CancelRun(ctx, "run-cancel"); err != nil {
		t.Fatalf("eng.CancelRun run-cancel: %v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("expected child pid %d to be ESRCH synchronously on CancelRun return, got %v", pid, err)
	}
	if deleteCount.Load() != acquireCount.Load() {
		t.Fatalf("lease leak on CancelRun return: delete=%d acquire=%d", deleteCount.Load(), acquireCount.Load())
	}
	if acquireCount.Load() == 0 {
		t.Fatalf("expected at least 1 lease acquisition on offload run, got 0")
	}
	if err := <-offDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("offload canceled run returned unexpected err: %v", err)
	}
	rv, err := eng.GetRun(ctx, "run-cancel")
	if err != nil {
		t.Fatalf("GetRun run-cancel: %v", err)
	}
	if rv.Status != "cancelled" || rv.FinishedAt == nil {
		t.Fatalf("expected cancelled run with finished_at, got %+v", rv)
	}
	for _, nv := range rv.Nodes {
		if nv.Status != "canceled" {
			t.Fatalf("expected canceled node %s, got %s", nv.ID, nv.Status)
		}
	}

	// Subtest 3: Verify 5 consecutive mid-flight local cancels leak zero semaphore slots -> Job 6 passes.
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
	if err != nil || job6.Status != gate.ExecStatusPassed {
		t.Fatalf("Job 6 failed (semaphore leak?): out=%+v err=%v", job6, err)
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

	flagFile := filepath.Join(t.TempDir(), "allow-n1")
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "r-res",
		Title: "resolution",
		Nodes: []NodeSpec{
			{ID: "n1", Kind: NodeKindExec, PromptSpec: "test -f " + flagFile},
			{ID: "n2", Kind: NodeKindExec, PromptSpec: "exit 1"},
			{ID: "n3", Kind: NodeKindExec, PromptSpec: "exit 1"},
			{ID: "n-ok", Kind: NodeKindExec, PromptSpec: "echo ok"},
		},
	}); err != nil {
		t.Fatalf("CreateRun r-res: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, "r-res"); err == nil {
		t.Fatal("expected r-res initial run to fail")
	}

	// Source-status guards: cannot ack/retry/skip already-done node; distinguish run vs node missing errors.
	if err := eng.AckNode(ctx, "missing-run", "n2"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("expected ErrFlowRunNotFound, got %v", err)
	}
	if err := eng.AckNode(ctx, "r-res", "missing-node"); !errors.Is(err, ErrFlowNodeNotFound) {
		t.Fatalf("expected ErrFlowNodeNotFound, got %v", err)
	}
	if err := eng.AckNode(ctx, "r-res", "n-ok"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("expected ErrInvalidNodeState acking done node, got %v", err)
	}
	if err := eng.SkipNode(ctx, "r-res", "n-ok"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("expected ErrInvalidNodeState skipping done node, got %v", err)
	}
	if _, err := eng.RetryNode(ctx, "r-res", "n-ok"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("expected ErrInvalidNodeState retrying done node, got %v", err)
	}

	// 1. Superseded (n1)
	if err := os.WriteFile(flagFile, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write flagFile: %v", err)
	}
	n1, err := eng.RetryNode(ctx, "r-res", "n1")
	if err != nil || n1.Status != "done" || n1.ResolutionState != ResolutionSuperseded {
		t.Fatalf("n1 expected done/superseded, got %+v err=%v", n1, err)
	}
	assertOutboxResolved(t, store, "flow_node:n1", true)
	assertNodeResolutionDB(t, store, "n1", ResolutionSuperseded)
	if sink.count("flow_node:n1") != 1 {
		t.Fatalf("sink.count(n1) = %d, want 1", sink.count("flow_node:n1"))
	}

	// 2. Acked (n2)
	if err := eng.AckNode(ctx, "r-res", "n2"); err != nil {
		t.Fatalf("AckNode n2: %v", err)
	}
	assertNodeResolutionDB(t, store, "n2", ResolutionAcked)
	assertOutboxResolved(t, store, "flow_node:n2", true)
	if sink.count("flow_node:n2") != 1 {
		t.Fatalf("sink.count(n2) = %d, want 1", sink.count("flow_node:n2"))
	}

	// 3. Exact 24h boundary (n3): +86399s stays unresolved, +86400s -> auto_dismissed.
	clock.Advance(86399 * time.Second)
	swept86399, err := eng.SweepExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredNodes 86399s: %v", err)
	}
	if len(swept86399) != 0 {
		t.Fatalf("expected 0 swept at +86399s, got %v", swept86399)
	}
	assertNodeResolutionDB(t, store, "n3", ResolutionUnresolved)
	assertOutboxResolved(t, store, "flow_node:n3", false)
	if sink.count("flow_node:n3") != 0 {
		t.Fatalf("sink.count(n3) at +86399s = %d, want 0", sink.count("flow_node:n3"))
	}

	clock.Advance(1 * time.Second)
	swept86400, err := eng.SweepExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredNodes 86400s: %v", err)
	}
	if !slices.Equal(swept86400, []string{"n3"}) {
		t.Fatalf("expected [n3] swept at +86400s, got %v", swept86400)
	}
	assertNodeResolutionDB(t, store, "n3", ResolutionAutoDismissed)
	assertOutboxResolved(t, store, "flow_node:n3", true)
	if sink.count("flow_node:n3") != 1 {
		t.Fatalf("sink.count(n3) at +86400s = %d, want 1", sink.count("flow_node:n3"))
	}

	// 4. REAL failed -> skipped -> resumed parent-completed auto_dismissed (n4).
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "r-parent",
		Title: "parent",
		Nodes: []NodeSpec{
			{ID: "n-pre", Kind: NodeKindExec, PromptSpec: "echo pre"},
			{ID: "n4", Kind: NodeKindExec, PromptSpec: "exit 1", DependsOn: []string{"n-pre"}},
			{ID: "n5", Kind: NodeKindExec, PromptSpec: "echo ok", DependsOn: []string{"n4"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun r-parent: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, "r-parent"); err == nil {
		t.Fatal("expected r-parent first attempt to fail at n4")
	}
	var preOrderBefore int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT completed_order FROM flow_nodes WHERE id = 'n-pre';`).Scan(&preOrderBefore); err != nil {
		t.Fatalf("query n-pre completed_order: %v", err)
	}
	assertNodeResolutionDB(t, store, "n4", ResolutionUnresolved)
	assertOutboxResolved(t, store, "flow_node:n4", false)

	if err := eng.SkipNode(ctx, "r-parent", "n4"); err != nil {
		t.Fatalf("SkipNode n4: %v", err)
	}
	finalParent, err := eng.ExecuteRun(ctx, "r-parent")
	if err != nil {
		t.Fatalf("ExecuteRun r-parent resume: %v", err)
	}
	if finalParent.Status != "completed" {
		t.Fatalf("r-parent status = %q, want completed", finalParent.Status)
	}
	// Resumed ExecuteRun must NOT re-execute done node n-pre or overwrite its completed_order.
	var preOrderAfter int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT completed_order FROM flow_nodes WHERE id = 'n-pre';`).Scan(&preOrderAfter); err != nil || preOrderAfter != preOrderBefore {
		t.Fatalf("n-pre completed_order changed on resume: before=%d after=%d err=%v", preOrderBefore, preOrderAfter, err)
	}
	assertNodeResolutionDB(t, store, "n4", ResolutionAutoDismissed)
	assertOutboxResolved(t, store, "flow_node:n4", true)
	if sink.count("flow_node:n4") != 1 {
		t.Fatalf("sink.count(n4) = %d, want 1", sink.count("flow_node:n4"))
	}
}

func TestFlowWorktreeCheckpointingSteerStopAutoRepairResourceLockAndRecovery(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	fakeACPBin := buildFakeACP(t, base)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo")
	initTestRepo(t, repoDir)
	wtRoot := filepath.Join(base, "worktrees")
	projID := "proj-flow"
	agentSID := "flow:run-wt:ag-wt"
	seedProjectAndSession(t, store, projID, agentSID, repoDir, clock.Now().Unix())

	cpMgr := ship.NewCheckpointManager(store, filepath.Join(base, "run"), ship.WithClock(clock))
	local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))

	// 1. Agent worktree allocation + checkpointing + worker_session_id + agent -> exec worktree handoff.
	wtMarker := filepath.Join(base, "exec-pwd.txt")
	handoffAgent := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			if err := os.WriteFile(filepath.Join(req.WorktreePath, "from-agent.txt"), []byte("handoff-ok\n"), 0o644); err != nil {
				return AgentNodeResult{}, err
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "wrote file"}, nil
		},
	}
	engWT, err := NewFlowEngine(store,
		WithClock(clock),
		WithWorktreesRoot(wtRoot),
		WithBackend(local),
		WithAgentRunner(handoffAgent),
		WithCheckpoints(cpMgr),
		WithEventBus(bus),
		WithOutbox(ob),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine WT: %v", err)
	}
	if _, err := engWT.CreateRun(ctx, RunSpec{
		ID:    "run-wt",
		Title: "worktree handoff",
		Nodes: []NodeSpec{
			{ID: "ag-wt", Kind: NodeKindAgent, ProjectID: projID, RepoPath: repoDir, PromptSpec: "create file"},
			{ID: "ex-wt", Kind: NodeKindExec, ProjectID: projID, RepoPath: repoDir, PromptSpec: fmt.Sprintf("test -f from-agent.txt && pwd > %s", wtMarker), DependsOn: []string{"ag-wt"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-wt: %v", err)
	}
	wtRV, err := engWT.ExecuteRun(ctx, "run-wt")
	if err != nil || wtRV.Status != "completed" {
		t.Fatalf("run-wt failed: rv=%+v err=%v", wtRV, err)
	}
	gotPWDBytes, err := os.ReadFile(wtMarker)
	if err != nil {
		t.Fatalf("read exec-pwd.txt: %v", err)
	}
	gotPWD := strings.TrimSpace(string(gotPWDBytes))
	var agWT string
	for _, nv := range wtRV.Nodes {
		if nv.ID == "ag-wt" {
			agWT = nv.WorktreePath
			if nv.WorkerSessionID == nil || *nv.WorkerSessionID != agentSID {
				t.Fatalf("expected worker_session_id=%q, got %v", agentSID, nv.WorkerSessionID)
			}
		}
	}
	if agWT == "" || gotPWD != agWT {
		t.Fatalf("exec did not inherit agent worktree: execPWD=%q agentWT=%q", gotPWD, agWT)
	}
	var cpCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM checkpoints WHERE session_id = ?;`, agentSID,
	).Scan(&cpCount); err != nil || cpCount != 1 {
		t.Fatalf("expected 1 checkpoint for %s, got %d err=%v", agentSID, cpCount, err)
	}

	// 2. SteerNode against real ACPAgentNodeRunner + ace-fake-acp ([FAKE:WAIT_STEER]) and ErrNodeNotSteerable checks.
	readySteer := make(chan struct{}, 1)
	mgr := acp.NewWorkerManager(acp.WithStore(store), acp.WithClock(clock), acp.WithManagerLimits(2, 0, 0, 0, 0))
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })
	steerDir := filepath.Join(base, "steer-flow")
	acpRunner := &ACPAgentNodeRunner{
		Manager: mgr,
		Build: func(req AgentNodeRequest) acp.SessionConfig {
			return acp.SessionConfig{
				SessionID:      req.SessionID,
				EngineID:       "fake",
				EngineSpec:     config.EngineSpec{Command: fakeACPBin, SupportsMidTurnSteer: true},
				ModelID:        "fake-m",
				RoleID:         config.RoleImplementer,
				WorktreePath:   base,
				RuntimeDir:     filepath.Join(base, "rt-flow"),
				SteerDir:       steerDir,
				ACECommand:     fakeACPBin,
				HookBinary:     fakeACPBin,
				HookArgsPrefix: []string{"--run-hook"},
				Callbacks: acp.WorkerCallbacks{
					OnUpdate: func(ev acp.UpdateEvent) {
						if ev.Kind == "fake_ready" && ev.Ready == "wait_steer" {
							select {
							case readySteer <- struct{}{}:
							default:
							}
						}
					},
				},
			}
		},
	}
	engSteer, err := NewFlowEngine(store, WithClock(clock), WithBackend(local), WithAgentRunner(acpRunner))
	if err != nil {
		t.Fatalf("NewFlowEngine steer: %v", err)
	}
	if _, err := engSteer.CreateRun(ctx, RunSpec{
		ID:    "run-steer",
		Title: "steer",
		Nodes: []NodeSpec{
			{ID: "ag-steer", Kind: NodeKindAgent, PromptSpec: "[FAKE:WAIT_STEER]"},
			{ID: "ex-nosteer", Kind: NodeKindExec, PromptSpec: "echo hi", DependsOn: []string{"ag-steer"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-steer: %v", err)
	}
	if _, err := engSteer.SteerNode(ctx, "missing", "ag-steer", "x"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("expected ErrFlowRunNotFound, got %v", err)
	}
	if _, err := engSteer.SteerNode(ctx, "run-steer", "missing", "x"); !errors.Is(err, ErrFlowNodeNotFound) {
		t.Fatalf("expected ErrFlowNodeNotFound, got %v", err)
	}
	if _, err := engSteer.SteerNode(ctx, "run-steer", "ex-nosteer", "x"); !errors.Is(err, ErrNodeNotSteerable) {
		t.Fatalf("expected ErrNodeNotSteerable on exec node, got %v", err)
	}
	steerDone := make(chan error, 1)
	go func() {
		_, rerr := engSteer.ExecuteRun(ctx, "run-steer")
		steerDone <- rerr
	}()
	<-readySteer
	deliv, err := engSteer.SteerNode(ctx, "run-steer", "ag-steer", "course-correction")
	if err != nil || deliv.Mode != "steer" {
		t.Fatalf("SteerNode failed: deliv=%+v err=%v", deliv, err)
	}
	if err := <-steerDone; err != nil {
		t.Fatalf("run-steer failed: %v", err)
	}

	// 3. StopNode cancels running node synchronously and blocks downstream dependent launch.
	depMarker := filepath.Join(base, "dep-ran.marker")
	stopStarted := make(chan struct{}, 1)
	localStop := gate.NewLocalExecutor(config.ExecutionConfig{},
		gate.WithLocalClock(clock),
		gate.WithLocalHooks(gate.ExecutorHooks{
			OnStarted: func(_, _ string, _ int) {
				select {
				case stopStarted <- struct{}{}:
				default:
				}
			},
		}),
	)
	engStop, err := NewFlowEngine(store, WithClock(clock), WithBackend(localStop))
	if err != nil {
		t.Fatalf("NewFlowEngine stop: %v", err)
	}
	if err := engStop.StopNode(ctx, "missing", "x"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("expected ErrFlowRunNotFound on StopNode, got %v", err)
	}
	if _, err := engStop.CreateRun(ctx, RunSpec{
		ID:    "run-stop",
		Title: "stop node",
		Nodes: []NodeSpec{
			{ID: "st-a", Kind: NodeKindExec, PromptSpec: "exec sleep 60"},
			{ID: "st-b", Kind: NodeKindExec, PromptSpec: "touch " + depMarker, DependsOn: []string{"st-a"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-stop: %v", err)
	}
	if err := engStop.StopNode(ctx, "run-stop", "nope"); !errors.Is(err, ErrFlowNodeNotFound) {
		t.Fatalf("expected ErrFlowNodeNotFound on StopNode, got %v", err)
	}
	stopRunDone := make(chan struct {
		rv  RunView
		err error
	}, 1)
	go func() {
		rv, rerr := engStop.ExecuteRun(ctx, "run-stop")
		stopRunDone <- struct {
			rv  RunView
			err error
		}{rv, rerr}
	}()
	<-stopStarted
	if err := engStop.StopNode(ctx, "run-stop", "st-a"); err != nil {
		t.Fatalf("StopNode st-a: %v", err)
	}
	stopOut := <-stopRunDone
	if stopOut.err == nil {
		t.Fatalf("expected non-nil error from ExecuteRun after StopNode")
	}
	stopRV := stopOut.rv
	if stopRV.Status != "failed" {
		t.Fatalf("expected run-stop failed after StopNode, got %s", stopRV.Status)
	}
	if _, serr := os.Stat(depMarker); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("downstream dependent st-b ran after StopNode(st-a)!")
	}

	// 4. WithAutoRepair: (< 3 strikes fixes -> superseded; persistent failure -> stops at strike 3 with 2 repair calls).
	fixFlag := filepath.Join(base, "repaired.flag")
	var repairFixCalls atomic.Int32
	repFixAgent := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			repairFixCalls.Add(1)
			if err := os.WriteFile(fixFlag, []byte("fixed"), 0o644); err != nil {
				return AgentNodeResult{}, err
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "fixed"}, nil
		},
	}
	engRepOK, err := NewFlowEngine(store, WithClock(clock), WithBackend(local), WithAgentRunner(repFixAgent), WithAutoRepair(true))
	if err != nil {
		t.Fatalf("NewFlowEngine repOK: %v", err)
	}
	if _, err := engRepOK.CreateRun(ctx, RunSpec{
		ID:    "run-rep-ok",
		Title: "auto repair ok",
		Nodes: []NodeSpec{{ID: "ex-rep-ok", Kind: NodeKindExec, PromptSpec: "test -f " + fixFlag}},
	}); err != nil {
		t.Fatalf("CreateRun run-rep-ok: %v", err)
	}
	repOKRV, err := engRepOK.ExecuteRun(ctx, "run-rep-ok")
	if err != nil || repOKRV.Status != "completed" || repairFixCalls.Load() != 1 || repOKRV.Nodes[0].ResolutionState != ResolutionSuperseded {
		t.Fatalf("auto repair success unexpected: rv=%+v calls=%d err=%v", repOKRV, repairFixCalls.Load(), err)
	}

	var repairFailCalls atomic.Int32
	repFailAgent := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			repairFailCalls.Add(1)
			return AgentNodeResult{SessionID: req.SessionID, Summary: "tried"}, nil
		},
	}
	engRep3, err := NewFlowEngine(store, WithClock(clock), WithBackend(local), WithAgentRunner(repFailAgent), WithAutoRepair(true))
	if err != nil {
		t.Fatalf("NewFlowEngine rep3: %v", err)
	}
	if _, err := engRep3.CreateRun(ctx, RunSpec{
		ID:    "run-rep-3",
		Title: "auto repair 3 strikes",
		Nodes: []NodeSpec{{ID: "ex-rep-3", Kind: NodeKindExec, PromptSpec: "echo boom >&2; exit 1"}},
	}); err != nil {
		t.Fatalf("CreateRun run-rep-3: %v", err)
	}
	rep3RV, rep3Err := engRep3.ExecuteRun(ctx, "run-rep-3")
	if rep3Err == nil || repairFailCalls.Load() != 2 || rep3RV.Nodes[0].ConsecutiveGateFailures != 3 || !strings.Contains(rep3RV.Nodes[0].ErrorSummary, "boom") {
		t.Fatalf("auto repair 3-strike unexpected: rv=%+v calls=%d err=%v", rep3RV.Nodes[0], repairFailCalls.Load(), rep3Err)
	}

	// 5. ResourceLock mutual exclusion across independent concurrent nodes.
	var lockActive, lockMax atomic.Int32
	rlAgent := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			cur := lockActive.Add(1)
			for {
				old := lockMax.Load()
				if cur <= old || lockMax.CompareAndSwap(old, cur) {
					break
				}
			}
			// Yield scheduler briefly without time.Sleep to give concurrent goroutine a chance if unlocked.
			for i := 0; i < 100; i++ {
				if lockActive.Load() > 1 {
					break
				}
			}
			lockActive.Add(-1)
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	engRL, err := NewFlowEngine(store, WithClock(clock), WithAgentRunner(rlAgent))
	if err != nil {
		t.Fatalf("NewFlowEngine RL: %v", err)
	}
	if _, err := engRL.CreateRun(ctx, RunSpec{
		ID:    "run-rl",
		Title: "resource lock",
		Nodes: []NodeSpec{
			{ID: "rl-1", Kind: NodeKindAgent, ResourceLock: "gpu0"},
			{ID: "rl-2", Kind: NodeKindAgent, ResourceLock: "gpu0"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-rl: %v", err)
	}
	if _, err := engRL.ExecuteRun(ctx, "run-rl"); err != nil {
		t.Fatalf("ExecuteRun run-rl: %v", err)
	}
	if lockMax.Load() != 1 {
		t.Fatalf("ResourceLock violated: max concurrent=%d, want 1", lockMax.Load())
	}

	// 6. RecoverInterruptedRuns clears orphaned running flow_runs and flow_nodes.
	now := clock.Now().Unix()
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_runs(id, title, current_wave, total_waves, status, created_at) VALUES ('run-orphan', 'orphan', 1, 1, 'running', ?);`, now,
	); err != nil {
		t.Fatalf("insert orphan run: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, status, resolution_state, consecutive_gate_failures, updated_at) VALUES ('nd-orphan', 'run-orphan', 1, 'exec', 'orphan', 'running', 'unresolved', 0, ?);`, now,
	); err != nil {
		t.Fatalf("insert orphan node: %v", err)
	}
	recRuns, recNodes, err := engRL.RecoverInterruptedRuns(ctx)
	if err != nil || recRuns != 1 || recNodes != 1 {
		t.Fatalf("RecoverInterruptedRuns = (%d,%d,%v), want (1,1,nil)", recRuns, recNodes, err)
	}
	var runningRuns, runningNodes int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs WHERE status = 'running';`).Scan(&runningRuns); err != nil {
		t.Fatalf("count running runs: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE status = 'running';`).Scan(&runningNodes); err != nil {
		t.Fatalf("count running nodes: %v", err)
	}
	if runningRuns != 0 || runningNodes != 0 {
		t.Fatalf("expected 0 running rows after recovery, got runs=%d nodes=%d", runningRuns, runningNodes)
	}
	orphRV, err := engRL.GetRun(ctx, "run-orphan")
	if err != nil || orphRV.Status != "failed" || orphRV.Nodes[0].Status != "infra_error" || orphRV.Nodes[0].ConsecutiveGateFailures != 0 {
		t.Fatalf("unexpected recovered state: %+v err=%v", orphRV, err)
	}
}

func TestFlowPreSkippedCascadeMidRunSkipAndTerminalGuards(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()
	local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))

	eng, err := NewFlowEngine(store, WithClock(clock), WithBackend(local), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. A (queued) -> B (skipped) -> C (queued) cascades cleanly to execute C.
	cMarker1 := filepath.Join(base, "c1.ran")
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-preskip-queued",
		Title: "preskip queued",
		Nodes: []NodeSpec{
			{ID: "psq-a", Kind: NodeKindExec, PromptSpec: "echo a"},
			{ID: "psq-b", Kind: NodeKindExec, PromptSpec: "exit 1", DependsOn: []string{"psq-a"}},
			{ID: "psq-c", Kind: NodeKindExec, PromptSpec: "touch " + cMarker1, DependsOn: []string{"psq-b"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-preskip-queued: %v", err)
	}
	if err := eng.SkipNode(ctx, "run-preskip-queued", "psq-b"); err != nil {
		t.Fatalf("SkipNode psq-b: %v", err)
	}
	rv1, err := eng.ExecuteRun(ctx, "run-preskip-queued")
	if err != nil || rv1.Status != "completed" {
		t.Fatalf("run-preskip-queued failed: rv=%+v err=%v", rv1, err)
	}
	if _, serr := os.Stat(cMarker1); serr != nil {
		t.Fatalf("expected psq-c to run through skipped psq-b: %v", serr)
	}
	assertNodeStatus(t, rv1, "psq-a", "done")
	assertNodeStatus(t, rv1, "psq-b", "skipped")
	assertNodeStatus(t, rv1, "psq-c", "done")

	// 2. A (failed) -> B (skipped) -> C (queued) cascades cleanly to execute C when A succeeds on resume.
	aFlag := filepath.Join(base, "a2.ok")
	cMarker2 := filepath.Join(base, "c2.ran")
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-preskip-failed",
		Title: "preskip failed",
		Nodes: []NodeSpec{
			{ID: "psf-a", Kind: NodeKindExec, PromptSpec: "test -f " + aFlag},
			{ID: "psf-b", Kind: NodeKindExec, PromptSpec: "exit 1", DependsOn: []string{"psf-a"}},
			{ID: "psf-c", Kind: NodeKindExec, PromptSpec: "touch " + cMarker2, DependsOn: []string{"psf-b"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-preskip-failed: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, "run-preskip-failed"); err == nil {
		t.Fatal("expected initial run-preskip-failed execution to fail at psf-a")
	}
	if err := eng.SkipNode(ctx, "run-preskip-failed", "psf-b"); err != nil {
		t.Fatalf("SkipNode psf-b: %v", err)
	}
	if err := os.WriteFile(aFlag, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write aFlag: %v", err)
	}
	rv2, err := eng.ExecuteRun(ctx, "run-preskip-failed")
	if err != nil || rv2.Status != "completed" {
		t.Fatalf("run-preskip-failed resume failed: rv=%+v err=%v", rv2, err)
	}
	if _, serr := os.Stat(cMarker2); serr != nil {
		t.Fatalf("expected psf-c to run through skipped psf-b after psf-a succeeded: %v", serr)
	}
	assertNodeStatus(t, rv2, "psf-a", "done")
	assertNodeStatus(t, rv2, "psf-b", "skipped")
	assertNodeStatus(t, rv2, "psf-c", "done")

	// 3. Mid-run SkipNode on a 'queued' node advances dependents cleanly.
	qAEntered := make(chan struct{})
	qARelease := make(chan struct{})
	var qCRan atomic.Bool
	qRunner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			switch req.NodeID {
			case "mq-a":
				close(qAEntered)
				<-qARelease
			case "mq-b":
				return AgentNodeResult{}, errors.New("mq-b should have been skipped")
			case "mq-c":
				qCRan.Store(true)
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	engMQ, err := NewFlowEngine(store, WithClock(clock), WithAgentRunner(qRunner), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine MQ: %v", err)
	}
	if _, err := engMQ.CreateRun(ctx, RunSpec{
		ID:    "run-skip-queued",
		Title: "skip queued mid-run",
		Nodes: []NodeSpec{
			{ID: "mq-a", Kind: NodeKindAgent},
			{ID: "mq-b", Kind: NodeKindAgent, DependsOn: []string{"mq-a"}},
			{ID: "mq-c", Kind: NodeKindAgent, DependsOn: []string{"mq-b"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-skip-queued: %v", err)
	}
	mqDone := make(chan struct {
		rv  RunView
		err error
	}, 1)
	go func() {
		rv, rerr := engMQ.ExecuteRun(ctx, "run-skip-queued")
		mqDone <- struct {
			rv  RunView
			err error
		}{rv, rerr}
	}()
	<-qAEntered
	if err := engMQ.SkipNode(ctx, "run-skip-queued", "mq-b"); err != nil {
		t.Fatalf("SkipNode mq-b mid-run: %v", err)
	}
	close(qARelease)
	mqOut := <-mqDone
	if mqOut.err != nil || mqOut.rv.Status != "completed" || !qCRan.Load() {
		t.Fatalf("run-skip-queued unexpected: rv=%+v qCRan=%v err=%v", mqOut.rv, qCRan.Load(), mqOut.err)
	}
	mqB := assertNodeStatus(t, mqOut.rv, "mq-b", "skipped")
	mqC := assertNodeStatus(t, mqOut.rv, "mq-c", "done")
	if mqB.CompletedOrder == nil || mqC.CompletedOrder == nil || *mqB.CompletedOrder >= *mqC.CompletedOrder {
		t.Fatalf("expected mq-b completed_order < mq-c completed_order, got %v vs %v", mqB.CompletedOrder, mqC.CompletedOrder)
	}

	// 4. Mid-run SkipNode on a 'running' node cancels it and immediately advances dependents while sibling runs.
	rAEntered := make(chan struct{})
	rARelease := make(chan struct{})
	rBEntered := make(chan struct{})
	rCEntered := make(chan struct{})
	rRunner := &barrierAgentRunner{
		fn: func(nctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			switch req.NodeID {
			case "mr-a":
				close(rAEntered)
				<-rARelease
			case "mr-b":
				close(rBEntered)
				<-nctx.Done()
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: nctx.Err().Error()}, nctx.Err()
			case "mr-c":
				close(rCEntered)
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	engMR, err := NewFlowEngine(store, WithClock(clock), WithAgentRunner(rRunner), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine MR: %v", err)
	}
	if _, err := engMR.CreateRun(ctx, RunSpec{
		ID:    "run-skip-running",
		Title: "skip running mid-run",
		Nodes: []NodeSpec{
			{ID: "mr-a", Kind: NodeKindAgent},
			{ID: "mr-b", Kind: NodeKindAgent},
			{ID: "mr-c", Kind: NodeKindAgent, DependsOn: []string{"mr-b"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-skip-running: %v", err)
	}
	mrDone := make(chan struct {
		rv  RunView
		err error
	}, 1)
	go func() {
		rv, rerr := engMR.ExecuteRun(ctx, "run-skip-running")
		mrDone <- struct {
			rv  RunView
			err error
		}{rv, rerr}
	}()
	<-rAEntered
	<-rBEntered
	if err := engMR.SkipNode(ctx, "run-skip-running", "mr-b"); err != nil {
		t.Fatalf("SkipNode mr-b while running: %v", err)
	}
	// mr-c MUST advance immediately while mr-a is still blocked on rARelease.
	<-rCEntered
	close(rARelease)
	mrOut := <-mrDone
	if mrOut.err != nil || mrOut.rv.Status != "completed" {
		t.Fatalf("run-skip-running unexpected: rv=%+v err=%v", mrOut.rv, mrOut.err)
	}
	assertNodeStatus(t, mrOut.rv, "mr-a", "done")
	mrB := assertNodeStatus(t, mrOut.rv, "mr-b", "skipped")
	mrC := assertNodeStatus(t, mrOut.rv, "mr-c", "done")
	if mrB.ResolutionState != ResolutionAutoDismissed {
		t.Fatalf("expected mr-b auto_dismissed after run completed, got %q", mrB.ResolutionState)
	}
	if mrB.CompletedOrder == nil || mrC.CompletedOrder == nil || *mrB.CompletedOrder >= *mrC.CompletedOrder {
		t.Fatalf("expected mr-b completed_order < mr-c completed_order, got %v vs %v", mrB.CompletedOrder, mrC.CompletedOrder)
	}

	// 5. Terminal-state guards: StopNode rejects 'done' node; CancelRun rejects 'completed' run.
	if err := engMR.StopNode(ctx, "run-skip-running", "mr-a"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("expected ErrInvalidNodeState stopping done node, got %v", err)
	}
	if err := engMR.CancelRun(ctx, "run-skip-running"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("expected ErrInvalidNodeState canceling completed run, got %v", err)
	}
	afterGuard, err := engMR.GetRun(ctx, "run-skip-running")
	if err != nil {
		t.Fatalf("GetRun after terminal guards: %v", err)
	}
	if afterGuard.Status != "completed" {
		t.Fatalf("completed run overwritten by CancelRun: %+v", afterGuard)
	}
	assertNodeStatus(t, afterGuard, "mr-a", "done")
	assertNodeStatus(t, afterGuard, "mr-b", "skipped")
	assertNodeStatus(t, afterGuard, "mr-c", "done")

	// 6. StopNode mid-run on a queued node causes ExecuteRun to fail with a non-nil error.
	stAEntered := make(chan struct{})
	stARelease := make(chan struct{})
	stRunner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			if req.NodeID == "stq-a" {
				close(stAEntered)
				<-stARelease
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	engSTQ, err := NewFlowEngine(store, WithClock(clock), WithAgentRunner(stRunner), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine STQ: %v", err)
	}
	if _, err := engSTQ.CreateRun(ctx, RunSpec{
		ID:    "run-stop-queued",
		Title: "stop queued mid-run",
		Nodes: []NodeSpec{
			{ID: "stq-a", Kind: NodeKindAgent},
			{ID: "stq-b", Kind: NodeKindAgent, DependsOn: []string{"stq-a"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-stop-queued: %v", err)
	}
	stqDone := make(chan struct {
		rv  RunView
		err error
	}, 1)
	go func() {
		rv, rerr := engSTQ.ExecuteRun(ctx, "run-stop-queued")
		stqDone <- struct {
			rv  RunView
			err error
		}{rv, rerr}
	}()
	<-stAEntered
	if err := engSTQ.StopNode(ctx, "run-stop-queued", "stq-b"); err != nil {
		t.Fatalf("StopNode stq-b: %v", err)
	}
	close(stARelease)
	stqOut := <-stqDone
	if stqOut.rv.Status != "failed" || stqOut.err == nil {
		t.Fatalf("expected failed status and non-nil error after StopNode(stq-b), got rv=%+v err=%v", stqOut.rv, stqOut.err)
	}
}

func assertNodeStatus(t *testing.T, rv RunView, nodeID, wantStatus string) NodeView {
	t.Helper()
	for _, nv := range rv.Nodes {
		if nv.ID == nodeID {
			if nv.Status != wantStatus {
				t.Fatalf("run %s node %s status = %q, want %q", rv.ID, nodeID, nv.Status, wantStatus)
			}
			return nv
		}
	}
	t.Fatalf("run %s missing node %s", rv.ID, nodeID)
	return NodeView{}
}

func assertNodeResolutionDB(t *testing.T, store *db.Store, nodeID, want string) {
	t.Helper()
	var got string
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT resolution_state FROM flow_nodes WHERE id = ?;`, nodeID,
	).Scan(&got); err != nil {
		t.Fatalf("query resolution_state for %s: %v", nodeID, err)
	}
	if got != want {
		t.Fatalf("node %s resolution_state = %q, want %q", nodeID, got, want)
	}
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

type customTestNodeExecutor struct {
	mu       sync.Mutex
	kind     string
	started  chan string
	release  chan struct{}
	steered  []string
	stopped  []string
	executed []string
}

func (c *customTestNodeExecutor) Kind() string { return c.kind }

func (c *customTestNodeExecutor) Execute(ctx context.Context, nctx NodeExecContext) NodeOutcome {
	c.mu.Lock()
	c.executed = append(c.executed, nctx.Spec.ID)
	c.mu.Unlock()
	if c.started != nil {
		c.started <- nctx.Spec.ID
	}
	if c.release != nil {
		select {
		case <-c.release:
		case <-ctx.Done():
			return NodeOutcome{Status: "canceled", ErrSummary: "canceled", Err: ctx.Err()}
		}
	}
	return NodeOutcome{Status: "done"}
}

func (c *customTestNodeExecutor) Steer(_ context.Context, _ string, nv NodeView, text string) (acp.DeliveryResult, error) {
	if nv.Status != "running" {
		return acp.DeliveryResult{}, ErrNodeNotSteerable
	}
	c.mu.Lock()
	c.steered = append(c.steered, nv.ID+":"+text)
	c.mu.Unlock()
	return acp.DeliveryResult{Mode: "steer"}, nil
}

func (c *customTestNodeExecutor) Stop(_ context.Context, _ string, nv NodeView) error {
	c.mu.Lock()
	c.stopped = append(c.stopped, nv.ID)
	c.mu.Unlock()
	return nil
}

func TestCustomNodeExecutorExecuteSteerAndStop(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	_, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	// 1. ExecuteRun + SteerNode with a custom registered NodeExecutor kind.
	customExec := &customTestNodeExecutor{
		kind:    "custom_step",
		started: make(chan string, 2),
		release: make(chan struct{}),
	}
	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithNodeExecutor(customExec))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-custom-exec",
		Title: "custom node executor",
		Nodes: []NodeSpec{
			{ID: "c1", Kind: "custom_step", PromptSpec: "step-1"},
		},
	}); err != nil {
		t.Fatalf("CreateRun custom_step: %v", err)
	}

	type runOut struct {
		rv  RunView
		err error
	}
	doneCh := make(chan runOut, 1)
	go func() {
		rv, rerr := eng.ExecuteRun(ctx, "run-custom-exec")
		doneCh <- runOut{rv: rv, err: rerr}
	}()

	startedID := <-customExec.started
	if startedID != "c1" {
		t.Fatalf("startedID = %q, want c1", startedID)
	}
	deliv, serr := eng.SteerNode(ctx, "run-custom-exec", "c1", "adjust-target")
	if serr != nil || deliv.Mode != "steer" {
		t.Fatalf("SteerNode custom_step = (%+v, %v), want steer", deliv, serr)
	}
	close(customExec.release)

	res := <-doneCh
	if res.err != nil || res.rv.Status != "completed" {
		t.Fatalf("ExecuteRun custom_step = (%+v, %v), want completed", res.rv, res.err)
	}
	assertNodeStatus(t, res.rv, "c1", "done")

	// 2. StopNode dispatches to custom NodeExecutor.Stop and cancels the running node.
	stopExec := &customTestNodeExecutor{
		kind:    "custom_stop",
		started: make(chan string, 1),
		release: make(chan struct{}),
	}
	eng2, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithNodeExecutor(stopExec))
	if err != nil {
		t.Fatalf("NewFlowEngine eng2: %v", err)
	}
	if _, err := eng2.CreateRun(ctx, RunSpec{
		ID:    "run-custom-stop",
		Title: "custom stop",
		Nodes: []NodeSpec{
			{ID: "cs1", Kind: "custom_stop", PromptSpec: "wait"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-custom-stop: %v", err)
	}
	done2 := make(chan runOut, 1)
	go func() {
		rv, rerr := eng2.ExecuteRun(ctx, "run-custom-stop")
		done2 <- runOut{rv: rv, err: rerr}
	}()
	<-stopExec.started
	if err := eng2.StopNode(ctx, "run-custom-stop", "cs1"); err != nil {
		t.Fatalf("StopNode cs1: %v", err)
	}
	out2 := <-done2
	if out2.rv.Status != "failed" {
		t.Fatalf("expected failed run after StopNode, got %+v", out2.rv)
	}
	assertNodeStatus(t, out2.rv, "cs1", "canceled")

	customExec.mu.Lock()
	gotSteered := append([]string(nil), customExec.steered...)
	customExec.mu.Unlock()
	if len(gotSteered) != 1 || gotSteered[0] != "c1:adjust-target" {
		t.Fatalf("unexpected steered list: %v", gotSteered)
	}
	stopExec.mu.Lock()
	gotStopped := append([]string(nil), stopExec.stopped...)
	stopExec.mu.Unlock()
	if len(gotStopped) != 1 || gotStopped[0] != "cs1" {
		t.Fatalf("unexpected stopped list: %v", gotStopped)
	}
}

func initTestGitRepo(t *testing.T, dir string) {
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

func TestPurgeExpiredNodesExact7DayBoundaryWorktreesAndGhostRunPrune(t *testing.T) {
	ctx := context.Background()
	startTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(startTime)
	base, store, bus, ob, sink := setupFlowEnv(t, clock)

	if FlowNodeRetentionSec != 604800 {
		t.Fatalf("FlowNodeRetentionSec = %d, want 604800", FlowNodeRetentionSec)
	}

	repoDir := filepath.Join(base, "repo")
	initTestGitRepo(t, repoDir)
	wtRoot := filepath.Join(base, "worktrees")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatalf("mkdir worktreesRoot: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p1', 'P1', 'app', 'Proj1', ?, 'blue', ?);`,
		repoDir, startTime.Unix(),
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	// Seed origin session and worker session referencing nodes/runs.
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                "sess-origin-full",
		PrimaryProjectID:  strPtrFlow("p1"),
		Title:             "origin full",
		Source:            "web",
		WorktreePath:      repoDir,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         startTime.Unix(),
	}); err != nil {
		t.Fatalf("insert sess-origin-full: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                "sess-origin-partial",
		PrimaryProjectID:  strPtrFlow("p1"),
		Title:             "origin partial",
		Source:            "web",
		WorktreePath:      repoDir,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         startTime.Unix(),
	}); err != nil {
		t.Fatalf("insert sess-origin-partial: %v", err)
	}

	eng, err := NewFlowEngine(store,
		WithClock(clock),
		WithWorktreesRoot(wtRoot),
		WithEventBus(bus),
		WithOutbox(ob),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. Full expiry run with real allocated git worktree & branch, plus unresolved outbox notification.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:               "run-full",
		PrimaryProjectID: strPtrFlow("p1"),
		OriginSessionID:  strPtrFlow("sess-origin-full"),
		Title:            "Full expiry run",
		Nodes: []NodeSpec{
			{ID: "n-full-git", Kind: NodeKindAgent, ProjectID: "p1", RepoPath: repoDir, Title: "Git node", PromptSpec: "work"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-full: %v", err)
	}
	allocatedWT, err := eng.allocateNodeWorktree(ctx, repoDir, "p1", "run-full", "n-full-git")
	if err != nil {
		t.Fatalf("allocateNodeWorktree: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'failed', worktree_path = ?, updated_at = ? WHERE id = 'n-full-git';`,
		allocatedWT, startTime.Unix(),
	); err != nil {
		t.Fatalf("update n-full-git: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-full';`,
		startTime.Unix(),
	); err != nil {
		t.Fatalf("update run-full: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET flow_node_id = 'n-full-git' WHERE id = 'sess-origin-full';`,
	); err != nil {
		t.Fatalf("bind flow_node_id on sess-origin-full: %v", err)
	}
	if _, _, err := ob.Enqueue(ctx, notify.EnqueueParams{
		EventDedupKey:     "flow_node:n-full-git:1",
		ExternalUpsertKey: "flow_node:n-full-git",
		Tier:              1,
		PayloadJSON:       `{"node":"n-full-git"}`,
	}); err != nil {
		t.Fatalf("enqueue outbox n-full-git: %v", err)
	}

	// 2. Partial run: n-part-old expires at exact 604800s; n-part-fresh is at 604799s (kept); edge between them deleted.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:               "run-partial",
		PrimaryProjectID: strPtrFlow("p1"),
		OriginSessionID:  strPtrFlow("sess-origin-partial"),
		Title:            "Partial run",
		Nodes: []NodeSpec{
			{ID: "n-part-old", Kind: NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Old node", PromptSpec: "echo old"},
			{ID: "n-part-fresh", Kind: NodeKindExec, ProjectID: "p1", RepoPath: repoDir, Title: "Fresh node", PromptSpec: "echo fresh", DependsOn: []string{"n-part-old"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-partial: %v", err)
	}
	// Put repoDir itself as worktree_path on n-part-old to prove repo root is NEVER removed.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'done', worktree_path = ?, updated_at = ? WHERE id = 'n-part-old';`,
		repoDir, startTime.Unix(),
	); err != nil {
		t.Fatalf("update n-part-old: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'done', updated_at = ? WHERE id = 'n-part-fresh';`,
		startTime.Unix()+1, // at T + 604800s, age is 604799s -> MUST be kept!
	); err != nil {
		t.Fatalf("update n-part-fresh: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = 'run-partial';`,
		startTime.Unix(),
	); err != nil {
		t.Fatalf("update run-partial: %v", err)
	}

	// 3. Guarded runs:
	// (a) Node status = 'running' (even though parent run is failed & old) -> MUST be kept.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-guard-node",
		Title: "Guard running node",
		Nodes: []NodeSpec{
			{ID: "n-guard-running", Kind: NodeKindExec, Title: "Running node", PromptSpec: "echo r"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-guard-node: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'running', updated_at = ? WHERE id = 'n-guard-running';`, startTime.Unix()); err != nil {
		t.Fatalf("mark n-guard-running: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-guard-node';`, startTime.Unix()); err != nil {
		t.Fatalf("mark run-guard-node: %v", err)
	}

	// (b) Parent flow_run status = 'running' -> MUST be kept.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-guard-parent",
		Title: "Guard running parent",
		Nodes: []NodeSpec{
			{ID: "n-guard-parent", Kind: NodeKindExec, Title: "Done under running run", PromptSpec: "echo p"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-guard-parent: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', updated_at = ? WHERE id = 'n-guard-parent';`, startTime.Unix()); err != nil {
		t.Fatalf("mark n-guard-parent: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'running' WHERE id = 'run-guard-parent';`); err != nil {
		t.Fatalf("mark run-guard-parent running: %v", err)
	}

	// (c) Run present in e.activeRuns in-memory -> MUST be kept even if DB status is completed & old.
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-guard-active",
		Title: "Guard in-memory active",
		Nodes: []NodeSpec{
			{ID: "n-guard-active", Kind: NodeKindExec, Title: "Done under activeRuns", PromptSpec: "echo a"},
		},
	}); err != nil {
		t.Fatalf("CreateRun run-guard-active: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET status = 'done', updated_at = ? WHERE id = 'n-guard-active';`, startTime.Unix()); err != nil {
		t.Fatalf("mark n-guard-active: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = 'run-guard-active';`, startTime.Unix()); err != nil {
		t.Fatalf("mark run-guard-active: %v", err)
	}
	eng.mu.Lock()
	eng.activeRuns["run-guard-active"] = &activeRun{}
	eng.mu.Unlock()
	t.Cleanup(func() {
		eng.mu.Lock()
		delete(eng.activeRuns, "run-guard-active")
		eng.mu.Unlock()
	})

	// At T + 604799s (1 second before 7-day boundary): ZERO nodes purged!
	clock.Advance(time.Duration(FlowNodeRetentionSec-1) * time.Second)
	earlyPurged, err := eng.PurgeExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("early PurgeExpiredNodes: %v", err)
	}
	if len(earlyPurged) != 0 {
		t.Fatalf("earlyPurged at 604799s = %v, want empty", earlyPurged)
	}

	// Advance 1 second -> exact 7-day boundary (604800s for startTime, 604799s for n-part-fresh).
	clock.Advance(1 * time.Second)
	purged, err := eng.PurgeExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("PurgeExpiredNodes at 604800s: %v", err)
	}
	wantPurged := []string{"n-full-git", "n-part-old"}
	if !slices.Equal(purged, wantPurged) {
		t.Fatalf("purged = %v, want %v", purged, wantPurged)
	}

	// Verify run-full was pruned (0 remaining nodes), and sess-origin-full refs were cleared.
	if _, err := eng.GetRun(ctx, "run-full"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("GetRun(run-full) err = %v, want ErrFlowRunNotFound", err)
	}
	var fullActiveRun, fullNodeRef sql.NullString
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT active_flow_run_id, flow_node_id FROM sessions WHERE id = 'sess-origin-full';`,
	).Scan(&fullActiveRun, &fullNodeRef); err != nil {
		t.Fatalf("query sess-origin-full: %v", err)
	}
	if fullActiveRun.Valid || fullNodeRef.Valid {
		t.Fatalf("sess-origin-full refs = (%+v, %+v), want both NULL", fullActiveRun, fullNodeRef)
	}

	// Verify run-partial survived with only n-part-fresh, 0 edges, and sess-origin-partial still bound.
	rvPart, err := eng.GetRun(ctx, "run-partial")
	if err != nil {
		t.Fatalf("GetRun(run-partial): %v", err)
	}
	if len(rvPart.Nodes) != 1 || rvPart.Nodes[0].ID != "n-part-fresh" {
		t.Fatalf("run-partial nodes = %+v, want [n-part-fresh]", rvPart.Nodes)
	}
	if len(rvPart.Edges) != 0 {
		t.Fatalf("run-partial edges = %+v, want empty", rvPart.Edges)
	}
	var partActiveRun sql.NullString
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT active_flow_run_id FROM sessions WHERE id = 'sess-origin-partial';`,
	).Scan(&partActiveRun); err != nil {
		t.Fatalf("query sess-origin-partial: %v", err)
	}
	if !partActiveRun.Valid || partActiveRun.String != "run-partial" {
		t.Fatalf("sess-origin-partial.active_flow_run_id = %+v, want run-partial", partActiveRun)
	}

	// Verify all 3 guarded runs & nodes survived untouched.
	for _, tc := range []struct{ runID, nodeID string }{
		{"run-guard-node", "n-guard-running"},
		{"run-guard-parent", "n-guard-parent"},
		{"run-guard-active", "n-guard-active"},
	} {
		rv, gerr := eng.GetRun(ctx, tc.runID)
		if gerr != nil {
			t.Fatalf("guarded GetRun(%s): %v", tc.runID, gerr)
		}
		if len(rv.Nodes) != 1 || rv.Nodes[0].ID != tc.nodeID {
			t.Fatalf("guarded run %s nodes = %+v, want [%s]", tc.runID, rv.Nodes, tc.nodeID)
		}
	}

	// Verify e.nodeMeta cleared for purged nodes.
	eng.mu.Lock()
	_, hasFullMeta := eng.nodeMeta[nodeMetaKey("run-full", "n-full-git")]
	_, hasPartOldMeta := eng.nodeMeta[nodeMetaKey("run-partial", "n-part-old")]
	_, hasPartFreshMeta := eng.nodeMeta[nodeMetaKey("run-partial", "n-part-fresh")]
	eng.mu.Unlock()
	if hasFullMeta || hasPartOldMeta || !hasPartFreshMeta {
		t.Fatalf("nodeMeta presence = (full=%v, old=%v, fresh=%v), want (false, false, true)", hasFullMeta, hasPartOldMeta, hasPartFreshMeta)
	}

	// Verify outbox_notifications and sink resolved for flow_node:n-full-git.
	var outboxRes sql.NullInt64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT resolved_at FROM outbox_notifications WHERE external_upsert_key = 'flow_node:n-full-git';`,
	).Scan(&outboxRes); err != nil {
		t.Fatalf("query outbox flow_node:n-full-git: %v", err)
	}
	if !outboxRes.Valid {
		t.Fatal("expected outbox_notifications resolved_at set for flow_node:n-full-git")
	}
	if got := sink.count("flow_node:n-full-git"); got != 1 {
		t.Fatalf("sink resolve count for flow_node:n-full-git = %d, want 1", got)
	}

	// Verify managed git worktree and branch ace/flow-run-full-n-full-git were removed, while repoDir is intact.
	if _, err := os.Stat(allocatedWT); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed worktree %s removed, stat err = %v", allocatedWT, err)
	}
	checkBranch := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/ace/flow-run-full-n-full-git")
	checkBranch.Dir = repoDir
	if checkBranch.Run() == nil {
		t.Fatal("expected branch ace/flow-run-full-n-full-git to be deleted")
	}
	if data, err := os.ReadFile(filepath.Join(repoDir, "README.md")); err != nil || string(data) != "hello\n" {
		t.Fatalf("project repo root damaged: data=%q err=%v", string(data), err)
	}

	// Advance 1 more second -> n-part-fresh expires (age 604800s), pruning run-partial and clearing sess-origin-partial.
	clock.Advance(1 * time.Second)
	purged2, err := eng.PurgeExpiredNodes(ctx)
	if err != nil {
		t.Fatalf("second PurgeExpiredNodes: %v", err)
	}
	if !slices.Equal(purged2, []string{"n-part-fresh"}) {
		t.Fatalf("purged2 = %v, want [n-part-fresh]", purged2)
	}
	if _, err := eng.GetRun(ctx, "run-partial"); !errors.Is(err, ErrFlowRunNotFound) {
		t.Fatalf("GetRun(run-partial) after full expiry err = %v, want ErrFlowRunNotFound", err)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT active_flow_run_id FROM sessions WHERE id = 'sess-origin-partial';`,
	).Scan(&partActiveRun); err != nil {
		t.Fatalf("re-query sess-origin-partial: %v", err)
	}
	if partActiveRun.Valid {
		t.Fatalf("sess-origin-partial.active_flow_run_id = %q, want NULL", partActiveRun.String)
	}
}

func TestFlowMilestoneProgressPersistenceAndDetachedFallback(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Unix(1750000000, 0).UTC())
	base, store, bus, _, _ := setupFlowEnv(t, clock)

	backend := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  2,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 10,
		SyncExecTimeoutS:  10,
		ActivityTimeoutS:  10,
	}, gate.WithLocalClock(clock), gate.WithLocalStore(store), gate.WithLocalEventBus(bus))
	t.Cleanup(func() {
		if serr := backend.Shutdown(context.Background()); serr != nil {
			t.Errorf("backend.Shutdown: %v", serr)
		}
	})

	eng, err := NewFlowEngine(store,
		WithClock(clock),
		WithWorktreesRoot(filepath.Join(base, "worktrees")),
		WithBackend(backend),
		WithEventBus(bus),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. Valid origin_session_id persists milestone flow_progress events (created, completed, failed, cancelled)
	// with seq > 0 while intermediate node/running updates remain ephemeral (Seq == 0).
	originSID := "sess-origin-milestone"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                originSID,
		Title:             "Origin Milestone Session",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      base,
		RoleID:            "implementer",
		EngineID:          "eng-a",
		ModelID:           "model-a",
		BehaviorProfileID: "default-prof",
		AttentionState:    "idle",
		UpdatedAt:         clock.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession origin: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET turn_count = 3 WHERE id = ?;`, originSID); err != nil {
		t.Fatalf("set turn_count: %v", err)
	}

	sub := bus.Subscribe(128)
	defer sub.Close()
	drainBus := func() []notify.Event {
		var evs []notify.Event
		for {
			select {
			case ev := <-sub.C():
				evs = append(evs, ev)
			default:
				return evs
			}
		}
	}

	// 1a. Completed run.
	runOK, err := eng.CreateRun(ctx, RunSpec{
		ID:              "run-mile-ok",
		OriginSessionID: strPtrFlow(originSID),
		Title:           "Milestone OK",
		Nodes: []NodeSpec{
			{ID: "n-ok", Kind: NodeKindExec, RepoPath: base, Title: "echo ok", PromptSpec: "echo ok"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun ok: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, runOK.ID); err != nil {
		t.Fatalf("ExecuteRun ok: %v", err)
	}
	busOK := drainBus()

	// Check DB persisted events for run-mile-ok: strictly created + completed (2 rows, seq > 0, turn_seq == 3, payload == runID).
	type dbFlowEv struct {
		seq     int64
		turnSeq int
		layer   int
		summary string
		payload string
	}
	queryFlowEvents := func(sid, runID string) []dbFlowEv {
		t.Helper()
		rows, qerr := store.Reader().QueryContext(ctx,
			`SELECT seq, turn_seq, layer, summary_text, COALESCE(payload_json, '') FROM events WHERE session_id = ? AND kind = 'flow_progress' AND payload_json = ? ORDER BY seq ASC;`,
			sid, runID,
		)
		if qerr != nil {
			t.Fatalf("query flow_progress events: %v", qerr)
		}
		var out []dbFlowEv
		for rows.Next() {
			var ev dbFlowEv
			if serr := rows.Scan(&ev.seq, &ev.turnSeq, &ev.layer, &ev.summary, &ev.payload); serr != nil {
				cerr := rows.Close()
				t.Fatalf("scan flow_progress: %v (close: %v)", serr, cerr)
			}
			out = append(out, ev)
		}
		if rerr := rows.Err(); rerr != nil {
			cerr := rows.Close()
			t.Fatalf("rows.Err: %v (close: %v)", rerr, cerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("rows.Close: %v", cerr)
		}
		return out
	}

	persistedOK := queryFlowEvents(originSID, runOK.ID)
	if len(persistedOK) != 2 {
		t.Fatalf("persisted flow_progress for run-mile-ok = %+v, want 2 (created, completed)", persistedOK)
	}
	if persistedOK[0].seq <= 0 || persistedOK[0].turnSeq != 3 || persistedOK[0].layer != 1 || !strings.Contains(persistedOK[0].summary, "created") {
		t.Fatalf("unexpected created milestone row: %+v", persistedOK[0])
	}
	if persistedOK[1].seq <= persistedOK[0].seq || persistedOK[1].turnSeq != 3 || !strings.Contains(persistedOK[1].summary, "completed") {
		t.Fatalf("unexpected completed milestone row: %+v", persistedOK[1])
	}
	// Verify intermediate flow_progress on bus had Seq == 0 while milestones had Seq > 0.
	ephemeralCount := 0
	persistedBusCount := 0
	for _, ev := range busOK {
		if ev.Kind == "flow_progress" && ev.Payload == runOK.ID {
			if ev.Seq == 0 {
				ephemeralCount++
			} else {
				persistedBusCount++
			}
		}
	}
	if persistedBusCount != 2 || ephemeralCount < 2 {
		t.Fatalf("bus flow_progress counts for run-mile-ok: persisted=%d ephemeral=%d, want persisted=2 ephemeral>=2", persistedBusCount, ephemeralCount)
	}

	// 1b. Failed run persists created + failed milestones.
	runFail, err := eng.CreateRun(ctx, RunSpec{
		ID:              "run-mile-fail",
		OriginSessionID: strPtrFlow(originSID),
		Title:           "Milestone Fail",
		Nodes: []NodeSpec{
			{ID: "n-fail", Kind: NodeKindExec, RepoPath: base, Title: "fail cmd", PromptSpec: "exit 1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun fail: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, runFail.ID); err == nil {
		t.Fatal("expected ExecuteRun fail to return error")
	}
	drainBus()
	persistedFail := queryFlowEvents(originSID, runFail.ID)
	if len(persistedFail) != 2 || !strings.Contains(persistedFail[0].summary, "created") || !strings.Contains(persistedFail[1].summary, "failed") {
		t.Fatalf("persisted flow_progress for run-mile-fail = %+v, want [created, failed]", persistedFail)
	}

	// 1c. Cancelled queued run persists created + cancelled milestones.
	runCancel, err := eng.CreateRun(ctx, RunSpec{
		ID:              "run-mile-cancel",
		OriginSessionID: strPtrFlow(originSID),
		Title:           "Milestone Cancel",
		Nodes: []NodeSpec{
			{ID: "n-cancel", Kind: NodeKindExec, RepoPath: base, Title: "queued cmd", PromptSpec: "echo queued"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun cancel: %v", err)
	}
	if err := eng.CancelRun(ctx, runCancel.ID); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	drainBus()
	persistedCancel := queryFlowEvents(originSID, runCancel.ID)
	if len(persistedCancel) != 2 || !strings.Contains(persistedCancel[0].summary, "created") || !strings.Contains(persistedCancel[1].summary, "cancelled") {
		t.Fatalf("persisted flow_progress for run-mile-cancel = %+v, want [created, cancelled]", persistedCancel)
	}

	// 2. Detached/CLI flow (nil OriginSessionID) and deleted-session flow fall back cleanly to ephemeral
	// with ZERO foreign-key errors and ZERO inserted event rows.
	runDetached, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-mile-detached",
		Title: "Detached CLI Flow",
		Nodes: []NodeSpec{
			{ID: "n-det", Kind: NodeKindExec, RepoPath: base, Title: "detached true", PromptSpec: "echo detached"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun detached: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, runDetached.ID); err != nil {
		t.Fatalf("ExecuteRun detached: %v", err)
	}
	busDet := drainBus()
	detEphemeral := 0
	for _, ev := range busDet {
		if ev.Kind == "flow_progress" && ev.Payload == runDetached.ID {
			if ev.Seq != 0 {
				t.Fatalf("detached flow_progress should be ephemeral (Seq=0), got %+v", ev)
			}
			detEphemeral++
		}
	}
	if detEphemeral < 2 {
		t.Fatalf("expected >=2 ephemeral flow_progress events for detached flow, got %d", detEphemeral)
	}
	var detDBCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE kind = 'flow_progress' AND payload_json = ?;`, runDetached.ID,
	).Scan(&detDBCount); err != nil {
		t.Fatalf("count detached db events: %v", err)
	}
	if detDBCount != 0 {
		t.Fatalf("detached flow persisted %d rows into events, want 0", detDBCount)
	}

	// Session deleted after CreateRun (before ExecuteRun finishes) also falls back safely without FK violation.
	ghostSID := "sess-deleted-mid-flow"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                ghostSID,
		Title:             "Ephemeral Origin",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      base,
		RoleID:            "implementer",
		EngineID:          "eng-a",
		ModelID:           "model-a",
		BehaviorProfileID: "default-prof",
		AttentionState:    "idle",
		UpdatedAt:         clock.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession ghost: %v", err)
	}
	runGhost, err := eng.CreateRun(ctx, RunSpec{
		ID:              "run-mile-ghost",
		OriginSessionID: strPtrFlow(ghostSID),
		Title:           "Ghost Origin Flow",
		Nodes: []NodeSpec{
			{ID: "n-ghost", Kind: NodeKindExec, RepoPath: base, Title: "ghost true", PromptSpec: "echo ghost"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun ghost: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM sessions WHERE id = ?;`, ghostSID); err != nil {
		t.Fatalf("delete ghost session: %v", err)
	}
	drainBus()
	if _, err := eng.ExecuteRun(ctx, runGhost.ID); err != nil {
		t.Fatalf("ExecuteRun ghost: %v", err)
	}
	var ghostDBCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ?;`, ghostSID,
	).Scan(&ghostDBCount); err != nil {
		t.Fatalf("count ghost db events: %v", err)
	}
	if ghostDBCount != 0 {
		t.Fatalf("ghost origin flow persisted %d rows, want 0", ghostDBCount)
	}
}

func strPtrFlow(s string) *string { return &s }

type stubSelector struct {
	mu       sync.Mutex
	calls    int
	requests []gate.SelectionRequest
	fn       func(ctx context.Context, req gate.SelectionRequest) (gate.SelectionResult, error)
}

func (s *stubSelector) Select(ctx context.Context, req gate.SelectionRequest) (gate.SelectionResult, error) {
	s.mu.Lock()
	s.calls++
	copied := req
	copied.Candidates = slices.Clone(req.Candidates)
	s.requests = append(s.requests, copied)
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return gate.SelectionResult{}, errors.New("unexpected stubSelector.Select call")
}

func (s *stubSelector) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func readSelectionResultDB(t *testing.T, store *db.Store, runID, nodeID string) gate.SelectionResult {
	t.Helper()
	var raw sql.NullString
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT review_verdict_json FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
	).Scan(&raw); err != nil {
		t.Fatalf("query review_verdict_json for %s/%s: %v", runID, nodeID, err)
	}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		t.Fatalf("node %s/%s has empty review_verdict_json", runID, nodeID)
	}
	var got gate.SelectionResult
	if err := json.Unmarshal([]byte(raw.String), &got); err != nil {
		t.Fatalf("unmarshal review_verdict_json for %s/%s: %v (raw=%q)", runID, nodeID, err, raw.String)
	}
	return got
}

func assertRunStatusDB(t *testing.T, store *db.Store, runID, want string) {
	t.Helper()
	var got string
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT status FROM flow_runs WHERE id = ?;`, runID,
	).Scan(&got); err != nil {
		t.Fatalf("query flow_runs.status for %s: %v", runID, err)
	}
	if got != want {
		t.Fatalf("flow_runs %s status = %q, want %q", runID, got, want)
	}
}

func TestFlowSelectNodeJoinPropagationAndAllFourBranches(t *testing.T) {
	ctx := context.Background()

	newSelectHarness := func(
		t *testing.T,
		agentFn func(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error),
		sel gate.Selector,
		quotaFn func(ctx context.Context) (float64, error),
	) (string, string, *db.Store, *recordingSink, *FlowEngine) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, sink := setupFlowEnv(t, clock)
		repoDir := filepath.Join(base, "repo")
		initTestRepo(t, repoDir)
		seedProjectAndSession(t, store, "proj-sel", "sess-sel-origin", repoDir, clock.Now().Unix())
		wtRoot := filepath.Join(base, "worktrees")

		local := gate.NewLocalExecutor(config.ExecutionConfig{
			LightConcurrency:  4,
			HeavyConcurrency:  1,
			QueueWaitTimeoutS: 30,
			SyncExecTimeoutS:  30,
			ActivityTimeoutS:  30,
		}, gate.WithLocalClock(clock))
		t.Cleanup(func() {
			if serr := local.Shutdown(context.Background()); serr != nil {
				t.Errorf("local.Shutdown: %v", serr)
			}
		})
		router := &gate.ExecutionRouter{Local: local}

		runner := &barrierAgentRunner{fn: agentFn}
		opts := []EngineOption{
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithBackend(router),
			WithAgentRunner(runner),
			WithEventBus(bus),
			WithOutbox(ob),
			WithSelector(sel),
		}
		if quotaFn != nil {
			opts = append(opts, WithQuotaRemainingFunc(quotaFn))
		}
		eng, err := NewFlowEngine(store, opts...)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		return base, repoDir, store, sink, eng
	}

	t.Run("a_zero_passing_probes", func(t *testing.T) {
		sel := &stubSelector{}
		base, repoDir, store, _, eng := newSelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "probe failed: " + req.NodeID},
					fmt.Errorf("probe failed: %s", req.NodeID)
			},
			sel,
			func(context.Context) (float64, error) { return 0.90, nil },
		)

		downstreamMarker := filepath.Join(base, "exec0.ran")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-sel-0",
			Title: "0 passing probes",
			Nodes: []NodeSpec{
				{ID: "p0-a", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe A"},
				{ID: "p0-b", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe B"},
				{ID: "sel0", Kind: NodeKindSelect, ProjectID: "proj-sel", RepoPath: repoDir, Title: "select", DependsOn: []string{"p0-a", "p0-b"}},
				{ID: "exec0", Kind: NodeKindExec, ProjectID: "proj-sel", RepoPath: repoDir, Title: "verify", PromptSpec: "touch " + downstreamMarker, DependsOn: []string{"sel0"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-sel-0: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-sel-0")
		if !errors.Is(err, ErrNoPassingCandidates) {
			t.Fatalf("ExecuteRun err = %v, want ErrNoPassingCandidates", err)
		}
		if rv.Status != "failed" {
			t.Fatalf("rv.Status = %q, want failed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-sel-0", "failed")
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		assertNodeStatus(t, rv, "p0-a", "failed")
		assertNodeStatus(t, rv, "p0-b", "failed")
		assertNodeResolutionDB(t, store, "p0-a", ResolutionUnresolved)
		assertNodeResolutionDB(t, store, "p0-b", ResolutionUnresolved)
		selNode := assertNodeStatus(t, rv, "sel0", "failed")
		if !strings.Contains(selNode.ErrorSummary, ErrNoPassingCandidates.Error()) {
			t.Fatalf("sel0 ErrorSummary = %q, want substring %q", selNode.ErrorSummary, ErrNoPassingCandidates.Error())
		}
		assertNodeStatus(t, rv, "exec0", "queued")
		if _, serr := os.Stat(downstreamMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected downstream exec0 not to run, stat err = %v", serr)
		}
	})

	t.Run("b_one_passing_one_failing_probe_zero_token", func(t *testing.T) {
		sel := &stubSelector{}
		base, repoDir, store, sink, eng := newSelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "p1-a" {
					return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "probe A failed"},
						errors.New("probe A failed")
				}
				if err := os.WriteFile(filepath.Join(req.WorktreePath, "winner_b.txt"), []byte("from-p1-b\n"), 0o600); err != nil {
					return AgentNodeResult{}, err
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "probe B passed"}, nil
			},
			sel,
			func(context.Context) (float64, error) { return 0.10, nil },
		)

		execWTFile := filepath.Join(base, "exec1_wt.txt")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-sel-1",
			Title: "1 passing + 1 failing probe",
			Nodes: []NodeSpec{
				{ID: "p1-a", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe A"},
				{ID: "p1-b", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe B"},
				{ID: "sel1", Kind: NodeKindSelect, ProjectID: "proj-sel", RepoPath: repoDir, Title: "select", DependsOn: []string{"p1-a", "p1-b"}},
				{
					ID:         "exec1",
					Kind:       NodeKindExec,
					ProjectID:  "proj-sel",
					RepoPath:   repoDir,
					Title:      "verify winner",
					PromptSpec: "test -f winner_b.txt && pwd > " + execWTFile,
					DependsOn:  []string{"sel1"},
				},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-sel-1: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-sel-1")
		if err != nil {
			t.Fatalf("ExecuteRun run-sel-1: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-sel-1", "completed")
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		failedProbe := assertNodeStatus(t, rv, "p1-a", "failed")
		if failedProbe.ResolutionState != ResolutionSuperseded {
			t.Fatalf("p1-a ResolutionState = %q, want %q", failedProbe.ResolutionState, ResolutionSuperseded)
		}
		assertNodeResolutionDB(t, store, "p1-a", ResolutionSuperseded)
		assertOutboxResolved(t, store, "flow_node:p1-a", true)
		if got := sink.count("flow_node:p1-a"); got != 1 {
			t.Fatalf("sink.count(flow_node:p1-a) = %d, want 1", got)
		}
		winProbe := assertNodeStatus(t, rv, "p1-b", "done")
		if winProbe.WorktreePath == "" || winProbe.WorktreePath == repoDir {
			t.Fatalf("p1-b WorktreePath = %q, want isolated worktree", winProbe.WorktreePath)
		}
		selNode := assertNodeStatus(t, rv, "sel1", "done")
		if selNode.WorktreePath != winProbe.WorktreePath {
			t.Fatalf("sel1 WorktreePath = %q, want %q", selNode.WorktreePath, winProbe.WorktreePath)
		}
		selRes := readSelectionResultDB(t, store, "run-sel-1", "sel1")
		if !selRes.ZeroToken || selRes.ChosenID != "p1-b" || selRes.ChosenLabel != "A" || selRes.LabelMap["A"] != "p1-b" {
			t.Fatalf("unexpected 0-token SelectionResult: %+v", selRes)
		}
		assertNodeStatus(t, rv, "exec1", "done")
		wtBytes, rerr := os.ReadFile(execWTFile)
		if rerr != nil {
			t.Fatalf("read exec1_wt.txt: %v", rerr)
		}
		if gotWT := strings.TrimSpace(string(wtBytes)); gotWT != winProbe.WorktreePath {
			t.Fatalf("downstream exec1 worktree = %q, want winning worktree %q", gotWT, winProbe.WorktreePath)
		}
	})

	t.Run("b2_one_passing_one_infra_error_probe_superseded", func(t *testing.T) {
		sel := &stubSelector{}
		_, repoDir, store, sink, eng := newSelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Summary: "probe B passed"}, nil
			},
			sel,
			func(context.Context) (float64, error) { return 0.90, nil },
		)

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-sel-1-infra",
			Title: "1 passing + 1 infra_error probe",
			Nodes: []NodeSpec{
				{ID: "p1i-a", Kind: NodeKindExec, ProjectID: "proj-sel", RepoPath: repoDir, Backend: "offload", Title: "infra probe", PromptSpec: "echo offload"},
				{ID: "p1i-b", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "passing probe"},
				{ID: "sel1i", Kind: NodeKindSelect, ProjectID: "proj-sel", RepoPath: repoDir, Title: "select", DependsOn: []string{"p1i-a", "p1i-b"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-sel-1-infra: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-sel-1-infra")
		if err != nil {
			t.Fatalf("ExecuteRun run-sel-1-infra: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-sel-1-infra", "completed")
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		infraNode := assertNodeStatus(t, rv, "p1i-a", "infra_error")
		if infraNode.ResolutionState != ResolutionSuperseded {
			t.Fatalf("p1i-a ResolutionState = %q, want %q", infraNode.ResolutionState, ResolutionSuperseded)
		}
		assertNodeResolutionDB(t, store, "p1i-a", ResolutionSuperseded)
		assertOutboxResolved(t, store, "flow_node:p1i-a", true)
		if got := sink.count("flow_node:p1i-a"); got != 1 {
			t.Fatalf("sink.count(flow_node:p1i-a) = %d, want 1", got)
		}
		assertNodeStatus(t, rv, "p1i-b", "done")
		assertNodeStatus(t, rv, "sel1i", "done")
		selRes := readSelectionResultDB(t, store, "run-sel-1-infra", "sel1i")
		if !selRes.ZeroToken || selRes.ChosenID != "p1i-b" {
			t.Fatalf("unexpected 0-token SelectionResult for infra_error branch: %+v", selRes)
		}
	})

	t.Run("c_two_passing_probes_quota_below_threshold", func(t *testing.T) {
		sel := &stubSelector{}
		var quotaCalls atomic.Int32
		base, repoDir, store, _, eng := newSelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok " + req.NodeID}, nil
			},
			sel,
			func(context.Context) (float64, error) {
				quotaCalls.Add(1)
				return 0.25, nil
			},
		)

		downstreamMarker := filepath.Join(base, "exec2.ran")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-sel-2-low-quota",
			Title: "2 passing probes low quota",
			Nodes: []NodeSpec{
				{ID: "p2-a", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe A"},
				{ID: "p2-b", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe B"},
				{ID: "sel2", Kind: NodeKindSelect, ProjectID: "proj-sel", RepoPath: repoDir, Title: "select", DependsOn: []string{"p2-a", "p2-b"}},
				{ID: "exec2", Kind: NodeKindExec, ProjectID: "proj-sel", RepoPath: repoDir, Title: "verify", PromptSpec: "touch " + downstreamMarker, DependsOn: []string{"sel2"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-sel-2-low-quota: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-sel-2-low-quota")
		if !errors.Is(err, ErrSelectQuotaBelowThreshold) {
			t.Fatalf("ExecuteRun err = %v, want ErrSelectQuotaBelowThreshold", err)
		}
		if rv.Status != "failed" {
			t.Fatalf("rv.Status = %q, want failed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-sel-2-low-quota", "failed")
		if got := quotaCalls.Load(); got != 1 {
			t.Fatalf("quotaCalls = %d, want 1", got)
		}
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		assertNodeStatus(t, rv, "p2-a", "done")
		assertNodeStatus(t, rv, "p2-b", "done")
		selNode := assertNodeStatus(t, rv, "sel2", "failed")
		if !strings.Contains(selNode.ErrorSummary, ErrSelectQuotaBelowThreshold.Error()) {
			t.Fatalf("sel2 ErrorSummary = %q, want substring %q", selNode.ErrorSummary, ErrSelectQuotaBelowThreshold.Error())
		}
		assertNodeStatus(t, rv, "exec2", "queued")
		if _, serr := os.Stat(downstreamMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected downstream exec2 not to run, stat err = %v", serr)
		}
	})

	t.Run("d_two_passing_probes_quota_above_threshold_selector_wins", func(t *testing.T) {
		wantSelRes := gate.SelectionResult{
			ChosenID:    "p3-b",
			ChosenLabel: "B",
			LabelMap:    map[string]string{"A": "p3-a", "B": "p3-b"},
			Why:         "candidate B passes cleanly with minimal diff",
			ZeroToken:   false,
		}
		sel := &stubSelector{
			fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
				return wantSelRes, nil
			},
		}
		var quotaCalls atomic.Int32
		base, repoDir, store, _, eng := newSelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				marker := "cand_a.txt"
				if req.NodeID == "p3-b" {
					marker = "cand_b.txt"
				}
				if err := os.WriteFile(filepath.Join(req.WorktreePath, marker), []byte(req.NodeID+"\n"), 0o600); err != nil {
					return AgentNodeResult{}, err
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "passed " + req.NodeID}, nil
			},
			sel,
			func(context.Context) (float64, error) {
				quotaCalls.Add(1)
				return 0.80, nil
			},
		)

		execWTFile := filepath.Join(base, "exec3_wt.txt")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-sel-3-ok",
			Title: "2 passing probes quota 0.80",
			Nodes: []NodeSpec{
				{ID: "p3-a", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe A", PromptSpec: "attempt A"},
				{ID: "p3-b", Kind: NodeKindAgent, ProjectID: "proj-sel", RepoPath: repoDir, Title: "probe B", PromptSpec: "attempt B"},
				{ID: "sel3", Kind: NodeKindSelect, ProjectID: "proj-sel", RepoPath: repoDir, Title: "select", PromptSpec: "choose best probe", DependsOn: []string{"p3-a", "p3-b"}},
				{
					ID:         "exec3",
					Kind:       NodeKindExec,
					ProjectID:  "proj-sel",
					RepoPath:   repoDir,
					Title:      "verify winner",
					PromptSpec: "test -f cand_b.txt && test ! -f cand_a.txt && pwd > " + execWTFile,
					DependsOn:  []string{"sel3"},
				},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-sel-3-ok: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-sel-3-ok")
		if err != nil {
			t.Fatalf("ExecuteRun run-sel-3-ok: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-sel-3-ok", "completed")
		if got := quotaCalls.Load(); got != 1 {
			t.Fatalf("quotaCalls = %d, want 1", got)
		}
		if got := sel.callCount(); got != 1 {
			t.Fatalf("selectorCalls = %d, want 1", got)
		}
		sel.mu.Lock()
		req := sel.requests[0]
		sel.mu.Unlock()
		if req.Prompt != "choose best probe" {
			t.Fatalf("selector req.Prompt = %q, want %q", req.Prompt, "choose best probe")
		}
		gotCandIDs := make([]string, 0, len(req.Candidates))
		for _, c := range req.Candidates {
			gotCandIDs = append(gotCandIDs, c.ID)
		}
		slices.Sort(gotCandIDs)
		if !slices.Equal(gotCandIDs, []string{"p3-a", "p3-b"}) {
			t.Fatalf("selector candidate IDs = %v, want [p3-a p3-b]", gotCandIDs)
		}

		probeA := assertNodeStatus(t, rv, "p3-a", "done")
		probeB := assertNodeStatus(t, rv, "p3-b", "done")
		if probeA.WorktreePath == "" || probeB.WorktreePath == "" || probeA.WorktreePath == probeB.WorktreePath {
			t.Fatalf("expected distinct non-empty probe worktrees, got A=%q B=%q", probeA.WorktreePath, probeB.WorktreePath)
		}
		selNode := assertNodeStatus(t, rv, "sel3", "done")
		if selNode.WorktreePath != probeB.WorktreePath {
			t.Fatalf("sel3 WorktreePath = %q, want winning worktree %q", selNode.WorktreePath, probeB.WorktreePath)
		}
		gotSelRes := readSelectionResultDB(t, store, "run-sel-3-ok", "sel3")
		if gotSelRes.ChosenID != wantSelRes.ChosenID ||
			gotSelRes.ChosenLabel != wantSelRes.ChosenLabel ||
			gotSelRes.Why != wantSelRes.Why ||
			gotSelRes.ZeroToken != wantSelRes.ZeroToken ||
			gotSelRes.LabelMap["A"] != "p3-a" ||
			gotSelRes.LabelMap["B"] != "p3-b" {
			t.Fatalf("stored SelectionResult = %+v, want %+v", gotSelRes, wantSelRes)
		}
		assertNodeStatus(t, rv, "exec3", "done")
		wtBytes, rerr := os.ReadFile(execWTFile)
		if rerr != nil {
			t.Fatalf("read exec3_wt.txt: %v", rerr)
		}
		if gotWT := strings.TrimSpace(string(wtBytes)); gotWT != probeB.WorktreePath {
			t.Fatalf("downstream exec3 worktree = %q, want winning worktree %q", gotWT, probeB.WorktreePath)
		}
	})
}

func TestFlowSelectMultiHopWorktreeDiffAndPartialFailure(t *testing.T) {
	ctx := context.Background()

	newMultiHopHarness := func(
		t *testing.T,
		agentFn func(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error),
		sel gate.Selector,
		quotaFn func(ctx context.Context) (float64, error),
	) (string, string, *db.Store, *recordingSink, *FlowEngine) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, sink := setupFlowEnv(t, clock)
		repoDir := filepath.Join(base, "repo")
		initTestRepo(t, repoDir)
		// Add a second commit so HEAD~1..HEAD exists and differs from uncommitted worktree edits.
		if err := os.WriteFile(filepath.Join(repoDir, "base_commit_sentinel.txt"), []byte("base-commit-2\n"), 0o644); err != nil {
			t.Fatalf("write base_commit_sentinel.txt: %v", err)
		}
		runTestGit(t, repoDir, "add", "base_commit_sentinel.txt")
		runTestGit(t, repoDir, "commit", "-m", "second base commit")

		seedProjectAndSession(t, store, "proj-mh", "sess-mh-origin", repoDir, clock.Now().Unix())
		wtRoot := filepath.Join(base, "worktrees")

		local := gate.NewLocalExecutor(config.ExecutionConfig{
			LightConcurrency:  4,
			HeavyConcurrency:  1,
			QueueWaitTimeoutS: 30,
			SyncExecTimeoutS:  30,
			ActivityTimeoutS:  30,
		}, gate.WithLocalClock(clock))
		t.Cleanup(func() {
			if serr := local.Shutdown(context.Background()); serr != nil {
				t.Errorf("local.Shutdown: %v", serr)
			}
		})
		router := &gate.ExecutionRouter{Local: local}

		runner := &barrierAgentRunner{fn: agentFn}
		opts := []EngineOption{
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithBackend(router),
			WithAgentRunner(runner),
			WithEventBus(bus),
			WithOutbox(ob),
			WithSelector(sel),
		}
		if quotaFn != nil {
			opts = append(opts, WithQuotaRemainingFunc(quotaFn))
		}
		eng, err := NewFlowEngine(store, opts...)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		return base, repoDir, store, sink, eng
	}

	t.Run("two_stage_uncommitted_diff_and_winner_worktree", func(t *testing.T) {
		sel := &stubSelector{
			fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
				return gate.SelectionResult{
					ChosenID:    "gateB",
					ChosenLabel: "B",
					LabelMap:    map[string]string{"A": "gateA", "B": "gateB"},
					Why:         "candidate B uncommitted edits are cleaner",
					ZeroToken:   false,
				}, nil
			},
		}
		base, repoDir, store, _, eng := newMultiHopHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				switch req.NodeID {
				case "candA":
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "README.md"), []byte("hello\nvariant-a\n"), 0o644); err != nil {
						return AgentNodeResult{}, err
					}
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "alpha_uncommitted.txt"), []byte("alpha\n"), 0o600); err != nil {
						return AgentNodeResult{}, err
					}
				case "candB":
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "README.md"), []byte("hello\nvariant-b\n"), 0o644); err != nil {
						return AgentNodeResult{}, err
					}
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "beta_uncommitted.txt"), []byte("beta\n"), 0o600); err != nil {
						return AgentNodeResult{}, err
					}
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "done " + req.NodeID}, nil
			},
			sel,
			func(context.Context) (float64, error) { return 0.85, nil },
		)

		shipWTFile := filepath.Join(base, "ship_wt.txt")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-mh-2stage",
			Title: "canonical 2-stage select",
			Nodes: []NodeSpec{
				{ID: "candA", Kind: NodeKindAgent, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Candidate A impl", PromptSpec: "implement variant A"},
				{ID: "candB", Kind: NodeKindAgent, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Candidate B impl", PromptSpec: "implement variant B"},
				{ID: "gateA", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Gate A", PromptSpec: "test -f alpha_uncommitted.txt && grep -q variant-a README.md", DependsOn: []string{"candA"}},
				{ID: "gateB", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Gate B", PromptSpec: "test -f beta_uncommitted.txt && grep -q variant-b README.md", DependsOn: []string{"candB"}},
				{ID: "pick", Kind: NodeKindSelect, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Pick winner", PromptSpec: "pick best verified candidate", DependsOn: []string{"gateA", "gateB"}},
				{ID: "ship", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Ship winner", PromptSpec: "test -f beta_uncommitted.txt && test ! -f alpha_uncommitted.txt && pwd > " + shipWTFile, DependsOn: []string{"pick"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-mh-2stage: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-mh-2stage")
		if err != nil {
			t.Fatalf("ExecuteRun run-mh-2stage: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-mh-2stage", "completed")
		if got := sel.callCount(); got != 1 {
			t.Fatalf("selectorCalls = %d, want 1", got)
		}

		sel.mu.Lock()
		req := sel.requests[0]
		sel.mu.Unlock()
		candByID := make(map[string]gate.SelectionCandidate, len(req.Candidates))
		for _, c := range req.Candidates {
			candByID[c.ID] = c
		}
		if len(candByID) != 2 {
			t.Fatalf("selector candidates count = %d, want 2: %+v", len(candByID), req.Candidates)
		}
		diffA := candByID["gateA"].DiffSummary
		diffB := candByID["gateB"].DiffSummary
		if diffA == "" || diffB == "" || diffA == diffB {
			t.Fatalf("expected distinct non-empty DiffSummary, got A=%q B=%q", diffA, diffB)
		}
		if !strings.Contains(diffA, "README.md") || !strings.Contains(diffA, "alpha_uncommitted.txt") ||
			strings.Contains(diffA, "base_commit_sentinel.txt") || strings.Contains(diffA, "beta_uncommitted.txt") {
			t.Fatalf("gateA DiffSummary did not match candA uncommitted edits: %q", diffA)
		}
		if !strings.Contains(diffB, "README.md") || !strings.Contains(diffB, "beta_uncommitted.txt") ||
			strings.Contains(diffB, "base_commit_sentinel.txt") || strings.Contains(diffB, "alpha_uncommitted.txt") {
			t.Fatalf("gateB DiffSummary did not match candB uncommitted edits: %q", diffB)
		}
		if !strings.Contains(candByID["gateA"].ArtifactExcerpt, "Candidate A impl") ||
			!strings.Contains(candByID["gateA"].ArtifactExcerpt, "implement variant A") ||
			!strings.Contains(candByID["gateA"].ArtifactExcerpt, "ace/flow-run-mh-2stage-candA") {
			t.Fatalf("gateA ArtifactExcerpt missing upstream agent context/branch: %q", candByID["gateA"].ArtifactExcerpt)
		}
		if !strings.Contains(candByID["gateB"].ArtifactExcerpt, "Candidate B impl") ||
			!strings.Contains(candByID["gateB"].ArtifactExcerpt, "implement variant B") ||
			!strings.Contains(candByID["gateB"].ArtifactExcerpt, "ace/flow-run-mh-2stage-candB") {
			t.Fatalf("gateB ArtifactExcerpt missing upstream agent context/branch: %q", candByID["gateB"].ArtifactExcerpt)
		}

		candA := assertNodeStatus(t, rv, "candA", "done")
		candB := assertNodeStatus(t, rv, "candB", "done")
		gateA := assertNodeStatus(t, rv, "gateA", "done")
		gateB := assertNodeStatus(t, rv, "gateB", "done")
		pick := assertNodeStatus(t, rv, "pick", "done")
		shipNode := assertNodeStatus(t, rv, "ship", "done")
		if candA.WorktreePath == "" || candB.WorktreePath == "" || candA.WorktreePath == candB.WorktreePath {
			t.Fatalf("expected distinct non-empty candidate worktrees, got A=%q B=%q", candA.WorktreePath, candB.WorktreePath)
		}
		if gateA.WorktreePath != candA.WorktreePath || gateB.WorktreePath != candB.WorktreePath {
			t.Fatalf("gate worktrees not persisted: gateA=%q (want %q), gateB=%q (want %q)", gateA.WorktreePath, candA.WorktreePath, gateB.WorktreePath, candB.WorktreePath)
		}
		if pick.WorktreePath != candB.WorktreePath {
			t.Fatalf("pick.WorktreePath = %q, want candB.WorktreePath %q", pick.WorktreePath, candB.WorktreePath)
		}
		if shipNode.WorktreePath != candB.WorktreePath {
			t.Fatalf("ship.WorktreePath = %q, want candB.WorktreePath %q", shipNode.WorktreePath, candB.WorktreePath)
		}
		wtBytes, rerr := os.ReadFile(shipWTFile)
		if rerr != nil {
			t.Fatalf("read ship_wt.txt: %v", rerr)
		}
		if gotWT := strings.TrimSpace(string(wtBytes)); gotWT != candB.WorktreePath {
			t.Fatalf("ship executed in %q, want candB worktree %q (not candA %q)", gotWT, candB.WorktreePath, candA.WorktreePath)
		}

		// Clean committed worktree falls back to HEAD~1..HEAD.
		runTestGit(t, candB.WorktreePath, "add", "README.md", "beta_uncommitted.txt")
		runTestGit(t, candB.WorktreePath, "commit", "-m", "commit beta")
		cleanDiff := captureCandidateDiffSummary(ctx, candB.WorktreePath)
		if !strings.Contains(cleanDiff, "beta_uncommitted.txt") || !strings.Contains(cleanDiff, "README.md") {
			t.Fatalf("clean committed worktree fallback diff = %q, want committed beta_uncommitted.txt and README.md", cleanDiff)
		}

		// Verify resolveBranchWorktree falls back via BFS to owning agent worktree when intermediate exec has empty WorktreePath.
		nodesNoGateWT := map[string]NodeView{
			"candA": {ID: "candA", Kind: NodeKindAgent, WorktreePath: candA.WorktreePath},
			"gateA": {ID: "gateA", Kind: NodeKindExec, WorktreePath: ""},
		}
		if got := resolveBranchWorktree("gateA", nodesNoGateWT, []EdgeSpec{{From: "candA", To: "gateA"}}); got != candA.WorktreePath {
			t.Fatalf("resolveBranchWorktree BFS fallback = %q, want %q", got, candA.WorktreePath)
		}
	})

	t.Run("multi_hop_partial_failure_skips_gate_and_supersedes_branch", func(t *testing.T) {
		sel := &stubSelector{}
		base, repoDir, store, sink, eng := newMultiHopHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "candA" {
					return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "candA probe failed"},
						errors.New("candA probe failed")
				}
				if req.NodeID == "candB" {
					if err := os.WriteFile(filepath.Join(req.WorktreePath, "winner_b.txt"), []byte("from-candB\n"), 0o600); err != nil {
						return AgentNodeResult{}, err
					}
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok " + req.NodeID}, nil
			},
			sel,
			func(context.Context) (float64, error) { return 0.10, nil },
		)

		gateAMarker := filepath.Join(base, "gateA.ran")
		shipWTFile := filepath.Join(base, "ship_partial_wt.txt")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-mh-partial",
			Title: "multi-hop partial failure",
			Nodes: []NodeSpec{
				{ID: "prep", Kind: NodeKindAgent, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Shared prep"},
				{ID: "candA", Kind: NodeKindAgent, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Candidate A", DependsOn: []string{"prep"}},
				{ID: "candB", Kind: NodeKindAgent, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Candidate B", DependsOn: []string{"prep"}},
				{ID: "gateA", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Gate A", PromptSpec: "touch " + gateAMarker, DependsOn: []string{"candA"}},
				{ID: "gateB", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Gate B", PromptSpec: "test -f winner_b.txt", DependsOn: []string{"candB"}},
				{ID: "pick", Kind: NodeKindSelect, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Pick winner", DependsOn: []string{"gateA", "gateB"}},
				{ID: "ship", Kind: NodeKindExec, ProjectID: "proj-mh", RepoPath: repoDir, Title: "Ship winner", PromptSpec: "test -f winner_b.txt && pwd > " + shipWTFile, DependsOn: []string{"pick"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-mh-partial: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-mh-partial")
		if err != nil {
			t.Fatalf("ExecuteRun run-mh-partial: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-mh-partial", "completed")
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		if _, serr := os.Stat(gateAMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected gateA not to execute after candA failed, stat err = %v", serr)
		}

		prep := assertNodeStatus(t, rv, "prep", "done")
		if prep.ResolutionState != ResolutionUnresolved {
			t.Fatalf("shared ancestor prep ResolutionState = %q, want %q (must not be superseded)", prep.ResolutionState, ResolutionUnresolved)
		}
		candA := assertNodeStatus(t, rv, "candA", "failed")
		if candA.ResolutionState != ResolutionSuperseded {
			t.Fatalf("candA ResolutionState = %q, want %q", candA.ResolutionState, ResolutionSuperseded)
		}
		assertNodeResolutionDB(t, store, "candA", ResolutionSuperseded)
		assertOutboxResolved(t, store, "flow_node:candA", true)
		if got := sink.count("flow_node:candA"); got != 1 {
			t.Fatalf("sink.count(flow_node:candA) = %d, want 1", got)
		}

		gateA := assertNodeStatus(t, rv, "gateA", "skipped")
		if gateA.ErrorSummary != autoCascadeSkipSummary {
			t.Fatalf("gateA.ErrorSummary = %q, want %q", gateA.ErrorSummary, autoCascadeSkipSummary)
		}
		if gateA.ResolutionState != ResolutionSuperseded {
			t.Fatalf("gateA ResolutionState = %q, want %q", gateA.ResolutionState, ResolutionSuperseded)
		}
		assertNodeResolutionDB(t, store, "gateA", ResolutionSuperseded)

		candB := assertNodeStatus(t, rv, "candB", "done")
		gateB := assertNodeStatus(t, rv, "gateB", "done")
		if gateB.WorktreePath != candB.WorktreePath {
			t.Fatalf("gateB.WorktreePath = %q, want %q", gateB.WorktreePath, candB.WorktreePath)
		}
		pick := assertNodeStatus(t, rv, "pick", "done")
		if pick.WorktreePath != candB.WorktreePath {
			t.Fatalf("pick.WorktreePath = %q, want %q", pick.WorktreePath, candB.WorktreePath)
		}
		selRes := readSelectionResultDB(t, store, "run-mh-partial", "pick")
		if !selRes.ZeroToken || selRes.ChosenID != "gateB" {
			t.Fatalf("unexpected 0-token SelectionResult: %+v", selRes)
		}
		shipNode := assertNodeStatus(t, rv, "ship", "done")
		if shipNode.WorktreePath != candB.WorktreePath {
			t.Fatalf("ship.WorktreePath = %q, want %q", shipNode.WorktreePath, candB.WorktreePath)
		}
		wtBytes, rerr := os.ReadFile(shipWTFile)
		if rerr != nil {
			t.Fatalf("read ship_partial_wt.txt: %v", rerr)
		}
		if gotWT := strings.TrimSpace(string(wtBytes)); gotWT != candB.WorktreePath {
			t.Fatalf("ship executed in %q, want candB worktree %q", gotWT, candB.WorktreePath)
		}
	})
}

type nonSteerableBlockingDriver struct {
	mu            sync.Mutex
	lastUsed      time.Time
	promptStarted chan struct{}
	releasePrompt chan struct{}
	steerCalls    atomic.Int32
}

func (d *nonSteerableBlockingDriver) PID() int { return 0 }
func (d *nonSteerableBlockingDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *nonSteerableBlockingDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = time.Now()
	d.mu.Unlock()
}
func (d *nonSteerableBlockingDriver) NewSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return "prov-" + p.SessionID, nil
}
func (d *nonSteerableBlockingDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *nonSteerableBlockingDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *nonSteerableBlockingDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	close(d.promptStarted)
	select {
	case <-d.releasePrompt:
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "stub-complete"}, nil
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
}
func (d *nonSteerableBlockingDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	d.steerCalls.Add(1)
	return false, nil
}
func (d *nonSteerableBlockingDriver) CancelSession(string) error { return nil }
func (d *nonSteerableBlockingDriver) Close()                     {}

func TestACPAgentNodeRunnerSteerRejectsNonSteerableWithoutPromptQueue(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	base, store, _, _, _ := setupFlowEnv(t, clock)
	fakeACPBin := buildFakeACP(t, base)
	ctx := context.Background()

	var (
		drvMu   sync.Mutex
		nextDrv *nonSteerableBlockingDriver
	)
	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithClock(clock),
		acp.WithManagerLimits(2, 0, 0, 0, 0),
		acp.WithDriverFactory("non_steerable_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			drvMu.Lock()
			d := nextDrv
			drvMu.Unlock()
			if d == nil {
				return nil, errors.New("unexpected non_steerable_stub factory call")
			}
			return d, nil
		}),
	)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	t.Run("unregistered_and_idle_sessions", func(t *testing.T) {
		runner := &ACPAgentNodeRunner{Manager: mgr}

		if _, err := runner.SteerAgentNode(ctx, "flow:run-ns:unregistered", "ping"); !errors.Is(err, ErrNodeNotSteerable) {
			t.Fatalf("unregistered SteerAgentNode err = %v, want ErrNodeNotSteerable", err)
		}
		assertTableCount(t, store, "prompt_queue", 0)

		idleNoRow := "flow:run-ns:idle-norow"
		if err := mgr.RegisterSession(acp.SessionConfig{
			SessionID:    idleNoRow,
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBin, SupportsMidTurnSteer: true},
			ModelID:      "fake-m",
			RoleID:       config.RoleImplementer,
			WorktreePath: base,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", idleNoRow, err)
		}
		if _, err := runner.SteerAgentNode(ctx, idleNoRow, "ping"); !errors.Is(err, ErrNodeNotSteerable) {
			t.Fatalf("idle (no sessions row) SteerAgentNode err = %v, want ErrNodeNotSteerable", err)
		}
		assertTableCount(t, store, "prompt_queue", 0)

		idleWithRow := "flow:run-ns:idle-withrow"
		seedProjectAndSession(t, store, "proj-ns", idleWithRow, base, clock.Now().Unix())
		if err := mgr.RegisterSession(acp.SessionConfig{
			SessionID:    idleWithRow,
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBin, SupportsMidTurnSteer: true},
			ModelID:      "fake-m",
			RoleID:       config.RoleImplementer,
			WorktreePath: base,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", idleWithRow, err)
		}
		if _, err := runner.SteerAgentNode(ctx, idleWithRow, "ping"); !errors.Is(err, ErrNodeNotSteerable) {
			t.Fatalf("idle (with sessions row) SteerAgentNode err = %v, want ErrNodeNotSteerable", err)
		}
		assertTableCount(t, store, "prompt_queue", 0)
	})

	t.Run("active_stdio_engine_without_mid_turn_steer", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			sid     string
			seedRow bool
		}{
			{name: "without_sessions_row", sid: "flow:run-ns:stdio-norow", seedRow: false},
			{name: "with_sessions_row", sid: "flow:run-ns:stdio-withrow", seedRow: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.seedRow {
					seedProjectAndSession(t, store, "proj-ns", tc.sid, base, clock.Now().Unix())
				}
				readySteer := make(chan struct{}, 1)
				runner := &ACPAgentNodeRunner{
					Manager: mgr,
					Build: func(req AgentNodeRequest) acp.SessionConfig {
						return acp.SessionConfig{
							SessionID:      req.SessionID,
							EngineID:       "fake-nosteer",
							EngineSpec:     config.EngineSpec{Command: fakeACPBin, SupportsMidTurnSteer: false},
							ModelID:        "fake-m",
							RoleID:         config.RoleImplementer,
							WorktreePath:   base,
							RuntimeDir:     filepath.Join(base, "rt-nosteer"),
							SteerDir:       filepath.Join(base, "steer-nosteer"),
							ACECommand:     fakeACPBin,
							HookBinary:     fakeACPBin,
							HookArgsPrefix: []string{"--run-hook"},
							Callbacks: acp.WorkerCallbacks{
								OnUpdate: func(ev acp.UpdateEvent) {
									if ev.Kind == "fake_ready" && ev.Ready == "wait_steer" {
										select {
										case readySteer <- struct{}{}:
										default:
										}
									}
								},
							},
						}
					},
				}
				runCtx, runCancel := context.WithCancel(ctx)
				defer runCancel()
				doneCh := make(chan error, 1)
				go func() {
					_, rerr := runner.RunAgentNode(runCtx, AgentNodeRequest{
						SessionID: tc.sid,
						Prompt:    "[FAKE:WAIT_STEER]",
					})
					doneCh <- rerr
				}()
				<-readySteer

				if _, err := runner.SteerAgentNode(ctx, tc.sid, "cannot-steer"); !errors.Is(err, ErrNodeNotSteerable) {
					runCancel()
					rerr := <-doneCh
					t.Fatalf("SteerAgentNode(%s) err = %v, want ErrNodeNotSteerable (runErr=%v)", tc.sid, err, rerr)
				}
				assertTableCount(t, store, "prompt_queue", 0)

				runCancel()
				if rerr := <-doneCh; !errors.Is(rerr, context.Canceled) {
					t.Fatalf("RunAgentNode cancel err = %v, want context.Canceled", rerr)
				}
				assertTableCount(t, store, "prompt_queue", 0)
			})
		}
	})

	t.Run("active_custom_driver_returning_steered_false", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			sid     string
			seedRow bool
		}{
			{name: "without_sessions_row", sid: "flow:run-ns:custom-norow", seedRow: false},
			{name: "with_sessions_row", sid: "flow:run-ns:custom-withrow", seedRow: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.seedRow {
					seedProjectAndSession(t, store, "proj-ns", tc.sid, base, clock.Now().Unix())
				}
				drv := &nonSteerableBlockingDriver{
					lastUsed:      clock.Now(),
					promptStarted: make(chan struct{}),
					releasePrompt: make(chan struct{}),
				}
				drvMu.Lock()
				nextDrv = drv
				drvMu.Unlock()

				runner := &ACPAgentNodeRunner{
					Manager: mgr,
					Build: func(req AgentNodeRequest) acp.SessionConfig {
						return acp.SessionConfig{
							SessionID:    req.SessionID,
							EngineID:     "custom-nosteer",
							EngineSpec:   config.EngineSpec{Kind: "non_steerable_stub", SupportsMidTurnSteer: true},
							ModelID:      "fake-m",
							RoleID:       config.RoleImplementer,
							WorktreePath: base,
						}
					},
				}

				doneCh := make(chan error, 1)
				go func() {
					_, rerr := runner.RunAgentNode(ctx, AgentNodeRequest{
						SessionID: tc.sid,
						Prompt:    "run custom turn",
					})
					doneCh <- rerr
				}()
				<-drv.promptStarted

				if _, err := runner.SteerAgentNode(ctx, tc.sid, "rejected-steer"); !errors.Is(err, ErrNodeNotSteerable) {
					close(drv.releasePrompt)
					rerr := <-doneCh
					t.Fatalf("SteerAgentNode(%s) err = %v, want ErrNodeNotSteerable (runErr=%v)", tc.sid, err, rerr)
				}
				if gotCalls := drv.steerCalls.Load(); gotCalls != 1 {
					close(drv.releasePrompt)
					rerr := <-doneCh
					t.Fatalf("driver Steer calls = %d, want 1 (runErr=%v)", gotCalls, rerr)
				}
				assertTableCount(t, store, "prompt_queue", 0)

				close(drv.releasePrompt)
				if rerr := <-doneCh; rerr != nil {
					t.Fatalf("RunAgentNode(%s) err = %v, want nil", tc.sid, rerr)
				}
				assertTableCount(t, store, "prompt_queue", 0)
			})
		}
	})
}

type deletedSessionCall struct {
	sessionID   string
	ctxErr      error
	hasDeadline bool
	remaining   time.Duration
}

type recordingDeletableManager struct {
	mu        sync.Mutex
	events    []string
	deleted   []deletedSessionCall
	runTurnFn func(ctx context.Context, req acp.TurnRequest) (acp.TurnResult, error)
	deleteErr error
}

func (m *recordingDeletableManager) record(ev string) {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
}

func (m *recordingDeletableManager) RegisterSession(_ acp.SessionConfig) error {
	m.record("register")
	return nil
}

func (m *recordingDeletableManager) RunTurn(ctx context.Context, req acp.TurnRequest) (acp.TurnResult, error) {
	m.record("run_turn")
	if m.runTurnFn != nil {
		return m.runTurnFn(ctx, req)
	}
	return acp.TurnResult{SessionID: req.SessionID, AssistantText: "completed"}, nil
}

func (m *recordingDeletableManager) Steer(_ context.Context, _, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{Mode: "steer"}, nil
}

func (m *recordingDeletableManager) StopSession(_ context.Context, _ string) error {
	m.record("stop")
	return nil
}

func (m *recordingDeletableManager) ActiveWarmWorkers() int { return 0 }

func (m *recordingDeletableManager) DeleteSession(ctx context.Context, sessionID string) error {
	m.record("delete")
	deadline, hasDeadline := ctx.Deadline()
	var remaining time.Duration
	if hasDeadline {
		remaining = time.Until(deadline)
	}
	m.mu.Lock()
	m.deleted = append(m.deleted, deletedSessionCall{
		sessionID:   sessionID,
		ctxErr:      ctx.Err(),
		hasDeadline: hasDeadline,
		remaining:   remaining,
	})
	derr := m.deleteErr
	m.mu.Unlock()
	return derr
}

func TestACPAgentNodeRunnerDeletesSessionOnCompletionAndCancellation(t *testing.T) {
	ctx := context.Background()

	t.Run("normal_completion", func(t *testing.T) {
		fakeMgr := &recordingDeletableManager{}
		runner := &ACPAgentNodeRunner{
			acp: fakeMgr,
			Build: func(req AgentNodeRequest) acp.SessionConfig {
				return acp.SessionConfig{SessionID: req.SessionID}
			},
		}
		res, err := runner.RunAgentNode(ctx, AgentNodeRequest{
			SessionID: "flow:run-del:ok",
			Prompt:    "hello",
			AfterTurn: func(_ context.Context, _ AgentNodeResult) error {
				fakeMgr.record("after_turn")
				return nil
			},
		})
		if err != nil {
			t.Fatalf("RunAgentNode normal completion err = %v, want nil", err)
		}
		if res.Summary != "completed" || res.SessionID != "flow:run-del:ok" {
			t.Fatalf("unexpected result: %+v", res)
		}
		fakeMgr.mu.Lock()
		gotEvents := slices.Clone(fakeMgr.events)
		gotDeleted := slices.Clone(fakeMgr.deleted)
		fakeMgr.mu.Unlock()

		wantEvents := []string{"register", "run_turn", "after_turn", "stop", "delete"}
		if !slices.Equal(gotEvents, wantEvents) {
			t.Fatalf("lifecycle events = %v, want %v", gotEvents, wantEvents)
		}
		if len(gotDeleted) != 1 {
			t.Fatalf("DeleteSession calls = %d, want 1", len(gotDeleted))
		}
		call := gotDeleted[0]
		if call.sessionID != "flow:run-del:ok" {
			t.Fatalf("DeleteSession sessionID = %q, want %q", call.sessionID, "flow:run-del:ok")
		}
		if call.ctxErr != nil || !call.hasDeadline || call.remaining <= 0 || call.remaining > 10*time.Second {
			t.Fatalf("DeleteSession cleanupCtx invalid: %+v", call)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		turnEntered := make(chan struct{})
		fakeMgr := &recordingDeletableManager{
			runTurnFn: func(turnCtx context.Context, _ acp.TurnRequest) (acp.TurnResult, error) {
				close(turnEntered)
				<-turnCtx.Done()
				return acp.TurnResult{}, turnCtx.Err()
			},
		}
		runner := &ACPAgentNodeRunner{
			acp: fakeMgr,
			Build: func(req AgentNodeRequest) acp.SessionConfig {
				return acp.SessionConfig{SessionID: req.SessionID}
			},
		}
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()

		type runOut struct {
			res AgentNodeResult
			err error
		}
		doneCh := make(chan runOut, 1)
		go func() {
			r, rerr := runner.RunAgentNode(runCtx, AgentNodeRequest{
				SessionID: "flow:run-del:cancel",
				Prompt:    "wait",
			})
			doneCh <- runOut{res: r, err: rerr}
		}()

		<-turnEntered
		runCancel()
		out := <-doneCh
		if !errors.Is(out.err, context.Canceled) || !out.res.Failed {
			t.Fatalf("RunAgentNode cancel outcome = (%+v, %v), want Failed=true and context.Canceled", out.res, out.err)
		}

		fakeMgr.mu.Lock()
		gotEvents := slices.Clone(fakeMgr.events)
		gotDeleted := slices.Clone(fakeMgr.deleted)
		fakeMgr.mu.Unlock()

		wantEvents := []string{"register", "run_turn", "stop", "delete"}
		if !slices.Equal(gotEvents, wantEvents) {
			t.Fatalf("cancel lifecycle events = %v, want %v", gotEvents, wantEvents)
		}
		if len(gotDeleted) != 1 {
			t.Fatalf("DeleteSession calls on cancel = %d, want 1", len(gotDeleted))
		}
		call := gotDeleted[0]
		if call.sessionID != "flow:run-del:cancel" {
			t.Fatalf("DeleteSession sessionID = %q, want %q", call.sessionID, "flow:run-del:cancel")
		}
		if call.ctxErr != nil || !call.hasDeadline || call.remaining <= 0 || call.remaining > 10*time.Second {
			t.Fatalf("DeleteSession cleanupCtx after cancel must be non-canceled and bounded: %+v", call)
		}
	})

	t.Run("delete_error_propagated_and_not_found_ignored", func(t *testing.T) {
		sentinelErr := errors.New("delete failed")
		fakeMgrErr := &recordingDeletableManager{deleteErr: sentinelErr}
		runnerErr := &ACPAgentNodeRunner{
			acp: fakeMgrErr,
			Build: func(req AgentNodeRequest) acp.SessionConfig {
				return acp.SessionConfig{SessionID: req.SessionID}
			},
		}
		if _, err := runnerErr.RunAgentNode(ctx, AgentNodeRequest{SessionID: "flow:run-del:err", Prompt: "x"}); !errors.Is(err, sentinelErr) {
			t.Fatalf("RunAgentNode delete error = %v, want %v", err, sentinelErr)
		}

		fakeMgrNF := &recordingDeletableManager{deleteErr: acp.ErrSessionNotFound}
		runnerNF := &ACPAgentNodeRunner{
			acp: fakeMgrNF,
			Build: func(req AgentNodeRequest) acp.SessionConfig {
				return acp.SessionConfig{SessionID: req.SessionID}
			},
		}
		if _, err := runnerNF.RunAgentNode(ctx, AgentNodeRequest{SessionID: "flow:run-del:nf", Prompt: "x"}); err != nil {
			t.Fatalf("RunAgentNode ErrSessionNotFound = %v, want nil", err)
		}
	})
}

func TestFlowRetrySelectSupersedesFailedProbeAndCompletesRun(t *testing.T) {
	ctx := context.Background()

	newRetrySelectHarness := func(
		t *testing.T,
		agentFn func(ctx context.Context, req AgentNodeRequest) (AgentNodeResult, error),
		sel gate.Selector,
		quotaFn func(ctx context.Context) (float64, error),
	) (string, string, *db.Store, *recordingSink, *FlowEngine) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, sink := setupFlowEnv(t, clock)
		repoDir := filepath.Join(base, "repo")
		initTestRepo(t, repoDir)
		seedProjectAndSession(t, store, "proj-rs", "sess-rs-origin", repoDir, clock.Now().Unix())
		wtRoot := filepath.Join(base, "worktrees")

		local := gate.NewLocalExecutor(config.ExecutionConfig{
			LightConcurrency:  4,
			HeavyConcurrency:  1,
			QueueWaitTimeoutS: 30,
			SyncExecTimeoutS:  30,
			ActivityTimeoutS:  30,
		}, gate.WithLocalClock(clock))
		t.Cleanup(func() {
			if serr := local.Shutdown(context.Background()); serr != nil {
				t.Errorf("local.Shutdown: %v", serr)
			}
		})
		router := &gate.ExecutionRouter{Local: local}

		runner := &barrierAgentRunner{fn: agentFn}
		opts := []EngineOption{
			WithClock(clock),
			WithWorktreesRoot(wtRoot),
			WithBackend(router),
			WithAgentRunner(runner),
			WithEventBus(bus),
			WithOutbox(ob),
			WithSelector(sel),
		}
		if quotaFn != nil {
			opts = append(opts, WithQuotaRemainingFunc(quotaFn))
		}
		eng, err := NewFlowEngine(store, opts...)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		return base, repoDir, store, sink, eng
	}

	t.Run("retry_select_with_failed_probe_supersedes_and_completes", func(t *testing.T) {
		var allowQuota atomic.Bool
		sel := &stubSelector{
			fn: func(_ context.Context, _ gate.SelectionRequest) (gate.SelectionResult, error) {
				return gate.SelectionResult{
					ChosenID:    "p-pass-b",
					ChosenLabel: "B",
					LabelMap:    map[string]string{"A": "p-pass-a", "B": "p-pass-b"},
					Why:         "candidate B wins on retry",
					ZeroToken:   false,
				}, nil
			},
		}
		_, repoDir, store, sink, eng := newRetrySelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "p-fail" {
					return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "probe fail"},
						errors.New("probe fail")
				}
				if err := os.WriteFile(filepath.Join(req.WorktreePath, req.NodeID+".txt"), []byte(req.NodeID+"\n"), 0o600); err != nil {
					return AgentNodeResult{}, err
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "passed " + req.NodeID}, nil
			},
			sel,
			func(context.Context) (float64, error) {
				if !allowQuota.Load() {
					return 0.25, nil
				}
				return 0.85, nil
			},
		)

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-retry-sel-quota",
			Title: "retry select after failed probe",
			Nodes: []NodeSpec{
				{ID: "p-fail", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "failing probe"},
				{ID: "p-pass-a", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "passing probe A"},
				{ID: "p-pass-b", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "passing probe B"},
				{ID: "sel", Kind: NodeKindSelect, ProjectID: "proj-rs", RepoPath: repoDir, Title: "select", DependsOn: []string{"p-fail", "p-pass-a", "p-pass-b"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-retry-sel-quota")
		if !errors.Is(err, ErrSelectQuotaBelowThreshold) {
			t.Fatalf("ExecuteRun err = %v, want ErrSelectQuotaBelowThreshold", err)
		}
		if rv.Status != "failed" {
			t.Fatalf("initial rv.Status = %q, want failed", rv.Status)
		}
		assertRunStatusDB(t, store, "run-retry-sel-quota", "failed")
		assertNodeStatus(t, rv, "p-fail", "failed")
		assertNodeResolutionDB(t, store, "p-fail", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:p-fail", false)
		assertNodeStatus(t, rv, "sel", "failed")
		assertNodeResolutionDB(t, store, "sel", ResolutionUnresolved)
		passB := assertNodeStatus(t, rv, "p-pass-b", "done")

		allowQuota.Store(true)
		retriedSel, rerr := eng.RetryNode(ctx, "run-retry-sel-quota", "sel")
		if rerr != nil {
			t.Fatalf("RetryNode(sel): %v", rerr)
		}
		if retriedSel.Status != "done" || retriedSel.ResolutionState != ResolutionSuperseded {
			t.Fatalf("retried sel state = status:%q resolution:%q, want done/%q", retriedSel.Status, retriedSel.ResolutionState, ResolutionSuperseded)
		}
		if retriedSel.WorktreePath != passB.WorktreePath {
			t.Fatalf("retried sel WorktreePath = %q, want %q", retriedSel.WorktreePath, passB.WorktreePath)
		}
		if got := sel.callCount(); got != 1 {
			t.Fatalf("selectorCalls = %d, want 1", got)
		}
		selRes := readSelectionResultDB(t, store, "run-retry-sel-quota", "sel")
		if selRes.ZeroToken || selRes.ChosenID != "p-pass-b" {
			t.Fatalf("unexpected SelectionResult after retry: %+v", selRes)
		}

		assertNodeResolutionDB(t, store, "p-fail", ResolutionSuperseded)
		assertOutboxResolved(t, store, "flow_node:p-fail", true)
		if got := sink.count("flow_node:p-fail"); got != 1 {
			t.Fatalf("sink.count(flow_node:p-fail) = %d, want 1", got)
		}
		assertOutboxResolved(t, store, "flow_node:sel", true)
		if got := sink.count("flow_node:sel"); got != 1 {
			t.Fatalf("sink.count(flow_node:sel) = %d, want 1", got)
		}

		assertRunStatusDB(t, store, "run-retry-sel-quota", "completed")
		finalRV, gerr := eng.GetRun(ctx, "run-retry-sel-quota")
		if gerr != nil {
			t.Fatalf("GetRun after retry: %v", gerr)
		}
		if finalRV.Status != "completed" {
			t.Fatalf("finalRV.Status = %q, want completed", finalRV.Status)
		}
		failedProbe := assertNodeStatus(t, finalRV, "p-fail", "failed")
		if failedProbe.ResolutionState != ResolutionSuperseded {
			t.Fatalf("p-fail ResolutionState = %q, want %q", failedProbe.ResolutionState, ResolutionSuperseded)
		}
	})

	t.Run("retry_select_zero_token_after_probe_retry_supersedes_and_completes", func(t *testing.T) {
		var allowProbeB atomic.Bool
		sel := &stubSelector{}
		_, repoDir, store, sink, eng := newRetrySelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "p-b" && allowProbeB.Load() {
					return AgentNodeResult{SessionID: req.SessionID, Summary: "p-b recovered"}, nil
				}
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: "probe failed: " + req.NodeID},
					fmt.Errorf("probe failed: %s", req.NodeID)
			},
			sel,
			func(context.Context) (float64, error) { return 0.10, nil },
		)

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-retry-sel-0tok",
			Title: "retry select zero token",
			Nodes: []NodeSpec{
				{ID: "p-a", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "probe A"},
				{ID: "p-b", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "probe B"},
				{ID: "sel", Kind: NodeKindSelect, ProjectID: "proj-rs", RepoPath: repoDir, Title: "select", DependsOn: []string{"p-a", "p-b"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-retry-sel-0tok")
		if !errors.Is(err, ErrNoPassingCandidates) {
			t.Fatalf("ExecuteRun err = %v, want ErrNoPassingCandidates", err)
		}
		assertRunStatusDB(t, store, "run-retry-sel-0tok", "failed")
		assertNodeStatus(t, rv, "p-a", "failed")
		assertNodeStatus(t, rv, "p-b", "failed")
		assertNodeStatus(t, rv, "sel", "failed")

		allowProbeB.Store(true)
		retriedB, berr := eng.RetryNode(ctx, "run-retry-sel-0tok", "p-b")
		if berr != nil {
			t.Fatalf("RetryNode(p-b): %v", berr)
		}
		if retriedB.Status != "done" || retriedB.ResolutionState != ResolutionSuperseded {
			t.Fatalf("retried p-b = status:%q resolution:%q, want done/%q", retriedB.Status, retriedB.ResolutionState, ResolutionSuperseded)
		}
		assertRunStatusDB(t, store, "run-retry-sel-0tok", "failed")

		retriedSel, serr := eng.RetryNode(ctx, "run-retry-sel-0tok", "sel")
		if serr != nil {
			t.Fatalf("RetryNode(sel): %v", serr)
		}
		if retriedSel.Status != "done" || retriedSel.ResolutionState != ResolutionSuperseded {
			t.Fatalf("retried sel = status:%q resolution:%q, want done/%q", retriedSel.Status, retriedSel.ResolutionState, ResolutionSuperseded)
		}
		if got := sel.callCount(); got != 0 {
			t.Fatalf("selectorCalls = %d, want 0", got)
		}
		selRes := readSelectionResultDB(t, store, "run-retry-sel-0tok", "sel")
		if !selRes.ZeroToken || selRes.ChosenID != "p-b" {
			t.Fatalf("unexpected 0-token SelectionResult: %+v", selRes)
		}
		assertNodeResolutionDB(t, store, "p-a", ResolutionSuperseded)
		assertOutboxResolved(t, store, "flow_node:p-a", true)
		if got := sink.count("flow_node:p-a"); got != 1 {
			t.Fatalf("sink.count(flow_node:p-a) = %d, want 1", got)
		}
		assertRunStatusDB(t, store, "run-retry-sel-0tok", "completed")
	})

	t.Run("retry_downstream_exec_with_superseded_infra_error_probe_completes", func(t *testing.T) {
		sel := &stubSelector{}
		base, repoDir, store, _, eng := newRetrySelectHarness(t,
			func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Summary: "p-ok passed"}, nil
			},
			sel,
			func(context.Context) (float64, error) { return 0.90, nil },
		)

		gateReadyFile := filepath.Join(base, "post_ready.marker")
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-retry-downstream-superseded",
			Title: "retry downstream with superseded infra_error probe",
			Nodes: []NodeSpec{
				{ID: "p-infra", Kind: NodeKindExec, ProjectID: "proj-rs", RepoPath: repoDir, Backend: "offload", Title: "infra probe", PromptSpec: "echo offload"},
				{ID: "p-ok", Kind: NodeKindAgent, ProjectID: "proj-rs", RepoPath: repoDir, Title: "passing probe"},
				{ID: "sel", Kind: NodeKindSelect, ProjectID: "proj-rs", RepoPath: repoDir, Title: "select", DependsOn: []string{"p-infra", "p-ok"}},
				{ID: "post", Kind: NodeKindExec, ProjectID: "proj-rs", RepoPath: repoDir, Title: "post verify", PromptSpec: "test -f " + gateReadyFile, DependsOn: []string{"sel"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-retry-downstream-superseded")
		if err == nil {
			t.Fatal("expected initial ExecuteRun to fail on post exec node")
		}
		assertRunStatusDB(t, store, "run-retry-downstream-superseded", "failed")
		infraNode := assertNodeStatus(t, rv, "p-infra", "infra_error")
		if infraNode.ResolutionState != ResolutionSuperseded {
			t.Fatalf("p-infra ResolutionState = %q, want %q", infraNode.ResolutionState, ResolutionSuperseded)
		}
		assertNodeStatus(t, rv, "sel", "done")
		assertNodeStatus(t, rv, "post", "failed")

		if werr := os.WriteFile(gateReadyFile, []byte("ok\n"), 0o600); werr != nil {
			t.Fatalf("write gateReadyFile: %v", werr)
		}
		retriedPost, perr := eng.RetryNode(ctx, "run-retry-downstream-superseded", "post")
		if perr != nil {
			t.Fatalf("RetryNode(post): %v", perr)
		}
		if retriedPost.Status != "done" || retriedPost.ResolutionState != ResolutionSuperseded {
			t.Fatalf("retried post = status:%q resolution:%q, want done/%q", retriedPost.Status, retriedPost.ResolutionState, ResolutionSuperseded)
		}
		assertNodeResolutionDB(t, store, "p-infra", ResolutionSuperseded)
		assertRunStatusDB(t, store, "run-retry-downstream-superseded", "completed")
	})
}

func TestFlowAutoRepairTelemetryAndCheckpoints(t *testing.T) {
	ctx := context.Background()

	type flowRepairPayload struct {
		RunID           string `json:"run_id"`
		NodeID          string `json:"node_id"`
		ProjectID       string `json:"project_id"`
		Cmd             string `json:"cmd"`
		Strikes         int    `json:"strikes"`
		ErrorExcerpt    string `json:"error_excerpt"`
		RepairSessionID string `json:"repair_session_id"`
	}

	t.Run("origin_session_fallback_records_flow_repair_event", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)
		originSID := "sess-repair-origin"
		seedProjectAndSession(t, store, "proj-rep", originSID, base, clock.Now().Unix())

		local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		t.Cleanup(func() {
			if serr := local.Shutdown(context.Background()); serr != nil {
				t.Errorf("local.Shutdown: %v", serr)
			}
		})

		fixFlag := filepath.Join(base, "repaired.flag")
		const wantExcerpt = "compile failed: undefined symbol foo"
		var repairCalls atomic.Int32
		repAgent := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				repairCalls.Add(1)
				if err := os.WriteFile(fixFlag, []byte("fixed\n"), 0o600); err != nil {
					return AgentNodeResult{}, err
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "repaired"}, nil
			},
		}

		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithBackend(local),
			WithAgentRunner(repAgent),
			WithAutoRepair(true),
			WithEventBus(bus),
			WithOutbox(ob),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		cmd := fmt.Sprintf("if [ ! -f %q ]; then echo %q >&2; exit 1; fi; echo ok", fixFlag, wantExcerpt)
		const runID = "run-rep-telemetry"
		const nodeID = "ex-rep-telemetry"
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:              runID,
			OriginSessionID: &originSID,
			Title:           "auto repair telemetry",
			Nodes: []NodeSpec{
				{ID: nodeID, Kind: NodeKindExec, ProjectID: "proj-rep", PromptSpec: cmd, Argv: []string{"sh", "-c", cmd}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, runID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		if got := repairCalls.Load(); got != 1 {
			t.Fatalf("repairCalls = %d, want 1", got)
		}
		nv := assertNodeStatus(t, rv, nodeID, "done")
		if nv.ResolutionState != ResolutionSuperseded {
			t.Fatalf("ResolutionState = %q, want %q", nv.ResolutionState, ResolutionSuperseded)
		}
		if nv.ErrorSummary != "" {
			t.Fatalf("ErrorSummary = %q, want empty", nv.ErrorSummary)
		}
		var dbErrSummary sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT error_summary FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
		).Scan(&dbErrSummary); err != nil {
			t.Fatalf("query error_summary: %v", err)
		}
		if dbErrSummary.Valid {
			t.Fatalf("flow_nodes.error_summary = %q, want NULL", dbErrSummary.String)
		}

		var (
			gotSessID    string
			gotTurnSeq   int
			gotLayer     int
			gotKind      string
			gotSummary   string
			gotExcerpt   string
			gotPayload   sql.NullString
			eventMatches int
		)
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM events WHERE kind = 'flow_repair';`,
		).Scan(&eventMatches); err != nil {
			t.Fatalf("count flow_repair events: %v", err)
		}
		if eventMatches != 1 {
			t.Fatalf("flow_repair event count = %d, want 1", eventMatches)
		}
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json
			 FROM events WHERE kind = 'flow_repair';`,
		).Scan(&gotSessID, &gotTurnSeq, &gotLayer, &gotKind, &gotSummary, &gotExcerpt, &gotPayload); err != nil {
			t.Fatalf("query flow_repair event: %v", err)
		}
		if gotSessID != originSID {
			t.Fatalf("event session_id = %q, want %q", gotSessID, originSID)
		}
		if gotTurnSeq != 1 || gotLayer != 2 || gotKind != "flow_repair" {
			t.Fatalf("event meta = (turn=%d layer=%d kind=%q), want (1, 2, flow_repair)", gotTurnSeq, gotLayer, gotKind)
		}
		wantSummary := fmt.Sprintf("flow exec node %s repaired after 1 strike(s)", nodeID)
		if gotSummary != wantSummary {
			t.Fatalf("summary_text = %q, want %q", gotSummary, wantSummary)
		}
		if gotExcerpt != wantExcerpt {
			t.Fatalf("error_or_cmd_excerpt = %q, want %q", gotExcerpt, wantExcerpt)
		}
		if !gotPayload.Valid {
			t.Fatal("payload_json is NULL, want JSON object")
		}
		var payload flowRepairPayload
		if err := json.Unmarshal([]byte(gotPayload.String), &payload); err != nil {
			t.Fatalf("unmarshal payload_json %q: %v", gotPayload.String, err)
		}
		wantRepairSID := flowExecSessionID(runID, nodeID+"-repair")
		if payload.RunID != runID || payload.NodeID != nodeID || payload.ProjectID != "proj-rep" ||
			payload.Cmd != cmd || payload.Strikes != 1 || payload.ErrorExcerpt != wantExcerpt ||
			payload.RepairSessionID != wantRepairSID {
			t.Fatalf("unexpected flow_repair payload: %+v", payload)
		}
	})

	t.Run("repair_session_records_checkpoint_and_marks_verification_passed", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)
		repoDir := filepath.Join(base, "repo")
		initTestRepo(t, repoDir)

		const (
			projID = "proj-rep-cp"
			runID  = "run-rep-cp"
			nodeID = "ex-rep-cp"
		)
		originSID := "sess-rep-cp-origin"
		repairSID := flowExecSessionID(runID, nodeID+"-repair")
		seedProjectAndSession(t, store, projID, originSID, repoDir, clock.Now().Unix())
		seedProjectAndSession(t, store, projID, repairSID, repoDir, clock.Now().Unix())

		cpMgr := ship.NewCheckpointManager(store, filepath.Join(base, "run"), ship.WithClock(clock))
		local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		t.Cleanup(func() {
			if serr := local.Shutdown(context.Background()); serr != nil {
				t.Errorf("local.Shutdown: %v", serr)
			}
		})

		const wantExcerpt = "missing repaired-file.txt"
		var sawAfterTurn atomic.Bool
		repAgent := &barrierAgentRunner{
			fn: func(cbCtx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.AfterTurn != nil {
					sawAfterTurn.Store(true)
				}
				if err := os.WriteFile(filepath.Join(req.WorktreePath, "repaired-file.txt"), []byte("repaired\n"), 0o600); err != nil {
					return AgentNodeResult{}, err
				}
				res := AgentNodeResult{SessionID: req.SessionID, Summary: "created repaired-file.txt"}
				if req.AfterTurn != nil {
					if aerr := req.AfterTurn(cbCtx, res); aerr != nil {
						return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: aerr.Error()}, aerr
					}
				}
				return res, nil
			},
		}

		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithBackend(local),
			WithAgentRunner(repAgent),
			WithCheckpoints(cpMgr),
			WithAutoRepair(true),
			WithEventBus(bus),
			WithOutbox(ob),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		cmd := fmt.Sprintf("if [ ! -f repaired-file.txt ]; then echo %q >&2; exit 1; fi; echo ok", wantExcerpt)
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:              runID,
			OriginSessionID: &originSID,
			Title:           "auto repair checkpoint",
			Nodes: []NodeSpec{
				{ID: nodeID, Kind: NodeKindExec, ProjectID: projID, RepoPath: repoDir, PromptSpec: cmd, Argv: []string{"sh", "-c", cmd}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, runID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		if !sawAfterTurn.Load() {
			t.Fatal("expected AfterTurn hook to be attached on -repair RunAgentNode call")
		}
		nv := assertNodeStatus(t, rv, nodeID, "done")
		if nv.ResolutionState != ResolutionSuperseded || nv.ErrorSummary != "" {
			t.Fatalf("unexpected node view: status=%q resolution=%q err=%q", nv.Status, nv.ResolutionState, nv.ErrorSummary)
		}

		var (
			cpTurnSeq      int
			cpChangedFiles string
			cpVerStatus    string
		)
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT turn_seq, changed_files_text, verification_status FROM checkpoints WHERE session_id = ?;`,
			repairSID,
		).Scan(&cpTurnSeq, &cpChangedFiles, &cpVerStatus); err != nil {
			t.Fatalf("query repair checkpoint: %v", err)
		}
		if cpTurnSeq != 1 || cpVerStatus != "passed" || cpChangedFiles != "repaired-file.txt" {
			t.Fatalf("repair checkpoint = (turn=%d status=%q changed=%q), want (1, passed, repaired-file.txt)", cpTurnSeq, cpVerStatus, cpChangedFiles)
		}

		var (
			gotSessID  string
			gotTurnSeq int
			gotLayer   int
			gotPayload string
		)
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT session_id, turn_seq, layer, payload_json FROM events WHERE kind = 'flow_repair';`,
		).Scan(&gotSessID, &gotTurnSeq, &gotLayer, &gotPayload); err != nil {
			t.Fatalf("query flow_repair event: %v", err)
		}
		if gotSessID != repairSID || gotTurnSeq != 1 || gotLayer != 2 {
			t.Fatalf("event = (sid=%q turn=%d layer=%d), want (%q, 1, 2)", gotSessID, gotTurnSeq, gotLayer, repairSID)
		}
		var payload flowRepairPayload
		if err := json.Unmarshal([]byte(gotPayload), &payload); err != nil {
			t.Fatalf("unmarshal payload_json: %v", err)
		}
		if payload.RunID != runID || payload.NodeID != nodeID || payload.Strikes != 1 ||
			payload.ErrorExcerpt != wantExcerpt || payload.RepairSessionID != repairSID {
			t.Fatalf("unexpected payload: %+v", payload)
		}
	})
}

func TestSweepExpiredNodesWithTTL(t *testing.T) {
	ctx := context.Background()

	seedFailedNode := func(t *testing.T, eng *FlowEngine, store *db.Store, ob *notify.OutboxWorker, runID, nodeID string, updatedAt int64) {
		t.Helper()
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    runID,
			Title: "sweep ttl " + runID,
			Nodes: []NodeSpec{
				{ID: nodeID, Kind: NodeKindExec, Title: nodeID, PromptSpec: "exit 1"},
			},
		}); err != nil {
			t.Fatalf("CreateRun %s: %v", runID, err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'failed', resolution_state = ?, updated_at = ? WHERE id = ?;`,
			ResolutionUnresolved, updatedAt, nodeID,
		); err != nil {
			t.Fatalf("update node %s: %v", nodeID, err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`,
			updatedAt, runID,
		); err != nil {
			t.Fatalf("update run %s: %v", runID, err)
		}
		if _, _, err := ob.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "flow_node:" + nodeID + ":1",
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              1,
			PayloadJSON:       fmt.Sprintf(`{"node":%q}`, nodeID),
		}); err != nil {
			t.Fatalf("enqueue outbox %s: %v", nodeID, err)
		}
	}

	t.Run("custom_shorter_ttl", func(t *testing.T) {
		startTime := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		const customTTL int64 = 2 * 3600 // 7200s
		seedFailedNode(t, eng, store, ob, "r-short", "n-short", startTime.Unix())

		clock.Advance(time.Duration(customTTL-1) * time.Second)
		sweptEarly, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL at 7199s: %v", err)
		}
		if len(sweptEarly) != 0 {
			t.Fatalf("sweptEarly at 7199s = %v, want empty", sweptEarly)
		}
		assertNodeResolutionDB(t, store, "n-short", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:n-short", false)
		if got := sink.count("flow_node:n-short"); got != 0 {
			t.Fatalf("sink.count(n-short) at 7199s = %d, want 0", got)
		}

		clock.Advance(1 * time.Second)
		sweptExact, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL at 7200s: %v", err)
		}
		if !slices.Equal(sweptExact, []string{"n-short"}) {
			t.Fatalf("sweptExact at 7200s = %v, want [n-short]", sweptExact)
		}
		assertNodeResolutionDB(t, store, "n-short", ResolutionAutoDismissed)
		assertOutboxResolved(t, store, "flow_node:n-short", true)
		if got := sink.count("flow_node:n-short"); got != 1 {
			t.Fatalf("sink.count(n-short) at 7200s = %d, want 1", got)
		}

		// Idempotent on second call.
		sweptAgain, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("second SweepExpiredNodesWithTTL: %v", err)
		}
		if len(sweptAgain) != 0 {
			t.Fatalf("second sweep = %v, want empty", sweptAgain)
		}
		if got := sink.count("flow_node:n-short"); got != 1 {
			t.Fatalf("sink.count(n-short) after second sweep = %d, want 1", got)
		}
	})

	t.Run("custom_longer_ttl", func(t *testing.T) {
		startTime := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		const customTTL int64 = 48 * 3600 // 172800s
		seedFailedNode(t, eng, store, ob, "r-long", "n-long", startTime.Unix())

		// At default 24h (86400s), node MUST NOT be swept under 48h TTL.
		clock.Advance(time.Duration(AutoDismissAfterSec) * time.Second)
		swept24h, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL at 24h: %v", err)
		}
		if len(swept24h) != 0 {
			t.Fatalf("swept at 24h under 48h TTL = %v, want empty", swept24h)
		}
		assertNodeResolutionDB(t, store, "n-long", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:n-long", false)
		if got := sink.count("flow_node:n-long"); got != 0 {
			t.Fatalf("sink.count(n-long) at 24h = %d, want 0", got)
		}

		// At 48h - 1s (172799s), still not swept.
		clock.Advance(time.Duration(customTTL-AutoDismissAfterSec-1) * time.Second)
		sweptBefore, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL at 172799s: %v", err)
		}
		if len(sweptBefore) != 0 {
			t.Fatalf("swept at 172799s = %v, want empty", sweptBefore)
		}
		assertNodeResolutionDB(t, store, "n-long", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:n-long", false)
		if got := sink.count("flow_node:n-long"); got != 0 {
			t.Fatalf("sink.count(n-long) at 172799s = %d, want 0", got)
		}

		// At exact 48h (172800s), swept and outbox/sink resolved.
		clock.Advance(1 * time.Second)
		sweptExact, err := eng.SweepExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL at 172800s: %v", err)
		}
		if !slices.Equal(sweptExact, []string{"n-long"}) {
			t.Fatalf("swept at 172800s = %v, want [n-long]", sweptExact)
		}
		assertNodeResolutionDB(t, store, "n-long", ResolutionAutoDismissed)
		assertOutboxResolved(t, store, "flow_node:n-long", true)
		if got := sink.count("flow_node:n-long"); got != 1 {
			t.Fatalf("sink.count(n-long) at 172800s = %d, want 1", got)
		}
	})

	t.Run("non_positive_ttl_falls_back_to_default", func(t *testing.T) {
		startTime := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		seedFailedNode(t, eng, store, ob, "r-zero", "n-zero", startTime.Unix())
		seedFailedNode(t, eng, store, ob, "r-neg", "n-neg", startTime.Unix()+1)

		// At AutoDismissAfterSec - 1 (86399s), neither 0 nor negative TTL sweeps anything.
		clock.Advance(time.Duration(AutoDismissAfterSec-1) * time.Second)
		for _, ttl := range []int64{0, -3600} {
			swept, serr := eng.SweepExpiredNodesWithTTL(ctx, ttl)
			if serr != nil {
				t.Fatalf("SweepExpiredNodesWithTTL(%d) at 86399s: %v", ttl, serr)
			}
			if len(swept) != 0 {
				t.Fatalf("SweepExpiredNodesWithTTL(%d) at 86399s = %v, want empty", ttl, swept)
			}
		}
		assertNodeResolutionDB(t, store, "n-zero", ResolutionUnresolved)
		assertNodeResolutionDB(t, store, "n-neg", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:n-zero", false)
		assertOutboxResolved(t, store, "flow_node:n-neg", false)

		// At exact AutoDismissAfterSec (86400s for n-zero, 86399s for n-neg): ttl=0 sweeps only n-zero.
		clock.Advance(1 * time.Second)
		sweptZero, err := eng.SweepExpiredNodesWithTTL(ctx, 0)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL(0) at 86400s: %v", err)
		}
		if !slices.Equal(sweptZero, []string{"n-zero"}) {
			t.Fatalf("SweepExpiredNodesWithTTL(0) at 86400s = %v, want [n-zero]", sweptZero)
		}
		assertNodeResolutionDB(t, store, "n-zero", ResolutionAutoDismissed)
		assertOutboxResolved(t, store, "flow_node:n-zero", true)
		if got := sink.count("flow_node:n-zero"); got != 1 {
			t.Fatalf("sink.count(n-zero) = %d, want 1", got)
		}
		assertNodeResolutionDB(t, store, "n-neg", ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:n-neg", false)

		// Advance 1s -> exact AutoDismissAfterSec (86400s) for n-neg: ttl=-3600 sweeps n-neg.
		clock.Advance(1 * time.Second)
		sweptNeg, err := eng.SweepExpiredNodesWithTTL(ctx, -3600)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL(-3600) at 86400s: %v", err)
		}
		if !slices.Equal(sweptNeg, []string{"n-neg"}) {
			t.Fatalf("SweepExpiredNodesWithTTL(-3600) at 86400s = %v, want [n-neg]", sweptNeg)
		}
		assertNodeResolutionDB(t, store, "n-neg", ResolutionAutoDismissed)
		assertOutboxResolved(t, store, "flow_node:n-neg", true)
		if got := sink.count("flow_node:n-neg"); got != 1 {
			t.Fatalf("sink.count(n-neg) = %d, want 1", got)
		}
	})
}

func TestPurgeExpiredNodesWithTTL(t *testing.T) {
	ctx := context.Background()

	seedFinishedNode := func(t *testing.T, eng *FlowEngine, store *db.Store, ob *notify.OutboxWorker, runID, nodeID string, updatedAt int64) {
		t.Helper()
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    runID,
			Title: "purge ttl " + runID,
			Nodes: []NodeSpec{
				{ID: nodeID, Kind: NodeKindExec, Title: nodeID, PromptSpec: "echo ok"},
			},
		}); err != nil {
			t.Fatalf("CreateRun %s: %v", runID, err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'done', updated_at = ? WHERE id = ?;`,
			updatedAt, nodeID,
		); err != nil {
			t.Fatalf("update node %s: %v", nodeID, err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = ?;`,
			updatedAt, runID,
		); err != nil {
			t.Fatalf("update run %s: %v", runID, err)
		}
		if _, _, err := ob.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "flow_node:" + nodeID + ":1",
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              1,
			PayloadJSON:       fmt.Sprintf(`{"node":%q}`, nodeID),
		}); err != nil {
			t.Fatalf("enqueue outbox %s: %v", nodeID, err)
		}
	}

	t.Run("custom_shorter_ttl", func(t *testing.T) {
		startTime := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		const customTTL int64 = 2 * 3600 // 7200s
		seedFinishedNode(t, eng, store, ob, "r-purge-short", "n-purge-short", startTime.Unix())

		clock.Advance(time.Duration(customTTL-1) * time.Second)
		purgedEarly, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL at 7199s: %v", err)
		}
		if len(purgedEarly) != 0 {
			t.Fatalf("purgedEarly at 7199s = %v, want empty", purgedEarly)
		}
		if rv, gerr := eng.GetRun(ctx, "r-purge-short"); gerr != nil || len(rv.Nodes) != 1 {
			t.Fatalf("run unexpectedly altered at 7199s: rv=%+v err=%v", rv, gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-short", false)
		if got := sink.count("flow_node:n-purge-short"); got != 0 {
			t.Fatalf("sink.count(n-purge-short) at 7199s = %d, want 0", got)
		}

		clock.Advance(1 * time.Second)
		purgedExact, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL at 7200s: %v", err)
		}
		if !slices.Equal(purgedExact, []string{"n-purge-short"}) {
			t.Fatalf("purgedExact at 7200s = %v, want [n-purge-short]", purgedExact)
		}
		if _, gerr := eng.GetRun(ctx, "r-purge-short"); !errors.Is(gerr, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(r-purge-short) after purge = %v, want ErrFlowRunNotFound", gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-short", true)
		if got := sink.count("flow_node:n-purge-short"); got != 1 {
			t.Fatalf("sink.count(n-purge-short) at 7200s = %d, want 1", got)
		}

		// Idempotent on second call.
		purgedAgain, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("second PurgeExpiredNodesWithTTL: %v", err)
		}
		if len(purgedAgain) != 0 {
			t.Fatalf("second purge = %v, want empty", purgedAgain)
		}
		if got := sink.count("flow_node:n-purge-short"); got != 1 {
			t.Fatalf("sink.count(n-purge-short) after second purge = %d, want 1", got)
		}
	})

	t.Run("custom_longer_ttl", func(t *testing.T) {
		startTime := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		const customTTL int64 = 10 * 86400 // 864000s (10d)
		seedFinishedNode(t, eng, store, ob, "r-purge-long", "n-purge-long", startTime.Unix())

		// At default 7d (604800s), node MUST NOT be purged under 10d TTL.
		clock.Advance(time.Duration(FlowNodeRetentionSec) * time.Second)
		purged7d, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL at 7d: %v", err)
		}
		if len(purged7d) != 0 {
			t.Fatalf("purged at 7d under 10d TTL = %v, want empty", purged7d)
		}
		if rv, gerr := eng.GetRun(ctx, "r-purge-long"); gerr != nil || len(rv.Nodes) != 1 {
			t.Fatalf("run unexpectedly altered at 7d: rv=%+v err=%v", rv, gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-long", false)
		if got := sink.count("flow_node:n-purge-long"); got != 0 {
			t.Fatalf("sink.count(n-purge-long) at 7d = %d, want 0", got)
		}

		// At 10d - 1s (863999s), still not purged.
		clock.Advance(time.Duration(customTTL-FlowNodeRetentionSec-1) * time.Second)
		purgedBefore, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL at 863999s: %v", err)
		}
		if len(purgedBefore) != 0 {
			t.Fatalf("purged at 863999s = %v, want empty", purgedBefore)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-long", false)
		if got := sink.count("flow_node:n-purge-long"); got != 0 {
			t.Fatalf("sink.count(n-purge-long) at 863999s = %d, want 0", got)
		}

		// At exact 10d (864000s), purged and outbox/sink resolved.
		clock.Advance(1 * time.Second)
		purgedExact, err := eng.PurgeExpiredNodesWithTTL(ctx, customTTL)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL at 864000s: %v", err)
		}
		if !slices.Equal(purgedExact, []string{"n-purge-long"}) {
			t.Fatalf("purged at 864000s = %v, want [n-purge-long]", purgedExact)
		}
		if _, gerr := eng.GetRun(ctx, "r-purge-long"); !errors.Is(gerr, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(r-purge-long) after purge = %v, want ErrFlowRunNotFound", gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-long", true)
		if got := sink.count("flow_node:n-purge-long"); got != 1 {
			t.Fatalf("sink.count(n-purge-long) at 864000s = %d, want 1", got)
		}
	})

	t.Run("non_positive_ttl_falls_back_to_default", func(t *testing.T) {
		startTime := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, sink := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		seedFinishedNode(t, eng, store, ob, "r-purge-zero", "n-purge-zero", startTime.Unix())
		seedFinishedNode(t, eng, store, ob, "r-purge-neg", "n-purge-neg", startTime.Unix()+1)

		// At FlowNodeRetentionSec - 1 (604799s), neither 0 nor negative TTL purges anything.
		clock.Advance(time.Duration(FlowNodeRetentionSec-1) * time.Second)
		for _, ttl := range []int64{0, -86400} {
			purged, perr := eng.PurgeExpiredNodesWithTTL(ctx, ttl)
			if perr != nil {
				t.Fatalf("PurgeExpiredNodesWithTTL(%d) at 604799s: %v", ttl, perr)
			}
			if len(purged) != 0 {
				t.Fatalf("PurgeExpiredNodesWithTTL(%d) at 604799s = %v, want empty", ttl, purged)
			}
		}
		if rv, gerr := eng.GetRun(ctx, "r-purge-zero"); gerr != nil || len(rv.Nodes) != 1 {
			t.Fatalf("r-purge-zero altered early: rv=%+v err=%v", rv, gerr)
		}
		if rv, gerr := eng.GetRun(ctx, "r-purge-neg"); gerr != nil || len(rv.Nodes) != 1 {
			t.Fatalf("r-purge-neg altered early: rv=%+v err=%v", rv, gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-zero", false)
		assertOutboxResolved(t, store, "flow_node:n-purge-neg", false)

		// At exact FlowNodeRetentionSec (604800s for n-purge-zero, 604799s for n-purge-neg): ttl=0 purges only n-purge-zero.
		clock.Advance(1 * time.Second)
		purgedZero, err := eng.PurgeExpiredNodesWithTTL(ctx, 0)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL(0) at 604800s: %v", err)
		}
		if !slices.Equal(purgedZero, []string{"n-purge-zero"}) {
			t.Fatalf("PurgeExpiredNodesWithTTL(0) at 604800s = %v, want [n-purge-zero]", purgedZero)
		}
		if _, gerr := eng.GetRun(ctx, "r-purge-zero"); !errors.Is(gerr, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(r-purge-zero) after purge = %v, want ErrFlowRunNotFound", gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-zero", true)
		if got := sink.count("flow_node:n-purge-zero"); got != 1 {
			t.Fatalf("sink.count(n-purge-zero) = %d, want 1", got)
		}
		if rv, gerr := eng.GetRun(ctx, "r-purge-neg"); gerr != nil || len(rv.Nodes) != 1 {
			t.Fatalf("r-purge-neg altered early: rv=%+v err=%v", rv, gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-neg", false)

		// Advance 1s -> exact FlowNodeRetentionSec (604800s) for n-purge-neg: ttl=-86400 purges n-purge-neg.
		clock.Advance(1 * time.Second)
		purgedNeg, err := eng.PurgeExpiredNodesWithTTL(ctx, -86400)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL(-86400) at 604800s: %v", err)
		}
		if !slices.Equal(purgedNeg, []string{"n-purge-neg"}) {
			t.Fatalf("PurgeExpiredNodesWithTTL(-86400) at 604800s = %v, want [n-purge-neg]", purgedNeg)
		}
		if _, gerr := eng.GetRun(ctx, "r-purge-neg"); !errors.Is(gerr, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(r-purge-neg) after purge = %v, want ErrFlowRunNotFound", gerr)
		}
		assertOutboxResolved(t, store, "flow_node:n-purge-neg", true)
		if got := sink.count("flow_node:n-purge-neg"); got != 1 {
			t.Fatalf("sink.count(n-purge-neg) = %d, want 1", got)
		}
	})
}

func TestSweepAndPurgeQueuedGuardsPreservedUpdatedAtAndEvents(t *testing.T) {
	ctx := context.Background()

	t.Run("queued_run_protected_while_failed_run_blocked_queued_node_purged", func(t *testing.T) {
		startTime := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, _ := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		// 1. Staged queued run with a queued node -> MUST NOT be purged even past retentionSec.
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-staged",
			Title: "Staged queued run",
			Nodes: []NodeSpec{
				{ID: "n-staged-q", Kind: NodeKindExec, Title: "Staged queued node", PromptSpec: "echo staged"},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-staged: %v", err)
		}

		// 2. Staged 0-node queued run -> MUST NOT be pruned as a ghost run even past retentionSec.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, title, current_wave, total_waves, status, created_at)
			VALUES ('run-staged-empty', 'Staged empty run', 1, 0, 'queued', ?);`,
			startTime.Unix(),
		); err != nil {
			t.Fatalf("insert run-staged-empty: %v", err)
		}

		// 3. Terminal failed run containing a failed root and a blocked downstream queued node -> BOTH MUST be purged.
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-failed-blocked",
			Title: "Failed run with blocked queued child",
			Nodes: []NodeSpec{
				{ID: "n-fail-root", Kind: NodeKindExec, Title: "Failed root", PromptSpec: "exit 1"},
				{ID: "n-fail-blocked-q", Kind: NodeKindExec, Title: "Blocked queued child", PromptSpec: "echo child", DependsOn: []string{"n-fail-root"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-failed-blocked: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'failed', updated_at = ? WHERE id = 'n-fail-root';`,
			startTime.Unix(),
		); err != nil {
			t.Fatalf("mark n-fail-root failed: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'queued', updated_at = ? WHERE id = 'n-fail-blocked-q';`,
			startTime.Unix(),
		); err != nil {
			t.Fatalf("mark n-fail-blocked-q queued: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-failed-blocked';`,
			startTime.Unix(),
		); err != nil {
			t.Fatalf("mark run-failed-blocked failed: %v", err)
		}

		const retentionSec int64 = 24 * 3600
		clock.Advance(time.Duration(retentionSec+3600) * time.Second)

		purged, err := eng.PurgeExpiredNodesWithTTL(ctx, retentionSec)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL: %v", err)
		}
		wantPurged := []string{"n-fail-blocked-q", "n-fail-root"}
		if !slices.Equal(purged, wantPurged) {
			t.Fatalf("purged = %v, want %v", purged, wantPurged)
		}

		if _, err := eng.GetRun(ctx, "run-failed-blocked"); !errors.Is(err, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(run-failed-blocked) = %v, want ErrFlowRunNotFound", err)
		}

		rvStaged, err := eng.GetRun(ctx, "run-staged")
		if err != nil {
			t.Fatalf("GetRun(run-staged): %v", err)
		}
		if rvStaged.Status != "queued" || len(rvStaged.Nodes) != 1 || rvStaged.Nodes[0].ID != "n-staged-q" || rvStaged.Nodes[0].Status != "queued" {
			t.Fatalf("staged queued run unexpectedly modified: %+v", rvStaged)
		}

		rvStagedEmpty, err := eng.GetRun(ctx, "run-staged-empty")
		if err != nil {
			t.Fatalf("GetRun(run-staged-empty): %v", err)
		}
		if rvStagedEmpty.Status != "queued" || len(rvStagedEmpty.Nodes) != 0 {
			t.Fatalf("staged empty queued run unexpectedly modified: %+v", rvStagedEmpty)
		}
	})

	t.Run("sweep_preserves_updated_at_for_clean_full_run_purge", func(t *testing.T) {
		startTime := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		_, store, bus, ob, _ := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-same-ttl",
			Title: "Sweep then purge same TTL",
			Nodes: []NodeSpec{
				{ID: "n-step1", Kind: NodeKindExec, Title: "Step 1", PromptSpec: "echo 1"},
				{ID: "n-step2", Kind: NodeKindExec, Title: "Step 2", PromptSpec: "exit 1", DependsOn: []string{"n-step1"}},
				{ID: "n-step3", Kind: NodeKindExec, Title: "Step 3", PromptSpec: "echo 3", DependsOn: []string{"n-step2"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-same-ttl: %v", err)
		}
		origTS := startTime.Unix()
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'done', resolution_state = ?, updated_at = ? WHERE id = 'n-step1';`,
			ResolutionUnresolved, origTS,
		); err != nil {
			t.Fatalf("update n-step1: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'failed', resolution_state = ?, updated_at = ? WHERE id = 'n-step2';`,
			ResolutionUnresolved, origTS,
		); err != nil {
			t.Fatalf("update n-step2: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'queued', resolution_state = ?, updated_at = ? WHERE id = 'n-step3';`,
			ResolutionUnresolved, origTS,
		); err != nil {
			t.Fatalf("update n-step3: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-same-ttl';`,
			origTS,
		); err != nil {
			t.Fatalf("update run-same-ttl: %v", err)
		}

		const ttl int64 = 24 * 3600 // 86400s for both auto-dismiss and retention
		clock.Advance(time.Duration(ttl) * time.Second)

		swept, err := eng.SweepExpiredNodesWithTTL(ctx, ttl)
		if err != nil {
			t.Fatalf("SweepExpiredNodesWithTTL: %v", err)
		}
		if !slices.Equal(swept, []string{"n-step2"}) {
			t.Fatalf("swept = %v, want [n-step2]", swept)
		}
		assertNodeResolutionDB(t, store, "n-step2", ResolutionAutoDismissed)

		// updated_at MUST remain origTS (NOT clock.Now().Unix()) so sibling nodes expire together.
		var gotUpdatedAt int64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT updated_at FROM flow_nodes WHERE id = 'n-step2';`,
		).Scan(&gotUpdatedAt); err != nil {
			t.Fatalf("query n-step2 updated_at: %v", err)
		}
		if gotUpdatedAt != origTS {
			t.Fatalf("n-step2 updated_at = %d after sweep, want preserved %d (now=%d)", gotUpdatedAt, origTS, clock.Now().Unix())
		}

		// Immediately running PurgeExpiredNodesWithTTL at the same timestamp purges ALL 3 nodes and prunes the run cleanly.
		purged, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl)
		if err != nil {
			t.Fatalf("PurgeExpiredNodesWithTTL immediately after sweep: %v", err)
		}
		wantPurged := []string{"n-step1", "n-step2", "n-step3"}
		if !slices.Equal(purged, wantPurged) {
			t.Fatalf("purged = %v, want %v (no partial DAG mutilation)", purged, wantPurged)
		}
		if _, err := eng.GetRun(ctx, "run-same-ttl"); !errors.Is(err, ErrFlowRunNotFound) {
			t.Fatalf("GetRun(run-same-ttl) = %v, want ErrFlowRunNotFound", err)
		}
	})

	t.Run("event_bus_flow_progress_emitted_only_on_mutations", func(t *testing.T) {
		startTime := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
		clock := config.NewFakeClock(startTime)
		base, store, bus, ob, _ := setupFlowEnv(t, clock)
		eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		const originSID = "sess-origin-ev"
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                originSID,
			Title:             "Origin Event Session",
			Source:            "web",
			WorktreePath:      base,
			EngineID:          "eng",
			ModelID:           "mod",
			BehaviorProfileID: "prof",
			AttentionState:    "idle",
			UpdatedAt:         startTime.Unix(),
		}); err != nil {
			t.Fatalf("InsertSession %s: %v", originSID, err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:              "run-ev",
			OriginSessionID: strPtrFlow(originSID),
			Title:           "Event emission run",
			Nodes: []NodeSpec{
				{ID: "n-ev-fail", Kind: NodeKindExec, Title: "Expired failed", PromptSpec: "exit 1"},
				{ID: "n-ev-fresh", Kind: NodeKindExec, Title: "Fresher done", PromptSpec: "echo ok"},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-ev: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'failed', resolution_state = ?, updated_at = ? WHERE id = 'n-ev-fail';`,
			ResolutionUnresolved, startTime.Unix(),
		); err != nil {
			t.Fatalf("update n-ev-fail: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'done', updated_at = ? WHERE id = 'n-ev-fresh';`,
			startTime.Unix()+100,
		); err != nil {
			t.Fatalf("update n-ev-fresh: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'run-ev';`,
			startTime.Unix(),
		); err != nil {
			t.Fatalf("update run-ev: %v", err)
		}

		// Pre-existing 0-node expired terminal ghost run to verify ghost-only purge also emits flow_progress.
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at)
			VALUES ('run-ev-ghost', ?, 'Ghost run', 1, 0, 'completed', ?, ?);`,
			originSID, startTime.Unix(), startTime.Unix(),
		); err != nil {
			t.Fatalf("insert run-ev-ghost: %v", err)
		}

		sub := bus.Subscribe(64)
		defer sub.Close()
		drainBus := func() []notify.Event {
			var evs []notify.Event
			for {
				select {
				case ev := <-sub.C():
					evs = append(evs, ev)
				default:
					return evs
				}
			}
		}

		const ttl int64 = 24 * 3600

		// 1. Before TTL elapses: 0 mutations -> 0 EventBus events.
		clock.Advance(time.Duration(ttl-1) * time.Second)
		if swept, err := eng.SweepExpiredNodesWithTTL(ctx, ttl); err != nil || len(swept) != 0 {
			t.Fatalf("early SweepExpiredNodesWithTTL = (%v, %v), want empty", swept, err)
		}
		if evs := drainBus(); len(evs) != 0 {
			t.Fatalf("early sweep emitted %d events (%+v), want 0", len(evs), evs)
		}
		if purged, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl); err != nil || len(purged) != 0 {
			t.Fatalf("early PurgeExpiredNodesWithTTL = (%v, %v), want empty", purged, err)
		}
		if evs := drainBus(); len(evs) != 0 {
			t.Fatalf("early purge emitted %d events (%+v), want 0", len(evs), evs)
		}

		// 2. At exact TTL: sweep updates n-ev-fail -> 1 flow_progress event; repeat sweep -> 0 events.
		clock.Advance(1 * time.Second)
		swept, err := eng.SweepExpiredNodesWithTTL(ctx, ttl)
		if err != nil || !slices.Equal(swept, []string{"n-ev-fail"}) {
			t.Fatalf("SweepExpiredNodesWithTTL at TTL = (%v, %v), want [n-ev-fail]", swept, err)
		}
		sweepEvs := drainBus()
		if len(sweepEvs) != 1 {
			t.Fatalf("sweep emitted %d events (%+v), want 1", len(sweepEvs), sweepEvs)
		}
		if sweepEvs[0].Kind != "flow_progress" || sweepEvs[0].Payload != "run-ev" ||
			sweepEvs[0].SessionID != originSID || sweepEvs[0].CreatedAt != clock.Now().Unix() ||
			!strings.Contains(sweepEvs[0].Summary, "auto-dismissed") {
			t.Fatalf("unexpected sweep flow_progress event: %+v", sweepEvs[0])
		}
		if sweptAgain, err := eng.SweepExpiredNodesWithTTL(ctx, ttl); err != nil || len(sweptAgain) != 0 {
			t.Fatalf("repeat SweepExpiredNodesWithTTL = (%v, %v), want empty", sweptAgain, err)
		}
		if evs := drainBus(); len(evs) != 0 {
			t.Fatalf("no-op repeat sweep emitted %d events (%+v), want 0", len(evs), evs)
		}

		// 3. Purge deletes n-ev-fail (run-ev survives) and prunes 0-node run-ev-ghost -> 2 sorted flow_progress events; repeat -> 0 events.
		purged, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl)
		if err != nil || !slices.Equal(purged, []string{"n-ev-fail"}) {
			t.Fatalf("PurgeExpiredNodesWithTTL at TTL = (%v, %v), want [n-ev-fail]", purged, err)
		}
		purgeEvs := drainBus()
		if len(purgeEvs) != 2 {
			t.Fatalf("purge emitted %d events (%+v), want 2", len(purgeEvs), purgeEvs)
		}
		if purgeEvs[0].Kind != "flow_progress" || purgeEvs[0].Payload != "run-ev" ||
			purgeEvs[0].SessionID != originSID || purgeEvs[0].CreatedAt != clock.Now().Unix() ||
			!strings.Contains(purgeEvs[0].Summary, "purged expired nodes") {
			t.Fatalf("unexpected purge event[0]: %+v", purgeEvs[0])
		}
		if purgeEvs[1].Kind != "flow_progress" || purgeEvs[1].Payload != "run-ev-ghost" ||
			purgeEvs[1].CreatedAt != clock.Now().Unix() ||
			!strings.Contains(purgeEvs[1].Summary, "purged expired nodes") {
			t.Fatalf("unexpected purge event[1] (ghost run): %+v", purgeEvs[1])
		}
		if purgedAgain, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl); err != nil || len(purgedAgain) != 0 {
			t.Fatalf("repeat PurgeExpiredNodesWithTTL = (%v, %v), want empty", purgedAgain, err)
		}
		if evs := drainBus(); len(evs) != 0 {
			t.Fatalf("no-op repeat purge emitted %d events (%+v), want 0", len(evs), evs)
		}

		// 4. Advance 100s -> n-ev-fresh expires and prunes run-ev -> 1 flow_progress event; repeat -> 0 events.
		clock.Advance(100 * time.Second)
		purgedFinal, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl)
		if err != nil || !slices.Equal(purgedFinal, []string{"n-ev-fresh"}) {
			t.Fatalf("final PurgeExpiredNodesWithTTL = (%v, %v), want [n-ev-fresh]", purgedFinal, err)
		}
		finalEvs := drainBus()
		if len(finalEvs) != 1 || finalEvs[0].Kind != "flow_progress" || finalEvs[0].Payload != "run-ev" ||
			finalEvs[0].CreatedAt != clock.Now().Unix() || !strings.Contains(finalEvs[0].Summary, "purged expired nodes") {
			t.Fatalf("unexpected final purge events: %+v", finalEvs)
		}
		if purgedNone, err := eng.PurgeExpiredNodesWithTTL(ctx, ttl); err != nil || len(purgedNone) != 0 {
			t.Fatalf("post-final PurgeExpiredNodesWithTTL = (%v, %v), want empty", purgedNone, err)
		}
		if evs := drainBus(); len(evs) != 0 {
			t.Fatalf("post-final no-op purge emitted %d events (%+v), want 0", len(evs), evs)
		}
	})
}

func TestFlowOnRunTerminalOncePerRunEpochTriModal(t *testing.T) {
	ctx := context.Background()

	type terminalCall struct {
		ctxErr error
		rv     RunView
	}

	t.Run("multi_node_completion_fires_exactly_once_and_reentry_does_not_refire", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
		_, store, bus, ob, _ := setupFlowEnv(t, clock)

		var mu sync.Mutex
		var calls []terminalCall
		runner := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Summary: "done-" + req.NodeID}, nil
			},
		}
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(runner),
			WithOnRunTerminal(func(cbCtx context.Context, rv RunView) {
				mu.Lock()
				calls = append(calls, terminalCall{ctxErr: cbCtx.Err(), rv: rv})
				mu.Unlock()
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-term-3-ok",
			Title: "3-node completion",
			Nodes: []NodeSpec{
				{ID: "n-ok-1", Kind: NodeKindAgent, Title: "Step 1"},
				{ID: "n-ok-2", Kind: NodeKindAgent, Title: "Step 2", DependsOn: []string{"n-ok-1"}},
				{ID: "n-ok-3", Kind: NodeKindAgent, Title: "Step 3", DependsOn: []string{"n-ok-2"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-term-3-ok")
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" || rv.FinishedAt == nil {
			t.Fatalf("ExecuteRun status/finished = (%q, %v), want (completed, non-nil)", rv.Status, rv.FinishedAt)
		}

		mu.Lock()
		gotCalls := slices.Clone(calls)
		mu.Unlock()
		if len(gotCalls) != 1 {
			t.Fatalf("OnRunTerminal fire count = %d, want exactly 1 (never per node)", len(gotCalls))
		}
		if gotCalls[0].ctxErr != nil {
			t.Fatalf("OnRunTerminal cbCtx.Err() = %v, want nil", gotCalls[0].ctxErr)
		}
		if gotCalls[0].rv.ID != "run-term-3-ok" || gotCalls[0].rv.Status != "completed" || gotCalls[0].rv.FinishedAt == nil || len(gotCalls[0].rv.Nodes) != 3 {
			t.Fatalf("OnRunTerminal RunView = %+v, want completed 3-node run-term-3-ok", gotCalls[0].rv)
		}
		for _, nv := range gotCalls[0].rv.Nodes {
			if nv.Status != "done" {
				t.Fatalf("OnRunTerminal node %s status = %q, want done", nv.ID, nv.Status)
			}
		}

		// Re-entry via ResumeRun and ExecuteRun on the same engine MUST NOT fire again.
		if err := eng.ResumeRun(ctx, "run-term-3-ok"); err != nil {
			t.Fatalf("ResumeRun on completed run: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, "run-term-3-ok"); err != nil {
			t.Fatalf("ExecuteRun re-entry on completed run: %v", err)
		}
		mu.Lock()
		afterReentry := len(calls)
		mu.Unlock()
		if afterReentry != 1 {
			t.Fatalf("OnRunTerminal fire count after same-engine re-entry = %d, want 1", afterReentry)
		}

		// Restarted engine instance on the same DB MUST NOT fire on already-completed run.
		var restartFires atomic.Int32
		restartedEng, err := NewFlowEngine(store,
			WithClock(clock),
			WithAgentRunner(runner),
			WithOnRunTerminal(func(_ context.Context, _ RunView) {
				restartFires.Add(1)
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine restarted: %v", err)
		}
		if err := restartedEng.ResumeRun(ctx, "run-term-3-ok"); err != nil {
			t.Fatalf("restarted ResumeRun: %v", err)
		}
		if _, err := restartedEng.ExecuteRun(ctx, "run-term-3-ok"); err != nil {
			t.Fatalf("restarted ExecuteRun: %v", err)
		}
		if got := restartFires.Load(); got != 0 {
			t.Fatalf("restarted engine OnRunTerminal count = %d, want 0", got)
		}
	})

	t.Run("multi_node_terminal_failure_fires_once_and_reopen_resume_does_not_refire", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
		_, store, bus, ob, _ := setupFlowEnv(t, clock)

		var mu sync.Mutex
		var calls []terminalCall
		nodeFailErr := errors.New("boom on node 2")
		runner := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "n-fail-2" {
					return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: nodeFailErr.Error()}, nodeFailErr
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
			},
		}
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(runner),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		eng.SetOnRunTerminal(func(cbCtx context.Context, rv RunView) {
			mu.Lock()
			calls = append(calls, terminalCall{ctxErr: cbCtx.Err(), rv: rv})
			mu.Unlock()
		})

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-term-3-fail",
			Title: "3-node terminal failure",
			Nodes: []NodeSpec{
				{ID: "n-fail-1", Kind: NodeKindAgent, Title: "Step 1"},
				{ID: "n-fail-2", Kind: NodeKindAgent, Title: "Step 2", DependsOn: []string{"n-fail-1"}},
				{ID: "n-fail-3", Kind: NodeKindAgent, Title: "Step 3", DependsOn: []string{"n-fail-2"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, execErr := eng.ExecuteRun(ctx, "run-term-3-fail")
		if execErr == nil {
			t.Fatal("ExecuteRun on failing DAG returned nil error, want non-nil")
		}
		if rv.Status != "failed" || rv.FinishedAt == nil {
			t.Fatalf("ExecuteRun status/finished = (%q, %v), want (failed, non-nil)", rv.Status, rv.FinishedAt)
		}
		executed, cerr := store.CountExecutedFlowNodes(ctx, "run-term-3-fail")
		if cerr != nil || executed != 2 {
			t.Fatalf("CountExecutedFlowNodes = (%d, %v), want (2, nil)", executed, cerr)
		}

		mu.Lock()
		gotCalls := slices.Clone(calls)
		mu.Unlock()
		if len(gotCalls) != 1 {
			t.Fatalf("OnRunTerminal fire count on failure = %d, want 1", len(gotCalls))
		}
		if gotCalls[0].rv.ID != "run-term-3-fail" || gotCalls[0].rv.Status != "failed" || gotCalls[0].rv.FinishedAt == nil {
			t.Fatalf("OnRunTerminal RunView = %+v, want failed run-term-3-fail", gotCalls[0].rv)
		}

		// ResumeRun and ExecuteRun re-entry MUST NOT fire again.
		if err := eng.ResumeRun(ctx, "run-term-3-fail"); err != nil {
			t.Fatalf("ResumeRun on failed run: %v", err)
		}
		if _, err := eng.ExecuteRun(ctx, "run-term-3-fail"); err == nil {
			t.Fatal("ExecuteRun re-entry on failed run returned nil error, want non-nil")
		}

		// Reopening the failed run via AddNodes and resuming MUST NOT fire a second time for the same run_id.
		if _, _, err := eng.AddNodes(ctx, "run-term-3-fail", []NodeSpec{
			{ID: "n-fail-extra", Kind: NodeKindAgent, Title: "Independent extra"},
		}, nil); err != nil {
			t.Fatalf("AddNodes on failed run: %v", err)
		}
		if err := eng.ResumeRun(ctx, "run-term-3-fail"); err != nil {
			t.Fatalf("ResumeRun after AddNodes: %v", err)
		}

		mu.Lock()
		finalCount := len(calls)
		mu.Unlock()
		if finalCount != 1 {
			t.Fatalf("OnRunTerminal fire count after resume/reopen = %d, want 1", finalCount)
		}
	})

	t.Run("canceled_and_zero_executed_nodes_never_fire", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
		_, store, bus, ob, _ := setupFlowEnv(t, clock)

		var fires atomic.Int32

		// Case A: CancelRun while node 1 is blocked (0 executed nodes, status='cancelled').
		aEntered := make(chan struct{})
		aRunner := &barrierAgentRunner{
			fn: func(nctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				close(aEntered)
				<-nctx.Done()
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: nctx.Err().Error()}, nctx.Err()
			},
		}
		engA, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(aRunner),
			WithOnRunTerminal(func(_ context.Context, _ RunView) { fires.Add(1) }),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine A: %v", err)
		}
		if _, err := engA.CreateRun(ctx, RunSpec{
			ID:    "run-term-cancel-0",
			Title: "cancel with 0 executed",
			Nodes: []NodeSpec{{ID: "n-c0", Kind: NodeKindAgent, Title: "Blocked"}},
		}); err != nil {
			t.Fatalf("CreateRun run-term-cancel-0: %v", err)
		}
		aDone := make(chan error, 1)
		go func() {
			_, rerr := engA.ExecuteRun(ctx, "run-term-cancel-0")
			aDone <- rerr
		}()
		<-aEntered
		if err := engA.CancelRun(ctx, "run-term-cancel-0"); err != nil {
			t.Fatalf("CancelRun run-term-cancel-0: %v", err)
		}
		if rerr := <-aDone; !errors.Is(rerr, context.Canceled) {
			t.Fatalf("ExecuteRun canceled err = %v, want context.Canceled", rerr)
		}
		if cnt, cerr := store.CountExecutedFlowNodes(ctx, "run-term-cancel-0"); cerr != nil || cnt != 0 {
			t.Fatalf("CountExecutedFlowNodes(run-term-cancel-0) = (%d, %v), want (0, nil)", cnt, cerr)
		}

		// Case B: CancelRun after node 1 finished (status='cancelled' != completed/failed -> must NOT fire).
		bEntered := make(chan struct{})
		bRunner := &barrierAgentRunner{
			fn: func(nctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				if req.NodeID == "n-c1-b" {
					close(bEntered)
					<-nctx.Done()
					return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: nctx.Err().Error()}, nctx.Err()
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
			},
		}
		engB, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(bRunner),
			WithOnRunTerminal(func(_ context.Context, _ RunView) { fires.Add(1) }),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine B: %v", err)
		}
		if _, err := engB.CreateRun(ctx, RunSpec{
			ID:    "run-term-cancel-1",
			Title: "cancel after 1 executed",
			Nodes: []NodeSpec{
				{ID: "n-c1-a", Kind: NodeKindAgent, Title: "Done first"},
				{ID: "n-c1-b", Kind: NodeKindAgent, Title: "Blocked second", DependsOn: []string{"n-c1-a"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-term-cancel-1: %v", err)
		}
		bDone := make(chan error, 1)
		go func() {
			_, rerr := engB.ExecuteRun(ctx, "run-term-cancel-1")
			bDone <- rerr
		}()
		<-bEntered
		if err := engB.CancelRun(ctx, "run-term-cancel-1"); err != nil {
			t.Fatalf("CancelRun run-term-cancel-1: %v", err)
		}
		if rerr := <-bDone; !errors.Is(rerr, context.Canceled) {
			t.Fatalf("ExecuteRun B canceled err = %v, want context.Canceled", rerr)
		}
		if cnt, cerr := store.CountExecutedFlowNodes(ctx, "run-term-cancel-1"); cerr != nil || cnt != 1 {
			t.Fatalf("CountExecutedFlowNodes(run-term-cancel-1) = (%d, %v), want (1, nil)", cnt, cerr)
		}

		// Case C: Parent context canceled while sole node is running -> status='failed' but 0 executed nodes -> must NOT fire.
		cEntered := make(chan struct{})
		cRunner := &barrierAgentRunner{
			fn: func(nctx context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				close(cEntered)
				<-nctx.Done()
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: nctx.Err().Error()}, nctx.Err()
			},
		}
		engC, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(cRunner),
			WithOnRunTerminal(func(_ context.Context, _ RunView) { fires.Add(1) }),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine C: %v", err)
		}
		if _, err := engC.CreateRun(ctx, RunSpec{
			ID:    "run-term-ctxcancel-0",
			Title: "ctx cancel with 0 executed",
			Nodes: []NodeSpec{{ID: "n-cc0", Kind: NodeKindAgent, Title: "Blocked"}},
		}); err != nil {
			t.Fatalf("CreateRun run-term-ctxcancel-0: %v", err)
		}
		runCtx, runCancel := context.WithCancel(ctx)
		type runResult struct {
			rv  RunView
			err error
		}
		cDone := make(chan runResult, 1)
		go func() {
			rv, rerr := engC.ExecuteRun(runCtx, "run-term-ctxcancel-0")
			cDone <- runResult{rv: rv, err: rerr}
		}()
		<-cEntered
		runCancel()
		resC := <-cDone
		if !errors.Is(resC.err, context.Canceled) {
			t.Fatalf("run-term-ctxcancel-0 err = %v, want context.Canceled", resC.err)
		}
		if resC.rv.Status != "failed" {
			t.Fatalf("run-term-ctxcancel-0 status = %q, want failed", resC.rv.Status)
		}
		if cnt, cerr := store.CountExecutedFlowNodes(ctx, "run-term-ctxcancel-0"); cerr != nil || cnt != 0 {
			t.Fatalf("CountExecutedFlowNodes(run-term-ctxcancel-0) = (%d, %v), want (0, nil)", cnt, cerr)
		}

		// Case D: All nodes skipped before execution -> status='completed' with 0 executed nodes -> must NOT fire.
		if _, err := engA.CreateRun(ctx, RunSpec{
			ID:    "run-term-all-skip",
			Title: "all skipped",
			Nodes: []NodeSpec{
				{ID: "n-sk-1", Kind: NodeKindAgent, Title: "Skipped 1"},
				{ID: "n-sk-2", Kind: NodeKindAgent, Title: "Skipped 2", DependsOn: []string{"n-sk-1"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-term-all-skip: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'skipped', completed_order = 1 WHERE run_id = 'run-term-all-skip';`,
		); err != nil {
			t.Fatalf("mark nodes skipped: %v", err)
		}
		if err := engA.ResumeRun(ctx, "run-term-all-skip"); err != nil {
			t.Fatalf("ResumeRun all-skipped: %v", err)
		}
		rvSkip, err := engA.GetRun(ctx, "run-term-all-skip")
		if err != nil {
			t.Fatalf("GetRun run-term-all-skip: %v", err)
		}
		if rvSkip.Status != "completed" {
			t.Fatalf("run-term-all-skip status = %q, want completed", rvSkip.Status)
		}
		if cnt, cerr := store.CountExecutedFlowNodes(ctx, "run-term-all-skip"); cerr != nil || cnt != 0 {
			t.Fatalf("CountExecutedFlowNodes(run-term-all-skip) = (%d, %v), want (0, nil)", cnt, cerr)
		}

		if got := fires.Load(); got != 0 {
			t.Fatalf("OnRunTerminal fire count across canceled/0-executed runs = %d, want 0", got)
		}
	})

	t.Run("resume_fast_path_fires_once_and_set_nil_disables", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC))
		_, store, bus, ob, _ := setupFlowEnv(t, clock)

		var fires atomic.Int32
		var nilEng *FlowEngine
		nilEng.SetOnRunTerminal(func(_ context.Context, _ RunView) { fires.Add(1) })

		runner := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
			},
		}
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithAgentRunner(runner),
			WithOnRunTerminal(func(_ context.Context, rv RunView) {
				if rv.Status == "completed" {
					fires.Add(1)
				}
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-term-fast",
			Title: "resume fast path",
			Nodes: []NodeSpec{
				{ID: "n-fast-1", Kind: NodeKindAgent, Title: "Done"},
				{ID: "n-fast-2", Kind: NodeKindAgent, Title: "Skipped", DependsOn: []string{"n-fast-1"}},
			},
		}); err != nil {
			t.Fatalf("CreateRun run-term-fast: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'done', completed_order = 1 WHERE id = 'n-fast-1';`,
		); err != nil {
			t.Fatalf("mark n-fast-1 done: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'skipped', completed_order = 2 WHERE id = 'n-fast-2';`,
		); err != nil {
			t.Fatalf("mark n-fast-2 skipped: %v", err)
		}

		if err := eng.ResumeRun(ctx, "run-term-fast"); err != nil {
			t.Fatalf("ResumeRun fast path: %v", err)
		}
		if err := eng.ResumeRun(ctx, "run-term-fast"); err != nil {
			t.Fatalf("ResumeRun fast path repeat: %v", err)
		}
		if got := fires.Load(); got != 1 {
			t.Fatalf("fast-path OnRunTerminal fire count = %d, want 1", got)
		}

		// Clearing callback via SetOnRunTerminal(nil) stops further invocations.
		eng.SetOnRunTerminal(nil)
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-term-after-clear",
			Title: "after clear",
			Nodes: []NodeSpec{{ID: "n-ac-1", Kind: NodeKindAgent, Title: "Single"}},
		}); err != nil {
			t.Fatalf("CreateRun run-term-after-clear: %v", err)
		}
		rvAfter, err := eng.ExecuteRun(ctx, "run-term-after-clear")
		if err != nil || rvAfter.Status != "completed" {
			t.Fatalf("ExecuteRun after clear = (%+v, %v), want completed/nil", rvAfter, err)
		}
		if got := fires.Load(); got != 1 {
			t.Fatalf("OnRunTerminal fire count after SetOnRunTerminal(nil) = %d, want 1", got)
		}
	})
}

func TestACPAgentNodeRunnerEffortOverrideEscalationTriModal(t *testing.T) {
	ctx := context.Background()

	t.Run("initial_attempt_leaves_effort_override_empty", func(t *testing.T) {
		efforts := []string{"", "   ", "low", "medium", "high", "xhigh", "max"}
		for _, baseEffort := range efforts {
			for _, tc := range []struct {
				name    string
				attempt int
				strikes int
			}{
				{name: "zero_zero", attempt: 0, strikes: 0},
				{name: "neg_zero", attempt: -1, strikes: 0},
			} {
				var captured acp.TurnRequest
				fakeMgr := &recordingDeletableManager{
					runTurnFn: func(_ context.Context, req acp.TurnRequest) (acp.TurnResult, error) {
						captured = req
						return acp.TurnResult{SessionID: req.SessionID, AssistantText: "ok"}, nil
					},
				}
				runner := &ACPAgentNodeRunner{
					acp: fakeMgr,
					Build: func(req AgentNodeRequest) acp.SessionConfig {
						return acp.SessionConfig{SessionID: req.SessionID, Effort: baseEffort}
					},
				}
				if _, err := runner.RunAgentNode(ctx, AgentNodeRequest{
					SessionID: "flow:init:" + tc.name,
					Prompt:    "initial work",
					Attempt:   tc.attempt,
					Strikes:   tc.strikes,
				}); err != nil {
					t.Fatalf("RunAgentNode(%q, %s): %v", baseEffort, tc.name, err)
				}
				if captured.EffortOverride != "" {
					t.Fatalf("EffortOverride(%q, %s) = %q, want empty", baseEffort, tc.name, captured.EffortOverride)
				}
				if captured.TurnSeq != tc.attempt+1 {
					t.Fatalf("TurnSeq(%q, %s) = %d, want %d", baseEffort, tc.name, captured.TurnSeq, tc.attempt+1)
				}
			}
		}
	})

	t.Run("retry_and_repair_turns_escalate_effort_ladder", func(t *testing.T) {
		ladderCases := []struct {
			baseEffort string
			want       string
		}{
			{baseEffort: "", want: "high"},
			{baseEffort: "   ", want: "high"},
			{baseEffort: "low", want: "medium"},
			{baseEffort: "medium", want: "high"},
			{baseEffort: "high", want: "xhigh"},
			{baseEffort: "xhigh", want: "max"},
			{baseEffort: "max", want: "max"},
			{baseEffort: "unknown", want: "high"},
		}
		triggers := []struct {
			name    string
			attempt int
			strikes int
		}{
			{name: "attempt_only", attempt: 1, strikes: 0},
			{name: "strikes_only", attempt: 0, strikes: 1},
			{name: "repair_both", attempt: 2, strikes: 2},
		}
		for _, lc := range ladderCases {
			for _, tr := range triggers {
				var captured acp.TurnRequest
				fakeMgr := &recordingDeletableManager{
					runTurnFn: func(_ context.Context, req acp.TurnRequest) (acp.TurnResult, error) {
						captured = req
						return acp.TurnResult{SessionID: req.SessionID, AssistantText: "repaired"}, nil
					},
				}
				runner := &ACPAgentNodeRunner{
					acp: fakeMgr,
					Build: func(req AgentNodeRequest) acp.SessionConfig {
						return acp.SessionConfig{SessionID: req.SessionID, Effort: lc.baseEffort}
					},
				}
				if _, err := runner.RunAgentNode(ctx, AgentNodeRequest{
					SessionID: "flow:repair:" + tr.name,
					Prompt:    "repair failure",
					Attempt:   tr.attempt,
					Strikes:   tr.strikes,
				}); err != nil {
					t.Fatalf("RunAgentNode(base=%q, %s): %v", lc.baseEffort, tr.name, err)
				}
				if captured.EffortOverride != lc.want {
					t.Fatalf("EffortOverride(base=%q, %s) = %q, want %q", lc.baseEffort, tr.name, captured.EffortOverride, lc.want)
				}
				if captured.TurnSeq != tr.attempt+1 {
					t.Fatalf("TurnSeq(base=%q, %s) = %d, want %d", lc.baseEffort, tr.name, captured.TurnSeq, tr.attempt+1)
				}
			}
		}
	})

	t.Run("exec_auto_repair_flow_escalates_effort_and_fires_on_run_terminal_once", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)

		markerPath := filepath.Join(base, "repaired.ok")
		var turnMu sync.Mutex
		var capturedTurns []acp.TurnRequest
		fakeMgr := &recordingDeletableManager{
			runTurnFn: func(_ context.Context, req acp.TurnRequest) (acp.TurnResult, error) {
				turnMu.Lock()
				capturedTurns = append(capturedTurns, req)
				turnMu.Unlock()
				if strings.HasSuffix(req.SessionID, "-repair") {
					if err := os.WriteFile(markerPath, []byte("fixed\n"), 0o600); err != nil {
						return acp.TurnResult{}, err
					}
				}
				return acp.TurnResult{SessionID: req.SessionID, AssistantText: "ok"}, nil
			},
		}
		acpRunner := &ACPAgentNodeRunner{
			acp: fakeMgr,
			Build: func(req AgentNodeRequest) acp.SessionConfig {
				return acp.SessionConfig{
					SessionID:    req.SessionID,
					WorktreePath: req.WorktreePath,
					Effort:       "medium",
				}
			},
		}

		var terminalFires atomic.Int32
		localExec := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithBackend(localExec),
			WithAgentRunner(acpRunner),
			WithAutoRepair(true),
			WithOnRunTerminal(func(_ context.Context, rv RunView) {
				if rv.ID == "run-escalate-flow" && rv.Status == "completed" {
					terminalFires.Add(1)
				}
			}),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-escalate-flow",
			Title: "3-node flow with auto-repair escalation",
			Nodes: []NodeSpec{
				{ID: "n-init-ag", Kind: NodeKindAgent, Title: "Initial agent"},
				{
					ID:         "n-flaky-ex",
					Kind:       NodeKindExec,
					Title:      "Flaky gate",
					PromptSpec: fmt.Sprintf("test -f %q", markerPath),
					DependsOn:  []string{"n-init-ag"},
				},
				{
					ID:         "n-final-ex",
					Kind:       NodeKindExec,
					Title:      "Final check",
					PromptSpec: "true",
					DependsOn:  []string{"n-flaky-ex"},
				},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-escalate-flow")
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("run status = %q, want completed", rv.Status)
		}
		if got := terminalFires.Load(); got != 1 {
			t.Fatalf("OnRunTerminal fire count = %d, want 1", got)
		}

		turnMu.Lock()
		gotTurns := slices.Clone(capturedTurns)
		turnMu.Unlock()
		if len(gotTurns) != 2 {
			t.Fatalf("ACP turns = %d, want 2 (1 initial + 1 repair)", len(gotTurns))
		}
		if gotTurns[0].SessionID != "flow:run-escalate-flow:n-init-ag" || gotTurns[0].EffortOverride != "" {
			t.Fatalf("initial turn = (sid=%q effort=%q), want (flow:run-escalate-flow:n-init-ag, empty)", gotTurns[0].SessionID, gotTurns[0].EffortOverride)
		}
		if gotTurns[1].SessionID != "flow:run-escalate-flow:n-flaky-ex-repair" || gotTurns[1].EffortOverride != "high" {
			t.Fatalf("repair turn = (sid=%q effort=%q), want (flow:run-escalate-flow:n-flaky-ex-repair, high)", gotTurns[1].SessionID, gotTurns[1].EffortOverride)
		}
	})
}

func assertNodeModelRouting(t *testing.T, label string, nv NodeView, wantEngine, wantModel, wantEffort, wantFallbackEngine, wantFallbackModel, wantFallbackEffort string) {
	t.Helper()
	if nv.EngineID != wantEngine ||
		nv.ModelID != wantModel ||
		nv.Effort != wantEffort ||
		nv.FallbackEngineID != wantFallbackEngine ||
		nv.FallbackModelID != wantFallbackModel ||
		nv.FallbackEffort != wantFallbackEffort {
		t.Fatalf("%s model routing = (engine=%q model=%q effort=%q fb_engine=%q fb_model=%q fb_effort=%q), want (%q %q %q %q %q %q)",
			label,
			nv.EngineID, nv.ModelID, nv.Effort,
			nv.FallbackEngineID, nv.FallbackModelID, nv.FallbackEffort,
			wantEngine, wantModel, wantEffort,
			wantFallbackEngine, wantFallbackModel, wantFallbackEffort,
		)
	}
}

func TestFlowNodeModelAndFallbackPersistenceAndValidation(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	_, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()

	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// Invalid Effort / FallbackEffort on CreateRun must fail with ErrInvalidNodeSpec and leave zero rows.
	invalidCreateCases := []struct {
		name string
		node NodeSpec
	}{
		{
			name: "invalid_effort",
			node: NodeSpec{ID: "n-bad-eff", Kind: NodeKindAgent, Effort: "turbo"},
		},
		{
			name: "invalid_fallback_effort",
			node: NodeSpec{ID: "n-bad-fbeff", Kind: NodeKindAgent, Effort: "high", FallbackEffort: "turbo"},
		},
		{
			name: "whitespace_effort",
			node: NodeSpec{ID: "n-ws-eff", Kind: NodeKindAgent, Effort: "   "},
		},
		{
			name: "uppercase_fallback_effort",
			node: NodeSpec{ID: "n-uc-fbeff", Kind: NodeKindAgent, FallbackEffort: "HIGH"},
		},
	}
	for _, tc := range invalidCreateCases {
		if _, cerr := eng.CreateRun(ctx, RunSpec{
			ID:    "run-bad-" + tc.name,
			Title: tc.name,
			Nodes: []NodeSpec{tc.node},
		}); !errors.Is(cerr, ErrInvalidNodeSpec) {
			t.Fatalf("CreateRun(%s) err = %v, want ErrInvalidNodeSpec", tc.name, cerr)
		}
	}
	for _, tbl := range []string{"flow_runs", "flow_nodes", "flow_edges", "flow_node_meta"} {
		assertTableCount(t, store, tbl, 0)
	}

	created, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-model-persist",
		Title: "model fallback persistence",
		Nodes: []NodeSpec{
			{
				ID:               "n-create-1",
				Kind:             NodeKindAgent,
				Title:            "Primary routed agent",
				PromptSpec:       "implement step 1",
				EngineID:         " eng-primary ",
				ModelID:          " mod-primary ",
				Effort:           "high",
				FallbackEngineID: " eng-fallback ",
				FallbackModelID:  " mod-fallback ",
				FallbackEffort:   "medium",
			},
			{
				ID:         "n-create-default",
				Kind:       NodeKindAgent,
				Title:      "Default routed agent",
				PromptSpec: "implement step 2",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun valid: %v", err)
	}

	byID := make(map[string]NodeView, len(created.Nodes))
	for _, nv := range created.Nodes {
		byID[nv.ID] = nv
	}
	assertNodeModelRouting(t, "CreateRun n-create-1", byID["n-create-1"], "eng-primary", "mod-primary", "high", "eng-fallback", "mod-fallback", "medium")
	assertNodeModelRouting(t, "CreateRun n-create-default", byID["n-create-default"], "", "", "", "", "", "")

	// Invalid Effort / FallbackEffort on AddNodes must fail atomically with ErrInvalidNodeSpec and insert zero new rows.
	invalidAddCases := []struct {
		name  string
		nodes []NodeSpec
	}{
		{
			name: "invalid_effort_with_valid_sibling",
			nodes: []NodeSpec{
				{ID: "n-add-ok-sib", Kind: NodeKindAgent, EngineID: "eng-a", Effort: "low"},
				{ID: "n-add-bad-eff", Kind: NodeKindAgent, Effort: "turbo"},
			},
		},
		{
			name: "invalid_fallback_effort",
			nodes: []NodeSpec{
				{ID: "n-add-bad-fbeff", Kind: NodeKindAgent, Effort: "medium", FallbackEffort: "turbo"},
			},
		},
	}
	for _, tc := range invalidAddCases {
		_, injected, aerr := eng.AddNodes(ctx, "run-model-persist", tc.nodes, nil)
		if !errors.Is(aerr, ErrInvalidNodeSpec) || injected {
			t.Fatalf("AddNodes(%s) = (injected=%v, err=%v), want (false, ErrInvalidNodeSpec)", tc.name, injected, aerr)
		}
	}
	assertTableCount(t, store, "flow_runs", 1)
	assertTableCount(t, store, "flow_nodes", 2)
	assertTableCount(t, store, "flow_edges", 0)
	assertTableCount(t, store, "flow_node_meta", 2)

	added, injected, err := eng.AddNodes(ctx, "run-model-persist", []NodeSpec{
		{
			ID:               "n-added-1",
			Kind:             NodeKindAgent,
			Title:            "Added routed agent",
			PromptSpec:       "implement step 3",
			DependsOn:        []string{"n-create-1"},
			EngineID:         " eng-added ",
			ModelID:          " mod-added ",
			Effort:           "xhigh",
			FallbackEngineID: " eng-added-fb ",
			FallbackModelID:  " mod-added-fb ",
			FallbackEffort:   "low",
		},
		{
			ID:               "n-added-max",
			Kind:             NodeKindAgent,
			Title:            "Added max effort agent",
			PromptSpec:       "implement step 4",
			EngineID:         "eng-max",
			ModelID:          "mod-max",
			Effort:           "max",
			FallbackEngineID: "eng-max-fb",
			FallbackModelID:  "mod-max-fb",
			FallbackEffort:   "medium",
		},
	}, nil)
	if err != nil || injected {
		t.Fatalf("AddNodes valid = (injected=%v, err=%v), want (false, nil)", injected, err)
	}
	if len(added.Nodes) != 4 {
		t.Fatalf("AddNodes node count = %d, want 4", len(added.Nodes))
	}

	// Reload through a fresh FlowEngine instance to verify full SQLite persistence of all 6 fields.
	restarted, err := NewFlowEngine(store, WithClock(clock))
	if err != nil {
		t.Fatalf("NewFlowEngine restarted: %v", err)
	}
	reloaded, err := restarted.GetRun(ctx, "run-model-persist")
	if err != nil {
		t.Fatalf("GetRun after restart: %v", err)
	}
	reloadedByID := make(map[string]NodeView, len(reloaded.Nodes))
	for _, nv := range reloaded.Nodes {
		reloadedByID[nv.ID] = nv
	}
	assertNodeModelRouting(t, "GetRun n-create-1", reloadedByID["n-create-1"], "eng-primary", "mod-primary", "high", "eng-fallback", "mod-fallback", "medium")
	assertNodeModelRouting(t, "GetRun n-create-default", reloadedByID["n-create-default"], "", "", "", "", "", "")
	assertNodeModelRouting(t, "GetRun n-added-1", reloadedByID["n-added-1"], "eng-added", "mod-added", "xhigh", "eng-added-fb", "mod-added-fb", "low")
	assertNodeModelRouting(t, "GetRun n-added-max", reloadedByID["n-added-max"], "eng-max", "mod-max", "max", "eng-max-fb", "mod-max-fb", "medium")
}

func assertAgentRequestRouting(t *testing.T, label string, req AgentNodeRequest, wantEngine, wantModel, wantEffort, wantFallbackEngine, wantFallbackModel, wantFallbackEffort string) {
	t.Helper()
	if req.EngineID != wantEngine ||
		req.ModelID != wantModel ||
		req.Effort != wantEffort ||
		req.FallbackEngineID != wantFallbackEngine ||
		req.FallbackModelID != wantFallbackModel ||
		req.FallbackEffort != wantFallbackEffort {
		t.Fatalf("%s AgentNodeRequest routing = (engine=%q model=%q effort=%q fb_engine=%q fb_model=%q fb_effort=%q), want (%q %q %q %q %q %q)",
			label,
			req.EngineID, req.ModelID, req.Effort,
			req.FallbackEngineID, req.FallbackModelID, req.FallbackEffort,
			wantEngine, wantModel, wantEffort,
			wantFallbackEngine, wantFallbackModel, wantFallbackEffort,
		)
	}
}

func TestFlowAgentNodePassesModelFallbackAndStrikes(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	ctx := context.Background()
	now := clock.Now().Unix()
	for _, proj := range []struct {
		id       string
		monogram string
	}{
		{id: "proj-a", monogram: "PJA"},
		{id: "proj-b", monogram: "PJB"},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
			VALUES (?, ?, 'app', ?, ?, 'aqua', ?);`,
			proj.id, proj.monogram, proj.id, filepath.Join(base, proj.id), now,
		); err != nil {
			t.Fatalf("insert project %s: %v", proj.id, err)
		}
	}

	var (
		mu       sync.Mutex
		captured []AgentNodeRequest
	)
	runner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			mu.Lock()
			captured = append(captured, req)
			callNum := len(captured)
			mu.Unlock()
			if req.NodeID == "ag-routed" && callNum <= 2 {
				err := fmt.Errorf("agent attempt %d failed", callNum)
				return AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: err.Error()}, err
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}

	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-agent-routing",
		Title: "agent model fallback and strikes",
		Nodes: []NodeSpec{
			{
				ID:               "ag-routed",
				Kind:             NodeKindAgent,
				ProjectID:        "proj-a",
				Title:            "Routed agent",
				PromptSpec:       "implement routed feature",
				EngineID:         "eng-alpha",
				ModelID:          "mod-alpha-1",
				Effort:           "high",
				FallbackEngineID: "eng-beta",
				FallbackModelID:  "mod-beta-1",
				FallbackEffort:   "medium",
			},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	rv1, err := eng.ExecuteRun(ctx, "run-agent-routing")
	if err == nil || rv1.Status != "failed" {
		t.Fatalf("ExecuteRun attempt 1 = (status=%q err=%v), want (failed, non-nil)", rv1.Status, err)
	}
	if rv1.Nodes[0].ConsecutiveGateFailures != 1 {
		t.Fatalf("ConsecutiveGateFailures after strike 1 = %d, want 1", rv1.Nodes[0].ConsecutiveGateFailures)
	}

	// Retry across a fresh FlowEngine (empty nodeMeta) to verify SQLite hydration of all 6 fields + Strikes.
	restarted, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine restarted: %v", err)
	}
	nv2, err := restarted.RetryNode(ctx, "run-agent-routing", "ag-routed")
	if err == nil || nv2.Status != "failed" || nv2.ConsecutiveGateFailures != 2 {
		t.Fatalf("RetryNode strike 2 = (status=%q strikes=%d err=%v), want (failed, 2, non-nil)", nv2.Status, nv2.ConsecutiveGateFailures, err)
	}

	nv3, err := restarted.RetryNode(ctx, "run-agent-routing", "ag-routed")
	if err != nil || nv3.Status != "done" || nv3.ResolutionState != ResolutionSuperseded || nv3.ConsecutiveGateFailures != 2 {
		t.Fatalf("RetryNode strike 3 = (status=%q res=%q strikes=%d err=%v), want (done, superseded, 2, nil)",
			nv3.Status, nv3.ResolutionState, nv3.ConsecutiveGateFailures, err)
	}

	// Add a new routed agent node via AddNodes and execute it on another fresh engine instance.
	if _, _, err := restarted.AddNodes(ctx, "run-agent-routing", []NodeSpec{
		{
			ID:               "ag-added-routed",
			Kind:             NodeKindAgent,
			ProjectID:        "proj-b",
			Title:            "Added routed agent",
			PromptSpec:       "implement added feature",
			DependsOn:        []string{"ag-routed"},
			EngineID:         "eng-gamma",
			ModelID:          "mod-gamma-1",
			Effort:           "xhigh",
			FallbackEngineID: "eng-delta",
			FallbackModelID:  "mod-delta-1",
			FallbackEffort:   "low",
		},
	}, nil); err != nil {
		t.Fatalf("AddNodes ag-added-routed: %v", err)
	}
	restarted2, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine restarted2: %v", err)
	}
	if err := restarted2.ResumeRun(ctx, "run-agent-routing"); err != nil {
		t.Fatalf("ResumeRun ag-added-routed: %v", err)
	}

	mu.Lock()
	got := slices.Clone(captured)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("AgentNodeRunner calls = %d, want 4", len(got))
	}
	for i := 0; i < 3; i++ {
		if got[i].RunID != "run-agent-routing" || got[i].NodeID != "ag-routed" || got[i].ProjectID != "proj-a" || got[i].Prompt != "implement routed feature" {
			t.Fatalf("call %d identity = %+v", i, got[i])
		}
		if got[i].Strikes != i {
			t.Fatalf("call %d Strikes = %d, want %d", i, got[i].Strikes, i)
		}
		assertAgentRequestRouting(t, fmt.Sprintf("ag-routed call %d", i), got[i],
			"eng-alpha", "mod-alpha-1", "high", "eng-beta", "mod-beta-1", "medium")
	}
	if got[3].RunID != "run-agent-routing" || got[3].NodeID != "ag-added-routed" || got[3].ProjectID != "proj-b" || got[3].Strikes != 0 {
		t.Fatalf("call 3 identity/strikes = %+v", got[3])
	}
	assertAgentRequestRouting(t, "ag-added-routed call 3", got[3],
		"eng-gamma", "mod-gamma-1", "xhigh", "eng-delta", "mod-delta-1", "low")
}

func TestFlowExecAutoRepairInheritsUpstreamModelFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("inherits_upstream_agent_routing_across_strikes", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)

		markerPath := filepath.Join(base, "gate-fixed.flag")
		var (
			mu       sync.Mutex
			captured []AgentNodeRequest
		)
		runner := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				// Leave the gate broken on strike 1 so strike 2 also triggers repair and proves increment.
				if req.NodeID == "ex-verify-repair" && req.Strikes == 2 {
					if err := os.WriteFile(markerPath, []byte("ok\n"), 0o600); err != nil {
						return AgentNodeResult{}, err
					}
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
			},
		}

		localExec := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithBackend(localExec),
			WithAgentRunner(runner),
			WithAutoRepair(true),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}

		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    "run-repair-inherit",
			Title: "exec auto-repair inherits upstream routing",
			Nodes: []NodeSpec{
				{
					ID:               "ag-upstream",
					Kind:             NodeKindAgent,
					Title:            "Upstream agent",
					PromptSpec:       "write code",
					EngineID:         "eng-up",
					ModelID:          "mod-up",
					Effort:           "medium",
					FallbackEngineID: "eng-up-fb",
					FallbackModelID:  "mod-up-fb",
					FallbackEffort:   "high",
				},
				{
					ID:         "ex-verify",
					Kind:       NodeKindExec,
					Title:      "Verification gate",
					PromptSpec: fmt.Sprintf("test -f %q || (echo gate-broken >&2; exit 1)", markerPath),
					DependsOn:  []string{"ag-upstream"},
				},
			},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		rv, err := eng.ExecuteRun(ctx, "run-repair-inherit")
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("run status = %q, want completed", rv.Status)
		}
		byID := make(map[string]NodeView, len(rv.Nodes))
		for _, nv := range rv.Nodes {
			byID[nv.ID] = nv
		}
		if byID["ex-verify"].Status != "done" || byID["ex-verify"].ResolutionState != ResolutionSuperseded || byID["ex-verify"].ConsecutiveGateFailures != 2 {
			t.Fatalf("ex-verify final state = %+v, want done/superseded/2 strikes", byID["ex-verify"])
		}

		mu.Lock()
		got := slices.Clone(captured)
		mu.Unlock()
		if len(got) != 3 {
			t.Fatalf("AgentNodeRunner calls = %d, want 3 (1 initial + 2 repairs)", len(got))
		}
		if got[0].NodeID != "ag-upstream" || got[0].Attempt != 0 || got[0].Strikes != 0 {
			t.Fatalf("call 0 = (node=%q attempt=%d strikes=%d), want (ag-upstream, 0, 0)", got[0].NodeID, got[0].Attempt, got[0].Strikes)
		}
		assertAgentRequestRouting(t, "upstream agent", got[0],
			"eng-up", "mod-up", "medium", "eng-up-fb", "mod-up-fb", "high")

		for strike := 1; strike <= 2; strike++ {
			req := got[strike]
			if req.RunID != "run-repair-inherit" ||
				req.NodeID != "ex-verify-repair" ||
				req.SessionID != "flow:run-repair-inherit:ex-verify-repair" ||
				req.Attempt != strike ||
				req.Strikes != strike ||
				!strings.Contains(req.ErrorExcerpt, "gate-broken") {
				t.Fatalf("repair strike %d req = %+v", strike, req)
			}
			assertAgentRequestRouting(t, fmt.Sprintf("repair strike %d", strike), req,
				"eng-up", "mod-up", "medium", "eng-up-fb", "mod-up-fb", "high")
		}
	})

	t.Run("transitive_inheritance_after_restart_respects_exec_override", func(t *testing.T) {
		clock := config.NewFakeClock(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)

		leafMarker := filepath.Join(base, "leaf-fixed.flag")
		var (
			mu       sync.Mutex
			captured []AgentNodeRequest
		)
		runner := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				if req.NodeID == "ex-leaf-repair" {
					if err := os.WriteFile(leafMarker, []byte("ok\n"), 0o600); err != nil {
						return AgentNodeResult{}, err
					}
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
			},
		}

		creatorEng, err := NewFlowEngine(store, WithClock(clock))
		if err != nil {
			t.Fatalf("NewFlowEngine creator: %v", err)
		}
		if _, err := creatorEng.CreateRun(ctx, RunSpec{
			ID:    "run-repair-transitive",
			Title: "transitive repair inheritance after restart",
			Nodes: []NodeSpec{
				{
					ID:               "ag-root",
					Kind:             NodeKindAgent,
					Title:            "Root agent",
					PromptSpec:       "root work",
					EngineID:         "eng-root",
					ModelID:          "mod-root",
					Effort:           "low",
					FallbackEngineID: "eng-root-fb",
					FallbackModelID:  "mod-root-fb",
					FallbackEffort:   "medium",
				},
				{
					ID:         "ex-mid",
					Kind:       NodeKindExec,
					Title:      "Intermediate gate",
					PromptSpec: "true",
					DependsOn:  []string{"ag-root"},
				},
				{
					ID:         "ex-leaf",
					Kind:       NodeKindExec,
					Title:      "Leaf gate with effort override",
					PromptSpec: fmt.Sprintf("test -f %q || (echo leaf-broken >&2; exit 1)", leafMarker),
					DependsOn:  []string{"ex-mid"},
					Effort:     "xhigh",
				},
			},
		}); err != nil {
			t.Fatalf("CreateRun transitive: %v", err)
		}

		// Execute on a fresh FlowEngine with empty in-memory nodeMeta to verify SQLite-backed inheritance.
		localExec := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		execEng, err := NewFlowEngine(store,
			WithClock(clock),
			WithEventBus(bus),
			WithOutbox(ob),
			WithBackend(localExec),
			WithAgentRunner(runner),
			WithAutoRepair(true),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine exec: %v", err)
		}
		rv, err := execEng.ExecuteRun(ctx, "run-repair-transitive")
		if err != nil || rv.Status != "completed" {
			t.Fatalf("ExecuteRun transitive = (status=%q err=%v), want (completed, nil)", rv.Status, err)
		}

		mu.Lock()
		got := slices.Clone(captured)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("AgentNodeRunner calls = %d, want 2 (root + leaf repair)", len(got))
		}
		rep := got[1]
		if rep.NodeID != "ex-leaf-repair" || rep.Attempt != 1 || rep.Strikes != 1 || !strings.Contains(rep.ErrorExcerpt, "leaf-broken") {
			t.Fatalf("leaf repair req = %+v", rep)
		}
		assertAgentRequestRouting(t, "transitive leaf repair", rep,
			"eng-root", "mod-root", "xhigh", "eng-root-fb", "mod-root-fb", "medium")
	})
}

// TestCompositeFlowNodesPKCrossRunSameID exercises the v9 composite PRIMARY KEY
// flow_nodes(run_id, id) on a real SQLite database: two distinct runs may reuse identical
// logical node ids, and every node-scoped mutation (sweep, purge, node delete, run delete)
// must stay scoped to its own run without collateral damage to the sibling run.
func TestCompositeFlowNodesPKCrossRunSameID(t *testing.T) {
	ctx := context.Background()
	startTime := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(startTime)
	base, store, bus, ob, _ := setupFlowEnv(t, clock)

	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	const (
		runA = "run-cross-a"
		runB = "run-cross-b"
		// ttlSec is the sweep/purge TTL. runA's failed "verify" node is backdated by
		// expiredSkew, so it sits strictly behind the cutoff while every node created at
		// startTime stays strictly ahead of it.
		ttlSec      = int64(3600)
		expiredSkew = int64(7200)
	)
	baseUnix := startTime.Unix()
	expiredAt := baseUnix - expiredSkew

	requireNodeRow := func(label, runID, nodeID string, want bool) {
		t.Helper()
		var got int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
		).Scan(&got); qerr != nil {
			t.Fatalf("%s: count flow_nodes(%s, %s): %v", label, runID, nodeID, qerr)
		}
		wantRows := 0
		if want {
			wantRows = 1
		}
		if got != wantRows {
			t.Fatalf("%s: flow_nodes(%s, %s) rows = %d, want %d", label, runID, nodeID, got, wantRows)
		}
	}
	requireMetaRow := func(label, runID, nodeID string, want bool) {
		t.Helper()
		var got int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_node_meta WHERE run_id = ? AND node_id = ?;`, runID, nodeID,
		).Scan(&got); qerr != nil {
			t.Fatalf("%s: count flow_node_meta(%s, %s): %v", label, runID, nodeID, qerr)
		}
		wantRows := 0
		if want {
			wantRows = 1
		}
		if got != wantRows {
			t.Fatalf("%s: flow_node_meta(%s, %s) rows = %d, want %d", label, runID, nodeID, got, wantRows)
		}
	}
	nodeState := func(label, runID, nodeID string) (string, string) {
		t.Helper()
		var status, resolution string
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT status, resolution_state FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
		).Scan(&status, &resolution); qerr != nil {
			t.Fatalf("%s: query flow_nodes(%s, %s): %v", label, runID, nodeID, qerr)
		}
		return status, resolution
	}
	sessionRefs := func(label, sessionID string) (sql.NullString, sql.NullString) {
		t.Helper()
		var activeRun, nodeRef sql.NullString
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT active_flow_run_id, flow_node_id FROM sessions WHERE id = ?;`, sessionID,
		).Scan(&activeRun, &nodeRef); qerr != nil {
			t.Fatalf("%s: query sessions(%s): %v", label, sessionID, qerr)
		}
		return activeRun, nodeRef
	}
	requireRunRowCounts := func(label, runID string, wantNodes, wantEdges, wantMeta int) {
		t.Helper()
		var nodes, edges, meta int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_nodes WHERE run_id = ?;`, runID).Scan(&nodes); qerr != nil {
			t.Fatalf("%s: count flow_nodes for %s: %v", label, runID, qerr)
		}
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_edges WHERE run_id = ?;`, runID).Scan(&edges); qerr != nil {
			t.Fatalf("%s: count flow_edges for %s: %v", label, runID, qerr)
		}
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM flow_node_meta WHERE run_id = ?;`, runID).Scan(&meta); qerr != nil {
			t.Fatalf("%s: count flow_node_meta for %s: %v", label, runID, qerr)
		}
		if nodes != wantNodes || edges != wantEdges || meta != wantMeta {
			t.Fatalf("%s: %s rows = (nodes=%d edges=%d meta=%d), want (nodes=%d edges=%d meta=%d)",
				label, runID, nodes, edges, meta, wantNodes, wantEdges, wantMeta)
		}
	}
	execExactlyOne := func(label, query string, args ...any) {
		t.Helper()
		res, eerr := store.Writer().ExecContext(ctx, query, args...)
		if eerr != nil {
			t.Fatalf("%s: %v", label, eerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			t.Fatalf("%s: rows affected: %v", label, aerr)
		}
		if n != 1 {
			t.Fatalf("%s: rows affected = %d, want 1", label, n)
		}
	}

	// 1. Two distinct CreateRun calls reusing the exact same logical node ids both succeed.
	for _, tc := range []struct {
		runID string
		title string
	}{
		{runID: runA, title: "cross-run A"},
		{runID: runB, title: "cross-run B"},
	} {
		rv, cerr := eng.CreateRun(ctx, RunSpec{
			ID:    tc.runID,
			Title: tc.title,
			Nodes: []NodeSpec{
				{ID: "impl", Kind: NodeKindExec, Title: "impl", PromptSpec: "true"},
				{ID: "verify", Kind: NodeKindExec, Title: "verify", PromptSpec: "true", DependsOn: []string{"impl"}},
			},
		})
		if cerr != nil {
			t.Fatalf("CreateRun %s with shared logical node ids: %v", tc.runID, cerr)
		}
		if rv.ID != tc.runID || rv.Status != "queued" || rv.TotalWaves != 2 {
			t.Fatalf("CreateRun %s view = (id=%q status=%q total_waves=%d), want (id=%q status=queued total_waves=2)",
				tc.runID, rv.ID, rv.Status, rv.TotalWaves, tc.runID)
		}
		if len(rv.Nodes) != 2 {
			t.Fatalf("CreateRun %s nodes = %+v, want 2 nodes", tc.runID, rv.Nodes)
		}
		nodeIDs := make([]string, 0, len(rv.Nodes))
		for _, n := range rv.Nodes {
			nodeIDs = append(nodeIDs, n.ID)
			if n.RunID != tc.runID {
				t.Fatalf("CreateRun %s node %q run_id = %q, want %q", tc.runID, n.ID, n.RunID, tc.runID)
			}
			if n.Status != "queued" || n.ResolutionState != ResolutionUnresolved {
				t.Fatalf("CreateRun %s node %q = (status=%q resolution=%q), want (queued, %s)",
					tc.runID, n.ID, n.Status, n.ResolutionState, ResolutionUnresolved)
			}
		}
		slices.Sort(nodeIDs)
		if !slices.Equal(nodeIDs, []string{"impl", "verify"}) {
			t.Fatalf("CreateRun %s node ids = %v, want [impl verify]", tc.runID, nodeIDs)
		}
		if len(rv.Edges) != 1 || rv.Edges[0].From != "impl" || rv.Edges[0].To != "verify" {
			t.Fatalf("CreateRun %s edges = %+v, want [impl -> verify]", tc.runID, rv.Edges)
		}
	}
	assertTableCount(t, store, "flow_nodes", 4)
	assertTableCount(t, store, "flow_edges", 2)
	assertTableCount(t, store, "flow_node_meta", 4)

	// 2. AddNodes accepts the identical new node id "lint" in both runs, while a duplicate
	// "lint" inside runA is rejected as an invalid node spec.
	for _, runID := range []string{runA, runB} {
		rv, injectedLive, aerr := eng.AddNodes(ctx, runID, []NodeSpec{
			{ID: "lint", Kind: NodeKindExec, Title: "lint", PromptSpec: "true"},
		}, nil)
		if aerr != nil {
			t.Fatalf("AddNodes(%s, lint): %v", runID, aerr)
		}
		if injectedLive {
			t.Fatalf("AddNodes(%s, lint) injectedLive = true, want false for a run that is not executing", runID)
		}
		if len(rv.Nodes) != 3 {
			t.Fatalf("AddNodes(%s, lint) nodes = %+v, want 3 nodes", runID, rv.Nodes)
		}
		requireNodeRow("AddNodes "+runID, runID, "lint", true)
		requireMetaRow("AddNodes "+runID, runID, "lint", true)
	}
	if _, _, derr := eng.AddNodes(ctx, runA, []NodeSpec{
		{ID: "lint", Kind: NodeKindExec, Title: "duplicate lint", PromptSpec: "true"},
	}, nil); !errors.Is(derr, ErrInvalidNodeSpec) {
		t.Fatalf("AddNodes(runA, duplicate lint) err = %v, want ErrInvalidNodeSpec", derr)
	}
	assertTableCount(t, store, "flow_nodes", 6)
	assertTableCount(t, store, "flow_node_meta", 6)

	// 3. Seed one session per run, both pointing at their run's "verify" node, then make
	// runA's "verify" an expired failure while runB's "verify" stays active and fresh.
	seedProjectAndSession(t, store, "proj-cross", "sess-cross-a", base, baseUnix)
	seedProjectAndSession(t, store, "proj-cross", "sess-cross-b", base, baseUnix)
	for _, bind := range []struct {
		sessionID string
		runID     string
	}{
		{sessionID: "sess-cross-a", runID: runA},
		{sessionID: "sess-cross-b", runID: runB},
	} {
		execExactlyOne("bind "+bind.sessionID,
			`UPDATE sessions SET active_flow_run_id = ?, flow_node_id = 'verify' WHERE id = ?;`,
			bind.runID, bind.sessionID)
	}
	execExactlyOne("expire runA verify",
		`UPDATE flow_nodes SET status = 'failed', resolution_state = ?, updated_at = ? WHERE run_id = ? AND id = 'verify';`,
		ResolutionUnresolved, expiredAt, runA)
	execExactlyOne("fail runA",
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`, expiredAt, runA)
	execExactlyOne("keep runB verify active",
		`UPDATE flow_nodes SET status = 'running', resolution_state = ?, updated_at = ? WHERE run_id = ? AND id = 'verify';`,
		ResolutionUnresolved, baseUnix, runB)
	execExactlyOne("keep runB active",
		`UPDATE flow_runs SET status = 'running' WHERE id = ?;`, runB)

	// 3a. Sweep touches only runA's expired "verify".
	swept, err := eng.SweepExpiredNodesWithTTL(ctx, ttlSec)
	if err != nil {
		t.Fatalf("SweepExpiredNodesWithTTL: %v", err)
	}
	if !slices.Equal(swept, []string{"verify"}) {
		t.Fatalf("SweepExpiredNodesWithTTL swept = %v, want [verify]", swept)
	}
	if st, res := nodeState("after sweep runA/verify", runA, "verify"); st != "failed" || res != ResolutionAutoDismissed {
		t.Fatalf("runA/verify after sweep = (status=%q resolution=%q), want (failed, %s)",
			st, res, ResolutionAutoDismissed)
	}
	if st, res := nodeState("after sweep runB/verify", runB, "verify"); st != "running" || res != ResolutionUnresolved {
		t.Fatalf("runB/verify after sweep = (status=%q resolution=%q), want (running, %s)",
			st, res, ResolutionUnresolved)
	}
	for _, untouched := range []string{"impl", "lint"} {
		if st, res := nodeState("after sweep runA/"+untouched, runA, untouched); st != "queued" || res != ResolutionUnresolved {
			t.Fatalf("runA/%s after sweep = (status=%q resolution=%q), want (queued, %s)",
				untouched, st, res, ResolutionUnresolved)
		}
	}

	// 3b. Purge deletes only runA's expired "verify" and clears sess-cross-a.flow_node_id.
	purged, err := eng.PurgeExpiredNodesWithTTL(ctx, ttlSec)
	if err != nil {
		t.Fatalf("PurgeExpiredNodesWithTTL: %v", err)
	}
	if !slices.Equal(purged, []string{"verify"}) {
		t.Fatalf("PurgeExpiredNodesWithTTL purged = %v, want [verify]", purged)
	}
	requireNodeRow("after purge", runA, "verify", false)
	requireMetaRow("after purge", runA, "verify", false)
	requireNodeRow("after purge", runB, "verify", true)
	requireMetaRow("after purge", runB, "verify", true)
	if st, res := nodeState("after purge runB/verify", runB, "verify"); st != "running" || res != ResolutionUnresolved {
		t.Fatalf("runB/verify after purge = (status=%q resolution=%q), want (running, %s)",
			st, res, ResolutionUnresolved)
	}
	requireRunRowCounts("after purge", runA, 2, 0, 2)
	requireRunRowCounts("after purge", runB, 3, 1, 3)
	activeRun, nodeRef := sessionRefs("after purge sess-cross-a", "sess-cross-a")
	if !activeRun.Valid || activeRun.String != runA {
		t.Fatalf("sess-cross-a.active_flow_run_id after purge = %+v, want %q", activeRun, runA)
	}
	if nodeRef.Valid {
		t.Fatalf("sess-cross-a.flow_node_id after purge = %q, want NULL", nodeRef.String)
	}
	activeRun, nodeRef = sessionRefs("after purge sess-cross-b", "sess-cross-b")
	if !activeRun.Valid || activeRun.String != runB || !nodeRef.Valid || nodeRef.String != "verify" {
		t.Fatalf("sess-cross-b refs after purge = (%+v, %+v), want (%q, verify)", activeRun, nodeRef, runB)
	}

	// 3c. DeleteFlowNodeForRun removes only runA's "lint".
	if err := store.DeleteFlowNodeForRun(ctx, runA, "lint"); err != nil {
		t.Fatalf("DeleteFlowNodeForRun(%s, lint): %v", runA, err)
	}
	requireNodeRow("after DeleteFlowNodeForRun", runA, "lint", false)
	requireMetaRow("after DeleteFlowNodeForRun", runA, "lint", false)
	requireNodeRow("after DeleteFlowNodeForRun", runB, "lint", true)
	requireMetaRow("after DeleteFlowNodeForRun", runB, "lint", true)
	requireRunRowCounts("after DeleteFlowNodeForRun", runA, 1, 0, 1)
	requireRunRowCounts("after DeleteFlowNodeForRun", runB, 3, 1, 3)
	activeRun, nodeRef = sessionRefs("after DeleteFlowNodeForRun sess-cross-b", "sess-cross-b")
	if !activeRun.Valid || activeRun.String != runB || !nodeRef.Valid || nodeRef.String != "verify" {
		t.Fatalf("sess-cross-b refs after DeleteFlowNodeForRun = (%+v, %+v), want (%q, verify)",
			activeRun, nodeRef, runB)
	}

	// 3d. DeleteFlowRun removes runA and clears sess-cross-a only.
	if err := store.DeleteFlowRun(ctx, runA); err != nil {
		t.Fatalf("DeleteFlowRun(%s): %v", runA, err)
	}
	if _, gerr := eng.GetRun(ctx, runA); !errors.Is(gerr, ErrFlowRunNotFound) {
		t.Fatalf("GetRun(%s) after DeleteFlowRun = %v, want ErrFlowRunNotFound", runA, gerr)
	}
	requireRunRowCounts("after DeleteFlowRun", runA, 0, 0, 0)
	requireRunRowCounts("after DeleteFlowRun", runB, 3, 1, 3)
	activeRun, nodeRef = sessionRefs("after DeleteFlowRun sess-cross-a", "sess-cross-a")
	if activeRun.Valid || nodeRef.Valid {
		t.Fatalf("sess-cross-a refs after DeleteFlowRun = (%+v, %+v), want (NULL, NULL)", activeRun, nodeRef)
	}
	activeRun, nodeRef = sessionRefs("after DeleteFlowRun sess-cross-b", "sess-cross-b")
	if !activeRun.Valid || activeRun.String != runB || !nodeRef.Valid || nodeRef.String != "verify" {
		t.Fatalf("sess-cross-b refs after DeleteFlowRun = (%+v, %+v), want (%q, verify)",
			activeRun, nodeRef, runB)
	}
	rvB, gerr := eng.GetRun(ctx, runB)
	if gerr != nil {
		t.Fatalf("GetRun(%s) after DeleteFlowRun(%s): %v", runB, runA, gerr)
	}
	if rvB.ID != runB || len(rvB.Nodes) != 3 || len(rvB.Edges) != 1 {
		t.Fatalf("GetRun(%s) after DeleteFlowRun(%s) = (id=%q nodes=%d edges=%d), want (id=%q nodes=3 edges=1)",
			runB, runA, rvB.ID, len(rvB.Nodes), len(rvB.Edges), runB)
	}
	remainingIDs := make([]string, 0, len(rvB.Nodes))
	for _, n := range rvB.Nodes {
		remainingIDs = append(remainingIDs, n.ID)
		if n.RunID != runB {
			t.Fatalf("runB node %q run_id = %q, want %q", n.ID, n.RunID, runB)
		}
	}
	slices.Sort(remainingIDs)
	if !slices.Equal(remainingIDs, []string{"impl", "lint", "verify"}) {
		t.Fatalf("runB node ids after DeleteFlowRun(%s) = %v, want [impl lint verify]", runA, remainingIDs)
	}
	if st, res := nodeState("after DeleteFlowRun runB/verify", runB, "verify"); st != "running" || res != ResolutionUnresolved {
		t.Fatalf("runB/verify after DeleteFlowRun(%s) = (status=%q resolution=%q), want (running, %s)",
			runA, st, res, ResolutionUnresolved)
	}

	// 3e. No foreign key violations are left behind.
	fkRows, ferr := store.Writer().QueryContext(ctx, `PRAGMA foreign_key_check;`)
	if ferr != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", ferr)
	}
	violations := 0
	for fkRows.Next() {
		violations++
	}
	if rerr := fkRows.Err(); rerr != nil {
		cerr := fkRows.Close()
		t.Fatalf("iterate PRAGMA foreign_key_check: %v (close err=%v)", rerr, cerr)
	}
	if cerr := fkRows.Close(); cerr != nil {
		t.Fatalf("close PRAGMA foreign_key_check: %v", cerr)
	}
	if violations != 0 {
		t.Fatalf("PRAGMA foreign_key_check returned %d row(s), want 0", violations)
	}
}

func TestFlowEngineAutoDismissSessionFailedNodes(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	base, store, bus, ob, sink := setupFlowEnv(t, clock)
	ctx := context.Background()

	niEntered := make(chan struct{})
	niRelease := make(chan struct{})
	var niEnterOnce sync.Once
	runner := &barrierAgentRunner{
		fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
			if req.NodeID == "ni-fail" {
				niEnterOnce.Do(func() { close(niEntered) })
				<-niRelease
			}
			return AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
		},
	}
	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob), WithAgentRunner(runner))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	// 1. Empty/whitespace sessionID is a no-op with zero side effects.
	for _, sid := range []string{"", "   ", "\t\n"} {
		got, derr := eng.AutoDismissSessionFailedNodes(ctx, sid)
		if derr != nil || len(got) != 0 {
			t.Fatalf("AutoDismissSessionFailedNodes(%q) = (%v, %v), want (empty, nil)", sid, got, derr)
		}
	}
	assertTableCount(t, store, "flow_runs", 0)
	assertTableCount(t, store, "flow_nodes", 0)
	assertTableCount(t, store, "outbox_notifications", 0)

	// 2. Seed sessions and flow runs/nodes/outbox rows.
	now := clock.Now().Unix()
	projID := "proj-autodismiss"
	seedProjectAndSession(t, store, projID, "s-target", filepath.Join(base, "wt-target"), now)
	seedProjectAndSession(t, store, projID, "s-other", filepath.Join(base, "wt-other"), now)

	insertRun := func(id string, originSessionID any, status string) {
		t.Helper()
		var finishedAt any
		if status != "running" {
			finishedAt = now
		}
		if _, ierr := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_runs(id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at)
			VALUES (?, ?, ?, 1, 1, ?, ?, ?);`,
			id, originSessionID, id, status, now, finishedAt,
		); ierr != nil {
			t.Fatalf("insert flow_run %s: %v", id, ierr)
		}
	}
	insertNode := func(id, runID, status string, updatedAt int64) {
		t.Helper()
		if _, ierr := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, prompt_spec, status, resolution_state, consecutive_gate_failures, updated_at)
			VALUES (?, ?, 1, 'exec', ?, 'echo ok', ?, ?, 0, ?);`,
			id, runID, id, status, ResolutionUnresolved, updatedAt,
		); ierr != nil {
			t.Fatalf("insert flow_node %s: %v", id, ierr)
		}
	}
	enqueueOutbox := func(nodeID string) {
		t.Helper()
		if _, _, eerr := ob.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "evt:flow_node:" + nodeID,
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              1,
			PayloadJSON:       fmt.Sprintf(`{"node_id":%q}`, nodeID),
		}); eerr != nil {
			t.Fatalf("enqueue outbox %s: %v", nodeID, eerr)
		}
	}

	insertRun("r-target-fail", "s-target", "failed")
	insertNode("nt-fail", "r-target-fail", "failed", 1000)
	insertNode("nt-infra", "r-target-fail", "infra_error", 1001)
	insertNode("nt-skip", "r-target-fail", "skipped", 1002)
	insertNode("nt-done", "r-target-fail", "done", 1003)
	enqueueOutbox("nt-fail")
	enqueueOutbox("nt-infra")
	enqueueOutbox("nt-skip")

	insertRun("r-target-active", "s-target", "running")
	insertNode("nt-run-fail", "r-target-active", "failed", 1004)
	enqueueOutbox("nt-run-fail")

	insertRun("r-other-fail", "s-other", "failed")
	insertNode("no-fail", "r-other-fail", "failed", 1005)
	enqueueOutbox("no-fail")

	insertRun("r-standalone-fail", nil, "failed")
	insertNode("ns-fail", "r-standalone-fail", "failed", 1006)
	enqueueOutbox("ns-fail")

	// 3. First call dismisses exactly the unresolved failed/infra_error/skipped nodes of
	// the failed run originated by s-target, in lexicographical order.
	dismissed, err := eng.AutoDismissSessionFailedNodes(ctx, "s-target")
	if err != nil {
		t.Fatalf("AutoDismissSessionFailedNodes(s-target): %v", err)
	}
	wantDismissed := []string{"nt-fail", "nt-infra", "nt-skip"}
	if !slices.Equal(dismissed, wantDismissed) {
		t.Fatalf("AutoDismissSessionFailedNodes(s-target) = %v, want %v", dismissed, wantDismissed)
	}
	for _, tc := range []struct {
		id        string
		updatedAt int64
	}{
		{"nt-fail", 1000},
		{"nt-infra", 1001},
		{"nt-skip", 1002},
	} {
		assertNodeResolutionDB(t, store, tc.id, ResolutionAutoDismissed)
		var gotUpdated int64
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT updated_at FROM flow_nodes WHERE id = ?;`, tc.id,
		).Scan(&gotUpdated); qerr != nil {
			t.Fatalf("query updated_at for %s: %v", tc.id, qerr)
		}
		if gotUpdated != tc.updatedAt {
			t.Fatalf("node %s updated_at = %d, want %d (must be preserved)", tc.id, gotUpdated, tc.updatedAt)
		}
		assertOutboxResolved(t, store, "flow_node:"+tc.id, true)
		if n := sink.count("flow_node:" + tc.id); n != 1 {
			t.Fatalf("sink.count(flow_node:%s) = %d, want 1", tc.id, n)
		}
	}
	// nt-done must be left untouched.
	var ntDoneStatus string
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT status FROM flow_nodes WHERE id = 'nt-done';`,
	).Scan(&ntDoneStatus); qerr != nil {
		t.Fatalf("query nt-done status: %v", qerr)
	}
	if ntDoneStatus != "done" {
		t.Fatalf("nt-done status = %q, want done", ntDoneStatus)
	}
	assertNodeResolutionDB(t, store, "nt-done", ResolutionUnresolved)
	// Nodes of the still-running run, another session's failed run, and the origin-less
	// failed run must all stay unresolved with untouched outbox rows.
	for _, id := range []string{"nt-run-fail", "no-fail", "ns-fail"} {
		assertNodeResolutionDB(t, store, id, ResolutionUnresolved)
		assertOutboxResolved(t, store, "flow_node:"+id, false)
		if n := sink.count("flow_node:" + id); n != 0 {
			t.Fatalf("sink.count(flow_node:%s) = %d, want 0", id, n)
		}
	}

	// 4. Second call is idempotent: nothing new is dismissed and sink counts stay at 1.
	again, err := eng.AutoDismissSessionFailedNodes(ctx, "s-target")
	if err != nil {
		t.Fatalf("second AutoDismissSessionFailedNodes(s-target): %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second AutoDismissSessionFailedNodes(s-target) = %v, want empty", again)
	}
	for _, id := range wantDismissed {
		assertNodeResolutionDB(t, store, id, ResolutionAutoDismissed)
		if n := sink.count("flow_node:" + id); n != 1 {
			t.Fatalf("sink.count(flow_node:%s) after second call = %d, want 1", id, n)
		}
	}

	// 5. A run actively executing in this process is skipped even when its persisted rows
	// look like a perfect candidate (status='failed', unresolved failed node).
	sTarget := "s-target"
	if _, cerr := eng.CreateRun(ctx, RunSpec{
		ID:              "r-inmem-active",
		OriginSessionID: &sTarget,
		Title:           "in-memory active run",
		Nodes:           []NodeSpec{{ID: "ni-fail", Kind: NodeKindAgent, Title: "active node", PromptSpec: "do work"}},
	}); cerr != nil {
		t.Fatalf("CreateRun r-inmem-active: %v", cerr)
	}
	runDone := make(chan error, 1)
	go func() {
		_, xerr := eng.ExecuteRun(ctx, "r-inmem-active")
		runDone <- xerr
	}()
	select {
	case <-niEntered:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for r-inmem-active agent node to start")
	}
	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = 'r-inmem-active';`, now,
	); uerr != nil {
		t.Fatalf("force r-inmem-active failed: %v", uerr)
	}
	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'failed', resolution_state = ? WHERE run_id = 'r-inmem-active' AND id = 'ni-fail';`,
		ResolutionUnresolved,
	); uerr != nil {
		t.Fatalf("force ni-fail failed: %v", uerr)
	}
	activeDismissed, err := eng.AutoDismissSessionFailedNodes(ctx, "s-target")
	if err != nil {
		t.Fatalf("AutoDismissSessionFailedNodes during active run: %v", err)
	}
	if len(activeDismissed) != 0 {
		t.Fatalf("AutoDismissSessionFailedNodes dismissed in-memory active run nodes %v, want none", activeDismissed)
	}
	assertNodeResolutionDB(t, store, "ni-fail", ResolutionUnresolved)
	close(niRelease)
	select {
	case xerr := <-runDone:
		if xerr != nil {
			t.Fatalf("ExecuteRun r-inmem-active: %v", xerr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for r-inmem-active to finish")
	}
}

// execDetachStubBackend records every gate.ExecRequest submitted by exec nodes and returns one
// fixed ExecStatus, so NoDetach propagation and unexpected-detach handling are deterministic.
type execDetachStubBackend struct {
	status gate.ExecStatus

	mu       sync.Mutex
	requests []gate.ExecRequest
}

func (b *execDetachStubBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	b.requests = append(b.requests, req)
	b.mu.Unlock()
	// ExitCode 0 with empty output/stderr mirrors a backend that accepted the command but
	// returned a detached status instead of a final outcome.
	return gate.ExecOutcome{JobID: req.JobID, Status: b.status, ExitCode: 0}, nil
}

func (b *execDetachStubBackend) StopSession(context.Context, string) error { return nil }

func (b *execDetachStubBackend) snapshot() []gate.ExecRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]gate.ExecRequest, len(b.requests))
	copy(out, b.requests)
	return out
}

// TestFlowExecNodeNoDetachAndUnexpectedDetachInfraError verifies that Flow exec nodes always
// request NoDetach, and that a backend which detaches anyway (detached_queued / detached_running
// with exit code 0) finishes as infra_error with zero strikes and zero repair agent calls instead
// of falling through to "failed"/"exit 0" while the detached job still runs.
func TestFlowExecNodeNoDetachAndUnexpectedDetachInfraError(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		status gate.ExecStatus
	}{
		{name: "detached_queued", status: gate.ExecStatusDetachedQueued},
		{name: "detached_running", status: gate.ExecStatusDetachedRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := config.NewFakeClock(time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC))
			_, store, bus, ob, _ := setupFlowEnv(t, clock)

			backend := &execDetachStubBackend{status: tc.status}
			var repairCalls atomic.Int32
			repAgent := &barrierAgentRunner{
				fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
					repairCalls.Add(1)
					return AgentNodeResult{SessionID: req.SessionID, Summary: "repaired"}, nil
				},
			}

			eng, err := NewFlowEngine(store,
				WithClock(clock),
				WithBackend(backend),
				WithAgentRunner(repAgent),
				WithAutoRepair(true),
				WithEventBus(bus),
				WithOutbox(ob),
			)
			if err != nil {
				t.Fatalf("NewFlowEngine: %v", err)
			}

			const runID = "run-exec-nodetach"
			const nodeID = "ex-exec-nodetach"
			if _, err := eng.CreateRun(ctx, RunSpec{
				ID:    runID,
				Title: "exec node no-detach",
				Nodes: []NodeSpec{{ID: nodeID, Kind: NodeKindExec, PromptSpec: "echo hi"}},
			}); err != nil {
				t.Fatalf("CreateRun: %v", err)
			}

			rv, execErr := eng.ExecuteRun(ctx, runID)

			// (a) The exec node must submit with NoDetach: true.
			reqs := backend.snapshot()
			if len(reqs) != 1 {
				t.Fatalf("exec backend SubmitOrRun calls = %d, want 1", len(reqs))
			}
			if !reqs[0].NoDetach {
				t.Fatalf("exec node gate.ExecRequest.NoDetach = false, want true")
			}

			// (b) A detached status must surface as infra_error, never as "failed"/"exit 0".
			if execErr == nil {
				t.Fatalf("ExecuteRun err = nil, want unexpected-detach infra_error")
			}
			if rv.Status != "failed" {
				t.Fatalf("run status = %q, want failed (infra_error node)", rv.Status)
			}
			nv := assertNodeStatus(t, rv, nodeID, "infra_error")
			if nv.ConsecutiveGateFailures != 0 {
				t.Fatalf("node consecutive_gate_failures = %d, want 0", nv.ConsecutiveGateFailures)
			}
			if !strings.Contains(nv.ErrorSummary, "detached unexpectedly") || !strings.Contains(nv.ErrorSummary, string(tc.status)) {
				t.Fatalf("node error_summary = %q, want unexpected-detach detail for %s", nv.ErrorSummary, tc.status)
			}
			if nv.ExitCode == nil || *nv.ExitCode != 0 {
				t.Fatalf("node exit_code = %v, want 0 (backend exit 0 must not be treated as passed)", nv.ExitCode)
			}
			if got := repairCalls.Load(); got != 0 {
				t.Fatalf("repair agent calls = %d, want 0", got)
			}
			if got := repAgent.calls.Load(); got != 0 {
				t.Fatalf("agent runner invocations = %d, want 0", got)
			}
			var dbStrikes int
			if err := store.Reader().QueryRowContext(ctx,
				`SELECT consecutive_gate_failures FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
			).Scan(&dbStrikes); err != nil {
				t.Fatalf("query consecutive_gate_failures: %v", err)
			}
			if dbStrikes != 0 {
				t.Fatalf("flow_nodes.consecutive_gate_failures = %d, want 0", dbStrikes)
			}
		})
	}
}

func TestExecAutoRepairSkipsNonRepairableFailures(t *testing.T) {
	ctx := context.Background()

	newEnv := func(t *testing.T, onRepair func(req AgentNodeRequest) (AgentNodeResult, error)) (
		string, *db.Store, *FlowEngine, *atomic.Int32, *barrierAgentRunner, string, string,
	) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2027, 2, 2, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)
		wt := filepath.Join(base, "wt")
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", wt, err)
		}
		projID := "proj-autorepair"
		sessID := "sess-autorepair"
		seedProjectAndSession(t, store, projID, sessID, wt, clock.Now().Unix())

		local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		var repairCalls atomic.Int32
		repAgent := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				repairCalls.Add(1)
				if onRepair != nil {
					return onRepair(req)
				}
				return AgentNodeResult{SessionID: req.SessionID, Summary: "repaired"}, nil
			},
		}
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithBackend(local),
			WithAgentRunner(repAgent),
			WithAutoRepair(true),
			WithEventBus(bus),
			WithOutbox(ob),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		return wt, store, eng, &repairCalls, repAgent, projID, sessID
	}

	assertSkipFast := func(t *testing.T, store *db.Store, rv RunView, execErr error, runID, nodeID, sessID, wantErrSubstr string, wantExit int, repairCalls *atomic.Int32, repAgent *barrierAgentRunner) {
		t.Helper()
		if execErr == nil {
			t.Fatalf("ExecuteRun(%s) err = nil, want failure containing %q", runID, wantErrSubstr)
		}
		if !strings.Contains(execErr.Error(), wantErrSubstr) {
			t.Fatalf("ExecuteRun(%s) err = %q, want substring %q", runID, execErr.Error(), wantErrSubstr)
		}
		if rv.Status != "failed" {
			t.Fatalf("run %s status = %q, want failed", runID, rv.Status)
		}
		nv := assertNodeStatus(t, rv, nodeID, "failed")
		if nv.ConsecutiveGateFailures != 1 {
			t.Fatalf("node %s consecutive_gate_failures = %d, want 1", nodeID, nv.ConsecutiveGateFailures)
		}
		if nv.ExitCode == nil || *nv.ExitCode != wantExit {
			t.Fatalf("node %s exit_code = %v, want %d", nodeID, nv.ExitCode, wantExit)
		}
		if got := repairCalls.Load(); got != 0 {
			t.Fatalf("repairCalls = %d, want 0", got)
		}
		if got := repAgent.calls.Load(); got != 0 {
			t.Fatalf("agent runner calls = %d, want 0", got)
		}
		var dbStatus string
		var dbStrikes int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT status, consecutive_gate_failures FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
		).Scan(&dbStatus, &dbStrikes); err != nil {
			t.Fatalf("query flow_nodes(%s, %s): %v", runID, nodeID, err)
		}
		if dbStatus != "failed" || dbStrikes != 1 {
			t.Fatalf("flow_nodes(%s, %s) = (status=%q strikes=%d), want (failed, 1)", runID, nodeID, dbStatus, dbStrikes)
		}
		var repairEvents int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'flow_repair';`, sessID,
		).Scan(&repairEvents); err != nil {
			t.Fatalf("count flow_repair events: %v", err)
		}
		if repairEvents != 0 {
			t.Fatalf("flow_repair event count = %d, want 0", repairEvents)
		}
	}

	t.Run("device_lock_class", func(t *testing.T) {
		wt, store, eng, repairCalls, repAgent, projID, sessID := newEnv(t, nil)
		const runID = "run-skip-device"
		const nodeID = "ex-device"
		const cmd = "echo 'adb deploy failed' >&2; exit 1"
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:              runID,
			OriginSessionID: &sessID,
			Title:           "device lock fail-fast",
			Nodes: []NodeSpec{{
				ID:         nodeID,
				Kind:       NodeKindExec,
				ProjectID:  projID,
				RepoPath:   wt,
				LockClass:  "device:phone",
				PromptSpec: cmd,
				Argv:       []string{"sh", "-c", cmd},
			}},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		rv, execErr := eng.ExecuteRun(ctx, runID)
		assertSkipFast(t, store, rv, execErr, runID, nodeID, sessID, "device-locked remote exec failure is not auto-repairable", 1, repairCalls, repAgent)
	})

	t.Run("exit_127_not_found", func(t *testing.T) {
		wt, store, eng, repairCalls, repAgent, projID, sessID := newEnv(t, nil)
		const runID = "run-skip-127"
		const nodeID = "ex-127"
		const cmd = "exit 127"
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:              runID,
			OriginSessionID: &sessID,
			Title:           "exit 127 fail-fast",
			Nodes: []NodeSpec{{
				ID:         nodeID,
				Kind:       NodeKindExec,
				ProjectID:  projID,
				RepoPath:   wt,
				PromptSpec: cmd,
				Argv:       []string{"sh", "-c", cmd},
			}},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		rv, execErr := eng.ExecuteRun(ctx, runID)
		assertSkipFast(t, store, rv, execErr, runID, nodeID, sessID, "exit 127", 127, repairCalls, repAgent)
	})

	t.Run("operational_git_remote_errors", func(t *testing.T) {
		cases := []struct {
			name string
			msg  string
		}{
			{name: "nothing_to_commit", msg: "nothing to commit, working tree clean"},
			{name: "rebase_merge", msg: "fatal: rebase-merge: cannot read rebase state"},
			{name: "not_found_remote", msg: "NOT_FOUND: branch not found on remote"},
			{name: "permission_denied_publickey", msg: "Permission denied (publickey)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				wt, store, eng, repairCalls, repAgent, projID, sessID := newEnv(t, nil)
				runID := "run-skip-" + tc.name
				nodeID := "ex-" + tc.name
				const cmd = `printf '%s\n' "$ACE_TEST_ERR" >&2; exit 1`
				if _, err := eng.CreateRun(ctx, RunSpec{
					ID:              runID,
					OriginSessionID: &sessID,
					Title:           "operational git error fail-fast",
					Nodes: []NodeSpec{{
						ID:         nodeID,
						Kind:       NodeKindExec,
						ProjectID:  projID,
						RepoPath:   wt,
						Env:        map[string]string{"ACE_TEST_ERR": tc.msg},
						PromptSpec: cmd,
						Argv:       []string{"sh", "-c", cmd},
					}},
				}); err != nil {
					t.Fatalf("CreateRun: %v", err)
				}
				rv, execErr := eng.ExecuteRun(ctx, runID)
				assertSkipFast(t, store, rv, execErr, runID, nodeID, sessID, "operational/remote git failure is not auto-repairable", 1, repairCalls, repAgent)
				nv := assertNodeStatus(t, rv, nodeID, "failed")
				if nv.ErrorSummary != tc.msg {
					t.Fatalf("node %s error_summary = %q, want %q", nodeID, nv.ErrorSummary, tc.msg)
				}
			})
		}
	})

	t.Run("test_failures_mentioning_auth_or_git_still_repair", func(t *testing.T) {
		cases := []struct {
			name string
			msg  string
		}{
			{name: "dash_fail_auth", msg: "--- FAIL: TestAuth (0.01s): authentication failed"},
			{name: "line1_tab_fail_git", msg: "FAIL\tmy/mod/auth\tnothing to commit, working tree clean"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var fixFlag string
				var seenExcerpt string
				var seenStrikes int
				wt, store, eng, repairCalls, repAgent, projID, sessID := newEnv(t, func(req AgentNodeRequest) (AgentNodeResult, error) {
					seenExcerpt = req.ErrorExcerpt
					seenStrikes = req.Strikes
					if err := os.WriteFile(fixFlag, []byte("fixed"), 0o644); err != nil {
						return AgentNodeResult{}, err
					}
					return AgentNodeResult{SessionID: req.SessionID, Summary: "fixed"}, nil
				})
				fixFlag = filepath.Join(wt, "repaired-"+tc.name+".flag")
				runID := "run-repair-" + tc.name
				nodeID := "ex-" + tc.name
				const cmd = `test -f "$ACE_FIX_FLAG" || { printf '%s\n' "$ACE_TEST_ERR" >&2; exit 1; }`
				if _, err := eng.CreateRun(ctx, RunSpec{
					ID:              runID,
					OriginSessionID: &sessID,
					Title:           "test failure still repairs",
					Nodes: []NodeSpec{{
						ID:        nodeID,
						Kind:      NodeKindExec,
						ProjectID: projID,
						RepoPath:  wt,
						Env: map[string]string{
							"ACE_TEST_ERR": tc.msg,
							"ACE_FIX_FLAG": fixFlag,
						},
						PromptSpec: cmd,
						Argv:       []string{"sh", "-c", cmd},
					}},
				}); err != nil {
					t.Fatalf("CreateRun: %v", err)
				}
				rv, execErr := eng.ExecuteRun(ctx, runID)
				if execErr != nil {
					t.Fatalf("ExecuteRun(%s) unexpected error: %v", runID, execErr)
				}
				if rv.Status != "completed" {
					t.Fatalf("run %s status = %q, want completed", runID, rv.Status)
				}
				nv := assertNodeStatus(t, rv, nodeID, "done")
				if nv.ResolutionState != ResolutionSuperseded {
					t.Fatalf("node %s resolution_state = %q, want %q", nodeID, nv.ResolutionState, ResolutionSuperseded)
				}
				if nv.ConsecutiveGateFailures != 1 {
					t.Fatalf("node %s consecutive_gate_failures = %d, want 1", nodeID, nv.ConsecutiveGateFailures)
				}
				if nv.ExitCode == nil || *nv.ExitCode != 0 {
					t.Fatalf("node %s exit_code = %v, want 0", nodeID, nv.ExitCode)
				}
				if got := repairCalls.Load(); got != 1 {
					t.Fatalf("repairCalls = %d, want 1", got)
				}
				if got := repAgent.calls.Load(); got != 1 {
					t.Fatalf("agent runner calls = %d, want 1", got)
				}
				if seenStrikes != 1 || seenExcerpt != tc.msg {
					t.Fatalf("repair request = (strikes=%d excerpt=%q), want (1, %q)", seenStrikes, seenExcerpt, tc.msg)
				}
				assertNodeResolutionDB(t, store, nodeID, ResolutionSuperseded)
				var repairEvents int
				if err := store.Reader().QueryRowContext(ctx,
					`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'flow_repair';`, sessID,
				).Scan(&repairEvents); err != nil {
					t.Fatalf("count flow_repair events: %v", err)
				}
				if repairEvents != 1 {
					t.Fatalf("flow_repair event count = %d, want 1", repairEvents)
				}
			})
		}
	})
}

type execDetachStopRecordingBackend struct {
	status gate.ExecStatus

	mu              sync.Mutex
	requests        []gate.ExecRequest
	stoppedSessions []string
}

func (b *execDetachStopRecordingBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	b.requests = append(b.requests, req)
	b.mu.Unlock()
	return gate.ExecOutcome{JobID: req.JobID, Status: b.status, ExitCode: 0}, nil
}

func (b *execDetachStopRecordingBackend) StopSession(_ context.Context, sessionID string) error {
	b.mu.Lock()
	b.stoppedSessions = append(b.stoppedSessions, sessionID)
	b.mu.Unlock()
	return nil
}

func (b *execDetachStopRecordingBackend) snapshotRequests() []gate.ExecRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]gate.ExecRequest, len(b.requests))
	copy(out, b.requests)
	return out
}

func (b *execDetachStopRecordingBackend) snapshotStopped() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.stoppedSessions))
	copy(out, b.stoppedSessions)
	return out
}

func TestFlowExecUnexpectedDetachCallsStopSession(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		status gate.ExecStatus
	}{
		{name: "detached_queued", status: gate.ExecStatusDetachedQueued},
		{name: "detached_running", status: gate.ExecStatusDetachedRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := config.NewFakeClock(time.Date(2027, 2, 3, 12, 0, 0, 0, time.UTC))
			base, store, bus, ob, _ := setupFlowEnv(t, clock)
			wt := filepath.Join(base, "wt")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", wt, err)
			}
			const (
				projID = "proj-detach-stop"
				sessID = "sess-detach-stop"
				runID  = "run-detach-stop"
				nodeID = "ex-detach-stop"
			)
			seedProjectAndSession(t, store, projID, sessID, wt, clock.Now().Unix())

			backend := &execDetachStopRecordingBackend{status: tc.status}
			var repairCalls atomic.Int32
			repAgent := &barrierAgentRunner{
				fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
					repairCalls.Add(1)
					return AgentNodeResult{SessionID: req.SessionID, Summary: "repaired"}, nil
				},
			}

			eng, err := NewFlowEngine(store,
				WithClock(clock),
				WithBackend(backend),
				WithAgentRunner(repAgent),
				WithAutoRepair(true),
				WithEventBus(bus),
				WithOutbox(ob),
			)
			if err != nil {
				t.Fatalf("NewFlowEngine: %v", err)
			}

			originSID := sessID
			if _, err := eng.CreateRun(ctx, RunSpec{
				ID:              runID,
				OriginSessionID: &originSID,
				Title:           "unexpected detach calls StopSession",
				Nodes: []NodeSpec{{
					ID:         nodeID,
					Kind:       NodeKindExec,
					ProjectID:  projID,
					RepoPath:   wt,
					PromptSpec: "echo hi",
				}},
			}); err != nil {
				t.Fatalf("CreateRun: %v", err)
			}

			rv, execErr := eng.ExecuteRun(ctx, runID)
			if execErr == nil {
				t.Fatalf("ExecuteRun(%s) err = nil, want non-nil error for %s", runID, tc.status)
			}
			if !strings.Contains(execErr.Error(), string(tc.status)) {
				t.Fatalf("ExecuteRun(%s) err = %q, want substring %q", runID, execErr.Error(), tc.status)
			}
			if rv.Status != "failed" {
				t.Fatalf("run %s status = %q, want failed", runID, rv.Status)
			}
			nv := assertNodeStatus(t, rv, nodeID, "infra_error")
			if nv.ConsecutiveGateFailures != 0 {
				t.Fatalf("node %s consecutive_gate_failures = %d, want 0", nodeID, nv.ConsecutiveGateFailures)
			}
			if got := repairCalls.Load(); got != 0 {
				t.Fatalf("repairCalls = %d, want 0", got)
			}
			if got := repAgent.calls.Load(); got != 0 {
				t.Fatalf("agent runner calls = %d, want 0", got)
			}

			wantSID := flowExecSessionID(runID, nodeID)
			reqs := backend.snapshotRequests()
			if len(reqs) != 1 {
				t.Fatalf("SubmitOrRun calls = %d, want 1", len(reqs))
			}
			if !reqs[0].NoDetach || reqs[0].SessionID != wantSID {
				t.Fatalf("SubmitOrRun req = (NoDetach=%v SessionID=%q), want (true, %q)", reqs[0].NoDetach, reqs[0].SessionID, wantSID)
			}
			stopped := backend.snapshotStopped()
			if !slices.Equal(stopped, []string{wantSID}) {
				t.Fatalf("StopSession calls = %v, want [%s]", stopped, wantSID)
			}

			var dbStatus string
			var dbStrikes int
			if err := store.Reader().QueryRowContext(ctx,
				`SELECT status, consecutive_gate_failures FROM flow_nodes WHERE run_id = ? AND id = ?;`, runID, nodeID,
			).Scan(&dbStatus, &dbStrikes); err != nil {
				t.Fatalf("query flow_nodes(%s, %s): %v", runID, nodeID, err)
			}
			if dbStatus != "infra_error" || dbStrikes != 0 {
				t.Fatalf("flow_nodes(%s, %s) = (status=%q strikes=%d), want (infra_error, 0)", runID, nodeID, dbStatus, dbStrikes)
			}
		})
	}
}

func TestGetRunOriginSessionIDAndJSONTag(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 2, 4, 10, 0, 0, 0, time.UTC))
	base, store, bus, ob, _ := setupFlowEnv(t, clock)
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", wt, err)
	}
	const (
		projID = "proj-origin-view"
		sessID = "sess-origin-view"
	)
	seedProjectAndSession(t, store, projID, sessID, wt, clock.Now().Unix())

	eng, err := NewFlowEngine(store, WithClock(clock), WithEventBus(bus), WithOutbox(ob))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	origin := sessID
	created, err := eng.CreateRun(ctx, RunSpec{
		ID:              "run-with-origin",
		OriginSessionID: &origin,
		Title:           "Run with origin session",
		Nodes: []NodeSpec{{
			ID:         "n1",
			Kind:       NodeKindExec,
			ProjectID:  projID,
			RepoPath:   wt,
			Title:      "Step 1",
			PromptSpec: "echo ok",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun with origin: %v", err)
	}
	if created.OriginSessionID == nil || *created.OriginSessionID != sessID {
		t.Fatalf("CreateRun OriginSessionID = %v, want %q", created.OriginSessionID, sessID)
	}
	fetched, err := eng.GetRun(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetRun(%s): %v", created.ID, err)
	}
	if fetched.OriginSessionID == nil || *fetched.OriginSessionID != sessID {
		t.Fatalf("GetRun(%s) OriginSessionID = %v, want %q", created.ID, fetched.OriginSessionID, sessID)
	}
	rawWithOrigin, err := json.Marshal(fetched)
	if err != nil {
		t.Fatalf("marshal RunView with origin: %v", err)
	}
	var decodedWithOrigin map[string]any
	if err := json.Unmarshal(rawWithOrigin, &decodedWithOrigin); err != nil {
		t.Fatalf("unmarshal RunView with origin: %v", err)
	}
	if got, ok := decodedWithOrigin["origin_session_id"].(string); !ok || got != sessID {
		t.Fatalf("RunView JSON origin_session_id = (%v, ok=%v), want %q", decodedWithOrigin["origin_session_id"], ok, sessID)
	}

	standalone, err := eng.CreateRun(ctx, RunSpec{
		ID:    "run-no-origin",
		Title: "Standalone run",
		Nodes: []NodeSpec{{
			ID:         "n1",
			Kind:       NodeKindExec,
			ProjectID:  projID,
			RepoPath:   wt,
			Title:      "Step 1",
			PromptSpec: "echo ok",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun standalone: %v", err)
	}
	fetchedStandalone, err := eng.GetRun(ctx, standalone.ID)
	if err != nil {
		t.Fatalf("GetRun(%s): %v", standalone.ID, err)
	}
	if fetchedStandalone.OriginSessionID != nil {
		t.Fatalf("GetRun(%s) OriginSessionID = %q, want nil", standalone.ID, *fetchedStandalone.OriginSessionID)
	}
	rawStandalone, err := json.Marshal(fetchedStandalone)
	if err != nil {
		t.Fatalf("marshal standalone RunView: %v", err)
	}
	var decodedStandalone map[string]any
	if err := json.Unmarshal(rawStandalone, &decodedStandalone); err != nil {
		t.Fatalf("unmarshal standalone RunView: %v", err)
	}
	if _, exists := decodedStandalone["origin_session_id"]; exists {
		t.Fatalf("standalone RunView JSON unexpectedly included origin_session_id: %s", string(rawStandalone))
	}
}

// flowFuncExecBackend records every exec request and delegates the outcome decision to fn,
// so cascade, retry and infra-error paths can be asserted without spawning subprocesses.
type flowFuncExecBackend struct {
	mu    sync.Mutex
	cmds  []string
	stops []string
	fn    func(req gate.ExecRequest) gate.ExecOutcome
}

func (b *flowFuncExecBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	b.mu.Lock()
	b.cmds = append(b.cmds, req.Cmd)
	b.mu.Unlock()
	out := b.fn(req)
	out.JobID = req.JobID
	return out, nil
}

func (b *flowFuncExecBackend) StopSession(_ context.Context, sessionID string) error {
	b.mu.Lock()
	b.stops = append(b.stops, sessionID)
	b.mu.Unlock()
	return nil
}

func (b *flowFuncExecBackend) snapshotCmds() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.cmds)
}

func (b *flowFuncExecBackend) snapshotStops() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.stops)
}

func newCascadeEngine(t *testing.T, clock config.Clock, backend gate.ExecutionBackend, opts ...EngineOption) (*db.Store, *FlowEngine) {
	t.Helper()
	_, store, bus, ob, _ := setupFlowEnv(t, clock)
	base := []EngineOption{WithClock(clock), WithEventBus(bus), WithOutbox(ob)}
	if backend != nil {
		base = append(base, WithBackend(backend))
	}
	base = append(base, opts...)
	eng, err := NewFlowEngine(store, base...)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	return store, eng
}

// TestComputeExclusiveSelectBranchSharedNodeWithNonSelectDependent pins the pure branch
// classification: a node that reaches a select but also escapes to a non-select terminal is
// never eligible for auto-cascade skipping, while a node whose every path ends at selects is.
func TestComputeExclusiveSelectBranchSharedNodeWithNonSelectDependent(t *testing.T) {
	nodes := map[string]NodeSpec{
		"p-bad":  {ID: "p-bad", Kind: NodeKindExec},
		"p-ok":   {ID: "p-ok", Kind: NodeKindExec},
		"gate":   {ID: "gate", Kind: NodeKindExec},
		"shared": {ID: "shared", Kind: NodeKindExec},
		"side":   {ID: "side", Kind: NodeKindExec},
		"pick":   {ID: "pick", Kind: NodeKindSelect},
		"ship":   {ID: "ship", Kind: NodeKindExec},
	}
	edges := []EdgeSpec{
		{From: "p-bad", To: "gate"},
		{From: "gate", To: "pick"},
		{From: "p-ok", To: "pick"},
		{From: "pick", To: "ship"},
		{From: "p-bad", To: "shared"},
		{From: "shared", To: "pick"},
		{From: "shared", To: "side"},
	}
	dependencies := map[string][]string{}
	dependents := map[string][]string{}
	for _, edge := range edges {
		dependencies[edge.To] = append(dependencies[edge.To], edge.From)
		dependents[edge.From] = append(dependents[edge.From], edge.To)
	}

	branch := computeExclusiveSelectBranch(nodes, dependencies, dependents)
	if len(branch) != 2 || !branch["gate"] || !branch["p-ok"] {
		t.Fatalf("computeExclusiveSelectBranch = %v, want exactly {gate, p-ok}", branch)
	}
	if branch["shared"] {
		t.Fatal("shared node reaching both a select and a non-select terminal must not be auto-skippable")
	}
	if branch["p-bad"] {
		t.Fatal("ancestor escaping through a shared node must not be auto-skippable")
	}
	if branch["pick"] {
		t.Fatal("select nodes themselves must never be auto-skippable")
	}
	if branch["ship"] {
		t.Fatal("terminal behind a select does not reach a select and must not be auto-skippable")
	}
}

// TestFlowExclusiveSelectCascadeSkipsOnlyExclusiveBranch drives the same DAG through the
// executor: when p-bad fails, the exclusive gate -> pick branch is auto-skipped with the
// [auto_cascade] tag while the shared node with a non-select dependent stays queued.
func TestFlowExclusiveSelectCascadeSkipsOnlyExclusiveBranch(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		if req.Cmd == "run p-bad" {
			return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1}
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-exclusive-branch-cascade"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "exclusive select branch cascade",
		Nodes: []NodeSpec{
			{ID: "p-bad", Kind: NodeKindExec, PromptSpec: "run p-bad"},
			{ID: "p-ok", Kind: NodeKindExec, PromptSpec: "run p-ok"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"p-bad"}},
			{ID: "shared", Kind: NodeKindExec, PromptSpec: "run shared", DependsOn: []string{"p-bad"}},
			{ID: "side", Kind: NodeKindExec, PromptSpec: "run side", DependsOn: []string{"shared"}},
			{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"gate", "shared", "p-ok"}},
			{ID: "ship", Kind: NodeKindExec, PromptSpec: "run ship", DependsOn: []string{"pick"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	rv, execErr := eng.ExecuteRun(ctx, runID)
	if execErr == nil {
		t.Fatal("ExecuteRun err = nil, want p-bad failure")
	}
	if rv.Status != "failed" {
		t.Fatalf("rv.Status = %q, want failed", rv.Status)
	}
	pBad := assertNodeStatus(t, rv, "p-bad", "failed")
	if pBad.ResolutionState != ResolutionUnresolved {
		t.Fatalf("p-bad ResolutionState = %q, want %q", pBad.ResolutionState, ResolutionUnresolved)
	}

	gate := assertNodeStatus(t, rv, "gate", "skipped")
	if gate.ErrorSummary != autoCascadeSkipSummary {
		t.Fatalf("gate.ErrorSummary = %q, want %q", gate.ErrorSummary, autoCascadeSkipSummary)
	}
	if !strings.HasPrefix(gate.ErrorSummary, "["+SkipActorAutoCascade+"] ") {
		t.Fatalf("gate.ErrorSummary = %q, want [%s] prefix", gate.ErrorSummary, SkipActorAutoCascade)
	}
	if gate.ResolutionState != ResolutionUnresolved {
		t.Fatalf("gate ResolutionState = %q, want %q (no select completed to supersede it)", gate.ResolutionState, ResolutionUnresolved)
	}

	shared := assertNodeStatus(t, rv, "shared", "queued")
	if shared.ErrorSummary != "" {
		t.Fatalf("shared.ErrorSummary = %q, want empty (must not be auto-skipped)", shared.ErrorSummary)
	}
	assertNodeStatus(t, rv, "side", "queued")
	assertNodeStatus(t, rv, "pick", "queued")
	assertNodeStatus(t, rv, "ship", "queued")

	cmds := backend.snapshotCmds()
	for _, forbidden := range []string{"run gate", "run shared", "run side", "run ship"} {
		if slices.Contains(cmds, forbidden) {
			t.Fatalf("exec backend executed %q, want none of the skipped/blocked nodes; cmds=%v", forbidden, cmds)
		}
	}
	if !slices.Contains(cmds, "run p-ok") {
		t.Fatalf("exec backend cmds = %v, want independent p-ok to run", cmds)
	}
}

// TestFlowInfraErrorUpstreamDoesNotAutoSkipDownstream pins that an infra_error upstream
// probe never cascades auto-skips: its exclusive select-branch dependents stay queued so a
// later resume can run them, and a non-transient reason is not retried.
func TestFlowInfraErrorUpstreamDoesNotAutoSkipDownstream(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC))
	const infraReason = "PAUSED_BY_HUMAN"
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		if req.Cmd == "run probe" {
			return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: infraReason}
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-infra-no-cascade"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "infra error leaves downstream queued",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
			{ID: "ok", Kind: NodeKindExec, PromptSpec: "run ok"},
			{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"gate", "ok"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	rv, execErr := eng.ExecuteRun(ctx, runID)
	if execErr == nil {
		t.Fatal("ExecuteRun err = nil, want probe infra_error")
	}
	if rv.Status != "failed" {
		t.Fatalf("rv.Status = %q, want failed", rv.Status)
	}
	probe := assertNodeStatus(t, rv, "probe", "infra_error")
	if probe.ErrorSummary != infraReason {
		t.Fatalf("probe.ErrorSummary = %q, want %q", probe.ErrorSummary, infraReason)
	}
	if probe.ResolutionState != ResolutionUnresolved {
		t.Fatalf("probe ResolutionState = %q, want %q", probe.ResolutionState, ResolutionUnresolved)
	}
	gate := assertNodeStatus(t, rv, "gate", "queued")
	if gate.ErrorSummary != "" {
		t.Fatalf("gate.ErrorSummary = %q, want empty (infra_error must not auto-skip)", gate.ErrorSummary)
	}
	if strings.HasPrefix(gate.ErrorSummary, autoCascadeSummaryPrefix) {
		t.Fatalf("gate.ErrorSummary = %q, want no %s tag", gate.ErrorSummary, autoCascadeSummaryPrefix)
	}
	assertNodeStatus(t, rv, "ok", "done")
	assertNodeStatus(t, rv, "pick", "queued")

	cmds := backend.snapshotCmds()
	if len(cmds) != 2 {
		t.Fatalf("exec backend cmds = %v, want exactly [run probe, run ok] (no retry, no gate)", cmds)
	}
	if slices.Contains(cmds, "run gate") {
		t.Fatalf("exec backend cmds = %v, want gate to stay queued", cmds)
	}
}

// TestFlowRetryNodeRestoresAutoCascadeSkippedDownstream pins that a successful RetryNode on
// a failed upstream probe requeues the [auto_cascade] skipped downstream node (clearing
// completed_order and error_summary) and reopens the run.
func TestFlowRetryNodeRestoresAutoCascadeSkippedDownstream(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 2, 9, 0, 0, 0, time.UTC))
	var probeCalls atomic.Int32
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		if req.Cmd == "run probe" && probeCalls.Add(1) == 1 {
			return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1}
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	sel := &stubSelector{fn: func(_ context.Context, req gate.SelectionRequest) (gate.SelectionResult, error) {
		for _, cand := range req.Candidates {
			if cand.ID == "ok" {
				return gate.SelectionResult{ChosenID: "ok", Why: "stub prefers ok", ZeroToken: true}, nil
			}
		}
		return gate.SelectionResult{}, errors.New("ok candidate missing from selection request")
	}}
	store, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false), WithSelector(sel))

	const runID = "run-retry-restores-skipped"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "retry restores auto cascade skipped downstream",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
			{ID: "shared", Kind: NodeKindExec, PromptSpec: "run shared", DependsOn: []string{"probe"}},
			{ID: "side", Kind: NodeKindExec, PromptSpec: "run side", DependsOn: []string{"shared"}},
			{ID: "ok", Kind: NodeKindExec, PromptSpec: "run ok"},
			{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"gate", "shared", "ok"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	rv, execErr := eng.ExecuteRun(ctx, runID)
	if execErr == nil {
		t.Fatal("ExecuteRun err = nil, want probe failure")
	}
	if rv.Status != "failed" {
		t.Fatalf("rv.Status = %q, want failed", rv.Status)
	}
	if rv.FinishedAt == nil {
		t.Fatal("rv.FinishedAt = nil, want terminal timestamp before retry")
	}
	probeBefore := assertNodeStatus(t, rv, "probe", "failed")
	if probeBefore.ResolutionState != ResolutionUnresolved {
		t.Fatalf("probe ResolutionState = %q, want %q", probeBefore.ResolutionState, ResolutionUnresolved)
	}
	gateBefore := assertNodeStatus(t, rv, "gate", "skipped")
	if gateBefore.ErrorSummary != autoCascadeSkipSummary {
		t.Fatalf("gate.ErrorSummary = %q, want %q", gateBefore.ErrorSummary, autoCascadeSkipSummary)
	}
	if gateBefore.CompletedOrder == nil {
		t.Fatal("gate.CompletedOrder = nil, want a completed_order before retry")
	}
	if gateBefore.ResolutionState != ResolutionUnresolved {
		t.Fatalf("gate ResolutionState = %q, want %q before retry", gateBefore.ResolutionState, ResolutionUnresolved)
	}
	sharedBefore := assertNodeStatus(t, rv, "shared", "queued")
	if sharedBefore.ErrorSummary != "" {
		t.Fatalf("shared.ErrorSummary = %q, want empty (not an auto-cascade skip)", sharedBefore.ErrorSummary)
	}
	assertNodeStatus(t, rv, "pick", "queued")

	retried, err := eng.RetryNode(ctx, runID, "probe")
	if err != nil {
		t.Fatalf("RetryNode(probe): %v", err)
	}
	if retried.Status != "done" || retried.ResolutionState != ResolutionSuperseded {
		t.Fatalf("retried probe = (status=%q res=%q), want (done, superseded)", retried.Status, retried.ResolutionState)
	}

	after, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after retry: %v", err)
	}
	assertNodeStatus(t, after, "probe", "done")
	gate := assertNodeStatus(t, after, "gate", "queued")
	if gate.ErrorSummary != "" {
		t.Fatalf("restored gate.ErrorSummary = %q, want empty", gate.ErrorSummary)
	}
	if gate.CompletedOrder != nil {
		t.Fatalf("restored gate.CompletedOrder = %d, want nil", *gate.CompletedOrder)
	}
	var completedOrder sql.NullInt64
	var summary string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT completed_order, error_summary FROM flow_nodes WHERE run_id = ? AND id = 'gate';`, runID,
	).Scan(&completedOrder, &summary); err != nil {
		t.Fatalf("query restored gate row: %v", err)
	}
	if completedOrder.Valid || summary != "" {
		t.Fatalf("restored gate DB row = (completed_order=%v error_summary=%q), want (NULL, empty)", completedOrder, summary)
	}
	if after.Status != "queued" || after.FinishedAt != nil {
		t.Fatalf("reopened run = (status=%q finished=%v), want (queued, nil)", after.Status, after.FinishedAt)
	}

	final, err := eng.ExecuteRun(ctx, runID)
	if err != nil {
		t.Fatalf("ExecuteRun after restore: %v", err)
	}
	if final.Status != "completed" || final.FinishedAt == nil {
		t.Fatalf("final run = (status=%q finished=%v), want (completed, non-nil)", final.Status, final.FinishedAt)
	}
	assertNodeStatus(t, final, "probe", "done")
	assertNodeStatus(t, final, "gate", "done")
	assertNodeStatus(t, final, "shared", "done")
	assertNodeStatus(t, final, "side", "done")
	assertNodeStatus(t, final, "ok", "done")
	assertNodeStatus(t, final, "pick", "done")
}

// TestIsExecFailureAutoRepairableRejectsSignalsAndTimeouts pins the repair gate: signal
// deaths (exit -1) and timeout messages must never spawn a repair agent turn.
func TestIsExecFailureAutoRepairableRejectsSignalsAndTimeouts(t *testing.T) {
	cases := []struct {
		name     string
		spec     NodeSpec
		exitCode int
		msg      string
		want     bool
		wantSub  string
	}{
		{name: "signal_exit_minus_one", exitCode: -1, msg: "exit -1", want: false, wantSub: "exit -1 (signal, timeout, or remote transport failure) is not auto-repairable"},
		{name: "activity_timeout_message", exitCode: 1, msg: "acp: activity timeout waiting for worker", want: false, wantSub: "timeout/signal failure is not auto-repairable"},
		{name: "exec_timeout_message_mixed_case", exitCode: 1, msg: "shell EXEC TIMEOUT after 300s", want: false, wantSub: "timeout/signal failure is not auto-repairable"},
		{name: "exit_minus_one_wins_over_test_failure", exitCode: -1, msg: "--- FAIL: TestX (0.01s)", want: false, wantSub: "exit -1 (signal, timeout, or remote transport failure) is not auto-repairable"},
		{name: "plain_test_failure_stays_repairable", exitCode: 1, msg: "--- FAIL: TestY (0.02s)\nbranch timeout budget exceeded", want: true},
		{name: "device_locked_still_rejected", spec: NodeSpec{LockClass: "device:phone"}, exitCode: 1, msg: "boom", want: false, wantSub: "device-locked remote exec failure is not auto-repairable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repairable, reason := isExecFailureAutoRepairable(tc.spec, tc.exitCode, tc.msg)
			if repairable != tc.want {
				t.Fatalf("isExecFailureAutoRepairable(exit=%d, msg=%q) = (%v, %q), want repairable=%v", tc.exitCode, tc.msg, repairable, reason, tc.want)
			}
			if tc.wantSub != "" && !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantSub)
			}
		})
	}
}

// TestExecAutoRepairSkipsSignalAndTimeoutFailures verifies end-to-end that a signal exit
// (-1) and activity/exec timeout messages fail the node fast with zero repair agent calls.
func TestExecAutoRepairSkipsSignalAndTimeoutFailures(t *testing.T) {
	ctx := context.Background()

	newEnv := func(t *testing.T) (*db.Store, *FlowEngine, *atomic.Int32, *barrierAgentRunner, string) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2027, 3, 3, 12, 0, 0, 0, time.UTC))
		base, store, bus, ob, _ := setupFlowEnv(t, clock)
		wt := filepath.Join(base, "wt")
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", wt, err)
		}
		var repairCalls atomic.Int32
		repAgent := &barrierAgentRunner{
			fn: func(_ context.Context, req AgentNodeRequest) (AgentNodeResult, error) {
				repairCalls.Add(1)
				return AgentNodeResult{SessionID: req.SessionID, Summary: "repaired"}, nil
			},
		}
		local := gate.NewLocalExecutor(config.ExecutionConfig{}, gate.WithLocalClock(clock))
		eng, err := NewFlowEngine(store,
			WithClock(clock),
			WithBackend(local),
			WithAgentRunner(repAgent),
			WithAutoRepair(true),
			WithEventBus(bus),
			WithOutbox(ob),
		)
		if err != nil {
			t.Fatalf("NewFlowEngine: %v", err)
		}
		return store, eng, &repairCalls, repAgent, wt
	}

	cases := []struct {
		name       string
		cmd        string
		env        map[string]string
		wantExit   int
		wantErrSub string
		wantErrSum string
	}{
		{
			name:       "signal_exit_minus_one",
			cmd:        "kill -KILL $$",
			wantExit:   -1,
			wantErrSub: "exit -1 (signal, timeout, or remote transport failure) is not auto-repairable",
			wantErrSum: "exit -1",
		},
		{
			name:       "activity_timeout_message",
			cmd:        `printf '%s\n' "$ACE_TEST_ERR" >&2; exit 1`,
			env:        map[string]string{"ACE_TEST_ERR": "acp: activity timeout waiting for worker"},
			wantExit:   1,
			wantErrSub: "timeout/signal failure is not auto-repairable",
			wantErrSum: "acp: activity timeout waiting for worker",
		},
		{
			name:       "exec_timeout_message",
			cmd:        `printf '%s\n' "$ACE_TEST_ERR" >&2; exit 1`,
			env:        map[string]string{"ACE_TEST_ERR": "shell exec timeout after 300s"},
			wantExit:   1,
			wantErrSub: "timeout/signal failure is not auto-repairable",
			wantErrSum: "shell exec timeout after 300s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, eng, repairCalls, repAgent, wt := newEnv(t)
			runID := "run-skip-" + tc.name
			nodeID := "ex-" + tc.name
			if _, err := eng.CreateRun(ctx, RunSpec{
				ID:    runID,
				Title: "signal/timeout failure is not auto-repairable",
				Nodes: []NodeSpec{{
					ID:         nodeID,
					Kind:       NodeKindExec,
					RepoPath:   wt,
					Env:        tc.env,
					PromptSpec: tc.cmd,
					Argv:       []string{"sh", "-c", tc.cmd},
				}},
			}); err != nil {
				t.Fatalf("CreateRun: %v", err)
			}
			rv, execErr := eng.ExecuteRun(ctx, runID)
			if execErr == nil || !strings.Contains(execErr.Error(), tc.wantErrSub) {
				t.Fatalf("ExecuteRun err = %v, want substring %q", execErr, tc.wantErrSub)
			}
			if got := repairCalls.Load(); got != 0 {
				t.Fatalf("repairCalls = %d, want 0", got)
			}
			if got := repAgent.calls.Load(); got != 0 {
				t.Fatalf("agent runner calls = %d, want 0", got)
			}
			nv := assertNodeStatus(t, rv, nodeID, "failed")
			if nv.ExitCode == nil || *nv.ExitCode != tc.wantExit {
				t.Fatalf("node exit_code = %v, want %d", nv.ExitCode, tc.wantExit)
			}
			if nv.ErrorSummary != tc.wantErrSum {
				t.Fatalf("node error_summary = %q, want %q", nv.ErrorSummary, tc.wantErrSum)
			}
			var repairEvents int
			if err := store.Reader().QueryRowContext(ctx,
				`SELECT COUNT(*) FROM events WHERE kind = 'flow_repair';`,
			).Scan(&repairEvents); err != nil {
				t.Fatalf("count flow_repair events: %v", err)
			}
			if repairEvents != 0 {
				t.Fatalf("flow_repair events = %d, want 0", repairEvents)
			}
		})
	}
}

// TestIsTransientExecInfraErrorClassification pins the transient/non-transient split: human
// pauses, drain states, missing config and dirty worktrees never retry, while transient
// offload/network/timeout reasons do (human-pause markers win over transient markers).
func TestIsTransientExecInfraErrorClassification(t *testing.T) {
	cases := []struct {
		reason string
		want   bool
	}{
		{reason: "", want: false},
		{reason: "offload exit 75", want: true},
		{reason: "offload exit 255", want: true},
		{reason: "activity timeout", want: true},
		{reason: "EXEC TIMEOUT after 300s", want: true},
		{reason: "dial tcp: connection refused", want: true},
		{reason: "PAUSED_BY_HUMAN", want: false},
		{reason: "draining_human", want: false},
		{reason: "HOST_OFFLINE_NO_WAKE", want: false},
		{reason: "offload backend not configured", want: false},
		{reason: "dirty worktree cannot offload", want: false},
		{reason: "PAUSED_BY_HUMAN (was activity timeout)", want: false},
	}
	for _, tc := range cases {
		if got := isTransientExecInfraError(tc.reason); got != tc.want {
			t.Fatalf("isTransientExecInfraError(%q) = %v, want %v", tc.reason, got, tc.want)
		}
	}
}

// TestExecTransientInfraErrorRetriesBounded verifies transient infra_error reasons retry
// immediately at most twice (3 total submits) and recover without failing the run, while
// non-transient reasons surface immediately on the first submit.
func TestExecTransientInfraErrorRetriesBounded(t *testing.T) {
	ctx := context.Background()

	newRun := func(t *testing.T, fn func(call int) gate.ExecOutcome) (*FlowEngine, *flowFuncExecBackend, string) {
		t.Helper()
		clock := config.NewFakeClock(time.Date(2027, 3, 4, 12, 0, 0, 0, time.UTC))
		calls := 0
		backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
			calls++
			return fn(calls)
		}}
		_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))
		const runID = "run-infra-retry"
		if _, err := eng.CreateRun(ctx, RunSpec{
			ID:    runID,
			Title: "transient infra retry",
			Nodes: []NodeSpec{{ID: "ex-infra", Kind: NodeKindExec, PromptSpec: "run infra probe"}},
		}); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		return eng, backend, runID
	}

	t.Run("offload_exit_75_succeeds_on_third_attempt", func(t *testing.T) {
		eng, backend, runID := newRun(t, func(call int) gate.ExecOutcome {
			if call < 3 {
				return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: "offload exit 75"}
			}
			return gate.ExecOutcome{Status: gate.ExecStatusPassed}
		})
		rv, err := eng.ExecuteRun(ctx, runID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		nv := assertNodeStatus(t, rv, "ex-infra", "done")
		if nv.ConsecutiveGateFailures != 0 {
			t.Fatalf("consecutive_gate_failures = %d, want 0", nv.ConsecutiveGateFailures)
		}
		if got := len(backend.snapshotCmds()); got != 3 {
			t.Fatalf("exec backend calls = %d, want 3 (1 submit + 2 retries)", got)
		}
	})

	t.Run("activity_timeout_recovers_on_second_attempt", func(t *testing.T) {
		eng, backend, runID := newRun(t, func(call int) gate.ExecOutcome {
			if call == 1 {
				return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: -1, InfraReason: "activity timeout"}
			}
			return gate.ExecOutcome{Status: gate.ExecStatusPassed}
		})
		rv, err := eng.ExecuteRun(ctx, runID)
		if err != nil {
			t.Fatalf("ExecuteRun: %v", err)
		}
		if rv.Status != "completed" {
			t.Fatalf("rv.Status = %q, want completed", rv.Status)
		}
		assertNodeStatus(t, rv, "ex-infra", "done")
		if got := len(backend.snapshotCmds()); got != 2 {
			t.Fatalf("exec backend calls = %d, want 2 (1 submit + 1 retry)", got)
		}
	})

	t.Run("transient_exhausts_after_two_retries", func(t *testing.T) {
		eng, backend, runID := newRun(t, func(_ int) gate.ExecOutcome {
			return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: "offload exit 255"}
		})
		rv, err := eng.ExecuteRun(ctx, runID)
		if err == nil {
			t.Fatal("ExecuteRun err = nil, want infra_error after retry exhaustion")
		}
		if rv.Status != "failed" {
			t.Fatalf("rv.Status = %q, want failed", rv.Status)
		}
		nv := assertNodeStatus(t, rv, "ex-infra", "infra_error")
		if nv.ErrorSummary != "offload exit 255" {
			t.Fatalf("node error_summary = %q, want %q", nv.ErrorSummary, "offload exit 255")
		}
		if nv.ConsecutiveGateFailures != 0 {
			t.Fatalf("consecutive_gate_failures = %d, want 0", nv.ConsecutiveGateFailures)
		}
		if got := len(backend.snapshotCmds()); got != 3 {
			t.Fatalf("exec backend calls = %d, want 3 (1 submit + 2 retries)", got)
		}
	})

	for _, reason := range []string{"PAUSED_BY_HUMAN", "DRAINING_HUMAN", "HOST_OFFLINE_NO_WAKE"} {
		t.Run("non_transient_"+reason+"_not_retried", func(t *testing.T) {
			eng, backend, runID := newRun(t, func(_ int) gate.ExecOutcome {
				return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: reason}
			})
			rv, err := eng.ExecuteRun(ctx, runID)
			if err == nil {
				t.Fatal("ExecuteRun err = nil, want non-transient infra_error")
			}
			if rv.Status != "failed" {
				t.Fatalf("rv.Status = %q, want failed", rv.Status)
			}
			nv := assertNodeStatus(t, rv, "ex-infra", "infra_error")
			if nv.ErrorSummary != reason {
				t.Fatalf("node error_summary = %q, want %q", nv.ErrorSummary, reason)
			}
			if got := len(backend.snapshotCmds()); got != 1 {
				t.Fatalf("exec backend calls = %d, want 1 (non-transient reasons never retry)", got)
			}
		})
	}
}

// TestFlowSkipNodeWithReasonActorsAndGuards pins the skip actor contract: an MCP skip
// requires a non-empty reason and refuses to kill a running exec node, while a UI skip
// succeeds without a reason and tags [ui_skip]; completed nodes reject both actors.
func TestFlowSkipNodeWithReasonActorsAndGuards(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 5, 12, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	store, eng := newCascadeEngine(t, clock, backend)

	const runID = "run-skip-actors"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "skip actors",
		Nodes: []NodeSpec{
			{ID: "ex-mcp", Kind: NodeKindExec, PromptSpec: "echo mcp"},
			{ID: "ex-ui", Kind: NodeKindExec, PromptSpec: "echo ui"},
			{ID: "ex-run", Kind: NodeKindExec, PromptSpec: "echo run"},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// MCP skip without a reason is rejected and leaves the node untouched.
	if err := eng.SkipNodeWithReason(ctx, runID, "ex-mcp", SkipActorMCP, "   "); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("SkipNodeWithReason(mcp, empty reason) err = %v, want ErrInvalidNodeState", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after rejected mcp skip: %v", err)
	}
	exMCP := assertNodeStatus(t, rv, "ex-mcp", "queued")
	if exMCP.ErrorSummary != "" {
		t.Fatalf("ex-mcp.ErrorSummary = %q, want empty after rejected skip", exMCP.ErrorSummary)
	}

	// MCP skip with a reason succeeds and tags [mcp_skip] <reason>.
	if err := eng.SkipNodeWithReason(ctx, runID, "ex-mcp", SkipActorMCP, "superseded by manual probe"); err != nil {
		t.Fatalf("SkipNodeWithReason(mcp, reason): %v", err)
	}
	rv, err = eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after mcp skip: %v", err)
	}
	exMCP = assertNodeStatus(t, rv, "ex-mcp", "skipped")
	if want := "[" + SkipActorMCP + "] superseded by manual probe"; exMCP.ErrorSummary != want {
		t.Fatalf("ex-mcp.ErrorSummary = %q, want %q", exMCP.ErrorSummary, want)
	}
	if exMCP.CompletedOrder == nil {
		t.Fatal("ex-mcp.CompletedOrder = nil, want assigned")
	}

	// MCP skip refuses to kill a running exec node.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'running' WHERE run_id = ? AND id = 'ex-run';`, runID,
	); err != nil {
		t.Fatalf("mark ex-run running: %v", err)
	}
	if err := eng.SkipNodeWithReason(ctx, runID, "ex-run", SkipActorMCP, "kill from mcp"); !errors.Is(err, ErrInvalidNodeState) {
		t.Fatalf("SkipNodeWithReason(mcp, running exec) err = %v, want ErrInvalidNodeState", err)
	}
	rv, err = eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after rejected running skip: %v", err)
	}
	exRun := assertNodeStatus(t, rv, "ex-run", "running")
	if exRun.ErrorSummary != "" {
		t.Fatalf("ex-run.ErrorSummary = %q, want empty after rejected skip", exRun.ErrorSummary)
	}

	// UI skip stops the running exec node and tags [ui_skip] with no reason required.
	if err := eng.SkipNodeWithReason(ctx, runID, "ex-run", SkipActorUI, ""); err != nil {
		t.Fatalf("SkipNodeWithReason(ui, running exec): %v", err)
	}
	rv, err = eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after ui running skip: %v", err)
	}
	exRun = assertNodeStatus(t, rv, "ex-run", "skipped")
	if want := "[" + SkipActorUI + "]"; exRun.ErrorSummary != want {
		t.Fatalf("ex-run.ErrorSummary = %q, want %q", exRun.ErrorSummary, want)
	}
	wantSID := flowExecSessionID(runID, "ex-run")
	if stops := backend.snapshotStops(); len(stops) != 1 || stops[0] != wantSID {
		t.Fatalf("backend stops = %v, want [%s]", stops, wantSID)
	}

	// SkipNode defaults to the UI actor and tags [ui_skip].
	if err := eng.SkipNode(ctx, runID, "ex-ui"); err != nil {
		t.Fatalf("SkipNode(ex-ui): %v", err)
	}
	rv, err = eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun after SkipNode: %v", err)
	}
	exUI := assertNodeStatus(t, rv, "ex-ui", "skipped")
	if want := "[" + SkipActorUI + "]"; exUI.ErrorSummary != want {
		t.Fatalf("ex-ui.ErrorSummary = %q, want %q", exUI.ErrorSummary, want)
	}

	// Completed nodes are rejected for both actors.
	const doneRunID = "run-skip-done"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    doneRunID,
		Title: "skip done guard",
		Nodes: []NodeSpec{{ID: "ex-done", Kind: NodeKindExec, PromptSpec: "echo done"}},
	}); err != nil {
		t.Fatalf("CreateRun done run: %v", err)
	}
	doneRV, derr := eng.ExecuteRun(ctx, doneRunID)
	if derr != nil || doneRV.Status != "completed" {
		t.Fatalf("ExecuteRun done run = (status=%q err=%v), want (completed, nil)", doneRV.Status, derr)
	}
	for _, actor := range []string{SkipActorMCP, SkipActorUI} {
		if err := eng.SkipNodeWithReason(ctx, doneRunID, "ex-done", actor, "post-completion"); !errors.Is(err, ErrInvalidNodeState) {
			t.Fatalf("SkipNodeWithReason(%s, done node) err = %v, want ErrInvalidNodeState", actor, err)
		}
	}
}

// seedFlowNodeState overwrites a flow_nodes row's status, error_summary and completed_order
// so a test can stage a prior failure/resume state without replaying the cascade.
func seedFlowNodeState(t *testing.T, store *db.Store, runID, nodeID, status, summary string, completedOrder any) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(), `
		UPDATE flow_nodes SET status = ?, error_summary = ?, completed_order = ?, updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		status, summary, completedOrder, int64(1700000000), nodeID, runID,
	); err != nil {
		t.Fatalf("seed flow node %s: %v", nodeID, err)
	}
}

// TestFlowResumeQueuedInfraErrorUnblocksSelectWithoutAutoSkip pins the queuedOnly resume
// pre-propagation: an infra_error upstream still satisfies select edges so a queued select
// node launches on resume, while a non-select dependent stays queued (never auto-skipped).
func TestFlowResumeQueuedInfraErrorUnblocksSelectWithoutAutoSkip(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 9, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		if req.Cmd == "run probe" {
			return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: "PAUSED_BY_HUMAN"}
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-resume-infra-select"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "resume infra error unblocks select",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, execErr := eng.ExecuteRun(ctx, runID); execErr == nil {
		t.Fatal("ExecuteRun err = nil, want probe infra_error")
	}
	if _, _, err := eng.AddNodes(ctx, runID, []NodeSpec{
		{ID: "ok", Kind: NodeKindExec, PromptSpec: "run ok"},
		{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
		{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"probe", "ok"}},
		{ID: "ship", Kind: NodeKindExec, PromptSpec: "run ship", DependsOn: []string{"pick"}},
	}, nil); err != nil {
		t.Fatalf("AddNodes: %v", err)
	}

	if err := eng.ResumeRun(ctx, runID); err != nil {
		t.Fatalf("ResumeRun: %v", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "probe", "infra_error")
	assertNodeStatus(t, rv, "ok", "done")
	assertNodeStatus(t, rv, "pick", "done")
	assertNodeStatus(t, rv, "ship", "done")
	gate := assertNodeStatus(t, rv, "gate", "queued")
	if gate.ErrorSummary != "" {
		t.Fatalf("gate.ErrorSummary = %q, want empty (infra_error never auto-skips)", gate.ErrorSummary)
	}
	cmds := backend.snapshotCmds()
	if slices.Contains(cmds, "run gate") {
		t.Fatalf("exec backend cmds = %v, want gate to stay queued", cmds)
	}
	if !slices.Contains(cmds, "run ship") {
		t.Fatalf("exec backend cmds = %v, want ship to run behind the unblocked select", cmds)
	}
}

// TestFlowRetryRestoreSkipsStillFailedBranch pins the diamond/multi-hop restore contract: on
// a successful retry, auto-cascade skipped descendants with no other failed upstream are
// requeued transitively, while a node reachable from another unresolved failed branch stays
// skipped along with its own downstream.
func TestFlowRetryRestoreSkipsStillFailedBranch(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 10, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	store, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-restore-blocked-branch"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "restore blocked diamond branch",
		Nodes: []NodeSpec{
			{ID: "root", Kind: NodeKindExec, PromptSpec: "run root"},
			{ID: "b1", Kind: NodeKindExec, PromptSpec: "run b1", DependsOn: []string{"root"}},
			{ID: "b2", Kind: NodeKindExec, PromptSpec: "run b2", DependsOn: []string{"b1"}},
			{ID: "d1", Kind: NodeKindExec, PromptSpec: "run d1", DependsOn: []string{"root"}},
			{ID: "x", Kind: NodeKindExec, PromptSpec: "run x"},
			{ID: "c", Kind: NodeKindExec, PromptSpec: "run c", DependsOn: []string{"b2", "d1", "x"}},
			{ID: "e", Kind: NodeKindExec, PromptSpec: "run e", DependsOn: []string{"c"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seedFlowNodeState(t, store, runID, "root", "failed", "root boom", nil)
	seedFlowNodeState(t, store, runID, "x", "failed", "x boom", nil)
	seedFlowNodeState(t, store, runID, "b1", "skipped", autoCascadeSkipSummary, int64(1))
	seedFlowNodeState(t, store, runID, "b2", "skipped", autoCascadeSkipSummary, int64(2))
	seedFlowNodeState(t, store, runID, "d1", "skipped", autoCascadeSkipSummary, int64(3))
	seedFlowNodeState(t, store, runID, "c", "skipped", autoCascadeSkipSummary, int64(4))
	seedFlowNodeState(t, store, runID, "e", "skipped", autoCascadeSkipSummary, int64(5))
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`, clock.Now().Unix(), runID); err != nil {
		t.Fatalf("mark run failed: %v", err)
	}

	if _, err := eng.RetryNode(ctx, runID, "root"); err != nil {
		t.Fatalf("RetryNode(root): %v", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "root", "done")
	for _, id := range []string{"b1", "b2", "d1"} {
		nv := assertNodeStatus(t, rv, id, "queued")
		if nv.ErrorSummary != "" {
			t.Fatalf("%s.ErrorSummary = %q, want empty after restore", id, nv.ErrorSummary)
		}
		if nv.CompletedOrder != nil {
			t.Fatalf("%s.CompletedOrder = %d, want nil after restore", id, *nv.CompletedOrder)
		}
	}
	for _, id := range []string{"c", "e"} {
		nv := assertNodeStatus(t, rv, id, "skipped")
		if nv.ErrorSummary != autoCascadeSkipSummary {
			t.Fatalf("%s.ErrorSummary = %q, want %q (still blocked by x)", id, nv.ErrorSummary, autoCascadeSkipSummary)
		}
		if nv.CompletedOrder == nil {
			t.Fatalf("%s.CompletedOrder = nil, want preserved order while blocked", id)
		}
	}
	assertNodeStatus(t, rv, "x", "failed")
	if rv.Status != "queued" || rv.FinishedAt != nil {
		t.Fatalf("reopened run = (status=%q finished=%v), want (queued, nil)", rv.Status, rv.FinishedAt)
	}
}

// TestFlowRetryRestoresLegacyUpstreamProbeFailedSkip pins backward compatibility: a skipped
// node carrying the legacy untagged "upstream probe failed" summary is recognized as an
// auto-cascade skip and restored to queued on upstream retry success.
func TestFlowRetryRestoresLegacyUpstreamProbeFailedSkip(t *testing.T) {
	if !isAutoCascadeSkipped(legacyAutoCascadeSkipSummary) {
		t.Fatalf("isAutoCascadeSkipped(%q) = false, want true", legacyAutoCascadeSkipSummary)
	}
	if !isAutoCascadeSkipped(autoCascadeSkipSummary) {
		t.Fatalf("isAutoCascadeSkipped(%q) = false, want true", autoCascadeSkipSummary)
	}
	for _, manual := range []string{"[" + SkipActorUI + "]", "[" + SkipActorMCP + "] upstream probe failed"} {
		if isAutoCascadeSkipped(manual) {
			t.Fatalf("isAutoCascadeSkipped(%q) = true, want false for a manual skip", manual)
		}
	}

	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 12, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	store, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-restore-legacy-skip"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "restore legacy auto cascade skip",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
			{ID: "legacy", Kind: NodeKindExec, PromptSpec: "run legacy", DependsOn: []string{"gate"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seedFlowNodeState(t, store, runID, "probe", "failed", "probe boom", nil)
	seedFlowNodeState(t, store, runID, "gate", "skipped", legacyAutoCascadeSkipSummary, int64(1))
	seedFlowNodeState(t, store, runID, "legacy", "skipped", autoCascadeSkipSummary, int64(2))
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`, clock.Now().Unix(), runID); err != nil {
		t.Fatalf("mark run failed: %v", err)
	}

	if _, err := eng.RetryNode(ctx, runID, "probe"); err != nil {
		t.Fatalf("RetryNode(probe): %v", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "probe", "done")
	for _, id := range []string{"gate", "legacy"} {
		nv := assertNodeStatus(t, rv, id, "queued")
		if nv.ErrorSummary != "" {
			t.Fatalf("%s.ErrorSummary = %q, want empty after restore", id, nv.ErrorSummary)
		}
		if nv.CompletedOrder != nil {
			t.Fatalf("%s.CompletedOrder = %d, want nil after restore", id, *nv.CompletedOrder)
		}
	}
}

// TestFlowSkipNodeWithReasonScrubsSecrets pins that skip reasons are secret-scrubbed before
// they are persisted into flow_nodes.error_summary, for every actor and directly in
// formatSkipSummary.
func TestFlowSkipNodeWithReasonScrubsSecrets(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 13, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend)

	const runID = "run-skip-scrub"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "skip reason scrubbing",
		Nodes: []NodeSpec{
			{ID: "ex-mcp", Kind: NodeKindExec, PromptSpec: "echo mcp"},
			{ID: "ex-ui", Kind: NodeKindExec, PromptSpec: "echo ui"},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	if err := eng.SkipNodeWithReason(ctx, runID, "ex-mcp", SkipActorMCP, "blocked Bearer abc123secret --api-key=supersecret"); err != nil {
		t.Fatalf("SkipNodeWithReason(mcp): %v", err)
	}
	if err := eng.SkipNodeWithReason(ctx, runID, "ex-ui", SkipActorUI, "call https://user:hunter2@example.com/x"); err != nil {
		t.Fatalf("SkipNodeWithReason(ui): %v", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	mcp := assertNodeStatus(t, rv, "ex-mcp", "skipped")
	wantMCP := "[" + SkipActorMCP + "] blocked Bearer [REDACTED] --api-key=[REDACTED]"
	if mcp.ErrorSummary != wantMCP {
		t.Fatalf("ex-mcp.ErrorSummary = %q, want %q", mcp.ErrorSummary, wantMCP)
	}
	for _, secret := range []string{"abc123secret", "supersecret"} {
		if strings.Contains(mcp.ErrorSummary, secret) {
			t.Fatalf("ex-mcp.ErrorSummary = %q leaks secret %q", mcp.ErrorSummary, secret)
		}
	}
	ui := assertNodeStatus(t, rv, "ex-ui", "skipped")
	wantUI := "[" + SkipActorUI + "] call https://[REDACTED]@example.com/x"
	if ui.ErrorSummary != wantUI {
		t.Fatalf("ex-ui.ErrorSummary = %q, want %q", ui.ErrorSummary, wantUI)
	}
	if strings.Contains(ui.ErrorSummary, "hunter2") {
		t.Fatalf("ex-ui.ErrorSummary = %q leaks URL password", ui.ErrorSummary)
	}
	if got := formatSkipSummary(SkipActorMCP, "Bearer rawtoken123"); got != "["+SkipActorMCP+"] Bearer [REDACTED]" {
		t.Fatalf("formatSkipSummary = %q, want secret-scrubbed summary", got)
	}
}

// TestFlowManualSkipIsNotRestoredNorTreatedAsAutoCascade pins that manual [ui_skip] and
// [mcp_skip] nodes are neither overwritten by restoreAutoCascadeSkippedDownstream nor
// re-tagged/propagated as [auto_cascade] failed-track nodes when an upstream fails.
func TestFlowManualSkipIsNotRestoredNorTreatedAsAutoCascade(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 14, 0, 0, 0, time.UTC))
	var probeCalls atomic.Int32
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		switch req.Cmd {
		case "run probe":
			if probeCalls.Add(1) == 1 {
				return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1}
			}
		case "run root":
			return gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1}
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	// Part 1: a manual [mcp_skip] node downstream of the retried probe is left untouched by
	// restoreAutoCascadeSkippedDownstream while the auto-cascade skip is requeued.
	const restoreRunID = "run-manual-skip-kept"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    restoreRunID,
		Title: "manual skip survives restore",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
			{ID: "manual", Kind: NodeKindExec, PromptSpec: "run manual", DependsOn: []string{"probe"}},
			{ID: "ok", Kind: NodeKindExec, PromptSpec: "run ok"},
			{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"gate", "ok"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, execErr := eng.ExecuteRun(ctx, restoreRunID); execErr == nil {
		t.Fatal("ExecuteRun err = nil, want probe failure")
	}
	rv, err := eng.GetRun(ctx, restoreRunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	gateBefore := assertNodeStatus(t, rv, "gate", "skipped")
	if gateBefore.ErrorSummary != autoCascadeSkipSummary {
		t.Fatalf("gate.ErrorSummary = %q, want %q", gateBefore.ErrorSummary, autoCascadeSkipSummary)
	}
	assertNodeStatus(t, rv, "manual", "queued")
	if err := eng.SkipNodeWithReason(ctx, restoreRunID, "manual", SkipActorMCP, "manual hold"); err != nil {
		t.Fatalf("SkipNodeWithReason(manual): %v", err)
	}
	if _, err := eng.RetryNode(ctx, restoreRunID, "probe"); err != nil {
		t.Fatalf("RetryNode(probe): %v", err)
	}
	rv, err = eng.GetRun(ctx, restoreRunID)
	if err != nil {
		t.Fatalf("GetRun after retry: %v", err)
	}
	assertNodeStatus(t, rv, "gate", "queued")
	manual := assertNodeStatus(t, rv, "manual", "skipped")
	if want := "[" + SkipActorMCP + "] manual hold"; manual.ErrorSummary != want {
		t.Fatalf("manual.ErrorSummary = %q, want %q (manual skip must not be restored)", manual.ErrorSummary, want)
	}

	// Part 2: a pre-skipped [ui_skip] node on an exclusive select branch is never re-tagged
	// [auto_cascade] nor propagated as a failed-track node when its upstream fails.
	const propRunID = "run-manual-skip-not-cascade"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    propRunID,
		Title: "manual skip not re-tagged as auto cascade",
		Nodes: []NodeSpec{
			{ID: "root", Kind: NodeKindExec, PromptSpec: "run root"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"root"}},
			{ID: "ok", Kind: NodeKindExec, PromptSpec: "run ok"},
			{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"gate", "ok"}},
			{ID: "ship", Kind: NodeKindExec, PromptSpec: "run ship", DependsOn: []string{"pick"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if err := eng.SkipNode(ctx, propRunID, "gate"); err != nil {
		t.Fatalf("SkipNode(gate): %v", err)
	}
	if _, execErr := eng.ExecuteRun(ctx, propRunID); execErr == nil {
		t.Fatal("ExecuteRun err = nil, want root failure")
	}
	rv, err = eng.GetRun(ctx, propRunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "root", "failed")
	assertNodeStatus(t, rv, "ok", "done")
	gate := assertNodeStatus(t, rv, "gate", "skipped")
	if want := "[" + SkipActorUI + "]"; gate.ErrorSummary != want {
		t.Fatalf("gate.ErrorSummary = %q, want unchanged manual %q", gate.ErrorSummary, want)
	}
	assertNodeStatus(t, rv, "pick", "queued")
	assertNodeStatus(t, rv, "ship", "queued")
}

// waitForFlowNodeStatus polls the persisted run until nodeID reports wantStatus, letting a
// live-run test sequence engine actions without sleeping.
func waitForFlowNodeStatus(t *testing.T, ctx context.Context, eng *FlowEngine, runID, nodeID, wantStatus string) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(15 * time.Second)
	for {
		rv, gerr := eng.GetRun(ctx, runID)
		if gerr != nil {
			t.Fatalf("GetRun: %v", gerr)
		}
		for _, nv := range rv.Nodes {
			if nv.ID == nodeID && nv.Status == wantStatus {
				return
			}
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatalf("timed out waiting for node %s to reach status %q", nodeID, wantStatus)
		}
	}
}

// TestFlowLiveAddNodesSelectOverInfraErrorUpstream pins the live pending-add pre-propagation:
// a select node injected while the run is executing behind an already infra_error upstream has
// that edge satisfied, so it launches as soon as its sibling branch finishes, while non-select
// dependents of the infra_error node stay queued and are never auto-skipped.
func TestFlowLiveAddNodesSelectOverInfraErrorUpstream(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 15, 0, 0, 0, time.UTC))
	sibStarted := make(chan struct{})
	sibRelease := make(chan struct{})
	var sibOnce sync.Once
	backend := &flowFuncExecBackend{fn: func(req gate.ExecRequest) gate.ExecOutcome {
		switch req.Cmd {
		case "run probe":
			return gate.ExecOutcome{Status: gate.ExecStatusInfraError, ExitCode: 1, InfraReason: "PAUSED_BY_HUMAN"}
		case "run sib":
			sibOnce.Do(func() { close(sibStarted) })
			<-sibRelease
		}
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	_, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-live-add-select-infra"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "live add nodes over infra error",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "sib", Kind: NodeKindExec, PromptSpec: "run sib"},
			{ID: "side", Kind: NodeKindExec, PromptSpec: "run side"},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	runDone := make(chan error, 1)
	go func() {
		_, xerr := eng.ExecuteRun(ctx, runID)
		runDone <- xerr
	}()
	select {
	case <-sibStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for the sibling exec node to start")
	}
	// The sibling keeps the run live while probe records its infra_error outcome.
	waitForFlowNodeStatus(t, ctx, eng, runID, "probe", "infra_error")

	_, injectedLive, aerr := eng.AddNodes(ctx, runID, []NodeSpec{
		{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
		{ID: "park", Kind: NodeKindSelect, Title: "Park branch", DependsOn: []string{"gate", "side"}},
		{ID: "pick", Kind: NodeKindSelect, Title: "Pick winner", DependsOn: []string{"probe", "sib"}},
		{ID: "ship", Kind: NodeKindExec, PromptSpec: "run ship", DependsOn: []string{"pick"}},
	}, nil)
	if aerr != nil {
		t.Fatalf("AddNodes: %v", aerr)
	}
	if !injectedLive {
		t.Fatalf("AddNodes injectedLive = false, want true while the run is executing")
	}
	close(sibRelease)
	select {
	case runErr := <-runDone:
		if runErr == nil || !strings.Contains(runErr.Error(), "unsatisfied nodes") {
			t.Fatalf("ExecuteRun %s error = %v, want unsatisfied nodes error", runID, runErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for the run to finish")
	}

	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "probe", "infra_error")
	for _, id := range []string{"sib", "side", "pick", "ship"} {
		assertNodeStatus(t, rv, id, "done")
	}
	gate := assertNodeStatus(t, rv, "gate", "queued")
	if gate.ErrorSummary != "" {
		t.Fatalf("gate.ErrorSummary = %q, want empty (infra_error never auto-skips)", gate.ErrorSummary)
	}
	park := assertNodeStatus(t, rv, "park", "queued")
	if park.ErrorSummary != "" {
		t.Fatalf("park.ErrorSummary = %q, want empty", park.ErrorSummary)
	}
	cmds := backend.snapshotCmds()
	if slices.Contains(cmds, "run gate") {
		t.Fatalf("exec backend cmds = %v, want gate to stay queued", cmds)
	}
	if !slices.Contains(cmds, "run ship") {
		t.Fatalf("exec backend cmds = %v, want ship to run behind the unblocked select", cmds)
	}
}

// TestFlowRetryRestoreGuardSkipsConcurrentlyManualSkippedNode pins the strict SQL WHERE guard
// in restoreAutoCascadeSkippedDownstream: when a candidate auto-cascade row is turned into a
// manual [mcp_skip] between the snapshot read and the requeue UPDATE, the row is left untouched
// and restoration never propagates into its [auto_cascade] descendant.
func TestFlowRetryRestoreGuardSkipsConcurrentlyManualSkippedNode(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 16, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	store, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-restore-guard"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "restore guard keeps manual skip",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
			{ID: "leaf", Kind: NodeKindExec, PromptSpec: "run leaf", DependsOn: []string{"gate"}},
			{ID: "tail", Kind: NodeKindExec, PromptSpec: "run tail", DependsOn: []string{"leaf"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seedFlowNodeState(t, store, runID, "probe", "failed", "probe boom", nil)
	seedFlowNodeState(t, store, runID, "gate", "skipped", autoCascadeSkipSummary, int64(1))
	seedFlowNodeState(t, store, runID, "leaf", "skipped", autoCascadeSkipSummary, int64(2))
	seedFlowNodeState(t, store, runID, "tail", "skipped", autoCascadeSkipSummary, int64(3))
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`, clock.Now().Unix(), runID); err != nil {
		t.Fatalf("mark run failed: %v", err)
	}
	// The trigger lands the concurrent manual skip while the restore loop requeues gate, i.e.
	// after the snapshot read and before leaf is requeued.
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER flow_test_manual_skip_race AFTER UPDATE OF status ON flow_nodes
		WHEN NEW.id = 'gate' AND NEW.status = 'queued'
		BEGIN
			UPDATE flow_nodes SET status = 'skipped', error_summary = '[mcp_skip] manual hold'
			WHERE id = 'leaf';
		END;`); err != nil {
		t.Fatalf("create manual skip trigger: %v", err)
	}

	if _, err := eng.RetryNode(ctx, runID, "probe"); err != nil {
		t.Fatalf("RetryNode(probe): %v", err)
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "probe", "done")
	assertNodeStatus(t, rv, "gate", "queued")
	leaf := assertNodeStatus(t, rv, "leaf", "skipped")
	if want := "[mcp_skip] manual hold"; leaf.ErrorSummary != want {
		t.Fatalf("leaf.ErrorSummary = %q, want %q (a manual skip must never be overwritten)", leaf.ErrorSummary, want)
	}
	tail := assertNodeStatus(t, rv, "tail", "skipped")
	if tail.ErrorSummary != autoCascadeSkipSummary {
		t.Fatalf("tail.ErrorSummary = %q, want %q (restoration must not propagate through leaf)", tail.ErrorSummary, autoCascadeSkipSummary)
	}
}

// TestFlowRetryFinalizesRunWhenRestoreFails pins that a DB error raised inside
// restoreAutoCascadeSkippedDownstream still runs finalizeRunAfterRetry, so a failed restore can
// never leave the run stuck in 'running'.
func TestFlowRetryFinalizesRunWhenRestoreFails(t *testing.T) {
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2027, 3, 6, 17, 0, 0, 0, time.UTC))
	backend := &flowFuncExecBackend{fn: func(_ gate.ExecRequest) gate.ExecOutcome {
		return gate.ExecOutcome{Status: gate.ExecStatusPassed}
	}}
	store, eng := newCascadeEngine(t, clock, backend, WithAutoRepair(false))

	const runID = "run-restore-db-error"
	if _, err := eng.CreateRun(ctx, RunSpec{
		ID:    runID,
		Title: "restore db error still finalizes",
		Nodes: []NodeSpec{
			{ID: "probe", Kind: NodeKindExec, PromptSpec: "run probe"},
			{ID: "gate", Kind: NodeKindExec, PromptSpec: "run gate", DependsOn: []string{"probe"}},
		},
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	seedFlowNodeState(t, store, runID, "probe", "failed", "probe boom", nil)
	seedFlowNodeState(t, store, runID, "gate", "skipped", autoCascadeSkipSummary, int64(1))
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`, clock.Now().Unix(), runID); err != nil {
		t.Fatalf("mark run failed: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		CREATE TRIGGER flow_test_restore_error BEFORE UPDATE OF status ON flow_nodes
		WHEN NEW.id = 'gate' AND NEW.status = 'queued'
		BEGIN
			SELECT RAISE(ABORT, 'restore boom');
		END;`); err != nil {
		t.Fatalf("create restore error trigger: %v", err)
	}

	if _, retryErr := eng.RetryNode(ctx, runID, "probe"); retryErr == nil {
		t.Fatal("RetryNode(probe) err = nil, want the restore DB error")
	} else if !strings.Contains(retryErr.Error(), "restore boom") {
		t.Fatalf("RetryNode(probe) err = %v, want it to surface the restore DB error", retryErr)
	}
	var runStatus string
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT status FROM flow_runs WHERE id = ?;`, runID).Scan(&runStatus); qerr != nil {
		t.Fatalf("query flow_runs status: %v", qerr)
	}
	if runStatus == "running" {
		t.Fatalf("flow_runs.status = %q, want a finalized status after a restore DB error", runStatus)
	}
	if runStatus != "completed" {
		t.Fatalf("flow_runs.status = %q, want %q", runStatus, "completed")
	}
	rv, err := eng.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeStatus(t, rv, "probe", "done")
	gate := assertNodeStatus(t, rv, "gate", "skipped")
	if gate.ErrorSummary != autoCascadeSkipSummary {
		t.Fatalf("gate.ErrorSummary = %q, want %q while the restore write failed", gate.ErrorSummary, autoCascadeSkipSummary)
	}
}
