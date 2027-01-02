package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/ship"
)

func ctlCommands() []cliCommand {
	return []cliCommand{
		{
			Name:    "status",
			Summary: "Query /api/v1/bootstrap from a running daemon",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlStatus(args, stdout)
			},
		},
		{
			Name:    "acp-run",
			Summary: "Run a one-shot ACP turn locally or against a daemon",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlACPRun(args, stdout)
			},
		},
		{
			Name:    "flow",
			Summary: "Manage flow runs (list|run|ack|steer)",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlFlow(args, stdout)
			},
		},
		{
			Name:    "fts",
			Summary: "Rebuild FTS5 indexes",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlFTS(args, stdout)
			},
		},
		{
			Name:    "gc",
			Summary: "Run CAS blob GC, checkpoint GC, and FTS5 rebuild (online or offline)",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlGC(args, stdout)
			},
		},
		{
			Name:    "reflect",
			Summary: "Run contrastive reflection over core.db history via POST /api/v1/ops/reflect",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlReflect(args, stdout)
			},
		},
		{
			Name:    "consolidate",
			Summary: "Run sleep-time learning consolidation via POST /api/v1/ops/consolidate",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlConsolidate(args, stdout)
			},
		},
		{
			Name:    "engine-audit",
			Summary: "Audit engine passthrough capabilities against behavior profiles",
			Run: func(args []string, _ io.Reader, stdout, _ io.Writer) error {
				return ctlEngineAudit(args, stdout)
			},
		},
		{
			Name:    "mcp-stdio",
			Summary: "Proxy MCP stdio framing to daemon Unix IPC socket",
			Run: func(args []string, stdin io.Reader, stdout, _ io.Writer) error {
				return ctlMCPStdio(args, stdin, stdout)
			},
		},
		{
			Name:    "pre-tool-use-hook",
			Summary: "Evaluate PreToolUse hook payload via IPC",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunPreToolUseHook(context.Background(), stdin, stdout, "", "", "", false)
			},
		},
		{
			Name:    "pre-invocation-hook",
			Summary: "Inject mid-turn steer messages before invocation",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunPreInvocationHook(context.Background(), stdin, stdout, "")
			},
		},
		{
			Name:    "post-invocation-hook",
			Summary: "Inject mid-turn steer messages after invocation",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunPostInvocationHook(context.Background(), stdin, stdout, "")
			},
		},
		{
			Name:    "stop-hook",
			Summary: "Continue turn when mid-turn steer messages remain queued",
			Run: func(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
				return acp.RunStopHook(context.Background(), stdin, stdout, "")
			},
		},
	}
}

func cmdCtl(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl requires a subcommand: status, acp-run, flow, fts, gc, reflect, consolidate, engine-audit, mcp-stdio, pre-tool-use-hook, pre-invocation-hook, post-invocation-hook, stop-hook")
	}
	sub := args[0]
	rest := args[1:]
	if sub == "-h" || sub == "--help" || sub == "help" {
		if _, err := fmt.Fprintln(stdout, "Usage: ace-ctl <status|acp-run|flow|fts rebuild|gc|reflect|consolidate|engine-audit|mcp-stdio|pre-tool-use-hook|pre-invocation-hook|post-invocation-hook|stop-hook>"); err != nil {
			return err
		}
		return nil
	}
	found, err := dispatchCommand(ctlCommands(), sub, rest, stdin, stdout, stderr)
	if !found {
		return fmt.Errorf("unknown ctl subcommand %q (stderr hint: see ace-ctl --help)", sub)
	}
	return err
}

func loadAuthTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("auth token file %s is empty", path)
	}
	for i := 0; i < len(tok); i++ {
		b := tok[i]
		if b <= 0x20 || b >= 0x7f || b == '"' || b == ',' || b == ';' || b == '\\' {
			return "", fmt.Errorf("auth token file %s contains invalid RFC 6265 cookie-octet byte 0x%02x", path, b)
		}
	}
	return tok, nil
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func resolveCtlAuthToken(authTokenFile string, explicitAuthToken bool, configDir string, explicitConfigDir bool, pluginDirs []string) (string, error) {
	if explicitAuthToken {
		p := strings.TrimSpace(authTokenFile)
		if p == "" {
			return "", errors.New("--auth-token-file must not be empty")
		}
		return loadAuthTokenFile(p)
	}
	if p := strings.TrimSpace(authTokenFile); p != "" {
		return loadAuthTokenFile(p)
	}
	dir := strings.TrimSpace(configDir)
	if dir == "" {
		return "", nil
	}
	dcfg, err := config.ResolveDaemonConfigWithPlugins(dir, pluginDirs)
	if err != nil {
		if !explicitConfigDir && len(pluginDirs) == 0 && errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if p := strings.TrimSpace(dcfg.AuthTokenFile); p != "" {
		return loadAuthTokenFile(p)
	}
	return "", nil
}

func ctlStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl status", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
	configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory for automatic auth_token_file resolution")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	var pluginDirs stringSliceFlag
	fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
	if err != nil {
		return fmt.Errorf("ctl status: %w", err)
	}
	body, err := doJSONRequest(http.MethodGet, strings.TrimRight(*addr, "/")+"/api/v1/bootstrap", nil, tok)
	if err != nil {
		return fmt.Errorf("ctl status: %w", err)
	}
	if _, err := stdout.Write(append(bytes.TrimRight(body, "\n"), '\n')); err != nil {
		return err
	}
	return nil
}

func ctlFlowCommands() []cliCommand {
	return []cliCommand{
		{
			Name: "list",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow list", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory")
				authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
				var pluginDirs stringSliceFlag
				fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
				if err != nil {
					return err
				}
				raw, err := doJSONRequest(http.MethodGet, strings.TrimRight(*addr, "/")+"/api/v1/flows", nil, tok)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "run",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow run", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory")
				authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
				var pluginDirs stringSliceFlag
				fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
				specFile := fs.String("file", "", "path to flow run JSON specification")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				if strings.TrimSpace(*specFile) == "" {
					return errors.New("ctl flow run requires --file")
				}
				tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
				if err != nil {
					return err
				}
				data, err := os.ReadFile(*specFile)
				if err != nil {
					return err
				}
				var payload any
				if jerr := json.Unmarshal(data, &payload); jerr != nil {
					return jerr
				}
				if m, ok := payload.(map[string]any); ok {
					if _, hasStart := m["start"]; !hasStart {
						m["start"] = true
					}
				}
				raw, err := doJSONRequest(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/flows", payload, tok)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "ack",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow ack", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory")
				authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
				var pluginDirs stringSliceFlag
				fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
				runID := fs.String("run", "", "flow run ID")
				nodeID := fs.String("node", "", "flow node ID")
				if err := fs.Parse(rest); err != nil {
					return err
				}
				if *runID == "" || *nodeID == "" {
					return errors.New("ctl flow ack requires --run and --node")
				}
				tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
				if err != nil {
					return err
				}
				raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/ack", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{}, tok)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
		{
			Name: "steer",
			Run: func(rest []string, _ io.Reader, stdout, _ io.Writer) error {
				fs := flag.NewFlagSet("ctl flow steer", flag.ContinueOnError)
				addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
				configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory")
				authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
				var pluginDirs stringSliceFlag
				fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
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
				tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
				if err != nil {
					return err
				}
				raw, err := doJSONRequest(http.MethodPost, fmt.Sprintf("%s/api/v1/flows/%s/nodes/%s/steer", strings.TrimRight(*addr, "/"), url.PathEscape(*runID), url.PathEscape(*nodeID)), map[string]any{
					"action": *action,
					"text":   *text,
				}, tok)
				if err != nil {
					return err
				}
				_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
				return werr
			},
		},
	}
}

func ctlFlow(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("ctl flow requires a subcommand: run, list, ack, steer")
	}
	found, err := dispatchCommand(ctlFlowCommands(), args[0], args[1:], nil, stdout, io.Discard)
	if !found {
		return fmt.Errorf("unknown ctl flow subcommand %q", args[0])
	}
	return err
}

