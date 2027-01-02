package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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

func assertStoreForeignKeysEnabled(t *testing.T, ctx context.Context, store *db.Store) {
	t.Helper()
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
}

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
	homeDir := filepath.Join(tmp, "home")
	configDir := filepath.Join(homeDir, ".config", "ace-lab")
	xdgDataDir := filepath.Join(homeDir, ".local", "share")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_DATA_HOME", xdgDataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	for _, d := range []string{homeDir, configDir, xdgDataDir, dataDir, runDir, repoDir} {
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
	assertStoreForeignKeysEnabled(t, ctx, store)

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

	// 1. Reject repo_path outside configured projects with zero DB side effects.
	badRepo := callMCP("ace_flow_create", map[string]any{
		"title": "Bad Repo",
		"nodes": []map[string]any{
			{"id": "n1", "kind": "exec", "repo_path": "/etc", "title": "Escape", "prompt_spec": "true"},
		},
	})
	if !badRepo.IsError || !strings.Contains(badRepo.Content[0].Text, "repo_path") {
		t.Fatalf("expected out-of-project repo_path rejected, got %+v", badRepo)
	}
	var badRuns, badNodes int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_runs;`).Scan(&badRuns); err != nil {
		t.Fatalf("count flow_runs after bad repo: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&badNodes); err != nil {
		t.Fatalf("count flow_nodes after bad repo: %v", err)
	}
	if badRuns != 0 || badNodes != 0 {
		t.Fatalf("rejected ace_flow_create mutated DB: flow_runs=%d flow_nodes=%d, want 0 and 0", badRuns, badNodes)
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
	execRouter := &gate.ExecutionRouter{Local: localExec}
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
			ProjectsCount                      int `json:"projects_count"`
			DefaultMaxWarmWorkers              int `json:"default_max_warm_workers"`
			DefaultLightConcurrency            int `json:"default_light_concurrency"`
			DefaultHeavyConcurrency            int `json:"default_heavy_concurrency"`
			EffectiveMaxWarmWorkers            int `json:"effective_max_warm_workers"`
			EffectiveLightConcurrency          int `json:"effective_light_concurrency"`
			EffectiveHeavyConcurrency          int `json:"effective_heavy_concurrency"`
			DefaultFlowSessionRetentionHours   int `json:"default_flow_session_retention_hours"`
			DefaultFlowNodeRetentionHours      int `json:"default_flow_node_retention_hours"`
			DefaultFlowNodeAutoDismissHours    int `json:"default_flow_node_auto_dismiss_hours"`
			DefaultSessionAutoArchiveHours     int `json:"default_session_auto_archive_hours"`
			EffectiveFlowSessionRetentionHours int `json:"effective_flow_session_retention_hours"`
			EffectiveFlowNodeRetentionHours    int `json:"effective_flow_node_retention_hours"`
			EffectiveFlowNodeAutoDismissHours  int `json:"effective_flow_node_auto_dismiss_hours"`
			EffectiveSessionAutoArchiveHours   int `json:"effective_session_auto_archive_hours"`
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
		initialSettings.Settings.FlowSessionRetentionHours != 0 ||
		initialSettings.Settings.FlowNodeRetentionHours != 0 ||
		initialSettings.Settings.FlowNodeAutoDismissHours != 0 ||
		initialSettings.Settings.SessionAutoArchiveHours != 0 ||
		initialSettings.SystemInfo.EffectiveMaxWarmWorkers != 3 ||
		initialSettings.SystemInfo.EffectiveLightConcurrency != 2 ||
		initialSettings.SystemInfo.EffectiveHeavyConcurrency != 1 ||
		initialSettings.SystemInfo.DefaultFlowSessionRetentionHours != 72 ||
		initialSettings.SystemInfo.DefaultFlowNodeRetentionHours != 168 ||
		initialSettings.SystemInfo.DefaultFlowNodeAutoDismissHours != 24 ||
		initialSettings.SystemInfo.DefaultSessionAutoArchiveHours != 0 ||
		initialSettings.SystemInfo.EffectiveFlowSessionRetentionHours != 72 ||
		initialSettings.SystemInfo.EffectiveFlowNodeRetentionHours != 168 ||
		initialSettings.SystemInfo.EffectiveFlowNodeAutoDismissHours != 24 ||
		initialSettings.SystemInfo.EffectiveSessionAutoArchiveHours != 0 {
		t.Fatalf("unexpected initial settings payload: %+v", initialSettings)
	}
	if fsSec, fnSec, fnDismissSec, sessArchSec := srv.EffectiveRetention(); fsSec != 72*3600 || fnSec != 168*3600 || fnDismissSec != 24*3600 || sessArchSec != 0 {
		t.Fatalf("initial srv.EffectiveRetention() = (%d, %d, %d, %d), want (%d, %d, %d, 0)",
			fsSec, fnSec, fnDismissSec, sessArchSec, 72*3600, 168*3600, 24*3600)
	}

	updSettingsRes := callTool(activeSID, "ace_settings_update", map[string]any{
		"theme":                        "tokyo-night",
		"agent_language":               "ja",
		"max_warm_workers":             5,
		"light_concurrency":            6,
		"heavy_concurrency":            2,
		"flow_session_retention_hours": 48,
		"flow_node_retention_hours":    336,
		"flow_node_auto_dismiss_hours": 12,
		"session_auto_archive_hours":   720,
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
		updatedSettings.Settings.FlowSessionRetentionHours != 48 ||
		updatedSettings.Settings.FlowNodeRetentionHours != 336 ||
		updatedSettings.Settings.FlowNodeAutoDismissHours != 12 ||
		updatedSettings.Settings.SessionAutoArchiveHours != 720 ||
		updatedSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 ||
		updatedSettings.SystemInfo.EffectiveLightConcurrency != 6 ||
		updatedSettings.SystemInfo.EffectiveHeavyConcurrency != 2 ||
		updatedSettings.SystemInfo.DefaultFlowSessionRetentionHours != 72 ||
		updatedSettings.SystemInfo.DefaultFlowNodeRetentionHours != 168 ||
		updatedSettings.SystemInfo.DefaultFlowNodeAutoDismissHours != 24 ||
		updatedSettings.SystemInfo.DefaultSessionAutoArchiveHours != 0 ||
		updatedSettings.SystemInfo.EffectiveFlowSessionRetentionHours != 48 ||
		updatedSettings.SystemInfo.EffectiveFlowNodeRetentionHours != 336 ||
		updatedSettings.SystemInfo.EffectiveFlowNodeAutoDismissHours != 12 ||
		updatedSettings.SystemInfo.EffectiveSessionAutoArchiveHours != 720 {
		t.Fatalf("unexpected updated settings payload: %+v", updatedSettings)
	}
	if got := acpMgr.MaxWarmWorkers(); got != 5 {
		t.Fatalf("acpMgr.MaxWarmWorkers() = %d, want 5", got)
	}
	if gotLight, gotHeavy := localExec.ConcurrencyLimits(); gotLight != 6 || gotHeavy != 2 {
		t.Fatalf("localExec.ConcurrencyLimits() = (%d, %d), want (6, 2)", gotLight, gotHeavy)
	}
	if fsSec, fnSec, fnDismissSec, sessArchSec := srv.EffectiveRetention(); fsSec != 48*3600 || fnSec != 336*3600 || fnDismissSec != 12*3600 || sessArchSec != 720*3600 {
		t.Fatalf("updated srv.EffectiveRetention() = (%d, %d, %d, %d), want (%d, %d, %d, %d)",
			fsSec, fnSec, fnDismissSec, sessArchSec, 48*3600, 336*3600, 12*3600, 720*3600)
	}
	persistedSettings, foundSettings, err := store.LoadUserSettings(ctx)
	if err != nil {
		t.Fatalf("LoadUserSettings: %v", err)
	}
	if !foundSettings || persistedSettings.Theme != "tokyo-night" || persistedSettings.AgentLanguage != "ja" ||
		persistedSettings.MaxWarmWorkers != 5 || persistedSettings.LightConcurrency != 6 || persistedSettings.HeavyConcurrency != 2 ||
		persistedSettings.FlowSessionRetentionHours != 48 || persistedSettings.FlowNodeRetentionHours != 336 ||
		persistedSettings.FlowNodeAutoDismissHours != 12 || persistedSettings.SessionAutoArchiveHours != 720 {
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
			curSettings.MaxWarmWorkers != 5 || curSettings.LightConcurrency != 6 || curSettings.HeavyConcurrency != 2 ||
			curSettings.FlowSessionRetentionHours != 48 || curSettings.FlowNodeRetentionHours != 336 ||
			curSettings.FlowNodeAutoDismissHours != 12 || curSettings.SessionAutoArchiveHours != 720 {
			t.Fatalf("%s mutated in-memory settings: rev=%d settings=%+v", label, curRev, curSettings)
		}
		persisted, found, lerr := store.LoadUserSettings(ctx)
		if lerr != nil {
			t.Fatalf("%s LoadUserSettings: %v", label, lerr)
		}
		if !found || persisted.Theme != "tokyo-night" || persisted.AgentLanguage != "ja" ||
			persisted.MaxWarmWorkers != 5 || persisted.LightConcurrency != 6 || persisted.HeavyConcurrency != 2 ||
			persisted.FlowSessionRetentionHours != 48 || persisted.FlowNodeRetentionHours != 336 ||
			persisted.FlowNodeAutoDismissHours != 12 || persisted.SessionAutoArchiveHours != 720 {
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
		if gotSettings.Revision != 1 || gotSettings.Settings.Theme != "tokyo-night" || gotSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 ||
			gotSettings.Settings.FlowSessionRetentionHours != 48 || gotSettings.Settings.FlowNodeRetentionHours != 336 ||
			gotSettings.Settings.FlowNodeAutoDismissHours != 12 || gotSettings.Settings.SessionAutoArchiveHours != 720 ||
			gotSettings.SystemInfo.EffectiveFlowSessionRetentionHours != 48 || gotSettings.SystemInfo.EffectiveFlowNodeRetentionHours != 336 ||
			gotSettings.SystemInfo.EffectiveFlowNodeAutoDismissHours != 12 || gotSettings.SystemInfo.EffectiveSessionAutoArchiveHours != 720 {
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
			wantErr := rs.wantError
			if rs.label == "flow_worker" && tc.name == "ace_session_projects_set" {
				wantErr = `tool "ace_session_projects_set" is disabled for flow worker`
			}
			res := callTool(rs.sid, tc.name, tc.args)
			if !res.IsError || !strings.Contains(res.Content[0].Text, wantErr) {
				t.Fatalf("%s must reject %s with IsError=true containing %q, got %+v", rs.label, tc.name, wantErr, res)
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
		roSettings.SystemInfo.EffectiveMaxWarmWorkers != 5 ||
		roSettings.Settings.FlowSessionRetentionHours != 48 ||
		roSettings.Settings.FlowNodeRetentionHours != 336 ||
		roSettings.Settings.FlowNodeAutoDismissHours != 12 ||
		roSettings.Settings.SessionAutoArchiveHours != 720 ||
		roSettings.SystemInfo.EffectiveFlowSessionRetentionHours != 48 ||
		roSettings.SystemInfo.EffectiveFlowNodeRetentionHours != 336 ||
		roSettings.SystemInfo.EffectiveFlowNodeAutoDismissHours != 12 ||
		roSettings.SystemInfo.EffectiveSessionAutoArchiveHours != 720 {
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

type flowTestControlledDriver struct {
	mu          sync.Mutex
	promptFn    func(ctx context.Context, sessionID string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error)
	promptCalls atomic.Int64
}

func (c *flowTestControlledDriver) setPromptFn(fn func(ctx context.Context, sessionID string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error)) {
	c.mu.Lock()
	c.promptFn = fn
	c.mu.Unlock()
}

type flowTestSessionDriver struct {
	ctrl      *flowTestControlledDriver
	sessionID string
}

func (d *flowTestSessionDriver) PID() int            { return 0 }
func (d *flowTestSessionDriver) LastUsed() time.Time { return time.Now() }
func (d *flowTestSessionDriver) Touch()              {}
func (d *flowTestSessionDriver) Close()              {}
func (d *flowTestSessionDriver) NewSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "acp:" + d.sessionID, nil
}
func (d *flowTestSessionDriver) LoadSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	return p.ProviderSessionID, nil
}
func (d *flowTestSessionDriver) ForkSession(context.Context, acp.DriverSessionParams) (string, error) {
	return "", acp.ErrForkUnsupported
}
func (d *flowTestSessionDriver) Prompt(ctx context.Context, _ string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	d.ctrl.promptCalls.Add(1)
	d.ctrl.mu.Lock()
	fn := d.ctrl.promptFn
	d.ctrl.mu.Unlock()
	if fn != nil {
		return fn(ctx, d.sessionID, blocks)
	}
	snippet := ""
	if len(blocks) > 0 {
		snippet = blocks[0].Text[:min(40, len(blocks[0].Text))]
	}
	return acp.SessionPromptResult{
		StopReason: "end_turn",
		Text:       "Implemented node cleanly: " + snippet,
	}, nil
}
func (d *flowTestSessionDriver) Steer(context.Context, string, string) (bool, error) {
	return false, nil
}
func (d *flowTestSessionDriver) CancelSession(string) error { return nil }

type flowMCPTestHarness struct {
	t          *testing.T
	ctx        context.Context
	tmp        string
	dataDir    string
	runDir     string
	repoDir    string
	projID     string
	chatSID    string
	prof       config.ModelBehaviorProfile
	store      *db.Store
	bus        *notify.EventBus
	mcpSrv     *mcp.Server
	acpMgr     *acp.WorkerManager
	localExec  *gate.LocalExecutor
	flowRunner *daemonFlowAgentRunner
	flowEng    *flow.FlowEngine
	flowCtrl   *daemonFlowController
	driver     *flowTestControlledDriver
}

func (h *flowMCPTestHarness) callMCPAs(sessionID, name string, args any) mcp.CallToolResult {
	h.t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		h.t.Fatalf("marshal args for %s: %v", name, err)
	}
	params, err := json.Marshal(map[string]any{
		"name":      name,
		"arguments": json.RawMessage(rawArgs),
	})
	if err != nil {
		h.t.Fatalf("marshal params for %s: %v", name, err)
	}
	resp := h.mcpSrv.HandleRPC(h.ctx, sessionID, mcp.RPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  params,
	})
	if resp.Error != nil {
		h.t.Fatalf("MCP RPC error on %s (%s): %+v", name, sessionID, resp.Error)
	}
	res, ok := resp.Result.(mcp.CallToolResult)
	if !ok {
		h.t.Fatalf("unexpected RPC result type for %s: %T", name, resp.Result)
	}
	if len(res.Content) == 0 {
		h.t.Fatalf("empty MCP content for %s", name)
	}
	return res
}

func (h *flowMCPTestHarness) callMCP(name string, args any) mcp.CallToolResult {
	h.t.Helper()
	return h.callMCPAs(h.chatSID, name, args)
}

func (h *flowMCPTestHarness) countFlowGraph() (runs, nodes, edges int) {
	h.t.Helper()
	if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT COUNT(*) FROM flow_runs;`).Scan(&runs); err != nil {
		h.t.Fatalf("count flow_runs: %v", err)
	}
	if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT COUNT(*) FROM flow_nodes;`).Scan(&nodes); err != nil {
		h.t.Fatalf("count flow_nodes: %v", err)
	}
	if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT COUNT(*) FROM flow_edges;`).Scan(&edges); err != nil {
		h.t.Fatalf("count flow_edges: %v", err)
	}
	return runs, nodes, edges
}

