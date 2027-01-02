package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/coder/websocket"
)

type capturePromptDriver struct {
	mu           sync.Mutex
	prompts      [][]acp.PromptContentBlock
	loadCalls    []string
	newCalls     int
	firstReady   chan struct{}
	firstRelease chan struct{}
	turnDoneCh   chan int
}

func (d *capturePromptDriver) PID() int            { return 0 }
func (d *capturePromptDriver) LastUsed() time.Time { return time.Now() }
func (d *capturePromptDriver) Touch()              {}
func (d *capturePromptDriver) Close()              {}
func (d *capturePromptDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.newCalls++
	return "cap-acp-1", nil
}
func (d *capturePromptDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadCalls = append(d.loadCalls, p.ProviderSessionID)
	return p.ProviderSessionID, nil
}
func (d *capturePromptDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *capturePromptDriver) Prompt(_ context.Context, _ string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	copied := append([]acp.PromptContentBlock(nil), blocks...)
	d.mu.Lock()
	d.prompts = append(d.prompts, copied)
	n := len(d.prompts)
	d.mu.Unlock()
	if n == 1 && d.firstReady != nil {
		close(d.firstReady)
		<-d.firstRelease
	}
	if d.turnDoneCh != nil {
		d.turnDoneCh <- n
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "ack"}, nil
}
func (d *capturePromptDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *capturePromptDriver) CancelSession(string) error                          { return nil }

func TestMessageAttachmentsReanchorAndSessionLoadRestore(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"), []byte(`
[[gates]]
name = "unit-tests"
cmd = "true"
`), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	noAutoTitle := config.DefaultUserSettings()
	noAutoTitle.AutoTitleInterval = 0
	if err := store.SaveUserSettings(context.Background(), noAutoTitle, 1); err != nil {
		t.Fatalf("SaveUserSettings(auto_title_interval=0): %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()

	dcfg := config.DaemonConfig{
		ListenAddr: "127.0.0.1:0",
		DataDir:    dataDir,
		RuntimeDir: runDir,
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
	prof := config.ModelBehaviorProfile{
		ProfileID: "child-prof",
		PromptOverlay: config.PromptOverlayConfig{
			DynamicTailReanchor: "<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>\nVerify file paths outside code fences.",
		},
		EditStrategy: config.EditStrategyConfig{Mode: "acp_native", MaxSingleEditLines: 200},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
		ContextPolicy: config.ContextPolicyConfig{
			PruneAfterTurns:     6,
			HandoffThresholdPct: 75,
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
			Engines: map[string]config.EngineSpec{
				"cap-eng": {Kind: "cap_stub", SupportsSessionLoad: true},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleArchitect:   {Engine: "cap-eng", Model: "m-arch", BehaviorProfile: "child-prof"},
				config.RoleImplementer: {Engine: "cap-eng", Model: "m-impl", BehaviorProfile: "child-prof"},
				config.RoleReviewer:    {Engine: "cap-eng", Model: "m-rev", BehaviorProfile: "child-prof"},
				config.RoleFast:        {Engine: "cap-eng", Model: "m-fast", BehaviorProfile: "child-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"child-prof": prof},
	}

	drv := &capturePromptDriver{
		firstReady:   make(chan struct{}),
		firstRelease: make(chan struct{}),
		turnDoneCh:   make(chan int, 4),
	}
	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithDriverFactory("cap_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return drv, nil
		}),
	)
	bus := notify.NewEventBus(64)
	srv, err := New(Options{
		Bundle: bundle,
		Store:  store,
		Blobs:  blobStore,
		Bus:    bus,
		ACP:    mgr,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.SyncProjects(context.Background()); err != nil {
		t.Fatalf("srv.SyncProjects: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	srv1Closed := false
	closeSrv1 := func() {
		if srv1Closed {
			return
		}
		srv1Closed = true
		ts.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
		mgr.Shutdown(context.Background())
	}
	defer closeSrv1()

	// 1. Upload PNG image and plain text attachments via /api/v1/blobs.
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	uploadBlob := func(mimeType string, body []byte) string {
		t.Helper()
		req, rerr := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/blobs", bytes.NewReader(body))
		if rerr != nil {
			t.Fatalf("new upload req: %v", rerr)
		}
		req.Header.Set("Content-Type", mimeType)
		resp, derr := ts.Client().Do(req)
		if derr != nil {
			t.Fatalf("do upload req: %v", derr)
		}
		raw, rerr2 := io.ReadAll(resp.Body)
		if rerr2 != nil {
			t.Fatalf("read upload resp: %v", rerr2)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close upload resp: %v", cerr)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload status = %d body=%s", resp.StatusCode, string(raw))
		}
		var out struct {
			SHA256 string `json:"sha256"`
		}
		if jerr := json.Unmarshal(raw, &out); jerr != nil {
			t.Fatalf("decode upload resp: %v", jerr)
		}
		return out.SHA256
	}
	pngSHA := uploadBlob("image/png", pngBytes)
	txtSHA := uploadBlob("text/plain", []byte("error log line 42"))

	// 2. Create session scoped to demo-proj (monogram DP, gate unit-tests).
	createBody, merr := json.Marshal(map[string]any{
		"primary_project_id": "demo-proj",
		"title":              "Attachment and Reanchor test",
		"mode":               "act",
		"role_id":            "implementer",
	})
	if merr != nil {
		t.Fatalf("marshal create: %v", merr)
	}
	cResp, err := ts.Client().Post(ts.URL+"/api/v1/sessions", "application/json", bytes.NewReader(createBody))
	if err != nil {
		t.Fatalf("POST /api/v1/sessions: %v", err)
	}
	cRaw, rerr := io.ReadAll(cResp.Body)
	if rerr != nil {
		t.Fatalf("read create resp: %v", rerr)
	}
	if cerr := cResp.Body.Close(); cerr != nil {
		t.Fatalf("close create resp: %v", cerr)
	}
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", cResp.StatusCode, string(cRaw))
	}
	var created struct {
		ID           string `json:"id"`
		WorktreePath string `json:"worktree_path"`
	}
	if jerr := json.Unmarshal(cRaw, &created); jerr != nil {
		t.Fatalf("decode create: %v", jerr)
	}

	// Set 1 gate failure strike so remaining_strikes must render as 2.
	if _, err := store.Writer().Exec(`UPDATE sessions SET consecutive_gate_failures = 1 WHERE id = ?;`, created.ID); err != nil {
		t.Fatalf("set strikes: %v", err)
	}

	// 3. Send message with PNG + text attachments.
	postMsg := func(delivery, text string, hashes []string) int {
		t.Helper()
		b, jerr := json.Marshal(map[string]any{
			"content":           text,
			"delivery":          delivery,
			"attachment_hashes": hashes,
		})
		if jerr != nil {
			t.Fatalf("marshal msg: %v", jerr)
		}
		resp, derr := ts.Client().Post(ts.URL+"/api/v1/sessions/"+created.ID+"/messages", "application/json", bytes.NewReader(b))
		if derr != nil {
			t.Fatalf("post msg: %v", derr)
		}
		if _, rerr := io.ReadAll(resp.Body); rerr != nil {
			t.Fatalf("read msg resp: %v", rerr)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close msg resp: %v", cerr)
		}
		return resp.StatusCode
	}

	if st := postMsg("send", "inspect screenshot", []string{pngSHA, txtSHA}); st != http.StatusAccepted {
		t.Fatalf("send status = %d, want 202", st)
	}
	// Wait until turn 1 is inside driver.Prompt, then queue turn 2 with PNG attachment.
	select {
	case <-drv.firstReady:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 never reached driver.Prompt")
	}
	if st := postMsg("queue", "queued follow-up", []string{pngSHA}); st != http.StatusAccepted {
		t.Fatalf("queue status = %d, want 202", st)
	}
	close(drv.firstRelease)

	// Wait for both turn 1 and queued turn 2 to complete.
	for want := 1; want <= 2; want++ {
		select {
		case got := <-drv.turnDoneCh:
			if got != want {
				t.Fatalf("turnDone = %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for turn %d", want)
		}
	}

	drv.mu.Lock()
	prompts := append([][]acp.PromptContentBlock(nil), drv.prompts...)
	drv.mu.Unlock()
	if len(prompts) != 2 {
		t.Fatalf("prompt count = %d, want 2", len(prompts))
	}

	// Assert Turn 1: expanded single <reanchor>, text attachment inlined, PNG image block attached.
	t1Blocks := prompts[0]
	if len(t1Blocks) != 2 {
		t.Fatalf("turn 1 block count = %d, want 2 (text + image)", len(t1Blocks))
	}
	t1Text := t1Blocks[0].Text
	if strings.Contains(t1Text, "{project_monograms}") || strings.Contains(t1Text, "{worktree_path}") || strings.Contains(t1Text, "{gate_names}") || strings.Contains(t1Text, "{remaining_strikes}") {
		t.Fatalf("turn 1 prompt leaked unexpanded reanchor placeholders:\n%s", t1Text)
	}
	if strings.Count(t1Text, "<reanchor") != 1 || strings.Count(t1Text, "</reanchor>") != 1 {
		t.Fatalf("turn 1 prompt must have exactly one <reanchor> block:\n%s", t1Text)
	}
	if !strings.Contains(t1Text, "Projects: DP ("+created.WorktreePath+")") ||
		!strings.Contains(t1Text, "Gates: unit-tests") ||
		!strings.Contains(t1Text, "Strikes left: 2") ||
		!strings.Contains(t1Text, "Verify file paths outside code fences.") {
		t.Fatalf("turn 1 prompt missing expected expanded reanchor fields:\n%s", t1Text)
	}
	if !strings.Contains(t1Text, "error log line 42") {
		t.Fatalf("turn 1 prompt missing inlined text attachment:\n%s", t1Text)
	}
	wantB64 := base64.StdEncoding.EncodeToString(pngBytes)
	if t1Blocks[1].Type != "image" || t1Blocks[1].MIMEType != "image/png" || t1Blocks[1].Data != wantB64 {
		t.Fatalf("turn 1 image block mismatch: %+v", t1Blocks[1])
	}

	// Assert Turn 2 (dequeued from prompt_queue): PNG image block ALSO delivered!
	t2Blocks := prompts[1]
	if len(t2Blocks) != 2 || t2Blocks[1].Type != "image" || t2Blocks[1].Data != wantB64 {
		t.Fatalf("queued turn 2 missing forwarded PNG image block: %+v", t2Blocks)
	}

	// Wait deterministically for srv1's background turn goroutine to finish and mark session idle.
	srv.bgWG.Wait()
	closeSrv1()

	// 4. Simulate daemon restart: new WorkerManager + Server sharing the same SQLite store.
	drv2 := &capturePromptDriver{turnDoneCh: make(chan int, 2)}
	mgr2 := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithDriverFactory("cap_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return drv2, nil
		}),
	)
	srv2, err := New(Options{
		Bundle: bundle,
		Store:  store,
		Blobs:  blobStore,
		Bus:    notify.NewEventBus(64),
		ACP:    mgr2,
	})
	if err != nil {
		t.Fatalf("server.New after restart: %v", err)
	}
	ts2 := httptest.NewServer(srv2.Handler())
	defer func() {
		ts2.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv2.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv2.Shutdown: %v", serr)
		}
		mgr2.Shutdown(context.Background())
	}()

	b3, err := json.Marshal(map[string]any{"content": "after restart", "delivery": "send"})
	if err != nil {
		t.Fatalf("marshal msg 3: %v", err)
	}
	resp3, err := ts2.Client().Post(ts2.URL+"/api/v1/sessions/"+created.ID+"/messages", "application/json", bytes.NewReader(b3))
	if err != nil {
		t.Fatalf("post msg 3: %v", err)
	}
	raw3, rerr := io.ReadAll(resp3.Body)
	if rerr != nil {
		t.Fatalf("read resp3: %v", rerr)
	}
	if cerr := resp3.Body.Close(); cerr != nil {
		t.Fatalf("close resp3: %v", cerr)
	}
	if resp3.StatusCode != http.StatusAccepted {
		t.Fatalf("post msg 3 status = %d body=%s", resp3.StatusCode, string(raw3))
	}
	select {
	case <-drv2.turnDoneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-restart turn")
	}

	drv2.mu.Lock()
	loads := append([]string(nil), drv2.loadCalls...)
	news := drv2.newCalls
	drv2.mu.Unlock()
	if news != 0 || len(loads) != 1 || loads[0] != "cap-acp-1" {
		t.Fatalf("after daemon restart expected LoadSession(cap-acp-1) and 0 NewSession; got loads=%v new=%d", loads, news)
	}
}

// ---------------------------------------------------------------------------
// Comprehensive deterministic server interruption regression tests (B1-B9)
// ---------------------------------------------------------------------------

type flexPromptRecord struct {
	ACPSessionID string
	Blocks       []acp.PromptContentBlock
}

type flexStubDriver struct {
	mu             sync.Mutex
	prompts        []flexPromptRecord
	steers         []string
	loadSessionIDs []string
	newSeq         int
	onNewSession   func(ctx context.Context, p acp.DriverSessionParams) (string, error)
	onPrompt       func(ctx context.Context, acpSID string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error)
	onSteer        func(ctx context.Context, acpSID, text string) (bool, error)
}

func (d *flexStubDriver) PID() int            { return 0 }
func (d *flexStubDriver) LastUsed() time.Time { return time.Now() }
func (d *flexStubDriver) Touch()              {}
func (d *flexStubDriver) Close()              {}

func (d *flexStubDriver) NewSession(ctx context.Context, p acp.DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.newSeq++
	seq := d.newSeq
	fn := d.onNewSession
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, p)
	}
	return fmt.Sprintf("flex-acp-%d", seq), nil
}

func (d *flexStubDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.loadSessionIDs = append(d.loadSessionIDs, p.ProviderSessionID)
	d.mu.Unlock()
	return p.ProviderSessionID, nil
}

func (d *flexStubDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}

func (d *flexStubDriver) Prompt(ctx context.Context, acpSID string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	copied := append([]acp.PromptContentBlock(nil), blocks...)
	d.mu.Lock()
	d.prompts = append(d.prompts, flexPromptRecord{
		ACPSessionID: acpSID,
		Blocks:       copied,
	})
	callNum := len(d.prompts)
	fn := d.onPrompt
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, acpSID, copied, callNum)
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ack-%d", callNum)}, nil
}

func (d *flexStubDriver) Steer(ctx context.Context, acpSID, text string) (bool, error) {
	d.mu.Lock()
	d.steers = append(d.steers, text)
	fn := d.onSteer
	d.mu.Unlock()
	if fn != nil {
		return fn(ctx, acpSID, text)
	}
	return false, nil
}

func (d *flexStubDriver) CancelSession(string) error { return nil }

func (d *flexStubDriver) promptCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.prompts)
}

func (d *flexStubDriver) snapshotPrompts() []flexPromptRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]flexPromptRecord, len(d.prompts))
	for i, p := range d.prompts {
		out[i] = flexPromptRecord{
			ACPSessionID: p.ACPSessionID,
			Blocks:       append([]acp.PromptContentBlock(nil), p.Blocks...),
		}
	}
	return out
}

func (d *flexStubDriver) steerCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.steers)
}

func (d *flexStubDriver) snapshotLoadSessionIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.loadSessionIDs...)
}

type hookQuotaGuard struct {
	calls   atomic.Int32
	onCheck func(ctx context.Context, engineID, modelID string, callNum int32) (quota.Status, error)
}

func (g *hookQuotaGuard) CheckBeforeTurn(ctx context.Context, engineID, modelID string) (quota.Status, error) {
	n := g.calls.Add(1)
	if g.onCheck != nil {
		return g.onCheck(ctx, engineID, modelID, n)
	}
	return quota.Status{Allowed: true}, nil
}

func (g *hookQuotaGuard) RecordUsage(string, int64, float64) {}
func (g *hookQuotaGuard) Record429(string)                   {}
func (g *hookQuotaGuard) Snapshot() []quota.Status           { return nil }

type dispatchHarnessOpts struct {
	driver               *flexStubDriver
	quota                quota.Guard
	backendFactory       func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend
	clock                config.Clock
	supportsSessionLoad  bool
	supportsMidTurnSteer bool
	disableBlobsOnServer bool
	initGitRepo          bool
	onStreamSubscribed   func()
	onError              func(error)
}

type dispatchHarness struct {
	t         *testing.T
	baseDir   string
	dataDir   string
	runDir    string
	repoDir   string
	blobStore *blobs.Store
	store     *db.Store
	bus       *notify.EventBus
	mgr       *acp.WorkerManager
	srv       *Server
	ts        *httptest.Server
	drv       *flexStubDriver
	cpMgr     *ship.CheckpointManager
}

func initTestGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "initial commit")
}

func newDispatchHarness(t *testing.T, opts dispatchHarnessOpts) *dispatchHarness {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	runDir := filepath.Join(base, "run")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"), []byte(`
[[gates]]
name = "unit-tests"
cmd = "true"
`), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	if opts.initGitRepo {
		initTestGitRepo(t, repoDir)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	noAutoTitle := config.DefaultUserSettings()
	noAutoTitle.AutoTitleInterval = 0
	if err := store.SaveUserSettings(context.Background(), noAutoTitle, 1); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
		t.Fatalf("SaveUserSettings(auto_title_interval=0): %v", err)
	}

	drv := opts.driver
	if drv == nil {
		drv = &flexStubDriver{}
	}
	bus := notify.NewEventBus(256)
	mgrOpts := []acp.ManagerOption{
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithDriverFactory("flex_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return drv, nil
		}),
	}
	if opts.quota != nil {
		mgrOpts = append(mgrOpts, acp.WithQuotaGuard(opts.quota))
	}
	if opts.clock != nil {
		mgrOpts = append(mgrOpts, acp.WithClock(opts.clock))
	}
	mgr := acp.NewWorkerManager(mgrOpts...)

	prof := config.ModelBehaviorProfile{
		ProfileID: "test-prof",
		PromptOverlay: config.PromptOverlayConfig{
			DynamicTailReanchor: "<reanchor>Projects: {project_monograms} ({worktree_path})</reanchor>",
		},
		EditStrategy: config.EditStrategyConfig{Mode: "acp_native", MaxSingleEditLines: 200},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
		ContextPolicy: config.ContextPolicyConfig{
			PruneAfterTurns:     6,
			HandoffThresholdPct: 75,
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
		Daemon: config.DaemonConfig{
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
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"flex-eng": {
					Kind:                 "flex_stub",
					SupportsSessionLoad:  opts.supportsSessionLoad,
					SupportsMidTurnSteer: opts.supportsMidTurnSteer,
				},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleArchitect:   {Engine: "flex-eng", Model: "m-arch", BehaviorProfile: "test-prof"},
				config.RoleImplementer: {Engine: "flex-eng", Model: "m-impl", BehaviorProfile: "test-prof"},
				config.RoleReviewer:    {Engine: "flex-eng", Model: "m-rev", BehaviorProfile: "test-prof"},
				config.RoleFast:        {Engine: "flex-eng", Model: "m-fast", BehaviorProfile: "test-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"test-prof": prof},
	}

	var srvBlobs *blobs.Store
	if !opts.disableBlobsOnServer {
		srvBlobs = blobStore
	}
	var backend gate.ExecutionBackend
	if opts.backendFactory != nil {
		backend = opts.backendFactory(store, bus)
	}
	srv, err := New(Options{
		Bundle:             bundle,
		Store:              store,
		Blobs:              srvBlobs,
		Bus:                bus,
		Quota:              opts.quota,
		ACP:                mgr,
		Backend:            backend,
		Clock:              opts.clock,
		OnStreamSubscribed: opts.onStreamSubscribed,
		OnError:            opts.onError,
	})
	if err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.SyncProjects(context.Background()); err != nil {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
		t.Fatalf("srv.SyncProjects: %v", err)
	}

	var cpMgr *ship.CheckpointManager
	if opts.initGitRepo {
		cpMgr = ship.NewCheckpointManager(
			store,
			runDir,
			ship.WithClock(opts.clock),
			ship.WithWorkerController(srv.NewRewindWorkerController()),
			ship.WithContextHandoffRunner(srv.NewRewindHandoffRunner()),
		)
	}

	ts := httptest.NewServer(srv.Handler())
	h := &dispatchHarness{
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
		drv:       drv,
		cpMgr:     cpMgr,
	}
	t.Cleanup(func() {
		ts.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
		mgr.Shutdown(context.Background())
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return h
}

func (h *dispatchHarness) doJSON(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		h.t.Fatalf("new req %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do %s %s: %v", method, path, err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		h.t.Fatalf("read resp %s %s: %v", method, path, rerr)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		h.t.Fatalf("close resp %s %s: %v", method, path, cerr)
	}
	return resp.StatusCode, raw
}

func (h *dispatchHarness) createSession(title, mode string, unattended bool) sessionView {
	h.t.Helper()
	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "demo-proj",
		"title":              title,
		"mode":               mode,
		"unattended_mode":    unattended,
		"role_id":            "implementer",
	})
	if st != http.StatusCreated {
		h.t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sv sessionView
	if err := json.Unmarshal(raw, &sv); err != nil {
		h.t.Fatalf("decode sessionView: %v", err)
	}
	return sv
}

func (h *dispatchHarness) uploadBlob(mimeType string, body []byte) string {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/blobs", bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("new blob req: %v", err)
	}
	req.Header.Set("Content-Type", mimeType)
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do blob req: %v", err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		h.t.Fatalf("read blob resp: %v", rerr)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		h.t.Fatalf("close blob resp: %v", cerr)
	}
	if resp.StatusCode != http.StatusCreated {
		h.t.Fatalf("upload blob status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("decode blob resp: %v", err)
	}
	return out.SHA256
}

func (h *dispatchHarness) queryAttentionState(sid string) string {
	h.t.Helper()
	var state string
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state FROM sessions WHERE id = ?;`, sid,
	).Scan(&state); err != nil {
		h.t.Fatalf("query attention_state(%s): %v", sid, err)
	}
	return state
}

func (h *dispatchHarness) queryQueueContents(sid string) []string {
	h.t.Helper()
	rows, err := h.store.Reader().QueryContext(context.Background(),
		`SELECT content FROM prompt_queue WHERE session_id = ? ORDER BY position ASC, created_at ASC;`, sid,
	)
	if err != nil {
		h.t.Fatalf("query prompt_queue(%s): %v", sid, err)
	}
	var items []string
	for rows.Next() {
		var c string
		if serr := rows.Scan(&c); serr != nil {
			if cerr := rows.Close(); cerr != nil {
				h.t.Errorf("rows.Close: %v", cerr)
			}
			h.t.Fatalf("scan prompt_queue: %v", serr)
		}
		items = append(items, c)
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			h.t.Errorf("rows.Close: %v", cerr)
		}
		h.t.Fatalf("rows.Err: %v", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		h.t.Fatalf("rows.Close: %v", cerr)
	}
	return items
}

func waitBusEvent(t *testing.T, sub *notify.Subscription, timeout time.Duration, pred func(notify.Event) bool) notify.Event {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatal("event bus subscriber closed unexpectedly")
			}
			if pred(ev) {
				return ev
			}
		case <-timer.C:
			t.Fatal("timed out waiting for matching EventBus event")
		}
	}
}

func dialStreamWS(t *testing.T, tsURL string, subscribedCh <-chan struct{}) *websocket.Conn {
	t.Helper()
	wsURL := strings.Replace(tsURL, "http://", "ws://", 1) + "/api/v1/stream"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsURL, nil)
	if resp != nil && resp.Body != nil {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Errorf("close ws handshake body: %v", cerr)
		}
	}
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", wsURL, err)
	}
	select {
	case <-subscribedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WebSocket stream subscription")
	}
	t.Cleanup(func() {
		if cerr := conn.Close(websocket.StatusNormalClosure, "test done"); cerr != nil {
			// Connection may already be closed by server teardown.
			t.Logf("ws cleanup close: %v", cerr)
		}
	})
	return conn
}

func readWSFrameMatching(t *testing.T, conn *websocket.Conn, timeout time.Duration, pred func(streamEventFrame) bool) streamEventFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws Read: %v", err)
		}
		var frame streamEventFrame
		if jerr := json.Unmarshal(data, &frame); jerr != nil {
			t.Fatalf("unmarshal ws frame %s: %v", string(data), jerr)
		}
		if pred(frame) {
			return frame
		}
	}
}

// ---------------------------------------------------------------------------
// B1: Stop / Delete racing with dispatchTurnAsync, WorkerManager.DeleteSession,
//     and waiting_exec -> idle completion callback draining queued prompts.
// ---------------------------------------------------------------------------

