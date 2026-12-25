package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
)

var fakeACPBinPath string

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "ace-fake-acp-bin-*")
	if err != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "mkdtemp: %v\n", err); werr != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
	binPath := filepath.Join(tmpDir, "ace-fake-acp")
	build := exec.Command("go", "build", "-o", binPath, "../../cmd/ace-fake-acp")
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		if rerr := os.RemoveAll(tmpDir); rerr != nil {
			if _, werr := fmt.Fprintf(os.Stderr, "remove tmpDir: %v\n", rerr); werr != nil {
				os.Exit(2)
			}
		}
		if _, werr := fmt.Fprintf(os.Stderr, "build ace-fake-acp: %v\n", err); werr != nil {
			os.Exit(2)
		}
		os.Exit(1)
	}
	fakeACPBinPath = binPath
	code := m.Run()
	if err := os.RemoveAll(tmpDir); err != nil {
		if _, werr := fmt.Fprintf(os.Stderr, "cleanup tmpDir: %v\n", err); werr != nil {
			os.Exit(2)
		}
	}
	os.Exit(code)
}

func newIsolatedEnv(t *testing.T) (base, runtimeDir, worktree string) {
	t.Helper()
	base = t.TempDir()
	// Keep runtimeDir short so Unix domain sockets stay <= 104 bytes (SUN_LEN).
	runtimeDir, err := os.MkdirTemp("", "acert-")
	if err != nil {
		t.Fatalf("mkdtemp runtime: %v", err)
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatalf("chmod runtime: %v", err)
	}
	t.Cleanup(func() {
		if rerr := os.RemoveAll(runtimeDir); rerr != nil {
			t.Errorf("remove runtimeDir: %v", rerr)
		}
	})
	worktree = filepath.Join(base, "wt")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	return base, runtimeDir, worktree
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "test@example.invalid")
	run("config", "user.name", "ace-test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
}

func openACPStore(t *testing.T, base string, clock config.Clock) (*db.Store, *blobs.Store) {
	t.Helper()
	bs, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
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
	return store, bs
}

