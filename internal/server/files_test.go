package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionFileBrowserViewerAndSecurityBoundaries(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, envConfig{})
	repoDir := env.repoPF
	linkedDir := env.repoDF
	if err := os.WriteFile(filepath.Join(linkedDir, "linked.md"), []byte("# Linked Repo\n"), 0o600); err != nil {
		t.Fatalf("write linked.md: %v", err)
	}

	// Populate sample files in the project worktree: Markdown, interactive HTML mock, PNG, secret, and escaping symlink.
	docsDir := filepath.Join(repoDir, "docs")
	if err := os.MkdirAll(docsDir, 0o700); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	mdPath := filepath.Join(docsDir, "plan.md")
	if err := os.WriteFile(mdPath, []byte("# Plan\n\n- [x] Ready\n"), 0o600); err != nil {
		t.Fatalf("write plan.md: %v", err)
	}
	htmlPath := filepath.Join(docsDir, "mock.html")
	if err := os.WriteFile(htmlPath, []byte("<!doctype html><html><body><script>document.title='ok'</script></body></html>"), 0o600); err != nil {
		t.Fatalf("write mock.html: %v", err)
	}
	var pngBuf bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 184, G: 214, B: 141, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngPath := filepath.Join(docsDir, "shot.png")
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write shot.png: %v", err)
	}
	secretPath := filepath.Join(docsDir, "vault.age")
	if err := os.WriteFile(secretPath, []byte("SECRET_KEY_MATERIAL"), 0o600); err != nil {
		t.Fatalf("write vault.age: %v", err)
	}

	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatalf("write outside.txt: %v", err)
	}
	escapeLink := filepath.Join(docsDir, "escape.txt")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatalf("symlink escape.txt: %v", err)
	}

	// Create a project-scoped session with a linked read-only project.
	createRec := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions", strings.NewReader(`{"primary_project_id":"pf","linked_project_ids":["df"],"title":"File Viewer Test"}`))
	createReq.Header.Set("Content-Type", "application/json")
	env.server.Handler().ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create session status = %d body = %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created session: %v", err)
	}

	// 1. Directory listing excludes denied .age files and escaping symlinks.
	listRec := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+created.ID+"/files?path=docs", nil)
	env.server.Handler().ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list docs status = %d body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		RelPath string             `json:"rel_path"`
		Entries []sessionFileEntry `json:"entries"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list resp: %v", err)
	}
	if listResp.RelPath != "docs" {
		t.Fatalf("rel_path = %q, want docs", listResp.RelPath)
	}
	names := make(map[string]sessionFileEntry)
	for _, e := range listResp.Entries {
		names[e.Name] = e
	}
	if _, ok := names["plan.md"]; !ok {
		t.Fatalf("expected plan.md in entries, got %+v", listResp.Entries)
	}
	if _, ok := names["mock.html"]; !ok {
		t.Fatalf("expected mock.html in entries, got %+v", listResp.Entries)
	}
	if _, ok := names["vault.age"]; ok {
		t.Fatalf("denied .age file leaked in directory listing")
	}
	if _, ok := names["escape.txt"]; ok {
		t.Fatalf("escaping symlink leaked in directory listing")
	}

	// 2. Reading Markdown via file:// URL works cleanly.
	fileRec := httptest.NewRecorder()
	fileURL := "/api/v1/sessions/" + created.ID + "/file?path=" + url.QueryEscape("file://"+mdPath)
	env.server.Handler().ServeHTTP(fileRec, httptest.NewRequest(http.MethodGet, fileURL, nil))
	if fileRec.Code != http.StatusOK {
		t.Fatalf("get plan.md status = %d body = %s", fileRec.Code, fileRec.Body.String())
	}
	var mdResp struct {
		Kind    string `json:"kind"`
		Content string `json:"content"`
		RelPath string `json:"rel_path"`
	}
	if err := json.Unmarshal(fileRec.Body.Bytes(), &mdResp); err != nil {
		t.Fatalf("decode md resp: %v", err)
	}
	if mdResp.Kind != "markdown" || mdResp.RelPath != "docs/plan.md" || !strings.Contains(mdResp.Content, "# Plan") {
		t.Fatalf("unexpected mdResp = %+v", mdResp)
	}

	// 3. HTML raw preview sets opaque sandbox CSP without allow-same-origin; download forces attachment.
	prevRec := httptest.NewRecorder()
	prevURL := "/api/v1/sessions/" + created.ID + "/file/raw?path=" + url.QueryEscape("docs/mock.html") + "&mode=preview"
	env.server.Handler().ServeHTTP(prevRec, httptest.NewRequest(http.MethodGet, prevURL, nil))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("html preview status = %d body = %s", prevRec.Code, prevRec.Body.String())
	}
	csp := prevRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox allow-scripts") || strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "connect-src 'none'") {
		t.Fatalf("unsafe HTML preview CSP: %q", csp)
	}
	if got := prevRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}

	dlRec := httptest.NewRecorder()
	dlURL := "/api/v1/sessions/" + created.ID + "/file/raw?path=" + url.QueryEscape("docs/mock.html")
	env.server.Handler().ServeHTTP(dlRec, httptest.NewRequest(http.MethodGet, dlURL, nil))
	if dlRec.Code != http.StatusOK {
		t.Fatalf("html download status = %d", dlRec.Code)
	}
	if !strings.Contains(dlRec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected attachment disposition for non-preview HTML, got %q", dlRec.Header().Get("Content-Disposition"))
	}

	// 4. Valid PNG served inline with sandbox CSP, and linked repo file is readable.
	pngRec := httptest.NewRecorder()
	pngURL := "/api/v1/sessions/" + created.ID + "/file/raw?path=" + url.QueryEscape("docs/shot.png")
	env.server.Handler().ServeHTTP(pngRec, httptest.NewRequest(http.MethodGet, pngURL, nil))
	if pngRec.Code != http.StatusOK || pngRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("png raw status=%d ct=%q", pngRec.Code, pngRec.Header().Get("Content-Type"))
	}

	linkedRec := httptest.NewRecorder()
	linkedURL := "/api/v1/sessions/" + created.ID + "/file?root=linked:df&path=linked.md"
	env.server.Handler().ServeHTTP(linkedRec, httptest.NewRequest(http.MethodGet, linkedURL, nil))
	if linkedRec.Code != http.StatusOK || !strings.Contains(linkedRec.Body.String(), "# Linked Repo") {
		t.Fatalf("linked repo file status=%d body=%s", linkedRec.Code, linkedRec.Body.String())
	}

	// 5. Security rejections: traversal, escaping symlink, deny glob (.age), outside file.
	for _, bad := range []string{"../outside.txt", "docs/escape.txt", "docs/vault.age", outsideFile, ".git/config"} {
		rec := httptest.NewRecorder()
		u := "/api/v1/sessions/" + created.ID + "/file?path=" + url.QueryEscape(bad)
		env.server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("path %q returned status %d, want 403 Forbidden (body=%s)", bad, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "SECRET") {
			t.Fatalf("path %q leaked secret content in error response", bad)
		}
	}
}
