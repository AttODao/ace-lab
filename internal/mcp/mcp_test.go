package mcp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

type stubExec struct {
	out   string
	calls atomic.Int64
}

func (se *stubExec) SubmitOrRun(_ context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	se.calls.Add(1)
	if se.out != "" {
		return mcp.ExecResult{Status: "passed", ExitCode: 0, Output: se.out}, nil
	}
	return mcp.ExecResult{Status: "passed", ExitCode: 0, Output: "ran:" + req.Cmd}, nil
}

type recordingPub struct {
	mu       sync.Mutex
	events   []mcp.EventNotification
	onNotify func(mcp.EventNotification)
}

func (rp *recordingPub) Publish(ev mcp.EventNotification) {
	rp.mu.Lock()
	rp.events = append(rp.events, ev)
	cb := rp.onNotify
	rp.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

func (rp *recordingPub) snapshot() []mcp.EventNotification {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	out := make([]mcp.EventNotification, len(rp.events))
	copy(out, rp.events)
	return out
}

func setupMCPFixture(t *testing.T, prof config.ModelBehaviorProfile, projectless bool, execSub mcp.ExecSubmitter, extraOpts ...mcp.Option) (*mcp.Server, *db.Store, *blobs.Store, string, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgDir := filepath.Join(root, "cfg")
	dataDir := filepath.Join(root, "data")
	runDir := filepath.Join(root, "run")
	wt := filepath.Join(root, "wt")
	for _, d := range []string{home, cfgDir, dataDir, runDir, wt} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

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

	now := time.Now().Unix()
	var projID *string
	if !projectless {
		pid := "proj-1"
		projID = &pid
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
			VALUES (?, 'DM', 'app', 'demo', ?, 'aqua', ?);`, pid, wt, now); err != nil {
			t.Fatalf("insert project: %v", err)
		}
	}
	sid := "01JTESTSESSION000000000001"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, ?, 'MCP Test', 'interactive', ?, 'eng', 'mdl', 'prof', ?);`, sid, projID, wt, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:   dataDir,
		Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	}, policy.WithConfigDir(cfgDir), policy.WithHomeDir(home))

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	opts := []mcp.Option{mcp.WithExecSubmitter(execSub), mcp.WithEventPublisher(&recordingPub{})}
	opts = append(opts, extraOpts...)
	srv := mcp.NewServer(store, blobStore, broker, opts...)
	state := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              sid,
			PrimaryProjectID:       projID,
			WorktreePath:           wt,
			Mode:                   "act",
			EditStrategyMode:       prof.EditStrategy.Mode,
			BlockShellFileMutation: prof.EditStrategy.BlockShellFileMutation,
		},
		Profile: prof,
		TurnSeq: 1,
	}
	if err := srv.RegisterSession(sid, tok, state); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	return srv, store, blobStore, sid, tok, wt
}

func callMCPTool(t *testing.T, srv *mcp.Server, sid, name string, args any) mcp.CallToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	params, err := json.Marshal(map[string]any{
		"name":      name,
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  params,
	})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp.Error)
	}
	res, ok := resp.Result.(mcp.CallToolResult)
	if !ok {
		t.Fatalf("unexpected result type %T", resp.Result)
	}
	return res
}

func toolNames(prof config.ModelBehaviorProfile) []string {
	defs := mcp.ListTools(prof)
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func TestMCPProtocolAuthToolPresetsPlanGateAndHandoffValidation(t *testing.T) {
	// 1. Lexicographical tool presets & read_only omission.
	var minProf, stdProf, roMinProf, roStdProf config.ModelBehaviorProfile
	minProf.ToolPreset.Preset = "minimal"
	minProf.EditStrategy.Mode = edit.ModeHashline
	minProf.EditStrategy.MaxSingleEditLines = 50
	minProf.WorkflowPolicy.RequirePlanAboveFiles = 3

	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	roMinProf.ToolPreset.Preset = "minimal"
	roMinProf.EditStrategy.Mode = edit.ModeReadOnly
	roStdProf.ToolPreset.Preset = "standard"
	roStdProf.EditStrategy.Mode = edit.ModeReadOnly

	wantMin := []string{"ace_edit", "ace_exec", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}
	wantStd := []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}
	wantROMin := []string{"ace_exec", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}
	wantROStd := []string{"ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}

	if got := toolNames(minProf); !reflect.DeepEqual(got, wantMin) {
		t.Fatalf("minimal tools = %v, want %v", got, wantMin)
	}
	if got := toolNames(stdProf); !reflect.DeepEqual(got, wantStd) {
		t.Fatalf("standard tools = %v, want %v", got, wantStd)
	}
	if got := toolNames(roMinProf); !reflect.DeepEqual(got, wantROMin) {
		t.Fatalf("read_only minimal tools = %v, want %v", got, wantROMin)
	}
	if got := toolNames(roStdProf); !reflect.DeepEqual(got, wantROStd) {
		t.Fatalf("read_only standard tools = %v, want %v", got, wantROStd)
	}

	// 1b. Verify complete JSON schemas on ace_request_handoff, ace_macro, and strategy-tailored ace_edit.
	var v4aProf config.ModelBehaviorProfile
	v4aProf.ToolPreset.Preset = "minimal"
	v4aProf.EditStrategy.Mode = edit.ModeV4AApplyPatch
	findTool := func(defs []mcp.ToolDefinition, name string) mcp.ToolDefinition {
		t.Helper()
		for _, d := range defs {
			if d.Name == name {
				return d
			}
		}
		t.Fatalf("tool %q missing from %v", name, defs)
		return mcp.ToolDefinition{}
	}
	macroSchema := findTool(mcp.ListTools(stdProf), "ace_macro").InputSchema
	if macroSchema["type"] != "object" || !reflect.DeepEqual(macroSchema["required"], []string{"action"}) {
		t.Fatalf("unexpected ace_macro schema root: %+v", macroSchema)
	}
	mProps := macroSchema["properties"].(map[string]any)
	actionProp := mProps["action"].(map[string]any)
	if actionProp["type"] != "string" || !reflect.DeepEqual(actionProp["enum"], []string{"list", "inspect", "run"}) {
		t.Fatalf("unexpected ace_macro action schema: %+v", actionProp)
	}
	if nameProp := mProps["name"].(map[string]any); nameProp["type"] != "string" {
		t.Fatalf("unexpected ace_macro name schema: %+v", nameProp)
	}
	argsProp := mProps["args"].(map[string]any)
	if argsProp["type"] != "object" || !reflect.DeepEqual(argsProp["additionalProperties"], map[string]any{"type": "string"}) {
		t.Fatalf("unexpected ace_macro args schema: %+v", argsProp)
	}
	handoffSchema := findTool(mcp.ListTools(minProf), "ace_request_handoff").InputSchema
	hProps := handoffSchema["properties"].(map[string]any)
	qrSchema := hProps["quick_replies"].(map[string]any)
	if qrSchema["minItems"] != 2 || qrSchema["maxItems"] != 4 || qrSchema["items"] == nil {
		t.Fatalf("incomplete quick_replies schema: %+v", qrSchema)
	}
	if hProps["commands"].(map[string]any)["items"] == nil {
		t.Fatalf("commands schema missing items: %+v", hProps["commands"])
	}
	if hProps["verify_probe"].(map[string]any)["properties"] == nil {
		t.Fatalf("verify_probe schema missing properties: %+v", hProps["verify_probe"])
	}
	hashEdit := findTool(mcp.ListTools(minProf), "ace_edit").InputSchema
	if !reflect.DeepEqual(hashEdit["required"].([]string), []string{"path"}) {
		t.Fatalf("hashline ace_edit required=%v", hashEdit["required"])
	}
	hashProps := hashEdit["properties"].(map[string]any)
	if !reflect.DeepEqual(hashProps["action"].(map[string]any)["enum"], []string{"edit", "create", "delete"}) {
		t.Fatalf("hashline ace_edit action enum=%v", hashProps["action"])
	}
	if hashProps["content"].(map[string]any)["type"] != "string" {
		t.Fatalf("hashline ace_edit content schema=%v", hashProps["content"])
	}
	v4aEditReq := findTool(mcp.ListTools(v4aProf), "ace_edit").InputSchema["required"].([]string)
	if !reflect.DeepEqual(v4aEditReq, []string{"patch"}) {
		t.Fatalf("v4a ace_edit required=%v", v4aEditReq)
	}
	fuzzyEdit := findTool(mcp.ListTools(stdProf), "ace_edit").InputSchema
	if !reflect.DeepEqual(fuzzyEdit["required"].([]string), []string{"path"}) {
		t.Fatalf("fuzzy ace_edit required=%v", fuzzyEdit["required"])
	}
	fuzzyProps := fuzzyEdit["properties"].(map[string]any)
	if !reflect.DeepEqual(fuzzyProps["action"].(map[string]any)["enum"], []string{"edit", "create", "delete"}) {
		t.Fatalf("fuzzy ace_edit action enum=%v", fuzzyProps["action"])
	}
	if fuzzyProps["content"].(map[string]any)["type"] != "string" {
		t.Fatalf("fuzzy ace_edit content schema=%v", fuzzyProps["content"])
	}

	// 2. Per-session IPC bearer token authentication on tools/call (exact JSON error schema + 0 execs).
	execStub := &stubExec{}
	srv, store, _, sid, tokA, wt := setupMCPFixture(t, minProf, false, execStub)
	tokB, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken B: %v", err)
	}
	if err := srv.RegisterSession("session-B", tokB, &mcp.SessionState{
		Policy:  policy.SessionContext{SessionID: "session-B", WorktreePath: wt},
		Profile: minProf,
	}); err != nil {
		t.Fatalf("register session-B: %v", err)
	}
	handler := srv.NewIPCHandler()
	execBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ace_exec","arguments":{"cmd":"echo hi"}}}`
	authCases := []struct {
		name     string
		auth     string
		sid      string
		wantSt   int
		wantCode string
	}{
		{"missing_token", "", sid, http.StatusUnauthorized, "unauthorized"},
		{"wrong_token", "Bearer deadbeef", sid, http.StatusForbidden, "forbidden"},
		{"cross_session_token", "Bearer " + tokB, sid, http.StatusForbidden, "forbidden"},
	}
	for _, tc := range authCases {
		t.Run("auth/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewBufferString(execBody))
			req.Header.Set("X-Ace-Session-ID", tc.sid)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantSt {
				t.Fatalf("status=%d, want %d (body=%s)", rec.Code, tc.wantSt, rec.Body.String())
			}
			var errEnv struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if jerr := json.Unmarshal(rec.Body.Bytes(), &errEnv); jerr != nil {
				t.Fatalf("decode error JSON %q: %v", rec.Body.String(), jerr)
			}
			if errEnv.Error.Code != tc.wantCode || errEnv.Error.Message == "" {
				t.Fatalf("error envelope = %+v, want code=%q non-empty message", errEnv, tc.wantCode)
			}
			if execStub.calls.Load() != 0 {
				t.Fatalf("execStub.calls=%d on rejected auth %s, want 0", execStub.calls.Load(), tc.name)
			}
		})
	}
	// Valid token succeeds on tools/call ace_exec; ace_edit auth rejections leave file untouched.
	validReq := httptest.NewRequest(http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewBufferString(execBody))
	validReq.Header.Set("X-Ace-Session-ID", sid)
	validReq.Header.Set("Authorization", "Bearer "+tokA)
	validRec := httptest.NewRecorder()
	handler.ServeHTTP(validRec, validReq)
	if validRec.Code != http.StatusOK || execStub.calls.Load() != 1 {
		t.Fatalf("valid ace_exec got status=%d calls=%d body=%s", validRec.Code, execStub.calls.Load(), validRec.Body.String())
	}

	// 3. ace_read emits line:hash4| prefixes in hashline mode.
	f1 := filepath.Join(wt, "f1.txt")
	f2 := filepath.Join(wt, "f2.txt")
	f3 := filepath.Join(wt, "f3.txt")
	for _, f := range []string{f1, f2, f3} {
		if err := os.WriteFile(f, []byte("orig\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	origRef := "1:" + edit.Hash4("orig")
	editBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ace_edit","arguments":{"path":"f1.txt","start_ref":%q,"end_ref":%q,"replacement":"pwn"}}}`, origRef, origRef)
	for _, tc := range authCases {
		req := httptest.NewRequest(http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewBufferString(editBody))
		req.Header.Set("X-Ace-Session-ID", tc.sid)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.wantSt {
			t.Fatalf("ace_edit auth %s status=%d, want %d", tc.name, rec.Code, tc.wantSt)
		}
		if got, err := os.ReadFile(f1); err != nil || string(got) != "orig\n" {
			t.Fatalf("f1 mutated on rejected ace_edit auth %s: (%q, %v)", tc.name, got, err)
		}
	}
	readRes := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "f1.txt", "mode": "hashline"})
	if readRes.IsError {
		t.Fatalf("ace_read failed: %s", readRes.Content[0].Text)
	}
	wantHash := "1:" + edit.Hash4("orig") + "| orig\n"
	if readRes.Content[0].Text != wantHash {
		t.Fatalf("hashline ace_read got %q, want %q", readRes.Content[0].Text, wantHash)
	}

	// 4. require_plan_above_files = 3: File 1 & File 2 ok, File 3 rejected (0 bytes changed) until RecordPlan.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "f1.txt", "start_ref": origRef, "end_ref": origRef, "replacement": "edit1"}); r.IsError {
		t.Fatalf("edit f1 failed: %s", r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "f2.txt", "start_ref": origRef, "end_ref": origRef, "replacement": "edit2"}); r.IsError {
		t.Fatalf("edit f2 failed: %s", r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "f3.txt", "start_ref": origRef, "end_ref": origRef, "replacement": "blocked"}); !r.IsError {
		t.Fatalf("expected f3 edit blocked by require_plan_above_files=3")
	}
	if got, err := os.ReadFile(f3); err != nil || string(got) != "orig\n" {
		t.Fatalf("f3 mutated while plan gate blocked: (%q, %v)", got, err)
	}
	if !srv.RecordPlan(sid) {
		t.Fatal("RecordPlan returned false")
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "f3.txt", "start_ref": origRef, "end_ref": origRef, "replacement": "edit3"}); r.IsError {
		t.Fatalf("edit f3 after plan failed: %s", r.Content[0].Text)
	}

	// 5. ace_request_handoff schema, Japanese rune bounds, risk_badge override, and Check #1.
	countCards := func() int {
		var n int
		if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM handoff_cards;`).Scan(&n); err != nil {
			t.Fatalf("count handoff_cards: %v", err)
		}
		return n
	}
	baseReplies := []mcp.QuickReply{
		{ID: "ok", Label: strings.Repeat("あ", 18), ReplyText: "proceed", Intent: "confirm", ActionMode: "send", RunVerifyProbe: true},
		{ID: "no", Label: "後で対応", ReplyText: "defer", Intent: "defer", ActionMode: "send", RunVerifyProbe: false},
	}
	// Reject 121-rune title.
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":         strings.Repeat("漢", 121),
		"reason":        "need user",
		"quick_replies": baseReplies,
	}); !r.IsError {
		t.Fatal("expected 121-rune title rejected")
	}
	// Reject 1 and 5 quick_replies.
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r", "quick_replies": baseReplies[:1],
	}); !r.IsError {
		t.Fatal("expected 1 quick_reply rejected")
	}
	five := []mcp.QuickReply{
		{ID: "a", Label: "a", ReplyText: "r", Intent: "confirm", ActionMode: "send"},
		{ID: "b", Label: "b", ReplyText: "r", Intent: "defer", ActionMode: "send"},
		{ID: "c", Label: "c", ReplyText: "r", Intent: "branch", ActionMode: "send"},
		{ID: "d", Label: "d", ReplyText: "r", Intent: "error", ActionMode: "prefill_input"},
		{ID: "e", Label: "e", ReplyText: "r", Intent: "defer", ActionMode: "send"},
	}
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r", "quick_replies": five,
	}); !r.IsError {
		t.Fatal("expected 5 quick_replies rejected")
	}
	// Reject duplicate reply ID.
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r",
		"quick_replies": []mcp.QuickReply{
			{ID: "dup", Label: "a", ReplyText: "r", Intent: "confirm", ActionMode: "send"},
			{ID: "dup", Label: "b", ReplyText: "r", Intent: "defer", ActionMode: "send"},
		},
	}); !r.IsError {
		t.Fatal("expected duplicate reply ID rejected")
	}
	// Reject 19-rune Japanese label.
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r",
		"quick_replies": []mcp.QuickReply{
			{ID: "ok", Label: strings.Repeat("あ", 19), ReplyText: "r", Intent: "confirm", ActionMode: "send"},
			{ID: "no", Label: "後で", ReplyText: "r", Intent: "defer", ActionMode: "send"},
		},
	}); !r.IsError {
		t.Fatal("expected 19-rune Japanese label rejected")
	}
	// Reject run_verify_probe: true when intent != confirm or action_mode != send.
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r",
		"quick_replies": []mcp.QuickReply{
			{ID: "err", Label: "失敗", ReplyText: "r", Intent: "error", ActionMode: "send", RunVerifyProbe: true},
			{ID: "no", Label: "後で", ReplyText: "r", Intent: "defer", ActionMode: "send"},
		},
	}); !r.IsError {
		t.Fatal("expected run_verify_probe on intent=error rejected")
	}
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title": "t", "reason": "r",
		"quick_replies": []mcp.QuickReply{
			{ID: "ok", Label: "確認", ReplyText: "r", Intent: "confirm", ActionMode: "prefill_input", RunVerifyProbe: true},
			{ID: "no", Label: "後で", ReplyText: "r", Intent: "defer", ActionMode: "send"},
		},
	}); !r.IsError {
		t.Fatal("expected run_verify_probe on action_mode=prefill_input rejected")
	}
	// Policy Broker Check #1 rejects mutating verify_probe (0 rows inserted!).
	if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":         "t",
		"reason":        "r",
		"verify_probe":  map[string]any{"cmd": "sudo rm -rf /", "timeout_sec": 30},
		"quick_replies": baseReplies,
	}); !r.IsError {
		t.Fatal("expected mutating verify_probe rejected by Check #1")
	}
	// P2-1 negative handoff validations (verify_probe missing/invalid fields, blank label, empty command).
	handoffBadCases := []struct {
		name string
		args map[string]any
	}{
		{"empty_probe_cmd", map[string]any{"title": "t", "reason": "r", "verify_probe": map[string]any{"cmd": "   ", "timeout_sec": 10}, "quick_replies": baseReplies}},
		{"zero_timeout", map[string]any{"title": "t", "reason": "r", "verify_probe": map[string]any{"cmd": "git status", "timeout_sec": 0}, "quick_replies": baseReplies}},
		{"bad_backend", map[string]any{"title": "t", "reason": "r", "verify_probe": map[string]any{"cmd": "git status", "backend": "cloud", "timeout_sec": 10}, "quick_replies": baseReplies}},
		{"bad_lock_class", map[string]any{"title": "t", "reason": "r", "verify_probe": map[string]any{"cmd": "git status", "lock_class": "device:", "timeout_sec": 10}, "quick_replies": baseReplies}},
		{"run_probe_without_probe", map[string]any{"title": "t", "reason": "r", "quick_replies": baseReplies}},
		{"whitespace_label", map[string]any{"title": "t", "reason": "r", "quick_replies": []mcp.QuickReply{{ID: "a", Label: "   ", ReplyText: "r", Intent: "confirm", ActionMode: "send"}, {ID: "b", Label: "ok", ReplyText: "r", Intent: "defer", ActionMode: "send"}}}},
		{"empty_command_cmd", map[string]any{"title": "t", "reason": "r", "commands": []map[string]any{{"cmd": "   "}}, "quick_replies": []mcp.QuickReply{{ID: "a", Label: "ok", ReplyText: "r", Intent: "confirm", ActionMode: "send"}, {ID: "b", Label: "no", ReplyText: "r", Intent: "defer", ActionMode: "send"}}}},
	}
	for _, tc := range handoffBadCases {
		if r := callMCPTool(t, srv, sid, "ace_request_handoff", tc.args); !r.IsError {
			t.Fatalf("handoff case %s unexpectedly succeeded", tc.name)
		}
	}
	if got := countCards(); got != 0 {
		t.Fatalf("handoff_cards count=%d after rejections, want 0", got)
	}

	// Valid 120-rune Japanese title + 18-rune Japanese label + spoofed risk_badge overridden server-side.
	okRes := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
		"title":  strings.Repeat("漢", 120),
		"reason": "manual restart",
		"commands": []map[string]any{
			{"cmd": "sudo systemctl restart foo", "copyable": true, "risk_badge": "standard"},
			{"cmd": "git status --short", "copyable": true, "risk_badge": "privileged_or_destructive"},
		},
		"verify_probe":  map[string]any{"cmd": "git status --short", "backend": "local", "lock_class": "light", "timeout_sec": 30},
		"quick_replies": baseReplies,
	})
	if okRes.IsError {
		t.Fatalf("valid ace_request_handoff failed: %s", okRes.Content[0].Text)
	}
	var parsedResp struct {
		CardID   string               `json:"card_id"`
		Commands []mcp.HandoffCommand `json:"commands"`
	}
	if err := json.Unmarshal([]byte(okRes.Content[0].Text), &parsedResp); err != nil {
		t.Fatalf("unmarshal handoff resp: %v", err)
	}
	if parsedResp.Commands[0].RiskBadge != "privileged_or_destructive" {
		t.Fatalf("sudo command risk_badge=%q, want privileged_or_destructive", parsedResp.Commands[0].RiskBadge)
	}
	if parsedResp.Commands[1].RiskBadge != "standard" {
		t.Fatalf("benign command risk_badge=%q, want standard", parsedResp.Commands[1].RiskBadge)
	}
	if got := countCards(); got != 1 {
		t.Fatalf("handoff_cards count=%d, want 1", got)
	}

	// 6. ace_fact_append rejected on Projectless session (isError: true).
	pSrv, _, _, pSID, _, _ := setupMCPFixture(t, stdProf, true, &stubExec{})
	factRes := callMCPTool(t, pSrv, pSID, "ace_fact_append", map[string]string{"entry": "should fail"})
	if !factRes.IsError {
		t.Fatal("expected ace_fact_append rejected on Projectless session")
	}
}

func TestMCPOutputTruncationAnd16KiBCASSpill(t *testing.T) {
	var lines []string
	// 500 lines x ~98 bytes each = ~49 KiB (> 48 KiB > 16 KiB zstd threshold).
	for i := 1; i <= 500; i++ {
		lines = append(lines, fmt.Sprintf("LINE-%04d %s", i, strings.Repeat("X", 88)))
	}
	fullOutput := strings.Join(lines, "\n") + "\n"
	if len(fullOutput) <= 48*1024 {
		t.Fatalf("fixture size %d <= 48 KiB", len(fullOutput))
	}

	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "minimal"
	prof.ToolPreset.ToolOutputMaxLines = 40
	prof.EditStrategy.Mode = edit.ModeHashline

	pub := &recordingPub{}
	fakeClock := config.NewFakeClock(time.Unix(1700004000, 0).UTC())
	srv, store, blobStore, sid, _, _ := setupMCPFixture(t, prof, false, &stubExec{out: fullOutput}, mcp.WithEventPublisher(pub), mcp.WithClock(fakeClock))
	res := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": "emit-large"})
	if res.IsError {
		t.Fatalf("ace_exec failed: %s", res.Content[0].Text)
	}

	published := pub.snapshot()
	if len(published) != 1 {
		t.Fatalf("published tool_group notifications = %d, want 1 (%+v)", len(published), published)
	}
	if published[0].Kind != "tool_group" || published[0].Layer != 2 || published[0].CreatedAt != fakeClock.Now().Unix() || published[0].SessionID != sid || published[0].TurnSeq != 1 || published[0].Seq <= 0 {
		t.Fatalf("unexpected tool_group EventNotification: %+v", published[0])
	}

	gotLines := strings.Split(res.Content[0].Text, "\n")
	if len(gotLines) > 41 {
		t.Fatalf("returned line count=%d, want <= 41", len(gotLines))
	}
	if len(gotLines) != 41 {
		t.Fatalf("returned line count=%d, want 41 (20 head + banner + 20 tail)", len(gotLines))
	}
	banner := gotLines[20]
	if !strings.Contains(banner, "cas:sha256:") {
		t.Fatalf("truncation banner missing cas:sha256 ref: %q", banner)
	}

	// Verify DB event has bare 64-hex payload_blob_sha256 and CAS blob matches byte-for-byte.
	var storedSHA, relPath, comp string
	if err := store.Reader().QueryRowContext(context.Background(), `
		SELECT e.payload_blob_sha256, a.storage_rel_path, a.compression
		FROM events e
		JOIN attachments a ON a.sha256 = e.payload_blob_sha256
		WHERE e.session_id = ? AND e.kind = 'tool_group'
		ORDER BY e.seq DESC LIMIT 1;`, sid).Scan(&storedSHA, &relPath, &comp); err != nil {
		t.Fatalf("query spilled event/attachment: %v", err)
	}
	if !blobs.IsBareSHA256Hex(storedSHA) {
		t.Fatalf("stored payload_blob_sha256 %q is not bare 64-hex", storedSHA)
	}
	if !strings.Contains(banner, "cas:sha256:"+storedSHA) {
		t.Fatalf("banner %q does not match stored sha256 %q", banner, storedSHA)
	}
	if comp != blobs.CompressionZstd {
		t.Fatalf("compression=%q, want zstd", comp)
	}
	gotBlob, err := blobStore.Get(relPath, comp)
	if err != nil {
		t.Fatalf("blobs.Get: %v", err)
	}
	if string(gotBlob) != fullOutput {
		t.Fatalf("CAS blob content mismatch: got %d bytes, want %d bytes", len(gotBlob), len(fullOutput))
	}

	// Long-line (> 16 KiB within <= maxLines) and line-truncated-still->16KiB cases must stay <= 16 KiB inline.
	longLine := strings.Repeat("漢", 2000) // 6000 bytes per line (valid UTF-8)
	longLines := make([]string, 8)
	for i := range longLines {
		longLines[i] = fmt.Sprintf("L%d:%s", i, longLine)
	}
	longOut := strings.Join(longLines, "\n") + "\n" // ~48 KiB in 8 lines (<= maxLines=40)
	srvLong, storeLong, blobLong, sidLong, _, _ := setupMCPFixture(t, prof, false, &stubExec{out: longOut})
	longRes := callMCPTool(t, srvLong, sidLong, "ace_exec", map[string]string{"cmd": "emit-long-lines"})
	if longRes.IsError {
		t.Fatalf("ace_exec long lines failed: %s", longRes.Content[0].Text)
	}
	longText := longRes.Content[0].Text
	if len(longText) > blobs.ZstdThresholdBytes {
		t.Fatalf("long-line inline output=%d bytes > %d", len(longText), blobs.ZstdThresholdBytes)
	}
	if !utf8.ValidString(longText) || !strings.Contains(longText, "cas:sha256:") {
		t.Fatalf("long-line output invalid UTF-8 or missing cas ref")
	}
	var longSHA, longRel, longComp string
	if err := storeLong.Reader().QueryRowContext(context.Background(), `
		SELECT e.payload_blob_sha256, a.storage_rel_path, a.compression
		FROM events e JOIN attachments a ON a.sha256 = e.payload_blob_sha256
		WHERE e.session_id = ? AND e.kind = 'tool_group'
		ORDER BY e.seq DESC LIMIT 1;`, sidLong).Scan(&longSHA, &longRel, &longComp); err != nil {
		t.Fatalf("query long-line blob: %v", err)
	}
	if gotLongBlob, err := blobLong.Get(longRel, longComp); err != nil || string(gotLongBlob) != longOut {
		t.Fatalf("long-line blob round-trip failed: err=%v len=%d want=%d", err, len(gotLongBlob), len(longOut))
	}
	if !strings.Contains(longText, "cas:sha256:"+longSHA) {
		t.Fatalf("long-line banner missing sha256 %s", longSHA)
	}

	// Over-maxLines AND still > 16 KiB after line truncation.
	bigLines := make([]string, 60)
	for i := range bigLines {
		bigLines[i] = fmt.Sprintf("B%02d:%s", i, strings.Repeat("Z", 1024))
	}
	bigOut := strings.Join(bigLines, "\n") + "\n"
	srvBig, _, _, sidBig, _, _ := setupMCPFixture(t, prof, false, &stubExec{out: bigOut})
	bigRes := callMCPTool(t, srvBig, sidBig, "ace_exec", map[string]string{"cmd": "emit-big-lines"})
	if bigRes.IsError || len(bigRes.Content[0].Text) > blobs.ZstdThresholdBytes || !strings.Contains(bigRes.Content[0].Text, "cas:sha256:") {
		t.Fatalf("big-lines truncation failed: err=%v len=%d", bigRes.IsError, len(bigRes.Content[0].Text))
	}

	// Nil blobs.Store must fail closed when output > 16 KiB.
	broker := policy.NewBroker(&config.DaemonConfig{DataDir: t.TempDir()})
	noBlobSrv := mcp.NewServer(nil, nil, broker, mcp.WithExecSubmitter(&stubExec{out: longOut}))
	if err := noBlobSrv.RegisterSession("nb1", "tok", &mcp.SessionState{
		Policy:  policy.SessionContext{SessionID: "nb1", WorktreePath: t.TempDir(), Mode: "act"},
		Profile: prof,
	}); err != nil {
		t.Fatalf("register nb1: %v", err)
	}
	if r := callMCPTool(t, noBlobSrv, "nb1", "ace_exec", map[string]string{"cmd": "emit"}); !r.IsError {
		t.Fatal("expected nil blobs.Store to return isError=true for >16KiB output")
	}
}

func TestMCPWave2AuditFixesAndTransports(t *testing.T) {
	// 1. ace_exec validates backend/lock_class and runs Policy Broker BEFORE SubmitOrRun.
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	stdProf.EditStrategy.MaxSingleEditLines = 5
	stdProf.EditStrategy.BlockShellFileMutation = true
	stdProf.WorkflowPolicy.RequirePlanAboveFiles = 2
	execStub := &stubExec{}
	srv, _, _, sid, tok, wt := setupMCPFixture(t, stdProf, false, execStub)

	badExecs := []map[string]string{
		{"cmd": "echo ok", "backend": "invalid"},
		{"cmd": "echo ok", "lock_class": "medium"},
		{"cmd": "echo ok", "lock_class": "device:"},
		{"cmd": "rm -rf foo"},
		{"cmd": "sudo id"},
	}
	for _, args := range badExecs {
		if r := callMCPTool(t, srv, sid, "ace_exec", args); !r.IsError {
			t.Fatalf("ace_exec %v unexpectedly succeeded", args)
		}
	}
	if execStub.calls.Load() != 0 {
		t.Fatalf("execStub.calls=%d on rejected ace_exec calls, want 0", execStub.calls.Load())
	}

	// 2. replanRequired block -> RecordPlan clears it -> AdvanceTurn resets plan tracking.
	target := filepath.Join(wt, "a.txt")
	target2 := filepath.Join(wt, "b.txt")
	for _, p := range []string{target, target2} {
		if err := os.WriteFile(p, []byte("one\ntwo\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	if !srv.UpdateSessionPolicy(sid, func(pc *policy.SessionContext) { pc.ReplanRequired = true }) {
		t.Fatal("UpdateSessionPolicy failed")
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "a.txt", "old_text": "one", "new_text": "ONE"}); !r.IsError {
		t.Fatal("expected edit blocked while ReplanRequired=true")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "one\ntwo\n" {
		t.Fatalf("a.txt mutated while ReplanRequired: (%q, %v)", got, err)
	}
	if !srv.RecordPlan(sid) {
		t.Fatal("RecordPlan failed")
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "a.txt", "old_text": "one", "new_text": "ONE"}); r.IsError {
		t.Fatalf("edit after RecordPlan failed: %s", r.Content[0].Text)
	}
	// MaxSingleEditLines=5 enforcement.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "a.txt", "old_text": "ONE", "new_text": "1\n2\n3\n4\n5\n6"}); !r.IsError {
		t.Fatal("expected MaxSingleEditLines=5 rejection")
	}
	// AdvanceTurn resets PlanRecorded/EditedFiles; concurrent edits serialize safely under -race.
	if !srv.AdvanceTurn(sid, 2) {
		t.Fatal("AdvanceTurn failed")
	}
	var wg sync.WaitGroup
	var okEdits atomic.Int64
	start := make(chan struct{})
	for _, rel := range []string{"a.txt", "b.txt"} {
		wg.Add(1)
		go func(f string) {
			defer wg.Done()
			<-start
			oldLine := "ONE"
			if f == "b.txt" {
				oldLine = "one"
			}
			r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": f, "old_text": oldLine, "new_text": "CONC"})
			if !r.IsError {
				okEdits.Add(1)
			}
		}(rel)
	}
	close(start)
	wg.Wait()
	if okEdits.Load() != 1 {
		t.Fatalf("concurrent edits with RequirePlanAboveFiles=2: okEdits=%d, want 1", okEdits.Load())
	}

	// 3. v4a_apply_patch via ace_edit.
	var v4aProf config.ModelBehaviorProfile
	v4aProf.ToolPreset.Preset = "standard"
	v4aProf.EditStrategy.Mode = edit.ModeV4AApplyPatch
	v4aProf.EditStrategy.MaxSingleEditLines = 20
	vSrv, _, _, vSID, _, vWT := setupMCPFixture(t, v4aProf, false, &stubExec{})
	patch := "*** Begin Patch\n*** Add File: created.txt\n+hello\n*** End Patch\n"
	if r := callMCPTool(t, vSrv, vSID, "ace_edit", map[string]string{"patch": patch}); r.IsError {
		t.Fatalf("v4a ace_edit failed: %s", r.Content[0].Text)
	}
	if got, err := os.ReadFile(filepath.Join(vWT, "created.txt")); err != nil || string(got) != "hello\n" {
		t.Fatalf("created.txt got (%q, %v)", got, err)
	}

	// 4. ace_read hardening: invalid mode, directory, FIFO, NUL binary, invalid UTF-8.
	if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "a.txt", "mode": "bogus"}); !r.IsError {
		t.Fatal("expected invalid ace_read mode rejected")
	}
	subDir := filepath.Join(wt, "adir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir adir: %v", err)
	}
	if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "adir"}); !r.IsError {
		t.Fatal("expected dir ace_read rejected")
	}
	fifoPath := filepath.Join(wt, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "pipe.fifo"}); !r.IsError {
		t.Fatal("expected FIFO ace_read rejected")
	}
	if err := os.WriteFile(filepath.Join(wt, "bin.dat"), []byte("a\x00b"), 0o644); err != nil {
		t.Fatalf("write bin.dat: %v", err)
	}
	if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "bin.dat"}); !r.IsError {
		t.Fatal("expected binary NUL ace_read rejected")
	}
	if err := os.WriteFile(filepath.Join(wt, "badutf8.txt"), []byte{0xff, 0xfe}, 0o644); err != nil {
		t.Fatalf("write badutf8.txt: %v", err)
	}
	if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "badutf8.txt"}); !r.IsError {
		t.Fatal("expected invalid UTF-8 ace_read rejected")
	}

	// 5. ace_shell: positive, policy-denied, and context-cancel PGID kill.
	if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "echo shell-ok"}); r.IsError || strings.TrimSpace(r.Content[0].Text) != "shell-ok" {
		t.Fatalf("ace_shell positive got isErr=%v text=%q", r.IsError, r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "rm a.txt"}); !r.IsError {
		t.Fatal("expected policy-denied ace_shell rejected")
	}
	pidFile := filepath.Join(wt, "child.pid")
	hangScript := filepath.Join(wt, "hang.sh")
	if err := os.WriteFile(hangScript, []byte("#!/bin/sh\nsleep 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatalf("write hang.sh: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	shellDone := make(chan mcp.CallToolResult, 1)
	go func() {
		params, merr := json.Marshal(map[string]any{
			"name":      "ace_shell",
			"arguments": map[string]string{"cmd": fmt.Sprintf("sh %s %s", hangScript, pidFile)},
		})
		if merr != nil {
			t.Errorf("marshal params: %v", merr)
			return
		}
		resp := srv.HandleRPC(cancelCtx, sid, mcp.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("9"), Method: "tools/call", Params: params})
		res, _ := resp.Result.(mcp.CallToolResult)
		shellDone <- res
	}()
	// Wait for pidfile using bounded ticker (no time.Sleep).
	waitDeadline := time.NewTimer(5 * time.Second)
	defer waitDeadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	childPID := 0
	for childPID == 0 {
		select {
		case <-waitDeadline.C:
			cancel()
			t.Fatal("timed out waiting for ace_shell child pidfile")
		case <-poll.C:
			data, rerr := os.ReadFile(pidFile)
			if rerr == nil {
				if p, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && p > 0 {
					childPID = p
				}
			}
		}
	}
	cancel()
	resCancel := <-shellDone
	if !resCancel.IsError {
		t.Fatalf("expected canceled ace_shell to return isError=true")
	}
	reapDeadline := time.NewTimer(5 * time.Second)
	defer reapDeadline.Stop()
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		select {
		case <-reapDeadline.C:
			t.Fatalf("ace_shell child pid %d still alive after cancel: %v", childPID, err)
		case <-poll.C:
		}
	}

	// 6. Positive ace_fact_append against a real git repository.
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.local"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	factRes := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{"entry": "Verify MCP positive fact append."})
	if factRes.IsError {
		t.Fatalf("positive ace_fact_append failed: %s", factRes.Content[0].Text)
	}
	var factOut struct {
		CommitSHA string `json:"commit_sha"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal([]byte(factRes.Content[0].Text), &factOut); err != nil {
		t.Fatalf("unmarshal factOut: %v", err)
	}
	if factOut.CommitSHA == "" || factOut.Path != ".ace/facts.md" {
		t.Fatalf("unexpected factOut: %+v", factOut)
	}

	// 7. JSON-RPC 2.0 validation, ping, notifications (204/no frame), ServeStdio, ListenUnixIPC 0600 & SUN_LEN, ProxyStdioToUnixIPC.
	badVer := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{JSONRPC: "1.0", ID: json.RawMessage("1"), Method: "ping"})
	if badVer.Error == nil || badVer.Error.Code != -32600 {
		t.Fatalf("expected -32600 on jsonrpc 1.0, got %+v", badVer)
	}
	longSock := filepath.Join(t.TempDir(), strings.Repeat("a", mcp.MaxUnixSocketPathLen)+".sock")
	if _, err := mcp.ListenUnixIPC(longSock); err == nil {
		t.Fatal("expected ListenUnixIPC to reject >104-byte socket path")
	}
	// Short socket path under /tmp for SUN_LEN <= 104 portability.
	sockDir, err := os.MkdirTemp("", "acemcp-")
	if err != nil {
		t.Fatalf("mkdtemp sockDir: %v", err)
	}
	t.Cleanup(func() {
		if rerr := os.RemoveAll(sockDir); rerr != nil {
			t.Errorf("remove sockDir: %v", rerr)
		}
	})
	sockPath := filepath.Join(sockDir, "i.sock")
	ln, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		t.Fatalf("ListenUnixIPC: %v", err)
	}
	sinfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat sock: %v", err)
	}
	if sinfo.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode=%04o, want 0600", sinfo.Mode().Perm())
	}
	httpSrv := &http.Server{Handler: srv.NewIPCHandler()}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			t.Errorf("httpSrv.Serve: %v", serr)
		}
	}()
	t.Cleanup(func() {
		if cerr := httpSrv.Close(); cerr != nil {
			t.Errorf("httpSrv.Close: %v", cerr)
		}
		<-srvDone
	})

	inputFrames := strings.Join([]string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"

	var proxyOut bytes.Buffer
	if err := mcp.ProxyStdioToUnixIPC(context.Background(), sockPath, sid, tok, strings.NewReader(inputFrames), &proxyOut); err != nil {
		t.Fatalf("ProxyStdioToUnixIPC: %v", err)
	}
	proxyLines := strings.Split(strings.TrimSuffix(proxyOut.String(), "\n"), "\n")
	if len(proxyLines) != 2 {
		t.Fatalf("expected 2 proxied response lines (notifications suppressed), got %d: %q", len(proxyLines), proxyOut.String())
	}

	var stdioOut bytes.Buffer
	if err := srv.ServeStdio(context.Background(), sid, strings.NewReader(inputFrames), &stdioOut); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	stdioLines := strings.Split(strings.TrimSuffix(stdioOut.String(), "\n"), "\n")
	if len(stdioLines) != 2 {
		t.Fatalf("expected 2 ServeStdio response lines (notifications suppressed), got %d: %q", len(stdioLines), stdioOut.String())
	}
}

