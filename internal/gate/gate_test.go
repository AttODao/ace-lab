package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
)

func setupGateEnv(t *testing.T, clock config.Clock) (string, *db.Store, *blobs.Store, *notify.EventBus, *notify.OutboxWorker) {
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
	ob, err := notify.NewOutboxWorker(store, nil, notify.WithClock(clock))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	return base, store, bs, bus, ob
}

func seedSession(t *testing.T, store *db.Store, sid, wt string, now int64) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES (?, 'gate session', 'web', ?, 'e', 'm', 'p', 'running', ?);`,
		sid, wt, now,
	); err != nil {
		t.Fatalf("seedSession %s: %v", sid, err)
	}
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
		t.Fatalf("open fifo for write %s: %v", path, err)
	}
	if _, werr := f.WriteString("go\n"); werr != nil {
		if cerr := f.Close(); cerr != nil {
			t.Fatalf("write/close fifo: %v / %v", werr, cerr)
		}
		t.Fatalf("write fifo: %v", werr)
	}
	if cerr := f.Close(); cerr != nil {
		t.Fatalf("close fifo: %v", cerr)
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

func TestAutoDetachOnQueueWaitAndSyncExecTimeoutDeterministicClock(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, _, bus, _ := setupGateEnv(t, clock)
	seedSession(t, store, "s-queue", base, clock.Now().Unix())
	seedSession(t, store, "s-sync", base, clock.Now().Unix())

	sub := bus.Subscribe(16)
	defer sub.Close()

	startedCh := make(chan int, 4)
	queuedCh := make(chan string, 4)
	syncArmedCh := make(chan string, 4)
	completedCh := make(chan ExecOutcome, 4)

	execCfg := config.ExecutionConfig{
		LightConcurrency:  4,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 60,
		SyncExecTimeoutS:  180,
		ActivityTimeoutS:  600,
	}
	ex := NewLocalExecutor(execCfg,
		WithLocalClock(clock),
		WithLocalStore(store),
		WithLocalEventBus(bus),
		WithLocalHooks(ExecutorHooks{
			OnQueued: func(jobID, _ string) { queuedCh <- jobID },
			OnStarted: func(_, _ string, pid int) {
				startedCh <- pid
			},
			OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
			OnCompleted:      func(_ string, out ExecOutcome) { completedCh <- out },
		}),
	)

	// Subtest 1: Hold heavySem with FIFO-gated job, verify detached_queued after 60s fake clock.
	fifo1 := filepath.Join(base, "hold1.fifo")
	makeFIFO(t, fifo1)
	holdDone := make(chan ExecOutcome, 1)
	go func() {
		out, err := ex.SubmitOrRun(context.Background(), ExecRequest{
			JobID:     "job-hold",
			SessionID: "s-hold",
			Cmd:       "cat " + fifo1,
			LockClass: "heavy",
		})
		if err != nil {
			t.Errorf("hold job err: %v", err)
		}
		holdDone <- out
	}()
	<-startedCh
	if gotID := <-syncArmedCh; gotID != "job-hold" {
		t.Fatalf("syncArmed jobID = %q, want job-hold", gotID)
	}

	detachedQ := make(chan ExecOutcome, 1)
	go func() {
		out, err := ex.SubmitOrRun(context.Background(), ExecRequest{
			JobID:     "job-queued",
			SessionID: "s-queue",
			Cmd:       "echo queued-ok",
			LockClass: "heavy",
		})
		if err != nil {
			t.Errorf("queued job err: %v", err)
		}
		detachedQ <- out
	}()
	if gotID := <-queuedCh; gotID != "job-queued" {
		t.Fatalf("queued jobID = %q, want job-queued", gotID)
	}
	clock.Advance(60 * time.Second)
	qOut := <-detachedQ
	if qOut.Status != ExecStatusDetachedQueued || qOut.JobID != "job-queued" {
		t.Fatalf("expected detached_queued, got %+v", qOut)
	}
	var attState string
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state FROM sessions WHERE id = 's-queue';`,
	).Scan(&attState); err != nil || attState != "waiting_exec" {
		t.Fatalf("s-queue attention_state = %q err=%v, want waiting_exec", attState, err)
	}

	releaseFIFO(t, fifo1)
	if res := <-holdDone; res.Status != ExecStatusPassed {
		t.Fatalf("hold job status = %s, want passed", res.Status)
	}
	// Drain wake event from EventBus for job-queued.
	ctxWait, cancelWait := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelWait()
	select {
	case ev := <-sub.C():
		if ev.Kind != "exec_completed" || ev.SessionID != "s-queue" {
			t.Fatalf("unexpected wake event: %+v", ev)
		}
	case <-ctxWait.Done():
		t.Fatal("timed out waiting for detached_queued completion event")
	}
	<-completedCh // job-hold
	<-completedCh // job-queued
	<-startedCh   // job-queued started after hold released

	// Subtest 2: Running job exceeds SyncExecTimeoutS (180s) -> detached_running without killing child.
	fifo2 := filepath.Join(base, "hold2.fifo")
	makeFIFO(t, fifo2)
	syncOutCh := make(chan ExecOutcome, 1)
	go func() {
		out, err := ex.SubmitOrRun(context.Background(), ExecRequest{
			JobID:     "job-sync",
			SessionID: "s-sync",
			Cmd:       "cat " + fifo2,
			LockClass: "heavy",
		})
		if err != nil {
			t.Errorf("sync job err: %v", err)
		}
		syncOutCh <- out
	}()
	syncPID := <-startedCh
	if gotID := <-syncArmedCh; gotID != "job-sync" {
		t.Fatalf("syncArmed jobID = %q, want job-sync", gotID)
	}
	clock.Advance(180 * time.Second)
	sOut := <-syncOutCh
	if sOut.Status != ExecStatusDetachedRunning {
		t.Fatalf("expected detached_running, got %+v", sOut)
	}
	if err := syscall.Kill(syncPID, 0); err != nil {
		t.Fatalf("detached_running must NOT kill active child (pid=%d err=%v)", syncPID, err)
	}
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state FROM sessions WHERE id = 's-sync';`,
	).Scan(&attState); err != nil || attState != "waiting_exec" {
		t.Fatalf("s-sync attention_state = %q err=%v, want waiting_exec", attState, err)
	}
	releaseFIFO(t, fifo2)
	select {
	case ev := <-sub.C():
		if ev.Kind != "exec_completed" || ev.SessionID != "s-sync" {
			t.Fatalf("unexpected sync wake event: %+v", ev)
		}
	case <-ctxWait.Done():
		t.Fatal("timed out waiting for detached_running completion event")
	}
	if done := <-completedCh; done.Status != ExecStatusPassed {
		t.Fatalf("detached_running completion status = %s, want passed", done.Status)
	}
	requireESRCH(t, syncPID)
}

func TestHttpOffloadBrokerRealStrataWakeProtocolAndExitCodes(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, _, _, _ := setupGateEnv(t, clock)
	seedSession(t, store, "s-offload", base, clock.Now().Unix())

	var (
		mu              sync.Mutex
		mode            = "wol"
		leasePostCount  atomic.Int32
		statusPollCount atomic.Int32
		hbCount         atomic.Int32
		deleteCount     atomic.Int32
		lastLeaseBody   map[string]any
		lastHBBodies    []map[string]any
		lastDeletedPath string
	)
	hbDoneCh := make(chan struct{}, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			n := statusPollCount.Add(1)
			mu.Lock()
			if mode == "wol" && n >= 2 {
				mode = "ready"
			}
			cur := mode
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if _, err := fmt.Fprintf(w, `{"state":%q}`, cur); err != nil {
				return
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/leases":
			raw, rerr := io.ReadAll(r.Body)
			if rerr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var parsed map[string]any
			if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			lastLeaseBody = parsed
			cur := mode
			mu.Unlock()
			leasePostCount.Add(1)
			switch cur {
			case "wol":
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, err := w.Write([]byte(`{"code":"HOST_OFFLINE"}`)); err != nil {
					return
				}
			case "paused":
				w.WriteHeader(http.StatusLocked)
				if _, err := w.Write([]byte(`{"code":"PAUSED_BY_HUMAN"}`)); err != nil {
					return
				}
			case "draining":
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, err := w.Write([]byte(`{"code":"DRAINING_HUMAN"}`)); err != nil {
					return
				}
			case "offline_forever":
				w.WriteHeader(http.StatusServiceUnavailable)
				if _, err := w.Write([]byte(`{"code":"HOST_OFFLINE"}`)); err != nil {
					return
				}
			default:
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
					return
				}
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/heartbeat"):
			raw, rerr := io.ReadAll(r.Body)
			if rerr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var parsed map[string]any
			if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			lastHBBodies = append(lastHBBodies, parsed)
			mu.Unlock()
			hbCount.Add(1)
			select {
			case hbDoneCh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/leases/"):
			mu.Lock()
			lastDeletedPath = r.URL.Path
			mu.Unlock()
			deleteCount.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Write fake offload CLI binary supporting direct argv: "fake-offload run -- sh -lc <cmd>".
	fakeOffload := filepath.Join(base, "fake-offload")
	script := `#!/bin/sh
