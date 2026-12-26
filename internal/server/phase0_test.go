package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/coder/websocket"
)

func newPhase0TestServer(t *testing.T, mutate func(opts *Options)) (*Server, *httptest.Server, *config.FakeClock, *db.Store, *blobs.Store) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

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

func TestPhase0AuthSessionBearerCookieAndAllowedOriginsHTTPAndWS(t *testing.T) {
	const secretToken = "phase0-super-secret-token"
	_, ts, _, _, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.AuthToken = secretToken
		opts.AllowedOrigins = []string{"https://home.example.com", "https://ace.example.com"}
	})
	client := ts.Client()

	// 1. GET /api/v1/auth/status is exempt from auth and reports auth_required=true, authenticated=false.
	resp, err := client.Get(ts.URL + "/api/v1/auth/status")
	if err != nil {
		t.Fatalf("GET auth/status: %v", err)
	}
	var st struct {
		AuthRequired  bool `json:"auth_required"`
		Authenticated bool `json:"authenticated"`
	}
	if derr := json.NewDecoder(resp.Body).Decode(&st); derr != nil {
		t.Fatalf("decode auth/status: %v", derr)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		t.Fatalf("close auth/status: %v", cerr)
	}
	if resp.StatusCode != http.StatusOK || !st.AuthRequired || st.Authenticated {
		t.Fatalf("unexpected auth/status: code=%d body=%+v", resp.StatusCode, st)
	}

	// 2. Unauthenticated /api/v1/bootstrap and /api/v1/ops/gc must return 401.
	for _, ep := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/bootstrap"},
		{http.MethodGet, "/api/v1/ops"},
		{http.MethodPost, "/api/v1/ops/gc"},
	} {
		req, rerr := http.NewRequest(ep.method, ts.URL+ep.path, nil)
		if rerr != nil {
			t.Fatalf("new req %s: %v", ep.path, rerr)
		}
		r, derr := client.Do(req)
		if derr != nil {
			t.Fatalf("do %s: %v", ep.path, derr)
		}
		if cerr := r.Body.Close(); cerr != nil {
			t.Fatalf("close %s: %v", ep.path, cerr)
		}
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s status = %d, want 401", ep.method, ep.path, r.StatusCode)
		}
	}

	// 3. POST /api/v1/auth/session with wrong token -> 401 and zero cookies set.
	badReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/session", strings.NewReader(`{"token":"wrong"}`))
	if err != nil {
		t.Fatalf("new bad auth req: %v", err)
	}
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatalf("do bad auth req: %v", err)
	}
	if cerr := badResp.Body.Close(); cerr != nil {
		t.Fatalf("close bad auth resp: %v", cerr)
	}
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad auth status = %d, want 401", badResp.StatusCode)
	}
	if len(badResp.Cookies()) != 0 {
		t.Fatalf("expected 0 cookies on failed auth, got %v", badResp.Cookies())
	}

	// 4. POST /api/v1/auth/session with valid token + X-Forwarded-Proto: https -> 200 + HttpOnly/SameSite=Lax/Secure cookie.
	goodReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/session", strings.NewReader(`{"token":"`+secretToken+`"}`))
	if err != nil {
		t.Fatalf("new good auth req: %v", err)
	}
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set("X-Forwarded-Proto", "https")
	goodResp, err := client.Do(goodReq)
	if err != nil {
		t.Fatalf("do good auth req: %v", err)
	}
	if cerr := goodResp.Body.Close(); cerr != nil {
		t.Fatalf("close good auth resp: %v", cerr)
	}
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("good auth status = %d, want 200", goodResp.StatusCode)
	}
	cookies := goodResp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != DefaultAuthCookieName || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || !cookies[0].Secure {
		t.Fatalf("unexpected auth cookie: %+v", cookies)
	}
	authCookie := cookies[0]

	// 5. Cookie authenticates GET /api/v1/bootstrap and GET /api/v1/auth/status.
	cookieReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/bootstrap", nil)
	if err != nil {
		t.Fatalf("new cookie bootstrap req: %v", err)
	}
	cookieReq.AddCookie(authCookie)
	cookieResp, err := client.Do(cookieReq)
	if err != nil {
		t.Fatalf("do cookie bootstrap: %v", err)
	}
	if cerr := cookieResp.Body.Close(); cerr != nil {
		t.Fatalf("close cookie bootstrap: %v", cerr)
	}
	if cookieResp.StatusCode != http.StatusOK {
		t.Fatalf("cookie bootstrap status = %d, want 200", cookieResp.StatusCode)
	}

	// 6. Bearer token + allowed_origins on HTTP: allowed origin succeeds, disallowed origin gets 403.
	allowedHTTPReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/bootstrap", nil)
	if err != nil {
		t.Fatalf("new allowed origin req: %v", err)
	}
	allowedHTTPReq.Header.Set("Authorization", "Bearer "+secretToken)
	allowedHTTPReq.Header.Set("Origin", "https://home.example.com")
	allowedHTTPResp, err := client.Do(allowedHTTPReq)
	if err != nil {
		t.Fatalf("do allowed origin req: %v", err)
	}
	if cerr := allowedHTTPResp.Body.Close(); cerr != nil {
		t.Fatalf("close allowed origin resp: %v", cerr)
	}
	if allowedHTTPResp.StatusCode != http.StatusOK {
		t.Fatalf("allowed origin HTTP status = %d, want 200", allowedHTTPResp.StatusCode)
	}

	disallowedHTTPReq, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/bootstrap", nil)
	if err != nil {
		t.Fatalf("new disallowed origin req: %v", err)
	}
	disallowedHTTPReq.Header.Set("Authorization", "Bearer "+secretToken)
	disallowedHTTPReq.Header.Set("Origin", "https://evil.example.com")
	disallowedHTTPResp, err := client.Do(disallowedHTTPReq)
	if err != nil {
		t.Fatalf("do disallowed origin req: %v", err)
	}
	if cerr := disallowedHTTPResp.Body.Close(); cerr != nil {
		t.Fatalf("close disallowed origin resp: %v", cerr)
	}
	if disallowedHTTPResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed origin HTTP status = %d, want 403", disallowedHTTPResp.StatusCode)
	}

	// CSRF Sec-Fetch-Site: cross-site without allowlisted origin is still blocked on /api/v1/auth/session.
	csrfReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/session", strings.NewReader(`{"token":"`+secretToken+`"}`))
	if err != nil {
		t.Fatalf("new csrf req: %v", err)
	}
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfReq.Header.Set("Origin", "https://evil.example.com")
	csrfResp, err := client.Do(csrfReq)
	if err != nil {
		t.Fatalf("do csrf req: %v", err)
	}
	if cerr := csrfResp.Body.Close(); cerr != nil {
		t.Fatalf("close csrf resp: %v", cerr)
	}
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("csrf auth/session status = %d, want 403", csrfResp.StatusCode)
	}

	// 7. WebSocket /api/v1/stream with allowed_origins: allowed cross-origin succeeds, disallowed fails.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream?after_seq=0"
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsAllowedHdr := http.Header{
		"Authorization": []string{"Bearer " + secretToken},
		"Origin":        []string{"https://home.example.com"},
	}
	conn, wsResp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{HTTPHeader: wsAllowedHdr})
	if err != nil {
		t.Fatalf("ws dial allowed origin failed: %v (resp=%v)", err, wsResp)
	}
	if cerr := conn.Close(websocket.StatusNormalClosure, "ok"); cerr != nil {
		t.Fatalf("ws close: %v", cerr)
	}

	wsEvilHdr := http.Header{
		"Authorization": []string{"Bearer " + secretToken},
		"Origin":        []string{"https://evil.example.com"},
	}
	badConn, badWSResp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{HTTPHeader: wsEvilHdr})
	if err == nil {
		if cerr := badConn.CloseNow(); cerr != nil {
			t.Errorf("close unexpected badConn: %v", cerr)
		}
		t.Fatal("expected ws dial from disallowed origin to fail, but it succeeded")
	}
	if badWSResp != nil && badWSResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed WS origin status = %d, want 403", badWSResp.StatusCode)
	}
}