func waitForBusEvent(t *testing.T, sub *notify.Subscription, timeout time.Duration, desc string, match func(notify.Event) bool) notify.Event {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		select {
		case <-waitCtx.Done():
			t.Fatalf("timed out after %v waiting for EventBus event: %s", timeout, desc)
		case ev, ok := <-sub.C():
			if !ok {
				t.Fatalf("EventBus subscription closed while waiting for: %s", desc)
			}
			if match(ev) {
				return ev
			}
		}
	}
}

func findFlowNode(t *testing.T, info mcp.FlowRunInfo, nodeID string) mcp.FlowNodeInfo {
	t.Helper()
	for _, n := range info.Nodes {
		if n.ID == nodeID {
			return n
		}
	}
	t.Fatalf("node %q not found in FlowRunInfo %+v", nodeID, info)
	return mcp.FlowNodeInfo{}
}

func newFlowMCPTestHarness(t *testing.T, clock config.Clock) *flowMCPTestHarness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	configDir := filepath.Join(homeDir, ".config", "ace-lab")
	xdgDataDir := filepath.Join(homeDir, ".local", "share")
	dataDir := filepath.Join(tmp, "data")
	runDir := filepath.Join(tmp, "run")
	repoDir := filepath.Join(tmp, "repo")

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("XDG_DATA_HOME", xdgDataDir)
	t.Setenv("XDG_RUNTIME_DIR", runDir)

	for _, d := range []string{homeDir, configDir, xdgDataDir, dataDir, runDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	canonRepoDir, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatalf("eval repoDir: %v", err)
	}
	canonDataDir, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		t.Fatalf("eval dataDir: %v", err)
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = canonRepoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, gerr := cmd.CombinedOutput(); gerr != nil {
			t.Fatalf("git %v: %v: %s", args, gerr, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(canonRepoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	blobStore, err := blobs.NewStore(filepath.Join(canonDataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(canonDataDir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	projID := "sample-repo"
	if _, err := store.Writer().ExecContext(ctx,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES (?, 'SR', 'app', 'Sample Repo', ?, '[]', 'aqua', ?);`,
		projID, canonRepoDir, time.Now().Unix(),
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
			DataDir:    canonDataDir,
			RuntimeDir: runDir,
			Projects: []config.ProjectConfig{{
				ID:            projID,
				Monogram:      "SR",
				CategoryGlyph: "app",
				DisplayName:   "Sample Repo",
				RootPath:      canonRepoDir,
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

	bus := notify.NewEventBus(128)
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(configDir), policy.WithHomeDir(homeDir))
	mcpSrv := mcp.NewServer(store, blobStore, broker)
	drv := &flowTestControlledDriver{}
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithDriverFactory("flow_stub", func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			return &flowTestSessionDriver{ctrl: drv, sessionID: cfg.SessionID}, nil
		}),
	)
	localExec := gate.NewLocalExecutor(config.ExecutionConfig{
		LightConcurrency:  4,
		HeavyConcurrency:  2,
		QueueWaitTimeoutS: 30,
		SyncExecTimeoutS:  30,
		ActivityTimeoutS:  30,
	})
	t.Cleanup(func() {
		if serr := localExec.Shutdown(ctx); serr != nil {
			t.Errorf("localExec.Shutdown: %v", serr)
		}
	})
	t.Cleanup(func() {
		acpMgr.Shutdown(ctx)
	})

	flowRunner := newDaemonFlowAgentRunner(store, bus, acpMgr, mcpSrv, bundle, configDir, filepath.Join(runDir, "ipc.sock"), "ace-lab")
	engOpts := []flow.EngineOption{
		flow.WithWorktreesRoot(filepath.Join(canonDataDir, "worktrees")),
		flow.WithBackend(localExec),
		flow.WithAgentRunner(flowRunner),
		flow.WithEventBus(bus),
	}
	if clock != nil {
		engOpts = append(engOpts, flow.WithClock(clock))
	}
	flowEng, err := flow.NewFlowEngine(store, engOpts...)
	if err != nil {
		t.Fatalf("NewFlowEngine: %v", err)
	}
	flowCtrl := newDaemonFlowController(flowEng, bundle, store, bus)
	t.Cleanup(func() {
		flowCtrl.Shutdown()
	})
	if err := mcpSrv.SetFlowController(flowCtrl); err != nil {
		t.Fatalf("SetFlowController: %v", err)
	}

	chatSID := "chat-origin-1"
	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                chatSID,
		PrimaryProjectID:  &projID,
		Title:             "Origin Chat",
		Source:            "web",
		TaskKind:          "feature",
		Mode:              "act",
		WorktreePath:      canonRepoDir,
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
			WorktreePath:     canonRepoDir,
			Mode:             "act",
			EditStrategyMode: "acp_native",
		},
		Profile: prof,
		TurnSeq: 1,
	}); err != nil {
		t.Fatalf("RegisterSession chat: %v", err)
	}

	return &flowMCPTestHarness{
		t: t, ctx: ctx, tmp: tmp, dataDir: canonDataDir, runDir: runDir, repoDir: canonRepoDir,
		projID: projID, chatSID: chatSID, prof: prof, store: store, bus: bus, mcpSrv: mcpSrv,
		acpMgr: acpMgr, localExec: localExec, flowRunner: flowRunner, flowEng: flowEng,
		flowCtrl: flowCtrl, driver: drv,
	}
}

func TestDaemonFlowAddNodesHappyPathsReopenAndLiveInjection(t *testing.T) {
	t.Run("reopen_completed_run_inherits_project_and_repo", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Initial 2-wave run",
			"nodes": []map[string]any{
				{"id": "impl", "kind": "agent", "title": "Implement", "prompt_spec": "Build feature"},
				{"id": "verify", "kind": "exec", "title": "Verify", "prompt_spec": "test -f README.md && printf 'initial-ok'", "depends_on": []string{"impl"}},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create response: %v", err)
		}

		wait1Res := h.callMCP("ace_flow_wait", map[string]any{"timeout_sec": 30})
		if wait1Res.IsError {
			t.Fatalf("initial ace_flow_wait failed: %s", wait1Res.Content[0].Text)
		}
		var done1 mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(wait1Res.Content[0].Text), &done1); err != nil {
			t.Fatalf("decode initial wait: %v", err)
		}
		if done1.Status != "completed" || done1.TotalWaves != 2 || done1.FinishedAt == nil {
			t.Fatalf("unexpected initial completed run: %+v", done1)
		}

		// Append follow-up agent -> exec nodes omitting run_id, project_id, and repo_path.
		addRes := h.callMCP("ace_flow_add_nodes", map[string]any{
			"nodes": []map[string]any{
				{"id": "followup-agent", "kind": "agent", "title": "Follow-up agent", "prompt_spec": "Add follow-up polish", "depends_on": []string{"verify"}},
				{"id": "followup-exec", "kind": "exec", "title": "Follow-up verify", "prompt_spec": "test -f README.md && printf 'reopened-followup-ok'", "depends_on": []string{"followup-agent"}},
			},
		})
		if addRes.IsError {
			t.Fatalf("ace_flow_add_nodes failed: %s", addRes.Content[0].Text)
		}
		var added mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(addRes.Content[0].Text), &added); err != nil {
			t.Fatalf("decode ace_flow_add_nodes response: %v", err)
		}
		if added.ID != created.ID || added.Status != "queued" || added.FinishedAt != nil || added.TotalWaves != 4 {
			t.Fatalf("expected reopened queued run with 4 waves, got %+v", added)
		}
		for _, nid := range []string{"followup-agent", "followup-exec"} {
			n := findFlowNode(t, added, nid)
			if n.ProjectID == nil || *n.ProjectID != h.projID {
				t.Fatalf("node %s project_id = %v, want %q", nid, n.ProjectID, h.projID)
			}
			if n.RepoPath != h.repoDir {
				t.Fatalf("node %s repo_path = %q, want %q", nid, n.RepoPath, h.repoDir)
			}
		}

		wait2Res := h.callMCP("ace_flow_wait", map[string]any{"run_id": created.ID, "timeout_sec": 30})
		if wait2Res.IsError {
			t.Fatalf("reopened ace_flow_wait failed: %s", wait2Res.Content[0].Text)
		}
		var done2 mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(wait2Res.Content[0].Text), &done2); err != nil {
			t.Fatalf("decode reopened wait: %v", err)
		}
		if done2.Status != "completed" || done2.FinishedAt == nil || done2.TotalWaves != 4 || len(done2.Nodes) != 4 || len(done2.Edges) != 3 {
			t.Fatalf("unexpected reopened completed run: %+v", done2)
		}
		fa := findFlowNode(t, done2, "followup-agent")
		fe := findFlowNode(t, done2, "followup-exec")
		wantBranch := "ace/flow-" + created.ID + "-followup-agent"
		if fa.Status != "done" || fa.WorktreePath == "" || fa.GitBranch != wantBranch {
			t.Fatalf("unexpected followup-agent node: %+v (want branch %q)", fa, wantBranch)
		}
		if fe.Status != "done" || fe.WorktreePath != fa.WorktreePath || fe.ExitCode == nil || *fe.ExitCode != 0 || fe.LastSummary != "reopened-followup-ok" {
			t.Fatalf("unexpected followup-exec node: %+v", fe)
		}

		// Verify SQLite persistence of inherited project_id, repo_path, and final status.
		var dbRunStatus string
		var dbTotalWaves int
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT status, total_waves FROM flow_runs WHERE id = ?;`, created.ID).Scan(&dbRunStatus, &dbTotalWaves); err != nil {
			t.Fatalf("query reopened flow_run: %v", err)
		}
		if dbRunStatus != "completed" || dbTotalWaves != 4 {
			t.Fatalf("SQLite flow_run = (%q, waves=%d), want (completed, 4)", dbRunStatus, dbTotalWaves)
		}
		var dbProj, dbRepo, dbNodeStatus string
		if err := h.store.Reader().QueryRowContext(h.ctx,
			`SELECT project_id, repo_path, status FROM flow_nodes WHERE run_id = ? AND id = ?;`,
			created.ID, "followup-exec",
		).Scan(&dbProj, &dbRepo, &dbNodeStatus); err != nil {
			t.Fatalf("query followup-exec row: %v", err)
		}
		if dbProj != h.projID || dbRepo != h.repoDir || dbNodeStatus != "done" {
			t.Fatalf("SQLite followup-exec = (%q, %q, %q), want (%q, %q, done)", dbProj, dbRepo, dbNodeStatus, h.projID, h.repoDir)
		}
	})

	t.Run("live_injection_into_active_run_without_restart", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)

		startedCh := make(chan struct{}, 1)
		releaseCh := make(chan struct{})
		h.driver.setPromptFn(func(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
			select {
			case startedCh <- struct{}{}:
			default:
			}
			select {
			case <-releaseCh:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "gate-agent released cleanly"}, nil
			case <-ctx.Done():
				return acp.SessionPromptResult{}, ctx.Err()
			}
		})

		sub := h.bus.Subscribe(128)
		defer sub.Close()

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Active blocking flow",
			"nodes": []map[string]any{
				{"id": "gate-agent", "kind": "agent", "title": "Blocking agent", "prompt_spec": "Hold until released"},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create: %v", err)
		}

		// Wait deterministically until gate-agent is executing inside ExecuteRun.
		startWaitCtx, cancelStartWait := context.WithTimeout(h.ctx, 15*time.Second)
		defer cancelStartWait()
		select {
		case <-startedCh:
		case <-startWaitCtx.Done():
			t.Fatal("timed out waiting for gate-agent to enter Prompt")
		}

		// Inject live-sibling (no deps -> runs immediately while gate-agent is blocked)
		// and live-after (depends on both gate-agent and live-sibling).
		addRes := h.callMCP("ace_flow_add_nodes", map[string]any{
			"run_id": created.ID,
			"nodes": []map[string]any{
				{"id": "live-sibling", "kind": "exec", "title": "Live sibling exec", "prompt_spec": "printf 'live-injected-sibling'"},
				{"id": "live-after", "kind": "exec", "title": "Live join exec", "prompt_spec": "printf 'live-injected-after'", "depends_on": []string{"gate-agent", "live-sibling"}},
			},
		})
		if addRes.IsError {
			t.Fatalf("live ace_flow_add_nodes failed: %s", addRes.Content[0].Text)
		}
		var added mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(addRes.Content[0].Text), &added); err != nil {
			t.Fatalf("decode live add response: %v", err)
		}
		if added.Status != "running" || added.TotalWaves != 2 {
			t.Fatalf("expected active running flow with 2 waves after live inject, got %+v", added)
		}
		for _, nid := range []string{"live-sibling", "live-after"} {
			n := findFlowNode(t, added, nid)
			if n.ProjectID == nil || *n.ProjectID != h.projID || n.RepoPath != h.repoDir {
				t.Fatalf("live-injected node %s missing inherited project/repo: %+v", nid, n)
			}
		}

		runningSummary := fmt.Sprintf("flow %s running", created.ID)
		completedSummary := fmt.Sprintf("flow %s completed", created.ID)
		resumeErrPrefix := fmt.Sprintf("flow %s resume error:", created.ID)
		runningCount := 0
		completedCount := 0
		recordEv := func(ev notify.Event) {
			if ev.Kind == "flow_progress" && ev.Payload == created.ID {
				switch {
				case ev.Summary == runningSummary:
					runningCount++
				case ev.Summary == completedSummary:
					completedCount++
				case strings.HasPrefix(ev.Summary, resumeErrPrefix):
					t.Errorf("unexpected resume error during live injection: %s", ev.Summary)
				}
			}
		}

		// Proves injectedLive==true: live-sibling executes and finishes WHILE gate-agent is still blocked.
		waitForBusEvent(t, sub, 15*time.Second, "live-sibling done before gate-agent release", func(ev notify.Event) bool {
			recordEv(ev)
			return ev.Kind == "flow_node_done" && ev.Payload == "live-sibling"
		})

		midRes := h.callMCP("ace_flow_get", map[string]any{"run_id": created.ID})
		if midRes.IsError {
			t.Fatalf("mid-flight ace_flow_get failed: %s", midRes.Content[0].Text)
		}
		var mid mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(midRes.Content[0].Text), &mid); err != nil {
			t.Fatalf("decode mid-flight get: %v", err)
		}
		if mid.Status != "running" ||
			findFlowNode(t, mid, "gate-agent").Status != "running" ||
			findFlowNode(t, mid, "live-sibling").Status != "done" ||
			findFlowNode(t, mid, "live-after").Status != "queued" {
			t.Fatalf("unexpected mid-flight live-injection snapshot: %+v", mid)
		}

		close(releaseCh)

		waitForBusEvent(t, sub, 15*time.Second, "live-injected run completed", func(ev notify.Event) bool {
			recordEv(ev)
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && ev.Summary == completedSummary
		})

		waitRes := h.callMCP("ace_flow_wait", map[string]any{"run_id": created.ID, "timeout_sec": 30})
		if waitRes.IsError {
			t.Fatalf("ace_flow_wait after live injection failed: %s", waitRes.Content[0].Text)
		}
		var finished mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(waitRes.Content[0].Text), &finished); err != nil {
			t.Fatalf("decode finished live flow: %v", err)
		}
		if finished.Status != "completed" || len(finished.Nodes) != 3 || len(finished.Edges) != 2 {
			t.Fatalf("unexpected finished live flow: %+v", finished)
		}
		if findFlowNode(t, finished, "gate-agent").Status != "done" ||
			findFlowNode(t, finished, "live-sibling").LastSummary != "live-injected-sibling" ||
			findFlowNode(t, finished, "live-after").LastSummary != "live-injected-after" {
			t.Fatalf("unexpected final live node states: %+v", finished.Nodes)
		}

		// Wait for all controller background goroutines and drain remaining bus events to prove zero restart.
		h.flowCtrl.Shutdown()
		for {
			select {
			case ev, ok := <-sub.C():
				if !ok {
					goto drained
				}
				recordEv(ev)
			default:
				goto drained
			}
		}
	drained:
		if runningCount != 1 || completedCount != 1 {
			t.Fatalf("live injection should execute in single run without restart: runningEvents=%d completedEvents=%d, want 1 and 1", runningCount, completedCount)
		}
	})
}

