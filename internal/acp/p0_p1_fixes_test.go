package acp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
)

type stubInlineDriver struct {
	mu           sync.Mutex
	promptCalls  int
	promptResult SessionPromptResult
	promptErr    error
	lastUsed     time.Time
	touchCount   int
	notifyCount  int
	clock        config.Clock
}

func (d *stubInlineDriver) PID() int            { return 0 }
func (d *stubInlineDriver) LastUsed() time.Time { d.mu.Lock(); defer d.mu.Unlock(); return d.lastUsed }
func (d *stubInlineDriver) Touch() {
	d.mu.Lock()
	d.touchCount++
	if d.clock != nil {
		d.lastUsed = d.clock.Now()
	}
	d.mu.Unlock()
}
func (d *stubInlineDriver) NotifyActivity() {
	d.mu.Lock()
	d.notifyCount++
	d.mu.Unlock()
}
func (d *stubInlineDriver) NewSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "stub-acp-sid", nil
}
func (d *stubInlineDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *stubInlineDriver) ForkSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *stubInlineDriver) Prompt(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	d.promptCalls++
	res := d.promptResult
	err := d.promptErr
	d.mu.Unlock()
	return res, err
}
func (d *stubInlineDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *stubInlineDriver) CancelSession(_ string) error                       { return nil }
func (d *stubInlineDriver) Close()                                             {}

func TestDetectInlineAPIErrorNarrowingAndToolCallsGuard(t *testing.T) {
	positives := []string{
		"API Error: upstream overloaded_error (529)",
		"Upstream API error: rate_limit_error",
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		`{"type": "api_error", "message": "internal_server_error"}`,
		"Error: 429 resource_exhausted: quota exceeded",
		"529 overloaded_error: try again later",
	}
	for _, s := range positives {
		if tok, ok := DetectInlineAPIError(s); !ok || tok == "" {
			t.Errorf("DetectInlineAPIError(%q) = (%q, %v), want true", s, tok, ok)
		}
	}

	negatives := []string{
		"We updated the retry logic to handle rate_limit_error and overloaded_error cleanly.",
		"The test checks that internal_server_error returns HTTP 500.",
		"API Error: details below\n\nHere is a multi-paragraph explanation of overloaded_error.",
		"API Error: example\n```\noverloaded_error\n```",
		"API Error: " + strings.Repeat("x", 620) + " overloaded_error",
	}
	for _, s := range negatives {
		if tok, ok := DetectInlineAPIError(s); ok {
			t.Errorf("DetectInlineAPIError(%q) false-positived with token %q", s, tok)
		}
	}

	// ToolCalls > 0 must never trigger ErrInlineAPIError even if text matches an error envelope.
	drv := &stubInlineDriver{
		promptResult: SessionPromptResult{
			Text:       "API Error: upstream overloaded_error (529)",
			ToolCalls:  1,
			StopReason: "end_turn",
		},
	}
	mgr := NewWorkerManager(WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
		return drv, nil
	}))
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-toolcalls",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: t.TempDir(),
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	res, err := mgr.RunTurn(context.Background(), TurnRequest{
		SessionID:  "s-toolcalls",
		TurnSeq:    1,
		UserPrompt: "check logs",
	})
	if err != nil {
		t.Fatalf("RunTurn with ToolCalls=1 unexpected error: %v", err)
	}
	if res.Retries != 0 || drv.promptCalls != 1 {
		t.Fatalf("expected 0 retries and 1 prompt call, got retries=%d calls=%d", res.Retries, drv.promptCalls)
	}
}

func TestRunTurnErrorUpdateGuardsNonRunningAttentionState(t *testing.T) {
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

	fc := config.NewFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	seed := func(sid, attnState string) {
		t.Helper()
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                sid,
			Title:             sid,
			Source:            "web",
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      tmp,
			RoleID:            "implementer",
			EngineID:          "eng-stub",
			ModelID:           "m1",
			BehaviorProfileID: "default",
			AttentionState:    attnState,
			UpdatedAt:         fc.Now().Unix(),
		}); err != nil {
			t.Fatalf("InsertSession(%s): %v", sid, err)
		}
	}
	seed("s-blocked", "blocked")
	seed("s-running", "running")

	drv := &stubInlineDriver{
		promptErr: errors.New("non-retryable transport failure"),
		clock:     fc,
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)

	for _, sid := range []string{"s-blocked", "s-running"} {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub"},
			ModelID:      "m1",
			WorktreePath: tmp,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "go"}); err == nil {
			t.Fatalf("expected RunTurn(%s) to fail", sid)
		}
	}

	var blockedState, runningState string
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = 's-blocked';`).Scan(&blockedState); err != nil {
		t.Fatalf("query s-blocked: %v", err)
	}
	if blockedState != "blocked" {
		t.Fatalf("s-blocked attention_state = %q, want blocked (must never be overwritten)", blockedState)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = 's-running';`).Scan(&runningState); err != nil {
		t.Fatalf("query s-running: %v", err)
	}
	if runningState != "errored" {
		t.Fatalf("s-running attention_state = %q, want errored", runningState)
	}

	// Verify TouchSession updates both LRU Touch() and NotifyActivity().
	drv.mu.Lock()
	beforeTouch, beforeNotify := drv.touchCount, drv.notifyCount
	drv.mu.Unlock()
	mgr.TouchSession("s-running") // driver detached on error, so register a live one
	drv2 := &stubInlineDriver{
		promptResult: SessionPromptResult{Text: "ok", StopReason: "end_turn"},
		clock:        fc,
	}
	mgr2 := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    "s-touch",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: tmp,
	}); err != nil {
		t.Fatalf("RegisterSession(s-touch): %v", err)
	}
	if _, err := mgr2.RunTurn(ctx, TurnRequest{SessionID: "s-touch", TurnSeq: 1, UserPrompt: "hi"}); err != nil {
		t.Fatalf("RunTurn(s-touch): %v", err)
	}
	fc.Advance(5 * time.Second)
	mgr2.TouchSession("s-touch")
	drv2.mu.Lock()
	tc, nc := drv2.touchCount, drv2.notifyCount
	lu := drv2.lastUsed
	drv2.mu.Unlock()
	if tc == 0 || nc == 0 || !lu.Equal(fc.Now()) {
		t.Fatalf("TouchSession did not invoke Touch/NotifyActivity: touch=%d notify=%d lastUsed=%v now=%v (prev=%d/%d)", tc, nc, lu, fc.Now(), beforeTouch, beforeNotify)
	}
}

// funcDriver is a deterministic, race-safe EngineDriver + UnattendedSetter test double.
type funcDriver struct {
	mu               sync.Mutex
	clock            config.Clock
	lastUsed         time.Time
	acpSIDSeq        int
	forkSID          string
	onNewSession     func(ctx context.Context, p DriverSessionParams) (string, error)
	onForkSession    func(ctx context.Context, p DriverSessionParams) (string, error)
	onPrompt         func(ctx context.Context, sid string, blocks []PromptContentBlock, call int) (SessionPromptResult, error)
	onSteer          func(ctx context.Context, sid, text string) (bool, error)
	onCancel         func(sid string) error
	onClose          func()
	promptCalls      int
	steerCalls       int
	cancelCalls      int
	closeCalls       int
	unattended       atomic.Bool
	unattendedEvents []bool
	onUpdate         func(UpdateEvent)
}

var _ UnattendedSetter = (*funcDriver)(nil)

func (d *funcDriver) PID() int { return 0 }
func (d *funcDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *funcDriver) Touch() {
	d.mu.Lock()
	if d.clock != nil {
		d.lastUsed = d.clock.Now()
	}
	d.mu.Unlock()
}
func (d *funcDriver) SetUnattended(v bool) {
	d.unattended.Store(v)
	d.mu.Lock()
	d.unattendedEvents = append(d.unattendedEvents, v)
	d.mu.Unlock()
}
func (d *funcDriver) IsUnattended() bool {
	return d.unattended.Load()
}
func (d *funcDriver) NewSession(ctx context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.onUpdate = p.Callbacks.OnUpdate
	d.acpSIDSeq++
	seq := d.acpSIDSeq
	fn := d.onNewSession
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, p)
	}
	return fmt.Sprintf("func-acp-sid-%d", seq), nil
}
func (d *funcDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.onUpdate = p.Callbacks.OnUpdate
	d.mu.Unlock()
	return p.ProviderSessionID, nil
}
func (d *funcDriver) ForkSession(ctx context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	fn := d.onForkSession
	forkSID := d.forkSID
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, p)
	}
	if forkSID != "" {
		return forkSID, nil
	}
	return "", ErrForkUnsupported
}
func (d *funcDriver) Prompt(ctx context.Context, sid string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	d.promptCalls++
	call := d.promptCalls
	fn := d.onPrompt
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, sid, blocks, call)
	}
	return SessionPromptResult{Text: "ok", StopReason: "end_turn"}, nil
}
func (d *funcDriver) Steer(ctx context.Context, sid, text string) (bool, error) {
	d.mu.Lock()
	d.steerCalls++
	fn := d.onSteer
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, sid, text)
	}
	return false, nil
}
func (d *funcDriver) CancelSession(sid string) error {
	d.mu.Lock()
	d.cancelCalls++
	fn := d.onCancel
	d.mu.Unlock()
	if fn != nil {
		return fn(sid)
	}
	return nil
}
func (d *funcDriver) Close() {
	d.mu.Lock()
	d.closeCalls++
	fn := d.onClose
	d.mu.Unlock()
	if fn != nil {
		fn()
	}
}
func (d *funcDriver) emitUpdate(ev UpdateEvent) {
	d.mu.Lock()
	fn := d.onUpdate
	d.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

type funcMiddleware struct {
	id           string
	prePrompt    func(ctx context.Context, mctx MiddlewareContext, prompt string) (string, error)
	postResponse func(ctx context.Context, mctx MiddlewareContext, response string) (string, error)
}

func (m *funcMiddleware) ID() string { return m.id }
func (m *funcMiddleware) PrePrompt(ctx context.Context, mctx MiddlewareContext, prompt string) (string, error) {
	if m.prePrompt != nil {
		return m.prePrompt(ctx, mctx, prompt)
	}
	return prompt, nil
}
func (m *funcMiddleware) PostResponse(ctx context.Context, mctx MiddlewareContext, response string) (string, error) {
	if m.postResponse != nil {
		return m.postResponse(ctx, mctx, response)
	}
	return response, nil
}

// A1: Steer arriving during post-turn RunPostResponse / after safety-net drain must fall back
// to prompt_queue (never stranded in .queue); >5 mid-turn steers return leftover steers in
// TurnResult.UnconsumedSteers with a clean .queue file.
func TestA1SteerPostResponseWindowAndUnconsumedSteerCap(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")

	// Subtest 1: steer arriving during RunPostResponse returns Mode="queue" and never creates .queue.
	sid1 := "s-a1-postresp"
	seedSessionRow(t, store, sid1, worktree, fc.Now().Unix())

	enteredPostResp := make(chan struct{})
	releasePostResp := make(chan struct{})
	drv1 := &funcDriver{
		clock: fc,
		onSteer: func(ctx context.Context, acpSID, text string) (bool, error) {
			if err := EnqueueSteer(ctx, steerDir, acpSID, text); err != nil {
				return false, err
			}
			return true, nil
		},
		onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
			return SessionPromptResult{Text: "initial done", StopReason: "end_turn"}, nil
		},
	}
	mw := &funcMiddleware{
		id: "gate-postresp",
		postResponse: func(_ context.Context, _ MiddlewareContext, resp string) (string, error) {
			close(enteredPostResp)
			<-releasePostResp
			return resp + " [post]", nil
		},
	}
	prof1 := defaultProfile()
	prof1.WorkflowPolicy.Middleware = []string{"gate-postresp"}

	mgr1 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithMiddlewareChain(NewMiddlewareChain(mw)),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv1, nil
		}),
	)
	if err := mgr1.RegisterSession(SessionConfig{
		SessionID:    sid1,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      prof1,
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid1, err)
	}

	type turnOut struct {
		res TurnResult
		err error
	}
	turnCh := make(chan turnOut, 1)
	go func() {
		res, err := mgr1.RunTurn(ctx, TurnRequest{SessionID: sid1, TurnSeq: 1, UserPrompt: "do work"})
		turnCh <- turnOut{res: res, err: err}
	}()

	<-enteredPostResp
	deliv, err := mgr1.Steer(ctx, sid1, "late steer during post-response")
	if err != nil {
		t.Fatalf("Steer during RunPostResponse: %v", err)
	}
	if deliv.Mode != "queue" || deliv.QueueID == "" || deliv.TurnSeq != 0 {
		t.Fatalf("Steer during RunPostResponse = %+v, want Mode=queue with QueueID and TurnSeq=0", deliv)
	}
	drv1.mu.Lock()
	steerCalls := drv1.steerCalls
	drv1.mu.Unlock()
	if steerCalls != 0 {
		t.Fatalf("drv1.steerCalls = %d, want 0 (must not steer after safety-net drain)", steerCalls)
	}

	close(releasePostResp)
	out1 := <-turnCh
	if out1.err != nil {
		t.Fatalf("RunTurn(%s): %v", sid1, out1.err)
	}
	if out1.res.AssistantText != "initial done [post]" {
		t.Fatalf("AssistantText = %q, want %q", out1.res.AssistantText, "initial done [post]")
	}
	qPath1, _ := steerPaths(steerDir, out1.res.ACPSessionID)
	if _, serr := os.Stat(qPath1); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("late steer must never strand .queue file %s (stat err=%v)", qPath1, serr)
	}
	queuedPrompt, hasQueued, derr := mgr1.DequeueNextPrompt(ctx, sid1)
	if derr != nil || !hasQueued || queuedPrompt != "late steer during post-response" {
		t.Fatalf("DequeueNextPrompt = (%q, %v, %v), want queued late steer", queuedPrompt, hasQueued, derr)
	}

	// Subtest 2: >5 mid-turn steers return leftover steers in TurnResult.UnconsumedSteers with clean .queue.
	sid2 := "s-a1-cap"
	seedSessionRow(t, store, sid2, worktree, fc.Now().Unix())
	drv2 := &funcDriver{
		clock: fc,
		onPrompt: func(pctx context.Context, acpSID string, _ []PromptContentBlock, call int) (SessionPromptResult, error) {
			switch {
			case call >= 1 && call <= 5:
				if err := EnqueueSteer(pctx, steerDir, acpSID, fmt.Sprintf("follow-%d", call)); err != nil {
					return SessionPromptResult{}, err
				}
			case call == 6:
				if err := EnqueueSteer(pctx, steerDir, acpSID, "leftover-6"); err != nil {
					return SessionPromptResult{}, err
				}
				if err := EnqueueSteer(pctx, steerDir, acpSID, "leftover-7"); err != nil {
					return SessionPromptResult{}, err
				}
			}
			return SessionPromptResult{Text: fmt.Sprintf("reply-%d", call), StopReason: "end_turn"}, nil
		},
	}
	mgr2 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    sid2,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid2, err)
	}
	res2, err := mgr2.RunTurn(ctx, TurnRequest{SessionID: sid2, TurnSeq: 1, UserPrompt: "start"})
	if err != nil {
		t.Fatalf("RunTurn(%s): %v", sid2, err)
	}
	drv2.mu.Lock()
	promptCalls2 := drv2.promptCalls
	drv2.mu.Unlock()
	if promptCalls2 != 6 {
		t.Fatalf("promptCalls = %d, want 6 (1 initial + 5 follow-up cap)", promptCalls2)
	}
	wantUnconsumed := []string{"leftover-6", "leftover-7"}
	if !reflect.DeepEqual(res2.UnconsumedSteers, wantUnconsumed) {
		t.Fatalf("UnconsumedSteers = %v, want %v", res2.UnconsumedSteers, wantUnconsumed)
	}
	qPath2, _ := steerPaths(steerDir, res2.ACPSessionID)
	if _, serr := os.Stat(qPath2); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf(".queue file %s must be unlinked after unconsumed drain (stat err=%v)", qPath2, serr)
	}
}

// A2 (part 1): Steers arriving during pre-prompt return Mode="queue"; steers drained/queued
// during retryable attempt 0 are preserved and injected into attempt 1 prompt.
func TestA2RetrySteerPreservationAndPrePromptReject(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")

	sidPre := "s-a2-preprompt"
	seedSessionRow(t, store, sidPre, worktree, fc.Now().Unix())
	enteredPre := make(chan struct{})
	releasePre := make(chan struct{})
	drvPre := &funcDriver{
		clock:   fc,
		onSteer: func(_ context.Context, _, _ string) (bool, error) { return true, nil },
	}
	mwPre := &funcMiddleware{
		id: "gate-preprompt",
		prePrompt: func(_ context.Context, _ MiddlewareContext, p string) (string, error) {
			close(enteredPre)
			<-releasePre
			return p, nil
		},
	}
	profPre := defaultProfile()
	profPre.WorkflowPolicy.Middleware = []string{"gate-preprompt"}
	mgrPre := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithMiddlewareChain(NewMiddlewareChain(mwPre)),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drvPre, nil
		}),
	)
	if err := mgrPre.RegisterSession(SessionConfig{
		SessionID:    sidPre,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      profPre,
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidPre, err)
	}
	preDone := make(chan error, 1)
	go func() {
		_, err := mgrPre.RunTurn(ctx, TurnRequest{SessionID: sidPre, TurnSeq: 1, UserPrompt: "hello"})
		preDone <- err
	}()
	<-enteredPre
	preDeliv, err := mgrPre.Steer(ctx, sidPre, "steer during pre-prompt")
	if err != nil {
		t.Fatalf("Steer during PrePrompt: %v", err)
	}
	if preDeliv.Mode != "queue" || preDeliv.QueueID == "" {
		t.Fatalf("Steer during PrePrompt = %+v, want Mode=queue", preDeliv)
	}
	drvPre.mu.Lock()
	preSteerCalls := drvPre.steerCalls
	drvPre.mu.Unlock()
	if preSteerCalls != 0 {
		t.Fatalf("drvPre.steerCalls = %d, want 0 during PrePrompt", preSteerCalls)
	}
	close(releasePre)
	if err := <-preDone; err != nil {
		t.Fatalf("RunTurn(%s): %v", sidPre, err)
	}

	// Retryable attempt 0 preserves in-memory, hook-drained, and disk-queued steers into attempt 1.
	sidRetry := "s-a2-retry"
	seedSessionRow(t, store, sidRetry, worktree, fc.Now().Unix())
	inAttempt0 := make(chan string, 1)
	releaseAttempt0 := make(chan struct{})
	var attempt1Prompt string
	var factoryCalls atomic.Int32
	mgrRetry := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			n := factoryCalls.Add(1)
			return &funcDriver{
				clock: fc,
				onNewSession: func(_ context.Context, _ DriverSessionParams) (string, error) {
					return fmt.Sprintf("retry-acp-%d", n), nil
				},
				onSteer: func(_ context.Context, _, _ string) (bool, error) { return true, nil },
				onPrompt: func(_ context.Context, acpSID string, blocks []PromptContentBlock, _ int) (SessionPromptResult, error) {
					if n == 1 {
						inAttempt0 <- acpSID
						<-releaseAttempt0
						return SessionPromptResult{}, ErrWorkerCrashed
					}
					if len(blocks) > 0 {
						attempt1Prompt = blocks[0].Text
					}
					return SessionPromptResult{Text: "recovered on attempt 1", StopReason: "end_turn"}, nil
				},
			}, nil
		}),
	)
	if err := mgrRetry.RegisterSession(SessionConfig{
		SessionID:    sidRetry,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidRetry, err)
	}
	type retryOut struct {
		res TurnResult
		err error
	}
	retryCh := make(chan retryOut, 1)
	go func() {
		res, rerr := mgrRetry.RunTurn(ctx, TurnRequest{SessionID: sidRetry, TurnSeq: 1, UserPrompt: "primary task"})
		retryCh <- retryOut{res: res, err: rerr}
	}()

	acpSID0 := <-inAttempt0
	dRes, err := mgrRetry.Steer(ctx, sidRetry, "in-memory-steer")
	if err != nil || dRes.Mode != "steer" || dRes.TurnSeq != 1 {
		t.Fatalf("Steer attempt 0 = (%+v, %v), want Mode=steer TurnSeq=1", dRes, err)
	}
	mgrRetry.RecordSteerDrained(sidRetry, "hook-drained-steer")
	if err := EnqueueSteer(ctx, steerDir, acpSID0, "disk-queued-steer"); err != nil {
		t.Fatalf("EnqueueSteer attempt 0: %v", err)
	}
	close(releaseAttempt0)

	rOut := <-retryCh
	if rOut.err != nil {
		t.Fatalf("RunTurn retry failed: %v", rOut.err)
	}
	if rOut.res.Retries != 1 || rOut.res.AssistantText != "recovered on attempt 1" {
		t.Fatalf("retry result = (retries=%d, text=%q)", rOut.res.Retries, rOut.res.AssistantText)
	}
	wantCarried := "[User mid-turn steer]: in-memory-steer\nhook-drained-steer\ndisk-queued-steer"
	if !strings.Contains(attempt1Prompt, wantCarried) {
		t.Fatalf("attempt 1 prompt missing carried steers:\ngot:  %q\nwant substring: %q", attempt1Prompt, wantCarried)
	}
	oldQPath, _ := steerPaths(steerDir, acpSID0)
	if _, serr := os.Stat(oldQPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("old attempt 0 .queue %s must be drained/removed (stat err=%v)", oldQPath, serr)
	}
	if rOut.res.Trace == nil || len(rOut.res.Trace.Steps) != 3 {
		t.Fatalf("attempt 1 Trace.Steps = %+v, want 3 preserved steer steps", rOut.res.Trace)
	}
}

// A2 (part 2): Cancel and non-retryable errors clean .queue completely.
func TestA2CancelAndNonRetryableCleanQueue(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")

	sidNonRetry := "s-a2-nonretry"
	seedSessionRow(t, store, sidNonRetry, worktree, fc.Now().Unix())
	var nonRetryACPSID string
	mgrErr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &funcDriver{
				clock: fc,
				onPrompt: func(pctx context.Context, acpSID string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
					nonRetryACPSID = acpSID
					if err := EnqueueSteer(pctx, steerDir, acpSID, "stranded-on-fatal"); err != nil {
						return SessionPromptResult{}, err
					}
					return SessionPromptResult{}, errors.New("non-retryable fatal error")
				},
			}, nil
		}),
	)
	if err := mgrErr.RegisterSession(SessionConfig{
		SessionID:    sidNonRetry,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidNonRetry, err)
	}
	if _, err := mgrErr.RunTurn(ctx, TurnRequest{SessionID: sidNonRetry, TurnSeq: 1, UserPrompt: "fail"}); err == nil {
		t.Fatalf("expected non-retryable error from RunTurn(%s)", sidNonRetry)
	}
	nrQPath, _ := steerPaths(steerDir, nonRetryACPSID)
	if _, serr := os.Stat(nrQPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("non-retryable error left .queue %s behind (stat err=%v)", nrQPath, serr)
	}

	sidCancel := "s-a2-cancel"
	seedSessionRow(t, store, sidCancel, worktree, fc.Now().Unix())
	cancelEntered := make(chan string, 1)
	mgrCancel := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &funcDriver{
				clock: fc,
				onPrompt: func(pctx context.Context, acpSID string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
					if err := EnqueueSteer(pctx, steerDir, acpSID, "stranded-on-cancel"); err != nil {
						return SessionPromptResult{}, err
					}
					cancelEntered <- acpSID
					<-pctx.Done()
					return SessionPromptResult{}, pctx.Err()
				},
			}, nil
		}),
	)
	if err := mgrCancel.RegisterSession(SessionConfig{
		SessionID:    sidCancel,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidCancel, err)
	}
	turnCtx, turnCancel := context.WithCancel(ctx)
	cancelErrCh := make(chan error, 1)
	go func() {
		_, cerr := mgrCancel.RunTurn(turnCtx, TurnRequest{SessionID: sidCancel, TurnSeq: 1, UserPrompt: "cancel me"})
		cancelErrCh <- cerr
	}()
	cancelACPSID := <-cancelEntered
	turnCancel()
	if cerr := <-cancelErrCh; !errors.Is(cerr, context.Canceled) {
		t.Fatalf("canceled RunTurn err = %v, want context.Canceled", cerr)
	}
	cQPath, _ := steerPaths(steerDir, cancelACPSID)
	if _, serr := os.Stat(cQPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("canceled turn left .queue %s behind (stat err=%v)", cQPath, serr)
	}
}

// A3: StopSession and StopAll respect ctx timeout when a turn/driver hangs on cancel/close,
// and StopAll clears acpSessionID + cleans .queue when driver == nil.
func TestA3StopSessionAndStopAllRespectContextTimeoutAndNilDriverCleanup(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	steerDir := filepath.Join(runtimeDir, "steer")

	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	drv1 := &funcDriver{
		clock: fc,
		onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
			close(entered1)
			<-release1
			return SessionPromptResult{}, ErrWorkerClosed
		},
	}
	mgr1 := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv1, nil
		}),
	)
	if err := mgr1.RegisterSession(SessionConfig{
		SessionID:    "s-a3-stop",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	turnDone1 := make(chan struct{})
	go func() {
		defer close(turnDone1)
		if _, err := mgr1.RunTurn(ctx, TurnRequest{SessionID: "s-a3-stop", TurnSeq: 1, UserPrompt: "hang"}); err == nil {
			t.Errorf("expected hanging RunTurn to return error")
		}
	}()
	<-entered1

	expiredCtx, expiredCancel := context.WithDeadline(ctx, time.Now().Add(-time.Millisecond))
	defer expiredCancel()
	stopErr := mgr1.StopSession(expiredCtx, "s-a3-stop")
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Fatalf("StopSession with expired ctx err = %v, want context.DeadlineExceeded", stopErr)
	}
	drv1.mu.Lock()
	closeCalls1 := drv1.closeCalls
	drv1.mu.Unlock()
	if closeCalls1 != 1 {
		t.Fatalf("drv1.closeCalls = %d, want 1", closeCalls1)
	}
	close(release1)
	<-turnDone1

	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	drv2 := &funcDriver{
		clock: fc,
		onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
			close(entered2)
			<-release2
			return SessionPromptResult{}, ErrWorkerClosed
		},
	}
	mgr2 := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    "s-a3-hang",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(s-a3-hang): %v", err)
	}
	const orphanedACPSID = "acp-orphaned-nil-driver"
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:     "s-a3-nildrv",
		EngineID:      "eng-stub",
		EngineSpec:    config.EngineSpec{Kind: "stub"},
		ModelID:       "m1",
		ACPSessionRef: orphanedACPSID,
		WorktreePath:  worktree,
		RuntimeDir:    runtimeDir,
		SteerDir:      steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(s-a3-nildrv): %v", err)
	}
	if err := EnqueueSteer(ctx, steerDir, orphanedACPSID, "stale steer on nil driver"); err != nil {
		t.Fatalf("EnqueueSteer(orphaned): %v", err)
	}

	turnDone2 := make(chan struct{})
	go func() {
		defer close(turnDone2)
		if _, err := mgr2.RunTurn(ctx, TurnRequest{SessionID: "s-a3-hang", TurnSeq: 1, UserPrompt: "hang2"}); err == nil {
			t.Errorf("expected hanging RunTurn 2 to return error")
		}
	}()
	<-entered2

	stopAllCtx, stopAllCancel := context.WithDeadline(ctx, time.Now().Add(-time.Millisecond))
	defer stopAllCancel()
	mgr2.StopAll(stopAllCtx)

	nilMS, err := mgr2.getSession("s-a3-nildrv")
	if err != nil {
		t.Fatalf("getSession(s-a3-nildrv): %v", err)
	}
	nilMS.mu.Lock()
	gotACPSID := nilMS.acpSessionID
	gotDrv := nilMS.driver
	nilMS.mu.Unlock()
	if gotACPSID != "" || gotDrv != nil {
		t.Fatalf("s-a3-nildrv after StopAll = (acpSessionID=%q, driver=%v), want (\"\", nil)", gotACPSID, gotDrv)
	}
	orphanQPath, _ := steerPaths(steerDir, orphanedACPSID)
	if _, serr := os.Stat(orphanQPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("StopAll must clean orphaned .queue %s when driver==nil (stat err=%v)", orphanQPath, serr)
	}

	close(release2)
	<-turnDone2
}

// A4: Middleware FailOpen:true returns context.Canceled (never fails open, 0 warnings),
// and FailOpen:false wraps underlying errors with %w preserving errors.Is(err, context.Canceled).
func TestA4MiddlewareCancelNeverFailsOpenAndWrapsWithPercentW(t *testing.T) {
	reqEntered := make(chan struct{}, 4)
	releaseHandlers := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reqEntered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-releaseHandlers:
		}
	}))
	defer func() {
		close(releaseHandlers)
		srv.Close()
	}()

	mwOpen, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "mw-fail-open",
		Kind:     "http_json",
		Endpoint: srv.URL,
		Stage:    "both",
		TimeoutS: 10,
		FailOpen: true,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec(open): %v", err)
	}
	mwClosed, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "mw-fail-closed",
		Kind:     "http_json",
		Endpoint: srv.URL,
		Stage:    "both",
		TimeoutS: 10,
		FailOpen: false,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec(closed): %v", err)
	}

	var warnCount atomic.Int32
	chain := NewMiddlewareChain(mwOpen, mwClosed)
	chain.SetOnWarning(func(_, _ string, _ MiddlewareContext, _ error) {
		warnCount.Add(1)
	})

	mctx := MiddlewareContext{SessionID: "s-a4", TurnSeq: 1, RoleID: "implementer", ModelID: "m1"}

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, rerr := chain.RunPrePrompt(ctx1, []string{"mw-fail-open"}, mctx, "prompt")
		errCh1 <- rerr
	}()
	<-reqEntered
	cancel1()
	if rerr := <-errCh1; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("FailOpen=true PrePrompt canceled err = %v, want context.Canceled", rerr)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh2 := make(chan error, 1)
	go func() {
		_, rerr := chain.RunPostResponse(ctx2, []string{"mw-fail-open"}, mctx, "response")
		errCh2 <- rerr
	}()
	<-reqEntered
	cancel2()
	if rerr := <-errCh2; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("FailOpen=true PostResponse canceled err = %v, want context.Canceled", rerr)
	}
	if got := warnCount.Load(); got != 0 {
		t.Fatalf("FailOpen=true cancellation emitted %d warnings, want 0", got)
	}

	ctx3, cancel3 := context.WithCancel(context.Background())
	errCh3 := make(chan error, 1)
	go func() {
		_, rerr := chain.RunPrePrompt(ctx3, []string{"mw-fail-closed"}, mctx, "prompt")
		errCh3 <- rerr
	}()
	<-reqEntered
	cancel3()
	if rerr := <-errCh3; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("FailOpen=false canceled err = %v, want context.Canceled", rerr)
	}

	sm, ok := mwClosed.(*specMiddleware)
	if !ok {
		t.Fatalf("mwClosed type = %T, want *specMiddleware", mwClosed)
	}
	_, wrapErr := sm.handleTransportErr(context.Background(), mctx, "pre_prompt", "orig", context.Canceled)
	if !errors.Is(wrapErr, ErrMiddlewareFailed) || !errors.Is(wrapErr, context.Canceled) {
		t.Fatalf("FailOpen=false handleTransportErr = %v, want wrapping both ErrMiddlewareFailed and context.Canceled", wrapErr)
	}
}

// A5: SetUnattendedMode dynamically updates warm worker IsUnattended(), ensureDriver syncs
// UnattendedSetter on warm reuse and new driver binding, and RunTurn checks live unattended state.
func TestA5SetUnattendedModeUpdatesWarmWorkerAndRunTurnLive(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC))

	w := &Worker{}
	if w.IsUnattended() {
		t.Fatal("fresh Worker.IsUnattended() = true, want false")
	}
	sd := &acpStdioDriver{worker: w}
	sd.SetUnattended(true)
	if !w.IsUnattended() {
		t.Fatal("after acpStdioDriver.SetUnattended(true), Worker.IsUnattended() = false")
	}
	sd.SetUnattended(false)
	if w.IsUnattended() {
		t.Fatal("after acpStdioDriver.SetUnattended(false), Worker.IsUnattended() = true")
	}

	const decisionText = `Done.
<autonomous-decision>{"topic":"testing","decision":"use barriers","rationale":"deterministic","impact":"low"}</autonomous-decision>`

	inPrompt := make(chan int, 2)
	releasePrompt := make(chan struct{})
	var curReleaseMu sync.Mutex
	curRelease := releasePrompt

	drv := &funcDriver{
		clock: fc,
		onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, call int) (SessionPromptResult, error) {
			inPrompt <- call
			curReleaseMu.Lock()
			ch := curRelease
			curReleaseMu.Unlock()
			<-ch
			return SessionPromptResult{Text: decisionText, StopReason: "end_turn"}, nil
		},
	}
	mgr := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	const sid = "s-a5-unattended"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      sid,
		EngineID:       "eng-stub",
		EngineSpec:     config.EngineSpec{Kind: "stub"},
		ModelID:        "m1",
		UnattendedMode: false,
		WorktreePath:   worktree,
		RuntimeDir:     runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	type turnOut struct {
		res TurnResult
		err error
	}
	outCh := make(chan turnOut, 1)
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "turn 1"})
		outCh <- turnOut{res: res, err: err}
	}()
	if call := <-inPrompt; call != 1 {
		t.Fatalf("expected prompt call 1, got %d", call)
	}
	if drv.IsUnattended() {
		t.Fatal("driver IsUnattended() = true at start of turn 1, want false")
	}
	if err := mgr.SetUnattendedMode(sid, true); err != nil {
		t.Fatalf("SetUnattendedMode(true): %v", err)
	}
	if !drv.IsUnattended() {
		t.Fatal("SetUnattendedMode(true) did not immediately update warm driver IsUnattended()")
	}
	close(releasePrompt)
	out1 := <-outCh
	if out1.err != nil {
		t.Fatalf("RunTurn 1: %v", out1.err)
	}
	if len(out1.res.AutonomousDecisions) != 1 || len(out1.res.DecisionErrors) != 0 {
		t.Fatalf("Turn 1 live unattended parse = (decisions=%+v, errs=%v), want 1 valid decision", out1.res.AutonomousDecisions, out1.res.DecisionErrors)
	}

	// Simulate warm driver drift before Turn 2; ensureDriver reuse must re-sync UnattendedSetter to true.
	drv.SetUnattended(false)
	release2 := make(chan struct{})
	curReleaseMu.Lock()
	curRelease = release2
	curReleaseMu.Unlock()
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "turn 2"})
		outCh <- turnOut{res: res, err: err}
	}()
	if call := <-inPrompt; call != 2 {
		t.Fatalf("expected prompt call 2, got %d", call)
	}
	if !drv.IsUnattended() {
		t.Fatal("ensureDriver warm worker reuse did not sync UnattendedSetter to live cfg.UnattendedMode=true")
	}
	if err := mgr.SetUnattendedMode(sid, false); err != nil {
		t.Fatalf("SetUnattendedMode(false): %v", err)
	}
	if drv.IsUnattended() {
		t.Fatal("SetUnattendedMode(false) did not update warm driver IsUnattended() to false")
	}
	close(release2)
	out2 := <-outCh
	if out2.err != nil {
		t.Fatalf("RunTurn 2: %v", out2.err)
	}
	if len(out2.res.AutonomousDecisions) != 0 {
		t.Fatalf("Turn 2 live unattended=false parsed %d decisions, want 0", len(out2.res.AutonomousDecisions))
	}
}

// A6: DeleteSession stops and removes a session from WorkerManager.sessions without deleting a
// concurrently re-registered session; ensureDriver rejects RowsAffected()==0 without stale state.
func TestA6DeleteSessionConcurrentReregisterAndPersistRowGuard(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	drv1 := &funcDriver{clock: fc}
	mgr := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv1, nil
		}),
	)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-a6-del",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(s-a6-del): %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-a6-del", TurnSeq: 1, UserPrompt: "warm"}); err != nil {
		t.Fatalf("RunTurn(s-a6-del): %v", err)
	}
	if err := mgr.DeleteSession(ctx, "s-a6-del"); err != nil {
		t.Fatalf("DeleteSession(s-a6-del): %v", err)
	}
	if _, err := mgr.getSession("s-a6-del"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("getSession after DeleteSession err = %v, want ErrSessionNotFound", err)
	}
	drv1.mu.Lock()
	closed1 := drv1.closeCalls
	drv1.mu.Unlock()
	if closed1 != 1 || mgr.ActiveWarmWorkers() != 0 {
		t.Fatalf("after DeleteSession: closeCalls=%d activeWarm=%d, want 1 and 0", closed1, mgr.ActiveWarmWorkers())
	}

	// Concurrent RegisterSession while DeleteSession is stopping must NOT be deleted.
	inPrompt := make(chan struct{})
	releasePrompt := make(chan struct{})
	inClose := make(chan struct{})
	releaseClose := make(chan struct{})
	drv2 := &funcDriver{
		clock: fc,
		onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
			close(inPrompt)
			<-releasePrompt
			return SessionPromptResult{}, ErrWorkerClosed
		},
		onClose: func() {
			close(inClose)
			<-releaseClose
		},
	}
	mgr2 := NewWorkerManager(
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	const sidRereg = "s-a6-rereg"
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    sidRereg,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidRereg, err)
	}
	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		if _, err := mgr2.RunTurn(ctx, TurnRequest{SessionID: sidRereg, TurnSeq: 1, UserPrompt: "run"}); err == nil {
			t.Errorf("expected stopped RunTurn to return error")
		}
	}()
	<-inPrompt

	delDone := make(chan error, 1)
	go func() {
		delDone <- mgr2.DeleteSession(ctx, sidRereg)
	}()
	<-inClose

	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    sidRereg,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m2-reregistered",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("concurrent RegisterSession(%s): %v", sidRereg, err)
	}
	close(releaseClose)
	close(releasePrompt)
	<-turnDone
	if derr := <-delDone; derr != nil {
		t.Fatalf("DeleteSession(%s): %v", sidRereg, derr)
	}
	msRereg, err := mgr2.getSession(sidRereg)
	if err != nil {
		t.Fatalf("concurrently re-registered session %s was wrongly deleted: %v", sidRereg, err)
	}
	msRereg.mu.Lock()
	gotModel := msRereg.cfg.ModelID
	msRereg.mu.Unlock()
	if gotModel != "m2-reregistered" {
		t.Fatalf("re-registered session ModelID = %q, want m2-reregistered", gotModel)
	}

	// ensureDriver checks RowsAffected()==1 when persisting acp_session_ref on a previously persisted
	// session whose DB row was deleted, rolling back driver + state without leaving stale refs.
	drv3 := &funcDriver{clock: fc}
	mgr3 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv3, nil
		}),
	)
	const sidMissingDB = "s-a6-deleted-db-row"
	if err := mgr3.RegisterSession(SessionConfig{
		SessionID:     sidMissingDB,
		EngineID:      "eng-stub",
		EngineSpec:    config.EngineSpec{Kind: "stub"},
		ModelID:       "m1",
		ACPSessionRef: "prior-persisted-ref",
		WorktreePath:  worktree,
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidMissingDB, err)
	}
	if _, err := mgr3.RunTurn(ctx, TurnRequest{SessionID: sidMissingDB, TurnSeq: 1, UserPrompt: "hi"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("RunTurn with deleted DB session row err = %v, want ErrSessionNotFound", err)
	}
	drv3.mu.Lock()
	closed3 := drv3.closeCalls
	promptCalls3 := drv3.promptCalls
	drv3.mu.Unlock()
	if closed3 != 1 || promptCalls3 != 0 || mgr3.ActiveWarmWorkers() != 0 {
		t.Fatalf("missing DB row rollback: closeCalls=%d promptCalls=%d activeWarm=%d, want 1/0/0", closed3, promptCalls3, mgr3.ActiveWarmWorkers())
	}
	msMissing, err := mgr3.getSession(sidMissingDB)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sidMissingDB, err)
	}
	msMissing.mu.Lock()
	staleDrv := msMissing.driver
	staleSID := msMissing.acpSessionID
	msMissing.mu.Unlock()
	if staleDrv != nil || staleSID != "" {
		t.Fatalf("stale state left after RowsAffected()==0: driver=%v acpSessionID=%q", staleDrv, staleSID)
	}

	// Ephemeral sessions (e.g. handoff-arch-* / flow:* without a DB row or prior ref) remain runnable.
	drvEph := &funcDriver{clock: fc}
	mgrEph := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drvEph, nil
		}),
	)
	if err := mgrEph.RegisterSession(SessionConfig{
		SessionID:    "handoff-arch-ephemeral",
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(ephemeral): %v", err)
	}
	if _, err := mgrEph.RunTurn(ctx, TurnRequest{SessionID: "handoff-arch-ephemeral", TurnSeq: 1, UserPrompt: "summarize"}); err != nil {
		t.Fatalf("RunTurn(ephemeral) failed: %v", err)
	}
}