func ctlFTS(args []string, stdout io.Writer) (retErr error) {
	if len(args) == 0 || args[0] != "rebuild" {
		return errors.New("usage: ace-ctl fts rebuild [--data-dir <dir>]")
	}
	fs := flag.NewFlagSet("ctl fts rebuild", flag.ContinueOnError)
	configDir := fs.String("config-dir", "", "optional config directory")
	dataDir := fs.String("data-dir", "", "optional data directory")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if flagWasSet(fs, "auth-token-file") {
		if strings.TrimSpace(*authTokenFile) == "" {
			return errors.New("ctl fts rebuild: --auth-token-file must not be empty")
		}
		if _, err := loadAuthTokenFile(strings.TrimSpace(*authTokenFile)); err != nil {
			return fmt.Errorf("ctl fts rebuild: %w", err)
		}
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
	dbPath := coreDBPath(resolvedData)
	store, err := db.Open(ctx, dbPath, blobStore)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	if err := store.RebuildFTS(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "FTS5 rebuilt at %s\n", dbPath)
	return err
}

func goCacheDir() string {
	if d := strings.TrimSpace(os.Getenv("GOCACHE")); d != "" {
		if d == "off" {
			return ""
		}
		return d
	}
	if d := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); d != "" {
		return filepath.Join(d, "go-build")
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Join(h, ".cache", "go-build")
	}
	return ""
}

func sameCleanPath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if absA, err := filepath.Abs(a); err == nil {
		a = absA
	}
	if absB, err := filepath.Abs(b); err == nil {
		b = absB
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if evalA, err := filepath.EvalSymlinks(a); err == nil && evalA != "" {
		a = filepath.Clean(evalA)
	}
	if evalB, err := filepath.EvalSymlinks(b); err == nil && evalB != "" {
		b = filepath.Clean(evalB)
	}
	return a == b
}

