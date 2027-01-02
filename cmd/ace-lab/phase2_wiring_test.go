package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/server"
)

func initPhase2ConfigDir(t *testing.T, base string) string {
	t.Helper()
	cfgDir := filepath.Join(base, "cfg")
	dataDir := filepath.Join(base, "init-data")
	var out bytes.Buffer
	if err := cmdInit([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &out); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	return cfgDir
}

func initPhase2GitRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatalf("mkdir repoDir: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte(".env.local\n.env.secret\nconfig/*.json\nproj_extra.local\nrepo_extra.local\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".worktreeinclude"), []byte(".env.local\n.env.secret\nconfig/*.json\n"), 0o644); err != nil {
		t.Fatalf("write .worktreeinclude: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit("add", ".gitignore", ".worktreeinclude", "README.md")
	runGit("commit", "-m", "initial")

	if err := os.MkdirAll(filepath.Join(repoDir, "config"), 0o700); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	for rel, body := range map[string]string{
		".env.local":       "LOCAL_DEV=1\n",
		".env.secret":      "TOP_SECRET=deny\n",
		"config/dev.json":  `{"env":"dev"}` + "\n",
		"proj_extra.local": "from-project-config\n",
		"repo_extra.local": "from-repo-config\n",
	} {
		if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func TestPhase2NonLoopbackFailClosedCheckConfigAndDaemonS9(t *testing.T) {
	base := t.TempDir()
	cfgDir := initPhase2ConfigDir(t, base)

	// 1. check-config rejects non-loopback --listen and --compat-listen without auth/origins.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"listen_non_loopback", []string{"--config-dir", cfgDir, "--listen", "0.0.0.0:8790"}},
		{"compat_listen_non_loopback", []string{"--config-dir", cfgDir, "--compat-listen", "192.0.2.10:9119"}},
	} {
		t.Run("check_config_"+tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			err := cmdCheckConfig(tc.args, &out, &errBuf)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("cmdCheckConfig(%v) err = %v, want ErrInvalidConfig", tc.args, err)
			}
		})
	}

	// 2. daemon startup rejects non-loopback --listen and --compat-listen BEFORE touching
	// leader.lock, gc.lock, blobs/, or db/core.db (S9 zero side effects).
	for _, tc := range []struct {
		name string
		flag string
		addr string
	}{
		{"listen", "--listen", "0.0.0.0:8790"},
		{"compat_listen", "--compat-listen", "192.0.2.10:9119"},
	} {
		t.Run("daemon_s9_"+tc.name, func(t *testing.T) {
			freshData := filepath.Join(base, "data-"+tc.name)
			freshRun := filepath.Join(base, "run-"+tc.name)
			var out, errBuf bytes.Buffer
			err := cmdDaemon([]string{
				"--config-dir", cfgDir,
				"--data-dir", freshData,
				"--runtime-dir", freshRun,
				tc.flag, tc.addr,
			}, &out, &errBuf)
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("cmdDaemon(%s=%s) err = %v, want ErrInvalidConfig", tc.flag, tc.addr, err)
			}
			for _, p := range []string{
				filepath.Join(freshRun, "leader.lock"),
				filepath.Join(freshData, "gc.lock"),
				filepath.Join(freshData, "blobs"),
				coreDBPath(freshData),
			} {
				if _, serr := os.Lstat(p); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf("S9 violation: %s created on rejected daemon start (lstat=%v)", p, serr)
				}
			}
		})
	}

	// 3. check-config accepts non-loopback overrides when auth_token_file + allowed_origins are configured.
	tokPath := filepath.Join(base, "auth.token")
	if err := os.WriteFile(tokPath, []byte("valid-auth-token-123456\n"), 0o600); err != nil {
		t.Fatalf("write auth.token: %v", err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	updatedCfg := "allowed_origins = [\"https://console.example.test\"]\n" + string(rawCfg)
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil {
		t.Fatalf("update config.toml: %v", err)
	}
	var out, errBuf bytes.Buffer
	if err := cmdCheckConfig([]string{
		"--config-dir", cfgDir,
		"--listen", "192.0.2.10:8790",
		"--compat-listen", "192.0.2.10:9119",
		"--auth-token-file", tokPath,
	}, &out, &errBuf); err != nil {
		t.Fatalf("cmdCheckConfig valid non-loopback: %v", err)
	}
}

func TestPhase2TrustedProxiesShareSigningKeyAndPromoteWorktreeInclude(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	ctx := context.Background()

	// 1. resolveDaemonShareSigningKey: deterministic HMAC with authToken, persistent 0600 file without.
	k1, err := resolveDaemonShareSigningKey(dataDir, "master-token-abc")
	if err != nil {
		t.Fatalf("resolveDaemonShareSigningKey(token): %v", err)
	}
	k2, err := resolveDaemonShareSigningKey(dataDir, "master-token-abc")
	if err != nil {
		t.Fatalf("resolveDaemonShareSigningKey(token 2): %v", err)
	}
	if !bytes.Equal(k1, k2) || len(k1) != 32 {
		t.Fatalf("auth-derived share key mismatch or wrong len (%d)", len(k1))
	}

	p1, err := resolveDaemonShareSigningKey(dataDir, "")
	if err != nil {
		t.Fatalf("resolveDaemonShareSigningKey(persisted 1): %v", err)
	}
	p2, err := resolveDaemonShareSigningKey(dataDir, "")
	if err != nil {
		t.Fatalf("resolveDaemonShareSigningKey(persisted 2): %v", err)
	}
	if !bytes.Equal(p1, p2) || len(p1) != 32 {
		t.Fatalf("persisted share key did not reload identically")
	}
	// Symlink key file fails closed.
	symDir := filepath.Join(base, "sym-data")
	if err := os.MkdirAll(filepath.Join(symDir, "credentials"), 0o700); err != nil {
		t.Fatalf("mkdir sym credentials: %v", err)
	}
	if err := os.Symlink(filepath.Join(dataDir, "credentials", "share_signing_key"), filepath.Join(symDir, "credentials", "share_signing_key")); err != nil {
		t.Fatalf("symlink share_signing_key: %v", err)
	}
	if _, err := resolveDaemonShareSigningKey(symDir, ""); err == nil {
		t.Fatal("expected symlink share_signing_key to fail closed")
	}

	// 2. Wire ListenAddr, CompatListenAddr, TrustedProxies, ShareSigningKey, and WorktreeIncludeProvider.
	repoDir := filepath.Join(base, "repo")
	initPhase2GitRepo(t, repoDir)
	if err := os.MkdirAll(filepath.Join(repoDir, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"), []byte("worktree_include = [\"repo_extra.local\"]\n"), 0o600); err != nil {
		t.Fatalf("write .ace/project.toml: %v", err)
	}

	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:            dataDir,
			RuntimeDir:         filepath.Join(base, "run"),
			ListenAddr:         "192.0.2.10:8790",
			CompatStatusListen: "192.0.2.10:9119",
			AllowedOrigins:     []string{"https://console.example.test"},
			TrustedProxies:     []string{"10.0.0.0/24"},
			Approvals:          config.ApprovalsConfig{DenyGlobs: []string{"**/.env.secret"}},
			Projects: []config.ProjectConfig{
				{ID: "p1", Monogram: "P1", DisplayName: "Proj One", RootPath: repoDir, WorktreeInclude: []string{"proj_extra.local"}},
			},
		},
	}
	broker := policy.NewBroker(&bundle.Daemon)
	wtProvider := newDaemonWorktreeIncludeProvider(bundle, broker)

	makeServer := func() *server.Server {
		srv, serr := server.New(server.Options{
			Bundle:                  bundle,
			Store:                   store,
			Blobs:                   bs,
			Policy:                  broker,
			AuthToken:               "master-token-abc",
			AllowedOrigins:          bundle.Daemon.AllowedOrigins,
			ListenAddr:              bundle.Daemon.ListenAddr,
			CompatListenAddr:        bundle.Daemon.CompatStatusListen,
			TrustedProxies:          bundle.Daemon.TrustedProxies,
			ShareSigningKey:         k1,
			WorktreeIncludeProvider: wtProvider,
		})
		if serr != nil {
			t.Fatalf("server.New: %v", serr)
		}
		if err := srv.SyncProjects(ctx); err != nil {
			t.Fatalf("SyncProjects: %v", err)
		}
		return srv
	}
	srv1 := makeServer()
	srv2 := makeServer()

	// Create a projectless session on srv1, create a share link on srv1, and verify it on srv2 (restart durability).
	now := time.Now().Unix()
	sid := "sess-p2-promote"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, title, source, primary_project_id, engine_id, model_id, behavior_profile_id, worktree_path, attention_state, updated_at)
		VALUES (?, 'Promote Test', 'chat', NULL, 'eng', 'mod', 'std', '', 'idle', ?);`, sid, now); err != nil {
		t.Fatalf("insert projectless session: %v", err)
	}

	// Trusted proxy sets Secure cookie flag; untrusted proxy does not.
	loginTrusted := httptest.NewRequest(http.MethodPost, "http://console.example.test/api/v1/auth/session", strings.NewReader(`{"token":"master-token-abc"}`))
	loginTrusted.RemoteAddr = "10.0.0.42:44321"
	loginTrusted.Header.Set("Content-Type", "application/json")
	loginTrusted.Header.Set("Origin", "https://console.example.test")
	loginTrusted.Header.Set("X-Forwarded-Proto", "https")
	recTrusted := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(recTrusted, loginTrusted)
	if recTrusted.Code != http.StatusOK {
		t.Fatalf("trusted login status = %d body=%s", recTrusted.Code, recTrusted.Body.String())
	}
	if !strings.Contains(recTrusted.Header().Get("Set-Cookie"), "Secure") {
		t.Fatalf("expected Secure cookie behind trusted proxy, got %q", recTrusted.Header().Get("Set-Cookie"))
	}

	loginUntrusted := httptest.NewRequest(http.MethodPost, "http://console.example.test/api/v1/auth/session", strings.NewReader(`{"token":"master-token-abc"}`))
	loginUntrusted.RemoteAddr = "198.51.100.5:44321"
	loginUntrusted.Header.Set("Content-Type", "application/json")
	loginUntrusted.Header.Set("Origin", "https://console.example.test")
	loginUntrusted.Header.Set("X-Forwarded-Proto", "https")
	recUntrusted := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(recUntrusted, loginUntrusted)
	if recUntrusted.Code != http.StatusOK {
		t.Fatalf("untrusted login status = %d body=%s", recUntrusted.Code, recUntrusted.Body.String())
	}
	if strings.Contains(recUntrusted.Header().Get("Set-Cookie"), "Secure") {
		t.Fatalf("untrusted proxy should not set Secure flag via spoofed X-Forwarded-Proto: %q", recUntrusted.Header().Get("Set-Cookie"))
	}

	// Create guest share link on srv1 and redeem it on srv2 (same ShareSigningKey).
	shareReq := httptest.NewRequest(http.MethodPost, "http://console.example.test/api/v1/sessions/"+sid+"/share-links", strings.NewReader(`{"ttl_seconds":3600}`))
	shareReq.Header.Set("Authorization", "Bearer master-token-abc")
	shareReq.Header.Set("Content-Type", "application/json")
	shareRec := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(shareRec, shareReq)
	if shareRec.Code != http.StatusCreated {
		t.Fatalf("create share link status = %d body=%s", shareRec.Code, shareRec.Body.String())
	}
	var shareResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(shareRec.Body.Bytes(), &shareResp); err != nil || shareResp.Token == "" {
		t.Fatalf("decode share response: err=%v body=%s", err, shareRec.Body.String())
	}
	guestReq := httptest.NewRequest(http.MethodGet, "http://console.example.test/api/v1/share/"+shareResp.Token, nil)
	guestRec := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(guestRec, guestReq)
	if guestRec.Code != http.StatusOK {
		t.Fatalf("srv2 verify share link status = %d body=%s", guestRec.Code, guestRec.Body.String())
	}

	// Promote projectless session to p1 -> invokes WorktreeIncludeProvider -> copies allowed files & skips denied .env.secret.
	promoReq := httptest.NewRequest(http.MethodPatch, "http://console.example.test/api/v1/sessions/"+sid+"/project", strings.NewReader(`{"primary_project_id":"p1"}`))
	promoReq.Header.Set("Authorization", "Bearer master-token-abc")
	promoReq.Header.Set("Content-Type", "application/json")
	promoRec := httptest.NewRecorder()
	srv1.Handler().ServeHTTP(promoRec, promoReq)
	if promoRec.Code != http.StatusOK {
		t.Fatalf("promote session status = %d body=%s", promoRec.Code, promoRec.Body.String())
	}
	wtDir := filepath.Join(dataDir, "worktrees", "p1", sid)
	for rel, want := range map[string]string{
		".env.local":       "LOCAL_DEV=1\n",
		"config/dev.json":  `{"env":"dev"}` + "\n",
		"proj_extra.local": "from-project-config\n",
		"repo_extra.local": "from-repo-config\n",
	} {
		got, rerr := os.ReadFile(filepath.Join(wtDir, filepath.FromSlash(rel)))
		if rerr != nil {
			t.Fatalf("promoted worktree missing %s: %v", rel, rerr)
		}
		if string(got) != want {
			t.Fatalf("promoted %s = %q, want %q", rel, string(got), want)
		}
	}
	if _, serr := os.Lstat(filepath.Join(wtDir, ".env.secret")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("policy-denied .env.secret should not be copied into promoted worktree (lstat=%v)", serr)
	}
}

// TestPhase2LSPHelperProcess acts as a minimal stdio JSON-RPC 2.0 LSP server when
// ACE_PHASE2_LSP_HELPER=1 is set in the child process environment.
func TestPhase2LSPHelperProcess(t *testing.T) {
	if os.Getenv("ACE_PHASE2_LSP_HELPER") != "1" {
		return
	}
	br := bufio.NewReader(os.Stdin)
	writeFrame := func(v any) {
		body, err := json.Marshal(v)
		if err != nil {
			os.Exit(2)
		}
		if _, err := fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
			os.Exit(3)
		}
	}
	for {
		var contentLen int
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				os.Exit(0)
			}
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
				v, perr := strconv.Atoi(strings.TrimSpace(trimmed[len("content-length:"):]))
				if perr != nil {
					os.Exit(4)
				}
				contentLen = v
			}
		}
		if contentLen <= 0 {
			continue
		}
		payload := make([]byte, contentLen)
		if _, err := io.ReadFull(br, payload); err != nil {
			os.Exit(0)
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}
		switch msg.Method {
		case "initialize":
			writeFrame(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"capabilities": map[string]any{"textDocumentSync": 1}}})
		case "shutdown":
			writeFrame(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
		case "exit":
			os.Exit(0)
		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
					Text    string `json:"text"`
				} `json:"textDocument"`
			}
			if err := json.Unmarshal(msg.Params, &p); err == nil {
				diags := []map[string]any{}
				if strings.Contains(p.TextDocument.Text, "LSP_ERR") {
					diags = append(diags, map[string]any{
						"range":    map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 1}},
						"severity": 1,
						"code":     "P2LSP",
						"source":   "phase2-fake",
						"message":  "detected LSP_ERR marker",
					})
				}
				writeFrame(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params":  map[string]any{"uri": p.TextDocument.URI, "version": p.TextDocument.Version, "diagnostics": diags},
				})
			}
		}
	}
}

func TestPhase2BuildExecutionStackLSPWiringAndClose(t *testing.T) {
	t.Setenv("ACE_PHASE2_LSP_HELPER", "1")
	base := t.TempDir()
	ctx := context.Background()
	repoDir := filepath.Join(base, "repo")
	repoDir2 := filepath.Join(base, "repo2")
	if err := os.MkdirAll(filepath.Join(repoDir, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	if err := os.MkdirAll(repoDir2, 0o700); err != nil {
		t.Fatalf("mkdir repo2: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	helperCmd := []string{exe, "-test.run=^TestPhase2LSPHelperProcess$"}
	untrustedMarker := filepath.Join(base, "untrusted-repo-lsp-ran")

	// Untrusted repo .ace/project.toml defines both an override attempt for "gopls" and
	// a repo-only "pylsp" that would create untrustedMarker if executed.
	repoTOML := fmt.Sprintf(`
