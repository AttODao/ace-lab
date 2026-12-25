package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/visual"
	"github.com/coder/websocket"
	_ "modernc.org/sqlite"
)

var (
	testFakeACPBin string
	testProbeBin   string
	testBuildDir   string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ace-server-testbins-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdtemp: %v\n", err)
		os.Exit(1)
	}
	testBuildDir = dir

	fakeOut := filepath.Join(dir, "ace-fake-acp")
	buildFake := exec.Command("go", "build", "-o", fakeOut, "../../cmd/ace-fake-acp")
	if out, berr := buildFake.CombinedOutput(); berr != nil {
		fmt.Fprintf(os.Stderr, "build ace-fake-acp: %v\n%s\n", berr, string(out))
		if rerr := os.RemoveAll(dir); rerr != nil {
			fmt.Fprintf(os.Stderr, "cleanup: %v\n", rerr)
		}
		os.Exit(1)
	}
	testFakeACPBin = fakeOut

	// Build a minimal real probe binary (bare basename "testprobe") that prints argv[1:] and
	// exits with PROBE_EXIT_CODE when requested (for verifying direct non-shell exec and exit!=0).
	probeSrc := filepath.Join(dir, "probe.go")
	probeCode := `package main
import (
	"fmt"
	"os"
	"strconv"
	"strings"
)
func main() {
	if len(os.Args) > 1 && os.Args[1] == "fail" {
		fmt.Fprintln(os.Stderr, "unit inactive")
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "code" && len(os.Args) > 2 {
		c, err := strconv.Atoi(os.Args[2])
		if err != nil {
			os.Exit(2)
		}
		os.Exit(c)
	}
	fmt.Println(strings.Join(os.Args[1:], "|"))
}
`
	if werr := os.WriteFile(probeSrc, []byte(probeCode), 0o600); werr != nil {
		fmt.Fprintf(os.Stderr, "write probe src: %v\n", werr)
		os.Exit(1)
	}
	probeOut := filepath.Join(dir, "testprobe")
	buildProbe := exec.Command("go", "build", "-o", probeOut, probeSrc)
	if out, berr := buildProbe.CombinedOutput(); berr != nil {
		fmt.Fprintf(os.Stderr, "build testprobe: %v\n%s\n", berr, string(out))
		os.Exit(1)
	}
	testProbeBin = probeOut

	code := m.Run()
	if rerr := os.RemoveAll(dir); rerr != nil {
		fmt.Fprintf(os.Stderr, "cleanup build dir: %v\n", rerr)
	}
	os.Exit(code)
}

type testEnv struct {
	t         *testing.T
	tmp       string
	homeDir   string
	configDir string
	dataDir   string
	runDir    string
	repoPF    string
	repoDF    string
	secretFil string
	archiveDB string
	store     *db.Store
	blobStore *blobs.Store
	bus       *notify.EventBus
	outbox    *notify.OutboxWorker
	broker    *policy.Broker
	acpMgr    *acp.WorkerManager
	flowEng   *flow.FlowEngine
	cpMgr     *ship.CheckpointManager
	clock     *config.FakeClock
	server    *Server
	ts        *httptest.Server
	compatTS  *httptest.Server
	probeRuns atomic.Int32
}

func isolateXDG(t *testing.T, tmp string) (homeDir, cfgDir, dataDir, runDir string) {
	t.Helper()
	homeDir = filepath.Join(tmp, "home")
	cfgDir = filepath.Join(tmp, "xdg-config", "ace-lab")
	dataDir = filepath.Join(tmp, "xdg-data", "ace-lab")
	runDir = filepath.Join(tmp, "run")
	for _, d := range []string{homeDir, cfgDir, dataDir, runDir, filepath.Join(dataDir, "db"), filepath.Join(dataDir, "blobs"), filepath.Join(dataDir, "knowledge"), filepath.Join(dataDir, "scratch")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	t.Setenv("PATH", testBuildDir+":"+os.Getenv("PATH"))
	return homeDir, cfgDir, dataDir, runDir
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo %s: %v", dir, err)
	}
	runCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}
	runCmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runCmd("add", "README.md")
	runCmd("commit", "-m", "initial")
}

func createTestArchiveDB(t *testing.T, path string) {
	t.Helper()
	dsn := "file:" + path + "?_pragma=journal_mode(DELETE)&_pragma=foreign_keys(1)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open temp archive db: %v", err)
	}
	ddl := `
		CREATE TABLE archived_sessions (
			id TEXT PRIMARY KEY,
			source TEXT,
			model TEXT,
			title TEXT,
			project_tokens TEXT NOT NULL DEFAULT 'proj:GENERAL',
			started_at REAL,
			ended_at REAL,
			end_reason TEXT,
			message_count INTEGER,
			updated_at INTEGER NOT NULL
		);
		CREATE VIRTUAL TABLE archived_events_fts USING fts5(
			session_id UNINDEXED, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text,
			tokenize = 'trigram'
		);
		INSERT INTO archived_sessions(id, source, model, title, project_tokens, message_count, updated_at)
		VALUES ('arch-01', 'legacy', 'model-x', 'Archived charging investigation', 'proj:GENERAL', 4, 1700000001);
		INSERT INTO archived_events_fts(session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		VALUES ('arch-01', 'proj:GENERAL', 'Archived charging investigation', '充電上限 archived note', '', '');
		INSERT INTO archived_sessions(id, source, model, title, project_tokens, message_count, updated_at)
		VALUES ('arch-pf-02', 'legacy', 'model-x', 'Archived PF UI note', 'proj:PF', 2, 1700000002);
		INSERT INTO archived_events_fts(session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		VALUES ('arch-pf-02', 'proj:PF', 'Archived PF UI note', 'UI layout fix', '', '');
	`
	if _, err := conn.Exec(ddl); err != nil {
		cerr := conn.Close()
		t.Fatalf("seed archive db: %v (close: %v)", err, cerr)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close temp archive db: %v", err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("chmod 0444 archive db: %v", err)
	}
}

type envConfig struct {
	withArchive     bool
	withWebhookSec  bool
	quotaGuard      quota.Guard
	streamBufSize   int
	streamWriteTO   time.Duration
	onReplayHook    func()
	disallowModels  []string
	supportsSteer   bool
	withFlowBackend gate.ExecutionBackend
	withFakeACP     bool
}

