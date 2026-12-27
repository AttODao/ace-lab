package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/server"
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

func TestWorkspaceAdminMCPEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	configDir := filepath.Join(homeDir, ".config", "ace-lab")
	dataDir := filepath.Join(tmp, "data")
	dbDir := filepath.Join(dataDir, "db")
	runDir := filepath.Join(tmp, "run")
	reposDir := filepath.Join(tmp, "repos")
	primaryDir := filepath.Join(reposDir, "primary-repo")
	linkedDir := filepath.Join(reposDir, "linked-repo")
	extraDir := filepath.Join(reposDir, "extra-repo")
	sshDir := filepath.Join(homeDir, ".ssh")

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(homeDir, ".local", "share"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	for _, d := range []string{homeDir, configDir, dataDir, dbDir, runDir, primaryDir, linkedDir, extraDir, sshDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	canonPrimaryDir, err := filepath.EvalSymlinks(primaryDir)
	if err != nil {
		t.Fatalf("eval primaryDir: %v", err)
	}
	canonLinkedDir, err := filepath.EvalSymlinks(linkedDir)
	if err != nil {
		t.Fatalf("eval linkedDir: %v", err)
	}

	const linkedContent = "linked-repo-visible-after-live-refresh\n"
	linkedFile := filepath.Join(canonLinkedDir, "linked.txt")
	if err := os.WriteFile(linkedFile, []byte(linkedContent), 0o600); err != nil {
		t.Fatalf("write linked.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(canonPrimaryDir, "primary.txt"), []byte("primary\n"), 0o600); err != nil {
		t.Fatalf("write primary.txt: %v", err)
	}

	blobStore, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dbDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()

	var writerFK, readerFK int
	if err := store.Writer().QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&writerFK); err != nil {
		t.Fatalf("writer PRAGMA foreign_keys: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&readerFK); err != nil {
		t.Fatalf("reader PRAGMA foreign_keys: %v", err)
	}
	if writerFK != 1 || readerFK != 1 {
		t.Fatalf("PRAGMA foreign_keys writer=%d reader=%d, want 1 and 1", writerFK, readerFK)
	}

	stdProf := config.ModelBehaviorProfile{
		ProfileID: "std-prof",
		EditStrategy: config.EditStrategyConfig{
			Mode:                   edit.ModeFuzzy4Stage,
			MaxSingleEditLines:     200,
			BlockShellFileMutation: true,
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
	roProf := stdProf
	roProf.ProfileID = "ro-prof"
	roProf.EditStrategy.Mode = edit.ModeReadOnly
	roProf.EditStrategy.MaxSingleEditLines = 0

	primaryProjID := "primary-repo"
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:        dataDir,
			RuntimeDir:     runDir,
			MaxWarmWorkers: 3,
			IdleTTLSec:     600,
			Execution: config.ExecutionConfig{
				LightConcurrency:  2,
				HeavyConcurrency:  1,
				QueueWaitTimeoutS: 30,
				SyncExecTimeoutS:  30,
				ActivityTimeoutS:  30,
			},
			Approvals: config.ApprovalsConfig{
				DenyGlobs: config.DefaultDenyGlobs,
			},
			Projects: []config.ProjectConfig{{
				ID:            primaryProjID,
				Monogram:      "PR",
				CategoryGlyph: "app",
				DisplayName:   "Primary Repo",
				RootPath:      canonPrimaryDir,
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
				config.RoleReviewer:    {Engine: "stub", Model: "m1", BehaviorProfile: "ro-prof"},
				config.RoleFast:        {Engine: "stub", Model: "m1", BehaviorProfile: "std-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"std-prof": stdProf,
			"ro-prof":  roProf,
		},
	}

	bus := notify.NewEventBus(64)
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(configDir), policy.WithHomeDir(homeDir))
	localExec := gate.NewLocalExecutor(
		bundle.Daemon.Execution,
		gate.WithLocalStore(store),
		gate.WithLocalEventBus(bus),
	)
	defer func() {
		if serr := localExec.Shutdown(ctx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	}()
	execRouter := newBackendRouter(map[string]gate.ExecutionBackend{
		"local": localExec,
	})
	mcpSrv := mcp.NewServer(
		store,
		blobStore,
		broker,
		mcp.WithExecSubmitter(&mcpExecAdapter{backend: execRouter, store: store}),
		mcp.WithEventPublisher(&mcpEventAdapter{bus: bus}),
	)
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithManagerLimits(bundle.Daemon.MaxWarmWorkers, 10*time.Minute, 30*time.Second, 0, 0),
		acp.WithDriverFactory("flow_stub", func(context.Context, acp.SessionConfig, acp.DriverLimits) (acp.EngineDriver, error) {
			return &flowTestStubDriver{}, nil
		}),
	)
	defer acpMgr.Shutdown(ctx)

	srv, err := server.New(server.Options{
		Bundle:    bundle,
		ConfigDir: configDir,
		Store:     store,
		Blobs:     blobStore,
		Policy:    broker,
		Bus:       bus,
		MCP:       mcpSrv,
		ACP:       acpMgr,
		Backend:   execRouter,
		OnError: func(e error) {
			t.Errorf("unexpected server background error: %v", e)
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer func() {
		if serr := srv.Shutdown(ctx); serr != nil {
			t.Errorf("srv.Shutdown: %v", serr)
		}
	}()
	if err := srv.SyncProjects(ctx); err != nil {
		t.Fatalf("srv.SyncProjects: %v", err)
	}
	if err := mcpSrv.SetWorkspaceAdminController(srv.NewWorkspaceAdminController()); err != nil {
		t.Fatalf("SetWorkspaceAdminController: %v", err)
	}

	// Register an ACTIVE running caller session in SQLite, mcpSrv, and acpMgr.
	activeSID := "session-admin-active-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                activeSID,
		PrimaryProjectID:  &primaryProjID,
		Title:             "Active Running Session",
		Source:            "web",
		TaskKind:          "feature",
		Mode:              "act",
		WorktreePath:      canonPrimaryDir,
		RoleID:            "implementer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "std-prof",
		AttentionState:    "running",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession active: %v", err)
	}
	activePolicy := policy.SessionContext{
		SessionID:              activeSID,
		PrimaryProjectID:       &primaryProjID,
		WorktreePath:           canonPrimaryDir,
		Mode:                   "act",
		EditStrategyMode:       edit.ModeFuzzy4Stage,
		BlockShellFileMutation: true,
	}
	if err := mcpSrv.RegisterSession(activeSID, "tok-active-1", &mcp.SessionState{
		Policy:      activePolicy,
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession active: %v", err)
	}
	if err := acpMgr.RegisterSession(acp.SessionConfig{
		SessionID:     activeSID,
		EngineID:      "stub",
		EngineSpec:    bundle.Engines.Engines["stub"],
		ModelID:       "m1",
		RoleID:        config.RoleImplementer,
		Profile:       stdProf,
		WorktreePath:  canonPrimaryDir,
		Mode:          "act",
		PolicyContext: activePolicy,
	}); err != nil {
		t.Fatalf("acpMgr.RegisterSession active: %v", err)
	}

	callTool := func(sessionID, name string, args any) mcp.CallToolResult {
		t.Helper()
		rawArgs, merr := json.Marshal(args)
		if merr != nil {
			t.Fatalf("marshal args for %s: %v", name, merr)
		}
		params, merr := json.Marshal(map[string]any{
			"name":      name,
			"arguments": json.RawMessage(rawArgs),
		})
		if merr != nil {
			t.Fatalf("marshal params for %s: %v", name, merr)
		}
		resp := mcpSrv.HandleRPC(ctx, sessionID, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Method:  "tools/call",
			Params:  params,
		})
		if resp.Error != nil {
			t.Fatalf("MCP RPC error on %s (%s): %+v", name, sessionID, resp.Error)
		}
		res, ok := resp.Result.(mcp.CallToolResult)
		if !ok {
			t.Fatalf("unexpected RPC result type for %s: %T", name, resp.Result)
		}
		if len(res.Content) == 0 {
			t.Fatalf("empty MCP content for %s", name)
		}
		return res
	}

	listToolNames := func(sessionID string) []string {
		t.Helper()
		resp := mcpSrv.HandleRPC(ctx, sessionID, mcp.RPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("2"),
			Method:  "tools/list",
		})
		if resp.Error != nil {
			t.Fatalf("MCP tools/list error (%s): %+v", sessionID, resp.Error)
		}
		payload, ok := resp.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected tools/list result type: %T", resp.Result)
		}
		defs, ok := payload["tools"].([]mcp.ToolDefinition)
		if !ok {
			t.Fatalf("unexpected tools field type: %T", payload["tools"])
		}
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		return names
	}

	type settingsPayload struct {
		Revision   int64               `json:"revision"`
		Settings   config.UserSettings `json:"settings"`
		SystemInfo struct {
			ProjectsCount             int `json:"projects_count"`
			DefaultMaxWarmWorkers     int `json:"default_max_warm_workers"`
			DefaultLightConcurrency   int `json:"default_light_concurrency"`
			DefaultHeavyConcurrency   int `json:"default_heavy_concurrency"`
			EffectiveMaxWarmWorkers   int `json:"effective_max_warm_workers"`
			EffectiveLightConcurrency int `json:"effective_light_concurrency"`
			EffectiveHeavyConcurrency int `json:"effective_heavy_concurrency"`
		} `json:"system_info"`
	}
	type projectPayload struct {
		ID                      string   `json:"id"`
		Monogram                string   `json:"monogram"`
		CategoryGlyph           string   `json:"category_glyph"`
		DisplayName             string   `json:"display_name"`
		RootPath                string   `json:"root_path"`
		CapabilityTags          []string `json:"capability_tags"`
		AccentToken             string   `json:"accent_token"`
		DefaultLinkedProjectIDs []string `json:"default_linked_project_ids"`
	}
	type projectListPayload struct {
		Projects []projectPayload `json:"projects"`
	}
	type projectUpsertPayload struct {
		Project  projectPayload   `json:"project"`
		Projects []projectPayload `json:"projects"`
	}
	type projectDeletePayload struct {
		Deleted   bool             `json:"deleted"`
		ProjectID string           `json:"project_id"`
		Projects  []projectPayload `json:"projects"`
	}
	type projectConfigPayload struct {
		ProjectID string `json:"project_id"`
		Path      string `json:"path"`
		Exists    bool   `json:"exists"`
		RawTOML   string `json:"raw_toml"`
		Config    struct {
			Policy struct {
				MaxSubsystemsPerWave int  `json:"max_subsystems_per_wave"`
				ReproduceBeforeFix   bool `json:"reproduce_before_fix"`
			} `json:"policy"`
			Gates []struct {
				Name      string `json:"name"`
				Cmd       string `json:"cmd"`
				Backend   string `json:"backend"`
				LockClass string `json:"lock_class"`
			} `json:"gates"`
		} `json:"config"`
	}
	type sessionProjectsPayload struct {
		Session struct {
			ID               string   `json:"id"`
			AttentionState   string   `json:"attention_state"`
			LinkedProjectIDs []string `json:"linked_project_ids"`
		} `json:"session"`
	}

	// 1. ace_settings_get and ace_settings_update (including live concurrency propagation).
	if got := acpMgr.MaxWarmWorkers(); got != 3 {
		t.Fatalf("initial acpMgr.MaxWarmWorkers() = %d, want 3", got)
	}
	if initLight, initHeavy := localExec.ConcurrencyLimits(); initLight != 2 || initHeavy != 1 {
		t.Fatalf("initial localExec.ConcurrencyLimits() = (%d, %d), want (2, 1)", initLight, initHeavy)
	}

	getSettingsRes := callTool(activeSID, "ace_settings_get", map[string]any{})
	if getSettingsRes.IsError {
		t.Fatalf("ace_settings_get failed: %s", getSettingsRes.Content[0].Text)
	}
	var initialSettings settingsPayload
	if err := json.Unmarshal([]byte(getSettingsRes.Content[0].Text), &initialSettings); err != nil {
		t.Fatalf("decode initial ace_settings_get: %v", err)
	}
	if initialSettings.Revision != 0 ||
		initialSettings.Settings.Theme != "everforest-dark" ||
		initialSettings.Settings.AgentLanguage != "default" ||
		initialSettings.SystemInfo.EffectiveMaxWarmWorkers != 3 ||
		initialSettings.SystemInfo.EffectiveLightConcurrency != 2 ||
		initialSettings.SystemInfo.EffectiveHeavyConcurrency != 1 {
		t.Fatalf("unexpected initial settings payload: %+v", initialSettings)
	}

	updSettingsRes := callTool(activeSID, "ace_settings_update", map[string]any{
		"theme":             "tokyo-night",
		"agent_language":    "ja",
		"max_warm_workers":  5,
		"light_concurrency": 6,
		"heavy_concurrency": 2,
	})
	if updSettingsRes.IsError {
		t.Fatalf("ace_settings_update failed: %s", updSettingsRes.Content[0].Text)
	}
	var updatedSettings settingsPayload
	if err := json.Unmarshal([]byte(updSettingsRes.Content[0].Text), &updatedSettings); err != nil {
		t.Fatalf("decode ace_settings_update: %v", err)
	}
	if updatedSettings.Revision != 1 ||
		updatedSettings.Settings.Theme != "tokyo-night" ||
		updatedSettings.Settings.AgentLanguage != "ja" ||
		updatedSettings.Settings.MaxWarmWorkers != 5 ||
		updatedSettings.Settings.LightConcurrency != 6 ||
		updatedSettings.Settings.HeavyConcurrency != 2 ||
		updatedSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 ||
		updatedSettings.SystemInfo.EffectiveLightConcurrency != 6 ||
		updatedSettings.SystemInfo.EffectiveHeavyConcurrency != 2 {
		t.Fatalf("unexpected updated settings payload: %+v", updatedSettings)
	}
	if got := acpMgr.MaxWarmWorkers(); got != 5 {
		t.Fatalf("acpMgr.MaxWarmWorkers() = %d, want 5", got)
	}
	if gotLight, gotHeavy := localExec.ConcurrencyLimits(); gotLight != 6 || gotHeavy != 2 {
		t.Fatalf("localExec.ConcurrencyLimits() = (%d, %d), want (6, 2)", gotLight, gotHeavy)
	}
	persistedSettings, foundSettings, err := store.LoadUserSettings(ctx)
	if err != nil {
		t.Fatalf("LoadUserSettings: %v", err)
	}
	if !foundSettings || persistedSettings.Theme != "tokyo-night" || persistedSettings.AgentLanguage != "ja" ||
		persistedSettings.MaxWarmWorkers != 5 || persistedSettings.LightConcurrency != 6 || persistedSettings.HeavyConcurrency != 2 {
		t.Fatalf("unexpected persisted settings in SQLite: found=%v settings=%+v", foundSettings, persistedSettings)
	}

	// 2. ace_project_list and ace_project_upsert (+ sensitive path rejections).
	listRes1 := callTool(activeSID, "ace_project_list", map[string]any{})
	if listRes1.IsError {
		t.Fatalf("ace_project_list failed: %s", listRes1.Content[0].Text)
	}
	var projList1 projectListPayload
	if err := json.Unmarshal([]byte(listRes1.Content[0].Text), &projList1); err != nil {
		t.Fatalf("decode initial ace_project_list: %v", err)
	}
	if len(projList1.Projects) != 1 || projList1.Projects[0].ID != primaryProjID ||
		projList1.Projects[0].RootPath != canonPrimaryDir || len(projList1.Projects[0].DefaultLinkedProjectIDs) != 0 {
		t.Fatalf("unexpected initial project list: %+v", projList1.Projects)
	}

	upsertLinkedRes := callTool(activeSID, "ace_project_upsert", map[string]any{
		"id":              "linked-repo",
		"monogram":        "LR",
		"category_glyph":  "app",
		"display_name":    "Linked Repo",
		"root_path":       linkedDir,
		"accent_token":    "blue",
		"capability_tags": []string{"go", "docs"},
	})
	if upsertLinkedRes.IsError {
		t.Fatalf("ace_project_upsert linked-repo failed: %s", upsertLinkedRes.Content[0].Text)
	}
	var upsertedLinked projectUpsertPayload
	if err := json.Unmarshal([]byte(upsertLinkedRes.Content[0].Text), &upsertedLinked); err != nil {
		t.Fatalf("decode upsert linked-repo: %v", err)
	}
	if upsertedLinked.Project.ID != "linked-repo" ||
		upsertedLinked.Project.Monogram != "LR" ||
		upsertedLinked.Project.DisplayName != "Linked Repo" ||
		upsertedLinked.Project.RootPath != canonLinkedDir ||
		upsertedLinked.Project.AccentToken != "blue" ||
		!slices.Equal(upsertedLinked.Project.CapabilityTags, []string{"go", "docs"}) ||
		len(upsertedLinked.Projects) != 2 {
		t.Fatalf("unexpected linked-repo upsert payload: %+v", upsertedLinked)
	}

	upsertDefaultLinkRes := callTool(activeSID, "ace_project_upsert", map[string]any{
		"id":                         primaryProjID,
		"default_linked_project_ids": []string{"linked-repo"},
	})
	if upsertDefaultLinkRes.IsError {
		t.Fatalf("ace_project_upsert default_linked_project_ids failed: %s", upsertDefaultLinkRes.Content[0].Text)
	}
	var updatedPrimary projectUpsertPayload
	if err := json.Unmarshal([]byte(upsertDefaultLinkRes.Content[0].Text), &updatedPrimary); err != nil {
		t.Fatalf("decode updated primary project: %v", err)
	}
	if updatedPrimary.Project.ID != primaryProjID ||
		!slices.Equal(updatedPrimary.Project.DefaultLinkedProjectIDs, []string{"linked-repo"}) {
		t.Fatalf("unexpected primary project default_linked_project_ids: %+v", updatedPrimary.Project)
	}

	var dbDefaultLinked string
	if err := store.Reader().QueryRowContext(ctx, `SELECT default_linked_project_ids FROM projects WHERE id = ?;`, primaryProjID).Scan(&dbDefaultLinked); err != nil {
		t.Fatalf("query default_linked_project_ids: %v", err)
	}
	if dbDefaultLinked != `["linked-repo"]` {
		t.Fatalf("SQLite default_linked_project_ids = %q, want %q", dbDefaultLinked, `["linked-repo"]`)
	}

	// Reject sensitive paths (~/.ssh, resolved $HOME/.ssh, dataDir/db, and /etc) with zero DB side effects.
	badRootCases := []struct {
		id       string
		monogram string
		rootPath string
		wantHint string
	}{
		{id: "bad-ssh-abs", monogram: "SA", rootPath: sshDir, wantHint: ".ssh"},
		{id: "bad-ssh-tilde", monogram: "ST", rootPath: "~/.ssh", wantHint: "absolute"},
		{id: "bad-data-db", monogram: "DB", rootPath: dbDir, wantHint: "data_dir"},
		{id: "bad-etc", monogram: "ET", rootPath: "/etc", wantHint: "/etc"},
	}
	for _, tc := range badRootCases {
		badRes := callTool(activeSID, "ace_project_upsert", map[string]any{
			"id":        tc.id,
			"monogram":  tc.monogram,
			"root_path": tc.rootPath,
		})
		if !badRes.IsError || !strings.Contains(badRes.Content[0].Text, tc.wantHint) {
			t.Fatalf("ace_project_upsert(%q) expected IsError containing %q, got %+v", tc.rootPath, tc.wantHint, badRes)
		}
	}
	var projCountAfterReject int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects;`).Scan(&projCountAfterReject); err != nil {
		t.Fatalf("query project count: %v", err)
	}
	if projCountAfterReject != 2 {
		t.Fatalf("rejected upserts mutated projects table: count=%d, want 2", projCountAfterReject)
	}

	// 3. ace_project_config_set and ace_project_config_get (.ace/project.toml round-trip + disk check).
	cfgGetBeforeRes := callTool(activeSID, "ace_project_config_get", map[string]any{
		"project_id": primaryProjID,
	})
	if cfgGetBeforeRes.IsError {
		t.Fatalf("initial ace_project_config_get failed: %s", cfgGetBeforeRes.Content[0].Text)
	}
	var cfgBefore projectConfigPayload
	if err := json.Unmarshal([]byte(cfgGetBeforeRes.Content[0].Text), &cfgBefore); err != nil {
		t.Fatalf("decode initial ace_project_config_get: %v", err)
	}
	if cfgBefore.Exists || cfgBefore.RawTOML != "" || len(cfgBefore.Config.Gates) != 0 {
		t.Fatalf("expected non-existent initial project.toml, got %+v", cfgBefore)
	}

	const validProjectTOML = "[policy]\nmax_subsystems_per_wave = 2\nreproduce_before_fix = true\n\n[[gates]]\nname = \"unit\"\ncmd = \"go test ./...\"\nbackend = \"local\"\nlock_class = \"light\"\n"
	cfgSetRes := callTool(activeSID, "ace_project_config_set", map[string]any{
		"project_id": primaryProjID,
		"raw_toml":   validProjectTOML,
	})
	if cfgSetRes.IsError {
		t.Fatalf("ace_project_config_set failed: %s", cfgSetRes.Content[0].Text)
	}
	var cfgWritten projectConfigPayload
	if err := json.Unmarshal([]byte(cfgSetRes.Content[0].Text), &cfgWritten); err != nil {
		t.Fatalf("decode ace_project_config_set: %v", err)
	}
	expectedCfgPath := filepath.Join(canonPrimaryDir, ".ace", "project.toml")
	if !cfgWritten.Exists || cfgWritten.ProjectID != primaryProjID || cfgWritten.Path != expectedCfgPath ||
		cfgWritten.RawTOML != validProjectTOML ||
		cfgWritten.Config.Policy.MaxSubsystemsPerWave != 2 || !cfgWritten.Config.Policy.ReproduceBeforeFix ||
		len(cfgWritten.Config.Gates) != 1 ||
		cfgWritten.Config.Gates[0].Name != "unit" ||
		cfgWritten.Config.Gates[0].Cmd != "go test ./..." ||
		cfgWritten.Config.Gates[0].Backend != "local" ||
		cfgWritten.Config.Gates[0].LockClass != "light" {
		t.Fatalf("unexpected ace_project_config_set response: %+v", cfgWritten)
	}

	onDiskTOML, err := os.ReadFile(expectedCfgPath)
	if err != nil {
		t.Fatalf("read .ace/project.toml on disk: %v", err)
	}
	if string(onDiskTOML) != validProjectTOML {
		t.Fatalf(".ace/project.toml on disk = %q, want %q", string(onDiskTOML), validProjectTOML)
	}

	cfgGetAfterRes := callTool(activeSID, "ace_project_config_get", map[string]any{
		"project_id": primaryProjID,
	})
	if cfgGetAfterRes.IsError {
		t.Fatalf("ace_project_config_get after set failed: %s", cfgGetAfterRes.Content[0].Text)
	}
	var cfgReadBack projectConfigPayload
	if err := json.Unmarshal([]byte(cfgGetAfterRes.Content[0].Text), &cfgReadBack); err != nil {
		t.Fatalf("decode ace_project_config_get: %v", err)
	}
	if !cfgReadBack.Exists || cfgReadBack.Path != expectedCfgPath || cfgReadBack.RawTOML != validProjectTOML ||
		cfgReadBack.Config.Policy.MaxSubsystemsPerWave != 2 || !cfgReadBack.Config.Policy.ReproduceBeforeFix ||
		len(cfgReadBack.Config.Gates) != 1 ||
		cfgReadBack.Config.Gates[0].Name != "unit" ||
		cfgReadBack.Config.Gates[0].Cmd != "go test ./..." ||
		cfgReadBack.Config.Gates[0].Backend != "local" ||
		cfgReadBack.Config.Gates[0].LockClass != "light" {
		t.Fatalf("unexpected ace_project_config_get readback: %+v", cfgReadBack)
	}

	// Reject unknown TOML keys without modifying on-disk .ace/project.toml.
	badCfgRes := callTool(activeSID, "ace_project_config_set", map[string]any{
		"project_id": primaryProjID,
		"raw_toml":   "[policy]\nunknown_key = true\n",
	})
	if !badCfgRes.IsError {
		t.Fatalf("expected invalid project.toml rejected, got %+v", badCfgRes)
	}
	onDiskAfterReject, err := os.ReadFile(expectedCfgPath)
	if err != nil {
		t.Fatalf("read .ace/project.toml after reject: %v", err)
	}
	if string(onDiskAfterReject) != validProjectTOML {
		t.Fatalf("rejected project.toml mutated disk file: %q", string(onDiskAfterReject))
	}

	// 4. ace_session_projects_set on ACTIVE running session (defaulting to CallerSessionID)
	// and immediate ace_read on linked.txt via live PolicyContext refresh.
	readBeforeLink := callTool(activeSID, "ace_read", map[string]any{
		"path": linkedFile,
		"mode": "raw",
	})
	if !readBeforeLink.IsError || !strings.Contains(readBeforeLink.Content[0].Text, "outside allowed read roots") {
		t.Fatalf("expected ace_read on unlinked repo denied before linking, got %+v", readBeforeLink)
	}

	linkSessRes := callTool(activeSID, "ace_session_projects_set", map[string]any{
		"linked_project_ids": []string{"linked-repo"},
	})
	if linkSessRes.IsError {
		t.Fatalf("ace_session_projects_set on active running session failed: %s", linkSessRes.Content[0].Text)
	}
	var linkedSess sessionProjectsPayload
	if err := json.Unmarshal([]byte(linkSessRes.Content[0].Text), &linkedSess); err != nil {
		t.Fatalf("decode ace_session_projects_set: %v", err)
	}
	if linkedSess.Session.ID != activeSID || linkedSess.Session.AttentionState != "running" ||
		!slices.Equal(linkedSess.Session.LinkedProjectIDs, []string{"linked-repo"}) {
		t.Fatalf("unexpected ace_session_projects_set payload: %+v", linkedSess)
	}

	// Very next MCP call must read linked.txt immediately without restarting the session.
	readAfterLink := callTool(activeSID, "ace_read", map[string]any{
		"path": linkedFile,
		"mode": "raw",
	})
	if readAfterLink.IsError || readAfterLink.Content[0].Text != linkedContent {
		t.Fatalf("expected immediate ace_read on linked.txt to succeed with %q, got %+v", linkedContent, readAfterLink)
	}
	// Linked projects remain read-only: ace_edit on linked.txt must be denied.
	editLinked := callTool(activeSID, "ace_edit", map[string]any{
		"path":     linkedFile,
		"old_text": linkedContent,
		"new_text": "tampered\n",
	})
	if !editLinked.IsError {
		t.Fatalf("expected ace_edit on read-only linked project denied, got %+v", editLinked)
	}
	linkedDiskAfterEdit, err := os.ReadFile(linkedFile)
	if err != nil {
		t.Fatalf("read linked.txt after denied edit: %v", err)
	}
	if string(linkedDiskAfterEdit) != linkedContent {
		t.Fatalf("denied edit modified linked.txt: %q", string(linkedDiskAfterEdit))
	}

	assertAdminStateUnchanged := func(label string, wantProjCount int, wantLinkedExists bool, wantSessionLinked map[string]string) {
		t.Helper()
		curSettings, curRev := srv.CurrentSettings()
		if curRev != 1 || curSettings.Theme != "tokyo-night" || curSettings.AgentLanguage != "ja" ||
			curSettings.MaxWarmWorkers != 5 || curSettings.LightConcurrency != 6 || curSettings.HeavyConcurrency != 2 {
			t.Fatalf("%s mutated in-memory settings: rev=%d settings=%+v", label, curRev, curSettings)
		}
		persisted, found, lerr := store.LoadUserSettings(ctx)
		if lerr != nil {
			t.Fatalf("%s LoadUserSettings: %v", label, lerr)
		}
		if !found || persisted.Theme != "tokyo-night" || persisted.AgentLanguage != "ja" ||
			persisted.MaxWarmWorkers != 5 || persisted.LightConcurrency != 6 || persisted.HeavyConcurrency != 2 {
			t.Fatalf("%s mutated persisted SQLite settings: found=%v settings=%+v", label, found, persisted)
		}
		if got := acpMgr.MaxWarmWorkers(); got != 5 {
			t.Fatalf("%s mutated acpMgr.MaxWarmWorkers() = %d, want 5", label, got)
		}
		if gotLight, gotHeavy := localExec.ConcurrencyLimits(); gotLight != 6 || gotHeavy != 2 {
			t.Fatalf("%s mutated localExec.ConcurrencyLimits() = (%d, %d), want (6, 2)", label, gotLight, gotHeavy)
		}
		var projCount int
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects;`).Scan(&projCount); qerr != nil {
			t.Fatalf("%s query project count: %v", label, qerr)
		}
		if projCount != wantProjCount {
			t.Fatalf("%s mutated projects table: count=%d, want %d", label, projCount, wantProjCount)
		}
		var linkedCount int
		if qerr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = 'linked-repo';`).Scan(&linkedCount); qerr != nil {
			t.Fatalf("%s query linked-repo existence: %v", label, qerr)
		}
		wantLinkedCount := 0
		if wantLinkedExists {
			wantLinkedCount = 1
		}
		if linkedCount != wantLinkedCount {
			t.Fatalf("%s mutated linked-repo presence: count=%d, want %d", label, linkedCount, wantLinkedCount)
		}
		onDisk, rerr := os.ReadFile(expectedCfgPath)
		if rerr != nil {
			t.Fatalf("%s read .ace/project.toml: %v", label, rerr)
		}
		if string(onDisk) != validProjectTOML {
			t.Fatalf("%s mutated .ace/project.toml: %q", label, string(onDisk))
		}
		for sid, wantLinked := range wantSessionLinked {
			var gotLinked string
			if qerr := store.Reader().QueryRowContext(ctx, `SELECT linked_project_ids FROM sessions WHERE id = ?;`, sid).Scan(&gotLinked); qerr != nil {
				t.Fatalf("%s query session %s linked_project_ids: %v", label, sid, qerr)
			}
			if gotLinked != wantLinked {
				t.Fatalf("%s mutated session %s linked_project_ids = %q, want %q", label, sid, gotLinked, wantLinked)
			}
		}
	}

	// 4b. Cross-session IDOR on ace_session_projects_set must be denied with zero DB mutation on the target session.
	selfExplicitRes := callTool(activeSID, "ace_session_projects_set", map[string]any{
		"session_id":         activeSID,
		"linked_project_ids": []string{"linked-repo"},
	})
	if selfExplicitRes.IsError {
		t.Fatalf("ace_session_projects_set with caller's own session_id failed: %s", selfExplicitRes.Content[0].Text)
	}
	var selfExplicitPayload sessionProjectsPayload
	if err := json.Unmarshal([]byte(selfExplicitRes.Content[0].Text), &selfExplicitPayload); err != nil {
		t.Fatalf("decode self explicit ace_session_projects_set: %v", err)
	}
	if selfExplicitPayload.Session.ID != activeSID || !slices.Equal(selfExplicitPayload.Session.LinkedProjectIDs, []string{"linked-repo"}) {
		t.Fatalf("unexpected self explicit ace_session_projects_set payload: %+v", selfExplicitPayload)
	}

	foreignSID := "session-admin-foreign-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                foreignSID,
		PrimaryProjectID:  nil,
		Title:             "Foreign Target Session",
		Source:            "web",
		TaskKind:          "general",
		Mode:              "act",
		WorktreePath:      canonPrimaryDir,
		RoleID:            "implementer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "std-prof",
		AttentionState:    "idle",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession foreign: %v", err)
	}
	if err := mcpSrv.RegisterSession(foreignSID, "tok-foreign-1", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              foreignSID,
			WorktreePath:           canonPrimaryDir,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeFuzzy4Stage,
			BlockShellFileMutation: true,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession foreign: %v", err)
	}

	idorRes := callTool(activeSID, "ace_session_projects_set", map[string]any{
		"session_id":         foreignSID,
		"primary_project_id": primaryProjID,
		"linked_project_ids": []string{"linked-repo"},
	})
	if !idorRes.IsError || !strings.Contains(idorRes.Content[0].Text, "cannot modify another session's projects") {
		t.Fatalf("expected cross-session IDOR rejected with IsError=true, got %+v", idorRes)
	}
	var foreignPrimary sql.NullString
	var foreignLinked string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT primary_project_id, linked_project_ids FROM sessions WHERE id = ?;`, foreignSID,
	).Scan(&foreignPrimary, &foreignLinked); err != nil {
		t.Fatalf("query foreign session after IDOR attempt: %v", err)
	}
	if foreignPrimary.Valid || foreignLinked != "[]" {
		t.Fatalf("cross-session IDOR mutated foreign session: primary_project_id=(%v, %q) linked_project_ids=%q, want (NULL, \"[]\")",
			foreignPrimary.Valid, foreignPrimary.String, foreignLinked)
	}
	assertAdminStateUnchanged("cross-session IDOR", 2, true, map[string]string{
		activeSID:  `["linked-repo"]`,
		foreignSID: "[]",
	})

	// 4c. ask_plan mode session: read tools succeed; all 5 mutating admin tools are denied with zero state mutation.
	askPlanSID := "session-admin-ask-plan-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                askPlanSID,
		PrimaryProjectID:  &primaryProjID,
		Title:             "Ask-Plan Interactive Session",
		Source:            "web",
		TaskKind:          "feature",
		Mode:              "ask_plan",
		WorktreePath:      canonPrimaryDir,
		RoleID:            "implementer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "std-prof",
		AttentionState:    "idle",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession ask_plan: %v", err)
	}
	if err := mcpSrv.RegisterSession(askPlanSID, "tok-ask-plan-1", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              askPlanSID,
			PrimaryProjectID:       &primaryProjID,
			WorktreePath:           canonPrimaryDir,
			Mode:                   "ask_plan",
			EditStrategyMode:       edit.ModeFuzzy4Stage,
			BlockShellFileMutation: true,
		},
		Profile:     stdProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession ask_plan: %v", err)
	}

	// 4d. Flow worker session (IsFlowWorker=true): read tools succeed; all 5 mutating admin tools are denied with zero state mutation.
	workerSID := "session-admin-flow-worker-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                workerSID,
		PrimaryProjectID:  &primaryProjID,
		Title:             "Flow Worker Session",
		Source:            "flow",
		TaskKind:          "feature",
		Mode:              "act",
		WorktreePath:      canonPrimaryDir,
		RoleID:            "implementer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "std-prof",
		AttentionState:    "running",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession flow_worker: %v", err)
	}
	if err := mcpSrv.RegisterSession(workerSID, "tok-flow-worker-1", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              workerSID,
			PrimaryProjectID:       &primaryProjID,
			WorktreePath:           canonPrimaryDir,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeFuzzy4Stage,
			BlockShellFileMutation: true,
		},
		Profile:      stdProf,
		TurnSeq:      1,
		IsFlowWorker: true,
		Interactive:  false,
	}); err != nil {
		t.Fatalf("RegisterSession flow_worker: %v", err)
	}

	restrictedSessions := []struct {
		sid       string
		label     string
		upsertID  string
		monogram  string
		wantError string
	}{
		{
			sid:       askPlanSID,
			label:     "ask_plan",
			upsertID:  "ask-plan-blocked",
			monogram:  "AP",
			wantError: policy.ErrReadOnlyMode.Error(),
		},
		{
			sid:       workerSID,
			label:     "flow_worker",
			upsertID:  "worker-blocked",
			monogram:  "FW",
			wantError: "workspace admin mutations are denied for flow worker sessions",
		},
	}
	for _, rs := range restrictedSessions {
		// Positive read controls: read-only workspace admin tools remain accessible.
		readSettings := callTool(rs.sid, "ace_settings_get", map[string]any{})
		if readSettings.IsError {
			t.Fatalf("%s ace_settings_get failed: %s", rs.label, readSettings.Content[0].Text)
		}
		var gotSettings settingsPayload
		if err := json.Unmarshal([]byte(readSettings.Content[0].Text), &gotSettings); err != nil {
			t.Fatalf("%s decode ace_settings_get: %v", rs.label, err)
		}
		if gotSettings.Revision != 1 || gotSettings.Settings.Theme != "tokyo-night" || gotSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 {
			t.Fatalf("%s unexpected ace_settings_get payload: %+v", rs.label, gotSettings)
		}

		readProjects := callTool(rs.sid, "ace_project_list", map[string]any{})
		if readProjects.IsError {
			t.Fatalf("%s ace_project_list failed: %s", rs.label, readProjects.Content[0].Text)
		}
		var gotProjects projectListPayload
		if err := json.Unmarshal([]byte(readProjects.Content[0].Text), &gotProjects); err != nil {
			t.Fatalf("%s decode ace_project_list: %v", rs.label, err)
		}
		if len(gotProjects.Projects) != 2 {
			t.Fatalf("%s unexpected ace_project_list len=%d, want 2: %+v", rs.label, len(gotProjects.Projects), gotProjects.Projects)
		}

		readCfg := callTool(rs.sid, "ace_project_config_get", map[string]any{"project_id": primaryProjID})
		if readCfg.IsError {
			t.Fatalf("%s ace_project_config_get failed: %s", rs.label, readCfg.Content[0].Text)
		}
		var gotCfg projectConfigPayload
		if err := json.Unmarshal([]byte(readCfg.Content[0].Text), &gotCfg); err != nil {
			t.Fatalf("%s decode ace_project_config_get: %v", rs.label, err)
		}
		if !gotCfg.Exists || len(gotCfg.Config.Gates) != 1 || gotCfg.Config.Gates[0].Name != "unit" {
			t.Fatalf("%s unexpected ace_project_config_get payload: %+v", rs.label, gotCfg)
		}

		// All 5 mutating workspace admin tools must be denied with IsError=true.
		deniedCalls := []struct {
			name string
			args map[string]any
		}{
			{"ace_settings_update", map[string]any{"theme": "gruvbox-dark", "agent_language": "en", "max_warm_workers": 2, "light_concurrency": 3, "heavy_concurrency": 1}},
			{"ace_project_upsert", map[string]any{"id": rs.upsertID, "monogram": rs.monogram, "root_path": extraDir}},
			{"ace_project_config_set", map[string]any{"project_id": primaryProjID, "raw_toml": "[policy]\nmax_subsystems_per_wave = 9\n"}},
			{"ace_session_projects_set", map[string]any{"linked_project_ids": []string{"linked-repo"}}},
			{"ace_project_delete", map[string]any{"id": "linked-repo"}},
		}
		for _, tc := range deniedCalls {
			res := callTool(rs.sid, tc.name, tc.args)
			if !res.IsError || !strings.Contains(res.Content[0].Text, rs.wantError) {
				t.Fatalf("%s must reject %s with IsError=true containing %q, got %+v", rs.label, tc.name, rs.wantError, res)
			}
		}
		assertAdminStateUnchanged(rs.label, 2, true, map[string]string{
			rs.sid:     "[]",
			activeSID:  `["linked-repo"]`,
			foreignSID: "[]",
		})
	}

	// 5. ace_project_delete rejects deletion while a running session links linked-repo (zero side effects),
	// then succeeds once no running session links it and prunes idle warm session links + live policy.
	busyDelRes := callTool(activeSID, "ace_project_delete", map[string]any{
		"id": "linked-repo",
	})
	if !busyDelRes.IsError || !strings.Contains(busyDelRes.Content[0].Text, "active session") || !strings.Contains(busyDelRes.Content[0].Text, activeSID) {
		t.Fatalf("expected ace_project_delete rejected while running session links linked-repo, got %+v", busyDelRes)
	}
	assertAdminStateUnchanged("busy linked-repo delete", 2, true, map[string]string{
		activeSID:  `["linked-repo"]`,
		foreignSID: "[]",
	})

	// Link linked-repo on idle warm session foreignSID so deleteProject proves DB pruning + live PolicyContext revocation.
	foreignLinkRes := callTool(foreignSID, "ace_session_projects_set", map[string]any{
		"linked_project_ids": []string{"linked-repo"},
	})
	if foreignLinkRes.IsError {
		t.Fatalf("foreign ace_session_projects_set failed: %s", foreignLinkRes.Content[0].Text)
	}
	foreignReadBeforeDel := callTool(foreignSID, "ace_read", map[string]any{
		"path": linkedFile,
		"mode": "raw",
	})
	if foreignReadBeforeDel.IsError || foreignReadBeforeDel.Content[0].Text != linkedContent {
		t.Fatalf("expected foreign ace_read on linked.txt before delete to succeed with %q, got %+v", linkedContent, foreignReadBeforeDel)
	}

	// Unlink linked-repo from the running caller session so no running/waiting_exec session references it.
	unlinkActiveRes := callTool(activeSID, "ace_session_projects_set", map[string]any{
		"linked_project_ids": []string{},
	})
	if unlinkActiveRes.IsError {
		t.Fatalf("active unlink ace_session_projects_set failed: %s", unlinkActiveRes.Content[0].Text)
	}

	delRes := callTool(activeSID, "ace_project_delete", map[string]any{
		"id": "linked-repo",
	})
	if delRes.IsError {
		t.Fatalf("ace_project_delete failed: %s", delRes.Content[0].Text)
	}
	var delPayload projectDeletePayload
	if err := json.Unmarshal([]byte(delRes.Content[0].Text), &delPayload); err != nil {
		t.Fatalf("decode ace_project_delete: %v", err)
	}
	if !delPayload.Deleted || delPayload.ProjectID != "linked-repo" ||
		len(delPayload.Projects) != 1 || delPayload.Projects[0].ID != primaryProjID ||
		len(delPayload.Projects[0].DefaultLinkedProjectIDs) != 0 {
		t.Fatalf("unexpected ace_project_delete payload: %+v", delPayload)
	}

	listAfterDelRes := callTool(activeSID, "ace_project_list", map[string]any{})
	if listAfterDelRes.IsError {
		t.Fatalf("ace_project_list after delete failed: %s", listAfterDelRes.Content[0].Text)
	}
	var projListAfterDel projectListPayload
	if err := json.Unmarshal([]byte(listAfterDelRes.Content[0].Text), &projListAfterDel); err != nil {
		t.Fatalf("decode ace_project_list after delete: %v", err)
	}
	if len(projListAfterDel.Projects) != 1 || projListAfterDel.Projects[0].ID != primaryProjID ||
		len(projListAfterDel.Projects[0].DefaultLinkedProjectIDs) != 0 {
		t.Fatalf("expected linked-repo gone from ace_project_list, got %+v", projListAfterDel.Projects)
	}
	for _, sid := range []string{activeSID, foreignSID} {
		var dbLinked string
		if err := store.Reader().QueryRowContext(ctx, `SELECT linked_project_ids FROM sessions WHERE id = ?;`, sid).Scan(&dbLinked); err != nil {
			t.Fatalf("query session %s linked_project_ids after delete: %v", sid, err)
		}
		if dbLinked != "[]" {
			t.Fatalf("session %s linked_project_ids after project delete = %q, want %q", sid, dbLinked, "[]")
		}
		readAfterDelete := callTool(sid, "ace_read", map[string]any{
			"path": linkedFile,
			"mode": "raw",
		})
		if !readAfterDelete.IsError {
			t.Fatalf("expected ace_read on deleted linked-repo denied immediately for %s, got %+v", sid, readAfterDelete)
		}
	}

	// 6. Read-only profile (edit.ModeReadOnly): read tools succeed, all 5 mutating tools fail with IsError=true.
	roSID := "session-admin-readonly-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                roSID,
		PrimaryProjectID:  &primaryProjID,
		Title:             "Read-Only Reviewer Session",
		Source:            "web",
		TaskKind:          "review",
		Mode:              "act",
		WorktreePath:      canonPrimaryDir,
		RoleID:            "reviewer",
		EngineID:          "stub",
		ModelID:           "m1",
		BehaviorProfileID: "ro-prof",
		AttentionState:    "idle",
		UpdatedAt:         time.Now().Unix(),
	}); err != nil {
		t.Fatalf("InsertSession readonly: %v", err)
	}
	if err := mcpSrv.RegisterSession(roSID, "tok-readonly-1", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:              roSID,
			PrimaryProjectID:       &primaryProjID,
			WorktreePath:           canonPrimaryDir,
			Mode:                   "act",
			EditStrategyMode:       edit.ModeReadOnly,
			BlockShellFileMutation: true,
		},
		Profile:     roProf,
		TurnSeq:     1,
		Interactive: true,
	}); err != nil {
		t.Fatalf("RegisterSession readonly: %v", err)
	}

	roTools := listToolNames(roSID)
	for _, want := range []string{"ace_project_config_get", "ace_project_list", "ace_settings_get"} {
		if !slices.Contains(roTools, want) {
			t.Fatalf("read-only tools/list missing %q: %v", want, roTools)
		}
	}
	for _, forbidden := range []string{
		"ace_project_config_set",
		"ace_project_delete",
		"ace_project_upsert",
		"ace_session_projects_set",
		"ace_settings_update",
	} {
		if slices.Contains(roTools, forbidden) {
			t.Fatalf("read-only tools/list unexpectedly exposed mutating tool %q: %v", forbidden, roTools)
		}
	}

	roSettingsRes := callTool(roSID, "ace_settings_get", map[string]any{})
	if roSettingsRes.IsError {
		t.Fatalf("read-only ace_settings_get failed: %s", roSettingsRes.Content[0].Text)
	}
	var roSettings settingsPayload
	if err := json.Unmarshal([]byte(roSettingsRes.Content[0].Text), &roSettings); err != nil {
		t.Fatalf("decode read-only ace_settings_get: %v", err)
	}
	if roSettings.Revision != 1 || roSettings.Settings.Theme != "tokyo-night" ||
		roSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 {
		t.Fatalf("unexpected read-only ace_settings_get payload: %+v", roSettings)
	}

	roProjListRes := callTool(roSID, "ace_project_list", map[string]any{})
	if roProjListRes.IsError {
		t.Fatalf("read-only ace_project_list failed: %s", roProjListRes.Content[0].Text)
	}
	var roProjList projectListPayload
	if err := json.Unmarshal([]byte(roProjListRes.Content[0].Text), &roProjList); err != nil {
		t.Fatalf("decode read-only ace_project_list: %v", err)
	}
	if len(roProjList.Projects) != 1 || roProjList.Projects[0].ID != primaryProjID {
		t.Fatalf("unexpected read-only ace_project_list: %+v", roProjList.Projects)
	}

	roProjCfgRes := callTool(roSID, "ace_project_config_get", map[string]any{
		"project_id": primaryProjID,
	})
	if roProjCfgRes.IsError {
		t.Fatalf("read-only ace_project_config_get failed: %s", roProjCfgRes.Content[0].Text)
	}
	var roProjCfg projectConfigPayload
	if err := json.Unmarshal([]byte(roProjCfgRes.Content[0].Text), &roProjCfg); err != nil {
		t.Fatalf("decode read-only ace_project_config_get: %v", err)
	}
	if !roProjCfg.Exists || len(roProjCfg.Config.Gates) != 1 || roProjCfg.Config.Gates[0].Name != "unit" {
		t.Fatalf("unexpected read-only ace_project_config_get: %+v", roProjCfg)
	}

	mutatingCalls := []struct {
		name string
		args map[string]any
	}{
		{"ace_settings_update", map[string]any{"theme": "gruvbox-dark", "max_warm_workers": 2}},
		{"ace_project_upsert", map[string]any{"id": "ro-blocked", "monogram": "RB", "root_path": linkedDir}},
		{"ace_project_delete", map[string]any{"id": primaryProjID}},
		{"ace_project_config_set", map[string]any{"project_id": primaryProjID, "raw_toml": "[policy]\nmax_subsystems_per_wave = 9\n"}},
		{"ace_session_projects_set", map[string]any{"linked_project_ids": []string{}}},
	}
	for _, tc := range mutatingCalls {
		res := callTool(roSID, tc.name, tc.args)
		if !res.IsError {
			t.Fatalf("read-only profile must reject %s with IsError=true, got %+v", tc.name, res)
		}
	}

	// Verify zero side effects from rejected read-only mutating calls.
	assertAdminStateUnchanged("read-only rejected calls", 1, false, map[string]string{
		roSID:     "[]",
		activeSID: "[]",
	})
}
