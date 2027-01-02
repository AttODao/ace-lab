package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
)

// compactionTestProfile returns the default test profile with an explicit context window
// budget and handoff threshold (0 leaves the threshold unset so the 85% default applies).
func compactionTestProfile(windowTokens, handoffPct int) config.ModelBehaviorProfile {
	p := defaultProfile()
	p.ContextPolicy.ContextWindowTokens = windowTokens
	p.ContextPolicy.HandoffThresholdPct = handoffPct
	return p
}

// lastUserMessageContent extracts the newest user message content of a captured request.
func lastUserMessageContent(t *testing.T, creq capturedOpenAIReq) string {
	t.Helper()
	for i := len(creq.Messages) - 1; i >= 0; i-- {
		msg := creq.Messages[i]
		rawRole, ok := msg["role"]
		if !ok || mustUnmarshalJSONString(t, rawRole) != "user" {
			continue
		}
		rawContent, ok := msg["content"]
		if !ok {
			return ""
		}
		return mustUnmarshalJSONString(t, rawContent)
	}
	return ""
}

// TestResetSessionForReplayClearsStateDespiteStopFailureAndCanceledCtx verifies the
// post-commit reset is unconditional: a failing driver teardown and an already-canceled
// caller context must never leave persisted refs or stale in-memory session state behind.
func TestResetSessionForReplayClearsStateDespiteStopFailureAndCanceledCtx(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 6, 9, 0, 0, 0, time.UTC))
	store, _ := openACPStore(t, base, fc)
	cancelErr := errors.New("cancel boom")
	drv := &funcDriver{
		clock:    fc,
		onCancel: func(string) error { return cancelErr },
	}
	mgr := NewWorkerManager(
		WithClock(fc),
		WithStore(store),
		WithDriverFactory("stub_reset", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	registerAndRun := func(sid string) *managedSession {
		t.Helper()
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "stub_reset",
			EngineSpec:   config.EngineSpec{Kind: "stub_reset"},
			ModelID:      "m-reset",
			Profile:      compactionTestProfile(0, 0),
			RuntimeDir:   runtimeDir,
			WorktreePath: worktree,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello"}); err != nil {
			t.Fatalf("RunTurn %s: %v", sid, err)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession %s: %v", sid, gerr)
		}
		return ms
	}
	seedLiveState := func(sid string, ms *managedSession) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ? WHERE id = ?;`,
			"acp-ref-live", strings.Repeat("f", 64), sid); err != nil {
			t.Fatalf("seed persisted ref %s: %v", sid, err)
		}
		ms.mu.Lock()
		ms.cfg.ACPSessionRef = "acp-ref-live"
		ms.acpSessionID = "acp-live-" + sid
		ms.frozenPrefixSHA256 = strings.Repeat("f", 64)
		ms.lastToolFailed = true
		ms.stopNudgeFiredTurn = 2
		ms.dirtyEditedPaths = map[string]struct{}{"a.go": {}}
		ms.mu.Unlock()
		recordTurnContextPressure(ms, "acp-live-"+sid, 90)
		ms.mu.Lock()
		ms.pendingDeltas = nil
		ms.mu.Unlock()
	}
	assertReset := func(sid string, ms *managedSession, wantPending string) {
		t.Helper()
		var ref, prefix string
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(acp_session_ref, ''), COALESCE(frozen_prefix_sha256, '') FROM sessions WHERE id = ?;`, sid,
		).Scan(&ref, &prefix); qerr != nil {
			t.Fatalf("query session %s: %v", sid, qerr)
		}
		if ref != "" || prefix != "" {
			t.Fatalf("persisted refs after reset = (%q, %q), want both cleared", ref, prefix)
		}
		ms.mu.Lock()
		acpSID, cfgRef, prefixSHA := ms.acpSessionID, ms.cfg.ACPSessionRef, ms.frozenPrefixSHA256
		lastFailed, nudge, dirty := ms.lastToolFailed, ms.stopNudgeFiredTurn, len(ms.dirtyEditedPaths)
		hist := append([]TurnRecord(nil), ms.history...)
		pending := append([]string(nil), ms.pendingDeltas...)
		ms.mu.Unlock()
		if acpSID != "" || cfgRef != "" || prefixSHA != "" {
			t.Fatalf("in-memory refs after reset = (%q, %q, %q), want cleared", acpSID, cfgRef, prefixSHA)
		}
		if lastFailed || nudge != 0 || dirty != 0 {
			t.Fatalf("in-memory flags after reset = (lastToolFailed=%v, stopNudgeFiredTurn=%d, dirty=%d), want cleared", lastFailed, nudge, dirty)
		}
		if len(hist) != 1 || hist[0].TurnSeq != 9 || hist[0].UserPrompt != "replayed" || hist[0].Assistant != "replayed-assistant" {
			t.Fatalf("history after reset = %+v, want the single replayed turn", hist)
		}
		foundPending := false
		for _, p := range pending {
			if p == wantPending {
				foundPending = true
			}
		}
		if !foundPending {
			t.Fatalf("pendingDeltas after reset = %v, want %q", pending, wantPending)
		}
		// contextPressureState must be cleared: re-recording pressure for the very same ACP
		// session ID has to queue the advisory delta again.
		recordTurnContextPressure(ms, "acp-live-"+sid, 90)
		ms.mu.Lock()
		pending = append([]string(nil), ms.pendingDeltas...)
		ms.mu.Unlock()
		if len(pending) < 2 {
			t.Fatalf("pendingDeltas after re-recording pressure = %v, want a re-queued pressure delta", pending)
		}
	}

	t.Run("stop session failure still clears state", func(t *testing.T) {
		sid := "s-reset-replay-stop-fail"
		ms := registerAndRun(sid)
		seedLiveState(sid, ms)
		// Pin the shared driver so StopSession calls CancelSession (which fails) instead of
		// closing it, forcing StopSession to return a non-ErrSessionNotFound error.
		mgr.mu.Lock()
		mgr.driverPins[drv]++
		mgr.mu.Unlock()
		defer func() {
			mgr.mu.Lock()
			if n := mgr.driverPins[drv] - 1; n <= 0 {
				delete(mgr.driverPins, drv)
			} else {
				mgr.driverPins[drv] = n
			}
			mgr.mu.Unlock()
		}()

		hist := []TurnRecord{{TurnSeq: 9, UserPrompt: "replayed", Assistant: "replayed-assistant"}}
		rerr := mgr.ResetSessionForReplay(ctx, sid, hist, "RESET-DELTA")
		if rerr == nil {
			t.Fatal("ResetSessionForReplay error = nil, want the joined CancelSession failure")
		}
		if !errors.Is(rerr, cancelErr) {
			t.Fatalf("ResetSessionForReplay error = %v, want wrapped %v", rerr, cancelErr)
		}
		assertReset(sid, ms, "RESET-DELTA")
	})

	t.Run("canceled context still clears state", func(t *testing.T) {
		drv.mu.Lock()
		drv.onCancel = nil
		drv.mu.Unlock()

		sid := "s-reset-replay-canceled-ctx"
		ms := registerAndRun(sid)
		seedLiveState(sid, ms)

		cctx, cancel := context.WithCancel(ctx)
		cancel()
		hist := []TurnRecord{{TurnSeq: 9, UserPrompt: "replayed", Assistant: "replayed-assistant"}}
		rerr := mgr.ResetSessionForReplay(cctx, sid, hist, "RESET-DELTA-CANCELED")
		if rerr != nil && !errors.Is(rerr, context.Canceled) {
			t.Fatalf("ResetSessionForReplay on canceled ctx error = %v, want nil or context.Canceled", rerr)
		}
		assertReset(sid, ms, "RESET-DELTA-CANCELED")
	})
}

