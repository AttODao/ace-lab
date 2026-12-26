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