func newTestEnv(t *testing.T, ec envConfig) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	homeDir, cfgDir, dataDir, runDir := isolateXDG(t, tmp)
	repoPF := filepath.Join(tmp, "repos", "pf")
	repoDF := filepath.Join(tmp, "repos", "df")
	initGitRepo(t, repoPF)
	initGitRepo(t, repoDF)

	var archPath string
	if ec.withArchive {
		archPath = filepath.Join(dataDir, "db", "archive-ro.db")
		createTestArchiveDB(t, archPath)
	}
	var secFile string
	if ec.withWebhookSec {
		secFile = filepath.Join(cfgDir, "forgejo-secret")
		if err := os.WriteFile(secFile, []byte("top-secret-hmac-key\n"), 0o600); err != nil {
			t.Fatalf("write webhook secret: %v", err)
		}
	}

	clock := config.NewFakeClock(time.Unix(1750000000, 0).UTC())
	prof := config.ModelBehaviorProfile{ProfileID: "default-prof"}
	prof.EditStrategy.Mode = "fuzzy_4stage"
	prof.EditStrategy.MaxSingleEditLines = 100
	prof.EditStrategy.BlockShellFileMutation = true
	prof.ToolPreset.Preset = "standard"
	prof.ToolPreset.ToolOutputMaxLines = 80
	prof.ContextPolicy.PruneAfterTurns = 2
	prof.ContextPolicy.HandoffThresholdPct = 75
	prof.ContextPolicy.MaxActiveSkills = 3
	prof.WorkflowPolicy.RequirePlanAboveFiles = 3
	prof.WorkflowPolicy.MaxSameErrorBeforeReplan = 2
	prof.WorkflowPolicy.ReviewStrictness = "standard"

	engCmd := "true"
	if ec.withFakeACP {
		engCmd = testFakeACPBin
	}
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			ListenAddr:               "127.0.0.1:0",
			DataDir:                  dataDir,
			ArchiveDBPath:            archPath,
			KnowledgeDir:             filepath.Join(dataDir, "knowledge"),
			VendorSkillsDir:          filepath.Join(dataDir, "knowledge", "vendor-skills"),
			RuntimeDir:               runDir,
			MaxWarmWorkers:           3,
			IdleTTLSec:               600,
			GraceSeconds:             5,
			ForgejoWebhookSecretFile: secFile,
			Approvals: config.ApprovalsConfig{
				DenyGlobs: append([]string(nil), config.DefaultDenyGlobs...),
				AllowProbeCommands: []config.ProbeCommandRule{
					{Binary: "testprobe"},
				},
			},
			Execution: config.ExecutionConfig{
				LightConcurrency:   4,
				HeavyConcurrency:   1,
				QueueWaitTimeoutS:  60,
				SyncExecTimeoutS:   180,
				ActivityTimeoutS:   180,
				OffloadCommand:     "offload run",
				OffloadLeaseTTLSec: 120,
				OffloadWoLGraceSec: 600,
			},
			Quota: config.QuotaConfig{
				Mode:               "unlimited",
				MinRemainingRatio:  0.05,
				WarnRemainingRatio: 0.30,
				CircuitBreaker429S: 120,
				ProbeTimeoutS:      10,
				ProbeCacheTTLS:     30,
			},
			Ship: config.ShipConfig{
				Policy:                  "local_commit",
				CheckpointMaxTurns:      20,
				CheckpointRetentionDays: 7,
			},
			Projects: []config.ProjectConfig{
				{ID: "pf", Monogram: "PF", CategoryGlyph: "app", DisplayName: "ProjPF", RootPath: repoPF, AccentToken: "aqua"},
				{ID: "df", Monogram: "DF", CategoryGlyph: "os", DisplayName: "ProjDF", RootPath: repoDF, AccentToken: "blue"},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-a": {
					Command:              engCmd,
					UnlimitedQuota:       true,
					SupportsMidTurnSteer: ec.supportsSteer,
					SupportsSessionLoad:  false,
					SupportsSessionFork:  false,
				},
				"eng-b": {
					Command:        engCmd,
					UnlimitedQuota: true,
				},
			},
		},
		Routing: config.RoutingConfig{
			DisallowModels: ec.disallowModels,
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleArchitect:   {Engine: "eng-a", Model: "model-a", BehaviorProfile: "default-prof"},
				config.RoleImplementer: {Engine: "eng-a", Model: "model-a", BehaviorProfile: "default-prof"},
				config.RoleReviewer:    {Engine: "eng-a", Model: "model-a", BehaviorProfile: "default-prof", Vision: true},
				config.RoleFast:        {Engine: "eng-a", Model: "model-fast", BehaviorProfile: "default-prof"},
			},
		},
		Profiles: map[string]config.ModelBehaviorProfile{
			"default-prof": prof,
		},
	}

	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("new blobs store: %v", err)
	}
	var dbOpts []db.Option
	dbOpts = append(dbOpts, db.WithClock(clock))
	if archPath != "" {
		dbOpts = append(dbOpts, db.WithArchiveDBPath(archPath))
	}
	store, err := db.Open(context.Background(), filepath.Join(dataDir, "db", "core.db"), bs, dbOpts...)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	bus := notify.NewEventBus(DefaultStreamBufferSize)
	outbox, err := notify.NewOutboxWorker(store, nil, notify.WithClock(clock))
	if err != nil {
		t.Fatalf("new outbox: %v", err)
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(cfgDir), policy.WithHomeDir(homeDir))
	mcpSrv := mcp.NewServer(store, bs, broker, mcp.WithClock(clock))
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(bs),
		acp.WithEventBus(bus),
		acp.WithQuotaGuard(ec.quotaGuard),
		acp.WithClock(clock),
	)
	backend := ec.withFlowBackend
	if backend == nil {
		backend = gate.NewLocalExecutor(bundle.Daemon.Execution, gate.WithLocalClock(clock), gate.WithLocalStore(store), gate.WithLocalEventBus(bus))
	}
	cpMgr := ship.NewCheckpointManager(store, runDir, ship.WithClock(clock))
	flowEng, err := flow.NewFlowEngine(store,
		flow.WithClock(clock),
		flow.WithWorktreesRoot(filepath.Join(dataDir, "worktrees")),
		flow.WithBackend(backend),
		flow.WithEventBus(bus),
		flow.WithOutbox(outbox),
		flow.WithCheckpoints(cpMgr),
	)
	if err != nil {
		t.Fatalf("new flow engine: %v", err)
	}

	env := &testEnv{
		t:         t,
		tmp:       tmp,
		homeDir:   homeDir,
		configDir: cfgDir,
		dataDir:   dataDir,
		runDir:    runDir,
		repoPF:    repoPF,
		repoDF:    repoDF,
		secretFil: secFile,
		archiveDB: archPath,
		store:     store,
		blobStore: bs,
		bus:       bus,
		outbox:    outbox,
		broker:    broker,
		acpMgr:    acpMgr,
		flowEng:   flowEng,
		cpMgr:     cpMgr,
		clock:     clock,
	}

	srv, err := New(Options{
		Bundle:                bundle,
		ConfigDir:             cfgDir,
		Store:                 store,
		Blobs:                 bs,
		Policy:                broker,
		Bus:                   bus,
		Outbox:                outbox,
		Quota:                 ec.quotaGuard,
		MCP:                   mcpSrv,
		ACP:                   acpMgr,
		Backend:               backend,
		Checkpoints:           cpMgr,
		Flow:                  flowEng,
		Clock:                 clock,
		FixtureMode:           !ec.withFakeACP,
		StreamBufferSize:      ec.streamBufSize,
		StreamWriteTimeout:    ec.streamWriteTO,
		OnReplaySnapshotTaken: ec.onReplayHook,
		OnProbeExec: func(_ []string) {
			env.probeRuns.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.SyncProjects(context.Background()); err != nil {
		t.Fatalf("sync projects: %v", err)
	}
	env.server = srv
	env.ts = httptest.NewServer(srv.Handler())
	env.compatTS = httptest.NewServer(srv.CompatStatusHandler())

	t.Cleanup(func() {
		env.ts.Close()
		env.compatTS.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if serr := env.server.Shutdown(shutCtx); serr != nil {
			t.Errorf("server shutdown: %v", serr)
		}
		env.acpMgr.Shutdown(shutCtx)
		if cerr := env.store.Close(); cerr != nil {
			t.Errorf("store close: %v", cerr)
		}
	})
	return env
}

func (e *testEnv) doJSON(method, path string, body any) (int, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, r)
	if err != nil {
		e.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatalf("http %s %s: %v", method, path, err)
	}
	data, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		e.t.Fatalf("read/close %s %s: read=%v close=%v", method, path, rerr, cerr)
	}
	return resp.StatusCode, data
}

func assertAPIErrorEnvelope(t *testing.T, body []byte, wantCode string) {
	t.Helper()
	var env apiErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("error body is not JSON envelope: %v; raw=%s", err, string(body))
	}
	if env.Error.Code == "" || env.Error.Message == "" {
		t.Fatalf("error envelope missing code/message: %+v", env)
	}
	if wantCode != "" && env.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q (msg=%q)", env.Error.Code, wantCode, env.Error.Message)
	}
}