if [ "$1" = "run" ]; then shift; fi
if [ "$1" = "--" ]; then shift; fi
exec "$@"
`
	if err := os.WriteFile(fakeOffload, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-offload: %v", err)
	}

	wolArmed := make(chan struct{}, 4)
	hbArmed := make(chan string, 2)
	started := make(chan int, 2)

	broker := NewHttpOffloadBroker(config.ExecutionConfig{
		OffloadBrokerURL:   srv.URL,
		OffloadCommand:     fakeOffload + " run",
		OffloadLeaseTTLSec: 120,
		OffloadWoLGraceSec: 600,
		ActivityTimeoutS:   600,
	},
		WithOffloadClock(clock),
		WithOffloadPollInterval(5*time.Second),
		WithOffloadHooks(ExecutorHooks{
			OnWoLPollTickArmed: func(_ string) {
				select {
				case wolArmed <- struct{}{}:
				default:
				}
			},
			OnHeartbeatArmed: func(_, leaseID string) {
				select {
				case hbArmed <- leaseID:
				default:
				}
			},
			OnStarted: func(_, _ string, pid int) {
				select {
				case started <- pid:
				default:
				}
			},
		}),
	)

	fifo := filepath.Join(base, "offload.fifo")
	makeFIFO(t, fifo)
	outCh := make(chan ExecOutcome, 1)
	go func() {
		out, err := broker.SubmitOrRun(context.Background(), ExecRequest{
			JobID:     "oj-1",
			SessionID: "s-offload",
			Cmd:       "cat " + fifo,
			Backend:   "offload",
			Kind:      "offload",
		})
		if err != nil {
			t.Errorf("SubmitOrRun err: %v", err)
		}
		outCh <- out
	}()

	// Wait for WoL poll ticker arming, then advance 2 ticks (2x5s) to wake host.
	<-wolArmed
	clock.Advance(5 * time.Second)
	waitPoll(t, &statusPollCount, 1)
	clock.Advance(5 * time.Second)
	waitPoll(t, &statusPollCount, 2)

	leaseID := <-hbArmed
	<-started
	clock.Advance(40 * time.Second) // ttl_sec / 3
	<-hbDoneCh

	releaseFIFO(t, fifo)
	out := <-outCh
	if out.Status != ExecStatusPassed {
		t.Fatalf("expected passed, got %+v", out)
	}
	if deleteCount.Load() != 1 || hbCount.Load() < 1 {
		t.Fatalf("expected deleteCount=1 hbCount>=1, got del=%d hb=%d", deleteCount.Load(), hbCount.Load())
	}
	mu.Lock()
	if lastLeaseBody["ttl_sec"] != float64(120) || lastLeaseBody["wake"] != true || lastLeaseBody["kind"] != "offload" {
		mu.Unlock()
		t.Fatalf("unexpected lease POST body: %+v", lastLeaseBody)
	}
	if lastDeletedPath != "/v1/leases/"+leaseID {
		mu.Unlock()
		t.Fatalf("deleted path = %q, want /v1/leases/%s", lastDeletedPath, leaseID)
	}
	if len(lastHBBodies) == 0 || lastHBBodies[0]["ttl_sec"] != float64(120) {
		mu.Unlock()
		t.Fatalf("unexpected heartbeat bodies: %+v", lastHBBodies)
	}
	mu.Unlock()

	// Test 423 PAUSED_BY_HUMAN, 503 DRAINING_HUMAN, and 503 WoL grace timeout -> 0 strikes.
	gr := NewGateRunner(broker, WithGateStore(store), WithGatePolicy(policy.NewBroker(nil)), WithGateClock(clock))
	for _, tc := range []struct {
		name string
		mode string
		adv  bool
	}{
		{"423 paused", "paused", false},
		{"503 draining", "draining", false},
		{"503 wol timeout", "offline_forever", true},
	} {
		mu.Lock()
		mode = tc.mode
		mu.Unlock()
		pctx := &policy.SessionContext{SessionID: "s-offload", WorktreePath: base}
		done := make(chan GateRunResult, 1)
		go func() {
			res, gerr := gr.Run(context.Background(), GateRunRequest{
				SessionID:     "s-offload",
				WorktreePath:  base,
				PolicyContext: pctx,
				RepoConfig:    config.ProjectRepoConfig{Gates: []config.GateSpec{{Name: tc.name, Cmd: "true", Backend: "offload"}}},
			})
			if gerr == nil {
				t.Errorf("%s expected non-nil infra error", tc.name)
			}
			done <- res
		}()
		if tc.adv {
			<-wolArmed
			clock.Advance(601 * time.Second)
		}
		res := <-done
		if res.VerificationStatus != "infra_error" || pctx.ConsecutiveGateFailures != 0 {
			t.Fatalf("%s expected infra_error & 0 strikes, got status=%s strikes=%d", tc.name, res.VerificationStatus, pctx.ConsecutiveGateFailures)
		}
	}

	// Test offload exit codes 75, 78, 255 (infra_error, 0 strikes) vs exit 1 (failed, +1 strike).
	mu.Lock()
	mode = "ready"
	mu.Unlock()
	for _, code := range []int{75, 78, 255} {
		pctx := &policy.SessionContext{SessionID: "s-offload", WorktreePath: base}
		res, gerr := gr.Run(context.Background(), GateRunRequest{
			SessionID:     "s-offload",
			WorktreePath:  base,
			PolicyContext: pctx,
			RepoConfig:    config.ProjectRepoConfig{Gates: []config.GateSpec{{Name: fmt.Sprintf("exit-%d", code), Cmd: fmt.Sprintf("exit %d", code), Backend: "offload"}}},
		})
		if gerr == nil || res.VerificationStatus != "infra_error" || pctx.ConsecutiveGateFailures != 0 {
			t.Fatalf("offload exit %d expected infra_error/0 strikes, got status=%s strikes=%d err=%v", code, res.VerificationStatus, pctx.ConsecutiveGateFailures, gerr)
		}
	}
	var dbStrikes int
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT consecutive_gate_failures FROM sessions WHERE id = 's-offload';`,
	).Scan(&dbStrikes); err != nil || dbStrikes != 0 {
		t.Fatalf("DB consecutive_gate_failures after infra errors = %d err=%v, want 0", dbStrikes, err)
	}

	pctx := &policy.SessionContext{SessionID: "s-offload", WorktreePath: base}
	failRes, failErr := gr.Run(context.Background(), GateRunRequest{
		SessionID:     "s-offload",
		WorktreePath:  base,
		PolicyContext: pctx,
		RepoConfig:    config.ProjectRepoConfig{Gates: []config.GateSpec{{Name: "real-fail", Cmd: "exit 1", Backend: "offload"}}},
	})
	if failErr == nil || failRes.VerificationStatus != "failed" || pctx.ConsecutiveGateFailures != 1 {
		t.Fatalf("exit 1 expected failed/1 strike, got status=%s strikes=%d err=%v", failRes.VerificationStatus, pctx.ConsecutiveGateFailures, failErr)
	}
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT consecutive_gate_failures FROM sessions WHERE id = 's-offload';`,
	).Scan(&dbStrikes); err != nil || dbStrikes != 1 {
		t.Fatalf("DB consecutive_gate_failures after exit 1 = %d err=%v, want 1", dbStrikes, err)
	}
}

func waitPoll(t *testing.T, cnt *atomic.Int32, want int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tk := time.NewTicker(2 * time.Millisecond)
	defer tk.Stop()
	for cnt.Load() < want {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for poll count %d (got %d)", want, cnt.Load())
		case <-tk.C:
		}
	}
}

func TestPostApplyProbesPreApplyRefInjectionAndTimeoutRollback(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, _, bus, ob := setupGateEnv(t, clock)
	seedSession(t, store, "s-probe", base, clock.Now().Unix())

	gr := NewGateRunner(NewLocalExecutor(config.ExecutionConfig{}),
		WithGateStore(store),
		WithGatePolicy(policy.NewBroker(nil)),
		WithGateEventBus(bus),
		WithGateOutbox(ob),
		WithGateClock(clock),
	)

	// Subtest A: rollback succeeds -> rolled_back, +1 strike.
	rbFile := filepath.Join(base, "rolled-back-ref.txt")
	pctxA := &policy.SessionContext{SessionID: "s-probe", WorktreePath: base}
	resA, errA := gr.Run(context.Background(), GateRunRequest{
		SessionID:     "s-probe",
		WorktreePath:  base,
		PolicyContext: pctxA,
		RepoConfig: config.ProjectRepoConfig{
			PostApplyProbes: []config.PostApplyProbeSpec{{
				Name:          "probe-a",
				PreCaptureCmd: "echo ref-v411",
				ApplyCmd:      "true",
				ProbeCmd:      "exit 1",
				RollbackCmd:   "printf '%s' {pre_apply_ref} > " + rbFile,
				TimeoutSec:    5,
			}},
		},
	})
	if errA == nil || resA.VerificationStatus != "rolled_back" || pctxA.ConsecutiveGateFailures != 1 {
		t.Fatalf("Subtest A unexpected: status=%s strikes=%d err=%v", resA.VerificationStatus, pctxA.ConsecutiveGateFailures, errA)
	}
	if data, rerr := os.ReadFile(rbFile); rerr != nil || string(data) != "ref-v411" {
		t.Fatalf("Subtest A rollback ref = %q err=%v, want ref-v411", string(data), rerr)
	}

	// Subtest B: probe & rollback both fail -> failed, handoff, pending HandoffCard containing ref-v411.
	resB, errB := gr.Run(context.Background(), GateRunRequest{
		SessionID:    "s-probe",
		WorktreePath: base,
		RepoConfig: config.ProjectRepoConfig{
			PostApplyProbes: []config.PostApplyProbeSpec{{
				Name:          "probe-b",
				PreCaptureCmd: "echo ref-v411",
				ApplyCmd:      "true",
				ProbeCmd:      "exit 1",
				RollbackCmd:   "exit 1",
				TimeoutSec:    5,
			}},
		},
	})
	if errB == nil || resB.VerificationStatus != "failed" || resB.AttentionState != "handoff" || len(resB.HandoffCardIDs) != 1 {
		t.Fatalf("Subtest B unexpected: %+v err=%v", resB, errB)
	}
	var cardJSON string
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT card_json FROM handoff_cards WHERE id = ? AND status = 'pending';`, resB.HandoffCardIDs[0],
	).Scan(&cardJSON); err != nil || !strings.Contains(cardJSON, "ref-v411") {
		t.Fatalf("Subtest B handoff card missing ref-v411: %q err=%v", cardJSON, err)
	}

	// Subtest C: {pre_apply_ref} shell injection defense (0 files created, escalates to Tier 1 HandoffCard).
	pwnFile := filepath.Join(base, "pwn")
	injectCmds := []string{
		fmt.Sprintf("printf 'v1; touch %s'", pwnFile),
		fmt.Sprintf("printf 'v1\\ntouch %s'", pwnFile),
		fmt.Sprintf("printf '$(touch %s)'", pwnFile),
	}
	for i, capCmd := range injectCmds {
		po, cardID, ierr := gr.RunPostApplyProbe(context.Background(), "s-probe", base, config.PostApplyProbeSpec{
			Name:          fmt.Sprintf("inj-%d", i),
			PreCaptureCmd: capCmd,
			ApplyCmd:      "true",
			ProbeCmd:      "exit 1",
			RollbackCmd:   "echo {pre_apply_ref}",
			TimeoutSec:    5,
		})
		if !errors.Is(ierr, ErrUnsafePreApplyRef) || po.VerificationStatus != "failed" || cardID == "" {
			t.Fatalf("Subtest C[%d] expected ErrUnsafePreApplyRef + handoff card, got po=%+v card=%q err=%v", i, po, cardID, ierr)
		}
		if _, serr := os.Stat(pwnFile); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("Subtest C[%d] shell injection created %s!", i, pwnFile)
		}
	}

	// Subtest D: probe_cmd blocks past timeout_sec -> probe PGID killed (ESRCH), rollback restores ref-v411.
	pidFile := filepath.Join(base, "probe.pid")
	rbTimeoutFile := filepath.Join(base, "rb-timeout.txt")
	poD, _, errD := gr.RunPostApplyProbe(context.Background(), "s-probe", base, config.PostApplyProbeSpec{
		Name:          "probe-timeout",
		PreCaptureCmd: "echo ref-v411",
		ApplyCmd:      "true",
		ProbeCmd:      fmt.Sprintf("echo $$ > %s; exec sleep 60", pidFile),
		RollbackCmd:   "printf '%s' {pre_apply_ref} > " + rbTimeoutFile,
		TimeoutSec:    1,
	})
	if errD == nil || poD.VerificationStatus != "rolled_back" {
		t.Fatalf("Subtest D expected rolled_back on timeout, got po=%+v err=%v", poD, errD)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("Subtest D read pidfile: %v", err)
	}
	var pid int
	if _, serr := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &pid); serr != nil {
		t.Fatalf("Subtest D parse pid: %v", serr)
	}
	requireESRCH(t, pid)
	if data, rerr := os.ReadFile(rbTimeoutFile); rerr != nil || string(data) != "ref-v411" {
		t.Fatalf("Subtest D rollback file = %q err=%v, want ref-v411", string(data), rerr)
	}
}

