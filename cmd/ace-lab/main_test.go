package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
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

	// 8. ace-ctl pre-invocation-hook drains sidecar-locked steer queue.
	steerDir := filepath.Join(runDir, "steer")
	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-sid-1", "focus on tests"); err != nil {
		t.Fatalf("EnqueueSteer: %v", err)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || !strings.Contains(out, "[User mid-turn steer]: focus on tests") {
		t.Fatalf("pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("second pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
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

	// 10. ace-migrate symlink dispatch (--help exits 0).
	out, errout, code = runSub(aceMigLink, []string{"import-hermes", "--help"}, "")
	if code != 0 || !strings.Contains(out, "import-hermes") {
		t.Fatalf("ace-migrate import-hermes --help exit=%d stdout=%s stderr=%s", code, out, errout)
	}
}
