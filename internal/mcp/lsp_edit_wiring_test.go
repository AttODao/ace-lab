package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/policy"
)

func setupMCPLSPServer(t *testing.T, opts ...Option) (*Server, string, string, string) {
	t.Helper()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	blobStore, err := blobs.NewStore(filepath.Join(base, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	dcfg := &config.DaemonConfig{DataDir: base, RuntimeDir: base}
	broker := policy.NewBroker(dcfg)
	srv := NewServer(store, blobStore, broker, opts...)
	t.Cleanup(func() {
		if cerr := srv.Close(); cerr != nil {
			t.Errorf("srv.Close: %v", cerr)
		}
	})
	tok, err := GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	return srv, ws, "sess-lsp-edit", tok
}

func registerEditSession(t *testing.T, srv *Server, sid, tok, ws, mode string) {
	t.Helper()
	pid := "proj-lsp"
	var prof config.ModelBehaviorProfile
	prof.ProfileID = "p-" + mode
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = mode
	st := &SessionState{
		Profile: prof,
		Policy: policy.SessionContext{
			PrimaryProjectID: &pid,
			WorktreePath:     ws,
			Mode:             "act",
			EditStrategyMode: mode,
		},
	}
	if err := srv.RegisterSession(sid, tok, st); err != nil {
		t.Fatalf("RegisterSession(%s): %v", mode, err)
	}
}

func callToolJSON(t *testing.T, srv *Server, sid, tok, name string, args map[string]any) CallToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	res, err := srv.CallToolInProcess(context.Background(), sid, tok, name, raw)
	if err != nil {
		t.Fatalf("CallToolInProcess(%s): %v", name, err)
	}
	return res
}

func TestMCPEditLSPDiagnosticsWiringAllStrategiesAndClose(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, _ := fakeLSPSpec(t, "go-lsp", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	spec.ProjectID = "proj-lsp"

	srv, ws, sid, tok := setupMCPLSPServer(t, WithClock(clock), WithLSPServers([]LSPServerSpec{spec}))

	// 1. action="create" attaches LSP diagnostics on matching .go extension.
	registerEditSession(t, srv, sid, tok, ws, edit.ModeFuzzy4Stage)
	createRes := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "main.go",
		"content": "package main\n// ERR: bad create\n",
	})
	if createRes.IsError {
		t.Fatalf("ace_edit create failed: %+v", createRes)
	}
	createTxt := createRes.Content[0].Text
	if !strings.Contains(createTxt, "LSP diagnostics (main.go: 1 issue):") || !strings.Contains(createTxt, "E100") {
		t.Fatalf("create output missing LSP diagnostics:\n%s", createTxt)
	}

	// 2. fuzzy_4stage edit attaches LSP diagnostics.
	fuzzyRes := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"path":     "main.go",
		"old_text": "// ERR: bad create",
		"new_text": "// ERR: bad fuzzy",
	})
	if fuzzyRes.IsError {
		t.Fatalf("ace_edit fuzzy failed: %+v", fuzzyRes)
	}
	if !strings.Contains(fuzzyRes.Content[0].Text, "LSP diagnostics (main.go: 1 issue):") {
		t.Fatalf("fuzzy output missing LSP diagnostics:\n%s", fuzzyRes.Content[0].Text)
	}

	// 3. hashline edit attaches LSP diagnostics.
	registerEditSession(t, srv, sid+"-hl", tok, ws, edit.ModeHashline)
	readRes := callToolJSON(t, srv, sid+"-hl", tok, "ace_read", map[string]any{
		"path": "main.go",
		"mode": "hashline",
	})
	if readRes.IsError {
		t.Fatalf("ace_read hashline failed: %+v", readRes)
	}
	lines := strings.Split(strings.TrimSpace(readRes.Content[0].Text), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected hashline read output: %q", readRes.Content[0].Text)
	}
	line2Ref, _, ok := strings.Cut(lines[1], "|")
	if !ok {
		t.Fatalf("unexpected hashline format: %q", lines[1])
	}
	hlRes := callToolJSON(t, srv, sid+"-hl", tok, "ace_edit", map[string]any{
		"path":        "main.go",
		"start_ref":   line2Ref,
		"end_ref":     line2Ref,
		"replacement": "// ERR: bad hashline",
	})
	if hlRes.IsError {
		t.Fatalf("ace_edit hashline failed: %+v", hlRes)
	}
	if !strings.Contains(hlRes.Content[0].Text, "LSP diagnostics (main.go: 1 issue):") {
		t.Fatalf("hashline output missing LSP diagnostics:\n%s", hlRes.Content[0].Text)
	}

	// 4. v4a_apply_patch edit attaches LSP diagnostics.
	registerEditSession(t, srv, sid+"-v4a", tok, ws, edit.ModeV4AApplyPatch)
	patch := "*** Begin Patch\n*** Update File: main.go\n@@\n package main\n-// ERR: bad hashline\n+// ERR: bad v4a\n*** End Patch\n"
	v4aRes := callToolJSON(t, srv, sid+"-v4a", tok, "ace_edit", map[string]any{
		"patch": patch,
	})
	if v4aRes.IsError {
		t.Fatalf("ace_edit v4a failed: %+v", v4aRes)
	}
	if !strings.Contains(v4aRes.Content[0].Text, "LSP diagnostics (main.go: 1 issue):") {
		t.Fatalf("v4a output missing LSP diagnostics:\n%s", v4aRes.Content[0].Text)
	}

	// 5. Unmatched extension (.txt) skips LSP cleanly and leaves ActiveClients at 1.
	txtRes := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "notes.txt",
		"content": "ERR: ignored text file\n",
	})
	if txtRes.IsError {
		t.Fatalf("ace_edit notes.txt failed: %+v", txtRes)
	}
	if strings.Contains(txtRes.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("unexpected LSP diagnostics on .txt: %s", txtRes.Content[0].Text)
	}
	if got := srv.lspManager.ActiveClients(); got != 1 {
		t.Fatalf("ActiveClients = %d, want 1", got)
	}

	// 6. Close() shuts down and reaps LSP server processes.
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if got := srv.lspManager.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after Close = %d, want 0", got)
	}
}

