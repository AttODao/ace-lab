package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/flow"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/knowledge"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/AttODao/ace-lab/internal/server"
	"github.com/AttODao/ace-lab/internal/ship"
	"github.com/AttODao/ace-lab/internal/swarm"
)

type dbQuotaUsageAdapter struct {
	store *db.Store
}

var _ quota.UsageStore = (*dbQuotaUsageAdapter)(nil)

func (a *dbQuotaUsageAdapter) AddHourlyUsage(ctx context.Context, bucket string, hourUnix int64, delta quota.DetailedUsage, nowUnix int64) error {
	if a == nil || a.store == nil {
		return errors.New("daemon: nil db store for quota usage write")
	}
	return a.store.AddQuotaUsageHourly(ctx, bucket, hourUnix, db.QuotaUsageTotals{
		Requests:            delta.Requests,
		UncachedInputTokens: delta.UncachedInputTokens,
		CachedInputTokens:   delta.CachedInputTokens,
		OutputTokens:        delta.OutputTokens,
		ReasoningTokens:     delta.ReasoningTokens,
		EstimatedUSD:        delta.EstimatedUSD,
	}, nowUnix)
}

func (a *dbQuotaUsageAdapter) QueryUsageWindow(ctx context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (quota.DetailedUsage, error) {
	if a == nil || a.store == nil {
		return quota.DetailedUsage{}, errors.New("daemon: nil db store for quota usage query")
	}
	totals, err := a.store.QueryQuotaUsageWindow(ctx, bucket, sinceHourUnix, untilHourUnix)
	if err != nil {
		return quota.DetailedUsage{}, err
	}
	return quota.DetailedUsage{
		Requests:            totals.Requests,
		UncachedInputTokens: totals.UncachedInputTokens,
		CachedInputTokens:   totals.CachedInputTokens,
		OutputTokens:        totals.OutputTokens,
		ReasoningTokens:     totals.ReasoningTokens,
		EstimatedUSD:        totals.EstimatedUSD,
	}, nil
}

type executionStack struct {
	configDir     string
	broker        *policy.Broker
	quotaGuard    quota.Guard
	execRouter    *gate.ExecutionRouter
	mcpSrv        *mcp.Server
	acpMgr        *acp.WorkerManager
	sentinelProxy *procutil.SentinelProxy
}

func (s *executionStack) Close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.mcpSrv != nil {
		err = errors.Join(err, s.mcpSrv.Close())
	}
	if s.sentinelProxy != nil {
		err = errors.Join(err, s.sentinelProxy.Close())
	}
	return err
}

// buildLSPServerSpecs converts operator-managed ProjectConfig.LSP entries (from daemon
// config.toml) into deterministic project-scoped mcp.LSPServerSpec slices.
// Untrusted repository-local <project>/.ace/project.toml [lsp.*] entries are NEVER executed;
// if present they are ignored with a security warning.
func buildLSPServerSpecs(bundle config.Bundle) []mcp.LSPServerSpec {
	projects := append([]config.ProjectConfig(nil), bundle.Daemon.Projects...)
	sort.Slice(projects, func(i, j int) bool {
		return projects[i].ID < projects[j].ID
	})
	var specs []mcp.LSPServerSpec
	for _, p := range projects {
		projectID := strings.TrimSpace(p.ID)
		if projectID == "" {
			continue
		}
		if len(p.LSP) > 0 {
			names := make([]string, 0, len(p.LSP))
			for name := range p.LSP {
				names = append(names, name)
			}
			sort.Strings(names)
			seenInProject := make(map[string]bool, len(names))
			for _, name := range names {
				trimmed := strings.TrimSpace(name)
				if trimmed == "" || seenInProject[trimmed] {
					continue
				}
				cfg := p.LSP[name]
				if len(cfg.Command) == 0 || len(cfg.Extensions) == 0 {
					continue
				}
				seenInProject[trimmed] = true
				specs = append(specs, mcp.LSPServerSpec{
					ProjectID:   projectID,
					Name:        trimmed,
					Command:     append([]string(nil), cfg.Command...),
					Extensions:  append([]string(nil), cfg.Extensions...),
					IdleTimeout: time.Duration(cfg.IdleTimeoutS) * time.Second,
					DiagTimeout: time.Duration(cfg.DiagTimeoutMS) * time.Millisecond,
				})
			}
		}
		root := strings.TrimSpace(p.RootPath)
		if root == "" {
			continue
		}
		repoCfgPath := filepath.Join(root, ".ace", "project.toml")
		if rcfg, err := config.LoadProjectRepoConfig(repoCfgPath); err == nil && len(rcfg.LSP) > 0 {
			log.Printf("daemon: ignoring untrusted repo-local [lsp] entries in %s for project %q; configure [projects.lsp] in daemon config.toml instead", repoCfgPath, projectID)
		}
	}
	return specs
}

// newDaemonWorktreeIncludeProvider returns a policy.CheckPathAccess-backed WorktreeIncludeProvider
// shared by FlowEngine.allocateNodeWorktree and server session promotion (ship.PreparePromotedWorktreeWithOptions).
func newDaemonWorktreeIncludeProvider(bundle config.Bundle, broker *policy.Broker) flow.WorktreeIncludeProvider {
	projByID := make(map[string]config.ProjectConfig, len(bundle.Daemon.Projects))
	projByRoot := make(map[string]config.ProjectConfig, len(bundle.Daemon.Projects))
	for _, p := range bundle.Daemon.Projects {
		if id := strings.TrimSpace(p.ID); id != "" {
			projByID[id] = p
		}
		if norm, ok := normalizeRepoPath(p.RootPath); ok {
			projByRoot[norm] = p
		}
	}
	return func(projectID, repoPath, worktreePath string) (*ship.WorktreeIncludeOptions, error) {
		if broker == nil {
			return nil, errors.New("worktreeinclude: nil policy broker")
		}
		var rawExtra []string
		if p, ok := projByID[strings.TrimSpace(projectID)]; ok {
			rawExtra = append(rawExtra, p.WorktreeInclude...)
		} else if norm, ok := normalizeRepoPath(repoPath); ok {
			if p, rok := projByRoot[norm]; rok {
				rawExtra = append(rawExtra, p.WorktreeInclude...)
			}
		}
		if strings.TrimSpace(repoPath) != "" {
			repoCfgPath := filepath.Join(repoPath, ".ace", "project.toml")
			if _, serr := os.Lstat(repoCfgPath); serr == nil {
				rcfg, rerr := config.LoadProjectRepoConfig(repoCfgPath)
				if rerr != nil {
					return nil, fmt.Errorf("worktreeinclude: load %s: %w", repoCfgPath, rerr)
				}
				rawExtra = append(rawExtra, rcfg.WorktreeInclude...)
			}
		}
		seen := make(map[string]bool, len(rawExtra))
		extra := make([]string, 0, len(rawExtra))
		for _, pat := range rawExtra {
			if pat == "" || seen[pat] {
				continue
			}
			seen[pat] = true
			extra = append(extra, pat)
		}
		pid := strings.TrimSpace(projectID)
		if pid == "" {
			pid = "_worktree"
		}
		auth := func(rawPath string) error {
			absWT, err := broker.ResolveCanonicalPath("", worktreePath)
			if err != nil {
				return err
			}
			absRepo, err := broker.ResolveCanonicalPath("", repoPath)
			if err != nil {
				return err
			}
			pctx := policy.SessionContext{
				PrimaryProjectID:   &pid,
				Mode:               "act",
				WorktreePath:       absWT,
				LinkedProjectPaths: []string{absRepo},
			}
			canonCand, err := broker.ResolveCanonicalPath(absWT, rawPath)
			if err != nil {
				return err
			}
			if canonCand == absWT || strings.HasPrefix(canonCand, absWT+string(filepath.Separator)) {
				return broker.CheckPathAccess(pctx, rawPath, policy.AccessWrite)
			}
			if canonCand == absRepo || strings.HasPrefix(canonCand, absRepo+string(filepath.Separator)) {
				return broker.CheckPathAccess(pctx, rawPath, policy.AccessRead)
			}
			return broker.CheckPathAccess(pctx, rawPath, policy.AccessWrite)
		}
		return &ship.WorktreeIncludeOptions{
			ExtraPatterns: extra,
			Authorizer:    auth,
		}, nil
	}
}

func buildDefaultSandboxPolicy(bundle config.Bundle, configDir string, protectedPaths []string) *procutil.SandboxPolicy {
	sbCfg := bundle.Daemon.Execution.Sandbox
	mode := procutil.SandboxMode(sbCfg.EffectiveMode())
	if mode == "" || mode == procutil.SandboxModeOff {
		return nil
	}
	extraDenied := make([]string, 0, len(protectedPaths)+len(sbCfg.DeniedReadPaths)+len(sbCfg.CredentialMasks)+5)
	if dataDir := strings.TrimSpace(bundle.Daemon.DataDir); dataDir != "" {
		extraDenied = append(extraDenied,
			filepath.Join(dataDir, "db"),
			filepath.Join(dataDir, "blobs"),
			filepath.Join(dataDir, "credentials"),
		)
	}
	if cfgDir := strings.TrimSpace(configDir); cfgDir != "" {
		extraDenied = append(extraDenied, cfgDir)
	}
	if kDir := strings.TrimSpace(bundle.Daemon.KnowledgeDir); kDir != "" {
		extraDenied = append(extraDenied, kDir)
	}
	for _, cm := range sbCfg.CredentialMasks {
		if sf := strings.TrimSpace(cm.SecretFile); sf != "" {
			extraDenied = append(extraDenied, sf)
		}
	}
	extraDenied = append(extraDenied, bundle.Daemon.InboundWebhookSecretFiles()...)
	extraDenied = append(extraDenied, protectedPaths...)
	extraDenied = append(extraDenied, sbCfg.DeniedReadPaths...)
	trampExe, err := os.Executable()
	if err != nil {
		trampExe = ""
	}
	var scratchDir string
	if rtDir := strings.TrimSpace(bundle.Daemon.RuntimeDir); rtDir != "" {
		scratchDir = filepath.Join(rtDir, "scratch")
	}
	return &procutil.SandboxPolicy{
		Mode:               mode,
		Backend:            procutil.SandboxBackend(sbCfg.EffectiveBackend()),
		ScratchDir:         scratchDir,
		DeniedReadPaths:    procutil.DefaultDeniedHostReadPaths("", extraDenied),
		AllowNetwork:       sbCfg.EffectiveAllowNetwork(),
		FailIfUnavailable:  sbCfg.EffectiveFailIfUnavailable(),
		TrampolineExe:      trampExe,
		TrampolineArg:      "__sandbox-exec",
		SentinelUnixSocket: strings.TrimSpace(sbCfg.SentinelUnixSocket),
	}
}

