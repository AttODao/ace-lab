// Command ace-lab is the single production binary implementing init, daemon, ctl (ace-ctl),
// migrate (ace-migrate), check-config, and serve --fixture.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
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
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/oklog/ulid/v2"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 1
	}
	base := filepath.Base(args[0])
	rest := args[1:]

	var cmd string
	switch base {
	case "ace-ctl":
		cmd = "ctl"
	case "ace-migrate":
		cmd = "migrate"
	default:
		if len(rest) == 0 {
			printUsage(stderr)
			return 1
		}
		cmd = rest[0]
		rest = rest[1:]
	}

	var err error
	switch cmd {
	case "init":
		err = cmdInit(rest, stdout)
	case "daemon":
		err = cmdDaemon(rest, stdout, stderr)
	case "ctl":
		err = cmdCtl(rest, stdin, stdout, stderr)
	case "migrate":
		err = cmdMigrate(rest, stdout, stderr)
	case "check-config":
		err = cmdCheckConfig(rest, stdout)
	case "serve":
		err = cmdServe(rest, stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		if _, werr := fmt.Fprintf(stderr, "ace-lab: unknown command %q\n", cmd); werr != nil {
			return 1
		}
		printUsage(stderr)
		return 1
	}
	if err != nil {
		if _, werr := fmt.Fprintf(stderr, "ace-lab: %v\n", err); werr != nil {
			return 1
		}
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	if _, err := fmt.Fprintln(w, `Usage: ace-lab <command> [flags]

Commands:
  init            Initialize configuration templates, core.db, blobs, and knowledge dirs
  daemon          Run the ace-lab daemon (HTTP/WS, ipc.sock, optional compat listener)
  ctl             Control CLI and ACP hooks (symlink: ace-ctl)
  migrate         Legacy archive migration commands (symlink: ace-migrate)
  check-config    Validate TOML configs, inheritance, globs, and knowledge budgets
  serve --fixture Boot an isolated fixture server dynamically seeded from config.toml`); err != nil {
		return
	}
}

func defaultConfigDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".config", "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-config")
}

func defaultDataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".local", "share", "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-data")
}

func defaultRuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-run")
}

func cmdInit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	dataDir := fs.String("data-dir", defaultDataDir(), "data directory")
	force := fs.Bool("force", false, "overwrite existing template files")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Join(*configDir, "models"), 0o700); err != nil {
		return fmt.Errorf("init: mkdir config dir: %w", err)
	}
	keys := make([]string, 0, len(defaultTemplates))
	for k := range defaultTemplates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, rel := range keys {
		dst := filepath.Join(*configDir, filepath.FromSlash(rel))
		if !*force {
			if _, err := os.Stat(dst); err == nil {
				continue
			}
		}
		if err := os.WriteFile(dst, []byte(defaultTemplates[rel]), 0o600); err != nil {
			return fmt.Errorf("init: write %s: %w", dst, err)
		}
	}

	for _, sub := range []string{"db", "blobs", "knowledge", "scratch"} {
		if err := os.MkdirAll(filepath.Join(*dataDir, sub), 0o700); err != nil {
			return fmt.Errorf("init: mkdir %s: %w", sub, err)
		}
	}
	blobStore, err := blobs.NewStore(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(*dataDir, "db", "core.db"), blobStore)
	if err != nil {
		return err
	}
	if cerr := store.Close(); cerr != nil {
		return cerr
	}
	if _, err := fmt.Fprintf(stdout, "Initialized ace-lab config at %s and data at %s\n", *configDir, *dataDir); err != nil {
		return err
	}
	return nil
}

func cmdCheckConfig(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	var baseModelsDirs stringSliceFlag
	var projectTOMLs stringSliceFlag
	fs.Var(&baseModelsDirs, "base-models-dir", "additional base models directory (repeatable)")
	fs.Var(&projectTOMLs, "project-toml", "path to .ace/project.toml to validate (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	bundle, err := config.LoadConfigBundle(*configDir, baseModelsDirs...)
	if err != nil {
		return err
	}
	for _, pt := range projectTOMLs {
		if _, perr := config.LoadProjectRepoConfig(pt); perr != nil {
			return perr
		}
	}

	ownerPath := filepath.Join(*configDir, "OWNER_PROFILE.md")
	if _, serr := os.Stat(ownerPath); serr == nil {
		report, lerr := knowledge.LintKnowledgeDir(*configDir, knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil))
		if lerr != nil {
			return lerr
		}
		if err := report.Err(); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "OK: %d engine(s), %d profile(s), %d project(s), %d project.toml(s)\n",
		len(bundle.Engines.Engines), len(bundle.Profiles), len(bundle.Daemon.Projects), len(projectTOMLs)); err != nil {
		return err
	}
	return nil
}

