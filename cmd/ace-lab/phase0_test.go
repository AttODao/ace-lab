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
	"sync"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/server"
)

func TestPhase0DaemonAuthTokenFileFailClosed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	cfgDir := filepath.Join(tmp, "conf")
	dataDir := filepath.Join(tmp, "data-dir")
	var outBuf, errBuf bytes.Buffer
	if err := cmdInit([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &outBuf); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}

	// 1. Missing --auth-token-file must fail closed immediately.
	missingTok := filepath.Join(tmp, "does-not-exist.token")
	if err := cmdDaemon([]string{
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--runtime-dir", filepath.Join(tmp, "run1"),
		"--auth-token-file", missingTok,
	}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected cmdDaemon to fail closed on missing auth_token_file")
	}

	// 2. Empty/whitespace-only --auth-token-file must fail closed immediately.
	emptyTok := filepath.Join(tmp, "empty.token")
	if err := os.WriteFile(emptyTok, []byte("   \n\t "), 0o600); err != nil {
		t.Fatalf("write empty.token: %v", err)
	}
	if err := cmdDaemon([]string{
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--runtime-dir", filepath.Join(tmp, "run2"),
		"--auth-token-file", emptyTok,
	}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected cmdDaemon to fail closed on empty auth_token_file")
	}

	// 3. Explicit --auth-token-file="" must fail closed instead of silently disabling auth.
	if err := cmdDaemon([]string{
		"--config-dir", cfgDir,
		"--data-dir", dataDir,
		"--runtime-dir", filepath.Join(tmp, "run3"),
		"--auth-token-file", "",
	}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected cmdDaemon to fail closed on explicit empty --auth-token-file")
	}

	// 4. Token with invalid RFC 6265 cookie-octet characters must be rejected.
	for _, badTok := range []string{"tok;evil", "tok with space", "tok\"quote", "tok,comma", "tok\\slash"} {
		badFile := filepath.Join(tmp, "bad.token")
		if err := os.WriteFile(badFile, []byte(badTok+"\n"), 0o600); err != nil {
			t.Fatalf("write bad.token: %v", err)
		}
		if _, err := loadAuthTokenFile(badFile); err == nil {
			t.Fatalf("expected loadAuthTokenFile to reject invalid RFC 6265 token %q", badTok)
		}
	}
}