func seedSessionRow(t *testing.T, store *db.Store, sessionID, worktree string, now int64) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, ?, 'web', ?, 'fake-acp', 'fake-model', 'standard', ?);`,
		sessionID, "Session "+sessionID, worktree, now,
	); err != nil {
		t.Fatalf("seed session %s: %v", sessionID, err)
	}
}

func defaultProfile() config.ModelBehaviorProfile {
	var p config.ModelBehaviorProfile
	p.ProfileID = "standard"
	p.EditStrategy.Mode = "fuzzy_4stage"
	p.EditStrategy.MaxSingleEditLines = 50
	p.ToolPreset.Preset = "standard"
	p.ToolPreset.ToolOutputMaxLines = 40
	p.ContextPolicy.PruneAfterTurns = 3
	p.ContextPolicy.HandoffThresholdPct = 70
	p.ContextPolicy.MaxActiveSkills = 3
	p.EnginePassthrough.ReasoningTraceMode = "preserve_all"
	p.EnginePassthrough.CacheHintMode = "implicit_prefix"
	p.EnginePassthrough.ForceToolChoiceAuto = true
	p.EnginePassthrough.DisableNativeTools = true
	p.WorkflowPolicy.MaxSameErrorBeforeReplan = 2
	return p
}

func readCaptureEntries(t *testing.T, path string) []map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var out []map[string]json.RawMessage
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal capture line: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func readPIDFile(t *testing.T, path string) []int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pidfile %s: %v", path, err)
	}
	var pids []int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(line))
		if perr != nil {
			t.Fatalf("parse pid %q: %v", line, perr)
		}
		pids = append(pids, pid)
	}
	return pids
}

func requireEventuallyESRCH(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pid %d still alive after %s (last kill(0) err=%v)", pid, timeout, err)
		case <-ticker.C:
		}
	}
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestFrozenSessionNewWireFormatLexicographicMCPAndLayerBPassthrough(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	prof := defaultProfile()
	ptFile := filepath.Join(runtimeDir, "engine-passthrough.json")
	spec := config.EngineSpec{
		Command:                    fakeACPBinPath,
		SupportsSystemPromptAppend: true,
		SupportsNativeToolDisable:  true,
		PassthroughConfigPath:      ptFile,
	}

	// Verify AuditEnginePassthrough passes cleanly.
	audit := AuditEnginePassthrough(spec, prof)
	if !audit.Passed || len(audit.Warnings) != 0 {
		t.Fatalf("AuditEnginePassthrough = %+v, want Passed with 0 warnings", audit)
	}

	// Pass shuffled MCP servers across 10 session/new calls and verify ["ace","alpha","zeta"]
	// plus bit-identical frozen_prefix_sha256 across all 10 runs.
	var firstHash string
	for run := 0; run < 10; run++ {
		sid := fmt.Sprintf("s-wire-%d", run)
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		capFile := filepath.Join(base, fmt.Sprintf("cap-%d.jsonl", run))
		sSpec := spec
		sSpec.Args = []string{"--capture-file", capFile}

		var extras []MCPServerSpec
		if run%2 == 0 {
			extras = []MCPServerSpec{
				{Name: "zeta", Command: "/bin/zeta", Args: []string{"--z"}, Env: []EnvPair{{Name: "Z_B", Value: "2"}, {Name: "Z_A", Value: "1"}}},
				{Name: "alpha", Command: "/bin/alpha", Args: []string{"--a"}, Env: []EnvPair{{Name: "A_B", Value: "2"}, {Name: "A_A", Value: "1"}}},
			}
		} else {
			extras = []MCPServerSpec{
				{Name: "alpha", Command: "/bin/alpha", Args: []string{"--a"}, Env: []EnvPair{{Name: "A_A", Value: "1"}, {Name: "A_B", Value: "2"}}},
				{Name: "zeta", Command: "/bin/zeta", Args: []string{"--z"}, Env: []EnvPair{{Name: "Z_A", Value: "1"}, {Name: "Z_B", Value: "2"}}},
			}
		}

		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       sid,
			EngineID:        "fake-acp",
			EngineSpec:      sSpec,
			ModelID:         "model-a",
			RoleID:          config.RoleImplementer,
			Profile:         prof,
			WorktreePath:    worktree,
			StaticPrefix:    "FROZEN-SYSTEM-PREFIX",
			ExtraMCPServers: extras,
			ACECommand:      "/abs/bin/ace-lab",
			IPCSock:         filepath.Join(runtimeDir, "ipc.sock"),
			IPCToken:        "tok123",
			RuntimeDir:      runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "hello wire",
		})
		if err != nil {
			t.Fatalf("RunTurn %d: %v", run, err)
		}
		if err := mgr.StopSession(ctx, sid); err != nil {
			t.Fatalf("StopSession %d: %v", run, err)
		}

		if run == 0 {
			firstHash = res.FrozenPrefixSHA256
			if len(firstHash) != 64 {
				t.Fatalf("frozen_prefix_sha256 length = %d, want 64", len(firstHash))
			}
		} else if res.FrozenPrefixSHA256 != firstHash {
			t.Fatalf("run %d frozen_prefix_sha256 = %s, want %s", run, res.FrozenPrefixSHA256, firstHash)
		}

		// Verify DB persisted frozen_prefix_sha256 matches.
		var dbHash string
		if err := store.Reader().QueryRowContext(ctx, `SELECT frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sid).Scan(&dbHash); err != nil {
			t.Fatalf("query db frozen_prefix_sha256: %v", err)
		}
		if dbHash != firstHash {
			t.Fatalf("db frozen_prefix_sha256 = %s, want %s", dbHash, firstHash)
		}

		// Verify wire frames on run 0 and run 9.
		if run == 0 || run == 9 {
			// Also verify session/cancel Notification (no id) deterministically over stdin EOF
			// without racing SIGTERM against ace-fake-acp's capture file write.
			cancelCapFile := filepath.Join(base, fmt.Sprintf("cancel-cap-%d.jsonl", run))
			cw, cerr := SpawnWorker(WorkerConfig{
				Command: fakeACPBinPath,
				Args:    []string{"--capture-file", cancelCapFile},
				Cwd:     worktree,
				Env:     WorkerIPCEnv(filepath.Join(runtimeDir, "ipc.sock"), "tok123", sid, filepath.Join(runtimeDir, "steer")),
			})
			if cerr != nil {
				t.Fatalf("SpawnWorker for cancel check: %v", cerr)
			}
			if _, ierr := cw.Initialize(ctx); ierr != nil {
				t.Fatalf("cancel worker Initialize: %v", ierr)
			}
			csid, serr := cw.SessionNew(ctx, worktree, nil, "", false)
			if serr != nil {
				t.Fatalf("cancel worker SessionNew: %v", serr)
			}
			if cerr := cw.SendCancelNotification(csid); cerr != nil {
				t.Fatalf("SendCancelNotification: %v", cerr)
			}
			cw.closeStdinOnce()
			<-cw.WaitDone()

			cancelEntries := readCaptureEntries(t, cancelCapFile)
			var sawCancelFrame bool
			for _, cent := range cancelEntries {
				var kind string
				if err := json.Unmarshal(cent["kind"], &kind); err != nil || kind != "wire_in" {
					continue
				}
				var msg WireMessage
				if err := json.Unmarshal(cent["msg"], &msg); err != nil {
					t.Fatalf("decode cancel wire msg: %v", err)
				}
				if msg.Method == "session/cancel" {
					sawCancelFrame = true
					if len(bytes.TrimSpace(msg.ID)) != 0 {
						t.Fatalf("session/cancel MUST be a notification with no id, got id=%s", string(msg.ID))
					}
					if bytes.Contains(cent["msg"], []byte(`"id"`)) {
						t.Fatalf("session/cancel wire JSON must omit id key entirely: %s", string(cent["msg"]))
					}
				}
			}
			if !sawCancelFrame {
				t.Fatalf("run %d missing session/cancel notification frame", run)
			}

			entries := readCaptureEntries(t, capFile)
			var sawInit, sawNew, sawPrompt bool
			for _, ent := range entries {
				var kind string
				if err := json.Unmarshal(ent["kind"], &kind); err != nil {
					t.Fatalf("decode capture kind: %v", err)
				}
				if kind == "process_start" {
					var envs []string
					if err := json.Unmarshal(ent["env"], &envs); err != nil {
						t.Fatalf("decode capture env: %v", err)
					}
					envMap := make(map[string]string, len(envs))
					for _, kv := range envs {
						if k, v, ok := strings.Cut(kv, "="); ok {
							envMap[k] = v
						}
					}
					if envMap["ACE_PASSTHROUGH_REASONING_TRACE_MODE"] != "preserve_all" ||
						envMap["ACE_PASSTHROUGH_CACHE_HINT_MODE"] != "implicit_prefix" ||
						envMap["ACE_PASSTHROUGH_FORCE_TOOL_CHOICE_AUTO"] != "true" ||
						envMap["ACE_PASSTHROUGH_DISABLE_NATIVE_TOOLS"] != "true" ||
						envMap["ACE_LAB_PASSTHROUGH_CONFIG"] != ptFile {
						t.Fatalf("unexpected Layer B passthrough env: %v", envMap)
					}
					continue
				}
				var msg WireMessage
				if err := json.Unmarshal(ent["msg"], &msg); err != nil {
					t.Fatalf("decode wire msg: %v", err)
				}
				switch msg.Method {
				case "initialize":
					sawInit = true
					var p InitializeParams
					if err := json.Unmarshal(msg.Params, &p); err != nil {
						t.Fatalf("decode initialize params: %v", err)
					}
					if p.ProtocolVersion != 1 || p.ClientInfo.Name != "ace-lab" {
						t.Fatalf("initialize params = %+v", p)
					}
				case "session/new":
					sawNew = true
					var p SessionNewParams
					if err := json.Unmarshal(msg.Params, &p); err != nil {
						t.Fatalf("decode session/new params: %v", err)
					}
					var names []string
					for _, srv := range p.MCPServers {
						names = append(names, srv.Name)
					}
					wantNames := []string{"ace", "alpha", "zeta"}
					if !reflect.DeepEqual(names, wantNames) {
						t.Fatalf("mcpServers order = %v, want %v", names, wantNames)
					}
					if p.MCPServers[0].Command != "/abs/bin/ace-lab" {
						t.Fatalf("ace command = %q", p.MCPServers[0].Command)
					}
					if p.Meta == nil {
						t.Fatalf("expected _meta.antigravity.systemPrompt.append on session/new")
					}
					// Verify env pairs sorted deterministically.
					if p.MCPServers[1].Env[0].Name != "A_A" || p.MCPServers[1].Env[1].Name != "A_B" {
						t.Fatalf("alpha env unsorted: %+v", p.MCPServers[1].Env)
					}
				case "session/prompt":
					sawPrompt = true
					var p SessionPromptParams
					if err := json.Unmarshal(msg.Params, &p); err != nil {
						t.Fatalf("decode session/prompt params: %v", err)
					}
					if len(p.Prompt) != 1 || p.Prompt[0].Type != "text" {
						t.Fatalf("unexpected prompt blocks: %+v", p.Prompt)
					}
				}
			}
			if !sawInit || !sawNew || !sawPrompt {
				t.Fatalf("missing wire frames: init=%v new=%v prompt=%v", sawInit, sawNew, sawPrompt)
			}
		}
	}

	// Verify Layer B passthrough file contents.
	ptBytes, err := os.ReadFile(ptFile)
	if err != nil {
		t.Fatalf("read passthrough config: %v", err)
	}
	var pt PassthroughPayload
	if err := json.Unmarshal(ptBytes, &pt); err != nil {
		t.Fatalf("decode passthrough config: %v", err)
	}
	if pt.ReasoningTraceMode != "preserve_all" || pt.CacheHintMode != "implicit_prefix" ||
		!pt.ForceToolChoiceAuto || !pt.DisableNativeTools || !pt.EngineSupportsNativeToolDisabl {
		t.Fatalf("unexpected passthrough payload: %+v", pt)
	}
}

