package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/coder/websocket"
)

// newAuthScopeTestServer constructs an isolated parallel-safe test server backed by
// t.TempDir() and a dedicated SQLite DB without calling t.Setenv.
func newAuthScopeTestServer(t *testing.T, mutate func(opts *Options)) (*Server, *httptest.Server, *config.FakeClock, *db.Store, *blobs.Store) {
	t.Helper()
	tmp := t.TempDir()

	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	clock := config.NewFakeClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
	bus := notify.NewEventBus(64)
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:        tmp,
			RuntimeDir:     filepath.Join(tmp, "run"),
			MaxWarmWorkers: 2,
			IdleTTLSec:     60,
			GraceSeconds:   5,
			Execution: config.ExecutionConfig{
				LightConcurrency:   2,
				HeavyConcurrency:   1,
				QueueWaitTimeoutS:  10,
				SyncExecTimeoutS:   10,
				ActivityTimeoutS:   10,
				OffloadCommand:     "offload run",
				OffloadLeaseTTLSec: 60,
				OffloadWoLGraceSec: 10,
			},
			ScheduledJobs: []config.ScheduledJobConfig{
				{
					ID:          "sessions-maint",
					Kind:        "script",
					Schedule:    "40 4 * * *",
					Trigger:     "timer",
					Command:     []string{"ace-ctl", "gc"},
					Description: "GC blobs and rebuild FTS",
					Enabled:     true,
				},
			},
		},
	}

	opts := Options{
		Bundle: bundle,
		Store:  store,
		Blobs:  blobStore,
		Bus:    bus,
		Clock:  clock,
	}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := New(opts)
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
	return srv, ts, clock, store, blobStore
}

type authScopeIPCEnv struct {
	server  *Server
	mcpSrv  *mcp.Server
	acpMgr  *acp.WorkerManager
	repoPF  string
	runDir  string
	ipcSock string
}

// newAuthScopeIPCEnv builds an isolated parallel-safe IPC server environment without
// mutating process environment variables or spawning git subprocesses.
func newAuthScopeIPCEnv(t *testing.T, learning config.LearningConfig) *authScopeIPCEnv {
	t.Helper()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoPF := filepath.Join(tmp, "repos", "pf")
	for _, d := range []string{
		homeDir,
		cfgDir,
		dataDir,
		runDir,
		repoPF,
		filepath.Join(dataDir, "db"),
		filepath.Join(dataDir, "blobs"),
		filepath.Join(dataDir, "knowledge"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	clock := config.NewFakeClock(time.Unix(1750000000, 0).UTC())
	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), blobStore, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	bus := notify.NewEventBus(DefaultStreamBufferSize)
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			ListenAddr:   "127.0.0.1:0",
			DataDir:      dataDir,
			KnowledgeDir: filepath.Join(dataDir, "knowledge"),
			RuntimeDir:   runDir,
			Learning:     learning,
		},
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(cfgDir), policy.WithHomeDir(homeDir))
	mcpSrv := mcp.NewServer(store, blobStore, broker,
		mcp.WithClock(clock),
		mcp.WithKnowledgeDir(bundle.Daemon.KnowledgeDir),
	)
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithClock(clock),
	)
	srv, err := New(Options{
		Bundle:      bundle,
		ConfigDir:   cfgDir,
		Store:       store,
		Blobs:       blobStore,
		Policy:      broker,
		Bus:         bus,
		MCP:         mcpSrv,
		ACP:         acpMgr,
		Clock:       clock,
		FixtureMode: true,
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
	return &authScopeIPCEnv{
		server:  srv,
		mcpSrv:  mcpSrv,
		acpMgr:  acpMgr,
		repoPF:  repoPF,
		runDir:  runDir,
		ipcSock: filepath.Join(runDir, "ipc.sock"),
	}
}

func TestTrustedProxiesOriginCSWSHAndCookieSecureFlag(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-master-secret"

	srv, _, _, store, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.ListenAddr = "127.0.0.1:8080"
		opts.CompatListenAddr = "127.0.0.1:9119"
		opts.TrustedProxies = []string{"10.0.0.0/24", "192.0.2.10"}
	})
	// Invalid TrustedProxies CIDR must fail closed in New.
	if _, err := New(Options{
		Bundle:         config.Bundle{},
		Store:          store,
		TrustedProxies: []string{"not-a-valid-ip"},
	}); err == nil {
		t.Fatal("expected New to reject invalid TrustedProxies entry")
	}
	h := srv.Handler()

	// 1. Untrusted RemoteAddr (198.51.100.7) spoofing X-Forwarded-Proto: https must NOT get Secure cookie
	//    on login or logout, and must NOT pass https:// Origin check against plain HTTP.
	for _, tc := range []struct {
		name       string
		remoteAddr string
		wantSecure bool
	}{
		{name: "untrusted_peer_spoofed_xfp", remoteAddr: "198.51.100.7:54321", wantSecure: false},
		{name: "loopback_not_in_explicit_trusted_list", remoteAddr: "127.0.0.1:54321", wantSecure: false},
		{name: "trusted_cidr_peer", remoteAddr: "10.0.0.42:54321", wantSecure: true},
		{name: "trusted_exact_ip_peer", remoteAddr: "192.0.2.10:54321", wantSecure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/session", strings.NewReader(`{"token":"`+masterTok+`"}`))
			loginReq.RemoteAddr = tc.remoteAddr
			loginReq.Header.Set("Content-Type", "application/json")
			loginReq.Header.Set("X-Forwarded-Proto", "https")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, loginReq)
			if rec.Code != http.StatusOK {
				t.Fatalf("login status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			cookies := rec.Result().Cookies()
			if len(cookies) != 1 || cookies[0].Secure != tc.wantSecure {
				t.Fatalf("login cookie Secure = %v, want %v (cookies=%+v)", cookies, tc.wantSecure, cookies)
			}

			logoutReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/logout", nil)
			logoutReq.RemoteAddr = tc.remoteAddr
			logoutReq.Header.Set("X-Forwarded-Proto", "https")
			lrec := httptest.NewRecorder()
			h.ServeHTTP(lrec, logoutReq)
			if lrec.Code != http.StatusOK {
				t.Fatalf("logout status = %d, want 200", lrec.Code)
			}
			lcookies := lrec.Result().Cookies()
			if len(lcookies) != 1 || lcookies[0].Secure != tc.wantSecure {
				t.Fatalf("logout cookie Secure = %v, want %v (cookies=%+v)", lcookies, tc.wantSecure, lcookies)
			}

			// Origin https://127.0.0.1:8080 with X-Forwarded-Proto: https succeeds ONLY from trusted proxy.
			origReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/sessions", nil)
			origReq.RemoteAddr = tc.remoteAddr
			origReq.Header.Set("Authorization", "Bearer "+masterTok)
			origReq.Header.Set("X-Forwarded-Proto", "https")
			origReq.Header.Set("Origin", "https://127.0.0.1:8080")
			orec := httptest.NewRecorder()
			h.ServeHTTP(orec, origReq)
			wantStatus := http.StatusForbidden
			if tc.wantSecure {
				wantStatus = http.StatusOK
			}
			if orec.Code != wantStatus {
				t.Fatalf("https Origin status = %d, want %d; body=%s", orec.Code, wantStatus, orec.Body.String())
			}
		})
	}

	// 2. When allowed_origins is empty: allow same-origin loopback, reject non-loopback same-host,
	//    reject cross-scheme, and reject cross-origin.
	originCases := []struct {
		name       string
		host       string
		origin     string
		wantStatus int
	}{
		{name: "same_origin_loopback_ip", host: "127.0.0.1:8080", origin: "http://127.0.0.1:8080", wantStatus: http.StatusOK},
		{name: "same_origin_localhost", host: "localhost:8080", origin: "http://localhost:8080", wantStatus: http.StatusOK},
		{name: "cross_scheme_loopback_rejected", host: "127.0.0.1:8080", origin: "https://127.0.0.1:8080", wantStatus: http.StatusForbidden},
		{name: "non_loopback_same_host_rejected", host: "192.0.2.50:8080", origin: "http://192.0.2.50:8080", wantStatus: http.StatusForbidden},
		{name: "non_loopback_hostname_rejected", host: "app.example.test:8080", origin: "http://app.example.test:8080", wantStatus: http.StatusForbidden},
		{name: "cross_origin_rejected", host: "127.0.0.1:8080", origin: "http://evil.example.test", wantStatus: http.StatusForbidden},
	}
	for _, tc := range originCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/api/v1/sessions", nil)
			req.RemoteAddr = "198.51.100.9:4444"
			req.Header.Set("Authorization", "Bearer "+masterTok)
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("origin=%q host=%q status=%d want %d; body=%s", tc.origin, tc.host, rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	// 3. WebSocket /api/v1/stream rejects cross-scheme Origin even when X-Forwarded-Proto: https is spoofed.
	wsSrv, wsTS, _, _, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.TrustedProxies = []string{} // trust no proxies at all
	})
	_ = wsSrv
	wsURL := "ws" + strings.TrimPrefix(wsTS.URL, "http") + "/api/v1/stream?after_seq=0"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	spoofOrigin := "https" + strings.TrimPrefix(wsTS.URL, "http")
	badConn, badResp, werr := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization":     []string{"Bearer " + masterTok},
			"Origin":            []string{spoofOrigin},
			"X-Forwarded-Proto": []string{"https"},
		},
	})
	if werr == nil {
		if cerr := badConn.CloseNow(); cerr != nil {
			t.Errorf("close unexpected badConn: %v", cerr)
		}
		t.Fatal("expected WS dial with spoofed X-Forwarded-Proto and https Origin to fail")
	}
	if badResp != nil {
		if badResp.Body != nil {
			if cerr := badResp.Body.Close(); cerr != nil {
				t.Errorf("close badResp body: %v", cerr)
			}
		}
		if badResp.StatusCode != http.StatusForbidden {
			t.Fatalf("spoofed WS status = %d, want 403", badResp.StatusCode)
		}
	}
}

