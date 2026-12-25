package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

type stubExec struct {
	out string
}

func (se *stubExec) SubmitOrRun(_ context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	if se.out != "" {
		return mcp.ExecResult{Status: "passed", ExitCode: 0, Output: se.out}, nil
	}
	return mcp.ExecResult{Status: "passed", ExitCode: 0, Output: "ran:" + req.Cmd}, nil
}

type recordingPub struct {
	events []mcp.EventNotification
}

func (rp *recordingPub) Publish(ev mcp.EventNotification) {
	rp.events = append(rp.events, ev)
}

func setupMCPFixture(t *testing.T, prof config.ModelBehaviorProfile, projectless bool, execSub mcp.ExecSubmitter) (*mcp.Server, *db.Store, *blobs.Store, string, string, string) {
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
	srv := mcp.NewServer(store, blobStore, broker, mcp.WithExecSubmitter(execSub), mcp.WithEventPublisher(&recordingPub{}))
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

	wantMin := []string{"ace_edit", "ace_exec", "ace_read", "ace_request_handoff", "ace_shell"}
	wantStd := []string{"ace_edit", "ace_exec", "ace_fact_append", "ace_read", "ace_request_handoff", "ace_shell"}
	wantROMin := []string{"ace_exec", "ace_read", "ace_request_handoff", "ace_shell"}
	wantROStd := []string{"ace_exec", "ace_fact_append", "ace_read", "ace_request_handoff", "ace_shell"}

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

	// 2. Per-session IPC bearer token authentication.
	srv, store, _, sid, tokA, wt := setupMCPFixture(t, minProf, false, &stubExec{})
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
	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	authCases := []struct {
		name   string
		auth   string
		sid    string
		wantSt int
	}{
		{"missing_token", "", sid, http.StatusUnauthorized},
		{"wrong_token", "Bearer deadbeef", sid, http.StatusForbidden},
		{"cross_session_token", "Bearer " + tokB, sid, http.StatusForbidden},
		{"valid_token", "Bearer " + tokA, sid, http.StatusOK},
	}
	for _, tc := range authCases {
		t.Run("auth/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://unix/internal/ipc/mcp", bytes.NewBufferString(rpcBody))
			req.Header.Set("X-Ace-Session-ID", tc.sid)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantSt {
				t.Fatalf("status=%d, want %d (body=%s)", rec.Code, tc.wantSt, rec.Body.String())
			}
		})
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
	readRes := callMCPTool(t, srv, sid, "ace_read", map[string]string{"path": "f1.txt", "mode": "hashline"})
	if readRes.IsError {
		t.Fatalf("ace_read failed: %s", readRes.Content[0].Text)
	}
	wantHash := "1:" + edit.Hash4("orig") + "| orig\n"
	if readRes.Content[0].Text != wantHash {
		t.Fatalf("hashline ace_read got %q, want %q", readRes.Content[0].Text, wantHash)
	}

	// 4. require_plan_above_files = 3: File 1 & File 2 ok, File 3 rejected (0 bytes changed) until RecordPlan.
	origRef := "1:" + edit.Hash4("orig")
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
		"verify_probe":  map[string]any{"cmd": "sudo rm -rf /"},
		"quick_replies": baseReplies,
	}); !r.IsError {
		t.Fatal("expected mutating verify_probe rejected by Check #1")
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
		"verify_probe":  map[string]any{"cmd": "git status --short"},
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

	srv, store, blobStore, sid, _, _ := setupMCPFixture(t, prof, false, &stubExec{out: fullOutput})
	res := callMCPTool(t, srv, sid, "ace_exec", map[string]string{"cmd": "emit-large"})
	if res.IsError {
		t.Fatalf("ace_exec failed: %s", res.Content[0].Text)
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
}