func TestAppendOnlySystemStateDeltaAndUnattendedAutonomousDecisions(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-delta-1"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	if err := store.UpsertCheckpoint(ctx, db.CheckpointRecord{
		SessionID:     sid,
		TurnSeq:       2,
		UserPromptRaw: "turn 2",
		CreatedAt:     time.Now().Unix(),
	}); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}

	// Middleware server proves PrePrompt/PostResponse execute cleanly.
	var mwHits atomic.Int32
	mwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mwHits.Add(1)
		var req struct {
			Stage string `json:"stage"`
			Text  string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode mw req: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("close mw req body: %v", cerr)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{
			"text": req.Text + " [mw:" + req.Stage + "]",
		}); err != nil {
			t.Errorf("encode mw resp: %v", err)
		}
	}))
	defer mwSrv.Close()
	mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "test-mw",
		Kind:     "http_json",
		Endpoint: mwSrv.URL,
		Stage:    "both",
		TimeoutS: 5,
		FailOpen: false,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec: %v", err)
	}

	prof := defaultProfile()
	prof.PromptOverlay.DynamicTailReanchor = "Reanchor worktree={worktree_path}"
	prof.WorkflowPolicy.Middleware = []string{"test-mw"}

	rules := []knowledge.RuleDoc{
		{Name: "ui-rule", Paths: []string{"web/**"}, Body: "Check contrast >= 4.5:1."},
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithMiddlewareChain(NewMiddlewareChain(mw)),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      sid,
		EngineID:       "fake-acp",
		EngineSpec:     config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        prof,
		WorktreePath:   worktree,
		StaticPrefix:   "STATIC-V1",
		Mode:           "act",
		KnowledgeRules: rules,
		RuntimeDir:     runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	t1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      1,
		UserPrompt:   "first turn",
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if mgr.SessionNewCount() != 1 {
		t.Fatalf("SessionNewCount after Turn 1 = %d, want 1", mgr.SessionNewCount())
	}

	// Switch to ask_plan, toggle unattended mode, touch web/** to trigger Tier 1 rule.
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode: %v", err)
	}
	if err := mgr.SetUnattendedMode(sid, true); err != nil {
		t.Fatalf("SetUnattendedMode: %v", err)
	}
	t2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      2,
		UserPrompt:   "[FAKE:AUTONOMOUS_DECISION]",
		TouchedPaths: []string{"web/app.css"},
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if mgr.SessionNewCount() != 1 {
		t.Fatalf("session/new re-called on Turn 2: count=%d, want 1", mgr.SessionNewCount())
	}
	if t2.FrozenPrefixSHA256 != t1.FrozenPrefixSHA256 {
		t.Fatalf("frozen_prefix_sha256 changed: %s -> %s", t1.FrozenPrefixSHA256, t2.FrozenPrefixSHA256)
	}
	if !strings.Contains(t2.PromptSent, "<system-state-delta") ||
		!strings.Contains(t2.PromptSent, "Mode switched to ask_plan") ||
		!strings.Contains(t2.PromptSent, "Check contrast >= 4.5:1.") ||
		!strings.Contains(t2.PromptSent, `mode="unattended"`) ||
		!strings.Contains(t2.PromptSent, "<reanchor>\nReanchor worktree="+worktree) {
		t.Fatalf("Turn 2 prompt missing state_delta/unattended/reanchor:\n%s", t2.PromptSent)
	}
	if !strings.Contains(t2.AssistantText, "[mw:post_response]") || mwHits.Load() != 4 {
		t.Fatalf("middleware hits = %d, text = %q, want 4 hits & post_response tag", mwHits.Load(), t2.AssistantText)
	}
	if len(t2.AutonomousDecisions) != 1 || t2.AutonomousDecisions[0].Topic != "logging" {
		t.Fatalf("unexpected autonomous decisions: %+v", t2.AutonomousDecisions)
	}

	var decJSON string
	if err := store.Reader().QueryRowContext(ctx, `SELECT autonomous_decisions_json FROM checkpoints WHERE session_id = ? AND turn_seq = 2;`, sid).Scan(&decJSON); err != nil {
		t.Fatalf("query autonomous_decisions_json: %v", err)
	}
	if !strings.Contains(decJSON, `"topic":"logging"`) {
		t.Fatalf("persisted autonomous_decisions_json = %q, missing logging decision", decJSON)
	}
	var deltaCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta';`, sid).Scan(&deltaCount); err != nil {
		t.Fatalf("count state_delta events: %v", err)
	}
	if deltaCount != 1 {
		t.Fatalf("state_delta event count = %d, want 1", deltaCount)
	}

	// Verify NormalizeErrorFingerprint + max_same_error_before_replan=2.
	fp1 := NormalizeErrorFingerprint("2026-12-25T10:00:01Z \x1b[31mERROR\x1b[0m "+worktree+"/a.go:42:7 ptr=0xdeadbeef", worktree)
	fp2 := NormalizeErrorFingerprint("2026-12-25T10:05:99Z ERROR "+worktree+"/a.go:108:2 ptr=0xcafebabe", worktree)
	if fp1 != fp2 || len(fp1) != 16 {
		t.Fatalf("fingerprints did not normalize identically: %q vs %q", fp1, fp2)
	}
	trig1, _, err := mgr.RecordTurnError(sid, "2026-12-25T10:00:01Z boom "+worktree+"/a.go:10", worktree)
	if err != nil || trig1 {
		t.Fatalf("first error trigger = (%v, %v), want (false, nil)", trig1, err)
	}
	trig2, _, err := mgr.RecordTurnError(sid, "2026-12-25T10:01:02Z boom "+worktree+"/a.go:99", worktree)
	if err != nil || !trig2 {
		t.Fatalf("second identical error trigger = (%v, %v), want (true, nil)", trig2, err)
	}
}