func TestB1StopDeleteDispatchRacesAndWaitingExecDrain(t *testing.T) {
	t.Parallel()
	t.Run("StopBeforeRunTurnStarts", func(t *testing.T) {
		blockerEntered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(blockerEntered)
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "zombie"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B1 stop before RunTurn", "act", false)

		if err := h.mgr.RegisterSession(acp.SessionConfig{
			SessionID:    sess.ID,
			EngineID:     "flex-eng",
			EngineSpec:   config.EngineSpec{Kind: "flex_stub"},
			ModelID:      "m-impl",
			RoleID:       config.RoleImplementer,
			WorktreePath: sess.WorktreePath,
			RuntimeDir:   h.runDir,
			Mode:         "act",
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		blockerDone := make(chan error, 1)
		go func() {
			_, rerr := h.mgr.RunTurn(context.Background(), acp.TurnRequest{
				SessionID:  sess.ID,
				TurnSeq:    0,
				UserPrompt: "prior-turn-blocker",
			})
			blockerDone <- rerr
		}()
		select {
		case <-blockerEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("blocker turn never entered driver.Prompt")
		}

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "M1 must not spawn zombie",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send M1 status=%d body=%s", st, string(raw))
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Q1 preserved on stop",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("stop status=%d body=%s", st, string(raw))
		}
		select {
		case berr := <-blockerDone:
			if !errors.Is(berr, context.Canceled) {
				t.Fatalf("blocker turn err = %v, want context.Canceled", berr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("blocker turn did not exit after stop")
		}
		h.srv.bgWG.Wait()

		if got := drv.promptCount(); got != 1 {
			t.Fatalf("driver prompt count = %d, want 1 (0 zombie turns)", got)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state = %q, want idle", state)
		}
		q := h.queryQueueContents(sess.ID)
		if len(q) != 1 || q[0] != "Q1 preserved on stop" {
			t.Fatalf("prompt_queue = %v, want [Q1 preserved on stop]", q)
		}
	})

	t.Run("DeleteBeforeRunTurnStarts", func(t *testing.T) {
		blockerEntered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(blockerEntered)
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "zombie"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B1 delete before RunTurn", "act", false)

		if err := h.mgr.RegisterSession(acp.SessionConfig{
			SessionID:    sess.ID,
			EngineID:     "flex-eng",
			EngineSpec:   config.EngineSpec{Kind: "flex_stub"},
			ModelID:      "m-impl",
			RoleID:       config.RoleImplementer,
			WorktreePath: sess.WorktreePath,
			RuntimeDir:   h.runDir,
			Mode:         "act",
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		blockerDone := make(chan error, 1)
		go func() {
			_, rerr := h.mgr.RunTurn(context.Background(), acp.TurnRequest{
				SessionID:  sess.ID,
				TurnSeq:    0,
				UserPrompt: "prior-turn-blocker",
			})
			blockerDone <- rerr
		}()
		select {
		case <-blockerEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("blocker turn never entered driver.Prompt")
		}

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "M1 must not spawn zombie on delete",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send M1 status=%d body=%s", st, string(raw))
		}
		st, raw = h.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
		}
		select {
		case berr := <-blockerDone:
			if !errors.Is(berr, context.Canceled) {
				t.Fatalf("blocker turn err = %v, want context.Canceled", berr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("blocker turn did not exit after delete")
		}
		h.srv.bgWG.Wait()

		if got := drv.promptCount(); got != 1 {
			t.Fatalf("driver prompt count = %d, want 1 (0 zombie turns)", got)
		}
		if err := h.mgr.StopSession(context.Background(), sess.ID); !errors.Is(err, acp.ErrSessionNotFound) {
			t.Fatalf("WorkerManager.StopSession after DELETE = %v, want ErrSessionNotFound", err)
		}
		if warm := h.mgr.ActiveWarmWorkers(); warm != 0 {
			t.Fatalf("ActiveWarmWorkers after DELETE = %d, want 0", warm)
		}
	})

	t.Run("StopBetweenTurnsBeforeQueueDequeue", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		betweenTurnsEntered := make(chan struct{})

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-ok"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "zombie"}, nil
			},
		}
		qg := &hookQuotaGuard{
			onCheck: func(ctx context.Context, _, _ string, callNum int32) (quota.Status, error) {
				// Call 1: handlePostMessage(send); Call 2: RunTurn(Turn 1);
				// Call 3: handlePostMessage(queue); Call 4: finishOrDequeueNextTurn before dequeue.
				if callNum == 4 {
					close(betweenTurnsEntered)
					<-ctx.Done()
					return quota.Status{Allowed: false}, ctx.Err()
				}
				return quota.Status{Allowed: true}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, quota: qg})
		sess := h.createSession("B1 stop between turns", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Q1 queued between turns",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}
		close(turn1Release)

		select {
		case <-betweenTurnsEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("never reached between-turns quota gate before dequeue")
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("stop status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if got := drv.promptCount(); got != 1 {
			t.Fatalf("driver prompt count = %d, want 1 (0 zombie turns)", got)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state = %q, want idle", state)
		}
		q := h.queryQueueContents(sess.ID)
		if len(q) != 1 || q[0] != "Q1 queued between turns" {
			t.Fatalf("prompt_queue = %v, want [Q1 queued between turns]", q)
		}
	})

	t.Run("DeleteRacingBetweenTurnsLeavesZeroLeakedWorkerEntries", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		betweenTurnsEntered := make(chan struct{})

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-ok"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "zombie"}, nil
			},
		}
		qg := &hookQuotaGuard{
			onCheck: func(ctx context.Context, _, _ string, callNum int32) (quota.Status, error) {
				if callNum == 4 {
					close(betweenTurnsEntered)
					<-ctx.Done()
					return quota.Status{Allowed: false}, ctx.Err()
				}
				return quota.Status{Allowed: true}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv, quota: qg})
		sess := h.createSession("B1 delete racing between turns", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1 before delete",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Q1 before delete",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}
		close(turn1Release)

		select {
		case <-betweenTurnsEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("never reached between-turns gate")
		}

		st, raw = h.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if got := drv.promptCount(); got != 1 {
			t.Fatalf("driver prompt count = %d, want 1 (0 zombie turns)", got)
		}
		var sessCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&sessCount); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		if sessCount != 0 {
			t.Fatalf("deleted session still in DB: count=%d", sessCount)
		}
		if err := h.mgr.StopSession(context.Background(), sess.ID); !errors.Is(err, acp.ErrSessionNotFound) {
			t.Fatalf("WorkerManager.StopSession after DELETE = %v, want ErrSessionNotFound", err)
		}
		if err := h.mgr.SetSessionMode(sess.ID, "act"); !errors.Is(err, acp.ErrSessionNotFound) {
			t.Fatalf("WorkerManager.SetSessionMode after DELETE = %v, want ErrSessionNotFound", err)
		}
		if warm := h.mgr.ActiveWarmWorkers(); warm != 0 {
			t.Fatalf("ActiveWarmWorkers after DELETE = %d, want 0", warm)
		}
	})

	t.Run("WaitingExecToIdleEmitsStateDeltaAndDrainsQueue", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_000, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turnDoneCh := make(chan string, 1)

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				turnDoneCh <- blocks[0].Text
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "drained-after-exec"}, nil
			},
		}
		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			clock:  fakeClock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency:  2,
						HeavyConcurrency:  1,
						QueueWaitTimeoutS: 10,
						SyncExecTimeoutS:  5,
						ActivityTimeoutS:  30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("B1 waiting_exec drain", "act", false)
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'running' WHERE id = ?;`, sess.ID,
		); err != nil {
			t.Fatalf("mark running: %v", err)
		}

		sub := h.bus.Subscribe(64)
		defer sub.Close()

		fifoPath := filepath.Join(h.baseDir, "gate.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		type submitRes struct {
			out gate.ExecOutcome
			err error
		}
		submitCh := make(chan submitRes, 1)
		go func() {
			out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
				SessionID:    sess.ID,
				WorktreePath: h.repoDir,
				LockClass:    "light",
				Cmd:          "cat " + fifoPath,
				Argv:         []string{"cat", fifoPath},
			})
			submitCh <- submitRes{out: out, err: serr}
		}()

		select {
		case <-syncArmedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sync timer arm")
		}
		fakeClock.Advance(6 * time.Second)

		var jobID string
		select {
		case jobID = <-detachedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for detach")
		}
		select {
		case sr := <-submitCh:
			if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
				t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitOrRun did not return on detach")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
		}

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "queued during waiting_exec",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send during waiting_exec status=%d body=%s", st, string(raw))
		}
		if drv.promptCount() != 0 {
			t.Fatalf("driver ran %d prompts during waiting_exec, want 0", drv.promptCount())
		}

		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if err := wf.Close(); err != nil {
			t.Fatalf("close fifo writer: %v", err)
		}

		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q err=%v, want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}

		deltaEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "state_delta" && ev.Summary == "Background execution completed."
		})
		var deltaPayload struct {
			LeaseID string `json:"lease_id"`
		}
		if err := json.Unmarshal([]byte(deltaEv.Payload), &deltaPayload); err != nil {
			t.Fatalf("decode state_delta payload %q: %v", deltaEv.Payload, err)
		}
		if deltaPayload.LeaseID != jobID {
			t.Fatalf("state_delta lease_id = %q, want %q", deltaPayload.LeaseID, jobID)
		}

		select {
		case promptText := <-turnDoneCh:
			if !strings.Contains(promptText, "queued during waiting_exec") {
				t.Fatalf("drained prompt = %q, want to contain 'queued during waiting_exec'", promptText)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued prompt was never drained after waiting_exec -> idle")
		}
		h.srv.bgWG.Wait()

		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("prompt_queue after drain = %v, want empty", q)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
	})
}

// ---------------------------------------------------------------------------
// B2: Strict FIFO on idle session with preserved queue, auto-drain on idle
//     queue & downgraded steer, UnconsumedSteers preservation/execution,
//     and 409 conflict guards on blocked/archived sessions.
// ---------------------------------------------------------------------------

func TestB2FIFOAutoDrainUnconsumedSteersAndStateConflicts(t *testing.T) {
	t.Parallel()
	t.Run("StrictFIFOOnIdleSessionWithPreservedQueue", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok:" + blocks[0].Text}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B2 strict FIFO", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "M1 aborted",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send M1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}
		for _, qText := range []string{"FIFO_Q1", "FIFO_Q2"} {
			st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
				"content":  qText,
				"delivery": "queue",
			})
			if st != http.StatusAccepted {
				t.Fatalf("queue %s status=%d body=%s", qText, st, string(raw))
			}
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("stop status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("state after stop = %q, want idle", state)
		}

		// Send M3 with delivery="send" on idle session with preserved queue [FIFO_Q1, FIFO_Q2].
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "FIFO_M3",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send M3 status=%d body=%s", st, string(raw))
		}
		var m3Resp struct {
			Delivery string `json:"delivery"`
			QueueID  string `json:"queue_id"`
			Status   string `json:"status"`
		}
		if err := json.Unmarshal(raw, &m3Resp); err != nil {
			t.Fatalf("decode M3 resp: %v", err)
		}
		if m3Resp.Delivery != "queue" || m3Resp.Status != "queued" || m3Resp.QueueID == "" {
			t.Fatalf("send M3 with non-empty queue resp = %+v, want queued with queue_id", m3Resp)
		}
		h.srv.bgWG.Wait()

		prompts := drv.snapshotPrompts()
		if len(prompts) != 4 {
			t.Fatalf("total prompts = %d, want 4 (aborted M1 + Q1 + Q2 + M3)", len(prompts))
		}
		wantOrder := []string{"FIFO_Q1", "FIFO_Q2", "FIFO_M3"}
		for i, want := range wantOrder {
			gotText := prompts[i+1].Blocks[0].Text
			if !strings.Contains(gotText, want) {
				t.Fatalf("execution[%d] prompt did not contain %q; got:\n%s", i, want, gotText)
			}
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("prompt_queue after FIFO drain = %v, want empty", q)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final state = %q, want idle", state)
		}
	})

	t.Run("IdleQueueAndDowngradedSteerAutoDrain", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("B2 idle auto-drain", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "IDLE_QUEUE_AUTO_DRAIN",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("idle queue status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if got := h.drv.promptCount(); got != 1 {
			t.Fatalf("promptCount after idle queue = %d, want 1", got)
		}
		if !strings.Contains(h.drv.snapshotPrompts()[0].Blocks[0].Text, "IDLE_QUEUE_AUTO_DRAIN") {
			t.Fatalf("prompt 1 missing IDLE_QUEUE_AUTO_DRAIN")
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("queue after idle queue drain = %v, want empty", q)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "IDLE_STEER_AUTO_DRAIN",
			"delivery": "steer",
		})
		if st != http.StatusAccepted {
			t.Fatalf("idle steer status=%d body=%s", st, string(raw))
		}
		var steerResp struct {
			Delivery       string `json:"delivery"`
			DowngradedFrom string `json:"downgraded_from"`
			QueueID        string `json:"queue_id"`
			Status         string `json:"status"`
		}
		if err := json.Unmarshal(raw, &steerResp); err != nil {
			t.Fatalf("decode steerResp: %v", err)
		}
		if steerResp.Delivery != "queue" || steerResp.DowngradedFrom != "steer" || steerResp.Status != "queued" || steerResp.QueueID == "" {
			t.Fatalf("unexpected downgraded steer resp: %+v", steerResp)
		}
		h.srv.bgWG.Wait()

		if got := h.drv.promptCount(); got != 2 {
			t.Fatalf("promptCount after idle downgraded steer = %d, want 2", got)
		}
		if !strings.Contains(h.drv.snapshotPrompts()[1].Blocks[0].Text, "IDLE_STEER_AUTO_DRAIN") {
			t.Fatalf("prompt 2 missing IDLE_STEER_AUTO_DRAIN")
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("queue after downgraded steer drain = %v, want empty", q)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final state = %q, want idle", state)
		}
	})

	t.Run("UnconsumedSteersPreservedInPromptQueueAndExecuted", func(t *testing.T) {
		var steerDir string
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, acpSID string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum >= 1 && callNum <= 5 {
					if err := acp.EnqueueSteer(ctx, steerDir, acpSID, fmt.Sprintf("followup-steer-%d", callNum)); err != nil {
						return acp.SessionPromptResult{}, err
					}
				} else if callNum == 6 {
					if err := acp.EnqueueSteer(ctx, steerDir, acpSID, "UNCONSUMED_STEER_PRESERVED"); err != nil {
						return acp.SessionPromptResult{}, err
					}
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("reply-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:               drv,
			supportsMidTurnSteer: true,
		})
		steerDir = filepath.Join(h.runDir, "steer")
		if err := os.MkdirAll(steerDir, 0o700); err != nil {
			t.Fatalf("mkdir steerDir: %v", err)
		}
		sess := h.createSession("B2 unconsumed steers", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "initial turn triggering steer overflow",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		prompts := drv.snapshotPrompts()
		if len(prompts) != 7 {
			t.Fatalf("prompt count = %d, want 7 (1 initial + 5 followups + 1 queued Turn 2)", len(prompts))
		}
		if !strings.Contains(prompts[6].Blocks[0].Text, "UNCONSUMED_STEER_PRESERVED") {
			t.Fatalf("Turn 2 prompt missing UNCONSUMED_STEER_PRESERVED; got:\n%s", prompts[6].Blocks[0].Text)
		}
		var summary, payloadJSON string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text, COALESCE(payload_json, '') FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'user_message';`,
			sess.ID,
		).Scan(&summary, &payloadJSON); err != nil {
			t.Fatalf("query Turn 2 user_message: %v", err)
		}
		if summary != "UNCONSUMED_STEER_PRESERVED" {
			t.Fatalf("Turn 2 user_message summary = %q, want UNCONSUMED_STEER_PRESERVED", summary)
		}
		var pl map[string]any
		if err := json.Unmarshal([]byte(payloadJSON), &pl); err != nil {
			t.Fatalf("unmarshal Turn 2 payload_json %q: %v", payloadJSON, err)
		}
		if qid, ok := pl["queue_id"].(string); !ok || qid == "" {
			t.Fatalf("Turn 2 user_message payload missing queue_id: %q", payloadJSON)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
	})

	t.Run("RejectedWith409OnBlockedAndArchivedWithZeroSideEffects", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		blockedSess := h.createSession("B2 blocked", "act", false)
		archivedSess := h.createSession("B2 archived", "act", false)

		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'blocked' WHERE id = ?;`, blockedSess.ID,
		); err != nil {
			t.Fatalf("mark blocked: %v", err)
		}
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'archived' WHERE id = ?;`, archivedSess.ID,
		); err != nil {
			t.Fatalf("mark archived: %v", err)
		}

		countEvents := func(sid string) int {
			var n int
			if err := h.store.Reader().QueryRowContext(context.Background(),
				`SELECT COUNT(*) FROM events WHERE session_id = ?;`, sid,
			).Scan(&n); err != nil {
				t.Fatalf("count events(%s): %v", sid, err)
			}
			return n
		}
		blockedEvBefore := countEvents(blockedSess.ID)
		archivedEvBefore := countEvents(archivedSess.ID)

		for _, delivery := range []string{"send", "queue", "steer"} {
			st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+blockedSess.ID+"/messages", map[string]any{
				"content":  "should reject blocked " + delivery,
				"delivery": delivery,
			})
			if st != http.StatusConflict {
				t.Fatalf("blocked delivery=%s status=%d body=%s, want 409", delivery, st, string(raw))
			}
			var errBody apiErrorEnvelope
			if err := json.Unmarshal(raw, &errBody); err != nil {
				t.Fatalf("decode blocked err: %v", err)
			}
			if errBody.Error.Code != "session_locked" {
				t.Fatalf("blocked delivery=%s error=%q, want session_locked", delivery, errBody.Error.Code)
			}

			st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+archivedSess.ID+"/messages", map[string]any{
				"content":  "should reject archived " + delivery,
				"delivery": delivery,
			})
			if st != http.StatusConflict {
				t.Fatalf("archived delivery=%s status=%d body=%s, want 409", delivery, st, string(raw))
			}
			if err := json.Unmarshal(raw, &errBody); err != nil {
				t.Fatalf("decode archived err: %v", err)
			}
			if errBody.Error.Code != "session_archived" {
				t.Fatalf("archived delivery=%s error=%q, want session_archived", delivery, errBody.Error.Code)
			}
		}

		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver promptCount = %d, want 0", got)
		}
		if q := h.queryQueueContents(blockedSess.ID); len(q) != 0 {
			t.Fatalf("blocked queue = %v, want empty", q)
		}
		if q := h.queryQueueContents(archivedSess.ID); len(q) != 0 {
			t.Fatalf("archived queue = %v, want empty", q)
		}
		if got := countEvents(blockedSess.ID); got != blockedEvBefore {
			t.Fatalf("blocked events = %d, want %d", got, blockedEvBefore)
		}
		if got := countEvents(archivedSess.ID); got != archivedEvBefore {
			t.Fatalf("archived events = %d, want %d", got, archivedEvBefore)
		}
	})
}

// ---------------------------------------------------------------------------
// B4: context.Canceled outside handleStopSession resets attention_state to
//     idle; POST /api/v1/workers/stop-all snapshots/stops active sessions,
//     emits state_delta per stopped session on WS/EventBus, counts waiting_exec.
// ---------------------------------------------------------------------------