func TestMCPEditLSPCrashOrClosedNeverFailsEdit(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, _ := fakeLSPSpec(t, "crash-lsp", "crash", []string{".go"}, 30*time.Second, 2*time.Second)
	spec.ProjectID = "proj-lsp"
	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)

	srv, ws, sid, tok := setupMCPLSPServer(t, WithLSPManager(mgr))
	registerEditSession(t, srv, sid, tok, ws, edit.ModeFuzzy4Stage)

	// Create initializes client (didOpen succeeds).
	r1 := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "app.go",
		"content": "package app\nvar x = 1\n",
	})
	if r1.IsError {
		t.Fatalf("initial create failed: %+v", r1)
	}

	// Second edit triggers didChange -> helper crashes; edit MUST still succeed on disk.
	r2 := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"path":     "app.go",
		"old_text": "var x = 1",
		"new_text": "var x = 2",
	})
	if r2.IsError {
		t.Fatalf("ace_edit should not fail when LSP crashes: %+v", r2)
	}
	raw, err := os.ReadFile(filepath.Join(ws, "app.go"))
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}
	if !strings.Contains(string(raw), "var x = 2") {
		t.Fatalf("app.go edit not persisted: %q", string(raw))
	}

	// Closed LSPManager (ErrLSPManagerClosed) must also never fail an already-succeeded edit.
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	r3 := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"path":     "app.go",
		"old_text": "var x = 2",
		"new_text": "var x = 3",
	})
	if r3.IsError {
		t.Fatalf("ace_edit should not fail when LSP manager is closed: %+v", r3)
	}
	raw, err = os.ReadFile(filepath.Join(ws, "app.go"))
	if err != nil {
		t.Fatalf("read app.go after closed LSP: %v", err)
	}
	if !strings.Contains(string(raw), "var x = 3") {
		t.Fatalf("app.go edit after closed LSP not persisted: %q", string(raw))
	}
}