// A7: Hook-drained steers insert clean separation preventing glued words (word1word2),
// TextOffset stays exact across \n\n-terminated follow-ups and PostResponse rewrites,
// and DeliveryResult.TurnSeq is populated accurately.
func TestA7TextOffsetExactnessSteerSpacingAndDeliveryTurnSeq(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	// Subtest 1: Hook-drained steer prevents glued "word1word2" while keeping TextOffset synced.
	sid1 := "s-a7-spacing"
	seedSessionRow(t, store, sid1, worktree, fc.Now().Unix())
	mgr1 := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus), WithClock(fc))
	if err := mgr1.RegisterSession(SessionConfig{
		SessionID:    sid1,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid1, err)
	}
	ms1, err := mgr1.getSession(sid1)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sid1, err)
	}
	mgr1.beginTurnTrace(ms1, sid1, 1)
	mgr1.handleDriverUpdate(sid1, UpdateEvent{Kind: "agent_message_chunk", Text: "word1"})
	mgr1.RecordMidTurnSteer(sid1, "redirect now")
	mgr1.handleDriverUpdate(sid1, UpdateEvent{Kind: "agent_message_chunk", Text: "word2"})
	mgr1.RecordMidTurnSteer(sid1, "second redirect")
	mgr1.handleDriverUpdate(sid1, UpdateEvent{Kind: "agent_message_chunk", Text: "word3"})
	trace1 := mgr1.finalizeTurnTrace(ms1, "word1word2word3", nil)
	if trace1 == nil {
		t.Fatal("finalizeTurnTrace returned nil")
	}
	const wantSpaced = "word1\n\nword2\n\nword3"
	if trace1.Text != wantSpaced {
		t.Fatalf("trace1.Text = %q, want %q (must prevent glued word1word2)", trace1.Text, wantSpaced)
	}
	wantSteps1 := []TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: utf16Len("word1")},
		{Kind: "steer", ID: "st-1", Text: "redirect now", TextOffset: utf16Len("word1")},
		{Kind: "text", ID: "tx-2", TextOffset: utf16Len("word1"), TextLen: utf16Len("\n\nword2")},
		{Kind: "steer", ID: "st-2", Text: "second redirect", TextOffset: utf16Len("word1\n\nword2")},
		{Kind: "text", ID: "tx-3", TextOffset: utf16Len("word1\n\nword2"), TextLen: utf16Len("\n\nword3")},
	}
	if !reflect.DeepEqual(trace1.Steps, wantSteps1) {
		t.Fatalf("trace1.Steps = %+v, want %+v", trace1.Steps, wantSteps1)
	}

	// Subtest 2: \n\n-terminated follow-up chunks keep exact TextOffset without double separator,
	// and DeliveryResult.TurnSeq is populated accurately for mid-turn steers vs queued prompts.
	sid2 := "s-a7-followup"
	seedSessionRow(t, store, sid2, worktree, fc.Now().Unix())
	inTurn7 := make(chan struct{})
	releaseTurn7 := make(chan struct{})
	var drv2 *funcDriver
	drv2 = &funcDriver{
		clock: fc,
		onSteer: func(sctx context.Context, acpSID, text string) (bool, error) {
			if err := EnqueueSteer(sctx, steerDir, acpSID, text); err != nil {
				return false, err
			}
			return true, nil
		},
		onPrompt: func(_ context.Context, acpSID string, _ []PromptContentBlock, call int) (SessionPromptResult, error) {
			if call == 1 {
				chunk := "First part 🚀\n\n"
				drv2.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: chunk})
				close(inTurn7)
				<-releaseTurn7
				return SessionPromptResult{Text: chunk, StopReason: "end_turn"}, nil
			}
			follow := "Second part."
			drv2.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: follow})
			return SessionPromptResult{Text: follow, StopReason: "end_turn"}, nil
		},
	}
	mgr2 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    sid2,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid2, err)
	}
	type turnOut struct {
		res TurnResult
		err error
	}
	turnCh := make(chan turnOut, 1)
	go func() {
		res, rerr := mgr2.RunTurn(ctx, TurnRequest{SessionID: sid2, TurnSeq: 7, UserPrompt: "go"})
		turnCh <- turnOut{res: res, err: rerr}
	}()
	<-inTurn7
	steerDeliv, err := mgr2.Steer(ctx, sid2, "mid-turn check")
	if err != nil {
		t.Fatalf("Steer turn 7: %v", err)
	}
	if steerDeliv.Mode != "steer" || steerDeliv.TurnSeq != 7 {
		t.Fatalf("Steer turn 7 DeliveryResult = %+v, want Mode=steer TurnSeq=7", steerDeliv)
	}
	close(releaseTurn7)
	out2 := <-turnCh
	if out2.err != nil {
		t.Fatalf("RunTurn(%s): %v", sid2, out2.err)
	}
	const wantMerged = "First part 🚀\n\nSecond part."
	if out2.res.AssistantText != wantMerged || out2.res.Trace == nil || out2.res.Trace.Text != wantMerged {
		t.Fatalf("merged text = (assistant=%q, trace=%+v), want %q", out2.res.AssistantText, out2.res.Trace, wantMerged)
	}
	if strings.Contains(out2.res.Trace.Text, "\n\n\n\n") {
		t.Fatalf("Trace.Text has duplicate blank-line separator: %q", out2.res.Trace.Text)
	}
	wantOff := utf16Len("First part 🚀\n\n")
	wantSteps2 := []TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: wantOff},
		{Kind: "steer", ID: "st-1", Text: "mid-turn check", TextOffset: wantOff},
		{Kind: "steer", ID: "st-2", Text: "mid-turn check", TextOffset: wantOff},
		{Kind: "text", ID: "tx-2", TextOffset: wantOff, TextLen: utf16Len("Second part.")},
	}
	if !reflect.DeepEqual(out2.res.Trace.Steps, wantSteps2) {
		t.Fatalf("out2.res.Trace.Steps = %+v, want %+v", out2.res.Trace.Steps, wantSteps2)
	}
	afterDeliv, err := mgr2.Steer(ctx, sid2, "after turn queued")
	if err != nil {
		t.Fatalf("Steer after turn: %v", err)
	}
	if afterDeliv.Mode != "queue" || afterDeliv.TurnSeq != 0 || afterDeliv.QueueID == "" {
		t.Fatalf("Steer after turn = %+v, want Mode=queue TurnSeq=0", afterDeliv)
	}

	// Subtest 3: PostResponse shortening synchronizes Trace.Text and clamps TextOffset cleanly.
	sid3 := "s-a7-postresp-clamp"
	seedSessionRow(t, store, sid3, worktree, fc.Now().Unix())
	var drv3 *funcDriver
	var mgr3 *WorkerManager
	drv3 = &funcDriver{
		clock: fc,
		onPrompt: func(_ context.Context, acpSID string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
			drv3.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "Long streamed prefix"})
			mgr3.RecordMidTurnSteer(sid3, "steer at 20")
			drv3.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "tail"})
			return SessionPromptResult{Text: "Long streamed prefixtail", StopReason: "end_turn"}, nil
		},
	}
	mwShorten := &funcMiddleware{
		id: "shorten-postresp",
		postResponse: func(_ context.Context, _ MiddlewareContext, _ string) (string, error) {
			return "短🚀", nil
		},
	}
	prof3 := defaultProfile()
	prof3.WorkflowPolicy.Middleware = []string{"shorten-postresp"}
	mgr3 = NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithMiddlewareChain(NewMiddlewareChain(mwShorten)),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv3, nil
		}),
	)
	if err := mgr3.RegisterSession(SessionConfig{
		SessionID:    sid3,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		Profile:      prof3,
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid3, err)
	}
	res3, err := mgr3.RunTurn(ctx, TurnRequest{SessionID: sid3, TurnSeq: 1, UserPrompt: "shorten"})
	if err != nil {
		t.Fatalf("RunTurn(%s): %v", sid3, err)
	}
	if res3.Trace == nil || res3.Trace.Text != "短🚀" {
		t.Fatalf("res3.Trace after PostResponse = %+v, want Text=%q", res3.Trace, "短🚀")
	}
	wantSteps3 := []TurnStepTrace{
		{Kind: "steer", ID: "st-1", Text: "steer at 20", TextOffset: utf16Len("短🚀")},
	}
	if !reflect.DeepEqual(res3.Trace.Steps, wantSteps3) {
		t.Fatalf("res3.Trace.Steps = %+v, want %+v", res3.Trace.Steps, wantSteps3)
	}
	if got := clampUTF16Offset("短🚀", 0, 2); got != 3 {
		t.Fatalf("clampUTF16Offset(\"短🚀\", 0, 2) = %d, want 3", got)
	}
}

// A8: QueueStateDelta injects queued deltas into the next turn (even before RegisterSession),
// and ResolveACPSessionID + shared-driver IPC routing resolves forked child sessions accurately.
func TestA8QueueStateDeltaAndSharedDriverIPCRouting(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)

	const sidDelta = "s-a8-delta"
	seedSessionRow(t, store, sidDelta, worktree, fc.Now().Unix())
	drvDelta := &funcDriver{clock: fc}
	mgrDelta := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drvDelta, nil
		}),
	)
	mgrDelta.QueueStateDelta(sidDelta, "Rewind completed to abc123.")
	if err := mgrDelta.RegisterSession(SessionConfig{
		SessionID:    sidDelta,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sidDelta, err)
	}
	mgrDelta.QueueStateDelta(sidDelta, "Extra runtime delta.")

	res1, err := mgrDelta.RunTurn(ctx, TurnRequest{SessionID: sidDelta, TurnSeq: 1, UserPrompt: "turn 1"})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if !res1.StateDeltaAppended ||
		!strings.Contains(res1.PromptSent, "Rewind completed to abc123.") ||
		!strings.Contains(res1.PromptSent, "Extra runtime delta.") {
		t.Fatalf("Turn 1 missing queued state deltas: appended=%v prompt=%q", res1.StateDeltaAppended, res1.PromptSent)
	}
	res2, err := mgrDelta.RunTurn(ctx, TurnRequest{SessionID: sidDelta, TurnSeq: 2, UserPrompt: "turn 2"})
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if res2.StateDeltaAppended || strings.Contains(res2.PromptSent, "Rewind completed to abc123.") {
		t.Fatalf("Turn 2 unexpectedly re-injected drained delta: appended=%v prompt=%q", res2.StateDeltaAppended, res2.PromptSent)
	}

	const parentSID = "s-a8-parent"
	const childSID = "s-a8-child"
	seedSessionRow(t, store, parentSID, worktree, fc.Now().Unix())
	seedSessionRow(t, store, childSID, worktree, fc.Now().Unix())

	parentToken, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	sharedDrv := &funcDriver{
		clock:   fc,
		forkSID: "acp-shared-child",
		onNewSession: func(_ context.Context, _ DriverSessionParams) (string, error) {
			return "acp-shared-parent", nil
		},
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return sharedDrv, nil
		}),
	)
	parentProf := defaultProfile()
	parentProf.ContextPolicy.SubtaskPrefixSharing = true
	parentProf.EnginePassthrough.DisableNativeTools = false
	parentProf.EditStrategy.Mode = "fuzzy_4stage"

	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID: parentSID,
		EngineID:  "eng-stub",
		EngineSpec: config.EngineSpec{
			Kind:                "stub",
			SupportsSessionFork: true,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      parentProf,
		WorktreePath: worktree,
		IPCToken:     parentToken,
		Mode:         "act",
		PolicyContext: policy.SessionContext{
			SessionID:        parentSID,
			WorktreePath:     worktree,
			Mode:             "act",
			EditStrategyMode: "fuzzy_4stage",
		},
		RuntimeDir: runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP(parent): %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: parentSID, TurnSeq: 1, UserPrompt: "warm parent"}); err != nil {
		t.Fatalf("RunTurn(parent): %v", err)
	}
	forkedSID, err := mgr.SpawnReadOnlySubtask(ctx, parentSID, childSID)
	if err != nil {
		t.Fatalf("SpawnReadOnlySubtask: %v", err)
	}
	if forkedSID != "acp-shared-child" {
		t.Fatalf("forkedSID = %q, want acp-shared-child", forkedSID)
	}

	if got, ok := mgr.ResolveACPSessionID("acp-shared-parent"); !ok || got != parentSID {
		t.Fatalf("ResolveACPSessionID(parent) = (%q, %v), want (%q, true)", got, ok, parentSID)
	}
	if got, ok := mgr.ResolveACPSessionID("acp-shared-child"); !ok || got != childSID {
		t.Fatalf("ResolveACPSessionID(child) = (%q, %v), want (%q, true)", got, ok, childSID)
	}
	if got, ok := mgr.ResolveACPSessionID("acp-unknown"); ok || got != "" {
		t.Fatalf("ResolveACPSessionID(unknown) = (%q, %v), want (\"\", false)", got, ok)
	}

	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)

	callPreToolUseType := func(convID, typeName string) PreToolUseDecision {
		t.Helper()
		body := fmt.Sprintf(`{"tool_name":"invoke_subagent","conversationId":%q,"arguments":{"TypeName":%q,"Workspace":"branch"}}`, convID, typeName)
		req := httptest.NewRequest(http.MethodPost, PreToolUseIPCPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+parentToken)
		req.Header.Set("X-Ace-Session-ID", parentSID)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PreToolUse(%s, %s) status = %d, body = %s", convID, typeName, rec.Code, rec.Body.String())
		}
		var dec PreToolUseDecision
		if jerr := json.NewDecoder(rec.Body).Decode(&dec); jerr != nil {
			t.Fatalf("decode PreToolUse decision: %v", jerr)
		}
		return dec
	}
	// image-generator stays the only subagent type allowed in act mode, so it keeps
	// exercising the conversationId resolution allow path below.
	callPreToolUse := func(convID string) PreToolUseDecision {
		t.Helper()
		return callPreToolUseType(convID, "image-generator")
	}
	if decParent := callPreToolUse("acp-shared-parent"); decParent.Decision != "allow" {
		t.Fatalf("PreToolUse(parent) = %+v, want allow", decParent)
	}
	if decChild := callPreToolUse("acp-shared-child"); decChild.Decision != "deny" {
		t.Fatalf("PreToolUse(child) = %+v, want deny (read_only subtask resolved via ResolveACPSessionID)", decChild)
	}
	// Non image-generator subagent types are denied even in act mode for interactive sessions.
	for _, typeName := range []string{"research", "self"} {
		if decDenied := callPreToolUseType("acp-shared-parent", typeName); decDenied.Decision != "deny" {
			t.Fatalf("PreToolUse(parent, %s) = %+v, want deny (non image-generator subagent denied in interactive session)", typeName, decDenied)
		}
	}

	parentMS, err := mgr.getSession(parentSID)
	if err != nil {
		t.Fatalf("getSession(parent): %v", err)
	}
	childMS, err := mgr.getSession(childSID)
	if err != nil {
		t.Fatalf("getSession(child): %v", err)
	}
	mgr.beginTurnTrace(parentMS, parentSID, 2)
	mgr.beginTurnTrace(childMS, childSID, 1)

	steerBody := bytes.NewBufferString(`{"conversationId":"acp-shared-child","texts":["focus child only"]}`)
	steerReq := httptest.NewRequest(http.MethodPost, SteerDrainedIPCPath, steerBody)
	steerReq.Header.Set("Content-Type", "application/json")
	steerReq.Header.Set("Authorization", "Bearer "+parentToken)
	steerReq.Header.Set("X-Ace-Session-ID", parentSID)
	steerRec := httptest.NewRecorder()
	mux.ServeHTTP(steerRec, steerReq)
	if steerRec.Code != http.StatusOK {
		t.Fatalf("SteerDrained(child) status = %d, body = %s", steerRec.Code, steerRec.Body.String())
	}

	parentSnap, ok := mgr.ActiveTurnSnapshot(parentSID)
	if !ok || parentSnap == nil {
		t.Fatal("expected parent active turn snapshot")
	}
	if len(parentSnap.Steps) != 0 {
		t.Fatalf("parent received child's steer steps: %+v, want 0 steps", parentSnap.Steps)
	}
	childSnap, ok := mgr.ActiveTurnSnapshot(childSID)
	if !ok || childSnap == nil {
		t.Fatal("expected child active turn snapshot")
	}
	if len(childSnap.Steps) != 1 || childSnap.Steps[0].Kind != "steer" || childSnap.Steps[0].Text != "focus child only" {
		t.Fatalf("childSnap.Steps = %+v, want 1 steer step 'focus child only'", childSnap.Steps)
	}
	childMS.steerMu.Lock()
	childAttemptSteers := append([]string(nil), childMS.attemptSteers...)
	childMS.steerMu.Unlock()
	if !reflect.DeepEqual(childAttemptSteers, []string{"focus child only"}) {
		t.Fatalf("child attemptSteers = %v, want [\"focus child only\"]", childAttemptSteers)
	}
}

func TestInterleavedTextStepCoalescingUTF16AndReset(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	mgr := NewWorkerManager(WithEventBus(bus), WithClock(fc))
	const sid = "s-interleaved-text-utf16"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sid, err)
	}

	// Verify UTF-16 code unit counts including surrogate pair 🎉 (2 UTF-16 code units).
	if got := utf16Len("🎉"); got != 2 {
		t.Fatalf("utf16Len(\"🎉\") = %d, want 2", got)
	}
	if got := utf16Len("First part."); got != 11 {
		t.Fatalf("utf16Len(\"First part.\") = %d, want 11", got)
	}
	if got := utf16Len("Second 🎉 part."); got != 15 {
		t.Fatalf("utf16Len(\"Second 🎉 part.\") = %d, want 15", got)
	}

	mgr.beginTurnTrace(ms, sid, 1)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "plan"})
	fc.Advance(50 * time.Millisecond)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "First "})
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "part."})
	mgr.handleDriverUpdate(sid, UpdateEvent{
		Kind:       "tool_call",
		ToolCallID: "tl-1",
		ToolName:   "ace_read",
		ToolKind:   "read",
		Status:     "completed",
	})
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "Second 🎉 part."})

	type textDeltaExpect struct {
		text       string
		stepID     string
		textOffset int
	}
	var gotTextDeltas []textDeltaExpect
drainTurn1:
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" || ev.SessionID != sid || ev.TurnSeq != 1 {
				t.Fatalf("unexpected bus event on turn 1: %+v", ev)
			}
			var dp StreamDeltaPayload
			if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
				t.Fatalf("unmarshal stream_delta payload %q: %v", ev.Payload, jerr)
			}
			if dp.DeltaKind == "text_delta" {
				if dp.Phase != "streaming" {
					t.Fatalf("text_delta phase = %q, want streaming", dp.Phase)
				}
				gotTextDeltas = append(gotTextDeltas, textDeltaExpect{
					text:       dp.Text,
					stepID:     dp.StepID,
					textOffset: dp.TextOffset,
				})
			}
		default:
			break drainTurn1
		}
	}
	wantTextDeltas := []textDeltaExpect{
		{text: "First ", stepID: "tx-1", textOffset: 0},
		{text: "part.", stepID: "tx-1", textOffset: 0},
		{text: "Second 🎉 part.", stepID: "tx-2", textOffset: 11},
	}
	if !reflect.DeepEqual(gotTextDeltas, wantTextDeltas) {
		t.Fatalf("emitted text_delta payloads = %+v, want %+v", gotTextDeltas, wantTextDeltas)
	}

	liveSnap, ok := mgr.ActiveTurnSnapshot(sid)
	if !ok || liveSnap == nil {
		t.Fatal("ActiveTurnSnapshot returned none during active turn")
	}
	wantSteps := []TurnStepTrace{
		{Kind: "thinking", ID: "th-1", Text: "plan", ThinkingMS: 50},
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 11},
		{Kind: "tool", ID: "tl-1"},
		{Kind: "text", ID: "tx-2", TextOffset: 11, TextLen: 15},
	}
	if liveSnap.Text != "First part.Second 🎉 part." {
		t.Fatalf("liveSnap.Text = %q, want %q", liveSnap.Text, "First part.Second 🎉 part.")
	}
	if !reflect.DeepEqual(liveSnap.Steps, wantSteps) {
		t.Fatalf("liveSnap.Steps = %+v, want %+v", liveSnap.Steps, wantSteps)
	}

	trace1 := mgr.finalizeTurnTrace(ms, "First part.Second 🎉 part.", nil)
	if trace1 == nil {
		t.Fatal("finalizeTurnTrace(turn 1) returned nil")
	}
	if trace1.Text != "First part.Second 🎉 part." {
		t.Fatalf("trace1.Text = %q, want %q", trace1.Text, "First part.Second 🎉 part.")
	}
	if !reflect.DeepEqual(trace1.Steps, wantSteps) {
		t.Fatalf("trace1.Steps = %+v, want %+v", trace1.Steps, wantSteps)
	}

	// Verify reset() clears textStepSeq back to 0 so the next attempt starts again at tx-1.
	mgr.beginTurnTrace(ms, sid, 2)
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "Before "})
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "tool_call", ToolCallID: "tl-pre", ToolName: "ace_read", Status: "completed"})
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "reset."})
drainPreReset:
	for {
		select {
		case <-sub.C():
		default:
			break drainPreReset
		}
	}

	ms.mu.Lock()
	preResetSeq := ms.activeTurn.textStepSeq
	ms.mu.Unlock()
	if preResetSeq != 2 {
		t.Fatalf("pre-reset textStepSeq = %d, want 2", preResetSeq)
	}

	mgr.resetTurnTrace(ms, sid)

	ms.mu.Lock()
	postResetSeq := ms.activeTurn.textStepSeq
	postResetSteps := len(ms.activeTurn.steps)
	ms.mu.Unlock()
	if postResetSeq != 0 || postResetSteps != 0 {
		t.Fatalf("after reset(): textStepSeq=%d len(steps)=%d, want 0 and 0", postResetSeq, postResetSteps)
	}

	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "Fresh start"})

	var postResetKinds []string
	var postResetDeltas []textDeltaExpect
drainPostReset:
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" || ev.SessionID != sid || ev.TurnSeq != 2 {
				t.Fatalf("unexpected bus event after reset: %+v", ev)
			}
			var dp StreamDeltaPayload
			if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
				t.Fatalf("unmarshal post-reset stream_delta %q: %v", ev.Payload, jerr)
			}
			postResetKinds = append(postResetKinds, dp.DeltaKind)
			if dp.DeltaKind == "text_delta" {
				postResetDeltas = append(postResetDeltas, textDeltaExpect{
					text:       dp.Text,
					stepID:     dp.StepID,
					textOffset: dp.TextOffset,
				})
			}
		default:
			break drainPostReset
		}
	}
	if !reflect.DeepEqual(postResetKinds, []string{"turn_reset", "text_delta"}) {
		t.Fatalf("post-reset delta kinds = %v, want [turn_reset text_delta]", postResetKinds)
	}
	wantPostResetDeltas := []textDeltaExpect{
		{text: "Fresh start", stepID: "tx-1", textOffset: 0},
	}
	if !reflect.DeepEqual(postResetDeltas, wantPostResetDeltas) {
		t.Fatalf("post-reset text_delta payloads = %+v, want %+v", postResetDeltas, wantPostResetDeltas)
	}

	trace2 := mgr.finalizeTurnTrace(ms, "Fresh start", nil)
	if trace2 == nil {
		t.Fatal("finalizeTurnTrace(turn 2) returned nil")
	}
	wantResetSteps := []TurnStepTrace{
		{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: 11},
	}
	if !reflect.DeepEqual(trace2.Steps, wantResetSteps) {
		t.Fatalf("trace2.Steps after reset = %+v, want %+v", trace2.Steps, wantResetSteps)
	}
}

type healthFakeDriver struct {
	mu             sync.Mutex
	clock          config.Clock
	lastUsed       time.Time
	alive          atomic.Bool
	cfgOnExit      func()
	sessionOnExit  func()
	acpSID         string
	newCalls       int
	loadCalls      int
	lastNewParams  DriverSessionParams
	lastLoadParams DriverSessionParams
	promptCalls    int
	closeCalls     int
	promptErr      error
	promptResult   SessionPromptResult
}

var _ driverHealthChecker = (*healthFakeDriver)(nil)

func newHealthFakeDriver(clock config.Clock, cfg SessionConfig, sid string) *healthFakeDriver {
	d := &healthFakeDriver{
		clock:        clock,
		cfgOnExit:    cfg.Callbacks.OnExit,
		acpSID:       sid,
		promptResult: SessionPromptResult{Text: "ok", StopReason: "end_turn"},
	}
	if clock != nil {
		d.lastUsed = clock.Now()
	}
	d.alive.Store(true)
	return d
}

func (d *healthFakeDriver) PID() int    { return 0 }
func (d *healthFakeDriver) Alive() bool { return d.alive.Load() }
func (d *healthFakeDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *healthFakeDriver) Touch() {
	d.mu.Lock()
	if d.clock != nil {
		d.lastUsed = d.clock.Now()
	}
	d.mu.Unlock()
}
func (d *healthFakeDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.newCalls++
	d.lastNewParams = p
	d.sessionOnExit = p.Callbacks.OnExit
	sid := d.acpSID
	d.mu.Unlock()
	return sid, nil
}
func (d *healthFakeDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.loadCalls++
	d.lastLoadParams = p
	d.sessionOnExit = p.Callbacks.OnExit
	d.mu.Unlock()
	return p.ProviderSessionID, nil
}
func (d *healthFakeDriver) ForkSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *healthFakeDriver) Prompt(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	d.promptCalls++
	if d.clock != nil {
		d.lastUsed = d.clock.Now()
	}
	res := d.promptResult
	err := d.promptErr
	d.mu.Unlock()
	return res, err
}
func (d *healthFakeDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *healthFakeDriver) CancelSession(_ string) error                       { return nil }
func (d *healthFakeDriver) Close() {
	d.alive.Store(false)
	d.mu.Lock()
	d.closeCalls++
	d.mu.Unlock()
}
func (d *healthFakeDriver) fireOnExit() {
	d.mu.Lock()
	fn := d.sessionOnExit
	if fn == nil {
		fn = d.cfgOnExit
	}
	d.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func drainWorkersUpdatedPayloads(t *testing.T, sub *notify.Subscription) []string {
	t.Helper()
	var payloads []string
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind == "stream_delta" {
				continue
			}
			if ev.Kind != "workers_updated" {
				t.Fatalf("unexpected non-workers_updated event on bus: %+v", ev)
			}
			if ev.Seq != 0 || ev.Layer != 1 {
				t.Fatalf("workers_updated metadata = (seq=%d, layer=%d), want (0, 1)", ev.Seq, ev.Layer)
			}
			var decoded struct {
				Warm    *int `json:"warm"`
				MaxWarm *int `json:"max_warm"`
			}
			if err := json.Unmarshal([]byte(ev.Payload), &decoded); err != nil {
				t.Fatalf("unmarshal workers_updated payload %q: %v", ev.Payload, err)
			}
			if decoded.Warm == nil || decoded.MaxWarm == nil {
				t.Fatalf("workers_updated payload %q missing warm/max_warm fields", ev.Payload)
			}
			wantSummary := fmt.Sprintf("Warm workers: %d/%d", *decoded.Warm, *decoded.MaxWarm)
			if ev.Summary != wantSummary {
				t.Fatalf("workers_updated summary = %q, want %q", ev.Summary, wantSummary)
			}
			payloads = append(payloads, ev.Payload)
		default:
			return payloads
		}
	}
}

func TestActiveWarmWorkersHealthAndOnExitDetach(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	var spawnedMu sync.Mutex
	var spawned []*healthFakeDriver
	mgr := NewWorkerManager(
		WithEventBus(bus),
		WithClock(fc),
		WithManagerLimits(4, 5*time.Minute, 30*time.Second, time.Second, time.Second),
		WithDriverFactory("stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			spawnedMu.Lock()
			idx := len(spawned) + 1
			d := newHealthFakeDriver(fc, cfg, fmt.Sprintf("health-acp-%d", idx))
			spawned = append(spawned, d)
			spawnedMu.Unlock()
			return d, nil
		}),
	)

	var origExitCalls atomic.Int32
	const sid = "s-health-onexit"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Callbacks: WorkerCallbacks{
			OnExit: func() {
				origExitCalls.Add(1)
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "turn 1"}); err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	spawnedMu.Lock()
	if len(spawned) != 1 {
		spawnedMu.Unlock()
		t.Fatalf("spawned driver count = %d, want 1", len(spawned))
	}
	drv1 := spawned[0]
	spawnedMu.Unlock()

	drv1.mu.Lock()
	hasCfgExit := drv1.cfgOnExit != nil
	hasSessExit := drv1.sessionOnExit != nil
	drv1.mu.Unlock()
	if !hasCfgExit || !hasSessExit {
		t.Fatalf("OnExit capture: cfgOnExit=%v sessionOnExit=%v, want both non-nil", hasCfgExit, hasSessExit)
	}

	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers() with live driver = %d, want 1", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":1}`}) {
		t.Fatalf("workers_updated after turn 1 = %v, want [{\"max_warm\":4,\"warm\":1}]", got)
	}

	// Alive() == false immediately excludes the driver from ActiveWarmWorkers().
	drv1.alive.Store(false)
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers() after Alive()=false = %d, want 0", got)
	}
	drv1.alive.Store(true)
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers() after Alive()=true = %d, want 1", got)
	}

	// Firing OnExit on an idle worker detaches the dead driver, drops ActiveWarmWorkers() to 0,
	// and publishes workers_updated with warm=0.
	drv1.alive.Store(false)
	drv1.fireOnExit()

	if got := origExitCalls.Load(); got != 1 {
		t.Fatalf("origExitCalls = %d, want 1", got)
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers() after OnExit = %d, want 0", got)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sid, err)
	}
	ms.mu.Lock()
	detachedDrv := ms.driver
	detachedACPSID := ms.acpSessionID
	ms.mu.Unlock()
	if detachedDrv != nil || detachedACPSID != "" {
		t.Fatalf("session state after OnExit = (driver=%v, acpSID=%q), want (nil, \"\")", detachedDrv, detachedACPSID)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":0}`}) {
		t.Fatalf("workers_updated after OnExit = %v, want [{\"max_warm\":4,\"warm\":0}]", got)
	}

	// Firing OnExit a second time on an already-detached driver must NOT emit a duplicate workers_updated event.
	drv1.fireOnExit()
	if got := origExitCalls.Load(); got != 2 {
		t.Fatalf("origExitCalls after second OnExit = %d, want 2", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("second OnExit on detached driver emitted duplicate workers_updated: %v, want none", got)
	}

	// Verify ensureDriver detaches a dead cached driver (Alive()==false without OnExit) and spawns a fresh driver.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "turn 2"}); err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	spawnedMu.Lock()
	if len(spawned) != 2 {
		spawnedMu.Unlock()
		t.Fatalf("spawned count after turn 2 = %d, want 2", len(spawned))
	}
	drv2 := spawned[1]
	spawnedMu.Unlock()
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":1}`}) {
		t.Fatalf("workers_updated after turn 2 = %v, want [{\"max_warm\":4,\"warm\":1}]", got)
	}

	// Mark drv2 dead without invoking OnExit; drv2 remains attached until ensureDriver inspects Alive().
	drv2.alive.Store(false)
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers() with dead cached drv2 = %d, want 0", got)
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 3, UserPrompt: "turn 3"}); err != nil {
		t.Fatalf("RunTurn 3 after dead cached driver: %v", err)
	}
	spawnedMu.Lock()
	if len(spawned) != 3 {
		spawnedMu.Unlock()
		t.Fatalf("spawned count after turn 3 = %d, want 3", len(spawned))
	}
	drv3 := spawned[2]
	spawnedMu.Unlock()

	drv2.mu.Lock()
	drv2Closed := drv2.closeCalls
	drv2Prompts := drv2.promptCalls
	drv2.mu.Unlock()
	drv3.mu.Lock()
	drv3Prompts := drv3.promptCalls
	drv3.mu.Unlock()
	if drv2Closed != 1 || drv2Prompts != 1 {
		t.Fatalf("dead drv2 state = (closeCalls=%d, promptCalls=%d), want (1, 1)", drv2Closed, drv2Prompts)
	}
	if drv3Prompts != 1 {
		t.Fatalf("fresh drv3 promptCalls = %d, want 1", drv3Prompts)
	}
	ms.mu.Lock()
	curDrv := ms.driver
	ms.mu.Unlock()
	if curDrv != drv3 || mgr.ActiveWarmWorkers() != 1 {
		t.Fatalf("after dead-driver replacement: curDrv==drv3 is %v, ActiveWarmWorkers=%d, want true and 1", curDrv == drv3, mgr.ActiveWarmWorkers())
	}
	wantReplaceEvents := []string{
		`{"max_warm":4,"warm":0}`,
		`{"max_warm":4,"warm":1}`,
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, wantReplaceEvents) {
		t.Fatalf("workers_updated on dead-driver replacement = %v, want %v", got, wantReplaceEvents)
	}
}

