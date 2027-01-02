package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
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

func initPhase3TestConfigDir(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	var out bytes.Buffer
	if err := cmdInit([]string{"--config-dir", cfgDir, "--data-dir", dataDir}, &out); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	return cfgDir
}

func writePhase3ValidRecipe(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir recipes dir: %v", err)
	}
	content := `name = "` + name + `"
description = "Phase 3 test recipe"
plan_swarm_preset = "plan"
max_peer_round_trips = 2
required_macros = ["gate:lint"]
required_gates = ["unit"]

[params.pkg]
description = "Package path"
required = true
pattern = '^\./[a-z0-9/_.-]+$'

[params.label]
description = "Optional label"
default = "core"
pattern = '^[a-z0-9_-]+$'

[[nodes]]
id = "w1-impl"
title = "Implement {{label}}"
kind = "agent"
prompt_spec = "Implement changes in {{pkg}} for {{label}}."

[[nodes]]
id = "w2-test"
title = "Verify {{label}}"
kind = "exec"
argv = ["go", "test", "-count=1", "{{pkg}}"]
depends_on = ["w1-impl"]
backend = "local"
lock_class = "light"
`
	p := filepath.Join(dir, name+".toml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write recipe %s: %v", p, err)
	}
	return p
}

func TestPhase3CheckConfigRecipesDirAndAdjacentProjectRecipes(t *testing.T) {
	cfgDir := initPhase3TestConfigDir(t)
	root := contractRepoRoot(t)

	// 1. Valid explicit --recipes-dir passes with exit 0.
	validDir := filepath.Join(t.TempDir(), "recipes")
	writePhase3ValidRecipe(t, validDir, "release-check")
	var stdout, stderr bytes.Buffer
	code := run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--recipes-dir", validDir}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check-config valid --recipes-dir exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "1 recipe(s)") {
		t.Fatalf("expected 1 recipe(s) in check-config stdout, got: %s", stdout.String())
	}

	// 2. Adjacent .ace/recipes/*.toml next to --project-toml is auto-validated.
	repoDir := t.TempDir()
	aceDir := filepath.Join(repoDir, ".ace")
	if err := os.MkdirAll(filepath.Join(aceDir, "recipes"), 0o755); err != nil {
		t.Fatalf("mkdir .ace/recipes: %v", err)
	}
	projTOML := filepath.Join(aceDir, "project.toml")
	if err := os.WriteFile(projTOML, []byte("worktree_include = []\n"), 0o600); err != nil {
		t.Fatalf("write project.toml: %v", err)
	}
	writePhase3ValidRecipe(t, filepath.Join(aceDir, "recipes"), "repo-ci")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--project-toml", projTOML}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check-config valid adjacent recipes exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "1 recipe(s)") {
		t.Fatalf("expected 1 adjacent recipe(s) in stdout, got: %s", stdout.String())
	}

	// 3. Invalid recipes (bad-unicode, bad-cycle, bad-exec-shell-param) fail closed with exit 1.
	badFixtures := []struct {
		file    string
		wantSub string
	}{
		{"bad-unicode-recipe.toml", "invisible"},
		{"bad-cycle-recipe.toml", "cycle"},
		{"bad-exec-shell-param-recipe.toml", "exec"},
	}
	for _, tc := range badFixtures {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, "tests", "config-invalid", tc.file))
			if err != nil {
				t.Fatalf("read fixture %s: %v", tc.file, err)
			}
			badDir := filepath.Join(t.TempDir(), "bad-recipes")
			if err := os.MkdirAll(badDir, 0o755); err != nil {
				t.Fatalf("mkdir bad-recipes: %v", err)
			}
			if err := os.WriteFile(filepath.Join(badDir, tc.file), raw, 0o600); err != nil {
				t.Fatalf("write fixture copy: %v", err)
			}
			var out, errOut bytes.Buffer
			gotCode := run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--recipes-dir", badDir}, nil, &out, &errOut)
			if gotCode != 1 {
				t.Fatalf("check-config %s exit=%d want 1 (stdout=%s stderr=%s)", tc.file, gotCode, out.String(), errOut.String())
			}
			if !strings.Contains(strings.ToLower(errOut.String()), tc.wantSub) {
				t.Fatalf("check-config %s stderr = %q, want substring %q", tc.file, errOut.String(), tc.wantSub)
			}
		})
	}

	// 4. Invalid adjacent .ace/recipes next to --project-toml also fails closed with exit 1.
	badAdjRaw, err := os.ReadFile(filepath.Join(root, "tests", "config-invalid", "bad-cycle-recipe.toml"))
	if err != nil {
		t.Fatalf("read bad-cycle fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(aceDir, "recipes", "bad-cycle.toml"), badAdjRaw, 0o600); err != nil {
		t.Fatalf("write adjacent bad recipe: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--project-toml", projTOML}, nil, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("check-config invalid adjacent recipe exit=%d want 1", code)
	}

	// 5. Missing explicit --recipes-dir and symlinked --recipes-dir fail closed with exit 1.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	stdout.Reset()
	stderr.Reset()
	if c := run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--recipes-dir", missingDir}, nil, &stdout, &stderr); c != 1 {
		t.Fatalf("check-config missing --recipes-dir exit=%d want 1", c)
	}
	symDir := filepath.Join(t.TempDir(), "sym-recipes")
	if serr := os.Symlink(validDir, symDir); serr != nil {
		t.Fatalf("symlink recipes dir: %v", serr)
	}
	stdout.Reset()
	stderr.Reset()
	if c := run([]string{"ace-lab", "check-config", "--config-dir", cfgDir, "--recipes-dir", symDir}, nil, &stdout, &stderr); c != 1 {
		t.Fatalf("check-config symlink --recipes-dir exit=%d want 1", c)
	}
}