func TestSessionForkReuseVsCleanReviewerIsolation(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	seedSessionRow(t, store, "parent", worktree, time.Now().Unix())
	seedSessionRow(t, store, "reviewer", worktree, time.Now().Unix())

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	prof := defaultProfile()
	parentCfg := SessionConfig{
		SessionID:    "parent",
		EngineID:     "fake-acp",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSessionFork: true, SupportsSystemPromptAppend: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}
	if err := mgr.RegisterSession(parentCfg); err != nil {
		t.Fatalf("RegisterSession parent: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "parent", TurnSeq: 1, UserPrompt: "warm prefix"}); err != nil {
		t.Fatalf("parent turn: %v", err)
	}
	newBeforeFork := mgr.SessionNewCount()
	forkedSID, err := mgr.SpawnReadOnlySubtask(ctx, "parent", "subtask-ro")
	if err != nil {
		t.Fatalf("SpawnReadOnlySubtask: %v", err)
	}
	if !strings.HasPrefix(forkedSID, "fake-fork-sid-") || mgr.ForkCount() != 1 || mgr.SessionNewCount() != newBeforeFork {
		t.Fatalf("fork result = (%s, forkCount=%d, newCount=%d)", forkedSID, mgr.ForkCount(), mgr.SessionNewCount())
	}
	childMS, err := mgr.getSession("subtask-ro")
	if err != nil {
		t.Fatalf("getSession subtask-ro: %v", err)
	}
	childMS.mu.Lock()
	childMode := childMS.cfg.Profile.EditStrategy.Mode
	childPolMode := childMS.cfg.PolicyContext.EditStrategyMode
	childMS.mu.Unlock()
	if childMode != "read_only" || childPolMode != "read_only" {
		t.Fatalf("subtask not enforced read_only: profile=%q policy=%q", childMode, childPolMode)
	}

	// Clean reviewer session MUST call fresh session/new and leave ForkCount unchanged.
	revCfg := parentCfg
	revCfg.SessionID = "reviewer"
	revCfg.RoleID = config.RoleReviewer
	revSID, err := mgr.SpawnReviewerSession(ctx, revCfg)
	if err != nil {
		t.Fatalf("SpawnReviewerSession: %v", err)
	}
	if !strings.HasPrefix(revSID, "fake-acp-sid-") || mgr.ForkCount() != 1 || mgr.SessionNewCount() != newBeforeFork+1 {
		t.Fatalf("reviewer isolation failed: revSID=%s forkCount=%d newCount=%d", revSID, mgr.ForkCount(), mgr.SessionNewCount())
	}
}

func TestMidTurnSteerPreInvocationHookAddDirAndSidecarLockVsQueueFallback(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	initGitRepo(t, worktree)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	// Engine A: supports_mid_turn_steer = true via --add-dir .agents/hooks.json + sidecar .queue.lock.
	sidA := "s-steer-a"
	seedSessionRow(t, store, sidA, worktree, time.Now().Unix())
	readyCh := make(chan struct{}, 1)
	capFile := filepath.Join(base, "steer-cap.jsonl")
	steerDir := filepath.Join(runtimeDir, "steer")

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sidA,
		EngineID:  "fake-a",
		EngineSpec: config.EngineSpec{
			Command:                fakeACPBinPath,
			Args:                   []string{"--capture-file", capFile},
			SupportsMidTurnSteer:   true,
			SupportsPreToolUseHook: true,
		},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		ACECommand:     fakeACPBinPath,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		IPCSock:        filepath.Join(runtimeDir, "ipc.sock"),
		IPCToken:       "tok-steer",
		RuntimeDir:     runtimeDir,
		SteerDir:       steerDir,
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				if ev.Kind == "fake_ready" && ev.Ready == "wait_steer" {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession A: %v", err)
	}

	turnDone := make(chan struct {
		res TurnResult
		err error
	}, 1)
	go func() {
		r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sidA, TurnSeq: 1, UserPrompt: "[FAKE:WAIT_STEER]"})
		turnDone <- struct {
			res TurnResult
			err error
		}{r, e}
	}()

	<-readyCh

	// Verify git worktree stays 100% clean (zero .agents/ files polluting worktree!).
	gitCmd := exec.Command("git", "status", "--porcelain")
	gitCmd.Dir = worktree
	gitOut, err := gitCmd.Output()
	if err != nil {
		t.Fatalf("git status --porcelain: %v", err)
	}
	if strings.TrimSpace(string(gitOut)) != "" {
		t.Fatalf("worktree polluted by hooks: %q", string(gitOut))
	}

	// Verify worker cmd.Env received ACE_LAB_* env vars.
	entries := readCaptureEntries(t, capFile)
	foundEnv := make(map[string]string)
	for _, ent := range entries {
		var kind string
		if err := json.Unmarshal(ent["kind"], &kind); err == nil && kind == "process_start" {
			var envs []string
			if uerr := json.Unmarshal(ent["env"], &envs); uerr != nil {
				t.Fatalf("decode env: %v", uerr)
			}
			for _, kv := range envs {
				if k, v, ok := strings.Cut(kv, "="); ok {
					foundEnv[k] = v
				}
			}
		}
	}
	for _, k := range []string{"ACE_LAB_IPC_SOCK", "ACE_LAB_IPC_TOKEN", "ACE_LAB_SESSION_ID", "ACE_LAB_STEER_DIR"} {
		if foundEnv[k] == "" {
			t.Fatalf("worker cmd.Env missing %s", k)
		}
	}

	deliv, err := mgr.Steer(ctx, sidA, "focus on sysfs")
	if err != nil || deliv.Mode != "steer" {
		t.Fatalf("Steer(A) = (%+v, %v), want mode=steer", deliv, err)
	}

	outA := <-turnDone
	if outA.err != nil {
		t.Fatalf("Turn A failed: %v", outA.err)
	}
	if !strings.Contains(outA.res.AssistantText, "[User mid-turn steer]: focus on sysfs") {
		t.Fatalf("Turn A missing steered text: %q", outA.res.AssistantText)
	}

	// Confirm persistent sidecar .queue.lock exists and .queue was unlinked by PreInvocation hook.
	safeSID := SanitizeSessionID(outA.res.ACPSessionID)
	qPath := filepath.Join(steerDir, safeSID+".queue")
	lPath := qPath + ".lock"
	if _, err := os.Stat(lPath); err != nil {
		t.Fatalf("sidecar lock %s missing: %v", lPath, err)
	}
	if _, err := os.Stat(qPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queue file %s should be unlinked after drain, stat err=%v", qPath, err)
	}

	// Engine B: supports_mid_turn_steer = false -> fallback to prompt_queue mode='queue'.
	sidB := "s-queue-b"
	seedSessionRow(t, store, sidB, worktree, time.Now().Unix())
	releaseFile := filepath.Join(base, "release-b")
	readyB := make(chan struct{}, 1)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sidB,
		EngineID:     "fake-b",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsMidTurnSteer: false},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				if ev.Kind == "fake_ready" && ev.Ready == "wait_release" {
					select {
					case readyB <- struct{}{}:
					default:
					}
				}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession B: %v", err)
	}
	turnBDone := make(chan error, 1)
	go func() {
		_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sidB, TurnSeq: 1, UserPrompt: "[FAKE:WAIT_RELEASE:" + releaseFile + "]"})
		turnBDone <- e
	}()
	<-readyB

	delivB, err := mgr.Steer(ctx, sidB, "do next")
	if err != nil || delivB.Mode != "queue" || delivB.QueueID == "" {
		t.Fatalf("Steer(B) = (%+v, %v), want mode=queue", delivB, err)
	}
	var qMode, qContent string
	if err := store.Reader().QueryRowContext(ctx, `SELECT mode, content FROM prompt_queue WHERE id = ?;`, delivB.QueueID).Scan(&qMode, &qContent); err != nil {
		t.Fatalf("query prompt_queue: %v", err)
	}
	if qMode != "queue" || qContent != "do next" {
		t.Fatalf("prompt_queue row = (%q, %q), want (queue, do next)", qMode, qContent)
	}
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}
	if err := <-turnBDone; err != nil {
		t.Fatalf("Turn B failed: %v", err)
	}

	nextPrompt, ok, err := mgr.DequeueNextPrompt(ctx, sidB)
	if err != nil || !ok || nextPrompt != "do next" {
		t.Fatalf("DequeueNextPrompt = (%q, %v, %v), want (do next, true, nil)", nextPrompt, ok, err)
	}
	t2B, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidB, TurnSeq: 2, UserPrompt: nextPrompt})
	if err != nil || !strings.Contains(t2B.AssistantText, "do next") {
		t.Fatalf("Turn 2 B = (%+v, %v), want echo of do next", t2B, err)
	}
}