func cmdDaemon(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	var baseModelsDirs stringSliceFlag
	fs.Var(&baseModelsDirs, "base-models-dir", "additional base models directory (repeatable)")
	listenOverride := fs.String("listen", "", "override listen_addr")
	compatOverride := fs.String("compat-listen", "", "override compat_status_listen")
	if err := fs.Parse(args); err != nil {
		return err
	}

	bundle, err := config.LoadConfigBundle(*configDir, baseModelsDirs...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*listenOverride) != "" {
		bundle.Daemon.ListenAddr = strings.TrimSpace(*listenOverride)
	}
	if strings.TrimSpace(*compatOverride) != "" {
		bundle.Daemon.CompatStatusListen = strings.TrimSpace(*compatOverride)
	}

	// Lint knowledge_dir when present on startup.
	if bundle.Daemon.KnowledgeDir != "" {
		if info, serr := os.Stat(bundle.Daemon.KnowledgeDir); serr == nil && info.IsDir() {
			report, lerr := knowledge.LintKnowledgeDir(bundle.Daemon.KnowledgeDir, knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil))
			if lerr != nil {
				return lerr
			}
			for _, w := range report.Warnings {
				if _, werr := fmt.Fprintf(stderr, "knowledge warning: %s [%s]: %s\n", w.Path, w.Rule, w.Message); werr != nil {
					return werr
				}
			}
			if rerr := report.Err(); rerr != nil {
				return rerr
			}
		}
	}

	// Acquire single-leader exclusive flock on <runtime_dir>/leader.lock.
	leader, err := acp.AcquireLeaderLock(bundle.Daemon.RuntimeDir)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := leader.Release(); rerr != nil {
			if _, werr := fmt.Fprintf(stderr, "release leader.lock: %v\n", rerr); werr != nil {
				return
			}
		}
	}()

	blobStore, err := blobs.NewStore(filepath.Join(bundle.Daemon.DataDir, "blobs"))
	if err != nil {
		return err
	}
	var dbOpts []db.Option
	if bundle.Daemon.ArchiveDBPath != "" {
		dbOpts = append(dbOpts, db.WithArchiveDBPath(bundle.Daemon.ArchiveDBPath))
	}
	ctx := context.Background()
	coreDBPath := filepath.Join(bundle.Daemon.DataDir, "db", "core.db")
	store, err := db.Open(ctx, coreDBPath, blobStore, dbOpts...)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			if _, werr := fmt.Fprintf(stderr, "close db: %v\n", cerr); werr != nil {
				return
			}
		}
	}()

	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(*configDir))
	qg := quota.NewGuardFromConfig(bundle.Daemon.Quota, bundle.Engines, config.RealClock{})
	sinks, err := buildNotificationSinks(bundle.Daemon.Notifications)
	if err != nil {
		return err
	}
	outbox, err := notify.NewOutboxWorker(store, sinks)
	if err != nil {
		return err
	}

	localExec := gate.NewLocalExecutor(bundle.Daemon.Execution,
		gate.WithLocalStore(store),
		gate.WithLocalEventBus(bus),
	)
	execRouter := &backendRouter{
		local:   localExec,
		offload: gate.NewHttpOffloadBroker(bundle.Daemon.Execution),
	}
	mcpSrv := mcp.NewServer(store, blobStore, broker,
		mcp.WithExecSubmitter(&mcpExecAdapter{backend: execRouter}),
		mcp.WithEventPublisher(&mcpEventAdapter{bus: bus}),
		mcp.WithKnowledgeOptions(knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil)),
	)

	var mws []acp.Middleware
	for _, spec := range bundle.Daemon.Middleware {
		mw, merr := acp.NewMiddlewareFromSpec(spec)
		if merr != nil {
			return merr
		}
		mws = append(mws, mw)
	}
	acpMgr := acp.NewWorkerManager(
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithQuotaGuard(qg),
		acp.WithMiddlewareChain(acp.NewMiddlewareChain(mws...)),
		acp.WithManagerLimits(
			bundle.Daemon.MaxWarmWorkers,
			time.Duration(bundle.Daemon.IdleTTLSec)*time.Second,
			time.Duration(bundle.Daemon.Execution.ActivityTimeoutS)*time.Second,
			0, 0,
		),
	)

	cpMgr := ship.NewCheckpointManager(store, bundle.Daemon.RuntimeDir,
		ship.WithRetention(bundle.Daemon.Ship.CheckpointMaxTurns, bundle.Daemon.Ship.CheckpointRetentionDays),
	)
	flowEngine, err := flow.NewFlowEngine(store,
		flow.WithWorktreesRoot(filepath.Join(bundle.Daemon.DataDir, "worktrees")),
		flow.WithBackend(execRouter),
		flow.WithEventBus(bus),
		flow.WithOutbox(outbox),
		flow.WithCheckpoints(cpMgr),
	)
	if err != nil {
		return err
	}

	// Recover interrupted sessions and flow runs left by prior crash.
	if _, uerr := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', updated_at = ? WHERE attention_state = 'running';`,
		time.Now().Unix(),
	); uerr != nil {
		return fmt.Errorf("daemon: recover running sessions: %w", uerr)
	}
	if _, _, rerr := flowEngine.RecoverInterruptedRuns(ctx); rerr != nil {
		return fmt.Errorf("daemon: recover interrupted flow runs: %w", rerr)
	}

	srv, err := server.New(server.Options{
		Bundle:      bundle,
		ConfigDir:   *configDir,
		Store:       store,
		Blobs:       blobStore,
		Policy:      broker,
		Bus:         bus,
		Outbox:      outbox,
		Quota:       qg,
		MCP:         mcpSrv,
		ACP:         acpMgr,
		Backend:     execRouter,
		Checkpoints: cpMgr,
		Flow:        flowEngine,
		OnError: func(e error) {
			if _, werr := fmt.Fprintf(stderr, "server error: %v\n", e); werr != nil {
				return
			}
		},
	})
	if err != nil {
		return err
	}
	if err := srv.SyncProjects(ctx); err != nil {
		return err
	}

	sockPath := filepath.Join(bundle.Daemon.RuntimeDir, "ipc.sock")
	ipcLn, err := mcp.ListenUnixIPC(sockPath)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := os.Remove(sockPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			if _, werr := fmt.Fprintf(stderr, "remove ipc.sock: %v\n", rerr); werr != nil {
				return
			}
		}
	}()

	httpLn, err := net.Listen("tcp", bundle.Daemon.ListenAddr)
	if err != nil {
		if cerr := ipcLn.Close(); cerr != nil {
			return errors.Join(err, cerr)
		}
		return err
	}

	var compatLn net.Listener
	var compatSrv *http.Server
	if strings.TrimSpace(bundle.Daemon.CompatStatusListen) != "" {
		compatLn, err = net.Listen("tcp", bundle.Daemon.CompatStatusListen)
		if err != nil {
			c1 := httpLn.Close()
			c2 := ipcLn.Close()
			return errors.Join(err, c1, c2)
		}
		compatSrv = &http.Server{Handler: srv.CompatStatusHandler(), ReadHeaderTimeout: 10 * time.Second}
	}

	ipcSrv := &http.Server{Handler: srv.IPCHandler(), ReadHeaderTimeout: 10 * time.Second}
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	var bgWG sync.WaitGroup
	bgWG.Add(3)
	go func() {
		defer bgWG.Done()
		if oerr := outbox.Run(bgCtx); oerr != nil && !errors.Is(oerr, context.Canceled) {
			if _, werr := fmt.Fprintf(stderr, "outbox worker: %v\n", oerr); werr != nil {
				return
			}
		}
	}()
	go func() {
		defer bgWG.Done()
		acpMgr.StartIdleReaper(bgCtx, 30*time.Second)
	}()
	go func() {
		defer bgWG.Done()
		sweepTicker := time.NewTicker(1 * time.Hour)
		defer sweepTicker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-sweepTicker.C:
				if _, serr := flowEngine.SweepExpiredNodes(bgCtx); serr != nil && !errors.Is(serr, context.Canceled) {
					if _, werr := fmt.Fprintf(stderr, "flow sweep: %v\n", serr); werr != nil {
						return
					}
				}
			}
		}
	}()

	errCh := make(chan error, 3)
	go func() {
		if serr := ipcSrv.Serve(ipcLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("ipc server: %w", serr)
		}
	}()
	go func() {
		if serr := httpSrv.Serve(httpLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http server: %w", serr)
		}
	}()
	if compatSrv != nil && compatLn != nil {
		go func() {
			if serr := compatSrv.Serve(compatLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				errCh <- fmt.Errorf("compat server: %w", serr)
			}
		}()
	}

	if _, werr := fmt.Fprintf(stdout, "ace-lab daemon listening on http://%s (ipc: %s)\n", httpLn.Addr().String(), sockPath); werr != nil {
		return werr
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	var serveErr error
	select {
	case <-sigCh:
	case serveErr = <-errCh:
	}

	// 3-phase graceful shutdown.
	// Phase 1: enter draining mode, broadcast WS reconnect_hint, stop accepting new HTTP requests.
	srv.SetDraining(true)
	srv.BroadcastReconnectHint(1500)
	grace := time.Duration(bundle.Daemon.GraceSeconds) * time.Second
	if grace <= 0 || grace > 30*time.Second {
		grace = 30 * time.Second
	}
	phase1Ctx, phase1Cancel := context.WithTimeout(context.Background(), grace)
	if herr := httpSrv.Shutdown(phase1Ctx); herr != nil {
		serveErr = errors.Join(serveErr, herr)
	}
	phase1Cancel()

	// Phase 2: stop active turns/workers/background loops while preserving prompt_queue.
	phase2Ctx, phase2Cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if serr := srv.Shutdown(phase2Ctx); serr != nil {
		serveErr = errors.Join(serveErr, serr)
	}
	acpMgr.Shutdown(phase2Ctx)
	bgCancel()
	bgWG.Wait()

	// Phase 3: close IPC and compat listeners cleanly.
	if ierr := ipcSrv.Shutdown(phase2Ctx); ierr != nil {
		serveErr = errors.Join(serveErr, ierr)
	}
	if compatSrv != nil {
		if cerr := compatSrv.Shutdown(phase2Ctx); cerr != nil {
			serveErr = errors.Join(serveErr, cerr)
		}
	}
	phase2Cancel()
	return serveErr
}