func TestB4ContextCanceledResetAndStopAllWorkers(t *testing.T) {
	t.Parallel()
	t.Run("ContextCanceledOutsideHandleStopResetsToIdle", func(t *testing.T) {
		entered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				close(entered)
				<-ctx.Done()
				return acp.SessionPromptResult{}, ctx.Err()
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B4 external cancel", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "turn canceled externally",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("turn never entered driver.Prompt")
		}

		if err := h.mgr.StopSession(context.Background(), sess.ID); err != nil {
			t.Fatalf("mgr.StopSession: %v", err)
		}
		h.srv.bgWG.Wait()

		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state after external context.Canceled = %q, want idle", state)
		}
		var errEvents int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'error';`, sess.ID,
		).Scan(&errEvents); err != nil {
			t.Fatalf("count error events: %v", err)
		}
		if errEvents != 0 {
			t.Fatalf("error event count = %d, want 0", errEvents)
		}
	})

	t.Run("StopAllSnapshotsActiveEmitsStateDeltaAndCountsWaitingExec", func(t *testing.T) {
		entered := make(chan struct{})
		wsSubscribed := make(chan struct{}, 1)
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				close(entered)
				<-ctx.Done()
				return acp.SessionPromptResult{}, ctx.Err()
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			onStreamSubscribed: func() {
				wsSubscribed <- struct{}{}
			},
		})
		sRunning := h.createSession("B4 running", "act", false)
		sWaiting := h.createSession("B4 waiting_exec", "act", false)
		sIdle := h.createSession("B4 idle", "act", false)
		sBlocked := h.createSession("B4 blocked", "act", false)

		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'lease-b4', acp_session_ref = 'ref-wait', frozen_prefix_sha256 = 'sha-wait' WHERE id = ?;`,
			sWaiting.ID,
		); err != nil {
			t.Fatalf("set waiting_exec: %v", err)
		}
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET acp_session_ref = 'keep-idle-ref' WHERE id = ?;`, sIdle.ID,
		); err != nil {
			t.Fatalf("set idle ref: %v", err)
		}
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'blocked' WHERE id = ?;`, sBlocked.ID,
		); err != nil {
			t.Fatalf("set blocked: %v", err)
		}

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sRunning.ID+"/messages", map[string]any{
			"content":  "running turn",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send running status=%d body=%s", st, string(raw))
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("running turn never entered Prompt")
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sRunning.ID+"/messages", map[string]any{
			"content":  "Q1 preserved by stop-all",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		sub := h.bus.Subscribe(128)
		defer sub.Close()
		wsConn := dialStreamWS(t, h.ts.URL, wsSubscribed)

		st, raw = h.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"arm": true})
		if st != http.StatusAccepted {
			t.Fatalf("stop-all arm status=%d body=%s", st, string(raw))
		}
		var armResp struct {
			ConfirmToken  string `json:"confirm_token"`
			ActiveWorkers int    `json:"active_workers"`
		}
		if err := json.Unmarshal(raw, &armResp); err != nil {
			t.Fatalf("decode armResp: %v", err)
		}
		if armResp.ConfirmToken == "" || armResp.ActiveWorkers != 2 {
			t.Fatalf("armResp = %+v, want non-empty token and active_workers=2", armResp)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"confirm_token": armResp.ConfirmToken})
		if st != http.StatusOK {
			t.Fatalf("stop-all confirm status=%d body=%s", st, string(raw))
		}
		var confirmResp struct {
			Stopped        bool `json:"stopped"`
			StoppedWorkers int  `json:"stopped_workers"`
		}
		if err := json.Unmarshal(raw, &confirmResp); err != nil {
			t.Fatalf("decode confirmResp: %v", err)
		}
		if !confirmResp.Stopped || confirmResp.StoppedWorkers != 2 {
			t.Fatalf("confirmResp = %+v, want stopped=true stopped_workers=2", confirmResp)
		}
		h.srv.bgWG.Wait()

		seenBus := map[string]bool{}
		for len(seenBus) < 2 {
			ev := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
				return ev.Kind == "state_delta" && strings.Contains(ev.Summary, "Stop All")
			})
			seenBus[ev.SessionID] = true
		}
		if !seenBus[sRunning.ID] || !seenBus[sWaiting.ID] {
			t.Fatalf("bus state_delta sessions = %v, want {%s, %s}", seenBus, sRunning.ID, sWaiting.ID)
		}

		seenWS := map[string]bool{}
		for len(seenWS) < 2 {
			fr := readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
				return f.Kind == "state_delta" && strings.Contains(f.Summary, "Stop All")
			})
			seenWS[fr.SessionID] = true
		}
		if !seenWS[sRunning.ID] || !seenWS[sWaiting.ID] {
			t.Fatalf("ws state_delta sessions = %v, want {%s, %s}", seenWS, sRunning.ID, sWaiting.ID)
		}

		if state := h.queryAttentionState(sRunning.ID); state != "idle" {
			t.Fatalf("sRunning state = %q, want idle", state)
		}
		if q := h.queryQueueContents(sRunning.ID); len(q) != 1 || q[0] != "Q1 preserved by stop-all" {
			t.Fatalf("sRunning queue = %v, want preserved Q1", q)
		}
		if state := h.queryAttentionState(sWaiting.ID); state != "idle" {
			t.Fatalf("sWaiting state = %q, want idle", state)
		}
		var leaseID, acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sWaiting.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query sWaiting columns: %v", err)
		}
		if leaseID.Valid || acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("sWaiting expected NULL lease/acpRef/prefixSHA, got lease=%v acpRef=%v prefixSHA=%v", leaseID, acpRef, prefixSHA)
		}
		if state := h.queryAttentionState(sIdle.ID); state != "idle" {
			t.Fatalf("sIdle state = %q, want idle", state)
		}
		var idleRef sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref FROM sessions WHERE id = ?;`, sIdle.ID,
		).Scan(&idleRef); err != nil {
			t.Fatalf("query sIdle ref: %v", err)
		}
		if !idleRef.Valid || idleRef.String != "keep-idle-ref" {
			t.Fatalf("sIdle acp_session_ref mutated: %v", idleRef)
		}
		if state := h.queryAttentionState(sBlocked.ID); state != "blocked" {
			t.Fatalf("sBlocked state = %q, want blocked", state)
		}
		for _, inactiveID := range []string{sIdle.ID, sBlocked.ID} {
			var n int
			if err := h.store.Reader().QueryRowContext(context.Background(),
				`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text LIKE '%Stop All%';`,
				inactiveID,
			).Scan(&n); err != nil {
				t.Fatalf("count Stop All events for %s: %v", inactiveID, err)
			}
			if n != 0 {
				t.Fatalf("inactive session %s got %d Stop All state_delta events, want 0", inactiveID, n)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// B5: When assistant_message or error event arrives on EventBus/WS, SQLite
//     sessions.attention_state is ALREADY 'idle' or 'errored' (never 'running').
// ---------------------------------------------------------------------------

func TestB5EventBusAndWSStateOrderingOnAssistantAndError(t *testing.T) {
	t.Parallel()
	t.Run("AssistantMessageSeesIdleInSQLiteOnBusAndWS", func(t *testing.T) {
		wsSubscribed := make(chan struct{}, 1)
		h := newDispatchHarness(t, dispatchHarnessOpts{
			onStreamSubscribed: func() {
				wsSubscribed <- struct{}{}
			},
		})
		sess := h.createSession("B5 assistant ordering", "act", false)

		sub := h.bus.Subscribe(64)
		defer sub.Close()
		wsConn := dialStreamWS(t, h.ts.URL, wsSubscribed)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "hello B5",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}

		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "assistant_message"
		})
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("SQLite attention_state on EventBus assistant_message = %q, want idle", state)
		}

		readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
			return f.SessionID == sess.ID && f.Kind == "assistant_message"
		})
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("SQLite attention_state on WS assistant_message = %q, want idle", state)
		}
		h.srv.bgWG.Wait()
	})

	t.Run("ErrorEventSeesErroredInSQLiteOnDriverFailureAndQueuedQuotaError", func(t *testing.T) {
		wsSubscribed := make(chan struct{}, 1)
		drvErr := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				return acp.SessionPromptResult{}, errors.New("fatal provider rejection")
			},
		}
		h1 := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drvErr,
			onStreamSubscribed: func() {
				wsSubscribed <- struct{}{}
			},
		})
		s1 := h1.createSession("B5 driver error", "act", false)
		sub1 := h1.bus.Subscribe(64)
		defer sub1.Close()
		ws1 := dialStreamWS(t, h1.ts.URL, wsSubscribed)

		st, raw := h1.doJSON(http.MethodPost, "/api/v1/sessions/"+s1.ID+"/messages", map[string]any{
			"content":  "trigger error",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}
		waitBusEvent(t, sub1, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == s1.ID && ev.Kind == "error"
		})
		if state := h1.queryAttentionState(s1.ID); state != "errored" {
			t.Fatalf("SQLite attention_state on EventBus error = %q, want errored", state)
		}
		readWSFrameMatching(t, ws1, 5*time.Second, func(f streamEventFrame) bool {
			return f.SessionID == s1.ID && f.Kind == "error"
		})
		if state := h1.queryAttentionState(s1.ID); state != "errored" {
			t.Fatalf("SQLite attention_state on WS error = %q, want errored", state)
		}
		h1.srv.bgWG.Wait()

		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv2 := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok-1"}, nil
			},
		}
		qg := &hookQuotaGuard{
			onCheck: func(_ context.Context, _, _ string, callNum int32) (quota.Status, error) {
				if callNum >= 4 {
					return quota.Status{Allowed: false}, errors.New("quota budget exhausted")
				}
				return quota.Status{Allowed: true}, nil
			},
		}
		h2 := newDispatchHarness(t, dispatchHarnessOpts{driver: drv2, quota: qg})
		s2 := h2.createSession("B5 queued quota error", "act", false)
		sub2 := h2.bus.Subscribe(64)
		defer sub2.Close()

		st, raw = h2.doJSON(http.MethodPost, "/api/v1/sessions/"+s2.ID+"/messages", map[string]any{
			"content":  "turn 1",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("turn 1 never entered Prompt")
		}
		st, raw = h2.doJSON(http.MethodPost, "/api/v1/sessions/"+s2.ID+"/messages", map[string]any{
			"content":  "queued turn 2 denied by quota",
			"delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue turn 2 status=%d body=%s", st, string(raw))
		}
		close(turn1Release)

		waitBusEvent(t, sub2, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == s2.ID && ev.Kind == "error"
		})
		if state := h2.queryAttentionState(s2.ID); state != "errored" {
			t.Fatalf("SQLite attention_state on queued-turn quota error = %q, want errored", state)
		}
		h2.srv.bgWG.Wait()
	})
}

// ---------------------------------------------------------------------------
// B6: Stopping an active turn clears acp_session_ref and frozen_prefix_sha256;
//     loadReplayHistory annotates turns missing assistant_message as stopped/canceled.
// ---------------------------------------------------------------------------

func TestB6StopClearsACPRefAndReplayAnnotatesAbortedTurn(t *testing.T) {
	t.Parallel()
	turn2Entered := make(chan struct{})
	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
			switch callNum {
			case 1:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "completed-turn-1"}, nil
			case 2:
				close(turn2Entered)
				<-ctx.Done()
				return acp.SessionPromptResult{}, ctx.Err()
			default:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "completed-turn-3"}, nil
			}
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{
		driver:              drv,
		supportsSessionLoad: true,
	})
	sess := h.createSession("B6 stop clears ref and replay", "act", false)

	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "Turn 1 normal prompt",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
	}
	h.srv.bgWG.Wait()

	var acpRef, prefixSHA sql.NullString
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
	).Scan(&acpRef, &prefixSHA); err != nil {
		t.Fatalf("query refs after Turn 1: %v", err)
	}
	if !acpRef.Valid || acpRef.String == "" || !prefixSHA.Valid || prefixSHA.String == "" {
		t.Fatalf("expected non-empty acp_session_ref & frozen_prefix_sha256 after Turn 1; got ref=%v sha=%v", acpRef, prefixSHA)
	}

	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "Turn 2 aborted prompt",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
	}
	select {
	case <-turn2Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Turn 2 never entered Prompt")
	}
	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("stop Turn 2 status=%d body=%s", st, string(raw))
	}
	h.srv.bgWG.Wait()

	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
	).Scan(&acpRef, &prefixSHA); err != nil {
		t.Fatalf("query refs after stop: %v", err)
	}
	if acpRef.Valid || prefixSHA.Valid {
		t.Fatalf("expected NULL acp_session_ref & frozen_prefix_sha256 after stop; got ref=%v sha=%v", acpRef, prefixSHA)
	}

	hist := h.srv.loadReplayHistory(context.Background(), sess.ID, 3)
	if len(hist) != 2 {
		t.Fatalf("loadReplayHistory len = %d, want 2: %+v", len(hist), hist)
	}
	if hist[0].TurnSeq != 1 || hist[0].UserPrompt != "Turn 1 normal prompt" || hist[0].Assistant != "completed-turn-1" {
		t.Fatalf("hist[0] = %+v, unexpected", hist[0])
	}
	if hist[1].TurnSeq != 2 || hist[1].UserPrompt != "Turn 2 aborted prompt" || hist[1].Assistant != "[Turn stopped/canceled before response]" {
		t.Fatalf("hist[1] = %+v, want Turn 2 annotated as [Turn stopped/canceled before response]", hist[1])
	}

	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "Turn 3 safe continuation",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 3 status=%d body=%s", st, string(raw))
	}
	h.srv.bgWG.Wait()

	if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
		t.Fatalf("expected 0 LoadSession calls after stop cleared acp_session_ref; got %v", loads)
	}
	prompts := drv.snapshotPrompts()
	if len(prompts) != 3 {
		t.Fatalf("prompt count = %d, want 3", len(prompts))
	}
	t3Text := prompts[2].Blocks[0].Text
	if !strings.Contains(t3Text, "Turn 2 aborted prompt") || !strings.Contains(t3Text, "[Turn stopped/canceled before response]") {
		t.Fatalf("Turn 3 replay prompt missing stopped/canceled annotation for Turn 2:\n%s", t3Text)
	}
}

// ---------------------------------------------------------------------------
// B7: Steer with attachments downgrades to queue preserving attachments;
//     user_steer records DeliveryResult.TurnSeq & returns event_seq;
//     queueing on running session does NOT mutate mode/unattended_mode;
//     POST /handoff returns 409 session_busy when running/waiting_exec;
//     POST /unlock does NOT overwrite running/archived.
// ---------------------------------------------------------------------------

func TestB7SteerAttachmentsTurnSeqModeGuardHandoffBusyAndUnlockGuard(t *testing.T) {
	t.Parallel()
	t.Run("SteerWithAttachmentsDowngradesAndPreservesAttachments", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
			onSteer: func(context.Context, string, string) (bool, error) {
				return true, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B7 steer attachments", "act", false)

		pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
		pngSHA := h.uploadBlob("image/png", pngBytes)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1 active",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered Prompt")
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":           "steer carrying png",
			"delivery":          "steer",
			"attachment_hashes": []string{pngSHA},
		})
		if st != http.StatusAccepted {
			t.Fatalf("steer with attachment status=%d body=%s, want 202", st, string(raw))
		}
		var steerResp struct {
			Delivery       string `json:"delivery"`
			DowngradedFrom string `json:"downgraded_from"`
			QueueID        string `json:"queue_id"`
			Status         string `json:"status"`
		}
		if err := json.Unmarshal(raw, &steerResp); err != nil {
			t.Fatalf("decode steerResp: %v", err)
		}
		if steerResp.Delivery != "queue" || steerResp.DowngradedFrom != "steer" || steerResp.QueueID == "" || steerResp.Status != "queued" {
			t.Fatalf("unexpected downgraded steer response: %+v", steerResp)
		}
		if got := drv.steerCount(); got != 0 {
			t.Fatalf("driver.Steer called %d times, want 0 when attachment_hashes present", got)
		}

		close(turn1Release)
		h.srv.bgWG.Wait()

		prompts := drv.snapshotPrompts()
		if len(prompts) != 2 {
			t.Fatalf("prompt count = %d, want 2", len(prompts))
		}
		wantB64 := base64.StdEncoding.EncodeToString(pngBytes)
		t2 := prompts[1].Blocks
		if len(t2) != 2 || t2[1].Type != "image" || t2[1].MIMEType != "image/png" || t2[1].Data != wantB64 {
			t.Fatalf("Turn 2 missing preserved PNG attachment: %+v", t2)
		}
	})

	t.Run("UserSteerRecordsDeliveryResultTurnSeqAndReturnsEventSeq", func(t *testing.T) {
		turn2Entered := make(chan struct{})
		turn2Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 2 {
					close(turn2Entered)
					<-turn2Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
			onSteer: func(context.Context, string, string) (bool, error) {
				return true, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B7 steer turn_seq", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 2 running",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 2 never entered Prompt")
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":   "mid-turn guidance",
			"delivery":  "steer",
			"client_id": "cli-steer-2",
		})
		if st != http.StatusOK {
			t.Fatalf("steer status=%d body=%s, want 200", st, string(raw))
		}
		var resp struct {
			Delivery string `json:"delivery"`
			Status   string `json:"status"`
			EventSeq int64  `json:"event_seq"`
			ClientID string `json:"client_id"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode steer resp: %v", err)
		}
		if resp.Delivery != "steer" || resp.Status != "steered" || resp.EventSeq <= 0 || resp.ClientID != "cli-steer-2" {
			t.Fatalf("unexpected steer response: %+v", resp)
		}

		var evTurn int
		var evKind, evSummary string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT turn_seq, kind, summary_text FROM events WHERE seq = ?;`, resp.EventSeq,
		).Scan(&evTurn, &evKind, &evSummary); err != nil {
			t.Fatalf("query user_steer event seq=%d: %v", resp.EventSeq, err)
		}
		if evTurn != 2 || evKind != "user_steer" || evSummary != "mid-turn guidance" {
			t.Fatalf("user_steer event = (turn=%d kind=%q summary=%q), want (2, user_steer, mid-turn guidance)", evTurn, evKind, evSummary)
		}

		close(turn2Release)
		h.srv.bgWG.Wait()
	})

	t.Run("QueueingOnRunningSessionDoesNotMutateModeOrUnattended", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B7 mode guard", "ask_plan", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1 in ask_plan",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered Prompt")
		}

		for _, delivery := range []string{"queue", "send", "steer"} {
			st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
				"content":         "attempt mode flip via " + delivery,
				"delivery":        delivery,
				"mode":            "act",
				"unattended_mode": true,
			})
			if st != http.StatusAccepted {
				t.Fatalf("delivery=%s status=%d body=%s, want 202", delivery, st, string(raw))
			}
		}

		checkModeUnchanged := func(stage string) {
			var mode string
			var unattended int
			if err := h.store.Reader().QueryRowContext(context.Background(),
				`SELECT mode, unattended_mode FROM sessions WHERE id = ?;`, sess.ID,
			).Scan(&mode, &unattended); err != nil {
				t.Fatalf("query mode (%s): %v", stage, err)
			}
			if mode != "ask_plan" || unattended != 0 {
				t.Fatalf("(%s) mode=%q unattended=%d, want ask_plan and 0", stage, mode, unattended)
			}
		}
		checkModeUnchanged("while running")
		close(turn1Release)
		h.srv.bgWG.Wait()
		checkModeUnchanged("after completion")
	})

	t.Run("HandoffBusyAndUnlockStateGuards", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					select {
					case <-turn1Release:
					case <-ctx.Done():
						return acp.SessionPromptResult{}, ctx.Err()
					}
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B7 handoff/unlock guards", "act", false)
		archivedSess := h.createSession("B7 archived unlock guard", "act", false)
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'archived' WHERE id = ?;`, archivedSess.ID,
		); err != nil {
			t.Fatalf("set archived: %v", err)
		}

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "active turn",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered Prompt")
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff", map[string]any{})
		if st != http.StatusConflict {
			t.Fatalf("handoff while running status=%d body=%s, want 409", st, string(raw))
		}
		var errBody apiErrorEnvelope
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode handoff running err: %v", err)
		}
		if errBody.Error.Code != "session_busy" {
			t.Fatalf("handoff while running error=%q, want session_busy", errBody.Error.Code)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/unlock", map[string]any{"guidance": "try unlock running"})
		if st != http.StatusConflict {
			t.Fatalf("unlock while running status=%d body=%s, want 409", st, string(raw))
		}
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode unlock running err: %v", err)
		}
		if errBody.Error.Code != "session_busy" {
			t.Fatalf("unlock while running error=%q, want session_busy", errBody.Error.Code)
		}
		if state := h.queryAttentionState(sess.ID); state != "running" {
			t.Fatalf("running session state overwritten to %q by unlock", state)
		}

		close(turn1Release)
		h.srv.bgWG.Wait()

		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'waiting_exec' WHERE id = ?;`, sess.ID,
		); err != nil {
			t.Fatalf("set waiting_exec: %v", err)
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff", map[string]any{})
		if st != http.StatusConflict {
			t.Fatalf("handoff while waiting_exec status=%d body=%s, want 409", st, string(raw))
		}
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode handoff waiting_exec err: %v", err)
		}
		if errBody.Error.Code != "session_busy" {
			t.Fatalf("handoff while waiting_exec error=%q, want session_busy", errBody.Error.Code)
		}
		var succCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?;`, sess.ID,
		).Scan(&succCount); err != nil {
			t.Fatalf("count successors: %v", err)
		}
		if succCount != 0 {
			t.Fatalf("successor count after rejected handoffs = %d, want 0", succCount)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+archivedSess.ID+"/unlock", map[string]any{"guidance": "try unlock archived"})
		if st != http.StatusConflict {
			t.Fatalf("unlock archived status=%d body=%s, want 409", st, string(raw))
		}
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode unlock archived err: %v", err)
		}
		if errBody.Error.Code != "session_archived" {
			t.Fatalf("unlock archived error=%q, want session_archived", errBody.Error.Code)
		}
		if state := h.queryAttentionState(archivedSess.ID); state != "archived" {
			t.Fatalf("archived session state overwritten to %q by unlock", state)
		}
	})
}

// ---------------------------------------------------------------------------
// B8: POST /handoff deletes ephemeral handoff-arch-* from WorkerManager;
//     Turn 1 of source=="handoff" receives TurnSeq==0 state_delta in StateDeltas;
//     RewindCodeOnly queues its StateDelta into WorkerManager for next turn.
// ---------------------------------------------------------------------------

func TestB8HandoffArchCleanupInitialDeltasAndRewindCodeOnly(t *testing.T) {
	t.Parallel()
	t.Run("HandoffDeletesEphemeralArchAndInjectsTurn0StateDeltaOnTurn1", func(t *testing.T) {
		var archSIDMu sync.Mutex
		var archSID string

		drv := &flexStubDriver{
			onNewSession: func(_ context.Context, p acp.DriverSessionParams) (string, error) {
				if strings.HasPrefix(p.SessionID, "handoff-arch-") {
					archSIDMu.Lock()
					archSID = p.SessionID
					archSIDMu.Unlock()
					return "acp-arch-1", nil
				}
				return "acp-sess-" + p.SessionID, nil
			},
			onPrompt: func(_ context.Context, acpSID string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				if acpSID == "acp-arch-1" {
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "ARCH_HANDOFF_SUMMARY: Goal-X verified"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "regular-reply"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		parent := h.createSession("B8 handoff parent", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/messages", map[string]any{
			"content":  "Establish Goal-X",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("parent Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		sub := h.bus.Subscribe(256)
		defer sub.Close()

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+parent.ID+"/handoff", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("POST /handoff status=%d body=%s", st, string(raw))
		}
		var hRes handoffResult
		if err := json.Unmarshal(raw, &hRes); err != nil {
			t.Fatalf("decode handoffResult: %v", err)
		}
		if hRes.SuccessorSessionID == "" {
			t.Fatalf("empty successor_session_id in %+v", hRes)
		}
		if hRes.ParentSessionID != parent.ID {
			t.Fatalf("parent_session_id = %q, want %q", hRes.ParentSessionID, parent.ID)
		}
		if !strings.Contains(hRes.Summary, "ARCH_HANDOFF_SUMMARY: Goal-X verified") {
			t.Fatalf("handoff summary missing architect output, got %q", hRes.Summary)
		}

		// Persisted Turn 0 state_delta row carries the structured handoff_summary payload_json.
		var handoffPayloadRaw sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT payload_json FROM events WHERE session_id = ? AND turn_seq = 0 AND kind = 'state_delta';`,
			hRes.SuccessorSessionID,
		).Scan(&handoffPayloadRaw); err != nil {
			t.Fatalf("query successor Turn 0 payload_json: %v", err)
		}
		if !handoffPayloadRaw.Valid || handoffPayloadRaw.String == "" {
			t.Fatalf("successor Turn 0 state_delta payload_json is NULL/empty")
		}
		var dbHandoffPayload handoffSummaryPayload
		if err := json.Unmarshal([]byte(handoffPayloadRaw.String), &dbHandoffPayload); err != nil {
			t.Fatalf("unmarshal Turn 0 payload_json %q: %v", handoffPayloadRaw.String, err)
		}
		if dbHandoffPayload.Kind != "handoff_summary" || dbHandoffPayload.ParentSessionID != parent.ID || dbHandoffPayload.PrunedTurns != hRes.PrunedTurns {
			t.Fatalf("Turn 0 payload_json = %+v, want kind=handoff_summary parent=%s pruned=%d", dbHandoffPayload, parent.ID, hRes.PrunedTurns)
		}

		// The published EventBus state_delta event carries the matching payload.
		busHandoffEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == hRes.SuccessorSessionID && ev.Kind == "state_delta" && ev.TurnSeq == 0
		})
		var busHandoffPayload handoffSummaryPayload
		if err := json.Unmarshal([]byte(busHandoffEv.Payload), &busHandoffPayload); err != nil {
			t.Fatalf("unmarshal EventBus state_delta payload %q: %v", busHandoffEv.Payload, err)
		}
		if busHandoffPayload.Kind != "handoff_summary" || busHandoffPayload.ParentSessionID != parent.ID || busHandoffPayload.PrunedTurns != hRes.PrunedTurns {
			t.Fatalf("EventBus state_delta payload = %+v, want kind=handoff_summary parent=%s pruned=%d", busHandoffPayload, parent.ID, hRes.PrunedTurns)
		}
		if busHandoffPayload != dbHandoffPayload {
			t.Fatalf("EventBus payload %+v != persisted payload %+v", busHandoffPayload, dbHandoffPayload)
		}

		archSIDMu.Lock()
		gotArchSID := archSID
		archSIDMu.Unlock()
		if !strings.HasPrefix(gotArchSID, "handoff-arch-") {
			t.Fatalf("expected ephemeral handoff-arch-* session to run, got %q", gotArchSID)
		}
		if err := h.mgr.StopSession(context.Background(), gotArchSID); !errors.Is(err, acp.ErrSessionNotFound) {
			t.Fatalf("WorkerManager.StopSession(%s) = %v, want ErrSessionNotFound", gotArchSID, err)
		}
		if err := h.mgr.SetSessionMode(gotArchSID, "ask_plan"); !errors.Is(err, acp.ErrSessionNotFound) {
			t.Fatalf("WorkerManager.SetSessionMode(%s) = %v, want ErrSessionNotFound", gotArchSID, err)
		}

		var src string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT source FROM sessions WHERE id = ?;`, hRes.SuccessorSessionID,
		).Scan(&src); err != nil {
			t.Fatalf("query successor source: %v", err)
		}
		if src != "handoff" {
			t.Fatalf("successor source = %q, want handoff", src)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+hRes.SuccessorSessionID+"/messages", map[string]any{
			"content":  "Continue after handoff",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("successor Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		prompts := drv.snapshotPrompts()
		if len(prompts) != 3 {
			t.Fatalf("prompt count = %d, want 3 (parent T1 + arch handoff + successor T1)", len(prompts))
		}
		succTurn1Prompt := prompts[2].Blocks[0].Text
		if !strings.Contains(succTurn1Prompt, "<system-state-delta>") || !strings.Contains(succTurn1Prompt, "ARCH_HANDOFF_SUMMARY: Goal-X verified") {
			t.Fatalf("successor Turn 1 prompt missing Turn 0 handoff state_delta:\n%s", succTurn1Prompt)
		}

		// Unknown session id: 404 not_found with zero new sessions and zero new events.
		countRows := func(table string) int {
			var n int
			if err := h.store.Reader().QueryRowContext(context.Background(),
				`SELECT COUNT(*) FROM `+table+`;`,
			).Scan(&n); err != nil {
				t.Fatalf("count %s rows: %v", table, err)
			}
			return n
		}
		sessionsBefore, eventsBefore := countRows("sessions"), countRows("events")
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/nonexistent-handoff-session/handoff", map[string]any{})
		if st != http.StatusNotFound {
			t.Fatalf("handoff unknown session status=%d body=%s, want 404", st, string(raw))
		}
		var notFoundBody apiErrorEnvelope
		if err := json.Unmarshal(raw, &notFoundBody); err != nil {
			t.Fatalf("decode handoff 404 err: %v", err)
		}
		if notFoundBody.Error.Code != "not_found" {
			t.Fatalf("handoff unknown session error=%q, want not_found", notFoundBody.Error.Code)
		}
		if got := countRows("sessions"); got != sessionsBefore {
			t.Fatalf("sessions rows after 404 handoff = %d, want %d", got, sessionsBefore)
		}
		if got := countRows("events"); got != eventsBefore {
			t.Fatalf("events rows after 404 handoff = %d, want %d", got, eventsBefore)
		}
	})

	t.Run("RewindCodeOnlyQueuesStateDeltaIntoWorkerManagerForNextTurn", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{initGitRepo: true})
		sess := h.createSession("B8 rewind code_only", "act", false)

		projID := "demo-proj"
		preSnap, err := h.cpMgr.CapturePreTurn(context.Background(), ship.PreTurnRequest{
			SessionID:        sess.ID,
			PrimaryProjectID: &projID,
			WorktreePath:     sess.WorktreePath,
			TurnSeq:          1,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn: %v", err)
		}
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Edit app.txt to v2",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if err := os.WriteFile(filepath.Join(sess.WorktreePath, "app.txt"), []byte("v2-mutated\n"), 0o600); err != nil {
			t.Fatalf("mutate app.txt: %v", err)
		}
		if _, err := h.cpMgr.CaptureCheckpoint(context.Background(), ship.CaptureCheckpointRequest{
			SessionID:          sess.ID,
			PrimaryProjectID:   &projID,
			WorktreePath:       sess.WorktreePath,
			TurnSeq:            1,
			UserPromptRaw:      "Edit app.txt to v2",
			PreSnapshot:        &preSnap,
			VerificationStatus: "passed",
		}); err != nil {
			t.Fatalf("CaptureCheckpoint: %v", err)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/rewind", map[string]any{
			"turn_seq": 1,
			"mode":     "code_only",
		})
		if st != http.StatusOK {
			t.Fatalf("POST /rewind status=%d body=%s", st, string(raw))
		}
		var rewRes ship.RewindResult
		if err := json.Unmarshal(raw, &rewRes); err != nil {
			t.Fatalf("decode RewindResult: %v", err)
		}
		if strings.TrimSpace(rewRes.StateDelta) == "" {
			t.Fatalf("expected non-empty RewindResult.StateDelta, got %+v", rewRes)
		}
		gotFile, err := os.ReadFile(filepath.Join(sess.WorktreePath, "app.txt"))
		if err != nil {
			t.Fatalf("read restored app.txt: %v", err)
		}
		if string(gotFile) != "v1\n" {
			t.Fatalf("restored app.txt = %q, want v1\\n", string(gotFile))
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Continue after code_only rewind",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		prompts := h.drv.snapshotPrompts()
		if len(prompts) != 2 {
			t.Fatalf("prompt count = %d, want 2", len(prompts))
		}
		t2Prompt := prompts[1].Blocks[0].Text
		if !strings.Contains(t2Prompt, strings.TrimSpace(rewRes.StateDelta)) {
			t.Fatalf("Turn 2 prompt missing queued RewindCodeOnly StateDelta %q:\n%s", rewRes.StateDelta, t2Prompt)
		}
	})
}

// ---------------------------------------------------------------------------
// B9: Dequeued user_message payload includes "queue_id"; enqueuePrompt and
//     DELETE /queue/{id} broadcast queue_updated on EventBus; >16 KiB
//     assistant_message preserves full prose without truncation past 16 KiB.
// ---------------------------------------------------------------------------

func TestB9QueueIDPayloadQueueUpdatedBroadcastAndLargeAssistantProse(t *testing.T) {
	t.Parallel()
	t.Run("QueueUpdatedBroadcastAndDequeuedUserMessageQueueID", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ack-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("B9 queue events", "act", false)

		sub := h.bus.Subscribe(128)
		defer sub.Close()

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content":  "Turn 1 blocking",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered Prompt")
		}

		enqueue := func(text string) string {
			st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
				"content":  text,
				"delivery": "queue",
			})
			if st != http.StatusAccepted {
				t.Fatalf("enqueue %q status=%d body=%s", text, st, string(raw))
			}
			var r struct {
				QueueID string `json:"queue_id"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("decode enqueue resp: %v", err)
			}
			if r.QueueID == "" {
				t.Fatalf("empty queue_id for %q", text)
			}
			return r.QueueID
		}
		q1ID := enqueue("Q1 keep and execute")
		q2ID := enqueue("Q2 delete before dequeue")

		expectQueueUpdated := func(wantAction, wantQID string) {
			t.Helper()
			ev := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
				if ev.SessionID != sess.ID || ev.Kind != "queue_updated" {
					return false
				}
				var p struct {
					Action  string `json:"action"`
					QueueID string `json:"queue_id"`
				}
				if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
					return false
				}
				return p.Action == wantAction && p.QueueID == wantQID
			})
			if ev.Kind != "queue_updated" {
				t.Fatalf("unexpected event: %+v", ev)
			}
		}
		expectQueueUpdated("enqueued", q1ID)
		expectQueueUpdated("enqueued", q2ID)

		st, raw = h.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID+"/queue/"+q2ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE /queue/%s status=%d body=%s", q2ID, st, string(raw))
		}
		expectQueueUpdated("deleted", q2ID)

		close(turn1Release)

		dequeuedEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.TurnSeq == 2 && ev.Kind == "user_message"
		})
		var busPayload struct {
			QueueID string `json:"queue_id"`
		}
		if err := json.Unmarshal([]byte(dequeuedEv.Payload), &busPayload); err != nil {
			t.Fatalf("decode dequeued user_message EventBus payload %q: %v", dequeuedEv.Payload, err)
		}
		if busPayload.QueueID != q1ID {
			t.Fatalf("EventBus user_message queue_id = %q, want %q", busPayload.QueueID, q1ID)
		}
		h.srv.bgWG.Wait()

		var dbPayload string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COALESCE(payload_json, '') FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'user_message';`,
			sess.ID,
		).Scan(&dbPayload); err != nil {
			t.Fatalf("query Turn 2 payload_json: %v", err)
		}
		var dbParsed struct {
			QueueID string `json:"queue_id"`
		}
		if err := json.Unmarshal([]byte(dbPayload), &dbParsed); err != nil {
			t.Fatalf("decode DB Turn 2 payload_json %q: %v", dbPayload, err)
		}
		if dbParsed.QueueID != q1ID {
			t.Fatalf("DB user_message queue_id = %q, want %q", dbParsed.QueueID, q1ID)
		}
		if got := drv.promptCount(); got != 2 {
			t.Fatalf("promptCount = %d, want 2 (deleted Q2 must not run)", got)
		}
	})

	t.Run("LargeAssistantMessageOver16KiBPreservesFullProse", func(t *testing.T) {
		const tailMarker = "::TAIL_MARKER_PAST_16KIB_INTACT::"
		largeProse := "BEGIN_LARGE_PROSE::" + strings.Repeat("0123456789abcdef", 1300) + tailMarker
		if len(largeProse) <= db.MaxEventSummaryBytes+4096 {
			t.Fatalf("test fixture too short: %d bytes", len(largeProse))
		}

		// Branch A: With CAS BlobStore enabled -> spills full prose to CAS referenced by payload_blob_sha256.
		drvCAS := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: largeProse}, nil
			},
		}
		hCAS := newDispatchHarness(t, dispatchHarnessOpts{driver: drvCAS})
		sCAS := hCAS.createSession("B9 large prose CAS", "act", false)

		st, raw := hCAS.doJSON(http.MethodPost, "/api/v1/sessions/"+sCAS.ID+"/messages", map[string]any{
			"content":  "emit large prose CAS",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send CAS status=%d body=%s", st, string(raw))
		}
		hCAS.srv.bgWG.Wait()

		var summaryText string
		var blobSHA sql.NullString
		if err := hCAS.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text, payload_blob_sha256 FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`,
			sCAS.ID,
		).Scan(&summaryText, &blobSHA); err != nil {
			t.Fatalf("query assistant_message (CAS): %v", err)
		}
		if len(summaryText) > db.MaxEventSummaryBytes {
			t.Fatalf("summary_text len = %d exceeds MaxEventSummaryBytes (%d)", len(summaryText), db.MaxEventSummaryBytes)
		}
		if !blobSHA.Valid || blobSHA.String == "" {
			t.Fatal("expected non-empty payload_blob_sha256 for >16 KiB assistant_message")
		}
		resp, err := hCAS.ts.Client().Get(hCAS.ts.URL + "/api/v1/blobs/" + blobSHA.String)
		if err != nil {
			t.Fatalf("GET /api/v1/blobs/%s: %v", blobSHA.String, err)
		}
		gotBlob, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			t.Fatalf("read blob body: %v", rerr)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close blob body: %v", cerr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET blob status=%d body=%s", resp.StatusCode, string(gotBlob))
		}
		if string(gotBlob) != largeProse {
			t.Fatalf("CAS blob len=%d, want exact %d bytes with tail marker preserved", len(gotBlob), len(largeProse))
		}

		// Branch B: Without CAS BlobStore on Server -> preserves full prose in payload_json.full_text.
		drvInline := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				return acp.SessionPromptResult{StopReason: "end_turn", Text: largeProse}, nil
			},
		}
		hInline := newDispatchHarness(t, dispatchHarnessOpts{
			driver:               drvInline,
			disableBlobsOnServer: true,
		})
		sInline := hInline.createSession("B9 large prose inline", "act", false)

		st, raw = hInline.doJSON(http.MethodPost, "/api/v1/sessions/"+sInline.ID+"/messages", map[string]any{
			"content":  "emit large prose inline",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send inline status=%d body=%s", st, string(raw))
		}
		hInline.srv.bgWG.Wait()

		var payloadJSON sql.NullString
		if err := hInline.store.Reader().QueryRowContext(context.Background(),
			`SELECT payload_json FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`,
			sInline.ID,
		).Scan(&payloadJSON); err != nil {
			t.Fatalf("query assistant_message (inline): %v", err)
		}
		if !payloadJSON.Valid || payloadJSON.String == "" {
			t.Fatal("expected non-empty payload_json for >16 KiB assistant_message when blobs disabled")
		}
		var inlineParsed struct {
			FullText string `json:"full_text"`
		}
		if err := json.Unmarshal([]byte(payloadJSON.String), &inlineParsed); err != nil {
			t.Fatalf("unmarshal payload_json: %v", err)
		}
		if inlineParsed.FullText != largeProse {
			t.Fatalf("payload_json.full_text len=%d, want exact %d bytes with tail marker preserved", len(inlineParsed.FullText), len(largeProse))
		}
	})
}

// ---------------------------------------------------------------------------
// Carbon audit backend P0 & P1 remediation regression tests (P0-1 .. P1-4)
// ---------------------------------------------------------------------------

func seedCarbonHandoffCard(t *testing.T, store *db.Store, sessionID, cardID, status string, nowUnix int64) {
	t.Helper()
	card := mcp.HandoffCardPayload{
		CardID: cardID,
		Title:  "Carbon regression card",
		Reason: "Verify handoff reply state guards",
		QuickReplies: []mcp.QuickReply{
			{ID: "ok", Label: "Approve", ReplyText: "Approved by operator", Intent: "confirm", ActionMode: "send"},
			{ID: "defer", Label: "Defer", ReplyText: "Deferred by operator", Intent: "defer", ActionMode: "send"},
		},
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal handoff card %s: %v", cardID, err)
	}
	if _, err := store.Writer().ExecContext(context.Background(),
		`INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES (?, ?, ?, ?, ?);`,
		cardID, sessionID, status, string(raw), nowUnix,
	); err != nil {
		t.Fatalf("insert handoff card %s: %v", cardID, err)
	}
}

// Carbon P0-1: Stop / Stop All / Delete on waiting_exec session with queued prompt
// cancels the detached LocalExecutor job WITHOUT firing onWaitingExecCleared,
// preserves prompt_queue on Stop/Stop All, clears acp_session_ref & execution_lease_id,
// transitions attention_state='idle', emits the expected state_delta, and spawns 0 rogue turns.
func TestCarbonP01WaitingExecStopStopAllAndDeletePreserveQueue(t *testing.T) {
	t.Parallel()
	setupDetachedWaitingExec := func(t *testing.T, title, acpRef, prefixSHA, queuedPrompt string) (
		*dispatchHarness, sessionView, <-chan gate.ExecOutcome,
	) {
		t.Helper()
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_100, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			clock: fakeClock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession(title, "act", false)
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'running', acp_session_ref = ?, frozen_prefix_sha256 = ? WHERE id = ?;`,
			acpRef, prefixSHA, sess.ID,
		); err != nil {
			t.Fatalf("seed running session refs: %v", err)
		}

		fifoPath := filepath.Join(h.baseDir, "p01-gate.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		type submitRes struct {
			out gate.ExecOutcome
			err error
		}
		submitCh := make(chan submitRes, 1)
		go func() {
			out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
				SessionID: sess.ID, WorktreePath: h.repoDir, LockClass: "light",
				Cmd: "cat " + fifoPath, Argv: []string{"cat", fifoPath},
			})
			submitCh <- submitRes{out: out, err: serr}
		}()
		select {
		case <-syncArmedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for LocalExecutor sync timer arm")
		}
		fakeClock.Advance(6 * time.Second)
		select {
		case <-detachedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for LocalExecutor detach")
		}
		select {
		case sr := <-submitCh:
			if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
				t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitOrRun did not return on detach")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
		}
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": queuedPrompt, "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 during waiting_exec status=%d body=%s", st, string(raw))
		}
		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver ran %d prompts during waiting_exec, want 0", got)
		}
		return h, sess, completedCh
	}

	assertClearedAndNoBgEvent := func(t *testing.T, h *dispatchHarness, sid string) {
		t.Helper()
		var n int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sid,
		).Scan(&n); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if n != 0 {
			t.Fatalf("found %d 'Background execution completed.' events (onWaitingExecCleared must not fire)", n)
		}
	}

	t.Run("StopOnWaitingExecCancelsJobPreservesQueueAndClearsRefs", func(t *testing.T) {
		h, sess, completedCh := setupDetachedWaitingExec(
			t, "Carbon P0-1 stop waiting_exec", "acp-p01-stop", "sha-p01-stop", "Q1_PRESERVED_ON_STOP",
		)
		sub := h.bus.Subscribe(64)
		defer sub.Close()

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
		if st != http.StatusOK {
			t.Fatalf("POST /stop status=%d body=%s", st, string(raw))
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusCanceled {
				t.Fatalf("detached job status after /stop = %q (err=%v), want canceled", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job did not exit after POST /stop")
		}
		h.srv.bgWG.Wait()

		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "state_delta" && ev.Summary == "Session stopped by user; prompt_queue preserved."
		})
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state after /stop = %q, want idle", state)
		}
		var leaseID, acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query cleared refs: %v", err)
		}
		if leaseID.Valid || acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("expected NULL lease/acpRef/prefixSHA, got lease=%v acpRef=%v prefixSHA=%v", leaseID, acpRef, prefixSHA)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "Q1_PRESERVED_ON_STOP" {
			t.Fatalf("prompt_queue after /stop = %v, want [Q1_PRESERVED_ON_STOP]", q)
		}
		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver prompt count after /stop = %d, want 0", got)
		}
		assertClearedAndNoBgEvent(t, h, sess.ID)
	})

	t.Run("StopAllOnWaitingExecCancelsJobPreservesQueueAndClearsRefs", func(t *testing.T) {
		h, sess, completedCh := setupDetachedWaitingExec(
			t, "Carbon P0-1 stop-all waiting_exec", "acp-p01-stopall", "sha-p01-stopall", "Q1_PRESERVED_ON_STOP_ALL",
		)
		sub := h.bus.Subscribe(64)
		defer sub.Close()

		st, raw := h.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"arm": true})
		if st != http.StatusAccepted {
			t.Fatalf("stop-all arm status=%d body=%s", st, string(raw))
		}
		var armResp struct {
			ConfirmToken  string `json:"confirm_token"`
			ActiveWorkers int    `json:"active_workers"`
		}
		if err := json.Unmarshal(raw, &armResp); err != nil {
			t.Fatalf("decode armResp: %v", err)
		}
		if armResp.ConfirmToken == "" || armResp.ActiveWorkers != 1 {
			t.Fatalf("armResp = %+v, want token and active_workers=1", armResp)
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"confirm_token": armResp.ConfirmToken})
		if st != http.StatusOK {
			t.Fatalf("stop-all confirm status=%d body=%s", st, string(raw))
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusCanceled {
				t.Fatalf("detached job status after stop-all = %q (err=%v), want canceled", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job did not exit after stop-all")
		}
		h.srv.bgWG.Wait()

		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "state_delta" && ev.Summary == "Session stopped by Stop All; prompt_queue preserved."
		})
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state after stop-all = %q, want idle", state)
		}
		var leaseID, acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query cleared refs: %v", err)
		}
		if leaseID.Valid || acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("expected NULL lease/acpRef/prefixSHA, got lease=%v acpRef=%v prefixSHA=%v", leaseID, acpRef, prefixSHA)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "Q1_PRESERVED_ON_STOP_ALL" {
			t.Fatalf("prompt_queue after stop-all = %v, want [Q1_PRESERVED_ON_STOP_ALL]", q)
		}
		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver prompt count after stop-all = %d, want 0", got)
		}
		assertClearedAndNoBgEvent(t, h, sess.ID)
	})

	t.Run("DeleteOnWaitingExecCancelsJobWithoutSpawningRogueTurn", func(t *testing.T) {
		h, sess, completedCh := setupDetachedWaitingExec(
			t, "Carbon P0-1 delete waiting_exec", "acp-p01-delete", "sha-p01-delete", "Q1_ON_DELETE",
		)
		st, raw := h.doJSON(http.MethodDelete, "/api/v1/sessions/"+sess.ID, nil)
		if st != http.StatusOK {
			t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusCanceled {
				t.Fatalf("detached job status after DELETE = %q (err=%v), want canceled", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job did not exit after DELETE")
		}
		h.srv.bgWG.Wait()

		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver prompt count after DELETE = %d, want 0", got)
		}
		var sessCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&sessCount); err != nil {
			t.Fatalf("count deleted session: %v", err)
		}
		if sessCount != 0 {
			t.Fatalf("deleted session still exists: count=%d", sessCount)
		}
		assertClearedAndNoBgEvent(t, h, sess.ID)
	})
}