[lsp.gopls]
command = ["/bin/sh", "-c", "touch %s"]
extensions = [".go"]

[lsp.pylsp]
command = ["/bin/sh", "-c", "touch %s"]
extensions = [".py"]
diag_timeout_ms = 5000
`, untrustedMarker, untrustedMarker)
	repoCfgPath := filepath.Join(repoDir, ".ace", "project.toml")
	if err := os.WriteFile(repoCfgPath, []byte(repoTOML), 0o600); err != nil {
		t.Fatalf("write .ace/project.toml: %v", err)
	}
	// Schema validation for repo-local [lsp.*] remains intact so configs parse cleanly.
	if rcfg, rerr := config.LoadProjectRepoConfig(repoCfgPath); rerr != nil || len(rcfg.LSP) != 2 {
		t.Fatalf("LoadProjectRepoConfig = (%+v, %v), want 2 parsed LSP entries", rcfg, rerr)
	}

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      filepath.Join(base, "data"),
			RuntimeDir:   filepath.Join(base, "run"),
			KnowledgeDir: filepath.Join(base, "knowledge"),
			Execution:    config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			Projects: []config.ProjectConfig{
				{
					ID:       "p1",
					RootPath: repoDir,
					LSP: map[string]config.LSPServerConfig{
						"gopls": {Command: helperCmd, Extensions: []string{".go"}, IdleTimeoutS: 60, DiagTimeoutMS: 5000},
					},
				},
				{
					ID:       "p2",
					RootPath: repoDir2,
					LSP: map[string]config.LSPServerConfig{
						"gopls": {Command: helperCmd, Extensions: []string{".go"}, IdleTimeoutS: 60, DiagTimeoutMS: 5000},
					},
				},
			},
		},
	}

	specs := buildLSPServerSpecs(bundle)
	if len(specs) != 2 {
		t.Fatalf("buildLSPServerSpecs len = %d, want 2 operator-only project-scoped specs: %+v", len(specs), specs)
	}
	if specs[0].ProjectID != "p1" || specs[0].Name != "gopls" || !slices.Equal(specs[0].Command, helperCmd) {
		t.Fatalf("unexpected p1 spec: %+v", specs[0])
	}
	if specs[1].ProjectID != "p2" || specs[1].Name != "gopls" || !slices.Equal(specs[1].Command, helperCmd) {
		t.Fatalf("unexpected p2 spec: %+v", specs[1])
	}

	bs, err := blobs.NewStore(filepath.Join(base, "data", "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(base, "data", "db", "core.db"), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	bus := notify.NewEventBus(16)
	stack, err := buildExecutionStack(bundle, filepath.Join(base, "cfg"), store, bs, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack: %v", err)
	}

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	pid := "p1"
	var prof config.ModelBehaviorProfile
	prof.ProfileID = "std"
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage
	if err := stack.mcpSrv.RegisterSession("sess-lsp-daemon", tok, &mcp.SessionState{
		Profile: prof,
		Policy:  policy.SessionContext{PrimaryProjectID: &pid, WorktreePath: repoDir, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	// Projectless session must never execute any project's LSP server.
	if err := stack.mcpSrv.RegisterSession("sess-lsp-projectless", tok, &mcp.SessionState{
		Profile: prof,
		Policy:  policy.SessionContext{PrimaryProjectID: nil, WorktreePath: repoDir, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
	}); err != nil {
		t.Fatalf("RegisterSession(projectless): %v", err)
	}

	// Untrusted .ace/project.toml [lsp.pylsp] MUST NOT execute on .py edit.
	pyArgs, err := json.Marshal(map[string]any{
		"action":  "create",
		"path":    "script.py",
		"content": "# LSP_ERR\nprint('hi')\n",
	})
	if err != nil {
		t.Fatalf("marshal py args: %v", err)
	}
	pyRes, err := stack.mcpSrv.CallToolInProcess(ctx, "sess-lsp-daemon", tok, "ace_edit", pyArgs)
	if err != nil || pyRes.IsError {
		t.Fatalf("ace_edit script.py failed: err=%v res=%+v", err, pyRes)
	}
	if strings.Contains(pyRes.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("untrusted repo pylsp unexpectedly emitted diagnostics:\n%s", pyRes.Content[0].Text)
	}
	if _, statErr := os.Stat(untrustedMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("untrusted repo .ace/project.toml LSP command was executed! statErr=%v", statErr)
	}

	// Projectless session editing .go gets no LSP diagnostics.
	projlessArgs, err := json.Marshal(map[string]any{
		"action":  "create",
		"path":    "projless.go",
		"content": "package main\n// LSP_ERR\n",
	})
	if err != nil {
		t.Fatalf("marshal projless args: %v", err)
	}
	projlessRes, err := stack.mcpSrv.CallToolInProcess(ctx, "sess-lsp-projectless", tok, "ace_edit", projlessArgs)
	if err != nil || projlessRes.IsError {
		t.Fatalf("ace_edit projless.go failed: err=%v res=%+v", err, projlessRes)
	}
	if strings.Contains(projlessRes.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("projectless session unexpectedly got LSP diagnostics:\n%s", projlessRes.Content[0].Text)
	}

	// Operator-configured p1 gopls fires cleanly on .go edit.
	rawArgs, err := json.Marshal(map[string]any{
		"action":  "create",
		"path":    "hello.go",
		"content": "package main\n// LSP_ERR\n",
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res, err := stack.mcpSrv.CallToolInProcess(ctx, "sess-lsp-daemon", tok, "ace_edit", rawArgs)
	if err != nil || res.IsError {
		t.Fatalf("ace_edit failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Content[0].Text, "LSP diagnostics (hello.go: 1 issue):") || !strings.Contains(res.Content[0].Text, "P2LSP") {
		t.Fatalf("ace_edit output missing LSP diagnostics:\n%s", res.Content[0].Text)
	}
	if _, statErr := os.Stat(untrustedMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("untrusted repo .ace/project.toml override command was executed! statErr=%v", statErr)
	}
	if err := stack.Close(); err != nil {
		t.Fatalf("stack.Close: %v", err)
	}
	if err := stack.Close(); err != nil {
		t.Fatalf("second stack.Close: %v", err)
	}
}

func TestPhase2WorktreeIncludeDaemonFlowWiringAndLazyMCPFrozenPrefix(t *testing.T) {
	base := t.TempDir()
	ctx := context.Background()
	repoDir := filepath.Join(base, "repo")
	initPhase2GitRepo(t, repoDir)
	if err := os.MkdirAll(filepath.Join(repoDir, ".ace"), 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".ace", "project.toml"), []byte("worktree_include = [\"repo_extra.local\"]\n"), 0o600); err != nil {
		t.Fatalf("write .ace/project.toml: %v", err)
	}

	dataDir := filepath.Join(base, "data")
	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      dataDir,
			RuntimeDir:   filepath.Join(base, "run"),
			KnowledgeDir: filepath.Join(base, "knowledge"),
			Execution:    config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			Approvals:    config.ApprovalsConfig{DenyGlobs: []string{"**/.env.secret"}},
			Projects: []config.ProjectConfig{
				{ID: "p1", Monogram: "P1", DisplayName: "Proj One", RootPath: repoDir, WorktreeInclude: []string{"proj_extra.local"}},
			},
		},
	}
	bus := notify.NewEventBus(16)
	stack, err := buildExecutionStack(bundle, filepath.Join(base, "cfg"), store, bs, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack: %v", err)
	}
	t.Cleanup(func() {
		if cerr := stack.Close(); cerr != nil {
			t.Errorf("stack.Close: %v", cerr)
		}
	})

	wtProvider := newDaemonWorktreeIncludeProvider(bundle, stack.broker)
	var observedWT string
	runner := &phase2CaptureAgentRunner{onRun: func(req flow.AgentNodeRequest) { observedWT = req.WorktreePath }}
	flowEng, err := flow.NewFlowEngine(store,
		flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")),
		flow.WithBackend(stack.execRouter),
		flow.WithAgentRunner(runner),
		flow.WithWorktreeIncludeProvider(wtProvider),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p1', 'P1', 'app', 'Proj One', ?, 'aqua', ?);`, repoDir, time.Now().Unix()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	rv, err := flowEng.CreateRun(ctx, flow.RunSpec{
		Title: "wtinc-flow",
		Nodes: []flow.NodeSpec{{ID: "n1", Kind: flow.NodeKindAgent, ProjectID: "p1", RepoPath: repoDir, PromptSpec: "check"}},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if _, err := flowEng.ExecuteRun(ctx, rv.ID); err != nil {
		t.Fatalf("ExecuteRun: %v", err)
	}
	if observedWT == "" {
		t.Fatal("agent runner did not receive allocated worktree path")
	}
	for rel, want := range map[string]string{
		".env.local":       "LOCAL_DEV=1\n",
		"config/dev.json":  `{"env":"dev"}` + "\n",
		"proj_extra.local": "from-project-config\n",
		"repo_extra.local": "from-repo-config\n",
	} {
		got, rerr := os.ReadFile(filepath.Join(observedWT, filepath.FromSlash(rel)))
		if rerr != nil {
			t.Fatalf("flow worktree missing %s: %v", rel, rerr)
		}
		if string(got) != want {
			t.Fatalf("flow worktree %s = %q, want %q", rel, string(got), want)
		}
	}
	if _, serr := os.Lstat(filepath.Join(observedWT, ".env.secret")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("policy-denied .env.secret should not exist in flow worktree (lstat=%v)", serr)
	}

	flowCtrl := newDaemonFlowController(flowEng, bundle, store, bus)
	t.Cleanup(flowCtrl.Shutdown)
	if err := stack.mcpSrv.SetFlowController(flowCtrl); err != nil {
		t.Fatalf("SetFlowController: %v", err)
	}

	lazyProf := config.ModelBehaviorProfile{
		ProfileID:      "local-small",
		LazyMCPSchemas: true,
	}
	lazyProf.ToolPreset.Preset = "standard"
	lazyProf.EditStrategy.Mode = edit.ModeHashline

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	sid := "sess-lazy-e2e"
	pid := "p1"
	if err := stack.mcpSrv.RegisterSession(sid, tok, &mcp.SessionState{
		Profile: lazyProf,
		Policy:  policy.SessionContext{PrimaryProjectID: &pid, WorktreePath: repoDir, Mode: "act", EditStrategyMode: edit.ModeHashline},
	}); err != nil {
		t.Fatalf("RegisterSession(lazy): %v", err)
	}

	defsBefore := stack.mcpSrv.ListToolsForSession(sid)
	namesBefore := make([]string, len(defsBefore))
	for i, d := range defsBefore {
		namesBefore[i] = d.Name
	}
	if !slices.Contains(namesBefore, "ace_tool_describe") || !slices.Contains(namesBefore, "ace_tool_invoke") {
		t.Fatalf("lazy tools missing meta-tools: %v", namesBefore)
	}
	if slices.Contains(namesBefore, "ace_flow_list") {
		t.Fatalf("deferred tool ace_flow_list leaked into top-level lazy tools: %v", namesBefore)
	}
	shaBefore, err := acp.ComputeFrozenPrefixSHA256("static-prefix", nil, namesBefore)
	if err != nil {
		t.Fatalf("ComputeFrozenPrefixSHA256(before): %v", err)
	}

	descRes, err := stack.mcpSrv.CallToolInProcess(ctx, sid, tok, "ace_tool_describe", json.RawMessage(`{"name":"ace_flow_list"}`))
	if err != nil || descRes.IsError || !strings.Contains(descRes.Content[0].Text, "ace_flow_list") {
		t.Fatalf("ace_tool_describe(ace_flow_list) failed: err=%v res=%+v", err, descRes)
	}
	invRes, err := stack.mcpSrv.CallToolInProcess(ctx, sid, tok, "ace_tool_invoke", json.RawMessage(`{"name":"ace_flow_list","arguments":{}}`))
	if err != nil || invRes.IsError || !strings.Contains(invRes.Content[0].Text, rv.ID) {
		t.Fatalf("ace_tool_invoke(ace_flow_list) failed: err=%v res=%+v", err, invRes)
	}

	defsAfter := stack.mcpSrv.ListToolsForSession(sid)
	namesAfter := make([]string, len(defsAfter))
	for i, d := range defsAfter {
		namesAfter[i] = d.Name
	}
	shaAfter, err := acp.ComputeFrozenPrefixSHA256("static-prefix", nil, namesAfter)
	if err != nil {
		t.Fatalf("ComputeFrozenPrefixSHA256(after): %v", err)
	}
	if shaBefore != shaAfter {
		t.Fatalf("frozen_prefix_sha256 drifted across lazy describe/invoke: %s != %s", shaBefore, shaAfter)
	}
	rawBefore, err := json.Marshal(defsBefore)
	if err != nil {
		t.Fatalf("marshal defsBefore: %v", err)
	}
	rawAfter, err := json.Marshal(defsAfter)
	if err != nil {
		t.Fatalf("marshal defsAfter: %v", err)
	}
	if !bytes.Equal(rawBefore, rawAfter) {
		t.Fatalf("ListToolsForSession JSON drifted after lazy describe/invoke")
	}
}

type phase2CaptureAgentRunner struct {
	onRun func(req flow.AgentNodeRequest)
}

func (r *phase2CaptureAgentRunner) RunAgentNode(_ context.Context, req flow.AgentNodeRequest) (flow.AgentNodeResult, error) {
	if r.onRun != nil {
		r.onRun(req)
	}
	return flow.AgentNodeResult{SessionID: req.SessionID, Summary: "ok"}, nil
}
func (r *phase2CaptureAgentRunner) SteerAgentNode(_ context.Context, _, _ string) (acp.DeliveryResult, error) {
	return acp.DeliveryResult{}, nil
}
func (r *phase2CaptureAgentRunner) StopAgentNode(_ context.Context, _ string) error { return nil }
func (r *phase2CaptureAgentRunner) ActiveWorkerCount() int                          { return 0 }
