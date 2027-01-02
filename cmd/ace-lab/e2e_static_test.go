package main

import (
	"bytes"
	"context"
	"database/sql"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/coder/websocket"
	_ "modernc.org/sqlite"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type e2eStreamFrame struct {
	Type      string `json:"type"`
	Seq       int64  `json:"seq"`
	SessionID string `json:"session_id"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	RetryMS   int    `json:"retry_ms"`
}

type e2eWSCollector struct {
	mu        sync.Mutex
	seenSeq   map[int64]int
	events    []e2eStreamFrame
	fakeReady map[string]bool
	readyCh   chan struct{}
	reconnect chan e2eStreamFrame
	readErr   error
	done      chan struct{}
}

func startE2EWSCollector(ctx context.Context, conn *websocket.Conn) *e2eWSCollector {
	c := &e2eWSCollector{
		seenSeq:   make(map[int64]int),
		fakeReady: make(map[string]bool),
		readyCh:   make(chan struct{}, 1),
		reconnect: make(chan e2eStreamFrame, 4),
		done:      make(chan struct{}),
	}
	go func() {
		defer close(c.done)
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				c.mu.Lock()
				c.readErr = err
				c.mu.Unlock()
				return
			}
			var fr e2eStreamFrame
			if jerr := json.Unmarshal(data, &fr); jerr != nil {
				c.mu.Lock()
				c.readErr = fmt.Errorf("decode ws frame %q: %w", string(data), jerr)
				c.mu.Unlock()
				return
			}
			switch fr.Type {
			case "reconnect_hint":
				select {
				case c.reconnect <- fr:
				default:
				}
			case "event":
				if fr.Seq > 0 {
					c.mu.Lock()
					c.seenSeq[fr.Seq]++
					c.events = append(c.events, fr)
					c.mu.Unlock()
				} else if fr.Kind == "fake_ready" {
					c.mu.Lock()
					c.fakeReady[fr.SessionID+"\x00"+fr.Summary] = true
					c.mu.Unlock()
					select {
					case c.readyCh <- struct{}{}:
					default:
					}
				}
			}
		}
	}()
	return c
}

func (c *e2eWSCollector) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

func (c *e2eWSCollector) hasFakeReady(sessionID, ready string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fakeReady[sessionID+"\x00"+ready]
}

func (c *e2eWSCollector) awaitFakeReady(t *testing.T, sessionID, ready string, timeout time.Duration) {
	t.Helper()
	if c.hasFakeReady(sessionID, ready) {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-c.readyCh:
			if c.hasFakeReady(sessionID, ready) {
				return
			}
		case <-c.done:
			if c.hasFakeReady(sessionID, ready) {
				return
			}
			t.Fatalf("WS collector closed while waiting for fake_ready(%s, %s): err=%v", sessionID, ready, c.Err())
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for fake_ready(%s, %s) (wsErr=%v)", timeout, sessionID, ready, c.Err())
		}
	}
}

func (c *e2eWSCollector) hasSeqRange(maxSeq int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := int64(1); s <= maxSeq; s++ {
		if c.seenSeq[s] == 0 {
			return false
		}
	}
	return true
}

func (c *e2eWSCollector) assertGaplessUnique(t *testing.T, maxSeq int64) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		t.Fatalf("WS collector encountered read error before shutdown: %v", c.readErr)
	}
	if maxSeq <= 0 {
		t.Fatalf("expected positive maxSeq for WS check, got %d", maxSeq)
	}
	for seq, count := range c.seenSeq {
		if count != 1 {
			t.Fatalf("WS event seq %d delivered %d times (want 1)", seq, count)
		}
	}
	for s := int64(1); s <= maxSeq; s++ {
		if c.seenSeq[s] != 1 {
			t.Fatalf("WS stream missing event seq %d (maxSeq=%d, seen=%d)", s, maxSeq, len(c.seenSeq))
		}
	}
}

type countingVLMInspector struct {
	calls atomic.Int32
}

func (v *countingVLMInspector) Inspect(_ context.Context, _ visual.VLMRequest) (visual.VLMResponse, error) {
	v.calls.Add(1)
	return visual.VLMResponse{Verdict: visual.VerdictPass}, nil
}

func e2eRepoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

func e2eFreeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	addr := ln.Addr().String()
	if cerr := ln.Close(); cerr != nil {
		t.Fatalf("close temp listener: %v", cerr)
	}
	return addr
}

func e2eRequireEventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		case <-ticker.C:
		}
	}
}

func e2eHTTPJSON(t *testing.T, client *http.Client, method, targetURL string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal %s %s payload: %v", method, targetURL, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, targetURL, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, targetURL, err)
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close %s %s body: %v", method, targetURL, errors.Join(rerr, cerr))
	}
	return resp.StatusCode, raw
}

func e2eHTTPGetRaw(t *testing.T, client *http.Client, targetURL string) (int, http.Header, []byte) {
	t.Helper()
	resp, err := client.Get(targetURL)
	if err != nil {
		t.Fatalf("GET %s: %v", targetURL, err)
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close GET %s body: %v", targetURL, errors.Join(rerr, cerr))
	}
	return resp.StatusCode, resp.Header, raw
}

func e2eRunCmd(t *testing.T, bin string, args []string, env []string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("exec %s %v failed: %v", bin, args, err)
		}
	}
	return stdout.String(), stderr.String(), code
}

func e2eInitGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "web"), 0o700); err != nil {
		t.Fatalf("mkdir repo web: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello from proj-a\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web", "app.css"), []byte("body { color: #f0e6ce; }\n"), 0o600); err != nil {
		t.Fatalf("write web/app.css: %v", err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "e2e@ace-lab.local")
	run("config", "user.name", "ace-lab-e2e")
	run("add", "README.md", "web/app.css")
	run("commit", "-m", "initial commit")
}

func e2eMakePNG(t *testing.T, w, h int, bg, fg color.NRGBA, diffBox bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if diffBox && x >= 10 && x < 20 && y >= 10 && y < 20 {
				img.SetNRGBA(x, y, fg)
			} else {
				img.SetNRGBA(x, y, bg)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func e2eReadProcStatusKB(t *testing.T, pid int, field string) (int64, error) {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	prefix := field + ":"
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0, fmt.Errorf("empty %s line %q", field, line)
			}
			return strconv.ParseInt(fields[0], 10, 64)
		}
	}
	return 0, fmt.Errorf("%s not found in /proc/%d/status", field, pid)
}

func e2eHasSigTermIgnored(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	var stateLive bool
	var sigTermIgnored bool
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "State:"); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 && len(fields[0]) > 0 {
				ch := fields[0][0]
				stateLive = ch != 'Z' && ch != 'X' && ch != 'x'
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "SigIgn:"); ok {
			maskStr := strings.TrimSpace(rest)
			mask, perr := strconv.ParseUint(maskStr, 16, 64)
			if perr != nil {
				return false
			}
			sigTermIgnored = (mask & (1 << (uint64(syscall.SIGTERM) - 1))) != 0
		}
	}
	return stateLive && sigTermIgnored
}

func e2eReadPIDs(path string) ([]int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(line))
		if perr != nil {
			return nil, perr
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func e2eRequireESRCH(t *testing.T, pid int, timeout time.Duration) {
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

func e2eAssertStaticELF(t *testing.T, binPath string) {
	t.Helper()
	ef, err := elf.Open(binPath)
	if err != nil {
		t.Fatalf("elf.Open(%s): %v", binPath, err)
	}
	defer func() {
		if cerr := ef.Close(); cerr != nil {
			t.Errorf("close elf %s: %v", binPath, cerr)
		}
	}()
	for _, prog := range ef.Progs {
		if prog.Type == elf.PT_INTERP {
			t.Fatalf("expected pure static ELF with zero PT_INTERP headers, found PT_INTERP in %s", binPath)
		}
	}
	needed, nerr := ef.DynString(elf.DT_NEEDED)
	if nerr != nil && !errors.Is(nerr, elf.ErrNoSymbols) {
		t.Fatalf("read DT_NEEDED from %s: %v", binPath, nerr)
	}
	if len(needed) > 0 {
		t.Fatalf("expected zero DT_NEEDED dynamic dependencies in %s, got %v", binPath, needed)
	}
}

func TestCompiledStaticBinaryDaemonLifecycleGracefulShutdownAndRSS(t *testing.T) {
	repoRoot := e2eRepoRoot(t)
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	aceLabBin := filepath.Join(binDir, "ace-lab")
	fakeACPBin := filepath.Join(binDir, "ace-fake-acp")

	// 1. Build pure static CGO_ENABLED=0 binaries BEFORE isolating HOME so Go reuses
	// the existing module cache / vendor directory both locally and inside Nix sandbox.
	staticBuildEnv := append(os.Environ(), "CGO_ENABLED=0")
	for _, spec := range []struct {
		out string
		pkg string
	}{
		{aceLabBin, "."},
		{fakeACPBin, "../ace-fake-acp"},
	} {
		cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", spec.out, spec.pkg)
		cmd.Env = staticBuildEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("CGO_ENABLED=0 go build %s: %v\n%s", spec.pkg, err, string(out))
		}
	}
	e2eAssertStaticELF(t, aceLabBin)
	e2eAssertStaticELF(t, fakeACPBin)

	// Isolate HOME and XDG directories cleanly (keep runtime_dir short for SUN_LEN <= 104).
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "cfg")
	dataHome := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	if len(filepath.Join(runDir, "ipc.sock")) > mcp.MaxUnixSocketPathLen {
		shortRun, err := os.MkdirTemp("", "ace-e2e-run-*")
		if err != nil {
			t.Fatalf("mkdtemp short runDir: %v", err)
		}
		t.Cleanup(func() {
			if rerr := os.RemoveAll(shortRun); rerr != nil {
				t.Errorf("remove short runDir: %v", rerr)
			}
		})
		runDir = shortRun
	}
	for _, d := range []string{homeDir, cfgHome, dataHome, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	isolatedPath := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", isolatedPath)

	baseEnv := append(os.Environ(),
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+cfgHome,
		"XDG_DATA_HOME="+dataHome,
		"XDG_RUNTIME_DIR="+runDir,
		"PATH="+isolatedPath,
	)

	cfgDir := filepath.Join(cfgHome, "ace-lab")
	dataDir := filepath.Join(dataHome, "ace-lab")
	fakeStateDir := filepath.Join(tmp, "fake-state")
	repoPath := filepath.Join(tmp, "repos", "proj-a")
	e2eInitGitRepo(t, repoPath)

	// 2. ace-lab init -> check-config (template + hermetic profiles/attodao copy standalone & --plugin-dir).
	out, errout, code := e2eRunCmd(t, aceLabBin, []string{"init", "--config-dir", cfgDir, "--data-dir", dataDir}, baseEnv)
	if code != 0 {
		t.Fatalf("init exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = e2eRunCmd(t, aceLabBin, []string{"check-config", "--config-dir", cfgDir}, baseEnv)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "0 plugin(s)") {
		t.Fatalf("check-config template exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	attodaoDir := filepath.Join(repoRoot, "profiles", "attodao")
	baseModelsDir := filepath.Join(repoRoot, "examples", "models")
	attodaoPluginsDir := filepath.Join(attodaoDir, "ext-plugins")
	attodaoCopy := filepath.Join(tmp, "attodao-copy")
	copyDirRecursive(t, attodaoDir, attodaoCopy)
	attodaoDataDir := filepath.Join(tmp, "attodao-data")
	attodaoArchiveDB := filepath.Join(attodaoDataDir, "db", "hermes-archive.db")
	attodaoKnowDir := filepath.Join(tmp, "attodao-knowledge")
	attodaoVendorSkillsDir := filepath.Join(attodaoKnowDir, "vendor-skills")
	attodaoRunDir := filepath.Join(tmp, "attodao-run")
	for _, d := range []string{attodaoDataDir, filepath.Dir(attodaoArchiveDB), attodaoKnowDir, attodaoVendorSkillsDir, attodaoRunDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	attodaoCfgFile := filepath.Join(attodaoCopy, "config.toml")
	rawAttodaoCfg, err := os.ReadFile(attodaoCfgFile)
	if err != nil {
		t.Fatalf("read copied attodao config.toml: %v", err)
	}
	var keptAttodaoLines []string
	for _, line := range strings.Split(string(rawAttodaoCfg), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "data_dir") ||
			strings.HasPrefix(trim, "archive_db_path") ||
			strings.HasPrefix(trim, "knowledge_dir") ||
			strings.HasPrefix(trim, "vendor_skills_dir") ||
			strings.HasPrefix(trim, "runtime_dir") {
			continue
		}
		keptAttodaoLines = append(keptAttodaoLines, line)
	}
	rewrittenAttodaoCfg := fmt.Sprintf(
		"data_dir = %s\narchive_db_path = %s\nknowledge_dir = %s\nvendor_skills_dir = %s\nruntime_dir = %s\n%s",
		strconv.Quote(attodaoDataDir),
		strconv.Quote(attodaoArchiveDB),
		strconv.Quote(attodaoKnowDir),
		strconv.Quote(attodaoVendorSkillsDir),
		strconv.Quote(attodaoRunDir),
		strings.Join(keptAttodaoLines, "\n"),
	)
	if err := os.WriteFile(attodaoCfgFile, []byte(rewrittenAttodaoCfg), 0o600); err != nil {
		t.Fatalf("write rewritten attodao config.toml: %v", err)
	}

	out, errout, code = e2eRunCmd(t, aceLabBin, []string{
		"check-config",
		"--config-dir", attodaoCopy,
		"--base-models-dir", baseModelsDir,
	}, baseEnv)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "4 plugin(s)") {
		t.Fatalf("check-config profiles/attodao standalone exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = e2eRunCmd(t, aceLabBin, []string{
		"check-config",
		"--config-dir", attodaoCopy,
		"--base-models-dir", baseModelsDir,
		"--plugin-dir", attodaoPluginsDir,
	}, baseEnv)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "8 plugin(s)") {
		t.Fatalf("check-config profiles/attodao + ext-plugins exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// Configure daemon to bind ephemeral loopback ports and execute compiled ace-fake-acp.
	httpAddr := e2eFreeTCPAddr(t)
	compatAddr := e2eFreeTCPAddr(t)
	baseURL := "http://" + httpAddr
	compatURL := "http://" + compatAddr

	cfgTOML := fmt.Sprintf(`listen_addr = %s
compat_status_listen = %s
data_dir = %s
runtime_dir = %s
max_warm_workers = 3
idle_ttl_sec = 600
grace_seconds = 10
stale_terms = ["legacy-task-board", "deprecated-sync"]
grandfathered_skills = []

[approvals]
deny = ["~/.ssh/**", "/run/secrets/**", "**/*.age", "**/*keystore*"]
readonly_store_paths = ["/nix/store"]

[execution]
light_concurrency = 4
heavy_concurrency = 1
queue_wait_timeout_s = 60
sync_exec_timeout_s = 180
activity_timeout_s = 180
offload_command = "offload run"
offload_lease_ttl_s = 120
offload_wol_grace_s = 600

[quota]
mode = "unlimited"
min_remaining_ratio = 0.05
warn_remaining_ratio = 0.30
circuit_breaker_429_s = 120
probe_timeout_s = 10
probe_cache_ttl_s = 30

[ship]
policy = "local_commit"
checkpoint_max_turns = 20
checkpoint_retention_days = 7

[notifications]
desktop_enabled = false
desktop_command = "notify-send"

[[projects]]
id = "proj-a"
monogram = "PA"
category_glyph = "app"
display_name = "proj-a"
root_path = %s
capability_tags = ["go", "web"]
accent_token = "aqua"
pinned_rank = 1
`, strconv.Quote(httpAddr), strconv.Quote(compatAddr), strconv.Quote(dataDir), strconv.Quote(runDir), strconv.Quote(repoPath))
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	enginesTOML := fmt.Sprintf(`[engines.agy-acp]
command = %s
args = ["--state-dir", %s]
unlimited_quota = true
request_permission = true
native_shell_deny_fatal = true
supports_mid_turn_steer = true
supports_session_load = true
supports_session_fork = true
supports_system_prompt_append = true
supports_pre_tool_use_hook = true
supports_native_tool_disable = false

[engines.opencode-acp]
command = %s
args = ["--state-dir", %s]
unlimited_quota = true
request_permission = true
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = false

[engines.local-acp]
command = %s
args = ["--state-dir", %s]
unlimited_quota = true
request_permission = true
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = true
`, strconv.Quote(fakeACPBin), strconv.Quote(fakeStateDir),
		strconv.Quote(fakeACPBin), strconv.Quote(fakeStateDir),
		strconv.Quote(fakeACPBin), strconv.Quote(fakeStateDir))
	if err := os.WriteFile(filepath.Join(cfgDir, "engines.toml"), []byte(enginesTOML), 0o600); err != nil {
		t.Fatalf("write engines.toml: %v", err)
	}

	out, errout, code = e2eRunCmd(t, aceLabBin, []string{"check-config", "--config-dir", cfgDir}, baseEnv)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "0 plugin(s)") {
		t.Fatalf("check-config live daemon exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	var daemonStdout, daemonStderr lockedBuffer
	daemonCmd := exec.Command(aceLabBin, "daemon", "--config-dir", cfgDir)
	daemonCmd.Env = baseEnv
	daemonCmd.Stdout = &daemonStdout
	daemonCmd.Stderr = &daemonStderr
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start primary ace-lab daemon: %v", err)
	}
	var (
		daemonDone atomic.Bool
		waitOnce   sync.Once
		waitErr    error
	)
	waitDaemon := func() error {
		waitOnce.Do(func() {
			waitErr = daemonCmd.Wait()
			daemonDone.Store(true)
		})
		return waitErr
	}
	t.Cleanup(func() {
		if !daemonDone.Load() && daemonCmd.Process != nil {
			if kerr := daemonCmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
				t.Errorf("cleanup kill daemon: %v", kerr)
			}
			if werr := waitDaemon(); werr != nil {
				t.Logf("cleanup daemon wait: %v (stderr=%s)", werr, daemonStderr.String())
			}
		}
	})

	client := &http.Client{Timeout: 10 * time.Second}
	e2eRequireEventually(t, 10*time.Second, "primary daemon /api/v1/bootstrap ready", func() bool {
		resp, err := client.Get(baseURL + "/api/v1/bootstrap")
		if err != nil {
			return false
		}
		cerr := resp.Body.Close()
		return err == nil && cerr == nil && resp.StatusCode == http.StatusOK
	})

	sockPath := filepath.Join(runDir, "ipc.sock")
	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat ipc.sock: %v", err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("ipc.sock mode = %o, want 0600", sockInfo.Mode().Perm())
	}

	// Duplicate daemon against the same runtime_dir must fail immediately on leader.lock.
	dupAddr := e2eFreeTCPAddr(t)
	dupCompatAddr := e2eFreeTCPAddr(t)
	_, dupStderr, dupCode := e2eRunCmd(t, aceLabBin, []string{
		"daemon",
		"--config-dir", cfgDir,
		"--listen", dupAddr,
		"--compat-listen", dupCompatAddr,
	}, baseEnv)
	if dupCode == 0 || !strings.Contains(strings.ToLower(dupStderr), "leader.lock") {
		t.Fatalf("duplicate daemon exit=%d want non-zero leader.lock error, stderr=%s", dupCode, dupStderr)
	}
	// Primary daemon must remain healthy after duplicate rejection.
	if st, body := e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/bootstrap", nil); st != http.StatusOK {
		t.Fatalf("primary daemon unhealthy after dup reject: status=%d body=%s", st, string(body))
	}

	// 3. Connect live WebSocket stream (after_seq=0) and exercise full E2E lifecycle.
	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	wsConn, wsResp, err := websocket.Dial(wsCtx, "ws://"+httpAddr+"/api/v1/stream?after_seq=0", nil)
	if err != nil {
		t.Fatalf("websocket dial: %v (resp=%v)", err, wsResp)
	}
	wsCollector := startE2EWSCollector(wsCtx, wsConn)
	defer func() {
		wsCancel()
		if cerr := wsConn.CloseNow(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Logf("ws close cleanup: %v", cerr)
		}
		<-wsCollector.done
	}()

	awaitSessionState := func(sessionID, wantState string, wantTurnMin int, requireACPRef bool) map[string]any {
		t.Helper()
		var detail map[string]any
		e2eRequireEventually(t, 15*time.Second, fmt.Sprintf("session %s state=%s turn>=%d acpRef=%v", sessionID, wantState, wantTurnMin, requireACPRef), func() bool {
			st, raw := e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/sessions/"+url.PathEscape(sessionID), nil)
			if st != http.StatusOK {
				return false
			}
			var parsed map[string]any
			if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
				return false
			}
			sess, ok := parsed["session"].(map[string]any)
			if !ok {
				return false
			}
			if sess["attention_state"] != wantState {
				return false
			}
			tc, _ := sess["turn_count"].(float64)
			if int(tc) < wantTurnMin {
				return false
			}
			if requireACPRef {
				ref, _ := sess["acp_session_ref"].(string)
				if ref == "" {
					return false
				}
			}
			detail = parsed
			return true
		})
		return detail
	}

	latestAssistantText := func(detail map[string]any, turnSeq int) string {
		evs, _ := detail["events"].([]any)
		var last string
		for _, rawEv := range evs {
			ev, ok := rawEv.(map[string]any)
			if !ok {
				continue
			}
			ts, _ := ev["turn_seq"].(float64)
			if ev["kind"] == "assistant_message" && int(ts) == turnSeq {
				s, _ := ev["summary_text"].(string)
				last = s
			}
		}
		return last
	}

	// 3a. Projectless [GN] General -> scratch notes + symlink -> turn -> FTS5 -> live promotion.
	st, raw := e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "General Scratch Notes",
		"role_id":            "implementer",
	})
	if st != http.StatusCreated {
		t.Fatalf("create [GN] session status=%d body=%s", st, string(raw))
	}
	var gnSess struct {
		ID               string  `json:"id"`
		PrimaryProjectID *string `json:"primary_project_id"`
		Monogram         string  `json:"monogram"`
		AccentToken      string  `json:"accent_token"`
		WorktreePath     string  `json:"worktree_path"`
		GitBranch        *string `json:"git_branch"`
	}
	if err := json.Unmarshal(raw, &gnSess); err != nil {
		t.Fatalf("decode gnSess: %v", err)
	}
	if gnSess.PrimaryProjectID != nil || gnSess.Monogram != "GN" || gnSess.AccentToken != "neutral" || gnSess.GitBranch != nil {
		t.Fatalf("unexpected [GN] session: %+v", gnSess)
	}

	if err := os.MkdirAll(filepath.Join(gnSess.WorktreePath, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir scratch sub: %v", err)
	}
	noteContent := "scratch architecture note for promotion\n"
	subPlanContent := "sub plan step 1\n"
	if err := os.WriteFile(filepath.Join(gnSess.WorktreePath, "notes.md"), []byte(noteContent), 0o600); err != nil {
		t.Fatalf("write notes.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gnSess.WorktreePath, "sub", "plan.txt"), []byte(subPlanContent), 0o600); err != nil {
		t.Fatalf("write sub/plan.txt: %v", err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(gnSess.WorktreePath, "evil_link")); err != nil {
		t.Fatalf("symlink evil_link: %v", err)
	}

	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(gnSess.ID)+"/messages", map[string]any{
		"content":  "charginglimit investigation scratch notes",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("post [GN] message status=%d body=%s", st, string(raw))
	}
	awaitSessionState(gnSess.ID, "idle", 1, true)

	assertSearchHit := func(project, q, wantID string, wantPresent bool) {
		t.Helper()
		u := fmt.Sprintf("%s/api/v1/sessions?project=%s&q=%s", baseURL, url.QueryEscape(project), url.QueryEscape(q))
		sst, sraw := e2eHTTPJSON(t, client, http.MethodGet, u, nil)
		if sst != http.StatusOK {
			t.Fatalf("search %s status=%d body=%s", u, sst, string(sraw))
		}
		var resp struct {
			Sessions []struct {
				ID string `json:"id"`
			} `json:"sessions"`
		}
		if jerr := json.Unmarshal(sraw, &resp); jerr != nil {
			t.Fatalf("decode search resp: %v", jerr)
		}
		found := false
		for _, s := range resp.Sessions {
			if s.ID == wantID {
				found = true
				break
			}
		}
		if found != wantPresent {
			t.Fatalf("search project=%s q=%s session=%s found=%v want=%v (body=%s)", project, q, wantID, found, wantPresent, string(sraw))
		}
	}
	assertSearchHit("GENERAL", "charginglimit", gnSess.ID, true)
	assertSearchHit("PA", "charginglimit", gnSess.ID, false)

	oldScratchDir := gnSess.WorktreePath
	st, raw = e2eHTTPJSON(t, client, http.MethodPatch, baseURL+"/api/v1/sessions/"+url.PathEscape(gnSess.ID)+"/project", map[string]any{
		"primary_project_id": "proj-a",
	})
	if st != http.StatusOK {
		t.Fatalf("promote [GN] -> proj-a status=%d body=%s", st, string(raw))
	}
	var promoResp struct {
		Session struct {
			PrimaryProjectID *string `json:"primary_project_id"`
			Monogram         string  `json:"monogram"`
			WorktreePath     string  `json:"worktree_path"`
			GitBranch        *string `json:"git_branch"`
		} `json:"session"`
		ImportedFiles   []string `json:"imported_files"`
		SkippedSymlinks []string `json:"skipped_symlinks"`
		GitBranch       *string  `json:"git_branch"`
	}
	if err := json.Unmarshal(raw, &promoResp); err != nil {
		t.Fatalf("decode promotion resp: %v", err)
	}
	wantBranch := "ace/" + gnSess.ID
	if promoResp.Session.PrimaryProjectID == nil || *promoResp.Session.PrimaryProjectID != "proj-a" ||
		promoResp.Session.Monogram != "PA" || promoResp.GitBranch == nil || *promoResp.GitBranch != wantBranch {
		t.Fatalf("unexpected promotion response: %+v", promoResp)
	}
	if len(promoResp.ImportedFiles) != 2 {
		t.Fatalf("expected 2 imported scratch files, got %v", promoResp.ImportedFiles)
	}
	if len(promoResp.SkippedSymlinks) != 1 || promoResp.SkippedSymlinks[0] != "evil_link" {
		t.Fatalf("expected evil_link skipped, got %v", promoResp.SkippedSymlinks)
	}
	gotNotes, err := os.ReadFile(filepath.Join(promoResp.Session.WorktreePath, ".ace-scratch-imported", "notes.md"))
	if err != nil || string(gotNotes) != noteContent {
		t.Fatalf("imported notes.md mismatch: err=%v got=%q", err, string(gotNotes))
	}
	gotSubPlan, err := os.ReadFile(filepath.Join(promoResp.Session.WorktreePath, ".ace-scratch-imported", "sub", "plan.txt"))
	if err != nil || string(gotSubPlan) != subPlanContent {
		t.Fatalf("imported sub/plan.txt mismatch: err=%v got=%q", err, string(gotSubPlan))
	}
	if _, err := os.Lstat(filepath.Join(promoResp.Session.WorktreePath, ".ace-scratch-imported", "evil_link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink evil_link must not be imported, lstat err=%v", err)
	}
	if _, err := os.Stat(oldScratchDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old scratch dir %s still exists after promotion: err=%v", oldScratchDir, err)
	}
	assertSearchHit("GENERAL", "charginglimit", gnSess.ID, false)
	assertSearchHit("PA", "charginglimit", gnSess.ID, true)

	// 3b. Live ACP turn exercising built-in ace MCP tools (ace_read, ace_edit, ace_shell) over 0600 ipc.sock
	// and compiled ace-lab ctl pre-tool-use-hook.
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", map[string]any{
		"primary_project_id": "proj-a",
		"title":              "Live MCP + Steer + Handoff",
		"role_id":            "implementer",
		"initial_message":    `[FAKE:CALL_MCP:ace_read:{"path":"README.md"}]`,
	})
	if st != http.StatusCreated {
		t.Fatalf("create MCP session status=%d body=%s", st, string(raw))
	}
	var sMCP struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &sMCP); err != nil {
		t.Fatalf("decode sMCP: %v", err)
	}
	det := awaitSessionState(sMCP.ID, "idle", 1, true)
	if got := latestAssistantText(det, 1); !strings.Contains(got, "hello from proj-a") {
		t.Fatalf("Turn 1 ace_read output missing greeting: %q", got)
	}

	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/messages", map[string]any{
		"content":  `[FAKE:CALL_MCP:ace_edit:{"path":"README.md","old_text":"hello from proj-a","new_text":"edited via live mcp"}]`,
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 2 ace_edit send status=%d body=%s", st, string(raw))
	}
	awaitSessionState(sMCP.ID, "idle", 2, true)
	editedReadme, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil || strings.TrimSpace(string(editedReadme)) != "edited via live mcp" {
		t.Fatalf("README.md not edited via live ace_edit MCP: err=%v content=%q", err, string(editedReadme))
	}

	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/messages", map[string]any{
		"content":  "[FAKE:PRE_TOOL_NATIVE_SHELL]",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 3 PreToolUse->ace_shell status=%d body=%s", st, string(raw))
	}
	det = awaitSessionState(sMCP.ID, "idle", 3, true)
	if got := latestAssistantText(det, 3); !strings.Contains(got, "from-ace-shell") {
		t.Fatalf("Turn 3 PreToolUse->ace_shell failed: %q", got)
	}

	// 3c. Live PreInvocation mid-turn steer via compiled ace-lab ctl pre-invocation-hook + .queue.lock.
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/messages", map[string]any{
		"content":  "[FAKE:WAIT_STEER]",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 4 WAIT_STEER send status=%d body=%s", st, string(raw))
	}
	awaitSessionState(sMCP.ID, "running", 4, true)
	wsCollector.awaitFakeReady(t, sMCP.ID, "wait_steer", 10*time.Second)
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/messages", map[string]any{
		"content":  "focus on sysfs",
		"delivery": "steer",
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"delivery":"steer"`) || !strings.Contains(string(raw), `"status":"steered"`) {
		t.Fatalf("mid-turn steer failed: status=%d body=%s", st, string(raw))
	}
	det = awaitSessionState(sMCP.ID, "idle", 4, true)
	if got := latestAssistantText(det, 4); !strings.Contains(got, "focus on sysfs") {
		t.Fatalf("Turn 4 steered text missing: %q", got)
	}

	// Confirm zero .agents/ pollution inside the git worktree.
	gitStatCmd := exec.Command("git", "status", "--porcelain")
	gitStatCmd.Dir = repoPath
	gitStatOut, err := gitStatCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status --porcelain: %v: %s", err, string(gitStatOut))
	}
	if strings.Contains(string(gitStatOut), ".agents") {
		t.Fatalf("worktree polluted with .agents files:\n%s", string(gitStatOut))
	}

	// 3d. Live ace_request_handoff Check #1 rejection (separate session) + valid card + 20-way concurrent handoff-reply CAS.
	badHandoffArgs, err := json.Marshal(map[string]any{
		"title":  "Mutating probe must be rejected",
		"reason": "Testing live Check #1 policy denial",
		"verify_probe": map[string]any{
			"cmd":         "systemctl stop target.service",
			"backend":     "local",
			"lock_class":  "light",
			"timeout_sec": 5,
		},
		"quick_replies": []map[string]any{
			{"id": "ok", "label": "Confirm", "reply_text": "ok", "intent": "confirm", "action_mode": "send", "run_verify_probe": true},
			{"id": "no", "label": "Defer", "reply_text": "later", "intent": "defer", "action_mode": "send", "run_verify_probe": false},
		},
	})
	if err != nil {
		t.Fatalf("marshal bad handoff args: %v", err)
	}
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", map[string]any{
		"primary_project_id": "proj-a",
		"title":              "Bad Handoff Check #1",
		"role_id":            "implementer",
		"initial_message":    "[FAKE:CALL_MCP:ace_request_handoff:" + string(badHandoffArgs) + "]",
	})
	if st != http.StatusCreated {
		t.Fatalf("create bad handoff session status=%d body=%s", st, string(raw))
	}
	var sBadHandoff struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &sBadHandoff); err != nil {
		t.Fatalf("decode sBadHandoff: %v", err)
	}
	badDet := awaitSessionState(sBadHandoff.ID, "errored", 1, false)
	if badDet["handoff_card"] != nil {
		t.Fatalf("expected 0 handoff_cards after Check #1 rejection, got %#v", badDet["handoff_card"])
	}
	e2eRequireEventually(t, 15*time.Second, "Check #1 policy denial error event committed", func() bool {
		st, raw := e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/sessions/"+url.PathEscape(sBadHandoff.ID), nil)
		if st != http.StatusOK {
			return false
		}
		var parsed map[string]any
		if jerr := json.Unmarshal(raw, &parsed); jerr != nil {
			return false
		}
		if parsed["handoff_card"] != nil {
			t.Fatalf("expected 0 handoff_cards after Check #1 rejection, got %#v", parsed["handoff_card"])
		}
		evBytes, merr := json.Marshal(parsed["events"])
		if merr != nil {
			return false
		}
		return strings.Contains(string(evBytes), "verify_probe rejected by policy")
	})

	validHandoffArgs, err := json.Marshal(map[string]any{
		"title":  "Confirm live stat probe",
		"reason": "Verify worktree readability before merge",
		"commands": []map[string]any{
			{"cmd": "stat .", "host_hint": "local", "copyable": true, "risk_badge": "standard"},
		},
		"verify_probe": map[string]any{
			"cmd":         "stat .",
			"backend":     "local",
			"lock_class":  "light",
			"timeout_sec": 5,
		},
		"quick_replies": []map[string]any{
			{"id": "confirm", "label": "Confirm & Verify", "reply_text": "Confirmed.", "intent": "confirm", "action_mode": "send", "run_verify_probe": true},
			{"id": "defer", "label": "Defer", "reply_text": "Deferred.", "intent": "defer", "action_mode": "send", "run_verify_probe": false},
		},
	})
	if err != nil {
		t.Fatalf("marshal valid handoff args: %v", err)
	}
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/messages", map[string]any{
		"content":  "[FAKE:CALL_MCP:ace_request_handoff:" + string(validHandoffArgs) + "]",
		"delivery": "send",
	})
	if st != http.StatusAccepted {
		t.Fatalf("Turn 5 valid handoff send status=%d body=%s", st, string(raw))
	}
	det = awaitSessionState(sMCP.ID, "handoff", 5, true)
	hcObj, ok := det["handoff_card"].(map[string]any)
	if !ok || hcObj["status"] != "pending" {
		t.Fatalf("expected pending handoff_card after Turn 5, got %#v", det["handoff_card"])
	}
	cardID, _ := hcObj["id"].(string)
	if cardID == "" {
		t.Fatalf("empty handoff_card id: %#v", hcObj)
	}

	// Fire 20 concurrent handoff-reply requests: exactly 1x 200 OK (with probe passed) and 19x 409 Conflict.
	const racers = 20
	startCh := make(chan struct{})
	type raceResult struct {
		status int
		body   []byte
	}
	results := make([]raceResult, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			rst, rbody := e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/handoff-reply", map[string]any{
				"card_id":  cardID,
				"reply_id": "confirm",
			})
			results[idx] = raceResult{status: rst, body: rbody}
		}(i)
	}
	close(startCh)
	wg.Wait()
	var okCount, conflictCount int
	for _, rr := range results {
		switch rr.status {
		case http.StatusOK:
			okCount++
			var parsed map[string]any
			if jerr := json.Unmarshal(rr.body, &parsed); jerr != nil {
				t.Fatalf("decode 200 handoff-reply: %v", jerr)
			}
			if parsed["probe_ran"] != true || parsed["verification_status"] != "passed" || parsed["completion_blocked"] != false || parsed["dispatched"] != true {
				t.Fatalf("unexpected 200 handoff-reply body: %s", string(rr.body))
			}
			if ec, ok := parsed["probe_exit_code"].(float64); !ok || ec != 0 {
				t.Fatalf("expected numeric probe_exit_code=0, got %#v body=%s", parsed["probe_exit_code"], string(rr.body))
			}
		case http.StatusConflict:
			conflictCount++
			var errEnv struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if jerr := json.Unmarshal(rr.body, &errEnv); jerr != nil {
				t.Fatalf("decode 409 handoff-reply error envelope: %v body=%s", jerr, string(rr.body))
			}
			if errEnv.Error.Code == "" {
				t.Fatalf("409 handoff-reply missing error.code: body=%s", string(rr.body))
			}
		default:
			t.Fatalf("unexpected handoff-reply status=%d body=%s", rr.status, string(rr.body))
		}
	}
	if okCount != 1 || conflictCount != racers-1 {
		t.Fatalf("handoff-reply CAS race = (%d ok, %d conflict), want (1, %d)", okCount, conflictCount, racers-1)
	}
	awaitSessionState(sMCP.ID, "idle", 6, true)

	// 3e. Visual Evidence Gate (B1 PNG diff + B2 typed DOM/WCAG + B3 VLM) persisted to daemon DB/CAS
	// and served back via GET /api/v1/sessions/{id}/evidence and hardened GET /api/v1/blobs/{sha256}.
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("open blobs store: %v", err)
	}
	coreDBPath := filepath.Join(dataDir, "db", "core.db")
	evStore, err := db.Open(context.Background(), coreDBPath, blobStore)
	if err != nil {
		t.Fatalf("open db for visual gate: %v", err)
	}
	beforePNG := e2eMakePNG(t, 100, 100, color.NRGBA{R: 30, G: 35, B: 38, A: 255}, color.NRGBA{R: 127, G: 187, B: 179, A: 255}, false)
	afterPNG := e2eMakePNG(t, 100, 100, color.NRGBA{R: 30, G: 35, B: 38, A: 255}, color.NRGBA{R: 184, G: 214, B: 141, A: 255}, true)
	vlm := &countingVLMInspector{}
	evRunner := visual.NewEvaluator(blobStore, evStore, config.RealClock{})
	evRes, err := evRunner.RunChecks(context.Background(), "0000001", "0000002", "e2e visual gate passed", []visual.CheckInput{
		{
			Spec: config.VisualCheckSpec{
				Name:              "ui-smoke",
				CaptureKind:       "playwright",
				TriggerGlobs:      []string{"web/**"},
				PresentationMode:  "before_after",
				BaselinePolicy:    "base_sha_or_last_green",
				MaxPixelDiffRatio: 0.05,
				OnInfraError:      "block_no_strike",
				DOMInvariants: config.DOMInvariantsSpec{
					NoHorizontalOverflow: true,
					MinTouchTargetPx:     40,
					MinInlineControlPx:   30,
					CheckClippedZeroSize: true,
					OSKNoOcclusion:       true,
					MinWCAGContrast:      4.5,
				},
				VLMSelfInspect:    true,
				MaxVLMImages:      6,
				VLMMaxDimensionPx: 1280,
			},
			ChangedFiles: []string{"web/app.css"},
			Captures: []visual.CaptureInput{
				{
					Viewport:    "412x915",
					BeforeBytes: beforePNG,
					BeforeMIME:  "image/png",
					AfterBytes:  afterPNG,
					AfterMIME:   "image/png",
					DOMMetrics: &visual.DOMMetrics{
						ViewportW: 412,
						ViewportH: 915,
						ScrollW:   412,
						Elements: []visual.DOMElement{
							{Selector: "p.summary", Kind: "text", Rect: visual.DOMRect{X: 8, Y: 8, W: 200, H: 20}, FGHEX: "#f0e6ce", BGHEX: "#1e2326"},
							{Selector: "input.prompt", Kind: "border", Rect: visual.DOMRect{X: 8, Y: 40, W: 240, H: 44}, FGHEX: "#75857d", BGHEX: "#272e33"},
							{Selector: "button.send", Kind: "primary_control", Rect: visual.DOMRect{X: 256, Y: 40, W: 44, H: 44}, FGHEX: "#f0e6ce", BGHEX: "#272e33"},
						},
					},
				},
			},
			ReviewerVision: true,
			Inspector:      vlm,
		},
	})
	if err != nil {
		if cerr := evStore.Close(); cerr != nil {
			t.Errorf("close evStore: %v", cerr)
		}
		t.Fatalf("visual RunChecks: %v", err)
	}
	if evRes.OverallStatus != visual.StatusPassed || vlm.calls.Load() != 1 {
		if cerr := evStore.Close(); cerr != nil {
			t.Errorf("close evStore: %v", cerr)
		}
		t.Fatalf("unexpected visual outcome: status=%s vlmCalls=%d manifest=%+v", evRes.OverallStatus, vlm.calls.Load(), evRes.Manifest)
	}
	if err := evStore.UpsertCheckpoint(context.Background(), db.CheckpointRecord{
		SessionID:          sMCP.ID,
		TurnSeq:            1,
		UserPromptRaw:      "visual gate check",
		ChangedFilesText:   "web/app.css",
		VerificationStatus: "passed",
		CreatedAt:          time.Now().Unix(),
	}); err != nil {
		if cerr := evStore.Close(); cerr != nil {
			t.Errorf("close evStore: %v", cerr)
		}
		t.Fatalf("upsert visual checkpoint: %v", err)
	}
	if err := evRunner.PersistCheckpointEvidence(context.Background(), sMCP.ID, 1, evRes); err != nil {
		if cerr := evStore.Close(); cerr != nil {
			t.Errorf("close evStore: %v", cerr)
		}
		t.Fatalf("persist visual evidence: %v", err)
	}
	if cerr := evStore.Close(); cerr != nil {
		t.Fatalf("close evStore: %v", cerr)
	}

	st, raw = e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/evidence", nil)
	if st != http.StatusOK {
		t.Fatalf("GET evidence status=%d body=%s", st, string(raw))
	}
	var evResp struct {
		VerificationStatus string                    `json:"verification_status"`
		EvidenceBlobHashes []string                  `json:"evidence_blob_hashes"`
		Manifest           visual.EvidenceManifestV2 `json:"manifest"`
	}
	if err := json.Unmarshal(raw, &evResp); err != nil {
		t.Fatalf("decode evidence resp: %v", err)
	}
	if evResp.VerificationStatus != "passed" || evResp.Manifest.SchemaVersion != 2 || len(evResp.EvidenceBlobHashes) < 3 {
		t.Fatalf("unexpected daemon evidence resp: %+v", evResp)
	}
	if len(evResp.Manifest.Checks) != 1 || evResp.Manifest.Checks[0].Status != visual.StatusPassed ||
		len(evResp.Manifest.Checks[0].Captures) != 1 || evResp.Manifest.Checks[0].Captures[0].PixelDiffRatio != 0.01 ||
		evResp.Manifest.Checks[0].Captures[0].DiffBlob == "" ||
		evResp.Manifest.Checks[0].VLMSelfInspection == nil ||
		evResp.Manifest.Checks[0].VLMSelfInspection.Verdict != visual.VerdictPass {
		t.Fatalf("unexpected visual manifest check payload: %+v", evResp.Manifest.Checks)
	}
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for _, h := range evResp.EvidenceBlobHashes {
		if !blobs.IsBareSHA256Hex(h) {
			t.Fatalf("evidence blob hash not bare 64-hex: %q", h)
		}
		bst, hdr, bdata := e2eHTTPGetRaw(t, client, baseURL+"/api/v1/blobs/"+h)
		if bst != http.StatusOK || !bytes.HasPrefix(bdata, pngMagic) {
			t.Fatalf("GET blob %s status=%d len=%d (expected valid PNG)", h, bst, len(bdata))
		}
		if hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
			t.Fatalf("missing security headers on blob %s: %v", h, hdr)
		}
	}

	// 3f. Multi-wave Flow DAG: agent node -> 0-ACP exec node -> completed.
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/flows", map[string]any{
		"primary_project_id": "proj-a",
		"title":              "Wave7 Live E2E DAG",
		"start":              true,
		"nodes": []map[string]any{
			{
				"id":          "n1-agent",
				"kind":        "agent",
				"project_id":  "proj-a",
				"title":       "Agent Wave 1",
				"prompt_spec": "flow agent step complete",
			},
			{
				"id":          "n2-exec",
				"kind":        "exec",
				"project_id":  "proj-a",
				"lock_class":  "light",
				"backend":     "local",
				"title":       "Exec Wave 2 (0 ACP)",
				"prompt_spec": "echo flow-exec-ok",
				"depends_on":  []string{"n1-agent"},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v1/flows status=%d body=%s", st, string(raw))
	}
	var createdFlow struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &createdFlow); err != nil {
		t.Fatalf("decode created flow: %v", err)
	}
	var flowState struct {
		Status string `json:"status"`
		Nodes  []struct {
			ID              string  `json:"id"`
			WaveIndex       int     `json:"wave_index"`
			Status          string  `json:"status"`
			WorkerSessionID *string `json:"worker_session_id"`
			CompletedOrder  *int64  `json:"completed_order"`
		} `json:"nodes"`
	}
	e2eRequireEventually(t, 20*time.Second, "flow run completed", func() bool {
		fst, fraw := e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/flows/"+url.PathEscape(createdFlow.ID), nil)
		if fst != http.StatusOK {
			return false
		}
		if jerr := json.Unmarshal(fraw, &flowState); jerr != nil {
			return false
		}
		return flowState.Status == "completed"
	})
	if len(flowState.Nodes) != 2 {
		t.Fatalf("expected 2 flow nodes, got %+v", flowState.Nodes)
	}
	var n1Order, n2Order int64
	var n1Seen, n2Seen bool
	for _, n := range flowState.Nodes {
		switch n.ID {
		case "n1-agent":
			n1Seen = true
			if n.Status != "done" || n.WaveIndex != 1 || n.WorkerSessionID == nil || *n.WorkerSessionID == "" || n.CompletedOrder == nil {
				t.Fatalf("unexpected n1-agent node: %+v", n)
			}
			n1Order = *n.CompletedOrder
		case "n2-exec":
			n2Seen = true
			if n.Status != "done" || n.WaveIndex != 2 || n.WorkerSessionID != nil || n.CompletedOrder == nil {
				t.Fatalf("unexpected n2-exec node (must use 0 ACP worker): %+v", n)
			}
			n2Order = *n.CompletedOrder
		}
	}
	if !n1Seen || !n2Seen || n1Order >= n2Order {
		t.Fatalf("flow completion order invalid: n1=(%v,%d) n2=(%v,%d)", n1Seen, n1Order, n2Seen, n2Order)
	}

	// 3g. Verify :9119 compat GET /api/status schema: after the Flow DAG completes,
	// only sMCP's single warm worker remains (flow n1-agent, promoted gnSess, and errored
	// sBadHandoff leaked 0 workers). Stopping sMCP drops active_agents to 0 and enables can_update_hermes.
	var compatResp server.CompatStatusResponse
	e2eRequireEventually(t, 10*time.Second, "compat /api/status active_sessions==0 and active_agents==1", func() bool {
		cst, craw := e2eHTTPJSON(t, client, http.MethodGet, compatURL+"/api/status", nil)
		if cst != http.StatusOK {
			return false
		}
		if jerr := json.Unmarshal(craw, &compatResp); jerr != nil {
			return false
		}
		return compatResp.ActiveSessions == 0 && compatResp.ActiveAgents == 1
	})
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sMCP.ID)+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("stop sMCP status=%d body=%s", st, string(raw))
	}
	e2eRequireEventually(t, 10*time.Second, "compat /api/status active_agents==0 after stopping sMCP", func() bool {
		cst, craw := e2eHTTPJSON(t, client, http.MethodGet, compatURL+"/api/status", nil)
		if cst != http.StatusOK {
			return false
		}
		if jerr := json.Unmarshal(craw, &compatResp); jerr != nil {
			return false
		}
		return compatResp.ActiveAgents == 0 && compatResp.ActiveSessions == 0
	})
	st, raw = e2eHTTPJSON(t, client, http.MethodGet, compatURL+"/api/status", nil)
	if st != http.StatusOK {
		t.Fatalf("compat GET /api/status status=%d body=%s", st, string(raw))
	}
	if err := json.Unmarshal(raw, &compatResp); err != nil {
		t.Fatalf("decode compat status: %v", err)
	}
	var compatRaw map[string]any
	if err := json.Unmarshal(raw, &compatRaw); err != nil {
		t.Fatalf("decode compat raw map: %v", err)
	}
	if canUpd, hasCanUpdate := compatRaw["can_update_hermes"].(bool); !hasCanUpdate || !canUpd {
		t.Fatalf("compat /api/status expected can_update_hermes=true: %s", string(raw))
	}
	if compatResp.Overall != "healthy" || compatResp.GatewayState != "running" || compatResp.GatewayBusy ||
		compatResp.GatewayPlatforms["web"].State != "connected" ||
		compatResp.Memory.GatewayRSSMB <= 0 || compatResp.Memory.Pressure != "normal" {
		t.Fatalf("unexpected compat /api/status payload: %+v", compatResp)
	}

	// 4. Verify daemon VmRSS <= 100 MiB (102400 KiB) after completing full E2E workload.
	vmRSSKB, err := e2eReadProcStatusKB(t, daemonCmd.Process.Pid, "VmRSS")
	if err != nil {
		t.Fatalf("read daemon VmRSS: %v", err)
	}
	t.Logf("ace-lab daemon VmRSS after full E2E workload: %d KiB (%.2f MiB)", vmRSSKB, float64(vmRSSKB)/1024.0)
	if vmRSSKB <= 0 || vmRSSKB > 102400 {
		t.Fatalf("daemon VmRSS = %d KiB (%.2f MiB), want 1..102400 KiB (<= 100 MiB)", vmRSSKB, float64(vmRSSKB)/1024.0)
	}

	// 5. 3-stage SIGTERM graceful shutdown: active turn with SIG_IGN(SIGTERM) grandchild tree
	// + pending prompt_queue row -> WS reconnect_hint, exit 0, queue preserved, all PIDs ESRCH.
	pidFile := filepath.Join(tmp, "sigign-e2e.pids")
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions", map[string]any{
		"primary_project_id": "proj-a",
		"title":              "SIGTERM Grandchild Test",
		"role_id":            "implementer",
		"initial_message":    "[FAKE:SPAWN_SIGIGN_GRANDCHILD:" + pidFile + "]",
	})
	if st != http.StatusCreated {
		t.Fatalf("create SIGTERM test session status=%d body=%s", st, string(raw))
	}
	var sShut struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &sShut); err != nil {
		t.Fatalf("decode sShut: %v", err)
	}

	var armedPIDs []int
	e2eRequireEventually(t, 15*time.Second, "SIG_IGN grandchild + great-grandchild armed", func() bool {
		pids, rerr := e2eReadPIDs(pidFile)
		if rerr != nil || len(pids) < 3 {
			return false
		}
		// Grandchild and great-grandchild must both have SIG_IGN(SIGTERM) installed.
		if !e2eHasSigTermIgnored(pids[1]) || !e2eHasSigTermIgnored(pids[2]) {
			return false
		}
		armedPIDs = pids
		return true
	})
	wsCollector.awaitFakeReady(t, sShut.ID, "grandchild_armed", 15*time.Second)

	const queuedContent = "survive-sigterm-queue-item"
	st, raw = e2eHTTPJSON(t, client, http.MethodPost, baseURL+"/api/v1/sessions/"+url.PathEscape(sShut.ID)+"/messages", map[string]any{
		"content":  queuedContent,
		"delivery": "queue",
	})
	if st != http.StatusAccepted {
		t.Fatalf("enqueue pending prompt_queue item status=%d body=%s", st, string(raw))
	}
	var qResp struct {
		QueueID string `json:"queue_id"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(raw, &qResp); err != nil {
		t.Fatalf("decode queue resp: %v", err)
	}
	if qResp.QueueID == "" || qResp.Status != "queued" {
		t.Fatalf("unexpected queue resp: %+v", qResp)
	}

	// Capture latest_seq before SIGTERM and verify WS received 1..latest_seq with zero gaps/dups.
	st, raw = e2eHTTPJSON(t, client, http.MethodGet, baseURL+"/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("bootstrap before SIGTERM status=%d body=%s", st, string(raw))
	}
	var bootResp struct {
		LatestSeq int64 `json:"latest_seq"`
	}
	if err := json.Unmarshal(raw, &bootResp); err != nil {
		t.Fatalf("decode bootstrap resp: %v", err)
	}
	e2eRequireEventually(t, 5*time.Second, "WS stream caught up to pre-shutdown latest_seq", func() bool {
		return wsCollector.hasSeqRange(bootResp.LatestSeq)
	})
	wsCollector.assertGaplessUnique(t, bootResp.LatestSeq)

	// Send SIGTERM to primary daemon.
	if err := daemonCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to daemon pid %d: %v", daemonCmd.Process.Pid, err)
	}

	select {
	case hint := <-wsCollector.reconnect:
		if hint.Type != "reconnect_hint" || hint.RetryMS != 1500 {
			t.Fatalf("unexpected reconnect_hint frame: %+v", hint)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for WS reconnect_hint on SIGTERM (wsErr=%v, stderr=%s)", wsCollector.Err(), daemonStderr.String())
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- waitDaemon()
	}()
	select {
	case werr := <-waitDone:
		if werr != nil {
			t.Fatalf("expected daemon exit 0 on SIGTERM, got %v\nstdout:\n%s\nstderr:\n%s", werr, daemonStdout.String(), daemonStderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for daemon exit after SIGTERM (stderr=%s)", daemonStderr.String())
	}

	// All worker, grandchild, and great-grandchild PIDs must return ESRCH.
	for _, pid := range armedPIDs {
		e2eRequireESRCH(t, pid, 5*time.Second)
	}

	// Verify prompt_queue row and shutdown shadow checkpoint remain intact in core.db via read-only sqlite connection.
	roDB, err := sql.Open("sqlite", "file:"+coreDBPath+"?mode=ro&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		t.Fatalf("open core.db read-only: %v", err)
	}
	defer func() {
		if cerr := roDB.Close(); cerr != nil {
			t.Errorf("close roDB: %v", cerr)
		}
	}()
	var gotMode, gotContent, gotSessID string
	if err := roDB.QueryRow(`SELECT session_id, mode, content FROM prompt_queue WHERE id = ?;`, qResp.QueueID).Scan(&gotSessID, &gotMode, &gotContent); err != nil {
		t.Fatalf("expected pending prompt_queue row %s intact after SIGTERM: %v", qResp.QueueID, err)
	}
	if gotSessID != sShut.ID || gotMode != "queue" || gotContent != queuedContent {
		t.Fatalf("corrupted prompt_queue row after SIGTERM: sess=%q mode=%q content=%q", gotSessID, gotMode, gotContent)
	}
	var shutCPCount int
	if err := roDB.QueryRow(`SELECT COUNT(*) FROM checkpoints WHERE session_id = ?;`, sShut.ID).Scan(&shutCPCount); err != nil {
		t.Fatalf("query shutdown checkpoint for %s: %v", sShut.ID, err)
	}
	if shutCPCount < 1 {
		t.Fatalf("expected Phase 2 shutdown shadow git checkpoint for %s, got %d rows", sShut.ID, shutCPCount)
	}
}
