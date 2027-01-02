package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/swarm"
	"github.com/AttODao/ace-lab/internal/web"
)

func TestCLIBasenameDispatch(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "cfg")
	dataHome := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	if len(filepath.Join(runDir, "ipc.sock")) > mcp.MaxUnixSocketPathLen {
		shortRun, err := os.MkdirTemp("", "ace-cli-run-*")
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

	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	aceLabBin := filepath.Join(binDir, "ace-lab")
	// Build before isolating HOME so Go uses the existing module cache instead of copying read-only files into tmp.
	build := exec.Command("go", "build", "-o", aceLabBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/ace-lab: %v\n%s", err, string(out))
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	aceCtlLink := filepath.Join(binDir, "ace-ctl")
	aceMigLink := filepath.Join(binDir, "ace-migrate")
	if err := os.Symlink(aceLabBin, aceCtlLink); err != nil {
		t.Fatalf("symlink ace-ctl: %v", err)
	}
	if err := os.Symlink(aceLabBin, aceMigLink); err != nil {
		t.Fatalf("symlink ace-migrate: %v", err)
	}

	baseEnv := append(os.Environ(),
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+cfgHome,
		"XDG_DATA_HOME="+dataHome,
		"XDG_RUNTIME_DIR="+runDir,
	)
	runSub := func(bin string, args []string, stdin string, extraEnv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = append(append([]string(nil), baseEnv...), extraEnv...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec %s %v failed: %v", bin, args, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	cfgDir := filepath.Join(cfgHome, "ace-lab")
	dataDir := filepath.Join(dataHome, "ace-lab")

	// 1. init creates files & core.db; second init does NOT overwrite; --force overwrites.
	out, errout, code := runSub(aceLabBin, []string{"init", "--config-dir", cfgDir, "--data-dir", dataDir}, "")
	if code != 0 {
		t.Fatalf("init exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	cfgTOML := filepath.Join(cfgDir, "config.toml")
	coreDB := filepath.Join(dataDir, "db", "core.db")
	if _, err := os.Stat(coreDB); err != nil {
		t.Fatalf("expected core.db created by init: %v", err)
	}
	origCfg, err := os.ReadFile(cfgTOML)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	sentinel := append(append([]byte(nil), origCfg...), []byte("\n# keep-me-marker\n")...)
	if err := os.WriteFile(cfgTOML, sentinel, 0o600); err != nil {
		t.Fatalf("modify config.toml: %v", err)
	}
	_, _, code = runSub(aceLabBin, []string{"init", "--config-dir", cfgDir, "--data-dir", dataDir}, "")
	if code != 0 {
		t.Fatalf("second init exit=%d", code)
	}
	afterSecond, err := os.ReadFile(cfgTOML)
	if err != nil || !strings.Contains(string(afterSecond), "# keep-me-marker") {
		t.Fatalf("second init overwrote config.toml without --force")
	}
	_, _, code = runSub(aceLabBin, []string{"init", "--config-dir", cfgDir, "--data-dir", dataDir, "--force"}, "")
	if code != 0 {
		t.Fatalf("forced init exit=%d", code)
	}
	afterForce, err := os.ReadFile(cfgTOML)
	if err != nil || strings.Contains(string(afterForce), "# keep-me-marker") {
		t.Fatalf("init --force failed to overwrite config.toml")
	}

	// 2. check-config: passes valid; fails (exit 1) on unknown TOML key, invalid --project-toml,
	// and knowledge budget/stale-term violations inside KnowledgeDir.
	out, errout, code = runSub(aceLabBin, []string{"check-config", "--config-dir", cfgDir}, "")
	if code != 0 || !strings.Contains(out, "OK:") {
		t.Fatalf("check-config exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	badCfgDir := filepath.Join(tmp, "bad-cfg")
	if err := os.MkdirAll(badCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir badCfgDir: %v", err)
	}
	for _, rel := range []string{"config.toml", "engines.toml", "routing.toml"} {
		b, rerr := os.ReadFile(filepath.Join(cfgDir, rel))
		if rerr != nil {
			t.Fatalf("read %s: %v", rel, rerr)
		}
		if werr := os.WriteFile(filepath.Join(badCfgDir, rel), b, 0o600); werr != nil {
			t.Fatalf("write %s: %v", rel, werr)
		}
	}
	if err := exec.Command("cp", "-r", filepath.Join(cfgDir, "models"), filepath.Join(badCfgDir, "models")).Run(); err != nil {
		t.Fatalf("copy models: %v", err)
	}
	origBadCfg, err := os.ReadFile(filepath.Join(badCfgDir, "config.toml"))
	if err != nil {
		t.Fatalf("read bad config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badCfgDir, "config.toml"), append(origBadCfg, []byte("\nunknown_bogus_key = 123\n")...), 0o600); err != nil {
		t.Fatalf("write unknown key config: %v", err)
	}
	_, _, code = runSub(aceLabBin, []string{"check-config", "--config-dir", badCfgDir}, "")
	if code != 1 {
		t.Fatalf("check-config unknown key exit=%d want 1", code)
	}

	badProjTOML := filepath.Join(tmp, "bad-project.toml")
	if err := os.WriteFile(badProjTOML, []byte("typo_key = true\n"), 0o600); err != nil {
		t.Fatalf("write bad project.toml: %v", err)
	}
	_, _, code = runSub(aceLabBin, []string{"check-config", "--config-dir", cfgDir, "--project-toml", badProjTOML}, "")
	if code != 1 {
		t.Fatalf("check-config bad --project-toml exit=%d want 1", code)
	}

	knowCfgDir := filepath.Join(tmp, "know-cfg")
	knowDataDir := filepath.Join(tmp, "know-data")
	_, _, code = runSub(aceLabBin, []string{"init", "--config-dir", knowCfgDir, "--data-dir", knowDataDir}, "")
	if code != 0 {
		t.Fatalf("init knowCfgDir exit=%d", code)
	}
	knowDir := filepath.Join(tmp, "knowledge-viol")
	if err := os.MkdirAll(knowDir, 0o700); err != nil {
		t.Fatalf("mkdir knowDir: %v", err)
	}
	// Exceed 800-token OWNER_PROFILE.md budget inside KnowledgeDir + include stale term.
	if err := os.WriteFile(filepath.Join(knowDir, "OWNER_PROFILE.md"), []byte(strings.Repeat("forbidden_stale word ", 1000)), 0o600); err != nil {
		t.Fatalf("write OWNER_PROFILE.md: %v", err)
	}
	kCfgBytes, err := os.ReadFile(filepath.Join(knowCfgDir, "config.toml"))
	if err != nil {
		t.Fatalf("read know config: %v", err)
	}
	var kFiltered []string
	for _, line := range strings.Split(string(kCfgBytes), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "knowledge_dir") || strings.HasPrefix(trim, "stale_terms") {
			continue
		}
		kFiltered = append(kFiltered, line)
	}
	updatedKCfg := "knowledge_dir = \"" + knowDir + "\"\nstale_terms = [\"forbidden_stale\"]\n" + strings.Join(kFiltered, "\n")
	if err := os.WriteFile(filepath.Join(knowCfgDir, "config.toml"), []byte(updatedKCfg), 0o600); err != nil {
		t.Fatalf("rewrite know config: %v", err)
	}
	_, errout, code = runSub(aceLabBin, []string{"check-config", "--config-dir", knowCfgDir}, "")
	if code != 1 || !strings.Contains(errout, "OWNER_PROFILE.md") {
		t.Fatalf("check-config knowledge violation exit=%d want 1 stderr=%s", code, errout)
	}

	// Negative test: writable 0644 file inside <configDir>/vendor-skills/ must fail check-config with exit 1
	// even when knowledge_dir / vendor_skills_dir point to a separate dataDir.
	vsCfgDir := filepath.Join(tmp, "vs-cfg")
	vsDataDir := filepath.Join(tmp, "vs-data")
	_, _, code = runSub(aceLabBin, []string{"init", "--config-dir", vsCfgDir, "--data-dir", vsDataDir}, "")
	if code != 0 {
		t.Fatalf("init vsCfgDir exit=%d", code)
	}
	vsCfgBytes, err := os.ReadFile(filepath.Join(vsCfgDir, "config.toml"))
	if err != nil {
		t.Fatalf("read vs config: %v", err)
	}
	var vsFiltered []string
	for _, line := range strings.Split(string(vsCfgBytes), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "data_dir") || strings.HasPrefix(trim, "knowledge_dir") || strings.HasPrefix(trim, "vendor_skills_dir") {
			continue
		}
		vsFiltered = append(vsFiltered, line)
	}
	vsKnowDir := filepath.Join(vsDataDir, "knowledge")
	vsOtherVendorDir := filepath.Join(vsKnowDir, "vendor-skills")
	if err := os.MkdirAll(vsOtherVendorDir, 0o700); err != nil {
		t.Fatalf("mkdir vsOtherVendorDir: %v", err)
	}
	updatedVSCfg := "data_dir = \"" + vsDataDir + "\"\nknowledge_dir = \"" + vsKnowDir + "\"\nvendor_skills_dir = \"" + vsOtherVendorDir + "\"\n" + strings.Join(vsFiltered, "\n")
	if err := os.WriteFile(filepath.Join(vsCfgDir, "config.toml"), []byte(updatedVSCfg), 0o600); err != nil {
		t.Fatalf("rewrite vs config: %v", err)
	}
	cfgVendorDir := filepath.Join(vsCfgDir, "vendor-skills")
	if err := os.MkdirAll(cfgVendorDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgVendorDir: %v", err)
	}
	cfgVendorFile := filepath.Join(cfgVendorDir, "leaky.md")
	if err := os.WriteFile(cfgVendorFile, []byte("# vendor skill\n"), 0o644); err != nil {
		t.Fatalf("write cfgVendorFile: %v", err)
	}
	if err := os.Chmod(cfgVendorFile, 0o644); err != nil {
		t.Fatalf("chmod cfgVendorFile 0644: %v", err)
	}
	_, errout, code = runSub(aceLabBin, []string{"check-config", "--config-dir", vsCfgDir}, "")
	if code != 1 || !strings.Contains(errout, "vendor-skills") {
		t.Fatalf("check-config writable <configDir>/vendor-skills exit=%d want 1 stderr=%s", code, errout)
	}
	if err := os.Chmod(cfgVendorFile, 0o444); err != nil {
		t.Fatalf("chmod cfgVendorFile 0444: %v", err)
	}
	out, errout, code = runSub(aceLabBin, []string{"check-config", "--config-dir", vsCfgDir}, "")
	if code != 0 || !strings.Contains(out, "OK:") {
		t.Fatalf("check-config read-only <configDir>/vendor-skills exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 3. ace-lab daemon rejects second instance on leader.lock and shuts down cleanly on SIGTERM.
	daemonCfgDir := filepath.Join(tmp, "daemon-cfg")
	daemonDataDir := filepath.Join(tmp, "daemon-data")
	_, _, code = runSub(aceLabBin, []string{"init", "--config-dir", daemonCfgDir, "--data-dir", daemonDataDir}, "")
	if code != 0 {
		t.Fatalf("init daemon cfg exit=%d", code)
	}
	daemonCfg := "data_dir = \"" + daemonDataDir + "\"\nruntime_dir = \"" + runDir + "\"\nlisten_addr = \"127.0.0.1:0\"\ngrace_seconds = 2\n"
	dOrig, err := os.ReadFile(filepath.Join(daemonCfgDir, "config.toml"))
	if err != nil {
		t.Fatalf("read daemon config: %v", err)
	}
	var filtered []string
	for _, line := range strings.Split(string(dOrig), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "data_dir") || strings.HasPrefix(trim, "runtime_dir") || strings.HasPrefix(trim, "listen_addr") || strings.HasPrefix(trim, "grace_seconds") {
			continue
		}
		filtered = append(filtered, line)
	}
	if err := os.WriteFile(filepath.Join(daemonCfgDir, "config.toml"), []byte(daemonCfg+strings.Join(filtered, "\n")), 0o600); err != nil {
		t.Fatalf("write daemon config: %v", err)
	}

	dCmd := exec.Command(aceLabBin, "daemon", "--config-dir", daemonCfgDir)
	dCmd.Env = baseEnv
	dStdout, err := dCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("daemon stdout pipe: %v", err)
	}
	var dStderr bytes.Buffer
	dCmd.Stderr = &dStderr
	if err := dCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	readyLineCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(dStdout)
		if sc.Scan() {
			readyLineCh <- sc.Text()
		}
	}()
	select {
	case line := <-readyLineCh:
		if !strings.Contains(line, "listening on") {
			t.Fatalf("unexpected daemon startup line: %s", line)
		}
	case <-time.After(10 * time.Second):
		if kerr := dCmd.Process.Kill(); kerr != nil {
			t.Logf("kill daemon: %v", kerr)
		}
		t.Fatalf("timed out waiting for daemon startup; stderr=%s", dStderr.String())
	}

	// Second daemon must fail non-zero due to leader.lock contention.
	_, d2Err, d2Code := runSub(aceLabBin, []string{"daemon", "--config-dir", daemonCfgDir}, "")
	if d2Code == 0 {
		t.Fatalf("expected second daemon instance to fail on leader.lock, exited 0")
	}
	if !strings.Contains(strings.ToLower(d2Err), "leader") && !strings.Contains(strings.ToLower(d2Err), "lock") {
		t.Fatalf("unexpected second daemon stderr: %s", d2Err)
	}

	// SIGTERM primary daemon -> clean exit 0.
	if err := dCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM daemon: %v", err)
	}
	if err := dCmd.Wait(); err != nil {
		t.Fatalf("daemon SIGTERM wait err=%v stderr=%s", err, dStderr.String())
	}

	// 4. ace-ctl status via mock HTTP server.
	statusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/bootstrap" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"latest_seq":7,"projects":[]}`)); err != nil {
			t.Errorf("write mock bootstrap: %v", err)
		}
	}))
	defer statusSrv.Close()
	out, errout, code = runSub(aceCtlLink, []string{"status", "--addr", statusSrv.URL}, "")
	if code != 0 || !strings.Contains(out, `"latest_seq":7`) {
		t.Fatalf("ace-ctl status exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 5. ace-ctl flow run defaults start=true when omitted.
	var receivedFlow map[string]any
	flowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/flows" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&receivedFlow); err != nil {
			t.Errorf("decode flow run body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"id":"fr-1"}`)); err != nil {
			t.Errorf("write flow resp: %v", err)
		}
	}))
	defer flowSrv.Close()
	flowFile := filepath.Join(tmp, "flow.json")
	if err := os.WriteFile(flowFile, []byte(`{"title":"f","nodes":[{"id":"n1","kind":"exec","prompt_spec":"echo ok"}]}`), 0o600); err != nil {
		t.Fatalf("write flow.json: %v", err)
	}
	_, errout, code = runSub(aceCtlLink, []string{"flow", "run", "--addr", flowSrv.URL, "--file", flowFile}, "")
	if code != 0 || receivedFlow["start"] != true {
		t.Fatalf("ctl flow run exit=%d start=%v stderr=%s", code, receivedFlow["start"], errout)
	}

	// 6. ace-ctl fts rebuild.
	out, errout, code = runSub(aceCtlLink, []string{"fts", "rebuild", "--data-dir", dataDir}, "")
	if code != 0 || !strings.Contains(out, "FTS5 rebuilt") {
		t.Fatalf("ace-ctl fts rebuild exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 7. ace-ctl engine-audit (passes valid).
	out, errout, code = runSub(aceCtlLink, []string{"engine-audit", "--config-dir", cfgDir}, "")
	if code != 0 {
		t.Fatalf("ace-ctl engine-audit exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	var audit map[string]acp.EngineAuditReport
	if err := json.Unmarshal([]byte(out), &audit); err != nil {
		t.Fatalf("decode engine-audit JSON: %v; raw=%s", err, out)
	}
	for _, role := range []string{"architect", "implementer", "reviewer", "fast"} {
		rep, ok := audit[role]
		if !ok || !rep.Passed {
			t.Fatalf("role %q audit missing or failed: %+v", role, rep)
		}
	}

	// 8. ace-ctl pre-invocation-hook, post-invocation-hook, and stop-hook drain sidecar-locked steer queue.
	steerDir := filepath.Join(runDir, "steer")
	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-sid-1", "focus on tests"); err != nil {
		t.Fatalf("EnqueueSteer: %v", err)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || !strings.Contains(out, "[User mid-turn steer]: focus on tests") || strings.Contains(out, "terminationBehavior") {
		t.Fatalf("pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("second pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-sid-1", "post steer check"); err != nil {
		t.Fatalf("EnqueueSteer post: %v", err)
	}
	out, errout, code = runSub(aceCtlLink, []string{"post-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || !strings.Contains(out, "[User mid-turn steer]: post steer check") || !strings.Contains(out, `"terminationBehavior":"force_continue"`) {
		t.Fatalf("post-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceCtlLink, []string{"post-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("second post-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-sid-1", "stop steer check"); err != nil {
		t.Fatalf("EnqueueSteer stop: %v", err)
	}
	out, errout, code = runSub(aceCtlLink, []string{"stop-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || !strings.Contains(out, `"decision":"continue"`) || !strings.Contains(out, "[User mid-turn steer]: stop steer check") {
		t.Fatalf("stop-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceCtlLink, []string{"stop-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("second stop-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 9. ace-ctl pre-tool-use-hook + ace-ctl mcp-stdio round-trip over Unix ipc.sock.
	out, errout, code = runSub(aceCtlLink, []string{"pre-tool-use-hook"}, `{"tool":"bash"}`)
	if code != 0 || !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("pre-tool-use-hook fail-closed exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	sockDir, err := os.MkdirTemp("", "ace-ipc-*")
	if err != nil {
		t.Fatalf("mkdtemp sockDir: %v", err)
	}
	defer func() {
		if rerr := os.RemoveAll(sockDir); rerr != nil {
			t.Errorf("remove sockDir: %v", rerr)
		}
	}()
	sockPath := filepath.Join(sockDir, "ipc.sock")
	ipcLn, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	broker := policy.NewBroker(nil)
	mcpSrv := mcp.NewServer(nil, nil, broker)
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := mcpSrv.RegisterSession("sess-1", tok, &mcp.SessionState{
		Policy: policy.SessionContext{SessionID: "sess-1", Mode: "act"},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /internal/ipc/mcp", mcpSrv.NewIPCHandler())
	mux.HandleFunc("POST /internal/ipc/pre-tool-use", acp.NewPreToolUseIPCHandlerWithPolicy(mcpSrv, func(sid string) (acp.PreToolUsePolicy, bool) {
		if sid != "sess-1" {
			return acp.PreToolUsePolicy{}, false
		}
		return acp.PreToolUsePolicy{
			Session:              policy.SessionContext{SessionID: "sess-1", Mode: "act"},
			NativeShellDenyFatal: true,
		}, true
	}))
	ipcSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if serr := ipcSrv.Serve(ipcLn); serr != nil && serr != http.ErrServerClosed {
			t.Logf("ipcSrv serve: %v", serr)
		}
	}()
	defer func() {
		if cerr := ipcSrv.Close(); cerr != nil {
			t.Errorf("close ipcSrv: %v", cerr)
		}
	}()

	hookEnv := []string{
		"ACE_LAB_IPC_SOCK=" + sockPath,
		"ACE_LAB_IPC_TOKEN=" + tok,
		"ACE_LAB_SESSION_ID=sess-1",
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-tool-use-hook"}, `{"tool":"bash"}`, hookEnv...)
	if code != 0 || !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("pre-tool-use-hook bash deny exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-tool-use-hook"}, `{"tool":"ace_shell"}`, hookEnv...)
	if code != 0 || !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("pre-tool-use-hook ace_shell allow exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	mcpIn := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{}}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\",\"params\":{}}\n"
	out, errout, code = runSub(aceCtlLink, []string{"mcp-stdio", "--session", "sess-1"}, mcpIn, hookEnv...)
	if code != 0 || !strings.Contains(out, `"protocolVersion"`) || !strings.Contains(out, `"ace_read"`) {
		t.Fatalf("mcp-stdio round-trip failed: exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 10. ace-migrate symlink dispatch (0 args exits 1; --help exits 0).
	_, errout, code = runSub(aceMigLink, nil, "")
	if code != 1 || !strings.Contains(errout, "import-hermes") {
		t.Fatalf("ace-migrate (0 args) exit=%d stderr=%s, want exit=1", code, errout)
	}
	out, errout, code = runSub(aceMigLink, []string{"import-hermes", "--help"}, "")
	if code != 0 || !strings.Contains(out, "import-hermes") {
		t.Fatalf("ace-migrate import-hermes --help exit=%d stdout=%s stderr=%s", code, out, errout)
	}
}

const fakeACPSource = `package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type rpcMsg struct {
	JSONRPC string          ` + "`json:\"jsonrpc\"`" + `
	ID      json.RawMessage ` + "`json:\"id,omitempty\"`" + `
	Method  string          ` + "`json:\"method,omitempty\"`" + `
	Params  json.RawMessage ` + "`json:\"params,omitempty\"`" + `
}

type envPair struct {
	Name  string ` + "`json:\"name\"`" + `
	Value string ` + "`json:\"value\"`" + `
}

type mcpSrv struct {
	Name    string    ` + "`json:\"name\"`" + `
	Command string    ` + "`json:\"command\"`" + `
	Args    []string  ` + "`json:\"args\"`" + `
	Env     []envPair ` + "`json:\"env\"`" + `
}

func writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

func runMCPRead(srv mcpSrv, target string) error {
	cmd := exec.Command(srv.Command, srv.Args...)
	env := append([]string(nil), os.Environ()...)
	for _, p := range srv.Env {
		env = append(env, p.Name+"="+p.Value)
	}
	cmd.Env = env
	req1 := ` + "`{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{}}\n`" + `
	callArgs, err := json.Marshal(map[string]any{
		"name":      "ace_read",
		"arguments": map[string]any{"path": target, "mode": "raw"},
	})
	if err != nil {
		return err
	}
	req2 := fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":%s}\n", string(callArgs))
	cmd.Stdin = strings.NewReader(req1 + req2)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mcp-stdio run: %w stderr=%s", err, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		return fmt.Errorf("expected 2 MCP responses, got %d: %s", len(lines), out.String())
	}
	var resp struct {
		Result struct {
			IsError bool ` + "`json:\"isError\"`" + `
			Content []struct {
				Text string ` + "`json:\"text\"`" + `
			} ` + "`json:\"content\"`" + `
		} ` + "`json:\"result\"`" + `
		Error *struct {
			Message string ` + "`json:\"message\"`" + `
		} ` + "`json:\"error\"`" + `
	}
	if err := json.Unmarshal([]byte(lines[1]), &resp); err != nil {
		return fmt.Errorf("decode MCP response: %w raw=%s", err, lines[1])
	}
	if resp.Error != nil {
		return fmt.Errorf("MCP error: %s", resp.Error.Message)
	}
	if resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, "cas:sha256:") {
		return fmt.Errorf("expected spilled cas:sha256 response, got isError=%v content=%+v", resp.Result.IsError, resp.Result.Content)
	}
	return nil
}

func main() {
	var aceSrv mcpSrv
	var cwd string
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var msg rpcMsg
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			fmt.Fprintf(os.Stderr, "fake-acp decode: %v\n", err)
			os.Exit(1)
		}
		switch msg.Method {
		case "initialize":
			if err := writeJSON(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1}}); err != nil {
				os.Exit(1)
			}
		case "session/new":
			var p struct {
				Cwd        string   ` + "`json:\"cwd\"`" + `
				MCPServers []mcpSrv ` + "`json:\"mcpServers\"`" + `
			}
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				fmt.Fprintf(os.Stderr, "fake-acp session/new decode: %v\n", err)
				os.Exit(1)
			}
			cwd = p.Cwd
			for _, s := range p.MCPServers {
				if s.Name == "ace" {
					aceSrv = s
				}
			}
			if err := writeJSON(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "fake-acp-sess-1"}}); err != nil {
				os.Exit(1)
			}
		case "session/prompt":
			for _, e := range aceSrv.Env {
				if e.Name == "ACE_LAB_IPC_SOCK" {
					if rec := os.Getenv("FAKE_ACP_RECORD_SOCK_FILE"); rec != "" {
						if err := os.WriteFile(rec, []byte(e.Value), 0o600); err != nil {
							fmt.Fprintf(os.Stderr, "record sock: %v\n", err)
							os.Exit(1)
						}
					}
				}
			}
			if rec := os.Getenv("FAKE_ACP_RECORD_CWD_FILE"); rec != "" {
				if err := os.WriteFile(rec, []byte(cwd), 0o600); err != nil {
					fmt.Fprintf(os.Stderr, "record cwd: %v\n", err)
					os.Exit(1)
				}
			}
			if os.Getenv("FAKE_ACP_CREATE_AND_SPILL") == "1" {
				bigPath := filepath.Join(cwd, "big.txt")
				if err := os.WriteFile(bigPath, []byte(strings.Repeat("spill-line-0123456789\n", 1000)), 0o600); err != nil {
					fmt.Fprintf(os.Stderr, "write big.txt: %v\n", err)
					os.Exit(1)
				}
				if err := runMCPRead(aceSrv, bigPath); err != nil {
					if werr := writeJSON(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32000, "message": err.Error()}}); werr != nil {
						os.Exit(1)
					}
					continue
				}
			}
			replyText := "fake-acp-ok"
			if rf := os.Getenv("FAKE_ACP_REPLY_FILE"); rf != "" {
				b, err := os.ReadFile(rf)
				if err != nil {
					fmt.Fprintf(os.Stderr, "read reply file: %v\n", err)
					os.Exit(1)
				}
				replyText = string(b)
			}
			if err := writeJSON(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"stopReason": "end_turn", "text": replyText}}); err != nil {
				os.Exit(1)
			}
		case "session/cancel":
		}
	}
}
`

func buildFakeACPBinary(t *testing.T, dir string) string {
	t.Helper()
	srcPath := filepath.Join(dir, "fake_acp.go")
	binPath := filepath.Join(dir, "fake-acp")
	if err := os.WriteFile(srcPath, []byte(fakeACPSource), 0o600); err != nil {
		t.Fatalf("write fake_acp.go: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", binPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake-acp: %v\n%s", err, string(out))
	}
	return binPath
}

func makeShortRunDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ace-run-*")
	if err != nil {
		t.Fatalf("mkdtemp short runDir: %v", err)
	}
	t.Cleanup(func() {
		if rerr := os.RemoveAll(d); rerr != nil {
			t.Errorf("remove short runDir: %v", rerr)
		}
	})
	return d
}

func writeTestACPConfig(t *testing.T, aceLabBin, cfgDir, dataDir, runDir, fakeBin string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	initCmd := exec.Command(aceLabBin, "init", "--config-dir", cfgDir, "--data-dir", dataDir)
	initCmd.Stdout = &stdout
	initCmd.Stderr = &stderr
	if err := initCmd.Run(); err != nil {
		t.Fatalf("init config: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	origCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	var filtered []string
	inQuota := false
	for _, line := range strings.Split(string(origCfg), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") {
			inQuota = (trim == "[quota]")
		}
		if strings.HasPrefix(trim, "data_dir") || strings.HasPrefix(trim, "runtime_dir") {
			continue
		}
		if inQuota && strings.HasPrefix(trim, "mode") {
			filtered = append(filtered, `mode = "unlimited"`)
			continue
		}
		filtered = append(filtered, line)
	}
	newCfg := "data_dir = \"" + dataDir + "\"\nruntime_dir = \"" + runDir + "\"\n" + strings.Join(filtered, "\n")
	if err := os.WriteFile(cfgPath, []byte(newCfg), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	enginesTOML := `[engines.opencode-acp]
command = "` + fakeBin + `"
args = []
unlimited_quota = true
request_permission = false
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = false

[engines.agy-acp]
command = "` + fakeBin + `"
args = []
unlimited_quota = true
request_permission = false
native_shell_deny_fatal = true
supports_mid_turn_steer = true
supports_session_load = true
supports_session_fork = true
supports_system_prompt_append = true
supports_pre_tool_use_hook = true
supports_native_tool_disable = false

[engines.local-acp]
command = "` + fakeBin + `"
args = []
unlimited_quota = true
request_permission = false
native_shell_deny_fatal = false
supports_mid_turn_steer = false
supports_session_load = false
supports_session_fork = false
supports_system_prompt_append = false
supports_pre_tool_use_hook = false
supports_native_tool_disable = true
`
	if err := os.WriteFile(filepath.Join(cfgDir, "engines.toml"), []byte(enginesTOML), 0o600); err != nil {
		t.Fatalf("write engines.toml: %v", err)
	}
}

func TestCtlACPRunEphemeralIPCAndSpill(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	aceLabBin := filepath.Join(binDir, "ace-lab")
	if out, err := exec.Command("go", "build", "-o", aceLabBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build ace-lab: %v\n%s", err, string(out))
	}
	aceCtlLink := filepath.Join(binDir, "ace-ctl")
	if err := os.Symlink(aceLabBin, aceCtlLink); err != nil {
		t.Fatalf("symlink ace-ctl: %v", err)
	}
	fakeBin := buildFakeACPBinary(t, tmp)

	// 1. Direct mode (--archive=false): uses ephemeral IPC socket (even with long TMPDIR),
	// leaves an existing <runtime_dir>/ipc.sock untouched, and spills > 16 KiB tool output without blobs dir.
	t.Run("direct_ephemeral_ipc_preserves_daemon_sock_and_spills", func(t *testing.T) {
		homeDir := filepath.Join(tmp, "home1")
		cfgDir := filepath.Join(tmp, "cfg1")
		dataDir := filepath.Join(tmp, "data1")
		workDir := filepath.Join(tmp, "work1")
		longTmp := filepath.Join(tmp, strings.Repeat("t", 110))
		runDir := makeShortRunDir(t)
		for _, d := range []string{homeDir, workDir, longTmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		writeTestACPConfig(t, aceLabBin, cfgDir, dataDir, runDir, fakeBin)
		// Remove blobs dir to prove direct mode creates a usable ephemeral blobs store.
		if err := os.RemoveAll(filepath.Join(dataDir, "blobs")); err != nil {
			t.Fatalf("remove blobs dir: %v", err)
		}

		// Simulate a live ace-lab daemon holding <runtime_dir>/ipc.sock.
		daemonSock := filepath.Join(runDir, "ipc.sock")
		daemonLn, err := mcp.ListenUnixIPC(daemonSock)
		if err != nil {
			t.Fatalf("ListenUnixIPC daemonSock: %v", err)
		}
		daemonMux := http.NewServeMux()
		daemonMux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
			if _, werr := w.Write([]byte("daemon-alive")); werr != nil {
				t.Errorf("write ping response: %v", werr)
			}
		})
		daemonSrv := &http.Server{Handler: daemonMux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if serr := daemonSrv.Serve(daemonLn); serr != nil && serr != http.ErrServerClosed {
				t.Logf("daemonSrv serve: %v", serr)
			}
		}()
		t.Cleanup(func() {
			if cerr := daemonSrv.Close(); cerr != nil {
				t.Errorf("close daemonSrv: %v", cerr)
			}
		})
		beforeInfo, err := os.Stat(daemonSock)
		if err != nil {
			t.Fatalf("stat daemonSock before: %v", err)
		}
		beforeStat, ok := beforeInfo.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("expected *syscall.Stat_t, got %T", beforeInfo.Sys())
		}

		sockRecord := filepath.Join(tmp, "recorded-sock.txt")
		cmd := exec.Command(aceCtlLink, "acp-run", "--config-dir", cfgDir, "--role", "fast", "--prompt", "test spill")
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"HOME="+homeDir,
			"TMPDIR="+longTmp,
			"FAKE_ACP_RECORD_SOCK_FILE="+sockRecord,
			"FAKE_ACP_CREATE_AND_SPILL=1",
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ctl acp-run failed: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		var res struct {
			Archived bool   `json:"archived"`
			Text     string `json:"text"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("decode acp-run JSON: %v raw=%s", err, stdout.String())
		}
		if res.Archived || res.Text != "fake-acp-ok" {
			t.Fatalf("unexpected acp-run result: %+v", res)
		}

		recordedBytes, err := os.ReadFile(sockRecord)
		if err != nil {
			t.Fatalf("read recorded sock: %v", err)
		}
		recordedSock := strings.TrimSpace(string(recordedBytes))
		if recordedSock == "" || recordedSock == daemonSock {
			t.Fatalf("ctl acp-run used %q, must be distinct ephemeral socket != %q", recordedSock, daemonSock)
		}
		if len(recordedSock) > mcp.MaxUnixSocketPathLen {
			t.Fatalf("recorded ephemeral sock %q len=%d > %d", recordedSock, len(recordedSock), mcp.MaxUnixSocketPathLen)
		}
		if _, err := os.Stat(filepath.Dir(recordedSock)); !os.IsNotExist(err) {
			t.Fatalf("ephemeral socket dir %s should be removed on teardown, err=%v", filepath.Dir(recordedSock), err)
		}

		afterInfo, err := os.Stat(daemonSock)
		if err != nil {
			t.Fatalf("daemonSock missing after ctl acp-run: %v", err)
		}
		afterStat, ok := afterInfo.Sys().(*syscall.Stat_t)
		if !ok || afterStat.Dev != beforeStat.Dev || afterStat.Ino != beforeStat.Ino {
			t.Fatalf("daemonSock inode changed: before=%+v after=%+v", beforeStat, afterInfo.Sys())
		}
		unixClient := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", daemonSock)
				},
			},
		}
		resp, err := unixClient.Get("http://unix/ping")
		if err != nil {
			t.Fatalf("daemonSock ping failed after ctl acp-run: %v", err)
		}
		body, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close ping body: rerr=%v cerr=%v", rerr, cerr)
		}
		if string(body) != "daemon-alive" {
			t.Fatalf("ping body = %q, want daemon-alive", string(body))
		}
	})

	// 2. Direct mode (--archive=true): > 16 KiB UTF-8 prompt + assistant text spill cleanly to CAS
	// with rune-safe truncation <= db.MaxEventSummaryBytes, and > 16 KiB MCP spill succeeds.
	t.Run("direct_archive_spills_large_utf8_prompt_and_reply", func(t *testing.T) {
		homeDir := filepath.Join(tmp, "home2")
		cfgDir := filepath.Join(tmp, "cfg2")
		dataDir := filepath.Join(tmp, "data2")
		workDir := filepath.Join(tmp, "work2")
		runDir := makeShortRunDir(t)
		for _, d := range []string{homeDir, workDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		writeTestACPConfig(t, aceLabBin, cfgDir, dataDir, runDir, fakeBin)

		// Each CJK rune is 3 UTF-8 bytes; 6000 runes = 18000 bytes (> 16384 and not aligned to 16384).
		bigPrompt := strings.Repeat("あ", 6000)
		bigReply := strings.Repeat("漢", 6100)
		replyFile := filepath.Join(tmp, "big-reply.txt")
		if err := os.WriteFile(replyFile, []byte(bigReply), 0o600); err != nil {
			t.Fatalf("write replyFile: %v", err)
		}
		cmd := exec.Command(aceCtlLink, "acp-run", "--config-dir", cfgDir, "--role", "fast", "--archive", "--prompt", bigPrompt)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"HOME="+homeDir,
			"FAKE_ACP_CREATE_AND_SPILL=1",
			"FAKE_ACP_REPLY_FILE="+replyFile,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ctl acp-run --archive failed: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		var res struct {
			SessionID string `json:"session_id"`
			Archived  bool   `json:"archived"`
			Text      string `json:"text"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("decode archived acp-run JSON: %v raw=%s", err, stdout.String())
		}
		if !res.Archived || res.SessionID == "" || res.Text != bigReply {
			t.Fatalf("unexpected archived result: id=%q archived=%v textLen=%d", res.SessionID, res.Archived, len(res.Text))
		}

		blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			t.Fatalf("open blobs: %v", err)
		}
		store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), blobStore)
		if err != nil {
			t.Fatalf("open core.db: %v", err)
		}
		defer func() {
			if cerr := store.Close(); cerr != nil {
				t.Errorf("close core.db: %v", cerr)
			}
		}()
		var attn string
		if err := store.Reader().QueryRow(`SELECT attention_state FROM sessions WHERE id = ?;`, res.SessionID).Scan(&attn); err != nil {
			t.Fatalf("query session attention_state: %v", err)
		}
		if attn != "archived" {
			t.Fatalf("attention_state = %q, want archived", attn)
		}
		verifyEventBlob := func(kind, wantFull string) {
			t.Helper()
			var summary, sha string
			if err := store.Reader().QueryRow(`SELECT summary_text, COALESCE(payload_blob_sha256, '') FROM events WHERE session_id = ? AND kind = ? ORDER BY seq ASC LIMIT 1;`, res.SessionID, kind).Scan(&summary, &sha); err != nil {
				t.Fatalf("query %s event: %v", kind, err)
			}
			if len(summary) > db.MaxEventSummaryBytes || !utf8.ValidString(summary) {
				t.Fatalf("%s summary invalid: len=%d validUTF8=%v", kind, len(summary), utf8.ValidString(summary))
			}
			if sha == "" {
				t.Fatalf("%s missing payload_blob_sha256", kind)
			}
			var relPath, comp string
			if err := store.Reader().QueryRow(`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`, sha).Scan(&relPath, &comp); err != nil {
				t.Fatalf("query %s attachment %s: %v", kind, sha, err)
			}
			gotFull, gerr := blobStore.Get(relPath, comp)
			if gerr != nil {
				t.Fatalf("get %s blob %s (%s): %v", kind, sha, relPath, gerr)
			}
			if string(gotFull) != wantFull {
				t.Fatalf("%s blob len=%d, want %d", kind, len(gotFull), len(wantFull))
			}
		}
		verifyEventBlob("user_message", bigPrompt)
		verifyEventBlob("assistant_message", bigReply)
		var toolSpillSHA string
		if err := store.Reader().QueryRow(`SELECT COALESCE(payload_blob_sha256, '') FROM events WHERE session_id = ? AND kind = 'tool_group' LIMIT 1;`, res.SessionID).Scan(&toolSpillSHA); err != nil {
			t.Fatalf("query tool_group spill event: %v", err)
		}
		if toolSpillSHA == "" {
			t.Fatalf("expected tool_group spill blob SHA")
		}
	})

	// 3. Remote mode (--addr --archive): prints final PATCH archived session JSON rather than initial running payload.
	t.Run("remote_addr_archive_prints_final_json", func(t *testing.T) {
		var patchSeen bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions":
				if _, err := w.Write([]byte(`{"id":"sess-remote-1","attention_state":"running"}`)); err != nil {
					t.Errorf("write POST response: %v", err)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sessions/sess-remote-1":
				if _, err := w.Write([]byte(`{"session":{"id":"sess-remote-1","attention_state":"idle"}}`)); err != nil {
					t.Errorf("write GET response: %v", err)
				}
			case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/sessions/sess-remote-1":
				patchSeen = true
				if _, err := w.Write([]byte(`{"id":"sess-remote-1","attention_state":"archived"}`)); err != nil {
					t.Errorf("write PATCH response: %v", err)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cmd := exec.Command(aceCtlLink, "acp-run", "--addr", srv.URL, "--role", "fast", "--archive", "--prompt", "hi")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ctl acp-run --addr --archive failed: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		if !patchSeen {
			t.Fatalf("expected PATCH /api/v1/sessions/sess-remote-1")
		}
		var out struct {
			ID             string `json:"id"`
			AttentionState string `json:"attention_state"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("decode remote archive JSON: %v raw=%s", err, stdout.String())
		}
		if out.ID != "sess-remote-1" || out.AttentionState != "archived" {
			t.Fatalf("got %+v, want id=sess-remote-1 attention_state=archived", out)
		}
	})

	// 4. Effort flag: remote --effort forwards effort in POST payload; direct --effort persists and sends set_config_option; invalid --effort fails cleanly.
	t.Run("effort_flag_remote_direct_and_validation", func(t *testing.T) {
		var gotEffort string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions" {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode POST body: %v", err)
				}
				if v, ok := body["effort"].(string); ok {
					gotEffort = v
				}
				if _, err := w.Write([]byte(`{"id":"sess-eff-1","effort":"medium","attention_state":"idle"}`)); err != nil {
					t.Errorf("write POST response: %v", err)
				}
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cmd := exec.Command(aceCtlLink, "acp-run", "--addr", srv.URL, "--role", "fast", "--effort", "medium", "--prompt", "hi effort")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("ctl acp-run --addr --effort medium failed: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		if gotEffort != "medium" {
			t.Fatalf("remote POST effort = %q, want medium", gotEffort)
		}

		// Invalid effort rejected cleanly with non-zero exit.
		badCmd := exec.Command(aceCtlLink, "acp-run", "--addr", srv.URL, "--role", "fast", "--effort", "bogus", "--prompt", "hi")
		if err := badCmd.Run(); err == nil {
			t.Fatalf("expected non-zero exit for invalid --effort bogus")
		}

		// Direct mode with --effort low + --archive persists effort="low" in SQLite and forwards effort via ACP config.
		homeDir := filepath.Join(tmp, "home-eff")
		cfgDir := filepath.Join(tmp, "cfg-eff")
		dataDir := filepath.Join(tmp, "data-eff")
		workDir := filepath.Join(tmp, "work-eff")
		runDir := makeShortRunDir(t)
		for _, d := range []string{homeDir, workDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		writeTestACPConfig(t, aceLabBin, cfgDir, dataDir, runDir, fakeBin)
		dirCmd := exec.Command(aceCtlLink, "acp-run", "--config-dir", cfgDir, "--role", "fast", "--effort", "low", "--archive", "--prompt", "check effort")
		dirCmd.Dir = workDir
		dirCmd.Env = append(os.Environ(), "HOME="+homeDir)
		stdout.Reset()
		stderr.Reset()
		dirCmd.Stdout = &stdout
		dirCmd.Stderr = &stderr
		if err := dirCmd.Run(); err != nil {
			t.Fatalf("ctl acp-run direct --effort low failed: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		var dirRes struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &dirRes); err != nil || dirRes.SessionID == "" {
			t.Fatalf("decode direct acp-run JSON: %v raw=%s", err, stdout.String())
		}
		blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			t.Fatalf("open blobs: %v", err)
		}
		store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), blobStore)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer func() {
			if cerr := store.Close(); cerr != nil {
				t.Errorf("close db: %v", cerr)
			}
		}()
		var dbEffort string
		if err := store.Reader().QueryRow(`SELECT effort FROM sessions WHERE id = ?;`, dirRes.SessionID).Scan(&dbEffort); err != nil {
			t.Fatalf("query effort: %v", err)
		}
		if dbEffort != "low" {
			t.Fatalf("archived ctl acp-run sessions.effort = %q, want low", dbEffort)
		}
		// Direct mode flow runner default effort resolution (role default vs catalog fallback).
		bundle := config.Bundle{
			Routing: config.RoutingConfig{
				Roles: map[config.RoleID]config.RoleBinding{
					config.RoleImplementer: {Engine: "e1", Model: "m1", BehaviorProfile: "p1"},
				},
				Models: []config.ModelCatalogEntry{
					{Engine: "e1", Model: "m1", BehaviorProfile: "p1", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
				},
			},
			Engines: config.EnginesConfig{
				Engines: map[string]config.EngineSpec{"e1": {Command: "true"}},
			},
			Profiles: map[string]config.ModelBehaviorProfile{"p1": {ProfileID: "p1"}},
		}
		runner := newDaemonFlowAgentRunner(store, nil, nil, nil, bundle, "", "", "ace-lab")
		cfg := runner.buildSessionConfig(flow.AgentNodeRequest{SessionID: "flow-eff-1", WorktreePath: workDir})
		if cfg.Effort != "high" {
			t.Fatalf("daemonFlowAgentRunner.buildSessionConfig effort = %q, want high (from catalog fallback)", cfg.Effort)
		}
		bundle.Routing.Roles[config.RoleImplementer] = config.RoleBinding{Engine: "e1", Model: "m1", BehaviorProfile: "p1", DefaultEffort: "low"}
		runner2 := newDaemonFlowAgentRunner(store, nil, nil, nil, bundle, "", "", "ace-lab")
		cfg2 := runner2.buildSessionConfig(flow.AgentNodeRequest{SessionID: "flow-eff-2", WorktreePath: workDir})
		if cfg2.Effort != "low" {
			t.Fatalf("daemonFlowAgentRunner.buildSessionConfig effort = %q, want low (from role binding)", cfg2.Effort)
		}
	})
}

func TestDaemonFlowAgentRunnerScratchAndSpill(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	aceLabBin := filepath.Join(binDir, "ace-lab")
	if out, err := exec.Command("go", "build", "-o", aceLabBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build ace-lab: %v\n%s", err, string(out))
	}
	fakeBin := buildFakeACPBinary(t, tmp)
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	runDir := makeShortRunDir(t)
	writeTestACPConfig(t, aceLabBin, cfgDir, dataDir, runDir, fakeBin)

	bundle, err := config.LoadConfigBundle(cfgDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle: %v", err)
	}
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close db: %v", cerr)
		}
	}()

	sockDir, sockPath, err := makeEphemeralIPCSockDir()
	if err != nil {
		t.Fatalf("makeEphemeralIPCSockDir: %v", err)
	}
	defer func() {
		if rerr := os.RemoveAll(sockDir); rerr != nil {
			t.Errorf("remove sockDir: %v", rerr)
		}
	}()
	ipcLn, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(cfgDir))
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	ipcMux := http.NewServeMux()
	ipcMux.Handle("POST /internal/ipc/mcp", mcpSrv.NewIPCHandler())
	ipcMux.HandleFunc("POST /internal/ipc/pre-tool-use", acp.NewPreToolUseIPCHandlerWithPolicy(mcpSrv, nil))
	ipcSrv := &http.Server{Handler: ipcMux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if serr := ipcSrv.Serve(ipcLn); serr != nil && serr != http.ErrServerClosed {
			t.Logf("ipcSrv serve: %v", serr)
		}
	}()
	defer func() {
		if cerr := ipcSrv.Close(); cerr != nil {
			t.Errorf("close ipcSrv: %v", cerr)
		}
	}()

	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
	)
	defer mgr.Shutdown(context.Background())

	cwdRecord := filepath.Join(tmp, "flow-cwd.txt")
	t.Setenv("FAKE_ACP_RECORD_CWD_FILE", cwdRecord)
	t.Setenv("FAKE_ACP_CREATE_AND_SPILL", "1")

	runner := newDaemonFlowAgentRunner(store, nil, mgr, mcpSrv, bundle, cfgDir, sockPath, aceLabBin)
	sessID := "flow:run-1:node-1"
	res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID:        "run-1",
		NodeID:       "node-1",
		WorktreePath: "",
		SessionID:    sessID,
		Prompt:       "run projectless flow node",
	})
	if err != nil || res.Failed {
		t.Fatalf("RunAgentNode failed: res=%+v err=%v", res, err)
	}

	wantScratch := filepath.Join(dataDir, "scratch", "flow_run-1_node-1")
	gotCWDB, err := os.ReadFile(cwdRecord)
	if err != nil {
		t.Fatalf("read cwdRecord: %v", err)
	}
	if strings.TrimSpace(string(gotCWDB)) != wantScratch {
		t.Fatalf("flow node cwd = %q, want %q", strings.TrimSpace(string(gotCWDB)), wantScratch)
	}
	info, err := os.Stat(wantScratch)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("scratch dir %s info=%v err=%v, want mode 0700", wantScratch, info, err)
	}

	var dbWT, attn string
	if err := store.Reader().QueryRow(`SELECT worktree_path, attention_state FROM sessions WHERE id = ?;`, sessID).Scan(&dbWT, &attn); err != nil {
		t.Fatalf("query flow session row: %v", err)
	}
	if dbWT != wantScratch || attn != "idle" {
		t.Fatalf("flow session row = (worktree=%q, attention=%q), want (%q, idle)", dbWT, attn, wantScratch)
	}
	var spillSHA string
	if err := store.Reader().QueryRow(`SELECT COALESCE(payload_blob_sha256, '') FROM events WHERE session_id = ? AND kind = 'tool_group' LIMIT 1;`, sessID).Scan(&spillSHA); err != nil {
		t.Fatalf("query flow tool_group spill event: %v", err)
	}
	if spillSHA == "" {
		t.Fatalf("expected persisted tool_group spill event for flow session")
	}
	var spillRel, spillComp string
	if err := store.Reader().QueryRow(`SELECT storage_rel_path, compression FROM attachments WHERE sha256 = ?;`, spillSHA).Scan(&spillRel, &spillComp); err != nil {
		t.Fatalf("query flow spill attachment %s: %v", spillSHA, err)
	}
	if _, err := blobStore.Get(spillRel, spillComp); err != nil {
		t.Fatalf("load spilled blob %s (%s): %v", spillSHA, spillRel, err)
	}
}

func TestServeFixtureReflectsConfigProjectRemoval(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-cfg")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "xdg-run")
	cfgDir := filepath.Join(tmp, "cfg")
	for _, d := range []string{homeDir, cfgHome, dataHome, runDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	repoAlpha := filepath.Join(tmp, "repos", "alpha")
	repoBeta := filepath.Join(tmp, "repos", "beta")
	repoGamma := filepath.Join(tmp, "repos", "gamma")
	for _, d := range []string{repoAlpha, repoBeta, repoGamma} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	aceLabBin := filepath.Join(tmp, "ace-lab")
	if out, err := exec.Command("go", "build", "-o", aceLabBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build ace-lab: %v\n%s", err, string(out))
	}

	writeCfg := func(includeGamma bool) {
		t.Helper()
		var buf bytes.Buffer
		buf.WriteString(`listen_addr = "127.0.0.1:0"
max_warm_workers = 3
idle_ttl_sec = 600
grace_seconds = 5

[[projects]]
id = "alpha-proj"
monogram = "ALP"
category_glyph = "app"
display_name = "alpha-proj"
root_path = ` + `"` + filepath.ToSlash(repoAlpha) + `"` + `
capability_tags = ["go"]
accent_token = "aqua"
pinned_rank = 1

[[projects]]
id = "beta-proj"
monogram = "BET"
category_glyph = "app"
display_name = "beta-proj"
root_path = ` + `"` + filepath.ToSlash(repoBeta) + `"` + `
capability_tags = ["web"]
accent_token = "blue"
pinned_rank = 2
`)
		if includeGamma {
			buf.WriteString(`
[[projects]]
id = "gamma-unique-rm"
monogram = "GAM"
category_glyph = "hw"
display_name = "gamma-unique-rm"
root_path = ` + `"` + filepath.ToSlash(repoGamma) + `"` + `
capability_tags = ["hw"]
accent_token = "orange"
pinned_rank = 3
`)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), buf.Bytes(), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
	}

	freeAddr := func() string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen ephemeral: %v", err)
		}
		addr := ln.Addr().String()
		if cerr := ln.Close(); cerr != nil {
			t.Fatalf("close ephemeral: %v", cerr)
		}
		return addr
	}

	httpGet := func(url string) (int, []byte) {
		t.Helper()
		tr := &http.Transport{DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{Timeout: 5 * time.Second, Transport: tr}
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		body, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close %s: rerr=%v cerr=%v", url, rerr, cerr)
		}
		return resp.StatusCode, body
	}

	startFixture := func() (baseURL string, stopFn func()) {
		t.Helper()
		addr := freeAddr()
		baseURL = "http://" + addr
		cmd := exec.Command(aceLabBin, "serve", "--fixture", "--config-dir", cfgDir, "--listen", addr)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + homeDir,
			"XDG_CONFIG_HOME=" + cfgHome,
			"XDG_DATA_HOME=" + dataHome,
			"XDG_RUNTIME_DIR=" + runDir,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start serve --fixture: %v", err)
		}
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		probeTr := &http.Transport{DisableKeepAlives: true}
		defer probeTr.CloseIdleConnections()
		client := &http.Client{Timeout: 500 * time.Millisecond, Transport: probeTr}
		ready := false
		for !ready {
			select {
			case <-waitCtx.Done():
				if kerr := cmd.Process.Kill(); kerr != nil {
					t.Errorf("kill timed-out fixture: %v", kerr)
				}
				if werr := cmd.Wait(); werr != nil {
					t.Logf("fixture wait after kill: %v", werr)
				}
				t.Fatalf("fixture server did not become ready at %s\nstdout: %s\nstderr: %s", baseURL, stdout.String(), stderr.String())
			case <-ticker.C:
				resp, err := client.Get(baseURL + "/api/v1/bootstrap")
				if err == nil {
					_, derr := io.Copy(io.Discard, resp.Body)
					cerr := resp.Body.Close()
					if derr != nil || cerr != nil {
						t.Errorf("drain/close readiness body: derr=%v cerr=%v", derr, cerr)
					}
					if resp.StatusCode == http.StatusOK {
						ready = true
					}
				}
			}
		}
		stopFn = func() {
			if serr := cmd.Process.Signal(syscall.SIGTERM); serr != nil {
				t.Errorf("signal SIGTERM to fixture: %v", serr)
			}
			if werr := cmd.Wait(); werr != nil {
				t.Fatalf("fixture exited with error: %v\nstdout: %s\nstderr: %s", werr, stdout.String(), stderr.String())
			}
		}
		return baseURL, stopFn
	}

	// Phase 1: 3 projects in config.toml.
	writeCfg(true)
	url1, stop1 := startFixture()
	st, raw := httpGet(url1 + "/api/v1/bootstrap")
	if st != http.StatusOK {
		stop1()
		t.Fatalf("phase1 bootstrap status=%d body=%s", st, string(raw))
	}
	var boot1 struct {
		Projects []struct {
			ID       string `json:"id"`
			Monogram string `json:"monogram"`
		} `json:"projects"`
		GeneralBucket struct {
			Monogram    string `json:"monogram"`
			AccentToken string `json:"accent_token"`
		} `json:"general_bucket"`
		ActiveFlows []struct {
			ID string `json:"id"`
		} `json:"active_flows"`
	}
	if err := json.Unmarshal(raw, &boot1); err != nil {
		stop1()
		t.Fatalf("decode phase1 bootstrap: %v", err)
	}
	if len(boot1.Projects) != 3 {
		stop1()
		t.Fatalf("phase1 got %d projects, want 3: %+v", len(boot1.Projects), boot1.Projects)
	}
	if boot1.GeneralBucket.Monogram != "GN" || boot1.GeneralBucket.AccentToken != "neutral" {
		stop1()
		t.Fatalf("unexpected general_bucket: %+v", boot1.GeneralBucket)
	}
	if !strings.Contains(string(raw), "fix-general-01") || !strings.Contains(string(raw), "fix-handoff-01") || len(boot1.ActiveFlows) == 0 || boot1.ActiveFlows[0].ID != "fix-flow-01" {
		stop1()
		t.Fatalf("phase1 bootstrap missing seeded fixture records: %s", string(raw))
	}

	// Verify 2-zone Flow DAG and real generated PNG visual evidence blob.
	st, evRaw := httpGet(url1 + "/api/v1/sessions/fix-visual-01/evidence")
	if st != http.StatusOK {
		stop1()
		t.Fatalf("fixture evidence status=%d body=%s", st, string(evRaw))
	}
	var evResp struct {
		EvidenceBlobHashes []string `json:"evidence_blob_hashes"`
	}
	if err := json.Unmarshal(evRaw, &evResp); err != nil || len(evResp.EvidenceBlobHashes) == 0 {
		stop1()
		t.Fatalf("unexpected evidence response: err=%v body=%s", err, string(evRaw))
	}
	st, pngBytes := httpGet(url1 + "/api/v1/blobs/" + evResp.EvidenceBlobHashes[0])
	if st != http.StatusOK || !bytes.HasPrefix(pngBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		stop1()
		t.Fatalf("invalid PNG blob: status=%d len=%d", st, len(pngBytes))
	}

	// Verify embedded SPA assets served cleanly.
	spaAssets := make([]string, 0, 2+len(web.ScriptLoadOrder))
	spaAssets = append(spaAssets, "/", "/app.css")
	for _, scriptRel := range web.ScriptLoadOrder {
		spaAssets = append(spaAssets, "/"+scriptRel)
	}
	for _, asset := range spaAssets {
		st, body := httpGet(url1 + asset)
		if st != http.StatusOK || len(body) == 0 {
			stop1()
			t.Fatalf("GET %s status=%d len=%d", asset, st, len(body))
		}
		if strings.Contains(string(body), "mock-controls") {
			stop1()
			t.Fatalf("served %s contains .mock-controls", asset)
		}
	}
	stop1()

	// Phase 2: remove gamma-unique-rm from config.toml and restart serve --fixture.
	writeCfg(false)
	url2, stop2 := startFixture()
	defer stop2()
	st, raw2 := httpGet(url2 + "/api/v1/bootstrap")
	if st != http.StatusOK {
		t.Fatalf("phase2 bootstrap status=%d body=%s", st, string(raw2))
	}
	var boot2 struct {
		Projects []struct {
			ID       string `json:"id"`
			Monogram string `json:"monogram"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(raw2, &boot2); err != nil {
		t.Fatalf("decode phase2 bootstrap: %v", err)
	}
	if len(boot2.Projects) != 2 {
		t.Fatalf("phase2 got %d projects, want 2: %+v", len(boot2.Projects), boot2.Projects)
	}
	for _, needle := range []string{"gamma-unique-rm", `"GAM"`} {
		if strings.Contains(string(raw2), needle) {
			t.Fatalf("removed project %s still present in phase2 bootstrap: %s", needle, string(raw2))
		}
	}
	for _, asset := range spaAssets {
		st, body := httpGet(url2 + asset)
		if st != http.StatusOK {
			t.Fatalf("phase2 GET %s status=%d", asset, st)
		}
		for _, needle := range []string{"gamma-unique-rm", "GAM", "alpha-proj", "beta-proj"} {
			if strings.Contains(string(body), needle) {
				t.Fatalf("served %s contains hardcoded project token %q", asset, needle)
			}
		}
	}
	if got := fmt.Sprintf("%s,%s", boot2.Projects[0].Monogram, boot2.Projects[1].Monogram); got != "ALP,BET" {
		t.Fatalf("phase2 projects = %s, want ALP,BET", got)
	}
}

func copyDirRecursive(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("readdir %s: %v", src, err)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dst, err)
	}
	for _, ent := range entries {
		srcPath := filepath.Join(src, ent.Name())
		dstPath := filepath.Join(dst, ent.Name())
		if ent.IsDir() {
			copyDirRecursive(t, srcPath, dstPath)
			continue
		}
		data, rerr := os.ReadFile(srcPath)
		if rerr != nil {
			t.Fatalf("read %s: %v", srcPath, rerr)
		}
		if werr := os.WriteFile(dstPath, data, 0o600); werr != nil {
			t.Fatalf("write %s: %v", dstPath, werr)
		}
	}
}

func TestCheckConfigCLIAllValidAndInvalidFixtures(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "cfg")
	dataHome := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	for _, d := range []string{homeDir, cfgHome, dataHome, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	binPath := filepath.Join(tmp, "ace-lab")
	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/ace-lab: %v\n%s", err, string(out))
	}

	env := append(os.Environ(),
		"HOME="+homeDir,
		"XDG_CONFIG_HOME="+cfgHome,
		"XDG_DATA_HOME="+dataHome,
		"XDG_RUNTIME_DIR="+runDir,
	)
	runCheck := func(args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(binPath, append([]string{"check-config"}, args...)...)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec check-config %v: %v", args, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	examplesDir := filepath.Join(repoRoot, "examples")
	examplesModelsDir := filepath.Join(examplesDir, "models")
	attodaoDir := filepath.Join(repoRoot, "profiles", "attodao")
	extPluginsDir := filepath.Join(attodaoDir, "ext-plugins")
	invalidDir := filepath.Join(repoRoot, "tests", "config-invalid")

	// 1. Valid examples/.
	out, errout, code := runCheck("--config-dir", examplesDir)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "0 plugin(s)") {
		t.Fatalf("check-config examples exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 2. Valid temp copy of profiles/attodao/ standalone (4 auto-discovered core plugins, zero ext-plugins) with isolated knowledge_dir inheriting from examples/models/.
	attodaoCopy := filepath.Join(tmp, "attodao-copy")
	copyDirRecursive(t, attodaoDir, attodaoCopy)
	attodaoKnowDir := filepath.Join(tmp, "attodao-knowledge")
	if err := os.MkdirAll(attodaoKnowDir, 0o700); err != nil {
		t.Fatalf("mkdir attodaoKnowDir: %v", err)
	}
	rewriteKnowledgeDir := func(cfgFile, kdir string) {
		t.Helper()
		raw, rerr := os.ReadFile(cfgFile)
		if rerr != nil {
			t.Fatalf("read %s: %v", cfgFile, rerr)
		}
		var kept []string
		for _, line := range strings.Split(string(raw), "\n") {
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "knowledge_dir") || strings.HasPrefix(trim, "vendor_skills_dir") {
				continue
			}
			kept = append(kept, line)
		}
		updated := "knowledge_dir = \"" + kdir + "\"\nvendor_skills_dir = \"" + filepath.Join(kdir, "vendor-skills") + "\"\n" + strings.Join(kept, "\n")
		if werr := os.WriteFile(cfgFile, []byte(updated), 0o600); werr != nil {
			t.Fatalf("write %s: %v", cfgFile, werr)
		}
	}
	rewriteKnowledgeDir(filepath.Join(attodaoCopy, "config.toml"), attodaoKnowDir)

	assertDistinctModelProfiles := func(label string, b config.Bundle, wantCount int) {
		t.Helper()
		if len(b.Routing.Models) != wantCount {
			t.Fatalf("%s: catalog models = %d, want %d", label, len(b.Routing.Models), wantCount)
		}
		if len(b.Profiles) != wantCount {
			t.Fatalf("%s: resolved profiles = %d, want %d", label, len(b.Profiles), wantCount)
		}
		seenProfiles := make(map[string]string, len(b.Routing.Models))
		for _, m := range b.Routing.Models {
			if strings.TrimSpace(m.BehaviorProfile) == "" {
				t.Fatalf("%s: model %q has empty behavior_profile", label, m.Model)
			}
			if _, ok := b.Profiles[m.BehaviorProfile]; !ok {
				t.Fatalf("%s: model %q references missing behavior_profile %q", label, m.Model, m.BehaviorProfile)
			}
			if prevModel, dup := seenProfiles[m.BehaviorProfile]; dup {
				t.Fatalf("%s: behavior_profile %q shared by models %q and %q (expected 1:1)", label, m.BehaviorProfile, prevModel, m.Model)
			}
			seenProfiles[m.BehaviorProfile] = m.Model
		}
		if len(seenProfiles) != wantCount {
			t.Fatalf("%s: distinct behavior_profile IDs = %d, want %d", label, len(seenProfiles), wantCount)
		}
	}

	// Standalone check-config MUST pass WITHOUT --base-models-dir.
	out, errout, code = runCheck("--config-dir", attodaoCopy)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "9 profile(s)") || !strings.Contains(out, "4 plugin(s)") {
		t.Fatalf("check-config profiles/attodao standalone (no --base-models-dir) exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	standaloneNoBaseBundle, err := config.LoadConfigBundle(attodaoCopy)
	if err != nil {
		t.Fatalf("LoadConfigBundle(profiles/attodao standalone, 0 baseModelsDirs): %v", err)
	}
	if len(standaloneNoBaseBundle.Plugins) != 4 {
		t.Fatalf("standalone (0 baseModelsDirs) plugins = %d, want 4", len(standaloneNoBaseBundle.Plugins))
	}
	assertDistinctModelProfiles("profiles/attodao standalone (0 baseModelsDirs)", standaloneNoBaseBundle, 9)

	out, errout, code = runCheck("--config-dir", attodaoCopy, "--base-models-dir", examplesModelsDir)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "4 plugin(s)") {
		t.Fatalf("check-config profiles/attodao standalone exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// Verify standalone profiles/attodao has zero external plugin leakage (only the 4 core plugins).
	standaloneBundle, err := config.LoadConfigBundle(attodaoCopy, examplesModelsDir)
	if err != nil {
		t.Fatalf("LoadConfigBundle(profiles/attodao standalone): %v", err)
	}
	if len(standaloneBundle.Plugins) != 4 {
		t.Fatalf("standalone plugins = %d, want 4", len(standaloneBundle.Plugins))
	}
	if len(standaloneBundle.Daemon.ScheduledJobs) != 2 {
		t.Fatalf("standalone scheduled_jobs = %d, want 2", len(standaloneBundle.Daemon.ScheduledJobs))
	}
	if len(standaloneBundle.Daemon.Middleware) != 0 || len(standaloneBundle.Daemon.Notifications.Webhooks) != 0 {
		t.Fatalf("standalone must have 0 middleware and 0 webhooks, got mw=%d wh=%d",
			len(standaloneBundle.Daemon.Middleware), len(standaloneBundle.Daemon.Notifications.Webhooks))
	}
	if standaloneBundle.Daemon.CompatStatusListen != "" || standaloneBundle.Daemon.ForgejoWebhookSecretFile != "" || standaloneBundle.Daemon.Execution.OffloadBrokerURL != "" {
		t.Fatalf("standalone leaked external overrides: compat=%q forgejo=%q offload=%q",
			standaloneBundle.Daemon.CompatStatusListen, standaloneBundle.Daemon.ForgejoWebhookSecretFile, standaloneBundle.Daemon.Execution.OffloadBrokerURL)
	}
	if standaloneBundle.Daemon.Ship.Policy != "local_commit" {
		t.Fatalf("standalone ship.policy = %q, want local_commit", standaloneBundle.Daemon.Ship.Policy)
	}
	rpBucket, ok := standaloneBundle.Daemon.Quota.Buckets["routerplus:pass"]
	if !ok {
		t.Fatalf("standalone missing routerplus:pass quota bucket")
	}
	// toQuotaBucketConfig normalizes empty on_soft_daily_limit with soft_daily_limit=false to "warn".
	if rpBucket.DailyCostUSDLimit != 0 ||
		rpBucket.SoftDailyLimit ||
		rpBucket.OnSoftDailyLimit != "warn" ||
		rpBucket.Rolling24hCostUSDLimit != 48.0 ||
		rpBucket.MonthlyCostUSDLimit != 260.0 ||
		rpBucket.FallbackEngine != "agy-acp" {
		t.Fatalf("standalone routerplus:pass bucket = %+v, want daily=0 soft=false on_soft=\"warn\" rolling24h=48 monthly=260 fallback=agy-acp", rpBucket)
	}

	// 2b. Valid profiles/attodao with all 4 ext-plugins attached (MUST pass WITHOUT --base-models-dir).
	out, errout, code = runCheck("--config-dir", attodaoCopy, "--plugin-dir", extPluginsDir)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "11 profile(s)") || !strings.Contains(out, "8 plugin(s)") {
		t.Fatalf("check-config profiles/attodao + all ext-plugins (no --base-models-dir) exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	fullNoBaseBundle, err := config.LoadConfigBundleWithPlugins(attodaoCopy, nil, []string{extPluginsDir})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins(all 4, 0 baseModelsDirs): %v", err)
	}
	if len(fullNoBaseBundle.Plugins) != 8 {
		t.Fatalf("fullNoBaseBundle.Plugins = %d, want 8", len(fullNoBaseBundle.Plugins))
	}
	assertDistinctModelProfiles("profiles/attodao + all 4 ext-plugins (0 baseModelsDirs)", fullNoBaseBundle, 11)

	out, errout, code = runCheck("--config-dir", attodaoCopy, "--base-models-dir", examplesModelsDir, "--plugin-dir", extPluginsDir)
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "8 plugin(s)") {
		t.Fatalf("check-config profiles/attodao + all ext-plugins exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	fullBundle, err := config.LoadConfigBundleWithPlugins(attodaoCopy, []string{examplesModelsDir}, []string{extPluginsDir})
	if err != nil {
		t.Fatalf("LoadConfigBundleWithPlugins(all 4): %v", err)
	}
	if len(fullBundle.Plugins) != 8 {
		t.Fatalf("fullBundle.Plugins = %d, want 8", len(fullBundle.Plugins))
	}
	if len(fullBundle.Daemon.ScheduledJobs) != 16 {
		t.Fatalf("fullBundle.Daemon.ScheduledJobs = %d, want 16", len(fullBundle.Daemon.ScheduledJobs))
	}
	if fullBundle.Daemon.CompatStatusListen != "127.0.0.1:9119" ||
		fullBundle.Daemon.ForgejoWebhookSecretFile != "/run/secrets/ace-lab-forgejo-hmac" ||
		fullBundle.Daemon.Execution.OffloadBrokerURL != "http://10.88.0.1:8781" ||
		fullBundle.Daemon.Ship.Policy != "auto_merge" {
		t.Fatalf("fullBundle overrides mismatch: %+v", fullBundle.Daemon)
	}

	// 2c. Valid profiles/attodao with individual strata plugin attached.
	out, errout, code = runCheck("--config-dir", attodaoCopy, "--base-models-dir", examplesModelsDir, "--plugin-dir", filepath.Join(extPluginsDir, "strata"))
	if code != 0 || !strings.Contains(out, "OK:") || !strings.Contains(out, "5 plugin(s)") {
		t.Fatalf("check-config profiles/attodao + strata plugin exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// Verify OWNER_PROFILE.md token budget and absence of stale terms directly.
	ownerPath := filepath.Join(attodaoDir, "plugins", "attodao-workspace", "OWNER_PROFILE.md")
	ownerBytes, err := os.ReadFile(ownerPath)
	if err != nil {
		t.Fatalf("read OWNER_PROFILE.md: %v", err)
	}
	ownerText := string(ownerBytes)
	if tok := knowledge.EstimateTokens(ownerText); tok > knowledge.MaxOwnerProfileTokens {
		t.Fatalf("profiles/attodao/plugins/attodao-workspace/OWNER_PROFILE.md estimated %d tokens > %d", tok, knowledge.MaxOwnerProfileTokens)
	}
	lowerOwner := strings.ToLower(ownerText)
	for _, banned := range []string{"kanban", "hermes-flow", "/var/lib/hermes"} {
		if strings.Contains(lowerOwner, banned) {
			t.Fatalf("profiles/attodao/plugins/attodao-workspace/OWNER_PROFILE.md contains stale term %q", banned)
		}
	}
	report, err := knowledge.LintKnowledgeDir(attodaoDir, knowledge.LinterOptions{
		StaleTerms:       []string{"kanban", "hermes-flow", "/var/lib/hermes"},
		OwnerProfileFile: ownerPath,
	})
	if err != nil || report.Err() != nil {
		t.Fatalf("LintKnowledgeDir(profiles/attodao) failed: err=%v report=%v", err, report.Err())
	}

	// Negative CLI checks on temp copy of profiles/attodao: stale terms & >800 token OWNER_PROFILE.md MUST exit 1.
	for _, stale := range []string{"kanban", "hermes-flow", "/var/lib/hermes"} {
		staleCopy := filepath.Join(tmp, "attodao-stale-"+strings.ReplaceAll(stale, "/", "_"))
		copyDirRecursive(t, attodaoCopy, staleCopy)
		staleOwner := filepath.Join(staleCopy, "plugins", "attodao-workspace", "OWNER_PROFILE.md")
		if werr := os.WriteFile(staleOwner, []byte("# Owner\nLegacy "+stale+" reference.\n"), 0o600); werr != nil {
			t.Fatalf("write stale OWNER_PROFILE.md: %v", werr)
		}
		_, errout, code = runCheck("--config-dir", staleCopy, "--base-models-dir", examplesModelsDir)
		if code != 1 || !strings.Contains(errout, "OWNER_PROFILE.md") {
			t.Fatalf("check-config stale term %q exit=%d want 1 stderr=%s", stale, code, errout)
		}
	}
	overBudgetCopy := filepath.Join(tmp, "attodao-overbudget")
	copyDirRecursive(t, attodaoCopy, overBudgetCopy)
	overBudgetOwner := filepath.Join(overBudgetCopy, "plugins", "attodao-workspace", "OWNER_PROFILE.md")
	if werr := os.WriteFile(overBudgetOwner, []byte(strings.Repeat("alpha beta gamma delta ", 400)), 0o600); werr != nil {
		t.Fatalf("write overbudget OWNER_PROFILE.md: %v", werr)
	}
	_, errout, code = runCheck("--config-dir", overBudgetCopy, "--base-models-dir", examplesModelsDir)
	if code != 1 || !strings.Contains(errout, "OWNER_PROFILE.md") {
		t.Fatalf("check-config >800 token OWNER_PROFILE.md exit=%d want 1 stderr=%s", code, errout)
	}

	// 3. Every fixture in tests/config-invalid/* must exit 1 with non-path-tautological sentinel diagnostic on stderr.
	entries, err := os.ReadDir(invalidDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", invalidDir, err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least 1 fixture in tests/config-invalid")
	}
	wantDiag := map[string]string{
		"unknown-key-config.toml":          "unknown TOML keys",
		"hard-banned-probe-config.toml":    "hard-banned",
		"reserved-monogram-config.toml":    "reserved for Projectless General",
		"disallowed-model-routing.toml":    "disallowed model",
		"cycle-model.toml":                 "profile inheritance cycle",
		"invalid-enum-model.toml":          "edit_strategy.mode",
		"depth3-model":                     "profile inheritance depth exceeded",
		"invalid-viewport-project.toml":    "dimensions must be positive integers",
		"bad-cycle-recipe.toml":            "cycle",
		"bad-exec-shell-param-recipe.toml": "forbids placeholders in prompt_spec",
		"bad-unicode-recipe.toml":          "invisible",
	}
	seen := make(map[string]bool, len(wantDiag))
	for idx, ent := range entries {
		name := ent.Name()
		needle, ok := wantDiag[name]
		if !ok {
			t.Fatalf("unmapped fixture %s in tests/config-invalid", name)
		}
		seen[name] = true
		fixturePath := filepath.Join(invalidDir, name)
		work := filepath.Join(tmp, fmt.Sprintf("work-%d", idx))
		copyDirRecursive(t, examplesDir, work)

		var args []string
		switch {
		case strings.HasSuffix(name, "-config.toml"):
			b, rerr := os.ReadFile(fixturePath)
			if rerr != nil {
				t.Fatalf("read %s: %v", fixturePath, rerr)
			}
			if werr := os.WriteFile(filepath.Join(work, "config.toml"), b, 0o600); werr != nil {
				t.Fatalf("overwrite config.toml: %v", werr)
			}
			args = []string{"--config-dir", work}
		case strings.HasSuffix(name, "-routing.toml"):
			b, rerr := os.ReadFile(fixturePath)
			if rerr != nil {
				t.Fatalf("read %s: %v", fixturePath, rerr)
			}
			if werr := os.WriteFile(filepath.Join(work, "routing.toml"), b, 0o600); werr != nil {
				t.Fatalf("overwrite routing.toml: %v", werr)
			}
			args = []string{"--config-dir", work}
		case strings.HasSuffix(name, "-project.toml"):
			projCopy := filepath.Join(work, "project.toml")
			b, rerr := os.ReadFile(fixturePath)
			if rerr != nil {
				t.Fatalf("read %s: %v", fixturePath, rerr)
			}
			if werr := os.WriteFile(projCopy, b, 0o600); werr != nil {
				t.Fatalf("write project.toml: %v", werr)
			}
			args = []string{"--config-dir", examplesDir, "--project-toml", projCopy}
		case strings.HasSuffix(name, "-recipe.toml"):
			recipesWork := filepath.Join(work, "recipes")
			if merr := os.MkdirAll(recipesWork, 0o755); merr != nil {
				t.Fatalf("mkdir recipesWork: %v", merr)
			}
			b, rerr := os.ReadFile(fixturePath)
			if rerr != nil {
				t.Fatalf("read %s: %v", fixturePath, rerr)
			}
			if werr := os.WriteFile(filepath.Join(recipesWork, name), b, 0o600); werr != nil {
				t.Fatalf("write recipe fixture: %v", werr)
			}
			args = []string{"--config-dir", examplesDir, "--recipes-dir", recipesWork}
		case strings.HasSuffix(name, "-model.toml"):
			b, rerr := os.ReadFile(fixturePath)
			if rerr != nil {
				t.Fatalf("read %s: %v", fixturePath, rerr)
			}
			if werr := os.WriteFile(filepath.Join(work, "models", "fixture.toml"), b, 0o600); werr != nil {
				t.Fatalf("copy model fixture: %v", werr)
			}
			args = []string{"--config-dir", work}
		case ent.IsDir() && name == "depth3-model":
			subEnts, rerr := os.ReadDir(fixturePath)
			if rerr != nil {
				t.Fatalf("readdir %s: %v", fixturePath, rerr)
			}
			for _, se := range subEnts {
				b, brerr := os.ReadFile(filepath.Join(fixturePath, se.Name()))
				if brerr != nil {
					t.Fatalf("read %s: %v", se.Name(), brerr)
				}
				if werr := os.WriteFile(filepath.Join(work, "models", se.Name()), b, 0o600); werr != nil {
					t.Fatalf("copy depth3 fixture %s: %v", se.Name(), werr)
				}
			}
			args = []string{"--config-dir", work}
		default:
			t.Fatalf("unhandled invalid fixture %s", name)
		}

		_, errout, code = runCheck(args...)
		if code != 1 {
			t.Fatalf("fixture %s exit=%d want 1 stderr=%s", name, code, errout)
		}
		if !strings.Contains(errout, needle) {
			t.Fatalf("fixture %s stderr %q missing expected sentinel %q", name, errout, needle)
		}
	}
	if len(seen) != len(wantDiag) {
		t.Fatalf("seen %d invalid fixtures, want %d", len(seen), len(wantDiag))
	}
}

type daemonTestResolveSink struct {
	mu       sync.Mutex
	resolved []string
}

func (s *daemonTestResolveSink) Name() string                                           { return "daemon-rec" }
func (s *daemonTestResolveSink) Deliver(_ context.Context, _ notify.Notification) error { return nil }
func (s *daemonTestResolveSink) Resolve(_ context.Context, key string) error {
	s.mu.Lock()
	s.resolved = append(s.resolved, key)
	s.mu.Unlock()
	return nil
}

func (s *daemonTestResolveSink) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.resolved {
		if k == key {
			return true
		}
	}
	return false
}

func TestSweepExpiredFlowSessionsScratchTrialSkillsAndRepoSafety(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runtimeDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "project-repo")
	outsideDir := filepath.Join(tmp, "outside-secret")
	wtDir := filepath.Join(dataDir, "worktrees", "p1", "run-1-n1")

	for _, d := range []string{
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"),
		wtDir,
		runtimeDir,
		repoDir,
		outsideDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "keep.txt"), []byte("repo-intact\n"), 0o600); err != nil {
		t.Fatalf("write repo keep.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "wt.txt"), []byte("worktree-intact\n"), 0o600); err != nil {
		t.Fatalf("write wt.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("outside-intact\n"), 0o600); err != nil {
		t.Fatalf("write outside secret.txt: %v", err)
	}

	clk := config.NewFakeClock(time.Unix(1700000000, 0))
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	sink := &daemonTestResolveSink{}
	outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clk))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}

	baseUnix := clk.Now().Unix()
	nowUnix := baseUnix + db.FlowSessionRetentionSec

	// 1. Expired flow session with safeScratchSegment dir + trial skill + outbox row.
	sessScratchID := "flow:run-1:node-scratch"
	scratchDir := filepath.Join(dataDir, "scratch", safeScratchSegment(sessScratchID))
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatalf("mkdir scratchDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "tmp.txt"), []byte("ephemeral\n"), 0o600); err != nil {
		t.Fatalf("write scratch file: %v", err)
	}
	skillSrc := filepath.Join(tmp, "skill-src")
	if err := os.MkdirAll(skillSrc, 0o700); err != nil {
		t.Fatalf("mkdir skillSrc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("# Trial\nProse only.\n"), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	if _, err := knowledge.MountTrialSkill(runtimeDir, sessScratchID, "demo-skill", skillSrc); err != nil {
		t.Fatalf("MountTrialSkill: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessScratchID,
		Title:             "expired scratch flow session",
		Source:            "flow",
		WorktreePath:      scratchDir,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessScratchID, err)
	}
	if _, _, err := outbox.Enqueue(ctx, notify.EnqueueParams{
		EventDedupKey:     "dedup-1",
		ExternalUpsertKey: "session:" + sessScratchID,
		Tier:              1,
		SessionID:         &sessScratchID,
		PayloadJSON:       `{}`,
	}); err != nil {
		t.Fatalf("outbox.Enqueue: %v", err)
	}

	// 2. Expired flow session pointing at project repo root -> repo MUST NOT be touched!
	sessRepoID := "flow:run-1:node-repo"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessRepoID,
		Title:             "expired repo flow session",
		Source:            "flow",
		WorktreePath:      repoDir,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec - 10,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessRepoID, err)
	}

	// 3. Expired flow session pointing at <dataDir>/worktrees/... -> worktree MUST NOT be touched by session sweep!
	sessWTID := "flow:run-1:node-wt"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessWTID,
		Title:             "expired wt flow session",
		Source:            "flow",
		WorktreePath:      wtDir,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec - 20,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessWTID, err)
	}

	// 4. Expired flow session whose scratch path is a symlink escaping to outsideDir -> outsideDir MUST remain intact!
	sessSymID := "flow-sym-escape"
	symPath := filepath.Join(dataDir, "scratch", sessSymID)
	if err := os.Symlink(outsideDir, symPath); err != nil {
		t.Fatalf("symlink escape setup: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessSymID,
		Title:             "expired symlink scratch session",
		Source:            "flow",
		WorktreePath:      symPath,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec - 30,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessSymID, err)
	}

	// 5. Expired flow session with unsafe slash ID -> CleanupTrialSkills ErrInvalidTrialInput must be ignored cleanly.
	sessUnsafeID := "flow/unsafe/id"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessUnsafeID,
		Title:             "unsafe id session",
		Source:            "flow",
		WorktreePath:      "",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec - 40,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessUnsafeID, err)
	}

	// 6. Normal web session older than 3 days with its own scratch dir -> MUST survive untouched!
	sessWebID := "web-keep-user"
	webScratch := filepath.Join(dataDir, "scratch", sessWebID)
	if err := os.MkdirAll(webScratch, 0o700); err != nil {
		t.Fatalf("mkdir webScratch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(webScratch, "notes.md"), []byte("user-notes\n"), 0o600); err != nil {
		t.Fatalf("write webScratch notes: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessWebID,
		Title:             "normal user web session",
		Source:            "web",
		WorktreePath:      webScratch,
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix - db.FlowSessionRetentionSec - 500,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessWebID, err)
	}

	purgedCount, err := sweepExpiredFlowSessions(ctx, store, outbox, dataDir, runtimeDir, nowUnix)
	if err != nil {
		t.Fatalf("sweepExpiredFlowSessions: %v", err)
	}
	if purgedCount != 5 {
		t.Fatalf("purgedCount = %d, want 5", purgedCount)
	}

	// Managed scratch dir and ephemeral trial skill dir MUST be removed.
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("expected scratchDir %s removed, stat err = %v", scratchDir, err)
	}
	trialDir := filepath.Join(runtimeDir, "ephemeral", sessScratchID)
	if _, err := os.Stat(trialDir); !os.IsNotExist(err) {
		t.Fatalf("expected trialDir %s removed, stat err = %v", trialDir, err)
	}
	if !sink.has("session:" + sessScratchID) {
		t.Fatalf("expected outbox sink Resolve called for session:%s", sessScratchID)
	}

	// Project repo, <dataDir>/worktrees, outside symlink target, and normal web session scratch MUST remain intact!
	if b, err := os.ReadFile(filepath.Join(repoDir, "keep.txt")); err != nil || string(b) != "repo-intact\n" {
		t.Fatalf("repoDir damaged: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(wtDir, "wt.txt")); err != nil || string(b) != "worktree-intact\n" {
		t.Fatalf("worktree damaged: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(outsideDir, "secret.txt")); err != nil || string(b) != "outside-intact\n" {
		t.Fatalf("outsideDir damaged via symlink: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(webScratch, "notes.md")); err != nil || string(b) != "user-notes\n" {
		t.Fatalf("webScratch damaged: %q err=%v", string(b), err)
	}

	var keptCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, sessWebID).Scan(&keptCount); err != nil {
		t.Fatalf("check kept web session: %v", err)
	}
	if keptCount != 1 {
		t.Fatalf("kept web session count = %d, want 1", keptCount)
	}
}

func TestRunDaemonFlowSweepsHonorsCustomRetentionSettings(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	dataDir := filepath.Join(dataHome, "ace-lab")
	runtimeDir := filepath.Join(tmp, "run")
	for _, d := range []string{
		homeDir, cfgHome, dataDir, runtimeDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"), filepath.Join(dataDir, "worktrees"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	nowUnix := int64(1750000000)
	clk := config.NewFakeClock(time.Unix(nowUnix, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	sink := &daemonTestResolveSink{}
	outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clk))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	flowEngine, err := flow.NewFlowEngine(store,
		flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")),
		flow.WithClock(clk),
		flow.WithOutbox(outbox),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	skillSrc := filepath.Join(tmp, "skill-src")
	if err := os.MkdirAll(skillSrc, 0o700); err != nil {
		t.Fatalf("mkdir skillSrc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("# Trial\nCustom TTL test.\n"), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	const (
		flowSessTTL    = int64(2 * 3600)
		autoDismissTTL = int64(4 * 3600)
		flowNodeTTL    = int64(6 * 3600)
		autoArchiveTTL = int64(12 * 3600)
	)

	insertFlowSess := func(id string, updatedAt int64) string {
		t.Helper()
		scratchDir := filepath.Join(dataDir, "scratch", safeScratchSegment(id))
		if err := os.MkdirAll(scratchDir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", scratchDir, err)
		}
		if err := os.WriteFile(filepath.Join(scratchDir, "f.txt"), []byte(id+"\n"), 0o600); err != nil {
			t.Fatalf("write scratch %s: %v", id, err)
		}
		if _, err := knowledge.MountTrialSkill(runtimeDir, id, "demo-skill", skillSrc); err != nil {
			t.Fatalf("MountTrialSkill %s: %v", id, err)
		}
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID: id, Title: id, Source: "flow", WorktreePath: scratchDir,
			EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
			AttentionState: "idle", UpdatedAt: updatedAt,
		}); err != nil {
			t.Fatalf("InsertSession %s: %v", id, err)
		}
		if _, _, err := outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey: "dedup-" + id, ExternalUpsertKey: "session:" + id,
			Tier: 1, SessionID: &id, PayloadJSON: `{}`,
		}); err != nil {
			t.Fatalf("outbox.Enqueue %s: %v", id, err)
		}
		return scratchDir
	}
	insertWebSess := func(id string, updatedAt int64) {
		t.Helper()
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID: id, Title: id, Source: "web", WorktreePath: "",
			EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
			AttentionState: "idle", UpdatedAt: updatedAt,
		}); err != nil {
			t.Fatalf("InsertSession %s: %v", id, err)
		}
		if _, _, err := outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey: "dedup-" + id, ExternalUpsertKey: "session:" + id,
			Tier: 1, SessionID: &id, PayloadJSON: `{}`,
		}); err != nil {
			t.Fatalf("outbox.Enqueue %s: %v", id, err)
		}
	}

	sessFlowExpired := "flow:run-ttl:expired"
	sessFlowKeep := "flow:run-ttl:keep"
	expiredScratch := insertFlowSess(sessFlowExpired, nowUnix-flowSessTTL)
	keepScratch := insertFlowSess(sessFlowKeep, nowUnix-(flowSessTTL-1))

	runID := "run-custom-ttl"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO flow_runs(id, title, current_wave, total_waves, status, created_at, finished_at)
		VALUES (?, 'Custom TTL Run', 1, 1, 'failed', ?, ?);`,
		runID, nowUnix-24*3600, nowUnix-10*3600,
	); err != nil {
		t.Fatalf("insert flow_runs: %v", err)
	}
	insertNode := func(id, status, resState string, updatedAt int64) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO flow_nodes(id, run_id, wave_index, node_kind, title, prompt_spec, status, resolution_state, updated_at)
			VALUES (?, ?, 1, 'exec', ?, 'true', ?, ?, ?);`,
			id, runID, id, status, resState, updatedAt,
		); err != nil {
			t.Fatalf("insert flow_node %s: %v", id, err)
		}
	}
	nodeDismissExpired, nodeDismissKeep := "node-dismiss-expired", "node-dismiss-keep"
	nodePurgeExpired, nodePurgeKeep := "node-purge-expired", "node-purge-keep"
	insertNode(nodeDismissExpired, "failed", flow.ResolutionUnresolved, nowUnix-autoDismissTTL)
	insertNode(nodeDismissKeep, "failed", flow.ResolutionUnresolved, nowUnix-(autoDismissTTL-1))
	insertNode(nodePurgeExpired, "done", flow.ResolutionUnresolved, nowUnix-flowNodeTTL)
	insertNode(nodePurgeKeep, "done", flow.ResolutionUnresolved, nowUnix-(flowNodeTTL-1))
	for _, nid := range []string{nodeDismissExpired, nodeDismissKeep} {
		if _, _, err := outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey: "dedup-" + nid, ExternalUpsertKey: "flow_node:" + nid,
			Tier: 1, PayloadJSON: `{}`,
		}); err != nil {
			t.Fatalf("outbox.Enqueue %s: %v", nid, err)
		}
	}
	sessArchiveExpired, sessArchiveKeep := "web-archive-expired", "web-archive-keep"
	sessArchiveExpiredAt := nowUnix - autoArchiveTTL
	sessArchiveKeepAt := nowUnix - (autoArchiveTTL - 1)
	insertWebSess(sessArchiveExpired, sessArchiveExpiredAt)
	insertWebSess(sessArchiveKeep, sessArchiveKeepAt)

	customSettings := config.DefaultUserSettings()
	customSettings.FlowSessionRetentionHours = 2
	customSettings.FlowNodeAutoDismissHours = 4
	customSettings.FlowNodeRetentionHours = 6
	customSettings.SessionAutoArchiveHours = 12

	var stderrBuf bytes.Buffer
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, customSettings, dataDir, runtimeDir, nowUnix, &stderrBuf)
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected sweep stderr: %s", stderrBuf.String())
	}

	// Assert flow session 2h boundary.
	var cnt int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, sessFlowExpired).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("%s count=%d err=%v, want 0", sessFlowExpired, cnt, err)
	}
	if _, err := os.Stat(expiredScratch); !os.IsNotExist(err) {
		t.Fatalf("expected expiredScratch %s removed, stat err=%v", expiredScratch, err)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, "ephemeral", sessFlowExpired)); !os.IsNotExist(err) {
		t.Fatalf("expected expired trial skill dir removed, stat err=%v", err)
	}
	if !sink.has("session:" + sessFlowExpired) {
		t.Fatalf("expected outbox resolved for session:%s", sessFlowExpired)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, sessFlowKeep).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("%s count=%d err=%v, want 1", sessFlowKeep, cnt, err)
	}
	if b, err := os.ReadFile(filepath.Join(keepScratch, "f.txt")); err != nil || string(b) != sessFlowKeep+"\n" {
		t.Fatalf("keepScratch damaged: %q err=%v", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, "ephemeral", sessFlowKeep)); err != nil {
		t.Fatalf("expected keep trial skill dir intact, stat err=%v", err)
	}
	if sink.has("session:" + sessFlowKeep) {
		t.Fatalf("unexpected outbox resolve for kept session:%s", sessFlowKeep)
	}

	// Assert flow node 4h auto-dismiss & 6h purge boundaries.
	var gotResState string
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolution_state FROM flow_nodes WHERE id = ?;`, nodeDismissExpired).Scan(&gotResState); err != nil || gotResState != flow.ResolutionAutoDismissed {
		t.Fatalf("%s resolution_state=%q err=%v, want %q", nodeDismissExpired, gotResState, err, flow.ResolutionAutoDismissed)
	}
	if !sink.has("flow_node:" + nodeDismissExpired) {
		t.Fatalf("expected outbox resolved for flow_node:%s", nodeDismissExpired)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT resolution_state FROM flow_nodes WHERE id = ?;`, nodeDismissKeep).Scan(&gotResState); err != nil || gotResState != flow.ResolutionUnresolved {
		t.Fatalf("%s resolution_state=%q err=%v, want %q", nodeDismissKeep, gotResState, err, flow.ResolutionUnresolved)
	}
	if sink.has("flow_node:" + nodeDismissKeep) {
		t.Fatalf("unexpected outbox resolve for kept flow_node:%s", nodeDismissKeep)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE id = ?;`, nodePurgeExpired).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("%s count=%d err=%v, want 0", nodePurgeExpired, cnt, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE id = ?;`, nodePurgeKeep).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("%s count=%d err=%v, want 1", nodePurgeKeep, cnt, err)
	}

	// Assert idle user session 12h auto-archive boundary (including updated_at preserved & outbox resolved).
	assertWebSession := func(id, wantState string, wantUpdatedAt int64, wantResolved bool) {
		t.Helper()
		var gotState string
		var gotUpdatedAt int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, id).Scan(&gotState, &gotUpdatedAt); err != nil {
			t.Fatalf("query session %s: %v", id, err)
		}
		if gotState != wantState || gotUpdatedAt != wantUpdatedAt {
			t.Fatalf("%s = (state=%q updated_at=%d), want (%q, %d)", id, gotState, gotUpdatedAt, wantState, wantUpdatedAt)
		}
		var resolvedAt *int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT resolved_at FROM outbox_notifications WHERE event_dedup_key = ?;`, "dedup-"+id).Scan(&resolvedAt); err != nil {
			t.Fatalf("query outbox %s: %v", id, err)
		}
		if wantResolved && (resolvedAt == nil || *resolvedAt != nowUnix) {
			t.Fatalf("outbox resolved_at for %s = %v, want %d", id, resolvedAt, nowUnix)
		}
		if !wantResolved && resolvedAt != nil {
			t.Fatalf("outbox resolved_at for %s = %d, want nil", id, *resolvedAt)
		}
		if sink.has("session:"+id) != wantResolved {
			t.Fatalf("sink.has(session:%s) = %v, want %v", id, sink.has("session:"+id), wantResolved)
		}
	}
	assertWebSession(sessArchiveExpired, "archived", sessArchiveExpiredAt, true)
	assertWebSession(sessArchiveKeep, "idle", sessArchiveKeepAt, false)

	// With SessionAutoArchiveHours: 0 (disabled), even a 30-day-old idle user session is NOT archived.
	sessDisabled := "web-archive-disabled-30d"
	sessDisabledAt := nowUnix - 30*86400
	insertWebSess(sessDisabled, sessDisabledAt)
	disabledSettings := config.DefaultUserSettings()
	disabledSettings.SessionAutoArchiveHours = 0
	stderrBuf.Reset()
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, disabledSettings, dataDir, runtimeDir, nowUnix, &stderrBuf)
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected disabled sweep stderr: %s", stderrBuf.String())
	}
	assertWebSession(sessDisabled, "idle", sessDisabledAt, false)
}

type statusCapturingResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCapturingResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func TestCtlReflectLimitEndToEndStrictJSON(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "run")
	cfgDir := filepath.Join(cfgHome, "ace-lab")
	dataDir := filepath.Join(dataHome, "ace-lab")
	repoPF := filepath.Join(tmp, "repos", "pf")
	for _, d := range []string{
		homeDir, cfgDir, dataDir, runDir, repoPF,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "knowledge"), filepath.Join(dataDir, "scratch"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	ctx := context.Background()
	clk := config.NewFakeClock(time.Unix(1750000000, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			ListenAddr:      "127.0.0.1:0",
			DataDir:         dataDir,
			KnowledgeDir:    filepath.Join(dataDir, "knowledge"),
			VendorSkillsDir: filepath.Join(dataDir, "knowledge", "vendor-skills"),
			RuntimeDir:      runDir,
			Projects: []config.ProjectConfig{
				{ID: "pf", Monogram: "PF", CategoryGlyph: "app", DisplayName: "ProjPF", RootPath: repoPF, AccentToken: "aqua"},
			},
		},
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(cfgDir), policy.WithHomeDir(homeDir))
	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	srv, err := server.New(server.Options{
		Bundle:      bundle,
		ConfigDir:   cfgDir,
		Store:       store,
		Blobs:       blobStore,
		Policy:      broker,
		Bus:         bus,
		Clock:       clk,
		FixtureMode: true,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if err := srv.SyncProjects(ctx); err != nil {
		t.Fatalf("SyncProjects: %v", err)
	}

	pfID := "pf"
	sessID := "sess-reflect-limit-1"
	nowUnix := clk.Now().Unix()
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                sessID,
		PrimaryProjectID:  &pfID,
		Title:             "Reflect limit test session",
		Source:            "web",
		WorktreePath:      repoPF,
		EngineID:          "eng-a",
		ModelID:           "model-a",
		BehaviorProfileID: "default-prof",
		AttentionState:    "idle",
		UpdatedAt:         nowUnix,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}

	verdictJSON, err := json.Marshal(gate.ReviewVerdictRecord{
		Triggered: true,
		Stage1:    "pass",
		Stage2:    "pass",
		Rounds:    1,
		Verdict:   "pass",
		ResolvedFindings: []string{
			"Always enforce PRAGMA foreign_keys = ON on writer and reader pools.",
			"Always use strict JSON decoding on ops API handlers.",
			"Always check rows.Err and rows.Close on SQLite queries.",
			"Always isolate XDG directories in unit and integration tests.",
			"Always validate limit flags are non-negative before sending HTTP requests.",
			"Always deduplicate captured knowledge proposals by source_dedup_key.",
		},
	})
	if err != nil {
		t.Fatalf("marshal review_verdict_json: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, changed_files_text, verification_status, review_verdict_json, created_at)
		VALUES (?, 1, 'verify reflect limit', 'cmd/ace-lab/cmd_ctl.go', 'passed', ?, ?);`,
		sessID, string(verdictJSON), nowUnix,
	); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}

	type capturedReq struct {
		method string
		path   string
		body   []byte
		status int
	}
	var (
		mu       sync.Mutex
		captured []capturedReq
	)
	handler := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			t.Errorf("read request body: %v", rerr)
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("close request body: %v", cerr)
		}
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
		rec := &statusCapturingResponseWriter{ResponseWriter: w, status: http.StatusOK}
		handler.ServeHTTP(rec, r)
		mu.Lock()
		captured = append(captured, capturedReq{method: r.Method, path: r.URL.Path, body: rawBody, status: rec.status})
		mu.Unlock()
	}))
	defer ts.Close()

	// 1. Positive: ace-ctl reflect --limit 5 sends {"limit":5} (never "max_proposals"), gets HTTP 200, exit 0, valid JSON with 5 proposals.
	var stdout, stderr bytes.Buffer
	code := run([]string{"ace-ctl", "reflect", "--addr", ts.URL, "--limit", "5"}, nil, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("ace-ctl reflect --limit 5 exit=%d want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("captured requests = %d, want 1", len(captured))
	}
	firstReq := captured[0]
	mu.Unlock()
	if firstReq.method != http.MethodPost || firstReq.path != "/api/v1/ops/reflect" || firstReq.status != http.StatusOK {
		t.Fatalf("first request = %s %s status=%d, want POST /api/v1/ops/reflect 200", firstReq.method, firstReq.path, firstReq.status)
	}
	var sentPayload map[string]any
	if err := json.Unmarshal(firstReq.body, &sentPayload); err != nil {
		t.Fatalf("decode sent request body: %v raw=%s", err, string(firstReq.body))
	}
	if gotLimit, ok := sentPayload["limit"]; !ok || gotLimit != float64(5) {
		t.Fatalf("sent payload limit = %#v (ok=%v), want 5; payload=%s", gotLimit, ok, string(firstReq.body))
	}
	if _, hasLegacy := sentPayload["max_proposals"]; hasLegacy {
		t.Fatalf("sent payload unexpectedly contained unknown field max_proposals: %s", string(firstReq.body))
	}

	var resp1 struct {
		Created      int                    `json:"created"`
		SkippedDedup int                    `json:"skipped_dedup"`
		KeptBase     bool                   `json:"kept_base"`
		LintFailed   int                    `json:"lint_failed"`
		Proposals    []db.KnowledgeProposal `json:"proposals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp1); err != nil {
		t.Fatalf("stdout is not valid JSON: %v; stdout=%s", err, stdout.String())
	}
	if resp1.Created != 5 || resp1.SkippedDedup != 0 || resp1.KeptBase || resp1.LintFailed != 0 || len(resp1.Proposals) != 5 {
		t.Fatalf("unexpected reflect --limit 5 response: %+v raw=%s", resp1, stdout.String())
	}

	// 2. Replay captures the remaining 1 finding while deduplicating the first 5.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ace-ctl", "reflect", "--addr", ts.URL, "--limit", "5"}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("replay ace-ctl reflect --limit 5 exit=%d want 0; stderr=%s", code, stderr.String())
	}
	var resp2 struct {
		Created      int                    `json:"created"`
		SkippedDedup int                    `json:"skipped_dedup"`
		KeptBase     bool                   `json:"kept_base"`
		Proposals    []db.KnowledgeProposal `json:"proposals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp2); err != nil {
		t.Fatalf("decode replay reflect JSON: %v; stdout=%s", err, stdout.String())
	}
	if resp2.Created != 1 || resp2.SkippedDedup != 5 || resp2.KeptBase || len(resp2.Proposals) != 1 {
		t.Fatalf("unexpected replay reflect response: %+v", resp2)
	}

	// 3. Negative: negative --limit fails locally with exit 1 and 0 HTTP calls.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ace-ctl", "reflect", "--addr", ts.URL, "--limit", "-1"}, nil, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "--limit must be >= 0") {
		t.Fatalf("negative --limit exit=%d stderr=%q, want exit=1 with validation error", code, stderr.String())
	}
	mu.Lock()
	totalReqs := len(captured)
	mu.Unlock()
	if totalReqs != 2 {
		t.Fatalf("expected 0 extra HTTP requests on negative --limit, total=%d want 2", totalReqs)
	}
}

func TestCtlReflectTimeoutFlag(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "run")
	for _, d := range []string{homeDir, cfgHome, dataHome, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	tokenFile := filepath.Join(tmp, "auth.token")
	if err := os.WriteFile(tokenFile, []byte("ctl-reflect-secret\n"), 0o600); err != nil {
		t.Fatalf("write auth token file: %v", err)
	}

	type capturedCall struct {
		method, path, authHeader, contentType string
		body                                  []byte
	}
	var (
		hits     atomic.Int32
		mu       sync.Mutex
		captured []capturedCall
	)
	const compactResp = `{"created":0,"skipped_dedup":0,"kept_base":false,"proposals":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rawBody, rerr := io.ReadAll(r.Body)
		cerr := r.Body.Close()
		if rerr != nil || cerr != nil {
			t.Errorf("read/close reflect request body: read=%v close=%v", rerr, cerr)
		}
		mu.Lock()
		captured = append(captured, capturedCall{
			method:      r.Method,
			path:        r.URL.Path,
			authHeader:  r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        rawBody,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(compactResp)); werr != nil {
			t.Errorf("write reflect mock response: %v", werr)
		}
	}))
	defer srv.Close()

	const wantPretty = "{\n  \"created\": 0,\n  \"skipped_dedup\": 0,\n  \"kept_base\": false,\n  \"proposals\": []\n}\n"

	// (a) --timeout defaults to 0 (no client timeout): omitting the flag succeeds with one POST.
	var out bytes.Buffer
	if err := ctlReflect([]string{"--addr", srv.URL, "--auth-token-file", tokenFile}, &out); err != nil {
		t.Fatalf("default ctlReflect failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("default ctlReflect HTTP hits = %d, want 1", got)
	}
	mu.Lock()
	callDefault := captured[0]
	mu.Unlock()
	if callDefault.method != http.MethodPost || callDefault.path != "/api/v1/ops/reflect" ||
		callDefault.authHeader != "Bearer ctl-reflect-secret" || callDefault.contentType != "application/json" {
		t.Fatalf("default reflect request headers/route mismatch: %+v", callDefault)
	}
	if string(callDefault.body) != `{}` {
		t.Fatalf("default reflect request body = %q, want %q", string(callDefault.body), "{}")
	}
	if out.String() != wantPretty {
		t.Fatalf("default ctlReflect stdout =\n%q\nwant:\n%q", out.String(), wantPretty)
	}

	// (b) Rejection cases fail locally before auth token lookup and with HTTP hits strictly 0 (S9).
	missingTokenFile := filepath.Join(tmp, "must-not-be-read.token")
	var rejectOut bytes.Buffer
	err := ctlReflect([]string{"--addr", srv.URL, "--auth-token-file", missingTokenFile, "--timeout", "-1s"}, &rejectOut)
	if err == nil || err.Error() != "ctl reflect: --timeout must be >= 0" {
		t.Fatalf("negative --timeout err = %v, want %q", err, "ctl reflect: --timeout must be >= 0")
	}
	if rejectOut.Len() != 0 {
		t.Fatalf("negative --timeout wrote unexpected stdout=%q", rejectOut.String())
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("negative --timeout sent %d HTTP requests, want 1 total (0 extra)", got)
	}

	// (c) Valid --timeout 5s (and explicit 0s) are accepted and forwarded.
	for _, extra := range [][]string{{"--timeout", "0s"}, {"--timeout", "5s"}} {
		out.Reset()
		args := append([]string{"--addr", srv.URL, "--auth-token-file", tokenFile}, extra...)
		if err := ctlReflect(args, &out); err != nil {
			t.Fatalf("ctlReflect %v failed: %v", extra, err)
		}
		if out.String() != wantPretty {
			t.Fatalf("ctlReflect %v stdout =\n%q\nwant:\n%q", extra, out.String(), wantPretty)
		}
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("accept cases total HTTP hits = %d, want 3", got)
	}

	// (d) --timeout actually bounds the HTTP request: 80ms against a handler blocked on
	// <-r.Context().Done() fails with a wrapped DeadlineExceeded (zero time.Sleep).
	hangEntered := make(chan struct{})
	var hangOnce sync.Once
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, rerr := io.Copy(io.Discard, r.Body); rerr != nil {
			t.Errorf("hangSrv drain body: %v", rerr)
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Errorf("hangSrv close body: %v", cerr)
		}
		hangOnce.Do(func() { close(hangEntered) })
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	out.Reset()
	timeoutErr := ctlReflect([]string{"--addr", hangSrv.URL, "--auth-token-file", tokenFile, "--timeout", "80ms"}, &out)
	if timeoutErr == nil {
		t.Fatalf("ctlReflect --timeout 80ms unexpectedly succeeded; stdout=%q", out.String())
	}
	if !errors.Is(timeoutErr, context.DeadlineExceeded) || !strings.Contains(timeoutErr.Error(), "ctl reflect:") {
		t.Fatalf("ctlReflect --timeout 80ms err = %v, want wrapped context.DeadlineExceeded", timeoutErr)
	}
	select {
	case <-hangEntered:
	default:
		t.Fatalf("expected hangSrv handler to have entered before timeout")
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on timeout error, got %q", out.String())
	}
}

func TestDaemonFlowAgentRunnerSingleSnapshotModelOverride(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runDir := makeShortRunDir(t)
	workDir := filepath.Join(tmp, "work")
	for _, d := range []string{filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"), filepath.Join(dataDir, "knowledge"), workDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	fakeBin := buildFakeACPBinary(t, tmp)
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close db: %v", cerr)
		}
	})

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   runDir,
			KnowledgeDir: filepath.Join(dataDir, "knowledge"),
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "eng-base", Model: "model-base", DefaultEffort: "medium", BehaviorProfile: "prof-base"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-base", Model: "model-base", BehaviorProfile: "prof-base", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
				{Engine: "eng-override", Model: "model-override", BehaviorProfile: "prof-override", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
				{Engine: "eng-drifted", Model: "model-drifted", BehaviorProfile: "prof-drifted", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-base":     {Command: fakeBin, UnlimitedQuota: true, NativeShellDenyFatal: false},
				"eng-override": {Command: fakeBin, UnlimitedQuota: true, NativeShellDenyFatal: true},
				"eng-drifted":  {Command: fakeBin, UnlimitedQuota: true, NativeShellDenyFatal: false, SupportsSessionFork: true},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-base":     {ProfileID: "prof-base", EditStrategy: config.EditStrategyConfig{Mode: "search_replace", BlockShellFileMutation: false}, PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "BASE_FLOW_ADDENDUM"}},
			"prof-override": {ProfileID: "prof-override", EditStrategy: config.EditStrategyConfig{Mode: "whole_file", BlockShellFileMutation: true}, PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "OVERRIDE_FLOW_ADDENDUM"}},
			"prof-drifted":  {ProfileID: "prof-drifted", EditStrategy: config.EditStrategyConfig{Mode: "unified_diff", BlockShellFileMutation: false}, PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "DRIFTED_FLOW_ADDENDUM"}},
		},
	}

	mcpSrv := mcp.NewServer(store, blobStore, policy.NewBroker(&bundle.Daemon))
	type mcpProbeSnap struct {
		profile      config.ModelBehaviorProfile
		policy       policy.SessionContext
		isFlowWorker bool
		interactive  bool
	}
	var (
		probeMu   sync.Mutex
		lastProbe mcpProbeSnap
	)
	if err := mcpSrv.RegisterTool(mcp.ToolSpec{
		Name: "test_probe_state",
		BuildDefinition: func(p config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{Name: "test_probe_state", Description: p.ProfileID, InputSchema: map[string]any{"type": "object"}}, true
		},
		Handler: func(_ context.Context, _ *mcp.Server, state *mcp.SessionState, _ json.RawMessage) (string, bool) {
			probeMu.Lock()
			lastProbe = mcpProbeSnap{profile: state.Profile, policy: state.Policy, isFlowWorker: state.IsFlowWorker, interactive: state.Interactive}
			probeMu.Unlock()
			return "ok", false
		},
	}); err != nil {
		t.Fatalf("RegisterTool test_probe_state: %v", err)
	}

	mgr := acp.NewWorkerManager(acp.WithStore(store), acp.WithBlobStore(blobStore))
	defer mgr.Shutdown(context.Background())

	overrideSettings := config.DefaultUserSettings()
	overrideSettings.AgentLanguage = "ja"
	overrideSettings.FeatureModels[config.FeatureSlotFlowAgent] = config.FeatureModelOverride{Engine: "eng-override", Model: "model-override", BehaviorProfile: "prof-override", Effort: "high"}

	driftedSettings := config.DefaultUserSettings()
	driftedSettings.AgentLanguage = "en"
	driftedSettings.FeatureModels[config.FeatureSlotFlowAgent] = config.FeatureModelOverride{Engine: "eng-drifted", Model: "model-drifted", BehaviorProfile: "prof-drifted", Effort: "low"}

	staleSettings := config.DefaultUserSettings()
	staleSettings.FeatureModels[config.FeatureSlotFlowAgent] = config.FeatureModelOverride{Engine: "eng-missing", Model: "model-missing", BehaviorProfile: "prof-missing", Effort: "high"}

	var (
		settingsMu     sync.Mutex
		activeSettings = config.CloneUserSettings(overrideSettings)
		midFlightNext  *config.UserSettings
		providerCalls  atomic.Int32
		cfgMu          sync.Mutex
		capturedCfg    acp.SessionConfig
	)
	runner := newDaemonFlowAgentRunner(store, nil, mgr, mcpSrv, bundle, "", filepath.Join(runDir, "ipc.sock"), "ace-lab")
	runner.SetSettingsProvider(func() config.UserSettings {
		providerCalls.Add(1)
		settingsMu.Lock()
		defer settingsMu.Unlock()
		return config.CloneUserSettings(activeSettings)
	})

	origBuild := runner.inner.Build
	runner.inner.Build = func(req flow.AgentNodeRequest) acp.SessionConfig {
		// Mutate provider settings mid-flight BEFORE buildSessionConfig runs to prove single-snapshot consistency.
		settingsMu.Lock()
		if midFlightNext != nil {
			activeSettings = config.CloneUserSettings(*midFlightNext)
			midFlightNext = nil
		}
		settingsMu.Unlock()

		rpcResp := mcpSrv.HandleRPC(ctx, req.SessionID, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"test_probe_state","arguments":{}}`),
		})
		if rpcResp.Error != nil {
			t.Errorf("test_probe_state RPC error: %+v", rpcResp.Error)
		}
		cfg := origBuild(req)
		cfgMu.Lock()
		capturedCfg = cfg
		cfgMu.Unlock()
		return cfg
	}

	assertConsistent := func(t *testing.T, sessID, wantEng, wantMod, wantEff, wantProf, wantEdit, wantAddendum string, wantBlockShell, wantDenyFatal bool) {
		t.Helper()
		var dbRole, dbEng, dbMod, dbEff, dbProf string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT role_id, engine_id, model_id, effort, behavior_profile_id FROM sessions WHERE id = ?;`, sessID,
		).Scan(&dbRole, &dbEng, &dbMod, &dbEff, &dbProf); err != nil {
			t.Fatalf("query sessions[%s]: %v", sessID, err)
		}
		if dbRole != string(config.RoleImplementer) || dbEng != wantEng || dbMod != wantMod || dbEff != wantEff || dbProf != wantProf {
			t.Fatalf("SQLite sessions[%s] = (%q %q %q %q %q), want (implementer %q %q %q %q)", sessID, dbRole, dbEng, dbMod, dbEff, dbProf, wantEng, wantMod, wantEff, wantProf)
		}
		probeMu.Lock()
		gotProbe := lastProbe
		probeMu.Unlock()
		if gotProbe.profile.ProfileID != wantProf || gotProbe.profile.EditStrategy.Mode != wantEdit || gotProbe.profile.EditStrategy.BlockShellFileMutation != wantBlockShell ||
			gotProbe.policy.EditStrategyMode != wantEdit || gotProbe.policy.BlockShellFileMutation != wantBlockShell || !gotProbe.isFlowWorker || gotProbe.interactive {
			t.Fatalf("MCP SessionState[%s] mismatch: profile=%+v policy=%+v isFlowWorker=%v interactive=%v", sessID, gotProbe.profile, gotProbe.policy, gotProbe.isFlowWorker, gotProbe.interactive)
		}
		cfgMu.Lock()
		gotCfg := capturedCfg
		cfgMu.Unlock()
		if gotCfg.EngineID != wantEng || gotCfg.EngineSpec.NativeShellDenyFatal != wantDenyFatal || gotCfg.ModelID != wantMod || gotCfg.Effort != wantEff ||
			gotCfg.RoleID != config.RoleImplementer || gotCfg.Profile.ProfileID != wantProf || gotCfg.PolicyContext.EditStrategyMode != wantEdit ||
			gotCfg.PolicyContext.BlockShellFileMutation != wantBlockShell || !strings.Contains(gotCfg.StaticPrefix, wantAddendum) || gotCfg.AgentLanguage != "" {
			t.Fatalf("acp.SessionConfig[%s] mismatch: engine=%q denyFatal=%v model=%q effort=%q role=%q profile=%q pctx=%+v agentLang=%q",
				sessID, gotCfg.EngineID, gotCfg.EngineSpec.NativeShellDenyFatal, gotCfg.ModelID, gotCfg.Effort, gotCfg.RoleID, gotCfg.Profile.ProfileID, gotCfg.PolicyContext, gotCfg.AgentLanguage)
		}
	}

	// 1. Mid-flight settings mutation must NOT split snapshot between SQLite, MCP, and ACP SessionConfig.
	settingsMu.Lock()
	nextCopy := config.CloneUserSettings(driftedSettings)
	midFlightNext = &nextCopy
	settingsMu.Unlock()
	if res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{RunID: "run-snap", NodeID: "n1", SessionID: "flow:run-snap:n1", WorktreePath: workDir, Prompt: "snap 1"}); err != nil || res.Failed {
		t.Fatalf("RunAgentNode(1) failed: res=%+v err=%v", res, err)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Fatalf("settingsProvider calls after RunAgentNode(1) = %d, want 1", got)
	}
	runner.mu.Lock()
	leaked := len(runner.activeBindings)
	runner.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("activeBindings leaked %d entries after RunAgentNode(1)", leaked)
	}
	assertConsistent(t, "flow:run-snap:n1", "eng-override", "model-override", "high", "prof-override", "whole_file", "OVERRIDE_FLOW_ADDENDUM", true, true)

	// 2. Subsequent RunAgentNode dynamically snapshots the updated settings.
	if res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{RunID: "run-snap", NodeID: "n2", SessionID: "flow:run-snap:n2", WorktreePath: workDir, Prompt: "snap 2"}); err != nil || res.Failed {
		t.Fatalf("RunAgentNode(2) failed: res=%+v err=%v", res, err)
	}
	if got := providerCalls.Load(); got != 2 {
		t.Fatalf("settingsProvider calls after RunAgentNode(2) = %d, want 2", got)
	}
	assertConsistent(t, "flow:run-snap:n2", "eng-drifted", "model-drifted", "low", "prof-drifted", "unified_diff", "DRIFTED_FLOW_ADDENDUM", false, false)

	// 3. Stale/invalid override falls back to roles.implementer baseline across all 3 layers.
	settingsMu.Lock()
	activeSettings = config.CloneUserSettings(staleSettings)
	settingsMu.Unlock()
	if res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{RunID: "run-snap", NodeID: "n3", SessionID: "flow:run-snap:n3", WorktreePath: workDir, Prompt: "snap 3"}); err != nil || res.Failed {
		t.Fatalf("RunAgentNode(3) failed: res=%+v err=%v", res, err)
	}
	if got := providerCalls.Load(); got != 3 {
		t.Fatalf("settingsProvider calls after RunAgentNode(3) = %d, want 3", got)
	}
	assertConsistent(t, "flow:run-snap:n3", "eng-base", "model-base", "medium", "prof-base", "search_replace", "BASE_FLOW_ADDENDUM", false, false)

	// 4. Direct buildSessionConfig unit-test fallback resolves once when activeBindings has no entry.
	settingsMu.Lock()
	activeSettings = config.CloneUserSettings(overrideSettings)
	settingsMu.Unlock()
	directCfg := runner.buildSessionConfig(flow.AgentNodeRequest{SessionID: "flow:direct-unit", WorktreePath: workDir})
	if got := providerCalls.Load(); got != 4 {
		t.Fatalf("settingsProvider calls after direct buildSessionConfig = %d, want 4", got)
	}
	if directCfg.EngineID != "eng-override" || directCfg.ModelID != "model-override" || directCfg.Effort != "high" || directCfg.Profile.ProfileID != "prof-override" || directCfg.AgentLanguage != "" {
		t.Fatalf("direct buildSessionConfig mismatch: engine=%q model=%q effort=%q profile=%q agentLang=%q",
			directCfg.EngineID, directCfg.ModelID, directCfg.Effort, directCfg.Profile.ProfileID, directCfg.AgentLanguage)
	}
}

type recordingWorkerStopper struct {
	mu      sync.Mutex
	stopped []string
	errByID map[string]error
}

func (r *recordingWorkerStopper) StopSession(_ context.Context, sessionID string) error {
	r.mu.Lock()
	r.stopped = append(r.stopped, sessionID)
	err := r.errByID[sessionID]
	r.mu.Unlock()
	return err
}

func (r *recordingWorkerStopper) stoppedSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.stopped)
	slices.Sort(out)
	return out
}

type recordingWorkerDeleter struct {
	recordingWorkerStopper
	delMu   sync.Mutex
	deleted []string
}

func (r *recordingWorkerDeleter) DeleteSession(_ context.Context, sessionID string) error {
	r.delMu.Lock()
	r.deleted = append(r.deleted, sessionID)
	r.delMu.Unlock()
	return nil
}

func (r *recordingWorkerDeleter) deletedSnapshot() []string {
	r.delMu.Lock()
	defer r.delMu.Unlock()
	out := slices.Clone(r.deleted)
	slices.Sort(out)
	return out
}

func TestDaemonSweepsStopWorkersCleanCheckpointRefsAndPublishBusEvents(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	dataDir := filepath.Join(dataHome, "ace-lab")
	runtimeDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo-sweep")
	for _, d := range []string{
		homeDir, cfgHome, dataDir, runtimeDir, repoDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"), filepath.Join(dataDir, "worktrees"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@ace-lab.local")
	runGit(repoDir, "config", "user.name", "ace-lab-test")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit(repoDir, "add", "app.txt")
	runGit(repoDir, "commit", "-m", "initial")

	nowUnix := int64(1750000000)
	clk := config.NewFakeClock(time.Unix(nowUnix, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	projID := "proj-sweep"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES (?, 'SWP', 'app', 'Sweep Project', ?, 'aqua', ?);`,
		projID, repoDir, nowUnix-86400,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	bus := notify.NewEventBus(64)
	sub := bus.Subscribe(64)
	defer sub.Close()
	drainBus := func() []notify.Event {
		var evs []notify.Event
		for {
			select {
			case ev := <-sub.C():
				evs = append(evs, ev)
			default:
				return evs
			}
		}
	}

	sink := &daemonTestResolveSink{}
	outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clk))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	cpMgr := ship.NewCheckpointManager(store, runtimeDir, ship.WithClock(clk))
	flowEngine, err := flow.NewFlowEngine(store,
		flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")),
		flow.WithClock(clk),
		flow.WithOutbox(outbox),
		flow.WithEventBus(bus),
		flow.WithCheckpoints(cpMgr),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	const (
		flowSessTTL    = int64(2 * 3600)
		autoArchiveTTL = int64(12 * 3600)
	)
	sessFlowExpired := "flow:run-evict:expired"
	sessFlowNoWorker := "flow:run-evict:no-worker"
	sessFlowKeep := "flow:run-evict:keep"
	sessWebExpired := "web-evict-expired"
	sessWebKeep := "web-evict-keep"
	sessWebArchived := "web-evict-archived"

	// Seed git-backed expired flow session with 2 checkpoints, then point worktree_path at a removed dir
	// so resolveSessionRepoPath exercises projects.root_path lookup.
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: sessFlowExpired, PrimaryProjectID: &projID, Title: "expired git flow",
		Source: "flow", WorktreePath: repoDir, EngineID: "eng", ModelID: "mod",
		BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: nowUnix - flowSessTTL,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessFlowExpired, err)
	}
	for turn := 1; turn <= 2; turn++ {
		if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte(fmt.Sprintf("expired turn %d\n", turn)), 0o644); err != nil {
			t.Fatalf("write app.txt: %v", err)
		}
		if _, err := cpMgr.CaptureCheckpoint(ctx, ship.CaptureCheckpointRequest{
			SessionID: sessFlowExpired, PrimaryProjectID: &projID, WorktreePath: repoDir,
			TurnSeq: turn, UserPromptRaw: fmt.Sprintf("turn %d", turn),
		}); err != nil {
			t.Fatalf("CaptureCheckpoint(%s, %d): %v", sessFlowExpired, turn, err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET worktree_path = ? WHERE id = ?;`,
		filepath.Join(dataDir, "worktrees", "already-removed"), sessFlowExpired,
	); err != nil {
		t.Fatalf("update worktree_path for %s: %v", sessFlowExpired, err)
	}

	// Seed non-expired git-backed flow session with 1 checkpoint that must survive untouched.
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: sessFlowKeep, PrimaryProjectID: &projID, Title: "kept git flow",
		Source: "flow", WorktreePath: repoDir, EngineID: "eng", ModelID: "mod",
		BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: nowUnix - (flowSessTTL - 1),
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessFlowKeep, err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("keep turn 1\n"), 0o644); err != nil {
		t.Fatalf("write app.txt keep: %v", err)
	}
	if _, err := cpMgr.CaptureCheckpoint(ctx, ship.CaptureCheckpointRequest{
		SessionID: sessFlowKeep, PrimaryProjectID: &projID, WorktreePath: repoDir,
		TurnSeq: 1, UserPromptRaw: "keep 1",
	}); err != nil {
		t.Fatalf("CaptureCheckpoint(%s): %v", sessFlowKeep, err)
	}

	// Seed projectless expired flow session whose StopSession returns acp.ErrSessionNotFound (must be ignored).
	scratchDir := filepath.Join(dataDir, "scratch", safeScratchSegment(sessFlowNoWorker))
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatalf("mkdir scratchDir: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: sessFlowNoWorker, Title: "expired scratch flow", Source: "flow",
		WorktreePath: scratchDir, EngineID: "eng", ModelID: "mod",
		BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: nowUnix - flowSessTTL,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessFlowNoWorker, err)
	}

	// Seed user sessions: one expired idle (auto-archived), one fresh idle (kept), one already archived (untouched).
	webExpiredAt := nowUnix - autoArchiveTTL
	webKeepAt := nowUnix - (autoArchiveTTL - 1)
	for _, rec := range []db.SessionRecord{
		{ID: sessWebExpired, Title: "expired user", Source: "web", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: webExpiredAt},
		{ID: sessWebKeep, Title: "kept user", Source: "web", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: webKeepAt},
		{ID: sessWebArchived, Title: "already archived", Source: "web", EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof", AttentionState: "archived", UpdatedAt: nowUnix - autoArchiveTTL - 3600},
	} {
		if err := store.InsertSession(ctx, rec); err != nil {
			t.Fatalf("InsertSession %s: %v", rec.ID, err)
		}
	}

	// Confirm checkpoint refs exist before sweep.
	if got := strings.Fields(runGit(repoDir, "for-each-ref", "--format=%(refname)", "refs/ace/cp/flow_run-evict_expired/")); !slices.Equal(got, []string{
		"refs/ace/cp/flow_run-evict_expired/1",
		"refs/ace/cp/flow_run-evict_expired/2",
	}) {
		t.Fatalf("pre-sweep expired refs = %v, want turns 1 and 2", got)
	}
	if got := strings.Fields(runGit(repoDir, "for-each-ref", "--format=%(refname)", "refs/ace/cp/flow_run-evict_keep/")); !slices.Equal(got, []string{
		"refs/ace/cp/flow_run-evict_keep/1",
	}) {
		t.Fatalf("pre-sweep keep refs = %v, want turn 1", got)
	}

	stopper := &recordingWorkerStopper{
		errByID: map[string]error{sessFlowNoWorker: acp.ErrSessionNotFound},
	}
	customSettings := config.DefaultUserSettings()
	customSettings.FlowSessionRetentionHours = 2
	customSettings.SessionAutoArchiveHours = 12

	var stderrBuf bytes.Buffer
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, customSettings, dataDir, runtimeDir, nowUnix, &stderrBuf, daemonSweepDeps{
		acpMgr: stopper,
		cpMgr:  cpMgr,
		bus:    bus,
	})
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected runDaemonFlowSweeps stderr: %s", stderrBuf.String())
	}

	wantStopped := []string{sessFlowExpired, sessFlowNoWorker, sessWebExpired}
	slices.Sort(wantStopped)
	if got := stopper.stoppedSnapshot(); !slices.Equal(got, wantStopped) {
		t.Fatalf("StopSession calls = %v, want %v", got, wantStopped)
	}

	// Expired flow checkpoint refs must be deleted while kept flow checkpoint ref stays intact.
	if got := strings.Fields(runGit(repoDir, "for-each-ref", "--format=%(refname)", "refs/ace/cp/flow_run-evict_expired/")); len(got) != 0 {
		t.Fatalf("expired flow refs remained after sweep: %v", got)
	}
	if got := strings.Fields(runGit(repoDir, "for-each-ref", "--format=%(refname)", "refs/ace/cp/flow_run-evict_keep/")); !slices.Equal(got, []string{
		"refs/ace/cp/flow_run-evict_keep/1",
	}) {
		t.Fatalf("kept flow refs altered by sweep: %v", got)
	}

	// Verify exact EventBus notifications for both purged flow sessions and auto-archived user session.
	events := drainBus()
	if len(events) != 3 {
		t.Fatalf("EventBus event count = %d, want 3: %+v", len(events), events)
	}
	bySession := make(map[string]notify.Event, len(events))
	for _, ev := range events {
		bySession[ev.SessionID] = ev
	}
	for _, purgedID := range []string{sessFlowExpired, sessFlowNoWorker} {
		ev, ok := bySession[purgedID]
		if !ok {
			t.Fatalf("missing EventBus notification for purged flow session %s", purgedID)
		}
		if ev.Kind != "session_updated" || ev.Layer != 1 || ev.Seq != 0 || ev.CreatedAt != nowUnix || ev.Summary != "Expired flow session purged." {
			t.Fatalf("purged EventBus event for %s = %+v", purgedID, ev)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
			t.Fatalf("decode purge payload for %s: %v", purgedID, err)
		}
		if payload["deleted"] != true || payload["reason"] != "flow_session_retention" {
			t.Fatalf("purge payload for %s = %+v", purgedID, payload)
		}
	}
	archEv, ok := bySession[sessWebExpired]
	if !ok {
		t.Fatalf("missing EventBus notification for auto-archived user session %s", sessWebExpired)
	}
	if archEv.Kind != "session_updated" || archEv.Layer != 1 || archEv.Seq != 0 || archEv.CreatedAt != nowUnix || archEv.Summary != "Idle session auto-archived." {
		t.Fatalf("auto-archive EventBus event = %+v", archEv)
	}
	var archPayload map[string]any
	if err := json.Unmarshal([]byte(archEv.Payload), &archPayload); err != nil {
		t.Fatalf("decode auto-archive payload: %v", err)
	}
	if archPayload["attention_state"] != "archived" || archPayload["reason"] != "session_auto_archive" {
		t.Fatalf("auto-archive payload = %+v", archPayload)
	}

	// Verify SQLite state and idempotent second sweep (0 extra StopSession / EventBus side effects).
	var gotState string
	var gotUpdatedAt int64
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, sessWebExpired).Scan(&gotState, &gotUpdatedAt); err != nil || gotState != "archived" || gotUpdatedAt != webExpiredAt {
		t.Fatalf("%s state=(%q, %d) err=%v, want (archived, %d)", sessWebExpired, gotState, gotUpdatedAt, err, webExpiredAt)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, updated_at FROM sessions WHERE id = ?;`, sessWebKeep).Scan(&gotState, &gotUpdatedAt); err != nil || gotState != "idle" || gotUpdatedAt != webKeepAt {
		t.Fatalf("%s state=(%q, %d) err=%v, want (idle, %d)", sessWebKeep, gotState, gotUpdatedAt, err, webKeepAt)
	}
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, customSettings, dataDir, runtimeDir, nowUnix, &stderrBuf, daemonSweepDeps{
		acpMgr: stopper,
		cpMgr:  cpMgr,
		bus:    bus,
	})
	if stderrBuf.Len() != 0 || len(stopper.stoppedSnapshot()) != 3 || len(drainBus()) != 0 {
		t.Fatalf("idempotent re-sweep caused unexpected side effects: stderr=%q stopped=%v", stderrBuf.String(), stopper.stoppedSnapshot())
	}

	// Direct sweepExpiredFlowSessionsWithTTL + sweepAutoArchiveSessions with DeleteSession-capable acpMgr
	// (matching *acp.WorkerManager): purge prefers DeleteSession, auto-archive calls StopSession.
	wtDir := filepath.Join(dataDir, "worktrees", "wt-direct-sweep")
	runGit(repoDir, "worktree", "add", "-b", "ace/direct-sweep", wtDir, "HEAD")
	sessFlowDirect := "flow:run-evict:direct"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: sessFlowDirect, PrimaryProjectID: &projID, Title: "direct flow purge",
		Source: "flow", WorktreePath: wtDir, EngineID: "eng", ModelID: "mod",
		BehaviorProfileID: "prof", AttentionState: "idle", UpdatedAt: nowUnix - flowSessTTL,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessFlowDirect, err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte("direct turn 1\n"), 0o644); err != nil {
		t.Fatalf("write wt app.txt: %v", err)
	}
	if _, err := cpMgr.CaptureCheckpoint(ctx, ship.CaptureCheckpointRequest{
		SessionID: sessFlowDirect, PrimaryProjectID: &projID, WorktreePath: wtDir,
		TurnSeq: 1, UserPromptRaw: "direct 1",
	}); err != nil {
		t.Fatalf("CaptureCheckpoint(%s): %v", sessFlowDirect, err)
	}
	sessWebDirect := "web-evict-direct"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: sessWebDirect, Title: "direct user archive", Source: "web",
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "idle", UpdatedAt: nowUnix - autoArchiveTTL,
	}); err != nil {
		t.Fatalf("InsertSession %s: %v", sessWebDirect, err)
	}

	deleter := &recordingWorkerDeleter{}
	purgedN, err := sweepExpiredFlowSessionsWithTTL(ctx, store, outbox, dataDir, runtimeDir, nowUnix, flowSessTTL, daemonSweepDeps{
		acpMgr: deleter,
		cpMgr:  cpMgr,
		bus:    bus,
	})
	if err != nil || purgedN != 1 {
		t.Fatalf("sweepExpiredFlowSessionsWithTTL = (%d, %v), want (1, nil)", purgedN, err)
	}
	if got := deleter.deletedSnapshot(); !slices.Equal(got, []string{sessFlowDirect}) {
		t.Fatalf("DeleteSession calls = %v, want [%s]", got, sessFlowDirect)
	}
	if got := deleter.stoppedSnapshot(); len(got) != 0 {
		t.Fatalf("expected DeleteSession preferred over StopSession on flow purge, got StopSession=%v", got)
	}
	if got := strings.Fields(runGit(repoDir, "for-each-ref", "--format=%(refname)", "refs/ace/cp/flow_run-evict_direct/")); len(got) != 0 {
		t.Fatalf("direct flow refs remained after sweep: %v", got)
	}
	directPurgeEvs := drainBus()
	if len(directPurgeEvs) != 1 || directPurgeEvs[0].SessionID != sessFlowDirect || directPurgeEvs[0].Kind != "session_updated" {
		t.Fatalf("direct flow purge EventBus events = %+v", directPurgeEvs)
	}

	archivedN, err := sweepAutoArchiveSessions(ctx, store, outbox, nowUnix, autoArchiveTTL, daemonSweepDeps{
		acpMgr: deleter,
		cpMgr:  cpMgr,
		bus:    bus,
	})
	if err != nil || archivedN != 1 {
		t.Fatalf("sweepAutoArchiveSessions = (%d, %v), want (1, nil)", archivedN, err)
	}
	if got := deleter.stoppedSnapshot(); !slices.Equal(got, []string{sessWebDirect}) {
		t.Fatalf("StopSession calls after auto-archive = %v, want [%s]", got, sessWebDirect)
	}
	if got := deleter.deletedSnapshot(); !slices.Equal(got, []string{sessFlowDirect}) {
		t.Fatalf("auto-archive unexpectedly called DeleteSession: %v", got)
	}
	directArchEvs := drainBus()
	if len(directArchEvs) != 1 || directArchEvs[0].SessionID != sessWebDirect || directArchEvs[0].Kind != "session_updated" {
		t.Fatalf("direct auto-archive EventBus events = %+v", directArchEvs)
	}
}

type stubConsolidationRunner struct {
	calls  int
	runErr error
}

func (s *stubConsolidationRunner) IsDraining() bool { return false }
func (s *stubConsolidationRunner) RunConsolidation(_ context.Context, _ gate.ConsolidationRequest) (gate.ConsolidationReport, error) {
	s.calls++
	if s.runErr != nil {
		return gate.ConsolidationReport{}, s.runErr
	}
	return gate.ConsolidationReport{Scope: "global"}, nil
}

type quotaCheckCall struct {
	engineID string
	modelID  string
}

type recordingQuotaGuard struct {
	mu      sync.Mutex
	calls   []quotaCheckCall
	results map[string]quota.Status
	errs    map[string]error
	snaps   []quota.Status
}

func (g *recordingQuotaGuard) CheckBeforeTurn(_ context.Context, engineID, modelID string) (quota.Status, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, quotaCheckCall{engineID: engineID, modelID: modelID})
	key := engineID + "|" + modelID
	if err, ok := g.errs[key]; ok && err != nil {
		return quota.Status{Allowed: false}, err
	}
	if st, ok := g.results[key]; ok {
		return st, nil
	}
	return quota.Status{Allowed: false}, nil
}

func (g *recordingQuotaGuard) RecordUsage(string, int64, float64) {}
func (g *recordingQuotaGuard) Record429(string)                   {}
func (g *recordingQuotaGuard) Snapshot() []quota.Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.snaps)
}

func (g *recordingQuotaGuard) takeCalls() []quotaCheckCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := slices.Clone(g.calls)
	g.calls = nil
	return out
}

func TestIdleConsolidationInProgressSkipAndAdjudicatorQuota(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	nowUnix := int64(1790001000)

	if _, _, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "idle-inprogress-and-quota-test",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Pending proposal for idle consolidation",
		Lesson:          "Verify quiet skip on ErrConsolidationInProgress and adjudicator quota routing",
		Confidence:      "medium",
		ProposedContent: "Verify quiet skip on ErrConsolidationInProgress and adjudicator quota routing",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix,
	}); err != nil {
		t.Fatalf("InsertKnowledgeProposal: %v", err)
	}

	makeBundle := func(adjEngine, adjModel string) *config.Bundle {
		lcfg := config.DefaultLearningConfig()
		lcfg.AdjudicatorEngine = adjEngine
		lcfg.AdjudicatorModel = adjModel
		return &config.Bundle{
			Daemon: config.DaemonConfig{
				Quota:    config.QuotaConfig{Mode: "command"},
				Learning: lcfg,
			},
			Engines: config.EnginesConfig{
				Engines: map[string]config.EngineSpec{
					"eng-rev":       {},
					"eng-adj":       {},
					"eng-cat":       {},
					"eng-ro":        {},
					"eng-ro-a":      {},
					"eng-ro-b":      {},
					"eng-unlimited": {UnlimitedQuota: true},
				},
			},
			Profiles: map[string]config.ModelBehaviorProfile{
				"prof-ro": {
					ProfileID: "prof-ro",
					EditStrategy: config.EditStrategyConfig{
						Mode: "read_only",
					},
				},
			},
			Routing: config.RoutingConfig{
				Roles: map[config.RoleID]config.RoleBinding{
					config.RoleReviewer: {Engine: "eng-rev", Model: "model-rev"},
				},
				Models: []config.ModelCatalogEntry{
					{Engine: "eng-cat", Model: "model-cat"},
					{Engine: "eng-unlimited", Model: "model-cat-unlimited"},
				},
				OptionalProfiles: map[string]config.RoleBinding{
					"opt-ro-only":      {Engine: "eng-ro", Model: "model-ro-only", BehaviorProfile: "prof-ro"},
					"opt-ro-unlimited": {Engine: "eng-unlimited", Model: "model-ro-unlimited", BehaviorProfile: "prof-ro"},
					"opt-b-ro":         {Engine: "eng-ro-b", Model: "model-ro-shared", BehaviorProfile: "prof-ro"},
					"opt-a-ro":         {Engine: "eng-ro-a", Model: "model-ro-shared", BehaviorProfile: "prof-ro"},
				},
			},
		}
	}

	// (a) Direct and wrapped gate.ErrConsolidationInProgress and server.ErrServerDraining skip quietly with 0 stderr and no state mutation.
	runner := &stubConsolidationRunner{runErr: gate.ErrConsolidationInProgress}
	var stderrBuf bytes.Buffer
	baseBundle := makeBundle("", "")
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: baseBundle,
	})
	if runner.calls != 1 || stderrBuf.Len() != 0 {
		t.Fatalf("direct ErrConsolidationInProgress: calls=%d stderr=%q, want calls=1 stderr=\"\"", runner.calls, stderrBuf.String())
	}
	var savedState sleepTimeConsolidationState
	found, err := store.LoadAppSettingJSON(ctx, consolidationStateSettingKey, &savedState)
	if err != nil || found {
		t.Fatalf("state after ErrConsolidationInProgress = (found=%v, err=%v), want (false, nil)", found, err)
	}

	runner.runErr = fmt.Errorf("manual run active: %w", gate.ErrConsolidationInProgress)
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: baseBundle,
	})
	if runner.calls != 2 || stderrBuf.Len() != 0 {
		t.Fatalf("wrapped ErrConsolidationInProgress: calls=%d stderr=%q, want calls=2 stderr=\"\"", runner.calls, stderrBuf.String())
	}

	runner.runErr = server.ErrServerDraining
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: baseBundle,
	})
	if runner.calls != 3 || stderrBuf.Len() != 0 {
		t.Fatalf("direct ErrServerDraining: calls=%d stderr=%q, want calls=3 stderr=\"\"", runner.calls, stderrBuf.String())
	}
	found, err = store.LoadAppSettingJSON(ctx, consolidationStateSettingKey, &savedState)
	if err != nil || found {
		t.Fatalf("state after ErrServerDraining = (found=%v, err=%v), want (false, nil)", found, err)
	}

	runner.runErr = fmt.Errorf("shutdown race: %w", server.ErrServerDraining)
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: baseBundle,
	})
	if runner.calls != 4 || stderrBuf.Len() != 0 {
		t.Fatalf("wrapped ErrServerDraining: calls=%d stderr=%q, want calls=4 stderr=\"\"", runner.calls, stderrBuf.String())
	}

	// Negative control: genuine consolidation errors still log to stderr.
	runner.runErr = errors.New("synthetic adjudicator error")
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: baseBundle,
	})
	if runner.calls != 5 || !strings.Contains(stderrBuf.String(), "sleep-time consolidation: synthetic adjudicator error") {
		t.Fatalf("genuine error: calls=%d stderr=%q, want calls=5 with error logged", runner.calls, stderrBuf.String())
	}

	// Verify read_only optional_profiles are absent from ResolvedModelCatalog() so resolveAdjudicatorQuotaTarget exercises its optional_profiles fallback.
	if _, inCat := baseBundle.FindModelCatalogEntry("", "model-ro-only"); inCat {
		t.Fatalf("expected read_only optional_profile model-ro-only to be absent from ResolvedModelCatalog")
	}
	if gotEng, gotMod := resolveAdjudicatorQuotaTarget(makeBundle("", "model-ro-only")); gotEng != "eng-ro" || gotMod != "model-ro-only" {
		t.Fatalf("resolveAdjudicatorQuotaTarget(read_only optional_profile) = (%q, %q), want (eng-ro, model-ro-only)", gotEng, gotMod)
	}
	if gotEng, gotMod := resolveAdjudicatorQuotaTarget(makeBundle("", "model-ro-shared")); gotEng != "eng-ro-a" || gotMod != "model-ro-shared" {
		t.Fatalf("resolveAdjudicatorQuotaTarget(sorted optional_profiles tie-break) = (%q, %q), want (eng-ro-a, model-ro-shared)", gotEng, gotMod)
	}

	// (b) isAdjudicatorQuotaHealthy probes [learning] adjudicator overrides and falls back cleanly.
	qg := &recordingQuotaGuard{
		results: map[string]quota.Status{
			"eng-rev|model-rev":        {Allowed: false},
			"eng-rev|model-adj":        {Allowed: true},
			"eng-cat|model-cat":        {Allowed: true},
			"eng-ro|model-ro-only":     {Allowed: true},
			"eng-ro-a|model-ro-shared": {Allowed: true},
			"eng-adj|model-adj":        {Allowed: true},
			"eng-adj|model-rev":        {Allowed: true},
		},
	}
	probeCases := []struct {
		name      string
		adjEngine string
		adjModel  string
		wantOK    bool
		wantCalls []quotaCheckCall
	}{
		{"default_reviewer", "", "", false, []quotaCheckCall{{engineID: "eng-rev", modelID: "model-rev"}}},
		{"model_override_reviewer_engine", "", "model-adj", true, []quotaCheckCall{{engineID: "eng-rev", modelID: "model-adj"}}},
		{"model_override_catalog_engine", "", "model-cat", true, []quotaCheckCall{{engineID: "eng-cat", modelID: "model-cat"}}},
		{"model_override_readonly_optional_profile", "", "model-ro-only", true, []quotaCheckCall{{engineID: "eng-ro", modelID: "model-ro-only"}}},
		{"model_override_readonly_optional_sorted", "", "model-ro-shared", true, []quotaCheckCall{{engineID: "eng-ro-a", modelID: "model-ro-shared"}}},
		{"explicit_engine_and_model", "eng-adj", "model-adj", true, []quotaCheckCall{{engineID: "eng-adj", modelID: "model-adj"}}},
		{"explicit_engine_reviewer_model", "eng-adj", "", true, []quotaCheckCall{{engineID: "eng-adj", modelID: "model-rev"}}},
		{"explicit_unlimited_engine", "eng-unlimited", "model-adj", true, nil},
		{"catalog_unlimited_engine", "", "model-cat-unlimited", true, nil},
		{"readonly_optional_unlimited_engine", "", "model-ro-unlimited", true, nil},
	}
	for _, tc := range probeCases {
		if got := isAdjudicatorQuotaHealthy(ctx, makeBundle(tc.adjEngine, tc.adjModel), qg); got != tc.wantOK {
			t.Fatalf("isAdjudicatorQuotaHealthy(%s) = %v, want %v", tc.name, got, tc.wantOK)
		}
		if calls := qg.takeCalls(); !slices.Equal(calls, tc.wantCalls) {
			t.Fatalf("isAdjudicatorQuotaHealthy(%s) calls = %+v, want %+v", tc.name, calls, tc.wantCalls)
		}
	}

	// (c) End-to-end maybeRunIdleConsolidation gates on adjudicator_model quota rather than reviewer model.
	qgGate := &recordingQuotaGuard{
		results: map[string]quota.Status{
			"eng-rev|model-rev": {Allowed: true},
			"eng-rev|model-adj": {Allowed: false},
		},
	}
	gateRunner := &stubConsolidationRunner{}
	stderrBuf.Reset()
	adjBundle := makeBundle("", "model-adj")
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:        gateRunner,
		quotaGuard: qgGate,
		bundle:     adjBundle,
	})
	if gateRunner.calls != 0 || stderrBuf.Len() != 0 {
		t.Fatalf("denied adjudicator_model should skip consolidation: calls=%d stderr=%q", gateRunner.calls, stderrBuf.String())
	}
	if calls := qgGate.takeCalls(); !slices.Equal(calls, []quotaCheckCall{{engineID: "eng-rev", modelID: "model-adj"}}) {
		t.Fatalf("idle sweep quota probe calls = %+v, want [(eng-rev, model-adj)]", calls)
	}

	qgGate.results["eng-rev|model-rev"] = quota.Status{Allowed: false}
	qgGate.results["eng-rev|model-adj"] = quota.Status{Allowed: true}
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:        gateRunner,
		quotaGuard: qgGate,
		bundle:     adjBundle,
	})
	if gateRunner.calls != 1 || stderrBuf.Len() != 0 {
		t.Fatalf("allowed adjudicator_model should run consolidation once: calls=%d stderr=%q", gateRunner.calls, stderrBuf.String())
	}
	if calls := qgGate.takeCalls(); !slices.Equal(calls, []quotaCheckCall{{engineID: "eng-rev", modelID: "model-adj"}}) {
		t.Fatalf("idle sweep allowed quota probe calls = %+v, want [(eng-rev, model-adj)]", calls)
	}
}

func TestIdleConsolidationGatesPendingCheckOnAutoAdjudicate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	nowUnix := int64(1790000000)

	if _, _, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "idle-sweep-gate-test",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Pending proposal",
		Lesson:          "Check AutoAdjudicate before triggering idle consolidation",
		Confidence:      "medium",
		ProposedContent: "Check AutoAdjudicate before triggering idle consolidation",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix,
	}); err != nil {
		t.Fatalf("InsertKnowledgeProposal: %v", err)
	}

	runner := &stubConsolidationRunner{}
	var stderrBuf bytes.Buffer
	disabledSettings := config.DefaultUserSettings()
	disabledSettings.AutoAdjudicate = false
	enabledBundle := &config.Bundle{
		Daemon: config.DaemonConfig{Learning: config.DefaultLearningConfig()},
	}
	maybeRunIdleConsolidation(ctx, store, disabledSettings, nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: enabledBundle,
	})
	if runner.calls != 0 || stderrBuf.Len() != 0 {
		t.Fatalf("settings.AutoAdjudicate=false should skip pending-only consolidation, calls=%d stderr=%q", runner.calls, stderrBuf.String())
	}

	disabledBundle := &config.Bundle{
		Daemon: config.DaemonConfig{Learning: config.DefaultLearningConfig()},
	}
	disabledBundle.Daemon.Learning.AutoAdjudicate = false
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: disabledBundle,
	})
	if runner.calls != 0 || stderrBuf.Len() != 0 {
		t.Fatalf("bundle.Learning.AutoAdjudicate=false should skip pending-only consolidation, calls=%d stderr=%q", runner.calls, stderrBuf.String())
	}

	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: enabledBundle,
	})
	if runner.calls != 1 || stderrBuf.Len() != 0 {
		t.Fatalf("effective AutoAdjudicate=true should trigger consolidation once, calls=%d stderr=%q", runner.calls, stderrBuf.String())
	}
}

func TestIdleConsolidationFullAutoConsolidateDetectsDeferredHumanProposal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	nowUnix := int64(1790002000)

	_, propID, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "idle-sweep-defer-human-test",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Deferred-to-human pending proposal",
		Lesson:          "FullAutoConsolidate should re-detect defer_human proposals during idle sweeps",
		Confidence:      "medium",
		ProposedContent: "FullAutoConsolidate should re-detect defer_human proposals during idle sweeps",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix,
	})
	if err != nil {
		t.Fatalf("InsertKnowledgeProposal: %v", err)
	}
	if err := store.RecordProposalAdjudication(ctx, propID, "pending", "pass", "auto",
		`{"outcome":"defer_human","reason":"needs human"}`, nowUnix+10); err != nil {
		t.Fatalf("RecordProposalAdjudication(defer_human): %v", err)
	}

	// The legacy (FullAutoConsolidate=false) listing must not see the defer_human row,
	// while the full-auto listing must.
	legacyPending, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 10, nowUnix+100, false)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(includeDeferredHuman=false): %v", err)
	}
	if len(legacyPending) != 0 {
		t.Fatalf("legacy pending list = %d rows, want 0 (defer_human excluded)", len(legacyPending))
	}
	fullAutoPending, err := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 10, nowUnix+100, true)
	if err != nil {
		t.Fatalf("ListUnadjudicatedProposalsWithOptions(includeDeferredHuman=true): %v", err)
	}
	if len(fullAutoPending) != 1 {
		t.Fatalf("full-auto pending list = %d rows, want 1 (defer_human included)", len(fullAutoPending))
	}

	runner := &stubConsolidationRunner{}
	var stderrBuf bytes.Buffer
	bundle := &config.Bundle{
		Daemon: config.DaemonConfig{Learning: config.DefaultLearningConfig()},
	}

	// (a) FullAutoConsolidate=false: the defer_human proposal is invisible, so no consolidation run.
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix+100, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: bundle,
	})
	if runner.calls != 0 || stderrBuf.Len() != 0 {
		t.Fatalf("FullAutoConsolidate=false should skip defer_human-only consolidation, calls=%d stderr=%q", runner.calls, stderrBuf.String())
	}

	// (b) FullAutoConsolidate=true with AutoAdjudicate=true: the defer_human proposal triggers one run.
	fullAutoSettings := config.DefaultUserSettings()
	fullAutoSettings.AutoAdjudicate = true
	fullAutoSettings.FullAutoConsolidate = true
	maybeRunIdleConsolidation(ctx, store, fullAutoSettings, nowUnix+100, &stderrBuf, daemonSweepDeps{
		srv:    runner,
		bundle: bundle,
	})
	if runner.calls != 1 || stderrBuf.Len() != 0 {
		t.Fatalf("FullAutoConsolidate=true should trigger consolidation once, calls=%d stderr=%q", runner.calls, stderrBuf.String())
	}
}

func TestCtlConsolidateFlagsAndBoundsTriModal(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "run")
	for _, d := range []string{homeDir, cfgHome, dataHome, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	tokenFile := filepath.Join(tmp, "auth.token")
	if err := os.WriteFile(tokenFile, []byte("ctl-consolidate-secret\n"), 0o600); err != nil {
		t.Fatalf("write auth token file: %v", err)
	}

	type capturedCall struct {
		method, path, authHeader, contentType string
		body                                  []byte
	}
	var (
		hits     atomic.Int32
		mu       sync.Mutex
		captured []capturedCall
	)
	const compactResp = `{"scope":"global","dry_run":false,"epoch":4,"approved":2,"rejected":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rawBody, rerr := io.ReadAll(r.Body)
		cerr := r.Body.Close()
		if rerr != nil || cerr != nil {
			t.Errorf("read/close request body: read=%v close=%v", rerr, cerr)
		}
		mu.Lock()
		captured = append(captured, capturedCall{
			method:      r.Method,
			path:        r.URL.Path,
			authHeader:  r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        rawBody,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(compactResp)); werr != nil {
			t.Errorf("write consolidate mock response: %v", werr)
		}
	}))
	defer srv.Close()

	// (a) Default invocation omits max_batches when 0 and pretty-prints JSON response.
	var out bytes.Buffer
	if err := ctlConsolidate([]string{"--addr", srv.URL, "--auth-token-file", tokenFile}, &out); err != nil {
		t.Fatalf("default ctlConsolidate failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("default ctlConsolidate HTTP hits = %d, want 1", got)
	}
	mu.Lock()
	callA := captured[0]
	mu.Unlock()
	if callA.method != http.MethodPost || callA.path != "/api/v1/ops/consolidate" || callA.authHeader != "Bearer ctl-consolidate-secret" || callA.contentType != "application/json" {
		t.Fatalf("default request headers/route mismatch: %+v", callA)
	}
	var bodyA map[string]any
	if err := json.Unmarshal(callA.body, &bodyA); err != nil {
		t.Fatalf("decode default request body: %v (raw=%s)", err, string(callA.body))
	}
	if _, hasMaxBatches := bodyA["max_batches"]; hasMaxBatches {
		t.Fatalf("default ctlConsolidate must omit max_batches when 0, got body=%s", string(callA.body))
	}
	if len(bodyA) != 2 || bodyA["project_id"] != "" || bodyA["dry_run"] != false {
		t.Fatalf("default request body = %+v, want {project_id:\"\", dry_run:false}", bodyA)
	}
	wantPretty := "{\n  \"scope\": \"global\",\n  \"dry_run\": false,\n  \"epoch\": 4,\n  \"approved\": 2,\n  \"rejected\": 1\n}\n"
	if out.String() != wantPretty {
		t.Fatalf("default ctlConsolidate stdout =\n%q\nwant pretty-printed JSON:\n%q", out.String(), wantPretty)
	}

	// (b) Explicit --max-batches 3 --project proj-1 --dry-run (plus upper valid boundary --max-batches 20).
	out.Reset()
	if err := ctlConsolidate([]string{"--addr", srv.URL, "--auth-token-file", tokenFile, "--max-batches", "3", "--project", "proj-1", "--dry-run"}, &out); err != nil {
		t.Fatalf("ctlConsolidate --max-batches 3 failed: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("HTTP hits after --max-batches 3 = %d, want 2", got)
	}
	mu.Lock()
	callB := captured[1]
	mu.Unlock()
	if callB.method != http.MethodPost || callB.path != "/api/v1/ops/consolidate" || callB.authHeader != "Bearer ctl-consolidate-secret" {
		t.Fatalf("explicit flags request mismatch: %+v", callB)
	}
	var bodyB map[string]any
	if err := json.Unmarshal(callB.body, &bodyB); err != nil {
		t.Fatalf("decode explicit request body: %v (raw=%s)", err, string(callB.body))
	}
	if len(bodyB) != 3 || bodyB["max_batches"] != float64(3) || bodyB["project_id"] != "proj-1" || bodyB["dry_run"] != true {
		t.Fatalf("explicit request body = %+v, want {max_batches:3, project_id:\"proj-1\", dry_run:true}", bodyB)
	}
	if out.String() != wantPretty {
		t.Fatalf("explicit ctlConsolidate stdout =\n%q\nwant:\n%q", out.String(), wantPretty)
	}

	out.Reset()
	if err := ctlConsolidate([]string{"--addr", srv.URL, "--auth-token-file", tokenFile, "--max-batches", "20"}, &out); err != nil {
		t.Fatalf("ctlConsolidate --max-batches 20 failed: %v", err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("HTTP hits after --max-batches 20 = %d, want 3", got)
	}
	mu.Lock()
	callBound := captured[2]
	mu.Unlock()
	var bodyBound map[string]any
	if err := json.Unmarshal(callBound.body, &bodyBound); err != nil {
		t.Fatalf("decode boundary request body: %v (raw=%s)", err, string(callBound.body))
	}
	if len(bodyBound) != 3 || bodyBound["max_batches"] != float64(20) || bodyBound["project_id"] != "" || bodyBound["dry_run"] != false {
		t.Fatalf("boundary request body = %+v, want {max_batches:20, project_id:\"\", dry_run:false}", bodyBound)
	}

	// (b2) --async sends "async": true and succeeds on 202 Accepted.
	var (
		asyncHits     atomic.Int32
		asyncMu       sync.Mutex
		asyncCaptured []capturedCall
	)
	const compactAsyncResp = `{"status":"running","job_id":"job-async-1","phase":"orient","project_id":"proj-1"}`
	asyncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asyncHits.Add(1)
		rawBody, rerr := io.ReadAll(r.Body)
		cerr := r.Body.Close()
		if rerr != nil || cerr != nil {
			t.Errorf("read/close async request body: read=%v close=%v", rerr, cerr)
		}
		asyncMu.Lock()
		asyncCaptured = append(asyncCaptured, capturedCall{
			method:      r.Method,
			path:        r.URL.Path,
			authHeader:  r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        rawBody,
		})
		asyncMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		if _, werr := w.Write([]byte(compactAsyncResp)); werr != nil {
			t.Errorf("write async consolidate mock response: %v", werr)
		}
	}))
	defer asyncSrv.Close()

	out.Reset()
	if err := ctlConsolidate([]string{"--addr", asyncSrv.URL, "--auth-token-file", tokenFile, "--async", "--project", "proj-1", "--max-batches", "4"}, &out); err != nil {
		t.Fatalf("ctlConsolidate --async failed: %v", err)
	}
	if got := asyncHits.Load(); got != 1 {
		t.Fatalf("asyncSrv HTTP hits = %d, want 1", got)
	}
	asyncMu.Lock()
	callAsync := asyncCaptured[0]
	asyncMu.Unlock()
	if callAsync.method != http.MethodPost || callAsync.path != "/api/v1/ops/consolidate" || callAsync.authHeader != "Bearer ctl-consolidate-secret" || callAsync.contentType != "application/json" {
		t.Fatalf("async request headers/route mismatch: %+v", callAsync)
	}
	var bodyAsync map[string]any
	if err := json.Unmarshal(callAsync.body, &bodyAsync); err != nil {
		t.Fatalf("decode async request body: %v (raw=%s)", err, string(callAsync.body))
	}
	if len(bodyAsync) != 4 || bodyAsync["async"] != true || bodyAsync["project_id"] != "proj-1" || bodyAsync["dry_run"] != false || bodyAsync["max_batches"] != float64(4) {
		t.Fatalf("async request body = %+v, want {async:true, project_id:\"proj-1\", dry_run:false, max_batches:4}", bodyAsync)
	}
	wantAsyncPretty := "{\n  \"status\": \"running\",\n  \"job_id\": \"job-async-1\",\n  \"phase\": \"orient\",\n  \"project_id\": \"proj-1\"\n}\n"
	if out.String() != wantAsyncPretty {
		t.Fatalf("ctlConsolidate --async stdout =\n%q\nwant:\n%q", out.String(), wantAsyncPretty)
	}

	out.Reset()
	if err := ctlConsolidate([]string{"--addr", asyncSrv.URL, "--auth-token-file", tokenFile, "--async"}, &out); err != nil {
		t.Fatalf("bare ctlConsolidate --async failed: %v", err)
	}
	if got := asyncHits.Load(); got != 2 {
		t.Fatalf("asyncSrv HTTP hits after bare --async = %d, want 2", got)
	}
	asyncMu.Lock()
	callAsyncBare := asyncCaptured[1]
	asyncMu.Unlock()
	var bodyAsyncBare map[string]any
	if err := json.Unmarshal(callAsyncBare.body, &bodyAsyncBare); err != nil {
		t.Fatalf("decode bare async request body: %v (raw=%s)", err, string(callAsyncBare.body))
	}
	if len(bodyAsyncBare) != 3 || bodyAsyncBare["async"] != true || bodyAsyncBare["project_id"] != "" || bodyAsyncBare["dry_run"] != false {
		t.Fatalf("bare async request body = %+v, want {async:true, project_id:\"\", dry_run:false}", bodyAsyncBare)
	}

	// (c) --timeout 80ms against an httptest handler blocked deterministically on <-r.Context().Done() (zero time.Sleep).
	var hangHits atomic.Int32
	hangEntered := make(chan struct{}, 1)
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hangHits.Add(1)
		_, rerr := io.Copy(io.Discard, r.Body)
		cerr := r.Body.Close()
		if rerr != nil || cerr != nil {
			t.Errorf("hangSrv drain/close body: read=%v close=%v", rerr, cerr)
		}
		select {
		case hangEntered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	out.Reset()
	timeoutErr := ctlConsolidate([]string{"--addr", hangSrv.URL, "--auth-token-file", tokenFile, "--timeout", "80ms"}, &out)
	if timeoutErr == nil {
		t.Fatalf("ctlConsolidate --timeout 80ms unexpectedly succeeded; stdout=%q", out.String())
	}
	if !errors.Is(timeoutErr, context.DeadlineExceeded) || !strings.Contains(timeoutErr.Error(), "ctl consolidate:") {
		t.Fatalf("ctlConsolidate --timeout 80ms err = %v, want wrapped context.DeadlineExceeded", timeoutErr)
	}
	if got := hangHits.Load(); got != 1 {
		t.Fatalf("hangSrv HTTP hits = %d, want 1", got)
	}
	select {
	case <-hangEntered:
	default:
		t.Fatalf("expected hangSrv handler to have entered before timeout")
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout on timeout error, got %q", out.String())
	}

	// (d) Rejection cases fail locally before auth token lookup and with HTTP hits strictly 0 (S9).
	var rejectHits atomic.Int32
	rejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejectHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer rejectSrv.Close()

	missingTokenFile := filepath.Join(tmp, "must-not-be-read.token")
	rejectCases := []struct {
		name    string
		extra   []string
		wantErr string
	}{
		{"async_with_dry_run", []string{"--async", "--dry-run"}, "ctl consolidate: --async cannot be combined with --dry-run"},
		{"max_batches_negative", []string{"--max-batches", "-1"}, "ctl consolidate: --max-batches must be between 0 and 20"},
		{"max_batches_over_cap", []string{"--max-batches", "21"}, "ctl consolidate: --max-batches must be between 0 and 20"},
		{"timeout_zero", []string{"--timeout", "0s"}, "ctl consolidate: --timeout must be > 0"},
		{"timeout_negative", []string{"--timeout", "-1s"}, "ctl consolidate: --timeout must be > 0"},
		{"unexpected_positional_arg", []string{"extra"}, "ctl consolidate: unexpected positional arguments: extra"},
	}
	for _, tc := range rejectCases {
		out.Reset()
		args := append([]string{"--addr", rejectSrv.URL, "--auth-token-file", missingTokenFile}, tc.extra...)
		err := ctlConsolidate(args, &out)
		if err == nil || err.Error() != tc.wantErr {
			t.Fatalf("reject case %s err = %v, want %q", tc.name, err, tc.wantErr)
		}
		if out.Len() != 0 {
			t.Fatalf("reject case %s wrote unexpected stdout=%q", tc.name, out.String())
		}
		if got := rejectHits.Load(); got != 0 {
			t.Fatalf("reject case %s sent %d HTTP requests, want 0", tc.name, got)
		}
	}
}

func writeMockAdjudicatorACP(t *testing.T, dir, name, replyText, capturePath string) string {
	t.Helper()
	escapedReply, err := json.Marshal(replyText)
	if err != nil {
		t.Fatalf("marshal mock adjudicator reply: %v", err)
	}
	shReply := "'" + strings.ReplaceAll(string(escapedReply), "'", `'\''`) + "'"
	script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/^{"jsonrpc":"2\.0","id":\([^,}]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"promptCapabilities":{"image":true,"embeddedContext":true},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"mock-adj-sid","models":{"currentModelId":"model-init","availableModels":[{"modelId":"model-init","name":"Model Init"},{"modelId":"model-rev","name":"Model Rev"},{"modelId":"model-adj","name":"Model Adj"}]},"configOptions":[{"id":"thought_level","category":"thought_level","name":"Thought Level","currentValue":"medium","options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"},{"value":"xhigh","name":"XHigh"}]}]}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn","text":%%s}}\n' "$id" %s
      ;;
  esac
done
`, capturePath, capturePath, capturePath, capturePath, shReply)
	binPath := filepath.Join(dir, name)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock adjudicator script %s: %v", name, err)
	}
	return binPath
}

func readCapturedAdjudicatorRPCs(t *testing.T, path string) (models []string, efforts []string, prompts int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if ln == "" {
			continue
		}
		var msg struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(ln), &msg); err != nil {
			t.Fatalf("unmarshal captured RPC line %q: %v", ln, err)
		}
		switch msg.Method {
		case "session/set_model":
			var p acp.SessionSetModelParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				t.Fatalf("unmarshal set_model params: %v", err)
			}
			models = append(models, p.ModelID)
		case "session/set_config_option":
			var p acp.SessionSetConfigOptionParams
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				t.Fatalf("unmarshal set_config_option params: %v", err)
			}
			if p.ConfigID == "thought_level" {
				efforts = append(efforts, p.Value)
			}
		case "session/prompt":
			prompts++
		}
	}
	return models, efforts, prompts
}

func TestDaemonServerDynamicProposalAdjudicatorResolution(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	knowDir := filepath.Join(tmp, "knowledge")
	cfgDir := filepath.Join(tmp, "config")
	for _, d := range []string{dataDir, runDir, knowDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	clk := config.NewFakeClock(time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC))
	nowUnix := clk.Now().Unix()

	inserted, prop1ID, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "dyn-adj-prop-1",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Dynamic adjudicator resolution proposal 1",
		Lesson:          "Verify daemon server resolves learning adjudicator dynamically",
		Confidence:      "medium",
		ProposedContent: "Verify daemon server resolves learning adjudicator dynamically",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix,
	})
	if err != nil || !inserted || prop1ID == "" {
		t.Fatalf("InsertKnowledgeProposal(1) = (%v, %q, %v), want inserted", inserted, prop1ID, err)
	}

	decisionsPayload, err := json.Marshal(map[string]any{
		"decisions": []map[string]any{
			{
				"proposal_id":      prop1ID,
				"verdict":          "reject",
				"confidence_score": 95,
				"rationale":        "synthetic rejection by dynamic adjudicator",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal decisions payload: %v", err)
	}

	revCapPath := filepath.Join(tmp, "rev-cap.jsonl")
	adjCapPath := filepath.Join(tmp, "adj-cap.jsonl")
	revMockBin := writeMockAdjudicatorACP(t, tmp, "mock-rev.sh", "```json\n{\"decisions\":[]}\n```", revCapPath)
	adjMockBin := writeMockAdjudicatorACP(t, tmp, "mock-adj.sh", "```json\n"+string(decisionsPayload)+"\n```", adjCapPath)

	lcfg := config.DefaultLearningConfig()
	lcfg.AdjudicatorEngine = "eng-adj"
	lcfg.AdjudicatorModel = "model-adj"
	lcfg.AdjudicatorEffort = "xhigh"
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   runDir,
			KnowledgeDir: knowDir,
			Quota:        config.QuotaConfig{Mode: "unlimited"},
			Learning:     lcfg,
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-rev": {Command: revMockBin, UnlimitedQuota: true},
				"eng-adj": {Command: adjMockBin, UnlimitedQuota: true},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-rev": {ProfileID: "prof-rev", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
			"prof-adj": {ProfileID: "prof-adj", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleReviewer: {
					Engine:          "eng-rev",
					Model:           "model-rev",
					BehaviorProfile: "prof-rev",
					DefaultEffort:   "medium",
				},
			},
			Models: []config.ModelCatalogEntry{
				{
					Engine:          "eng-adj",
					Model:           "model-adj",
					BehaviorProfile: "prof-adj",
					DefaultEffort:   "low",
				},
			},
		},
	}

	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(cfgDir))
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithClock(clk),
		acp.WithManagerLimits(4, 0, 0, 0, 0),
	)
	t.Cleanup(func() { acpMgr.Shutdown(context.Background()) })

	// Match cmdDaemon wiring: ACEBinary set and Adjudicator nil so Server dynamically
	// invokes buildDefaultProposalAdjudicator with live effectiveLearningConfig().
	srv, err := server.New(server.Options{
		Bundle:      bundle,
		ConfigDir:   cfgDir,
		ACEBinary:   filepath.Join(tmp, "ace-lab"),
		Store:       store,
		Blobs:       blobStore,
		Policy:      broker,
		Bus:         bus,
		ACP:         acpMgr,
		Clock:       clk,
		Adjudicator: nil,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		if serr := srv.Shutdown(context.Background()); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	postConsolidate := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ops/consolidate", strings.NewReader(`{"dry_run":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/ops/consolidate status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if derr := json.Unmarshal(rec.Body.Bytes(), &out); derr != nil {
			t.Fatalf("decode consolidate response: %v (raw=%s)", derr, rec.Body.String())
		}
		return out
	}

	resp1 := postConsolidate()
	if resp1["rejected"] != float64(1) {
		t.Fatalf("first consolidate rejected = %v, want 1 (resp=%+v)", resp1["rejected"], resp1)
	}

	// Reviewer engine must NOT be invoked when [learning].adjudicator_engine overrides it (S9).
	if _, statErr := os.Stat(revCapPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected reviewer engine capture %s to not exist, statErr=%v", revCapPath, statErr)
	}
	gotModels, gotEfforts, gotPrompts := readCapturedAdjudicatorRPCs(t, adjCapPath)
	if !slices.Equal(gotModels, []string{"model-adj"}) {
		t.Fatalf("adjudicator set_model calls = %v, want [model-adj]", gotModels)
	}
	if !slices.Equal(gotEfforts, []string{"xhigh"}) {
		t.Fatalf("adjudicator thought_level calls = %v, want [xhigh]", gotEfforts)
	}
	if gotPrompts != 1 {
		t.Fatalf("adjudicator prompt calls = %d, want 1", gotPrompts)
	}

	var gotStatus, gotVerdict, gotAdjBy string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, critic_verdict, adjudicated_by FROM knowledge_proposals WHERE id = ?;`,
		prop1ID,
	).Scan(&gotStatus, &gotVerdict, &gotAdjBy); err != nil {
		t.Fatalf("query adjudicated proposal %s: %v", prop1ID, err)
	}
	if gotStatus != "rejected" || gotVerdict != "fail" || gotAdjBy != "auto_critic" {
		t.Fatalf("proposal %s state = (%q, %q, %q), want (rejected, fail, auto_critic)", prop1ID, gotStatus, gotVerdict, gotAdjBy)
	}

	// Live effectiveLearningConfig() check: disabling auto_adjudicate via PATCH /api/v1/settings
	// suppresses any new adjudicator invocation on a subsequent proposal.
	inserted2, prop2ID, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "dyn-adj-prop-2",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Dynamic adjudicator live settings proposal 2",
		Lesson:          "Verify live AutoAdjudicate=false disables adjudication",
		Confidence:      "medium",
		ProposedContent: "Verify live AutoAdjudicate=false disables adjudication",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix + 1,
	})
	if err != nil || !inserted2 || prop2ID == "" {
		t.Fatalf("InsertKnowledgeProposal(2) = (%v, %q, %v), want inserted", inserted2, prop2ID, err)
	}

	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(`{"auto_adjudicate":false}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/settings status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	resp2 := postConsolidate()
	if resp2["rejected"] != float64(0) {
		t.Fatalf("second consolidate with auto_adjudicate=false rejected = %v, want 0 (resp=%+v)", resp2["rejected"], resp2)
	}
	if _, statErr := os.Stat(revCapPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("reviewer engine unexpectedly invoked on second consolidate: statErr=%v", statErr)
	}
	_, _, gotPromptsAfter := readCapturedAdjudicatorRPCs(t, adjCapPath)
	if gotPromptsAfter != 1 {
		t.Fatalf("adjudicator prompt calls after auto_adjudicate=false = %d, want still 1", gotPromptsAfter)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, critic_verdict FROM knowledge_proposals WHERE id = ?;`,
		prop2ID,
	).Scan(&gotStatus, &gotVerdict); err != nil {
		t.Fatalf("query second proposal %s: %v", prop2ID, err)
	}
	if gotStatus != "pending" || gotVerdict != "pending" {
		t.Fatalf("second proposal %s state = (%q, %q), want (pending, pending)", prop2ID, gotStatus, gotVerdict)
	}
}

func TestBuildExecutionStackUsesCompositeGuardAndPersistsHourlyUsage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "run")
	cfgDir := filepath.Join(cfgHome, "ace-lab")
	dataDir := filepath.Join(dataHome, "ace-lab")
	knowDir := filepath.Join(dataDir, "knowledge")
	vendorDir := filepath.Join(knowDir, "vendor-skills")
	for _, d := range []string{
		homeDir, cfgDir, dataDir, runDir, knowDir, vendorDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	// Negative edge: nil store adapter rejects reads and writes cleanly.
	if err := (&dbQuotaUsageAdapter{}).AddHourlyUsage(ctx, "primary-budget", 3600, quota.DetailedUsage{Requests: 1}, 3601); err == nil {
		t.Fatal("expected nil-store dbQuotaUsageAdapter.AddHourlyUsage to fail")
	}
	if _, err := (&dbQuotaUsageAdapter{}).QueryUsageWindow(ctx, "primary-budget", 0, 7200); err == nil {
		t.Fatal("expected nil-store dbQuotaUsageAdapter.QueryUsageWindow to fail")
	}

	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	baseBundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:         dataDir,
			RuntimeDir:      runDir,
			KnowledgeDir:    knowDir,
			VendorSkillsDir: vendorDir,
			MaxWarmWorkers:  2,
			IdleTTLSec:      60,
			Execution:       config.ExecutionConfig{ActivityTimeoutS: 30},
			Quota:           config.QuotaConfig{Mode: "budget_rate"},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-primary":  {QuotaBucket: "primary-budget"},
				"eng-fallback": {UnlimitedQuota: true},
			},
		},
	}

	// Without configured Buckets, buildExecutionStack keeps the non-composite guard.
	plainStack, err := buildExecutionStack(baseBundle, cfgDir, store, blobStore, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack(no buckets): %v", err)
	}
	t.Cleanup(func() {
		plainStack.acpMgr.Shutdown(context.Background())
		if serr := plainStack.execRouter.Shutdown(context.Background()); serr != nil {
			t.Errorf("shutdown plainStack execRouter: %v", serr)
		}
	})
	if _, isComp := plainStack.quotaGuard.(*quota.CompositeGuard); isComp {
		t.Fatalf("expected non-composite guard when Quota.Buckets is empty, got %T", plainStack.quotaGuard)
	}

	// With a budget_rate bucket configured, buildExecutionStack builds *quota.CompositeGuard backed by SQLite.
	compBundle := baseBundle
	compBundle.Daemon.Quota.Buckets = map[string]config.QuotaBucketConfig{
		"primary-budget": {
			Mode:                   "budget_rate",
			DailyCostUSDLimit:      10.0,
			Rolling24hCostUSDLimit: 15.0,
			MonthlyCostUSDLimit:    100.0,
			SoftDailyLimit:         true,
			OnSoftDailyLimit:       "fallback",
			WarnRemainingRatio:     0.2,
			BillingCycleDay:        1,
			BillingTimezone:        "UTC",
			FallbackEngine:         "eng-fallback",
			FallbackModel:          "model-fallback",
			FallbackEffort:         "low",
		},
	}
	stack, err := buildExecutionStack(compBundle, cfgDir, store, blobStore, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack(composite): %v", err)
	}
	t.Cleanup(func() {
		stack.acpMgr.Shutdown(context.Background())
		if serr := stack.execRouter.Shutdown(context.Background()); serr != nil {
			t.Errorf("shutdown stack execRouter: %v", serr)
		}
	})

	cg, ok := stack.quotaGuard.(*quota.CompositeGuard)
	if !ok {
		t.Fatalf("stack.quotaGuard type = %T, want *quota.CompositeGuard", stack.quotaGuard)
	}

	st0, err := cg.CheckBeforeTurn(ctx, "eng-primary", "model-primary")
	if err != nil || !st0.Allowed || st0.Bucket != "primary-budget" || math.Abs(st0.RemainingRatio-1.0) > 1e-9 {
		t.Fatalf("initial CheckBeforeTurn = (%+v, %v), want allowed ratio=1.0", st0, err)
	}

	if err := cg.RecordDetailedUsage(ctx, "primary-budget", quota.DetailedUsage{
		Requests:            2,
		UncachedInputTokens: 1000,
		CachedInputTokens:   3000,
		OutputTokens:        500,
		ReasoningTokens:     250,
		EstimatedUSD:        2.50,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(1): %v", err)
	}
	if err := cg.RecordDetailedUsage(ctx, "primary-budget", quota.DetailedUsage{
		Requests:            1,
		UncachedInputTokens: 1000,
		CachedInputTokens:   1000,
		OutputTokens:        200,
		ReasoningTokens:     50,
		EstimatedUSD:        1.50,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(2): %v", err)
	}

	var (
		rowCount  int
		gotReqs   int64
		gotUncach int64
		gotCached int64
		gotOut    int64
		gotReason int64
		gotEstUSD float64
	)
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(requests), 0),
		       COALESCE(SUM(uncached_input_tokens), 0),
		       COALESCE(SUM(cached_input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(reasoning_tokens), 0),
		       COALESCE(SUM(estimated_usd), 0)
		FROM quota_usage_hourly
		WHERE bucket = ?;`,
		"primary-budget",
	).Scan(&rowCount, &gotReqs, &gotUncach, &gotCached, &gotOut, &gotReason, &gotEstUSD); err != nil {
		t.Fatalf("query quota_usage_hourly: %v", err)
	}
	if rowCount < 1 || gotReqs != 3 || gotUncach != 2000 || gotCached != 4000 || gotOut != 700 || gotReason != 300 || math.Abs(gotEstUSD-4.0) > 1e-9 {
		t.Fatalf("quota_usage_hourly = (rows=%d req=%d uncached=%d cached=%d out=%d reason=%d usd=%.4f), want (>=1, 3, 2000, 4000, 700, 300, 4.0)",
			rowCount, gotReqs, gotUncach, gotCached, gotOut, gotReason, gotEstUSD)
	}

	findBucketTelemetry := func(snaps []quota.BucketTelemetry, bucket string) quota.BucketTelemetry {
		t.Helper()
		for _, snap := range snaps {
			if snap.Bucket == bucket {
				return snap
			}
		}
		t.Fatalf("bucket %q not found in BucketTelemetrySnapshot: %+v", bucket, snaps)
		return quota.BucketTelemetry{}
	}

	tel := findBucketTelemetry(cg.BucketTelemetrySnapshot(ctx), "primary-budget")
	if tel.Mode != "budget_rate" || !tel.Allowed || !tel.SoftDailyLimit ||
		math.Abs(tel.DailyUsedUSD-4.0) > 1e-9 || math.Abs(tel.DailyLimitUSD-10.0) > 1e-9 ||
		math.Abs(tel.Rolling24hUsedUSD-4.0) > 1e-9 || math.Abs(tel.Rolling24hLimitUSD-15.0) > 1e-9 ||
		math.Abs(tel.MonthlyUsedUSD-4.0) > 1e-9 || math.Abs(tel.MonthlyLimitUSD-100.0) > 1e-9 ||
		math.Abs(tel.RemainingRatio-0.6) > 1e-9 || math.Abs(tel.CacheHitRatio24h-(4000.0/6000.0)) > 1e-9 ||
		tel.FallbackEngine != "eng-fallback" || tel.FallbackModel != "model-fallback" || tel.FallbackEffort != "low" {
		t.Fatalf("unexpected BucketTelemetrySnapshot for primary-budget: %+v", tel)
	}

	// Rebuilding the stack against the same SQLite store reads back persisted hourly usage via dbQuotaUsageAdapter.
	reloadedStack, err := buildExecutionStack(compBundle, cfgDir, store, blobStore, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack(reloaded): %v", err)
	}
	t.Cleanup(func() {
		reloadedStack.acpMgr.Shutdown(context.Background())
		if serr := reloadedStack.execRouter.Shutdown(context.Background()); serr != nil {
			t.Errorf("shutdown reloadedStack execRouter: %v", serr)
		}
	})
	reloadedCG, ok := reloadedStack.quotaGuard.(*quota.CompositeGuard)
	if !ok {
		t.Fatalf("reloadedStack.quotaGuard type = %T, want *quota.CompositeGuard", reloadedStack.quotaGuard)
	}
	reloadedTel := findBucketTelemetry(reloadedCG.BucketTelemetrySnapshot(ctx), "primary-budget")
	if math.Abs(reloadedTel.DailyUsedUSD-4.0) > 1e-9 || math.Abs(reloadedTel.Rolling24hUsedUSD-4.0) > 1e-9 || math.Abs(reloadedTel.MonthlyUsedUSD-4.0) > 1e-9 {
		t.Fatalf("reloaded BucketTelemetrySnapshot did not read persisted SQLite usage: %+v", reloadedTel)
	}

	// Reaching the soft daily limit via persisted SQLite usage triggers ErrSoftQuotaFallback.
	if err := reloadedCG.RecordDetailedUsage(ctx, "primary-budget", quota.DetailedUsage{
		Requests:     1,
		EstimatedUSD: 6.0,
	}); err != nil {
		t.Fatalf("RecordDetailedUsage(soft limit): %v", err)
	}
	stSoft, softErr := reloadedCG.CheckBeforeTurn(ctx, "eng-primary", "model-primary")
	if !errors.Is(softErr, quota.ErrSoftQuotaFallback) || stSoft.Allowed || !stSoft.QuotaWarning || stSoft.Bucket != "primary-budget" {
		t.Fatalf("soft daily limit CheckBeforeTurn = (%+v, %v), want ErrSoftQuotaFallback", stSoft, softErr)
	}
}

type routerStubExecBackend struct {
	mu      sync.Mutex
	calls   []gate.ExecRequest
	outcome gate.ExecOutcome
	err     error
}

func (s *routerStubExecBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	out := s.outcome
	err := s.err
	s.mu.Unlock()
	return out, err
}

func (s *routerStubExecBackend) StopSession(_ context.Context, _ string) error {
	return nil
}

func (s *routerStubExecBackend) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func TestBackendRouterNoWakeFallsBackToLocal(t *testing.T) {
	ctx := context.Background()
	errHostOfflineNoWake := errors.New("offload: HOST_OFFLINE_NO_WAKE")

	// (a) Offload backend returning exact ExecStatusInfraError + InfraReasonHostOfflineNoWake with err == nil
	// falls back to local ONLY when req.NoWake is true.
	offloadInfra := &routerStubExecBackend{
		outcome: gate.ExecOutcome{
			JobID:       "offload-infra-1",
			Status:      gate.ExecStatusInfraError,
			InfraReason: gate.InfraReasonHostOfflineNoWake,
		},
	}
	localForInfra := &routerStubExecBackend{
		outcome: gate.ExecOutcome{JobID: "local-from-infra", Status: gate.ExecStatusPassed, Output: "local-ok-infra"},
	}
	routerInfra := &gate.ExecutionRouter{
		Local:   localForInfra,
		Offload: offloadInfra,
	}

	out, err := routerInfra.SubmitOrRun(ctx, gate.ExecRequest{
		Backend: "offload",
		Cmd:     "go vet ./...",
		NoWake:  true,
	})
	if err != nil || out.Status != gate.ExecStatusPassed || out.Output != "local-ok-infra" {
		t.Fatalf("NoWake=true infra_error fallback = (%+v, %v), want passed local-ok-infra", out, err)
	}
	if offloadInfra.callCount() != 1 || localForInfra.callCount() != 1 {
		t.Fatalf("infra call counts after NoWake=true = (offload=%d, local=%d), want (1, 1)", offloadInfra.callCount(), localForInfra.callCount())
	}

	out, err = routerInfra.SubmitOrRun(ctx, gate.ExecRequest{
		Backend: "offload",
		Cmd:     "go vet ./...",
		NoWake:  false,
	})
	if err != nil || out.Status != gate.ExecStatusInfraError || out.InfraReason != gate.InfraReasonHostOfflineNoWake {
		t.Fatalf("NoWake=false infra_error = (%+v, %v), want infra_error %q", out, err, gate.InfraReasonHostOfflineNoWake)
	}
	if offloadInfra.callCount() != 2 || localForInfra.callCount() != 1 {
		t.Fatalf("infra call counts after NoWake=false = (offload=%d, local=%d), want (2, 1)", offloadInfra.callCount(), localForInfra.callCount())
	}

	// (b) Negative controls: human pause/drain/reboot infra reasons, non-nil errors,
	// output-only/substring markers, non-infra failures, and context cancellation never fall back (local calls == 0).
	noFallbackCases := []struct {
		name    string
		outcome gate.ExecOutcome
		err     error
	}{
		{
			name:    "paused_by_human_infra_error",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonPausedByHuman},
		},
		{
			name:    "draining_human_infra_error",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonDrainingHuman},
		},
		{
			name:    "draining_reboot_infra_error",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonDrainingReboot},
		},
		{
			name:    "draining_auto_infra_error",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonDrainingAuto},
		},
		{
			name: "non_nil_error_with_marker",
			err:  errHostOfflineNoWake,
		},
		{
			name:    "non_nil_error_even_with_matching_infra_reason",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonHostOfflineNoWake},
			err:     errHostOfflineNoWake,
		},
		{
			name:    "output_only_marker_without_infra_reason",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, Output: "broker rejected lease: host_offline_no_wake"},
		},
		{
			name:    "non_exact_infra_reason_substring",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: "wrapped: " + gate.InfraReasonHostOfflineNoWake},
		},
		{
			name:    "failed_exit_mentioning_marker",
			outcome: gate.ExecOutcome{Status: gate.ExecStatusFailed, ExitCode: 1, Output: gate.InfraReasonHostOfflineNoWake},
		},
		{
			name: "canceled_context_with_marker",
			err:  fmt.Errorf("HOST_OFFLINE_NO_WAKE: %w", context.Canceled),
		},
		{
			name: "deadline_exceeded_with_marker",
			err:  fmt.Errorf("HOST_OFFLINE_NO_WAKE: %w", context.DeadlineExceeded),
		},
	}
	for _, tc := range noFallbackCases {
		offStub := &routerStubExecBackend{outcome: tc.outcome, err: tc.err}
		locStub := &routerStubExecBackend{outcome: gate.ExecOutcome{Status: gate.ExecStatusPassed, Output: "unexpected-local"}}
		r := &gate.ExecutionRouter{Local: locStub, Offload: offStub}
		gotOut, gotErr := r.SubmitOrRun(ctx, gate.ExecRequest{Backend: "offload", Cmd: "true", NoWake: true})
		if locStub.callCount() != 0 {
			t.Fatalf("case %s unexpectedly fell back to local (%d calls)", tc.name, locStub.callCount())
		}
		if offStub.callCount() != 1 || gotOut.Status != tc.outcome.Status || gotOut.InfraReason != tc.outcome.InfraReason || !errors.Is(gotErr, tc.err) {
			t.Fatalf("case %s result = (%+v, %v, offCalls=%d), want status=%q reason=%q err=%v",
				tc.name, gotOut, gotErr, offStub.callCount(), tc.outcome.Status, tc.outcome.InfraReason, tc.err)
		}
	}

	// (c) Without a registered local backend, NoWake=true preserves the offload outcome cleanly.
	offOnly := &routerStubExecBackend{
		outcome: gate.ExecOutcome{Status: gate.ExecStatusInfraError, InfraReason: gate.InfraReasonHostOfflineNoWake},
	}
	routerNoLocal := &gate.ExecutionRouter{Offload: offOnly}
	gotOut, gotErr := routerNoLocal.SubmitOrRun(ctx, gate.ExecRequest{Backend: "offload", Cmd: "true", NoWake: true})
	if gotErr != nil || gotOut.Status != gate.ExecStatusInfraError || gotOut.InfraReason != gate.InfraReasonHostOfflineNoWake {
		t.Fatalf("NoWake=true without local backend = (%+v, %v), want infra_error %q", gotOut, gotErr, gate.InfraReasonHostOfflineNoWake)
	}
}

func TestDaemonFlowAgentRunnerModelOverrideFallbackAndStrike2Escalation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	fakeBin := buildFakeACPBinary(t, tmp)

	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := makeShortRunDir(t)
	dataDir := filepath.Join(dataHome, "ace-lab")
	workDir := filepath.Join(tmp, "work")
	for _, d := range []string{
		homeDir, cfgHome, dataDir, workDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"), filepath.Join(dataDir, "knowledge"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   runDir,
			KnowledgeDir: filepath.Join(dataDir, "knowledge"),
			Quota: config.QuotaConfig{
				Mode: "budget_rate",
				Buckets: map[string]config.QuotaBucketConfig{
					"soft-bucket": {
						Mode:              "budget_rate",
						DailyCostUSDLimit: 1.0,
						SoftDailyLimit:    true,
						OnSoftDailyLimit:  "fallback",
						BillingCycleDay:   1,
						BillingTimezone:   "UTC",
						FallbackEngine:    "eng-bucket-fb",
						FallbackModel:     "model-bucket-fb",
						FallbackEffort:    "low",
					},
				},
			},
		},
		Routing: config.RoutingConfig{
			DisallowModels: []string{"forbidden-*"},
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "eng-impl", Model: "model-impl", DefaultEffort: "medium", BehaviorProfile: "prof-impl"},
				config.RoleArchitect:   {Engine: "eng-arch", Model: "model-arch", DefaultEffort: "xhigh", BehaviorProfile: "prof-arch"},
				config.RoleReviewer:    {Engine: "eng-ro", Model: "model-ro", DefaultEffort: "medium", BehaviorProfile: "prof-ro"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-impl", Model: "model-impl", BehaviorProfile: "prof-impl", DefaultEffort: "medium"},
				{Engine: "eng-override", Model: "model-override", BehaviorProfile: "prof-override", DefaultEffort: "high"},
				{Engine: "eng-fb", Model: "model-fb", BehaviorProfile: "prof-fb", DefaultEffort: "low"},
				{Engine: "eng-bucket-fb", Model: "model-bucket-fb", BehaviorProfile: "prof-bucket-fb", DefaultEffort: "low"},
				{Engine: "eng-arch", Model: "model-arch", BehaviorProfile: "prof-arch", DefaultEffort: "xhigh"},
				{Engine: "eng-ro", Model: "model-ro", BehaviorProfile: "prof-ro", DefaultEffort: "medium"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-impl":      {Command: fakeBin, UnlimitedQuota: true},
				"eng-override":  {Command: fakeBin, QuotaBucket: "soft-bucket"},
				"eng-fb":        {Command: fakeBin, UnlimitedQuota: true},
				"eng-bucket-fb": {Command: fakeBin, UnlimitedQuota: true},
				"eng-arch":      {Command: fakeBin, UnlimitedQuota: true},
				"eng-ro":        {Command: fakeBin, UnlimitedQuota: true},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-impl":      {ProfileID: "prof-impl", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
			"prof-override":  {ProfileID: "prof-override", EditStrategy: config.EditStrategyConfig{Mode: "whole_file", BlockShellFileMutation: true}},
			"prof-fb":        {ProfileID: "prof-fb", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
			"prof-bucket-fb": {ProfileID: "prof-bucket-fb", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
			"prof-arch":      {ProfileID: "prof-arch", EditStrategy: config.EditStrategyConfig{Mode: "unified_diff"}},
			"prof-ro":        {ProfileID: "prof-ro", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
	}

	clk := config.NewFakeClock(time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC))
	compGuard := quota.NewCompositeGuard(
		bundle.Daemon.Quota,
		bundle.Engines,
		&dbQuotaUsageAdapter{store: store},
		quota.WithCompositeClock(clk),
	)
	mcpSrv := mcp.NewServer(store, blobStore, policy.NewBroker(&bundle.Daemon))
	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithQuotaGuard(compGuard),
	)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	runner := newDaemonFlowAgentRunner(store, nil, mgr, mcpSrv, bundle, "", filepath.Join(runDir, "ipc.sock"), "ace-lab")
	runner.SetQuotaGuard(compGuard)

	// (a) Per-node EngineID/ModelID/Effort override and ModelID-only engine inference.
	snapOv, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{
		NodeID: "n-ov", EngineID: "eng-override", ModelID: "model-override", Effort: "high",
	})
	if err != nil {
		t.Fatalf("resolveNodeBindingSnapshot(override): %v", err)
	}
	if snapOv.binding.Engine != "eng-override" || snapOv.binding.Model != "model-override" || snapOv.effort != "high" || snapOv.prof.ProfileID != "prof-override" {
		t.Fatalf("override snapshot = (%q, %q, %q, %q), want (eng-override, model-override, high, prof-override)",
			snapOv.binding.Engine, snapOv.binding.Model, snapOv.effort, snapOv.prof.ProfileID)
	}

	snapInfer, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{
		NodeID: "n-infer", ModelID: "model-override", Effort: "low",
	})
	if err != nil {
		t.Fatalf("resolveNodeBindingSnapshot(infer): %v", err)
	}
	if snapInfer.binding.Engine != "eng-override" || snapInfer.binding.Model != "model-override" || snapInfer.effort != "low" || snapInfer.prof.ProfileID != "prof-override" {
		t.Fatalf("inferred snapshot = (%q, %q, %q, %q), want (eng-override, model-override, low, prof-override)",
			snapInfer.binding.Engine, snapInfer.binding.Model, snapInfer.effort, snapInfer.prof.ProfileID)
	}

	// (b) Reject disallowed model, read_only profile, unknown engine, and invalid effort with 0 SQLite session rows.
	if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-rej", NodeID: "n-disallowed", SessionID: "flow:run-rej:n-disallowed", WorktreePath: workDir,
		ModelID: "forbidden-v1",
	}); !errors.Is(err, config.ErrDisallowedModel) {
		t.Fatalf("disallowed model err = %v, want config.ErrDisallowedModel", err)
	}
	if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-rej", NodeID: "n-ro", SessionID: "flow:run-rej:n-ro", WorktreePath: workDir,
		EngineID: "eng-ro", ModelID: "model-ro",
	}); err == nil || !strings.Contains(err.Error(), "read_only") {
		t.Fatalf("read_only profile err = %v, want read_only rejection", err)
	}
	if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-rej", NodeID: "n-bad-eng", SessionID: "flow:run-rej:n-bad-eng", WorktreePath: workDir,
		EngineID: "eng-missing",
	}); err == nil || !strings.Contains(err.Error(), "unknown engine") {
		t.Fatalf("unknown engine err = %v, want unknown engine rejection", err)
	}
	if _, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-rej", NodeID: "n-bad-eff", SessionID: "flow:run-rej:n-bad-eff", WorktreePath: workDir,
		Effort: "turbo",
	}); err == nil || !strings.Contains(err.Error(), "invalid effort") {
		t.Fatalf("invalid effort err = %v, want invalid effort rejection", err)
	}
	var rejSessCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions;`).Scan(&rejSessCount); err != nil {
		t.Fatalf("count sessions after rejections: %v", err)
	}
	if rejSessCount != 0 {
		t.Fatalf("sessions count after rejected overrides = %d, want 0", rejSessCount)
	}

	// (c) Immediate switch on quota.ErrSoftQuotaFallback: node-level fallback first, then bucket-policy fallback end-to-end.
	softGuard := &recordingQuotaGuard{
		errs: map[string]error{"eng-override|model-override": quota.ErrSoftQuotaFallback},
	}
	runner.SetQuotaGuard(softGuard)
	snapSoftNode, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{
		NodeID: "n-soft-node", EngineID: "eng-override", ModelID: "model-override", Effort: "high",
		FallbackEngineID: "eng-fb", FallbackModelID: "model-fb", FallbackEffort: "low",
	})
	if err != nil {
		t.Fatalf("resolveNodeBindingSnapshot(soft node fallback): %v", err)
	}
	if snapSoftNode.binding.Engine != "eng-fb" || snapSoftNode.binding.Model != "model-fb" || snapSoftNode.effort != "low" || snapSoftNode.prof.ProfileID != "prof-fb" {
		t.Fatalf("soft node fallback = (%q, %q, %q, %q), want (eng-fb, model-fb, low, prof-fb)",
			snapSoftNode.binding.Engine, snapSoftNode.binding.Model, snapSoftNode.effort, snapSoftNode.prof.ProfileID)
	}

	runner.SetQuotaGuard(compGuard)
	if err := compGuard.RecordDetailedUsage(ctx, "soft-bucket", quota.DetailedUsage{Requests: 1, EstimatedUSD: 1.50}); err != nil {
		t.Fatalf("RecordDetailedUsage(soft-bucket): %v", err)
	}
	if _, qerr := compGuard.CheckBeforeTurn(ctx, "eng-override", "model-override"); !errors.Is(qerr, quota.ErrSoftQuotaFallback) {
		t.Fatalf("expected CompositeGuard soft-bucket CheckBeforeTurn to return ErrSoftQuotaFallback, got %v", qerr)
	}
	if res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-w5b", NodeID: "n-soft-bucket", SessionID: "flow:run-w5b:n-soft-bucket", WorktreePath: workDir,
		Prompt: "run with bucket soft fallback", EngineID: "eng-override", ModelID: "model-override", Effort: "high",
	}); err != nil || res.Failed {
		t.Fatalf("RunAgentNode(bucket soft fallback) = (%+v, %v), want success", res, err)
	}
	var gotEng, gotMod, gotEff, gotProf string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT engine_id, model_id, effort, behavior_profile_id FROM sessions WHERE id = ?;`, "flow:run-w5b:n-soft-bucket",
	).Scan(&gotEng, &gotMod, &gotEff, &gotProf); err != nil {
		t.Fatalf("query soft fallback session: %v", err)
	}
	if gotEng != "eng-bucket-fb" || gotMod != "model-bucket-fb" || gotEff != "low" || gotProf != "prof-bucket-fb" {
		t.Fatalf("persisted soft fallback session = (%q, %q, %q, %q), want (eng-bucket-fb, model-bucket-fb, low, prof-bucket-fb)",
			gotEng, gotMod, gotEff, gotProf)
	}

	// (d) Strikes >= 2 escalates to explicit fallback when present, or architect role otherwise; Strikes == 1 does not escalate.
	snapS1, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{NodeID: "n-s1", Strikes: 1})
	if err != nil || snapS1.binding.Engine != "eng-impl" || snapS1.binding.Model != "model-impl" || snapS1.effort != "medium" {
		t.Fatalf("Strikes=1 snapshot = (%+v, %v), want baseline implementer", snapS1.binding, err)
	}
	snapS2FB, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{
		NodeID: "n-s2-fb", Strikes: 2, FallbackEngineID: "eng-fb", FallbackModelID: "model-fb", FallbackEffort: "high",
	})
	if err != nil || snapS2FB.binding.Engine != "eng-fb" || snapS2FB.binding.Model != "model-fb" || snapS2FB.effort != "high" || snapS2FB.prof.ProfileID != "prof-fb" {
		t.Fatalf("Strikes=2 explicit fallback = (%+v, effort=%q, prof=%q, err=%v), want (eng-fb, model-fb, high, prof-fb)",
			snapS2FB.binding, snapS2FB.effort, snapS2FB.prof.ProfileID, err)
	}
	if res, err := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID: "run-w5b", NodeID: "n-s2-arch", SessionID: "flow:run-w5b:n-s2-arch", WorktreePath: workDir,
		Prompt: "run with strike-2 architect escalation", Strikes: 2,
	}); err != nil || res.Failed {
		t.Fatalf("RunAgentNode(strike-2 architect) = (%+v, %v), want success", res, err)
	}
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT engine_id, model_id, effort, behavior_profile_id FROM sessions WHERE id = ?;`, "flow:run-w5b:n-s2-arch",
	).Scan(&gotEng, &gotMod, &gotEff, &gotProf); err != nil {
		t.Fatalf("query strike-2 architect session: %v", err)
	}
	if gotEng != "eng-arch" || gotMod != "model-arch" || gotEff != "xhigh" || gotProf != "prof-arch" {
		t.Fatalf("persisted strike-2 architect session = (%q, %q, %q, %q), want (eng-arch, model-arch, xhigh, prof-arch)",
			gotEng, gotMod, gotEff, gotProf)
	}
}

type stubSwarmSweeper struct {
	activeCount int
	sweepCalls  int
}

func (s *stubSwarmSweeper) ActiveRunCount() int { return s.activeCount }
func (s *stubSwarmSweeper) SweepExpiredRuns(_ context.Context) (int64, error) {
	s.sweepCalls++
	return 0, nil
}

func TestIdleConsolidationSkipsWhenSwarmActiveAndCtlGCPrunesGoCache(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := filepath.Join(tmp, "run")
	idleDataDir := filepath.Join(tmp, "idle-data")
	gcDataDir := filepath.Join(tmp, "gc-data")
	tempCacheDir := filepath.Join(tmp, "gocache")
	for _, d := range []string{
		homeDir, cfgHome, dataHome, runDir, idleDataDir, gcDataDir, tempCacheDir,
		filepath.Join(idleDataDir, "blobs"), filepath.Join(gcDataDir, "blobs"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	// (a) maybeRunIdleConsolidation skips RunConsolidation while swarmEngine.ActiveRunCount() > 0.
	blobStore, err := blobs.NewStore(filepath.Join(idleDataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(idleDataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	nowUnix := int64(1795000000)
	if _, _, err := store.InsertKnowledgeProposal(ctx, db.KnowledgeProposal{
		SourceKind:      "manual_reflect",
		SourceDedupKey:  "swarm-active-idle-skip",
		Dimension:       "DOM",
		TargetKind:      "fact",
		TargetPath:      "facts.md",
		Title:           "Pending proposal during active swarm",
		Lesson:          "Idle consolidation must skip while a swarm run is active",
		Confidence:      "medium",
		ProposedContent: "Idle consolidation must skip while a swarm run is active",
		LintStatus:      "passed",
		LintReport:      "ok",
		CriticVerdict:   "pending",
		Status:          "pending",
		CreatedAt:       nowUnix,
	}); err != nil {
		t.Fatalf("InsertKnowledgeProposal: %v", err)
	}

	runner := &stubConsolidationRunner{}
	swarmStub := &stubSwarmSweeper{activeCount: 2}
	enabledBundle := &config.Bundle{
		Daemon: config.DaemonConfig{Learning: config.DefaultLearningConfig()},
	}
	var stderrBuf bytes.Buffer
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:         runner,
		bundle:      enabledBundle,
		swarmEngine: swarmStub,
	})
	if runner.calls != 0 || stderrBuf.Len() != 0 {
		t.Fatalf("active swarm must skip consolidation: calls=%d stderr=%q, want calls=0 stderr=\"\"", runner.calls, stderrBuf.String())
	}
	var savedState sleepTimeConsolidationState
	found, err := store.LoadAppSettingJSON(ctx, consolidationStateSettingKey, &savedState)
	if err != nil || found {
		t.Fatalf("consolidation state after swarm-active skip = (found=%v, err=%v), want (false, nil)", found, err)
	}

	// Positive control: once ActiveRunCount drops to 0, idle consolidation proceeds normally.
	swarmStub.activeCount = 0
	maybeRunIdleConsolidation(ctx, store, config.DefaultUserSettings(), nowUnix, &stderrBuf, daemonSweepDeps{
		srv:         runner,
		bundle:      enabledBundle,
		swarmEngine: swarmStub,
	})
	if runner.calls != 1 || stderrBuf.Len() != 0 {
		t.Fatalf("idle swarm should allow consolidation once: calls=%d stderr=%q, want calls=1 stderr=\"\"", runner.calls, stderrBuf.String())
	}
	found, err = store.LoadAppSettingJSON(ctx, consolidationStateSettingKey, &savedState)
	if err != nil || !found || savedState.LastRunAt != nowUnix {
		t.Fatalf("consolidation state after idle run = (found=%v, state=%+v, err=%v), want saved at %d", found, savedState, err, nowUnix)
	}

	// (b) Offline ctlGC prunes aged (>7d) files in 2-hex GOCACHE bucket dirs and reports JSON counts.
	hexBucket := filepath.Join(tempCacheDir, "ab")
	nonHexBucket := filepath.Join(tempCacheDir, "zz")
	for _, d := range []string{hexBucket, nonHexBucket} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	agedPayload := bytes.Repeat([]byte("a"), 1234)
	agedFile := filepath.Join(hexBucket, "aged-artifact-d")
	freshFile := filepath.Join(hexBucket, "fresh-artifact-d")
	metaFile := filepath.Join(tempCacheDir, "trim.txt")
	nonHexFile := filepath.Join(nonHexBucket, "old-non-hex.bin")
	outsideTarget := filepath.Join(tmp, "outside-target.bin")
	symEntry := filepath.Join(hexBucket, "sym-entry")

	for _, f := range []struct {
		path string
		data []byte
	}{
		{agedFile, agedPayload},
		{freshFile, []byte("fresh-keep")},
		{metaFile, []byte("trim-meta")},
		{nonHexFile, []byte("non-hex-keep")},
		{outsideTarget, []byte("outside-keep")},
	} {
		if err := os.WriteFile(f.path, f.data, 0o600); err != nil {
			t.Fatalf("write %s: %v", f.path, err)
		}
	}
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour)
	tenDaysAgo := time.Now().Add(-10 * 24 * time.Hour)
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	for _, ts := range []struct {
		path string
		when time.Time
	}{
		{agedFile, eightDaysAgo},
		{freshFile, twoHoursAgo},
		{metaFile, tenDaysAgo},
		{nonHexFile, tenDaysAgo},
		{outsideTarget, tenDaysAgo},
	} {
		if err := os.Chtimes(ts.path, ts.when, ts.when); err != nil {
			t.Fatalf("chtimes %s: %v", ts.path, err)
		}
	}
	if err := os.Symlink(outsideTarget, symEntry); err != nil {
		t.Fatalf("symlink %s -> %s: %v", symEntry, outsideTarget, err)
	}

	t.Setenv("GOCACHE", tempCacheDir)
	var gcOut bytes.Buffer
	if err := ctlGC([]string{"--data-dir", gcDataDir}, &gcOut); err != nil {
		t.Fatalf("offline ctlGC failed: %v", err)
	}
	var gcResp struct {
		BlobsDeleted       int64 `json:"blobs_deleted"`
		CheckpointsPruned  int   `json:"checkpoints_pruned"`
		FTSRebuilt         bool  `json:"fts_rebuilt"`
		GoCachePrunedFiles int   `json:"gocache_pruned_files"`
		GoCachePrunedBytes int64 `json:"gocache_pruned_bytes"`
	}
	if err := json.Unmarshal(gcOut.Bytes(), &gcResp); err != nil {
		t.Fatalf("decode ctlGC JSON: %v (raw=%s)", err, gcOut.String())
	}
	if !gcResp.FTSRebuilt || gcResp.GoCachePrunedFiles != 1 || gcResp.GoCachePrunedBytes != int64(len(agedPayload)) {
		t.Fatalf("ctlGC JSON = %+v, want fts_rebuilt=true gocache_pruned_files=1 gocache_pruned_bytes=%d", gcResp, len(agedPayload))
	}
	if _, err := os.Stat(agedFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected aged cache file %s pruned, stat err=%v", agedFile, err)
	}
	for _, keepPath := range []string{freshFile, metaFile, nonHexFile, outsideTarget} {
		if _, err := os.Stat(keepPath); err != nil {
			t.Fatalf("expected %s preserved after ctlGC, stat err=%v", keepPath, err)
		}
	}
	if _, err := os.Lstat(symEntry); err != nil {
		t.Fatalf("expected symlink %s preserved after ctlGC, lstat err=%v", symEntry, err)
	}

	// Edge check: GOCACHE=off disables cache pruning cleanly (0 pruned files/bytes).
	offBucket := filepath.Join(tempCacheDir, "cd")
	if err := os.MkdirAll(offBucket, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", offBucket, err)
	}
	offAged := filepath.Join(offBucket, "aged-off-d")
	if err := os.WriteFile(offAged, []byte("keep-when-off"), 0o600); err != nil {
		t.Fatalf("write %s: %v", offAged, err)
	}
	if err := os.Chtimes(offAged, tenDaysAgo, tenDaysAgo); err != nil {
		t.Fatalf("chtimes %s: %v", offAged, err)
	}
	t.Setenv("GOCACHE", "off")
	gcOut.Reset()
	if err := ctlGC([]string{"--data-dir", gcDataDir}, &gcOut); err != nil {
		t.Fatalf("offline ctlGC (GOCACHE=off) failed: %v", err)
	}
	gcResp = struct {
		BlobsDeleted       int64 `json:"blobs_deleted"`
		CheckpointsPruned  int   `json:"checkpoints_pruned"`
		FTSRebuilt         bool  `json:"fts_rebuilt"`
		GoCachePrunedFiles int   `json:"gocache_pruned_files"`
		GoCachePrunedBytes int64 `json:"gocache_pruned_bytes"`
	}{}
	if err := json.Unmarshal(gcOut.Bytes(), &gcResp); err != nil {
		t.Fatalf("decode ctlGC (GOCACHE=off) JSON: %v (raw=%s)", err, gcOut.String())
	}
	if gcResp.GoCachePrunedFiles != 0 || gcResp.GoCachePrunedBytes != 0 {
		t.Fatalf("ctlGC with GOCACHE=off = %+v, want 0 pruned files and bytes", gcResp)
	}
	if _, err := os.Stat(offAged); err != nil {
		t.Fatalf("expected %s untouched when GOCACHE=off, stat err=%v", offAged, err)
	}
}

type daemonSwarmPolicyTestDriver struct {
	sessionID string
	postFn    func(ctx context.Context, sessionID string) error
}

func (d *daemonSwarmPolicyTestDriver) PID() int            { return 0 }
func (d *daemonSwarmPolicyTestDriver) LastUsed() time.Time { return time.Now() }
func (d *daemonSwarmPolicyTestDriver) Touch()              {}
func (d *daemonSwarmPolicyTestDriver) Close()              {}
func (d *daemonSwarmPolicyTestDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "acp-swarm-" + d.sessionID, nil
}
func (d *daemonSwarmPolicyTestDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	if p.ProviderSessionID != "" {
		return p.ProviderSessionID, nil
	}
	return "acp-swarm-" + d.sessionID, nil
}
func (d *daemonSwarmPolicyTestDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "acp-swarm-fork-" + d.sessionID, nil
}
func (d *daemonSwarmPolicyTestDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	if d.postFn != nil {
		if err := d.postFn(ctx, d.sessionID); err != nil {
			return acp.SessionPromptResult{}, err
		}
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "swarm member complete"}, nil
}
func (d *daemonSwarmPolicyTestDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *daemonSwarmPolicyTestDriver) CancelSession(string) error { return nil }

func TestDaemonSwarmWorktreeValidatorRejectsArbitraryHostPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := makeShortRunDir(t)
	dataDir := filepath.Join(dataHome, "ace-lab")
	bundleProjDir := filepath.Join(tmp, "proj-bundle")
	dbProjDir := filepath.Join(tmp, "proj-db")
	deletedProjDir := filepath.Join(tmp, "proj-deleted")
	wtRoot := filepath.Join(dataDir, "worktrees")
	wtDir := filepath.Join(wtRoot, "proj-bundle", "wt-1")
	scratchRoot := filepath.Join(dataDir, "scratch")
	scratchDir := filepath.Join(scratchRoot, "sess-1")
	for _, d := range []string{
		homeDir, cfgHome, dataDir, bundleProjDir, dbProjDir, deletedProjDir, wtDir, scratchDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"), filepath.Join(dataDir, "knowledge"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	// Populate both an allowed file and a policy-denied file in bundleProjDir to verify Policy wiring.
	if err := os.WriteFile(filepath.Join(bundleProjDir, "allowed.txt"), []byte("line-one-allowed\n"), 0o600); err != nil {
		t.Fatalf("write allowed.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bundleProjDir, "secret.denied-test"), []byte("line-one-secret\n"), 0o600); err != nil {
		t.Fatalf("write secret.denied-test: %v", err)
	}

	// Symlink escape fixtures.
	evilWTLink := filepath.Join(wtRoot, "evil-etc")
	if err := os.Symlink("/etc", evilWTLink); err != nil {
		t.Fatalf("symlink evilWTLink: %v", err)
	}
	evilScratchLink := filepath.Join(scratchRoot, "evil-etc")
	if err := os.Symlink("/etc", evilScratchLink); err != nil {
		t.Fatalf("symlink evilScratchLink: %v", err)
	}
	selfScratchLink := filepath.Join(scratchRoot, "self-root")
	if err := os.Symlink(scratchRoot, selfScratchLink); err != nil {
		t.Fatalf("symlink selfScratchLink: %v", err)
	}
	danglingLink := filepath.Join(scratchRoot, "dangling")
	if err := os.Symlink("/etc/ace-lab-nonexistent-target", danglingLink); err != nil {
		t.Fatalf("symlink danglingLink: %v", err)
	}
	outsideToWTLink := filepath.Join(tmp, "outside-wt-link")
	if err := os.Symlink(wtDir, outsideToWTLink); err != nil {
		t.Fatalf("symlink outsideToWTLink: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	// Register a DB-only project and mark a bundle project deleted to verify live DB reconciliation.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, created_at)
		VALUES ('proj-db', 'DB', 'app', 'DB Project', ?, '[]', 'aqua', 1, ?);`, dbProjDir, time.Now().Unix()); err != nil {
		t.Fatalf("insert db project: %v", err)
	}
	if err := store.SaveDeletedProjectIDs(ctx, map[string]bool{"proj-deleted": true}, time.Now().Unix()); err != nil {
		t.Fatalf("SaveDeletedProjectIDs: %v", err)
	}

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   runDir,
			KnowledgeDir: filepath.Join(dataDir, "knowledge"),
			Approvals: config.ApprovalsConfig{
				DenyGlobs: []string{"**/*.denied-test"},
			},
			Projects: []config.ProjectConfig{
				{ID: "proj-bundle", Monogram: "PB", CategoryGlyph: "app", DisplayName: "Bundle Project", RootPath: bundleProjDir, AccentToken: "aqua"},
				{ID: "proj-deleted", Monogram: "PD", CategoryGlyph: "app", DisplayName: "Deleted Project", RootPath: deletedProjDir, AccentToken: "aqua"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub": {Kind: "swarm_stub", UnlimitedQuota: true},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleFast:     {Engine: "stub", Model: "stub-fast", BehaviorProfile: "ro"},
				config.RoleReviewer: {Engine: "stub", Model: "stub-rev", BehaviorProfile: "ro"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"ro": {ProfileID: "ro", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
	}

	broker := policy.NewBroker(&bundle.Daemon, policy.WithHomeDir(homeDir))
	mcpSrv := mcp.NewServer(store, blobStore, broker)

	var swarmEng *swarm.SwarmEngine
	var postFindingsForPolicyCheck atomic.Bool
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithDriverFactory("swarm_stub", func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			return &daemonSwarmPolicyTestDriver{
				sessionID: cfg.SessionID,
				postFn: func(pctx context.Context, sid string) error {
					if !postFindingsForPolicyCheck.Load() {
						return nil
					}
					if _, perr := swarmEng.PostEntry(pctx, sid, mcp.SwarmEntryInput{
						EntryKind:       swarm.EntryFinding,
						Severity:        "P1",
						Category:        "security",
						FilePath:        "secret.denied-test",
						LineStart:       1,
						LineEnd:         1,
						Title:           "Denied file finding",
						Detail:          "Must stay unverified when Policy broker is wired",
						EvidenceSnippet: "line-one-secret",
					}); perr != nil {
						return perr
					}
					if _, perr := swarmEng.PostEntry(pctx, sid, mcp.SwarmEntryInput{
						EntryKind:       swarm.EntryFinding,
						Severity:        "P2",
						Category:        "quality",
						FilePath:        "allowed.txt",
						LineStart:       1,
						LineEnd:         1,
						Title:           "Allowed file finding",
						Detail:          "Should be verified against disk",
						EvidenceSnippet: "line-one-allowed",
					}); perr != nil {
						return perr
					}
					return nil
				},
			}, nil
		}),
	)
	t.Cleanup(func() { acpMgr.Shutdown(context.Background()) })

	stack := &executionStack{
		broker: broker,
		mcpSrv: mcpSrv,
		acpMgr: acpMgr,
	}
	swarmEng = newDaemonSwarmEngine(bundle, store, stack, stack.broker, nil, "", filepath.Join(runDir, "ipc.sock"), "ace-lab")
	t.Cleanup(func() {
		if serr := swarmEng.Shutdown(context.Background()); serr != nil {
			t.Errorf("swarmEng.Shutdown: %v", serr)
		}
	})
	// (a) Reject arbitrary host paths, relative paths, traversal, symlink escapes, bare roots, and deleted project roots.
	rejectedPaths := []struct {
		name string
		path string
	}{
		{"root_slash", "/"},
		{"etc_dir", "/etc"},
		{"relative_dir", "relative/path"},
		{"dot_relative", "."},
		{"parent_traversal", wtRoot + "/proj-bundle/../../../etc"},
		{"symlink_worktree_escape", evilWTLink},
		{"symlink_scratch_escape", evilScratchLink},
		{"symlink_scratch_escape_nonexistent_child", filepath.Join(evilScratchLink, "nonexistent-child")},
		{"symlink_scratch_self", selfScratchLink},
		{"symlink_dangling", danglingLink},
		{"outside_symlink_into_worktrees", outsideToWTLink},
		{"bare_worktrees_root", wtRoot},
		{"bare_scratch_root", scratchRoot},
		{"deleted_project_root", deletedProjDir},
		{"unconfigured_tmp_dir", tmp},
	}
	oneWorker := 1
	for _, tc := range rejectedPaths {
		_, err := swarmEng.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:         "explore",
			Goal:         "reject " + tc.name,
			WorktreePath: tc.path,
			WorkerCount:  &oneWorker,
		})
		if !errors.Is(err, swarm.ErrSwarmInvalidSpec) || !strings.Contains(err.Error(), "worktree_path") {
			t.Fatalf("StartRun(%s=%q) err = %v, want ErrSwarmInvalidSpec mentioning worktree_path", tc.name, tc.path, err)
		}
	}
	var rejectedRunCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM swarm_runs;`).Scan(&rejectedRunCount); err != nil {
		t.Fatalf("count swarm_runs after rejections: %v", err)
	}
	if rejectedRunCount != 0 {
		t.Fatalf("swarm_runs count after rejected worktree paths = %d, want 0", rejectedRunCount)
	}

	// (b) Accept configured project roots (bundle + DB), managed worktrees, and managed scratch dirs;
	// verify Policy: stack.broker prevents reading denied files during digest synthesis on bundleProjDir.
	acceptedPaths := []struct {
		name        string
		path        string
		checkPolicy bool
	}{
		{"bundle_project_root", bundleProjDir, true},
		{"db_project_root", dbProjDir, false},
		{"managed_worktree", wtDir, false},
		{"managed_scratch", scratchDir, false},
	}
	for _, tc := range acceptedPaths {
		postFindingsForPolicyCheck.Store(tc.checkPolicy)
		info, err := swarmEng.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:           "explore",
			Goal:           "accept " + tc.name,
			WorktreePath:   tc.path,
			WorkerCount:    &oneWorker,
			Wait:           true,
			WaitTimeoutSec: 15,
		})
		if err != nil {
			t.Fatalf("StartRun(%s=%q) unexpected error: %v", tc.name, tc.path, err)
		}
		if info.Status != swarm.StatusDone {
			t.Fatalf("StartRun(%s=%q) status = %q, want %q", tc.name, tc.path, info.Status, swarm.StatusDone)
		}
		if tc.checkPolicy {
			fullInfo, gerr := swarmEng.GetRun(ctx, info.ID, true, 0, 50)
			if gerr != nil {
				t.Fatalf("GetRun(%s): %v", info.ID, gerr)
			}
			var deniedStatus, allowedStatus string
			for _, e := range fullInfo.Entries {
				switch e.FilePath {
				case "secret.denied-test":
					deniedStatus = e.VerificationStatus
				case "allowed.txt":
					allowedStatus = e.VerificationStatus
				}
			}
			if deniedStatus != swarm.VerifyUnverified {
				t.Fatalf("denied file verification_status = %q, want %q (Policy broker must block synthesis reads)", deniedStatus, swarm.VerifyUnverified)
			}
			if allowedStatus != swarm.VerifyVerified {
				t.Fatalf("allowed file verification_status = %q, want %q", allowedStatus, swarm.VerifyVerified)
			}
		}
	}

	// (c) Verify daemonFlowController.ShutdownContext honors its bounded timeout when a flow worker blocks
	// and prevents new background launches after shutdown.
	flowCtrl := newDaemonFlowController(nil, bundle, store, nil)
	blockCh := make(chan struct{})
	if !flowCtrl.tryAddBG() {
		t.Fatalf("expected tryAddBG to succeed before shutdown")
	}
	go func() {
		defer flowCtrl.wg.Done()
		<-blockCh
	}()
	expiredCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := flowCtrl.ShutdownContext(expiredCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ShutdownContext(canceled) = %v, want context.Canceled", err)
	}
	if flowCtrl.tryAddBG() {
		t.Fatalf("expected tryAddBG to fail after shutdown")
	}
	close(blockCh)
	if err := flowCtrl.ShutdownContext(ctx); err != nil {
		t.Fatalf("ShutdownContext after unblock = %v, want nil", err)
	}
}

// writeTestConfigFile writes a fixture file under an isolated temp dir, creating parents.
func writeTestConfigFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// writeTestCoreConfigBundle writes a minimal self-contained core config dir
// (config.toml, engines.toml, routing.toml, models/base.toml). Routing roles reference the
// "req-acp" engine, which is expected to be contributed by a drop-in plugin.
func writeTestCoreConfigBundle(t *testing.T, dir, extraDaemonTOML string) {
	t.Helper()
	cfg := fmt.Sprintf(`listen_addr = "127.0.0.1:8790"
compat_status_listen = "127.0.0.1:8799"
data_dir = %q
runtime_dir = %q
max_warm_workers = 2
idle_ttl_sec = 60
grace_seconds = 10
%s
[execution]
light_concurrency = 2
heavy_concurrency = 1

[quota]
mode = "unlimited"

[ship]
policy = "local_commit"

[[scheduled_jobs]]
id = "core-maint"
kind = "script"
schedule = "0 3 * * *"
trigger = "timer"
command = ["true"]
enabled = true
`, filepath.Join(dir, "data"), filepath.Join(dir, "run"), extraDaemonTOML)

	eng := `[engines.core-acp]
command = "true"
args = ["acp"]
unlimited_quota = true
`
	routing := `disallow_models = ["claude-opus-*"]

[roles.architect]
engine = "req-acp"
model = "req-model"
behavior_profile = "base-prof"

[roles.implementer]
engine = "req-acp"
model = "req-model"
behavior_profile = "base-prof"

[roles.reviewer]
engine = "req-acp"
model = "req-model"
behavior_profile = "base-prof"

[roles.fast]
engine = "req-acp"
model = "req-model"
behavior_profile = "base-prof"
`
	model := `profile_id = "base-prof"
inherits = ""
match_patterns = ["*req*"]

[edit_strategy]
mode = "fuzzy_4stage"
max_single_edit_lines = 100
block_shell_file_mutation = true

[tool_preset]
preset = "standard"
tool_output_max_lines = 100

[context_policy]
prune_after_turns = 5
handoff_threshold_pct = 70
max_active_skills = 2

[engine_passthrough]
reasoning_trace_mode = "none"
cache_hint_mode = "implicit_prefix"

[workflow_policy]
require_plan_above_files = 3
max_same_error_before_replan = 2
review_strictness = "standard"
middleware = []
`
	writeTestConfigFile(t, filepath.Join(dir, "config.toml"), cfg)
	writeTestConfigFile(t, filepath.Join(dir, "engines.toml"), eng)
	writeTestConfigFile(t, filepath.Join(dir, "routing.toml"), routing)
	writeTestConfigFile(t, filepath.Join(dir, "models", "base.toml"), model)
}

// writeTestReqPlugin installs the drop-in plugin that provides the "req-acp" engine
// referenced by the core routing.toml written by writeTestCoreConfigBundle.
func writeTestReqPlugin(t *testing.T, cfgDir string) {
	t.Helper()
	writeTestConfigFile(t, filepath.Join(cfgDir, "plugins", "req-plugin", "plugin.toml"), `id = "req-plugin"
version = "1.0.0"
description = "Provides the engine referenced by core routing.toml"

[engines.req-acp]
command = "true"
args = ["acp"]
unlimited_quota = true
`)
}

func TestDaemonTwoPhasePluginBootQuarantineAndCLIOverrides(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	writeTestCoreConfigBundle(t, cfgDir, "")
	writeTestReqPlugin(t, cfgDir)

	// opt-plugin provides an independent extra engine that is safe to disable.
	writeTestConfigFile(t, filepath.Join(cfgDir, "plugins", "opt-plugin", "plugin.toml"), `id = "opt-plugin"
version = "1.0.0"
description = "Provides an independent extra engine"

[engines.opt-acp]
command = "true"
args = ["acp"]
unlimited_quota = true
`)

	bf := bundleFlags{configDir: cfgDir}
	pluginStates := func(bundle config.Bundle) map[string]bool {
		states := make(map[string]bool, len(bundle.Plugins))
		for _, p := range bundle.Plugins {
			states[p.ID] = p.Enabled
		}
		return states
	}

	// (b) Disabling an optional plugin must load cleanly with no quarantine diagnostic.
	var optStderr bytes.Buffer
	optBundle, optFallbackErr, err := loadDaemonBundleWithPluginOverrides(&bf, map[string]bool{"opt-plugin": false}, &optStderr)
	if err != nil {
		t.Fatalf("loadDaemonBundleWithPluginOverrides(opt-plugin disabled) = %v, want nil", err)
	}
	if optFallbackErr != "" {
		t.Fatalf("opt-plugin disabled fallbackErr = %q, want empty", optFallbackErr)
	}
	if optStderr.Len() != 0 {
		t.Fatalf("opt-plugin disabled wrote unexpected stderr: %q", optStderr.String())
	}
	if len(optBundle.QuarantinedSlots) != 0 {
		t.Fatalf("opt-plugin disabled QuarantinedSlots = %+v, want empty", optBundle.QuarantinedSlots)
	}
	optStates := pluginStates(optBundle)
	if enabled, present := optStates["opt-plugin"]; !present || enabled {
		t.Fatalf("opt-plugin state = (present=%v, enabled=%v), want present and disabled", present, enabled)
	}
	if !optStates["req-plugin"] {
		t.Fatalf("req-plugin state = %v, want enabled", optStates["req-plugin"])
	}
	if _, ok := optBundle.Engines.Engines["req-acp"]; !ok {
		t.Fatalf("overridden bundle is missing the req-acp engine")
	}
	if _, ok := optBundle.Engines.Engines["opt-acp"]; ok {
		t.Fatalf("overridden bundle still exposes opt-acp although opt-plugin is disabled")
	}

	// (c) Disabling a plugin that core routing depends on must apply Fail-Isolated Quarantine:
	// the disabled plugin stays strictly off, only the affected slots are isolated, and the
	// diagnostic is surfaced instead of fail-open re-enabling the plugin.
	var quarantineStderr bytes.Buffer
	quarantineBundle, quarantineErr, err := loadDaemonBundleWithPluginOverrides(&bf, map[string]bool{"req-plugin": false}, &quarantineStderr)
	if err != nil {
		t.Fatalf("loadDaemonBundleWithPluginOverrides(req-plugin disabled) = %v, want nil (fail-isolated quarantine)", err)
	}
	if quarantineErr == "" {
		t.Fatalf("quarantine diagnostic = empty, want the original load error plus quarantined slots")
	}
	if !strings.Contains(quarantineErr, "req-acp") {
		t.Fatalf("quarantine diagnostic = %q, want it to mention the undefined req-acp engine", quarantineErr)
	}
	for _, slot := range []string{"roles.architect", "roles.implementer", "roles.reviewer", "roles.fast"} {
		if !strings.Contains(quarantineErr, slot) {
			t.Fatalf("quarantine diagnostic = %q, want it to list quarantined slot %q", quarantineErr, slot)
		}
		if _, ok := quarantineBundle.QuarantinedSlots[slot]; !ok {
			t.Fatalf("QuarantinedSlots[%q] missing: %+v", slot, quarantineBundle.QuarantinedSlots)
		}
	}
	if !strings.Contains(quarantineStderr.String(), "plugin boot quarantine active") {
		t.Fatalf("stderr = %q, want a quarantine diagnostic", quarantineStderr.String())
	}
	quarantineStates := pluginStates(quarantineBundle)
	if enabled, present := quarantineStates["req-plugin"]; !present || enabled {
		t.Fatalf("quarantine bundle req-plugin state = (present=%v, enabled=%v), want present and disabled", present, enabled)
	}
	if _, ok := quarantineBundle.Engines.Engines["req-acp"]; ok {
		t.Fatalf("quarantine bundle exposes req-acp although req-plugin is disabled")
	}
	if _, ok := quarantineBundle.Engines.Engines["opt-acp"]; !ok {
		t.Fatalf("quarantine bundle lost the independent opt-acp engine")
	}
	if _, ok := quarantineBundle.Engines.Engines["core-acp"]; !ok {
		t.Fatalf("quarantine bundle lost the core-acp engine")
	}
	if len(quarantineBundle.Routing.Roles) != 0 {
		t.Fatalf("quarantine bundle still binds %d routing roles, want all four isolated", len(quarantineBundle.Routing.Roles))
	}

	// (d) CLI overrides must be re-applied on both the strict and the quarantined bundle.
	overrideDataDir := filepath.Join(tmp, "override-data")
	overrideRuntimeDir := filepath.Join(tmp, "override-run")
	overrideListen := "127.0.0.1:8891"
	overrideCompat := "127.0.0.1:8892"
	overrideAuthTokenFile := filepath.Join(tmp, "override-auth.token")
	writeTestConfigFile(t, overrideAuthTokenFile, "override-token\n")
	applyCLIOverrides := func(dcfg *config.DaemonConfig) {
		applyDaemonDirOverrides(dcfg, overrideDataDir, overrideRuntimeDir, overrideListen, overrideCompat)
		dcfg.AuthTokenFile = overrideAuthTokenFile
	}
	for _, tc := range []struct {
		name   string
		bundle *config.Bundle
	}{
		{"normal", &optBundle},
		{"quarantine", &quarantineBundle},
	} {
		applyCLIOverrides(&tc.bundle.Daemon)
		dcfg := tc.bundle.Daemon
		if dcfg.DataDir != overrideDataDir {
			t.Fatalf("%s bundle data_dir = %q, want %q", tc.name, dcfg.DataDir, overrideDataDir)
		}
		if dcfg.RuntimeDir != overrideRuntimeDir {
			t.Fatalf("%s bundle runtime_dir = %q, want %q", tc.name, dcfg.RuntimeDir, overrideRuntimeDir)
		}
		if dcfg.ListenAddr != overrideListen {
			t.Fatalf("%s bundle listen_addr = %q, want %q", tc.name, dcfg.ListenAddr, overrideListen)
		}
		if dcfg.CompatStatusListen != overrideCompat {
			t.Fatalf("%s bundle compat_status_listen = %q, want %q", tc.name, dcfg.CompatStatusListen, overrideCompat)
		}
		if dcfg.AuthTokenFile != overrideAuthTokenFile {
			t.Fatalf("%s bundle auth_token_file = %q, want %q", tc.name, dcfg.AuthTokenFile, overrideAuthTokenFile)
		}
	}
}

// writeTestCanaryScript writes an executable script that touches marker when invoked and prints a
// minimal valid quota probe payload so a control run completes without a parse failure.
func writeTestCanaryScript(t *testing.T, path, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	script := "#!/bin/sh\ntouch " + marker + "\nprintf '%s\\n' '{\"buckets\":{\"canary\":1.0}}'\nexit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write canary script %s: %v", path, err)
	}
}

// TestDaemonPluginQuarantineNeverExecutesDisabledPluginBinaries proves Fail-Isolated Quarantine boot
// never invokes a disabled plugin's probe or engine binary, even when routing.toml still references
// the engine that plugin provided. The control phase first executes the canary while the plugin is
// enabled, so the "marker absent" assertions after quarantine are meaningful.
func TestDaemonPluginQuarantineNeverExecutesDisabledPluginBinaries(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	writeTestCoreConfigBundle(t, cfgDir, "")

	marker := filepath.Join(tmp, "canary-invoked.marker")
	plugDir := filepath.Join(cfgDir, "plugins", "req-plugin")
	canaryEngine := filepath.Join(plugDir, "canary-engine.sh")
	canaryProbe := filepath.Join(plugDir, "canary-probe.sh")
	writeTestCanaryScript(t, canaryEngine, marker)
	writeTestCanaryScript(t, canaryProbe, marker)
	writeTestConfigFile(t, filepath.Join(plugDir, "plugin.toml"), `id = "req-plugin"
version = "1.0.0"
description = "Provides the engine referenced by core routing.toml plus a canary quota probe"

[engines.req-acp]
command = "${PLUGIN_DIR}/canary-engine.sh"
args = ["acp"]
unlimited_quota = true

[quota_override]
probe_command = ["${PLUGIN_DIR}/canary-probe.sh"]
probe_timeout_s = 5
`)

	ctx := context.Background()
	markerExists := func() bool {
		_, serr := os.Stat(marker)
		if serr == nil {
			return true
		}
		if !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("stat canary marker: %v", serr)
		}
		return false
	}
	bf := bundleFlags{configDir: cfgDir}

	// (a) Control: while req-plugin is enabled the canary probe really executes and writes the marker.
	var enabledStderr bytes.Buffer
	enabledBundle, enabledDiag, err := loadDaemonBundleWithPluginOverrides(&bf, nil, &enabledStderr)
	if err != nil {
		t.Fatalf("loadDaemonBundleWithPluginOverrides(no overrides) = %v", err)
	}
	if enabledDiag != "" {
		t.Fatalf("no-override diagnostic = %q, want empty", enabledDiag)
	}
	if enabledStderr.Len() != 0 {
		t.Fatalf("no-override stderr = %q, want empty", enabledStderr.String())
	}
	enabledSpec, ok := enabledBundle.Engines.Engines["req-acp"]
	if !ok {
		t.Fatalf("enabled bundle is missing req-acp")
	}
	if enabledSpec.Command != canaryEngine {
		t.Fatalf("enabled req-acp command = %q, want %q", enabledSpec.Command, canaryEngine)
	}
	if markerExists() {
		t.Fatalf("canary marker exists before any probe ran")
	}
	enabledProbe := quota.NewCommandProbeAdapter(enabledBundle.Daemon.Quota, nil)
	ratios, perr := enabledProbe.FetchBuckets(ctx)
	if perr != nil {
		t.Fatalf("control probe FetchBuckets: %v", perr)
	}
	if got := ratios["canary"]; got != 1.0 {
		t.Fatalf("control probe ratios = %+v, want canary=1.0", ratios)
	}
	if !markerExists() {
		t.Fatalf("control probe did not execute the canary binary; marker %s absent", marker)
	}
	if rerr := os.Remove(marker); rerr != nil {
		t.Fatalf("remove canary marker: %v", rerr)
	}

	// (b) Phase B quarantine: disabling the plugin keeps its engine, probe, and allowlist rules out of
	// the bundle although routing.toml still references req-acp.
	var quarantineStderr bytes.Buffer
	quarantineBundle, quarantineDiag, err := loadDaemonBundleWithPluginOverrides(&bf, map[string]bool{"req-plugin": false}, &quarantineStderr)
	if err != nil {
		t.Fatalf("loadDaemonBundleWithPluginOverrides(req-plugin disabled) = %v", err)
	}
	if quarantineDiag == "" {
		t.Fatalf("quarantine diagnostic = empty, want the strict failure plus quarantined slots")
	}
	if _, present := quarantineBundle.Engines.Engines["req-acp"]; present {
		t.Fatalf("quarantine bundle registered req-acp from a disabled plugin")
	}
	if len(quarantineBundle.Daemon.Quota.ProbeCommand) != 0 {
		t.Fatalf("quarantine bundle leaked disabled plugin probe_command %v", quarantineBundle.Daemon.Quota.ProbeCommand)
	}
	for _, rule := range quarantineBundle.Daemon.Approvals.AllowProbeCommands {
		if strings.Contains(rule.Binary, plugDir) {
			t.Fatalf("quarantine bundle leaked disabled plugin probe allowlist entry %q", rule.Binary)
		}
	}
	for id, spec := range quarantineBundle.Engines.Engines {
		if strings.Contains(spec.Command, plugDir) {
			t.Fatalf("quarantine bundle leaked disabled plugin engine %q command %q", id, spec.Command)
		}
	}
	quarantineProbe := quota.NewCommandProbeAdapter(quarantineBundle.Daemon.Quota, nil)
	if _, qerr := quarantineProbe.FetchBuckets(ctx); !errors.Is(qerr, quota.ErrQuotaProbeFailed) {
		t.Fatalf("quarantine probe FetchBuckets = %v, want ErrQuotaProbeFailed (no probe_command)", qerr)
	}
	if markerExists() {
		t.Fatalf("quarantine bundle executed the disabled plugin canary probe binary")
	}
	if hasDaemonReviewerBinding(quarantineBundle) {
		t.Fatalf("quarantine bundle still reports a reviewer binding")
	}
	if _, berr := newDaemonReviewerBaseConfigForProject(quarantineBundle, cfgDir, filepath.Join(tmp, "ipc.sock"), "ace-lab", tmp, "", nil); !errors.Is(berr, errMissingReviewerBinding) {
		t.Fatalf("reviewer base config = %v, want errMissingReviewerBinding", berr)
	}
	if catalog := quarantineBundle.ResolvedModelCatalog(); len(catalog) != 0 {
		t.Fatalf("quarantine model catalog = %+v, want empty", catalog)
	}
	// The daemon still boots a full execution stack from the quarantined bundle without touching the canary.
	stack, serr := buildExecutionStack(quarantineBundle, cfgDir, nil, nil, nil)
	if serr != nil {
		t.Fatalf("buildExecutionStack(quarantine): %v", serr)
	}
	defer stack.acpMgr.Shutdown(ctx)
	if markerExists() {
		t.Fatalf("building the execution stack executed the disabled plugin canary binary")
	}
}

func TestCheckConfigOwnerProfileFileLint(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	writeTestCoreConfigBundle(t, cfgDir, `stale_terms = ["forbidden_stale"]`+"\n")
	writeTestReqPlugin(t, cfgDir)

	// Drop-in plugin claims OWNER_PROFILE.md as its owner profile; relative paths in
	// plugin.toml are anchored to the plugin directory.
	pluginDir := filepath.Join(cfgDir, "plugins", "owner-profile")
	writeTestConfigFile(t, filepath.Join(pluginDir, "plugin.toml"), `id = "owner-profile"
version = "1.0.0"
description = "Declares the plugin-owned OWNER_PROFILE.md"

owner_profile_file = "OWNER_PROFILE.md"
`)
	ownerProfile := filepath.Join(pluginDir, "OWNER_PROFILE.md")
	cleanOwnerProfile := `# Owner Profile

- Language: Japanese
- Git author: EruMaru
- Keep changes minimal and verifiable.
`

	runCheckConfig := func() (string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := cmdCheckConfig([]string{"--config-dir", cfgDir}, &stdout, &stderr)
		if err != nil {
			return "", fmt.Errorf("%w (stderr=%s)", err, stderr.String())
		}
		return stdout.String(), nil
	}

	t.Run("stale term", func(t *testing.T) {
		writeTestConfigFile(t, ownerProfile, "# Owner Profile\n\nLegacy guidance still references forbidden_stale workflows.\n")
		_, err := runCheckConfig()
		if err == nil {
			t.Fatalf("cmdCheckConfig with stale term = nil, want error mentioning OWNER_PROFILE.md")
		}
		if !strings.Contains(err.Error(), "OWNER_PROFILE.md") {
			t.Fatalf("cmdCheckConfig stale-term error = %v, want it to mention OWNER_PROFILE.md", err)
		}
		if !strings.Contains(err.Error(), "forbidden_stale") {
			t.Fatalf("cmdCheckConfig stale-term error = %v, want it to name the stale term", err)
		}

		writeTestConfigFile(t, ownerProfile, cleanOwnerProfile)
		stdoutOut, err := runCheckConfig()
		if err != nil {
			t.Fatalf("cmdCheckConfig after clean OWNER_PROFILE.md = %v, want nil", err)
		}
		if !strings.Contains(stdoutOut, "OK:") {
			t.Fatalf("cmdCheckConfig stdout = %q, want OK summary", stdoutOut)
		}
	})

	t.Run("token budget", func(t *testing.T) {
		writeTestConfigFile(t, ownerProfile, strings.Repeat("budget filler prose ", 500))
		_, err := runCheckConfig()
		if err == nil {
			t.Fatalf("cmdCheckConfig with oversized OWNER_PROFILE.md = nil, want error mentioning OWNER_PROFILE.md")
		}
		if !strings.Contains(err.Error(), "OWNER_PROFILE.md") {
			t.Fatalf("cmdCheckConfig budget error = %v, want it to mention OWNER_PROFILE.md", err)
		}
		if !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("cmdCheckConfig budget error = %v, want the token budget rule message", err)
		}

		writeTestConfigFile(t, ownerProfile, cleanOwnerProfile)
		stdoutOut, err := runCheckConfig()
		if err != nil {
			t.Fatalf("cmdCheckConfig after trimming OWNER_PROFILE.md = %v, want nil", err)
		}
		if !strings.Contains(stdoutOut, "OK:") {
			t.Fatalf("cmdCheckConfig stdout = %q, want OK summary", stdoutOut)
		}
	})
}

func TestDaemonSwarmReviewAdapterWorkerCapLogic(t *testing.T) {
	baseBundle := func(lenses []config.SwarmMemberTemplate) config.Bundle {
		return config.Bundle{
			Daemon: config.DaemonConfig{
				Swarm: config.SwarmConfig{
					Presets: map[string]config.SwarmPresetConfig{
						"review": {
							Kind:   "review",
							Lenses: lenses,
						},
						"final_review": {
							Kind:   "review",
							Lenses: lenses,
						},
						"explore": {
							Kind:   "explore",
							Lenses: lenses,
						},
					},
				},
			},
			Engines: config.EnginesConfig{
				Engines: map[string]config.EngineSpec{
					"eng-acp":  {Kind: "acp_stdio", Command: "true"},
					"eng-http": {Kind: "openai_http", Endpoint: "http://127.0.0.1:1/v1"},
				},
			},
			Routing: config.RoutingConfig{
				Roles: map[config.RoleID]config.RoleBinding{
					config.RoleFast:     {Engine: "eng-acp", Model: "model-acp", BehaviorProfile: "prof-default"},
					config.RoleReviewer: {Engine: "eng-http", Model: "model-http", BehaviorProfile: "prof-default"},
				},
				Models: []config.ModelCatalogEntry{
					{Engine: "eng-acp", Model: "model-acp", BehaviorProfile: "prof-default", Efforts: []string{"low", "medium", "high"}},
					{Engine: "eng-http", Model: "model-http", BehaviorProfile: "prof-default", Efforts: []string{"low", "medium", "high"}},
				},
			},
			Profiles: map[string]config.ModelBehaviorProfile{
				"prof-default": {ProfileID: "prof-default", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
			},
		}
	}

	httpLenses := []config.SwarmMemberTemplate{
		{ID: "l1", Engine: "eng-http", Model: "model-http"},
		{ID: "l2", Engine: "eng-http", Model: "model-http"},
		{ID: "l3", Engine: "eng-http", Model: "model-http"},
		{ID: "l4", Engine: "eng-http", Model: "model-http"},
	}
	mixedLenses := []config.SwarmMemberTemplate{
		{ID: "l1", Engine: "eng-http", Model: "model-http"},
		{ID: "l2", Engine: "eng-http", Model: "model-http"},
		{ID: "l3", Engine: "eng-http", Model: "model-http"},
		{ID: "l4", Engine: "eng-acp", Model: "model-acp"},
	}
	acpLenses := []config.SwarmMemberTemplate{
		{ID: "l1", Engine: "eng-acp", Model: "model-acp"},
		{ID: "l2", Engine: "eng-acp", Model: "model-acp"},
		{ID: "l3", Engine: "eng-acp", Model: "model-acp"},
		{ID: "l4", Engine: "eng-acp", Model: "model-acp"},
	}

	t.Run("default_settings_4_http_lenses_with_acp_role_fast_not_throttled", func(t *testing.T) {
		a := &daemonSwarmReviewAdapter{
			bundle:           baseBundle(httpLenses),
			settingsProvider: config.DefaultUserSettings,
		}
		if got := a.resolveReviewWorkerCount("review"); got != nil {
			t.Fatalf("resolveReviewWorkerCount(review) = %d, want nil (full preset concurrency)", *got)
		}
	})

	t.Run("default_settings_with_acp_lens_caps_to_1", func(t *testing.T) {
		a := &daemonSwarmReviewAdapter{
			bundle:           baseBundle(mixedLenses),
			settingsProvider: config.DefaultUserSettings,
		}
		got := a.resolveReviewWorkerCount("review")
		if got == nil || *got != 1 {
			t.Fatalf("resolveReviewWorkerCount(review) = %v, want 1", got)
		}
	})

	t.Run("default_settings_empty_engine_and_empty_lenses_use_role_fallback", func(t *testing.T) {
		aEmpty := &daemonSwarmReviewAdapter{
			bundle:           baseBundle(nil),
			settingsProvider: config.DefaultUserSettings,
		}
		if got := aEmpty.resolveReviewWorkerCount("review"); got != nil {
			t.Fatalf("empty lenses review workerCount = %d, want nil (RoleReviewer is openai_http)", *got)
		}
		if got := aEmpty.resolveReviewWorkerCount("final_review"); got != nil {
			t.Fatalf("empty lenses final_review workerCount = %d, want nil (RoleReviewer is openai_http)", *got)
		}
		if got := aEmpty.resolveReviewWorkerCount("explore"); got == nil || *got != 1 {
			t.Fatalf("empty lenses explore workerCount = %v, want 1 (RoleFast is acp_stdio)", got)
		}

		aRoleLens := &daemonSwarmReviewAdapter{
			bundle: baseBundle([]config.SwarmMemberTemplate{
				{ID: "l1", Engine: "eng-http", Model: "model-http"},
				{ID: "l2", Role: config.RoleFast},
			}),
			settingsProvider: config.DefaultUserSettings,
		}
		if got := aRoleLens.resolveReviewWorkerCount("review"); got == nil || *got != 1 {
			t.Fatalf("role-fallback lens workerCount = %v, want 1", got)
		}
	})

	t.Run("explicit_override_to_acp_caps_to_1", func(t *testing.T) {
		settings := config.DefaultUserSettings()
		settings.FeatureModels[config.FeatureSlotSwarmLens] = config.FeatureModelOverride{
			Engine:          "eng-acp",
			Model:           "model-acp",
			BehaviorProfile: "prof-default",
		}
		a := &daemonSwarmReviewAdapter{
			bundle:           baseBundle(httpLenses),
			settingsProvider: func() config.UserSettings { return config.CloneUserSettings(settings) },
		}
		got := a.resolveReviewWorkerCount("review")
		if got == nil || *got != 1 {
			t.Fatalf("explicit acp_stdio override workerCount = %v, want 1", got)
		}
	})

	t.Run("explicit_override_to_http_does_not_cap", func(t *testing.T) {
		settings := config.DefaultUserSettings()
		settings.FeatureModels[config.FeatureSlotSwarmLens] = config.FeatureModelOverride{
			Engine:          "eng-http",
			Model:           "model-http",
			BehaviorProfile: "prof-default",
		}
		a := &daemonSwarmReviewAdapter{
			bundle:           baseBundle(acpLenses),
			settingsProvider: func() config.UserSettings { return config.CloneUserSettings(settings) },
		}
		if got := a.resolveReviewWorkerCount("review"); got != nil {
			t.Fatalf("explicit openai_http override workerCount = %d, want nil", *got)
		}
	})
}

func TestTrackACmdWiringSecurityDialectReviewerAndEffort(t *testing.T) {
	t.Run("p0_2_buildExecutionStack_protects_daemon_secret_files", func(t *testing.T) {
		tmp := t.TempDir()
		wtDir := filepath.Join(tmp, "wt")
		if err := os.MkdirAll(wtDir, 0o700); err != nil {
			t.Fatalf("mkdir wt: %v", err)
		}
		forgejoSec := filepath.Join(wtDir, "forgejo.hmac")
		vapidSec := filepath.Join(wtDir, "vapid.key")
		whSec := filepath.Join(wtDir, "webhook.hmac")
		normalFile := filepath.Join(wtDir, "normal.txt")
		for _, p := range []string{forgejoSec, vapidSec, whSec, normalFile} {
			if err := os.WriteFile(p, []byte("test"), 0o600); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
		}
		bundle := config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:                  filepath.Join(tmp, "data"),
				RuntimeDir:               filepath.Join(tmp, "run"),
				KnowledgeDir:             filepath.Join(tmp, "knowledge"),
				ForgejoWebhookSecretFile: forgejoSec,
				Notifications: config.NotificationsConfig{
					WebPushVAPIDPrivateKeyFile: vapidSec,
					Webhooks: []config.WebhookSinkConfig{
						{Name: "alerts", URL: "https://example.invalid/hook", HMACSecretFile: whSec},
					},
				},
			},
		}
		stack, err := buildExecutionStack(bundle, filepath.Join(tmp, "cfg"), nil, nil, nil)
		if err != nil {
			t.Fatalf("buildExecutionStack: %v", err)
		}
		defer stack.acpMgr.Shutdown(context.Background())

		pctx := policy.SessionContext{WorktreePath: wtDir, Mode: "act"}
		for _, sec := range []string{forgejoSec, vapidSec, whSec} {
			if err := stack.broker.CheckPathAccess(pctx, sec, policy.AccessRead); err == nil {
				t.Fatalf("CheckPathAccess(%s) = nil, want denied protected secret path", sec)
			}
		}
		if err := stack.broker.CheckPathAccess(pctx, normalFile, policy.AccessRead); err != nil {
			t.Fatalf("CheckPathAccess(%s) = %v, want nil", normalFile, err)
		}
	})

	t.Run("p1_2_flow_agent_runner_custom_skills_dialect", func(t *testing.T) {
		tmp := t.TempDir()
		runDir := filepath.Join(tmp, "run")
		workDir := filepath.Join(tmp, "work")
		knowDir := filepath.Join(tmp, "knowledge")
		for _, d := range []string{runDir, workDir, knowDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		bundle := config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:      filepath.Join(tmp, "data"),
				RuntimeDir:   runDir,
				KnowledgeDir: knowDir,
			},
			Engines: config.EnginesConfig{
				Engines: map[string]config.EngineSpec{
					"eng-custom": {
						Command:    "true",
						ACPDialect: &config.ACPDialectConfig{SkillsRelDir: ".custom/skills"},
					},
				},
			},
			Routing: config.RoutingConfig{
				Roles: map[config.RoleID]config.RoleBinding{
					config.RoleImplementer: {Engine: "eng-custom", Model: "m1", BehaviorProfile: "p1"},
				},
			},
			Profiles: map[string]config.ModelBehaviorProfile{
				"p1": {ProfileID: "p1", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
			},
		}
		runner := newDaemonFlowAgentRunner(nil, nil, nil, nil, bundle, filepath.Join(tmp, "cfg"), "", "ace-lab")
		cfg := runner.buildSessionConfig(flow.AgentNodeRequest{SessionID: "flow:run1:n1", WorktreePath: workDir})
		wantAdd, wantMount := acp.SessionSkillsAddDirForDialect(runDir, "flow:run1:n1", ".custom/skills")
		if cfg.SkillsAddDir != wantAdd || cfg.PolicyContext.SkillsMountDir != wantMount {
			t.Fatalf("dialect skills paths = (%q, %q), want (%q, %q)", cfg.SkillsAddDir, cfg.PolicyContext.SkillsMountDir, wantAdd, wantMount)
		}
	})

	t.Run("p1_4_daemon_reviewer_live_profiles_and_static_prefix_builder", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "cfg")
		knowDir := filepath.Join(tmp, "knowledge")
		wtDir := filepath.Join(tmp, "wt")
		for _, d := range []string{cfgDir, knowDir, wtDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		if err := os.WriteFile(filepath.Join(knowDir, "OWNER_PROFILE.md"), []byte("OWNER_MARKER_TEXT"), 0o600); err != nil {
			t.Fatalf("write OWNER_PROFILE.md: %v", err)
		}
		bundle := config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:      filepath.Join(tmp, "data"),
				RuntimeDir:   filepath.Join(tmp, "run"),
				KnowledgeDir: knowDir,
			},
			Engines: config.EnginesConfig{
				Engines: map[string]config.EngineSpec{
					"eng-base":     {Command: "true"},
					"eng-override": {Command: "true"},
				},
			},
			Routing: config.RoutingConfig{
				Roles: map[config.RoleID]config.RoleBinding{
					config.RoleReviewer: {Engine: "eng-base", Model: "m-base", BehaviorProfile: "prof-base"},
				},
			},
			Profiles: map[string]config.ModelBehaviorProfile{
				"prof-base":     {ProfileID: "prof-base", PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "STALE_BASE_ADDENDUM"}},
				"prof-override": {ProfileID: "prof-override", PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "STALE_OVERRIDE_ADDENDUM"}},
			},
		}
		mgr := acp.NewWorkerManager()
		defer mgr.Shutdown(context.Background())

		rev := newDaemonReviewer(bundle, mgr, nil, cfgDir, "", "ace-lab")
		rev.SetProfileProvider(func(profileID, _, _ string) config.ModelBehaviorProfile {
			if profileID == "prof-override" {
				return config.ModelBehaviorProfile{
					ProfileID:     "prof-override",
					PromptOverlay: config.PromptOverlayConfig{StaticPrefixAddendum: "LIVE_OVERRIDE_ADDENDUM"},
				}
			}
			return bundle.Profiles[profileID]
		})
		inner, err := rev.buildACPReviewer(gate.ReviewerRequest{SessionID: "s1", WorktreePath: wtDir})
		if err != nil {
			t.Fatalf("buildACPReviewer: %v", err)
		}
		liveBundle := inner.BundleProvider()
		gotLive := liveBundle.Profiles["prof-override"]
		if gotLive.PromptOverlay.StaticPrefixAddendum != "LIVE_OVERRIDE_ADDENDUM" {
			t.Fatalf("live BundleProvider addendum = %q, want LIVE_OVERRIDE_ADDENDUM", gotLive.PromptOverlay.StaticPrefixAddendum)
		}
		if bundle.Profiles["prof-override"].PromptOverlay.StaticPrefixAddendum != "STALE_OVERRIDE_ADDENDUM" {
			t.Fatalf("BundleProvider mutated original bundle profiles")
		}
		rebuilt := inner.StaticPrefixBuilder(gotLive, "eng-override", "m-override")
		if !strings.Contains(rebuilt, "LIVE_OVERRIDE_ADDENDUM") || !strings.Contains(rebuilt, "OWNER_MARKER_TEXT") {
			t.Fatalf("rebuilt StaticPrefix = %q, want LIVE_OVERRIDE_ADDENDUM and OWNER_MARKER_TEXT", rebuilt)
		}
		if strings.Contains(rebuilt, "STALE_BASE_ADDENDUM") {
			t.Fatalf("rebuilt StaticPrefix leaked STALE_BASE_ADDENDUM: %q", rebuilt)
		}
	})

	t.Run("p2_5b_ctl_acp_run_effort_error_includes_max", func(t *testing.T) {
		var out bytes.Buffer
		err := ctlACPRun([]string{"--prompt", "hi", "--effort", "bogus"}, &out)
		if err == nil || !strings.Contains(err.Error(), "(must be low|medium|high|xhigh|max)") {
			t.Fatalf("ctlACPRun invalid effort err = %v, want message containing (must be low|medium|high|xhigh|max)", err)
		}
	})
}

type stubFlowQuotaBucketPolicyGuard struct {
	checks       atomic.Int32
	inspectCalls atomic.Int32
	mu           sync.Mutex
	lastEngine   string
	lastModel    string
}

func (s *stubFlowQuotaBucketPolicyGuard) CheckBeforeTurn(_ context.Context, engineID, modelID string) (quota.Status, error) {
	s.checks.Add(1)
	s.mu.Lock()
	s.lastEngine = engineID
	s.lastModel = modelID
	s.mu.Unlock()
	return quota.Status{
		Bucket:         "bucket-no-wait",
		Allowed:        false,
		RemainingRatio: 0,
		Reason:         "exhausted",
	}, quota.ErrQuotaExhausted
}

func (s *stubFlowQuotaBucketPolicyGuard) InspectBucketPolicy(_, _ string) (quota.BucketPolicy, bool) {
	s.inspectCalls.Add(1)
	return quota.BucketPolicy{
		Bucket:           "bucket-no-wait",
		Mode:             "command",
		WaitOnExhaustion: false,
	}, true
}

func (s *stubFlowQuotaBucketPolicyGuard) RecordUsage(_ string, _ int64, _ float64) {}
func (s *stubFlowQuotaBucketPolicyGuard) Record429(_ string)                       {}
func (s *stubFlowQuotaBucketPolicyGuard) Snapshot() []quota.Status                 { return nil }

func TestNewDaemonFlowQuotaFnHonorsPerBucketWaitOnExhaustion(t *testing.T) {
	var bundle config.Bundle
	bundle.Daemon.Quota.Mode = "command"
	bundle.Daemon.Quota.WaitOnExhaustion = true
	bundle.Daemon.Quota.WaitPollIntervalS = 10
	bundle.Daemon.Quota.MaxWaitS = 60
	bundle.Routing.Roles = map[config.RoleID]config.RoleBinding{
		config.RoleReviewer: {
			Engine: "eng-rev",
			Model:  "mod-rev",
		},
	}

	stub := &stubFlowQuotaBucketPolicyGuard{}
	fn := newDaemonFlowQuotaFn(bundle, stub)
	rem, err := fn(context.Background())
	if !errors.Is(err, quota.ErrQuotaExhausted) {
		t.Fatalf("newDaemonFlowQuotaFn err = %v, want quota.ErrQuotaExhausted", err)
	}
	if rem != 0 {
		t.Fatalf("newDaemonFlowQuotaFn remaining = %v, want 0", rem)
	}
	if got := stub.checks.Load(); got != 1 {
		t.Fatalf("CheckBeforeTurn calls = %d, want 1 (must not poll/wait when per-bucket WaitOnExhaustion=false)", got)
	}
	if got := stub.inspectCalls.Load(); got != 1 {
		t.Fatalf("InspectBucketPolicy calls = %d, want 1", got)
	}
	stub.mu.Lock()
	gotEng, gotMod := stub.lastEngine, stub.lastModel
	stub.mu.Unlock()
	if gotEng != "eng-rev" || gotMod != "mod-rev" {
		t.Fatalf("CheckBeforeTurn target = (%q, %q), want (%q, %q)", gotEng, gotMod, "eng-rev", "mod-rev")
	}
}

// TestDaemonFlowAgentRunnerSessionConfigDepthAndVisibility pins the Flow worker
// session config contract: depth 1 so nested acp_stdio subprocesses never deadlock
// behind full depth-0 slots, and IsFlowWorker visibility so ace_swarm_* is hidden
// from the MCP allowlist and invoke_subagent is denied by PreToolUse.
func TestDaemonFlowAgentRunnerSessionConfigDepthAndVisibility(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{DataDir: filepath.Join(tmp, "data")},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "e1", Model: "m1", BehaviorProfile: "p1"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{"e1": {Command: "true"}},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"p1": {ProfileID: "p1", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
		},
	}
	mcpSrv := mcp.NewServer(nil, nil, policy.NewBroker(&bundle.Daemon))
	if err := mcpSrv.RegisterTool(mcp.ToolSpec{
		Name: "ace_swarm_start",
		BuildDefinition: func(config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{Name: "ace_swarm_start", InputSchema: map[string]any{"type": "object"}}, true
		},
		Handler: func(context.Context, *mcp.Server, *mcp.SessionState, json.RawMessage) (string, bool) {
			return "", false
		},
	}); err != nil {
		t.Fatalf("RegisterTool ace_swarm_start: %v", err)
	}
	mgr := acp.NewWorkerManager(acp.WithToolVisibilityLister(mcpSrv.ListToolsForContext))
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	runner := newDaemonFlowAgentRunner(nil, nil, mgr, mcpSrv, bundle, "", "", "ace-lab")
	cfg := runner.buildSessionConfig(flow.AgentNodeRequest{SessionID: "flow-vis-1", WorktreePath: workDir})

	if cfg.SubprocessDepth != 1 {
		t.Fatalf("buildSessionConfig SubprocessDepth = %d, want 1", cfg.SubprocessDepth)
	}
	if cfg.Visibility == nil {
		t.Fatalf("buildSessionConfig Visibility = nil, want IsFlowWorker=true Interactive=false")
	}
	if !cfg.Visibility.IsFlowWorker || cfg.Visibility.Interactive {
		t.Fatalf("buildSessionConfig Visibility = (IsFlowWorker=%v Interactive=%v), want (true, false)",
			cfg.Visibility.IsFlowWorker, cfg.Visibility.Interactive)
	}
	if cfg.Visibility.Profile.ProfileID != "p1" {
		t.Fatalf("buildSessionConfig Visibility.Profile = %q, want p1", cfg.Visibility.Profile.ProfileID)
	}

	if err := mgr.RegisterSession(cfg); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	pol, ok := mgr.PreToolUsePolicyLookup(cfg.SessionID)
	if !ok {
		t.Fatalf("PreToolUsePolicyLookup(%s) = not found", cfg.SessionID)
	}
	if !pol.DenySubagent {
		t.Fatalf("PreToolUsePolicyLookup DenySubagent = false, want true")
	}
	if pol.AllowedToolNames["ace_swarm_start"] {
		t.Fatalf("AllowedToolNames unexpectedly contains ace_swarm_start: %v", pol.AllowedToolNames)
	}
	if !pol.AllowedToolNames["ace_read"] {
		t.Fatalf("AllowedToolNames missing ace_read: %v", pol.AllowedToolNames)
	}
	subReq := acp.PreToolUseRequest{
		ToolName:  "invoke_subagent",
		ToolInput: json.RawMessage(`{"TypeName":"research","Workspace":"inherit"}`),
	}
	if dec := acp.EvaluatePreToolUseRequestWithPolicy(subReq, pol); dec.Decision != "deny" {
		t.Fatalf("invoke_subagent decision = %+v, want deny", dec)
	}
}

// makeFeatureSlotReviewBundle builds the minimal bundle used by the
// resolveAdjudicatorQuotaTargetWithSettings regression cases: RoleReviewer is the static
// baseline, and the Routing.Models entry makes the FeatureSlotReview override resolvable.
func makeFeatureSlotReviewBundle(adjEngine, adjModel string) config.Bundle {
	return config.Bundle{
		Daemon: config.DaemonConfig{
			Learning: config.LearningConfig{
				AdjudicatorEngine: adjEngine,
				AdjudicatorModel:  adjModel,
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-rev": {},
				"eng-ov":  {},
				"eng-adj": {},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-rev": {ProfileID: "prof-rev", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
			"prof-ov":  {ProfileID: "prof-ov", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleReviewer: {Engine: "eng-rev", Model: "model-rev", BehaviorProfile: "prof-rev"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-ov", Model: "model-ov", BehaviorProfile: "prof-ov", DefaultEffort: "high"},
			},
		},
	}
}

func TestResolveAdjudicatorQuotaTargetWithSettings(t *testing.T) {
	overrideSettings := config.DefaultUserSettings()
	overrideSettings.FeatureModels = map[string]config.FeatureModelOverride{
		config.FeatureSlotReview: {
			Engine:          "eng-ov",
			Model:           "model-ov",
			BehaviorProfile: "prof-ov",
		},
	}
	untouchedSettings := config.DefaultUserSettings()

	// Precondition: the FeatureSlotReview override must actually resolve, otherwise every
	// assertion below would silently degrade into a baseline comparison.
	preconditionBundle := makeFeatureSlotReviewBundle("", "")
	eff, _, overridden, staleReason, ok := config.ResolveFeatureBinding(&preconditionBundle, overrideSettings, config.FeatureSlotReview)
	if !ok || !overridden || staleReason != "" {
		t.Fatalf("FeatureSlotReview override precondition = (ok=%v, overridden=%v, staleReason=%q), want (true, true, \"\")", ok, overridden, staleReason)
	}
	if eff.Engine != "eng-ov" || eff.Model != "model-ov" {
		t.Fatalf("FeatureSlotReview effective binding = (%q, %q), want (eng-ov, model-ov)", eff.Engine, eff.Model)
	}

	cases := []struct {
		name      string
		adjEngine string
		adjModel  string
		settings  config.UserSettings
		wantEng   string
		wantModel string
	}{
		{
			name:      "empty_adjudicator_uses_feature_slot_review_override",
			adjEngine: "", adjModel: "",
			settings: overrideSettings,
			wantEng:  "eng-ov", wantModel: "model-ov",
		},
		{
			name:      "empty_adjudicator_uses_role_reviewer_baseline_when_untouched",
			adjEngine: "", adjModel: "",
			settings: untouchedSettings,
			wantEng:  "eng-rev", wantModel: "model-rev",
		},
		{
			name:      "explicit_adjudicator_wins_over_feature_slot_review_override",
			adjEngine: "eng-adj", adjModel: "model-adj",
			settings: overrideSettings,
			wantEng:  "eng-adj", wantModel: "model-adj",
		},
		{
			name:      "model_only_fills_engine_from_feature_slot_review_override",
			adjEngine: "", adjModel: "model-adj-only",
			settings: overrideSettings,
			wantEng:  "eng-ov", wantModel: "model-adj-only",
		},
		{
			name:      "model_only_fills_engine_from_role_reviewer_baseline_when_untouched",
			adjEngine: "", adjModel: "model-adj-only",
			settings: untouchedSettings,
			wantEng:  "eng-rev", wantModel: "model-adj-only",
		},
		{
			name:      "engine_only_fills_model_from_feature_slot_review_override",
			adjEngine: "eng-adj", adjModel: "",
			settings: overrideSettings,
			wantEng:  "eng-adj", wantModel: "model-ov",
		},
		{
			name:      "engine_only_fills_model_from_role_reviewer_baseline_when_untouched",
			adjEngine: "eng-adj", adjModel: "",
			settings: untouchedSettings,
			wantEng:  "eng-adj", wantModel: "model-rev",
		},
	}
	for _, tc := range cases {
		bundle := makeFeatureSlotReviewBundle(tc.adjEngine, tc.adjModel)
		gotEng, gotMod := resolveAdjudicatorQuotaTargetWithSettings(&bundle, tc.settings)
		if gotEng != tc.wantEng || gotMod != tc.wantModel {
			t.Fatalf("resolveAdjudicatorQuotaTargetWithSettings(%s) = (%q, %q), want (%q, %q)", tc.name, gotEng, gotMod, tc.wantEng, tc.wantModel)
		}
	}
}

// readCapturedSessionNewStaticPrefix extracts the frozen StaticPrefix append delivered in the
// single captured ACP session/new _meta.<namespace>.systemPrompt.append payload.
func readCapturedSessionNewStaticPrefix(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var prefix string
	sessionNewCount := 0
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if ln == "" {
			continue
		}
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Meta map[string]struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(ln), &msg); err != nil {
			t.Fatalf("unmarshal captured RPC line %q: %v", ln, err)
		}
		if msg.Method != "session/new" {
			continue
		}
		sessionNewCount++
		ns, ok := msg.Params.Meta["antigravity"]
		if !ok {
			t.Fatalf("captured session/new missing antigravity _meta namespace: %s", ln)
		}
		prefix = ns.SystemPrompt.Append
	}
	if sessionNewCount != 1 {
		t.Fatalf("captured session/new count = %d, want 1", sessionNewCount)
	}
	return strings.TrimSpace(prefix)
}

func TestDaemonFlowSelectorFeatureSlotReviewOverride(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	revCapPath := filepath.Join(tmp, "rev-cap.jsonl")
	ovCapPath := filepath.Join(tmp, "ov-cap.jsonl")
	revMockBin := writeMockAdjudicatorACP(t, tmp, "mock-rev.sh", `{"chosen":"A","why":"mock selection"}`, revCapPath)
	ovMockBin := writeMockAdjudicatorACP(t, tmp, "mock-ov.sh", `{"chosen":"A","why":"mock selection"}`, ovCapPath)

	profRev := config.ModelBehaviorProfile{ProfileID: "prof-rev", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}}
	profRev.PromptOverlay.StaticPrefixAddendum = "Baseline reviewer addendum."
	profOv := config.ModelBehaviorProfile{ProfileID: "prof-ov", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}}
	profOv.PromptOverlay.StaticPrefixAddendum = "Override reviewer addendum."

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      filepath.Join(tmp, "data"),
			RuntimeDir:   filepath.Join(tmp, "run"),
			KnowledgeDir: filepath.Join(tmp, "knowledge"),
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-rev": {Command: revMockBin, UnlimitedQuota: true},
				"eng-ov":  {Command: ovMockBin, UnlimitedQuota: true},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-rev": profRev,
			"prof-ov":  profOv,
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleReviewer: {
					Engine:          "eng-rev",
					Model:           "model-rev",
					BehaviorProfile: "prof-rev",
					DefaultEffort:   "low",
				},
			},
			Models: []config.ModelCatalogEntry{
				{
					Engine:          "eng-ov",
					Model:           "model-ov",
					BehaviorProfile: "prof-ov",
					DefaultEffort:   "low",
					Efforts:         []string{"low", "medium", "high", "xhigh"},
				},
			},
		},
	}

	settings := config.DefaultUserSettings()
	settings.FeatureModels = map[string]config.FeatureModelOverride{
		config.FeatureSlotReview: {
			Engine:          "eng-ov",
			Model:           "model-ov",
			BehaviorProfile: "prof-ov",
			Effort:          "xhigh",
		},
	}
	eff, _, overridden, staleReason, ok := config.ResolveFeatureBinding(&bundle, settings, config.FeatureSlotReview)
	if !ok || !overridden || staleReason != "" {
		t.Fatalf("FeatureSlotReview override precondition = (ok=%v, overridden=%v, staleReason=%q), want (true, true, \"\")", ok, overridden, staleReason)
	}
	if eff.Engine != "eng-ov" || eff.Model != "model-ov" || eff.DefaultEffort != "xhigh" {
		t.Fatalf("FeatureSlotReview effective binding = (%q, %q, %q), want (eng-ov, model-ov, xhigh)", eff.Engine, eff.Model, eff.DefaultEffort)
	}

	mgr := acp.NewWorkerManager()
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	sel := &daemonFlowSelector{
		bundle:    bundle,
		mgr:       mgr,
		configDir: filepath.Join(tmp, "config"),
		aceBin:    "ace-lab",
	}
	sel.SetSettingsProvider(func() config.UserSettings { return settings })

	res, err := sel.Select(ctx, gate.SelectionRequest{
		TaskKey: "flow-selector-feature-slot-review",
		Prompt:  "pick the strongest candidate",
		Candidates: []gate.SelectionCandidate{
			{ID: "cand-a", DiffSummary: "1 file changed", GateSummary: "all green"},
			{ID: "cand-b", DiffSummary: "2 files changed", GateSummary: "all green"},
		},
	})
	if err != nil {
		t.Fatalf("daemonFlowSelector.Select: %v", err)
	}
	if res.ZeroToken {
		t.Fatalf("daemonFlowSelector.Select ZeroToken = true, want false for 2 candidates")
	}
	if res.ChosenLabel != "A" {
		t.Fatalf("daemonFlowSelector.Select ChosenLabel = %q, want A", res.ChosenLabel)
	}
	if res.ChosenID != res.LabelMap["A"] {
		t.Fatalf("daemonFlowSelector.Select ChosenID = %q, want label A mapping %q", res.ChosenID, res.LabelMap["A"])
	}
	if res.Why != "mock selection" {
		t.Fatalf("daemonFlowSelector.Select Why = %q, want %q", res.Why, "mock selection")
	}
	var gotLabeledIDs []string
	for _, id := range res.LabelMap {
		gotLabeledIDs = append(gotLabeledIDs, id)
	}
	slices.Sort(gotLabeledIDs)
	if !slices.Equal(gotLabeledIDs, []string{"cand-a", "cand-b"}) {
		t.Fatalf("daemonFlowSelector.Select LabelMap IDs = %v, want [cand-a cand-b]", gotLabeledIDs)
	}
	if got := mgr.SessionNewCount(); got != 1 {
		t.Fatalf("daemonFlowSelector.Select session/new count = %d, want 1", got)
	}

	// The baseline RoleReviewer engine must never be invoked once FeatureSlotReview overrides it (S9).
	if _, statErr := os.Stat(revCapPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected baseline reviewer engine capture %s to not exist, statErr=%v", revCapPath, statErr)
	}
	gotModels, gotEfforts, gotPrompts := readCapturedAdjudicatorRPCs(t, ovCapPath)
	if !slices.Equal(gotModels, []string{"model-ov"}) {
		t.Fatalf("selector set_model calls = %v, want [model-ov]", gotModels)
	}
	if !slices.Equal(gotEfforts, []string{"xhigh"}) {
		t.Fatalf("selector thought_level calls = %v, want [xhigh]", gotEfforts)
	}
	if gotPrompts != 1 {
		t.Fatalf("selector prompt calls = %d, want 1", gotPrompts)
	}
	if gotPrefix := readCapturedSessionNewStaticPrefix(t, ovCapPath); gotPrefix != "Override reviewer addendum." {
		t.Fatalf("selector session/new StaticPrefix append = %q, want %q", gotPrefix, "Override reviewer addendum.")
	}
}

func TestRunDaemonFlowSweepsPurgesExpiredArchivedSessionsAndCtlGCPrunesStorage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	runtimeDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")
	extraCacheDir := filepath.Join(tmp, "extra-cache")
	for _, d := range []string{
		homeDir, cfgDir, dataDir, runtimeDir, repoDir, extraCacheDir,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"), filepath.Join(dataDir, "worktrees"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(repoDir, "add", "README.md")
	runGit(repoDir, "commit", "-m", "init")

	nowUnix := int64(1750000000)
	clk := config.NewFakeClock(time.Unix(nowUnix, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p1', 'P1', 'app', 'Proj 1', ?, 'aqua', ?);`, repoDir, nowUnix); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	// Create managed worktrees for expired archived session, fresh archived session, and an orphan worktree.
	archExpWT := filepath.Join(dataDir, "worktrees", "p1", "sess-arch-exp")
	archFreshWT := filepath.Join(dataDir, "worktrees", "p1", "sess-arch-fresh")
	orphanWT := filepath.Join(dataDir, "worktrees", "p1", "orphan-wt")
	runGit(repoDir, "worktree", "add", "-b", "ace/sess-arch-exp", archExpWT, "HEAD")
	runGit(repoDir, "worktree", "add", "-b", "ace/sess-arch-fresh", archFreshWT, "HEAD")
	runGit(repoDir, "worktree", "add", "-b", "ace/orphan-wt", orphanWT, "HEAD")

	p1ID := "p1"
	expBr := "ace/sess-arch-exp"
	freshBr := "ace/sess-arch-fresh"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: "sess-arch-exp", Title: "Archived Expired", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: archExpWT, GitBranch: &expBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "archived", UpdatedAt: nowUnix - 48*3600,
	}); err != nil {
		t.Fatalf("insert sess-arch-exp: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: "sess-arch-fresh", Title: "Archived Fresh", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: archFreshWT, GitBranch: &freshBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "archived", UpdatedAt: nowUnix - 6*3600,
	}); err != nil {
		t.Fatalf("insert sess-arch-fresh: %v", err)
	}
	// Idle session old enough to be auto-archived (24h) — must be archived, NOT immediately purged in the same sweep.
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID: "sess-idle-to-archive", Title: "Idle To Archive", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: repoDir,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "idle", UpdatedAt: nowUnix - 48*3600,
	}); err != nil {
		t.Fatalf("insert sess-idle-to-archive: %v", err)
	}

	sink := &daemonTestResolveSink{}
	outbox, err := notify.NewOutboxWorker(store, []notify.NotificationSink{sink}, notify.WithClock(clk))
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	flowEngine, err := flow.NewFlowEngine(store, flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")), flow.WithClock(clk), flow.WithOutbox(outbox))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}

	us := config.DefaultUserSettings()
	us.SessionAutoArchiveHours = 24
	us.ArchivedSessionRetentionHours = 24
	us.CacheRetentionHours = 12
	var stderrBuf bytes.Buffer
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, us, dataDir, runtimeDir, nowUnix, &stderrBuf)
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected sweep stderr: %s", stderrBuf.String())
	}

	// Expired archived session purged, worktree and branch deleted.
	var cnt int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = 'sess-arch-exp';`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("sess-arch-exp count=%d err=%v, want 0", cnt, err)
	}
	if _, serr := os.Stat(archExpWT); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected archExpWT removed, err=%v", serr)
	}
	if branches := runGit(repoDir, "branch", "--list", "ace/sess-arch-exp"); branches != "" {
		t.Fatalf("expected branch ace/sess-arch-exp deleted, got %q", branches)
	}
	// Fresh archived session survived; idle session was archived (not purged in same cycle).
	var freshState, idleState string
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = 'sess-arch-fresh';`).Scan(&freshState); err != nil || freshState != "archived" {
		t.Fatalf("sess-arch-fresh state=%q err=%v, want archived", freshState, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state FROM sessions WHERE id = 'sess-idle-to-archive';`).Scan(&idleState); err != nil || idleState != "archived" {
		t.Fatalf("sess-idle-to-archive state=%q err=%v, want archived", idleState, err)
	}

	// Offline ctlGC honors persisted CacheRetentionHours (12h), cache_prune_dirs, and prunes expired orphan worktrees.
	if err := store.SaveUserSettings(ctx, us, nowUnix); err != nil {
		t.Fatalf("SaveUserSettings: %v", err)
	}
	oldFileTime := time.Now().Add(-24 * time.Hour) // > 12h custom cache retention, < 7d default
	oldCacheFile := filepath.Join(extraCacheDir, "old.cache")
	if err := os.WriteFile(oldCacheFile, []byte("old-cache-data"), 0o600); err != nil {
		t.Fatalf("write oldCacheFile: %v", err)
	}
	if err := os.Chtimes(oldCacheFile, oldFileTime, oldFileTime); err != nil {
		t.Fatalf("chtimes oldCacheFile: %v", err)
	}
	// Backdate every entry in orphanWT so newest mtime is > 12h old.
	if err := filepath.Walk(orphanWT, func(p string, _ os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		return os.Chtimes(p, oldFileTime, oldFileTime)
	}); err != nil {
		t.Fatalf("backdate orphanWT: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf(
		"data_dir = %q\nruntime_dir = %q\ncache_prune_dirs = [%q]\n", dataDir, runtimeDir, extraCacheDir,
	)), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	t.Setenv("GOCACHE", "off")
	var gcOut bytes.Buffer
	if err := ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &gcOut); err != nil {
		t.Fatalf("offline ctlGC: %v", err)
	}
	var rep struct {
		CachePrunedFiles int   `json:"cache_pruned_files"`
		CachePrunedBytes int64 `json:"cache_pruned_bytes"`
		OrphanDirsPruned int   `json:"orphan_dirs_pruned"`
	}
	if err := json.Unmarshal(gcOut.Bytes(), &rep); err != nil {
		t.Fatalf("decode ctlGC output: %v (raw=%s)", err, gcOut.String())
	}
	if rep.CachePrunedFiles != 1 || rep.CachePrunedBytes != int64(len("old-cache-data")) || rep.OrphanDirsPruned < 1 {
		t.Fatalf("ctlGC report = %+v, want cache_pruned_files=1 orphan_dirs_pruned>=1", rep)
	}
	if _, serr := os.Stat(oldCacheFile); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected oldCacheFile pruned, err=%v", serr)
	}
	if _, serr := os.Stat(orphanWT); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected orphanWT pruned, err=%v", serr)
	}
	if _, serr := os.Stat(archFreshWT); serr != nil {
		t.Fatalf("expected live archFreshWT preserved, err=%v", serr)
	}
	if _, serr := os.Stat(filepath.Join(repoDir, "README.md")); serr != nil {
		t.Fatalf("expected main repoDir preserved, err=%v", serr)
	}
}

func TestFlowAgentAndAdjudicatorFallbackAndNoFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(tmp, "test.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Fatalf("store.Close: %v", cerr)
		}
	}()
	broker := policy.NewBroker(&config.DaemonConfig{})
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	mgr := acp.NewWorkerManager(acp.WithStore(store), acp.WithBlobStore(blobStore))
	defer mgr.Shutdown(ctx)

	bundle := config.Bundle{
		Engines: config.EnginesConfig{Engines: map[string]config.EngineSpec{
			"eng-a": {Kind: "acp_stdio", Command: "acp-a", QuotaBucket: "b-a"},
			"eng-b": {Kind: "acp_stdio", Command: "acp-b", QuotaBucket: "b-b"},
			"eng-c": {Kind: "acp_stdio", Command: "acp-c", QuotaBucket: "b-c"},
		}},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "eng-a", Model: "m-impl", BehaviorProfile: "rw", DefaultEffort: "medium"},
				config.RoleArchitect:   {Engine: "eng-c", Model: "m-arch", BehaviorProfile: "rw", DefaultEffort: "high"},
				config.RoleReviewer:    {Engine: "eng-a", Model: "m-rev", BehaviorProfile: "ro", DefaultEffort: "high"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-a", Model: "m-impl", BehaviorProfile: "rw", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
				{Engine: "eng-b", Model: "m-fb1", BehaviorProfile: "rw", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "low"},
				{Engine: "eng-c", Model: "m-fb2", BehaviorProfile: "rw", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
				{Engine: "eng-c", Model: "m-arch", BehaviorProfile: "rw", Efforts: []string{"medium", "high"}, DefaultEffort: "high"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"rw": {ProfileID: "rw", EditStrategy: config.EditStrategyConfig{Mode: "fuzzy_4stage"}},
			"ro": {ProfileID: "ro", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
	}

	qg := &recordingQuotaGuard{
		results: map[string]quota.Status{
			"eng-a|m-impl": {Allowed: false, Bucket: "b-a"},
			"eng-b|m-fb1":  {Allowed: true, Bucket: "b-b"},
			"eng-c|m-fb2":  {Allowed: true, Bucket: "b-c"},
			"eng-a|m-rev":  {Allowed: false, Bucket: "b-a"},
		},
	}
	runner := newDaemonFlowAgentRunner(store, nil, mgr, mcpSrv, bundle, "", filepath.Join(tmp, "ipc.sock"), "ace-lab")
	runner.SetQuotaGuard(qg)

	// 1. NoFallback=true on flow_agent suppresses both strike-2 architect fallback and quota-bucket fallback.
	noFBSettings := config.DefaultUserSettings()
	noFBSettings.FeatureModels[config.FeatureSlotFlowAgent] = config.FeatureModelOverride{NoFallback: true}
	runner.SetSettingsProvider(func() config.UserSettings { return config.CloneUserSettings(noFBSettings) })
	snapNoFB, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{NodeID: "n-nofb", Strikes: 2})
	if err != nil {
		t.Fatalf("resolveNodeBindingSnapshot(NoFallback): %v", err)
	}
	if snapNoFB.binding.Engine != "eng-a" || snapNoFB.binding.Model != "m-impl" || !snapNoFB.noFallback || len(snapNoFB.fallbacks) != 0 {
		t.Fatalf("NoFallback flow snapshot = %+v, want primary eng-a/m-impl with noFallback=true and 0 fallbacks", snapNoFB)
	}

	// 2. Explicit slot fallbacks promote fb1 on strike-2 and keep fb2 as remaining runtime fallback.
	fbSettings := config.DefaultUserSettings()
	fbSettings.FeatureModels[config.FeatureSlotFlowAgent] = config.FeatureModelOverride{
		Fallbacks: []config.FallbackTarget{
			{Engine: "eng-b", Model: "m-fb1", Effort: "low"},
			{Engine: "eng-c", Model: "m-fb2", Effort: "high"},
		},
	}
	runner.SetSettingsProvider(func() config.UserSettings { return config.CloneUserSettings(fbSettings) })
	snapFB, err := runner.resolveNodeBindingSnapshot(ctx, flow.AgentNodeRequest{NodeID: "n-fb", Strikes: 2})
	if err != nil {
		t.Fatalf("resolveNodeBindingSnapshot(Fallbacks): %v", err)
	}
	if snapFB.binding.Engine != "eng-b" || snapFB.binding.Model != "m-fb1" || snapFB.effort != "low" || len(snapFB.fallbacks) != 1 || snapFB.fallbacks[0].ModelID != "m-fb2" {
		t.Fatalf("Fallbacks strike-2 snapshot = %+v, want eng-b/m-fb1@low with remaining fallback m-fb2", snapFB)
	}

	// 3. isAdjudicatorQuotaHealthyWithSettings honors FeatureSlotAdjudicator NoFallback and healthy Fallbacks.
	adjNoFB := config.DefaultUserSettings()
	adjNoFB.FeatureModels[config.FeatureSlotAdjudicator] = config.FeatureModelOverride{NoFallback: true}
	if got := isAdjudicatorQuotaHealthyWithSettings(ctx, &bundle, qg, adjNoFB); got {
		t.Fatal("isAdjudicatorQuotaHealthyWithSettings(NoFallback with blocked primary) = true, want false")
	}
	adjWithFB := config.DefaultUserSettings()
	adjWithFB.FeatureModels[config.FeatureSlotAdjudicator] = config.FeatureModelOverride{
		Fallbacks: []config.FallbackTarget{{Engine: "eng-b", Model: "m-fb1", Effort: "low"}},
	}
	if got := isAdjudicatorQuotaHealthyWithSettings(ctx, &bundle, qg, adjWithFB); !got {
		t.Fatal("isAdjudicatorQuotaHealthyWithSettings(blocked primary + healthy fallback) = false, want true")
	}
}

// TestSweepExpiredArchivedSessionsSkipsLiveReferencedWorktreeAndKeepsUserBranch pins the Wave 6
// archived-session purge guards: a managed worktree still referenced by a surviving session must
// never be deleted underneath it, and automatic `git branch -D` is restricted to ephemeral
// ace/-prefixed branches whose worktree actually existed on disk.
func TestSweepExpiredArchivedSessionsSkipsLiveReferencedWorktreeAndKeepsUserBranch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runtimeDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")
	for _, d := range []string{
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"),
		filepath.Join(dataDir, "worktrees"),
		runtimeDir,
		repoDir,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(repoDir, "add", "README.md")
	runGit(repoDir, "commit", "-m", "init")

	nowUnix := int64(1750000000)
	clk := config.NewFakeClock(time.Unix(nowUnix, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p1', 'P1', 'app', 'Proj 1', ?, 'aqua', ?);`, repoDir, nowUnix); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	sharedWT := filepath.Join(dataDir, "worktrees", "p1", "shared-wt")
	ephWT := filepath.Join(dataDir, "worktrees", "p1", "ephemeral-wt")
	featWT := filepath.Join(dataDir, "worktrees", "p1", "feat-wt")
	ghostWT := filepath.Join(dataDir, "worktrees", "p1", "ghost-wt")
	runGit(repoDir, "worktree", "add", "-b", "ace/shared", sharedWT, "HEAD")
	runGit(repoDir, "worktree", "add", "-b", "ace/ephemeral", ephWT, "HEAD")
	runGit(repoDir, "worktree", "add", "-b", "feat/keep-me", featWT, "HEAD")
	runGit(repoDir, "worktree", "add", "-b", "ace/ghost", ghostWT, "HEAD")
	if err := os.WriteFile(filepath.Join(sharedWT, "shared.txt"), []byte("still-in-use\n"), 0o600); err != nil {
		t.Fatalf("write shared worktree marker: %v", err)
	}

	retentionSec := int64(24 * 3600)
	expiredAt := nowUnix - retentionSec - 3600
	p1ID := "p1"
	sharedBr := "ace/shared"
	ephBr := "ace/ephemeral"
	featBr := "feat/keep-me"
	insertSession := func(rec db.SessionRecord) {
		t.Helper()
		if ierr := store.InsertSession(ctx, rec); ierr != nil {
			t.Fatalf("InsertSession %s: %v", rec.ID, ierr)
		}
	}
	// Expired archived session whose managed worktree is shared with a surviving live session.
	insertSession(db.SessionRecord{
		ID: "sess-shared-exp", Title: "Shared Expired", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: sharedWT, GitBranch: &sharedBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "archived", UpdatedAt: expiredAt,
	})
	// Surviving live session that still references the very same managed worktree.
	insertSession(db.SessionRecord{
		ID: "sess-shared-live", Title: "Shared Live", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: sharedWT, GitBranch: &sharedBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "idle", UpdatedAt: nowUnix,
	})
	// Unreferenced ephemeral ace/ worktree: directory and branch must both go away.
	insertSession(db.SessionRecord{
		ID: "sess-eph-exp", Title: "Ephemeral Expired", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: ephWT, GitBranch: &ephBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "archived", UpdatedAt: expiredAt,
	})
	// User-owned branch: the managed worktree is removed but the branch must survive.
	insertSession(db.SessionRecord{
		ID: "sess-feat-exp", Title: "User Branch Expired", Source: "web",
		PrimaryProjectID: &p1ID, WorktreePath: featWT, GitBranch: &featBr,
		EngineID: "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "archived", UpdatedAt: expiredAt,
	})

	purged, err := sweepExpiredArchivedSessions(ctx, store, nil, dataDir, runtimeDir, nowUnix, retentionSec)
	if err != nil {
		t.Fatalf("sweepExpiredArchivedSessions: %v", err)
	}
	if purged != 3 {
		t.Fatalf("purged = %d, want 3", purged)
	}

	// 1. The worktree referenced by a live session survives on disk together with its branch.
	if b, rerr := os.ReadFile(filepath.Join(sharedWT, "shared.txt")); rerr != nil || string(b) != "still-in-use\n" {
		t.Fatalf("expected live-referenced worktree %s preserved, content=%q err=%v", sharedWT, string(b), rerr)
	}
	if branches := runGit(repoDir, "branch", "--list", "ace/shared"); !strings.Contains(branches, "ace/shared") {
		t.Fatalf("expected branch ace/shared preserved, got %q", branches)
	}
	var liveCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = 'sess-shared-live';`).Scan(&liveCount); err != nil || liveCount != 1 {
		t.Fatalf("sess-shared-live count=%d err=%v, want 1", liveCount, err)
	}

	// 2. The unreferenced ephemeral ace/ worktree is removed and its ace/ branch deleted.
	if _, serr := os.Stat(ephWT); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected ephemeral worktree %s removed, err=%v", ephWT, serr)
	}
	if branches := runGit(repoDir, "branch", "--list", "ace/ephemeral"); branches != "" {
		t.Fatalf("expected branch ace/ephemeral deleted, got %q", branches)
	}

	// 3. A non-ace/ user branch is never auto-deleted even though its worktree is removed.
	if _, serr := os.Stat(featWT); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected user-branch worktree %s removed, err=%v", featWT, serr)
	}
	if branches := runGit(repoDir, "branch", "--list", "feat/keep-me"); !strings.Contains(branches, "feat/keep-me") {
		t.Fatalf("expected user branch feat/keep-me preserved, got %q", branches)
	}

	// 4. Direct call with an already-missing worktree must not delete even an ace/ branch,
	//    because branch deletion requires the worktree to have existed on disk.
	if rerr := os.RemoveAll(ghostWT); rerr != nil {
		t.Fatalf("remove ghost worktree dir: %v", rerr)
	}
	absWorktreesRoot := filepath.Clean(filepath.Join(dataDir, "worktrees"))
	if werr := removeManagedSessionWorktree(ctx, absWorktreesRoot, repoDir, ghostWT, "ace/ghost"); werr != nil {
		t.Fatalf("removeManagedSessionWorktree(ghost): %v", werr)
	}
	if branches := runGit(repoDir, "branch", "--list", "ace/ghost"); !strings.Contains(branches, "ace/ghost") {
		t.Fatalf("expected branch ace/ghost preserved when worktree was already missing, got %q", branches)
	}
}

// TestAdjudicatorQuotaHealthyInheritsReviewFallbackUnlessNoFallback pins the Wave 6 fix that the
// adjudicator quota probe (which gates sleep-time consolidation) keeps the inherited
// FeatureSlotReview fallbacks in its probe set while FeatureSlotAdjudicator stays untouched, so an
// exhausted primary review model does not block consolidation while a review fallback is healthy.
func TestAdjudicatorQuotaHealthyInheritsReviewFallbackUnlessNoFallback(t *testing.T) {
	ctx := context.Background()
	bundle := config.Bundle{
		Engines: config.EnginesConfig{Engines: map[string]config.EngineSpec{
			"eng-rev": {Kind: "acp_stdio", Command: "acp-rev", QuotaBucket: "b-rev"},
			"eng-fb":  {Kind: "acp_stdio", Command: "acp-fb", QuotaBucket: "b-fb"},
		}},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleReviewer: {Engine: "eng-rev", Model: "m-rev", BehaviorProfile: "ro", DefaultEffort: "high"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-rev", Model: "m-rev", BehaviorProfile: "ro", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
				{Engine: "eng-fb", Model: "m-fb", BehaviorProfile: "ro", Efforts: []string{"low", "high"}, DefaultEffort: "low"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"ro": {ProfileID: "ro", EditStrategy: config.EditStrategyConfig{Mode: "read_only"}},
		},
	}
	qg := &recordingQuotaGuard{
		results: map[string]quota.Status{
			"eng-rev|m-rev": {Allowed: false, Bucket: "b-rev"},
			"eng-fb|m-fb":   {Allowed: true, Bucket: "b-fb"},
		},
	}

	// Precondition: the review fallback must resolve as valid and the adjudicator slot must stay
	// untouched, otherwise the assertions below would pass trivially.
	fbSettings := config.DefaultUserSettings()
	fbSettings.FeatureModels[config.FeatureSlotReview] = config.FeatureModelOverride{
		Fallbacks: []config.FallbackTarget{{Engine: "eng-fb", Model: "m-fb", Effort: "low"}},
	}
	reviewRes, rok := config.ResolveFeatureSlot(&bundle, fbSettings, config.FeatureSlotReview)
	if !rok || reviewRes.NoFallback || len(reviewRes.ValidFallbacks()) != 1 || reviewRes.ValidFallbacks()[0].Model != "m-fb" {
		t.Fatalf("FeatureSlotReview fallback precondition = (ok=%v, noFallback=%v, validFallbacks=%v), want exactly one valid m-fb fallback", rok, reviewRes.NoFallback, reviewRes.ValidFallbacks())
	}
	if adjRes, aok := config.ResolveFeatureSlot(&bundle, fbSettings, config.FeatureSlotAdjudicator); !aok || adjRes.Overridden {
		t.Fatalf("FeatureSlotAdjudicator precondition = (ok=%v, overridden=%v), want untouched (ok=true, overridden=false)", aok, adjRes.Overridden)
	}

	// 1. Untouched adjudicator slot + quota-exhausted primary review model + healthy inherited
	//    review fallback must report healthy.
	if got := isAdjudicatorQuotaHealthyWithSettings(ctx, &bundle, qg, fbSettings); !got {
		t.Fatal("isAdjudicatorQuotaHealthyWithSettings(untouched adjudicator, blocked primary, healthy inherited review fallback) = false, want true")
	}
	probedPrimary := false
	probedFallback := false
	for _, call := range qg.takeCalls() {
		if call.engineID == "eng-rev" && call.modelID == "m-rev" {
			probedPrimary = true
		}
		if call.engineID == "eng-fb" && call.modelID == "m-fb" {
			probedFallback = true
		}
	}
	if !probedPrimary || !probedFallback {
		t.Fatalf("quota probe calls = primary:%v fallback:%v, want both the blocked primary and the inherited review fallback probed", probedPrimary, probedFallback)
	}

	// 2. FeatureSlotReview NoFallback suppresses the inherited fallback probe, so the blocked
	//    primary alone decides and the adjudicator is reported unhealthy.
	noFBSettings := config.DefaultUserSettings()
	noFBSettings.FeatureModels[config.FeatureSlotReview] = config.FeatureModelOverride{NoFallback: true}
	if got := isAdjudicatorQuotaHealthyWithSettings(ctx, &bundle, qg, noFBSettings); got {
		t.Fatal("isAdjudicatorQuotaHealthyWithSettings(FeatureSlotReview NoFallback with blocked primary) = true, want false")
	}
	for _, call := range qg.takeCalls() {
		if call.engineID == "eng-fb" || call.modelID == "m-fb" {
			t.Fatalf("FeatureSlotReview NoFallback must not probe the fallback target, got call %+v", call)
		}
	}
}

// TestOfflineCtlGCSkipsProtectedCachePruneSubtrees pins the Wave 6 offline GC guard: a
// cache_prune_dirs entry targeting a protected daemon state subtree of the effective --data-dir
// (evaluated against the runtime data dir, not the config file's own data_dir) must be skipped so
// aged files inside it are never pruned.
func TestOfflineCtlGCSkipsProtectedCachePruneSubtrees(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	decoyDataDir := filepath.Join(tmp, "decoy-data")
	runtimeDir := filepath.Join(tmp, "run")
	scratchSub := filepath.Join(dataDir, "scratch", "sub")
	credSub := filepath.Join(dataDir, "credentials", "sub")
	for _, d := range []string{
		homeDir, cfgDir, decoyDataDir, runtimeDir,
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "scratch"),
		filepath.Join(dataDir, "worktrees"),
		scratchSub,
		credSub,
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("GOCACHE", "off")

	aged := time.Now().Add(-30 * 24 * time.Hour)
	agedFiles := []string{
		filepath.Join(scratchSub, "aged-scratch.tmp"),
		filepath.Join(credSub, "aged-credential.tmp"),
	}
	for _, f := range agedFiles {
		if err := os.WriteFile(f, []byte("protected-aged-data"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
		if err := os.Chtimes(f, aged, aged); err != nil {
			t.Fatalf("chtimes %s: %v", f, err)
		}
	}
	// Backdate the protected subtree dirs too so orphan-subdir pruning would consider them expired.
	for _, d := range []string{scratchSub, credSub} {
		if err := os.Chtimes(d, aged, aged); err != nil {
			t.Fatalf("chtimes %s: %v", d, err)
		}
	}
	// The config file's data_dir is a decoy so config validation accepts these cache_prune_dirs;
	// the effective protection check must still use the --data-dir actually being GC'd.
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf(
		"data_dir = %q\nruntime_dir = %q\ncache_prune_dirs = [%q, %q]\n",
		decoyDataDir, runtimeDir, scratchSub, credSub,
	)), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	// A live session named "sub" keeps <data_dir>/scratch/sub out of orphan scratch pruning, so the
	// assertions below isolate the cache_prune_dirs protection check.
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	seed, err := db.Open(ctx, coreDBPath(dataDir), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := seed.InsertSession(ctx, db.SessionRecord{
		ID: "sub", Title: "Live Scratch Owner", Source: "web",
		WorktreePath: scratchSub,
		EngineID:     "eng", ModelID: "mod", BehaviorProfileID: "prof",
		AttentionState: "idle", UpdatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession sub: %v", err)
	}
	if cerr := seed.Close(); cerr != nil {
		t.Fatalf("close seed store: %v", cerr)
	}

	var gcOut bytes.Buffer
	if err := ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &gcOut); err != nil {
		t.Fatalf("offline ctlGC: %v", err)
	}
	var rep struct {
		CachePrunedFiles int   `json:"cache_pruned_files"`
		CachePrunedBytes int64 `json:"cache_pruned_bytes"`
	}
	if err := json.Unmarshal(gcOut.Bytes(), &rep); err != nil {
		t.Fatalf("decode ctlGC output: %v (raw=%s)", err, gcOut.String())
	}
	if rep.CachePrunedFiles != 0 || rep.CachePrunedBytes != 0 {
		t.Fatalf("ctlGC report = %+v, want 0 cache_pruned_files and 0 cache_pruned_bytes for protected subtrees", rep)
	}
	for _, f := range agedFiles {
		if b, rerr := os.ReadFile(f); rerr != nil || string(b) != "protected-aged-data" {
			t.Fatalf("expected aged protected file %s untouched, content=%q err=%v", f, string(b), rerr)
		}
	}
}

// TestDaemonFlowAgentRunnerClearsACPSessionRefOnBindingChange is the S1-S9 regression guard for
// cross-engine acp_session_ref invalidation in daemonFlowAgentRunner.RunAgentNode.
//
// The flow session upsert (INSERT ... ON CONFLICT(id) DO UPDATE) must preserve a persisted
// acp_session_ref / frozen_prefix_sha256 while the (engine_id, model_id, worktree_path) binding is
// unchanged, and must clear both to NULL whenever any one of those columns changes, so a foreign
// engine's provider session reference is never hydrated (and session/load is never attempted)
// against the new engine, model, or worktree.
func TestDaemonFlowAgentRunnerClearsACPSessionRefOnBindingChange(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	fakeBin := buildFakeACPBinary(t, tmp)

	homeDir := filepath.Join(tmp, "home")
	cfgHome := filepath.Join(tmp, "xdg-config")
	dataHome := filepath.Join(tmp, "xdg-data")
	runDir := makeShortRunDir(t)
	dataDir := filepath.Join(dataHome, "ace-lab")
	workDir := filepath.Join(tmp, "work")
	workDirAlt := filepath.Join(tmp, "work-alt")
	for _, d := range []string{
		homeDir, cfgHome, dataDir, workDir, workDirAlt,
		filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"), filepath.Join(dataDir, "knowledge"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   runDir,
			KnowledgeDir: filepath.Join(dataDir, "knowledge"),
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "eng-a", Model: "model-a", DefaultEffort: "medium", BehaviorProfile: "prof-impl"},
				config.RoleArchitect:   {Engine: "eng-b", Model: "model-b", DefaultEffort: "xhigh", BehaviorProfile: "prof-arch"},
			},
			Models: []config.ModelCatalogEntry{
				{Engine: "eng-a", Model: "model-a", BehaviorProfile: "prof-impl", DefaultEffort: "medium"},
				{Engine: "eng-a", Model: "model-a2", BehaviorProfile: "prof-impl", DefaultEffort: "medium"},
				{Engine: "eng-b", Model: "model-b", BehaviorProfile: "prof-arch", DefaultEffort: "xhigh"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-a": {Command: fakeBin, UnlimitedQuota: true},
				"eng-b": {Command: fakeBin, UnlimitedQuota: true},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"prof-impl": {ProfileID: "prof-impl", EditStrategy: config.EditStrategyConfig{Mode: "search_replace"}},
			"prof-arch": {ProfileID: "prof-arch", EditStrategy: config.EditStrategyConfig{Mode: "unified_diff"}},
		},
	}

	mcpSrv := mcp.NewServer(store, blobStore, policy.NewBroker(&bundle.Daemon))
	mgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
	)
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	runner := newDaemonFlowAgentRunner(store, nil, mgr, mcpSrv, bundle, "", filepath.Join(runDir, "ipc.sock"), "ace-lab")

	const (
		flowRunID  = "run-ref"
		flowNodeID = "n1-repair"
		sid        = "flow:run-ref:n1-repair"
		seedRef    = "seed-provider-ref-a"
		seedPrefix = "seed-frozen-prefix-sha-a"
	)

	// Observe the persisted session columns at the exact moment inner.RunAgentNode starts, i.e.
	// right after the flow session upsert and before any ACP register/turn work happens.
	type innerStartBinding struct {
		engineID string
		modelID  string
		ref      sql.NullString
		prefix   sql.NullString
	}
	var (
		obsMu    sync.Mutex
		observed []innerStartBinding
	)
	baseBuild := runner.inner.Build
	if baseBuild == nil {
		t.Fatal("daemonFlowAgentRunner.inner.Build is nil")
	}
	runner.inner.Build = func(req flow.AgentNodeRequest) acp.SessionConfig {
		var obs innerStartBinding
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(engine_id, ''), COALESCE(model_id, ''), acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, req.SessionID,
		).Scan(&obs.engineID, &obs.modelID, &obs.ref, &obs.prefix); qerr != nil {
			t.Errorf("observe sessions[%s] at inner.RunAgentNode start: %v", req.SessionID, qerr)
		}
		obsMu.Lock()
		observed = append(observed, obs)
		obsMu.Unlock()
		return baseBuild(req)
	}
	lastInnerStart := func(t *testing.T) innerStartBinding {
		t.Helper()
		obsMu.Lock()
		defer obsMu.Unlock()
		if len(observed) == 0 {
			t.Fatal("inner.RunAgentNode was never reached")
		}
		return observed[len(observed)-1]
	}
	seedPersistedRefs := func(t *testing.T) {
		t.Helper()
		res, eerr := store.Writer().ExecContext(ctx,
			`UPDATE sessions SET acp_session_ref = ?, frozen_prefix_sha256 = ? WHERE id = ?;`, seedRef, seedPrefix, sid,
		)
		if eerr != nil {
			t.Fatalf("seed acp_session_ref/frozen_prefix_sha256 on %s: %v", sid, eerr)
		}
		if n, aerr := res.RowsAffected(); aerr != nil || n != 1 {
			t.Fatalf("seed acp_session_ref rows affected = %d (err=%v), want 1", n, aerr)
		}
	}
	runNode := func(t *testing.T, req flow.AgentNodeRequest) {
		t.Helper()
		req.RunID = flowRunID
		req.NodeID = flowNodeID
		req.SessionID = sid
		res, rerr := runner.RunAgentNode(ctx, req)
		if rerr != nil || res.Failed {
			t.Fatalf("RunAgentNode(%s strikes=%d) = (%+v, %v), want success", req.Prompt, req.Strikes, res, rerr)
		}
	}
	expectBinding := func(t *testing.T, wantEngine, wantModel string) innerStartBinding {
		t.Helper()
		got := lastInnerStart(t)
		if got.engineID != wantEngine || got.modelID != wantModel {
			t.Fatalf("inner.RunAgentNode start binding = (%q, %q), want (%q, %q)", got.engineID, got.modelID, wantEngine, wantModel)
		}
		return got
	}
	expectRefsPreserved := func(t *testing.T, wantEngine, wantModel string) {
		t.Helper()
		got := expectBinding(t, wantEngine, wantModel)
		if !got.ref.Valid || got.ref.String != seedRef || !got.prefix.Valid || got.prefix.String != seedPrefix {
			t.Fatalf("persisted refs at inner.RunAgentNode start = (ref=%+v, prefix=%+v), want preserved (%q, %q) for unchanged binding",
				got.ref, got.prefix, seedRef, seedPrefix)
		}
	}
	expectRefsCleared := func(t *testing.T, wantEngine, wantModel string) {
		t.Helper()
		got := expectBinding(t, wantEngine, wantModel)
		if got.ref.Valid || got.prefix.Valid {
			t.Fatalf("persisted refs at inner.RunAgentNode start = (ref=%+v, prefix=%+v), want NULL/NULL after binding change to (%q, %q)",
				got.ref, got.prefix, wantEngine, wantModel)
		}
	}

	// 1. Strike-1 repair turn on engine A / model A creates the flow session row.
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDir, Prompt: "strike 1 baseline", Strikes: 1})
	expectBinding(t, "eng-a", "model-a")

	// 2. Same SessionID with the SAME (engine_id, model_id, worktree_path): the ON CONFLICT(id) DO
	// UPDATE upsert must NOT wipe the persisted provider session ref or frozen prefix hash.
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDir, Prompt: "same binding turn", Strikes: 1})
	expectRefsPreserved(t, "eng-a", "model-a")

	// 3. Model-only change (same engine, same worktree) must clear both columns before inner runs.
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDir, Prompt: "model switch turn", Strikes: 1, ModelID: "model-a2"})
	expectRefsCleared(t, "eng-a", "model-a2")

	// 4. A steady turn on the new model binding must preserve refs again (no repeated clearing).
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDir, Prompt: "steady turn on new model", Strikes: 1, ModelID: "model-a2"})
	expectRefsPreserved(t, "eng-a", "model-a2")

	// 5. Worktree-only change (same engine, same model) must clear both columns before inner runs.
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDirAlt, Prompt: "worktree switch turn", Strikes: 1, ModelID: "model-a2"})
	expectRefsCleared(t, "eng-a", "model-a2")

	// 6. Cross-engine change (strike-2 escalation to engine B) must clear both columns so engine A's
	// provider session ref can never be replayed through session/load on engine B.
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDirAlt, Prompt: "strike 2 escalation turn", Strikes: 2, ModelID: "model-a2"})
	expectRefsCleared(t, "eng-b", "model-b")

	// 7. Repeating the escalated binding preserves the refs persisted by the new engine.
	seedPersistedRefs(t)
	runNode(t, flow.AgentNodeRequest{WorktreePath: workDirAlt, Prompt: "steady turn on engine B", Strikes: 2, ModelID: "model-a2"})
	expectRefsPreserved(t, "eng-b", "model-b")

	// Every observed inner start must have come from exactly one flow turn for this session.
	obsMu.Lock()
	turnsObserved := len(observed)
	obsMu.Unlock()
	if turnsObserved != 7 {
		t.Fatalf("inner.RunAgentNode observed %d times, want 7", turnsObserved)
	}
	var dbEngine, dbModel string
	var dbRef, dbPrefix sql.NullString
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(engine_id, ''), COALESCE(model_id, ''), acp_session_ref, frozen_prefix_sha256 FROM sessions WHERE id = ?;`, sid,
	).Scan(&dbEngine, &dbModel, &dbRef, &dbPrefix); err != nil {
		t.Fatalf("query final sessions[%s]: %v", sid, err)
	}
	if dbEngine != "eng-b" || dbModel != "model-b" {
		t.Fatalf("final sessions[%s] binding = (%q, %q), want (eng-b, model-b)", sid, dbEngine, dbModel)
	}
}

func TestRecoverInterruptedSessionsClearsFlowAttentionPreservesWeb(t *testing.T) {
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

	const (
		seedTS    = int64(1000)
		recoverTS = int64(9000)
	)
	seed := func(id, source, flowNodeID, state, summary, leaseID string) {
		t.Helper()
		var nodePtr *string
		if flowNodeID != "" {
			n := flowNodeID
			nodePtr = &n
		}
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                id,
			FlowNodeID:        nodePtr,
			Title:             id,
			Source:            source,
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      tmp,
			RoleID:            string(config.RoleImplementer),
			EngineID:          "eng-a",
			ModelID:           "model-a",
			BehaviorProfileID: "default-prof",
			AttentionState:    state,
			UpdatedAt:         seedTS,
		}); err != nil {
			t.Fatalf("InsertSession(%s): %v", id, err)
		}
		if summary != "" || leaseID != "" {
			var sumArg any
			if summary != "" {
				sumArg = summary
			}
			var leaseArg any
			if leaseID != "" {
				leaseArg = leaseID
			}
			if _, err := store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_summary = ?, execution_lease_id = ? WHERE id = ?;`,
				sumArg, leaseArg, id,
			); err != nil {
				t.Fatalf("seed summary/lease(%s): %v", id, err)
			}
		}
	}

	// Historical flow worker sessions (source='flow' or non-empty flow_node_id).
	seed("flow-handoff", "flow", "", "handoff", "stale flow handoff", "")
	seed("flow-blocked", "flow", "", "blocked", "stale flow blocked", "")
	seed("flow-errored", "flow", "", "errored", "stale flow error", "")
	seed("flow-running", "flow", "", "running", "in flight", "lease-flow-1")
	seed("flow-archived", "flow", "", "archived", "", "")
	seed("node-handoff", "web", "n-1", "handoff", "node handoff", "")
	seed("node-blocked", "web", "n-2", "blocked", "node blocked", "")
	seed("node-errored", "web", "n-3", "errored", "node error", "")

	// Interactive web sessions (source='web' with NULL or whitespace-only flow_node_id).
	seed("web-handoff", "web", "", "handoff", "keep web handoff", "")
	seed("web-blocked", "web", "   ", "blocked", "keep web blocked", "")
	seed("web-errored", "web", "", "errored", "keep web errored", "")
	seed("web-waiting", "web", "", "waiting_exec", "running cmd", "lease-web-1")

	if err := recoverInterruptedSessions(ctx, store, recoverTS); err != nil {
		t.Fatalf("recoverInterruptedSessions: %v", err)
	}

	assertRow := func(id, wantState string, wantSummary sql.NullString, wantLeaseValid bool, wantUpdatedAt int64) {
		t.Helper()
		var gotState string
		var gotSummary, gotLease sql.NullString
		var gotUpdatedAt int64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT attention_state, attention_summary, execution_lease_id, updated_at FROM sessions WHERE id = ?;`, id,
		).Scan(&gotState, &gotSummary, &gotLease, &gotUpdatedAt); err != nil {
			t.Fatalf("query session %s: %v", id, err)
		}
		if gotState != wantState || gotSummary != wantSummary || gotLease.Valid != wantLeaseValid || gotUpdatedAt != wantUpdatedAt {
			t.Fatalf("session %s = (state=%q, summary=%+v, leaseValid=%v, updated_at=%d), want (%q, %+v, %v, %d)",
				id, gotState, gotSummary, gotLease.Valid, gotUpdatedAt, wantState, wantSummary, wantLeaseValid, wantUpdatedAt)
		}
	}

	nullStr := sql.NullString{}
	assertRow("flow-handoff", "idle", nullStr, false, recoverTS)
	assertRow("flow-blocked", "idle", nullStr, false, recoverTS)
	assertRow("flow-errored", "idle", nullStr, false, recoverTS)
	assertRow("flow-running", "idle", nullStr, false, recoverTS)
	assertRow("flow-archived", "archived", nullStr, false, seedTS)
	assertRow("node-handoff", "idle", nullStr, false, recoverTS)
	assertRow("node-blocked", "idle", nullStr, false, recoverTS)
	assertRow("node-errored", "idle", nullStr, false, recoverTS)

	assertRow("web-handoff", "handoff", sql.NullString{String: "keep web handoff", Valid: true}, false, seedTS)
	assertRow("web-blocked", "blocked", sql.NullString{String: "keep web blocked", Valid: true}, false, seedTS)
	assertRow("web-errored", "errored", sql.NullString{String: "keep web errored", Valid: true}, false, seedTS)
	assertRow("web-waiting", "idle", nullStr, false, recoverTS)
}

func TestRunDaemonFlowSweepsPrunesExcessSwarmRunsWithEffectiveLimit(t *testing.T) {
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

	nowUnix := int64(1_750_000_000)
	clock := config.NewFakeClock(time.Unix(nowUnix, 0).UTC())
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			Swarm: config.SwarmConfig{
				RetentionHours:  168,
				MaxRetainedRuns: 3,
			},
		},
	}
	swStore := swarm.NewStore(store, clock)
	swEng := swarm.NewSwarmEngine(swarm.Options{
		DB:       store,
		Store:    swStore,
		SwarmCfg: bundle.Daemon.Swarm,
		Clock:    clock,
	})

	seedRun := func(id, status string, createdAt int64) {
		t.Helper()
		var finPtr *int64
		if swarm.IsTerminalRunStatus(status) {
			f := createdAt + 5
			finPtr = &f
		}
		if err := swStore.CreateRun(ctx, swarm.RunRow{
			ID:            id,
			Kind:          "explore",
			IsolationMode: swarm.IsolationSharedBoard,
			Title:         id,
			Goal:          "goal-" + id,
			Status:        status,
			Quorum:        1,
			MaxCostUSD:    1.0,
			CreatedAt:     createdAt,
			FinishedAt:    finPtr,
		}, []swarm.MemberRow{{
			MemberID: "lens-1",
			Title:    "Lens 1",
			RoleKind: swarm.RoleLens,
			EngineID: "eng-a",
			ModelID:  "model-a",
			Status:   swarm.MemberDone,
		}}); err != nil {
			t.Fatalf("CreateRun(%s): %v", id, err)
		}
	}

	remainingRunIDs := func() []string {
		t.Helper()
		rows, err := store.Reader().QueryContext(ctx, `SELECT id FROM swarm_runs ORDER BY created_at DESC, id DESC;`)
		if err != nil {
			t.Fatalf("query swarm_runs: %v", err)
		}
		defer func() {
			if cerr := rows.Close(); cerr != nil {
				t.Errorf("close swarm_runs rows: %v", cerr)
			}
		}()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan swarm_run id: %v", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("swarm_runs rows err: %v", err)
		}
		return ids
	}

	// All runs are well inside the 168h TTL so only PruneExcessRunsWithLimit removes runs.
	seedRun("swm-active-old", swarm.StatusRunning, nowUnix-500)
	seedRun("swm-term-1", swarm.StatusDone, nowUnix-400)
	seedRun("swm-term-2", swarm.StatusCanceled, nowUnix-300)
	seedRun("swm-term-3", swarm.StatusFailed, nowUnix-200)
	seedRun("swm-term-4", swarm.StatusDone, nowUnix-100)

	// 1. User settings override = 0 -> falls back to bundle.Daemon.Swarm.MaxRetainedRuns (3).
	var stderrBuf bytes.Buffer
	defaultSettings := config.DefaultUserSettings()
	runDaemonFlowSweeps(ctx, store, nil, nil, defaultSettings, tmp, tmp, nowUnix, &stderrBuf, daemonSweepDeps{
		bundle:      &bundle,
		swarmEngine: swEng,
	})
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected stderr on baseline sweep: %q", stderrBuf.String())
	}
	wantAfterBaseline := []string{"swm-term-4", "swm-term-3", "swm-term-2", "swm-active-old"}
	if got := remainingRunIDs(); !slices.Equal(got, wantAfterBaseline) {
		t.Fatalf("remaining runs after baseline limit=3 = %v, want %v", got, wantAfterBaseline)
	}

	// 2. User settings override = 2 takes precedence over bundle baseline (3).
	overrideSettings := config.DefaultUserSettings()
	overrideSettings.SwarmMaxRetainedRuns = 2
	runDaemonFlowSweeps(ctx, store, nil, nil, overrideSettings, tmp, tmp, nowUnix+10, &stderrBuf, daemonSweepDeps{
		bundle:      &bundle,
		swarmEngine: swEng,
	})
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected stderr on override sweep: %q", stderrBuf.String())
	}
	wantAfterOverride := []string{"swm-term-4", "swm-term-3", "swm-active-old"}
	if got := remainingRunIDs(); !slices.Equal(got, wantAfterOverride) {
		t.Fatalf("remaining runs after override limit=2 = %v, want %v", got, wantAfterOverride)
	}

	// 3. Re-running sweep with the same limit is idempotent (no further deletions, no errors).
	runDaemonFlowSweeps(ctx, store, nil, nil, overrideSettings, tmp, tmp, nowUnix+20, &stderrBuf, daemonSweepDeps{
		bundle:      &bundle,
		swarmEngine: swEng,
	})
	if stderrBuf.Len() != 0 {
		t.Fatalf("unexpected stderr on idempotent re-sweep: %q", stderrBuf.String())
	}
	if got := remainingRunIDs(); !slices.Equal(got, wantAfterOverride) {
		t.Fatalf("remaining runs after idempotent re-sweep = %v, want %v", got, wantAfterOverride)
	}
}

// backendRouterWiringEngineKind is the engine kind of the parked-prompt stub driver used by
// TestBackendRouterWiresWaitingExecCallbacksThroughServerNew.
const backendRouterWiringEngineKind = "router_wiring_stub"

// backendRouterWiringDriver parks every Prompt call until the test closes the release gate, so a
// web session holds a real active dispatch inside server.Server for as long as the test needs.
type backendRouterWiringDriver struct {
	sessionID string
	entered   chan<- string
	release   <-chan struct{}
}

func (d *backendRouterWiringDriver) PID() int            { return 0 }
func (d *backendRouterWiringDriver) LastUsed() time.Time { return time.Now() }
func (d *backendRouterWiringDriver) Touch()              {}
func (d *backendRouterWiringDriver) Close()              {}
func (d *backendRouterWiringDriver) NewSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "acp-router-wiring-" + d.sessionID, nil
}
func (d *backendRouterWiringDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	if p.ProviderSessionID != "" {
		return p.ProviderSessionID, nil
	}
	return "acp-router-wiring-" + d.sessionID, nil
}
func (d *backendRouterWiringDriver) ForkSession(_ context.Context, _ acp.DriverSessionParams) (string, error) {
	return "acp-router-wiring-fork-" + d.sessionID, nil
}
func (d *backendRouterWiringDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	select {
	case d.entered <- d.sessionID:
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
	select {
	case <-d.release:
	case <-ctx.Done():
		return acp.SessionPromptResult{}, ctx.Err()
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "router wiring turn complete"}, nil
}
func (d *backendRouterWiringDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *backendRouterWiringDriver) CancelSession(string) error { return nil }

// backendRouterWiringEnv is a real-SQLite daemon fixture whose Options.Backend is a
// *gate.ExecutionRouter wrapping a real gate.LocalExecutor, mirroring cmdDaemon.
type backendRouterWiringEnv struct {
	store         *db.Store
	bus           *notify.EventBus
	router        *gate.ExecutionRouter
	localExec     *gate.LocalExecutor
	clock         *config.FakeClock
	syncTimeout   time.Duration
	client        *http.Client
	baseURL       string
	repoDir       string
	syncArmed     chan string
	completed     chan gate.ExecOutcome
	turnEntered   chan string
	releaseTurn   chan struct{}
	releaseTurner sync.Once

	mu        sync.Mutex
	attention map[string][]string
}

func (e *backendRouterWiringEnv) doJSON(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.baseURL+path, rdr)
	if err != nil {
		t.Fatalf("new req %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	raw, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		t.Fatalf("read resp %s %s: %v", method, path, rerr)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		t.Fatalf("close resp %s %s: %v", method, path, cerr)
	}
	return resp.StatusCode, raw
}

func (e *backendRouterWiringEnv) createSession(t *testing.T, title string) string {
	t.Helper()
	st, raw := e.doJSON(t, http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": "router-wiring-proj",
		"title":              title,
		"mode":               "act",
		"unattended_mode":    false,
		"role_id":            "implementer",
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions status=%d body=%s", st, string(raw))
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode created session: %v (raw=%s)", err, string(raw))
	}
	if out.ID == "" {
		t.Fatalf("created session id empty (raw=%s)", string(raw))
	}
	return out.ID
}

func (e *backendRouterWiringEnv) attentionCalls(sessionID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.attention[sessionID]...)
}

func (e *backendRouterWiringEnv) readState(t *testing.T, sessionID string) (string, sql.NullString) {
	t.Helper()
	var state string
	var lease sql.NullString
	if err := e.store.Reader().QueryRowContext(context.Background(),
		`SELECT attention_state, execution_lease_id FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&state, &lease); err != nil {
		t.Fatalf("query session %s: %v", sessionID, err)
	}
	return state, lease
}

func (e *backendRouterWiringEnv) backgroundCompletionEvents(t *testing.T, sessionID string) int {
	t.Helper()
	var n int
	if err := e.store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta' AND summary_text = 'Background execution completed.';`,
		sessionID,
	).Scan(&n); err != nil {
		t.Fatalf("count background completion events for %s: %v", sessionID, err)
	}
	return n
}

func (e *backendRouterWiringEnv) releaseTurnGate() {
	e.releaseTurner.Do(func() { close(e.releaseTurn) })
}

// detachHeavyJob submits a heavy job that parks on a FIFO and advances the FakeClock past
// sync_exec_timeout_s so the LocalExecutor auto-detaches it as detached_running.
func (e *backendRouterWiringEnv) detachHeavyJob(t *testing.T, sessionID, jobID, fifoName string) string {
	t.Helper()
	fifo := filepath.Join(filepath.Dir(e.repoDir), fifoName)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifo, err)
	}
	outCh := make(chan gate.ExecOutcome, 1)
	go func() {
		out, err := e.localExec.SubmitOrRun(context.Background(), gate.ExecRequest{
			JobID:        jobID,
			SessionID:    sessionID,
			Cmd:          "cat " + fifo,
			WorktreePath: e.repoDir,
			LockClass:    "heavy",
		})
		if err != nil {
			t.Errorf("SubmitOrRun %s: %v", jobID, err)
		}
		outCh <- out
	}()
	select {
	case got := <-e.syncArmed:
		if got != jobID {
			t.Fatalf("OnSyncTimerArmed = %q, want %q", got, jobID)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for OnSyncTimerArmed(%s)", jobID)
	}
	e.clock.Advance(e.syncTimeout)
	select {
	case out := <-outCh:
		if out.Status != gate.ExecStatusDetachedRunning {
			t.Fatalf("%s status = %s, want detached_running", jobID, out.Status)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s to auto-detach", jobID)
	}
	return fifo
}

func (e *backendRouterWiringEnv) waitJobCompleted(t *testing.T, jobID string) gate.ExecOutcome {
	t.Helper()
	select {
	case out := <-e.completed:
		if out.JobID != jobID {
			t.Fatalf("OnCompleted job = %q, want %q", out.JobID, jobID)
		}
		return out
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for OnCompleted(%s)", jobID)
		return gate.ExecOutcome{}
	}
}

func releaseBackendRouterWiringFIFO(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo for write %s: %v", path, err)
	}
	if _, werr := f.WriteString("go\n"); werr != nil {
		cerr := f.Close()
		t.Fatalf("write fifo %s: %v (close: %v)", path, werr, cerr)
	}
	if cerr := f.Close(); cerr != nil {
		t.Fatalf("close fifo %s: %v", path, cerr)
	}
}

func waitBackendRouterWiringBusEvent(t *testing.T, sub *notify.Subscription, timeout time.Duration, pred func(notify.Event) bool) notify.Event {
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
			return notify.Event{}
		}
	}
}

// newBackendRouterWiringEnv builds a real-SQLite daemon fixture whose server.Options.Backend is
// the *gate.ExecutionRouter wrapping a real LocalExecutor, exactly like cmdDaemon wires it.
func newBackendRouterWiringEnv(t *testing.T) *backendRouterWiringEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")
	for _, dir := range []string{homeDir, dataDir, runDir, repoDir, filepath.Join(repoDir, ".ace")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"),
		[]byte("[[gates]]\nname = \"unit-tests\"\ncmd = \"true\"\n"), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	t.Setenv("HOME", homeDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)
	noAutoTitle := config.DefaultUserSettings()
	noAutoTitle.AutoTitleInterval = 0
	if err := store.SaveUserSettings(ctx, noAutoTitle, 1); err != nil {
		t.Fatalf("SaveUserSettings(auto_title_interval=0): %v", err)
	}

	clk := config.NewFakeClock(time.Date(2026, 9, 12, 8, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(256)
	env := &backendRouterWiringEnv{
		store:       store,
		bus:         bus,
		clock:       clk,
		syncTimeout: 30 * time.Second,
		repoDir:     repoDir,
		syncArmed:   make(chan string, 4),
		completed:   make(chan gate.ExecOutcome, 4),
		turnEntered: make(chan string, 8),
		releaseTurn: make(chan struct{}),
		attention:   make(map[string][]string),
	}
	env.localExec = gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  2,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 60,
		SyncExecTimeoutS:  int(env.syncTimeout / time.Second),
		ActivityTimeoutS:  600,
	},
		gate.WithLocalClock(clk),
		gate.WithLocalStore(store),
		gate.WithLocalEventBus(bus),
		gate.WithLocalHooks(gate.ExecutorHooks{
			OnSyncTimerArmed: func(jobID string) { env.syncArmed <- jobID },
			OnCompleted:      func(_ string, out gate.ExecOutcome) { env.completed <- out },
		}),
	)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := env.localExec.Shutdown(shutCtx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	})

	// cmdDaemon wiring order: publish attention transitions, wrap the LocalExecutor in the
	// gate.ExecutionRouter, then hand the *gate.ExecutionRouter itself to server.New as Options.Backend.
	env.router = &gate.ExecutionRouter{Local: env.localExec}
	env.router.SetOnSessionAttentionChanged(func(sessionID, attentionState string) {
		env.mu.Lock()
		env.attention[sessionID] = append(env.attention[sessionID], attentionState)
		env.mu.Unlock()
	})

	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithDriverFactory(backendRouterWiringEngineKind, func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			return &backendRouterWiringDriver{
				sessionID: cfg.SessionID,
				entered:   env.turnEntered,
				release:   env.releaseTurn,
			}, nil
		}),
	)
	t.Cleanup(func() { acpMgr.Shutdown(context.Background()) })

	prof := config.ModelBehaviorProfile{
		ProfileID:    "router-wiring-prof",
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
			DataDir:        dataDir,
			RuntimeDir:     runDir,
			MaxWarmWorkers: 4,
			Projects: []config.ProjectConfig{
				{
					ID:            "router-wiring-proj",
					Monogram:      "RW",
					CategoryGlyph: "app",
					DisplayName:   "Router Wiring Project",
					RootPath:      repoDir,
					AccentToken:   "aqua",
				},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"router-eng": {Kind: backendRouterWiringEngineKind, UnlimitedQuota: true},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleArchitect:   {Engine: "router-eng", Model: "m-arch", BehaviorProfile: "router-wiring-prof"},
				config.RoleImplementer: {Engine: "router-eng", Model: "m-impl", BehaviorProfile: "router-wiring-prof"},
				config.RoleReviewer:    {Engine: "router-eng", Model: "m-rev", BehaviorProfile: "router-wiring-prof"},
				config.RoleFast:        {Engine: "router-eng", Model: "m-fast", BehaviorProfile: "router-wiring-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"router-wiring-prof": prof},
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithHomeDir(homeDir))
	srv, err := server.New(server.Options{
		Bundle:  bundle,
		Store:   store,
		Blobs:   blobStore,
		Policy:  broker,
		Bus:     bus,
		ACP:     acpMgr,
		Backend: env.router,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})
	if err := srv.SyncProjects(ctx); err != nil {
		t.Fatalf("srv.SyncProjects: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(env.releaseTurnGate)
	env.baseURL = ts.URL
	env.client = ts.Client()
	return env
}

// TestBackendRouterWiresWaitingExecCallbacksThroughServerNew pins the production wiring contract
// that cmdDaemon relies on: server.New must reach the LocalExecutor hidden behind
// *gate.ExecutionRouter, so a detached ace_exec job that completes while the originating turn is still
// active re-parks the session in 'running' instead of demoting it to 'idle' in SQLite (S1/S2/S3).
func TestBackendRouterWiresWaitingExecCallbacksThroughServerNew(t *testing.T) {
	env := newBackendRouterWiringEnv(t)

	// UnwrapBackends exposes the wrapped children in name order and never panics on a nil router.
	if got := env.router.UnwrapBackends(); len(got) != 1 || got[0] != gate.ExecutionBackend(env.localExec) {
		t.Fatalf("UnwrapBackends() = %v, want [localExec]", got)
	}
	var nilRouter *gate.ExecutionRouter
	if got := nilRouter.UnwrapBackends(); len(got) != 0 {
		t.Fatalf("nil ExecutionRouter.UnwrapBackends() = %v, want empty", got)
	}
	nilRouter.SetOnWaitingExecCleared(func(string, string) {})
	nilRouter.SetIsTurnActive(func(string) bool { return true })
	nilRouter.SetOnSessionAttentionChanged(func(string, string) {})

	t.Run("detached_job_completion_keeps_active_turn_running", func(t *testing.T) {
		sessionID := env.createSession(t, "router wiring active turn")
		st, raw := env.doJSON(t, http.MethodPost, "/api/v1/sessions/"+sessionID+"/messages", map[string]any{
			"content":  "Hold this turn active while a detached exec completes",
			"delivery": "send",
		})
		if st != http.StatusAccepted {
			t.Fatalf("POST messages status=%d body=%s", st, string(raw))
		}
		select {
		case got := <-env.turnEntered:
			if got != sessionID {
				t.Fatalf("parked turn session = %q, want %q", got, sessionID)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("turn never reached the parked stub driver")
		}
		if state, lease := env.readState(t, sessionID); state != "running" || lease.Valid {
			t.Fatalf("session before detach = (%q, %v), want (running, NULL)", state, lease)
		}

		fifo := env.detachHeavyJob(t, sessionID, "job-router-active", "router-active-turn.fifo")
		if got := env.attentionCalls(sessionID); !slices.Equal(got, []string{"waiting_exec"}) {
			t.Fatalf("attention callbacks after detach = %v, want [waiting_exec]", got)
		}
		state, lease := env.readState(t, sessionID)
		if state != "waiting_exec" || !lease.Valid || lease.String != "job-router-active" {
			t.Fatalf("session after detach = (%q, %v), want (waiting_exec, job-router-active)", state, lease)
		}

		releaseBackendRouterWiringFIFO(t, fifo)
		if out := env.waitJobCompleted(t, "job-router-active"); out.Status != gate.ExecStatusPassed {
			t.Fatalf("detached job completion status = %s, want passed", out.Status)
		}
		// The turn is still parked, so the completion must re-park the session in running:
		// without the router forwarding SetIsTurnActive the LocalExecutor would write 'idle'.
		if got := env.attentionCalls(sessionID); !slices.Equal(got, []string{"waiting_exec", "running"}) {
			t.Fatalf("attention callbacks after completion with active turn = %v, want [waiting_exec running]", got)
		}
		state, lease = env.readState(t, sessionID)
		if state != "running" || lease.Valid {
			t.Fatalf("session after active-turn completion = (%q, %v), want (running, NULL)", state, lease)
		}
		if n := env.backgroundCompletionEvents(t, sessionID); n != 0 {
			t.Fatalf("'Background execution completed.' events = %d, want 0 while the turn is active", n)
		}
		env.releaseTurnGate()
	})

	t.Run("detached_job_completion_clears_inactive_turn_to_idle", func(t *testing.T) {
		sessionID := env.createSession(t, "router wiring idle completion")
		if _, err := env.store.Writer().ExecContext(context.Background(),
			`UPDATE sessions SET attention_state = 'running' WHERE id = ?;`, sessionID); err != nil {
			t.Fatalf("seed running session %s: %v", sessionID, err)
		}
		sub := env.bus.Subscribe(256)
		defer sub.Close()

		fifo := env.detachHeavyJob(t, sessionID, "job-router-idle", "router-inactive-turn.fifo")
		state, lease := env.readState(t, sessionID)
		if state != "waiting_exec" || !lease.Valid || lease.String != "job-router-idle" {
			t.Fatalf("session after detach = (%q, %v), want (waiting_exec, job-router-idle)", state, lease)
		}

		releaseBackendRouterWiringFIFO(t, fifo)
		if out := env.waitJobCompleted(t, "job-router-idle"); out.Status != gate.ExecStatusPassed {
			t.Fatalf("detached job completion status = %s, want passed", out.Status)
		}
		if got := env.attentionCalls(sessionID); !slices.Equal(got, []string{"waiting_exec", "idle"}) {
			t.Fatalf("attention callbacks after completion with inactive turn = %v, want [waiting_exec idle]", got)
		}
		state, lease = env.readState(t, sessionID)
		if state != "idle" || lease.Valid {
			t.Fatalf("session after inactive-turn completion = (%q, %v), want (idle, NULL)", state, lease)
		}
		if n := env.backgroundCompletionEvents(t, sessionID); n != 1 {
			t.Fatalf("'Background execution completed.' events = %d, want 1", n)
		}
		// The cleared notification is only reachable when server.New could register
		// onWaitingExecCleared through the router.
		waitBackendRouterWiringBusEvent(t, sub, 15*time.Second, func(ev notify.Event) bool {
			return ev.SessionID == sessionID && ev.Kind == "session_updated" &&
				strings.Contains(ev.Payload, `"reason":"waiting_exec_cleared"`)
		})
	})
}
