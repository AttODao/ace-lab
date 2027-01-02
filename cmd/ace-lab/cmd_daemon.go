package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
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
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/web"
)

const (
	daemonAttentionReconcileInterval = 30 * time.Second
	daemonAttentionReconcileGrace    = 15 * time.Second
)

// loadDaemonBundleWithPluginOverrides performs Phase B of the two-phase daemon bootstrap: it
// loads the full configuration bundle while honoring the persisted plugin_enabled overrides
// from user settings. When a persisted override leaves a routing role, model catalog entry, or
// auxiliary engine reference unresolvable, the daemon applies Fail-Isolated Quarantine instead of
// fail-open re-enabling: every plugin that plugin_enabled disables stays strictly off (no engines,
// models, hooks, probes, or commands are loaded from it), only the affected slots are isolated and
// recorded on Bundle.QuarantinedSlots, and the returned diagnostic string carries the original
// failure plus the quarantined slot names for surfacing in the UI.
func loadDaemonBundleWithPluginOverrides(bf *bundleFlags, pluginEnabled map[string]bool, stderr io.Writer) (config.Bundle, string, error) {
	if len(pluginEnabled) == 0 {
		bundle, err := bf.load()
		return bundle, "", err
	}
	bundle, quarantineErr, err := config.LoadConfigBundleWithPluginQuarantine(bf.configDir, bf.baseModelsDirs, bf.pluginDirs, pluginEnabled)
	if err != nil {
		return config.Bundle{}, "", err
	}
	if quarantineErr == "" {
		return bundle, "", nil
	}
	// Fail isolated: the bundle booted with the affected slots quarantined and every disabled
	// plugin still off; report the degraded state instead of crash-looping ace-labd.
	if _, werr := fmt.Fprintf(stderr, "daemon: plugin boot quarantine active (disabled plugins stay off): %s\n", quarantineErr); werr != nil {
		return config.Bundle{}, "", werr
	}
	log.Printf("daemon: plugin boot quarantine active: %s", quarantineErr)
	return bundle, quarantineErr, nil
}