type fakeReviewer struct {
	mu       sync.Mutex
	calls    []ReviewerRequest
	failAll  bool
	passOnce bool
}

func (f *fakeReviewer) Review(_ context.Context, req ReviewerRequest) (ReviewerResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.failAll {
		return ReviewerResponse{Verdict: "fail", Findings: []string{fmt.Sprintf("stage %d issue r%d", req.Stage, req.Round)}}, nil
	}
	if f.passOnce {
		return ReviewerResponse{Verdict: "pass"}, nil
	}
	return ReviewerResponse{Verdict: "pass"}, nil
}

func TestGatePrePolicyTwoStageReviewerAndSameErrorReplan(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	base, store, _, _, _ := setupGateEnv(t, clock)
	seedSession(t, store, "s-gate", base, clock.Now().Unix())

	var mwCalls []string
	mwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stage string `json:"stage"`
			Text  string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mwCalls = append(mwCalls, body.Stage)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"text": body.Stage + ":" + body.Text}); err != nil {
			return
		}
	}))
	defer mwSrv.Close()

	mw, err := acp.NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID: "mw-test", Kind: "http_json", Endpoint: mwSrv.URL, Stage: "both", TimeoutS: 5,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec: %v", err)
	}

	rev := &fakeReviewer{passOnce: true}
	gr := NewGateRunner(NewLocalExecutor(config.ExecutionConfig{}),
		WithGateStore(store),
		WithGatePolicy(policy.NewBroker(nil)),
		WithGateMiddleware(acp.NewMiddlewareChain(mw)),
		WithGateReviewer(rev),
		WithGateClock(clock),
	)

	repoCfg := config.ProjectRepoConfig{
		Policy: config.RepoPolicyConfig{
			MaxSubsystemsPerWave: 1,
			ReproduceBeforeFix:   true,
			SensitiveGlobs:       []string{"**/auth/**"},
		},
		SubsystemGlobs: map[string][]string{
			"audio": {"**/audio/**"},
			"input": {"**/input/**"},
		},
	}

	// max_subsystems_per_wave = 1 rejects multi-subsystem diff.
	if _, err := gr.Run(context.Background(), GateRunRequest{
		SessionID:    "s-gate",
		WorktreePath: base,
		ChangedFiles: []string{"pkg/audio/a.go", "pkg/input/b.go"},
		RepoConfig:   repoCfg,
	}); !errors.Is(err, ErrTooManySubsystems) {
		t.Fatalf("expected ErrTooManySubsystems, got %v", err)
	}

	// reproduce_before_fix = true blocks bugfix without repro_evidence_ref.
	if _, err := gr.Run(context.Background(), GateRunRequest{
		SessionID:    "s-gate",
		TaskKind:     "bugfix",
		WorktreePath: base,
		ChangedFiles: []string{"pkg/audio/a.go"},
		RepoConfig:   repoCfg,
	}); !errors.Is(err, ErrMissingReproProof) {
		t.Fatalf("expected ErrMissingReproProof, got %v", err)
	}

	// Valid bugfix + mandatory/sensitive/150-line triggers run 2-stage reviewer + middleware chain.
	for _, tc := range []struct {
		name       string
		files      []string
		lines      int
		strictness string
	}{
		{"changedLines >= 150", []string{"pkg/audio/a.go"}, 150, "standard"},
		{"sensitive_globs hit", []string{"internal/auth/jwt.go"}, 10, "standard"},
		{"mandatory strictness", []string{"pkg/audio/a.go"}, 5, "mandatory"},
	} {
		rev.calls = nil
		mwCalls = nil
		prof := config.ModelBehaviorProfile{}
		prof.WorkflowPolicy.ReviewStrictness = tc.strictness
		prof.WorkflowPolicy.Middleware = []string{"mw-test"}
		res, rerr := gr.Run(context.Background(), GateRunRequest{
			SessionID:        "s-gate",
			TaskKind:         "bugfix",
			ReproEvidenceRef: "repro-log-1",
			WorktreePath:     base,
			ChangedFiles:     tc.files,
			ChangedLines:     tc.lines,
			RepoConfig:       repoCfg,
			Profile:          prof,
			MiddlewareText:   "hello",
		})
		if rerr != nil || res.VerificationStatus != "passed" || !res.ReviewVerdict.Triggered || len(rev.calls) != 2 {
			t.Fatalf("%s failed: res=%+v calls=%d err=%v", tc.name, res, len(rev.calls), rerr)
		}
		if strings.Join(mwCalls, ",") != "pre_prompt,post_response" || res.MiddlewareOutput != "post_response:pre_prompt:hello" {
			t.Fatalf("%s middleware unexpected: calls=%v out=%q", tc.name, mwCalls, res.MiddlewareOutput)
		}
	}

	// 2-stage reviewer unresolved after 2 auto-return rounds -> blocked.
	revFail := &fakeReviewer{failAll: true}
	grFailRev := NewGateRunner(NewLocalExecutor(config.ExecutionConfig{}),
		WithGateStore(store),
		WithGatePolicy(policy.NewBroker(nil)),
		WithGateReviewer(revFail),
		WithGateClock(clock),
	)
	var revRounds []int
	profMand := config.ModelBehaviorProfile{}
	profMand.WorkflowPolicy.ReviewStrictness = "mandatory"
	blkRes, blkErr := grFailRev.Run(context.Background(), GateRunRequest{
		SessionID:    "s-gate",
		WorktreePath: base,
		Profile:      profMand,
		AutoReturnFn: func(_ context.Context, _ string, round int, _ []string) error {
			revRounds = append(revRounds, round)
			return nil
		},
	})
	if !errors.Is(blkErr, ErrReviewerBlocked) || blkRes.AttentionState != "blocked" || len(revRounds) != 2 {
		t.Fatalf("expected ErrReviewerBlocked after 2 rounds, got res=%+v rounds=%v err=%v", blkRes, revRounds, blkErr)
	}

	// max_same_error_before_replan = 2: timestamps & line numbers normalize to same fingerprint.
	seedSession(t, store, "s-replan", base, clock.Now().Unix())
	pctxR := &policy.SessionContext{SessionID: "s-replan", WorktreePath: base}
	profRep := config.ModelBehaviorProfile{}
	profRep.WorkflowPolicy.MaxSameErrorBeforeReplan = 2
	cfg1 := config.ProjectRepoConfig{Gates: []config.GateSpec{{Name: "g", Cmd: "echo '2026-06-01T12:00:01Z foo.go:10:2: boom' >&2; exit 1"}}}
	cfg2 := config.ProjectRepoConfig{Gates: []config.GateSpec{{Name: "g", Cmd: "echo '2026-06-01T12:05:99Z foo.go:99:8: boom' >&2; exit 1"}}}
	r1, r1Err := gr.Run(context.Background(), GateRunRequest{SessionID: "s-replan", TurnSeq: 1, WorktreePath: base, PolicyContext: pctxR, RepoConfig: cfg1, Profile: profRep})
	if r1Err == nil || r1.ReplanTriggered {
		t.Fatalf("first failure must fail without triggering replan: err=%v trig=%v", r1Err, r1.ReplanTriggered)
	}
	r2, r2Err := gr.Run(context.Background(), GateRunRequest{SessionID: "s-replan", TurnSeq: 2, WorktreePath: base, PolicyContext: pctxR, RepoConfig: cfg2, Profile: profRep})
	if r2Err == nil || !r2.ReplanTriggered || !pctxR.ReplanRequired || r1.ReplanFingerprint != r2.ReplanFingerprint {
		t.Fatalf("expected replan trigger on same normalized fingerprint: r1=%+v r2=%+v replanReq=%v err=%v", r1, r2, pctxR.ReplanRequired, r2Err)
	}
	var deltaCnt int
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM events WHERE session_id = 's-replan' AND kind = 'state_delta';`,
	).Scan(&deltaCnt); err != nil || deltaCnt != 1 {
		t.Fatalf("expected 1 state_delta event for replan, got %d err=%v", deltaCnt, err)
	}
}