func TestDaemonFlowAddNodesRejectionsZeroDBSideEffects(t *testing.T) {
	h := newFlowMCPTestHarness(t, nil)

	// Seed a completed base run.
	createBase := h.callMCP("ace_flow_create", map[string]any{
		"title": "Completed base run",
		"nodes": []map[string]any{
			{"id": "seed-ok", "kind": "exec", "title": "Seed exec", "prompt_spec": "printf 'seed-ok'"},
		},
	})
	if createBase.IsError {
		t.Fatalf("create base run failed: %s", createBase.Content[0].Text)
	}
	var baseRun mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(createBase.Content[0].Text), &baseRun); err != nil {
		t.Fatalf("decode base run: %v", err)
	}
	waitBase := h.callMCP("ace_flow_wait", map[string]any{"run_id": baseRun.ID, "timeout_sec": 30})
	if waitBase.IsError {
		t.Fatalf("wait base run failed: %s", waitBase.Content[0].Text)
	}
	var baseDone mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(waitBase.Content[0].Text), &baseDone); err != nil {
		t.Fatalf("decode base done: %v", err)
	}
	if baseDone.Status != "completed" {
		t.Fatalf("base run status = %q, want completed", baseDone.Status)
	}

	// Seed a second run (start=false) and cancel it via ace_flow_cancel.
	createCancel := h.callMCP("ace_flow_create", map[string]any{
		"title": "Cancelled target run",
		"start": false,
		"nodes": []map[string]any{
			{"id": "cancel-seed", "kind": "exec", "title": "Cancel seed", "prompt_spec": "true"},
		},
	})
	if createCancel.IsError {
		t.Fatalf("create cancel run failed: %s", createCancel.Content[0].Text)
	}
	var cancelRun mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(createCancel.Content[0].Text), &cancelRun); err != nil {
		t.Fatalf("decode cancel run: %v", err)
	}
	cancelRes := h.callMCP("ace_flow_cancel", map[string]any{"run_id": cancelRun.ID})
	if cancelRes.IsError {
		t.Fatalf("ace_flow_cancel failed: %s", cancelRes.Content[0].Text)
	}

	// Prepare filesystem fixtures for symlink-ancestor escape and dangling symlink under dataDir/worktrees.
	outsideDir := filepath.Join(h.tmp, "outside-secret")
	wtRoot := filepath.Join(h.dataDir, "worktrees")
	legitWT := filepath.Join(wtRoot, h.projID, "managed-wt")
	for _, d := range []string{outsideDir, wtRoot, legitWT} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	escapeLink := filepath.Join(wtRoot, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink escape-link: %v", err)
	}
	danglingLink := filepath.Join(wtRoot, "dangling-link")
	if err := os.Symlink(filepath.Join(h.tmp, "missing-target"), danglingLink); err != nil {
		t.Fatalf("symlink dangling-link: %v", err)
	}

	runsBefore, nodesBefore, edgesBefore := h.countFlowGraph()
	if runsBefore != 2 || nodesBefore != 2 || edgesBefore != 0 {
		t.Fatalf("unexpected initial flow graph counts: runs=%d nodes=%d edges=%d, want 2/2/0", runsBefore, nodesBefore, edgesBefore)
	}
	promptCallsBefore := h.driver.promptCalls.Load()

	rejectCases := []struct {
		name     string
		runID    string
		node     map[string]any
		wantHint string
	}{
		{
			name:  "unknown_project_id",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-unknown-proj", "kind": "agent", "project_id": "no-such-project",
				"title": "Unknown project", "prompt_spec": "noop", "depends_on": []string{"seed-ok"},
			},
			wantHint: "project_id denied by policy",
		},
		{
			name:  "unknown_project_id_exec",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-unknown-proj-exec", "kind": "exec", "project_id": "no-such-project",
				"title": "Unknown project exec", "prompt_spec": "true", "depends_on": []string{"seed-ok"},
			},
			wantHint: "project_id denied by policy",
		},
		{
			name:  "relative_repo_path",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-rel-repo", "kind": "exec", "repo_path": "relative/repo",
				"title": "Relative repo", "prompt_spec": "true", "depends_on": []string{"seed-ok"},
			},
			wantHint: "repo_path",
		},
		{
			name:  "dotdot_traversal_repo_path",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-dotdot-repo", "kind": "exec", "repo_path": wtRoot + "/../outside-secret",
				"title": "Dotdot escape", "prompt_spec": "true", "depends_on": []string{"seed-ok"},
			},
			wantHint: "repo_path",
		},
		{
			name:  "symlink_ancestor_escape_nonexistent_leaf",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-symlink-escape", "kind": "exec", "repo_path": filepath.Join(escapeLink, "nonexistent"),
				"title": "Symlink ancestor escape", "prompt_spec": "true", "depends_on": []string{"seed-ok"},
			},
			wantHint: "repo_path",
		},
		{
			name:  "dangling_symlink_under_worktrees",
			runID: baseRun.ID,
			node: map[string]any{
				"id": "rej-dangling-symlink", "kind": "exec", "repo_path": filepath.Join(danglingLink, "nonexistent"),
				"title": "Dangling symlink", "prompt_spec": "true", "depends_on": []string{"seed-ok"},
			},
			wantHint: "repo_path",
		},
		{
			name:  "cancelled_run",
			runID: cancelRun.ID,
			node: map[string]any{
				"id": "rej-cancelled-run", "kind": "exec",
				"title": "Add to cancelled", "prompt_spec": "true", "depends_on": []string{"cancel-seed"},
			},
			wantHint: "cancelled",
		},
	}

	for _, tc := range rejectCases {
		res := h.callMCP("ace_flow_add_nodes", map[string]any{
			"run_id": tc.runID,
			"nodes":  []map[string]any{tc.node},
		})
		if !res.IsError || !strings.Contains(res.Content[0].Text, tc.wantHint) {
			t.Fatalf("%s: expected IsError containing %q, got %+v", tc.name, tc.wantHint, res)
		}

		// Assert ZERO DB side effects and ZERO agent invocations after every rejection.
		rAfter, nAfter, eAfter := h.countFlowGraph()
		if rAfter != runsBefore || nAfter != nodesBefore || eAfter != edgesBefore {
			t.Fatalf("%s: DB mutated on rejection: got (%d/%d/%d), want (%d/%d/%d)",
				tc.name, rAfter, nAfter, eAfter, runsBefore, nodesBefore, edgesBefore)
		}
		var baseStatus, cancelStatus string
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT status FROM flow_runs WHERE id = ?;`, baseRun.ID).Scan(&baseStatus); err != nil {
			t.Fatalf("%s: query base status: %v", tc.name, err)
		}
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT status FROM flow_runs WHERE id = ?;`, cancelRun.ID).Scan(&cancelStatus); err != nil {
			t.Fatalf("%s: query cancel status: %v", tc.name, err)
		}
		if baseStatus != "completed" || cancelStatus != "cancelled" {
			t.Fatalf("%s: run statuses mutated: base=%q cancel=%q", tc.name, baseStatus, cancelStatus)
		}
		if gotCalls := h.driver.promptCalls.Load(); gotCalls != promptCallsBefore {
			t.Fatalf("%s: promptCalls = %d, want %d", tc.name, gotCalls, promptCallsBefore)
		}
	}

	// Existing-in-DB but unbound project must be rejected on exec/select/linked_project_ids
	// with zero DB side effects (Finding 1, S9).
	unboundRepo := filepath.Join(h.tmp, "unbound-repo")
	if err := os.MkdirAll(unboundRepo, 0o700); err != nil {
		t.Fatalf("mkdir unbound repo: %v", err)
	}
	if _, err := h.store.Writer().ExecContext(h.ctx,
		`INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, created_at) VALUES (?, 'UB', 'app', 'Unbound DB Project', ?, '[]', 'aqua', ?);`,
		"proj-unbound-db", unboundRepo, int64(1700000000),
	); err != nil {
		t.Fatalf("insert unbound project: %v", err)
	}
	unboundCases := []struct {
		name     string
		tool     string
		args     map[string]any
		wantHint string
	}{
		{
			name: "create_unbound_linked_project_ids",
			tool: "ace_flow_create",
			args: map[string]any{
				"title":              "Unbound linked",
				"linked_project_ids": []string{"proj-unbound-db"},
				"nodes": []map[string]any{
					{"id": "e1", "kind": "exec", "title": "Exec", "prompt_spec": "true"},
				},
			},
			wantHint: "linked_project_ids",
		},
		{
			name: "create_unbound_exec_node_project_id",
			tool: "ace_flow_create",
			args: map[string]any{
				"title": "Unbound exec",
				"nodes": []map[string]any{
					{"id": "e1", "kind": "exec", "project_id": "proj-unbound-db", "title": "Exec", "prompt_spec": "true"},
				},
			},
			wantHint: "project_id denied by policy",
		},
		{
			name: "create_unbound_select_node_project_id",
			tool: "ace_flow_create",
			args: map[string]any{
				"title": "Unbound select",
				"nodes": []map[string]any{
					{"id": "s1", "kind": "select", "project_id": "proj-unbound-db", "title": "Select"},
				},
			},
			wantHint: "project_id denied by policy",
		},
		{
			name: "add_nodes_unbound_exec_node_project_id",
			tool: "ace_flow_add_nodes",
			args: map[string]any{
				"run_id": baseRun.ID,
				"nodes": []map[string]any{
					{"id": "ae1", "kind": "exec", "project_id": "proj-unbound-db", "title": "Exec", "prompt_spec": "true", "depends_on": []string{"seed-ok"}},
				},
			},
			wantHint: "project_id denied by policy",
		},
		{
			name: "add_nodes_unbound_select_node_project_id",
			tool: "ace_flow_add_nodes",
			args: map[string]any{
				"run_id": baseRun.ID,
				"nodes": []map[string]any{
					{"id": "as1", "kind": "select", "project_id": "proj-unbound-db", "title": "Select", "depends_on": []string{"seed-ok"}},
				},
			},
			wantHint: "project_id denied by policy",
		},
	}
	for _, tc := range unboundCases {
		res := h.callMCP(tc.tool, tc.args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, tc.wantHint) || !strings.Contains(res.Content[0].Text, "denied by policy") {
			t.Fatalf("%s: expected IsError containing %q and denied by policy, got %+v", tc.name, tc.wantHint, res)
		}
		rAfter, nAfter, eAfter := h.countFlowGraph()
		if rAfter != runsBefore || nAfter != nodesBefore || eAfter != edgesBefore {
			t.Fatalf("%s: DB mutated on unbound project denial: got (%d/%d/%d), want (%d/%d/%d)",
				tc.name, rAfter, nAfter, eAfter, runsBefore, nodesBefore, edgesBefore)
		}
		if gotCalls := h.driver.promptCalls.Load(); gotCalls != promptCallsBefore {
			t.Fatalf("%s: promptCalls = %d, want %d", tc.name, gotCalls, promptCallsBefore)
		}
	}

	// Positive boundary control: a legitimate managed worktree path under dataDir/worktrees IS accepted.
	okManaged := h.callMCP("ace_flow_add_nodes", map[string]any{
		"run_id": baseRun.ID,
		"nodes": []map[string]any{
			{"id": "ok-managed-wt", "kind": "exec", "repo_path": legitWT, "title": "Managed WT control", "prompt_spec": "printf 'managed-wt-ok'", "depends_on": []string{"seed-ok"}},
		},
	})
	if okManaged.IsError {
		t.Fatalf("positive managed worktree control failed: %s", okManaged.Content[0].Text)
	}
	waitCtrl := h.callMCP("ace_flow_wait", map[string]any{"run_id": baseRun.ID, "timeout_sec": 30})
	if waitCtrl.IsError {
		t.Fatalf("wait managed worktree control failed: %s", waitCtrl.Content[0].Text)
	}
	var ctrlDone mcp.FlowRunInfo
	if err := json.Unmarshal([]byte(waitCtrl.Content[0].Text), &ctrlDone); err != nil {
		t.Fatalf("decode managed worktree done: %v", err)
	}
	if ctrlDone.Status != "completed" || findFlowNode(t, ctrlDone, "ok-managed-wt").LastSummary != "managed-wt-ok" {
		t.Fatalf("unexpected managed worktree completion: %+v", ctrlDone)
	}
}