func cmdDaemon(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	var bf bundleFlags
	bf.register(fs, defaultConfigDir())
	dataDirOverride := fs.String("data-dir", "", "override data_dir")
	runtimeDirOverride := fs.String("runtime-dir", "", "override runtime_dir")
	listenOverride := fs.String("listen", "", "override listen_addr")
	compatOverride := fs.String("compat-listen", "", "override compat_status_listen")
	authTokenFileOverride := fs.String("auth-token-file", "", "override auth_token_file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// --- Phase A: raw config.toml + CLI flag overrides + leader lock + core DB ---
	// Phase A deliberately skips drop-in plugin resolution so that a broken plugin can
	// never prevent ace-labd from acquiring leader.lock or opening core.db. The persisted
	// user settings (including plugin_enabled) are read from that DB and used in Phase B.
	phaseA, err := config.LoadDaemonConfig(filepath.Join(bf.configDir, "config.toml"))
	if err != nil {
		return err
	}
	authTokenFileSet := flagWasSet(fs, "auth-token-file")
	if authTokenFileSet && strings.TrimSpace(*authTokenFileOverride) == "" {
		return errors.New("daemon: --auth-token-file must not be empty")
	}
	// applyCLIOverrides re-applies every CLI flag override onto a DaemonConfig. Phase B
	// re-reads config.toml from disk, so it must run again on the returned bundle for both
	// the normal path and the fail-open fallback path.
	applyCLIOverrides := func(dcfg *config.DaemonConfig) {
		applyDaemonDirOverrides(dcfg, *dataDirOverride, *runtimeDirOverride, *listenOverride, *compatOverride)
		if authTokenFileSet {
			dcfg.AuthTokenFile = strings.TrimSpace(*authTokenFileOverride)
		}
	}
	applyCLIOverrides(&phaseA)
	// Enforce fail-closed non-loopback auth/origin requirements for effective listen addresses
	// BEFORE acquiring locks or opening DB/blobs so rejected startups leave zero side effects.
	if err := validateDaemonListenAuth(&phaseA); err != nil {
		return err
	}

	// Acquire single-leader exclusive flock on <runtime_dir>/leader.lock.
	leader, err := acp.AcquireLeaderLock(phaseA.RuntimeDir)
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

	// Acquire exclusive flock on <data_dir>/gc.lock so daemon startup fails fast if an
	// offline GC is mutating the same data_dir (even with a different runtime_dir), and
	// offline GC cannot touch the data_dir while the daemon holds SQLite/blobs open.
	gcLockPath := filepath.Join(phaseA.DataDir, "gc.lock")
	gcLock, err := procutil.TryAcquireExclusiveFileLock(gcLockPath)
	if err != nil {
		if errors.Is(err, procutil.ErrFileLocked) {
			return fmt.Errorf("daemon: cannot start while offline gc holds %s: %w", gcLockPath, err)
		}
		return fmt.Errorf("daemon: acquire gc.lock: %w", err)
	}
	defer func() {
		if rerr := gcLock.Release(); rerr != nil {
			if _, werr := fmt.Fprintf(stderr, "release gc.lock: %v\n", rerr); werr != nil {
				return
			}
		}
	}()

	blobStore, err := blobs.NewStore(filepath.Join(phaseA.DataDir, "blobs"))
	if err != nil {
		return err
	}
	var dbOpts []db.Option
	if phaseA.ArchiveDBPath != "" {
		dbOpts = append(dbOpts, db.WithArchiveDBPath(phaseA.ArchiveDBPath))
	}
	ctx := context.Background()
	dbPath := coreDBPath(phaseA.DataDir)
	store, err := db.Open(ctx, dbPath, blobStore, dbOpts...)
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

	userSettings, _, uerr := store.LoadUserSettings(ctx)
	if uerr != nil {
		// Fail open: persisted settings are an optimization, never a boot precondition.
		if _, werr := fmt.Fprintf(stderr, "daemon: load persisted user settings: %v\n", uerr); werr != nil {
			return werr
		}
	}

	// --- Phase B: full bundle honoring persisted plugin overrides (fail-isolated quarantine) ---
	bundle, pluginBootFallbackErr, err := loadDaemonBundleWithPluginOverrides(&bf, userSettings.PluginEnabled, stderr)
	if err != nil {
		return err
	}
	// Re-apply ALL CLI overrides after Phase B on both the normal and fallback path.
	applyCLIOverrides(&bundle.Daemon)
	if err := validateDaemonListenAuth(&bundle.Daemon); err != nil {
		return err
	}

	var authToken string
	if strings.TrimSpace(bundle.Daemon.AuthTokenFile) != "" {
		tok, terr := loadAuthTokenFile(bundle.Daemon.AuthTokenFile)
		if terr != nil {
			return fmt.Errorf("daemon: load auth_token_file: %w", terr)
		}
		authToken = tok
	}
	shareSigningKey, err := resolveDaemonShareSigningKey(bundle.Daemon.DataDir, authToken)
	if err != nil {
		return fmt.Errorf("daemon: share signing key: %w", err)
	}

	if err := lintKnowledgeDirs(&bundle.Daemon, "", false, stderr); err != nil {
		return err
	}

	bus := notify.NewEventBus(server.DefaultStreamBufferSize)
	sinks, err := buildNotificationSinks(bundle.Daemon.Notifications)
	if err != nil {
		return err
	}
	outbox, err := notify.NewOutboxWorker(store, sinks)
	if err != nil {
		return err
	}

	stack, err := buildExecutionStack(bundle, bf.configDir, store, blobStore, bus,
		mcp.WithHandoffOutboxEnqueuer(newDaemonHandoffOutboxEnqueuer(outbox)))
	if err != nil {
		return err
	}
	defer func() {
		if cerr := stack.Close(); cerr != nil {
			if _, werr := fmt.Fprintf(stderr, "close execution stack: %v\n", cerr); werr != nil {
				return
			}
		}
	}()

	sockPath := filepath.Join(bundle.Daemon.RuntimeDir, "ipc.sock")
	aceBin, xerr := os.Executable()
	if xerr != nil {
		aceBin = "ace-lab"
	}
	rewindCtrl := &lazyRewindController{}
	cpMgr := ship.NewCheckpointManager(store, bundle.Daemon.RuntimeDir,
		ship.WithRetention(bundle.Daemon.Ship.CheckpointMaxTurns, bundle.Daemon.Ship.CheckpointRetentionDays),
		ship.WithWorkerController(rewindCtrl),
		ship.WithContextHandoffRunner(rewindCtrl),
	)
	flowAgentRunner := newDaemonFlowAgentRunner(store, bus, stack.acpMgr, stack.mcpSrv, bundle, stack.configDir, sockPath, aceBin)
	flowAgentRunner.SetQuotaGuard(stack.quotaGuard)
	flowSelector := newDaemonFlowSelector(bundle, stack.acpMgr, stack.mcpSrv, stack.configDir, sockPath, aceBin)
	flowQuotaFn := newDaemonFlowQuotaFn(bundle, stack.quotaGuard)
	worktreeIncludeProvider := newDaemonWorktreeIncludeProvider(bundle, stack.broker)
	flowOpts := []flow.EngineOption{
		flow.WithWorktreesRoot(filepath.Join(bundle.Daemon.DataDir, "worktrees")),
		flow.WithBackend(stack.execRouter),
		flow.WithAgentRunner(flowAgentRunner),
		flow.WithAutoRepair(true),
		flow.WithEventBus(bus),
		flow.WithOutbox(outbox),
		flow.WithCheckpoints(cpMgr),
		flow.WithQuotaRemainingFunc(flowQuotaFn),
		flow.WithWorktreeIncludeProvider(worktreeIncludeProvider),
	}
	if flowSelector != nil {
		flowOpts = append(flowOpts, flow.WithSelector(flowSelector))
	}
	flowEngine, err := flow.NewFlowEngine(store, flowOpts...)
	if err != nil {
		return err
	}
	flowEngine.SetOnRunTerminal(newDaemonFlowRunTerminalHook(store, stderr))
	liveSettings := func() config.UserSettings {
		if s := rewindCtrl.srv.Load(); s != nil {
			st, _ := s.CurrentSettings()
			return st
		}
		return config.DefaultUserSettings()
	}
	liveProfiles := func() map[string]config.ModelBehaviorProfile {
		s := rewindCtrl.srv.Load()
		if s == nil {
			return bundle.Profiles
		}
		out := make(map[string]config.ModelBehaviorProfile, len(bundle.Profiles))
		for id := range bundle.Profiles {
			out[id] = s.EffectiveProfile(id, "", "")
		}
		return out
	}
	daemonReviewer := newDaemonReviewer(bundle, stack.acpMgr, stack.mcpSrv, stack.configDir, sockPath, aceBin)
	swarmEngine := newDaemonSwarmEngineWithProviders(bundle, store, stack, stack.broker, bus, stack.configDir, sockPath, aceBin, liveSettings, liveProfiles)
	// publishAttentionState publishes a layer-1 session_updated event whenever a
	// daemon-side component commits an attention_state transition, so SSE/UI clients
	// observe state changes that did not originate from the HTTP session handler.
	publishAttentionState := func(sessionID, attentionState string) {
		if bus == nil || sessionID == "" {
			return
		}
		payload, merr := json.Marshal(map[string]string{
			"reason":          "attention_state",
			"attention_state": attentionState,
		})
		if merr != nil {
			log.Printf("daemon: marshal attention_state event payload for session %s: %v", sessionID, merr)
			return
		}
		bus.Publish(notify.Event{
			Seq:       0,
			SessionID: sessionID,
			Layer:     1,
			Kind:      "session_updated",
			Summary:   "Session attention state updated.",
			Payload:   string(payload),
			CreatedAt: time.Now().Unix(),
		})
	}
	// Wire the same publisher into every execution backend behind the router (including the
	// LocalExecutor), so detached job completions that clear waiting_exec also notify listeners.
	if stack.execRouter != nil {
		stack.execRouter.SetOnSessionAttentionChanged(publishAttentionState)
	}
	gateOpts := []gate.GateOption{
		gate.WithGateStore(store),
		gate.WithGateBlobs(blobStore),
		gate.WithGatePolicy(stack.broker),
		gate.WithGateEventBus(bus),
		gate.WithGateOutbox(outbox),
		gate.WithGateKnowledgeDir(bundle.Daemon.KnowledgeDir),
		gate.WithGateLinterOptions(knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil)),
		gate.WithGateLearningConfig(bundle.Daemon.Learning),
		gate.WithOnAttentionChanged(publishAttentionState),
	}
	if daemonReviewer != nil {
		gateOpts = append(gateOpts, gate.WithGateReviewer(daemonReviewer))
	}
	if swarmEngine != nil {
		gateOpts = append(gateOpts, gate.WithSwarmReviewer(&daemonSwarmReviewAdapter{
			engine:           swarmEngine,
			bundle:           bundle,
			settingsProvider: liveSettings,
		}))
	}
	gateOpts = append(gateOpts, gate.WithSettingsProvider(liveSettings))
	gateRunner := gate.NewGateRunner(stack.execRouter, gateOpts...)
	flowCtrl := newDaemonFlowController(flowEngine, bundle, store, bus)
	if err := stack.mcpSrv.SetFlowController(flowCtrl); err != nil {
		return fmt.Errorf("daemon: register flow MCP tools: %w", err)
	}
	if err := stack.mcpSrv.SetPeerMailboxProvider(&daemonPeerMailboxAdapter{engine: flowEngine}); err != nil {
		return fmt.Errorf("daemon: register peer mailbox MCP tools: %w", err)
	}
	if err := stack.mcpSrv.SetSwarmController(swarmEngine); err != nil {
		return fmt.Errorf("daemon: register swarm MCP tools: %w", err)
	}

	// Recover interrupted sessions, flow runs, and swarm runs left by prior crash.
	if uerr := recoverInterruptedSessions(ctx, store, time.Now().Unix()); uerr != nil {
		return fmt.Errorf("daemon: recover running sessions: %w", uerr)
	}
	if _, _, rerr := flowEngine.RecoverInterruptedRuns(ctx); rerr != nil {
		return fmt.Errorf("daemon: recover interrupted flow runs: %w", rerr)
	}
	if _, serr := swarmEngine.RecoverInterrupted(ctx); serr != nil {
		return fmt.Errorf("daemon: recover interrupted swarm runs: %w", serr)
	}
	if swarmEngine != nil {
		startupSettings := userSettings
		if uerr != nil {
			startupSettings = config.DefaultUserSettings()
		}
		pruneStartupExcessSwarmRuns(ctx, swarmEngine, startupSettings, bundle.Daemon.Swarm, stderr)
	}

	srv, err := server.New(server.Options{
		Bundle:                  bundle,
		ConfigDir:               bf.configDir,
		BaseModelsDirs:          bf.baseModelsDirs,
		ExtraPluginDirs:         bf.pluginDirs,
		PluginBootFallbackError: pluginBootFallbackErr,
		ACEBinary:               aceBin,
		Store:                   store,
		Blobs:                   blobStore,
		Policy:                  stack.broker,
		Bus:                     bus,
		Outbox:                  outbox,
		Quota:                   stack.quotaGuard,
		MCP:                     stack.mcpSrv,
		ACP:                     stack.acpMgr,
		Backend:                 stack.execRouter,
		GateRunner:              gateRunner,
		Checkpoints:             cpMgr,
		Flow:                    flowEngine,
		Swarm:                   swarmEngine,
		StaticFS:                web.StaticFS(),
		AuthToken:               authToken,
		AllowedOrigins:          bundle.Daemon.AllowedOrigins,
		ListenAddr:              bundle.Daemon.ListenAddr,
		CompatListenAddr:        bundle.Daemon.CompatStatusListen,
		TrustedProxies:          bundle.Daemon.TrustedProxies,
		ShareSigningKey:         shareSigningKey,
		WebhookProviders:        buildDaemonWebhookProviders(bundle.Daemon),
		WorktreeIncludeProvider: worktreeIncludeProvider,
		CompactionTimeout:       time.Duration(bundle.Daemon.Execution.CompactionTimeoutS) * time.Second,
		OnError: func(e error) {
			if _, werr := fmt.Fprintf(stderr, "server error: %v\n", e); werr != nil {
				return
			}
		},
	})
	if err != nil {
		return err
	}
	if err := stack.mcpSrv.SetWorkspaceAdminController(srv.NewWorkspaceAdminController()); err != nil {
		return fmt.Errorf("daemon: register workspace admin MCP tools: %w", err)
	}
	stack.mcpSrv.SetSwarmReviewPolicyProvider(srv.ResolveSessionSwarmReviewPolicyForProject)
	rewindCtrl.srv.Store(srv)
	flowAgentRunner.SetSettingsProvider(func() config.UserSettings {
		s, _ := srv.CurrentSettings()
		return s
	})
	flowAgentRunner.SetProfileProvider(srv.EffectiveProfile)
	flowSelector.SetProfileProvider(srv.EffectiveProfile)
	flowSelector.SetSettingsProvider(liveSettings)
	daemonReviewer.SetProfileProvider(srv.EffectiveProfile)
	daemonReviewer.SetSettingsProvider(liveSettings)
	if err := srv.SyncProjects(ctx); err != nil {
		return err
	}
	ledgerLintOpts := knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil)
	ledgerLintOpts.OwnerProfileFile = strings.TrimSpace(bundle.Daemon.OwnerProfileFile)
	if synced, serr := gate.SyncDiskKnowledgeToLedger(ctx, gate.ConsolidationDeps{
		Store:         store,
		KnowledgeDir:  bundle.Daemon.KnowledgeDir,
		ConfigDir:     stack.configDir,
		LinterOptions: ledgerLintOpts,
	}); serr != nil {
		reportDaemonSweepError(stderr, "startup disk knowledge ledger sync: %v", serr)
	} else if synced > 0 {
		log.Printf("daemon: backfilled %d on-disk knowledge item(s) into knowledge_items ledger", synced)
	}
	sweepDeps := daemonSweepDeps{
		bus:        bus,
		srv:        srv,
		quotaGuard: stack.quotaGuard,
		bundle:     &bundle,
	}
	if stack.acpMgr != nil {
		sweepDeps.acpMgr = stack.acpMgr
		sweepDeps.workerPool = stack.acpMgr
	}
	if cpMgr != nil {
		sweepDeps.cpMgr = cpMgr
	}
	if swarmEngine != nil {
		sweepDeps.swarmEngine = swarmEngine
	}
	startupSweepDeps := sweepDeps
	startupSweepDeps.srv = nil
	curSettings, _ := srv.CurrentSettings()
	runDaemonFlowSweeps(ctx, store, outbox, flowEngine, curSettings, bundle.Daemon.DataDir, bundle.Daemon.RuntimeDir, time.Now().Unix(), stderr, startupSweepDeps)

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
	sweepCtx, sweepCancel := context.WithCancel(bgCtx)
	defer sweepCancel()
	srv.StartAttentionReconciler(sweepCtx, daemonAttentionReconcileInterval, daemonAttentionReconcileGrace)
	var bgWG sync.WaitGroup
	bgWG.Add(4)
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
		stack.acpMgr.StartIdleReaper(bgCtx, 30*time.Second)
	}()
	go func() {
		defer bgWG.Done()
		sweepTicker := time.NewTicker(15 * time.Minute)
		defer sweepTicker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-sweepTicker.C:
				curSettings, _ := srv.CurrentSettings()
				runDaemonFlowSweeps(sweepCtx, store, outbox, flowEngine, curSettings, bundle.Daemon.DataDir, bundle.Daemon.RuntimeDir, time.Now().Unix(), stderr, sweepDeps)
			}
		}
	}()
	go func() {
		defer bgWG.Done()
		gcTicker := time.NewTicker(6 * time.Hour)
		defer gcTicker.Stop()
		for {
			select {
			case <-sweepCtx.Done():
				return
			case <-gcTicker.C:
				if _, gerr := srv.RunStorageGC(sweepCtx, false); gerr != nil && !errors.Is(gerr, context.Canceled) {
					if _, werr := fmt.Fprintf(stderr, "periodic storage gc: %v\n", gerr); werr != nil {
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
	// Phase 1: enter draining mode, cancel periodic sweeps, broadcast WS reconnect_hint, stop accepting new HTTP requests.
	srv.SetDraining(true)
	sweepCancel()
	srv.BroadcastReconnectHint(1500)
	grace := time.Duration(bundle.Daemon.GraceSeconds) * time.Second
	if grace <= 0 {
		grace = 30 * time.Second
	}
	phase1Ctx, phase1Cancel := context.WithTimeout(context.Background(), grace)
	if herr := httpSrv.Shutdown(phase1Ctx); herr != nil {
		serveErr = errors.Join(serveErr, herr)
	}
	phase1Cancel()

	// Phase 2: shut down active swarms, flow controller, and server turns BEFORE warm ACP workers,
	// capture shadow git checkpoints for active git-backed sessions, and shut down warm ACP workers
	// + local/offload executors in parallel while preserving prompt_queue. Each stage uses its own
	// bounded timeout context so a slow upstream drain cannot starve downstream stages.
	if swarmEngine != nil {
		swarmShutCtx, swarmShutCancel := context.WithTimeout(context.Background(), 4*time.Second)
		if swErr := swarmEngine.Shutdown(swarmShutCtx); swErr != nil {
			serveErr = errors.Join(serveErr, swErr)
		}
		swarmShutCancel()
	}
	if flowCtrl != nil {
		flowShutCtx, flowShutCancel := context.WithTimeout(context.Background(), 4*time.Second)
		if fErr := flowCtrl.ShutdownContext(flowShutCtx); fErr != nil {
			serveErr = errors.Join(serveErr, fmt.Errorf("flow controller shutdown: %w", fErr))
		}
		flowShutCancel()
	}
	srvShutCtx, srvShutCancel := context.WithTimeout(context.Background(), 4*time.Second)
	if serr := srv.Shutdown(srvShutCtx); serr != nil {
		serveErr = errors.Join(serveErr, serr)
	}
	srvShutCancel()

	cpCtx, cpCancel := context.WithTimeout(context.Background(), 4*time.Second)
	captureActiveSessionCheckpoints(cpCtx, store, cpMgr, stderr)
	cpCancel()

	workerShutCtx, workerShutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	var shutWG sync.WaitGroup
	var execShutErr error
	shutWG.Add(2)
	go func() {
		defer shutWG.Done()
		stack.acpMgr.Shutdown(workerShutCtx)
	}()
	go func() {
		defer shutWG.Done()
		execShutErr = stack.execRouter.Shutdown(workerShutCtx)
	}()
	shutWG.Wait()
	workerShutCancel()
	if execShutErr != nil {
		serveErr = errors.Join(serveErr, execShutErr)
	}
	bgCancel()
	bgWG.Wait()

	// Phase 3: close IPC and compat listeners cleanly with a fresh bounded context.
	phase3Ctx, phase3Cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer phase3Cancel()
	if ierr := ipcSrv.Shutdown(phase3Ctx); ierr != nil {
		serveErr = errors.Join(serveErr, ierr)
	}
	if compatSrv != nil {
		if cerr := compatSrv.Shutdown(phase3Ctx); cerr != nil {
			serveErr = errors.Join(serveErr, cerr)
		}
	}
	if cerr := stack.Close(); cerr != nil {
		serveErr = errors.Join(serveErr, cerr)
	}
	return serveErr
}

// resolveDaemonShareSigningKey returns a 32-byte HMAC signing key for guest share links.
// When authToken is configured, the key is derived deterministically from authToken so links
// survive restarts without additional state. On loopback without authToken, the key is loaded
// from (or atomically provisioned into) <dataDir>/credentials/share_signing_key with 0600 mode
// and symlink refusal.
func buildDaemonWebhookProviders(cfg config.DaemonConfig) map[string]server.WebhookProvider {
	providers := make(map[string]server.WebhookProvider, 3)
	if p := strings.TrimSpace(cfg.GitHubWebhookSecretFile); p != "" {
		providers["github"] = server.NewGitHubWebhookProvider(p)
	}
	if p := strings.TrimSpace(cfg.GitLabWebhookSecretFile); p != "" {
		providers["gitlab"] = server.NewGitLabWebhookProvider(p)
	}
	if p := strings.TrimSpace(cfg.GenericWebhookSecretFile); p != "" {
		providers["generic"] = server.NewGenericWebhookProvider(p)
	}
	return providers
}

func resolveDaemonShareSigningKey(dataDir, authToken string) ([]byte, error) {
	if authToken != "" {
		mac := hmac.New(sha256.New, []byte(authToken))
		mac.Write([]byte("ace-lab:share-link-signing-key:v1"))
		return mac.Sum(nil), nil
	}
	if strings.TrimSpace(dataDir) != "" {
		keyPath := filepath.Join(dataDir, "credentials", "share_signing_key")
		info, lerr := os.Lstat(keyPath)
		if lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("share signing key %s must not be a symlink", keyPath)
			}
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("share signing key %s must be a regular file", keyPath)
			}
			f, oerr := procutil.OpenFileNoFollowReadOnly(keyPath)
			if oerr != nil {
				return nil, fmt.Errorf("open share signing key %s: %w", keyPath, oerr)
			}
			raw, rerr := io.ReadAll(io.LimitReader(f, 256))
			cerr := f.Close()
			if rerr != nil || cerr != nil {
				return nil, errors.Join(rerr, cerr)
			}
			decoded, derr := hex.DecodeString(strings.TrimSpace(string(raw)))
			if derr != nil || len(decoded) != sha256.Size {
				return nil, fmt.Errorf("invalid share signing key %s (expected 64 hex chars)", keyPath)
			}
			return decoded, nil
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat share signing key %s: %w", keyPath, lerr)
		}
		key := make([]byte, sha256.Size)
		if _, rerr := rand.Read(key); rerr != nil {
			return nil, fmt.Errorf("generate share signing key: %w", rerr)
		}
		if merr := os.MkdirAll(filepath.Dir(keyPath), 0o700); merr != nil {
			return nil, fmt.Errorf("mkdir credentials dir: %w", merr)
		}
		payload := []byte(hex.EncodeToString(key) + "\n")
		if werr := procutil.WriteFileAtomic(keyPath, ".share-signing-key-*.tmp", payload, 0o600); werr != nil {
			return nil, fmt.Errorf("write share signing key %s: %w", keyPath, werr)
		}
		return key, nil
	}
	key := make([]byte, sha256.Size)
	if _, rerr := rand.Read(key); rerr != nil {
		return nil, fmt.Errorf("generate share signing key: %w", rerr)
	}
	return key, nil
}

// newDaemonHandoffOutboxEnqueuer adapts notify.OutboxWorker into an mcp.HandoffOutboxEnqueuer so
// ace_request_handoff cards reach notification sinks even when no UI session is subscribed.
// It returns nil when no outbox worker is configured, which disables outbox delivery.
func newDaemonHandoffOutboxEnqueuer(outbox *notify.OutboxWorker) mcp.HandoffOutboxEnqueuer {
	if outbox == nil {
		return nil
	}
	return func(ctx context.Context, sessionID, cardID, projectID string, card mcp.HandoffCardPayload) error {
		source := strings.TrimSpace(projectID)
		if source == "" {
			source = "ace-lab"
		}
		formattedBody := card.Reason
		if len(card.Commands) > 0 {
			var sb strings.Builder
			sb.WriteString(card.Reason)
			sb.WriteString("\n\n")
			for i, c := range card.Commands {
				if i > 0 {
					sb.WriteString("\n")
				}
				if _, werr := fmt.Fprintf(&sb, "%d. %s", i+1, c.Cmd); werr != nil {
					return fmt.Errorf("daemon: format handoff outbox body: %w", werr)
				}
			}
			formattedBody = sb.String()
		}
		envelope, err := json.Marshal(map[string]any{
			"type":    "handoff",
			"kind":    "question",
			"source":  source,
			"title":   card.Title,
			"summary": card.Reason,
			"body":    formattedBody,
			"card":    card,
		})
		if err != nil {
			return fmt.Errorf("daemon: marshal handoff outbox payload: %w", err)
		}
		var sidPtr *string
		if sid := strings.TrimSpace(sessionID); sid != "" {
			s := sid
			sidPtr = &s
		}
		if _, _, err := outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "handoff:" + cardID,
			ExternalUpsertKey: "session:" + sessionID,
			Tier:              1,
			SessionID:         sidPtr,
			PayloadJSON:       string(envelope),
		}); err != nil {
			return fmt.Errorf("daemon: enqueue handoff outbox: %w", err)
		}
		return nil
	}
}

