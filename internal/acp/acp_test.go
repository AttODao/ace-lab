package acp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
)

var fakeACPBinPath string

func TestMain(m *testing.M) {
	if os.Getenv("ACE_REAL_ACP_WIRE_HELPER") == "1" {
		os.Exit(runRealACPWireHelperProcess())
	}
	if os.Getenv("ACE_STALE_EFFORT_ACP_HELPER") == "1" {
		os.Exit(runStaleEffortACPHelperProcess())
	}
	if os.Getenv("ACE_PARTIAL_TOOLCALL_ACP_HELPER") == "1" {
		os.Exit(runPartialToolCallACPHelperProcess())
	}
	if os.Getenv("ACE_MODEL_GUARD_ACP_HELPER") == "1" {
		os.Exit(runModelGuardACPHelperProcess())
	}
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
					if p.Cwd != worktree {
						t.Fatalf("session/new cwd = %q, want %q", p.Cwd, worktree)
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
					wantArgs := []string{"ctl", "mcp-stdio", "--session", sid}
					if !reflect.DeepEqual(p.MCPServers[0].Args, wantArgs) {
						t.Fatalf("ace args = %v, want %v", p.MCPServers[0].Args, wantArgs)
					}
					wantACEEnv := []EnvPair{
						{Name: "ACE_LAB_IPC_SOCK", Value: filepath.Join(runtimeDir, "ipc.sock")},
						{Name: "ACE_LAB_IPC_TOKEN", Value: "tok123"},
						{Name: "ACE_LAB_SESSION_ID", Value: sid},
						{Name: "ACE_LAB_STEER_DIR", Value: filepath.Join(runtimeDir, "steer")},
					}
					if !reflect.DeepEqual(p.MCPServers[0].Env, wantACEEnv) {
						t.Fatalf("ace env = %+v, want %+v", p.MCPServers[0].Env, wantACEEnv)
					}
					agMeta, ok := p.Meta["antigravity"].(map[string]any)
					if !ok {
						t.Fatalf("missing _meta.antigravity: %#v", p.Meta)
					}
					spMeta, ok := agMeta["systemPrompt"].(map[string]any)
					if !ok || spMeta["append"] != "FROZEN-SYSTEM-PREFIX" {
						t.Fatalf("unexpected _meta.antigravity.systemPrompt.append: %#v", agMeta["systemPrompt"])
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
	seedSessionRow(t, store, "subtask-ro", worktree, time.Now().Unix())
	seedSessionRow(t, store, "reviewer", worktree, time.Now().Unix())
	seedSessionRow(t, store, "no-fork-parent", worktree, time.Now().Unix())

	capFile := filepath.Join(base, "fork-cap.jsonl")
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	// SubtaskPrefixSharing == false must return ErrForkUnsupported.
	noShareProf := defaultProfile()
	noShareProf.ContextPolicy.SubtaskPrefixSharing = false
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "no-fork-parent",
		EngineID:     "fake-acp",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSessionFork: true, SupportsSystemPromptAppend: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      noShareProf,
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession no-fork-parent: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "no-fork-parent", TurnSeq: 1, UserPrompt: "warm no share"}); err != nil {
		t.Fatalf("no-fork-parent turn: %v", err)
	}
	if _, err := mgr.SpawnReadOnlySubtask(ctx, "no-fork-parent", "no-fork-child"); !errors.Is(err, ErrForkUnsupported) {
		t.Fatalf("SubtaskPrefixSharing=false fork err = %v, want ErrForkUnsupported", err)
	}
	if err := mgr.StopSession(ctx, "no-fork-parent"); err != nil {
		t.Fatalf("StopSession no-fork-parent: %v", err)
	}

	prof := defaultProfile()
	prof.ContextPolicy.SubtaskPrefixSharing = true
	parentCfg := SessionConfig{
		SessionID:    "parent",
		EngineID:     "fake-acp",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, Args: []string{"--capture-file", capFile}, SupportsSessionFork: true, SupportsSystemPromptAppend: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		StaticPrefix: "IMPLEMENTER-SECRET-PREFIX",
		RuntimeDir:   runtimeDir,
		PolicyContext: policy.SessionContext{
			SessionID:        "parent",
			WorktreePath:     worktree,
			Mode:             "act",
			EditStrategyMode: "fuzzy_4stage",
		},
	}
	if err := mgr.RegisterSession(parentCfg); err != nil {
		t.Fatalf("RegisterSession parent: %v", err)
	}
	parentRes, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "parent", TurnSeq: 1, UserPrompt: "implementer secret context alpha"})
	if err != nil {
		t.Fatalf("parent turn: %v", err)
	}
	parentPID := mgr.WorkerPID("parent")
	parentMS, err := mgr.getSession("parent")
	if err != nil {
		t.Fatalf("getSession parent: %v", err)
	}
	newBeforeFork := mgr.SessionNewCount()
	forkedSID, err := mgr.SpawnReadOnlySubtask(ctx, "parent", "subtask-ro")
	if err != nil {
		t.Fatalf("SpawnReadOnlySubtask: %v", err)
	}
	if !strings.HasPrefix(forkedSID, "fake-fork-sid-") || mgr.ForkCount() != 1 || mgr.SessionNewCount() != newBeforeFork {
		t.Fatalf("fork result = (%s, forkCount=%d, newCount=%d)", forkedSID, mgr.ForkCount(), mgr.SessionNewCount())
	}
	// Parent worker's acpSessionID MUST NOT be overwritten by SessionFork.
	parentMS.mu.Lock()
	pwACPSID := parentMS.driver.(*acpStdioDriver).worker.ACPSessionID()
	parentMS.mu.Unlock()
	if pwACPSID != parentRes.ACPSessionID {
		t.Fatalf("parent worker acpSessionID corrupted by fork: got %q, want %q", pwACPSID, parentRes.ACPSessionID)
	}
	// Shared warm worker counts as 1 unique worker in ActiveWarmWorkers.
	if mgr.ActiveWarmWorkers() != 1 {
		t.Fatalf("ActiveWarmWorkers with shared fork = %d, want 1", mgr.ActiveWarmWorkers())
	}
	// Persisted acp_session_ref & frozen_prefix_sha256 for forked child.
	var childDBRef, childDBHash string
	if err := store.Reader().QueryRowContext(ctx, `SELECT acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = 'subtask-ro';`).Scan(&childDBRef, &childDBHash); err != nil {
		t.Fatalf("query child db ref: %v", err)
	}
	if childDBRef != forkedSID || childDBHash != parentRes.FrozenPrefixSHA256 {
		t.Fatalf("child db (ref=%q, hash=%q), want (%q, %q)", childDBRef, childDBHash, forkedSID, parentRes.FrozenPrefixSHA256)
	}

	childMS, err := mgr.getSession("subtask-ro")
	if err != nil {
		t.Fatalf("getSession subtask-ro: %v", err)
	}
	childMS.mu.Lock()
	childMode := childMS.cfg.Profile.EditStrategy.Mode
	childPolCtx := childMS.cfg.PolicyContext
	childMS.mu.Unlock()
	if childMode != "read_only" || childPolCtx.EditStrategyMode != "read_only" {
		t.Fatalf("subtask not enforced read_only: profile=%q policy=%q", childMode, childPolCtx.EditStrategyMode)
	}
	broker := policy.NewBroker(&config.DaemonConfig{})
	if perr := broker.CheckPathAccess(childPolCtx, filepath.Join(worktree, "a.go"), policy.AccessWrite); !errors.Is(perr, policy.ErrReadOnlyMode) {
		t.Fatalf("subtask write policy err = %v, want ErrReadOnlyMode", perr)
	}

	// Execute real RunTurn on subtask-ro: runs on forkedSID with ZERO extra session/new and inherited parent context.
	subRes, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "subtask-ro", TurnSeq: 1, UserPrompt: "inspect readonly"})
	if err != nil {
		t.Fatalf("subtask-ro RunTurn: %v", err)
	}
	if subRes.ACPSessionID != forkedSID || mgr.SessionNewCount() != newBeforeFork {
		t.Fatalf("subtask-ro used (%q, newCount=%d), want (%q, %d)", subRes.ACPSessionID, mgr.SessionNewCount(), forkedSID, newBeforeFork)
	}
	if !strings.Contains(subRes.AssistantText, "IMPLEMENTER-SECRET-PREFIX") || !strings.Contains(subRes.AssistantText, "implementer secret context alpha") {
		t.Fatalf("subtask-ro did not inherit parent context/prefix: %q", subRes.AssistantText)
	}

	// Parent continues running cleanly on its own parentACPSID.
	parentRes2, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "parent", TurnSeq: 2, UserPrompt: "parent follow-up"})
	if err != nil || parentRes2.ACPSessionID != parentRes.ACPSessionID {
		t.Fatalf("parent follow-up = (%+v, %v), want acpSID=%q", parentRes2, err, parentRes.ACPSessionID)
	}

	// StopSession(subtask-ro) detaches child and sends session/cancel for forkedSID while keeping parent worker alive.
	if err := mgr.StopSession(ctx, "subtask-ro"); err != nil {
		t.Fatalf("StopSession subtask-ro: %v", err)
	}
	if err := syscall.Kill(parentPID, 0); err != nil {
		t.Fatalf("parent worker pid %d harmed by StopSession(subtask-ro): %v", parentPID, err)
	}
	// Run a follow-up turn on parent: because ace-fake-acp reads stdin sequentially and records
	// session/cancel synchronously before dispatching session/prompt, completion of this turn
	// deterministically proves both that parent remains healthy and that cancel was already captured.
	parentRes3, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "parent", TurnSeq: 3, UserPrompt: "parent still alive"})
	if err != nil || parentRes3.ACPSessionID != parentRes.ACPSessionID {
		t.Fatalf("parent post-child-stop turn = (%+v, %v), want acpSID=%q", parentRes3, err, parentRes.ACPSessionID)
	}
	entries := readCaptureEntries(t, capFile)
	sawChildCancel := false
	for _, ent := range entries {
		var kind string
		if err := json.Unmarshal(ent["kind"], &kind); err != nil || kind != "wire_in" {
			continue
		}
		var msg WireMessage
		if err := json.Unmarshal(ent["msg"], &msg); err != nil {
			t.Fatalf("decode fork capture msg: %v", err)
		}
		if msg.Method == "session/cancel" && strings.Contains(string(msg.Params), forkedSID) {
			sawChildCancel = true
		}
	}
	if !sawChildCancel {
		t.Fatalf("expected session/cancel notification for forkedSID %q", forkedSID)
	}

	// Clean reviewer session MUST call fresh session/new, leave ForkCount unchanged, and have ZERO implementer contamination.
	revCfg := parentCfg
	revCfg.SessionID = "reviewer"
	revCfg.RoleID = config.RoleReviewer
	revCfg.StaticPrefix = "REVIEWER-CLEAN-PREFIX"
	revCfg.EngineSpec.Args = nil
	revSID, err := mgr.SpawnReviewerSession(ctx, revCfg)
	if err != nil {
		t.Fatalf("SpawnReviewerSession: %v", err)
	}
	if !strings.HasPrefix(revSID, "fake-acp-sid-") || mgr.ForkCount() != 1 || mgr.SessionNewCount() != newBeforeFork+1 {
		t.Fatalf("reviewer isolation failed: revSID=%s forkCount=%d newCount=%d", revSID, mgr.ForkCount(), mgr.SessionNewCount())
	}
	if mgr.ActiveWarmWorkers() != 2 {
		t.Fatalf("ActiveWarmWorkers with parent + reviewer = %d, want 2", mgr.ActiveWarmWorkers())
	}
	revMS, err := mgr.getSession("reviewer")
	if err != nil {
		t.Fatalf("getSession reviewer: %v", err)
	}
	revMS.mu.Lock()
	revPolCtx := revMS.cfg.PolicyContext
	revMS.mu.Unlock()
	if perr := broker.CheckPathAccess(revPolCtx, filepath.Join(worktree, "a.go"), policy.AccessWrite); !errors.Is(perr, policy.ErrReadOnlyMode) {
		t.Fatalf("reviewer write policy err = %v, want ErrReadOnlyMode", perr)
	}
	revRes, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "reviewer", TurnSeq: 1, UserPrompt: "review diff"})
	if err != nil {
		t.Fatalf("reviewer RunTurn: %v", err)
	}
	if revRes.ACPSessionID != revSID {
		t.Fatalf("reviewer acpSID = %q, want %q", revRes.ACPSessionID, revSID)
	}
	if strings.Contains(revRes.AssistantText, "IMPLEMENTER-SECRET-PREFIX") || strings.Contains(revRes.AssistantText, "implementer secret context alpha") {
		t.Fatalf("reviewer contaminated by implementer context: %q", revRes.AssistantText)
	}
	if !strings.Contains(revRes.AssistantText, "REVIEWER-CLEAN-PREFIX") {
		t.Fatalf("reviewer missing clean prefix: %q", revRes.AssistantText)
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

	// 1. Mid-JSON line truncation + exit 137 -> dirty file survives, retry #1 replays Stage 1 pruned history + git status.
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
		var lines30 []string
		for i := 1; i <= 30; i++ {
			lines30 = append(lines30, fmt.Sprintf("hist-line-%02d", i))
		}
		raw30 := strings.Join(lines30, "\n") + "\n"
		history := []TurnRecord{
			{TurnSeq: 1, UserPrompt: "turn-1", ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw30}}},
			{TurnSeq: 2, UserPrompt: "turn-2", ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw30}}},
			{TurnSeq: 5, UserPrompt: "turn-5", ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw30}}},
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    6,
			UserPrompt: "[FAKE:MID_JSON_EXIT_137]",
			History:    history,
		})
		if err != nil {
			t.Fatalf("expected recovery on retry #1, got err: %v", err)
		}
		if res.Retries != 1 || !strings.Contains(res.AssistantText, "recovered after mid-json crash") {
			t.Fatalf("unexpected result: %+v", res)
		}
		if !strings.Contains(res.PromptSent, "[Pruned Turn 1: 30 lines, cas:sha256:") || !strings.Contains(res.PromptSent, "[Pruned Turn 2: 30 lines, cas:sha256:") {
			t.Fatalf("retry prompt missing Stage 1 pruned turns: %q", res.PromptSent)
		}
		if !strings.Contains(res.PromptSent, "dirty.txt") {
			t.Fatalf("retry prompt missing git status --short of dirty.txt: %q", res.PromptSent)
		}
		dirtyBytes, err := os.ReadFile(filepath.Join(worktree, "dirty.txt"))
		if err != nil || string(dirtyBytes) != "surviving edit\n" {
			t.Fatalf("dirty.txt did not survive crash: (%q, %v)", string(dirtyBytes), err)
		}
	})

	// 1a. Retained TurnRecord history fallback when req.History is empty.
	t.Run("retained_history_fallback_on_retry", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		initGitRepo(t, worktree)
		store, bs := openACPStore(t, base, config.RealClock{})
		sid := "s-crash-hist"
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
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "remember-alpha-ctx"}); err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "[FAKE:MID_JSON_EXIT_137]"})
		if err != nil || res.Retries != 1 {
			t.Fatalf("turn 2 retry = (%+v, %v)", res, err)
		}
		if !strings.Contains(res.PromptSent, "remember-alpha-ctx") || !strings.Contains(res.PromptSent, "dirty.txt") {
			t.Fatalf("fallback replay missing prior turn or git status: %q", res.PromptSent)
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

	// Subtest 3: Watchdog timeout kills a SIG_IGN(SIGTERM) hung process tree under FakeClock without deadlock.
	t.Run("watchdog_kills_sigign_under_fake_clock", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
		pidFile := filepath.Join(base, "sigign-wd.pids")
		readyCh := make(chan struct{}, 1)
		armedCh := make(chan struct{}, 1)

		w, err := SpawnWorker(WorkerConfig{
			Command:         fakeACPBinPath,
			Cwd:             worktree,
			Env:             WorkerIPCEnv("", "", "s-wd-sigign", filepath.Join(runtimeDir, "steer")),
			Clock:           fc,
			ActivityTimeout: timeout,
			CancelGrace:     200 * time.Millisecond,
			SIGTERMGrace:    1800 * time.Millisecond,
			Callbacks: WorkerCallbacks{
				OnUpdate: func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "grandchild_armed" {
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
			_, perr := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "[FAKE:SPAWN_SIGIGN_GRANDCHILD:" + pidFile + "]"}})
			errCh <- perr
		}()
		<-armedCh
		<-readyCh
		pids := readPIDFile(t, pidFile)
		if len(pids) != 3 {
			t.Fatalf("expected 3 pids, got %v", pids)
		}
		killStart := time.Now()
		// Advance only once to trip ActivityWatchdog; do NOT advance FakeClock during KillWorkerGroup!
		fc.Advance(timeout)
		perr := <-errCh
		elapsed := time.Since(killStart)
		if !errors.Is(perr, ErrActivityTimeout) {
			t.Fatalf("expected ErrActivityTimeout, got %v", perr)
		}
		if elapsed > 2500*time.Millisecond {
			t.Fatalf("KillWorkerGroup under FakeClock took %s > 2500ms", elapsed)
		}
		for _, pid := range pids {
			requireEventuallyESRCH(t, pid, 500*time.Millisecond)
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
	base, runtimeDir, worktree := newIsolatedEnv(t)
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

	reapCh := make(chan int, 8)
	reaperArmedCh := make(chan struct{}, 1)
	fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	// Use activityTimeout > idleTTL so the idle reaper test isolates !ms.running without tripping ActivityWatchdog.
	mgr := NewWorkerManager(
		WithClock(fc),
		WithManagerLimits(3, 600*time.Second, 1800*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
		WithOnReapHook(func(reaped int) {
			reapCh <- reaped
		}),
		WithOnReaperArmedHook(func() {
			select {
			case reaperArmedCh <- struct{}{}:
			default:
			}
		}),
	)
	defer mgr.Shutdown(ctx)

	hookSpec := config.EngineSpec{
		Command:                fakeACPBinPath,
		SupportsPreToolUseHook: true,
		SupportsMidTurnSteer:   true,
	}
	releaseFile := filepath.Join(base, "active-release")
	activeReady := make(chan struct{}, 1)

	for _, sid := range []string{"s-active", "s1", "s2", "s3"} {
		cb := WorkerCallbacks{}
		if sid == "s-active" {
			cb.OnUpdate = func(ev UpdateEvent) {
				if ev.Kind == "fake_ready" && ev.Ready == "wait_release" {
					select {
					case activeReady <- struct{}{}:
					default:
					}
				}
			}
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:      sid,
			EngineID:       "fake",
			EngineSpec:     hookSpec,
			ModelID:        "m1",
			RoleID:         config.RoleImplementer,
			Profile:        defaultProfile(),
			WorktreePath:   worktree,
			HookBinary:     fakeACPBinPath,
			HookArgsPrefix: []string{"--run-hook"},
			RuntimeDir:     runtimeDir,
			Callbacks:      cb,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	activeDone := make(chan error, 1)
	go func() {
		_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-active", TurnSeq: 1, UserPrompt: "[FAKE:WAIT_RELEASE:" + releaseFile + "]"})
		activeDone <- e
	}()
	<-activeReady
	activePID := mgr.WorkerPID("s-active")
	fc.Advance(5 * time.Second)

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

	// Confirm per-driver runtime directories exist while warm.
	driversRoot := filepath.Join(runtimeDir, "drivers")
	driverDirs := func() []string {
		t.Helper()
		ents, rerr := os.ReadDir(driversRoot)
		if errors.Is(rerr, os.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			t.Fatalf("readdir drivers: %v", rerr)
		}
		names := make([]string, 0, len(ents))
		for _, ent := range ents {
			names = append(names, ent.Name())
		}
		return names
	}
	initialDrivers := driverDirs()
	if len(initialDrivers) != 3 {
		t.Fatalf("warm driver runtime dirs = %d (%v), want 3", len(initialDrivers), initialDrivers)
	}
	for _, name := range initialDrivers {
		if _, err := os.Stat(filepath.Join(driversRoot, name, ".agents", "hooks.json")); err != nil {
			t.Fatalf("expected hooks.json in driver dir %s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(driversRoot, name, "passthrough.json")); err != nil {
			t.Fatalf("expected passthrough.json in driver dir %s: %v", name, err)
		}
	}

	// Touch s1 so s2 becomes the least-recently-used idle worker.
	mgr.TouchSession("s1")
	fc.Advance(10 * time.Second)

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s3", TurnSeq: 1, UserPrompt: "three"}); err != nil {
		t.Fatalf("s3 turn: %v", err)
	}
	pid3 := mgr.WorkerPID("s3")

	if mgr.ActiveWarmWorkers() != 3 {
		t.Fatalf("ActiveWarmWorkers = %d, want 3 (s-active + s1 + s3)", mgr.ActiveWarmWorkers())
	}
	if mgr.WorkerPID("s2") != 0 {
		t.Fatalf("expected LRU s2 to be evicted, still has pid %d", mgr.WorkerPID("s2"))
	}
	afterEvictDrivers := driverDirs()
	if len(afterEvictDrivers) != 3 {
		t.Fatalf("expected 3 live driver dirs after s2 eviction + s3 spawn, got %d (%v)", len(afterEvictDrivers), afterEvictDrivers)
	}
	requireEventuallyESRCH(t, pid2, 500*time.Millisecond)
	for name, pid := range map[string]int{"s-active": activePID, "s1": pid1, "s3": pid3} {
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("%s pid %d should remain alive: %v", name, pid, err)
		}
	}

	// StartIdleReaper ticker sweep past idleTTL (600s) reaps idle s1 and s3 while s-active survives.
	reaperCtx, cancelReaper := context.WithCancel(ctx)
	reaperDone := make(chan struct{})
	go func() {
		defer close(reaperDone)
		mgr.StartIdleReaper(reaperCtx, 30*time.Second)
	}()
	select {
	case <-reaperArmedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for StartIdleReaper to arm ticker")
	}

	awaitReap := func() int {
		t.Helper()
		select {
		case n := <-reapCh:
			return n
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for StartIdleReaper sweep")
			return 0
		}
	}

	fc.Advance(601 * time.Second)
	if reaped := awaitReap(); reaped != 2 || mgr.ActiveWarmWorkers() != 1 {
		t.Fatalf("StartIdleReaper sweep 1 = (%d, active=%d), want (2, 1)", reaped, mgr.ActiveWarmWorkers())
	}
	requireEventuallyESRCH(t, pid1, 500*time.Millisecond)
	requireEventuallyESRCH(t, pid3, 500*time.Millisecond)
	if got := driverDirs(); len(got) != 1 {
		t.Fatalf("expected 1 remaining driver dir (s-active) after s1+s3 reaped, got %d (%v)", len(got), got)
	}
	// Active running turn MUST survive > idleTTL reaper sweep.
	if err := syscall.Kill(activePID, 0); err != nil {
		t.Fatalf("active turn pid %d killed during idle reaper sweep: %v", activePID, err)
	}

	// Finish s-active, advance past idleTTL again -> s-active reaped and its driver dir deleted.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write active release file: %v", err)
	}
	if err := <-activeDone; err != nil {
		t.Fatalf("s-active turn failed: %v", err)
	}
	fc.Advance(601 * time.Second)
	if reaped := awaitReap(); reaped != 1 || mgr.ActiveWarmWorkers() != 0 {
		t.Fatalf("StartIdleReaper sweep 2 = (%d, active=%d), want (1, 0)", reaped, mgr.ActiveWarmWorkers())
	}
	requireEventuallyESRCH(t, activePID, 500*time.Millisecond)
	if got := driverDirs(); len(got) != 0 {
		t.Fatalf("expected 0 driver dirs after s-active reaped, got %d (%v)", len(got), got)
	}

	cancelReaper()
	<-reaperDone
}

type fakeQuotaGuard struct {
	err error
}

func (f *fakeQuotaGuard) CheckBeforeTurn(_ context.Context, _, _ string) (quota.Status, error) {
	if f.err != nil {
		return quota.Status{Allowed: false, Bucket: "cloud", Reason: f.err.Error()}, f.err
	}
	return quota.Status{Allowed: true, Bucket: "cloud", RemainingRatio: 1.0}, nil
}
func (f *fakeQuotaGuard) RecordUsage(string, int64, float64) {}
func (f *fakeQuotaGuard) Record429(string)                   {}
func (f *fakeQuotaGuard) Snapshot() []quota.Status           { return nil }

func TestPreToolUseFailClosedAndDefaultDeny(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-pt-sec"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	pctx := policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"}
	if err := mcpSrv.RegisterSession(sid, token, &mcp.SessionState{Policy: pctx, Profile: prof}); err != nil {
		t.Fatalf("mcpSrv.RegisterSession: %v", err)
	}
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sid,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Command: fakeACPBinPath, NativeShellDenyFatal: false},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       prof,
		WorktreePath:  worktree,
		PolicyContext: pctx,
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("mgr.RegisterSession: %v", err)
	}

	sockPath := filepath.Join(runtimeDir, "pt.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("close ln: %v", cerr)
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PreToolUseIPCPath, NewPreToolUseIPCHandlerWithPolicy(mcpSrv, mgr.PreToolUsePolicyLookup))
	srv := &http.Server{Handler: mux}
	go func() {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serr)
		}
	}()
	defer func() {
		if serr := srv.Close(); serr != nil {
			t.Errorf("srv.Close: %v", serr)
		}
	}()

	runHook := func(input, sock, tok string) PreToolUseDecision {
		t.Helper()
		var out bytes.Buffer
		if err := RunPreToolUseHook(ctx, strings.NewReader(input), &out, sock, tok, sid, false); err != nil {
			t.Fatalf("RunPreToolUseHook(%q) err = %v", input, err)
		}
		var d PreToolUseDecision
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &d); err != nil {
			t.Fatalf("decode hook output %q: %v", out.String(), err)
		}
		return d
	}

	// Fail-closed hook error cases.
	for name, tc := range map[string]struct {
		in, sock, tok string
	}{
		"empty_stdin":        {"", sockPath, token},
		"whitespace_stdin":   {"   \n", sockPath, token},
		"malformed_json":     {"{bad", sockPath, token},
		"empty_tool_name":    {`{}`, sockPath, token},
		"missing_ipc_sock":   {`{"tool":"ace_read"}`, "", token},
		"dead_ipc_sock":      {`{"tool":"ace_read"}`, filepath.Join(runtimeDir, "dead.sock"), token},
		"wrong_bearer_token": {`{"tool":"ace_read"}`, sockPath, "wrong-token"},
		"native_write_act":   {`{"tool":"write_file"}`, sockPath, token},
		"native_shell_act":   {`{"tool":"bash"}`, sockPath, token},
		"unknown_native":     {`{"tool":"mystery_native_tool"}`, sockPath, token},
		"nested_toolCall":    {`{"toolCall":{"name":"execute_code"}}`, sockPath, token},
		"nested_params":      {`{"params":{"tool_name":"str_replace_editor"}}`, sockPath, token},
		"nested_params_call": {`{"params":{"toolCall":{"toolName":"notebook_edit"}}}`, sockPath, token},
	} {
		t.Run(name, func(t *testing.T) {
			d := runHook(tc.in, tc.sock, tc.tok)
			if d.Decision != "deny" || strings.TrimSpace(d.Reason) == "" {
				t.Fatalf("%s: got %+v, want deny with reason", name, d)
			}
		})
	}

	// Positive controls over real IPC: ace_* allowed; read_file allowed when !DisableNativeTools.
	if d := runHook(`{"tool":"ace_read"}`, sockPath, token); d.Decision != "allow" {
		t.Fatalf("ace_read got %+v, want allow", d)
	}
	if d := runHook(`{"params":{"toolCall":{"name":"read_file"}}}`, sockPath, token); d.Decision != "allow" {
		t.Fatalf("nested read_file (DisableNativeTools=false) got %+v, want allow", d)
	}

	// Combined NativeShellDenyFatal || Profile.ToolPreset.NativeShellDenyFatal + DisableNativeTools=true.
	prof2 := prof
	prof2.ToolPreset.NativeShellDenyFatal = true
	prof2.EnginePassthrough.DisableNativeTools = true
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sid,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Command: fakeACPBinPath, NativeShellDenyFatal: false},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       prof2,
		WorktreePath:  worktree,
		PolicyContext: pctx,
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("mgr.RegisterSession prof2: %v", err)
	}
	pol, ok := mgr.PreToolUsePolicyLookup(sid)
	if !ok || !pol.NativeShellDenyFatal || !pol.DisableNativeTools {
		t.Fatalf("PreToolUsePolicyLookup = (%+v, %v), want combined NativeShellDenyFatal=true DisableNativeTools=true", pol, ok)
	}
	if d := runHook(`{"tool":"read_file"}`, sockPath, token); d.Decision != "deny" {
		t.Fatalf("read_file with DisableNativeTools=true got %+v, want deny", d)
	}
	if d := runHook(`{"tool":"ace_"}`, sockPath, token); d.Decision != "deny" {
		t.Fatalf("empty suffix ace_ got %+v, want deny", d)
	}
	for _, blocked := range []string{"bash", "sh", "exec", "exec_command", "execute_code", "powershell", "python", "write_file", "edit_file", "patch", "apply_patch", "delete_file", "remove_file", "move_file", "rename_file", "str_replace_editor", "str_replace_based_edit_tool", "notebook_edit"} {
		if d := EvaluatePreToolUse(blocked, pctx, false, false); d.Decision != "deny" {
			t.Fatalf("EvaluatePreToolUse(%q) in act mode got %+v, want deny", blocked, d)
		}
	}
}

func TestSanitizeSessionIDDefaultHookCtlFormatReanchorAndFingerprint(t *testing.T) {
	_, runtimeDir, _ := newIsolatedEnv(t)

	// 1. Adversarial SanitizeSessionID vectors.
	a := SanitizeSessionID("a:b")
	b := SanitizeSessionID("a/b")
	if a == b {
		t.Fatalf("SanitizeSessionID collision: a:b and a/b both became %q", a)
	}
	trav := SanitizeSessionID("../../etc/passwd")
	dotdot := SanitizeSessionID("..")
	dot := SanitizeSessionID(".")
	empty := SanitizeSessionID("")
	longID := SanitizeSessionID(strings.Repeat("x", 300))
	clean := SanitizeSessionID("valid-id.01_ok")
	for label, val := range map[string]string{"a:b": a, "a/b": b, "traversal": trav, "dotdot": dotdot, "dot": dot, "empty": empty, "long": longID} {
		if val == "" || val == "." || val == ".." || strings.ContainsAny(val, `/\:`) {
			t.Fatalf("unsafe SanitizeSessionID(%s) = %q", label, val)
		}
	}
	if len(longID) != 96+1+16 {
		t.Fatalf("long SanitizeSessionID len = %d (%q), want %d", len(longID), longID, 96+1+16)
	}
	if clean != "valid-id.01_ok" {
		t.Fatalf("clean SanitizeSessionID = %q, want valid-id.01_ok", clean)
	}

	// 2. WriteAddDirHooks defaults prefix to ["ctl"] unless basename is ace-ctl, emits agy-compliant
	// grouped PreToolUse + flat PreInvocation/PostInvocation/Stop, omits "argv", and shell-quotes Command.
	spec := config.EngineSpec{SupportsPreToolUseHook: true, SupportsMidTurnSteer: true}
	addDir, err := WriteAddDirHooks(runtimeDir, "s-def", "/opt/my bin/ace-lab", nil, spec)
	if err != nil {
		t.Fatalf("WriteAddDirHooks default: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(addDir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	if bytes.Contains(raw, []byte(`"argv"`)) {
		t.Fatalf("hooks.json must not emit unknown \"argv\" key: %s", string(raw))
	}
	var hf HooksFile
	if err := json.Unmarshal(raw, &hf); err != nil {
		t.Fatalf("unmarshal hooks.json: %v", err)
	}
	wantPreToolCmd := "'/opt/my bin/ace-lab' ctl pre-tool-use-hook"
	wantPreInvCmd := "'/opt/my bin/ace-lab' ctl pre-invocation-hook"
	wantPostInvCmd := "'/opt/my bin/ace-lab' ctl post-invocation-hook"
	wantStopCmd := "'/opt/my bin/ace-lab' ctl stop-hook"
	if len(hf.Hooks.PreToolUse) != 1 || hf.Hooks.PreToolUse[0].Matcher != "*" ||
		len(hf.Hooks.PreToolUse[0].Hooks) != 1 ||
		hf.Hooks.PreToolUse[0].Hooks[0].Type != "command" ||
		hf.Hooks.PreToolUse[0].Hooks[0].Command != wantPreToolCmd {
		t.Fatalf("unexpected PreToolUse hooks: %+v", hf.Hooks.PreToolUse)
	}
	if len(hf.Hooks.PreInvocation) != 1 || hf.Hooks.PreInvocation[0].Type != "command" || hf.Hooks.PreInvocation[0].Command != wantPreInvCmd {
		t.Fatalf("unexpected PreInvocation hooks: %+v", hf.Hooks.PreInvocation)
	}
	if len(hf.Hooks.PostInvocation) != 1 || hf.Hooks.PostInvocation[0].Type != "command" || hf.Hooks.PostInvocation[0].Command != wantPostInvCmd {
		t.Fatalf("unexpected PostInvocation hooks: %+v", hf.Hooks.PostInvocation)
	}
	if len(hf.Hooks.Stop) != 1 || hf.Hooks.Stop[0].Type != "command" || hf.Hooks.Stop[0].Command != wantStopCmd {
		t.Fatalf("unexpected Stop hooks: %+v", hf.Hooks.Stop)
	}
	// ace-ctl basename must NOT prepend "ctl".
	ctlDir, err := WriteAddDirHooks(runtimeDir, "s-ctl", "/abs/bin/ace-ctl", nil, spec)
	if err != nil {
		t.Fatalf("WriteAddDirHooks ace-ctl: %v", err)
	}
	ctlRaw, err := os.ReadFile(filepath.Join(ctlDir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatalf("read ace-ctl hooks.json: %v", err)
	}
	if bytes.Contains(ctlRaw, []byte(`"argv"`)) {
		t.Fatalf("ace-ctl hooks.json must not emit unknown \"argv\" key: %s", string(ctlRaw))
	}
	var ctlHF HooksFile
	if err := json.Unmarshal(ctlRaw, &ctlHF); err != nil {
		t.Fatalf("unmarshal ace-ctl hooks.json: %v", err)
	}
	if len(ctlHF.Hooks.PreToolUse) != 1 || ctlHF.Hooks.PreToolUse[0].Matcher != "*" ||
		len(ctlHF.Hooks.PreToolUse[0].Hooks) != 1 ||
		ctlHF.Hooks.PreToolUse[0].Hooks[0].Command != "/abs/bin/ace-ctl pre-tool-use-hook" {
		t.Fatalf("ace-ctl PreToolUse = %+v", ctlHF.Hooks.PreToolUse)
	}
	if len(ctlHF.Hooks.PreInvocation) != 1 || ctlHF.Hooks.PreInvocation[0].Command != "/abs/bin/ace-ctl pre-invocation-hook" {
		t.Fatalf("ace-ctl PreInvocation = %+v", ctlHF.Hooks.PreInvocation)
	}
	if len(ctlHF.Hooks.PostInvocation) != 1 || ctlHF.Hooks.PostInvocation[0].Command != "/abs/bin/ace-ctl post-invocation-hook" {
		t.Fatalf("ace-ctl PostInvocation = %+v", ctlHF.Hooks.PostInvocation)
	}
	if len(ctlHF.Hooks.Stop) != 1 || ctlHF.Hooks.Stop[0].Command != "/abs/bin/ace-ctl stop-hook" {
		t.Fatalf("ace-ctl Stop = %+v", ctlHF.Hooks.Stop)
	}

	// 3. FormatReanchor avoids double-wrapping.
	already := "<reanchor>\nworktree=/x\n</reanchor>"
	if got := FormatReanchor("<reanchor>\nworktree={worktree_path}\n</reanchor>", map[string]string{"worktree_path": "/x"}); got != already {
		t.Fatalf("FormatReanchor double-wrapped: %q", got)
	}
	if got := FormatReanchor("plain {worktree_path}", map[string]string{"worktree_path": "/x"}); got != "<reanchor>\nplain /x\n</reanchor>" {
		t.Fatalf("FormatReanchor plain = %q", got)
	}

	// 4. NormalizeErrorFingerprint UTF-8 rune-boundary cap at 4096 bytes & ephemeral temp path stripping.
	multi := strings.Repeat("a", 4095) + "あ" // 3-byte rune straddling byte 4096
	fpA := NormalizeErrorFingerprint(multi)
	fpB := NormalizeErrorFingerprint(strings.Repeat("a", 4095))
	if !utf8.ValidString(multi[:4095]) || fpA != fpB {
		t.Fatalf("NormalizeErrorFingerprint did not back off to valid UTF-8 rune boundary: %q vs %q", fpA, fpB)
	}
	t1 := NormalizeErrorFingerprint("open /tmp/run-123/file.go:10: failed")
	t2 := NormalizeErrorFingerprint("open /var/tmp/run-999/file.go:42: failed")
	t3 := NormalizeErrorFingerprint("open /var/folders/ab/cd/file.go:99: failed")
	if t1 != t2 || t2 != t3 {
		t.Fatalf("ephemeral temp paths did not normalize identically: %s %s %s", t1, t2, t3)
	}
}

func TestConcurrentEnqueueSteerAndPreInvocationHookZeroDrop(t *testing.T) {
	_, runtimeDir, _ := newIsolatedEnv(t)
	steerDir := filepath.Join(runtimeDir, "steer")
	ctx := context.Background()
	const acpSID = "acp-race:1"

	const producers = 4
	const perProducer = 25
	const total = producers * perProducer

	var mu sync.Mutex
	seen := make(map[string]int, total)
	drainOnce := func() {
		var out bytes.Buffer
		in := strings.NewReader(`{"conversationId":"` + acpSID + `"}`)
		if err := RunPreInvocationHook(ctx, in, &out, steerDir); err != nil {
			t.Errorf("RunPreInvocationHook: %v", err)
			return
		}
		trimmed := bytes.TrimSpace(out.Bytes())
		if string(trimmed) == "{}" {
			return
		}
		var resp struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if err := json.Unmarshal(trimmed, &resp); err != nil {
			t.Errorf("decode hook resp %q: %v", string(trimmed), err)
			return
		}
		for _, step := range resp.InjectSteps {
			msg := strings.TrimPrefix(step.SystemMessage.SystemMessage, "[User mid-turn steer]: ")
			for _, line := range strings.Split(msg, "\n") {
				if line != "" {
					mu.Lock()
					seen[line]++
					mu.Unlock()
				}
			}
		}
	}

	stopDrain := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			drainOnce()
			select {
			case <-stopDrain:
				drainOnce()
				return
			default:
			}
		}
	}()

	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(pid int) {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				msg := fmt.Sprintf("p%d-m%d", pid, i)
				if err := EnqueueSteer(ctx, steerDir, acpSID, msg); err != nil {
					t.Errorf("EnqueueSteer(%s): %v", msg, err)
				}
			}
		}(p)
	}
	wg.Wait()
	close(stopDrain)
	<-drainDone

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != total {
		t.Fatalf("got %d unique steer messages, want %d", len(seen), total)
	}
	for msg, cnt := range seen {
		if cnt != 1 {
			t.Fatalf("steer message %q observed %d times, want 1", msg, cnt)
		}
	}
	qPath, lPath := steerPaths(steerDir, acpSID)
	if _, err := os.Stat(qPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected queue %s unlinked after final drain, err=%v", qPath, err)
	}
	if _, err := os.Stat(lPath); err != nil {
		t.Fatalf("expected sidecar lock %s preserved, err=%v", lPath, err)
	}
}

func TestQuotaExhaustedPreservesPendingDeltasAndStopNoErrored(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-quota-delta"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	qg := &fakeQuotaGuard{err: quota.ErrQuotaExhausted}
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithQuotaGuard(qg))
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
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "blocked"}); !errors.Is(err, quota.ErrQuotaExhausted) {
		t.Fatalf("expected ErrQuotaExhausted, got %v", err)
	}
	if mgr.SessionNewCount() != 0 {
		t.Fatalf("S9 violation: SessionNewCount = %d, want 0 when quota rejected", mgr.SessionNewCount())
	}
	// Recover quota and verify preserved pendingDelta is sent on the next turn.
	qg.err = nil
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "allowed"})
	if err != nil {
		t.Fatalf("RunTurn after quota recovery: %v", err)
	}
	if !strings.Contains(res.PromptSent, "Mode switched to ask_plan.") || !res.StateDeltaAppended {
		t.Fatalf("pending delta lost on quota abort: %q", res.PromptSent)
	}

	// Verify StopSession mid-turn does NOT mark the session 'errored' in SQLite.
	releaseFile := filepath.Join(base, "never-written")
	readyCh := make(chan struct{}, 1)
	stopSID := "s-stop-clean"
	seedSessionRow(t, store, stopSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    stopSID,
		EngineID:     "fake",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				if ev.Kind == "fake_ready" && ev.Ready == "wait_release" {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession stopSID: %v", err)
	}
	turnDone := make(chan error, 1)
	go func() {
		_, e := mgr.RunTurn(ctx, TurnRequest{SessionID: stopSID, TurnSeq: 1, UserPrompt: "[FAKE:WAIT_RELEASE:" + releaseFile + "]"})
		turnDone <- e
	}()
	<-readyCh
	if err := mgr.StopSession(ctx, stopSID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	if terr := <-turnDone; !errors.Is(terr, context.Canceled) {
		t.Fatalf("stopped turn err = %v, want context.Canceled", terr)
	}
	var state string
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = ?;`, stopSID).Scan(&state); err != nil {
		t.Fatalf("query attention_state: %v", err)
	}
	if state == "errored" {
		t.Fatalf("StopSession erroneously marked session as errored")
	}

	// Pre-canceled ensureWorker must not publish a worker or leave add-dirs behind.
	cancelSID := "s-precanceled"
	seedSessionRow(t, store, cancelSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    cancelSID,
		EngineID:     "fake",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsPreToolUseHook: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession cancelSID: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := mgr.RunTurn(cctx, TurnRequest{SessionID: cancelSID, TurnSeq: 1, UserPrompt: "nope"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled RunTurn err = %v, want context.Canceled", err)
	}
	if mgr.WorkerPID(cancelSID) != 0 {
		t.Fatalf("pre-canceled session retained live worker pid")
	}
}

func TestSessionLoadPermissionAndQuestionsRoundTrips(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-load-cb"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	capFile := filepath.Join(base, "load-cap.jsonl")
	fc := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithClock(fc), WithManagerLimits(3, 60*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond))
	defer mgr.Shutdown(ctx)

	var permCalled, qCalled atomic.Bool
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "fake",
		EngineSpec: config.EngineSpec{
			Command:                    fakeACPBinPath,
			Args:                       []string{"--capture-file", capFile},
			SupportsSessionLoad:        true,
			SupportsSystemPromptAppend: true,
		},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		StaticPrefix:   "LOAD-PREFIX",
		RuntimeDir:     runtimeDir,
		UnattendedMode: true,
		Callbacks: WorkerCallbacks{
			OnPermission: func(req PermissionRequest) PermissionResponse {
				permCalled.Store(true)
				var resp PermissionResponse
				resp.Outcome.Outcome = "selected"
				resp.Outcome.OptionID = req.Options[1].OptionID
				return resp
			},
			OnQuestions: func(req QuestionsRequest) QuestionsResponse {
				qCalled.Store(true)
				return QuestionsResponse{Answers: map[string]string{req.Questions[0].ID: "fast"}}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	t1, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "[FAKE:REQUEST_PERMISSION]"})
	if err != nil || !permCalled.Load() || !strings.Contains(t1.AssistantText, "permission=selected:allow-once") {
		t.Fatalf("permission round-trip = (%+v, called=%v, err=%v)", t1, permCalled.Load(), err)
	}
	t2, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "[FAKE:ASK_QUESTIONS]"})
	if err != nil || !qCalled.Load() || !strings.Contains(t2.AssistantText, `"q1":"fast"`) {
		t.Fatalf("questions round-trip = (%+v, called=%v, err=%v)", t2, qCalled.Load(), err)
	}

	// Reap idle worker (preserving acpSessionID) -> next turn MUST invoke session/load, NOT session/new!
	newBefore := mgr.SessionNewCount()
	fc.Advance(61 * time.Second)
	if reaped := mgr.ReapIdle(); reaped != 1 {
		t.Fatalf("ReapIdle = %d, want 1", reaped)
	}
	t3, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 3, UserPrompt: "after reload"})
	if err != nil || t3.ACPSessionID != t1.ACPSessionID || mgr.SessionNewCount() != newBefore {
		t.Fatalf("session/load turn = (%+v, newCount=%d vs %d, err=%v)", t3, mgr.SessionNewCount(), newBefore, err)
	}
	entries := readCaptureEntries(t, capFile)
	sawLoad := false
	for _, ent := range entries {
		var kind string
		if err := json.Unmarshal(ent["kind"], &kind); err != nil || kind != "wire_in" {
			continue
		}
		var msg WireMessage
		if err := json.Unmarshal(ent["msg"], &msg); err != nil {
			t.Fatalf("decode capture msg: %v", err)
		}
		if msg.Method == "session/load" {
			var lp SessionLoadParams
			if err := json.Unmarshal(msg.Params, &lp); err != nil {
				t.Fatalf("decode session/load params: %v", err)
			}
			if lp.SessionID == t1.ACPSessionID {
				sawLoad = true
			}
		}
	}
	if !sawLoad {
		t.Fatalf("expected session/load wire frame for %q", t1.ACPSessionID)
	}

	// Verify default OnPermission and default unattended OnQuestions fallback handlers.
	defSID := "s-default-cb"
	seedSessionRow(t, store, defSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      defSID,
		EngineID:       "fake",
		EngineSpec:     config.EngineSpec{Command: fakeACPBinPath},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		RuntimeDir:     runtimeDir,
		UnattendedMode: true,
	}); err != nil {
		t.Fatalf("RegisterSession default cb: %v", err)
	}
	dp, err := mgr.RunTurn(ctx, TurnRequest{SessionID: defSID, TurnSeq: 1, UserPrompt: "[FAKE:REQUEST_PERMISSION]"})
	if err != nil || !strings.Contains(dp.AssistantText, "permission=selected:allow-once") {
		t.Fatalf("default permission = (%+v, %v)", dp, err)
	}
	dq, err := mgr.RunTurn(ctx, TurnRequest{SessionID: defSID, TurnSeq: 2, UserPrompt: "[FAKE:ASK_QUESTIONS]"})
	if err != nil || !strings.Contains(dq.AssistantText, `"q1":"thorough"`) {
		t.Fatalf("default unattended questions = (%+v, %v)", dq, err)
	}
}

func TestEnginePreTurnCommandFailClosedAndPGIDCleanup(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithManagerLimits(3, 60*time.Second, 180*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
	)
	defer mgr.Shutdown(ctx)

	// 1. PreTurnCommand succeeds (exit 0) and receives EngineSpec.Env -> turn runs normally.
	envMarker := filepath.Join(base, "preturn-env.txt")
	okSID := "s-preturn-ok"
	seedSessionRow(t, store, okSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: okSID,
		EngineID:  "pre-ok",
		EngineSpec: config.EngineSpec{
			Command:         fakeACPBinPath,
			Env:             map[string]string{"PRETURN_TOKEN": "ready-42"},
			PreTurnCommand:  []string{"sh", "-c", `printf "%s" "$PRETURN_TOKEN" > "$1"`, "sh", envMarker},
			PreTurnTimeoutS: 5,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession okSID: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: okSID, TurnSeq: 1, UserPrompt: "hello"})
	if err != nil {
		t.Fatalf("RunTurn with passing PreTurnCommand failed: %v", err)
	}
	if res.ACPSessionID == "" || mgr.SessionNewCount() != 1 {
		t.Fatalf("expected worker turn to execute, got res=%+v newCount=%d", res, mgr.SessionNewCount())
	}
	gotEnv, rerr := os.ReadFile(envMarker)
	if rerr != nil || string(gotEnv) != "ready-42" {
		t.Fatalf("PreTurnCommand env marker = (%q, %v), want ready-42", string(gotEnv), rerr)
	}

	// 2. PreTurnCommand fails (non-zero exit) -> fails closed BEFORE worker spawns, with output excerpt.
	failSID := "s-preturn-fail"
	seedSessionRow(t, store, failSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: failSID,
		EngineID:  "pre-fail",
		EngineSpec: config.EngineSpec{
			Command:         fakeACPBinPath,
			PreTurnCommand:  []string{"sh", "-c", `echo "endpoint unreachable 503" >&2; exit 23`},
			PreTurnTimeoutS: 5,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession failSID: %v", err)
	}
	newBeforeFail := mgr.SessionNewCount()
	_, err = mgr.RunTurn(ctx, TurnRequest{SessionID: failSID, TurnSeq: 1, UserPrompt: "must-not-run"})
	if err == nil {
		t.Fatalf("expected error from failing PreTurnCommand, got nil")
	}
	if !strings.Contains(err.Error(), "endpoint unreachable 503") {
		t.Fatalf("expected output excerpt in error, got: %v", err)
	}
	if mgr.SessionNewCount() != newBeforeFail || mgr.WorkerPID(failSID) != 0 {
		t.Fatalf("S9 violation: worker spawned despite PreTurnCommand failure (newCount=%d vs %d, pid=%d)",
			mgr.SessionNewCount(), newBeforeFail, mgr.WorkerPID(failSID))
	}

	// 3. PreTurnCommand times out -> kills child + grandchild process group cleanly without orphan leak.
	pidFile := filepath.Join(base, "grandchild.pid")
	timeoutSID := "s-preturn-timeout"
	seedSessionRow(t, store, timeoutSID, worktree, time.Now().Unix())
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: timeoutSID,
		EngineID:  "pre-timeout",
		EngineSpec: config.EngineSpec{
			Command:         fakeACPBinPath,
			PreTurnCommand:  []string{"sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", pidFile},
			PreTurnTimeoutS: 1,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession timeoutSID: %v", err)
	}
	newBeforeTimeout := mgr.SessionNewCount()
	_, err = mgr.RunTurn(ctx, TurnRequest{SessionID: timeoutSID, TurnSeq: 1, UserPrompt: "must-not-run-timeout"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on PreTurnCommand timeout, got: %v", err)
	}
	if mgr.SessionNewCount() != newBeforeTimeout || mgr.WorkerPID(timeoutSID) != 0 {
		t.Fatalf("S9 violation: worker spawned despite PreTurnCommand timeout (newCount=%d vs %d, pid=%d)",
			mgr.SessionNewCount(), newBeforeTimeout, mgr.WorkerPID(timeoutSID))
	}
	pidBytes, perr := os.ReadFile(pidFile)
	if perr != nil {
		t.Fatalf("read grandchild pidFile %s: %v", pidFile, perr)
	}
	pidStr := strings.TrimSpace(string(pidBytes))
	gpid, cerr := strconv.Atoi(pidStr)
	if cerr != nil || gpid <= 0 {
		t.Fatalf("parse grandchild PID %q: pid=%d err=%v", pidStr, gpid, cerr)
	}
	if kerr := syscall.Kill(gpid, 0); !errors.Is(kerr, syscall.ESRCH) {
		t.Fatalf("orphan grandchild PID %d survived PreTurnCommand PGID kill (kill(0)=%v)", gpid, kerr)
	}
}

type stubEngineDriver struct {
	mu          sync.Mutex
	lastUsed    time.Time
	clock       config.Clock
	newCalls    int
	promptCalls int
	steerTexts  []string
	closed      bool
	promptBlock chan struct{}
	promptReady chan struct{}
}

func (d *stubEngineDriver) PID() int { return 0 }
func (d *stubEngineDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubEngineDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *stubEngineDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.newCalls++
	d.mu.Unlock()
	return "stub-sid-" + p.SessionID, nil
}
func (d *stubEngineDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *stubEngineDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "stub-fork-" + p.SessionID, nil
}
func (d *stubEngineDriver) Prompt(ctx context.Context, _ string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	d.promptCalls++
	ready := d.promptReady
	block := d.promptBlock
	d.mu.Unlock()
	if ready != nil {
		close(ready)
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return SessionPromptResult{}, ctx.Err()
		}
	}
	return SessionPromptResult{Text: "stub-reply:" + blocks[0].Text, StopReason: "end_turn"}, nil
}
func (d *stubEngineDriver) Steer(_ context.Context, _, text string) (bool, error) {
	d.mu.Lock()
	d.steerTexts = append(d.steerTexts, text)
	d.mu.Unlock()
	return true, nil
}
func (d *stubEngineDriver) CancelSession(_ string) error { return nil }
func (d *stubEngineDriver) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
}

func TestCustomDriverFactoryToolListerPreToolUseAndMiddlewareHardening(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	clk := config.NewFakeClock(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, clk)
	bus := notify.NewEventBus(16)
	ctx := context.Background()

	// 1. Custom HTTP middleware inspecting role_id/model_id and fail-open OnWarning.
	var receivedRole, receivedModel string
	mwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			SessionID string `json:"session_id"`
			TurnSeq   int    `json:"turn_seq"`
			Stage     string `json:"stage"`
			RoleID    string `json:"role_id"`
			ModelID   string `json:"model_id"`
			Text      string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		receivedRole = payload.RoleID
		receivedModel = payload.ModelID
		if r.URL.Path == "/fail-open" {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"text": "[mw]" + payload.Text}); err != nil {
			return
		}
	}))
	defer mwServer.Close()

	mwOK, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "mw-ok",
		Kind:     "http_json",
		Stage:    "pre_prompt",
		Endpoint: mwServer.URL + "/ok",
		TimeoutS: 5,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec ok: %v", err)
	}
	mwFailOpen, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
		ID:       "mw-fo",
		Kind:     "http_json",
		Stage:    "pre_prompt",
		Endpoint: mwServer.URL + "/fail-open",
		TimeoutS: 5,
		FailOpen: true,
	})
	if err != nil {
		t.Fatalf("NewMiddlewareFromSpec fail_open: %v", err)
	}
	chain := NewMiddlewareChain(mwOK)
	chain.Register(mwFailOpen)

	evSub := bus.Subscribe(16)
	defer evSub.Close()

	stubDrv := &stubEngineDriver{
		clock:       clk,
		lastUsed:    clk.Now(),
		promptReady: make(chan struct{}),
		promptBlock: make(chan struct{}),
	}
	customToolLister := func(prof config.ModelBehaviorProfile) []mcp.ToolDefinition {
		defs := mcp.ListTools(prof)
		return append(defs, mcp.ToolDefinition{Name: "plugin_custom_tool"})
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(clk),
		WithMiddlewareChain(chain),
		WithToolLister(customToolLister),
		WithDriverFactory("custom_http", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return stubDrv, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	sid := "s-custom-driver"
	seedSessionRow(t, store, sid, worktree, clk.Now().Unix())
	prof := defaultProfile()
	prof.WorkflowPolicy.Middleware = []string{"mw-ok", "mw-fo"}

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:       sid,
		EngineID:        "custom-eng",
		EngineSpec:      config.EngineSpec{Kind: "custom_http"},
		ModelID:         "model-x",
		RoleID:          config.RoleImplementer,
		Profile:         prof,
		WorktreePath:    worktree,
		RuntimeDir:      runtimeDir,
		ExtraMCPServers: []MCPServerSpec{{Name: "extsrv", Command: "true"}},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Verify PreToolUsePolicyLookup populates AllowedToolNames & AllowedToolPrefixes.
	pol, ok := mgr.PreToolUsePolicyLookup(sid)
	if !ok {
		t.Fatal("PreToolUsePolicyLookup returned false")
	}
	if !pol.AllowedToolNames["plugin_custom_tool"] {
		t.Fatalf("expected plugin_custom_tool in AllowedToolNames, got %+v", pol.AllowedToolNames)
	}
	if dec := EvaluatePreToolUseWithPolicy("plugin_custom_tool", pol); dec.Decision != "allow" {
		t.Fatalf("expected plugin_custom_tool allowed, got %+v", dec)
	}
	if dec := EvaluatePreToolUseWithPolicy("extsrv_ping", pol); dec.Decision != "allow" {
		t.Fatalf("expected extsrv_ping allowed by prefix, got %+v", dec)
	}
	if dec := EvaluatePreToolUseWithPolicy("bash", pol); dec.Decision != "deny" {
		t.Fatalf("expected bash denied, got %+v", dec)
	}

	// RunTurn in background so we can exercise mid-turn Steer via custom EngineDriver.
	type turnOut struct {
		res TurnResult
		err error
	}
	turnCh := make(chan turnOut, 1)
	go func() {
		r, rerr := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello"})
		turnCh <- turnOut{res: r, err: rerr}
	}()

	<-stubDrv.promptReady
	deliv, serr := mgr.Steer(ctx, sid, "mid-turn-note")
	if serr != nil || deliv.Mode != "steer" {
		t.Fatalf("Steer = (%+v, %v), want mode=steer", deliv, serr)
	}
	close(stubDrv.promptBlock)

	out := <-turnCh
	if out.err != nil {
		t.Fatalf("RunTurn custom driver: %v", out.err)
	}
	if out.res.AssistantText != "stub-reply:[mw]hello" {
		t.Fatalf("unexpected AssistantText: %q", out.res.AssistantText)
	}
	if receivedRole != string(config.RoleImplementer) || receivedModel != "model-x" {
		t.Fatalf("middleware wire payload missing role_id/model_id: role=%q model=%q", receivedRole, receivedModel)
	}
	// Verify OnWarning emitted a notify.Event with Kind=="warning" for fail-open middleware.
	select {
	case ev := <-evSub.C():
		if ev.Kind != "warning" || !strings.Contains(ev.Summary, "mw-fo") {
			t.Fatalf("unexpected warning event: %+v", ev)
		}
	default:
		t.Fatal("expected warning event on EventBus when fail_open middleware failed")
	}

	if err := mgr.StopSession(ctx, sid); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	stubDrv.mu.Lock()
	closed := stubDrv.closed
	steers := append([]string(nil), stubDrv.steerTexts...)
	stubDrv.mu.Unlock()
	if !closed || len(steers) != 1 || steers[0] != "mid-turn-note" {
		t.Fatalf("stub driver state: closed=%v steers=%v", closed, steers)
	}
}

func TestFormatReanchorDefaultsAndInheritedSingleBlock(t *testing.T) {
	// Missing vars must never leak raw {var} placeholders.
	rawTmpl := "<reanchor>Projects: {project_monograms} ({worktree_path}) | Targets: {target_paths} | Gates: {gate_names} | Strikes left: {remaining_strikes}</reanchor>"
	gotDefault := FormatReanchor(rawTmpl, nil)
	wantDefault := "<reanchor>Projects: GN (none) | Targets: none | Gates: none | Strikes left: 3</reanchor>"
	if gotDefault != wantDefault {
		t.Fatalf("FormatReanchor(nil) = %q, want %q", gotDefault, wantDefault)
	}

	// Inherited parent <reanchor>...</reanchor> + child addendum normalizes into ONE <reanchor> block.
	mergedAddendum := rawTmpl + "\nVerify file paths outside code fences before completion."
	gotMerged := FormatReanchor(mergedAddendum, map[string]string{
		"project_monograms": "AL",
		"worktree_path":     "/repo/al",
		"target_paths":      "a.go, b.go",
		"gate_names":        "go-test",
		"remaining_strikes": "2",
	})
	wantMerged := "<reanchor>\nProjects: AL (/repo/al) | Targets: a.go, b.go | Gates: go-test | Strikes left: 2\nVerify file paths outside code fences before completion.\n</reanchor>"
	if gotMerged != wantMerged {
		t.Fatalf("FormatReanchor merged addendum = %q, want %q", gotMerged, wantMerged)
	}
	if strings.Count(gotMerged, "<reanchor") != 1 || strings.Count(gotMerged, "</reanchor>") != 1 {
		t.Fatalf("expected exactly one <reanchor> tag, got:\n%s", gotMerged)
	}

	// Inherited duplicate <reanchor>...</reanchor> lines collapse into ONE <reanchor> block.
	dupTmpl := "<reanchor>Line 1 {project_monograms}</reanchor>\n<reanchor>Line 2 {worktree_path}</reanchor>"
	gotDup := FormatReanchor(dupTmpl, map[string]string{"project_monograms": "PF", "worktree_path": "/wt"})
	wantDup := "<reanchor>\nLine 1 PF\nLine 2 /wt\n</reanchor>"
	if gotDup != wantDup {
		t.Fatalf("FormatReanchor duplicate tags = %q, want %q", gotDup, wantDup)
	}
}

func TestPerEngineActivityTimeoutAndMCPKeepalive(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	sid := "s-per-engine-timeout"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	// Manager default is 10s, but EngineSpec overrides to 30s.
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithManagerLimits(3, 600*time.Second, 10*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
	)
	defer mgr.Shutdown(ctx)

	armedCh := make(chan struct{}, 2)
	tickCh := make(chan time.Duration, 4)
	pidFile := filepath.Join(base, "hang.pid")
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "slow-reasoning",
		EngineSpec: config.EngineSpec{
			Command:          fakeACPBinPath,
			ActivityTimeoutS: 30,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Callbacks: WorkerCallbacks{
			OnWatchdogArmed: func() {
				select {
				case armedCh <- struct{}{}:
				default:
				}
			},
			OnWatchdogTick: func(_, remaining time.Duration) {
				select {
				case tickCh <- remaining:
				default:
				}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, rerr := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "[FAKE:HANG_STDOUT:" + pidFile + "]",
		})
		errCh <- rerr
	}()

	select {
	case <-armedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("watchdog never armed")
	}

	// Advance 20s (> manager default 10s, < engine override 30s): NotifySessionActivity keeps it alive.
	fc.Advance(20 * time.Second)
	mgr.NotifySessionActivity(sid)
	// Advance another 10s (total 30s from start, 10s since keepalive): watchdog ticks and re-arms for 20s.
	fc.Advance(10 * time.Second)
	select {
	case rem := <-tickCh:
		if rem != 20*time.Second {
			t.Fatalf("remaining after keepalive = %s, want 20s", rem)
		}
	case err := <-errCh:
		t.Fatalf("timed out prematurely despite engine activity_timeout_s=30 + keepalive: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("expected watchdog re-arm tick")
	}

	// Advance 20s with no activity -> now reaches 30s silence and fires ErrActivityTimeout.
	fc.Advance(20 * time.Second)
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrActivityTimeout) {
			t.Fatalf("err = %v, want ErrActivityTimeout", err)
		}
		if !strings.Contains(err.Error(), "30s") {
			t.Fatalf("err = %q, want 30s engine timeout", err.Error())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected ErrActivityTimeout after 30s silence")
	}
}

type loadFallbackDriver struct {
	mu           sync.Mutex
	loadCalls    []string
	newCalls     int
	failLoad     bool
	loadErr      error
	lastPrompts  []string
	nextNewIndex int
}

func (d *loadFallbackDriver) PID() int            { return 0 }
func (d *loadFallbackDriver) LastUsed() time.Time { return time.Now() }
func (d *loadFallbackDriver) Touch()              {}
func (d *loadFallbackDriver) Close()              {}
func (d *loadFallbackDriver) NewSession(_ context.Context, _ DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.newCalls++
	d.nextNewIndex++
	return fmt.Sprintf("fresh-sid-%d", d.nextNewIndex), nil
}
func (d *loadFallbackDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadCalls = append(d.loadCalls, p.ProviderSessionID)
	if d.loadErr != nil {
		return "", d.loadErr
	}
	if d.failLoad {
		return "", &RPCError{Code: -32004, Message: "session not found"}
	}
	return p.ProviderSessionID, nil
}
func (d *loadFallbackDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *loadFallbackDriver) Prompt(_ context.Context, _ string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	if len(blocks) > 0 {
		d.lastPrompts = append(d.lastPrompts, blocks[0].Text)
	}
	d.mu.Unlock()
	return SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (d *loadFallbackDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *loadFallbackDriver) CancelSession(string) error                          { return nil }

// TestSessionLoadModelMismatchSkipsNewSessionFallback verifies that a deterministic
// ErrModelMismatch surfaced by session/load is never retried through session/new: the
// manager must surface the mismatch instead of burning a fallback session/new call.
func TestSessionLoadModelMismatchSkipsNewSessionFallback(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	sid := "s-restore-model-mismatch"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET engine_id = 'eng', model_id = 'm1', acp_session_ref = 'persisted-acp-mm' WHERE id = ?;`, sid); err != nil {
		t.Fatalf("seed acp_session_ref: %v", err)
	}
	drv := &loadFallbackDriver{loadErr: fmt.Errorf("%w: requested %q, engine reported %q", ErrModelMismatch, "target-model", "fallback-other")}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_load_mismatch", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_load_mismatch", SupportsSessionLoad: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "continue"})
	if !errors.Is(err, ErrModelMismatch) {
		t.Fatalf("RunTurn err = %v, want ErrModelMismatch", err)
	}
	if drv.newCalls != 0 || mgr.SessionNewCount() != 0 {
		t.Fatalf("session/load ErrModelMismatch fell back to session/new: newCalls=%d newCount=%d, want 0",
			drv.newCalls, mgr.SessionNewCount())
	}
	if len(drv.loadCalls) != 1 || drv.loadCalls[0] != "persisted-acp-mm" {
		t.Fatalf("LoadSession calls = %v, want exactly [persisted-acp-mm]", drv.loadCalls)
	}
}

func TestSessionLoadRestoresPersistedRefAndFallsBackOnError(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	// Subtest 1: New WorkerManager (simulated daemon restart) restores persisted acp_session_ref and calls LoadSession.
	sid1 := "s-restore-ok"
	seedSessionRow(t, store, sid1, worktree, fc.Now().Unix())
	// The persisted row must carry the same engine_id and model_id as the registering
	// config: populatePersistedACPRef deliberately refuses to hydrate a provider session
	// ref that belongs to a different engine or model.
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET engine_id = 'eng', model_id = 'm1', acp_session_ref = 'persisted-acp-42' WHERE id = ?;`, sid1); err != nil {
		t.Fatalf("seed acp_session_ref: %v", err)
	}
	drv1 := &loadFallbackDriver{}
	mgr1 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_load", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drv1, nil
		}),
	)
	defer mgr1.Shutdown(ctx)
	if err := mgr1.RegisterSession(SessionConfig{
		SessionID:    sid1,
		EngineID:     "eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_load", SupportsSessionLoad: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession sid1: %v", err)
	}
	res1, err := mgr1.RunTurn(ctx, TurnRequest{SessionID: sid1, TurnSeq: 2, UserPrompt: "continue"})
	if err != nil {
		t.Fatalf("RunTurn sid1: %v", err)
	}
	if res1.ACPSessionID != "persisted-acp-42" || drv1.newCalls != 0 || len(drv1.loadCalls) != 1 || drv1.loadCalls[0] != "persisted-acp-42" {
		t.Fatalf("expected LoadSession(persisted-acp-42) with 0 NewSession calls; got sid=%q new=%d loads=%v", res1.ACPSessionID, drv1.newCalls, drv1.loadCalls)
	}

	// Subtest 2: When LoadSession fails with RPC error, ensureDriver falls back to NewSession + Stage 1 replay prefix.
	sid2 := "s-restore-fallback"
	seedSessionRow(t, store, sid2, worktree, fc.Now().Unix())
	drv2 := &loadFallbackDriver{failLoad: true}
	mgr2 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_load_fail", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drv2, nil
		}),
	)
	defer mgr2.Shutdown(ctx)
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:     sid2,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Kind: "stub_load_fail", SupportsSessionLoad: true},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		ACPSessionRef: "stale-acp-99",
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession sid2: %v", err)
	}
	res2, err := mgr2.RunTurn(ctx, TurnRequest{
		SessionID:  sid2,
		TurnSeq:    2,
		UserPrompt: "after stale ref",
		History: []TurnRecord{
			{TurnSeq: 1, UserPrompt: "prior question", Assistant: "prior answer"},
		},
	})
	if err != nil {
		t.Fatalf("RunTurn sid2 fallback: %v", err)
	}
	if res2.ACPSessionID != "fresh-sid-1" || drv2.newCalls != 1 || len(drv2.loadCalls) != 1 || drv2.loadCalls[0] != "stale-acp-99" {
		t.Fatalf("expected LoadSession fallback to fresh-sid-1; got sid=%q new=%d loads=%v", res2.ACPSessionID, drv2.newCalls, drv2.loadCalls)
	}
	if !strings.Contains(res2.PromptSent, "prior question") || !strings.Contains(res2.PromptSent, "prior answer") {
		t.Fatalf("fallback prompt missing Stage 1 replay history:\n%s", res2.PromptSent)
	}

	// Subtest 3: a persisted acp_session_ref must never be hydrated for a foreign engine
	// (sessions.engine_id != cfg.EngineID, for example an engine switch routerplus ->
	// agy-acp) nor for an engine that cannot resume via session/load. Both cases must
	// start from a fresh NewSession with 0 LoadSession calls.
	for _, tc := range []struct {
		name                string
		storedEngineID      string
		cfgEngineID         string
		supportsSessionLoad bool
	}{
		{name: "foreign_engine_switch", storedEngineID: "routerplus", cfgEngineID: "agy-acp", supportsSessionLoad: true},
		{name: "engine_without_session_load", storedEngineID: "eng", cfgEngineID: "eng", supportsSessionLoad: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := "s-foreign-" + tc.name
			seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
			if _, err := store.Writer().ExecContext(ctx,
				`UPDATE sessions SET engine_id = ?, acp_session_ref = 'foreign-acp-7' WHERE id = ?;`,
				tc.storedEngineID, sid); err != nil {
				t.Fatalf("seed foreign acp_session_ref: %v", err)
			}
			drv := &loadFallbackDriver{}
			kind := "stub_foreign_" + tc.name
			mgr := NewWorkerManager(
				WithStore(store),
				WithBlobStore(bs),
				WithClock(fc),
				WithDriverFactory(kind, func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
					return drv, nil
				}),
			)
			defer mgr.Shutdown(ctx)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     tc.cfgEngineID,
				EngineSpec:   config.EngineSpec{Kind: kind, SupportsSessionLoad: tc.supportsSessionLoad},
				ModelID:      "m1",
				RoleID:       config.RoleImplementer,
				Profile:      defaultProfile(),
				WorktreePath: worktree,
				RuntimeDir:   runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "engine switched"})
			if err != nil {
				t.Fatalf("RunTurn %s: %v", sid, err)
			}
			if len(drv.loadCalls) != 0 || drv.newCalls != 1 || res.ACPSessionID != "fresh-sid-1" {
				t.Fatalf("foreign acp_session_ref must not hydrate: sid=%q new=%d loads=%v, want fresh-sid-1 with 0 loads",
					res.ACPSessionID, drv.newCalls, drv.loadCalls)
			}
		})
	}
}

type sessionLoadErrDriver struct {
	mu        sync.Mutex
	loadErr   error
	newErr    error
	loadCalls []string
	newCalls  int
}

func (d *sessionLoadErrDriver) PID() int            { return 0 }
func (d *sessionLoadErrDriver) LastUsed() time.Time { return time.Now() }
func (d *sessionLoadErrDriver) Touch()              {}
func (d *sessionLoadErrDriver) Close()              {}
func (d *sessionLoadErrDriver) NewSession(_ context.Context, _ DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.newCalls++
	if d.newErr != nil {
		return "", d.newErr
	}
	return "fresh-load-sid", nil
}
func (d *sessionLoadErrDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadCalls = append(d.loadCalls, p.ProviderSessionID)
	if d.loadErr != nil {
		return "", d.loadErr
	}
	return p.ProviderSessionID, nil
}
func (d *sessionLoadErrDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *sessionLoadErrDriver) Prompt(_ context.Context, _ string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	text := ""
	if len(blocks) > 0 {
		text = blocks[0].Text
	}
	return SessionPromptResult{StopReason: "end_turn", Text: "ok:" + text}, nil
}
func (d *sessionLoadErrDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *sessionLoadErrDriver) CancelSession(string) error { return nil }
func (d *sessionLoadErrDriver) snapshot() (int, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.newCalls, append([]string(nil), d.loadCalls...)
}

func drainEventBusWarnings(sub *notify.Subscription) []notify.Event {
	var warnings []notify.Event
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind == "warning" {
				warnings = append(warnings, ev)
			}
		default:
			return warnings
		}
	}
}

func TestSessionLoadNotFoundRPCErrorRecoversWithoutWarning(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC))
	cases := []struct {
		name    string
		loadErr error
	}{
		{name: "code -32002 Session not found", loadErr: &RPCError{Code: -32002, Message: "Session not found: 01MB1033193VPFKF4W478X79B7"}},
		{name: "code -32004 session not found", loadErr: &RPCError{Code: -32004, Message: "session not found"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, runtimeDir, worktree := newIsolatedEnv(t)
			store, bs := openACPStore(t, base, fc)
			bus := notify.NewEventBus(32)
			sub := bus.Subscribe(32)
			defer sub.Close()

			sid := "s-load-not-found"
			seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
			drv := &sessionLoadErrDriver{loadErr: tc.loadErr}
			mgr := NewWorkerManager(
				WithStore(store),
				WithBlobStore(bs),
				WithEventBus(bus),
				WithClock(fc),
				WithDriverFactory("stub_load_notfound", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
					return drv, nil
				}),
			)
			defer mgr.Shutdown(ctx)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:     sid,
				EngineID:      "eng",
				EngineSpec:    config.EngineSpec{Kind: "stub_load_notfound", SupportsSessionLoad: true},
				ModelID:       "m1",
				RoleID:        config.RoleImplementer,
				Profile:       defaultProfile(),
				WorktreePath:  worktree,
				ACPSessionRef: "stale-provider-sid",
				RuntimeDir:    runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession: %v", err)
			}
			res, err := mgr.RunTurn(ctx, TurnRequest{
				SessionID:  sid,
				TurnSeq:    2,
				UserPrompt: "continue after stale session",
				History: []TurnRecord{
					{TurnSeq: 1, UserPrompt: "prior question", Assistant: "prior answer"},
				},
			})
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			newCalls, loadCalls := drv.snapshot()
			if newCalls != 1 || len(loadCalls) != 1 || loadCalls[0] != "stale-provider-sid" {
				t.Fatalf("expected LoadSession(stale-provider-sid) then 1 NewSession; got new=%d loads=%v", newCalls, loadCalls)
			}
			if res.ACPSessionID != "fresh-load-sid" {
				t.Fatalf("ACPSessionID = %q, want fresh-load-sid", res.ACPSessionID)
			}
			if !strings.Contains(res.PromptSent, "prior question") || !strings.Contains(res.PromptSent, "prior answer") {
				t.Fatalf("Stage 1 replay missing history:\n%s", res.PromptSent)
			}
			if warnings := drainEventBusWarnings(sub); len(warnings) != 0 {
				t.Fatalf("expected 0 warning events for not-found recovery, got %d: %+v", len(warnings), warnings)
			}
		})
	}
}

func TestSessionLoadUnexpectedRPCErrorRecoversWithWarning(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC))
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, fc)
	bus := notify.NewEventBus(32)
	sub := bus.Subscribe(32)
	defer sub.Close()

	sid := "s-load-unexpected-err"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	drv := &sessionLoadErrDriver{loadErr: &RPCError{Code: -32603, Message: "internal error"}}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithDriverFactory("stub_load_unexpected", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sid,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Kind: "stub_load_unexpected", SupportsSessionLoad: true},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		ACPSessionRef: "stale-provider-sid",
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "after unexpected load error"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	newCalls, loadCalls := drv.snapshot()
	if newCalls != 1 || len(loadCalls) != 1 || loadCalls[0] != "stale-provider-sid" {
		t.Fatalf("expected LoadSession(stale-provider-sid) then 1 NewSession; got new=%d loads=%v", newCalls, loadCalls)
	}
	if res.ACPSessionID != "fresh-load-sid" {
		t.Fatalf("ACPSessionID = %q, want fresh-load-sid", res.ACPSessionID)
	}
	warnings := drainEventBusWarnings(sub)
	if len(warnings) != 1 {
		t.Fatalf("expected exactly 1 warning event, got %d: %+v", len(warnings), warnings)
	}
	w := warnings[0]
	if w.SessionID != sid ||
		!strings.Contains(w.Summary, "session/load failed for stale-provider-sid") ||
		!strings.Contains(w.Summary, "internal error") ||
		!strings.Contains(w.Summary, "falling back to session/new") {
		t.Fatalf("unexpected warning event: %+v", w)
	}
}

func TestSessionLoadNonSessionRPCErrorStillWarnsOnFallback(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 40, 0, 0, time.UTC))
	cases := []struct {
		name    string
		loadErr error
	}{
		{name: "code -32603 model not found", loadErr: &RPCError{Code: -32603, Message: "model not found"}},
		{name: "code -32603 token expired", loadErr: &RPCError{Code: -32603, Message: "token expired"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if isSessionLoadNotFoundErr(tc.loadErr) {
				t.Fatalf("isSessionLoadNotFoundErr(%v) = true, want false (non-session RPC error must not be swallowed)", tc.loadErr)
			}
			base, runtimeDir, worktree := newIsolatedEnv(t)
			store, bs := openACPStore(t, base, fc)
			bus := notify.NewEventBus(32)
			sub := bus.Subscribe(32)
			defer sub.Close()

			sid := "s-load-nonsession-rpc"
			seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
			drv := &sessionLoadErrDriver{loadErr: tc.loadErr}
			mgr := NewWorkerManager(
				WithStore(store),
				WithBlobStore(bs),
				WithEventBus(bus),
				WithClock(fc),
				WithDriverFactory("stub_load_nonsession", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
					return drv, nil
				}),
			)
			defer mgr.Shutdown(ctx)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:     sid,
				EngineID:      "eng",
				EngineSpec:    config.EngineSpec{Kind: "stub_load_nonsession", SupportsSessionLoad: true},
				ModelID:       "m1",
				RoleID:        config.RoleImplementer,
				Profile:       defaultProfile(),
				WorktreePath:  worktree,
				ACPSessionRef: "stale-provider-sid",
				RuntimeDir:    runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession: %v", err)
			}
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "after non-session rpc error"})
			if err != nil {
				t.Fatalf("RunTurn: %v", err)
			}
			newCalls, loadCalls := drv.snapshot()
			if newCalls != 1 || len(loadCalls) != 1 || loadCalls[0] != "stale-provider-sid" {
				t.Fatalf("expected LoadSession(stale-provider-sid) then 1 NewSession; got new=%d loads=%v", newCalls, loadCalls)
			}
			if res.ACPSessionID != "fresh-load-sid" {
				t.Fatalf("ACPSessionID = %q, want fresh-load-sid", res.ACPSessionID)
			}
			warnings := drainEventBusWarnings(sub)
			if len(warnings) != 1 {
				t.Fatalf("expected exactly 1 warning event for non-session RPC error, got %d: %+v", len(warnings), warnings)
			}
			w := warnings[0]
			if w.SessionID != sid ||
				!strings.Contains(w.Summary, "session/load failed for stale-provider-sid") ||
				!strings.Contains(w.Summary, tc.loadErr.Error()) ||
				!strings.Contains(w.Summary, "falling back to session/new") {
				t.Fatalf("unexpected warning event: %+v", w)
			}
		})
	}
}

func TestSessionLoadAndNewSessionFailureEmitsNoWarning(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 45, 0, 0, time.UTC))
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, fc)
	bus := notify.NewEventBus(32)
	sub := bus.Subscribe(32)
	defer sub.Close()

	sid := "s-load-and-new-fail"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
	drv := &sessionLoadErrDriver{
		loadErr: &RPCError{Code: -32002, Message: "Session not found: 01MB1033193VPFKF4W478X79B7"},
		newErr:  errors.New("provider spawn failed"),
	}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithDriverFactory("stub_load_and_new_fail", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drv, nil
		}),
	)
	defer mgr.Shutdown(ctx)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sid,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Kind: "stub_load_and_new_fail", SupportsSessionLoad: true},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		ACPSessionRef: "stale-provider-sid",
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "both fail"})
	if err == nil {
		t.Fatalf("expected RunTurn error when session/load and session/new both fail; got res=%+v", res)
	}
	if !strings.Contains(err.Error(), "provider spawn failed") {
		t.Fatalf("RunTurn error = %v, want provider spawn failed", err)
	}
	newCalls, loadCalls := drv.snapshot()
	if newCalls != 1 || len(loadCalls) != 1 || loadCalls[0] != "stale-provider-sid" {
		t.Fatalf("expected LoadSession(stale-provider-sid) then 1 NewSession attempt; got new=%d loads=%v", newCalls, loadCalls)
	}
	if warnings := drainEventBusWarnings(sub); len(warnings) != 0 {
		t.Fatalf("expected 0 warning events when session/new also fails, got %d: %+v", len(warnings), warnings)
	}
}

func TestRegisterSessionEngineChangeClearsStaleACPSessionID(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC))
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, fc)

	t.Run("different engine clears stale acpSessionID", func(t *testing.T) {
		sid := "s-engine-switch"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
		drv := &sessionLoadErrDriver{}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_new_engine", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		defer mgr.Shutdown(ctx)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:     sid,
			EngineID:      "eng-openai-http",
			EngineSpec:    config.EngineSpec{Kind: "stub_old_engine", SupportsSessionLoad: true},
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			ACPSessionRef: "01MB1033193VPFKF4W478X79B7",
			RuntimeDir:    runtimeDir,
		}); err != nil {
			t.Fatalf("first RegisterSession: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-agy-acp",
			EngineSpec:   config.EngineSpec{Kind: "stub_new_engine", SupportsSessionLoad: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("second RegisterSession: %v", err)
		}
		mgr.mu.Lock()
		ms := mgr.sessions[sid]
		mgr.mu.Unlock()
		if ms == nil {
			t.Fatalf("session %s not registered", sid)
		}
		ms.mu.Lock()
		staleSID := ms.acpSessionID
		staleHash := ms.frozenPrefixSHA256
		ms.mu.Unlock()
		if staleSID != "" || staleHash != "" {
			t.Fatalf("expected cleared acpSessionID/frozenPrefixSHA256 after engine change; got (%q, %q)", staleSID, staleHash)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello new engine"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		newCalls, loadCalls := drv.snapshot()
		if len(loadCalls) != 0 {
			t.Fatalf("expected 0 LoadSession calls after engine change; got %v", loadCalls)
		}
		if newCalls != 1 || res.ACPSessionID != "fresh-load-sid" {
			t.Fatalf("expected 1 NewSession to fresh-load-sid; got new=%d sid=%q", newCalls, res.ACPSessionID)
		}
	})

	t.Run("different engine clears stale acpSessionID even when stale ref is re-supplied", func(t *testing.T) {
		sid := "s-engine-switch-stale-ref"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
		drv := &sessionLoadErrDriver{}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_new_engine", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		defer mgr.Shutdown(ctx)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:     sid,
			EngineID:      "eng-openai-http",
			EngineSpec:    config.EngineSpec{Kind: "stub_old_engine", SupportsSessionLoad: true},
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			ACPSessionRef: "01MB1033193VPFKF4W478X79B7",
			RuntimeDir:    runtimeDir,
		}); err != nil {
			t.Fatalf("first RegisterSession: %v", err)
		}
		// The second registration still carries the previous engine's ref: the
		// engine switch must clear acpSessionID and must NOT re-hydrate it from
		// that stale ref right after clearing it.
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:     sid,
			EngineID:      "eng-agy-acp",
			EngineSpec:    config.EngineSpec{Kind: "stub_new_engine", SupportsSessionLoad: true},
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			ACPSessionRef: "01MB1033193VPFKF4W478X79B7",
			RuntimeDir:    runtimeDir,
		}); err != nil {
			t.Fatalf("second RegisterSession: %v", err)
		}
		mgr.mu.Lock()
		ms := mgr.sessions[sid]
		mgr.mu.Unlock()
		if ms == nil {
			t.Fatalf("session %s not registered", sid)
		}
		ms.mu.Lock()
		clearedSID := ms.acpSessionID
		clearedHash := ms.frozenPrefixSHA256
		ms.mu.Unlock()
		if clearedSID != "" || clearedHash != "" {
			t.Fatalf("expected cleared acpSessionID/frozenPrefixSHA256 after engine change with stale ref; got (%q, %q)", clearedSID, clearedHash)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello new engine with stale ref"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		newCalls, loadCalls := drv.snapshot()
		if len(loadCalls) != 0 {
			t.Fatalf("expected 0 LoadSession calls after engine change with stale ref; got %v", loadCalls)
		}
		if newCalls != 1 || res.ACPSessionID != "fresh-load-sid" {
			t.Fatalf("expected 1 NewSession to fresh-load-sid; got new=%d sid=%q", newCalls, res.ACPSessionID)
		}
	})

	t.Run("same engine preserves acpSessionID", func(t *testing.T) {
		sid := "s-engine-same"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
		drv := &sessionLoadErrDriver{}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_same_engine", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		defer mgr.Shutdown(ctx)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:     sid,
			EngineID:      "eng-same",
			EngineSpec:    config.EngineSpec{Kind: "stub_same_engine", SupportsSessionLoad: true},
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			ACPSessionRef: "keep-provider-sid",
			RuntimeDir:    runtimeDir,
		}); err != nil {
			t.Fatalf("first RegisterSession: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-same",
			EngineSpec:   config.EngineSpec{Kind: "stub_same_engine", SupportsSessionLoad: true},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("second RegisterSession: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello same engine"})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		newCalls, loadCalls := drv.snapshot()
		if newCalls != 0 || len(loadCalls) != 1 || loadCalls[0] != "keep-provider-sid" || res.ACPSessionID != "keep-provider-sid" {
			t.Fatalf("expected LoadSession(keep-provider-sid) with 0 NewSession; got new=%d loads=%v sid=%q", newCalls, loadCalls, res.ACPSessionID)
		}
	})
}

func TestDetectInlineAPIErrorPrecision(t *testing.T) {
	prettyJSON := "{\n" +
		"  \"error\": {\n" +
		"    \"type\": \"resource_exhausted\",\n" +
		"    \"message\": \"" + strings.Repeat("quota exceeded ", 35) + "\"\n" +
		"  }\n" +
		"}"
	if len(prettyJSON) <= 512 || len(prettyJSON) > 1024 {
		t.Fatalf("test setup: prettyJSON len=%d must be in (512, 1024]", len(prettyJSON))
	}
	oversizedJSON := "{\"error\":{\"type\":\"overloaded_error\",\"detail\":\"" + strings.Repeat("a", 1024) + "\"}}"

	trueCases := []struct {
		name    string
		text    string
		wantTok string
	}{
		{
			name:    "fake_acp_inline_prefix",
			text:    "API Error: upstream overloaded_error (529)",
			wantTok: "api error:",
		},
		{
			name:    "error_prefix_with_whitespace",
			text:    "  ERROR: rate_limit_error exceeded  \n",
			wantTok: "rate_limit_error",
		},
		{
			name:    "http_5xx_multiline_prefix",
			text:    "HTTP 503 Service Unavailable\ninternal_server_error\nplease retry",
			wantTok: "internal_server_error",
		},
		{
			name:    "status_4xx_prefix",
			text:    "Status 429: resource_exhausted",
			wantTok: "resource_exhausted",
		},
		{
			name:    "failed_prefix",
			text:    "Failed: invalid_request_error",
			wantTok: "invalid_request_error",
		},
		{
			name:    "short_standalone_without_prefix",
			text:    "overloaded_error: Overloaded",
			wantTok: "overloaded_error",
		},
		{
			name:    "json_compact_envelope",
			text:    `{"type":"error","error":{"type":"api_error","message":"internal failure"}}`,
			wantTok: `"type":"api_error"`,
		},
		{
			name:    "json_pretty_envelope_over_512_under_1024",
			text:    prettyJSON,
			wantTok: "resource_exhausted",
		},
	}
	for _, tc := range trueCases {
		t.Run("match/"+tc.name, func(t *testing.T) {
			tok, ok := DetectInlineAPIError(tc.text)
			if !ok || tok != tc.wantTok {
				t.Fatalf("DetectInlineAPIError(%q) = (%q, %v), want (%q, true)", tc.text, tok, ok, tc.wantTok)
			}
		})
	}

	falseCases := []struct {
		name string
		text string
	}{
		{
			name: "empty",
			text: "",
		},
		{
			name: "whitespace_only",
			text: "   \n\t  ",
		},
		{
			name: "oversized_json_over_1024",
			text: oversizedJSON,
		},
		{
			name: "long_markdown_report",
			text: "# Investigation Report\n\n" + strings.Repeat("Reviewed handler behavior and token matching rules. ", 25) + "Mentions overloaded_error and rate_limit_error in detail.",
		},
		{
			name: "markdown_heading",
			text: "# Summary\nFixed overloaded_error detection.",
		},
		{
			name: "markdown_code_fence",
			text: "```text\nAPI Error: upstream overloaded_error (529)\n```",
		},
		{
			name: "backtick_quoted_token_in_short_prose",
			text: "The `overloaded_error` token should only match standalone error payloads.",
		},
		{
			name: "prefix_line_with_backtick_token",
			text: "Error: encountered `rate_limit_error` during unit test setup",
		},
		{
			name: "multi_paragraph_explanation",
			text: "API Error: summary of the bug.\n\nThis second paragraph explains why overloaded_error false-positived.",
		},
		{
			name: "markdown_bullet_list",
			text: "- **overloaded_error**: transient 529 response from upstream",
		},
		{
			name: "non_json_over_512_with_prefix",
			text: "API Error: overloaded_error " + strings.Repeat("detail ", 80),
		},
		{
			name: "non_json_over_240_without_prefix",
			text: "Observed overloaded_error while replaying " + strings.Repeat("context ", 30),
		},
		{
			name: "non_json_over_6_lines_with_prefix",
			text: "Error: overloaded_error\nl2\nl3\nl4\nl5\nl6\nl7",
		},
		{
			name: "non_json_3_lines_without_prefix",
			text: "line one\noverloaded_error\nline three",
		},
		{
			name: "braces_not_valid_json_across_paragraphs",
			text: "{start}\n\n# Heading\n\noverloaded_error {end}",
		},
	}
	for _, tc := range falseCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if tok, ok := DetectInlineAPIError(tc.text); ok {
				t.Fatalf("DetectInlineAPIError(%q) = (%q, true), want (\"\", false)", tc.text, tok)
			}
		})
	}
}

type inlineErrorGuardDriver struct {
	mu          sync.Mutex
	promptCalls int
	results     []SessionPromptResult
}

func (d *inlineErrorGuardDriver) PID() int            { return 0 }
func (d *inlineErrorGuardDriver) LastUsed() time.Time { return time.Now() }
func (d *inlineErrorGuardDriver) Touch()              {}
func (d *inlineErrorGuardDriver) Close()              {}
func (d *inlineErrorGuardDriver) NewSession(context.Context, DriverSessionParams) (string, error) {
	return "guard-sid-1", nil
}
func (d *inlineErrorGuardDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *inlineErrorGuardDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *inlineErrorGuardDriver) Prompt(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	idx := d.promptCalls
	d.promptCalls++
	if idx < len(d.results) {
		return d.results[idx], nil
	}
	return SessionPromptResult{StopReason: "end_turn", Text: "fallback ok"}, nil
}
func (d *inlineErrorGuardDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *inlineErrorGuardDriver) CancelSession(string) error { return nil }

func TestRunTurnDoesNotDiscardToolCallsOnInlineErrorText(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	// Subtest 1: Completed turn with ToolCalls > 0 must NOT be discarded even if final text matches inline error syntax.
	drvTools := &inlineErrorGuardDriver{
		results: []SessionPromptResult{
			{
				StopReason: "end_turn",
				Text:       "API Error: upstream overloaded_error (529)",
				ToolCalls:  2,
			},
		},
	}
	mgr1 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_guard_tools", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drvTools, nil
		}),
	)
	defer mgr1.Shutdown(ctx)
	sid1 := "s-guard-tools"
	seedSessionRow(t, store, sid1, worktree, fc.Now().Unix())
	if err := mgr1.RegisterSession(SessionConfig{
		SessionID:    sid1,
		EngineID:     "eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_guard_tools"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession sid1: %v", err)
	}
	res1, err := mgr1.RunTurn(ctx, TurnRequest{SessionID: sid1, TurnSeq: 1, UserPrompt: "diagnose error"})
	if err != nil {
		t.Fatalf("RunTurn sid1: %v", err)
	}
	if res1.Retries != 0 || drvTools.promptCalls != 1 || res1.ToolCalls != 2 || res1.AssistantText != "API Error: upstream overloaded_error (529)" {
		t.Fatalf("expected 0 retries and preserved tool turn; got retries=%d calls=%d tools=%d text=%q",
			res1.Retries, drvTools.promptCalls, res1.ToolCalls, res1.AssistantText)
	}

	// Subtest 2: Turn with ToolCalls == 0 and genuine standalone inline error MUST still retry once and recover.
	drvZeroTools := &inlineErrorGuardDriver{
		results: []SessionPromptResult{
			{
				StopReason: "end_turn",
				Text:       "API Error: upstream overloaded_error (529)",
				ToolCalls:  0,
			},
			{
				StopReason: "end_turn",
				Text:       "recovered cleanly",
				ToolCalls:  0,
			},
		},
	}
	mgr2 := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_guard_zero", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
			return drvZeroTools, nil
		}),
	)
	defer mgr2.Shutdown(ctx)
	sid2 := "s-guard-zero"
	seedSessionRow(t, store, sid2, worktree, fc.Now().Unix())
	if err := mgr2.RegisterSession(SessionConfig{
		SessionID:    sid2,
		EngineID:     "eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_guard_zero"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession sid2: %v", err)
	}
	res2, err := mgr2.RunTurn(ctx, TurnRequest{SessionID: sid2, TurnSeq: 1, UserPrompt: "trigger inline error"})
	if err != nil {
		t.Fatalf("RunTurn sid2: %v", err)
	}
	if res2.Retries != 1 || drvZeroTools.promptCalls != 2 || res2.AssistantText != "recovered cleanly" {
		t.Fatalf("expected 1 retry and clean recovery; got retries=%d calls=%d text=%q",
			res2.Retries, drvZeroTools.promptCalls, res2.AssistantText)
	}
}

type replayLoadDriver struct {
	onUpdate    func(UpdateEvent)
	failLoad    bool
	onLoadEmit  func()
	midPromptCh chan struct{}
	releaseCh   chan struct{}
}

func (d *replayLoadDriver) PID() int            { return 0 }
func (d *replayLoadDriver) LastUsed() time.Time { return time.Now() }
func (d *replayLoadDriver) Touch()              {}
func (d *replayLoadDriver) Close()              {}
func (d *replayLoadDriver) NewSession(context.Context, DriverSessionParams) (string, error) {
	return "fresh-after-load-err", nil
}
func (d *replayLoadDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	sid := p.ProviderSessionID
	emit := func(ev UpdateEvent) {
		ev.SessionID = sid
		if d.onUpdate != nil {
			d.onUpdate(ev)
		}
	}
	emit(UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "PAST_THOUGHT_REPLAY"})
	emit(UpdateEvent{
		Kind:       "tool_call",
		ToolCallID: "past-tc-1",
		ToolName:   "past_read",
		ToolTitle:  "Past Read",
		ToolKind:   "read",
		Status:     "in_progress",
	})
	emit(UpdateEvent{
		Kind:       "tool_call_update",
		ToolCallID: "past-tc-1",
		Status:     "completed",
	})
	emit(UpdateEvent{Kind: "agent_message_chunk", Text: "PAST_MESSAGE_REPLAY"})
	emit(UpdateEvent{Kind: "usage_update", UsageUsed: 90000, UsageSize: 100000})
	if d.onLoadEmit != nil {
		d.onLoadEmit()
	}
	if d.failLoad {
		return "", &RPCError{Code: -32004, Message: "load failed after replay"}
	}
	return sid, nil
}
func (d *replayLoadDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *replayLoadDriver) Prompt(ctx context.Context, providerSID string, _ []PromptContentBlock) (SessionPromptResult, error) {
	emit := func(ev UpdateEvent) {
		ev.SessionID = providerSID
		if d.onUpdate != nil {
			d.onUpdate(ev)
		}
	}
	emit(UpdateEvent{Kind: "agent_thought_chunk", Reasoning: "LIVE_THOUGHT"})
	emit(UpdateEvent{
		Kind:       "tool_call",
		ToolCallID: "live-tc-1",
		ToolName:   "live_read",
		ToolTitle:  "Live Read",
		ToolKind:   "read",
		Status:     "in_progress",
	})
	emit(UpdateEvent{
		Kind:       "tool_call_update",
		ToolCallID: "live-tc-1",
		Status:     "completed",
	})
	emit(UpdateEvent{Kind: "agent_message_chunk", Text: "LIVE_CHUNK_1 "})
	if d.midPromptCh != nil {
		close(d.midPromptCh)
		select {
		case <-d.releaseCh:
		case <-ctx.Done():
			return SessionPromptResult{}, ctx.Err()
		}
	}
	emit(UpdateEvent{Kind: "agent_message_chunk", Text: "LIVE_CHUNK_2"})
	emit(UpdateEvent{Kind: "usage_update", UsageUsed: 20000, UsageSize: 100000})
	return SessionPromptResult{
		StopReason: "end_turn",
		Text:       "LIVE_CHUNK_1 LIVE_CHUNK_2",
		ToolCalls:  1,
	}, nil
}
func (d *replayLoadDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *replayLoadDriver) CancelSession(string) error                          { return nil }

func TestSessionLoadReplayDoesNotPolluteTurnTraceOrStreamDelta(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	bus := notify.NewEventBus(64)

	sub := bus.Subscribe(64)
	defer sub.Close()

	sid := "s-load-replay-clean"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	midPromptCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var snapDuringLoad *TurnTrace
	var okDuringLoad bool

	var mgr *WorkerManager
	mgr = NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithDriverFactory("stub_replay_load", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &replayLoadDriver{
				onUpdate: cfg.Callbacks.OnUpdate,
				onLoadEmit: func() {
					snapDuringLoad, okDuringLoad = mgr.ActiveTurnSnapshot(sid)
				},
				midPromptCh: midPromptCh,
				releaseCh:   releaseCh,
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:     sid,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Kind: "stub_replay_load", SupportsSessionLoad: true},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		ACPSessionRef: "persisted-replay-sid",
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	type turnOutcome struct {
		res TurnResult
		err error
	}
	doneCh := make(chan turnOutcome, 1)
	go func() {
		r, rerr := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "new turn"})
		doneCh <- turnOutcome{res: r, err: rerr}
	}()

	select {
	case <-midPromptCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for mid-prompt barrier")
	}

	// Verify snapshot during LoadSession had zero replay pollution.
	if !okDuringLoad || snapDuringLoad == nil {
		t.Fatalf("expected active turn snapshot during LoadSession")
	}
	if snapDuringLoad.Phase != "starting" || snapDuringLoad.UpdateSeq != 1 ||
		snapDuringLoad.Reasoning != "" || snapDuringLoad.Text != "" ||
		len(snapDuringLoad.ToolCalls) != 0 || snapDuringLoad.ContextPct != 0 {
		t.Fatalf("LoadSession replay polluted ActiveTurnSnapshot: %+v", snapDuringLoad)
	}

	// Verify mid-turn ActiveTurnSnapshot has ONLY live Prompt updates.
	midSnap, midOK := mgr.ActiveTurnSnapshot(sid)
	if !midOK || midSnap == nil {
		t.Fatalf("expected active turn snapshot mid-prompt")
	}
	if midSnap.Reasoning != "LIVE_THOUGHT" || midSnap.Text != "LIVE_CHUNK_1 " || len(midSnap.ToolCalls) != 1 || midSnap.ToolCalls[0].ID != "live-tc-1" {
		t.Fatalf("mid-turn snapshot unexpected: %+v", midSnap)
	}

	close(releaseCh)
	var out turnOutcome
	select {
	case out = <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for RunTurn completion")
	}
	if out.err != nil {
		t.Fatalf("RunTurn: %v", out.err)
	}
	if out.res.Trace == nil {
		t.Fatalf("expected non-nil TurnTrace")
	}
	if out.res.Trace.Reasoning != "LIVE_THOUGHT" ||
		out.res.Trace.Text != "LIVE_CHUNK_1 LIVE_CHUNK_2" ||
		len(out.res.Trace.ToolCalls) != 1 ||
		out.res.Trace.ToolCalls[0].ID != "live-tc-1" ||
		out.res.Trace.ContextPct != 20 {
		t.Fatalf("final TurnTrace polluted or mismatch: %+v", out.res.Trace)
	}

	// Drain all EventBus stream_delta frames and verify exact live sequence with zero replay frames.
	var deltas []StreamDeltaPayload
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind != "stream_delta" {
				continue
			}
			var dp StreamDeltaPayload
			if err := json.Unmarshal([]byte(ev.Payload), &dp); err != nil {
				t.Fatalf("unmarshal stream_delta %q: %v", ev.Payload, err)
			}
			if strings.Contains(ev.Payload, "PAST_") || strings.Contains(ev.Payload, "past-tc-1") {
				t.Fatalf("stream_delta polluted by session/load replay: %s", ev.Payload)
			}
			deltas = append(deltas, dp)
		default:
			goto drained
		}
	}
drained:
	wantKinds := []string{"turn_start", "thought_delta", "tool_upsert", "tool_upsert", "text_delta", "text_delta", "usage"}
	if len(deltas) != len(wantKinds) {
		t.Fatalf("got %d stream_delta events (%+v), want %d (%v)", len(deltas), deltas, len(wantKinds), wantKinds)
	}
	for i, wk := range wantKinds {
		if deltas[i].DeltaKind != wk {
			t.Fatalf("delta[%d].DeltaKind = %q, want %q", i, deltas[i].DeltaKind, wk)
		}
	}
	if deltas[6].ContextPct != 20 {
		t.Fatalf("usage delta ContextPct = %d, want 20", deltas[6].ContextPct)
	}

	// Also verify loadingSession resets even when LoadSession fails and falls back to NewSession.
	sidErr := "s-load-replay-fallback"
	seedSessionRow(t, store, sidErr, worktree, fc.Now().Unix())
	mgrErr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithDriverFactory("stub_replay_load_err", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &replayLoadDriver{
				onUpdate: cfg.Callbacks.OnUpdate,
				failLoad: true,
			}, nil
		}),
	)
	defer mgrErr.Shutdown(ctx)
	if err := mgrErr.RegisterSession(SessionConfig{
		SessionID:     sidErr,
		EngineID:      "eng",
		EngineSpec:    config.EngineSpec{Kind: "stub_replay_load_err", SupportsSessionLoad: true},
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       defaultProfile(),
		WorktreePath:  worktree,
		ACPSessionRef: "stale-replay-sid",
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession sidErr: %v", err)
	}
	resErr, err := mgrErr.RunTurn(ctx, TurnRequest{SessionID: sidErr, TurnSeq: 2, UserPrompt: "after fallback"})
	if err != nil {
		t.Fatalf("RunTurn sidErr: %v", err)
	}
	if resErr.Trace == nil || resErr.Trace.Reasoning != "LIVE_THOUGHT" || len(resErr.Trace.ToolCalls) != 1 || resErr.Trace.ToolCalls[0].ID != "live-tc-1" {
		t.Fatalf("fallback TurnTrace missing live updates or polluted: %+v", resErr.Trace)
	}
}

func TestEffortConfigOptionsWireSyncAndLiveUpdate(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	sid := "s-effort-wire"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	capFile := filepath.Join(base, "effort-capture.jsonl")
	ptFile := filepath.Join(runtimeDir, "effort-passthrough.json")

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	// Unregistered session UpdateSessionEffort is a clean no-op.
	if err := mgr.UpdateSessionEffort(ctx, "s-nonexistent", "xhigh"); err != nil {
		t.Fatalf("UpdateSessionEffort unregistered: %v", err)
	}

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command:                    fakeACPBinPath,
			SupportsSystemPromptAppend: true,
			PassthroughConfigPath:      ptFile,
			Env: map[string]string{
				"ACE_FAKE_CAPTURE_FILE": capFile,
			},
		},
		ModelID:      "fake-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Effort:       "xhigh",
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "initial effort check",
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if !strings.Contains(res1.AssistantText, "initial effort check") {
		t.Fatalf("Turn 1 AssistantText = %q", res1.AssistantText)
	}

	pid1 := mgr.WorkerPID(sid)
	if pid1 <= 0 {
		t.Fatalf("WorkerPID = %d, want > 0", pid1)
	}

	// Verify Layer B passthrough JSON includes effort="xhigh".
	ptData, err := os.ReadFile(ptFile)
	if err != nil {
		t.Fatalf("read passthrough file: %v", err)
	}
	var ptPayload PassthroughPayload
	if err := json.Unmarshal(ptData, &ptPayload); err != nil {
		t.Fatalf("unmarshal passthrough payload: %v", err)
	}
	if ptPayload.Effort != "xhigh" {
		t.Fatalf("passthrough payload Effort = %q, want xhigh", ptPayload.Effort)
	}

	// Verify ACE_PASSTHROUGH_EFFORT=xhigh and initial session/set_config_option(thought_level -> xhigh).
	parseSetConfigCalls := func() ([]SessionSetConfigOptionParams, []string) {
		entries := readCaptureEntries(t, capFile)
		var calls []SessionSetConfigOptionParams
		var procEnv []string
		for _, entry := range entries {
			var kind string
			if err := json.Unmarshal(entry["kind"], &kind); err != nil {
				t.Fatalf("unmarshal capture kind: %v", err)
			}
			switch kind {
			case "process_start":
				if err := json.Unmarshal(entry["env"], &procEnv); err != nil {
					t.Fatalf("unmarshal process_start env: %v", err)
				}
			case "wire_in":
				var wm WireMessage
				if err := json.Unmarshal(entry["msg"], &wm); err != nil {
					t.Fatalf("unmarshal wire_in msg: %v", err)
				}
				if wm.Method == "session/set_config_option" {
					var p SessionSetConfigOptionParams
					if err := json.Unmarshal(wm.Params, &p); err != nil {
						t.Fatalf("unmarshal set_config_option params: %v", err)
					}
					calls = append(calls, p)
				}
			}
		}
		return calls, procEnv
	}

	calls1, procEnv := parseSetConfigCalls()
	foundEffortEnv := false
	for _, kv := range procEnv {
		if kv == "ACE_PASSTHROUGH_EFFORT=xhigh" {
			foundEffortEnv = true
			break
		}
	}
	if !foundEffortEnv {
		t.Fatalf("expected ACE_PASSTHROUGH_EFFORT=xhigh in subprocess env, got %v", procEnv)
	}
	if len(calls1) != 1 || calls1[0].ConfigID != "thought_level" || calls1[0].Value != "xhigh" || calls1[0].SessionID == "" {
		t.Fatalf("initial session/set_config_option calls = %+v, want 1 call (thought_level -> xhigh)", calls1)
	}

	// UpdateSessionEffort updates the live warm worker in-place without changing WorkerPID.
	if err := mgr.UpdateSessionEffort(ctx, sid, "low"); err != nil {
		t.Fatalf("UpdateSessionEffort(low): %v", err)
	}
	if gotPID := mgr.WorkerPID(sid); gotPID != pid1 {
		t.Fatalf("WorkerPID changed after UpdateSessionEffort: got %d, want %d", gotPID, pid1)
	}
	calls2, _ := parseSetConfigCalls()
	if len(calls2) != 2 || calls2[1].ConfigID != "thought_level" || calls2[1].Value != "low" || calls2[1].SessionID != calls1[0].SessionID {
		t.Fatalf("after live update session/set_config_option calls = %+v, want 2nd call (thought_level -> low)", calls2)
	}

	// Calling UpdateSessionEffort with the already-active value must be a no-op (0 extra RPCs).
	if err := mgr.UpdateSessionEffort(ctx, sid, "low"); err != nil {
		t.Fatalf("UpdateSessionEffort(low) idempotent: %v", err)
	}
	calls3, _ := parseSetConfigCalls()
	if len(calls3) != 2 {
		t.Fatalf("idempotent UpdateSessionEffort issued extra RPC: %+v", calls3)
	}

	// Unknown effort value must return JSON-RPC -32602 without killing the warm worker.
	badErr := mgr.UpdateSessionEffort(ctx, sid, "invalid-tier")
	var rpcErr *RPCError
	if !errors.As(badErr, &rpcErr) || rpcErr.Code != -32602 {
		t.Fatalf("UpdateSessionEffort(invalid-tier) err = %v, want RPCError(-32602)", badErr)
	}
	if gotPID := mgr.WorkerPID(sid); gotPID != pid1 {
		t.Fatalf("WorkerPID changed after rejected UpdateSessionEffort: got %d, want %d", gotPID, pid1)
	}

	// Restore valid effort and run Turn 2 to confirm the warm worker continues serving turns.
	if err := mgr.UpdateSessionEffort(ctx, sid, "medium"); err != nil {
		t.Fatalf("UpdateSessionEffort(medium): %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    2,
		UserPrompt: "after live effort switch",
	}); err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if gotPID := mgr.WorkerPID(sid); gotPID != pid1 {
		t.Fatalf("WorkerPID changed on Turn 2: got %d, want %d", gotPID, pid1)
	}
	if mgr.SessionNewCount() != 1 {
		t.Fatalf("SessionNewCount = %d, want 1", mgr.SessionNewCount())
	}

	// Cold session: UpdateSessionEffort before first turn updates SessionConfig.Effort for spawn.
	sidCold := "s-effort-cold"
	seedSessionRow(t, store, sidCold, worktree, time.Now().Unix())
	coldCap := filepath.Join(base, "effort-cold-capture.jsonl")
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sidCold,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command: fakeACPBinPath,
			Env:     map[string]string{"ACE_FAKE_CAPTURE_FILE": coldCap},
		},
		ModelID:      "fake-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
		Effort:       "low",
	}); err != nil {
		t.Fatalf("RegisterSession cold: %v", err)
	}
	if err := mgr.UpdateSessionEffort(ctx, sidCold, "xhigh"); err != nil {
		t.Fatalf("UpdateSessionEffort cold: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidCold,
		TurnSeq:    1,
		UserPrompt: "cold spawn check",
	}); err != nil {
		t.Fatalf("RunTurn cold: %v", err)
	}
	coldEntries := readCaptureEntries(t, coldCap)
	foundColdEnv := false
	foundColdRPC := false
	for _, entry := range coldEntries {
		var kind string
		if err := json.Unmarshal(entry["kind"], &kind); err != nil {
			t.Fatalf("unmarshal cold kind: %v", err)
		}
		switch kind {
		case "process_start":
			var envList []string
			if err := json.Unmarshal(entry["env"], &envList); err != nil {
				t.Fatalf("unmarshal cold env: %v", err)
			}
			for _, kv := range envList {
				if kv == "ACE_PASSTHROUGH_EFFORT=xhigh" {
					foundColdEnv = true
				}
			}
		case "wire_in":
			var wm WireMessage
			if err := json.Unmarshal(entry["msg"], &wm); err != nil {
				t.Fatalf("unmarshal cold wire_in: %v", err)
			}
			if wm.Method == "session/set_config_option" {
				var p SessionSetConfigOptionParams
				if err := json.Unmarshal(wm.Params, &p); err != nil {
					t.Fatalf("unmarshal cold set_config_option: %v", err)
				}
				if p.ConfigID == "thought_level" && p.Value == "xhigh" {
					foundColdRPC = true
				}
			}
		}
	}
	if !foundColdEnv || !foundColdRPC {
		t.Fatalf("cold session effort propagation missing: env=%t rpc=%t", foundColdEnv, foundColdRPC)
	}
}

func TestSteerHooksProtoJSONAndStopCompliance(t *testing.T) {
	_, runtimeDir, _ := newIsolatedEnv(t)
	steerDir := filepath.Join(runtimeDir, "steer")
	ctx := context.Background()
	const acpSID = "acp-proto-1"

	// Empty queue returns nil, nil from DrainSteerQueue.
	emptyTexts, err := DrainSteerQueue(ctx, steerDir, acpSID)
	if err != nil || emptyTexts != nil {
		t.Fatalf("DrainSteerQueue(empty) = (%v, %v), want (nil, nil)", emptyTexts, err)
	}

	// 1. RunPreInvocationHook: empty -> "{}", queued -> injectSteps with NO terminationBehavior key.
	var preEmpty bytes.Buffer
	if err := RunPreInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &preEmpty, steerDir); err != nil {
		t.Fatalf("RunPreInvocationHook(empty): %v", err)
	}
	if preEmpty.String() != "{}\n" {
		t.Fatalf("RunPreInvocationHook(empty) = %q, want %q", preEmpty.String(), "{}\n")
	}

	if err := EnqueueSteer(ctx, steerDir, acpSID, "first steer"); err != nil {
		t.Fatalf("EnqueueSteer 1: %v", err)
	}
	if err := EnqueueSteer(ctx, steerDir, acpSID, "second steer"); err != nil {
		t.Fatalf("EnqueueSteer 2: %v", err)
	}
	var preOut bytes.Buffer
	if err := RunPreInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &preOut, steerDir); err != nil {
		t.Fatalf("RunPreInvocationHook(queued): %v", err)
	}
	if strings.Contains(preOut.String(), "terminationBehavior") {
		t.Fatalf("RunPreInvocationHook must omit empty terminationBehavior for protojson compliance, got: %s", preOut.String())
	}
	wantPre := `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: first steer\nsecond steer"}}]}` + "\n"
	if preOut.String() != wantPre {
		t.Fatalf("RunPreInvocationHook(queued) = %q, want %q", preOut.String(), wantPre)
	}

	// 2. RunPostInvocationHook: empty -> "{}", queued -> injectSteps + terminationBehavior="force_continue".
	var postEmpty bytes.Buffer
	if err := RunPostInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &postEmpty, steerDir); err != nil {
		t.Fatalf("RunPostInvocationHook(empty): %v", err)
	}
	if postEmpty.String() != "{}\n" {
		t.Fatalf("RunPostInvocationHook(empty) = %q, want %q", postEmpty.String(), "{}\n")
	}

	if err := EnqueueSteer(ctx, steerDir, acpSID, "check lint too"); err != nil {
		t.Fatalf("EnqueueSteer post: %v", err)
	}
	var postOut bytes.Buffer
	if err := RunPostInvocationHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &postOut, steerDir); err != nil {
		t.Fatalf("RunPostInvocationHook(queued): %v", err)
	}
	wantPost := `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: check lint too"}}],"terminationBehavior":"force_continue"}` + "\n"
	if postOut.String() != wantPost {
		t.Fatalf("RunPostInvocationHook(queued) = %q, want %q", postOut.String(), wantPost)
	}

	// 3. RunStopHook: empty -> "{}", queued -> {"decision":"continue","reason":"[User mid-turn steer]: ..."}.
	var stopEmpty bytes.Buffer
	if err := RunStopHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &stopEmpty, steerDir); err != nil {
		t.Fatalf("RunStopHook(empty): %v", err)
	}
	if stopEmpty.String() != "{}\n" {
		t.Fatalf("RunStopHook(empty) = %q, want %q", stopEmpty.String(), "{}\n")
	}

	if err := EnqueueSteer(ctx, steerDir, acpSID, "do not stop yet"); err != nil {
		t.Fatalf("EnqueueSteer stop: %v", err)
	}
	var stopOut bytes.Buffer
	if err := RunStopHook(ctx, strings.NewReader(`{"conversationId":"`+acpSID+`"}`), &stopOut, steerDir); err != nil {
		t.Fatalf("RunStopHook(queued): %v", err)
	}
	wantStop := `{"decision":"continue","reason":"[User mid-turn steer]: do not stop yet"}` + "\n"
	if stopOut.String() != wantStop {
		t.Fatalf("RunStopHook(queued) = %q, want %q", stopOut.String(), wantStop)
	}
	qPath, _ := steerPaths(steerDir, acpSID)
	if _, err := os.Stat(qPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queue file %s should be unlinked after Stop hook drain, stat err=%v", qPath, err)
	}
}

type leftoverSteerStubDriver struct {
	mu          sync.Mutex
	steerDir    string
	promptTexts []string
	lastUsed    time.Time
}

func (d *leftoverSteerStubDriver) PID() int            { return 0 }
func (d *leftoverSteerStubDriver) LastUsed() time.Time { return d.lastUsed }
func (d *leftoverSteerStubDriver) Touch()              { d.lastUsed = time.Now() }
func (d *leftoverSteerStubDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "stub-leftover-" + p.SessionID, nil
}
func (d *leftoverSteerStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *leftoverSteerStubDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "stub-fork-" + p.SessionID, nil
}
func (d *leftoverSteerStubDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	idx := len(d.promptTexts)
	if len(blocks) > 0 {
		d.promptTexts = append(d.promptTexts, blocks[0].Text)
	}
	steerDir := d.steerDir
	d.mu.Unlock()
	if idx == 0 {
		if err := EnqueueSteer(ctx, steerDir, providerSID, "follow-up check"); err != nil {
			return SessionPromptResult{}, err
		}
		return SessionPromptResult{
			Text:       "initial answer",
			ToolCalls:  2,
			StopReason: "end_turn",
			Usage:      &SessionPromptUsage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
		}, nil
	}
	return SessionPromptResult{
		Text:       "followup answer",
		ToolCalls:  3,
		StopReason: "max_tokens",
		Usage:      &SessionPromptUsage{InputTokens: 150, OutputTokens: 35, TotalTokens: 185},
	}, nil
}
func (d *leftoverSteerStubDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}
func (d *leftoverSteerStubDriver) CancelSession(_ string) error { return nil }
func (d *leftoverSteerStubDriver) Close()                       {}

func TestRunTurnPostTurnUnconsumedSteerSafetyNet(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	steerDir := filepath.Join(runtimeDir, "steer")

	// 1. Real ace-fake-acp subprocess: WAIT_RELEASE never polls hooks, so steer stays on disk
	// until RunTurn's post-turn safety net drains it and issues an immediate follow-up Prompt.
	sid := "s-leftover-fake"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	releaseFile := filepath.Join(base, "release-leftover")
	readyCh := make(chan struct{}, 1)

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "fake-leftover",
		EngineSpec: config.EngineSpec{
			Command:              fakeACPBinPath,
			SupportsMidTurnSteer: true,
		},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		ACECommand:     fakeACPBinPath,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		RuntimeDir:     runtimeDir,
		SteerDir:       steerDir,
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				if ev.Kind == "fake_ready" && ev.Ready == "wait_release" {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				}
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession fake-leftover: %v", err)
	}

	turnDone := make(chan struct {
		res TurnResult
		err error
	}, 1)
	go func() {
		r, e := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "[FAKE:WAIT_RELEASE:" + releaseFile + "]",
		})
		turnDone <- struct {
			res TurnResult
			err error
		}{r, e}
	}()

	<-readyCh

	deliv, err := mgr.Steer(ctx, sid, "late steer missed all hooks")
	if err != nil || deliv.Mode != "steer" {
		t.Fatalf("Steer(fake-leftover) = (%+v, %v), want mode=steer", deliv, err)
	}
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("write release file: %v", err)
	}

	out := <-turnDone
	if out.err != nil {
		t.Fatalf("RunTurn fake-leftover failed: %v", out.err)
	}
	if !strings.Contains(out.res.AssistantText, "released:") ||
		!strings.Contains(out.res.AssistantText, "[User mid-turn steer]: late steer missed all hooks") ||
		!strings.Contains(out.res.AssistantText, "\n\n") {
		t.Fatalf("RunTurn did not merge post-turn steer follow-up: %q", out.res.AssistantText)
	}
	qPath, lPath := steerPaths(steerDir, out.res.ACPSessionID)
	if _, err := os.Stat(qPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover queue %s must be drained and unlinked, stat err=%v", qPath, err)
	}
	if _, err := os.Stat(lPath); err != nil {
		t.Fatalf("sidecar lock %s missing: %v", lPath, err)
	}

	// 2. Stub driver verifies ToolCalls accumulation, StopReason/Usage update, and exact follow-up prompt text.
	stub := &leftoverSteerStubDriver{steerDir: steerDir, lastUsed: time.Now()}
	stubMgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithDriverFactory("stub_leftover", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return stub, nil
		}),
	)
	defer stubMgr.Shutdown(ctx)

	stubSID := "s-leftover-stub"
	seedSessionRow(t, store, stubSID, worktree, time.Now().Unix())
	if err := stubMgr.RegisterSession(SessionConfig{
		SessionID: stubSID,
		EngineID:  "stub-leftover",
		EngineSpec: config.EngineSpec{
			Kind:                 "stub_leftover",
			SupportsMidTurnSteer: true,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession stub-leftover: %v", err)
	}
	stubRes, err := stubMgr.RunTurn(ctx, TurnRequest{
		SessionID:  stubSID,
		TurnSeq:    1,
		UserPrompt: "initial work",
	})
	if err != nil {
		t.Fatalf("RunTurn stub-leftover: %v", err)
	}
	if stubRes.AssistantText != "initial answer\n\nfollowup answer" {
		t.Fatalf("merged AssistantText = %q, want %q", stubRes.AssistantText, "initial answer\n\nfollowup answer")
	}
	if stubRes.ToolCalls != 5 {
		t.Fatalf("merged ToolCalls = %d, want 5", stubRes.ToolCalls)
	}
	if stubRes.StopReason != "max_tokens" {
		t.Fatalf("merged StopReason = %q, want max_tokens", stubRes.StopReason)
	}
	if stubRes.Trace == nil || stubRes.Trace.Usage == nil || stubRes.Trace.Usage.TotalTokens != 185 {
		t.Fatalf("merged Trace.Usage = %+v, want TotalTokens=185", stubRes.Trace)
	}
	if len(stub.promptTexts) != 2 || stub.promptTexts[1] != "[User mid-turn steer]: follow-up check" {
		t.Fatalf("stub prompt texts = %v, want follow-up steer prompt", stub.promptTexts)
	}
	stubQPath, _ := steerPaths(steerDir, stubRes.ACPSessionID)
	if _, err := os.Stat(stubQPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stub queue %s must be unlinked, stat err=%v", stubQPath, err)
	}
	if stubRes.Trace == nil || stubRes.Trace.Text != "initial answer\n\nfollowup answer" {
		t.Fatalf("stub Trace.Text = %+v, want %q", stubRes.Trace, "initial answer\n\nfollowup answer")
	}
	if len(stubRes.Trace.Steps) != 1 || stubRes.Trace.Steps[0].Kind != "steer" ||
		stubRes.Trace.Steps[0].ID != "st-1" || stubRes.Trace.Steps[0].Text != "follow-up check" ||
		stubRes.Trace.Steps[0].TextOffset != utf16Len("initial answer\n\n") {
		t.Fatalf("stub Trace.Steps = %+v, want steer st-1 at offset %d", stubRes.Trace.Steps, utf16Len("initial answer\n\n"))
	}
}

func TestPreToolUseCallMCPToolUnwrappingAndOrchestrationHardening(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-pt-unwrap"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	if err := mcpSrv.RegisterTool(mcp.ToolSpec{
		Name: "ace_flow_create",
		BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{Name: "ace_flow_create", Description: "create flow"}, true
		},
		Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
			return "ok", false
		},
	}); err != nil {
		t.Fatalf("RegisterTool(ace_flow_create): %v", err)
	}

	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	pctx := policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithToolLister(mcpSrv.ListTools),
	)
	baseCfg := SessionConfig{
		SessionID:    sid,
		EngineID:     "eng",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		ExtraMCPServers: []MCPServerSpec{
			{Name: "forgejo", Command: "forgejo-mcp"},
		},
		IPCToken:      token,
		Mode:          "act",
		PolicyContext: pctx,
		RuntimeDir:    runtimeDir,
	}
	if err := mgr.BindSessionWithMCP(mcpSrv, baseCfg); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	sockPath := filepath.Join(runtimeDir, "pt-unwrap.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("close ln: %v", cerr)
		}
	}()
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	srv := &http.Server{Handler: mux}
	go func() {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serr)
		}
	}()
	defer func() {
		if serr := srv.Close(); serr != nil {
			t.Errorf("srv.Close: %v", serr)
		}
	}()

	runHook := func(input string) PreToolUseDecision {
		t.Helper()
		var out bytes.Buffer
		if err := RunPreToolUseHook(ctx, strings.NewReader(input), &out, sockPath, token, sid, false); err != nil {
			t.Fatalf("RunPreToolUseHook(%q) err = %v", input, err)
		}
		var d PreToolUseDecision
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &d); err != nil {
			t.Fatalf("decode hook output %q: %v", out.String(), err)
		}
		return d
	}

	actCases := []struct {
		name string
		in   string
		want string
	}{
		{"ace_shell_via_call_mcp_tool", `{"tool_name":"call_mcp_tool","tool_input":{"ServerName":"ace","ToolName":"ace_shell","Arguments":{"cmd":"go test"}}}`, "allow"},
		{"ace_flow_create_via_call_mcp_tool", `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"ace","ToolName":"ace_flow_create"}}}`, "allow"},
		{"ace_unlisted_tool_denied", `{"tool_name":"call_mcp_tool","tool_input":{"ServerName":"ace","ToolName":"ace_unknown_tool"}}`, "deny"},
		{"ambient_evil_server_denied", `{"tool_name":"call_mcp_tool","tool_input":{"ServerName":"evil","ToolName":"ace_shell"}}`, "deny"},
		{"extra_mcp_forgejo_allowed", `{"params":{"toolCall":{"toolName":"use_mcp_tool","arguments":{"server_name":"forgejo","tool_name":"create_issue"}}}}`, "allow"},
		{"mcp_tool_alias_allowed", `{"tool":"mcp_tool","input":{"server":"forgejo","name":"list_prs"}}`, "allow"},
		{"call_mcp_tool_empty_args_denied", `{"tool_name":"call_mcp_tool","tool_input":{}}`, "deny"},
		{"call_mcp_tool_missing_args_denied", `{"tool_name":"call_mcp_tool"}`, "deny"},
		{"call_mcp_tool_non_object_args_denied", `{"tool_name":"call_mcp_tool","args":["ace","ace_shell"]}`, "deny"},
		{"list_resources_ace_allowed", `{"tool_name":"list_resources","tool_input":{"ServerName":"ace"}}`, "allow"},
		{"read_resource_forgejo_allowed", `{"tool_name":"read_resource","rawInput":{"serverName":"forgejo","uri":"repo://1"}}`, "allow"},
		{"list_resources_evil_denied", `{"tool_name":"list_resources","tool_input":{"ServerName":"evil"}}`, "deny"},
		{"read_resource_missing_server_denied", `{"tool_name":"read_resource","tool_input":{}}`, "deny"},
		{"invoke_subagent_act_allowed", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"image-generator","Workspace":"branch"}}`, "allow"},
		{"invoke_subagent_act_research_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research"}}`, "deny"},
		{"invoke_subagent_act_self_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"self","Workspace":"inherit"}}`, "deny"},
		{"invoke_subagent_act_empty_type_denied", `{"tool_name":"invoke_subagent","tool_input":{}}`, "deny"},
		{"invoke_subagent_act_malformed_args_denied", `{"tool_name":"invoke_subagent"}`, "deny"},
		{"define_subagent_denied", `{"tool":"define_subagent"}`, "deny"},
		{"manage_subagents_allowed", `{"tool":"manage_subagents"}`, "allow"},
		{"send_message_allowed", `{"tool":"send_message"}`, "allow"},
		{"update_steps_allowed", `{"tool":"update_steps"}`, "allow"},
		{"ask_question_allowed", `{"tool":"ask_question"}`, "allow"},
		{"manage_task_allowed", `{"tool":"manage_task"}`, "allow"},
		{"search_web_allowed", `{"tool":"search_web"}`, "allow"},
		{"swarm_denied", `{"tool":"swarm"}`, "deny"},
		{"schedule_denied", `{"tool":"schedule"}`, "deny"},
		{"run_workflow_denied", `{"tool":"run_workflow"}`, "deny"},
	}
	for _, tc := range actCases {
		t.Run("act/"+tc.name, func(t *testing.T) {
			d := runHook(tc.in)
			if d.Decision != tc.want {
				t.Fatalf("%s: got %+v, want decision=%q", tc.name, d, tc.want)
			}
			if tc.want == "deny" && strings.TrimSpace(d.Reason) == "" {
				t.Fatalf("%s: deny must include non-empty reason", tc.name)
			}
		})
	}

	// Switch to ask_plan mode and verify invoke_subagent is fail-closed: only
	// image-generator was ever allowed and it is denied here too, so every type denies.
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode(ask_plan): %v", err)
	}
	const wantSwarmRedirect = `use MCP ace_swarm_start (preset="explore"/"plan"/"review"/"final_review")`
	askPlanCases := []struct {
		name      string
		in        string
		want      string
		reasonSub string
	}{
		{"image_generator_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"image-generator"}}`, "deny", "Mutating subagent type/workspace denied in read-only/ask_plan mode"},
		{"workspace_branch_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research","Workspace":"branch"}}`, "deny", "Mutating subagent type/workspace denied in read-only/ask_plan mode"},
		{"workspace_share_denied", `{"tool_name":"invoke_subagent","tool_input":{"type_name":"research","workspace":"share"}}`, "deny", "Mutating subagent type/workspace denied in read-only/ask_plan mode"},
		{"research_inherit_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research","Workspace":"inherit"}}`, "deny", wantSwarmRedirect},
		{"research_default_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research"}}`, "deny", wantSwarmRedirect},
		{"self_default_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"self"}}`, "deny", wantSwarmRedirect},
		{"empty_type_denied", `{"tool_name":"invoke_subagent","tool_input":{}}`, "deny", wantSwarmRedirect},
		{"malformed_args_denied", `{"tool_name":"invoke_subagent"}`, "deny", wantSwarmRedirect},
	}
	for _, tc := range askPlanCases {
		t.Run("ask_plan/"+tc.name, func(t *testing.T) {
			d := runHook(tc.in)
			if d.Decision != tc.want {
				t.Fatalf("%s: got %+v, want decision=%q", tc.name, d, tc.want)
			}
			if tc.reasonSub != "" && !strings.Contains(d.Reason, tc.reasonSub) {
				t.Fatalf("%s: reason %q missing %q", tc.name, d.Reason, tc.reasonSub)
			}
		})
	}

	// Switch back to act mode with EditStrategyMode = read_only and verify same mutating subagent denials.
	if err := mgr.SetSessionMode(sid, "act"); err != nil {
		t.Fatalf("SetSessionMode(act): %v", err)
	}
	mgr.UpdateSessionPolicyContext(sid, func(pc *policy.SessionContext) {
		pc.EditStrategyMode = "read_only"
	})
	if d := runHook(`{"tool_name":"invoke_subagent","tool_input":{"TypeName":"image-generator"}}`); d.Decision != "deny" ||
		!strings.Contains(d.Reason, "Mutating subagent type/workspace denied in read-only/ask_plan mode") {
		t.Fatalf("read_only image-generator got %+v, want deny with mutating reason", d)
	}
	if d := runHook(`{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research","Workspace":"share"}}`); d.Decision != "deny" ||
		!strings.Contains(d.Reason, "Mutating subagent type/workspace denied in read-only/ask_plan mode") {
		t.Fatalf("read_only workspace=share got %+v, want deny with mutating reason", d)
	}
	if d := runHook(`{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research"}}`); d.Decision != "deny" ||
		!strings.Contains(d.Reason, wantSwarmRedirect) {
		t.Fatalf("read_only research got %+v, want deny redirecting to ace_swarm_start", d)
	}

	// DisableNativeTools=true must deny list_resources, read_resource, invoke_subagent, and orchestration tools,
	// while still allowing call_mcp_tool for allowlisted servers.
	disabledCfg := baseCfg
	disabledCfg.Profile.EnginePassthrough.DisableNativeTools = true
	if err := mgr.RegisterSession(disabledCfg); err != nil {
		t.Fatalf("RegisterSession(DisableNativeTools): %v", err)
	}
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"call_mcp_tool_still_allowed", `{"tool_name":"call_mcp_tool","tool_input":{"ServerName":"ace","ToolName":"ace_shell"}}`, "allow"},
		{"list_resources_denied", `{"tool_name":"list_resources","tool_input":{"ServerName":"ace"}}`, "deny"},
		{"invoke_subagent_denied", `{"tool_name":"invoke_subagent","tool_input":{"TypeName":"research"}}`, "deny"},
		{"search_web_denied", `{"tool":"search_web"}`, "deny"},
	} {
		t.Run("disable_native/"+tc.name, func(t *testing.T) {
			d := runHook(tc.in)
			if d.Decision != tc.want {
				t.Fatalf("%s: got %+v, want decision=%q", tc.name, d, tc.want)
			}
		})
	}
}

type prefixAndRulesStubDriver struct {
	mu           sync.Mutex
	newPrefixes  []string
	loadPrefixes []string
	prompts      []string
	lastUsed     time.Time
}

func (d *prefixAndRulesStubDriver) PID() int            { return 0 }
func (d *prefixAndRulesStubDriver) LastUsed() time.Time { return d.lastUsed }
func (d *prefixAndRulesStubDriver) Touch()              { d.lastUsed = time.Now() }
func (d *prefixAndRulesStubDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.newPrefixes = append(d.newPrefixes, p.StaticPrefix)
	n := len(d.newPrefixes)
	d.mu.Unlock()
	return fmt.Sprintf("acp-stub-%d", n), nil
}
func (d *prefixAndRulesStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.loadPrefixes = append(d.loadPrefixes, p.StaticPrefix)
	d.mu.Unlock()
	return p.ProviderSessionID, nil
}
func (d *prefixAndRulesStubDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "acp-fork-" + p.SessionID, nil
}
func (d *prefixAndRulesStubDriver) Prompt(_ context.Context, _ string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	if len(blocks) > 0 {
		d.prompts = append(d.prompts, blocks[0].Text)
	}
	d.mu.Unlock()
	return SessionPromptResult{Text: "ok", StopReason: "end_turn"}, nil
}
func (d *prefixAndRulesStubDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}
func (d *prefixAndRulesStubDriver) CancelSession(_ string) error { return nil }
func (d *prefixAndRulesStubDriver) Close()                       {}

func TestFrozenStaticPrefixPreservationAndTouchedPathsNormalization(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-prefix-touched"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	if err := os.MkdirAll(filepath.Join(worktree, "internal", "db"), 0o755); err != nil {
		t.Fatalf("mkdir internal/db: %v", err)
	}
	dbFileAbs := filepath.Join(worktree, "internal", "db", "store.go")
	if err := os.WriteFile(dbFileAbs, []byte("package db\n"), 0o644); err != nil {
		t.Fatalf("write store.go: %v", err)
	}

	stub := &prefixAndRulesStubDriver{lastUsed: time.Now()}
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithDriverFactory("stub_prefix", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return stub, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	rulesV1 := []knowledge.RuleDoc{
		{Name: "db-rule", Paths: []string{"internal/db/**/*.go"}, Body: "Always enforce PRAGMA foreign_keys = ON."},
		{Name: "web-rule", Paths: []string{"internal/web/**/*.js"}, Body: "Use textContent instead of innerHTML."},
		{Name: "mcp-rule", Paths: []string{"docs/**/*.md"}, Body: "Keep Part I generic."},
	}
	cfgV1 := SessionConfig{
		SessionID: sid,
		EngineID:  "eng-prefix",
		EngineSpec: config.EngineSpec{
			Kind:                "stub_prefix",
			SupportsSessionLoad: true,
		},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		StaticPrefix:   "FROZEN-PREFIX-V1",
		IPCToken:       token,
		Mode:           "act",
		PolicyContext:  policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"},
		KnowledgeRules: rulesV1,
		RuntimeDir:     runtimeDir,
	}
	if err := mgr.BindSessionWithMCP(mcpSrv, cfgV1); err != nil {
		t.Fatalf("BindSessionWithMCP v1: %v", err)
	}

	// Turn 1: establishes acpSessionID and freezes StaticPrefix = "FROZEN-PREFIX-V1".
	// Also pass an absolute path inside worktree + an outside-worktree path in req.TouchedPaths.
	t1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      1,
		UserPrompt:   "turn 1",
		TouchedPaths: []string{dbFileAbs, "/etc/passwd", "../outside.go"},
	})
	if err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	if !strings.Contains(t1.PromptSent, "Always enforce PRAGMA foreign_keys = ON.") {
		t.Fatalf("Turn 1 prompt missing normalized abs-path matched db-rule:\n%s", t1.PromptSent)
	}
	if strings.Contains(t1.PromptSent, "innerHTML") {
		t.Fatalf("Turn 1 prompt unexpectedly fired web-rule:\n%s", t1.PromptSent)
	}

	// Re-register session while acpSessionID != "" with a DIFFERENT StaticPrefix: must preserve FROZEN-PREFIX-V1!
	cfgV2 := cfgV1
	cfgV2.StaticPrefix = "MUTATED-PREFIX-V2"
	if err := mgr.RegisterSession(cfgV2); err != nil {
		t.Fatalf("RegisterSession v2 while active: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	ms.mu.Lock()
	gotPrefixActive := ms.cfg.StaticPrefix
	ms.mu.Unlock()
	if gotPrefixActive != "FROZEN-PREFIX-V1" {
		t.Fatalf("active session StaticPrefix = %q, want preserved %q", gotPrefixActive, "FROZEN-PREFIX-V1")
	}

	// Record touched path via handleDriverUpdate (ev.Locations absolute path) and via HTTP /internal/ipc/mcp ace_read.
	mgr.handleDriverUpdate(sid, UpdateEvent{
		Kind: "tool_call",
		Locations: []ToolLocation{
			{Path: filepath.Join(worktree, "internal", "web", "app.js")},
			{Path: "/outside/secret.js"},
		},
	})

	docsDir := filepath.Join(worktree, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	docFile := filepath.Join(docsDir, "guide.md")
	if err := os.WriteFile(docFile, []byte("# Guide\n"), 0o644); err != nil {
		t.Fatalf("write guide.md: %v", err)
	}
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	mcpBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ace_read","arguments":{"path":%q}}}`, docFile)
	httpReq := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", strings.NewReader(mcpBody))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("X-Ace-Session-ID", sid)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /internal/ipc/mcp ace_read status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Turn 2: pendingTouchedPaths from both ev.Locations and ace_read trigger web-rule and mcp-rule once;
	// db-rule must NOT re-fire.
	t2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    2,
		UserPrompt: "turn 2",
	})
	if err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if !strings.Contains(t2.PromptSent, "Use textContent instead of innerHTML.") {
		t.Fatalf("Turn 2 missing ev.Locations matched web-rule:\n%s", t2.PromptSent)
	}
	if !strings.Contains(t2.PromptSent, "Keep Part I generic.") {
		t.Fatalf("Turn 2 missing ace_read matched mcp-rule:\n%s", t2.PromptSent)
	}
	if strings.Contains(t2.PromptSent, "Always enforce PRAGMA foreign_keys = ON.") {
		t.Fatalf("Turn 2 re-fired already-fired db-rule:\n%s", t2.PromptSent)
	}
	if t2.FrozenPrefixSHA256 != t1.FrozenPrefixSHA256 {
		t.Fatalf("Turn 2 FrozenPrefixSHA256 changed (%q != %q) while active", t2.FrozenPrefixSHA256, t1.FrozenPrefixSHA256)
	}

	// ResetSessionForReplay clears acpSessionID -> subsequent RegisterSession MUST adopt new StaticPrefix
	// and refresh knowledgeTracker so rules can fire again for the fresh session!
	if err := mgr.ResetSessionForReplay(ctx, sid, nil, ""); err != nil {
		t.Fatalf("ResetSessionForReplay: %v", err)
	}
	cfgV3 := cfgV1
	cfgV3.StaticPrefix = "FRESH-PREFIX-V3"
	cfgV3.KnowledgeRules = []knowledge.RuleDoc{
		{Name: "db-rule-v3", Paths: []string{"internal/db/**/*.go"}, Body: "Fresh V3 DB rule."},
	}
	if err := mgr.RegisterSession(cfgV3); err != nil {
		t.Fatalf("RegisterSession v3 after reset: %v", err)
	}
	t3, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sid,
		TurnSeq:      3,
		UserPrompt:   "turn 3",
		TouchedPaths: []string{dbFileAbs},
	})
	if err != nil {
		t.Fatalf("Turn 3: %v", err)
	}
	if t3.FrozenPrefixSHA256 == t1.FrozenPrefixSHA256 {
		t.Fatalf("Turn 3 FrozenPrefixSHA256 should change after reset + new StaticPrefix")
	}
	if !strings.Contains(t3.PromptSent, "Fresh V3 DB rule.") {
		t.Fatalf("Turn 3 missing refreshed knowledgeTracker rule:\n%s", t3.PromptSent)
	}
	stub.mu.Lock()
	gotNewPrefixes := append([]string(nil), stub.newPrefixes...)
	stub.mu.Unlock()
	if !reflect.DeepEqual(gotNewPrefixes, []string{"FROZEN-PREFIX-V1", "FRESH-PREFIX-V3"}) {
		t.Fatalf("NewSession StaticPrefix sequence = %v, want [FROZEN-PREFIX-V1 FRESH-PREFIX-V3]", gotNewPrefixes)
	}
}

func TestStreamDeltaStrictMonotonicOrderingUnderConcurrency(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-stream-order"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	bus := notify.NewEventBus(2048)
	sub := bus.Subscribe(2048)
	defer sub.Close()

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "fake-acp",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}

	mgr.beginTurnTrace(ms, sid, 1)

	const perWorker = 60
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	// 2 goroutines firing handleDriverUpdate(text_delta), 2 firing RecordMCPToolCall, 2 firing RecordMidTurnSteer.
	for g := 0; g < 2; g++ {
		workerIdx := g
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-startCh
			for i := 0; i < perWorker; i++ {
				mgr.handleDriverUpdate(sid, UpdateEvent{
					Kind: "text_delta",
					Text: fmt.Sprintf("t%d-%d ", workerIdx, i),
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			for i := 0; i < perWorker; i++ {
				mgr.RecordMCPToolCall(sid, "ace_read", fmt.Sprintf("in-%d-%d", workerIdx, i), "ok", false, 0, 5)
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			for i := 0; i < perWorker; i++ {
				mgr.RecordMidTurnSteer(sid, fmt.Sprintf("steer-%d-%d", workerIdx, i))
			}
		}()
	}
	close(startCh)
	wg.Wait()

	snap, ok := mgr.ActiveTurnSnapshot(sid)
	if !ok || snap == nil {
		t.Fatal("ActiveTurnSnapshot returned nil")
	}
	const wantTotal = 1 + 6*perWorker // turn_start + 360 concurrent deltas
	if snap.UpdateSeq != wantTotal {
		t.Fatalf("final snapshot UpdateSeq = %d, want %d", snap.UpdateSeq, wantTotal)
	}

	sub.Close()
	var received []StreamDeltaPayload
	for ev := range sub.C() {
		if ev.Kind != "stream_delta" {
			continue
		}
		var p StreamDeltaPayload
		if uerr := json.Unmarshal([]byte(ev.Payload), &p); uerr != nil {
			t.Fatalf("unmarshal stream_delta payload %q: %v", ev.Payload, uerr)
		}
		received = append(received, p)
	}
	if len(received) != wantTotal {
		t.Fatalf("received %d stream_delta frames, want %d", len(received), wantTotal)
	}
	for i, p := range received {
		wantSeq := int64(i + 1)
		if p.UpdateSeq != wantSeq {
			t.Fatalf("out-of-order stream_delta at index %d: got UpdateSeq=%d (kind=%s), want %d", i, p.UpdateSeq, p.DeltaKind, wantSeq)
		}
	}
}

type emptyFollowupSteerStubDriver struct {
	mu          sync.Mutex
	steerDir    string
	promptTexts []string
	lastUsed    time.Time
}

func (d *emptyFollowupSteerStubDriver) PID() int            { return 0 }
func (d *emptyFollowupSteerStubDriver) LastUsed() time.Time { return d.lastUsed }
func (d *emptyFollowupSteerStubDriver) Touch()              { d.lastUsed = time.Now() }
func (d *emptyFollowupSteerStubDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "stub-empty-followup-" + p.SessionID, nil
}
func (d *emptyFollowupSteerStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *emptyFollowupSteerStubDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	return "stub-fork-" + p.SessionID, nil
}
func (d *emptyFollowupSteerStubDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	d.mu.Lock()
	idx := len(d.promptTexts)
	if len(blocks) > 0 {
		d.promptTexts = append(d.promptTexts, blocks[0].Text)
	}
	steerDir := d.steerDir
	d.mu.Unlock()
	switch idx {
	case 0:
		if err := EnqueueSteer(ctx, steerDir, providerSID, "steer-1 tool only"); err != nil {
			return SessionPromptResult{}, err
		}
		return SessionPromptResult{
			Text:       "initial answer",
			ToolCalls:  1,
			StopReason: "end_turn",
		}, nil
	case 1:
		if err := EnqueueSteer(ctx, steerDir, providerSID, "steer-2 final prose"); err != nil {
			return SessionPromptResult{}, err
		}
		// Tool-only follow-up returning empty prose.
		return SessionPromptResult{
			Text:       "",
			ToolCalls:  2,
			StopReason: "end_turn",
		}, nil
	default:
		return SessionPromptResult{
			Text:       "final answer",
			ToolCalls:  1,
			StopReason: "end_turn",
		}, nil
	}
}
func (d *emptyFollowupSteerStubDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}
func (d *emptyFollowupSteerStubDriver) CancelSession(_ string) error { return nil }
func (d *emptyFollowupSteerStubDriver) Close()                       {}

func TestPostTurnSteerEmptyIntermediateFollowupNoDoubleSeparator(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	steerDir := filepath.Join(runtimeDir, "steer")
	sid := "s-empty-followup"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	bus := notify.NewEventBus(128)
	sub := bus.Subscribe(128)
	defer sub.Close()

	stub := &emptyFollowupSteerStubDriver{steerDir: steerDir, lastUsed: time.Now()}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithDriverFactory("stub_empty_followup", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return stub, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "stub-empty",
		EngineSpec: config.EngineSpec{
			Kind:                 "stub_empty_followup",
			SupportsMidTurnSteer: true,
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "start",
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	const wantText = "initial answer\n\nfinal answer"
	if res.AssistantText != wantText {
		t.Fatalf("AssistantText = %q, want %q", res.AssistantText, wantText)
	}
	if res.Trace == nil {
		t.Fatal("Trace is nil")
	}
	if res.Trace.Text != wantText {
		t.Fatalf("Trace.Text = %q, want %q (double separator drift)", res.Trace.Text, wantText)
	}
	if strings.Contains(res.Trace.Text, "\n\n\n\n") {
		t.Fatalf("Trace.Text contains consecutive double newline separator: %q", res.Trace.Text)
	}
	if res.ToolCalls != 4 {
		t.Fatalf("ToolCalls = %d, want 4", res.ToolCalls)
	}
	wantOff := utf16Len("initial answer\n\n")
	if len(res.Trace.Steps) != 2 ||
		res.Trace.Steps[0].ID != "st-1" || res.Trace.Steps[0].TextOffset != wantOff ||
		res.Trace.Steps[1].ID != "st-2" || res.Trace.Steps[1].TextOffset != wantOff {
		t.Fatalf("Trace.Steps = %+v, want st-1 and st-2 both at offset %d", res.Trace.Steps, wantOff)
	}

	sub.Close()
	var prevSeq int64
	sepCount := 0
	for ev := range sub.C() {
		if ev.Kind != "stream_delta" {
			continue
		}
		var p StreamDeltaPayload
		if uerr := json.Unmarshal([]byte(ev.Payload), &p); uerr != nil {
			t.Fatalf("unmarshal stream_delta: %v", uerr)
		}
		if p.UpdateSeq <= prevSeq {
			t.Fatalf("non-monotonic UpdateSeq %d after %d", p.UpdateSeq, prevSeq)
		}
		prevSeq = p.UpdateSeq
		if p.DeltaKind == "text_delta" && p.Text == "\n\n" {
			sepCount++
		}
	}
	if sepCount != 1 {
		t.Fatalf("emitted %d \"\\n\\n\" separator text_delta frames, want exactly 1", sepCount)
	}
}

func TestFormatResponseLanguageBlock(t *testing.T) {
	const (
		wantJA   = "<response-language>\nWrite final user-facing responses and user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in natural Japanese. Keep code, identifiers, node IDs, prompt_spec instructions, logs, commit messages, and other structured JSON fields in English unless asked otherwise.\n</response-language>"
		wantEN   = "<response-language>\nWrite final user-facing responses and user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in clear, concise English.\n</response-language>"
		wantUIJA = "<response-language>\nWrite user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in natural Japanese.\n</response-language>"
		wantUIEN = "<response-language>\nWrite user-facing Flow/Swarm run and node titles (e.g., ace_flow_create, ace_flow_add_nodes, and ace_swarm_start title fields) in clear, concise English.\n</response-language>"
	)
	cases := []struct {
		in   string
		want string
	}{
		{in: "ja", want: wantJA},
		{in: " ja ", want: wantJA},
		{in: "en", want: wantEN},
		{in: " en ", want: wantEN},
		{in: "default", want: ""},
		{in: "", want: ""},
		{in: "  ", want: ""},
		{in: "fr", want: ""},
	}
	for _, tc := range cases {
		if got := formatResponseLanguageBlock(tc.in); got != tc.want {
			t.Fatalf("formatResponseLanguageBlock(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	uiCases := []struct {
		agentLang string
		uiLang    string
		want      string
	}{
		{agentLang: "default", uiLang: "ja", want: wantUIJA},
		{agentLang: "", uiLang: "en", want: wantUIEN},
		{agentLang: "", uiLang: " ja ", want: wantUIJA},
		{agentLang: "ja", uiLang: "en", want: wantJA},
		{agentLang: "en", uiLang: "ja", want: wantEN},
		{agentLang: "default", uiLang: "auto", want: ""},
		{agentLang: "default", uiLang: "", want: ""},
		{agentLang: "", uiLang: "auto", want: ""},
		{agentLang: "fr", uiLang: "auto", want: ""},
		{agentLang: "fr", uiLang: "ja", want: ""},
	}
	for _, tc := range uiCases {
		if got := formatResponseLanguageBlockWithUI(tc.agentLang, tc.uiLang); got != tc.want {
			t.Fatalf("formatResponseLanguageBlockWithUI(%q, %q) = %q, want %q", tc.agentLang, tc.uiLang, got, tc.want)
		}
	}
}

func TestAgentLanguageTailInjectionAndPrefixImmutability(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	now := time.Now().Unix()
	const (
		sidEmpty = "s-lang-empty"
		sidCycle = "s-lang-cycle"
	)
	seedSessionRow(t, store, sidEmpty, worktree, now)
	seedSessionRow(t, store, sidCycle, worktree, now)

	bus := notify.NewEventBus(128)
	sub := bus.Subscribe(128)
	defer sub.Close()

	prof := defaultProfile()
	prof.PromptOverlay.DynamicTailReanchor = "Reanchor worktree={worktree_path}"
	engineSpec := config.EngineSpec{
		Command:                    fakeACPBinPath,
		SupportsSystemPromptAppend: true,
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
	)
	defer mgr.Shutdown(ctx)

	newCfg := func(sid, prefix, lang string) SessionConfig {
		return SessionConfig{
			SessionID:     sid,
			EngineID:      "fake-acp",
			EngineSpec:    engineSpec,
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       prof,
			WorktreePath:  worktree,
			StaticPrefix:  prefix,
			Mode:          "act",
			AgentLanguage: lang,
			RuntimeDir:    runtimeDir,
		}
	}

	// (a) AgentLanguage == "" and "default" append 0 <response-language> bytes and emit 0 state_delta events.
	if err := mgr.RegisterSession(newCfg(sidEmpty, "FROZEN-EMPTY", "")); err != nil {
		t.Fatalf("RegisterSession %s empty: %v", sidEmpty, err)
	}
	emptyT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sidEmpty,
		TurnSeq:      1,
		UserPrompt:   "hello empty",
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidEmpty, err)
	}
	if strings.Contains(emptyT1.PromptSent, "<response-language>") || emptyT1.StateDeltaAppended {
		t.Fatalf("empty AgentLanguage unexpected prompt/delta (delta=%v):\n%s", emptyT1.StateDeltaAppended, emptyT1.PromptSent)
	}

	if err := mgr.RegisterSession(newCfg(sidEmpty, "FROZEN-EMPTY", "default")); err != nil {
		t.Fatalf("RegisterSession %s default: %v", sidEmpty, err)
	}
	emptyT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sidEmpty,
		TurnSeq:      2,
		UserPrompt:   "hello default",
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidEmpty, err)
	}
	if strings.Contains(emptyT2.PromptSent, "<response-language>") || emptyT2.StateDeltaAppended {
		t.Fatalf("default AgentLanguage unexpected prompt/delta (delta=%v):\n%s", emptyT2.StateDeltaAppended, emptyT2.PromptSent)
	}
	if emptyT2.FrozenPrefixSHA256 != emptyT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 drifted: %s -> %s", sidEmpty, emptyT1.FrozenPrefixSHA256, emptyT2.FrozenPrefixSHA256)
	}

	// (b) AgentLanguage == "ja" and "en" append tail <response-language> without mutating StaticPrefix or frozen_prefix_sha256.
	if err := mgr.RegisterSession(newCfg(sidCycle, "FROZEN-CYCLE", "ja")); err != nil {
		t.Fatalf("RegisterSession %s ja: %v", sidCycle, err)
	}
	cycleT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sidCycle,
		TurnSeq:      1,
		UserPrompt:   "turn one ja",
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidCycle, err)
	}
	if !strings.Contains(cycleT1.PromptSent, formatResponseLanguageBlock("ja")) ||
		!strings.Contains(cycleT1.PromptSent, "<reanchor>\nReanchor worktree="+worktree) ||
		cycleT1.StateDeltaAppended {
		t.Fatalf("%s turn 1 mismatch (delta=%v):\n%s", sidCycle, cycleT1.StateDeltaAppended, cycleT1.PromptSent)
	}
	if len(cycleT1.FrozenPrefixSHA256) != 64 {
		t.Fatalf("%s frozen_prefix_sha256 length = %d, want 64", sidCycle, len(cycleT1.FrozenPrefixSHA256))
	}
	var dbHashT1 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sidCycle).Scan(&dbHashT1); err != nil {
		t.Fatalf("query %s frozen_prefix_sha256 turn 1: %v", sidCycle, err)
	}
	if dbHashT1 != cycleT1.FrozenPrefixSHA256 {
		t.Fatalf("%s db frozen_prefix_sha256 = %s, want %s", sidCycle, dbHashT1, cycleT1.FrozenPrefixSHA256)
	}

	// Switch ja -> en on active session with mutated StaticPrefix to verify KV-cache prefix immutability.
	if err := mgr.RegisterSession(newCfg(sidCycle, "MUTATED-PREFIX-MUST-NOT-APPLY", "en")); err != nil {
		t.Fatalf("RegisterSession %s en: %v", sidCycle, err)
	}
	cycleT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:    sidCycle,
		TurnSeq:      2,
		UserPrompt:   "turn two en",
		ReanchorVars: map[string]string{"worktree_path": worktree},
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidCycle, err)
	}
	if !strings.Contains(cycleT2.PromptSent, formatResponseLanguageBlock("en")) ||
		strings.Contains(cycleT2.PromptSent, formatResponseLanguageBlock("ja")) ||
		cycleT2.StateDeltaAppended {
		t.Fatalf("%s turn 2 mismatch (delta=%v):\n%s", sidCycle, cycleT2.StateDeltaAppended, cycleT2.PromptSent)
	}
	if cycleT2.FrozenPrefixSHA256 != cycleT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 changed on turn 2: %s -> %s", sidCycle, cycleT1.FrozenPrefixSHA256, cycleT2.FrozenPrefixSHA256)
	}
	var dbHashT2 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sidCycle).Scan(&dbHashT2); err != nil {
		t.Fatalf("query %s frozen_prefix_sha256 turn 2: %v", sidCycle, err)
	}
	if dbHashT2 != cycleT1.FrozenPrefixSHA256 {
		t.Fatalf("%s db frozen_prefix_sha256 drifted on turn 2: %s -> %s", sidCycle, cycleT1.FrozenPrefixSHA256, dbHashT2)
	}
	if mgr.SessionNewCount() != 2 {
		t.Fatalf("SessionNewCount = %d, want 2", mgr.SessionNewCount())
	}

	var deltaCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id IN (?, ?) AND kind = 'state_delta';`,
		sidEmpty, sidCycle,
	).Scan(&deltaCount); err != nil {
		t.Fatalf("count state_delta events: %v", err)
	}
	if deltaCount != 0 {
		t.Fatalf("state_delta event count = %d, want 0", deltaCount)
	}
	sub.Close()
	for ev := range sub.C() {
		if ev.Kind == "state_delta" {
			t.Fatalf("unexpected state_delta event on bus: %+v", ev)
		}
	}
}

func TestUILanguageTailInjectionAndPrefixImmutability(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	now := time.Now().Unix()
	const (
		sidDefaultJA  = "s-ui-lang-default-ja"
		sidEmptyEN    = "s-ui-lang-empty-en"
		uiResetDelta  = "UI title language preference cleared; follow user prompt context."
		agentResetTxt = "Agent response language preference cleared"
	)
	seedSessionRow(t, store, sidDefaultJA, worktree, now)
	seedSessionRow(t, store, sidEmptyEN, worktree, now)

	prof := defaultProfile()
	engineSpec := config.EngineSpec{
		Command:                    fakeACPBinPath,
		SupportsSystemPromptAppend: true,
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
	)
	defer mgr.Shutdown(ctx)

	newCfg := func(sid, agentLang, uiLang string) SessionConfig {
		return SessionConfig{
			SessionID:     sid,
			EngineID:      "fake-acp",
			EngineSpec:    engineSpec,
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       prof,
			WorktreePath:  worktree,
			StaticPrefix:  "FROZEN-UI-" + sid,
			Mode:          "act",
			AgentLanguage: agentLang,
			UILanguage:    uiLang,
			RuntimeDir:    runtimeDir,
		}
	}

	// Session 1: AgentLanguage "default" + UILanguage "ja" -> "auto".
	if err := mgr.RegisterSession(newCfg(sidDefaultJA, "default", "ja")); err != nil {
		t.Fatalf("RegisterSession %s default/ja: %v", sidDefaultJA, err)
	}
	uiT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidDefaultJA,
		TurnSeq:    1,
		UserPrompt: "turn 1 ui ja",
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidDefaultJA, err)
	}
	if !strings.Contains(uiT1.PromptSent, formatResponseLanguageBlockWithUI("default", "ja")) || uiT1.StateDeltaAppended {
		t.Fatalf("%s turn 1 unexpected prompt/delta (delta=%v):\n%s", sidDefaultJA, uiT1.StateDeltaAppended, uiT1.PromptSent)
	}
	if strings.Contains(uiT1.PromptSent, "Write final user-facing responses") {
		t.Fatalf("%s turn 1 emitted agent-language wording for UI-only preference:\n%s", sidDefaultJA, uiT1.PromptSent)
	}

	if err := mgr.RegisterSession(newCfg(sidDefaultJA, "default", "auto")); err != nil {
		t.Fatalf("RegisterSession %s default/auto: %v", sidDefaultJA, err)
	}
	uiT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidDefaultJA,
		TurnSeq:    2,
		UserPrompt: "turn 2 ui reset to auto",
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidDefaultJA, err)
	}
	if !uiT2.StateDeltaAppended ||
		!strings.Contains(uiT2.PromptSent, uiResetDelta) ||
		strings.Contains(uiT2.PromptSent, "<response-language>") ||
		strings.Contains(uiT2.PromptSent, agentResetTxt) {
		t.Fatalf("%s turn 2 reset mismatch (delta=%v):\n%s", sidDefaultJA, uiT2.StateDeltaAppended, uiT2.PromptSent)
	}
	if uiT2.FrozenPrefixSHA256 != uiT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 drifted: %s -> %s", sidDefaultJA, uiT1.FrozenPrefixSHA256, uiT2.FrozenPrefixSHA256)
	}

	// Follow-up turn still at "auto" must NOT re-emit the one-time reset delta.
	uiT3, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidDefaultJA,
		TurnSeq:    3,
		UserPrompt: "turn 3 steady auto",
	})
	if err != nil {
		t.Fatalf("%s turn 3: %v", sidDefaultJA, err)
	}
	if uiT3.StateDeltaAppended || strings.Contains(uiT3.PromptSent, uiResetDelta) || strings.Contains(uiT3.PromptSent, "<response-language>") {
		t.Fatalf("%s turn 3 unexpectedly emitted reset delta or language block (delta=%v):\n%s", sidDefaultJA, uiT3.StateDeltaAppended, uiT3.PromptSent)
	}

	// Session 2: AgentLanguage "" + UILanguage "en" -> "" (empty clears preference).
	if err := mgr.RegisterSession(newCfg(sidEmptyEN, "", "en")); err != nil {
		t.Fatalf("RegisterSession %s empty/en: %v", sidEmptyEN, err)
	}
	enT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidEmptyEN,
		TurnSeq:    1,
		UserPrompt: "turn 1 ui en",
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidEmptyEN, err)
	}
	if !strings.Contains(enT1.PromptSent, formatResponseLanguageBlockWithUI("", "en")) || enT1.StateDeltaAppended {
		t.Fatalf("%s turn 1 unexpected prompt/delta (delta=%v):\n%s", sidEmptyEN, enT1.StateDeltaAppended, enT1.PromptSent)
	}

	if err := mgr.RegisterSession(newCfg(sidEmptyEN, "", "")); err != nil {
		t.Fatalf("RegisterSession %s empty/empty: %v", sidEmptyEN, err)
	}
	enT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidEmptyEN,
		TurnSeq:    2,
		UserPrompt: "turn 2 ui cleared",
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidEmptyEN, err)
	}
	if !enT2.StateDeltaAppended ||
		!strings.Contains(enT2.PromptSent, uiResetDelta) ||
		strings.Contains(enT2.PromptSent, "<response-language>") {
		t.Fatalf("%s turn 2 reset mismatch (delta=%v):\n%s", sidEmptyEN, enT2.StateDeltaAppended, enT2.PromptSent)
	}
	if enT2.FrozenPrefixSHA256 != enT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 drifted: %s -> %s", sidEmptyEN, enT1.FrozenPrefixSHA256, enT2.FrozenPrefixSHA256)
	}
}

func TestAgentLanguageResetEnqueuesStateDeltaAndPublishesBusSeq(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	now := time.Now().Unix()
	const (
		sidJaToDefault = "s-lang-ja-default"
		sidEnToEmpty   = "s-lang-en-empty"
		resetDelta     = "Agent response language preference cleared; follow user prompt context."
	)
	seedSessionRow(t, store, sidJaToDefault, worktree, now)
	seedSessionRow(t, store, sidEnToEmpty, worktree, now)

	bus := notify.NewEventBus(128)
	sub := bus.Subscribe(128)
	defer sub.Close()

	prof := defaultProfile()
	engineSpec := config.EngineSpec{
		Command:                    fakeACPBinPath,
		SupportsSystemPromptAppend: true,
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
	)
	defer mgr.Shutdown(ctx)

	newCfg := func(sid, lang string) SessionConfig {
		return SessionConfig{
			SessionID:     sid,
			EngineID:      "fake-acp",
			EngineSpec:    engineSpec,
			ModelID:       "m1",
			RoleID:        config.RoleImplementer,
			Profile:       prof,
			WorktreePath:  worktree,
			StaticPrefix:  "FROZEN-RESET-" + sid,
			Mode:          "act",
			AgentLanguage: lang,
			RuntimeDir:    runtimeDir,
		}
	}

	// Session 1: active "ja" -> "default" -> "default" (one-time reset delta + exact WS seq publish).
	if err := mgr.RegisterSession(newCfg(sidJaToDefault, "ja")); err != nil {
		t.Fatalf("RegisterSession %s ja: %v", sidJaToDefault, err)
	}
	jaT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidJaToDefault,
		TurnSeq:    1,
		UserPrompt: "turn 1 ja",
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidJaToDefault, err)
	}
	if !strings.Contains(jaT1.PromptSent, formatResponseLanguageBlock("ja")) || jaT1.StateDeltaAppended {
		t.Fatalf("%s turn 1 unexpected prompt/delta (delta=%v):\n%s", sidJaToDefault, jaT1.StateDeltaAppended, jaT1.PromptSent)
	}

	if err := mgr.RegisterSession(newCfg(sidJaToDefault, "default")); err != nil {
		t.Fatalf("RegisterSession %s default: %v", sidJaToDefault, err)
	}
	jaT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidJaToDefault,
		TurnSeq:    2,
		UserPrompt: "turn 2 reset to default",
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidJaToDefault, err)
	}
	if !jaT2.StateDeltaAppended ||
		!strings.Contains(jaT2.PromptSent, "<system-state-delta>") ||
		!strings.Contains(jaT2.PromptSent, resetDelta) ||
		strings.Contains(jaT2.PromptSent, "<response-language>") {
		t.Fatalf("%s turn 2 reset mismatch (delta=%v):\n%s", sidJaToDefault, jaT2.StateDeltaAppended, jaT2.PromptSent)
	}
	if jaT2.FrozenPrefixSHA256 != jaT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 drifted: %s -> %s", sidJaToDefault, jaT1.FrozenPrefixSHA256, jaT2.FrozenPrefixSHA256)
	}

	// Follow-up turn still at "default" must NOT re-emit the one-time reset delta.
	jaT3, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidJaToDefault,
		TurnSeq:    3,
		UserPrompt: "turn 3 steady default",
	})
	if err != nil {
		t.Fatalf("%s turn 3: %v", sidJaToDefault, err)
	}
	if jaT3.StateDeltaAppended || strings.Contains(jaT3.PromptSent, resetDelta) || strings.Contains(jaT3.PromptSent, "<response-language>") {
		t.Fatalf("%s turn 3 unexpectedly emitted reset delta or language block (delta=%v):\n%s", sidJaToDefault, jaT3.StateDeltaAppended, jaT3.PromptSent)
	}

	// Session 2: active "en" -> "" (empty clears preference identically).
	if err := mgr.RegisterSession(newCfg(sidEnToEmpty, "en")); err != nil {
		t.Fatalf("RegisterSession %s en: %v", sidEnToEmpty, err)
	}
	enT1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidEnToEmpty,
		TurnSeq:    1,
		UserPrompt: "turn 1 en",
	})
	if err != nil {
		t.Fatalf("%s turn 1: %v", sidEnToEmpty, err)
	}
	if !strings.Contains(enT1.PromptSent, formatResponseLanguageBlock("en")) || enT1.StateDeltaAppended {
		t.Fatalf("%s turn 1 unexpected prompt/delta (delta=%v):\n%s", sidEnToEmpty, enT1.StateDeltaAppended, enT1.PromptSent)
	}

	if err := mgr.RegisterSession(newCfg(sidEnToEmpty, "")); err != nil {
		t.Fatalf("RegisterSession %s empty: %v", sidEnToEmpty, err)
	}
	enT2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sidEnToEmpty,
		TurnSeq:    2,
		UserPrompt: "turn 2 reset to empty",
	})
	if err != nil {
		t.Fatalf("%s turn 2: %v", sidEnToEmpty, err)
	}
	if !enT2.StateDeltaAppended ||
		!strings.Contains(enT2.PromptSent, resetDelta) ||
		strings.Contains(enT2.PromptSent, "<response-language>") {
		t.Fatalf("%s turn 2 reset mismatch (delta=%v):\n%s", sidEnToEmpty, enT2.StateDeltaAppended, enT2.PromptSent)
	}
	if enT2.FrozenPrefixSHA256 != enT1.FrozenPrefixSHA256 {
		t.Fatalf("%s frozen_prefix_sha256 drifted: %s -> %s", sidEnToEmpty, enT1.FrozenPrefixSHA256, enT2.FrozenPrefixSHA256)
	}
	if mgr.SessionNewCount() != 2 {
		t.Fatalf("SessionNewCount = %d, want 2", mgr.SessionNewCount())
	}

	sub.Close()
	busDeltas := make(map[string][]notify.Event)
	for ev := range sub.C() {
		if ev.Kind == "state_delta" {
			busDeltas[ev.SessionID] = append(busDeltas[ev.SessionID], ev)
		}
	}

	for _, sid := range []string{sidJaToDefault, sidEnToEmpty} {
		var dbSeq, dbCreatedAt int64
		var dbTurnSeq, dbLayer int
		var dbSummary string
		var rowCount int
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta';`, sid,
		).Scan(&rowCount); err != nil {
			t.Fatalf("count state_delta for %s: %v", sid, err)
		}
		if rowCount != 1 {
			t.Fatalf("%s db state_delta count = %d, want 1", sid, rowCount)
		}
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT seq, turn_seq, layer, summary_text, created_at FROM events WHERE session_id = ? AND kind = 'state_delta';`, sid,
		).Scan(&dbSeq, &dbTurnSeq, &dbLayer, &dbSummary, &dbCreatedAt); err != nil {
			t.Fatalf("query state_delta row for %s: %v", sid, err)
		}
		if dbSeq <= 0 || dbTurnSeq != 2 || dbLayer != 1 || dbSummary != resetDelta {
			t.Fatalf("%s db row mismatch: seq=%d turn=%d layer=%d summary=%q", sid, dbSeq, dbTurnSeq, dbLayer, dbSummary)
		}
		got := busDeltas[sid]
		if len(got) != 1 {
			t.Fatalf("%s bus state_delta count = %d, want 1", sid, len(got))
		}
		if ev := got[0]; ev.Seq != dbSeq ||
			ev.SessionID != sid ||
			ev.TurnSeq != dbTurnSeq ||
			ev.Layer != dbLayer ||
			ev.Kind != "state_delta" ||
			ev.Summary != dbSummary ||
			ev.CreatedAt != dbCreatedAt {
			t.Fatalf("%s bus event mismatch: got %+v, want seq=%d turn=%d layer=%d summary=%q created_at=%d",
				sid, ev, dbSeq, dbTurnSeq, dbLayer, dbSummary, dbCreatedAt)
		}
	}
}

type toolOutcomeStubDriver struct {
	onUpdate func(UpdateEvent)
	promptFn func(ctx context.Context, providerSID string, emit func(UpdateEvent)) (SessionPromptResult, error)
}

func (d *toolOutcomeStubDriver) PID() int            { return 0 }
func (d *toolOutcomeStubDriver) LastUsed() time.Time { return time.Now() }
func (d *toolOutcomeStubDriver) Touch()              {}
func (d *toolOutcomeStubDriver) Close()              {}
func (d *toolOutcomeStubDriver) NewSession(context.Context, DriverSessionParams) (string, error) {
	return "acp-tool-outcome-sid", nil
}
func (d *toolOutcomeStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *toolOutcomeStubDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *toolOutcomeStubDriver) Prompt(ctx context.Context, providerSID string, _ []PromptContentBlock) (SessionPromptResult, error) {
	emit := func(ev UpdateEvent) {
		ev.SessionID = providerSID
		if d.onUpdate != nil {
			d.onUpdate(ev)
		}
	}
	if d.promptFn != nil {
		return d.promptFn(ctx, providerSID, emit)
	}
	return SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (d *toolOutcomeStubDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *toolOutcomeStubDriver) CancelSession(string) error { return nil }

type persistedEventRow struct {
	Seq               int64
	SessionID         string
	TurnSeq           int
	Layer             int
	Kind              string
	SummaryText       string
	ErrorOrCmdExcerpt string
	PayloadJSON       string
}

func querySessionEventsByKind(t *testing.T, store *db.Store, sessionID, kind string) []persistedEventRow {
	t.Helper()
	rows, err := store.Reader().QueryContext(context.Background(), `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, COALESCE(payload_json, '')
		FROM events
		WHERE session_id = ? AND kind = ?
		ORDER BY seq ASC;`, sessionID, kind)
	if err != nil {
		t.Fatalf("query events(%s, %s): %v", sessionID, kind, err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close events rows: %v", cerr)
		}
	}()
	var out []persistedEventRow
	for rows.Next() {
		var r persistedEventRow
		if serr := rows.Scan(&r.Seq, &r.SessionID, &r.TurnSeq, &r.Layer, &r.Kind, &r.SummaryText, &r.ErrorOrCmdExcerpt, &r.PayloadJSON); serr != nil {
			t.Fatalf("scan event row: %v", serr)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("events rows err: %v", err)
	}
	return out
}

func TestACPNativeToolFailureRecoveryMCPDedupeAndCanceledTurn(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	const (
		sidNormal   = "s-acp-toolfail-normal"
		sidErrored  = "s-acp-toolfail-errored"
		sidCanceled = "s-acp-toolfail-canceled"
		sidUnseeded = "s-acp-toolfail-unseeded"
	)
	now := fc.Now().Unix()
	seedSessionRow(t, store, sidNormal, worktree, now)
	seedSessionRow(t, store, sidErrored, worktree, now)
	seedSessionRow(t, store, sidCanceled, worktree, now)

	cancelEnteredCh := make(chan struct{})

	var mgr *WorkerManager
	mgr = NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_tool_outcomes", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &toolOutcomeStubDriver{
				onUpdate: cfg.Callbacks.OnUpdate,
				promptFn: func(pctx context.Context, _ string, emit func(UpdateEvent)) (SessionPromptResult, error) {
					switch cfg.SessionID {
					case sidNormal:
						rawErr := fmt.Sprintf("\x1b[31mfailed\x1b[0m reading %s/secret.go\nvia /tmp/scratch-42/tmp.txt Bearer tok_secret123 sk-abc12345 ghp_token9999", worktree)
						rawErrJSON, err := json.Marshal(rawErr)
						if err != nil {
							return SessionPromptResult{}, err
						}
						for i := 1; i <= 6; i++ {
							id := fmt.Sprintf("nat-fail-%d", i)
							emit(UpdateEvent{Kind: "tool_call", ToolCallID: id, ToolName: "read_file", ToolTitle: "Read File", ToolKind: "read", Status: "in_progress"})
							emit(UpdateEvent{Kind: "tool_call_update", ToolCallID: id, Status: "failed", RawOutput: rawErrJSON})
						}
						for i := 1; i <= 2; i++ {
							id := fmt.Sprintf("nat-ok-%d", i)
							emit(UpdateEvent{Kind: "tool_call", ToolCallID: id, ToolName: "read_file", ToolTitle: "Read File", ToolKind: "read", Status: "in_progress"})
							emit(UpdateEvent{Kind: "tool_call_update", ToolCallID: id, Status: "completed", RawOutput: json.RawMessage(`"ok"`)})
						}
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "nat-fallback-in", ToolName: "list_dir", ToolTitle: "List Dir", Status: "in_progress", RawInput: json.RawMessage(`{"path":"/tmp/x/dir"}`)})
						emit(UpdateEvent{Kind: "tool_call_update", ToolCallID: "nat-fallback-in", Status: "failed"})
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "nat-fallback-title", ToolName: "stat_file", ToolTitle: "stat_file missing target", Status: "failed"})
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "nat-green-only", ToolName: "grep_search", Status: "completed"})
						// MCP tool traces MUST be skipped (0 duplicate rows).
						mgr.RecordMCPToolCall(sidNormal, "ace_shell", `{"cmd":"false"}`, "[exit 1] boom", true, fc.Now().UnixMilli(), 10)
						mgr.RecordMCPToolCall(sidNormal, "ace_shell", `{"cmd":"true"}`, "ok", false, fc.Now().UnixMilli(), 5)
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "acp-ace-1", ToolName: "ace_edit", Status: "failed", RawOutput: json.RawMessage(`"edit conflict"`)})
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "acp-ace-2", ToolName: "ace_edit", Status: "completed", RawOutput: json.RawMessage(`"edited"`)})
						return SessionPromptResult{StopReason: "end_turn", Text: "done normal", ToolCalls: 12}, nil

					case sidErrored:
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "err-tc-1", ToolName: "search_web", ToolTitle: "Search Web", Status: "in_progress"})
						emit(UpdateEvent{Kind: "tool_call_update", ToolCallID: "err-tc-1", Status: "failed", RawOutput: json.RawMessage(`"upstream 502 bad gateway"`)})
						return SessionPromptResult{}, &RPCError{Code: -32000, Message: "non-retryable turn failure"}

					case sidCanceled:
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "can-tc-1", ToolName: "read_file", Status: "failed", RawOutput: json.RawMessage(`"canceled failure"`)})
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "can-tc-2", ToolName: "read_file", Status: "completed", RawOutput: json.RawMessage(`"canceled recovery"`)})
						close(cancelEnteredCh)
						<-pctx.Done()
						return SessionPromptResult{}, pctx.Err()

					case sidUnseeded:
						emit(UpdateEvent{Kind: "tool_call", ToolCallID: "unseeded-tc-1", ToolName: "read_file", Status: "failed", RawOutput: json.RawMessage(`"missing db row"`)})
						return SessionPromptResult{StopReason: "end_turn", Text: "ok unseeded", ToolCalls: 1}, nil
					}
					return SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	for _, sid := range []string{sidNormal, sidErrored, sidCanceled, sidUnseeded} {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng",
			EngineSpec:   config.EngineSpec{Kind: "stub_tool_outcomes"},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidNormal, TurnSeq: 1, UserPrompt: "run native tools"})
	if err != nil {
		t.Fatalf("RunTurn %s: %v", sidNormal, err)
	}
	if res.Trace == nil || len(res.Trace.ToolCalls) == 0 {
		t.Fatalf("expected populated trace for %s, got %+v", sidNormal, res.Trace)
	}

	type failPayload struct {
		Source       string `json:"source"`
		Tool         string `json:"tool"`
		Category     string `json:"category"`
		ErrorPreview string `json:"error_preview"`
		Fingerprint  string `json:"fingerprint"`
		TurnSeq      int    `json:"turn_seq"`
		WorktreePath string `json:"worktree_path"`
	}
	type recPayload struct {
		Source  string `json:"source"`
		Tool    string `json:"tool"`
		TurnSeq int    `json:"turn_seq"`
	}

	fails := querySessionEventsByKind(t, store, sidNormal, "tool_failure")
	if len(fails) != 7 {
		t.Fatalf("tool_failure count = %d, want 7 (5 capped read_file + 2 fallbacks); rows=%+v", len(fails), fails)
	}
	readFileCount := 0
	var gotListDirPreview, gotStatFilePreview string
	for i, ev := range fails {
		if ev.Layer != 2 || ev.Kind != "tool_failure" || ev.TurnSeq != 1 {
			t.Fatalf("fail[%d] meta = (layer=%d kind=%q turn=%d), want (2, tool_failure, 1)", i, ev.Layer, ev.Kind, ev.TurnSeq)
		}
		var p failPayload
		if uerr := json.Unmarshal([]byte(ev.PayloadJSON), &p); uerr != nil {
			t.Fatalf("fail[%d] unmarshal payload %q: %v", i, ev.PayloadJSON, uerr)
		}
		if p.Source != "acp_native" || p.Category != "tool_error" || p.TurnSeq != 1 || p.WorktreePath != worktree {
			t.Fatalf("fail[%d] payload = %+v, want source=acp_native category=tool_error turn=1 worktree=%q", i, p, worktree)
		}
		if p.Tool == "ace_shell" || p.Tool == "ace_edit" || p.Tool == "grep_search" {
			t.Fatalf("unexpected tool_failure for %q: %+v", p.Tool, p)
		}
		if strings.Contains(p.ErrorPreview, "\n") || strings.Contains(p.ErrorPreview, "\x1b") || len(p.ErrorPreview) > 512 {
			t.Fatalf("fail[%d] unsanitized error_preview = %q", i, p.ErrorPreview)
		}
		wantFP := NormalizeErrorFingerprint(p.ErrorPreview, worktree)
		if p.Fingerprint != wantFP || len(p.Fingerprint) != 16 {
			t.Fatalf("fail[%d] fingerprint = %q, want %q", i, p.Fingerprint, wantFP)
		}
		if ev.ErrorOrCmdExcerpt != p.ErrorPreview {
			t.Fatalf("fail[%d] excerpt %q != payload error_preview %q", i, ev.ErrorOrCmdExcerpt, p.ErrorPreview)
		}
		switch p.Tool {
		case "read_file":
			readFileCount++
			if !strings.Contains(p.ErrorPreview, "./secret.go") ||
				!strings.Contains(p.ErrorPreview, "<tmp>") ||
				!strings.Contains(p.ErrorPreview, "<REDACTED>") ||
				strings.Contains(p.ErrorPreview, worktree) ||
				strings.Contains(p.ErrorPreview, "tok_secret123") ||
				strings.Contains(p.ErrorPreview, "sk-abc12345") ||
				strings.Contains(p.ErrorPreview, "ghp_token9999") {
				t.Fatalf("read_file error_preview not properly sanitized: %q", p.ErrorPreview)
			}
		case "list_dir":
			gotListDirPreview = p.ErrorPreview
		case "stat_file":
			gotStatFilePreview = p.ErrorPreview
		default:
			t.Fatalf("unexpected tool in fails[%d]: %q", i, p.Tool)
		}
	}
	if readFileCount != 5 {
		t.Fatalf("read_file tool_failure count = %d, want 5 (per-(tool,fp) cap)", readFileCount)
	}
	if gotListDirPreview != `{"path":"<tmp>"}` {
		t.Fatalf("list_dir fallback preview = %q, want %q", gotListDirPreview, `{"path":"<tmp>"}`)
	}
	if gotStatFilePreview != "stat_file missing target" {
		t.Fatalf("stat_file fallback preview = %q, want %q", gotStatFilePreview, "stat_file missing target")
	}

	recs := querySessionEventsByKind(t, store, sidNormal, "tool_recovery")
	if len(recs) != 1 {
		t.Fatalf("tool_recovery count = %d, want 1; rows=%+v", len(recs), recs)
	}
	if recs[0].Layer != 2 || recs[0].Kind != "tool_recovery" || recs[0].TurnSeq != 1 {
		t.Fatalf("recovery meta = %+v, want layer=2 kind=tool_recovery turn=1", recs[0])
	}
	var rp recPayload
	if err := json.Unmarshal([]byte(recs[0].PayloadJSON), &rp); err != nil {
		t.Fatalf("unmarshal recovery payload: %v", err)
	}
	if rp.Source != "acp_native" || rp.Tool != "read_file" || rp.TurnSeq != 1 {
		t.Fatalf("recovery payload = %+v, want source=acp_native tool=read_file turn_seq=1", rp)
	}

	// Non-canceled turn error still persists native tool_failure before activeTurn teardown.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidErrored, TurnSeq: 2, UserPrompt: "trigger error"}); err == nil {
		t.Fatalf("expected non-canceled turn error for %s, got nil", sidErrored)
	}
	errFails := querySessionEventsByKind(t, store, sidErrored, "tool_failure")
	if len(errFails) != 1 {
		t.Fatalf("errored turn tool_failure count = %d, want 1; rows=%+v", len(errFails), errFails)
	}
	var ep failPayload
	if err := json.Unmarshal([]byte(errFails[0].PayloadJSON), &ep); err != nil {
		t.Fatalf("unmarshal errored fail payload: %v", err)
	}
	if ep.Source != "acp_native" || ep.Tool != "search_web" || ep.TurnSeq != 2 || ep.ErrorPreview != "upstream 502 bad gateway" {
		t.Fatalf("errored turn payload = %+v", ep)
	}

	// Canceled turn persists 0 tool_failure and 0 tool_recovery rows.
	cancelCtx, cancelTurn := context.WithCancel(ctx)
	turnErrCh := make(chan error, 1)
	go func() {
		_, terr := mgr.RunTurn(cancelCtx, TurnRequest{SessionID: sidCanceled, TurnSeq: 1, UserPrompt: "cancel mid-turn"})
		turnErrCh <- terr
	}()
	<-cancelEnteredCh
	cancelTurn()
	if terr := <-turnErrCh; !errors.Is(terr, context.Canceled) {
		t.Fatalf("canceled RunTurn err = %v, want context.Canceled", terr)
	}
	if got := querySessionEventsByKind(t, store, sidCanceled, "tool_failure"); len(got) != 0 {
		t.Fatalf("canceled turn persisted %d tool_failure rows, want 0 (%+v)", len(got), got)
	}
	if got := querySessionEventsByKind(t, store, sidCanceled, "tool_recovery"); len(got) != 0 {
		t.Fatalf("canceled turn persisted %d tool_recovery rows, want 0 (%+v)", len(got), got)
	}

	// Unseeded session (db.ErrSessionNotFound) is ignored cleanly without failing RunTurn.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidUnseeded, TurnSeq: 1, UserPrompt: "unseeded"}); err != nil {
		t.Fatalf("RunTurn unseeded session err = %v, want nil", err)
	}
	if got := querySessionEventsByKind(t, store, sidUnseeded, "tool_failure"); len(got) != 0 {
		t.Fatalf("unseeded session tool_failure count = %d, want 0", len(got))
	}
}

func TestPreToolUseDenialPersistenceAndPerTurnCap(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 27, 9, 30, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)

	const (
		sidParent   = "s-pretool-parent"
		sidChild    = "s-pretool-child"
		sidUnseeded = "s-pretool-unseeded"
	)
	now := fc.Now().Unix()
	seedSessionRow(t, store, sidParent, worktree, now)
	seedSessionRow(t, store, sidChild, worktree, now)

	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	tokParent, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken parent: %v", err)
	}
	tokUnseeded, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken unseeded: %v", err)
	}

	turn2ReadyCh := make(chan struct{})
	turn2ReleaseCh := make(chan struct{})
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithToolLister(mcpSrv.ListTools),
		WithDriverFactory("stub_pretool_turn", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &toolOutcomeStubDriver{
				onUpdate: cfg.Callbacks.OnUpdate,
				promptFn: func(pctx context.Context, _ string, _ func(UpdateEvent)) (SessionPromptResult, error) {
					close(turn2ReadyCh)
					select {
					case <-turn2ReleaseCh:
					case <-pctx.Done():
						return SessionPromptResult{}, pctx.Err()
					}
					return SessionPromptResult{StopReason: "end_turn", Text: "turn 2 ok"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	prof := defaultProfile()
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID: sidParent, EngineID: "eng", EngineSpec: config.EngineSpec{Kind: "stub_pretool_turn"},
		ModelID: "m1", RoleID: config.RoleImplementer, Profile: prof, WorktreePath: worktree,
		ACPSessionRef: "acp-parent-conv", IPCToken: tokParent, Mode: "act",
		PolicyContext: policy.SessionContext{SessionID: sidParent, WorktreePath: worktree, Mode: "act"},
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP parent: %v", err)
	}
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sidChild, EngineID: "eng", EngineSpec: config.EngineSpec{Kind: "stub_pretool_turn"},
		ModelID: "m1", RoleID: config.RoleImplementer, Profile: prof, WorktreePath: worktree,
		ACPSessionRef: "acp-child-conv", Mode: "act",
		PolicyContext: policy.SessionContext{SessionID: sidChild, WorktreePath: worktree, Mode: "act"},
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession child: %v", err)
	}
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID: sidUnseeded, EngineID: "eng", EngineSpec: config.EngineSpec{Kind: "stub_pretool_turn"},
		ModelID: "m1", RoleID: config.RoleImplementer, Profile: prof, WorktreePath: worktree,
		IPCToken: tokUnseeded, Mode: "act",
		PolicyContext: policy.SessionContext{SessionID: sidUnseeded, WorktreePath: worktree, Mode: "act"},
		RuntimeDir:    runtimeDir,
	}); err != nil {
		t.Fatalf("BindSessionWithMCP unseeded: %v", err)
	}

	sockPath := filepath.Join(runtimeDir, "pretool-rec.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	defer func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("close ln: %v", cerr)
		}
	}()
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	srv := &http.Server{Handler: mux}
	go func() {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serr)
		}
	}()
	defer func() {
		if serr := srv.Close(); serr != nil {
			t.Errorf("srv.Close: %v", serr)
		}
	}()

	runHook := func(sid, tok, input string) PreToolUseDecision {
		t.Helper()
		var out bytes.Buffer
		if err := RunPreToolUseHook(ctx, strings.NewReader(input), &out, sockPath, tok, sid, false); err != nil {
			t.Fatalf("RunPreToolUseHook(%s, %q) err = %v", sid, input, err)
		}
		var d PreToolUseDecision
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &d); err != nil {
			t.Fatalf("decode hook output %q: %v", out.String(), err)
		}
		return d
	}

	// 1. 5 denied bash calls -> all 5 return deny, SQLite persists capped <= 3 rows (TurnSeq fallback 1).
	for i := 0; i < 5; i++ {
		d := runHook(sidParent, tokParent, `{"tool_name":"bash","input":{"cmd":"ls"}}`)
		if d.Decision != "deny" || d.Reason == "" {
			t.Fatalf("bash denial #%d = %+v, want deny with reason", i+1, d)
		}
	}
	// 2. Different denied tool (write_file) in same turn gets its own per-tool cap; allowed ace_read persists 0.
	if d := runHook(sidParent, tokParent, `{"tool_name":"write_file","input":{"path":"a.go"}}`); d.Decision != "deny" {
		t.Fatalf("write_file decision = %+v, want deny", d)
	}
	if d := runHook(sidParent, tokParent, `{"tool_name":"ace_read","input":{"path":"README.md"}}`); d.Decision != "allow" {
		t.Fatalf("ace_read decision = %+v, want allow", d)
	}

	type preToolPayload struct {
		Source       string `json:"source"`
		Tool         string `json:"tool"`
		Category     string `json:"category"`
		ErrorPreview string `json:"error_preview"`
		TurnSeq      int    `json:"turn_seq"`
		WorktreePath string `json:"worktree_path"`
	}

	parentEvs := querySessionEventsByKind(t, store, sidParent, "tool_failure")
	if len(parentEvs) != 4 {
		t.Fatalf("parent tool_failure count = %d, want 4 (3 capped bash + 1 write_file); rows=%+v", len(parentEvs), parentEvs)
	}
	for i, ev := range parentEvs {
		wantTool := "bash"
		if i == 3 {
			wantTool = "write_file"
		}
		if ev.Layer != 2 || ev.Kind != "tool_failure" || ev.TurnSeq != 1 || ev.SummaryText != "pre_tool_use denied "+wantTool {
			t.Fatalf("parentEvs[%d] = %+v, want layer=2 kind=tool_failure turn=1 summary=%q", i, ev, "pre_tool_use denied "+wantTool)
		}
		var p preToolPayload
		if err := json.Unmarshal([]byte(ev.PayloadJSON), &p); err != nil {
			t.Fatalf("parentEvs[%d] unmarshal payload: %v", i, err)
		}
		if p.Source != "pre_tool_use" || p.Tool != wantTool || p.Category != "policy_denied" ||
			p.TurnSeq != 1 || p.WorktreePath != worktree || p.ErrorPreview == "" || p.ErrorPreview != ev.ErrorOrCmdExcerpt {
			t.Fatalf("parentEvs[%d] payload mismatch: %+v (excerpt=%q)", i, p, ev.ErrorOrCmdExcerpt)
		}
	}

	// 3. Shared-driver conversationId resolves to sidChild and persists under sidChild.
	if d := runHook(sidParent, tokParent, `{"conversationId":"acp-child-conv","tool_name":"bash"}`); d.Decision != "deny" {
		t.Fatalf("child conversationId decision = %+v, want deny", d)
	}
	childEvs := querySessionEventsByKind(t, store, sidChild, "tool_failure")
	if len(childEvs) != 1 || childEvs[0].SessionID != sidChild || childEvs[0].SummaryText != "pre_tool_use denied bash" {
		t.Fatalf("child events = %+v, want 1 bash denial for %s", childEvs, sidChild)
	}

	// 4. Starting a new turn (TurnSeq=2) resets per-turn cap and records TurnSeq=2.
	turn2ErrCh := make(chan error, 1)
	go func() {
		_, terr := mgr.RunTurn(ctx, TurnRequest{SessionID: sidParent, TurnSeq: 2, UserPrompt: "turn 2"})
		turn2ErrCh <- terr
	}()
	<-turn2ReadyCh
	for i := 0; i < 4; i++ {
		if d := runHook(sidParent, tokParent, `{"tool_name":"bash"}`); d.Decision != "deny" {
			t.Fatalf("turn 2 bash denial #%d = %+v, want deny", i+1, d)
		}
	}
	close(turn2ReleaseCh)
	if terr := <-turn2ErrCh; terr != nil {
		t.Fatalf("turn 2 RunTurn err = %v", terr)
	}

	parentEvsAfter := querySessionEventsByKind(t, store, sidParent, "tool_failure")
	if len(parentEvsAfter) != 7 {
		t.Fatalf("parent total tool_failure after turn 2 = %d, want 7 (4 in turn 1 + 3 capped in turn 2)", len(parentEvsAfter))
	}
	turn2Count := 0
	for _, ev := range parentEvsAfter {
		if ev.TurnSeq == 2 {
			turn2Count++
			var p preToolPayload
			if err := json.Unmarshal([]byte(ev.PayloadJSON), &p); err != nil {
				t.Fatalf("unmarshal turn 2 payload: %v", err)
			}
			if p.TurnSeq != 2 || p.Source != "pre_tool_use" || p.Tool != "bash" || p.Category != "policy_denied" {
				t.Fatalf("turn 2 payload mismatch: %+v", p)
			}
		}
	}
	if turn2Count != 3 {
		t.Fatalf("turn 2 bash tool_failure count = %d, want 3", turn2Count)
	}

	// 5. Unseeded session (db.ErrSessionNotFound) still returns HTTP 200 deny cleanly with 0 rows.
	if d := runHook(sidUnseeded, tokUnseeded, `{"tool_name":"bash"}`); d.Decision != "deny" {
		t.Fatalf("unseeded session PreToolUse decision = %+v, want deny", d)
	}
	if got := querySessionEventsByKind(t, store, sidUnseeded, "tool_failure"); len(got) != 0 {
		t.Fatalf("unseeded session tool_failure count = %d, want 0", len(got))
	}
}

func TestWorkerManagerSetMaxWarmWorkersLiveEviction(t *testing.T) {
	ctx := context.Background()

	t.Run("evicts excess idle drivers immediately on SetMaxWarmWorkers", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC))
		mgr := NewWorkerManager(
			WithClock(fc),
			WithManagerLimits(3, 600*time.Second, 1800*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
		)
		defer mgr.Shutdown(ctx)

		if got := mgr.MaxWarmWorkers(); got != 3 {
			t.Fatalf("initial MaxWarmWorkers = %d, want 3", got)
		}
		spec := config.EngineSpec{Command: fakeACPBinPath}
		for _, sid := range []string{"s-warm-1", "s-warm-2", "s-warm-3"} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID: sid, EngineID: "fake", EngineSpec: spec, ModelID: "m1",
				RoleID: config.RoleImplementer, Profile: defaultProfile(),
				WorktreePath: worktree, RuntimeDir: runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
		}

		pids := make([]int, 3)
		for i, sid := range []string{"s-warm-1", "s-warm-2", "s-warm-3"} {
			if i > 0 {
				fc.Advance(10 * time.Second)
			}
			if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm " + sid}); err != nil {
				t.Fatalf("RunTurn %s: %v", sid, err)
			}
			pids[i] = mgr.WorkerPID(sid)
		}
		if pids[0] <= 0 || pids[1] <= 0 || pids[2] <= 0 || pids[0] == pids[1] || pids[1] == pids[2] || pids[0] == pids[2] {
			t.Fatalf("expected 3 distinct positive PIDs, got %v", pids)
		}
		if mgr.ActiveWarmWorkers() != 3 || mgr.MaxWarmWorkers() != 3 {
			t.Fatalf("before decrease = (active=%d, max=%d), want (3, 3)", mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}

		// Non-positive updates are ignored without evicting warm drivers.
		mgr.SetMaxWarmWorkers(0)
		mgr.SetMaxWarmWorkers(-2)
		if mgr.ActiveWarmWorkers() != 3 || mgr.MaxWarmWorkers() != 3 {
			t.Fatalf("after non-positive SetMaxWarmWorkers = (active=%d, max=%d), want (3, 3)", mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}

		// Decreasing maxWarm from 3 to 1 immediately evicts the 2 oldest idle drivers (s-warm-1, s-warm-2).
		mgr.SetMaxWarmWorkers(1)
		if mgr.MaxWarmWorkers() != 1 || mgr.ActiveWarmWorkers() != 1 {
			t.Fatalf("after SetMaxWarmWorkers(1) = (active=%d, max=%d), want (1, 1)", mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}
		if mgr.WorkerPID("s-warm-1") != 0 || mgr.WorkerPID("s-warm-2") != 0 || mgr.WorkerPID("s-warm-3") != pids[2] {
			t.Fatalf("unexpected PIDs after eviction: s1=%d s2=%d s3=%d (want 0, 0, %d)",
				mgr.WorkerPID("s-warm-1"), mgr.WorkerPID("s-warm-2"), mgr.WorkerPID("s-warm-3"), pids[2])
		}
		requireEventuallyESRCH(t, pids[0], 500*time.Millisecond)
		requireEventuallyESRCH(t, pids[1], 500*time.Millisecond)
		if err := syscall.Kill(pids[2], 0); err != nil {
			t.Fatalf("retained s-warm-3 pid %d not alive: %v", pids[2], err)
		}
	})

	t.Run("does not kill actively running turns and updates maxWarm under race", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC))
		mgr := NewWorkerManager(
			WithClock(fc),
			WithManagerLimits(3, 600*time.Second, 1800*time.Second, 200*time.Millisecond, 1800*time.Millisecond),
		)
		defer mgr.Shutdown(ctx)

		spec := config.EngineSpec{Command: fakeACPBinPath}
		rel1, rel2 := filepath.Join(base, "run-1.release"), filepath.Join(base, "run-2.release")
		ready1, ready2 := make(chan struct{}, 1), make(chan struct{}, 1)

		register := func(sid string, readyCh chan struct{}) {
			t.Helper()
			var cb WorkerCallbacks
			if readyCh != nil {
				cb.OnUpdate = func(ev UpdateEvent) {
					if ev.Kind == "fake_ready" && ev.Ready == "wait_release" {
						select {
						case readyCh <- struct{}{}:
						default:
						}
					}
				}
			}
			if err := mgr.RegisterSession(SessionConfig{
				SessionID: sid, EngineID: "fake", EngineSpec: spec, ModelID: "m1",
				RoleID: config.RoleImplementer, Profile: defaultProfile(),
				WorktreePath: worktree, RuntimeDir: runtimeDir, Callbacks: cb,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
		}
		register("s-idle", nil)
		register("s-run-1", ready1)
		register("s-run-2", ready2)

		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-idle", TurnSeq: 1, UserPrompt: "warm idle"}); err != nil {
			t.Fatalf("RunTurn s-idle: %v", err)
		}
		pidIdle := mgr.WorkerPID("s-idle")
		fc.Advance(10 * time.Second)

		type turnOutcome struct {
			res TurnResult
			err error
		}
		done1, done2 := make(chan turnOutcome, 1), make(chan turnOutcome, 1)
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-run-1", TurnSeq: 1, UserPrompt: "[FAKE:WAIT_RELEASE:" + rel1 + "]"})
			done1 <- turnOutcome{res: res, err: err}
		}()
		go func() {
			res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-run-2", TurnSeq: 1, UserPrompt: "[FAKE:WAIT_RELEASE:" + rel2 + "]"})
			done2 <- turnOutcome{res: res, err: err}
		}()
		for _, tc := range []struct {
			name string
			ch   <-chan struct{}
		}{{"s-run-1", ready1}, {"s-run-2", ready2}} {
			select {
			case <-tc.ch:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for %s fake_ready", tc.name)
			}
		}

		pidRun1, pidRun2 := mgr.WorkerPID("s-run-1"), mgr.WorkerPID("s-run-2")
		if pidIdle <= 0 || pidRun1 <= 0 || pidRun2 <= 0 || pidRun1 == pidRun2 {
			t.Fatalf("unexpected PIDs: idle=%d run1=%d run2=%d", pidIdle, pidRun1, pidRun2)
		}
		if mgr.ActiveWarmWorkers() != 3 || mgr.MaxWarmWorkers() != 3 {
			t.Fatalf("before live decrease = (active=%d, max=%d), want (3, 3)", mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}

		// Concurrently lower maxWarm to 1 while reading MaxWarmWorkers/ActiveWarmWorkers under -race.
		raceStart := make(chan struct{})
		var raceWG sync.WaitGroup
		raceWG.Add(2)
		go func() {
			defer raceWG.Done()
			<-raceStart
			mgr.SetMaxWarmWorkers(1)
		}()
		go func() {
			defer raceWG.Done()
			<-raceStart
			for i := 0; i < 8; i++ {
				if gotMax := mgr.MaxWarmWorkers(); gotMax != 1 && gotMax != 3 {
					t.Errorf("concurrent MaxWarmWorkers = %d, want 1 or 3", gotMax)
				}
				if gotActive := mgr.ActiveWarmWorkers(); gotActive < 2 || gotActive > 3 {
					t.Errorf("concurrent ActiveWarmWorkers = %d, want 2 or 3", gotActive)
				}
			}
		}()
		close(raceStart)
		raceWG.Wait()

		if mgr.MaxWarmWorkers() != 1 || mgr.ActiveWarmWorkers() != 2 {
			t.Fatalf("after SetMaxWarmWorkers(1) with 2 running = (active=%d, max=%d), want (2, 1)",
				mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}
		if mgr.WorkerPID("s-idle") != 0 {
			t.Fatalf("expected idle s-idle evicted, still has pid %d", mgr.WorkerPID("s-idle"))
		}
		requireEventuallyESRCH(t, pidIdle, 500*time.Millisecond)

		if mgr.WorkerPID("s-run-1") != pidRun1 || mgr.WorkerPID("s-run-2") != pidRun2 {
			t.Fatalf("running PIDs changed: got (%d, %d), want (%d, %d)",
				mgr.WorkerPID("s-run-1"), mgr.WorkerPID("s-run-2"), pidRun1, pidRun2)
		}
		if err := syscall.Kill(pidRun1, 0); err != nil {
			t.Fatalf("running s-run-1 pid %d killed: %v", pidRun1, err)
		}
		if err := syscall.Kill(pidRun2, 0); err != nil {
			t.Fatalf("running s-run-2 pid %d killed: %v", pidRun2, err)
		}
		select {
		case out := <-done1:
			t.Fatalf("s-run-1 exited prematurely: %+v", out)
		case out := <-done2:
			t.Fatalf("s-run-2 exited prematurely: %+v", out)
		default:
		}

		// Release both turns sequentially and verify clean completion, then evict the older idle driver.
		awaitDone := func(name string, ch <-chan turnOutcome) {
			t.Helper()
			select {
			case out := <-ch:
				if out.err != nil || out.res.StopReason != "end_turn" {
					t.Fatalf("%s outcome = (%+v, %v), want end_turn/nil", name, out.res, out.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for %s completion", name)
			}
		}
		if err := os.WriteFile(rel1, []byte("go"), 0o600); err != nil {
			t.Fatalf("write rel1: %v", err)
		}
		awaitDone("s-run-1", done1)
		fc.Advance(10 * time.Second)
		if err := os.WriteFile(rel2, []byte("go"), 0o600); err != nil {
			t.Fatalf("write rel2: %v", err)
		}
		awaitDone("s-run-2", done2)

		mgr.SetMaxWarmWorkers(1)
		if mgr.MaxWarmWorkers() != 1 || mgr.ActiveWarmWorkers() != 1 {
			t.Fatalf("after post-turn SetMaxWarmWorkers(1) = (active=%d, max=%d), want (1, 1)",
				mgr.ActiveWarmWorkers(), mgr.MaxWarmWorkers())
		}
		if mgr.WorkerPID("s-run-1") != 0 || mgr.WorkerPID("s-run-2") != pidRun2 {
			t.Fatalf("expected s-run-1 evicted and s-run-2 pid %d retained, got (%d, %d)",
				pidRun2, mgr.WorkerPID("s-run-1"), mgr.WorkerPID("s-run-2"))
		}
		requireEventuallyESRCH(t, pidRun1, 500*time.Millisecond)
		if err := syscall.Kill(pidRun2, 0); err != nil {
			t.Fatalf("retained s-run-2 pid %d not alive: %v", pidRun2, err)
		}
	})
}

type stubDetailedQuotaProbe struct {
	mu      sync.Mutex
	calls   int
	details func(call int) (map[string]quota.BucketSnapshot, error)
}

func (p *stubDetailedQuotaProbe) FetchBuckets(ctx context.Context) (map[string]float64, error) {
	snaps, err := p.FetchBucketDetails(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(snaps))
	for k, s := range snaps {
		out[k] = s.RemainingRatio
	}
	return out, nil
}

func (p *stubDetailedQuotaProbe) FetchBucketDetails(_ context.Context) (map[string]quota.BucketSnapshot, error) {
	p.mu.Lock()
	p.calls++
	c := p.calls
	fn := p.details
	p.mu.Unlock()
	return fn(c)
}

type quotaWaitStubDriver struct {
	mu       sync.Mutex
	nextSID  int
	closed   atomic.Bool
	onClose  func()
	promptFn func(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error)
}

func (d *quotaWaitStubDriver) PID() int            { return 0 }
func (d *quotaWaitStubDriver) LastUsed() time.Time { return time.Now() }
func (d *quotaWaitStubDriver) Touch()              {}
func (d *quotaWaitStubDriver) Close() {
	if d.closed.CompareAndSwap(false, true) && d.onClose != nil {
		d.onClose()
	}
}
func (d *quotaWaitStubDriver) Initialize(context.Context) (AgentCapabilities, error) {
	return AgentCapabilities{SystemPromptAppend: true}, nil
}
func (d *quotaWaitStubDriver) NewSession(context.Context, DriverSessionParams) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextSID++
	return fmt.Sprintf("qwait-sid-%d", d.nextSID), nil
}
func (d *quotaWaitStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *quotaWaitStubDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *quotaWaitStubDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	return d.promptFn(ctx, providerSID, blocks)
}
func (d *quotaWaitStubDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *quotaWaitStubDriver) CancelSession(string) error { return nil }

func TestRunTurnPreTurnQuotaWaitRecoversAndPreservesPendingDeltas(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)
	store, bs := openACPStore(t, base, fc)
	bus := notify.NewEventBus(16)
	sub := bus.Subscribe(16)
	defer sub.Close()

	sid := "s-preturn-qwait"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	reset1 := t0.Add(12 * time.Minute)
	reset2 := t0.Add(13 * time.Minute)
	probe := &stubDetailedQuotaProbe{
		details: func(call int) (map[string]quota.BucketSnapshot, error) {
			switch call {
			case 1, 2:
				return map[string]quota.BucketSnapshot{
					"cloud": {RemainingRatio: 0.0, ResetAt: &reset1},
				}, nil
			case 3:
				return map[string]quota.BucketSnapshot{
					"cloud": {RemainingRatio: 0.0, ResetAt: &reset2},
				}, nil
			default:
				return map[string]quota.BucketSnapshot{
					"cloud": {RemainingRatio: 0.85},
				}, nil
			}
		},
	}

	qCfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.0,
		WarnRemainingRatio: 0.2,
		ProbeCacheTTLS:     60,
		WaitOnExhaustion:   true,
		WaitPollIntervalS:  30,
		MaxWaitS:           3600,
	}
	engCfg := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"stub-eng": {Kind: "stub_qwait", QuotaBucket: "cloud"},
		},
	}
	qg := quota.NewCommandQuotaGuard(qCfg, engCfg, quota.WithCommandClock(fc), quota.WithProbeAdapter(probe))

	var driverSpawns atomic.Int32
	type waitRecord struct {
		sessionID string
		bucket    string
		resetAt   string
		attempt   int
	}
	var waits []waitRecord
	var sleepDurations []time.Duration

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithEventBus(bus),
		WithClock(fc),
		WithQuotaGuard(qg),
		WithQuotaWaitConfig(qCfg),
		WithQuotaWaitCallback(func(sessionID string, st quota.Status, _ time.Time, attempt int) {
			if got := driverSpawns.Load(); got != 0 {
				t.Errorf("OnWait attempt %d saw %d drivers spawned, want 0", attempt, got)
			}
			rs := ""
			if st.ResetAt != nil {
				rs = st.ResetAt.UTC().Format(time.RFC3339)
			}
			waits = append(waits, waitRecord{
				sessionID: sessionID,
				bucket:    st.Bucket,
				resetAt:   rs,
				attempt:   attempt,
			})
		}),
		WithQuotaWaitSleep(func(sctx context.Context, d time.Duration) error {
			if err := sctx.Err(); err != nil {
				return err
			}
			if got := driverSpawns.Load(); got != 0 {
				t.Errorf("quotaWaitSleep saw %d drivers spawned, want 0", got)
			}
			sleepDurations = append(sleepDurations, d)
			fc.Advance(d)
			return nil
		}),
		WithDriverFactory("stub_qwait", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			driverSpawns.Add(1)
			return &quotaWaitStubDriver{
				promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
					return SessionPromptResult{StopReason: "end_turn", Text: "ok after quota wait"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "stub-eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_qwait", QuotaBucket: "cloud"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "run after quota reset",
	})
	if err != nil {
		t.Fatalf("RunTurn err = %v, want nil", err)
	}
	if res.StopReason != "end_turn" || res.AssistantText != "ok after quota wait" {
		t.Fatalf("RunTurn result = %+v, want end_turn / ok after quota wait", res)
	}
	if got := driverSpawns.Load(); got != 1 {
		t.Fatalf("driver spawns = %d, want 1", got)
	}
	if !res.StateDeltaAppended || !strings.Contains(res.PromptSent, "Mode switched to ask_plan.") {
		t.Fatalf("pending delta lost during pre-turn quota wait: stateDeltaAppended=%v prompt=%q", res.StateDeltaAppended, res.PromptSent)
	}
	if len(waits) != 3 {
		t.Fatalf("wait callback count = %d, want 3; waits=%+v", len(waits), waits)
	}
	for i, w := range waits {
		wantReset := reset1.Format(time.RFC3339)
		if i == 2 {
			wantReset = reset2.Format(time.RFC3339)
		}
		if w.sessionID != sid || w.bucket != "cloud" || w.resetAt != wantReset || w.attempt != i+1 {
			t.Fatalf("waits[%d] = %+v, want session=%s bucket=cloud reset=%s attempt=%d", i, w, sid, wantReset, i+1)
		}
	}
	wantSleeps := []time.Duration{5 * time.Minute, 5 * time.Minute, 3*time.Minute + 2*time.Second}
	if !reflect.DeepEqual(sleepDurations, wantSleeps) {
		t.Fatalf("sleep durations = %v, want %v", sleepDurations, wantSleeps)
	}

	var statusEvents []notify.Event
	for {
		select {
		case ev := <-sub.C():
			if ev.Kind == "status" {
				statusEvents = append(statusEvents, ev)
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if len(statusEvents) != 2 {
		t.Fatalf("status event count = %d, want 2 (attempt 1 + reset time change, deduped on unchanged poll); events=%+v", len(statusEvents), statusEvents)
	}
	if statusEvents[0].Layer != 1 || statusEvents[0].SessionID != sid || statusEvents[0].TurnSeq != 1 ||
		!strings.Contains(statusEvents[0].Summary, "cloud") || !strings.Contains(statusEvents[0].Summary, reset1.Format(time.RFC3339)) {
		t.Fatalf("statusEvents[0] = %+v", statusEvents[0])
	}
	if statusEvents[1].Layer != 1 || statusEvents[1].SessionID != sid || statusEvents[1].TurnSeq != 1 ||
		!strings.Contains(statusEvents[1].Summary, "cloud") || !strings.Contains(statusEvents[1].Summary, reset2.Format(time.RFC3339)) {
		t.Fatalf("statusEvents[1] = %+v", statusEvents[1])
	}
}

func TestRunTurnPreTurnQuotaWaitCanceled(t *testing.T) {
	ctx := context.Background()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	t0 := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	fc := config.NewFakeClock(t0)
	store, bs := openACPStore(t, base, fc)

	sid := "s-preturn-qwait-cancel"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	resetAt := t0.Add(30 * time.Minute)
	var recovered atomic.Bool
	probe := &stubDetailedQuotaProbe{
		details: func(_ int) (map[string]quota.BucketSnapshot, error) {
			if recovered.Load() {
				return map[string]quota.BucketSnapshot{
					"cloud": {RemainingRatio: 0.9},
				}, nil
			}
			return map[string]quota.BucketSnapshot{
				"cloud": {RemainingRatio: 0.0, ResetAt: &resetAt},
			}, nil
		},
	}

	qCfg := config.QuotaConfig{
		Mode:               "command",
		MinRemainingRatio:  0.0,
		WarnRemainingRatio: 0.2,
		ProbeCacheTTLS:     60,
		WaitOnExhaustion:   true,
		WaitPollIntervalS:  30,
		MaxWaitS:           3600,
	}
	engCfg := config.EnginesConfig{
		Engines: map[string]config.EngineSpec{
			"stub-eng": {Kind: "stub_qwait_cancel", QuotaBucket: "cloud"},
		},
	}
	qg := quota.NewCommandQuotaGuard(qCfg, engCfg, quota.WithCommandClock(fc), quota.WithProbeAdapter(probe))

	var driverSpawns atomic.Int32
	sleepEntered := make(chan struct{})
	var closeOnce sync.Once

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithQuotaGuard(qg),
		WithQuotaWaitConfig(qCfg),
		WithQuotaWaitSleep(func(sctx context.Context, _ time.Duration) error {
			closeOnce.Do(func() { close(sleepEntered) })
			<-sctx.Done()
			return sctx.Err()
		}),
		WithDriverFactory("stub_qwait_cancel", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			driverSpawns.Add(1)
			return &quotaWaitStubDriver{
				promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
					return SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "stub-eng",
		EngineSpec:   config.EngineSpec{Kind: "stub_qwait_cancel", QuotaBucket: "cloud"},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode: %v", err)
	}

	turnCtx, cancelTurn := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, rerr := mgr.RunTurn(turnCtx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "cancel while waiting",
		})
		errCh <- rerr
	}()

	<-sleepEntered
	cancelTurn()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RunTurn err = %v, want context.Canceled", err)
	}
	if got := driverSpawns.Load(); got != 0 {
		t.Fatalf("S9 violation: driver spawns = %d, want 0 on canceled quota wait", got)
	}
	if got := mgr.SessionNewCount(); got != 0 {
		t.Fatalf("S9 violation: SessionNewCount = %d, want 0 on canceled quota wait", got)
	}

	// Verify pending delta was restored on cancel and delivered once quota recovers.
	recovered.Store(true)
	qg.InvalidateCache()
	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "after recovery",
	})
	if err != nil {
		t.Fatalf("subsequent RunTurn err = %v", err)
	}
	if !res.StateDeltaAppended || !strings.Contains(res.PromptSent, "Mode switched to ask_plan.") {
		t.Fatalf("pending delta lost after canceled quota wait: %q", res.PromptSent)
	}
}

func TestRunTurnMidTurnRuntime429Recovery(t *testing.T) {
	t.Run("rpc_429_triggers_record429_wait_replay_and_preserves_non_quota_retry_budget", func(t *testing.T) {
		ctx := context.Background()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		store, bs := openACPStore(t, base, fc)
		bus := notify.NewEventBus(16)
		sub := bus.Subscribe(16)
		defer sub.Close()

		sid := "s-midturn-429-rpc"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		// Probe always reports healthy 0.90 (simulating probe lag / transient burst 429)
		// so RunTurn must trigger Record429 on the resolved bucket to activate cooldown waiting.
		probe := &stubDetailedQuotaProbe{
			details: func(_ int) (map[string]quota.BucketSnapshot, error) {
				return map[string]quota.BucketSnapshot{
					"cloud": {RemainingRatio: 0.90},
				}, nil
			},
		}
		qCfg := config.QuotaConfig{
			Mode:               "command",
			MinRemainingRatio:  0.0,
			WarnRemainingRatio: 0.2,
			CircuitBreaker429S: 120,
			ProbeCacheTTLS:     60,
			WaitOnExhaustion:   true,
			WaitPollIntervalS:  30,
			MaxWaitS:           3600,
		}
		engCfg := config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub-eng": {Kind: "stub_midturn_429", QuotaBucket: "cloud"},
			},
		}
		qg := quota.NewCommandQuotaGuard(qCfg, engCfg, quota.WithCommandClock(fc), quota.WithProbeAdapter(probe))

		var driverSpawns atomic.Int32
		var driverCloses atomic.Int32
		var promptCalls atomic.Int32
		var promptsMu sync.Mutex
		var prompts []string
		var waitBuckets []string
		var waitResets []time.Time
		var sleepDurations []time.Duration

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithEventBus(bus),
			WithClock(fc),
			WithQuotaGuard(qg),
			WithQuotaWaitConfig(qCfg),
			WithQuotaWaitCallback(func(sessionID string, st quota.Status, _ time.Time, attempt int) {
				if sessionID != sid || attempt != 1 {
					t.Errorf("unexpected OnWait args: sid=%q attempt=%d", sessionID, attempt)
				}
				waitBuckets = append(waitBuckets, st.Bucket)
				if st.ResetAt != nil {
					waitResets = append(waitResets, *st.ResetAt)
				}
			}),
			WithQuotaWaitSleep(func(sctx context.Context, d time.Duration) error {
				if err := sctx.Err(); err != nil {
					return err
				}
				sleepDurations = append(sleepDurations, d)
				fc.Advance(d)
				return nil
			}),
			WithDriverFactory("stub_midturn_429", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				driverSpawns.Add(1)
				return &quotaWaitStubDriver{
					onClose: func() { driverCloses.Add(1) },
					promptFn: func(_ context.Context, _ string, blocks []PromptContentBlock) (SessionPromptResult, error) {
						call := promptCalls.Add(1)
						if len(blocks) > 0 {
							promptsMu.Lock()
							prompts = append(prompts, blocks[0].Text)
							promptsMu.Unlock()
						}
						switch call {
						case 1:
							return SessionPromptResult{}, &RPCError{Code: -32603, Message: "HTTP 429 resource_exhausted"}
						case 2:
							// Non-quota retryable ErrEmptySuccess proves the 1-retry budget was NOT consumed by 429 recovery.
							return SessionPromptResult{StopReason: "end_turn", Text: ""}, nil
						default:
							return SessionPromptResult{StopReason: "end_turn", Text: "recovered after 429 and empty"}, nil
						}
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "stub-eng",
			EngineSpec:   config.EngineSpec{Kind: "stub_midturn_429", QuotaBucket: "cloud"},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    2,
			UserPrompt: "continue work",
			History: []TurnRecord{
				{TurnSeq: 1, UserPrompt: "prior user prompt", Assistant: "prior assistant reply"},
			},
		})
		if err != nil {
			t.Fatalf("RunTurn err = %v, want nil", err)
		}
		if res.AssistantText != "recovered after 429 and empty" || res.Retries != 2 {
			t.Fatalf("RunTurn result = (text=%q, retries=%d), want (recovered after 429 and empty, 2)", res.AssistantText, res.Retries)
		}
		if driverSpawns.Load() != 3 || driverCloses.Load() != 2 {
			t.Fatalf("driver spawns=%d closes=%d, want (3, 2)", driverSpawns.Load(), driverCloses.Load())
		}
		if len(waitBuckets) != 1 || waitBuckets[0] != "cloud" {
			t.Fatalf("waitBuckets = %v, want [cloud]", waitBuckets)
		}
		wantCooldownUntil := t0.Add(120 * time.Second)
		if len(waitResets) != 1 || !waitResets[0].Equal(wantCooldownUntil) {
			t.Fatalf("waitResets = %v, want [%s]", waitResets, wantCooldownUntil.Format(time.RFC3339))
		}
		wantSleeps := []time.Duration{122 * time.Second}
		if !reflect.DeepEqual(sleepDurations, wantSleeps) {
			t.Fatalf("sleepDurations = %v, want %v", sleepDurations, wantSleeps)
		}
		promptsMu.Lock()
		gotPrompts := append([]string(nil), prompts...)
		promptsMu.Unlock()
		if len(gotPrompts) != 3 || !strings.Contains(gotPrompts[1], "prior user prompt") || !strings.Contains(gotPrompts[1], "prior assistant reply") {
			t.Fatalf("retry prompt missing replay context: %+v", gotPrompts)
		}

		var sawStatus bool
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind == "status" && ev.Layer == 1 && ev.SessionID == sid && ev.TurnSeq == 2 &&
					strings.Contains(ev.Summary, "cloud") && strings.Contains(ev.Summary, wantCooldownUntil.Format(time.RFC3339)) {
					sawStatus = true
				}
			default:
				goto doneStatusCheck
			}
		}
	doneStatusCheck:
		if !sawStatus {
			t.Fatalf("expected Layer-1 status event on EventBus for 429 cooldown wait")
		}
	})

	t.Run("inline_resource_exhausted_triggers_quota_wait_and_recovers", func(t *testing.T) {
		ctx := context.Background()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		t0 := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		store, bs := openACPStore(t, base, fc)

		sid := "s-midturn-inline-re"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		resetAt := t0.Add(90 * time.Second)
		probe := &stubDetailedQuotaProbe{
			details: func(call int) (map[string]quota.BucketSnapshot, error) {
				switch call {
				case 1:
					// Pre-turn probe passes.
					return map[string]quota.BucketSnapshot{
						"cloud": {RemainingRatio: 0.10},
					}, nil
				case 2:
					// Mid-turn re-probe reflects exhausted bucket with ResetAt.
					return map[string]quota.BucketSnapshot{
						"cloud": {RemainingRatio: 0.0, ResetAt: &resetAt},
					}, nil
				default:
					return map[string]quota.BucketSnapshot{
						"cloud": {RemainingRatio: 0.80},
					}, nil
				}
			},
		}
		qCfg := config.QuotaConfig{
			Mode:               "command",
			MinRemainingRatio:  0.0,
			WarnRemainingRatio: 0.2,
			CircuitBreaker429S: 120,
			ProbeCacheTTLS:     60,
			WaitOnExhaustion:   true,
			WaitPollIntervalS:  30,
			MaxWaitS:           3600,
		}
		engCfg := config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub-eng": {Kind: "stub_midturn_inline", QuotaBucket: "cloud"},
			},
		}
		qg := quota.NewCommandQuotaGuard(qCfg, engCfg, quota.WithCommandClock(fc), quota.WithProbeAdapter(probe))

		var driverSpawns atomic.Int32
		var driverCloses atomic.Int32
		var promptCalls atomic.Int32
		var waitCalls int

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithQuotaGuard(qg),
			WithQuotaWaitConfig(qCfg),
			WithQuotaWaitCallback(func(_ string, st quota.Status, _ time.Time, _ int) {
				waitCalls++
				if st.ResetAt == nil || !st.ResetAt.Equal(resetAt) {
					t.Errorf("inline recovery OnWait ResetAt = %v, want %s", st.ResetAt, resetAt.Format(time.RFC3339))
				}
			}),
			WithQuotaWaitSleep(func(sctx context.Context, d time.Duration) error {
				if err := sctx.Err(); err != nil {
					return err
				}
				fc.Advance(d)
				return nil
			}),
			WithDriverFactory("stub_midturn_inline", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
				driverSpawns.Add(1)
				return &quotaWaitStubDriver{
					onClose: func() { driverCloses.Add(1) },
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						if promptCalls.Add(1) == 1 {
							return SessionPromptResult{
								StopReason: "end_turn",
								Text:       `{"error":{"type":"resource_exhausted","message":"quota exceeded"}}`,
							}, nil
						}
						return SessionPromptResult{
							StopReason: "end_turn",
							Text:       "recovered after inline resource_exhausted",
						}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "stub-eng",
			EngineSpec:   config.EngineSpec{Kind: "stub_midturn_inline", QuotaBucket: "cloud"},
			ModelID:      "m1",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "trigger inline quota error",
		})
		if err != nil {
			t.Fatalf("RunTurn err = %v, want nil", err)
		}
		if res.AssistantText != "recovered after inline resource_exhausted" || res.Retries != 1 {
			t.Fatalf("RunTurn = (text=%q, retries=%d), want (recovered after inline resource_exhausted, 1)", res.AssistantText, res.Retries)
		}
		if waitCalls != 1 || driverSpawns.Load() != 2 || driverCloses.Load() != 1 {
			t.Fatalf("waitCalls=%d spawns=%d closes=%d, want (1, 2, 1)", waitCalls, driverSpawns.Load(), driverCloses.Load())
		}
	})

	t.Run("isRuntimeQuotaOr429Err_matching", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			text string
			want bool
		}{
			{"err_429", errors.New("HTTP 429 Too Many Requests"), "", true},
			{"err_resource_exhausted", errors.New("RESOURCE_EXHAUSTED"), "", true},
			{"err_rate_limit_error", errors.New("upstream Rate_Limit_Error"), "", true},
			{"err_quota_exceeded", errors.New("Quota Exceeded for project"), "", true},
			{"err_quota_exhausted", errors.New("quota_exhausted"), "", true},
			{"resp_text_429", errors.New("inline"), "status 429", true},
			{"resp_text_resource_exhausted", nil, `{"type":"RESOURCE_EXHAUSTED"}`, true},
			{"normal_error", errors.New("500 internal server error"), "failed", false},
			{"nil_and_empty", nil, "", false},
		}
		for _, tc := range cases {
			if got := isRuntimeQuotaOr429Err(tc.err, tc.text); got != tc.want {
				t.Errorf("%s: isRuntimeQuotaOr429Err(%v, %q) = %v, want %v", tc.name, tc.err, tc.text, got, tc.want)
			}
		}
	})
}

func TestPruneHistoryStage1IdempotentThreePasses(t *testing.T) {
	ctx := context.Background()

	buildTurns := func() ([]TurnRecord, []string, []string) {
		turns := make([]TurnRecord, 0, 8)
		raws := make([]string, 8)
		shas := make([]string, 8)
		for k := 1; k <= 8; k++ {
			lines := make([]string, 0, 60)
			for i := 1; i <= 60; i++ {
				lines = append(lines, fmt.Sprintf("turn-%d-line-%02d payload", k, i))
			}
			raw := strings.Join(lines, "\n") + "\n"
			sum := sha256.Sum256([]byte(raw))
			raws[k-1] = raw
			shas[k-1] = hex.EncodeToString(sum[:])
			turns = append(turns, TurnRecord{
				TurnSeq:     k,
				UserPrompt:  fmt.Sprintf("prompt-%d", k),
				Assistant:   fmt.Sprintf("assistant-%d", k),
				ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw}},
			})
		}
		return turns, raws, shas
	}

	cloneResetPruned := func(in []TurnRecord) []TurnRecord {
		out := make([]TurnRecord, len(in))
		for i, tr := range in {
			cp := TurnRecord{
				TurnSeq:     tr.TurnSeq,
				UserPrompt:  tr.UserPrompt,
				Assistant:   tr.Assistant,
				ToolOutputs: make([]ToolOutput, len(tr.ToolOutputs)),
			}
			for j, to := range tr.ToolOutputs {
				to.Pruned = false
				cp.ToolOutputs[j] = to
			}
			out[i] = cp
		}
		return out
	}

	assertPrunedSnapshot := func(t *testing.T, label string, got []TurnRecord, raws, shas []string, store *db.Store, bs *blobs.Store) {
		t.Helper()
		if len(got) != 8 {
			t.Fatalf("%s: len(got) = %d, want 8", label, len(got))
		}
		for k := 1; k <= 5; k++ {
			to := got[k-1].ToolOutputs[0]
			if !to.Pruned {
				t.Fatalf("%s: turn %d Pruned = false, want true", label, k)
			}
			if to.CASSHA256 != shas[k-1] {
				t.Fatalf("%s: turn %d CASSHA256 = %q, want %q", label, k, to.CASSHA256, shas[k-1])
			}
			head := make([]string, 0, 10)
			for i := 1; i <= 10; i++ {
				head = append(head, fmt.Sprintf("turn-%d-line-%02d payload", k, i))
			}
			tail := make([]string, 0, 10)
			for i := 51; i <= 60; i++ {
				tail = append(tail, fmt.Sprintf("turn-%d-line-%02d payload", k, i))
			}
			wantContent := fmt.Sprintf(
				"[Pruned Turn %d: 60 lines, cas:sha256:%s; head/tail 10 lines]\n%s\n...\n%s",
				k, shas[k-1], strings.Join(head, "\n"), strings.Join(tail, "\n"),
			)
			if to.Content != wantContent {
				t.Fatalf("%s: turn %d Content mismatch:\ngot:\n%s\nwant:\n%s", label, k, to.Content, wantContent)
			}
			var relPath, compression string
			if err := store.Reader().QueryRowContext(ctx,
				`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`, to.CASSHA256,
			).Scan(&relPath, &compression); err != nil {
				t.Fatalf("%s: turn %d lookup attachment %s: %v", label, k, to.CASSHA256, err)
			}
			blobBytes, berr := bs.Get(relPath, compression)
			if berr != nil {
				t.Fatalf("%s: turn %d bs.Get(%s): %v", label, k, relPath, berr)
			}
			if string(blobBytes) != raws[k-1] {
				t.Fatalf("%s: turn %d CAS blob content mismatch", label, k)
			}
		}
		for k := 6; k <= 8; k++ {
			to := got[k-1].ToolOutputs[0]
			if to.Pruned {
				t.Fatalf("%s: turn %d Pruned = true, want false", label, k)
			}
			if to.CASSHA256 != "" {
				t.Fatalf("%s: turn %d CASSHA256 = %q, want empty", label, k, to.CASSHA256)
			}
			if to.Content != raws[k-1] {
				t.Fatalf("%s: turn %d verbatim content modified", label, k)
			}
		}
	}

	assertAttachmentCount := func(t *testing.T, label string, store *db.Store, want int) {
		t.Helper()
		var got int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments;`).Scan(&got); err != nil {
			t.Fatalf("%s: count attachments: %v", label, err)
		}
		if got != want {
			t.Fatalf("%s: attachments count = %d, want %d", label, got, want)
		}
	}

	for _, tc := range []struct {
		name        string
		resetPruned bool
	}{
		{name: "preserving_pruned_flag", resetPruned: false},
		{name: "resetting_pruned_false_deserialized", resetPruned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, _, _ := newIsolatedEnv(t)
			fc := config.NewFakeClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
			store, bs := openACPStore(t, base, fc)
			turns, raws, shas := buildTurns()

			p1, err := PruneHistoryStage1(ctx, turns, 9, 3, bs, store, fc.Now().Unix())
			if err != nil {
				t.Fatalf("pass 1 PruneHistoryStage1: %v", err)
			}
			assertPrunedSnapshot(t, "pass1", p1, raws, shas, store, bs)
			assertAttachmentCount(t, "pass1", store, 5)

			in2 := p1
			if tc.resetPruned {
				in2 = cloneResetPruned(p1)
			}
			fc.Advance(10 * time.Second)
			p2, err := PruneHistoryStage1(ctx, in2, 9, 3, bs, store, fc.Now().Unix())
			if err != nil {
				t.Fatalf("pass 2 PruneHistoryStage1: %v", err)
			}
			assertPrunedSnapshot(t, "pass2", p2, raws, shas, store, bs)
			assertAttachmentCount(t, "pass2", store, 5)

			in3 := p2
			if tc.resetPruned {
				in3 = cloneResetPruned(p2)
			}
			fc.Advance(10 * time.Second)
			p3, err := PruneHistoryStage1(ctx, in3, 9, 3, bs, store, fc.Now().Unix())
			if err != nil {
				t.Fatalf("pass 3 PruneHistoryStage1: %v", err)
			}
			assertPrunedSnapshot(t, "pass3", p3, raws, shas, store, bs)
			assertAttachmentCount(t, "pass3", store, 5)

			if !reflect.DeepEqual(p1, p2) {
				t.Fatalf("pass 2 differed from pass 1:\np1=%+v\np2=%+v", p1, p2)
			}
			if !reflect.DeepEqual(p2, p3) {
				t.Fatalf("pass 3 differed from pass 2:\np2=%+v\np3=%+v", p2, p3)
			}
		})
	}
}

func TestUnattendedAutonomousDecisionsUpsertWithoutPreexistingCheckpoint(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	ctx := context.Background()

	sid := "s-unattended-upsert-1"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	var preCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM checkpoints WHERE session_id = ?;`, sid).Scan(&preCount); err != nil {
		t.Fatalf("count checkpoints before RunTurn: %v", err)
	}
	if preCount != 0 {
		t.Fatalf("preexisting checkpoint count = %d, want 0", preCount)
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:      sid,
		EngineID:       "fake-acp",
		EngineSpec:     config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
		ModelID:        "m1",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		StaticPrefix:   "STATIC-UNATTENDED",
		Mode:           "act",
		UnattendedMode: true,
		RuntimeDir:     runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	const userPrompt = "[FAKE:AUTONOMOUS_DECISION]"
	res, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: userPrompt,
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(res.AutonomousDecisions) != 1 || res.AutonomousDecisions[0].Topic != "logging" {
		t.Fatalf("AutonomousDecisions = %+v, want 1 logging decision", res.AutonomousDecisions)
	}
	wantBytes, err := json.Marshal(res.AutonomousDecisions)
	if err != nil {
		t.Fatalf("marshal expected decisions: %v", err)
	}
	wantDecJSON := string(wantBytes)

	var gotPrompt, gotDecJSON string
	var gotCreatedAt int64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT user_prompt_raw, autonomous_decisions_json, created_at FROM checkpoints WHERE session_id = ? AND turn_seq = 1;`,
		sid,
	).Scan(&gotPrompt, &gotDecJSON, &gotCreatedAt); err != nil {
		t.Fatalf("query upserted checkpoint after RunTurn: %v", err)
	}
	if gotPrompt != userPrompt || gotDecJSON != wantDecJSON || gotCreatedAt != fc.Now().Unix() {
		t.Fatalf("checkpoint after RunTurn = (prompt=%q, dec=%q, created=%d), want (%q, %q, %d)",
			gotPrompt, gotDecJSON, gotCreatedAt, userPrompt, wantDecJSON, fc.Now().Unix())
	}

	// Subsequent UpsertCheckpoint with empty AutonomousDecisionsJSON must preserve autonomous_decisions_json.
	pre1, post1 := "tree-pre-1", "tree-post-1"
	fc.Advance(10 * time.Second)
	if err := store.UpsertCheckpoint(ctx, db.CheckpointRecord{
		SessionID:          sid,
		TurnSeq:            1,
		UserPromptRaw:      userPrompt,
		PreTreeSHA:         &pre1,
		PostTreeSHA:        &post1,
		ChangedFilesText:   "internal/acp/turn.go",
		VerificationStatus: "passed",
		CreatedAt:          fc.Now().Unix(),
	}); err != nil {
		t.Fatalf("store.UpsertCheckpoint: %v", err)
	}
	var gotPost, gotChanged, gotStatus string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT post_tree_sha, changed_files_text, verification_status, autonomous_decisions_json FROM checkpoints WHERE session_id = ? AND turn_seq = 1;`,
		sid,
	).Scan(&gotPost, &gotChanged, &gotStatus, &gotDecJSON); err != nil {
		t.Fatalf("query checkpoint after UpsertCheckpoint: %v", err)
	}
	if gotPost != post1 || gotChanged != "internal/acp/turn.go" || gotStatus != "passed" || gotDecJSON != wantDecJSON {
		t.Fatalf("after UpsertCheckpoint = (post=%q, changed=%q, status=%q, dec=%q), want (%q, %q, %q, %q)",
			gotPost, gotChanged, gotStatus, gotDecJSON, post1, "internal/acp/turn.go", "passed", wantDecJSON)
	}

	// Subsequent UpsertTurnCheckpoint with "[]" AutonomousDecisionsJSON must also preserve autonomous_decisions_json.
	pre2, post2 := "tree-pre-2", "tree-post-2"
	fc.Advance(10 * time.Second)
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:               sid,
		TurnSeq:                 1,
		UserPromptRaw:           userPrompt,
		PreTreeSHA:              &pre2,
		PostTreeSHA:             &post2,
		ChangedFilesText:        "internal/acp/pool.go",
		VerificationStatus:      "passed",
		AutonomousDecisionsJSON: "[]",
		CreatedAt:               fc.Now().Unix(),
	}); err != nil {
		t.Fatalf("store.UpsertTurnCheckpoint: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT post_tree_sha, changed_files_text, verification_status, autonomous_decisions_json FROM checkpoints WHERE session_id = ? AND turn_seq = 1;`,
		sid,
	).Scan(&gotPost, &gotChanged, &gotStatus, &gotDecJSON); err != nil {
		t.Fatalf("query checkpoint after UpsertTurnCheckpoint: %v", err)
	}
	if gotPost != post2 || gotChanged != "internal/acp/pool.go" || gotStatus != "passed" || gotDecJSON != wantDecJSON {
		t.Fatalf("after UpsertTurnCheckpoint = (post=%q, changed=%q, status=%q, dec=%q), want (%q, %q, %q, %q)",
			gotPost, gotChanged, gotStatus, gotDecJSON, post2, "internal/acp/pool.go", "passed", wantDecJSON)
	}
}

func TestWarningEventsUsePublishEphemeralWithoutEvictingSlowSubscriber(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC))
	steerDir := filepath.Join(runtimeDir, "steer")
	if err := os.MkdirAll(steerDir, 0o700); err != nil {
		t.Fatalf("mkdir steerDir: %v", err)
	}

	bus := notify.NewEventBus(64)
	healthy := bus.Subscribe(64)
	defer healthy.Close()
	// Buffer capacity 8 => 75% threshold is (8*3)/4 = 6.
	slow := bus.Subscribe(8)
	defer slow.Close()

	// Pre-fill slow subscriber to exact 75% occupancy (6/8) and drain healthy.
	for i := 1; i <= 6; i++ {
		bus.Publish(notify.Event{
			Seq:       int64(i),
			SessionID: "s-prefill",
			Kind:      "status",
			Summary:   fmt.Sprintf("prefill-%d", i),
			CreatedAt: fc.Now().Unix(),
		})
		<-healthy.C()
	}
	if len(slow.C()) != 6 || slow.Evicted() || bus.EvictedCount() != 0 {
		t.Fatalf("prefill state = (slowLen=%d, evicted=%v, evictedCount=%d), want (6, false, 0)",
			len(slow.C()), slow.Evicted(), bus.EvictedCount())
	}

	mgr := NewWorkerManager(
		WithEventBus(bus),
		WithClock(fc),
		WithDriverFactory("stub_drain_warn", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return &toolOutcomeStubDriver{
				onUpdate: cfg.Callbacks.OnUpdate,
				promptFn: func(_ context.Context, providerSID string, _ func(UpdateEvent)) (SessionPromptResult, error) {
					qPath := filepath.Join(steerDir, SanitizeSessionID(providerSID)+".queue")
					if werr := os.WriteFile(qPath, []byte("{malformed-json\n"), 0o600); werr != nil {
						return SessionPromptResult{}, werr
					}
					return SessionPromptResult{StopReason: "end_turn", Text: "done"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	// 1. cleanupDetached warning (internal/acp/pool.go): non-empty directory at .queue triggers os.Remove failure.
	detachedQueueDir := filepath.Join(steerDir, SanitizeSessionID("acp-detached-warn")+".queue")
	if err := os.MkdirAll(detachedQueueDir, 0o700); err != nil {
		t.Fatalf("mkdir detachedQueueDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(detachedQueueDir, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	mgr.cleanupDetached(ctx, []detachedSession{{
		runtimeDir:   runtimeDir,
		steerDir:     steerDir,
		sessionID:    "s-warn-detached",
		acpSessionID: "acp-detached-warn",
	}})

	select {
	case ev := <-healthy.C():
		if ev.Seq != 0 || ev.Kind != "warning" || ev.SessionID != "s-warn-detached" || !strings.Contains(ev.Summary, "remove steer queue") {
			t.Fatalf("healthy cleanupDetached warning = %+v, want Seq=0 Kind=warning SessionID=s-warn-detached", ev)
		}
	default:
		t.Fatalf("healthy subscriber did not receive cleanupDetached warning")
	}
	if slow.Evicted() || bus.EvictedCount() != 0 || bus.SubscriberCount() != 2 || len(slow.C()) != 6 {
		t.Fatalf("after cleanupDetached warning: evicted=%v evictedCount=%d subs=%d slowLen=%d, want (false, 0, 2, 6)",
			slow.Evicted(), bus.EvictedCount(), bus.SubscriberCount(), len(slow.C()))
	}

	// 2. DrainSteerQueue warning during RunTurn (internal/acp/turn.go): malformed steer queue JSON triggers warning.
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-warn-drain",
		EngineID:     "eng-drain",
		EngineSpec:   config.EngineSpec{Kind: "stub_drain_warn", SupportsMidTurnSteer: true},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		SteerDir:     steerDir,
	}); err != nil {
		t.Fatalf("RegisterSession s-warn-drain: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  "s-warn-drain",
		TurnSeq:    1,
		UserPrompt: "trigger drain warning",
	}); err != nil {
		t.Fatalf("RunTurn s-warn-drain: %v", err)
	}

	sawDrainWarn := false
	for drainLoop := true; drainLoop; {
		select {
		case ev := <-healthy.C():
			if ev.Kind == "warning" && ev.SessionID == "s-warn-drain" && ev.Seq == 0 && strings.Contains(ev.Summary, "decode steer line") {
				sawDrainWarn = true
			}
		default:
			drainLoop = false
		}
	}
	if !sawDrainWarn {
		t.Fatalf("healthy subscriber did not receive DrainSteerQueue warning event")
	}
	if slow.Evicted() || bus.EvictedCount() != 0 || bus.SubscriberCount() != 2 || len(slow.C()) != 6 {
		t.Fatalf("after DrainSteerQueue warning: evicted=%v evictedCount=%d subs=%d slowLen=%d, want (false, 0, 2, 6)",
			slow.Evicted(), bus.EvictedCount(), bus.SubscriberCount(), len(slow.C()))
	}

	// 3. Persisted event still lands in slow subscriber's remaining capacity (6 -> 7) without eviction.
	bus.Publish(notify.Event{
		Seq:       100,
		SessionID: "s-warn-drain",
		Kind:      "assistant_message",
		Summary:   "persisted-after-warnings",
		CreatedAt: fc.Now().Unix(),
	})
	if slow.Evicted() || bus.EvictedCount() != 0 || len(slow.C()) != 7 {
		t.Fatalf("after persisted Publish: evicted=%v evictedCount=%d slowLen=%d, want (false, 0, 7)",
			slow.Evicted(), bus.EvictedCount(), len(slow.C()))
	}
}

func extractAddDirsFromCapture(t *testing.T, capFile string) [][]string {
	t.Helper()
	var spawns [][]string
	for _, entry := range readCaptureEntries(t, capFile) {
		var kind string
		if err := json.Unmarshal(entry["kind"], &kind); err != nil {
			t.Fatalf("unmarshal capture kind: %v", err)
		}
		if kind != "process_start" {
			continue
		}
		var argv []string
		if err := json.Unmarshal(entry["args"], &argv); err != nil {
			t.Fatalf("unmarshal capture args: %v", err)
		}
		var dirs []string
		for i := 0; i < len(argv)-1; i++ {
			if argv[i] == "--add-dir" {
				dirs = append(dirs, argv[i+1])
				i++
			}
		}
		spawns = append(spawns, dirs)
	}
	return spawns
}

func TestSessionSkillsAddDirRespawnAndSkillReadHits(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	// 1. When <runtimeDir>/add-dirs/<safeSID>/.agents/skills does NOT exist, --add-dir is NOT appended for skills.
	sidNoSkills := "s-skills-absent"
	seedSessionRow(t, store, sidNoSkills, worktree, time.Now().Unix())
	addDirAbsent, mountAbsent := SessionSkillsAddDir(runtimeDir, sidNoSkills)
	wantAddDirAbsent := filepath.Join(runtimeDir, "add-dirs", SanitizeSessionID(sidNoSkills))
	if addDirAbsent != wantAddDirAbsent || mountAbsent != filepath.Join(wantAddDirAbsent, ".agents", "skills") {
		t.Fatalf("SessionSkillsAddDir = (%q, %q), want (%q, %q)", addDirAbsent, mountAbsent, wantAddDirAbsent, filepath.Join(wantAddDirAbsent, ".agents", "skills"))
	}

	capAbsent := filepath.Join(base, "cap-skills-absent.jsonl")
	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sidNoSkills,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command:                fakeACPBinPath,
			SupportsPreToolUseHook: true,
			Env:                    map[string]string{"ACE_FAKE_CAPTURE_FILE": capAbsent},
		},
		ModelID:        "fake-model",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		RuntimeDir:     runtimeDir,
		Mode:           "act",
	}); err != nil {
		t.Fatalf("RegisterSession sidNoSkills: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidNoSkills, TurnSeq: 1, UserPrompt: "no skills dir"}); err != nil {
		t.Fatalf("RunTurn sidNoSkills: %v", err)
	}
	absentSpawns := extractAddDirsFromCapture(t, capAbsent)
	if len(absentSpawns) != 1 || len(absentSpawns[0]) != 1 ||
		!strings.HasPrefix(absentSpawns[0][0], filepath.Join(runtimeDir, "drivers")+string(filepath.Separator)) ||
		absentSpawns[0][0] == addDirAbsent {
		t.Fatalf("absent skills spawns --add-dir = %v, want 1 spawn with only driver hook add-dir", absentSpawns)
	}

	sidPlain := "s-skills-absent-nohooks"
	seedSessionRow(t, store, sidPlain, worktree, time.Now().Unix())
	capPlain := filepath.Join(base, "cap-skills-plain.jsonl")
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sidPlain,
		EngineID:     "fake-acp",
		EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, Env: map[string]string{"ACE_FAKE_CAPTURE_FILE": capPlain}},
		ModelID:      "fake-model",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Mode:         "act",
	}); err != nil {
		t.Fatalf("RegisterSession sidPlain: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sidPlain, TurnSeq: 1, UserPrompt: "plain"}); err != nil {
		t.Fatalf("RunTurn sidPlain: %v", err)
	}
	if plainSpawns := extractAddDirsFromCapture(t, capPlain); len(plainSpawns) != 1 || len(plainSpawns[0]) != 0 {
		t.Fatalf("plain spawns --add-dir = %v, want 1 spawn with 0 --add-dir flags", plainSpawns)
	}

	// 2. When <runtimeDir>/add-dirs/<safeSID>/.agents/skills exists, --add-dir IS appended and survives driver respawn.
	type skillHit struct{ sessionID, projectID, slug string }
	var hitMu sync.Mutex
	var hits []skillHit
	mgrHits := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithSkillHitHook(func(_ context.Context, sessionID, projectID, skillSlug string) {
			hitMu.Lock()
			hits = append(hits, skillHit{sessionID: sessionID, projectID: projectID, slug: skillSlug})
			hitMu.Unlock()
		}),
	)
	defer mgrHits.Shutdown(ctx)

	sid := "s-skills-live/sub:1"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	addDir, skillsMountDir := SessionSkillsAddDir(runtimeDir, sid)
	skillMD := filepath.Join(skillsMountDir, "go-verify", "SKILL.md")
	refMD := filepath.Join(skillsMountDir, "go-verify", "references", "checklist.md")
	otherTxt := filepath.Join(skillsMountDir, "go-verify", "notes.txt")
	scriptSh := filepath.Join(skillsMountDir, "scripts", "run.sh")
	for _, p := range []string{skillMD, refMD, otherTxt, scriptSh} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte("content\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	projID := "proj-skills"
	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false
	capLive := filepath.Join(base, "cap-skills-live.jsonl")
	if err := mgrHits.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command:                fakeACPBinPath,
			SupportsPreToolUseHook: true,
			Env:                    map[string]string{"ACE_FAKE_CAPTURE_FILE": capLive},
		},
		ModelID:        "fake-model",
		RoleID:         config.RoleImplementer,
		Profile:        prof,
		WorktreePath:   worktree,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		RuntimeDir:     runtimeDir,
		Mode:           "act",
		PolicyContext:  policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act", PrimaryProjectID: &projID, SkillsMountDir: skillsMountDir},
	}); err != nil {
		t.Fatalf("RegisterSession sid: %v", err)
	}

	if _, err := mgrHits.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "first spawn"}); err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	pid1 := mgrHits.WorkerPID(sid)
	if err := mgrHits.StopSession(ctx, sid); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	if _, err := os.Stat(skillMD); err != nil {
		t.Fatalf("skill file %s missing after StopSession: %v", skillMD, err)
	}
	if _, err := mgrHits.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "respawned driver"}); err != nil {
		t.Fatalf("Turn 2 respawn: %v", err)
	}
	if pid2 := mgrHits.WorkerPID(sid); pid2 <= 0 || pid2 == pid1 {
		t.Fatalf("expected respawned driver pid != %d, got %d", pid1, pid2)
	}

	liveSpawns := extractAddDirsFromCapture(t, capLive)
	if len(liveSpawns) != 2 || liveSpawns[0][0] == liveSpawns[1][0] {
		t.Fatalf("expected 2 spawns with distinct driver dirs, got %v", liveSpawns)
	}
	for i, dirs := range liveSpawns {
		if len(dirs) != 2 || !strings.HasPrefix(dirs[0], filepath.Join(runtimeDir, "drivers")+string(filepath.Separator)) || dirs[1] != addDir {
			t.Fatalf("spawn %d --add-dir = %v, want [driverDir, %q]", i, dirs, addDir)
		}
	}

	// 3. RecordSkillReadHit & PreToolUse skill-hit callback fire for SKILL.md and references/*.md.
	mgrHits.RecordSkillReadHit(ctx, sid, skillMD)
	mgrHits.RecordSkillReadHit(ctx, sid, refMD)
	mgrHits.RecordSkillReadHit(ctx, sid, filepath.Join(worktree, "README.md"))
	mgrHits.RecordSkillReadHit(ctx, sid, scriptSh)

	pol, ok := mgrHits.PreToolUsePolicyLookup(sid)
	if !ok || pol.SkillsMountDir != skillsMountDir || pol.OnSkillRead == nil {
		t.Fatalf("PreToolUsePolicyLookup = (ok=%v, mount=%q, onSkillRead=%v)", ok, pol.SkillsMountDir, pol.OnSkillRead != nil)
	}
	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %v: %v", v, err)
		}
		return b
	}
	for _, tc := range []struct {
		name string
		req  PreToolUseRequest
	}{
		{"native_skill_md", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": skillMD})}},
		{"native_ref_md", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": refMD})}},
		{"mcp_ace_read_skill", PreToolUseRequest{Tool: "ace_read", Input: mustJSON(map[string]string{"path": skillMD})}},
		{"mcp_wrapper_ref", PreToolUseRequest{Tool: "call_mcp_tool", Input: mustJSON(map[string]any{"ServerName": "ace", "ToolName": "ace_read", "Arguments": map[string]string{"path": refMD}})}},
		{"non_strict_other_txt", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": otherTxt})}},
		{"scripts_dir_ignored", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": scriptSh})}},
		{"worktree_readme_ignored", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": filepath.Join(worktree, "README.md")})}},
	} {
		if dec := EvaluatePreToolUseRequestWithPolicy(tc.req, pol); dec.Decision != "allow" {
			t.Fatalf("%s: EvaluatePreToolUseRequestWithPolicy = %+v, want allow", tc.name, dec)
		}
	}

	hitMu.Lock()
	gotHits := append([]skillHit(nil), hits...)
	hitMu.Unlock()
	if len(gotHits) != 6 {
		t.Fatalf("skill hits = %d (%+v), want 6", len(gotHits), gotHits)
	}
	for i, h := range gotHits {
		if h.sessionID != sid || h.projectID != projID || h.slug != "go-verify" {
			t.Fatalf("hit[%d] = %+v, want (%q, %q, %q)", i, h, sid, projID, "go-verify")
		}
	}
}

func TestEffortClampingSuffixStrippingAndBaselineRestore(t *testing.T) {
	t.Run("clampEffortToSession_and_max_suffix_stripping", func(t *testing.T) {
		for _, tc := range []struct {
			in, want string
		}{
			{"engine-model-max", "engine-model"},
			{"engine-model-xhigh", "engine-model"},
			{"engine-model-high", "engine-model"},
			{"engine-model-medium", "engine-model"},
			{"engine-model-low", "engine-model"},
			{"engine-model", "engine-model"},
		} {
			if got := stripModelEffortSuffix(tc.in); got != tc.want {
				t.Fatalf("stripModelEffortSuffix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
		for _, tc := range []struct {
			in, want string
		}{
			{"low", "medium"},
			{"medium", "high"},
			{"high", "xhigh"},
			{"xhigh", "max"},
			{"max", "max"},
			{"", "high"},
		} {
			if got := EscalateEffortLevel(tc.in); got != tc.want {
				t.Fatalf("EscalateEffortLevel(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}

		limitedOpts := []SessionConfigOption{{
			ID:           "thought_level",
			Category:     "thought_level",
			CurrentValue: "medium",
			Options: []SessionConfigOptionValue{
				{Value: "low"},
				{Value: "medium"},
				{Value: "high"},
			},
		}}
		for _, tc := range []struct {
			target string
			want   string
			wantOK bool
		}{
			{"xhigh", "high", true},
			{"max", "high", true},
			{"high", "high", true},
			{"medium", "medium", true},
			{"low", "low", true},
			{"unlisted", "", false},
			{"", "", false},
		} {
			got, ok := clampEffortToSession(tc.target, limitedOpts, nil, "")
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("clampEffortToSession(opts, %q) = (%q, %v), want (%q, %v)", tc.target, got, ok, tc.want, tc.wantOK)
			}
		}

		models := &SessionModelsState{
			CurrentModelID: "alpha-model-max",
			AvailableModels: []SessionModelInfo{
				{ModelID: "alpha-model-low"},
				{ModelID: "alpha-model-medium"},
				{ModelID: "alpha-model-high"},
			},
		}
		for _, tc := range []struct {
			target string
			want   string
			wantOK bool
		}{
			{"xhigh", "high", true},
			{"max", "high", true},
			{"medium", "medium", true},
			{"low", "low", true},
			{"unlisted", "", false},
		} {
			got, ok := clampEffortToSession(tc.target, nil, models, "alpha-model-max")
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("clampEffortToSession(models, %q) = (%q, %v), want (%q, %v)", tc.target, got, ok, tc.want, tc.wantOK)
			}
		}

		highOnly := &SessionModelsState{
			CurrentModelID:  "alpha-model-high",
			AvailableModels: []SessionModelInfo{{ModelID: "alpha-model-high"}},
		}
		if got, ok := clampEffortToSession("low", nil, highOnly, ""); ok || got != "" {
			t.Fatalf("clampEffortToSession(highOnly, low) = (%q, %v), want (\"\", false)", got, ok)
		}
	})

	t.Run("live_stdio_clamp_and_baseline_restore", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, config.RealClock{})
		ctx := context.Background()

		sid := "s-effort-clamp-restore"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		capFile := filepath.Join(base, "cap-effort-clamp.jsonl")

		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
		defer mgr.Shutdown(ctx)

		// SessionConfig.Effort == "" while fake engine advertises only ["low","medium","high"] with initial "medium".
		if err := mgr.RegisterSession(SessionConfig{
			SessionID: sid,
			EngineID:  "fake-acp",
			EngineSpec: config.EngineSpec{
				Command:                    fakeACPBinPath,
				SupportsSystemPromptAppend: true,
				Env: map[string]string{
					"ACE_FAKE_CAPTURE_FILE":    capFile,
					"ACE_FAKE_THOUGHT_LEVELS":  "low,medium,high",
					"ACE_FAKE_THOUGHT_CURRENT": "medium",
				},
			},
			ModelID:      "fake-model",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Mode:         "act",
			Effort:       "",
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		parseConfigCalls := func() []SessionSetConfigOptionParams {
			var calls []SessionSetConfigOptionParams
			for _, entry := range readCaptureEntries(t, capFile) {
				var kind string
				if err := json.Unmarshal(entry["kind"], &kind); err != nil || kind != "wire_in" {
					continue
				}
				var wm WireMessage
				if err := json.Unmarshal(entry["msg"], &wm); err != nil {
					t.Fatalf("unmarshal wire_in: %v", err)
				}
				if wm.Method != "session/set_config_option" {
					continue
				}
				var p SessionSetConfigOptionParams
				if err := json.Unmarshal(wm.Params, &p); err != nil {
					t.Fatalf("unmarshal set_config_option: %v", err)
				}
				calls = append(calls, p)
			}
			return calls
		}

		// Turn 1: EffortOverride="xhigh" must clamp to advertised "high" and capture baseline "medium".
		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:      sid,
			TurnSeq:        1,
			UserPrompt:     "turn 1 escalated",
			EffortOverride: "xhigh",
		}); err != nil {
			t.Fatalf("Turn 1 (EffortOverride=xhigh) failed: %v", err)
		}
		pid1 := mgr.WorkerPID(sid)
		if gotBase := mgr.SessionBaselineEffort(sid); gotBase != "medium" {
			t.Fatalf("SessionBaselineEffort after Turn 1 = %q, want \"medium\"", gotBase)
		}
		if gotCur := mgr.CurrentSessionEffort(sid); gotCur != "high" {
			t.Fatalf("CurrentSessionEffort after Turn 1 = %q, want \"high\"", gotCur)
		}
		calls1 := parseConfigCalls()
		if len(calls1) != 1 || calls1[0].ConfigID != "thought_level" || calls1[0].Value != "high" {
			t.Fatalf("Turn 1 set_config_option calls = %+v, want [thought_level->high]", calls1)
		}

		// Turn 2: empty EffortOverride must lazily restore baseline "medium" on the live warm driver.
		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:      sid,
			TurnSeq:        2,
			UserPrompt:     "turn 2 restore baseline",
			EffortOverride: "",
		}); err != nil {
			t.Fatalf("Turn 2 (empty EffortOverride) failed: %v", err)
		}
		if gotPID := mgr.WorkerPID(sid); gotPID != pid1 || mgr.SessionNewCount() != 1 {
			t.Fatalf("Turn 2 respawned driver: pid=%d (want %d), newCount=%d", gotPID, pid1, mgr.SessionNewCount())
		}
		if gotCur := mgr.CurrentSessionEffort(sid); gotCur != "medium" {
			t.Fatalf("CurrentSessionEffort after Turn 2 = %q, want \"medium\"", gotCur)
		}
		calls2 := parseConfigCalls()
		if len(calls2) != 2 || calls2[1].ConfigID != "thought_level" || calls2[1].Value != "medium" {
			t.Fatalf("Turn 2 set_config_option calls = %+v, want 2nd call thought_level->medium", calls2)
		}

		// Turn 3: already at baseline "medium" -> 0 extra RPCs.
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 3, UserPrompt: "turn 3 steady"}); err != nil {
			t.Fatalf("Turn 3 failed: %v", err)
		}
		if calls3 := parseConfigCalls(); len(calls3) != 2 {
			t.Fatalf("Turn 3 issued extra set_config_option RPC: %+v", calls3)
		}

		// Turn 4: EffortOverride="max" also clamps cleanly to advertised "high", never emitting unadvertised values.
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 4, UserPrompt: "turn 4 max", EffortOverride: "max"}); err != nil {
			t.Fatalf("Turn 4 (EffortOverride=max) failed: %v", err)
		}
		calls4 := parseConfigCalls()
		if len(calls4) != 3 || calls4[2].Value != "high" {
			t.Fatalf("Turn 4 set_config_option calls = %+v, want 3rd call thought_level->high", calls4)
		}
		for _, c := range calls4 {
			if c.Value == "xhigh" || c.Value == "max" {
				t.Fatalf("unadvertised effort %q was sent over wire: %+v", c.Value, calls4)
			}
		}
	})
}

func TestDisableAllToolsOmitsMCPServersAndDeniesPreToolUse(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()

	sid := "s-disable-all-tools"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	// Stage a skill file under the session's skills dir to verify DisableAllTools also suppresses skills add-dir and OnSkillRead.
	addDir, skillsMountDir := SessionSkillsAddDir(runtimeDir, sid)
	skillMD := filepath.Join(skillsMountDir, "demo-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillMD), 0o700); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(skillMD, []byte("# demo\n"), 0o600); err != nil {
		t.Fatalf("write skill file: %v", err)
	}

	var skillHits atomic.Int32
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}

	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithToolLister(mcpSrv.ListTools),
		WithSkillHitHook(func(_ context.Context, _, _, _ string) {
			skillHits.Add(1)
		}),
	)
	defer mgr.Shutdown(ctx)

	sockPath := filepath.Join(runtimeDir, "disable-tools.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	httpSrv := &http.Server{Handler: mux}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- httpSrv.Serve(ln)
	}()
	t.Cleanup(func() {
		if cerr := httpSrv.Close(); cerr != nil && !errors.Is(cerr, http.ErrServerClosed) {
			t.Errorf("close httpSrv: %v", cerr)
		}
		if serr := <-serveDone; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("httpSrv.Serve: %v", serr)
		}
		if lerr := ln.Close(); lerr != nil && !errors.Is(lerr, net.ErrClosed) {
			t.Errorf("close listener: %v", lerr)
		}
	})

	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false
	capFile := filepath.Join(base, "cap-disable-all.jsonl")
	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID: sid,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command:                    fakeACPBinPath,
			SupportsSystemPromptAppend: true,
			SupportsPreToolUseHook:     true,
			Env:                        map[string]string{"ACE_FAKE_CAPTURE_FILE": capFile},
		},
		ModelID:      "fake-model",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		ExtraMCPServers: []MCPServerSpec{
			{Name: "alpha", Command: "/bin/alpha"},
		},
		HookBinary:      fakeACPBinPath,
		HookArgsPrefix:  []string{"--run-hook"},
		IPCSock:         sockPath,
		IPCToken:        token,
		RuntimeDir:      runtimeDir,
		Mode:            "act",
		DisableAllTools: true,
		PolicyContext:   policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"},
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "isolated critic turn"}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}

	// Verify session/new passed ZERO MCP servers and did NOT append skillsAddDir.
	sawSessionNew := false
	for _, entry := range readCaptureEntries(t, capFile) {
		var kind string
		if err := json.Unmarshal(entry["kind"], &kind); err != nil {
			t.Fatalf("unmarshal kind: %v", err)
		}
		if kind != "wire_in" {
			continue
		}
		var wm WireMessage
		if err := json.Unmarshal(entry["msg"], &wm); err != nil {
			t.Fatalf("unmarshal wire_in: %v", err)
		}
		if wm.Method == "session/new" {
			sawSessionNew = true
			var p SessionNewParams
			if err := json.Unmarshal(wm.Params, &p); err != nil {
				t.Fatalf("unmarshal session/new: %v", err)
			}
			if len(p.MCPServers) != 0 {
				t.Fatalf("session/new MCPServers = %+v, want 0 servers when DisableAllTools=true", p.MCPServers)
			}
		}
	}
	if !sawSessionNew {
		t.Fatalf("missing session/new wire frame in %s", capFile)
	}
	for _, dirs := range extractAddDirsFromCapture(t, capFile) {
		for _, d := range dirs {
			if d == addDir {
				t.Fatalf("skills addDir %q must not be appended when DisableAllTools=true", addDir)
			}
		}
	}

	// Verify EvaluatePreToolUseRequestWithPolicy denies ALL tool classes when DisableAllTools=true.
	pol, ok := mgr.PreToolUsePolicyLookup(sid)
	if !ok || !pol.DisableAllTools {
		t.Fatalf("PreToolUsePolicyLookup = (ok=%v, DisableAllTools=%v), want (true, true)", ok, pol.DisableAllTools)
	}
	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %v: %v", v, err)
		}
		return b
	}
	for _, tc := range []struct {
		name string
		req  PreToolUseRequest
	}{
		{"ace_read", PreToolUseRequest{Tool: "ace_read", Input: mustJSON(map[string]string{"path": skillMD})}},
		{"ace_shell", PreToolUseRequest{Tool: "ace_shell", Input: mustJSON(map[string]string{"cmd": "ls"})}},
		{"call_mcp_tool", PreToolUseRequest{Tool: "call_mcp_tool", Input: mustJSON(map[string]any{"ServerName": "ace", "ToolName": "ace_read", "Arguments": map[string]string{"path": skillMD}})}},
		{"extra_mcp_prefix", PreToolUseRequest{Tool: "alpha_query"}},
		{"native_read_file", PreToolUseRequest{Tool: "read_file", Input: mustJSON(map[string]string{"Path": skillMD})}},
		{"safe_orchestration", PreToolUseRequest{Tool: "update_steps"}},
		{"native_shell", PreToolUseRequest{Tool: "bash"}},
		{"native_write", PreToolUseRequest{Tool: "write_file"}},
	} {
		dec := EvaluatePreToolUseRequestWithPolicy(tc.req, pol)
		if dec.Decision != "deny" || dec.Reason != "tools disabled for isolated critic/adjudicator session" {
			t.Fatalf("%s: decision = %+v, want deny (tools disabled)", tc.name, dec)
		}
	}

	// Also verify over real Unix IPC /internal/ipc/pre-tool-use via RunPreToolUseHook.
	var hookOut bytes.Buffer
	if err := RunPreToolUseHook(ctx, strings.NewReader(`{"tool":"ace_read","input":{"path":"README.md"}}`), &hookOut, sockPath, token, sid, true); err != nil {
		t.Fatalf("RunPreToolUseHook: %v", err)
	}
	var ipcDec PreToolUseDecision
	if err := json.Unmarshal(hookOut.Bytes(), &ipcDec); err != nil {
		t.Fatalf("unmarshal IPC PreToolUseDecision %q: %v", hookOut.String(), err)
	}
	if ipcDec.Decision != "deny" || ipcDec.Reason != "tools disabled for isolated critic/adjudicator session" {
		t.Fatalf("IPC PreToolUse decision = %+v, want deny (tools disabled)", ipcDec)
	}
	if skillHits.Load() != 0 {
		t.Fatalf("skillHits = %d, want 0 on DisableAllTools deny path", skillHits.Load())
	}
}

func TestStopHookContractAndOneShotVerificationNudge(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	steerDir := filepath.Join(runtimeDir, "steer")

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
	defer mgr.Shutdown(ctx)

	const (
		tokAct     = "tok-stop-act"
		tokOmitted = "tok-stop-omitted"
		tokPlan    = "tok-stop-plan"
		tokRO      = "tok-stop-ro"
		tokNoTools = "tok-stop-notools"
		tokSteer   = "tok-stop-steer"
	)
	tokens := map[string]string{
		"s-stop-act":     tokAct,
		"s-stop-omitted": tokOmitted,
		"s-stop-plan":    tokPlan,
		"s-stop-ro":      tokRO,
		"s-stop-notools": tokNoTools,
		"s-stop-steer":   tokSteer,
	}
	regSess := func(sid, mode, editMode string, disableAll bool) {
		t.Helper()
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		prof := defaultProfile()
		if editMode != "" {
			prof.EditStrategy.Mode = editMode
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       sid,
			EngineID:        "fake-acp",
			EngineSpec:      config.EngineSpec{Command: fakeACPBinPath},
			ModelID:         "fake-model",
			RoleID:          config.RoleImplementer,
			Profile:         prof,
			WorktreePath:    worktree,
			IPCToken:        tokens[sid],
			RuntimeDir:      runtimeDir,
			SteerDir:        steerDir,
			Mode:            mode,
			DisableAllTools: disableAll,
			PolicyContext: policy.SessionContext{
				SessionID:        sid,
				WorktreePath:     worktree,
				Mode:             mode,
				EditStrategyMode: editMode,
			},
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
	}
	regSess("s-stop-act", "act", "fuzzy_4stage", false)
	regSess("s-stop-omitted", "act", "fuzzy_4stage", false)
	regSess("s-stop-plan", "ask_plan", "fuzzy_4stage", false)
	regSess("s-stop-ro", "act", "read_only", false)
	regSess("s-stop-notools", "act", "fuzzy_4stage", true)
	regSess("s-stop-steer", "act", "fuzzy_4stage", false)

	var stopCheckCalls atomic.Int32
	sockPath := filepath.Join(runtimeDir, "stop-check.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST "+StopCheckIPCPath, NewStopCheckIPCHandler(
		func(sid string) (string, bool) {
			tok, ok := tokens[sid]
			return tok, ok
		},
		func(sid string) (bool, string) {
			stopCheckCalls.Add(1)
			return mgr.ShouldNudgeStopVerification(sid)
		},
	))
	httpSrv := &http.Server{Handler: mux}
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		if cerr := httpSrv.Close(); cerr != nil && !errors.Is(cerr, http.ErrServerClosed) {
			t.Errorf("close stop httpSrv: %v", cerr)
		}
		if serr := <-serveDone; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("stop httpSrv.Serve: %v", serr)
		}
		if lerr := ln.Close(); lerr != nil && !errors.Is(lerr, net.ErrClosed) {
			t.Errorf("close stop listener: %v", lerr)
		}
	})

	runStop := func(sid, tok, stdinJSON string) string {
		t.Helper()
		t.Setenv("ACE_LAB_IPC_SOCK", sockPath)
		t.Setenv("ACE_LAB_IPC_TOKEN", tok)
		t.Setenv("ACE_LAB_SESSION_ID", sid)
		var out bytes.Buffer
		if err := RunStopHook(ctx, strings.NewReader(stdinJSON), &out, steerDir); err != nil {
			t.Fatalf("RunStopHook(%s): %v", stdinJSON, err)
		}
		return out.String()
	}

	// Arm edits + failure on s-stop-act so stop-check WOULD fire if reached.
	mgr.RecordEditedPath("s-stop-act", "main.go")
	mgr.SetLastToolFailed("s-stop-act", true)

	// 1. USER_CANCELED drains ZERO steers and skips /internal/ipc/stop-check.
	const cancelConv = "acp-stop-cancel"
	if err := EnqueueSteer(ctx, steerDir, cancelConv, "must remain queued"); err != nil {
		t.Fatalf("EnqueueSteer: %v", err)
	}
	gotCancel := runStop("s-stop-act", tokAct, `{"conversationId":"`+cancelConv+`","terminationReason":"USER_CANCELED","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":""}`)
	if gotCancel != "{}\n" {
		t.Fatalf("USER_CANCELED output = %q, want \"{}\n\"", gotCancel)
	}
	if stopCheckCalls.Load() != 0 {
		t.Fatalf("USER_CANCELED invoked stop-check %d times, want 0", stopCheckCalls.Load())
	}
	remainingSteers, err := DrainSteerQueue(ctx, steerDir, cancelConv)
	if err != nil || !reflect.DeepEqual(remainingSteers, []string{"must remain queued"}) {
		t.Fatalf("USER_CANCELED drained steer unexpectedly: got (%v, %v)", remainingSteers, err)
	}

	// 2. continuationActive=true, executionNum>0, fullyIdle=false, error!="", or non-NO_TOOL_CALL skip stop-check.
	for _, tc := range []struct {
		name, body string
	}{
		{"continuation_active", `{"conversationId":"acp-skip","terminationReason":"NO_TOOL_CALL","continuationActive":true,"executionNum":0,"fullyIdle":true,"error":""}`},
		{"execution_num_gt_0", `{"conversationId":"acp-skip","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":2,"fullyIdle":true,"error":""}`},
		{"not_fully_idle", `{"conversationId":"acp-skip","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":false,"error":""}`},
		{"non_empty_error", `{"conversationId":"acp-skip","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":"upstream failed"}`},
		{"other_termination_reason", `{"conversationId":"acp-skip","terminationReason":"MAX_TOKENS","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":""}`},
	} {
		if out := runStop("s-stop-act", tokAct, tc.body); out != "{}\n" {
			t.Fatalf("%s: output = %q, want \"{}\n\"", tc.name, out)
		}
		if stopCheckCalls.Load() != 0 {
			t.Fatalf("%s: stopCheckCalls = %d, want 0", tc.name, stopCheckCalls.Load())
		}
	}

	// 3. Invalid bearer token fails open ("{}") with 0 stop-check evaluations.
	if out := runStop("s-stop-act", "wrong-token", `{"conversationId":"acp-auth","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true}`); out != "{}\n" {
		t.Fatalf("bad token output = %q, want \"{}\n\"", out)
	}
	if stopCheckCalls.Load() != 0 {
		t.Fatalf("bad token invoked stop-check %d times, want 0", stopCheckCalls.Load())
	}

	// 4. Mode/policy/state gates: ask_plan, read_only, DisableAllTools, no edits, no failure -> all return "{}".
	for _, sid := range []string{"s-stop-plan", "s-stop-ro", "s-stop-notools"} {
		mgr.RecordEditedPath(sid, "main.go")
		mgr.SetLastToolFailed(sid, true)
		before := stopCheckCalls.Load()
		if out := runStop(sid, tokens[sid], `{"conversationId":"acp-gate","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true}`); out != "{}\n" {
			t.Fatalf("%s: output = %q, want \"{}\n\"", sid, out)
		}
		if stopCheckCalls.Load() != before+1 {
			t.Fatalf("%s: expected 1 stop-check IPC call, delta=%d", sid, stopCheckCalls.Load()-before)
		}
	}
	// Missing edits or missing tool failure in act mode -> no nudge.
	mgr.ClearDirtyEditedPaths("s-stop-act")
	if out := runStop("s-stop-act", tokAct, `{"conversationId":"acp-noedit","terminationReason":"NO_TOOL_CALL","fullyIdle":true}`); out != "{}\n" {
		t.Fatalf("no edits output = %q, want \"{}\n\"", out)
	}
	mgr.RecordEditedPath("s-stop-act", "main.go")
	mgr.SetLastToolFailed("s-stop-act", false)
	if out := runStop("s-stop-act", tokAct, `{"conversationId":"acp-nofail","terminationReason":"NO_TOOL_CALL","fullyIdle":true}`); out != "{}\n" {
		t.Fatalf("no tool failure output = %q, want \"{}\n\"", out)
	}

	// 5. NO_TOOL_CALL + fullyIdle:true in act mode with edits + failure -> 1-shot nudge, 2nd call returns "{}".
	mgr.SetLastToolFailed("s-stop-act", true)
	out1 := runStop("s-stop-act", tokAct, `{"conversationId":"acp-nudge-1","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":""}`)
	var dec1 StopCheckResponse
	if err := json.Unmarshal([]byte(out1), &dec1); err != nil {
		t.Fatalf("unmarshal 1st nudge %q: %v", out1, err)
	}
	if dec1.Decision != "continue" || !strings.Contains(dec1.Reason, "Files were edited") {
		t.Fatalf("1st nudge = %+v, want continue with edit/verification reason", dec1)
	}
	if out2 := runStop("s-stop-act", tokAct, `{"conversationId":"acp-nudge-1","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":""}`); out2 != "{}\n" {
		t.Fatalf("2nd call same turn = %q, want \"{}\n\" (1-shot guard)", out2)
	}

	// 6. NO_TOOL_CALL with omitted fullyIdle (nil *bool) -> same 1-shot nudge then "{}" on 2nd call.
	mgr.RecordEditedPath("s-stop-omitted", "pkg/worker.go")
	mgr.SetLastToolFailed("s-stop-omitted", true)
	outOmit1 := runStop("s-stop-omitted", tokOmitted, `{"conversationId":"acp-nudge-omit","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0}`)
	var decOmit1 StopCheckResponse
	if err := json.Unmarshal([]byte(outOmit1), &decOmit1); err != nil {
		t.Fatalf("unmarshal omitted-fullyIdle nudge %q: %v", outOmit1, err)
	}
	if decOmit1.Decision != "continue" || decOmit1.Reason == "" {
		t.Fatalf("omitted-fullyIdle 1st call = %+v, want continue with non-empty reason", decOmit1)
	}
	if outOmit2 := runStop("s-stop-omitted", tokOmitted, `{"conversationId":"acp-nudge-omit","terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0}`); outOmit2 != "{}\n" {
		t.Fatalf("omitted-fullyIdle 2nd call = %q, want \"{}\n\"", outOmit2)
	}

	// 7. Queued steer takes priority over stop-check on NO_TOOL_CALL (0 extra stop-check calls).
	mgr.RecordEditedPath("s-stop-steer", "main.go")
	mgr.SetLastToolFailed("s-stop-steer", true)
	if err := EnqueueSteer(ctx, steerDir, "acp-steer-first", "run unit tests"); err != nil {
		t.Fatalf("EnqueueSteer steer-first: %v", err)
	}
	beforeSteer := stopCheckCalls.Load()
	outSteer := runStop("s-stop-steer", tokSteer, `{"conversationId":"acp-steer-first","terminationReason":"NO_TOOL_CALL","fullyIdle":true}`)
	if want := `{"decision":"continue","reason":"[User mid-turn steer]: run unit tests"}` + "\n"; outSteer != want {
		t.Fatalf("steer-precedence output = %q, want %q", outSteer, want)
	}
	if stopCheckCalls.Load() != beforeSteer {
		t.Fatalf("steer-precedence hit stop-check unexpectedly: delta=%d", stopCheckCalls.Load()-beforeSteer)
	}
}

func TestFakeACPStopHookSubprocessOneShotOverIPC(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()

	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, bs, broker)
	token, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}

	mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus))
	defer mgr.Shutdown(ctx)

	sockPath := filepath.Join(runtimeDir, "e2e-stop.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	mux := http.NewServeMux()
	RegisterIPCRoutes(mux, mcpSrv, mgr)
	httpSrv := &http.Server{Handler: mux}
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		if cerr := httpSrv.Close(); cerr != nil && !errors.Is(cerr, http.ErrServerClosed) {
			t.Errorf("close e2e stop httpSrv: %v", cerr)
		}
		if serr := <-serveDone; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("e2e stop httpSrv.Serve: %v", serr)
		}
		if lerr := ln.Close(); lerr != nil && !errors.Is(lerr, net.ErrClosed) {
			t.Errorf("close e2e stop listener: %v", lerr)
		}
	})

	sid := "s-stop-e2e-subproc"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())
	// Also stage a session skills dir so ace-fake-acp receives TWO --add-dir flags (driver hooks + skills)
	// and proves runHook resolves .agents/hooks.json cleanly across multiple --add-dir entries.
	_, skillsMountDir := SessionSkillsAddDir(runtimeDir, sid)
	if err := os.MkdirAll(filepath.Join(skillsMountDir, "verify-skill"), 0o700); err != nil {
		t.Fatalf("mkdir skillsMountDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsMountDir, "verify-skill", "SKILL.md"), []byte("# verify\n"), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	if err := mgr.BindSessionWithMCP(mcpSrv, SessionConfig{
		SessionID: sid,
		EngineID:  "fake-acp",
		EngineSpec: config.EngineSpec{
			Command:                fakeACPBinPath,
			SupportsMidTurnSteer:   true,
			SupportsPreToolUseHook: true,
		},
		ModelID:        "fake-model",
		RoleID:         config.RoleImplementer,
		Profile:        defaultProfile(),
		WorktreePath:   worktree,
		HookBinary:     fakeACPBinPath,
		HookArgsPrefix: []string{"--run-hook"},
		IPCSock:        sockPath,
		IPCToken:       token,
		RuntimeDir:     runtimeDir,
		Mode:           "act",
		PolicyContext:  policy.SessionContext{SessionID: sid, WorktreePath: worktree, Mode: "act"},
	}); err != nil {
		t.Fatalf("BindSessionWithMCP: %v", err)
	}

	waitReady := func(want string) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev := <-sub.C():
				if ev.SessionID == sid && ev.Kind == "fake_ready" && ev.Summary == want {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for fake_ready=%q", want)
			}
		}
	}

	// Turn 1: ace-fake-acp invokes .agents/hooks.json Stop hook twice with full Stop stdin JSON.
	relFile1 := filepath.Join(base, "release-stop-1")
	type turnOut struct {
		res TurnResult
		err error
	}
	done1 := make(chan turnOut, 1)
	go func() {
		r, rerr := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: fmt.Sprintf(`[FAKE:WAIT_RELEASE:%s] [FAKE:STOP_HOOK_TWICE:{"terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":true,"error":""}]`, relFile1),
		})
		done1 <- turnOut{res: r, err: rerr}
	}()
	waitReady("wait_release")
	mgr.RecordEditedPath(sid, "internal/acp/stream_trace.go")
	mgr.SetLastToolFailed(sid, true)
	if err := os.WriteFile(relFile1, []byte("go"), 0o600); err != nil {
		t.Fatalf("write relFile1: %v", err)
	}
	var out1 turnOut
	select {
	case out1 = <-done1:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Turn 1 completion")
	}
	if out1.err != nil {
		t.Fatalf("Turn 1 RunTurn failed: %v", out1.err)
	}
	lines := strings.Split(strings.TrimSpace(out1.res.AssistantText), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 Stop hook response lines, got %q", out1.res.AssistantText)
	}
	var firstDec StopCheckResponse
	if err := json.Unmarshal([]byte(lines[0]), &firstDec); err != nil {
		t.Fatalf("unmarshal 1st Stop hook line %q: %v", lines[0], err)
	}
	if firstDec.Decision != "continue" || !strings.Contains(firstDec.Reason, "Files were edited") {
		t.Fatalf("1st Stop hook decision = %+v, want continue nudge", firstDec)
	}
	if lines[1] != "{}" {
		t.Fatalf("2nd Stop hook line in same turn = %q, want \"{}\"", lines[1])
	}

	// Turn 2: fullyIdle=false skips stop-check and returns "{}" even when edits + failure occurred.
	relFile2 := filepath.Join(base, "release-stop-2")
	done2 := make(chan turnOut, 1)
	go func() {
		r, rerr := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    2,
			UserPrompt: fmt.Sprintf(`[FAKE:WAIT_RELEASE:%s] [FAKE:STOP_HOOK:{"terminationReason":"NO_TOOL_CALL","continuationActive":false,"executionNum":0,"fullyIdle":false,"error":""}]`, relFile2),
		})
		done2 <- turnOut{res: r, err: rerr}
	}()
	waitReady("wait_release")
	mgr.RecordEditedPath(sid, "internal/acp/stream_trace.go")
	mgr.SetLastToolFailed(sid, true)
	if err := os.WriteFile(relFile2, []byte("go"), 0o600); err != nil {
		t.Fatalf("write relFile2: %v", err)
	}
	var out2 turnOut
	select {
	case out2 = <-done2:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Turn 2 completion")
	}
	if out2.err != nil {
		t.Fatalf("Turn 2 RunTurn failed: %v", out2.err)
	}
	if strings.TrimSpace(out2.res.AssistantText) != "{}" {
		t.Fatalf("Turn 2 fullyIdle=false Stop hook output = %q, want \"{}\"", out2.res.AssistantText)
	}
}

func TestTurnTraceThinkCallsAndCachedReadTokensExtraction(t *testing.T) {
	t.Run("unit_think_calls_and_usage_update_variants", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC))
		mgr := NewWorkerManager(WithClock(fc))
		sid := "s-trace-telemetry-unit"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "fake-model",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: t.TempDir(),
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession: %v", err)
		}

		decodeEvent := func(raw string) UpdateEvent {
			t.Helper()
			var ev UpdateEvent
			if uerr := json.Unmarshal([]byte(raw), &ev); uerr != nil {
				t.Fatalf("unmarshal UpdateEvent %s: %v", raw, uerr)
			}
			ev.Raw = json.RawMessage(raw)
			return ev
		}

		mgr.beginTurnTrace(ms, sid, 1)
		// 1. tool_call(kind=think) increments ThinkCalls once; tool_call_update for same ID does NOT double-count.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"t1","kind":"think","title":"Analyze","status":"in_progress"}}`))
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","kind":"think","status":"completed"}}`))
		// 2. tool_call with empty kind promoted to kind=think via tool_call_update increments ThinkCalls once.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"t2","title":"Step","status":"in_progress"}}`))
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t2","kind":"think","status":"completed"}}`))
		// 3. Unseen tool_call_update with case-insensitive kind="THINK" increments ThinkCalls once.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call_update","toolCallId":"t3","kind":"THINK","title":"Reflect","status":"completed"}}`))
		// 4. Non-think tool calls do NOT increment ThinkCalls.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"r1","kind":"read","title":"Read file","status":"completed"}}`))

		// 5. usage_update variants: cachedReadTokens, cache_read_input_tokens, cached_read_tokens, nested usage, and malformed/negative.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","used":40000,"size":200000,"cachedReadTokens":1111}}`))
		snap, ok := mgr.ActiveTurnSnapshot(sid)
		if !ok || snap == nil || snap.ThinkCalls != 3 || snap.ContextPct != 20 || snap.Usage == nil || snap.Usage.CachedReadTokens != 1111 {
			t.Fatalf("after cachedReadTokens snapshot = %+v", snap)
		}
		if snap.ToolCalls[0].Kind != "think" || snap.ToolCalls[1].Kind != "think" || snap.ToolCalls[2].Kind != "think" || snap.ToolCalls[3].Kind != "read" {
			t.Fatalf("unexpected tool kinds: %+v", snap.ToolCalls)
		}

		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","used":60000,"size":200000,"cache_read_input_tokens":2222}}`))
		snap, ok = mgr.ActiveTurnSnapshot(sid)
		if !ok || snap == nil || snap.ContextPct != 30 || snap.Usage == nil || snap.Usage.CachedReadTokens != 2222 {
			t.Fatalf("after cache_read_input_tokens snapshot = %+v", snap)
		}

		// Flat payload without size preserves ContextPct=30 while updating CachedReadTokens.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","kind":"usage_update","cached_read_tokens":3333}`))
		snap, ok = mgr.ActiveTurnSnapshot(sid)
		if !ok || snap == nil || snap.ContextPct != 30 || snap.Usage == nil || snap.Usage.CachedReadTokens != 3333 {
			t.Fatalf("after flat cached_read_tokens snapshot = %+v", snap)
		}

		// Nested update.usage object extraction.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","usage":{"cache_read_input_tokens":4444}}}`))
		// Negative / malformed / zero payloads MUST NOT clobber 4444.
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","cachedReadTokens":-5}}`))
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","cached_read_tokens":0}}`))
		mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "usage_update", Raw: json.RawMessage(`{invalid`)})

		// finalizeTurnTrace with partial prompt Usage (CachedReadTokens=0) merges streamed CachedReadTokens=4444.
		final1 := mgr.finalizeTurnTrace(ms, "done 1", &TurnUsage{InputTokens: 9000, OutputTokens: 400, TotalTokens: 9400})
		if final1 == nil || final1.ThinkCalls != 3 || final1.Usage == nil {
			t.Fatalf("final1 = %+v", final1)
		}
		if final1.Usage.InputTokens != 9000 || final1.Usage.OutputTokens != 400 || final1.Usage.TotalTokens != 9400 || final1.Usage.CachedReadTokens != 4444 {
			t.Fatalf("final1 merged TurnUsage = %+v, want Input=9000 Output=400 Total=9400 CachedRead=4444", final1.Usage)
		}

		// finalizeTurnTrace with authoritative positive CachedReadTokens keeps authoritative value, and reset clears ThinkCalls.
		mgr.beginTurnTrace(ms, sid, 2)
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"pre-reset","kind":"think","status":"completed"}}`))
		mgr.resetTurnTrace(ms, sid)
		mgr.handleDriverUpdate(sid, decodeEvent(`{"sessionId":"a1","update":{"sessionUpdate":"usage_update","cachedReadTokens":1200}}`))
		final2 := mgr.finalizeTurnTrace(ms, "done 2", &TurnUsage{InputTokens: 5000, CachedReadTokens: 7777})
		if final2 == nil || final2.ThinkCalls != 0 || final2.Usage == nil || final2.Usage.CachedReadTokens != 7777 {
			t.Fatalf("final2 after reset = %+v, want ThinkCalls=0 CachedReadTokens=7777", final2)
		}
		b2, merr := json.Marshal(final2)
		if merr != nil {
			t.Fatalf("marshal final2: %v", merr)
		}
		if strings.Contains(string(b2), `"think_calls"`) {
			t.Fatalf("zero ThinkCalls must be omitted in JSON, got %s", string(b2))
		}
	})

	t.Run("e2e_stdio_think_calls_and_cached_read_tokens", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, config.RealClock{})
		ctx := context.Background()
		bus := notify.NewEventBus(64)
		sub := bus.Subscribe(64)
		defer sub.Close()

		sid := "s-trace-telemetry-e2e"
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs), WithEventBus(bus))
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath, SupportsSystemPromptAppend: true},
			ModelID:      "fake-model",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Mode:         "act",
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		prompt := `[FAKE:EMIT_UPDATES:[` +
			`{"update":{"sessionUpdate":"tool_call","toolCallId":"tk-1","kind":"think","title":"Plan","status":"in_progress"}},` +
			`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"tk-1","kind":"think","status":"completed"}},` +
			`{"update":{"sessionUpdate":"tool_call","toolCallId":"rd-1","kind":"read","title":"Read","status":"completed"}},` +
			`{"update":{"sessionUpdate":"tool_call","toolCallId":"tk-2","kind":"think","title":"Verify","status":"completed"}},` +
			`{"update":{"sessionUpdate":"usage_update","used":50000,"size":200000,"cache_read_input_tokens":18432}}` +
			`]]`

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: prompt})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Trace == nil {
			t.Fatalf("expected non-nil TurnTrace")
		}
		if res.Trace.ThinkCalls != 2 || res.Trace.ContextPct != 25 || res.Trace.Usage == nil || res.Trace.Usage.CachedReadTokens != 18432 {
			t.Fatalf("e2e TurnTrace = %+v (usage=%+v), want ThinkCalls=2 ContextPct=25 CachedReadTokens=18432", res.Trace, res.Trace.Usage)
		}
		traceJSON, merr := json.Marshal(res.Trace)
		if merr != nil {
			t.Fatalf("marshal TurnTrace: %v", merr)
		}
		if !strings.Contains(string(traceJSON), `"think_calls":2`) || !strings.Contains(string(traceJSON), `"cachedReadTokens":18432`) {
			t.Fatalf("TurnTrace JSON = %s, want think_calls=2 and cachedReadTokens=18432", string(traceJSON))
		}

		var sawUsageDelta bool
		for draining := true; draining; {
			select {
			case ev := <-sub.C():
				if ev.Kind != "stream_delta" {
					continue
				}
				var dp StreamDeltaPayload
				if jerr := json.Unmarshal([]byte(ev.Payload), &dp); jerr != nil {
					t.Fatalf("unmarshal stream_delta: %v", jerr)
				}
				if dp.DeltaKind == "usage" && dp.ContextPct == 25 && dp.CachedReadTokens == 18432 {
					sawUsageDelta = true
				}
			default:
				draining = false
			}
		}
		if !sawUsageDelta {
			t.Fatalf("missing ephemeral usage stream_delta with ContextPct=25 and CachedReadTokens=18432")
		}
	})
}

func TestMacroRunActionClearsLastToolFailedWhileListInspectPreserveNudge(t *testing.T) {
	newMgr := func(t *testing.T, sid string) (*WorkerManager, *managedSession) {
		t.Helper()
		fc := config.NewFakeClock(time.Date(2026, 12, 28, 19, 30, 0, 0, time.UTC))
		mgr := NewWorkerManager(WithClock(fc))
		worktree := t.TempDir()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "fake-acp",
			EngineSpec:   config.EngineSpec{Command: fakeACPBinPath},
			ModelID:      "fake-model",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			PolicyContext: policy.SessionContext{
				SessionID:        sid,
				WorktreePath:     worktree,
				Mode:             "act",
				EditStrategyMode: "fuzzy_4stage",
			},
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession(%s): %v", sid, err)
		}
		mgr.beginTurnTrace(ms, sid, 1)
		return mgr, ms
	}

	callMCP := func(t *testing.T, mgr *WorkerManager, sid, toolName string, args any, isErr bool) {
		t.Helper()
		argsBytes, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal %s args: %v", toolName, err)
		}
		reqBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": toolName, "arguments": json.RawMessage(argsBytes)},
		})
		if err != nil {
			t.Fatalf("marshal %s RPC req: %v", toolName, err)
		}
		respBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": isErr, "content": []map[string]string{{"type": "text", "text": "ok"}}},
		})
		if err != nil {
			t.Fatalf("marshal %s RPC resp: %v", toolName, err)
		}
		wrapped := wrapMCPActivityKeepalive(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if _, werr := w.Write(respBody); werr != nil {
				t.Errorf("write mock MCP response: %v", werr)
			}
		}), nil, mgr)
		req := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ace-Session-ID", sid)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("wrapped MCP %s status = %d, want 200 (body=%s)", toolName, rec.Code, rec.Body.String())
		}
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"mcp_macro_list", map[string]any{"action": "list"}},
		{"mcp_macro_inspect", map[string]any{"action": "inspect", "name": "gate:test"}},
		{"mcp_macro_inspect_nested_run_arg", map[string]any{"action": "inspect", "name": "gate:test", "args": map[string]string{"action": "run"}}},
	} {
		t.Run(tc.name+"_preserves_nudge", func(t *testing.T) {
			sid := "s-" + tc.name
			mgr, _ := newMgr(t, sid)
			callMCP(t, mgr, sid, "ace_edit", map[string]any{"path": "main.go", "old_text": "a", "new_text": "b"}, false)
			callMCP(t, mgr, sid, "ace_shell", map[string]any{"cmd": "go test ./..."}, true)
			if !mgr.LastToolFailed(sid) {
				t.Fatalf("expected LastToolFailed=true after failed ace_shell")
			}
			callMCP(t, mgr, sid, "ace_macro", tc.args, false)
			if !mgr.LastToolFailed(sid) {
				t.Fatalf("%s cleared LastToolFailed unexpectedly", tc.name)
			}
			if nudge, reason := mgr.ShouldNudgeStopVerification(sid); !nudge || !strings.Contains(reason, "Files were edited") {
				t.Fatalf("%s ShouldNudgeStopVerification = (%v, %q), want (true, non-empty)", tc.name, nudge, reason)
			}
		})
	}

	t.Run("mcp_macro_run_clears_last_tool_failed", func(t *testing.T) {
		sid := "s-mcp-macro-run"
		mgr, _ := newMgr(t, sid)
		callMCP(t, mgr, sid, "ace_edit", map[string]any{"path": "main.go", "old_text": "a", "new_text": "b"}, false)
		callMCP(t, mgr, sid, "ace_shell", map[string]any{"cmd": "go test ./..."}, true)
		if !mgr.LastToolFailed(sid) {
			t.Fatalf("expected LastToolFailed=true after failed ace_shell")
		}
		callMCP(t, mgr, sid, "ace_macro", map[string]any{"action": "run", "name": "gate:test"}, false)
		if mgr.LastToolFailed(sid) {
			t.Fatalf("ace_macro action=run (isErr=false) did not clear LastToolFailed")
		}
		if nudge, reason := mgr.ShouldNudgeStopVerification(sid); nudge || reason != "" {
			t.Fatalf("ShouldNudgeStopVerification after ace_macro run = (%v, %q), want (false, \"\")", nudge, reason)
		}

		// Failed ace_macro run sets LastToolFailed=true; large-payload (>MaxToolPreviewBytes) success clears it.
		callMCP(t, mgr, sid, "ace_macro", map[string]any{"action": "run", "name": "gate:test"}, true)
		if !mgr.LastToolFailed(sid) {
			t.Fatalf("failed ace_macro action=run did not set LastToolFailed=true")
		}
		callMCP(t, mgr, sid, "ace_macro", map[string]any{
			"args":   map[string]string{"pad": strings.Repeat("x", MaxToolPreviewBytes+256)},
			"name":   "gate:test",
			"action": "run",
		}, false)
		if mgr.LastToolFailed(sid) {
			t.Fatalf("large-payload ace_macro action=run did not clear LastToolFailed")
		}
		if nudge, reason := mgr.ShouldNudgeStopVerification(sid); nudge || reason != "" {
			t.Fatalf("ShouldNudgeStopVerification after large ace_macro run = (%v, %q), want (false, \"\")", nudge, reason)
		}
	})

	t.Run("stream_fallback_macro_action_gating", func(t *testing.T) {
		decodeEvent := func(raw string) UpdateEvent {
			t.Helper()
			var ev UpdateEvent
			if uerr := json.Unmarshal([]byte(raw), &ev); uerr != nil {
				t.Fatalf("unmarshal UpdateEvent %s: %v", raw, uerr)
			}
			ev.Raw = json.RawMessage(raw)
			return ev
		}

		for _, tc := range []struct {
			name        string
			seedMCP     bool
			events      []string
			wantCleared bool
		}{
			{
				name:        "list_with_execute_kind",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-list","name":"ace_macro","kind":"execute","status":"completed","rawInput":{"action":"list"}}}`},
				wantCleared: false,
			},
			{
				name:        "inspect",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-insp","name":"ace_macro","status":"completed","rawInput":{"action":"inspect","name":"gate:test"}}}`},
				wantCleared: false,
			},
			{
				name:        "missing_input_fail_closed",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-empty","name":"ace_macro","status":"completed"}}`},
				wantCleared: false,
			},
			{
				name:        "wrapped_call_mcp_tool_inspect",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-wi","name":"call_mcp_tool","kind":"execute","status":"completed","rawInput":{"ServerName":"ace","ToolName":"ace_macro","Arguments":{"action":"inspect","name":"gate:test"}}}}`},
				wantCleared: false,
			},
			{
				name:        "single_shot_run",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-r1","name":"ace_macro","status":"completed","rawInput":{"action":"run","name":"gate:test"}}}`},
				wantCleared: true,
			},
			{
				name: "two_step_tool_call_then_update_run",
				events: []string{
					`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-r2","name":"ace_macro","status":"in_progress","rawInput":{"action":"run","name":"gate:test"}}}`,
					`{"sessionId":"a1","update":{"sessionUpdate":"tool_call_update","toolCallId":"m-r2","status":"completed"}}`,
				},
				wantCleared: true,
			},
			{
				name:        "wrapped_call_mcp_tool_run",
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-wr","name":"call_mcp_tool","status":"completed","rawInput":{"ServerName":"ace","ToolName":"ace_macro","Arguments":{"action":"run","name":"gate:test"}}}}`},
				wantCleared: true,
			},
			{
				name:        "mcp_traces_suppress_stream_run",
				seedMCP:     true,
				events:      []string{`{"sessionId":"a1","update":{"sessionUpdate":"tool_call","toolCallId":"m-sup","name":"ace_macro","status":"completed","rawInput":{"action":"run","name":"gate:test"}}}`},
				wantCleared: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sid := "s-stream-" + tc.name
				mgr, _ := newMgr(t, sid)
				mgr.RecordEditedPath(sid, "main.go")
				if tc.seedMCP {
					mgr.RecordMCPToolCall(sid, "ace_shell", `{"cmd":"go test ./..."}`, "FAIL", true, 1000, 10)
				}
				mgr.SetLastToolFailed(sid, true)
				for _, raw := range tc.events {
					mgr.dispatchDriverUpdate(sid, decodeEvent(raw))
				}
				if gotCleared := !mgr.LastToolFailed(sid); gotCleared != tc.wantCleared {
					t.Fatalf("%s cleared=%v, want %v", tc.name, gotCleared, tc.wantCleared)
				}
				nudge, reason := mgr.ShouldNudgeStopVerification(sid)
				wantNudge := !tc.wantCleared
				if nudge != wantNudge {
					t.Fatalf("%s ShouldNudgeStopVerification = (%v, %q), want nudge=%v", tc.name, nudge, reason, wantNudge)
				}
				if wantNudge && !strings.Contains(reason, "Files were edited") {
					t.Fatalf("%s nudge reason = %q, want edit verification message", tc.name, reason)
				}
			})
		}
	})
}

type staleEffortCaptureRecord struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

func runStaleEffortACPHelperProcess() int {
	capPath := os.Getenv("ACE_STALE_EFFORT_CAPTURE")
	scenario := os.Getenv("ACE_STALE_EFFORT_SCENARIO")
	const sessionID = "stale-effort-sess-1"

	writeFrame := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		_, err = os.Stdout.Write(b)
		return err
	}
	replyResult := func(id json.RawMessage, result any) error {
		resBytes, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Result: resBytes})
	}
	replyError := func(id json.RawMessage, code int, message string) error {
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Error: &RPCError{Code: code, Message: message}})
	}
	sendConfigUpdate := func(curVal string, levels []string) error {
		optVals := make([]map[string]string, 0, len(levels))
		for _, lvl := range levels {
			optVals = append(optVals, map[string]string{"value": lvl, "name": lvl})
		}
		paramsBytes, err := json.Marshal(map[string]any{
			"sessionId": sessionID,
			"update": map[string]any{
				"sessionUpdate": "config_option_update",
				"configOptions": []map[string]any{{
					"id":           "thought_level",
					"category":     "thought_level",
					"currentValue": curVal,
					"options":      optVals,
				}},
			},
		})
		if err != nil {
			return err
		}
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, Method: "session/update", Params: paramsBytes})
	}
	recordCall := func(method string, params json.RawMessage) error {
		if capPath == "" {
			return nil
		}
		b, err := json.Marshal(staleEffortCaptureRecord{Method: method, Params: params})
		if err != nil {
			return err
		}
		b = append(b, '\n')
		f, err := os.OpenFile(capPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.Write(b)
		cerr := f.Close()
		return errors.Join(werr, cerr)
	}

	activeModel := "model-full"
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var msg WireMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return 2
		}
		if msg.Method == "" {
			continue
		}
		if err := recordCall(msg.Method, msg.Params); err != nil {
			return 3
		}
		switch msg.Method {
		case "initialize":
			if err := replyResult(msg.ID, map[string]any{"protocolVersion": ProtocolVersion, "agentCapabilities": map[string]any{}}); err != nil {
				return 4
			}
		case "session/new":
			curVal := "medium"
			switch scenario {
			case "async_update_on_32602":
				curVal = "low"
			case "fixed_effort":
				curVal = ""
			case "stale_init_high_reject_high", "stale_init_high_accept_high":
				curVal = "high"
			}
			if err := replyResult(msg.ID, map[string]any{
				"sessionId": sessionID,
				"models": map[string]any{
					"currentModelId": activeModel,
					"availableModels": []map[string]string{
						{"modelId": "model-full", "name": "Model Full"},
						{"modelId": "model-capped", "name": "Model Capped"},
						{"modelId": "fixed-effort-model", "name": "Fixed Effort"},
						{"modelId": "error-on-high-model", "name": "Error On High"},
					},
				},
				"modes": map[string]any{
					"currentModeId":  "default",
					"availableModes": []map[string]string{{"id": "default"}, {"id": "accept-edits"}, {"id": "plan"}},
				},
				"configOptions": []map[string]any{{
					"id":           "thought_level",
					"category":     "thought_level",
					"currentValue": curVal,
					"options": []map[string]string{
						{"value": "low", "name": "Low"},
						{"value": "medium", "name": "Medium"},
						{"value": "high", "name": "High"},
						{"value": "xhigh", "name": "XHigh"},
					},
				}},
			}); err != nil {
				return 5
			}
		case "session/set_model":
			var p SessionSetModelParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				return 6
			}
			activeModel = p.ModelID
			if scenario == "emit_update_on_set_model" {
				if err := sendConfigUpdate("medium", []string{"low", "medium", "high"}); err != nil {
					return 7
				}
			}
			if err := replyResult(msg.ID, map[string]any{}); err != nil {
				return 8
			}
		case "session/set_mode":
			if err := replyResult(msg.ID, map[string]any{}); err != nil {
				return 9
			}
		case "session/set_config_option":
			var p SessionSetConfigOptionParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				return 10
			}
			switch scenario {
			case "stale_capped", "emit_update_on_set_model", "stale_init_high_accept_high":
				if activeModel == "model-capped" && p.Value == "xhigh" {
					if err := replyError(msg.ID, -32602, `Thinking level "xhigh" is not offered for model "Model Capped"`); err != nil {
						return 11
					}
					continue
				}
				if p.Value == "low" || p.Value == "medium" || p.Value == "high" || (activeModel == "model-full" && p.Value == "xhigh") {
					if err := replyResult(msg.ID, map[string]any{}); err != nil {
						return 12
					}
				} else if err := replyError(msg.ID, -32602, fmt.Sprintf("invalid thinking level %q", p.Value)); err != nil {
					return 13
				}
			case "stale_init_high_reject_high":
				if activeModel == "model-capped" && (p.Value == "xhigh" || p.Value == "high") {
					if err := replyError(msg.ID, -32602, fmt.Sprintf(`Thinking level %q is not offered for model "Model Capped"`, p.Value)); err != nil {
						return 11
					}
					continue
				}
				if p.Value == "low" || p.Value == "medium" || (activeModel == "model-full" && (p.Value == "high" || p.Value == "xhigh")) {
					if err := replyResult(msg.ID, map[string]any{}); err != nil {
						return 12
					}
				} else if err := replyError(msg.ID, -32602, fmt.Sprintf("invalid thinking level %q", p.Value)); err != nil {
					return 13
				}
			case "async_update_on_32602":
				if p.Value == "xhigh" {
					if err := sendConfigUpdate("low", []string{"low", "medium"}); err != nil {
						return 14
					}
					if err := replyError(msg.ID, -32602, `Thinking level "xhigh" is not offered for model "Model Capped"`); err != nil {
						return 15
					}
					continue
				}
				if p.Value == "low" || p.Value == "medium" {
					if err := replyResult(msg.ID, map[string]any{}); err != nil {
						return 16
					}
				} else if err := replyError(msg.ID, -32602, fmt.Sprintf("Thinking level %q is not offered for model", p.Value)); err != nil {
					return 17
				}
			case "fixed_effort":
				if err := replyError(msg.ID, -32602, fmt.Sprintf("Thinking level %q is not offered for model", p.Value)); err != nil {
					return 18
				}
			case "internal_err_on_high":
				switch p.Value {
				case "xhigh":
					if err := replyError(msg.ID, -32602, `Thinking level "xhigh" is not offered for model`); err != nil {
						return 19
					}
				case "high":
					if err := replyError(msg.ID, -32603, "upstream internal error"); err != nil {
						return 20
					}
				default:
					if err := replyResult(msg.ID, map[string]any{}); err != nil {
						return 21
					}
				}
			default:
				if err := replyError(msg.ID, -32602, "unknown test scenario"); err != nil {
					return 22
				}
			}
		case "session/prompt":
			if err := replyResult(msg.ID, map[string]any{"stopReason": "end_turn", "text": "ok"}); err != nil {
				return 23
			}
		case "session/cancel":
		}
	}
	if err := scanner.Err(); err != nil {
		return 24
	}
	return 0
}

// runModelGuardACPHelperProcess is the re-exec ACP subprocess for
// TestSessionSetModelSilentSubstitutionGuardTriModal. session/new advertises
// initial-model/target-model (plus a thought-level configOption carrying a stale
// CurrentValue) and session/set_model replies with the scenario-specific
// SessionSetModelResult payload (empty, null, models state, padded match, partial models,
// contradictory, or mismatch). The seteffort_mismatch scenario omits configOptions and also
// advertises initial-model-high so SetEffort reaches session/set_model via the effort-variant path.
func runModelGuardACPHelperProcess() int {
	scenario := os.Getenv("ACE_MODEL_GUARD_SCENARIO")
	const (
		sessionID    = "model-guard-sess-1"
		initialModel = "initial-model"
		targetModel  = "target-model"
	)
	const effortVariant = "initial-model-high"
	includeConfigOptions := scenario != "seteffort_mismatch"

	writeFrame := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		_, err = os.Stdout.Write(b)
		return err
	}
	replyResult := func(id json.RawMessage, result any) error {
		resBytes, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Result: resBytes})
	}
	replyError := func(id json.RawMessage, code int, message string) error {
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Error: &RPCError{Code: code, Message: message}})
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var msg WireMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return 2
		}
		if msg.Method == "" {
			continue
		}
		switch msg.Method {
		case "initialize":
			if err := replyResult(msg.ID, map[string]any{"protocolVersion": ProtocolVersion, "agentCapabilities": map[string]any{}}); err != nil {
				return 3
			}
		case "session/new":
			available := []map[string]string{
				{"modelId": initialModel, "name": "Initial Model"},
				{"modelId": targetModel, "name": "Target Model"},
			}
			if !includeConfigOptions {
				available = append(available, map[string]string{"modelId": effortVariant, "name": "Initial Model High"})
			}
			payload := map[string]any{
				"sessionId": sessionID,
				"models": map[string]any{
					"currentModelId":  initialModel,
					"availableModels": available,
				},
				"modes": map[string]any{
					"currentModeId":  "default",
					"availableModes": []map[string]string{{"id": "default"}},
				},
			}
			if includeConfigOptions {
				payload["configOptions"] = []map[string]any{{
					"id":           "effort",
					"name":         "Reasoning Effort",
					"type":         "select",
					"currentValue": "high",
					"options": []map[string]string{
						{"value": "low"}, {"value": "medium"}, {"value": "high"},
					},
				}}
			}
			if err := replyResult(msg.ID, payload); err != nil {
				return 4
			}
		case "session/set_model":
			var p SessionSetModelParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				return 5
			}
			if p.SessionID != sessionID || strings.TrimSpace(p.ModelID) == "" {
				return 6
			}
			var result any
			switch scenario {
			case "result_empty":
				result = map[string]any{}
			case "result_null":
				result = nil
			case "result_models":
				result = map[string]any{"models": map[string]any{
					"currentModelId":  targetModel,
					"availableModels": []map[string]string{{"modelId": targetModel}},
				}}
			case "result_whitespace_padded":
				result = map[string]any{"currentModelId": "  " + targetModel + "  "}
			case "models_partial_match":
				result = map[string]any{"models": map[string]any{"currentModelId": targetModel}}
			case "contradictory":
				result = map[string]any{
					"currentModelId": targetModel,
					"models":         map[string]any{"currentModelId": "fallback-other"},
				}
			case "mismatch_models", "seteffort_mismatch":
				result = map[string]any{"models": map[string]any{"currentModelId": "fallback-other"}}
			case "mismatch_top_level":
				result = map[string]any{"currentModelId": "fallback-other"}
			default:
				return 7
			}
			if err := replyResult(msg.ID, result); err != nil {
				return 8
			}
		case "session/set_mode":
			if err := replyResult(msg.ID, map[string]any{}); err != nil {
				return 9
			}
		case "session/set_config_option":
			if err := replyError(msg.ID, -32602, "unexpected set_config_option in model guard helper"); err != nil {
				return 10
			}
		case "session/prompt":
			if err := replyResult(msg.ID, map[string]any{"stopReason": "end_turn", "text": "ok"}); err != nil {
				return 11
			}
		default:
			return 12
		}
	}
	if err := scanner.Err(); err != nil {
		return 13
	}
	return 0
}

func TestSessionSetModelSilentSubstitutionGuardTriModal(t *testing.T) {
	ctx := context.Background()
	const (
		acpSessionID = "model-guard-sess-1"
		initialModel = "initial-model"
		targetModel  = "target-model"
		fallbackID   = "fallback-other"
	)

	newGuardDriver := func(t *testing.T, scenario string) (*acpStdioDriver, *Worker, string) {
		t.Helper()
		_, _, worktree := newIsolatedEnv(t)
		drvIface, err := newACPStdioDriver(ctx, SessionConfig{
			SessionID:    "s-model-guard-" + scenario,
			WorktreePath: worktree,
			Mode:         "act",
			EngineSpec: config.EngineSpec{
				Command: os.Args[0],
				Env: map[string]string{
					"ACE_MODEL_GUARD_ACP_HELPER": "1",
					"ACE_MODEL_GUARD_SCENARIO":   scenario,
				},
			},
		}, DriverLimits{Clock: config.RealClock{}})
		if err != nil {
			t.Fatalf("newACPStdioDriver(%s): %v", scenario, err)
		}
		d, ok := drvIface.(*acpStdioDriver)
		if !ok {
			t.Fatalf("driver type = %T, want *acpStdioDriver", drvIface)
		}
		t.Cleanup(func() { d.Close() })
		return d, d.worker, worktree
	}

	driverModel := func(t *testing.T, d *acpStdioDriver, acpSID string) *SessionModelsState {
		t.Helper()
		d.mu.Lock()
		defer d.mu.Unlock()
		return cloneSessionModelsState(d.sessModels[acpSID])
	}

	driverConfigs := func(t *testing.T, d *acpStdioDriver, acpSID string) []SessionConfigOption {
		t.Helper()
		d.mu.Lock()
		defer d.mu.Unlock()
		return cloneSessionConfigOptions(d.sessConfigs[acpSID])
	}

	workerMeta := func(t *testing.T, w *Worker, acpSID string) acpSessionMeta {
		t.Helper()
		meta, ok := w.sessionMetaSnapshot(acpSID)
		if !ok {
			t.Fatalf("sessionMetaSnapshot(%s) missing, want recorded worker sessionMeta", acpSID)
		}
		return meta
	}

	newSessionWithModel := func(t *testing.T, d *acpStdioDriver, worktree, scenario, modelID string) error {
		t.Helper()
		sid, err := d.NewSession(ctx, DriverSessionParams{
			SessionID:    "s-model-guard-driver-" + scenario,
			ModelID:      modelID,
			Mode:         "act",
			WorktreePath: worktree,
		})
		if err == nil && sid != acpSessionID {
			t.Fatalf("NewSession(%s) acpSID = %q, want %q", scenario, sid, acpSessionID)
		}
		return err
	}

	newSession := func(t *testing.T, d *acpStdioDriver, worktree, scenario string) error {
		t.Helper()
		return newSessionWithModel(t, d, worktree, scenario, targetModel)
	}

	t.Run("empty_and_null_results_cache_target_model", func(t *testing.T) {
		for _, scenario := range []string{"result_empty", "result_null"} {
			d, w, worktree := newGuardDriver(t, scenario)
			if err := newSession(t, d, worktree, scenario); err != nil {
				t.Fatalf("NewSession(%s) err = %v, want nil", scenario, err)
			}
			meta := workerMeta(t, w, acpSessionID)
			if meta.currentModelID != targetModel {
				t.Fatalf("%s worker currentModelID = %q, want %q", scenario, meta.currentModelID, targetModel)
			}
			if meta.models == nil || meta.models.CurrentModelID != targetModel {
				t.Fatalf("%s worker models = %+v, want CurrentModelID %q", scenario, meta.models, targetModel)
			}
			// {} and null carry no replacement availableModels, so session/new's list survives.
			if len(meta.models.AvailableModels) != 2 ||
				meta.models.AvailableModels[0].ModelID != initialModel ||
				meta.models.AvailableModels[1].ModelID != targetModel {
				t.Fatalf("%s worker availableModels = %+v, want [%s %s]", scenario, meta.models.AvailableModels, initialModel, targetModel)
			}
			got := driverModel(t, d, acpSessionID)
			if got == nil || got.CurrentModelID != targetModel {
				t.Fatalf("%s driver sessModels = %+v, want CurrentModelID %q", scenario, got, targetModel)
			}
		}
	})

	t.Run("models_result_refreshes_cached_models_state", func(t *testing.T) {
		d, w, worktree := newGuardDriver(t, "result_models")
		if err := newSession(t, d, worktree, "result_models"); err != nil {
			t.Fatalf("NewSession(result_models) err = %v, want nil", err)
		}
		meta := workerMeta(t, w, acpSessionID)
		if meta.currentModelID != targetModel {
			t.Fatalf("worker currentModelID = %q, want %q", meta.currentModelID, targetModel)
		}
		if meta.models == nil || meta.models.CurrentModelID != targetModel {
			t.Fatalf("worker models = %+v, want CurrentModelID %q", meta.models, targetModel)
		}
		if len(meta.models.AvailableModels) != 1 || meta.models.AvailableModels[0].ModelID != targetModel {
			t.Fatalf("worker availableModels = %+v, want exactly [%s]", meta.models.AvailableModels, targetModel)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != targetModel ||
			len(got.AvailableModels) != 1 || got.AvailableModels[0].ModelID != targetModel {
			t.Fatalf("driver sessModels = %+v, want refreshed [%s]", got, targetModel)
		}
	})

	t.Run("whitespace_padded_matching_result_succeeds", func(t *testing.T) {
		d, w, worktree := newGuardDriver(t, "result_whitespace_padded")
		if err := newSession(t, d, worktree, "result_whitespace_padded"); err != nil {
			t.Fatalf("NewSession(result_whitespace_padded) err = %v, want nil", err)
		}
		meta := workerMeta(t, w, acpSessionID)
		if meta.currentModelID != targetModel {
			t.Fatalf("worker currentModelID = %q, want trimmed %q", meta.currentModelID, targetModel)
		}
		if meta.models == nil || meta.models.CurrentModelID != targetModel {
			t.Fatalf("worker models = %+v, want CurrentModelID %q", meta.models, targetModel)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != targetModel {
			t.Fatalf("driver sessModels = %+v, want CurrentModelID %q", got, targetModel)
		}
	})

	t.Run("partial_models_result_preserves_available_models", func(t *testing.T) {
		// {"models":{"currentModelId":"target-model"}} omits availableModels, so the
		// session/new advertised list must survive instead of being wiped.
		d, w, worktree := newGuardDriver(t, "models_partial_match")
		if err := newSession(t, d, worktree, "models_partial_match"); err != nil {
			t.Fatalf("NewSession(models_partial_match) err = %v, want nil", err)
		}
		meta := workerMeta(t, w, acpSessionID)
		if meta.currentModelID != targetModel {
			t.Fatalf("worker currentModelID = %q, want %q", meta.currentModelID, targetModel)
		}
		if meta.models == nil || meta.models.CurrentModelID != targetModel {
			t.Fatalf("worker models = %+v, want CurrentModelID %q", meta.models, targetModel)
		}
		if len(meta.models.AvailableModels) != 2 ||
			meta.models.AvailableModels[0].ModelID != initialModel ||
			meta.models.AvailableModels[1].ModelID != targetModel {
			t.Fatalf("worker availableModels = %+v, want preserved [%s %s]", meta.models.AvailableModels, initialModel, targetModel)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != targetModel || len(got.AvailableModels) != 2 {
			t.Fatalf("driver sessModels = %+v, want CurrentModelID %q with preserved availableModels", got, targetModel)
		}
	})

	t.Run("mismatched_reported_model_fails_closed", func(t *testing.T) {
		for _, scenario := range []string{"mismatch_models", "mismatch_top_level"} {
			d, w, worktree := newGuardDriver(t, scenario)
			err := newSession(t, d, worktree, scenario)
			if !errors.Is(err, ErrModelMismatch) {
				t.Fatalf("NewSession(%s) err = %v, want ErrModelMismatch", scenario, err)
			}
			wantMsg := `requested "target-model", engine reported "fallback-other"`
			if err == nil || !strings.Contains(err.Error(), wantMsg) {
				t.Fatalf("NewSession(%s) err text = %v, want substring %q", scenario, err, wantMsg)
			}
			meta := workerMeta(t, w, acpSessionID)
			if meta.currentModelID != fallbackID {
				t.Fatalf("%s worker currentModelID = %q, want engine-reported %q", scenario, meta.currentModelID, fallbackID)
			}
			if meta.models == nil || meta.models.CurrentModelID != fallbackID {
				t.Fatalf("%s worker models = %+v, want CurrentModelID %q", scenario, meta.models, fallbackID)
			}
			// The partial {"models":{"currentModelId":"fallback-other"}} reply carries no
			// availableModels, so the session/new list must survive the mismatch path too.
			if len(meta.models.AvailableModels) != 2 ||
				meta.models.AvailableModels[0].ModelID != initialModel ||
				meta.models.AvailableModels[1].ModelID != targetModel {
				t.Fatalf("%s worker availableModels = %+v, want preserved [%s %s]", scenario, meta.models.AvailableModels, initialModel, targetModel)
			}
			// The driver cache must never claim the requested target model is active, and it
			// must resync to the engine-reported model instead of keeping the stale pre-switch one.
			got := driverModel(t, d, acpSessionID)
			if got == nil {
				t.Fatalf("%s driver sessModels[%s] missing, want resynced cache", scenario, acpSessionID)
			}
			if got.CurrentModelID != fallbackID {
				t.Fatalf("%s driver sessModels.CurrentModelID = %q, want engine-reported %q (not %q or %q)",
					scenario, got.CurrentModelID, fallbackID, initialModel, targetModel)
			}
		}
	})

	t.Run("contradictory_top_level_and_nested_reported_models_fail_closed", func(t *testing.T) {
		// {"currentModelId":"target-model","models":{"currentModelId":"fallback-other"}} must
		// not bypass the guard just because the top-level field echoes the requested model.
		d, w, worktree := newGuardDriver(t, "contradictory")
		err := newSession(t, d, worktree, "contradictory")
		if !errors.Is(err, ErrModelMismatch) {
			t.Fatalf("NewSession(contradictory) err = %v, want ErrModelMismatch", err)
		}
		wantMsg := `requested "target-model", engine reported "fallback-other"`
		if err == nil || !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("NewSession(contradictory) err text = %v, want substring %q", err, wantMsg)
		}
		meta := workerMeta(t, w, acpSessionID)
		if meta.currentModelID != fallbackID {
			t.Fatalf("worker currentModelID = %q, want engine-reported %q", meta.currentModelID, fallbackID)
		}
		if meta.models == nil || meta.models.CurrentModelID != fallbackID {
			t.Fatalf("worker models = %+v, want CurrentModelID %q", meta.models, fallbackID)
		}
		if len(meta.models.AvailableModels) != 2 {
			t.Fatalf("worker availableModels = %+v, want preserved session/new list", meta.models.AvailableModels)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != fallbackID {
			t.Fatalf("driver sessModels = %+v, want CurrentModelID %q", got, fallbackID)
		}
	})

	t.Run("warm_session_mismatch_resyncs_driver_cache_and_clears_stale_config", func(t *testing.T) {
		// A warm session (created with initial-model, stale configOptions CurrentValue) whose
		// live model sync mismatches must resync the driver cache to the engine-reported model
		// and clear the stale configOptions CurrentValue instead of keeping pre-switch state.
		d, w, worktree := newGuardDriver(t, "mismatch_models")
		if err := newSessionWithModel(t, d, worktree, "mismatch_models", initialModel); err != nil {
			t.Fatalf("NewSession(mismatch_models, initial) err = %v, want nil", err)
		}
		if pre := driverModel(t, d, acpSessionID); pre == nil || pre.CurrentModelID != initialModel {
			t.Fatalf("warm driver sessModels = %+v, want CurrentModelID %q", pre, initialModel)
		}
		if opts := driverConfigs(t, d, acpSessionID); len(opts) != 1 || opts[0].CurrentValue != "high" {
			t.Fatalf("warm driver sessConfigs = %+v, want effort CurrentValue %q", opts, "high")
		}

		err := d.syncSessionModelAndMode(ctx, acpSessionID, targetModel, "act", "")
		if !errors.Is(err, ErrModelMismatch) {
			t.Fatalf("syncSessionModelAndMode mismatch err = %v, want ErrModelMismatch", err)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != fallbackID {
			t.Fatalf("driver sessModels after mismatch = %+v, want engine-reported %q (not %q or %q)",
				got, fallbackID, initialModel, targetModel)
		}
		opts := driverConfigs(t, d, acpSessionID)
		if len(opts) != 1 || opts[0].CurrentValue != "" {
			t.Fatalf("driver sessConfigs after mismatch = %+v, want cleared CurrentValue", opts)
		}
		if meta := workerMeta(t, w, acpSessionID); meta.currentModelID != fallbackID {
			t.Fatalf("worker currentModelID = %q, want %q", meta.currentModelID, fallbackID)
		}
	})

	t.Run("set_effort_mismatch_resyncs_driver_cache", func(t *testing.T) {
		d, _, worktree := newGuardDriver(t, "seteffort_mismatch")
		if err := newSessionWithModel(t, d, worktree, "seteffort_mismatch", initialModel); err != nil {
			t.Fatalf("NewSession(seteffort_mismatch, initial) err = %v, want nil", err)
		}
		if pre := driverModel(t, d, acpSessionID); pre == nil || pre.CurrentModelID != initialModel {
			t.Fatalf("warm driver sessModels = %+v, want CurrentModelID %q", pre, initialModel)
		}

		err := d.SetEffort(ctx, acpSessionID, "high")
		if !errors.Is(err, ErrModelMismatch) {
			t.Fatalf("SetEffort mismatch err = %v, want ErrModelMismatch", err)
		}
		got := driverModel(t, d, acpSessionID)
		if got == nil || got.CurrentModelID != fallbackID {
			t.Fatalf("driver sessModels after SetEffort mismatch = %+v, want engine-reported %q (not %q)",
				got, fallbackID, initialModel)
		}
		if len(got.AvailableModels) != 3 || !hasAvailableModel(got.AvailableModels, "initial-model-high") {
			t.Fatalf("driver availableModels after SetEffort mismatch = %+v, want preserved session/new list", got.AvailableModels)
		}
	})
}

func TestSetEffortStepDownAfterModelSwitchStaleConfig(t *testing.T) {
	readCapturedCalls := func(t *testing.T, capFile string) ([]SessionSetModelParams, []SessionSetConfigOptionParams) {
		t.Helper()
		data, err := os.ReadFile(capFile)
		if err != nil {
			t.Fatalf("read capture %s: %v", capFile, err)
		}
		var modelCalls []SessionSetModelParams
		var cfgCalls []SessionSetConfigOptionParams
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var rec staleEffortCaptureRecord
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("unmarshal capture record: %v", err)
			}
			switch rec.Method {
			case "session/set_model":
				var p SessionSetModelParams
				if err := json.Unmarshal(rec.Params, &p); err != nil {
					t.Fatalf("unmarshal set_model params: %v", err)
				}
				modelCalls = append(modelCalls, p)
			case "session/set_config_option":
				var p SessionSetConfigOptionParams
				if err := json.Unmarshal(rec.Params, &p); err != nil {
					t.Fatalf("unmarshal set_config_option params: %v", err)
				}
				cfgCalls = append(cfgCalls, p)
			}
		}
		return modelCalls, cfgCalls
	}

	effortValues := func(calls []SessionSetConfigOptionParams) []string {
		vals := make([]string, len(calls))
		for i, c := range calls {
			vals[i] = c.Value
		}
		return vals
	}

	registerHelperSession := func(t *testing.T, scenario, sid, modelID, effort string) (*WorkerManager, string) {
		t.Helper()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		store, bs := openACPStore(t, base, config.RealClock{})
		seedSessionRow(t, store, sid, worktree, time.Now().Unix())
		capFile := filepath.Join(base, scenario+"-capture.jsonl")

		mgr := NewWorkerManager(WithStore(store), WithBlobStore(bs))
		t.Cleanup(func() {
			mgr.Shutdown(context.Background())
		})

		if err := mgr.RegisterSession(SessionConfig{
			SessionID: sid,
			EngineID:  "stale-effort-helper",
			EngineSpec: config.EngineSpec{
				Command: os.Args[0],
				Env: map[string]string{
					"ACE_STALE_EFFORT_ACP_HELPER": "1",
					"ACE_STALE_EFFORT_SCENARIO":   scenario,
					"ACE_STALE_EFFORT_CAPTURE":    capFile,
				},
			},
			ModelID:      modelID,
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Mode:         "act",
			Effort:       effort,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
		return mgr, capFile
	}

	t.Run("stale_config_steps_down_to_high_and_rejects_non_canonical", func(t *testing.T) {
		ctx := context.Background()
		sid := "s-stale-effort-capped"
		mgr, capFile := registerHelperSession(t, "stale_capped", sid, "model-capped", "xhigh")

		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "hello after model switch",
		})
		if err != nil {
			t.Fatalf("RunTurn failed on stale-config model switch: %v", err)
		}
		if res.AssistantText != "ok" {
			t.Fatalf("AssistantText = %q, want %q", res.AssistantText, "ok")
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort = %q, want %q", gotEffort, "high")
		}

		modelCalls, cfgCalls := readCapturedCalls(t, capFile)
		if len(modelCalls) != 1 || modelCalls[0].ModelID != "model-capped" {
			t.Fatalf("set_model calls = %+v, want [model-capped]", modelCalls)
		}
		if gotVals, wantVals := effortValues(cfgCalls), []string{"xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v", gotVals, wantVals)
		}
		for _, c := range cfgCalls {
			if c.ConfigID != "thought_level" {
				t.Fatalf("configId = %q, want thought_level", c.ConfigID)
			}
		}

		pidBefore := mgr.WorkerPID(sid)
		if pidBefore <= 0 {
			t.Fatalf("WorkerPID = %d, want > 0", pidBefore)
		}

		// P2-3: A second warm turn on the same session must NOT re-send failing "xhigh"
		// because the rejected value was pruned from cached session config options.
		res2, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    2,
			UserPrompt: "warm turn after step-down",
		})
		if err != nil {
			t.Fatalf("warm RunTurn failed: %v", err)
		}
		if res2.AssistantText != "ok" {
			t.Fatalf("warm AssistantText = %q, want %q", res2.AssistantText, "ok")
		}
		if gotPID := mgr.WorkerPID(sid); gotPID != pidBefore {
			t.Fatalf("WorkerPID changed on warm turn: got %d, want %d", gotPID, pidBefore)
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort after warm turn = %q, want %q", gotEffort, "high")
		}
		_, cfgCallsWarm := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCallsWarm), []string{"xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after warm turn = %v, want %v (must not re-send rejected xhigh)", gotVals, wantVals)
		}

		// Repeat UpdateSessionEffort("xhigh") also clamps to cached "high" with 0 extra RPCs.
		if err := mgr.UpdateSessionEffort(ctx, sid, "xhigh"); err != nil {
			t.Fatalf("UpdateSessionEffort(xhigh) repeat failed: %v", err)
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort after repeat xhigh = %q, want %q", gotEffort, "high")
		}
		_, cfgCallsRepeat := readCapturedCalls(t, capFile)
		if gotVals, wantRepeat := effortValues(cfgCallsRepeat), []string{"xhigh", "high"}; !reflect.DeepEqual(gotVals, wantRepeat) {
			t.Fatalf("set_config_option values after repeat xhigh = %v, want %v", gotVals, wantRepeat)
		}

		// Non-canonical invalid effort value must still fail closed with JSON-RPC -32602
		// without mutating ms.cfg.Effort / ms.baselineEffort or poisoning the warm session.
		badErr := mgr.UpdateSessionEffort(ctx, sid, "invalid-effort")
		var rpcErr *RPCError
		if !errors.As(badErr, &rpcErr) || rpcErr.Code != -32602 {
			t.Fatalf("UpdateSessionEffort(invalid-effort) err = %v, want RPCError(-32602)", badErr)
		}
		if gotPID := mgr.WorkerPID(sid); gotPID != pidBefore {
			t.Fatalf("WorkerPID changed after invalid-effort rejection: got %d, want %d", gotPID, pidBefore)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession(%s): %v", sid, gerr)
		}
		ms.mu.Lock()
		gotCfgEffort := ms.cfg.Effort
		gotBaseEffort := ms.baselineEffort
		ms.mu.Unlock()
		if gotCfgEffort != "xhigh" {
			t.Fatalf("ms.cfg.Effort after invalid-effort rejection = %q, want %q", gotCfgEffort, "xhigh")
		}
		if gotBaseEffort != "xhigh" {
			t.Fatalf("ms.baselineEffort after invalid-effort rejection = %q, want %q", gotBaseEffort, "xhigh")
		}
		if gotBase := mgr.SessionBaselineEffort(sid); gotBase != "xhigh" {
			t.Fatalf("SessionBaselineEffort after invalid-effort rejection = %q, want %q", gotBase, "xhigh")
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort after invalid-effort rejection = %q, want %q", gotEffort, "high")
		}
		_, cfgCallsAfterInvalid := readCapturedCalls(t, capFile)
		if len(cfgCallsAfterInvalid) != len(cfgCallsRepeat) {
			t.Fatalf("invalid-effort issued unexpected set_config_option RPC: %+v", cfgCallsAfterInvalid)
		}

		// Subsequent warm RunTurn must succeed cleanly without detaching the warm worker.
		res3, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    3,
			UserPrompt: "warm turn after invalid-effort rejection",
		})
		if err != nil {
			t.Fatalf("warm RunTurn after invalid-effort rejection failed: %v", err)
		}
		if res3.AssistantText != "ok" {
			t.Fatalf("warm AssistantText after invalid-effort rejection = %q, want %q", res3.AssistantText, "ok")
		}
		if gotPID := mgr.WorkerPID(sid); gotPID != pidBefore {
			t.Fatalf("WorkerPID changed on warm turn after invalid-effort rejection: got %d, want %d", gotPID, pidBefore)
		}
		if mgr.SessionNewCount() != 1 {
			t.Fatalf("SessionNewCount after invalid-effort rejection = %d, want 1", mgr.SessionNewCount())
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort after Turn 3 = %q, want %q", gotEffort, "high")
		}
		_, cfgCallsTurn3 := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCallsTurn3), []string{"xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after Turn 3 = %v, want %v", gotVals, wantVals)
		}
	})

	t.Run("model_switch_without_config_update_invalidates_stale_current_value", func(t *testing.T) {
		ctx := context.Background()

		// session/new starts on model-full with currentValue="high"; set_model switches to
		// model-capped without emitting config_option_update, and model-capped rejects BOTH
		// "xhigh" and "high" while accepting "medium". SetEffort("xhigh") must NOT short-circuit
		// on stale CurrentValue=="high": it must try "high", step down to "medium", and report "medium".
		sidXHigh := "s-stale-curval-xhigh"
		mgrXHigh, capXHigh := registerHelperSession(t, "stale_init_high_reject_high", sidXHigh, "model-capped", "xhigh")
		if _, err := mgrXHigh.RunTurn(ctx, TurnRequest{
			SessionID:  sidXHigh,
			TurnSeq:    1,
			UserPrompt: "step down past stale high",
		}); err != nil {
			t.Fatalf("RunTurn(xhigh) failed: %v", err)
		}
		if gotEffort := mgrXHigh.CurrentSessionEffort(sidXHigh); gotEffort != "medium" {
			t.Fatalf("CurrentSessionEffort = %q, want %q", gotEffort, "medium")
		}
		modelCalls, cfgCalls := readCapturedCalls(t, capXHigh)
		if len(modelCalls) != 1 || modelCalls[0].ModelID != "model-capped" {
			t.Fatalf("set_model calls = %+v, want [model-capped]", modelCalls)
		}
		if gotVals, wantVals := effortValues(cfgCalls), []string{"xhigh", "high", "medium"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v", gotVals, wantVals)
		}
		// Warm Turn 2 must not re-send pruned "xhigh" or "high".
		if _, err := mgrXHigh.RunTurn(ctx, TurnRequest{
			SessionID:  sidXHigh,
			TurnSeq:    2,
			UserPrompt: "warm turn after double step-down",
		}); err != nil {
			t.Fatalf("warm RunTurn(xhigh) failed: %v", err)
		}
		_, cfgCallsWarm := readCapturedCalls(t, capXHigh)
		if gotVals, wantVals := effortValues(cfgCallsWarm), []string{"xhigh", "high", "medium"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after warm turn = %v, want %v", gotVals, wantVals)
		}

		// SetEffort("high") after model switch without config_option_update must actually
		// send session/set_config_option("high") rather than short-circuiting on invalidated CurrentValue.
		sidHighAccept := "s-stale-curval-high-accept"
		mgrHighAccept, capHighAccept := registerHelperSession(t, "stale_init_high_accept_high", sidHighAccept, "model-capped", "high")
		if _, err := mgrHighAccept.RunTurn(ctx, TurnRequest{
			SessionID:  sidHighAccept,
			TurnSeq:    1,
			UserPrompt: "set high after invalidated current value",
		}); err != nil {
			t.Fatalf("RunTurn(high accept) failed: %v", err)
		}
		if gotEffort := mgrHighAccept.CurrentSessionEffort(sidHighAccept); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort(high accept) = %q, want %q", gotEffort, "high")
		}
		_, cfgHighAccept := readCapturedCalls(t, capHighAccept)
		if gotVals, wantVals := effortValues(cfgHighAccept), []string{"high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values (high accept) = %v, want %v", gotVals, wantVals)
		}

		// When model-capped also rejects "high", SetEffort("high") sends "high" then steps down to "medium".
		sidHighReject := "s-stale-curval-high-reject"
		mgrHighReject, capHighReject := registerHelperSession(t, "stale_init_high_reject_high", sidHighReject, "model-capped", "high")
		if _, err := mgrHighReject.RunTurn(ctx, TurnRequest{
			SessionID:  sidHighReject,
			TurnSeq:    1,
			UserPrompt: "set high rejected after model switch",
		}); err != nil {
			t.Fatalf("RunTurn(high reject) failed: %v", err)
		}
		if gotEffort := mgrHighReject.CurrentSessionEffort(sidHighReject); gotEffort != "medium" {
			t.Fatalf("CurrentSessionEffort(high reject) = %q, want %q", gotEffort, "medium")
		}
		_, cfgHighReject := readCapturedCalls(t, capHighReject)
		if gotVals, wantVals := effortValues(cfgHighReject), []string{"high", "medium"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values (high reject) = %v, want %v", gotVals, wantVals)
		}
	})

	t.Run("config_option_update_during_set_model_avoids_32602", func(t *testing.T) {
		ctx := context.Background()
		sid := "s-sync-meta-capped"
		mgr, capFile := registerHelperSession(t, "emit_update_on_set_model", sid, "model-capped", "xhigh")

		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "hello with config_option_update",
		}); err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "high" {
			t.Fatalf("CurrentSessionEffort = %q, want %q", gotEffort, "high")
		}
		_, cfgCalls := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCalls), []string{"high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v (must clamp before wire)", gotVals, wantVals)
		}

		// Fresh CurrentValue ("medium") delivered via config_option_update during set_model
		// must be preserved (not cleared), so requesting "medium" issues 0 set_config_option RPCs.
		sidMed := "s-sync-meta-capped-med"
		mgrMed, capMed := registerHelperSession(t, "emit_update_on_set_model", sidMed, "model-capped", "medium")
		if _, err := mgrMed.RunTurn(ctx, TurnRequest{
			SessionID:  sidMed,
			TurnSeq:    1,
			UserPrompt: "already medium via config_option_update",
		}); err != nil {
			t.Fatalf("RunTurn(medium) failed: %v", err)
		}
		if gotEffort := mgrMed.CurrentSessionEffort(sidMed); gotEffort != "medium" {
			t.Fatalf("CurrentSessionEffort(medium) = %q, want %q", gotEffort, "medium")
		}
		_, cfgMed := readCapturedCalls(t, capMed)
		if len(cfgMed) != 0 {
			t.Fatalf("set_config_option calls = %+v, want 0 when config_option_update already set medium", cfgMed)
		}
	})

	t.Run("async_config_option_update_during_stepdown_skips_unadvertised", func(t *testing.T) {
		ctx := context.Background()
		sid := "s-async-update-stepdown"
		mgr, capFile := registerHelperSession(t, "async_update_on_32602", sid, "model-capped", "xhigh")

		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "hello with async update",
		}); err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if gotEffort := mgr.CurrentSessionEffort(sid); gotEffort != "medium" {
			t.Fatalf("CurrentSessionEffort = %q, want %q", gotEffort, "medium")
		}
		_, cfgCalls := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCalls), []string{"xhigh", "medium"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v", gotVals, wantVals)
		}
	})

	t.Run("fixed_effort_model_all_rungs_32602_stays_usable", func(t *testing.T) {
		ctx := context.Background()
		sid := "s-fixed-effort-usable"
		mgr, capFile := registerHelperSession(t, "fixed_effort", sid, "fixed-effort-model", "xhigh")

		// Before Turn 1 (no live driver attached), CurrentSessionEffort falls back to configured effort.
		if gotCold := mgr.CurrentSessionEffort(sid); gotCold != "xhigh" {
			t.Fatalf("cold CurrentSessionEffort = %q, want %q", gotCold, "xhigh")
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "hello fixed effort",
		})
		if err != nil {
			t.Fatalf("RunTurn failed on fixed-effort model: %v", err)
		}
		if res.AssistantText != "ok" {
			t.Fatalf("AssistantText = %q, want %q", res.AssistantText, "ok")
		}
		_, cfgCalls := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCalls), []string{"xhigh", "high", "medium", "low"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v", gotVals, wantVals)
		}

		// P2-2: Live driver CurrentEffort and WorkerManager.CurrentSessionEffort must not
		// falsely report the rejected "xhigh" effort after every canonical rung fails with -32602.
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession(%s): %v", sid, gerr)
		}
		ms.mu.Lock()
		drv := ms.driver
		acpSID := ms.acpSessionID
		ms.mu.Unlock()
		ei, ok := drv.(EffortInspector)
		if !ok {
			t.Fatalf("driver does not implement EffortInspector")
		}
		if gotLive := ei.CurrentEffort(acpSID); gotLive != "" {
			t.Fatalf("driver.CurrentEffort = %q, want %q", gotLive, "")
		}
		if gotCur := mgr.CurrentSessionEffort(sid); gotCur != "" {
			t.Fatalf("CurrentSessionEffort = %q, want %q", gotCur, "")
		}

		// Warm Turn 2 must not re-send the pruned failing RPCs.
		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    2,
			UserPrompt: "warm turn fixed effort",
		}); err != nil {
			t.Fatalf("warm RunTurn failed on fixed-effort model: %v", err)
		}
		if gotCurWarm := mgr.CurrentSessionEffort(sid); gotCurWarm != "" {
			t.Fatalf("CurrentSessionEffort after warm turn = %q, want %q", gotCurWarm, "")
		}
		_, cfgCallsWarm := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCallsWarm), []string{"xhigh", "high", "medium", "low"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after warm turn = %v, want %v (must not re-send pruned rungs)", gotVals, wantVals)
		}

		// With no static SessionConfig.Effort and EffortOverride="xhigh", CurrentSessionEffort
		// and SessionBaselineEffort both report "" and warm Turn 2 sends zero extra RPCs.
		sidOverride := "s-fixed-effort-override"
		mgrOv, capOv := registerHelperSession(t, "fixed_effort", sidOverride, "fixed-effort-model", "")
		if _, err := mgrOv.RunTurn(ctx, TurnRequest{
			SessionID:      sidOverride,
			TurnSeq:        1,
			UserPrompt:     "fixed effort via override",
			EffortOverride: "xhigh",
		}); err != nil {
			t.Fatalf("RunTurn(override) failed on fixed-effort model: %v", err)
		}
		if gotEffort := mgrOv.CurrentSessionEffort(sidOverride); gotEffort != "" {
			t.Fatalf("CurrentSessionEffort(override) = %q, want %q", gotEffort, "")
		}
		if gotBase := mgrOv.SessionBaselineEffort(sidOverride); gotBase != "" {
			t.Fatalf("SessionBaselineEffort(override) = %q, want %q", gotBase, "")
		}
		if _, err := mgrOv.RunTurn(ctx, TurnRequest{
			SessionID:      sidOverride,
			TurnSeq:        2,
			UserPrompt:     "warm turn fixed effort via override",
			EffortOverride: "xhigh",
		}); err != nil {
			t.Fatalf("warm RunTurn(override) failed on fixed-effort model: %v", err)
		}
		_, cfgOv := readCapturedCalls(t, capOv)
		if gotVals, wantVals := effortValues(cfgOv), []string{"xhigh", "high", "medium", "low"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values (override) = %v, want %v", gotVals, wantVals)
		}
	})

	t.Run("non_32602_error_on_stepdown_returned_immediately", func(t *testing.T) {
		ctx := context.Background()
		sid := "s-stepdown-internal-err"
		mgr, capFile := registerHelperSession(t, "internal_err_on_high", sid, "error-on-high-model", "medium")

		if _, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "warm session at medium",
		}); err != nil {
			t.Fatalf("warm RunTurn failed: %v", err)
		}
		pidBefore := mgr.WorkerPID(sid)
		if pidBefore <= 0 {
			t.Fatalf("WorkerPID = %d, want > 0", pidBefore)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession(%s): %v", sid, gerr)
		}
		assertPriorMedium := func(label string) {
			t.Helper()
			ms.mu.Lock()
			gotCfg := ms.cfg.Effort
			gotBase := ms.baselineEffort
			ms.mu.Unlock()
			if gotCfg != "medium" {
				t.Fatalf("%s: ms.cfg.Effort = %q, want %q", label, gotCfg, "medium")
			}
			if gotBase != "medium" {
				t.Fatalf("%s: ms.baselineEffort = %q, want %q", label, gotBase, "medium")
			}
			if gotMgrBase := mgr.SessionBaselineEffort(sid); gotMgrBase != "medium" {
				t.Fatalf("%s: SessionBaselineEffort = %q, want %q", label, gotMgrBase, "medium")
			}
			if gotCur := mgr.CurrentSessionEffort(sid); gotCur != "medium" {
				t.Fatalf("%s: CurrentSessionEffort = %q, want %q", label, gotCur, "medium")
			}
			if gotPID := mgr.WorkerPID(sid); gotPID != pidBefore {
				t.Fatalf("%s: WorkerPID = %d, want %d", label, gotPID, pidBefore)
			}
		}
		assertPriorMedium("after warm Turn 1")

		err := mgr.UpdateSessionEffort(ctx, sid, "xhigh")
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32603 {
			t.Fatalf("UpdateSessionEffort(xhigh) err = %v, want RPCError(-32603)", err)
		}
		assertPriorMedium("after -32603 failure")
		_, cfgCalls := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCalls), []string{"medium", "xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values = %v, want %v (must stop on non--32602)", gotVals, wantVals)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if cerr := mgr.UpdateSessionEffort(canceledCtx, sid, "xhigh"); !errors.Is(cerr, context.Canceled) {
			t.Fatalf("UpdateSessionEffort(canceled) err = %v, want context.Canceled", cerr)
		}
		assertPriorMedium("after context.Canceled failure")
		_, cfgCallsAfterCancel := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCallsAfterCancel), []string{"medium", "xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after cancel = %v, want %v", gotVals, wantVals)
		}

		// Warm Turn 2 continues cleanly at prior valid effort "medium" with 0 extra RPCs.
		res2, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    2,
			UserPrompt: "warm turn after failed effort updates",
		})
		if err != nil {
			t.Fatalf("warm RunTurn after failed effort updates failed: %v", err)
		}
		if res2.AssistantText != "ok" {
			t.Fatalf("warm AssistantText = %q, want %q", res2.AssistantText, "ok")
		}
		if mgr.SessionNewCount() != 1 {
			t.Fatalf("SessionNewCount = %d, want 1", mgr.SessionNewCount())
		}
		assertPriorMedium("after warm Turn 2")
		_, cfgCallsWarm := readCapturedCalls(t, capFile)
		if gotVals, wantVals := effortValues(cfgCallsWarm), []string{"medium", "xhigh", "high"}; !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("set_config_option values after warm Turn 2 = %v, want %v", gotVals, wantVals)
		}
	})
}

type testOpenAIHookClock struct {
	*config.FakeClock
	onAfter func(d time.Duration)
}

func (c *testOpenAIHookClock) After(d time.Duration) <-chan time.Time {
	ch := c.FakeClock.After(d)
	if c.onAfter != nil {
		c.onAfter(d)
	}
	return ch
}

type capturedOpenAIReq struct {
	AuthHeader      string
	SessionIDHeader string
	Model           string
	MaxTokens       int
	ReasoningEffort string
	HasEffortKey    bool
	ToolChoice      string
	Tools           []openAIToolDef
	Messages        []map[string]json.RawMessage
}

func decodeCapturedOpenAIReq(t *testing.T, r *http.Request) capturedOpenAIReq {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		t.Errorf("decode openai_http request JSON: %v", err)
	}
	if cerr := r.Body.Close(); cerr != nil {
		t.Errorf("close openai_http request body: %v", cerr)
	}
	out := capturedOpenAIReq{
		AuthHeader:      r.Header.Get("Authorization"),
		SessionIDHeader: r.Header.Get("x-session-id"),
	}
	if b, ok := raw["model"]; ok {
		if err := json.Unmarshal(b, &out.Model); err != nil {
			t.Errorf("unmarshal model: %v", err)
		}
	}
	if b, ok := raw["max_tokens"]; ok {
		if err := json.Unmarshal(b, &out.MaxTokens); err != nil {
			t.Errorf("unmarshal max_tokens: %v", err)
		}
	}
	if b, ok := raw["reasoning_effort"]; ok {
		out.HasEffortKey = true
		if err := json.Unmarshal(b, &out.ReasoningEffort); err != nil {
			t.Errorf("unmarshal reasoning_effort: %v", err)
		}
	}
	if b, ok := raw["tool_choice"]; ok {
		if err := json.Unmarshal(b, &out.ToolChoice); err != nil {
			t.Errorf("unmarshal tool_choice: %v", err)
		}
	}
	if b, ok := raw["tools"]; ok {
		if err := json.Unmarshal(b, &out.Tools); err != nil {
			t.Errorf("unmarshal tools: %v", err)
		}
	}
	if b, ok := raw["messages"]; ok {
		if err := json.Unmarshal(b, &out.Messages); err != nil {
			t.Errorf("unmarshal messages: %v", err)
		}
	}
	return out
}

func writeOpenAISSEChunk(t *testing.T, w http.ResponseWriter, flusher http.Flusher, payload any) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Errorf("marshal SSE payload: %v", err)
		return
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		t.Errorf("write SSE chunk: %v", err)
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func writeOpenAISSEDone(t *testing.T, w http.ResponseWriter, flusher http.Flusher) {
	t.Helper()
	if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Errorf("write SSE [DONE]: %v", err)
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func mustUnmarshalJSONString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal JSON string %s: %v", string(raw), err)
	}
	return s
}

type recordedUsageEntry struct {
	Bucket string
	Usage  quota.DetailedUsage
}

type recordingQuotaUsageStore struct {
	mu      sync.Mutex
	entries []recordedUsageEntry
	byHour  map[string]map[int64]quota.DetailedUsage
}

func newRecordingQuotaUsageStore() *recordingQuotaUsageStore {
	return &recordingQuotaUsageStore{
		byHour: make(map[string]map[int64]quota.DetailedUsage),
	}
}

func (s *recordingQuotaUsageStore) AddHourlyUsage(_ context.Context, bucket string, hourUnix int64, delta quota.DetailedUsage, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, recordedUsageEntry{Bucket: bucket, Usage: delta})
	hours := s.byHour[bucket]
	if hours == nil {
		hours = make(map[int64]quota.DetailedUsage)
		s.byHour[bucket] = hours
	}
	cur := hours[hourUnix]
	cur.Requests += delta.Requests
	cur.UncachedInputTokens += delta.UncachedInputTokens
	cur.CachedInputTokens += delta.CachedInputTokens
	cur.OutputTokens += delta.OutputTokens
	cur.ReasoningTokens += delta.ReasoningTokens
	cur.EstimatedUSD += delta.EstimatedUSD
	hours[hourUnix] = cur
	return nil
}

func (s *recordingQuotaUsageStore) QueryUsageWindow(_ context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (quota.DetailedUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total quota.DetailedUsage
	for h, u := range s.byHour[bucket] {
		if h >= sinceHourUnix && h < untilHourUnix {
			total.Requests += u.Requests
			total.UncachedInputTokens += u.UncachedInputTokens
			total.CachedInputTokens += u.CachedInputTokens
			total.OutputTokens += u.OutputTokens
			total.ReasoningTokens += u.ReasoningTokens
			total.EstimatedUSD += u.EstimatedUSD
		}
	}
	return total, nil
}

func (s *recordingQuotaUsageStore) SnapshotEntries() []recordedUsageEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedUsageEntry(nil), s.entries...)
}

type stubControlledSubprocDriver struct {
	pid      int
	clock    config.Clock
	onPrompt func(ctx context.Context, providerSID string) (SessionPromptResult, error)
	mu       sync.Mutex
	lastUsed time.Time
	closed   bool
}

func (d *stubControlledSubprocDriver) PID() int { return d.pid }
func (d *stubControlledSubprocDriver) Alive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed
}
func (d *stubControlledSubprocDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *stubControlledSubprocDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *stubControlledSubprocDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.Touch()
	return "sub-sid-" + p.SessionID, nil
}
func (d *stubControlledSubprocDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.Touch()
	return p.ProviderSessionID, nil
}
func (d *stubControlledSubprocDriver) ForkSession(_ context.Context, _ DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}
func (d *stubControlledSubprocDriver) Prompt(ctx context.Context, providerSID string, _ []PromptContentBlock) (SessionPromptResult, error) {
	d.Touch()
	if d.onPrompt != nil {
		return d.onPrompt(ctx, providerSID)
	}
	return SessionPromptResult{Text: "subproc-ok", StopReason: "end_turn"}, nil
}
func (d *stubControlledSubprocDriver) Steer(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (d *stubControlledSubprocDriver) CancelSession(_ string) error { return nil }
func (d *stubControlledSubprocDriver) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
}

func TestOpenAIHTTPDriverSSEStreamingToolLoopAndReasoningPurge(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	ctx := context.Background()

	keyFile := filepath.Join(base, "api.key")
	if err := os.WriteFile(keyFile, []byte("key-v1\n"), 0o600); err != nil {
		t.Fatalf("write api_key_file v1: %v", err)
	}
	stat1, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("stat api_key_file v1: %v", err)
	}

	largeText := strings.Repeat("L", 72*1024)
	var reqMu sync.Mutex
	var reqs []capturedOpenAIReq
	var callIdx atomic.Int32
	var step2SnapTools int
	var step2LastFailed bool
	var step2EditedApp bool
	var step3LastFailed bool
	var mgr *WorkerManager
	sid := "s-openai-loop-1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		reqMu.Lock()
		reqs = append(reqs, creq)
		reqMu.Unlock()
		n := callIdx.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch n {
		case 1:
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": "step1-thought-part1 "}}},
			})
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": "step1-thought-part2", "content": largeText}}},
			})
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"tool_calls": []any{
						map[string]any{"index": 0, "id": "call_edit_1", "type": "function", "function": map[string]any{"name": "ace_", "arguments": "{\"path\":\"src/"}},
						map[string]any{"index": 1, "id": "call_exec_2", "type": "function", "function": map[string]any{"name": "ace_exec", "arguments": ""}},
					},
				}}},
			})
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"tool_calls": []any{
						map[string]any{"index": 0, "function": map[string]any{"name": "edit", "arguments": "app.go\"}"}},
					},
				}, "finish_reason": "tool_calls"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		case 2:
			s2Failed := mgr.LastToolFailed(sid)
			s2Tools := 0
			if snap, ok := mgr.ActiveTurnSnapshot(sid); ok {
				s2Tools = len(snap.ToolCalls)
			}
			s2Edited := false
			if ms, gerr := mgr.getSession(sid); gerr == nil {
				ms.mu.Lock()
				_, s2Edited = ms.dirtyEditedPaths["src/app.go"]
				ms.mu.Unlock()
			}
			reqMu.Lock()
			step2LastFailed = s2Failed
			step2SnapTools = s2Tools
			step2EditedApp = s2Edited
			reqMu.Unlock()
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"reasoning_content": "step2-thought",
					"tool_calls":        []any{map[string]any{"index": 0, "id": "call_sh_3", "type": "function", "function": map[string]any{"name": "ace_shell", "arguments": "{\"cmd\":\"go test\"}"}}},
				}, "finish_reason": "tool_calls"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		case 3:
			s3Failed := mgr.LastToolFailed(sid)
			reqMu.Lock()
			step3LastFailed = s3Failed
			reqMu.Unlock()
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"reasoning_content": "step3-thought",
					"content":           "<plan>\n1. Apply patch\n2. Verify\n</plan>\nAll done.",
				}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		default:
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "ok-followup"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}
	}))
	defer srv.Close()

	var planRecorded atomic.Int32
	var execArgsMu sync.Mutex
	var recordedExecArgs string

	mgr = NewWorkerManager(
		WithClock(fc),
		WithOpenAIHTTPClient(srv.Client()),
		WithPlanRecorder(func(sessionID string) bool {
			if sessionID == sid {
				planRecorded.Add(1)
				return true
			}
			return false
		}),
		WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, rawArgs json.RawMessage) (mcp.CallToolResult, error) {
			switch toolName {
			case "ace_edit":
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "edited src/app.go"}}}, nil
			case "ace_exec":
				execArgsMu.Lock()
				recordedExecArgs = string(rawArgs)
				execArgsMu.Unlock()
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "exec failed"}}, IsError: true}, nil
			case "ace_shell":
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "tests passed"}}}, nil
			default:
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "unexpected tool"}}, IsError: true}, nil
			}
		}),
	)
	defer mgr.Shutdown(ctx)

	prof := defaultProfile()
	prof.EnginePassthrough.ReasoningTraceMode = "purge_on_user_turn"
	specWithEffort := config.EngineSpec{
		Kind:                    OpenAIHTTPDriverKind,
		Endpoint:                srv.URL + "/v1",
		APIKeyFile:              keyFile,
		SessionIDHeader:         "x-session-id",
		DefaultMaxTokens:        12345,
		ReadOnlyMaxTokens:       4321,
		SupportsReasoningEffort: true,
	}
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "openai-effort",
		EngineSpec:   specWithEffort,
		ModelID:      "test-model-a",
		RoleID:       config.RoleImplementer,
		Profile:      prof,
		WorktreePath: worktree,
		StaticPrefix: "SYSTEM-PREFIX-V1",
		Mode:         "act",
		Effort:       "high",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession %s: %v", sid, err)
	}
	res1, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "inspect screenshot and edit",
		Images:     []PromptContentBlock{{Type: "image", MIMEType: "image/png", Data: "iVBORw0KGgo="}},
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if !strings.Contains(res1.AssistantText, largeText) || !strings.Contains(res1.AssistantText, "<plan>") {
		t.Fatalf("Turn 1 AssistantText missing >70KiB content or <plan> (len=%d)", len(res1.AssistantText))
	}
	if res1.ToolCalls != 3 || res1.Trace == nil || len(res1.Trace.ToolCalls) != 3 {
		t.Fatalf("Turn 1 tool calls = %d trace=%+v, want 3", res1.ToolCalls, res1.Trace)
	}
	if planRecorded.Load() != 1 {
		t.Fatalf("planRecorded = %d, want 1", planRecorded.Load())
	}
	execArgsMu.Lock()
	gotExecArgs := recordedExecArgs
	execArgsMu.Unlock()
	if gotExecArgs != "{}" {
		t.Fatalf("ace_exec empty args normalized to %q, want %q", gotExecArgs, "{}")
	}
	reqMu.Lock()
	gotStep2Failed, gotStep2Edited, gotStep2Snap, gotStep3Failed := step2LastFailed, step2EditedApp, step2SnapTools, step3LastFailed
	reqMu.Unlock()
	if !gotStep2Failed || !gotStep2Edited || gotStep2Snap != 2 || gotStep3Failed {
		t.Fatalf("post-tool bookkeeping mismatch: step2LastFailed=%v step2EditedApp=%v step2SnapTools=%d step3LastFailed=%v",
			gotStep2Failed, gotStep2Edited, gotStep2Snap, gotStep3Failed)
	}

	// Reload api_key_file via mtime change (same size) and switch to ask_plan for ReadOnlyMaxTokens.
	if err := os.WriteFile(keyFile, []byte("key-v2\n"), 0o600); err != nil {
		t.Fatalf("write api_key_file v2: %v", err)
	}
	bumped := stat1.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(keyFile, bumped, bumped); err != nil {
		t.Fatalf("chtimes api_key_file v2: %v", err)
	}
	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode ask_plan: %v", err)
	}
	res2, err := mgr.RunTurn(ctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    2,
		UserPrompt: "follow-up read-only turn",
	})
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if res2.ACPSessionID != res1.ACPSessionID {
		t.Fatalf("sticky provider SID changed: %q -> %q", res1.ACPSessionID, res2.ACPSessionID)
	}

	// Second session with SupportsReasoningEffort=false must omit reasoning_effort entirely.
	specNoEffort := specWithEffort
	specNoEffort.SupportsReasoningEffort = false
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    "s-openai-no-effort",
		EngineID:     "openai-no-effort",
		EngineSpec:   specNoEffort,
		ModelID:      "test-model-b",
		RoleID:       config.RoleReviewer,
		Profile:      prof,
		WorktreePath: worktree,
		Mode:         "ask_plan",
		Effort:       "xhigh",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession no-effort: %v", err)
	}
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-no-effort", TurnSeq: 1, UserPrompt: "check no effort"}); err != nil {
		t.Fatalf("no-effort RunTurn failed: %v", err)
	}

	reqMu.Lock()
	gotReqs := append([]capturedOpenAIReq(nil), reqs...)
	reqMu.Unlock()
	if len(gotReqs) != 5 {
		t.Fatalf("captured HTTP requests = %d, want 5", len(gotReqs))
	}
	// Request 0: Bearer key-v1, sticky x-session-id, DefaultMaxTokens, reasoning_effort="high", multimodal image_url.
	if gotReqs[0].AuthHeader != "Bearer key-v1" || gotReqs[0].SessionIDHeader != res1.ACPSessionID ||
		gotReqs[0].MaxTokens != 12345 || !gotReqs[0].HasEffortKey || gotReqs[0].ReasoningEffort != "high" {
		t.Fatalf("req[0] mismatch: %+v", gotReqs[0])
	}
	var userParts []openAIContentPart
	if err := json.Unmarshal(gotReqs[0].Messages[1]["content"], &userParts); err != nil {
		t.Fatalf("unmarshal multimodal content parts: %v", err)
	}
	if len(userParts) != 2 || userParts[1].Type != "image_url" || userParts[1].ImageURL == nil || userParts[1].ImageURL.URL != "data:image/png;base64,iVBORw0KGgo=" {
		t.Fatalf("multimodal content parts = %+v, want text + data:image/png;base64,...", userParts)
	}
	// Request 1 & 2 (within Turn 1): reasoning_content preserved on prior assistant messages and empty args normalized to "{}".
	if gotR := mustUnmarshalJSONString(t, gotReqs[1].Messages[2]["reasoning_content"]); gotR != "step1-thought-part1 step1-thought-part2" {
		t.Fatalf("req[1] assistant reasoning_content = %q, want preserved", gotR)
	}
	var tcWire []openAIToolCall
	if err := json.Unmarshal(gotReqs[1].Messages[2]["tool_calls"], &tcWire); err != nil {
		t.Fatalf("unmarshal req[1] tool_calls: %v", err)
	}
	if len(tcWire) != 2 || tcWire[0].Function.Name != "ace_edit" || tcWire[1].Function.Arguments != "{}" {
		t.Fatalf("req[1] tool_calls = %+v, want ace_edit + normalized {}", tcWire)
	}
	if gotR2 := mustUnmarshalJSONString(t, gotReqs[2].Messages[5]["reasoning_content"]); gotR2 != "step2-thought" {
		t.Fatalf("req[2] assistant reasoning_content = %q, want step2-thought", gotR2)
	}
	if gotR1Still := mustUnmarshalJSONString(t, gotReqs[2].Messages[2]["reasoning_content"]); gotR1Still != "step1-thought-part1 step1-thought-part2" {
		t.Fatalf("req[2] earlier Turn 1 assistant reasoning_content = %q, want still preserved", gotR1Still)
	}
	// Request 3 (Turn 2): reloaded key-v2, same x-session-id, ReadOnlyMaxTokens=4321, ALL prior assistant reasoning_content purged!
	if gotReqs[3].AuthHeader != "Bearer key-v2" || gotReqs[3].SessionIDHeader != res1.ACPSessionID || gotReqs[3].MaxTokens != 4321 {
		t.Fatalf("req[3] mismatch: auth=%q sid=%q maxTokens=%d", gotReqs[3].AuthHeader, gotReqs[3].SessionIDHeader, gotReqs[3].MaxTokens)
	}
	purgedAssts := 0
	for i, msg := range gotReqs[3].Messages {
		if mustUnmarshalJSONString(t, msg["role"]) == "assistant" {
			purgedAssts++
			if _, hasReasoning := msg["reasoning_content"]; hasReasoning {
				t.Fatalf("Turn 2 req[3] messages[%d] still has reasoning_content=%s; expected purge_on_user_turn", i, string(msg["reasoning_content"]))
			}
		}
	}
	if purgedAssts != 3 {
		t.Fatalf("Turn 2 prior assistant count = %d, want 3", purgedAssts)
	}
	// Request 4 (no-effort session): reasoning_effort omitted, ReadOnlyMaxTokens=4321.
	if gotReqs[4].HasEffortKey || gotReqs[4].MaxTokens != 4321 || gotReqs[4].AuthHeader != "Bearer key-v2" {
		t.Fatalf("req[4] no-effort mismatch: hasEffort=%v maxTokens=%d auth=%q", gotReqs[4].HasEffortKey, gotReqs[4].MaxTokens, gotReqs[4].AuthHeader)
	}
}

func TestOpenAIHTTPDriverParallelReadOnlyBatchOrderAndSerialFallback(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 10, 30, 0, 0, time.UTC))
	ctx := context.Background()

	t.Run("parallel_readonly_preserves_exact_tool_call_order", func(t *testing.T) {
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
							map[string]any{"index": 0, "id": "call_par_0", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": "{\"path\":\"a.go\"}"}},
							map[string]any{"index": 1, "id": "call_par_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": "{\"path\":\"b.go\"}"}},
							map[string]any{"index": 2, "id": "call_par_2", "type": "function", "function": map[string]any{"name": "ace_shell", "arguments": "{\"cmd\":\"git status\"}"}},
						},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "parallel-done"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		started0 := make(chan struct{})
		started1 := make(chan struct{})
		done2 := make(chan struct{})
		done1 := make(chan struct{})
		var compMu sync.Mutex
		var completionOrder []string

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(tctx context.Context, _, _, toolName string, rawArgs json.RawMessage) (mcp.CallToolResult, error) {
				switch {
				case toolName == "ace_read" && strings.Contains(string(rawArgs), "a.go"):
					close(started0)
					select {
					case <-done1:
					case <-tctx.Done():
						return mcp.CallToolResult{}, tctx.Err()
					}
					compMu.Lock()
					completionOrder = append(completionOrder, "call_par_0")
					compMu.Unlock()
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "result-0"}}}, nil
				case toolName == "ace_read" && strings.Contains(string(rawArgs), "b.go"):
					close(started1)
					select {
					case <-done2:
					case <-tctx.Done():
						return mcp.CallToolResult{}, tctx.Err()
					}
					compMu.Lock()
					completionOrder = append(completionOrder, "call_par_1")
					compMu.Unlock()
					close(done1)
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "result-1"}}}, nil
				case toolName == "ace_shell":
					for _, ch := range []chan struct{}{started0, started1} {
						select {
						case <-ch:
						case <-tctx.Done():
							return mcp.CallToolResult{}, tctx.Err()
						}
					}
					compMu.Lock()
					completionOrder = append(completionOrder, "call_par_2")
					compMu.Unlock()
					close(done2)
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "result-2"}}}, nil
				default:
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "unexpected"}}, IsError: true}, nil
				}
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-openai-par",
			EngineID:     "openai-par",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-par",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "ask_plan",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession parallel: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-par", TurnSeq: 1, UserPrompt: "read in parallel"})
		if err != nil {
			t.Fatalf("parallel RunTurn failed: %v", err)
		}
		if res.AssistantText != "parallel-done" || res.ToolCalls != 3 {
			t.Fatalf("parallel TurnResult = (%q, tools=%d), want (parallel-done, 3)", res.AssistantText, res.ToolCalls)
		}
		compMu.Lock()
		gotOrder := append([]string(nil), completionOrder...)
		compMu.Unlock()
		wantComp := []string{"call_par_2", "call_par_1", "call_par_0"}
		if !reflect.DeepEqual(gotOrder, wantComp) {
			t.Fatalf("completion order = %v, want %v (proving concurrent out-of-order finish)", gotOrder, wantComp)
		}

		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 2 {
			t.Fatalf("parallel HTTP calls = %d, want 2", len(gotReqs))
		}
		var toolIDs, toolContents []string
		for _, m := range gotReqs[1].Messages {
			if mustUnmarshalJSONString(t, m["role"]) == "tool" {
				toolIDs = append(toolIDs, mustUnmarshalJSONString(t, m["tool_call_id"]))
				toolContents = append(toolContents, mustUnmarshalJSONString(t, m["content"]))
			}
		}
		if !reflect.DeepEqual(toolIDs, []string{"call_par_0", "call_par_1", "call_par_2"}) ||
			!reflect.DeepEqual(toolContents, []string{"result-0", "result-1", "result-2"}) {
			t.Fatalf("tool messages sent to LLM = (ids=%v, contents=%v), want exact [0,1,2] order", toolIDs, toolContents)
		}
	})

	t.Run("mixed_serial_batch_executes_strictly_sequentially", func(t *testing.T) {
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
							map[string]any{"index": 0, "id": "call_ser_0", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": "{\"path\":\"x.go\"}"}},
							map[string]any{"index": 1, "id": "call_ser_1", "type": "function", "function": map[string]any{"name": "ace_edit", "arguments": "{\"path\":\"x.go\"}"}},
							map[string]any{"index": 2, "id": "call_ser_2", "type": "function", "function": map[string]any{"name": "ace_swarm_board", "arguments": "{}"}},
						},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "serial-done"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		var traceMu sync.Mutex
		var traceEvents []string

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				traceMu.Lock()
				traceEvents = append(traceEvents, "start:"+toolName)
				traceMu.Unlock()
				defer func() {
					traceMu.Lock()
					traceEvents = append(traceEvents, "end:"+toolName)
					traceMu.Unlock()
					inFlight.Add(-1)
				}()
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok-" + toolName}}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-openai-ser",
			EngineID:     "openai-ser",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-ser",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession serial: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-ser", TurnSeq: 1, UserPrompt: "mixed batch"})
		if err != nil {
			t.Fatalf("serial RunTurn failed: %v", err)
		}
		if res.AssistantText != "serial-done" || res.ToolCalls != 3 {
			t.Fatalf("serial TurnResult = (%q, tools=%d), want (serial-done, 3)", res.AssistantText, res.ToolCalls)
		}
		if maxInFlight.Load() != 1 {
			t.Fatalf("serial batch max concurrent tools = %d, want 1", maxInFlight.Load())
		}
		wantTrace := []string{
			"start:ace_read", "end:ace_read",
			"start:ace_edit", "end:ace_edit",
			"start:ace_swarm_board", "end:ace_swarm_board",
		}
		traceMu.Lock()
		gotTrace := append([]string(nil), traceEvents...)
		traceMu.Unlock()
		if !reflect.DeepEqual(gotTrace, wantTrace) {
			t.Fatalf("serial execution trace = %v, want %v", gotTrace, wantTrace)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 2 {
			t.Fatalf("serial HTTP calls = %d, want 2", len(gotReqs))
		}
		var serToolIDs []string
		for _, m := range gotReqs[1].Messages {
			if mustUnmarshalJSONString(t, m["role"]) == "tool" {
				serToolIDs = append(serToolIDs, mustUnmarshalJSONString(t, m["tool_call_id"]))
			}
		}
		if !reflect.DeepEqual(serToolIDs, []string{"call_ser_0", "call_ser_1", "call_ser_2"}) {
			t.Fatalf("serial tool messages sent to LLM = %v, want [call_ser_0 call_ser_1 call_ser_2]", serToolIDs)
		}
	})
}

func TestOpenAIHTTPDriver429BackoffQuotaAndLoopGuard(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	t.Run("retry_after_429_preserves_history_and_midstream_abort_estimate", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC))
		retryDelayCh := make(chan time.Duration, 4)
		hookClock := &testOpenAIHookClock{
			FakeClock: fc,
			onAfter: func(d time.Duration) {
				if d == time.Second {
					retryDelayCh <- d
				}
			},
		}

		var reqMu sync.Mutex
		var reqs []capturedOpenAIReq
		var callIdx atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			reqMu.Lock()
			reqs = append(reqs, creq)
			reqMu.Unlock()
			n := callIdx.Add(1)

			switch n {
			case 1:
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "turn1-reply"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 2:
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				if _, werr := w.Write([]byte(`{"error":"rate limited"}`)); werr != nil {
					t.Errorf("write 429 body: %v", werr)
				}
			case 3:
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "turn2-recovered"}, "finish_reason": "stop"}},
					"usage": map[string]any{
						"prompt_tokens":         1000,
						"completion_tokens":     200,
						"total_tokens":          1200,
						"prompt_tokens_details": map[string]any{"cached_tokens": 600},
					},
				})
				writeOpenAISSEDone(t, w, flusher)
			default:
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Errorf("ResponseWriter missing http.Hijacker")
					return
				}
				conn, rw, herr := hj.Hijack()
				if herr != nil {
					t.Errorf("Hijack: %v", herr)
					return
				}
				chunkBody := fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", strings.Repeat("A", 400))
				rawResp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(chunkBody), chunkBody)
				if _, werr := rw.WriteString(rawResp); werr != nil {
					t.Errorf("write hijacked SSE chunk: %v", werr)
				}
				if ferr := rw.Flush(); ferr != nil {
					t.Errorf("flush hijacked SSE chunk: %v", ferr)
				}
				if cerr := conn.Close(); cerr != nil {
					t.Errorf("close hijacked conn: %v", cerr)
				}
			}
		}))
		defer srv.Close()

		spec := config.EngineSpec{
			Kind:        OpenAIHTTPDriverKind,
			Endpoint:    srv.URL,
			QuotaBucket: "openai-api",
		}
		qcfg := config.QuotaConfig{
			Mode: "budget_rate",
			Buckets: map[string]config.QuotaBucketConfig{
				"openai-api": {
					Mode:                   "budget_rate",
					DailyCostUSDLimit:      100.0,
					PricingInputPerM:       2.0,
					PricingCachedInputPerM: 0.5,
					PricingOutputPerM:      8.0,
				},
			},
		}
		ecfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{"openai-q": spec}}
		recStore := newRecordingQuotaUsageStore()
		cg := quota.NewCompositeGuard(qcfg, ecfg, recStore, quota.WithCompositeClock(hookClock))

		mgr := NewWorkerManager(
			WithClock(hookClock),
			WithQuotaGuard(cg),
			WithOpenAIHTTPClient(srv.Client()),
		)
		defer mgr.Shutdown(ctx)

		sid := "s-openai-429"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-q",
			EngineSpec:   spec,
			ModelID:      "m-q",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			StaticPrefix: "SYS-Q",
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession 429: %v", err)
		}

		res1, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello turn 1"})
		if err != nil || res1.AssistantText != "turn1-reply" {
			t.Fatalf("Turn 1 = (%+v, %v), want turn1-reply", res1, err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		t2Ch := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "hello turn 2"})
			t2Ch <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case d := <-retryDelayCh:
			if d != time.Second {
				t.Fatalf("Retry-After delay = %s, want 1s", d)
			}
			fc.Advance(d)
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for Retry-After timer")
		}

		var t2Out turnOut
		select {
		case t2Out = <-t2Ch:
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for Turn 2 completion")
		}
		if t2Out.err != nil {
			t.Fatalf("Turn 2 failed after 429 retry: %v", t2Out.err)
		}
		if t2Out.res.AssistantText != "turn2-recovered" || t2Out.res.Retries != 0 ||
			t2Out.res.ACPSessionID != res1.ACPSessionID || mgr.SessionNewCount() != 1 {
			t.Fatalf("Turn 2 unexpected restart/result: res=%+v newCount=%d", t2Out.res, mgr.SessionNewCount())
		}
		if t2Out.res.Trace == nil || t2Out.res.Trace.Usage == nil || t2Out.res.Trace.Usage.CachedReadTokens != 600 {
			t.Fatalf("Turn 2 trace usage = %+v, want CachedReadTokens=600", t2Out.res.Trace)
		}
		reqMu.Lock()
		attempt2Msgs := reqs[2].Messages
		reqMu.Unlock()
		if len(attempt2Msgs) != 4 ||
			mustUnmarshalJSONString(t, attempt2Msgs[0]["role"]) != "system" ||
			mustUnmarshalJSONString(t, attempt2Msgs[1]["role"]) != "user" ||
			mustUnmarshalJSONString(t, attempt2Msgs[2]["role"]) != "assistant" ||
			mustUnmarshalJSONString(t, attempt2Msgs[2]["content"]) != "turn1-reply" ||
			mustUnmarshalJSONString(t, attempt2Msgs[3]["role"]) != "user" {
			t.Fatalf("Turn 2 retry did not preserve in-place message history: len=%d", len(attempt2Msgs))
		}

		entries := recStore.SnapshotEntries()
		if len(entries) != 2 {
			t.Fatalf("recorded DetailedUsage count after Turn 2 = %d (%+v), want 2 (Turn 1 fallback estimate + Turn 2 exact usage)", len(entries), entries)
		}
		// Entry 0 (Turn 1 without usage chunk): conservative fallback estimate recorded for "openai-api".
		e0 := entries[0]
		if e0.Bucket != "openai-api" || e0.Usage.Requests != 1 ||
			e0.Usage.UncachedInputTokens <= 0 || e0.Usage.CachedInputTokens != 0 ||
			e0.Usage.OutputTokens != int64(len("turn1-reply")/4) || e0.Usage.EstimatedUSD <= 0 {
			t.Fatalf("Turn 1 conservative fallback usage = %+v, want non-zero estimate for openai-api", e0)
		}
		wantTurn1USD := (float64(e0.Usage.UncachedInputTokens)*2.0 + float64(e0.Usage.OutputTokens)*8.0) / 1e6
		if diff := e0.Usage.EstimatedUSD - wantTurn1USD; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("Turn 1 fallback EstimatedUSD = %.8f, want %.8f", e0.Usage.EstimatedUSD, wantTurn1USD)
		}
		// Entry 1 (Turn 2 with exact usage chunk): exact prompt/cached/output breakdown and USD.
		e1 := entries[1]
		if e1.Bucket != "openai-api" ||
			e1.Usage.UncachedInputTokens != 400 || e1.Usage.CachedInputTokens != 600 ||
			e1.Usage.OutputTokens != 200 {
			t.Fatalf("recorded DetailedUsage for Turn 2 = %+v, want uncached=400 cached=600 out=200", e1)
		}
		if diff := e1.Usage.EstimatedUSD - 0.0027; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("Turn 2 EstimatedUSD = %.8f, want 0.0027", e1.Usage.EstimatedUSD)
		}

		// Turn 3: mid-stream abort after 400 content bytes must record conservative bytes/4 = 100 output tokens + prompt estimate.
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 3, UserPrompt: "trigger abort"}); err == nil {
			t.Fatal("expected mid-stream abort Turn 3 to return error")
		}
		entriesAfterAbort := recStore.SnapshotEntries()
		if len(entriesAfterAbort) != 3 {
			t.Fatalf("mid-stream abort usage count = %d (%+v), want 3", len(entriesAfterAbort), entriesAfterAbort)
		}
		e2 := entriesAfterAbort[2]
		if e2.Bucket != "openai-api" || e2.Usage.Requests != 1 ||
			e2.Usage.UncachedInputTokens <= 0 || e2.Usage.CachedInputTokens != 0 ||
			e2.Usage.OutputTokens != 100 || e2.Usage.EstimatedUSD <= 0 {
			t.Fatalf("mid-stream abort usage = %+v, want third entry OutputTokens=100 (400/4) + conservative prompt estimate", e2)
		}
		wantAbortUSD := (float64(e2.Usage.UncachedInputTokens)*2.0 + float64(e2.Usage.OutputTokens)*8.0) / 1e6
		if diff := e2.Usage.EstimatedUSD - wantAbortUSD; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("abort EstimatedUSD = %.8f, want %.8f", e2.Usage.EstimatedUSD, wantAbortUSD)
		}
	})

	t.Run("sliding_window_loop_guard_and_max_tool_steps_wrapup", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 11, 30, 0, 0, time.UTC))

		// Subcase A: 4 identical tool calls trigger warning at 3 and forced wrap-up at 4 without running 4th call.
		var loopReqsMu sync.Mutex
		var loopReqs []capturedOpenAIReq
		var loopStep atomic.Int32
		var loopToolRuns atomic.Int32
		loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			loopReqsMu.Lock()
			loopReqs = append(loopReqs, creq)
			loopReqsMu.Unlock()
			n := loopStep.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if n <= 4 {
				args := `{"path":"same.go"}`
				if n == 3 {
					args = `{ "path" : "same.go" }` // canonical JSON hash must match
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_dup_%d", n), "type": "function", "function": map[string]any{"name": "ace_read", "arguments": args}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "loop-wrapped"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer loopSrv.Close()

		loopMgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(loopSrv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
				loopToolRuns.Add(1)
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "same-contents"}}}, nil
			}),
		)
		defer loopMgr.Shutdown(ctx)

		if err := loopMgr.RegisterSession(SessionConfig{
			SessionID:    "s-openai-loop-guard",
			EngineID:     "openai-lg",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: loopSrv.URL},
			ModelID:      "m-lg",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession loop-guard: %v", err)
		}
		lres, err := loopMgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-loop-guard", TurnSeq: 1, UserPrompt: "read file"})
		if err != nil {
			t.Fatalf("loop-guard RunTurn: %v", err)
		}
		if lres.StopReason != "loop_guard" || lres.AssistantText != "loop-wrapped" || lres.ToolCalls != 3 || loopToolRuns.Load() != 3 {
			t.Fatalf("loop-guard outcome = (stop=%q text=%q tools=%d runs=%d), want (loop_guard, loop-wrapped, 3, 3)",
				lres.StopReason, lres.AssistantText, lres.ToolCalls, loopToolRuns.Load())
		}
		loopReqsMu.Lock()
		gotLoopReqs := append([]capturedOpenAIReq(nil), loopReqs...)
		loopReqsMu.Unlock()
		if len(gotLoopReqs) != 5 {
			t.Fatalf("loop-guard HTTP calls = %d, want 5", len(gotLoopReqs))
		}
		warnMsg := mustUnmarshalJSONString(t, gotLoopReqs[3].Messages[len(gotLoopReqs[3].Messages)-1]["content"])
		if !strings.Contains(warnMsg, "Loop guard warning") || !strings.Contains(warnMsg, "repeated 3 times") {
			t.Fatalf("req[3] missing 3-repeat loop guard warning, got %q", warnMsg)
		}
		if len(gotLoopReqs[4].Tools) != 0 {
			t.Fatalf("final loop_guard synthesis must omit tools, got %d", len(gotLoopReqs[4].Tools))
		}
		wrapMsg := mustUnmarshalJSONString(t, gotLoopReqs[4].Messages[len(gotLoopReqs[4].Messages)-1]["content"])
		if !strings.Contains(wrapMsg, "Loop guard reached") {
			t.Fatalf("req[4] missing loop guard wrap-up message, got %q", wrapMsg)
		}

		// Subcase B: max_tool_steps=2 emits 1-step notice then forced synthesis without tools.
		var stepReqsMu sync.Mutex
		var stepReqs []capturedOpenAIReq
		var stepIdx atomic.Int32
		stepSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			stepReqsMu.Lock()
			stepReqs = append(stepReqs, creq)
			stepReqsMu.Unlock()
			n := stepIdx.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if n <= 2 {
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_step_%d", n), "type": "function", "function": map[string]any{"name": "ace_read", "arguments": fmt.Sprintf(`{"path":"f%d.go"}`, n)}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "steps-wrapped"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer stepSrv.Close()

		stepMgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(stepSrv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "file-data"}}}, nil
			}),
		)
		defer stepMgr.Shutdown(ctx)

		if err := stepMgr.RegisterSession(SessionConfig{
			SessionID:    "s-openai-max-steps",
			EngineID:     "openai-ms",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: stepSrv.URL},
			ModelID:      "m-ms",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession max-steps: %v", err)
		}
		sres, err := stepMgr.RunTurn(ctx, TurnRequest{SessionID: "s-openai-max-steps", TurnSeq: 1, UserPrompt: "step budget", MaxToolStepsOverride: 2})
		if err != nil {
			t.Fatalf("max-steps RunTurn: %v", err)
		}
		if sres.StopReason != "max_tool_steps" || sres.ToolCalls != 2 || sres.AssistantText != "steps-wrapped" {
			t.Fatalf("max-steps outcome = (stop=%q tools=%d text=%q), want (max_tool_steps, 2, steps-wrapped)",
				sres.StopReason, sres.ToolCalls, sres.AssistantText)
		}
		stepReqsMu.Lock()
		gotStepReqs := append([]capturedOpenAIReq(nil), stepReqs...)
		stepReqsMu.Unlock()
		if len(gotStepReqs) != 3 || len(gotStepReqs[2].Tools) != 0 {
			t.Fatalf("max-steps HTTP calls = %d (final tools=%d), want 3 (0 tools)", len(gotStepReqs), len(gotStepReqs[len(gotStepReqs)-1].Tools))
		}
		noticeMsg := mustUnmarshalJSONString(t, gotStepReqs[1].Messages[len(gotStepReqs[1].Messages)-1]["content"])
		budgetMsg := mustUnmarshalJSONString(t, gotStepReqs[2].Messages[len(gotStepReqs[2].Messages)-1]["content"])
		if !strings.Contains(noticeMsg, "1 final step remaining") || !strings.Contains(budgetMsg, "Tool step budget reached") {
			t.Fatalf("max-steps notices mismatch: notice=%q budget=%q", noticeMsg, budgetMsg)
		}
	})

	t.Run("atomic_midturn_steer_and_single_stop_verification_nudge", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
		store, bs := openACPStore(t, filepath.Join(base, "steer-db"), fc)
		sid := "s-openai-steer-nudge"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		call2Ready := make(chan struct{})
		steerSent := make(chan struct{})
		var reqMu sync.Mutex
		var reqs []capturedOpenAIReq
		var callIdx atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			reqMu.Lock()
			reqs = append(reqs, creq)
			reqMu.Unlock()
			n := callIdx.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)

			switch n {
			case 1:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{
							map[string]any{"index": 0, "id": "call_ed_1", "type": "function", "function": map[string]any{"name": "ace_edit", "arguments": `{"path":"main.go"}`}},
							map[string]any{"index": 1, "id": "call_ex_2", "type": "function", "function": map[string]any{"name": "ace_exec", "arguments": `{"cmd":"go test"}`}},
						},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 2:
				close(call2Ready)
				select {
				case <-steerSent:
				case <-r.Context().Done():
					return
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "first-stop. "}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 3:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "after-steer. "}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			default:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "after-nudge."}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			}
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
				if toolName == "ace_edit" {
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "edited main.go"}}}, nil
				}
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "test failed"}}, IsError: true}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-sn",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsMidTurnSteer: true},
			ModelID:      "m-sn",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession steer-nudge: %v", err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		doneCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "edit and test"})
			doneCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-call2Ready:
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for call 2")
		}
		deliv, serr := mgr.Steer(ctx, sid, "check edge cases too")
		close(steerSent)
		if serr != nil {
			t.Fatalf("mid-turn Steer: %v", serr)
		}
		if deliv.Mode != "steer" || deliv.TurnSeq != 1 {
			t.Fatalf("Steer delivery = %+v, want {Mode:steer TurnSeq:1}", deliv)
		}

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for steer-nudge turn completion")
		}
		if out.err != nil {
			t.Fatalf("steer-nudge RunTurn: %v", out.err)
		}
		if out.res.StopReason != "end_turn" ||
			!strings.Contains(out.res.AssistantText, "first-stop.") ||
			!strings.Contains(out.res.AssistantText, "after-steer.") ||
			!strings.Contains(out.res.AssistantText, "after-nudge.") {
			t.Fatalf("steer-nudge TurnResult = %+v", out.res)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 4 {
			t.Fatalf("HTTP calls = %d, want 4 (tools -> stop+steer -> stop+single-nudge -> final stop)", len(gotReqs))
		}
		steerMsg := mustUnmarshalJSONString(t, gotReqs[2].Messages[len(gotReqs[2].Messages)-1]["content"])
		if steerMsg != "[User mid-turn steer]: check edge cases too" {
			t.Fatalf("req[2] steer message = %q, want [User mid-turn steer]: check edge cases too", steerMsg)
		}
		nudgeMsg := mustUnmarshalJSONString(t, gotReqs[3].Messages[len(gotReqs[3].Messages)-1]["content"])
		if !strings.Contains(nudgeMsg, "[Verification required]:") {
			t.Fatalf("req[3] nudge message = %q, want [Verification required]: ...", nudgeMsg)
		}
		var pqRows int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM prompt_queue WHERE session_id = ?;`, sid).Scan(&pqRows); err != nil {
			t.Fatalf("count prompt_queue: %v", err)
		}
		if pqRows != 0 {
			t.Fatalf("prompt_queue rows = %d, want 0 for atomic in-memory steer", pqRows)
		}
		foundSteerStep := false
		if out.res.Trace != nil {
			for _, st := range out.res.Trace.Steps {
				if st.Kind == "steer" && st.Text == "check edge cases too" {
					foundSteerStep = true
					break
				}
			}
		}
		if !foundSteerStep {
			t.Fatalf("TurnTrace missing steer step: %+v", out.res.Trace)
		}
	})
}

func TestOpenAIHTTPExemptionAndSubprocessSemaphoreAndEphemeral(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	t.Run("openai_http_exempt_from_pid_warm_count_and_lru", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "http-ok"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		var nextPID atomic.Int32
		nextPID.Store(1000)
		var subMu sync.Mutex
		subDrivers := make(map[string]*stubControlledSubprocDriver)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithManagerLimits(2, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory("stub_subproc_lru", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				d := &stubControlledSubprocDriver{
					pid:      int(nextPID.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
				}
				subMu.Lock()
				subDrivers[cfg.SessionID] = d
				subMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		httpSID := "s-http-exempt"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    httpSID,
			EngineID:     "openai-ex",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-ex",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession http: %v", err)
		}
		hres1, err := mgr.RunTurn(ctx, TurnRequest{SessionID: httpSID, TurnSeq: 1, UserPrompt: "warm http"})
		if err != nil {
			t.Fatalf("http Turn 1: %v", err)
		}
		if mgr.WorkerPID(httpSID) != 0 {
			t.Fatalf("openai_http WorkerPID = %d, want 0", mgr.WorkerPID(httpSID))
		}
		if mgr.ActiveWarmWorkers() != 0 {
			t.Fatalf("ActiveWarmWorkers after openai_http turn = %d, want 0", mgr.ActiveWarmWorkers())
		}
		hms, err := mgr.getSession(httpSID)
		if err != nil {
			t.Fatalf("getSession http: %v", err)
		}
		hms.mu.Lock()
		httpDrv := hms.driver
		hms.mu.Unlock()
		if httpDrv == nil || httpDrv.PID() != 0 {
			t.Fatalf("openai_http driver = %v (PID=%d), want non-nil with PID=0", httpDrv, mgr.WorkerPID(httpSID))
		}

		// Spawn 3 subprocess workers exceeding maxWarm=2; openai_http has the oldest LastUsed
		// but must NEVER be evicted, while sub-lru-1 (oldest subprocess) IS evicted.
		for i := 1; i <= 3; i++ {
			fc.Advance(10 * time.Second)
			sid := fmt.Sprintf("sub-lru-%d", i)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     "sub-eng",
				EngineSpec:   config.EngineSpec{Kind: "stub_subproc_lru"},
				ModelID:      "m-sub",
				Profile:      defaultProfile(),
				WorktreePath: worktree,
				RuntimeDir:   runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
			if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm sub"}); err != nil {
				t.Fatalf("RunTurn %s: %v", sid, err)
			}
		}
		if mgr.ActiveWarmWorkers() != 2 {
			t.Fatalf("ActiveWarmWorkers after 3 subprocess sessions with maxWarm=2 = %d, want 2", mgr.ActiveWarmWorkers())
		}
		subMu.Lock()
		sub1Alive := subDrivers["sub-lru-1"].Alive()
		sub2Alive := subDrivers["sub-lru-2"].Alive()
		sub3Alive := subDrivers["sub-lru-3"].Alive()
		subMu.Unlock()
		if sub1Alive || !sub2Alive || !sub3Alive {
			t.Fatalf("LRU state = (sub1=%v sub2=%v sub3=%v), want (false, true, true)", sub1Alive, sub2Alive, sub3Alive)
		}
		if !isDriverAlive(httpDrv) {
			t.Fatal("openai_http driver was evicted by subprocess LRU")
		}

		// ReapIdle also leaves openai_http intact while reaping idle subprocess drivers.
		fc.Advance(700 * time.Second)
		if reaped := mgr.ReapIdle(); reaped != 2 || mgr.ActiveWarmWorkers() != 0 {
			t.Fatalf("ReapIdle = %d (warm=%d), want 2 (warm=0)", reaped, mgr.ActiveWarmWorkers())
		}
		if !isDriverAlive(httpDrv) {
			t.Fatal("openai_http driver was evicted by ReapIdle")
		}
		newBefore := mgr.SessionNewCount()
		hres2, err := mgr.RunTurn(ctx, TurnRequest{SessionID: httpSID, TurnSeq: 2, UserPrompt: "still warm"})
		if err != nil {
			t.Fatalf("http Turn 2: %v", err)
		}
		if hres2.ACPSessionID != hres1.ACPSessionID || mgr.SessionNewCount() != newBefore {
			t.Fatalf("openai_http restarted unexpectedly: sid %q->%q newCount %d->%d", hres1.ACPSessionID, hres2.ACPSessionID, newBefore, mgr.SessionNewCount())
		}
	})

	t.Run("two_tier_subprocess_semaphore_and_cancel", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 13, 15, 0, 0, time.UTC))
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "bypass-ok"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer httpSrv.Close()

		entered := map[string]chan struct{}{
			"top-1":    make(chan struct{}),
			"top-2":    make(chan struct{}),
			"top-3":    make(chan struct{}),
			"nested-1": make(chan struct{}),
			"nested-2": make(chan struct{}),
		}
		release := map[string]chan struct{}{
			"top-1":    make(chan struct{}),
			"top-2":    make(chan struct{}),
			"top-3":    make(chan struct{}),
			"nested-1": make(chan struct{}),
			"nested-2": make(chan struct{}),
		}
		var pidSeq atomic.Int32
		pidSeq.Store(2000)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(httpSrv.Client()),
			WithMaxConcurrentSubprocesses(4),
			WithManagerLimits(6, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory("block_subproc", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				return &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(pctx context.Context, _ string) (SessionPromptResult, error) {
						if ch, ok := entered[sid]; ok {
							select {
							case <-ch:
							default:
								close(ch)
							}
						}
						if rch, ok := release[sid]; ok {
							select {
							case <-rch:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						}
						return SessionPromptResult{Text: "done-" + sid, StopReason: "end_turn"}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		for _, item := range []struct {
			id    string
			depth int
		}{
			{"top-1", 0}, {"top-2", 0}, {"top-3", 0}, {"nested-1", 1}, {"nested-2", 1},
		} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       item.id,
				EngineID:        "sub-sem",
				EngineSpec:      config.EngineSpec{Kind: "block_subproc"},
				ModelID:         "m-sem",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				SubprocessDepth: item.depth,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", item.id, err)
			}
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "http-bypass",
			EngineID:     "openai-bp",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: httpSrv.URL},
			ModelID:      "m-bp",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession http-bypass: %v", err)
		}

		startTurn := func(tctx context.Context, sid string) <-chan error {
			ch := make(chan error, 1)
			go func() {
				_, err := mgr.RunTurn(tctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "run " + sid})
				ch <- err
			}()
			return ch
		}
		waitCh := func(ch <-chan struct{}, label string) {
			t.Helper()
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			select {
			case <-ch:
			case <-wctx.Done():
				t.Fatalf("timed out waiting for %s", label)
			}
		}

		// Fill top-level capacity (2 of 4; 2 reserved for depth >= 1).
		top1Err := startTurn(ctx, "top-1")
		top2Err := startTurn(ctx, "top-2")
		waitCh(entered["top-1"], "top-1 enter")
		waitCh(entered["top-2"], "top-2 enter")

		// 3rd depth=0 turn must block waiting on the semaphore.
		top3Ctx, cancelTop3 := context.WithCancel(ctx)
		top3Err := startTurn(top3Ctx, "top-3")
		waitForWaiter := func(want int) {
			t.Helper()
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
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
				case <-wctx.Done():
					t.Fatalf("timed out waiting for semaphore waiters=%d (got %d)", want, n)
				case <-tk.C:
				}
			}
		}
		waitForWaiter(1)
		select {
		case <-entered["top-3"]:
			t.Fatal("top-3 unexpectedly acquired permit while top-level capacity was full")
		default:
		}

		// While top-3 is blocked, 2 depth=1 nested turns MUST acquire immediately with zero deadlock.
		nested1Err := startTurn(ctx, "nested-1")
		nested2Err := startTurn(ctx, "nested-2")
		waitCh(entered["nested-1"], "nested-1 enter")
		waitCh(entered["nested-2"], "nested-2 enter")

		// An openai_http turn also succeeds immediately even while all 4 subprocess slots are busy.
		if bres, berr := mgr.RunTurn(ctx, TurnRequest{SessionID: "http-bypass", TurnSeq: 1, UserPrompt: "bypass"}); berr != nil || bres.AssistantText != "bypass-ok" {
			t.Fatalf("openai_http bypass while semaphore full = (%+v, %v), want bypass-ok", bres, berr)
		}

		// Cancel blocked top-3 waiter ctx: must return context.Canceled cleanly without releasing active slots.
		cancelTop3()
		wctx, cancelW := context.WithTimeout(ctx, 5*time.Second)
		defer cancelW()
		select {
		case err := <-top3Err:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled top-3 err = %v, want context.Canceled", err)
			}
		case <-wctx.Done():
			t.Fatal("timed out waiting for canceled top-3 to return")
		}
		select {
		case <-entered["top-3"]:
			t.Fatal("canceled top-3 must not have entered Prompt")
		default:
		}
		mgr.subprocSem.mu.Lock()
		inUseAfterCancel := mgr.subprocSem.inUse
		waitersAfterCancel := len(mgr.subprocSem.waiters)
		mgr.subprocSem.mu.Unlock()
		if inUseAfterCancel != 4 || waitersAfterCancel != 0 {
			t.Fatalf("semaphore after top-3 cancel = (inUse=%d waiters=%d), want (4, 0)", inUseAfterCancel, waitersAfterCancel)
		}

		// Release all 4 active turns and verify semaphore returns to 0 cleanly.
		close(release["nested-1"])
		close(release["nested-2"])
		close(release["top-1"])
		close(release["top-2"])
		for name, ch := range map[string]<-chan error{
			"top-1": top1Err, "top-2": top2Err, "nested-1": nested1Err, "nested-2": nested2Err,
		} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s RunTurn failed: %v", name, err)
				}
			case <-wctx.Done():
				t.Fatalf("timed out waiting for %s completion", name)
			}
		}
		mgr.subprocSem.mu.Lock()
		finalInUse := mgr.subprocSem.inUse
		finalWaiters := len(mgr.subprocSem.waiters)
		mgr.subprocSem.mu.Unlock()
		if finalInUse != 0 || finalWaiters != 0 {
			t.Fatalf("semaphore after release = (inUse=%d waiters=%d), want (0, 0)", finalInUse, finalWaiters)
		}
		close(release["top-3"])
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "top-3", TurnSeq: 2, UserPrompt: "retry top-3"}); err != nil {
			t.Fatalf("top-3 RunTurn after permits released failed: %v", err)
		}
	})

	t.Run("ephemeral_session_isolation_zero_db_rows_steer_and_stream_suppression", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC))
		store, bs := openACPStore(t, filepath.Join(base, "ephemeral-db"), fc)
		bus := notify.NewEventBus(64)
		sub := bus.Subscribe(256)
		defer sub.Close()

		var reqMu sync.Mutex
		var reqs []capturedOpenAIReq
		var step atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			reqMu.Lock()
			reqs = append(reqs, creq)
			reqMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if step.Add(1) == 1 {
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"reasoning_content": "ephemeral-thought",
						"tool_calls":        []any{map[string]any{"index": 0, "id": "call_eph_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": `{"path":"README.md"}`}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
					"content": `ephemeral-done <autonomous-decision>{"topic":"t","decision":"d","reason":"r"}</autonomous-decision>`,
				}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithEventBus(bus),
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "readme-body"}}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		sid := "s-ephemeral-iso"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:      sid,
			EngineID:       "openai-eph",
			EngineSpec:     config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:        "m-eph",
			Profile:        defaultProfile(),
			WorktreePath:   worktree,
			Mode:           "act",
			UnattendedMode: true,
			Ephemeral:      true,
			RuntimeDir:     runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession ephemeral: %v", err)
		}

		// Pre-turn Steer must buffer in memory with 0 rows in prompt_queue.
		deliv, err := mgr.Steer(ctx, sid, "pre-turn-ephemeral-note")
		if err != nil || deliv.Mode != "queue" {
			t.Fatalf("pre-turn ephemeral Steer = (%+v, %v), want queue", deliv, err)
		}
		var pqBefore int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM prompt_queue;`).Scan(&pqBefore); err != nil {
			t.Fatalf("count prompt_queue before turn: %v", err)
		}
		if pqBefore != 0 {
			t.Fatalf("ephemeral pre-turn Steer wrote %d prompt_queue rows, want 0", pqBefore)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:   sid,
			TurnSeq:     1,
			UserPrompt:  "run ephemeral task",
			StateDeltas: []string{"ephemeral state delta"},
		})
		if err != nil {
			t.Fatalf("ephemeral RunTurn failed: %v", err)
		}
		if !strings.Contains(res.PromptSent, "[User mid-turn steer]: pre-turn-ephemeral-note") {
			t.Fatalf("ephemeral Turn 1 prompt did not receive buffered pre-turn steer:\n%s", res.PromptSent)
		}
		if res.Trace == nil || res.Trace.Reasoning != "ephemeral-thought" || len(res.Trace.ToolCalls) != 1 {
			t.Fatalf("ephemeral in-memory trace missing expected reasoning/tool: %+v", res.Trace)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 2 || !strings.Contains(mustUnmarshalJSONString(t, gotReqs[0].Messages[0]["content"]), "pre-turn-ephemeral-note") {
			t.Fatalf("ephemeral wire request did not carry buffered steer: reqs=%d", len(gotReqs))
		}

		// Verify 0 rows written to sessions, events, prompt_queue, and checkpoints.
		for _, table := range []string{"sessions", "events", "prompt_queue", "checkpoints"} {
			var cnt int
			if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+";").Scan(&cnt); err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if cnt != 0 {
				t.Fatalf("ephemeral session wrote %d rows to %s, want 0", cnt, table)
			}
		}

		// Direct publishStreamDelta also honors ephemeralSessions and suppresses EventBus delivery.
		mgr.publishStreamDelta(sid, 1, StreamDeltaPayload{
			UpdateSeq: 999,
			DeltaKind: "text_delta",
			Phase:     "streaming",
			Text:      "must-be-suppressed",
			TSMS:      fc.Now().UnixMilli(),
		})

		// Verify stream_delta is completely suppressed on EventBus for ephemeral sessions.
		streamDeltas := 0
	drainBus:
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind == "stream_delta" {
					streamDeltas++
				}
			default:
				break drainBus
			}
		}
		if streamDeltas != 0 {
			t.Fatalf("EventBus received %d stream_delta events for ephemeral session, want 0", streamDeltas)
		}
	})

	t.Run("per_bucket_wait_on_exhaustion_false_fails_fast", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 13, 45, 0, 0, time.UTC))
		var httpHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits.Add(1)
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "recovered-ok"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		waitFalse := false
		waitTrue := true
		fastSpec := config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, QuotaBucket: "fast-fail-bucket"}
		waitSpec := config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, QuotaBucket: "wait-bucket"}
		qcfg := config.QuotaConfig{
			Mode:              "budget_rate",
			WaitOnExhaustion:  true,
			WaitPollIntervalS: 5,
			MaxWaitS:          120,
			Buckets: map[string]config.QuotaBucketConfig{
				"fast-fail-bucket": {
					Mode:              "budget_rate",
					DailyCostUSDLimit: 10.0,
					WaitOnExhaustion:  &waitFalse,
				},
				"wait-bucket": {
					Mode:              "budget_rate",
					DailyCostUSDLimit: 10.0,
					WaitOnExhaustion:  &waitTrue,
				},
			},
		}
		ecfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{
			"eng-fast": fastSpec,
			"eng-wait": waitSpec,
		}}
		cg := quota.NewCompositeGuard(qcfg, ecfg, nil, quota.WithCompositeClock(fc))
		cg.Record429WithTTL("fast-fail-bucket", 60*time.Second)
		cg.Record429WithTTL("wait-bucket", 10*time.Second)

		var waitCallbacks atomic.Int32
		var sleepCalls atomic.Int32
		mgr := NewWorkerManager(
			WithClock(fc),
			WithQuotaGuard(cg),
			WithQuotaWaitConfig(qcfg),
			WithQuotaWaitCallback(func(_ string, _ quota.Status, _ time.Time, _ int) {
				waitCallbacks.Add(1)
			}),
			WithQuotaWaitSleep(func(_ context.Context, d time.Duration) error {
				sleepCalls.Add(1)
				fc.Advance(d)
				return nil
			}),
			WithOpenAIHTTPClient(srv.Client()),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-bucket-fast-fail",
			EngineID:     "eng-fast",
			EngineSpec:   fastSpec,
			ModelID:      "m-fast",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession fast-fail: %v", err)
		}
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-bucket-fast-fail", TurnSeq: 1, UserPrompt: "should fail fast"}); !errors.Is(err, quota.ErrQuotaExhausted) {
			t.Fatalf("fast-fail bucket RunTurn err = %v, want quota.ErrQuotaExhausted", err)
		}
		if waitCallbacks.Load() != 0 || sleepCalls.Load() != 0 || httpHits.Load() != 0 {
			t.Fatalf("fast-fail bucket must not wait or hit upstream: callbacks=%d sleeps=%d hits=%d",
				waitCallbacks.Load(), sleepCalls.Load(), httpHits.Load())
		}

		// Control bucket with WaitOnExhaustion=true waits until cooldown expires and succeeds.
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-bucket-wait-ok",
			EngineID:     "eng-wait",
			EngineSpec:   waitSpec,
			ModelID:      "m-wait",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession wait-ok: %v", err)
		}
		wres, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-bucket-wait-ok", TurnSeq: 1, UserPrompt: "wait and succeed"})
		if err != nil || wres.AssistantText != "recovered-ok" {
			t.Fatalf("wait-bucket RunTurn = (%+v, %v), want recovered-ok", wres, err)
		}
		if waitCallbacks.Load() != 1 || sleepCalls.Load() != 1 || httpHits.Load() != 1 {
			t.Fatalf("wait-bucket counts = (callbacks=%d sleeps=%d hits=%d), want (1, 1, 1)",
				waitCallbacks.Load(), sleepCalls.Load(), httpHits.Load())
		}
	})
}

func TestOpenAIHTTPPrematureEOFRetryTruncatedToolJSONAndSecretScrub(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	t.Run("premature_eof_before_done_retries_and_wraps_unexpected_eof", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC))
		retryDelayCh := make(chan time.Duration, 8)
		hookClock := &testOpenAIHookClock{
			FakeClock: fc,
			onAfter: func(d time.Duration) {
				if d == 2*time.Second || d == 4*time.Second || d == 8*time.Second {
					retryDelayCh <- d
				}
			},
		}

		var recoverCalls atomic.Int32
		var exhaustCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if strings.HasPrefix(r.URL.Path, "/exhaust/") {
				exhaustCalls.Add(1)
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "partial-eof"}}},
				})
				return
			}
			if recoverCalls.Add(1) == 1 {
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "partial-drop"}}},
				})
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "recovered-after-eof"}, "finish_reason": "stop"}},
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

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-eof-recover",
			EngineID:     "openai-eof-rec",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL + "/recover"},
			ModelID:      "m-eof",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-eof-recover: %v", err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		recCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-eof-recover", TurnSeq: 1, UserPrompt: "stream eof recover"})
			recCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case d := <-retryDelayCh:
			if d != 2*time.Second {
				t.Fatalf("premature EOF retry delay = %s, want 2s", d)
			}
			fc.Advance(d)
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for premature EOF retry backoff")
		}
		var recOut turnOut
		select {
		case recOut = <-recCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for recovered turn")
		}
		if recOut.err != nil {
			t.Fatalf("premature EOF recover RunTurn failed: %v", recOut.err)
		}
		if recOut.res.AssistantText != "recovered-after-eof" || recOut.res.Retries != 0 || recoverCalls.Load() != 2 {
			t.Fatalf("recover outcome = (text=%q retries=%d calls=%d), want (recovered-after-eof, 0, 2)",
				recOut.res.AssistantText, recOut.res.Retries, recoverCalls.Load())
		}

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-eof-exhaust",
			EngineID:     "openai-eof-exh",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL + "/exhaust"},
			ModelID:      "m-eof",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-eof-exhaust: %v", err)
		}
		exhCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-eof-exhaust", TurnSeq: 1, UserPrompt: "stream eof exhaust"})
			exhCh <- turnOut{res: r, err: e}
		}()
		for i, want := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second} {
			select {
			case d := <-retryDelayCh:
				if d != want {
					t.Fatalf("exhaust retry[%d] delay = %s, want %s", i, d, want)
				}
				fc.Advance(d)
			case <-waitCtx.Done():
				t.Fatalf("timed out waiting for exhaust retry[%d] backoff", i)
			}
		}
		var exhOut turnOut
		select {
		case exhOut = <-exhCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for exhausted premature EOF turn")
		}
		if !errors.Is(exhOut.err, io.ErrUnexpectedEOF) || exhaustCalls.Load() != 4 {
			t.Fatalf("exhaust outcome = (err=%v calls=%d), want io.ErrUnexpectedEOF after 4 attempts", exhOut.err, exhaustCalls.Load())
		}
	})

	t.Run("truncated_tool_calls_json_on_length_rolls_back_without_corrupting_history", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 14, 15, 0, 0, time.UTC))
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
			switch callIdx.Add(1) {
			case 1:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "turn1-clean"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 2:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": "call_read_ok", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": `{"path":"ok.go"}`}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 3:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": "call_trunc_len", "type": "function", "function": map[string]any{"name": "ace_edit", "arguments": `{"path":"broken.go","new_text":"unterminated`}}},
					}, "finish_reason": "length"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			default:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "turn3-valid-history"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			}
		}))
		defer srv.Close()

		var readCalls atomic.Int32
		var editCalls atomic.Int32
		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
				if toolName == "ace_read" {
					readCalls.Add(1)
					return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok-body"}}}, nil
				}
				editCalls.Add(1)
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "must-not-run"}}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		sessCfg := SessionConfig{
			SessionID:    "s-trunc-tool",
			EngineID:     "openai-trunc",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-trunc",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			StaticPrefix: "SYS-TRUNC",
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}
		if err := mgr.RegisterSession(sessCfg); err != nil {
			t.Fatalf("RegisterSession s-trunc-tool: %v", err)
		}
		drv, err := mgr.newOpenAIHTTPDriver(ctx, sessCfg, DriverLimits{Clock: fc, ActivityTimeout: 30 * time.Second})
		if err != nil {
			t.Fatalf("newOpenAIHTTPDriver: %v", err)
		}
		defer drv.Close()

		providerSID, err := drv.NewSession(ctx, DriverSessionParams{
			SessionID:    sessCfg.SessionID,
			StaticPrefix: sessCfg.StaticPrefix,
			ModelID:      sessCfg.ModelID,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		res1, err := drv.Prompt(ctx, providerSID, []PromptContentBlock{{Type: "text", Text: "turn 1"}})
		if err != nil || res1.Text != "turn1-clean" {
			t.Fatalf("Turn 1 = (%+v, %v), want turn1-clean", res1, err)
		}
		if _, err := drv.Prompt(ctx, providerSID, []PromptContentBlock{{Type: "text", Text: "turn 2"}}); err == nil ||
			!strings.Contains(err.Error(), "truncated at max_tokens") || !strings.Contains(err.Error(), "finish_reason=length") {
			t.Fatalf("Turn 2 truncated tool_calls err = %v, want finish_reason=length truncation error", err)
		}
		if readCalls.Load() != 1 || editCalls.Load() != 0 {
			t.Fatalf("tool call counts after truncation = (read=%d edit=%d), want (1, 0)", readCalls.Load(), editCalls.Load())
		}

		oaDrv := drv.(*openAIHTTPDriver)
		oaDrv.mu.Lock()
		sessMsgs := append([]openAIMessage(nil), oaDrv.sessions[providerSID].messages...)
		oaDrv.mu.Unlock()
		if len(sessMsgs) != 3 || sessMsgs[0].Role != "system" || sessMsgs[1].Role != "user" ||
			sessMsgs[2].Role != "assistant" || sessMsgs[2].ContentText != "turn1-clean" || len(sessMsgs[2].ToolCalls) != 0 {
			t.Fatalf("sess.messages after rollback = %+v, want clean 3-message Turn 1 history", sessMsgs)
		}

		res3, err := drv.Prompt(ctx, providerSID, []PromptContentBlock{{Type: "text", Text: "turn 3"}})
		if err != nil || res3.Text != "turn3-valid-history" {
			t.Fatalf("Turn 3 after rollback = (%+v, %v), want turn3-valid-history", res3, err)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 4 || len(gotReqs[3].Messages) != 4 {
			t.Fatalf("captured reqs = %d (req[3] msgs=%d), want 4 reqs with 4 messages on Turn 3", len(gotReqs), len(gotReqs[len(gotReqs)-1].Messages))
		}
		for i, msg := range gotReqs[3].Messages {
			if _, hasTC := msg["tool_calls"]; hasTC {
				t.Fatalf("Turn 3 wire messages[%d] unexpectedly contains malformed tool_calls: %s", i, string(msg["tool_calls"]))
			}
		}
	})

	t.Run("http_401_error_body_scrubs_literal_api_key", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 14, 30, 0, 0, time.UTC))
		secretKey := "opaque-key-literal-7f9b2c4e"
		keyFile := filepath.Join(base, "secret-401.key")
		if err := os.WriteFile(keyFile, []byte(secretKey+"\n"), 0o600); err != nil {
			t.Fatalf("write secret-401.key: %v", err)
		}
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			if _, werr := fmt.Fprintf(w, `{"error":{"message":"invalid credential %s rejected"}}`, secretKey); werr != nil {
				t.Errorf("write 401 body: %v", werr)
			}
		}))
		defer srv.Close()

		mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-401-scrub",
			EngineID:     "openai-401",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, APIKeyFile: keyFile},
			ModelID:      "m-401",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-401-scrub: %v", err)
		}
		_, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-401-scrub", TurnSeq: 1, UserPrompt: "check 401 scrub"})
		if err == nil {
			t.Fatal("expected HTTP 401 error, got nil")
		}
		if hits.Load() != 1 {
			t.Fatalf("HTTP 401 attempts = %d, want 1 (no retries)", hits.Load())
		}
		if !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("401 error = %q, want HTTP 401 with [REDACTED]", err.Error())
		}
		if strings.Contains(err.Error(), secretKey) {
			t.Fatalf("401 error leaked literal api_key_file secret: %q", err.Error())
		}
	})

	t.Run("midstream_max_cost_usd_aborts_before_exceeding_budget", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 14, 45, 0, 0, time.UTC))
		chunk1 := strings.Repeat("A", 80)  // 20 output tokens -> $0.02
		chunk2 := strings.Repeat("B", 200) // +50 = 70 output tokens -> $0.07 >= $0.05 budget

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": chunk1}}},
			})
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": chunk2}}},
			})
			// Client aborts stream immediately on chunk 2; if write fails due to client close, return cleanly.
			c3, merr := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "NEVER-SEEN-AFTER-BUDGET"}, "finish_reason": "stop"}},
			})
			if merr != nil {
				t.Errorf("marshal chunk3: %v", merr)
				return
			}
			if _, werr := fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", c3); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}))
		defer srv.Close()

		spec := config.EngineSpec{
			Kind:        OpenAIHTTPDriverKind,
			Endpoint:    srv.URL,
			QuotaBucket: "openai-budget",
		}
		qcfg := config.QuotaConfig{
			Mode: "budget_rate",
			Buckets: map[string]config.QuotaBucketConfig{
				"openai-budget": {
					Mode:                   "budget_rate",
					DailyCostUSDLimit:      100.0,
					PricingInputPerM:       1.0,
					PricingCachedInputPerM: 0.5,
					PricingOutputPerM:      1000.0,
				},
			},
		}
		ecfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{"openai-b": spec}}
		recStore := newRecordingQuotaUsageStore()
		cg := quota.NewCompositeGuard(qcfg, ecfg, recStore, quota.WithCompositeClock(fc))

		mgr := NewWorkerManager(
			WithClock(fc),
			WithQuotaGuard(cg),
			WithOpenAIHTTPClient(srv.Client()),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       "s-budget-abort",
			EngineID:        "openai-b",
			EngineSpec:      spec,
			ModelID:         "m-b",
			Profile:         defaultProfile(),
			WorktreePath:    worktree,
			DisableAllTools: true,
			RuntimeDir:      runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-budget-abort: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{
			SessionID:          "s-budget-abort",
			TurnSeq:            1,
			UserPrompt:         "stream within budget",
			MaxCostUSDOverride: 0.05,
		})
		if err != nil {
			t.Fatalf("mid-stream max_cost_usd RunTurn returned error: %v", err)
		}
		if res.StopReason != "max_cost_usd" {
			t.Fatalf("StopReason = %q, want max_cost_usd", res.StopReason)
		}
		if res.AssistantText != chunk1+chunk2 || strings.Contains(res.AssistantText, "NEVER-SEEN-AFTER-BUDGET") {
			t.Fatalf("AssistantText = len %d (contains chunk3=%v), want exact chunk1+chunk2", len(res.AssistantText), strings.Contains(res.AssistantText, "NEVER-SEEN-AFTER-BUDGET"))
		}
		entries := recStore.SnapshotEntries()
		if len(entries) != 1 || entries[0].Bucket != "openai-budget" || entries[0].Usage.OutputTokens != 70 || entries[0].Usage.EstimatedUSD < 0.05 {
			t.Fatalf("recorded budget-abort usage = %+v, want 1 entry with OutputTokens=70 and EstimatedUSD>=0.05", entries)
		}
	})
}

func TestOpenAIHTTPSteerSingleTraceAndUnconsumedDrain(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	t.Run("midturn_steer_emits_single_trace_step", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC))
		call1Ready := make(chan struct{})
		steerSent := make(chan struct{})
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
				close(call1Ready)
				select {
				case <-steerSent:
				case <-r.Context().Done():
					return
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "part1. "}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "part2."}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
		defer mgr.Shutdown(ctx)

		sid := "s-openai-single-steer"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-st",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsMidTurnSteer: true},
			ModelID:      "m-st",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		doneCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "run steer test"})
			doneCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-call1Ready:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for HTTP call 1")
		}
		deliv, serr := mgr.Steer(ctx, sid, "focus on edge cases")
		close(steerSent)
		if serr != nil || deliv.Mode != "steer" || deliv.TurnSeq != 1 {
			t.Fatalf("mid-turn Steer = (%+v, %v), want {Mode:steer TurnSeq:1}", deliv, serr)
		}

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for steer turn completion")
		}
		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if out.res.StopReason != "end_turn" || out.res.AssistantText != "part1. part2." || len(out.res.UnconsumedSteers) != 0 {
			t.Fatalf("TurnResult = (stop=%q text=%q unconsumed=%v), want (end_turn, part1. part2., [])",
				out.res.StopReason, out.res.AssistantText, out.res.UnconsumedSteers)
		}
		if out.res.Trace == nil {
			t.Fatal("TurnTrace is nil")
		}
		var steerSteps []TurnStepTrace
		for _, st := range out.res.Trace.Steps {
			if st.Kind == "steer" {
				steerSteps = append(steerSteps, st)
			}
		}
		if len(steerSteps) != 1 || steerSteps[0].ID != "st-1" || steerSteps[0].Text != "focus on edge cases" {
			t.Fatalf("TurnTrace steer steps = %+v, want exactly 1 step {ID:st-1 Text:'focus on edge cases'}", steerSteps)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 2 {
			t.Fatalf("HTTP calls = %d, want 2", len(gotReqs))
		}
		lastMsg := mustUnmarshalJSONString(t, gotReqs[1].Messages[len(gotReqs[1].Messages)-1]["content"])
		if lastMsg != "[User mid-turn steer]: focus on edge cases" {
			t.Fatalf("req[1] steer message = %q, want [User mid-turn steer]: focus on edge cases", lastMsg)
		}
	})

	t.Run("unconsumed_steers_drain_on_max_tool_steps_exit", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 15, 10, 0, 0, time.UTC))
		synthReady := make(chan struct{})
		steersQueued := make(chan struct{})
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
			switch callIdx.Add(1) {
			case 1:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": "call_step_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": `{"path":"a.go"}`}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			case 2:
				close(synthReady)
				select {
				case <-steersQueued:
				case <-r.Context().Done():
					return
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "max-steps-synthesis"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			default:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "turn2-clean"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
			}
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "file-a"}}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		sid := "s-openai-unconsumed-drain"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-drain",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsMidTurnSteer: true},
			ModelID:      "m-drain",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		doneCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{
				SessionID:            sid,
				TurnSeq:              1,
				UserPrompt:           "hit max tool steps",
				MaxToolStepsOverride: 1,
			})
			doneCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-synthReady:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for final synthesis call")
		}
		d1, err1 := mgr.Steer(ctx, sid, "late steer one")
		d2, err2 := mgr.Steer(ctx, sid, "late steer two")
		close(steersQueued)
		if err1 != nil || d1.Mode != "steer" || err2 != nil || d2.Mode != "steer" {
			t.Fatalf("late Steer results = (%+v,%v) (%+v,%v), want both Mode=steer", d1, err1, d2, err2)
		}

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for max_tool_steps turn completion")
		}
		if out.err != nil {
			t.Fatalf("max_tool_steps RunTurn failed: %v", out.err)
		}
		wantUnconsumed := []string{"late steer one", "late steer two"}
		if out.res.StopReason != "max_tool_steps" || out.res.AssistantText != "max-steps-synthesis" ||
			out.res.ToolCalls != 1 || !reflect.DeepEqual(out.res.UnconsumedSteers, wantUnconsumed) {
			t.Fatalf("Turn 1 outcome = (stop=%q text=%q tools=%d unconsumed=%v), want (max_tool_steps, max-steps-synthesis, 1, %v)",
				out.res.StopReason, out.res.AssistantText, out.res.ToolCalls, out.res.UnconsumedSteers, wantUnconsumed)
		}

		res2, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "follow up"})
		if err != nil || res2.AssistantText != "turn2-clean" || len(res2.UnconsumedSteers) != 0 {
			t.Fatalf("Turn 2 = (%+v, %v), want turn2-clean with 0 unconsumed steers", res2, err)
		}
		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 3 {
			t.Fatalf("HTTP calls = %d, want 3", len(gotReqs))
		}
		for i, msg := range gotReqs[2].Messages {
			if strings.Contains(string(msg["content"]), "late steer") {
				t.Fatalf("Turn 2 messages[%d] leaked drained unconsumed steer: %s", i, string(msg["content"]))
			}
		}
	})
}

func TestACPSubprocessSemaphoreReleaseOnQuotaWaitPinOnTurnEndAndEphemeralWait(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	t.Run("subprocess_semaphore_released_during_midturn_quota_wait", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 15, 20, 0, 0, time.UTC))
		waitTrue := true
		specA := config.EngineSpec{Kind: "sub_quota_wait", QuotaBucket: "sub-429-bucket"}
		specB := config.EngineSpec{Kind: "sub_quota_wait", QuotaBucket: "sub-other-bucket"}
		qcfg := config.QuotaConfig{
			Mode:               "budget_rate",
			WaitOnExhaustion:   true,
			WaitPollIntervalS:  5,
			MaxWaitS:           120,
			CircuitBreaker429S: 10,
			Buckets: map[string]config.QuotaBucketConfig{
				"sub-429-bucket":   {Mode: "budget_rate", DailyCostUSDLimit: 100.0, WaitOnExhaustion: &waitTrue},
				"sub-other-bucket": {Mode: "budget_rate", DailyCostUSDLimit: 100.0, WaitOnExhaustion: &waitTrue},
			},
		}
		ecfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{
			"eng-sub-a": specA,
			"eng-sub-b": specB,
		}}
		cg := quota.NewCompositeGuard(qcfg, ecfg, nil, quota.WithCompositeClock(fc))

		inQuotaWait := make(chan struct{})
		releaseQuotaWait := make(chan struct{})
		var inWaitOnce sync.Once
		var pidSeq atomic.Int32
		pidSeq.Store(3000)
		var attemptsA atomic.Int32

		mgr := NewWorkerManager(
			WithClock(fc),
			WithQuotaGuard(cg),
			WithQuotaWaitConfig(qcfg),
			WithMaxConcurrentSubprocesses(2), // 1 top-level slot + 1 child-reserved slot
			WithManagerLimits(4, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithQuotaWaitSleep(func(wctx context.Context, d time.Duration) error {
				inWaitOnce.Do(func() { close(inQuotaWait) })
				select {
				case <-releaseQuotaWait:
					fc.Advance(d)
					return nil
				case <-wctx.Done():
					return wctx.Err()
				}
			}),
			WithDriverFactory("sub_quota_wait", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				return &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
						if sid == "s-sub-a" {
							if attemptsA.Add(1) == 1 {
								return SessionPromptResult{}, errors.New("429 rate_limit_error")
							}
							return SessionPromptResult{Text: "sub-a-recovered", StopReason: "end_turn"}, nil
						}
						return SessionPromptResult{Text: "sub-b-ok", StopReason: "end_turn"}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       "s-sub-a",
			EngineID:        "eng-sub-a",
			EngineSpec:      specA,
			ModelID:         "m-sub-a",
			Profile:         defaultProfile(),
			WorktreePath:    worktree,
			SubprocessDepth: 0,
			RuntimeDir:      runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-sub-a: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:       "s-sub-b",
			EngineID:        "eng-sub-b",
			EngineSpec:      specB,
			ModelID:         "m-sub-b",
			Profile:         defaultProfile(),
			WorktreePath:    worktree,
			SubprocessDepth: 0,
			RuntimeDir:      runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-sub-b: %v", err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		aDone := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-sub-a", TurnSeq: 1, UserPrompt: "hit 429 then wait"})
			aDone <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-inQuotaWait:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for s-sub-a to enter mid-turn quota wait")
		}

		mgr.subprocSem.mu.Lock()
		inUseDuringWait := mgr.subprocSem.inUse
		mgr.subprocSem.mu.Unlock()
		if inUseDuringWait != 0 {
			t.Fatalf("subprocess semaphore inUse during quota wait = %d, want 0 (permit must be released)", inUseDuringWait)
		}

		// With only 1 top-level slot (maxConcurrent=2), s-sub-b can only run if s-sub-a released its permit.
		bRes, bErr := mgr.RunTurn(waitCtx, TurnRequest{SessionID: "s-sub-b", TurnSeq: 1, UserPrompt: "run while A waits"})
		if bErr != nil || bRes.AssistantText != "sub-b-ok" {
			t.Fatalf("s-sub-b while s-sub-a in quota wait = (%+v, %v), want sub-b-ok", bRes, bErr)
		}

		close(releaseQuotaWait)
		var aOut turnOut
		select {
		case aOut = <-aDone:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for s-sub-a recovery after quota wait")
		}
		if aOut.err != nil || aOut.res.AssistantText != "sub-a-recovered" || aOut.res.Retries != 1 {
			t.Fatalf("s-sub-a outcome = (%+v, %v), want (sub-a-recovered, retries=1)", aOut.res, aOut.err)
		}
		mgr.subprocSem.mu.Lock()
		finalInUse := mgr.subprocSem.inUse
		finalWaiters := len(mgr.subprocSem.waiters)
		mgr.subprocSem.mu.Unlock()
		if finalInUse != 0 || finalWaiters != 0 {
			t.Fatalf("semaphore after recovery = (inUse=%d waiters=%d), want (0, 0)", finalInUse, finalWaiters)
		}
	})

	t.Run("pin_on_turn_end_atomic_and_unpin_releases_cleanly", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 15, 30, 0, 0, time.UTC))
		var pidSeq atomic.Int32
		pidSeq.Store(3100)
		var drvMu sync.Mutex
		drivers := make(map[string]*stubControlledSubprocDriver)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithMaxConcurrentSubprocesses(4),
			WithManagerLimits(1, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory("pin_end_subproc", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				d := &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
				}
				drvMu.Lock()
				drivers[cfg.SessionID] = d
				drvMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-pin-end",
			EngineID:     "eng-pin",
			EngineSpec:   config.EngineSpec{Kind: "pin_end_subproc"},
			ModelID:      "m-pin",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			PinOnTurnEnd: true,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-pin-end: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-evictor",
			EngineID:     "eng-pin",
			EngineSpec:   config.EngineSpec{Kind: "pin_end_subproc"},
			ModelID:      "m-pin",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-evictor: %v", err)
		}

		if res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-pin-end", TurnSeq: 1, UserPrompt: "pin atomically"}); err != nil || res.AssistantText != "subproc-ok" {
			t.Fatalf("s-pin-end Turn 1 = (%+v, %v), want subproc-ok", res, err)
		}
		drvMu.Lock()
		pinnedDrv := drivers["s-pin-end"]
		drvMu.Unlock()
		if pinnedDrv == nil || !pinnedDrv.Alive() {
			t.Fatalf("pinnedDrv = %v (alive=%v), want alive immediately after RunTurn", pinnedDrv, pinnedDrv != nil && pinnedDrv.Alive())
		}

		// Before PinSessionDriver is even called, competing LRU eviction (maxWarm=1) and idle reaping must NOT evict pinnedDrv.
		fc.Advance(10 * time.Second)
		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-evictor", TurnSeq: 1, UserPrompt: "attempt lru eviction"}); err != nil {
			t.Fatalf("s-evictor RunTurn: %v", err)
		}
		mgr.SetMaxWarmWorkers(1)
		fc.Advance(700 * time.Second)
		if reaped := mgr.ReapIdle(); reaped != 0 {
			t.Fatalf("ReapIdle while turn-end pinned = %d, want 0", reaped)
		}

		drvMu.Lock()
		evictorDrv := drivers["s-evictor"]
		drvMu.Unlock()
		if !pinnedDrv.Alive() || evictorDrv == nil || evictorDrv.Alive() {
			t.Fatalf("after eviction+reap: pinnedAlive=%v evictorAlive=%v, want (true, false)",
				pinnedDrv.Alive(), evictorDrv != nil && evictorDrv.Alive())
		}

		// PinSessionDriver adopts the turn-end pin without double-pinning.
		unpin, ok := mgr.PinSessionDriver("s-pin-end")
		if !ok || unpin == nil {
			t.Fatalf("PinSessionDriver(s-pin-end) = (%v, %v), want (non-nil, true)", unpin != nil, ok)
		}
		mgr.mu.Lock()
		pinCount := mgr.driverPins[pinnedDrv]
		mgr.mu.Unlock()
		mgr.subprocSem.mu.Lock()
		semWhilePinned := mgr.subprocSem.inUse
		mgr.subprocSem.mu.Unlock()
		if pinCount != 1 || semWhilePinned != 1 {
			t.Fatalf("adopted pin state = (pinCount=%d semInUse=%d), want (1, 1)", pinCount, semWhilePinned)
		}
		if reaped := mgr.ReapIdle(); reaped != 0 || !pinnedDrv.Alive() {
			t.Fatalf("ReapIdle while adopted-pinned = (reaped=%d alive=%v), want (0, true)", reaped, pinnedDrv.Alive())
		}

		// Idempotent unpin releases both driver pin and adopted subprocess permit cleanly.
		unpin()
		unpin()
		mgr.mu.Lock()
		pinCountAfter := mgr.driverPins[pinnedDrv]
		mgr.mu.Unlock()
		mgr.subprocSem.mu.Lock()
		semAfterUnpin := mgr.subprocSem.inUse
		mgr.subprocSem.mu.Unlock()
		if pinCountAfter != 0 || semAfterUnpin != 0 {
			t.Fatalf("after unpin = (pinCount=%d semInUse=%d), want (0, 0)", pinCountAfter, semAfterUnpin)
		}
		if reaped := mgr.ReapIdle(); reaped != 1 || pinnedDrv.Alive() || mgr.ActiveWarmWorkers() != 0 {
			t.Fatalf("ReapIdle after unpin = (reaped=%d alive=%v warm=%d), want (1, false, 0)",
				reaped, pinnedDrv.Alive(), mgr.ActiveWarmWorkers())
		}
	})

	t.Run("ephemeral_quota_wait_suppresses_callback_and_persistent_bus_events", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 15, 40, 0, 0, time.UTC))
		bus := notify.NewEventBus(64)
		sub := bus.Subscribe(256)
		defer sub.Close()

		waitTrue := true
		spec := config.EngineSpec{Kind: "eph_qwait_subproc", QuotaBucket: "eph-wait-bucket"}
		qcfg := config.QuotaConfig{
			Mode:               "budget_rate",
			WaitOnExhaustion:   true,
			WaitPollIntervalS:  5,
			MaxWaitS:           120,
			CircuitBreaker429S: 10,
			Buckets: map[string]config.QuotaBucketConfig{
				"eph-wait-bucket": {Mode: "budget_rate", DailyCostUSDLimit: 10.0, WaitOnExhaustion: &waitTrue},
			},
		}
		ecfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{"eng-eph-qw": spec}}
		cg := quota.NewCompositeGuard(qcfg, ecfg, nil, quota.WithCompositeClock(fc))
		cg.Record429WithTTL("eph-wait-bucket", 10*time.Second)

		var waitCallbacks atomic.Int32
		var sleepCalls atomic.Int32
		var ephAttempts atomic.Int32
		var pidSeq atomic.Int32
		pidSeq.Store(3200)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithEventBus(bus),
			WithQuotaGuard(cg),
			WithQuotaWaitConfig(qcfg),
			WithQuotaWaitCallback(func(_ string, _ quota.Status, _ time.Time, _ int) {
				waitCallbacks.Add(1)
			}),
			WithQuotaWaitSleep(func(_ context.Context, d time.Duration) error {
				sleepCalls.Add(1)
				fc.Advance(d)
				return nil
			}),
			WithDriverFactory("eph_qwait_subproc", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				return &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
						if sid == "s-eph-qwait" {
							if ephAttempts.Add(1) == 1 {
								return SessionPromptResult{}, errors.New("429 rate_limit_error")
							}
							return SessionPromptResult{Text: "eph-recovered", StopReason: "end_turn"}, nil
						}
						return SessionPromptResult{Text: "persist-recovered", StopReason: "end_turn"}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-eph-qwait",
			EngineID:     "eng-eph-qw",
			EngineSpec:   spec,
			ModelID:      "m-eph-qw",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Ephemeral:    true,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-eph-qwait: %v", err)
		}
		eres, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-eph-qwait", TurnSeq: 1, UserPrompt: "ephemeral wait"})
		if err != nil || eres.AssistantText != "eph-recovered" || eres.Retries != 1 {
			t.Fatalf("ephemeral quota wait RunTurn = (%+v, %v), want (eph-recovered, retries=1)", eres, err)
		}
		if sleepCalls.Load() != 2 || waitCallbacks.Load() != 0 {
			t.Fatalf("ephemeral quota wait counts = (sleeps=%d callbacks=%d), want (2, 0)", sleepCalls.Load(), waitCallbacks.Load())
		}

		ephStatusEvents := 0
		ephSessionEvents := 0
	drainEph:
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind == "status" {
					ephStatusEvents++
				}
				if ev.SessionID == "s-eph-qwait" {
					ephSessionEvents++
				}
			default:
				break drainEph
			}
		}
		if ephStatusEvents != 0 || ephSessionEvents != 0 {
			t.Fatalf("ephemeral quota wait published bus events = (status=%d session=%d), want (0, 0)", ephStatusEvents, ephSessionEvents)
		}

		// Control: non-ephemeral session waiting on the same bucket DOES invoke callback and publish status event.
		cg.Record429WithTTL("eph-wait-bucket", 10*time.Second)
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    "s-persist-qwait",
			EngineID:     "eng-eph-qw",
			EngineSpec:   spec,
			ModelID:      "m-eph-qw",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession s-persist-qwait: %v", err)
		}
		pres, err := mgr.RunTurn(ctx, TurnRequest{SessionID: "s-persist-qwait", TurnSeq: 1, UserPrompt: "persistent wait"})
		if err != nil || pres.AssistantText != "persist-recovered" {
			t.Fatalf("persistent control RunTurn = (%+v, %v), want persist-recovered", pres, err)
		}
		if sleepCalls.Load() != 3 || waitCallbacks.Load() != 1 {
			t.Fatalf("persistent control counts = (sleeps=%d callbacks=%d), want (3, 1)", sleepCalls.Load(), waitCallbacks.Load())
		}
		persistStatusEvents := 0
	drainPersist:
		for {
			select {
			case ev := <-sub.C():
				if ev.Kind == "status" && ev.SessionID == "s-persist-qwait" && strings.Contains(ev.Summary, "waiting for quota recovery") {
					persistStatusEvents++
				}
			default:
				break drainPersist
			}
		}
		if persistStatusEvents != 1 {
			t.Fatalf("persistent control status events = %d, want 1", persistStatusEvents)
		}
	})
}

func TestACPIdlePinnedSubprocessPreemptionAndAdoptedPermitCleanup(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	type turnOut struct {
		res TurnResult
		err error
	}
	semState := func(mgr *WorkerManager) (inUse, waiters int) {
		mgr.subprocSem.mu.Lock()
		inUse = mgr.subprocSem.inUse
		waiters = len(mgr.subprocSem.waiters)
		mgr.subprocSem.mu.Unlock()
		return inUse, waiters
	}
	pinState := func(mgr *WorkerManager, drv EngineDriver) (drvPins, totalPins int) {
		mgr.mu.Lock()
		drvPins = mgr.driverPins[drv]
		totalPins = len(mgr.driverPins)
		mgr.mu.Unlock()
		return drvPins, totalPins
	}
	waitSignal := func(t *testing.T, ch <-chan struct{}, label string) {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		select {
		case <-ch:
		case <-wctx.Done():
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	waitTurn := func(t *testing.T, ch <-chan turnOut, label string) turnOut {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		select {
		case out := <-ch:
			return out
		case <-wctx.Done():
			t.Fatalf("timed out waiting for %s", label)
			return turnOut{}
		}
	}

	t.Run("sibling_deadlock_prevention_under_max_concurrent_2", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC))
		parentEntered := make(chan struct{})
		parentRelease := make(chan struct{})
		var pidSeq atomic.Int32
		pidSeq.Store(4100)
		var drvMu sync.Mutex
		drivers := make(map[string]*stubControlledSubprocDriver)

		const (
			parentSID = "s-preempt-parent"
			anchorSID = "s-preempt-anchor"
			lensSID   = "s-preempt-lens"
		)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithMaxConcurrentSubprocesses(2),
			WithManagerLimits(4, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory(DefaultDriverKind, func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				d := &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(pctx context.Context, _ string) (SessionPromptResult, error) {
						if sid == parentSID {
							select {
							case <-parentEntered:
							default:
								close(parentEntered)
							}
							select {
							case <-parentRelease:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						}
						return SessionPromptResult{Text: "done-" + sid, StopReason: "end_turn"}, nil
					},
				}
				drvMu.Lock()
				drivers[sid] = d
				drvMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		for _, item := range []struct {
			id    string
			depth int
			pin   bool
		}{
			{parentSID, 0, false},
			{anchorSID, 1, true},
			{lensSID, 1, false},
		} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       item.id,
				EngineID:        "eng-acp-preempt",
				EngineSpec:      config.EngineSpec{Kind: DefaultDriverKind},
				ModelID:         "m-acp-preempt",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				SubprocessDepth: item.depth,
				PinOnTurnEnd:    item.pin,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", item.id, err)
			}
		}

		parentDone := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: parentSID, TurnSeq: 1, UserPrompt: "parent hold slot 1"})
			parentDone <- turnOut{res: r, err: err}
		}()
		waitSignal(t, parentEntered, "depth-0 parent prompt entry")
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after depth-0 start = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		turnCtx, cancelTurn := context.WithTimeout(ctx, 5*time.Second)
		defer cancelTurn()

		anchorRes, anchorErr := mgr.RunTurn(turnCtx, TurnRequest{SessionID: anchorSID, TurnSeq: 1, UserPrompt: "anchor phase 1"})
		if anchorErr != nil || anchorRes.AssistantText != "done-"+anchorSID {
			t.Fatalf("anchor Turn 1 = (%+v, %v), want done-%s", anchorRes, anchorErr, anchorSID)
		}
		drvMu.Lock()
		anchorDrv := drivers[anchorSID]
		drvMu.Unlock()
		if anchorDrv == nil || !anchorDrv.Alive() {
			t.Fatalf("anchor driver after Turn 1 = %v (alive=%v), want alive", anchorDrv, anchorDrv != nil && anchorDrv.Alive())
		}
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem after anchor Turn 1 PinOnTurnEnd = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}

		unpin, ok := mgr.PinSessionDriver(anchorSID)
		if !ok || unpin == nil {
			t.Fatalf("PinSessionDriver(%s) = (%v, %v), want (non-nil, true)", anchorSID, unpin != nil, ok)
		}
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem after PinSessionDriver = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, anchorDrv); dp != 1 || tp != 1 {
			t.Fatalf("driverPins after adoption = (drv=%d total=%d), want (1, 1)", dp, tp)
		}

		fc.Advance(5 * time.Second)
		lensRes, lensErr := mgr.RunTurn(turnCtx, TurnRequest{SessionID: lensSID, TurnSeq: 1, UserPrompt: "lens phase 1"})
		if lensErr != nil || lensRes.AssistantText != "done-"+lensSID {
			t.Fatalf("sibling lens Turn 1 under contention = (%+v, %v), want done-%s", lensRes, lensErr, lensSID)
		}
		if anchorDrv.Alive() {
			t.Fatal("idle pinned anchor driver remained alive; expected preemption under max_concurrent_subprocesses=2")
		}
		if dp, tp := pinState(mgr, anchorDrv); dp != 0 || tp != 0 {
			t.Fatalf("driverPins after preemption = (drv=%d total=%d), want (0, 0)", dp, tp)
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after lens completion = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		// Calling unpin() after preemption must be a safe idempotent no-op without stealing the parent's slot.
		unpin()
		unpin()
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after post-preemption unpin() = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, anchorDrv); dp != 0 || tp != 0 {
			t.Fatalf("driverPins after post-preemption unpin() = (drv=%d total=%d), want (0, 0)", dp, tp)
		}

		close(parentRelease)
		pOut := waitTurn(t, parentDone, "depth-0 parent completion")
		if pOut.err != nil || pOut.res.AssistantText != "done-"+parentSID {
			t.Fatalf("parent Turn 1 = (%+v, %v), want done-%s", pOut.res, pOut.err, parentSID)
		}
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("final sem after parent release = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
	})

	t.Run("uncontended_anchor_stays_warm_across_phase1_to_phase2", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 10, 0, 0, time.UTC))
		parentEntered := make(chan struct{})
		parentRelease := make(chan struct{})
		var pidSeq atomic.Int32
		pidSeq.Store(4200)
		var drvMu sync.Mutex
		drivers := make(map[string]*stubControlledSubprocDriver)
		spawnCounts := make(map[string]int)

		const (
			parentSID = "s-warm-parent"
			anchorSID = "s-warm-anchor"
			lensSID   = "s-warm-lens"
		)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithMaxConcurrentSubprocesses(4),
			WithManagerLimits(4, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory(DefaultDriverKind, func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				d := &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(pctx context.Context, _ string) (SessionPromptResult, error) {
						if sid == parentSID {
							select {
							case <-parentEntered:
							default:
								close(parentEntered)
							}
							select {
							case <-parentRelease:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						}
						return SessionPromptResult{Text: "done-" + sid, StopReason: "end_turn"}, nil
					},
				}
				drvMu.Lock()
				drivers[sid] = d
				spawnCounts[sid]++
				drvMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		for _, item := range []struct {
			id    string
			depth int
			pin   bool
		}{
			{parentSID, 0, false},
			{anchorSID, 1, true},
			{lensSID, 1, false},
		} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       item.id,
				EngineID:        "eng-acp-warm",
				EngineSpec:      config.EngineSpec{Kind: DefaultDriverKind},
				ModelID:         "m-acp-warm",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				SubprocessDepth: item.depth,
				PinOnTurnEnd:    item.pin,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", item.id, err)
			}
		}

		parentDone := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: parentSID, TurnSeq: 1, UserPrompt: "parent hold slot 1"})
			parentDone <- turnOut{res: r, err: err}
		}()
		waitSignal(t, parentEntered, "uncontended depth-0 parent prompt entry")

		turnCtx, cancelTurn := context.WithTimeout(ctx, 5*time.Second)
		defer cancelTurn()

		// Phase 1: Anchor completes Turn 1 and pins its warm driver.
		a1Res, a1Err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: anchorSID, TurnSeq: 1, UserPrompt: "anchor phase 1"})
		if a1Err != nil || a1Res.AssistantText != "done-"+anchorSID {
			t.Fatalf("anchor Phase 1 = (%+v, %v), want done-%s", a1Res, a1Err, anchorSID)
		}
		unpin, ok := mgr.PinSessionDriver(anchorSID)
		if !ok || unpin == nil {
			t.Fatalf("PinSessionDriver(%s) = (%v, %v), want (non-nil, true)", anchorSID, unpin != nil, ok)
		}
		drvMu.Lock()
		anchorDrv := drivers[anchorSID]
		anchorSpawns1 := spawnCounts[anchorSID]
		drvMu.Unlock()
		if anchorDrv == nil || !anchorDrv.Alive() || anchorSpawns1 != 1 {
			t.Fatalf("anchor state after Phase 1 = (drv=%v alive=%v spawns=%d), want alive with 1 spawn",
				anchorDrv != nil, anchorDrv != nil && anchorDrv.Alive(), anchorSpawns1)
		}
		anchorPID := anchorDrv.PID()
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem after uncontended anchor pin = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}

		// Sibling Lens runs in slot 3 without preempting the pinned Anchor under cap=4.
		fc.Advance(5 * time.Second)
		lRes, lErr := mgr.RunTurn(turnCtx, TurnRequest{SessionID: lensSID, TurnSeq: 1, UserPrompt: "lens phase 1"})
		if lErr != nil || lRes.AssistantText != "done-"+lensSID {
			t.Fatalf("uncontended sibling lens Turn 1 = (%+v, %v), want done-%s", lRes, lErr, lensSID)
		}
		if !anchorDrv.Alive() || mgr.WorkerPID(anchorSID) != anchorPID {
			t.Fatalf("anchor was unexpectedly preempted when uncontended (alive=%v pid=%d want=%d)",
				anchorDrv.Alive(), mgr.WorkerPID(anchorSID), anchorPID)
		}
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem after uncontended lens = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}

		// Phase 2: Anchor reuses the exact same warm driver and borrowed adoptedPinPermit.
		fc.Advance(10 * time.Second)
		a2Res, a2Err := mgr.RunTurn(turnCtx, TurnRequest{SessionID: anchorSID, TurnSeq: 2, UserPrompt: "anchor phase 2"})
		if a2Err != nil || a2Res.AssistantText != "done-"+anchorSID {
			t.Fatalf("anchor Phase 2 = (%+v, %v), want done-%s", a2Res, a2Err, anchorSID)
		}
		drvMu.Lock()
		anchorDrvAfter := drivers[anchorSID]
		anchorSpawns2 := spawnCounts[anchorSID]
		drvMu.Unlock()
		if anchorDrvAfter != anchorDrv || !anchorDrv.Alive() || mgr.WorkerPID(anchorSID) != anchorPID || anchorSpawns2 != 1 {
			t.Fatalf("anchor Phase 2 driver reuse failed (same=%v alive=%v pid=%d wantPID=%d spawns=%d)",
				anchorDrvAfter == anchorDrv, anchorDrv.Alive(), mgr.WorkerPID(anchorSID), anchorPID, anchorSpawns2)
		}
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem after anchor Phase 2 = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, anchorDrv); dp != 1 || tp != 1 {
			t.Fatalf("driverPins after anchor Phase 2 = (drv=%d total=%d), want (1, 1)", dp, tp)
		}

		unpin()
		unpin()
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after unpin = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, anchorDrv); dp != 0 || tp != 0 {
			t.Fatalf("driverPins after unpin = (drv=%d total=%d), want (0, 0)", dp, tp)
		}

		close(parentRelease)
		pOut := waitTurn(t, parentDone, "uncontended parent completion")
		if pOut.err != nil || pOut.res.AssistantText != "done-"+parentSID {
			t.Fatalf("parent Turn 1 = (%+v, %v), want done-%s", pOut.res, pOut.err, parentSID)
		}
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("final sem after uncontended parent release = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
	})

	t.Run("adopted_pin_permit_released_on_idle_driver_crash", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 20, 0, 0, time.UTC))
		d0Entered := make(chan struct{})
		d0Release := make(chan struct{})
		d1Entered := make(chan struct{})
		d1Release := make(chan struct{})
		var pidSeq atomic.Int32
		pidSeq.Store(4300)
		var drvMu sync.Mutex
		drivers := make(map[string]*stubControlledSubprocDriver)
		onExits := make(map[string]func())

		const (
			onExitSID = "s-crash-onexit"
			silentSID = "s-crash-silent"
			d0SID     = "s-crash-d0"
			d1SID     = "s-crash-d1"
		)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithMaxConcurrentSubprocesses(2),
			WithManagerLimits(4, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory(DefaultDriverKind, func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				d := &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(pctx context.Context, _ string) (SessionPromptResult, error) {
						switch sid {
						case d0SID:
							select {
							case <-d0Entered:
							default:
								close(d0Entered)
							}
							select {
							case <-d0Release:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						case d1SID:
							select {
							case <-d1Entered:
							default:
								close(d1Entered)
							}
							select {
							case <-d1Release:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						}
						return SessionPromptResult{Text: "done-" + sid, StopReason: "end_turn"}, nil
					},
				}
				drvMu.Lock()
				drivers[sid] = d
				onExits[sid] = cfg.Callbacks.OnExit
				drvMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		for _, item := range []struct {
			id    string
			depth int
			pin   bool
		}{
			{onExitSID, 1, true},
			{silentSID, 1, true},
			{d0SID, 0, false},
			{d1SID, 1, false},
		} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       item.id,
				EngineID:        "eng-acp-crash",
				EngineSpec:      config.EngineSpec{Kind: DefaultDriverKind},
				ModelID:         "m-acp-crash",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				SubprocessDepth: item.depth,
				PinOnTurnEnd:    item.pin,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", item.id, err)
			}
		}

		// Case A: idle driver crash that fires OnExit (handleDriverExit -> syncDriverRefsLocked -> clearAdoptedPinLocked).
		if res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: onExitSID, TurnSeq: 1, UserPrompt: "pin before onExit crash"}); err != nil || res.AssistantText != "done-"+onExitSID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", onExitSID, res, err, onExitSID)
		}
		unpinOnExit, ok := mgr.PinSessionDriver(onExitSID)
		if !ok || unpinOnExit == nil {
			t.Fatalf("PinSessionDriver(%s) = (%v, %v), want (non-nil, true)", onExitSID, unpinOnExit != nil, ok)
		}
		drvMu.Lock()
		drvOnExit := drivers[onExitSID]
		exitFn := onExits[onExitSID]
		drvMu.Unlock()
		if drvOnExit == nil || !drvOnExit.Alive() || exitFn == nil {
			t.Fatalf("onExit driver setup invalid (drv=%v alive=%v exitFn=%v)", drvOnExit != nil, drvOnExit != nil && drvOnExit.Alive(), exitFn != nil)
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem before onExit crash = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		drvOnExit.Close()
		exitFn()
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("sem after idle driver OnExit crash = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, drvOnExit); dp != 0 || tp != 0 || mgr.ActiveWarmWorkers() != 0 {
			t.Fatalf("state after idle driver OnExit crash = (drvPins=%d totalPins=%d warm=%d), want (0, 0, 0)", dp, tp, mgr.ActiveWarmWorkers())
		}
		unpinOnExit()
		unpinOnExit()
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("sem after post-crash unpin() = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}

		// Case B: silent idle driver death (!Alive() without OnExit) reaped by collectDetachedPermitsLocked on next acquire.
		if res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: silentSID, TurnSeq: 1, UserPrompt: "pin before silent crash"}); err != nil || res.AssistantText != "done-"+silentSID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", silentSID, res, err, silentSID)
		}
		unpinSilent, ok := mgr.PinSessionDriver(silentSID)
		if !ok || unpinSilent == nil {
			t.Fatalf("PinSessionDriver(%s) = (%v, %v), want (non-nil, true)", silentSID, unpinSilent != nil, ok)
		}
		drvMu.Lock()
		drvSilent := drivers[silentSID]
		drvMu.Unlock()
		if drvSilent == nil || !drvSilent.Alive() {
			t.Fatalf("silent driver setup invalid (drv=%v alive=%v)", drvSilent != nil, drvSilent != nil && drvSilent.Alive())
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem before silent crash = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		drvSilent.Close()

		// Subsequent concurrent depth-0 + depth-1 turns under max_concurrent_subprocesses=2 must acquire both slots cleanly.
		d0Done := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: d0SID, TurnSeq: 1, UserPrompt: "depth-0 after silent crash"})
			d0Done <- turnOut{res: r, err: err}
		}()
		waitSignal(t, d0Entered, "depth-0 prompt entry after silent crash")
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem with depth-0 running after silent crash = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, drvSilent); dp != 0 || tp != 0 {
			t.Fatalf("driverPins after silent crash reap = (drv=%d total=%d), want (0, 0)", dp, tp)
		}
		// Late unpin() on the crashed driver must NOT release depth-0's active permit.
		unpinSilent()
		unpinSilent()
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after late unpinSilent() while depth-0 active = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		d1Done := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: d1SID, TurnSeq: 1, UserPrompt: "depth-1 after silent crash"})
			d1Done <- turnOut{res: r, err: err}
		}()
		waitSignal(t, d1Entered, "depth-1 prompt entry concurrent with depth-0 after crash")
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem with depth-0+depth-1 running after crash = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}

		close(d1Release)
		out1 := waitTurn(t, d1Done, "depth-1 completion after crash")
		if out1.err != nil || out1.res.AssistantText != "done-"+d1SID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", d1SID, out1.res, out1.err, d1SID)
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after depth-1 completion = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		close(d0Release)
		out0 := waitTurn(t, d0Done, "depth-0 completion after crash")
		if out0.err != nil || out0.res.AssistantText != "done-"+d0SID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", d0SID, out0.res, out0.err, d0SID)
		}
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("final sem after crash recovery = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
	})

	t.Run("adopted_pin_permit_released_on_stop_all", func(t *testing.T) {
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 30, 0, 0, time.UTC))
		d0Entered := make(chan struct{})
		d0Release := make(chan struct{})
		d1Entered := make(chan struct{})
		d1Release := make(chan struct{})
		var pidSeq atomic.Int32
		pidSeq.Store(4400)
		var drvMu sync.Mutex
		drivers := make(map[string]*stubControlledSubprocDriver)

		const (
			pinnedSID = "s-stopall-pinned"
			d0SID     = "s-stopall-d0"
			d1SID     = "s-stopall-d1"
		)

		mgr := NewWorkerManager(
			WithClock(fc),
			WithMaxConcurrentSubprocesses(2),
			WithManagerLimits(4, 600*time.Second, 30*time.Second, DefaultCancelGrace, DefaultSIGTERMGrace),
			WithDriverFactory(DefaultDriverKind, func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
				sid := cfg.SessionID
				d := &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
					onPrompt: func(pctx context.Context, _ string) (SessionPromptResult, error) {
						switch sid {
						case d0SID:
							select {
							case <-d0Entered:
							default:
								close(d0Entered)
							}
							select {
							case <-d0Release:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						case d1SID:
							select {
							case <-d1Entered:
							default:
								close(d1Entered)
							}
							select {
							case <-d1Release:
							case <-pctx.Done():
								return SessionPromptResult{}, pctx.Err()
							}
						}
						return SessionPromptResult{Text: "done-" + sid, StopReason: "end_turn"}, nil
					},
				}
				drvMu.Lock()
				drivers[sid] = d
				drvMu.Unlock()
				return d, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		for _, item := range []struct {
			id    string
			depth int
			pin   bool
		}{
			{pinnedSID, 1, true},
			{d0SID, 0, false},
			{d1SID, 1, false},
		} {
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       item.id,
				EngineID:        "eng-acp-stopall",
				EngineSpec:      config.EngineSpec{Kind: DefaultDriverKind},
				ModelID:         "m-acp-stopall",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				SubprocessDepth: item.depth,
				PinOnTurnEnd:    item.pin,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", item.id, err)
			}
		}

		if res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: pinnedSID, TurnSeq: 1, UserPrompt: "pin before StopAll"}); err != nil || res.AssistantText != "done-"+pinnedSID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", pinnedSID, res, err, pinnedSID)
		}
		unpin, ok := mgr.PinSessionDriver(pinnedSID)
		if !ok || unpin == nil {
			t.Fatalf("PinSessionDriver(%s) = (%v, %v), want (non-nil, true)", pinnedSID, unpin != nil, ok)
		}
		drvMu.Lock()
		pinnedDrv := drivers[pinnedSID]
		drvMu.Unlock()
		if pinnedDrv == nil || !pinnedDrv.Alive() {
			t.Fatalf("pinned driver before StopAll = %v (alive=%v), want alive", pinnedDrv != nil, pinnedDrv != nil && pinnedDrv.Alive())
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem before StopAll = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, pinnedDrv); dp != 1 || tp != 1 {
			t.Fatalf("driverPins before StopAll = (drv=%d total=%d), want (1, 1)", dp, tp)
		}

		mgr.StopAll(ctx)
		if pinnedDrv.Alive() || mgr.ActiveWarmWorkers() != 0 {
			t.Fatalf("after StopAll = (alive=%v warm=%d), want (false, 0)", pinnedDrv.Alive(), mgr.ActiveWarmWorkers())
		}
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("sem after StopAll = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
		if dp, tp := pinState(mgr, pinnedDrv); dp != 0 || tp != 0 {
			t.Fatalf("driverPins after StopAll = (drv=%d total=%d), want (0, 0)", dp, tp)
		}

		// Calling unpin() after StopAll must be a safe idempotent no-op.
		unpin()
		unpin()
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("sem after post-StopAll unpin() = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}

		// Subsequent depth-0 + depth-1 turns under max_concurrent_subprocesses=2 acquire both slots cleanly.
		d0Done := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: d0SID, TurnSeq: 1, UserPrompt: "depth-0 after StopAll"})
			d0Done <- turnOut{res: r, err: err}
		}()
		waitSignal(t, d0Entered, "depth-0 prompt entry after StopAll")
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem with depth-0 running after StopAll = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		d1Done := make(chan turnOut, 1)
		go func() {
			r, err := mgr.RunTurn(ctx, TurnRequest{SessionID: d1SID, TurnSeq: 1, UserPrompt: "depth-1 after StopAll"})
			d1Done <- turnOut{res: r, err: err}
		}()
		waitSignal(t, d1Entered, "depth-1 prompt entry after StopAll")
		if inUse, waiters := semState(mgr); inUse != 2 || waiters != 0 {
			t.Fatalf("sem with depth-0+depth-1 running after StopAll = (inUse=%d waiters=%d), want (2, 0)", inUse, waiters)
		}

		close(d1Release)
		out1 := waitTurn(t, d1Done, "depth-1 completion after StopAll")
		if out1.err != nil || out1.res.AssistantText != "done-"+d1SID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", d1SID, out1.res, out1.err, d1SID)
		}
		if inUse, waiters := semState(mgr); inUse != 1 || waiters != 0 {
			t.Fatalf("sem after depth-1 completion = (inUse=%d waiters=%d), want (1, 0)", inUse, waiters)
		}

		close(d0Release)
		out0 := waitTurn(t, d0Done, "depth-0 completion after StopAll")
		if out0.err != nil || out0.res.AssistantText != "done-"+d0SID {
			t.Fatalf("%s Turn 1 = (%+v, %v), want done-%s", d0SID, out0.res, out0.err, d0SID)
		}
		if inUse, waiters := semState(mgr); inUse != 0 || waiters != 0 {
			t.Fatalf("final sem after StopAll recovery = (inUse=%d waiters=%d), want (0, 0)", inUse, waiters)
		}
	})
}

func TestOpenAIHTTPReasoningEffortHTTP400Fallback(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name        string
		startEffort string
		// reject maps a requested reasoning_effort value ("" means the key was omitted,
		// "*" matches anything) to the HTTP 400 error message returned by the server.
		reject   map[string]string
		wantReqs []string
		wantErr  []string
	}{
		{
			name:        "max_rejected_steps_down_to_high",
			startEffort: "max",
			reject:      map[string]string{"max": "unsupported reasoning_effort: max"},
			wantReqs:    []string{"max", "high"},
		},
		{
			name:        "high_rejected_omits_reasoning_effort",
			startEffort: "high",
			reject:      map[string]string{"high": "unknown parameter reasoning_effort"},
			wantReqs:    []string{"high", ""},
		},
		{
			name:        "max_then_high_rejected_then_omitted",
			startEffort: "max",
			reject: map[string]string{
				"max":  "unsupported reasoning_effort: max",
				"high": "unsupported reasoning_effort: high",
			},
			wantReqs: []string{"max", "high", ""},
		},
		{
			name:        "unrelated_http_400_fails_without_fallback",
			startEffort: "high",
			reject:      map[string]string{"*": "invalid messages payload"},
			wantReqs:    []string{"high"},
			wantErr:     []string{"HTTP 400", "invalid messages"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, runtimeDir, worktree := newIsolatedEnv(t)
			fc := config.NewFakeClock(time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC))

			var reqMu sync.Mutex
			var efforts []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				creq := decodeCapturedOpenAIReq(t, r)
				eff := ""
				if creq.HasEffortKey {
					eff = creq.ReasoningEffort
				}
				reqMu.Lock()
				efforts = append(efforts, eff)
				reqMu.Unlock()

				msg, rejected := tc.reject[eff]
				if !rejected {
					msg, rejected = tc.reject["*"]
				}
				if rejected {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					if _, werr := fmt.Fprintf(w, `{"error":{"message":%q}}`, msg); werr != nil {
						t.Errorf("write HTTP 400 body: %v", werr)
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{
						"index":         0,
						"delta":         map[string]any{"content": "fallback-ok"},
						"finish_reason": "stop",
					}},
				})
				writeOpenAISSEDone(t, w, flusher)
			}))
			defer srv.Close()

			spec := config.EngineSpec{
				Kind:                    OpenAIHTTPDriverKind,
				Endpoint:                srv.URL,
				SupportsReasoningEffort: true,
			}
			sid := "s-effort-400-" + tc.name
			mgr := NewWorkerManager(
				WithClock(fc),
				WithOpenAIHTTPClient(srv.Client()),
			)
			defer mgr.Shutdown(ctx)
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       sid,
				EngineID:        "openai-effort-400",
				EngineSpec:      spec,
				ModelID:         "m-effort-400",
				Profile:         defaultProfile(),
				WorktreePath:    worktree,
				DisableAllTools: true,
				RuntimeDir:      runtimeDir,
				Effort:          tc.startEffort,
			}); err != nil {
				t.Fatalf("RegisterSession: %v", err)
			}

			res, err := mgr.RunTurn(ctx, TurnRequest{
				SessionID:  sid,
				TurnSeq:    1,
				UserPrompt: "reasoning_effort HTTP 400 probe",
			})
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("RunTurn error = %v, want success after effort step-down", err)
				}
				if res.AssistantText != "fallback-ok" {
					t.Fatalf("AssistantText = %q, want %q", res.AssistantText, "fallback-ok")
				}
			} else {
				if err == nil {
					t.Fatalf("RunTurn error = nil, want error containing %v", tc.wantErr)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("RunTurn error = %q, want it to contain %q", err.Error(), want)
					}
				}
			}

			reqMu.Lock()
			gotEfforts := append([]string(nil), efforts...)
			reqMu.Unlock()
			if !reflect.DeepEqual(gotEfforts, tc.wantReqs) {
				t.Fatalf("requested reasoning_effort sequence = %v, want %v", gotEfforts, tc.wantReqs)
			}
			if gotCur := mgr.CurrentSessionEffort(sid); gotCur != tc.startEffort {
				t.Fatalf("CurrentSessionEffort = %q, want %q (HTTP 400 fallback must not mutate session effort)", gotCur, tc.startEffort)
			}
		})
	}
}

// TestOpenAIHTTPManagedCredentialPrecedenceAndCacheInvalidation verifies that the managed
// per-engine credential (<credsDir>/<engineID>.key) overrides the engine's external
// api_key_file, that removing it falls back to api_key_file, and that a same-size,
// same-mtime rotation is picked up immediately after InvalidateAPIKeyCache.
func TestOpenAIHTTPManagedCredentialPrecedenceAndCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	credsDir := t.TempDir()
	externalDir := t.TempDir()
	engineID := "openai-creds-engine"
	managedPath := filepath.Join(credsDir, engineID+".key")
	externalPath := filepath.Join(externalDir, "external.key")
	fixedTime := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

	writeKey := func(path, key string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
	writeKey(externalPath, "external-key")
	writeKey(managedPath, "managed-key-1")

	spec := config.EngineSpec{
		Kind:       OpenAIHTTPDriverKind,
		Endpoint:   "https://example.invalid/v1",
		APIKeyFile: externalPath,
	}
	mgr := NewWorkerManager(WithManagedCredentialsDir(credsDir))
	defer mgr.Shutdown(ctx)
	_, lim := mgr.getOpenAIHTTPResources(engineID, spec, config.NewFakeClock(fixedTime))
	d := &openAIHTTPDriver{
		manager: mgr,
		cfg:     SessionConfig{EngineID: engineID, EngineSpec: spec},
		limiter: lim,
	}

	// 1. The managed credential wins over the externally configured api_key_file.
	if got := d.effectiveAPIKeyFile(); got != managedPath {
		t.Fatalf("effectiveAPIKeyFile() = %q, want managed %q", got, managedPath)
	}
	key, err := lim.loadAPIKey(d.effectiveAPIKeyFile())
	if err != nil {
		t.Fatalf("loadAPIKey(managed): %v", err)
	}
	if key != "managed-key-1" {
		t.Fatalf("managed key = %q, want %q", key, "managed-key-1")
	}

	// 2. A same-size rotation written within the same mtime second is masked by the cache.
	writeKey(managedPath, "managed-key-2")
	if key, err = lim.loadAPIKey(d.effectiveAPIKeyFile()); err != nil {
		t.Fatalf("loadAPIKey(cached managed): %v", err)
	}
	if key != "managed-key-1" {
		t.Fatalf("cached managed key = %q, want stale %q before cache invalidation", key, "managed-key-1")
	}

	// 3. InvalidateAPIKeyCache makes the rotated credential visible immediately.
	mgr.InvalidateAPIKeyCache(engineID)
	if key, err = lim.loadAPIKey(d.effectiveAPIKeyFile()); err != nil {
		t.Fatalf("loadAPIKey(rotated managed): %v", err)
	}
	if key != "managed-key-2" {
		t.Fatalf("rotated managed key = %q, want %q after InvalidateAPIKeyCache", key, "managed-key-2")
	}

	// 4. Removing the managed credential falls back to the external api_key_file.
	if err := os.Remove(managedPath); err != nil {
		t.Fatalf("remove managed credential: %v", err)
	}
	if got := d.effectiveAPIKeyFile(); got != externalPath {
		t.Fatalf("effectiveAPIKeyFile() after remove = %q, want external %q", got, externalPath)
	}
	if key, err = lim.loadAPIKey(d.effectiveAPIKeyFile()); err != nil {
		t.Fatalf("loadAPIKey(external): %v", err)
	}
	if key != "external-key" {
		t.Fatalf("external fallback key = %q, want %q", key, "external-key")
	}
}

// TestACPDialectCustomNamespaceAndHooksPath verifies that EffectiveACPDialect overrides are
// honored end to end: capability parsing and _meta building use the custom namespace, and
// WriteAddDirHooks writes to the custom hooks_rel_path.
func TestACPDialectCustomNamespaceAndHooksPath(t *testing.T) {
	const customNS = "custom-ns"

	// 1. Capability parsing honors the custom namespace and keeps the default namespace isolated.
	var res InitializeResult
	initJSON := `{"protocolVersion":1,"agentCapabilities":{"promptCapabilities":{"image":true},` +
		`"_meta":{"custom-ns":{"systemPrompt":{"append":true}},"antigravity":{"systemPrompt":{"append":false}}}}}`
	if err := json.Unmarshal([]byte(initJSON), &res); err != nil {
		t.Fatalf("unmarshal InitializeResult: %v", err)
	}
	if caps := res.ParsedCapabilitiesForNamespace(customNS); !caps.SystemPromptAppend {
		t.Fatalf("ParsedCapabilitiesForNamespace(%q).SystemPromptAppend = false, want true", customNS)
	}
	if caps := res.ParsedCapabilities(); caps.SystemPromptAppend {
		t.Fatalf("default namespace SystemPromptAppend = true, want false (must not read %q)", customNS)
	}
	if caps := res.ParsedCapabilitiesForNamespace(""); caps.SystemPromptAppend {
		t.Fatalf("empty namespace SystemPromptAppend = true, want false")
	}

	// 2. The frozen prefix append is nested under the custom namespace only.
	meta := BuildSystemPromptMetaWithNamespace("prefix", customNS)
	wantMeta := map[string]any{
		customNS: map[string]any{
			"systemPrompt": map[string]any{"append": "prefix"},
		},
	}
	if !reflect.DeepEqual(meta, wantMeta) {
		t.Fatalf("BuildSystemPromptMetaWithNamespace = %#v, want %#v", meta, wantMeta)
	}
	if _, ok := meta[defaultSystemPromptMetaNamespace]; ok {
		t.Fatalf("custom namespace meta must not also emit %q: %#v", defaultSystemPromptMetaNamespace, meta)
	}
	if got := BuildSystemPromptMetaWithNamespace("", customNS); got != nil {
		t.Fatalf("empty static prefix meta = %#v, want nil", got)
	}

	// 3. Dialect resolution surfaces the custom hooks path and add-dir flag, and
	// add_dir_flag = "none" resolves to an empty flag so the driver omits it.
	spec := config.EngineSpec{
		SupportsPreToolUseHook: true,
		ACPDialect: &config.ACPDialectConfig{
			SystemPromptMetaNamespace: customNS,
			AddDirFlag:                "--extra-dir",
			HooksRelPath:              ".custom/hooks.json",
			SkillsRelDir:              ".custom/skills",
		},
	}
	dialect := spec.EffectiveACPDialect()
	if dialect.SystemPromptMetaNamespace != customNS || dialect.AddDirFlag != "--extra-dir" ||
		dialect.HooksRelPath != ".custom/hooks.json" || dialect.SkillsRelDir != ".custom/skills" {
		t.Fatalf("EffectiveACPDialect() = %+v, want custom overrides", dialect)
	}
	if got := (config.EngineSpec{ACPDialect: &config.ACPDialectConfig{AddDirFlag: "none"}}).EffectiveACPDialect().AddDirFlag; got != "" {
		t.Fatalf("add_dir_flag = none resolved AddDirFlag = %q, want empty (omit flag)", got)
	}

	// 4. WriteAddDirHooks writes to the custom hooks_rel_path, not the default one.
	runtimeDir := t.TempDir()
	addDir, err := WriteAddDirHooks(runtimeDir, "sess-custom", "/usr/bin/ace-lab", nil, spec)
	if err != nil {
		t.Fatalf("WriteAddDirHooks custom hooks path: %v", err)
	}
	wantHooks := filepath.Join(runtimeDir, "add-dirs", SanitizeSessionID("sess-custom"), ".custom", "hooks.json")
	if filepath.Clean(filepath.Join(addDir, ".custom", "hooks.json")) != filepath.Clean(wantHooks) {
		t.Fatalf("custom hooks path = %q, want %q", filepath.Join(addDir, ".custom", "hooks.json"), wantHooks)
	}
	raw, err := os.ReadFile(wantHooks)
	if err != nil {
		t.Fatalf("read custom hooks.json: %v", err)
	}
	var hf HooksFile
	if err := json.Unmarshal(raw, &hf); err != nil {
		t.Fatalf("unmarshal custom hooks.json: %v", err)
	}
	if len(hf.Hooks.PreToolUse) != 1 || hf.Hooks.PreToolUse[0].Hooks[0].Command != "/usr/bin/ace-lab ctl pre-tool-use-hook" {
		t.Fatalf("unexpected custom PreToolUse hooks: %+v", hf.Hooks.PreToolUse)
	}
	if _, serr := os.Stat(filepath.Join(addDir, ".agents", "hooks.json")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("default .agents/hooks.json must not be written when hooks_rel_path is custom (stat err = %v)", serr)
	}
}

func TestACPStdioLivePlanBlockRecordsPlanAndClearsReplan(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC))

	var recMu sync.Mutex
	var recorded []string
	mgr := NewWorkerManager(
		WithClock(fc),
		WithPlanRecorder(func(sid string) bool {
			recMu.Lock()
			recorded = append(recorded, sid)
			recMu.Unlock()
			return true
		}),
	)

	sid := "s-live-plan-block"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-plan",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "mod-plan",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		PolicyContext: policy.SessionContext{
			SessionID:      sid,
			Mode:           "act",
			ReplanRequired: true,
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	ms.mu.Lock()
	ms.activeTurn = newLiveTurnState(1, fc.Now().UnixMilli())
	ms.mu.Unlock()

	// Non-plan text must not invoke planRecorder or clear ReplanRequired.
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "working on it "})
	recMu.Lock()
	gotCount := len(recorded)
	recMu.Unlock()
	ms.mu.Lock()
	replan := ms.cfg.PolicyContext.ReplanRequired
	ms.mu.Unlock()
	if gotCount != 0 || !replan {
		t.Fatalf("after non-plan text: recorded=%d replan=%v, want (0, true)", gotCount, replan)
	}

	// Partial <plan> without closing tag must not invoke yet.
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "<plan>1. edit"})
	recMu.Lock()
	gotCount = len(recorded)
	recMu.Unlock()
	ms.mu.Lock()
	replan = ms.cfg.PolicyContext.ReplanRequired
	ms.mu.Unlock()
	if gotCount != 0 || !replan {
		t.Fatalf("after partial plan chunk: recorded=%d replan=%v, want (0, true)", gotCount, replan)
	}

	// Closing </plan> invokes planRecorder once mid-turn and clears ReplanRequired.
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "</plan>"})
	recMu.Lock()
	gotCopy := append([]string(nil), recorded...)
	recMu.Unlock()
	ms.mu.Lock()
	replan = ms.cfg.PolicyContext.ReplanRequired
	ms.mu.Unlock()
	if !reflect.DeepEqual(gotCopy, []string{sid}) || replan {
		t.Fatalf("after closed plan block: recorded=%v replan=%v, want ([%s], false)", gotCopy, replan, sid)
	}

	// Duplicate plan chunk in the same turn must not double-invoke planRecorder.
	mgr.handleDriverUpdate(sid, UpdateEvent{Kind: "agent_message_chunk", Text: "\n<plan>2. duplicate</plan>"})
	recMu.Lock()
	gotCount = len(recorded)
	recMu.Unlock()
	if gotCount != 1 {
		t.Fatalf("after duplicate plan chunk: recorded=%d, want 1", gotCount)
	}
}

func TestWP1BaseOrchestrationInstructionsDeterministic(t *testing.T) {
	a := BaseOrchestrationInstructions(3)
	if a != BaseOrchestrationInstructions(3) {
		t.Fatal("BaseOrchestrationInstructions must be deterministic")
	}
	for _, want := range []string{
		"Q&A/discussion", "Warm Direct Loop", "ace_read -> ace_edit",
		"fewer than 3 files", "changes touching >= 3 files",
		`preset="plan"`, `preset="explore"`, `preset="review"`, `preset="final_review"`,
		"ace_flow_wait", `kind="agent"`,
	} {
		if !strings.Contains(a, want) {
			t.Fatalf("BaseOrchestrationInstructions(3) missing %q:\n%s", want, a)
		}
	}
	zero := BaseOrchestrationInstructions(0)
	if strings.Contains(zero, "Warm Direct Loop") || !strings.Contains(zero, "any file change") {
		t.Fatalf("BaseOrchestrationInstructions(0) = %q, want no warm-direct branch and any-change routing", zero)
	}
	prof := defaultProfile()
	prof.WorkflowPolicy.RequirePlanAboveFiles = 3
	composed := ComposeTopLevelFrozenPrefix("BASE-PREFIX", prof)
	if !strings.Contains(composed, "BASE-PREFIX") || !strings.Contains(composed, "Orchestration Routing") {
		t.Fatalf("composed frozen prefix = %q, want base plus orchestration routing", composed)
	}
	if again := ComposeTopLevelFrozenPrefix(composed, prof); again != composed {
		t.Fatalf("ComposeTopLevelFrozenPrefix not idempotent: %q", again)
	}
	prof.ToolPreset.Preset = "minimal"
	if got := ComposeTopLevelFrozenPrefix("BASE-PREFIX", prof); got != "BASE-PREFIX" {
		t.Fatalf("minimal preset composed prefix = %q, want unchanged base", got)
	}
}

// TestTopLevelOrchestrationPresetEmptyPresetMatchesStandard proves TopLevelOrchestrationPreset
// treats an empty preset as "standard" (parity with the MCP isOrchestratorPreset default), so
// an unset tool preset still receives the composed orchestration routing instructions.
func TestTopLevelOrchestrationPresetEmptyPresetMatchesStandard(t *testing.T) {
	cases := []struct {
		preset string
		want   bool
	}{
		{"", true},
		{"standard", true},
		{"orchestrator", true},
		{"STANDARD", true},
		{" minimal ", false},
		{"readonly", false},
	}
	for _, tc := range cases {
		prof := defaultProfile()
		prof.ToolPreset.Preset = tc.preset
		if got := TopLevelOrchestrationPreset(prof); got != tc.want {
			t.Fatalf("TopLevelOrchestrationPreset(%q) = %v, want %v", tc.preset, got, tc.want)
		}
		prof.WorkflowPolicy.RequirePlanAboveFiles = 3
		composed := ComposeTopLevelFrozenPrefix("BASE-PREFIX", prof)
		hasRouting := strings.Contains(composed, "Orchestration Routing")
		if hasRouting != tc.want {
			t.Fatalf("ComposeTopLevelFrozenPrefix(%q) has routing = %v, want %v: %q", tc.preset, hasRouting, tc.want, composed)
		}
		if !strings.Contains(composed, "BASE-PREFIX") {
			t.Fatalf("ComposeTopLevelFrozenPrefix(%q) = %q, want base prefix preserved", tc.preset, composed)
		}
	}
}

func TestWP4PruneHistoryStage1ZeroNormalizesToDefault(t *testing.T) {
	ctx := context.Background()
	base, _, _ := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	lines := make([]string, 0, 40)
	for i := 1; i <= 40; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d payload", i))
	}
	raw := strings.Join(lines, "\n") + "\n"
	turns := make([]TurnRecord, 0, 10)
	for i := 1; i <= 10; i++ {
		turns = append(turns, TurnRecord{TurnSeq: i, ToolOutputs: []ToolOutput{{ToolName: "ace_shell", Content: raw}}})
	}
	// pruneAfterTurns=0 normalizes to DefaultPruneAfterTurns (8): cutoff = 11-8 = 3.
	pruned, err := PruneHistoryStage1(ctx, turns, 11, 0, bs, store, time.Now().Unix())
	if err != nil {
		t.Fatalf("PruneHistoryStage1(pruneAfterTurns=0): %v", err)
	}
	for i := 0; i < 2; i++ {
		wantPrefix := fmt.Sprintf("[Pruned Turn %d: 40 lines, cas:sha256:", i+1)
		if !strings.HasPrefix(pruned[i].ToolOutputs[0].Content, wantPrefix) {
			t.Fatalf("turn %d not pruned under 0->default normalization: %q", i+1, pruned[i].ToolOutputs[0].Content)
		}
	}
	for i := 2; i < 10; i++ {
		if pruned[i].ToolOutputs[0].Content != raw {
			t.Fatalf("turn %d pruned despite being inside the DefaultPruneAfterTurns=%d window", i+1, DefaultPruneAfterTurns)
		}
	}
	// Explicit pruneAfterTurns=1 boundary: cutoff = 11-1 = 10 -> turns 1..9 pruned, turn 10 verbatim.
	pruned1, err := PruneHistoryStage1(ctx, turns, 11, 1, bs, store, time.Now().Unix())
	if err != nil {
		t.Fatalf("PruneHistoryStage1(pruneAfterTurns=1): %v", err)
	}
	if !pruned1[0].ToolOutputs[0].Pruned || !pruned1[8].ToolOutputs[0].Pruned {
		t.Fatalf("turns 1..9 must be pruned for explicit pruneAfterTurns=1")
	}
	if pruned1[9].ToolOutputs[0].Content != raw {
		t.Fatalf("turn 10 must stay verbatim for explicit pruneAfterTurns=1: %q", pruned1[9].ToolOutputs[0].Content)
	}
}

func TestWP5cAvailableChildSlotsMath(t *testing.T) {
	fc := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc), WithMaxConcurrentSubprocesses(4))
	if got := mgr.AvailableChildSlots(); got != 4 {
		t.Fatalf("AvailableChildSlots initial = %d, want 4", got)
	}
	sem, capVal := mgr.subprocessSemAndCap()
	if capVal != 4 {
		t.Fatalf("main subprocess cap = %d, want 4", capVal)
	}
	sem.mu.Lock()
	sem.inUse = 3
	sem.mu.Unlock()
	if got := mgr.AvailableChildSlots(); got != 1 {
		t.Fatalf("AvailableChildSlots inUse=3 = %d, want 1", got)
	}
	sem.mu.Lock()
	sem.inUse = 9
	sem.mu.Unlock()
	if got := mgr.AvailableChildSlots(); got != 0 {
		t.Fatalf("AvailableChildSlots inUse=9 = %d, want 0 (clamped)", got)
	}
	var nilMgr *WorkerManager
	if got := nilMgr.AvailableChildSlots(); got != 0 {
		t.Fatalf("nil WorkerManager AvailableChildSlots = %d, want 0", got)
	}
}

func TestWP5dTerminalStopReasonsAndSelfContainedTools(t *testing.T) {
	for _, reason := range []string{"max_tokens", "length", "content_filter", "MAX_TOKENS", " Length "} {
		if !isTerminalNonRecoverableStopReason(reason) {
			t.Fatalf("isTerminalNonRecoverableStopReason(%q) = false, want true", reason)
		}
	}
	if isTerminalNonRecoverableStopReason("end_turn") {
		t.Fatal("end_turn must not be a terminal non-recoverable stop reason")
	}
	for _, name := range []string{"ace_request_handoff", "ace_swarm_post", "mcp__ace__ace_swarm_post", "ACE_REQUEST_HANDOFF"} {
		if !isTerminalSelfContainedTool(name) {
			t.Fatalf("isTerminalSelfContainedTool(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "ace_read", "ace_edit"} {
		if isTerminalSelfContainedTool(name) {
			t.Fatalf("isTerminalSelfContainedTool(%q) = true, want false", name)
		}
	}
	cfg := SessionConfig{SessionID: "s-wp5d", EngineSpec: config.EngineSpec{Kind: DefaultDriverKind}}
	emptyRes := SessionPromptResult{StopReason: "end_turn", ToolCalls: 2, Text: ""}
	for _, tool := range []string{"ace_request_handoff", "ace_swarm_post"} {
		if dec := evaluatePostToolContinuation(cfg, "acp-1", emptyRes, 2, "", 0, false, tool); dec.Continue {
			t.Fatalf("terminal tool %s continuation = %+v, want Continue=false", tool, dec)
		}
	}
	if dec := evaluatePostToolContinuation(cfg, "acp-1", emptyRes, 2, "", 0, false, "ace_read"); !dec.Continue {
		t.Fatalf("non-terminal tool empty-text continuation = %+v, want Continue=true", dec)
	}
	for _, reason := range []string{"max_tokens", "length", "content_filter"} {
		res := SessionPromptResult{StopReason: reason, ToolCalls: 2, Text: ""}
		if dec := evaluatePostToolContinuation(cfg, "acp-1", res, 2, "", 0, false, "ace_read"); dec.Continue {
			t.Fatalf("stop_reason=%q continuation = %+v, want Continue=false", reason, dec)
		}
	}
}

func TestWP5dStopNudgeSkipsTerminalSelfContainedTool(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 5, 0, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc))
	for _, tc := range []struct{ sid, tool string }{
		{"s-nudge-handoff", "ace_request_handoff"},
		{"s-nudge-swarm-post", "ace_swarm_post"},
	} {
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:     tc.sid,
			EngineID:      "eng-nudge",
			EngineSpec:    config.EngineSpec{Kind: DefaultDriverKind},
			ModelID:       "mod-nudge",
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			Mode:          "act",
			RuntimeDir:    runtimeDir,
			PolicyContext: policy.SessionContext{SessionID: tc.sid, Mode: "act"},
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", tc.sid, err)
		}
		ms, err := mgr.getSession(tc.sid)
		if err != nil {
			t.Fatalf("getSession %s: %v", tc.sid, err)
		}
		ms.mu.Lock()
		ms.dirtyEditedPaths = map[string]struct{}{"main.go": {}}
		ms.lastToolFailed = true
		ms.lastToolName = tc.tool
		ms.mu.Unlock()
		if nudge, reason := mgr.ShouldNudgeStopVerification(tc.sid); nudge || reason != "" {
			t.Fatalf("%s ShouldNudgeStopVerification = (%v, %q), want (false, \"\")", tc.tool, nudge, reason)
		}
	}
}

// TestApplyFallbackCandidateRecomposesTopLevelFrozenPrefix proves a fallback candidate
// whose base session carried a composed top-level frozen prefix (profile addendum plus the
// canonical orchestration routing instructions) is re-composed from the candidate profile
// so its own StaticPrefixAddendum and the base instructions both apply.
func TestApplyFallbackCandidateRecomposesTopLevelFrozenPrefix(t *testing.T) {
	baseProf := defaultProfile()
	baseProf.ToolPreset.Preset = "standard"
	baseProf.WorkflowPolicy.RequirePlanAboveFiles = 3
	baseProf.PromptOverlay.StaticPrefixAddendum = "BASE-ADDENDUM"
	candProf := baseProf
	candProf.ProfileID = "cand-profile"
	candProf.PromptOverlay.StaticPrefixAddendum = "CAND-ADDENDUM"

	basePrefix := ComposeTopLevelFrozenPrefix(baseProf.PromptOverlay.StaticPrefixAddendum, baseProf)
	base := normalizeSessionConfig(SessionConfig{
		SessionID:    "s-fb-prefix",
		EngineID:     "eng-base",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "model-base",
		Profile:      baseProf,
		StaticPrefix: basePrefix,
		Mode:         "ask_plan",
	})
	next := applyFallbackCandidate(base, FallbackCandidate{
		EngineID:   "eng-cand",
		EngineSpec: config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:    "model-cand",
		Profile:    candProf,
	}, nil)
	want := strings.TrimSpace(ComposeTopLevelFrozenPrefix("CAND-ADDENDUM", candProf))
	if strings.TrimSpace(next.StaticPrefix) != want {
		t.Fatalf("fallback StaticPrefix = %q, want %q", next.StaticPrefix, want)
	}
	if !strings.Contains(next.StaticPrefix, "CAND-ADDENDUM") || strings.Contains(next.StaticPrefix, "BASE-ADDENDUM") {
		t.Fatalf("fallback StaticPrefix = %q, want candidate addendum only", next.StaticPrefix)
	}
	if !strings.Contains(next.StaticPrefix, "Orchestration Routing") {
		t.Fatalf("fallback StaticPrefix = %q, want composed top-level orchestration routing", next.StaticPrefix)
	}
}

// TestFailedStreamToolUpdateWithEmptyToolNameClearsLastToolName proves a FAILED
// tool_call_update that carries no tool name at all still clears the remembered
// lastToolName, so a stale terminal self-contained tool marker can never survive a
// nameless failure and suppress post-tool recovery or the stop-verification nudge.
func TestFailedStreamToolUpdateWithEmptyToolNameClearsLastToolName(t *testing.T) {
	fc := config.NewFakeClock(time.Date(2026, 12, 28, 19, 45, 0, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc))
	sid := "s-empty-toolname-failed"
	worktree := t.TempDir()
	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid, EngineID: "fake-acp", EngineSpec: config.EngineSpec{Command: fakeACPBinPath},
		ModelID: "fake-model", RoleID: config.RoleImplementer, Profile: defaultProfile(),
		WorktreePath: worktree, Mode: "act",
		PolicyContext: policy.SessionContext{
			SessionID: sid, WorktreePath: worktree, Mode: "act", EditStrategyMode: "fuzzy_4stage",
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	mgr.beginTurnTrace(ms, sid, 1)

	// A succeeded terminal self-contained tool is remembered ...
	mgr.SetLastToolName(sid, "ace_swarm_post")
	if got := mgr.sessionLastToolName(ms); got != "ace_swarm_post" {
		t.Fatalf("lastToolName = %q, want ace_swarm_post", got)
	}
	// ... but a failed update with NO tool name must clear it.
	mgr.recordStreamToolState(sid, UpdateEvent{Kind: "tool_call_update", Status: "failed"})
	if got := mgr.sessionLastToolName(ms); got != "" {
		t.Fatalf("lastToolName = %q, want cleared after nameless failed tool_call_update", got)
	}
	// A non-failed nameless update must not resurrect or clear anything by accident.
	mgr.SetLastToolName(sid, "ace_request_handoff")
	mgr.recordStreamToolState(sid, UpdateEvent{Kind: "tool_call_update", Status: "completed"})
	if got := mgr.sessionLastToolName(ms); got != "ace_request_handoff" {
		t.Fatalf("lastToolName = %q, want ace_request_handoff preserved after nameless success update", got)
	}
}

// TestFailedTerminalSelfContainedToolClearsLastToolNameAndKeepsRecovery proves a FAILED
// ace_swarm_post / ace_request_handoff call clears the terminal self-contained tool marker
// so it never suppresses the stop-verification nudge or post-tool continuation recovery.
func TestFailedTerminalSelfContainedToolClearsLastToolNameAndKeepsRecovery(t *testing.T) {
	fc := config.NewFakeClock(time.Date(2026, 12, 28, 19, 30, 0, 0, time.UTC))
	callMCP := func(t *testing.T, mgr *WorkerManager, sid, toolName string, args any, isErr bool) {
		t.Helper()
		argsBytes, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal %s args: %v", toolName, err)
		}
		reqBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": toolName, "arguments": json.RawMessage(argsBytes)},
		})
		if err != nil {
			t.Fatalf("marshal %s RPC req: %v", toolName, err)
		}
		respBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"isError": isErr, "content": []map[string]string{{"type": "text", "text": "ok"}}},
		})
		if err != nil {
			t.Fatalf("marshal %s RPC resp: %v", toolName, err)
		}
		wrapped := wrapMCPActivityKeepalive(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if _, werr := w.Write(respBody); werr != nil {
				t.Errorf("write mock MCP response: %v", werr)
			}
		}), nil, mgr)
		req := httptest.NewRequest(http.MethodPost, "/internal/ipc/mcp", bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ace-Session-ID", sid)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("wrapped MCP %s status = %d, want 200 (body=%s)", toolName, rec.Code, rec.Body.String())
		}
	}

	for _, tool := range []string{"ace_swarm_post", "ace_request_handoff"} {
		t.Run(tool, func(t *testing.T) {
			sid := "s-failed-" + tool
			mgr := NewWorkerManager(WithClock(fc))
			worktree := t.TempDir()
			if err := mgr.RegisterSession(SessionConfig{
				SessionID: sid, EngineID: "fake-acp", EngineSpec: config.EngineSpec{Command: fakeACPBinPath},
				ModelID: "fake-model", RoleID: config.RoleImplementer, Profile: defaultProfile(),
				WorktreePath: worktree, Mode: "act",
				PolicyContext: policy.SessionContext{
					SessionID: sid, WorktreePath: worktree, Mode: "act", EditStrategyMode: "fuzzy_4stage",
				},
			}); err != nil {
				t.Fatalf("RegisterSession: %v", err)
			}
			ms, err := mgr.getSession(sid)
			if err != nil {
				t.Fatalf("getSession: %v", err)
			}
			mgr.beginTurnTrace(ms, sid, 1)

			callMCP(t, mgr, sid, "ace_edit", map[string]any{"path": "main.go", "old_text": "a", "new_text": "b"}, false)
			callMCP(t, mgr, sid, "ace_shell", map[string]any{"cmd": "go test ./..."}, true)
			callMCP(t, mgr, sid, tool, map[string]any{"title": "t", "reason": "r"}, true)
			if got := mgr.sessionLastToolName(ms); got != "" {
				t.Fatalf("lastToolName = %q, want cleared after failed %s", got, tool)
			}
			if nudge, reason := mgr.ShouldNudgeStopVerification(sid); !nudge || reason == "" {
				t.Fatalf("ShouldNudgeStopVerification = (%v, %q), want nudge after failed %s", nudge, reason, tool)
			}
			cfg := SessionConfig{SessionID: sid, EngineSpec: config.EngineSpec{Kind: DefaultDriverKind}}
			emptyRes := SessionPromptResult{StopReason: "end_turn", ToolCalls: 1, Text: ""}
			if dec := evaluatePostToolContinuation(cfg, "acp-1", emptyRes, 1, "", 0, false, mgr.sessionLastToolName(ms)); !dec.Continue {
				t.Fatalf("post-tool continuation = %+v, want Continue=true after failed %s", dec, tool)
			}
			// A SUCCEEDED terminal self-contained tool is still remembered.
			callMCP(t, mgr, sid, tool, map[string]any{"title": "t", "reason": "r"}, false)
			if got := mgr.sessionLastToolName(ms); got != tool {
				t.Fatalf("lastToolName = %q, want %q after succeeded %s", got, tool, tool)
			}
		})
	}
}

func TestWorkerManagerStopVerifyNudgeOption(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 5, 0, 0, time.UTC))

	seedDirtyFailed := func(t *testing.T, mgr *WorkerManager, sid string) {
		t.Helper()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-nudge",
			EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
			ModelID:      "mod-nudge",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
			PolicyContext: policy.SessionContext{
				SessionID: sid,
				Mode:      "act",
			},
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession %s: %v", sid, err)
		}
		ms.mu.Lock()
		ms.dirtyEditedPaths = map[string]struct{}{"main.go": {}}
		ms.lastToolFailed = true
		ms.mu.Unlock()
	}

	disabledMgr := NewWorkerManager(WithClock(fc), WithStopVerifyNudgeEnabled(false))
	seedDirtyFailed(t, disabledMgr, "s-nudge-disabled")
	if nudge, reason := disabledMgr.ShouldNudgeStopVerification("s-nudge-disabled"); nudge || reason != "" {
		t.Fatalf("disabled ShouldNudgeStopVerification = (%v, %q), want (false, \"\")", nudge, reason)
	}

	defaultMgr := NewWorkerManager(WithClock(fc))
	seedDirtyFailed(t, defaultMgr, "s-nudge-default")
	if nudge, reason := defaultMgr.ShouldNudgeStopVerification("s-nudge-default"); !nudge || !strings.Contains(reason, "Files were edited") {
		t.Fatalf("default 1st ShouldNudgeStopVerification = (%v, %q), want (true, containing Files were edited)", nudge, reason)
	}
	if nudge, reason := defaultMgr.ShouldNudgeStopVerification("s-nudge-default"); nudge || reason != "" {
		t.Fatalf("default 2nd ShouldNudgeStopVerification = (%v, %q), want (false, \"\")", nudge, reason)
	}
}

func TestSwarmWorkerMCPServerIsolationAndPreToolUse(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 10, 0, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc))

	swarmCfg := SessionConfig{
		SessionID:    "s-swarm-iso",
		EngineID:     "eng-swarm",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "mod-swarm",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "ask_plan",
		RuntimeDir:   runtimeDir,
		ACECommand:   "ace-lab",
		IPCSock:      filepath.Join(runtimeDir, "ipc.sock"),
		IPCToken:     "tok-swarm",
		Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
	}
	regCfg := SessionConfig{
		SessionID:    "s-reg-iso",
		EngineID:     "eng-reg",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "mod-reg",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		ACECommand:   "ace-lab",
		IPCSock:      filepath.Join(runtimeDir, "ipc.sock"),
		IPCToken:     "tok-reg",
	}
	if err := mgr.RegisterSession(swarmCfg); err != nil {
		t.Fatalf("RegisterSession swarm: %v", err)
	}
	if err := mgr.RegisterSession(regCfg); err != nil {
		t.Fatalf("RegisterSession regular: %v", err)
	}

	swarmServers := mgr.buildCanonicalMCPServers(swarmCfg)
	if len(swarmServers) != 1 || swarmServers[0].Name != SwarmMCPServerName {
		t.Fatalf("swarm buildCanonicalMCPServers = %+v, want single server %q", swarmServers, SwarmMCPServerName)
	}
	regServers := mgr.buildCanonicalMCPServers(regCfg)
	if len(regServers) != 1 || regServers[0].Name != DefaultMCPServerName {
		t.Fatalf("regular buildCanonicalMCPServers = %+v, want single server %q", regServers, DefaultMCPServerName)
	}

	swarmPol, ok := mgr.PreToolUsePolicyLookup(swarmCfg.SessionID)
	if !ok {
		t.Fatal("PreToolUsePolicyLookup(swarm) returned ok=false")
	}
	if !swarmPol.AllowedMCPServers[SwarmMCPServerName] || swarmPol.AllowedMCPServers[DefaultMCPServerName] {
		t.Fatalf("swarm AllowedMCPServers = %+v, want only %q", swarmPol.AllowedMCPServers, SwarmMCPServerName)
	}
	regPol, ok := mgr.PreToolUsePolicyLookup(regCfg.SessionID)
	if !ok {
		t.Fatal("PreToolUsePolicyLookup(regular) returned ok=false")
	}
	if !regPol.AllowedMCPServers[DefaultMCPServerName] || regPol.AllowedMCPServers[SwarmMCPServerName] {
		t.Fatalf("regular AllowedMCPServers = %+v, want only %q", regPol.AllowedMCPServers, DefaultMCPServerName)
	}

	callMCP := func(server, tool string) PreToolUseRequest {
		return PreToolUseRequest{
			ToolName:  "call_mcp_tool",
			ToolInput: json.RawMessage(fmt.Sprintf(`{"ServerName":%q,"ToolName":%q,"Arguments":{}}`, server, tool)),
		}
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(callMCP(SwarmMCPServerName, "ace_read"), swarmPol); dec.Decision != "allow" {
		t.Fatalf("swarm call_mcp_tool(%s, ace_read) = %+v, want allow", SwarmMCPServerName, dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(callMCP(DefaultMCPServerName, "ace_read"), swarmPol); dec.Decision != "deny" {
		t.Fatalf("swarm call_mcp_tool(%s, ace_read) = %+v, want deny", DefaultMCPServerName, dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(callMCP(SwarmMCPServerName, "ace_read"), regPol); dec.Decision != "deny" {
		t.Fatalf("regular call_mcp_tool(%s, ace_read) = %+v, want deny", SwarmMCPServerName, dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(callMCP(DefaultMCPServerName, "ace_read"), regPol); dec.Decision != "allow" {
		t.Fatalf("regular call_mcp_tool(%s, ace_read) = %+v, want allow", DefaultMCPServerName, dec)
	}
}

func TestACPStdioSkipsSetModeForEphemeralAndDisableAllTools(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 15, 0, 0, time.UTC))

	runCase := func(t *testing.T, ephemeral, disableAllTools bool, wantModes []SessionSetModeParams) {
		t.Helper()
		srvIn, cliIn := io.Pipe()
		cliOut, srvOut := io.Pipe()

		var modeMu sync.Mutex
		var gotModes []SessionSetModeParams
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			sc := bufio.NewScanner(srvIn)
			for sc.Scan() {
				var msg WireMessage
				if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
					continue
				}
				if msg.Method == "session/set_mode" {
					var p SessionSetModeParams
					if err := json.Unmarshal(msg.Params, &p); err == nil {
						modeMu.Lock()
						gotModes = append(gotModes, p)
						modeMu.Unlock()
					}
				}
				resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", string(msg.ID))
				if _, err := io.WriteString(srvOut, resp); err != nil {
					return
				}
			}
		}()

		const acpSID = "acp-mode-1"
		w := &Worker{
			stdin:      cliIn,
			stderrRing: &Ring64K{},
			clock:      fc,
			pending:    make(map[string]*pendingCall),
			sessionMeta: map[string]*acpSessionMeta{
				acpSID: {
					hasModes:       true,
					currentModeID:  "default",
					availableModes: []string{"default", "plan", "accept-edits"},
				},
			},
			activityCh: make(chan struct{}, 1),
			lastAct:    fc.Now(),
			turnSem:    make(chan struct{}, 1),
			stdoutDone: make(chan struct{}),
			stderrDone: make(chan struct{}),
			waitDone:   make(chan struct{}),
		}
		go w.readStdout(cliOut)
		defer func() {
			if err := cliIn.Close(); err != nil {
				t.Errorf("close cliIn: %v", err)
			}
			<-srvDone
			if err := srvOut.Close(); err != nil {
				t.Errorf("close srvOut: %v", err)
			}
			<-w.stdoutDone
			if err := cliOut.Close(); err != nil {
				t.Errorf("close cliOut: %v", err)
			}
			if err := srvIn.Close(); err != nil {
				t.Errorf("close srvIn: %v", err)
			}
		}()

		drv := &acpStdioDriver{
			worker: w,
			cfg: SessionConfig{
				Ephemeral:       ephemeral,
				DisableAllTools: disableAllTools,
			},
			sessModels:  make(map[string]*SessionModelsState),
			sessConfigs: make(map[string][]SessionConfigOption),
		}
		if err := drv.syncSessionModelAndMode(ctx, acpSID, "", "ask_plan", ""); err != nil {
			t.Fatalf("syncSessionModelAndMode: %v", err)
		}

		modeMu.Lock()
		gotCopy := append([]SessionSetModeParams(nil), gotModes...)
		modeMu.Unlock()
		if !reflect.DeepEqual(gotCopy, wantModes) {
			t.Fatalf("session/set_mode calls = %+v, want %+v", gotCopy, wantModes)
		}
	}

	t.Run("ephemeral_skips_set_mode", func(t *testing.T) {
		runCase(t, true, false, nil)
	})
	t.Run("disable_all_tools_skips_set_mode", func(t *testing.T) {
		runCase(t, false, true, nil)
	})
	t.Run("interactive_ask_plan_calls_set_mode_plan", func(t *testing.T) {
		runCase(t, false, false, []SessionSetModeParams{{SessionID: "acp-mode-1", ModeID: "plan"}})
	})
}

func TestPreToolUseSwarmMaxToolStepsAndDenySubagent(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 20, 0, 0, time.UTC))

	mgr := NewWorkerManager(
		WithClock(fc),
		WithToolVisibilityLister(func(v mcp.ToolVisibilityContext) []mcp.ToolDefinition {
			if v.IsSwarmWorker {
				return []mcp.ToolDefinition{
					{Name: "ace_read"},
					{Name: "ace_shell"},
					{Name: "ace_swarm_post"},
					{Name: "ace_swarm_board"},
				}
			}
			return mcp.DefaultRegistry().ListToolsForContext(v)
		}),
		WithDriverFactory("swarm_budget_stub", func(_ context.Context, _ SessionConfig, limits DriverLimits) (EngineDriver, error) {
			return &stubControlledSubprocDriver{
				pid:      4101,
				clock:    limits.Clock,
				lastUsed: limits.Clock.Now(),
				onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
					return SessionPromptResult{Text: "turn-done", StopReason: "end_turn"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false

	swarmSID := "s-swarm-budget"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    swarmSID,
		EngineID:     "eng-sb",
		EngineSpec:   config.EngineSpec{Kind: "swarm_budget_stub"},
		ModelID:      "mod-sb",
		Profile:      prof,
		WorktreePath: worktree,
		Mode:         "act",
		MaxToolSteps: 2,
		RuntimeDir:   runtimeDir,
		Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
	}); err != nil {
		t.Fatalf("RegisterSession swarm: %v", err)
	}
	flowSID := "s-flow-nosub"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    flowSID,
		EngineID:     "eng-sb",
		EngineSpec:   config.EngineSpec{Kind: "swarm_budget_stub"},
		ModelID:      "mod-sb",
		Profile:      prof,
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		Visibility:   &mcp.ToolVisibilityContext{IsFlowWorker: true},
	}); err != nil {
		t.Fatalf("RegisterSession flow: %v", err)
	}
	regSID := "s-reg-subok"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    regSID,
		EngineID:     "eng-sb",
		EngineSpec:   config.EngineSpec{Kind: "swarm_budget_stub"},
		ModelID:      "mod-sb",
		Profile:      prof,
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession regular: %v", err)
	}

	swarmPol, ok := mgr.PreToolUsePolicyLookup(swarmSID)
	if !ok || !swarmPol.DenySubagent {
		t.Fatalf("PreToolUsePolicyLookup(swarm) = (ok=%v, DenySubagent=%v), want (true, true)", ok, swarmPol.DenySubagent)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, swarmPol); dec.Decision != "allow" {
		t.Fatalf("step 1 ace_read = %+v, want allow", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_shell"}, swarmPol); dec.Decision != "allow" {
		t.Fatalf("step 2 ace_shell = %+v, want allow", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, swarmPol); dec.Decision != "deny" || !strings.Contains(dec.Reason, "max_tool_steps") {
		t.Fatalf("step 3 ace_read = %+v, want deny with max_tool_steps", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_swarm_post"}, swarmPol); dec.Decision != "allow" {
		t.Fatalf("post-exhaustion ace_swarm_post = %+v, want allow", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_swarm_board"}, swarmPol); dec.Decision != "allow" {
		t.Fatalf("post-exhaustion ace_swarm_board = %+v, want allow", dec)
	}

	// Next turn resets turnToolSteps to 0. The PreToolUse policy is re-resolved per tool
	// call in production, so a fresh lookup is required to observe the new turn's budget.
	if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: swarmSID, TurnSeq: 1, UserPrompt: "next turn"}); err != nil {
		t.Fatalf("RunTurn reset: %v", err)
	}
	nextTurnPol, ok := mgr.PreToolUsePolicyLookup(swarmSID)
	if !ok {
		t.Fatalf("PreToolUsePolicyLookup(swarm) after RunTurn = ok=false, want true")
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, nextTurnPol); dec.Decision != "allow" {
		t.Fatalf("after next turn reset ace_read = %+v, want allow", dec)
	}

	subReq := PreToolUseRequest{
		ToolName:  "invoke_subagent",
		ToolInput: json.RawMessage(`{"TypeName":"research","Workspace":"inherit"}`),
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(subReq, swarmPol); dec.Decision != "deny" || !strings.Contains(dec.Reason, "Flow/Swarm worker") {
		t.Fatalf("swarm invoke_subagent = %+v, want deny mentioning Flow/Swarm worker", dec)
	}
	flowPol, ok := mgr.PreToolUsePolicyLookup(flowSID)
	if !ok || !flowPol.DenySubagent {
		t.Fatalf("PreToolUsePolicyLookup(flow) = (ok=%v, DenySubagent=%v), want (true, true)", ok, flowPol.DenySubagent)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(subReq, flowPol); dec.Decision != "deny" || !strings.Contains(dec.Reason, "Flow/Swarm worker") {
		t.Fatalf("flow invoke_subagent = %+v, want deny mentioning Flow/Swarm worker", dec)
	}
	regPol, ok := mgr.PreToolUsePolicyLookup(regSID)
	if !ok || regPol.DenySubagent {
		t.Fatalf("PreToolUsePolicyLookup(regular) = (ok=%v, DenySubagent=%v), want (true, false)", ok, regPol.DenySubagent)
	}
	// Interactive sessions are fail-closed too: only image-generator survives, and only in
	// act mode; every other type (or malformed args) denies without touching the step budget.
	const subagentRedirect = `use MCP ace_swarm_start (preset="explore"/"plan"/"review"/"final_review")`
	const subagentMutatingReason = "Mutating subagent type/workspace denied in read-only/ask_plan mode"
	budgetCalls := 0
	countingPol := regPol
	countingPol.CheckToolStepBudget = func(_ string) (bool, string) {
		budgetCalls++
		return true, ""
	}
	imgReq := PreToolUseRequest{ToolName: "invoke_subagent", ToolInput: json.RawMessage(`{"TypeName":"image-generator"}`)}
	for _, tc := range []struct {
		name string
		req  PreToolUseRequest
	}{
		{"research", subReq},
		{"self", PreToolUseRequest{ToolName: "invoke_subagent", ToolInput: json.RawMessage(`{"TypeName":"self"}`)}},
		{"empty_type", PreToolUseRequest{ToolName: "invoke_subagent", ToolInput: json.RawMessage(`{}`)}},
		{"malformed_args", PreToolUseRequest{ToolName: "invoke_subagent"}},
	} {
		budgetCalls = 0
		dec := EvaluatePreToolUseRequestWithPolicy(tc.req, countingPol)
		if dec.Decision != "deny" || !strings.Contains(dec.Reason, subagentRedirect) {
			t.Fatalf("act invoke_subagent(%s) = %+v, want deny redirecting to ace_swarm_start", tc.name, dec)
		}
		if budgetCalls != 0 {
			t.Fatalf("act invoke_subagent(%s) consumed %d budget calls, want 0", tc.name, budgetCalls)
		}
	}
	budgetCalls = 0
	if dec := EvaluatePreToolUseRequestWithPolicy(imgReq, countingPol); dec.Decision != "allow" {
		t.Fatalf("act invoke_subagent(image-generator) = %+v, want allow", dec)
	}
	if budgetCalls != 1 {
		t.Fatalf("act invoke_subagent(image-generator) budget calls = %d, want 1", budgetCalls)
	}
	askPlanPol := countingPol
	askPlanPol.Session.Mode = "ask_plan"
	readOnlyPol := countingPol
	readOnlyPol.Session.EditStrategyMode = "read_only"
	for _, tc := range []struct {
		name string
		pol  PreToolUsePolicy
		req  PreToolUseRequest
		want string
	}{
		{"ask_plan/image_generator", askPlanPol, imgReq, subagentMutatingReason},
		{"read_only/image_generator", readOnlyPol, imgReq, subagentMutatingReason},
		{"ask_plan/research", askPlanPol, subReq, subagentRedirect},
		{"read_only/research", readOnlyPol, subReq, subagentRedirect},
		{"ask_plan/malformed_args", askPlanPol, PreToolUseRequest{ToolName: "invoke_subagent"}, subagentRedirect},
	} {
		budgetCalls = 0
		dec := EvaluatePreToolUseRequestWithPolicy(tc.req, tc.pol)
		if dec.Decision != "deny" || !strings.Contains(dec.Reason, tc.want) {
			t.Fatalf("%s = %+v, want deny containing %q", tc.name, dec, tc.want)
		}
		if budgetCalls != 0 {
			t.Fatalf("%s consumed %d budget calls, want 0", tc.name, budgetCalls)
		}
	}
}

func TestPersistTurnToolOutcomesSkipsMCPWrapperTools(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 25, 0, 0, time.UTC))

	store, _ := openACPStore(t, filepath.Join(base, "outcomes-db"), fc)
	sid := "s-outcomes-skip-wrapper"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	mgr := NewWorkerManager(WithClock(fc), WithStore(store))
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-out",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "mod-out",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	ms.mu.Lock()
	ms.activeTurn = newLiveTurnState(1, fc.Now().UnixMilli())
	ms.activeTurn.tools = []TurnToolTrace{
		{ID: "t-wrap-1", Name: "call_mcp_tool", Status: "failed", OutputPreview: "wrapper fail 1"},
		{ID: "t-wrap-2", Name: "mcp_tool", Status: "failed", OutputPreview: "wrapper fail 2"},
		{ID: "t-wrap-3", Name: "use_mcp_tool", Status: "failed", OutputPreview: "wrapper fail 3"},
		{ID: "t-native-1", Name: "native_grep", Status: "failed", OutputPreview: "rg exit status 2"},
	}
	cfg := ms.cfg
	ms.mu.Unlock()

	mgr.persistTurnToolOutcomes(ctx, ms, cfg, 1)

	rows, err := store.Reader().QueryContext(ctx, `SELECT summary_text, payload_json FROM events WHERE session_id = ? AND kind = 'tool_failure' ORDER BY seq ASC;`, sid)
	if err != nil {
		t.Fatalf("query tool_failure events: %v", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close rows: %v", cerr)
		}
	}()
	var summaries, payloads []string
	for rows.Next() {
		var summary string
		var payload *string
		if serr := rows.Scan(&summary, &payload); serr != nil {
			t.Fatalf("scan event row: %v", serr)
		}
		summaries = append(summaries, summary)
		if payload != nil {
			payloads = append(payloads, *payload)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("tool_failure row count = %d (%v), want 1", len(summaries), summaries)
	}
	if !strings.Contains(summaries[0], "native_grep") || len(payloads) != 1 || !strings.Contains(payloads[0], `"tool":"native_grep"`) {
		t.Fatalf("tool_failure row = (summary=%q payload=%v), want native_grep only", summaries[0], payloads)
	}
}

func TestOpenAIHTTPReasoningEffort400FallbackMemoizedAcrossSteps(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 30, 0, 0, time.UTC))

	var reqMu sync.Mutex
	var efforts []string
	var http400Count atomic.Int32
	var acceptedSteps atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		reqMu.Lock()
		efforts = append(efforts, creq.ReasoningEffort)
		reqMu.Unlock()

		if creq.ReasoningEffort == "xhigh" {
			http400Count.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if _, werr := io.WriteString(w, `{"error":{"message":"unsupported reasoning_effort: xhigh"}}`); werr != nil {
				t.Errorf("write 400 body: %v", werr)
			}
			return
		}

		step := acceptedSteps.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if step == 1 {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "call_eff_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "ace_read",
								"arguments": `{"path":"a.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			writeOpenAISSEDone(t, w, flusher)
			return
		}
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{"content": "memoized-ok"},
				"finish_reason": "stop",
			}},
		})
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	mgr := NewWorkerManager(
		WithClock(fc),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok"}}}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	sid := "s-openai-effort-memo"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "openai-memo",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsReasoningEffort: true},
		ModelID:      "m-memo",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		Effort:       "xhigh",
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "two-step tool turn"})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.AssistantText != "memoized-ok" || res.ToolCalls != 1 {
		t.Fatalf("RunTurn outcome = (text=%q tools=%d), want (memoized-ok, 1)", res.AssistantText, res.ToolCalls)
	}
	if got400 := http400Count.Load(); got400 != 1 {
		t.Fatalf("HTTP 400 count = %d, want 1 (step 2 must reuse memoized fallback without extra 400)", got400)
	}
	reqMu.Lock()
	gotEfforts := append([]string(nil), efforts...)
	reqMu.Unlock()
	wantEfforts := []string{"xhigh", "high", "high"}
	if !reflect.DeepEqual(gotEfforts, wantEfforts) {
		t.Fatalf("reasoning_effort sequence = %v, want %v", gotEfforts, wantEfforts)
	}
	if gotCur := mgr.CurrentSessionEffort(sid); gotCur != "xhigh" {
		t.Fatalf("CurrentSessionEffort = %q, want %q", gotCur, "xhigh")
	}
	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	ms.mu.Lock()
	ei, ok := ms.driver.(EffortInspector)
	acpSID := ms.acpSessionID
	ms.mu.Unlock()
	if !ok {
		t.Fatal("expected openAIHTTPDriver to implement EffortInspector")
	}
	if gotLive := ei.CurrentEffort(acpSID); gotLive != "xhigh" {
		t.Fatalf("driver.CurrentEffort = %q, want %q", gotLive, "xhigh")
	}
}

func TestSubprocessDepthNormalizationReviewerVsRoot(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 35, 0, 0, time.UTC))

	var depthMu sync.Mutex
	seenDepths := make(map[string]int)
	var pidSeq atomic.Int32
	pidSeq.Store(5100)

	mgr := NewWorkerManager(
		WithClock(fc),
		WithMaxConcurrentSubprocesses(2), // 1 top-level (depth 0) slot + 1 child-reserved (depth >= 1) slot
		WithDriverFactory("depth_norm_stub", func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
			depthMu.Lock()
			seenDepths[cfg.SessionID] = cfg.SubprocessDepth
			depthMu.Unlock()
			return &stubControlledSubprocDriver{
				pid:      int(pidSeq.Add(1)),
				clock:    limits.Clock,
				lastUsed: limits.Clock.Now(),
				onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
					return SessionPromptResult{Text: "ok", StopReason: "end_turn"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	// 1. wrapSubprocessFactory preserves raw depth 0 on root sessions (occupying the single top-level slot).
	rootCfg := SessionConfig{
		SessionID:       "s-root-depth0",
		EngineID:        "eng-d",
		EngineSpec:      config.EngineSpec{Kind: "depth_norm_stub"},
		ModelID:         "mod-d",
		Profile:         defaultProfile(),
		WorktreePath:    worktree,
		SubprocessDepth: 0,
		RuntimeDir:      runtimeDir,
	}
	if err := mgr.RegisterSession(rootCfg); err != nil {
		t.Fatalf("RegisterSession root: %v", err)
	}
	rootFactory := mgr.wrapSubprocessFactory(func(_ context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
		depthMu.Lock()
		seenDepths[cfg.SessionID] = cfg.SubprocessDepth
		depthMu.Unlock()
		return &stubControlledSubprocDriver{
			pid:      int(pidSeq.Add(1)),
			clock:    limits.Clock,
			lastUsed: limits.Clock.Now(),
		}, nil
	})
	rootDrv, err := rootFactory(ctx, rootCfg, DriverLimits{Clock: fc})
	if err != nil {
		t.Fatalf("rootFactory depth 0: %v", err)
	}
	defer rootDrv.Close()

	// A second root session (depth 0) must NOT steal the child-reserved slot when 1 slot is already in use.
	shortCtx, cancelShort := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelShort()
	if _, serr := rootFactory(shortCtx, SessionConfig{
		SessionID:       "s-root-blocked",
		EngineID:        "eng-d",
		EngineSpec:      config.EngineSpec{Kind: "depth_norm_stub"},
		ModelID:         "mod-d",
		Profile:         defaultProfile(),
		WorktreePath:    worktree,
		SubprocessDepth: 0,
		RuntimeDir:      runtimeDir,
	}, DriverLimits{Clock: fc}); !errors.Is(serr, context.DeadlineExceeded) {
		t.Fatalf("second root (depth 0) err = %v, want context.DeadlineExceeded", serr)
	}

	// 2. SpawnReviewerSession normalizes SubprocessDepth <= 0 to 1, allowing it to claim the child-reserved slot.
	revSID, err := mgr.SpawnReviewerSession(ctx, SessionConfig{
		SessionID:       "s-rev-depth0",
		EngineID:        "eng-d",
		EngineSpec:      config.EngineSpec{Kind: "depth_norm_stub"},
		ModelID:         "mod-d",
		Profile:         defaultProfile(),
		WorktreePath:    worktree,
		SubprocessDepth: 0,
		RuntimeDir:      runtimeDir,
	})
	if err != nil || revSID == "" {
		t.Fatalf("SpawnReviewerSession(depth=0) = (%q, %v), want non-empty sid and nil err", revSID, err)
	}

	depthMu.Lock()
	rootSeen := seenDepths["s-root-depth0"]
	revSeen := seenDepths["s-rev-depth0"]
	depthMu.Unlock()
	if rootSeen != 0 {
		t.Fatalf("root session SubprocessDepth seen by factory = %d, want 0", rootSeen)
	}
	if revSeen != 1 {
		t.Fatalf("reviewer session SubprocessDepth seen by factory = %d, want 1", revSeen)
	}
	revMS, err := mgr.getSession("s-rev-depth0")
	if err != nil {
		t.Fatalf("getSession reviewer: %v", err)
	}
	revMS.mu.Lock()
	gotRevDepth := revMS.cfg.SubprocessDepth
	revMS.mu.Unlock()
	if gotRevDepth != 1 {
		t.Fatalf("reviewer managedSession.cfg.SubprocessDepth = %d, want 1", gotRevDepth)
	}
}

// r2ForkStubDriver layers a working ForkSession onto stubControlledSubprocDriver so
// SpawnReadOnlySubtask can be exercised without a real engine subprocess.
type r2ForkStubDriver struct {
	*stubControlledSubprocDriver
}

func (d *r2ForkStubDriver) ForkSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.Touch()
	return "r2-fork-" + p.SessionID, nil
}

// TestCarbonR2ACPFixes pins the Carbon R2 ACP fixes: nested worker subprocess depth,
// per-turn tool step override precedence, namespaced swarm MCP tools, skill-hit side
// effects suppressed on budget denial, and plan recording after a mid-turn retry reset.
func TestCarbonR2ACPFixes(t *testing.T) {
	t.Run("NormalizeSessionConfigSubprocessDepth", func(t *testing.T) {
		cases := []struct {
			name      string
			depth     int
			vis       *mcp.ToolVisibilityContext
			wantDepth int
		}{
			{name: "flow worker depth 0", depth: 0, vis: &mcp.ToolVisibilityContext{IsFlowWorker: true}, wantDepth: 1},
			{name: "swarm worker depth 0", depth: 0, vis: &mcp.ToolVisibilityContext{IsSwarmWorker: true}, wantDepth: 1},
			{name: "swarm worker negative depth", depth: -3, vis: &mcp.ToolVisibilityContext{IsSwarmWorker: true}, wantDepth: 1},
			{name: "flow worker explicit depth 2", depth: 2, vis: &mcp.ToolVisibilityContext{IsFlowWorker: true}, wantDepth: 2},
			{name: "root interactive depth 0", depth: 0, vis: nil, wantDepth: 0},
			{name: "root interactive non-worker visibility", depth: 0, vis: &mcp.ToolVisibilityContext{}, wantDepth: 0},
		}
		for _, tc := range cases {
			cfg := normalizeSessionConfig(SessionConfig{
				SessionID:       "s-r2-norm-" + strings.ReplaceAll(tc.name, " ", "-"),
				SubprocessDepth: tc.depth,
				Visibility:      tc.vis,
			})
			if cfg.SubprocessDepth != tc.wantDepth {
				t.Fatalf("%s: normalizeSessionConfig SubprocessDepth = %d, want %d", tc.name, cfg.SubprocessDepth, tc.wantDepth)
			}
		}
	})

	t.Run("SpawnReadOnlySubtaskSubprocessDepth", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		ctx := context.Background()
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 40, 0, 0, time.UTC))

		var pidSeq atomic.Int32
		pidSeq.Store(4300)
		mgr := NewWorkerManager(
			WithClock(fc),
			WithDriverFactory("r2_fork_stub", func(_ context.Context, _ SessionConfig, limits DriverLimits) (EngineDriver, error) {
				return &r2ForkStubDriver{stubControlledSubprocDriver: &stubControlledSubprocDriver{
					pid:      int(pidSeq.Add(1)),
					clock:    limits.Clock,
					lastUsed: limits.Clock.Now(),
				}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		prof := defaultProfile()
		prof.ContextPolicy.SubtaskPrefixSharing = true
		registerParent := func(sid string, depth int) {
			t.Helper()
			if err := mgr.RegisterSession(SessionConfig{
				SessionID:       sid,
				EngineID:        "eng-r2-fork",
				EngineSpec:      config.EngineSpec{Kind: "r2_fork_stub", SupportsSessionFork: true},
				ModelID:         "mod-r2-fork",
				Profile:         prof,
				WorktreePath:    worktree,
				Mode:            "act",
				SubprocessDepth: depth,
				RuntimeDir:      runtimeDir,
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
			if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "warm fork parent"}); err != nil {
				t.Fatalf("RunTurn %s: %v", sid, err)
			}
		}
		registerParent("s-r2-fork-root", 0)
		registerParent("s-r2-fork-nested", 1)

		cases := []struct {
			parent, child string
			wantDepth     int
		}{
			{parent: "s-r2-fork-root", child: "s-r2-fork-child-a", wantDepth: 1},
			{parent: "s-r2-fork-nested", child: "s-r2-fork-child-b", wantDepth: 2},
		}
		for _, tc := range cases {
			forkedSID, err := mgr.SpawnReadOnlySubtask(ctx, tc.parent, tc.child)
			if err != nil || forkedSID != "r2-fork-"+tc.child {
				t.Fatalf("SpawnReadOnlySubtask(%s, %s) = (%q, %v), want (%q, nil)", tc.parent, tc.child, forkedSID, err, "r2-fork-"+tc.child)
			}
			childMS, gerr := mgr.getSession(tc.child)
			if gerr != nil {
				t.Fatalf("getSession %s: %v", tc.child, gerr)
			}
			childMS.mu.Lock()
			gotDepth := childMS.cfg.SubprocessDepth
			childMS.mu.Unlock()
			if gotDepth != tc.wantDepth {
				t.Fatalf("%s SubprocessDepth = %d, want %d", tc.child, gotDepth, tc.wantDepth)
			}
		}
	})

	t.Run("PreToolUsePolicyLookupHonorsTurnMaxToolStepsOverride", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		ctx := context.Background()
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 45, 0, 0, time.UTC))

		type attemptObs struct {
			attempt        int
			firstAllow     bool
			secondDecision PreToolUseDecision
			postAllow      bool
			turnToolSteps  int
		}

		runCase := func(t *testing.T, sid string, cfgMaxToolSteps int, forceRetry bool) []attemptObs {
			t.Helper()
			var obsMu sync.Mutex
			var observed []attemptObs
			var attempts atomic.Int32
			var pidSeq atomic.Int32
			pidSeq.Store(4400)
			var mgr *WorkerManager
			mgr = NewWorkerManager(
				WithClock(fc),
				WithToolVisibilityLister(func(v mcp.ToolVisibilityContext) []mcp.ToolDefinition {
					if v.IsSwarmWorker {
						return []mcp.ToolDefinition{
							{Name: "ace_read"},
							{Name: "ace_shell"},
							{Name: "ace_swarm_post"},
							{Name: "ace_swarm_board"},
						}
					}
					return mcp.DefaultRegistry().ListToolsForContext(v)
				}),
				WithDriverFactory("r2_budget_stub", func(_ context.Context, _ SessionConfig, limits DriverLimits) (EngineDriver, error) {
					return &stubControlledSubprocDriver{
						pid:      int(pidSeq.Add(1)),
						clock:    limits.Clock,
						lastUsed: limits.Clock.Now(),
						onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
							attempt := int(attempts.Add(1))
							pol, ok := mgr.PreToolUsePolicyLookup(sid)
							if !ok {
								return SessionPromptResult{}, fmt.Errorf("PreToolUsePolicyLookup(%s) returned ok=false", sid)
							}
							first := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, pol)
							second := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, pol)
							post := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_swarm_post"}, pol)
							ms, merr := mgr.getSession(sid)
							if merr != nil {
								return SessionPromptResult{}, fmt.Errorf("getSession(%s): %w", sid, merr)
							}
							ms.mu.Lock()
							steps := ms.turnToolSteps
							ms.mu.Unlock()
							obsMu.Lock()
							observed = append(observed, attemptObs{
								attempt:        attempt,
								firstAllow:     first.Decision == "allow",
								secondDecision: second,
								postAllow:      post.Decision == "allow",
								turnToolSteps:  steps,
							})
							obsMu.Unlock()
							if forceRetry && attempt == 1 {
								// Whitespace-only text with zero tool calls is ErrEmptySuccess, which RunTurn retries.
								return SessionPromptResult{Text: "   ", StopReason: "end_turn"}, nil
							}
							return SessionPromptResult{Text: "r2-budget-ok", StopReason: "end_turn"}, nil
						},
					}, nil
				}),
			)
			t.Cleanup(func() { mgr.Shutdown(ctx) })

			if err := mgr.RegisterSession(SessionConfig{
				SessionID:    sid,
				EngineID:     "eng-r2-budget",
				EngineSpec:   config.EngineSpec{Kind: "r2_budget_stub"},
				ModelID:      "mod-r2-budget",
				Profile:      defaultProfile(),
				WorktreePath: worktree,
				Mode:         "act",
				MaxToolSteps: cfgMaxToolSteps,
				RuntimeDir:   runtimeDir,
				Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
			}); err != nil {
				t.Fatalf("RegisterSession %s: %v", sid, err)
			}
			if _, err := mgr.RunTurn(ctx, TurnRequest{
				SessionID:            sid,
				TurnSeq:              1,
				UserPrompt:           "tool budget override",
				MaxToolStepsOverride: 1,
			}); err != nil {
				t.Fatalf("RunTurn %s (cfg.MaxToolSteps=%d): %v", sid, cfgMaxToolSteps, err)
			}
			ms, gerr := mgr.getSession(sid)
			if gerr != nil {
				t.Fatalf("getSession %s after turn: %v", sid, gerr)
			}
			ms.mu.Lock()
			afterSteps, afterMax := ms.turnToolSteps, ms.turnMaxToolSteps
			ms.mu.Unlock()
			if afterMax != 0 || afterSteps != 0 {
				t.Fatalf("after RunTurn turnMaxToolSteps=%d turnToolSteps=%d, want 0 and 0", afterMax, afterSteps)
			}
			obsMu.Lock()
			defer obsMu.Unlock()
			return append([]attemptObs(nil), observed...)
		}

		// cfg.MaxToolSteps == 0: only the override creates a budget, and the retry attempt
		// must start again from turnToolSteps == 0.
		zeroObs := runCase(t, "s-r2-budget-zero", 0, true)
		if len(zeroObs) != 2 {
			t.Fatalf("cfg.MaxToolSteps=0 attempts = %d, want 2 (initial + retry)", len(zeroObs))
		}
		for _, ob := range zeroObs {
			if !ob.firstAllow {
				t.Fatalf("attempt %d first ace_read denied, want allow under override budget 1", ob.attempt)
			}
			if ob.secondDecision.Decision != "deny" || !strings.Contains(ob.secondDecision.Reason, "max_tool_steps (1)") {
				t.Fatalf("attempt %d second ace_read = %+v, want deny mentioning max_tool_steps (1)", ob.attempt, ob.secondDecision)
			}
			if !ob.postAllow {
				t.Fatalf("attempt %d ace_swarm_post denied, want exempt allow", ob.attempt)
			}
			if ob.turnToolSteps != 1 {
				t.Fatalf("attempt %d turnToolSteps = %d, want 1", ob.attempt, ob.turnToolSteps)
			}
		}
		if zeroObs[1].attempt != 2 {
			t.Fatalf("retry attempt number = %d, want 2", zeroObs[1].attempt)
		}

		// cfg.MaxToolSteps == 5: the override of 1 must still win over the higher config value.
		highObs := runCase(t, "s-r2-budget-high", 5, false)
		if len(highObs) != 1 {
			t.Fatalf("cfg.MaxToolSteps=5 attempts = %d, want 1", len(highObs))
		}
		if !highObs[0].firstAllow || highObs[0].secondDecision.Decision != "deny" ||
			!strings.Contains(highObs[0].secondDecision.Reason, "max_tool_steps (1)") || highObs[0].turnToolSteps != 1 {
			t.Fatalf("cfg.MaxToolSteps=5 first attempt = %+v, want override budget 1 enforced", highObs[0])
		}
	})

	t.Run("DirectNamespacedSwarmMCPTools", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 50, 0, 0, time.UTC))
		mgr := NewWorkerManager(
			WithClock(fc),
			WithToolVisibilityLister(func(v mcp.ToolVisibilityContext) []mcp.ToolDefinition {
				if v.IsSwarmWorker {
					return []mcp.ToolDefinition{
						{Name: "ace_read"},
						{Name: "ace_swarm_post"},
						{Name: "ace_swarm_board"},
					}
				}
				return mcp.DefaultRegistry().ListToolsForContext(v)
			}),
		)
		defer mgr.Shutdown(context.Background())

		swarmSID := "s-r2-swarm-direct"
		regSID := "s-r2-regular-direct"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    swarmSID,
			EngineID:     "eng-r2-direct",
			EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
			ModelID:      "mod-r2-direct",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
			Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
		}); err != nil {
			t.Fatalf("RegisterSession swarm: %v", err)
		}
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    regSID,
			EngineID:     "eng-r2-direct",
			EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
			ModelID:      "mod-r2-direct",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession regular: %v", err)
		}

		swarmPol, ok := mgr.PreToolUsePolicyLookup(swarmSID)
		if !ok {
			t.Fatal("PreToolUsePolicyLookup(swarm) returned ok=false")
		}
		regPol, ok := mgr.PreToolUsePolicyLookup(regSID)
		if !ok {
			t.Fatal("PreToolUsePolicyLookup(regular) returned ok=false")
		}

		direct := func(tool string) PreToolUseRequest {
			return PreToolUseRequest{ToolName: tool}
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(direct("mcp__ace-swarm__ace_read"), swarmPol); dec.Decision != "allow" {
			t.Fatalf("swarm mcp__ace-swarm__ace_read = %+v, want allow", dec)
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(direct("mcp__ace-swarm__ace_swarm_post"), swarmPol); dec.Decision != "allow" {
			t.Fatalf("swarm mcp__ace-swarm__ace_swarm_post = %+v, want allow", dec)
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(direct("mcp__ace__ace_read"), swarmPol); dec.Decision != "deny" || dec.Reason != "MCP server not allowlisted" {
			t.Fatalf("swarm mcp__ace__ace_read = %+v, want deny with MCP server not allowlisted", dec)
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(direct("mcp__ace-swarm__ace_read"), regPol); dec.Decision != "deny" || dec.Reason != "MCP server not allowlisted" {
			t.Fatalf("regular mcp__ace-swarm__ace_read = %+v, want deny with MCP server not allowlisted", dec)
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(direct("mcp__ace__ace_read"), regPol); dec.Decision != "allow" {
			t.Fatalf("regular mcp__ace__ace_read = %+v, want allow", dec)
		}
		if !isMacroToolName("mcp__ace-swarm__ace_macro") {
			t.Fatal(`isMacroToolName("mcp__ace-swarm__ace_macro") = false, want true`)
		}
		if !isMacroToolName("mcp__ace__ace_macro") || !isMacroToolName("ace_macro") {
			t.Fatal("isMacroToolName must still accept ace_macro and mcp__ace__ace_macro")
		}
		if isMacroToolName("mcp__ace-swarm__ace_read") {
			t.Fatal(`isMacroToolName("mcp__ace-swarm__ace_read") = true, want false`)
		}
	})

	t.Run("SkillReadSkippedWhenStepBudgetDenied", func(t *testing.T) {
		mountDir := filepath.Join(t.TempDir(), "skills")
		skillFile := filepath.Join(mountDir, "deploy-guard", "SKILL.md")
		var hits []string
		denyPol := PreToolUsePolicy{
			SkillsMountDir: mountDir,
			OnSkillRead:    func(slug string) { hits = append(hits, slug) },
			CheckToolStepBudget: func(string) (bool, string) {
				return false, "max_tool_steps (1) reached"
			},
		}

		mcpReq := PreToolUseRequest{
			ToolName:  "ace_read",
			ToolInput: json.RawMessage(fmt.Sprintf(`{"Path":%q}`, skillFile)),
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(mcpReq, denyPol); dec.Decision != "deny" || dec.Reason != "max_tool_steps (1) reached" {
			t.Fatalf("budget-denied ace_read = %+v, want deny with max_tool_steps (1) reached", dec)
		}
		if len(hits) != 0 {
			t.Fatalf("OnSkillRead hits after denied ace_read = %v, want none", hits)
		}

		nativeReq := PreToolUseRequest{
			ToolName:  "read_file",
			ToolInput: json.RawMessage(fmt.Sprintf(`{"file_path":%q}`, skillFile)),
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(nativeReq, denyPol); dec.Decision != "deny" || dec.Reason != "max_tool_steps (1) reached" {
			t.Fatalf("budget-denied read_file = %+v, want deny with max_tool_steps (1) reached", dec)
		}
		if len(hits) != 0 {
			t.Fatalf("OnSkillRead hits after denied read_file = %v, want none", hits)
		}

		// Positive control: an allowed ace_read still reports the skill hit.
		allowPol := denyPol
		allowPol.CheckToolStepBudget = func(string) (bool, string) { return true, "" }
		if dec := EvaluatePreToolUseRequestWithPolicy(mcpReq, allowPol); dec.Decision != "allow" {
			t.Fatalf("budget-allowed ace_read = %+v, want allow", dec)
		}
		if len(hits) != 1 || hits[0] != "deploy-guard" {
			t.Fatalf("OnSkillRead hits after allowed ace_read = %v, want [deploy-guard]", hits)
		}
	})

	t.Run("LiveTurnStateResetClearsPlanRecorded", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		ctx := context.Background()
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 16, 55, 0, 0, time.UTC))
		var planMu sync.Mutex
		var planCalls []string
		mgr := NewWorkerManager(
			WithClock(fc),
			WithPlanRecorder(func(sessionID string) bool {
				planMu.Lock()
				planCalls = append(planCalls, sessionID)
				planMu.Unlock()
				return true
			}),
		)
		defer mgr.Shutdown(ctx)

		sid := "s-r2-plan-reset"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-r2-plan",
			EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
			ModelID:      "mod-r2-plan",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession %s: %v", sid, err)
		}

		st := newLiveTurnState(1, 1000)
		st.planRecorded = true
		st.phase = "streaming"
		seqBefore := st.updateSeq
		if got := st.reset(2000); got != seqBefore+1 {
			t.Fatalf("reset updateSeq = %d, want %d", got, seqBefore+1)
		}
		if st.planRecorded {
			t.Fatal("liveTurnState.reset left planRecorded=true")
		}
		if st.phase != "starting" || st.startedAtMS != 2000 {
			t.Fatalf("reset state = (phase=%q, startedAtMS=%d), want (starting, 2000)", st.phase, st.startedAtMS)
		}

		// A retried attempt must be able to report a fresh <plan> block after the reset.
		ms.mu.Lock()
		ms.activeTurn = st
		ms.activeTurn.planRecorded = true
		ms.mu.Unlock()
		mgr.recordPlanBlockFallback(ms, sid, "<plan>step one</plan>")
		planMu.Lock()
		gotCalls := append([]string(nil), planCalls...)
		planMu.Unlock()
		if len(gotCalls) != 0 {
			t.Fatalf("planRecorder calls before reset = %v, want none", gotCalls)
		}

		ms.mu.Lock()
		ms.activeTurn.reset(3000)
		ms.mu.Unlock()
		mgr.recordPlanBlockFallback(ms, sid, "<plan>step two</plan>")
		planMu.Lock()
		gotCalls = append([]string(nil), planCalls...)
		planMu.Unlock()
		if len(gotCalls) != 1 || gotCalls[0] != sid {
			t.Fatalf("planRecorder calls after reset = %v, want [%q]", gotCalls, sid)
		}
		ms.mu.Lock()
		ms.activeTurn = nil
		ms.mu.Unlock()
	})
}

// staticPrefixInbandStubDriver simulates an ACP stdio engine (for example agy-acp) that never
// advertises the systemPrompt.append capability, so StaticPrefix must be delivered in-band.
type staticPrefixInbandStubDriver struct {
	prefixAndRulesStubDriver
	confirmed bool
}

func (d *staticPrefixInbandStubDriver) SystemPromptAppendConfirmed() bool { return d.confirmed }

func TestStaticPrefixInjectedInPromptWhenSystemPromptAppendNotAdvertised(t *testing.T) {
	base, runtimeDir, worktree := newIsolatedEnv(t)
	store, bs := openACPStore(t, base, config.RealClock{})
	ctx := context.Background()
	sid := "s-static-prefix-inband"
	seedSessionRow(t, store, sid, worktree, time.Now().Unix())

	stub := &staticPrefixInbandStubDriver{confirmed: false}
	mgr := NewWorkerManager(
		WithStore(store),
		WithBlobStore(bs),
		WithDriverFactory("stub_no_sysappend", func(_ context.Context, _ SessionConfig, _ DriverLimits) (EngineDriver, error) {
			return stub, nil
		}),
	)
	defer mgr.Shutdown(ctx)

	if err := mgr.RegisterSession(SessionConfig{
		SessionID: sid,
		EngineID:  "eng-inband",
		EngineSpec: config.EngineSpec{
			Kind: "stub_no_sysappend",
		},
		ModelID:      "m1",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		StaticPrefix: "INBAND-STATIC-PREFIX-V1",
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Turn 1 opens a fresh ACP session on an engine that does not advertise systemPrompt.append,
	// so the frozen StaticPrefix must be prepended in-band exactly once.
	t1, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "turn one"})
	if err != nil {
		t.Fatalf("Turn 1: %v", err)
	}
	wantBlock := "<ace-system-instructions>\nINBAND-STATIC-PREFIX-V1\n</ace-system-instructions>"
	if !strings.HasPrefix(t1.PromptSent, wantBlock) {
		t.Fatalf("Turn 1 prompt does not start with in-band StaticPrefix block %q:\n%s", wantBlock, t1.PromptSent)
	}
	if n := strings.Count(t1.PromptSent, "<ace-system-instructions>"); n != 1 {
		t.Fatalf("Turn 1 prompt has %d ace-system-instructions blocks, want 1:\n%s", n, t1.PromptSent)
	}

	// Turn 2 reuses the same ACP session: the in-band prefix must NOT be duplicated.
	t2, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "turn two"})
	if err != nil {
		t.Fatalf("Turn 2: %v", err)
	}
	if strings.Contains(t2.PromptSent, "<ace-system-instructions>") {
		t.Fatalf("Turn 2 prompt duplicated in-band StaticPrefix block:\n%s", t2.PromptSent)
	}
	if strings.Contains(t2.PromptSent, "INBAND-STATIC-PREFIX-V1") {
		t.Fatalf("Turn 2 prompt re-sent StaticPrefix:\n%s", t2.PromptSent)
	}
}

// deterministicDeadlineContext fires a genuine context.DeadlineExceeded at the exact point a
// test chooses, so deadline regression tests never depend on wall-clock timers or sleeps.
type deterministicDeadlineContext struct {
	parent context.Context
	done   chan struct{}
	once   sync.Once
	fired  atomic.Bool
}

func newDeterministicDeadlineContext(parent context.Context) *deterministicDeadlineContext {
	return &deterministicDeadlineContext{parent: parent, done: make(chan struct{})}
}

func (c *deterministicDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *deterministicDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *deterministicDeadlineContext) Err() error {
	if c.fired.Load() {
		return context.DeadlineExceeded
	}
	return c.parent.Err()
}

func (c *deterministicDeadlineContext) Value(key any) any { return c.parent.Value(key) }

// fire marks the context as deadline-exceeded before releasing every derived context.
func (c *deterministicDeadlineContext) fire() {
	c.once.Do(func() {
		c.fired.Store(true)
		close(c.done)
	})
}

// swarmToolVisibilityLister exposes the built-in swarm tool surface for swarm worker sessions.
func swarmToolVisibilityLister(v mcp.ToolVisibilityContext) []mcp.ToolDefinition {
	if v.IsSwarmWorker {
		return []mcp.ToolDefinition{
			{Name: "ace_read"},
			{Name: "ace_shell"},
			{Name: "ace_swarm_post"},
			{Name: "ace_swarm_board"},
		}
	}
	return mcp.DefaultRegistry().ListToolsForContext(v)
}

func openAIRequestToolNames(tools []openAIToolDef) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Function.Name
	}
	return names
}

// fixedDeadlineContext advertises a deterministic Deadline() driven by FakeClock without
// scheduling any wall-clock timer.
type fixedDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c fixedDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestOpenAIHTTPSwarmPartialUsageAndLiveCallbacksOnDeadline(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))
	dctx := newDeterministicDeadlineContext(context.Background())
	defer dctx.fire()

	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeCapturedOpenAIReq(t, r)
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "call_dl_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "ace_read",
								"arguments": `{"path":"README.md"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{},
				"usage": map[string]any{
					"prompt_tokens": 1000,
					"prompt_tokens_details": map[string]any{
						"cached_tokens": 800,
					},
					"completion_tokens": 50,
					"total_tokens":      1050,
				},
			})
			writeOpenAISSEDone(t, w, flusher)
			return
		}
		writeOpenAISSEChunk(t, w, flusher, map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"content": "partial-before-deadline"},
			}},
		})
		dctx.fire()
		<-r.Context().Done()
	}))
	defer srv.Close()

	var updMu sync.Mutex
	var updates []UpdateEvent
	var toolRuns atomic.Int32
	mgr := NewWorkerManager(
		WithClock(fc),
		WithToolVisibilityLister(swarmToolVisibilityLister),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
			toolRuns.Add(1)
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok:" + toolName}}}, nil
		}),
	)
	defer mgr.Shutdown(context.Background())

	sid := "s-openai-swarm-deadline-usage"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-swarm-dl",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "mod-swarm-dl",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
		Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
		Callbacks: WorkerCallbacks{
			OnUpdate: func(ev UpdateEvent) {
				updMu.Lock()
				updates = append(updates, ev)
				updMu.Unlock()
			},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(dctx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "inspect repo",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunTurn err = %v, want context.DeadlineExceeded", err)
	}
	if res.ToolCalls != 1 || toolRuns.Load() != 1 {
		t.Fatalf("ToolCalls=%d toolRuns=%d, want 1 and 1", res.ToolCalls, toolRuns.Load())
	}
	if res.Trace == nil || res.Trace.Usage == nil {
		t.Fatalf("res.Trace or res.Trace.Usage is nil: trace=%+v", res.Trace)
	}
	if res.Trace.Usage.InputTokens < 1000 || res.Trace.Usage.CachedReadTokens != 800 || res.Trace.Usage.OutputTokens < 50 {
		t.Fatalf("res.Trace.Usage = %+v, want InputTokens>=1000 CachedReadTokens==800 OutputTokens>=50", *res.Trace.Usage)
	}
	if len(res.Trace.ToolCalls) != 1 || res.Trace.ToolCalls[0].Name != "ace_read" {
		t.Fatalf("res.Trace.ToolCalls = %+v, want single ace_read entry without duplication", res.Trace.ToolCalls)
	}

	updMu.Lock()
	gotUpdates := append([]UpdateEvent(nil), updates...)
	updMu.Unlock()
	var usageUpdates int
	var toolCallUpdates int
	for _, ev := range gotUpdates {
		if ev.Kind == "usage_update" && ev.Usage != nil && ev.Usage.InputTokens >= 1000 {
			usageUpdates++
		}
		if ev.Kind == "tool_call" && ev.ToolName == "ace_read" {
			toolCallUpdates++
		}
	}
	if usageUpdates == 0 {
		t.Fatalf("OnUpdate observed 0 usage_update events with Usage!=nil; all=%+v", gotUpdates)
	}
	if toolCallUpdates != 1 {
		t.Fatalf("OnUpdate observed %d ace_read tool_call events, want 1; all=%+v", toolCallUpdates, gotUpdates)
	}
}

func TestOpenAIHTTPSwarmSoftDeadlineWrapUpPreservesSwarmPost(t *testing.T) {
	runSubcase := func(t *testing.T, name string, step2Tool string, step2Args string, finalText string, wantToolCalls int, wantCallerRuns int32) ([]capturedOpenAIReq, []string, TurnResult) {
		t.Helper()
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC))
		turnCtx := fixedDeadlineContext{
			Context:  context.Background(),
			deadline: fc.Now().Add(120 * time.Second),
		}

		var reqsMu sync.Mutex
		var reqs []capturedOpenAIReq
		var callNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			creq := decodeCapturedOpenAIReq(t, r)
			reqsMu.Lock()
			reqs = append(reqs, creq)
			reqsMu.Unlock()
			n := callNum.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			switch n {
			case 1:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []any{map[string]any{
								"index": 0,
								"id":    "call_wrap_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "ace_read",
									"arguments": `{"path":"a.go"}`,
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
			case 2:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []any{map[string]any{
								"index": 0,
								"id":    "call_wrap_2",
								"type":  "function",
								"function": map[string]any{
									"name":      step2Tool,
									"arguments": step2Args,
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
				})
			default:
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{
						"index":         0,
						"delta":         map[string]any{"content": finalText},
						"finish_reason": "stop",
					}},
				})
			}
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		var callerMu sync.Mutex
		var calledTools []string
		var callerRuns atomic.Int32
		mgr := NewWorkerManager(
			WithClock(fc),
			WithToolVisibilityLister(swarmToolVisibilityLister),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
				runIdx := callerRuns.Add(1)
				callerMu.Lock()
				calledTools = append(calledTools, toolName)
				callerMu.Unlock()
				if runIdx == 1 {
					// Leave 25s remaining (<= 30s WrapUpMargin) to trigger soft-deadline wrap-up.
					fc.Advance(95 * time.Second)
				}
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok:" + toolName}}}, nil
			}),
		)
		defer mgr.Shutdown(context.Background())

		sid := "s-openai-swarm-wrapup-" + name
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-swarm-wrap-" + name,
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "mod-swarm-wrap",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
			WrapUpMargin: 30 * time.Second,
			Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", name, err)
		}

		res, err := mgr.RunTurn(turnCtx, TurnRequest{
			SessionID:  sid,
			TurnSeq:    1,
			UserPrompt: "audit module",
		})
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", name, err)
		}
		if res.StopReason != "deadline_wrapup" || res.AssistantText != finalText || res.ToolCalls != wantToolCalls {
			t.Fatalf("%s outcome = (stop=%q text=%q tools=%d), want (deadline_wrapup, %q, %d)",
				name, res.StopReason, res.AssistantText, res.ToolCalls, finalText, wantToolCalls)
		}
		if gotRuns := callerRuns.Load(); gotRuns != wantCallerRuns {
			t.Fatalf("%s inProcessToolCaller runs = %d, want %d (called=%v)", name, gotRuns, wantCallerRuns, calledTools)
		}

		reqsMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqsMu.Unlock()
		if len(gotReqs) != 3 {
			t.Fatalf("%s HTTP call count = %d, want 3", name, len(gotReqs))
		}
		if gotTools := openAIRequestToolNames(gotReqs[1].Tools); !reflect.DeepEqual(gotTools, []string{"ace_swarm_post"}) {
			t.Fatalf("%s call 2 tools = %v, want [ace_swarm_post]", name, gotTools)
		}
		if len(gotReqs[2].Tools) != 0 {
			t.Fatalf("%s call 3 tools = %v, want zero tools", name, openAIRequestToolNames(gotReqs[2].Tools))
		}
		callerMu.Lock()
		gotCalled := append([]string(nil), calledTools...)
		callerMu.Unlock()
		return gotReqs, gotCalled, res
	}

	t.Run("wrapup_executes_swarm_post", func(t *testing.T) {
		_, called, _ := runSubcase(t, "post", "ace_swarm_post", `{"body":"finding"}`, "wrapup-posted-summary", 2, 2)
		if !reflect.DeepEqual(called, []string{"ace_read", "ace_swarm_post"}) {
			t.Fatalf("called tools = %v, want [ace_read ace_swarm_post]", called)
		}
	})

	t.Run("wrapup_rejects_read_tool", func(t *testing.T) {
		reqs, called, _ := runSubcase(t, "reject-read", "ace_read", `{"path":"b.go"}`, "wrapup-rejected-read-summary", 1, 1)
		if !reflect.DeepEqual(called, []string{"ace_read"}) {
			t.Fatalf("called tools = %v, want [ace_read] only", called)
		}
		var sawDisabledMsg bool
		for _, m := range reqs[2].Messages {
			if string(m["role"]) == `"tool"` {
				content := mustUnmarshalJSONString(t, m["content"])
				if strings.Contains(content, "Reading tools are disabled during wrap-up") {
					sawDisabledMsg = true
				}
			}
		}
		if !sawDisabledMsg {
			t.Fatalf("call 3 tool messages missing disabled-reading notice: %+v", reqs[2].Messages)
		}
	})
}

func TestOpenAIHTTPSwarmMaxToolStepsAllowsFinalSwarmPost(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))

	var reqsMu sync.Mutex
	var reqs []capturedOpenAIReq
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		creq := decodeCapturedOpenAIReq(t, r)
		reqsMu.Lock()
		reqs = append(reqs, creq)
		reqsMu.Unlock()
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		switch n {
		case 1:
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "call_ms_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "ace_read",
								"arguments": `{"path":"main.go"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		case 2:
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "call_ms_2",
							"type":  "function",
							"function": map[string]any{
								"name":      "ace_swarm_post",
								"arguments": `{"body":"final verified finding"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			})
		default:
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{
					"index":         0,
					"delta":         map[string]any{"content": "max-steps-swarm-summary"},
					"finish_reason": "stop",
				}},
			})
		}
		writeOpenAISSEDone(t, w, flusher)
	}))
	defer srv.Close()

	var callerMu sync.Mutex
	var calledTools []string
	mgr := NewWorkerManager(
		WithClock(fc),
		WithToolVisibilityLister(swarmToolVisibilityLister),
		WithOpenAIHTTPClient(srv.Client()),
		WithInProcessToolCaller(func(_ context.Context, _, _, toolName string, _ json.RawMessage) (mcp.CallToolResult, error) {
			callerMu.Lock()
			calledTools = append(calledTools, toolName)
			callerMu.Unlock()
			return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "ok:" + toolName}}}, nil
		}),
	)
	defer mgr.Shutdown(context.Background())

	sid := "s-openai-swarm-max-steps"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-swarm-ms",
		EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
		ModelID:      "mod-swarm-ms",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		MaxToolSteps: 1,
		RuntimeDir:   runtimeDir,
		Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	res, err := mgr.RunTurn(context.Background(), TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "check step budget",
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != "max_tool_steps" || res.AssistantText != "max-steps-swarm-summary" || res.ToolCalls != 2 {
		t.Fatalf("outcome = (stop=%q text=%q tools=%d), want (max_tool_steps, max-steps-swarm-summary, 2)",
			res.StopReason, res.AssistantText, res.ToolCalls)
	}
	callerMu.Lock()
	gotCalled := append([]string(nil), calledTools...)
	callerMu.Unlock()
	if !reflect.DeepEqual(gotCalled, []string{"ace_read", "ace_swarm_post"}) {
		t.Fatalf("called tools = %v, want [ace_read ace_swarm_post]", gotCalled)
	}
	reqsMu.Lock()
	gotReqs := append([]capturedOpenAIReq(nil), reqs...)
	reqsMu.Unlock()
	if len(gotReqs) != 3 {
		t.Fatalf("HTTP call count = %d, want 3", len(gotReqs))
	}
	if gotTools := openAIRequestToolNames(gotReqs[1].Tools); !reflect.DeepEqual(gotTools, []string{"ace_swarm_post"}) {
		t.Fatalf("call 2 tools = %v, want [ace_swarm_post]", gotTools)
	}
	if len(gotReqs[2].Tools) != 0 {
		t.Fatalf("call 3 tools = %v, want zero tools", openAIRequestToolNames(gotReqs[2].Tools))
	}
}

func TestPreToolUseSoftDeadlineWrapUpDeniesReadAllowsSwarmPost(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC))
	sid := "s-pretool-soft-deadline"

	type softObs struct {
		earlyRead  PreToolUseDecision
		earlySteps int
		lateRead   PreToolUseDecision
		lateSteps  int
		latePost   PreToolUseDecision
		lateBoard  PreToolUseDecision
		finalSteps int
	}
	var obs softObs
	var obsSet bool
	var mgr *WorkerManager
	mgr = NewWorkerManager(
		WithClock(fc),
		WithToolVisibilityLister(swarmToolVisibilityLister),
		WithDriverFactory("soft_deadline_stub", func(_ context.Context, _ SessionConfig, limits DriverLimits) (EngineDriver, error) {
			return &stubControlledSubprocDriver{
				pid:      4601,
				clock:    limits.Clock,
				lastUsed: limits.Clock.Now(),
				onPrompt: func(_ context.Context, _ string) (SessionPromptResult, error) {
					pol, ok := mgr.PreToolUsePolicyLookup(sid)
					if !ok {
						return SessionPromptResult{}, fmt.Errorf("PreToolUsePolicyLookup(%s) returned ok=false", sid)
					}
					ms, merr := mgr.getSession(sid)
					if merr != nil {
						return SessionPromptResult{}, fmt.Errorf("getSession(%s): %w", sid, merr)
					}
					readSteps := func() int {
						ms.mu.Lock()
						defer ms.mu.Unlock()
						return ms.turnToolSteps
					}

					// At T+50s (50s left > 30s WrapUpMargin): ace_read is allowed and increments turnToolSteps.
					fc.Advance(50 * time.Second)
					obs.earlyRead = EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, pol)
					obs.earlySteps = readSteps()

					// At T+75s (25s left <= 30s WrapUpMargin): ace_read is denied without incrementing turnToolSteps,
					// while ace_swarm_post and ace_swarm_board remain allowed.
					fc.Advance(25 * time.Second)
					obs.lateRead = EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_read"}, pol)
					obs.lateSteps = readSteps()
					obs.latePost = EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_swarm_post"}, pol)
					obs.lateBoard = EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "ace_swarm_board"}, pol)
					obs.finalSteps = readSteps()
					obsSet = true
					return SessionPromptResult{Text: "soft-deadline-ok", StopReason: "end_turn"}, nil
				},
			}, nil
		}),
	)
	defer mgr.Shutdown(context.Background())

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-pretool-sd",
		EngineSpec:   config.EngineSpec{Kind: "soft_deadline_stub"},
		ModelID:      "mod-pretool-sd",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		MaxToolSteps: 5,
		WrapUpMargin: 30 * time.Second,
		RuntimeDir:   runtimeDir,
		Visibility:   &mcp.ToolVisibilityContext{IsSwarmWorker: true},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	turnCtx := fixedDeadlineContext{
		Context:  context.Background(),
		deadline: fc.Now().Add(100 * time.Second),
	}
	res, err := mgr.RunTurn(turnCtx, TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: "check pre-tool soft deadline",
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.AssistantText != "soft-deadline-ok" || !obsSet {
		t.Fatalf("unexpected RunTurn result: text=%q obsSet=%v", res.AssistantText, obsSet)
	}
	if obs.earlyRead.Decision != "allow" || obs.earlySteps != 1 {
		t.Fatalf("T+50s ace_read = (%+v, steps=%d), want (allow, 1)", obs.earlyRead, obs.earlySteps)
	}
	if obs.lateRead.Decision != "deny" || !strings.Contains(obs.lateRead.Reason, "time budget wrap-up") || obs.lateSteps != 1 {
		t.Fatalf("T+75s ace_read = (%+v, steps=%d), want (deny with 'time budget wrap-up', steps=1)", obs.lateRead, obs.lateSteps)
	}
	if obs.latePost.Decision != "allow" {
		t.Fatalf("T+75s ace_swarm_post = %+v, want allow", obs.latePost)
	}
	if obs.lateBoard.Decision != "allow" {
		t.Fatalf("T+75s ace_swarm_board = %+v, want allow", obs.lateBoard)
	}
	if obs.finalSteps != 1 {
		t.Fatalf("final turnToolSteps = %d, want 1 (unchanged by deny and swarm board/post)", obs.finalSteps)
	}

	ms, err := mgr.getSession(sid)
	if err != nil {
		t.Fatalf("getSession after RunTurn: %v", err)
	}
	ms.mu.Lock()
	afterDeadline, afterMargin, afterSteps := ms.turnDeadline, ms.turnWrapUpMargin, ms.turnToolSteps
	ms.mu.Unlock()
	if !afterDeadline.IsZero() || afterMargin != 0 || afterSteps != 0 {
		t.Fatalf("post-turn state = (deadline=%v margin=%v steps=%d), want zero values", afterDeadline, afterMargin, afterSteps)
	}
}

func TestWorkerManagerFallbackChainsAndCancellation(t *testing.T) {
	t.Run("RunTurnFallsBackThroughChainAndRestoresPrimary", func(t *testing.T) {
		ctx := context.Background()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)
		sid := "s-fb-chain"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var spawnOrder []string
		var capturedEffort string
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_fb", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				spawnOrder = append(spawnOrder, cfg.EngineID+"/"+cfg.ModelID+"@"+cfg.Effort)
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						switch cfg.ModelID {
						case "m-primary":
							return SessionPromptResult{}, errors.New("primary backend unavailable")
						case "m-fb1":
							return SessionPromptResult{}, errors.New("fallback 1 failed")
						case "m-fb2":
							capturedEffort = cfg.Effort
							return SessionPromptResult{StopReason: "end_turn", Text: "answered by fb2"}, nil
						default:
							return SessionPromptResult{}, fmt.Errorf("unexpected model %s", cfg.ModelID)
						}
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-p",
			EngineSpec:   config.EngineSpec{Kind: "stub_fb"},
			ModelID:      "m-primary",
			Effort:       "high",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Fallbacks: []FallbackCandidate{
				{EngineID: "eng-f1", EngineSpec: config.EngineSpec{Kind: "stub_fb"}, ModelID: "m-fb1", Effort: "medium", Profile: defaultProfile()},
				{EngineID: "eng-f2", EngineSpec: config.EngineSpec{Kind: "stub_fb"}, ModelID: "m-fb2", Effort: "low", Profile: defaultProfile()},
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "hello fallback"})
		if err != nil {
			t.Fatalf("RunTurn err = %v, want nil", err)
		}
		if res.AssistantText != "answered by fb2" || res.EngineID != "eng-f2" || res.ModelID != "m-fb2" || res.Effort != "low" || res.FallbackIndex != 2 {
			t.Fatalf("RunTurn result = %+v, want fb2 (FallbackIndex=2, Effort=low)", res)
		}
		if capturedEffort != "low" {
			t.Fatalf("capturedEffort = %q, want low", capturedEffort)
		}
		wantOrder := []string{"eng-p/m-primary@high", "eng-f1/m-fb1@medium", "eng-f2/m-fb2@low"}
		if !reflect.DeepEqual(spawnOrder, wantOrder) {
			t.Fatalf("spawnOrder = %v, want %v", spawnOrder, wantOrder)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession: %v", gerr)
		}
		ms.mu.Lock()
		gotPrimaryEngine, gotPrimaryModel, gotPrimaryEffort := ms.cfg.EngineID, ms.cfg.ModelID, ms.cfg.Effort
		ms.mu.Unlock()
		if gotPrimaryEngine != "eng-p" || gotPrimaryModel != "m-primary" || gotPrimaryEffort != "high" {
			t.Fatalf("post-turn session cfg = (%s, %s, %s), want restored primary (eng-p, m-primary, high)", gotPrimaryEngine, gotPrimaryModel, gotPrimaryEffort)
		}
	})

	t.Run("QuotaBlockedPrimarySkipsDirectlyToFallbackWithoutSpawningPrimary", func(t *testing.T) {
		ctx := context.Background()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		t0 := time.Date(2026, 12, 29, 17, 10, 0, 0, time.UTC)
		fc := config.NewFakeClock(t0)
		store, bs := openACPStore(t, base, fc)
		sid := "s-fb-quota"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		probe := &stubDetailedQuotaProbe{
			details: func(int) (map[string]quota.BucketSnapshot, error) {
				return map[string]quota.BucketSnapshot{
					"b-empty": {RemainingRatio: 0.0},
					"b-ok":    {RemainingRatio: 0.9},
				}, nil
			},
		}
		qCfg := config.QuotaConfig{Mode: "command", MinRemainingRatio: 0.05, ProbeCacheTTLS: 60}
		engCfg := config.EnginesConfig{Engines: map[string]config.EngineSpec{
			"eng-empty": {Kind: "stub_fbq", QuotaBucket: "b-empty"},
			"eng-ok":    {Kind: "stub_fbq", QuotaBucket: "b-ok"},
		}}
		qg := quota.NewCommandQuotaGuard(qCfg, engCfg, quota.WithCommandClock(fc), quota.WithProbeAdapter(probe))

		var spawnedModels []string
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithQuotaGuard(qg),
			WithDriverFactory("stub_fbq", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				spawnedModels = append(spawnedModels, cfg.ModelID)
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						return SessionPromptResult{StopReason: "end_turn", Text: "ok from quota fallback"}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-empty",
			EngineSpec:   engCfg.Engines["eng-empty"],
			ModelID:      "m-empty",
			Effort:       "high",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Fallbacks: []FallbackCandidate{
				{EngineID: "eng-ok", EngineSpec: engCfg.Engines["eng-ok"], ModelID: "m-ok", Effort: "low", Profile: defaultProfile()},
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "run with quota fallback"})
		if err != nil {
			t.Fatalf("RunTurn err = %v, want nil", err)
		}
		if res.ModelID != "m-ok" || res.FallbackIndex != 1 {
			t.Fatalf("RunTurn result = %+v, want m-ok FallbackIndex=1", res)
		}
		if !reflect.DeepEqual(spawnedModels, []string{"m-ok"}) {
			t.Fatalf("spawnedModels = %v, want [m-ok]", spawnedModels)
		}
	})

	t.Run("ContextCanceledNeverTriggersFallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 17, 20, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)
		sid := "s-fb-cancel"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var fbSpawns atomic.Int32
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_fbc", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				if cfg.ModelID == "m-fb1" {
					fbSpawns.Add(1)
				}
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						cancel()
						return SessionPromptResult{}, context.Canceled
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(context.Background())

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-p",
			EngineSpec:   config.EngineSpec{Kind: "stub_fbc"},
			ModelID:      "m-primary",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Fallbacks: []FallbackCandidate{
				{EngineID: "eng-f1", EngineSpec: config.EngineSpec{Kind: "stub_fbc"}, ModelID: "m-fb1", Profile: defaultProfile()},
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		if _, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "cancel me"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("RunTurn err = %v, want context.Canceled", err)
		}
		if got := fbSpawns.Load(); got != 0 {
			t.Fatalf("fallback spawns after context.Canceled = %d, want 0", got)
		}
	})

	t.Run("SpawnReviewerSessionFallsBackAndRetainsRemainingFallbacks", func(t *testing.T) {
		ctx := context.Background()
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 29, 17, 30, 0, 0, time.UTC))

		var spawned []string
		mgr := NewWorkerManager(
			WithClock(fc),
			WithDriverFactory("stub_revfb", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				spawned = append(spawned, cfg.ModelID)
				if cfg.ModelID == "m-primary" {
					return nil, errors.New("primary spawn boom")
				}
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						if cfg.ModelID == "m-fb1" {
							return SessionPromptResult{}, errors.New("fb1 prompt boom")
						}
						return SessionPromptResult{StopReason: "end_turn", Text: "reviewer fb2 ok"}, nil
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		sid := "rev-fb-1"
		if _, err := mgr.SpawnReviewerSession(ctx, SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-p",
			EngineSpec:   config.EngineSpec{Kind: "stub_revfb"},
			ModelID:      "m-primary",
			RoleID:       config.RoleReviewer,
			Profile:      config.ModelBehaviorProfile{ProfileID: "ro", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Ephemeral:    true,
			Fallbacks: []FallbackCandidate{
				{EngineID: "eng-f1", EngineSpec: config.EngineSpec{Kind: "stub_revfb"}, ModelID: "m-fb1", Effort: "medium", Profile: defaultProfile()},
				{EngineID: "eng-f2", EngineSpec: config.EngineSpec{Kind: "stub_revfb"}, ModelID: "m-fb2", Effort: "low", Profile: defaultProfile()},
			},
		}); err != nil {
			t.Fatalf("SpawnReviewerSession: %v", err)
		}
		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "review patch"})
		if err != nil {
			t.Fatalf("RunTurn reviewer fallback err = %v, want nil", err)
		}
		if res.ModelID != "m-fb2" || res.AssistantText != "reviewer fb2 ok" {
			t.Fatalf("reviewer RunTurn = %+v, want m-fb2", res)
		}
		if !reflect.DeepEqual(spawned, []string{"m-primary", "m-fb1", "m-fb2"}) {
			t.Fatalf("reviewer spawn sequence = %v, want [m-primary m-fb1 m-fb2]", spawned)
		}
	})
}

// wave6ReviewerStubDriver is a minimal in-process EngineDriver that records the
// DriverSessionParams handed to session/new so tests can assert which ACP session ref and
// static prefix a reviewer candidate was actually spawned with.
type wave6ReviewerStubDriver struct {
	mu      sync.Mutex
	nextSID int
	closed  atomic.Bool
	onNew   func(DriverSessionParams)
}

func (d *wave6ReviewerStubDriver) PID() int            { return 0 }
func (d *wave6ReviewerStubDriver) LastUsed() time.Time { return time.Now() }
func (d *wave6ReviewerStubDriver) Touch()              {}
func (d *wave6ReviewerStubDriver) Close()              { d.closed.Store(true) }

func (d *wave6ReviewerStubDriver) NewSession(_ context.Context, p DriverSessionParams) (string, error) {
	d.mu.Lock()
	d.nextSID++
	sid := fmt.Sprintf("wave6-rev-sid-%d", d.nextSID)
	d.mu.Unlock()
	if d.onNew != nil {
		d.onNew(p)
	}
	return sid, nil
}

func (d *wave6ReviewerStubDriver) LoadSession(_ context.Context, p DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}

func (d *wave6ReviewerStubDriver) ForkSession(context.Context, DriverSessionParams) (string, error) {
	return "", ErrForkUnsupported
}

func (d *wave6ReviewerStubDriver) Prompt(context.Context, string, []PromptContentBlock) (SessionPromptResult, error) {
	return SessionPromptResult{StopReason: "end_turn", Text: "wave6 reviewer ok"}, nil
}

func (d *wave6ReviewerStubDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}

func (d *wave6ReviewerStubDriver) CancelSession(string) error { return nil }

// TestWave6ACPFallbackRegressions pins the Wave 6 ACP fallback-safety fixes: reviewer
// fallback spawn hygiene (stale acpSessionID + StaticPrefix leakage), no turn replay on a
// fallback engine after side-effecting tool calls, and UTF-8 safe reason truncation.
func TestWave6ACPFallbackRegressions(t *testing.T) {
	t.Run("S1_SpawnReviewerFallbackClearsStaleACPSessionIDAndUsesFallbackStaticPrefix", func(t *testing.T) {
		ctx := context.Background()
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC))

		const (
			stalePrimarySID = "stale-primary-acp-sid"
			primaryPrefix   = "PRIMARY-STATIC-PREFIX-MUST-NOT-LEAK"
			fallbackPrefix  = "FALLBACK-STATIC-PREFIX-OWN"
		)

		var mu sync.Mutex
		var newSessionParams []DriverSessionParams
		mgr := NewWorkerManager(
			WithClock(fc),
			WithDriverFactory("stub_w6_rev", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				if cfg.ModelID == "m-primary" {
					return nil, errors.New("primary reviewer spawn boom")
				}
				return &wave6ReviewerStubDriver{onNew: func(p DriverSessionParams) {
					mu.Lock()
					newSessionParams = append(newSessionParams, p)
					mu.Unlock()
				}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		sid := "s-w6-rev-fallback"
		gotSID, err := mgr.SpawnReviewerSession(ctx, SessionConfig{
			SessionID:     sid,
			EngineID:      "eng-shared",
			EngineSpec:    config.EngineSpec{Kind: "stub_w6_rev"},
			ModelID:       "m-primary",
			RoleID:        config.RoleReviewer,
			Profile:       defaultProfile(),
			WorktreePath:  worktree,
			RuntimeDir:    runtimeDir,
			ACPSessionRef: stalePrimarySID,
			StaticPrefix:  primaryPrefix,
			Ephemeral:     true,
			Fallbacks: []FallbackCandidate{
				// The fallback shares the primary EngineID so RegisterSession's engineChanged
				// reset cannot mask a leaked acpSessionID or a leaked StaticPrefix.
				{EngineID: "eng-shared", EngineSpec: config.EngineSpec{Kind: "stub_w6_rev"}, ModelID: "m-fb1", StaticPrefix: fallbackPrefix, Profile: defaultProfile()},
			},
		})
		if err != nil {
			t.Fatalf("SpawnReviewerSession: %v", err)
		}
		if gotSID != "wave6-rev-sid-1" {
			t.Fatalf("SpawnReviewerSession sid = %q, want wave6-rev-sid-1", gotSID)
		}

		mu.Lock()
		params := append([]DriverSessionParams(nil), newSessionParams...)
		mu.Unlock()
		if len(params) != 1 {
			t.Fatalf("fallback session/new calls = %d, want 1", len(params))
		}
		if params[0].ProviderSessionID != "" {
			t.Fatalf("fallback session/new ProviderSessionID = %q, want empty (stale primary ACP session id leaked)", params[0].ProviderSessionID)
		}
		if params[0].ModelID != "m-fb1" {
			t.Fatalf("fallback session/new ModelID = %q, want m-fb1", params[0].ModelID)
		}
		if params[0].StaticPrefix != fallbackPrefix || strings.Contains(params[0].StaticPrefix, primaryPrefix) {
			t.Fatalf("fallback session/new StaticPrefix = %q, want %q without the primary prefix", params[0].StaticPrefix, fallbackPrefix)
		}

		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			t.Fatalf("getSession(%s): %v", sid, gerr)
		}
		ms.mu.Lock()
		gotACP, gotCfg := ms.acpSessionID, ms.cfg
		ms.mu.Unlock()
		if gotACP != gotSID {
			t.Fatalf("session acpSessionID = %q, want %q", gotACP, gotSID)
		}
		if gotCfg.ModelID != "m-fb1" {
			t.Fatalf("session cfg.ModelID = %q, want m-fb1", gotCfg.ModelID)
		}
		if gotCfg.StaticPrefix != fallbackPrefix || strings.Contains(gotCfg.StaticPrefix, primaryPrefix) {
			t.Fatalf("session cfg.StaticPrefix = %q, want %q without the primary prefix", gotCfg.StaticPrefix, fallbackPrefix)
		}
	})

	t.Run("S2_Runtime429AfterToolCallsDoesNotReplayTurnOnFallback", func(t *testing.T) {
		ctx := context.Background()
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 18, 10, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)
		sid := "s-w6-no-fallback-replay"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		var spawnedMu sync.Mutex
		var spawnedModels []string
		var primaryPrompts atomic.Int32
		var fallbackPrompts atomic.Int32

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithQuotaGuard(&fakeQuotaGuard{}),
			WithDriverFactory("stub_w6_noreplay", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
				spawnedMu.Lock()
				spawnedModels = append(spawnedModels, cfg.ModelID)
				spawnedMu.Unlock()
				model := cfg.ModelID
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						if model != "m-primary" {
							fallbackPrompts.Add(1)
							return SessionPromptResult{StopReason: "end_turn", Text: "replayed on fallback"}, nil
						}
						primaryPrompts.Add(1)
						// Tool calls already executed before the runtime 429 arrived: replaying
						// this turn on a fallback candidate would re-run those side effects.
						return SessionPromptResult{StopReason: "end_turn", Text: "already applied edits", ToolCalls: 3},
							&RPCError{Code: -32603, Message: "HTTP 429 resource_exhausted"}
					},
				}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-p",
			EngineSpec:   config.EngineSpec{Kind: "stub_w6_noreplay"},
			ModelID:      "m-primary",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
			Fallbacks: []FallbackCandidate{
				{EngineID: "eng-f1", EngineSpec: config.EngineSpec{Kind: "stub_w6_noreplay"}, ModelID: "m-fb1", Profile: defaultProfile()},
			},
		}); err != nil {
			t.Fatalf("RegisterSession: %v", err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the runtime 429 error")
		}
		if !isRuntimeQuotaOr429Err(err, "") {
			t.Fatalf("RunTurn err = %v, want a runtime 429/quota error", err)
		}
		spawnedMu.Lock()
		gotSpawned := append([]string(nil), spawnedModels...)
		spawnedMu.Unlock()
		if len(gotSpawned) != 1 || gotSpawned[0] != "m-primary" {
			t.Fatalf("spawned engines = %v, want [m-primary] (fallback engine must never be instantiated)", gotSpawned)
		}
		if got := fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0", got)
		}
		if got := primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1", got)
		}
		if res.ToolCalls != 3 || res.AssistantText != "already applied edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=3 AssistantText=already applied edits", res)
		}
	})

	t.Run("S3_RecordFallbackActivationKeepsMultibyteReasonUTF8Valid", func(t *testing.T) {
		ctx := context.Background()
		base, _, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 18, 20, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)
		bus := notify.NewEventBus(16)
		sub := bus.Subscribe(16)
		defer sub.Close()

		sid := "s-w6-utf8-reason"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithEventBus(bus),
		)
		defer mgr.Shutdown(ctx)

		// "失敗理由: " is 14 bytes and every "あ" is 3 bytes, so byte offset 240 lands inside a
		// multi-byte rune: a naive reason[:240] slice would emit a corrupted trailing rune.
		reason := "失敗理由: " + strings.Repeat("あ", 100)
		if len(reason) <= 240 {
			t.Fatalf("precondition: len(reason) = %d, want > 240", len(reason))
		}

		primaryCfg := SessionConfig{SessionID: sid, EngineID: "eng-p", ModelID: "m-primary", WorktreePath: worktree}
		fromCfg := primaryCfg
		toCfg := SessionConfig{SessionID: sid, EngineID: "eng-f1", ModelID: "m-fb1", Effort: "low"}
		mgr.recordFallbackActivation(ctx, primaryCfg, 7, fromCfg, toCfg, 1, reason)

		var summary string
		select {
		case ev := <-sub.C():
			summary = ev.Summary
		default:
			t.Fatalf("recordFallbackActivation published no EventBus event")
		}
		if !utf8.ValidString(summary) {
			t.Fatalf("fallback activation summary is not valid UTF-8: %q", summary)
		}
		if strings.ContainsRune(summary, utf8.RuneError) {
			t.Fatalf("fallback activation summary contains a U+FFFD replacement rune: %q", summary)
		}
		const wantTransition = "Model fallback #1: eng-p/m-primary -> eng-f1/m-fb1 (low)"
		if !strings.HasPrefix(summary, wantTransition) {
			t.Fatalf("fallback activation summary = %q, want prefix %q", summary, wantTransition)
		}
		if !strings.Contains(summary, "失敗理由: ああ") {
			t.Fatalf("fallback activation summary lost the Japanese reason prefix: %q", summary)
		}
		if strings.Contains(summary, reason) {
			t.Fatalf("fallback activation summary kept the untruncated %d-byte reason", len(reason))
		}
		reasonStart := strings.Index(summary, "失敗理由: ")
		reasonEnd := strings.LastIndex(summary, ")")
		if reasonStart < 0 || reasonEnd <= reasonStart {
			t.Fatalf("cannot delimit the reason inside summary: %q", summary)
		}
		truncated := summary[reasonStart:reasonEnd]
		if len(truncated) > 240 || len(truncated) < 237 {
			t.Fatalf("truncated reason = %d bytes, want 237..240", len(truncated))
		}
		if !utf8.ValidString(truncated) || strings.ContainsRune(truncated, utf8.RuneError) {
			t.Fatalf("truncated reason is not valid UTF-8: %q", truncated)
		}

		var dbSummary string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT summary_text FROM events WHERE session_id = ? AND kind = 'state_delta' ORDER BY seq DESC LIMIT 1;`, sid,
		).Scan(&dbSummary); err != nil {
			t.Fatalf("query fallback activation event row: %v", err)
		}
		if dbSummary != summary {
			t.Fatalf("db summary_text != bus summary: db=%q bus=%q", dbSummary, summary)
		}
		if !utf8.ValidString(dbSummary) {
			t.Fatalf("persisted summary_text is not valid UTF-8: %q", dbSummary)
		}
	})
}

// recordingQuota429Guard wraps fakeQuotaGuard and records Record429 bucket calls so the
// runtime-429 cleanup path can be asserted.
type recordingQuota429Guard struct {
	fakeQuotaGuard
	mu      sync.Mutex
	buckets []string
}

func (g *recordingQuota429Guard) Record429(bucket string) {
	g.mu.Lock()
	g.buckets = append(g.buckets, bucket)
	g.mu.Unlock()
}

func (g *recordingQuota429Guard) recorded429() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.buckets...)
}

type p1NoReplayHarness struct {
	mgr             *WorkerManager
	quota           *recordingQuota429Guard
	sid             string
	primaryDriver   *quotaWaitStubDriver
	primaryPrompts  *atomic.Int32
	fallbackPrompts *atomic.Int32
	fallbackSpawns  *atomic.Int32
}

// newP1NoReplayHarness wires a primary implementer session with one fallback candidate.
// The fallback candidate counts both spawns and prompts so a test can prove the turn was
// never replayed on it.
func newP1NoReplayHarness(t *testing.T, promptFn func(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error)) *p1NoReplayHarness {
	t.Helper()
	return newNoReplayHarness(t, &recordingQuota429Guard{}, promptFn)
}

// newNoReplayHarness is newP1NoReplayHarness with an injectable quota guard. Passing a nil
// guard models the "runtime 429 with no quota guard attached" path.
func newNoReplayHarness(t *testing.T, qg quota.Guard, promptFn func(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error)) *p1NoReplayHarness {
	t.Helper()
	base, runtimeDir, worktree := newIsolatedEnv(t)
	fc := config.NewFakeClock(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	store, bs := openACPStore(t, base, fc)
	sid := "s-p1-noreplay"
	seedSessionRow(t, store, sid, worktree, fc.Now().Unix())

	h := &p1NoReplayHarness{
		sid:             sid,
		primaryPrompts:  &atomic.Int32{},
		fallbackPrompts: &atomic.Int32{},
		fallbackSpawns:  &atomic.Int32{},
	}
	if rq, ok := qg.(*recordingQuota429Guard); ok {
		h.quota = rq
	}
	mgrOpts := []ManagerOption{
		WithStore(store),
		WithBlobStore(bs),
		WithClock(fc),
		WithDriverFactory("stub_p1_noreplay", func(_ context.Context, cfg SessionConfig, _ DriverLimits) (EngineDriver, error) {
			if cfg.ModelID != "m-primary" {
				h.fallbackSpawns.Add(1)
				return &quotaWaitStubDriver{
					promptFn: func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
						h.fallbackPrompts.Add(1)
						return SessionPromptResult{StopReason: "end_turn", Text: "replayed on fallback"}, nil
					},
				}, nil
			}
			d := &quotaWaitStubDriver{
				promptFn: func(pctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
					h.primaryPrompts.Add(1)
					return promptFn(pctx, providerSID, blocks)
				},
			}
			h.primaryDriver = d
			return d, nil
		}),
	}
	if qg != nil {
		mgrOpts = append(mgrOpts, WithQuotaGuard(qg))
	}
	mgr := NewWorkerManager(mgrOpts...)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-p1-primary",
		EngineSpec:   config.EngineSpec{Kind: "stub_p1_noreplay"},
		ModelID:      "m-primary",
		RoleID:       config.RoleImplementer,
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		RuntimeDir:   runtimeDir,
		Fallbacks: []FallbackCandidate{
			{EngineID: "eng-p1-fallback", EngineSpec: config.EngineSpec{Kind: "stub_p1_noreplay"}, ModelID: "m-fb1", Profile: defaultProfile()},
		},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	h.mgr = mgr
	return h
}

// TestP1NoFallbackReplayAfterSideEffectingToolCalls pins the two Final Review P1 fixes:
// P1-A — any mid-turn error after side-effecting tool calls must never advance to a
// fallback candidate and replay the prompt; P1-B — a runtime 429 in that same situation
// must still run the full cleanup (steer discard, poisoned-driver close, Record429)
// before surfacing the error.
func TestP1NoFallbackReplayAfterSideEffectingToolCalls(t *testing.T) {
	t.Run("A_non429ErrorAfterToolCallsDoesNotAdvanceToFallback", func(t *testing.T) {
		h := newP1NoReplayHarness(t, func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
			// Side-effecting tool calls already ran before the upstream 502 arrived.
			return SessionPromptResult{StopReason: "end_turn", Text: "applied two edits", ToolCalls: 2},
				errors.New("HTTP 502 upstream bad gateway")
		})

		res, err := h.mgr.RunTurn(context.Background(), TurnRequest{SessionID: h.sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the mid-turn 502 error")
		}
		if !strings.Contains(err.Error(), "502") {
			t.Fatalf("RunTurn err = %v, want the upstream 502 error", err)
		}
		if got := h.primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1", got)
		}
		if got := h.fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0 (turn must never be replayed after side-effecting tool calls)", got)
		}
		if got := h.fallbackSpawns.Load(); got != 0 {
			t.Fatalf("fallback driver spawns = %d, want 0", got)
		}
		if got := h.quota.recorded429(); len(got) != 0 {
			t.Fatalf("Record429 buckets = %v, want none for a non-quota error", got)
		}
		if res.ToolCalls != 2 || res.AssistantText != "applied two edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=2 AssistantText=applied two edits", res)
		}
	})

	t.Run("B_runtime429AfterToolCallsRunsCleanupAndSkipsFallback", func(t *testing.T) {
		h := newP1NoReplayHarness(t, func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
			// Side-effecting tool calls already ran before the runtime 429 arrived.
			return SessionPromptResult{StopReason: "end_turn", Text: "applied two edits", ToolCalls: 2},
				&RPCError{Code: -32603, Message: "HTTP 429 resource_exhausted"}
		})

		res, err := h.mgr.RunTurn(context.Background(), TurnRequest{SessionID: h.sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the runtime 429 error")
		}
		if !isRuntimeQuotaOr429Err(err, "") {
			t.Fatalf("RunTurn err = %v, want a runtime 429/quota error", err)
		}

		// Cleanup must still run even though the fallback is skipped: cooldown bookkeeping...
		got429 := h.quota.recorded429()
		if len(got429) != 1 || got429[0] != "cloud" {
			t.Fatalf("Record429 buckets = %v, want [cloud]", got429)
		}
		// ...and the poisoned driver must be closed and detached from the session.
		if h.primaryDriver == nil {
			t.Fatalf("primary driver was never constructed")
		}
		if !h.primaryDriver.closed.Load() {
			t.Fatalf("poisoned primary driver was not closed")
		}
		ms, gerr := h.mgr.getSession(h.sid)
		if gerr != nil {
			t.Fatalf("getSession(%s): %v", h.sid, gerr)
		}
		ms.mu.Lock()
		gotDriver := ms.driver
		ms.mu.Unlock()
		if gotDriver != nil {
			t.Fatalf("session driver = %v, want nil (poisoned driver must be detached)", gotDriver)
		}

		if got := h.primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1", got)
		}
		if got := h.fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0 (turn must never be replayed after side-effecting tool calls)", got)
		}
		if got := h.fallbackSpawns.Load(); got != 0 {
			t.Fatalf("fallback driver spawns = %d, want 0", got)
		}
		if res.ToolCalls != 2 || res.AssistantText != "applied two edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=2 AssistantText=applied two edits", res)
		}
	})
}

// runPartialToolCallACPHelperProcess is the subprocess half of the partial-output
// regression test. It completes the ACP handshake, then answers session/prompt by streaming
// tool_call / text-delta session/update notifications and ONLY THEN failing the turn with a
// JSON-RPC -32603 error, so Worker.SessionPrompt can prove it still surfaces the partial
// ToolCalls and assistant Text produced before the failure.
func runPartialToolCallACPHelperProcess() int {
	const sessionID = "partial-toolcall-sess-1"

	writeFrame := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		_, err = os.Stdout.Write(b)
		return err
	}
	replyResult := func(id json.RawMessage, result any) error {
		resBytes, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Result: resBytes})
	}
	replyError := func(id json.RawMessage, code int, message string) error {
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, ID: id, Error: &RPCError{Code: code, Message: message}})
	}
	sendUpdate := func(rawParams string) error {
		return writeFrame(WireMessage{JSONRPC: JSONRPCVersion, Method: "session/update", Params: json.RawMessage(rawParams)})
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var msg WireMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return 2
		}
		if msg.Method == "" {
			continue
		}
		switch msg.Method {
		case "initialize":
			if err := replyResult(msg.ID, map[string]any{"protocolVersion": ProtocolVersion, "agentCapabilities": map[string]any{}}); err != nil {
				return 3
			}
		case "session/new":
			if err := replyResult(msg.ID, map[string]any{
				"sessionId": sessionID,
				"models": map[string]any{
					"currentModelId": "partial-model",
					"availableModels": []map[string]string{
						{"modelId": "partial-model", "name": "Partial Model"},
					},
				},
				"modes": map[string]any{
					"currentModeId":  "default",
					"availableModes": []map[string]string{{"id": "default", "name": "Default"}},
				},
			}); err != nil {
				return 4
			}
		case "session/set_model", "session/set_mode", "session/set_config_option":
			if err := replyResult(msg.ID, map[string]any{}); err != nil {
				return 5
			}
		case "session/cancel":
			// Notification only; no response.
		case "session/prompt":
			var pp SessionPromptParams
			if err := json.Unmarshal(msg.Params, &pp); err != nil {
				return 6
			}
			sid := pp.SessionID
			if sid == "" {
				sid = sessionID
			}
			updates := []string{
				fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"tool_call","toolCallId":"tc-partial-1","name":"ace_shell","title":"Run command","kind":"execute","status":"in_progress"}}`, sid),
				fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-partial-1","status":"completed"}}`, sid),
				fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"tool_call","toolCallId":"tc-partial-2","name":"ace_edit","title":"Edit file","kind":"edit","status":"in_progress"}}`, sid),
				fmt.Sprintf(`{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial assistant text before the upstream error"}}}`, sid),
			}
			for _, u := range updates {
				if err := sendUpdate(u); err != nil {
					return 7
				}
			}
			// Fail the turn only AFTER the side-effecting notifications were streamed.
			if err := replyError(msg.ID, -32603, "upstream internal error after partial output"); err != nil {
				return 8
			}
		}
	}
	return 0
}

// TestP1NoSameCandidateRetryAfterSideEffectingToolCalls extends the universal no-replay
// guard coverage to the remaining mid-turn error shapes that used to trigger a same-candidate
// replay on a fresh session: a worker crash, a JSON-RPC -32603 internal error, and a runtime
// 429 that arrives while no quota guard is attached.
func TestP1NoSameCandidateRetryAfterSideEffectingToolCalls(t *testing.T) {
	t.Run("A_workerCrashedAfterToolCallsDoesNotRetryOrFallback", func(t *testing.T) {
		h := newP1NoReplayHarness(t, func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
			// Side-effecting tool calls already ran before the worker died.
			return SessionPromptResult{StopReason: "end_turn", Text: "applied two edits", ToolCalls: 2},
				fmt.Errorf("%w: EOF while reading session/prompt response", ErrWorkerCrashed)
		})

		res, err := h.mgr.RunTurn(context.Background(), TurnRequest{SessionID: h.sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the worker crash error")
		}
		if !errors.Is(err, ErrWorkerCrashed) {
			t.Fatalf("RunTurn err = %v, want ErrWorkerCrashed", err)
		}
		if got := h.primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1 (a crashed candidate must not be re-prompted after side-effecting tool calls)", got)
		}
		if got := h.fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0 (turn must never be replayed on a fallback after side-effecting tool calls)", got)
		}
		if got := h.fallbackSpawns.Load(); got != 0 {
			t.Fatalf("fallback driver spawns = %d, want 0", got)
		}
		if res.ToolCalls != 2 || res.AssistantText != "applied two edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=2 AssistantText=applied two edits", res)
		}
	})

	t.Run("B_rpc32603AfterToolCallsDoesNotRetryOrFallback", func(t *testing.T) {
		h := newP1NoReplayHarness(t, func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
			return SessionPromptResult{StopReason: "end_turn", Text: "applied two edits", ToolCalls: 2},
				&RPCError{Code: -32603, Message: "upstream internal error"}
		})

		res, err := h.mgr.RunTurn(context.Background(), TurnRequest{SessionID: h.sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the -32603 RPC error")
		}
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32603 {
			t.Fatalf("RunTurn err = %v, want *RPCError with code -32603", err)
		}
		if got := h.primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1 (a retryable -32603 must not re-prompt after side-effecting tool calls)", got)
		}
		if got := h.fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0 (turn must never be replayed on a fallback after side-effecting tool calls)", got)
		}
		if got := h.fallbackSpawns.Load(); got != 0 {
			t.Fatalf("fallback driver spawns = %d, want 0", got)
		}
		if got := h.quota.recorded429(); len(got) != 0 {
			t.Fatalf("Record429 buckets = %v, want none for a non-quota error", got)
		}
		if res.ToolCalls != 2 || res.AssistantText != "applied two edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=2 AssistantText=applied two edits", res)
		}
	})

	t.Run("C_runtime429WithoutQuotaGuardAfterToolCallsDoesNotRetryOrFallback", func(t *testing.T) {
		// No quota guard attached: the runtime-429 branch is skipped entirely, so the turn
		// falls through to the generic retryable-error path where the no-replay latch must
		// still block both a same-candidate retry and a fallback replay.
		h := newNoReplayHarness(t, nil, func(_ context.Context, _ string, _ []PromptContentBlock) (SessionPromptResult, error) {
			return SessionPromptResult{StopReason: "end_turn", Text: "applied two edits", ToolCalls: 2},
				&RPCError{Code: -32603, Message: "HTTP 429 resource_exhausted"}
		})

		res, err := h.mgr.RunTurn(context.Background(), TurnRequest{SessionID: h.sid, TurnSeq: 1, UserPrompt: "apply the edits"})
		if err == nil {
			t.Fatalf("RunTurn err = nil, want the runtime 429 error")
		}
		if !isRuntimeQuotaOr429Err(err, "") {
			t.Fatalf("RunTurn err = %v, want a runtime 429/quota error", err)
		}
		if got := h.primaryPrompts.Load(); got != 1 {
			t.Fatalf("primary prompt calls = %d, want 1 (a runtime 429 without a quota guard must not re-prompt after side-effecting tool calls)", got)
		}
		if got := h.fallbackPrompts.Load(); got != 0 {
			t.Fatalf("fallback prompt calls = %d, want 0 (turn must never be replayed on a fallback after side-effecting tool calls)", got)
		}
		if got := h.fallbackSpawns.Load(); got != 0 {
			t.Fatalf("fallback driver spawns = %d, want 0", got)
		}
		if res.ToolCalls != 2 || res.AssistantText != "applied two edits" {
			t.Fatalf("TurnResult = %+v, want partial telemetry ToolCalls=2 AssistantText=applied two edits", res)
		}
	})
}

// TestWorkerSessionPromptPreservesPartialOutputOnRPCError drives the real subprocess helper
// that streams tool_call + assistant-text notifications and then fails session/prompt with
// JSON-RPC -32603. Worker.SessionPrompt must return the error AND still report the partial
// ToolCalls/Text accumulated from the stream.
// TestS1OpenAIHTTPDefaultTransportResponseHeaderTimeout verifies the default
// openai_http transport bounds the response-header wait so a silent proxy/provider hang
// fails fast and is retried instead of burning the whole turn timeout.
func TestS1OpenAIHTTPDefaultTransportResponseHeaderTimeout(t *testing.T) {
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC))
	mgr := NewWorkerManager(WithClock(fc))
	defer mgr.Shutdown(ctx)

	spec := config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: "https://example.invalid/v1"}
	client, lim := mgr.getOpenAIHTTPResources("openai-hdr-timeout", spec, fc)
	if client == nil || lim == nil {
		t.Fatalf("getOpenAIHTTPResources = (%v, %v), want non-nil client and limiter", client, lim)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("default transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.ResponseHeaderTimeout != 180*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %s, want 180s (ActivityTimeoutS=0 clamps to the 180s floor)", tr.ResponseHeaderTimeout)
	}

	// A second call for the same engine must reuse the cached client (same transport).
	client2, lim2 := mgr.getOpenAIHTTPResources("openai-hdr-timeout", spec, fc)
	if client2 != client || lim2 != lim {
		t.Fatalf("getOpenAIHTTPResources did not reuse cached resources for the same engine")
	}
}

// TestOpenAIResponseHeaderTimeoutMatrix pins openAIResponseHeaderTimeout clamping to
// [180s, 300s]: non-positive and small activity timeouts hit the 180s floor, mid-range values
// track the configured activity timeout, and large values clamp to the 300s ceiling.
func TestOpenAIResponseHeaderTimeoutMatrix(t *testing.T) {
	cases := []struct {
		name            string
		activityTimeout int
		want            time.Duration
	}{
		{name: "negative", activityTimeout: -5, want: 180 * time.Second},
		{name: "zero", activityTimeout: 0, want: 180 * time.Second},
		{name: "small_60", activityTimeout: 60, want: 180 * time.Second},
		{name: "small_120", activityTimeout: 120, want: 180 * time.Second},
		{name: "boundary_179", activityTimeout: 179, want: 180 * time.Second},
		{name: "boundary_180", activityTimeout: 180, want: 180 * time.Second},
		{name: "mid_240", activityTimeout: 240, want: 240 * time.Second},
		{name: "boundary_300", activityTimeout: 300, want: 300 * time.Second},
		{name: "boundary_301", activityTimeout: 301, want: 300 * time.Second},
		{name: "large_900", activityTimeout: 900, want: 300 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := config.EngineSpec{Kind: OpenAIHTTPDriverKind, ActivityTimeoutS: tc.activityTimeout}
			if got := openAIResponseHeaderTimeout(spec); got != tc.want {
				t.Fatalf("openAIResponseHeaderTimeout(ActivityTimeoutS=%d) = %s, want %s", tc.activityTimeout, got, tc.want)
			}
			ctx := context.Background()
			fc := config.NewFakeClock(time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC))
			mgr := NewWorkerManager(WithClock(fc))
			defer mgr.Shutdown(ctx)
			wired := spec
			wired.Endpoint = "https://example.invalid/v1"
			client, lim := mgr.getOpenAIHTTPResources("openai-hdr-"+tc.name, wired, fc)
			if client == nil || lim == nil {
				t.Fatalf("getOpenAIHTTPResources = (%v, %v), want non-nil client and limiter", client, lim)
			}
			tr, ok := client.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("default transport type = %T, want *http.Transport", client.Transport)
			}
			if tr.ResponseHeaderTimeout != tc.want {
				t.Fatalf("transport ResponseHeaderTimeout(ActivityTimeoutS=%d) = %s, want %s", tc.activityTimeout, tr.ResponseHeaderTimeout, tc.want)
			}
		})
	}
}

// TestS2IsRetryableOpenAIStatusMatrix pins the retryable HTTP status set to the
// openai-go / anthropic-sdk-go policy: transient statuses retry, client errors do not.
func TestS2IsRetryableOpenAIStatusMatrix(t *testing.T) {
	for _, code := range []int{408, 409, 429, 500, 502, 503, 504, 529} {
		if !isRetryableOpenAIStatus(code) {
			t.Errorf("isRetryableOpenAIStatus(%d) = false, want true", code)
		}
	}
	for _, code := range []int{400, 401, 403, 404} {
		if isRetryableOpenAIStatus(code) {
			t.Errorf("isRetryableOpenAIStatus(%d) = true, want false", code)
		}
	}
}

// TestS5ApplyOpenAIRetryJitterBounds verifies the bounded 0.75..1.0 multiplicative jitter
// stays inside [base*3/4, base] for positive delays and never touches non-positive input.
func TestS5ApplyOpenAIRetryJitterBounds(t *testing.T) {
	if got := applyOpenAIRetryJitter(0); got != 0 {
		t.Fatalf("applyOpenAIRetryJitter(0) = %s, want 0", got)
	}
	if neg := -5 * time.Second; applyOpenAIRetryJitter(neg) != neg {
		t.Fatalf("applyOpenAIRetryJitter(%s) = %s, want unchanged", neg, applyOpenAIRetryJitter(neg))
	}
	for _, base := range []time.Duration{4 * time.Millisecond, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		low := base * 3 / 4
		for i := 0; i < 2000; i++ {
			got := applyOpenAIRetryJitter(base)
			if got < low || got > base {
				t.Fatalf("applyOpenAIRetryJitter(%s) = %s, want within [%s, %s]", base, got, low, base)
			}
		}
	}
}

// TestS6EphemeralWrapUpSteerHooksOmitForceContinue verifies that steers enqueued with
// SteerOptions{NoContinueOnStop: true} (the ephemeral wrap-up path) are still injected into
// an active worker but never emit terminationBehavior=force_continue and are discarded by
// the Stop hook instead of reopening a finished turn, while normal user steers keep
// forcing continuation.
func TestS6EphemeralWrapUpSteerHooksOmitForceContinue(t *testing.T) {
	ctx := context.Background()
	_, runtimeDir, _ := newIsolatedEnv(t)
	t.Setenv("ACE_LAB_IPC_SOCK", "")
	steerDir := filepath.Join(runtimeDir, "steer")
	const acpSID = "acp-s6-ephemeral"
	stdin := `{"conversationId":"` + acpSID + `"}`

	// 1. Ephemeral steer: PostInvocation hook injects the message with no terminationBehavior.
	if err := EnqueueSteerWithOptions(ctx, steerDir, acpSID, "wrap up now", SteerOptions{NoContinueOnStop: true}); err != nil {
		t.Fatalf("EnqueueSteerWithOptions(ephemeral post): %v", err)
	}
	var postOut bytes.Buffer
	if err := RunPostInvocationHook(ctx, strings.NewReader(stdin), &postOut, steerDir); err != nil {
		t.Fatalf("RunPostInvocationHook(ephemeral): %v", err)
	}
	wantPost := `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: wrap up now"}}]}` + "\n"
	if postOut.String() != wantPost {
		t.Fatalf("RunPostInvocationHook(ephemeral) = %q, want %q", postOut.String(), wantPost)
	}
	if strings.Contains(postOut.String(), "force_continue") {
		t.Fatalf("ephemeral wrap-up steer must not force_continue, got: %s", postOut.String())
	}

	// 2. Ephemeral steer: Stop hook discards it and emits "{}" (never "continue").
	if err := EnqueueSteerWithOptions(ctx, steerDir, acpSID, "wrap up again", SteerOptions{NoContinueOnStop: true}); err != nil {
		t.Fatalf("EnqueueSteerWithOptions(ephemeral stop): %v", err)
	}
	var stopOut bytes.Buffer
	if err := RunStopHook(ctx, strings.NewReader(stdin), &stopOut, steerDir); err != nil {
		t.Fatalf("RunStopHook(ephemeral): %v", err)
	}
	if stopOut.String() != "{}\n" {
		t.Fatalf("RunStopHook(ephemeral) = %q, want %q", stopOut.String(), "{}\n")
	}
	if strings.Contains(stopOut.String(), "continue") {
		t.Fatalf("ephemeral wrap-up steer must not reopen the turn, got: %s", stopOut.String())
	}
	qPath, _ := steerPaths(steerDir, acpSID)
	if _, err := os.Stat(qPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ephemeral queue %s must be discarded and unlinked, stat err=%v", qPath, err)
	}

	// 3. Normal user steer: PostInvocation hook still emits force_continue.
	if err := EnqueueSteer(ctx, steerDir, acpSID, "normal steer"); err != nil {
		t.Fatalf("EnqueueSteer(normal post): %v", err)
	}
	var normalPost bytes.Buffer
	if err := RunPostInvocationHook(ctx, strings.NewReader(stdin), &normalPost, steerDir); err != nil {
		t.Fatalf("RunPostInvocationHook(normal): %v", err)
	}
	wantNormalPost := `{"injectSteps":[{"systemMessage":{"systemMessage":"[User mid-turn steer]: normal steer"}}],"terminationBehavior":"force_continue"}` + "\n"
	if normalPost.String() != wantNormalPost {
		t.Fatalf("RunPostInvocationHook(normal) = %q, want %q", normalPost.String(), wantNormalPost)
	}

	// 4. Normal user steer: Stop hook still emits decision=continue.
	if err := EnqueueSteer(ctx, steerDir, acpSID, "normal stop steer"); err != nil {
		t.Fatalf("EnqueueSteer(normal stop): %v", err)
	}
	var normalStop bytes.Buffer
	if err := RunStopHook(ctx, strings.NewReader(stdin), &normalStop, steerDir); err != nil {
		t.Fatalf("RunStopHook(normal): %v", err)
	}
	wantNormalStop := `{"decision":"continue","reason":"[User mid-turn steer]: normal stop steer"}` + "\n"
	if normalStop.String() != wantNormalStop {
		t.Fatalf("RunStopHook(normal) = %q, want %q", normalStop.String(), wantNormalStop)
	}
}

func TestWorkerSessionPromptPreservesPartialOutputOnRPCError(t *testing.T) {
	_, _, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	w, err := SpawnWorker(WorkerConfig{
		Command: os.Args[0],
		Cwd:     worktree,
		Env: []EnvPair{
			{Name: "ACE_PARTIAL_TOOLCALL_ACP_HELPER", Value: "1"},
		},
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	defer w.KillWorkerGroup()

	if _, ierr := w.Initialize(ctx); ierr != nil {
		t.Fatalf("Initialize: %v", ierr)
	}
	sid, serr := w.SessionNew(ctx, worktree, nil, "", false)
	if serr != nil {
		t.Fatalf("SessionNew: %v", serr)
	}

	res, perr := w.SessionPrompt(ctx, sid, []PromptContentBlock{{Type: "text", Text: "do the work"}})
	if perr == nil {
		t.Fatalf("SessionPrompt err = nil, want the JSON-RPC -32603 error")
	}
	var rpcErr *RPCError
	if !errors.As(perr, &rpcErr) || rpcErr.Code != -32603 {
		t.Fatalf("SessionPrompt err = %v, want *RPCError with code -32603", perr)
	}
	if res.ToolCalls < 1 {
		t.Fatalf("SessionPrompt ToolCalls = %d, want >= 1 (streamed tool_call updates must survive the RPC error)", res.ToolCalls)
	}
	if strings.TrimSpace(res.Text) == "" {
		t.Fatalf("SessionPrompt Text = %q, want the assistant text streamed before the error", res.Text)
	}
	if !strings.Contains(res.Text, "partial assistant text") {
		t.Fatalf("SessionPrompt Text = %q, want it to contain the streamed delta", res.Text)
	}
}

func TestReviewP1P2OpenAISteerEphemeralAndRefGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("ephemeral_steer_injected_into_next_tool_loop_step", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
		call1Ready := make(chan struct{})
		steerSent := make(chan struct{})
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
				close(call1Ready)
				select {
				case <-steerSent:
				case <-r.Context().Done():
					return
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "id": "call_eph_1", "type": "function", "function": map[string]any{"name": "ace_read", "arguments": `{"path":"a.go"}`}}},
					}, "finish_reason": "tool_calls"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "wrapped-up"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(
			WithClock(fc),
			WithOpenAIHTTPClient(srv.Client()),
			WithInProcessToolCaller(func(_ context.Context, _, _, _ string, _ json.RawMessage) (mcp.CallToolResult, error) {
				return mcp.CallToolResult{Content: []mcp.ContentBlock{{Type: "text", Text: "file-a"}}}, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		const sid = "s-review-ephemeral-tool"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-ephemeral-1",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsMidTurnSteer: true},
			ModelID:      "m-ephemeral-1",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		doneCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "inspect file"})
			doneCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-call1Ready:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for HTTP call 1")
		}

		delivered, serr := mgr.SteerActiveTurn(ctx, sid, 1, "wrap up after this read")
		if serr != nil || !delivered {
			close(steerSent)
			t.Fatalf("SteerActiveTurn = (%v, %v), want (true, nil)", delivered, serr)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			close(steerSent)
			t.Fatalf("getSession: %v", gerr)
		}
		ms.steerMu.Lock()
		leaked := append([]string(nil), ms.attemptSteers...)
		ms.steerMu.Unlock()
		if len(leaked) != 0 {
			close(steerSent)
			t.Fatalf("ms.attemptSteers after SteerActiveTurn = %v, want empty", leaked)
		}
		close(steerSent)

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for tool-loop turn completion")
		}
		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if out.res.StopReason != "end_turn" || out.res.AssistantText != "wrapped-up" || len(out.res.UnconsumedSteers) != 0 {
			t.Fatalf("TurnResult = (stop=%q text=%q unconsumed=%v), want (end_turn, wrapped-up, [])",
				out.res.StopReason, out.res.AssistantText, out.res.UnconsumedSteers)
		}

		reqMu.Lock()
		gotReqs := append([]capturedOpenAIReq(nil), reqs...)
		reqMu.Unlock()
		if len(gotReqs) != 2 {
			t.Fatalf("HTTP calls = %d, want 2", len(gotReqs))
		}
		lastMsg := mustUnmarshalJSONString(t, gotReqs[1].Messages[len(gotReqs[1].Messages)-1]["content"])
		if lastMsg != "[User mid-turn steer]: wrap up after this read" {
			t.Fatalf("req[1] last message = %q, want %q", lastMsg, "[User mid-turn steer]: wrap up after this read")
		}
	})

	t.Run("ephemeral_steer_on_finishing_step_no_phantom_followup_or_leak", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 5, 0, 0, time.UTC))
		call1Ready := make(chan struct{})
		steerSent := make(chan struct{})
		var reqCount atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeCapturedOpenAIReq(t, r)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if reqCount.Add(1) == 1 {
				close(call1Ready)
				select {
				case <-steerSent:
				case <-r.Context().Done():
					return
				}
				writeOpenAISSEChunk(t, w, flusher, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "final-answer"}, "finish_reason": "stop"}},
				})
				writeOpenAISSEDone(t, w, flusher)
				return
			}
			writeOpenAISSEChunk(t, w, flusher, map[string]any{
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "phantom-followup"}, "finish_reason": "stop"}},
			})
			writeOpenAISSEDone(t, w, flusher)
		}))
		defer srv.Close()

		mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
		defer mgr.Shutdown(ctx)

		const sid = "s-review-ephemeral-stop"
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "openai-ephemeral-2",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL, SupportsMidTurnSteer: true},
			ModelID:      "m-ephemeral-2",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}

		type turnOut struct {
			res TurnResult
			err error
		}
		doneCh := make(chan turnOut, 1)
		go func() {
			r, e := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 1, UserPrompt: "conclude now"})
			doneCh <- turnOut{res: r, err: e}
		}()

		waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
		defer cancelWait()
		select {
		case <-call1Ready:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for HTTP call 1")
		}

		delivered, serr := mgr.SteerActiveTurn(ctx, sid, 1, "ephemeral wrap-up nudge")
		if serr != nil || !delivered {
			close(steerSent)
			t.Fatalf("SteerActiveTurn = (%v, %v), want (true, nil)", delivered, serr)
		}
		ms, gerr := mgr.getSession(sid)
		if gerr != nil {
			close(steerSent)
			t.Fatalf("getSession: %v", gerr)
		}
		ms.steerMu.Lock()
		leaked := append([]string(nil), ms.attemptSteers...)
		ms.steerMu.Unlock()
		if len(leaked) != 0 {
			close(steerSent)
			t.Fatalf("ms.attemptSteers after SteerActiveTurn = %v, want empty (0 retry leakage)", leaked)
		}
		close(steerSent)

		var out turnOut
		select {
		case out = <-doneCh:
		case <-waitCtx.Done():
			t.Fatal("timed out waiting for finishing turn completion")
		}
		if out.err != nil {
			t.Fatalf("RunTurn failed: %v", out.err)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("HTTP requests = %d, want 1 (ephemeral steer must not trigger phantom follow-up)", got)
		}
		if out.res.StopReason != "end_turn" || out.res.AssistantText != "final-answer" {
			t.Fatalf("TurnResult = (stop=%q text=%q), want (end_turn, final-answer)", out.res.StopReason, out.res.AssistantText)
		}
		if len(out.res.UnconsumedSteers) != 0 {
			t.Fatalf("UnconsumedSteers = %v, want empty (ephemeral steer must not drain)", out.res.UnconsumedSteers)
		}

		// Direct check: DrainPendingSteers drops NoContinueOnStop entries.
		ms.mu.Lock()
		drv, ok := ms.driver.(*openAIHTTPDriver)
		provSID := ms.acpSessionID
		ms.mu.Unlock()
		if !ok || drv == nil || provSID == "" {
			t.Fatalf("expected active openAIHTTPDriver with provider SID, got ok=%v sid=%q", ok, provSID)
		}
		drv.mu.Lock()
		drv.sessions[provSID].activeTurn = true
		drv.mu.Unlock()
		if okEph, err := drv.SteerEphemeral(ctx, provSID, "discard-me"); err != nil || !okEph {
			t.Fatalf("SteerEphemeral = (%v, %v), want (true, nil)", okEph, err)
		}
		if drained := drv.DrainPendingSteers(provSID); len(drained) != 0 {
			t.Fatalf("DrainPendingSteers(ephemeral-only) = %v, want empty", drained)
		}
		drv.mu.Lock()
		drv.sessions[provSID].activeTurn = false
		drv.mu.Unlock()
	})

	t.Run("populatePersistedACPRef_refuses_empty_engine_id", func(t *testing.T) {
		base, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 10, 0, 0, time.UTC))
		store, bs := openACPStore(t, base, fc)

		const sid = "s-review-empty-engine-id"
		seedSessionRow(t, store, sid, worktree, fc.Now().Unix())
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE sessions SET engine_id = '', acp_session_ref = 'orphan-acp-ref-1' WHERE id = ?;`, sid,
		); err != nil {
			t.Fatalf("seed empty engine_id row: %v", err)
		}

		drv := &loadFallbackDriver{}
		mgr := NewWorkerManager(
			WithStore(store),
			WithBlobStore(bs),
			WithClock(fc),
			WithDriverFactory("stub_load_empty_eng", func(context.Context, SessionConfig, DriverLimits) (EngineDriver, error) {
				return drv, nil
			}),
		)
		defer mgr.Shutdown(ctx)

		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-generic",
			EngineSpec:   config.EngineSpec{Kind: "stub_load_empty_eng", SupportsSessionLoad: true},
			ModelID:      "m-generic",
			RoleID:       config.RoleImplementer,
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sid, err)
		}

		res, err := mgr.RunTurn(ctx, TurnRequest{SessionID: sid, TurnSeq: 2, UserPrompt: "resume check"})
		if err != nil {
			t.Fatalf("RunTurn %s: %v", sid, err)
		}
		if len(drv.loadCalls) != 0 || drv.newCalls != 1 || res.ACPSessionID != "fresh-sid-1" {
			t.Fatalf("empty engine_id row must refuse LoadSession and call NewSession once; got sid=%q new=%d loads=%v",
				res.ACPSessionID, drv.newCalls, drv.loadCalls)
		}
	})

	t.Run("doStreamingStep_deadline_guard_short_circuit_attempt_zero", func(t *testing.T) {
		_, runtimeDir, worktree := newIsolatedEnv(t)
		fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 15, 0, 0, time.UTC))
		var attempts atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, err := w.Write([]byte("rate limited")); err != nil {
				t.Errorf("write 429 body: %v", err)
			}
		}))
		defer srv.Close()

		mgr := NewWorkerManager(WithClock(fc), WithOpenAIHTTPClient(srv.Client()))
		defer mgr.Shutdown(ctx)

		sessCfg := SessionConfig{
			SessionID:    "s-review-deadline-guard",
			EngineID:     "openai-deadline-guard",
			EngineSpec:   config.EngineSpec{Kind: OpenAIHTTPDriverKind, Endpoint: srv.URL},
			ModelID:      "m-deadline-guard",
			Profile:      defaultProfile(),
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}
		drv, err := mgr.newOpenAIHTTPDriver(ctx, sessCfg, DriverLimits{Clock: fc, ActivityTimeout: 30 * time.Second})
		if err != nil {
			t.Fatalf("newOpenAIHTTPDriver: %v", err)
		}
		defer drv.Close()

		providerSID, err := drv.NewSession(ctx, DriverSessionParams{
			SessionID:    sessCfg.SessionID,
			WorktreePath: worktree,
			ModelID:      "m-deadline-guard",
			Mode:         "act",
			Profile:      defaultProfile(),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		shortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, perr := drv.Prompt(shortCtx, providerSID, []PromptContentBlock{{Type: "text", Text: "trigger 429"}})
		if perr == nil {
			t.Fatal("Prompt err = nil, want HTTP 429 terminal error")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("HTTP attempts = %d, want 1 (attempt 0 short-circuit)", got)
		}
		if !strings.Contains(perr.Error(), "HTTP 429") || !strings.Contains(perr.Error(), "after 0 retries") {
			t.Fatalf("Prompt err = %q, want substring %q and %q", perr.Error(), "HTTP 429", "after 0 retries")
		}
		if strings.Contains(perr.Error(), "after 3 retries") {
			t.Fatalf("Prompt err = %q, must not report %q", perr.Error(), "after 3 retries")
		}
	})
}

// TestEvaluatePreToolUseDeniesNativeWebSearch pins the PreToolUse gate for the engine-native
// search_web tool. While a configured web_search backend is active (DenyNativeWebSearch=true)
// the native tool must be denied with a reason that points at the MCP web tools, and the MCP
// web tools themselves must stay callable so the redirect actually works.
func TestEvaluatePreToolUseDeniesNativeWebSearch(t *testing.T) {
	nativeReq := PreToolUseRequest{ToolName: "search_web"}

	denyPol := PreToolUsePolicy{DenyNativeWebSearch: true}
	dec := EvaluatePreToolUseRequestWithPolicy(nativeReq, denyPol)
	if dec.Decision != "deny" {
		t.Fatalf("search_web with DenyNativeWebSearch=true = %+v, want deny", dec)
	}
	if !strings.Contains(dec.Reason, "ace_web_search") || !strings.Contains(dec.Reason, "ace_web_fetch") {
		t.Fatalf("search_web deny reason = %q, want redirect mention of ace_web_search / ace_web_fetch", dec.Reason)
	}

	// Default policy (DenyNativeWebSearch=false) keeps the native tool available.
	allowPol := PreToolUsePolicy{}
	dec = EvaluatePreToolUseRequestWithPolicy(nativeReq, allowPol)
	if dec.Decision != "allow" {
		t.Fatalf("search_web with DenyNativeWebSearch=false = %+v, want allow", dec)
	}

	// The deny is scoped to search_web: sibling orchestration native tools stay allowed.
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "update_steps"}, denyPol); dec.Decision != "allow" {
		t.Fatalf("update_steps with DenyNativeWebSearch=true = %+v, want allow", dec)
	}

	// The redirect target must remain callable through the built-in ace MCP server.
	redirect := PreToolUseRequest{
		ToolName:  "call_mcp_tool",
		ToolInput: json.RawMessage(`{"ServerName":"ace","ToolName":"ace_web_search"}`),
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(redirect, denyPol); dec.Decision != "allow" {
		t.Fatalf("call_mcp_tool ace/ace_web_search with DenyNativeWebSearch=true = %+v, want allow", dec)
	}
	redirectFetch := PreToolUseRequest{
		ToolName:  "call_mcp_tool",
		ToolInput: json.RawMessage(`{"ServerName":"ace","ToolName":"ace_web_fetch"}`),
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(redirectFetch, denyPol); dec.Decision != "allow" {
		t.Fatalf("call_mcp_tool ace/ace_web_fetch with DenyNativeWebSearch=true = %+v, want allow", dec)
	}
}

// TestWorkerManagerWithDenyNativeWebSearchWiresPreToolUsePolicy verifies the daemon-level
// ManagerOption surfaces through PreToolUsePolicyLookup for every registered session, and
// that omitting the option keeps native search alive (the unconfigured default).
func TestWorkerManagerWithDenyNativeWebSearchWiresPreToolUsePolicy(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()
	fc := config.NewFakeClock(time.Date(2026, 12, 30, 12, 40, 0, 0, time.UTC))

	prof := defaultProfile()
	prof.EnginePassthrough.DisableNativeTools = false

	newMgr := func(opts ...ManagerOption) *WorkerManager {
		base := []ManagerOption{WithClock(fc)}
		mgr := NewWorkerManager(append(base, opts...)...)
		t.Cleanup(func() { mgr.Shutdown(ctx) })
		return mgr
	}
	register := func(t *testing.T, mgr *WorkerManager, sid string) PreToolUsePolicy {
		t.Helper()
		if err := mgr.RegisterSession(SessionConfig{
			SessionID:    sid,
			EngineID:     "eng-web-deny",
			EngineSpec:   config.EngineSpec{Kind: "web_deny_stub"},
			ModelID:      "mod-web-deny",
			Profile:      prof,
			WorktreePath: worktree,
			Mode:         "act",
			RuntimeDir:   runtimeDir,
		}); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
		pol, ok := mgr.PreToolUsePolicyLookup(sid)
		if !ok {
			t.Fatalf("PreToolUsePolicyLookup(%s) returned ok=false", sid)
		}
		return pol
	}

	t.Run("deny_enabled", func(t *testing.T) {
		mgr := newMgr(WithDenyNativeWebSearch(true))
		pol := register(t, mgr, "s-web-deny-on")
		if !pol.DenyNativeWebSearch {
			t.Fatalf("PreToolUsePolicyLookup DenyNativeWebSearch = false, want true")
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "search_web"}, pol); dec.Decision != "deny" {
			t.Fatalf("search_web = %+v, want deny", dec)
		}
	})

	t.Run("deny_disabled_by_default", func(t *testing.T) {
		mgr := newMgr()
		pol := register(t, mgr, "s-web-deny-off")
		if pol.DenyNativeWebSearch {
			t.Fatalf("PreToolUsePolicyLookup DenyNativeWebSearch = true, want false by default")
		}
		if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "search_web"}, pol); dec.Decision != "allow" {
			t.Fatalf("search_web = %+v, want allow", dec)
		}
	})
}

// TestIsParallelSafeOpenAIToolWebToolsBatchable pins that the optional MCP web tools join the
// parallel read-only batch group in openai_http, so sibling ace_web_search / ace_web_fetch
// calls from one model step run concurrently in both Act and strict read-only modes.
func TestIsParallelSafeOpenAIToolWebToolsBatchable(t *testing.T) {
	for _, name := range []string{"ace_web_search", "ace_web_fetch", "  ace_web_search  ", "  ace_web_fetch  "} {
		for _, strictReadOnly := range []bool{false, true} {
			if !isParallelSafeOpenAITool(name, strictReadOnly) {
				t.Fatalf("isParallelSafeOpenAITool(%q, %v) = false, want true", name, strictReadOnly)
			}
		}
	}
	// A mixed batch keeps the mutating barrier intact: web tools batch, ace_edit does not.
	if isParallelSafeOpenAITool("ace_edit", false) {
		t.Fatal("isParallelSafeOpenAITool(\"ace_edit\", false) = true, want false")
	}
}

// TestEngineStepSpillOutputRecoveryUnderDisableNativeTools pins the Swarm worker deadlock fix:
// under DisableNativeTools=true only read_file/view_file on engine step spill outputs
// (/.system_generated/steps/<digits>/output.txt) are allowed, still subject to the tool step
// budget, while every other path and native read tool stays denied with zero side effects.
func TestEngineStepSpillOutputRecoveryUnderDisableNativeTools(t *testing.T) {
	// Real on-disk layout: the helper now requires an existing regular file reachable
	// through a canonical spill path, so every case uses real temp files.
	base := t.TempDir()
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	brainDir := filepath.Join(base, "brain", "abc-123")
	spillPath := filepath.Join(brainDir, ".system_generated", "steps", "42", "output.txt")
	secondSpillPath := filepath.Join(base, "brain", "x", ".system_generated", "steps", "7", "output.txt")
	worktree := filepath.Join(base, "worktree")
	mustWriteRegular := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	mustWriteRegular(spillPath, "spill output")
	mustWriteRegular(secondSpillPath, "second spill output")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}

	// S1: helper accepts canonical absolute spill paths outside the worktree; whitespace
	// padding and non-existent files are rejected verbatim (no TrimSpace normalization).
	if !isEngineStepSpillOutputPath(spillPath, "") {
		t.Fatalf("isEngineStepSpillOutputPath(%q) = false, want true", spillPath)
	}
	if !isEngineStepSpillOutputPath(secondSpillPath, worktree) {
		t.Fatalf("isEngineStepSpillOutputPath(second spill) = false, want true")
	}
	for _, padded := range []string{
		"  " + spillPath + "  ", " " + spillPath, spillPath + " ",
		"\n" + spillPath, spillPath + "\n",
		"\r" + spillPath, spillPath + "\r",
		"\t" + spillPath, spillPath + "\t",
	} {
		if isEngineStepSpillOutputPath(padded, "") {
			t.Fatalf("isEngineStepSpillOutputPath(padded=%q) = true, want false", padded)
		}
	}
	missingTop := filepath.Join(base, "brain-missing-top", ".system_generated", "steps", "42", "output.txt")
	if isEngineStepSpillOutputPath(missingTop, "") {
		t.Fatalf("isEngineStepSpillOutputPath(non-existent %q) = true, want false", missingTop)
	}

	// S2: read_file and view_file allowlisted spill paths under DisableNativeTools=true.
	for _, tool := range []string{"read_file", "view_file"} {
		for _, key := range []string{"Path", "path", "file_path", "FilePath", "AbsolutePath", "absolute_path"} {
			args, err := json.Marshal(map[string]string{key: spillPath})
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			req := PreToolUseRequest{ToolName: tool, ToolInput: args}
			pol := PreToolUsePolicy{DisableNativeTools: true, Session: policy.SessionContext{WorktreePath: worktree}}
			if dec := EvaluatePreToolUseRequestWithPolicy(req, pol); dec.Decision != "allow" {
				t.Fatalf("%s {%s:spill} = %+v, want allow", tool, key, dec)
			}
		}
	}

	// S3: spill recovery still obeys the MaxToolSteps budget (allowWithBudget path).
	var budgetCalls []string
	budgetDeny := PreToolUsePolicy{
		DisableNativeTools: true,
		CheckToolStepBudget: func(name string) (bool, string) {
			budgetCalls = append(budgetCalls, name)
			return false, "max_tool_steps (3) reached"
		},
	}
	spillReq := PreToolUseRequest{
		ToolName:  "read_file",
		ToolInput: json.RawMessage(fmt.Sprintf(`{"Path":%q}`, spillPath)),
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(spillReq, budgetDeny); dec.Decision != "deny" || dec.Reason != "max_tool_steps (3) reached" {
		t.Fatalf("budget-denied spill read_file = %+v, want deny max_tool_steps (3) reached", dec)
	}
	if len(budgetCalls) != 1 || budgetCalls[0] != "read_file" {
		t.Fatalf("budget calls = %v, want [read_file]", budgetCalls)
	}

	// S4: spill recovery never fires skill-hit notification side effects.
	var hits []string
	skillPol := PreToolUsePolicy{
		DisableNativeTools: true,
		SkillsMountDir:     brainDir,
		OnSkillRead:        func(slug string) { hits = append(hits, slug) },
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(spillReq, skillPol); dec.Decision != "allow" {
		t.Fatalf("spill read_file with skills mount = %+v, want allow", dec)
	}
	if len(hits) != 0 {
		t.Fatalf("OnSkillRead hits for spill path = %v, want none", hits)
	}

	// S5-S8: traversal, malformed, relative, workspace, secret, empty and control-char paths deny.
	stepDir := filepath.Dir(spillPath)
	badPaths := map[string]string{
		"traversal_out":      stepDir + "/../../etc/passwd",
		"traversal_inner":    stepDir + "/../../steps/42/output.txt",
		"traversal_prefix":   brainDir + "/../../../etc/.system_generated/steps/42/output.txt",
		"unnormalized_multi": base + "/brain//abc-123/.system_generated/steps/42/output.txt",
		"non_numeric_step":   filepath.Join(brainDir, ".system_generated", "steps", "abc", "output.txt"),
		"negative_step":      filepath.Join(brainDir, ".system_generated", "steps", "-1", "output.txt"),
		"wrong_filename":     filepath.Join(brainDir, ".system_generated", "steps", "42", "secret.txt"),
		"filename_suffix":    spillPath + ".bak",
		"relative_path":      ".system_generated/steps/42/output.txt",
		"workspace_file":     filepath.Join(worktree, "main.go"),
		"secret_file":        "/etc/passwd",
		"empty_path":         "",
		"blank_path":         "   ",
		"nul_byte":           strings.Replace(spillPath, "abc-123", "abc\x00-123", 1),
		"control_char":       strings.Replace(spillPath, "abc-123", "abc\n-123", 1),
		"wrong_dir":          spillPath + "/extra",
	}
	var sideEffects int
	strictPol := PreToolUsePolicy{
		DisableNativeTools: true,
		OnSkillRead:        func(string) { sideEffects++ },
		CheckToolStepBudget: func(string) (bool, string) {
			sideEffects++
			return true, ""
		},
	}
	for label, bad := range badPaths {
		if isEngineStepSpillOutputPath(bad, worktree) {
			t.Fatalf("isEngineStepSpillOutputPath(%s=%q) = true, want false", label, bad)
		}
		for _, tool := range []string{"read_file", "view_file"} {
			for _, key := range []string{"Path", "file_path", "AbsolutePath"} {
				args, err := json.Marshal(map[string]string{key: bad})
				if err != nil {
					t.Fatalf("marshal args: %v", err)
				}
				req := PreToolUseRequest{ToolName: tool, ToolInput: args}
				if dec := EvaluatePreToolUseRequestWithPolicy(req, strictPol); dec.Decision != "deny" {
					t.Fatalf("%s {%s:%s} = %+v, want deny", tool, key, label, dec)
				}
			}
		}
	}

	// S5b: P1 #1715 multi-key bypass — a spill path must be the ONLY path-like key and
	// must be a string; extra path-like keys, non-string values, and zero path keys deny.
	multiKeyArgs := map[string]any{"Path": spillPath, "AbsolutePath": "/etc/passwd"}
	if _, ok := extractSingleStrictSpillPath(multiKeyArgs); ok {
		t.Fatalf("extractSingleStrictSpillPath(multi-key) = ok, want deny")
	}
	for _, argsJSON := range []string{
		fmt.Sprintf(`{"Path":%q,"AbsolutePath":"/etc/passwd"}`, spillPath),
		fmt.Sprintf(`{"Path":%q,"file_path":%q}`, spillPath, spillPath),
		fmt.Sprintf(`{"Path":%q,"Uri":"file:///etc/passwd"}`, spillPath),
		`{"Path":123}`,
		`{"Path":["` + spillPath + `"]}`,
		`{"Path":null}`,
		`{"Offset":0}`,
	} {
		for _, tool := range []string{"read_file", "view_file"} {
			req := PreToolUseRequest{ToolName: tool, ToolInput: json.RawMessage(argsJSON)}
			pol := PreToolUsePolicy{DisableNativeTools: true, Session: policy.SessionContext{WorktreePath: worktree}}
			if dec := EvaluatePreToolUseRequestWithPolicy(req, pol); dec.Decision != "deny" {
				t.Fatalf("%s with args %s = %+v, want deny", tool, argsJSON, dec)
			}
		}
	}

	// S5c: P1 #1716 on-disk hardening — symlinked spill paths, worktree spill paths, and
	// missing spill files all deny.
	secretFile := filepath.Join(base, "secret.txt")
	mustWriteRegular(secretFile, "top secret")
	directLinkDir := filepath.Join(base, "brain-link", ".system_generated", "steps", "42")
	if err := os.MkdirAll(directLinkDir, 0o755); err != nil {
		t.Fatalf("mkdir direct symlink dir: %v", err)
	}
	directLink := filepath.Join(directLinkDir, "output.txt")
	if err := os.Symlink(secretFile, directLink); err != nil {
		t.Fatalf("symlink direct file: %v", err)
	}
	// Ancestor directory symlink resolving to a non-spill canonical path.
	secretDir := filepath.Join(base, "secret-dir")
	mustWriteRegular(filepath.Join(secretDir, "output.txt"), "top secret")
	stepLinkParent := filepath.Join(base, "brain-link-anc", ".system_generated", "steps")
	if err := os.MkdirAll(stepLinkParent, 0o755); err != nil {
		t.Fatalf("mkdir ancestor symlink parent: %v", err)
	}
	if err := os.Symlink(secretDir, filepath.Join(stepLinkParent, "9")); err != nil {
		t.Fatalf("symlink ancestor dir: %v", err)
	}
	ancestorLink := filepath.Join(stepLinkParent, "9", "output.txt")
	// Ancestor directory symlink resolving into the session worktree.
	wtSpill := filepath.Join(worktree, ".system_generated", "steps", "42", "output.txt")
	mustWriteRegular(wtSpill, "worktree spill")
	wtLinkParent := filepath.Join(base, "brain-link-wt")
	if err := os.MkdirAll(wtLinkParent, 0o755); err != nil {
		t.Fatalf("mkdir wt symlink parent: %v", err)
	}
	if err := os.Symlink(worktree, filepath.Join(wtLinkParent, "wt")); err != nil {
		t.Fatalf("symlink ancestor to worktree: %v", err)
	}
	wtAncestorLink := filepath.Join(wtLinkParent, "wt", ".system_generated", "steps", "42", "output.txt")
	// Missing spill file whose parent directories exist (fail closed).
	missingSpill := filepath.Join(base, "brain-nofile", ".system_generated", "steps", "42", "output.txt")
	if err := os.MkdirAll(filepath.Dir(missingSpill), 0o755); err != nil {
		t.Fatalf("mkdir missing spill dir: %v", err)
	}
	hardenedBad := map[string]string{
		"direct_file_symlink":    directLink,
		"ancestor_dir_symlink":   ancestorLink,
		"ancestor_into_worktree": wtAncestorLink,
		"file_inside_worktree":   wtSpill,
		"missing_spill_file":     missingSpill,
	}
	for label, bad := range hardenedBad {
		if isEngineStepSpillOutputPath(bad, worktree) {
			t.Fatalf("isEngineStepSpillOutputPath(%s=%q, worktree) = true, want false", label, bad)
		}
		for _, tool := range []string{"read_file", "view_file"} {
			args, err := json.Marshal(map[string]string{"Path": bad})
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			req := PreToolUseRequest{ToolName: tool, ToolInput: args}
			pol := PreToolUsePolicy{DisableNativeTools: true, Session: policy.SessionContext{WorktreePath: worktree}}
			if dec := EvaluatePreToolUseRequestWithPolicy(req, pol); dec.Decision != "deny" {
				t.Fatalf("%s {%s} = %+v, want deny", tool, label, dec)
			}
		}
	}

	// S9: missing/invalid args and non-readlist native read tools still deny for spill paths.
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "read_file"}, strictPol); dec.Decision != "deny" {
		t.Fatalf("read_file without args = %+v, want deny", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "view_file", ToolInput: json.RawMessage(`{}`)}, strictPol); dec.Decision != "deny" {
		t.Fatalf("view_file with empty args = %+v, want deny", dec)
	}
	if dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{ToolName: "read_file", ToolInput: json.RawMessage(`not-json`)}, strictPol); dec.Decision != "deny" {
		t.Fatalf("read_file with invalid args JSON = %+v, want deny", dec)
	}
	spillArgs := json.RawMessage(fmt.Sprintf(`{"Path":%q,"path":%q}`, spillPath, spillPath))
	for _, tool := range []string{"list_dir", "grep_search", "view_file_outline", "find_by_name"} {
		req := PreToolUseRequest{ToolName: tool, ToolInput: spillArgs}
		if dec := EvaluatePreToolUseRequestWithPolicy(req, strictPol); dec.Decision != "deny" {
			t.Fatalf("%s with spill path = %+v, want deny", tool, dec)
		}
	}
	if sideEffects != 0 {
		t.Fatalf("denied native calls produced %d budget/skill side effects, want 0", sideEffects)
	}
}

// TestSetSessionModeSwarmGuidanceDeltasCompaction locks in that SetSessionMode emits
// single-line ask_plan/act <system-state-delta> entries carrying ace_swarm_start guidance
// (so the mode notice stays a single mode-toggle entry), that the act delta requires a
// read-only pre-plan swarm before kind="agent" Flow nodes and follow-up fix/add replies,
// and that those entries survive CompactTailSystemStateDeltas with the latest toggle
// preserved verbatim.
func TestSetSessionModeSwarmGuidanceDeltasCompaction(t *testing.T) {
	_, runtimeDir, worktree := newIsolatedEnv(t)
	ctx := context.Background()

	mgr := NewWorkerManager()
	defer mgr.Shutdown(ctx)

	sid := "s-mode-delta-guidance"
	if err := mgr.RegisterSession(SessionConfig{
		SessionID:    sid,
		EngineID:     "eng-md",
		EngineSpec:   config.EngineSpec{Kind: DefaultDriverKind},
		ModelID:      "mod-md",
		Profile:      defaultProfile(),
		WorktreePath: worktree,
		Mode:         "act",
		RuntimeDir:   runtimeDir,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	pendingDeltas := func() []string {
		t.Helper()
		ms, err := mgr.getSession(sid)
		if err != nil {
			t.Fatalf("getSession: %v", err)
		}
		ms.mu.Lock()
		defer ms.mu.Unlock()
		return append([]string(nil), ms.pendingDeltas...)
	}

	if err := mgr.SetSessionMode(sid, "ask_plan"); err != nil {
		t.Fatalf("SetSessionMode(ask_plan): %v", err)
	}
	if err := mgr.SetSessionMode(sid, "act"); err != nil {
		t.Fatalf("SetSessionMode(act): %v", err)
	}
	deltas := pendingDeltas()
	if len(deltas) != 2 {
		t.Fatalf("pendingDeltas = %d entries (%+v), want 2", len(deltas), deltas)
	}
	askDelta, actDelta := deltas[0], deltas[1]

	for _, tc := range []struct {
		name string
		text string
		want []string
	}{
		{
			name: "ask_plan",
			text: askDelta,
			want: []string{
				"Mode switched to ask_plan.",
				"ace_swarm_start",
				`preset="explore"`,
				`preset="plan"`,
				"lens-only by default",
				"invoke_subagent",
			},
		},
		{
			name: "act",
			text: actDelta,
			want: []string{
				"Mode switched to act.",
				"ace_swarm_start",
				`preset="plan"`,
				`preset="explore"`,
				"lens-only by default",
				`kind="agent"`,
				"ace_flow_create",
				"ace_flow_add_nodes",
				"ace_flow_wait",
				`preset="review"`,
				`preset="final_review"`,
			},
		},
	} {
		if strings.ContainsAny(tc.text, "\r\n") {
			t.Fatalf("%s delta must be a single line, got %q", tc.name, tc.text)
		}
		for _, sub := range tc.want {
			if !strings.Contains(tc.text, sub) {
				t.Fatalf("%s delta missing %q: %q", tc.name, sub, tc.text)
			}
		}
		if !isModeToggleStateDeltaEntry(tc.text) {
			t.Fatalf("%s delta %q is not recognized as a mode-toggle entry", tc.name, tc.text)
		}
		if got := parseStateDeltaEntries(tc.text); len(got) != 1 {
			t.Fatalf("%s delta parsed into %d entries (%+v), want 1", tc.name, len(got), got)
		}
	}
	if strings.Contains(actDelta, "ace_flow_wait.;") {
		t.Fatalf("act delta carries the double punctuation typo: %q", actDelta)
	}

	history := []HistoryTurn{
		{TurnSeq: 1, Content: "first turn\n\n" + FormatSystemStateDelta(actDelta)},
		{TurnSeq: 2, Content: "second turn\n\n" + FormatSystemStateDelta(askDelta)},
		{TurnSeq: 3, Content: "third turn\n\n" + FormatSystemStateDelta(actDelta)},
	}
	original := append([]HistoryTurn(nil), history...)

	compacted := CompactTailSystemStateDeltas(history, 0)
	if !reflect.DeepEqual(history, original) {
		t.Fatalf("CompactTailSystemStateDeltas mutated its input:\n got=%+v\nwant=%+v", history, original)
	}
	if compacted[0].Content != "first turn" || compacted[1].Content != "second turn" {
		t.Fatalf("superseded mode deltas not stripped cleanly: %q / %q", compacted[0].Content, compacted[1].Content)
	}
	if strings.Contains(compacted[0].Content, "Mode switched to") || strings.Contains(compacted[1].Content, "Mode switched to") {
		t.Fatalf("older superseded mode toggles survived compaction: %q / %q", compacted[0].Content, compacted[1].Content)
	}
	if !strings.Contains(compacted[2].Content, actDelta) {
		t.Fatalf("latest act delta was not preserved verbatim:\n got=%q\nwant substring=%q", compacted[2].Content, actDelta)
	}
	if strings.Contains(compacted[2].Content, askDelta) {
		t.Fatalf("stale ask_plan delta leaked into the latest turn: %q", compacted[2].Content)
	}
	if again := CompactTailSystemStateDeltas(compacted, 0); !reflect.DeepEqual(again, compacted) {
		t.Fatalf("second compaction pass changed history:\nfirst=%+v\nsecond=%+v", compacted, again)
	}
}

// TestPreToolUseInvokeSubagentStrictArgsAdversarial locks in the fail-closed Case E
// argument parsing: alias-key bypasses (S1), raw duplicate JSON keys (S2), non-string
// type values (S3), padded/control-character tokens (S4), duplicate/non-string
// workspace values (S5), define_subagent denial in act and ask_plan (S6),
// AllowedToolPrefixes attempts to re-open denied native tools (S7), and zero
// budget / skill-read side effects (S9) on every rejection.
func TestPreToolUseInvokeSubagentStrictArgsAdversarial(t *testing.T) {
	actPol := PreToolUsePolicy{Session: policy.SessionContext{Mode: "act"}}
	askPlanPol := PreToolUsePolicy{Session: policy.SessionContext{Mode: "ask_plan"}}
	subReq := func(raw string) PreToolUseRequest {
		return PreToolUseRequest{ToolName: "invoke_subagent", ToolInput: json.RawMessage(raw)}
	}
	// S9: every rejection must return before allowWithBudget, so it must neither consume
	// per-turn tool-step budget (CheckToolStepBudget) nor fire skill-read side effects
	// (OnSkillRead).
	withSideEffectCounters := func(base PreToolUsePolicy) (PreToolUsePolicy, *int, *int) {
		budgetCalls, skillReads := 0, 0
		base.CheckToolStepBudget = func(string) (bool, string) {
			budgetCalls++
			return true, ""
		}
		base.OnSkillRead = func(string) { skillReads++ }
		return base, &budgetCalls, &skillReads
	}

	// Positive controls: exactly one strict type-name key (any recognized alias form).
	for _, raw := range []string{
		`{"TypeName":"image-generator"}`,
		`{"typeName":"image-generator"}`,
		`{"type_name":"image-generator"}`,
		`{"type-name":"image-generator"}`,
		`{"TypeName":"image-generator","Workspace":"branch"}`,
		`{"TypeName":"image-generator","workspace_mode":"inherit"}`,
		`{"TypeName":"image-generator","workspacemode":"inherit"}`,
		`{"TypeName":"image-generator","note":123}`,
	} {
		t.Run("positive/"+raw, func(t *testing.T) {
			if dec := EvaluatePreToolUseRequestWithPolicy(subReq(raw), actPol); dec.Decision != "allow" {
				t.Fatalf("act invoke_subagent(%s) = %+v, want allow", raw, dec)
			}
		})
	}

	denyCases := []struct {
		name string
		raw  string
	}{
		// S1: multi-key alias bypass attempts.
		{"S1_TypeName_plus_type_name", `{"TypeName":"image-generator","type_name":"self"}`},
		{"S1_TypeName_plus_typeName", `{"TypeName":"image-generator","typeName":"self"}`},
		{"S1_TypeName_plus_typename", `{"TypeName":"image-generator","typename":"self"}`},
		{"S1_typename_plus_type_name", `{"typename":"image-generator","type_name":"self"}`},
		// S2: raw duplicate JSON keys (encoding/json would silently keep the last one).
		{"S2_raw_duplicate_TypeName", `{"TypeName":"image-generator","TypeName":"self"}`},
		{"S2_raw_duplicate_lower_and_upper", `{"typename":"image-generator","typename":"self"}`},
		// S3: non-string type value must fail closed instead of falling back to a second key.
		{"S3_non_string_TypeName", `{"TypeName":123,"typeName":"image-generator"}`},
		{"S3_bool_TypeName", `{"TypeName":true}`},
		{"S3_null_TypeName", `{"TypeName":null}`},
		{"S3_array_TypeName", `{"TypeName":["image-generator"]}`},
		{"S3_object_TypeName", `{"TypeName":{"name":"image-generator"}}`},
		// S4: padded whitespace and ASCII control characters.
		{"S4_leading_space", `{"TypeName":" image-generator"}`},
		{"S4_trailing_space", `{"TypeName":"image-generator "}`},
		{"S4_tab_padded", `{"TypeName":"\timage-generator\t"}`},
		{"S4_inner_nul", `{"TypeName":"image-generator\u0000"}`},
		{"S4_inner_del", `{"TypeName":"image-generator\u007f"}`},
		{"S4_newline", `{"TypeName":"image-generator\n"}`},
		// S5: duplicate or non-string workspace keys.
		{"S5_duplicate_workspace_alias", `{"TypeName":"image-generator","Workspace":"branch","workspace_mode":"inherit"}`},
		{"S5_duplicate_workspace_raw", `{"TypeName":"image-generator","Workspace":"branch","Workspace":"inherit"}`},
		{"S5_non_string_workspace", `{"TypeName":"image-generator","Workspace":true}`},
		{"S5_non_string_workspace_alias", `{"TypeName":"image-generator","workspacemode":7}`},
		{"S5_padded_workspace", `{"TypeName":"image-generator","Workspace":" branch"}`},
		{"S5_control_workspace", `{"TypeName":"image-generator","Workspace":"branch\u0001"}`},
		// Fail-closed basics retained.
		{"no_type_key", `{}`},
		{"non_object_args", `["image-generator"]`},
		{"other_type", `{"TypeName":"research"}`},
		{"self_type", `{"TypeName":"self"}`},
	}
	for _, tc := range denyCases {
		t.Run("deny/"+tc.name, func(t *testing.T) {
			pol, budgetCalls, skillReads := withSideEffectCounters(actPol)
			dec := EvaluatePreToolUseRequestWithPolicy(subReq(tc.raw), pol)
			if dec.Decision != "deny" {
				t.Fatalf("act invoke_subagent(%s) = %+v, want deny", tc.raw, dec)
			}
			if strings.TrimSpace(dec.Reason) == "" {
				t.Fatalf("act invoke_subagent(%s) deny must carry a reason", tc.raw)
			}
			if *budgetCalls != 0 || *skillReads != 0 {
				t.Fatalf("act invoke_subagent(%s) denial fired side effects: budgetCalls=%d skillReads=%d, want 0/0", tc.raw, *budgetCalls, *skillReads)
			}
			apPol, apBudgetCalls, apSkillReads := withSideEffectCounters(askPlanPol)
			adec := EvaluatePreToolUseRequestWithPolicy(subReq(tc.raw), apPol)
			if adec.Decision != "deny" {
				t.Fatalf("ask_plan invoke_subagent(%s) = %+v, want deny", tc.raw, adec)
			}
			if *apBudgetCalls != 0 || *apSkillReads != 0 {
				t.Fatalf("ask_plan invoke_subagent(%s) denial fired side effects: budgetCalls=%d skillReads=%d, want 0/0", tc.raw, *apBudgetCalls, *apSkillReads)
			}
		})
	}

	// S6: define_subagent is no longer an allowlisted orchestration tool, so a custom
	// subagent cannot shadow invoke_subagent's image-generator exception.
	for _, tc := range []struct {
		name string
		pol  PreToolUsePolicy
	}{
		{"act", actPol},
		{"ask_plan", askPlanPol},
	} {
		t.Run("S6_define_subagent_denied_"+tc.name, func(t *testing.T) {
			pol, budgetCalls, skillReads := withSideEffectCounters(tc.pol)
			dec := EvaluatePreToolUseRequestWithPolicy(PreToolUseRequest{Tool: "define_subagent"}, pol)
			if dec.Decision != "deny" {
				t.Fatalf("%s define_subagent = %+v, want deny", tc.name, dec)
			}
			if *budgetCalls != 0 || *skillReads != 0 {
				t.Fatalf("%s define_subagent denial fired side effects: budgetCalls=%d skillReads=%d, want 0/0", tc.name, *budgetCalls, *skillReads)
			}
		})
	}

	// S7: AllowedToolPrefixes must never re-open denied native tools, while a normal
	// plugin/custom MCP prefix keeps working. The allowlist carries a matching prefix for
	// every denied native tool under test so none of them passes vacuously: the prefix loop
	// only fires when `p != ""` (empty/whitespace prefixes are skipped) and
	// `len(name) > len(prefix)`, so the exact-length spellings ("swarm", "schedule", "bash")
	// are paired with the shorter proper prefixes ("swar", "sched", "bas") that actually
	// reach the loop's isNativeDeniedToolName guard.
	deniedNativeTools := []string{"invoke_subagent", "run_command", "define_subagent", "swarm", "schedule", "run_workflow", "bash", "write_file"}
	pfxList := []string{
		"extsrv_", "define_", "invoke_", "run_", "write_",
		"swarm", "schedule", "bash", "swar", "sched", "bas",
		"", "   ",
	}
	for _, tool := range deniedNativeTools {
		matched := false
		for _, pfx := range pfxList {
			p := strings.ToLower(strings.TrimSpace(pfx))
			if p != "" && strings.HasPrefix(tool, p) && len(tool) > len(p) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("prefix allowlist %v has no proper matching prefix for denied native tool %q; the S7 case would pass vacuously", pfxList, tool)
		}
	}
	pfxPol, pfxBudgetCalls, pfxSkillReads := withSideEffectCounters(PreToolUsePolicy{
		Session:             policy.SessionContext{Mode: "act"},
		AllowedToolPrefixes: pfxList,
	})
	for _, tool := range deniedNativeTools {
		t.Run("S7_prefix_no_bypass/"+tool, func(t *testing.T) {
			dec := EvaluatePreToolUseWithPolicy(tool, pfxPol)
			if dec.Decision != "deny" {
				t.Fatalf("prefix allowlist bypassed denial for %q: %+v", tool, dec)
			}
			if strings.TrimSpace(dec.Reason) == "" {
				t.Fatalf("prefix allowlist denial for %q must carry a reason", tool)
			}
			if *pfxBudgetCalls != 0 || *pfxSkillReads != 0 {
				t.Fatalf("prefix allowlist denial for %q fired side effects: budgetCalls=%d skillReads=%d, want 0/0", tool, *pfxBudgetCalls, *pfxSkillReads)
			}
		})
	}
	// Positive control: a genuinely non-native plugin/MCP prefix keeps allowing.
	pfxAllowPol, pfxAllowBudgetCalls, pfxAllowSkillReads := withSideEffectCounters(pfxPol)
	if dec := EvaluatePreToolUseWithPolicy("extsrv_ping", pfxAllowPol); dec.Decision != "allow" {
		t.Fatalf("extsrv_ping should stay allowed by prefix, got %+v", dec)
	}
	if *pfxAllowBudgetCalls == 0 || *pfxAllowSkillReads != 0 {
		t.Fatalf("extsrv_ping allow = (budgetCalls=%d, skillReads=%d), want budget consulted and 0 skill reads", *pfxAllowBudgetCalls, *pfxAllowSkillReads)
	}
	// An exact-name allowlist entry must not re-open denied native tools either.
	namePol := PreToolUsePolicy{
		Session:          policy.SessionContext{Mode: "act"},
		AllowedToolNames: map[string]bool{"invoke_subagent": true, "run_command": true, "swarm": true, "plugin_custom_tool": true},
	}
	for _, tool := range []string{"invoke_subagent", "run_command", "swarm"} {
		t.Run("S7_name_no_bypass/"+tool, func(t *testing.T) {
			pol, budgetCalls, skillReads := withSideEffectCounters(namePol)
			dec := EvaluatePreToolUseWithPolicy(tool, pol)
			if dec.Decision != "deny" {
				t.Fatalf("name allowlist bypassed denial for %q: %+v", tool, dec)
			}
			if *budgetCalls != 0 || *skillReads != 0 {
				t.Fatalf("name allowlist denial for %q fired side effects: budgetCalls=%d skillReads=%d, want 0/0", tool, *budgetCalls, *skillReads)
			}
		})
	}
	if dec := EvaluatePreToolUseWithPolicy("plugin_custom_tool", namePol); dec.Decision != "allow" {
		t.Fatalf("plugin_custom_tool should stay allowed by name, got %+v", dec)
	}

	// Direct strict-parser coverage: malformed, truncated, and trailing-token inputs.
	for _, tc := range []struct {
		name     string
		raw      string
		wantOK   bool
		wantType string
		wantWS   string
	}{
		{"empty", ``, false, "", ""},
		{"object_only", `{}`, false, "", ""},
		{"array", `["image-generator"]`, false, "", ""},
		{"string_scalar", `"image-generator"`, false, "", ""},
		{"truncated", `{"TypeName":"image-generator"`, false, "", ""},
		{"trailing_tokens", `{"TypeName":"image-generator"} {}`, false, "", ""},
		{"trailing_garbage", `{"TypeName":"image-generator"}x`, false, "", ""},
		{"valid_type_only", `{"TypeName":"image-generator"}`, true, "image-generator", ""},
		{"valid_preserves_case", `{"TypeName":"Image-Generator","Workspace":"Branch"}`, true, "Image-Generator", "Branch"},
	} {
		t.Run("parser/"+tc.name, func(t *testing.T) {
			gotType, gotWS, ok := extractSingleStrictSubagentArgs(json.RawMessage(tc.raw))
			if ok != tc.wantOK || gotType != tc.wantType || gotWS != tc.wantWS {
				t.Fatalf("extractSingleStrictSubagentArgs(%s) = (%q, %q, %v), want (%q, %q, %v)",
					tc.raw, gotType, gotWS, ok, tc.wantType, tc.wantWS, tc.wantOK)
			}
		})
	}
}