func TestNativeShellDenyFatalPreToolGuard(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-pretool-1"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	prof := defaultProfile()
	prof.ToolPreset.NativeShellDenyFatal = true
	broker := policy.NewBroker(&config.DaemonConfig{})
	bus := notify.NewEventBus(16)
	mcpSrv := mcp.NewServer(store, bs, broker, mcp.WithEventPublisher(busAdapter{bus: bus}))
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	pctx := policy.SessionContext{
		SessionID:    sid,
		WorktreePath: worktree,
		Mode:         "act",
	}
	if err := mcpSrv.RegisterSession(sid, token, &mcp.SessionState{Policy: pctx, Profile: prof}); err != nil {
		t.Fatalf("mcpSrv.RegisterSession: %v", err)
	}

	sockPath := filepath.Join(runtimeDir, "ipc.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("close ipc listener: %v", cerr)
		}
	}()
	mux := http.NewServeMux()
	mux.Handle("/internal/ipc/mcp", mcpSrv.NewIPCHandler())
	mux.HandleFunc("POST "+PreToolUseIPCPath, NewPreToolUseIPCHandler(mcpSrv, func(id string) (policy.SessionContext, bool, bool) {
		if id != sid {
			return policy.SessionContext{}, false, false
		}
		return pctx, true, true
	}))
	httpSrv := &http.Server{Handler: mux}
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("ipc serve: %v", serr)
		}
	}()
	defer func() {
		if serr := httpSrv.Close(); serr != nil {
			t.Errorf("ipc http close: %v", serr)
		}
	}()

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus))
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "fake-native-deny",
		EngineSpec: config.EngineSpec{
			Command:                fakeACPBinPath,
			NativeShellDenyFatal:   true,
			SupportsPreToolUseHook: true,
		},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        prof,
		WorktreePath:   worktree,
		ACECommand:     fakeACPBinPath,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		IPCSock:        sockPath,
		IPCToken:       token,
		RuntimeDir:     runtimeDir,
		ExtraEnv:       []EnvPair{{Name: "ACE_FAKE_NATIVE_SHELL_DENY_FATAL", Value: "true"}},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "[FAKE:PRE_TOOL_NATIVE_SHELL]",
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if !strings.Contains(res.AssistantText, "denied(") || !strings.Contains(res.AssistantText, "from-ace-shell") {
		t.Fatalf("expected deny redirect -> ace_shell output, got %q", res.AssistantText)
	}
}

type busAdapter struct {
	bus *notify.EventBus
}

func (a busAdapter) Publish(ev mcp.EventNotification) {
	a.bus.Publish(notify.Event{
		Seq:       ev.Seq,
		SessionID: ev.SessionID,
		TurnSeq:   ev.TurnSeq,
		Kind:      ev.Kind,
		Summary:   ev.Summary,
		Payload:   ev.Payload,
	})
}

