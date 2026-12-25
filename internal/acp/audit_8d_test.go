package acp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestAudit8DBindSessionHooksMiddlewareAndSharedAddDir(t *testing.T) {
	// 1. BindSessionWithMCP requires non-empty IPCToken when mcpSrv != nil and rolls back on failure.
	mgr := acp.NewWorkerManager()
	mcpSrv := mcp.NewServer(nil, nil, policy.NewBroker(nil))
	if err := mgr.BindSessionWithMCP(mcpSrv, acp.SessionConfig{
		SessionID: "sess-no-tok",
		Mode:      "act",
	}); err == nil {
		t.Fatal("expected BindSessionWithMCP to reject empty IPCToken when mcpSrv != nil")
	}
	if _, _, ok := mgr.PreToolUseSessionLookup("sess-no-tok"); ok {
		t.Fatal("failed BindSessionWithMCP must not leave session registered")
	}

	// Valid bind syncs PolicyContext.{SessionID,Mode}.
	if err := mgr.BindSessionWithMCP(mcpSrv, acp.SessionConfig{
		SessionID: "sess-ok",
		IPCToken:  "tok-123",
		Mode:      "ask_plan",
	}); err != nil {
		t.Fatalf("BindSessionWithMCP valid: %v", err)
	}
	pctx, _, ok := mgr.PreToolUseSessionLookup("sess-ok")
	if !ok || pctx.SessionID != "sess-ok" || pctx.Mode != "ask_plan" {
		t.Fatalf("synced PolicyContext = %+v ok=%v, want SessionID=sess-ok Mode=ask_plan", pctx, ok)
	}

	// 2. EvaluatePreToolUseWithPolicy checks AllowedToolNames before blanket ace_*.
	pol := acp.PreToolUsePolicy{
		AllowedToolNames: map[string]bool{
			"ace_read": true,
		},
	}
	if d := acp.EvaluatePreToolUseWithPolicy("ace_read", pol); d.Decision != "allow" {
		t.Fatalf("ace_read decision = %+v, want allow", d)
	}
	if d := acp.EvaluatePreToolUseWithPolicy("ace_edit", pol); d.Decision != "deny" {
		t.Fatalf("ace_edit not in AllowedToolNames decision = %+v, want deny", d)
	}

	// 3. MiddlewareChain.SetOnWarning concurrent race safety + HTTP error truncation.
	bigErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		if _, err := w.Write([]byte(strings.Repeat("E", 4096))); err != nil {
			t.Errorf("write error body: %v", err)
		}
	}))
	defer bigErrSrv.Close()

	mw, err := acp.NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "mw-big",
		Kind:     "http_json",
		Endpoint: bigErrSrv.URL,
		Stage:    "pre_prompt",
		TimeoutS: 5,
		FailOpen: true,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec: %v", err)
	}
	chain := acp.NewMiddlewareChain(mw)
	var warnMu sync.Mutex
	var lastWarn string
	chain.SetOnWarning(func(_, _ string, _ acp.MiddlewareContext, werr error) {
		warnMu.Lock()
		lastWarn = werr.Error()
		warnMu.Unlock()
	})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, rerr := chain.RunPrePrompt(context.Background(), []string{"mw-big"}, acp.MiddlewareContext{SessionID: "s1"}, "hi"); rerr != nil {
				t.Errorf("RunPrePrompt fail-open returned err: %v", rerr)
			}
		}()
	}
	chain.SetOnWarning(func(_, _ string, _ acp.MiddlewareContext, werr error) {
		warnMu.Lock()
		lastWarn = werr.Error()
		warnMu.Unlock()
	})
	wg.Wait()
	warnMu.Lock()
	gotWarn := lastWarn
	warnMu.Unlock()
	if len(gotWarn) > 600 {
		t.Fatalf("expected truncated middleware error excerpt (<=600 bytes), got %d bytes", len(gotWarn))
	}

	// 4. Shared --add-dir preserved while forked child shares driver, cleaned up when child stops.
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "run")
	steerDir := filepath.Join(runDir, "steer")
	addDir, err := acp.WriteAddDirHooks(runDir, "parent-sess", "ace-lab", nil, config.EngineSpec{SupportsPreToolUseHook: true})
	if err != nil {
		t.Fatalf("WriteAddDirHooks: %v", err)
	}
	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-parent-1", "parent-note"); err != nil {
		t.Fatalf("EnqueueSteer parent: %v", err)
	}
	var closedCount int
	var closeMu sync.Mutex
	fakeDrv := &stubSharedDriver{
		lastUsed: time.Now(),
		onClose: func() {
			closeMu.Lock()
			closedCount++
			closeMu.Unlock()
		},
	}
	wm := acp.NewWorkerManager(acp.WithDriverFactory("shared_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
		return fakeDrv, nil
	}))
	prof := config.ModelBehaviorProfile{}
	prof.ContextPolicy.SubtaskPrefixSharing = true
	if err := wm.RegisterSession(acp.SessionConfig{
		SessionID:  "parent-sess",
		EngineID:   "eng",
		EngineSpec: config.EngineSpec{Kind: "shared_stub", SupportsSessionFork: true},
		ModelID:    "m1",
		Profile:    prof,
		RuntimeDir: runDir,
		SteerDir:   steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession parent: %v", err)
	}
	if _, err := wm.RunTurn(context.Background(), acp.TurnRequest{SessionID: "parent-sess", TurnSeq: 1, UserPrompt: "hello"}); err != nil {
		t.Fatalf("RunTurn parent: %v", err)
	}
	if _, err := wm.SpawnReadOnlySubtask(context.Background(), "parent-sess", "child-sess"); err != nil {
		t.Fatalf("SpawnReadOnlySubtask: %v", err)
	}
	// Stop parent while child still holds shared driver: addDir must remain intact!
	if err := wm.StopSession(context.Background(), "parent-sess"); err != nil {
		t.Fatalf("StopSession parent: %v", err)
	}
	if _, serr := os.Stat(addDir); serr != nil {
		t.Fatalf("shared add-dir was deleted while child still holds driver: %v", serr)
	}
	// Now stop child: shared driver closes and deferred parent addDir is cleaned up.
	if err := wm.StopSession(context.Background(), "child-sess"); err != nil {
		t.Fatalf("StopSession child: %v", err)
	}
	if _, serr := os.Stat(addDir); !os.IsNotExist(serr) {
		t.Fatalf("expected deferred add-dir to be removed after last owner closed, stat err = %v", serr)
	}
	closeMu.Lock()
	gotClosed := closedCount
	closeMu.Unlock()
	if gotClosed != 1 {
		t.Fatalf("shared driver Close() calls = %d, want 1", gotClosed)
	}
}

type stubSharedDriver struct {
	mu       sync.Mutex
	lastUsed time.Time
	onClose  func()
}

func (d *stubSharedDriver) Kind() string { return "shared_stub" }
func (d *stubSharedDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp-parent-1", nil
}
func (d *stubSharedDriver) LoadSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp-parent-1", nil
}
func (d *stubSharedDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp-child-1", nil
}
func (d *stubSharedDriver) Prompt(context.Context, string, []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (d *stubSharedDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *stubSharedDriver) CancelSession(string) error                          { return nil }
func (d *stubSharedDriver) Alive() bool                                         { return true }
func (d *stubSharedDriver) PID() int                                            { return 0 }
func (d *stubSharedDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubSharedDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = time.Now()
	d.mu.Unlock()
}
func (d *stubSharedDriver) Close() {
	if d.onClose != nil {
		d.onClose()
	}
}