func TestHTTPBootstrapProjectlessPromotionAndArchivePoolIsolation(t *testing.T) {
	env := newTestEnv(t, envConfig{withArchive: true})

	// Create Projectless [GN] General session.
	status, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Initial scratch",
		"mode":               "act",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /sessions status = %d, body = %s", status, string(raw))
	}
	var created sessionView
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created session: %v", err)
	}
	if created.Monogram != "GN" || created.PrimaryProjectID != nil || created.AccentToken != "neutral" {
		t.Fatalf("unexpected projectless session: %+v", created)
	}
	scratchDir := filepath.Join(env.dataDir, "scratch", created.ID)
	if info, err := os.Stat(scratchDir); err != nil || !info.IsDir() {
		t.Fatalf("expected scratch dir %s to exist: %v", scratchDir, err)
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "notes.md"), []byte("scratch data\n"), 0o644); err != nil {
		t.Fatalf("write scratch note: %v", err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(scratchDir, "evil_link")); err != nil {
		t.Fatalf("symlink evil_link: %v", err)
	}

	// GET /api/v1/sessions/{id}
	status, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+created.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /sessions/{id} status = %d, body = %s", status, string(raw))
	}

	// PATCH title syncs events_fts.
	status, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+created.ID, map[string]any{
		"title": "充電上限 investigation",
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH /sessions/{id} status = %d, body = %s", status, string(raw))
	}
	hits, err := env.store.SearchEvents(context.Background(), "GENERAL", "充電上限")
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 GENERAL hit after rename, got len=%d err=%v", len(hits), err)
	}

	// Guard: 409 Conflict when running or waiting_exec.
	for _, busyState := range []string{"running", "waiting_exec"} {
		if _, err := env.store.Writer().Exec(`UPDATE sessions SET attention_state = ? WHERE id = ?;`, busyState, created.ID); err != nil {
			t.Fatalf("set state %s: %v", busyState, err)
		}
		st, b := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+created.ID+"/project", map[string]any{
			"primary_project_id": "pf",
		})
		if st != http.StatusConflict {
			t.Fatalf("promote while %s: status=%d want 409 body=%s", busyState, st, string(b))
		}
		assertAPIErrorEnvelope(t, b, "session_busy")
	}
	if _, err := env.store.Writer().Exec(`UPDATE sessions SET attention_state = 'idle' WHERE id = ?;`, created.ID); err != nil {
		t.Fatalf("reset idle: %v", err)
	}

	// Promote NULL -> "pf" (symlink-safe scratch import, scratch removal, atomic FTS5 rewrite).
	status, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+created.ID+"/project", map[string]any{
		"primary_project_id": "pf",
		"linked_project_ids": []string{"df"},
	})
	if status != http.StatusOK {
		t.Fatalf("promote NULL->pf status=%d body=%s", status, string(raw))
	}
	var promoted struct {
		Session         sessionView `json:"session"`
		ImportedFiles   []string    `json:"imported_files"`
		SkippedSymlinks []string    `json:"skipped_symlinks"`
		GitBranch       string      `json:"git_branch"`
	}
	if err := json.Unmarshal(raw, &promoted); err != nil {
		t.Fatalf("decode promote response: %v", err)
	}
	if promoted.Session.Monogram != "PF" || promoted.GitBranch != "ace/"+created.ID {
		t.Fatalf("unexpected promoted session: %+v", promoted)
	}
	if len(promoted.ImportedFiles) != 1 || promoted.ImportedFiles[0] != "notes.md" {
		t.Fatalf("imported_files = %v, want [notes.md]", promoted.ImportedFiles)
	}
	if len(promoted.SkippedSymlinks) != 1 || promoted.SkippedSymlinks[0] != "evil_link" {
		t.Fatalf("skipped_symlinks = %v, want [evil_link]", promoted.SkippedSymlinks)
	}
	importedNote := filepath.Join(promoted.Session.WorktreePath, ship.ScratchImportDirName, "notes.md")
	gotNote, err := os.ReadFile(importedNote)
	if err != nil || string(gotNote) != "scratch data\n" {
		t.Fatalf("read imported note %s: got=%q err=%v", importedNote, string(gotNote), err)
	}
	if _, err := os.Lstat(filepath.Join(promoted.Session.WorktreePath, ship.ScratchImportDirName, "evil_link")); !os.IsNotExist(err) {
		t.Fatalf("evil_link must not be copied into imported dir")
	}
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("old scratch dir %s should be removed after promotion", scratchDir)
	}
	// FTS5 rewritten atomically.
	gnHits, err := env.store.SearchEvents(context.Background(), "GENERAL", "充電上限")
	if err != nil || len(gnHits) != 0 {
		t.Fatalf("expected 0 GENERAL hits post-promote, got %d err=%v", len(gnHits), err)
	}
	pfHits, err := env.store.SearchEvents(context.Background(), "PF", "充電上限")
	if err != nil || len(pfHits) < 1 {
		t.Fatalf("expected >=1 PF hits post-promote, got %d err=%v", len(pfHits), err)
	}

	// Reject PF -> null and PF -> df with 422.
	for _, body := range []map[string]any{
		{"primary_project_id": nil},
		{"primary_project_id": "df"},
	} {
		st, b := env.doJSON(http.MethodPatch, "/api/v1/sessions/"+created.ID+"/project", body)
		if st != http.StatusUnprocessableEntity {
			t.Fatalf("invalid transition %v status=%d want 422 body=%s", body, st, string(b))
		}
		assertAPIErrorEnvelope(t, b, "invalid_project_transition")
	}

	// Bootstrap includes projects, general_bucket, sessions, active_flows.
	status, raw = env.doJSON(http.MethodGet, "/api/v1/bootstrap?after_seq=0", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /bootstrap status=%d body=%s", status, string(raw))
	}
	var boot struct {
		Projects      []projectView     `json:"projects"`
		GeneralBucket generalBucketView `json:"general_bucket"`
		LatestSeq     int64             `json:"latest_seq"`
	}
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if len(boot.Projects) != 2 || boot.GeneralBucket.Monogram != "GN" || boot.LatestSeq == 0 {
		t.Fatalf("unexpected bootstrap payload: %+v", boot)
	}

	// Archive pool isolation: 20 concurrent requests with include_archive=true vs false.
	st, raw := env.doJSON(http.MethodGet, "/api/v1/sessions?q="+urlQueryEscape("充電上限"), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /sessions?q= status=%d body=%s", st, string(raw))
	}
	var noArch struct {
		Sessions []sessionView `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &noArch); err != nil {
		t.Fatalf("decode noArch: %v", err)
	}
	for _, s := range noArch.Sessions {
		if s.ID == "arch-01" {
			t.Fatalf("archive session leaked when include_archive=false")
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 20)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, rerr := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/sessions?include_archive=true&project=GENERAL&q="+urlQueryEscape("充電上限"), nil)
			if rerr != nil {
				errCh <- rerr
				return
			}
			resp, derr := env.ts.Client().Do(req)
			if derr != nil {
				errCh <- derr
				return
			}
			b, rdErr := io.ReadAll(resp.Body)
			clErr := resp.Body.Close()
			if rdErr != nil || clErr != nil {
				errCh <- fmt.Errorf("read=%v close=%v", rdErr, clErr)
				return
			}
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("status=%d body=%s", resp.StatusCode, string(b))
				return
			}
			var withArch struct {
				Sessions []sessionView `json:"sessions"`
			}
			if jerr := json.Unmarshal(b, &withArch); jerr != nil {
				errCh <- jerr
				return
			}
			found := false
			for _, s := range withArch.Sessions {
				if s.ID == "arch-01" && s.Archived {
					found = true
				}
				if s.ID == "arch-pf-02" {
					errCh <- fmt.Errorf("proj:PF archive leaked into proj:GENERAL query")
					return
				}
			}
			if !found {
				errCh <- fmt.Errorf("missing arch-01 in include_archive=true response: %s", string(b))
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent archive query error: %v", e)
	}

	// Create a second projectless session and verify DELETE cascades DB AND removes scratch/<id>.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{
		"primary_project_id": nil,
		"title":              "Delete me",
	})
	if st != http.StatusCreated {
		t.Fatalf("create delete target status=%d body=%s", st, string(raw))
	}
	var delTarget sessionView
	if err := json.Unmarshal(raw, &delTarget); err != nil {
		t.Fatalf("decode delTarget: %v", err)
	}
	delScratch := filepath.Join(env.dataDir, "scratch", delTarget.ID)
	if err := os.WriteFile(filepath.Join(delScratch, "tmp.txt"), []byte("bye"), 0o600); err != nil {
		t.Fatalf("write tmp.txt: %v", err)
	}
	st, raw = env.doJSON(http.MethodDelete, "/api/v1/sessions/"+delTarget.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE session status=%d body=%s", st, string(raw))
	}
	if _, err := os.Stat(delScratch); !os.IsNotExist(err) {
		t.Fatalf("expected scratch dir %s to be deleted", delScratch)
	}
	var remaining int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?;`, delTarget.ID).Scan(&remaining); err != nil {
		t.Fatalf("count deleted session: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("deleted session still exists in DB")
	}
}