// TestResetSessionForReplayPreservesDBErrorOverSessionNotFound verifies that a failed DB
// UPDATE for an unregistered session surfaces as a non-nil error that does not match
// ErrSessionNotFound (so a prior error is never masked at callers), while a healthy DB
// still reports ErrSessionNotFound for an unregistered session.
func TestResetSessionForReplayPreservesDBErrorOverSessionNotFound(t *testing.T) {
	ctx := context.Background()

	t.Run("db update failure is not masked by ErrSessionNotFound", func(t *testing.T) {
		base, _, _ := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2027, 1, 6, 9, 30, 0, 0, time.UTC))
		store, _ := openACPStore(t, base, fc)
		mgr := NewWorkerManager(WithClock(fc), WithStore(store))
		defer mgr.Shutdown(ctx)
		if cerr := store.Close(); cerr != nil {
			t.Fatalf("store.Close: %v", cerr)
		}
		rerr := mgr.ResetSessionForReplay(ctx, "s-reset-replay-db-fail", nil, "")
		if rerr == nil {
			t.Fatal("ResetSessionForReplay error = nil, want failed DB UPDATE error")
		}
		if errors.Is(rerr, ErrSessionNotFound) {
			t.Fatalf("ResetSessionForReplay error = %v, must not match ErrSessionNotFound (DB error masked)", rerr)
		}
	})

	t.Run("healthy db unregistered session reports ErrSessionNotFound", func(t *testing.T) {
		base, _, _ := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2027, 1, 6, 9, 30, 0, 0, time.UTC))
		store, _ := openACPStore(t, base, fc)
		mgr := NewWorkerManager(WithClock(fc), WithStore(store))
		defer mgr.Shutdown(ctx)
		rerr := mgr.ResetSessionForReplay(ctx, "s-reset-replay-unregistered", nil, "")
		if !errors.Is(rerr, ErrSessionNotFound) {
			t.Fatalf("ResetSessionForReplay error = %v, want ErrSessionNotFound", rerr)
		}
	})
}