func TestPhase0ForgejoWebhookHardeningAndSafeReproExecution(t *testing.T) {
	tmp := t.TempDir()
	envOutFile := filepath.Join(tmp, "repro-env.txt")
	pwnSentinel := filepath.Join(tmp, "pwned")
	reproScript := filepath.Join(tmp, "repro.sh")
	scriptBody := "#!/bin/sh\nset -eu\nprintf 'REPO=%s\\nWF=%s\\nSHA=%s\\nRUN=%s\\n' \"$ACE_FORGEJO_REPO\" \"$ACE_FORGEJO_WORKFLOW\" \"$ACE_FORGEJO_HEAD_SHA\" \"$ACE_FORGEJO_RUN_ID\" > " + envOutFile + "\n"
	if err := os.WriteFile(reproScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatalf("write repro.sh: %v", err)
	}

	whSecret := "phase0-forgejo-test-secret"
	whSecretFile := filepath.Join(t.TempDir(), "forgejo.hmac")
	if err := os.WriteFile(whSecretFile, []byte(whSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write forgejo.hmac: %v", err)
	}

	reproDone := make(chan struct{}, 1)
	_, ts, _, store, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = whSecretFile
		opts.Bundle.Daemon.ForgejoReproCommand = []string{reproScript}
		localExec := gate.NewLocalExecutor(opts.Bundle.Daemon.Execution,
			gate.WithLocalClock(opts.Clock),
			gate.WithLocalHooks(gate.ExecutorHooks{
				OnCompleted: func(_ string, _ gate.ExecOutcome) {
					select {
					case reproDone <- struct{}{}:
					default:
					}
				},
			}),
		)
		fe, ferr := flow.NewFlowEngine(opts.Store,
			flow.WithClock(opts.Clock),
			flow.WithBackend(localExec),
			flow.WithEventBus(opts.Bus),
			flow.WithAutoRepair(false),
		)
		if ferr != nil {
			t.Fatalf("NewFlowEngine: %v", ferr)
		}
		opts.Backend = localExec
		opts.Flow = fe
	})
	client := ts.Client()

	postWebhook := func(event, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/forgejo", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new webhook req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forgejo-Signature", notify.ComputeHMACSignature([]byte(whSecret), []byte(body)))
		if event != "" {
			req.Header.Set("X-Forgejo-Event", event)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do webhook: %v", err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close webhook: %v %v", rerr, cerr)
		}
		var out map[string]any
		if jerr := json.Unmarshal(raw, &out); jerr != nil {
			t.Fatalf("unmarshal webhook resp %q: %v", string(raw), jerr)
		}
		return resp.StatusCode, out
	}

	countRows := func(table string) int {
		t.Helper()
		var n int
		if err := store.Reader().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table+";").Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}

	// 1. Ping event ignored -> 200, 0 incidents, 0 flow runs.
	code, out := postWebhook("ping", `{"zen":"keep it simple"}`)
	if code != http.StatusOK || out["status"] != "ignored" || out["reason"] != "ping" {
		t.Fatalf("ping resp: code=%d body=%v", code, out)
	}
	if countRows("incident_fingerprints") != 0 || countRows("flow_runs") != 0 {
		t.Fatal("ping must not create incidents or flow runs")
	}

	// 2. Non-completed action (in_progress / requested) ignored -> 200, 0 side effects.
	code, out = postWebhook("workflow_run", `{"action":"in_progress","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","status":"in_progress"}}`)
	if code != http.StatusOK || out["status"] != "ignored" || out["reason"] != "not_completed" {
		t.Fatalf("in_progress resp: code=%d body=%v", code, out)
	}
	if countRows("incident_fingerprints") != 0 || countRows("flow_runs") != 0 {
		t.Fatal("in_progress must not create incidents or flow runs")
	}

	// 3. Non-failure conclusions (cancelled, skipped, neutral) ignored -> 200, 0 side effects.
	for _, concl := range []string{"cancelled", "skipped", "neutral"} {
		code, out = postWebhook("workflow_run", `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"name":"ci","conclusion":"`+concl+`"}}`)
		if code != http.StatusOK || out["status"] != "ignored" || out["reason"] != "non_failure" {
			t.Fatalf("%s resp: code=%d body=%v", concl, code, out)
		}
	}
	if countRows("incident_fingerprints") != 0 || countRows("flow_runs") != 0 {
		t.Fatal("cancelled/skipped/neutral must not create incidents or flow runs")
	}

	// 4. Failure with shell-injection payload executes configured argv directly with ZERO shell interpolation!
	evilRepo := "org/app$(touch " + pwnSentinel + ");echo pwn"
	evilWF := "ci`touch " + pwnSentinel + "`"
	failBody, err := json.Marshal(map[string]any{
		"action": "completed",
		"repository": map[string]any{
			"full_name": evilRepo,
		},
		"workflow_run": map[string]any{
			"id":         4242,
			"name":       evilWF,
			"conclusion": "failure",
			"head_sha":   "deadbeef1234",
		},
	})
	if err != nil {
		t.Fatalf("marshal fail payload: %v", err)
	}
	code, out = postWebhook("workflow_run", string(failBody))
	if code != http.StatusAccepted || out["status"] != "alerted" || out["flow_run_id"] == "" {
		t.Fatalf("failure resp: code=%d body=%v", code, out)
	}

	select {
	case <-reproDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for repro script execution")
	}

	if _, serr := os.Stat(pwnSentinel); serr == nil {
		t.Fatalf("shell injection occurred: sentinel %s was created", pwnSentinel)
	}
	envData, err := os.ReadFile(envOutFile)
	if err != nil {
		t.Fatalf("read repro-env.txt: %v", err)
	}
	envStr := string(envData)
	if !strings.Contains(envStr, "REPO="+evilRepo+"\n") ||
		!strings.Contains(envStr, "WF="+evilWF+"\n") ||
		!strings.Contains(envStr, "SHA=deadbeef1234\n") ||
		!strings.Contains(envStr, "RUN=4242\n") {
		t.Fatalf("unexpected repro env output:\n%s", envStr)
	}

	// 5. Success conclusion auto-resolves outbox for job:forgejo:<repo>:<wf>.
	okBody, err := json.Marshal(map[string]any{
		"action": "completed",
		"repository": map[string]any{
			"full_name": evilRepo,
		},
		"workflow_run": map[string]any{
			"id":         4243,
			"name":       evilWF,
			"conclusion": "success",
			"head_sha":   "cafebabe5678",
		},
	})
	if err != nil {
		t.Fatalf("marshal success payload: %v", err)
	}
	code, out = postWebhook("workflow_run", string(okBody))
	if code != http.StatusOK || out["status"] != "resolved" {
		t.Fatalf("success resp: code=%d body=%v", code, out)
	}
	if resolved, ok := out["resolved_outbox"].(float64); !ok || resolved < 1 {
		t.Fatalf("expected resolved_outbox >= 1, got %v", out["resolved_outbox"])
	}
}