func TestMCPEditLSPProjectScopingAndProjectlessSkip(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	specA, _, _ := fakeLSPSpec(t, "go-lsp", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	specA.ProjectID = "proj-a"

	srv, ws, _, tok := setupMCPLSPServer(t, WithClock(clock), WithLSPServers([]LSPServerSpec{specA}))

	var prof config.ModelBehaviorProfile
	prof.ProfileID = "p-scope"
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage

	// 1. Projectless session (PrimaryProjectID == nil) must skip LSP with 0 spawns.
	if err := srv.RegisterSession("sess-nil-proj", tok, &SessionState{
		Profile: prof,
		Policy: policy.SessionContext{
			PrimaryProjectID: nil,
			WorktreePath:     ws,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
	}); err != nil {
		t.Fatalf("RegisterSession(nil): %v", err)
	}
	rNil := callToolJSON(t, srv, "sess-nil-proj", tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "nilproj.go",
		"content": "package main\n// ERR: should not run\n",
	})
	if rNil.IsError {
		t.Fatalf("projectless create failed: %+v", rNil)
	}
	if strings.Contains(rNil.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("projectless session unexpectedly got LSP diagnostics:\n%s", rNil.Content[0].Text)
	}
	if got := srv.lspManager.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after projectless edit = %d, want 0", got)
	}

	// 2. Session bound to proj-b (which has no LSP) must NOT trigger proj-a's LSP.
	projB := "proj-b"
	if err := srv.RegisterSession("sess-proj-b", tok, &SessionState{
		Profile: prof,
		Policy: policy.SessionContext{
			PrimaryProjectID: &projB,
			WorktreePath:     ws,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
	}); err != nil {
		t.Fatalf("RegisterSession(proj-b): %v", err)
	}
	rB := callToolJSON(t, srv, "sess-proj-b", tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "projb.go",
		"content": "package main\n// ERR: wrong project\n",
	})
	if rB.IsError {
		t.Fatalf("proj-b create failed: %+v", rB)
	}
	if strings.Contains(rB.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("proj-b session unexpectedly triggered proj-a LSP:\n%s", rB.Content[0].Text)
	}
	if got := srv.lspManager.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after proj-b edit = %d, want 0", got)
	}

	// 3. Session bound to proj-a receives diagnostics cleanly.
	projA := "proj-a"
	if err := srv.RegisterSession("sess-proj-a", tok, &SessionState{
		Profile: prof,
		Policy: policy.SessionContext{
			PrimaryProjectID: &projA,
			WorktreePath:     ws,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
	}); err != nil {
		t.Fatalf("RegisterSession(proj-a): %v", err)
	}
	rA := callToolJSON(t, srv, "sess-proj-a", tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "proja.go",
		"content": "package main\n// ERR: right project\n",
	})
	if rA.IsError {
		t.Fatalf("proj-a create failed: %+v", rA)
	}
	if !strings.Contains(rA.Content[0].Text, "LSP diagnostics (proja.go: 1 issue):") || !strings.Contains(rA.Content[0].Text, "E100") {
		t.Fatalf("proj-a session missing expected LSP diagnostics:\n%s", rA.Content[0].Text)
	}
	if got := srv.lspManager.ActiveClients(); got != 1 {
		t.Fatalf("ActiveClients after proj-a edit = %d, want 1", got)
	}
}

func TestMCPEditLSPSkipsFilesOver4MiBWithoutTruncation(t *testing.T) {
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, _ := fakeLSPSpec(t, "go-lsp", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	spec.ProjectID = "proj-lsp"

	srv, ws, sid, tok := setupMCPLSPServer(t, WithClock(clock), WithLSPServers([]LSPServerSpec{spec}))
	registerEditSession(t, srv, sid, tok, ws, edit.ModeFuzzy4Stage)

	// Build a file strictly larger than 4 MiB with an ERR marker at the start so silent
	// truncation would have triggered a bogus diagnostic and spawned an LSP process.
	header := "package main\n// ERR: oversized file must skip lsp\n// "
	padLen := (4 << 20) + 64 - len(header)
	oversized := header + strings.Repeat("a", padLen) + "\n"
	if len(oversized) <= 4<<20 {
		t.Fatalf("expected oversized len > 4 MiB, got %d", len(oversized))
	}

	res := callToolJSON(t, srv, sid, tok, "ace_edit", map[string]any{
		"action":  "create",
		"path":    "huge.go",
		"content": oversized,
	})
	if res.IsError {
		t.Fatalf("oversized create failed: %+v", res)
	}
	if strings.Contains(res.Content[0].Text, "LSP diagnostics") {
		t.Fatalf("oversized >4 MiB file unexpectedly emitted LSP diagnostics:\n%s", res.Content[0].Text)
	}
	if got := srv.lspManager.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after >4 MiB edit = %d, want 0 (no LSP spawn)", got)
	}
}