func TestPhase3CtlFlowRunRecipeExplainAndHeadlessSubmit(t *testing.T) {
	recipesDir := filepath.Join(t.TempDir(), "recipes")
	writePhase3ValidRecipe(t, recipesDir, "ci-smoke")

	var httpHits atomic.Int64
	var gotAuth, gotMethod, gotPath string
	var gotBody map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, rerr := io.ReadAll(r.Body)
		if rerr != nil {
			http.Error(w, rerr.Error(), http.StatusInternalServerError)
			return
		}
		if jerr := json.Unmarshal(raw, &gotBody); jerr != nil {
			http.Error(w, jerr.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if _, werr := w.Write([]byte(`{"id":"flow-01","status":"queued"}`)); werr != nil {
			return
		}
	}))
	defer ts.Close()

	// 1. --explain --json is deterministic, 0-ACP, 0 HTTP calls, and does not read token files (S9).
	runExplain := func(extra ...string) string {
		var out, errOut bytes.Buffer
		args := append([]string{
			"ace-ctl", "flow", "run",
			"--recipe", "ci-smoke",
			"--recipes-dir", recipesDir,
			"--param", "pkg=./internal/config",
			"--param", "label=smoke",
			"--explain",
			"--addr", ts.URL,
			"--token-file", filepath.Join(t.TempDir(), "must-not-be-read.token"),
		}, extra...)
		if code := run(args, nil, &out, &errOut); code != 0 {
			t.Fatalf("explain args=%v exit=%d stderr=%s", extra, code, errOut.String())
		}
		return out.String()
	}
	json1 := runExplain("--json")
	json2 := runExplain("--json")
	if json1 != json2 {
		t.Fatalf("--explain --json not deterministic:\n1: %s\n2: %s", json1, json2)
	}
	var plan config.RecipeExecutionPlan
	if err := json.Unmarshal([]byte(json1), &plan); err != nil {
		t.Fatalf("unmarshal explain JSON: %v", err)
	}
	if plan.RecipeName != "ci-smoke" || len(plan.Waves) != 2 || plan.ResolvedParams["pkg"] != "./internal/config" || plan.ResolvedParams["label"] != "smoke" {
		t.Fatalf("unexpected explain plan: %+v", plan)
	}
	if got := httpHits.Load(); got != 0 {
		t.Fatalf("S9: --explain --json made %d HTTP calls, want 0", got)
	}

	// 2. --explain text is deterministic and makes 0 HTTP calls (S9).
	text1 := runExplain()
	text2 := runExplain()
	if text1 != text2 {
		t.Fatalf("--explain text not deterministic")
	}
	for _, want := range []string{"Recipe: ci-smoke", "Wave 1:", "Wave 2:", "w1-impl", "w2-test", "go test -count=1 ./internal/config"} {
		if !strings.Contains(text1, want) {
			t.Fatalf("--explain text missing %q:\n%s", want, text1)
		}
	}
	if got := httpHits.Load(); got != 0 {
		t.Fatalf("S9: --explain text made %d HTTP calls, want 0", got)
	}

	// 3. Negative paths fail closed with 0 HTTP calls (S9): traversal, symlink, missing param, bad regex.
	symTarget := filepath.Join(t.TempDir(), "outside.toml")
	if err := os.WriteFile(symTarget, []byte(`name = "evil"`), 0o600); err != nil {
		t.Fatalf("write outside.toml: %v", err)
	}
	if err := os.Symlink(symTarget, filepath.Join(recipesDir, "evil.toml")); err != nil {
		t.Fatalf("symlink evil.toml: %v", err)
	}
	badCases := [][]string{
		{"ace-ctl", "flow", "run", "--recipe", "../escape", "--recipes-dir", recipesDir, "--addr", ts.URL},
		{"ace-ctl", "flow", "run", "--recipe", "evil", "--recipes-dir", recipesDir, "--addr", ts.URL},
		{"ace-ctl", "flow", "run", "--recipe", "ci-smoke", "--recipes-dir", recipesDir, "--explain", "--addr", ts.URL},
		{"ace-ctl", "flow", "run", "--recipe", "ci-smoke", "--recipes-dir", recipesDir, "--param", "pkg=INVALID!", "--explain", "--addr", ts.URL},
		{"ace-ctl", "flow", "run", "--recipe", "ci-smoke", "--recipes-dir", recipesDir, "--param", "noequals", "--explain", "--addr", ts.URL},
	}
	for _, args := range badCases {
		var out, errOut bytes.Buffer
		if code := run(args, nil, &out, &errOut); code == 0 {
			t.Fatalf("expected failure for args=%v, got exit 0 stdout=%s", args, out.String())
		}
	}
	if got := httpHits.Load(); got != 0 {
		t.Fatalf("S9: rejected recipe invocations made %d HTTP calls, want 0", got)
	}

	// 4. Headless submission without --explain posts materialized Flow DAG to POST /api/v1/flows.
	tokPath := filepath.Join(t.TempDir(), "ctl.token")
	if err := os.WriteFile(tokPath, []byte("phase3-bearer-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	var out, errOut bytes.Buffer
	code := run([]string{
		"ace-ctl", "flow", "run",
		"--recipe", "ci-smoke",
		"--recipes-dir", recipesDir,
		"--param", "pkg=./internal/config",
		"--project", "proj-ci",
		"--addr", ts.URL,
		"--token-file", tokPath,
	}, nil, &out, &errOut)
	if code != 0 {
		t.Fatalf("headless submit exit=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if got := httpHits.Load(); got != 1 {
		t.Fatalf("headless submit HTTP hits = %d, want 1", got)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/flows" {
		t.Fatalf("unexpected request %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer phase3-bearer-token" {
		t.Fatalf("Authorization = %q, want Bearer phase3-bearer-token", gotAuth)
	}
	if gotBody["title"] != "ci-smoke" || gotBody["primary_project_id"] != "proj-ci" || gotBody["start"] != true || gotBody["max_peer_round_trips"] != float64(2) {
		t.Fatalf("unexpected top-level flow payload: %+v", gotBody)
	}
	nodes, _ := gotBody["nodes"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 materialized nodes, got %+v", gotBody["nodes"])
	}
	n1, _ := nodes[1].(map[string]any)
	argv, _ := n1["argv"].([]any)
	if len(argv) != 4 || argv[3] != "./internal/config" {
		t.Fatalf("expected substituted argv in wave-2 exec node, got %+v", n1)
	}
}

func TestPhase3PeerMailboxAdapterWiringAndAuthZ(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})

	bus := notify.NewEventBus(64)
	flowEngine, err := flow.NewFlowEngine(store, flow.WithEventBus(bus))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := flowEngine.CreateRun(ctx, flow.RunSpec{
		Title: "peer-wiring",
		Nodes: []flow.NodeSpec{
			{ID: "w1", Kind: flow.NodeKindAgent, Title: "Worker 1", PromptSpec: "work 1"},
			{ID: "w2", Kind: flow.NodeKindAgent, Title: "Worker 2", PromptSpec: "work 2"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	insertSess := func(sid string, flowRunID, flowNodeID *string, source string) {
		t.Helper()
		if _, ierr := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions(
				id, primary_project_id, linked_project_ids, active_flow_run_id, flow_node_id,
				title, source, task_kind, mode, unattended_mode,
				worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
				attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
			) VALUES (?, NULL, '[]', ?, ?, ?, ?, 'general', 'act', 0, ?, 'implementer', 'eng', 'mod', 'medium', 'prof', 'running', 1, 0, 0, 100);`,
			sid, flowRunID, flowNodeID, sid, source, dir,
		); ierr != nil {
			t.Fatalf("insert session %s: %v", sid, ierr)
		}
	}
	n1, n2 := "w1", "w2"
	insertSess("sess-w1", &rv.ID, &n1, "flow")
	insertSess("sess-w2", &rv.ID, &n2, "flow")
	insertSess("sess-chat", nil, nil, "chat")
	if _, uerr := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET worker_session_id = ? WHERE run_id = ? AND id = 'w1';`, "sess-w1", rv.ID); uerr != nil {
		t.Fatalf("bind w1 worker_session_id: %v", uerr)
	}
	if _, uerr := store.Writer().ExecContext(ctx, `UPDATE flow_nodes SET worker_session_id = ? WHERE run_id = ? AND id = 'w2';`, "sess-w2", rv.ID); uerr != nil {
		t.Fatalf("bind w2 worker_session_id: %v", uerr)
	}

	mcpSrv := mcp.NewServer(store, blobStore, policy.NewBroker(&config.DaemonConfig{}))
	if perr := mcpSrv.SetPeerMailboxProvider(&daemonPeerMailboxAdapter{engine: flowEngine}); perr != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", perr)
	}
	stdProf := config.ModelBehaviorProfile{
		ProfileID:    "test-std",
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
	}
	countMailboxRows := func() int {
		t.Helper()
		var cnt int
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_mailbox_messages;`).Scan(&cnt); qerr != nil {
			t.Fatalf("count flow_mailbox_messages: %v", qerr)
		}
		return cnt
	}

	if rerr := mcpSrv.RegisterSession("sess-chat", "tok-chat", &mcp.SessionState{
		Policy:      policy.SessionContext{SessionID: "sess-chat", WorktreePath: dir, Mode: "act"},
		Profile:     stdProf,
		Interactive: true,
	}); rerr != nil {
		t.Fatalf("RegisterSession chat: %v", rerr)
	}
	if rerr := mcpSrv.RegisterSession("sess-w1-spoof", "tok-spoof", &mcp.SessionState{
		Policy:       policy.SessionContext{SessionID: "sess-w1", WorktreePath: dir, Mode: "act"},
		Profile:      stdProf,
		IsFlowWorker: true,
		FlowRunID:    rv.ID,
		FlowNodeID:   "w2",
	}); rerr != nil {
		t.Fatalf("RegisterSession spoof: %v", rerr)
	}
	if rerr := mcpSrv.RegisterSession("sess-w1", "tok-w1", &mcp.SessionState{
		Policy:       policy.SessionContext{SessionID: "sess-w1", WorktreePath: dir, Mode: "act"},
		Profile:      stdProf,
		IsFlowWorker: true,
		FlowRunID:    rv.ID,
		FlowNodeID:   "w1",
	}); rerr != nil {
		t.Fatalf("RegisterSession w1: %v", rerr)
	}
	if rerr := mcpSrv.RegisterSession("sess-w2", "tok-w2", &mcp.SessionState{
		Policy:       policy.SessionContext{SessionID: "sess-w2", WorktreePath: dir, Mode: "act"},
		Profile:      stdProf,
		IsFlowWorker: true,
		FlowRunID:    rv.ID,
		FlowNodeID:   "w2",
	}); rerr != nil {
		t.Fatalf("RegisterSession w2: %v", rerr)
	}

	callPeerTool := func(sid, tok, tool string, rawArgs string) (string, bool) {
		t.Helper()
		res, cerr := mcpSrv.CallToolInProcess(ctx, sid, tok, tool, json.RawMessage(rawArgs))
		if cerr != nil {
			t.Fatalf("CallToolInProcess(%s, %s): %v", sid, tool, cerr)
		}
		text := ""
		if len(res.Content) > 0 {
			text = res.Content[0].Text
		}
		return text, res.IsError
	}

	// 1. Non-flow-worker rejected with 0 DB rows (S9).
	if res, isErr := callPeerTool("sess-chat", "tok-chat", "ace_peer_send", `{"to_node_id":"w2","body":"hello"}`); !isErr {
		t.Fatalf("non-flow-worker ace_peer_send succeeded: %s", res)
	}
	if res, isErr := callPeerTool("sess-chat", "tok-chat", "ace_peer_inbox", `{}`); !isErr {
		t.Fatalf("non-flow-worker ace_peer_inbox succeeded: %s", res)
	}
	// 2. Spoofed node identity rejected with 0 DB rows (S9).
	if res, isErr := callPeerTool("sess-w1-spoof", "tok-spoof", "ace_peer_send", `{"to_node_id":"w1","body":"spoof"}`); !isErr {
		t.Fatalf("spoofed ace_peer_send succeeded: %s", res)
	}
	if got := countMailboxRows(); got != 0 {
		t.Fatalf("S9: rejected peer mailbox calls persisted %d rows, want 0", got)
	}

	// 3. Authenticated flow worker w1 sends to w2; secret is scrubbed and delivered to w2 inbox.
	rawSecret := "ghp_1234567890abcdefghijklmnopqrstuvwxyz"
	sendRes, isErr := callPeerTool("sess-w1", "tok-w1", "ace_peer_send", `{"to_node_id":"w2","verdict":"GO","body":"checked token `+rawSecret+` ok"}`)
	if isErr {
		t.Fatalf("w1 ace_peer_send failed: %s", sendRes)
	}
	var sent db.PeerMailboxMessage
	if jerr := json.Unmarshal([]byte(sendRes), &sent); jerr != nil {
		t.Fatalf("unmarshal sent msg: %v", jerr)
	}
	if sent.FromNodeID != "w1" || sent.ToNodeID != "w2" || sent.Verdict != "GO" || sent.RoundTrip != 1 {
		t.Fatalf("unexpected sent msg: %+v", sent)
	}
	if strings.Contains(sent.Body, rawSecret) {
		t.Fatalf("raw secret leaked in persisted mailbox body: %q", sent.Body)
	}
	if got := countMailboxRows(); got != 1 {
		t.Fatalf("mailbox row count = %d, want 1", got)
	}

	inboxRes, isErr := callPeerTool("sess-w2", "tok-w2", "ace_peer_inbox", `{}`)
	if isErr {
		t.Fatalf("w2 ace_peer_inbox failed: %s", inboxRes)
	}
	var inbox mcp.PeerInboxResponse
	if jerr := json.Unmarshal([]byte(inboxRes), &inbox); jerr != nil {
		t.Fatalf("unmarshal inbox: %v", jerr)
	}
	if len(inbox.Messages) != 1 || inbox.Messages[0].ID != sent.ID || inbox.NextSinceID != sent.ID {
		t.Fatalf("unexpected inbox response: %+v", inbox)
	}
}

func TestPhase3DaemonWebhookProvidersAndSecretProtection(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	secDir := filepath.Join(tmp, "secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	forgejoSec := filepath.Join(secDir, "forgejo.hmac")
	githubSec := filepath.Join(secDir, "github.hmac")
	gitlabSec := filepath.Join(secDir, "gitlab.tok")
	genericSec := filepath.Join(secDir, "generic.hmac")
	for _, kv := range []struct{ path, val string }{
		{forgejoSec, "forgejo-secret-v1"},
		{githubSec, "github-secret-v1"},
		{gitlabSec, "gitlab-token-v1"},
		{genericSec, "generic-secret-v1"},
	} {
		if err := os.WriteFile(kv.path, []byte(kv.val+"\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", kv.path, err)
		}
	}

	// 1. Partial config registers only configured providers (plus pre-registered forgejo).
	partialProviders := buildDaemonWebhookProviders(config.DaemonConfig{
		GitHubWebhookSecretFile: githubSec,
	})
	if _, ok := partialProviders["github"]; !ok {
		t.Fatal("expected github provider to be registered")
	}
	if _, ok := partialProviders["gitlab"]; ok {
		t.Fatal("expected unconfigured gitlab provider to be omitted")
	}
	if _, ok := partialProviders["generic"]; ok {
		t.Fatal("expected unconfigured generic provider to be omitted")
	}

	// 2. Full config registers github, gitlab, and generic alongside forgejo on server.New.
	unavailBackend := "seatbelt"
	if runtime.GOOS == "darwin" {
		unavailBackend = "bwrap"
	}
	failClosed := true
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:                  filepath.Join(tmp, "data"),
			RuntimeDir:               filepath.Join(tmp, "run"),
			KnowledgeDir:             filepath.Join(tmp, "knowledge"),
			ForgejoWebhookSecretFile: forgejoSec,
			GitHubWebhookSecretFile:  githubSec,
			GitLabWebhookSecretFile:  gitlabSec,
			GenericWebhookSecretFile: genericSec,
			Execution: config.ExecutionConfig{
				LightConcurrency: 2,
				HeavyConcurrency: 1,
				Sandbox: config.SandboxConfig{
					Mode:              "workspace_write",
					Backend:           unavailBackend,
					FailIfUnavailable: &failClosed,
				},
			},
		},
	}

	blobStore, err := blobs.NewStore(filepath.Join(bundle.Daemon.DataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(bundle.Daemon.DataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	bus := notify.NewEventBus(64)
	outbox, err := notify.NewOutboxWorker(store, nil)
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	cfgDir := filepath.Join(tmp, "cfg")
	stack, err := buildExecutionStack(bundle, cfgDir, store, blobStore, bus)
	if err != nil {
		t.Fatalf("buildExecutionStack: %v", err)
	}
	t.Cleanup(func() {
		if cerr := stack.Close(); cerr != nil {
			t.Errorf("stack.Close: %v", cerr)
		}
		stack.acpMgr.Shutdown(context.Background())
	})

	// Verify sandbox policy and Policy Broker deny all 4 webhook secret files.
	sbPol := buildDefaultSandboxPolicy(bundle, cfgDir, nil)
	if sbPol == nil {
		t.Fatal("buildDefaultSandboxPolicy returned nil")
	}
	wtDir := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	pctx := policy.SessionContext{SessionID: "wh-sec-test", WorktreePath: wtDir, Mode: "act"}
	for _, secFile := range []string{forgejoSec, githubSec, gitlabSec, genericSec} {
		if !slices.Contains(sbPol.DeniedReadPaths, filepath.Clean(secFile)) {
			t.Fatalf("SandboxPolicy.DeniedReadPaths missing %q: %v", secFile, sbPol.DeniedReadPaths)
		}
		if perr := stack.broker.CheckPathAccess(pctx, secFile, policy.AccessRead); !errors.Is(perr, policy.ErrPolicyDenied) {
			t.Fatalf("Policy Broker allowed read of %q: %v", secFile, perr)
		}
	}

	srv, err := server.New(server.Options{
		Bundle:           bundle,
		ConfigDir:        cfgDir,
		Store:            store,
		Blobs:            blobStore,
		Policy:           stack.broker,
		Bus:              bus,
		Outbox:           outbox,
		Quota:            stack.quotaGuard,
		MCP:              stack.mcpSrv,
		ACP:              stack.acpMgr,
		Backend:          stack.execRouter,
		WebhookProviders: buildDaemonWebhookProviders(bundle.Daemon),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		if serr := srv.Shutdown(context.Background()); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(provider, body string, headers map[string]string) int {
		t.Helper()
		req, rerr := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/webhooks/"+provider, strings.NewReader(body))
		if rerr != nil {
			t.Fatalf("new request: %v", rerr)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, derr := ts.Client().Do(req)
		if derr != nil {
			t.Fatalf("post webhook %s: %v", provider, derr)
		}
		_, rerr = io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close %s: %v %v", provider, rerr, cerr)
		}
		return resp.StatusCode
	}

	ghBody := `{"action":"completed","repository":{"full_name":"org/repo"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"abc123","head_branch":"main"}}`
	if sc := post("github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-GitHub-Delivery":   "gh-del-1",
		"X-Hub-Signature-256": notify.ComputeHMACSignature([]byte("github-secret-v1"), []byte(ghBody)),
	}); sc != http.StatusAccepted {
		t.Fatalf("POST /api/v1/webhooks/github status=%d want 202", sc)
	}
	if sc := post("github", ghBody, map[string]string{
		"X-GitHub-Event":      "workflow_run",
		"X-GitHub-Delivery":   "gh-del-bad",
		"X-Hub-Signature-256": "sha256=0000",
	}); sc != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/webhooks/github bad sig status=%d want 401", sc)
	}

	glBody := `{"object_kind":"pipeline","project":{"path_with_namespace":"grp/app"},"object_attributes":{"id":42,"ref":"main","sha":"def456","status":"failed"}}`
	if sc := post("gitlab", glBody, map[string]string{
		"X-Gitlab-Event":      "Pipeline Hook",
		"X-Gitlab-Event-UUID": "gl-del-1",
		"X-Gitlab-Token":      "gitlab-token-v1",
	}); sc != http.StatusAccepted {
		t.Fatalf("POST /api/v1/webhooks/gitlab status=%d want 202", sc)
	}

	genBody := `{"repo":"svc/api","workflow":"nightly","status":"failure","commit_sha":"999aaa","summary":"nightly failed"}`
	if sc := post("generic", genBody, map[string]string{
		"X-Ace-Event":         "alert",
		"X-Ace-Delivery":      "gen-del-1",
		"X-Ace-Signature-256": notify.ComputeHMACSignature([]byte("generic-secret-v1"), []byte(genBody)),
	}); sc != http.StatusAccepted {
		t.Fatalf("POST /api/v1/webhooks/generic status=%d want 202", sc)
	}

	if sc := post("unknown", `{}`, nil); sc != http.StatusNotFound {
		t.Fatalf("POST /api/v1/webhooks/unknown status=%d want 404", sc)
	}
}

func TestPhase3ResolveRecipePathDotSlashAndRoot(t *testing.T) {
	// Positive cases: ".", "./", "/", and normal directory must all resolve cleanly.
	tmpDir := t.TempDir()
	goodCases := []struct {
		dir  string
		name string
		want string
	}{
		{dir: ".", name: "demo", want: "demo.toml"},
		{dir: "./", name: "demo", want: "demo.toml"},
		{dir: "/", name: "demo", want: string(filepath.Separator) + "demo.toml"},
		{dir: tmpDir, name: "demo", want: filepath.Join(tmpDir, "demo.toml")},
	}
	for _, tc := range goodCases {
		got, err := resolveRecipePath(tc.dir, tc.name)
		if err != nil {
			t.Fatalf("resolveRecipePath(%q, %q) unexpected err: %v", tc.dir, tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("resolveRecipePath(%q, %q) = %q, want %q", tc.dir, tc.name, got, tc.want)
		}
	}

	// Negative cases: traversal names, empty/whitespace dirs, and symlinked dirs fail closed.
	symDir := filepath.Join(t.TempDir(), "sym-recipes")
	if err := os.Symlink(tmpDir, symDir); err != nil {
		t.Fatalf("symlink recipes dir: %v", err)
	}
	badCases := []struct {
		dir  string
		name string
	}{
		{dir: ".", name: "../escape"},
		{dir: "./", name: "sub/demo"},
		{dir: "/", name: ".."},
		{dir: tmpDir, name: "."},
		{dir: tmpDir, name: ""},
		{dir: tmpDir, name: "/etc/passwd"},
		{dir: "", name: "demo"},
		{dir: "   ", name: "demo"},
		{dir: symDir, name: "demo"},
		{dir: filepath.Join(tmpDir, "missing"), name: "demo"},
	}
	for _, tc := range badCases {
		if got, err := resolveRecipePath(tc.dir, tc.name); err == nil {
			t.Fatalf("resolveRecipePath(%q, %q) = %q, want error", tc.dir, tc.name, got)
		}
	}
}

func TestPhase3BuildRecipeFlowPayloadMaxPeerRoundTripsAndNodeKeys(t *testing.T) {
	// Parse flowNodeReqSpec JSON tags directly from internal/server/routes_flows.go (independent oracle).
	root := contractRepoRoot(t)
	routesPath := filepath.Join(root, "internal", "server", "routes_flows.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, routesPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", routesPath, err)
	}
	allowedNodeKeys := make(map[string]bool)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "flowNodeReqSpec" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			for _, field := range st.Fields.List {
				if field.Tag == nil {
					continue
				}
				rawTag := strings.Trim(field.Tag.Value, "`")
				jtag := reflect.StructTag(rawTag).Get("json")
				key := strings.Split(jtag, ",")[0]
				if key != "" && key != "-" {
					allowedNodeKeys[key] = true
				}
			}
		}
	}
	if len(allowedNodeKeys) == 0 {
		t.Fatalf("failed to extract flowNodeReqSpec JSON tags from %s", routesPath)
	}

	planWithCap := &config.RecipeExecutionPlan{
		RecipeName:        "capped-recipe",
		MaxPeerRoundTrips: 5,
		Waves: [][]config.RecipeNodeSpec{
			{
				{
					ID:         "n1",
					Title:      "Agent node",
					Kind:       "agent",
					PromptSpec: "Do work",
					Engine:     "eng-a",
					Model:      "mod-a",
					Effort:     "high",
					Backend:    "default",
					LockClass:  "light",
				},
			},
			{
				{
					ID:        "n2",
					Title:     "Exec node",
					Kind:      "exec",
					Argv:      []string{"go", "test", "./..."},
					DependsOn: []string{"n1"},
					Backend:   "local",
					LockClass: "heavy",
				},
			},
		},
		Edges: []config.RecipeEdgeSpec{{From: "n1", To: "n2"}},
	}

	payload := buildRecipeFlowPayload(planWithCap, "proj-1")
	if got, ok := payload["max_peer_round_trips"]; !ok || got != 5 {
		t.Fatalf("buildRecipeFlowPayload(MaxPeerRoundTrips=5) max_peer_round_trips = (%v, %v), want (5, true)", got, ok)
	}
	if payload["primary_project_id"] != "proj-1" {
		t.Fatalf("primary_project_id = %v, want proj-1", payload["primary_project_id"])
	}
	nodes, ok := payload["nodes"].([]map[string]any)
	if !ok || len(nodes) != 2 {
		t.Fatalf("unexpected nodes slice: %#v", payload["nodes"])
	}
	for i, nodeObj := range nodes {
		for k := range nodeObj {
			if !allowedNodeKeys[k] {
				t.Fatalf("buildRecipeFlowPayload node[%d] emitted key %q not present in flowNodeReqSpec JSON tags %v", i, k, allowedNodeKeys)
			}
		}
	}

	// Zero MaxPeerRoundTrips must omit max_peer_round_trips cleanly.
	planDefault := &config.RecipeExecutionPlan{
		RecipeName:        "default-recipe",
		MaxPeerRoundTrips: 0,
		Waves: [][]config.RecipeNodeSpec{
			{{ID: "n1", Title: "Agent", Kind: "agent", PromptSpec: "work"}},
		},
	}
	payloadZero := buildRecipeFlowPayload(planDefault, "")
	if val, exists := payloadZero["max_peer_round_trips"]; exists {
		t.Fatalf("buildRecipeFlowPayload(MaxPeerRoundTrips=0) unexpectedly included max_peer_round_trips=%v", val)
	}
	if val, exists := payloadZero["primary_project_id"]; exists {
		t.Fatalf("buildRecipeFlowPayload(empty projectID) unexpectedly included primary_project_id=%v", val)
	}
}

type phase3BeforeTurnStubDriver struct {
	onPrompt func(ctx context.Context) error
	prompts  atomic.Int64
}

func (d *phase3BeforeTurnStubDriver) PID() int            { return 0 }
func (d *phase3BeforeTurnStubDriver) LastUsed() time.Time { return time.Now() }
func (d *phase3BeforeTurnStubDriver) Touch()              {}
func (d *phase3BeforeTurnStubDriver) Close()              {}
func (d *phase3BeforeTurnStubDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "phase3-bt-acp-1", nil
}
func (d *phase3BeforeTurnStubDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *phase3BeforeTurnStubDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *phase3BeforeTurnStubDriver) Prompt(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	d.prompts.Add(1)
	if d.onPrompt != nil {
		if err := d.onPrompt(ctx); err != nil {
			return acp.SessionPromptResult{}, err
		}
	}
	return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (d *phase3BeforeTurnStubDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *phase3BeforeTurnStubDriver) CancelSession(string) error { return nil }

func TestPhase3DaemonFlowAgentRunnerBeforeTurnPersistsWorkerSessionIDBeforeTurn(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	configDir := filepath.Join(homeDir, ".config", "ace-lab")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	wtDir := filepath.Join(tmp, "wt")
	for _, d := range []string{homeDir, configDir, dataDir, runDir, wtDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	bus := notify.NewEventBus(64)
	flowEngine, err := flow.NewFlowEngine(store, flow.WithEventBus(bus))
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	rv, err := flowEngine.CreateRun(ctx, flow.RunSpec{
		Title: "before-turn-wiring",
		Nodes: []flow.NodeSpec{
			{ID: "w1", Kind: flow.NodeKindAgent, Title: "Worker 1", PromptSpec: "work 1"},
			{ID: "w2", Kind: flow.NodeKindAgent, Title: "Worker 2", PromptSpec: "work 2"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	prof := config.ModelBehaviorProfile{
		ProfileID: "std-prof",
		EditStrategy: config.EditStrategyConfig{
			Mode:               "acp_native",
			MaxSingleEditLines: 200,
		},
		ToolPreset: config.ToolPresetConfig{
			Preset:             "standard",
			ToolOutputMaxLines: 200,
		},
	}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:    dataDir,
			RuntimeDir: runDir,
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub": {Kind: "phase3_bt_stub"},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleImplementer: {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"std-prof": prof},
	}

	broker := policy.NewBroker(&bundle.Daemon)
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	if perr := mcpSrv.SetPeerMailboxProvider(&daemonPeerMailboxAdapter{engine: flowEngine}); perr != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", perr)
	}

	driver := &phase3BeforeTurnStubDriver{}
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithDriverFactory("phase3_bt_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return driver, nil
		}),
	)
	t.Cleanup(func() {
		acpMgr.Shutdown(context.Background())
	})

	runner := newDaemonFlowAgentRunner(store, bus, acpMgr, mcpSrv, bundle, configDir, filepath.Join(runDir, "ipc.sock"), "ace-lab")

	// Positive: BeforeTurn runs once BEFORE the turn starts, persisting flow_nodes.worker_session_id
	// so in-turn ace_peer_send and ace_peer_inbox succeed.
	w1SessID := "flow:" + rv.ID + ":w1"
	var beforeTurnCalls atomic.Int64
	driver.onPrompt = func(pctx context.Context) error {
		if got := beforeTurnCalls.Load(); got != 1 {
			t.Errorf("BeforeTurn call count before Prompt = %d, want 1", got)
		}
		var persisted sql.NullString
		if qerr := store.Reader().QueryRowContext(pctx,
			`SELECT worker_session_id FROM flow_nodes WHERE run_id = ? AND id = 'w1';`, rv.ID,
		).Scan(&persisted); qerr != nil {
			t.Errorf("query flow_nodes.worker_session_id in-turn: %v", qerr)
			return qerr
		}
		if !persisted.Valid || persisted.String != w1SessID {
			t.Errorf("in-turn flow_nodes.worker_session_id = %+v, want %q", persisted, w1SessID)
		}
		runner.mu.Lock()
		tok := runner.tokens[w1SessID]
		runner.mu.Unlock()
		if tok == "" {
			t.Errorf("missing registered IPC token for %s during turn", w1SessID)
		}
		sendRes, serr := mcpSrv.CallToolInProcess(pctx, w1SessID, tok, "ace_peer_send", json.RawMessage(`{"to_node_id":"w2","verdict":"GO","body":"ready from in-turn"}`))
		if serr != nil || sendRes.IsError {
			t.Errorf("in-turn ace_peer_send failed: err=%v res=%+v", serr, sendRes)
		}
		inboxRes, ierr := mcpSrv.CallToolInProcess(pctx, w1SessID, tok, "ace_peer_inbox", json.RawMessage(`{}`))
		if ierr != nil || inboxRes.IsError {
			t.Errorf("in-turn ace_peer_inbox failed: err=%v res=%+v", ierr, inboxRes)
		}
		return nil
	}

	res, runErr := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID:        rv.ID,
		NodeID:       "w1",
		WorktreePath: wtDir,
		SessionID:    w1SessID,
		Prompt:       "send peer update",
		BeforeTurn: func(bctx context.Context, sid string) error {
			beforeTurnCalls.Add(1)
			var sessExists int
			if qerr := store.Reader().QueryRowContext(bctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, sid).Scan(&sessExists); qerr != nil {
				return qerr
			}
			if sessExists != 1 {
				t.Errorf("BeforeTurn observed sessions count = %d for %s, want 1", sessExists, sid)
			}
			_, uerr := store.Writer().ExecContext(bctx,
				`UPDATE flow_nodes SET worker_session_id = ?, updated_at = ? WHERE run_id = ? AND id = 'w1';`,
				sid, time.Now().Unix(), rv.ID,
			)
			return uerr
		},
	})
	if runErr != nil || res.Failed {
		t.Fatalf("RunAgentNode(w1) = (%+v, %v), want success", res, runErr)
	}
	if got := beforeTurnCalls.Load(); got != 1 {
		t.Fatalf("BeforeTurn invoked %d times, want exactly 1", got)
	}
	if got := driver.prompts.Load(); got != 1 {
		t.Fatalf("driver Prompt invoked %d times, want 1", got)
	}
	var msgCount int
	if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_mailbox_messages WHERE run_id = ?;`, rv.ID).Scan(&msgCount); qerr != nil {
		t.Fatalf("count flow_mailbox_messages: %v", qerr)
	}
	if msgCount != 1 {
		t.Fatalf("flow_mailbox_messages count = %d, want 1", msgCount)
	}

	// Negative / S9: BeforeTurn failure aborts BEFORE MCP registration and ACP turn start.
	sentinel := errors.New("before-turn persistence failure")
	driver.onPrompt = nil
	w2SessID := "flow:" + rv.ID + ":w2"
	failRes, failErr := runner.RunAgentNode(ctx, flow.AgentNodeRequest{
		RunID:        rv.ID,
		NodeID:       "w2",
		WorktreePath: wtDir,
		SessionID:    w2SessID,
		Prompt:       "must not start",
		BeforeTurn: func(context.Context, string) error {
			return sentinel
		},
	})
	if !errors.Is(failErr, sentinel) || !failRes.Failed {
		t.Fatalf("RunAgentNode(BeforeTurn err) = (%+v, %v), want Failed=true and %v", failRes, failErr, sentinel)
	}
	if got := driver.prompts.Load(); got != 1 {
		t.Fatalf("S9: BeforeTurn failure still invoked driver Prompt (count=%d, want 1)", got)
	}
	var w2WorkerSID sql.NullString
	if qerr := store.Reader().QueryRowContext(ctx, `SELECT worker_session_id FROM flow_nodes WHERE run_id = ? AND id = 'w2';`, rv.ID).Scan(&w2WorkerSID); qerr != nil {
		t.Fatalf("query w2 worker_session_id: %v", qerr)
	}
	if w2WorkerSID.Valid {
		t.Fatalf("S9: w2 worker_session_id persisted despite BeforeTurn error: %q", w2WorkerSID.String)
	}
}