func TestPhase0CtlAutoAuthAndGCOnlineAndOffline(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	const token = "ctl-auto-auth-token-123"
	tokFile := filepath.Join(tmp, "auth.token")
	if err := os.WriteFile(tokFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write auth.token: %v", err)
	}
	cfgDir := filepath.Join(tmp, "conf")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}
	dataDir := filepath.Join(tmp, "srv-data")
	cfgTOML := "listen_addr = \"127.0.0.1:8790\"\n" +
		"data_dir = " + `"` + dataDir + `"` + "\n" +
		"auth_token_file = " + `"` + tokFile + `"` + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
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
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	agedRec, err := blobStore.PutBytes(ctx, []byte("aged-online-gc-blob"), "text/plain")
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	oldTS := time.Now().Unix() - db.DefaultBlobGCGraceSec - 60
	if err := store.RecordAttachment(ctx, agedRec, oldTS); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}

	srv, err := server.New(server.Options{
		Bundle:    config.Bundle{Daemon: config.DaemonConfig{DataDir: dataDir, RuntimeDir: filepath.Join(tmp, "run")}},
		Store:     store,
		Blobs:     blobStore,
		Bus:       notify.NewEventBus(32),
		AuthToken: token,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	// 1. ace-ctl status without auth fails with 401.
	var out bytes.Buffer
	if err := ctlStatus([]string{"--addr", ts.URL}, &out); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 without auth, got err=%v", err)
	}

	// 2. ace-ctl status --config-dir auto-reads auth_token_file and succeeds!
	out.Reset()
	if err := ctlStatus([]string{"--addr", ts.URL, "--config-dir", cfgDir}, &out); err != nil {
		t.Fatalf("ctlStatus auto-auth: %v", err)
	}
	if !strings.Contains(out.String(), `"latest_seq"`) {
		t.Fatalf("unexpected ctlStatus output: %s", out.String())
	}

	// 3. ace-ctl gc --config-dir --addr authenticates and runs POST /api/v1/ops/gc.
	out.Reset()
	if err := ctlGC([]string{"--addr", ts.URL, "--config-dir", cfgDir}, &out); err != nil {
		t.Fatalf("ctlGC online: %v", err)
	}
	var gcRes struct {
		BlobsDeleted int  `json:"blobs_deleted"`
		FTSRebuilt   bool `json:"fts_rebuilt"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &gcRes); jerr != nil {
		t.Fatalf("unmarshal ctlGC output %q: %v", out.String(), jerr)
	}
	if gcRes.BlobsDeleted != 1 || !gcRes.FTSRebuilt {
		t.Fatalf("unexpected online gc result: %+v", gcRes)
	}

	// 4. Offline ace-ctl gc --data-dir deletes aged unreferenced blobs + rebuilds FTS5.
	offData := filepath.Join(tmp, "offline-data")
	offBlobs, err := blobs.NewStore(filepath.Join(offData, "blobs"))
	if err != nil {
		t.Fatalf("offline blobs: %v", err)
	}
	offStore, err := db.Open(ctx, filepath.Join(offData, "db", "core.db"), offBlobs)
	if err != nil {
		t.Fatalf("offline db.Open: %v", err)
	}
	offRec, err := offBlobs.PutBytes(ctx, []byte("aged-offline-gc-blob"), "text/plain")
	if err != nil {
		t.Fatalf("offline PutBytes: %v", err)
	}
	if err := offStore.RecordAttachment(ctx, offRec, oldTS); err != nil {
		t.Fatalf("offline RecordAttachment: %v", err)
	}
	if cerr := offStore.Close(); cerr != nil {
		t.Fatalf("offline store.Close: %v", cerr)
	}

	out.Reset()
	if err := ctlGC([]string{"--data-dir", offData}, &out); err != nil {
		t.Fatalf("ctlGC offline: %v", err)
	}
	var offRes struct {
		BlobsDeleted int  `json:"blobs_deleted"`
		FTSRebuilt   bool `json:"fts_rebuilt"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &offRes); jerr != nil {
		t.Fatalf("unmarshal offline ctlGC output %q: %v", out.String(), jerr)
	}
	if offRes.BlobsDeleted != 1 || !offRes.FTSRebuilt {
		t.Fatalf("unexpected offline gc result: %+v", offRes)
	}
	if _, serr := offBlobs.Get(offRec.StorageRelPath, offRec.Compression); serr == nil {
		t.Fatal("aged offline blob should have been deleted")
	}
}

