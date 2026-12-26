package acp

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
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