func buildExecutionStack(bundle config.Bundle, configDir string, store *db.Store, blobStore *blobs.Store, bus *notify.EventBus, extraMCPOpts ...mcp.Option) (*executionStack, error) {
	var protectedPaths []string
	if dataDir := strings.TrimSpace(bundle.Daemon.DataDir); dataDir != "" {
		protectedPaths = append(protectedPaths, filepath.Join(dataDir, "credentials"))
	}
	if tokFile := strings.TrimSpace(bundle.Daemon.AuthTokenFile); tokFile != "" {
		protectedPaths = append(protectedPaths, tokFile)
	}
	protectedPaths = append(protectedPaths, bundle.Daemon.InboundWebhookSecretFiles()...)
	if vapidKey := strings.TrimSpace(bundle.Daemon.Notifications.WebPushVAPIDPrivateKeyFile); vapidKey != "" {
		protectedPaths = append(protectedPaths, vapidKey)
	}
	for _, wh := range bundle.Daemon.Notifications.Webhooks {
		if hmacSecret := strings.TrimSpace(wh.HMACSecretFile); hmacSecret != "" {
			protectedPaths = append(protectedPaths, hmacSecret)
		}
	}
	for _, cm := range bundle.Daemon.Execution.Sandbox.CredentialMasks {
		if sf := strings.TrimSpace(cm.SecretFile); sf != "" {
			protectedPaths = append(protectedPaths, sf)
		}
	}
	engineIDs := make([]string, 0, len(bundle.Engines.Engines))
	for id := range bundle.Engines.Engines {
		engineIDs = append(engineIDs, id)
	}
	sort.Strings(engineIDs)
	for _, id := range engineIDs {
		if keyFile := strings.TrimSpace(bundle.Engines.Engines[id].APIKeyFile); keyFile != "" {
			protectedPaths = append(protectedPaths, keyFile)
		}
	}
	broker := policy.NewBroker(&bundle.Daemon, policy.WithConfigDir(configDir), policy.WithProtectedPaths(protectedPaths...))
	var qg quota.Guard
	if len(bundle.Daemon.Quota.Buckets) > 0 {
		var usageStore quota.UsageStore
		if store != nil {
			usageStore = &dbQuotaUsageAdapter{store: store}
		}
		qg = quota.NewCompositeGuard(
			bundle.Daemon.Quota,
			bundle.Engines,
			usageStore,
			quota.WithCompositeClock(config.RealClock{}),
		)
	} else {
		qg = quota.NewGuardFromConfig(bundle.Daemon.Quota, bundle.Engines, config.RealClock{})
	}

	defaultSandbox := buildDefaultSandboxPolicy(bundle, configDir, protectedPaths)
	if defaultSandbox != nil && defaultSandbox.Mode != procutil.SandboxModeOff && strings.TrimSpace(defaultSandbox.ScratchDir) != "" {
		if err := os.MkdirAll(defaultSandbox.ScratchDir, 0o700); err != nil {
			return nil, fmt.Errorf("daemon: create sandbox scratch dir %q: %w", defaultSandbox.ScratchDir, err)
		}
	}
	var sentinelProxy *procutil.SentinelProxy
	if defaultSandbox != nil && len(bundle.Daemon.Execution.Sandbox.CredentialMasks) > 0 {
		sp, serr := gate.StartSentinelProxyFromConfig(bundle.Daemon.Execution.Sandbox)
		if serr != nil {
			return nil, fmt.Errorf("daemon: start sandbox sentinel proxy: %w", serr)
		}
		sentinelProxy = sp
		defaultSandbox.SentinelEnv = sentinelProxy.ChildEnvMap()
	}
	cleanupSentinel := func() error {
		if sentinelProxy == nil {
			return nil
		}
		return sentinelProxy.Close()
	}

	var localOpts []gate.LocalOption
	if store != nil {
		localOpts = append(localOpts, gate.WithLocalStore(store))
	}
	if bus != nil {
		localOpts = append(localOpts, gate.WithLocalEventBus(bus))
	}
	if defaultSandbox != nil {
		localOpts = append(localOpts, gate.WithLocalSandbox(defaultSandbox))
	}
	if sentinelProxy != nil {
		localOpts = append(localOpts, gate.WithLocalSentinelProxy(sentinelProxy))
	}
	localExec := gate.NewLocalExecutor(bundle.Daemon.Execution, localOpts...)
	execRouter := &gate.ExecutionRouter{
		Local:               localExec,
		AutoOffloadPatterns: bundle.Daemon.Execution.EffectiveAutoOffloadPatterns(),
	}
	if strings.TrimSpace(bundle.Daemon.Execution.OffloadBrokerURL) != "" {
		execRouter.Offload = gate.NewHttpOffloadBroker(bundle.Daemon.Execution, gate.WithOffloadLocalFallback(localExec))
	}

	skillHitHook := newDaemonSkillHitHook(store)

	mcpOpts := []mcp.Option{
		mcp.WithExecSubmitter(&mcpExecAdapter{backend: execRouter, store: store}),
		mcp.WithAutoOffload(execRouter.Offload != nil, bundle.Daemon.Execution.EffectiveAutoOffloadPatterns()),
		mcp.WithKnowledgeOptions(knowledge.LinterOptionsFromConfig(&bundle.Daemon, nil)),
		mcp.WithKnowledgeDir(bundle.Daemon.KnowledgeDir),
		mcp.WithVendorSkillsDir(bundle.Daemon.VendorSkillsDir),
		// ace_web_search / ace_web_fetch stay unlisted until web_search.endpoint is set.
		mcp.WithWebSearchConfig(bundle.Daemon.WebSearch),
	}
	if defaultSandbox != nil {
		mcpOpts = append(mcpOpts, mcp.WithSandboxPolicy(defaultSandbox))
	}
	if skillHitHook != nil {
		mcpOpts = append(mcpOpts, mcp.WithSkillHitHook(skillHitHook))
	}
	if bus != nil {
		mcpOpts = append(mcpOpts, mcp.WithEventPublisher(&mcpEventAdapter{bus: bus}))
	}
	if lspSpecs := buildLSPServerSpecs(bundle); len(lspSpecs) > 0 {
		mcpOpts = append(mcpOpts, mcp.WithLSPServers(lspSpecs))
	}
	mcpOpts = append(mcpOpts, extraMCPOpts...)
	mcpSrv := mcp.NewServer(store, blobStore, broker, mcpOpts...)

	var mws []acp.Middleware
	for _, spec := range bundle.Daemon.Middleware {
		mw, merr := acp.NewMiddlewareFromSpec(spec)
		if merr != nil {
			if cerr := cleanupSentinel(); cerr != nil {
				return nil, errors.Join(merr, cerr)
			}
			return nil, merr
		}
		mws = append(mws, mw)
	}
	acpOpts := []acp.ManagerOption{
		acp.WithStore(store),
		acp.WithBlobStore(blobStore),
		acp.WithQuotaGuard(qg),
		acp.WithQuotaWaitConfig(bundle.Daemon.Quota),
		acp.WithQuotaWaitCallback(newDaemonQuotaWaitCallback(store)),
		acp.WithToolLister(mcpSrv.ListTools),
		acp.WithInProcessToolCaller(mcpSrv.CallToolInProcess),
		acp.WithToolVisibilityLister(mcpSrv.ListToolsForContext),
		acp.WithPlanRecorder(mcpSrv.RecordPlan),
		acp.WithKnowledgeDirs(bundle.Daemon.KnowledgeDir, bundle.Daemon.VendorSkillsDir),
		acp.WithMiddlewareChain(acp.NewMiddlewareChain(mws...)),
		acp.WithStopVerifyNudgeEnabled(bundle.Daemon.Learning.StopVerifyNudgeEnabled),
		// A configured web_search backend steers native search_web to MCP ace_web_search.
		acp.WithDenyNativeWebSearch(bundle.Daemon.WebSearch.EffectiveDenyNativeSearch()),
		acp.WithManagerLimits(
			bundle.Daemon.MaxWarmWorkers,
			time.Duration(bundle.Daemon.IdleTTLSec)*time.Second,
			0,
			0, 0,
		),
	}
	if dataDir := strings.TrimSpace(bundle.Daemon.DataDir); dataDir != "" {
		acpOpts = append(acpOpts, acp.WithManagedCredentialsDir(filepath.Join(dataDir, "credentials")))
	}
	if bundle.Daemon.MaxConcurrentSubprocesses > 0 {
		acpOpts = append(acpOpts, acp.WithMaxConcurrentSubprocesses(bundle.Daemon.MaxConcurrentSubprocesses))
	}
	if skillHitHook != nil {
		acpOpts = append(acpOpts, acp.WithSkillHitHook(skillHitHook))
	}
	if bus != nil {
		acpOpts = append(acpOpts, acp.WithEventBus(bus))
	}
	acpMgr := acp.NewWorkerManager(acpOpts...)
	mcpSrv.SetActivityHook(acpMgr.TouchSession)

	return &executionStack{
		configDir:     configDir,
		broker:        broker,
		quotaGuard:    qg,
		execRouter:    execRouter,
		mcpSrv:        mcpSrv,
		acpMgr:        acpMgr,
		sentinelProxy: sentinelProxy,
	}, nil
}

func newDaemonSkillHitHook(store *db.Store) func(ctx context.Context, sessionID, projectID, skillSlug string) {
	if store == nil {
		return nil
	}
	return func(ctx context.Context, _ string, projectID, skillSlug string) {
		slug := strings.TrimSpace(skillSlug)
		if slug == "" {
			return
		}
		itemID := slug
		if !strings.HasPrefix(itemID, "skill:") {
			itemID = "skill:" + slug
		}
		baseCtx := ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		hookCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), 2*time.Second)
		defer cancel()

		item, gerr := store.GetKnowledgeItem(hookCtx, itemID)
		if gerr != nil {
			if !errors.Is(gerr, db.ErrKnowledgeItemNotFound) && !errors.Is(gerr, context.Canceled) && !errors.Is(gerr, context.DeadlineExceeded) {
				log.Printf("daemon: lookup skill knowledge_item %s: %v", itemID, gerr)
			}
			return
		}
		scope := strings.TrimSpace(item.Scope)
		if scope == "" {
			if pid := strings.TrimSpace(projectID); pid != "" {
				scope = "project:" + pid
			} else {
				scope = "global"
			}
		}
		curEpoch, eerr := store.GetActivityEpoch(hookCtx, scope)
		if eerr != nil {
			if !errors.Is(eerr, context.Canceled) && !errors.Is(eerr, context.DeadlineExceeded) {
				log.Printf("daemon: get activity epoch for skill %s (%s): %v", itemID, scope, eerr)
			}
			curEpoch = 0
		}
		nowUnix := time.Now().Unix()
		if uerr := store.RecordKnowledgeItemUsage(hookCtx, itemID, curEpoch, false, false, true, false, false, nowUnix); uerr != nil {
			if !errors.Is(uerr, db.ErrKnowledgeItemNotFound) && !errors.Is(uerr, context.Canceled) && !errors.Is(uerr, context.DeadlineExceeded) {
				log.Printf("daemon: record skill hit usage %s: %v", itemID, uerr)
			}
		}
	}
}

var errMissingReviewerBinding = errors.New("daemon: missing reviewer role binding")

func hasDaemonReviewerBinding(bundle config.Bundle) bool {
	binding, ok := bundle.Routing.Roles[config.RoleReviewer]
	if !ok || strings.TrimSpace(binding.Engine) == "" {
		return false
	}
	_, ok = bundle.Engines.Engines[binding.Engine]
	return ok
}

func newDaemonReviewerBaseConfigWithProfile(
	bundle config.Bundle,
	configDir, ipcSock, aceBin, workDir string,
	profileProvider func(profileID, engineID, modelID string) config.ModelBehaviorProfile,
) (acp.SessionConfig, error) {
	return newDaemonReviewerBaseConfigForProject(bundle, configDir, ipcSock, aceBin, workDir, "", profileProvider)
}

func newDaemonReviewerBaseConfigForProject(
	bundle config.Bundle,
	configDir, ipcSock, aceBin, workDir, projectID string,
	profileProvider func(profileID, engineID, modelID string) config.ModelBehaviorProfile,
) (acp.SessionConfig, error) {
	cfg, _, err := newDaemonReviewerBaseConfigForProjectWithKnowledge(bundle, configDir, ipcSock, aceBin, workDir, projectID, profileProvider)
	return cfg, err
}

func newDaemonReviewerBaseConfigForProjectWithKnowledge(
	bundle config.Bundle,
	configDir, ipcSock, aceBin, workDir, projectID string,
	profileProvider func(profileID, engineID, modelID string) config.ModelBehaviorProfile,
) (acp.SessionConfig, knowledge.LoadedKnowledge, error) {
	binding, ok := bundle.Routing.Roles[config.RoleReviewer]
	if !ok || strings.TrimSpace(binding.Engine) == "" {
		return acp.SessionConfig{}, knowledge.LoadedKnowledge{}, errMissingReviewerBinding
	}
	engSpec, ok := bundle.Engines.Engines[binding.Engine]
	if !ok {
		return acp.SessionConfig{}, knowledge.LoadedKnowledge{}, errMissingReviewerBinding
	}
	prof := bundle.Profiles[binding.BehaviorProfile]
	if profileProvider != nil {
		prof = profileProvider(binding.BehaviorProfile, binding.Engine, binding.Model)
	}
	prof.EditStrategy.Mode = "read_only"
	prof.EditStrategy.MaxSingleEditLines = 0
	effort := resolveRoleDefaultEffort(&bundle, binding)
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		workDir = strings.TrimSpace(bundle.Daemon.RuntimeDir)
	}
	if workDir == "" {
		workDir = strings.TrimSpace(bundle.Daemon.DataDir)
	}
	if workDir == "" {
		workDir = defaultRuntimeDir()
	}
	if strings.TrimSpace(aceBin) == "" {
		aceBin = "ace-lab"
	}
	if strings.TrimSpace(ipcSock) == "" && strings.TrimSpace(bundle.Daemon.RuntimeDir) != "" {
		ipcSock = filepath.Join(bundle.Daemon.RuntimeDir, "ipc.sock")
	}
	pid := strings.TrimSpace(projectID)
	loaded, lerr := knowledge.LoadSessionKnowledgeForProject(bundle.Daemon.KnowledgeDir, configDir, workDir, pid, knowledge.LoadOptions{OwnerProfileFile: strings.TrimSpace(bundle.Daemon.OwnerProfileFile)})
	if lerr != nil {
		log.Printf("daemon: reviewer load session knowledge failed: %v", lerr)
		return acp.SessionConfig{}, knowledge.LoadedKnowledge{}, fmt.Errorf("daemon: load reviewer session knowledge: %w", lerr)
	}
	pctx := policy.SessionContext{
		WorktreePath:           workDir,
		Mode:                   "ask_plan",
		EditStrategyMode:       "read_only",
		BlockShellFileMutation: true,
	}
	if pid != "" {
		pctx.PrimaryProjectID = &pid
	}
	return acp.SessionConfig{
		EngineID:        binding.Engine,
		EngineSpec:      engSpec,
		ModelID:         binding.Model,
		Effort:          effort,
		RoleID:          config.RoleReviewer,
		Profile:         prof,
		WorktreePath:    workDir,
		StaticPrefix:    knowledge.BuildKnowledgeStaticPrefix(prof.PromptOverlay.StaticPrefixAddendum, loaded, false),
		KnowledgeRules:  loaded.PathGatedRules,
		ACECommand:      aceBin,
		HookBinary:      aceBin,
		IPCSock:         ipcSock,
		RuntimeDir:      bundle.Daemon.RuntimeDir,
		KnowledgeDir:    bundle.Daemon.KnowledgeDir,
		VendorSkillsDir: bundle.Daemon.VendorSkillsDir,
		Mode:            "ask_plan",
		PolicyContext:   pctx,
	}, loaded, nil
}

type daemonFlowSelector struct {
	bundle    config.Bundle
	mgr       *acp.WorkerManager
	mcpSrv    *mcp.Server
	configDir string
	ipcSock   string
	aceBin    string

	mu               sync.Mutex
	profileProvider  func(profileID, engineID, modelID string) config.ModelBehaviorProfile
	settingsProvider func() config.UserSettings
}

var _ gate.Selector = (*daemonFlowSelector)(nil)

func (s *daemonFlowSelector) SetProfileProvider(fn func(profileID, engineID, modelID string) config.ModelBehaviorProfile) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.profileProvider = fn
	s.mu.Unlock()
}

func (s *daemonFlowSelector) SetSettingsProvider(fn func() config.UserSettings) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.settingsProvider = fn
	s.mu.Unlock()
}

func (s *daemonFlowSelector) Select(ctx context.Context, req gate.SelectionRequest) (gate.SelectionResult, error) {
	if s == nil || s.mgr == nil {
		return gate.SelectionResult{}, errors.New("daemon: nil acp worker manager for flow selector")
	}
	s.mu.Lock()
	profProvider := s.profileProvider
	settingsProvider := s.settingsProvider
	s.mu.Unlock()
	baseCfg, loaded, err := newDaemonReviewerBaseConfigForProjectWithKnowledge(s.bundle, s.configDir, s.ipcSock, s.aceBin, "", "", profProvider)
	if err != nil {
		if errors.Is(err, errMissingReviewerBinding) {
			return gate.SelectionResult{}, errors.New("daemon: missing reviewer role binding for flow selector")
		}
		return gate.SelectionResult{}, fmt.Errorf("daemon: flow selector base config: %w", err)
	}
	inner := &gate.ACPAnonymousSelector{
		Manager: s.mgr,
		MCP:     s.mcpSrv,
		BaseCfg: baseCfg,
		BundleProvider: func() *config.Bundle {
			b := s.bundle
			if profProvider != nil && len(s.bundle.Profiles) > 0 {
				liveProfiles := make(map[string]config.ModelBehaviorProfile, len(s.bundle.Profiles))
				for id := range s.bundle.Profiles {
					liveProfiles[id] = profProvider(id, "", "")
				}
				b.Profiles = liveProfiles
			}
			return &b
		},
		SettingsProvider: settingsProvider,
		StaticPrefixBuilder: func(profile config.ModelBehaviorProfile, _, _ string) string {
			return knowledge.BuildKnowledgeStaticPrefix(profile.PromptOverlay.StaticPrefixAddendum, loaded, false)
		},
	}
	return inner.Select(ctx, req)
}

func newDaemonFlowSelector(bundle config.Bundle, mgr *acp.WorkerManager, mcpSrv *mcp.Server, configDir, ipcSock, aceBin string) *daemonFlowSelector {
	if mgr == nil || !hasDaemonReviewerBinding(bundle) {
		return nil
	}
	return &daemonFlowSelector{
		bundle:    bundle,
		mgr:       mgr,
		mcpSrv:    mcpSrv,
		configDir: configDir,
		ipcSock:   ipcSock,
		aceBin:    aceBin,
	}
}

type daemonReviewer struct {
	bundle    config.Bundle
	mgr       *acp.WorkerManager
	mcpSrv    *mcp.Server
	configDir string
	ipcSock   string
	aceBin    string

	mu               sync.Mutex
	profileProvider  func(profileID, engineID, modelID string) config.ModelBehaviorProfile
	settingsProvider func() config.UserSettings
}

var _ gate.Reviewer = (*daemonReviewer)(nil)

func (r *daemonReviewer) SetProfileProvider(fn func(profileID, engineID, modelID string) config.ModelBehaviorProfile) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.profileProvider = fn
	r.mu.Unlock()
}

func (r *daemonReviewer) SetSettingsProvider(fn func() config.UserSettings) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.settingsProvider = fn
	r.mu.Unlock()
}