func TestPhase0AttodaoProfileCheckConfigStandaloneAndWithPlugins(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	profileDir := filepath.Join(repoRoot, "profiles", "attodao")
	baseModelsDir := filepath.Join(repoRoot, "examples", "models")
	extPluginsDir := filepath.Join(profileDir, "ext-plugins")

	// 1. Standalone profiles/attodao passes check-config.
	var out, errOut bytes.Buffer
	if err := cmdCheckConfig([]string{"--config-dir", profileDir, "--base-models-dir", baseModelsDir}, &out, &errOut); err != nil {
		t.Fatalf("check-config standalone failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "OK:") || !strings.Contains(out.String(), "4 plugin(s)") {
		t.Fatalf("unexpected check-config standalone output: %s", out.String())
	}

	// 2. profiles/attodao + --plugin-dir ext-plugins passes check-config.
	out.Reset()
	errOut.Reset()
	if err := cmdCheckConfig([]string{"--config-dir", profileDir, "--base-models-dir", baseModelsDir, "--plugin-dir", extPluginsDir}, &out, &errOut); err != nil {
		t.Fatalf("check-config with ext-plugins failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "8 plugin(s)") {
		t.Fatalf("expected 8 plugins loaded, got: %s", out.String())
	}

	// 3. Verify strata helper scripts exist and are executable.
	for _, scriptName := range []string{"ensure-strata.sh", "plamo-bridge.sh"} {
		sp := filepath.Join(extPluginsDir, "strata", "scripts", scriptName)
		info, serr := os.Stat(sp)
		if serr != nil {
			t.Fatalf("stat %s: %v", sp, serr)
		}
		if info.Mode()&0o111 == 0 {
			t.Fatalf("script %s is not executable (mode %v)", sp, info.Mode())
		}
	}
}

func TestPhase0CtlPluginAuthTokenOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	const token = "plugin-server-override-tok-777"
	plugDir := filepath.Join(tmp, "auth-plugin")
	if err := os.MkdirAll(plugDir, 0o700); err != nil {
		t.Fatalf("mkdir plugDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "secret.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write secret.token: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.toml"), []byte("id = \"auth-plug\"\nversion = \"1.0.0\"\n\n[server_override]\nauth_token_file = \"${PLUGIN_DIR}/secret.token\"\n"), 0o600); err != nil {
		t.Fatalf("write plugin.toml: %v", err)
	}

	cfgDir := filepath.Join(tmp, "conf")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir cfgDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("listen_addr = \"127.0.0.1:8790\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	dataDir := filepath.Join(tmp, "srv-data")
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	srv, err := server.New(server.Options{
		Bundle:    config.Bundle{Daemon: config.DaemonConfig{DataDir: dataDir, RuntimeDir: filepath.Join(tmp, "run")}},
		Store:     store,
		Blobs:     blobStore,
		Bus:       notify.NewEventBus(16),
		AuthToken: token,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := srv.Shutdown(shutCtx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})

	// Explicit --auth-token-file="" must fail closed.
	var out bytes.Buffer
	if err := ctlStatus([]string{"--addr", ts.URL, "--config-dir", cfgDir, "--plugin-dir", plugDir, "--auth-token-file", ""}, &out); err == nil {
		t.Fatal("expected ctlStatus to fail closed on explicit empty --auth-token-file")
	}

	// Plugin [server_override].auth_token_file is honored automatically via --plugin-dir.
	out.Reset()
	if err := ctlStatus([]string{"--addr", ts.URL, "--config-dir", cfgDir, "--plugin-dir", plugDir}, &out); err != nil {
		t.Fatalf("ctlStatus with plugin auth_token_file: %v", err)
	}
	if !strings.Contains(out.String(), `"latest_seq"`) {
		t.Fatalf("unexpected ctlStatus output: %s", out.String())
	}
}

func TestPhase0PlamoBridgeScriptExecution(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatalf("python3 required on PATH to test plamo-bridge.sh: %v", err)
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	scriptPath := filepath.Join(repoRoot, "profiles", "attodao", "ext-plugins", "strata", "scripts", "plamo-bridge.sh")

	var gotPrompt string
	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt string `json:"prompt"`
		}
		if derr := json.NewDecoder(r.Body).Decode(&req); derr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotPrompt = req.Prompt
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"response": "Hello translated"}); err != nil {
			t.Errorf("encode mock ollama response: %v", err)
		}
	}))
	defer mockOllama.Close()

	cmd := exec.Command("bash", scriptPath)
	cmd.Env = append(os.Environ(), "OLLAMA_URL="+mockOllama.URL)
	cmd.Stdin = strings.NewReader(`{"stage":"pre_prompt","text":"こんにちは"}`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("plamo-bridge.sh failed: %v\noutput: %s", err, string(out))
	}
	var parsed struct {
		Text string `json:"text"`
	}
	if jerr := json.Unmarshal(bytes.TrimSpace(out), &parsed); jerr != nil {
		t.Fatalf("plamo-bridge.sh stdout is not valid JSON (%q): %v", string(out), jerr)
	}
	if parsed.Text != "Hello translated" {
		t.Fatalf("plamo-bridge.sh translated text = %q, want %q", parsed.Text, "Hello translated")
	}
	if !strings.Contains(gotPrompt, "こんにちは") {
		t.Fatalf("mock Ollama prompt %q did not receive piped stdin text", gotPrompt)
	}
}

