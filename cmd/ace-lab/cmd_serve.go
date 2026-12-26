package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/web"
)

func defaultFixtureDaemonConfig() config.DaemonConfig {
	return config.DaemonConfig{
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

func cmdServe(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fixture := fs.Bool("fixture", false, "run isolated fixture server seeded dynamically from config.toml")
	var bf bundleFlags
	bf.register(fs, "")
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
	cfgDir := strings.TrimSpace(bf.configDir)
	if cfgDir == "" {
		candDir := defaultConfigDir()
		if _, serr := os.Stat(filepath.Join(candDir, "config.toml")); serr == nil {
			cfgDir = candDir
		}
	}
	if cfgDir != "" {
		cfgPath := filepath.Join(cfgDir, "config.toml")
		if _, serr := os.Stat(cfgPath); serr != nil {
			return fmt.Errorf("fixture config.toml not found at %s", cfgPath)
		}
		_, engErr := os.Stat(filepath.Join(cfgDir, "engines.toml"))
		_, routeErr := os.Stat(filepath.Join(cfgDir, "routing.toml"))
		if (engErr == nil && routeErr == nil) || len(bf.pluginDirs) > 0 {
			loadedBundle, berr := config.LoadConfigBundleWithPlugins(cfgDir, bf.baseModelsDirs, bf.pluginDirs)
			if berr != nil {
				return berr
			}
			bundle = loadedBundle
		} else {
			dcfg, derr := config.LoadDaemonConfig(cfgPath)
			if derr != nil {
				return derr
			}
			bundle.Daemon = dcfg
		}
	} else {
		if len(bf.pluginDirs) > 0 {
			return errors.New("serve --fixture: --plugin-dir requires --config-dir")
		}
		bundle.Daemon = defaultFixtureDaemonConfig()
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
		b := config.RoleBinding{Engine: "fixture-engine", Model: "fixture-model", DefaultEffort: "medium", BehaviorProfile: "fixture-profile", Vision: true}
		bundle.Routing.Roles = map[config.RoleID]config.RoleBinding{
			config.RoleArchitect:   b,
			config.RoleImplementer: b,
			config.RoleReviewer:    b,
			config.RoleFast:        b,
		}
		if len(bundle.Routing.Models) == 0 {
			vis := true
			bundle.Routing.Models = []config.ModelCatalogEntry{
				{
					Model:           "fixture-model",
					DisplayName:     "Fixture Model",
					Engine:          "fixture-engine",
					BehaviorProfile: "fixture-profile",
					Efforts:         []string{"low", "medium", "high"},
					DefaultEffort:   "medium",
					Vision:          &vis,
				},
			}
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
		ConfigDir:   cfgDir,
		Store:       store,
		Blobs:       blobStore,
		Bus:         bus,
		Flow:        flowEngine,
		StaticFS:    web.StaticFS(),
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