func TestToolRegistryCustomToolsAndLexicographicalOrder(t *testing.T) {
	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 120},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeHashline, MaxSingleEditLines: 200},
	}
	_, store, blobStore, wt, sid, _ := setupMCPFixture(t, prof, false, nil)
	broker := policy.NewBroker(&config.DaemonConfig{})

	var invoked int
	alphaSpec := mcp.ToolSpec{
		Name: "ace_alpha_custom",
		BuildDefinition: func(profile config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{
				Name:        "ace_alpha_custom",
				Description: "Custom alpha tool",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"msg": map[string]any{"type": "string"},
					},
				},
			}, true
		},
		Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, rawArgs json.RawMessage) (string, bool) {
			invoked++
			var args struct {
				Msg string `json:"msg"`
			}
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return err.Error(), true
			}
			return "alpha:" + args.Msg, false
		},
	}

	srv := mcp.NewServer(store, blobStore, broker, mcp.WithExtraTools(alphaSpec))

	// Register a second tool via RegisterTool that sorts after all built-in ace_* tools.
	if err := srv.RegisterTool(mcp.ToolSpec{
		Name: "zzz_plugin_tool",
		BuildDefinition: func(profile config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{
				Name:        "zzz_plugin_tool",
				Description: "Custom trailing tool",
				InputSchema: map[string]any{"type": "object"},
			}, profile.ToolPreset.Preset != "minimal"
		},
		Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
			return "zzz-ok", false
		},
	}); err != nil {
		t.Fatalf("RegisterTool: %v", err)
	}

	// Negative controls: invalid ToolSpecs rejected.
	if err := srv.RegisterTool(mcp.ToolSpec{Name: ""}); err == nil {
		t.Fatal("expected error for empty tool name")
	}
	if err := srv.RegisterTool(mcp.ToolSpec{Name: "bad_no_def"}); err == nil {
		t.Fatal("expected error for nil BuildDefinition")
	}
	if err := srv.RegisterTool(mcp.ToolSpec{
		Name: "bad_no_handler",
		BuildDefinition: func(config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
			return mcp.ToolDefinition{Name: "bad_no_handler"}, true
		},
	}); err == nil {
		t.Fatal("expected error for nil Handler")
	}

	srvTools := srv.ListTools(prof)
	if len(srvTools) != 10 {
		t.Fatalf("expected 10 tools (8 built-in + 2 custom), got %d", len(srvTools))
	}
	for i := 1; i < len(srvTools); i++ {
		if srvTools[i-1].Name >= srvTools[i].Name {
			t.Fatalf("tools not strictly sorted lexicographically: %q >= %q", srvTools[i-1].Name, srvTools[i].Name)
		}
	}
	if srvTools[0].Name != "ace_alpha_custom" || srvTools[len(srvTools)-1].Name != "zzz_plugin_tool" {
		t.Fatalf("unexpected boundary tools: first=%q last=%q", srvTools[0].Name, srvTools[len(srvTools)-1].Name)
	}

	// Package-level mcp.ListTools must remain isolated from server-local registrations.
	pkgTools := mcp.ListTools(prof)
	if len(pkgTools) != 8 {
		t.Fatalf("expected package-level ListTools to stay at 8 built-ins, got %d", len(pkgTools))
	}

	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srv.RegisterSession(sid, tok, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: wt,
			Mode:         "code",
		},
		Profile: prof,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Invoke custom tool via tools/call.
	resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"ace_alpha_custom","arguments":{"msg":"hello"}}`),
	})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp.Error)
	}
	res, ok := resp.Result.(mcp.CallToolResult)
	if !ok {
		t.Fatalf("unexpected result type: %T", resp.Result)
	}
	if res.IsError || len(res.Content) != 1 || res.Content[0].Text != "alpha:hello" {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	if invoked != 1 {
		t.Fatalf("expected invoked==1, got %d", invoked)
	}

	// tools/list via RPC returns server-local tools including custom tools.
	listResp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`2`),
		Method:  "tools/list",
	})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	listMap, ok := listResp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result type: %T", listResp.Result)
	}
	rpcTools, ok := listMap["tools"].([]mcp.ToolDefinition)
	if !ok || len(rpcTools) != 10 {
		t.Fatalf("expected 10 RPC tools, got %T len=%d", listMap["tools"], len(rpcTools))
	}
}

func TestMCPFactAppendGlobalAndProjectScopes(t *testing.T) {
	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 120},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeHashline, MaxSingleEditLines: 200},
	}

	// Verify ace_fact_append schema exposes optional scope enum ["project", "global"].
	var factTool mcp.ToolDefinition
	for _, td := range mcp.ListTools(prof) {
		if td.Name == "ace_fact_append" {
			factTool = td
			break
		}
	}
	if factTool.Name != "ace_fact_append" {
		t.Fatal("ace_fact_append missing from standard tool list")
	}
	props := factTool.InputSchema["properties"].(map[string]any)
	scopeProp, ok := props["scope"].(map[string]any)
	if !ok {
		t.Fatalf("ace_fact_append schema missing scope property: %+v", props)
	}
	if !reflect.DeepEqual(scopeProp["enum"], []string{"project", "global"}) {
		t.Fatalf("ace_fact_append scope enum = %v, want [project global]", scopeProp["enum"])
	}
	if !reflect.DeepEqual(factTool.InputSchema["required"], []string{"entry"}) {
		t.Fatalf("ace_fact_append required = %v, want [entry]", factTool.InputSchema["required"])
	}

	root := t.TempDir()
	kdir := filepath.Join(root, "knowledge")
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.local"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:   filepath.Join(root, "data"),
		Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	})
	baseClock := config.NewFakeClock(time.Unix(1700001000, 0).UTC())
	srv := mcp.NewServer(nil, nil, broker, mcp.WithKnowledgeDir(kdir), mcp.WithClock(baseClock))

	pid := "proj-1"
	sessions := []struct {
		id          string
		projectID   *string
		interactive bool
	}{
		{"sess-noninteractive-proj", &pid, false},
		{"sess-noninteractive-gen", nil, false},
		{"sess-interactive-gen", nil, true},
		{"sess-interactive-proj", &pid, true},
	}
	for _, sc := range sessions {
		tok, err := mcp.GenerateIPCToken()
		if err != nil {
			t.Fatalf("GenerateIPCToken: %v", err)
		}
		if err := srv.RegisterSession(sc.id, tok, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sc.id,
				PrimaryProjectID: sc.projectID,
				WorktreePath:     wt,
				Mode:             "act",
			},
			Profile:     prof,
			TurnSeq:     1,
			Interactive: sc.interactive,
		}); err != nil {
			t.Fatalf("RegisterSession %s: %v", sc.id, err)
		}
	}

	// 1. Non-interactive sessions MUST be denied scope="global" with 0 files written.
	for _, sid := range []string{"sess-noninteractive-proj", "sess-noninteractive-gen"} {
		res := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{
			"entry": "Must not be written by non-interactive session.",
			"scope": "global",
		})
		if !res.IsError {
			t.Fatalf("expected scope=global rejected on %s", sid)
		}
		if !strings.Contains(res.Content[0].Text, "scope=global is only permitted in interactive sessions") {
			t.Fatalf("unexpected error text on %s: %q", sid, res.Content[0].Text)
		}
	}
	if _, serr := os.Stat(kdir); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected 0 files/dirs written in kdir on non-interactive denials, stat err=%v", serr)
	}

	// 2. Invalid scope rejected with 0 files written.
	badScope := callMCPTool(t, srv, "sess-interactive-gen", "ace_fact_append", map[string]string{
		"entry": "Bad scope fact.",
		"scope": "workspace",
	})
	if !badScope.IsError {
		t.Fatal("expected invalid scope to fail")
	}
	if _, serr := os.Stat(kdir); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected 0 files/dirs written in kdir on invalid scope, stat err=%v", serr)
	}

	// 3. Interactive Projectless General session CAN append scope="global" (even with PrimaryProjectID == nil).
	genRes := callMCPTool(t, srv, "sess-interactive-gen", "ace_fact_append", map[string]string{
		"entry": "Always verify tests with -race.",
		"scope": "global",
	})
	if genRes.IsError {
		t.Fatalf("interactive projectless scope=global failed: %s", genRes.Content[0].Text)
	}
	var globalOut struct {
		FactID string `json:"fact_id"`
		Scope  string `json:"scope"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal([]byte(genRes.Content[0].Text), &globalOut); err != nil {
		t.Fatalf("unmarshal globalOut: %v", err)
	}
	if !strings.HasPrefix(globalOut.FactID, "global:") || globalOut.Scope != "global" || globalOut.Path != "facts.md" {
		t.Fatalf("unexpected globalOut: %+v", globalOut)
	}

	// 4. Interactive project session CAN append scope="global".
	projGlobalRes := callMCPTool(t, srv, "sess-interactive-proj", "ace_fact_append", map[string]string{
		"entry": "Prefer concise commit messages.",
		"scope": "global",
	})
	if projGlobalRes.IsError {
		t.Fatalf("interactive project scope=global failed: %s", projGlobalRes.Content[0].Text)
	}

	// 5. scope="project" on Projectless General session still refused (exact existing behavior).
	genProjRes := callMCPTool(t, srv, "sess-interactive-gen", "ace_fact_append", map[string]string{
		"entry": "Should fail on projectless.",
		"scope": "project",
	})
	if !genProjRes.IsError {
		t.Fatal("expected scope=project rejected on Projectless General session")
	}

	// 6. scope="project" on project session commits .ace/facts.md (exact existing behavior).
	projRes := callMCPTool(t, srv, "sess-interactive-proj", "ace_fact_append", map[string]string{
		"entry": "Repository fact via explicit project scope.",
		"scope": "project",
	})
	if projRes.IsError {
		t.Fatalf("scope=project on project session failed: %s", projRes.Content[0].Text)
	}
	var projOut struct {
		CommitSHA string `json:"commit_sha"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal([]byte(projRes.Content[0].Text), &projOut); err != nil {
		t.Fatalf("unmarshal projOut: %v", err)
	}
	if projOut.CommitSHA == "" || projOut.Path != ".ace/facts.md" {
		t.Fatalf("unexpected projOut: %+v", projOut)
	}

	// 7. Server without WithKnowledgeDir rejects scope="global" cleanly.
	srvNoDir := mcp.NewServer(nil, nil, broker)
	tokNoDir, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srvNoDir.RegisterSession("sess-nodir", tokNoDir, &mcp.SessionState{
		Policy:      policy.SessionContext{SessionID: "sess-nodir", Mode: "act"},
		Profile:     prof,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession nodir: %v", err)
	}
	noDirRes := callMCPTool(t, srvNoDir, "sess-nodir", "ace_fact_append", map[string]string{
		"entry": "No knowledge dir configured.",
		"scope": "global",
	})
	if !noDirRes.IsError {
		t.Fatal("expected error when knowledgeDir is not configured")
	}
}

func TestMCPFactAppendStructuredMetadata(t *testing.T) {
	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 120},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeHashline, MaxSingleEditLines: 200},
	}

	// 1. Verify ace_fact_append InputSchema exposes optional metadata fields and keeps required=["entry"].
	var factTool mcp.ToolDefinition
	for _, td := range mcp.ListTools(prof) {
		if td.Name == "ace_fact_append" {
			factTool = td
			break
		}
	}
	if factTool.Name != "ace_fact_append" {
		t.Fatal("ace_fact_append missing from standard tool list")
	}
	if !reflect.DeepEqual(factTool.InputSchema["required"], []string{"entry"}) {
		t.Fatalf("ace_fact_append required = %v, want [entry]", factTool.InputSchema["required"])
	}
	props := factTool.InputSchema["properties"].(map[string]any)
	cueProp, ok := props["cue"].(map[string]any)
	if !ok || cueProp["type"] != "string" || cueProp["description"] != "Trigger situation or path glob (e.g. internal/db/**) indicating when this fact applies." {
		t.Fatalf("unexpected cue schema: %+v", props["cue"])
	}
	evProp, ok := props["evidence_ref"].(map[string]any)
	if !ok || evProp["type"] != "string" || evProp["description"] != "Optional commit SHA, gate name, or review round reference backing this fact." {
		t.Fatalf("unexpected evidence_ref schema: %+v", props["evidence_ref"])
	}
	kindProp, ok := props["kind"].(map[string]any)
	if !ok || kindProp["type"] != "string" || !reflect.DeepEqual(kindProp["enum"], []string{"invariant", "hypothesis", "review_lesson"}) {
		t.Fatalf("unexpected kind schema: %+v", props["kind"])
	}
	confProp, ok := props["confidence"].(map[string]any)
	if !ok || confProp["type"] != "string" || !reflect.DeepEqual(confProp["enum"], []string{"high", "medium", "low"}) {
		t.Fatalf("unexpected confidence schema: %+v", props["confidence"])
	}

	root := t.TempDir()
	kdir := filepath.Join(root, "knowledge")
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.local"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:   filepath.Join(root, "data"),
		Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	})
	baseClock := config.NewFakeClock(time.Unix(1700002000, 0).UTC())
	srv := mcp.NewServer(nil, nil, broker, mcp.WithKnowledgeDir(kdir), mcp.WithClock(baseClock))

	pid := "proj-1"
	sid := "sess-structured-proj"
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srv.RegisterSession(sid, tok, &mcp.SessionState{
		Policy:      policy.SessionContext{SessionID: sid, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act"},
		Profile:     prof,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	projectFactsPath := filepath.Join(wt, ".ace", "facts.md")
	globalFactsPath := filepath.Join(kdir, "facts.md")

	// 2. Invalid metadata/content rejections MUST return IsError: true with 0 disk mutations.
	badCases := []struct {
		name string
		args map[string]string
	}{
		{"invalid_kind_project", map[string]string{"entry": "Reject unknown kind.", "kind": "anecdote"}},
		{"invalid_confidence_project", map[string]string{"entry": "Reject unknown confidence.", "confidence": "certain"}},
		{"invalid_kind_global", map[string]string{"entry": "Reject unknown kind global.", "scope": "global", "kind": "rumor"}},
		{"invalid_confidence_global", map[string]string{"entry": "Reject unknown confidence global.", "scope": "global", "confidence": "zero"}},
		{"invalid_glob_cue_range", map[string]string{"entry": "Reject invalid glob cue.", "cue": "internal/db/[z-a]*.go"}},
		{"invalid_glob_cue_unbalanced", map[string]string{"entry": "Reject unbalanced cue.", "cue": "internal/db/[unclosed"}},
		{"secret_marker_in_entry", map[string]string{"entry": "Avoid logging -----BEGIN PRIVATE KEY-----.", "kind": "invariant"}},
		{"tmp_path_in_cue", map[string]string{"entry": "Avoid temp path cues.", "cue": "/tmp/scratch/**"}},
	}
	for _, tc := range badCases {
		if res := callMCPTool(t, srv, sid, "ace_fact_append", tc.args); !res.IsError {
			t.Fatalf("case %s unexpectedly succeeded: %s", tc.name, res.Content[0].Text)
		}
	}
	if _, serr := os.Stat(projectFactsPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected 0 disk mutations on project facts after rejections, stat err=%v", serr)
	}
	if _, serr := os.Stat(kdir); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected 0 disk mutations on kdir after rejections, stat err=%v", serr)
	}

	// 3. Structured project fact append writes exact formatted single line to .ace/facts.md and commits cleanly.
	structProjRes := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{
		"entry":        "Always enable foreign_keys on reader and writer pools.",
		"cue":          "internal/db/**",
		"evidence_ref": "abc1234",
		"kind":         "review_lesson",
		"confidence":   "high",
	})
	if structProjRes.IsError {
		t.Fatalf("structured project ace_fact_append failed: %s", structProjRes.Content[0].Text)
	}
	var projOut struct {
		CommitSHA string `json:"commit_sha"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal([]byte(structProjRes.Content[0].Text), &projOut); err != nil {
		t.Fatalf("unmarshal structured projOut: %v", err)
	}
	if projOut.CommitSHA == "" || projOut.Path != ".ace/facts.md" {
		t.Fatalf("unexpected structured projOut: %+v", projOut)
	}
	wantProjectContent := "# Repository Facts\n\n## Verified Facts (Auto-Appended)\n\n" +
		"- [cue: internal/db/**] [ev: abc1234] [kind: review_lesson] [conf: high] Always enable foreign_keys on reader and writer pools.\n"
	if got, err := os.ReadFile(projectFactsPath); err != nil || string(got) != wantProjectContent {
		t.Fatalf(".ace/facts.md = (%q, %v), want %q", string(got), err, wantProjectContent)
	}
	statusCmd := exec.Command("git", "status", "--porcelain")
	statusCmd.Dir = wt
	if out, err := statusCmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected clean git worktree after structured commit, got (%q, %v)", string(out), err)
	}

	// 4. Legacy call with only entry (no metadata) remains 100% compatible.
	legacyRes := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{
		"entry": "Plain legacy fact without metadata.",
	})
	if legacyRes.IsError {
		t.Fatalf("legacy ace_fact_append failed: %s", legacyRes.Content[0].Text)
	}
	var legacyOut struct {
		CommitSHA string `json:"commit_sha"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal([]byte(legacyRes.Content[0].Text), &legacyOut); err != nil {
		t.Fatalf("unmarshal legacyOut: %v", err)
	}
	if legacyOut.CommitSHA == "" || legacyOut.CommitSHA == projOut.CommitSHA || legacyOut.Path != ".ace/facts.md" {
		t.Fatalf("unexpected legacyOut: %+v", legacyOut)
	}
	wantAfterLegacy := wantProjectContent + "- Plain legacy fact without metadata.\n"
	if got, err := os.ReadFile(projectFactsPath); err != nil || string(got) != wantAfterLegacy {
		t.Fatalf(".ace/facts.md after legacy = (%q, %v), want %q", string(got), err, wantAfterLegacy)
	}

	// 5. Structured global fact append writes exact formatted line to global facts.md.
	structGlobalRes := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{
		"entry":        "Return isError true without mutating disk on validation failure.",
		"scope":        "global",
		"cue":          "internal/mcp/**",
		"evidence_ref": "round-2",
		"kind":         "invariant",
		"confidence":   "medium",
	})
	if structGlobalRes.IsError {
		t.Fatalf("structured global ace_fact_append failed: %s", structGlobalRes.Content[0].Text)
	}
	var globalOut struct {
		FactID string `json:"fact_id"`
		Scope  string `json:"scope"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal([]byte(structGlobalRes.Content[0].Text), &globalOut); err != nil {
		t.Fatalf("unmarshal structured globalOut: %v", err)
	}
	id, ok := strings.CutPrefix(globalOut.FactID, "global:")
	if !ok || id == "" || globalOut.Scope != "global" || globalOut.Path != "facts.md" {
		t.Fatalf("unexpected structured globalOut: %+v", globalOut)
	}
	wantGlobalContent := fmt.Sprintf("# Global Operational Facts\n\n## Verified Facts (Auto-Appended)\n\n"+
		"- <!-- ace-fact:id=%s ts=%d --> [cue: internal/mcp/**] [ev: round-2] [kind: invariant] [conf: medium] Return isError true without mutating disk on validation failure.\n",
		id, baseClock.Now().Unix())
	if got, err := os.ReadFile(globalFactsPath); err != nil || string(got) != wantGlobalContent {
		t.Fatalf("global facts.md = (%q, %v), want %q", string(got), err, wantGlobalContent)
	}

	// 6. Post-write invalid call leaves existing project and global files untouched.
	if r := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{"entry": "No mutation.", "confidence": "bogus"}); !r.IsError {
		t.Fatal("expected post-write invalid confidence rejected")
	}
	if r := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{"entry": "No mutation.", "scope": "global", "kind": "bogus"}); !r.IsError {
		t.Fatal("expected post-write invalid kind rejected")
	}
	if got, err := os.ReadFile(projectFactsPath); err != nil || string(got) != wantAfterLegacy {
		t.Fatalf(".ace/facts.md mutated after error: (%q, %v)", string(got), err)
	}
	if got, err := os.ReadFile(globalFactsPath); err != nil || string(got) != wantGlobalContent {
		t.Fatalf("global facts.md mutated after error: (%q, %v)", string(got), err)
	}
}

