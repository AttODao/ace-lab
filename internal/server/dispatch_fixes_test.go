package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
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