func TestDaemonFlowNodeActionSkipAndRetryResumeDownstream(t *testing.T) {
	t.Run("skip_resumes_downstream_queued_node", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)
		failSub := h.bus.Subscribe(128)
		defer failSub.Close()

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Skip resume downstream flow",
			"nodes": []map[string]any{
				{
					"id":          "step-fail",
					"kind":        "exec",
					"title":       "Failing step",
					"prompt_spec": "fail step",
					"argv":        []string{"sh", "-c", "printf 'step-fail-err' >&2; exit 1"},
				},
				{
					"id":          "step-after-skip",
					"kind":        "exec",
					"title":       "Downstream step",
					"prompt_spec": "downstream after skip",
					"argv":        []string{"sh", "-c", "printf 'after-skip-done'"},
					"depends_on":  []string{"step-fail"},
				},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create: %v", err)
		}

		// Wait until ExecuteRun has completely exited and finalized status='failed'.
		errPrefix := fmt.Sprintf("flow %s error: ", created.ID)
		waitForBusEvent(t, failSub, 15*time.Second, "initial failing run finalized", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && strings.HasPrefix(ev.Summary, errPrefix)
		})

		waitFail := h.callMCP("ace_flow_wait", map[string]any{"run_id": created.ID, "timeout_sec": 30, "stop_on_failure": false})
		if waitFail.IsError {
			t.Fatalf("ace_flow_wait failed: %s", waitFail.Content[0].Text)
		}
		var failedRun mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(waitFail.Content[0].Text), &failedRun); err != nil {
			t.Fatalf("decode failed run: %v", err)
		}
		if failedRun.Status != "failed" ||
			findFlowNode(t, failedRun, "step-fail").Status != "failed" ||
			findFlowNode(t, failedRun, "step-after-skip").Status != "queued" {
			t.Fatalf("unexpected failed state before skip: %+v", failedRun)
		}

		sub := h.bus.Subscribe(128)
		defer sub.Close()

		skipRes := h.callMCP("ace_flow_node_action", map[string]any{
			"run_id":  created.ID,
			"node_id": "step-fail",
			"action":  "skip",
			"reason":  "step-fail is obsolete after new sentinel flow",
		})
		if skipRes.IsError {
			t.Fatalf("ace_flow_node_action(skip) failed: %s", skipRes.Content[0].Text)
		}
		var actRes mcp.FlowNodeActionResult
		if err := json.Unmarshal([]byte(skipRes.Content[0].Text), &actRes); err != nil {
			t.Fatalf("decode skip action result: %v", err)
		}
		if actRes.RunID != created.ID || actRes.NodeID != "step-fail" || actRes.Action != "skip" || actRes.Status != "skipped" {
			t.Fatalf("unexpected skip action result: %+v", actRes)
		}

		completedSummary := fmt.Sprintf("flow %s completed", created.ID)
		waitForBusEvent(t, sub, 15*time.Second, "skip-resumed run completed", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && ev.Summary == completedSummary
		})

		getRes := h.callMCP("ace_flow_get", map[string]any{"run_id": created.ID})
		if getRes.IsError {
			t.Fatalf("ace_flow_get after skip failed: %s", getRes.Content[0].Text)
		}
		var doneRun mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(getRes.Content[0].Text), &doneRun); err != nil {
			t.Fatalf("decode done run after skip: %v", err)
		}
		nFail := findFlowNode(t, doneRun, "step-fail")
		nDown := findFlowNode(t, doneRun, "step-after-skip")
		if doneRun.Status != "completed" || doneRun.FinishedAt == nil ||
			nFail.Status != "skipped" || nFail.ResolutionState != flow.ResolutionAutoDismissed ||
			nDown.Status != "done" || nDown.ExitCode == nil || *nDown.ExitCode != 0 || nDown.LastSummary != "after-skip-done" {
			t.Fatalf("unexpected run state after skip resume: run=%+v", doneRun)
		}

		// Negative boundary: skipping an already-done node fails with zero DB mutation.
		badSkip := h.callMCP("ace_flow_node_action", map[string]any{
			"run_id":  created.ID,
			"node_id": "step-after-skip",
			"action":  "skip",
			"reason":  "attempt to skip completed node must fail",
		})
		if !badSkip.IsError {
			t.Fatalf("expected skipping completed node rejected, got %+v", badSkip)
		}
		var dbDownStatus string
		if err := h.store.Reader().QueryRowContext(h.ctx,
			`SELECT status FROM flow_nodes WHERE run_id = ? AND id = ?;`,
			created.ID, "step-after-skip",
		).Scan(&dbDownStatus); err != nil {
			t.Fatalf("query step-after-skip status: %v", err)
		}
		if dbDownStatus != "done" {
			t.Fatalf("rejected skip mutated step-after-skip status to %q, want done", dbDownStatus)
		}
	})

	t.Run("retry_resumes_downstream_queued_node", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)
		sentinel := filepath.Join(h.tmp, "allow-retry-pass")
		failSub := h.bus.Subscribe(128)
		defer failSub.Close()

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Retry resume downstream flow",
			"nodes": []map[string]any{
				{
					"id":          "step-flaky",
					"kind":        "exec",
					"title":       "Flaky step",
					"prompt_spec": "flaky sentinel check",
					"argv":        []string{"sh", "-c", "if [ -f \"$RETRY_SENTINEL\" ]; then printf 'retry-ok'; else printf 'retry-fail' >&2; exit 1; fi"},
					"env":         map[string]string{"RETRY_SENTINEL": sentinel},
				},
				{
					"id":          "step-after-retry",
					"kind":        "exec",
					"title":       "Downstream after retry",
					"prompt_spec": "downstream after retry",
					"argv":        []string{"sh", "-c", "printf 'downstream-after-retry'"},
					"depends_on":  []string{"step-flaky"},
				},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create: %v", err)
		}

		// Wait until ExecuteRun has completely exited and released activeRuns before retrying.
		errPrefix := fmt.Sprintf("flow %s error: ", created.ID)
		waitForBusEvent(t, failSub, 15*time.Second, "initial flaky run finalized", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && strings.HasPrefix(ev.Summary, errPrefix)
		})

		waitFail := h.callMCP("ace_flow_wait", map[string]any{"run_id": created.ID, "timeout_sec": 30, "stop_on_failure": false})
		if waitFail.IsError {
			t.Fatalf("ace_flow_wait failed: %s", waitFail.Content[0].Text)
		}
		var failedRun mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(waitFail.Content[0].Text), &failedRun); err != nil {
			t.Fatalf("decode failed run: %v", err)
		}
		if failedRun.Status != "failed" ||
			findFlowNode(t, failedRun, "step-flaky").Status != "failed" ||
			findFlowNode(t, failedRun, "step-flaky").ConsecutiveGateFailures != 1 ||
			findFlowNode(t, failedRun, "step-after-retry").Status != "queued" {
			t.Fatalf("unexpected failed state before retry: %+v", failedRun)
		}

		// Boundary: retry that still fails does NOT launch downstream queued nodes.
		failRetry := h.callMCP("ace_flow_node_action", map[string]any{
			"run_id":  created.ID,
			"node_id": "step-flaky",
			"action":  "retry",
		})
		if !failRetry.IsError {
			t.Fatalf("expected failing retry to return IsError=true, got %+v", failRetry)
		}
		var dbRunSt, dbDownSt string
		var dbStrikes int
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT status FROM flow_runs WHERE id = ?;`, created.ID).Scan(&dbRunSt); err != nil {
			t.Fatalf("query run status after failing retry: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT consecutive_gate_failures FROM flow_nodes WHERE run_id = ? AND id = ?;`, created.ID, "step-flaky").Scan(&dbStrikes); err != nil {
			t.Fatalf("query strikes after failing retry: %v", err)
		}
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT status FROM flow_nodes WHERE run_id = ? AND id = ?;`, created.ID, "step-after-retry").Scan(&dbDownSt); err != nil {
			t.Fatalf("query downstream status after failing retry: %v", err)
		}
		if dbRunSt != "failed" || dbStrikes != 2 || dbDownSt != "queued" {
			t.Fatalf("after failing retry: run=%q strikes=%d downstream=%q, want (failed, 2, queued)", dbRunSt, dbStrikes, dbDownSt)
		}

		// Adversarial check: an active flow worker session (IsFlowWorker=true) cannot invoke node_action or cancel.
		workerSID := "flow-worker-forbidden-1"
		if err := h.mcpSrv.RegisterSession(workerSID, "tok-worker-forbidden", &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        workerSID,
				PrimaryProjectID: &h.projID,
				WorktreePath:     h.repoDir,
				Mode:             "act",
				EditStrategyMode: "acp_native",
			},
			Profile:      h.prof,
			TurnSeq:      1,
			IsFlowWorker: true,
		}); err != nil {
			t.Fatalf("RegisterSession worker: %v", err)
		}
		t.Cleanup(func() { h.mcpSrv.UnregisterSession(workerSID) })
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"ace_flow_node_action", map[string]any{"run_id": created.ID, "node_id": "step-flaky", "action": "skip", "reason": "flow worker must be refused before action validation"}},
			{"ace_flow_cancel", map[string]any{"run_id": created.ID}},
		} {
			res := h.callMCPAs(workerSID, tc.tool, tc.args)
			if !res.IsError || !strings.Contains(res.Content[0].Text, "refused inside an active flow worker node") {
				t.Fatalf("worker %s expected refused error, got %+v", tc.tool, res)
			}
		}

		// Positive retry: allow step-flaky to succeed and verify launchResumeAsync drives step-after-retry to completed.
		if err := os.WriteFile(sentinel, []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write retry sentinel: %v", err)
		}
		sub := h.bus.Subscribe(128)
		defer sub.Close()

		retryRes := h.callMCP("ace_flow_node_action", map[string]any{
			"run_id":  created.ID,
			"node_id": "step-flaky",
			"action":  "retry",
		})
		if retryRes.IsError {
			t.Fatalf("ace_flow_node_action(retry) failed: %s", retryRes.Content[0].Text)
		}
		var actRes mcp.FlowNodeActionResult
		if err := json.Unmarshal([]byte(retryRes.Content[0].Text), &actRes); err != nil {
			t.Fatalf("decode retry action result: %v", err)
		}
		if actRes.RunID != created.ID || actRes.NodeID != "step-flaky" || actRes.Action != "retry" ||
			actRes.Status != "done" || actRes.ResolutionState != flow.ResolutionSuperseded {
			t.Fatalf("unexpected retry action result: %+v", actRes)
		}

		completedSummary := fmt.Sprintf("flow %s completed", created.ID)
		waitForBusEvent(t, sub, 15*time.Second, "retry-resumed run completed", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && ev.Summary == completedSummary
		})

		getRes := h.callMCP("ace_flow_get", map[string]any{"run_id": created.ID})
		if getRes.IsError {
			t.Fatalf("ace_flow_get after retry failed: %s", getRes.Content[0].Text)
		}
		var doneRun mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(getRes.Content[0].Text), &doneRun); err != nil {
			t.Fatalf("decode done run after retry: %v", err)
		}
		nFlaky := findFlowNode(t, doneRun, "step-flaky")
		nDown := findFlowNode(t, doneRun, "step-after-retry")
		if doneRun.Status != "completed" || doneRun.FinishedAt == nil ||
			nFlaky.Status != "done" || nFlaky.ResolutionState != flow.ResolutionSuperseded ||
			nFlaky.ExitCode == nil || *nFlaky.ExitCode != 0 || nFlaky.LastSummary != "retry-ok" || nFlaky.ErrorSummary != "" ||
			nDown.Status != "done" || nDown.ExitCode == nil || *nDown.ExitCode != 0 || nDown.LastSummary != "downstream-after-retry" {
			t.Fatalf("unexpected run state after retry resume: run=%+v", doneRun)
		}
	})
}

func TestDaemonFlowControllerToFlowRunInfoTelemetryAndSecretScrubbing(t *testing.T) {
	t.Run("e2e_mcp_flow_telemetry_and_secret_scrubbing", func(t *testing.T) {
		const startUnix int64 = 1700001000
		clk := config.NewFakeClock(time.Unix(startUnix, 0))
		h := newFlowMCPTestHarness(t, clk)

		h.driver.setPromptFn(func(_ context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
			clk.Advance(15 * time.Second)
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "Agent done Authorization: Bearer agent-secret-token-999 key=sk-agentSecretKey123456",
			}, nil
		})

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Telemetry and secret scrubbing flow",
			"nodes": []map[string]any{
				{"id": "agent-sec", "kind": "agent", "title": "Agent returning secrets", "prompt_spec": "Do work"},
				{
					"id":          "exec-sec",
					"kind":        "exec",
					"title":       "Exec failing with secrets",
					"prompt_spec": "emit secret failure",
					"argv":        []string{"sh", "-c", "printf 'exec fail Bearer exec-secret-token-888 key=sk-execSecretKey987654' >&2; exit 42"},
					"depends_on":  []string{"agent-sec"},
				},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create: %v", err)
		}

		waitRes := h.callMCP("ace_flow_wait", map[string]any{"run_id": created.ID, "timeout_sec": 30, "stop_on_failure": false})
		if waitRes.IsError {
			t.Fatalf("ace_flow_wait failed: %s", waitRes.Content[0].Text)
		}

		getRes := h.callMCP("ace_flow_get", map[string]any{"run_id": created.ID})
		if getRes.IsError {
			t.Fatalf("ace_flow_get failed: %s", getRes.Content[0].Text)
		}
		rawJSON := getRes.Content[0].Text
		for _, leaked := range []string{
			"agent-secret-token-999",
			"sk-agentSecretKey123456",
			"exec-secret-token-888",
			"sk-execSecretKey987654",
		} {
			if strings.Contains(rawJSON, leaked) {
				t.Fatalf("ace_flow_get JSON leaked secret %q in payload: %s", leaked, rawJSON)
			}
		}

		var info mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(rawJSON), &info); err != nil {
			t.Fatalf("decode ace_flow_get: %v", err)
		}
		wantBranch := "ace/flow-" + created.ID + "-agent-sec"
		agentNode := findFlowNode(t, info, "agent-sec")
		execNode := findFlowNode(t, info, "exec-sec")

		if agentNode.StartedAt == nil || *agentNode.StartedAt != startUnix {
			t.Fatalf("agent StartedAt = %v, want %d", agentNode.StartedAt, startUnix)
		}
		if agentNode.FinishedAt == nil || *agentNode.FinishedAt != startUnix+15 {
			t.Fatalf("agent FinishedAt = %v, want %d", agentNode.FinishedAt, startUnix+15)
		}
		if agentNode.ExitCode != nil {
			t.Fatalf("agent ExitCode = %v, want nil", *agentNode.ExitCode)
		}
		if agentNode.GitBranch != wantBranch {
			t.Fatalf("agent GitBranch = %q, want %q", agentNode.GitBranch, wantBranch)
		}
		const wantAgentSummary = "Agent done Authorization: Bearer [REDACTED] key=[REDACTED]"
		if agentNode.LastSummary != wantAgentSummary {
			t.Fatalf("agent LastSummary = %q, want %q", agentNode.LastSummary, wantAgentSummary)
		}

		if execNode.StartedAt == nil || *execNode.StartedAt != startUnix+15 {
			t.Fatalf("exec StartedAt = %v, want %d", execNode.StartedAt, startUnix+15)
		}
		if execNode.FinishedAt == nil || *execNode.FinishedAt != startUnix+15 {
			t.Fatalf("exec FinishedAt = %v, want %d", execNode.FinishedAt, startUnix+15)
		}
		if execNode.ExitCode == nil || *execNode.ExitCode != 42 {
			t.Fatalf("exec ExitCode = %v, want 42", execNode.ExitCode)
		}
		if execNode.GitBranch != wantBranch {
			t.Fatalf("exec GitBranch = %q, want %q", execNode.GitBranch, wantBranch)
		}
		const wantExecScrubbed = "exec fail Bearer [REDACTED] key=[REDACTED]"
		if execNode.ErrorSummary != wantExecScrubbed {
			t.Fatalf("exec ErrorSummary = %q, want %q", execNode.ErrorSummary, wantExecScrubbed)
		}
		if execNode.LastSummary != wantExecScrubbed {
			t.Fatalf("exec LastSummary = %q, want %q", execNode.LastSummary, wantExecScrubbed)
		}
	})

	t.Run("direct_to_flow_run_info_exact_fields_precedence_and_boundaries", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)

		workerSID := "worker-toflowruninfo-1"
		if err := h.store.InsertSession(h.ctx, db.SessionRecord{
			ID:                workerSID,
			PrimaryProjectID:  &h.projID,
			Title:             "Worker Summary Session",
			Source:            "flow",
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      h.repoDir,
			RoleID:            "implementer",
			EngineID:          "stub",
			ModelID:           "m1",
			BehaviorProfileID: "std-prof",
			AttentionState:    "idle",
			UpdatedAt:         1700000100,
		}); err != nil {
			t.Fatalf("InsertSession worker: %v", err)
		}
		for _, ev := range []db.EventRecord{
			{SessionID: workerSID, TurnSeq: 1, Layer: 1, Kind: "assistant_message", SummaryText: "stale older summary", CreatedAt: 1700000101},
			{SessionID: workerSID, TurnSeq: 2, Layer: 1, Kind: "assistant_message", SummaryText: "  latest Bearer direct-bearer-111 key=sk-directSecretKey123456  ", CreatedAt: 1700000102},
			{SessionID: workerSID, TurnSeq: 2, Layer: 1, Kind: "user_message", SummaryText: "non-assistant event must be ignored", CreatedAt: 1700000103},
		} {
			if _, err := h.store.InsertEvent(h.ctx, ev); err != nil {
				t.Fatalf("InsertEvent(%s): %v", ev.Kind, err)
			}
		}

		exitZero := 0
		exitThirteen := 13
		finRun := int64(1700000500)
		rv := flow.RunView{
			ID:          "run-direct-1",
			Title:       "Direct toFlowRunInfo test",
			CurrentWave: 2,
			TotalWaves:  2,
			Status:      "failed",
			CreatedAt:   1700000050,
			FinishedAt:  &finRun,
			Nodes: []flow.NodeView{
				{
					ID:              "node-a",
					WaveIndex:       1,
					Kind:            flow.NodeKindAgent,
					Title:           "Agent with assistant event",
					WorkerSessionID: &workerSID,
					Status:          "failed",
					ResolutionState: flow.ResolutionUnresolved,
					ErrorSummary:    "err Bearer err-bearer-222 and sk-errSecretKey12345678",
					OutputExcerpt:   "shadowed by assistant_message",
					StartedAt:       1700000100,
					FinishedAt:      1700000250,
					ExitCode:        &exitZero,
					GitBranch:       "ace/flow-exact-a",
				},
				{
					ID:              "node-b",
					WaveIndex:       2,
					Kind:            flow.NodeKindExec,
					Title:           "Exec with OutputExcerpt fallback",
					Status:          "failed",
					ResolutionState: flow.ResolutionUnresolved,
					OutputExcerpt:   "  fallback Bearer out-bearer-333 sk-outSecretKey12345678  ",
					StartedAt:       1700000300,
					FinishedAt:      1700000450,
					ExitCode:        &exitThirteen,
					GitBranch:       "ace/flow-exact-b",
				},
				{
					ID:              "node-c",
					WaveIndex:       2,
					Kind:            flow.NodeKindExec,
					Title:           "Zero-timestamp and UTF-8 cap boundary",
					Status:          "queued",
					ResolutionState: flow.ResolutionUnresolved,
					OutputExcerpt:   strings.Repeat("あ", 400),
					StartedAt:       0,
					FinishedAt:      0,
					ExitCode:        nil,
					GitBranch:       "",
				},
			},
			Edges: []flow.EdgeSpec{{From: "node-a", To: "node-b"}},
		}

		info := h.flowCtrl.toFlowRunInfo(h.ctx, rv)
		exitZero = 99 // Verify toFlowRunInfo deep-copied ExitCode pointer.

		nA := findFlowNode(t, info, "node-a")
		if nA.StartedAt == nil || *nA.StartedAt != 1700000100 ||
			nA.FinishedAt == nil || *nA.FinishedAt != 1700000250 ||
			nA.ExitCode == nil || *nA.ExitCode != 0 ||
			nA.GitBranch != "ace/flow-exact-a" ||
			nA.ErrorSummary != "err Bearer [REDACTED] and [REDACTED]" ||
			nA.LastSummary != "latest Bearer [REDACTED] key=[REDACTED]" {
			t.Fatalf("unexpected node-a projection: %+v", nA)
		}

		nB := findFlowNode(t, info, "node-b")
		if nB.StartedAt == nil || *nB.StartedAt != 1700000300 ||
			nB.FinishedAt == nil || *nB.FinishedAt != 1700000450 ||
			nB.ExitCode == nil || *nB.ExitCode != 13 ||
			nB.GitBranch != "ace/flow-exact-b" ||
			nB.ErrorSummary != "" ||
			nB.LastSummary != "fallback Bearer [REDACTED] [REDACTED]" {
			t.Fatalf("unexpected node-b projection: %+v", nB)
		}

		nC := findFlowNode(t, info, "node-c")
		if nC.StartedAt != nil || nC.FinishedAt != nil || nC.ExitCode != nil || nC.GitBranch != "" ||
			len(nC.LastSummary) != 1023 || !utf8.ValidString(nC.LastSummary) {
			t.Fatalf("unexpected node-c boundary projection: started=%v finished=%v exit=%v branch=%q len=%d validUTF8=%v",
				nC.StartedAt, nC.FinishedAt, nC.ExitCode, nC.GitBranch, len(nC.LastSummary), utf8.ValidString(nC.LastSummary))
		}
	})
}

func TestDaemonFlowCreateAndStartScrubbingAndRunAgentNodeSessionUpsert(t *testing.T) {
	t.Run("create_and_start_and_resume_error_eventbus_scrubbing", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)

		h.driver.setPromptFn(func(_ context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
			return acp.SessionPromptResult{}, errors.New(
				"provider rejected Authorization: Bearer create-bearer-secret777 key=sk-createSecretKey123456 url=https://user:pass999@api.example.test/v1",
			)
		})

		sub := h.bus.Subscribe(128)
		defer sub.Close()

		createRes := h.callMCP("ace_flow_create", map[string]any{
			"title": "Failing run with secret error",
			"nodes": []map[string]any{
				{"id": "fail-agent", "kind": "agent", "title": "Fail with secrets", "prompt_spec": "Trigger auth error"},
			},
		})
		if createRes.IsError {
			t.Fatalf("ace_flow_create failed: %s", createRes.Content[0].Text)
		}
		var created mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createRes.Content[0].Text), &created); err != nil {
			t.Fatalf("decode create: %v", err)
		}

		wantPrefix := fmt.Sprintf("flow %s error: ", created.ID)
		errEv := waitForBusEvent(t, sub, 15*time.Second, "CreateAndStart error EventBus summary", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == created.ID && strings.HasPrefix(ev.Summary, wantPrefix)
		})
		if errEv.SessionID != h.chatSID {
			t.Fatalf("CreateAndStart error event SessionID = %q, want %q", errEv.SessionID, h.chatSID)
		}
		for _, want := range []string{"Bearer [REDACTED]", "key=[REDACTED]", "://[REDACTED]@api.example.test/v1"} {
			if !strings.Contains(errEv.Summary, want) {
				t.Fatalf("CreateAndStart error summary %q missing scrubbed token %q", errEv.Summary, want)
			}
		}
		for _, leaked := range []string{"create-bearer-secret777", "sk-createSecretKey123456", "pass999"} {
			if strings.Contains(errEv.Summary, leaked) {
				t.Fatalf("CreateAndStart error summary leaked raw secret %q: %q", leaked, errEv.Summary)
			}
		}

		// Also verify launchResumeAsync error EventBus scrubbing when a reopened run fails with secrets.
		createOK := h.callMCP("ace_flow_create", map[string]any{
			"title": "Completed then failing resume run",
			"nodes": []map[string]any{
				{"id": "ok-seed", "kind": "exec", "title": "Seed ok", "prompt_spec": "printf 'ok'"},
			},
		})
		if createOK.IsError {
			t.Fatalf("create second run failed: %s", createOK.Content[0].Text)
		}
		var run2 mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(createOK.Content[0].Text), &run2); err != nil {
			t.Fatalf("decode second run: %v", err)
		}
		waitOK := h.callMCP("ace_flow_wait", map[string]any{"run_id": run2.ID, "timeout_sec": 30})
		if waitOK.IsError {
			t.Fatalf("wait second run failed: %s", waitOK.Content[0].Text)
		}

		addFail := h.callMCP("ace_flow_add_nodes", map[string]any{
			"run_id": run2.ID,
			"nodes": []map[string]any{
				{
					"id":          "fail-resume",
					"kind":        "exec",
					"title":       "Fail on resume with secret",
					"prompt_spec": "printf 'resume fail Bearer resume-bearer-888 key=sk-resumeSecretKey123456' >&2; exit 1",
					"depends_on":  []string{"ok-seed"},
				},
			},
		})
		if addFail.IsError {
			t.Fatalf("ace_flow_add_nodes for resume error test failed: %s", addFail.Content[0].Text)
		}
		resumePrefix := fmt.Sprintf("flow %s resume error: ", run2.ID)
		resumeEv := waitForBusEvent(t, sub, 15*time.Second, "launchResumeAsync error EventBus summary", func(ev notify.Event) bool {
			return ev.Kind == "flow_progress" && ev.Payload == run2.ID && strings.HasPrefix(ev.Summary, resumePrefix)
		})
		if resumeEv.SessionID != h.chatSID ||
			!strings.Contains(resumeEv.Summary, "Bearer [REDACTED]") ||
			!strings.Contains(resumeEv.Summary, "key=[REDACTED]") ||
			strings.Contains(resumeEv.Summary, "resume-bearer-888") ||
			strings.Contains(resumeEv.Summary, "sk-resumeSecretKey123456") {
			t.Fatalf("unexpected launchResumeAsync scrubbed event: %+v", resumeEv)
		}
	})

	t.Run("run_agent_node_session_upsert_on_conflict", func(t *testing.T) {
		h := newFlowMCPTestHarness(t, nil)

		rv, err := h.flowEng.CreateRun(h.ctx, flow.RunSpec{
			PrimaryProjectID: &h.projID,
			OriginSessionID:  &h.chatSID,
			Title:            "Session upsert target run",
			Nodes: []flow.NodeSpec{{
				ID:         "upsert-node",
				Kind:       flow.NodeKindAgent,
				ProjectID:  h.projID,
				RepoPath:   h.repoDir,
				Title:      "Upsert node",
				PromptSpec: "Run attempts",
			}},
		})
		if err != nil {
			t.Fatalf("CreateRun: %v", err)
		}

		wt1 := filepath.Join(h.tmp, "wt-attempt-1")
		wt2 := filepath.Join(h.tmp, "wt-attempt-2")
		for _, d := range []string{wt1, wt2} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}

		workerSID := "flow:" + rv.ID + ":upsert-node"
		querySession := func() (state string, turnCount int, wtPath, runID, nodeID string) {
			t.Helper()
			var activeRun, flowNode sql.NullString
			if qerr := h.store.Reader().QueryRowContext(h.ctx,
				`SELECT attention_state, turn_count, worktree_path, active_flow_run_id, flow_node_id FROM sessions WHERE id = ?;`,
				workerSID,
			).Scan(&state, &turnCount, &wtPath, &activeRun, &flowNode); qerr != nil {
				t.Fatalf("query session %s: %v", workerSID, qerr)
			}
			return state, turnCount, wtPath, activeRun.String, flowNode.String
		}

		type attemptOutcome struct {
			res flow.AgentNodeResult
			err error
		}
		runAttempt := func(attempt int, wt, promptText string, failErr error, replyText string) (attemptOutcome, string, int, string) {
			t.Helper()
			enteredCh := make(chan struct{}, 1)
			releaseCh := make(chan struct{})
			h.driver.setPromptFn(func(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
				select {
				case enteredCh <- struct{}{}:
				default:
				}
				select {
				case <-releaseCh:
				case <-ctx.Done():
					return acp.SessionPromptResult{}, ctx.Err()
				}
				if failErr != nil {
					return acp.SessionPromptResult{}, failErr
				}
				return acp.SessionPromptResult{StopReason: "end_turn", Text: replyText}, nil
			})

			doneCh := make(chan attemptOutcome, 1)
			go func() {
				res, rerr := h.flowRunner.RunAgentNode(h.ctx, flow.AgentNodeRequest{
					RunID:        rv.ID,
					NodeID:       "upsert-node",
					ProjectID:    h.projID,
					WorktreePath: wt,
					SessionID:    workerSID,
					Prompt:       promptText,
					Attempt:      attempt,
				})
				doneCh <- attemptOutcome{res: res, err: rerr}
			}()

			enterCtx, cancelEnter := context.WithTimeout(h.ctx, 15*time.Second)
			defer cancelEnter()
			select {
			case <-enteredCh:
			case <-enterCtx.Done():
				t.Fatalf("attempt %d timed out waiting to enter driver Prompt", attempt)
			}

			midState, midTurns, midWT, midRunID, midNodeID := querySession()
			if midRunID != rv.ID || midNodeID != "upsert-node" {
				t.Fatalf("attempt %d mid-turn FK refs = (%q, %q), want (%q, upsert-node)", attempt, midRunID, midNodeID, rv.ID)
			}

			close(releaseCh)

			finishCtx, cancelFinish := context.WithTimeout(h.ctx, 15*time.Second)
			defer cancelFinish()
			var out attemptOutcome
			select {
			case out = <-doneCh:
			case <-finishCtx.Done():
				t.Fatalf("attempt %d timed out waiting for RunAgentNode to return", attempt)
			}
			return out, midState, midTurns, midWT
		}

		// Attempt 1 (Attempt=0 -> turn_count=1): fails -> still finalizes attention_state='idle' (never needs-attention).
		out1, midState1, midTurns1, midWT1 := runAttempt(0, wt1, "attempt 1 prompt", errors.New("attempt-1-failure"), "")
		if out1.err == nil {
			t.Fatalf("attempt 1 expected error, got nil (res=%+v)", out1.res)
		}
		if midState1 != "running" || midTurns1 != 1 || midWT1 != wt1 {
			t.Fatalf("attempt 1 mid-turn = (%q, %d, %q), want (running, 1, %q)", midState1, midTurns1, midWT1, wt1)
		}
		postState1, postTurns1, postWT1, _, _ := querySession()
		if postState1 != "idle" || postTurns1 != 1 || postWT1 != wt1 {
			t.Fatalf("attempt 1 post-failure = (%q, %d, %q), want (idle, 1, %q)", postState1, postTurns1, postWT1, wt1)
		}
		var postSummary1 sql.NullString
		if qerr := h.store.Reader().QueryRowContext(h.ctx, `SELECT attention_summary FROM sessions WHERE id = ?;`, workerSID).Scan(&postSummary1); qerr != nil {
			t.Fatalf("query attention_summary after attempt 1: %v", qerr)
		}
		if postSummary1.Valid {
			t.Fatalf("attempt 1 post-failure attention_summary = %q, want NULL", postSummary1.String)
		}

		// Attempt 2 (Attempt=1 -> turn_count=2): ON CONFLICT(id) DO UPDATE flips idle -> running -> idle, updates turn_count=2 and worktree_path=wt2.
		out2, midState2, midTurns2, midWT2 := runAttempt(1, wt2, "attempt 2 prompt", nil, "attempt 2 succeeded")
		if out2.err != nil || out2.res.Summary != "attempt 2 succeeded" {
			t.Fatalf("attempt 2 unexpected outcome: res=%+v err=%v", out2.res, out2.err)
		}
		if midState2 != "running" || midTurns2 != 2 || midWT2 != wt2 {
			t.Fatalf("attempt 2 mid-turn upsert = (%q, %d, %q), want (running, 2, %q)", midState2, midTurns2, midWT2, wt2)
		}
		postState2, postTurns2, postWT2, _, _ := querySession()
		if postState2 != "idle" || postTurns2 != 2 || postWT2 != wt2 {
			t.Fatalf("attempt 2 post-success = (%q, %d, %q), want (idle, 2, %q)", postState2, postTurns2, postWT2, wt2)
		}

		// Attempt 3 (Attempt=2 -> turn_count=3): ON CONFLICT(id) DO UPDATE also flips idle -> running and updates turn_count=3.
		out3, midState3, midTurns3, midWT3 := runAttempt(2, wt2, "attempt 3 prompt", nil, "attempt 3 succeeded")
		if out3.err != nil || out3.res.Summary != "attempt 3 succeeded" {
			t.Fatalf("attempt 3 unexpected outcome: res=%+v err=%v", out3.res, out3.err)
		}
		if midState3 != "running" || midTurns3 != 3 || midWT3 != wt2 {
			t.Fatalf("attempt 3 mid-turn upsert = (%q, %d, %q), want (running, 3, %q)", midState3, midTurns3, midWT3, wt2)
		}
		postState3, postTurns3, _, _, _ := querySession()
		if postState3 != "idle" || postTurns3 != 3 {
			t.Fatalf("attempt 3 post-success = (%q, %d), want (idle, 3)", postState3, postTurns3)
		}

		var sessRows int
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?;`, workerSID).Scan(&sessRows); err != nil {
			t.Fatalf("count sessions row: %v", err)
		}
		if sessRows != 1 {
			t.Fatalf("sessions row count for %s = %d, want 1", workerSID, sessRows)
		}
		var maxTurnSeq int
		if err := h.store.Reader().QueryRowContext(h.ctx, `SELECT MAX(turn_seq) FROM events WHERE session_id = ?;`, workerSID).Scan(&maxTurnSeq); err != nil {
			t.Fatalf("query max turn_seq in events: %v", err)
		}
		if maxTurnSeq != 3 {
			t.Fatalf("max events.turn_seq for %s = %d, want 3", workerSID, maxTurnSeq)
		}
	})
}