func recoverInterruptedSessions(ctx context.Context, store *db.Store, nowUnix int64) error {
	// Interrupted turns always return to idle, but the 3-strike counter is only cleared
	// for flow worker sessions: a crashed flow worker's strikes are meaningless, while an
	// interactive session's strikes must survive a daemon restart.
	_, err := store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, execution_lease_id = NULL, consecutive_gate_failures = CASE WHEN (source = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '') THEN 0 ELSE consecutive_gate_failures END, updated_at = ? WHERE attention_state IN ('running', 'waiting_exec');`,
		nowUnix,
	)
	if err != nil {
		return err
	}
	_, err = store.Writer().ExecContext(ctx,
		`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, consecutive_gate_failures = 0, updated_at = ? WHERE (source = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '') AND attention_state IN ('handoff', 'blocked', 'errored');`,
		nowUnix,
	)
	if err != nil {
		return err
	}
	// Legacy flow worker rows already parked in 'idle' with a leftover strike counter are
	// cleared too, so a restarted daemon never hands a stale 3-strike lock to a retried node.
	_, err = store.Writer().ExecContext(ctx,
		`UPDATE sessions SET consecutive_gate_failures = 0, updated_at = ? WHERE (source = 'flow' OR TRIM(COALESCE(flow_node_id, '')) != '') AND attention_state = 'idle' AND consecutive_gate_failures > 0;`,
		nowUnix,
	)
	return err
}

func pruneStartupExcessSwarmRuns(
	ctx context.Context,
	swarmEngine swarmSweeper,
	settings config.UserSettings,
	swarmCfg config.SwarmConfig,
	stderr io.Writer,
) {
	if swarmEngine == nil {
		return
	}
	swarmMaxRuns := config.EffectiveSwarmMaxRetainedRuns(settings, swarmCfg)
	if maxRunsPruner, ok := swarmEngine.(interface {
		PruneExcessRunsWithLimit(context.Context, int) (int64, error)
	}); ok {
		if _, perr := maxRunsPruner.PruneExcessRunsWithLimit(ctx, swarmMaxRuns); perr != nil && !errors.Is(perr, context.Canceled) {
			reportDaemonSweepError(stderr, "swarm max-runs prune: %v", perr)
		}
	}
}

type workerStopper interface {
	StopSession(ctx context.Context, sessionID string) error
}

type workerPoolInspector interface {
	ActiveTurnCount() int
	ActiveWarmWorkers() int
	MaxWarmWorkers() int
}

type consolidationRunner interface {
	IsDraining() bool
	RunConsolidation(ctx context.Context, req gate.ConsolidationRequest) (gate.ConsolidationReport, error)
}

// daemonSettingsGetter is an optional capability of the consolidation runner so the
// idle sweep can resolve FeatureSlotReview bindings from live user settings.
type daemonSettingsGetter interface {
	CurrentSettings() (config.UserSettings, int64)
}

type cpRefCleaner interface {
	DeleteSessionRefs(ctx context.Context, worktreePath, sessionID string) ([]string, error)
}

type swarmSweeper interface {
	ActiveRunCount() int
	SweepExpiredRuns(ctx context.Context) (int64, error)
}

type daemonSweepDeps struct {
	acpMgr      workerStopper
	workerPool  workerPoolInspector
	cpMgr       cpRefCleaner
	bus         *notify.EventBus
	srv         consolidationRunner
	quotaGuard  quota.Guard
	bundle      *config.Bundle
	swarmEngine swarmSweeper
}

func mergeDaemonSweepDeps(deps []daemonSweepDeps) daemonSweepDeps {
	var out daemonSweepDeps
	for _, d := range deps {
		if d.acpMgr != nil {
			out.acpMgr = d.acpMgr
		}
		if d.workerPool != nil {
			out.workerPool = d.workerPool
		}
		if d.cpMgr != nil {
			out.cpMgr = d.cpMgr
		}
		if d.bus != nil {
			out.bus = d.bus
		}
		if d.srv != nil {
			out.srv = d.srv
		}
		if d.quotaGuard != nil {
			out.quotaGuard = d.quotaGuard
		}
		if d.bundle != nil {
			out.bundle = d.bundle
		}
		if d.swarmEngine != nil {
			out.swarmEngine = d.swarmEngine
		}
	}
	return out
}

const (
	consolidationStateSettingKey = "sleep_time_consolidation_state_v1"
	minConsolidationEpochDelta   = int64(5)
)

type sleepTimeConsolidationState struct {
	LastGlobalEpoch int64 `json:"last_global_epoch"`
	LastRunAt       int64 `json:"last_run_at"`
}

func resolveAdjudicatorQuotaTarget(bundle *config.Bundle) (engineID, modelID string) {
	return resolveAdjudicatorQuotaTargetWithSettings(bundle, config.DefaultUserSettings())
}

// resolveAdjudicatorQuotaTargetWithSettings resolves the engine/model whose quota gates
// sleep-time consolidation. Explicit [learning] adjudicator overrides win; otherwise the
// live FeatureSlotReview binding (user settings aware) is preferred over the static
// RoleReviewer routing binding.
func resolveAdjudicatorQuotaTargetWithSettings(bundle *config.Bundle, settings config.UserSettings) (engineID, modelID string) {
	if bundle == nil {
		return "", ""
	}
	adjEngine := strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorEngine)
	adjModel := strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorModel)

	revBinding, hasReviewer := bundle.Routing.Roles[config.RoleReviewer]
	revEngine := ""
	revModel := ""
	if hasReviewer {
		revEngine = strings.TrimSpace(revBinding.Engine)
		revModel = strings.TrimSpace(revBinding.Model)
	}
	fallbackEngine := revEngine
	fallbackModel := revModel
	if eff, _, _, _, ok := config.ResolveFeatureBinding(bundle, settings, config.FeatureSlotReview); ok {
		if e := strings.TrimSpace(eff.Engine); e != "" {
			fallbackEngine = e
		}
		if m := strings.TrimSpace(eff.Model); m != "" {
			fallbackModel = m
		}
	}

	if adjEngine == "" && adjModel == "" {
		return fallbackEngine, fallbackModel
	}

	engineID = adjEngine
	modelID = adjModel
	if engineID == "" && modelID != "" {
		if cat, hasCat := bundle.FindModelCatalogEntry("", modelID); hasCat {
			if catEng := strings.TrimSpace(cat.Engine); catEng != "" {
				engineID = catEng
			}
		}
		if engineID == "" && len(bundle.Routing.OptionalProfiles) > 0 {
			optKeys := make([]string, 0, len(bundle.Routing.OptionalProfiles))
			for k := range bundle.Routing.OptionalProfiles {
				optKeys = append(optKeys, k)
			}
			slices.Sort(optKeys)
			for _, k := range optKeys {
				b := bundle.Routing.OptionalProfiles[k]
				if strings.TrimSpace(b.Model) != modelID {
					continue
				}
				if optEng := strings.TrimSpace(b.Engine); optEng != "" {
					engineID = optEng
					break
				}
			}
		}
	}
	if engineID == "" {
		engineID = fallbackEngine
	}
	if modelID == "" {
		modelID = fallbackModel
	}
	return engineID, modelID
}

func isAdjudicatorQuotaHealthy(ctx context.Context, bundle *config.Bundle, qg quota.Guard) bool {
	return isAdjudicatorQuotaHealthyWithSettings(ctx, bundle, qg, config.DefaultUserSettings())
}

func isAdjudicatorQuotaHealthyWithSettings(ctx context.Context, bundle *config.Bundle, qg quota.Guard, settings config.UserSettings) bool {
	if qg == nil {
		return true
	}
	if bundle != nil {
		if bundle.Daemon.Quota.Mode == "unlimited" {
			return true
		}
		type quotaTarget struct {
			engine string
			model  string
		}
		var targets []quotaTarget
		if slotRes, ok := config.ResolveFeatureSlot(bundle, settings, config.FeatureSlotAdjudicator); ok && slotRes.Overridden {
			if slotRes.PrimaryOverridden {
				targets = append(targets, quotaTarget{engine: slotRes.Effective.Engine, model: slotRes.Effective.Model})
			} else if engineID, modelID := resolveAdjudicatorQuotaTargetWithSettings(bundle, settings); engineID != "" {
				targets = append(targets, quotaTarget{engine: engineID, model: modelID})
			}
			if !slotRes.NoFallback {
				for _, fb := range slotRes.ValidFallbacks() {
					targets = append(targets, quotaTarget{engine: fb.Engine, model: fb.Model})
				}
			}
		} else if engineID, modelID := resolveAdjudicatorQuotaTargetWithSettings(bundle, settings); engineID != "" {
			targets = append(targets, quotaTarget{engine: engineID, model: modelID})
			// The adjudicator slot inherits its baseline from FeatureSlotReview only when no
			// explicit adjudicator engine/model override is configured (matching
			// ProposalAdjudicator construction in internal/server/routes_ops_incidents.go), so
			// the inherited review fallbacks join the probe set only in that case; otherwise an
			// exhausted primary review model would falsely block sleep-time consolidation.
			if strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorEngine) == "" &&
				strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorModel) == "" {
				if reviewRes, rok := config.ResolveFeatureSlot(bundle, settings, config.FeatureSlotReview); rok && !reviewRes.NoFallback {
					for _, fb := range reviewRes.ValidFallbacks() {
						targets = append(targets, quotaTarget{engine: fb.Engine, model: fb.Model})
					}
				}
			}
		}
		if len(targets) > 0 {
			for _, tgt := range targets {
				if tgt.engine == "" {
					continue
				}
				if engSpec, engOK := bundle.Engines.Engines[tgt.engine]; engOK && engSpec.UnlimitedQuota {
					return true
				}
				qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				st, err := qg.CheckBeforeTurn(qCtx, tgt.engine, tgt.model)
				cancel()
				if err == nil && st.Allowed {
					return true
				}
			}
			return false
		}
	}
	for _, st := range qg.Snapshot() {
		if !st.Allowed {
			return false
		}
	}
	return true
}

func reportDaemonSweepError(stderr io.Writer, format string, args ...any) {
	if stderr != nil {
		if _, werr := fmt.Fprintf(stderr, format+"\n", args...); werr != nil {
			log.Printf("daemon: write sweep stderr: %v", werr)
		}
		return
	}
	log.Printf("daemon: "+format, args...)
}

func maybeRunIdleConsolidation(
	ctx context.Context,
	store *db.Store,
	settings config.UserSettings,
	nowUnix int64,
	stderr io.Writer,
	d daemonSweepDeps,
) {
	if d.srv == nil || store == nil || ctx.Err() != nil {
		return
	}
	if d.srv.IsDraining() {
		return
	}
	if d.swarmEngine != nil && d.swarmEngine.ActiveRunCount() != 0 {
		return
	}
	pool := d.workerPool
	if pool == nil && d.acpMgr != nil {
		if wp, ok := d.acpMgr.(workerPoolInspector); ok {
			pool = wp
		}
	}
	if pool != nil {
		if pool.ActiveTurnCount() != 0 {
			return
		}
		if maxWarm := pool.MaxWarmWorkers(); maxWarm > 0 && pool.ActiveWarmWorkers() >= maxWarm {
			return
		}
	}
	curSettings := settings
	if sp, ok := d.srv.(daemonSettingsGetter); ok {
		curSettings, _ = sp.CurrentSettings()
	}
	if !isAdjudicatorQuotaHealthyWithSettings(ctx, d.bundle, d.quotaGuard, curSettings) {
		return
	}

	globalEpoch, err := store.GetActivityEpoch(ctx, "global")
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			reportDaemonSweepError(stderr, "sleep-time consolidation epoch read: %v", err)
		}
		return
	}
	var state sleepTimeConsolidationState
	found, lerr := store.LoadAppSettingJSON(ctx, consolidationStateSettingKey, &state)
	if lerr != nil {
		if !errors.Is(lerr, context.Canceled) {
			reportDaemonSweepError(stderr, "sleep-time consolidation state load: %v", lerr)
		}
		return
	}
	if !found {
		state.LastGlobalEpoch = 0
	}
	hasNewEpochs := (globalEpoch - state.LastGlobalEpoch) >= minConsolidationEpochDelta
	hasPending := false
	if !hasNewEpochs {
		autoAdjEnabled := settings.AutoAdjudicate
		if d.bundle != nil && d.bundle.Daemon.Learning != (config.LearningConfig{}) {
			autoAdjEnabled = autoAdjEnabled && d.bundle.Daemon.Learning.AutoAdjudicate
		}
		fullAutoEnabled := autoAdjEnabled && (settings.FullAutoConsolidate || (d.bundle != nil && d.bundle.Daemon.Learning.FullAutoConsolidate))
		if autoAdjEnabled {
			pending, perr := store.ListUnadjudicatedProposalsWithOptions(ctx, "", 1, nowUnix, fullAutoEnabled)
			if perr != nil {
				if !errors.Is(perr, context.Canceled) {
					reportDaemonSweepError(stderr, "sleep-time consolidation proposal check: %v", perr)
				}
				return
			}
			hasPending = len(pending) > 0
		}
	}
	if !hasNewEpochs && !hasPending {
		return
	}

	rep, cerr := d.srv.RunConsolidation(ctx, gate.ConsolidationRequest{})
	if cerr != nil {
		if errors.Is(cerr, gate.ErrConsolidationInProgress) || errors.Is(cerr, server.ErrServerDraining) || errors.Is(cerr, context.Canceled) {
			return
		}
		reportDaemonSweepError(stderr, "sleep-time consolidation: %v", cerr)
		return
	}

	nextEpoch := globalEpoch
	if rep.GlobalEpoch > nextEpoch {
		nextEpoch = rep.GlobalEpoch
	}
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer saveCancel()
	// Merge into the persisted state inside one immediate transaction so a concurrent writer
	// (another daemon or a manual consolidation) never loses its epoch watermark.
	if serr := store.UpdateAppSettingJSON(saveCtx, consolidationStateSettingKey,
		func(existing []byte, found bool) (any, bool, error) {
			next := sleepTimeConsolidationState{}
			if found && len(bytes.TrimSpace(existing)) > 0 {
				if jerr := json.Unmarshal(existing, &next); jerr != nil {
					return nil, false, fmt.Errorf("decode %s: %w", consolidationStateSettingKey, jerr)
				}
			}
			if nextEpoch > next.LastGlobalEpoch {
				next.LastGlobalEpoch = nextEpoch
			}
			next.LastRunAt = nowUnix
			return next, true, nil
		}); serr != nil && !errors.Is(serr, context.Canceled) {
		reportDaemonSweepError(stderr, "sleep-time consolidation state save: %v", serr)
	}
	log.Printf(
		"daemon: sleep-time consolidation scope=%s global_epoch=%d proposals=%d applied=%d rejected=%d deferred=%d macros_mined=%d archived_items=%d archived_macros=%d purged_tombstones=%d",
		rep.Scope,
		nextEpoch,
		rep.ReflectSummary.ProposalsInserted,
		rep.Adjudication.Applied,
		rep.Adjudication.Rejected,
		rep.Adjudication.DeferredHuman+rep.Adjudication.DeferredDirty,
		rep.MacrosMined,
		len(rep.ArchivedItemIDs),
		len(rep.ArchivedMacroIDs),
		rep.PurgedTombstones,
	)
}

func isGitRepoDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		if info, oerr := os.Stat(filepath.Join(dir, "objects")); oerr == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func resolveSessionRepoPath(
	ctx context.Context,
	store *db.Store,
	projectRoots map[string]string,
	sess db.ExpiredFlowSession,
) (string, error) {
	if sess.PrimaryProjectID != nil {
		pid := strings.TrimSpace(*sess.PrimaryProjectID)
		if pid != "" {
			rootPath, cached := projectRoots[pid]
			if !cached && store != nil {
				var rp string
				err := store.Reader().QueryRowContext(ctx,
					`SELECT COALESCE(root_path, '') FROM projects WHERE id = ?;`,
					pid,
				).Scan(&rp)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return "", fmt.Errorf("daemon: lookup project root %s: %w", pid, err)
				}
				rootPath = strings.TrimSpace(rp)
				projectRoots[pid] = rootPath
			}
			if isGitRepoDir(rootPath) {
				return rootPath, nil
			}
		}
	}
	if wt := strings.TrimSpace(sess.WorktreePath); isGitRepoDir(wt) {
		return wt, nil
	}
	return "", nil
}

func runDaemonFlowSweeps(
	ctx context.Context,
	store *db.Store,
	outbox *notify.OutboxWorker,
	flowEngine *flow.FlowEngine,
	settings config.UserSettings,
	dataDir, runtimeDir string,
	nowUnix int64,
	stderr io.Writer,
	deps ...daemonSweepDeps,
) {
	flowSessionTTL := config.EffectiveFlowSessionRetentionSec(settings)
	archivedSessionTTL := config.EffectiveArchivedSessionRetentionSec(settings)
	sessionAutoArchiveTTL := config.EffectiveSessionAutoArchiveSec(settings)
	autoDismissTTL := config.EffectiveFlowNodeAutoDismissSec(settings)
	flowNodeTTL := config.EffectiveFlowNodeRetentionSec(settings)

	// Purge expired flow sessions BEFORE node purge so sessions.flow_node_id is still intact.
	if _, serr := sweepExpiredFlowSessionsWithTTL(ctx, store, outbox, dataDir, runtimeDir, nowUnix, flowSessionTTL, deps...); serr != nil && !errors.Is(serr, context.Canceled) {
		if stderr != nil {
			if _, werr := fmt.Fprintf(stderr, "flow session sweep: %v\n", serr); werr != nil {
				return
			}
		}
	}
	// Purge expired archived sessions BEFORE auto-archiving idle sessions so sessions archived
	// in this sweep are not deleted during the same tick.
	if _, serr := sweepExpiredArchivedSessions(ctx, store, outbox, dataDir, runtimeDir, nowUnix, archivedSessionTTL, deps...); serr != nil && !errors.Is(serr, context.Canceled) {
		if stderr != nil {
			if _, werr := fmt.Fprintf(stderr, "archived session sweep: %v\n", serr); werr != nil {
				return
			}
		}
	}
	if _, serr := sweepAutoArchiveSessions(ctx, store, outbox, nowUnix, sessionAutoArchiveTTL, deps...); serr != nil && !errors.Is(serr, context.Canceled) {
		if stderr != nil {
			if _, werr := fmt.Fprintf(stderr, "session auto-archive sweep: %v\n", serr); werr != nil {
				return
			}
		}
	}
	if flowEngine != nil {
		if _, serr := flowEngine.SweepExpiredNodesWithTTL(ctx, autoDismissTTL); serr != nil && !errors.Is(serr, context.Canceled) {
			if stderr != nil {
				if _, werr := fmt.Fprintf(stderr, "flow sweep: %v\n", serr); werr != nil {
					return
				}
			}
		}
		if _, serr := flowEngine.PurgeExpiredNodesWithTTL(ctx, flowNodeTTL); serr != nil && !errors.Is(serr, context.Canceled) {
			if stderr != nil {
				if _, werr := fmt.Fprintf(stderr, "flow node purge: %v\n", serr); werr != nil {
					return
				}
			}
		}
	}
	mergedDeps := mergeDaemonSweepDeps(deps)
	if mergedDeps.swarmEngine != nil {
		swarmCfg := config.DefaultSwarmConfig()
		if mergedDeps.bundle != nil {
			swarmCfg = mergedDeps.bundle.Daemon.Swarm
		}
		swarmTTL := config.EffectiveSwarmRetentionSec(settings, swarmCfg)
		var serr error
		if ttlSweeper, ok := mergedDeps.swarmEngine.(interface {
			SweepExpiredRunsWithTTL(context.Context, int64) (int64, error)
		}); ok {
			_, serr = ttlSweeper.SweepExpiredRunsWithTTL(ctx, swarmTTL)
		} else {
			_, serr = mergedDeps.swarmEngine.SweepExpiredRuns(ctx)
		}
		if serr != nil && !errors.Is(serr, context.Canceled) {
			reportDaemonSweepError(stderr, "swarm sweep: %v", serr)
		}
		swarmMaxRuns := config.EffectiveSwarmMaxRetainedRuns(settings, swarmCfg)
		if maxRunsPruner, ok := mergedDeps.swarmEngine.(interface {
			PruneExcessRunsWithLimit(context.Context, int) (int64, error)
		}); ok {
			if _, perr := maxRunsPruner.PruneExcessRunsWithLimit(ctx, swarmMaxRuns); perr != nil && !errors.Is(perr, context.Canceled) {
				reportDaemonSweepError(stderr, "swarm max-runs prune: %v", perr)
			}
		}
	}
	if store != nil {
		if _, perr := store.PruneQuotaUsageHourly(ctx, nowUnix-95*86400); perr != nil && !errors.Is(perr, context.Canceled) {
			reportDaemonSweepError(stderr, "quota usage hourly prune: %v", perr)
		}
	}
	maybeRunIdleConsolidation(ctx, store, settings, nowUnix, stderr, mergedDeps)
}

func newDaemonFlowRunTerminalHook(store *db.Store, stderr io.Writer) func(ctx context.Context, rv flow.RunView) {
	return func(ctx context.Context, rv flow.RunView) {
		if store == nil {
			return
		}
		if rv.Status != "completed" && rv.Status != "failed" {
			return
		}
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		epochCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), 5*time.Second)
		defer cancel()

		executed := 0
		for _, n := range rv.Nodes {
			if n.Status == "done" || n.Status == "failed" || n.Status == "infra_error" {
				executed++
			}
		}
		if executed == 0 {
			cnt, cerr := store.CountExecutedFlowNodes(epochCtx, rv.ID)
			if cerr != nil {
				if !errors.Is(cerr, context.Canceled) {
					reportDaemonSweepError(stderr, "flow run terminal count executed nodes %s: %v", rv.ID, cerr)
				}
				return
			}
			executed = cnt
		}
		if executed < 1 {
			return
		}

		var primaryProjectID string
		if rv.PrimaryProjectID != nil {
			primaryProjectID = strings.TrimSpace(*rv.PrimaryProjectID)
		}
		var (
			touchedPaths      []string
			editedPaths       []string
			executedCmds      []string
			assistantParts    []string
			threeStrikeOrRoll bool
		)
		workerSessionIDs := make([]string, 0, len(rv.Nodes))
		seenWorker := make(map[string]bool, len(rv.Nodes))
		for _, n := range rv.Nodes {
			if n.ConsecutiveGateFailures >= 3 {
				threeStrikeOrRoll = true
			}
			if n.Kind == flow.NodeKindExec {
				if len(n.Argv) > 0 {
					executedCmds = append(executedCmds, strings.Join(n.Argv, " "))
				} else if ps := strings.TrimSpace(n.PromptSpec); ps != "" {
					executedCmds = append(executedCmds, ps)
				}
			}
			if ex := strings.TrimSpace(n.OutputExcerpt); ex != "" {
				assistantParts = append(assistantParts, ex)
			}
			if n.WorkerSessionID != nil {
				wsid := strings.TrimSpace(*n.WorkerSessionID)
				if wsid != "" && !seenWorker[wsid] {
					seenWorker[wsid] = true
					workerSessionIDs = append(workerSessionIDs, wsid)
				}
			}
		}

		for _, wsid := range workerSessionIDs {
			cmdRows, qerr := store.Reader().QueryContext(epochCtx,
				`SELECT command_text FROM tool_command_log WHERE session_id = ?;`,
				wsid,
			)
			if qerr != nil {
				reportDaemonSweepError(stderr, "flow run terminal query commands %s/%s: %v", rv.ID, wsid, qerr)
			} else {
				for cmdRows.Next() {
					var cmdText string
					if serr := cmdRows.Scan(&cmdText); serr != nil {
						reportDaemonSweepError(stderr, "flow run terminal scan commands %s/%s: %v", rv.ID, wsid, errors.Join(serr, cmdRows.Close()))
						cmdRows = nil
						break
					}
					if trimmed := strings.TrimSpace(cmdText); trimmed != "" {
						executedCmds = append(executedCmds, trimmed)
					}
				}
				if cmdRows != nil {
					if jerr := errors.Join(cmdRows.Err(), cmdRows.Close()); jerr != nil {
						reportDaemonSweepError(stderr, "flow run terminal iterate commands %s/%s: %v", rv.ID, wsid, jerr)
					}
				}
			}

			cpRows, cpErr := store.Reader().QueryContext(epochCtx,
				`SELECT changed_files_text, verification_status FROM checkpoints WHERE session_id = ?;`,
				wsid,
			)
			if cpErr != nil {
				reportDaemonSweepError(stderr, "flow run terminal query checkpoints %s/%s: %v", rv.ID, wsid, cpErr)
			} else {
				for cpRows.Next() {
					var changedText, verifStatus string
					if serr := cpRows.Scan(&changedText, &verifStatus); serr != nil {
						reportDaemonSweepError(stderr, "flow run terminal scan checkpoints %s/%s: %v", rv.ID, wsid, errors.Join(serr, cpRows.Close()))
						cpRows = nil
						break
					}
					if verifStatus == "rolled_back" {
						threeStrikeOrRoll = true
					}
					for _, ln := range strings.Split(strings.ReplaceAll(changedText, "\r\n", "\n"), "\n") {
						if f := strings.TrimSpace(ln); f != "" {
							touchedPaths = append(touchedPaths, f)
							editedPaths = append(editedPaths, f)
						}
					}
				}
				if cpRows != nil {
					if jerr := errors.Join(cpRows.Err(), cpRows.Close()); jerr != nil {
						reportDaemonSweepError(stderr, "flow run terminal iterate checkpoints %s/%s: %v", rv.ID, wsid, jerr)
					}
				}
			}

			var msgText string
			if merr := store.Reader().QueryRowContext(epochCtx,
				`SELECT summary_text FROM events WHERE session_id = ? AND kind = 'assistant_message' ORDER BY seq DESC LIMIT 1;`,
				wsid,
			).Scan(&msgText); merr == nil {
				if trimmed := strings.TrimSpace(msgText); trimmed != "" {
					assistantParts = append(assistantParts, trimmed)
				}
			} else if !errors.Is(merr, sql.ErrNoRows) {
				reportDaemonSweepError(stderr, "flow run terminal query summary %s/%s: %v", rv.ID, wsid, merr)
			}
		}

		nowUnix := time.Now().Unix()
		if rv.FinishedAt != nil && *rv.FinishedAt > 0 {
			nowUnix = *rv.FinishedAt
		}
		if _, err := gate.AdvanceActivityEpochAndUsage(epochCtx, store, gate.ActivityEpochInput{
			ProjectID:         primaryProjectID,
			TouchedPaths:      touchedPaths,
			EditedPaths:       editedPaths,
			ExecutedCommands:  executedCmds,
			AssistantText:     strings.Join(assistantParts, "\n"),
			Succeeded:         rv.Status == "completed" && !threeStrikeOrRoll,
			ThreeStrikeOrRoll: threeStrikeOrRoll,
			NowUnix:           nowUnix,
		}); err != nil && !errors.Is(err, context.Canceled) {
			reportDaemonSweepError(stderr, "flow run terminal epoch advance %s: %v", rv.ID, err)
		}
	}
}

func sweepExpiredArchivedSessions(
	ctx context.Context,
	store *db.Store,
	outbox *notify.OutboxWorker,
	dataDir, runtimeDir string,
	nowUnix, retentionSec int64,
	deps ...daemonSweepDeps,
) (int, error) {
	if store == nil || retentionSec <= 0 {
		return 0, nil
	}
	d := mergeDaemonSweepDeps(deps)
	purged, err := store.PurgeExpiredArchivedSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		return 0, err
	}

	// Probe the live-reference snapshot AFTER the purge so a shared worktree (or its
	// branch) is never deleted underneath a live session. The snapshot itself is re-taken
	// per purged session immediately before removal (see below); this pre-loop lookup only
	// arms the fail-closed gate, and a lookup failure keeps every worktree and scratch path
	// instead of risking data loss.
	_, liveWTErr := liveWorktreePathSet(ctx, store)

	var absScratchRoot string
	var absWorktreesRoot string
	if strings.TrimSpace(dataDir) != "" {
		absDataDir, aerr := filepath.Abs(dataDir)
		if aerr != nil {
			return len(purged), fmt.Errorf("daemon: abs dataDir %s: %w", dataDir, aerr)
		}
		absScratchRoot = filepath.Clean(filepath.Join(absDataDir, "scratch"))
		absWorktreesRoot = filepath.Clean(filepath.Join(absDataDir, "worktrees"))
	}

	projectRoots := make(map[string]string)
	var errs []error
	for _, sess := range purged {
		if d.acpMgr != nil {
			if deleter, ok := d.acpMgr.(interface {
				DeleteSession(context.Context, string) error
			}); ok {
				if serr := deleter.DeleteSession(ctx, sess.ID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
					errs = append(errs, fmt.Errorf("daemon: evict purged archived session worker %s: %w", sess.ID, serr))
				}
			} else if serr := d.acpMgr.StopSession(ctx, sess.ID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				errs = append(errs, fmt.Errorf("daemon: stop purged archived session worker %s: %w", sess.ID, serr))
			}
		}

		repoPath, rerr := resolveSessionRepoPath(ctx, store, projectRoots, db.ExpiredFlowSession{
			ID:               sess.ID,
			PrimaryProjectID: sess.PrimaryProjectID,
			WorktreePath:     sess.WorktreePath,
		})
		if rerr != nil {
			errs = append(errs, rerr)
		} else if d.cpMgr != nil && repoPath != "" {
			if _, cerr := d.cpMgr.DeleteSessionRefs(ctx, repoPath, sess.ID); cerr != nil {
				errs = append(errs, fmt.Errorf("daemon: delete archived session checkpoint refs %s: %w", sess.ID, cerr))
			}
		}

		// Re-snapshot the live worktree references once per purged session, immediately
		// before any managed-worktree or scratch removal, to narrow the TOCTOU window
		// opened by the pre-loop snapshot. Both removal blocks below consume this snapshot
		// and fail closed when it (or the pre-loop lookup) is unavailable.
		recheckLive, rlerr := liveWorktreePathSet(ctx, store)
		liveRefErr := errors.Join(liveWTErr, rlerr)
		if liveRefErr != nil {
			// Fail closed: without a live-reference snapshot we cannot prove the session's
			// worktree or scratch paths are unreferenced, so keep them rather than risk
			// data loss.
			errs = append(errs, fmt.Errorf("daemon: skip archived session worktree and scratch removal %s: list live worktree paths: %w", sess.ID, liveRefErr))
		} else if absWorktreesRoot != "" && strings.TrimSpace(sess.WorktreePath) != "" {
			if isLiveWorktreePath(recheckLive, sess.WorktreePath) {
				log.Printf("daemon: keep worktree %s still referenced by a live session (purged session %s)", sess.WorktreePath, sess.ID)
			} else {
				branch := ""
				if sess.GitBranch != nil {
					branch = strings.TrimSpace(*sess.GitBranch)
				}
				if werr := removeManagedSessionWorktree(ctx, absWorktreesRoot, repoPath, sess.WorktreePath, branch); werr != nil {
					errs = append(errs, werr)
				}
			}
		}

		// Scratch purge fails closed together with managed worktree removal: when the
		// per-session live-reference snapshot is unavailable no scratch path may be removed
		// either.
		if absScratchRoot != "" && liveRefErr == nil {
			seen := make(map[string]bool)
			tryRemove := func(candidate string) {
				if strings.TrimSpace(candidate) == "" {
					return
				}
				absCand, aerr := filepath.Abs(candidate)
				if aerr != nil {
					errs = append(errs, fmt.Errorf("daemon: abs scratch candidate %s: %w", candidate, aerr))
					return
				}
				absCand = filepath.Clean(absCand)
				if seen[absCand] {
					return
				}
				seen[absCand] = true
				if isLiveWorktreePath(recheckLive, absCand) {
					log.Printf("daemon: keep scratch candidate %s still referenced as a live worktree (purged session %s)", absCand, sess.ID)
					return
				}
				if rmErr := removeManagedScratchDir(absScratchRoot, absCand); rmErr != nil {
					errs = append(errs, rmErr)
				}
			}
			tryRemove(sess.WorktreePath)
			if strings.TrimSpace(sess.ID) != "" && sess.ID != "." && sess.ID != ".." {
				tryRemove(filepath.Join(absScratchRoot, safeScratchSegment(sess.ID)))
				if !strings.ContainsAny(sess.ID, `/\`) {
					tryRemove(filepath.Join(absScratchRoot, sess.ID))
				}
			}
		}

		if strings.TrimSpace(runtimeDir) != "" {
			if cerr := knowledge.CleanupTrialSkills(runtimeDir, sess.ID); cerr != nil && !errors.Is(cerr, knowledge.ErrInvalidTrialInput) {
				errs = append(errs, fmt.Errorf("daemon: cleanup archived trial skills %s: %w", sess.ID, cerr))
			}
			if addDir, _ := acp.SessionSkillsAddDir(runtimeDir, sess.ID); addDir != "" {
				if rmErr := removeReadOnlyDirTree(addDir); rmErr != nil {
					errs = append(errs, fmt.Errorf("daemon: cleanup archived session skills dir %s: %w", sess.ID, rmErr))
				}
			}
			var acpRef string
			if sess.ACPSessionRef != nil {
				acpRef = strings.TrimSpace(*sess.ACPSessionRef)
			}
			if cerr := acp.CleanupSessionRuntimeDir(ctx, runtimeDir, "", sess.ID, acpRef); cerr != nil {
				errs = append(errs, fmt.Errorf("daemon: cleanup archived session runtime dir %s: %w", sess.ID, cerr))
			}
		}

		if outbox != nil {
			if _, oerr := outbox.Resolve(ctx, "session:"+sess.ID); oerr != nil {
				errs = append(errs, fmt.Errorf("daemon: resolve archived session outbox %s: %w", sess.ID, oerr))
			}
		}

		if d.bus != nil {
			d.bus.Publish(notify.Event{
				Seq:       0,
				SessionID: sess.ID,
				Layer:     1,
				Kind:      "session_updated",
				Summary:   "Expired archived session purged.",
				Payload:   `{"deleted":true,"reason":"archived_session_retention"}`,
				CreatedAt: nowUnix,
			})
		}
	}

	return len(purged), errors.Join(errs...)
}

// liveWorktreePathSet snapshots every worktree path still referenced by a surviving session
// or flow node, normalized via worktreePathKeys so live-reference comparisons match both the
// cleaned absolute path and its symlink-resolved form.
func liveWorktreePathSet(ctx context.Context, store *db.Store) (map[string]bool, error) {
	livePaths, err := store.ListLiveWorktreePaths(ctx)
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(livePaths))
	for _, lp := range livePaths {
		for _, key := range worktreePathKeys(lp) {
			live[key] = true
		}
	}
	return live, nil
}

// worktreePathKeys returns the normalized forms of a worktree path used for live-reference
// comparisons: the absolute cleaned path plus, when resolvable, the symlink-resolved real path.
func worktreePathKeys(p string) []string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return nil
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return []string{filepath.Clean(trimmed)}
	}
	clean := filepath.Clean(abs)
	keys := []string{clean}
	if real, rerr := filepath.EvalSymlinks(clean); rerr == nil {
		if realClean := filepath.Clean(real); realClean != clean {
			keys = append(keys, realClean)
		}
	}
	return keys
}

// isLiveWorktreePath reports whether candidate still matches any live worktree reference.
func isLiveWorktreePath(live map[string]bool, candidate string) bool {
	if len(live) == 0 {
		return false
	}
	for _, key := range worktreePathKeys(candidate) {
		if live[key] {
			return true
		}
	}
	return false
}

// managedEphemeralBranchPrefix restricts purge-time automatic branch deletion to ephemeral
// branches allocated by ace-lab. User branches (main, master, feat/..., etc.) are never deleted.
const managedEphemeralBranchPrefix = "ace/"

func removeManagedSessionWorktree(ctx context.Context, absWorktreesRoot, repoPath, worktreePath, branch string) error {
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return fmt.Errorf("daemon: abs session worktree %s: %w", worktreePath, err)
	}
	absWT = filepath.Clean(absWT)
	if absWT == absWorktreesRoot || !strings.HasPrefix(absWT, absWorktreesRoot+string(filepath.Separator)) {
		return nil
	}
	var absRepo string
	if strings.TrimSpace(repoPath) != "" {
		if ar, rerr := filepath.Abs(repoPath); rerr == nil {
			absRepo = filepath.Clean(ar)
			if absWT == absRepo {
				return nil
			}
		}
	}
	wtExisted := false
	if linfo, lerr := os.Lstat(absWT); lerr == nil {
		wtExisted = true
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if realRoot, rrErr := filepath.EvalSymlinks(absWorktreesRoot); rrErr == nil {
			realWT, rwErr := filepath.EvalSymlinks(absWT)
			if rwErr != nil {
				return fmt.Errorf("daemon: eval symlinks worktree %s: %w", absWT, rwErr)
			}
			realRoot = filepath.Clean(realRoot)
			realWT = filepath.Clean(realWT)
			if realWT == realRoot || !strings.HasPrefix(realWT, realRoot+string(filepath.Separator)) {
				return nil
			}
			if absRepo != "" {
				if realRepo, rpErr := filepath.EvalSymlinks(absRepo); rpErr == nil && realWT == filepath.Clean(realRepo) {
					return nil
				}
			}
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return fmt.Errorf("daemon: lstat worktree %s: %w", absWT, lerr)
	}

	if absRepo != "" {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		revCmd := exec.CommandContext(cleanCtx, "git", "rev-parse", "--git-common-dir")
		revCmd.Dir = absRepo
		if out, rerr := revCmd.Output(); rerr == nil {
			common := strings.TrimSpace(string(out))
			if common != "" {
				if !filepath.IsAbs(common) {
					common = filepath.Join(absRepo, common)
				}
				return gitlock.WithRepoRefLock(cleanCtx, filepath.Clean(common), func() error {
					var errs []error
					rmCmd := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", "--", absWT)
					rmCmd.Dir = absRepo
					if _, werr := rmCmd.CombinedOutput(); werr != nil {
						if oerr := os.RemoveAll(absWT); oerr != nil {
							errs = append(errs, fmt.Errorf("daemon: fallback remove worktree %s: %w", absWT, oerr))
						}
						pruneCmd := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
						pruneCmd.Dir = absRepo
						if pout, perr := pruneCmd.CombinedOutput(); perr != nil {
							errs = append(errs, fmt.Errorf("daemon: git worktree prune %s: %w: %s", absRepo, perr, strings.TrimSpace(string(pout))))
						}
					}
					// Automatic branch deletion is restricted to ephemeral ace-managed
					// branches whose worktree actually existed on disk; a missing worktree
					// must never lead to deleting an arbitrary branch name.
					if branch != "" && wtExisted && strings.HasPrefix(branch, managedEphemeralBranchPrefix) {
						checkCmd := exec.CommandContext(cleanCtx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
						checkCmd.Dir = absRepo
						if checkCmd.Run() == nil {
							bcmd := exec.CommandContext(cleanCtx, "git", "branch", "-D", "--", branch)
							bcmd.Dir = absRepo
							if bout, berr := bcmd.CombinedOutput(); berr != nil {
								errs = append(errs, fmt.Errorf("daemon: git branch -D %s: %w: %s", branch, berr, strings.TrimSpace(string(bout))))
							}
						}
					}
					return errors.Join(errs...)
				})
			}
		}
	}
	if err := os.RemoveAll(absWT); err != nil {
		return fmt.Errorf("daemon: remove worktree %s: %w", absWT, err)
	}
	return nil
}

func sweepAutoArchiveSessions(
	ctx context.Context,
	store *db.Store,
	outbox *notify.OutboxWorker,
	nowUnix, retentionSec int64,
	deps ...daemonSweepDeps,
) (int, error) {
	if store == nil || retentionSec <= 0 {
		return 0, nil
	}
	d := mergeDaemonSweepDeps(deps)
	archived, err := store.AutoArchiveExpiredSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, sid := range archived {
		if d.acpMgr != nil {
			if serr := d.acpMgr.StopSession(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				errs = append(errs, fmt.Errorf("daemon: stop auto-archived session worker %s: %w", sid, serr))
			}
		}
		if outbox != nil {
			if _, rerr := outbox.Resolve(ctx, "session:"+sid); rerr != nil {
				errs = append(errs, fmt.Errorf("daemon: resolve archived session outbox %s: %w", sid, rerr))
			}
		}
		if d.bus != nil {
			d.bus.Publish(notify.Event{
				Seq:       0,
				SessionID: sid,
				Layer:     1,
				Kind:      "session_updated",
				Summary:   "Idle session auto-archived.",
				Payload:   `{"attention_state":"archived","reason":"session_auto_archive"}`,
				CreatedAt: nowUnix,
			})
		}
	}
	return len(archived), errors.Join(errs...)
}

func sweepExpiredFlowSessions(
	ctx context.Context,
	store *db.Store,
	outbox *notify.OutboxWorker,
	dataDir, runtimeDir string,
	nowUnix int64,
	deps ...daemonSweepDeps,
) (int, error) {
	return sweepExpiredFlowSessionsWithTTL(ctx, store, outbox, dataDir, runtimeDir, nowUnix, db.FlowSessionRetentionSec, deps...)
}

func sweepExpiredFlowSessionsWithTTL(
	ctx context.Context,
	store *db.Store,
	outbox *notify.OutboxWorker,
	dataDir, runtimeDir string,
	nowUnix, retentionSec int64,
	deps ...daemonSweepDeps,
) (int, error) {
	if store == nil {
		return 0, nil
	}
	d := mergeDaemonSweepDeps(deps)
	purged, err := store.PurgeExpiredFlowSessions(ctx, nowUnix, retentionSec)
	if err != nil {
		return 0, err
	}

	var absScratchRoot string
	if strings.TrimSpace(dataDir) != "" {
		absDataDir, aerr := filepath.Abs(dataDir)
		if aerr != nil {
			return len(purged), fmt.Errorf("daemon: abs dataDir %s: %w", dataDir, aerr)
		}
		absScratchRoot = filepath.Clean(filepath.Join(absDataDir, "scratch"))
	}

	projectRoots := make(map[string]string)
	var errs []error
	for _, sess := range purged {
		if d.acpMgr != nil {
			if deleter, ok := d.acpMgr.(interface {
				DeleteSession(context.Context, string) error
			}); ok {
				if serr := deleter.DeleteSession(ctx, sess.ID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
					errs = append(errs, fmt.Errorf("daemon: evict purged flow session worker %s: %w", sess.ID, serr))
				}
			} else if serr := d.acpMgr.StopSession(ctx, sess.ID); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				errs = append(errs, fmt.Errorf("daemon: stop purged flow session worker %s: %w", sess.ID, serr))
			}
		}

		if d.cpMgr != nil {
			repoPath, rerr := resolveSessionRepoPath(ctx, store, projectRoots, sess)
			if rerr != nil {
				errs = append(errs, rerr)
			} else if repoPath != "" {
				if _, cerr := d.cpMgr.DeleteSessionRefs(ctx, repoPath, sess.ID); cerr != nil {
					errs = append(errs, fmt.Errorf("daemon: delete checkpoint refs %s: %w", sess.ID, cerr))
				}
			}
		}

		if absScratchRoot != "" {
			seen := make(map[string]bool)
			tryRemove := func(candidate string) {
				if strings.TrimSpace(candidate) == "" {
					return
				}
				absCand, aerr := filepath.Abs(candidate)
				if aerr != nil {
					errs = append(errs, fmt.Errorf("daemon: abs scratch candidate %s: %w", candidate, aerr))
					return
				}
				absCand = filepath.Clean(absCand)
				if seen[absCand] {
					return
				}
				seen[absCand] = true
				if rerr := removeManagedScratchDir(absScratchRoot, absCand); rerr != nil {
					errs = append(errs, rerr)
				}
			}

			tryRemove(sess.WorktreePath)
			if strings.TrimSpace(sess.ID) != "" && sess.ID != "." && sess.ID != ".." {
				tryRemove(filepath.Join(absScratchRoot, safeScratchSegment(sess.ID)))
				if !strings.ContainsAny(sess.ID, `/\`) {
					tryRemove(filepath.Join(absScratchRoot, sess.ID))
				}
			}
		}

		if strings.TrimSpace(runtimeDir) != "" {
			if cerr := knowledge.CleanupTrialSkills(runtimeDir, sess.ID); cerr != nil && !errors.Is(cerr, knowledge.ErrInvalidTrialInput) {
				errs = append(errs, fmt.Errorf("daemon: cleanup trial skills %s: %w", sess.ID, cerr))
			}
			if addDir, _ := acp.SessionSkillsAddDir(runtimeDir, sess.ID); addDir != "" {
				if rerr := removeReadOnlyDirTree(addDir); rerr != nil {
					errs = append(errs, fmt.Errorf("daemon: cleanup session skills dir %s: %w", sess.ID, rerr))
				}
			}
		}

		if outbox != nil {
			if _, rerr := outbox.Resolve(ctx, "session:"+sess.ID); rerr != nil {
				errs = append(errs, fmt.Errorf("daemon: resolve session outbox %s: %w", sess.ID, rerr))
			}
		}

		if d.bus != nil {
			d.bus.Publish(notify.Event{
				Seq:       0,
				SessionID: sess.ID,
				Layer:     1,
				Kind:      "session_updated",
				Summary:   "Expired flow session purged.",
				Payload:   `{"deleted":true,"reason":"flow_session_retention"}`,
				CreatedAt: nowUnix,
			})
		}
	}

	return len(purged), errors.Join(errs...)
}

func removeManagedScratchDir(absScratchRoot, absCand string) error {
	if absCand == absScratchRoot || !strings.HasPrefix(absCand, absScratchRoot+string(filepath.Separator)) {
		return nil
	}
	linfo, lerr := os.Lstat(absCand)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil
	}
	if lerr != nil {
		return fmt.Errorf("daemon: lstat scratch %s: %w", absCand, lerr)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	realRoot, err := filepath.EvalSymlinks(absScratchRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("daemon: eval symlinks scratch root %s: %w", absScratchRoot, err)
	}
	realCand, err := filepath.EvalSymlinks(absCand)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("daemon: eval symlinks scratch target %s: %w", absCand, err)
	}
	realRoot = filepath.Clean(realRoot)
	realCand = filepath.Clean(realCand)
	if realCand == realRoot || !strings.HasPrefix(realCand, realRoot+string(filepath.Separator)) {
		return nil
	}
	if err := os.RemoveAll(absCand); err != nil {
		return fmt.Errorf("daemon: remove scratch dir %s: %w", absCand, err)
	}
	return nil
}

func captureActiveSessionCheckpoints(ctx context.Context, store *db.Store, cpMgr *ship.CheckpointManager, stderr io.Writer) {
	if store == nil || cpMgr == nil {
		return
	}
	type activeSess struct {
		id        string
		projectID string
		worktree  string
		turnCount int
	}
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT id, primary_project_id, worktree_path, turn_count FROM sessions WHERE attention_state IN ('running', 'waiting_exec') AND primary_project_id IS NOT NULL AND worktree_path != '';`,
	)
	if err != nil {
		if _, werr := fmt.Fprintf(stderr, "shutdown checkpoint query: %v\n", err); werr != nil {
			return
		}
		return
	}
	var list []activeSess
	for rows.Next() {
		var a activeSess
		if serr := rows.Scan(&a.id, &a.projectID, &a.worktree, &a.turnCount); serr != nil {
			cerr := rows.Close()
			if _, werr := fmt.Fprintf(stderr, "shutdown checkpoint scan: %v\n", errors.Join(serr, cerr)); werr != nil {
				return
			}
			return
		}
		list = append(list, a)
	}
	if rerr := rows.Err(); rerr != nil {
		if _, werr := fmt.Fprintf(stderr, "shutdown checkpoint rows: %v\n", rerr); werr != nil {
			return
		}
	}
	if cerr := rows.Close(); cerr != nil {
		if _, werr := fmt.Fprintf(stderr, "shutdown checkpoint close: %v\n", cerr); werr != nil {
			return
		}
	}
	for _, a := range list {
		pid := a.projectID
		turn := a.turnCount
		if turn < 1 {
			turn = 1
		}
		if _, cerr := cpMgr.CaptureCheckpoint(ctx, ship.CaptureCheckpointRequest{
			SessionID:          a.id,
			PrimaryProjectID:   &pid,
			WorktreePath:       a.worktree,
			TurnSeq:            turn,
			VerificationStatus: "pending",
		}); cerr != nil {
			if _, werr := fmt.Fprintf(stderr, "shutdown checkpoint %s: %v\n", a.id, cerr); werr != nil {
				return
			}
		}
	}
}
