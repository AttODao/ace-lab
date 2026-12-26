package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
)

type flowTestStubDriver struct{}

func (d *flowTestStubDriver) PID() int            { return 0 }
func (d *flowTestStubDriver) LastUsed() time.Time { return time.Now() }
func (d *flowTestStubDriver) Touch()              {}
func (d *flowTestStubDriver) Close()              {}
func (d *flowTestStubDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "flow-stub-acp-1", nil
}
func (d *flowTestStubDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *flowTestStubDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *flowTestStubDriver) Prompt(_ context.Context, _ string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	return acp.SessionPromptResult{
		StopReason: "end_turn",
		Text:       "Implemented node cleanly: " + blocks[0].Text[:min(40, len(blocks[0].Text))],
	}, nil
}
func (d *flowTestStubDriver) Steer(context.Context, string, string) (bool, error) { return false, nil }
func (d *flowTestStubDriver) CancelSession(string) error                          { return nil }

func TestDaemonFlowControllerMCPIntegrationEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")
	for _, d := range []string{dataDir, runDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()

	projID := "sample-repo"
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES (?, 'SR', 'app', 'Sample Repo', ?, '[]', 'aqua', ?);`,
		projID, repoDir, time.Now().Unix(),
	); err != nil {
		t.Fatalf("insert project: %v", err)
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
		ContextPolicy: config.ContextPolicyConfig{
			PruneAfterTurns:     6,
			HandoffThresholdPct: 75,
			MaxActiveSkills:     3,
		},
		EnginePassthrough: config.EnginePassthroughConfig{
			ReasoningTraceMode: "preserve_all",
			CacheHintMode:      "implicit_prefix",
		},
		WorkflowPolicy: config.WorkflowPolicyConfig{
			RequirePlanAboveFiles:    3,
			MaxSameErrorBeforeReplan: 2,
			ReviewStrictness:         "strict",
		},
	}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:    dataDir,
			RuntimeDir: runDir,
			Projects: []config.ProjectConfig{{
				ID:            projID,
				Monogram:      "SR",
				CategoryGlyph: "app",
				DisplayName:   "Sample Repo",
				RootPath:      repoDir,
				AccentToken:   "aqua",
			}},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"stub": {Kind: "flow_stub"},
			},
		},
		Routing: config.RoutingConfig{
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleArchitect:   {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
				config.RoleImplementer: {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
				config.RoleReviewer:    {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
				config.RoleFast:        {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{"std-prof": prof},
	}

	bus := notify.NewEventBus(64)
	broker := policy.NewBroker(&bundle.Daemon)
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithDriverFactory("flow_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return &flowTestStubDriver{}, nil
		}),
	)
	defer acpMgr.Shutdown(ctx)

	localExec := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  2,
		HeavyConcurrency:  1,
		QueueWaitTimeoutS: 30,
		SyncExecTimeoutS:  30,
		ActivityTimeoutS:  30,
	})
	defer func() {
		if serr := localExec.Shutdown(ctx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	}()

	flowRunner := newDaemonFlowAgentRunner(store, bus, acpMgr, mcpSrv, bundle, "", filepath.Join(runDir, "ipc.sock"), "ace-lab")
	flowEng, err := flow.NewFlowEngine(store,
		flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")),
		flow.WithBackend(localExec),
		flow.WithAgentRunner(flowRunner),
		flow.WithEventBus(bus),
	)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	flowCtrl := newDaemonFlowController(flowEng, bundle, store, bus)
	defer flowCtrl.Shutdown()
	if err := mcpSrv.SetFlowController(flowCtrl); err != nil {
		t.Fatalf("SetFlowController: %v", err)
	}

	// Create origin chat session in SQLite and register on mcpSrv.
	chatSID := "chat-origin-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                chatSID,
		PrimaryProjectID:  &projID,
		Title:             "Origin Chat",
		Source:            "web",
		TaskKind:          "feature",
		Mode:              "act",
		WorktreePath:      repoDir,
		RoleID:            "implementer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "std-prof",
		AttentionState:    "idle",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
	if err := mcpSrv.RegisterSession(chatSID, "tok-chat", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        chatSID,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			Mode:             "act",
			EditStrategyMode: "acp_native",
		},
		Profile: prof,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession chat: %v", err)
	}

	callMCP := func(name string, args any) mcp.CallToolResult {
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
		resp := mcpSrv.HandleRPC(ctx, chatSID, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  params,
		})
		if resp.Error != nil {
			t.Fatalf("MCP RPC error on %s: %+v", name, resp.Error)
		}
		return resp.Result.(mcp.CallToolResult)
	}

	// 1. Reject repo_path outside configured projects.
	badRepo := callMCP("ace_flow_create", map[string]any{
		"title": "Bad Repo",
		"nodes": []map[string]any{
			{"id": "n1", "kind": "exec", "repo_path": "/etc", "title": "Escape", "prompt_spec": "true"},
		},
	})
	if !badRepo.IsError || !strings.Contains(badRepo.Content[0].Text, "repo_path") {
		t.Fatalf("expected out-of-project repo_path rejected, got %+v", badRepo)
	}

	// 2. Create and start a 2-wave DAG (agent -> exec) without specifying repo_path (auto-resolved from project_id).
	createRes := callMCP("ace_flow_create", map[string]any{
		"title": "Implement and verify",
		"nodes": []map[string]any{
			{"id": "impl", "kind": "agent", "title": "Implement feature", "prompt_spec": "Add feature"},
			{"id": "verify", "kind": "exec", "title": "Verify git repo", "prompt_spec": "test -f README.md", "depends_on": []string{"impl"}},
		},
	})
	if createRes.IsError {
		t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
	}
	var created mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
		t.Fatalf("decode created flow: %v", err)
	}
	if created.ID == "" || created.TotalWaves != 2 {
		t.Fatalf("unexpected created flow: %+v", created)
	}

	// Verify sessions.active_flow_run_id was bound automatically to origin chat session.
	var activeRunID string
	if err := store.Reader().QueryRowContext(ctx, `SELECT active_flow_run_id FROM sessions WHERE id = ?;`, chatSID).Scan(&activeRunID); err != nil {
		t.Fatalf("query active_flow_run_id: %v", err)
	}
	if activeRunID != created.ID {
		t.Fatalf("sessions.active_flow_run_id = %q, want %q", activeRunID, created.ID)
	}

	// 3. Wait for completion via ace_flow_wait (omitting run_id -> resolves via active_flow_run_id).
	waitRes := callMCP("ace_flow_wait", map[string]any{"timeout_sec": 30})
	if waitRes.IsError {
		t.Fatalf("ace_flow_wait failed: %s", waitRes.Content[0].Text)
	}
	var finished mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(waitRes.Content[0].Text), &finished); err != nil {
		t.Fatalf("decode finished flow: %v", err)
	}
	if finished.Status != "completed" || len(finished.Nodes) != 2 {
		t.Fatalf("expected completed 2-node flow, got %+v", finished)
	}
	var sawAgentSummary, sawExecDone bool
	for _, n := range finished.Nodes {
		if n.ID == "impl" {
			if n.Status != "done" || n.WorktreePath == "" || !strings.Contains(n.LastSummary, "Implemented node cleanly") {
				t.Fatalf("unexpected impl node: %+v", n)
			}
			sawAgentSummary = true
		}
		if n.ID == "verify" {
			if n.Status != "done" {
				t.Fatalf("unexpected verify node: %+v", n)
			}
			sawExecDone = true
		}
	}
	if !sawAgentSummary || !sawExecDone {
		t.Fatalf("missing expected node states: agent=%v exec=%v", sawAgentSummary, sawExecDone)
	}
}