func ctlGC(args []string, stdout io.Writer) (retErr error) {
	fs := flag.NewFlagSet("ctl gc", flag.ContinueOnError)
	addr := fs.String("addr", "", "optional running daemon HTTP base URL (calls POST /api/v1/ops/gc)")
	configDir := fs.String("config-dir", "", "optional config directory")
	dataDir := fs.String("data-dir", "", "optional data directory (offline mode)")
	runtimeDir := fs.String("runtime-dir", "", "optional runtime directory (offline mode; defaults to resolved daemon runtime_dir)")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	var pluginDirs stringSliceFlag
	fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*addr) != "" {
		cfgDir := strings.TrimSpace(*configDir)
		explicitCfg := flagWasSet(fs, "config-dir")
		if cfgDir == "" {
			cfgDir = defaultConfigDir()
		}
		tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), cfgDir, explicitCfg, pluginDirs)
		if err != nil {
			return fmt.Errorf("ctl gc: %w", err)
		}
		raw, err := doJSONRequest(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/ops/gc", map[string]any{}, tok)
		if err != nil {
			return fmt.Errorf("ctl gc: %w", err)
		}
		_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return werr
	}

	resolvedData := strings.TrimSpace(*dataDir)
	explicitRuntimeDir := strings.TrimSpace(*runtimeDir)
	resolvedRuntime := explicitRuntimeDir
	var dcfg config.DaemonConfig
	cfgLoaded := false
	if strings.TrimSpace(*configDir) != "" {
		loaded, err := config.ResolveDaemonConfigWithPlugins(*configDir, pluginDirs)
		if err != nil {
			if resolvedData == "" {
				return fmt.Errorf("ctl gc: %w", err)
			}
		} else {
			dcfg = loaded
			cfgLoaded = true
			if resolvedData == "" {
				resolvedData = dcfg.DataDir
			}
			if resolvedRuntime == "" {
				resolvedRuntime = strings.TrimSpace(dcfg.RuntimeDir)
			}
		}
	}
	if resolvedData == "" {
		resolvedData = defaultDataDir()
	}
	if resolvedRuntime == "" {
		resolvedRuntime = defaultRuntimeDir()
	}

	// Acquire BOTH leader.lock and <data_dir>/gc.lock BEFORE db.Open or any filesystem
	// scan so offline GC fails closed immediately with zero mutations when a daemon or
	// another offline GC holds either lock.
	leaderLock, err := acp.AcquireLeaderLock(resolvedRuntime)
	if err != nil {
		if errors.Is(err, acp.ErrLeaderLockHeld) {
			return fmt.Errorf("ctl gc: daemon leader lock is held (%s); run online GC with 'ace-ctl gc --addr <addr>': %w", filepath.Join(resolvedRuntime, "leader.lock"), err)
		}
		return fmt.Errorf("ctl gc: acquire leader lock: %w", err)
	}
	defer func() {
		if rerr := leaderLock.Release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	gcLockPath := filepath.Join(resolvedData, "gc.lock")
	gcLock, err := procutil.TryAcquireExclusiveFileLock(gcLockPath)
	if err != nil {
		if errors.Is(err, procutil.ErrFileLocked) {
			return fmt.Errorf("ctl gc: data_dir gc lock is held (%s) by a running daemon or another offline GC; run online GC with 'ace-ctl gc --addr <addr>': %w", gcLockPath, err)
		}
		return fmt.Errorf("ctl gc: acquire gc lock: %w", err)
	}
	defer func() {
		if rerr := gcLock.Release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	// Offline GC may target a data dir different from the configured one, so protected
	// cache-root checks must be evaluated against the effective data/runtime dirs actually in use.
	effCfg := dcfg
	effCfg.DataDir = resolvedData
	effCfg.RuntimeDir = resolvedRuntime
	blobStore, err := blobs.NewStore(filepath.Join(resolvedData, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, coreDBPath(resolvedData), blobStore)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	userSettings, _, uerr := store.LoadUserSettings(ctx)
	if uerr != nil {
		log.Printf("ctl gc: load persisted user settings (using defaults): %v", uerr)
		userSettings = config.DefaultUserSettings()
	}
	now := time.Now()
	nowUnix := now.Unix()
	blobGraceSec := config.EffectiveBlobGCGraceSec(userSettings)
	cacheRetention := time.Duration(config.EffectiveCacheRetentionSec(userSettings)) * time.Second

	blobsDeleted, err := store.GCUnreferencedBlobs(ctx, nowUnix, blobGraceSec)
	if err != nil {
		return err
	}
	staleUploadsDeleted, serr := blobStore.SweepStaleUploads(blobs.DefaultStaleUploadMaxAge, now)
	if serr != nil && !errors.Is(serr, os.ErrNotExist) {
		log.Printf("ctl gc: sweep stale uploads: %v", serr)
	}
	orphanBlobsDeleted, orphanBlobsBytes, oerr := store.GCOrphanedBlobFiles(ctx, nowUnix, blobGraceSec)
	if oerr != nil {
		log.Printf("ctl gc: gc orphaned blob files: %v", oerr)
	}
	if err := store.RebuildFTS(ctx); err != nil {
		return err
	}
	outboxRetentionSec := blobGraceSec
	if outboxRetentionSec < 7*86400 {
		outboxRetentionSec = 7 * 86400
	}
	outboxPruned, perr := store.PruneResolvedOutbox(ctx, nowUnix-outboxRetentionSec)
	if perr != nil {
		log.Printf("ctl gc: prune resolved outbox: %v", perr)
	}
	var gocachePrunedFiles int
	var gocachePrunedBytes int64
	cacheDir := goCacheDir()
	if cacheDir != "" {
		pf, pb, gerr := procutil.PruneGoBuildCache(cacheDir, cacheRetention, now)
		if gerr != nil && !errors.Is(gerr, os.ErrNotExist) {
			log.Printf("ctl gc: prune go build cache %s: %v", cacheDir, gerr)
		}
		gocachePrunedFiles = pf
		gocachePrunedBytes = pb
	}
	var cachePrunedFiles int
	var cachePrunedBytes int64
	seenCache := make(map[string]bool)
	if cacheDir != "" {
		seenCache[filepath.Clean(cacheDir)] = true
	}
	for _, rawDir := range dcfg.CachePruneDirs {
		expanded := procutil.ExpandHomePath(rawDir)
		if expanded == "" || seenCache[expanded] || procutil.IsUnsafeCachePruneRoot(expanded) {
			continue
		}
		if isProtected, reason := config.IsProtectedCachePrunePath(&effCfg, expanded); isProtected {
			log.Printf("ctl gc: skip protected cache prune dir %s (%s)", expanded, reason)
			continue
		}
		seenCache[expanded] = true
		pf, pb, cerr := procutil.PruneCacheDir(expanded, cacheRetention, now)
		if cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
			log.Printf("ctl gc: prune cache dir %s: %v", expanded, cerr)
		}
		cachePrunedFiles += pf
		cachePrunedBytes += pb
	}
	var orphanDirsPruned int
	var orphanDirsBytes int64
	if liveIDs, lerr := store.ListLiveSessionIDs(ctx); lerr == nil {
		liveNames := make(map[string]bool, len(liveIDs)*2)
		for sid := range liveIDs {
			liveNames[sid] = true
			liveNames[acp.SanitizeSessionID(sid)] = true
		}
		if n, b, rerr := procutil.PruneOrphanSubdirs(filepath.Join(resolvedData, "scratch"), liveNames, cacheRetention, now); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			log.Printf("ctl gc: prune orphan scratch dirs: %v", rerr)
		} else {
			orphanDirsPruned += n
			orphanDirsBytes += b
		}
		if explicitRuntimeDir != "" || strings.TrimSpace(dcfg.RuntimeDir) != "" {
			// Always prune the exact resolvedRuntime for which leader.lock was acquired
			// (explicitRuntimeDir takes precedence over dcfg.RuntimeDir, never the reverse)
			// so an unlocked live daemon's runtime dir can never be pruned.
			for _, sub := range []string{"add-dirs", "ephemeral"} {
				if n, b, rerr := procutil.PruneOrphanSubdirs(filepath.Join(resolvedRuntime, sub), liveNames, cacheRetention, now); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					log.Printf("ctl gc: prune orphan runtime %s dirs: %v", sub, rerr)
				} else {
					orphanDirsPruned += n
					orphanDirsBytes += b
				}
			}
		}
	}
	projRoots := make(map[string]string)
	if rows, qerr := store.Reader().QueryContext(ctx, `SELECT id, root_path FROM projects;`); qerr == nil {
		for rows.Next() {
			var pid, rp string
			if serr := rows.Scan(&pid, &rp); serr == nil && strings.TrimSpace(pid) != "" && strings.TrimSpace(rp) != "" {
				projRoots[strings.TrimSpace(pid)] = strings.TrimSpace(rp)
			}
		}
		if cerr := rows.Close(); cerr != nil {
			log.Printf("ctl gc: close project roots rows: %v", cerr)
		}
	}
	var liveWTs []string
	if wts, werr := store.ListLiveWorktreePaths(ctx); werr == nil {
		liveWTs = wts
		flowScratchRoot := filepath.Join(resolvedData, "worktrees", "_scratch")
		cleanFlowScratch := filepath.Clean(flowScratchRoot)
		liveFlowScratch := make(map[string]bool)
		for _, wt := range liveWTs {
			cleanWT := filepath.Clean(wt)
			if strings.HasPrefix(cleanWT, cleanFlowScratch+string(filepath.Separator)) {
				rel, rerr := filepath.Rel(cleanFlowScratch, cleanWT)
				if rerr == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
					first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
					if first != "" {
						liveFlowScratch[first] = true
					}
				}
			}
		}
		if n, b, rerr := procutil.PruneOrphanSubdirs(flowScratchRoot, liveFlowScratch, cacheRetention, now); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			log.Printf("ctl gc: prune orphan flow scratch dirs: %v", rerr)
		} else {
			orphanDirsPruned += n
			orphanDirsBytes += b
		}
		if n, b, werr := server.PruneOrphanManagedWorktrees(ctx, filepath.Join(resolvedData, "worktrees"), liveWTs, projRoots, cacheRetention, now); werr != nil && !errors.Is(werr, os.ErrNotExist) {
			log.Printf("ctl gc: prune orphan managed worktrees: %v", werr)
		} else {
			orphanDirsPruned += n
			orphanDirsBytes += b
		}
	}

	checkpointsPruned := 0
	cpRetentionSec := config.EffectiveCheckpointRetentionSec(userSettings, dcfg.Ship)
	activeRefs := make(map[string]struct{})
	// Fail closed on any checkpoints read error: never sweep orphan Git checkpoint refs
	// with an empty or partial activeRefs set, which could destroy active checkpoints.
	cpRows, qerr := store.Reader().QueryContext(ctx, `SELECT session_id, turn_seq FROM checkpoints;`)
	if qerr != nil {
		log.Printf("ctl gc: query active checkpoints: %v", qerr)
		return fmt.Errorf("ctl gc: query active checkpoints: %w", qerr)
	}
	for cpRows.Next() {
		var sid string
		var turnSeq int
		if serr := cpRows.Scan(&sid, &turnSeq); serr != nil {
			cerr := cpRows.Close()
			scanErr := errors.Join(serr, cerr)
			log.Printf("ctl gc: scan active checkpoints: %v", scanErr)
			return fmt.Errorf("ctl gc: scan active checkpoints: %w", scanErr)
		}
		if strings.TrimSpace(sid) != "" {
			activeRefs[ship.CheckpointRefName(sid, turnSeq)] = struct{}{}
		}
	}
	if rerr := cpRows.Err(); rerr != nil {
		cerr := cpRows.Close()
		iterErr := errors.Join(rerr, cerr)
		log.Printf("ctl gc: iterate active checkpoints: %v", iterErr)
		return fmt.Errorf("ctl gc: iterate active checkpoints: %w", iterErr)
	}
	if cerr := cpRows.Close(); cerr != nil {
		log.Printf("ctl gc: close active checkpoints: %v", cerr)
		return fmt.Errorf("ctl gc: close active checkpoints: %w", cerr)
	}
	cpMgr := ship.NewCheckpointManager(store, resolvedRuntime, ship.WithRetention(dcfg.Ship.CheckpointMaxTurns, dcfg.Ship.CheckpointRetentionDays))
	seenCommonDirs := make(map[string]bool)
	sweepOrphanRefs := func(rawDir string) {
		cand := strings.TrimSpace(rawDir)
		if cand == "" {
			return
		}
		st, stErr := os.Stat(cand)
		if stErr != nil || !st.IsDir() {
			return
		}
		commonDir, rerr := gitlock.ResolveGitCommonDir(ctx, cand)
		if rerr != nil || strings.TrimSpace(commonDir) == "" {
			return
		}
		canon := filepath.Clean(commonDir)
		if eval, eerr := filepath.EvalSymlinks(canon); eerr == nil && eval != "" {
			canon = filepath.Clean(eval)
		}
		if seenCommonDirs[canon] {
			return
		}
		seenCommonDirs[canon] = true
		pruned, gerr := cpMgr.GCOrphanRefs(ctx, cand, activeRefs, cpRetentionSec)
		if gerr != nil {
			log.Printf("ctl gc: gc orphan checkpoint refs in %s: %v", cand, gerr)
			return
		}
		checkpointsPruned += len(pruned)
	}
	for _, rp := range projRoots {
		sweepOrphanRefs(rp)
	}
	// Only sweep dcfg.Projects when --data-dir matches dcfg.DataDir so a cross-data-dir
	// override never sweeps another daemon's repos against the wrong DB's activeRefs.
	cfgDataDir := strings.TrimSpace(dcfg.DataDir)
	if cfgLoaded && cfgDataDir == "" {
		cfgDataDir = defaultDataDir()
	}
	if cfgLoaded && sameCleanPath(resolvedData, cfgDataDir) {
		for _, pc := range dcfg.Projects {
			sweepOrphanRefs(pc.RootPath)
		}
	}
	for _, wt := range liveWTs {
		sweepOrphanRefs(wt)
	}
	if werr := store.CheckpointWAL(ctx); werr != nil {
		log.Printf("ctl gc: wal checkpoint: %v", werr)
	}
	out, merr := json.Marshal(map[string]any{
		"blobs_deleted":         blobsDeleted,
		"stale_uploads_deleted": staleUploadsDeleted,
		"orphan_blobs_deleted":  orphanBlobsDeleted,
		"orphan_blobs_bytes":    orphanBlobsBytes,
		"checkpoints_pruned":    checkpointsPruned,
		"fts_rebuilt":           true,
		"outbox_pruned":         outboxPruned,
		"gocache_pruned_files":  gocachePrunedFiles,
		"gocache_pruned_bytes":  gocachePrunedBytes,
		"cache_pruned_files":    cachePrunedFiles,
		"cache_pruned_bytes":    cachePrunedBytes,
		"orphan_dirs_pruned":    orphanDirsPruned,
		"orphan_dirs_bytes":     orphanDirsBytes,
	})
	if merr != nil {
		return merr
	}
	_, werr := stdout.Write(append(out, '\n'))
	return werr
}