func TestScopedAPITokensNarrowingEnforcementAndZeroSideEffects(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-master-token"
	var taskRunCount atomic.Int32
	srv, ts, clk, store, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.Bundle.Daemon.ScheduledJobs = []config.ScheduledJobConfig{
			{ID: "job-ops", Kind: "command", Command: []string{"/bin/true"}, Enabled: true},
		}
		opts.TaskRunner = func(context.Context, config.ScheduledJobConfig) (int, string, error) {
			taskRunCount.Add(1)
			return 0, "ok", nil
		}
	})
	client := ts.Client()
	ctx := context.Background()

	// Seed a session in locked/needs_attention state so unlock & steer endpoints are exercisable.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, primary_project_id, linked_project_ids, title, source, worktree_path,
			engine_id, model_id, behavior_profile_id, attention_state, consecutive_gate_failures, updated_at
		) VALUES ('s-mobile-1', NULL, '[]', 'Mobile Session', 'interactive', ?, 'fake', 'fake-model', 'default', 'locked', 3, ?);`,
		t.TempDir(), clk.Now().Unix(),
	); err != nil {
		t.Fatalf("seed s-mobile-1: %v", err)
	}

	doReq := func(method, path, bearer, body string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req %s %s: %v", method, path, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close %s %s: read=%v close=%v", method, path, rerr, cerr)
		}
		return resp.StatusCode, raw
	}

	// 1. Master mints a mobile viewer/unlock/steer token.
	st, raw := doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		`{"name":"mobile-ctrl","scopes":["session:read","session:unlock","session:steer"],"ttl_seconds":300}`)
	if st != http.StatusCreated {
		t.Fatalf("mint mobile token status = %d, want 201; body=%s", st, string(raw))
	}
	var mobileResp struct {
		ID     string   `json:"id"`
		Token  string   `json:"token"`
		Scopes []string `json:"scopes"`
	}
	if err := json.Unmarshal(raw, &mobileResp); err != nil || mobileResp.Token == "" || mobileResp.ID == "" {
		t.Fatalf("decode mobile token resp: err=%v resp=%+v", err, mobileResp)
	}

	// 2. GET /api/v1/auth/tokens (master only) must list metadata without raw token or hash.
	st, raw = doReq(http.MethodGet, "/api/v1/auth/tokens", masterTok, "")
	if st != http.StatusOK {
		t.Fatalf("list tokens master status = %d, want 200; body=%s", st, string(raw))
	}
	if strings.Contains(string(raw), mobileResp.Token) || strings.Contains(string(raw), hashTokenSHA256Hex(mobileResp.Token)) {
		t.Fatalf("GET /api/v1/auth/tokens leaked secret token or hash: %s", string(raw))
	}
	// Non-admin token cannot list or revoke tokens.
	if st, _ = doReq(http.MethodGet, "/api/v1/auth/tokens", mobileResp.Token, ""); st != http.StatusForbidden {
		t.Fatalf("list tokens mobile status = %d, want 403", st)
	}
	if st, _ = doReq(http.MethodDelete, "/api/v1/auth/tokens/"+mobileResp.ID, mobileResp.Token, ""); st != http.StatusForbidden {
		t.Fatalf("delete token mobile status = %d, want 403", st)
	}

	// 3. POST /api/v1/auth/tokens requires ScopeAdmin (or master token): non-admin tokens
	//    (session:read/unlock/steer, session:write, session:read) MUST fail with 403 insufficient_scope
	//    and 0 DB rows written (S9), even when requesting a narrower scope subset!
	countTokens := func() int {
		t.Helper()
		var n int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens;`).Scan(&n); err != nil {
			t.Fatalf("count api_tokens: %v", err)
		}
		return n
	}
	// Also mint a non-admin session:write token to verify it cannot mint tokens either.
	st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		`{"name":"writer-nonadmin","scopes":["session:read","session:write"],"ttl_seconds":300}`)
	if st != http.StatusCreated {
		t.Fatalf("mint writer token status = %d, want 201; body=%s", st, string(raw))
	}
	var writerResp struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &writerResp); err != nil || writerResp.Token == "" {
		t.Fatalf("decode writer token: err=%v raw=%s", err, string(raw))
	}

	beforeCount := countTokens()
	for _, tc := range []struct {
		name   string
		bearer string
		body   string
	}{
		{"mobile_narrow_read", mobileResp.Token, `{"name":"child-read","scopes":["session:read"]}`},
		{"mobile_escalate_config", mobileResp.Token, `{"name":"escalate","scopes":["session:read","config:write"]}`},
		{"mobile_escalate_admin", mobileResp.Token, `{"name":"escalate-admin","scopes":["admin"]}`},
		{"writer_narrow_read", writerResp.Token, `{"name":"writer-child","scopes":["session:read"]}`},
	} {
		st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", tc.bearer, tc.body)
		if st != http.StatusForbidden || !strings.Contains(string(raw), `"insufficient_scope"`) {
			t.Fatalf("non-admin mint %s status = %d, want 403 insufficient_scope; body=%s", tc.name, st, string(raw))
		}
	}
	if got := countTokens(); got != beforeCount {
		t.Fatalf("S9 violation: rejected non-admin token mints wrote rows (before=%d after=%d)", beforeCount, got)
	}

	// Admin-scoped token with bounded 300s expiry CAN mint narrower child tokens, inherits expiry cap,
	// rejects expiry escalation (403 expiry_escalation), and rejects global scopes on session-bound tokens (400).
	st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		`{"name":"bounded-admin","scopes":["admin"],"ttl_seconds":300}`)
	if st != http.StatusCreated {
		t.Fatalf("mint bounded admin token status = %d, want 201; body=%s", st, string(raw))
	}
	var adminResp struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &adminResp); err != nil || adminResp.Token == "" {
		t.Fatalf("decode admin token: err=%v raw=%s", err, string(raw))
	}

	beforeAdminReject := countTokens()
	st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", adminResp.Token,
		`{"name":"too-long","scopes":["session:read"],"ttl_seconds":600}`)
	if st != http.StatusForbidden || !strings.Contains(string(raw), `"expiry_escalation"`) {
		t.Fatalf("admin expiry escalation status = %d, want 403 expiry_escalation; body=%s", st, string(raw))
	}
	st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", adminResp.Token,
		`{"name":"bad-sess-global","scopes":["admin"],"session_id":"s-mobile-1"}`)
	if st != http.StatusBadRequest || !strings.Contains(string(raw), `"bad_request"`) {
		t.Fatalf("admin global scope on session-bound token status = %d, want 400 bad_request; body=%s", st, string(raw))
	}
	if got := countTokens(); got != beforeAdminReject {
		t.Fatalf("S9 violation: rejected admin mints wrote rows (before=%d after=%d)", beforeAdminReject, got)
	}

	st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", adminResp.Token,
		`{"name":"read-only-child","scopes":["session:read"]}`)
	if st != http.StatusCreated {
		t.Fatalf("admin narrowing mint status = %d, want 201; body=%s", st, string(raw))
	}
	var childResp struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &childResp); err != nil || childResp.Token == "" {
		t.Fatalf("decode child token: err=%v raw=%s", err, string(raw))
	}
	// Read-only child token also cannot mint tokens (403 insufficient_scope, 0 rows written).
	beforeChildReject := countTokens()
	if st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", childResp.Token,
		`{"name":"grandchild","scopes":["session:read"]}`); st != http.StatusForbidden || !strings.Contains(string(raw), `"insufficient_scope"`) {
		t.Fatalf("read-only child mint status = %d, want 403 insufficient_scope; body=%s", st, string(raw))
	}
	if got := countTokens(); got != beforeChildReject {
		t.Fatalf("S9 violation: rejected read-only child mint wrote rows (before=%d after=%d)", beforeChildReject, got)
	}

	// 4. Mobile token CAN read sessions, unlock, and steer (post message); read-only child CANNOT unlock.
	if st, raw = doReq(http.MethodGet, "/api/v1/sessions", mobileResp.Token, ""); st != http.StatusOK {
		t.Fatalf("mobile GET sessions status = %d, want 200; body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/sessions/s-mobile-1/unlock", mobileResp.Token, `{"guidance":"retry cleanly"}`); st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("mobile POST unlock status = %d, want 200/202; body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/sessions/s-mobile-1/unlock", childResp.Token, `{"guidance":"denied"}`); st != http.StatusForbidden {
		t.Fatalf("read-only POST unlock status = %d, want 403; body=%s", st, string(raw))
	}
	// Steer (messages) passes auth+scope gate for mobile token (returns non-401/non-403; e.g. 200/202/400/503 depending on ACP stub).
	if st, raw = doReq(http.MethodPost, "/api/v1/sessions/s-mobile-1/messages", mobileResp.Token, `{"text":""}`); st == http.StatusUnauthorized || st == http.StatusForbidden {
		t.Fatalf("mobile POST messages was rejected by auth/scope gate: status=%d body=%s", st, string(raw))
	}

	// 5. S9: config/settings, ops, flow, task-run, and session-delete mutations MUST return 403 with 0 side effects!
	settingsBefore, revBefore := srv.CurrentSettings()
	if st, raw = doReq(http.MethodPatch, "/api/v1/settings", mobileResp.Token, `{"ui_language":"ja"}`); st != http.StatusForbidden {
		t.Fatalf("mobile PATCH settings status = %d, want 403; body=%s", st, string(raw))
	}
	settingsAfter, revAfter := srv.CurrentSettings()
	if revAfter != revBefore || settingsAfter.UILanguage != settingsBefore.UILanguage {
		t.Fatalf("S9 violation: rejected PATCH settings mutated state (rev %d->%d)", revBefore, revAfter)
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/ops/gc", mobileResp.Token, `{}`); st != http.StatusForbidden {
		t.Fatalf("mobile POST ops/gc status = %d, want 403; body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/flows", mobileResp.Token, `{"title":"x","nodes":[]}`); st != http.StatusForbidden {
		t.Fatalf("mobile POST flows status = %d, want 403; body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/tasks/job-ops/run", mobileResp.Token, `{}`); st != http.StatusForbidden {
		t.Fatalf("mobile POST tasks/run status = %d, want 403; body=%s", st, string(raw))
	}
	if taskRunCount.Load() != 0 {
		t.Fatalf("S9 violation: rejected tasks/run executed %d times, want 0", taskRunCount.Load())
	}
	if st, raw = doReq(http.MethodDelete, "/api/v1/sessions/s-mobile-1", mobileResp.Token, ""); st != http.StatusForbidden {
		t.Fatalf("mobile DELETE session status = %d, want 403; body=%s", st, string(raw))
	}
	var sessExists int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = 's-mobile-1';`).Scan(&sessExists); err != nil || sessExists != 1 {
		t.Fatalf("S9 violation: rejected DELETE session removed row (exists=%d err=%v)", sessExists, err)
	}

	// 6. Instant revocation & expiry via FakeClock.
	if st, raw = doReq(http.MethodDelete, "/api/v1/auth/tokens/"+mobileResp.ID, masterTok, ""); st != http.StatusOK {
		t.Fatalf("master DELETE token status = %d, want 200; body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodGet, "/api/v1/sessions", mobileResp.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401; body=%s", st, string(raw))
	}
	// Child inherited parent's 300s expiry: still works before expiry, fails with 401 after 300s.
	if st, raw = doReq(http.MethodGet, "/api/v1/sessions", childResp.Token, ""); st != http.StatusOK {
		t.Fatalf("child token before expiry status = %d, want 200; body=%s", st, string(raw))
	}
	clk.Advance(300 * time.Second)
	if st, raw = doReq(http.MethodGet, "/api/v1/sessions", childResp.Token, ""); st != http.StatusUnauthorized {
		t.Fatalf("child token after expiry status = %d, want 401; body=%s", st, string(raw))
	}
}

func TestSingleUseWSTicketsReplayExpiryScopeAndSessionFilter(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-ws-master"
	srv, ts, clk, store, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
	})
	client := ts.Client()
	ctx := context.Background()

	for _, sid := range []string{"s-ws-1", "s-ws-2"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, primary_project_id, linked_project_ids, title, source, worktree_path,
				engine_id, model_id, behavior_profile_id, attention_state, updated_at
			) VALUES (?, NULL, '[]', ?, 'interactive', ?, 'fake', 'fake-model', 'default', 'idle', ?);`,
			sid, "Session "+sid, t.TempDir(), clk.Now().Unix(),
		); err != nil {
			t.Fatalf("seed %s: %v", sid, err)
		}
		if _, err := srv.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sid,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: "hello from " + sid,
		}); err != nil {
			t.Fatalf("record event %s: %v", sid, err)
		}
	}

	mintTicket := func(bearer, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/ws-ticket", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new ws-ticket req: %v", err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do ws-ticket: %v", err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close ws-ticket: %v %v", rerr, cerr)
		}
		var out struct {
			Ticket string `json:"ticket"`
		}
		if resp.StatusCode == http.StatusCreated {
			if jerr := json.Unmarshal(raw, &out); jerr != nil {
				t.Fatalf("decode ws-ticket json: %v (raw=%s)", jerr, string(raw))
			}
		}
		return resp.StatusCode, out.Ticket
	}

	// Unauthenticated ws-ticket request -> 401.
	if st, _ := mintTicket("", ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ws-ticket status = %d, want 401", st)
	}

	// Mint session-scoped ticket for s-ws-1.
	st, ticket1 := mintTicket(masterTok, `{"session_id":"s-ws-1"}`)
	if st != http.StatusCreated || ticket1 == "" {
		t.Fatalf("mint ticket1 status=%d ticket=%q", st, ticket1)
	}

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream"
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Concurrent single-use race: 2 dialers racing on the exact same ticket -> at most 1 succeeds!
	var wg sync.WaitGroup
	var okCount, rejectCount atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, resp, derr := websocket.Dial(dialCtx, wsBase+"?after_seq=0&ticket="+ticket1, nil)
			if derr == nil {
				okCount.Add(1)
				// Read first frame and verify it belongs strictly to s-ws-1 (never s-ws-2).
				_, data, rerr := c.Read(dialCtx)
				if rerr == nil {
					var f streamEventFrame
					if jerr := json.Unmarshal(data, &f); jerr == nil && f.SessionID != "s-ws-1" {
						t.Errorf("session-scoped WS ticket leaked event from %q, want s-ws-1", f.SessionID)
					}
				}
				if cerr := c.Close(websocket.StatusNormalClosure, "done"); cerr != nil && !isBenignDisconnectErr(cerr) {
					t.Errorf("close ws: %v", cerr)
				}
				return
			}
			if resp != nil {
				if resp.Body != nil {
					if cerr := resp.Body.Close(); cerr != nil {
						t.Errorf("close ws resp body: %v", cerr)
					}
				}
				if resp.StatusCode == http.StatusUnauthorized {
					rejectCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || rejectCount.Load() != 1 {
		t.Fatalf("single-use race counts: ok=%d reject401=%d, want (1, 1)", okCount.Load(), rejectCount.Load())
	}

	// Expired ticket via FakeClock -> 401.
	st, expTicket := mintTicket(masterTok, "")
	if st != http.StatusCreated || expTicket == "" {
		t.Fatalf("mint expTicket status=%d", st)
	}
	clk.Advance(DefaultWSTicketTTL)
	c, resp, derr := websocket.Dial(dialCtx, wsBase+"?after_seq=0&ticket="+expTicket, nil)
	if derr == nil {
		if cerr := c.CloseNow(); cerr != nil {
			t.Errorf("close unexpected expired conn: %v", cerr)
		}
		t.Fatal("expected expired WS ticket to fail")
	}
	if resp != nil {
		if resp.Body != nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Errorf("close expired resp body: %v", cerr)
			}
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expired WS ticket status = %d, want 401", resp.StatusCode)
		}
	}

	// Ticket minted by config:write-only token (missing session:read) -> 403 on /api/v1/stream!
	tokReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/tokens",
		strings.NewReader(`{"name":"cfg-only","scopes":["config:write"]}`))
	if err != nil {
		t.Fatalf("new cfg-only req: %v", err)
	}
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.Header.Set("Authorization", "Bearer "+masterTok)
	tokResp, err := client.Do(tokReq)
	if err != nil {
		t.Fatalf("do cfg-only req: %v", err)
	}
	var cfgTok struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&cfgTok); err != nil {
		t.Fatalf("decode cfg-only token: %v", err)
	}
	if err := tokResp.Body.Close(); err != nil {
		t.Fatalf("close cfg-only resp: %v", err)
	}
	st, cfgTicket := mintTicket(cfgTok.Token, "")
	if st != http.StatusCreated || cfgTicket == "" {
		t.Fatalf("mint cfgTicket status=%d", st)
	}
	c, resp, derr = websocket.Dial(dialCtx, wsBase+"?after_seq=0&ticket="+cfgTicket, nil)
	if derr == nil {
		if cerr := c.CloseNow(); cerr != nil {
			t.Errorf("close unexpected unscoped conn: %v", cerr)
		}
		t.Fatal("expected WS ticket without session:read to fail with 403")
	}
	if resp != nil {
		if resp.Body != nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Errorf("close unscoped resp body: %v", cerr)
			}
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("WS ticket missing session:read status = %d, want 403", resp.StatusCode)
		}
	}
}