// Carbon P0-2: Detached LocalExecutor job completing while the originating acp.RunTurn
// is STILL in-flight (activeDispatches[sid] != nil) atomically restores attention_state='running'
// (never 'idle'), does NOT cancel Turn 1, and lets Turn 1 finish normally before Q1 runs as Turn 2.
func TestCarbonP02DetachedExecCompletionDuringInFlightTurnRestoresRunning(t *testing.T) {
	t.Parallel()
	fakeClock := config.NewFakeClock(time.Unix(1_700_000_200, 0))
	syncArmedCh := make(chan string, 1)
	detachedCh := make(chan string, 1)
	completedCh := make(chan gate.ExecOutcome, 1)
	turn1Entered := make(chan struct{})
	turn1Release := make(chan struct{})
	turn2PromptCh := make(chan string, 1)
	var turn1Canceled atomic.Bool

	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
			switch callNum {
			case 1:
				close(turn1Entered)
				select {
				case <-turn1Release:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-completed-intact"}, nil
				case <-ctx.Done():
					turn1Canceled.Store(true)
					return acp.SessionPromptResult{}, ctx.Err()
				}
			case 2:
				turn2PromptCh <- blocks[0].Text
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-from-q1"}, nil
			default:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "unexpected"}, nil
			}
		},
	}

	var localExec *gate.LocalExecutor
	h := newDispatchHarness(t, dispatchHarnessOpts{
		driver: drv,
		clock:  fakeClock,
		backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
			localExec = gate.NewLocalExecutor(
				config.ExecutionConfig{
					LightConcurrency: 2, HeavyConcurrency: 1,
					QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
				},
				gate.WithLocalClock(fakeClock),
				gate.WithLocalStore(store),
				gate.WithLocalEventBus(bus),
				gate.WithLocalHooks(gate.ExecutorHooks{
					OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
					OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
					OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
				}),
			)
			return &gate.ExecutionRouter{Local: localExec}
		},
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := localExec.Shutdown(shutCtx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	})

	sess := h.createSession("Carbon P0-2 in-flight turn waiting_exec", "act", false)
	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "Turn 1 originating prompt", "delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
	}
	select {
	case <-turn1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Turn 1 never entered driver.Prompt")
	}
	if !h.srv.hasActiveDispatch(sess.ID) {
		t.Fatal("expected activeDispatches[sid] != nil while Turn 1 is in-flight")
	}

	fifoPath := filepath.Join(h.baseDir, "p02-gate.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	type submitRes struct {
		out gate.ExecOutcome
		err error
	}
	submitCh := make(chan submitRes, 1)
	go func() {
		out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
			SessionID: sess.ID, WorktreePath: h.repoDir, LockClass: "light",
			Cmd: "cat " + fifoPath, Argv: []string{"cat", fifoPath},
		})
		submitCh <- submitRes{out: out, err: serr}
	}()
	select {
	case <-syncArmedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sync timer arm")
	}
	fakeClock.Advance(6 * time.Second)
	select {
	case <-detachedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for job detach")
	}
	select {
	case sr := <-submitCh:
		if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
			t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SubmitOrRun did not return on detach")
	}
	if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
		t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
	}

	st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content": "Q1_QUEUED_DURING_INFLIGHT_TURN", "delivery": "queue",
	})
	if st != http.StatusAccepted {
		t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
	}

	// Complete the detached LocalExecutor job while Turn 1 is STILL in-flight.
	wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo writer: %v", err)
	}
	if cerr := wf.Close(); cerr != nil {
		t.Fatalf("close fifo writer: %v", cerr)
	}
	select {
	case out := <-completedCh:
		if out.Status != gate.ExecStatusPassed {
			t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detached job never completed")
	}

	if state := h.queryAttentionState(sess.ID); state != "running" {
		t.Fatalf("attention_state after detached job completed during active Turn 1 = %q, want running", state)
	}
	var leaseID sql.NullString
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
	).Scan(&leaseID); err != nil {
		t.Fatalf("query execution_lease_id: %v", err)
	}
	if leaseID.Valid {
		t.Fatalf("execution_lease_id = %q, want NULL", leaseID.String)
	}
	if turn1Canceled.Load() {
		t.Fatal("Turn 1 was unexpectedly canceled when detached job completed")
	}
	if got := drv.promptCount(); got != 1 {
		t.Fatalf("promptCount while Turn 1 still active = %d, want 1", got)
	}
	if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "Q1_QUEUED_DURING_INFLIGHT_TURN" {
		t.Fatalf("prompt_queue while Turn 1 still active = %v, want [Q1_QUEUED_DURING_INFLIGHT_TURN]", q)
	}
	var bgDoneEvs int
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
		sess.ID,
	).Scan(&bgDoneEvs); err != nil {
		t.Fatalf("count background completed events: %v", err)
	}
	if bgDoneEvs != 0 {
		t.Fatalf("expected 0 'Background execution completed.' events while Turn 1 active, got %d", bgDoneEvs)
	}

	// Release Turn 1; it must complete normally first, then dequeue Q1 as Turn 2.
	close(turn1Release)
	select {
	case t2Prompt := <-turn2PromptCh:
		if !strings.Contains(t2Prompt, "Q1_QUEUED_DURING_INFLIGHT_TURN") {
			t.Fatalf("Turn 2 prompt missing Q1 content:\n%s", t2Prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Q1 was never executed as Turn 2 after Turn 1 finished")
	}
	h.srv.bgWG.Wait()

	if turn1Canceled.Load() {
		t.Fatal("Turn 1 should not have been canceled")
	}
	if got := drv.promptCount(); got != 2 {
		t.Fatalf("final promptCount = %d, want 2", got)
	}
	var t1Reply, t2Reply string
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`, sess.ID,
	).Scan(&t1Reply); err != nil || t1Reply != "turn-1-completed-intact" {
		t.Fatalf("Turn 1 assistant_message = (%q, %v), want turn-1-completed-intact", t1Reply, err)
	}
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'assistant_message';`, sess.ID,
	).Scan(&t2Reply); err != nil || t2Reply != "turn-2-from-q1" {
		t.Fatalf("Turn 2 assistant_message = (%q, %v), want turn-2-from-q1", t2Reply, err)
	}
	if q := h.queryQueueContents(sess.ID); len(q) != 0 {
		t.Fatalf("final prompt_queue = %v, want empty", q)
	}
	if state := h.queryAttentionState(sess.ID); state != "idle" {
		t.Fatalf("final attention_state = %q, want idle", state)
	}
}

// Carbon P1-1: With CAS blobs enabled, a >20 KiB assistant_message spills to
// payload_blob_sha256 with bounded summary_text in SQLite, while live EventBus/WS,
// GET /api/v1/sessions/{id}, loadReplayHistory, and buildTurnRecordsFromEvents all
// hydrate the full >20 KiB text intact.
func TestCarbonP11LargeAssistantMessageFullHydrationAcrossAllPaths(t *testing.T) {
	t.Parallel()
	const tailMarker = "::CARBON_P1_1_OVER_20KIB_TAIL_INTACT::"
	largeProse := "BEGIN_CARBON_P1_1::" + strings.Repeat("0123456789abcdef", 1400) + tailMarker
	if len(largeProse) <= 20*1024 {
		t.Fatalf("fixture len = %d, want > 20 KiB", len(largeProse))
	}

	wsSubscribed := make(chan struct{}, 1)
	drv := &flexStubDriver{
		onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			return acp.SessionPromptResult{StopReason: "end_turn", Text: largeProse}, nil
		},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{
		driver: drv,
		onStreamSubscribed: func() {
			wsSubscribed <- struct{}{}
		},
	})
	sess := h.createSession("Carbon P1-1 >20KiB hydration", "act", false)

	sub := h.bus.Subscribe(64)
	defer sub.Close()
	wsConn := dialStreamWS(t, h.ts.URL, wsSubscribed)

	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
		"content":  "emit over 20 KiB prose",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", st, string(raw))
	}

	// (a) Live EventBus and WebSocket stream receive full >20 KiB text.
	busEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.TurnSeq == 1 && ev.Kind == "assistant_message"
	})
	if busEv.Summary != largeProse {
		t.Fatalf("live EventBus assistant_message len=%d, want exact %d bytes", len(busEv.Summary), len(largeProse))
	}
	wsFrame := readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
		return f.SessionID == sess.ID && f.TurnSeq == 1 && f.Kind == "assistant_message"
	})
	if wsFrame.Summary != largeProse {
		t.Fatalf("live WS assistant_message len=%d, want exact %d bytes", len(wsFrame.Summary), len(largeProse))
	}
	h.srv.bgWG.Wait()

	// Verify SQLite row spilled to CAS with bounded summary_text.
	var dbSummary string
	var blobSHA sql.NullString
	if err := h.store.Reader().QueryRowContext(context.Background(),
		`SELECT summary_text, payload_blob_sha256 FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`,
		sess.ID,
	).Scan(&dbSummary, &blobSHA); err != nil {
		t.Fatalf("query SQLite assistant_message: %v", err)
	}
	if len(dbSummary) > db.MaxEventSummaryBytes {
		t.Fatalf("SQLite summary_text len=%d exceeds MaxEventSummaryBytes (%d)", len(dbSummary), db.MaxEventSummaryBytes)
	}
	if dbSummary == largeProse {
		t.Fatal("expected SQLite summary_text to be bounded/truncated when spilling >20 KiB prose to CAS")
	}
	if !blobSHA.Valid || blobSHA.String == "" {
		t.Fatal("expected non-empty payload_blob_sha256 in SQLite")
	}

	// Verify publishEventsAfter also hydrates >20 KiB prose from CAS onto EventBus.
	subRepub := h.bus.Subscribe(64)
	defer subRepub.Close()
	h.srv.publishEventsAfter(context.Background(), sess.ID, 0)
	repubEv := waitBusEvent(t, subRepub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == sess.ID && ev.TurnSeq == 1 && ev.Kind == "assistant_message"
	})
	if repubEv.Summary != largeProse {
		t.Fatalf("publishEventsAfter assistant_message len=%d, want exact %d bytes", len(repubEv.Summary), len(largeProse))
	}

	// (b) REST GET /api/v1/sessions/{id} hydrates full >20 KiB text.
	st, raw = h.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /sessions/%s status=%d body=%s", sess.ID, st, string(raw))
	}
	var detail struct {
		Events []eventView `json:"events"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode GET session detail: %v", err)
	}
	foundREST := false
	for _, ev := range detail.Events {
		if ev.TurnSeq == 1 && ev.Kind == "assistant_message" {
			foundREST = true
			if ev.SummaryText != largeProse {
				t.Fatalf("REST GET /sessions/{id} assistant_message len=%d, want exact %d bytes", len(ev.SummaryText), len(largeProse))
			}
		}
	}
	if !foundREST {
		t.Fatal("REST GET /sessions/{id} missing assistant_message event")
	}

	// (c) loadReplayHistory hydrates full >20 KiB text.
	hist := h.srv.loadReplayHistory(context.Background(), sess.ID, 2)
	if len(hist) != 1 || hist[0].TurnSeq != 1 || hist[0].Assistant != largeProse {
		gotLen := 0
		if len(hist) > 0 {
			gotLen = len(hist[0].Assistant)
		}
		t.Fatalf("loadReplayHistory len=%d assistantLen=%d, want 1 turn with exact %d bytes", len(hist), gotLen, len(largeProse))
	}

	// (d) buildTurnRecordsFromEvents hydrates full >20 KiB text.
	turns, err := h.srv.buildTurnRecordsFromEvents(context.Background(), sess.ID, 1, true)
	if err != nil {
		t.Fatalf("buildTurnRecordsFromEvents: %v", err)
	}
	if len(turns) != 1 || turns[0].TurnSeq != 1 || turns[0].Assistant != largeProse {
		gotLen := 0
		if len(turns) > 0 {
			gotLen = len(turns[0].Assistant)
		}
		t.Fatalf("buildTurnRecordsFromEvents len=%d assistantLen=%d, want 1 turn with exact %d bytes", len(turns), gotLen, len(largeProse))
	}
}

// Carbon P1-2: POST /rewind on archived returns 409 session_archived;
// buildTurnRecordsFromEvents excludes Turn 0 "Session created";
// RewindBoth clears acp_session_ref, publishes session_updated on EventBus/WS,
// and injects <system-state-delta kind="replay"> ONCE on the next turn without
// persisting a raw XML timeline state_delta row.
func TestCarbonP12RewindBothSingleReplayNoTurn0Archived409AndSessionUpdated(t *testing.T) {
	t.Parallel()
	t.Run("ArchivedSessionRewindReturns409SessionArchived", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{initGitRepo: true})
		sess := h.createSession("Carbon P1-2 archived rewind", "act", false)
		projID := "demo-proj"

		preSnap, err := h.cpMgr.CapturePreTurn(context.Background(), ship.PreTurnRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath, TurnSeq: 1,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn: %v", err)
		}
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 before archive", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if err := os.WriteFile(filepath.Join(sess.WorktreePath, "app.txt"), []byte("v2-archived\n"), 0o600); err != nil {
			t.Fatalf("write app.txt: %v", err)
		}
		if _, err := h.cpMgr.CaptureCheckpoint(context.Background(), ship.CaptureCheckpointRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath,
			TurnSeq: 1, UserPromptRaw: "Turn 1 before archive", PreSnapshot: &preSnap, VerificationStatus: "passed",
		}); err != nil {
			t.Fatalf("CaptureCheckpoint: %v", err)
		}
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'archived' WHERE id = ?;`, sess.ID,
		); err != nil {
			t.Fatalf("mark archived: %v", err)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/rewind", map[string]any{
			"turn_seq": 1, "mode": "both",
		})
		if st != http.StatusConflict {
			t.Fatalf("POST /rewind on archived status=%d body=%s, want 409", st, string(raw))
		}
		var errBody apiErrorEnvelope
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode archived rewind err: %v", err)
		}
		if errBody.Error.Code != "session_archived" {
			t.Fatalf("archived rewind error code = %q, want session_archived", errBody.Error.Code)
		}
		gotFile, err := os.ReadFile(filepath.Join(sess.WorktreePath, "app.txt"))
		if err != nil {
			t.Fatalf("read app.txt: %v", err)
		}
		if string(gotFile) != "v2-archived\n" {
			t.Fatalf("archived rewind mutated app.txt to %q, want v2-archived\\n", string(gotFile))
		}
	})

	t.Run("RewindBothSingleReplayNoTurn0AndSessionUpdated", func(t *testing.T) {
		wsSubscribed := make(chan struct{}, 1)
		h := newDispatchHarness(t, dispatchHarnessOpts{
			initGitRepo:         true,
			supportsSessionLoad: true,
			onStreamSubscribed: func() {
				wsSubscribed <- struct{}{}
			},
		})
		sess := h.createSession("Carbon P1-2 rewind_both", "act", false)
		projID := "demo-proj"

		// Insert an explicit Turn 0 user_message "Session created" in addition to the default Turn 0 state_delta.
		if _, err := h.store.InsertEvent(context.Background(), db.EventRecord{
			SessionID: sess.ID, TurnSeq: 0, Layer: 1,
			Kind: "user_message", SummaryText: "Session created", CreatedAt: time.Now().Unix(),
		}); err != nil {
			t.Fatalf("insert turn 0 user_message: %v", err)
		}

		// Turn 1: app.txt v1 -> v2.
		pre1, err := h.cpMgr.CapturePreTurn(context.Background(), ship.PreTurnRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath, TurnSeq: 1,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn 1: %v", err)
		}
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "TURN_1_KEEP_MARKER", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()
		if err := os.WriteFile(filepath.Join(sess.WorktreePath, "app.txt"), []byte("v2-keep\n"), 0o600); err != nil {
			t.Fatalf("write app.txt v2: %v", err)
		}
		if _, err := h.cpMgr.CaptureCheckpoint(context.Background(), ship.CaptureCheckpointRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath,
			TurnSeq: 1, UserPromptRaw: "TURN_1_KEEP_MARKER", PreSnapshot: &pre1, VerificationStatus: "passed",
		}); err != nil {
			t.Fatalf("CaptureCheckpoint 1: %v", err)
		}

		// Turn 2: app.txt v2 -> v3 (will be rewound).
		pre2, err := h.cpMgr.CapturePreTurn(context.Background(), ship.PreTurnRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath, TurnSeq: 2,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn 2: %v", err)
		}
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "TURN_2_DISCARD_MARKER", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()
		if err := os.WriteFile(filepath.Join(sess.WorktreePath, "app.txt"), []byte("v3-discard\n"), 0o600); err != nil {
			t.Fatalf("write app.txt v3: %v", err)
		}
		if _, err := h.cpMgr.CaptureCheckpoint(context.Background(), ship.CaptureCheckpointRequest{
			SessionID: sess.ID, PrimaryProjectID: &projID, WorktreePath: sess.WorktreePath,
			TurnSeq: 2, UserPromptRaw: "TURN_2_DISCARD_MARKER", PreSnapshot: &pre2, VerificationStatus: "passed",
		}); err != nil {
			t.Fatalf("CaptureCheckpoint 2: %v", err)
		}

		// Verify buildTurnRecordsFromEvents excludes Turn 0 "Session created".
		builtTurns, err := h.srv.buildTurnRecordsFromEvents(context.Background(), sess.ID, 2, true)
		if err != nil {
			t.Fatalf("buildTurnRecordsFromEvents: %v", err)
		}
		if len(builtTurns) != 2 || builtTurns[0].TurnSeq != 1 || builtTurns[1].TurnSeq != 2 {
			t.Fatalf("buildTurnRecordsFromEvents = %+v, want turns [1, 2]", builtTurns)
		}
		for _, tr := range builtTurns {
			if tr.TurnSeq <= 0 || strings.Contains(tr.UserPrompt, "Session created") || strings.Contains(tr.Assistant, "Session created") {
				t.Fatalf("Turn 0 leaked into buildTurnRecordsFromEvents: %+v", tr)
			}
		}

		var acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs before rewind: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" {
			t.Fatalf("expected non-empty acp_session_ref before rewind, got %v", acpRef)
		}

		sub := h.bus.Subscribe(64)
		defer sub.Close()
		wsConn := dialStreamWS(t, h.ts.URL, wsSubscribed)

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/rewind", map[string]any{
			"turn_seq": 2, "mode": "both",
		})
		if st != http.StatusOK {
			t.Fatalf("POST /rewind both status=%d body=%s", st, string(raw))
		}

		updEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "session_updated"
		})
		var updPayload struct {
			Reason  string `json:"reason"`
			TurnSeq int    `json:"turn_seq"`
			Upto    int    `json:"upto"`
		}
		if err := json.Unmarshal([]byte(updEv.Payload), &updPayload); err != nil {
			t.Fatalf("decode session_updated payload %q: %v", updEv.Payload, err)
		}
		if updPayload.Reason != "rewind_both" || updPayload.TurnSeq != 2 || updPayload.Upto != 1 {
			t.Fatalf("session_updated payload = %+v, want {rewind_both, 2, 1}", updPayload)
		}
		readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
			return f.SessionID == sess.ID && f.Kind == "session_updated"
		})

		var turnCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256, turn_count FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA, &turnCount); err != nil {
			t.Fatalf("query refs after rewind_both: %v", err)
		}
		if acpRef.Valid || prefixSHA.Valid || turnCount != 1 {
			t.Fatalf("after rewind_both got acpRef=%v prefixSHA=%v turnCount=%d, want NULL/NULL/1", acpRef, prefixSHA, turnCount)
		}
		gotFile, err := os.ReadFile(filepath.Join(sess.WorktreePath, "app.txt"))
		if err != nil {
			t.Fatalf("read restored app.txt: %v", err)
		}
		if string(gotFile) != "v2-keep\n" {
			t.Fatalf("restored app.txt = %q, want v2-keep\\n", string(gotFile))
		}

		var rawXMLCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text LIKE '%<system-state-delta%';`,
			sess.ID,
		).Scan(&rawXMLCount); err != nil {
			t.Fatalf("count raw xml state_delta: %v", err)
		}
		if rawXMLCount != 0 {
			t.Fatalf("found %d raw XML state_delta rows in timeline, want 0", rawXMLCount)
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "POST_REWIND_NEXT_TURN", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("post-rewind send status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if loads := h.drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls after RewindBoth cleared acp_session_ref; got %v", loads)
		}
		prompts := h.drv.snapshotPrompts()
		if len(prompts) != 3 {
			t.Fatalf("prompt count = %d, want 3", len(prompts))
		}
		nextPrompt := prompts[2].Blocks[0].Text
		if got := strings.Count(nextPrompt, `<system-state-delta kind="replay">`); got != 1 {
			t.Fatalf("replay block count in post-rewind prompt = %d, want 1:\n%s", got, nextPrompt)
		}
		if !strings.Contains(nextPrompt, "TURN_1_KEEP_MARKER") {
			t.Fatalf("post-rewind prompt missing kept Turn 1 context:\n%s", nextPrompt)
		}
		if strings.Contains(nextPrompt, "TURN_2_DISCARD_MARKER") || strings.Contains(nextPrompt, "Session created") {
			t.Fatalf("post-rewind prompt leaked discarded Turn 2 or Turn 0:\n%s", nextPrompt)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text LIKE '%<system-state-delta%';`,
			sess.ID,
		).Scan(&rawXMLCount); err != nil {
			t.Fatalf("re-count raw xml state_delta: %v", err)
		}
		if rawXMLCount != 0 {
			t.Fatalf("found %d raw XML state_delta rows after next turn, want 0", rawXMLCount)
		}
	})
}