func ctlReflect(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl reflect", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
	configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory for automatic auth_token_file resolution")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	var pluginDirs stringSliceFlag
	fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
	projectID := fs.String("project", "", "optional project ID filter")
	sessionID := fs.String("session", "", "optional session ID filter")
	limit := fs.Int("limit", 0, "optional maximum number of proposals to capture")
	timeout := fs.Duration("timeout", 0, "optional HTTP request timeout for reflect (0 disables client timeout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *limit < 0 {
		return errors.New("ctl reflect: --limit must be >= 0")
	}
	if *timeout < 0 {
		return errors.New("ctl reflect: --timeout must be >= 0")
	}
	tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
	if err != nil {
		return fmt.Errorf("ctl reflect: %w", err)
	}
	payload := map[string]any{}
	if pid := strings.TrimSpace(*projectID); pid != "" {
		payload["project_id"] = pid
	}
	if sid := strings.TrimSpace(*sessionID); sid != "" {
		payload["session_id"] = sid
	}
	if *limit > 0 {
		payload["limit"] = *limit
	}
	raw, err := doJSONRequestWithTimeout(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/ops/reflect", payload, tok, *timeout)
	if err != nil {
		return fmt.Errorf("ctl reflect: %w", err)
	}
	var pretty bytes.Buffer
	if ierr := json.Indent(&pretty, bytes.TrimSpace(raw), "", "  "); ierr == nil {
		pretty.WriteByte('\n')
		_, werr := stdout.Write(pretty.Bytes())
		return werr
	}
	_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
	return werr
}

func ctlConsolidate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl consolidate", flag.ContinueOnError)
	addr := fs.String("addr", "http://127.0.0.1:8790", "ace-lab HTTP base URL")
	configDir := fs.String("config-dir", defaultConfigDir(), "optional config directory for automatic auth_token_file resolution")
	authTokenFile := fs.String("auth-token-file", "", "optional path to auth token file")
	var pluginDirs stringSliceFlag
	fs.Var(&pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
	projectID := fs.String("project", "", "optional project ID filter")
	dryRun := fs.Bool("dry-run", false, "preview consolidation without disk, DB, or ACP mutations")
	async := fs.Bool("async", false, "start consolidation asynchronously in daemon background and return immediately")
	timeout := fs.Duration("timeout", 1800*time.Second, "HTTP request timeout for consolidation")
	maxBatches := fs.Int("max-batches", 0, "optional maximum number of adjudication batches (0 uses server default of 5; max 20)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("ctl consolidate: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *async && *dryRun {
		return errors.New("ctl consolidate: --async cannot be combined with --dry-run")
	}
	if *timeout <= 0 {
		return errors.New("ctl consolidate: --timeout must be > 0")
	}
	if *maxBatches < 0 || *maxBatches > 20 {
		return errors.New("ctl consolidate: --max-batches must be between 0 and 20")
	}
	tok, err := resolveCtlAuthToken(*authTokenFile, flagWasSet(fs, "auth-token-file"), *configDir, flagWasSet(fs, "config-dir"), pluginDirs)
	if err != nil {
		return fmt.Errorf("ctl consolidate: %w", err)
	}
	payload := map[string]any{
		"project_id": strings.TrimSpace(*projectID),
		"dry_run":    *dryRun,
	}
	if *async {
		payload["async"] = true
	}
	if *maxBatches > 0 {
		payload["max_batches"] = *maxBatches
	}
	raw, err := doJSONRequestWithTimeout(http.MethodPost, strings.TrimRight(*addr, "/")+"/api/v1/ops/consolidate", payload, tok, *timeout)
	if err != nil {
		return fmt.Errorf("ctl consolidate: %w", err)
	}
	var pretty bytes.Buffer
	if ierr := json.Indent(&pretty, bytes.TrimSpace(raw), "", "  "); ierr == nil {
		pretty.WriteByte('\n')
		_, werr := stdout.Write(pretty.Bytes())
		return werr
	}
	_, werr := stdout.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
	return werr
}

func ctlEngineAudit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("ctl engine-audit", flag.ContinueOnError)
	var bf bundleFlags
	bf.register(fs, defaultConfigDir())
	if err := fs.Parse(args); err != nil {
		return err
	}
	bundle, err := bf.load()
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
	if _, err = stdout.Write(append(data, '\n')); err != nil {
		return err
	}
	var failed []string
	for name, rep := range reports {
		if !rep.Passed {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return fmt.Errorf("engine-audit failed for: %s", strings.Join(failed, ", "))
	}
	return nil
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

func doJSONRequest(method, rawURL string, payload any, authToken string) ([]byte, error) {
	return doJSONRequestWithTimeout(method, rawURL, payload, authToken, 10*time.Second)
}

func doJSONRequestWithTimeout(method, rawURL string, payload any, authToken string, timeout time.Duration) ([]byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authToken != "" {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	client := &http.Client{Timeout: timeout}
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