func TestWorkersUpdatedBroadcastsOnLifecycleTransitions(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(128)
	sub := bus.Subscribe(128)
	defer sub.Close()

	const idleTTL = 60 * time.Second
	var drvSeq atomic.Int32
	var errDrvMu sync.Mutex
	var errDrv *healthFakeDriver

	mgr := NewWorkerManager(
		WithEventBus(bus),
		WithClock(fc),
		WithManagerLimits(3, idleTTL, 30*time.Second, time.Second, time.Second),
		WithDriverFactory("stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			n := drvSeq.Add(1)
			d := newHealthFakeDriver(fc, cfg, fmt.Sprintf("life-acp-%d", n))
			if cfg.SessionID == "s-life-err" {
				d.promptErr = errors.New("fatal non-retryable driver failure")
				errDrvMu.Lock()
				errDrv = d
				errDrvMu.Unlock()
			}
			return d, nil
		}),
	)

	reg := func(sid string) {
		t.Helper()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub"},
			ModelID:      "m1",
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
	}
	for _, sid := range []string{"s-life-1", "s-life-2", "s-life-3", "s-life-err"} {
		reg(sid)
	}

	// 1. ensureDriver broadcasts on each new warm worker spawn.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-1", TurnSeq: 1, UserPrompt: "w1"}); err != nil {
		t.Fatalf("RunTurn(s-life-1): %v", err)
	}
	fc.Advance(5 * time.Second)
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-2", TurnSeq: 1, UserPrompt: "w2"}); err != nil {
		t.Fatalf("RunTurn(s-life-2): %v", err)
	}
	fc.Advance(5 * time.Second)
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-3", TurnSeq: 1, UserPrompt: "w3"}); err != nil {
		t.Fatalf("RunTurn(s-life-3): %v", err)
	}
	wantSpawn := []string{
		`{"max_warm":3,"warm":1}`,
		`{"max_warm":3,"warm":2}`,
		`{"max_warm":3,"warm":3}`,
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, wantSpawn) {
		t.Fatalf("ensureDriver workers_updated = %v, want %v", got, wantSpawn)
	}

	// 2. SetMaxWarmWorkers lowering cap below active warm count evicts 1 idle worker and emits workers_updated
	// with the updated warm and max_warm counts.
	mgr.SetMaxWarmWorkers(2)
	if got := mgr.ActiveWarmWorkers(); got != 2 {
		t.Fatalf("ActiveWarmWorkers after SetMaxWarmWorkers(2) = %d, want 2", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":2,"warm":2}`}) {
		t.Fatalf("SetMaxWarmWorkers(2) workers_updated = %v, want [{\"max_warm\":2,\"warm\":2}]", got)
	}

	// Increasing or changing SetMaxWarmWorkers without evicting any worker must NOT emit a redundant
	// workers_updated event (letting settings_updated carry the cap change).
	mgr.SetMaxWarmWorkers(4)
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("increasing SetMaxWarmWorkers(4) without eviction emitted redundant workers_updated: %v", got)
	}
	mgr.SetMaxWarmWorkers(3)
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("changing SetMaxWarmWorkers(3) without eviction emitted redundant workers_updated: %v", got)
	}
	mgr.SetMaxWarmWorkers(4)
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("increasing SetMaxWarmWorkers(4) without eviction emitted redundant workers_updated: %v", got)
	}
	mgr.SetMaxWarmWorkers(4)
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("no-op SetMaxWarmWorkers(4) emitted unexpected workers_updated: %v", got)
	}
	mgr.mu.Lock()
	gotMaxWarm := mgr.maxWarm
	mgr.mu.Unlock()
	if gotMaxWarm != 4 || mgr.ActiveWarmWorkers() != 2 {
		t.Fatalf("after non-evicting cap changes: maxWarm=%d warm=%d, want 4 and 2", gotMaxWarm, mgr.ActiveWarmWorkers())
	}

	// Direct evictLRUWithReserve evicting 1 idle worker broadcasts exact remaining warm count.
	if evicted := mgr.evictLRUWithReserve("", 3); evicted != 1 {
		t.Fatalf("evictLRUWithReserve(\"\", 3) evicted = %d, want 1", evicted)
	}
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers after evictLRUWithReserve = %d, want 1", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":1}`}) {
		t.Fatalf("evictLRUWithReserve workers_updated = %v, want [{\"max_warm\":4,\"warm\":1}]", got)
	}

	// 3. ReapIdle does not broadcast before idleTTL and broadcasts when reaping expired workers.
	fc.Advance(30 * time.Second)
	if reaped := mgr.ReapIdle(); reaped != 0 {
		t.Fatalf("ReapIdle before TTL reaped = %d, want 0", reaped)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("ReapIdle before TTL emitted unexpected workers_updated: %v", got)
	}
	fc.Advance(35 * time.Second)
	if reaped := mgr.ReapIdle(); reaped != 1 {
		t.Fatalf("ReapIdle past TTL reaped = %d, want 1", reaped)
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers after ReapIdle = %d, want 0", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":0}`}) {
		t.Fatalf("ReapIdle workers_updated = %v, want [{\"max_warm\":4,\"warm\":0}]", got)
	}

	// 4. StopSession broadcasts warm drop once and stays silent when already stopped.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-1", TurnSeq: 2, UserPrompt: "warm for stop"}); err != nil {
		t.Fatalf("RunTurn(s-life-1 turn 2): %v", err)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":1}`}) {
		t.Fatalf("pre-StopSession workers_updated = %v, want [{\"max_warm\":4,\"warm\":1}]", got)
	}
	if err := mgr.StopSession(ctx, "s-life-1"); err != nil {
		t.Fatalf("StopSession(s-life-1): %v", err)
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers after StopSession = %d, want 0", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":0}`}) {
		t.Fatalf("StopSession workers_updated = %v, want [{\"max_warm\":4,\"warm\":0}]", got)
	}
	if err := mgr.StopSession(ctx, "s-life-1"); err != nil {
		t.Fatalf("repeat StopSession(s-life-1): %v", err)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("repeat StopSession on detached session emitted unexpected workers_updated: %v", got)
	}

	// 5. StopAll broadcasts a single warm=0 update when closing multiple warm drivers and none when empty.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-1", TurnSeq: 3, UserPrompt: "stopall-1"}); err != nil {
		t.Fatalf("RunTurn(s-life-1 turn 3): %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-2", TurnSeq: 2, UserPrompt: "stopall-2"}); err != nil {
		t.Fatalf("RunTurn(s-life-2 turn 2): %v", err)
	}
	wantPreStopAll := []string{
		`{"max_warm":4,"warm":1}`,
		`{"max_warm":4,"warm":2}`,
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, wantPreStopAll) {
		t.Fatalf("pre-StopAll workers_updated = %v, want %v", got, wantPreStopAll)
	}
	mgr.StopAll(ctx)
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers after StopAll = %d, want 0", got)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, []string{`{"max_warm":4,"warm":0}`}) {
		t.Fatalf("StopAll workers_updated = %v, want [{\"max_warm\":4,\"warm\":0}]", got)
	}
	mgr.StopAll(ctx)
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("repeat StopAll with 0 warm drivers emitted unexpected workers_updated: %v", got)
	}

	// 6. detachOrCancelDriver broadcasts warm=0 on fatal turn failure and stays silent if called again.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-life-err", TurnSeq: 1, UserPrompt: "trigger detach"}); err == nil {
		t.Fatal("RunTurn(s-life-err) succeeded unexpectedly, want non-retryable failure")
	}
	wantDetach := []string{
		`{"max_warm":4,"warm":1}`,
		`{"max_warm":4,"warm":0}`,
	}
	if got := drainWorkersUpdatedPayloads(t, sub); !reflect.DeepEqual(got, wantDetach) {
		t.Fatalf("detachOrCancelDriver workers_updated = %v, want %v", got, wantDetach)
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers after detachOrCancelDriver = %d, want 0", got)
	}
	errDrvMu.Lock()
	dErr := errDrv
	errDrvMu.Unlock()
	if dErr == nil {
		t.Fatal("expected error driver to be spawned")
	}
	dErr.mu.Lock()
	errCloseCalls := dErr.closeCalls
	errDrvSID := dErr.acpSID
	dErr.mu.Unlock()
	if errCloseCalls != 1 {
		t.Fatalf("error driver closeCalls = %d, want 1", errCloseCalls)
	}
	msErr, err := mgr.getSession("s-life-err")
	if err != nil {
		t.Fatalf("getSession(s-life-err): %v", err)
	}
	if derr := mgr.detachOrCancelDriver(msErr, dErr, errDrvSID); derr != nil {
		t.Fatalf("second detachOrCancelDriver: %v", derr)
	}
	if got := drainWorkersUpdatedPayloads(t, sub); len(got) != 0 {
		t.Fatalf("second detachOrCancelDriver emitted duplicate workers_updated: %v", got)
	}
}

type ipcActivityTrackingDriver struct {
	stubInlineDriver
	lastAct time.Time
}

func (d *ipcActivityTrackingDriver) NotifyActivity() {
	d.mu.Lock()
	d.notifyCount++
	if d.clock != nil {
		d.lastAct = d.clock.Now()
	}
	d.mu.Unlock()
}

func (d *ipcActivityTrackingDriver) snapshotActivity() (lastAct, lastUsed time.Time, touchCount, notifyCount int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastAct, d.lastUsed, d.touchCount, d.notifyCount
}

func TestIPCAuthBeforeActivityKeepaliveAndOversizedBody413(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)
	store, bs := openACPStore(t, base, fc)
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker, mcp.WithClock(fc))

	const sid = "s-ipc-auth-413"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}

	drv := &ipcActivityTrackingDriver{
		stubInlineDriver: stubInlineDriver{
			promptResult: SessionPromptResult{Text: "warmed", StopReason: "end_turn"},
			clock:        fc,
		},
	}
	bus := notify.NewEventBus(4)
	mwWarn := &funcMiddleware{
		id: "warn-mw",
		prePrompt: func(mctxGo context.Context, mctx MiddlewareContext, p string) (string, error) {
			emitMiddlewareWarning(mctxGo, "warn-mw", "pre_prompt", mctx, errors.New("synthetic middleware warning"))
			return p, nil
		},
	}
	mwChain := NewMiddlewareChain(mwWarn)
	prof := defaultProfile()
	prof.WorkflowPolicy.Middleware = []string{"warn-mw"}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithMiddlewareChain(mwChain),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		IPCToken:     token,
		Mode:         "act",
		PolicyContext: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: worktree,
			Mode:         "act",
		},
		RuntimeDir: runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	// Verify middleware warning uses PublishEphemeral (does not evict a >=75% full subscriber,
	// while still delivering to a subscriber below 75% occupancy).
	fullSub := bus.Subscribe(4)
	defer fullSub.Close()
	for i := 0; i < 4; i++ {
		bus.Publish(notify.Event{SessionID: sid, Kind: "filler", Summary: "fill"})
	}
	emptySub := bus.Subscribe(4)
	defer emptySub.Close()
	if _, err := mwChain.RunPrePrompt(ctx, prof.WorkflowPolicy.Middleware, MiddlewareContext{SessionID: sid, TurnSeq: 1}, "check"); err != nil {
		t.Fatalf("RunPrePrompt(warn-mw): %v", err)
	}
	if fullSub.Evicted() || bus.EvictedCount() != 0 {
		t.Fatalf("middleware warning evicted full subscriber: evicted=%v count=%d", fullSub.Evicted(), bus.EvictedCount())
	}
	select {
	case ev := <-emptySub.C():
		if ev.Kind != "warning" || !strings.Contains(ev.Summary, "warn-mw") {
			t.Fatalf("unexpected middleware warning event: %+v", ev)
		}
	default:
		t.Fatal("expected empty subscriber to receive ephemeral middleware warning")
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm"}); err != nil {
		t.Fatalf("RunTurn(warm): %v", err)
	}

	// Pin baseline lastAct at t0, then advance FakeClock to t1.
	mgr.TouchSession(sid)
	baseAct, baseUsed, baseTouch, baseNotify := drv.snapshotActivity()
	if !baseAct.Equal(t0) || !baseUsed.Equal(t0) {
		t.Fatalf("baseline activity = (lastAct=%v, lastUsed=%v), want %v", baseAct, baseUsed, t0)
	}

	t1 := t0.Add(45 * time.Second)
	fc.Advance(45 * time.Second)

	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)

	decodeErrCode := func(t *testing.T, body []byte) string {
		t.Helper()
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("decode error envelope %q: %v", string(body), err)
		}
		return env.Error.Code
	}

	assertUnchangedActivity := func(t *testing.T, label string) {
		t.Helper()
		gotAct, gotUsed, gotTouch, gotNotify := drv.snapshotActivity()
		if !gotAct.Equal(baseAct) || !gotUsed.Equal(baseUsed) || gotTouch != baseTouch || gotNotify != baseNotify {
			t.Fatalf("%s advanced session activity: got (lastAct=%v, lastUsed=%v, touch=%d, notify=%d), want (%v, %v, %d, %d)",
				label, gotAct, gotUsed, gotTouch, gotNotify, baseAct, baseUsed, baseTouch, baseNotify)
		}
	}

	// (a) Invalid or missing Bearer token to /internal/ipc/mcp and /internal/ipc/pre-tool-use
	// returns 401/403 and does NOT advance session lastAct.
	authCases := []struct {
		name, target, body, authHeader, wantCode string
		wantStatus                               int
	}{
		{"mcp_missing_bearer", "/internal/ipc/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "", "unauthorized", http.StatusUnauthorized},
		{"mcp_invalid_bearer", "/internal/ipc/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Bearer wrong-token", "forbidden", http.StatusForbidden},
		{"pre_tool_use_missing_bearer", PreToolUseIPCPath, `{"tool_name":"ace_read"}`, "", "unauthorized", http.StatusUnauthorized},
		{"pre_tool_use_invalid_bearer", PreToolUseIPCPath, `{"tool_name":"ace_read"}`, "Bearer wrong-token", "forbidden", http.StatusForbidden},
	}
	for _, tc := range authCases {
		req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ace-Session-ID", sid)
		if tc.authHeader != "" {
			req.Header.Set("Authorization", tc.authHeader)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus || decodeErrCode(t, rec.Body.Bytes()) != tc.wantCode {
			t.Fatalf("%s got status=%d body=%s, want %d/%s", tc.name, rec.Code, rec.Body.String(), tc.wantStatus, tc.wantCode)
		}
		assertUnchangedActivity(t, tc.name)
	}

	// (b) Conflicting X-Ace-Session-ID header + ?session= / ?session_id= query returns 403
	// and does NOT advance lastAct (even with a valid Bearer token for sid).
	conflictCases := []struct{ name, target, body string }{
		{"mcp_conflict_session", "/internal/ipc/mcp?session=other-session", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{"mcp_conflict_session_id", "/internal/ipc/mcp?session_id=other-session", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{"pre_tool_use_conflict_session", PreToolUseIPCPath + "?session=other-session", `{"tool_name":"ace_read"}`},
	}
	for _, tc := range conflictCases {
		req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ace-Session-ID", sid)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || decodeErrCode(t, rec.Body.Bytes()) != "forbidden" {
			t.Fatalf("%s got status=%d body=%s, want 403/forbidden", tc.name, rec.Code, rec.Body.String())
		}
		assertUnchangedActivity(t, tc.name)
	}

	// Verify ExtractIPCSessionID handles matching and query-vs-query conflicting identifiers.
	reqMatch := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp?session="+sid+"&session_id="+sid, nil)
	reqMatch.Header.Set("X-Ace-Session-ID", " "+sid+" ")
	if gotSID, conflict := mcp.ExtractIPCSessionID(reqMatch); conflict || gotSID != sid {
		t.Fatalf("ExtractIPCSessionID(matching) = (%q, %v), want (%q, false)", gotSID, conflict, sid)
	}
	reqQConflict := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp?session=s1&session_id=s2", nil)
	if gotSID, conflict := mcp.ExtractIPCSessionID(reqQConflict); !conflict || gotSID != "" {
		t.Fatalf("ExtractIPCSessionID(query conflict) = (%q, %v), want (\"\", true)", gotSID, conflict)
	}

	// (c) Authenticated /internal/ipc/mcp request exceeding mcp.MaxIPCBodyBytes returns HTTP 413
	// deterministically and invokes downstream MCP handler 0 times (0 side effects).
	oversizedPrefix := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ace_edit","arguments":{"path":"evil.txt","old_text":"","new_text":"`
	oversizedSuffix := `"}}}`
	padLen := mcp.MaxIPCBodyBytes - len(oversizedPrefix) - len(oversizedSuffix) + 1
	oversizedPayload := oversizedPrefix + strings.Repeat("a", padLen) + oversizedSuffix

	var downstreamCalls atomic.Int64
	wrapped := wrapMCPActivityKeepalive(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}), mcpSrv, mgr)
	overReq := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", strings.NewReader(oversizedPayload))
	overReq.Header.Set("Content-Type", "application/json")
	overReq.Header.Set("X-Ace-Session-ID", sid)
	overReq.Header.Set("Authorization", "Bearer "+token)
	overRec := httptest.NewRecorder()
	wrapped.ServeHTTP(overRec, overReq)
	if overRec.Code != http.StatusRequestEntityTooLarge || decodeErrCode(t, overRec.Body.Bytes()) != "request_too_large" {
		t.Fatalf("oversized wrapped MCP got status=%d body=%s, want 413/request_too_large", overRec.Code, overRec.Body.String())
	}
	if downstreamCalls.Load() != 0 {
		t.Fatalf("oversized wrapped MCP invoked downstream handler %d times, want 0", downstreamCalls.Load())
	}
	assertUnchangedActivity(t, "oversized_wrapped_mcp")

	// Also verify mcpSrv.NewIPCHandler() directly returns 413 on *http.MaxBytesError (not 400).
	directReq := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", strings.NewReader(oversizedPayload))
	directReq.Header.Set("Content-Type", "application/json")
	directReq.Header.Set("X-Ace-Session-ID", sid)
	directReq.Header.Set("Authorization", "Bearer "+token)
	directRec := httptest.NewRecorder()
	mcpSrv.NewIPCHandler().ServeHTTP(directRec, directReq)
	if directRec.Code != http.StatusRequestEntityTooLarge || decodeErrCode(t, directRec.Body.Bytes()) != "request_too_large" {
		t.Fatalf("oversized direct handleIPCMCP got status=%d body=%s, want 413/request_too_large", directRec.Code, directRec.Body.String())
	}
	if _, statErr := os.Stat(filepath.Join(worktree, "evil.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("oversized ace_edit created evil.txt side effect (statErr=%v)", statErr)
	}

	// Positive control: valid authenticated request at t1 succeeds and DOES advance lastAct to t1.
	okReq := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("X-Ace-Session-ID", sid)
	okReq.Header.Set("Authorization", "Bearer "+token)
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid ping status = %d, want 200 (body=%s)", okRec.Code, okRec.Body.String())
	}
	gotAct, gotUsed, gotTouch, gotNotify := drv.snapshotActivity()
	if !gotAct.Equal(t1) || !gotUsed.Equal(t1) || gotTouch <= baseTouch || gotNotify <= baseNotify {
		t.Fatalf("valid authenticated ping did not advance activity: got (lastAct=%v, lastUsed=%v, touch=%d, notify=%d), want %v",
			gotAct, gotUsed, gotTouch, gotNotify, t1)
	}
}

// P1-1: Mid-turn hook steer between "word1" and "word2" followed by a post-turn safety-net steer
// follow-up streaming "word3" preserves BOTH "\n\n" separators, maintains exact UTF-16 TextOffset/TextLen
// across tx-1/st-1/tx-2/st-2/tx-3, and emits a safety-net separator text_delta with a non-empty StepID
// that does not collide with the follow-up "word3" StepID.
func TestP1_1MidTurnHookSteerAndSafetyNetFollowUpSeparatorsAndStepIDs(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")

	type textDeltaExpect struct {
		text       string
		stepID     string
		textOffset int
	}

	drainTextDeltas := func(t *testing.T, sub *notify.Subscription) []textDeltaExpect {
		t.Helper()
		var got []textDeltaExpect
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind != "stream_delta" {
					continue
				}
				var dp StreamDeltaPayload
				if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
					t.Fatalf("unmarshal stream_delta %q: %v", ev.Payload, jerr)
				}
				if dp.DeltaKind == "text_delta" {
					got = append(got, textDeltaExpect{
						text:       dp.Text,
						stepID:     dp.StepID,
						textOffset: dp.TextOffset,
					})
				}
			default:
				return got
			}
		}
	}

	t.Run("hook_steer_between_word1_word2_then_safety_net_word3", func(t *testing.T) {
		bus := notify.NewEventBus(64)
		sub := bus.Subscribe(64)
		defer sub.Close()

		const sid = "s-p1-1-word123"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var mgr *WorkerManager
		var drv *funcDriver
		var followPrompt string
		drv = &funcDriver{
			clock: fc,
			onPrompt: func(pctx context.Context, acpSID string, blocks []PromptContentBlock, call int) (SessionPromptResult, error) {
				switch call {
				case 1:
					drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "word1"})
					mgr.RecordMidTurnSteer(sid, "hook steer")
					mgr.RecordSteerDrained(sid, "hook steer")
					drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "word2"})
					if err := EnqueueSteer(pctx, steerDir, acpSID, "safety-net steer"); err != nil {
						return SessionPromptResult{}, err
					}
					return SessionPromptResult{Text: "word1word2", StopReason: "end_turn"}, nil
				case 2:
					if len(blocks) > 0 {
						followPrompt = blocks[0].Text
					}
					drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "word3"})
					return SessionPromptResult{Text: "word3", StopReason: "end_turn"}, nil
				default:
					return SessionPromptResult{}, fmt.Errorf("unexpected prompt call %d", call)
				}
			},
		}

		mgr = NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithEventBus(bus),
			WithClock(fc),
			WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
			ModelID:      "m1",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			SteerDir:     steerDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "start"})
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		drv.mu.Lock()
		calls := drv.promptCalls
		drv.mu.Unlock()
		if calls != 2 {
			t.Fatalf("promptCalls = %d, want 2", calls)
		}
		if followPrompt != "[User mid-turn steer]: safety-net steer" {
			t.Fatalf("follow-up prompt = %q, want %q", followPrompt, "[User mid-turn steer]: safety-net steer")
		}

		const wantText = "word1\n\nword2\n\nword3"
		if res.AssistantText != wantText {
			t.Fatalf("res.AssistantText = %q, want %q", res.AssistantText, wantText)
		}
		if res.Trace == nil || res.Trace.Text != wantText {
			t.Fatalf("res.Trace = %+v, want Text=%q", res.Trace, wantText)
		}

		wantSteps := []TurnStepTrace{
			{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: utf16Len("word1")},
			{Kind: "steer", ID: "st-1", Text: "hook steer", TextOffset: utf16Len("word1")},
			{Kind: "text", ID: "tx-2", TextOffset: utf16Len("word1"), TextLen: utf16Len("\n\nword2\n\n")},
			{Kind: "steer", ID: "st-2", Text: "safety-net steer", TextOffset: utf16Len("word1\n\nword2\n\n")},
			{Kind: "text", ID: "tx-3", TextOffset: utf16Len("word1\n\nword2\n\n"), TextLen: utf16Len("word3")},
		}
		if !reflect.DeepEqual(res.Trace.Steps, wantSteps) {
			t.Fatalf("res.Trace.Steps = %+v, want %+v", res.Trace.Steps, wantSteps)
		}

		gotTextDeltas := drainTextDeltas(t, sub)
		wantTextDeltas := []textDeltaExpect{
			{text: "word1", stepID: "tx-1", textOffset: 0},
			{text: "\n\nword2", stepID: "tx-2", textOffset: utf16Len("word1")},
			{text: "\n\n", stepID: "tx-2", textOffset: utf16Len("word1")},
			{text: "word3", stepID: "tx-3", textOffset: utf16Len("word1\n\nword2\n\n")},
		}
		if !reflect.DeepEqual(gotTextDeltas, wantTextDeltas) {
			t.Fatalf("emitted text_delta payloads = %+v, want %+v", gotTextDeltas, wantTextDeltas)
		}
		sepDelta := gotTextDeltas[2]
		word3Delta := gotTextDeltas[3]
		if sepDelta.text != "\n\n" || sepDelta.stepID == "" {
			t.Fatalf("safety-net separator text_delta = %+v, want non-empty StepID", sepDelta)
		}
		if word3Delta.text != "word3" || word3Delta.stepID == "" {
			t.Fatalf("follow-up word3 text_delta = %+v, want non-empty StepID", word3Delta)
		}
		if sepDelta.stepID == word3Delta.stepID {
			t.Fatalf("safety-net separator StepID %q must not collide with follow-up word3 StepID %q", sepDelta.stepID, word3Delta.stepID)
		}

		qPath, _ := steerPaths(steerDir, res.ACPSessionID)
		if _, serr := os.Stat(qPath); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("safety-net .queue %s was not removed (stat err=%v)", qPath, serr)
		}
	})

	t.Run("tool_before_safety_net_separator_allocates_distinct_step_id_with_utf16_offsets", func(t *testing.T) {
		bus := notify.NewEventBus(64)
		sub := bus.Subscribe(64)
		defer sub.Close()

		const sid = "s-p1-1-tool-sep"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var drv *funcDriver
		drv = &funcDriver{
			clock: fc,
			onPrompt: func(pctx context.Context, acpSID string, _ []PromptContentBlock, call int) (SessionPromptResult, error) {
				switch call {
				case 1:
					drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "w1🚀"})
					drv.emitUpdate(UpdateEvent{
						SessionID:  acpSID,
						Kind:       "tool_call",
						ToolCallID: "tl-1",
						ToolName:   "ace_read",
						ToolKind:   "read",
						Status:     "completed",
					})
					if err := EnqueueSteer(pctx, steerDir, acpSID, "follow after tool"); err != nil {
						return SessionPromptResult{}, err
					}
					return SessionPromptResult{Text: "w1🚀", ToolCalls: 1, StopReason: "end_turn"}, nil
				case 2:
					drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "w3🎉"})
					return SessionPromptResult{Text: "w3🎉", StopReason: "end_turn"}, nil
				default:
					return SessionPromptResult{}, fmt.Errorf("unexpected prompt call %d", call)
				}
			},
		}

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithEventBus(bus),
			WithClock(fc),
			WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
			ModelID:      "m1",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			SteerDir:     steerDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "start"})
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		const wantText = "w1🚀\n\nw3🎉"
		if res.AssistantText != wantText || res.Trace == nil || res.Trace.Text != wantText {
			t.Fatalf("result text = (assistant=%q, trace=%+v), want %q", res.AssistantText, res.Trace, wantText)
		}
		wantSteps := []TurnStepTrace{
			{Kind: "text", ID: "tx-1", TextOffset: 0, TextLen: utf16Len("w1🚀")},
			{Kind: "tool", ID: "tl-1"},
			{Kind: "text", ID: "tx-2", TextOffset: utf16Len("w1🚀"), TextLen: utf16Len("\n\n")},
			{Kind: "steer", ID: "st-1", Text: "follow after tool", TextOffset: utf16Len("w1🚀\n\n")},
			{Kind: "text", ID: "tx-3", TextOffset: utf16Len("w1🚀\n\n"), TextLen: utf16Len("w3🎉")},
		}
		if !reflect.DeepEqual(res.Trace.Steps, wantSteps) {
			t.Fatalf("res.Trace.Steps = %+v, want %+v", res.Trace.Steps, wantSteps)
		}
		gotTextDeltas := drainTextDeltas(t, sub)
		wantTextDeltas := []textDeltaExpect{
			{text: "w1🚀", stepID: "tx-1", textOffset: 0},
			{text: "\n\n", stepID: "tx-2", textOffset: 4},
			{text: "w3🎉", stepID: "tx-3", textOffset: 6},
		}
		if !reflect.DeepEqual(gotTextDeltas, wantTextDeltas) {
			t.Fatalf("emitted text_delta payloads = %+v, want %+v", gotTextDeltas, wantTextDeltas)
		}
		if gotTextDeltas[1].stepID == "" || gotTextDeltas[1].stepID == gotTextDeltas[2].stepID {
			t.Fatalf("safety-net separator StepID %q collided with follow-up StepID %q", gotTextDeltas[1].stepID, gotTextDeltas[2].stepID)
		}
	})
}

// P1-2: PostResponse middleware rewriting non-empty streamed text to "" clears TurnResult.Trace.Text
// to "" and strips all kind:"text" steps (while preserving non-text steps with clamped offsets).
func TestP1_2PostResponseRewriteToEmptyClearsTraceTextAndStripsTextSteps(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	t.Run("mixed_steps_clears_trace_text_and_strips_all_text_steps", func(t *testing.T) {
		const sid = "s-p1-2-empty-mixed"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var mgr *WorkerManager
		var drv *funcDriver
		drv = &funcDriver{
			clock: fc,
			onPrompt: func(_ context.Context, acpSID string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_thought_chunk", Reasoning: "analyzing"})
				fc.Advance(25 * time.Millisecond)
				drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "Streamed part one"})
				drv.emitUpdate(UpdateEvent{
					SessionID:  acpSID,
					Kind:       "tool_call",
					ToolCallID: "tl-1",
					ToolName:   "ace_read",
					ToolKind:   "read",
					Status:     "completed",
				})
				mgr.RecordMidTurnSteer(sid, "redirect note")
				drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "Streamed part two"})
				return SessionPromptResult{
					Text:       "Streamed part oneStreamed part two",
					ToolCalls:  1,
					StopReason: "end_turn",
				}, nil
			},
		}

		var mwInput string
		mwClear := &funcMiddleware{
			id: "clear-postresp",
			postResponse: func(_ context.Context, _ MiddlewareContext, resp string) (string, error) {
				mwInput = resp
				return "", nil
			},
		}
		prof := defaultProfile()
		prof.WorkflowPolicy.Middleware = []string{"clear-postresp"}

		mgr = NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithMiddlewareChain(NewMiddlewareChain(mwClear)),
			WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub"},
			ModelID:      "m1",
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "redact response"})
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		if mwInput != "Streamed part one\n\nStreamed part two" {
			t.Fatalf("PostResponse input = %q, want %q", mwInput, "Streamed part one\n\nStreamed part two")
		}
		if res.AssistantText != "" || res.Trace == nil || res.Trace.Text != "" {
			t.Fatalf("empty rewrite result = (assistant=%q, trace=%+v), want empty text", res.AssistantText, res.Trace)
		}
		wantSteps := []TurnStepTrace{
			{Kind: "thinking", ID: "th-1", Text: "analyzing", ThinkingMS: 25},
			{Kind: "tool", ID: "tl-1"},
			{Kind: "steer", ID: "st-1", Text: "redirect note", TextOffset: 0},
		}
		if !reflect.DeepEqual(res.Trace.Steps, wantSteps) {
			t.Fatalf("res.Trace.Steps = %+v, want %+v", res.Trace.Steps, wantSteps)
		}
		for _, step := range res.Trace.Steps {
			if step.Kind == "text" {
				t.Fatalf("found leftover text step after empty PostResponse rewrite: %+v", step)
			}
		}
	})

	t.Run("text_only_clears_trace_text_and_leaves_zero_steps", func(t *testing.T) {
		const sid = "s-p1-2-empty-text-only"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var drv *funcDriver
		drv = &funcDriver{
			clock: fc,
			onPrompt: func(_ context.Context, acpSID string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				drv.emitUpdate(UpdateEvent{SessionID: acpSID, Kind: "agent_message_chunk", Text: "Only streamed text"})
				return SessionPromptResult{Text: "Only streamed text", StopReason: "end_turn"}, nil
			},
		}
		mwClear := &funcMiddleware{
			id: "clear-postresp-only",
			postResponse: func(_ context.Context, _ MiddlewareContext, _ string) (string, error) {
				return "", nil
			},
		}
		prof := defaultProfile()
		prof.WorkflowPolicy.Middleware = []string{"clear-postresp-only"}

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithMiddlewareChain(NewMiddlewareChain(mwClear)),
			WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub"},
			ModelID:      "m1",
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "redact all"})
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
		if res.AssistantText != "" || res.Trace == nil || res.Trace.Text != "" {
			t.Fatalf("empty rewrite result = (assistant=%q, trace=%+v), want empty text", res.AssistantText, res.Trace)
		}
		if len(res.Trace.Steps) != 0 {
			t.Fatalf("res.Trace.Steps = %+v, want 0 steps after stripping all text steps", res.Trace.Steps)
		}
	})
}

// P1-3: 2-strike ErrEmptySuccess exhaustion detaches and closes the poisoned driver and emits
// workers_updated ending with warm=0.
func TestP1_3EmptySuccessTwoStrikeExhaustionDetachesClosesAndBroadcastsWarmZero(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	steerDir := filepath.Join(runtimeDir, "steer")
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	const sid = "s-p1-3-empty-exhaust"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'running' WHERE id = ?;`, sid,
	); err != nil {
		t.Fatalf("mark session running: %v", err)
	}

	var spawnedMu sync.Mutex
	var spawned []*healthFakeDriver
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithManagerLimits(3, 5*time.Minute, 30*time.Second, time.Second, time.Second),
		WithDriverFactory("stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			spawnedMu.Lock()
			idx := len(spawned) + 1
			d := newHealthFakeDriver(fc, cfg, fmt.Sprintf("empty-acp-%d", idx))
			d.promptResult = SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}
			spawned = append(spawned, d)
			spawnedMu.Unlock()
			return d, nil
		}),
	)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}

	_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "return empty twice"})
	if !errors.Is(err, ErrRetryLimitReached) || !errors.Is(err, ErrEmptySuccess) {
		t.Fatalf("RunTurn err = %v, want wrapping both ErrRetryLimitReached and ErrEmptySuccess", err)
	}

	spawnedMu.Lock()
	gotSpawned := append([]*healthFakeDriver(nil), spawned...)
	spawnedMu.Unlock()
	if len(gotSpawned) != 2 {
		t.Fatalf("spawned drivers = %d, want 2 (initial + 1 retry)", len(gotSpawned))
	}
	for i, d := range gotSpawned {
		d.mu.Lock()
		pCalls, cCalls := d.promptCalls, d.closeCalls
		d.mu.Unlock()
		if pCalls != 1 || cCalls != 1 || d.Alive() {
			t.Fatalf("driver[%d] = (promptCalls=%d, closeCalls=%d, alive=%v), want (1, 1, false)", i, pCalls, cCalls, d.Alive())
		}
	}

	ms, merr := mgr.getSession(sid)
	if merr != nil {
		t.Fatalf("getSession(%s): %v", sid, merr)
	}
	ms.mu.Lock()
	remDrv := ms.driver
	remSID := ms.acpSessionID
	remSHA := ms.frozenPrefixSHA256
	ms.mu.Unlock()
	if remDrv != nil || remSID != "" || remSHA != "" {
		t.Fatalf("managedSession after 2-strike exhaustion = (driver=%v, acpSID=%q, sha=%q), want all cleared", remDrv, remSID, remSHA)
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers() after 2-strike exhaustion = %d, want 0", got)
	}

	wantPayloads := []string{
		`{"max_warm":3,"warm":1}`,
		`{"max_warm":3,"warm":0}`,
		`{"max_warm":3,"warm":1}`,
		`{"max_warm":3,"warm":0}`,
	}
	gotPayloads := drainWorkersUpdatedPayloads(t, sub)
	if !reflect.DeepEqual(gotPayloads, wantPayloads) {
		t.Fatalf("workers_updated payloads = %v, want %v", gotPayloads, wantPayloads)
	}
	var lastPayload struct {
		Warm    int `json:"warm"`
		MaxWarm int `json:"max_warm"`
	}
	if jerr := json.Unmarshal([]byte(gotPayloads[len(gotPayloads)-1]), &lastPayload); jerr != nil {
		t.Fatalf("unmarshal final workers_updated payload: %v", jerr)
	}
	if lastPayload.Warm != 0 || lastPayload.MaxWarm != 3 {
		t.Fatalf("final workers_updated = %+v, want {Warm:0 MaxWarm:3}", lastPayload)
	}

	var dbState string
	var dbRef, dbSHA sql.NullString
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sid,
	).Scan(&dbState, &dbRef, &dbSHA); qerr != nil {
		t.Fatalf("query sessions row: %v", qerr)
	}
	if dbState != "errored" || dbRef.Valid || dbSHA.Valid {
		t.Fatalf("DB row after 2-strike exhaustion = (state=%q, refValid=%v, shaValid=%v), want (errored, false, false)", dbState, dbRef.Valid, dbSHA.Valid)
	}
}

// P1-4: Idle worker OnExit on a SupportsSessionLoad engine followed by RegisterSession + RunTurn
// preserves StaticPrefix and knowledgeTracker, and resumes via LoadSession (not NewSession).
func TestP1_4IdleOnExitSupportsSessionLoadPreservesPrefixTrackerAndResumes(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	const (
		sid           = "s-p1-4-load-resume"
		origPrefix    = "frozen-static-prefix-v1"
		driftedPrefix = "drifted-static-prefix-v2"
	)
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	rules := []knowledge.RuleDoc{
		{
			Name:  "go-errors",
			Paths: []string{"**/*.go"},
			Body:  "Never discard Go errors.",
		},
	}

	var spawnedMu sync.Mutex
	var spawned []*healthFakeDriver
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithManagerLimits(3, 5*time.Minute, 30*time.Second, time.Second, time.Second),
		WithDriverFactory("stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			spawnedMu.Lock()
			idx := len(spawned) + 1
			d := newHealthFakeDriver(fc, cfg, fmt.Sprintf("load-acp-%d", idx))
			spawned = append(spawned, d)
			spawnedMu.Unlock()
			return d, nil
		}),
	)

	drainWorkersOnly := func() ([]string, int) {
		t.Helper()
		var workers []string
		stateDeltas := 0
		for {
			select {
			case ev := <-sub.C():
				switch ev.Kind {
				case "stream_delta":
					continue
				case "state_delta":
					stateDeltas++
				case "workers_updated":
					workers = append(workers, ev.Payload)
				default:
					t.Fatalf("unexpected bus event: %+v", ev)
				}
			default:
				return workers, stateDeltas
			}
		}
	}

	prof := defaultProfile()
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      sid,
		EngineID:       "eng-stub",
		EngineSpec:     config.EngineSpec{Kind: "stub", SupportsSessionLoad: true},
		ModelID:        "m1",
		Profile:        prof,
		WorktreePath:   worktree,
		StaticPrefix:   origPrefix,
		KnowledgeRules: rules,
		RuntimeDir:     runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(initial): %v", err)
	}

	res1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      1,
		UserPrompt:   "first turn",
		TouchedPaths: []string{"internal/app.go"},
	})
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	if res1.ACPSessionID != "load-acp-1" {
		t.Fatalf("Turn 1 ACPSessionID = %q, want %q", res1.ACPSessionID, "load-acp-1")
	}
	if !res1.StateDeltaAppended || !strings.Contains(res1.PromptSent, "Never discard Go errors.") {
		t.Fatalf("Turn 1 did not fire path-gated knowledge rule: appended=%v prompt=%q", res1.StateDeltaAppended, res1.PromptSent)
	}
	w1, sd1 := drainWorkersOnly()
	if !reflect.DeepEqual(w1, []string{`{"max_warm":3,"warm":1}`}) || sd1 != 1 {
		t.Fatalf("Turn 1 events = (workers=%v, stateDeltas=%d), want ([{\"max_warm\":3,\"warm\":1}], 1)", w1, sd1)
	}

	spawnedMu.Lock()
	if len(spawned) != 1 {
		spawnedMu.Unlock()
		t.Fatalf("spawned count after turn 1 = %d, want 1", len(spawned))
	}
	drv1 := spawned[0]
	spawnedMu.Unlock()
	drv1.mu.Lock()
	drv1New, drv1Load, drv1Prefix := drv1.newCalls, drv1.loadCalls, drv1.lastNewParams.StaticPrefix
	drv1.mu.Unlock()
	if drv1New != 1 || drv1Load != 0 || drv1Prefix != origPrefix {
		t.Fatalf("drv1 session params = (new=%d, load=%d, prefix=%q), want (1, 0, %q)", drv1New, drv1Load, drv1Prefix, origPrefix)
	}

	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sid, err)
	}
	ms.mu.Lock()
	origTracker := ms.knowledgeTracker
	ms.mu.Unlock()
	if origTracker == nil {
		t.Fatal("origTracker is nil, want initialized SessionKnowledgeTracker")
	}

	// Simulate idle worker process exit on a SupportsSessionLoad engine.
	drv1.alive.Store(false)
	drv1.fireOnExit()

	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers() after OnExit = %d, want 0", got)
	}
	wExit, sdExit := drainWorkersOnly()
	if !reflect.DeepEqual(wExit, []string{`{"max_warm":3,"warm":0}`}) || sdExit != 0 {
		t.Fatalf("OnExit events = (workers=%v, stateDeltas=%d), want ([{\"max_warm\":3,\"warm\":0}], 0)", wExit, sdExit)
	}
	ms.mu.Lock()
	postExitDrv := ms.driver
	postExitACPSID := ms.acpSessionID
	ms.mu.Unlock()
	if postExitDrv != nil || postExitACPSID != "load-acp-1" {
		t.Fatalf("post-OnExit state = (driver=%v, acpSessionID=%q), want (nil, \"load-acp-1\")", postExitDrv, postExitACPSID)
	}

	// Re-register session with a drifted StaticPrefix and empty ACPSessionRef; preserved acpSessionID
	// must keep both the frozen StaticPrefix and the existing knowledgeTracker intact.
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      sid,
		EngineID:       "eng-stub",
		EngineSpec:     config.EngineSpec{Kind: "stub", SupportsSessionLoad: true},
		ModelID:        "m1",
		Profile:        prof,
		WorktreePath:   worktree,
		StaticPrefix:   driftedPrefix,
		KnowledgeRules: rules,
		RuntimeDir:     runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession(post-OnExit): %v", err)
	}

	ms.mu.Lock()
	preservedPrefix := ms.cfg.StaticPrefix
	preservedTracker := ms.knowledgeTracker
	preservedACPSID := ms.acpSessionID
	ms.mu.Unlock()
	if preservedPrefix != origPrefix {
		t.Fatalf("StaticPrefix after RegisterSession = %q, want preserved %q", preservedPrefix, origPrefix)
	}
	if preservedTracker != origTracker {
		t.Fatalf("knowledgeTracker pointer changed across OnExit + RegisterSession (was reset)")
	}
	if preservedACPSID != "load-acp-1" {
		t.Fatalf("acpSessionID after RegisterSession = %q, want %q", preservedACPSID, "load-acp-1")
	}

	// Subsequent RunTurn must resume via LoadSession with preserved StaticPrefix and without re-firing rules.
	res2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      2,
		UserPrompt:   "second turn",
		TouchedPaths: []string{"internal/other.go"},
	})
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	spawnedMu.Lock()
	if len(spawned) != 2 {
		spawnedMu.Unlock()
		t.Fatalf("spawned count after turn 2 = %d, want 2", len(spawned))
	}
	drv2 := spawned[1]
	spawnedMu.Unlock()

	drv2.mu.Lock()
	drv2New := drv2.newCalls
	drv2Load := drv2.loadCalls
	drv2LoadSID := drv2.lastLoadParams.ProviderSessionID
	drv2LoadPrefix := drv2.lastLoadParams.StaticPrefix
	drv2.mu.Unlock()
	if drv2Load != 1 || drv2New != 0 {
		t.Fatalf("drv2 session lifecycle = (loadCalls=%d, newCalls=%d), want (1, 0)", drv2Load, drv2New)
	}
	if drv2LoadSID != "load-acp-1" || drv2LoadPrefix != origPrefix {
		t.Fatalf("drv2 LoadSession params = (providerSID=%q, staticPrefix=%q), want (%q, %q)", drv2LoadSID, drv2LoadPrefix, "load-acp-1", origPrefix)
	}
	if res2.ACPSessionID != "load-acp-1" {
		t.Fatalf("Turn 2 ACPSessionID = %q, want %q", res2.ACPSessionID, "load-acp-1")
	}
	if res2.FrozenPrefixSHA256 != res1.FrozenPrefixSHA256 {
		t.Fatalf("Turn 2 FrozenPrefixSHA256 = %q, want unchanged %q", res2.FrozenPrefixSHA256, res1.FrozenPrefixSHA256)
	}
	if res2.StateDeltaAppended || strings.Contains(res2.PromptSent, "Never discard Go errors.") {
		t.Fatalf("Turn 2 unexpectedly re-fired knowledge rule (tracker not preserved): appended=%v prompt=%q", res2.StateDeltaAppended, res2.PromptSent)
	}
	w2, sd2 := drainWorkersOnly()
	if !reflect.DeepEqual(w2, []string{`{"max_warm":3,"warm":1}`}) || sd2 != 0 {
		t.Fatalf("Turn 2 events = (workers=%v, stateDeltas=%d), want ([{\"max_warm\":3,\"warm\":1}], 0)", w2, sd2)
	}
	ms.mu.Lock()
	afterTurn2Tracker := ms.knowledgeTracker
	ms.mu.Unlock()
	if afterTurn2Tracker != origTracker {
		t.Fatalf("knowledgeTracker pointer changed after Turn 2")
	}
}

type ipcHookTestEnv struct {
	ctx       context.Context
	store     *db.Store
	mcpSrv    *mcp.Server
	mgr       *WorkerManager
	mux       *http.ServeMux
	drv       *ipcActivityTrackingDriver
	ms        *managedSession
	fc        *config.FakeClock
	sid       string
	token     string
	t0, t1    time.Time
	baseTouch int
	baseNotif int
}

func newIPCHookTestEnv(t *testing.T, sid string) *ipcHookTestEnv {
	t.Helper()
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)
	store, bs := openACPStore(t, base, fc)
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker, mcp.WithClock(fc))
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	drv := &ipcActivityTrackingDriver{
		stubInlineDriver: stubInlineDriver{
			promptResult: SessionPromptResult{Text: "warmed", StopReason: "end_turn"},
			clock:        fc,
		},
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		IPCToken:     token,
		Mode:         "act",
		PolicyContext: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: worktree,
			Mode:         "act",
		},
		RuntimeDir: runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm"}); err != nil {
		t.Fatalf("RunTurn(warm): %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sid, err)
	}
	mgr.beginTurnTrace(ms, sid, 2)
	mgr.TouchSession(sid)
	baseAct, baseUsed, baseTouch, baseNotif := drv.snapshotActivity()
	if !baseAct.Equal(t0) || !baseUsed.Equal(t0) {
		t.Fatalf("baseline activity = (lastAct=%v, lastUsed=%v), want %v", baseAct, baseUsed, t0)
	}
	t1 := t0.Add(30 * time.Second)
	fc.Advance(30 * time.Second)
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	return &ipcHookTestEnv{
		ctx: ctx, store: store, mcpSrv: mcpSrv, mgr: mgr, mux: mux,
		drv: drv, ms: ms, fc: fc, sid: sid, token: token,
		t0: t0, t1: t1, baseTouch: baseTouch, baseNotif: baseNotif,
	}
}

func (e *ipcHookTestEnv) countPreToolDenyEvents(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.store.Reader().QueryRowContext(e.ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'tool_failure';`, e.sid,
	).Scan(&n); err != nil {
		t.Fatalf("count tool_failure events: %v", err)
	}
	return n
}