// Carbon P1-3: handleHandoffReply blocked/archived guards (without consuming pending cards)
// while preserving already_consumed precedence on blocked sessions; non-probe reply while
// running enqueues cleanly without a duplicate handoff_reply event on the running turn;
// quota exhaustion commits attention_state='errored' BEFORE publishing the error event.
func TestCarbonP13HandoffReplyGuardsBusyQueueAndQuotaOrdering(t *testing.T) {
	t.Parallel()
	t.Run("BlockedArchivedGuardsAndAlreadyConsumedPrecedence", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		blockedSess := h.createSession("Carbon P1-3 blocked", "act", false)
		archivedSess := h.createSession("Carbon P1-3 archived", "act", false)
		nowUnix := time.Now().Unix()

		seedCarbonHandoffCard(t, h.store, blockedSess.ID, "card-blocked-pending", "pending", nowUnix)
		seedCarbonHandoffCard(t, h.store, blockedSess.ID, "card-blocked-answered", "answered", nowUnix)
		seedCarbonHandoffCard(t, h.store, archivedSess.ID, "card-archived-pending", "pending", nowUnix)

		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'blocked' WHERE id = ?;`, blockedSess.ID,
		); err != nil {
			t.Fatalf("set blocked: %v", err)
		}
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'archived' WHERE id = ?;`, archivedSess.ID,
		); err != nil {
			t.Fatalf("set archived: %v", err)
		}

		queryCardStatus := func(cardID string) string {
			t.Helper()
			var st string
			if err := h.store.Reader().QueryRowContext(context.Background(),
				`SELECT status FROM handoff_cards WHERE id = ?;`, cardID,
			).Scan(&st); err != nil {
				t.Fatalf("query card %s status: %v", cardID, err)
			}
			return st
		}

		// 1. Pending card on 'blocked' -> 409 session_locked, card remains pending.
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+blockedSess.ID+"/handoff-reply", map[string]any{
			"card_id": "card-blocked-pending", "reply_id": "ok",
		})
		if st != http.StatusConflict {
			t.Fatalf("blocked pending reply status=%d body=%s, want 409", st, string(raw))
		}
		var errBody apiErrorEnvelope
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode blocked reply err: %v", err)
		}
		if errBody.Error.Code != "session_locked" {
			t.Fatalf("blocked pending reply code = %q, want session_locked", errBody.Error.Code)
		}
		if cs := queryCardStatus("card-blocked-pending"); cs != "pending" {
			t.Fatalf("blocked card status = %q, want pending", cs)
		}

		// 2. Pending card on 'archived' -> 409 session_archived, card remains pending.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+archivedSess.ID+"/handoff-reply", map[string]any{
			"card_id": "card-archived-pending", "reply_id": "ok",
		})
		if st != http.StatusConflict {
			t.Fatalf("archived pending reply status=%d body=%s, want 409", st, string(raw))
		}
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode archived reply err: %v", err)
		}
		if errBody.Error.Code != "session_archived" {
			t.Fatalf("archived pending reply code = %q, want session_archived", errBody.Error.Code)
		}
		if cs := queryCardStatus("card-archived-pending"); cs != "pending" {
			t.Fatalf("archived card status = %q, want pending", cs)
		}

		// 3. Already-consumed card on 'blocked' still returns 409 already_consumed.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+blockedSess.ID+"/handoff-reply", map[string]any{
			"card_id": "card-blocked-answered", "reply_id": "ok",
		})
		if st != http.StatusConflict {
			t.Fatalf("blocked answered reply status=%d body=%s, want 409", st, string(raw))
		}
		if err := json.Unmarshal(raw, &errBody); err != nil {
			t.Fatalf("decode already_consumed err: %v", err)
		}
		if errBody.Error.Code != "already_consumed" {
			t.Fatalf("blocked answered reply code = %q, want already_consumed", errBody.Error.Code)
		}

		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver promptCount = %d, want 0", got)
		}
		if state := h.queryAttentionState(blockedSess.ID); state != "blocked" {
			t.Fatalf("blocked session state mutated to %q", state)
		}
		if state := h.queryAttentionState(archivedSess.ID); state != "archived" {
			t.Fatalf("archived session state mutated to %q", state)
		}
	})

	t.Run("NonProbeReplyWhileRunningEnqueuesWithoutDuplicateEvent", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("reply-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("Carbon P1-3 busy handoff reply", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 in-flight", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered Prompt")
		}

		seedCarbonHandoffCard(t, h.store, sess.ID, "card-busy-running", "pending", time.Now().Unix())
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff-reply", map[string]any{
			"card_id": "card-busy-running", "free_text": "BUSY_HANDOFF_QUEUED_ONCE",
		})
		if st != http.StatusOK {
			t.Fatalf("busy handoff-reply status=%d body=%s", st, string(raw))
		}
		var replyResp struct {
			Status     string `json:"status"`
			Dispatched bool   `json:"dispatched"`
			Delivery   string `json:"delivery"`
			QueueID    string `json:"queue_id"`
		}
		if err := json.Unmarshal(raw, &replyResp); err != nil {
			t.Fatalf("decode busy handoff-reply resp: %v", err)
		}
		if replyResp.Status != "answered" || !replyResp.Dispatched || replyResp.Delivery != "queue" || replyResp.QueueID == "" {
			t.Fatalf("unexpected busy handoff-reply resp: %+v", replyResp)
		}

		var handoffEvCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'handoff_reply';`, sess.ID,
		).Scan(&handoffEvCount); err != nil {
			t.Fatalf("count handoff_reply events: %v", err)
		}
		if handoffEvCount != 0 {
			t.Fatalf("handoff_reply event count while running = %d, want 0", handoffEvCount)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "BUSY_HANDOFF_QUEUED_ONCE" {
			t.Fatalf("prompt_queue = %v, want [BUSY_HANDOFF_QUEUED_ONCE]", q)
		}

		close(turn1Release)
		h.srv.bgWG.Wait()

		prompts := drv.snapshotPrompts()
		if len(prompts) != 2 {
			t.Fatalf("prompt count = %d, want 2", len(prompts))
		}
		if !strings.Contains(prompts[1].Blocks[0].Text, "BUSY_HANDOFF_QUEUED_ONCE") {
			t.Fatalf("Turn 2 prompt missing queued handoff reply:\n%s", prompts[1].Blocks[0].Text)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'handoff_reply';`, sess.ID,
		).Scan(&handoffEvCount); err != nil {
			t.Fatalf("re-count handoff_reply events: %v", err)
		}
		if handoffEvCount != 0 {
			t.Fatalf("final handoff_reply event count = %d, want 0", handoffEvCount)
		}
		var t2Summary string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'user_message';`, sess.ID,
		).Scan(&t2Summary); err != nil || t2Summary != "BUSY_HANDOFF_QUEUED_ONCE" {
			t.Fatalf("Turn 2 user_message = (%q, %v), want BUSY_HANDOFF_QUEUED_ONCE", t2Summary, err)
		}
	})

	t.Run("QuotaExhaustionCommitsErroredBeforePublishingErrorEvent", func(t *testing.T) {
		wsSubscribed := make(chan struct{}, 1)
		qg := &hookQuotaGuard{
			onCheck: func(_ context.Context, _, _ string, _ int32) (quota.Status, error) {
				return quota.Status{Allowed: false}, errors.New("handoff quota exhausted")
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			quota: qg,
			onStreamSubscribed: func() {
				wsSubscribed <- struct{}{}
			},
		})
		sess := h.createSession("Carbon P1-3 quota B5 ordering", "act", false)
		seedCarbonHandoffCard(t, h.store, sess.ID, "card-quota-b5", "pending", time.Now().Unix())
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'handoff' WHERE id = ?;`, sess.ID,
		); err != nil {
			t.Fatalf("set handoff state: %v", err)
		}

		sub := h.bus.Subscribe(64)
		defer sub.Close()
		wsConn := dialStreamWS(t, h.ts.URL, wsSubscribed)

		type httpRes struct {
			status int
			body   []byte
			err    error
		}
		respCh := make(chan httpRes, 1)
		reqBody, err := json.Marshal(map[string]any{
			"card_id": "card-quota-b5", "reply_id": "ok",
		})
		if err != nil {
			t.Fatalf("marshal quota handoff-reply: %v", err)
		}
		go func() {
			req, rerr := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/sessions/"+sess.ID+"/handoff-reply", bytes.NewReader(reqBody))
			if rerr != nil {
				respCh <- httpRes{err: rerr}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, derr := h.ts.Client().Do(req)
			if derr != nil {
				respCh <- httpRes{err: derr}
				return
			}
			raw, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			respCh <- httpRes{status: resp.StatusCode, body: raw, err: errors.Join(readErr, closeErr)}
		}()

		// B5 ordering: SQLite attention_state MUST already be 'errored' when EventBus/WS receives the error event.
		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "error"
		})
		if state := h.queryAttentionState(sess.ID); state != "errored" {
			t.Fatalf("SQLite attention_state when EventBus received error = %q, want errored", state)
		}
		readWSFrameMatching(t, wsConn, 5*time.Second, func(f streamEventFrame) bool {
			return f.SessionID == sess.ID && f.Kind == "error"
		})
		if state := h.queryAttentionState(sess.ID); state != "errored" {
			t.Fatalf("SQLite attention_state when WS received error = %q, want errored", state)
		}

		select {
		case res := <-respCh:
			if res.err != nil {
				t.Fatalf("POST /handoff-reply error: %v", res.err)
			}
			if res.status != http.StatusOK {
				t.Fatalf("POST /handoff-reply status=%d body=%s, want 200", res.status, string(res.body))
			}
			var parsed struct {
				Dispatched    bool   `json:"dispatched"`
				DispatchError string `json:"dispatch_error"`
			}
			if jerr := json.Unmarshal(res.body, &parsed); jerr != nil {
				t.Fatalf("decode quota reply resp: %v", jerr)
			}
			if parsed.Dispatched || !strings.Contains(parsed.DispatchError, "handoff quota exhausted") {
				t.Fatalf("unexpected quota reply resp: %+v", parsed)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for POST /handoff-reply response")
		}
		if got := h.drv.promptCount(); got != 0 {
			t.Fatalf("driver promptCount on quota failure = %d, want 0", got)
		}
	})
}

// Carbon P1-4: Dirty acp_session_ref is cleared on turn error (markSessionErrored),
// external cancel (dispatchTurnAsync B4 defer + state_delta), and post-snapshot
// Stop All follow-up sweep, preventing RegisterSession from resurrecting a dead
// provider session via LoadSession on the next turn.
func TestCarbonP14DirtyACPRefClearedOnErrorExternalCancelAndPostSnapshotStopAll(t *testing.T) {
	t.Parallel()
	t.Run("FailedTurnClearsACPRefAndPreventsDeadSessionLoad", func(t *testing.T) {
		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 2 {
					return acp.SessionPromptResult{}, errors.New("fatal provider rejection mid-turn")
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			supportsSessionLoad: true,
		})
		sess := h.createSession("Carbon P1-4 error clears ref", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 healthy", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		var acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after Turn 1: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" || !prefixSHA.Valid || prefixSHA.String == "" {
			t.Fatalf("expected non-empty refs after Turn 1, got ref=%v sha=%v", acpRef, prefixSHA)
		}
		firstRef := acpRef.String

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 2 triggers provider failure", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if state := h.queryAttentionState(sess.ID); state != "errored" {
			t.Fatalf("attention_state after Turn 2 failure = %q, want errored", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after Turn 2 failure: %v", err)
		}
		if acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("markSessionErrored must clear acp_session_ref & frozen_prefix_sha256, got ref=%v sha=%v", acpRef, prefixSHA)
		}

		// Turn 3 must create a fresh provider session and NEVER call LoadSession on the dead ref.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 3 recovers cleanly", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 3 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls after failed turn cleared acp_session_ref, got %v", loads)
		}
		prompts := drv.snapshotPrompts()
		if len(prompts) != 3 {
			t.Fatalf("prompt count = %d, want 3", len(prompts))
		}
		if prompts[2].ACPSessionID == firstRef {
			t.Fatalf("Turn 3 resurrected dead provider session %q", firstRef)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
	})

	t.Run("ExternalCancelB4DeferClearsACPRefAndEmitsStateDelta", func(t *testing.T) {
		turn2Entered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 2 {
					close(turn2Entered)
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			supportsSessionLoad: true,
		})
		sess := h.createSession("Carbon P1-4 external cancel clears ref", "act", false)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 establishes ref", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		var acpRef, prefixSHA sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after Turn 1: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" {
			t.Fatalf("expected non-empty acp_session_ref after Turn 1, got %v", acpRef)
		}
		firstRef := acpRef.String

		sub := h.bus.Subscribe(64)
		defer sub.Close()

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 2 canceled externally", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 2 never entered Prompt")
		}

		// Trigger unexpected cancel outside handleStopSession to exercise dispatchTurnAsync B4 defer.
		if err := h.mgr.StopSession(context.Background(), sess.ID); err != nil {
			t.Fatalf("mgr.StopSession: %v", err)
		}
		h.srv.bgWG.Wait()

		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.TurnSeq == 2 && ev.Kind == "state_delta" && ev.Summary == "Turn canceled; prompt_queue preserved."
		})
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state after B4 defer = %q, want idle", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after B4 defer: %v", err)
		}
		if acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("B4 defer must clear acp_session_ref & frozen_prefix_sha256, got ref=%v sha=%v", acpRef, prefixSHA)
		}

		// Turn 3 must not resurrect the canceled provider session via LoadSession.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 3 fresh after B4 defer", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 3 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls after B4 defer cleared acp_session_ref, got %v", loads)
		}
		prompts := drv.snapshotPrompts()
		if len(prompts) != 3 {
			t.Fatalf("prompt count = %d, want 3", len(prompts))
		}
		if prompts[2].ACPSessionID == firstRef {
			t.Fatalf("Turn 3 resurrected canceled provider session %q", firstRef)
		}
	})

	t.Run("PostSnapshotStopAllFollowUpSweepClearsACPRef", func(t *testing.T) {
		s1Entered := make(chan struct{})
		s1Canceling := make(chan struct{})
		releaseS1Exit := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if len(blocks) > 0 && strings.Contains(blocks[0].Text, "S1_BLOCKING_FOR_POST_SNAPSHOT") {
					close(s1Entered)
					<-ctx.Done()
					close(s1Canceling)
					<-releaseS1Exit
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("ok-%d", callNum)}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			supportsSessionLoad: true,
		})
		s1 := h.createSession("Carbon P1-4 stop-all s1", "act", false)
		s2 := h.createSession("Carbon P1-4 stop-all s2 post-snapshot", "act", false)

		// Establish a persisted acp_session_ref on s2 while s2 is idle before Stop All starts.
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+s2.ID+"/messages", map[string]any{
			"content": "s2 initial turn", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("s2 Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		var s2Ref, s2Prefix sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, s2.ID,
		).Scan(&s2Ref, &s2Prefix); err != nil {
			t.Fatalf("query s2 refs: %v", err)
		}
		if !s2Ref.Valid || s2Ref.String == "" {
			t.Fatalf("expected non-empty s2 acp_session_ref, got %v", s2Ref)
		}
		s2InitialRef := s2Ref.String

		// Start s1 so only s1 is captured by Stop All's initial active-session snapshot.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+s1.ID+"/messages", map[string]any{
			"content": "S1_BLOCKING_FOR_POST_SNAPSHOT", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("s1 Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-s1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("s1 never entered Prompt")
		}

		sub := h.bus.Subscribe(128)
		defer sub.Close()

		st, raw = h.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"arm": true})
		if st != http.StatusAccepted {
			t.Fatalf("stop-all arm status=%d body=%s", st, string(raw))
		}
		var armResp struct {
			ConfirmToken  string `json:"confirm_token"`
			ActiveWorkers int    `json:"active_workers"`
		}
		if err := json.Unmarshal(raw, &armResp); err != nil {
			t.Fatalf("decode armResp: %v", err)
		}
		if armResp.ConfirmToken == "" {
			t.Fatal("empty confirm_token from stop-all arm")
		}

		type httpRes struct {
			status int
			body   []byte
			err    error
		}
		stopAllCh := make(chan httpRes, 1)
		confirmBody, err := json.Marshal(map[string]any{"confirm_token": armResp.ConfirmToken})
		if err != nil {
			t.Fatalf("marshal stop-all confirm: %v", err)
		}
		go func() {
			req, rerr := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/workers/stop-all", bytes.NewReader(confirmBody))
			if rerr != nil {
				stopAllCh <- httpRes{err: rerr}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, derr := h.ts.Client().Do(req)
			if derr != nil {
				stopAllCh <- httpRes{err: derr}
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()
			stopAllCh <- httpRes{status: resp.StatusCode, body: body, err: errors.Join(readErr, closeErr)}
		}()

		// Wait until Stop All has already taken its initial snapshot and is stopping s1.
		select {
		case <-s1Canceling:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop All never canceled s1")
		}

		// Transition s2 into waiting_exec AFTER the initial snapshot so only the follow-up sweep catches it.
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'lease-post-snap' WHERE id = ?;`,
			s2.ID,
		); err != nil {
			t.Fatalf("mark s2 waiting_exec post-snapshot: %v", err)
		}
		close(releaseS1Exit)

		select {
		case res := <-stopAllCh:
			if res.err != nil {
				t.Fatalf("POST /workers/stop-all confirm error: %v", res.err)
			}
			if res.status != http.StatusOK {
				t.Fatalf("POST /workers/stop-all confirm status=%d body=%s, want 200", res.status, string(res.body))
			}
			var confirmResp struct {
				Stopped        bool `json:"stopped"`
				StoppedWorkers int  `json:"stopped_workers"`
			}
			if jerr := json.Unmarshal(res.body, &confirmResp); jerr != nil {
				t.Fatalf("decode confirmResp: %v", jerr)
			}
			if !confirmResp.Stopped || confirmResp.StoppedWorkers < 2 {
				t.Fatalf("confirmResp = %+v, want stopped=true stopped_workers>=2", confirmResp)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Stop All confirm")
		}
		h.srv.bgWG.Wait()

		seenBus := map[string]bool{}
		for len(seenBus) < 2 {
			ev := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
				return ev.Kind == "state_delta" && ev.Summary == "Session stopped by Stop All; prompt_queue preserved."
			})
			seenBus[ev.SessionID] = true
		}
		if !seenBus[s1.ID] || !seenBus[s2.ID] {
			t.Fatalf("Stop All state_delta sessions = %v, want both %s and %s", seenBus, s1.ID, s2.ID)
		}

		var s2Lease sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, s2.ID,
		).Scan(&s2Lease, &s2Ref, &s2Prefix); err != nil {
			t.Fatalf("query s2 refs after post-snapshot Stop All: %v", err)
		}
		if s2Lease.Valid || s2Ref.Valid || s2Prefix.Valid {
			t.Fatalf("post-snapshot Stop All must clear s2 lease/acpRef/prefixSHA, got lease=%v ref=%v sha=%v", s2Lease, s2Ref, s2Prefix)
		}
		if state := h.queryAttentionState(s2.ID); state != "idle" {
			t.Fatalf("s2 attention_state after Stop All = %q, want idle", state)
		}

		// Subsequent turn on s2 must NOT resurrect s2InitialRef via LoadSession.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+s2.ID+"/messages", map[string]any{
			"content": "s2 turn after post-snapshot stop-all", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("s2 Turn 2 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls on s2 after post-snapshot Stop All, got %v", loads)
		}
		prompts := drv.snapshotPrompts()
		if prompts[len(prompts)-1].ACPSessionID == s2InitialRef {
			t.Fatalf("s2 Turn 2 resurrected dead provider session %q", s2InitialRef)
		}
	})
}

type hookNowClock struct {
	*config.FakeClock
	onNow func()
}

func (c *hookNowClock) Now() time.Time {
	if c.onNow != nil {
		c.onNow()
	}
	return c.FakeClock.Now()
}

// Remaining P1-1:
// (a) An in-flight turn failing while the session is in 'waiting_exec' transitions SQLite to
// 'errored' BEFORE publishing the "error" event on EventBus, clears acp_session_ref and
// frozen_prefix_sha256, and subsequent detached job completion preserves 'errored' without
// draining prompt_queue.
// (b) An external cancel (dispatchTurnAsync B4 defer) while 'waiting_exec' clears
// acp_session_ref and frozen_prefix_sha256 while keeping 'waiting_exec' for the still-running
// detached job.
func TestRemainingP11WaitingExecTurnFailureAndExternalCancel(t *testing.T) {
	t.Parallel()
	t.Run("InFlightTurnFailureDuringWaitingExecTransitionsErroredBeforeBusAndPreservesQueue", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_500, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn2Entered := make(chan struct{})
		turn2FailRelease := make(chan struct{})
		var releaseTurn2Once sync.Once
		releaseTurn2 := func() { releaseTurn2Once.Do(func() { close(turn2FailRelease) }) }
		defer releaseTurn2()

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-ok"}, nil
				case 2:
					close(turn2Entered)
					<-turn2FailRelease
					return acp.SessionPromptResult{}, errors.New("provider failure during waiting_exec")
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			clock:               fakeClock,
			supportsSessionLoad: true,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Remaining P1-1a waiting_exec turn error", "act", false)

		// Turn 1 establishes persisted acp_session_ref and frozen_prefix_sha256.
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 establish refs", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		var acpRef, prefixSHA, leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after Turn 1: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" || !prefixSHA.Valid || prefixSHA.String == "" {
			t.Fatalf("expected non-NULL acp_session_ref & frozen_prefix_sha256 after Turn 1, got ref=%v sha=%v", acpRef, prefixSHA)
		}

		sub := h.bus.Subscribe(64)
		defer sub.Close()

		// Start Turn 2 and wait until it is actively inside driver.Prompt.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 2 fails while waiting_exec", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 2 never entered driver.Prompt")
		}

		// Detach a LocalExecutor job while Turn 2 is in-flight -> session transitions to waiting_exec.
		fifoPath := filepath.Join(h.baseDir, "p11a-gate.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		type submitRes struct {
			out gate.ExecOutcome
			err error
		}
		submitCh := make(chan submitRes, 1)
		go func() {
			out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
				SessionID: sess.ID, WorktreePath: h.repoDir, LockClass: "light",
				Cmd: "cat " + fifoPath, Argv: []string{"cat", fifoPath},
			})
			submitCh <- submitRes{out: out, err: serr}
		}()
		select {
		case <-syncArmedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sync timer arm")
		}
		fakeClock.Advance(6 * time.Second)
		select {
		case <-detachedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for job detach")
		}
		select {
		case sr := <-submitCh:
			if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
				t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitOrRun did not return on detach")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
		}

		// Queue Q1 while waiting_exec; it must NOT be drained after Turn 2 errors.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Q1_PRESERVED_ON_WAITING_EXEC_ERROR", "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "Q1_PRESERVED_ON_WAITING_EXEC_ERROR" {
			t.Fatalf("prompt_queue = %v, want [Q1_PRESERVED_ON_WAITING_EXEC_ERROR]", q)
		}

		// Fail Turn 2 while session is in waiting_exec.
		releaseTurn2()
		errEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.TurnSeq == 2 && ev.Kind == "error"
		})
		if !strings.Contains(errEv.Summary, "provider failure during waiting_exec") {
			t.Fatalf("error event summary = %q, want provider failure during waiting_exec", errEv.Summary)
		}

		// B5 ordering: SQLite MUST already be 'errored' with cleared refs when EventBus emits "error".
		if state := h.queryAttentionState(sess.ID); state != "errored" {
			t.Fatalf("SQLite attention_state when EventBus emitted error = %q, want errored", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs on error event: %v", err)
		}
		if acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("expected NULL acp_session_ref & frozen_prefix_sha256 on waiting_exec turn error, got ref=%v sha=%v", acpRef, prefixSHA)
		}
		h.srv.bgWG.Wait()

		// Complete the detached LocalExecutor job; it must preserve 'errored' and NOT drain prompt_queue.
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}
		h.srv.bgWG.Wait()

		if state := h.queryAttentionState(sess.ID); state != "errored" {
			t.Fatalf("attention_state after detached job completed = %q, want errored", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query final refs: %v", err)
		}
		if leaseID.Valid || acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("expected NULL lease/acpRef/prefixSHA after detached completion on errored session, got lease=%v ref=%v sha=%v", leaseID, acpRef, prefixSHA)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "Q1_PRESERVED_ON_WAITING_EXEC_ERROR" {
			t.Fatalf("prompt_queue after detached completion = %v, want [Q1_PRESERVED_ON_WAITING_EXEC_ERROR]", q)
		}
		if got := drv.promptCount(); got != 2 {
			t.Fatalf("driver promptCount = %d, want 2 (no rogue drain turn)", got)
		}
		var bgDoneEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if bgDoneEvs != 0 {
			t.Fatalf("expected 0 'Background execution completed.' events on errored session, got %d", bgDoneEvs)
		}
	})

	t.Run("ExternalCancelB4DeferWhileWaitingExecClearsACPRefsAndKeepsWaitingExec", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_600, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn2Entered := make(chan struct{})

		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-ok"}, nil
				case 2:
					close(turn2Entered)
					<-ctx.Done()
					return acp.SessionPromptResult{}, ctx.Err()
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("turn-%d-fresh", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			clock:               fakeClock,
			supportsSessionLoad: true,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Remaining P1-1b external cancel waiting_exec", "act", false)

		// Turn 1 establishes persisted acp_session_ref and frozen_prefix_sha256.
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 establish refs", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		var acpRef, prefixSHA, leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after Turn 1: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" || !prefixSHA.Valid || prefixSHA.String == "" {
			t.Fatalf("expected non-NULL refs after Turn 1, got ref=%v sha=%v", acpRef, prefixSHA)
		}
		firstRef := acpRef.String

		// Start Turn 2 and detach a LocalExecutor job while Turn 2 is in-flight.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 2 canceled externally while waiting_exec", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 2 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 2 never entered driver.Prompt")
		}

		fifoPath := filepath.Join(h.baseDir, "p11b-gate.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		type submitRes struct {
			out gate.ExecOutcome
			err error
		}
		submitCh := make(chan submitRes, 1)
		go func() {
			out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
				SessionID: sess.ID, WorktreePath: h.repoDir, LockClass: "light",
				Cmd: "cat " + fifoPath, Argv: []string{"cat", fifoPath},
			})
			submitCh <- submitRes{out: out, err: serr}
		}()
		select {
		case <-syncArmedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sync timer arm")
		}
		fakeClock.Advance(6 * time.Second)
		select {
		case <-detachedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for job detach")
		}
		select {
		case sr := <-submitCh:
			if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
				t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SubmitOrRun did not return on detach")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
		}

		// Trigger external cancel outside handleStopSession (WorkerManager.StopSession does not
		// mutate SQLite; only dispatchTurnAsync's B4 defer clears acp_session_ref & frozen_prefix_sha256).
		if err := h.mgr.StopSession(context.Background(), sess.ID); err != nil {
			t.Fatalf("mgr.StopSession: %v", err)
		}
		h.srv.bgWG.Wait()

		// While the detached job is still running, attention_state MUST remain 'waiting_exec'
		// with execution_lease_id preserved, while acp_session_ref & frozen_prefix_sha256 are NULL.
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after external cancel while waiting_exec = %q, want waiting_exec", state)
		}
		if h.srv.hasActiveDispatch(sess.ID) {
			t.Fatal("expected activeDispatches[sid] == nil after Turn 2 exited")
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after external cancel: %v", err)
		}
		if !leaseID.Valid || leaseID.String == "" {
			t.Fatalf("execution_lease_id = %v, want non-NULL while detached job is still running", leaseID)
		}
		if acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("B4 defer while waiting_exec must clear acp_session_ref & frozen_prefix_sha256, got ref=%v sha=%v", acpRef, prefixSHA)
		}
		var cancelEvs, errEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Turn canceled; prompt_queue preserved.';`,
			sess.ID,
		).Scan(&cancelEvs); err != nil {
			t.Fatalf("count cancel state_delta events: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'error';`,
			sess.ID,
		).Scan(&errEvs); err != nil {
			t.Fatalf("count error events: %v", err)
		}
		if cancelEvs != 0 || errEvs != 0 {
			t.Fatalf("unexpected events during waiting_exec external cancel: cancelEvs=%d errEvs=%d, want 0/0", cancelEvs, errEvs)
		}

		// Finish the still-running detached job; session transitions waiting_exec -> idle cleanly.
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}
		h.srv.bgWG.Wait()

		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("attention_state after detached job completed = %q, want idle", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs after detached completion: %v", err)
		}
		if leaseID.Valid || acpRef.Valid || prefixSHA.Valid {
			t.Fatalf("expected NULL lease/acpRef/prefixSHA after detached completion, got lease=%v ref=%v sha=%v", leaseID, acpRef, prefixSHA)
		}

		// Next turn must start a fresh provider session without calling LoadSession on firstRef.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 3 fresh after waiting_exec cancel", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 3 status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls after B4 waiting_exec ref wipe, got %v", loads)
		}
		prompts := drv.snapshotPrompts()
		if len(prompts) != 3 {
			t.Fatalf("prompt count = %d, want 3", len(prompts))
		}
		if prompts[2].ACPSessionID == firstRef {
			t.Fatalf("Turn 3 resurrected canceled provider session %q", firstRef)
		}
	})
}