func TestACPCrashMidJSONLineEmptySuccessInlinePoisonStage1PruningAndStderrFlood(t *testing.T) {
	ctx := context.Background()

	// 1. Mid-JSON line truncation + exit 137 -> dirty file survives, retry #1 succeeds.
	t.Run("mid_json_exit_137_retry_once", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		initGitRepo(t, worktree)
		store, bs := openACPStore(t, base, config.RealClock{})
		sid := "s-crash-1"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, Args: []string{"--state-dir", filepath.Join(base, "state")}},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "[FAKE:MID_JSON_EXIT_137]"})
		if err != nil {
			t.Fatalf("expected recovery on retry #1, got err: %v", err)
		}
		if res.Retries != 1 || !strings.Contains(res.AssistantText, "recovered after mid-json crash") {
			t.Fatalf("unexpected result: %+v", res)
		}
		if !strings.Contains(res.PromptSent, "dirty.txt") {
			t.Fatalf("retry prompt missing git status --short of dirty.txt: %q", res.PromptSent)
		}
		dirtyBytes, err := os.ReadFile(filepath.Join(worktree, "dirty.txt"))
		if err != nil || string(dirtyBytes) != "surviving edit\n" {
			t.Fatalf("dirty.txt did not survive crash: (%q, %v)", string(dirtyBytes), err)
		}
	})

	// 1b. Two consecutive crashes transition session to errored (strict 1-retry cap).
	t.Run("double_crash_errored", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, config.RealClock{})
		sid := "s-crash-2"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "[FAKE:MID_JSON_EXIT_137_ALWAYS]"})
		if !errors.Is(err, ErrRetryLimitReached) {
			t.Fatalf("double crash err = %v, want ErrRetryLimitReached", err)
		}
		if mgr.SessionNewCount() != 2 {
			t.Fatalf("expected exactly 2 session/new calls (initial + 1 retry), got %d", mgr.SessionNewCount())
		}
		var state string
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, sid).Scan(&state); err != nil {
			t.Fatalf("query attention_state: %v", err)
		}
		if state != "errored" {
			t.Fatalf("attention_state = %q, want errored", state)
		}
	})

	// 2 & 3. Empty SUCCESS, -32603, and inline API error poison all recover on retry #1.
	for _, tc := range []struct {
		name      string
		directive string
		wantText  string
	}{
		{"empty_success", "[FAKE:EMPTY_SUCCESS_ONCE]", "recovered after empty success"},
		{"rpc_32603", "[FAKE:ERROR_-32603_ONCE]", "recovered after -32603"},
		{"inline_api_error", "[FAKE:INLINE_API_ERROR_ONCE]", "recovered after inline api error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, runtimeDir, worktree := newIsolatedEnv(t)
			store, bs := openACPStore(t, base, config.RealClock{})
			sid := "s-" + tc.name
			seedSessionRow(t, store, sid, worktree, time.Now().Unix())
			mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
			defer mgr.Shutdown(ctx)

			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     "fake",
				EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, Args: []string{"--state-dir", filepath.Join(base, "state")}},
				ModelID:      "m1",
				RoleID:       config.RoleImplementer,
				Profile:      defaultProfile(),
				WorktreePath: worktree,
				RuntimeDir:   runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession: %v", err)
			}
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: tc.directive})
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if res.Retries != 1 || !strings.Contains(res.AssistantText, tc.wantText) {
				t.Fatalf("%s result = %+v, want Retries=1 & %q", tc.name, res, tc.wantText)
			}
		})
	}

	// 4. Stage 1 Pruning exact boundary: 8 turns, prune_after_turns=3, currentTurn=9 -> turns 1..5 pruned, 6..8 verbatim.
	t.Run("stage1_pruning_boundary", func(t *testing.T) {
		base, _, _ := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, config.RealClock{})
		var turns []TurnRecord
		var lines60 []string
		for i := 1; i <= 60; i++ {
			lines60 = append(lines60, fmt.Sprintf("line-%02d payload", i))
		}
		raw60 := strings.Join(lines60, "\n") + "\n"
		for k := 1; k <= 8; k++ {
			turns = append(turns, TurnRecord{
				TurnSeq:     k,
				ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw60}},
			})
		}
		pruned, err := PruneHistoryStage1(ctx, turns, 9, 3, bs, store, time.Now().Unix())
		if err != nil {
			t.Fatalf("PruneHistoryStage1: %v", err)
		}
		for k := 1; k <= 5; k++ {
			got := pruned[k-1].ToolOutputs[0].Content
			wantPrefix := fmt.Sprintf("[Pruned Turn %d: 60 lines, cas:sha256:", k)
			if !strings.HasPrefix(got, wantPrefix) || !strings.Contains(got, "; head/tail 10 lines]") {
				t.Fatalf("turn %d not pruned properly: %q", k, got)
			}
			if !strings.Contains(got, "line-01 payload") || !strings.Contains(got, "line-60 payload") || strings.Contains(got, "line-30 payload") {
				t.Fatalf("turn %d head/tail 10 lines invalid: %q", k, got)
			}
			if len(pruned[k-1].ToolOutputs[0].CASSHA256) != 64 {
				t.Fatalf("turn %d bare CAS digest invalid: %q", k, pruned[k-1].ToolOutputs[0].CASSHA256)
			}
		}
		for k := 6; k <= 8; k++ {
			if pruned[k-1].ToolOutputs[0].Content != raw60 {
				t.Fatalf("turn %d was modified despite being within prune_after_turns=3 window", k)
			}
		}
	})

	// 5. 256 KiB stderr flood completes without deadlock and Ring64K retains exact last 65536 bytes.
	t.Run("stderr_flood_256k_ring64k", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		w, err := SpawnWorker(WorkerConfig{
			Command: fakeACPBinPath,
			Cwd:     worktree,
			Env:     WorkerIPCEnv("", "", "s-flood", filepath.Join(runtimeDir, "steer")),
		})
		if err != nil {
			t.Fatalf("SpawnWorker: %v", err)
		}
		defer w.KillWorkerGroup()
		if _, err := w.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sid, err := w.SessionNew(ctx, worktree, nil, "", false)
		if err != nil {
			t.Fatalf("SessionNew: %v", err)
		}
		res, err := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "[FAKE:STDERR_FLOOD_256K]"}})
		if err != nil || !strings.Contains(res.Text, "stderr flood complete") {
			t.Fatalf("stderr flood prompt = (%+v, %v)", res, err)
		}
		w.KillWorkerGroup()

		const total = 262144
		expected := make([]byte, total)
		for i := range expected {
			expected[i] = byte('A' + (i % 26))
		}
		tail := w.StderrTail()
		if w.StderrTotalBytes() != total {
			t.Fatalf("StderrTotalBytes = %d, want %d", w.StderrTotalBytes(), total)
		}
		if len(tail) != StderrRingSize || !bytes.Equal(tail, expected[total-StderrRingSize:]) {
			t.Fatalf("Ring64K tail mismatch (len=%d)", len(tail))
		}
	})
}