func TestMCPToolFailureAndRecoveryPersistence(t *testing.T) {
	type persistedEvent struct {
		TurnSeq int
		Layer   int
		Kind    string
		Summary string
		Excerpt string
		Payload string
	}
	queryEvents := func(t *testing.T, store *db.Store, sid, kind string) []persistedEvent {
		t.Helper()
		rows, err := store.Reader().QueryContext(context.Background(), `
			SELECT turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, COALESCE(payload_json, '')
			FROM events
			WHERE session_id = ? AND kind = ?
			ORDER BY seq ASC;`, sid, kind)
		if err != nil {
			t.Fatalf("query events (%s): %v", kind, err)
		}
		var out []persistedEvent
		for rows.Next() {
			var ev persistedEvent
			if serr := rows.Scan(&ev.TurnSeq, &ev.Layer, &ev.Kind, &ev.Summary, &ev.Excerpt, &ev.Payload); serr != nil {
				if cerr := rows.Close(); cerr != nil {
					t.Errorf("close rows: %v", cerr)
				}
				t.Fatalf("scan event: %v", serr)
			}
			out = append(out, ev)
		}
		if rerr := rows.Err(); rerr != nil {
			if cerr := rows.Close(); cerr != nil {
				t.Errorf("close rows: %v", cerr)
			}
			t.Fatalf("rows.Err: %v", rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close rows: %v", cerr)
		}
		return out
	}

	callWithCtx := func(t *testing.T, ctx context.Context, srv *mcp.Server, sid, name string, args any) mcp.CallToolResult {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		params, err := json.Marshal(map[string]any{
			"name":      name,
			"arguments": json.RawMessage(rawArgs),
		})
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		resp := srv.HandleRPC(ctx, sid, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  params,
		})
		if resp.Error != nil {
			t.Fatalf("unexpected RPC error: %+v", resp.Error)
		}
		res, ok := resp.Result.(mcp.CallToolResult)
		if !ok {
			t.Fatalf("unexpected result type %T", resp.Result)
		}
		return res
	}

	t.Run("categorized_failures_and_sanitized_previews", func(t *testing.T) {
		var prof config.ModelBehaviorProfile
		prof.ToolPreset.Preset = "standard"
		prof.EditStrategy.Mode = edit.ModeHashline
		prof.EditStrategy.MaxSingleEditLines = 2
		prof.EditStrategy.BlockShellFileMutation = true
		prof.WorkflowPolicy.RequirePlanAboveFiles = 10

		srv, store, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
		targetFile := filepath.Join(wt, "sample.txt")
		if err := os.WriteFile(targetFile, []byte("hello world\n"), 0o644); err != nil {
			t.Fatalf("write sample.txt: %v", err)
		}

		// Register custom tool to exercise preview sanitization (ANSI, worktree path, /tmp paths, secrets, multiline, >512B UTF-8).
		if err := srv.RegisterTool(mcp.ToolSpec{
			Name: "ace_test_sanitize",
			BuildDefinition: func(config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{Name: "ace_test_sanitize", InputSchema: map[string]any{"type": "object"}}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, rawArgs json.RawMessage) (string, bool) {
				var a struct {
					Long bool `json:"long"`
				}
				if err := json.Unmarshal(rawArgs, &a); err != nil {
					return err.Error(), true
				}
				if a.Long {
					return strings.Repeat("漢", 250), true // 750 UTF-8 bytes
				}
				return "\x1b[31mERR\x1b[0m at " + wt + "/sample.txt\n" +
					"tmp=/tmp/secret-dir/a.log var=/var/tmp/b.log mac=/var/folders/aa/bb/T/c.log\r\n" +
					"auth=Bearer mySecretToken.123 key=sk-proj-secretKey999 pat=ghp_SuperSecretToken12345", true
			},
		}); err != nil {
			t.Fatalf("RegisterTool: %v", err)
		}

		// 1. Failed ace_edit (stale hashline).
		if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{
			"path":        "sample.txt",
			"start_ref":   "1:0000",
			"end_ref":     "1:0000",
			"replacement": "changed",
		}); !r.IsError {
			t.Fatal("expected stale hashline ace_edit to fail")
		}

		// 2. Policy-denied ace_shell.
		if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "rm sample.txt"}); !r.IsError {
			t.Fatal("expected policy-denied ace_shell to fail")
		}

		// 3. Invalid ace_read.
		if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "sample.txt", "mode": "bogus"}); !r.IsError {
			t.Fatal("expected invalid ace_read mode to fail")
		}

		// 4. Sanitization checks via custom failing tool.
		if r := callMCPTool(t, srv, sid, "ace_test_sanitize", map[string]any{"long": false}); !r.IsError {
			t.Fatal("expected ace_test_sanitize short to fail")
		}
		if r := callMCPTool(t, srv, sid, "ace_test_sanitize", map[string]any{"long": true}); !r.IsError {
			t.Fatal("expected ace_test_sanitize long to fail")
		}

		// 5. Additional categories: unknown_tool, exec_nonzero, fact_lint_failed, handoff_invalid, edit_line_limit.
		if r := callMCPTool(t, srv, sid, "ace_nonexistent_tool", map[string]any{}); !r.IsError {
			t.Fatal("expected unknown tool to fail")
		}
		if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "exit 7"}); !r.IsError {
			t.Fatal("expected non-zero ace_shell to fail")
		}
		if r := callMCPTool(t, srv, sid, "ace_fact_append", map[string]string{"entry": "Never commit -----BEGIN PRIVATE KEY-----."}); !r.IsError {
			t.Fatal("expected secret-marker ace_fact_append to fail")
		}
		if r := callMCPTool(t, srv, sid, "ace_request_handoff", map[string]any{
			"title":         strings.Repeat("漢", 121),
			"reason":        "too long",
			"quick_replies": []mcp.QuickReply{{ID: "a", Label: "ok", ReplyText: "ok", Intent: "confirm", ActionMode: "send"}, {ID: "b", Label: "no", ReplyText: "no", Intent: "defer", ActionMode: "send"}},
		}); !r.IsError {
			t.Fatal("expected overlong handoff title to fail")
		}
		origRef := "1:" + edit.Hash4("hello world")
		if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{
			"path":        "sample.txt",
			"start_ref":   origRef,
			"end_ref":     origRef,
			"replacement": "l1\nl2\nl3",
		}); !r.IsError {
			t.Fatal("expected line-limit ace_edit to fail")
		}

		evs := queryEvents(t, store, sid, "tool_failure")
		if len(evs) != 10 {
			t.Fatalf("tool_failure count = %d, want 10 (evs=%+v)", len(evs), evs)
		}

		type failPayload struct {
			Source       string `json:"source"`
			Tool         string `json:"tool"`
			Category     string `json:"category"`
			ErrorPreview string `json:"error_preview"`
			TurnSeq      int    `json:"turn_seq"`
			WorktreePath string `json:"worktree_path"`
		}
		wantCats := []struct {
			tool string
			cat  string
		}{
			{"ace_edit", "edit_stale_hashline"},
			{"ace_shell", "policy_denied"},
			{"ace_read", "invalid_args"},
			{"ace_test_sanitize", "tool_error"},
			{"ace_test_sanitize", "tool_error"},
			{"ace_nonexistent_tool", "unknown_tool"},
			{"ace_shell", "exec_nonzero"},
			{"ace_fact_append", "fact_lint_failed"},
			{"ace_request_handoff", "handoff_invalid"},
			{"ace_edit", "edit_line_limit"},
		}
		for i, want := range wantCats {
			ev := evs[i]
			if ev.Layer != 2 || ev.Kind != "tool_failure" || ev.TurnSeq != 1 {
				t.Fatalf("ev[%d] meta = (layer=%d kind=%q turn=%d), want (2, tool_failure, 1)", i, ev.Layer, ev.Kind, ev.TurnSeq)
			}
			wantSummary := fmt.Sprintf("mcp tool %s failed (%s)", want.tool, want.cat)
			if ev.Summary != wantSummary {
				t.Fatalf("ev[%d] summary = %q, want %q", i, ev.Summary, wantSummary)
			}
			var p failPayload
			if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
				t.Fatalf("ev[%d] unmarshal payload %q: %v", i, ev.Payload, err)
			}
			if p.Source != "mcp" || p.Tool != want.tool || p.Category != want.cat || p.TurnSeq != 1 || p.WorktreePath != wt {
				t.Fatalf("ev[%d] payload = %+v, want source=mcp tool=%q cat=%q turn=1 wt=%q", i, p, want.tool, want.cat, wt)
			}
			if ev.Excerpt != p.ErrorPreview {
				t.Fatalf("ev[%d] excerpt %q != payload error_preview %q", i, ev.Excerpt, p.ErrorPreview)
			}
		}

		// Verify exact sanitization of ev[3] (short) and ev[4] (long UTF-8).
		wantSanitized := "ERR at ./sample.txt tmp=<tmp> var=<tmp> mac=<tmp> auth=Bearer <redacted> key=<redacted> pat=<redacted>"
		if evs[3].Excerpt != wantSanitized {
			t.Fatalf("sanitized preview = %q, want %q", evs[3].Excerpt, wantSanitized)
		}
		if strings.ContainsAny(evs[3].Excerpt, "\n\r\x1b") || strings.Contains(evs[3].Excerpt, wt) {
			t.Fatalf("sanitized preview leaked raw chars or worktree: %q", evs[3].Excerpt)
		}
		if len(evs[4].Excerpt) > 512 || !utf8.ValidString(evs[4].Excerpt) || len(evs[4].Excerpt) != 510 {
			t.Fatalf("long UTF-8 preview len=%d valid=%v, want 510 (170*3 <= 512) valid UTF-8", len(evs[4].Excerpt), utf8.ValidString(evs[4].Excerpt))
		}
	})

	t.Run("canceled_context_persists_zero_rows", func(t *testing.T) {
		var prof config.ModelBehaviorProfile
		prof.ToolPreset.Preset = "minimal"
		prof.EditStrategy.Mode = edit.ModeHashline

		srv, store, _, sid, _, _ := setupMCPFixture(t, prof, false, &stubExec{})
		var failNext atomic.Bool
		failNext.Store(true)
		if err := srv.RegisterTool(mcp.ToolSpec{
			Name: "ace_cancel_probe",
			BuildDefinition: func(config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{Name: "ace_cancel_probe", InputSchema: map[string]any{"type": "object"}}, true
			},
			Handler: func(ctx context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
				if failNext.Load() {
					return fmt.Sprintf("aborted: %v", ctx.Err()), true
				}
				return "ok", false
			},
		}); err != nil {
			t.Fatalf("RegisterTool: %v", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		res := callWithCtx(t, canceledCtx, srv, sid, "ace_cancel_probe", map[string]any{})
		if !res.IsError {
			t.Fatal("expected canceled tool call to return isError=true")
		}
		if resShell := callWithCtx(t, canceledCtx, srv, sid, "ace_shell", map[string]string{"cmd": "echo hi"}); !resShell.IsError {
			t.Fatal("expected canceled ace_shell to return isError=true")
		}
		if got := queryEvents(t, store, sid, "tool_failure"); len(got) != 0 {
			t.Fatalf("tool_failure count after canceled ctx = %d, want 0 (%+v)", len(got), got)
		}

		// Subsequent green call must also persist 0 tool_recovery rows because canceled call was not recorded as a failure.
		failNext.Store(false)
		okRes := callMCPTool(t, srv, sid, "ace_cancel_probe", map[string]any{})
		if okRes.IsError {
			t.Fatalf("expected green call to succeed, got %s", okRes.Content[0].Text)
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 0 {
			t.Fatalf("tool_recovery count after canceled-only prior call = %d, want 0", len(got))
		}
	})

	t.Run("normal_green_zero_recovery_and_cross_turn_recovery_dedup", func(t *testing.T) {
		var prof config.ModelBehaviorProfile
		prof.ToolPreset.Preset = "minimal"
		prof.EditStrategy.Mode = edit.ModeHashline

		pub := &recordingPub{}
		fakeClock := config.NewFakeClock(time.Unix(1700003000, 0).UTC())
		srv, store, _, sid, tok, wt := setupMCPFixture(t, prof, false, &stubExec{}, mcp.WithEventPublisher(pub), mcp.WithClock(fakeClock))
		var reentrantAuthChecks atomic.Int64
		pub.mu.Lock()
		pub.onNotify = func(mcp.EventNotification) {
			// Authenticate acquires s.mu.RLock(); this verifies publishEvent does not hold s.mu.Lock().
			if status := srv.Authenticate(sid, "Bearer "+tok); status != 0 {
				t.Errorf("reentrant Authenticate during Publish returned %d, want 0", status)
			}
			reentrantAuthChecks.Add(1)
		}
		pub.mu.Unlock()
		if err := os.WriteFile(filepath.Join(wt, "ok.txt"), []byte("line1\n"), 0o644); err != nil {
			t.Fatalf("write ok.txt: %v", err)
		}

		// Normal green tool calls persist 0 tool_failure and 0 tool_recovery rows.
		for range 3 {
			if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "raw"}); r.IsError {
				t.Fatalf("green ace_read failed: %s", r.Content[0].Text)
			}
		}
		if got := queryEvents(t, store, sid, "tool_failure"); len(got) != 0 {
			t.Fatalf("tool_failure count on green calls = %d, want 0", len(got))
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 0 {
			t.Fatalf("tool_recovery count on green calls = %d, want 0", len(got))
		}

		// (a) Turn 1 fail -> Turn 1 succeed emits 1 tool_recovery; AdvanceTurn(2) + Turn 2 succeed emits 0 additional tool_recovery rows.
		if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "invalid"}); !r.IsError {
			t.Fatal("expected invalid ace_read to fail")
		}
		if got := queryEvents(t, store, sid, "tool_failure"); len(got) != 1 {
			t.Fatalf("tool_failure count = %d, want 1", len(got))
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 0 {
			t.Fatalf("tool_recovery count before recovery = %d, want 0", len(got))
		}

		for range 2 {
			if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "raw"}); r.IsError {
				t.Fatalf("recovered ace_read failed: %s", r.Content[0].Text)
			}
		}
		recs := queryEvents(t, store, sid, "tool_recovery")
		if len(recs) != 1 {
			t.Fatalf("tool_recovery count after 2 green calls in turn 1 = %d, want 1", len(recs))
		}
		if recs[0].Layer != 2 || recs[0].TurnSeq != 1 || recs[0].Summary != "mcp tool ace_read recovered" {
			t.Fatalf("unexpected recovery event: %+v", recs[0])
		}
		var recPayload struct {
			Source  string `json:"source"`
			Tool    string `json:"tool"`
			TurnSeq int    `json:"turn_seq"`
		}
		if err := json.Unmarshal([]byte(recs[0].Payload), &recPayload); err != nil {
			t.Fatalf("unmarshal recovery payload: %v", err)
		}
		if recPayload.Source != "mcp" || recPayload.Tool != "ace_read" || recPayload.TurnSeq != 1 {
			t.Fatalf("unexpected recovery payload: %+v", recPayload)
		}

		// Already-recovered tool must NOT emit spurious tool_recovery on Turn 2.
		if !srv.AdvanceTurn(sid, 2) {
			t.Fatal("AdvanceTurn(2) returned false")
		}
		for range 2 {
			if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "raw"}); r.IsError {
				t.Fatalf("turn 2 ace_read failed: %s", r.Content[0].Text)
			}
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 1 {
			t.Fatalf("tool_recovery count after green turn 2 = %d, want 1 (0 additional)", len(got))
		}

		// (b) Cross-turn recovery: Turn 3 fail (no recovery on Turn 3) -> AdvanceTurn(4) + Turn 4 succeed emits 1 tool_recovery (total 2),
		// then AdvanceTurn(5) + Turn 5 succeed emits 0 additional tool_recovery rows (total still 2).
		if !srv.AdvanceTurn(sid, 3) {
			t.Fatal("AdvanceTurn(3) returned false")
		}
		if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "invalid"}); !r.IsError {
			t.Fatal("expected turn 3 invalid ace_read to fail")
		}
		if got := queryEvents(t, store, sid, "tool_failure"); len(got) != 2 {
			t.Fatalf("tool_failure count after turn 3 = %d, want 2", len(got))
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 1 {
			t.Fatalf("tool_recovery count after turn 3 fail (no recovery) = %d, want 1", len(got))
		}

		if !srv.AdvanceTurn(sid, 4) {
			t.Fatal("AdvanceTurn(4) returned false")
		}
		for range 2 {
			if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "raw"}); r.IsError {
				t.Fatalf("turn 4 ace_read failed: %s", r.Content[0].Text)
			}
		}
		recsAfterT4 := queryEvents(t, store, sid, "tool_recovery")
		if len(recsAfterT4) != 2 {
			t.Fatalf("tool_recovery count after turn 4 = %d, want 2", len(recsAfterT4))
		}
		if recsAfterT4[1].Layer != 2 || recsAfterT4[1].TurnSeq != 4 || recsAfterT4[1].Summary != "mcp tool ace_read recovered" {
			t.Fatalf("unexpected turn 4 recovery event: %+v", recsAfterT4[1])
		}
		var recPayloadT4 struct {
			Source  string `json:"source"`
			Tool    string `json:"tool"`
			TurnSeq int    `json:"turn_seq"`
		}
		if err := json.Unmarshal([]byte(recsAfterT4[1].Payload), &recPayloadT4); err != nil {
			t.Fatalf("unmarshal turn 4 recovery payload: %v", err)
		}
		if recPayloadT4.Source != "mcp" || recPayloadT4.Tool != "ace_read" || recPayloadT4.TurnSeq != 4 {
			t.Fatalf("unexpected turn 4 recovery payload: %+v", recPayloadT4)
		}

		if !srv.AdvanceTurn(sid, 5) {
			t.Fatal("AdvanceTurn(5) returned false")
		}
		for range 2 {
			if r := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "ok.txt", "mode": "raw"}); r.IsError {
				t.Fatalf("turn 5 ace_read failed: %s", r.Content[0].Text)
			}
		}
		if got := queryEvents(t, store, sid, "tool_recovery"); len(got) != 2 {
			t.Fatalf("tool_recovery count after green turn 5 = %d, want 2 (0 additional)", len(got))
		}

		// Verify published EventNotifications carry Layer=2 and CreatedAt=nowUnix and ran without holding s.mu.Lock().
		wantNotifs := []struct {
			kind    string
			turnSeq int
		}{
			{"tool_failure", 1},
			{"tool_recovery", 1},
			{"tool_failure", 3},
			{"tool_recovery", 4},
		}
		gotNotifs := pub.snapshot()
		if len(gotNotifs) != len(wantNotifs) {
			t.Fatalf("published notifications = %d, want %d (%+v)", len(gotNotifs), len(wantNotifs), gotNotifs)
		}
		for i, want := range wantNotifs {
			ev := gotNotifs[i]
			if ev.Kind != want.kind || ev.TurnSeq != want.turnSeq || ev.Layer != 2 || ev.CreatedAt != fakeClock.Now().Unix() || ev.SessionID != sid || ev.Seq <= 0 {
				t.Fatalf("notification[%d] = %+v, want kind=%q turn=%d layer=2 createdAt=%d sid=%q seq>0", i, ev, want.kind, want.turnSeq, fakeClock.Now().Unix(), sid)
			}
		}
		if reentrantAuthChecks.Load() != int64(len(wantNotifs)) {
			t.Fatalf("reentrantAuthChecks = %d, want %d", reentrantAuthChecks.Load(), len(wantNotifs))
		}
	})

	t.Run("burst_cap_5_per_tool_category_per_turn", func(t *testing.T) {
		var prof config.ModelBehaviorProfile
		prof.ToolPreset.Preset = "minimal"
		prof.EditStrategy.Mode = edit.ModeHashline

		srv, store, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})
		if err := os.WriteFile(filepath.Join(wt, "burst.txt"), []byte("alpha\n"), 0o644); err != nil {
			t.Fatalf("write burst.txt: %v", err)
		}

		// 8 identical (ace_edit, edit_stale_hashline) failures in Turn 1 -> capped at 5 persisted rows.
		for range 8 {
			if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{
				"path":        "burst.txt",
				"start_ref":   "1:dead",
				"end_ref":     "1:dead",
				"replacement": "beta",
			}); !r.IsError {
				t.Fatal("expected stale hashline edit to fail")
			}
		}
		turn1Evs := queryEvents(t, store, sid, "tool_failure")
		if len(turn1Evs) != 5 {
			t.Fatalf("turn 1 burst tool_failure count = %d, want 5", len(turn1Evs))
		}

		// Different category on the same tool (invalid_args) still persists in Turn 1.
		if r := callMCPTool(t, srv, sid, "ace_edit", map[string]any{"unknown_field": true}); !r.IsError {
			t.Fatal("expected unknown_field ace_edit to fail")
		}
		turn1PlusOther := queryEvents(t, store, sid, "tool_failure")
		if len(turn1PlusOther) != 6 {
			t.Fatalf("turn 1 count after different category = %d, want 6", len(turn1PlusOther))
		}
		if turn1PlusOther[5].Summary != "mcp tool ace_edit failed (invalid_args)" {
			t.Fatalf("6th event summary = %q, want invalid_args", turn1PlusOther[5].Summary)
		}

		// AdvanceTurn resets per-turn burst cap so Turn 2 persists up to 5 more rows.
		if !srv.AdvanceTurn(sid, 2) {
			t.Fatal("AdvanceTurn(2) returned false")
		}
		for range 7 {
			if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{
				"path":        "burst.txt",
				"start_ref":   "1:dead",
				"end_ref":     "1:dead",
				"replacement": "beta",
			}); !r.IsError {
				t.Fatal("expected turn 2 stale hashline edit to fail")
			}
		}
		allEvs := queryEvents(t, store, sid, "tool_failure")
		if len(allEvs) != 11 {
			t.Fatalf("total tool_failure count across turns 1+2 = %d, want 11 (5 + 1 + 5)", len(allEvs))
		}
		turn2Count := 0
		for _, ev := range allEvs {
			if ev.TurnSeq == 2 {
				turn2Count++
			}
		}
		if turn2Count != 5 {
			t.Fatalf("turn 2 burst tool_failure count = %d, want 5", turn2Count)
		}
	})
}

type recordingExecStub struct {
	mu    sync.Mutex
	reqs  []mcp.ExecRequest
	fn    func(mcp.ExecRequest) (mcp.ExecResult, error)
	calls atomic.Int64
}

func (r *recordingExecStub) SubmitOrRun(_ context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	r.calls.Add(1)
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	fn := r.fn
	r.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return mcp.ExecResult{Status: "passed", ExitCode: 0, Output: "exec:" + req.Cmd}, nil
}

func (r *recordingExecStub) lastReq() mcp.ExecRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reqs) == 0 {
		return mcp.ExecRequest{}
	}
	return r.reqs[len(r.reqs)-1]
}

func (r *recordingExecStub) resetCalls() {
	r.calls.Store(0)
	r.mu.Lock()
	r.reqs = nil
	r.mu.Unlock()
}

func computeTestFrozenPrefixSHA256(t *testing.T, staticPrefix string, defs []mcp.ToolDefinition) string {
	t.Helper()
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	slices.Sort(names)
	canonJSON, err := json.Marshal(struct {
		MCPServers []string `json:"mcp_servers"`
		Tools      []string `json:"tools"`
	}{
		MCPServers: []string{"ace"},
		Tools:      names,
	})
	if err != nil {
		t.Fatalf("marshal canonical prefix metadata: %v", err)
	}
	h := sha256.New()
	h.Write([]byte(staticPrefix))
	h.Write([]byte{0})
	h.Write(canonJSON)
	return hex.EncodeToString(h.Sum(nil))
}

func TestMCPMacroListInspectRunReadOnlyAdversarialAndPrefixStability(t *testing.T) {
	ctx := context.Background()
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	execStub := &recordingExecStub{}
	fakeClock := config.NewFakeClock(time.Unix(1700010000, 0).UTC())
	srv, store, _, sid, _, wt := setupMCPFixture(t, stdProf, false, execStub, mcp.WithClock(fakeClock))
	if err := srv.RegisterMacroTool(); err != nil {
		t.Fatalf("RegisterMacroTool idempotent call failed: %v", err)
	}

	// Seed .ace/project.toml with both a light shell gate and a heavy offload exec gate.
	aceDir := filepath.Join(wt, ".ace")
	if err := os.MkdirAll(aceDir, 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	projectTOML := "[[gates]]\nname = \"lint\"\ncmd = \"echo gate-lint-ok\"\nbackend = \"local\"\nlock_class = \"light\"\n\n" +
		"[[gates]]\nname = \"build\"\ncmd = \"go build ./...\"\nbackend = \"offload\"\nlock_class = \"heavy\"\n"
	if err := os.WriteFile(filepath.Join(aceDir, "project.toml"), []byte(projectTOML), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "sample.txt"), []byte("hello-macro\n"), 0o600); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	pid := "proj-1"
	if _, err := store.AdvanceActivityEpoch(ctx, "project:"+pid, 5, fakeClock.Now().Unix()); err != nil {
		t.Fatalf("AdvanceActivityEpoch: %v", err)
	}

	// Capture baseline tools/list and frozen_prefix_sha256 BEFORE inserting any SQLite tool_macros.
	listToolsRPC := func(sessionID string) []mcp.ToolDefinition {
		t.Helper()
		resp := srv.HandleRPC(ctx, sessionID, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("10"),
			Method:  "tools/list",
		})
		if resp.Error != nil {
			t.Fatalf("tools/list RPC error: %+v", resp.Error)
		}
		m, ok := resp.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected tools/list result type %T", resp.Result)
		}
		defs, ok := m["tools"].([]mcp.ToolDefinition)
		if !ok {
			t.Fatalf("unexpected tools payload type %T", m["tools"])
		}
		return defs
	}
	const staticPrefix = "ace-lab-static-prefix-v7"
	baseDefs := listToolsRPC(sid)
	baseNames := make([]string, len(baseDefs))
	for i, d := range baseDefs {
		baseNames[i] = d.Name
	}
	baseDefsJSON, err := json.Marshal(baseDefs)
	if err != nil {
		t.Fatalf("marshal baseDefs: %v", err)
	}
	basePrefixHash := computeTestFrozenPrefixSHA256(t, staticPrefix, baseDefs)

	// Seed SQLite tool_macros: read-only shell macro, mutating exec macro, global macro, archived macro,
	// and a DB macro shadowed by config gate:lint.
	seedMacros := []db.ToolMacro{
		{
			ID:                "m-ro-echo",
			Scope:             "project:" + pid,
			ProjectID:         &pid,
			Name:              "inspect_file",
			Description:       "Read-only parameterized cat",
			Runner:            "shell",
			ReadOnly:          true,
			ParamsSchemaJSON:  `[{"name":"file","kind":"rel_path","required":true}]`,
			StepsJSON:         `["cat {{file}}"]`,
			FingerprintSHA256: strings.Repeat("a", 64),
			Status:            "active",
			CreatedAt:         fakeClock.Now().Unix(),
			UpdatedAt:         fakeClock.Now().Unix(),
		},
		{
			ID:                "m-mut-exec",
			Scope:             "project:" + pid,
			ProjectID:         &pid,
			Name:              "run_pkg_check",
			Description:       "Mutating parameterized exec macro",
			Runner:            "exec",
			ReadOnly:          false,
			ParamsSchemaJSON:  `[{"name":"target","kind":"ident","required":true},{"name":"file","kind":"rel_path","required":true}]`,
			StepsJSON:         `["go test -run {{target}} {{file}}"]`,
			FingerprintSHA256: strings.Repeat("b", 64),
			Status:            "active",
			CreatedAt:         fakeClock.Now().Unix(),
			UpdatedAt:         fakeClock.Now().Unix(),
		},
		{
			ID:                "m-global-ro",
			Scope:             "global",
			Name:              "global_echo",
			Description:       "Global read-only echo",
			Runner:            "shell",
			ReadOnly:          true,
			ParamsSchemaJSON:  `[{"name":"tag","kind":"ident","required":true}]`,
			StepsJSON:         `["echo {{tag}}"]`,
			FingerprintSHA256: strings.Repeat("c", 64),
			Status:            "active",
			CreatedAt:         fakeClock.Now().Unix(),
			UpdatedAt:         fakeClock.Now().Unix(),
		},
		{
			ID:                "m-archived",
			Scope:             "project:" + pid,
			ProjectID:         &pid,
			Name:              "retired_macro",
			Description:       "Archived macro hidden from list/inspect/run",
			Runner:            "shell",
			ReadOnly:          true,
			ParamsSchemaJSON:  `[]`,
			StepsJSON:         `["echo should-not-run"]`,
			FingerprintSHA256: strings.Repeat("d", 64),
			Status:            "archived",
			CreatedAt:         fakeClock.Now().Unix(),
			UpdatedAt:         fakeClock.Now().Unix(),
		},
		{
			ID:                "m-shadow-gate",
			Scope:             "project:" + pid,
			ProjectID:         &pid,
			Name:              "gate:lint",
			Description:       "DB macro shadowed by project.toml gate:lint",
			Runner:            "shell",
			ReadOnly:          true,
			ParamsSchemaJSON:  `[]`,
			StepsJSON:         `["echo wrong-shadow"]`,
			FingerprintSHA256: strings.Repeat("e", 64),
			Status:            "active",
			CreatedAt:         fakeClock.Now().Unix(),
			UpdatedAt:         fakeClock.Now().Unix(),
		},
	}
	for _, m := range seedMacros {
		if err := store.UpsertToolMacro(ctx, m); err != nil {
			t.Fatalf("UpsertToolMacro(%s): %v", m.ID, err)
		}
	}
	// Verify adding SQLite macros does NOT change tools/list or frozen_prefix_sha256.
	afterAddDefs := listToolsRPC(sid)
	afterAddJSON, err := json.Marshal(afterAddDefs)
	if err != nil {
		t.Fatalf("marshal afterAddDefs: %v", err)
	}
	if !bytes.Equal(afterAddJSON, baseDefsJSON) {
		t.Fatalf("tools/list mutated after adding tool_macros:\ngot:  %s\nwant: %s", afterAddJSON, baseDefsJSON)
	}
	if gotHash := computeTestFrozenPrefixSHA256(t, staticPrefix, afterAddDefs); gotHash != basePrefixHash {
		t.Fatalf("frozen_prefix_sha256 drifted after adding tool_macros: %s != %s", gotHash, basePrefixHash)
	}

	// 1. ace_macro list: pinned config gates first (gate:build, gate:lint), then active DB macros sorted, archived omitted.
	listRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "list"})
	if listRes.IsError {
		t.Fatalf("ace_macro list failed: %s", listRes.Content[0].Text)
	}
	var listOut struct {
		Macros []struct {
			Name     string                  `json:"name"`
			Runner   string                  `json:"runner"`
			ReadOnly bool                    `json:"read_only"`
			Origin   string                  `json:"origin"`
			Pinned   bool                    `json:"pinned"`
			Params   []policy.MacroParamSpec `json:"params"`
			RunCount int64                   `json:"run_count"`
		} `json:"macros"`
	}
	if err := json.Unmarshal([]byte(listRes.Content[0].Text), &listOut); err != nil {
		t.Fatalf("decode ace_macro list: %v", err)
	}
	gotListNames := make([]string, len(listOut.Macros))
	for i, m := range listOut.Macros {
		gotListNames[i] = m.Name
	}
	wantListNames := []string{"gate:build", "gate:lint", "global_echo", "inspect_file", "run_pkg_check"}
	if !slices.Equal(gotListNames, wantListNames) {
		t.Fatalf("ace_macro list names = %v, want %v", gotListNames, wantListNames)
	}
	if !listOut.Macros[0].Pinned || listOut.Macros[0].Origin != "config" || listOut.Macros[0].Runner != "exec" || listOut.Macros[0].ReadOnly {
		t.Fatalf("unexpected gate:build entry: %+v", listOut.Macros[0])
	}
	if !listOut.Macros[1].Pinned || listOut.Macros[1].Origin != "config" || listOut.Macros[1].Runner != "shell" || listOut.Macros[1].ReadOnly {
		t.Fatalf("unexpected gate:lint entry (must shadow DB macro): %+v", listOut.Macros[1])
	}

	// 2. ace_macro inspect on config gate, SQLite macro, and archived/missing negatives.
	inspGateRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "inspect", "name": "gate:lint"})
	if inspGateRes.IsError {
		t.Fatalf("ace_macro inspect gate:lint failed: %s", inspGateRes.Content[0].Text)
	}
	var inspGate struct {
		Name   string   `json:"name"`
		Origin string   `json:"origin"`
		Pinned bool     `json:"pinned"`
		Steps  []string `json:"steps"`
	}
	if err := json.Unmarshal([]byte(inspGateRes.Content[0].Text), &inspGate); err != nil {
		t.Fatalf("decode inspect gate:lint: %v", err)
	}
	if inspGate.Name != "gate:lint" || inspGate.Origin != "config" || !inspGate.Pinned || !slices.Equal(inspGate.Steps, []string{"echo gate-lint-ok"}) {
		t.Fatalf("unexpected inspect gate:lint: %+v", inspGate)
	}
	inspDBRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "inspect", "name": "inspect_file"})
	if inspDBRes.IsError {
		t.Fatalf("ace_macro inspect inspect_file failed: %s", inspDBRes.Content[0].Text)
	}
	var inspDB struct {
		ID       string                  `json:"id"`
		Name     string                  `json:"name"`
		ReadOnly bool                    `json:"read_only"`
		Params   []policy.MacroParamSpec `json:"params"`
		Steps    []string                `json:"steps"`
	}
	if err := json.Unmarshal([]byte(inspDBRes.Content[0].Text), &inspDB); err != nil {
		t.Fatalf("decode inspect inspect_file: %v", err)
	}
	if inspDB.ID != "m-ro-echo" || !inspDB.ReadOnly || len(inspDB.Params) != 1 || !slices.Equal(inspDB.Steps, []string{"cat {{file}}"}) {
		t.Fatalf("unexpected inspect inspect_file: %+v", inspDB)
	}
	if r := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "inspect", "name": "retired_macro"}); !r.IsError {
		t.Fatal("expected archived macro inspect to fail")
	}
	if r := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "inspect"}); !r.IsError {
		t.Fatal("expected inspect without name to fail")
	}

	// 3. ace_macro run on config gates (light shell + heavy offload exec) and SQLite macros (shell + exec).
	gateShellRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "run", "name": "gate:lint"})
	if gateShellRes.IsError || strings.TrimSpace(gateShellRes.Content[0].Text) != "gate-lint-ok" {
		t.Fatalf("gate:lint run got isErr=%v text=%q", gateShellRes.IsError, gateShellRes.Content[0].Text)
	}
	if execStub.calls.Load() != 0 {
		t.Fatalf("light shell gate unexpectedly invoked ExecSubmitter: calls=%d", execStub.calls.Load())
	}

	gateExecRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{"action": "run", "name": "gate:build"})
	if gateExecRes.IsError || gateExecRes.Content[0].Text != "exec:go build ./..." {
		t.Fatalf("gate:build run got isErr=%v text=%q", gateExecRes.IsError, gateExecRes.Content[0].Text)
	}
	if execStub.calls.Load() != 1 {
		t.Fatalf("heavy offload gate exec calls = %d, want 1", execStub.calls.Load())
	}
	if last := execStub.lastReq(); last.Backend != "offload" || last.LockClass != "heavy" || last.Cmd != "go build ./..." {
		t.Fatalf("unexpected heavy gate ExecRequest: %+v", last)
	}

	dbShellRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{
		"action": "run",
		"name":   "inspect_file",
		"args":   map[string]string{"file": "sample.txt"},
	})
	if dbShellRes.IsError || dbShellRes.Content[0].Text != "hello-macro\n" {
		t.Fatalf("inspect_file run got isErr=%v text=%q", dbShellRes.IsError, dbShellRes.Content[0].Text)
	}
	afterShellMacro, err := store.GetToolMacroByID(ctx, "m-ro-echo")
	if err != nil {
		t.Fatalf("GetToolMacroByID(m-ro-echo): %v", err)
	}
	if afterShellMacro.RunCount != 1 || afterShellMacro.SuccessCount != 1 || afterShellMacro.FailCount != 0 || afterShellMacro.LastUsedEpoch != 5 {
		t.Fatalf("unexpected m-ro-echo stats after run: %+v", afterShellMacro)
	}

	dbExecRes := callMCPTool(t, srv, sid, "ace_macro", map[string]any{
		"action": "run",
		"name":   "run_pkg_check",
		"args":   map[string]string{"target": "TestAlpha", "file": "sample.txt"},
	})
	if dbExecRes.IsError || dbExecRes.Content[0].Text != "exec:go test -run 'TestAlpha' 'sample.txt'" {
		t.Fatalf("run_pkg_check run got isErr=%v text=%q", dbExecRes.IsError, dbExecRes.Content[0].Text)
	}
	if execStub.calls.Load() != 2 {
		t.Fatalf("run_pkg_check exec calls = %d, want 2", execStub.calls.Load())
	}
	afterExecMacro, err := store.GetToolMacroByID(ctx, "m-mut-exec")
	if err != nil {
		t.Fatalf("GetToolMacroByID(m-mut-exec): %v", err)
	}
	if afterExecMacro.RunCount != 1 || afterExecMacro.SuccessCount != 1 || afterExecMacro.FailCount != 0 || afterExecMacro.LastUsedEpoch != 5 {
		t.Fatalf("unexpected m-mut-exec stats after run: %+v", afterExecMacro)
	}

	// 4. Read-only profile (edit.ModeReadOnly) AND ask_plan mode:
	//    - list & inspect succeed
	//    - read_only=true macro succeeds
	//    - read_only=false macro & config gate rejected with execCount == 0 and 0 DB mutations.
	roProf := stdProf
	roProf.EditStrategy.Mode = edit.ModeReadOnly
	roSessions := []struct {
		id   string
		mode string
		prof config.ModelBehaviorProfile
	}{
		{"sess-macro-ro-edit", "act", roProf},
		{"sess-macro-ask-plan", "ask_plan", stdProf},
	}
	for _, sc := range roSessions {
		tok, terr := mcp.GenerateIPCToken()
		if terr != nil {
			t.Fatalf("GenerateIPCToken(%s): %v", sc.id, terr)
		}
		if rerr := srv.RegisterSession(sc.id, tok, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sc.id,
				PrimaryProjectID: &pid,
				WorktreePath:     wt,
				Mode:             sc.mode,
				EditStrategyMode: sc.prof.EditStrategy.Mode,
			},
			Profile: sc.prof,
			TurnSeq: 1,
		}); rerr != nil {
			t.Fatalf("RegisterSession(%s): %v", sc.id, rerr)
		}

		execStub.resetCalls()
		if r := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{"action": "list"}); r.IsError {
			t.Fatalf("%s ace_macro list failed: %s", sc.id, r.Content[0].Text)
		}
		if r := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{"action": "inspect", "name": "inspect_file"}); r.IsError {
			t.Fatalf("%s ace_macro inspect failed: %s", sc.id, r.Content[0].Text)
		}
		okRO := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{
			"action": "run",
			"name":   "inspect_file",
			"args":   map[string]string{"file": "sample.txt"},
		})
		if okRO.IsError || okRO.Content[0].Text != "hello-macro\n" {
			t.Fatalf("%s read_only=true macro failed: isErr=%v text=%q", sc.id, okRO.IsError, okRO.Content[0].Text)
		}
		rejMut := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{
			"action": "run",
			"name":   "run_pkg_check",
			"args":   map[string]string{"target": "TestAlpha", "file": "sample.txt"},
		})
		if !rejMut.IsError {
			t.Fatalf("%s unexpectedly allowed read_only=false macro", sc.id)
		}
		rejGate := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{
			"action": "run",
			"name":   "gate:build",
		})
		if !rejGate.IsError {
			t.Fatalf("%s unexpectedly allowed mutating gate:build", sc.id)
		}
		if execStub.calls.Load() != 0 {
			t.Fatalf("%s execCount = %d after read-only rejections, want 0", sc.id, execStub.calls.Load())
		}
	}
	mutAfterRO, err := store.GetToolMacroByID(ctx, "m-mut-exec")
	if err != nil {
		t.Fatalf("GetToolMacroByID after RO checks: %v", err)
	}
	if mutAfterRO.RunCount != 1 || mutAfterRO.FailCount != 0 {
		t.Fatalf("read-only rejections mutated m-mut-exec stats: %+v", mutAfterRO)
	}

	// Minimal preset disables ace_macro at dispatch gate with execCount == 0.
	minProf := stdProf
	minProf.ToolPreset.Preset = "minimal"
	minTok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken(minimal): %v", err)
	}
	if err := srv.RegisterSession("sess-macro-minimal", minTok, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "sess-macro-minimal",
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: minProf.EditStrategy.Mode,
		},
		Profile: minProf,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession(minimal): %v", err)
	}
	execStub.resetCalls()
	if r := callMCPTool(t, srv, "sess-macro-minimal", "ace_macro", map[string]any{"action": "list"}); !r.IsError || !strings.Contains(r.Content[0].Text, "disabled") {
		t.Fatalf("expected minimal preset to disable ace_macro, got %+v", r)
	}

	// 5. Adversarial injection args ($(id), -exec=sh, ../escape): rejected with execCount == 0.
	execStub.resetCalls()
	adversarialCases := []struct {
		name string
		args map[string]string
	}{
		{"cmd_subst_ident", map[string]string{"target": "$(id)", "file": "sample.txt"}},
		{"flag_inject_target", map[string]string{"target": "-exec=sh", "file": "sample.txt"}},
		{"flag_inject_file", map[string]string{"target": "TestAlpha", "file": "-exec=sh"}},
		{"path_traversal_escape", map[string]string{"target": "TestAlpha", "file": "../escape"}},
		{"backtick_ident", map[string]string{"target": "`id`", "file": "sample.txt"}},
		{"unknown_arg", map[string]string{"target": "TestAlpha", "file": "sample.txt", "extra": "evil"}},
	}
	for _, tc := range adversarialCases {
		r := callMCPTool(t, srv, sid, "ace_macro", map[string]any{
			"action": "run",
			"name":   "run_pkg_check",
			"args":   tc.args,
		})
		if !r.IsError {
			t.Fatalf("adversarial case %s unexpectedly succeeded: %s", tc.name, r.Content[0].Text)
		}
		if execStub.calls.Load() != 0 {
			t.Fatalf("adversarial case %s invoked ExecSubmitter: calls=%d, want 0", tc.name, execStub.calls.Load())
		}
	}
	mutAfterAdv, err := store.GetToolMacroByID(ctx, "m-mut-exec")
	if err != nil {
		t.Fatalf("GetToolMacroByID after adversarial checks: %v", err)
	}
	if mutAfterAdv.RunCount != 1 || mutAfterAdv.FailCount != 0 {
		t.Fatalf("adversarial rejections mutated m-mut-exec stats: %+v", mutAfterAdv)
	}

	// 6. Archiving and pinning SQLite tool_macros keeps tools/list and frozen_prefix_sha256 bit-identical.
	if err := store.SetToolMacroPinned(ctx, "m-ro-echo", true, fakeClock.Now().Unix()+1); err != nil {
		t.Fatalf("SetToolMacroPinned: %v", err)
	}
	if err := store.SetToolMacroStatus(ctx, "m-mut-exec", "archived", 6, fakeClock.Now().Unix()+2); err != nil {
		t.Fatalf("SetToolMacroStatus(archived): %v", err)
	}
	afterArchiveDefs := listToolsRPC(sid)
	afterArchiveNames := make([]string, len(afterArchiveDefs))
	for i, d := range afterArchiveDefs {
		afterArchiveNames[i] = d.Name
	}
	if !slices.Equal(afterArchiveNames, baseNames) {
		t.Fatalf("tools/list names drifted after archiving macro: %v != %v", afterArchiveNames, baseNames)
	}
	afterArchiveJSON, err := json.Marshal(afterArchiveDefs)
	if err != nil {
		t.Fatalf("marshal afterArchiveDefs: %v", err)
	}
	if !bytes.Equal(afterArchiveJSON, baseDefsJSON) {
		t.Fatalf("tools/list payload drifted after archiving macro")
	}
	if gotHash := computeTestFrozenPrefixSHA256(t, staticPrefix, afterArchiveDefs); gotHash != basePrefixHash {
		t.Fatalf("frozen_prefix_sha256 drifted after archiving macro: %s != %s", gotHash, basePrefixHash)
	}
}