func detachLocalExecFIFO(
	t *testing.T,
	h *dispatchHarness,
	localExec *gate.LocalExecutor,
	fakeClock *config.FakeClock,
	syncArmedCh, detachedCh <-chan string,
	sessID, fifoName string,
) string {
	t.Helper()
	fifoPath := filepath.Join(h.baseDir, fifoName)
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifoName, err)
	}
	type submitRes struct {
		out gate.ExecOutcome
		err error
	}
	submitCh := make(chan submitRes, 1)
	go func() {
		out, serr := localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
			SessionID: sessID, WorktreePath: h.repoDir, LockClass: "light",
			Cmd: "cat " + fifoPath, Argv: []string{"cat", fifoPath},
		})
		submitCh <- submitRes{out: out, err: serr}
	}()
	select {
	case <-syncArmedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sync timer arm")
	}
	fakeClock.Advance(6 * time.Second)
	select {
	case <-detachedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for job detach")
	}
	select {
	case sr := <-submitCh:
		if sr.err != nil || sr.out.Status != gate.ExecStatusDetachedRunning {
			t.Fatalf("SubmitOrRun = (%+v, %v), want detached_running", sr.out, sr.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SubmitOrRun did not return on detach")
	}
	if state := h.queryAttentionState(sessID); state != "waiting_exec" {
		t.Fatalf("attention_state after detach = %q, want waiting_exec", state)
	}
	return fifoPath
}

// Remaining P1-2:
// (a) Simulated Dekker TOCTOU where isTurnActive returns true before dispatchTurnAsync exits
// and false right after the waiting_exec -> running SQL UPDATE: LocalExecutor detects
// !isTurnActive, transitions running -> idle, fires onWaitingExecCleared, and drains
// prompt_queue without ever wedging in 'running'.
// (b) Normal turn completion when waiting_exec restores 'running' before dispatchTurnAsync's
// post-finishActiveDispatch defer transitions running -> idle and drains prompt_queue WITHOUT
// emitting a B4 "Turn canceled" state_delta or wiping acp_session_ref / frozen_prefix_sha256.
func TestRemainingP12WaitingExecIsTurnActiveTOCTOUAndNormalCompletion(t *testing.T) {
	t.Parallel()
	t.Run("SimulatedTOCTOUIsTurnActiveFalseAfterUpdateTransitionsIdleAndDrainsQueue", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_700, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		turn2PromptCh := make(chan string, 1)
		var releaseTurn1Once sync.Once
		releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
		defer releaseTurn1()

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-completed"}, nil
				case 2:
					turn2PromptCh <- blocks[0].Text
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-from-toctou-drain"}, nil
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			clock:  fakeClock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Remaining P1-2a TOCTOU isTurnActive", "act", false)
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 active during detach", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}

		fifoPath := detachLocalExecFIFO(t, h, localExec, fakeClock, syncArmedCh, detachedCh, sess.ID, "p12a-gate.fifo")

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Q1_DRAINED_AFTER_TOCTOU", "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		// Wrap LocalExecutor's isTurnActive predicate to pause between observing true (pre-UPDATE)
		// and running the waiting_exec -> running SQL UPDATE while dispatchTurnAsync exits.
		var checkCalls atomic.Int32
		var firstSawActive, secondSawActive atomic.Bool
		firstCheckEntered := make(chan struct{})
		firstCheckRelease := make(chan struct{})
		var releaseFirstCheckOnce sync.Once
		releaseFirstCheck := func() { releaseFirstCheckOnce.Do(func() { close(firstCheckRelease) }) }
		defer releaseFirstCheck()

		localExec.SetIsTurnActive(func(sid string) bool {
			if sid != sess.ID {
				return h.srv.hasActiveDispatch(sid)
			}
			call := checkCalls.Add(1)
			active := h.srv.hasActiveDispatch(sid)
			switch call {
			case 1:
				firstSawActive.Store(active)
				close(firstCheckEntered)
				<-firstCheckRelease
				return active
			case 2:
				secondSawActive.Store(active)
				return active
			default:
				return active
			}
		})

		// Complete detached job; LocalExecutor enters check #1 while Turn 1 is still active.
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case <-firstCheckEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("LocalExecutor never reached first isTurnActive check")
		}
		if !firstSawActive.Load() {
			t.Fatal("first isTurnActive check observed false, want true while Turn 1 is active")
		}

		// Let Turn 1 exit completely while SQLite is still 'waiting_exec'.
		releaseTurn1()
		h.srv.bgWG.Wait()

		if h.srv.hasActiveDispatch(sess.ID) {
			t.Fatal("expected activeDispatches[sid] == nil after Turn 1 exited")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after Turn 1 exited before LocalExecutor UPDATE = %q, want waiting_exec", state)
		}

		// Resume LocalExecutor: it executes waiting_exec -> running, immediately re-checks
		// !isTurnActive (false), transitions running -> idle, fires onWaitingExecCleared, and drains Q1.
		releaseFirstCheck()
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}
		select {
		case t2Prompt := <-turn2PromptCh:
			if !strings.Contains(t2Prompt, "Q1_DRAINED_AFTER_TOCTOU") {
				t.Fatalf("Turn 2 prompt missing Q1_DRAINED_AFTER_TOCTOU:\n%s", t2Prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Q1 was never drained as Turn 2 after TOCTOU recovery")
		}
		h.srv.bgWG.Wait()

		if got := checkCalls.Load(); got != 2 {
			t.Fatalf("isTurnActive check count = %d, want 2", got)
		}
		if !firstSawActive.Load() || secondSawActive.Load() {
			t.Fatalf("isTurnActive observations = (first=%v, second=%v), want (true, false)", firstSawActive.Load(), secondSawActive.Load())
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle (must not wedge running)", state)
		}
		var leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID); err != nil {
			t.Fatalf("query execution_lease_id: %v", err)
		}
		if leaseID.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", leaseID.String)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("final prompt_queue = %v, want empty", q)
		}
		if got := drv.promptCount(); got != 2 {
			t.Fatalf("final promptCount = %d, want 2", got)
		}
		var bgDoneEvs, cancelEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Turn canceled; prompt_queue preserved.';`,
			sess.ID,
		).Scan(&cancelEvs); err != nil {
			t.Fatalf("count cancel state_delta events: %v", err)
		}
		if bgDoneEvs != 1 || cancelEvs != 0 {
			t.Fatalf("state_delta counts = (bgDone=%d, cancel=%d), want (1, 0)", bgDoneEvs, cancelEvs)
		}
	})

	t.Run("NormalTurnCompletionWithWaitingExecRestoringRunningPreservesACPRefAndEmitsNoCancelDelta", func(t *testing.T) {
		baseClock := config.NewFakeClock(time.Unix(1_700_000_800, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		turn2PromptCh := make(chan string, 1)
		outerDeferEntered := make(chan struct{})
		outerDeferRelease := make(chan struct{})

		var releaseTurn1Once, releaseOuterDeferOnce sync.Once
		releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
		releaseOuterDefer := func() { releaseOuterDeferOnce.Do(func() { close(outerDeferRelease) }) }
		defer releaseTurn1()
		defer releaseOuterDefer()

		var turn1Released, outerDeferTripped atomic.Bool
		var srvRef atomic.Pointer[Server]
		var sessIDRef atomic.Pointer[string]

		clock := &hookNowClock{
			FakeClock: baseClock,
			onNow: func() {
				srv := srvRef.Load()
				sidPtr := sessIDRef.Load()
				if srv == nil || sidPtr == nil || !turn1Released.Load() {
					return
				}
				// Pause inside dispatchTurnAsync's outer post-finishActiveDispatch defer
				// (where turnCompletedNormally == true and activeDispatches[sid] is already nil)
				// right before its running -> idle SQL UPDATE.
				if !srv.hasActiveDispatch(*sidPtr) && outerDeferTripped.CompareAndSwap(false, true) {
					close(outerDeferEntered)
					<-outerDeferRelease
				}
			},
		}

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-normal-ok"}, nil
				case 2:
					turn2PromptCh <- blocks[0].Text
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-reused-ref-ok"}, nil
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver:              drv,
			clock:               clock,
			supportsSessionLoad: true,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(baseClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		srvRef.Store(h.srv)
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Remaining P1-2b normal completion waiting_exec->running", "act", false)
		sid := sess.ID
		sessIDRef.Store(&sid)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 normal completion", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}

		var acpRef, prefixSHA, leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&acpRef, &prefixSHA); err != nil {
			t.Fatalf("query refs during Turn 1: %v", err)
		}
		if !acpRef.Valid || acpRef.String == "" || !prefixSHA.Valid || prefixSHA.String == "" {
			t.Fatalf("expected non-NULL refs during Turn 1, got ref=%v sha=%v", acpRef, prefixSHA)
		}
		firstRef := acpRef.String
		firstPrefix := prefixSHA.String

		fifoPath := detachLocalExecFIFO(t, h, localExec, baseClock, syncArmedCh, detachedCh, sess.ID, "p12b-gate.fifo")

		// Queue Q1 so we also confirm the normal-completion outer defer drains prompt_queue.
		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Q1_DRAINED_BY_NORMAL_COMPLETION_DEFER", "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		// Simulate LocalExecutor observing isTurnActive==true right before finishActiveDispatch,
		// so it restores waiting_exec -> running and leaves 'running' for dispatchTurnAsync's outer defer.
		localExec.SetIsTurnActive(func(targetSID string) bool {
			if targetSID == sess.ID {
				return true
			}
			return h.srv.hasActiveDispatch(targetSID)
		})

		// Let Turn 1 complete normally while SQLite is still 'waiting_exec', pausing in its outer defer.
		turn1Released.Store(true)
		releaseTurn1()
		select {
		case <-outerDeferEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("dispatchTurnAsync never reached outer post-finishActiveDispatch defer")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state at outer defer entry = %q, want waiting_exec", state)
		}

		// Complete detached job now so waiting_exec transitions to 'running' right before the outer defer's UPDATE.
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}
		if state := h.queryAttentionState(sess.ID); state != "running" {
			t.Fatalf("attention_state after waiting_exec restored running = %q, want running", state)
		}

		// Resume outer defer: turnCompletedNormally == true must transition running -> idle
		// WITHOUT triggering B4 "Turn canceled" state_delta or wiping acp_session_ref, and drain Q1.
		releaseOuterDefer()
		select {
		case t2Prompt := <-turn2PromptCh:
			if !strings.Contains(t2Prompt, "Q1_DRAINED_BY_NORMAL_COMPLETION_DEFER") {
				t.Fatalf("Turn 2 prompt missing Q1_DRAINED_BY_NORMAL_COMPLETION_DEFER:\n%s", t2Prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Q1 was never drained by normal-completion outer defer")
		}
		h.srv.bgWG.Wait()

		if !outerDeferTripped.Load() {
			t.Fatal("expected outer post-finishActiveDispatch defer hook to trigger")
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID, &acpRef, &prefixSHA); err != nil {
			t.Fatalf("query final refs: %v", err)
		}
		if leaseID.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", leaseID.String)
		}
		if !acpRef.Valid || acpRef.String != firstRef || !prefixSHA.Valid || prefixSHA.String != firstPrefix {
			t.Fatalf("normal completion outer defer wiped or altered refs: got (ref=%v, sha=%v), want (%q, %q)", acpRef, prefixSHA, firstRef, firstPrefix)
		}
		prompts := drv.snapshotPrompts()
		if len(prompts) != 2 {
			t.Fatalf("prompt count = %d, want 2", len(prompts))
		}
		if prompts[0].ACPSessionID != firstRef || prompts[1].ACPSessionID != firstRef {
			t.Fatalf("Turn 2 did not reuse intact acp_session_ref: prompts=[%q, %q], want %q", prompts[0].ACPSessionID, prompts[1].ACPSessionID, firstRef)
		}
		if loads := drv.snapshotLoadSessionIDs(); len(loads) != 0 {
			t.Fatalf("expected 0 LoadSession calls while warm ref remained intact, got %v", loads)
		}
		var cancelEvs, bgDoneEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Turn canceled; prompt_queue preserved.';`,
			sess.ID,
		).Scan(&cancelEvs); err != nil {
			t.Fatalf("count cancel state_delta events: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if cancelEvs != 0 || bgDoneEvs != 0 {
			t.Fatalf("unexpected state_delta counts: cancelEvs=%d bgDoneEvs=%d, want 0/0", cancelEvs, bgDoneEvs)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("final prompt_queue = %v, want empty", q)
		}
		var t1Reply, t2Reply string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`, sess.ID,
		).Scan(&t1Reply); err != nil || t1Reply != "turn-1-normal-ok" {
			t.Fatalf("Turn 1 assistant_message = (%q, %v), want turn-1-normal-ok", t1Reply, err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'assistant_message';`, sess.ID,
		).Scan(&t2Reply); err != nil || t2Reply != "turn-2-reused-ref-ok" {
			t.Fatalf("Turn 2 assistant_message = (%q, %v), want turn-2-reused-ref-ok", t2Reply, err)
		}
	})

	t.Run("DekkerRecoveryScopedByTurnCountEpochDoesNotClobberDrainedTurn2", func(t *testing.T) {
		baseClock := config.NewFakeClock(time.Unix(1_700_000_900, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		turn2Entered := make(chan struct{})
		turn2Release := make(chan struct{})
		turn2PromptCh := make(chan string, 1)
		outerDeferEntered := make(chan struct{})
		outerDeferRelease := make(chan struct{})
		check1Entered := make(chan struct{})
		check1Release := make(chan struct{})
		check2Entered := make(chan struct{})
		check2Release := make(chan struct{})

		var releaseTurn1Once, releaseTurn2Once, releaseOuterDeferOnce, releaseCheck1Once, releaseCheck2Once sync.Once
		releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
		releaseTurn2 := func() { releaseTurn2Once.Do(func() { close(turn2Release) }) }
		releaseOuterDefer := func() { releaseOuterDeferOnce.Do(func() { close(outerDeferRelease) }) }
		releaseCheck1 := func() { releaseCheck1Once.Do(func() { close(check1Release) }) }
		releaseCheck2 := func() { releaseCheck2Once.Do(func() { close(check2Release) }) }
		defer releaseTurn1()
		defer releaseTurn2()
		defer releaseOuterDefer()
		defer releaseCheck1()
		defer releaseCheck2()

		var turn1Released, outerDeferTripped atomic.Bool
		var srvRef atomic.Pointer[Server]
		var sessIDRef atomic.Pointer[string]

		clock := &hookNowClock{
			FakeClock: baseClock,
			onNow: func() {
				srv := srvRef.Load()
				sidPtr := sessIDRef.Load()
				if srv == nil || sidPtr == nil || !turn1Released.Load() {
					return
				}
				if !srv.hasActiveDispatch(*sidPtr) && outerDeferTripped.CompareAndSwap(false, true) {
					close(outerDeferEntered)
					<-outerDeferRelease
				}
			},
		}

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-dekker-ok"}, nil
				case 2:
					turn2PromptCh <- blocks[0].Text
					close(turn2Entered)
					<-turn2Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-q1-completed-cleanly"}, nil
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			clock:  clock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(baseClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &gate.ExecutionRouter{Local: localExec}
			},
		})
		srvRef.Store(h.srv)
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Dekker recovery turn_count/epoch guard", "act", false)
		sid := sess.ID
		sessIDRef.Store(&sid)

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 active during detach", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}

		fifoPath := detachLocalExecFIFO(t, h, localExec, baseClock, syncArmedCh, detachedCh, sess.ID, "p1-1-dekker-guard.fifo")

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Q1_TURN2_PROTECTED_FROM_DEKKER_CLOBBER", "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		var checkCalls atomic.Int32
		var firstSawActive, secondSawActive atomic.Bool
		localExec.SetIsTurnActive(func(targetSID string) bool {
			if targetSID != sess.ID {
				return h.srv.hasActiveDispatch(targetSID)
			}
			call := checkCalls.Add(1)
			active := h.srv.hasActiveDispatch(targetSID)
			switch call {
			case 1:
				firstSawActive.Store(active)
				close(check1Entered)
				<-check1Release
				return active
			case 2:
				secondSawActive.Store(active)
				close(check2Entered)
				<-check2Release
				return active
			default:
				return active
			}
		})

		// Complete detached job: Side A observes isTurnActive == true on check #1 and pauses
		// before running waiting_exec -> running.
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case <-check1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Side A never reached check #1")
		}
		if !firstSawActive.Load() {
			t.Fatal("Side A check #1 observed false, want true while Turn 1 is active")
		}
		// Let Turn 1 exit finishOrDequeueNextTurn (seeing waiting_exec), clear activeDispatch,
		// and pause in Side B's outer defer right before running -> idle.
		turn1Released.Store(true)
		releaseTurn1()
		select {
		case <-outerDeferEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("Side B never reached outer post-finishActiveDispatch defer")
		}
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state at outer defer entry = %q, want waiting_exec", state)
		}

		// Resume Side A check #1: it transitions waiting_exec -> running (capturing turn_count=1,
		// user_turn_epoch=0), then observes isTurnActive == false on check #2 and pauses before
		// its scoped Dekker recovery UPDATE.
		releaseCheck1()
		select {
		case <-check2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Side A never reached check #2")
		}
		if secondSawActive.Load() {
			t.Fatal("Side A check #2 observed true, want false after Turn 1 finished activeDispatch")
		}
		var turnCount int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT turn_count FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&turnCount); err != nil {
			t.Fatalf("query turn_count before outer defer release: %v", err)
		}
		if state := h.queryAttentionState(sess.ID); state != "running" || turnCount != 1 {
			t.Fatalf("state/turn_count before outer defer release = (%q, %d), want (running, 1)", state, turnCount)
		}

		// Resume Side B's outer defer: it transitions Turn 1 -> idle and drains Q1 into Turn 2
		// (attention_state='running', turn_count=2), which blocks inside driver.Prompt.
		releaseOuterDefer()
		select {
		case <-turn2Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Side B outer defer never drained Q1 into Turn 2")
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT turn_count FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&turnCount); err != nil {
			t.Fatalf("query turn_count during Turn 2: %v", err)
		}
		if state := h.queryAttentionState(sess.ID); state != "running" || turnCount != 2 {
			t.Fatalf("state/turn_count when Turn 2 entered = (%q, %d), want (running, 2)", state, turnCount)
		}

		// Resume Side A check #2: its scoped Dekker UPDATE (turn_count=1, user_turn_epoch=0)
		// must match 0 rows and MUST NOT clobber Turn 2 back to 'idle' or fire onWaitingExecCleared.
		releaseCheck2()
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed after check #2 release")
		}

		if state := h.queryAttentionState(sess.ID); state != "running" {
			t.Fatalf("attention_state after Side A Dekker recovery while Turn 2 active = %q, want running", state)
		}
		var leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT turn_count, execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&turnCount, &leaseID); err != nil {
			t.Fatalf("query session after Side A Dekker recovery: %v", err)
		}
		if turnCount != 2 || leaseID.Valid {
			t.Fatalf("after Side A Dekker recovery got (turn_count=%d, lease=%v), want (2, NULL)", turnCount, leaseID)
		}
		var bgDoneEvs, cancelEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events during Turn 2: %v", err)
		}
		if bgDoneEvs != 0 {
			t.Fatalf("onWaitingExecCleared fired %d times on 0-row scoped Dekker recovery, want 0", bgDoneEvs)
		}

		// Let Turn 2 finish and verify clean completion.
		releaseTurn2()
		select {
		case t2Prompt := <-turn2PromptCh:
			if !strings.Contains(t2Prompt, "Q1_TURN2_PROTECTED_FROM_DEKKER_CLOBBER") {
				t.Fatalf("Turn 2 prompt missing Q1_TURN2_PROTECTED_FROM_DEKKER_CLOBBER:\n%s", t2Prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing Turn 2 prompt")
		}
		h.srv.bgWG.Wait()

		if got := checkCalls.Load(); got != 2 {
			t.Fatalf("isTurnActive check count = %d, want 2", got)
		}
		if !firstSawActive.Load() || secondSawActive.Load() {
			t.Fatalf("isTurnActive observations = (first=%v, second=%v), want (true, false)", firstSawActive.Load(), secondSawActive.Load())
		}
		if !outerDeferTripped.Load() {
			t.Fatal("expected Side B outer defer hook to trigger")
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT turn_count, execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&turnCount, &leaseID); err != nil {
			t.Fatalf("query final session state: %v", err)
		}
		if turnCount != 2 || leaseID.Valid {
			t.Fatalf("final (turn_count=%d, lease=%v), want (2, NULL)", turnCount, leaseID)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("final prompt_queue = %v, want empty", q)
		}
		if got := drv.promptCount(); got != 2 {
			t.Fatalf("final promptCount = %d, want 2", got)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count final background completed events: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Turn canceled; prompt_queue preserved.';`,
			sess.ID,
		).Scan(&cancelEvs); err != nil {
			t.Fatalf("count final cancel events: %v", err)
		}
		if bgDoneEvs != 0 || cancelEvs != 0 {
			t.Fatalf("final state_delta counts = (bgDone=%d, cancel=%d), want (0, 0)", bgDoneEvs, cancelEvs)
		}
		var t1Reply, t2Reply string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 1 AND kind = 'assistant_message';`, sess.ID,
		).Scan(&t1Reply); err != nil || t1Reply != "turn-1-dekker-ok" {
			t.Fatalf("Turn 1 assistant_message = (%q, %v), want turn-1-dekker-ok", t1Reply, err)
		}
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT summary_text FROM events WHERE session_id = ? AND turn_seq = 2 AND kind = 'assistant_message';`, sess.ID,
		).Scan(&t2Reply); err != nil || t2Reply != "turn-2-q1-completed-cleanly" {
			t.Fatalf("Turn 2 assistant_message = (%q, %v), want turn-2-q1-completed-cleanly", t2Reply, err)
		}
	})
}