func TestOpenAIHTTPContextOccupancyPerStep(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)

	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeCapturedOpenAIReq(t, r)
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"tool_calls": []any{map[string]any{"index": 0, "id": "call_ctx_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": `{"path":"a.go"}`}}},
				}, "finish_reason": "tool_calls"}},
				"usage": map[string]any{"prompt_tokens": 30000, "completion_tokens": 100, "total_tokens": 30100},
			})
		} else {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "ctx-step-done"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 40000, "completion_tokens": 200, "total_tokens": 40200},
			})
		}
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	mgr := NewWorkerManager(
		WithClock(fc),
		WithEventBus(bus),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "file-contents"}}}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	sid := "s-ctx-occupancy"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "openai-ctx",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "m-ctx",
		Profile:      compactionTestProfile(80000, 50),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "read a.go"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Trace == nil || res.Trace.Usage == nil {
		t.Fatalf("Trace = %+v, want non-nil usage", res.Trace)
	}
	if res.Trace.Usage.InputTokens != 70000 {
		t.Fatalf("Trace.Usage.InputTokens = %d, want cumulative 70000", res.Trace.Usage.InputTokens)
	}
	if res.Trace.ContextPct != 50 {
		t.Fatalf("Trace.ContextPct = %d, want 50 (40000/80000)", res.Trace.ContextPct)
	}
	var usagePcts []int
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" {
				continue
			}
			var dp StreamDeltaPayload
			if uerr := json.Unmarshal([]byte(ev.Payload), &dp); uerr != nil {
				t.Fatalf("unmarshal stream_delta: %v", uerr)
			}
			if dp.DeltaKind == "usage" {
				usagePcts = append(usagePcts, dp.ContextPct)
			}
		default:
			goto drained
		}
	}
drained:
	if len(usagePcts) != 2 || usagePcts[0] != 38 || usagePcts[1] != 50 {
		t.Fatalf("live usage ContextPct sequence = %v, want [38 50] (per-step 30000 then 40000 over 80000)", usagePcts)
	}
}