func seedHandoffTestCard(t *testing.T, env *testEnv, sessionID, cardID, probeCmd string) {
	t.Helper()
	card := mcp.HandoffCardPayload{
		CardID: cardID,
		Title:  "Approve action",
		Reason: "Operator approval needed",
		VerifyProbe: &mcp.VerifyProbe{
			Cmd:        probeCmd,
			Backend:    "local",
			LockClass:  "light",
			TimeoutSec: 5,
		},
		QuickReplies: []mcp.QuickReply{
			{ID: "confirm", Label: "Confirm", ReplyText: "Confirmed", Intent: "confirm", ActionMode: "send", RunVerifyProbe: true},
			{ID: "err", Label: "Error", ReplyText: "Report error", Intent: "error", ActionMode: "send", RunVerifyProbe: false},
			{ID: "prefill", Label: "Prefill", ReplyText: "Draft reply", Intent: "confirm", ActionMode: "prefill_input", RunVerifyProbe: false},
		},
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	if _, err := env.store.Writer().Exec(
		`INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES (?, ?, 'pending', ?, ?);`,
		cardID, sessionID, string(raw), env.clock.Now().Unix(),
	); err != nil {
		t.Fatalf("insert handoff card: %v", err)
	}
}

func TestHTTPHandoffReplyTamperIDORAndProbeNonZeroExit(t *testing.T) {
	env := newTestEnv(t, envConfig{})

	_, rawA := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": "pf", "title": "Session A"})
	_, rawB := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": "pf", "title": "Session B"})
	var sA, sB sessionView
	if err := json.Unmarshal(rawA, &sA); err != nil {
		t.Fatalf("decode sA: %v", err)
	}
	if err := json.Unmarshal(rawB, &sB); err != nil {
		t.Fatalf("decode sB: %v", err)
	}

	seedHandoffTestCard(t, env, sA.ID, "card-a", "testprobe ok")
	seedHandoffTestCard(t, env, sB.ID, "card-b", "testprobe ok")

	cardStatus := func(id string) string {
		t.Helper()
		var st string
		if err := env.store.Reader().QueryRow(`SELECT status FROM handoff_cards WHERE id = ?;`, id).Scan(&st); err != nil {
			t.Fatalf("query card %s status: %v", id, err)
		}
		return st
	}

	// 1. Cross-session IDOR -> 404, card-b remains pending, probeRuns == 0.
	st, b := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-b",
		"reply_id": "confirm",
	})
	if st != http.StatusNotFound || cardStatus("card-b") != "pending" || env.probeRuns.Load() != 0 {
		t.Fatalf("IDOR check failed: st=%d cardB=%s probeRuns=%d body=%s", st, cardStatus("card-b"), env.probeRuns.Load(), string(b))
	}

	// 2. Forged run_verify_probe / invalid reply_id / free_text with probe / probe bypass -> 400, probeRuns == 0.
	badBodies := []map[string]any{
		{"card_id": "card-a", "reply_id": "err", "run_verify_probe": true},
		{"card_id": "card-a", "reply_id": "prefill", "run_verify_probe": true},
		{"card_id": "card-a", "free_text": "looks good", "run_verify_probe": true},
		{"card_id": "card-a", "reply_id": "nonexistent"},
		{"card_id": "card-a", "reply_id": "confirm", "run_verify_probe": false},
		// 3. Unknown JSON field injection.
		{"card_id": "card-a", "reply_id": "confirm", "verify_probe": map[string]any{"cmd": "id"}},
	}
	for i, bb := range badBodies {
		st, b := env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", bb)
		if st != http.StatusBadRequest || cardStatus("card-a") != "pending" || env.probeRuns.Load() != 0 {
			t.Fatalf("case %d failed: st=%d cardA=%s probeRuns=%d body=%s", i, st, cardStatus("card-a"), env.probeRuns.Load(), string(b))
		}
		assertAPIErrorEnvelope(t, b, "")
	}

	// 4. Tampered DB card_json BEFORE CAS -> 422, card stays pending, probeRuns == 0.
	seedHandoffTestCard(t, env, sA.ID, "card-tamper", "systemctl is-active foo; id")
	st, b = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-tamper",
		"reply_id": "confirm",
	})
	if st != http.StatusUnprocessableEntity || cardStatus("card-tamper") != "pending" || env.probeRuns.Load() != 0 {
		t.Fatalf("tamper check failed: st=%d card=%s probeRuns=%d body=%s", st, cardStatus("card-tamper"), env.probeRuns.Load(), string(b))
	}
	assertAPIErrorEnvelope(t, b, "policy_denied")

	// 5. verify_probe non-zero exit blocks completion and appends stderr ("unit inactive") to events.
	seedHandoffTestCard(t, env, sA.ID, "card-fail", "testprobe fail")
	st, b = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-fail",
		"reply_id": "confirm",
	})
	if st != http.StatusOK || cardStatus("card-fail") != "answered" || env.probeRuns.Load() != 1 {
		t.Fatalf("probe fail case: st=%d card=%s probeRuns=%d body=%s", st, cardStatus("card-fail"), env.probeRuns.Load(), string(b))
	}
	var failResp struct {
		VerificationStatus string `json:"verification_status"`
		CompletionBlocked  bool   `json:"completion_blocked"`
		ProbeExitCode      int    `json:"probe_exit_code"`
		ProbeStderr        string `json:"probe_stderr"`
	}
	if err := json.Unmarshal(b, &failResp); err != nil {
		t.Fatalf("decode probe fail resp: %v", err)
	}
	if failResp.VerificationStatus == "passed" || !failResp.CompletionBlocked || failResp.ProbeExitCode != 1 || !strings.Contains(failResp.ProbeStderr, "unit inactive") {
		t.Fatalf("unexpected probe fail response: %+v", failResp)
	}
	var evCount int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'probe_result' AND instr(error_or_cmd_excerpt, 'unit inactive') > 0;`, sA.ID).Scan(&evCount); err != nil {
		t.Fatalf("query probe event: %v", err)
	}
	if evCount != 1 {
		t.Fatalf("expected probe_result event containing 'unit inactive', got %d", evCount)
	}

	// 6. Replay on answered/expired/canceled card -> 409, probeRuns unchanged (still 1).
	st, b = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", map[string]any{
		"card_id":  "card-fail",
		"reply_id": "confirm",
	})
	if st != http.StatusConflict || env.probeRuns.Load() != 1 {
		t.Fatalf("replay answered failed: st=%d probeRuns=%d body=%s", st, env.probeRuns.Load(), string(b))
	}
	for _, termStatus := range []string{"expired", "canceled"} {
		cid := "card-" + termStatus
		seedHandoffTestCard(t, env, sA.ID, cid, "testprobe ok")
		if _, err := env.store.Writer().Exec(`UPDATE handoff_cards SET status = ? WHERE id = ?;`, termStatus, cid); err != nil {
			t.Fatalf("mark %s: %v", cid, err)
		}
		st, b = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sA.ID+"/handoff-reply", map[string]any{
			"card_id":  cid,
			"reply_id": "confirm",
		})
		if st != http.StatusConflict || env.probeRuns.Load() != 1 {
			t.Fatalf("replay %s failed: st=%d probeRuns=%d body=%s", termStatus, st, env.probeRuns.Load(), string(b))
		}
	}
}

func TestHTTPHandoffReply20Goroutine409ConflictRace(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	_, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": "pf", "title": "Race session"})
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode sess: %v", err)
	}
	seedHandoffTestCard(t, env, sess.ID, "race-card", "testprobe hello")

	const workers = 20
	startCh := make(chan struct{})
	var okCount, conflictCount, otherCount atomic.Int32
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			body, err := json.Marshal(map[string]any{"card_id": "race-card", "reply_id": "confirm"})
			if err != nil {
				otherCount.Add(1)
				return
			}
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/sessions/"+sess.ID+"/handoff-reply", bytes.NewReader(body))
			if err != nil {
				otherCount.Add(1)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := env.ts.Client().Do(req)
			if err != nil {
				otherCount.Add(1)
				return
			}
			if _, rerr := io.Copy(io.Discard, resp.Body); rerr != nil {
				otherCount.Add(1)
			}
			if cerr := resp.Body.Close(); cerr != nil {
				otherCount.Add(1)
			}
			switch resp.StatusCode {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				otherCount.Add(1)
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if okCount.Load() != 1 || conflictCount.Load() != 19 || otherCount.Load() != 0 || env.probeRuns.Load() != 1 {
		t.Fatalf("CAS race mismatch: ok=%d conflict=%d other=%d probeRuns=%d",
			okCount.Load(), conflictCount.Load(), otherCount.Load(), env.probeRuns.Load())
	}
}

func TestEventBusAndWSSlowClientNonBlockingAndReplayOverlap(t *testing.T) {
	// Subtest 1: Deterministic DB-to-live replay overlap with onReplaySnapshotTaken hook.
	t.Run("replay_overlap_zero_gap_zero_dup", func(t *testing.T) {
		var env *testEnv
		var sessID string
		hookFired := atomic.Bool{}
		hook := func() {
			if hookFired.Swap(true) {
				return
			}
			for seq := int64(6); seq <= 7; seq++ {
				env.bus.Publish(notify.Event{
					Seq:       seq,
					SessionID: sessID,
					Kind:      "delta",
					Summary:   fmt.Sprintf("live-%d", seq),
				})
			}
		}
		env = newTestEnv(t, envConfig{onReplayHook: hook})
		_, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": nil, "title": "Stream session"})
		var sess sessionView
		if err := json.Unmarshal(raw, &sess); err != nil {
			t.Fatalf("decode sess: %v", err)
		}
		sessID = sess.ID
		// Note: creating the session already inserted seq=1. Insert 4 more to reach seq=5.
		for i := 2; i <= 5; i++ {
			seq, err := env.store.InsertEvent(context.Background(), db.EventRecord{
				SessionID:   sessID,
				TurnSeq:     i,
				Layer:       1,
				Kind:        "delta",
				SummaryText: fmt.Sprintf("db-%d", i),
				CreatedAt:   env.clock.Now().Unix(),
			})
			if err != nil {
				t.Fatalf("insert event %d: %v", i, err)
			}
			if seq != int64(i) {
				t.Fatalf("expected seq %d, got %d", i, seq)
			}
		}

		wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/stream?after_seq=2"
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("ws dial: %v", err)
		}
		if resp != nil && resp.Body != nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Fatalf("close ws upgrade body: %v", cerr)
			}
		}
		defer func() {
			if cerr := conn.CloseNow(); cerr != nil {
				t.Logf("ws close: %v", cerr)
			}
		}()

		var got []int64
		for len(got) < 5 {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				t.Fatalf("ws read %d: %v", len(got), rerr)
			}
			var fr streamEventFrame
			if jerr := json.Unmarshal(data, &fr); jerr != nil {
				t.Fatalf("decode frame: %v", jerr)
			}
			got = append(got, fr.Seq)
		}
		// Now publish seq 8 live and verify exact sequence [3,4,5,6,7,8].
		env.bus.Publish(notify.Event{Seq: 8, SessionID: sessID, Kind: "delta", Summary: "live-8"})
		_, data, rerr := conn.Read(ctx)
		if rerr != nil {
			t.Fatalf("ws read seq 8: %v", rerr)
		}
		var fr8 streamEventFrame
		if jerr := json.Unmarshal(data, &fr8); jerr != nil {
			t.Fatalf("decode frame 8: %v", jerr)
		}
		got = append(got, fr8.Seq)

		want := []int64{3, 4, 5, 6, 7, 8}
		if len(got) != len(want) {
			t.Fatalf("got seqs %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got seqs %v, want %v", got, want)
			}
		}
	})

	// Subtest 2: Slow stalled WS client evicted without blocking Publish or healthy client A.
	t.Run("slow_client_eviction_non_blocking", func(t *testing.T) {
		env := newTestEnv(t, envConfig{
			streamBufSize: 64,
			streamWriteTO: 200 * time.Millisecond,
		})
		wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/stream?after_seq=0"
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		connA, respA, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial A: %v", err)
		}
		if respA != nil && respA.Body != nil {
			if cerr := respA.Body.Close(); cerr != nil {
				t.Fatalf("close respA body: %v", cerr)
			}
		}
		connA.SetReadLimit(1 << 20)
		defer func() {
			if cerr := connA.CloseNow(); cerr != nil {
				t.Logf("close connA: %v", cerr)
			}
		}()

		connB, respB, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial B: %v", err)
		}
		if respB != nil && respB.Body != nil {
			if cerr := respB.Body.Close(); cerr != nil {
				t.Fatalf("close respB body: %v", cerr)
			}
		}
		defer func() {
			if cerr := connB.CloseNow(); cerr != nil {
				t.Logf("close connB: %v", cerr)
			}
		}()

		// Healthy reader drains A continuously and signals progress so -race scheduling
		// jitter never overflows healthy client A while stalled client B never reads.
		receivedA := make([]int64, 0, 200)
		var aRead atomic.Int64
		aProg := make(chan struct{}, 1)
		readDoneA := make(chan error, 1)
		go func() {
			for len(receivedA) < 200 {
				_, data, rerr := connA.Read(ctx)
				if rerr != nil {
					readDoneA <- rerr
					return
				}
				var fr streamEventFrame
				if jerr := json.Unmarshal(data, &fr); jerr != nil {
					readDoneA <- jerr
					return
				}
				receivedA = append(receivedA, fr.Seq)
				aRead.Store(int64(len(receivedA)))
				select {
				case aProg <- struct{}{}:
				default:
				}
			}
			readDoneA <- nil
		}()

		// Wait until both subscribers are registered in EventBus (bounded 5ms poll, zero time.Sleep).
		deadline := time.Now().Add(2 * time.Second)
		for env.bus.SubscriberCount() < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for 2 WS subscribers, got %d", env.bus.SubscriberCount())
			}
			ticker := time.NewTimer(5 * time.Millisecond)
			<-ticker.C
		}

		// Publish 200 large events (128 KiB each, single immutable allocation) so stalled
		// client B hits loopback TCP backpressure and EventBus eviction without blocking Publish.
		bigPayload := strings.Repeat("x", 128*1024)
		for i := int64(1); i <= 200; i++ {
			for i-aRead.Load() > 48 {
				select {
				case <-aProg:
				case <-ctx.Done():
					t.Fatalf("context canceled waiting for healthy reader A at %d", i)
				}
			}
			env.bus.Publish(notify.Event{
				Seq:     i,
				Kind:    "delta",
				Summary: "ev",
				Payload: bigPayload,
			})
		}

		// Wait for A to receive all 200 frames without loss or duplicates.
		if err := <-readDoneA; err != nil {
			t.Fatalf("client A failed: %v (received %d)", err, len(receivedA))
		}
		for i := range 200 {
			if receivedA[i] != int64(i+1) {
				t.Fatalf("client A seq[%d] = %d, want %d", i, receivedA[i], i+1)
			}
		}
		// Wait until stalled client B is evicted and removed from EventBus.
		evictDeadline := time.Now().Add(5 * time.Second)
		for env.bus.EvictedCount() == 0 && env.bus.SubscriberCount() >= 2 {
			if time.Now().After(evictDeadline) {
				t.Fatalf("expected stalled client B to be evicted (evicted=%d, subs=%d)", env.bus.EvictedCount(), env.bus.SubscriberCount())
			}
			tck := time.NewTimer(5 * time.Millisecond)
			<-tck.C
		}
		if cerr := connA.Close(websocket.StatusNormalClosure, "done"); cerr != nil {
			t.Logf("graceful close connA: %v", cerr)
		}
	})
}

func TestHTTPBlobServingCSPAndSVGXSSMitigation(t *testing.T) {
	env := newTestEnv(t, envConfig{})

	upload := func(mimeType string, data []byte) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/blobs", bytes.NewReader(data))
		if err != nil {
			t.Fatalf("new upload req: %v", err)
		}
		req.Header.Set("Content-Type", mimeType)
		resp, err := env.ts.Client().Do(req)
		if err != nil {
			t.Fatalf("upload %s: %v", mimeType, err)
		}
		b, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close upload: %v %v", rerr, cerr)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s status=%d body=%s", mimeType, resp.StatusCode, string(b))
		}
		var rec struct {
			SHA256      string `json:"sha256"`
			Compression string `json:"compression"`
		}
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatalf("decode blob rec: %v", err)
		}
		if !blobs.IsBareSHA256Hex(rec.SHA256) {
			t.Fatalf("expected bare 64-hex sha256, got %q", rec.SHA256)
		}
		if mimeType == "text/plain" && len(data) > blobs.ZstdThresholdBytes && rec.Compression != blobs.CompressionZstd {
			t.Fatalf("expected zstd compression for >16KiB text/plain, got %q", rec.Compression)
		}
		return rec.SHA256
	}

	// 1. >16 KiB text/plain zstd round-trip.
	bigText := []byte(strings.Repeat("hello-zstd-blob-line\n", 1500))
	textSHA := upload("text/plain", bigText)

	// 2. image/png inline allowed with CSP + nosniff.
	var pngBuf bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	img.SetNRGBA(0, 0, color.NRGBA{R: 184, G: 214, B: 141, A: 255})
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngSHA := upload("image/png", pngBuf.Bytes())

	// 3. Malicious image/svg+xml -> forced Content-Disposition: attachment.
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>evil()</script></svg>`)
	svgSHA := upload("image/svg+xml", svgPayload)

	getBlob := func(sha string) (*http.Response, []byte) {
		t.Helper()
		resp, err := env.ts.Client().Get(env.ts.URL + "/api/v1/blobs/" + sha)
		if err != nil {
			t.Fatalf("get blob %s: %v", sha, err)
		}
		b, rerr := io.ReadAll(resp.Body)
		cerr := resp.Body.Close()
		if rerr != nil || cerr != nil {
			t.Fatalf("read/close blob %s: %v %v", sha, rerr, cerr)
		}
		return resp, b
	}

	respText, gotText := getBlob(textSHA)
	if respText.StatusCode != http.StatusOK || !bytes.Equal(gotText, bigText) {
		t.Fatalf("zstd blob mismatch: status=%d len=%d want=%d", respText.StatusCode, len(gotText), len(bigText))
	}
	if respText.Header.Get("X-Content-Type-Options") != "nosniff" || respText.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("missing security headers on text blob: %+v", respText.Header)
	}

	respPNG, gotPNG := getBlob(pngSHA)
	if respPNG.StatusCode != http.StatusOK || !bytes.Equal(gotPNG, pngBuf.Bytes()) {
		t.Fatalf("png blob mismatch: status=%d", respPNG.StatusCode)
	}
	if respPNG.Header.Get("Content-Disposition") != "" {
		t.Fatalf("expected inline disposition for png, got %q", respPNG.Header.Get("Content-Disposition"))
	}

	respSVG, gotSVG := getBlob(svgSHA)
	if respSVG.StatusCode != http.StatusOK || !bytes.Equal(gotSVG, svgPayload) {
		t.Fatalf("svg blob mismatch: status=%d", respSVG.StatusCode)
	}
	wantDisp := fmt.Sprintf(`attachment; filename="%s.svg"`, svgSHA)
	if respSVG.Header.Get("Content-Disposition") != wantDisp {
		t.Fatalf("svg Content-Disposition = %q, want %q", respSVG.Header.Get("Content-Disposition"), wantDisp)
	}
	if respSVG.Header.Get("X-Content-Type-Options") != "nosniff" || respSVG.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("missing security headers on svg blob: %+v", respSVG.Header)
	}

	// Reject malformed identifiers with 400.
	for _, bad := range []string{"..%2Fcore.db", "sha256:" + textSHA, strings.ToUpper(textSHA), "not-a-hash"} {
		resp, b := getBlob(bad)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad blob id %q status=%d want 400 body=%s", bad, resp.StatusCode, string(b))
		}
		assertAPIErrorEnvelope(t, b, "invalid_sha256")
	}
}

