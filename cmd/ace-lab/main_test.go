package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	build := exec.Command("go", "build", "-o", aceLabBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/ace-lab: %v\n%s", err, string(out))
	}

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

	// 1. ace-lab init + check-config
	out, errout, code := runSub(aceLabBin, []string{"init", "--config-dir", cfgDir, "--data-dir", dataDir}, "")
	if code != 0 {
		t.Fatalf("init exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	out, errout, code = runSub(aceLabBin, []string{"check-config", "--config-dir", cfgDir}, "")
	if code != 0 || !strings.Contains(out, "OK:") {
		t.Fatalf("check-config exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 2. ace-ctl status via mock HTTP server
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

	// 3. ace-ctl fts rebuild
	out, errout, code = runSub(aceCtlLink, []string{"fts", "rebuild", "--data-dir", dataDir}, "")
	if code != 0 || !strings.Contains(out, "FTS5 rebuilt") {
		t.Fatalf("ace-ctl fts rebuild exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 4. ace-ctl engine-audit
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

	// 5. ace-ctl pre-invocation-hook drains sidecar-locked steer queue
	steerDir := filepath.Join(runDir, "steer")
	if err := acp.EnqueueSteer(context.Background(), steerDir, "acp-sid-1", "focus on tests"); err != nil {
		t.Fatalf("EnqueueSteer: %v", err)
	}
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || !strings.Contains(out, "[User mid-turn steer]: focus on tests") {
		t.Fatalf("pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}
	// Second invocation returns empty {}.
	out, errout, code = runSub(aceCtlLink, []string{"pre-invocation-hook"}, `{"conversationId":"acp-sid-1"}`, "ACE_LAB_STEER_DIR="+steerDir)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("second pre-invocation-hook exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// 6. ace-ctl pre-tool-use-hook (fail-closed without sock + real Unix socket IPC deny/allow)
	out, errout, code = runSub(aceCtlLink, []string{"pre-tool-use-hook"}, `{"tool":"bash"}`)
	if code != 0 || !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("pre-tool-use-hook fail-closed exit=%d stdout=%s stderr=%s", code, out, errout)
	}

	// Create short Unix socket path under /tmp or runDir for SUN_LEN <= 104.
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
	mux.HandleFunc("POST /internal/ipc/pre-tool-use", acp.NewPreToolUseIPCHandlerWithPolicy(mcpSrv, func(sid string) (acp.PreToolUsePolicy, bool) {
		if sid != "sess-1" {
			return acp.PreToolUsePolicy{}, false
		}
		return acp.PreToolUsePolicy{
			Session:              policy.SessionContext{SessionID: "sess-1", Mode: "act"},
			NativeShellDenyFatal: true,
		}, true
	}))
	ipcSrv := &http.Server{Handler: mux}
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

	// 7. ace-migrate symlink dispatch (--help exits 0).
	out, errout, code = runSub(aceMigLink, []string{"import-hermes", "--help"}, "")
	if code != 0 || !strings.Contains(out, "import-hermes") {
		t.Fatalf("ace-migrate import-hermes --help exit=%d stdout=%s stderr=%s", code, out, errout)
	}
}