func TestPhase0OpsGCAndScheduledJobsEndpoint(t *testing.T) {
	_, ts, clock, store, blobStore := newPhase0TestServer(t, nil)
	ctx := context.Background()
	now := clock.Now().Unix()

	// Seed 3 blobs: aged unreferenced (>14d), fresh unreferenced (<14d), and aged referenced.
	agedUnref, err := blobStore.PutBytes(ctx, []byte("aged-unreferenced-blob"), "text/plain")
	if err != nil {
		t.Fatalf("put agedUnref: %v", err)
	}
	freshUnref, err := blobStore.PutBytes(ctx, []byte("fresh-unreferenced-blob"), "text/plain")
	if err != nil {
		t.Fatalf("put freshUnref: %v", err)
	}
	agedRef, err := blobStore.PutBytes(ctx, []byte("aged-referenced-blob"), "text/plain")
	if err != nil {
		t.Fatalf("put agedRef: %v", err)
	}
	oldTS := now - db.DefaultBlobGCGraceSec - 10
	if err := store.RecordAttachment(ctx, agedUnref, oldTS); err != nil {
		t.Fatalf("record agedUnref: %v", err)
	}
	if err := store.RecordAttachment(ctx, freshUnref, now-60); err != nil {
		t.Fatalf("record freshUnref: %v", err)
	}
	if err := store.RecordAttachment(ctx, agedRef, oldTS); err != nil {
		t.Fatalf("record agedRef: %v", err)
	}
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                "sess-gc-1",
		Title:             "GC Test Session",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      t.TempDir(),
		RoleID:            "implementer",
		EngineID:          "eng",
		ModelID:           "mod",
		BehaviorProfileID: "prof",
		AttentionState:    "idle",
		UpdatedAt:         now,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
	refSHA := agedRef.SHA256
	if _, err := store.InsertEvent(ctx, db.EventRecord{
		SessionID:         "sess-gc-1",
		TurnSeq:           1,
		Layer:             1,
		Kind:              "user_message",
		SummaryText:       "attached blob",
		PayloadBlobSHA256: &refSHA,
		CreatedAt:         oldTS,
	}); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}

	// 1. POST /api/v1/ops/gc deletes ONLY agedUnref and rebuilds FTS5.
	gcReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ops/gc", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatalf("new gc req: %v", err)
	}
	gcReq.Header.Set("Content-Type", "application/json")
	gcResp, err := ts.Client().Do(gcReq)
	if err != nil {
		t.Fatalf("do gc: %v", err)
	}
	var gcOut struct {
		BlobsDeleted      int  `json:"blobs_deleted"`
		CheckpointsPruned int  `json:"checkpoints_pruned"`
		FTSRebuilt        bool `json:"fts_rebuilt"`
	}
	if derr := json.NewDecoder(gcResp.Body).Decode(&gcOut); derr != nil {
		t.Fatalf("decode gc resp: %v", derr)
	}
	if cerr := gcResp.Body.Close(); cerr != nil {
		t.Fatalf("close gc resp: %v", cerr)
	}
	if gcResp.StatusCode != http.StatusOK || gcOut.BlobsDeleted != 1 || gcOut.CheckpointsPruned != 0 || !gcOut.FTSRebuilt {
		t.Fatalf("unexpected gc response: status=%d body=%+v", gcResp.StatusCode, gcOut)
	}
	if _, err := blobStore.Get(agedUnref.StorageRelPath, agedUnref.Compression); err == nil {
		t.Fatal("aged unreferenced blob should have been deleted from CAS")
	}
	if _, err := blobStore.Get(freshUnref.StorageRelPath, freshUnref.Compression); err != nil {
		t.Fatalf("fresh unreferenced blob should remain: %v", err)
	}
	if _, err := blobStore.Get(agedRef.StorageRelPath, agedRef.Compression); err != nil {
		t.Fatalf("aged referenced blob should remain: %v", err)
	}

	// 2. GET /api/v1/ops includes scheduled_jobs.
	opsResp, err := ts.Client().Get(ts.URL + "/api/v1/ops")
	if err != nil {
		t.Fatalf("GET /api/v1/ops: %v", err)
	}
	var opsOut struct {
		ScheduledJobs []config.ScheduledJobConfig `json:"scheduled_jobs"`
	}
	if derr := json.NewDecoder(opsResp.Body).Decode(&opsOut); derr != nil {
		t.Fatalf("decode ops: %v", derr)
	}
	if cerr := opsResp.Body.Close(); cerr != nil {
		t.Fatalf("close ops: %v", cerr)
	}
	if opsResp.StatusCode != http.StatusOK || len(opsOut.ScheduledJobs) != 1 || opsOut.ScheduledJobs[0].ID != "sessions-maint" {
		t.Fatalf("unexpected scheduled_jobs in /api/v1/ops: status=%d jobs=%+v", opsResp.StatusCode, opsOut.ScheduledJobs)
	}

	// 3. POST /api/v1/ops/gc enforces strict JSON (rejects unknown fields with 400).
	badGCReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/ops/gc", strings.NewReader(`{"unknown":1}`))
	if err != nil {
		t.Fatalf("new bad gc req: %v", err)
	}
	badGCReq.Header.Set("Content-Type", "application/json")
	badGCResp, err := ts.Client().Do(badGCReq)
	if err != nil {
		t.Fatalf("do bad gc: %v", err)
	}
	if cerr := badGCResp.Body.Close(); cerr != nil {
		t.Fatalf("close bad gc resp: %v", cerr)
	}
	if badGCResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field on /api/v1/ops/gc status = %d, want 400", badGCResp.StatusCode)
	}
}