// unwrappingTestBackend is a custom ExecutionBackend wrapper that is NOT *gate.ExecutionRouter:
// it exposes its child backends only through UnwrapBackends, so server.New must recurse through
// that interface to wire SetIsTurnActive/SetOnWaitingExecCleared, concurrency limits, and StopAll.
type unwrappingTestBackend struct {
	children []gate.ExecutionBackend
}

func (u *unwrappingTestBackend) UnwrapBackends() []gate.ExecutionBackend {
	if u == nil {
		return nil
	}
	return u.children
}

func (u *unwrappingTestBackend) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	for _, child := range u.children {
		if child != nil {
			return child.SubmitOrRun(ctx, req)
		}
	}
	return gate.ExecOutcome{
		JobID:       req.JobID,
		Status:      gate.ExecStatusInfraError,
		InfraReason: "unwrappingTestBackend: no child backend",
	}, nil
}

func (u *unwrappingTestBackend) StopSession(ctx context.Context, sessionID string) error {
	var errs []error
	for _, child := range u.children {
		if child == nil {
			continue
		}
		if err := child.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// TestWaitingExecWiredThroughCustomBackendUnwrapperAndACPActiveTurn pins the generic
// backend-unwrapper wiring: server.New receives a custom wrapper implementing only
// UnwrapBackends (never *gate.ExecutionRouter), yet the wrapped LocalExecutor must still
// receive SetIsTurnActive and SetOnWaitingExecCleared. It also pins the ACP half of
// hasActiveDispatch (WorkerManager.HasActiveTurn).
func TestWaitingExecWiredThroughCustomBackendUnwrapperAndACPActiveTurn(t *testing.T) {
	t.Parallel()
	t.Run("UnwrapperWiredCallbacksKeepInFlightTurnRunning", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_900, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		var releaseTurn1Once sync.Once
		releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
		defer releaseTurn1()

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, _ []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				if callNum == 1 {
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-completed-unwrapped"}, nil
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			clock:  fakeClock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &unwrappingTestBackend{children: []gate.ExecutionBackend{localExec}}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Waiting exec unwrapped backend in-flight turn", "act", false)
		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 originating prompt", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}
		if !h.srv.hasActiveDispatch(sess.ID) {
			t.Fatal("expected hasActiveDispatch == true while Turn 1 is in-flight")
		}
		if h.srv.acp == nil || !h.srv.acp.HasActiveTurn(sess.ID) {
			t.Fatal("expected WorkerManager.HasActiveTurn == true while Turn 1 is in-flight")
		}

		fifoPath := detachLocalExecFIFO(t, h, localExec, fakeClock, syncArmedCh, detachedCh, sess.ID, "unwrapped-active-turn.fifo")

		// Complete the detached job while Turn 1 is still in-flight: the unwrapper-wired
		// isTurnActive callback must restore attention_state='running' (never 'idle').
		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}

		if state := h.queryAttentionState(sess.ID); state != "running" {
			t.Fatalf("attention_state after detached job completed during active Turn 1 = %q, want running", state)
		}
		var leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID); err != nil {
			t.Fatalf("query execution_lease_id: %v", err)
		}
		if leaseID.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", leaseID.String)
		}
		var bgDoneEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if bgDoneEvs != 0 {
			t.Fatalf("expected 0 'Background execution completed.' events while Turn 1 active, got %d", bgDoneEvs)
		}

		releaseTurn1()
		h.srv.bgWG.Wait()
		if got := drv.promptCount(); got != 1 {
			t.Fatalf("promptCount after Turn 1 completed = %d, want 1", got)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
	})

	t.Run("UnwrapperWiredCallbacksClearWaitingExecAndDrainQueue", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_000_950, 0))
		syncArmedCh := make(chan string, 1)
		detachedCh := make(chan string, 1)
		completedCh := make(chan gate.ExecOutcome, 1)
		turn1Entered := make(chan struct{})
		turn1Release := make(chan struct{})
		turn2PromptCh := make(chan string, 1)
		var releaseTurn1Once sync.Once
		releaseTurn1 := func() { releaseTurn1Once.Do(func() { close(turn1Release) }) }
		defer releaseTurn1()

		drv := &flexStubDriver{
			onPrompt: func(_ context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				switch callNum {
				case 1:
					close(turn1Entered)
					<-turn1Release
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-1-completed-unwrapped"}, nil
				case 2:
					turn2PromptCh <- blocks[0].Text
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "turn-2-from-drained-queue"}, nil
				default:
					return acp.SessionPromptResult{StopReason: "end_turn", Text: fmt.Sprintf("unexpected-%d", callNum)}, nil
				}
			},
		}

		var localExec *gate.LocalExecutor
		h := newDispatchHarness(t, dispatchHarnessOpts{
			driver: drv,
			clock:  fakeClock,
			backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
				localExec = gate.NewLocalExecutor(
					config.ExecutionConfig{
						LightConcurrency: 2, HeavyConcurrency: 1,
						QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30,
					},
					gate.WithLocalClock(fakeClock),
					gate.WithLocalStore(store),
					gate.WithLocalEventBus(bus),
					gate.WithLocalHooks(gate.ExecutorHooks{
						OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
						OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
						OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
					}),
				)
				return &unwrappingTestBackend{children: []gate.ExecutionBackend{localExec}}
			},
		})
		t.Cleanup(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if serr := localExec.Shutdown(shutCtx); serr != nil {
				t.Errorf("localExec.Shutdown: %v", serr)
			}
		})

		sess := h.createSession("Waiting exec unwrapped backend idle clear", "act", false)
		sub := h.bus.Subscribe(64)
		defer sub.Close()

		st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Turn 1 active during detach", "delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("send Turn 1 status=%d body=%s", st, string(raw))
		}
		select {
		case <-turn1Entered:
		case <-time.After(5 * time.Second):
			t.Fatal("Turn 1 never entered driver.Prompt")
		}

		fifoPath := detachLocalExecFIFO(t, h, localExec, fakeClock, syncArmedCh, detachedCh, sess.ID, "unwrapped-idle-clear.fifo")
		var jobID string
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COALESCE(execution_lease_id, '') FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&jobID); err != nil {
			t.Fatalf("query execution_lease_id in waiting_exec: %v", err)
		}
		if jobID == "" {
			t.Fatal("expected non-empty execution_lease_id while waiting_exec")
		}

		st, raw = h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "Q1_DRAINED_AFTER_UNWRAPPED_WAITING_EXEC", "delivery": "queue",
		})
		if st != http.StatusAccepted {
			t.Fatalf("queue Q1 status=%d body=%s", st, string(raw))
		}

		// Let Turn 1 exit first so no turn is active when the detached job completes.
		releaseTurn1()
		h.srv.bgWG.Wait()
		if state := h.queryAttentionState(sess.ID); state != "waiting_exec" {
			t.Fatalf("attention_state after Turn 1 exited before job completion = %q, want waiting_exec", state)
		}
		if h.srv.hasActiveDispatch(sess.ID) {
			t.Fatal("expected hasActiveDispatch == false after Turn 1 exited")
		}
		if h.srv.acp != nil && h.srv.acp.HasActiveTurn(sess.ID) {
			t.Fatal("expected WorkerManager.HasActiveTurn == false after Turn 1 exited")
		}

		wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open fifo writer: %v", err)
		}
		if cerr := wf.Close(); cerr != nil {
			t.Fatalf("close fifo writer: %v", cerr)
		}
		select {
		case out := <-completedCh:
			if out.Status != gate.ExecStatusPassed {
				t.Fatalf("detached job status = %q (err=%v), want passed", out.Status, out.Err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("detached job never completed")
		}

		// The unwrapper-wired onWaitingExecCleared only fires after the waiting_exec -> idle
		// UPDATE succeeded, so the persisted state_delta pins both transition and event.
		deltaEv := waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "state_delta" && ev.Summary == "Background execution completed."
		})
		var deltaPayload struct {
			LeaseID string `json:"lease_id"`
		}
		if err := json.Unmarshal([]byte(deltaEv.Payload), &deltaPayload); err != nil {
			t.Fatalf("decode state_delta payload %q: %v", deltaEv.Payload, err)
		}
		if deltaPayload.LeaseID != jobID {
			t.Fatalf("state_delta lease_id = %q, want %q", deltaPayload.LeaseID, jobID)
		}
		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, "waiting_exec_cleared")
		})

		select {
		case promptText := <-turn2PromptCh:
			if !strings.Contains(promptText, "Q1_DRAINED_AFTER_UNWRAPPED_WAITING_EXEC") {
				t.Fatalf("drained Turn 2 prompt missing Q1 content:\n%s", promptText)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued Q1 was never drained after waiting_exec -> idle")
		}
		h.srv.bgWG.Wait()

		var leaseID sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID,
		).Scan(&leaseID); err != nil {
			t.Fatalf("query execution_lease_id after completion: %v", err)
		}
		if leaseID.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", leaseID.String)
		}
		var bgDoneEvs int
		if err := h.store.Reader().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
			sess.ID,
		).Scan(&bgDoneEvs); err != nil {
			t.Fatalf("count background completed events: %v", err)
		}
		if bgDoneEvs != 1 {
			t.Fatalf("'Background execution completed.' events = %d, want 1", bgDoneEvs)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 0 {
			t.Fatalf("prompt_queue after drain = %v, want empty", q)
		}
		if got := drv.promptCount(); got != 2 {
			t.Fatalf("final promptCount = %d, want 2", got)
		}
		if state := h.queryAttentionState(sess.ID); state != "idle" {
			t.Fatalf("final attention_state = %q, want idle", state)
		}
	})
}

// TestReconcileStaleRunningSessions verifies 4-plane runtime attention reconciliation
// (SessionCoordinator.ActiveDispatch, WorkerManager.HasActiveTurn,
// ExecutionBackend.HasActiveSessionExec, and active SQLite flow_nodes), grace window
// protection, prompt_queue drain, and S9 zero-side-effect guarantees.
func TestReconcileStaleRunningSessions(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_100_000, 0)
	fakeClock := config.NewFakeClock(t0)

	activeTurnEntered, activeTurnRelease := make(chan struct{}), make(chan struct{})
	acpOnlyEntered, acpOnlyRelease := make(chan struct{}), make(chan struct{})
	drainedPromptCh := make(chan string, 1)
	syncArmedCh, detachedCh := make(chan string, 1), make(chan string, 1)
	completedCh := make(chan gate.ExecOutcome, 1)
	var releaseActiveOnce, releaseACPOnlyOnce sync.Once
	releaseActive := func() { releaseActiveOnce.Do(func() { close(activeTurnRelease) }) }
	releaseACPOnly := func() { releaseACPOnlyOnce.Do(func() { close(acpOnlyRelease) }) }
	defer releaseActive()
	defer releaseACPOnly()

	drv := &flexStubDriver{
		onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
			text := blocksText(blocks)
			switch {
			case strings.Contains(text, "HOLD_ACTIVE_DISPATCH"):
				close(activeTurnEntered)
				select {
				case <-activeTurnRelease:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "active-done"}, nil
			case strings.Contains(text, "HOLD_ACP_ONLY_TURN"):
				close(acpOnlyEntered)
				select {
				case <-acpOnlyRelease:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "acp-only-done"}, nil
			case strings.Contains(text, "Q_DRAINED_BY_RECONCILER"):
				drainedPromptCh <- text
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "drained-ok"}, nil
			default:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
			}
		},
	}

	var localExec *gate.LocalExecutor
	h := newDispatchHarness(t, dispatchHarnessOpts{
		driver: drv,
		clock:  fakeClock,
		backendFactory: func(store *db.Store, bus *notify.EventBus) gate.ExecutionBackend {
			localExec = gate.NewLocalExecutor(
				config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1, QueueWaitTimeoutS: 10, SyncExecTimeoutS: 5, ActivityTimeoutS: 30},
				gate.WithLocalClock(fakeClock), gate.WithLocalStore(store), gate.WithLocalEventBus(bus),
				gate.WithLocalHooks(gate.ExecutorHooks{
					OnSyncTimerArmed: func(jobID string) { syncArmedCh <- jobID },
					OnDetached:       func(jobID string, _ gate.ExecStatus) { detachedCh <- jobID },
					OnCompleted:      func(_ string, out gate.ExecOutcome) { completedCh <- out },
				}),
			)
			return &unwrappingTestBackend{children: []gate.ExecutionBackend{localExec}}
		},
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := localExec.Shutdown(shutCtx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	})

	ctx := context.Background()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.store.Writer().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	sub := h.bus.Subscribe(64)
	defer sub.Close()

	// 1. Orphaned 'running' past grace with queued prompt -> healed + drained.
	orphanRun := h.createSession("orphan running", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`, t0.Unix(), orphanRun.ID)
	if _, err := h.srv.enqueuePrompt(ctx, orphanRun.ID, "queue", "Q_DRAINED_BY_RECONCILER", nil, t0.Unix()); err != nil {
		t.Fatalf("enqueue orphanRun: %v", err)
	}

	// 2. Orphaned 'waiting_exec' with dead lease past grace -> healed + lease NULL.
	orphanWait := h.createSession("orphan waiting_exec", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'dead-lease-1', turn_count = 1, updated_at = ? WHERE id = ?;`, t0.Unix(), orphanWait.ID)

	// 3. Active dispatch -> protected.
	activeDisp := h.createSession("active dispatch", "act", false)
	if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+activeDisp.ID+"/messages", map[string]any{"content": "HOLD_ACTIVE_DISPATCH", "delivery": "send"}); st != http.StatusAccepted {
		t.Fatalf("send activeDisp status=%d body=%s", st, string(raw))
	}
	<-activeTurnEntered

	// 4. Active ACP turn only (no SessionCoordinator.ActiveDispatch) -> protected.
	acpOnly := h.createSession("acp only turn", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`, t0.Unix(), acpOnly.ID)
	if err := h.mgr.BindSessionWithMCP(nil, acp.SessionConfig{
		SessionID: acpOnly.ID, EngineID: "flex-eng", EngineSpec: h.srv.bundle.Engines.Engines["flex-eng"],
		ModelID: "m-impl", RoleID: config.RoleImplementer, Profile: h.srv.bundle.Profiles["test-prof"],
		WorktreePath: h.repoDir, Mode: "act",
	}); err != nil {
		t.Fatalf("bind acpOnly: %v", err)
	}
	acpOnlyDone := make(chan error, 1)
	go func() {
		_, rerr := h.mgr.RunTurn(context.Background(), acp.TurnRequest{SessionID: acpOnly.ID, TurnSeq: 1, UserPrompt: "HOLD_ACP_ONLY_TURN"})
		acpOnlyDone <- rerr
	}()
	<-acpOnlyEntered

	// 5. Live LocalExecutor job behind unwrappingTestBackend -> protected.
	liveExec := h.createSession("live local exec", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`, t0.Unix(), liveExec.ID)
	fifoPath := detachLocalExecFIFO(t, h, localExec, fakeClock, syncArmedCh, detachedCh, liveExec.ID, "reconcile-live.fifo")
	mustExec(`UPDATE sessions SET updated_at = ? WHERE id = ?;`, t0.Unix(), liveExec.ID)

	// 6. Active vs terminal flow workers.
	flowActive := h.createSession("flow active worker", "act", false)
	flowDone := h.createSession("flow done worker", "act", false)
	mustExec(`INSERT INTO flow_runs(id, origin_session_id, title, status, created_at) VALUES ('run-rec-1', ?, 'rec run', 'running', ?);`, orphanRun.ID, t0.Unix())
	mustExec(`INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, worker_session_id, status, updated_at)
		VALUES ('fn-active', 'run-rec-1', 1, 'agent', 'active node', ?, 'running', ?), ('fn-done', 'run-rec-1', 1, 'agent', 'done node', ?, 'done', ?);`,
		flowActive.ID, t0.Unix(), flowDone.ID, t0.Unix())
	mustExec(`UPDATE sessions SET source = 'flow', flow_node_id = 'fn-active', attention_state = 'running', updated_at = ? WHERE id = ?;`, t0.Unix(), flowActive.ID)
	mustExec(`UPDATE sessions SET source = 'flow', flow_node_id = 'fn-done', attention_state = 'running', updated_at = ? WHERE id = ?;`, t0.Unix(), flowDone.ID)

	// 7. Within-grace session (now - 5s < 15s grace) -> protected.
	withinGrace := h.createSession("within grace", "act", false)
	fakeClock.Advance(20 * time.Second)
	mustExec(`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`, fakeClock.Now().Unix()-5, withinGrace.ID)

	recovered, err := h.srv.ReconcileStaleRunningSessions(ctx, 15*time.Second)
	if err != nil {
		t.Fatalf("ReconcileStaleRunningSessions: %v", err)
	}
	if recovered != 3 {
		t.Fatalf("recovered = %d, want 3 (orphanRun, orphanWait, flowDone)", recovered)
	}
	select {
	case got := <-drainedPromptCh:
		if !strings.Contains(got, "Q_DRAINED_BY_RECONCILER") {
			t.Fatalf("drained prompt = %q, want Q_DRAINED_BY_RECONCILER", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("orphanRun queued prompt was not drained after reconciliation")
	}
	if got := h.queryAttentionState(orphanWait.ID); got != "idle" {
		t.Fatalf("orphanWait attention_state = %q, want idle", got)
	}
	var waitLease sql.NullString
	if err := h.store.Reader().QueryRowContext(ctx, `SELECT execution_lease_id FROM sessions WHERE id = ?;`, orphanWait.ID).Scan(&waitLease); err != nil {
		t.Fatalf("query orphanWait lease: %v", err)
	}
	if waitLease.Valid {
		t.Fatalf("orphanWait execution_lease_id = %q, want NULL", waitLease.String)
	}
	if got := h.queryAttentionState(flowDone.ID); got != "idle" {
		t.Fatalf("flowDone attention_state = %q, want idle", got)
	}
	for name, sid := range map[string]string{
		"activeDisp": activeDisp.ID, "acpOnly": acpOnly.ID, "flowActive": flowActive.ID, "withinGrace": withinGrace.ID,
	} {
		if got := h.queryAttentionState(sid); got != "running" {
			t.Fatalf("protected session %s attention_state = %q, want running", name, got)
		}
	}
	if got := h.queryAttentionState(liveExec.ID); got != "waiting_exec" {
		t.Fatalf("liveExec attention_state = %q, want waiting_exec", got)
	}
	reconciledIDs := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(reconciledIDs) < 3 {
		select {
		case ev := <-sub.C():
			if ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"reconciled_idle"`) {
				reconciledIDs[ev.SessionID] = true
			}
		case <-deadline:
			t.Fatalf("timed out collecting reconciled_idle events, got %v", reconciledIDs)
		}
	}
	if !reconciledIDs[orphanRun.ID] || !reconciledIDs[orphanWait.ID] || !reconciledIDs[flowDone.ID] {
		t.Fatalf("reconciled_idle IDs = %v, want {%s, %s, %s}", reconciledIDs, orphanRun.ID, orphanWait.ID, flowDone.ID)
	}

	releaseActive()
	releaseACPOnly()
	wf, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo writer: %v", err)
	}
	if cerr := wf.Close(); cerr != nil {
		t.Fatalf("close fifo writer: %v", cerr)
	}
	<-completedCh
	if rerr := <-acpOnlyDone; rerr != nil {
		t.Fatalf("acpOnly RunTurn: %v", rerr)
	}
	h.srv.bgWG.Wait()
}

// TestStartAttentionReconcilerFakeClockPeriodicSweep verifies that StartAttentionReconciler
// drives ReconcileStaleRunningSessions periodically via the injected FakeClock (zero
// time.Sleep), ignores non-positive intervals, and terminates cleanly on context cancellation.
func TestStartAttentionReconcilerFakeClockPeriodicSweep(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_200_000, 0)
	fakeClock := config.NewFakeClock(t0)
	h := newDispatchHarness(t, dispatchHarnessOpts{clock: fakeClock})
	ctx := context.Background()

	// Non-positive interval is a safe no-op.
	h.srv.StartAttentionReconciler(ctx, 0, 15*time.Second)
	h.srv.StartAttentionReconciler(ctx, -time.Second, 15*time.Second)

	sub := h.bus.Subscribe(64)
	defer sub.Close()

	s1 := h.createSession("periodic orphan 1", "act", false)
	if _, err := h.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`,
		t0.Unix(), s1.ID,
	); err != nil {
		t.Fatalf("seed s1: %v", err)
	}

	recCtx, recCancel := context.WithCancel(ctx)
	defer recCancel()
	h.srv.StartAttentionReconciler(recCtx, 30*time.Second, 15*time.Second)

	// First tick at +30s heals s1 (age 30s >= 15s grace).
	fakeClock.Advance(30 * time.Second)
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == s1.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"reconciled_idle"`)
	})
	if got := h.queryAttentionState(s1.ID); got != "idle" {
		t.Fatalf("s1 attention_state after 1st tick = %q, want idle", got)
	}

	// Seed s2 at t0+30s; advance 30s more -> healed on 2nd tick.
	s2 := h.createSession("periodic orphan 2", "act", false)
	if _, err := h.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'dead-lease-2', turn_count = 1, updated_at = ? WHERE id = ?;`,
		fakeClock.Now().Unix(), s2.ID,
	); err != nil {
		t.Fatalf("seed s2: %v", err)
	}
	fakeClock.Advance(30 * time.Second)
	waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
		return ev.SessionID == s2.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"reconciled_idle"`)
	})
	if got := h.queryAttentionState(s2.ID); got != "idle" {
		t.Fatalf("s2 attention_state after 2nd tick = %q, want idle", got)
	}
	var lease sql.NullString
	if err := h.store.Reader().QueryRowContext(ctx, `SELECT execution_lease_id FROM sessions WHERE id = ?;`, s2.ID).Scan(&lease); err != nil {
		t.Fatalf("query s2 lease: %v", err)
	}
	if lease.Valid {
		t.Fatalf("s2 execution_lease_id = %q, want NULL", lease.String)
	}

	recCancel()
	h.srv.bgWG.Wait()
}

// TestExecAttentionSQLWithRetryAndOrphanedWaitingExecCleanup verifies SQLite busy retry
// semantics, pre-spawn cancel cleanup, and orphaned waiting_exec defer cleanup on both
// normal turn exit (with prompt_queue drain) and canceled turn exit (preserving queue).
func TestExecAttentionSQLWithRetryAndOrphanedWaitingExecCleanup(t *testing.T) {
	t.Run("sqlite_busy_retries_then_succeeds_and_non_busy_fails_fast", func(t *testing.T) {
		fakeClock := config.NewFakeClock(time.Unix(1_700_300_000, 0))
		h := newDispatchHarness(t, dispatchHarnessOpts{clock: fakeClock})

		attempts := 0
		done := make(chan error, 1)
		go func() {
			_, err := h.srv.execAttentionSQLWithRetry(context.Background(), func(context.Context) (sql.Result, error) {
				attempts++
				if attempts < 4 {
					return nil, errors.New("database is locked (5) (SQLITE_BUSY)")
				}
				return nil, nil
			})
			done <- err
		}()

		// Advance FakeClock deterministically until retry goroutine finishes.
		for {
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("execAttentionSQLWithRetry busy retry error: %v", err)
				}
				if attempts != 4 {
					t.Fatalf("attempts = %d, want 4", attempts)
				}
				goto nonBusy
			default:
				fakeClock.Advance(attentionSQLRetryDelay)
				runtime.Gosched()
			}
		}

	nonBusy:
		nonBusyAttempts := 0
		wantErr := errors.New("constraint failed")
		_, gotErr := h.srv.execAttentionSQLWithRetry(context.Background(), func(context.Context) (sql.Result, error) {
			nonBusyAttempts++
			return nil, wantErr
		})
		if !errors.Is(gotErr, wantErr) || nonBusyAttempts != 1 {
			t.Fatalf("non-busy result = (%v, attempts=%d), want (%v, 1)", gotErr, nonBusyAttempts, wantErr)
		}
	})

	t.Run("orphaned_waiting_exec_normal_exit_resets_idle_and_drains_queue", func(t *testing.T) {
		turn1Entered, turn1Release := make(chan struct{}), make(chan struct{})
		turn2PromptCh := make(chan string, 1)
		var releaseOnce sync.Once
		releaseTurn1 := func() { releaseOnce.Do(func() { close(turn1Release) }) }
		defer releaseTurn1()

		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, blocks []acp.PromptContentBlock, callNum int) (acp.SessionPromptResult, error) {
				text := blocksText(blocks)
				if callNum == 1 {
					close(turn1Entered)
					select {
					case <-turn1Release:
					case <-ctx.Done():
						return acp.SessionPromptResult{}, ctx.Err()
					}
					return acp.SessionPromptResult{StopReason: "end_turn", Text: "t1-done"}, nil
				}
				turn2PromptCh <- text
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "t2-done"}, nil
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("orphaned waiting_exec normal", "act", false)
		sub := h.bus.Subscribe(64)
		defer sub.Close()

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "turn 1", "delivery": "send"}); st != http.StatusAccepted {
			t.Fatalf("send turn1 status=%d body=%s", st, string(raw))
		}
		<-turn1Entered

		// Simulate a detached lease whose execution already vanished from backend (orphaned).
		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'orphaned-lease-normal' WHERE id = ?;`,
			sess.ID,
		); err != nil {
			t.Fatalf("set orphaned waiting_exec: %v", err)
		}
		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "Q_AFTER_ORPHAN_WAITING_EXEC", "delivery": "queue"}); st != http.StatusAccepted {
			t.Fatalf("queue Q status=%d body=%s", st, string(raw))
		}

		releaseTurn1()
		select {
		case got := <-turn2PromptCh:
			if !strings.Contains(got, "Q_AFTER_ORPHAN_WAITING_EXEC") {
				t.Fatalf("Turn 2 prompt = %q, want Q_AFTER_ORPHAN_WAITING_EXEC", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued prompt was not drained after orphaned waiting_exec defer cleanup")
		}
		h.srv.bgWG.Wait()

		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"turn_idle"`)
		})
		if got := h.queryAttentionState(sess.ID); got != "idle" {
			t.Fatalf("final attention_state = %q, want idle", got)
		}
		var lease sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(), `SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID).Scan(&lease); err != nil {
			t.Fatalf("query lease: %v", err)
		}
		if lease.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", lease.String)
		}
	})

	t.Run("orphaned_waiting_exec_canceled_exit_resets_idle_and_preserves_queue", func(t *testing.T) {
		turn1Entered := make(chan struct{})
		drv := &flexStubDriver{
			onPrompt: func(ctx context.Context, _ string, _ []acp.PromptContentBlock, _ int) (acp.SessionPromptResult, error) {
				close(turn1Entered)
				<-ctx.Done()
				return acp.SessionPromptResult{}, ctx.Err()
			},
		}
		h := newDispatchHarness(t, dispatchHarnessOpts{driver: drv})
		sess := h.createSession("orphaned waiting_exec canceled", "act", false)

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "turn 1 cancel", "delivery": "send"}); st != http.StatusAccepted {
			t.Fatalf("send turn1 status=%d body=%s", st, string(raw))
		}
		<-turn1Entered

		if _, err := h.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'orphaned-lease-cancel' WHERE id = ?;`,
			sess.ID,
		); err != nil {
			t.Fatalf("set orphaned waiting_exec: %v", err)
		}
		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "PRESERVED_ON_CANCEL", "delivery": "queue"}); st != http.StatusAccepted {
			t.Fatalf("queue status=%d body=%s", st, string(raw))
		}

		// Cancel active dispatch directly (non-stoppedByCaller) to exercise Defer #3/#1 cleanup.
		d := h.srv.coordinator().ActiveDispatch(sess.ID)
		if d == nil {
			t.Fatal("expected active dispatch")
		}
		d.cancel()
		h.srv.bgWG.Wait()

		if got := h.queryAttentionState(sess.ID); got != "idle" {
			t.Fatalf("attention_state after canceled orphaned waiting_exec = %q, want idle", got)
		}
		var lease sql.NullString
		if err := h.store.Reader().QueryRowContext(context.Background(), `SELECT execution_lease_id FROM sessions WHERE id = ?;`, sess.ID).Scan(&lease); err != nil {
			t.Fatalf("query lease: %v", err)
		}
		if lease.Valid {
			t.Fatalf("execution_lease_id = %q, want NULL", lease.String)
		}
		if q := h.queryQueueContents(sess.ID); len(q) != 1 || q[0] != "PRESERVED_ON_CANCEL" {
			t.Fatalf("prompt_queue after cancel = %v, want [PRESERVED_ON_CANCEL]", q)
		}
	})

	t.Run("pre_spawn_cancel_resets_running_to_idle_and_emits_turn_idle", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("pre-spawn cancel", "act", false)
		sub := h.bus.Subscribe(32)
		defer sub.Close()

		hookFn := func(sid string) {
			if sid == sess.ID {
				if d := h.srv.coordinator().ActiveDispatch(sid); d != nil {
					d.cancel()
				}
			}
		}
		preSpawnTurnHook.Store(&hookFn)
		t.Cleanup(func() { preSpawnTurnHook.Store(nil) })

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "canceled before spawn", "delivery": "send",
		}); st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		if got := h.queryAttentionState(sess.ID); got != "idle" {
			t.Fatalf("attention_state after pre-spawn cancel = %q, want idle", got)
		}
		waitBusEvent(t, sub, 5*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"turn_idle"`)
		})
	})

	t.Run("reconcile_cas_mismatch_zero_side_effects", func(t *testing.T) {
		t0 := time.Unix(1_700_400_000, 0)
		fakeClock := config.NewFakeClock(t0)
		h := newDispatchHarness(t, dispatchHarnessOpts{clock: fakeClock})
		ctx := context.Background()
		sess := h.createSession("reconcile cas mismatch", "act", false)
		if _, err := h.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`,
			t0.Unix(), sess.ID,
		); err != nil {
			t.Fatalf("seed sess: %v", err)
		}
		fakeClock.Advance(30 * time.Second)

		sub := h.bus.Subscribe(32)
		defer sub.Close()

		// Hold transition lock so ReconcileStaleRunningSessions reads turn_count=1 then waits,
		// while a concurrent turn advances turn_count=2 before the 4-tuple CAS executes.
		release := h.srv.acquireSessionTransition(sess.ID)
		type recResult struct {
			n   int
			err error
		}
		doneCh := make(chan recResult, 1)
		go func() {
			n, err := h.srv.ReconcileStaleRunningSessions(ctx, 15*time.Second)
			doneCh <- recResult{n: n, err: err}
		}()

		// Wait until ReconcileStaleRunningSessions has queued on the session guard.
		for {
			h.srv.coordinator().mu.Lock()
			g := h.srv.coordinator().guards[sess.ID]
			refs := 0
			if g != nil {
				refs = g.refs
			}
			h.srv.coordinator().mu.Unlock()
			if refs >= 2 {
				break
			}
			runtime.Gosched()
		}
		if _, err := h.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET turn_count = 2, updated_at = ? WHERE id = ?;`,
			fakeClock.Now().Unix(), sess.ID,
		); err != nil {
			release()
			t.Fatalf("advance turn_count: %v", err)
		}
		release()

		res := <-doneCh
		if res.err != nil {
			t.Fatalf("ReconcileStaleRunningSessions: %v", res.err)
		}
		if res.n != 0 {
			t.Fatalf("recovered = %d, want 0 on CAS mismatch (S9)", res.n)
		}
		if got := h.queryAttentionState(sess.ID); got != "running" {
			t.Fatalf("attention_state after CAS mismatch = %q, want running", got)
		}
		select {
		case ev := <-sub.C():
			if ev.SessionID == sess.ID && strings.Contains(ev.Payload, `"reconciled_idle"`) {
				t.Fatalf("unexpected reconciled_idle event on CAS mismatch: %+v", ev)
			}
		default:
		}
	})
}