func (r *daemonReviewer) buildACPReviewer(req gate.ReviewerRequest) (*gate.ACPReviewer, error) {
	if r == nil || r.mgr == nil {
		return nil, errors.New("daemon: nil acp worker manager for reviewer")
	}
	r.mu.Lock()
	profProvider := r.profileProvider
	settingsProvider := r.settingsProvider
	r.mu.Unlock()
	var projectID string
	if req.PrimaryProjectID != nil {
		projectID = strings.TrimSpace(*req.PrimaryProjectID)
	}
	baseCfg, loaded, err := newDaemonReviewerBaseConfigForProjectWithKnowledge(r.bundle, r.configDir, r.ipcSock, r.aceBin, req.WorktreePath, projectID, profProvider)
	if err != nil {
		if errors.Is(err, errMissingReviewerBinding) {
			return nil, errors.New("daemon: missing reviewer role binding for reviewer")
		}
		return nil, fmt.Errorf("daemon: reviewer base config: %w", err)
	}
	return &gate.ACPReviewer{
		Manager: r.mgr,
		MCP:     r.mcpSrv,
		BaseCfg: baseCfg,
		BundleProvider: func() *config.Bundle {
			b := r.bundle
			if profProvider != nil && len(r.bundle.Profiles) > 0 {
				liveProfiles := make(map[string]config.ModelBehaviorProfile, len(r.bundle.Profiles))
				for id := range r.bundle.Profiles {
					liveProfiles[id] = profProvider(id, "", "")
				}
				b.Profiles = liveProfiles
			}
			return &b
		},
		SettingsProvider: settingsProvider,
		StaticPrefixBuilder: func(profile config.ModelBehaviorProfile, _, _ string) string {
			return knowledge.BuildKnowledgeStaticPrefix(profile.PromptOverlay.StaticPrefixAddendum, loaded, false)
		},
	}, nil
}

func (r *daemonReviewer) Review(ctx context.Context, req gate.ReviewerRequest) (gate.ReviewerResponse, error) {
	inner, err := r.buildACPReviewer(req)
	if err != nil {
		return gate.ReviewerResponse{}, err
	}
	return inner.Review(ctx, req)
}

func newDaemonReviewer(bundle config.Bundle, mgr *acp.WorkerManager, mcpSrv *mcp.Server, configDir, ipcSock, aceBin string) *daemonReviewer {
	if mgr == nil || !hasDaemonReviewerBinding(bundle) {
		return nil
	}
	return &daemonReviewer{
		bundle:    bundle,
		mgr:       mgr,
		mcpSrv:    mcpSrv,
		configDir: configDir,
		ipcSock:   ipcSock,
		aceBin:    aceBin,
	}
}