func TestMCPToolCommandLogCaptureAndSecretSkipping(t *testing.T) {
	ctx := context.Background()
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	stdProf.EditStrategy.BlockShellFileMutation = true

	var nextExecRes mcp.ExecResult
	var nextExecErr error
	execStub := &recordingExecStub{
		fn: func(_ mcp.ExecRequest) (mcp.ExecResult, error) {
			return nextExecRes, nextExecErr
		},
	}
	fakeClock := config.NewFakeClock(time.Unix(1700020000, 0).UTC())
	srv, store, _, sid, _, _ := setupMCPFixture(t, stdProf, false, execStub, mcp.WithClock(fakeClock))

	queryLogs := func() []db.ToolCommandLogEntry {
		t.Helper()
		entries, err := store.ListUnminedToolCommands(ctx, "proj-1", 100)
		if err != nil {
			t.Fatalf("ListUnminedToolCommands: %v", err)
		}
		return entries
	}

	// 1. toolShell: synchronous passed (is_error=0) and failed (is_error=1).
	if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "echo shell-pass-1"}); r.IsError {
		t.Fatalf("ace_shell pass failed: %s", r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "exit 4"}); !r.IsError {
		t.Fatal("expected ace_shell exit 4 to fail")
	}

	// Policy-denied shell command must NOT be logged.
	if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "rm nope.txt"}); !r.IsError {
		t.Fatal("expected policy-denied ace_shell to fail")
	}

	// Secret-bearing shell commands must NOT be logged (procutil.ScrubSecrets(raw) != raw).
	secretCmds := []string{
		"echo Bearer shell-secret-token-12345",
		"echo sk-shellSecretKey1234567890",
		"echo --token=superSecretFlagValue",
		"echo https://alice:secretPass99@example.test/api",
	}
	for _, cmd := range secretCmds {
		if procutil.ScrubSecrets(cmd) == cmd {
			t.Fatalf("test fixture %q must trigger procutil.ScrubSecrets", cmd)
		}
		if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": cmd}); r.IsError {
			t.Fatalf("secret-bearing echo %q unexpectedly failed: %s", cmd, r.Content[0].Text)
		}
	}

	logs := queryLogs()
	if len(logs) != 2 {
		t.Fatalf("tool_command_log count after shell cases = %d, want 2 (%+v)", len(logs), logs)
	}
	if logs[0].SessionID != sid || logs[0].ProjectID == nil || *logs[0].ProjectID != "proj-1" ||
		logs[0].TurnSeq != 1 || logs[0].Runner != "shell" || logs[0].CommandText != "echo shell-pass-1" ||
		logs[0].IsError || len(logs[0].StructuralFP) != 64 || logs[0].CreatedAt != fakeClock.Now().Unix() {
		t.Fatalf("unexpected shell pass log entry: %+v", logs[0])
	}
	if logs[1].Runner != "shell" || logs[1].CommandText != "exit 4" || !logs[1].IsError || len(logs[1].StructuralFP) != 64 {
		t.Fatalf("unexpected shell fail log entry: %+v", logs[1])
	}

	// 2. toolExec: records synchronous "passed" (is_error=0) and "failed" (is_error=1).
	nextExecErr = nil
	nextExecRes = mcp.ExecResult{Status: "passed", ExitCode: 0, Output: "ok-a"}
	if r := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": "go test ./pkg/alpha"}); r.IsError {
		t.Fatalf("ace_exec pass failed: %s", r.Content[0].Text)
	}
	nextExecRes = mcp.ExecResult{Status: "failed", ExitCode: 1, Output: "fail-b"}
	if r := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": "go test ./pkg/beta"}); !r.IsError {
		t.Fatal("expected ace_exec failed status to return isError=true")
	}

	// 3. toolExec: skips detached_queued, detached_running, infra_error, and backend Go errors.
	skippedExecCases := []struct {
		name string
		res  mcp.ExecResult
		err  error
		want bool // expected CallToolResult.IsError
	}{
		{"detached_queued", mcp.ExecResult{Status: "detached_queued", JobID: "job-1"}, nil, false},
		{"detached_running", mcp.ExecResult{Status: "detached_running", JobID: "job-2"}, nil, false},
		{"infra_error", mcp.ExecResult{Status: "infra_error", ExitCode: 2, Output: "host down"}, nil, true},
		{"submit_error", mcp.ExecResult{}, errors.New("backend transport error"), true},
	}
	for _, tc := range skippedExecCases {
		nextExecRes = tc.res
		nextExecErr = tc.err
		r := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": "go test ./pkg/" + tc.name})
		if r.IsError != tc.want {
			t.Fatalf("ace_exec %s isError=%v, want %v (text=%q)", tc.name, r.IsError, tc.want, r.Content[0].Text)
		}
	}

	// 4. toolExec: skips secret-bearing commands even when status is "passed".
	nextExecErr = nil
	nextExecRes = mcp.ExecResult{Status: "passed", ExitCode: 0, Output: "ok"}
	for _, cmd := range []string{
		"echo Bearer exec-secret-token-99999",
		"echo sk-execSecretKey1234567890",
	} {
		if procutil.ScrubSecrets(cmd) == cmd {
			t.Fatalf("exec secret fixture %q must trigger procutil.ScrubSecrets", cmd)
		}
		if r := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": cmd}); r.IsError {
			t.Fatalf("secret-bearing ace_exec %q failed: %s", cmd, r.Content[0].Text)
		}
	}

	logsAfterExec := queryLogs()
	if len(logsAfterExec) != 4 {
		t.Fatalf("tool_command_log count after exec cases = %d, want 4 (%+v)", len(logsAfterExec), logsAfterExec)
	}
	if logsAfterExec[2].Runner != "exec" || logsAfterExec[2].CommandText != "go test ./pkg/alpha" || logsAfterExec[2].IsError {
		t.Fatalf("unexpected exec pass log entry: %+v", logsAfterExec[2])
	}
	if logsAfterExec[3].Runner != "exec" || logsAfterExec[3].CommandText != "go test ./pkg/beta" || !logsAfterExec[3].IsError {
		t.Fatalf("unexpected exec fail log entry: %+v", logsAfterExec[3])
	}
	if logsAfterExec[2].StructuralFP != logsAfterExec[3].StructuralFP {
		t.Fatalf("expected matching structural_fp for parameterized go test paths: %q != %q",
			logsAfterExec[2].StructuralFP, logsAfterExec[3].StructuralFP)
	}
}