func TestACPActivityWatchdogKillsHungStdoutAndResetsOnHeartbeat(t *testing.T) {
	ctx := context.Background()
	const timeout = 10 * time.Second

	// Subtest 1: Hung stdout killed deterministically when fake Clock advances past ActivityTimeout.
	t.Run("hung_stdout_killed", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		pidFile := filepath.Join(base, "hang.pid")
		readyCh := make(chan struct{}, 1)
		armedCh := make(chan struct{}, 1)

		w, err := SpawnWorker(WorkerConfig{
			Command:         fakeACPBinPath,
			Cwd:             worktree,
			Env:             WorkerIPCEnv("", "", "s-hang", filepath.Join(runtimeDir, "steer")),
			Clock:           fc,
			ActivityTimeout: timeout,
			CancelGrace:     200 * time.Millisecond,
			SIGTERMGrace:    1800 * time.Millisecond,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "hang_stdout" {
						select {
						case readyCh <- struct{}{}:
						default:
						}
					}
				},
				OnWatchdogArmed: func() {
					select {
					case armedCh <- struct{}{}:
					default:
					}
				},
			},
		})
		if err != nil {
			t.Fatalf("SpawnWorker: %v", err)
		}
		defer w.KillWorkerGroup()
		if _, err := w.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sid, err := w.SessionNew(ctx, worktree, nil, "", false)
		if err != nil {
			t.Fatalf("SessionNew: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, perr := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "[FAKE:HANG_STDOUT:" + pidFile + "]"}})
			errCh <- perr
		}()

		<-armedCh
		<-readyCh
		pids := readPIDFile(t, pidFile)
		if len(pids) != 1 {
			t.Fatalf("expected 1 pid in %s, got %v", pidFile, pids)
		}
		fc.Advance(timeout)

		perr := <-errCh
		if !errors.Is(perr, ErrActivityTimeout) {
			t.Fatalf("expected ErrActivityTimeout, got %v", perr)
		}
		requireEventuallyESRCH(t, pids[0], 2*time.Second)
	})

	// Subtest 2: Heartbeat stream every 0.5*timeout across 3*timeout keeps turn alive cleanly.
	t.Run("heartbeat_resets_watchdog", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		ctrlSock := filepath.Join(runtimeDir, "hb.sock")
		readyCh := make(chan struct{}, 1)
		armedCh := make(chan struct{}, 1)
		tickCh := make(chan struct{}, 8)
		hbCh := make(chan string, 16)

		w, err := SpawnWorker(WorkerConfig{
			Command:         fakeACPBinPath,
			Cwd:             worktree,
			Env:             WorkerIPCEnv("", "", "s-hb", filepath.Join(runtimeDir, "steer")),
			Clock:           fc,
			ActivityTimeout: timeout,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "heartbeat_stream" {
						select {
						case readyCh <- struct{}{}:
						default:
						}
					} else if ev.Kind == "heartbeat" {
						hbCh <- ev.Text
					}
				},
				OnWatchdogArmed: func() {
					select {
					case armedCh <- struct{}{}:
					default:
					}
				},
				OnWatchdogTick: func(_, _ time.Duration) {
					select {
					case tickCh <- struct{}{}:
					default:
					}
				},
			},
		})
		if err != nil {
			t.Fatalf("SpawnWorker: %v", err)
		}
		defer w.KillWorkerGroup()
		if _, err := w.Initialize(ctx); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sid, err := w.SessionNew(ctx, worktree, nil, "", false)
		if err != nil {
			t.Fatalf("SessionNew: %v", err)
		}

		resCh := make(chan struct {
			res SessionPromptResult
			err error
		}, 1)
		go func() {
			r, e := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "[FAKE:HEARTBEAT_STREAM:" + ctrlSock + "]"}})
			resCh <- struct {
				res SessionPromptResult
				err error
			}{r, e}
		}()

		<-armedCh
		<-readyCh

		conn, err := net.Dial("unix", ctrlSock)
		if err != nil {
			t.Fatalf("dial heartbeat ctrl sock: %v", err)
		}
		defer func() {
			if cerr := conn.Close(); cerr != nil {
				t.Errorf("close heartbeat ctrl conn: %v", cerr)
			}
		}()
		br := bufio.NewReader(conn)
		sendCtrl := func(cmd string) {
			if _, werr := fmt.Fprintf(conn, "%s\n", cmd); werr != nil {
				t.Fatalf("send ctrl %s: %v", cmd, werr)
			}
			if _, rerr := br.ReadString('\n'); rerr != nil {
				t.Fatalf("read ctrl ack %s: %v", cmd, rerr)
			}
		}

		// 6 steps of 0.5*timeout == 3.0*timeout total; every step sends heartbeat then advances.
		// Watchdog timer fires at 1.0*T, 1.5*T, 2.0*T, 2.5*T, 3.0*T and re-arms each time.
		for step := 1; step <= 6; step++ {
			sendCtrl("hb")
			got := <-hbCh
			if got != fmt.Sprintf("hb-%d", step) {
				t.Fatalf("heartbeat = %q, want hb-%d", got, step)
			}
			fc.Advance(timeout / 2)
			if step >= 2 {
				<-tickCh
			}
		}
		sendCtrl("done")
		out := <-resCh
		if out.err != nil || !strings.Contains(out.res.Text, "completed after 6 heartbeats") {
			t.Fatalf("heartbeat prompt = (%+v, %v)", out.res, out.err)
		}
	})
}

func TestProcessGroupSetpgidKillZeroOrphansAndZeroFDLeak(t *testing.T) {
	ctx := context.Background()

	// Subtest A: SIGTERM-responsive process tree reaped < 1.5s, both worker and grandchild return ESRCH.
	t.Run("A_sigterm_responsive_tree", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		pidFile := filepath.Join(base, "sigterm.pids")
		readyCh := make(chan struct{}, 1)

		mgr := NewWorkerManager(WithManagerLimits(3, 600*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond))
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-term",
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "grandchild_armed" {
						select {
						case readyCh <- struct{}{}:
						default:
						}
					}
				},
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		turnDone := make(chan error, 1)
		go func() {
			_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-term", TurnSeq: 1, UserPrompt: "[FAKE:SPAWN_GRANDCHILD_SLEEP:" + pidFile + "]"})
			turnDone <- e
		}()
		<-readyCh
		pids := readPIDFile(t, pidFile)
		if len(pids) != 2 {
			t.Fatalf("expected 2 pids (worker + grandchild), got %v", pids)
		}
		start := time.Now()
		if err := mgr.StopSession(ctx, "s-term"); err != nil {
			t.Fatalf("StopSession: %v", err)
		}
		elapsed := time.Since(start)
		if err := <-turnDone; err == nil {
			t.Fatalf("expected stopped s-term turn to return non-nil error")
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("SIGTERM teardown took %s > 1.5s", elapsed)
		}
		for _, pid := range pids {
			requireEventuallyESRCH(t, pid, 500*time.Millisecond)
		}
	})

	// Subtest B: SIG_IGN(SIGTERM) -> SIGKILL escalation across grandchild + great-grandchild while sibling s2 stays alive.
	t.Run("B_sigign_sigkill_escalation_sibling_safe", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		pidFile := filepath.Join(base, "sigign.pids")
		ready1 := make(chan struct{}, 1)
		ready2 := make(chan struct{}, 1)

		mgr := NewWorkerManager(WithManagerLimits(3, 600*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond))
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s1",
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "grandchild_armed" {
						select {
						case ready1 <- struct{}{}:
						default:
						}
					}
				},
			},
		}); err != nil {
			t.Fatalf("RegisterSession s1: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s2",
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "sibling_alive" {
						select {
						case ready2 <- struct{}{}:
						default:
						}
					}
				},
			},
		}); err != nil {
			t.Fatalf("RegisterSession s2: %v", err)
		}

		t1Done := make(chan error, 1)
		go func() {
			_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s1", TurnSeq: 1, UserPrompt: "[FAKE:SPAWN_SIGIGN_GRANDCHILD:" + pidFile + "]"})
			t1Done <- e
		}()
		t2Done := make(chan error, 1)
		go func() {
			_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s2", TurnSeq: 1, UserPrompt: "[FAKE:HOLD_SIBLING]"})
			t2Done <- e
		}()

		<-ready1
		<-ready2
		pids := readPIDFile(t, pidFile)
		if len(pids) != 3 {
			t.Fatalf("expected 3 pids (worker + grandchild + great-grandchild), got %v", pids)
		}
		s2PID := mgr.WorkerPID("s2")
		if s2PID <= 0 {
			t.Fatalf("expected live sibling s2 PID")
		}

		start := time.Now()
		if err := mgr.StopSession(ctx, "s1"); err != nil {
			t.Fatalf("StopSession s1: %v", err)
		}
		elapsed := time.Since(start)
		if err := <-t1Done; err == nil {
			t.Fatalf("expected stopped s1 turn to return non-nil error")
		}
		if elapsed > 2500*time.Millisecond {
			t.Fatalf("SIGKILL escalation took %s > 2500ms hard ceiling", elapsed)
		}
		for _, pid := range pids {
			requireEventuallyESRCH(t, pid, 500*time.Millisecond)
		}
		// Sibling s2 MUST remain alive and unharmed.
		if err := syscall.Kill(s2PID, 0); err != nil {
			t.Fatalf("sibling s2 pid %d harmed by StopSession(s1): %v", s2PID, err)
		}
		if err := mgr.StopSession(ctx, "s2"); err != nil {
			t.Fatalf("StopSession s2: %v", err)
		}
		if err := <-t2Done; err == nil {
			t.Fatalf("expected stopped s2 turn to return non-nil error")
		}
		requireEventuallyESRCH(t, s2PID, 500*time.Millisecond)
	})

	// Subtest C: /proc/self/fd delta == 0 across 5 back-to-back spawn -> prompt -> StopSession cycles
	// (including mid-JSON crash and SIG_IGN -> SIGKILL escalation).
	t.Run("C_zero_fd_leak_5_cycles", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		mgr := NewWorkerManager(WithManagerLimits(3, 600*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond))

		runCycle := func(idx int, prompt string, waitReady string) {
			sid := fmt.Sprintf("s-fd-%d", idx)
			readyCh := make(chan struct{}, 1)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     "fake",
				EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, Args: []string{"--state-dir", filepath.Join(base, fmt.Sprintf("st-%d", idx))}},
				ModelID:      "m1",
				RoleID:       config.RoleImplementer,
				Profile:      defaultProfile(),
				WorktreePath: worktree,
				RuntimeDir:   runtimeDir,
				Callbacks: WorkerCallbacks{
					OnUpdate: func(ev UpdateEvent) {
						if waitReady != "" && ev.Kind == "fake_ready" && ev.Ready == waitReady {
							select {
							case readyCh <- struct{}{}:
							default:
							}
						}
					},
				},
			}); err != nil {
				t.Fatalf("cycle %d RegisterSession: %v", idx, err)
			}
			if waitReady != "" {
				done := make(chan error, 1)
				go func() {
					_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: prompt})
					done <- e
				}()
				<-readyCh
				if err := mgr.StopSession(ctx, sid); err != nil {
					t.Fatalf("cycle %d StopSession: %v", idx, err)
				}
				if err := <-done; err == nil {
					t.Fatalf("cycle %d expected stopped turn to return non-nil error", idx)
				}
				return
			}
			if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: prompt}); err != nil {
				t.Fatalf("cycle %d RunTurn: %v", idx, err)
			}
			if err := mgr.StopSession(ctx, sid); err != nil {
				t.Fatalf("cycle %d StopSession: %v", idx, err)
			}
		}

		// Warmup cycle to stabilize runtime FDs (e.g. epoll/netpoller).
		runCycle(0, "warmup", "")
		fdBefore := countOpenFDs(t)

		runCycle(1, "normal-1", "")
		runCycle(2, "[FAKE:MID_JSON_EXIT_137]", "")
		runCycle(3, "[FAKE:SPAWN_SIGIGN_GRANDCHILD:"+filepath.Join(base, "fd3.pids")+"]", "grandchild_armed")
		runCycle(4, "[FAKE:STDERR_FLOOD_256K]", "")
		runCycle(5, "normal-5", "")

		fdAfter := countOpenFDs(t)
		if fdAfter != fdBefore {
			t.Fatalf("/proc/self/fd leak detected: before=%d after=%d delta=%d", fdBefore, fdAfter, fdAfter-fdBefore)
		}
	})
}