func TestPhase0EnsureStrataScriptExecutionAndSecretHygiene(t *testing.T) {
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatalf("curl required on PATH to test ensure-strata.sh: %v", err)
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repoRoot: %v", err)
	}
	scriptPath := filepath.Join(repoRoot, "profiles", "attodao", "ext-plugins", "strata", "scripts", "ensure-strata.sh")

	tmp := t.TempDir()
	argvLog := filepath.Join(tmp, "curl-argv.log")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	curlWrap := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argvLog + "\nexec " + realCurl + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(curlWrap), 0o700); err != nil {
		t.Fatalf("write curl wrapper: %v", err)
	}

	const apiKey = "super-secret-strata-key-xyz"
	var mu sync.Mutex
	strataReady := false
	gotAuth := ""
	wolPath := ""
	wolBody := ""

	strataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		ready := strataReady
		mu.Unlock()
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, werr := w.Write([]byte(`{"data":[]}`)); werr != nil {
			t.Errorf("write strata ok: %v", werr)
		}
	}))
	defer strataSrv.Close()

	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		if _, cerr := bodyBuf.ReadFrom(r.Body); cerr != nil {
			t.Errorf("read wol body: %v", cerr)
		}
		mu.Lock()
		wolPath = r.URL.Path
		wolBody = bodyBuf.String()
		strataReady = true
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if _, werr := w.Write([]byte(`{"status":"waking"}`)); werr != nil {
			t.Errorf("write broker ok: %v", werr)
		}
	}))
	defer brokerSrv.Close()

	env := append(os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"STRATA_URL="+strataSrv.URL+"/v1/models",
		"OFFLOAD_BROKER_URL="+brokerSrv.URL,
		"STRATA_API_KEY="+apiKey,
		"STRATA_WAKE_DEADLINE_S=5",
		"STRATA_POLL_INTERVAL_S=1",
	)

	// 1. --check fails when Strata is down.
	chkDown := exec.Command("bash", scriptPath, "--check")
	chkDown.Env = env
	if err := chkDown.Run(); err == nil {
		t.Fatal("expected ensure-strata.sh --check to fail while Strata is down")
	}

	// 2. Wake path nudges POST /v1/leases with {"kind":"strata","wake":true} and succeeds once awake.
	wakeCmd := exec.Command("bash", scriptPath)
	wakeCmd.Env = env
	if out, err := wakeCmd.CombinedOutput(); err != nil {
		t.Fatalf("ensure-strata.sh wake failed: %v\noutput: %s", err, string(out))
	}

	// 3. --check succeeds now that Strata is awake.
	chkUp := exec.Command("bash", scriptPath, "--check")
	chkUp.Env = env
	if out, err := chkUp.CombinedOutput(); err != nil {
		t.Fatalf("ensure-strata.sh --check after wake failed: %v\noutput: %s", err, string(out))
	}

	mu.Lock()
	authSeen := gotAuth
	pathSeen := wolPath
	bodySeen := wolBody
	mu.Unlock()
	if authSeen != "Bearer "+apiKey {
		t.Fatalf("Strata Authorization header = %q, want %q", authSeen, "Bearer "+apiKey)
	}
	if pathSeen != "/v1/leases" {
		t.Fatalf("WoL broker path = %q, want /v1/leases", pathSeen)
	}
	if !strings.Contains(bodySeen, `"kind":"strata"`) || !strings.Contains(bodySeen, `"wake":true`) {
		t.Fatalf("WoL broker body = %q, want {\"kind\":\"strata\",\"wake\":true}", bodySeen)
	}

	// 4. Verify STRATA_API_KEY never appeared on curl's argv!
	rawArgv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("read curl argv log: %v", err)
	}
	if strings.Contains(string(rawArgv), apiKey) {
		t.Fatalf("STRATA_API_KEY leaked into curl argv: %s", string(rawArgv))
	}
}