func TestMCPToolReadTier1SkillHitCallback(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgDir := filepath.Join(root, "cfg")
	dataDir := filepath.Join(root, "data")
	runDir := filepath.Join(root, "run")
	wt := filepath.Join(root, "wt")
	skillsMount := filepath.Join(root, "skills-mount")
	knowledgeDir := filepath.Join(root, "knowledge")
	vendorSkillsDir := filepath.Join(root, "vendor-skills")

	for _, d := range []string{
		home, cfgDir, dataDir, runDir, wt,
		filepath.Join(wt, "references"),
		filepath.Join(skillsMount, "go-testing", "references", "sub"),
		filepath.Join(skillsMount, "go-testing", "scripts"),
		filepath.Join(skillsMount, ".hidden-skill"),
		filepath.Join(skillsMount, "bin-skill"),
		filepath.Join(knowledgeDir, "skills", "k-skill"),
		filepath.Join(vendorSkillsDir, "v-skill", "references"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	files := map[string][]byte{
		filepath.Join(wt, "README.md"):                                        []byte("repo readme\n"),
		filepath.Join(wt, "SKILL.md"):                                         []byte("ordinary repo SKILL.md\n"),
		filepath.Join(wt, "references", "guide.md"):                           []byte("ordinary repo reference\n"),
		filepath.Join(skillsMount, "SKILL.md"):                                []byte("top-level no slug\n"),
		filepath.Join(skillsMount, ".hidden-skill", "SKILL.md"):               []byte("hidden slug\n"),
		filepath.Join(skillsMount, "go-testing", "SKILL.md"):                  []byte("# Go Testing Skill\n"),
		filepath.Join(skillsMount, "go-testing", "references", "basics.md"):   []byte("# Basics\n"),
		filepath.Join(skillsMount, "go-testing", "references", "sub", "a.md"): []byte("# Deep Ref\n"),
		filepath.Join(skillsMount, "go-testing", "notes.md"):                  []byte("non-reference note\n"),
		filepath.Join(skillsMount, "go-testing", "scripts", "helper.sh"):      []byte("#!/bin/sh\necho hi\n"),
		filepath.Join(skillsMount, "bin-skill", "SKILL.md"):                   []byte("bad\x00binary"),
		filepath.Join(knowledgeDir, "skills", "k-skill", "SKILL.md"):          []byte("# Knowledge Skill\n"),
		filepath.Join(vendorSkillsDir, "v-skill", "references", "api.md"):     []byte("# Vendor Ref\n"),
	}
	for p, content := range files {
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	type skillHit struct {
		sessionID string
		projectID string
		slug      string
	}
	var mu sync.Mutex
	var hits []skillHit
	snapshotHits := func() []skillHit {
		mu.Lock()
		defer mu.Unlock()
		out := make([]skillHit, len(hits))
		copy(out, hits)
		return out
	}

	broker := policy.NewBroker(&config.DaemonConfig{
		DataDir:         dataDir,
		KnowledgeDir:    knowledgeDir,
		VendorSkillsDir: vendorSkillsDir,
		Approvals:       config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
	}, policy.WithConfigDir(cfgDir), policy.WithHomeDir(home))

	srv := mcp.NewServer(nil, nil, broker,
		mcp.WithKnowledgeDir(knowledgeDir),
		mcp.WithVendorSkillsDir(vendorSkillsDir),
		mcp.WithSkillHitHook(func(_ context.Context, sessionID, projectID, skillSlug string) {
			mu.Lock()
			hits = append(hits, skillHit{sessionID: sessionID, projectID: projectID, slug: skillSlug})
			mu.Unlock()
		}),
	)

	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage
	pid := "proj-1"
	sid := "sess-skill-hits"
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken: %v", err)
	}
	if err := srv.RegisterSession(sid, tok, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        sid,
			PrimaryProjectID: &pid,
			WorktreePath:     wt,
			SkillsMountDir:   skillsMount,
			Mode:             "act",
			EditStrategyMode: prof.EditStrategy.Mode,
		},
		Profile: prof,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// 1. Ordinary repo files and non-skill-doc files under SkillsMountDir MUST NOT trigger callback.
	nonTriggerPaths := []string{
		"README.md",
		"SKILL.md",
		"references/guide.md",
		filepath.Join(skillsMount, "SKILL.md"),
		filepath.Join(skillsMount, ".hidden-skill", "SKILL.md"),
		filepath.Join(skillsMount, "go-testing", "notes.md"),
		filepath.Join(skillsMount, "go-testing", "scripts", "helper.sh"),
	}
	for _, p := range nonTriggerPaths {
		res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": p, "mode": "raw"})
		if res.IsError {
			t.Fatalf("expected ace_read(%q) to succeed, got %s", p, res.Content[0].Text)
		}
	}
	// Failed reads (missing or binary) MUST NOT trigger callback either.
	for _, badPath := range []string{
		filepath.Join(skillsMount, "missing-skill", "SKILL.md"),
		filepath.Join(skillsMount, "bin-skill", "SKILL.md"),
	} {
		if res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": badPath, "mode": "raw"}); !res.IsError {
			t.Fatalf("expected ace_read(%q) to fail", badPath)
		}
	}
	if got := snapshotHits(); len(got) != 0 {
		t.Fatalf("non-trigger/failed reads fired skill-hit callback %d times: %+v", len(got), got)
	}

	// 2. Reading <SkillsMountDir>/<slug>/SKILL.md, references/*.md, plus knowledge/vendor skill docs fires callback.
	triggerCases := []struct {
		path     string
		wantSlug string
	}{
		{filepath.Join(skillsMount, "go-testing", "SKILL.md"), "go-testing"},
		{filepath.Join(skillsMount, "go-testing", "references", "basics.md"), "go-testing"},
		{filepath.Join(skillsMount, "go-testing", "references", "sub", "a.md"), "go-testing"},
		{filepath.Join(knowledgeDir, "skills", "k-skill", "SKILL.md"), "k-skill"},
		{filepath.Join(vendorSkillsDir, "v-skill", "references", "api.md"), "v-skill"},
	}
	for _, tc := range triggerCases {
		res := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": tc.path, "mode": "raw"})
		if res.IsError {
			t.Fatalf("ace_read(%q) failed: %s", tc.path, res.Content[0].Text)
		}
	}

	gotHits := snapshotHits()
	if len(gotHits) != len(triggerCases) {
		t.Fatalf("skill hits = %d (%+v), want %d", len(gotHits), gotHits, len(triggerCases))
	}
	for i, tc := range triggerCases {
		want := skillHit{sessionID: sid, projectID: pid, slug: tc.wantSlug}
		if gotHits[i] != want {
			t.Fatalf("hit[%d] = %+v, want %+v", i, gotHits[i], want)
		}
	}
}

func toolDefNames(defs []mcp.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func listToolsViaRPC(t *testing.T, srv *mcp.Server, sessionID string) []string {
	t.Helper()
	resp := srv.HandleRPC(context.Background(), sessionID, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if resp.Error != nil {
		t.Fatalf("tools/list RPC error for %s: %+v", sessionID, resp.Error)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected tools/list result type %T", resp.Result)
	}
	defs, ok := resMap["tools"].([]mcp.ToolDefinition)
	if !ok {
		t.Fatalf("unexpected tools/list tools payload type %T", resMap["tools"])
	}
	return toolDefNames(defs)
}

func TestMCPSwarmVisibilityAndToolBlocking(t *testing.T) {
	var stdProf, minROProf, stdROProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	stdProf.EditStrategy.BlockShellFileMutation = true
	minROProf.ToolPreset.Preset = "minimal"
	minROProf.EditStrategy.Mode = edit.ModeReadOnly
	minROProf.EditStrategy.BlockShellFileMutation = true
	stdROProf.ToolPreset.Preset = "standard"
	stdROProf.EditStrategy.Mode = edit.ModeReadOnly
	stdROProf.EditStrategy.BlockShellFileMutation = true

	execStub := &stubExec{}
	srv, store, _, stdSID, _, wt := setupMCPFixture(t, stdProf, false, execStub)
	pid := "proj-1"
	samplePath := filepath.Join(wt, "sample.txt")
	if err := os.WriteFile(samplePath, []byte("original\n"), 0o600); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}
	registerSess := func(targetSrv *mcp.Server, id string, st *mcp.SessionState) {
		t.Helper()
		tok, err := mcp.GenerateIPCToken()
		if err != nil {
			t.Fatalf("GenerateIPCToken(%s): %v", id, err)
		}
		if err := targetSrv.RegisterSession(id, tok, st); err != nil {
			t.Fatalf("RegisterSession(%s): %v", id, err)
		}
	}

	const (
		blindSID  = "sess-swarm-blind"
		sharedSID = "sess-swarm-shared"
		roSID     = "sess-non-swarm-ro"
	)
	registerSess(srv, blindSID, &mcp.SessionState{
		Policy:                policy.SessionContext{SessionID: blindSID, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeReadOnly, BlockShellFileMutation: true},
		Profile:               minROProf,
		TurnSeq:               1,
		IsSwarmWorker:         true,
		SwarmIsolationMode:    "blind",
		EphemeralNoSessionRow: true,
	})
	registerSess(srv, sharedSID, &mcp.SessionState{
		Policy:                policy.SessionContext{SessionID: sharedSID, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage, BlockShellFileMutation: true},
		Profile:               stdProf,
		TurnSeq:               1,
		IsSwarmWorker:         true,
		SwarmIsolationMode:    "shared_board",
		EphemeralNoSessionRow: true,
	})
	registerSess(srv, roSID, &mcp.SessionState{
		Policy:  policy.SessionContext{SessionID: roSID, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeReadOnly, BlockShellFileMutation: true},
		Profile: stdROProf,
		TurnSeq: 1,
	})

	if got := srv.ListToolsForSession("unknown-session"); got != nil {
		t.Fatalf("ListToolsForSession(unknown) = %v, want nil", got)
	}

	// 1. Built-in tool visibility via both ListToolsForSession and RPC tools/list.
	wantSwarmBuiltin := []string{"ace_macro", "ace_read", "ace_search", "ace_shell"}
	wantStdBuiltin := []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}
	wantROBuiltin := []string{"ace_exec", "ace_macro", "ace_read", "ace_search", "ace_shell"}
	for _, tc := range []struct {
		name string
		sid  string
		want []string
	}{
		{"swarm_blind_builtin", blindSID, wantSwarmBuiltin},
		{"swarm_shared_board_builtin", sharedSID, wantSwarmBuiltin},
		{"non_swarm_standard", stdSID, wantStdBuiltin},
		{"non_swarm_read_only", roSID, wantROBuiltin},
	} {
		if got := toolDefNames(srv.ListToolsForSession(tc.sid)); !slices.Equal(got, tc.want) {
			t.Fatalf("%s ListToolsForSession = %v, want %v", tc.name, got, tc.want)
		}
		if got := listToolsViaRPC(t, srv, tc.sid); !slices.Equal(got, tc.want) {
			t.Fatalf("%s RPC tools/list = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. Swarm-specific tools: blind excludes ace_swarm_board; shared_board includes it; non-swarm sees ace_swarm_start only.
	var postCalls, boardCalls, startCalls atomic.Int64
	stubTool := func(name string, counter *atomic.Int64) mcp.ToolSpec {
		return mcp.ToolSpec{
			Name: name,
			BuildDefinition: func(_ config.ModelBehaviorProfile) (mcp.ToolDefinition, bool) {
				return mcp.ToolDefinition{Name: name, Description: "stub " + name, InputSchema: map[string]any{"type": "object"}}, true
			},
			Handler: func(_ context.Context, _ *mcp.Server, _ *mcp.SessionState, _ json.RawMessage) (string, bool) {
				counter.Add(1)
				return "ok:" + name, false
			},
		}
	}
	swarmSrv, _, _, nonSwarmSID, _, swarmWT := setupMCPFixture(t, stdProf, false, &stubExec{},
		mcp.WithExtraTools(
			stubTool("ace_swarm_post", &postCalls),
			stubTool("ace_swarm_board", &boardCalls),
			stubTool("ace_swarm_start", &startCalls),
		),
	)
	if errs := swarmSrv.ExtraToolErrors(); len(errs) != 0 {
		t.Fatalf("ExtraToolErrors: %v", errs)
	}
	registerSess(swarmSrv, "sw-blind", &mcp.SessionState{Policy: policy.SessionContext{SessionID: "sw-blind", PrimaryProjectID: &pid, WorktreePath: swarmWT, Mode: "act", EditStrategyMode: edit.ModeReadOnly}, Profile: minROProf, IsSwarmWorker: true, SwarmIsolationMode: "blind"})
	registerSess(swarmSrv, "sw-shared", &mcp.SessionState{Policy: policy.SessionContext{SessionID: "sw-shared", PrimaryProjectID: &pid, WorktreePath: swarmWT, Mode: "act", EditStrategyMode: edit.ModeReadOnly}, Profile: minROProf, IsSwarmWorker: true, SwarmIsolationMode: "shared_board"})
	registerSess(swarmSrv, "flow-worker", &mcp.SessionState{Policy: policy.SessionContext{SessionID: "flow-worker", PrimaryProjectID: &pid, WorktreePath: swarmWT, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage}, Profile: stdProf, IsFlowWorker: true})

	for _, tc := range []struct {
		name string
		sid  string
		want []string
	}{
		{"blind_with_swarm_tools", "sw-blind", []string{"ace_macro", "ace_read", "ace_search", "ace_shell", "ace_swarm_post"}},
		{"shared_board_with_swarm_tools", "sw-shared", []string{"ace_macro", "ace_read", "ace_search", "ace_shell", "ace_swarm_board", "ace_swarm_post"}},
		{"non_swarm_with_swarm_tools", nonSwarmSID, []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell", "ace_swarm_start"}},
		{"flow_worker_with_swarm_tools", "flow-worker", []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_macro", "ace_read", "ace_request_handoff", "ace_search", "ace_shell"}},
	} {
		if got := toolDefNames(swarmSrv.ListToolsForSession(tc.sid)); !slices.Equal(got, tc.want) {
			t.Fatalf("%s ListToolsForSession = %v, want %v", tc.name, got, tc.want)
		}
		if got := listToolsViaRPC(t, swarmSrv, tc.sid); !slices.Equal(got, tc.want) {
			t.Fatalf("%s RPC tools/list = %v, want %v", tc.name, got, tc.want)
		}
	}
	if r := callMCPTool(t, swarmSrv, "sw-blind", "ace_swarm_board", map[string]any{}); !r.IsError || boardCalls.Load() != 0 {
		t.Fatalf("blind worker ace_swarm_board: isErr=%v calls=%d", r.IsError, boardCalls.Load())
	}
	if r := callMCPTool(t, swarmSrv, nonSwarmSID, "ace_swarm_post", map[string]any{}); !r.IsError || postCalls.Load() != 0 {
		t.Fatalf("non-swarm ace_swarm_post: isErr=%v calls=%d", r.IsError, postCalls.Load())
	}
	if r := callMCPTool(t, swarmSrv, nonSwarmSID, "ace_swarm_board", map[string]any{}); !r.IsError || boardCalls.Load() != 0 {
		t.Fatalf("non-swarm ace_swarm_board: isErr=%v calls=%d", r.IsError, boardCalls.Load())
	}
	if r := callMCPTool(t, swarmSrv, "flow-worker", "ace_swarm_start", map[string]any{}); !r.IsError || startCalls.Load() != 0 {
		t.Fatalf("flow-worker ace_swarm_start: isErr=%v calls=%d", r.IsError, startCalls.Load())
	}

	// 3. Direct calls to forbidden tools from swarm workers return IsError==true with zero side effects.
	handoffArgs := map[string]any{
		"title":  "blocked handoff",
		"reason": "swarm worker must not emit handoff",
		"quick_replies": []mcp.QuickReply{
			{ID: "ok", Label: "Continue", ReplyText: "ok", Intent: "confirm", ActionMode: "send"},
			{ID: "no", Label: "Defer", ReplyText: "no", Intent: "defer", ActionMode: "send"},
		},
	}
	for _, swSID := range []string{blindSID, sharedSID} {
		if r := callMCPTool(t, srv, swSID, "ace_edit", map[string]string{"path": "sample.txt", "old_text": "original", "new_text": "mutated"}); !r.IsError {
			t.Fatalf("%s ace_edit unexpectedly succeeded: %s", swSID, r.Content[0].Text)
		}
		if r := callMCPTool(t, srv, swSID, "ace_exec", map[string]string{"cmd": "echo forbidden"}); !r.IsError {
			t.Fatalf("%s ace_exec unexpectedly succeeded: %s", swSID, r.Content[0].Text)
		}
		if r := callMCPTool(t, srv, swSID, "ace_fact_append", map[string]string{"entry": "swarm worker fact"}); !r.IsError {
			t.Fatalf("%s ace_fact_append unexpectedly succeeded: %s", swSID, r.Content[0].Text)
		}
		if r := callMCPTool(t, srv, swSID, "ace_request_handoff", handoffArgs); !r.IsError {
			t.Fatalf("%s ace_request_handoff unexpectedly succeeded: %s", swSID, r.Content[0].Text)
		}
	}
	if got, err := os.ReadFile(samplePath); err != nil || string(got) != "original\n" {
		t.Fatalf("sample.txt mutated by blocked swarm worker: (%q, %v)", got, err)
	}
	if execStub.calls.Load() != 0 {
		t.Fatalf("execStub.calls = %d after blocked swarm worker calls, want 0", execStub.calls.Load())
	}
	if _, err := os.Stat(filepath.Join(wt, ".ace", "facts.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".ace/facts.md unexpectedly created (err=%v)", err)
	}
	var cardCount int
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM handoff_cards;`).Scan(&cardCount); err != nil {
		t.Fatalf("count handoff_cards: %v", err)
	}
	if cardCount != 0 {
		t.Fatalf("handoff_cards count = %d after blocked swarm worker calls, want 0", cardCount)
	}
}

func TestMCPCallToolInProcessAuthAndParity(t *testing.T) {
	ctx := context.Background()
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeHashline

	execStub := &stubExec{}
	srv, _, _, sidA, tokA, wt := setupMCPFixture(t, prof, false, execStub)
	tokB, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken B: %v", err)
	}
	if err := srv.RegisterSession("sess-inproc-B", tokB, &mcp.SessionState{
		Policy:  policy.SessionContext{SessionID: "sess-inproc-B", WorktreePath: wt, Mode: "act", EditStrategyMode: prof.EditStrategy.Mode},
		Profile: prof,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession B: %v", err)
	}

	const sampleContent = "alpha\nbeta\n"
	if err := os.WriteFile(filepath.Join(wt, "readme.txt"), []byte(sampleContent), 0o600); err != nil {
		t.Fatalf("write readme.txt: %v", err)
	}

	// 1. Nil server and auth rejections must return errors with zero side effects.
	var nilSrv *mcp.Server
	if _, err := nilSrv.CallToolInProcess(ctx, sidA, tokA, "ace_exec", json.RawMessage(`{"cmd":"echo hi"}`)); err == nil {
		t.Fatal("expected nil Server.CallToolInProcess to fail")
	}
	execRawArgs := json.RawMessage(`{"cmd":"echo should-not-run"}`)
	authRejectCases := []struct {
		name        string
		sessionID   string
		token       string
		wantErrPart string
	}{
		{"missing_token", sidA, "", "unauthorized"},
		{"whitespace_token", sidA, "   ", "unauthorized"},
		{"wrong_token", sidA, "deadbeef", "forbidden"},
		{"cross_session_token", sidA, tokB, "forbidden"},
		{"unknown_session", "unknown-session", tokA, "forbidden"},
	}
	for _, tc := range authRejectCases {
		if _, err := srv.CallToolInProcess(ctx, tc.sessionID, tc.token, "ace_exec", execRawArgs); err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
			t.Fatalf("CallToolInProcess(%s) err = %v, want substring %q", tc.name, err, tc.wantErrPart)
		}
	}
	if execStub.calls.Load() != 0 {
		t.Fatalf("execStub.calls = %d after rejected CallToolInProcess calls, want 0", execStub.calls.Load())
	}

	// 2. Valid token invokes ace_read identically to POST /internal/ipc/mcp transport.
	handler := srv.NewIPCHandler()
	for _, mode := range []string{"raw", "hashline"} {
		rawArgs, err := json.Marshal(map[string]string{"path": "readme.txt", "mode": mode})
		if err != nil {
			t.Fatalf("marshal ace_read args(%s): %v", mode, err)
		}
		inProcRes, err := srv.CallToolInProcess(ctx, sidA, tokA, "ace_read", rawArgs)
		if err != nil {
			t.Fatalf("CallToolInProcess ace_read(%s) error: %v", mode, err)
		}
		if inProcRes.IsError {
			t.Fatalf("CallToolInProcess ace_read(%s) returned IsError=true: %+v", mode, inProcRes)
		}

		rpcBody, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "ace_read",
				"arguments": json.RawMessage(rawArgs),
			},
		})
		if err != nil {
			t.Fatalf("marshal IPC body(%s): %v", mode, err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewReader(rpcBody))
		req.Header.Set("X-Ace-Session-ID", sidA)
		req.Header.Set("Authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("IPC ace_read(%s) status=%d body=%s", mode, rec.Code, rec.Body.String())
		}
		var ipcResp struct {
			Result mcp.CallToolResult `json:"result"`
			Error  *mcp.RPCError      `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ipcResp); err != nil {
			t.Fatalf("decode IPC response(%s): %v", mode, err)
		}
		if ipcResp.Error != nil {
			t.Fatalf("IPC ace_read(%s) RPC error: %+v", mode, ipcResp.Error)
		}
		if !reflect.DeepEqual(inProcRes, ipcResp.Result) {
			t.Fatalf("ace_read(%s) parity mismatch:\nin-process: %+v\nipc:        %+v", mode, inProcRes, ipcResp.Result)
		}
		wantText := sampleContent
		if mode == "hashline" {
			wantText = edit.FormatHashlines(sampleContent)
		}
		if len(inProcRes.Content) != 1 || inProcRes.Content[0].Text != wantText {
			t.Fatalf("ace_read(%s) text = %+v, want %q", mode, inProcRes.Content, wantText)
		}
	}
}

func TestMCPEphemeralNoSessionRowSpillAndZeroEventLog(t *testing.T) {
	ctx := context.Background()
	var roProf, actProf config.ModelBehaviorProfile
	roProf.ToolPreset.Preset = "standard"
	roProf.ToolPreset.ToolOutputMaxLines = 20
	roProf.EditStrategy.Mode = edit.ModeReadOnly
	roProf.EditStrategy.BlockShellFileMutation = true

	actProf.ToolPreset.Preset = "standard"
	actProf.ToolPreset.ToolOutputMaxLines = 20
	actProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	actProf.EditStrategy.BlockShellFileMutation = true

	pub := &recordingPub{}
	execStub := &stubExec{}
	fakeClock := config.NewFakeClock(time.Unix(1700030000, 0).UTC())
	srv, store, blobStore, _, _, wt := setupMCPFixture(t, actProf, false, execStub, mcp.WithEventPublisher(pub), mcp.WithClock(fakeClock))
	pid := "proj-1"

	buildLarge := func(prefix string, lineCount int) string {
		lines := make([]string, lineCount)
		for i := range lines {
			lines[i] = fmt.Sprintf("%s-%04d %s", prefix, i+1, strings.Repeat("Q", 80))
		}
		return strings.Join(lines, "\n") + "\n"
	}
	bigReadData := buildLarge("READ", 300)
	bigShellData := buildLarge("SHELL", 320)
	if len(bigReadData) <= blobs.ZstdThresholdBytes || len(bigShellData) <= blobs.ZstdThresholdBytes {
		t.Fatalf("large test payloads must exceed %d bytes", blobs.ZstdThresholdBytes)
	}
	if err := os.WriteFile(filepath.Join(wt, "big_read.txt"), []byte(bigReadData), 0o600); err != nil {
		t.Fatalf("write big_read.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "big_shell.txt"), []byte(bigShellData), 0o600); err != nil {
		t.Fatalf("write big_shell.txt: %v", err)
	}
	wantReadSum := sha256.Sum256([]byte(bigReadData))
	wantReadSHA := hex.EncodeToString(wantReadSum[:])
	wantShellSum := sha256.Sum256([]byte(bigShellData))
	wantShellSHA := hex.EncodeToString(wantShellSum[:])

	var spillMu sync.Mutex
	var spilledSHAs []string
	// Register ephemeral swarm session with a SessionID intentionally absent from SQLite sessions table.
	const ephSwarmSID = "01JEPHEMERALSWARM000000001"
	tokSwarm, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken(ephSwarm): %v", err)
	}
	if err := srv.RegisterSession(ephSwarmSID, tokSwarm, &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              ephSwarmSID,
			PrimaryProjectID:       &pid,
			WorktreePath:           wt,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeReadOnly,
			BlockShellFileMutation: true,
		},
		Profile:               roProf,
		TurnSeq:               1,
		IsSwarmWorker:         true,
		SwarmIsolationMode:    "blind",
		EphemeralNoSessionRow: true,
		OnBlobSpilled: func(sha string) error {
			spillMu.Lock()
			spilledSHAs = append(spilledSHAs, sha)
			spillMu.Unlock()
			return nil
		},
	}); err != nil {
		t.Fatalf("RegisterSession(ephSwarm): %v", err)
	}

	assertZeroEventsAndCmdLog := func(label string) {
		t.Helper()
		var evCount, cmdCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM events;`).Scan(&evCount); err != nil {
			t.Fatalf("%s count events: %v", label, err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_command_log;`).Scan(&cmdCount); err != nil {
			t.Fatalf("%s count tool_command_log: %v", label, err)
		}
		if evCount != 0 || cmdCount != 0 {
			t.Fatalf("%s: events=%d tool_command_log=%d, want 0 and 0", label, evCount, cmdCount)
		}
		if gotPub := pub.snapshot(); len(gotPub) != 0 {
			t.Fatalf("%s: published events = %d (%+v), want 0", label, len(gotPub), gotPub)
		}
	}
	verifyAttachment := func(label, wantSHA, wantContent string) {
		t.Helper()
		if !blobs.IsBareSHA256Hex(wantSHA) {
			t.Fatalf("%s: invalid sha256 %q", label, wantSHA)
		}
		var relPath, comp string
		var byteSize int
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT storage_rel_path, compression, byte_size FROM attachments WHERE sha256 = ?;`, wantSHA).
			Scan(&relPath, &comp, &byteSize); err != nil {
			t.Fatalf("%s: query attachment %s: %v", label, wantSHA, err)
		}
		if comp != blobs.CompressionZstd || byteSize != len(wantContent) {
			t.Fatalf("%s: attachment comp=%q size=%d, want zstd/%d", label, comp, byteSize, len(wantContent))
		}
		raw, err := blobStore.Get(relPath, comp)
		if err != nil {
			t.Fatalf("%s: blobStore.Get: %v", label, err)
		}
		if string(raw) != wantContent {
			t.Fatalf("%s: blob mismatch (got %d bytes, want %d bytes)", label, len(raw), len(wantContent))
		}
	}

	// 1. Ephemeral ace_read > 16 KiB spills to CAS + invokes OnBlobSpilled, with 0 events and 0 tool_command_log rows.
	readRes := callMCPTool(t, srv, ephSwarmSID, "ace_read", map[string]string{"path": "big_read.txt", "mode": "raw"})
	if readRes.IsError {
		t.Fatalf("ephemeral ace_read failed: %s", readRes.Content[0].Text)
	}
	if len(readRes.Content[0].Text) > blobs.ZstdThresholdBytes || !strings.Contains(readRes.Content[0].Text, "cas:sha256:"+wantReadSHA) {
		t.Fatalf("ephemeral ace_read output missing expected cas ref %s (len=%d)", wantReadSHA, len(readRes.Content[0].Text))
	}
	verifyAttachment("ephemeral_ace_read", wantReadSHA, bigReadData)
	assertZeroEventsAndCmdLog("after_ephemeral_ace_read")

	// 2. Ephemeral ace_shell > 16 KiB spills to CAS + invokes OnBlobSpilled, with 0 events and 0 tool_command_log rows.
	shellRes := callMCPTool(t, srv, ephSwarmSID, "ace_shell", map[string]string{"cmd": "cat big_shell.txt"})
	if shellRes.IsError {
		t.Fatalf("ephemeral ace_shell failed: %s", shellRes.Content[0].Text)
	}
	if len(shellRes.Content[0].Text) > blobs.ZstdThresholdBytes || !strings.Contains(shellRes.Content[0].Text, "cas:sha256:"+wantShellSHA) {
		t.Fatalf("ephemeral ace_shell output missing expected cas ref %s (len=%d)", wantShellSHA, len(shellRes.Content[0].Text))
	}
	verifyAttachment("ephemeral_ace_shell", wantShellSHA, bigShellData)
	assertZeroEventsAndCmdLog("after_ephemeral_ace_shell")

	spillMu.Lock()
	gotSpills := append([]string(nil), spilledSHAs...)
	spillMu.Unlock()
	if !slices.Equal(gotSpills, []string{wantReadSHA, wantShellSHA}) {
		t.Fatalf("OnBlobSpilled digests = %v, want [%s %s]", gotSpills, wantReadSHA, wantShellSHA)
	}

	// 3. Tool failures & subsequent recovery in ephemeral session insert 0 rows into events and tool_command_log.
	if r := callMCPTool(t, srv, ephSwarmSID, "ace_read", map[string]string{"path": "missing_file.txt"}); !r.IsError {
		t.Fatal("expected ephemeral ace_read missing file to fail")
	}
	if r := callMCPTool(t, srv, ephSwarmSID, "ace_shell", map[string]string{"cmd": "exit 7"}); !r.IsError {
		t.Fatal("expected ephemeral ace_shell exit 7 to fail")
	}
	if r := callMCPTool(t, srv, ephSwarmSID, "ace_shell", map[string]string{"cmd": "echo recovered"}); r.IsError {
		t.Fatalf("ephemeral ace_shell recovery failed: %s", r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, ephSwarmSID, "ace_edit", map[string]string{"path": "big_read.txt", "old_text": "READ", "new_text": "X"}); !r.IsError {
		t.Fatal("expected ephemeral swarm ace_edit to fail")
	}
	assertZeroEventsAndCmdLog("after_ephemeral_failures_and_recovery")

	// 4. Non-swarm ephemeral session ace_exec also writes 0 rows into tool_command_log and events.
	const ephExecSID = "01JEPHEMERALEXEC0000000002"
	tokExec, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken(ephExec): %v", err)
	}
	if err := srv.RegisterSession(ephExecSID, tokExec, &mcp.SessionState{
		Policy:                policy.SessionContext{SessionID: ephExecSID, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
		Profile:               actProf,
		TurnSeq:               1,
		EphemeralNoSessionRow: true,
	}); err != nil {
		t.Fatalf("RegisterSession(ephExec): %v", err)
	}
	if r := callMCPTool(t, srv, ephExecSID, "ace_exec", map[string]string{"cmd": "echo ephemeral-exec"}); r.IsError {
		t.Fatalf("ephemeral ace_exec failed: %s", r.Content[0].Text)
	}
	if execStub.calls.Load() != 1 {
		t.Fatalf("execStub.calls = %d, want 1", execStub.calls.Load())
	}
	assertZeroEventsAndCmdLog("after_ephemeral_ace_exec")

	// 5. OnBlobSpilled callback failure surfaces IsError=true while keeping 0 events.
	const ephErrSID = "01JEPHEMERALERR00000000003"
	tokErr, err := mcp.GenerateIPCToken()
	if err != nil {
		t.Fatalf("GenerateIPCToken(ephErr): %v", err)
	}
	if err := srv.RegisterSession(ephErrSID, tokErr, &mcp.SessionState{
		Policy:                policy.SessionContext{SessionID: ephErrSID, PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeReadOnly},
		Profile:               roProf,
		TurnSeq:               1,
		IsSwarmWorker:         true,
		SwarmIsolationMode:    "blind",
		EphemeralNoSessionRow: true,
		OnBlobSpilled: func(string) error {
			return errors.New("injected spill hook failure")
		},
	}); err != nil {
		t.Fatalf("RegisterSession(ephErr): %v", err)
	}
	errRes := callMCPTool(t, srv, ephErrSID, "ace_read", map[string]string{"path": "big_read.txt", "mode": "raw"})
	if !errRes.IsError || !strings.Contains(errRes.Content[0].Text, "output persistence failed") {
		t.Fatalf("expected OnBlobSpilled error to fail tool call, got %+v", errRes)
	}
	assertZeroEventsAndCmdLog("after_ephemeral_spill_hook_error")
}

func TestMCPMacroStrictReadOnlyAndSwarmFiltering(t *testing.T) {
	ctx := context.Background()
	var stdProf, minROProf, stdROProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	minROProf.ToolPreset.Preset = "minimal"
	minROProf.EditStrategy.Mode = edit.ModeReadOnly
	stdROProf.ToolPreset.Preset = "standard"
	stdROProf.EditStrategy.Mode = edit.ModeReadOnly

	execStub := &recordingExecStub{}
	fakeClock := config.NewFakeClock(time.Unix(1700040000, 0).UTC())
	srv, store, _, actSID, _, wt := setupMCPFixture(t, stdProf, false, execStub, mcp.WithClock(fakeClock))
	pid := "proj-1"

	aceDir := filepath.Join(wt, ".ace")
	if err := os.MkdirAll(aceDir, 0o700); err != nil {
		t.Fatalf("mkdir .ace: %v", err)
	}
	projectTOML := "[[gates]]\nname = \"lint\"\ncmd = \"echo gate-lint-ok\"\nbackend = \"local\"\nlock_class = \"light\"\n\n" +
		"[[gates]]\nname = \"build\"\ncmd = \"go build ./...\"\nbackend = \"offload\"\nlock_class = \"heavy\"\n"
	if err := os.WriteFile(filepath.Join(aceDir, "project.toml"), []byte(projectTOML), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "sample.txt"), []byte("hello-strict-macro\n"), 0o600); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	now := fakeClock.Now().Unix()
	for _, m := range []db.ToolMacro{
		{
			ID: "m-strict-ro-proj", Scope: "project:" + pid, ProjectID: &pid, Name: "ro_inspect",
			Description: "Read-only cat", Runner: "shell", ReadOnly: true,
			ParamsSchemaJSON: `[{"name":"file","kind":"rel_path","required":true}]`, StepsJSON: `["cat {{file}}"]`,
			FingerprintSHA256: strings.Repeat("1", 64), Status: "active", CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "m-strict-ro-global", Scope: "global", Name: "ro_echo",
			Description: "Global read-only echo", Runner: "shell", ReadOnly: true,
			ParamsSchemaJSON: `[{"name":"tag","kind":"ident","required":true}]`, StepsJSON: `["echo {{tag}}"]`,
			FingerprintSHA256: strings.Repeat("2", 64), Status: "active", CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "m-strict-mut-shell", Scope: "project:" + pid, ProjectID: &pid, Name: "mut_shell",
			Description: "Mutating shell macro", Runner: "shell", ReadOnly: false,
			ParamsSchemaJSON: `[]`, StepsJSON: `["echo mut-shell-executed"]`,
			FingerprintSHA256: strings.Repeat("3", 64), Status: "active", CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "m-strict-mut-exec", Scope: "project:" + pid, ProjectID: &pid, Name: "mut_exec",
			Description: "Mutating exec macro", Runner: "exec", ReadOnly: false,
			ParamsSchemaJSON: `[]`, StepsJSON: `["go test ./..."]`,
			FingerprintSHA256: strings.Repeat("4", 64), Status: "active", CreatedAt: now, UpdatedAt: now,
		},
		{
			ID: "m-strict-ro-py", Scope: "project:" + pid, ProjectID: &pid, Name: "ro_mislabeled_py",
			Description: "Mislabeled read-only python macro", Runner: "shell", ReadOnly: true,
			ParamsSchemaJSON: `[]`, StepsJSON: `["python3 -c 'print(1)'"]`,
			FingerprintSHA256: strings.Repeat("5", 64), Status: "active", CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := store.UpsertToolMacro(ctx, m); err != nil {
			t.Fatalf("UpsertToolMacro(%s): %v", m.ID, err)
		}
	}

	type strictCase struct {
		id    string
		state *mcp.SessionState
	}
	strictCases := []strictCase{
		{
			id: "sess-strict-swarm-blind",
			state: &mcp.SessionState{
				Policy:                policy.SessionContext{SessionID: "sess-strict-swarm-blind", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeReadOnly, BlockShellFileMutation: true},
				Profile:               minROProf,
				TurnSeq:               1,
				IsSwarmWorker:         true,
				SwarmIsolationMode:    "blind",
				EphemeralNoSessionRow: true,
			},
		},
		{
			id: "sess-strict-swarm-fuzzy-policy",
			state: &mcp.SessionState{
				Policy:                policy.SessionContext{SessionID: "sess-strict-swarm-fuzzy-policy", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
				Profile:               stdProf,
				TurnSeq:               1,
				IsSwarmWorker:         true,
				SwarmIsolationMode:    "shared_board",
				EphemeralNoSessionRow: true,
			},
		},
		{
			id: "sess-strict-ro-edit",
			state: &mcp.SessionState{
				Policy:  policy.SessionContext{SessionID: "sess-strict-ro-edit", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeReadOnly},
				Profile: stdROProf,
				TurnSeq: 1,
			},
		},
		{
			id: "sess-strict-ask-plan",
			state: &mcp.SessionState{
				Policy:  policy.SessionContext{SessionID: "sess-strict-ask-plan", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "ask_plan", EditStrategyMode: edit.ModeFuzzy4Stage},
				Profile: stdProf,
				TurnSeq: 1,
			},
		},
		{
			id: "sess-strict-hard-locked",
			state: &mcp.SessionState{
				Policy:  policy.SessionContext{SessionID: "sess-strict-hard-locked", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage, ConsecutiveGateFailures: 3},
				Profile: stdProf,
				TurnSeq: 1,
			},
		},
		{
			id: "sess-strict-replan",
			state: &mcp.SessionState{
				Policy:  policy.SessionContext{SessionID: "sess-strict-replan", PrimaryProjectID: &pid, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage, ReplanRequired: true},
				Profile: stdProf,
				TurnSeq: 1,
			},
		},
	}

	parseMacroList := func(t *testing.T, res mcp.CallToolResult) ([]string, bool) {
		t.Helper()
		if res.IsError {
			t.Fatalf("ace_macro list failed: %s", res.Content[0].Text)
		}
		var out struct {
			Macros []struct {
				Name     string `json:"name"`
				ReadOnly bool   `json:"read_only"`
			} `json:"macros"`
		}
		if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
			t.Fatalf("decode ace_macro list: %v", err)
		}
		names := make([]string, len(out.Macros))
		allRO := true
		for i, m := range out.Macros {
			names[i] = m.Name
			if !m.ReadOnly {
				allRO = false
			}
		}
		return names, allRO
	}

	wantStrictList := []string{"ro_echo", "ro_inspect", "ro_mislabeled_py"}
	for _, sc := range strictCases {
		tok, err := mcp.GenerateIPCToken()
		if err != nil {
			t.Fatalf("GenerateIPCToken(%s): %v", sc.id, err)
		}
		if err := srv.RegisterSession(sc.id, tok, sc.state); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sc.id, err)
		}
		execStub.resetCalls()

		listNames, allRO := parseMacroList(t, callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{"action": "list"}))
		if !slices.Equal(listNames, wantStrictList) || !allRO {
			t.Fatalf("%s ace_macro list = %v (allRO=%v), want %v (allRO=true)", sc.id, listNames, allRO, wantStrictList)
		}

		okRes := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{
			"action": "run",
			"name":   "ro_inspect",
			"args":   map[string]string{"file": "sample.txt"},
		})
		if okRes.IsError || okRes.Content[0].Text != "hello-strict-macro\n" {
			t.Fatalf("%s ro_inspect got isErr=%v text=%q", sc.id, okRes.IsError, okRes.Content[0].Text)
		}

		for _, forbidden := range []string{"mut_shell", "mut_exec", "gate:lint", "gate:build"} {
			rej := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{"action": "run", "name": forbidden})
			wantMsg := fmt.Sprintf("ace_macro: mutating macro %q is forbidden in read-only/swarm mode", forbidden)
			if !rej.IsError || rej.Content[0].Text != wantMsg {
				t.Fatalf("%s run %s got isErr=%v text=%q, want isErr=true text=%q", sc.id, forbidden, rej.IsError, rej.Content[0].Text, wantMsg)
			}
		}
		if rejPy := callMCPTool(t, srv, sc.id, "ace_macro", map[string]any{"action": "run", "name": "ro_mislabeled_py"}); !rejPy.IsError {
			t.Fatalf("%s unexpectedly allowed mislabeled read-only python macro: %s", sc.id, rejPy.Content[0].Text)
		}
		if execStub.calls.Load() != 0 {
			t.Fatalf("%s execStub.calls = %d after strict rejections, want 0", sc.id, execStub.calls.Load())
		}
	}

	for _, id := range []string{"m-strict-mut-shell", "m-strict-mut-exec"} {
		m, err := store.GetToolMacroByID(ctx, id)
		if err != nil {
			t.Fatalf("GetToolMacroByID(%s): %v", id, err)
		}
		if m.RunCount != 0 || m.SuccessCount != 0 || m.FailCount != 0 {
			t.Fatalf("strict rejections mutated stats for %s: %+v", id, m)
		}
	}

	// Control check: unrestricted act session lists all macros including gates and mutating macros, and executes them.
	execStub.resetCalls()
	actListNames, _ := parseMacroList(t, callMCPTool(t, srv, actSID, "ace_macro", map[string]any{"action": "list"}))
	wantActList := []string{"gate:build", "gate:lint", "mut_exec", "mut_shell", "ro_echo", "ro_inspect", "ro_mislabeled_py"}
	if !slices.Equal(actListNames, wantActList) {
		t.Fatalf("act session ace_macro list = %v, want %v", actListNames, wantActList)
	}
	if r := callMCPTool(t, srv, actSID, "ace_macro", map[string]any{"action": "run", "name": "mut_shell"}); r.IsError || r.Content[0].Text != "mut-shell-executed\n" {
		t.Fatalf("act mut_shell got isErr=%v text=%q", r.IsError, r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, actSID, "ace_macro", map[string]any{"action": "run", "name": "mut_exec"}); r.IsError || execStub.calls.Load() != 1 {
		t.Fatalf("act mut_exec got isErr=%v calls=%d text=%q", r.IsError, execStub.calls.Load(), r.Content[0].Text)
	}
}

func TestMCPSwarmMaxToolStepsAndPostCap(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))

	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "note.txt"), []byte("swarm worker note\n"), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	proj := "swarm-budget-proj"
	reg := func(sid string, mutate func(*mcp.SessionState)) *mcp.SessionState {
		t.Helper()
		st := &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:              sid,
				PrimaryProjectID:       &proj,
				WorktreePath:           wt,
				Mode:                   "act",
				EditStrategyMode:       edit.ModeReadOnly,
				BlockShellFileMutation: true,
			},
			Profile:            prof,
			TurnSeq:            1,
			IsSwarmWorker:      true,
			SwarmIsolationMode: "shared_board",
		}
		if mutate != nil {
			mutate(st)
		}
		if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
			t.Fatalf("RegisterSession(%s): %v", sid, err)
		}
		return st
	}

	budgetSID := "sw-budget"
	budget := reg(budgetSID, func(st *mcp.SessionState) {
		st.EnforceMaxToolSteps = true
		st.MaxToolSteps = 5
	})
	readArgs := map[string]any{"path": "note.txt"}
	postArgs := map[string]any{"entry_kind": "note", "title": "progress"}

	// 1a. Steps 1..3 succeed without a warning; step 4 (80% threshold) succeeds with the wrap-up
	// warning; step 5 succeeds silently; step 6 is denied fail-closed.
	for i := 1; i <= 3; i++ {
		res := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
		if res.IsError || res.Content[0].Text != "swarm worker note\n" {
			t.Fatalf("step %d ace_read: isErr=%v text=%q", i, res.IsError, res.Content[0].Text)
		}
	}

	// 1b. ace_swarm_board is exempt from MaxToolSteps and must not consume budget mid-turn.
	if res := callMCPTool(t, srv, budgetSID, "ace_swarm_board", map[string]any{}); res.IsError {
		t.Fatalf("mid-turn ace_swarm_board failed: %+v", res)
	}
	if budget.ToolStepsUsed != 3 {
		t.Fatalf("mid-turn ace_swarm_board consumed step budget: ToolStepsUsed=%d, want 3", budget.ToolStepsUsed)
	}

	wantWarn := "[tool-step budget: 4/5 used; 1 read step remaining before wrap-up]"
	step4 := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
	if step4.IsError || !strings.HasPrefix(step4.Content[0].Text, "swarm worker note\n") || !strings.Contains(step4.Content[0].Text, wantWarn) {
		t.Fatalf("step 4 ace_read: isErr=%v text=%q, want success carrying %q", step4.IsError, step4.Content[0].Text, wantWarn)
	}
	step5 := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
	if step5.IsError || step5.Content[0].Text != "swarm worker note\n" {
		t.Fatalf("step 5 ace_read: isErr=%v text=%q, want clean success at the cap", step5.IsError, step5.Content[0].Text)
	}
	step6 := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
	if !step6.IsError || !strings.Contains(step6.Content[0].Text, "tool step budget exhausted (5/5 steps used this turn)") ||
		!strings.Contains(step6.Content[0].Text, "concise final summary immediately") {
		t.Fatalf("step 6 ace_read: isErr=%v text=%q, want fail-closed wrap-up denial", step6.IsError, step6.Content[0].Text)
	}
	if budget.ToolStepsUsed != 5 {
		t.Fatalf("denied step changed ToolStepsUsed=%d, want 5", budget.ToolStepsUsed)
	}

	// 1c. ace_swarm_board still succeeds after the step cap without touching ToolStepsUsed.
	if res := callMCPTool(t, srv, budgetSID, "ace_swarm_board", map[string]any{}); res.IsError {
		t.Fatalf("post-cap ace_swarm_board failed: %+v", res)
	}
	if budget.ToolStepsUsed != 5 {
		t.Fatalf("post-cap ace_swarm_board changed ToolStepsUsed=%d, want 5", budget.ToolStepsUsed)
	}

	// 1d. ace_swarm_post stays available after the step cap up to 32 posts per turn.
	for i := 1; i <= 32; i++ {
		if res := callMCPTool(t, srv, budgetSID, "ace_swarm_post", postArgs); res.IsError {
			t.Fatalf("post %d ace_swarm_post failed: %+v", i, res)
		}
	}
	if budget.ToolStepsUsed != 5 || budget.SwarmPostCount != 32 {
		t.Fatalf("posts mutated counters: ToolStepsUsed=%d SwarmPostCount=%d, want 5/32", budget.ToolStepsUsed, budget.SwarmPostCount)
	}
	post33 := callMCPTool(t, srv, budgetSID, "ace_swarm_post", postArgs)
	if !post33.IsError || !strings.Contains(post33.Content[0].Text, "runaway post cap reached (32 posts this turn)") ||
		!strings.Contains(post33.Content[0].Text, "concise final summary immediately") {
		t.Fatalf("33rd ace_swarm_post: isErr=%v text=%q, want fail-closed runaway cap denial", post33.IsError, post33.Content[0].Text)
	}

	// 2. AdvanceTurn resets per-turn step and post counters, and SetSessionToolStepLimit tightens the cap.
	if !srv.AdvanceTurn(budgetSID, 2) {
		t.Fatal("AdvanceTurn(sw-budget, 2) returned false")
	}
	if budget.TurnSeq != 2 || budget.ToolStepsUsed != 0 || budget.SwarmPostCount != 0 {
		t.Fatalf("AdvanceTurn did not reset per-turn state: TurnSeq=%d ToolStepsUsed=%d SwarmPostCount=%d, want 2/0/0",
			budget.TurnSeq, budget.ToolStepsUsed, budget.SwarmPostCount)
	}
	if res := callMCPTool(t, srv, budgetSID, "ace_swarm_post", postArgs); res.IsError || budget.SwarmPostCount != 1 {
		t.Fatalf("turn 2 ace_swarm_post after cap reset: isErr=%v SwarmPostCount=%d res=%+v", res.IsError, budget.SwarmPostCount, res)
	}
	if !srv.SetSessionToolStepLimit(budgetSID, 2) {
		t.Fatal("SetSessionToolStepLimit(sw-budget, 2) returned false")
	}
	for i := 1; i <= 2; i++ {
		res := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
		if res.IsError || !strings.HasPrefix(res.Content[0].Text, "swarm worker note\n") {
			t.Fatalf("turn 2 step %d ace_read: isErr=%v text=%q, want success under the 2-step limit", i, res.IsError, res.Content[0].Text)
		}
	}
	turn2Step3 := callMCPTool(t, srv, budgetSID, "ace_read", readArgs)
	if !turn2Step3.IsError || !strings.Contains(turn2Step3.Content[0].Text, "tool step budget exhausted (2/2 steps used this turn)") {
		t.Fatalf("turn 2 step 3 ace_read: isErr=%v text=%q, want fail-closed 2-step denial", turn2Step3.IsError, turn2Step3.Content[0].Text)
	}

	// 3. Sessions without EnforceMaxToolSteps (e.g. openai_http workers) never hit an MCP step limit.
	uncappedSID := "sw-openai-uncapped"
	uncapped := reg(uncappedSID, func(st *mcp.SessionState) {
		st.EnforceMaxToolSteps = false
		st.MaxToolSteps = 5
	})
	for i := 1; i <= 8; i++ {
		res := callMCPTool(t, srv, uncappedSID, "ace_read", readArgs)
		if res.IsError || res.Content[0].Text != "swarm worker note\n" {
			t.Fatalf("uncapped step %d ace_read: isErr=%v text=%q, want unlimited success", i, res.IsError, res.Content[0].Text)
		}
	}
	if uncapped.ToolStepsUsed != 0 {
		t.Fatalf("uncapped session counted tool steps: ToolStepsUsed=%d, want 0", uncapped.ToolStepsUsed)
	}
}

// TestMCPRequestHandoffEnqueuesOutbox verifies that a committed HandoffCard is forwarded to the
// injected outbox enqueuer with the session, card ID, primary project ID, and validated card,
// and that a failing enqueuer never fails the tool call.
func TestMCPRequestHandoffEnqueuesOutbox(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	type enqueued struct {
		sessionID string
		cardID    string
		projectID string
		card      mcp.HandoffCardPayload
	}
	var calls []enqueued
	var failNext bool
	enqueuer := func(_ context.Context, sessionID, cardID, projectID string, card mcp.HandoffCardPayload) error {
		calls = append(calls, enqueued{sessionID: sessionID, cardID: cardID, projectID: projectID, card: card})
		if failNext {
			return errors.New("outbox unavailable")
		}
		return nil
	}
	srv, store, _, sid, _, _ := setupMCPFixture(t, stdProf, false, &stubExec{}, mcp.WithHandoffOutboxEnqueuer(enqueuer))

	replies := []mcp.QuickReply{
		{ID: "ok", Label: "Proceed", ReplyText: "go", Intent: "confirm", ActionMode: "send"},
		{ID: "no", Label: "Defer", ReplyText: "later", Intent: "defer", ActionMode: "send"},
	}
	args := map[string]any{
		"title":         "Apply host rebuild",
		"reason":        "verified commit needs host apply",
		"commands":      []map[string]any{{"cmd": "ssh -t host 'apply'", "copyable": true}},
		"quick_replies": replies,
	}
	res := callMCPTool(t, srv, sid, "ace_request_handoff", args)
	if res.IsError {
		t.Fatalf("ace_request_handoff failed: %s", res.Content[0].Text)
	}
	var resp struct {
		CardID string `json:"card_id"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &resp); err != nil {
		t.Fatalf("unmarshal handoff resp: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("outbox enqueuer calls=%d, want 1", len(calls))
	}
	got := calls[0]
	if got.sessionID != sid || got.cardID != resp.CardID || got.projectID != "proj-1" {
		t.Fatalf("enqueuer args = %+v, want session=%s card=%s project=proj-1", got, sid, resp.CardID)
	}
	if got.card.CardID != resp.CardID || got.card.Title != "Apply host rebuild" || len(got.card.Commands) != 1 || len(got.card.QuickReplies) != 2 {
		t.Fatalf("enqueuer card payload = %+v, want committed card parity", got.card)
	}
	if got.card.Commands[0].RiskBadge != "standard" {
		t.Fatalf("enqueuer card command risk_badge=%q, want standard", got.card.Commands[0].RiskBadge)
	}

	// A failing enqueuer must not fail the tool call, yet the card row is still committed.
	failNext = true
	res2 := callMCPTool(t, srv, sid, "ace_request_handoff", args)
	if res2.IsError {
		t.Fatalf("ace_request_handoff failed despite outbox error: %s", res2.Content[0].Text)
	}
	if len(calls) != 2 {
		t.Fatalf("outbox enqueuer calls=%d after second handoff, want 2", len(calls))
	}
	var pending int
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM handoff_cards WHERE session_id = ? AND status = 'pending';`, sid,
	).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending handoff_cards=%d err=%v, want 1 (prior card expired)", pending, err)
	}

	// Without an injected enqueuer the tool still commits the card (nil callback is a no-op).
	srvNoOutbox, storeNoOutbox, _, sidNoOutbox, _, _ := setupMCPFixture(t, stdProf, false, &stubExec{})
	if r := callMCPTool(t, srvNoOutbox, sidNoOutbox, "ace_request_handoff", args); r.IsError {
		t.Fatalf("ace_request_handoff without outbox failed: %s", r.Content[0].Text)
	}
	var noOutboxCards int
	if err := storeNoOutbox.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM handoff_cards WHERE session_id = ? AND status = 'pending';`, sidNoOutbox,
	).Scan(&noOutboxCards); err != nil || noOutboxCards != 1 {
		t.Fatalf("pending handoff_cards without outbox=%d err=%v, want 1", noOutboxCards, err)
	}
}

func TestMCPEditActionCreateAndDelete(t *testing.T) {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeFuzzy4Stage
	prof.EditStrategy.MaxSingleEditLines = 2
	srv, _, _, sid, _, wt := setupMCPFixture(t, prof, false, &stubExec{})

	// 1. action=create writes a new file (content is not subject to max_single_edit_lines).
	body := "1\n2\n3\n4\n5\n"
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "deep/dir/created.txt", "action": "create", "content": body}); r.IsError {
		t.Fatalf("create ace_edit failed: %s", r.Content[0].Text)
	}
	created := filepath.Join(wt, "deep", "dir", "created.txt")
	if got, err := os.ReadFile(created); err != nil || string(got) != body {
		t.Fatalf("created file content=(%q, %v), want %q", got, err, body)
	}

	// 2. create over an existing file fails and preserves the original bytes.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "deep/dir/created.txt", "action": "create", "content": "clobber\n"}); !r.IsError {
		t.Fatal("expected create over existing file to fail")
	}
	if got, err := os.ReadFile(created); err != nil || string(got) != body {
		t.Fatalf("existing file clobbered: (%q, %v)", got, err)
	}

	// 3. create falls back to new_text when content is absent.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "fallback.txt", "action": "create", "new_text": "via-new-text\n"}); r.IsError {
		t.Fatalf("create fallback ace_edit failed: %s", r.Content[0].Text)
	}
	if got, err := os.ReadFile(filepath.Join(wt, "fallback.txt")); err != nil || string(got) != "via-new-text\n" {
		t.Fatalf("new_text fallback content=(%q, %v)", got, err)
	}

	// 4. Unknown action values are rejected before any filesystem mutation.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "never.txt", "action": "rename"}); !r.IsError {
		t.Fatal("expected invalid action to fail")
	}
	if _, err := os.Lstat(filepath.Join(wt, "never.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid action still created a file: %v", err)
	}

	// 5. action=delete removes a regular file.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "fallback.txt", "action": "delete"}); r.IsError {
		t.Fatalf("delete ace_edit failed: %s", r.Content[0].Text)
	}
	if _, err := os.Lstat(filepath.Join(wt, "fallback.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file still present: %v", err)
	}

	// 6. delete on a missing path and on a directory both fail closed.
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "fallback.txt", "action": "delete"}); !r.IsError {
		t.Fatal("expected delete of missing file to fail")
	}
	adir := filepath.Join(wt, "adir")
	if err := os.MkdirAll(adir, 0o755); err != nil {
		t.Fatalf("mkdir adir: %v", err)
	}
	if r := callMCPTool(t, srv, sid, "ace_edit", map[string]string{"path": "adir", "action": "delete"}); !r.IsError {
		t.Fatal("expected delete of directory to fail")
	}
	if info, err := os.Lstat(adir); err != nil || !info.IsDir() {
		t.Fatalf("directory removed by delete action: (%v, %v)", info, err)
	}

	// 7. create/delete go through the require_plan_above_files gate.
	var gated config.ModelBehaviorProfile
	gated.ToolPreset.Preset = "standard"
	gated.EditStrategy.Mode = edit.ModeFuzzy4Stage
	gated.WorkflowPolicy.RequirePlanAboveFiles = 1
	gSrv, _, _, gSID, _, gWT := setupMCPFixture(t, gated, false, &stubExec{})
	if r := callMCPTool(t, gSrv, gSID, "ace_edit", map[string]string{"path": "gated.txt", "action": "create", "content": "x\n"}); !r.IsError {
		t.Fatal("expected create blocked by require_plan_above_files=1")
	}
	if _, err := os.Lstat(filepath.Join(gWT, "gated.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gated create still wrote file: %v", err)
	}
	if !gSrv.RecordPlan(gSID) {
		t.Fatal("RecordPlan failed")
	}
	if r := callMCPTool(t, gSrv, gSID, "ace_edit", map[string]string{"path": "gated.txt", "action": "create", "content": "x\n"}); r.IsError {
		t.Fatalf("create after RecordPlan failed: %s", r.Content[0].Text)
	}
}