func TestACPLRUAndIdleTTLWorkerReaper(t *testing.T) {
	runLRUAndIdleTest(t, false)
}

func TestWorkerManagerLRUEvictionAndIdleTTLReaper(t *testing.T) {
	runLRUAndIdleTest(t, true)
}

func runLRUAndIdleTest(t *testing.T, checkLeaderLock bool) {
	t.Helper()
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	if checkLeaderLock {
		lk1, err := AcquireLeaderLock(runtimeDir)
		if err != nil {
			t.Fatalf("AcquireLeaderLock #1: %v", err)
		}
		if _, err := AcquireLeaderLock(runtimeDir); !errors.Is(err, ErrLeaderLockHeld) {
			t.Fatalf("AcquireLeaderLock #2 err = %v, want ErrLeaderLockHeld", err)
		}
		if err := lk1.Release(); err != nil {
			t.Fatalf("lk1.Release: %v", err)
		}
		lk2, err := AcquireLeaderLock(runtimeDir)
		if err != nil {
			t.Fatalf("AcquireLeaderLock after release: %v", err)
		}
		defer func() {
			if rerr := lk2.Release(); rerr != nil {
				t.Errorf("lk2.Release: %v", rerr)
			}
		}()
	}

	fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	mgr := NewWorkerManager(
		WithClock(fc),
		WithManagerLimits(2, 600*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
	)
	defer mgr.Shutdown(ctx)

	for _, sid := range []string{"s1", "s2", "s3"} {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s1", TurnSeq: 1, UserPrompt: "one"}); err != nil {
		t.Fatalf("s1 turn: %v", err)
	}
	pid1 := mgr.WorkerPID("s1")
	fc.Advance(10 * time.Second)

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s2", TurnSeq: 1, UserPrompt: "two"}); err != nil {
		t.Fatalf("s2 turn: %v", err)
	}
	pid2 := mgr.WorkerPID("s2")
	fc.Advance(10 * time.Second)

	// Touch s1 so s2 becomes the least-recently-used idle worker.
	mgr.TouchSession("s1")
	fc.Advance(10 * time.Second)

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s3", TurnSeq: 1, UserPrompt: "three"}); err != nil {
		t.Fatalf("s3 turn: %v", err)
	}
	pid3 := mgr.WorkerPID("s3")

	if mgr.ActiveWarmWorkers() != 2 {
		t.Fatalf("ActiveWarmWorkers = %d, want 2", mgr.ActiveWarmWorkers())
	}
	if mgr.WorkerPID("s2") != 0 {
		t.Fatalf("expected LRU s2 to be evicted, still has pid %d", mgr.WorkerPID("s2"))
	}
	requireEventuallyESRCH(t, pid2, 500*time.Millisecond)
	if err := syscall.Kill(pid1, 0); err != nil {
		t.Fatalf("s1 pid %d should remain alive: %v", pid1, err)
	}
	if err := syscall.Kill(pid3, 0); err != nil {
		t.Fatalf("s3 pid %d should remain alive: %v", pid3, err)
	}

	// Advance past idle_ttl_sec (600s) -> reap both s1 and s3.
	fc.Advance(601 * time.Second)
	reaped := mgr.ReapIdle()
	if reaped != 2 || mgr.ActiveWarmWorkers() != 0 {
		t.Fatalf("ReapIdle = %d, ActiveWarmWorkers = %d, want (2, 0)", reaped, mgr.ActiveWarmWorkers())
	}
	requireEventuallyESRCH(t, pid1, 500*time.Millisecond)
	requireEventuallyESRCH(t, pid3, 500*time.Millisecond)
}