func TestStreamTraceContextWindowCap(t *testing.T) {
	cases := []struct {
		name   string
		window int64
		ev     UpdateEvent
		want   int
	}{
		{"window caps larger reported size", 200000, UpdateEvent{Kind: "usage_update", UsageUsed: 100000, UsageSize: 400000}, 50},
		{"window fills missing reported size", 200000, UpdateEvent{Kind: "usage_update", UsageUsed: 50000}, 25},
		{"smaller reported size wins", 400000, UpdateEvent{Kind: "usage_update", UsageUsed: 90000, UsageSize: 200000}, 45},
		{"zero window keeps legacy size math", 0, UpdateEvent{Kind: "usage_update", UsageUsed: 90000, UsageSize: 200000}, 45},
		{"nested usage feeds numerator", 200000, UpdateEvent{Kind: "usage_update", Usage: &SessionPromptUsage{InputTokens: 40000}}, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newLiveTurnState(1, 0)
			s.contextWindowTokens = tc.window
			if _, ok := s.applyUpdate(tc.ev, 1000); !ok {
				t.Fatalf("applyUpdate returned ok=false")
			}
			if s.contextPct != tc.want {
				t.Fatalf("contextPct = %d, want %d", s.contextPct, tc.want)
			}
		})
	}

	t.Run("zero window without size preserves prior pct", func(t *testing.T) {
		s := newLiveTurnState(1, 0)
		s.contextPct = 30
		if _, ok := s.applyUpdate(UpdateEvent{Kind: "usage_update", UsageUsed: 1000}, 1000); !ok {
			t.Fatalf("applyUpdate returned ok=false")
		}
		if s.contextPct != 30 {
			t.Fatalf("contextPct = %d, want preserved 30", s.contextPct)
		}
	})

	fc := config.NewFakeClock(time.Date(2027, 1, 5, 9, 30, 0, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc))
	defer mgr.Shutdown(context.Background())

	ms := &managedSession{cfg: SessionConfig{SessionID: "s-fin-cap", Profile: compactionTestProfile(100000, 50)}}
	mgr.beginTurnTrace(ms, "s-fin-cap", 1)
	tr := mgr.finalizeTurnTrace(ms, "done", &SessionPromptUsage{InputTokens: 4000})
	if tr == nil || tr.ContextPct != 4 {
		t.Fatalf("finalize fallback trace = %+v, want ContextPct=4", tr)
	}

	msZero := &managedSession{cfg: SessionConfig{SessionID: "s-fin-zero", Profile: compactionTestProfile(0, 50)}}
	mgr.beginTurnTrace(msZero, "s-fin-zero", 1)
	trZero := mgr.finalizeTurnTrace(msZero, "done", &SessionPromptUsage{InputTokens: 4000})
	if trZero == nil || trZero.ContextPct != 0 {
		t.Fatalf("zero-window finalize trace = %+v, want ContextPct=0", trZero)
	}
}

func TestFormatCompactionContext(t *testing.T) {
	if got := FormatCompactionContext("   ", "M a.go", "1 file changed"); got != "" {
		t.Fatalf("blank summary = %q, want empty", got)
	}
	got := FormatCompactionContext("  sum of earlier turns  ", "M a.go", "1 file changed")
	if !strings.Contains(got, "<system-state-delta kind=\"compaction\">\nsum of earlier turns\n") {
		t.Fatalf("compaction block missing trimmed summary: %q", got)
	}
	if !strings.Contains(got, "[git status --short]:\nM a.go") {
		t.Fatalf("compaction block missing git status: %q", got)
	}
	if !strings.Contains(got, "[git diff --stat]:\n1 file changed") {
		t.Fatalf("compaction block missing git diff stat: %q", got)
	}
	if !strings.HasSuffix(got, "</system-state-delta>") {
		t.Fatalf("compaction block missing closing tag: %q", got)
	}
}