func cmdServe(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fixture := fs.Bool("fixture", false, "run isolated fixture server seeded dynamically from config.toml")
	configDir := fs.String("config-dir", "", "optional config directory containing config.toml")
	listenOverride := fs.String("listen", "", "override listen_addr")
	compatOverride := fs.String("compat-listen", "", "override compat_status_listen")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*fixture {
		return errors.New("serve requires --fixture (use 'ace-lab daemon' for normal operation)")
	}

	tmpDir, err := os.MkdirTemp("", "ace-lab-fixture-*")
	if err != nil {
		return err
	}
	defer func() {
		if rerr := os.RemoveAll(tmpDir); rerr != nil {
			if _, werr := fmt.Fprintf(stderr, "cleanup fixture dir: %v\n", rerr); werr != nil {
				return
			}
		}
	}()

	var bundle config.Bundle
	if strings.TrimSpace(*configDir) != "" {
		cfgPath := filepath.Join(*configDir, "config.toml")
		if _, serr := os.Stat(cfgPath); serr == nil {
			dcfg, derr := config.LoadDaemonConfig(cfgPath)
			if derr != nil {
				return derr
			}
			bundle.Daemon = dcfg
		} else {
			return fmt.Errorf("fixture config.toml not found at %s", cfgPath)
		}
	} else {
		bundle.Daemon = config.DaemonConfig{
			ListenAddr:     "127.0.0.1:8790",
			MaxWarmWorkers: 3,
			IdleTTLSec:     600,
			GraceSeconds:   5,
			Approvals:      config.ApprovalsConfig{DenyGlobs: append([]string(nil), config.DefaultDenyGlobs...)},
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
		}
	}
	bundle.Daemon.DataDir = filepath.Join(tmpDir, "data")
	bundle.Daemon.RuntimeDir = filepath.Join(tmpDir, "run")
	bundle.Daemon.KnowledgeDir = filepath.Join(bundle.Daemon.DataDir, "knowledge")
	bundle.Daemon.VendorSkillsDir = filepath.Join(bundle.Daemon.KnowledgeDir, "vendor-skills")
	if strings.TrimSpace(*listenOverride) != "" {
		bundle.Daemon.ListenAddr = strings.TrimSpace(*listenOverride)
	}
	if strings.TrimSpace(*compatOverride) != "" {
		bundle.Daemon.CompatStatusListen = strings.TrimSpace(*compatOverride)
	}
	if bundle.Engines.Engines == nil {
		bundle.Engines.Engines = map[string]config.EngineSpec{
			"fixture-engine": {Command: "true", UnlimitedQuota: true},
		}
	}
	if bundle.Routing.Roles == nil {
		b := config.RoleBinding{Engine: "fixture-engine", Model: "fixture-model", BehaviorProfile: "fixture-profile", Vision: true}
		bundle.Routing.Roles = map[config.RoleID]config.RoleBinding{
			config.RoleArchitect:   b,
			config.RoleImplementer: b,
			config.RoleReviewer:    b,
			config.RoleFast:        b,
		}
	}
	if bundle.Profiles == nil {
		prof := config.ModelBehaviorProfile{ProfileID: "fixture-profile"}
		prof.EditStrategy.Mode = "fuzzy_4stage"
		prof.ToolPreset.Preset = "standard"
		bundle.Profiles = map[string]config.ModelBehaviorProfile{"fixture-profile": prof}
	}

	blobStore, err := blobs.NewStore(filepath.Join(bundle.Daemon.DataDir, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(bundle.Daemon.DataDir, "db", "core.db"), blobStore)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			if _, werr := fmt.Fprintf(stderr, "close fixture db: %v\n", cerr); werr != nil {
				return
			}
		}
	}()

	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	flowEngine, err := flow.NewFlowEngine(store, flow.WithEventBus(bus))
	if err != nil {
		return err
	}
	srv, err := server.New(server.Options{
		Bundle:      bundle,
		ConfigDir:   *configDir,
		Store:       store,
		Blobs:       blobStore,
		Bus:         bus,
		Flow:        flowEngine,
		FixtureMode: true,
		Quota:       quota.NewBudgetRateGuard(config.QuotaConfig{Mode: "unlimited", WarnRemainingRatio: 0.30}, bundle.Engines, config.RealClock{}),
		OnError: func(e error) {
			if _, werr := fmt.Fprintf(stderr, "fixture error: %v\n", e); werr != nil {
				return
			}
		},
	})
	if err != nil {
		return err
	}
	if err := server.SeedFixture(ctx, srv); err != nil {
		return err
	}

	ln, err := net.Listen("tcp", bundle.Daemon.ListenAddr)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	var compatSrv *http.Server
	if strings.TrimSpace(bundle.Daemon.CompatStatusListen) != "" {
		compatLn, cerr := net.Listen("tcp", bundle.Daemon.CompatStatusListen)
		if cerr != nil {
			return errors.Join(cerr, ln.Close())
		}
		compatSrv = &http.Server{Handler: srv.CompatStatusHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if serr := compatSrv.Serve(compatLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				if _, werr := fmt.Fprintf(stderr, "fixture compat server: %v\n", serr); werr != nil {
					return
				}
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
	}()
	if _, werr := fmt.Fprintf(stdout, "ace-lab fixture server listening on http://%s\n", ln.Addr().String()); werr != nil {
		return werr
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	var serveErr error
	select {
	case <-sigCh:
	case serveErr = <-errCh:
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if herr := httpSrv.Shutdown(shutCtx); herr != nil {
		serveErr = errors.Join(serveErr, herr)
	}
	if compatSrv != nil {
		if cerr := compatSrv.Shutdown(shutCtx); cerr != nil {
			serveErr = errors.Join(serveErr, cerr)
		}
	}
	if serr := srv.Shutdown(shutCtx); serr != nil {
		serveErr = errors.Join(serveErr, serr)
	}
	return serveErr
}

func cmdCtl(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl requires a subcommand: status, acp-run, flow, fts, engine-audit, mcp-stdio, pre-tool-use-hook, pre-invocation-hook")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "status":
		return ctlStatus(rest, stdout)
	case "acp-run":
		return ctlACPRun(rest, stdout)
	case "flow":
		return ctlFlow(rest, stdout)
	case "fts":
		return ctlFTS(rest, stdout)
	case "engine-audit":
		return ctlEngineAudit(rest, stdout)
	case "mcp-stdio":
		return ctlMCPStdio(rest, stdin, stdout)
	case "pre-tool-use-hook":
		return acp.RunPreToolUseHook(context.Background(), stdin, stdout, "", "", "", false)
	case "pre-invocation-hook":
		return acp.RunPreInvocationHook(context.Background(), stdin, stdout, "")
	case "-h", "--help", "help":
		if _, err := fmt.Fprintln(stdout, "Usage: ace-ctl <status|acp-run|flow|fts rebuild|engine-audit|mcp-stdio|pre-tool-use-hook|pre-invocation-hook>"); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown ctl subcommand %q (stderr hint: see ace-ctl --help)", sub)
	}
}

func ctlStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl status", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(strings.TrimRight(*addr, "/") + "/api/v1/bootstrap")
	if err != nil {
		return fmt.Errorf("ctl status: %w", err)
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return errors.Join(rerr, cerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ctl status: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if _, err := stdout.Write(append(bytes.TrimRight(body, "\n"), '\n')); err != nil {
		return err
	}
	return nil
}

func ctlACPRun(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl acp-run", flag.ContinueOnError)
	role := fs.String("role", "fast", "role id (architect|implementer|reviewer|fast)")
	prompt := fs.String("prompt", "", "prompt text")
	archive := fs.Bool("archive", false, "mark created session as archived")
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	addr := fs.String("addr", "", "optional daemon HTTP URL (otherwise direct one-shot run)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*prompt) == "" {
		return errors.New("ctl acp-run requires --prompt")
	}
	if strings.TrimSpace(*addr) != "" {
		payload := map[string]any{
			"role_id":         *role,
			"title":           "acp-run:" + *role,
			"initial_message": *prompt,
		}
		raw, err := doJSONRequest(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/sessions", payload)
		if err != nil {
			return err
		}
		if *archive {
			var created struct {
				ID string `json:"id"`
			}
			if jerr := json.Unmarshal(raw, &created); jerr == nil && created.ID != "" {
				if _, perr := doJSONRequest(http.MethodPatch, strings.TrimRight(*addr, "/")+"/api/v1/sessions/"+created.ID, map[string]any{
					"attention_state": "archived",
				}); perr != nil {
					return perr
				}
			}
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	}

	bundle, err := config.LoadConfigBundle(*configDir)
	if err != nil {
		return err
	}
	binding, ok := bundle.Routing.Roles[config.RoleID(*role)]
	if !ok {
		return fmt.Errorf("unknown role %q", *role)
	}
	engSpec := bundle.Engines.Engines[binding.Engine]
	prof := bundle.Profiles[binding.BehaviorProfile]
	sid := ulid.Make().String()
	workDir, err := os.Getwd()
	if err != nil {
		return err
	}
	mgr := acp.NewWorkerManager()
	defer mgr.Shutdown(context.Background())
	if err := mgr.RegisterSession(acp.SessionConfig{
		SessionID:    sid,
		EngineID:     binding.Engine,
		EngineSpec:   engSpec,
		ModelID:      binding.Model,
		RoleID:       config.RoleID(*role),
		Profile:      prof,
		WorktreePath: workDir,
		RuntimeDir:   bundle.Daemon.RuntimeDir,
		Mode:         "act",
		PolicyContext: policy.SessionContext{
			SessionID:    sid,
			WorktreePath: workDir,
			Mode:         "act",
		},
	}); err != nil {
		return err
	}
	res, err := mgr.RunTurn(context.Background(), acp.TurnRequest{
		SessionID:  sid,
		TurnSeq:    1,
		UserPrompt: *prompt,
	})
	if err != nil {
		return err
	}
	out, merr := json.Marshal(map[string]any{
		"session_id": sid,
		"role":       *role,
		"archived":   *archive,
		"text":       res.AssistantText,
	})
	if merr != nil {
		return merr
	}
	_, werr := stdout.Write(append(out, '\n'))
	return werr
}

func ctlFlow(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl flow requires a subcommand: run, list, ack, steer")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "list":
		fs := flag.NewFlagSet("ctl flow list", flag.ContinueOnError)
		addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		raw, err := doJSONRequest(http.MethodGet, strings.TrimRight(*addr, "/")+"/api/v1/flows", nil)
		if err != nil {
			return err
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	case "run":
		fs := flag.NewFlagSet("ctl flow run", flag.ContinueOnError)
		addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
		specFile := fs.String("file", "", "path to flow run JSON specification")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*specFile) == "" {
			return errors.New("ctl flow run requires --file")
		}
		data, err := os.ReadFile(*specFile)
		if err != nil {
			return err
		}
		var payload any
		if jerr := json.Unmarshal(data, &payload); jerr != nil {
			return jerr
		}
		raw, err := doJSONRequest(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/flows", payload)
		if err != nil {
			return err
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	case "ack":
		fs := flag.NewFlagSet("ctl flow ack", flag.ContinueOnError)
		addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
		runID := fs.String("run", "", "flow run ID")
		nodeID := fs.String("node", "", "flow node ID")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *runID == "" || *nodeID == "" {
			return errors.New("ctl flow ack requires --run and --node")
		}
		raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/ack", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{})
		if err != nil {
			return err
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	case "steer":
		fs := flag.NewFlagSet("ctl flow steer", flag.ContinueOnError)
		addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
		runID := fs.String("run", "", "flow run ID")
		nodeID := fs.String("node", "", "flow node ID")
		action := fs.String("action", "steer", "action: steer|retry|skip|cancel")
		text := fs.String("text", "", "steer message text")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *runID == "" || *nodeID == "" {
			return errors.New("ctl flow steer requires --run and --node")
		}
		raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/steer", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{
			"action": *action,
			"text":   *text,
		})
		if err != nil {
			return err
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	default:
		return fmt.Errorf("unknown ctl flow subcommand %q", sub)
	}
}

func ctlFTS(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "rebuild" {
		return errors.New("usage: ace-ctl fts rebuild [--data-dir <dir>]")
	}
	fs := flag.NewFlagSet("ctl fts rebuild", flag.ContinueOnError)
	configDir := fs.String("config-dir", "", "optional config directory")
	dataDir := fs.String("data-dir", "", "optional data directory")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	resolvedData := strings.TrimSpace(*dataDir)
	if resolvedData == "" && strings.TrimSpace(*configDir) != "" {
		if dcfg, err := config.LoadDaemonConfig(filepath.Join(*configDir, "config.toml")); err == nil {
			resolvedData = dcfg.DataDir
		}
	}
	if resolvedData == "" {
		resolvedData = defaultDataDir()
	}
	blobStore, err := blobs.NewStore(filepath.Join(resolvedData, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(resolvedData, "db", "core.db"), blobStore)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			return
		}
	}()
	if err := store.RebuildFTS(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "FTS5 rebuilt at %s\n", filepath.Join(resolvedData, "db", "core.db"))
	return err
}

func ctlEngineAudit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl engine-audit", flag.ContinueOnError)
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	var baseModelsDirs stringSliceFlag
	fs.Var(&baseModelsDirs, "base-models-dir", "additional base models directory (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	bundle, err := config.LoadConfigBundle(*configDir, baseModelsDirs...)
	if err != nil {
		return err
	}
	reports := make(map[string]acp.EngineAuditReport)
	for _, role := range config.AllRequiredRoles {
		b := bundle.Routing.Roles[role]
		eng := bundle.Engines.Engines[b.Engine]
		prof := bundle.Profiles[b.BehaviorProfile]
		reports[string(role)] = acp.AuditEnginePassthrough(eng, prof)
	}
	for name, b := range bundle.Routing.OptionalProfiles {
		eng := bundle.Engines.Engines[b.Engine]
		prof := bundle.Profiles[b.BehaviorProfile]
		reports["optional:"+name] = acp.AuditEnginePassthrough(eng, prof)
	}
	data, merr := json.MarshalIndent(reports, "", "  ")
	if merr != nil {
		return merr
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

func ctlMCPStdio(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl mcp-stdio", flag.ContinueOnError)
	sessionID := fs.String("session", os.Getenv("ACE_LAB_SESSION_ID"), "session ID")
	sockPath := fs.String("sock", os.Getenv("ACE_LAB_IPC_SOCK"), "Unix IPC socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*sockPath) == "" {
		*sockPath = filepath.Join(defaultRuntimeDir(), "ipc.sock")
	}
	token := os.Getenv("ACE_LAB_IPC_TOKEN")
	return mcp.ProxyStdioToUnixIPC(context.Background(), *sockPath, *sessionID, token, stdin, stdout)
}

func cmdMigrate(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		if _, err := fmt.Fprintln(stdout, "Usage: ace-migrate import-hermes [flags]  (full importer wired in Wave 6)"); err != nil {
			return err
		}
		return nil
	}
	switch args[0] {
	case "import-hermes":
		fs := flag.NewFlagSet("import-hermes", flag.ContinueOnError)
		fs.SetOutput(stderr)
		showHelp := fs.Bool("help", false, "show import-hermes help")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				if _, werr := fmt.Fprintln(stdout, "Usage: ace-migrate import-hermes --out-data-dir <dir> (full importer wired in Wave 6)"); werr != nil {
					return werr
				}
				return nil
			}
			return err
		}
		if *showHelp {
			if _, werr := fmt.Fprintln(stdout, "Usage: ace-migrate import-hermes --out-data-dir <dir> (full importer wired in Wave 6)"); werr != nil {
				return werr
			}
			return nil
		}
		return errors.New("import-hermes execution engine is wired in Wave 6")
	default:
		return fmt.Errorf("unknown migrate subcommand %q", args[0])
	}
}

func doJSONRequest(method, url string, payload any) ([]byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	cerr := resp.Body.Close()
	if rerr != nil || cerr != nil {
		return nil, errors.Join(rerr, cerr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func buildNotificationSinks(cfg config.NotificationsConfig) ([]notify.NotificationSink, error) {
	var sinks []notify.NotificationSink
	for _, wc := range cfg.Webhooks {
		ws, err := notify.NewWebhookSink(wc, nil)
		if err != nil {
			return nil, err
		}
		sinks = append(sinks, ws)
	}
	if cfg.WebPushVAPIDPublicKey != "" || cfg.WebPushVAPIDPrivateKeyFile != "" {
		wp, err := notify.NewWebPushSink(cfg.WebPushVAPIDPublicKey, cfg.WebPushVAPIDPrivateKeyFile, cfg.WebPushSubject, config.RealClock{}, nil)
		if err != nil {
			return nil, err
		}
		sinks = append(sinks, wp)
	}
	if cfg.DesktopEnabled {
		sinks = append(sinks, notify.NewDesktopSink(true, cfg.DesktopCommand))
	}
	return sinks, nil
}

type backendRouter struct {
	local   *gate.LocalExecutor
	offload *gate.HttpOffloadBroker
}

func (r *backendRouter) SubmitOrRun(ctx context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	if req.Backend == "offload" && r.offload != nil {
		return r.offload.SubmitOrRun(ctx, req)
	}
	return r.local.SubmitOrRun(ctx, req)
}

func (r *backendRouter) StopSession(ctx context.Context, sessionID string) error {
	var errs []error
	if r.local != nil {
		if err := r.local.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	if r.offload != nil {
		if err := r.offload.StopSession(ctx, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type mcpExecAdapter struct {
	backend gate.ExecutionBackend
}

func (a *mcpExecAdapter) SubmitOrRun(ctx context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	out, err := a.backend.SubmitOrRun(ctx, gate.ExecRequest{
		SessionID: req.SessionID,
		Cmd:       req.Cmd,
		Backend:   req.Backend,
		LockClass: req.LockClass,
		Kind:      "offload",
	})
	return mcp.ExecResult{
		Status:   string(out.Status),
		ExitCode: out.ExitCode,
		Output:   out.Output,
		JobID:    out.JobID,
	}, err
}

type mcpEventAdapter struct {
	bus *notify.EventBus
}

func (a *mcpEventAdapter) Publish(ev mcp.EventNotification) {
	if a.bus == nil {
		return
	}
	a.bus.Publish(notify.Event{
		Seq:       ev.Seq,
		SessionID: ev.SessionID,
		TurnSeq:   ev.TurnSeq,
		Kind:      ev.Kind,
		Summary:   ev.Summary,
		Payload:   ev.Payload,
		CreatedAt: time.Now().Unix(),
	})
}
