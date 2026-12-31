package flow_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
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

// staticExecBackend returns one fixed ExecOutcome so failure payload, tiering, and auto-dismiss
// paths are driven deterministically without a real execution backend.
type staticExecBackend struct {
	status      gate.ExecStatus
	stderr      string
	infraReason string
}

func (b *staticExecBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	out := gate.ExecOutcome{JobID: req.JobID, Status: b.status, Stderr: b.stderr, InfraReason: b.infraReason}
	if b.status != gate.ExecStatusPassed {
		out.ExitCode = 1
	}
	return out, nil
}

func (b *staticExecBackend) StopSession(context.Context, string) error { return nil }

// audit8dSetupFlowEnv mirrors setupFlowEnv (package flow) for the external flow_test package:
// it sandboxes HOME/XDG dirs and returns a store, event bus, and outbox worker on an injectable clock.
func audit8dSetupFlowEnv(t *testing.T, clock config.Clock) (*db.Store, *notify.EventBus, *notify.OutboxWorker) {
	t.Helper()
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
		d := filepath.Join(base, k)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		t.Setenv(k, d)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "db", "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	bus := notify.NewEventBus(64)
	ob, err := notify.NewOutboxWorker(store, nil, notify.WithClock(clock))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	return store, bus, ob
}

// audit8dSeedProjectAndSession seeds the project and origin session rows referenced by
// flow_runs.primary_project_id and outbox_notifications.session_id foreign keys.
func audit8dSeedProjectAndSession(t *testing.T, store *db.Store, projID, sessID string, now int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT OR IGNORE INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, ?, 'app', ?, ?, 'aqua', ?);`,
		projID, strings.ToUpper(projID[:3]), projID, t.TempDir(), now,
	); err != nil {
		t.Fatalf("insert project %s: %v", projID, err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, title, source, worktree_path, git_branch, engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES (?, ?, 'audit8d flow session', 'web', ?, ?, 'fake', 'fake-m', 'prof', 'idle', ?);`,
		sessID, projID, t.TempDir(), "ace/"+sessID, now,
	); err != nil {
		t.Fatalf("insert session %s: %v", sessID, err)
	}
}

// audit8dOutboxRow mirrors the outbox_notifications columns asserted by the audit_8d flow tests.
type audit8dOutboxRow struct {
	tier      int
	sessionID sql.NullString
	payload   string
	resolved  sql.NullInt64
}