func TestHandoffThresholdPctWiring(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC))

	if got := effectiveContextPressureThresholdPct(SessionConfig{Profile: compactionTestProfile(0, 50)}); got != 50 {
		t.Fatalf("effective threshold with 50%% profile = %d, want 50", got)
	}
	if got := effectiveContextPressureThresholdPct(SessionConfig{Profile: compactionTestProfile(0, 0)}); got != 85 {
		t.Fatalf("effective threshold with unset profile = %d, want 85", got)
	}
	wantDelta := "<system-state-delta>context_pressure: 50% window used — prefer ace_macro/targeted ace_read and prepare clean checkpoint or /handoff summary</system-state-delta>"
	if got := formatContextPressureDelta(50); got != wantDelta {
		t.Fatalf("formatContextPressureDelta(50) = %q, want %q", got, wantDelta)
	}
	if !alreadyHasContextPressureDelta([]string{wantDelta}) {
		t.Fatal("alreadyHasContextPressureDelta did not match the 50% prefix form")
	}

	ms := &managedSession{cfg: SessionConfig{SessionID: "s-th-pressure", Profile: compactionTestProfile(0, 50)}}
	recordTurnContextPressure(ms, "acp-a", 49)
	ms.mu.Lock()
	pending := append([]string(nil), ms.pendingDeltas...)
	ms.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("49%% with 50%% threshold queued %v, want none", pending)
	}
	recordTurnContextPressure(ms, "acp-a", 50)
	ms.mu.Lock()
	pending = append([]string(nil), ms.pendingDeltas...)
	ms.mu.Unlock()
	if len(pending) != 1 || pending[0] != wantDelta {
		t.Fatalf("50%% with 50%% threshold queued %v, want [%s]", pending, wantDelta)
	}

	store, _ := openACPStore(t, base, fc)
	seedSessionRow(t, store, "s-th-db", worktree, fc.Now().Unix())
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET context_usage_pct = 50 WHERE id = ?;`, "s-th-db"); err != nil {
		t.Fatalf("seed context_usage_pct: %v", err)
	}
	dbMgr := NewWorkerManager(WithStore(store), WithClock(fc))
	defer dbMgr.Shutdown(ctx)
	ms50 := &managedSession{cfg: SessionConfig{SessionID: "s-th-db", Profile: compactionTestProfile(0, 50)}}
	if !dbMgr.checkDBContextPressure(ctx, ms50, "s-th-db") {
		t.Fatal("checkDBContextPressure at 50% with 50% threshold = false, want true")
	}
	clearContextPressureState(ms50)
	ms85 := &managedSession{cfg: SessionConfig{SessionID: "s-th-db", Profile: compactionTestProfile(0, 0)}}
	if dbMgr.checkDBContextPressure(ctx, ms85, "s-th-db") {
		t.Fatal("checkDBContextPressure at 50% with default 85% threshold = true, want false")
	}

	replayMgr := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub_th_replay", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return nil, errors.New("stub driver must not be created")
		}),
	)
	defer replayMgr.Shutdown(ctx)
	if err := replayMgr.RegisterSession(SessionConfig{
		SessionID:  "s-th-replay",
		EngineID:   "stub_th_replay",
		EngineSpec: config.EngineSpec{Kind: "stub_th_replay"},
		ModelID:    "m-th",
		Profile:    compactionTestProfile(0, 50),
		RuntimeDir: runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession replay: %v", err)
	}
	msR, err := replayMgr.getSession("s-th-replay")
	if err != nil {
		t.Fatalf("getSession replay: %v", err)
	}
	recordTurnContextPressure(msR, "acp-replay", 50)
	msR.mu.Lock()
	msR.pendingDeltas = nil
	msR.mu.Unlock()
	recordTurnContextPressure(msR, "acp-replay", 50)
	msR.mu.Lock()
	pending = append([]string(nil), msR.pendingDeltas...)
	msR.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("repeat pressure on same ACP session queued %v, want none", pending)
	}
	if err := replayMgr.ResetSessionForReplay(ctx, "s-th-replay", nil, ""); err != nil {
		t.Fatalf("ResetSessionForReplay: %v", err)
	}
	recordTurnContextPressure(msR, "acp-replay", 50)
	msR.mu.Lock()
	pending = append([]string(nil), msR.pendingDeltas...)
	msR.mu.Unlock()
	if len(pending) != 1 || pending[0] != wantDelta {
		t.Fatalf("after ResetSessionForReplay pending = %v, want re-queued delta", pending)
	}
}

func TestContextOverflowClassificationAndRecovery(t *testing.T) {
	if got := ClassifyEngineTurnFailure(EngineFailureInput{Err: fmt.Errorf("turn failed: %w", ErrContextLengthExceeded)}); !got.Failed || got.Kind != EngineFailureContextOverflow {
		t.Fatalf("classify sentinel = %+v, want context_overflow", got)
	}
	if got := ClassifyEngineTurnFailure(EngineFailureInput{Err: errors.New("HTTP 400: This model's maximum context length is 8192 tokens")}); !got.Failed || got.Kind != EngineFailureContextOverflow {
		t.Fatalf("classify message = %+v, want context_overflow", got)
	}
	for _, raw := range []string{
		"context_length_exceeded",
		"This model's maximum context length is 8192 tokens",
		"context window exceeded",
		"prompt is too long: 9000 tokens",
		"input is too long",
		"request exceeds the maximum number of tokens allowed",
		"token limit exceeded",
		"too many tokens for model gpt-x",
		"request exceeds the maximum size",
	} {
		if !IsContextLengthExceededMessage(raw) {
			t.Fatalf("IsContextLengthExceededMessage(%q) = false, want true", raw)
		}
	}
	if IsContextLengthExceededMessage("the context of the change is fine and tokens are counted") {
		t.Fatal("IsContextLengthExceededMessage false-matched ordinary prose")
	}

	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 5, 11, 0, 0, 0, time.UTC))

	var calls atomic.Int32
	overflowErr := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		if _, werr := w.Write([]byte(`{"error":{"message":"This model's maximum context length is 8192 tokens"}}`)); werr != nil {
			t.Errorf("write 400 body: %v", werr)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeCapturedOpenAIReq(t, r)
		if calls.Add(1) == 1 {
			overflowErr(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "overflow-recovered"}, "finish_reason": "stop"}},
		})
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()
	mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
	defer mgr.Shutdown(ctx)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-ctx-overflow",
		EngineID:     "openai-ov",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "m-ov",
		Profile:      compactionTestProfile(8000, 50),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession overflow: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-ctx-overflow", TurnSeq: 1, UserPrompt: "hello"})
	if err != nil {
		t.Fatalf("RunTurn should recover from context overflow: %v", err)
	}
	if res.AssistantText != "overflow-recovered" || res.Retries != 1 || calls.Load() != 2 {
		t.Fatalf("recovered result = (text=%q retries=%d calls=%d), want (overflow-recovered, 1, 2)", res.AssistantText, res.Retries, calls.Load())
	}

	var persistCalls atomic.Int32
	persistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeCapturedOpenAIReq(t, r)
		persistCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		if _, werr := w.Write([]byte(`{"error":{"message":"prompt is too long: 9000 tokens"}}`)); werr != nil {
			t.Errorf("write 400 body: %v", werr)
		}
	}))
	defer persistSrv.Close()
	pmgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(persistSrv.Client()))
	defer pmgr.Shutdown(ctx)
	if err := pmgr.RegisterSession(SessionConfig{
		SessionID:    "s-ctx-overflow-persist",
		EngineID:     "openai-ov-p",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: persistSrv.URL},
		ModelID:      "m-ovp",
		Profile:      compactionTestProfile(8000, 50),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession persistent overflow: %v", err)
	}
	if _, perr := pmgr.RunTurn(ctx, TurnRequest{SessionID: "s-ctx-overflow-persist", TurnSeq: 1, UserPrompt: "hello"}); !errors.Is(perr, ErrContextLengthExceeded) {
		t.Fatalf("persistent overflow err = %v, want ErrContextLengthExceeded", perr)
	}
	if persistCalls.Load() != 2 {
		t.Fatalf("persistent overflow HTTP calls = %d, want 2 (single automatic retry)", persistCalls.Load())
	}
}

func TestCompactionSummaryReplayInjection(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var reqs []capturedOpenAIReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		mu.Lock()
		reqs = append(reqs, creq)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
		})
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
	defer mgr.Shutdown(ctx)
	sid := "s-compaction-replay"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "openai-compact",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "m-compact",
		Profile:      compactionTestProfile(200000, 50),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession compaction: %v", err)
	}
	summary := "Compacted: turns 1-4 summarized"
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "after compaction", CompactionSummary: summary}); err != nil {
		t.Fatalf("fresh-session RunTurn: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 3, UserPrompt: "live follow-up", CompactionSummary: summary}); err != nil {
		t.Fatalf("live RunTurn: %v", err)
	}
	mu.Lock()
	got := append([]capturedOpenAIReq(nil), reqs...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("HTTP calls = %d, want 2", len(got))
	}
	first := lastUserMessageContent(t, got[0])
	if !strings.Contains(first, "<system-state-delta kind=\"compaction\">\n"+summary) {
		t.Fatalf("fresh-session prompt missing compaction block: %q", first)
	}
	if !strings.Contains(first, "after compaction") {
		t.Fatalf("fresh-session prompt missing user text: %q", first)
	}
	second := lastUserMessageContent(t, got[1])
	if strings.Contains(second, "<system-state-delta kind=\"compaction\">") {
		t.Fatalf("compaction summary re-injected on live turn: %q", second)
	}
	if !strings.Contains(second, "live follow-up") {
		t.Fatalf("live turn prompt missing user text: %q", second)
	}
}