func TestIPCSessionBindingRejectsCrossSessionMismatchWithZeroSideEffects(t *testing.T) {
	t.Parallel()
	lcfg := config.DefaultLearningConfig()
	lcfg.StopVerifyNudgeEnabled = true
	env := newAuthScopeIPCEnv(t, lcfg)
	ipcHandler := env.server.IPCHandler()

	const (
		sid1 = "ipc-bind-s1"
		sid2 = "ipc-bind-s2"
	)
	tok1, _, err := env.server.getOrCreateIPCToken(sid1)
	if err != nil {
		t.Fatalf("getOrCreateIPCToken(%s): %v", sid1, err)
	}
	tok2, _, err := env.server.getOrCreateIPCToken(sid2)
	if err != nil {
		t.Fatalf("getOrCreateIPCToken(%s): %v", sid2, err)
	}

	for _, pair := range []struct {
		sid, tok string
	}{
		{sid1, tok1},
		{sid2, tok2},
	} {
		if err := env.mcpSrv.RegisterSession(pair.sid, pair.tok, &mcp.SessionState{
			Policy: policy.SessionContext{SessionID: pair.sid, WorktreePath: env.repoPF, Mode: "act", EditStrategyMode: "fuzzy_4stage"},
		}); err != nil {
			t.Fatalf("mcp RegisterSession(%s): %v", pair.sid, err)
		}
		if err := env.acpMgr.RegisterSession(acp.SessionConfig{
			SessionID:    pair.sid,
			WorktreePath: env.repoPF,
			IPCSock:      env.ipcSock,
			IPCToken:     pair.tok,
			RuntimeDir:   env.runDir,
			Mode:         "act",
			PolicyContext: policy.SessionContext{
				SessionID:        pair.sid,
				WorktreePath:     env.repoPF,
				Mode:             "act",
				EditStrategyMode: "fuzzy_4stage",
			},
		}); err != nil {
			t.Fatalf("acp RegisterSession(%s): %v", pair.sid, err)
		}
	}
	// Arm stop-check nudge on sid2 so we can verify cross-session stop-check does not consume it (S9).
	env.acpMgr.RecordEditedPath(sid2, "app.go")
	env.acpMgr.SetLastToolFailed(sid2, true)

	callIPC := func(path, headerSID, bearer, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://unix"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if headerSID != "" {
			req.Header.Set("X-Ace-Session-ID", headerSID)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		ipcHandler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Cross-session header/query/body attempts using tok1 (bound to sid1) targeting sid2 -> 403 on ALL 4 IPC paths!
	crossCases := []struct {
		name      string
		path      string
		headerSID string
		body      string
	}{
		{name: "mcp_header_mismatch", path: "/internal/ipc/mcp", headerSID: sid2, body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{name: "mcp_query_mismatch", path: "/internal/ipc/mcp?session_id=" + sid2, headerSID: "", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{name: "mcp_body_args_mismatch", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ace_fact_append","arguments":{"session_id":"` + sid2 + `","text":"x"}}}`},
		{name: "mcp_tool_invoke_nested_session_id_mismatch", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ace_tool_invoke","arguments":{"tool":"ace_fact_append","arguments":{"session_id":"` + sid2 + `","text":"nested"}}}}`},
		{name: "mcp_tool_invoke_nested_camel_sessionId_mismatch", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ace_tool_invoke","arguments":{"tool":"ace_fact_append","arguments":{"sessionId":"` + sid2 + `"}}}}`},
		{name: "mcp_tool_invoke_slice_nested_session_id_mismatch", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"ace_tool_invoke","arguments":{"calls":[{"arguments":{"session_id":"` + sid2 + `"}}]}}}`},
		{name: "mcp_mixed_case_params_arguments_session_id", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":6,"method":"tools/call","Params":{"Arguments":{"Session_Id":"` + sid2 + `"}}}`},
		{name: "mcp_duplicate_keys_mismatched_casing_first_bad", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"arguments":{"Session_Id":"` + sid2 + `","session_id":"` + sid1 + `"}}}`},
		{name: "mcp_duplicate_keys_mismatched_casing_second_bad", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"arguments":{"session_id":"` + sid1 + `","Session_Id":"` + sid2 + `"}}}`},
		{name: "mcp_nested_conversation_id_mismatch", path: "/internal/ipc/mcp", headerSID: sid1, body: `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"arguments":{"nested":{"ConversationId":"` + sid2 + `"}}}}`},
		{name: "pre_tool_use_body_mismatch", path: "/internal/ipc/pre-tool-use", headerSID: sid1, body: `{"session_id":"` + sid2 + `","tool":"ace_shell"}`},
		{name: "steer_drained_body_mismatch", path: "/internal/ipc/steer-drained", headerSID: sid1, body: `{"session_id":"` + sid2 + `","texts":["spoofed steer"]}`},
		{name: "stop_check_body_mismatch", path: "/internal/ipc/stop-check", headerSID: sid1, body: `{"session_id":"` + sid2 + `","termination_reason":"NO_TOOL_CALL"}`},
		{name: "stop_check_mixed_case_conversation_id", path: "/internal/ipc/stop-check", headerSID: sid1, body: `{"Conversation_Id":"` + sid2 + `","termination_reason":"NO_TOOL_CALL"}`},
		{name: "stop_check_duplicate_keys_mismatched_casing", path: "/internal/ipc/stop-check", headerSID: sid1, body: `{"Session_Id":"` + sid2 + `","session_id":"` + sid1 + `","termination_reason":"NO_TOOL_CALL"}`},
	}
	for _, tc := range crossCases {
		t.Run(tc.name, func(t *testing.T) {
			st, raw := callIPC(tc.path, tc.headerSID, tok1, tc.body)
			if st != http.StatusForbidden {
				t.Fatalf("%s status = %d, want 403; body=%s", tc.name, st, raw)
			}
		})
	}

	// 1b. Fail-closed HTTP 400 bad_request on malformed JSON, trailing JSON, or nesting depth > 16 (S9: 0 side effects).
	deepBody := strings.Repeat(`{"a":`, 17) + `{"session_id":"` + sid2 + `"}` + strings.Repeat(`}`, 17)
	badJSONCases := []struct {
		name string
		path string
		body string
	}{
		{"mcp_malformed_json", "/internal/ipc/mcp", `{"jsonrpc":"2.0","params":`},
		{"mcp_trailing_json", "/internal/ipc/mcp", `{"session_id":"` + sid1 + `"}{"session_id":"` + sid2 + `"}`},
		{"mcp_excessive_depth", "/internal/ipc/mcp", deepBody},
		{"stop_check_malformed_json", "/internal/ipc/stop-check", `{"session_id":"` + sid2 + `", broken}`},
		{"stop_check_excessive_depth", "/internal/ipc/stop-check", deepBody},
	}
	for _, tc := range badJSONCases {
		t.Run(tc.name, func(t *testing.T) {
			st, raw := callIPC(tc.path, sid1, tok1, tc.body)
			if st != http.StatusBadRequest || !strings.Contains(raw, `"bad_request"`) {
				t.Fatalf("%s status = %d, want 400 bad_request; body=%s", tc.name, st, raw)
			}
		})
	}

	// 2. S9 verification: sid2's 1-shot stop-check nudge was NOT consumed by the rejected cross-session call,
	//    so calling stop-check with sid2's own tok2 still returns decision="continue"!
	st, raw := callIPC("/internal/ipc/stop-check", sid2, tok2, `{"session_id":"`+sid2+`","termination_reason":"NO_TOOL_CALL"}`)
	if st != http.StatusOK {
		t.Fatalf("valid sid2 stop-check status = %d, want 200; body=%s", st, raw)
	}
	var scResp acp.StopCheckResponse
	if err := json.Unmarshal([]byte(raw), &scResp); err != nil || scResp.Decision != "continue" {
		t.Fatalf("sid2 stop-check resp = %+v (err=%v), want decision=continue (nudge unconsumed)", scResp, err)
	}

	// 3. Same-session calls on all 4 IPC paths with tok1 -> 200 OK.
	for _, okCase := range []struct {
		path string
		body string
	}{
		{"/internal/ipc/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{"/internal/ipc/pre-tool-use", `{"session_id":"` + sid1 + `","tool":"ace_shell"}`},
		{"/internal/ipc/steer-drained", `{"session_id":"` + sid1 + `","texts":["valid steer"]}`},
		{"/internal/ipc/stop-check", `{"session_id":"` + sid1 + `","termination_reason":"NO_TOOL_CALL"}`},
	} {
		st, raw := callIPC(okCase.path, sid1, tok1, okCase.body)
		if st != http.StatusOK {
			t.Fatalf("same-session %s status = %d, want 200; body=%s", okCase.path, st, raw)
		}
	}
}

func TestSignedReadOnlyGuestShareLinksAndBlobIsolation(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-share-master"
	signingKey := []byte("0123456789abcdef0123456789abcdef")

	srv, ts, clk, store, blobStore := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.ShareSigningKey = signingKey
	})
	client := ts.Client()
	ctx := context.Background()
	nowUnix := clk.Now().Unix()

	for _, sid := range []string{"s-share-pub", "s-share-private"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, primary_project_id, linked_project_ids, title, source, worktree_path,
				engine_id, model_id, behavior_profile_id, attention_state, updated_at
			) VALUES (?, NULL, '[]', ?, 'interactive', ?, 'fake', 'fake-model', 'default', 'idle', ?);`,
			sid, "Title "+sid, t.TempDir(), nowUnix,
		); err != nil {
			t.Fatalf("seed %s: %v", sid, err)
		}
	}

	pngMagic := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("fake-png-body-v2")...)
	evPNG, err := blobStore.Put(ctx, bytes.NewReader(pngMagic), "image/png")
	if err != nil {
		t.Fatalf("put evPNG: %v", err)
	}
	if err := store.RecordAttachment(ctx, evPNG, nowUnix); err != nil {
		t.Fatalf("record evPNG: %v", err)
	}
	attData := []byte("session-event-attachment-payload")
	evAtt, err := blobStore.Put(ctx, bytes.NewReader(attData), "text/plain")
	if err != nil {
		t.Fatalf("put evAtt: %v", err)
	}
	if err := store.RecordAttachment(ctx, evAtt, nowUnix); err != nil {
		t.Fatalf("record evAtt: %v", err)
	}
	privBlob, err := blobStore.Put(ctx, strings.NewReader("top-secret-other-session"), "text/plain")
	if err != nil {
		t.Fatalf("put privBlob: %v", err)
	}
	if err := store.RecordAttachment(ctx, privBlob, nowUnix); err != nil {
		t.Fatalf("record privBlob: %v", err)
	}

	metricsData := []byte(`{"viewport_w":1280,"viewport_h":720,"elements":[]}`)
	metricsBlob, err := blobStore.Put(ctx, bytes.NewReader(metricsData), "application/json")
	if err != nil {
		t.Fatalf("put metricsBlob: %v", err)
	}
	if err := store.RecordAttachment(ctx, metricsBlob, nowUnix); err != nil {
		t.Fatalf("record metricsBlob: %v", err)
	}

	manifest := visual.EvidenceManifestV2{
		SchemaVersion:   2,
		BaseSHA:         "aaa111",
		HeadSHA:         "bbb222",
		GateSummaryLine: "visual checks passed",
		Checks: []visual.CheckEvidence{
			{
				CheckName:        "hero",
				CaptureKind:      "playwright",
				Status:           "pass",
				PresentationMode: "diff",
				Captures: []visual.CaptureEvidence{
					{
						Viewport:    "desktop",
						AfterBlob:   "sha256:" + evPNG.SHA256,
						MetricsBlob: "sha256:" + metricsBlob.SHA256,
					},
				},
			},
		},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestRec, err := blobStore.Put(ctx, bytes.NewReader(manifestBytes), "application/json")
	if err != nil {
		t.Fatalf("put manifest: %v", err)
	}
	if err := store.RecordAttachment(ctx, manifestRec, nowUnix); err != nil {
		t.Fatalf("record manifest: %v", err)
	}
	// Also place privBlob in checkpoints.evidence_blob_hashes_json (NOT in EvidenceManifestV2)
	// to prove unverified column hashes cannot expand the share blob allowlist.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO checkpoints (
			session_id, turn_seq, user_prompt_raw, verification_status, visual_manifest_sha256, evidence_blob_hashes_json, created_at
		) VALUES ('s-share-pub', 1, 'verify UI', 'passed', ?, ?, ?);`,
		manifestRec.SHA256, `["`+privBlob.SHA256+`"]`, nowUnix,
	); err != nil {
		t.Fatalf("insert checkpoint: %v", err)
	}
	// Record an event referencing both a non-visual PayloadBlobSHA256 (evAtt) and privBlob's 64-hex hash
	// inside payload_json; NEITHER may become accessible via guest share links.
	evAttSHA := evAtt.SHA256
	mentionedPayload := `{"mentioned_cross_session_blob":"` + privBlob.SHA256 + `"}`
	if _, err := srv.recordAndPublishEvent(ctx, db.EventRecord{
		SessionID:         "s-share-pub",
		TurnSeq:           1,
		Layer:             1,
		Kind:              "assistant_message",
		SummaryText:       "attached report",
		PayloadJSON:       &mentionedPayload,
		PayloadBlobSHA256: &evAttSHA,
	}); err != nil {
		t.Fatalf("record shared event: %v", err)
	}

	doJSON := func(method, path, bearer, body string) (int, []byte, http.Header) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req %s %s: %v", method, path, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, path, err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close %s %s: %v %v", method, path, rerr, cerr)
		}
		return resp.StatusCode, raw, resp.Header
	}
	// 1. Read-only token cannot create share links (403, 0 rows written).
	st, raw, _ := doJSON(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		`{"name":"viewer","scopes":["session:read"]}`)
	if st != http.StatusCreated {
		t.Fatalf("mint viewer token status = %d; body=%s", st, string(raw))
	}
	var viewerTok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &viewerTok); err != nil {
		t.Fatalf("decode viewerTok: %v", err)
	}
	if st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", viewerTok.Token, `{"label":"nope"}`); st != http.StatusForbidden {
		t.Fatalf("viewer create share-link status = %d, want 403; body=%s", st, string(raw))
	}
	if links, err := store.ListShareLinks(ctx, "s-share-pub"); err != nil || len(links) != 0 {
		t.Fatalf("S9 violation: share_links count = %d (err=%v), want 0", len(links), err)
	}

	// 2. Master creates share link with TTL 120s and verifies exact HMAC token format (S1 oracle).
	st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", masterTok,
		`{"label":"Design Review","ttl_seconds":120}`)
	if st != http.StatusCreated {
		t.Fatalf("create share-link status = %d, want 201; body=%s", st, string(raw))
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" || created.Token == "" {
		t.Fatalf("decode share-link response: err=%v out=%+v", err, created)
	}
	dbLink, found, err := store.GetShareLink(ctx, created.ID)
	if err != nil || !found {
		t.Fatalf("GetShareLink(%s): found=%v err=%v", created.ID, found, err)
	}
	mac := hmac.New(sha256.New, signingKey)
	mac.Write([]byte(dbLink.ID + ":" + dbLink.SessionID + ":" + dbLink.SecretHash))
	wantToken := dbLink.ID + "." + hex.EncodeToString(mac.Sum(nil))
	if created.Token != wantToken {
		t.Fatalf("share token = %q, want HMAC oracle %q", created.Token, wantToken)
	}

	// 3. Public GET /api/v1/share/{token} succeeds WITHOUT operator auth, omits worktree_path, includes manifest.
	st, raw, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token, "", "")
	if st != http.StatusOK {
		t.Fatalf("GET share status = %d, want 200; body=%s", st, string(raw))
	}
	if strings.Contains(string(raw), "worktree_path") {
		t.Fatalf("public share projection leaked worktree_path: %s", string(raw))
	}
	var sharedView struct {
		ReadOnly       bool                        `json:"read_only"`
		Session        map[string]any              `json:"session"`
		Events         []eventView                 `json:"events"`
		VisualEvidence []sharedVisualEvidenceEntry `json:"visual_evidence"`
	}
	if err := json.Unmarshal(raw, &sharedView); err != nil {
		t.Fatalf("decode sharedView: %v", err)
	}
	if !sharedView.ReadOnly || sharedView.Session["id"] != "s-share-pub" || len(sharedView.Events) != 1 || len(sharedView.VisualEvidence) != 1 {
		t.Fatalf("unexpected sharedView: %+v", sharedView)
	}

	// 4. Mutating method on public share endpoint MUST be rejected without operator auth.
	if st, _, _ = doJSON(http.MethodPost, "/api/v1/share/"+created.Token, "", `{}`); st != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/share/{token} status = %d, want 401", st)
	}

	// 5. Public blob endpoint serves ONLY EvidenceManifestV2 artifacts (screenshot PNG, metrics JSON, manifest JSON),
	//    and rejects non-visual event attachments, 64-hex hashes in payload_json, and unreferenced blobs with 404!
	st, body, hdr := doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+evPNG.SHA256, "", "")
	if st != http.StatusOK || !bytes.Equal(body, pngMagic) || hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("GET share manifest PNG: status=%d len=%d nosniff=%q", st, len(body), hdr.Get("X-Content-Type-Options"))
	}
	st, body, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+metricsBlob.SHA256, "", "")
	if st != http.StatusOK || !bytes.Equal(body, metricsData) {
		t.Fatalf("GET share manifest metrics blob: status=%d body=%q", st, string(body))
	}
	st, body, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+manifestRec.SHA256, "", "")
	if st != http.StatusOK || !bytes.Equal(body, manifestBytes) {
		t.Fatalf("GET share manifest JSON blob: status=%d len=%d", st, len(body))
	}
	st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+evAtt.SHA256, "", "")
	if st != http.StatusNotFound {
		t.Fatalf("GET non-visual event attachment blob via share link status = %d, want 404", st)
	}
	st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+privBlob.SHA256, "", "")
	if st != http.StatusNotFound {
		t.Fatalf("GET cross-session blob mentioned in payload_json/evidence_blob_hashes_json status = %d, want 404", st)
	}

	// 6. Tampered HMAC signature -> 401.
	tampered := created.Token[:len(created.Token)-1] + "0"
	if tampered == created.Token {
		tampered = created.Token[:len(created.Token)-1] + "1"
	}
	if st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+tampered, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("tampered share token status = %d, want 401", st)
	}

	// 7. Instant revocation via DELETE immediately rejects both session projection and blob endpoints.
	if st, _, _ = doJSON(http.MethodDelete, "/api/v1/sessions/s-share-pub/share-links/"+created.ID, masterTok, ""); st != http.StatusOK {
		t.Fatalf("DELETE share-link status = %d, want 200", st)
	}
	if st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked share link status = %d, want 401", st)
	}
	if st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+created.Token+"/blobs/"+evPNG.SHA256, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked share link blob status = %d, want 401", st)
	}

	// 8. Expiry check via FakeClock (create a second link with 60s TTL, advance clock 60s -> 401).
	st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", masterTok, `{"ttl_seconds":60}`)
	if st != http.StatusCreated {
		t.Fatalf("create second share-link status = %d", st)
	}
	var expLink struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &expLink); err != nil {
		t.Fatalf("decode expLink: %v", err)
	}
	if st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+expLink.Token, "", ""); st != http.StatusOK {
		t.Fatalf("expLink before TTL status = %d, want 200", st)
	}
	clk.Advance(60 * time.Second)
	if st, _, _ = doJSON(http.MethodGet, "/api/v1/share/"+expLink.Token, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("expLink after TTL status = %d, want 401", st)
	}

	// 9. Share-link TTL overflow & boundary validation (S3/S9: 0 rows written on rejection).
	beforeLinks, err := store.ListShareLinks(ctx, "s-share-pub")
	if err != nil {
		t.Fatalf("ListShareLinks before overflow: %v", err)
	}
	for _, badTTL := range []int64{0, -1, maxTokenOrShareTTLSeconds + 1, math.MaxInt64} {
		body := fmt.Sprintf(`{"label":"bad-ttl","ttl_seconds":%d}`, badTTL)
		if st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", masterTok, body); st != http.StatusBadRequest {
			t.Fatalf("share-link ttl_seconds=%d status = %d, want 400; body=%s", badTTL, st, string(raw))
		}
	}
	afterLinks, err := store.ListShareLinks(ctx, "s-share-pub")
	if err != nil || len(afterLinks) != len(beforeLinks) {
		t.Fatalf("S9 violation: rejected share-link TTL wrote rows (before=%d after=%d err=%v)", len(beforeLinks), len(afterLinks), err)
	}
	maxTTLBody := fmt.Sprintf(`{"label":"max-ttl","ttl_seconds":%d}`, maxTokenOrShareTTLSeconds)
	if st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", masterTok, maxTTLBody); st != http.StatusCreated {
		t.Fatalf("share-link boundary max TTL status = %d, want 201; body=%s", st, string(raw))
	}

	// 10. Expiring principal cap in handleCreateShareLink: omitted expiry clamps to caller ExpiresAt,
	//     and requesting expiry > caller ExpiresAt fails closed with 403 expiry_escalation (0 rows inserted, S9).
	st, raw, _ = doJSON(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		`{"name":"expiring-sharer","scopes":["session:read","session:write"],"ttl_seconds":300}`)
	if st != http.StatusCreated {
		t.Fatalf("mint expiring-sharer status = %d; body=%s", st, string(raw))
	}
	var expiringSharer struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &expiringSharer); err != nil || expiringSharer.Token == "" || expiringSharer.ExpiresAt == 0 {
		t.Fatalf("decode expiringSharer: err=%v out=%+v", err, expiringSharer)
	}
	// Omitted expiry defaults/clamps to caller's ExpiresAt.
	st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", expiringSharer.Token, `{"label":"clamped"}`)
	if st != http.StatusCreated {
		t.Fatalf("create clamped share-link status = %d, want 201; body=%s", st, string(raw))
	}
	var clampedLink struct {
		ID        string `json:"id"`
		Token     string `json:"token"`
		ExpiresAt *int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &clampedLink); err != nil || clampedLink.ExpiresAt == nil || *clampedLink.ExpiresAt != expiringSharer.ExpiresAt {
		t.Fatalf("clamped share-link expires_at = %v (err=%v), want %d", clampedLink.ExpiresAt, err, expiringSharer.ExpiresAt)
	}
	// Explicit expiry > caller ExpiresAt (both via ttl_seconds and expires_at) -> 403 expiry_escalation, 0 rows inserted.
	beforeEscLinks, err := store.ListShareLinks(ctx, "s-share-pub")
	if err != nil {
		t.Fatalf("ListShareLinks before escalation: %v", err)
	}
	for _, escBody := range []string{
		`{"label":"too-long-ttl","ttl_seconds":301}`,
		fmt.Sprintf(`{"label":"too-long-ts","expires_at":%d}`, expiringSharer.ExpiresAt+1),
	} {
		st, raw, _ = doJSON(http.MethodPost, "/api/v1/sessions/s-share-pub/share-links", expiringSharer.Token, escBody)
		if st != http.StatusForbidden || !strings.Contains(string(raw), `"expiry_escalation"`) {
			t.Fatalf("share-link expiry escalation (%s) status = %d, want 403 expiry_escalation; body=%s", escBody, st, string(raw))
		}
	}
	afterEscLinks, err := store.ListShareLinks(ctx, "s-share-pub")
	if err != nil || len(afterEscLinks) != len(beforeEscLinks) {
		t.Fatalf("S9 violation: rejected share-link expiry escalation wrote rows (before=%d after=%d err=%v)", len(beforeEscLinks), len(afterEscLinks), err)
	}

	// 11. External-link browser navigation to GET /api/v1/share/* with Sec-Fetch-Site: cross-site + empty Origin
	//     succeeds (200), while non-share API routes still return 403 csrf_rejected, and disallowed Origin returns 403.
	doBrowserReq := func(method, reqPath, secFetchSite, origin, bearer string) (int, []byte) {
		t.Helper()
		req, rerr := http.NewRequest(method, ts.URL+reqPath, nil)
		if rerr != nil {
			t.Fatalf("new req %s %s: %v", method, reqPath, rerr)
		}
		if secFetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", secFetchSite)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			t.Fatalf("do %s %s: %v", method, reqPath, derr)
		}
		b, rdErr := io.ReadAll(resp.Body)
		cErr := resp.Body.Close()
		if rdErr != nil || cErr != nil {
			t.Fatalf("read/close %s %s: %v %v", method, reqPath, rdErr, cErr)
		}
		return resp.StatusCode, b
	}
	if st, raw = doBrowserReq(http.MethodGet, "/api/v1/share/"+clampedLink.Token, "cross-site", "", ""); st != http.StatusOK {
		t.Fatalf("GET share with Sec-Fetch-Site=cross-site + empty Origin status = %d, want 200; body=%s", st, string(raw))
	}
	if st, raw = doBrowserReq(http.MethodGet, "/api/v1/share/"+clampedLink.Token+"/blobs/"+evPNG.SHA256, "cross-site", "", ""); st != http.StatusOK {
		t.Fatalf("GET share blob with Sec-Fetch-Site=cross-site + empty Origin status = %d, want 200; body=%s", st, string(raw))
	}
	if st, raw = doBrowserReq(http.MethodGet, "/api/v1/sessions", "cross-site", "", masterTok); st != http.StatusForbidden || !strings.Contains(string(raw), `"csrf_rejected"`) {
		t.Fatalf("non-share GET /api/v1/sessions with Sec-Fetch-Site=cross-site status = %d, want 403 csrf_rejected; body=%s", st, string(raw))
	}
	if st, raw = doBrowserReq(http.MethodGet, "/api/v1/share/"+clampedLink.Token, "cross-site", "https://evil.example.test", ""); st != http.StatusForbidden {
		t.Fatalf("GET share with cross-site + disallowed Origin status = %d, want 403; body=%s", st, string(raw))
	}
	if st, raw = doBrowserReq(http.MethodGet, "/api/v1/share/"+clampedLink.Token, "", "https://evil.example.test", ""); st != http.StatusForbidden || !strings.Contains(string(raw), `"origin_rejected"`) {
		t.Fatalf("GET share with disallowed Origin status = %d, want 403 origin_rejected; body=%s", st, string(raw))
	}
}