type exhaustedQuotaGuard struct {
	exhausted bool
}

func (g *exhaustedQuotaGuard) CheckBeforeTurn(_ context.Context, _, _ string) (quota.Status, error) {
	if g.exhausted {
		return quota.Status{Allowed: false, Bucket: "test", RemainingRatio: 0.02, QuotaWarning: true, Reason: "exhausted"}, quota.ErrQuotaExhausted
	}
	return quota.Status{Allowed: true, Bucket: "test", RemainingRatio: 0.80}, nil
}
func (g *exhaustedQuotaGuard) RecordUsage(string, int64, float64) {}
func (g *exhaustedQuotaGuard) Record429(string)                   {}
func (g *exhaustedQuotaGuard) Snapshot() []quota.Status           { return nil }

func TestHTTPInputHardeningAndCompleteEndpointMatrix(t *testing.T) {
	qg := &exhaustedQuotaGuard{}
	env := newTestEnv(t, envConfig{
		withWebhookSec: true,
		quotaGuard:     qg,
		disallowModels: []string{"banned-*"},
	})

	// 1. Input hardening: >1 MiB JSON -> 413; >16 MiB blob -> 413; unknown field -> 400; non-JSON CT -> 415.
	hugeJSON := `{"title":"` + strings.Repeat("a", 1024*1024+16) + `"}`
	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/sessions", strings.NewReader(hugeJSON))
	if err != nil {
		t.Fatalf("build huge json req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do huge json: %v", err)
	}
	b, rerr := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		t.Fatalf("read/close huge json: %v %v", rerr, cerr)
	}
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge json status=%d want 413 body=%s", resp.StatusCode, string(b))
	}
	assertAPIErrorEnvelope(t, b, "request_too_large")

	hugeBlob := bytes.NewReader(make([]byte, (16<<20)+16))
	breq, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/blobs", hugeBlob)
	if err != nil {
		t.Fatalf("build huge blob req: %v", err)
	}
	breq.Header.Set("Content-Type", "application/octet-stream")
	bresp, err := env.ts.Client().Do(breq)
	if err != nil {
		t.Fatalf("do huge blob: %v", err)
	}
	bb, brerr := io.ReadAll(bresp.Body)
	bcerr := bresp.Body.Close()
	if brerr != nil || bcerr != nil {
		t.Fatalf("read/close huge blob: %v %v", brerr, bcerr)
	}
	if bresp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge blob status=%d want 413 body=%s", bresp.StatusCode, string(bb))
	}
	assertAPIErrorEnvelope(t, bb, "request_too_large")

	st, raw := env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"unknown_field": true})
	if st != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d want 400", st)
	}
	assertAPIErrorEnvelope(t, raw, "bad_request")

	txtReq, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/sessions", strings.NewReader("plain text"))
	if err != nil {
		t.Fatalf("build text req: %v", err)
	}
	txtReq.Header.Set("Content-Type", "text/plain")
	txtResp, err := env.ts.Client().Do(txtReq)
	if err != nil {
		t.Fatalf("do text req: %v", err)
	}
	tb, terr := io.ReadAll(txtResp.Body)
	tcerr := txtResp.Body.Close()
	if terr != nil || tcerr != nil {
		t.Fatalf("read/close text req: %v %v", terr, tcerr)
	}
	if txtResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON Content-Type status=%d want 415 body=%s", txtResp.StatusCode, string(tb))
	}
	assertAPIErrorEnvelope(t, tb, "unsupported_media_type")

	// 2. Create session + messages (send, steer auto-downgrade -> queue, 429 on exhausted quota).
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions", map[string]any{"primary_project_id": "pf", "title": "Matrix session"})
	if st != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", st, string(raw))
	}
	var sess sessionView
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("decode sess: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "hello", "delivery": "send"})
	if st != http.StatusAccepted {
		t.Fatalf("send msg status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "steer now", "delivery": "steer"})
	if st != http.StatusAccepted || !strings.Contains(string(raw), `"downgraded_from":"steer"`) {
		t.Fatalf("steer fallback status=%d body=%s", st, string(raw))
	}
	qg.exhausted = true
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/messages", map[string]any{"content": "blocked", "delivery": "send"})
	if st != http.StatusTooManyRequests {
		t.Fatalf("quota exhausted status=%d want 429 body=%s", st, string(raw))
	}
	assertAPIErrorEnvelope(t, raw, "quota_exhausted")
	qg.exhausted = false

	// 3. PATCH /model (kv_preserved, dry_run, prefix_rebuilt, disallowed 422).
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID+"/model", map[string]any{"model_id": sess.ModelID})
	if st != http.StatusOK || !strings.Contains(string(raw), `"kv_preserved":true`) {
		t.Fatalf("same model status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID+"/model", map[string]any{"model_id": "model-fast", "dry_run": true})
	if st != http.StatusOK || !strings.Contains(string(raw), `"dry_run":true`) || !strings.Contains(string(raw), `"prefix_rebuilt":true`) {
		t.Fatalf("dry_run switch status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID+"/model", map[string]any{"model_id": "banned-xyz"})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("disallowed model status=%d want 422 body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPatch, "/api/v1/sessions/"+sess.ID+"/model", map[string]any{"model_id": "model-fast", "engine_id": "eng-b"})
	if st != http.StatusOK || !strings.Contains(string(raw), `"prefix_rebuilt":true`) {
		t.Fatalf("model switch status=%d body=%s", st, string(raw))
	}

	// 4. POST /unlock (400 blank, 200 resets strikes).
	if _, err := env.store.Writer().Exec(`UPDATE sessions SET consecutive_gate_failures = 3, attention_state = 'blocked' WHERE id = ?;`, sess.ID); err != nil {
		t.Fatalf("set 3 strikes: %v", err)
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/unlock", map[string]any{"guidance": "   "})
	if st != http.StatusBadRequest {
		t.Fatalf("blank unlock status=%d want 400", st)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/unlock", map[string]any{"guidance": "Check edge case"})
	if st != http.StatusOK || !strings.Contains(string(raw), `"consecutive_gate_failures":0`) {
		t.Fatalf("unlock status=%d body=%s", st, string(raw))
	}

	// 5. Rewind, Handoff, Evidence.
	if err := env.store.UpsertCheckpoint(context.Background(), db.CheckpointRecord{
		SessionID:          sess.ID,
		TurnSeq:            1,
		UserPromptRaw:      "turn 1 prompt",
		VerificationStatus: "passed",
		CreatedAt:          env.clock.Now().Unix(),
	}); err != nil {
		t.Fatalf("upsert checkpoint: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/rewind", map[string]any{"turn_seq": 1, "mode": "preview"})
	if st != http.StatusOK || !strings.Contains(string(raw), `"user_prompt_raw":"turn 1 prompt"`) {
		t.Fatalf("rewind preview status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/handoff", map[string]any{})
	if st != http.StatusOK || !strings.Contains(string(raw), `"successor_session_id"`) {
		t.Fatalf("handoff status=%d body=%s", st, string(raw))
	}
	visEv := visual.NewEvaluator(env.blobStore, env.store, env.clock)
	vres, err := visEv.RunChecks(context.Background(), "aaa", "bbb", "ok", []visual.CheckInput{
		{Spec: config.VisualCheckSpec{Name: "c1", CaptureKind: "playwright", TriggerGlobs: []string{"ui/**"}}, ChangedFiles: []string{"backend.go"}},
	})
	if err != nil {
		t.Fatalf("visual run: %v", err)
	}
	if err := visEv.PersistCheckpointEvidence(context.Background(), sess.ID, 1, vres); err != nil {
		t.Fatalf("persist evidence: %v", err)
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/"+sess.ID+"/evidence", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"schema_version":2`) {
		t.Fatalf("GET evidence status=%d body=%s", st, string(raw))
	}

	// 6. Stop scoped & stop-all (403 without/forged/replayed token; 202 arm -> 200 confirm).
	st, raw = env.doJSON(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/stop", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("stop session status=%d body=%s", st, string(raw))
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"confirm_token": "forged"})
	if st != http.StatusForbidden {
		t.Fatalf("forged stop-all status=%d want 403", st)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"arm": true})
	if st != http.StatusAccepted {
		t.Fatalf("arm stop-all status=%d want 202 body=%s", st, string(raw))
	}
	var armResp struct {
		ConfirmToken string `json:"confirm_token"`
	}
	if err := json.Unmarshal(raw, &armResp); err != nil || armResp.ConfirmToken == "" {
		t.Fatalf("decode arm resp: %v body=%s", err, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"confirm_token": armResp.ConfirmToken})
	if st != http.StatusOK {
		t.Fatalf("confirm stop-all status=%d body=%s", st, string(raw))
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/workers/stop-all", map[string]any{"confirm_token": armResp.ConfirmToken})
	if st != http.StatusForbidden {
		t.Fatalf("replayed stop-all token status=%d want 403", st)
	}

	// 7. Flows CRUD + cycle 422 + steer/skip/ack + DELETE clears session refs.
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"title": "Cycle",
		"nodes": []map[string]any{
			{"id": "a", "kind": "exec", "depends_on": []string{"b"}},
			{"id": "b", "kind": "exec", "depends_on": []string{"a"}},
		},
	})
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("cycle flow status=%d want 422 body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/flows", map[string]any{
		"title": "Valid DAG",
		"nodes": []map[string]any{
			{"id": "n1", "kind": "exec", "title": "step 1", "prompt_spec": "echo ok"},
			{"id": "n2", "kind": "exec", "title": "step 2", "prompt_spec": "echo ok2", "depends_on": []string{"n1"}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create flow status=%d body=%s", st, string(raw))
	}
	var fv flow.RunView
	if err := json.Unmarshal(raw, &fv); err != nil {
		t.Fatalf("decode flow: %v", err)
	}
	st, _ = env.doJSON(http.MethodGet, "/api/v1/flows", nil)
	if st != http.StatusOK {
		t.Fatalf("list flows status=%d", st)
	}
	st, _ = env.doJSON(http.MethodGet, "/api/v1/flows/"+fv.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("get flow status=%d", st)
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/flows/"+fv.ID+"/nodes/n1/steer", map[string]any{"action": "skip"})
	if st != http.StatusOK {
		t.Fatalf("skip node status=%d", st)
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/flows/"+fv.ID+"/nodes/n1/ack", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("ack node status=%d", st)
	}
	if _, err := env.store.Writer().Exec(`UPDATE sessions SET active_flow_run_id = ?, flow_node_id = 'n1' WHERE id = ?;`, fv.ID, sess.ID); err != nil {
		t.Fatalf("bind flow ref to session: %v", err)
	}
	st, _ = env.doJSON(http.MethodDelete, "/api/v1/flows/"+fv.ID, nil)
	if st != http.StatusOK {
		t.Fatalf("delete flow status=%d", st)
	}
	var runRef, nodeRef sql.NullString
	if err := env.store.Reader().QueryRow(`SELECT active_flow_run_id, flow_node_id FROM sessions WHERE id = ?;`, sess.ID).Scan(&runRef, &nodeRef); err != nil {
		t.Fatalf("query session flow refs: %v", err)
	}
	if runRef.Valid || nodeRef.Valid {
		t.Fatalf("expected session flow refs cleared to NULL, got %v / %v", runRef, nodeRef)
	}

	// 8. Incidents ingest (4h 14400s cooldown + severity==0 auto-resolve).
	st, raw = env.doJSON(http.MethodPost, "/api/v1/incidents/ingest", map[string]any{
		"job_id": "disk-check", "fingerprint": "fp-1", "severity": 2, "summary": "disk full",
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"alerted":true`) {
		t.Fatalf("incident 1 status=%d body=%s", st, string(raw))
	}
	env.clock.Advance(14399 * time.Second)
	st, raw = env.doJSON(http.MethodPost, "/api/v1/incidents/ingest", map[string]any{
		"job_id": "disk-check", "fingerprint": "fp-1", "severity": 2, "summary": "disk full",
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"deduplicated":true`) {
		t.Fatalf("incident dedup at 14399s status=%d body=%s", st, string(raw))
	}
	env.clock.Advance(1 * time.Second)
	st, raw = env.doJSON(http.MethodPost, "/api/v1/incidents/ingest", map[string]any{
		"job_id": "disk-check", "fingerprint": "fp-1", "severity": 2, "summary": "disk full",
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"alerted":true`) {
		t.Fatalf("incident alert at 14400s status=%d body=%s", st, string(raw))
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/incidents/ingest", map[string]any{
		"job_id": "disk-check", "fingerprint": "ok", "severity": 0, "summary": "recovered",
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"status":"resolved"`) {
		t.Fatalf("incident resolve status=%d body=%s", st, string(raw))
	}
	var unresolved int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = 'job:disk-check' AND resolved_at IS NULL;`).Scan(&unresolved); err != nil {
		t.Fatalf("count unresolved outbox: %v", err)
	}
	if unresolved != 0 {
		t.Fatalf("expected 0 unresolved outbox rows for job:disk-check, got %d", unresolved)
	}

	// 9. Forgejo webhook HMAC validation + dedup + repro flow trigger.
	whBody := []byte(`{"repository":{"full_name":"org/repo"},"workflow_run":{"name":"ci","conclusion":"failure","head_sha":"abc123"}}`)
	badReq, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/webhooks/forgejo", bytes.NewReader(whBody))
	if err != nil {
		t.Fatalf("build bad webhook: %v", err)
	}
	badReq.Header.Set("X-Forgejo-Signature", "deadbeef")
	badResp, err := env.ts.Client().Do(badReq)
	if err != nil {
		t.Fatalf("do bad webhook: %v", err)
	}
	if cerr := badResp.Body.Close(); cerr != nil {
		t.Fatalf("close bad webhook: %v", cerr)
	}
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad webhook hmac status=%d want 401", badResp.StatusCode)
	}

	mac := hmac.New(sha256.New, []byte("top-secret-hmac-key"))
	mac.Write(whBody)
	goodSig := hex.EncodeToString(mac.Sum(nil))
	postWH := func() (int, []byte) {
		r, rerr := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/webhooks/forgejo", bytes.NewReader(whBody))
		if rerr != nil {
			t.Fatalf("build good webhook: %v", rerr)
		}
		r.Header.Set("X-Forgejo-Signature", goodSig)
		rp, derr := env.ts.Client().Do(r)
		if derr != nil {
			t.Fatalf("do good webhook: %v", derr)
		}
		data, rdErr := io.ReadAll(rp.Body)
		clErr := rp.Body.Close()
		if rdErr != nil || clErr != nil {
			t.Fatalf("read/close webhook: %v %v", rdErr, clErr)
		}
		return rp.StatusCode, data
	}
	st, raw = postWH()
	if st != http.StatusAccepted || !strings.Contains(string(raw), `"flow_run_id"`) {
		t.Fatalf("valid webhook status=%d body=%s", st, string(raw))
	}
	st, raw = postWH()
	if st != http.StatusOK || !strings.Contains(string(raw), `"status":"deduplicated"`) {
		t.Fatalf("dedup webhook status=%d body=%s", st, string(raw))
	}

	// 10. Facts undo (200 revert, 409 conflict, 400 >=7d).
	factSHA, err := knowledge.AppendFact(context.Background(), env.repoPF, "Fact one verified", knowledge.LinterOptions{Clock: env.clock})
	if err != nil {
		t.Fatalf("append fact: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/facts/"+factSHA+"/undo", map[string]any{"project_id": "pf"})
	if st != http.StatusOK {
		t.Fatalf("undo fact status=%d body=%s", st, string(raw))
	}
	// Too old (>= 7d) -> 400.
	oldSHA, err := knowledge.AppendFact(context.Background(), env.repoPF, "Old fact", knowledge.LinterOptions{Clock: config.NewFakeClock(env.clock.Now().Add(-8 * 24 * time.Hour))})
	if err != nil {
		t.Fatalf("append old fact: %v", err)
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/facts/"+oldSHA+"/undo", map[string]any{"project_id": "pf"})
	if st != http.StatusBadRequest {
		t.Fatalf("old fact undo status=%d want 400", st)
	}
	// Conflict -> 409.
	confSHA, err := knowledge.AppendFact(context.Background(), env.repoPF, "Conflict base line", knowledge.LinterOptions{Clock: env.clock})
	if err != nil {
		t.Fatalf("append conflict fact: %v", err)
	}
	factsPath := filepath.Join(env.repoPF, knowledge.FactsFileRelPath)
	if err := os.WriteFile(factsPath, []byte("# Rewritten facts\n\n- Different line\n"), 0o644); err != nil {
		t.Fatalf("overwrite facts: %v", err)
	}
	for _, args := range [][]string{{"add", knowledge.FactsFileRelPath}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "conflict"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = env.repoPF
		if out, cerr := cmd.CombinedOutput(); cerr != nil {
			t.Fatalf("git %v: %v %s", args, cerr, string(out))
		}
	}
	st, _ = env.doJSON(http.MethodPost, "/api/v1/facts/"+confSHA+"/undo", map[string]any{"project_id": "pf"})
	if st != http.StatusConflict {
		t.Fatalf("conflict fact undo status=%d want 409", st)
	}

	// 11. Trial skill mount (201 0444).
	skillSrc := filepath.Join(env.tmp, "trial-src")
	if err := os.MkdirAll(skillSrc, 0o755); err != nil {
		t.Fatalf("mkdir trial-src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("# Trial skill\nProse only.\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	st, raw = env.doJSON(http.MethodPost, "/api/v1/skills/trial", map[string]any{
		"session_id": sess.ID,
		"skill_name": "demo-trial",
		"src_dir":    skillSrc,
	})
	if st != http.StatusCreated {
		t.Fatalf("trial mount status=%d body=%s", st, string(raw))
	}
	var trialResp struct {
		MountedPath string `json:"mounted_path"`
	}
	if err := json.Unmarshal(raw, &trialResp); err != nil {
		t.Fatalf("decode trial resp: %v", err)
	}
	info, err := os.Stat(trialResp.MountedPath)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("expected 0444 trial mount, got %v err=%v", info.Mode().Perm(), err)
	}

	// 12. GET /api/v1/ops.
	st, raw = env.doJSON(http.MethodGet, "/api/v1/ops", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /ops status=%d body=%s", st, string(raw))
	}
	var ops map[string]any
	if err := json.Unmarshal(raw, &ops); err != nil {
		t.Fatalf("decode ops: %v", err)
	}
	for _, k := range []string{"incidents", "reversible_facts", "engine_inspector", "knowledge_flags"} {
		if _, ok := ops[k]; !ok {
			t.Fatalf("missing key %q in /api/v1/ops", k)
		}
	}

	// 13. Compat :9119 GET /api/status exact schema check.
	cresp, err := env.compatTS.Client().Get(env.compatTS.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET compat /api/status: %v", err)
	}
	cb, crerr := io.ReadAll(cresp.Body)
	ccerr := cresp.Body.Close()
	if crerr != nil || ccerr != nil {
		t.Fatalf("read/close compat status: %v %v", crerr, ccerr)
	}
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("compat status=%d body=%s", cresp.StatusCode, string(cb))
	}
	var compatMap map[string]any
	if err := json.Unmarshal(cb, &compatMap); err != nil {
		t.Fatalf("decode compat status: %v", err)
	}
	for _, key := range []string{"overall", "gateway_state", "gateway_busy", "active_agents", "active_sessions", "gateway_platforms", "memory", "can_update_hermes"} {
		if _, ok := compatMap[key]; !ok {
			t.Fatalf("compat /api/status missing key %q in %s", key, string(cb))
		}
	}
	memMap, ok := compatMap["memory"].(map[string]any)
	if !ok {
		t.Fatalf("compat memory field is not object: %v", compatMap["memory"])
	}
	if _, ok := memMap["gateway_rss_mb"]; !ok {
		t.Fatalf("compat memory missing gateway_rss_mb")
	}
	if _, ok := memMap["pressure"]; !ok {
		t.Fatalf("compat memory missing pressure")
	}
	// Ensure symlink check helper is exercised via syscall import usage if needed.
	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("self pid check: %v", err)
	}
}

func TestServeFixtureSeeding(t *testing.T) {
	env := newTestEnv(t, envConfig{})
	if err := SeedFixture(context.Background(), env.server); err != nil {
		t.Fatalf("SeedFixture: %v", err)
	}
	st, raw := env.doJSON(http.MethodGet, "/api/v1/bootstrap", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /bootstrap status=%d body=%s", st, string(raw))
	}
	if !strings.Contains(string(raw), "fix-general-01") || !strings.Contains(string(raw), "fix-flow-01") {
		t.Fatalf("bootstrap missing fixture items: %s", string(raw))
	}
	st, raw = env.doJSON(http.MethodGet, "/api/v1/sessions/fix-visual-01/evidence", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"schema_version":2`) {
		t.Fatalf("fixture evidence missing: st=%d body=%s", st, string(raw))
	}
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