func (e *ipcHookTestEnv) snapshotSteers(t *testing.T) (stepTexts, attemptSteers []string) {
	t.Helper()
	snap, ok := e.mgr.ActiveTurnSnapshot(e.sid)
	if !ok || snap == nil {
		t.Fatal("expected active turn snapshot")
	}
	for _, st := range snap.Steps {
		if st.Kind == "steer" {
			stepTexts = append(stepTexts, st.Text)
		}
	}
	e.ms.steerMu.Lock()
	attemptSteers = append([]string(nil), e.ms.attemptSteers...)
	e.ms.steerMu.Unlock()
	return stepTexts, attemptSteers
}

func (e *ipcHookTestEnv) assertUnchangedActivity(t *testing.T, label string) {
	t.Helper()
	gotAct, gotUsed, gotTouch, gotNotif := e.drv.snapshotActivity()
	if !gotAct.Equal(e.t0) || !gotUsed.Equal(e.t0) || gotTouch != e.baseTouch || gotNotif != e.baseNotif {
		t.Fatalf("%s advanced session activity: got (lastAct=%v, lastUsed=%v, touch=%d, notify=%d), want (%v, %v, %d, %d)",
			label, gotAct, gotUsed, gotTouch, gotNotif, e.t0, e.t0, e.baseTouch, e.baseNotif)
	}
}

func decodeIPCErrEnvelope(t *testing.T, body []byte) (code, msg string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error envelope %q: %v", string(body), err)
	}
	return env.Error.Code, env.Error.Message
}

func TestIPCHookRoutesQueryParamAuthAndConflictForbidden(t *testing.T) {
	env := newIPCHookTestEnv(t, "s-ipc-hook-query-conflict")

	// (b) Conflicting X-Ace-Session-ID + ?session= / ?session_id= returns HTTP 403
	// with code="forbidden" without advancing lastAct or causing side effects.
	for _, tc := range []struct{ name, target, body string }{
		{"pre_conflict_session", PreToolUseIPCPath + "?session=other-session", `{"tool_name":"bash"}`},
		{"pre_conflict_session_id", PreToolUseIPCPath + "?session_id=other-session", `{"tool_name":"bash"}`},
		{"steer_conflict_session", SteerDrainedIPCPath + "?session=other-session", `{"texts":["blocked"]}`},
		{"steer_conflict_session_id", SteerDrainedIPCPath + "?session_id=other-session", `{"texts":["blocked"]}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ace-Session-ID", env.sid)
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		code, msg := decodeIPCErrEnvelope(t, rec.Body.Bytes())
		if rec.Code != http.StatusForbidden || code != "forbidden" || msg != "conflicting session identifiers" {
			t.Fatalf("%s got status=%d code=%q msg=%q, want 403/forbidden/conflicting session identifiers", tc.name, rec.Code, code, msg)
		}
		env.assertUnchangedActivity(t, tc.name)
	}

	// Direct handlers (without wrapPreToolUseActivity): verify conflict -> 403/forbidden,
	// missing bearer -> 401/unauthorized, and invalid bearer -> 403/forbidden with 0 side effects.
	var lookupCalls atomic.Int64
	directPre := NewPreToolUseIPCHandlerWithPolicyAndResolver(env.mcpSrv, func(sessionID string) (PreToolUsePolicy, bool) {
		lookupCalls.Add(1)
		return env.mgr.PreToolUsePolicyLookup(sessionID)
	}, env.mgr.ResolveACPSessionID)
	directSteer := NewSteerDrainedIPCHandlerWithResolver(env.mcpSrv, env.mgr, env.mgr.ResolveACPSessionID)

	for _, tc := range []struct {
		name       string
		h          http.HandlerFunc
		target     string
		headerSID  string
		auth       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"direct_pre_conflict", directPre, PreToolUseIPCPath + "?session=other", env.sid, "Bearer " + env.token, `{"tool_name":"ace_read"}`, http.StatusForbidden, "forbidden"},
		{"direct_pre_missing_auth", directPre, PreToolUseIPCPath + "?session=" + env.sid, "", "", `{"tool_name":"ace_read"}`, http.StatusUnauthorized, "unauthorized"},
		{"direct_pre_wrong_auth", directPre, PreToolUseIPCPath + "?session=" + env.sid, "", "Bearer wrong-token", `{"tool_name":"ace_read"}`, http.StatusForbidden, "forbidden"},
		{"direct_steer_conflict", directSteer, SteerDrainedIPCPath + "?session=other", env.sid, "Bearer " + env.token, `{"texts":["blocked"]}`, http.StatusForbidden, "forbidden"},
		{"direct_steer_missing_auth", directSteer, SteerDrainedIPCPath + "?session=" + env.sid, "", "", `{"texts":["blocked"]}`, http.StatusUnauthorized, "unauthorized"},
		{"direct_steer_wrong_auth", directSteer, SteerDrainedIPCPath + "?session=" + env.sid, "", "Bearer wrong-token", `{"texts":["blocked"]}`, http.StatusForbidden, "forbidden"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		if tc.headerSID != "" {
			req.Header.Set("X-Ace-Session-ID", tc.headerSID)
		}
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		tc.h(rec, req)
		code, _ := decodeIPCErrEnvelope(t, rec.Body.Bytes())
		if rec.Code != tc.wantStatus || code != tc.wantCode {
			t.Fatalf("%s got %d/%q body=%s, want %d/%s", tc.name, rec.Code, code, rec.Body.String(), tc.wantStatus, tc.wantCode)
		}
	}
	if lookupCalls.Load() != 0 || env.countPreToolDenyEvents(t) != 0 {
		t.Fatalf("rejected hook requests caused side effects: lookupCalls=%d denyEvents=%d", lookupCalls.Load(), env.countPreToolDenyEvents(t))
	}
	if steps, steers := env.snapshotSteers(t); len(steps) != 0 || len(steers) != 0 {
		t.Fatalf("rejected steer requests mutated state: steps=%v attemptSteers=%v", steps, steers)
	}
	env.assertUnchangedActivity(t, "direct_auth_and_conflict")

	// (a) ?session=<sid> and ?session_id=<sid> query-param auth succeeds end-to-end on
	// /internal/ipc/pre-tool-use and /internal/ipc/steer-drained without X-Ace-Session-ID.
	for _, qp := range []string{"session", "session_id"} {
		req := httptest.NewRequest(http.MethodPost, PreToolUseIPCPath+"?"+qp+"="+env.sid, strings.NewReader(`{"tool_name":"ace_read"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pre-tool-use ?%s allow status=%d body=%s, want 200", qp, rec.Code, rec.Body.String())
		}
		var dec PreToolUseDecision
		if err := json.NewDecoder(rec.Body).Decode(&dec); err != nil || dec.Decision != "allow" {
			t.Fatalf("pre-tool-use ?%s allow decode=(%+v, %v), want allow", qp, dec, err)
		}
	}
	denyReq := httptest.NewRequest(http.MethodPost, PreToolUseIPCPath+"?session="+env.sid, strings.NewReader(`{"tool_name":"bash"}`))
	denyReq.Header.Set("Content-Type", "application/json")
	denyReq.Header.Set("Authorization", "Bearer "+env.token)
	denyRec := httptest.NewRecorder()
	env.mux.ServeHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusOK {
		t.Fatalf("pre-tool-use ?session deny status=%d body=%s, want 200", denyRec.Code, denyRec.Body.String())
	}
	var denyDec PreToolUseDecision
	if err := json.NewDecoder(denyRec.Body).Decode(&denyDec); err != nil || denyDec.Decision != "deny" {
		t.Fatalf("pre-tool-use ?session deny decode=(%+v, %v), want deny", denyDec, err)
	}
	if n := env.countPreToolDenyEvents(t); n != 1 {
		t.Fatalf("wrapPreToolUseRecorder with ?session recorded %d tool_failure events, want 1", n)
	}

	for _, tc := range []struct{ qp, text string }{
		{"session", "steer via session query"},
		{"session_id", "steer via session_id query"},
	} {
		req := httptest.NewRequest(http.MethodPost, SteerDrainedIPCPath+"?"+tc.qp+"="+env.sid, strings.NewReader(fmt.Sprintf(`{"texts":[%q]}`, tc.text)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("steer-drained ?%s status=%d body=%s, want 200", tc.qp, rec.Code, rec.Body.String())
		}
		var okResp struct {
			OK bool `json:"ok"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&okResp); err != nil || !okResp.OK {
			t.Fatalf("steer-drained ?%s decode=(%+v, %v), want ok:true", tc.qp, okResp, err)
		}
	}
	wantSteers := []string{"steer via session query", "steer via session_id query"}
	gotSteps, gotAttemptSteers := env.snapshotSteers(t)
	if !reflect.DeepEqual(gotSteps, wantSteers) || !reflect.DeepEqual(gotAttemptSteers, wantSteers) {
		t.Fatalf("steer-drained query-auth got (steps=%v, attemptSteers=%v), want %v", gotSteps, gotAttemptSteers, wantSteers)
	}
	gotAct, gotUsed, gotTouch, gotNotif := env.drv.snapshotActivity()
	if !gotAct.Equal(env.t1) || !gotUsed.Equal(env.t1) || gotTouch <= env.baseTouch || gotNotif <= env.baseNotif {
		t.Fatalf("query-auth hook requests did not advance activity: got (%v, %v, %d, %d), want %v", gotAct, gotUsed, gotTouch, gotNotif, env.t1)
	}
}

func TestIPCHookRoutesOversizedBody413(t *testing.T) {
	env := newIPCHookTestEnv(t, "s-ipc-hook-413")

	makePayloadOfLen := func(prefix, suffix string, total int) string {
		pad := total - len(prefix) - len(suffix)
		if pad < 0 {
			t.Fatalf("invalid target length %d for prefix/suffix %d/%d", total, len(prefix), len(suffix))
		}
		return prefix + strings.Repeat("a", pad) + suffix
	}
	overPrePayload := makePayloadOfLen(`{"tool_name":"bash","input":{"pad":"`, `"}}`, maxHookBodyBytes+1)
	overSteerPayload := makePayloadOfLen(`{"texts":["`, `"]}`, maxHookBodyBytes+1)

	// (c) Authenticated requests exceeding 1 MiB to /internal/ipc/pre-tool-use and
	// /internal/ipc/steer-drained return HTTP 413 (request_too_large) with 0 side effects.
	for _, tc := range []struct {
		name      string
		target    string
		headerSID string
		payload   string
	}{
		{"mux_pre_413_header", PreToolUseIPCPath, env.sid, overPrePayload},
		{"mux_pre_413_query", PreToolUseIPCPath + "?session=" + env.sid, "", overPrePayload},
		{"mux_steer_413_header", SteerDrainedIPCPath, env.sid, overSteerPayload},
		{"mux_steer_413_query", SteerDrainedIPCPath + "?session=" + env.sid, "", overSteerPayload},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.payload))
		req.Header.Set("Content-Type", "application/json")
		if tc.headerSID != "" {
			req.Header.Set("X-Ace-Session-ID", tc.headerSID)
		}
		req.Header.Set("Authorization", "Bearer "+env.token)
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, req)
		code, _ := decodeIPCErrEnvelope(t, rec.Body.Bytes())
		if rec.Code != http.StatusRequestEntityTooLarge || code != "request_too_large" {
			t.Fatalf("%s got %d/%q body=%s, want 413/request_too_large", tc.name, rec.Code, code, rec.Body.String())
		}
	}

	// Verify wrapPreToolUseRecorder and wrapSteerDrainedRecorder short-circuit without calling next.
	var preNextCalls, steerNextCalls atomic.Int64
	wrappedPre := wrapPreToolUseRecorder(func(w http.ResponseWriter, _ *http.Request) {
		preNextCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}, env.mgr)
	wrappedSteer := wrapSteerDrainedRecorder(func(w http.ResponseWriter, _ *http.Request) {
		steerNextCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}, env.mgr)

	recWrapPre := httptest.NewRecorder()
	wrappedPre(recWrapPre, httptest.NewRequest(http.MethodPost, PreToolUseIPCPath+"?session="+env.sid, strings.NewReader(overPrePayload)))
	if code, _ := decodeIPCErrEnvelope(t, recWrapPre.Body.Bytes()); recWrapPre.Code != http.StatusRequestEntityTooLarge || code != "request_too_large" {
		t.Fatalf("wrapPreToolUseRecorder oversized got %d/%q, want 413/request_too_large", recWrapPre.Code, code)
	}
	if preNextCalls.Load() != 0 {
		t.Fatalf("wrapPreToolUseRecorder called next %d times on oversized body, want 0", preNextCalls.Load())
	}

	recWrapSteer := httptest.NewRecorder()
	wrappedSteer(recWrapSteer, httptest.NewRequest(http.MethodPost, SteerDrainedIPCPath+"?session="+env.sid, strings.NewReader(overSteerPayload)))
	if code, _ := decodeIPCErrEnvelope(t, recWrapSteer.Body.Bytes()); recWrapSteer.Code != http.StatusRequestEntityTooLarge || code != "request_too_large" {
		t.Fatalf("wrapSteerDrainedRecorder oversized got %d/%q, want 413/request_too_large", recWrapSteer.Code, code)
	}
	if steerNextCalls.Load() != 0 {
		t.Fatalf("wrapSteerDrainedRecorder called next %d times on oversized body, want 0", steerNextCalls.Load())
	}

	// Verify direct handlers map *http.MaxBytesError to HTTP 413 (not 400) with 0 side effects.
	var directLookupCalls atomic.Int64
	directPre := NewPreToolUseIPCHandlerWithPolicyAndResolver(env.mcpSrv, func(sessionID string) (PreToolUsePolicy, bool) {
		directLookupCalls.Add(1)
		return env.mgr.PreToolUsePolicyLookup(sessionID)
	}, env.mgr.ResolveACPSessionID)
	directSteer := NewSteerDrainedIPCHandlerWithResolver(env.mcpSrv, env.mgr, env.mgr.ResolveACPSessionID)

	directPreReq := httptest.NewRequest(http.MethodPost, PreToolUseIPCPath+"?session="+env.sid, strings.NewReader(overPrePayload))
	directPreReq.Header.Set("Content-Type", "application/json")
	directPreReq.Header.Set("Authorization", "Bearer "+env.token)
	directPreRec := httptest.NewRecorder()
	directPre(directPreRec, directPreReq)
	if code, _ := decodeIPCErrEnvelope(t, directPreRec.Body.Bytes()); directPreRec.Code != http.StatusRequestEntityTooLarge || code != "request_too_large" {
		t.Fatalf("directPre oversized got %d/%q body=%s, want 413/request_too_large", directPreRec.Code, code, directPreRec.Body.String())
	}
	if directLookupCalls.Load() != 0 {
		t.Fatalf("directPre oversized invoked lookup %d times, want 0", directLookupCalls.Load())
	}

	directSteerReq := httptest.NewRequest(http.MethodPost, SteerDrainedIPCPath+"?session="+env.sid, strings.NewReader(overSteerPayload))
	directSteerReq.Header.Set("Content-Type", "application/json")
	directSteerReq.Header.Set("Authorization", "Bearer "+env.token)
	directSteerRec := httptest.NewRecorder()
	directSteer(directSteerRec, directSteerReq)
	if code, _ := decodeIPCErrEnvelope(t, directSteerRec.Body.Bytes()); directSteerRec.Code != http.StatusRequestEntityTooLarge || code != "request_too_large" {
		t.Fatalf("directSteer oversized got %d/%q body=%s, want 413/request_too_large", directSteerRec.Code, code, directSteerRec.Body.String())
	}

	if n := env.countPreToolDenyEvents(t); n != 0 {
		t.Fatalf("oversized pre-tool-use recorded %d tool_failure events, want 0", n)
	}
	if steps, steers := env.snapshotSteers(t); len(steps) != 0 || len(steers) != 0 {
		t.Fatalf("oversized steer-drained mutated steers: steps=%v attemptSteers=%v, want empty", steps, steers)
	}

	// Exact 1 MiB boundary (maxHookBodyBytes) succeeds with HTTP 200 on both hook routes.
	exactPrePayload := makePayloadOfLen(`{"tool_name":"ace_read","input":{"pad":"`, `"}}`, maxHookBodyBytes)
	exactPreReq := httptest.NewRequest(http.MethodPost, PreToolUseIPCPath+"?session="+env.sid, strings.NewReader(exactPrePayload))
	exactPreReq.Header.Set("Content-Type", "application/json")
	exactPreReq.Header.Set("Authorization", "Bearer "+env.token)
	exactPreRec := httptest.NewRecorder()
	env.mux.ServeHTTP(exactPreRec, exactPreReq)
	if exactPreRec.Code != http.StatusOK {
		t.Fatalf("exact 1 MiB pre-tool-use status=%d body=%s, want 200", exactPreRec.Code, exactPreRec.Body.String())
	}

	exactSteerPayload := makePayloadOfLen(`{"texts":[],"conversationId":"`, `"}`, maxHookBodyBytes)
	exactSteerReq := httptest.NewRequest(http.MethodPost, SteerDrainedIPCPath+"?session="+env.sid, strings.NewReader(exactSteerPayload))
	exactSteerReq.Header.Set("Content-Type", "application/json")
	exactSteerReq.Header.Set("Authorization", "Bearer "+env.token)
	exactSteerRec := httptest.NewRecorder()
	env.mux.ServeHTTP(exactSteerRec, exactSteerReq)
	if exactSteerRec.Code != http.StatusOK {
		t.Fatalf("exact 1 MiB steer-drained status=%d body=%s, want 200", exactSteerRec.Code, exactSteerRec.Body.String())
	}
}

type closeTrackingStubDriver struct {
	stubInlineDriver
	closed atomic.Int64
}

func (d *closeTrackingStubDriver) Close() { d.closed.Add(1) }

type blockingMCPExecSubmitter struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingMCPExecSubmitter) SubmitOrRun(ctx context.Context, _ mcp.ExecRequest) (mcp.ExecResult, error) {
	close(b.started)
	select {
	case <-b.release:
		return mcp.ExecResult{Status: "passed", Output: "exec-ok"}, nil
	case <-ctx.Done():
		return mcp.ExecResult{Status: "failed", Output: "canceled"}, ctx.Err()
	}
}

func TestInFlightMCPCallPreventsLRUEvictionIdleReapAndPinnedPreemption(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	t0 := time.Date(2026, 12, 29, 22, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)

	const sid = "s-mcp-in-flight-guard"
	const token = "tok-mcp-in-flight-guard"
	store, bs := openACPStore(t, base, fc)
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	broker := policy.NewBroker(&config.DaemonConfig{})
	execSub := &blockingMCPExecSubmitter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	mcpSrv := mcp.NewServer(store, bs, broker, mcp.WithClock(fc), mcp.WithExecSubmitter(execSub))

	drv := &closeTrackingStubDriver{
		stubInlineDriver: stubInlineDriver{
			promptResult: SessionPromptResult{Text: "warmed", StopReason: "end_turn"},
			clock:        fc,
		},
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithManagerLimits(1, 60*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)

	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub", SupportsSessionLoad: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		IPCToken:     token,
		Mode:         "act",
		PinOnTurnEnd: true,
		PolicyContext: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: worktree,
			Mode:         "act",
		},
		RuntimeDir: runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm"}); err != nil {
		t.Fatalf("RunTurn(warm): %v", err)
	}

	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)

	callDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ace_exec","arguments":{"cmd":"echo hi","backend":"local","lock_class":"light"}}}`
		req := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Ace-Session-ID", sid)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		callDone <- rec
	}()

	<-execSub.started

	// Advance well past idleTTL while the MCP call is actively executing.
	fc.Advance(120 * time.Second)
	if evicted := mgr.evictLRUWithReserve("other-session", 1); evicted != 0 {
		t.Fatalf("evictLRUWithReserve during in-flight MCP call = %d, want 0", evicted)
	}
	if reaped := mgr.ReapIdle(); reaped != 0 {
		t.Fatalf("ReapIdle during in-flight MCP call = %d, want 0", reaped)
	}
	if preempted := mgr.preemptIdlePinnedSubprocess(nil); preempted {
		t.Fatal("preemptIdlePinnedSubprocess preempted driver during in-flight MCP call")
	}
	if got := drv.closed.Load(); got != 0 {
		t.Fatalf("driver closed %d times during in-flight MCP call, want 0", got)
	}
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers during in-flight MCP call = %d, want 1", got)
	}

	close(execSub.release)
	rec := <-callDone
	if rec.Code != http.StatusOK {
		t.Fatalf("in-flight MCP call HTTP %d: %s", rec.Code, rec.Body.String())
	}

	// Once the MCP call finishes, idle pinned preemption (which releases the turn-end pin)
	// and idle reaping can reclaim the driver cleanly.
	if preempted := mgr.preemptIdlePinnedSubprocess(nil); !preempted {
		t.Fatal("expected preemptIdlePinnedSubprocess to succeed after MCP call completed")
	}
	if got := drv.closed.Load(); got != 1 {
		t.Fatalf("driver closed %d times after MCP call completed, want 1", got)
	}
}

type fakeDeadlineCtx struct {
	context.Context
	dl time.Time
}

func (c fakeDeadlineCtx) Deadline() (time.Time, bool) {
	return c.dl, !c.dl.IsZero()
}

func TestEffectiveActivityTimeoutClamping(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)

	if got := effectiveActivityTimeout(0, context.Background(), fc); got != DefaultActivityTimeout {
		t.Fatalf("base=0 no deadline = %s, want %s", got, DefaultActivityTimeout)
	}
	if got := effectiveActivityTimeout(-5*time.Second, context.Background(), fc); got != DefaultActivityTimeout {
		t.Fatalf("base=-5s no deadline = %s, want %s", got, DefaultActivityTimeout)
	}

	cases := []struct {
		name string
		base time.Duration
		rem  time.Duration
		want time.Duration
	}{
		{name: "base_under_clamped_budget", base: 60 * time.Second, rem: 240 * time.Second, want: 60 * time.Second},
		{name: "base_300s_rem_240s", base: 300 * time.Second, rem: 240 * time.Second, want: 180 * time.Second},
		{name: "base_900s_rem_360s", base: 900 * time.Second, rem: 360 * time.Second, want: 270 * time.Second},
		{name: "no_cliff_120s_120s", base: 120 * time.Second, rem: 120 * time.Second, want: 90 * time.Second},
		{name: "no_cliff_120s_121s", base: 120 * time.Second, rem: 121 * time.Second, want: 90750 * time.Millisecond},
		{name: "no_cliff_120s_160s", base: 120 * time.Second, rem: 160 * time.Second, want: 120 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dctx := fakeDeadlineCtx{Context: context.Background(), dl: t0.Add(tc.rem)}
			if got := effectiveActivityTimeout(tc.base, dctx, fc); got != tc.want {
				t.Fatalf("effectiveActivityTimeout(%s, rem=%s) = %s, want %s", tc.base, tc.rem, got, tc.want)
			}
		})
	}
}

type stubTTLRatelimitGuard struct {
	mu         sync.Mutex
	ttlCalls   int
	lastBucket string
	lastTTL    time.Duration
	plainCalls int
}

var (
	_ quota.Guard                = (*stubTTLRatelimitGuard)(nil)
	_ quota.TTLRatelimitRecorder = (*stubTTLRatelimitGuard)(nil)
)

func (g *stubTTLRatelimitGuard) CheckBeforeTurn(_ context.Context, engineID, _ string) (quota.Status, error) {
	return quota.Status{Allowed: true, Bucket: engineID, RemainingRatio: 1.0}, nil
}

func (g *stubTTLRatelimitGuard) RecordUsage(_ string, _ int64, _ float64) {}

func (g *stubTTLRatelimitGuard) Record429(_ string) {
	g.mu.Lock()
	g.plainCalls++
	g.mu.Unlock()
}

func (g *stubTTLRatelimitGuard) Record429WithTTL(bucket string, ttl time.Duration) {
	g.mu.Lock()
	g.ttlCalls++
	g.lastBucket = bucket
	g.lastTTL = ttl
	g.mu.Unlock()
}

func (g *stubTTLRatelimitGuard) Snapshot() []quota.Status { return nil }

func (g *stubTTLRatelimitGuard) snapshot429() (ttlCalls int, lastBucket string, lastTTL time.Duration, plainCalls int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ttlCalls, g.lastBucket, g.lastTTL, g.plainCalls
}

func TestOpenAIHTTPStreamStallAndReviewRegressions(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	type turnOut struct {
		res TurnResult
		err error
	}

	t.Run("pre_output_stall_retries_without_double_charging", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 10, 0, 0, time.UTC))
		var attempts atomic.Int32
		attempt1Stalled := make(chan struct{})
		attempt2Entered := make(chan struct{})
		var a1Once, a2Once sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if n == 1 {
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
					t.Errorf("write SSE keepalive comment: %v", err)
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
				a1Once.Do(func() { close(attempt1Stalled) })
				<-r.Context().Done()
				return
			}
			a2Once.Do(func() { close(attempt2Entered) })
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "recovered"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":     50,
					"completion_tokens": 10,
					"total_tokens":      60,
				},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(3, 600*time.Second, 5*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-pre-output-stall-retry"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-stall-retry",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-stall",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		doneCh := make(chan turnOut, 1)
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello"})
			doneCh <- turnOut{res: res, err: err}
		}()

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-attempt1Stalled:
		case <-waitTimer.C:
			t.Fatal("timed out waiting for attempt 1 pre-output stall")
		}

		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		tickCh := ticker.C
		a2Ch := attempt2Entered
		var out turnOut
	waitPreOutput:
		for {
			select {
			case out = <-doneCh:
				break waitPreOutput
			case <-a2Ch:
				a2Ch = nil
				tickCh = nil
			case <-tickCh:
				fc.Advance(500 * time.Millisecond)
			case <-waitTimer.C:
				t.Fatal("timed out waiting for pre_output_stall_retries_without_double_charging")
			}
		}

		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if out.res.AssistantText != "recovered" {
			t.Fatalf("AssistantText = %q, want %q", out.res.AssistantText, "recovered")
		}
		if out.res.Trace == nil || out.res.Trace.Usage == nil {
			t.Fatalf("res.Trace.Usage = nil, want exact usage from attempt 2 (trace=%+v)", out.res.Trace)
		}
		u := out.res.Trace.Usage
		if u.InputTokens != 50 || u.OutputTokens != 10 || u.TotalTokens != 60 {
			t.Fatalf("res.Trace.Usage = (in=%d out=%d total=%d), want (50, 10, 60)", u.InputTokens, u.OutputTokens, u.TotalTokens)
		}
	})

	t.Run("mid_stream_tool_call_stall_does_not_retry", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 20, 0, 0, time.UTC))
		var attempts atomic.Int32
		stalled := make(chan struct{})
		var stallOnce sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{
							map[string]any{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "ace_read",
									"arguments": "{\"path\":",
								},
							},
						},
					},
				}},
			})
			stallOnce.Do(func() { close(stalled) })
			<-r.Context().Done()
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(3, 600*time.Second, 10*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-mid-tool-stall"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-tool-stall",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-stall",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		doneCh := make(chan turnOut, 1)
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "read file"})
			doneCh <- turnOut{res: res, err: err}
		}()

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-stalled:
		case <-waitTimer.C:
			t.Fatal("timed out waiting for tool_calls stall")
		}

		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		var out turnOut
	waitToolStall:
		for {
			select {
			case out = <-doneCh:
				break waitToolStall
			case <-ticker.C:
				fc.Advance(500 * time.Millisecond)
			case <-waitTimer.C:
				t.Fatal("timed out waiting for mid_stream_tool_call_stall_does_not_retry")
			}
		}

		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
		if !errors.Is(out.err, ErrActivityTimeout) {
			t.Fatalf("RunTurn err = %v, want ErrActivityTimeout", out.err)
		}
	})

	t.Run("pre_output_clean_eof_before_done_retries_without_double_charging", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC))
		retryDelayCh := make(chan time.Duration, 4)
		hookClock := &testOpenAIHookClock{
			FakeClock: fc,
			onAfter: func(d time.Duration) {
				if d == 2*time.Second {
					select {
					case retryDelayCh <- d:
					default:
					}
				}
			},
		}
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if n == 1 {
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
					t.Errorf("write SSE keepalive comment: %v", err)
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "recovered-after-clean-eof"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":     40,
					"completion_tokens": 8,
					"total_tokens":      48,
				},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(hookClock),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(3, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-pre-output-clean-eof"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-clean-eof",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-eof",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		doneCh := make(chan turnOut, 1)
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "stream clean eof"})
			doneCh <- turnOut{res: res, err: err}
		}()

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		select {
		case d := <-retryDelayCh:
			if d != 2*time.Second {
				t.Fatalf("retry backoff delay = %s, want 2s", d)
			}
			fc.Advance(d)
		case <-waitTimer.C:
			t.Fatal("timed out waiting for pre-output clean EOF retry backoff")
		}

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitTimer.C:
			t.Fatal("timed out waiting for pre_output_clean_eof_before_done_retries_without_double_charging")
		}

		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if out.res.AssistantText != "recovered-after-clean-eof" {
			t.Fatalf("AssistantText = %q, want %q", out.res.AssistantText, "recovered-after-clean-eof")
		}
		if out.res.Trace == nil || out.res.Trace.Usage == nil {
			t.Fatalf("res.Trace.Usage = nil, want exact usage from attempt 2 (trace=%+v)", out.res.Trace)
		}
		u := out.res.Trace.Usage
		if u.InputTokens != 40 || u.OutputTokens != 8 || u.TotalTokens != 48 {
			t.Fatalf("res.Trace.Usage = (in=%d out=%d total=%d), want (40, 8, 48)", u.InputTokens, u.OutputTokens, u.TotalTokens)
		}
	})

	t.Run("ctx_canceled_during_429_backoff_still_records_cooldown", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 40, 0, 0, time.UTC))
		backoffEntered := make(chan time.Duration, 1)
		hookClock := &testOpenAIHookClock{
			FakeClock: fc,
			onAfter: func(d time.Duration) {
				if d == 30*time.Second {
					select {
					case backoffEntered <- d:
					default:
					}
				}
			},
		}

		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			attempts.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, werr := w.Write([]byte(`{"error":"rate limited"}`)); werr != nil {
				t.Errorf("write 429 body: %v", werr)
			}
		}))
		defer srv.Close()

		stubGuard := &stubTTLRatelimitGuard{}
		mgr := NewWorkerManager(
			WithClock(hookClock),
			WithQuotaGuard(stubGuard),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(3, 600*time.Second, 60*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-429-cancel-cooldown"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-429-cancel",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, QuotaBucket: "openai-429-cancel"},
			ModelID:      "m-429",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		turnCtx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()
		doneCh := make(chan turnOut, 1)
		go func() {
			res, err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "rate limited"})
			doneCh <- turnOut{res: res, err: err}
		}()

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		select {
		case gotDelay := <-backoffEntered:
			if gotDelay != 30*time.Second {
				t.Fatalf("backoff delay = %s, want 30s", gotDelay)
			}
			cancelTurn()
		case <-waitTimer.C:
			t.Fatal("timed out waiting for 429 backoff sleep")
		}

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitTimer.C:
			t.Fatal("timed out waiting for canceled RunTurn result")
		}

		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("RunTurn err = %v, want context.Canceled", out.err)
		}
		ttlCalls, lastBucket, lastTTL, plainCalls := stubGuard.snapshot429()
		if ttlCalls != 1 || lastTTL != 30*time.Second || lastBucket != "openai-429-cancel" || plainCalls != 0 {
			t.Fatalf("Record429WithTTL = (calls=%d bucket=%q ttl=%s plainCalls=%d), want (1, %q, 30s, 0)",
				ttlCalls, lastBucket, lastTTL, plainCalls, "openai-429-cancel")
		}
	})

	t.Run("pre_header_activity_timeout_retries", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 15, 0, 0, time.UTC))
		var attempts atomic.Int32
		attempt1Entered := make(chan struct{})
		attempt2Entered := make(chan struct{})
		var a1Once, a2Once sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			n := attempts.Add(1)
			if n == 1 {
				a1Once.Do(func() { close(attempt1Entered) })
				<-r.Context().Done()
				return
			}
			a2Once.Do(func() { close(attempt2Entered) })
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "recovered-preheader"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens":     30,
					"completion_tokens": 5,
					"total_tokens":      35,
				},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(3, 600*time.Second, 10*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-pre-header-activity-timeout-retry"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-preheader-retry",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-preheader",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		doneCh := make(chan turnOut, 1)
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello"})
			doneCh <- turnOut{res: res, err: err}
		}()

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-attempt1Entered:
		case <-waitTimer.C:
			t.Fatal("timed out waiting for attempt 1 pre-header hang")
		}

		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		tickCh := ticker.C
		a2Ch := attempt2Entered
		var out turnOut
	waitPreHeader:
		for {
			select {
			case out = <-doneCh:
				break waitPreHeader
			case <-a2Ch:
				a2Ch = nil
				tickCh = nil
			case <-tickCh:
				fc.Advance(500 * time.Millisecond)
			case <-waitTimer.C:
				t.Fatal("timed out waiting for pre_header_activity_timeout_retries")
			}
		}

		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if out.res.AssistantText != "recovered-preheader" {
			t.Fatalf("AssistantText = %q, want %q", out.res.AssistantText, "recovered-preheader")
		}
		if out.res.Trace == nil || out.res.Trace.Usage == nil {
			t.Fatalf("res.Trace.Usage = nil, want exact usage from attempt 2 (trace=%+v)", out.res.Trace)
		}
		u := out.res.Trace.Usage
		if u.InputTokens != 30 || u.OutputTokens != 5 || u.TotalTokens != 35 {
			t.Fatalf("res.Trace.Usage = (in=%d out=%d total=%d), want (30, 5, 35)", u.InputTokens, u.OutputTokens, u.TotalTokens)
		}
	})
}

