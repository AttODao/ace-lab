package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/server"
)

type auditWebhookProvider struct {
	allowSig   atomic.Bool
	fail5xx    atomic.Bool
	handleHits atomic.Int32
}

func (p *auditWebhookProvider) DeliveryID(h http.Header) string {
	return h.Get("X-Delivery-ID")
}

func (p *auditWebhookProvider) VerifySignature(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
	if !p.allowSig.Load() {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func (p *auditWebhookProvider) VerifyAndHandle(_ context.Context, _ *server.Server, w http.ResponseWriter, _ *http.Request, _ []byte) {
	p.handleHits.Add(1)
	if p.fail5xx.Load() {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func TestAudit8DWebhookSignature5xxRetryDanglingSymlinkAndAPISecurity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.Open: %v", err)
	}

	wh := &auditWebhookProvider{}
	fe, err := flow.NewFlowEngine(store)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	srv, err := server.New(server.Options{
		Bundle: config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:    dataDir,
				RuntimeDir: filepath.Join(tmp, "run"),
			},
		},
		Store:     store,
		Blobs:     bs,
		Flow:      fe,
		AuthToken: "secret-token",
		WebhookProviders: map[string]server.WebhookProvider{
			"custom": wh,
		},
		ExtraRouteGroups: []func(*http.ServeMux){
			func(mux *http.ServeMux) {
				mux.HandleFunc("GET /api/v2/custom", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := srv.Handler()

	// 1. Bad signature must NOT poison delivery ID cache.
	wh.allowSig.Store(false)
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/custom", bytes.NewBufferString(`{}`))
	req1.Header.Set("X-Delivery-ID", "deliv-1")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusUnauthorized || wh.handleHits.Load() != 0 {
		t.Fatalf("bad sig: code=%d hits=%d, want 401/0", rec1.Code, wh.handleHits.Load())
	}

	// 2. Valid signature returning 500 must NOT poison delivery ID cache.
	wh.allowSig.Store(true)
	wh.fail5xx.Store(true)
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/custom", bytes.NewBufferString(`{}`))
	req2.Header.Set("X-Delivery-ID", "deliv-1")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusInternalServerError || wh.handleHits.Load() != 1 {
		t.Fatalf("5xx attempt: code=%d hits=%d, want 500/1", rec2.Code, wh.handleHits.Load())
	}

	// 3. Retry after 5xx succeeds and is then deduplicated on next attempt.
	wh.fail5xx.Store(false)
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/custom", bytes.NewBufferString(`{}`))
	req3.Header.Set("X-Delivery-ID", "deliv-1")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusAccepted || wh.handleHits.Load() != 2 {
		t.Fatalf("retry after 5xx: code=%d hits=%d, want 202/2", rec3.Code, wh.handleHits.Load())
	}

	req4 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/custom", bytes.NewBufferString(`{}`))
	req4.Header.Set("X-Delivery-ID", "deliv-1")
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK || wh.handleHits.Load() != 2 {
		t.Fatalf("duplicate after 202: code=%d hits=%d, want 200/2", rec4.Code, wh.handleHits.Load())
	}

	// 4. securityMiddleware protects /api/v2/* (not only /api/v1/*).
	reqAPI := httptest.NewRequest(http.MethodGet, "/api/v2/custom", nil)
	recAPI := httptest.NewRecorder()
	handler.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v2/custom code=%d, want 401", recAPI.Code)
	}
	reqAPIAuth := httptest.NewRequest(http.MethodGet, "/api/v2/custom", nil)
	reqAPIAuth.Header.Set("Authorization", "Bearer secret-token")
	recAPIAuth := httptest.NewRecorder()
	handler.ServeHTTP(recAPIAuth, reqAPIAuth)
	if recAPIAuth.Code != http.StatusOK {
		t.Fatalf("authenticated GET /api/v2/custom code=%d, want 200", recAPIAuth.Code)
	}

	// 5. Dangling symlink inside worktreesRoot must be rejected by POST /api/v1/flows.
	wtRoot := filepath.Join(dataDir, "worktrees")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatalf("mkdir wtRoot: %v", err)
	}
	dangling := filepath.Join(wtRoot, "escape-link")
	if err := os.Symlink(filepath.Join(tmp, "nonexistent-outside"), dangling); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	flowBody := `{"title":"bad","nodes":[{"id":"n1","kind":"exec","repo_path":"` + dangling + `","prompt_spec":"echo hi"}]}`
	reqFlow := httptest.NewRequest(http.MethodPost, "/api/v1/flows", bytes.NewBufferString(flowBody))
	reqFlow.Header.Set("Authorization", "Bearer secret-token")
	reqFlow.Header.Set("Content-Type", "application/json")
	recFlow := httptest.NewRecorder()
	handler.ServeHTTP(recFlow, reqFlow)
	if recFlow.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dangling symlink repo_path code=%d body=%s, want 422", recFlow.Code, recFlow.Body.String())
	}
}

// TestAudit8DIncidentOutboxRichPayload covers incidentNotificationKind routing and
// verifies ingestIncident writes a rich structured outbox payload_json
// (type/kind/source/title/body plus backward-compatible job_id/fingerprint/severity/summary).
func TestAudit8DIncidentOutboxRichPayload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.Open: %v", err)
	}
	fe, err := flow.NewFlowEngine(store)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	srv, err := server.New(server.Options{
		Bundle: config.Bundle{
			Daemon: config.DaemonConfig{
				DataDir:    dataDir,
				RuntimeDir: filepath.Join(tmp, "run"),
			},
		},
		Store:     store,
		Blobs:     bs,
		Flow:      fe,
		AuthToken: "secret-token",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := srv.Handler()

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	projRoot := filepath.Join(tmp, "proj-root")
	if mkerr := os.MkdirAll(projRoot, 0o700); mkerr != nil {
		t.Fatalf("mkdir projRoot: %v", mkerr)
	}
	if rec := post("/api/v1/projects", `{"id":"proj-1","root_path":"`+projRoot+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create project code=%d body=%s, want 201", rec.Code, rec.Body.String())
	}

	const summary = "first line with Bearer topsecret123\nsecond line"
	cases := []struct {
		jobID     string
		severity  int
		projectID string
		wantType  string
		wantKind  string
		wantTier  int
	}{
		{jobID: "host-report-alert", severity: 3, wantType: "error", wantKind: "host_alert", wantTier: 1},
		{jobID: "forgejo-action-failure", severity: 2, wantType: "error", wantKind: "ci_failure", wantTier: 1},
		{jobID: "wishlist", severity: 1, projectID: "proj-1", wantType: "warn", wantKind: "price_watch", wantTier: 2},
		{jobID: "morning-brief-ai", severity: 2, wantType: "error", wantKind: "brief", wantTier: 1},
		{jobID: "nix-updates", severity: 1, wantType: "warn", wantKind: "pr_review", wantTier: 2},
		{jobID: "housekeeping", severity: 2, wantType: "error", wantKind: "job_failed", wantTier: 1},
		{jobID: "errors-watch", severity: 1, wantType: "warn", wantKind: "cron", wantTier: 2},
	}
	for _, tc := range cases {
		body := fmt.Sprintf(`{"job_id":%q,"severity":%d,"summary":%q}`, tc.jobID, tc.severity, summary)
		if tc.projectID != "" {
			body = fmt.Sprintf(`{"job_id":%q,"severity":%d,"summary":%q,"project_id":%q}`, tc.jobID, tc.severity, summary, tc.projectID)
		}
		if rec := post("/api/v1/incidents/ingest", body); rec.Code != http.StatusOK {
			t.Fatalf("ingest %s code=%d body=%s, want 200", tc.jobID, rec.Code, rec.Body.String())
		}
		var payloadJSON string
		var tier int
		if qerr := store.Reader().QueryRowContext(ctx,
			`SELECT payload_json, tier FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
			"job:"+tc.jobID,
		).Scan(&payloadJSON, &tier); qerr != nil {
			t.Fatalf("query outbox for %s: %v", tc.jobID, qerr)
		}
		if tier != tc.wantTier {
			t.Fatalf("%s tier=%d, want %d", tc.jobID, tier, tc.wantTier)
		}
		var got struct {
			Type        string `json:"type"`
			Kind        string `json:"kind"`
			Source      string `json:"source"`
			Title       string `json:"title"`
			Body        string `json:"body"`
			Summary     string `json:"summary"`
			JobID       string `json:"job_id"`
			Fingerprint string `json:"fingerprint"`
			Severity    int    `json:"severity"`
			ProjectID   string `json:"project_id"`
		}
		if jerr := json.Unmarshal([]byte(payloadJSON), &got); jerr != nil {
			t.Fatalf("decode payload %s: %v", tc.jobID, jerr)
		}
		if got.Type != tc.wantType || got.Kind != tc.wantKind {
			t.Fatalf("%s type/kind=%s/%s, want %s/%s", tc.jobID, got.Type, got.Kind, tc.wantType, tc.wantKind)
		}
		if got.Source != tc.jobID || got.JobID != tc.jobID || got.Severity != tc.severity || got.Fingerprint == "" {
			t.Fatalf("%s compat fields mismatch: %+v", tc.jobID, got)
		}
		wantTitle := "[" + tc.jobID + "] first line with Bearer [REDACTED]"
		if got.Title != wantTitle {
			t.Fatalf("%s title=%q, want %q", tc.jobID, got.Title, wantTitle)
		}
		wantBody := "first line with Bearer [REDACTED]\nsecond line"
		if got.Body != wantBody || got.Summary != wantBody {
			t.Fatalf("%s body=%q summary=%q, want %q", tc.jobID, got.Body, got.Summary, wantBody)
		}
		if got.ProjectID != tc.projectID {
			t.Fatalf("%s project_id=%q, want %q", tc.jobID, got.ProjectID, tc.projectID)
		}
	}

	// Long multi-byte summary must truncate to exactly 120 runes without splitting a rune.
	longSummary := strings.Repeat("あ", 200)
	if rec := post("/api/v1/incidents/ingest", fmt.Sprintf(`{"job_id":"errors-watch","severity":3,"fingerprint":"fp-long","summary":%q}`, longSummary)); rec.Code != http.StatusOK {
		t.Fatalf("ingest long summary code=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	var longPayloadJSON string
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT payload_json FROM outbox_notifications WHERE external_upsert_key = 'job:errors-watch' AND resolved_at IS NULL ORDER BY id DESC LIMIT 1;`,
	).Scan(&longPayloadJSON); qerr != nil {
		t.Fatalf("query long-summary outbox: %v", qerr)
	}
	var longGot struct {
		Title string `json:"title"`
	}
	if jerr := json.Unmarshal([]byte(longPayloadJSON), &longGot); jerr != nil {
		t.Fatalf("decode long payload: %v", jerr)
	}
	if n := utf8.RuneCountInString(longGot.Title); n != 120 {
		t.Fatalf("long title runes=%d, want 120", n)
	}
	if !utf8.ValidString(longGot.Title) || !strings.HasPrefix(longGot.Title, "[errors-watch] あ") {
		t.Fatalf("long title corrupted: %q", longGot.Title)
	}
}