// TestMCPTurnSoftDeadlineWrapUpAndWarning verifies per-turn soft deadline wrap-up and
// warnings on the MCP tool step budget path with a deterministic fake clock (no sleeps).
func TestMCPTurnSoftDeadlineWrapUpAndWarning(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	clk := config.NewFakeClock(time.Unix(1700050000, 0).UTC())
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc), mcp.WithClock(clk))

	prof := config.ModelBehaviorProfile{
		ToolPreset:   config.ToolPresetConfig{Preset: "standard"},
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeReadOnly},
	}
	wt := t.TempDir()
	const noteBody = "deadline note\n"
	if err := os.WriteFile(filepath.Join(wt, "note.txt"), []byte(noteBody), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	proj := "turn-deadline-proj"
	const sid = "td-main"
	st := &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              sid,
			PrimaryProjectID:       &proj,
			WorktreePath:           wt,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeReadOnly,
			BlockShellFileMutation: true,
		},
		Profile:             prof,
		TurnSeq:             1,
		IsSwarmWorker:       true,
		SwarmIsolationMode:  "shared_board",
		EnforceMaxToolSteps: true,
		MaxToolSteps:        5,
	}
	if err := srv.RegisterSession(sid, "tok-"+sid, st); err != nil {
		t.Fatalf("RegisterSession(%s): %v", sid, err)
	}

	readArgs := map[string]any{"path": "note.txt"}
	postArgs := map[string]any{"entry_kind": "note", "title": "progress"}
	const warnPrefix = "[time budget: "
	const warnSuffix = " remaining before deadline; finish reads soon and post verified findings via ace_swarm_post]"

	// S1. SetSessionTurnDeadline rejects unknown sessions and accepts registered ones.
	if srv.SetSessionTurnDeadline("td-unknown", clk.Now().Add(time.Minute), time.Second, time.Second) {
		t.Fatal("SetSessionTurnDeadline(td-unknown) = true, want false for unknown session")
	}
	t0 := clk.Now()
	if !srv.SetSessionTurnDeadline(sid, t0.Add(10*time.Minute), 2*time.Minute, 30*time.Second) {
		t.Fatal("SetSessionTurnDeadline(td-main) = false, want true for registered session")
	}

	// S2. Before warnMargin: ace_read succeeds with no time budget warning and counts a step.
	s2 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	if s2.IsError || s2.Content[0].Text != noteBody {
		t.Fatalf("S2 ace_read: isErr=%v text=%q, want clean %q", s2.IsError, s2.Content[0].Text, noteBody)
	}
	if strings.Contains(s2.Content[0].Text, warnPrefix) {
		t.Fatalf("S2 ace_read: unexpected time budget warning in %q", s2.Content[0].Text)
	}
	if st.ToolStepsUsed != 1 {
		t.Fatalf("S2 ToolStepsUsed=%d, want 1", st.ToolStepsUsed)
	}

	// S3. Within warnMargin (rem=120s > wrapUpMargin=30s): succeeds and carries the warning.
	clk.Advance(8 * time.Minute)
	s3 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantWarn120 := warnPrefix + "120s" + warnSuffix
	if s3.IsError || s3.Content[0].Text != noteBody+"\n"+wantWarn120 {
		t.Fatalf("S3 ace_read: isErr=%v text=%q, want %q", s3.IsError, s3.Content[0].Text, noteBody+"\n"+wantWarn120)
	}
	if st.ToolStepsUsed != 2 {
		t.Fatalf("S3 ToolStepsUsed=%d, want 2", st.ToolStepsUsed)
	}

	// S4. Fractional remaining time is rounded up: rem=30.5s -> 31s warning, still > wrapUpMargin.
	clk.Advance(89*time.Second + 500*time.Millisecond)
	s4 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantWarn31 := warnPrefix + "31s" + warnSuffix
	if s4.IsError || s4.Content[0].Text != noteBody+"\n"+wantWarn31 {
		t.Fatalf("S4 ace_read: isErr=%v text=%q, want %q", s4.IsError, s4.Content[0].Text, noteBody+"\n"+wantWarn31)
	}
	if st.ToolStepsUsed != 3 {
		t.Fatalf("S4 ToolStepsUsed=%d, want 3", st.ToolStepsUsed)
	}

	// S5. At wrapUpMargin (rem=30s == wrapUpMargin): ace_read is denied without consuming a step.
	clk.Advance(500 * time.Millisecond)
	s5 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantDeny30 := "time budget wrap-up (30s remaining before deadline): stop reading files now, post any remaining findings via ace_swarm_post, and output your concise final summary immediately"
	if !s5.IsError || s5.Content[0].Text != wantDeny30 {
		t.Fatalf("S5 ace_read: isErr=%v text=%q, want %q", s5.IsError, s5.Content[0].Text, wantDeny30)
	}
	if st.ToolStepsUsed != 3 {
		t.Fatalf("S5 denied call changed ToolStepsUsed=%d, want 3", st.ToolStepsUsed)
	}

	// S6. ace_swarm_post and ace_swarm_board stay exempt during wrap-up; the post cap still applies.
	if res := callMCPTool(t, srv, sid, "ace_swarm_board", map[string]any{}); res.IsError {
		t.Fatalf("S6 ace_swarm_board during wrap-up failed: %+v", res)
	}
	for i := 1; i <= 32; i++ {
		if res := callMCPTool(t, srv, sid, "ace_swarm_post", postArgs); res.IsError {
			t.Fatalf("S6 post %d ace_swarm_post during wrap-up failed: %+v", i, res)
		}
	}
	if st.ToolStepsUsed != 3 || st.SwarmPostCount != 32 {
		t.Fatalf("S6 counters: ToolStepsUsed=%d SwarmPostCount=%d, want 3/32", st.ToolStepsUsed, st.SwarmPostCount)
	}
	s6post33 := callMCPTool(t, srv, sid, "ace_swarm_post", postArgs)
	if !s6post33.IsError || !strings.Contains(s6post33.Content[0].Text, "runaway post cap reached (32 posts this turn)") {
		t.Fatalf("S6 33rd ace_swarm_post: isErr=%v text=%q, want runaway post cap denial", s6post33.IsError, s6post33.Content[0].Text)
	}

	// S7. Past the deadline the remaining seconds clamp to 0 and reads stay denied.
	clk.Advance(10 * time.Minute)
	s7 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantDeny0 := "time budget wrap-up (0s remaining before deadline): stop reading files now, post any remaining findings via ace_swarm_post, and output your concise final summary immediately"
	if !s7.IsError || s7.Content[0].Text != wantDeny0 {
		t.Fatalf("S7 ace_read: isErr=%v text=%q, want %q", s7.IsError, s7.Content[0].Text, wantDeny0)
	}
	if st.ToolStepsUsed != 3 {
		t.Fatalf("S7 denied call changed ToolStepsUsed=%d, want 3", st.ToolStepsUsed)
	}

	// S8. Time-budget wrap-up applies even when MaxToolSteps <= 0, while step counting stays off.
	if !srv.SetSessionToolStepLimit(sid, 0) {
		t.Fatal("SetSessionToolStepLimit(td-main, 0) = false, want true")
	}
	if !srv.SetSessionTurnDeadline(sid, clk.Now().Add(10*time.Minute), 2*time.Minute, 30*time.Second) {
		t.Fatal("SetSessionTurnDeadline(td-main, far) = false, want true")
	}
	s8ok := callMCPTool(t, srv, sid, "ace_read", readArgs)
	if s8ok.IsError || s8ok.Content[0].Text != noteBody {
		t.Fatalf("S8 far-deadline ace_read: isErr=%v text=%q, want clean %q", s8ok.IsError, s8ok.Content[0].Text, noteBody)
	}
	if st.ToolStepsUsed != 3 {
		t.Fatalf("S8 uncapped session counted a step: ToolStepsUsed=%d, want 3", st.ToolStepsUsed)
	}
	if !srv.SetSessionTurnDeadline(sid, clk.Now().Add(10*time.Second), 2*time.Minute, 30*time.Second) {
		t.Fatal("SetSessionTurnDeadline(td-main, near) = false, want true")
	}
	s8deny := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantDeny10 := "time budget wrap-up (10s remaining before deadline): stop reading files now, post any remaining findings via ace_swarm_post, and output your concise final summary immediately"
	if !s8deny.IsError || s8deny.Content[0].Text != wantDeny10 {
		t.Fatalf("S8 near-deadline ace_read: isErr=%v text=%q, want %q", s8deny.IsError, s8deny.Content[0].Text, wantDeny10)
	}
	if st.ToolStepsUsed != 3 {
		t.Fatalf("S8 denied uncapped call changed ToolStepsUsed=%d, want 3", st.ToolStepsUsed)
	}

	// S9. AdvanceTurn clears the deadline and margins so the next turn is unrestricted again.
	if !srv.AdvanceTurn(sid, 2) {
		t.Fatal("AdvanceTurn(td-main, 2) = false, want true")
	}
	if !st.TurnDeadline.IsZero() || st.TurnWarnMargin != 0 || st.TurnWrapUpMargin != 0 {
		t.Fatalf("AdvanceTurn left deadline state: deadline=%v warn=%v wrapUp=%v, want zero/0/0",
			st.TurnDeadline, st.TurnWarnMargin, st.TurnWrapUpMargin)
	}
	if !srv.SetSessionToolStepLimit(sid, 5) {
		t.Fatal("SetSessionToolStepLimit(td-main, 5) = false, want true")
	}
	s9 := callMCPTool(t, srv, sid, "ace_read", readArgs)
	if s9.IsError || s9.Content[0].Text != noteBody {
		t.Fatalf("S9 turn-2 ace_read: isErr=%v text=%q, want clean %q", s9.IsError, s9.Content[0].Text, noteBody)
	}
	if st.ToolStepsUsed != 1 {
		t.Fatalf("S9 ToolStepsUsed=%d, want 1", st.ToolStepsUsed)
	}

	// S9 (cont.). Step-budget and time-budget warnings coexist cleanly on the same call.
	if !srv.AdvanceTurn(sid, 3) {
		t.Fatal("AdvanceTurn(td-main, 3) = false, want true")
	}
	if !srv.SetSessionTurnDeadline(sid, clk.Now().Add(90*time.Second), 2*time.Minute, 30*time.Second) {
		t.Fatal("SetSessionTurnDeadline(td-main, 90s) = false, want true")
	}
	for i := 1; i <= 3; i++ {
		res := callMCPTool(t, srv, sid, "ace_read", readArgs)
		if res.IsError || !strings.Contains(res.Content[0].Text, warnPrefix+"90s"+warnSuffix) {
			t.Fatalf("S9 step %d ace_read: isErr=%v text=%q, want time warning", i, res.IsError, res.Content[0].Text)
		}
		if strings.Contains(res.Content[0].Text, "[tool-step budget:") {
			t.Fatalf("S9 step %d ace_read: unexpected step warning in %q", i, res.Content[0].Text)
		}
	}
	s9both := callMCPTool(t, srv, sid, "ace_read", readArgs)
	wantStepWarn := "[tool-step budget: 4/5 used; 1 read step remaining before wrap-up]"
	wantTimeWarn := warnPrefix + "90s" + warnSuffix
	wantBoth := noteBody + "\n" + wantStepWarn + "\n" + wantTimeWarn
	if s9both.IsError || s9both.Content[0].Text != wantBoth {
		t.Fatalf("S9 combined-warning ace_read: isErr=%v text=%q, want %q", s9both.IsError, s9both.Content[0].Text, wantBoth)
	}
	if st.ToolStepsUsed != 4 {
		t.Fatalf("S9 combined-warning ToolStepsUsed=%d, want 4", st.ToolStepsUsed)
	}
}

type stubParentContextProvider struct {
	mu      sync.Mutex
	calls   atomic.Int64
	lastReq mcp.ParentContextRequest
	resp    any
	err     error
}

func (p *stubParentContextProvider) InspectParentContext(_ context.Context, req mcp.ParentContextRequest) (any, error) {
	p.calls.Add(1)
	p.mu.Lock()
	p.lastReq = req
	resp := p.resp
	err := p.err
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return map[string]any{
		"parent_session_id": req.ParentSessionID,
		"section":           req.Section,
		"after_seq":         req.AfterSeq,
		"limit":             req.Limit,
	}, nil
}

type sideScopedFlowController struct {
	stubFlowController
	mu                sync.Mutex
	lastListOriginSID string
	lastActiveSID     string
	runsByID          map[string]mcp.FlowRunInfo
	activeBySession   map[string]string
}

func (f *sideScopedFlowController) ListRuns(_ context.Context, activeOnly bool, originSessionID string) ([]mcp.FlowRunSummary, error) {
	f.mu.Lock()
	f.lastListOriginSID = originSessionID
	f.mu.Unlock()
	var orig *string
	if originSessionID != "" {
		v := originSessionID
		orig = &v
	}
	return []mcp.FlowRunSummary{{
		ID:              "flow-parent-1",
		OriginSessionID: orig,
		Title:           "Parent Flow",
		CurrentWave:     1,
		TotalWaves:      1,
		Status:          "running",
	}}, nil
}

func (f *sideScopedFlowController) GetRun(_ context.Context, runID string) (mcp.FlowRunInfo, error) {
	f.mu.Lock()
	info, ok := f.runsByID[runID]
	f.mu.Unlock()
	if !ok {
		return mcp.FlowRunInfo{}, fmt.Errorf("flow run %q not found", runID)
	}
	return info, nil
}

func (f *sideScopedFlowController) ActiveRunForSession(_ context.Context, sessionID string) (string, error) {
	f.mu.Lock()
	f.lastActiveSID = sessionID
	runID := f.activeBySession[sessionID]
	f.mu.Unlock()
	return runID, nil
}

