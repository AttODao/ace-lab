package server_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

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