func TestPopulatePersistedACPRefModelMismatchAndRegisterSessionLocked(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 50, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithClock(fc))
	defer mgr.Shutdown(ctx)

	// 1. populatePersistedACPRef refuses hydration on model_id mismatch and hydrates on match.
	const sidDB = "s-populate-model-guard"
	seedSessionRow(t, store, sidDB, worktree, fc.Now().Unix())
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET engine_id = 'eng-model-guard', model_id = 'model-a', acp_session_ref = 'persisted-acp-ref-1' WHERE id = ?;`,
		sidDB,
	); err != nil {
		t.Fatalf("seed sessions row: %v", err)
	}

	cfgMismatch := SessionConfig{
		SessionID:  sidDB,
		EngineID:   "eng-model-guard",
		EngineSpec: config.EngineSpec{Kind: DefaultDriverKind, SupportsSessionLoad: true},
		ModelID:    "model-b",
	}
	mgr.populatePersistedACPRef(&cfgMismatch)
	if cfgMismatch.ACPSessionRef != "" {
		t.Fatalf("populatePersistedACPRef hydrated %q on model mismatch (db=model-a cfg=model-b), want empty", cfgMismatch.ACPSessionRef)
	}

	cfgMatch := SessionConfig{
		SessionID:  sidDB,
		EngineID:   "eng-model-guard",
		EngineSpec: config.EngineSpec{Kind: DefaultDriverKind, SupportsSessionLoad: true},
		ModelID:    "model-a",
	}
	mgr.populatePersistedACPRef(&cfgMatch)
	if cfgMatch.ACPSessionRef != "persisted-acp-ref-1" {
		t.Fatalf("populatePersistedACPRef = %q on matching engine+model, want %q", cfgMatch.ACPSessionRef, "persisted-acp-ref-1")
	}

	// 2. RegisterSession on a detached session (driver == nil) with a different ModelID
	// clears prior acpSessionID and frozenPrefixSHA256.
	const sidDetached = "s-detached-model-switch"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sidDetached,
		EngineID:      "eng-model-guard",
		EngineSpec:    config.EngineSpec{Kind: DefaultDriverKind, SupportsSessionLoad: true},
		ModelID:       "model-a",
		ACPSessionRef: "prior-acp-sid-99",
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("initial RegisterSession(%s): %v", sidDetached, err)
	}
	ms, err := mgr.getSession(sidDetached)
	if err != nil {
		t.Fatalf("getSession(%s): %v", sidDetached, err)
	}
	ms.mu.Lock()
	if ms.driver != nil || ms.acpSessionID != "prior-acp-sid-99" {
		ms.mu.Unlock()
		t.Fatalf("precondition failed: driver=%v acpSessionID=%q, want (nil, prior-acp-sid-99)", ms.driver, ms.acpSessionID)
	}
	ms.frozenPrefixSHA256 = "sha256-prior-frozen-prefix"
	ms.mu.Unlock()

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sidDetached,
		EngineID:      "eng-model-guard",
		EngineSpec:    config.EngineSpec{Kind: DefaultDriverKind, SupportsSessionLoad: true},
		ModelID:       "model-b",
		ACPSessionRef: "prior-acp-sid-99",
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("re-RegisterSession(%s) with different model: %v", sidDetached, err)
	}
	ms.mu.Lock()
	gotSID := ms.acpSessionID
	gotFrozen := ms.frozenPrefixSHA256
	gotModel := ms.cfg.ModelID
	ms.mu.Unlock()
	if gotSID != "" || gotFrozen != "" || gotModel != "model-b" {
		t.Fatalf("after detached ModelID switch: acpSessionID=%q frozenPrefixSHA256=%q model=%q, want (\"\", \"\", \"model-b\")",
			gotSID, gotFrozen, gotModel)
	}
}

func TestRunTurnNeverMarksFlowWorkerSessionErrored(t *testing.T) {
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

	fc := config.NewFakeClock(time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC))
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		id         string
		source     string
		flowNodeID *string
		wantState  string
		wantErrSum bool
	}{
		{id: "s-flow-both", source: "flow", flowNodeID: strPtr("n1"), wantState: "running", wantErrSum: false},
		{id: "s-flow-src-only", source: "flow", flowNodeID: nil, wantState: "running", wantErrSum: false},
		{id: "s-flow-node-only", source: "web", flowNodeID: strPtr("n2"), wantState: "running", wantErrSum: false},
		{id: "s-web-normal", source: "web", flowNodeID: nil, wantState: "errored", wantErrSum: true},
		{id: "s-web-blank-node", source: "web", flowNodeID: strPtr("   "), wantState: "errored", wantErrSum: true},
	}
	for _, tc := range cases {
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                tc.id,
			FlowNodeID:        tc.flowNodeID,
			Title:             tc.id,
			Source:            tc.source,
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      tmp,
			RoleID:            "implementer",
			EngineID:          "eng-stub",
			ModelID:           "m1",
			BehaviorProfileID: "default",
			AttentionState:    "running",
			UpdatedAt:         fc.Now().Unix(),
		}); err != nil {
			t.Fatalf("InsertSession(%s): %v", tc.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ? WHERE id = ?;`,
			"seeded-acp-ref-"+tc.id, "seeded-frozen-sha-"+tc.id, tc.id,
		); err != nil {
			t.Fatalf("seed acp_session_ref/frozen_prefix_sha256(%s): %v", tc.id, err)
		}
	}

	const failMsg = "non-retryable transport failure"
	drv := &stubInlineDriver{
		promptErr: errors.New(failMsg),
		clock:     fc,
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	for _, tc := range cases {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    tc.id,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub"},
			ModelID:      "m1",
			WorktreePath: tmp,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", tc.id, err)
		}
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: tc.id, TurnSeq: 1, UserPrompt: "go"}); err == nil {
			t.Fatalf("expected RunTurn(%s) to fail", tc.id)
		}
	}

	for _, tc := range cases {
		var (
			gotState     string
			gotSummary   sql.NullString
			gotACPRef    sql.NullString
			gotFrozenSHA sql.NullString
		)
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT attention_state, attention_summary, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`,
			tc.id,
		).Scan(&gotState, &gotSummary, &gotACPRef, &gotFrozenSHA); err != nil {
			t.Fatalf("query session %s: %v", tc.id, err)
		}
		if gotState != tc.wantState {
			t.Errorf("session %s (source=%q flow_node_id=%v): attention_state = %q, want %q",
				tc.id, tc.source, tc.flowNodeID, gotState, tc.wantState)
		}
		if tc.wantErrSum {
			if !gotSummary.Valid || !strings.Contains(gotSummary.String, failMsg) {
				t.Errorf("session %s: attention_summary = %+v, want non-null substring %q", tc.id, gotSummary, failMsg)
			}
		} else if gotSummary.Valid {
			t.Errorf("session %s: attention_summary = %q, want NULL", tc.id, gotSummary.String)
		}
		if gotACPRef.Valid {
			t.Errorf("session %s: acp_session_ref = %q, want NULL after failed turn", tc.id, gotACPRef.String)
		}
		if gotFrozenSHA.Valid {
			t.Errorf("session %s: frozen_prefix_sha256 = %q, want NULL after failed turn", tc.id, gotFrozenSHA.String)
		}
	}
}

func TestRunTurnTimeoutStartsAfterSubprocessPermitAcquisition(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	const turnTimeout = 30 * time.Second

	hold0Entered, releaseHold0 := make(chan struct{}), make(chan struct{})
	hold1Entered, releaseHold1 := make(chan struct{}), make(chan struct{})
	queuedEntered, releaseQueued := make(chan struct{}), make(chan struct{})
	timeoutEntered := make(chan struct{})
	var queuedPromptDL, queuedErrBefore, queuedErrAfter atomic.Value
	var mgr *WorkerManager

	drivers := map[string]*funcDriver{
		"s-hold-0": {
			clock: fc,
			onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				close(hold0Entered)
				<-releaseHold0
				return SessionPromptResult{Text: "hold0-ok", StopReason: "end_turn"}, nil
			},
		},
		"s-hold-1": {
			clock: fc,
			onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				close(hold1Entered)
				<-releaseHold1
				return SessionPromptResult{Text: "hold1-ok", StopReason: "end_turn"}, nil
			},
		},
		"s-queued": {
			clock: fc,
			onPrompt: func(pctx context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				if pctx.Err() != nil {
					queuedErrBefore.Store(pctx.Err().Error())
				} else {
					queuedErrBefore.Store("")
				}
				if ms, err := mgr.getSession("s-queued"); err == nil {
					ms.mu.Lock()
					queuedPromptDL.Store(ms.turnDeadline)
					ms.mu.Unlock()
				}
				close(queuedEntered)
				<-releaseQueued
				if pctx.Err() != nil {
					queuedErrAfter.Store(pctx.Err().Error())
				} else {
					queuedErrAfter.Store("")
				}
				return SessionPromptResult{Text: "queued-ok", StopReason: "end_turn"}, nil
			},
		},
		"s-timeout": {
			clock: fc,
			onPrompt: func(pctx context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				close(timeoutEntered)
				<-pctx.Done()
				return SessionPromptResult{}, pctx.Err()
			},
		},
	}

	mgr = NewWorkerManager(
		WithClock(fc),
		WithMaxConcurrentSubprocesses(2),
		WithDriverFactory("stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			d, ok := drivers[cfg.SessionID]
			if !ok {
				return nil, fmt.Errorf("unexpected session %s", cfg.SessionID)
			}
			return d, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	for _, s := range []struct {
		sid, eng string
		depth    int
	}{
		{"s-hold-0", "eng-hold-0", 0},
		{"s-hold-1", "eng-hold-1", 1},
		{"s-queued", "eng-queued", 1},
		{"s-timeout", "eng-timeout", 1},
	} {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID: s.sid, EngineID: s.eng, EngineSpec: config.EngineSpec{Kind: "stub"},
			ModelID: "m1", Profile: defaultProfile(), WorktreePath: worktree,
			RuntimeDir: runtimeDir, SubprocessDepth: s.depth,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", s.sid, err)
		}
	}

	type turnOut struct {
		res TurnResult
		err error
	}
	waitSignal := func(ch <-chan struct{}, label string) {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	waitWaiters := func(want int) {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		tk := time.NewTicker(time.Millisecond)
		defer tk.Stop()
		for {
			mgr.subprocSem.mu.Lock()
			n := len(mgr.subprocSem.waiters)
			mgr.subprocSem.mu.Unlock()
			if n == want {
				return
			}
			select {
			case <-tk.C:
			case <-timer.C:
				t.Fatalf("timed out waiting for %d subprocess waiter(s), got %d", want, n)
			}
		}
	}

	hold0Done := make(chan turnOut, 1)
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-hold-0", TurnSeq: 1, UserPrompt: "hold 0"})
		hold0Done <- turnOut{res: res, err: err}
	}()
	waitSignal(hold0Entered, "hold0Entered")

	hold1Done := make(chan turnOut, 1)
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-hold-1", TurnSeq: 1, UserPrompt: "hold 1"})
		hold1Done <- turnOut{res: res, err: err}
	}()
	waitSignal(hold1Entered, "hold1Entered")

	// Semaphore saturated (2/2 permits in use); queue depth=1 turn with TurnTimeout=30s.
	var queuedStartCalls atomic.Int32
	queuedStartCh := make(chan time.Time, 2)
	queuedDone := make(chan turnOut, 1)
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID: "s-queued", TurnSeq: 1, UserPrompt: "queued task", TurnTimeout: turnTimeout,
			OnTurnExecutionStart: func(dl time.Time) {
				queuedStartCalls.Add(1)
				queuedStartCh <- dl
			},
		})
		queuedDone <- turnOut{res: res, err: err}
	}()
	waitWaiters(1)

	// Advance clock by 3x TurnTimeout while queued; must NOT time out or fire OnTurnExecutionStart.
	fc.Advance(3 * turnTimeout)
	select {
	case out := <-queuedDone:
		t.Fatalf("queued turn returned prematurely while waiting for permit: res=%+v err=%v", out.res, out.err)
	case dl := <-queuedStartCh:
		t.Fatalf("OnTurnExecutionStart fired prematurely while queued with deadline=%v", dl)
	default:
	}
	if got := queuedStartCalls.Load(); got != 0 {
		t.Fatalf("OnTurnExecutionStart called %d time(s) while queued, want 0", got)
	}
	mgr.subprocSem.mu.Lock()
	stillWaiting := len(mgr.subprocSem.waiters)
	mgr.subprocSem.mu.Unlock()
	if stillWaiting != 1 {
		t.Fatalf("subprocess waiters after queued clock advance = %d, want 1", stillWaiting)
	}

	// Release holder 1; s-queued acquires permit, fires OnTurnExecutionStart, and completes cleanly.
	wantQueuedDL := fc.Now().Add(turnTimeout)
	close(releaseHold1)
	if out := <-hold1Done; out.err != nil {
		t.Fatalf("s-hold-1 RunTurn failed: %v", out.err)
	}
	startTimer := time.NewTimer(5 * time.Second)
	var gotQueuedDL time.Time
	select {
	case gotQueuedDL = <-queuedStartCh:
		startTimer.Stop()
	case <-startTimer.C:
		t.Fatal("timed out waiting for s-queued OnTurnExecutionStart after permit release")
	}
	if queuedStartCalls.Load() != 1 || gotQueuedDL.IsZero() || !gotQueuedDL.Equal(wantQueuedDL) {
		t.Fatalf("OnTurnExecutionStart = (calls=%d dl=%v), want (1, %v)", queuedStartCalls.Load(), gotQueuedDL, wantQueuedDL)
	}
	waitSignal(queuedEntered, "queuedEntered")
	if storedDL, _ := queuedPromptDL.Load().(time.Time); !storedDL.Equal(wantQueuedDL) {
		t.Fatalf("ms.turnDeadline during execution = %v, want %v", storedDL, wantQueuedDL)
	}

	fc.Advance(20 * time.Second)
	close(releaseQueued)
	if out := <-queuedDone; out.err != nil || out.res.AssistantText != "queued-ok" {
		t.Fatalf("s-queued RunTurn = (%q, %v), want (\"queued-ok\", nil)", out.res.AssistantText, out.err)
	}
	if e, _ := queuedErrBefore.Load().(string); e != "" {
		t.Fatalf("s-queued prompt ctx err on entry = %q, want empty", e)
	}
	if e, _ := queuedErrAfter.Load().(string); e != "" {
		t.Fatalf("s-queued prompt ctx err after 20s = %q, want empty", e)
	}

	close(releaseHold0)
	if out := <-hold0Done; out.err != nil {
		t.Fatalf("s-hold-0 RunTurn failed: %v", out.err)
	}

	// Exceeding TurnTimeout AFTER acquiring a permit must return context.DeadlineExceeded.
	timeoutStartCh := make(chan time.Time, 1)
	timeoutDone := make(chan turnOut, 1)
	wantTimeoutDL := fc.Now().Add(turnTimeout)
	go func() {
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID: "s-timeout", TurnSeq: 1, UserPrompt: "exceed post-permit timeout", TurnTimeout: turnTimeout,
			OnTurnExecutionStart: func(dl time.Time) { timeoutStartCh <- dl },
		})
		timeoutDone <- turnOut{res: res, err: err}
	}()
	waitSignal(timeoutEntered, "timeoutEntered")
	if gotDL := <-timeoutStartCh; gotDL.IsZero() || !gotDL.Equal(wantTimeoutDL) {
		t.Fatalf("s-timeout OnTurnExecutionStart deadline = %v, want %v", gotDL, wantTimeoutDL)
	}
	fc.Advance(turnTimeout)
	timeoutTimer := time.NewTimer(5 * time.Second)
	defer timeoutTimer.Stop()
	var timeoutOut turnOut
	select {
	case timeoutOut = <-timeoutDone:
	case <-timeoutTimer.C:
		t.Fatal("timed out waiting for s-timeout RunTurn to return DeadlineExceeded")
	}
	if !errors.Is(timeoutOut.err, context.DeadlineExceeded) || errors.Is(timeoutOut.err, context.Canceled) {
		t.Fatalf("s-timeout RunTurn err = %v, want context.DeadlineExceeded (not Canceled)", timeoutOut.err)
	}
	if ctx.Err() != nil {
		t.Fatalf("parent ctx unexpectedly done: %v", ctx.Err())
	}
}

// countSteerQueueFiles returns how many unconsumed <acpSessionID>.queue artifacts remain
// under steerDir. It is the leak assertion for the StopSession / Steer atomicity tests.
func countSteerQueueFiles(t *testing.T, steerDir string) int {
	t.Helper()
	entries, err := os.ReadDir(steerDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("read steer dir %s: %v", steerDir, err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".queue") {
			n++
		}
	}
	return n
}

// Wave 2: the SIGTERM grace must stay strictly below the StopSession SLA so a worker that
// ignores SIGTERM is still escalated to SIGKILL and reaped inside the documented 2.5s budget.
func TestWave2SIGTERMGraceStrictlyBelowStopSLA(t *testing.T) {
	if DefaultSIGTERMGrace <= 0 {
		t.Fatalf("DefaultSIGTERMGrace = %v, want > 0", DefaultSIGTERMGrace)
	}
	if DefaultStopSLA <= 0 {
		t.Fatalf("DefaultStopSLA = %v, want > 0", DefaultStopSLA)
	}
	if !(DefaultSIGTERMGrace < DefaultStopSLA) {
		t.Fatalf("DefaultSIGTERMGrace = %v, want strictly less than DefaultStopSLA = %v", DefaultSIGTERMGrace, DefaultStopSLA)
	}
	// The remaining budget has to cover SIGKILL escalation plus reap, not just the grace.
	if slack := DefaultStopSLA - DefaultSIGTERMGrace; slack < 200*time.Millisecond {
		t.Fatalf("StopSession slack after SIGTERM grace = %v, want >= 200ms for SIGKILL escalation and reap", slack)
	}
}

// Wave 2: TurnController step budget, one-shot 80% advisory, fail-closed exhaustion,
// exempt swarm board tools, soft-deadline pre-warning plus wrap-up gate, and monotonic
// high-water usage accounting must all agree.
func TestWave2TurnControllerBudgetWarnExhaustExemptWrapUpAndUsage(t *testing.T) {
	base := time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC)
	now := base
	ctl := NewTurnController(TurnBudget{
		MaxToolSteps:  5,
		Deadline:      base.Add(100 * time.Second),
		WrapUpMargin:  20 * time.Second,
		IsSwarmWorker: true,
		Now:           func() time.Time { return now },
	})

	// BudgetActive is gated on IsSwarmWorker; a non-worker turn must never be gated.
	idle := NewTurnController(TurnBudget{MaxToolSteps: 5, Deadline: base.Add(100 * time.Second), WrapUpMargin: 20 * time.Second})
	if idle.BudgetActive() {
		t.Fatal("BudgetActive() = true for a non-swarm-worker turn, want false")
	}
	if !ctl.BudgetActive() {
		t.Fatal("BudgetActive() = false for a swarm worker with a step budget, want true")
	}
	if got := ctl.EffectiveMaxSteps(false); got != 5 {
		t.Fatalf("EffectiveMaxSteps(false) = %d, want 5", got)
	}

	// Steps 1..3 charge silently: 3 of 5 is below the 4/5 (80%) advisory threshold and is
	// not the final step.
	for i := 1; i <= 3; i++ {
		allowed, reason := ctl.CheckToolStep("ace_shell")
		if !allowed {
			t.Fatalf("CheckToolStep step %d denied: %s", i, reason)
		}
		if got := ctl.ToolSteps(); got != i {
			t.Fatalf("ToolSteps after step %d = %d, want %d", i, got, i)
		}
		if notices := ctl.TakeNotices(); len(notices) != 0 {
			t.Fatalf("unexpected notices after step %d: %v", i, notices)
		}
	}

	// Step 4 crosses the 80% threshold AND is the final step: both advisories fire exactly once.
	if allowed, reason := ctl.CheckToolStep("ace_shell"); !allowed {
		t.Fatalf("CheckToolStep step 4 denied: %s", reason)
	}
	notices := ctl.TakeNotices()
	if len(notices) != 2 {
		t.Fatalf("notices after step 4 = %v, want 2 (80%% advisory + final-step advisory)", notices)
	}
	if !strings.Contains(notices[0], "4 of 5 tool steps used") {
		t.Fatalf("80%% advisory = %q, want it to report 4 of 5 tool steps", notices[0])
	}
	if !strings.Contains(notices[1], "1 final step remaining") {
		t.Fatalf("final-step advisory = %q, want it to report one remaining step", notices[1])
	}
	if again := ctl.TakeNotices(); len(again) != 0 {
		t.Fatalf("TakeNotices is not one-shot: second drain returned %v", again)
	}

	// Step 5 is the last permitted step.
	if allowed, reason := ctl.CheckToolStep("ace_shell"); !allowed {
		t.Fatalf("CheckToolStep step 5 denied: %s", reason)
	}
	// Step 6 is fail-closed: the budget is spent and no further charge is recorded.
	allowed, reason := ctl.CheckToolStep("ace_shell")
	if allowed {
		t.Fatal("CheckToolStep past budget allowed, want fail-closed denial")
	}
	if !strings.Contains(reason, "max_tool_steps (5) reached") {
		t.Fatalf("exhaustion reason = %q, want it to report max_tool_steps (5) reached", reason)
	}
	if got := ctl.ToolSteps(); got != 5 {
		t.Fatalf("ToolSteps after denial = %d, want 5 (denied calls must not be charged)", got)
	}

	// Exempt swarm board tools stay allowed after exhaustion, are never charged, and match
	// both the bare and MCP-namespaced spellings.
	for _, tool := range []string{"ace_swarm_post", "ace_swarm_board", "mcp__swarm__ace_swarm_post", "MCP__SWARM__ACE_SWARM_BOARD"} {
		ok, why := ctl.CheckToolStep(tool)
		if !ok {
			t.Fatalf("exempt tool %q denied after exhaustion: %s", tool, why)
		}
	}
	if got := ctl.ToolSteps(); got != 5 {
		t.Fatalf("ToolSteps after exempt tools = %d, want 5 (exempt tools are never charged)", got)
	}

	// Soft deadline: 55s of the 100s budget consumed leaves 45s, still outside the 2x
	// pre-warning window (40s), so nothing fires yet.
	now = base.Add(55 * time.Second)
	if triggered, rem := ctl.CheckSoftDeadline(now); triggered || rem != 0 {
		t.Fatalf("CheckSoftDeadline at 45s remaining = (%v, %d), want (false, 0)", triggered, rem)
	}
	if ctl.InWrapUp() {
		t.Fatal("InWrapUp() = true at 45s remaining, want false")
	}
	if n := ctl.TakeNotices(); len(n) != 0 {
		t.Fatalf("unexpected notices at 45s remaining: %v", n)
	}

	// 65s consumed leaves 35s: inside the 2x pre-warning window but above the wrap-up
	// margin, so a one-shot pre-warning is queued and wrap-up has NOT opened.
	now = base.Add(65 * time.Second)
	if triggered, rem := ctl.CheckSoftDeadline(now); triggered || rem != 0 {
		t.Fatalf("CheckSoftDeadline at 35s remaining = (%v, %d), want (false, 0)", triggered, rem)
	}
	if ctl.InWrapUp() {
		t.Fatal("InWrapUp() = true at 35s remaining, want false")
	}
	preWarn := ctl.TakeNotices()
	if len(preWarn) != 1 || !strings.Contains(preWarn[0], "~35s remaining") {
		t.Fatalf("soft-deadline pre-warning = %v, want one notice reporting ~35s remaining", preWarn)
	}
	if again := ctl.TakeNotices(); len(again) != 0 {
		t.Fatalf("soft-deadline pre-warning is not one-shot: second drain returned %v", again)
	}

	// 85s consumed leaves 15s: the wrap-up window is open and every non-exempt tool is
	// denied with the wrap-up reason, while ace_swarm_post remains allowed.
	now = base.Add(85 * time.Second)
	triggered, rem := ctl.CheckSoftDeadline(now)
	if !triggered || rem != 15 {
		t.Fatalf("CheckSoftDeadline at 15s remaining = (%v, %d), want (true, 15)", triggered, rem)
	}
	if !ctl.InWrapUp() {
		t.Fatal("InWrapUp() = false after the wrap-up gate fired")
	}
	if allowed, why := ctl.CheckToolStep("ace_edit"); allowed {
		t.Fatalf("CheckToolStep in wrap-up allowed ace_edit (reason %q), want denial", why)
	} else if !strings.Contains(why, "time budget wrap-up (15s remaining)") {
		t.Fatalf("wrap-up denial reason = %q, want it to report the wrap-up window", why)
	}
	if allowed, why := ctl.CheckToolStep("ace_swarm_post"); !allowed {
		t.Fatalf("ace_swarm_post denied during wrap-up: %s", why)
	}
	if !ctl.IsWrapUpAllowedTool("ace_swarm_post") || !ctl.IsWrapUpAllowedTool("mcp__swarm__ace_swarm_post") {
		t.Fatal("IsWrapUpAllowedTool rejected ace_swarm_post (bare or namespaced), want allowed")
	}
	if ctl.IsWrapUpAllowedTool("ace_swarm_board") {
		t.Fatal("IsWrapUpAllowedTool accepted ace_swarm_board during wrap-up, want denied")
	}

	// Monotonic high-water usage: additive reports accumulate, and zero, negative,
	// duplicated, or out-of-order reports can never move the totals backwards.
	tot := ctl.RecordUsage(100, 40, 10, 0.5)
	want := TurnUsageTotals{InputTokens: 100, OutputTokens: 40, CachedReadTokens: 10, TotalTokens: 140, CostUSD: 0.5}
	if tot != want {
		t.Fatalf("RecordUsage after first report = %+v, want %+v", tot, want)
	}
	tot = ctl.RecordUsage(50, 10, 5, 0.25)
	want = TurnUsageTotals{InputTokens: 150, OutputTokens: 50, CachedReadTokens: 15, TotalTokens: 200, CostUSD: 0.75}
	if tot != want {
		t.Fatalf("RecordUsage after second report = %+v, want %+v", tot, want)
	}
	if tot.TotalTokens != tot.InputTokens+tot.OutputTokens {
		t.Fatalf("TotalTokens = %d, want InputTokens+OutputTokens = %d", tot.TotalTokens, tot.InputTokens+tot.OutputTokens)
	}
	tot = ctl.RecordUsage(-500, -500, -500, -9.0)
	if tot != want {
		t.Fatalf("RecordUsage with negative deltas regressed to %+v, want %+v", tot, want)
	}
	tot = ctl.RecordUsage(0, 0, 0, 0)
	if tot != want {
		t.Fatalf("RecordUsage with zero deltas changed totals to %+v, want %+v", tot, want)
	}
	if snap := ctl.Usage(); snap != want {
		t.Fatalf("Usage() = %+v, want %+v (must match the last reconciled totals)", snap, want)
	}

	// ResetSteps clears the step budget and its one-shot advisories for a retried attempt
	// while preserving the turn's usage totals.
	ctl.ResetSteps()
	if got := ctl.ToolSteps(); got != 0 {
		t.Fatalf("ToolSteps after ResetSteps = %d, want 0", got)
	}
	if got := ctl.Usage(); got != want {
		t.Fatalf("Usage() after ResetSteps = %+v, want %+v (usage must survive a retry)", got, want)
	}
	if allowed, reason := ctl.CheckToolStep("ace_shell"); allowed {
		t.Fatal("CheckToolStep allowed a step while the wrap-up window is still open, want denial")
	} else if !strings.Contains(reason, "time budget wrap-up") {
		t.Fatalf("post-reset denial reason = %q, want the wrap-up window to still gate the turn", reason)
	}
}

// Wave 2: StopSession and Steer are serialized by ms.steerMu, so once the stop window is
// open a concurrent Steer aborts with ErrSessionStopping instead of inserting a rogue
// prompt_queue row or writing an orphaned .queue file after the driver was detached.
func TestWave2ConcurrentStopSessionVsSteerAtomicity(t *testing.T) {
	ctx := context.Background()
	prof := defaultProfile()

	t.Run("steer-during-open-stop-window", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)
		steerDir := filepath.Join(runtimeDir, "steer")
		sid := "s-w2-stop-window"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		promptEntered := make(chan struct{})
		releasePrompt := make(chan struct{})
		driverTouched := make(chan struct{})
		var promptOnce, touchOnce sync.Once
		drv := &funcDriver{
			clock: fc,
			onSteer: func(sctx context.Context, acpSID, text string) (bool, error) {
				if err := EnqueueSteer(sctx, steerDir, acpSID, text); err != nil {
					return false, err
				}
				return true, nil
			},
			onCancel: func(string) error {
				touchOnce.Do(func() { close(driverTouched) })
				return nil
			},
			onClose: func() { touchOnce.Do(func() { close(driverTouched) }) },
			onPrompt: func(_ context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
				promptOnce.Do(func() { close(promptEntered) })
				<-releasePrompt
				return SessionPromptResult{Text: "canceled", StopReason: "cancelled"}, nil
			},
		}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-stub",
			EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
			ModelID:      "m1",
			Profile:      prof,
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			SteerDir:     steerDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}

		turnDone := make(chan error, 1)
		go func() {
			_, terr := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "work"})
			turnDone <- terr
		}()
		select {
		case <-promptEntered:
		case <-time.After(10 * time.Second):
			t.Fatal("turn never reached the prompt")
		}

		stopDone := make(chan error, 1)
		go func() { stopDone <- mgr.StopSession(ctx, sid) }()

		// StopSession opens the stop window and detaches the driver BEFORE it touches the
		// driver, so observing the driver teardown proves the window is already open.
		select {
		case <-driverTouched:
		case <-time.After(10 * time.Second):
			t.Fatal("StopSession never reached driver teardown")
		}

		dr, serr := mgr.Steer(ctx, sid, "steer during stop")
		if !errors.Is(serr, ErrSessionStopping) {
			t.Fatalf("Steer during the stop window = (%+v, %v), want ErrSessionStopping", dr, serr)
		}
		if dr.Mode != "" || dr.QueueID != "" {
			t.Fatalf("Steer during the stop window returned a delivery result %+v, want the zero value", dr)
		}

		var rows int
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sid).Scan(&rows); err != nil {
			t.Fatalf("count prompt_queue rows: %v", err)
		}
		if rows != 0 {
			t.Fatalf("prompt_queue rows during the stop window = %d, want 0 (rogue insert)", rows)
		}
		if leaked := countSteerQueueFiles(t, steerDir); leaked != 0 {
			t.Fatalf("leaked .queue files during the stop window = %d, want 0", leaked)
		}

		close(releasePrompt)
		select {
		case serr := <-stopDone:
			if serr != nil {
				t.Fatalf("StopSession returned %v, want nil", serr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("StopSession never returned after the turn unwound")
		}
		select {
		case terr := <-turnDone:
			// StopSession cancels the turn context, so context.Canceled is the expected outcome.
			if terr != nil && !errors.Is(terr, context.Canceled) {
				t.Fatalf("RunTurn returned %v after the stop, want nil or context.Canceled", terr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("RunTurn never returned after the stop")
		}
		if leaked := countSteerQueueFiles(t, steerDir); leaked != 0 {
			t.Fatalf("leaked .queue files after StopSession = %d, want 0", leaked)
		}
	})

	t.Run("concurrent-stop-and-steer-storm", func(t *testing.T) {
		const iterations = 4
		const steerers = 8

		for iter := 0; iter < iterations; iter++ {
			base, runtimeDir, worktree := newIsolatedEnv(t)
			fc := config.NewFakeClock(time.Date(2026, 12, 2, 4, iter, 0, 0, time.UTC))
			store, bs := openACPStore(t, base, fc)
			steerDir := filepath.Join(runtimeDir, "steer")
			sid := fmt.Sprintf("s-w2-storm-%d", iter)
			seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

			promptEntered := make(chan struct{})
			var promptOnce sync.Once
			drv := &funcDriver{
				clock: fc,
				onSteer: func(sctx context.Context, acpSID, text string) (bool, error) {
					if err := EnqueueSteer(sctx, steerDir, acpSID, text); err != nil {
						return false, err
					}
					return true, nil
				},
				onPrompt: func(pctx context.Context, _ string, _ []PromptContentBlock, _ int) (SessionPromptResult, error) {
					promptOnce.Do(func() { close(promptEntered) })
					<-pctx.Done()
					return SessionPromptResult{Text: "cancelled", StopReason: "cancelled"}, nil
				},
			}
			mgr := NewWorkerManager(
				WithStore(store),
				WithBlobStore(bs),
				WithClock(fc),
				WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
					return drv, nil
				}),
			)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     "eng-stub",
				EngineSpec:   config.EngineSpec{Kind: "stub", SupportsMidTurnSteer: true},
				ModelID:      "m1",
				Profile:      prof,
				WorktreePath: worktree,
				RuntimeDir:   runtimeDir,
				SteerDir:     steerDir,
			}); err != nil {
				t.Fatalf("iter %d: RegisterSession(%s): %v", iter, sid, err)
			}

			turnDone := make(chan error, 1)
			go func() {
				_, terr := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "work"})
				turnDone <- terr
			}()
			select {
			case <-promptEntered:
			case <-time.After(10 * time.Second):
				t.Fatalf("iter %d: turn never reached the prompt", iter)
			}

			var (
				ledgerMu     sync.Mutex
				stopFinished bool
				queueResults int
				rogueQueue   int
				badErrors    []error
			)
			var wg sync.WaitGroup
			for i := 0; i < steerers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					dr, serr := mgr.Steer(ctx, sid, "concurrent steer")
					ledgerMu.Lock()
					defer ledgerMu.Unlock()
					switch {
					case serr == nil && dr.Mode == "queue":
						// A queue insert is only legitimate once the stop window has closed.
						if !stopFinished {
							rogueQueue++
						}
						queueResults++
					case serr != nil && !errors.Is(serr, ErrSessionStopping):
						badErrors = append(badErrors, serr)
					}
				}()
			}

			if serr := mgr.StopSession(ctx, sid); serr != nil {
				t.Fatalf("iter %d: StopSession returned %v, want nil", iter, serr)
			}
			ledgerMu.Lock()
			stopFinished = true
			ledgerMu.Unlock()

			wg.Wait()
			select {
			case terr := <-turnDone:
				// StopSession cancels the turn context, so context.Canceled is the expected outcome.
				if terr != nil && !errors.Is(terr, context.Canceled) {
					t.Fatalf("iter %d: RunTurn returned %v after the stop, want nil or context.Canceled", iter, terr)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("iter %d: RunTurn never returned after the stop", iter)
			}

			if len(badErrors) > 0 {
				t.Fatalf("iter %d: unexpected Steer errors during the storm: %v", iter, badErrors)
			}
			if rogueQueue != 0 {
				t.Fatalf("iter %d: %d rogue prompt_queue inserts while the stop window was open, want 0", iter, rogueQueue)
			}

			var rows int
			if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sid).Scan(&rows); err != nil {
				t.Fatalf("iter %d: count prompt_queue rows: %v", iter, err)
			}
			if rows != queueResults {
				t.Fatalf("iter %d: prompt_queue rows = %d, want %d (exactly the queue-mode Steer results)", iter, rows, queueResults)
			}
			if leaked := countSteerQueueFiles(t, steerDir); leaked != 0 {
				t.Fatalf("iter %d: leaked .queue files after StopSession = %d, want 0", iter, leaked)
			}
		}
	})
}

// TestOpenAIHTTPActModeOrderedParallelGroupBatching proves that in Act mode a mixed
// batch [ace_search, ace_read, ace_search, ace_edit] executes the three read/search
// calls genuinely concurrently (barrier-synchronized, zero sleeps) while ace_edit acts
// as a strict ordering barrier that only starts after all three finished, and that the
// tool messages sent back to the model keep the exact original call order.
func TestOpenAIHTTPActModeOrderedParallelGroupBatching(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var reqMu sync.Mutex
	var reqs []capturedOpenAIReq
	var callIdx atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		reqMu.Lock()
		reqs = append(reqs, creq)
		reqMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if callIdx.Add(1) == 1 {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"tool_calls": []any{
						map[string]any{"index": 0, "id": "call_act_0", "type": "function", "function": map[string]any{"name": "ace_search", "arguments": "{\"query\":\"foo\"}"}},
						map[string]any{"index": 1, "id": "call_act_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": "{\"path\":\"a.go\"}"}},
						map[string]any{"index": 2, "id": "call_act_2", "type": "function", "function": map[string]any{"name": "ace_search", "arguments": "{\"query\":\"bar\"}"}},
						map[string]any{"index": 3, "id": "call_act_3", "type": "function", "function": map[string]any{"name": "ace_edit", "arguments": "{\"path\":\"a.go\"}"}},
					},
				}, "finish_reason": "tool_calls"}},
			})
			writeOpenAISSEDone(t, w, flusher)
			return
		}
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "act-batch-done"}, "finish_reason": "stop"}},
		})
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	// The three read/search calls rendezvous on a closed-channel barrier: none of them can
	// return until all three are simultaneously in flight, so any serialization deadlocks
	// into the turn context deadline instead of passing silently.
	readRelease := make(chan struct{})
	var startedReads atomic.Int32
	var finishedReads atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var editSawReadsInFlight atomic.Int32
	var editStartedEarly atomic.Bool
	var orderMu sync.Mutex
	var order []string

	mgr := NewWorkerManager(
		WithClock(fc),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(tctx context.Context, _, _, toolName string, rawArgs json.RawMessage) (mcp.CallToolResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if toolName == "ace_edit" {
				if finishedReads.Load() != 3 {
					editStartedEarly.Store(true)
				}
				editSawReadsInFlight.Store(inFlight.Load() - 1)
				inFlight.Add(-1)
				orderMu.Lock()
				order = append(order, "start:ace_edit", "end:ace_edit")
				orderMu.Unlock()
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "result:ace_edit"}}}, nil
			}
			orderMu.Lock()
			order = append(order, "start:"+toolName)
			orderMu.Unlock()
			if startedReads.Add(1) == 3 {
				close(readRelease)
			}
			select {
			case <-readRelease:
			case <-tctx.Done():
				inFlight.Add(-1)
				return mcp.CallToolResult{}, tctx.Err()
			}
			inFlight.Add(-1)
			finishedReads.Add(1)
			orderMu.Lock()
			order = append(order, "end:"+toolName)
			orderMu.Unlock()
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "result:" + toolName + ":" + string(rawArgs)}}}, nil
		}),
	)
	defer mgr.Shutdown(context.Background())

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-openai-act-batch",
		EngineID:     "openai-act-batch",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "m-act-batch",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-act-batch", TurnSeq: 1, UserPrompt: "search then edit"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.AssistantText != "act-batch-done" || res.ToolCalls != 4 {
		t.Fatalf("TurnResult = (%q, tools=%d), want (act-batch-done, 4)", res.AssistantText, res.ToolCalls)
	}
	if got := maxInFlight.Load(); got != 3 {
		t.Fatalf("max concurrent read/search tools = %d, want 3 (proves the 3-call group ran concurrently)", got)
	}
	if editStartedEarly.Load() {
		t.Fatalf("ace_edit started before all 3 read/search calls finished (finished=%d)", finishedReads.Load())
	}
	if got := editSawReadsInFlight.Load(); got != 0 {
		t.Fatalf("read/search calls still in flight when ace_edit started = %d, want 0", got)
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if len(gotOrder) != 8 {
		t.Fatalf("execution order length = %d, want 8 (%v)", len(gotOrder), gotOrder)
	}
	wantTail := []string{"start:ace_edit", "end:ace_edit"}
	if !reflect.DeepEqual(gotOrder[6:], wantTail) {
		t.Fatalf("ace_edit did not run strictly last: order = %v, want tail %v", gotOrder, wantTail)
	}
	readStarts, readEnds := 0, 0
	for _, ev := range gotOrder[:6] {
		switch {
		case strings.HasPrefix(ev, "start:"):
			readStarts++
		case strings.HasPrefix(ev, "end:"):
			readEnds++
		}
	}
	if readStarts != 3 || readEnds != 3 {
		t.Fatalf("read/search start/end counts = (%d, %d), want (3, 3) from %v", readStarts, readEnds, gotOrder)
	}

	reqMu.Lock()
	gotReqs := append([]capturedOpenAIReq(nil), reqs...)
	reqMu.Unlock()
	if len(gotReqs) != 2 {
		t.Fatalf("HTTP calls = %d, want 2", len(gotReqs))
	}
	var toolIDs, toolContents []string
	for _, m := range gotReqs[1].Messages {
		if mustUnmarshalJSONString(t, m["role"]) == "tool" {
			toolIDs = append(toolIDs, mustUnmarshalJSONString(t, m["tool_call_id"]))
			toolContents = append(toolContents, mustUnmarshalJSONString(t, m["content"]))
		}
	}
	wantIDs := []string{"call_act_0", "call_act_1", "call_act_2", "call_act_3"}
	if !reflect.DeepEqual(toolIDs, wantIDs) {
		t.Fatalf("tool message order = %v, want %v", toolIDs, wantIDs)
	}
	wantContents := []string{
		"result:ace_search:{\"query\":\"foo\"}",
		"result:ace_read:{\"path\":\"a.go\"}",
		"result:ace_search:{\"query\":\"bar\"}",
		"result:ace_edit",
	}
	if !reflect.DeepEqual(toolContents, wantContents) {
		t.Fatalf("tool message contents = %v, want %v", toolContents, wantContents)
	}
}

// TestIsParallelSafeOpenAIToolMatrix pins the parallel-safety classification that drives
// ordered parallel-group batching in both Ask/Plan and Act modes.
func TestIsParallelSafeOpenAIToolMatrix(t *testing.T) {
	cases := []struct {
		name           string
		strictReadOnly bool
		want           bool
	}{
		{"ace_read", false, true},
		{"ace_read", true, true},
		{"ace_search", false, true},
		{"ace_search", true, true},
		{"ace_swarm_post", false, true},
		{"ace_swarm_post", true, true},
		{"ace_swarm_board", false, true},
		{"ace_swarm_board", true, true},
		{"ace_shell", false, false},
		{"ace_shell", true, true},
		{"ace_edit", false, false},
		{"ace_edit", true, false},
		{"ace_exec", false, false},
		{"ace_exec", true, false},
		{"ace_macro", false, false},
		{"ace_macro", true, false},
		{"  ace_search  ", false, true},
		{"", false, false},
	}
	for _, tc := range cases {
		if got := isParallelSafeOpenAITool(tc.name, tc.strictReadOnly); got != tc.want {
			t.Fatalf("isParallelSafeOpenAITool(%q, %v) = %v, want %v", tc.name, tc.strictReadOnly, got, tc.want)
		}
	}
}

// TestCompactTailSystemStateDeltasCoalescesSupersededOlderBlocks verifies that older
// turns have superseded mode toggles dropped, duplicate rule/fact delta entries
// deduplicated to their latest occurrence, emptied delta wrappers stripped cleanly, and
// the verbatim recent window left byte-for-byte intact.
func TestCompactTailSystemStateDeltasCoalescesSupersededOlderBlocks(t *testing.T) {
	ruleBlock := "<system-state-delta>\n## Rule: alpha\nDo the alpha thing.\n</system-state-delta>"
	history := []HistoryTurn{
		{TurnSeq: 1, Content: "<system-state-delta>\nmode=ask\n</system-state-delta>\n\nhello one"},
		{TurnSeq: 2, Content: "<system-state-delta>\nmode=act\n</system-state-delta>\n\n" + ruleBlock + "\n\nhello two"},
		{TurnSeq: 3, Content: ruleBlock + "\n\nhello three"},
		{TurnSeq: 4, Content: ruleBlock + "\n\nhello four"},
		{TurnSeq: 5, Content: "hello five"},
	}
	original := make([]HistoryTurn, len(history))
	copy(original, history)

	out := CompactTailSystemStateDeltas(history, 2)

	// The input slice must never be mutated.
	if !reflect.DeepEqual(history, original) {
		t.Fatalf("CompactTailSystemStateDeltas mutated its input:\n got=%+v\nwant=%+v", history, original)
	}
	if len(out) != len(history) {
		t.Fatalf("history length = %d, want %d", len(out), len(history))
	}
	// Turn 1: the superseded mode=ask toggle is dropped and the emptied wrapper is stripped.
	if out[0].Content != "hello one" {
		t.Fatalf("turn 1 content = %q, want %q", out[0].Content, "hello one")
	}
	// Turn 2: mode=act is the latest older mode toggle and survives; the duplicate rule
	// block (kept at turn 3) is stripped together with its blank-line separator.
	wantTurn2 := "<system-state-delta>\nmode=act\n</system-state-delta>\n\nhello two"
	if out[1].Content != wantTurn2 {
		t.Fatalf("turn 2 content = %q, want %q", out[1].Content, wantTurn2)
	}
	// Turn 3: the latest occurrence of the duplicated rule block is retained verbatim.
	if out[2].Content != history[2].Content {
		t.Fatalf("turn 3 content = %q, want %q", out[2].Content, history[2].Content)
	}
	// Turns 4 and 5 are inside the 2-turn verbatim window and must be untouched even though
	// turn 4 repeats the very same rule block.
	for _, i := range []int{3, 4} {
		if out[i].Content != history[i].Content {
			t.Fatalf("verbatim turn %d content = %q, want %q", i+1, out[i].Content, history[i].Content)
		}
	}

	// Idempotency: compacting the already compacted history changes nothing.
	again := CompactTailSystemStateDeltas(out, 2)
	if !reflect.DeepEqual(again, out) {
		t.Fatalf("second compaction pass changed the history:\nfirst=%+v\nsecond=%+v", out, again)
	}

	// A zero verbatim window compacts every turn, so the duplicated rule block survives only
	// at its latest occurrence (turn 4) and turn 3 loses it.
	all := CompactTailSystemStateDeltas(history, 0)
	if all[2].Content != "hello three" {
		t.Fatalf("zero-window turn 3 content = %q, want %q", all[2].Content, "hello three")
	}
	if all[3].Content != history[3].Content {
		t.Fatalf("zero-window turn 4 content = %q, want %q", all[3].Content, history[3].Content)
	}
	if strings.Contains(all[0].Content, "mode=ask") || strings.Contains(all[1].Content, "## Rule: alpha") {
		t.Fatalf("zero-window older turns still carry superseded entries: %q / %q", all[0].Content, all[1].Content)
	}

	// A verbatim window wider than the history leaves every turn untouched.
	untouched := CompactTailSystemStateDeltas(history, 9)
	if !reflect.DeepEqual(untouched, history) {
		t.Fatalf("oversized verbatim window rewrote history:\n got=%+v\nwant=%+v", untouched, history)
	}
}

// TestCompactTailSystemStateDeltasPreservesMultiLineBodiesUnattendedAndReplay verifies that
// multi-line rule bodies stay glued to their heading entry, repeated unattended-mode blocks
// deduplicate while keeping their attributes, and opaque kind="replay" snapshots are never
// rewritten.
func TestCompactTailSystemStateDeltasPreservesMultiLineBodiesUnattendedAndReplay(t *testing.T) {
	unattended := `<system-state-delta mode="unattended">
For reversible, non-destructive ambiguities, proceed without halting.
</system-state-delta>`
	replay := "<system-state-delta kind=\"replay\">\n[Turn 1 User]: mode=ask\n[Turn 1 User]: mode=act\n</system-state-delta>"
	multiLineRule := "<system-state-delta>\n## Rule: beta\nline one of body\nline two of body\n## Rule: gamma\ngamma body\n</system-state-delta>"
	history := []HistoryTurn{
		{TurnSeq: 1, Content: unattended + "\n\n" + replay},
		{TurnSeq: 2, Content: unattended + "\n\n" + multiLineRule + "\n\nask one"},
		{TurnSeq: 3, Content: "recent turn"},
	}
	out := CompactTailSystemStateDeltas(history, 1)

	// Turn 1: the duplicated unattended block is dropped (kept at turn 2), the replay
	// snapshot survives byte-for-byte, and the emptied wrapper leaves no stray newlines.
	if out[0].Content != replay {
		t.Fatalf("turn 1 content = %q, want %q", out[0].Content, replay)
	}
	// Turn 2: the latest unattended block keeps its opening-tag attributes and both
	// multi-line rule entries survive intact.
	wantTurn2 := unattended + "\n\n" + multiLineRule + "\n\nask one"
	if out[1].Content != wantTurn2 {
		t.Fatalf("turn 2 content = %q, want %q", out[1].Content, wantTurn2)
	}
	if out[2].Content != history[2].Content {
		t.Fatalf("verbatim turn 3 content = %q, want %q", out[2].Content, history[2].Content)
	}
}

// TestClassifyEngineTurnFailureBannersAndEmptyCompletions proves that a member which ran
// tool calls before the upstream provider died mid-turn is still classified as failed, and
// that inline provider banners keep their legacy emoji compatibility.
func TestClassifyEngineTurnFailureBannersAndEmptyCompletions(t *testing.T) {
	t.Run("emoji_banner_with_zero_activity_is_provider_banner", func(t *testing.T) {
		for _, text := range []string{
			"⚠ RESOURCE_EXHAUSTED (code 429): quota exceeded",
			"\u26a0\ufe0f UNAVAILABLE (code 503): backend overloaded",
			"  ⚠ Warning: inline engine banner with unknown wording  ",
		} {
			got := ClassifyEngineTurnFailure(EngineFailureInput{ResponseText: text})
			if !got.Failed || got.Kind != EngineFailureProviderBanner {
				t.Fatalf("ClassifyEngineTurnFailure(%q) = (%v, %q), want (true, %q)",
					text, got.Failed, got.Kind, EngineFailureProviderBanner)
			}
			if strings.TrimSpace(got.Reason) == "" {
				t.Fatalf("ClassifyEngineTurnFailure(%q) produced an empty reason", text)
			}
		}
	})

	t.Run("non_emoji_banners_after_tool_call_are_provider_banner", func(t *testing.T) {
		cases := []struct {
			name string
			text string
		}{
			{name: "resource_exhausted", text: "RESOURCE_EXHAUSTED: quota exceeded for model gemini-x"},
			{name: "http_status_error", text: "Error 503: service unavailable"},
			{name: "stream_disconnect", text: "stream disconnected: unexpected EOF"},
			{name: "grpc_not_found", text: "NOT_FOUND (code 404): model not available"},
			{name: "json_error_envelope", text: `{"error":{"code":503,"message":"service unavailable"}}`},
			{name: "status_phrase", text: "429 too many requests: retry later"},
		}
		for _, tc := range cases {
			// The regression this guards: the member already ran one read tool call and had
			// token accounting, so the legacy 0-tool/0-token heuristic silently reported the
			// crashed turn as a success.
			got := ClassifyEngineTurnFailure(EngineFailureInput{
				ResponseText: tc.text,
				ToolCalls:    1,
				InputTokens:  4200,
				OutputTokens: 0,
			})
			if !got.Failed || got.Kind != EngineFailureProviderBanner {
				t.Fatalf("%s: ClassifyEngineTurnFailure(%q) = (%v, %q), want (true, %q)",
					tc.name, tc.text, got.Failed, got.Kind, EngineFailureProviderBanner)
			}
		}
	})

	t.Run("empty_completion_after_tool_call_is_empty_completion", func(t *testing.T) {
		got := ClassifyEngineTurnFailure(EngineFailureInput{
			ResponseText: "   \n\t ",
			ToolCalls:    1,
			InputTokens:  1200,
			OutputTokens: 0,
		})
		if !got.Failed || got.Kind != EngineFailureEmptyCompletion {
			t.Fatalf("empty completion = (%v, %q), want (true, %q)", got.Failed, got.Kind, EngineFailureEmptyCompletion)
		}
		if !strings.Contains(got.Reason, "1 tool call") {
			t.Fatalf("empty completion reason = %q, want it to mention the tool call count", got.Reason)
		}

		posted := ClassifyEngineTurnFailure(EngineFailureInput{ResponseText: "", HasBoardPosts: true})
		if posted.Failed {
			t.Fatalf("empty text with board posts = (%v, %q), want no failure", posted.Failed, posted.Kind)
		}
	})
}

// TestClassifyEngineTurnFailureNoFalsePositivesAndScrubbing proves that technical reports
// quoting error wording are never mistaken for provider banners, that transport/rate-limit
// errors outrank tool-call activity, and that stored reasons are scrubbed.
func TestClassifyEngineTurnFailureNoFalsePositivesAndScrubbing(t *testing.T) {
	t.Run("substantive_report_mentioning_errors_is_not_a_failure", func(t *testing.T) {
		markdownReport := "## Review of retry handling\n\n" +
			"The retry loop swallows **API error** responses:\n" +
			"- `handleResponse` drops HTTP 429 without backoff\n" +
			"- transport errors are logged then discarded\n\n" +
			"Overall the error handling is unsound.\n"
		plainProse := "Reviewed internal/acp/turn.go: the API error path double-records 429 quota events " +
			"before returning to the caller, which inflates the cooldown window."
		quotedBanner := "The engine emitted `⚠ RESOURCE_EXHAUSTED (code 429)` during the last soak run, " +
			"so the retry budget never engaged."

		for _, tc := range []struct {
			name string
			in   EngineFailureInput
		}{
			{name: "markdown_report", in: EngineFailureInput{
				ResponseText: markdownReport, ToolCalls: 3, InputTokens: 9000, OutputTokens: 420,
			}},
			{name: "plain_prose", in: EngineFailureInput{
				ResponseText: plainProse, ToolCalls: 2, InputTokens: 800, OutputTokens: 120,
			}},
			{name: "quoted_banner_prose", in: EngineFailureInput{
				ResponseText: quotedBanner, ToolCalls: 1, InputTokens: 700, OutputTokens: 90,
			}},
			{name: "emoji_prose_warning_with_activity", in: EngineFailureInput{
				ResponseText: "⚠ Warning: confirmed token comparison defect",
				ToolCalls:    1, InputTokens: 200, OutputTokens: 30,
			}},
		} {
			got := ClassifyEngineTurnFailure(tc.in)
			if got.Failed {
				t.Fatalf("%s: false positive (kind=%q reason=%q) for %q", tc.name, got.Kind, got.Reason, tc.in.ResponseText)
			}
			if got.Summary() != "" {
				t.Fatalf("%s: Summary() = %q, want empty for a successful turn", tc.name, got.Summary())
			}
		}
	})

	t.Run("transport_and_rate_limit_errors_win_over_tool_calls", func(t *testing.T) {
		transport := ClassifyEngineTurnFailure(EngineFailureInput{
			Err:          errors.New("rpc error: EOF"),
			ResponseText: "partial output",
			ToolCalls:    3,
			InputTokens:  500,
			OutputTokens: 40,
		})
		if !transport.Failed || transport.Kind != EngineFailureTransport {
			t.Fatalf("transport = (%v, %q), want (true, %q)", transport.Failed, transport.Kind, EngineFailureTransport)
		}

		for _, err := range []error{
			errors.New("HTTP 429 Too Many Requests"),
			errors.New("RESOURCE_EXHAUSTED: quota exceeded"),
			errors.New("rate_limit_error: slow down"),
		} {
			got := ClassifyEngineTurnFailure(EngineFailureInput{Err: err, ToolCalls: 2})
			if !got.Failed || got.Kind != EngineFailureRateLimit {
				t.Fatalf("ClassifyEngineTurnFailure(%v) = (%v, %q), want (true, %q)",
					err, got.Failed, got.Kind, EngineFailureRateLimit)
			}
		}
	})

	t.Run("secrets_are_scrubbed_from_reason", func(t *testing.T) {
		const secret = "sk-classify1234567890abcdef"
		for _, in := range []EngineFailureInput{
			{Err: errors.New("provider request failed with api key " + secret + " rejected"), ToolCalls: 1},
			{ResponseText: "⚠ UNAVAILABLE (code 503): token " + secret + " denied", ToolCalls: 1},
			{ResponseText: "Error 503: service unavailable for key " + secret, ToolCalls: 1},
		} {
			got := ClassifyEngineTurnFailure(in)
			if !got.Failed {
				t.Fatalf("input %+v was not classified as a failure", in)
			}
			if strings.Contains(got.Reason, secret) {
				t.Fatalf("reason %q leaked the secret token", got.Reason)
			}
			if !strings.Contains(got.Reason, "[REDACTED]") {
				t.Fatalf("reason %q missing [REDACTED] marker", got.Reason)
			}
			if strings.ContainsAny(got.Reason, "\n\r") {
				t.Fatalf("reason %q must be a single line", got.Reason)
			}
		}
	})

	t.Run("summary_formats_kind_and_reason", func(t *testing.T) {
		if got := (EngineTurnFailure{}).Summary(); got != "" {
			t.Fatalf("zero verdict Summary() = %q, want empty", got)
		}
		got := EngineTurnFailure{Failed: true, Kind: EngineFailureTransport, Reason: "rpc error: EOF"}.Summary()
		if got != "[transport_error] rpc error: EOF" {
			t.Fatalf("Summary() = %q, want %q", got, "[transport_error] rpc error: EOF")
		}
		empty := EngineTurnFailure{Failed: true, Kind: EngineFailureProviderBanner}.Summary()
		if empty != "[provider_banner] engine turn failed" {
			t.Fatalf("empty-reason Summary() = %q, want %q", empty, "[provider_banner] engine turn failed")
		}
	})
}

// TestFrozenPrefixSHA256StableAcrossAskActSwitchesAndCompaction proves that the frozen
// prefix digest stays byte-for-byte identical while a session alternates Ask <-> Act mode
// toggles and tail <system-state-delta> compaction rewrites older turns.
func TestFrozenPrefixSHA256StableAcrossAskActSwitchesAndCompaction(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	sid := "s-prefix-stable"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	fc := config.NewFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	drv := &stubInlineDriver{
		promptResult: SessionPromptResult{Text: "ok", StopReason: "end_turn"},
		clock:        fc,
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	staticPrefix := "FROZEN-STATIC-PREFIX-V1"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-stub",
		EngineSpec:   config.EngineSpec{Kind: "stub"},
		ModelID:      "m1",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		StaticPrefix: staticPrefix,
		Mode:         "ask_plan",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	var shas []string
	var history []HistoryTurn
	for turn := 1; turn <= 4; turn++ {
		switch turn {
		case 2:
			if err := mgr.SetSessionMode(sid, "act"); err != nil {
				t.Fatalf("SetSessionMode(act): %v", err)
			}
		case 3:
			if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
				t.Fatalf("SetSessionMode(ask_plan): %v", err)
			}
		case 4:
			if err := mgr.SetSessionMode(sid, "act"); err != nil {
				t.Fatalf("SetSessionMode(act) #2: %v", err)
			}
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:    sid,
			TurnSeq:      turn,
			UserPrompt:   fmt.Sprintf("turn %d prompt", turn),
			TouchedPaths: []string{"internal/acp/context.go"},
		})
		if err != nil {
			t.Fatalf("RunTurn(%d): %v", turn, err)
		}
		if len(res.FrozenPrefixSHA256) != 64 {
			t.Fatalf("turn %d frozen_prefix_sha256 = %q, want 64 hex chars", turn, res.FrozenPrefixSHA256)
		}
		shas = append(shas, res.FrozenPrefixSHA256)
		history = append(history, HistoryTurn{TurnSeq: turn, Content: res.PromptSent})
	}
	for i, sha := range shas {
		if sha != shas[0] {
			t.Fatalf("frozen_prefix_sha256 changed at turn %d: %s -> %s", i+1, shas[0], sha)
		}
	}
	var dbSHA string
	if err := store.Reader().QueryRowContext(ctx, `SELECT frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sid).Scan(&dbSHA); err != nil {
		t.Fatalf("query frozen_prefix_sha256: %v", err)
	}
	if dbSHA != shas[0] {
		t.Fatalf("db frozen_prefix_sha256 = %q, want %q", dbSHA, shas[0])
	}

	// The prompts really did accumulate mode-toggle deltas across the Ask <-> Act switches.
	if !strings.Contains(history[1].Content, "Mode switched to act") ||
		!strings.Contains(history[2].Content, "Mode switched to ask_plan") {
		t.Fatalf("prompts did not carry mode-toggle deltas: %q / %q", history[1].Content, history[2].Content)
	}
	compacted := CompactTailSystemStateDeltas(history, 1)
	if strings.Contains(compacted[1].Content, "Mode switched to act") {
		t.Fatalf("older superseded act toggle survived compaction: %q", compacted[1].Content)
	}
	if !strings.Contains(compacted[2].Content, "Mode switched to ask_plan") {
		t.Fatalf("latest older mode toggle was dropped: %q", compacted[2].Content)
	}
	if compacted[3].Content != history[3].Content {
		t.Fatalf("verbatim recent turn was rewritten by compaction")
	}

	// Recomputing the frozen prefix digest from the unchanged static prefix must stay stable
	// and must depend on the session tool/server metadata, never on the tail history.
	recomputed, err := ComputeFrozenPrefixSHA256(staticPrefix, nil, nil)
	if err != nil {
		t.Fatalf("ComputeFrozenPrefixSHA256: %v", err)
	}
	recomputedAgain, err := ComputeFrozenPrefixSHA256(staticPrefix, nil, nil)
	if err != nil {
		t.Fatalf("ComputeFrozenPrefixSHA256(second): %v", err)
	}
	if recomputed != recomputedAgain || len(recomputed) != 64 {
		t.Fatalf("ComputeFrozenPrefixSHA256 unstable: %q vs %q", recomputed, recomputedAgain)
	}
	if recomputed == shas[0] {
		t.Fatalf("frozen prefix digest %q unexpectedly ignores the session tool/server metadata", recomputed)
	}
}