func TestDaemonFlowControllerOriginSessionIDAndSideSessionOwnership(t *testing.T) {
	h := newFlowMCPTestHarness(t, nil)

	t.Run("toFlowRunInfo_deep_copies_and_normalizes_origin_session_id", func(t *testing.T) {
		orig := "  sess-parent-copy  "
		rv := flow.RunView{
			ID:              "run-copy-1",
			OriginSessionID: &orig,
			Title:           "Origin copy test",
			Status:          "queued",
		}
		info := h.flowCtrl.toFlowRunInfo(h.ctx, rv)
		orig = "mutated-origin"
		if info.OriginSessionID == nil || *info.OriginSessionID != "sess-parent-copy" {
			t.Fatalf("toFlowRunInfo OriginSessionID = %v, want %q", info.OriginSessionID, "sess-parent-copy")
		}

		blank := "   "
		blankInfo := h.flowCtrl.toFlowRunInfo(h.ctx, flow.RunView{
			ID:              "run-copy-blank",
			OriginSessionID: &blank,
			Title:           "Blank origin test",
			Status:          "queued",
		})
		if blankInfo.OriginSessionID != nil {
			t.Fatalf("toFlowRunInfo blank OriginSessionID = %q, want nil", *blankInfo.OriginSessionID)
		}

		nilInfo := h.flowCtrl.toFlowRunInfo(h.ctx, flow.RunView{
			ID:     "run-copy-nil",
			Title:  "Nil origin test",
			Status: "queued",
		})
		if nilInfo.OriginSessionID != nil {
			t.Fatalf("toFlowRunInfo nil OriginSessionID = %q, want nil", *nilInfo.OriginSessionID)
		}
	})

	t.Run("get_run_propagates_origin_session_id_for_mcp_side_session_idor", func(t *testing.T) {
		otherSID := "chat-other-2"
		if err := h.store.InsertSession(h.ctx, db.SessionRecord{
			ID:                otherSID,
			PrimaryProjectID:  &h.projID,
			Title:             "Other Chat",
			Source:            "web",
			TaskKind:          "feature",
			Mode:              "act",
			WorktreePath:      h.repoDir,
			RoleID:            "implementer",
			EngineID:          "stub",
			ModelID:           "m1",
			BehaviorProfileID: "std-prof",
			AttentionState:    "idle",
			UpdatedAt:         time.Now().Unix(),
		}); err != nil {
			t.Fatalf("InsertSession other: %v", err)
		}

		ownedRun, err := h.flowEng.CreateRun(h.ctx, flow.RunSpec{
			ID:               "run-owned-by-parent",
			PrimaryProjectID: &h.projID,
			OriginSessionID:  &h.chatSID,
			Title:            "Parent Owned Run",
			Nodes: []flow.NodeSpec{{
				ID:         "n1",
				Kind:       flow.NodeKindExec,
				ProjectID:  h.projID,
				RepoPath:   h.repoDir,
				Title:      "Step 1",
				PromptSpec: "echo owned",
			}},
		})
		if err != nil {
			t.Fatalf("CreateRun owned: %v", err)
		}
		otherRun, err := h.flowEng.CreateRun(h.ctx, flow.RunSpec{
			ID:               "run-owned-by-other",
			PrimaryProjectID: &h.projID,
			OriginSessionID:  &otherSID,
			Title:            "Other Session Run",
			Nodes: []flow.NodeSpec{{
				ID:         "n1",
				Kind:       flow.NodeKindExec,
				ProjectID:  h.projID,
				RepoPath:   h.repoDir,
				Title:      "Step 1",
				PromptSpec: "echo other",
			}},
		})
		if err != nil {
			t.Fatalf("CreateRun other: %v", err)
		}
		standaloneRun, err := h.flowEng.CreateRun(h.ctx, flow.RunSpec{
			ID:               "run-standalone-no-origin",
			PrimaryProjectID: &h.projID,
			Title:            "Standalone Run",
			Nodes: []flow.NodeSpec{{
				ID:         "n1",
				Kind:       flow.NodeKindExec,
				ProjectID:  h.projID,
				RepoPath:   h.repoDir,
				Title:      "Step 1",
				PromptSpec: "echo standalone",
			}},
		})
		if err != nil {
			t.Fatalf("CreateRun standalone: %v", err)
		}

		gotOwned, err := h.flowCtrl.GetRun(h.ctx, ownedRun.ID)
		if err != nil {
			t.Fatalf("flowCtrl.GetRun(%s): %v", ownedRun.ID, err)
		}
		if gotOwned.OriginSessionID == nil || *gotOwned.OriginSessionID != h.chatSID {
			t.Fatalf("flowCtrl.GetRun(%s) OriginSessionID = %v, want %q", ownedRun.ID, gotOwned.OriginSessionID, h.chatSID)
		}

		sideSID := "side-session-of-parent"
		sideProf := h.prof
		sideProf.EditStrategy.Mode = edit.ModeReadOnly
		if err := h.mcpSrv.RegisterSession(sideSID, "tok-side", &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:        sideSID,
				PrimaryProjectID: &h.projID,
				WorktreePath:     h.repoDir,
				Mode:             "ask_plan",
				EditStrategyMode: edit.ModeReadOnly,
			},
			Profile:         sideProf,
			TurnSeq:         1,
			Interactive:     true,
			IsSideSession:   true,
			ParentSessionID: h.chatSID,
		}); err != nil {
			t.Fatalf("RegisterSession side: %v", err)
		}

		// 1. Implicit lookup via parent_session_id active_flow_run_id succeeds.
		implicitRes := h.callMCPAs(sideSID, "ace_flow_get", map[string]any{})
		if implicitRes.IsError {
			t.Fatalf("side session implicit ace_flow_get failed: %s", implicitRes.Content[0].Text)
		}
		var implicitInfo mcp.FlowRunInfo
		if err := json.Unmarshal([]byte(implicitRes.Content[0].Text), &implicitInfo); err != nil {
			t.Fatalf("decode implicit ace_flow_get: %v", err)
		}
		if implicitInfo.ID != ownedRun.ID || implicitInfo.OriginSessionID == nil || *implicitInfo.OriginSessionID != h.chatSID {
			t.Fatalf("implicit ace_flow_get = (id=%q origin=%v), want (id=%q origin=%q)", implicitInfo.ID, implicitInfo.OriginSessionID, ownedRun.ID, h.chatSID)
		}

		// 2. Explicit lookup of parent-owned run succeeds.
		explicitRes := h.callMCPAs(sideSID, "ace_flow_get", map[string]any{"run_id": ownedRun.ID})
		if explicitRes.IsError {
			t.Fatalf("side session explicit ace_flow_get(owned) failed: %s", explicitRes.Content[0].Text)
		}

		// 3. Explicit lookup of another session's run is rejected.
		otherRes := h.callMCPAs(sideSID, "ace_flow_get", map[string]any{"run_id": otherRun.ID})
		if !otherRes.IsError || !strings.Contains(otherRes.Content[0].Text, "not accessible from this side session") {
			t.Fatalf("side session ace_flow_get(other) = (isErr=%v text=%q), want IDOR rejection", otherRes.IsError, otherRes.Content[0].Text)
		}

		// 4. Explicit lookup of a standalone run (nil origin_session_id) is rejected.
		standaloneRes := h.callMCPAs(sideSID, "ace_flow_get", map[string]any{"run_id": standaloneRun.ID})
		if !standaloneRes.IsError || !strings.Contains(standaloneRes.Content[0].Text, "not accessible from this side session") {
			t.Fatalf("side session ace_flow_get(standalone) = (isErr=%v text=%q), want IDOR rejection", standaloneRes.IsError, standaloneRes.Content[0].Text)
		}
	})
}