func TestSessionScopedAPITokenFailClosedIsolationAndGlobalScopeRejection(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-iso-master"
	srv, ts, clk, store, blobStore := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
	})
	client := ts.Client()
	ctx := context.Background()
	nowUnix := clk.Now().Unix()

	for _, sid := range []string{"s-iso-1", "s-iso-2"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, primary_project_id, linked_project_ids, title, source, worktree_path,
				engine_id, model_id, behavior_profile_id, attention_state, updated_at
			) VALUES (?, NULL, '[]', ?, 'interactive', ?, 'fake', 'fake-model', 'default', 'idle', ?);`,
			sid, "Iso "+sid, t.TempDir(), nowUnix,
		); err != nil {
			t.Fatalf("seed %s: %v", sid, err)
		}
		if _, err := srv.recordAndPublishEvent(ctx, db.EventRecord{
			SessionID:   sid,
			TurnSeq:     1,
			Layer:       1,
			Kind:        "assistant_message",
			SummaryText: "msg-" + sid,
		}); err != nil {
			t.Fatalf("seed event %s: %v", sid, err)
		}
	}
	blobRec, err := blobStore.Put(ctx, strings.NewReader("secret blob"), "text/plain")
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	if err := store.RecordAttachment(ctx, blobRec, nowUnix); err != nil {
		t.Fatalf("record blob: %v", err)
	}

	doReq := func(method, reqPath, bearer, body string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, rerr := http.NewRequest(method, ts.URL+reqPath, rdr)
		if rerr != nil {
			t.Fatalf("new req %s %s: %v", method, reqPath, rerr)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			t.Fatalf("do %s %s: %v", method, reqPath, derr)
		}
		raw, rdErr := io.ReadAll(resp.Body)
		cErr := resp.Body.Close()
		if rdErr != nil || cErr != nil {
			t.Fatalf("read/close %s %s: %v %v", method, reqPath, rdErr, cErr)
		}
		return resp.StatusCode, raw
	}

	countTokens := func() int {
		t.Helper()
		var n int
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens;`).Scan(&n); qerr != nil {
			t.Fatalf("count api_tokens: %v", qerr)
		}
		return n
	}

	// 1. Reject global-only scopes on session-bound token creation with 400 bad_request (S9: 0 rows written).
	for _, gScope := range []string{ScopeAdmin, ScopeConfigWrite, ScopeOpsWrite, ScopeFlowWrite} {
		st, raw := doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
			fmt.Sprintf(`{"name":"bad-sess-tok","scopes":["session:read",%q],"session_id":"s-iso-1"}`, gScope))
		if st != http.StatusBadRequest || !strings.Contains(string(raw), `"bad_request"`) {
			t.Fatalf("session-bound global scope %q: status=%d body=%s, want 400 bad_request", gScope, st, string(raw))
		}
	}
	// Reject TTL overflow and non-positive TTLs on API token creation with 400 bad_request.
	for _, badTTL := range []int64{0, -5, maxTokenOrShareTTLSeconds + 1, math.MaxInt64} {
		st, raw := doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
			fmt.Sprintf(`{"name":"bad-ttl","scopes":["session:read"],"ttl_seconds":%d}`, badTTL))
		if st != http.StatusBadRequest || !strings.Contains(string(raw), `"bad_request"`) {
			t.Fatalf("token ttl_seconds=%d: status=%d body=%s, want 400 bad_request", badTTL, st, string(raw))
		}
	}
	if got := countTokens(); got != 0 {
		t.Fatalf("S9 violation: rejected token creations wrote %d rows, want 0", got)
	}

	// 2. Mint valid session-bound token for s-iso-1 with boundary max TTL.
	st, raw := doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok,
		fmt.Sprintf(`{"name":"iso-1","scopes":["session:read","session:write"],"session_id":"s-iso-1","ttl_seconds":%d}`, maxTokenOrShareTTLSeconds))
	if st != http.StatusCreated {
		t.Fatalf("mint s-iso-1 token status=%d body=%s", st, string(raw))
	}
	var tok1 struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &tok1); err != nil || tok1.Token == "" {
		t.Fatalf("decode tok1: err=%v raw=%s", err, string(raw))
	}

	// 3. Positive permitted paths for session-bound token: own session, own draft, ws-ticket.
	if st, raw = doReq(http.MethodGet, "/api/v1/sessions/s-iso-1", tok1.Token, ""); st != http.StatusOK {
		t.Fatalf("GET own session status=%d body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPut, "/api/v1/drafts/sessions/s-iso-1", tok1.Token, `{"text":"mine","updated_at":100}`); st != http.StatusOK {
		t.Fatalf("PUT own session draft status=%d body=%s", st, string(raw))
	}
	if st, raw = doReq(http.MethodPost, "/api/v1/auth/ws-ticket", tok1.Token, `{}`); st != http.StatusCreated {
		t.Fatalf("POST ws-ticket own session status=%d body=%s", st, string(raw))
	}
	// Session-bound token MUST NOT be able to mint tokens (403 session_scope_mismatch, 0 DB rows inserted).
	tokensBeforeDeniedMint := countTokens()
	if st, raw = doReq(http.MethodPost, "/api/v1/auth/tokens", tok1.Token, `{"name":"child-iso-1","scopes":["session:read"]}`); st != http.StatusForbidden || !strings.Contains(string(raw), `"session_scope_mismatch"`) {
		t.Fatalf("POST /api/v1/auth/tokens with session-bound token status=%d body=%s, want 403 session_scope_mismatch", st, string(raw))
	}
	if got := countTokens(); got != tokensBeforeDeniedMint {
		t.Fatalf("S9 violation: session-bound POST /api/v1/auth/tokens wrote rows (before=%d after=%d)", tokensBeforeDeniedMint, got)
	}
	// Session-bound token CAN stream GET /api/v1/stream (filtered to s-iso-1), and rejects ?session_id=s-iso-2 with 403.
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream"
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	isoConn, _, derr := websocket.Dial(dialCtx, wsBase+"?after_seq=0", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1.Token}},
	})
	if derr != nil {
		t.Fatalf("session-bound WS dial failed: %v", derr)
	}
	_, frameBytes, rerr := isoConn.Read(dialCtx)
	if rerr != nil {
		t.Fatalf("read WS frame: %v", rerr)
	}
	var gotFrame streamEventFrame
	if jerr := json.Unmarshal(frameBytes, &gotFrame); jerr != nil || gotFrame.SessionID != "s-iso-1" {
		t.Fatalf("session-bound WS frame = %+v (err=%v), want session_id=s-iso-1", gotFrame, jerr)
	}
	if cerr := isoConn.Close(websocket.StatusNormalClosure, "ok"); cerr != nil && !isBenignDisconnectErr(cerr) {
		t.Fatalf("close isoConn: %v", cerr)
	}
	badConn, badResp, badErr := websocket.Dial(dialCtx, wsBase+"?after_seq=0&session_id=s-iso-2", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok1.Token}},
	})
	if badErr == nil {
		if cerr := badConn.CloseNow(); cerr != nil {
			t.Errorf("close unexpected badConn: %v", cerr)
		}
		t.Fatal("expected session-bound WS dial for s-iso-2 to fail with 403")
	}
	if badResp != nil {
		if badResp.Body != nil {
			if cerr := badResp.Body.Close(); cerr != nil {
				t.Errorf("close badResp: %v", cerr)
			}
		}
		if badResp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-session WS dial status = %d, want 403", badResp.StatusCode)
		}
	}

	// Seed a draft for s-iso-2 via master so we can verify S9 zero side effects on cross-session draft write.
	if st, raw = doReq(http.MethodPut, "/api/v1/drafts/sessions/s-iso-2", masterTok, `{"text":"keep-s2","updated_at":200}`); st != http.StatusOK {
		t.Fatalf("seed s-iso-2 draft status=%d body=%s", st, string(raw))
	}

	// 4. Strict fail-closed rejection (403 session_scope_mismatch) for ALL global & cross-session endpoints.
	denied := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/sessions", ""},
		{http.MethodPost, "/api/v1/sessions", `{"title":"nope"}`},
		{http.MethodGet, "/api/v1/sessions/s-iso-2", ""},
		{http.MethodGet, "/api/v1/sessions/s-iso-1/../s-iso-2", ""},
		{http.MethodGet, "/api/v1/bootstrap", ""},
		{http.MethodGet, "/api/v1/blobs/" + blobRec.SHA256, ""},
		{http.MethodGet, "/api/v1/flows", ""},
		{http.MethodGet, "/api/v1/swarms", ""},
		{http.MethodGet, "/api/v1/facts", ""},
		{http.MethodGet, "/api/v1/settings", ""},
		{http.MethodGet, "/api/v1/incidents", ""},
		{http.MethodGet, "/api/v1/projects", ""},
		{http.MethodGet, "/api/v1/drafts", ""},
		{http.MethodPut, "/api/v1/drafts/prompts/p1", `{"text":"bad","updated_at":300}`},
		{http.MethodPut, "/api/v1/drafts/sessions/s-iso-2", `{"text":"overwrite","updated_at":300}`},
		{http.MethodDelete, "/api/v1/drafts/sessions/s-iso-2?updated_at=300", ""},
		{http.MethodGet, "/api/v1/auth/tokens", ""},
	}
	for _, tc := range denied {
		st, raw = doReq(tc.method, tc.path, tok1.Token, tc.body)
		if st != http.StatusForbidden || !strings.Contains(string(raw), `"session_scope_mismatch"`) {
			t.Fatalf("%s %s with s-iso-1 token: status=%d body=%s, want 403 session_scope_mismatch", tc.method, tc.path, st, string(raw))
		}
	}
	// Verify S9: s-iso-2 draft remained intact.
	st, raw = doReq(http.MethodGet, "/api/v1/drafts", masterTok, "")
	if st != http.StatusOK || !strings.Contains(string(raw), `"keep-s2"`) || strings.Contains(string(raw), `"overwrite"`) {
		t.Fatalf("S9 violation: s-iso-2 draft mutated by rejected session-scoped token: status=%d body=%s", st, string(raw))
	}

	// 5. Fix #7: TouchAPITokenLastUsed throttling (only updates when nil or >= 60s elapsed).
	readLastUsed := func(id string) int64 {
		t.Helper()
		var lu int64
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT last_used_at FROM api_tokens WHERE id = ?;`, id).Scan(&lu); qerr != nil {
			t.Fatalf("query last_used_at(%s): %v", id, qerr)
		}
		return lu
	}
	t0 := readLastUsed(tok1.ID)
	if t0 != nowUnix {
		t.Fatalf("initial last_used_at = %d, want %d", t0, nowUnix)
	}
	clk.Advance(30 * time.Second)
	if st, _ = doReq(http.MethodGet, "/api/v1/sessions/s-iso-1", tok1.Token, ""); st != http.StatusOK {
		t.Fatalf("GET at +30s status=%d", st)
	}
	if got := readLastUsed(tok1.ID); got != t0 {
		t.Fatalf("last_used_at at +30s = %d, want throttled %d", got, t0)
	}
	clk.Advance(29 * time.Second) // +59s total
	if st, _ = doReq(http.MethodGet, "/api/v1/sessions/s-iso-1", tok1.Token, ""); st != http.StatusOK {
		t.Fatalf("GET at +59s status=%d", st)
	}
	if got := readLastUsed(tok1.ID); got != t0 {
		t.Fatalf("last_used_at at +59s = %d, want throttled %d", got, t0)
	}
	clk.Advance(1 * time.Second) // +60s total
	if st, _ = doReq(http.MethodGet, "/api/v1/sessions/s-iso-1", tok1.Token, ""); st != http.StatusOK {
		t.Fatalf("GET at +60s status=%d", st)
	}
	if got := readLastUsed(tok1.ID); got != t0+60 {
		t.Fatalf("last_used_at at +60s = %d, want updated %d", got, t0+60)
	}
}

func TestStrictAllowedOriginsWithoutSameHostFallbackAndEmptyTrustedProxies(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-origin-strict"

	// 1. When allowed_origins is non-empty, ONLY explicitly listed origins succeed on HTTP and WS
	//    (NO fallback allowing arbitrary scheme://r.Host or unlisted same-host loopback).
	srv, ts, _, _, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.AllowedOrigins = []string{"https://console.example.test"}
		opts.TrustedProxies = []string{"127.0.0.1/32"}
	})
	h := srv.Handler()

	httpCases := []struct {
		name       string
		host       string
		origin     string
		xfp        string
		wantStatus int
	}{
		{name: "configured_origin_allowed", host: "127.0.0.1:8790", origin: "https://console.example.test", wantStatus: http.StatusOK},
		{name: "same_host_non_loopback_http_rejected", host: "attacker.example.test", origin: "http://attacker.example.test", wantStatus: http.StatusForbidden},
		{name: "same_host_non_loopback_https_rejected", host: "attacker.example.test", origin: "https://attacker.example.test", xfp: "https", wantStatus: http.StatusForbidden},
		{name: "unlisted_same_host_loopback_rejected", host: "127.0.0.1:8790", origin: "http://127.0.0.1:8790", wantStatus: http.StatusForbidden},
	}
	for _, tc := range httpCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/api/v1/sessions", nil)
			req.RemoteAddr = "127.0.0.1:54321"
			req.Header.Set("Authorization", "Bearer "+masterTok)
			req.Header.Set("Origin", tc.origin)
			if tc.xfp != "" {
				req.Header.Set("X-Forwarded-Proto", tc.xfp)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("HTTP origin=%q host=%q status=%d want %d; body=%s", tc.origin, tc.host, rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream?after_seq=0"
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Configured origin succeeds on WS.
	okConn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + masterTok},
			"Origin":        []string{"https://console.example.test"},
		},
	})
	if err != nil {
		t.Fatalf("WS dial configured origin failed: %v", err)
	}
	if cerr := okConn.Close(websocket.StatusNormalClosure, "ok"); cerr != nil && !isBenignDisconnectErr(cerr) {
		t.Fatalf("close okConn: %v", cerr)
	}

	// Same-host ts.URL origin MUST be rejected on WS when not in allowed_origins!
	badConn, badResp, werr := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + masterTok},
			"Origin":        []string{ts.URL},
		},
	})
	if werr == nil {
		if cerr := badConn.CloseNow(); cerr != nil {
			t.Errorf("close unexpected badConn: %v", cerr)
		}
		t.Fatalf("expected WS dial with unlisted same-host origin %q to fail", ts.URL)
	}
	if badResp != nil {
		if badResp.Body != nil {
			if cerr := badResp.Body.Close(); cerr != nil {
				t.Errorf("close badResp: %v", cerr)
			}
		}
		if badResp.StatusCode != http.StatusForbidden {
			t.Fatalf("unlisted same-host WS origin status = %d, want 403", badResp.StatusCode)
		}
	}

	// 2. End-to-end config.toml explicit trusted_proxies = [] wired via Bundle trusts NO proxies (not even loopback).
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("listen_addr = \"127.0.0.1:8790\"\ntrusted_proxies = []\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	dCfg, err := config.LoadDaemonConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDaemonConfig: %v", err)
	}
	emptyProxySrv, _, _, _, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
		opts.Bundle.Daemon = dCfg
	})
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8790/api/v1/auth/session", strings.NewReader(`{"token":"`+masterTok+`"}`))
	loginReq.RemoteAddr = "127.0.0.1:54321"
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	lrec := httptest.NewRecorder()
	emptyProxySrv.Handler().ServeHTTP(lrec, loginReq)
	if lrec.Code != http.StatusOK {
		t.Fatalf("empty-proxy login status = %d, want 200", lrec.Code)
	}
	cookies := lrec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Secure {
		t.Fatalf("explicit trusted_proxies=[] must not trust loopback X-Forwarded-Proto; cookies=%+v", cookies)
	}
}

func TestWSTicketImmediateInvalidationOnAPITokenRevocation(t *testing.T) {
	t.Parallel()
	const masterTok = "phase2-ws-revoke-master"
	srv, ts, clk, store, _ := newAuthScopeTestServer(t, func(opts *Options) {
		opts.AuthToken = masterTok
	})
	client := ts.Client()
	ctx := context.Background()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream"

	doReq := func(method, reqPath, bearer, body string) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+reqPath, rdr)
		if err != nil {
			t.Fatalf("new req %s %s: %v", method, reqPath, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do %s %s: %v", method, reqPath, err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close %s %s: %v %v", method, reqPath, rerr, cerr)
		}
		return resp.StatusCode, raw
	}

	mintToken := func(name string, ttl int64) (string, string) {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"scopes":["session:read"],"ttl_seconds":%d}`, name, ttl)
		st, raw := doReq(http.MethodPost, "/api/v1/auth/tokens", masterTok, body)
		if st != http.StatusCreated {
			t.Fatalf("mint token %s status=%d body=%s", name, st, string(raw))
		}
		var out struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" || out.Token == "" {
			t.Fatalf("decode token %s: err=%v raw=%s", name, err, string(raw))
		}
		return out.ID, out.Token
	}

	mintTicket := func(bearer string) string {
		t.Helper()
		st, raw := doReq(http.MethodPost, "/api/v1/auth/ws-ticket", bearer, `{}`)
		if st != http.StatusCreated {
			t.Fatalf("mint ws-ticket status=%d body=%s", st, string(raw))
		}
		var out struct {
			Ticket string `json:"ticket"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.Ticket == "" {
			t.Fatalf("decode ws-ticket: err=%v raw=%s", err, string(raw))
		}
		return out.Ticket
	}

	dialExpectStatus := func(ticket string, wantStatus int) {
		t.Helper()
		dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, resp, derr := websocket.Dial(dialCtx, wsBase+"?after_seq=0&ticket="+ticket, nil)
		if wantStatus == http.StatusSwitchingProtocols {
			if derr != nil {
				t.Fatalf("expected WS dial to succeed, got err=%v", derr)
			}
			if cerr := c.Close(websocket.StatusNormalClosure, "ok"); cerr != nil && !isBenignDisconnectErr(cerr) {
				t.Fatalf("close ws: %v", cerr)
			}
			return
		}
		if derr == nil {
			if cerr := c.CloseNow(); cerr != nil {
				t.Errorf("close unexpected conn: %v", cerr)
			}
			t.Fatalf("expected WS dial to fail with %d, but succeeded", wantStatus)
		}
		if resp != nil {
			if resp.Body != nil {
				if cerr := resp.Body.Close(); cerr != nil {
					t.Errorf("close resp body: %v", cerr)
				}
			}
			if resp.StatusCode != wantStatus {
				t.Fatalf("WS dial status = %d, want %d", resp.StatusCode, wantStatus)
			}
		}
	}

	// 1. Revoking via DELETE /api/v1/auth/tokens/{id} immediately purges pending tickets for that token
	//    while preserving tickets minted by other still-valid tokens.
	tokAID, tokA := mintToken("tok-a", 300)
	_, tokB := mintToken("tok-b", 300)
	ticketA := mintTicket(tokA)
	ticketB := mintTicket(tokB)

	if st, raw := doReq(http.MethodDelete, "/api/v1/auth/tokens/"+tokAID, masterTok, ""); st != http.StatusOK {
		t.Fatalf("DELETE tokA status=%d body=%s", st, string(raw))
	}
	srv.wsTicketMu.Lock()
	_, stillPendingA := srv.wsTickets[ticketA]
	_, stillPendingB := srv.wsTickets[ticketB]
	srv.wsTicketMu.Unlock()
	if stillPendingA {
		t.Fatal("pending WS ticket for revoked tokA was not purged on DELETE /api/v1/auth/tokens/{id}")
	}
	if !stillPendingB {
		t.Fatal("pending WS ticket for unrelated tokB was unexpectedly purged")
	}
	dialExpectStatus(ticketA, http.StatusUnauthorized)
	dialExpectStatus(ticketB, http.StatusSwitchingProtocols)

	// 2. Direct DB revocation (bypassing handleDeleteAPIToken purge) MUST still be caught in consumeWSTicket!
	tokCID, tokC := mintToken("tok-c", 300)
	ticketC := mintTicket(tokC)
	if err := store.RevokeAPIToken(ctx, tokCID); err != nil {
		t.Fatalf("store.RevokeAPIToken(tokC): %v", err)
	}
	dialExpectStatus(ticketC, http.StatusUnauthorized)

	// 3. Underlying API token expiration MUST reject ticket in consumeWSTicket even if ticket TTL is checked.
	_, tokD := mintToken("tok-d", 10)
	ticketD := mintTicket(tokD)
	clk.Advance(10 * time.Second)
	dialExpectStatus(ticketD, http.StatusUnauthorized)
}

func TestParseTrustedProxiesRejectsIPv4MappedPrefixBelow96(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"::ffff:10.0.0.0/64", "::ffff:10.0.0.0/95", "::ffff:192.0.2.0/0"} {
		if _, err := parseTrustedProxies([]string{bad}); err == nil {
			t.Fatalf("parseTrustedProxies(%q) = nil error, want rejection for prefix < 96", bad)
		}
	}
	prefixes, err := parseTrustedProxies([]string{"::ffff:10.0.0.0/104"})
	if err != nil {
		t.Fatalf("parseTrustedProxies(::ffff:10.0.0.0/104) unexpected error: %v", err)
	}
	if len(prefixes) != 1 || prefixes[0].String() != "10.0.0.0/8" {
		t.Fatalf("parseTrustedProxies(::ffff:10.0.0.0/104) = %v, want [10.0.0.0/8]", prefixes)
	}
}