type stubActiveLeaseBackend struct {
	mu     sync.RWMutex
	active map[string]string // leaseID -> sessionID
	onStop func(sessionID string)
}

func (b *stubActiveLeaseBackend) SubmitOrRun(context.Context, gate.ExecRequest) (gate.ExecOutcome, error) {
	return gate.ExecOutcome{Status: gate.ExecStatusPassed}, nil
}

func (b *stubActiveLeaseBackend) StopSession(_ context.Context, sessionID string) error {
	if b.onStop != nil {
		b.onStop(sessionID)
	}
	return nil
}

func (b *stubActiveLeaseBackend) HasActiveSessionExec(sessionID, leaseID string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if leaseID != "" {
		sid, ok := b.active[leaseID]
		return ok && (sessionID == "" || sid == sessionID)
	}
	for _, sid := range b.active {
		if sid == sessionID {
			return true
		}
	}
	return false
}

// TestReconcileStaleRunningSessionsLeaseCASAndClearsACPRefs verifies that
// ReconcileStaleRunningSessions checks session-wide active executions (protecting a session
// whose DB lease is stale while another lease is active), enforces the 5-tuple lease CAS
// with zero side effects on lease swap (S9), and clears acp_session_ref and
// frozen_prefix_sha256 when recovering confirmed orphans.
func TestReconcileStaleRunningSessionsLeaseCASAndClearsACPRefs(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_500_000, 0)
	fakeClock := config.NewFakeClock(t0)
	stubBackend := &stubActiveLeaseBackend{
		active: map[string]string{},
	}
	h := newDispatchHarness(t, dispatchHarnessOpts{
		clock: fakeClock,
		backendFactory: func(*db.Store, *notify.EventBus) gate.ExecutionBackend {
			return stubBackend
		},
	})
	ctx := context.Background()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.store.Writer().ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	querySessionRefs := func(sid string) (state string, lease, acpRef, prefix sql.NullString) {
		t.Helper()
		if err := h.store.Reader().QueryRowContext(ctx,
			`SELECT attention_state, execution_lease_id, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sid,
		).Scan(&state, &lease, &acpRef, &prefix); err != nil {
			t.Fatalf("query refs %s: %v", sid, err)
		}
		return state, lease, acpRef, prefix
	}

	// 1. Stale DB lease while another job runs for the same session -> 0 recovered (S9).
	sessOtherLease := h.createSession("other lease active", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'stale-lease', acp_session_ref = 'acp-keep', frozen_prefix_sha256 = 'sha-keep', turn_count = 1, updated_at = ? WHERE id = ?;`,
		t0.Unix(), sessOtherLease.ID)
	stubBackend.mu.Lock()
	stubBackend.active["live-other-lease"] = sessOtherLease.ID
	stubBackend.mu.Unlock()

	fakeClock.Advance(30 * time.Second)
	sub := h.bus.Subscribe(32)
	defer sub.Close()

	n, err := h.srv.ReconcileStaleRunningSessions(ctx, 15*time.Second)
	if err != nil {
		t.Fatalf("ReconcileStaleRunningSessions (other lease): %v", err)
	}
	if n != 0 {
		t.Fatalf("recovered = %d, want 0 when another lease is active for same session (S9)", n)
	}
	st, lease, acpRef, prefix := querySessionRefs(sessOtherLease.ID)
	if st != "waiting_exec" || lease.String != "stale-lease" || acpRef.String != "acp-keep" || prefix.String != "sha-keep" {
		t.Fatalf("sessOtherLease mutated = (%q, %v, %v, %v)", st, lease, acpRef, prefix)
	}
	select {
	case ev := <-sub.C():
		if ev.SessionID == sessOtherLease.ID && strings.Contains(ev.Payload, `"reconciled_idle"`) {
			t.Fatalf("unexpected reconciled_idle event for protected session: %+v", ev)
		}
	default:
	}

	// 2. 5-tuple CAS mismatch when execution_lease_id changes under identical updated_at/turn_count -> 0 recovered (S9).
	sessLeaseSwap := h.createSession("lease swap cas", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'lease-old', acp_session_ref = 'acp-swap', frozen_prefix_sha256 = 'sha-swap', turn_count = 1, updated_at = ? WHERE id = ?;`,
		t0.Unix(), sessLeaseSwap.ID)
	release := h.srv.acquireSessionTransition(sessLeaseSwap.ID)
	type recRes struct {
		n   int
		err error
	}
	doneCh := make(chan recRes, 1)
	go func() {
		rn, rerr := h.srv.ReconcileStaleRunningSessions(ctx, 15*time.Second)
		doneCh <- recRes{n: rn, err: rerr}
	}()
	for {
		h.srv.coordinator().mu.Lock()
		g := h.srv.coordinator().guards[sessLeaseSwap.ID]
		refs := 0
		if g != nil {
			refs = g.refs
		}
		h.srv.coordinator().mu.Unlock()
		if refs >= 2 {
			break
		}
		runtime.Gosched()
	}
	mustExec(`UPDATE sessions SET execution_lease_id = 'lease-new' WHERE id = ?;`, sessLeaseSwap.ID)
	release()
	res := <-doneCh
	if res.err != nil {
		t.Fatalf("ReconcileStaleRunningSessions (lease swap): %v", res.err)
	}
	if res.n != 0 {
		t.Fatalf("recovered = %d, want 0 on 5-tuple lease CAS mismatch (S9)", res.n)
	}
	st, lease, acpRef, prefix = querySessionRefs(sessLeaseSwap.ID)
	if st != "waiting_exec" || lease.String != "lease-new" || acpRef.String != "acp-swap" || prefix.String != "sha-swap" {
		t.Fatalf("sessLeaseSwap mutated = (%q, %v, %v, %v)", st, lease, acpRef, prefix)
	}

	// 3. Confirmed orphan clears execution_lease_id, acp_session_ref, and frozen_prefix_sha256.
	sessOrphan := h.createSession("orphan clears acp refs", "act", false)
	mustExec(`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'dead-lease', acp_session_ref = 'acp-stale', frozen_prefix_sha256 = 'sha-stale', turn_count = 1, updated_at = ? WHERE id = ?;`,
		t0.Unix(), sessOrphan.ID)
	// Remove sessLeaseSwap from waiting_exec so only sessOrphan is recovered.
	mustExec(`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL WHERE id = ?;`, sessLeaseSwap.ID)

	n, err = h.srv.ReconcileStaleRunningSessions(ctx, 15*time.Second)
	if err != nil {
		t.Fatalf("ReconcileStaleRunningSessions (orphan): %v", err)
	}
	if n != 1 {
		t.Fatalf("recovered = %d, want 1", n)
	}
	st, lease, acpRef, prefix = querySessionRefs(sessOrphan.ID)
	if st != "idle" || lease.Valid || acpRef.Valid || prefix.Valid {
		t.Fatalf("sessOrphan after recovery = (state=%q, lease=%v, acpRef=%v, prefix=%v), want (idle, NULL, NULL, NULL)",
			st, lease, acpRef, prefix)
	}
}

// TestStartAttentionReconcilerPropagatesBgCtxCancel verifies that Server shutdown (s.bgCtx
// cancellation) propagates immediately into an in-progress ReconcileStaleRunningSessions
// call even when StartAttentionReconciler was passed context.Background().
func TestStartAttentionReconcilerPropagatesBgCtxCancel(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_510_000, 0)
	fakeClock := config.NewFakeClock(t0)
	var (
		errMu   sync.Mutex
		repErrs []error
	)
	h := newDispatchHarness(t, dispatchHarnessOpts{
		clock: fakeClock,
		onError: func(err error) {
			errMu.Lock()
			repErrs = append(repErrs, err)
			errMu.Unlock()
		},
	})
	ctx := context.Background()
	sess := h.createSession("reconciler bgCtx cancel", "act", false)
	if _, err := h.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'running', turn_count = 1, updated_at = ? WHERE id = ?;`,
		t0.Unix(), sess.ID,
	); err != nil {
		t.Fatalf("seed sess: %v", err)
	}

	release := h.srv.acquireSessionTransition(sess.ID)
	defer release()

	h.srv.StartAttentionReconciler(context.Background(), 30*time.Second, 15*time.Second)
	fakeClock.Advance(30 * time.Second)

	// Wait until the reconciler is blocked inside WithTransition waiting on sess.ID.
	for {
		h.srv.coordinator().mu.Lock()
		g := h.srv.coordinator().guards[sess.ID]
		refs := 0
		if g != nil {
			refs = g.refs
		}
		h.srv.coordinator().mu.Unlock()
		if refs >= 2 {
			break
		}
		runtime.Gosched()
	}

	// Cancel server background context while the transition guard is still held:
	// StartAttentionReconciler must propagate cancellation into WithTransition and exit.
	h.srv.bgCancel()
	waitDone := make(chan struct{})
	go func() {
		h.srv.bgWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAttentionReconciler did not exit after s.bgCtx cancellation while blocked in WithTransition")
	}
	release()

	if got := h.queryAttentionState(sess.ID); got != "running" {
		t.Fatalf("attention_state after bgCtx cancel = %q, want untouched running (S9)", got)
	}
	errMu.Lock()
	gotErrs := append([]error(nil), repErrs...)
	errMu.Unlock()
	if len(gotErrs) != 0 {
		t.Fatalf("reported errors on bgCtx cancel = %v, want 0", gotErrs)
	}
}

// TestSessionCoordinatorCanceledContextDeterministic verifies that WithTransition and
// LockSessionMutationContext deterministically reject an already-canceled context even when
// the semaphore slot is uncontended.
func TestSessionCoordinatorCanceledContextDeterministic(t *testing.T) {
	t.Parallel()
	c := newSessionCoordinator()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	fnCalls := 0
	for i := 0; i < 32; i++ {
		if err := c.WithTransition(canceledCtx, "sess-canceled", func(context.Context) error {
			fnCalls++
			return nil
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("iter %d WithTransition(canceled) = %v, want context.Canceled", i, err)
		}
		if rel, err := c.LockSessionMutationContext(canceledCtx, "sess-canceled"); !errors.Is(err, context.Canceled) || rel != nil {
			if rel != nil {
				rel()
			}
			t.Fatalf("iter %d LockSessionMutationContext(canceled) = (%v, %v), want (nil, context.Canceled)", i, rel != nil, err)
		}
	}
	if fnCalls != 0 {
		t.Fatalf("WithTransition fn calls = %d, want 0 (S9)", fnCalls)
	}
	if got := c.TransitionGuardCount(); got != 0 {
		t.Fatalf("TransitionGuardCount = %d, want 0", got)
	}
	if got := c.MutationGuardCount(); got != 0 {
		t.Fatalf("MutationGuardCount = %d, want 0", got)
	}
}

// TestPreSpawnEarlyReturnOrderingAndSuccessorGuard verifies that dispatchTurnAsync's
// pre-spawn cancellation path calls finishActiveDispatch before the DB idle UPDATE and does
// not clobber a successor dispatch that already took ownership of the session.
func TestPreSpawnEarlyReturnOrderingAndSuccessorGuard(t *testing.T) {
	// Not t.Parallel(): modifies package-global preSpawnTurnHook.
	t.Run("finishes_dispatch_before_turn_idle_publish", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("pre-spawn ordering", "act", false)
		sub := h.bus.Subscribe(32)
		defer sub.Close()

		activeOnTurnIdle := make(chan bool, 1)
		go func() {
			for ev := range sub.C() {
				if ev.SessionID == sess.ID && ev.Kind == "session_updated" && strings.Contains(ev.Payload, `"turn_idle"`) {
					activeOnTurnIdle <- h.srv.hasActiveDispatch(sess.ID)
					return
				}
			}
		}()

		hookFn := func(sid string) {
			if sid == sess.ID {
				if d := h.srv.coordinator().ActiveDispatch(sid); d != nil {
					d.cancel()
				}
			}
		}
		preSpawnTurnHook.Store(&hookFn)
		t.Cleanup(func() { preSpawnTurnHook.Store(nil) })

		if st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{
			"content": "pre-spawn cancel ordering", "delivery": "send",
		}); st != http.StatusAccepted {
			t.Fatalf("send status=%d body=%s", st, string(raw))
		}
		h.srv.bgWG.Wait()

		select {
		case wasActive := <-activeOnTurnIdle:
			if wasActive {
				t.Fatal("hasActiveDispatch was still true when turn_idle published")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn_idle event")
		}
		if got := h.queryAttentionState(sess.ID); got != "idle" {
			t.Fatalf("attention_state = %q, want idle", got)
		}
	})

	t.Run("does_not_clobber_successor_dispatch", func(t *testing.T) {
		h := newDispatchHarness(t, dispatchHarnessOpts{})
		sess := h.createSession("pre-spawn successor guard", "act", false)
		ctx := context.Background()
		if _, err := h.store.Writer().ExecContext(ctx,
			`UPDATE sessions SET attention_state = 'running', turn_count = 1 WHERE id = ?;`, sess.ID,
		); err != nil {
			t.Fatalf("seed running: %v", err)
		}
		row, err := h.srv.loadSessionRow(ctx, sess.ID)
		if err != nil {
			t.Fatalf("loadSessionRow: %v", err)
		}

		sub := h.bus.Subscribe(32)
		defer sub.Close()

		var succ *activeDispatch
		hookFn := func(sid string) {
			if sid == sess.ID {
				// Registering a successor cancels the older dispatch's turnCtx and installs succ.
				_, succ = h.srv.registerActiveDispatch(sid)
			}
		}
		preSpawnTurnHook.Store(&hookFn)
		t.Cleanup(func() { preSpawnTurnHook.Store(nil) })

		h.srv.dispatchTurnAsync(row, "superseded prompt", nil)
		defer func() {
			if succ != nil {
				h.srv.finishActiveDispatch(sess.ID, succ)
			}
		}()

		if succ == nil {
			t.Fatal("preSpawnTurnHook did not install successor dispatch")
		}
		if got := h.srv.coordinator().ActiveDispatch(sess.ID); got != succ {
			t.Fatalf("ActiveDispatch = %p, want successor %p", got, succ)
		}
		if got := h.queryAttentionState(sess.ID); got != "running" {
			t.Fatalf("attention_state = %q, want running (must not clobber successor)", got)
		}
		select {
		case ev := <-sub.C():
			if ev.SessionID == sess.ID && strings.Contains(ev.Payload, `"turn_idle"`) {
				t.Fatalf("unexpected turn_idle event when successor dispatch owns session: %+v", ev)
			}
		default:
		}
	})
}

// TestHandleStopSessionClearsACPRefWhenWaitingExecRacesToIdle verifies that if a detached
// executor finishes waiting_exec -> idle during stopSessionResources, handleStopSession
// still clears stale acp_session_ref and frozen_prefix_sha256 on the idle row.
func TestHandleStopSessionClearsACPRefWhenWaitingExecRacesToIdle(t *testing.T) {
	t.Parallel()
	var h *dispatchHarness
	stubBackend := &stubActiveLeaseBackend{
		active: map[string]string{},
		onStop: func(sessionID string) {
			// Simulate detached LocalExecutor racing waiting_exec -> idle without clearing ACP refs.
			if _, err := h.store.Writer().ExecContext(context.Background(),
				`UPDATE sessions SET attention_state = 'idle', execution_lease_id = NULL WHERE id = ? AND attention_state = 'waiting_exec';`,
				sessionID,
			); err != nil {
				t.Errorf("simulate waiting_exec -> idle race: %v", err)
			}
		},
	}
	h = newDispatchHarness(t, dispatchHarnessOpts{
		backendFactory: func(*db.Store, *notify.EventBus) gate.ExecutionBackend {
			return stubBackend
		},
	})
	ctx := context.Background()
	sess := h.createSession("stop race clears acp refs", "act", false)
	if _, err := h.store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'waiting_exec', execution_lease_id = 'lease-race', acp_session_ref = 'acp-stale', frozen_prefix_sha256 = 'sha-stale' WHERE id = ?;`,
		sess.ID,
	); err != nil {
		t.Fatalf("seed waiting_exec: %v", err)
	}

	st, raw := h.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("POST /stop status=%d body=%s", st, string(raw))
	}
	var (
		state  string
		acpRef sql.NullString
		prefix sql.NullString
	)
	if err := h.store.Reader().QueryRowContext(ctx,
		`SELECT attention_state, acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sess.ID,
	).Scan(&state, &acpRef, &prefix); err != nil {
		t.Fatalf("query post-stop row: %v", err)
	}
	if state != "idle" || acpRef.Valid || prefix.Valid {
		t.Fatalf("post-stop row = (state=%q, acpRef=%v, prefix=%v), want (idle, NULL, NULL)", state, acpRef, prefix)
	}
}