// TestOpenAIHTTPPromptHonorsSessionConfigMaxToolSteps is a regression test for the step-budget
// precedence bug where openAIHTTPDriver.Prompt ignored SessionConfig.MaxToolSteps whenever no
// per-turn override was armed (turnMaxSteps == 0) and silently fell back to the driver default
// of 100 tool steps. The fake server always answers with a tool call, so an uncapped driver
// would issue 101 HTTP requests instead of stopping after 3 tool steps plus one forced
// final synthesis call.
func TestOpenAIHTTPPromptHonorsSessionConfigMaxToolSteps(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var reqMu sync.Mutex
	var reqs []capturedOpenAIReq
	var callIdx atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		reqMu.Lock()
		reqs = append(reqs, creq)
		reqMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n := callIdx.Add(1); n <= 3 {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index":    0,
						"id":       fmt.Sprintf("call_step_%d", n),
						"type":     "function",
						"function": map[string]any{"name": "ace_read", "arguments": `{"path":"a.go"}`},
					}},
				}, "finish_reason": "tool_calls"}},
			})
			writeOpenAISSEDone(t, w, flusher)
			return
		}
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "capped-final-synthesis"}, "finish_reason": "stop"}},
		})
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	var executedTools atomic.Int32
	mgr := NewWorkerManager(
		WithClock(fc),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
			if toolName != "ace_read" {
				return mcp.CallToolResult{}, fmt.Errorf("unexpected tool call %q", toolName)
			}
			executedTools.Add(1)
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "stub-read-body"}}}, nil
		}),
	)
	defer mgr.Shutdown(context.Background())

	sessCfg := SessionConfig{
		SessionID:    "s-openai-max-steps",
		EngineID:     "openai-max-steps",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "m-max-steps",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		StaticPrefix: "SYS-MAX-STEPS",
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		MaxToolSteps: 3,
	}
	if err := mgr.RegisterSession(sessCfg); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	drv, err := mgr.newOpenAIHTTPDriver(ctx, sessCfg, DriverLimits{Clock: fc, ActivityTimeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("newOpenAIHTTPDriver: %v", err)
	}
	defer drv.Close()
	oaDrv, ok := drv.(*openAIHTTPDriver)
	if !ok {
		t.Fatalf("driver type = %T, want *openAIHTTPDriver", drv)
	}
	if oaDrv.turnMaxSteps != 0 {
		t.Fatalf("driver turnMaxSteps = %d, want 0 so only SessionConfig.MaxToolSteps can cap the turn", oaDrv.turnMaxSteps)
	}

	providerSID, err := drv.NewSession(ctx, DriverSessionParams{
		SessionID:    sessCfg.SessionID,
		StaticPrefix: sessCfg.StaticPrefix,
		ModelID:      sessCfg.ModelID,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	res, err := drv.Prompt(ctx, providerSID, []PromptContentBlock{{Type: "text", Text: "keep calling tools until the budget stops you"}})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if res.StopReason != "max_tool_steps" {
		t.Fatalf("StopReason = %q, want %q (SessionConfig.MaxToolSteps=3 must cap the turn)", res.StopReason, "max_tool_steps")
	}
	if res.ToolCalls != 3 || executedTools.Load() != 3 {
		t.Fatalf("tool steps = (result=%d executed=%d), want 3", res.ToolCalls, executedTools.Load())
	}
	if res.Text != "capped-final-synthesis" {
		t.Fatalf("final synthesis text = %q, want %q", res.Text, "capped-final-synthesis")
	}
	reqMu.Lock()
	gotReqs := append([]capturedOpenAIReq(nil), reqs...)
	reqMu.Unlock()
	if len(gotReqs) != 4 {
		t.Fatalf("HTTP calls = %d, want 4 (3 tool steps + 1 forced final synthesis), not the 100-step driver default", len(gotReqs))
	}
}

// instantBackoffClock is a deterministic test Clock whose After resolves immediately so
// bounded backoff waits never sleep for real. With blocking enabled, After returns a
// channel that never fires and signals waitStarted, which lets a test cancel the turn
// inside the backoff wait.
type instantBackoffClock struct {
	*config.FakeClock
	mu          sync.Mutex
	blocking    bool
	waitStarted chan struct{}
	// onAfter, when set, runs inside After just before the ready channel is returned, so a
	// test can replay session/update frames that stream while the caller is parked in the
	// bounded recovery backoff wait without any wall-clock sleep.
	onAfter func()
}

func newInstantBackoffClock(start time.Time) *instantBackoffClock {
	return &instantBackoffClock{
		FakeClock:   config.NewFakeClock(start),
		waitStarted: make(chan struct{}, 8),
	}
}

func (c *instantBackoffClock) setBlocking(blocking bool) {
	c.mu.Lock()
	c.blocking = blocking
	c.mu.Unlock()
}

func (c *instantBackoffClock) setOnAfter(fn func()) {
	c.mu.Lock()
	c.onAfter = fn
	c.mu.Unlock()
}

func (c *instantBackoffClock) After(_ time.Duration) <-chan time.Time {
	c.mu.Lock()
	blocking := c.blocking
	hook := c.onAfter
	c.mu.Unlock()
	if blocking {
		select {
		case c.waitStarted <- struct{}{}:
		default:
		}
		return make(chan time.Time)
	}
	// The hook runs outside c.mu: it replays stream updates through WorkerManager (which takes
	// manager/session locks) and may install the hook for a later wait.
	if hook != nil {
		hook()
	}
	ch := make(chan time.Time, 1)
	ch <- c.Now()
	return ch
}

type scriptedContinuationStep struct {
	res SessionPromptResult
	err error
}

// scriptedContinuationDriver replays a scripted list of Prompt responses, recording every
// prompt text and provider session id it was called with. Calls beyond the script repeat
// the final step so unbounded loops surface as extra prompt calls.
type scriptedContinuationDriver struct {
	mu           sync.Mutex
	steps        []scriptedContinuationStep
	promptTexts  []string
	providerSIDs []string
	closeCount   int
	lastUsed     time.Time
	// onPrompt, when set, runs with the zero-based prompt index just before the scripted
	// result for that call is returned, so a test can replay realistic session/update
	// frames through WorkerManager.handleDriverUpdate for this prompt call.
	onPrompt func(idx int)
}

func (d *scriptedContinuationDriver) PID() int { return 0 }

func (d *scriptedContinuationDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}

func (d *scriptedContinuationDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = time.Now()
	d.mu.Unlock()
}

func (d *scriptedContinuationDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "scripted-cont-" + p.SessionID, nil
}

func (d *scriptedContinuationDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}

func (d *scriptedContinuationDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "scripted-cont-fork-" + p.SessionID, nil
}

func (d *scriptedContinuationDriver) Prompt(_ context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	text := ""
	if len(blocks) > 0 {
		text = blocks[0].Text
	}
	d.mu.Lock()
	idx := len(d.promptTexts)
	d.promptTexts = append(d.promptTexts, text)
	d.providerSIDs = append(d.providerSIDs, providerSID)
	hook := d.onPrompt
	d.mu.Unlock()
	// The stream hook runs outside d.mu: handleDriverUpdate takes manager/session locks and
	// must never be reached while the driver mutex is held.
	if hook != nil {
		hook(idx)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if idx < len(d.steps) {
		return d.steps[idx].res, d.steps[idx].err
	}
	if len(d.steps) == 0 {
		return SessionPromptResult{}, nil
	}
	last := d.steps[len(d.steps)-1]
	return last.res, last.err
}

func (d *scriptedContinuationDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}

func (d *scriptedContinuationDriver) CancelSession(_ string) error { return nil }

func (d *scriptedContinuationDriver) Close() {
	d.mu.Lock()
	d.closeCount++
	d.mu.Unlock()
}

func (d *scriptedContinuationDriver) snapshot() (promptTexts, providerSIDs []string, closeCount int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.promptTexts...), append([]string(nil), d.providerSIDs...), d.closeCount
}

// TestRunTurnAutoContinuesEmptyPostToolSubprocessTurn pins the bounded in-place
// auto-continuation for live non-openai_http ACP drivers that end a turn with perr == nil
// after executing tool calls while producing no final assistant text.
func TestRunTurnAutoContinuesEmptyPostToolSubprocessTurn(t *testing.T) {
	ctx := context.Background()
	const kind = "scripted_continuation"

	newRun := func(t *testing.T, clock *instantBackoffClock, steps []scriptedContinuationStep) (*WorkerManager, *scriptedContinuationDriver, string) {
		t.Helper()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, clock)
		const sid = "s-auto-continue"
		seedSessionRow(t, store, sid, worktree, clock.Now().Unix())
		drv := &scriptedContinuationDriver{steps: steps, lastUsed: clock.Now()}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(clock),
			WithDriverFactory(kind, func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		t.Cleanup(func() { mgr.Shutdown(ctx) })
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-scripted-continuation",
			EngineSpec:   config.EngineSpec{Kind: kind},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		return mgr, drv, sid
	}

	t.Run("EmptyTextAfterToolCallsAutoContinuesInPlace", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC))
		mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
			{res: SessionPromptResult{Text: "", ToolCalls: 3, StopReason: "end_turn"}},
			{res: SessionPromptResult{
				Text:       "resumed and finished",
				ToolCalls:  1,
				StopReason: "end_turn",
				Usage:      &SessionPromptUsage{InputTokens: 11, OutputTokens: 7, TotalTokens: 18},
			}},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if out.AssistantText != "resumed and finished" {
			t.Fatalf("AssistantText = %q, want %q", out.AssistantText, "resumed and finished")
		}
		if out.ToolCalls != 4 {
			t.Fatalf("ToolCalls = %d, want 4 (3 + 1)", out.ToolCalls)
		}
		if out.StopReason != "end_turn" {
			t.Fatalf("StopReason = %q, want %q", out.StopReason, "end_turn")
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if sids[0] == "" || sids[0] != sids[1] {
			t.Fatalf("provider session ids = %v, want the same non-empty acpSessionID on both calls", sids)
		}
		if out.ACPSessionID != sids[0] {
			t.Fatalf("ACPSessionID = %q, want %q", out.ACPSessionID, sids[0])
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0 (the live driver must not be closed before the continuation)", closes)
		}
		if !strings.Contains(texts[0], "original user prompt") {
			t.Fatalf("call 1 prompt = %q, want it to carry the original user prompt", texts[0])
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
		if strings.Contains(texts[1], "original user prompt") {
			t.Fatalf("call 2 prompt = %q, must not replay the original user prompt", texts[1])
		}
	})

	t.Run("ExplicitErrorStopReasonAfterToolCallsAutoContinues", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 1, 0, 0, time.UTC))
		mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
			{res: SessionPromptResult{Text: "partial progress", ToolCalls: 2, StopReason: "error"}},
			{res: SessionPromptResult{Text: "completed cleanly", ToolCalls: 1, StopReason: "end_turn"}},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		const wantText = "partial progress\n\ncompleted cleanly"
		if out.AssistantText != wantText {
			t.Fatalf("AssistantText = %q, want %q", out.AssistantText, wantText)
		}
		if strings.Contains(out.AssistantText, "\n\n\n\n") {
			t.Fatalf("AssistantText = %q, want a single clean separator between the two segments", out.AssistantText)
		}
		if out.ToolCalls != 3 {
			t.Fatalf("ToolCalls = %d, want 3 (2 + 1)", out.ToolCalls)
		}
		if out.StopReason != "end_turn" {
			t.Fatalf("StopReason = %q, want %q", out.StopReason, "end_turn")
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if sids[0] == "" || sids[0] != sids[1] {
			t.Fatalf("provider session ids = %v, want the same non-empty acpSessionID on both calls", sids)
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
	})

	t.Run("BoundedToSingleAttemptWhenStillEmpty", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 2, 0, 0, time.UTC))
		mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
			{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
			{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		texts, _, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want exactly 2 (initial + one bounded continuation, never a loop)", len(texts))
		}
		if out.AssistantText != "" {
			t.Fatalf("AssistantText = %q, want empty (both attempts produced no text)", out.AssistantText)
		}
		if out.ToolCalls != 4 {
			t.Fatalf("ToolCalls = %d, want 4 (2 + 2)", out.ToolCalls)
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
	})

	t.Run("NonRecoverableStopReasonsDoNotContinue", func(t *testing.T) {
		reasons := []string{
			"max_cost_usd",
			"quota_exceeded",
			"cancelled",
			"max_tool_steps",
			"loop_guard",
			"deadline_wrapup",
			"refusal",
		}
		for i, reason := range reasons {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 3+i, 0, 0, time.UTC))
			mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
				{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: reason}},
				{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
			})
			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("stop reason %q: RunTurn: %v", reason, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("stop reason %q: prompt calls = %d, want 1 (no continuation for a non-recoverable stop reason)", reason, len(texts))
			}
			if out.AssistantText != "" {
				t.Fatalf("stop reason %q: AssistantText = %q, want empty", reason, out.AssistantText)
			}
			if out.ToolCalls != 2 {
				t.Fatalf("stop reason %q: ToolCalls = %d, want 2", reason, out.ToolCalls)
			}
		}
	})

	t.Run("ContinuationErrorSurfacesExplicitly", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 20, 0, 0, time.UTC))
		rpcErr := &RPCError{Code: -32603, Message: "still failing"}
		mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
			{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
			{res: SessionPromptResult{}, err: rpcErr},
		})

		_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err == nil {
			t.Fatal("RunTurn err = nil, want the failed continuation to surface instead of a silent empty success")
		}
		if !errors.Is(err, error(rpcErr)) {
			t.Fatalf("RunTurn err = %v, want it to wrap %v", err, rpcErr)
		}
		var gotRPC *RPCError
		if !errors.As(err, &gotRPC) || gotRPC.Code != -32603 {
			t.Fatalf("RunTurn err = %v, want a wrapped *RPCError with code -32603", err)
		}
		texts, _, _ := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + the single failed continuation)", len(texts))
		}
	})

	t.Run("ContextCancelDuringBackoffAbortsCleanly", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 13, 21, 0, 0, time.UTC))
		clock.setBlocking(true)
		mgr, drv, sid := newRun(t, clock, []scriptedContinuationStep{
			{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
			{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
		})

		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type turnOut struct {
			res TurnResult
			err error
		}
		done := make(chan turnOut, 1)
		go func() {
			out, err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			done <- turnOut{res: out, err: err}
		}()

		select {
		case <-clock.waitStarted:
		case out := <-done:
			t.Fatalf("RunTurn returned (%+v, %v) before the bounded backoff wait started", out.res, out.err)
		}
		cancel()
		select {
		case out := <-done:
			if !errors.Is(out.err, context.Canceled) {
				t.Fatalf("RunTurn err = %v, want context.Canceled", out.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("RunTurn did not return after the turn context was canceled during the backoff wait")
		}
		texts, _, _ := drv.snapshot()
		if len(texts) != 1 {
			t.Fatalf("prompt calls = %d, want 1 (no continuation may be issued after cancellation)", len(texts))
		}
	})
}

// TestRunTurnPostToolInlineBannerRecovery is the deterministic S1-S16 regression suite for
// bounded in-place continuation recovery of transient inline provider/transport error
// banners that a live subprocess ACP engine renders as assistant text after a tool loop
// (the agy-acp "⚠ NOT_FOUND (code 404): Requested entity was not found." regression).
// Every subtest drives the real SQLite store, uses instantBackoffClock so nothing ever
// sleeps, and asserts prompt-call counters so a non-continuing path provably issues exactly
// one session/prompt.
func TestRunTurnPostToolInlineBannerRecovery(t *testing.T) {
	ctx := context.Background()
	const kind = "scripted_banner"

	const (
		notFoundBanner = "\u26a0 NOT_FOUND (code 404): Requested entity was not found."
		cleanAnswer    = "Recovered and finished the task."
	)

	type bannerRunOpts struct {
		steps   []scriptedContinuationStep
		stream  func(mgr *WorkerManager, sid string, idx int)
		withBus bool
	}

	// newBannerRun wires a live scripted driver, the real SQLite store, and an optional
	// EventBus for one subtest. The stream hook replays realistic session/update frames
	// through WorkerManager.handleDriverUpdate so the live turn trace matches production.
	newBannerRun := func(t *testing.T, clock *instantBackoffClock, opts bannerRunOpts) (*WorkerManager, *scriptedContinuationDriver, *db.Store, *notify.EventBus, string) {
		t.Helper()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, clock)
		const sid = "s-banner-recovery"
		seedSessionRow(t, store, sid, worktree, clock.Now().Unix())
		drv := &scriptedContinuationDriver{steps: opts.steps, lastUsed: clock.Now()}
		managerOpts := []ManagerOption{
			WithStore(store),
			WithBlobStore(bs),
			WithClock(clock),
			WithDriverFactory(kind, func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		}
		var bus *notify.EventBus
		if opts.withBus {
			bus = notify.NewEventBus(64)
			managerOpts = append(managerOpts, WithEventBus(bus))
		}
		mgr := NewWorkerManager(managerOpts...)
		t.Cleanup(func() { mgr.Shutdown(ctx) })
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-scripted-banner",
			EngineSpec:   config.EngineSpec{Kind: kind},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		if opts.stream != nil {
			stream := opts.stream
			drv.onPrompt = func(idx int) { stream(mgr, sid, idx) }
		}
		return mgr, drv, store, bus, sid
	}

	// streamToolCall emits the tool_call + tool_call_update pair a live engine streams for
	// one executed tool step.
	streamToolCall := func(mgr *WorkerManager, sid, id string) {
		mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "tool_call", ToolCallID: id, ToolName: "ace_read", ToolKind: "read", Status: "in_progress"})
		mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "tool_call_update", ToolCallID: id, Status: "completed"})
	}
	streamText := func(mgr *WorkerManager, sid, text string) {
		mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: text})
	}

	// assertSessionErrored proves the errored cleanup path ran: attention_state flips to
	// 'errored' and the stale ACP session ref is cleared so the next turn starts clean.
	assertSessionErrored := func(t *testing.T, store *db.Store, sid string) {
		t.Helper()
		var state string
		var ref sql.NullString
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT attention_state, acp_session_ref FROM sessions WHERE id = ?;`, sid).Scan(&state, &ref); err != nil {
			t.Fatalf("query sessions row %s: %v", sid, err)
		}
		if state != "errored" {
			t.Fatalf("attention_state = %q, want errored", state)
		}
		if ref.Valid {
			t.Fatalf("acp_session_ref = %q, want NULL after the errored cleanup", ref.String)
		}
	}

	// S1: the exact agy-acp 15:17:59 regression — three streamed tool calls followed only by
	// a transient inline 404 banner (and its common siblings). Recovery must continue in
	// place on the same live session and the banner must never reach the final answer.
	t.Run("S1_PureInline404BannerAfterToolCallsRecoversInPlace", func(t *testing.T) {
		banners := []string{
			notFoundBanner,
			"\u26a0\ufe0f NOT_FOUND (code 404): Requested entity was not found.",
			"Agent execution terminated due to error.",
			"NOT_FOUND (code 404): Requested entity was not found.",
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 14, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 3, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: cleanAnswer, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						streamText(mgr, sid, cleanAnswer)
						return
					}
					streamToolCall(mgr, sid, "tc-1")
					streamToolCall(mgr, sid, "tc-2")
					streamToolCall(mgr, sid, "tc-3")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			if out.AssistantText != cleanAnswer {
				t.Fatalf("banner %q: AssistantText = %q, want only the clean continuation answer %q", banner, out.AssistantText, cleanAnswer)
			}
			if out.Trace == nil {
				t.Fatalf("banner %q: Trace = nil, want the finalized turn trace", banner)
			}
			if len(out.Trace.ToolCalls) != 3 {
				t.Fatalf("banner %q: trace tool calls = %d, want 3", banner, len(out.Trace.ToolCalls))
			}
			if strings.Contains(out.Trace.Text, "NOT_FOUND") || strings.Contains(out.Trace.Text, "terminated due to error") {
				t.Fatalf("banner %q: Trace.Text = %q, want the rolled-back banner to be absent", banner, out.Trace.Text)
			}
			if out.ToolCalls != 3 {
				t.Fatalf("banner %q: ToolCalls = %d, want 3", banner, out.ToolCalls)
			}
			texts, sids, closes := drv.snapshot()
			if len(texts) != 2 {
				t.Fatalf("banner %q: prompt calls = %d, want 2 (initial + one in-place continuation)", banner, len(texts))
			}
			if sids[0] == "" || sids[0] != sids[1] {
				t.Fatalf("banner %q: provider session ids = %v, want the same non-empty acpSessionID on both calls", banner, sids)
			}
			if closes != 0 {
				t.Fatalf("banner %q: driver closeCount = %d, want 0 (the live driver must stay open across the continuation)", banner, closes)
			}
			if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
				t.Fatalf("banner %q: call 2 prompt = %q, want it to contain the recovery continuation prompt", banner, texts[1])
			}
			if strings.Contains(texts[1], "original user prompt") {
				t.Fatalf("banner %q: call 2 prompt = %q, must not replay the original user prompt", banner, texts[1])
			}
		}
	})

	// S2: streamed pre-tool interim prose + tool calls + trailing post-tool banner. Only the
	// trailing banner is rolled back; the interim prose, the "\n\n" separator, and every tool
	// step survive into the final answer.
	t.Run("S2_StreamedInterimProseWithTrailingBannerKeepsProseAndToolTrace", func(t *testing.T) {
		const interim = "Checking logs..."
		const finalAnswer = "The log rotation job is healthy."
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: interim + notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: finalAnswer, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					streamText(mgr, sid, finalAnswer)
					return
				}
				streamText(mgr, sid, interim)
				streamToolCall(mgr, sid, "tc-1")
				streamText(mgr, sid, notFoundBanner)
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		const wantText = interim + "\n\n" + finalAnswer
		if out.AssistantText != wantText {
			t.Fatalf("AssistantText = %q, want %q (interim prose + separator + clean continuation)", out.AssistantText, wantText)
		}
		if strings.Contains(out.AssistantText, "NOT_FOUND") {
			t.Fatalf("AssistantText = %q, want no leaked 404 banner", out.AssistantText)
		}
		if out.Trace == nil {
			t.Fatal("Trace = nil, want the finalized turn trace")
		}
		if out.Trace.Text != wantText {
			t.Fatalf("Trace.Text = %q, want %q", out.Trace.Text, wantText)
		}
		if strings.Contains(out.Trace.Text, "NOT_FOUND") {
			t.Fatalf("Trace.Text = %q, want no leaked 404 banner", out.Trace.Text)
		}
		if len(out.Trace.ToolCalls) != 1 || out.Trace.ToolCalls[0].ID != "tc-1" {
			t.Fatalf("Trace.ToolCalls = %+v, want the single streamed tool step tc-1", out.Trace.ToolCalls)
		}
		if out.ToolCalls != 1 {
			t.Fatalf("ToolCalls = %d, want 1", out.ToolCalls)
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if sids[0] == "" || sids[0] != sids[1] {
			t.Fatalf("provider session ids = %v, want the same non-empty acpSessionID on both calls", sids)
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
	})

	// S3: the driver reports ToolCalls == 0 but streamed the tool_call frames itself, so the
	// active turn trace is the only evidence that side-effecting tools already ran.
	t.Run("S3_ActiveTurnOnlyToolCallsStillContinue", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 1, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 0, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: cleanAnswer, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					streamText(mgr, sid, cleanAnswer)
					return
				}
				streamToolCall(mgr, sid, "tc-1")
				streamText(mgr, sid, notFoundBanner)
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if out.AssistantText != cleanAnswer {
			t.Fatalf("AssistantText = %q, want %q", out.AssistantText, cleanAnswer)
		}
		if out.Trace == nil || len(out.Trace.ToolCalls) != 1 {
			t.Fatalf("Trace.ToolCalls = %+v, want the single streamed active-turn tool call", out.Trace)
		}
		texts, _, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
	})

	// S4: the same inline banner repeated on every attempt exhausts the bounded error-recovery
	// budget (initial + 2 continuations) and must fail the turn instead of returning the
	// banner as a silent success.
	t.Run("S4_RepeatedInlineBannerExhaustsBudgetAndMarksSessionErrored", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 2, 0, 0, time.UTC))
		mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				streamToolCall(mgr, sid, fmt.Sprintf("tc-%d", idx+1))
				streamText(mgr, sid, notFoundBanner)
			},
		})

		_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err == nil {
			t.Fatal("RunTurn err = nil, want the exhausted recovery budget to surface instead of a silent success carrying the error banner")
		}
		if !strings.Contains(err.Error(), "post-tool recovery continuation exhausted") {
			t.Fatalf("RunTurn err = %v, want an exhausted recovery budget error", err)
		}
		if !strings.Contains(err.Error(), "NOT_FOUND") {
			t.Fatalf("RunTurn err = %v, want the scrubbed banner reason recorded on the exhaustion error", err)
		}
		texts, sids, _ := drv.snapshot()
		if len(texts) != 3 {
			t.Fatalf("prompt calls = %d, want 3 (initial + 2 bounded continuations)", len(texts))
		}
		for i := 1; i < len(texts); i++ {
			if !strings.Contains(texts[i], emptyPostToolContinuationPrompt) {
				t.Fatalf("call %d prompt = %q, want it to contain the recovery continuation prompt", i+1, texts[i])
			}
			if texts[i] != texts[1] {
				t.Fatalf("call %d prompt = %q, want the identical bounded continuation prompt", i+1, texts[i])
			}
			if strings.Contains(texts[i], "original user prompt") {
				t.Fatalf("call %d prompt = %q, must not replay the original user prompt", i+1, texts[i])
			}
			if sids[i] == "" || sids[i] != sids[0] {
				t.Fatalf("provider session ids = %v, want the same live acpSessionID across every recovery prompt", sids)
			}
		}
		assertSessionErrored(t, store, sid)
	})

	// S5: an exhausted explicit error StopReason behaves the same way: three prompts, then a
	// real error plus the errored session cleanup.
	t.Run("S5_ExhaustedExplicitErrorStopReasonSurfacesAndMarksSessionErrored", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 3, 0, 0, time.UTC))
		mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: "partial progress", ToolCalls: 2, StopReason: "error"}},
				{res: SessionPromptResult{Text: "partial progress", ToolCalls: 1, StopReason: "error"}},
				{res: SessionPromptResult{Text: "partial progress", ToolCalls: 1, StopReason: "error"}},
			},
		})

		_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err == nil {
			t.Fatal("RunTurn err = nil, want the exhausted error stop-reason recovery to surface")
		}
		if !strings.Contains(err.Error(), "post-tool recovery continuation exhausted") {
			t.Fatalf("RunTurn err = %v, want an exhausted recovery budget error", err)
		}
		if !strings.Contains(err.Error(), "stop_reason=error") {
			t.Fatalf("RunTurn err = %v, want the stop_reason trigger recorded on the exhaustion error", err)
		}
		texts, _, _ := drv.snapshot()
		if len(texts) != 3 {
			t.Fatalf("prompt calls = %d, want 3 (initial + 2 bounded continuations)", len(texts))
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
		if !strings.Contains(texts[2], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 3 prompt = %q, want it to contain the recovery continuation prompt", texts[2])
		}
		assertSessionErrored(t, store, sid)
	})

	// S6: permanent inline banners (quota, credits, auth, permission, HTTP 400) must never be
	// auto-continued: exactly one session/prompt, no continuation, no driver recycling.
	t.Run("S6_NonRecoverableInlineBannersNeverAutoContinue", func(t *testing.T) {
		banners := []string{
			"\u26a0 RESOURCE_EXHAUSTED (code 429): quota exceeded",
			"\u26a0 Your AI credits balance is too low to continue.",
			"\u26a0 UNAUTHENTICATED: invalid api key",
			"\u26a0 PERMISSION_DENIED: access denied",
			"\u26a0 HTTP 400 Bad Request",
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 10+i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("banner %q: prompt calls = %d, want 1 (a permanent banner must never be auto-continued)", banner, len(texts))
			}
			if out.AssistantText != banner {
				t.Fatalf("banner %q: AssistantText = %q, want the non-recoverable banner preserved verbatim", banner, out.AssistantText)
			}
			if out.ToolCalls != 1 {
				t.Fatalf("banner %q: ToolCalls = %d, want 1", banner, out.ToolCalls)
			}
		}
	})

	// S7: false-positive guard. Substantive prose — including an emoji warning line and a
	// technical explanation that literally quotes "NOT_FOUND (code 404)" — is never treated as
	// a banner, so the turn ends after exactly one prompt with its text preserved verbatim.
	t.Run("S7_SubstantiveProseAndEmojiWarningsDoNotAutoContinue", func(t *testing.T) {
		cases := []struct {
			name string
			text string
		}{
			{
				name: "emoji_warning_prose",
				text: "\u26a0 Warning: confirmed token comparison defect",
			},
			{
				name: "technical_prose_mentioning_404",
				text: "The retry helper surfaces NOT_FOUND (code 404) when the upstream record is missing, " +
					"and the caller already handles that case by returning an empty page instead of failing the turn.",
			},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 20+i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: tc.text, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, tc.text)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("%s: RunTurn: %v", tc.name, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("%s: prompt calls = %d, want 1 (prose must never be auto-continued)", tc.name, len(texts))
			}
			if out.AssistantText != tc.text {
				t.Fatalf("%s: AssistantText = %q, want it preserved verbatim as %q", tc.name, out.AssistantText, tc.text)
			}
		}
	})

	// S8: a turn canceled during the bounded backoff wait must abort without publishing a
	// spurious recovery warning on the EventBus and without issuing the continuation prompt.
	t.Run("S8_CancelDuringBackoffEmitsNoRecoveryWarningEvent", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 30, 0, 0, time.UTC))
		clock.setBlocking(true)
		mgr, drv, _, bus, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
			},
			withBus: true,
		})
		if bus == nil {
			t.Fatal("EventBus = nil, want a subscribed bus for the warning-event assertion")
		}
		sub := bus.Subscribe(64)
		defer sub.Close()

		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type turnOut struct {
			res TurnResult
			err error
		}
		done := make(chan turnOut, 1)
		go func() {
			out, err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			done <- turnOut{res: out, err: err}
		}()

		select {
		case <-clock.waitStarted:
		case out := <-done:
			t.Fatalf("RunTurn returned (%+v, %v) before the bounded backoff wait started", out.res, out.err)
		}
		cancel()
		select {
		case out := <-done:
			if !errors.Is(out.err, context.Canceled) {
				t.Fatalf("RunTurn err = %v, want context.Canceled", out.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("RunTurn did not return after the turn context was canceled during the backoff wait")
		}

		texts, _, _ := drv.snapshot()
		if len(texts) != 1 {
			t.Fatalf("prompt calls = %d, want 1 (no continuation may be issued after cancellation)", len(texts))
		}
		var warnings []string
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind == "warning" {
					warnings = append(warnings, ev.Summary)
				}
				continue
			default:
			}
			break
		}
		if len(warnings) != 0 {
			t.Fatalf("warning events published after the canceled backoff = %v, want 0", warnings)
		}
	})

	// S9: a continuation whose session/prompt RPC fails must merge the partial telemetry it
	// still reported, surface the error, and run the errored session cleanup.
	t.Run("S9_ContinuationRPCErrorMergesPartialTelemetryAndMarksSessionErrored", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 15, 40, 0, 0, time.UTC))
		rpcErr := &RPCError{Code: -32603, Message: "still failing"}
		partialUsage := &SessionPromptUsage{InputTokens: 1200, OutputTokens: 34, TotalTokens: 1234}
		mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{
					Text:       "",
					ToolCalls:  2,
					StopReason: "end_turn",
					Usage:      &SessionPromptUsage{InputTokens: 500, OutputTokens: 10},
				}},
				{res: SessionPromptResult{ToolCalls: 2, Usage: partialUsage}, err: rpcErr},
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err == nil {
			t.Fatal("RunTurn err = nil, want the failed continuation to surface instead of a silent empty success")
		}
		if !errors.Is(err, error(rpcErr)) {
			t.Fatalf("RunTurn err = %v, want it to wrap %v", err, rpcErr)
		}
		if out.ToolCalls != 4 {
			t.Fatalf("ToolCalls = %d, want 4 (2 initial + 2 partial continuation tool calls)", out.ToolCalls)
		}
		if out.Trace == nil || out.Trace.Usage == nil {
			t.Fatalf("Trace = %+v, want the partial continuation usage preserved", out.Trace)
		}
		if out.Trace.Usage.InputTokens != 1200 || out.Trace.Usage.OutputTokens != 34 || out.Trace.Usage.TotalTokens != 1234 {
			t.Fatalf("Trace.Usage = %+v, want the partial continuation usage %+v", out.Trace.Usage, partialUsage)
		}
		texts, _, _ := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + the single failed continuation)", len(texts))
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want it to contain the recovery continuation prompt", texts[1])
		}
		assertSessionErrored(t, store, sid)
	})

	// S10: a subprocess driver that streamed its tool_call frames but reported ToolCalls == 0
	// must never be promoted into ErrEmptySuccess or ErrInlineAPIError: both promotions are
	// gated on !hasExecutedTools, so the turn recovers in place instead of replaying the
	// original prompt on a fresh session and re-running those side effects.
	t.Run("S10_ZeroReportedToolCallsNeverPromotesEmptySuccessOrInlineAPIError", func(t *testing.T) {
		cases := []struct {
			name      string
			firstText string
		}{
			{name: "empty_text", firstText: ""},
			{name: "inline_banner", firstText: notFoundBanner},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 16, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: tc.firstText, ToolCalls: 0, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: cleanAnswer, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						streamText(mgr, sid, cleanAnswer)
						return
					}
					streamToolCall(mgr, sid, "tc-1")
					if tc.firstText != "" {
						streamText(mgr, sid, tc.firstText)
					}
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("%s: RunTurn: %v, want an in-place recovery instead of ErrEmptySuccess/ErrInlineAPIError", tc.name, err)
			}
			if out.AssistantText != cleanAnswer {
				t.Fatalf("%s: AssistantText = %q, want %q (the clean continuation answer)", tc.name, out.AssistantText, cleanAnswer)
			}
			if out.Trace == nil || len(out.Trace.ToolCalls) != 1 || out.Trace.ToolCalls[0].ID != "tc-1" {
				// One prompt-0 tool step, never a second one from a replayed prompt.
				t.Fatalf("%s: Trace.ToolCalls = %+v, want the single streamed tool step tc-1", tc.name, out.Trace)
			}
			texts, sids, closes := drv.snapshot()
			if len(texts) != 2 {
				t.Fatalf("%s: prompt calls = %d, want 2 (initial + one in-place continuation)", tc.name, len(texts))
			}
			if sids[0] == "" || sids[0] != sids[1] {
				t.Fatalf("%s: provider session ids = %v, want the same live acpSessionID on both calls", tc.name, sids)
			}
			if closes != 0 {
				t.Fatalf("%s: driver closeCount = %d, want 0", tc.name, closes)
			}
			if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
				t.Fatalf("%s: call 2 prompt = %q, want the recovery continuation prompt", tc.name, texts[1])
			}
			if strings.Contains(texts[1], "original user prompt") {
				t.Fatalf("%s: call 2 prompt = %q, must not replay the original user prompt", tc.name, texts[1])
			}
		}
	})

	// S11: once the banner is stripped, an empty continuation response with a normal end_turn
	// stop reason must never end the turn as a silent success. The sticky error-recovery state
	// keeps the bounded continuation loop alive (the second continuation still runs while the
	// accumulated text is empty) and, when the budget is spent, fails the turn through the
	// errored session cleanup — with or without surviving pre-tool prose.
	t.Run("S11_StrippedBannerThenEmptyContinuationsExhaustAndMarkSessionErrored", func(t *testing.T) {
		const interim = "Checking logs..."
		cases := []struct {
			name        string
			driverText  string
			streamProse bool
			wantPrompts int
		}{
			{
				name:        "without_pre_tool_prose",
				driverText:  notFoundBanner,
				streamProse: false,
				// Accumulated text stays empty after the banner rollback, so the empty
				// continuation response keeps the loop on the untrimmed budget: initial + 2.
				wantPrompts: 3,
			},
			{
				name:        "with_pre_tool_prose",
				driverText:  interim + notFoundBanner,
				streamProse: true,
				// Surviving pre-tool prose must never short-circuit the second recovery
				// attempt: the sticky error-recovery state keeps the loop on the untrimmed
				// budget (initial + 2) and, once it is spent, fails the turn.
				wantPrompts: 3,
			},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 16, 2+i, 0, 0, time.UTC))
			mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: tc.driverText, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						return
					}
					if tc.streamProse {
						streamText(mgr, sid, interim)
					}
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, notFoundBanner)
				},
			})

			_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err == nil {
				t.Fatalf("%s: RunTurn err = nil, want the exhausted error-recovery budget to fail the turn", tc.name)
			}
			if !strings.Contains(err.Error(), "post-tool recovery continuation exhausted") {
				t.Fatalf("%s: RunTurn err = %v, want an exhausted recovery budget error", tc.name, err)
			}
			if !strings.Contains(err.Error(), "NOT_FOUND") {
				t.Fatalf("%s: RunTurn err = %v, want the scrubbed banner reason recorded on the exhaustion error", tc.name, err)
			}
			texts, sids, _ := drv.snapshot()
			if len(texts) != tc.wantPrompts {
				t.Fatalf("%s: prompt calls = %d, want %d", tc.name, len(texts), tc.wantPrompts)
			}
			for j := 1; j < len(texts); j++ {
				if !strings.Contains(texts[j], emptyPostToolContinuationPrompt) {
					t.Fatalf("%s: call %d prompt = %q, want the recovery continuation prompt", tc.name, j+1, texts[j])
				}
				if strings.Contains(texts[j], "original user prompt") {
					t.Fatalf("%s: call %d prompt = %q, must not replay the original user prompt", tc.name, j+1, texts[j])
				}
				if sids[j] == "" || sids[j] != sids[0] {
					t.Fatalf("%s: provider session ids = %v, want the same live acpSessionID across every recovery prompt", tc.name, sids)
				}
			}
			assertSessionErrored(t, store, sid)
		}
	})

	// S12: the continuation's stop reason is authoritative even when it is empty. A stale
	// "error" stop reason from the first response must never linger on a turn the in-place
	// continuation recovered.
	t.Run("S12_EmptyContinuationStopReasonClearsStaleErrorStopReason", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 16, 10, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: "partial progress", ToolCalls: 2, StopReason: "error"}},
				{res: SessionPromptResult{Text: cleanAnswer, ToolCalls: 0, StopReason: ""}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					streamText(mgr, sid, cleanAnswer)
					return
				}
				streamToolCall(mgr, sid, "tc-1")
				streamToolCall(mgr, sid, "tc-2")
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v, want the recovered turn to succeed once the continuation produced text", err)
		}
		if out.StopReason == "error" {
			t.Fatalf("StopReason = %q, want the stale first-response error stop reason cleared by the empty continuation stop reason", out.StopReason)
		}
		if out.StopReason != "" {
			t.Fatalf("StopReason = %q, want the empty continuation stop reason recorded verbatim", out.StopReason)
		}
		const wantText = "partial progress\n\n" + cleanAnswer
		if out.AssistantText != wantText {
			t.Fatalf("AssistantText = %q, want %q", out.AssistantText, wantText)
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if sids[0] == "" || sids[0] != sids[1] {
			t.Fatalf("provider session ids = %v, want the same live acpSessionID on both calls", sids)
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
		if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
			t.Fatalf("call 2 prompt = %q, want the recovery continuation prompt", texts[1])
		}
	})

	// S13: permanent client-error envelopes and permanent gRPC status-code banners are never
	// auto-continued: exactly one session/prompt and the banner preserved verbatim. Only the
	// transient 404/5xx/transport classes are recoverable.
	t.Run("S13_PermanentClientErrorAndGRPCCodeBannersNeverAutoContinue", func(t *testing.T) {
		banners := []string{
			`{"error":{"code":400,"message":"Bad Request"}}`,
			`{"error":{"code":401,"message":"Invalid token"}}`,
			`{"error":{"code":403,"message":"Forbidden"}}`,
			"API Error (403): Forbidden",
			"Error: HTTP/1.1 403 Forbidden",
			"CANCELLED: request canceled",
			"FAILED_PRECONDITION: missing index",
			"UNIMPLEMENTED: method unsupported",
			"OUT_OF_RANGE: offset",
			"ALREADY_EXISTS: duplicate",
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 17, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("banner %q: prompt calls = %d, want 1 (a permanent banner must never be auto-continued)", banner, len(texts))
			}
			if out.AssistantText != banner {
				t.Fatalf("banner %q: AssistantText = %q, want the permanent banner preserved verbatim", banner, out.AssistantText)
			}
		}
	})

	// S14: a transient 404/503 banner that merely contains "429" inside a trace id or a
	// duration is still recovered. The permanent-rate matcher needs a keyword-prefixed,
	// word-boundary-terminated status code, so "0x4291abc" and "4291ms" never trip it.
	t.Run("S14_Transient404And503BannersWith429InTraceIDOrDurationStillRecover", func(t *testing.T) {
		banners := []string{
			"\u26a0 NOT_FOUND (code 404): trace 0x4291abc took 4291ms",
			"\u26a0 UNAVAILABLE (code 503): request 0x4291f30a failed after 4291ms",
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 18, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: cleanAnswer, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						streamText(mgr, sid, cleanAnswer)
						return
					}
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			if out.AssistantText != cleanAnswer {
				t.Fatalf("banner %q: AssistantText = %q, want only the clean continuation answer %q", banner, out.AssistantText, cleanAnswer)
			}
			if strings.Contains(out.AssistantText, "4291") || strings.Contains(out.AssistantText, "NOT_FOUND") || strings.Contains(out.AssistantText, "UNAVAILABLE") {
				t.Fatalf("banner %q: AssistantText = %q, want the rolled-back banner absent", banner, out.AssistantText)
			}
			if out.Trace == nil || out.Trace.Text != cleanAnswer {
				t.Fatalf("banner %q: Trace.Text = %+v, want %q", banner, out.Trace, cleanAnswer)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 2 {
				t.Fatalf("banner %q: prompt calls = %d, want 2 (initial + one in-place continuation)", banner, len(texts))
			}
			if !strings.Contains(texts[1], emptyPostToolContinuationPrompt) {
				t.Fatalf("banner %q: call 2 prompt = %q, want the recovery continuation prompt", banner, texts[1])
			}
		}
	})

	// S15: concise, valid post-tool answers that merely start with "Failed:"/"Error:"/
	// "Execution error:" — or carry an emoji warning marker — are never mistaken for banners,
	// so the turn ends after exactly one prompt with the text preserved verbatim.
	t.Run("S15_ConcisePostToolAnswersAreNotMistakenForBanners", func(t *testing.T) {
		answers := []string{
			"Failed: 2 unit tests failed in package config.",
			"Error: port 8080 is already bound by nginx.",
			"\u26a0 Failed: migration check detected drift.",
			"Execution error: removed in commit abc123; all tests pass.",
		}
		for i, raw := range answers {
			answer := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 19, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: answer, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, answer)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("answer %q: RunTurn: %v", answer, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("answer %q: prompt calls = %d, want 1 (a valid answer must never be auto-continued)", answer, len(texts))
			}
			if out.AssistantText != answer {
				t.Fatalf("answer %q: AssistantText = %q, want it preserved verbatim", answer, out.AssistantText)
			}
		}
	})

	// S16: the rolled-back live turn state is authoritative. When the driver-reported text is
	// only the banner, the pre-tool streamed prose still survives into the final
	// assistant_message and TurnTrace (which exclude the banner), and every TurnTrace text
	// step keeps UTF-16 offsets that still map back onto the finalized trace text.
	t.Run("S16_BannerRollbackKeepsPreToolProseAndValidTraceStepOffsets", func(t *testing.T) {
		// The non-ASCII ellipsis makes UTF-16 code-unit offsets differ from byte offsets, so
		// the step assertions below genuinely pin the offset unit.
		const interim = "Checking logs\u2026 done"
		const finalAnswer = "The log rotation job is healthy."
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				// Driver-reported text carries the banner only: the pre-tool prose exists
				// solely on the live turn state, which is the authoritative clean prefix.
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: finalAnswer, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					streamText(mgr, sid, finalAnswer)
					return
				}
				streamText(mgr, sid, interim)
				streamToolCall(mgr, sid, "tc-1")
				streamText(mgr, sid, notFoundBanner)
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		const wantText = interim + "\n\n" + finalAnswer
		if out.AssistantText != wantText {
			t.Fatalf("AssistantText = %q, want %q (pre-tool streamed prose + separator + clean continuation)", out.AssistantText, wantText)
		}
		if out.Trace == nil {
			t.Fatal("Trace = nil, want the finalized turn trace")
		}
		if out.Trace.Text != wantText {
			t.Fatalf("Trace.Text = %q, want %q", out.Trace.Text, wantText)
		}
		if strings.Contains(out.Trace.Text, "NOT_FOUND") {
			t.Fatalf("Trace.Text = %q, want the rolled-back banner absent", out.Trace.Text)
		}
		if len(out.Trace.ToolCalls) != 1 || out.Trace.ToolCalls[0].ID != "tc-1" {
			t.Fatalf("Trace.ToolCalls = %+v, want the single streamed tool step tc-1", out.Trace.ToolCalls)
		}
		totalUnits := utf16Len(out.Trace.Text)
		var rebuilt strings.Builder
		sawToolStep := false
		for _, st := range out.Trace.Steps {
			if st.Kind == "tool" {
				sawToolStep = true
				continue
			}
			if st.Kind != "text" {
				continue
			}
			if st.TextLen <= 0 || st.TextOffset < 0 {
				t.Fatalf("text step %s has invalid range offset=%d len=%d", st.ID, st.TextOffset, st.TextLen)
			}
			if st.TextOffset+st.TextLen > totalUnits {
				t.Fatalf("text step %s range [%d,%d) exceeds the %d UTF-16 code units of Trace.Text %q",
					st.ID, st.TextOffset, st.TextOffset+st.TextLen, totalUnits, out.Trace.Text)
			}
			start := utf16OffsetToByteOffset(out.Trace.Text, st.TextOffset)
			end := utf16OffsetToByteOffset(out.Trace.Text, st.TextOffset+st.TextLen)
			if start < 0 || end < start || end > len(out.Trace.Text) {
				t.Fatalf("text step %s range [%d,%d) does not map into Trace.Text (%d bytes)",
					st.ID, st.TextOffset, st.TextOffset+st.TextLen, len(out.Trace.Text))
			}
			rebuilt.WriteString(out.Trace.Text[start:end])
		}
		if !sawToolStep {
			t.Fatalf("Trace.Steps = %+v, want the streamed tool step preserved", out.Trace.Steps)
		}
		if rebuilt.String() != out.Trace.Text {
			t.Fatalf("text steps rebuild %q, want the exact Trace.Text %q (offsets must stay valid and contiguous)", rebuilt.String(), out.Trace.Text)
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + one in-place continuation)", len(texts))
		}
		if sids[0] == "" || sids[0] != sids[1] {
			t.Fatalf("provider session ids = %v, want the same live acpSessionID on both calls", sids)
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
	})

	// S17: a delayed stream that lands while the turn is parked in the bounded recovery
	// backoff is the natural recovery. Immediately after the wait the live turn text is
	// re-snapshotted and the decision re-evaluated on that fresh state, so a stale verdict (a
	// transient inline banner, or an empty post-tool completion) must never issue a
	// continuation prompt and must never fall through to an exhausted failure: exactly one
	// session/prompt, the live driver stays attached, and the turn returns the streamed text
	// (review seq:1488/1494).
	t.Run("S17_DelayedStreamedRecoveryDuringBackoffRecoversWithoutContinuation", func(t *testing.T) {
		// The delayed text is longer than the stale driver snapshot, so the post-wait
		// re-snapshot is authoritative for the finalized answer.
		const delayed = "Recovered on its own: the log rotation timer is active, the last two runs exited 0, and the rotated archives are still inside the retention window."
		never := SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}
		cases := []struct {
			name string
			// first is the stale driver-reported result whose recovery decision is still
			// pending when the backoff wait starts.
			first SessionPromptResult
			// stream replays the frames the engine emitted for the initial prompt.
			stream func(mgr *WorkerManager, sid string)
			// delayedChunk is what streams while the turn sleeps in the backoff wait.
			delayedChunk string
			// wantText is the finalized assistant text of the recovered turn.
			wantText string
		}{
			{
				name:  "transient_banner_then_delayed_text",
				first: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"},
				stream: func(mgr *WorkerManager, sid string) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, notFoundBanner)
				},
				// The delayed block arrives as its own paragraph, which is exactly what breaks
				// the tight banner envelope: nothing is rolled back on a natural recovery, so
				// the streamed banner stays in the accumulated text.
				delayedChunk: "\n\n" + delayed,
				wantText:     notFoundBanner + "\n\n" + delayed,
			},
			{
				name:  "empty_completion_then_delayed_text",
				first: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"},
				stream: func(mgr *WorkerManager, sid string) {
					streamToolCall(mgr, sid, "tc-1")
				},
				delayedChunk: delayed,
				wantText:     delayed,
			},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: tc.first},
					{res: never},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 || tc.stream == nil {
						return
					}
					tc.stream(mgr, sid)
				},
			})
			// The delayed text streams from inside the bounded backoff wait, exactly like a live
			// engine flushing buffered session/update frames while ace-lab is parked.
			fired := false
			clock.setOnAfter(func() {
				if fired {
					return
				}
				fired = true
				streamText(mgr, sid, tc.delayedChunk)
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("%s: RunTurn: %v, want the delayed streamed text to recover the turn without an exhausted recovery failure", tc.name, err)
			}
			if out.AssistantText != tc.wantText {
				t.Fatalf("%s: AssistantText = %q, want the streamed text %q", tc.name, out.AssistantText, tc.wantText)
			}
			texts, _, closes := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("%s: prompt calls = %d, want 1 (a natural recovery must never issue a continuation prompt)", tc.name, len(texts))
			}
			if closes != 0 {
				t.Fatalf("%s: driver closeCount = %d, want 0 (the recovered live driver must stay attached)", tc.name, closes)
			}
		}
	})

	// S18: an explicit error stop reason must never override the permanent-banner verdict. A
	// permanent inline banner (authentication, quota/rate limit) rendered after a tool loop
	// ends the turn after exactly one session/prompt even when the driver also reported
	// stop_reason "error" (review seq:1489).
	t.Run("S18_ExplicitErrorStopReasonWithPermanentBannerNeverAutoContinues", func(t *testing.T) {
		banners := []string{
			"UNAUTHENTICATED (code 401): invalid api key",
			"RESOURCE_EXHAUSTED (code 429): quota exceeded",
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 10+i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "error"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			texts, _, closes := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("banner %q: prompt calls = %d, want 1 (a permanent banner must never be auto-continued, not even behind an explicit error stop reason)", banner, len(texts))
			}
			if closes != 0 {
				t.Fatalf("banner %q: driver closeCount = %d, want 0", banner, closes)
			}
			if out.AssistantText != banner {
				t.Fatalf("banner %q: AssistantText = %q, want the non-recoverable banner preserved verbatim", banner, out.AssistantText)
			}
		}
	})

	// S19: pre-tool prose that survives a banner rollback must never short-circuit the second
	// error-recovery attempt. An empty continuation keeps the sticky error-recovery state
	// alive, so the full 2-attempt budget is always spent: continuation 2 either recovers on
	// top of the surviving prose ("<prose>\n\n<recovered>") or, when it is also empty,
	// exhausts the budget and fails through the errored-session cleanup path (review
	// seq:1495).
	t.Run("S19_PreToolProseWithEmptyContinuationKeepsFullErrorRecoveryBudget", func(t *testing.T) {
		const interim = "Checking logs..."
		const finalAnswer = "The log rotation job is healthy."
		cases := []struct {
			name     string
			steps    []scriptedContinuationStep
			wantErr  bool
			wantText string
		}{
			{
				name: "second_continuation_recovers",
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: interim + notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: finalAnswer, ToolCalls: 0, StopReason: "end_turn"}},
				},
				wantText: interim + "\n\n" + finalAnswer,
			},
			{
				name: "second_continuation_also_empty_exhausts",
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: interim + notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
				},
				wantErr: true,
			},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 20+i, 0, 0, time.UTC))
			mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: tc.steps,
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						return
					}
					streamText(mgr, sid, interim)
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, notFoundBanner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			texts, sids, closes := drv.snapshot()
			if len(texts) != 3 {
				t.Fatalf("%s: prompt calls = %d, want 3 (initial + the full 2-attempt error-recovery budget)", tc.name, len(texts))
			}
			for j := 1; j < len(texts); j++ {
				if !strings.Contains(texts[j], emptyPostToolContinuationPrompt) {
					t.Fatalf("%s: call %d prompt = %q, want the recovery continuation prompt", tc.name, j+1, texts[j])
				}
				if sids[j] == "" || sids[j] != sids[0] {
					t.Fatalf("%s: provider session ids = %v, want the same live acpSessionID across every recovery prompt", tc.name, sids)
				}
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%s: RunTurn err = nil, want the exhausted error-recovery budget to fail the turn", tc.name)
				}
				if !strings.Contains(err.Error(), "post-tool recovery continuation exhausted") {
					t.Fatalf("%s: RunTurn err = %v, want an exhausted recovery budget error", tc.name, err)
				}
				if !strings.Contains(err.Error(), "NOT_FOUND") {
					t.Fatalf("%s: RunTurn err = %v, want the scrubbed banner reason recorded on the exhaustion error", tc.name, err)
				}
				assertSessionErrored(t, store, sid)
				continue
			}
			if err != nil {
				t.Fatalf("%s: RunTurn: %v, want continuation 2 to recover the turn", tc.name, err)
			}
			if out.AssistantText != tc.wantText {
				t.Fatalf("%s: AssistantText = %q, want the surviving pre-tool prose plus the recovered continuation %q", tc.name, out.AssistantText, tc.wantText)
			}
			if strings.Contains(out.AssistantText, "NOT_FOUND") {
				t.Fatalf("%s: AssistantText = %q, want the rolled-back banner absent", tc.name, out.AssistantText)
			}
			if closes != 0 {
				t.Fatalf("%s: driver closeCount = %d, want 0 (the live driver must stay open across both continuations)", tc.name, closes)
			}
		}
	})

	// S20: an explicit error stop reason on a turn that already streamed partial post-tool
	// prose, followed by a transient banner on continuation 1, must strip that banner (it may
	// never leak into the answer) and still spend continuation 2, which recovers cleanly on
	// top of the surviving prose (review seq:1496 & seq:1492).
	t.Run("S20_PartialPostToolProseThenContinuationBannerRecoversOnSecondContinuation", func(t *testing.T) {
		const interim = "Checking logs..."
		const partial = "Running the rotation dry-run next..."
		const finalAnswer = "The log rotation job is healthy."
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 30, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: interim + "\n\n" + partial, ToolCalls: 2, StopReason: "error"}},
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: finalAnswer, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				switch idx {
				case 0:
					streamText(mgr, sid, interim)
					streamToolCall(mgr, sid, "tc-1")
					streamToolCall(mgr, sid, "tc-2")
					streamText(mgr, sid, partial)
				case 1:
					// The recovery continuation runs a fresh tool step and then renders the
					// transient 404 banner after it.
					streamToolCall(mgr, sid, "tc-3")
					streamText(mgr, sid, notFoundBanner)
				default:
					streamText(mgr, sid, finalAnswer)
				}
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v, want the second continuation to recover the turn", err)
		}
		const wantText = interim + "\n\n" + partial + "\n\n" + finalAnswer
		if out.AssistantText != wantText {
			t.Fatalf("AssistantText = %q, want %q (surviving partial post-tool prose + separator + clean continuation)", out.AssistantText, wantText)
		}
		if strings.Contains(out.AssistantText, "NOT_FOUND") {
			t.Fatalf("AssistantText = %q, want the continuation's 404 banner stripped and never leaked", out.AssistantText)
		}
		if out.Trace == nil {
			t.Fatal("Trace = nil, want the finalized turn trace")
		}
		if strings.Contains(out.Trace.Text, "NOT_FOUND") {
			t.Fatalf("Trace.Text = %q, want the continuation's 404 banner stripped and never leaked", out.Trace.Text)
		}
		texts, sids, closes := drv.snapshot()
		if len(texts) != 3 {
			t.Fatalf("prompt calls = %d, want 3 (initial + 2 bounded error-recovery continuations)", len(texts))
		}
		for j := 1; j < len(texts); j++ {
			if !strings.Contains(texts[j], emptyPostToolContinuationPrompt) {
				t.Fatalf("call %d prompt = %q, want it to contain the recovery continuation prompt", j+1, texts[j])
			}
			if sids[j] == "" || sids[j] != sids[0] {
				t.Fatalf("provider session ids = %v, want the same live acpSessionID across every recovery prompt", sids)
			}
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0 (the live driver must stay open across the recovered continuation)", closes)
		}
	})

	// S21: a recovery continuation that ends with a deliberate terminal stop reason
	// (max_cost_usd / cancelled) and no text is the engine's final word: the turn ends
	// cleanly with the already-rolled-back text, no exhausted-budget error, and the live
	// driver is never detached or errored (review seq:1493).
	t.Run("S21_TerminalStopReasonOnRecoveryContinuationEndsCleanly", func(t *testing.T) {
		for i, reason := range []string{"max_cost_usd", "cancelled"} {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 40+i, 0, 0, time.UTC))
			mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: reason}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						return
					}
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, notFoundBanner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("stop_reason %q: RunTurn: %v, want a terminal stop reason on the recovery continuation to end the turn cleanly", reason, err)
			}
			if out.StopReason != reason {
				t.Fatalf("stop_reason %q: StopReason = %q, want the terminal continuation stop reason recorded verbatim", reason, out.StopReason)
			}
			if out.AssistantText != "" {
				t.Fatalf("stop_reason %q: AssistantText = %q, want the rolled-back banner absent from the finalized answer", reason, out.AssistantText)
			}
			texts, _, closes := drv.snapshot()
			if len(texts) != 2 {
				t.Fatalf("stop_reason %q: prompt calls = %d, want 2 (initial + the single recovery continuation that hit the terminal stop)", reason, len(texts))
			}
			if closes != 0 {
				t.Fatalf("stop_reason %q: driver closeCount = %d, want 0 (a terminal stop must never detach the live driver)", reason, closes)
			}
			var state string
			if qerr := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, sid).Scan(&state); qerr != nil {
				t.Fatalf("stop_reason %q: query sessions row %s: %v", reason, sid, qerr)
			}
			if state == "errored" {
				t.Fatalf("stop_reason %q: attention_state = %q, want the terminal stop to end the turn without the errored cleanup", reason, state)
			}
		}
	})

	// S22: permanent-status-code banners wrapped in a leading provider envelope — and JSON
	// error objects keyed by error_code / status_code — are still permanent failures, so they
	// are never auto-continued: exactly one session/prompt and the banner preserved verbatim
	// (review seq:1497).
	t.Run("S22_WrappedPermanentBannersNeverAutoContinue", func(t *testing.T) {
		banners := []string{
			"Error: CANCELLED: request canceled",
			"API Error: FAILED_PRECONDITION: missing index",
			`{"error_code":400,"message":"bad"}`,
			`{"status_code":403,"message":"denied"}`,
		}
		for i, raw := range banners {
			banner := raw
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 45+2*i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q: RunTurn: %v", banner, err)
			}
			texts, _, closes := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("banner %q: prompt calls = %d, want 1 (a wrapped permanent banner must never be auto-continued)", banner, len(texts))
			}
			if closes != 0 {
				t.Fatalf("banner %q: driver closeCount = %d, want 0", banner, closes)
			}
			if out.AssistantText != banner {
				t.Fatalf("banner %q: AssistantText = %q, want the non-recoverable banner preserved verbatim", banner, out.AssistantText)
			}
		}
	})

	// S23: a cancellation that lands during the backoff of the second recovery attempt must
	// abort the turn with context.Canceled instead of spending the attempt or surfacing the
	// exhausted-budget error: the context is re-checked immediately after every wait
	// (review seq:1498).
	t.Run("S23_CancelBeforeSecondRecoveryAttemptReturnsContextCanceled", func(t *testing.T) {
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 21, 50, 0, 0, time.UTC))
		turnCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 1, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: "", ToolCalls: 0, StopReason: "end_turn"}},
				{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					return
				}
				streamToolCall(mgr, sid, "tc-1")
				streamText(mgr, sid, notFoundBanner)
			},
		})
		// The empty first continuation keeps the error-recovery loop alive, so the second
		// backoff wait is the checkpoint right before attempt 2.
		waits := 0
		clock.setOnAfter(func() {
			waits++
			if waits == 2 {
				cancel()
			}
		})

		_, err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err == nil {
			t.Fatal("RunTurn err = nil, want context.Canceled")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunTurn err = %v, want context.Canceled", err)
		}
		if strings.Contains(err.Error(), "post-tool recovery continuation exhausted") {
			t.Fatalf("RunTurn err = %v, want cancellation, not the exhausted recovery budget", err)
		}
		texts, _, _ := drv.snapshot()
		if len(texts) != 2 {
			t.Fatalf("prompt calls = %d, want 2 (initial + the single recovery continuation issued before the cancel)", len(texts))
		}
	})

	// S24: a continuation that surfaces a PERMANENT banner (401 UNAUTHENTICATED, 429
	// RESOURCE_EXHAUSTED quota) must fail the turn even when the continuation was triggered by
	// an empty_text decision rather than an error recovery: returning err == nil with empty
	// text would hide a real authentication/quota failure behind a silent success
	// (review seq:1513/1518/1520).
	t.Run("S24_PermanentBannerOnEmptyTextContinuationFailsTurnAndMarksSessionErrored", func(t *testing.T) {
		cases := []struct {
			name       string
			banner     string
			stopReason string
			streamed   bool
		}{
			{name: "streamed_401_end_turn", banner: "\u26a0 UNAUTHENTICATED (code 401): invalid api key", stopReason: "end_turn", streamed: true},
			{name: "non_streamed_429_error_stop", banner: "\u26a0 RESOURCE_EXHAUSTED (code 429): quota exceeded", stopReason: "error", streamed: false},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 22, i*3, 0, 0, time.UTC))
			mgr, drv, store, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					// Initial turn: two streamed tool calls and zero text -> empty_text decision.
					{res: SessionPromptResult{Text: "", ToolCalls: 2, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: tc.banner, ToolCalls: 2, StopReason: tc.stopReason}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 2, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					switch idx {
					case 0:
						streamToolCall(mgr, sid, "tc-1")
						streamToolCall(mgr, sid, "tc-2")
					case 1:
						if tc.streamed {
							streamText(mgr, sid, tc.banner)
						}
					}
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err == nil {
				t.Fatalf("%s: RunTurn err = nil, want an explicit failure error for the permanent banner %q", tc.name, tc.banner)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 2 {
				t.Fatalf("%s: prompt calls = %d, want 2 (initial + exactly one continuation, never a retry of a permanent failure)", tc.name, len(texts))
			}
			if strings.Contains(out.AssistantText, "UNAUTHENTICATED") || strings.Contains(out.AssistantText, "RESOURCE_EXHAUSTED") {
				t.Fatalf("%s: AssistantText = %q, want the permanent banner absent", tc.name, out.AssistantText)
			}
			assertSessionErrored(t, store, sid)
		}
	})

	// S25: the continuation banner candidate must be derived from the tool-call count delta,
	// not from the post-tool boundary alone. Both a continuation that streams no new tool
	// (preFollowTextLen == 0 and needSep == false) and one that streams a new tool but reports
	// its banner only through the non-streamed cres.Text must still be detected and rolled
	// back instead of being clobbered to an empty candidate (review seq:1519).
	t.Run("S25_NonStreamedContinuationBannerCandidateIsNeverClobbered", func(t *testing.T) {
		cases := []struct {
			name          string
			streamNewTool bool
		}{
			{name: "no_new_tool", streamNewTool: false},
			{name: "new_tool_no_streamed_text", streamNewTool: true},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 22, 30+i*3, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 2, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: notFoundBanner, ToolCalls: 2, StopReason: "end_turn"}},
					{res: SessionPromptResult{Text: cleanAnswer, ToolCalls: 2, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					switch idx {
					case 0:
						streamToolCall(mgr, sid, "tc-1")
						streamToolCall(mgr, sid, "tc-2")
						streamText(mgr, sid, notFoundBanner)
					case 1:
						if tc.streamNewTool {
							streamToolCall(mgr, sid, "tc-3")
						}
					case 2:
						streamText(mgr, sid, cleanAnswer)
					}
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("%s: RunTurn: %v", tc.name, err)
			}
			texts, _, _ := drv.snapshot()
			if len(texts) != 3 {
				t.Fatalf("%s: prompt calls = %d, want 3 (initial + the banner continuation + the final recovery)", tc.name, len(texts))
			}
			if strings.Contains(out.AssistantText, "NOT_FOUND") || strings.Contains(out.AssistantText, "404") {
				t.Fatalf("%s: AssistantText = %q, want the transient 404 banner rolled back", tc.name, out.AssistantText)
			}
			if out.AssistantText != cleanAnswer {
				t.Fatalf("%s: AssistantText = %q, want only the clean recovered answer %q", tc.name, out.AssistantText, cleanAnswer)
			}
		}
	})

	// S26: a driver that streams tool_call updates with ZERO streamed text and delivers a
	// permanent banner only through the non-streamed res.Text snapshot must not be
	// auto-continued, not even with an explicit error stop reason (review seq:1514).
	t.Run("S26_NonStreamedPermanentBannerInResTextBlocksExplicitErrorContinuation", func(t *testing.T) {
		const banner = "\u26a0 UNAUTHENTICATED (code 401): invalid api key"
		clock := newInstantBackoffClock(time.Date(2026, 12, 30, 23, 10, 0, 0, time.UTC))
		mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
			steps: []scriptedContinuationStep{
				{res: SessionPromptResult{Text: banner, ToolCalls: 1, StopReason: "error"}},
				{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
			},
			stream: func(mgr *WorkerManager, sid string, idx int) {
				if idx > 0 {
					return
				}
				// Tool step streamed, zero agent_message_chunk frames: the whole assistant
				// text arrives only through the non-streamed res.Text snapshot.
				streamToolCall(mgr, sid, "tc-1")
			},
		})

		out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		texts, _, closes := drv.snapshot()
		if len(texts) != 1 {
			t.Fatalf("prompt calls = %d, want 1 (a non-streamed permanent banner must block the explicit-error continuation)", len(texts))
		}
		if closes != 0 {
			t.Fatalf("driver closeCount = %d, want 0", closes)
		}
		if out.AssistantText != banner {
			t.Fatalf("AssistantText = %q, want the non-recoverable banner preserved verbatim", out.AssistantText)
		}
	})

	// S27: the JSON status-field matcher must also recognize the "status_code" key, so JSON
	// banners such as {"error":{"status_code":"CANCELLED",...}} are classified as permanent
	// and never auto-continued (review seq:1521).
	t.Run("S27_JSONStatusCodeKeyPermanentBannersNeverAutoContinue", func(t *testing.T) {
		cases := []struct {
			banner     string
			stopReason string
		}{
			{banner: `{"error":{"status_code":"CANCELLED","message":"canceled"}}`, stopReason: "end_turn"},
			{banner: `{"error":{"status_code":"CANCELLED","message":"canceled"}}`, stopReason: "error"},
			{banner: `{"error":{"status_code":"CANCELED","message":"canceled"}}`, stopReason: "end_turn"},
			{banner: `{"error":{"status_code":"UNAUTHENTICATED","message":"invalid api key"}}`, stopReason: "end_turn"},
		}
		for i, tc := range cases {
			clock := newInstantBackoffClock(time.Date(2026, 12, 30, 23, 20+i, 0, 0, time.UTC))
			mgr, drv, _, _, sid := newBannerRun(t, clock, bannerRunOpts{
				steps: []scriptedContinuationStep{
					{res: SessionPromptResult{Text: tc.banner, ToolCalls: 1, StopReason: tc.stopReason}},
					{res: SessionPromptResult{Text: "must never be reached", ToolCalls: 1, StopReason: "end_turn"}},
				},
				stream: func(mgr *WorkerManager, sid string, idx int) {
					if idx > 0 {
						return
					}
					streamToolCall(mgr, sid, "tc-1")
					streamText(mgr, sid, tc.banner)
				},
			})

			out, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "original user prompt"})
			if err != nil {
				t.Fatalf("banner %q (%s): RunTurn: %v", tc.banner, tc.stopReason, err)
			}
			texts, _, closes := drv.snapshot()
			if len(texts) != 1 {
				t.Fatalf("banner %q (%s): prompt calls = %d, want 1 (a status_code JSON permanent banner must never be auto-continued)", tc.banner, tc.stopReason, len(texts))
			}
			if closes != 0 {
				t.Fatalf("banner %q (%s): driver closeCount = %d, want 0", tc.banner, tc.stopReason, closes)
			}
			if out.AssistantText != tc.banner {
				t.Fatalf("banner %q (%s): AssistantText = %q, want the non-recoverable banner preserved verbatim", tc.banner, tc.stopReason, out.AssistantText)
			}
		}
	})
}

// laneTestDriver is a deterministic EngineDriver used by the dedicated subprocess lane
// regression tests. Prompt signals that it started and then parks until the test releases
// it or the turn context is canceled, so concurrency accounting is asserted with channels
// and atomics only (zero sleeps, no wall-clock dependence).
type laneTestDriver struct {
	mu          sync.Mutex
	clock       config.Clock
	lastUsed    time.Time
	alive       atomic.Bool
	acpSID      string
	prompts     atomic.Int32
	closes      atomic.Int32
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

var _ driverHealthChecker = (*laneTestDriver)(nil)

func newLaneTestDriver(clock config.Clock, sid string) *laneTestDriver {
	d := &laneTestDriver{
		clock:   clock,
		acpSID:  sid,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	if clock != nil {
		d.lastUsed = clock.Now()
	}
	d.alive.Store(true)
	return d
}

func (d *laneTestDriver) PID() int            { return 0 }
func (d *laneTestDriver) Alive() bool         { return d.alive.Load() }
func (d *laneTestDriver) LastUsed() time.Time { d.mu.Lock(); defer d.mu.Unlock(); return d.lastUsed }
func (d *laneTestDriver) Touch() {
	d.mu.Lock()
	if d.clock != nil {
		d.lastUsed = d.clock.Now()
	}
	d.mu.Unlock()
}
func (d *laneTestDriver) NewSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return d.acpSID, nil
}
func (d *laneTestDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *laneTestDriver) ForkSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *laneTestDriver) Prompt(ctx context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
	d.prompts.Add(1)
	d.startOnce.Do(func() { close(d.started) })
	select {
	case <-d.release:
	case <-ctx.Done():
		return SessionPromptResult{}, ctx.Err()
	}
	return SessionPromptResult{Text: "lane-ok", StopReason: "end_turn"}, nil
}
func (d *laneTestDriver) Steer(_ context.Context, _, _ string) (bool, error) { return false, nil }
func (d *laneTestDriver) CancelSession(_ string) error                       { return nil }
func (d *laneTestDriver) Close() {
	d.alive.Store(false)
	d.closes.Add(1)
}

// promptStarted reports whether Prompt has been entered at least once.
func (d *laneTestDriver) promptStarted() bool {
	if d == nil {
		return false
	}
	select {
	case <-d.started:
		return true
	default:
		return false
	}
}

// releaseTurn unblocks a parked Prompt call exactly once.
func (d *laneTestDriver) releaseTurn() {
	if d == nil {
		return
	}
	d.releaseOnce.Do(func() { close(d.release) })
}

// laneDriverRegistry hands out laneTestDriver instances keyed by session ID and records the
// lane each session spawned with, so tests can assert that queued turns never spawn drivers.
type laneDriverRegistry struct {
	mu      sync.Mutex
	byID    map[string]*laneTestDriver
	lanes   map[string]SubprocessLane
	spawns  []string
	onSpawn func(cfg SessionConfig)
}

func newLaneDriverRegistry() *laneDriverRegistry {
	return &laneDriverRegistry{
		byID:  make(map[string]*laneTestDriver),
		lanes: make(map[string]SubprocessLane),
	}
}

func (r *laneDriverRegistry) factory(clock config.Clock) DriverFactory {
	return func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
		d := newLaneTestDriver(clock, cfg.SessionID+"-acp")
		r.mu.Lock()
		r.byID[cfg.SessionID] = d
		r.lanes[cfg.SessionID] = cfg.SubprocessLane
		r.spawns = append(r.spawns, cfg.SessionID)
		hook := r.onSpawn
		r.mu.Unlock()
		if hook != nil {
			hook(cfg)
		}
		return d, nil
	}
}

func (r *laneDriverRegistry) get(sid string) *laneTestDriver {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byID[sid]
}

func (r *laneDriverRegistry) spawned(sid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.byID[sid]
	return ok
}

func (r *laneDriverRegistry) laneOf(sid string) (SubprocessLane, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lane, ok := r.lanes[sid]
	return lane, ok
}

func (r *laneDriverRegistry) setOnSpawn(fn func(cfg SessionConfig)) {
	r.mu.Lock()
	r.onSpawn = fn
	r.mu.Unlock()
}

func (r *laneDriverRegistry) releaseTurn(sid string) { r.get(sid).releaseTurn() }

// laneSemState returns the semaphore backing lane plus its live in-use and waiter counts.
func laneSemState(mgr *WorkerManager, lane SubprocessLane) (sem *subprocessSemaphore, inUse, waiters int) {
	mgr.mu.Lock()
	switch normalizeSubprocessLane(lane) {
	case SubprocessLaneAutoTitle:
		sem = mgr.autoTitleSem
	case SubprocessLaneSideSession:
		sem = mgr.sideSessionSem
	case SubprocessLaneCompaction:
		sem = mgr.compactionSem
	default:
		sem = mgr.subprocSem
	}
	mgr.mu.Unlock()
	if sem == nil {
		return nil, 0, 0
	}
	sem.mu.Lock()
	defer sem.mu.Unlock()
	return sem, sem.inUse, len(sem.waiters)
}

// waitForLaneState polls cond, yielding to runnable goroutines between checks. It never
// sleeps, so the fake clock stays the only time source for the code under test.
func waitForLaneState(t *testing.T, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", label)
		}
		runtime.Gosched()
	}
}

type laneTurnResult struct {
	sid string
	res TurnResult
	err error
}

func awaitLaneTurn(t *testing.T, ch <-chan laneTurnResult, label string) laneTurnResult {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return laneTurnResult{}
	}
}

// laneSemExpect asserts the live in-use and waiter counts of lane's semaphore.
func laneSemExpect(t *testing.T, mgr *WorkerManager, lane SubprocessLane, wantInUse, wantWaiters int) {
	t.Helper()
	sem, inUse, waiters := laneSemState(mgr, lane)
	if sem == nil {
		t.Fatalf("lane %q semaphore was never created", lane)
	}
	if inUse != wantInUse || waiters != wantWaiters {
		t.Fatalf("lane %q semaphore = (inUse=%d, waiters=%d), want (%d, %d)", lane, inUse, waiters, wantInUse, wantWaiters)
	}
}

// TestDedicatedSubprocessLanesIsolationAndCap proves that the dedicated auto_title and
// side_session lanes run independently of a fully saturated shared main pool, enforce their
// own 1-slot cap, drop canceled waiters cleanly, and drain back to zero when released.
func TestDedicatedSubprocessLanesIsolationAndCap(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	reg := newLaneDriverRegistry()
	mgr := NewWorkerManager(
		WithClock(fc),
		WithMaxConcurrentSubprocesses(2),
		WithManagerLimits(4, 5*time.Minute, 60*time.Second, time.Second, time.Second),
		WithDriverFactory("lane_stub", reg.factory(fc)),
	)
	defer mgr.Shutdown(ctx)

	register := func(sid string, depth int, lane SubprocessLane) {
		t.Helper()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       sid,
			EngineID:        "eng-lane",
			EngineSpec:      config.EngineSpec{Kind: "lane_stub"},
			ModelID:         "m-lane",
			RoleID:          config.RoleImplementer,
			Profile:         defaultProfile(),
			WorktreePath:    worktree,
			RuntimeDir:      runtimeDir,
			SubprocessDepth: depth,
			SubprocessLane:  lane,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
	}
	startTurn := func(turnCtx context.Context, sid string) <-chan laneTurnResult {
		ch := make(chan laneTurnResult, 1)
		go func() {
			res, err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "lane " + sid})
			ch <- laneTurnResult{sid: sid, res: res, err: err}
		}()
		return ch
	}
	waitStarted := func(sid string) {
		t.Helper()
		waitForLaneState(t, "Prompt start for "+sid, func() bool { return reg.get(sid).promptStarted() })
	}

	const (
		mainRoot  = "s-lane-main-root"
		mainChild = "s-lane-main-child"
		at1       = "s-lane-auto-title-1"
		at2       = "s-lane-auto-title-2"
		at3       = "s-lane-auto-title-3"
		side1     = "s-lane-side-session-1"
		side2     = "s-lane-side-session-2"
		side3     = "s-lane-side-session-3"
	)

	// 1. Saturate the shared main pool: one depth-0 root turn plus one depth-1 child turn.
	register(mainRoot, 0, SubprocessLaneMain)
	register(mainChild, 1, SubprocessLaneMain)
	rootDone := startTurn(ctx, mainRoot)
	waitStarted(mainRoot)
	childDone := startTurn(ctx, mainChild)
	waitStarted(mainChild)
	laneSemExpect(t, mgr, SubprocessLaneMain, 2, 0)
	mgr.mu.Lock()
	mainCap := mgr.subprocessCapLocked()
	mgr.mu.Unlock()
	if mainCap != 2 {
		t.Fatalf("main subprocess cap = %d, want 2", mainCap)
	}

	// 2. Both dedicated lanes start and enter Prompt while the main pool is 100% saturated.
	register(at1, 0, SubprocessLaneAutoTitle)
	register(side1, 0, SubprocessLaneSideSession)
	at1Done := startTurn(ctx, at1)
	side1Done := startTurn(ctx, side1)
	waitStarted(at1)
	waitStarted(side1)
	laneSemExpect(t, mgr, SubprocessLaneAutoTitle, 1, 0)
	laneSemExpect(t, mgr, SubprocessLaneSideSession, 1, 0)
	laneSemExpect(t, mgr, SubprocessLaneMain, 2, 0)

	// 3. A 2nd turn per dedicated lane parks on that lane's own semaphore (cap == 1) and must
	// not spawn a driver before its permit is granted.
	register(at2, 0, SubprocessLaneAutoTitle)
	register(side2, 0, SubprocessLaneSideSession)
	at2Done := startTurn(ctx, at2)
	side2Done := startTurn(ctx, side2)
	waitForLaneState(t, "auto_title waiter registration", func() bool {
		_, inUse, waiters := laneSemState(mgr, SubprocessLaneAutoTitle)
		return inUse == 1 && waiters == 1
	})
	waitForLaneState(t, "side_session waiter registration", func() bool {
		_, inUse, waiters := laneSemState(mgr, SubprocessLaneSideSession)
		return inUse == 1 && waiters == 1
	})
	if reg.spawned(at2) || reg.spawned(side2) {
		t.Fatal("queued dedicated-lane turns spawned a driver before their permit was granted")
	}

	// 4. A 3rd queue slot per dedicated lane is canceled and must be removed cleanly.
	register(at3, 0, SubprocessLaneAutoTitle)
	register(side3, 0, SubprocessLaneSideSession)
	at3Ctx, at3Cancel := context.WithCancel(ctx)
	side3Ctx, side3Cancel := context.WithCancel(ctx)
	defer at3Cancel()
	defer side3Cancel()
	at3Done := startTurn(at3Ctx, at3)
	side3Done := startTurn(side3Ctx, side3)
	waitForLaneState(t, "second auto_title waiter", func() bool {
		_, _, waiters := laneSemState(mgr, SubprocessLaneAutoTitle)
		return waiters == 2
	})
	waitForLaneState(t, "second side_session waiter", func() bool {
		_, _, waiters := laneSemState(mgr, SubprocessLaneSideSession)
		return waiters == 2
	})
	at3Cancel()
	side3Cancel()
	for _, tc := range []struct {
		ch  <-chan laneTurnResult
		lbl string
	}{{at3Done, "canceled auto_title waiter"}, {side3Done, "canceled side_session waiter"}} {
		out := awaitLaneTurn(t, tc.ch, tc.lbl)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("%s RunTurn err = %v, want context.Canceled", tc.lbl, out.err)
		}
	}
	laneSemExpect(t, mgr, SubprocessLaneAutoTitle, 1, 1)
	laneSemExpect(t, mgr, SubprocessLaneSideSession, 1, 1)
	if reg.spawned(at3) || reg.spawned(side3) {
		t.Fatal("canceled dedicated-lane waiters spawned a driver")
	}

	// 5. Releasing the holders lets every queued turn acquire its permit and complete.
	for _, sid := range []string{mainRoot, mainChild, at1, side1} {
		reg.releaseTurn(sid)
	}
	waitStarted(at2)
	waitStarted(side2)
	reg.releaseTurn(at2)
	reg.releaseTurn(side2)
	for _, tc := range []struct {
		ch  <-chan laneTurnResult
		lbl string
	}{
		{rootDone, mainRoot}, {childDone, mainChild}, {at1Done, at1},
		{side1Done, side1}, {at2Done, at2}, {side2Done, side2},
	} {
		out := awaitLaneTurn(t, tc.ch, tc.lbl+" turn completion")
		if out.err != nil {
			t.Fatalf("%s RunTurn err = %v, want nil", tc.lbl, out.err)
		}
		if out.res.AssistantText != "lane-ok" {
			t.Fatalf("%s AssistantText = %q, want lane-ok", tc.lbl, out.res.AssistantText)
		}
	}
	for _, lane := range []SubprocessLane{SubprocessLaneMain, SubprocessLaneAutoTitle, SubprocessLaneSideSession} {
		laneSemExpect(t, mgr, lane, 0, 0)
	}
}

// TestDedicatedSubprocessLanePermitReleaseIgnoresMainCap proves that releasing a dedicated
// lane permit wakes at most the lane's own single slot even when the caller passes a large
// main-lane capacity, so both queued waiters are never granted at once.
func TestDedicatedSubprocessLanePermitReleaseIgnoresMainCap(t *testing.T) {
	const mainCap = 6
	for _, lane := range []SubprocessLane{SubprocessLaneAutoTitle, SubprocessLaneSideSession} {
		t.Run(string(lane), func(t *testing.T) {
			ctx := context.Background()
			mgr := NewWorkerManager(WithMaxConcurrentSubprocesses(mainCap))
			defer mgr.Shutdown(ctx)

			sem, laneCap := mgr.subprocessSemAndCapForLane(lane)
			if laneCap != dedicatedLaneWarmLimit {
				t.Fatalf("lane %q release cap = %d, want %d", lane, laneCap, dedicatedLaneWarmLimit)
			}
			if sem == nil || !sem.dedicated || sem.maxTotal != 1 {
				t.Fatalf("lane %q semaphore = %+v, want a dedicated 1-slot semaphore", lane, sem)
			}

			holder, err := mgr.acquireSubprocessPermitHandle(ctx, 0, lane)
			if err != nil {
				t.Fatalf("holder acquire: %v", err)
			}
			laneSemExpect(t, mgr, lane, 1, 0)

			type laneAcquire struct {
				permit *subprocPermit
				err    error
			}
			results := make(chan laneAcquire, 2)
			waitCtx, cancelWaiters := context.WithCancel(ctx)
			defer cancelWaiters()
			for i := 0; i < 2; i++ {
				go func() {
					p, aerr := mgr.acquireSubprocessPermitHandle(waitCtx, 0, lane)
					results <- laneAcquire{permit: p, err: aerr}
				}()
			}
			waitForLaneState(t, "two queued waiters", func() bool {
				_, inUse, waiters := laneSemState(mgr, lane)
				return inUse == 1 && waiters == 2
			})

			// Releasing with the main-lane cap must still grant only one waiter.
			if !holder.releaseWithCap(mainCap) {
				t.Fatal("holder.releaseWithCap = false, want true")
			}
			if holder.releaseWithCap(mainCap) {
				t.Fatal("second holder.releaseWithCap = true, want false")
			}
			laneSemExpect(t, mgr, lane, 1, 1)

			var first laneAcquire
			select {
			case first = <-results:
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for the single woken waiter")
			}
			if first.err != nil || first.permit == nil {
				t.Fatalf("woken waiter = (permit=%v, err=%v), want a granted permit", first.permit, first.err)
			}
			laneSemExpect(t, mgr, lane, 1, 1)

			// The remaining waiter is serviced only after the granted permit is released.
			if !first.permit.releaseWithCap(mainCap) {
				t.Fatal("first waiter releaseWithCap = false, want true")
			}
			var second laneAcquire
			select {
			case second = <-results:
			case <-time.After(15 * time.Second):
				t.Fatal("timed out waiting for the second waiter after the granted permit was released")
			}
			if second.err != nil || second.permit == nil {
				t.Fatalf("second waiter = (permit=%v, err=%v), want a granted permit", second.permit, second.err)
			}
			laneSemExpect(t, mgr, lane, 1, 0)
			if !second.permit.releaseWithCap(mainCap) {
				t.Fatal("second waiter releaseWithCap = false, want true")
			}
			laneSemExpect(t, mgr, lane, 0, 0)
		})
	}
}

// TestDedicatedSubprocessLaneWarmLRUIsolationAndReapIdle proves that each dedicated lane
// owns an isolated warm-driver budget of dedicatedLaneWarmLimit (== 1), that evicting an
// idle dedicated driver never touches the main warm driver, and that ReapIdle reclaims all
// idle drivers across every lane once idleTTL elapses on the fake clock.
func TestDedicatedSubprocessLaneWarmLRUIsolationAndReapIdle(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	const idleTTL = 60 * time.Second
	fc := config.NewFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))

	var spawnMu sync.Mutex
	bySID := make(map[string]*healthFakeDriver)
	mgr := NewWorkerManager(
		WithClock(fc),
		WithManagerLimits(1, idleTTL, 60*time.Second, time.Second, time.Second),
		WithDriverFactory("lane_stub", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			d := newHealthFakeDriver(fc, cfg, cfg.SessionID+"-acp")
			spawnMu.Lock()
			bySID[cfg.SessionID] = d
			spawnMu.Unlock()
			return d, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	driverFor := func(sid string) *healthFakeDriver {
		spawnMu.Lock()
		defer spawnMu.Unlock()
		return bySID[sid]
	}
	register := func(sid string, lane SubprocessLane) {
		t.Helper()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:      sid,
			EngineID:       "eng-lane",
			EngineSpec:     config.EngineSpec{Kind: "lane_stub"},
			ModelID:        "m-lane",
			RoleID:         config.RoleImplementer,
			Profile:        defaultProfile(),
			WorktreePath:   worktree,
			RuntimeDir:     runtimeDir,
			SubprocessLane: lane,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
	}
	runTurn := func(sid string) {
		t.Helper()
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm " + sid}); err != nil {
			t.Fatalf("RunTurn(%s): %v", sid, err)
		}
	}
	attached := func(sid string) EngineDriver {
		t.Helper()
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession(%s): %v", sid, err)
		}
		ms.mu.Lock()
		defer ms.mu.Unlock()
		return ms.driver
	}
	closeCalls := func(d *healthFakeDriver) int {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.closeCalls
	}

	const (
		mainSID = "s-warm-main"
		sideOne = "s-warm-side-1"
		sideTwo = "s-warm-side-2"
		atSID   = "s-warm-auto-title"
	)

	// 1. Warm one main-lane driver.
	register(mainSID, SubprocessLaneMain)
	runTurn(mainSID)
	mainDrv := driverFor(mainSID)
	if mainDrv == nil || mgr.ActiveWarmWorkers() != 1 {
		t.Fatalf("after main turn: driver=%v ActiveWarmWorkers=%d, want a driver and 1", mainDrv, mgr.ActiveWarmWorkers())
	}

	// 2. A side_session turn leaves the main warm driver untouched.
	fc.Advance(time.Second)
	register(sideOne, SubprocessLaneSideSession)
	runTurn(sideOne)
	sideOneDrv := driverFor(sideOne)
	if !mainDrv.Alive() || closeCalls(mainDrv) != 0 || attached(mainSID) != EngineDriver(mainDrv) {
		t.Fatalf("main driver disturbed by side_session turn: alive=%v closes=%d", mainDrv.Alive(), closeCalls(mainDrv))
	}
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers after side_session turn = %d, want 1 (dedicated drivers excluded)", got)
	}

	// 3. An auto_title turn keeps both the main and the side_session driver alive.
	fc.Advance(time.Second)
	register(atSID, SubprocessLaneAutoTitle)
	runTurn(atSID)
	atDrv := driverFor(atSID)
	if !mainDrv.Alive() || !sideOneDrv.Alive() {
		t.Fatalf("warm drivers after auto_title turn: mainAlive=%v sideOneAlive=%v, want both true", mainDrv.Alive(), sideOneDrv.Alive())
	}
	if attached(mainSID) != EngineDriver(mainDrv) || attached(sideOne) != EngineDriver(sideOneDrv) || attached(atSID) != EngineDriver(atDrv) {
		t.Fatal("auto_title turn changed driver attachment of another lane")
	}
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers after auto_title turn = %d, want 1", got)
	}

	// 4. A 2nd side_session turn evicts the idle 1st side_session driver (lane budget == 1)
	// while the main warm driver stays alive and attached.
	fc.Advance(time.Second)
	register(sideTwo, SubprocessLaneSideSession)
	runTurn(sideTwo)
	sideTwoDrv := driverFor(sideTwo)
	if sideTwoDrv == nil {
		t.Fatal("second side_session turn spawned no driver")
	}
	if sideOneDrv.Alive() || closeCalls(sideOneDrv) != 1 {
		t.Fatalf("idle side_session driver = (alive=%v, closes=%d), want (false, 1)", sideOneDrv.Alive(), closeCalls(sideOneDrv))
	}
	if attached(sideOne) != nil {
		t.Fatal("evicted side_session driver stayed attached to its session")
	}
	if !mainDrv.Alive() || closeCalls(mainDrv) != 0 || attached(mainSID) != EngineDriver(mainDrv) {
		t.Fatalf("main warm driver disturbed by dedicated-lane LRU eviction: alive=%v closes=%d", mainDrv.Alive(), closeCalls(mainDrv))
	}
	if got := mgr.ActiveWarmWorkers(); got != 1 {
		t.Fatalf("ActiveWarmWorkers after dedicated-lane eviction = %d, want 1", got)
	}

	// 5. ReapIdle reclaims every idle driver across main and dedicated lanes.
	fc.Advance(idleTTL + time.Second)
	if reaped := mgr.ReapIdle(); reaped != 3 {
		t.Fatalf("ReapIdle = %d, want 3 (main, auto_title and side_session drivers)", reaped)
	}
	for _, sid := range []string{mainSID, atSID, sideTwo} {
		if d := attached(sid); d != nil {
			t.Fatalf("session %s still has an attached driver after ReapIdle", sid)
		}
	}
	if mainDrv.Alive() || atDrv.Alive() || sideTwoDrv.Alive() {
		t.Fatalf("reaped drivers still alive: main=%v auto_title=%v side_session=%v", mainDrv.Alive(), atDrv.Alive(), sideTwoDrv.Alive())
	}
	if got := mgr.ActiveWarmWorkers(); got != 0 {
		t.Fatalf("ActiveWarmWorkers after ReapIdle = %d, want 0", got)
	}
}

// TestDedicatedSubprocessLaneNormalizeAndFallback pins the lane normalization contract and
// proves that an openai_http primary failing over to an acp_stdio fallback keeps the
// dedicated lane, so the fallback turn still succeeds while the main pool is saturated.
func TestDedicatedSubprocessLaneNormalizeAndFallback(t *testing.T) {
	t.Run("normalizeSessionConfig infers and clamps lanes", func(t *testing.T) {
		vis := &mcp.ToolVisibilityContext{IsSideSession: true}
		side := normalizeSessionConfig(SessionConfig{SessionID: "s-norm-side", Visibility: vis})
		if side.SubprocessLane != SubprocessLaneSideSession {
			t.Fatalf("side-session inference lane = %q, want %q", side.SubprocessLane, SubprocessLaneSideSession)
		}
		if side.Visibility == vis {
			t.Fatal("normalizeSessionConfig must clone the caller's Visibility struct")
		}
		if got := normalizeSessionConfig(SessionConfig{SessionID: "s-norm-trim", SubprocessLane: SubprocessLane("  AUTO_TITLE ")}).SubprocessLane; got != SubprocessLaneAutoTitle {
			t.Fatalf("trimmed auto_title lane = %q, want %q", got, SubprocessLaneAutoTitle)
		}
		if got := normalizeSessionConfig(SessionConfig{SessionID: "s-norm-side-explicit", SubprocessLane: SubprocessLane("Side_Session")}).SubprocessLane; got != SubprocessLaneSideSession {
			t.Fatalf("explicit side_session lane = %q, want %q", got, SubprocessLaneSideSession)
		}
		if got := normalizeSessionConfig(SessionConfig{SessionID: "s-norm-unknown", SubprocessLane: SubprocessLane("warm_pool")}).SubprocessLane; got != SubprocessLaneMain {
			t.Fatalf("unknown lane = %q, want %q (main)", got, SubprocessLaneMain)
		}
		// An explicitly requested dedicated lane is never rewritten by the side-session inference.
		keep := normalizeSessionConfig(SessionConfig{
			SessionID:      "s-norm-keep",
			SubprocessLane: SubprocessLaneAutoTitle,
			Visibility:     &mcp.ToolVisibilityContext{IsSideSession: true},
		})
		if keep.SubprocessLane != SubprocessLaneAutoTitle {
			t.Fatalf("explicit auto_title lane with side-session visibility = %q, want %q", keep.SubprocessLane, SubprocessLaneAutoTitle)
		}
	})

	t.Run("openai_http primary falls back to acp_stdio on a dedicated lane", func(t *testing.T) {
		for _, lane := range []SubprocessLane{SubprocessLaneAutoTitle, SubprocessLaneSideSession} {
			t.Run(string(lane), func(t *testing.T) {
				ctx := context.Background()
				_, runtimeDir, worktree := newIsolatedEnv(t)
				fc := config.NewFakeClock(time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC))

				var primaryHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					primaryHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					if _, err := w.Write([]byte(`{"error":{"message":"primary endpoint rejected the request","type":"invalid_request_error"}}`)); err != nil {
						t.Errorf("write primary error body: %v", err)
					}
				}))
				defer srv.Close()

				reg := newLaneDriverRegistry()
				mgr := NewWorkerManager(
					WithClock(fc),
					WithOpenAIHTTPClient(srv.Client()),
					WithMaxConcurrentSubprocesses(2),
					WithManagerLimits(4, 5*time.Minute, 60*time.Second, time.Second, time.Second),
					WithDriverFactory("lane_stub", reg.factory(fc)),
				)
				defer mgr.Shutdown(ctx)

				// Saturate the shared main pool with a depth-0 root and a depth-1 child turn.
				holdMain := func(sid string, depth int) <-chan laneTurnResult {
					t.Helper()
					if err := mgr.RegisterSession(SessionConfig{
						SessionID:       sid,
						EngineID:        "eng-lane",
						EngineSpec:      config.EngineSpec{Kind: "lane_stub"},
						ModelID:         "m-lane",
						RoleID:          config.RoleImplementer,
						Profile:         defaultProfile(),
						WorktreePath:    worktree,
						RuntimeDir:      runtimeDir,
						SubprocessDepth: depth,
					}); err != nil {
						t.Fatalf("RegisterSession(%s): %v", sid, err)
					}
					ch := make(chan laneTurnResult, 1)
					go func() {
						res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hold main " + sid})
						ch <- laneTurnResult{sid: sid, res: res, err: err}
					}()
					waitForLaneState(t, "Prompt start for "+sid, func() bool { return reg.get(sid).promptStarted() })
					return ch
				}
				rootDone := holdMain("s-fb-main-root", 0)
				childDone := holdMain("s-fb-main-child", 1)
				laneSemExpect(t, mgr, SubprocessLaneMain, 2, 0)

				const fbSID = "s-fb-dedicated-lane"
				if err := mgr.RegisterSession(SessionConfig{
					SessionID:      fbSID,
					EngineID:       "eng-openai",
					EngineSpec:     config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
					ModelID:        "m-primary",
					RoleID:         config.RoleImplementer,
					Profile:        defaultProfile(),
					WorktreePath:   worktree,
					RuntimeDir:     runtimeDir,
					SubprocessLane: lane,
					Fallbacks: []FallbackCandidate{{
						EngineID:   "eng-fallback",
						EngineSpec: config.EngineSpec{Kind: "lane_stub"},
						ModelID:    "m-fallback",
						Profile:    defaultProfile(),
					}},
				}); err != nil {
					t.Fatalf("RegisterSession(%s): %v", fbSID, err)
				}
				fbDone := make(chan laneTurnResult, 1)
				go func() {
					res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: fbSID, TurnSeq: 1, UserPrompt: "fallback on dedicated lane"})
					fbDone <- laneTurnResult{sid: fbSID, res: res, err: err}
				}()
				waitForLaneState(t, "fallback Prompt start", func() bool { return reg.get(fbSID).promptStarted() })

				// The fallback candidate kept the dedicated lane, holds that lane's permit, and
				// never touched the fully saturated shared main pool.
				if got, ok := reg.laneOf(fbSID); !ok || got != lane {
					t.Fatalf("fallback candidate lane = %q (spawned=%v), want %q", got, ok, lane)
				}
				laneSemExpect(t, mgr, lane, 1, 0)
				laneSemExpect(t, mgr, SubprocessLaneMain, 2, 0)
				reg.releaseTurn(fbSID)

				out := awaitLaneTurn(t, fbDone, "fallback turn completion")
				if out.err != nil {
					t.Fatalf("RunTurn err = %v, want nil after the openai_http primary failed", out.err)
				}
				if out.res.FallbackIndex != 1 || out.res.EngineID != "eng-fallback" || out.res.ModelID != "m-fallback" {
					t.Fatalf("fallback result = (index=%d engine=%q model=%q), want (1, eng-fallback, m-fallback)",
						out.res.FallbackIndex, out.res.EngineID, out.res.ModelID)
				}
				if out.res.AssistantText != "lane-ok" {
					t.Fatalf("fallback AssistantText = %q, want lane-ok", out.res.AssistantText)
				}
				if primaryHits.Load() == 0 {
					t.Fatal("openai_http primary was never attempted")
				}

				// The dedicated permit is released and the pristine primary config (lane included)
				// is restored after the fallback turn.
				laneSemExpect(t, mgr, lane, 0, 0)
				ms, gerr := mgr.getSession(fbSID)
				if gerr != nil {
					t.Fatalf("getSession(%s): %v", fbSID, gerr)
				}
				ms.mu.Lock()
				restoredLane, restoredEngine := ms.cfg.SubprocessLane, ms.cfg.EngineID
				restoredFallbacks := len(ms.cfg.Fallbacks)
				ms.mu.Unlock()
				if restoredLane != lane || restoredEngine != "eng-openai" || restoredFallbacks != 1 {
					t.Fatalf("post-fallback session cfg = (lane=%q engine=%q fallbacks=%d), want (%q, eng-openai, 1)",
						restoredLane, restoredEngine, restoredFallbacks, lane)
				}

				// Release the main holders so the manager drains cleanly.
				reg.releaseTurn("s-fb-main-root")
				reg.releaseTurn("s-fb-main-child")
				for _, tc := range []struct {
					ch  <-chan laneTurnResult
					lbl string
				}{{rootDone, "main root"}, {childDone, "main child"}} {
					held := awaitLaneTurn(t, tc.ch, tc.lbl+" turn completion")
					if held.err != nil {
						t.Fatalf("%s RunTurn err = %v, want nil", tc.lbl, held.err)
					}
				}
				laneSemExpect(t, mgr, SubprocessLaneMain, 0, 0)
			})
		}
	})
}