func TestFlowWorkerRecoverInterruptedClearsFlowAttentionStates(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	assertStoreForeignKeysEnabled(t, ctx, store)

	seed := func(id, source, flowNodeID, state, summary string) {
		t.Helper()
		var nodePtr *string
		if flowNodeID != "" {
			n := flowNodeID
			nodePtr = &n
		}
		if err := store.InsertSession(ctx, db.SessionRecord{
			ID:                id,
			FlowNodeID:        nodePtr,
			Title:             id,
			Source:            source,
			TaskKind:          "general",
			Mode:              "act",
			WorktreePath:      tmp,
			RoleID:            "implementer",
			EngineID:          "eng",
			ModelID:           "mod",
			BehaviorProfileID: "default",
			AttentionState:    state,
			UpdatedAt:         100,
		}); err != nil {
			t.Fatalf("InsertSession(%s): %v", id, err)
		}
		if summary != "" {
			if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET attention_summary = ? WHERE id = ?;`, summary, id); err != nil {
				t.Fatalf("set attention_summary(%s): %v", id, err)
			}
		}
	}

	seed("flow-handoff", "flow", "", "handoff", "human needed")
	seed("flow-blocked", "flow", "", "blocked", "blocked")
	seed("flow-errored", "flow", "", "errored", "failed")
	seed("node-errored", "web", "n-1", "errored", "node failed")
	seed("web-handoff", "web", "", "handoff", "keep web handoff")
	seed("web-blocked", "web", "   ", "blocked", "keep web blocked")
	seed("web-errored", "web", "", "errored", "keep web errored")

	if err := recoverInterruptedSessions(ctx, store, 500); err != nil {
		t.Fatalf("recoverInterruptedSessions: %v", err)
	}

	check := func(id, wantState string, wantSummaryValid bool, wantUpdatedAt int64) {
		t.Helper()
		var st string
		var sum sql.NullString
		var upd int64
		if err := store.Reader().QueryRowContext(ctx, `SELECT attention_state, attention_summary, updated_at FROM sessions WHERE id = ?;`, id).Scan(&st, &sum, &upd); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if st != wantState || sum.Valid != wantSummaryValid || upd != wantUpdatedAt {
			t.Fatalf("session %s = (state=%q, summaryValid=%v, updated_at=%d), want (%q, %v, %d)", id, st, sum.Valid, upd, wantState, wantSummaryValid, wantUpdatedAt)
		}
	}
	check("flow-handoff", "idle", false, 500)
	check("flow-blocked", "idle", false, 500)
	check("flow-errored", "idle", false, 500)
	check("node-errored", "idle", false, 500)
	check("web-handoff", "handoff", true, 100)
	check("web-blocked", "blocked", true, 100)
	check("web-errored", "errored", true, 100)
}

func TestFlowWorkerFinalizeAlwaysReturnsToIdle(t *testing.T) {
	h := newFlowMCPTestHarness(t, nil)
	rv, err := h.flowEng.CreateRun(h.ctx, flow.RunSpec{
		PrimaryProjectID: &h.projID,
		OriginSessionID:  &h.chatSID,
		Title:            "Finalize idle run",
		Nodes: []flow.NodeSpec{{
			ID:         "fin-node",
			Kind:       flow.NodeKindAgent,
			ProjectID:  h.projID,
			RepoPath:   h.repoDir,
			Title:      "Finalize node",
			PromptSpec: "Check finalization",
		}},
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	wt := filepath.Join(h.tmp, "wt-fin")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", wt, err)
	}
	workerSID := "flow:" + rv.ID + ":fin-node"

	for idx, midAttention := range []string{"waiting_exec", "errored", "blocked", "handoff"} {
		stateToSet := midAttention
		h.driver.setPromptFn(func(ctx context.Context, _ string, _ []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
			if _, uerr := h.store.Writer().ExecContext(ctx,
				`UPDATE sessions SET attention_state = ?, attention_summary = ? WHERE id = ?;`,
				stateToSet, "transient-"+stateToSet, workerSID,
			); uerr != nil {
				return acp.SessionPromptResult{}, uerr
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "done-" + stateToSet}, nil
		})
		res, rerr := h.flowRunner.RunAgentNode(h.ctx, flow.AgentNodeRequest{
			RunID:        rv.ID,
			NodeID:       "fin-node",
			ProjectID:    h.projID,
			WorktreePath: wt,
			SessionID:    workerSID,
			Prompt:       "turn " + stateToSet,
			Attempt:      idx,
		})
		if rerr != nil || res.Summary != "done-"+stateToSet {
			t.Fatalf("midAttention=%s RunAgentNode = (%+v, %v), want summary done-%s", stateToSet, res, rerr, stateToSet)
		}
		var gotState string
		var gotSummary sql.NullString
		if qerr := h.store.Reader().QueryRowContext(h.ctx, `SELECT attention_state, attention_summary FROM sessions WHERE id = ?;`, workerSID).Scan(&gotState, &gotSummary); qerr != nil {
			t.Fatalf("query session after %s: %v", stateToSet, qerr)
		}
		if gotState != "idle" || gotSummary.Valid {
			t.Fatalf("midAttention=%s post-turn = (state=%q, summaryValid=%v), want (idle, false)", stateToSet, gotState, gotSummary.Valid)
		}
	}
}

type stubSwarmMaxRunsPruner struct {
	ttlCalls   []int64
	pruneCalls []int
	pruneErr   error
}

func (s *stubSwarmMaxRunsPruner) ActiveRunCount() int { return 0 }
func (s *stubSwarmMaxRunsPruner) SweepExpiredRuns(_ context.Context) (int64, error) {
	return 0, nil
}
func (s *stubSwarmMaxRunsPruner) SweepExpiredRunsWithTTL(_ context.Context, ttl int64) (int64, error) {
	s.ttlCalls = append(s.ttlCalls, ttl)
	return 0, nil
}
func (s *stubSwarmMaxRunsPruner) PruneExcessRunsWithLimit(_ context.Context, limit int) (int64, error) {
	s.pruneCalls = append(s.pruneCalls, limit)
	if s.pruneErr != nil {
		return 0, s.pruneErr
	}
	return 1, nil
}

func TestDaemonSweepPrunesExcessSwarmRuns(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	stub := &stubSwarmMaxRunsPruner{}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			Swarm: config.SwarmConfig{
				RetentionHours:  24,
				MaxRetainedRuns: 17,
			},
		},
	}

	var errBuf strings.Builder
	runDaemonFlowSweeps(ctx, store, nil, nil, config.DefaultUserSettings(), tmp, tmp, 1_700_000_000, &errBuf, daemonSweepDeps{
		bundle:      &bundle,
		swarmEngine: stub,
	})
	if len(stub.pruneCalls) != 1 || stub.pruneCalls[0] != 17 {
		t.Fatalf("sweep pruneCalls (bundle fallback) = %v, want [17]", stub.pruneCalls)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected stderr on clean sweep: %q", errBuf.String())
	}

	customSettings := config.DefaultUserSettings()
	customSettings.SwarmMaxRetainedRuns = 9
	stub.pruneErr = errors.New("prune boom")
	runDaemonFlowSweeps(ctx, store, nil, nil, customSettings, tmp, tmp, 1_700_000_100, &errBuf, daemonSweepDeps{
		bundle:      &bundle,
		swarmEngine: stub,
	})
	if len(stub.pruneCalls) != 2 || stub.pruneCalls[1] != 9 {
		t.Fatalf("sweep pruneCalls (settings override) = %v, want [17 9]", stub.pruneCalls)
	}
	if !strings.Contains(errBuf.String(), "swarm max-runs prune: prune boom") {
		t.Fatalf("stderr = %q, want swarm max-runs prune error", errBuf.String())
	}

	errBuf.Reset()
	stub.pruneErr = context.Canceled
	pruneStartupExcessSwarmRuns(ctx, stub, customSettings, bundle.Daemon.Swarm, &errBuf)
	if len(stub.pruneCalls) != 3 || stub.pruneCalls[2] != 9 {
		t.Fatalf("startup pruneCalls = %v, want [17 9 9]", stub.pruneCalls)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("context.Canceled should not write stderr, got %q", errBuf.String())
	}
}

type flowWiringStubBackend struct {
	mu    sync.Mutex
	calls []gate.ExecRequest
	out   gate.ExecOutcome
}

func (s *flowWiringStubBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	out := s.out
	s.mu.Unlock()
	if out.Status == "" {
		out.Status = gate.ExecStatusPassed
	}
	return out, nil
}

func (s *flowWiringStubBackend) StopSession(context.Context, string) error { return nil }

func (s *flowWiringStubBackend) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *flowWiringStubBackend) lastReq() gate.ExecRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) == 0 {
		return gate.ExecRequest{}
	}
	return s.calls[len(s.calls)-1]
}

func TestBuildExecutionStackAutoOffloadWiring(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	baseBundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      filepath.Join(tmp, "data"),
			RuntimeDir:   filepath.Join(tmp, "run"),
			KnowledgeDir: filepath.Join(tmp, "knowledge"),
			Execution: config.ExecutionConfig{
				LightConcurrency:  1,
				HeavyConcurrency:  1,
				QueueWaitTimeoutS: 5,
				SyncExecTimeoutS:  15,
				ActivityTimeoutS:  15,
			},
		},
	}

	t.Run("offload_unconfigured_runs_default_locally", func(t *testing.T) {
		bundle := baseBundle
		bundle.Daemon.Execution.OffloadBrokerURL = ""
		stack, err := buildExecutionStack(bundle, cfgDir, nil, nil, nil)
		if err != nil {
			t.Fatalf("buildExecutionStack: %v", err)
		}
		t.Cleanup(func() {
			stack.acpMgr.Shutdown(ctx)
			if serr := stack.execRouter.Shutdown(ctx); serr != nil {
				t.Errorf("execRouter.Shutdown: %v", serr)
			}
		})
		if stack.execRouter.Offload != nil {
			t.Fatalf("execRouter.Offload = %T, want nil when OffloadBrokerURL is empty", stack.execRouter.Offload)
		}
		if !slices.Equal(stack.execRouter.AutoOffloadPatterns, config.DefaultAutoOffloadPatterns()) {
			t.Fatalf("execRouter.AutoOffloadPatterns = %v, want defaults %v", stack.execRouter.AutoOffloadPatterns, config.DefaultAutoOffloadPatterns())
		}
		out, serr := stack.execRouter.SubmitOrRun(ctx, gate.ExecRequest{
			SessionID:    "sess-local",
			WorktreePath: workDir,
			Cmd:          "printf default-local",
			Backend:      "default",
			LockClass:    "heavy",
		})
		if serr != nil || out.Status != gate.ExecStatusPassed || out.Output != "default-local" ||
			out.ExecutedBackend != "local" || out.RoutingReason != "offload_unconfigured" {
			t.Fatalf("default routing without offload = (%+v, %v), want local passed default-local offload_unconfigured", out, serr)
		}
	})

	t.Run("offload_configured_routes_heavy_and_patterns_only", func(t *testing.T) {
		bundle := baseBundle
		bundle.Daemon.Execution.OffloadBrokerURL = "http://127.0.0.1:1"
		stack, err := buildExecutionStack(bundle, cfgDir, nil, nil, nil)
		if err != nil {
			t.Fatalf("buildExecutionStack: %v", err)
		}
		t.Cleanup(func() {
			stack.acpMgr.Shutdown(ctx)
			if serr := stack.execRouter.Shutdown(ctx); serr != nil {
				t.Errorf("execRouter.Shutdown: %v", serr)
			}
		})
		if stack.execRouter.Offload == nil {
			t.Fatal("execRouter.Offload = nil, want configured HttpOffloadBroker")
		}
		if _, ok := stack.execRouter.Offload.(*gate.HttpOffloadBroker); !ok {
			t.Fatalf("execRouter.Offload = %T, want *gate.HttpOffloadBroker", stack.execRouter.Offload)
		}
		if !slices.Equal(stack.execRouter.AutoOffloadPatterns, config.DefaultAutoOffloadPatterns()) {
			t.Fatalf("execRouter.AutoOffloadPatterns = %v, want defaults %v", stack.execRouter.AutoOffloadPatterns, config.DefaultAutoOffloadPatterns())
		}

		// Replace the HTTP-backed offload backend with a deterministic stub (no broker network calls)
		// to observe router selection for default backend requests.
		offStub := &flowWiringStubBackend{out: gate.ExecOutcome{Status: gate.ExecStatusPassed, Output: "offload-ok"}}
		stack.execRouter.Offload = offStub

		patternOut, serr := stack.execRouter.SubmitOrRun(ctx, gate.ExecRequest{
			SessionID:    "sess-offload",
			WorktreePath: workDir,
			Cmd:          "go test ./...",
			Backend:      "default",
			LockClass:    "light",
		})
		if serr != nil || patternOut.Status != gate.ExecStatusPassed || patternOut.Output != "offload-ok" ||
			patternOut.ExecutedBackend != "offload" || patternOut.RoutingReason != "auto_offload_pattern" {
			t.Fatalf("pattern default routing = (%+v, %v), want offload auto_offload_pattern", patternOut, serr)
		}
		if offStub.callCount() != 1 || offStub.lastReq().Cmd != "go test ./..." || offStub.lastReq().Backend != "default" {
			t.Fatalf("pattern offload call = count=%d last=%+v, want one default go test request", offStub.callCount(), offStub.lastReq())
		}

		heavyOut, serr := stack.execRouter.SubmitOrRun(ctx, gate.ExecRequest{
			SessionID:    "sess-offload",
			WorktreePath: workDir,
			Cmd:          "printf heavy-class",
			Backend:      "default",
			LockClass:    "heavy",
		})
		if serr != nil || heavyOut.Status != gate.ExecStatusPassed || heavyOut.ExecutedBackend != "offload" ||
			heavyOut.RoutingReason != "lock_class=heavy" {
			t.Fatalf("heavy default routing = (%+v, %v), want offload lock_class=heavy", heavyOut, serr)
		}
		if offStub.callCount() != 2 || offStub.lastReq().Cmd != "printf heavy-class" || offStub.lastReq().LockClass != "heavy" {
			t.Fatalf("heavy offload call = count=%d last=%+v, want two calls ending in heavy printf", offStub.callCount(), offStub.lastReq())
		}

		localOut, serr := stack.execRouter.SubmitOrRun(ctx, gate.ExecRequest{
			SessionID:    "sess-offload",
			WorktreePath: workDir,
			Cmd:          "printf local-light",
			Backend:      "default",
			LockClass:    "light",
		})
		if serr != nil || localOut.Status != gate.ExecStatusPassed || localOut.Output != "local-light" ||
			localOut.ExecutedBackend != "local" || localOut.RoutingReason != "default_local" {
			t.Fatalf("light default routing = (%+v, %v), want local passed local-light default_local", localOut, serr)
		}
		if offStub.callCount() != 2 {
			t.Fatalf("lightweight default command called offload stub %d times, want 2 total", offStub.callCount())
		}
	})
}