func listSessionToolNames(t *testing.T, srv *mcp.Server, sid string) []string {
	t.Helper()
	resp := srv.HandleRPC(context.Background(), sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if resp.Error != nil {
		t.Fatalf("tools/list RPC error for %s: %+v", sid, resp.Error)
	}
	resMap, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("tools/list unexpected result type %T", resp.Result)
	}
	defs, ok := resMap["tools"].([]mcp.ToolDefinition)
	if !ok {
		t.Fatalf("tools/list unexpected tools type %T", resMap["tools"])
	}
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

func TestMCPSideSessionScopingAndParentContext(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	execStub := &stubExec{}
	flowCtrl := &sideScopedFlowController{
		runsByID:        map[string]mcp.FlowRunInfo{},
		activeBySession: map[string]string{},
	}
	swarmCtrl := &stubSwarmController{}
	adminCtrl := &stubWorkspaceAdminController{}
	parentProv := &stubParentContextProvider{}

	srv, store, _, normalSID, _, wt := setupMCPFixture(
		t, stdProf, false, execStub,
		mcp.WithFlowController(flowCtrl),
		mcp.WithSwarmController(swarmCtrl),
		mcp.WithWorkspaceAdminController(adminCtrl),
		mcp.WithParentContextProvider(parentProv),
	)
	if err := srv.SetParentContextProvider(parentProv); err != nil {
		t.Fatalf("idempotent SetParentContextProvider failed: %v", err)
	}

	notePath := filepath.Join(wt, "note.txt")
	if err := os.WriteFile(notePath, []byte("side session note\n"), 0o600); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}

	const sideSID = "01JSIDESESSION000000000001"
	var permissiveProf config.ModelBehaviorProfile
	permissiveProf.ToolPreset.Preset = "minimal"
	permissiveProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	permissiveProf.EditStrategy.BlockShellFileMutation = false
	projID := "proj-1"
	if err := srv.RegisterSession(sideSID, "tok-side-1", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              sideSID,
			PrimaryProjectID:       &projID,
			WorktreePath:           wt,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeFuzzy4Stage,
			BlockShellFileMutation: false,
		},
		Profile:         permissiveProf,
		TurnSeq:         1,
		Interactive:     true,
		IsSideSession:   true,
		ParentSessionID: normalSID,
	}); err != nil {
		t.Fatalf("RegisterSession(side): %v", err)
	}

	// 1. tools/list for side session exposes ONLY the strict 8-tool read-only allowlist.
	wantSideTools := []string{
		"ace_flow_get",
		"ace_flow_list",
		"ace_parent_context",
		"ace_read",
		"ace_search",
		"ace_shell",
		"ace_swarm_get",
		"ace_swarm_list",
	}
	if got := listSessionToolNames(t, srv, sideSID); !slices.Equal(got, wantSideTools) {
		t.Fatalf("side session tools/list = %v, want %v", got, wantSideTools)
	}

	// 2. Normal session tools/list and non-context ListTools exclude ace_parent_context.
	if slices.Contains(listSessionToolNames(t, srv, normalSID), "ace_parent_context") {
		t.Fatal("normal session tools/list unexpectedly exposed ace_parent_context")
	}
	for _, d := range srv.ListTools(stdProf) {
		if d.Name == "ace_parent_context" {
			t.Fatal("Server.ListTools unexpectedly exposed ace_parent_context")
		}
	}

	// 3. Calling blocked tools from side session fails closed with 0 side effects.
	blockedCalls := []struct {
		name string
		args map[string]any
	}{
		{"ace_edit", map[string]any{"path": "note.txt", "old_text": "side", "new_text": "mutated"}},
		{"ace_exec", map[string]any{"cmd": "echo hi"}},
		{"ace_macro", map[string]any{"action": "list"}},
		{"ace_flow_create", map[string]any{"title": "t", "nodes": []map[string]any{{"id": "n1", "title": "t", "prompt_spec": "p"}}}},
		{"ace_flow_add_nodes", map[string]any{"run_id": "r1", "nodes": []map[string]any{{"id": "n2", "title": "t", "prompt_spec": "p"}}}},
		{"ace_flow_node_action", map[string]any{"run_id": "r1", "node_id": "n1", "action": "cancel"}},
		{"ace_flow_cancel", map[string]any{"run_id": "r1"}},
		{"ace_flow_wait", map[string]any{"run_id": "r1"}},
		{"ace_swarm_start", map[string]any{"goal": "explore"}},
		{"ace_swarm_control", map[string]any{"run_id": "s1", "action": "cancel"}},
		{"ace_swarm_wait", map[string]any{"run_id": "s1"}},
		{"ace_swarm_post", map[string]any{"title": "finding"}},
		{"ace_swarm_board", map[string]any{}},
		{"ace_fact_append", map[string]any{"entry": "fact"}},
		{"ace_request_handoff", map[string]any{"title": "t", "reason": "r", "quick_replies": []mcp.QuickReply{
			{ID: "a", Label: "ok", ReplyText: "y", Intent: "confirm", ActionMode: "send"},
			{ID: "b", Label: "no", ReplyText: "n", Intent: "defer", ActionMode: "send"},
		}}},
		{"ace_settings_get", map[string]any{}},
		{"ace_settings_update", map[string]any{"theme": "tokyo-night"}},
		{"ace_project_list", map[string]any{}},
		{"ace_project_upsert", map[string]any{"id": "p2"}},
		{"ace_project_delete", map[string]any{"id": "proj-1"}},
		{"ace_project_config_get", map[string]any{"project_id": "proj-1"}},
		{"ace_project_config_set", map[string]any{"project_id": "proj-1", "raw_toml": ""}},
		{"ace_session_projects_set", map[string]any{"linked_project_ids": []string{}}},
	}
	for _, bc := range blockedCalls {
		res := callMCPTool(t, srv, sideSID, bc.name, bc.args)
		wantErr := fmt.Sprintf("tool %q is disabled for read-only side session", bc.name)
		if !res.IsError || res.Content[0].Text != wantErr {
			t.Fatalf("side session call %s got isErr=%v text=%q, want isErr=true text=%q", bc.name, res.IsError, res.Content[0].Text, wantErr)
		}
	}
	if execStub.calls.Load() != 0 {
		t.Fatalf("execStub.calls = %d, want 0", execStub.calls.Load())
	}
	if flowCtrl.createCalls.Load() != 0 || flowCtrl.addNodesCalls.Load() != 0 || flowCtrl.actionCalls.Load() != 0 || flowCtrl.cancelCalls.Load() != 0 {
		t.Fatalf("flow mutating calls non-zero after side rejections: create=%d add=%d action=%d cancel=%d",
			flowCtrl.createCalls.Load(), flowCtrl.addNodesCalls.Load(), flowCtrl.actionCalls.Load(), flowCtrl.cancelCalls.Load())
	}
	if swarmCtrl.totalCalls() != 0 {
		t.Fatalf("swarmCtrl.totalCalls = %d, want 0", swarmCtrl.totalCalls())
	}
	if adminCtrl.totalMutatingCalls() != 0 || adminCtrl.getSettingsCalls.Load() != 0 || adminCtrl.listProjectsCalls.Load() != 0 {
		t.Fatalf("adminCtrl calls non-zero after side rejections")
	}
	if got, err := os.ReadFile(notePath); err != nil || string(got) != "side session note\n" {
		t.Fatalf("note.txt mutated on denied side ace_edit: (%q, %v)", got, err)
	}
	var handoffCount int
	if err := store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM handoff_cards;`).Scan(&handoffCount); err != nil || handoffCount != 0 {
		t.Fatalf("handoff_cards=%d err=%v, want 0", handoffCount, err)
	}

	// 4. ace_parent_context denied from normal session; strictly scoped and validated from side session.
	normRes := callMCPTool(t, srv, normalSID, "ace_parent_context", map[string]any{})
	wantNormErr := `tool "ace_parent_context" is only available to side sessions`
	if !normRes.IsError || normRes.Content[0].Text != wantNormErr {
		t.Fatalf("normal session ace_parent_context got isErr=%v text=%q, want %q", normRes.IsError, normRes.Content[0].Text, wantNormErr)
	}
	if parentProv.calls.Load() != 0 {
		t.Fatalf("parentProv.calls = %d after normal session denial, want 0", parentProv.calls.Load())
	}
	if r := callMCPTool(t, srv, sideSID, "ace_parent_context", map[string]any{}); r.IsError {
		t.Fatalf("side ace_parent_context default failed: %s", r.Content[0].Text)
	}
	if parentProv.calls.Load() != 1 || parentProv.lastReq != (mcp.ParentContextRequest{
		ParentSessionID: normalSID, Section: "overview", AfterSeq: 0, Limit: 40,
	}) {
		t.Fatalf("unexpected default parent context req: calls=%d req=%+v", parentProv.calls.Load(), parentProv.lastReq)
	}
	if r := callMCPTool(t, srv, sideSID, "ace_parent_context", map[string]any{"section": "events", "after_seq": 12, "limit": 999}); r.IsError {
		t.Fatalf("side ace_parent_context events failed: %s", r.Content[0].Text)
	}
	if parentProv.lastReq != (mcp.ParentContextRequest{
		ParentSessionID: normalSID, Section: "events", AfterSeq: 12, Limit: 200,
	}) {
		t.Fatalf("unexpected clamped parent context req: %+v", parentProv.lastReq)
	}
	if r := callMCPTool(t, srv, sideSID, "ace_parent_context", map[string]any{"section": "checkpoints", "limit": 0}); r.IsError {
		t.Fatalf("side ace_parent_context limit=0 failed: %s", r.Content[0].Text)
	}
	if parentProv.lastReq.Limit != 1 || parentProv.lastReq.Section != "checkpoints" {
		t.Fatalf("expected limit clamped to 1 for checkpoints, got %+v", parentProv.lastReq)
	}
	beforeCalls := parentProv.calls.Load()
	for _, badArgs := range []map[string]any{
		{"section": "secrets"},
		{"session_id": "other-session"},
		{"parent_session_id": "other-session"},
		{"section": "events", "after_seq": -1},
	} {
		if r := callMCPTool(t, srv, sideSID, "ace_parent_context", badArgs); !r.IsError {
			t.Fatalf("ace_parent_context %v unexpectedly succeeded: %s", badArgs, r.Content[0].Text)
		}
	}
	if parentProv.calls.Load() != beforeCalls {
		t.Fatalf("parentProv.calls incremented on rejected args: got %d, want %d", parentProv.calls.Load(), beforeCalls)
	}

	// 5. ace_read and read-only ace_shell succeed; mutating ace_shell is denied by Policy Broker even after UpdateSessionPolicy.
	if r := callMCPTool(t, srv, sideSID, "ace_read", map[string]any{"path": "note.txt"}); r.IsError || r.Content[0].Text != "side session note\n" {
		t.Fatalf("side ace_read failed: isErr=%v text=%q", r.IsError, r.Content[0].Text)
	}
	srv.UpdateSessionPolicy(sideSID, func(pc *policy.SessionContext) {
		pc.Mode = "act"
		pc.EditStrategyMode = edit.ModeFuzzy4Stage
		pc.BlockShellFileMutation = false
	})
	if r := callMCPTool(t, srv, sideSID, "ace_shell", map[string]any{"cmd": "cat note.txt"}); r.IsError || r.Content[0].Text != "side session note\n" {
		t.Fatalf("side read-only ace_shell failed: isErr=%v text=%q", r.IsError, r.Content[0].Text)
	}
	for _, mutCmd := range []string{"rm note.txt", "touch pwn.txt", "echo bad > note.txt"} {
		if r := callMCPTool(t, srv, sideSID, "ace_shell", map[string]any{"cmd": mutCmd}); !r.IsError {
			t.Fatalf("side mutating ace_shell %q unexpectedly succeeded: %s", mutCmd, r.Content[0].Text)
		}
	}
	if got, err := os.ReadFile(notePath); err != nil || string(got) != "side session note\n" {
		t.Fatalf("note.txt mutated by side ace_shell: (%q, %v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(wt, "pwn.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pwn.txt created by side ace_shell: %v", err)
	}
}

type sideScopedSwarmController struct {
	stubSwarmController
	mu       sync.Mutex
	runsByID map[string]mcp.SwarmRunInfo
}

func (s *sideScopedSwarmController) GetRun(_ context.Context, runID string, includeEntries bool, sinceSeq int64, limit int) (mcp.SwarmRunInfo, error) {
	s.getCalls.Add(1)
	s.mu.Lock()
	s.lastGetRunID = runID
	s.lastGetIncludeEntries = includeEntries
	s.lastGetSinceSeq = sinceSeq
	s.lastGetLimit = limit
	info, ok := s.runsByID[runID]
	s.mu.Unlock()
	if !ok {
		return mcp.SwarmRunInfo{}, fmt.Errorf("swarm run %q not found", runID)
	}
	return info, nil
}

func TestMCPSideSessionFlowSwarmIDORAndAutoTitleInterval(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	parentSID := "01JTESTSESSION000000000001"
	otherSID := "01JOTHERSESSION00000000002"

	flowCtrl := &sideScopedFlowController{
		runsByID: map[string]mcp.FlowRunInfo{
			"flow-parent": {ID: "flow-parent", OriginSessionID: &parentSID, Title: "Parent Flow", Status: "running"},
			"flow-other":  {ID: "flow-other", OriginSessionID: &otherSID, Title: "Other Flow", Status: "running"},
			"flow-nil":    {ID: "flow-nil", OriginSessionID: nil, Title: "Orphan Flow", Status: "running"},
		},
		activeBySession: map[string]string{
			parentSID: "flow-parent",
		},
	}
	swarmCtrl := &sideScopedSwarmController{
		runsByID: map[string]mcp.SwarmRunInfo{
			"swarm-parent": {ID: "swarm-parent", OriginSessionID: &parentSID, Title: "Parent Swarm", Status: "completed"},
			"swarm-other":  {ID: "swarm-other", OriginSessionID: &otherSID, Title: "Other Swarm", Status: "completed"},
			"swarm-nil":    {ID: "swarm-nil", OriginSessionID: nil, Title: "Orphan Swarm", Status: "completed"},
		},
	}
	adminCtrl := &stubWorkspaceAdminController{}
	parentProv := &stubParentContextProvider{}

	srv, _, _, normalSID, _, wt := setupMCPFixture(
		t, stdProf, false, &stubExec{},
		mcp.WithFlowController(flowCtrl),
		mcp.WithSwarmController(swarmCtrl),
		mcp.WithWorkspaceAdminController(adminCtrl),
		mcp.WithParentContextProvider(parentProv),
	)
	// Make normal session interactive for ace_settings_update test.
	const actSID = "01JACTINTERACTIVE000000001"
	projID := "proj-1"
	if err := srv.RegisterSession(actSID, "tok-act", &mcp.SessionState{
		Policy:      policy.SessionContext{SessionID: actSID, PrimaryProjectID: &projID, WorktreePath: wt, Mode: "act", EditStrategyMode: edit.ModeFuzzy4Stage},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession(act): %v", err)
	}

	const sideSID = "01JSIDESESSION000000000002"
	if err := srv.RegisterSession(sideSID, "tok-side-2", &mcp.SessionState{
		Policy:          policy.SessionContext{SessionID: sideSID, PrimaryProjectID: &projID, WorktreePath: wt, Mode: "ask_plan", EditStrategyMode: edit.ModeReadOnly, BlockShellFileMutation: true},
		Profile:         stdProf,
		TurnSeq:         1,
		Interactive:     true,
		IsSideSession:   true,
		ParentSessionID: normalSID,
	}); err != nil {
		t.Fatalf("RegisterSession(side): %v", err)
	}

	// 1. ace_flow_list ALWAYS forces originSessionID = ParentSessionID even when origin_session_only=false.
	if r := callMCPTool(t, srv, sideSID, "ace_flow_list", map[string]any{"origin_session_only": false}); r.IsError {
		t.Fatalf("side ace_flow_list failed: %s", r.Content[0].Text)
	}
	if flowCtrl.lastListOriginSID != normalSID {
		t.Fatalf("side ace_flow_list originSessionID = %q, want %q", flowCtrl.lastListOriginSID, normalSID)
	}

	// 2. ace_flow_get succeeds for parent run (explicit and default active run) and blocks cross-session/nil runs.
	if r := callMCPTool(t, srv, sideSID, "ace_flow_get", map[string]any{"run_id": "flow-parent"}); r.IsError {
		t.Fatalf("side ace_flow_get(flow-parent) failed: %s", r.Content[0].Text)
	}
	if r := callMCPTool(t, srv, sideSID, "ace_flow_get", map[string]any{}); r.IsError {
		t.Fatalf("side ace_flow_get(default) failed: %s", r.Content[0].Text)
	}
	if flowCtrl.lastActiveSID != normalSID {
		t.Fatalf("side ace_flow_get default ActiveRunForSession = %q, want %q", flowCtrl.lastActiveSID, normalSID)
	}
	for _, badRunID := range []string{"flow-other", "flow-nil"} {
		res := callMCPTool(t, srv, sideSID, "ace_flow_get", map[string]any{"run_id": badRunID})
		want := "ace_flow_get: flow run is not accessible from this side session"
		if !res.IsError || res.Content[0].Text != want {
			t.Fatalf("side ace_flow_get(%s) got isErr=%v text=%q, want %q", badRunID, res.IsError, res.Content[0].Text, want)
		}
	}

	// 3. ace_swarm_list ALWAYS forces originSessionID = ParentSessionID even when origin_session_only=false.
	if r := callMCPTool(t, srv, sideSID, "ace_swarm_list", map[string]any{"origin_session_only": false}); r.IsError {
		t.Fatalf("side ace_swarm_list failed: %s", r.Content[0].Text)
	}
	if swarmCtrl.lastListOriginSession != normalSID {
		t.Fatalf("side ace_swarm_list originSessionID = %q, want %q", swarmCtrl.lastListOriginSession, normalSID)
	}

	// 4. ace_swarm_get succeeds for parent run and blocks cross-session/nil runs.
	if r := callMCPTool(t, srv, sideSID, "ace_swarm_get", map[string]any{"run_id": "swarm-parent"}); r.IsError {
		t.Fatalf("side ace_swarm_get(swarm-parent) failed: %s", r.Content[0].Text)
	}
	for _, badRunID := range []string{"swarm-other", "swarm-nil"} {
		res := callMCPTool(t, srv, sideSID, "ace_swarm_get", map[string]any{"run_id": badRunID})
		want := "ace_swarm_get: swarm run is not accessible from this side session"
		if !res.IsError || res.Content[0].Text != want {
			t.Fatalf("side ace_swarm_get(%s) got isErr=%v text=%q, want %q", badRunID, res.IsError, res.Content[0].Text, want)
		}
	}

	// 5. Side session missing ParentSessionID fails closed across parent-scoped tools.
	const orphanSideSID = "01JSIDESESSIONORPHAN000001"
	if err := srv.RegisterSession(orphanSideSID, "tok-side-orphan", &mcp.SessionState{
		Policy:        policy.SessionContext{SessionID: orphanSideSID, WorktreePath: wt},
		Profile:       stdProf,
		IsSideSession: true,
	}); err != nil {
		t.Fatalf("RegisterSession(orphan side): %v", err)
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"ace_parent_context", map[string]any{}},
		{"ace_flow_list", map[string]any{}},
		{"ace_flow_get", map[string]any{"run_id": "flow-parent"}},
		{"ace_swarm_list", map[string]any{}},
		{"ace_swarm_get", map[string]any{"run_id": "swarm-parent"}},
	} {
		if r := callMCPTool(t, srv, orphanSideSID, tc.tool, tc.args); !r.IsError {
			t.Fatalf("orphan side %s unexpectedly succeeded: %s", tc.tool, r.Content[0].Text)
		}
	}

	// 6. auto_title_interval schema, valid forwarding, and out-of-range rejection on ace_settings_update.
	var settingsDef mcp.ToolDefinition
	for _, d := range srv.ListToolsForSession(actSID) {
		if d.Name == "ace_settings_update" {
			settingsDef = d
			break
		}
	}
	if !strings.Contains(settingsDef.Description, "auto_title_interval") {
		t.Fatalf("ace_settings_update description missing auto_title_interval: %q", settingsDef.Description)
	}
	props := settingsDef.InputSchema["properties"].(map[string]any)
	atiProp, ok := props["auto_title_interval"].(map[string]any)
	if !ok || atiProp["type"] != "integer" || atiProp["minimum"] != 0 || atiProp["maximum"] != 50 {
		t.Fatalf("unexpected auto_title_interval schema: %+v", atiProp)
	}
	for _, validVal := range []int{0, 5, 50} {
		if r := callMCPTool(t, srv, actSID, "ace_settings_update", map[string]any{"auto_title_interval": validVal}); r.IsError {
			t.Fatalf("ace_settings_update auto_title_interval=%d failed: %s", validVal, r.Content[0].Text)
		}
		if adminCtrl.lastSettingsPatch.AutoTitleInterval == nil || *adminCtrl.lastSettingsPatch.AutoTitleInterval != validVal {
			t.Fatalf("lastSettingsPatch.AutoTitleInterval = %v, want %d", adminCtrl.lastSettingsPatch.AutoTitleInterval, validVal)
		}
	}
	beforeUpdates := adminCtrl.updateSettingsCalls.Load()
	for _, invalidVal := range []int{-1, 51} {
		if r := callMCPTool(t, srv, actSID, "ace_settings_update", map[string]any{"auto_title_interval": invalidVal}); !r.IsError {
			t.Fatalf("ace_settings_update auto_title_interval=%d unexpectedly succeeded: %s", invalidVal, r.Content[0].Text)
		}
	}
	if adminCtrl.updateSettingsCalls.Load() != beforeUpdates {
		t.Fatalf("updateSettingsCalls incremented on invalid auto_title_interval: got %d, want %d", adminCtrl.updateSettingsCalls.Load(), beforeUpdates)
	}
}

// TestMCPToolSearchCancelledContextReturnsZeroResults proves ace_search aborts immediately
// when the request context is already cancelled: it must return a clean cancellation error
// instead of walking the worktree and leaking result lines.
func TestMCPToolSearchCancelledContextReturnsZeroResults(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeHashline
	stdProf.EditStrategy.MaxSingleEditLines = 50
	stdProf.WorkflowPolicy.RequirePlanAboveFiles = 3

	srv, _, _, sid, _, wt := setupMCPFixture(t, stdProf, false, &stubExec{})
	needlePath := filepath.Join(wt, "alpha.txt")
	if err := os.WriteFile(needlePath, []byte("cancellation needle line\nsecond line\n"), 0o600); err != nil {
		t.Fatalf("write alpha.txt: %v", err)
	}
	searchArgs := map[string]any{"pattern": "needle"}

	// Control run on a live context: the fixture is genuinely searchable, so a later
	// cancellation result cannot be explained by a broken or empty worktree.
	live := callMCPTool(t, srv, sid, "ace_search", searchArgs)
	if live.IsError {
		t.Fatalf("ace_search with live context failed: %s", live.Content[0].Text)
	}
	if !strings.Contains(live.Content[0].Text, "alpha.txt:1:") {
		t.Fatalf("ace_search live context missing expected hit: %q", live.Content[0].Text)
	}

	// Cancelled context: the tool must return a clean cancellation error with zero results.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rawArgs, err := json.Marshal(searchArgs)
	if err != nil {
		t.Fatalf("marshal search args: %v", err)
	}
	params, err := json.Marshal(map[string]any{
		"name":      "ace_search",
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		t.Fatalf("marshal tools/call params: %v", err)
	}
	resp := srv.HandleRPC(ctx, sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/call",
		Params:  params,
	})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error on cancelled ace_search: %+v", resp.Error)
	}
	res, ok := resp.Result.(mcp.CallToolResult)
	if !ok {
		t.Fatalf("unexpected result type %T", resp.Result)
	}
	if !res.IsError {
		t.Fatalf("cancelled ace_search must be reported as an error, got: %q", res.Content[0].Text)
	}
	out := res.Content[0].Text
	if !strings.Contains(out, "ace_search: cancelled:") || !strings.Contains(out, context.Canceled.Error()) {
		t.Fatalf("cancelled ace_search output = %q, want clean cancellation error", out)
	}
	if strings.Contains(out, "alpha.txt") || strings.Contains(out, "needle") {
		t.Fatalf("cancelled ace_search leaked result content: %q", out)
	}
}

// callMCPToolCtx is the context-aware variant of callMCPTool: it threads ctx through
// Server.HandleRPC so tests can exercise cancellation and deadline behaviour.
func callMCPToolCtx(t *testing.T, ctx context.Context, srv *mcp.Server, sid, name string, args any) mcp.CallToolResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	params, err := json.Marshal(map[string]any{
		"name":      name,
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		t.Fatalf("marshal %s tools/call params: %v", name, err)
	}
	resp := srv.HandleRPC(ctx, sid, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  params,
	})
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error on %s: %+v", name, resp.Error)
	}
	res, ok := resp.Result.(mcp.CallToolResult)
	if !ok {
		t.Fatalf("%s returned unexpected result type %T", name, resp.Result)
	}
	return res
}

// resultText extracts the single text content block of a tool call result.
func resultText(t *testing.T, res mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("tool result carries no content block: %+v", res)
	}
	return res.Content[0].Text
}

// writeTreeFiles materialises relPath->content files under root, creating parents as needed.
func writeTreeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir parent of %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

// searchBackendCase names one ace_search backend under test together with the server options
// that pin it.
type searchBackendCase struct {
	name string
	opts []mcp.Option
}

// searchBackendCases returns the rg-backed search backend (only when ripgrep is on PATH)
// followed by the forced pure-Go fallback (WithRGPath("")), so every search assertion is
// proven on both code paths whenever ripgrep is available.
func searchBackendCases(t *testing.T) []searchBackendCase {
	t.Helper()
	cases := []searchBackendCase{
		{name: "pure_go_fallback", opts: []mcp.Option{mcp.WithRGPath("")}},
	}
	if rgPath, err := exec.LookPath("rg"); err == nil {
		cases = append([]searchBackendCase{{name: "rg", opts: []mcp.Option{mcp.WithRGPath(rgPath)}}}, cases...)
	} else {
		t.Logf("rg not found on PATH: rg-backed ace_search subtests skipped")
	}
	return cases
}

// rtkProfile builds a session profile carrying the shell rtk compression and shell mutation
// guard flags under test.
func rtkProfile(compress, blockMutation bool) config.ModelBehaviorProfile {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ShellRTKCompress = compress
	prof.EditStrategy.Mode = edit.ModeHashline
	prof.EditStrategy.BlockShellFileMutation = blockMutation
	return prof
}

// writeFakeRTK writes a hermetic fake rtk executable: every invocation appends its joined argv
// to counterPath and prints an RTKSTUB marker line, so tests can assert the exact invocation
// count, the exact argv, and that the fake (never the real command) produced the output.
// exitCode lets callers assert exit-code propagation through ace_shell.
func writeFakeRTK(t *testing.T, dir, counterPath string, exitCode int) string {
	t.Helper()
	script := fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %s\nprintf 'RTKSTUB argv=%%s\\n' \"$*\"\nexit %d\n",
		counterPath, exitCode)
	path := filepath.Join(dir, fmt.Sprintf("fake-rtk-%d", exitCode))
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake rtk script: %v", err)
	}
	return path
}

// rtkInvocations returns how many times the fake rtk recorded an invocation, treating a missing
// counter file as zero invocations.
func rtkInvocations(t *testing.T, counterPath string) int {
	t.Helper()
	data, err := os.ReadFile(counterPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("read rtk invocation counter: %v", err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

// TestMCPShellRTKRoutesEligibleCommands proves that eligible single-segment commands route
// through the configured rtk binary while ShellRTKCompress is enabled, that the tool returns
// the fake rtk stdout verbatim, and that the original argv is handed to rtk unchanged.
func TestMCPShellRTKRoutesEligibleCommands(t *testing.T) {
	cases := []struct{ name, cmd string }{
		{name: "git_status", cmd: "git status"},
		{name: "ls", cmd: "ls"},
		{name: "go_test", cmd: "go test ./..."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			counter := filepath.Join(dir, "rtk-counter.log")
			fakeRTK := writeFakeRTK(t, dir, counter, 0)
			srv, _, _, sid, _, _ := setupMCPFixture(t, rtkProfile(true, false), false, &stubExec{}, mcp.WithRTKPath(fakeRTK))

			res := callMCPTool(t, srv, sid, "ace_shell", map[string]any{"cmd": tc.cmd})
			out := resultText(t, res)
			if res.IsError {
				t.Fatalf("ace_shell %q failed: %s", tc.cmd, out)
			}
			if want := "RTKSTUB argv=" + tc.cmd + "\n"; out != want {
				t.Fatalf("ace_shell %q output = %q, want fake rtk stdout %q", tc.cmd, out, want)
			}
			if n := rtkInvocations(t, counter); n != 1 {
				t.Fatalf("fake rtk invocations for %q = %d, want 1", tc.cmd, n)
			}
			recorded, err := os.ReadFile(counter)
			if err != nil {
				t.Fatalf("read rtk counter: %v", err)
			}
			if got := strings.TrimSpace(string(recorded)); got != tc.cmd {
				t.Fatalf("fake rtk argv = %q, want %q", got, tc.cmd)
			}
		})
	}
}

// TestMCPShellRTKPreservesNonZeroExitCode proves a failing rtk run is reported as an ace_shell
// error with the exit code and rtk stdout preserved rather than swallowed or re-run as a shell.
func TestMCPShellRTKPreservesNonZeroExitCode(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "rtk-counter.log")
	fakeRTK := writeFakeRTK(t, dir, counter, 3)
	srv, _, _, sid, _, _ := setupMCPFixture(t, rtkProfile(true, false), false, &stubExec{}, mcp.WithRTKPath(fakeRTK))

	res := callMCPTool(t, srv, sid, "ace_shell", map[string]any{"cmd": "git status"})
	out := resultText(t, res)
	if !res.IsError {
		t.Fatalf("ace_shell must report a failing rtk exit as an error, got %q", out)
	}
	if !strings.HasPrefix(out, "[exit 3]\n") {
		t.Fatalf("ace_shell output = %q, want [exit 3] prefix", out)
	}
	if !strings.Contains(out, "RTKSTUB argv=git status") {
		t.Fatalf("ace_shell output = %q, want fake rtk stdout preserved", out)
	}
	if n := rtkInvocations(t, counter); n != 1 {
		t.Fatalf("fake rtk invocations = %d, want 1", n)
	}
}

// TestMCPShellRTKBypassCases proves every non-eligible invocation never reaches rtk: pipes,
// chains, machine-readable git diff flags, raw: true, ShellRTKCompress: false, and a pinned
// empty rtk path must all leave the fake rtk invocation counter at zero.
func TestMCPShellRTKBypassCases(t *testing.T) {
	cases := []struct {
		name     string
		cmd      string
		raw      bool
		compress bool
		pinEmpty bool
	}{
		{name: "pipe", cmd: "git status | head", compress: true},
		{name: "chain", cmd: "git status && ls", compress: true},
		{name: "git_diff_binary", cmd: "git diff --binary", compress: true},
		{name: "git_diff_name_only", cmd: "git diff --name-only", compress: true},
		{name: "raw_arg", cmd: "git status", raw: true, compress: true},
		{name: "compress_disabled", cmd: "git status", compress: false},
		{name: "empty_rtk_path", cmd: "git status", compress: true, pinEmpty: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			counter := filepath.Join(dir, "rtk-counter.log")
			fakeRTK := writeFakeRTK(t, dir, counter, 0)
			opts := []mcp.Option{mcp.WithRTKPath(fakeRTK)}
			if tc.pinEmpty {
				opts = []mcp.Option{mcp.WithRTKPath("")}
			}
			srv, _, _, sid, _, _ := setupMCPFixture(t, rtkProfile(tc.compress, false), false, &stubExec{}, opts...)

			args := map[string]any{"cmd": tc.cmd}
			if tc.raw {
				args["raw"] = true
			}
			// The real shell may fail in a non-repo worktree; the assertion is that rtk never ran.
			out := resultText(t, callMCPTool(t, srv, sid, "ace_shell", args))
			if n := rtkInvocations(t, counter); n != 0 {
				t.Fatalf("fake rtk invocations for %q = %d, want 0 (rtk must be bypassed)", tc.cmd, n)
			}
			if strings.Contains(out, "RTKSTUB") {
				t.Fatalf("ace_shell %q leaked fake rtk output %q", tc.cmd, out)
			}
		})
	}
}

// TestMCPShellRTKPolicyDeniedBeforeWrapping proves the Policy Broker rejects denied commands
// before any rtk wrapping happens: the fake rtk invocation counter stays at zero and no rtk
// output is produced even though rtk compression is enabled.
func TestMCPShellRTKPolicyDeniedBeforeWrapping(t *testing.T) {
	readOnlyProf := rtkProfile(true, true)
	readOnlyProf.EditStrategy.Mode = edit.ModeReadOnly
	cases := []struct {
		name string
		cmd  string
		prof config.ModelBehaviorProfile
	}{
		// rm is a shellMutationBins entry: denied whenever shell file mutation is blocked.
		{name: "rm_rf", cmd: "rm -rf foo", prof: rtkProfile(true, true)},
		// git commit is only denied under strict read-only (read_only / ask_plan) mode.
		{name: "git_commit", cmd: "git commit -m x", prof: readOnlyProf},
		// fd -x executes arbitrary commands, so it is denied regardless of mode.
		{name: "fd_exec", cmd: "fd -x sh", prof: rtkProfile(true, true)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			counter := filepath.Join(dir, "rtk-counter.log")
			fakeRTK := writeFakeRTK(t, dir, counter, 0)
			srv, _, _, sid, _, _ := setupMCPFixture(t, tc.prof, false, &stubExec{}, mcp.WithRTKPath(fakeRTK))

			res := callMCPTool(t, srv, sid, "ace_shell", map[string]any{"cmd": tc.cmd})
			out := resultText(t, res)
			if !res.IsError {
				t.Fatalf("ace_shell %q must be denied by the Policy Broker, got %q", tc.cmd, out)
			}
			if !strings.Contains(out, "denied") {
				t.Fatalf("ace_shell %q denial text = %q, want a policy denial", tc.cmd, out)
			}
			if strings.Contains(out, "RTKSTUB") {
				t.Fatalf("ace_shell %q leaked fake rtk output %q", tc.cmd, out)
			}
			if n := rtkInvocations(t, counter); n != 0 {
				t.Fatalf("fake rtk invocations for %q = %d, want 0 (policy denial must precede rtk)", tc.cmd, n)
			}
		})
	}
}

// TestMCPShellRTKShellExpansionAndBundledFlagBypass proves ace_shell hands the command back
// to a real shell whenever rtk would lose shell semantics: unquoted glob words, leading
// tildes, bundled short flags (`ls -la1`, `git diff -pq`, `git status -uz`, `pytest -vq`) and
// colon-form machine-readable git format flags (`--format:%H`, `--pretty:oneline`). Every case
// must leave the fake rtk invocation counter at zero.
func TestMCPShellRTKShellExpansionAndBundledFlagBypass(t *testing.T) {
	cases := []struct{ name, cmd string }{
		{name: "ls_glob", cmd: "ls *.go"},
		{name: "git_diff_glob", cmd: "git diff internal/mcp/*.go"},
		{name: "pytest_glob", cmd: "pytest tests/test_*.py"},
		{name: "ls_tilde", cmd: "ls ~/tmp"},
		{name: "ls_bundle_la1", cmd: "ls -la1"},
		{name: "ls_bundle_1a", cmd: "ls -1a"},
		{name: "ls_long_zero", cmd: "ls --zero"},
		{name: "tree_bundle_L1", cmd: "tree -L1"},
		{name: "git_diff_bundle_pq", cmd: "git diff -pq"},
		{name: "git_diff_bundle_pz", cmd: "git diff -pz"},
		{name: "git_diff_colon_format", cmd: "git diff --format:%H"},
		{name: "git_status_bundle_uz", cmd: "git status -uz"},
		{name: "git_status_colon_porcelain", cmd: "git status --porcelain=v2"},
		{name: "git_log_bundle_z", cmd: "git log -5z"},
		{name: "git_log_colon_format", cmd: "git log --format:%H"},
		{name: "git_log_colon_pretty", cmd: "git log --pretty:oneline"},
		{name: "pytest_bundle_vq", cmd: "pytest -vq"},
		{name: "pytest_bundle_qq", cmd: "pytest -qq"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			counter := filepath.Join(dir, "rtk-counter.log")
			fakeRTK := writeFakeRTK(t, dir, counter, 0)
			srv, _, _, sid, _, _ := setupMCPFixture(t, rtkProfile(true, false), false, &stubExec{}, mcp.WithRTKPath(fakeRTK))

			out := resultText(t, callMCPTool(t, srv, sid, "ace_shell", map[string]any{"cmd": tc.cmd}))
			if n := rtkInvocations(t, counter); n != 0 {
				t.Fatalf("fake rtk invocations for %q = %d, want 0 (rtk must be bypassed)", tc.cmd, n)
			}
			if strings.Contains(out, "RTKSTUB") {
				t.Fatalf("ace_shell %q leaked fake rtk output %q", tc.cmd, out)
			}
		})
	}
}

// TestMCPShellRTKGlobReachesShellExpansion proves the glob bypass actually restores shell
// filename expansion: `ls *.go` must list the real worktree files instead of the literal
// pattern, which only happens when the command falls back to sh -c.
func TestMCPShellRTKGlobReachesShellExpansion(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "rtk-counter.log")
	fakeRTK := writeFakeRTK(t, dir, counter, 0)
	srv, _, _, sid, _, wt := setupMCPFixture(t, rtkProfile(true, false), false, &stubExec{}, mcp.WithRTKPath(fakeRTK))
	writeTreeFiles(t, wt, map[string]string{"alpha.go": "package alpha\n", "beta.go": "package beta\n"})

	out := resultText(t, callMCPTool(t, srv, sid, "ace_shell", map[string]any{"cmd": "ls *.go"}))
	if n := rtkInvocations(t, counter); n != 0 {
		t.Fatalf("fake rtk invocations = %d, want 0 (glob must bypass rtk)", n)
	}
	for _, want := range []string{"alpha.go", "beta.go"} {
		if !strings.Contains(out, want) {
			t.Fatalf("ace_shell `ls *.go` output = %q, want it to include %q", out, want)
		}
	}
	if strings.Contains(out, "*.go") {
		t.Fatalf("ace_shell `ls *.go` output = %q, want the glob expanded by the shell", out)
	}
}

// searchProfile is the standard session profile used by the ace_search anti-slop tests.
func searchProfile() config.ModelBehaviorProfile {
	var prof config.ModelBehaviorProfile
	prof.ToolPreset.Preset = "standard"
	prof.EditStrategy.Mode = edit.ModeHashline
	prof.EditStrategy.MaxSingleEditLines = 50
	prof.WorkflowPolicy.RequirePlanAboveFiles = 3
	return prof
}

// searchFixtureFiles is the shared ace_search corpus: a.txt holds three matches over two lines
// (proving count-matches parity), b.txt holds none, and the remaining files have one match each
// across a nested directory, a Go file, and a Markdown file.
var searchFixtureFiles = map[string]string{
	"a.txt":     "needle one\nsecond line\nneedle needle\n",
	"b.txt":     "no hits here\n",
	"main.go":   "package main\n\n// needle\n",
	"notes.md":  "needle in markdown\n",
	"sub/c.txt": "needle in sub\n",
}

// TestMCPSearchModeAndFileTypeParity proves mode=matches/files/count and file_type=go produce
// byte-identical, exactly expected output on the rg backend and on the forced pure-Go fallback.
func TestMCPSearchModeAndFileTypeParity(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "matches",
			args: map[string]any{"pattern": "needle"},
			want: "a.txt:1: needle one\na.txt:3: needle needle\nmain.go:3: // needle\nnotes.md:1: needle in markdown\nsub/c.txt:1: needle in sub",
		},
		{
			name: "files",
			args: map[string]any{"pattern": "needle", "mode": "files"},
			want: "a.txt\nmain.go\nnotes.md\nsub/c.txt",
		},
		{
			name: "count",
			args: map[string]any{"pattern": "needle", "mode": "count"},
			want: "a.txt:3\nmain.go:1\nnotes.md:1\nsub/c.txt:1",
		},
		{
			name: "file_type_go_matches",
			args: map[string]any{"pattern": "needle", "file_type": "go"},
			want: "main.go:3: // needle",
		},
		{
			name: "file_type_go_files",
			args: map[string]any{"pattern": "needle", "mode": "files", "file_type": "go"},
			want: "main.go",
		},
	}
	backends := searchBackendCases(t)
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					srv, _, _, sid, _, wt := setupMCPFixture(t, searchProfile(), false, &stubExec{}, backend.opts...)
					writeTreeFiles(t, wt, searchFixtureFiles)

					res := callMCPTool(t, srv, sid, "ace_search", tc.args)
					out := resultText(t, res)
					if res.IsError {
						t.Fatalf("ace_search %s failed: %s", tc.name, out)
					}
					if out != tc.want {
						t.Fatalf("ace_search %s output =\n%q\nwant\n%q", tc.name, out, tc.want)
					}
				})
			}
		})
	}
}

// TestMCPSearchGitignoreRespectedByRG proves the rg backend honors .gitignore by default and
// yields the ignored file only when include_ignored=true is requested.
func TestMCPSearchGitignoreRespectedByRG(t *testing.T) {
	rgPath, err := exec.LookPath("rg")
	if err != nil {
		t.Skipf("rg not available on PATH: %v", err)
	}
	files := map[string]string{
		".gitignore":  "ignored.txt\n",
		"tracked.txt": "needle tracked\n",
		"ignored.txt": "needle ignored\n",
	}
	srv, _, _, sid, _, wt := setupMCPFixture(t, searchProfile(), false, &stubExec{}, mcp.WithRGPath(rgPath))
	writeTreeFiles(t, wt, files)

	def := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle"}))
	if want := "tracked.txt:1: needle tracked"; def != want {
		t.Fatalf("default ace_search output = %q, want %q (ignored.txt must be excluded)", def, want)
	}
	withIgnored := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{
		"pattern":         "needle",
		"include_ignored": true,
	}))
	if want := "ignored.txt:1: needle ignored\ntracked.txt:1: needle tracked"; withIgnored != want {
		t.Fatalf("include_ignored ace_search output = %q, want %q", withIgnored, want)
	}
	// mode=files must apply the same ignore semantics.
	filesOut := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle", "mode": "files"}))
	if filesOut != "tracked.txt" {
		t.Fatalf("mode=files ace_search output = %q, want %q", filesOut, "tracked.txt")
	}
}

// TestMCPSearchHiddenFilesAndSubdirGlobParity proves both backends agree on hidden files and
// worktree-relative globs: hidden worktree files (.ace/facts.md, .github/**) are found, .git
// internals are never searched, and a subdirectory `path` still evaluates `glob` patterns
// relative to the worktree root.
func TestMCPSearchHiddenFilesAndSubdirGlobParity(t *testing.T) {
	files := map[string]string{
		".ace/facts.md":      "needle in hidden facts\n",
		".github/ci.yml":     "needle in workflow\n",
		".git/config":        "needle in git config\n",
		".git/hooks/fake.md": "needle in git hook\n",
		"root.go":            "// needle root\n",
		"sub/keep.go":        "// needle keep\n",
		"sub/skip.txt":       "needle skip\n",
	}
	backends := searchBackendCases(t)
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			srv, _, _, sid, _, wt := setupMCPFixture(t, searchProfile(), false, &stubExec{}, backend.opts...)
			writeTreeFiles(t, wt, files)

			out := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle"}))
			for _, want := range []string{
				".ace/facts.md:1: needle in hidden facts",
				".github/ci.yml:1: needle in workflow",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("ace_search output = %q, want it to include %q", out, want)
				}
			}
			if strings.Contains(out, ".git/") || strings.Contains(out, "needle in git") {
				t.Fatalf("ace_search searched .git internals: %q", out)
			}

			// The listing form (pattern omitted) must apply the same hidden/.git rules.
			listed := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"glob": ".ace/*.md"}))
			if want := ".ace/facts.md"; listed != want {
				t.Fatalf("ace_search listing glob=.ace/*.md output = %q, want %q", listed, want)
			}

			subOut := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{
				"pattern": "needle",
				"path":    "sub",
				"glob":    "sub/*.go",
			}))
			if want := "sub/keep.go:1: // needle keep"; subOut != want {
				t.Fatalf("ace_search path=sub glob=sub/*.go output = %q, want %q", subOut, want)
			}
			subAll := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{
				"pattern": "needle",
				"path":    "sub",
			}))
			if want := "sub/keep.go:1: // needle keep\nsub/skip.txt:1: needle skip"; subAll != want {
				t.Fatalf("ace_search path=sub output = %q, want %q", subAll, want)
			}
		})
	}
}

// TestMCPSearchDeniedPathsAndSymlinkEscapeNeverLeak proves S9 hardening on both search
// backends: approvals.deny paths and symlinks escaping the worktree are never reported, never
// contribute matches, and cannot be probed through the path argument.
func TestMCPSearchDeniedPathsAndSymlinkEscapeNeverLeak(t *testing.T) {
	backends := searchBackendCases(t)
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			outsideDir := t.TempDir()
			outsideFile := filepath.Join(outsideDir, "leak.txt")
			if err := os.WriteFile(outsideFile, []byte("needle leak\n"), 0o600); err != nil {
				t.Fatalf("write outside file: %v", err)
			}
			if err := os.WriteFile(filepath.Join(outsideDir, "leakdir.txt"), []byte("needle leakdir\n"), 0o600); err != nil {
				t.Fatalf("write outside dir file: %v", err)
			}

			srv, _, _, sid, _, wt := setupMCPFixture(t, searchProfile(), false, &stubExec{}, backend.opts...)
			writeTreeFiles(t, wt, map[string]string{
				"ok.txt":          "needle ok\n",
				"secret.age":      "needle secret\n",
				"nested/deep.age": "needle deepsecret\n",
			})
			if err := os.Symlink(outsideFile, filepath.Join(wt, "escape.txt")); err != nil {
				t.Fatalf("symlink escape.txt: %v", err)
			}
			if err := os.Symlink(outsideDir, filepath.Join(wt, "linkdir")); err != nil {
				t.Fatalf("symlink linkdir: %v", err)
			}

			res := callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle", "max_results": 50})
			out := resultText(t, res)
			if res.IsError {
				t.Fatalf("ace_search failed: %s", out)
			}
			for _, leak := range []string{
				"secret.age", "deep.age", "needle secret", "needle deepsecret",
				"escape.txt", "linkdir", "needle leak", "needle leakdir",
			} {
				if strings.Contains(out, leak) {
					t.Fatalf("ace_search leaked forbidden content %q in output %q", leak, out)
				}
			}
			if want := "ok.txt:1: needle ok"; out != want {
				t.Fatalf("ace_search output = %q, want only the authorized hit %q", out, want)
			}
			countOut := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle", "mode": "count"}))
			if countOut != "ok.txt:1" {
				t.Fatalf("mode=count output = %q, want %q", countOut, "ok.txt:1")
			}

			// Content-level probing of the denied and escaping files must find nothing.
			for _, pattern := range []string{"needle secret", "needle deepsecret", "needle leak", "needle leakdir"} {
				probe := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": pattern}))
				if probe != "ace_search: 0 results" {
					t.Fatalf("ace_search %q output = %q, want 0 results", pattern, probe)
				}
			}
			// Searching the directory that only holds a denied file must also find nothing.
			nested := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle", "path": "nested"}))
			if nested != "ace_search: 0 results" {
				t.Fatalf("ace_search path=nested output = %q, want 0 results", nested)
			}
			// The deny glob must reject the path argument outright instead of walking it.
			denied := callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle", "path": "secret.age"})
			deniedOut := resultText(t, denied)
			if !denied.IsError || !strings.Contains(deniedOut, "deny glob") {
				t.Fatalf("ace_search path=secret.age = %q (isError=%v), want a deny glob rejection", deniedOut, denied.IsError)
			}
		})
	}
}

// TestMCPSearchCancelledContextAbortsBothBackends proves an already-cancelled context aborts
// ace_search immediately on both backends with a clean cancellation error and zero results.
func TestMCPSearchCancelledContextAbortsBothBackends(t *testing.T) {
	backends := searchBackendCases(t)
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			srv, _, _, sid, _, wt := setupMCPFixture(t, searchProfile(), false, &stubExec{}, backend.opts...)
			writeTreeFiles(t, wt, map[string]string{"alpha.txt": "cancellation needle line\n"})

			// Control run: the fixture is genuinely searchable on a live context.
			live := resultText(t, callMCPTool(t, srv, sid, "ace_search", map[string]any{"pattern": "needle"}))
			if want := "alpha.txt:1: cancellation needle line"; live != want {
				t.Fatalf("live ace_search output = %q, want %q", live, want)
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			res := callMCPToolCtx(t, ctx, srv, sid, "ace_search", map[string]any{"pattern": "needle"})
			out := resultText(t, res)
			if !res.IsError {
				t.Fatalf("cancelled ace_search must be reported as an error, got %q", out)
			}
			if !strings.Contains(out, "ace_search: cancelled:") || !strings.Contains(out, context.Canceled.Error()) {
				t.Fatalf("cancelled ace_search output = %q, want clean cancellation error", out)
			}
			if strings.Contains(out, "alpha.txt") || strings.Contains(out, "needle") {
				t.Fatalf("cancelled ace_search leaked result content: %q", out)
			}
		})
	}
}

// webTestBackendCall captures one request received by a fake RustXNG backend.
type webTestBackendCall struct {
	path   string
	params map[string]string
}

// recordWebRequest snapshots the fake backend request path and its single-valued query params.
func recordWebRequest(mu *sync.Mutex, calls *[]webTestBackendCall, r *http.Request) {
	q := r.URL.Query()
	params := make(map[string]string, len(q))
	for k := range q {
		params[k] = q.Get(k)
	}
	mu.Lock()
	*calls = append(*calls, webTestBackendCall{path: r.URL.Path, params: params})
	mu.Unlock()
}

// webVisibilityContexts returns the five MCP tool-visibility contexts the web tools must be
// gated in, keyed by the context name.
func webVisibilityContexts() []struct {
	name string
	vctx mcp.ToolVisibilityContext
} {
	stdProf := searchProfile()
	var minProf config.ModelBehaviorProfile
	minProf.ToolPreset.Preset = "minimal"
	minProf.EditStrategy.Mode = edit.ModeHashline
	return []struct {
		name string
		vctx mcp.ToolVisibilityContext
	}{
		{name: "minimal", vctx: mcp.ToolVisibilityContext{Profile: minProf}},
		{name: "standard", vctx: mcp.ToolVisibilityContext{Profile: stdProf}},
		{name: "side_session", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsSideSession: true}},
		{name: "flow_worker", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsFlowWorker: true}},
		{name: "swarm_worker", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsSwarmWorker: true, SwarmIsolationMode: "blind"}},
	}
}

// TestMCPWebToolsOmittedAndDeniedWithoutEndpoint proves that with WebSearchConfig.Endpoint
// empty both web tools are absent from every tool-visibility context and are rejected on a
// direct tools/call instead of silently degrading.
func TestMCPWebToolsOmittedAndDeniedWithoutEndpoint(t *testing.T) {
	srv, _, _, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{})
	ctxs := webVisibilityContexts()
	for _, tc := range ctxs {
		t.Run(tc.name, func(t *testing.T) {
			names := toolDefNames(srv.ListToolsForContext(tc.vctx))
			for _, banned := range []string{"ace_web_search", "ace_web_fetch"} {
				if slices.Contains(names, banned) {
					t.Fatalf("%s context lists %q while no web search endpoint is configured: %v", tc.name, banned, names)
				}
			}
		})
	}
	sessionNames := toolDefNames(srv.ListToolsForSession(sid))
	for _, banned := range []string{"ace_web_search", "ace_web_fetch"} {
		if slices.Contains(sessionNames, banned) {
			t.Fatalf("session tool listing includes %q without a configured endpoint: %v", banned, sessionNames)
		}
	}

	denied := []struct{ name, tool string }{
		{name: "web_search", tool: "ace_web_search"},
		{name: "web_fetch", tool: "ace_web_fetch"},
	}
	for _, tc := range denied {
		t.Run("denied/"+tc.name, func(t *testing.T) {
			args := map[string]any{"query": "gopher"}
			if tc.tool == "ace_web_fetch" {
				args = map[string]any{"url": "https://example.com/"}
			}
			res := callMCPTool(t, srv, sid, tc.tool, args)
			out := resultText(t, res)
			if !res.IsError {
				t.Fatalf("%s must be denied without a configured endpoint, got %q", tc.tool, out)
			}
			if !strings.Contains(out, "disabled because web search is not configured") {
				t.Fatalf("%s denial text = %q, want the not-configured denial", tc.tool, out)
			}
		})
	}
}

// TestMCPWebToolsListedInAllContextsWhenConfigured proves both web tools appear in the
// minimal, standard, side-session, flow-worker, and swarm-worker tool listings once a web
// search endpoint is configured.
func TestMCPWebToolsListedInAllContextsWhenConfigured(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unused", http.StatusNotFound)
	}))
	defer backend.Close()
	srv, _, _, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{},
		mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: backend.URL}))

	ctxs := webVisibilityContexts()
	for _, tc := range ctxs {
		t.Run(tc.name, func(t *testing.T) {
			names := toolDefNames(srv.ListToolsForContext(tc.vctx))
			for _, want := range []string{"ace_web_search", "ace_web_fetch"} {
				if !slices.Contains(names, want) {
					t.Fatalf("%s context is missing %q: %v", tc.name, want, names)
				}
			}
		})
	}
	sessionNames := toolDefNames(srv.ListToolsForSession(sid))
	for _, want := range []string{"ace_web_search", "ace_web_fetch"} {
		if !slices.Contains(sessionNames, want) {
			t.Fatalf("session tool listing is missing %q: %v", want, sessionNames)
		}
	}
}

// TestMCPWebSearchAgainstRustxngStub drives ace_web_search against an ephemeral httptest
// server speaking the RustXNG /search?format=json contract: request parameter forwarding,
// untrusted banner, result rendering, empty-result reporting, and backend error surfacing.
func TestMCPWebSearchAgainstRustxngStub(t *testing.T) {
	serve := func(t *testing.T, status int, payload string) (*mcp.Server, string, *sync.Mutex, *[]webTestBackendCall) {
		t.Helper()
		mu := &sync.Mutex{}
		calls := &[]webTestBackendCall{}
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recordWebRequest(mu, calls, r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if _, err := w.Write([]byte(payload)); err != nil {
				t.Errorf("write stub payload: %v", err)
			}
		}))
		t.Cleanup(backend.Close)
		srv, _, _, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{},
			mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: backend.URL}))
		return srv, sid, mu, calls
	}

	t.Run("valid_results", func(t *testing.T) {
		payload := `{"results":[{"title":"Example Domain","url":"https://example.com/gopher","content":"Example content about gophers","engines":["duckduckgo","brave"],"score":1.5,"raw_content":"RAW BODY TEXT extracted from the page","raw_content_truncated":false}],"unresponsive_engines":[["brave","timeout"]]}`
		srv, sid, mu, calls := serve(t, http.StatusOK, payload)

		res := callMCPTool(t, srv, sid, "ace_web_search", map[string]any{
			"query":               "gopher concurrency",
			"max_results":         3,
			"language":            "ja",
			"time_range":          "week",
			"categories":          "news",
			"include_domains":     []string{"example.com", "docs.example.com"},
			"exclude_domains":     []string{"spam.example.com"},
			"include_raw_content": true,
		})
		out := resultText(t, res)
		if res.IsError {
			t.Fatalf("ace_web_search failed: %s", out)
		}
		if !strings.HasPrefix(out, "[untrusted external web content]\n") {
			t.Fatalf("ace_web_search output missing untrusted banner: %q", out)
		}
		wantHeader := `ace_web_search: "gopher concurrency" — 1 result(s), max_results=3, language=ja, time_range=week`
		if got := strings.Split(out, "\n")[1]; got != wantHeader {
			t.Fatalf("ace_web_search header = %q, want %q", got, wantHeader)
		}
		for _, frag := range []string{
			"\n1. Example Domain\n",
			"   URL: https://example.com/gopher\n",
			"   Engines: duckduckgo, brave\n",
			"   Example content about gophers\n",
			"   Raw: RAW BODY TEXT extracted from the page\n",
			"\nUnresponsive engines: brave (timeout)\n",
		} {
			if !strings.Contains(out, frag) {
				t.Fatalf("ace_web_search output missing %q:\n%s", frag, out)
			}
		}
		if strings.Contains(out, `"results"`) || strings.Contains(out, `"unresponsive_engines"`) {
			t.Fatalf("ace_web_search echoed the raw backend JSON envelope:\n%s", out)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*calls) != 1 {
			t.Fatalf("backend received %d requests, want 1", len(*calls))
		}
		if (*calls)[0].path != "/search" {
			t.Fatalf("backend path = %q, want /search", (*calls)[0].path)
		}
		wantParams := map[string]string{
			"format":              "json",
			"q":                   "gopher concurrency",
			"max_results":         "3",
			"language":            "ja",
			"time_range":          "week",
			"categories":          "news",
			"include_domains":     "example.com,docs.example.com",
			"exclude_domains":     "spam.example.com",
			"include_raw_content": "1",
		}
		for k, want := range wantParams {
			if got := (*calls)[0].params[k]; got != want {
				t.Fatalf("backend query param %s = %q, want %q (all params: %v)", k, got, want, (*calls)[0].params)
			}
		}
		if len((*calls)[0].params) != len(wantParams) {
			t.Fatalf("backend query params = %v, want exactly %d params", (*calls)[0].params, len(wantParams))
		}
	})

	t.Run("empty_results_reports_unresponsive_engines", func(t *testing.T) {
		payload := `{"results":[],"unresponsive_engines":[["startpage","connection refused"],["mojeek","rate limited"]]}`
		srv, sid, mu, calls := serve(t, http.StatusOK, payload)

		res := callMCPTool(t, srv, sid, "ace_web_search", map[string]any{"query": "obscure query"})
		out := resultText(t, res)
		if res.IsError {
			t.Fatalf("ace_web_search empty results must not be an error: %s", out)
		}
		want := "[untrusted external web content]\n" +
			"ace_web_search: \"obscure query\" — 0 result(s), max_results=5, language=(default)\n" +
			"No results were returned. Unresponsive engines: startpage (connection refused); mojeek (rate limited)\n"
		if out != want {
			t.Fatalf("ace_web_search empty output =\n%q\nwant\n%q", out, want)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*calls) != 1 || (*calls)[0].params["format"] != "json" || (*calls)[0].params["max_results"] != "5" {
			t.Fatalf("unexpected backend calls for defaulted search: %+v", *calls)
		}
		if _, ok := (*calls)[0].params["include_raw_content"]; ok {
			t.Fatalf("include_raw_content must be omitted unless requested: %v", (*calls)[0].params)
		}
	})

	t.Run("http_500_returns_error", func(t *testing.T) {
		srv, sid, _, _ := serve(t, http.StatusInternalServerError, `{"error":"index unavailable"}`)

		res := callMCPTool(t, srv, sid, "ace_web_search", map[string]any{"query": "gopher"})
		out := resultText(t, res)
		if !res.IsError {
			t.Fatalf("ace_web_search HTTP 500 must be an error, got %q", out)
		}
		if !strings.HasPrefix(out, "ace_web_search: backend returned HTTP 500: index unavailable") {
			t.Fatalf("ace_web_search HTTP 500 output = %q", out)
		}
	})
}

// TestMCPWebFetchAgainstRustxngStub drives ace_web_fetch against an ephemeral httptest server
// speaking the RustXNG /scrape contract: request forwarding, untrusted banner, markdown/links/
// records/raw rendering, early loopback/private rejection with zero backend hits, and a >16 KiB
// response spilling cleanly into the CAS blob store.
func TestMCPWebFetchAgainstRustxngStub(t *testing.T) {
	offlinePublicDNS := func(_ context.Context, host string) ([]netip.Addr, error) {
		if strings.EqualFold(strings.TrimRight(host, "."), "example.com") {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return nil, fmt.Errorf("unexpected host %q", host)
	}
	t.Run("valid_scrape", func(t *testing.T) {
		mu := &sync.Mutex{}
		calls := &[]webTestBackendCall{}
		payload := `{"url":"https://example.com/page","final_url":"https://example.com/page/final","title":"Example Page",` +
			`"markdown":"# Heading\n\nBody paragraph.\n","raw":"RAW HTML BODY\n",` +
			`"links":["https://plain-link.example/",{"url":"https://docs.example/","text":"Docs link"}],` +
			`"records":[{"k":"v"}],"truncated":false}`
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			recordWebRequest(mu, calls, r)
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(payload)); err != nil {
				t.Errorf("write scrape response: %v", err)
			}
		}))
		t.Cleanup(backend.Close)
		srv, _, _, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{},
			mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: backend.URL}),
			mcp.WithWebDNSLookup(offlinePublicDNS))

		res := callMCPTool(t, srv, sid, "ace_web_fetch", map[string]any{
			"url":             "https://example.com/page",
			"formats":         []string{"markdown", "links", "records", "raw"},
			"max_chars":       4000,
			"accept_language": "ja",
		})
		out := resultText(t, res)
		if res.IsError {
			t.Fatalf("ace_web_fetch failed: %s", out)
		}
		if !strings.HasPrefix(out, "[untrusted external web content]\n") {
			t.Fatalf("ace_web_fetch output missing untrusted banner: %q", out)
		}
		lines := strings.Split(out, "\n")
		for i, want := range []string{
			"ace_web_fetch: https://example.com/page",
			"title: Example Page",
			"final_url: https://example.com/page/final",
			"formats: markdown, links, records, raw | max_chars: 4000 | truncated: false",
		} {
			if lines[i+1] != want {
				t.Fatalf("ace_web_fetch header line %d = %q, want %q", i+2, lines[i+1], want)
			}
		}
		for _, frag := range []string{
			"\n--- markdown ---\n# Heading\n\nBody paragraph.\n",
			"\n--- links ---\n- https://plain-link.example/\n- Docs link <https://docs.example/>\n",
			"\n--- records ---\n- record 1: {\"k\":\"v\"}\n",
			"\n--- raw ---\nRAW HTML BODY\n",
		} {
			if !strings.Contains(out, frag) {
				t.Fatalf("ace_web_fetch output missing %q:\n%s", frag, out)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*calls) != 1 {
			t.Fatalf("backend received %d requests, want 1", len(*calls))
		}
		if (*calls)[0].path != "/scrape" {
			t.Fatalf("backend path = %q, want /scrape", (*calls)[0].path)
		}
		wantParams := map[string]string{
			"url":             "https://example.com/page",
			"formats":         "markdown,links,records,raw",
			"max_chars":       "4000",
			"accept_language": "ja",
		}
		for k, want := range wantParams {
			if got := (*calls)[0].params[k]; got != want {
				t.Fatalf("backend query param %s = %q, want %q (all params: %v)", k, got, want, (*calls)[0].params)
			}
		}
	})

	t.Run("loopback_and_private_urls_rejected_before_dispatch", func(t *testing.T) {
		var hits atomic.Int64
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			if _, err := w.Write([]byte(`{"markdown":"must never be requested"}`)); err != nil {
				t.Errorf("write stub response: %v", err)
			}
		}))
		t.Cleanup(backend.Close)
		srv, _, _, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{},
			mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: backend.URL}),
			mcp.WithWebDNSLookup(offlinePublicDNS))

		cases := []struct{ url, wantSubstr string }{
			{url: "http://127.0.0.1/secret", wantSubstr: "targets non-public IP address 127.0.0.1"},
			{url: "http://localhost:8080", wantSubstr: `targets loopback host "localhost"`},
			{url: "http://10.0.0.1/x", wantSubstr: "targets non-public IP address 10.0.0.1"},
			{url: "http://169.254.169.254/", wantSubstr: "targets non-public IP address 169.254.169.254"},
		}
		for _, tc := range cases {
			res := callMCPTool(t, srv, sid, "ace_web_fetch", map[string]any{"url": tc.url})
			out := resultText(t, res)
			if !res.IsError {
				t.Fatalf("ace_web_fetch %q must be rejected, got %q", tc.url, out)
			}
			if !strings.HasPrefix(out, "ace_web_fetch: ") || !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("ace_web_fetch %q output = %q, want %q", tc.url, out, tc.wantSubstr)
			}
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("backend received %d requests for rejected URLs, want 0", got)
		}
	})

	t.Run("large_response_spills_to_cas", func(t *testing.T) {
		lines := make([]string, 0, 200)
		for i := 0; i < 200; i++ {
			lines = append(lines, fmt.Sprintf("PARA-%03d %s", i, strings.Repeat("M", 100)))
		}
		bigMarkdown := strings.Join(lines, "\n") + "\n"
		if len(bigMarkdown) <= blobs.ZstdThresholdBytes {
			t.Fatalf("fixture markdown %d bytes must exceed the %d byte spill threshold", len(bigMarkdown), blobs.ZstdThresholdBytes)
		}
		payload, err := json.Marshal(map[string]any{
			"url":      "https://example.com/huge",
			"title":    "Huge Page",
			"markdown": bigMarkdown,
		})
		if err != nil {
			t.Fatalf("marshal stub payload: %v", err)
		}
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(payload); err != nil {
				t.Errorf("write huge response: %v", err)
			}
		}))
		t.Cleanup(backend.Close)
		srv, store, blobStore, sid, _, _ := setupMCPFixture(t, searchProfile(), false, &stubExec{},
			mcp.WithWebSearchConfig(config.WebSearchConfig{Endpoint: backend.URL}),
			mcp.WithWebDNSLookup(offlinePublicDNS))

		res := callMCPTool(t, srv, sid, "ace_web_fetch", map[string]any{"url": "https://example.com/huge"})
		out := resultText(t, res)
		if res.IsError {
			t.Fatalf("ace_web_fetch huge page failed: %s", out)
		}
		if len(out) > blobs.ZstdThresholdBytes {
			t.Fatalf("inline ace_web_fetch output = %d bytes, want <= %d", len(out), blobs.ZstdThresholdBytes)
		}
		if !strings.Contains(out, "[Truncated output (") || !strings.Contains(out, "cas:sha256:") {
			t.Fatalf("ace_web_fetch huge output missing CAS spill banner: %q", out)
		}

		var storedSHA, relPath, comp string
		if err := store.Reader().QueryRowContext(context.Background(), `
			SELECT e.payload_blob_sha256, a.storage_rel_path, a.compression
			FROM events e
			JOIN attachments a ON a.sha256 = e.payload_blob_sha256
			WHERE e.session_id = ? AND e.kind = 'tool_group'
			ORDER BY e.seq DESC LIMIT 1;`, sid).Scan(&storedSHA, &relPath, &comp); err != nil {
			t.Fatalf("query spilled ace_web_fetch blob: %v", err)
		}
		if !strings.Contains(out, "cas:sha256:"+storedSHA) {
			t.Fatalf("ace_web_fetch banner %q does not reference stored sha256 %q", out, storedSHA)
		}
		gotBlob, err := blobStore.Get(relPath, comp)
		if err != nil {
			t.Fatalf("blobs.Get: %v", err)
		}
		if !strings.HasPrefix(string(gotBlob), "[untrusted external web content]\n") {
			t.Fatalf("spilled ace_web_fetch blob does not start with the untrusted banner")
		}
		if !strings.Contains(string(gotBlob), bigMarkdown) {
			t.Fatalf("spilled ace_web_fetch blob (%d bytes) does not carry the full markdown payload", len(gotBlob))
		}
	})
}

func TestDefaultShellTimeoutDisabled(t *testing.T) {
	if mcp.DefaultShellTimeout != 0 {
		t.Fatalf("DefaultShellTimeout = %d, want 0 (ace_shell must not apply an artificial 30s default timeout)", mcp.DefaultShellTimeout)
	}
}

func TestShellAutoOffloadRouting(t *testing.T) {
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage

	t.Run("enabled_delegates_matching_commands_only", func(t *testing.T) {
		execStub := &recordingExecStub{}
		srv, _, _, sid, _, wt := setupMCPFixture(t, stdProf, false, execStub,
			mcp.WithAutoOffload(true, config.DefaultAutoOffloadPatterns()))

		// Commands matching auto_offload_patterns transparently delegate with Backend=offload LockClass=heavy.
		heavyCmds := []string{"nix flake check -L", "go test ./..."}
		for _, cmd := range heavyCmds {
			res := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": cmd})
			if res.IsError || len(res.Content) == 0 || res.Content[0].Text != "exec:"+cmd {
				t.Fatalf("ace_shell heavy %q = isErr=%v text=%q, want %q", cmd, res.IsError, res.Content[0].Text, "exec:"+cmd)
			}
		}
		execStub.mu.Lock()
		reqs := append([]mcp.ExecRequest(nil), execStub.reqs...)
		execStub.mu.Unlock()
		if len(reqs) != len(heavyCmds) {
			t.Fatalf("auto-offload delegate requests = %d, want %d", len(reqs), len(heavyCmds))
		}
		for i, cmd := range heavyCmds {
			got := reqs[i]
			if got.Cmd != cmd || got.Backend != "offload" || got.LockClass != "heavy" || got.SessionID != sid || got.WorktreePath != wt {
				t.Fatalf("delegate req[%d] = %+v, want cmd=%q backend=offload lock_class=heavy session=%q wt=%q", i, got, cmd, sid, wt)
			}
		}
		execStub.resetCalls()

		// Lightweight commands stay local even when auto-offload is enabled.
		if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "echo hello"}); r.IsError || strings.TrimSpace(r.Content[0].Text) != "hello" {
			t.Fatalf("lightweight echo = isErr=%v text=%q, want local hello", r.IsError, r.Content[0].Text)
		}
		gitInit := exec.Command("git", "init", "-q")
		gitInit.Dir = wt
		if out, err := gitInit.CombinedOutput(); err != nil {
			t.Fatalf("git init -q: %v\n%s", err, out)
		}
		if r := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "git status"}); r.IsError || !strings.Contains(r.Content[0].Text, "On branch") {
			t.Fatalf("lightweight git status = isErr=%v text=%q, want local git status", r.IsError, r.Content[0].Text)
		}
		if execStub.calls.Load() != 0 {
			t.Fatalf("lightweight commands invoked ExecSubmitter %d times, want 0", execStub.calls.Load())
		}
	})

	t.Run("disabled_runs_matching_commands_locally", func(t *testing.T) {
		execStub := &recordingExecStub{}
		patterns := []string{"echo heavy-pattern"}
		if !config.MatchAutoOffloadCommand("echo heavy-pattern", patterns) {
			t.Fatal("precondition: pattern must match command")
		}
		srv, _, _, sid, _, _ := setupMCPFixture(t, stdProf, false, execStub, mcp.WithAutoOffload(false, patterns))
		res := callMCPTool(t, srv, sid, "ace_shell", map[string]string{"cmd": "echo heavy-pattern"})
		if res.IsError || strings.TrimSpace(res.Content[0].Text) != "heavy-pattern" {
			t.Fatalf("auto-offload disabled = isErr=%v text=%q, want local heavy-pattern", res.IsError, res.Content[0].Text)
		}
		if execStub.calls.Load() != 0 {
			t.Fatalf("auto-offload disabled invoked ExecSubmitter %d times, want 0", execStub.calls.Load())
		}
	})
}

func TestSwarmWaitAndStartActiveRunAnnotation(t *testing.T) {
	sc := &stubSwarmController{}
	broker := policy.NewBroker(&config.DaemonConfig{})
	srv := mcp.NewServer(nil, nil, broker, mcp.WithSwarmController(sc))
	var stdProf config.ModelBehaviorProfile
	stdProf.ToolPreset.Preset = "standard"
	stdProf.EditStrategy.Mode = edit.ModeFuzzy4Stage
	wt := t.TempDir()
	proj := "demo-proj"
	if err := srv.RegisterSession("s-sw", "tok-sw", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "s-sw",
			PrimaryProjectID: &proj,
			WorktreePath:     wt,
			Mode:             "act",
			EditStrategyMode: edit.ModeFuzzy4Stage,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	decodeSwarm := func(t *testing.T, text string) (map[string]json.RawMessage, mcp.SwarmRunInfo) {
		t.Helper()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &fields); err != nil {
			t.Fatalf("decode swarm fields: %v", err)
		}
		var info mcp.SwarmRunInfo
		if err := json.Unmarshal([]byte(text), &info); err != nil {
			t.Fatalf("decode swarm info: %v", err)
		}
		return fields, info
	}
	assertActive := func(t *testing.T, label, text string) {
		t.Helper()
		fields, info := decodeSwarm(t, text)
		for _, key := range []string{"wait_elapsed", "still_running", "hint"} {
			if _, ok := fields[key]; !ok {
				t.Fatalf("%s: missing %q in %s", label, key, text)
			}
		}
		if !info.WaitElapsed || !info.StillRunning || !strings.Contains(info.Hint, "ace_swarm_wait") {
			t.Fatalf("%s: annotation = %+v, want wait_elapsed/still_running/ace_swarm_wait hint", label, info)
		}
	}
	assertOmitted := func(t *testing.T, label, text string) {
		t.Helper()
		fields, info := decodeSwarm(t, text)
		for _, key := range []string{"wait_elapsed", "still_running", "hint"} {
			if _, ok := fields[key]; ok {
				t.Fatalf("%s: must omit %q, got %s", label, key, text)
			}
		}
		if info.WaitElapsed || info.StillRunning || info.Hint != "" {
			t.Fatalf("%s: unexpected wait annotation in %+v", label, info)
		}
	}

	// ace_swarm_wait annotates still-active runs (running and queued); terminal runs omit the fields.
	for _, active := range []string{"running", "queued"} {
		sc.waitResp = &mcp.SwarmRunInfo{Status: active, Members: []mcp.SwarmMemberInfo{}}
		res := callMCPToolRPC(t, srv, "s-sw", "ace_swarm_wait", map[string]any{"run_id": "sw-active", "timeout_sec": 5})
		if res.IsError {
			t.Fatalf("ace_swarm_wait(%s) failed: %s", active, res.Content[0].Text)
		}
		assertActive(t, "ace_swarm_wait "+active, res.Content[0].Text)
	}
	sc.waitResp = &mcp.SwarmRunInfo{Status: "completed", Members: []mcp.SwarmMemberInfo{}}
	termWait := callMCPToolRPC(t, srv, "s-sw", "ace_swarm_wait", map[string]any{"run_id": "sw-done", "timeout_sec": 5})
	if termWait.IsError {
		t.Fatalf("ace_swarm_wait(completed) failed: %s", termWait.Content[0].Text)
	}
	assertOmitted(t, "ace_swarm_wait completed", termWait.Content[0].Text)

	// ace_swarm_start with wait=true annotates still-active runs and omits the fields for terminal runs.
	sc.startResp = &mcp.SwarmRunInfo{ID: "sw-start-active", Status: "running", Members: []mcp.SwarmMemberInfo{}}
	startActive := callMCPToolRPC(t, srv, "s-sw", "ace_swarm_start", map[string]any{"goal": "active swarm", "wait": true})
	if startActive.IsError || !sc.lastStart.Wait {
		t.Fatalf("ace_swarm_start(wait=true, running) = wait=%v res=%+v", sc.lastStart.Wait, startActive)
	}
	assertActive(t, "ace_swarm_start wait=true running", startActive.Content[0].Text)

	sc.startResp = &mcp.SwarmRunInfo{ID: "sw-start-done", Status: "completed", Members: []mcp.SwarmMemberInfo{}}
	startDone := callMCPToolRPC(t, srv, "s-sw", "ace_swarm_start", map[string]any{"goal": "done swarm", "wait": true})
	if startDone.IsError {
		t.Fatalf("ace_swarm_start(wait=true, completed) failed: %s", startDone.Content[0].Text)
	}
	assertOmitted(t, "ace_swarm_start wait=true completed", startDone.Content[0].Text)

	// wait=false never annotates even when the started swarm run is still active.
	sc.startResp = &mcp.SwarmRunInfo{ID: "sw-start-bg", Status: "running", Members: []mcp.SwarmMemberInfo{}}
	startBG := callMCPToolRPC(t, srv, "s-sw", "ace_swarm_start", map[string]any{"goal": "background swarm", "wait": false})
	if startBG.IsError || sc.lastStart.Wait {
		t.Fatalf("ace_swarm_start(wait=false) = wait=%v res=%+v", sc.lastStart.Wait, startBG)
	}
	assertOmitted(t, "ace_swarm_start wait=false running", startBG.Content[0].Text)
}