func TestPhase0SecurityOriginsCookiesBodyCapAndWebhookHardening(t *testing.T) {
	const secretToken = "phase0-sec-tok-999"
	_, ts, _, _, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.AuthToken = secretToken
		// Include wildcard/glob origins to verify normalizeAllowedOrigins drops them completely.
		opts.AllowedOrigins = []string{
			"https://allowed.example.com",
			"https://*.wildcard.example.com",
			"https://a?b.example.com",
			"https://[a].example.com",
		}
	})
	client := ts.Client()

	// 1. Plain HTTP POST /api/v1/auth/session sets Secure=false cookie.
	plainReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/session", strings.NewReader(`{"token":"`+secretToken+`"}`))
	if err != nil {
		t.Fatalf("new plain auth req: %v", err)
	}
	plainReq.Header.Set("Content-Type", "application/json")
	plainResp, err := client.Do(plainReq)
	if err != nil {
		t.Fatalf("do plain auth req: %v", err)
	}
	if cerr := plainResp.Body.Close(); cerr != nil {
		t.Fatalf("close plain auth resp: %v", cerr)
	}
	if plainResp.StatusCode != http.StatusOK {
		t.Fatalf("plain HTTP auth status = %d, want 200", plainResp.StatusCode)
	}
	cookies := plainResp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != DefaultAuthCookieName || cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("expected plain HTTP Secure=false HttpOnly=true cookie, got %+v", cookies)
	}

	// 2. Oversized (> 1 MiB) POST /api/v1/auth/session returns 413 Request Entity Too Large.
	bigBody := `{"token":"` + strings.Repeat("a", int(MaxJSONBodyBytes)+128) + `"}`
	bigReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/session", strings.NewReader(bigBody))
	if err != nil {
		t.Fatalf("new big auth req: %v", err)
	}
	bigReq.Header.Set("Content-Type", "application/json")
	bigResp, err := client.Do(bigReq)
	if err != nil {
		t.Fatalf("do big auth req: %v", err)
	}
	if cerr := bigResp.Body.Close(); cerr != nil {
		t.Fatalf("close big auth resp: %v", cerr)
	}
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized auth/session status = %d, want 413", bigResp.StatusCode)
	}

	// 3. Wildcard origins rejected on HTTP and WebSocket; scheme downgrade (http:// vs https://) rejected on WebSocket!
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/stream?after_seq=0"
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, badOrigin := range []string{
		"https://sub.wildcard.example.com",
		"https://axb.example.com",
		"https://a.example.com",
		"http://allowed.example.com",
	} {
		hreq, rerr := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/bootstrap", nil)
		if rerr != nil {
			t.Fatalf("new req %s: %v", badOrigin, rerr)
		}
		hreq.Header.Set("Authorization", "Bearer "+secretToken)
		hreq.Header.Set("Origin", badOrigin)
		hresp, derr := client.Do(hreq)
		if derr != nil {
			t.Fatalf("do req %s: %v", badOrigin, derr)
		}
		if cerr := hresp.Body.Close(); cerr != nil {
			t.Fatalf("close resp %s: %v", badOrigin, cerr)
		}
		if hresp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q HTTP status = %d, want 403", badOrigin, hresp.StatusCode)
		}

		wsConn, wsResp, werr := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + secretToken},
				"Origin":        []string{badOrigin},
			},
		})
		if werr == nil {
			if cerr := wsConn.CloseNow(); cerr != nil {
				t.Errorf("close unexpected wsConn: %v", cerr)
			}
			t.Fatalf("expected WS dial for origin %q to be rejected", badOrigin)
		}
		if wsResp != nil && wsResp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q WS status = %d, want 403", badOrigin, wsResp.StatusCode)
		}
	}

	// 4. Pre-dedup invalid-HMAC rejection + X-Forgejo-Event: push ignored + local backend even when OffloadBrokerURL != "".
	tmp := t.TempDir()
	secFile := filepath.Join(tmp, "webhook.secret")
	const whSecret = "forgejo-hmac-secret-xyz"
	if err := os.WriteFile(secFile, []byte(whSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write webhook.secret: %v", err)
	}

	var gotBackend string
	reproDone := make(chan struct{}, 1)
	localStub := &phase0BackendStub{
		onRun: func(req gate.ExecRequest) {
			gotBackend = req.Backend
			select {
			case reproDone <- struct{}{}:
			default:
			}
		},
	}
	_, whTS, _, _, _ := newPhase0TestServer(t, func(opts *Options) {
		opts.Bundle.Daemon.ForgejoWebhookSecretFile = secFile
		opts.Bundle.Daemon.ForgejoReproCommand = []string{"/bin/true"}
		opts.Bundle.Daemon.Execution.OffloadBrokerURL = "http://127.0.0.1:9999"
		fe, ferr := flow.NewFlowEngine(opts.Store,
			flow.WithClock(opts.Clock),
			flow.WithBackend(localStub),
			flow.WithEventBus(opts.Bus),
			flow.WithAutoRepair(false),
		)
		if ferr != nil {
			t.Fatalf("NewFlowEngine: %v", ferr)
		}
		opts.Backend = localStub
		opts.Flow = fe
	})
	whClient := whTS.Client()

	// 4a. Invalid HMAC with delivery ID "deliv-1" -> 401 and must NOT poison dedup cache.
	failBody := `{"action":"completed","repository":{"full_name":"org/app"},"workflow_run":{"id":7,"name":"CI","conclusion":"failure","head_sha":"abc123"}}`
	badHMACReq, err := http.NewRequest(http.MethodPost, whTS.URL+"/api/v1/webhooks/forgejo", strings.NewReader(failBody))
	if err != nil {
		t.Fatalf("new bad hmac req: %v", err)
	}
	badHMACReq.Header.Set("Content-Type", "application/json")
	badHMACReq.Header.Set("X-Forgejo-Event", "workflow_run")
	badHMACReq.Header.Set("X-Forgejo-Delivery", "deliv-1")
	badHMACReq.Header.Set("X-Forgejo-Signature", "sha256=deadbeef")
	badHMACResp, err := whClient.Do(badHMACReq)
	if err != nil {
		t.Fatalf("do bad hmac req: %v", err)
	}
	if cerr := badHMACResp.Body.Close(); cerr != nil {
		t.Fatalf("close bad hmac resp: %v", cerr)
	}
	if badHMACResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid HMAC status = %d, want 401", badHMACResp.StatusCode)
	}

	// 4b. X-Forgejo-Event: push with valid HMAC is ignored (200 OK, reason=unsupported_event).
	pushBody := `{"repository":{"full_name":"org/app"}}`
	pushReq, err := http.NewRequest(http.MethodPost, whTS.URL+"/api/v1/webhooks/forgejo", strings.NewReader(pushBody))
	if err != nil {
		t.Fatalf("new push req: %v", err)
	}
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("X-Forgejo-Event", "push")
	pushReq.Header.Set("X-Forgejo-Delivery", "deliv-push")
	pushReq.Header.Set("X-Forgejo-Signature", notify.ComputeHMACSignature([]byte(whSecret), []byte(pushBody)))
	pushResp, err := whClient.Do(pushReq)
	if err != nil {
		t.Fatalf("do push req: %v", err)
	}
	var pushOut map[string]any
	if derr := json.NewDecoder(pushResp.Body).Decode(&pushOut); derr != nil {
		t.Fatalf("decode push resp: %v", derr)
	}
	if cerr := pushResp.Body.Close(); cerr != nil {
		t.Fatalf("close push resp: %v", cerr)
	}
	if pushResp.StatusCode != http.StatusOK || pushOut["status"] != "ignored" || pushOut["reason"] != "unsupported_event" {
		t.Fatalf("push event resp = status %d %+v, want 200 ignored/unsupported_event", pushResp.StatusCode, pushOut)
	}

	// 4c. Same delivery ID "deliv-1" with VALID HMAC succeeds (202 Accepted) and executes on backend="local"!
	goodHMACReq, err := http.NewRequest(http.MethodPost, whTS.URL+"/api/v1/webhooks/forgejo", strings.NewReader(failBody))
	if err != nil {
		t.Fatalf("new good hmac req: %v", err)
	}
	goodHMACReq.Header.Set("Content-Type", "application/json")
	goodHMACReq.Header.Set("X-Forgejo-Event", "workflow_run")
	goodHMACReq.Header.Set("X-Forgejo-Delivery", "deliv-1")
	goodHMACReq.Header.Set("X-Forgejo-Signature", notify.ComputeHMACSignature([]byte(whSecret), []byte(failBody)))
	goodHMACResp, err := whClient.Do(goodHMACReq)
	if err != nil {
		t.Fatalf("do good hmac req: %v", err)
	}
	if cerr := goodHMACResp.Body.Close(); cerr != nil {
		t.Fatalf("close good hmac resp: %v", cerr)
	}
	if goodHMACResp.StatusCode != http.StatusAccepted {
		t.Fatalf("valid HMAC after rejected delivery status = %d, want 202", goodHMACResp.StatusCode)
	}
	select {
	case <-reproDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Forgejo repro flow execution")
	}
	if gotBackend != "local" {
		t.Fatalf("ForgejoReproCommand backend = %q, want local even when OffloadBrokerURL is set", gotBackend)
	}
}

type phase0BackendStub struct {
	onRun func(req gate.ExecRequest)
}

func (p *phase0BackendStub) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	if p.onRun != nil {
		p.onRun(req)
	}
	return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed}, nil
}

func (p *phase0BackendStub) StopSession(context.Context, string) error { return nil }