func newDaemonQuotaWaitCallback(store *db.Store) func(sessionID string, st quota.Status, nextCheck time.Time, attempt int) {
	return func(sessionID string, st quota.Status, nextCheck time.Time, _ int) {
		if store == nil {
			return
		}
		bucket := strings.TrimSpace(st.Bucket)
		if bucket == "" {
			bucket = "quota"
		}
		var msg string
		if st.ResetAt != nil {
			msg = fmt.Sprintf("Waiting for quota recovery (bucket %s, reset at %s)", bucket, st.ResetAt.UTC().Format(time.RFC3339))
		} else {
			msg = fmt.Sprintf("Waiting for quota recovery (bucket %s, next check %s)", bucket, nextCheck.UTC().Format(time.RFC3339))
		}
		msg = procutil.TruncateUTF8Bytes(msg, 512)
		nowUnix := time.Now().Unix()

		uCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if rest, isFlow := strings.CutPrefix(sessionID, "flow:"); isFlow {
			if runID, nodeID, ok := strings.Cut(rest, ":"); ok && runID != "" && nodeID != "" {
				if _, err := store.Writer().ExecContext(uCtx,
					`UPDATE flow_nodes SET error_summary = ?, updated_at = ? WHERE run_id = ? AND id = ? AND status = 'running';`,
					msg, nowUnix, runID, nodeID,
				); err != nil {
					log.Printf("daemon: update flow_nodes quota wait summary (%s/%s): %v", runID, nodeID, err)
				}
			}
			if _, err := store.Writer().ExecContext(uCtx,
				`UPDATE sessions SET attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
				msg, nowUnix, sessionID,
			); err != nil {
				log.Printf("daemon: update flow session quota wait summary (%s): %v", sessionID, err)
			}
			return
		}

		if _, err := store.Writer().ExecContext(uCtx,
			`UPDATE sessions SET attention_summary = ?, updated_at = ? WHERE id = ? AND attention_state = 'running';`,
			msg, nowUnix, sessionID,
		); err != nil {
			log.Printf("daemon: update session quota wait summary (%s): %v", sessionID, err)
		}
	}
}

func newDaemonFlowQuotaFn(bundle config.Bundle, qg quota.Guard) func(ctx context.Context) (float64, error) {
	return func(ctx context.Context) (float64, error) {
		if qg == nil || bundle.Daemon.Quota.Mode == "unlimited" {
			return 1.0, nil
		}
		if binding, ok := bundle.Routing.Roles[config.RoleReviewer]; ok && strings.TrimSpace(binding.Engine) != "" {
			if engSpec, engOK := bundle.Engines.Engines[binding.Engine]; engOK && engSpec.UnlimitedQuota {
				return 1.0, nil
			}
			var (
				st  quota.Status
				err error
			)
			waitOnExhaust := bundle.Daemon.Quota.WaitOnExhaustion
			if insp, ok := qg.(quota.BucketPolicyInspector); ok {
				if pol, found := insp.InspectBucketPolicy(binding.Engine, binding.Model); found {
					waitOnExhaust = pol.WaitOnExhaustion
				}
			}
			if waitOnExhaust {
				st, err = quota.WaitUntilAvailable(ctx, qg, binding.Engine, binding.Model, quota.WaitOptions{
					WaitOnExhaustion: true,
					PollInterval:     time.Duration(bundle.Daemon.Quota.WaitPollIntervalS) * time.Second,
					MaxWait:          time.Duration(bundle.Daemon.Quota.MaxWaitS) * time.Second,
				})
			} else {
				st, err = qg.CheckBeforeTurn(ctx, binding.Engine, binding.Model)
			}
			if err != nil {
				return st.RemainingRatio, err
			}
			if !st.Allowed {
				return 0, nil
			}
			return st.RemainingRatio, nil
		}
		snaps := qg.Snapshot()
		if len(snaps) == 0 {
			return 1.0, nil
		}
		minRem := 1.0
		for _, st := range snaps {
			if !st.Allowed {
				return 0, nil
			}
			if st.RemainingRatio < minRem {
				minRem = st.RemainingRatio
			}
		}
		return minRem, nil
	}
}

func safeScratchSegment(sessionID string) string {
	var b strings.Builder
	b.Grow(len(sessionID))
	for i := 0; i < len(sessionID); i++ {
		c := sessionID[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "flow-node"
	}
	return out
}

func buildNotificationSinks(cfg config.NotificationsConfig) ([]notify.NotificationSink, error) {
	return notify.NewSinkRegistry().Build(cfg, notify.SinkBuildDeps{
		Clock: config.RealClock{},
	})
}

type lazyRewindController struct {
	srv atomic.Pointer[server.Server]
}

func (c *lazyRewindController) KillWorker(ctx context.Context, sessionID string) error {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindWorkerController().KillWorker(ctx, sessionID)
	}
	return nil
}

func (c *lazyRewindController) ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindWorkerController().ReplaySession(ctx, sessionID, uptoTurn)
	}
	return nil
}

func (c *lazyRewindController) RunStage2Handoff(ctx context.Context, sessionID string) (string, string, error) {
	if s := c.srv.Load(); s != nil {
		return s.NewRewindHandoffRunner().RunStage2Handoff(ctx, sessionID)
	}
	return "", "", errors.New("server not initialized for handoff")
}

type flowBindingSnapshot struct {
	binding        config.RoleBinding
	engSpec        config.EngineSpec
	prof           config.ModelBehaviorProfile
	effort         string
	noFallback     bool
	fallbacks      []acp.FallbackCandidate
	knowledge      knowledge.LoadedKnowledge
	hasKnow        bool
	skillsAddDir   string
	skillsMountDir string
	hasSkills      bool
}

func removeReadOnlyDirTree(dir string) error {
	cleanDir := strings.TrimSpace(dir)
	if cleanDir == "" {
		return nil
	}
	info, err := os.Lstat(cleanDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Remove(cleanDir)
	}
	if info.IsDir() {
		if werr := filepath.WalkDir(cleanDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				if cerr := os.Chmod(p, 0o700); cerr != nil && !errors.Is(cerr, os.ErrNotExist) {
					return cerr
				}
			}
			return nil
		}); werr != nil {
			return werr
		}
	}
	return os.RemoveAll(cleanDir)
}

func formatFlowMacroParamsSummary(rawJSON string) string {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return ""
	}
	var params []policy.MacroParamSpec
	if err := json.Unmarshal([]byte(trimmed), &params); err != nil || len(params) == 0 {
		return ""
	}
	parts := make([]string, 0, len(params))
	for _, p := range params {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		if kind := strings.TrimSpace(p.Kind); kind != "" {
			parts = append(parts, name+":"+kind)
		} else {
			parts = append(parts, name)
		}
	}
	return strings.Join(parts, ", ")
}

func flowGateRunnerForSpec(g config.GateSpec) string {
	lc := strings.TrimSpace(g.LockClass)
	be := strings.TrimSpace(g.Backend)
	if lc == "heavy" || strings.HasPrefix(lc, "device:") || be == "offload" {
		return "exec"
	}
	return "shell"
}

func collectFlowSkillMacros(ctx context.Context, store *db.Store, primaryProjectID, worktreePath string) []knowledge.SkillMacroSummary {
	pid := strings.TrimSpace(primaryProjectID)
	wt := strings.TrimSpace(worktreePath)
	byName := make(map[string]knowledge.SkillMacroSummary)
	if pid != "" && wt != "" {
		cfgPath := filepath.Join(wt, ".ace", "project.toml")
		repoCfg, err := config.LoadProjectRepoConfig(cfgPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Printf("daemon: load project gate macros from %s: %v", cfgPath, err)
			}
		} else {
			for _, g := range repoCfg.Gates {
				gName := strings.TrimSpace(g.Name)
				gCmd := strings.TrimSpace(g.Cmd)
				if gName == "" || gCmd == "" {
					continue
				}
				fullName := "gate:" + gName
				if _, exists := byName[fullName]; exists {
					continue
				}
				byName[fullName] = knowledge.SkillMacroSummary{
					Name:        fullName,
					Description: fmt.Sprintf("Project verification gate %q (%s)", gName, gCmd),
					Runner:      flowGateRunnerForSpec(g),
					ReadOnly:    false,
					Origin:      "config",
				}
			}
		}
	}
	if store != nil {
		scopes := make([]string, 0, 2)
		if pid != "" {
			scopes = append(scopes, "project:"+pid)
		}
		scopes = append(scopes, "global")
		for _, sc := range scopes {
			rows, err := store.ListToolMacros(ctx, sc, "active")
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("daemon: list active tool macros (%s): %v", sc, err)
				}
				continue
			}
			for _, m := range rows {
				if _, exists := byName[m.Name]; exists {
					continue
				}
				origin := "manual"
				if item, kerr := store.GetKnowledgeItem(ctx, "macro:"+m.ID); kerr == nil && strings.TrimSpace(item.Origin) != "" {
					origin = strings.TrimSpace(item.Origin)
				}
				byName[m.Name] = knowledge.SkillMacroSummary{
					Name:          m.Name,
					Description:   m.Description,
					Runner:        m.Runner,
					ReadOnly:      m.ReadOnly,
					Origin:        origin,
					ParamsSummary: formatFlowMacroParamsSummary(m.ParamsSchemaJSON),
				}
			}
		}
	}
	if len(byName) == 0 {
		return nil
	}
	out := make([]knowledge.SkillMacroSummary, 0, len(byName))
	for _, m := range byName {
		out = append(out, m)
	}
	return out
}

type daemonFlowAgentRunner struct {
	inner     *flow.ACPAgentNodeRunner
	store     *db.Store
	bus       *notify.EventBus
	mcpSrv    *mcp.Server
	bundle    config.Bundle
	configDir string
	ipcSock   string
	aceBin    string

	mu               sync.Mutex
	quotaGuard       quota.Guard
	settingsProvider func() config.UserSettings
	profileProvider  func(profileID, engineID, modelID string) config.ModelBehaviorProfile
	tokens           map[string]string
	activeBindings   map[string]flowBindingSnapshot
}

func newDaemonFlowAgentRunner(store *db.Store, bus *notify.EventBus, mgr *acp.WorkerManager, mcpSrv *mcp.Server, bundle config.Bundle, configDir, ipcSock, aceBin string) *daemonFlowAgentRunner {
	r := &daemonFlowAgentRunner{
		store:          store,
		bus:            bus,
		mcpSrv:         mcpSrv,
		bundle:         bundle,
		configDir:      configDir,
		ipcSock:        ipcSock,
		aceBin:         aceBin,
		tokens:         make(map[string]string),
		activeBindings: make(map[string]flowBindingSnapshot),
	}
	r.inner = &flow.ACPAgentNodeRunner{
		Manager: mgr,
		Build:   r.buildSessionConfig,
	}
	return r
}

func (d *daemonFlowAgentRunner) SetQuotaGuard(qg quota.Guard) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.quotaGuard = qg
	d.mu.Unlock()
}

func (d *daemonFlowAgentRunner) SetSettingsProvider(fn func() config.UserSettings) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.settingsProvider = fn
	d.mu.Unlock()
}

func (d *daemonFlowAgentRunner) SetProfileProvider(fn func(profileID, engineID, modelID string) config.ModelBehaviorProfile) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.profileProvider = fn
	d.mu.Unlock()
}

func checkDisallowedFlowModel(model string, disallowPatterns []string) error {
	m := strings.TrimSpace(model)
	if m == "" {
		return nil
	}
	for _, pat := range disallowPatterns {
		matched, err := glob.MatchGlobstar(pat, m)
		if err != nil {
			return fmt.Errorf("invalid disallow_models pattern %q: %w", pat, err)
		}
		if matched {
			return fmt.Errorf("%w: model %q matches disallow pattern %q", config.ErrDisallowedModel, m, pat)
		}
	}
	return nil
}

func inferFlowEngineForModel(bundle config.Bundle, modelID string) string {
	m := strings.TrimSpace(modelID)
	if m == "" {
		return ""
	}
	if cat, hasCat := bundle.FindModelCatalogEntry("", m); hasCat && strings.TrimSpace(cat.Engine) != "" {
		return strings.TrimSpace(cat.Engine)
	}
	for _, role := range []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast, config.RoleReviewer} {
		if rb, ok := bundle.Routing.Roles[role]; ok && strings.TrimSpace(rb.Model) == m && strings.TrimSpace(rb.Engine) != "" {
			return strings.TrimSpace(rb.Engine)
		}
	}
	if len(bundle.Routing.OptionalProfiles) > 0 {
		optKeys := make([]string, 0, len(bundle.Routing.OptionalProfiles))
		for k := range bundle.Routing.OptionalProfiles {
			optKeys = append(optKeys, k)
		}
		sort.Strings(optKeys)
		for _, k := range optKeys {
			rb := bundle.Routing.OptionalProfiles[k]
			if strings.TrimSpace(rb.Model) == m && strings.TrimSpace(rb.Engine) != "" {
				return strings.TrimSpace(rb.Engine)
			}
		}
	}
	return ""
}

func inferFlowModelForEngine(bundle config.Bundle, engineID string) string {
	eng := strings.TrimSpace(engineID)
	if eng == "" {
		return ""
	}
	var deferredReadOnly string
	checkCandidate := func(mod, profID string) string {
		m := strings.TrimSpace(mod)
		if m == "" {
			return ""
		}
		if p, ok := bundle.Profiles[strings.TrimSpace(profID)]; ok && p.EditStrategy.Mode == "read_only" {
			if deferredReadOnly == "" {
				deferredReadOnly = m
			}
			return ""
		}
		return m
	}
	for _, cat := range bundle.ResolvedModelCatalog() {
		if strings.TrimSpace(cat.Engine) != eng {
			continue
		}
		if m := checkCandidate(cat.Model, cat.BehaviorProfile); m != "" {
			return m
		}
	}
	for _, role := range []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast, config.RoleReviewer} {
		if rb, ok := bundle.Routing.Roles[role]; ok && strings.TrimSpace(rb.Engine) == eng {
			if m := checkCandidate(rb.Model, rb.BehaviorProfile); m != "" {
				return m
			}
		}
	}
	if len(bundle.Routing.OptionalProfiles) > 0 {
		optKeys := make([]string, 0, len(bundle.Routing.OptionalProfiles))
		for k := range bundle.Routing.OptionalProfiles {
			optKeys = append(optKeys, k)
		}
		sort.Strings(optKeys)
		for _, k := range optKeys {
			rb := bundle.Routing.OptionalProfiles[k]
			if strings.TrimSpace(rb.Engine) == eng {
				if m := checkCandidate(rb.Model, rb.BehaviorProfile); m != "" {
					return m
				}
			}
		}
	}
	return deferredReadOnly
}

func resolveProfileForTarget(
	bundle config.Bundle,
	profProvider func(profileID, engineID, modelID string) config.ModelBehaviorProfile,
	preferredProfileID, engineID, modelID string,
) (string, config.ModelBehaviorProfile) {
	profID := strings.TrimSpace(preferredProfileID)
	if profID == "" {
		if cat, hasCat := bundle.FindModelCatalogEntry(engineID, modelID); hasCat {
			profID = strings.TrimSpace(cat.BehaviorProfile)
		}
	}
	if profID == "" && modelID != "" {
		var deferredReadOnly string
		checkBinding := func(rb config.RoleBinding) {
			if profID != "" {
				return
			}
			if (engineID != "" && strings.TrimSpace(rb.Engine) != engineID) || strings.TrimSpace(rb.Model) != modelID {
				return
			}
			pid := strings.TrimSpace(rb.BehaviorProfile)
			if pid == "" {
				return
			}
			if p, ok := bundle.Profiles[pid]; ok && p.EditStrategy.Mode == "read_only" {
				if deferredReadOnly == "" {
					deferredReadOnly = pid
				}
				return
			}
			profID = pid
		}
		for _, role := range []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast, config.RoleReviewer} {
			if rb, ok := bundle.Routing.Roles[role]; ok {
				checkBinding(rb)
			}
		}
		if profID == "" && len(bundle.Routing.OptionalProfiles) > 0 {
			optKeys := make([]string, 0, len(bundle.Routing.OptionalProfiles))
			for k := range bundle.Routing.OptionalProfiles {
				optKeys = append(optKeys, k)
			}
			sort.Strings(optKeys)
			for _, k := range optKeys {
				checkBinding(bundle.Routing.OptionalProfiles[k])
			}
		}
		if profID == "" && deferredReadOnly != "" {
			profID = deferredReadOnly
		}
	}
	if profID == "" && modelID != "" && len(bundle.Profiles) > 0 {
		keys := make([]string, 0, len(bundle.Profiles))
		for k := range bundle.Profiles {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := bundle.Profiles[k]
			for _, pat := range p.MatchPatterns {
				if matched, err := glob.MatchGlobstar(pat, modelID); err == nil && matched {
					profID = k
					break
				}
			}
			if profID != "" {
				break
			}
		}
	}
	if profProvider != nil {
		prof := profProvider(profID, engineID, modelID)
		if profID == "" && strings.TrimSpace(prof.ProfileID) != "" {
			profID = strings.TrimSpace(prof.ProfileID)
		}
		return profID, prof
	}
	if profID != "" {
		if prof, ok := bundle.Profiles[profID]; ok {
			return profID, prof
		}
	}
	return profID, config.ModelBehaviorProfile{}
}

func (d *daemonFlowAgentRunner) resolveFlowBindingSnapshot() (flowBindingSnapshot, bool) {
	d.mu.Lock()
	provider := d.settingsProvider
	profProvider := d.profileProvider
	d.mu.Unlock()

	var (
		binding     config.RoleBinding
		ok          bool
		resolvedKey [3]string
		resolved    config.ModelBehaviorProfile
		hasResolved bool
		noFallback  bool
		fallbacks   []acp.FallbackCandidate
	)
	if provider != nil {
		settings := provider()
		effBundle := d.bundle
		if profProvider != nil {
			if ov, hasOv := settings.FeatureModels[config.FeatureSlotFlowAgent]; hasOv && strings.TrimSpace(ov.Model) != "" {
				eng := strings.TrimSpace(ov.Engine)
				mod := strings.TrimSpace(ov.Model)
				profID := strings.TrimSpace(ov.BehaviorProfile)
				if cat, hasCat := d.bundle.FindModelCatalogEntry(eng, mod); hasCat {
					if eng == "" {
						eng = strings.TrimSpace(cat.Engine)
					}
					if profID == "" {
						profID = strings.TrimSpace(cat.BehaviorProfile)
					}
				}
				if profID != "" {
					if _, exists := d.bundle.Profiles[profID]; exists {
						p := profProvider(profID, eng, mod)
						effProfiles := make(map[string]config.ModelBehaviorProfile, len(d.bundle.Profiles))
						for k, v := range d.bundle.Profiles {
							effProfiles[k] = v
						}
						effProfiles[profID] = p
						effBundle.Profiles = effProfiles
						resolvedKey = [3]string{profID, eng, mod}
						resolved = p
						hasResolved = true
					}
				}
			}
		}
		var slotRes config.ResolvedFeatureSlot
		slotRes, ok = config.ResolveFeatureSlot(&effBundle, settings, config.FeatureSlotFlowAgent)
		if ok {
			binding = slotRes.Effective
			noFallback = slotRes.NoFallback
			if !noFallback {
				for _, fb := range slotRes.ValidFallbacks() {
					fbEngSpec, eok := d.bundle.Engines.Engines[fb.Engine]
					if !eok {
						continue
					}
					_, fbProf := resolveProfileForTarget(d.bundle, profProvider, fb.BehaviorProfile, fb.Engine, fb.Model)
					if fbProf.EditStrategy.Mode == "read_only" {
						continue
					}
					fallbacks = append(fallbacks, acp.FallbackCandidate{
						EngineID:   fb.Engine,
						EngineSpec: fbEngSpec,
						ModelID:    fb.Model,
						Effort:     resolveRoleDefaultEffort(&d.bundle, fb),
						Profile:    fbProf,
					})
					if len(fallbacks) >= config.MaxFeatureModelFallbacks {
						break
					}
				}
			}
		}
	}
	if !ok {
		binding, ok = d.bundle.Routing.Roles[config.RoleImplementer]
		if !ok {
			return flowBindingSnapshot{}, false
		}
	}
	var prof config.ModelBehaviorProfile
	switch {
	case hasResolved && resolvedKey == [3]string{binding.BehaviorProfile, binding.Engine, binding.Model}:
		prof = resolved
	case profProvider != nil:
		prof = profProvider(binding.BehaviorProfile, binding.Engine, binding.Model)
	default:
		prof = d.bundle.Profiles[binding.BehaviorProfile]
	}
	return flowBindingSnapshot{
		binding:    binding,
		engSpec:    d.bundle.Engines.Engines[binding.Engine],
		prof:       prof,
		effort:     resolveRoleDefaultEffort(&d.bundle, binding),
		noFallback: noFallback,
		fallbacks:  fallbacks,
	}, true
}

func resolveRoleDefaultEffort(bundle *config.Bundle, bind config.RoleBinding) string {
	if eff := strings.TrimSpace(bind.DefaultEffort); eff != "" {
		return eff
	}
	if bundle != nil {
		if cat, ok := bundle.FindModelCatalogEntry(bind.Engine, bind.Model); ok {
			return strings.TrimSpace(cat.DefaultEffort)
		}
	}
	return ""
}

func applyFlowBindingOverride(
	bundle config.Bundle,
	profProvider func(profileID, engineID, modelID string) config.ModelBehaviorProfile,
	base flowBindingSnapshot,
	reqEngine, reqModel, reqEffort string,
) (flowBindingSnapshot, error) {
	engID := strings.TrimSpace(reqEngine)
	modID := strings.TrimSpace(reqModel)
	eff := strings.TrimSpace(reqEffort)

	if eff != "" && !config.IsValidEffortLevel(eff) {
		return flowBindingSnapshot{}, fmt.Errorf("invalid effort %q (must be low, medium, high, xhigh, or max)", eff)
	}
	if engID == "" && modID == "" {
		if base.prof.EditStrategy.Mode == "read_only" {
			return flowBindingSnapshot{}, fmt.Errorf("behavior profile %q is read_only and cannot be used on flow agent nodes", base.binding.BehaviorProfile)
		}
		out := base
		if eff != "" {
			out.effort = eff
		}
		return out, nil
	}

	if engID == "" && modID != "" {
		engID = inferFlowEngineForModel(bundle, modID)
		if engID == "" {
			engID = strings.TrimSpace(base.binding.Engine)
		}
	}

	var engSpec config.EngineSpec
	if engID != "" {
		spec, ok := bundle.Engines.Engines[engID]
		if !ok {
			return flowBindingSnapshot{}, fmt.Errorf("unknown engine %q", engID)
		}
		engSpec = spec
	}

	if modID == "" {
		if engID == strings.TrimSpace(base.binding.Engine) {
			modID = strings.TrimSpace(base.binding.Model)
		} else {
			modID = inferFlowModelForEngine(bundle, engID)
			if modID == "" {
				modID = strings.TrimSpace(base.binding.Model)
			}
		}
	}
	if err := checkDisallowedFlowModel(modID, bundle.Routing.DisallowModels); err != nil {
		return flowBindingSnapshot{}, err
	}

	var (
		profID string
		prof   config.ModelBehaviorProfile
	)
	sameTarget := engID == strings.TrimSpace(base.binding.Engine) && modID == strings.TrimSpace(base.binding.Model)
	if sameTarget {
		profID = base.binding.BehaviorProfile
		prof = base.prof
	} else {
		profID, prof = resolveProfileForTarget(bundle, profProvider, "", engID, modID)
		if profID == "" && prof.ProfileID == "" {
			profID = base.binding.BehaviorProfile
			prof = base.prof
		}
	}
	if prof.EditStrategy.Mode == "read_only" {
		name := strings.TrimSpace(prof.ProfileID)
		if name == "" {
			name = profID
		}
		return flowBindingSnapshot{}, fmt.Errorf("behavior profile %q is read_only and cannot be used on flow agent nodes", name)
	}

	resolvedEffort := eff
	if resolvedEffort == "" {
		if sameTarget {
			resolvedEffort = base.effort
		} else {
			resolvedEffort = resolveRoleDefaultEffort(&bundle, config.RoleBinding{Engine: engID, Model: modID})
			if resolvedEffort == "" {
				for _, role := range []config.RoleID{config.RoleImplementer, config.RoleArchitect, config.RoleFast, config.RoleReviewer} {
					if rb, ok := bundle.Routing.Roles[role]; ok && strings.TrimSpace(rb.Engine) == engID && strings.TrimSpace(rb.Model) == modID {
						if dEff := strings.TrimSpace(rb.DefaultEffort); dEff != "" {
							resolvedEffort = dEff
							break
						}
					}
				}
			}
		}
	}

	next := base
	next.binding = config.RoleBinding{
		Engine:          engID,
		Model:           modID,
		DefaultEffort:   resolvedEffort,
		BehaviorProfile: profID,
		Vision:          base.binding.Vision,
	}
	if cat, hasCat := bundle.FindModelCatalogEntry(engID, modID); hasCat {
		next.binding.Vision = cat.Vision != nil && *cat.Vision
	}
	next.engSpec = engSpec
	next.prof = prof
	next.effort = resolvedEffort
	return next, nil
}

func (d *daemonFlowAgentRunner) resolveNodeBindingSnapshot(ctx context.Context, req flow.AgentNodeRequest) (flowBindingSnapshot, error) {
	snap, ok := d.resolveFlowBindingSnapshot()
	if !ok {
		return flowBindingSnapshot{}, errors.New("daemon: missing implementer role binding for flow agent node")
	}
	d.mu.Lock()
	profProvider := d.profileProvider
	qg := d.quotaGuard
	d.mu.Unlock()

	if strings.TrimSpace(req.EngineID) != "" || strings.TrimSpace(req.ModelID) != "" || strings.TrimSpace(req.Effort) != "" {
		next, err := applyFlowBindingOverride(d.bundle, profProvider, snap, req.EngineID, req.ModelID, req.Effort)
		if err != nil {
			return flowBindingSnapshot{}, fmt.Errorf("daemon: flow node %q model override: %w", req.NodeID, err)
		}
		snap = next
	}

	fbEng := strings.TrimSpace(req.FallbackEngineID)
	fbMod := strings.TrimSpace(req.FallbackModelID)
	fbEff := strings.TrimSpace(req.FallbackEffort)
	hasNodeExplicitFB := fbEng != "" || fbMod != ""

	promoteSlotFallback := func(idx int) {
		cand := snap.fallbacks[idx]
		snap.binding = config.RoleBinding{
			Engine:          cand.EngineID,
			Model:           cand.ModelID,
			DefaultEffort:   cand.Effort,
			BehaviorProfile: cand.Profile.ProfileID,
		}
		snap.engSpec = cand.EngineSpec
		snap.prof = cand.Profile
		snap.effort = cand.Effort
		if idx+1 < len(snap.fallbacks) {
			snap.fallbacks = append([]acp.FallbackCandidate(nil), snap.fallbacks[idx+1:]...)
		} else {
			snap.fallbacks = nil
		}
	}

	if req.Strikes >= 2 {
		if hasNodeExplicitFB {
			next, err := applyFlowBindingOverride(d.bundle, profProvider, snap, fbEng, fbMod, fbEff)
			if err != nil {
				return flowBindingSnapshot{}, fmt.Errorf("daemon: flow node %q strike-2 fallback: %w", req.NodeID, err)
			}
			snap = next
		} else if snap.noFallback {
			// Explicit no_fallback on flow_agent disables automatic strike-2 fallback.
		} else if len(snap.fallbacks) > 0 {
			promoteSlotFallback(0)
		} else {
			var (
				arch    config.RoleBinding
				hasArch bool
			)
			d.mu.Lock()
			settingsProvider := d.settingsProvider
			d.mu.Unlock()
			if settingsProvider != nil {
				if eff, _, _, _, ok := config.ResolveFeatureBinding(&d.bundle, settingsProvider(), config.FeatureSlotArchitect); ok {
					arch, hasArch = eff, true
				}
			}
			if !hasArch {
				arch, hasArch = d.bundle.Routing.Roles[config.RoleArchitect]
			}
			if hasArch {
				archEng := strings.TrimSpace(arch.Engine)
				archMod := strings.TrimSpace(arch.Model)
				if archEng != "" && (snap.binding.Engine != archEng || snap.binding.Model != archMod) {
					if engSpec, engOK := d.bundle.Engines.Engines[archEng]; engOK {
						if derr := checkDisallowedFlowModel(archMod, d.bundle.Routing.DisallowModels); derr == nil {
							archProfID, archProf := resolveProfileForTarget(d.bundle, profProvider, arch.BehaviorProfile, archEng, archMod)
							if archProf.EditStrategy.Mode != "read_only" {
								archBinding := arch
								archBinding.Engine = archEng
								archBinding.Model = archMod
								if archProfID != "" {
									archBinding.BehaviorProfile = archProfID
								}
								archEffort := resolveRoleDefaultEffort(&d.bundle, archBinding)
								if fbEff != "" && config.IsValidEffortLevel(fbEff) {
									archEffort = fbEff
								}
								snap.binding = archBinding
								snap.engSpec = engSpec
								snap.prof = archProf
								snap.effort = archEffort
							}
						}
					}
				}
			}
		}
	}

	if qg != nil {
		qCtx := ctx
		if qCtx == nil {
			qCtx = context.Background()
		}
		st, qerr := qg.CheckBeforeTurn(qCtx, snap.binding.Engine, snap.binding.Model)
		if errors.Is(qerr, quota.ErrSoftQuotaFallback) || errors.Is(qerr, quota.ErrQuotaExhausted) || (qerr == nil && !st.Allowed) {
			switched := false
			if hasNodeExplicitFB {
				cand, cerr := applyFlowBindingOverride(d.bundle, profProvider, snap, fbEng, fbMod, fbEff)
				if cerr != nil {
					return flowBindingSnapshot{}, fmt.Errorf("daemon: flow node %q quota fallback: %w", req.NodeID, cerr)
				}
				if cand.binding.Engine != snap.binding.Engine || cand.binding.Model != snap.binding.Model {
					snap = cand
					switched = true
				}
			} else if !snap.noFallback && len(snap.fallbacks) > 0 {
				for fi, fb := range snap.fallbacks {
					fst, ferr := qg.CheckBeforeTurn(qCtx, fb.EngineID, fb.ModelID)
					if ferr == nil && fst.Allowed {
						promoteSlotFallback(fi)
						switched = true
						break
					}
				}
			}
			if !switched && !snap.noFallback && len(snap.fallbacks) == 0 {
				if insp, hasInsp := qg.(quota.BucketPolicyInspector); hasInsp {
					if pol, found := insp.InspectBucketPolicy(snap.binding.Engine, snap.binding.Model); found {
						polEng := strings.TrimSpace(pol.FallbackEngine)
						polMod := strings.TrimSpace(pol.FallbackModel)
						polEff := strings.TrimSpace(pol.FallbackEffort)
						if polEng != "" || polMod != "" {
							next, ferr := applyFlowBindingOverride(d.bundle, profProvider, snap, polEng, polMod, polEff)
							if ferr != nil {
								return flowBindingSnapshot{}, fmt.Errorf("daemon: flow node %q bucket quota fallback: %w", req.NodeID, ferr)
							}
							snap = next
						}
					}
				}
			}
		}
	}

	return snap, nil
}

func (d *daemonFlowAgentRunner) buildSessionConfig(req flow.AgentNodeRequest) acp.SessionConfig {
	d.mu.Lock()
	tok := d.tokens[req.SessionID]
	snap, hasSnap := d.activeBindings[req.SessionID]
	d.mu.Unlock()
	if !hasSnap {
		if resolved, err := d.resolveNodeBindingSnapshot(context.Background(), req); err == nil {
			snap = resolved
		} else if resolved, ok := d.resolveFlowBindingSnapshot(); ok {
			snap = resolved
		}
	}
	projectID := strings.TrimSpace(req.ProjectID)
	var projPtr *string
	if projectID != "" {
		pid := projectID
		projPtr = &pid
	}
	skillsAddDir := snap.skillsAddDir
	skillsMountDir := snap.skillsMountDir
	if !snap.hasSkills && strings.TrimSpace(d.bundle.Daemon.RuntimeDir) != "" && strings.TrimSpace(req.SessionID) != "" {
		skillsRelDir := d.bundle.Engines.Engines[snap.binding.Engine].EffectiveACPDialect().SkillsRelDir
		skillsAddDir, skillsMountDir = acp.SessionSkillsAddDirForDialect(d.bundle.Daemon.RuntimeDir, req.SessionID, skillsRelDir)
	}
	pctx := policy.SessionContext{
		SessionID:               req.SessionID,
		PrimaryProjectID:        projPtr,
		WorktreePath:            req.WorktreePath,
		SkillsMountDir:          skillsMountDir,
		Mode:                    "act",
		EditStrategyMode:        snap.prof.EditStrategy.Mode,
		BlockShellFileMutation:  snap.prof.EditStrategy.BlockShellFileMutation,
		ConsecutiveGateFailures: req.Strikes,
	}
	var loaded knowledge.LoadedKnowledge
	if snap.hasKnow {
		loaded = snap.knowledge
	} else {
		var lerr error
		loaded, lerr = knowledge.LoadSessionKnowledgeForProject(d.bundle.Daemon.KnowledgeDir, d.configDir, req.WorktreePath, projectID, knowledge.LoadOptions{OwnerProfileFile: strings.TrimSpace(d.bundle.Daemon.OwnerProfileFile)})
		if lerr != nil {
			log.Printf("daemon: buildSessionConfig %s load session knowledge failed: %v", req.SessionID, lerr)
		}
	}
	var nodeFallbacks []acp.FallbackCandidate
	if !snap.noFallback && len(snap.fallbacks) > 0 {
		nodeFallbacks = make([]acp.FallbackCandidate, 0, len(snap.fallbacks))
		for _, fb := range snap.fallbacks {
			if fb.EngineID == snap.binding.Engine && fb.ModelID == snap.binding.Model && fb.Effort == snap.effort {
				continue
			}
			fbCopy := fb
			fbCopy.StaticPrefix = knowledge.BuildKnowledgeStaticPrefix(fbCopy.Profile.PromptOverlay.StaticPrefixAddendum, loaded, false)
			nodeFallbacks = append(nodeFallbacks, fbCopy)
		}
	}
	return acp.SessionConfig{
		SessionID:       req.SessionID,
		EngineID:        snap.binding.Engine,
		EngineSpec:      snap.engSpec,
		ModelID:         snap.binding.Model,
		Effort:          snap.effort,
		RoleID:          config.RoleImplementer,
		Profile:         snap.prof,
		WorktreePath:    req.WorktreePath,
		StaticPrefix:    knowledge.BuildKnowledgeStaticPrefix(snap.prof.PromptOverlay.StaticPrefixAddendum, loaded, false),
		KnowledgeRules:  loaded.PathGatedRules,
		ACECommand:      d.aceBin,
		HookBinary:      d.aceBin,
		IPCSock:         d.ipcSock,
		IPCToken:        tok,
		RuntimeDir:      d.bundle.Daemon.RuntimeDir,
		SkillsAddDir:    skillsAddDir,
		KnowledgeDir:    d.bundle.Daemon.KnowledgeDir,
		VendorSkillsDir: d.bundle.Daemon.VendorSkillsDir,
		Mode:            "act",
		PolicyContext:   pctx,
		Fallbacks:       nodeFallbacks,
		// Flow worker turns run nested acp_stdio subprocesses; depth 1 lets them claim
		// the child-reserved permit slot instead of deadlocking behind full depth-0 slots.
		SubprocessDepth: 1,
		FlowRunID:       strings.TrimSpace(req.RunID),
		FlowNodeID:      strings.TrimSpace(req.NodeID),
		// Visibility marks the session as a Flow worker so MCP tool listing hides
		// ace_swarm_* and PreToolUsePolicyLookup denies invoke_subagent.
		Visibility: &mcp.ToolVisibilityContext{
			Profile:      snap.prof,
			IsFlowWorker: true,
			Interactive:  false,
		},
	}
}

func (d *daemonFlowAgentRunner) RunAgentNode(ctx context.Context, req flow.AgentNodeRequest) (res flow.AgentNodeResult, retErr error) {
	snap, err := d.resolveNodeBindingSnapshot(ctx, req)
	if err != nil {
		return flow.AgentNodeResult{}, err
	}
	worktree := strings.TrimSpace(req.WorktreePath)
	createScratch := false
	if worktree == "" {
		dataDir := strings.TrimSpace(d.bundle.Daemon.DataDir)
		if dataDir == "" {
			dataDir = defaultDataDir()
		}
		scratchRoot := filepath.Clean(filepath.Join(dataDir, "scratch"))
		worktree = filepath.Clean(filepath.Join(scratchRoot, safeScratchSegment(req.SessionID)))
		if !strings.HasPrefix(worktree, scratchRoot+string(filepath.Separator)) {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: invalid flow scratch path for session %q", req.SessionID)
		}
		createScratch = true
	}
	projectID := strings.TrimSpace(req.ProjectID)
	loaded, lerr := knowledge.LoadSessionKnowledgeForProject(d.bundle.Daemon.KnowledgeDir, d.configDir, worktree, projectID, knowledge.LoadOptions{OwnerProfileFile: strings.TrimSpace(d.bundle.Daemon.OwnerProfileFile)})
	if lerr != nil {
		log.Printf("daemon: flow agent node %s load session knowledge failed: %v", req.SessionID, lerr)
		return flow.AgentNodeResult{}, fmt.Errorf("daemon: load flow session knowledge: %w", lerr)
	}
	var skillsAddDir, skillsMountDir string
	if rtDir := strings.TrimSpace(d.bundle.Daemon.RuntimeDir); rtDir != "" && strings.TrimSpace(req.SessionID) != "" {
		skillsRelDir := d.bundle.Engines.Engines[snap.binding.Engine].EffectiveACPDialect().SkillsRelDir
		addDir, mountDir := acp.SessionSkillsAddDirForDialect(rtDir, req.SessionID, skillsRelDir)
		if addDir != "" && mountDir != "" {
			macros := collectFlowSkillMacros(ctx, d.store, projectID, worktree)
			_, warns, serr := knowledge.StageDriverSkillsDirBestEffort(mountDir, d.bundle.Daemon.KnowledgeDir, d.bundle.Daemon.VendorSkillsDir, projectID, macros)
			for _, w := range warns {
				log.Printf("daemon: flow agent node %s skipped invalid skill during staging: %v", req.SessionID, w)
			}
			if serr != nil {
				log.Printf("daemon: flow agent node %s stage session skills degraded: %v", req.SessionID, serr)
			} else {
				skillsAddDir = addDir
				skillsMountDir = mountDir
				defer func() {
					if cerr := removeReadOnlyDirTree(skillsAddDir); cerr != nil {
						log.Printf("daemon: cleanup flow session skills dir %s: %v", skillsAddDir, cerr)
					}
				}()
			}
		}
	}
	if createScratch {
		if merr := os.MkdirAll(worktree, 0o700); merr != nil {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: mkdir flow scratch %s: %w", worktree, merr)
		}
	}
	req.WorktreePath = worktree
	snap.knowledge = loaded
	snap.hasKnow = true
	snap.skillsAddDir = skillsAddDir
	snap.skillsMountDir = skillsMountDir
	snap.hasSkills = true
	d.mu.Lock()
	if d.activeBindings == nil {
		d.activeBindings = make(map[string]flowBindingSnapshot)
	}
	d.activeBindings[req.SessionID] = snap
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.activeBindings, req.SessionID)
		d.mu.Unlock()
	}()
	var projPtr *string
	if projectID != "" {
		pid := projectID
		projPtr = &pid
	}
	turnSeq := req.Attempt + 1
	publishFlowIdle := func(ts int64) {
		if d.bus == nil {
			return
		}
		d.bus.Publish(notify.Event{
			Seq:       0,
			SessionID: req.SessionID,
			Layer:     1,
			Kind:      "session_updated",
			Summary:   "Flow session finished.",
			Payload:   `{"reason":"flow_idle"}`,
			CreatedAt: ts,
		})
	}
	var finalizeFlowSessionIdle func(ts int64, publishEvent bool) bool
	if d.store != nil {
		var runIDPtr, nodeIDPtr *string
		if rid := strings.TrimSpace(req.RunID); rid != "" {
			runIDPtr = &rid
		}
		if nid := strings.TrimSpace(req.NodeID); nid != "" {
			nodeIDPtr = &nid
		}
		title := req.SessionID
		if runIDPtr != nil || nodeIDPtr != nil {
			title = "flow:" + req.RunID + ":" + req.NodeID
		}
		startedAt := time.Now().Unix()
		if _, ierr := d.store.Writer().ExecContext(ctx, `
			INSERT INTO sessions(
				id, primary_project_id, linked_project_ids, active_flow_run_id, flow_node_id,
				title, source, task_kind, mode, unattended_mode,
				worktree_path, role_id, engine_id, model_id, effort, behavior_profile_id,
				attention_state, turn_count, context_usage_pct, last_event_seq, updated_at
			) VALUES (?, ?, '[]', ?, ?, ?, 'flow', 'general', 'act', 0, ?, ?, ?, ?, ?, ?, 'running', ?, 0, 0, ?)
			ON CONFLICT(id) DO UPDATE SET
				worktree_path = excluded.worktree_path,
				engine_id = excluded.engine_id,
				model_id = excluded.model_id,
				effort = excluded.effort,
				behavior_profile_id = excluded.behavior_profile_id,
				acp_session_ref = CASE WHEN sessions.engine_id != excluded.engine_id OR sessions.model_id != excluded.model_id OR COALESCE(sessions.worktree_path, '') != COALESCE(excluded.worktree_path, '') THEN NULL ELSE sessions.acp_session_ref END,
				frozen_prefix_sha256 = CASE WHEN sessions.engine_id != excluded.engine_id OR sessions.model_id != excluded.model_id OR COALESCE(sessions.worktree_path, '') != COALESCE(excluded.worktree_path, '') THEN NULL ELSE sessions.frozen_prefix_sha256 END,
				attention_state = 'running',
				attention_summary = NULL,
				turn_count = excluded.turn_count,
				updated_at = excluded.updated_at;`,
			req.SessionID, projPtr, runIDPtr, nodeIDPtr,
			title, worktree, string(config.RoleImplementer), snap.binding.Engine, snap.binding.Model, snap.effort, snap.binding.BehaviorProfile,
			turnSeq, startedAt,
		); ierr != nil {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: ensure flow session %s: %w", req.SessionID, ierr)
		}
		if d.bus != nil {
			d.bus.Publish(notify.Event{
				Seq:       0,
				SessionID: req.SessionID,
				Layer:     1,
				Kind:      "session_updated",
				Summary:   "Flow session started.",
				Payload:   `{"reason":"flow_running"}`,
				CreatedAt: startedAt,
			})
		}
		finalizeFlowSessionIdle = func(ts int64, publishEvent bool) bool {
			uCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ures, uerr := d.store.Writer().ExecContext(uCtx,
				`UPDATE sessions SET attention_state = 'idle', attention_summary = NULL, consecutive_gate_failures = 0, updated_at = ? WHERE id = ? AND attention_state IN ('running', 'waiting_exec', 'errored', 'blocked', 'handoff');`,
				ts, req.SessionID,
			)
			if uerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("daemon: finalize flow session %s: %w", req.SessionID, uerr))
				return false
			}
			affected, aerr := ures.RowsAffected()
			if aerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("daemon: finalize flow session %s rows affected: %w", req.SessionID, aerr))
				return false
			}
			if affected > 0 {
				if publishEvent && d.bus != nil {
					publishFlowIdle(ts)
				}
				return true
			}
			return false
		}
		defer func() {
			finalizeFlowSessionIdle(time.Now().Unix(), true)
		}()
	}
	if req.BeforeTurn != nil {
		if berr := req.BeforeTurn(ctx, req.SessionID); berr != nil {
			retErr = berr
			return flow.AgentNodeResult{SessionID: req.SessionID, Failed: true, Error: berr.Error()}, berr
		}
		// Prevent d.inner.RunAgentNode from invoking BeforeTurn a second time.
		req.BeforeTurn = nil
	}
	tok, err := mcp.GenerateIPCToken()
	if err != nil {
		return flow.AgentNodeResult{}, err
	}
	if d.mcpSrv != nil {
		if rerr := d.mcpSrv.RegisterSession(req.SessionID, tok, &mcp.SessionState{
			Policy: policy.SessionContext{
				SessionID:               req.SessionID,
				PrimaryProjectID:        projPtr,
				WorktreePath:            worktree,
				SkillsMountDir:          skillsMountDir,
				Mode:                    "act",
				EditStrategyMode:        snap.prof.EditStrategy.Mode,
				BlockShellFileMutation:  snap.prof.EditStrategy.BlockShellFileMutation,
				ConsecutiveGateFailures: req.Strikes,
			},
			Profile:      snap.prof,
			TurnSeq:      turnSeq,
			IsFlowWorker: true,
			FlowRunID:    strings.TrimSpace(req.RunID),
			FlowNodeID:   strings.TrimSpace(req.NodeID),
			Interactive:  false,
		}); rerr != nil {
			return flow.AgentNodeResult{}, rerr
		}
		defer d.mcpSrv.UnregisterSession(req.SessionID)
	}
	d.mu.Lock()
	d.tokens[req.SessionID] = tok
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.tokens, req.SessionID)
		d.mu.Unlock()
	}()
	recordFlowEvent := func(evCtx context.Context, kind, summary string, ts int64) error {
		if d.store == nil {
			return nil
		}
		summary = procutil.TruncateUTF8Bytes(procutil.ScrubSecrets(strings.TrimSpace(summary)), db.MaxEventSummaryBytes)
		seq, eerr := d.store.InsertEvent(evCtx, db.EventRecord{
			SessionID:   req.SessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        kind,
			SummaryText: summary,
			CreatedAt:   ts,
		})
		if eerr != nil {
			return eerr
		}
		if d.bus != nil {
			d.bus.Publish(notify.Event{
				Seq:       seq,
				SessionID: req.SessionID,
				TurnSeq:   turnSeq,
				Layer:     1,
				Kind:      kind,
				Summary:   summary,
				CreatedAt: ts,
			})
		}
		return nil
	}
	if strings.TrimSpace(req.Prompt) != "" {
		if eerr := recordFlowEvent(ctx, "user_message", req.Prompt, time.Now().Unix()); eerr != nil {
			return flow.AgentNodeResult{}, fmt.Errorf("daemon: record flow prompt event: %w", eerr)
		}
	}
	res, runErr := d.inner.RunAgentNode(ctx, req)
	retErr = runErr
	nowUnix := time.Now().Unix()
	if runErr != nil {
		transitioned := false
		if finalizeFlowSessionIdle != nil {
			transitioned = finalizeFlowSessionIdle(nowUnix, false)
		}
		if eerr := recordFlowEvent(context.Background(), "error", runErr.Error(), nowUnix); eerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("daemon: record flow error event: %w", eerr))
			if transitioned && d.bus != nil {
				publishFlowIdle(nowUnix)
			}
		}
	} else if strings.TrimSpace(res.Summary) != "" {
		transitioned := false
		if finalizeFlowSessionIdle != nil {
			transitioned = finalizeFlowSessionIdle(nowUnix, false)
		}
		if eerr := recordFlowEvent(context.Background(), "assistant_message", res.Summary, nowUnix); eerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("daemon: record flow assistant event: %w", eerr))
			if transitioned && d.bus != nil {
				publishFlowIdle(nowUnix)
			}
		}
	}
	return res, retErr
}

func (d *daemonFlowAgentRunner) SteerAgentNode(ctx context.Context, sessionID, text string) (acp.DeliveryResult, error) {
	return d.inner.SteerAgentNode(ctx, sessionID, text)
}

func (d *daemonFlowAgentRunner) StopAgentNode(ctx context.Context, sessionID string) error {
	if d.mcpSrv != nil {
		d.mcpSrv.UnregisterSession(sessionID)
	}
	return d.inner.StopAgentNode(ctx, sessionID)
}

func (d *daemonFlowAgentRunner) ActiveWorkerCount() int {
	return d.inner.ActiveWorkerCount()
}

type mcpExecAdapter struct {
	backend gate.ExecutionBackend
	store   *db.Store
}

func (a *mcpExecAdapter) SubmitOrRun(ctx context.Context, req mcp.ExecRequest) (mcp.ExecResult, error) {
	wt := strings.TrimSpace(req.WorktreePath)
	if wt == "" && a.store != nil && strings.TrimSpace(req.SessionID) != "" {
		var dbWT string
		if qerr := a.store.Reader().QueryRowContext(ctx, `SELECT worktree_path FROM sessions WHERE id = ?;`, req.SessionID).Scan(&dbWT); qerr == nil {
			wt = dbWT
		}
	}
	out, err := a.backend.SubmitOrRun(ctx, gate.ExecRequest{
		SessionID:    req.SessionID,
		WorktreePath: wt,
		Cmd:          req.Cmd,
		Backend:      req.Backend,
		LockClass:    req.LockClass,
		Kind:         "offload",
		Sandbox:      req.Sandbox,
	})
	var parts []string
	if out.Output != "" {
		parts = append(parts, out.Output)
	}
	if out.Stderr != "" {
		parts = append(parts, out.Stderr)
	}
	if strings.TrimSpace(out.InfraReason) != "" {
		parts = append(parts, out.InfraReason)
	}
	var combinedBuf strings.Builder
	for i, part := range parts {
		if i > 0 && !strings.HasSuffix(parts[i-1], "\n") {
			combinedBuf.WriteByte('\n')
		}
		combinedBuf.WriteString(part)
	}
	combined := combinedBuf.String()
	var retErr error
	if err != nil {
		var exitErr *exec.ExitError
		if out.Status != gate.ExecStatusFailed || !errors.As(err, &exitErr) {
			retErr = err
		}
	}
	return mcp.ExecResult{
		Status:          string(out.Status),
		ExitCode:        out.ExitCode,
		Output:          combined,
		JobID:           out.JobID,
		ExecutedBackend: out.ExecutedBackend,
		RoutingReason:   out.RoutingReason,
	}, retErr
}

type mcpEventAdapter struct {
	bus *notify.EventBus
}

func (a *mcpEventAdapter) Publish(ev mcp.EventNotification) {
	if a.bus == nil {
		return
	}
	layer := ev.Layer
	if layer <= 0 {
		layer = 1
	}
	createdAt := ev.CreatedAt
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}
	a.bus.Publish(notify.Event{
		Seq:       ev.Seq,
		SessionID: ev.SessionID,
		TurnSeq:   ev.TurnSeq,
		Layer:     layer,
		Kind:      ev.Kind,
		Summary:   ev.Summary,
		Payload:   ev.Payload,
		CreatedAt: createdAt,
	})
}

type daemonPeerMailboxAdapter struct {
	engine *flow.FlowEngine
}

var _ mcp.PeerMailboxProvider = (*daemonPeerMailboxAdapter)(nil)

func (a *daemonPeerMailboxAdapter) SendPeerMessage(
	ctx context.Context,
	callerSessionID, runID, fromNodeID, toNodeID, verdict, body string,
	maxRoundTrips int,
) (db.PeerMailboxMessage, error) {
	if a == nil || a.engine == nil {
		return db.PeerMailboxMessage{}, errors.New("daemon: nil flow engine for peer mailbox")
	}
	return a.engine.SendPeerMessage(ctx, callerSessionID, runID, fromNodeID, toNodeID, verdict, body, maxRoundTrips)
}

func (a *daemonPeerMailboxAdapter) ReadPeerMailbox(
	ctx context.Context,
	callerSessionID, runID, nodeID, sinceID string,
	limit int,
) ([]db.PeerMailboxMessage, error) {
	if a == nil || a.engine == nil {
		return nil, errors.New("daemon: nil flow engine for peer mailbox")
	}
	return a.engine.ReadPeerMailbox(ctx, callerSessionID, runID, nodeID, sinceID, limit)
}

type daemonFlowController struct {
	engine   *flow.FlowEngine
	bundle   config.Bundle
	store    *db.Store
	bus      *notify.EventBus
	bgCtx    context.Context
	bgCancel context.CancelFunc
	mu       sync.Mutex
	closed   bool
	wg       sync.WaitGroup
}

func newDaemonFlowController(engine *flow.FlowEngine, bundle config.Bundle, store *db.Store, bus *notify.EventBus) *daemonFlowController {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &daemonFlowController{
		engine:   engine,
		bundle:   bundle,
		store:    store,
		bus:      bus,
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
}

func (c *daemonFlowController) Shutdown() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.bgCancel()
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *daemonFlowController) ShutdownContext(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.closed = true
	c.bgCancel()
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.wg.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *daemonFlowController) tryAddBG() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.bgCtx.Err() != nil {
		return false
	}
	c.wg.Add(1)
	return true
}

func (c *daemonFlowController) isClosed() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed || c.bgCtx.Err() != nil
}

func normalizeRepoPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", false
	}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return "", false
		}
	}
	check := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(check); err == nil {
			base := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				base = filepath.Join(base, tail[i])
			}
			return filepath.Clean(base), true
		}
		if _, lerr := os.Lstat(check); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(check)
		if parent == check {
			return "", false
		}
		tail = append(tail, filepath.Base(check))
		check = parent
	}
}

func (c *daemonFlowController) projectByID(id string) (config.ProjectConfig, bool) {
	if c == nil {
		return config.ProjectConfig{}, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return config.ProjectConfig{}, false
	}
	if c.store != nil {
		var p config.ProjectConfig
		var tagsJSON string
		var pinned, planRounds, implRounds sql.NullInt64
		err := c.store.Reader().QueryRowContext(
			context.Background(),
			`SELECT id, monogram, category_glyph, display_name, root_path, capability_tags, accent_token, pinned_rank, plan_swarm_review_rounds, impl_swarm_review_rounds FROM projects WHERE id = ?;`,
			id,
		).Scan(&p.ID, &p.Monogram, &p.CategoryGlyph, &p.DisplayName, &p.RootPath, &tagsJSON, &p.AccentToken, &pinned, &planRounds, &implRounds)
		if err == nil {
			if tagsJSON != "" {
				if jerr := json.Unmarshal([]byte(tagsJSON), &p.CapabilityTags); jerr != nil {
					p.CapabilityTags = []string{}
				}
			}
			if p.CapabilityTags == nil {
				p.CapabilityTags = []string{}
			}
			if pinned.Valid {
				v := int(pinned.Int64)
				p.PinnedRank = &v
			}
			if planRounds.Valid {
				v := int(planRounds.Int64)
				p.PlanSwarmReviewRounds = &v
			}
			if implRounds.Valid {
				v := int(implRounds.Int64)
				p.ImplSwarmReviewRounds = &v
			}
			return p, true
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return config.ProjectConfig{}, false
		}
		deleted, derr := c.store.LoadDeletedProjectIDs(context.Background())
		if derr != nil || deleted[id] {
			return config.ProjectConfig{}, false
		}
	}
	for _, p := range c.bundle.Daemon.Projects {
		if strings.TrimSpace(p.ID) == id {
			return p, true
		}
	}
	return config.ProjectConfig{}, false
}

func loadLiveProjectRoots(ctx context.Context, store *db.Store) (map[string]string, error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT id, root_path FROM projects;`)
	if err != nil {
		return nil, err
	}
	roots := make(map[string]string)
	for rows.Next() {
		var pid, rootPath string
		if serr := rows.Scan(&pid, &rootPath); serr != nil {
			return nil, errors.Join(serr, rows.Close())
		}
		roots[strings.TrimSpace(pid)] = rootPath
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(rerr, rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	return roots, nil
}

func isWithinManagedRoot(rawCand, resolvedCand, rawRoot string) bool {
	if strings.TrimSpace(rawRoot) == "" {
		return false
	}
	cleanCand := filepath.Clean(strings.TrimSpace(rawCand))
	cleanRoot := filepath.Clean(strings.TrimSpace(rawRoot))
	if cleanRoot == string(filepath.Separator) {
		return false
	}
	evalRoot, ok := normalizeRepoPath(rawRoot)
	if !ok || evalRoot == string(filepath.Separator) {
		return false
	}
	if !strings.HasPrefix(resolvedCand, evalRoot+string(filepath.Separator)) {
		return false
	}
	return strings.HasPrefix(cleanCand, cleanRoot+string(filepath.Separator)) ||
		strings.HasPrefix(cleanCand, evalRoot+string(filepath.Separator))
}

func isAllowedManagedWorktreePath(bundle config.Bundle, store *db.Store, worktreePath string, allowScratch bool) bool {
	abs, ok := normalizeRepoPath(worktreePath)
	if !ok {
		return false
	}
	var seenInDB map[string]bool
	var deleted map[string]bool
	if store != nil {
		qCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		roots, err := loadLiveProjectRoots(qCtx, store)
		if err != nil {
			return false
		}
		seenInDB = make(map[string]bool, len(roots))
		for pid, rootPath := range roots {
			seenInDB[pid] = true
			if pAbs, pok := normalizeRepoPath(rootPath); pok && abs == pAbs {
				return true
			}
		}
		deleted, err = store.LoadDeletedProjectIDs(qCtx)
		if err != nil {
			return false
		}
	}
	for _, p := range bundle.Daemon.Projects {
		pid := strings.TrimSpace(p.ID)
		if seenInDB[pid] || deleted[pid] {
			continue
		}
		if pAbs, pok := normalizeRepoPath(p.RootPath); pok && abs == pAbs {
			return true
		}
	}
	if dataDir := strings.TrimSpace(bundle.Daemon.DataDir); dataDir != "" {
		if isWithinManagedRoot(worktreePath, abs, filepath.Join(dataDir, "worktrees")) {
			return true
		}
		if allowScratch && isWithinManagedRoot(worktreePath, abs, filepath.Join(dataDir, "scratch")) {
			return true
		}
	}
	return false
}

func (c *daemonFlowController) isAllowedRepoPath(repoPath string) bool {
	if c == nil {
		return false
	}
	return isAllowedManagedWorktreePath(c.bundle, c.store, repoPath, false)
}

func validateFlowNodeModelSpec(bundle config.Bundle, nodeID, kind, label, engineID, modelID, effort string) error {
	if effort != "" && !config.IsValidEffortLevel(effort) {
		return fmt.Errorf("node %q invalid %seffort %q (must be low, medium, high, xhigh, or max)", nodeID, label, effort)
	}
	if engineID == "" && modelID == "" {
		return nil
	}
	if engineID != "" {
		if _, ok := bundle.Engines.Engines[engineID]; !ok {
			return fmt.Errorf("node %q references unknown %sengine %q", nodeID, label, engineID)
		}
	}
	if modelID != "" {
		if err := checkDisallowedFlowModel(modelID, bundle.Routing.DisallowModels); err != nil {
			return fmt.Errorf("node %q invalid %smodel: %w", nodeID, label, err)
		}
	}
	if kind != "" && kind != flow.NodeKindAgent {
		return nil
	}
	var base flowBindingSnapshot
	if impl, ok := bundle.Routing.Roles[config.RoleImplementer]; ok {
		base = flowBindingSnapshot{
			binding: impl,
			engSpec: bundle.Engines.Engines[impl.Engine],
			prof:    bundle.Profiles[impl.BehaviorProfile],
			effort:  resolveRoleDefaultEffort(&bundle, impl),
		}
	}
	if _, err := applyFlowBindingOverride(bundle, nil, base, engineID, modelID, effort); err != nil {
		return fmt.Errorf("node %q invalid %smodel configuration: %w", nodeID, label, err)
	}
	return nil
}

func (c *daemonFlowController) prepareNodeSpecs(rawNodes []mcp.FlowNodeSpec, defaultProjectID string) ([]flow.NodeSpec, error) {
	nodes := make([]flow.NodeSpec, len(rawNodes))
	for i, n := range rawNodes {
		pid := strings.TrimSpace(n.ProjectID)
		if pid == "" && defaultProjectID != "" {
			pid = defaultProjectID
		}
		var projCfg config.ProjectConfig
		hasProj := false
		if pid != "" {
			pc, ok := c.projectByID(pid)
			if !ok {
				return nil, fmt.Errorf("node %q references unknown project_id %q", n.ID, pid)
			}
			projCfg = pc
			hasProj = true
		}
		repoPath := strings.TrimSpace(n.RepoPath)
		if repoPath == "" && hasProj && strings.TrimSpace(projCfg.RootPath) != "" {
			repoPath = strings.TrimSpace(projCfg.RootPath)
		}
		if repoPath != "" && !c.isAllowedRepoPath(repoPath) {
			return nil, fmt.Errorf("node %q repo_path must match a configured project or managed worktree", n.ID)
		}
		nodeID := strings.TrimSpace(n.ID)
		kind := strings.TrimSpace(n.Kind)
		engineID := strings.TrimSpace(n.Engine)
		modelID := strings.TrimSpace(n.Model)
		effort := strings.TrimSpace(n.Effort)
		fbEngineID := strings.TrimSpace(n.FallbackEngine)
		fbModelID := strings.TrimSpace(n.FallbackModel)
		fbEffort := strings.TrimSpace(n.FallbackEffort)
		if err := validateFlowNodeModelSpec(c.bundle, nodeID, kind, "", engineID, modelID, effort); err != nil {
			return nil, err
		}
		if err := validateFlowNodeModelSpec(c.bundle, nodeID, kind, "fallback_", fbEngineID, fbModelID, fbEffort); err != nil {
			return nil, err
		}
		nodes[i] = flow.NodeSpec{
			ID:               nodeID,
			Kind:             kind,
			ProjectID:        pid,
			RepoPath:         repoPath,
			LockClass:        strings.TrimSpace(n.LockClass),
			Backend:          strings.TrimSpace(n.Backend),
			Title:            strings.TrimSpace(n.Title),
			PromptSpec:       n.PromptSpec,
			Argv:             append([]string(nil), n.Argv...),
			Env:              n.Env,
			ResourceLock:     strings.TrimSpace(n.ResourceLock),
			DependsOn:        append([]string(nil), n.DependsOn...),
			EngineID:         engineID,
			ModelID:          modelID,
			Effort:           effort,
			FallbackEngineID: fbEngineID,
			FallbackModelID:  fbModelID,
			FallbackEffort:   fbEffort,
		}
	}
	return nodes, nil
}

func (c *daemonFlowController) launchResumeAsync(runID string) {
	if c == nil || c.engine == nil || c.isClosed() {
		return
	}
	rv, err := c.engine.GetRun(c.bgCtx, runID)
	if err != nil {
		return
	}
	hasQueued := false
	for _, nv := range rv.Nodes {
		if nv.Status == "queued" {
			hasQueued = true
			break
		}
	}
	if !hasQueued {
		return
	}
	originSessionID := ""
	if rv.OriginSessionID != nil {
		originSessionID = strings.TrimSpace(*rv.OriginSessionID)
	}
	if !c.tryAddBG() {
		return
	}
	go func() {
		defer c.wg.Done()
		if rerr := c.engine.ResumeRun(c.bgCtx, runID); rerr != nil && !errors.Is(rerr, context.Canceled) && !errors.Is(rerr, flow.ErrFlowRunAlreadyRunning) {
			if c.bus != nil {
				c.bus.Publish(notify.Event{
					SessionID: originSessionID,
					Kind:      "flow_progress",
					Summary:   procutil.ScrubSecrets(fmt.Sprintf("flow %s resume error: %v", runID, rerr)),
					Payload:   runID,
					CreatedAt: time.Now().Unix(),
				})
			}
		}
	}()
}

func (c *daemonFlowController) CreateAndStart(ctx context.Context, req mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	if c.engine == nil {
		return mcp.FlowRunInfo{}, errors.New("flow engine not configured")
	}
	if c.isClosed() {
		return mcp.FlowRunInfo{}, errors.New("flow controller is shutting down")
	}
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		if _, ok := c.projectByID(strings.TrimSpace(*req.PrimaryProjectID)); !ok {
			return mcp.FlowRunInfo{}, fmt.Errorf("unknown primary_project_id %q", *req.PrimaryProjectID)
		}
	}
	for _, lid := range req.LinkedProjectIDs {
		lid = strings.TrimSpace(lid)
		if lid == "" {
			continue
		}
		if _, ok := c.projectByID(lid); !ok {
			return mcp.FlowRunInfo{}, fmt.Errorf("unknown linked_project_id %q", lid)
		}
	}

	nodes, err := c.prepareNodeSpecs(req.Nodes, "")
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	edges := make([]flow.EdgeSpec, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = flow.EdgeSpec{From: strings.TrimSpace(e.From), To: strings.TrimSpace(e.To)}
	}
	var originPtr *string
	if sid := strings.TrimSpace(req.OriginSessionID); sid != "" {
		originPtr = &sid
	}

	rv, err := c.engine.CreateRun(ctx, flow.RunSpec{
		PrimaryProjectID: req.PrimaryProjectID,
		LinkedProjectIDs: req.LinkedProjectIDs,
		OriginSessionID:  originPtr,
		Title:            req.Title,
		Nodes:            nodes,
		Edges:            edges,
	})
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	if req.Start && c.tryAddBG() {
		runID := rv.ID
		go func() {
			defer c.wg.Done()
			if _, eerr := c.engine.ExecuteRun(c.bgCtx, runID); eerr != nil && !errors.Is(eerr, context.Canceled) {
				if c.bus != nil {
					c.bus.Publish(notify.Event{
						SessionID: req.OriginSessionID,
						Kind:      "flow_progress",
						Summary:   procutil.ScrubSecrets(fmt.Sprintf("flow %s error: %v", runID, eerr)),
						Payload:   runID,
						CreatedAt: time.Now().Unix(),
					})
				}
			}
		}()
	}
	return c.toFlowRunInfo(ctx, rv), nil
}

func (c *daemonFlowController) AddNodes(ctx context.Context, req mcp.FlowAddNodesRequest) (mcp.FlowRunInfo, error) {
	if c.engine == nil {
		return mcp.FlowRunInfo{}, errors.New("flow engine not configured")
	}
	existing, err := c.engine.GetRun(ctx, req.RunID)
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	defaultProjectID := ""
	if existing.PrimaryProjectID != nil {
		defaultProjectID = strings.TrimSpace(*existing.PrimaryProjectID)
	}
	nodes, err := c.prepareNodeSpecs(req.Nodes, defaultProjectID)
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	edges := make([]flow.EdgeSpec, len(req.Edges))
	for i, e := range req.Edges {
		edges[i] = flow.EdgeSpec{From: strings.TrimSpace(e.From), To: strings.TrimSpace(e.To)}
	}
	rv, injectedLive, err := c.engine.AddNodes(ctx, req.RunID, nodes, edges)
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	if req.Start && !injectedLive {
		c.launchResumeAsync(req.RunID)
	}
	return c.toFlowRunInfo(ctx, rv), nil
}

func (c *daemonFlowController) ListRuns(ctx context.Context, activeOnly bool, originSessionID string) ([]mcp.FlowRunSummary, error) {
	if c.store == nil {
		return nil, errors.New("store not configured")
	}
	var where []string
	var args []any
	if activeOnly {
		where = append(where, "status IN ('queued', 'running', 'failed')")
	}
	if sid := strings.TrimSpace(originSessionID); sid != "" {
		where = append(where, "origin_session_id = ?")
		args = append(args, sid)
	}
	q := `SELECT id, primary_project_id, origin_session_id, title, current_wave, total_waves, status, created_at, finished_at FROM flow_runs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at DESC LIMIT 100;"
	rows, err := c.store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []mcp.FlowRunSummary
	for rows.Next() {
		var s mcp.FlowRunSummary
		var proj, orig sql.NullString
		var fin sql.NullInt64
		if serr := rows.Scan(&s.ID, &proj, &orig, &s.Title, &s.CurrentWave, &s.TotalWaves, &s.Status, &s.CreatedAt, &fin); serr != nil {
			return nil, errors.Join(serr, rows.Close())
		}
		if proj.Valid && proj.String != "" {
			v := proj.String
			s.PrimaryProjectID = &v
		}
		if orig.Valid && orig.String != "" {
			v := orig.String
			s.OriginSessionID = &v
		}
		if fin.Valid {
			v := fin.Int64
			s.FinishedAt = &v
		}
		out = append(out, s)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(rerr, rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, cerr
	}
	return out, nil
}

func (c *daemonFlowController) GetRun(ctx context.Context, runID string) (mcp.FlowRunInfo, error) {
	if c.engine == nil {
		return mcp.FlowRunInfo{}, errors.New("flow engine not configured")
	}
	rv, err := c.engine.GetRun(ctx, runID)
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	return c.toFlowRunInfo(ctx, rv), nil
}

func isFlowRunDone(info mcp.FlowRunInfo, stopOnFailure bool) bool {
	switch info.Status {
	case "completed", "failed", "cancelled":
		return true
	}
	if stopOnFailure {
		for _, n := range info.Nodes {
			if (n.Status == "failed" || n.Status == "infra_error") && n.ResolutionState == flow.ResolutionUnresolved {
				return true
			}
		}
	}
	return false
}

func (c *daemonFlowController) WaitRun(ctx context.Context, runID string, timeout time.Duration, stopOnFailure bool) (mcp.FlowRunInfo, error) {
	info, err := c.GetRun(ctx, runID)
	if err != nil {
		return mcp.FlowRunInfo{}, err
	}
	if isFlowRunDone(info, stopOnFailure) {
		return info, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var sub *notify.Subscription
	var subCh <-chan notify.Event
	if c.bus != nil {
		sub = c.bus.Subscribe(64)
		defer sub.Close()
		subCh = sub.C()
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			latest, gerr := c.GetRun(context.Background(), runID)
			if gerr != nil {
				return info, waitCtx.Err()
			}
			return latest, nil
		case ev, ok := <-subCh:
			if !ok {
				subCh = nil
				continue
			}
			if ev.Kind != "flow_progress" && ev.Kind != "flow_node_done" {
				continue
			}
		case <-ticker.C:
		}
		latest, gerr := c.GetRun(waitCtx, runID)
		if gerr != nil {
			if waitCtx.Err() != nil {
				return info, nil
			}
			return mcp.FlowRunInfo{}, gerr
		}
		info = latest
		if isFlowRunDone(info, stopOnFailure) {
			return info, nil
		}
	}
}

func (c *daemonFlowController) NodeAction(ctx context.Context, req mcp.FlowNodeActionRequest) (mcp.FlowNodeActionResult, error) {
	if c.engine == nil {
		return mcp.FlowNodeActionResult{}, errors.New("flow engine not configured")
	}
	switch req.Action {
	case "steer":
		dr, err := c.engine.SteerNode(ctx, req.RunID, req.NodeID, req.Text)
		if err != nil {
			return mcp.FlowNodeActionResult{}, err
		}
		return mcp.FlowNodeActionResult{
			RunID:    req.RunID,
			NodeID:   req.NodeID,
			Action:   req.Action,
			Delivery: dr.Mode,
			QueueID:  dr.QueueID,
		}, nil
	case "retry":
		nv, err := c.engine.RetryNode(ctx, req.RunID, req.NodeID)
		if err != nil {
			return mcp.FlowNodeActionResult{}, errors.New(procutil.ScrubSecrets(err.Error()))
		}
		if nv.Status == "done" {
			c.launchResumeAsync(req.RunID)
		}
		return mcp.FlowNodeActionResult{
			RunID:           req.RunID,
			NodeID:          req.NodeID,
			Action:          req.Action,
			Status:          nv.Status,
			ResolutionState: nv.ResolutionState,
		}, nil
	case "skip":
		reason := strings.TrimSpace(procutil.ScrubSecrets(req.Reason))
		if err := c.engine.SkipNodeWithReason(ctx, req.RunID, req.NodeID, flow.SkipActorMCP, reason); err != nil {
			return mcp.FlowNodeActionResult{}, err
		}
		c.launchResumeAsync(req.RunID)
		return mcp.FlowNodeActionResult{
			RunID:  req.RunID,
			NodeID: req.NodeID,
			Action: req.Action,
			Status: "skipped",
		}, nil
	case "cancel":
		if err := c.engine.StopNode(ctx, req.RunID, req.NodeID); err != nil {
			return mcp.FlowNodeActionResult{}, err
		}
		return mcp.FlowNodeActionResult{
			RunID:  req.RunID,
			NodeID: req.NodeID,
			Action: req.Action,
			Status: "canceled",
		}, nil
	case "ack":
		if err := c.engine.AckNode(ctx, req.RunID, req.NodeID); err != nil {
			return mcp.FlowNodeActionResult{}, err
		}
		return mcp.FlowNodeActionResult{
			RunID:           req.RunID,
			NodeID:          req.NodeID,
			Action:          req.Action,
			ResolutionState: flow.ResolutionAcked,
		}, nil
	default:
		return mcp.FlowNodeActionResult{}, fmt.Errorf("unsupported flow node action %q", req.Action)
	}
}

func (c *daemonFlowController) CancelRun(ctx context.Context, runID string) error {
	if c.engine == nil {
		return errors.New("flow engine not configured")
	}
	return c.engine.CancelRun(ctx, runID)
}

func (c *daemonFlowController) ActiveRunForSession(ctx context.Context, sessionID string) (string, error) {
	if c.store == nil || strings.TrimSpace(sessionID) == "" {
		return "", nil
	}
	var runID sql.NullString
	if err := c.store.Reader().QueryRowContext(ctx,
		`SELECT active_flow_run_id FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&runID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(runID.String), nil
}

func (c *daemonFlowController) toFlowRunInfo(ctx context.Context, rv flow.RunView) mcp.FlowRunInfo {
	nodes := make([]mcp.FlowNodeInfo, len(rv.Nodes))
	for i, n := range rv.Nodes {
		var lastSummary string
		if c.store != nil && n.WorkerSessionID != nil && strings.TrimSpace(*n.WorkerSessionID) != "" {
			var txt string
			if err := c.store.Reader().QueryRowContext(ctx,
				`SELECT summary_text FROM events WHERE session_id = ? AND kind = 'assistant_message' ORDER BY seq DESC LIMIT 1;`,
				*n.WorkerSessionID,
			).Scan(&txt); err == nil {
				lastSummary = procutil.TruncateUTF8Bytes(procutil.ScrubSecrets(strings.TrimSpace(txt)), 1024)
			}
		}
		if lastSummary == "" && strings.TrimSpace(n.OutputExcerpt) != "" {
			lastSummary = procutil.TruncateUTF8Bytes(procutil.ScrubSecrets(strings.TrimSpace(n.OutputExcerpt)), 1024)
		}
		var startedAt, finishedAt *int64
		if n.StartedAt > 0 {
			v := n.StartedAt
			startedAt = &v
		}
		if n.FinishedAt > 0 {
			v := n.FinishedAt
			finishedAt = &v
		}
		var exitCode *int
		if n.ExitCode != nil {
			v := *n.ExitCode
			exitCode = &v
		}
		nodes[i] = mcp.FlowNodeInfo{
			ID:                      n.ID,
			WaveIndex:               n.WaveIndex,
			Kind:                    n.Kind,
			ProjectID:               n.ProjectID,
			RepoPath:                n.RepoPath,
			WorktreePath:            n.WorktreePath,
			LockClass:               n.LockClass,
			Backend:                 n.Backend,
			ResourceLock:            n.ResourceLock,
			Engine:                  n.EngineID,
			Model:                   n.ModelID,
			Effort:                  n.Effort,
			FallbackEngine:          n.FallbackEngineID,
			FallbackModel:           n.FallbackModelID,
			FallbackEffort:          n.FallbackEffort,
			Title:                   n.Title,
			WorkerSessionID:         n.WorkerSessionID,
			Status:                  n.Status,
			ResolutionState:         n.ResolutionState,
			ConsecutiveGateFailures: n.ConsecutiveGateFailures,
			ErrorSummary:            procutil.ScrubSecrets(n.ErrorSummary),
			LastSummary:             lastSummary,
			StartedAt:               startedAt,
			FinishedAt:              finishedAt,
			ExitCode:                exitCode,
			GitBranch:               n.GitBranch,
		}
	}
	edges := make([]mcp.FlowEdgeSpec, len(rv.Edges))
	for i, e := range rv.Edges {
		edges[i] = mcp.FlowEdgeSpec{From: e.From, To: e.To}
	}
	var originSessionID *string
	if rv.OriginSessionID != nil {
		if trimmed := strings.TrimSpace(*rv.OriginSessionID); trimmed != "" {
			originSessionID = &trimmed
		}
	}
	return mcp.FlowRunInfo{
		ID:              rv.ID,
		OriginSessionID: originSessionID,
		Title:           rv.Title,
		CurrentWave:     rv.CurrentWave,
		TotalWaves:      rv.TotalWaves,
		Status:          rv.Status,
		CreatedAt:       rv.CreatedAt,
		FinishedAt:      rv.FinishedAt,
		Nodes:           nodes,
		Edges:           edges,
	}
}

func newDaemonSwarmEngine(
	bundle config.Bundle,
	store *db.Store,
	stack *executionStack,
	broker *policy.Broker,
	bus *notify.EventBus,
	configDir, ipcSock, aceBin string,
) *swarm.SwarmEngine {
	return newDaemonSwarmEngineWithProviders(bundle, store, stack, broker, bus, configDir, ipcSock, aceBin, nil, nil)
}

func newDaemonSwarmEngineWithProviders(
	bundle config.Bundle,
	store *db.Store,
	stack *executionStack,
	broker *policy.Broker,
	bus *notify.EventBus,
	configDir, ipcSock, aceBin string,
	settingsProvider func() config.UserSettings,
	profileProvider func() map[string]config.ModelBehaviorProfile,
) *swarm.SwarmEngine {
	var (
		acpMgr     *acp.WorkerManager
		mcpSrv     *mcp.Server
		quotaGuard quota.Guard
	)
	if stack != nil {
		acpMgr = stack.acpMgr
		mcpSrv = stack.mcpSrv
		quotaGuard = stack.quotaGuard
		if broker == nil {
			broker = stack.broker
		}
	}
	if strings.TrimSpace(aceBin) == "" {
		aceBin = "ace-lab"
	}
	if strings.TrimSpace(ipcSock) == "" && strings.TrimSpace(bundle.Daemon.RuntimeDir) != "" {
		ipcSock = filepath.Join(bundle.Daemon.RuntimeDir, "ipc.sock")
	}

	resolveProjectPath := func(projectID string) string {
		pid := strings.TrimSpace(projectID)
		if pid == "" {
			return ""
		}
		if store != nil {
			qCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var rootPath string
			err := store.Reader().QueryRowContext(qCtx,
				`SELECT COALESCE(root_path, '') FROM projects WHERE id = ?;`,
				pid,
			).Scan(&rootPath)
			if err == nil {
				return strings.TrimSpace(rootPath)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					log.Printf("daemon: swarm resolve project path %s: %v", pid, err)
				}
				return ""
			}
			deleted, derr := store.LoadDeletedProjectIDs(qCtx)
			if derr != nil {
				if !errors.Is(derr, context.Canceled) && !errors.Is(derr, context.DeadlineExceeded) {
					log.Printf("daemon: swarm check deleted project %s: %v", pid, derr)
				}
				return ""
			}
			if deleted[pid] {
				return ""
			}
		}
		for _, p := range bundle.Daemon.Projects {
			if strings.TrimSpace(p.ID) == pid {
				return strings.TrimSpace(p.RootPath)
			}
		}
		return ""
	}

	validateWorktreePath := func(worktreePath string) error {
		if isAllowedManagedWorktreePath(bundle, store, worktreePath, true) {
			return nil
		}
		return errors.New("worktree_path must match a configured project root, managed worktree, or managed scratch directory")
	}

	staticPrefixBuilder := func(projectID, worktreePath string, profile config.ModelBehaviorProfile) string {
		loaded, err := knowledge.LoadSessionKnowledgeForProject(
			bundle.Daemon.KnowledgeDir,
			configDir,
			strings.TrimSpace(worktreePath),
			strings.TrimSpace(projectID),
			knowledge.LoadOptions{OwnerProfileFile: strings.TrimSpace(bundle.Daemon.OwnerProfileFile)},
		)
		if err != nil {
			log.Printf("daemon: swarm load session knowledge (project=%s): %v", projectID, err)
			return profile.PromptOverlay.StaticPrefixAddendum
		}
		return knowledge.BuildKnowledgeStaticPrefix(profile.PromptOverlay.StaticPrefixAddendum, loaded, false)
	}

	return swarm.NewSwarmEngine(swarm.Options{
		DB:                   store,
		ACP:                  acpMgr,
		MCP:                  mcpSrv,
		Policy:               broker,
		ValidateWorktreePath: validateWorktreePath,
		Quota:                quotaGuard,
		Bus:                  bus,
		SwarmCfg:             bundle.Daemon.Swarm,
		Engines:              bundle.Engines,
		Routing:              bundle.Routing,
		Profiles:             bundle.Profiles,
		SettingsProvider:     settingsProvider,
		ProfileProvider:      profileProvider,
		ResolveProjectPath:   resolveProjectPath,
		StaticPrefixBuilder:  staticPrefixBuilder,
		RuntimeDir:           bundle.Daemon.RuntimeDir,
		ACECommand:           aceBin,
		IPCSock:              ipcSock,
		KnowledgeDir:         bundle.Daemon.KnowledgeDir,
		VendorSkillsDir:      bundle.Daemon.VendorSkillsDir,
		Clock:                config.RealClock{},
		ChildSlotCapacity:    acpMgr.AvailableChildSlots,
	})
}

// daemonSwarmReviewAdapter adapts the swarm engine to gate.SwarmReviewRunner so the gate
// runner can run a lens-only review swarm concurrently with Stage 1 of the 2-stage review.
type daemonSwarmReviewAdapter struct {
	engine           *swarm.SwarmEngine
	bundle           config.Bundle
	settingsProvider func() config.UserSettings
}

var _ gate.SwarmReviewRunner = (*daemonSwarmReviewAdapter)(nil)

func (a *daemonSwarmReviewAdapter) resolveReviewWorkerCount(preset string) *int {
	isACPEngine := func(engineID string) bool {
		spec := a.bundle.Engines.Engines[strings.TrimSpace(engineID)]
		kind := strings.TrimSpace(spec.Kind)
		return kind == "" || kind == "acp_stdio"
	}

	if a.settingsProvider != nil {
		eff, _, overridden, _, ok := config.ResolveFeatureBinding(&a.bundle, a.settingsProvider(), config.FeatureSlotSwarmLens)
		if ok && overridden {
			if isACPEngine(eff.Engine) {
				wc := 1
				return &wc
			}
			return nil
		}
	}

	presetCfg := a.bundle.Daemon.Swarm.Presets[preset]
	defaultRole := config.RoleFast
	switch preset {
	case "review", "final_review":
		defaultRole = config.RoleReviewer
	case "explore":
		defaultRole = config.RoleFast
	default:
		if strings.TrimSpace(presetCfg.Kind) == "review" {
			defaultRole = config.RoleReviewer
		}
	}

	// When swarm_lens is not overridden, review lenses that resolve to the
	// baseline RoleReviewer binding follow the review feature slot, so a
	// FeatureSlotReview override pointing at an ACP engine must also enforce
	// the single-worker ACP cap.
	revEff := config.RoleBinding{}
	revBase := config.RoleBinding{}
	revOverridden := false
	revOK := false
	if a.settingsProvider != nil {
		revEff, revBase, revOverridden, _, revOK = config.ResolveFeatureBinding(&a.bundle, a.settingsProvider(), config.FeatureSlotReview)
	}
	reviewPreset := defaultRole == config.RoleReviewer
	reviewSlotNeedsACP := func(engineID, modelID string) bool {
		if !reviewPreset || !revOK || !revOverridden {
			return false
		}
		if strings.TrimSpace(revBase.Model) == "" {
			return false
		}
		if strings.TrimSpace(modelID) != strings.TrimSpace(revBase.Model) {
			return false
		}
		if baseEngine := strings.TrimSpace(revBase.Engine); baseEngine != "" && strings.TrimSpace(engineID) != baseEngine {
			return false
		}
		return isACPEngine(revEff.Engine)
	}

	if len(presetCfg.Lenses) == 0 {
		fallbackBinding := a.bundle.Routing.Roles[defaultRole]
		fallbackEngine := strings.TrimSpace(fallbackBinding.Engine)
		if isACPEngine(fallbackEngine) || reviewSlotNeedsACP(fallbackEngine, fallbackBinding.Model) {
			wc := 1
			return &wc
		}
		return nil
	}

	for _, lens := range presetCfg.Lenses {
		lensEngine := strings.TrimSpace(lens.Engine)
		lensModel := strings.TrimSpace(lens.Model)
		role := config.RoleID(strings.TrimSpace(string(lens.Role)))
		if role == "" {
			role = defaultRole
		}
		roleBinding := a.bundle.Routing.Roles[role]
		if lensEngine == "" {
			lensEngine = strings.TrimSpace(roleBinding.Engine)
		}
		if lensModel == "" {
			lensModel = strings.TrimSpace(roleBinding.Model)
		}
		if isACPEngine(lensEngine) || reviewSlotNeedsACP(lensEngine, lensModel) {
			wc := 1
			return &wc
		}
	}
	return nil
}

func (a *daemonSwarmReviewAdapter) RunReviewSwarm(ctx context.Context, req gate.SwarmReviewRequest) (gate.SwarmReviewResult, error) {
	if a == nil || a.engine == nil {
		return gate.SwarmReviewResult{}, errors.New("daemon: swarm engine unavailable")
	}
	preset := strings.TrimSpace(req.Preset)
	if preset == "" {
		preset = "review"
	}

	// Resolve effective lens engines so ACP subprocess lenses are capped to a single worker
	// while pure openai_http presets keep full lens concurrency.
	workerCount := a.resolveReviewWorkerCount(preset)

	includeAnchor := false
	info, err := a.engine.StartRun(ctx, mcp.SwarmStartRequest{
		OriginSessionID:  req.OriginSessionID,
		PrimaryProjectID: req.PrimaryProjectID,
		WorktreePath:     req.WorktreePath,
		Preset:           preset,
		Goal:             req.Goal,
		WorkerCount:      workerCount,
		IncludeAnchor:    &includeAnchor,
		Wait:             true,
	})
	if err != nil {
		return gate.SwarmReviewResult{}, err
	}

	var digest swarm.Digest
	if len(info.Digest) > 0 {
		if uerr := json.Unmarshal(info.Digest, &digest); uerr != nil {
			log.Printf("daemon: review swarm %s digest decode failed: %v", info.ID, uerr)
		}
	}

	// Every digest finding is forwarded with its mechanical verification status intact;
	// internal/gate independently decides admissibility and never trusts these claims.
	candidates := make([]swarm.ConsensusFinding, 0, len(digest.ConsensusFindings)+len(digest.RejectedFindings))
	candidates = append(candidates, digest.ConsensusFindings...)
	candidates = append(candidates, digest.RejectedFindings...)
	findings := make([]gate.SwarmReviewFinding, 0, len(candidates))
	for _, f := range candidates {
		findings = append(findings, gate.SwarmReviewFinding{
			Severity:           f.Severity,
			FilePath:           f.FilePath,
			Title:              f.Title,
			Detail:             f.Detail,
			VerificationStatus: f.VerificationStatus,
			LineStart:          f.LineStart,
		})
	}
	return gate.SwarmReviewResult{
		RunID:    info.ID,
		Status:   info.Status,
		Summary:  digest.Summary,
		Findings: findings,
	}, nil
}