// audit8dOutboxRows returns every outbox row for externalUpsertKey in insertion order.
func audit8dOutboxRows(t *testing.T, store *db.Store, externalUpsertKey string) []audit8dOutboxRow {
	t.Helper()
	rows, err := store.Reader().QueryContext(context.Background(),
		`SELECT tier, session_id, payload_json, resolved_at FROM outbox_notifications
		 WHERE external_upsert_key = ? ORDER BY id ASC;`, externalUpsertKey,
	)
	if err != nil {
		t.Fatalf("query outbox %s: %v", externalUpsertKey, err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close outbox rows %s: %v", externalUpsertKey, cerr)
		}
	}()
	var out []audit8dOutboxRow
	for rows.Next() {
		var r audit8dOutboxRow
		if serr := rows.Scan(&r.tier, &r.sessionID, &r.payload, &r.resolved); serr != nil {
			t.Fatalf("scan outbox %s: %v", externalUpsertKey, serr)
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatalf("iterate outbox %s: %v", externalUpsertKey, rerr)
	}
	return out
}

func assertAudit8DNodeResolution(t *testing.T, store *db.Store, runID, nodeID, want string) {
	t.Helper()
	var got string
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT resolution_state FROM flow_nodes WHERE id = ? AND run_id = ?;`, nodeID, runID,
	).Scan(&got); err != nil {
		t.Fatalf("query resolution_state %s/%s: %v", runID, nodeID, err)
	}
	if got != want {
		t.Fatalf("node %s resolution_state = %q, want %q", nodeID, got, want)
	}
}

// audit8dFailurePayload mirrors the enriched flow failure outbox payload contract.
type audit8dFailurePayload struct {
	Type      string `json:"type"`
	Kind      string `json:"kind"`
	Source    string `json:"source"`
	Title     string `json:"title"`
	Summary   string `json:"summary"`
	Body      string `json:"body"`
	RunID     string `json:"run_id"`
	NodeID    string `json:"node_id"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	RunTitle  string `json:"run_title"`
	NodeTitle string `json:"node_title"`
	ProjectID string `json:"project_id"`
	NodeKind  string `json:"node_kind"`
	Strikes   int    `json:"strikes"`
}

func TestAudit8DFlowFailureOutboxPayloadTieringAndCancelAutoDismiss(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC))
	store, bus, ob := audit8dSetupFlowEnv(t, clock)
	ctx := context.Background()
	audit8dSeedProjectAndSession(t, store, "proj-fail", "sess-fail", clock.Now().Unix())

	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithEventBus(bus), flow.WithOutbox(ob),
		flow.WithBackend(&staticExecBackend{status: gate.ExecStatusFailed, stderr: "boom: build failed"}))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	primary, originSID := "proj-fail", "sess-fail"
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		Title:            "Audit8D Failure Flow",
		PrimaryProjectID: &primary,
		OriginSessionID:  &originSID,
		Nodes: []flow.NodeSpec{{
			ID: "n-fail", Kind: flow.NodeKindExec, Title: "Build Step", PromptSpec: "echo build",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, ferr := eng.ExecuteRun(ctx, rv.ID); ferr == nil {
		t.Fatal("expected first ExecuteRun to fail")
	}

	// Strike 1 and 2 stay retriable (tier 2); strike 3 exhausts the budget and escalates to tier 1.
	for i, wantTier := range []int{2, 2, 1} {
		if i > 0 {
			if _, rerr := eng.RetryNode(ctx, rv.ID, "n-fail"); rerr == nil {
				t.Fatalf("expected retry %d to fail", i)
			}
		}
		rows := audit8dOutboxRows(t, store, "flow_node:n-fail")
		if len(rows) != i+1 {
			t.Fatalf("after strike %d outbox rows = %d, want %d", i+1, len(rows), i+1)
		}
		last := rows[len(rows)-1]
		if last.tier != wantTier {
			t.Fatalf("strike %d outbox tier = %d, want %d", i+1, last.tier, wantTier)
		}
		if !last.sessionID.Valid || last.sessionID.String != originSID {
			t.Fatalf("strike %d outbox session_id = %+v, want %q", i+1, last.sessionID, originSID)
		}
		if last.resolved.Valid {
			t.Fatalf("strike %d outbox row already resolved at %d", i+1, last.resolved.Int64)
		}
		var payload audit8dFailurePayload
		if jerr := json.Unmarshal([]byte(last.payload), &payload); jerr != nil {
			t.Fatalf("strike %d payload json: %v", i+1, jerr)
		}
		if payload.Type != "error" || payload.Kind != "flow_failed" {
			t.Fatalf("strike %d payload type/kind = %q/%q, want error/flow_failed", i+1, payload.Type, payload.Kind)
		}
		if payload.Title == "" || payload.Summary == "" || payload.Body == "" {
			t.Fatalf("strike %d payload title/summary/body must be non-empty: %+v", i+1, payload)
		}
		if !strings.Contains(payload.Title, "Audit8D Failure Flow") || !strings.Contains(payload.Title, "Build Step") {
			t.Fatalf("strike %d payload title = %q, want run and node titles", i+1, payload.Title)
		}
		if payload.RunTitle != "Audit8D Failure Flow" || payload.NodeTitle != "Build Step" {
			t.Fatalf("strike %d payload run_title/node_title = %q/%q", i+1, payload.RunTitle, payload.NodeTitle)
		}
		if payload.ProjectID != primary || payload.Source != primary {
			t.Fatalf("strike %d payload project_id/source = %q/%q, want %q", i+1, payload.ProjectID, payload.Source, primary)
		}
		if payload.RunID != rv.ID || payload.NodeID != "n-fail" || payload.Status != "failed" {
			t.Fatalf("strike %d payload ids/status = %q/%q/%q", i+1, payload.RunID, payload.NodeID, payload.Status)
		}
		if payload.Strikes != i+1 {
			t.Fatalf("strike %d payload strikes = %d, want %d", i+1, payload.Strikes, i+1)
		}
	}

	// CancelRun auto-dismisses the cancelled run's unresolved failed nodes and resolves their outbox rows.
	if cerr := eng.CancelRun(ctx, rv.ID); cerr != nil {
		t.Fatalf("CancelRun: %v", cerr)
	}
	cancelledRV, err := eng.GetRun(ctx, rv.ID)
	if err != nil {
		t.Fatalf("GetRun after CancelRun: %v", err)
	}
	if cancelledRV.Status != "cancelled" {
		t.Fatalf("run status after CancelRun = %q, want cancelled", cancelledRV.Status)
	}
	assertAudit8DNodeResolution(t, store, rv.ID, "n-fail", "auto_dismissed")
	for _, row := range audit8dOutboxRows(t, store, "flow_node:n-fail") {
		if !row.resolved.Valid {
			t.Fatal("n-fail outbox row still unresolved after CancelRun auto-dismiss")
		}
	}

	// infra_error pages immediately (tier 1) on the first strike, without any retry budget.
	infraEng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithEventBus(bus), flow.WithOutbox(ob),
		flow.WithBackend(&staticExecBackend{status: gate.ExecStatusInfraError, infraReason: "offload host offline"}))
	if err != nil {
		t.Fatalf("NewFlowEngine infra: %v", err)
	}
	infraRV, err := infraEng.CreateRun(ctx, flow.RunSpec{
		Title:            "Audit8D Infra Flow",
		PrimaryProjectID: &primary,
		OriginSessionID:  &originSID,
		Nodes: []flow.NodeSpec{{
			ID: "n-infra", Kind: flow.NodeKindExec, Title: "Offload Build", PromptSpec: "echo infra",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun infra: %v", err)
	}
	if _, ierr := infraEng.ExecuteRun(ctx, infraRV.ID); ierr == nil {
		t.Fatal("expected infra_error run to fail")
	}
	infraRows := audit8dOutboxRows(t, store, "flow_node:n-infra")
	if len(infraRows) != 1 {
		t.Fatalf("infra_error outbox rows = %d, want 1", len(infraRows))
	}
	if infraRows[0].tier != 1 {
		t.Fatalf("infra_error outbox tier = %d, want 1", infraRows[0].tier)
	}
	if !infraRows[0].sessionID.Valid || infraRows[0].sessionID.String != originSID {
		t.Fatalf("infra_error outbox session_id = %+v, want %q", infraRows[0].sessionID, originSID)
	}
	var infraPayload audit8dFailurePayload
	if jerr := json.Unmarshal([]byte(infraRows[0].payload), &infraPayload); jerr != nil {
		t.Fatalf("infra_error payload json: %v", jerr)
	}
	if infraPayload.Kind != "flow_failed" || infraPayload.Status != "infra_error" || infraPayload.NodeTitle != "Offload Build" {
		t.Fatalf("infra_error payload = %+v, want flow_failed/infra_error for Offload Build", infraPayload)
	}
}

func TestAudit8DSuccessorCompletedRunAutoDismissesPriorFailedRunNodes(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 12, 29, 9, 30, 0, 0, time.UTC))
	store, bus, ob := audit8dSetupFlowEnv(t, clock)
	ctx := context.Background()
	audit8dSeedProjectAndSession(t, store, "proj-succ", "sess-succ", clock.Now().Unix())

	eng, err := flow.NewFlowEngine(store, flow.WithClock(clock), flow.WithEventBus(bus), flow.WithOutbox(ob),
		flow.WithBackend(&recordingExecBackend{failOnce: true}))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	primary, originSID := "proj-succ", "sess-succ"

	failedRV, err := eng.CreateRun(ctx, flow.RunSpec{
		Title:            "Audit8D Failed Attempt",
		PrimaryProjectID: &primary,
		OriginSessionID:  &originSID,
		Nodes: []flow.NodeSpec{{
			ID: "n-attempt-1", Kind: flow.NodeKindExec, Title: "First Attempt", PromptSpec: "echo first",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun failed attempt: %v", err)
	}
	if _, ferr := eng.ExecuteRun(ctx, failedRV.ID); ferr == nil {
		t.Fatal("expected first attempt to fail")
	}
	assertAudit8DNodeResolution(t, store, failedRV.ID, "n-attempt-1", "unresolved")
	priorRows := audit8dOutboxRows(t, store, "flow_node:n-attempt-1")
	if len(priorRows) != 1 || priorRows[0].resolved.Valid {
		t.Fatalf("prior failed run outbox rows = %+v, want a single unresolved row", priorRows)
	}

	okRV, err := eng.CreateRun(ctx, flow.RunSpec{
		Title:            "Audit8D Retry Attempt",
		PrimaryProjectID: &primary,
		OriginSessionID:  &originSID,
		Nodes: []flow.NodeSpec{{
			ID: "n-attempt-2", Kind: flow.NodeKindExec, Title: "Second Attempt", PromptSpec: "echo second",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun retry attempt: %v", err)
	}
	doneRV, err := eng.ExecuteRun(ctx, okRV.ID)
	if err != nil {
		t.Fatalf("ExecuteRun retry attempt: %v", err)
	}
	if doneRV.Status != "completed" {
		t.Fatalf("retry run status = %q, want completed", doneRV.Status)
	}

	// The completed successor clears the earlier failed run's stale node and outbox alert.
	assertAudit8DNodeResolution(t, store, failedRV.ID, "n-attempt-1", "auto_dismissed")
	for _, row := range audit8dOutboxRows(t, store, "flow_node:n-attempt-1") {
		if !row.resolved.Valid {
			t.Fatal("prior failed run outbox row still unresolved after successor completed")
		}
	}
}

// audit8dFailExecBackend replays one scripted exec failure so the auto-repair classification
// gate can be exercised through the real exec node executor instead of a direct unit call.
type audit8dFailExecBackend struct {
	exitCode int
	stderr   string
}

func (b *audit8dFailExecBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	return gate.ExecOutcome{
		JobID:    req.JobID,
		Status:   gate.ExecStatusFailed,
		ExitCode: b.exitCode,
		Stderr:   b.stderr,
	}, nil
}

func (b *audit8dFailExecBackend) StopSession(context.Context, string) error { return nil }

// audit8dCountingAgentRunner counts RunAgentNode invocations so tests can assert that
// non-repairable exec failures spend zero escalated ACP repair turns.
type audit8dCountingAgentRunner struct {
	mu    sync.Mutex
	calls int
}

func (r *audit8dCountingAgentRunner) RunAgentNode(context.Context, flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return flow.AgentNodeResult{Summary: "repair turn"}, nil
}

func (r *audit8dCountingAgentRunner) SteerAgentNode(context.Context, string, string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, nil
}
func (r *audit8dCountingAgentRunner) StopAgentNode(context.Context, string) error { return nil }
func (r *audit8dCountingAgentRunner) ActiveWorkerCount() int                      { return 0 }

func (r *audit8dCountingAgentRunner) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestAudit8DExecFailureAutoRepairGateSkipsOperationalPlumbing(t *testing.T) {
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

	cases := []struct {
		name       string
		exitCode   int
		msg        string
		repairable bool
	}{
		// Genuine test/build failures must still escalate to a repair agent.
		{"S1 go test --- FAIL", 1, "--- FAIL: TestFoo (0.01s)", true},
		{"S2 go test FAIL pkg", 1, "FAIL\tgithub.com/AttODao/ace-lab/internal/flow\t0.5s", true},
		{"S3 panic", 1, "panic: runtime error: index out of range [3]", true},
		{"S4 build failed", 1, "# github.com/AttODao/ace-lab/internal/flow\n[build failed]", true},
		{"S5 syntax error", 1, "internal/flow/x.go:12:1: syntax error: unexpected EOF", true},
		// Operational, transport, missing-directory, and git plumbing failures must not escalate.
		{"S6 exit -1 signal or timeout", -1, "", false},
		{"S7 exit 255 remote transport", 255, "", false},
		{"S8 offload connection lost", 1, "offload: remote connection lost", false},
		{"S9 patch failed", 1, "error: patch failed: docs/design.md:1148", false},
		{"S10 patch applied with conflicts", 1, "Applied patch to 'foo' with conflicts.", false},
		{"S11 cannot rebase unstaged", 1, "error: cannot rebase: You have unstaged changes.", false},
		{"S12 cd missing dir (en)", 1, "sh: 2: cd: /missing/dir: No such file or directory", false},
		{"S13 cd missing dir (dash can't cd to)", 1, "sh: 2: cd: /missing/dir: can't cd to /missing/dir", false},
		{"S14 no valid patches in input", 1, "error: No valid patches in input (allow with \"--allow-empty\")", false},
		{"S15 patch does not apply", 1, "error: foo.patch: patch does not apply", false},
		{"S16 ssh host unreachable", 1, "ssh: connect to host attodesk port 22: No route to host", false},
		{"S17 not a git repository", 1, "fatal: not a git repository (or any of the parent directories): .git", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &audit8dFailExecBackend{exitCode: tc.exitCode, stderr: tc.msg}
			agents := &audit8dCountingAgentRunner{}
			eng, nerr := flow.NewFlowEngine(store,
				flow.WithBackend(backend),
				flow.WithAgentRunner(agents),
				flow.WithAutoRepair(true),
			)
			if nerr != nil {
				t.Fatalf("NewFlowEngine: %v", nerr)
			}
			rv, cerr := eng.CreateRun(ctx, flow.RunSpec{
				Title: "Exec AutoRepair Gate " + tc.name,
				Nodes: []flow.NodeSpec{
					{ID: "n-exec", Kind: flow.NodeKindExec, Title: "Run Gate", PromptSpec: "echo gate"},
				},
			})
			if cerr != nil {
				t.Fatalf("CreateRun: %v", cerr)
			}
			_, execErr := eng.ExecuteRun(ctx, rv.ID)
			if execErr == nil {
				t.Fatal("ExecuteRun: expected failure, got nil error")
			}
			calls := agents.Calls()
			if tc.repairable {
				if calls < 1 {
					t.Fatalf("repair agent calls = %d, want >= 1 for repairable failure %q", calls, tc.msg)
				}
				if strings.Contains(execErr.Error(), "not auto-repairable") {
					t.Fatalf("repairable failure %q was skipped as not auto-repairable: %v", tc.msg, execErr)
				}
				return
			}
			if calls != 0 {
				t.Fatalf("repair agent calls = %d, want 0 for non-repairable failure %q", calls, tc.msg)
			}
			if !strings.Contains(execErr.Error(), "not auto-repairable") {
				t.Fatalf("error %v does not report a non-repairable skip reason", execErr)
			}
		})
	}
}

// TestAudit8DResolveExecWorktreeInheritsNilProjectAncestor locks the parity between the
// NodeKindSelect ancestor branch and the regular ancestor branch of resolveExecWorktree:
// an ancestor node with a nil project_id (legacy/session-scoped nodes) still hands its
// worktree down to a downstream exec node that names an explicit project.
func TestAudit8DResolveExecWorktreeInheritsNilProjectAncestor(t *testing.T) {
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

	wantWT := filepath.Join(t.TempDir(), "legacy-wt")
	now := time.Now().Unix()
	audit8dSeedProjectAndSession(t, store, "alpha", "sess-alpha", now)
	audit8dSeedProjectAndSession(t, store, "beta", "sess-beta", now)
	be := &recordingExecBackend{}
	eng, err := flow.NewFlowEngine(store,
		flow.WithBackend(be),
		flow.WithAgentRunner(&recordingAgentRunner{}),
		flow.WithNodeExecutor(&customWTExecutor{wt: wantWT}),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := eng.CreateRun(ctx, flow.RunSpec{
		Title: "Nil Project Ancestor WT Flow",
		Nodes: []flow.NodeSpec{
			{ID: "n-legacy", Kind: "custom_wt", Title: "Legacy Worktree Node"},
			{ID: "n-exec", Kind: flow.NodeKindExec, ProjectID: "alpha", Title: "Run Tests", PromptSpec: "echo ok", DependsOn: []string{"n-legacy"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := eng.ExecuteRun(ctx, rv.ID); err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	be.mu.Lock()
	gotWT := be.seenWT
	be.mu.Unlock()
	if gotWT != wantWT {
		t.Fatalf("exec node worktree = %q, want inherited nil-project ancestor worktree %q", gotWT, wantWT)
	}

	// A genuinely different project must still block inheritance so the relaxation stays scoped.
	be2 := &recordingExecBackend{}
	eng2, err := flow.NewFlowEngine(store,
		flow.WithBackend(be2),
		flow.WithAgentRunner(&recordingAgentRunner{}),
		flow.WithNodeExecutor(&customWTExecutor{wt: wantWT}),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine2: %v", err)
	}
	rv2, err := eng2.CreateRun(ctx, flow.RunSpec{
		Title: "Mismatched Project WT Flow",
		Nodes: []flow.NodeSpec{
			{ID: "n-other", Kind: "custom_wt", ProjectID: "beta", Title: "Other Project Worktree Node"},
			{ID: "n-exec-2", Kind: flow.NodeKindExec, ProjectID: "alpha", Title: "Run Tests", PromptSpec: "echo ok", DependsOn: []string{"n-other"}},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun2: %v", err)
	}
	if _, err := eng2.ExecuteRun(ctx, rv2.ID); err != nil {
		t.Fatalf("ExecuteRun2: %v", err)
	}
	be2.mu.Lock()
	gotWT2 := be2.seenWT
	be2.mu.Unlock()
	if gotWT2 != "" {
		t.Fatalf("exec node worktree = %q, want empty for mismatched project ancestor", gotWT2)
	}
}
