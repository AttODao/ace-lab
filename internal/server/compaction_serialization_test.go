package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/ship"
)

// gatedCloseDriver embeds *flexStubDriver and adds an optional Close hook so tests can
// pause ResetSessionForReplay deterministically without time.Sleep (S5).
type gatedCloseDriver struct {
	*flexStubDriver
	onClose func()
}

func (d *gatedCloseDriver) Close() {
	if d.onClose != nil {
		d.onClose()
	}
}

func newGatedHarness(t *testing.T, drv acp.EngineDriver, serverOptsMut func(*Options), initGitRepo bool) *dispatchHarness {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")
	repoDir := filepath.Join(base, "repo")
	for _, d := range []string{dataDir, runDir, filepath.Join(repoDir, ".ace")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"), []byte("[[gates]]\nname = \"unit\"\ncmd = \"true\"\n"), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	if initGitRepo {
		initTestGitRepo(t, repoDir)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	noAutoTitle := config.DefaultUserSettings()
	noAutoTitle.AutoTitleInterval = 0
	if err := store.SaveUserSettings(context.Background(), noAutoTitle, 1); err != nil {
		t.Fatalf("SaveUserSettings: %v", err)
	}

	dcfg := config.DaemonConfig{
		ListenAddr:     "127.0.0.1:0",
		DataDir:        dataDir,
		RuntimeDir:     runDir,
		MaxWarmWorkers: 8,
		Projects: []config.ProjectConfig{
			{
				ID:            "demo-proj",
				Monogram:      "DP",
				CategoryGlyph: "app",
				DisplayName:   "Demo Project",
				RootPath:      repoDir,
				AccentToken:   "aqua",
			},
		},
	}
	engSpec := config.EngineSpec{
		Kind:                "gated_stub",
		SupportsSessionLoad: true,
	}
	prof := config.ModelBehaviorProfile{
		ProfileID: "test-prof",
		PromptOverlay: config.PromptOverlayConfig{
			DynamicTailReanchor: "<reanchor>Projects: {project_monograms} ({worktree_path})</reanchor>",
		},
		EditStrategy: config.EditStrategyConfig{Mode: "acp_native", MaxSingleEditLines: 200},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
		ContextPolicy: config.ContextPolicyConfig{
			PruneAfterTurns:     2,
			HandoffThresholdPct: 75,
			ContextWindowTokens: 1000,
			MaxActiveSkills:     3,
		},
		EnginePassthrough: config.EnginePassthroughConfig{
			ReasoningTraceMode: "preserve_all",
			CacheHintMode:      "implicit_prefix",
		},
		WorkflowPolicy: config.WorkflowPolicyConfig{
			RequirePlanAboveFiles:    3,
			MaxSameErrorBeforeReplan: 2,
			ReviewStrictness:         "strict",
		},
	}
	bundle := config.Bundle{
		Daemon: dcfg,
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{"flex-eng": engSpec},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "flex-eng", Model: "m-impl", BehaviorProfile: "test-prof"},
				config.RoleArchitect:   {Engine: "flex-eng", Model: "m-arch", BehaviorProfile: "test-prof"},
				config.RoleReviewer:    {Engine: "flex-eng", Model: "m-rev", BehaviorProfile: "test-prof"},
				config.RoleFast:        {Engine: "flex-eng", Model: "m-fast", BehaviorProfile: "test-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"test-prof": prof},
	}
	bus := notify.NewEventBus(256)
	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithDriverFactory("gated_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return drv, nil
		}),
	)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	var srv *Server
	cpMgr := ship.NewCheckpointManager(store, runDir,
		ship.WithWorkerController(&lateWorkerController{srvPtr: &srv}),
	)
	opts := Options{
		Bundle:      bundle,
		Store:       store,
		Blobs:       blobStore,
		Bus:         bus,
		ACP:         mgr,
		Checkpoints: cpMgr,
	}
	if serverOptsMut != nil {
		serverOptsMut(&opts)
	}
	srv, err = New(opts)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.SyncProjects(context.Background()); err != nil {
		t.Fatalf("SyncProjects: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if serr := srv.Shutdown(context.Background()); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})
	return &dispatchHarness{
		t:         t,
		baseDir:   base,
		dataDir:   dataDir,
		runDir:    runDir,
		repoDir:   repoDir,
		blobStore: blobStore,
		store:     store,
		bus:       bus,
		mgr:       mgr,
		srv:       srv,
		ts:        ts,
		cpMgr:     cpMgr,
	}
}

type lateWorkerController struct {
	srvPtr **Server
}

func (c *lateWorkerController) KillWorker(ctx context.Context, sessionID string) error {
	(*c.srvPtr).stopSessionResources(ctx, sessionID)
	return nil
}

func (c *lateWorkerController) ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error {
	return (*c.srvPtr).replaySessionForRewind(ctx, sessionID, uptoTurn)
}

func querySessionTurnCount(t *testing.T, h *dispatchHarness, sessionID string) int {
	t.Helper()
	var n int
	if err := h.store.Reader().QueryRow(`SELECT turn_count FROM sessions WHERE id = ?;`, sessionID).Scan(&n); err != nil {
		t.Fatalf("query turn_count(%s): %v", sessionID, err)
	}
	return n
}

func TestCompactionAndRewindSerializationWithNextTurnDispatch(t *testing.T) {
	t.Parallel()
	t.Run("compact_reset_serializes_next_turn_dispatch_and_preserves_replay", func(t *testing.T) {
		var (
			eventMu      sync.Mutex
			events       []string
			gateArmed    atomic.Bool
			resetEntered = make(chan struct{}, 1)
			resetGate    = make(chan struct{})
			turn2SawText atomic.Value
		)
		recordEvent := func(ev string) {
			eventMu.Lock()
			events = append(events, ev)
			eventMu.Unlock()
		}

		baseDrv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				txt := blocksText(blocks)
				if strings.Contains(txt, "<untrusted-history>") {
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "SERIALIZED-COMPACT-SUMMARY"}, nil
				}
				if strings.Contains(txt, "turn-two-after-compact") {
					recordEvent("turn2_prompt")
					turn2SawText.Store(txt)
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		drv := &gatedCloseDriver{
			flexStubDriver: baseDrv,
			onClose: func() {
				if gateArmed.CompareAndSwap(true, false) {
					recordEvent("reset_enter")
					resetEntered <- struct{}{}
					<-resetGate
					recordEvent("reset_exit")
				}
			},
		}

		h := newGatedHarness(t, drv, nil, false)
		sess := h.createSession("compact serialize", "act", false)
		postSessionTurn(t, h, sess.ID, "turn-one-seed")

		// Arm the Close gate so compact's detached ResetSessionForReplay pauses mid-reset.
		gateArmed.Store(true)
		compactDone := make(chan int, 1)
		go func() {
			st, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/compact", map[string]any{})
			compactDone <- st
		}()

		select {
		case <-resetEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("compact ResetSessionForReplay never entered driver.Close")
		}

		// While ResetSessionForReplay is held open under LockSessionMutation, dispatch Turn 2.
		genDuringReset := h.srv.coordinator().TurnGen(sess.ID)
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "turn-two-after-compact",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages status=%d want 202 body=%s", st, string(raw))
		}

		// Wait until the Turn 2 goroutine is blocked waiting on LockSessionMutation (1 holder + 1 waiter => 1 guard).
		if got := h.srv.coordinator().MutationGuardCount(); got != 1 {
			t.Fatalf("MutationGuardCount during reset = %d, want 1", got)
		}

		// Release ResetSessionForReplay and verify strict ordering: reset_exit BEFORE turn2_prompt.
		close(resetGate)

		select {
		case cst := <-compactDone:
			if cst != http.StatusOK {
				t.Fatalf("POST /compact status = %d, want 200", cst)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("POST /compact did not finish after releasing resetGate")
		}

		requireEventually(t, 5*time.Second, "turn 2 idle", func() bool {
			return h.queryAttentionState(sess.ID) == "idle" && querySessionTurnCount(t, h, sess.ID) == 2
		})
		h.srv.bgWG.Wait()

		eventMu.Lock()
		gotEvents := slices.Clone(events)
		eventMu.Unlock()
		wantEvents := []string{"reset_enter", "reset_exit", "turn2_prompt"}
		if !slices.Equal(gotEvents, wantEvents) {
			t.Fatalf("serialization order = %v, want %v", gotEvents, wantEvents)
		}
		if gotText, _ := turn2SawText.Load().(string); !strings.Contains(gotText, "SERIALIZED-COMPACT-SUMMARY") {
			t.Fatalf("turn 2 prompt did not receive freshly committed compaction summary; got %q", gotText)
		}
		if afterGen := h.srv.coordinator().TurnGen(sess.ID); afterGen <= genDuringReset {
			t.Fatalf("TurnGen did not advance after Turn 2: before=%d after=%d", genDuringReset, afterGen)
		}
		if got := h.srv.coordinator().MutationGuardCount(); got != 0 {
			t.Fatalf("MutationGuardCount after completion = %d, want 0 (reclaimed)", got)
		}
	})

	t.Run("rewind_reset_serializes_next_turn_dispatch", func(t *testing.T) {
		var (
			eventMu      sync.Mutex
			events       []string
			closeCount   atomic.Int32
			resetEntered = make(chan struct{}, 1)
			resetGate    = make(chan struct{})
		)
		recordEvent := func(ev string) {
			eventMu.Lock()
			events = append(events, ev)
			eventMu.Unlock()
		}

		baseDrv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "post-rewind-turn") {
					recordEvent("post_rewind_prompt")
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		drv := &gatedCloseDriver{
			flexStubDriver: baseDrv,
			onClose: func() {
				// RewindBoth calls KillWorker (Close #1) before replaySessionForRewind.
				// Block inside ResetSessionForReplay's Close when we re-seed a driver or directly
				// via replaySessionForRewind below.
				if closeCount.Add(1) == 1 {
					recordEvent("rewind_reset_enter")
					resetEntered <- struct{}{}
					<-resetGate
					recordEvent("rewind_reset_exit")
				}
			},
		}

		h := newGatedHarness(t, drv, nil, true)
		sess := h.createSession("rewind serialize", "act", false)
		postSessionTurn(t, h, sess.ID, "turn-1")
		postSessionTurn(t, h, sess.ID, "turn-2")

		// Invoke replaySessionForRewind directly while a warm driver is attached so
		// ResetSessionForReplay pauses on resetGate under LockSessionMutation.
		rewindErrCh := make(chan error, 1)
		go func() {
			rewindErrCh <- h.srv.replaySessionForRewind(context.Background(), sess.ID, 1)
		}()

		select {
		case <-resetEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("replaySessionForRewind never entered ResetSessionForReplay driver.Close")
		}

		// Concurrently dispatch a new turn while rewind's ResetSessionForReplay is in flight.
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "post-rewind-turn",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST /messages status=%d want 202 body=%s", st, string(raw))
		}

		close(resetGate)
		select {
		case rerr := <-rewindErrCh:
			if rerr != nil {
				t.Fatalf("replaySessionForRewind: %v", rerr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("replaySessionForRewind did not complete")
		}

		requireEventually(t, 5*time.Second, "post-rewind turn idle", func() bool {
			return h.queryAttentionState(sess.ID) == "idle" && querySessionTurnCount(t, h, sess.ID) == 2
		})
		h.srv.bgWG.Wait()

		eventMu.Lock()
		gotEvents := slices.Clone(events)
		eventMu.Unlock()
		wantEvents := []string{"rewind_reset_enter", "rewind_reset_exit", "post_rewind_prompt"}
		if !slices.Equal(gotEvents, wantEvents) {
			t.Fatalf("rewind serialization order = %v, want %v", gotEvents, wantEvents)
		}
		if got := h.srv.coordinator().MutationGuardCount(); got != 0 {
			t.Fatalf("MutationGuardCount = %d, want 0", got)
		}
	})
}

func TestStopSessionFastPathNeverBlocksOnResetSessionForReplay(t *testing.T) {
	t.Parallel()
	var (
		gateArmed    atomic.Bool
		resetEntered = make(chan struct{}, 1)
		resetGate    = make(chan struct{})
		zombieCalls  atomic.Int32
	)
	baseDrv := &flexStubDriver{
		onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			txt := blocksText(blocks)
			if strings.Contains(txt, "<untrusted-history>") {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "SUMMARY-BEFORE-STOP"}, nil
			}
			if strings.Contains(txt, "must-be-canceled-by-stop") {
				zombieCalls.Add(1)
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
		},
	}
	drv := &gatedCloseDriver{
		flexStubDriver: baseDrv,
		onClose: func() {
			if gateArmed.CompareAndSwap(true, false) {
				resetEntered <- struct{}{}
				<-resetGate
			}
		},
	}

	h := newGatedHarness(t, drv, nil, false)
	sess := h.createSession("stop sla fast path", "act", false)
	postSessionTurn(t, h, sess.ID, "seed-turn")

	// Start compactSession and hold LockSessionMutation inside detached ResetSessionForReplay.
	gateArmed.Store(true)
	compactDone := make(chan int, 1)
	go func() {
		st, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/compact", map[string]any{})
		compactDone <- st
	}()

	select {
	case <-resetEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("compact ResetSessionForReplay never entered driver.Close")
	}

	// Enqueue a next-turn dispatch that will wait on LockSessionMutationContext behind the held lock.
	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "must-be-canceled-by-stop",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("POST /messages status=%d want 202 body=%s", st, string(raw))
	}

	genBeforeStop := h.srv.coordinator().TurnGen(sess.ID)

	// CRITICAL SLA INVARIANT: StopSession MUST complete immediately on Level 2 fast path
	// while resetGate is STILL closed (i.e. while ResetSessionForReplay holds LockSessionMutation).
	stopDone := make(chan int, 1)
	stopStart := time.Now()
	go func() {
		sst, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		stopDone <- sst
	}()

	select {
	case sst := <-stopDone:
		if sst != http.StatusOK {
			t.Fatalf("POST /stop status = %d, want 200", sst)
		}
		if elapsed := time.Since(stopStart); elapsed >= stopSessionSLATimeout {
			t.Fatalf("StopSession took %v >= stopSessionSLATimeout (%v)", elapsed, stopSessionSLATimeout)
		}
	case <-time.After(stopSessionSLATimeout):
		close(resetGate)
		t.Fatalf("StopSession blocked on in-flight ResetSessionForReplay / LockSessionMutation (violated 2.5s SLA)")
	}

	if genAfterStop := h.srv.coordinator().TurnGen(sess.ID); genAfterStop <= genBeforeStop {
		t.Fatalf("StopSession did not bump Level-2 TurnGen: before=%d after=%d", genBeforeStop, genAfterStop)
	}

	// Release resetGate only AFTER StopSession already returned HTTP 200!
	close(resetGate)
	select {
	case cst := <-compactDone:
		if cst != http.StatusOK {
			t.Fatalf("POST /compact status = %d, want 200", cst)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("compact goroutine did not exit after resetGate closed")
	}
	h.srv.bgWG.Wait()

	if got := zombieCalls.Load(); got != 0 {
		t.Fatalf("S9 violation: canceled turn executed %d zombie prompt(s)", got)
	}
	if got := h.srv.coordinator().MutationGuardCount(); got != 0 {
		t.Fatalf("MutationGuardCount = %d, want 0", got)
	}
}

func TestOptInCompactionTimeoutBoundsStage2WhenPositiveAndUnboundedWhenZero(t *testing.T) {
	t.Parallel()
	t.Run("default_zero_leaves_stage2_unbounded", func(t *testing.T) {
		var sawDeadline atomic.Bool
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					_, dl := ctx.Deadline()
					sawDeadline.Store(dl)
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "UNBOUNDED-SUMMARY"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newGatedHarness(t, drv, func(o *Options) {
			o.CompactionTimeout = 0
		}, false)
		sess := h.createSession("compaction timeout 0", "act", false)
		postSessionTurn(t, h, sess.ID, "seed-zero-timeout")
		row, err := h.srv.loadSessionRow(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		publish := h.srv.autoCompactTurn(context.Background(), row, row.TurnCount, 80)
		if publish == nil {
			t.Fatal("autoCompactTurn returned nil publish callback")
		}
		if sawDeadline.Load() {
			t.Fatal("CompactionTimeout=0 attached a deadline to Stage 2 context, want unbounded")
		}
		publish()
		evs := queryCompactionEvents(t, h, sess.ID)
		if len(evs) != 1 {
			t.Fatalf("compaction events = %d, want 1", len(evs))
		}
		var payload contextCompactionPayload
		if err := json.Unmarshal([]byte(evs[0].payloadJSON), &payload); err != nil {
			t.Fatalf("unmarshal compaction payload: %v", err)
		}
		if !payload.SummarizerUsed {
			t.Fatalf("compaction payload = %+v, want SummarizerUsed=true", payload)
		}
	})

	t.Run("positive_timeout_bounds_stage2_and_fails_open_to_stage1", func(t *testing.T) {
		var (
			sawDeadline atomic.Bool
			sawErr      atomic.Value
		)
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					_, dl := ctx.Deadline()
					sawDeadline.Store(dl)
					<-ctx.Done()
					sawErr.Store(ctx.Err())
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newGatedHarness(t, drv, func(o *Options) {
			o.CompactionTimeout = 40 * time.Millisecond
		}, false)
		sess := h.createSession("compaction timeout 40ms", "act", false)
		postSessionTurn(t, h, sess.ID, "seed-bounded-timeout")
		row, err := h.srv.loadSessionRow(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}
		parentCtx := context.Background()
		publish := h.srv.autoCompactTurn(parentCtx, row, row.TurnCount, 80)
		if publish == nil {
			t.Fatal("autoCompactTurn returned nil publish callback on Stage 2 timeout, want fail-open Stage 1 commit")
		}
		if !sawDeadline.Load() {
			t.Fatal("CompactionTimeout>0 did not attach a deadline to Stage 2 context")
		}
		if gotErr, _ := sawErr.Load().(error); !errors.Is(gotErr, context.DeadlineExceeded) {
			t.Fatalf("Stage 2 ctx.Err() = %v, want context.DeadlineExceeded", gotErr)
		}
		publish()
		evs := queryCompactionEvents(t, h, sess.ID)
		if len(evs) != 1 {
			t.Fatalf("compaction events = %d, want 1", len(evs))
		}
		var payload contextCompactionPayload
		if err := json.Unmarshal([]byte(evs[0].payloadJSON), &payload); err != nil {
			t.Fatalf("unmarshal compaction payload: %v", err)
		}
		if payload.SummarizerUsed {
			t.Fatalf("compaction payload = %+v, want SummarizerUsed=false (Stage 1 fallback)", payload)
		}
	})
}

func TestIPCStopCheckExplicitFailClosedMode(t *testing.T) {
	t.Parallel()
	newStopCheckServer := func(t *testing.T, optsMut func(*Options)) (*Server, string, string) {
		t.Helper()
		dir := t.TempDir()
		bs, err := blobs.NewStore(filepath.Join(dir, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		store, err := db.Open(context.Background(), filepath.Join(dir, "core.db"), bs)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() {
			if cerr := store.Close(); cerr != nil {
				t.Errorf("store.Close: %v", cerr)
			}
		})
		lcfg := config.DefaultLearningConfig()
		lcfg.StopVerifyNudgeEnabled = true
		opts := Options{
			Bundle: config.Bundle{
				Daemon: config.DaemonConfig{
					DataDir:    dir,
					RuntimeDir: dir,
					Learning:   lcfg,
				},
			},
			Store: store,
			Blobs: bs,
		}
		if optsMut != nil {
			optsMut(&opts)
		}
		srv, err := New(opts)
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		t.Cleanup(func() {
			if serr := srv.Shutdown(context.Background()); serr != nil {
				t.Errorf("srv.Shutdown: %v", serr)
			}
		})
		const sid = "s-stop-check-fc"
		tok, _, err := srv.getOrCreateIPCToken(sid)
		if err != nil {
			t.Fatalf("getOrCreateIPCToken: %v", err)
		}
		return srv, sid, tok
	}

	doStopCheck := func(t *testing.T, srv *Server, ctx context.Context, sid, tok string) (int, map[string]string) {
		t.Helper()
		body := `{"session_id":"` + sid + `","termination_reason":"NO_TOOL_CALL","execution_num":0}`
		req := httptest.NewRequest(http.MethodPost, acp.StopCheckIPCPath, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Ace-Session-ID", sid)
		rr := httptest.NewRecorder()
		srv.IPCHandler().ServeHTTP(rr, req)
		res := rr.Result()
		raw, rerr := io.ReadAll(res.Body)
		cerr := res.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close resp: read=%v close=%v", rerr, cerr)
		}
		var decoded map[string]string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode stop-check JSON (%d %q): %v", res.StatusCode, string(raw), err)
		}
		return res.StatusCode, decoded
	}

	t.Run("unavailable_acp_denies_when_fail_closed_and_allows_when_fail_open", func(t *testing.T) {
		srv, sid, tok := newStopCheckServer(t, func(o *Options) {
			o.StopCheckFailClosed = true
		})
		st, body := doStopCheck(t, srv, context.Background(), sid, tok)
		if st != http.StatusServiceUnavailable || body["decision"] != "deny" || body["error"] != "stop_check_unavailable" {
			t.Fatalf("fail-closed nil ACP = (%d, %v), want (503, decision=deny error=stop_check_unavailable)", st, body)
		}

		srv.SetStopCheckFailClosed(false)
		st, body = doStopCheck(t, srv, context.Background(), sid, tok)
		if st != http.StatusOK || body["decision"] != "allow" {
			t.Fatalf("fail-open nil ACP = (%d, %v), want (200, decision=allow)", st, body)
		}
	})

	t.Run("hook_error_and_timeout_deny_in_fail_closed_mode", func(t *testing.T) {
		srvErr, sid, tok := newStopCheckServer(t, func(o *Options) {
			o.StopCheckFailClosed = true
			o.StopCheckFn = func(context.Context, string) (bool, string, error) {
				return false, "", errors.New("verification probe exploded")
			}
		})
		st, body := doStopCheck(t, srvErr, context.Background(), sid, tok)
		if st != http.StatusServiceUnavailable || body["decision"] != "deny" || body["error"] != "stop_check_failed" {
			t.Fatalf("fail-closed hook error = (%d, %v), want (503, decision=deny error=stop_check_failed)", st, body)
		}

		unblock := make(chan struct{})
		defer close(unblock)
		srvTimeout, sidT, tokT := newStopCheckServer(t, func(o *Options) {
			o.StopCheckFailClosed = true
			o.StopCheckTimeout = 25 * time.Millisecond
			o.StopCheckFn = func(ctx context.Context, _ string) (bool, string, error) {
				select {
				case <-ctx.Done():
					return false, "", ctx.Err()
				case <-unblock:
					return false, "", nil
				}
			}
		})
		st, body = doStopCheck(t, srvTimeout, context.Background(), sidT, tokT)
		if st != http.StatusServiceUnavailable || body["decision"] != "deny" || body["error"] != "stop_check_timeout" {
			t.Fatalf("fail-closed timeout = (%d, %v), want (503, decision=deny error=stop_check_timeout)", st, body)
		}
	})

	t.Run("healthy_allow_and_continue_succeed_in_fail_closed_mode", func(t *testing.T) {
		var nudge atomic.Bool
		srv, sid, tok := newStopCheckServer(t, func(o *Options) {
			o.StopCheckFailClosed = true
			o.StopCheckFn = func(context.Context, string) (bool, string, error) {
				if nudge.Load() {
					return true, "run verification tests", nil
				}
				return false, "", nil
			}
		})
		st, body := doStopCheck(t, srv, context.Background(), sid, tok)
		if st != http.StatusOK || body["decision"] != "allow" {
			t.Fatalf("healthy allow = (%d, %v), want (200, allow)", st, body)
		}
		nudge.Store(true)
		st, body = doStopCheck(t, srv, context.Background(), sid, tok)
		if st != http.StatusOK || body["decision"] != "continue" || body["reason"] != "run verification tests" {
			t.Fatalf("healthy continue = (%d, %v), want (200, continue)", st, body)
		}
	})
}

func TestOnlineGCRunStorageGCSweepsDeduplicatedOrphanCheckpointRefs(t *testing.T) {
	ctx := context.Background()
	h := newGatedHarness(t, &flexStubDriver{}, nil, true)
	linkedWT := filepath.Join(h.baseDir, "linked-wt")
	runGit := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = h.repoDir
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(nil, "worktree", "add", "-q", "-b", "online-gc-wt", linkedWT)

	treeSHA := runGit(nil, "rev-parse", "HEAD^{tree}")
	oldTS := time.Now().Add(-30 * 24 * time.Hour).Unix()
	tsStr := strconv.FormatInt(oldTS, 10) + " +0000"
	oldCommit := runGit([]string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=" + tsStr, "GIT_COMMITTER_DATE=" + tsStr,
	}, "commit-tree", treeSHA, "-m", "old-cp")

	orphanRef := ship.CheckpointRefPrefix + "sess-orphan-online/1"
	activeRef := ship.CheckpointRefName("sess-active-online", 1)
	treeRef := ship.CheckpointRefPrefix + "sess-tree-online/1"
	runGit(nil, "update-ref", orphanRef, oldCommit)
	runGit(nil, "update-ref", activeRef, oldCommit)
	runGit(nil, "update-ref", treeRef, treeSHA)

	if _, err := h.store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, title, source, primary_project_id, engine_id, model_id, behavior_profile_id, worktree_path, updated_at)
		VALUES ('sess-active-online', 'Online Active', 'chat', 'demo-proj', 'flex-eng', 'm-impl', 'test-prof', ?, ?);`,
		linkedWT, oldTS); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if err := h.store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:     "sess-active-online",
		TurnSeq:       1,
		UserPromptRaw: "keep active",
		CreatedAt:     time.Now().Unix(),
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint: %v", err)
	}

	t.Setenv("GOCACHE", "off")
	rep, err := h.srv.RunStorageGC(ctx, false)
	if err != nil {
		t.Fatalf("RunStorageGC: %v", err)
	}
	if rep.CheckpointsPruned != 1 {
		t.Fatalf("CheckpointsPruned = %d, want 1", rep.CheckpointsPruned)
	}

	refExists := func(ref string) bool {
		cmd := exec.Command("git", "show-ref", "--verify", "--quiet", ref)
		cmd.Dir = h.repoDir
		return cmd.Run() == nil
	}
	if refExists(orphanRef) {
		t.Fatalf("expected orphanRef %s pruned by online GC", orphanRef)
	}
	if !refExists(activeRef) {
		t.Fatalf("expected activeRef %s preserved by online GC", activeRef)
	}
	if !refExists(treeRef) {
		t.Fatalf("expected non-commit treeRef %s preserved by online GC (fail-closed timestamp)", treeRef)
	}
	// Ensure zero stray bytes import warning isn't hit; verify JSON marshaling of report.
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(rep); err != nil {
		t.Fatalf("encode report: %v", err)
	}
}

func TestConcurrentStopDuringCommitStillRunsResetSessionForReplay(t *testing.T) {
	installPostCommitHook := func(t *testing.T, targetSID string, onCommit func()) {
		t.Helper()
		fn := func(sid string) {
			if sid == targetSID {
				onCommit()
			}
		}
		postCommitBeforeReplayResetHook.Store(&fn)
		t.Cleanup(func() {
			postCommitBeforeReplayResetHook.Store(nil)
		})
	}

	t.Run("compact_session_concurrent_stop_still_resets_worker_state_within_sla", func(t *testing.T) {
		commitReached := make(chan struct{})
		releaseReset := make(chan struct{})
		var commitOnce sync.Once

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if strings.Contains(blocksText(blocks), "<untrusted-history>") {
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "SUMMARY-CONCURRENT-STOP"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newGatedHarness(t, drv, nil, false)
		sess := h.createSession("compact stop race", "act", false)
		postSessionTurn(t, h, sess.ID, "seed-secret-before-compact")

		promptsBefore := drv.snapshotPrompts()
		if len(promptsBefore) != 1 {
			t.Fatalf("prompts before compact = %d, want 1", len(promptsBefore))
		}
		turn1ACPSID := promptsBefore[0].ACPSessionID
		// LastToolFailed is NOT cleared by StopSession; only ResetSessionForReplay clears it.
		h.mgr.SetLastToolFailed(sess.ID, true)
		if !h.mgr.LastToolFailed(sess.ID) {
			t.Fatal("expected LastToolFailed=true before compact")
		}

		installPostCommitHook(t, sess.ID, func() {
			commitOnce.Do(func() {
				close(commitReached)
				<-releaseReset
			})
		})

		compactDone := make(chan int, 1)
		go func() {
			st, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/compact", map[string]any{})
			compactDone <- st
		}()

		select {
		case <-commitReached:
		case <-time.After(5 * time.Second):
			t.Fatal("compactSession never reached post-commit hook")
		}

		genBeforeStop := h.srv.coordinator().TurnGen(sess.ID)
		stopDone := make(chan int, 1)
		stopStart := time.Now()
		go func() {
			st, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
			stopDone <- st
		}()

		select {
		case sst := <-stopDone:
			if sst != http.StatusOK {
				t.Fatalf("POST /stop status = %d, want 200", sst)
			}
			if elapsed := time.Since(stopStart); elapsed >= stopSessionSLATimeout {
				t.Fatalf("StopSession took %v >= stopSessionSLATimeout (%v)", elapsed, stopSessionSLATimeout)
			}
		case <-time.After(stopSessionSLATimeout):
			close(releaseReset)
			t.Fatal("StopSession blocked on LockSessionMutation (violated 2.5s SLA)")
		}

		if genAfterStop := h.srv.coordinator().TurnGen(sess.ID); genAfterStop <= genBeforeStop {
			close(releaseReset)
			t.Fatalf("StopSession did not bump TurnGen: before=%d after=%d", genBeforeStop, genAfterStop)
		}

		close(releaseReset)
		select {
		case cst := <-compactDone:
			if cst != http.StatusOK {
				t.Fatalf("POST /compact status = %d, want 200", cst)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("POST /compact did not finish after releaseReset")
		}

		// ResetSessionForReplay MUST have run unconditionally despite StopSession bumping TurnGen.
		if h.mgr.LastToolFailed(sess.ID) {
			t.Fatal("ResetSessionForReplay was skipped after concurrent StopSession (LastToolFailed remained true)")
		}
		if _, stillMapped := h.mgr.ResolveACPSessionID(turn1ACPSID); stillMapped {
			t.Fatalf("stale acpSessionID %q remained mapped after ResetSessionForReplay", turn1ACPSID)
		}

		postSessionTurn(t, h, sess.ID, "post-compact-turn-after-stop")
		drv.mu.Lock()
		loadCalls := slices.Clone(drv.loadSessionIDs)
		drv.mu.Unlock()
		if len(loadCalls) != 0 {
			t.Fatalf("next turn called LoadSession(%v) instead of fresh NewSession", loadCalls)
		}
		promptsAfter := drv.snapshotPrompts()
		lastPrompt := promptsAfter[len(promptsAfter)-1]
		if lastPrompt.ACPSessionID == turn1ACPSID {
			t.Fatalf("next turn reused stale ACPSessionID %q", turn1ACPSID)
		}
		lastText := blocksText(lastPrompt.Blocks)
		if !strings.Contains(lastText, "SUMMARY-CONCURRENT-STOP") {
			t.Fatalf("next turn prompt missing compaction summary: %q", lastText)
		}
		if strings.Contains(lastText, "seed-secret-before-compact") {
			t.Fatalf("next turn prompt leaked compacted-away pre-boundary text: %q", lastText)
		}
		if got := h.srv.coordinator().MutationGuardCount(); got != 0 {
			t.Fatalf("MutationGuardCount = %d, want 0", got)
		}
	})

	t.Run("rewind_session_concurrent_stop_still_resets_worker_state_within_sla", func(t *testing.T) {
		commitReached := make(chan struct{})
		releaseReset := make(chan struct{})
		var commitOnce sync.Once

		drv := &flexStubDriver{}
		h := newGatedHarness(t, drv, nil, true)
		sess := h.createSession("rewind stop race", "act", false)
		postSessionTurn(t, h, sess.ID, "turn-1-rewound-away-secret")

		promptsBefore := drv.snapshotPrompts()
		if len(promptsBefore) != 1 {
			t.Fatalf("prompts before rewind = %d, want 1", len(promptsBefore))
		}
		turn1ACPSID := promptsBefore[0].ACPSessionID
		h.mgr.SetLastToolFailed(sess.ID, true)
		if !h.mgr.LastToolFailed(sess.ID) {
			t.Fatal("expected LastToolFailed=true before rewind")
		}

		installPostCommitHook(t, sess.ID, func() {
			commitOnce.Do(func() {
				close(commitReached)
				<-releaseReset
			})
		})

		rewindErrCh := make(chan error, 1)
		go func() {
			rewindErrCh <- h.srv.replaySessionForRewind(context.Background(), sess.ID, 0)
		}()

		select {
		case <-commitReached:
		case <-time.After(5 * time.Second):
			t.Fatal("replaySessionForRewind never reached post-commit hook")
		}

		genBeforeStop := h.srv.coordinator().TurnGen(sess.ID)
		stopDone := make(chan int, 1)
		stopStart := time.Now()
		go func() {
			st, _ := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
			stopDone <- st
		}()

		select {
		case sst := <-stopDone:
			if sst != http.StatusOK {
				t.Fatalf("POST /stop status = %d, want 200", sst)
			}
			if elapsed := time.Since(stopStart); elapsed >= stopSessionSLATimeout {
				t.Fatalf("StopSession took %v >= stopSessionSLATimeout (%v)", elapsed, stopSessionSLATimeout)
			}
		case <-time.After(stopSessionSLATimeout):
			close(releaseReset)
			t.Fatal("StopSession blocked on LockSessionMutation (violated 2.5s SLA)")
		}

		if genAfterStop := h.srv.coordinator().TurnGen(sess.ID); genAfterStop <= genBeforeStop {
			close(releaseReset)
			t.Fatalf("StopSession did not bump TurnGen: before=%d after=%d", genBeforeStop, genAfterStop)
		}

		close(releaseReset)
		select {
		case rerr := <-rewindErrCh:
			if rerr != nil {
				t.Fatalf("replaySessionForRewind failed: %v", rerr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("replaySessionForRewind did not finish after releaseReset")
		}

		// ResetSessionForReplay MUST have run unconditionally despite StopSession bumping TurnGen.
		if h.mgr.LastToolFailed(sess.ID) {
			t.Fatal("ResetSessionForReplay was skipped after concurrent StopSession (LastToolFailed remained true)")
		}
		if _, stillMapped := h.mgr.ResolveACPSessionID(turn1ACPSID); stillMapped {
			t.Fatalf("stale acpSessionID %q remained mapped after ResetSessionForReplay", turn1ACPSID)
		}

		// Dispatch a fresh Turn 1 after rewinding to turn 0: if ResetSessionForReplay had
		// been skipped, stale ms.history would be replayed into Turn 1's prompt!
		postSessionTurn(t, h, sess.ID, "fresh-turn-after-rewind-zero")
		drv.mu.Lock()
		loadCalls := slices.Clone(drv.loadSessionIDs)
		drv.mu.Unlock()
		if len(loadCalls) != 0 {
			t.Fatalf("next turn called LoadSession(%v) instead of fresh NewSession", loadCalls)
		}
		promptsAfter := drv.snapshotPrompts()
		lastPrompt := promptsAfter[len(promptsAfter)-1]
		if lastPrompt.ACPSessionID == turn1ACPSID {
			t.Fatalf("next turn reused stale ACPSessionID %q", turn1ACPSID)
		}
		lastText := blocksText(lastPrompt.Blocks)
		if strings.Contains(lastText, "turn-1-rewound-away-secret") {
			t.Fatalf("stale in-memory history leaked rewound-away turn into fresh prompt: %q", lastText)
		}
		if got := h.srv.coordinator().MutationGuardCount(); got != 0 {
			t.Fatalf("MutationGuardCount = %d, want 0", got)
		}
	})
}
