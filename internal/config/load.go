package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/BurntSushi/toml"
)

// DecodeStrictTOML decodes path into dst and rejects any unrecognized TOML keys via meta.Undecoded().
func DecodeStrictTOML[T any](path string, dst *T) (toml.MetaData, error) {
	meta, err := toml.DecodeFile(path, dst)
	if err != nil {
		return meta, fmt.Errorf("%s: toml decode: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return meta, fmt.Errorf("%s: %w: %s", path, ErrUnknownTOMLKeys, strings.Join(keys, ", "))
	}
	return meta, nil
}

func anchorOwnerProfileFile(path, baseDir string) string {
	for _, r := range path {
		if r == 0 || unicode.IsControl(r) {
			return path
		}
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	if !filepath.IsAbs(trimmed) {
		return filepath.Join(baseDir, trimmed)
	}
	return trimmed
}

// LoadDaemonConfig decodes config.toml strictly, applies defaults for omitted keys, and validates DaemonConfig.
func LoadDaemonConfig(path string) (DaemonConfig, error) {
	var raw rawDaemonConfig
	meta, err := DecodeStrictTOML(path, &raw)
	if err != nil {
		return DaemonConfig{}, err
	}
	cfg := raw.toDaemonConfig(meta, true)
	cfg.OwnerProfileFile = anchorOwnerProfileFile(cfg.OwnerProfileFile, filepath.Dir(path))
	if err := ValidateDaemonConfig(&cfg); err != nil {
		return DaemonConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := validateLearningConfig(cfg.Learning); err != nil {
		return DaemonConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// LoadEnginesConfig decodes engines.toml strictly and validates EnginesConfig.
func LoadEnginesConfig(path string) (EnginesConfig, error) {
	var cfg EnginesConfig
	if _, err := DecodeStrictTOML(path, &cfg); err != nil {
		return EnginesConfig{}, err
	}
	normalizeEnginesConfig(&cfg)
	if err := ValidateEnginesConfig(&cfg); err != nil {
		return EnginesConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func normalizeEngineSpec(spec EngineSpec) EngineSpec {
	spec.Kind = strings.TrimSpace(spec.Kind)
	if spec.Kind == "" {
		spec.Kind = "acp_stdio"
	}
	if spec.Kind == "openai_http" {
		if spec.MaxConcurrentRequests == 0 {
			spec.MaxConcurrentRequests = 8
		}
		if spec.DefaultMaxTokens == 0 {
			spec.DefaultMaxTokens = 32768
		}
		if spec.ReadOnlyMaxTokens == 0 {
			spec.ReadOnlyMaxTokens = 16384
		}
		if spec.ActivityTimeoutS == 0 {
			spec.ActivityTimeoutS = 300
		}
	}
	if len(spec.PreTurnCommand) > 0 && spec.PreTurnTimeoutS == 0 {
		spec.PreTurnTimeoutS = 30
	}
	if len(spec.HealthCommand) > 0 && spec.HealthTimeoutS == 0 {
		spec.HealthTimeoutS = 10
	}
	return spec
}

func normalizeEnginesConfig(cfg *EnginesConfig) {
	for id, spec := range cfg.Engines {
		cfg.Engines[id] = normalizeEngineSpec(spec)
	}
}

// LoadRoutingConfig decodes routing.toml strictly and validates standalone routing invariants.
func LoadRoutingConfig(path string) (RoutingConfig, error) {
	var cfg RoutingConfig
	if _, err := DecodeStrictTOML(path, &cfg); err != nil {
		return RoutingConfig{}, err
	}
	if err := ValidateRoutingStandalone(&cfg); err != nil {
		return RoutingConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// LoadRawProfile decodes a single models/*.toml file strictly while preserving key presence.
func LoadRawProfile(path string) (RawModelBehaviorProfile, error) {
	var raw RawModelBehaviorProfile
	if _, err := DecodeStrictTOML(path, &raw); err != nil {
		return RawModelBehaviorProfile{}, err
	}
	raw.SourcePath = path
	return raw, nil
}

type rawProfileFile struct {
	RawModelBehaviorProfile
	Profiles []RawModelBehaviorProfile `toml:"profiles"`
}

// LoadRawProfiles decodes either a single-profile models/*.toml file (top-level profile_id)
// or a multi-profile file containing [[profiles]] entries, rejecting unknown keys, empty
// [[profiles]] definitions, and files that mix [[profiles]] with top-level profile fields.
func LoadRawProfiles(path string) ([]RawModelBehaviorProfile, error) {
	var doc rawProfileFile
	meta, err := DecodeStrictTOML(path, &doc)
	if err != nil {
		return nil, err
	}
	if meta.IsDefined("profiles") {
		for _, key := range meta.Keys() {
			if len(key) > 0 && key[0] != "profiles" {
				return nil, fmt.Errorf("%s: %w: cannot mix [[profiles]] with top-level profile key %q", path, ErrInvalidConfig, key.String())
			}
		}
		if len(doc.Profiles) == 0 {
			return nil, fmt.Errorf("%s: %w: profiles array must be non-empty", path, ErrInvalidConfig)
		}
		for i := range doc.Profiles {
			if doc.Profiles[i].ProfileID == nil || strings.TrimSpace(*doc.Profiles[i].ProfileID) == "" {
				return nil, fmt.Errorf("%s: %w: profiles[%d].profile_id is required", path, ErrInvalidConfig, i)
			}
			doc.Profiles[i].SourcePath = path
		}
		return doc.Profiles, nil
	}
	doc.SourcePath = path
	return []RawModelBehaviorProfile{doc.RawModelBehaviorProfile}, nil
}

// LoadProjectRepoConfig decodes .ace/project.toml strictly, applies defaults, and validates it.
func LoadProjectRepoConfig(path string) (ProjectRepoConfig, error) {
	var cfg ProjectRepoConfig
	if _, err := DecodeStrictTOML(path, &cfg); err != nil {
		return ProjectRepoConfig{}, err
	}
	for i := range cfg.Gates {
		if cfg.Gates[i].Backend == "" {
			cfg.Gates[i].Backend = "default"
		}
		if cfg.Gates[i].LockClass == "" {
			cfg.Gates[i].LockClass = "light"
		}
	}
	for i := range cfg.VisualChecks {
		if cfg.VisualChecks[i].Backend == "" {
			cfg.VisualChecks[i].Backend = "default"
		}
		if cfg.VisualChecks[i].LockClass == "" {
			cfg.VisualChecks[i].LockClass = "heavy"
		}
		if cfg.VisualChecks[i].OnInfraError == "" {
			cfg.VisualChecks[i].OnInfraError = "block_no_strike"
		}
	}
	if err := ValidateProjectRepoConfig(&cfg); err != nil {
		return ProjectRepoConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// LoadConfigBundle loads config.toml, engines.toml, routing.toml, models/*.toml (and any *.toml
// in baseModelsDirs), discovers configured plugins, and runs full inheritance resolution and cross-config validation.
func LoadConfigBundle(configDir string, baseModelsDirs ...string) (Bundle, error) {
	return LoadConfigBundleWithPlugins(configDir, baseModelsDirs, nil)
}

// LoadConfigBundleWithPlugins loads core configuration plus drop-in plugins discovered from
// optional <configDir>/plugins, DaemonConfig.PluginsDirs, and extraPluginDirs, then runs full
// inheritance resolution and post-merge cross-config validation.
func LoadConfigBundleWithPlugins(configDir string, baseModelsDirs []string, extraPluginDirs []string) (Bundle, error) {
	b, err := LoadConfigBundleWithPluginOverrides(configDir, baseModelsDirs, extraPluginDirs, nil)
	if err != nil {
		return Bundle{}, err
	}
	return *b, nil
}

// LoadConfigBundleWithPluginOverrides loads core configuration plus drop-in plugins discovered from
// optional <configDir>/plugins, DaemonConfig.PluginsDirs, and extraPluginDirs with optional
// per-plugin enabled overrides, then runs full inheritance resolution and post-merge cross-config validation.
func LoadConfigBundleWithPluginOverrides(configDir string, baseModelsDirs []string, extraPluginDirs []string, pluginOverrides map[string]bool) (*Bundle, error) {
	a, err := assembleBundle(configDir, baseModelsDirs, extraPluginDirs, pluginOverrides, nil)
	if err != nil {
		return nil, err
	}
	profiles, err := ResolveAndValidateAll(&a.daemon, &a.engines, &a.routing, a.rawProfiles)
	if err != nil {
		return nil, err
	}
	if err := validateLearningConfig(a.daemon.Learning); err != nil {
		return nil, fmt.Errorf("%s: %w", a.cfgPath, err)
	}
	if err := validateLearningBundleRefs(a.daemon.Learning, a.engines, a.routing); err != nil {
		return nil, fmt.Errorf("%s: %w", a.cfgPath, err)
	}
	bundle := a.bundle(profiles, nil)
	return &bundle, nil
}

// LoadConfigBundleWithPluginQuarantine implements Fail-Isolated Quarantine boot. It first attempts the
// strict LoadConfigBundleWithPluginOverrides load. If that fails while operator plugin overrides are
// present, it reloads the bundle with every plugin that pluginOverrides disables strictly excluded and
// isolates only the slots that cannot resolve (routing roles, optional profiles, model catalog entries,
// behavior profiles, learning/quota/swarm engine references, and broken plugin manifests). A plugin
// that pluginOverrides disables is NEVER re-enabled, so none of its engines, models, hooks, probes, or
// commands are ever loaded. The returned diagnostic is empty when the strict load succeeded and
// otherwise lists every quarantined slot; the error is non-nil only when the configuration cannot be
// loaded even in quarantined form.
func LoadConfigBundleWithPluginQuarantine(
	configDir string,
	baseModelsDirs []string,
	extraPluginDirs []string,
	pluginOverrides map[string]bool,
) (Bundle, string, error) {
	strict, strictErr := LoadConfigBundleWithPluginOverrides(configDir, baseModelsDirs, extraPluginDirs, pluginOverrides)
	if strictErr == nil {
		return *strict, "", nil
	}
	if len(pluginOverrides) == 0 {
		// No operator plugin override exists, so nothing may be isolated on an operator's behalf.
		return Bundle{}, "", strictErr
	}
	quarantined := make(map[string]string)
	assembled, aerr := assembleBundle(configDir, baseModelsDirs, extraPluginDirs, pluginOverrides, quarantined)
	if aerr != nil {
		return Bundle{}, "", errors.Join(strictErr, aerr)
	}
	bundle, rerr := resolveBundleWithQuarantine(assembled, quarantined)
	if rerr != nil {
		return Bundle{}, "", errors.Join(strictErr, rerr)
	}
	return bundle, quarantineDiagnostic(strictErr, bundle.QuarantinedSlots), nil
}

// bundleAssembly holds the decoded and plugin-merged configuration parts of a bundle before
// behavior-profile resolution and cross-config validation.
type bundleAssembly struct {
	cfgPath     string
	daemon      DaemonConfig
	engines     EnginesConfig
	routing     RoutingConfig
	rawProfiles []RawModelBehaviorProfile
	plugins     []LoadedPlugin
}

// bundle finalizes the assembly into a Bundle.
func (a bundleAssembly) bundle(profiles map[string]ModelBehaviorProfile, quarantined map[string]string) Bundle {
	return Bundle{
		Daemon:           a.daemon,
		Engines:          a.engines,
		Routing:          a.routing,
		Profiles:         profiles,
		Plugins:          a.plugins,
		QuarantinedSlots: quarantined,
	}
}

// assembleBundle decodes config.toml, engines.toml, routing.toml, and models/*.toml and merges drop-in
// plugins honoring pluginOverrides. When quarantine is non-nil, broken plugin manifests are skipped and
// recorded in quarantine instead of failing the load.
func assembleBundle(
	configDir string,
	baseModelsDirs []string,
	extraPluginDirs []string,
	pluginOverrides map[string]bool,
	quarantine map[string]string,
) (bundleAssembly, error) {
	cfgPath := filepath.Join(configDir, "config.toml")
	var rawDaemon rawDaemonConfig
	meta, err := DecodeStrictTOML(cfgPath, &rawDaemon)
	if err != nil {
		return bundleAssembly{}, err
	}
	daemon := rawDaemon.toDaemonConfig(meta, false)
	daemon.OwnerProfileFile = anchorOwnerProfileFile(daemon.OwnerProfileFile, configDir)

	engPath := filepath.Join(configDir, "engines.toml")
	var engines EnginesConfig
	if _, derr := DecodeStrictTOML(engPath, &engines); derr != nil {
		return bundleAssembly{}, derr
	}
	normalizeEnginesConfig(&engines)

	routePath := filepath.Join(configDir, "routing.toml")
	var routing RoutingConfig
	if _, rerr := DecodeStrictTOML(routePath, &routing); rerr != nil {
		return bundleAssembly{}, rerr
	}

	var rawProfiles []RawModelBehaviorProfile
	seenDirs := make(map[string]bool)
	modelDirs := append(append([]string{}, baseModelsDirs...), filepath.Join(configDir, "models"))
	for _, dir := range modelDirs {
		absDir, perr := filepath.Abs(dir)
		if perr != nil {
			return bundleAssembly{}, fmt.Errorf("config: abs models dir %s: %w", dir, perr)
		}
		if seenDirs[absDir] {
			continue
		}
		seenDirs[absDir] = true
		loaded, lerr := loadRawProfilesFromDir(absDir)
		if lerr != nil {
			return bundleAssembly{}, lerr
		}
		rawProfiles = append(rawProfiles, loaded...)
	}

	plugins, pluginDefinedGroupMap, perr := loadAndMergePluginsWithOverrides(configDir, &daemon, &engines, &routing, &rawProfiles, extraPluginDirs, pluginOverrides, quarantine)
	if perr != nil {
		return bundleAssembly{}, perr
	}
	if !meta.IsDefined("quota", "group_map") && !pluginDefinedGroupMap {
		daemon.Quota.GroupMap = defaultQuotaGroupMap()
	}
	return bundleAssembly{
		cfgPath:     cfgPath,
		daemon:      daemon,
		engines:     engines,
		routing:     routing,
		rawProfiles: rawProfiles,
		plugins:     plugins,
	}, nil
}

func validateLearningBundleRefs(l LearningConfig, engines EnginesConfig, routing RoutingConfig) error {
	if l.AdjudicatorEngine != "" {
		if _, ok := engines.Engines[l.AdjudicatorEngine]; !ok {
			return fmt.Errorf("%w: learning.adjudicator_engine references undefined engine %q", ErrInvalidConfig, l.AdjudicatorEngine)
		}
	}
	if l.AdjudicatorModel != "" {
		for _, pat := range routing.DisallowModels {
			matched, err := glob.MatchGlobstar(pat, l.AdjudicatorModel)
			if err != nil {
				return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
			}
			if matched {
				return fmt.Errorf("%w: learning.adjudicator_model %q matches disallow pattern %q", ErrDisallowedModel, l.AdjudicatorModel, pat)
			}
		}
	}
	return nil
}

func loadRawProfilesFromDir(absDir string) ([]RawModelBehaviorProfile, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, fmt.Errorf("config: read models dir %s: %w", absDir, err)
	}
	var files []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".toml") {
			continue
		}
		files = append(files, filepath.Join(absDir, ent.Name()))
	}
	sort.Strings(files)
	rawProfiles := make([]RawModelBehaviorProfile, 0, len(files))
	for _, fp := range files {
		rps, err := LoadRawProfiles(fp)
		if err != nil {
			return nil, err
		}
		rawProfiles = append(rawProfiles, rps...)
	}
	return rawProfiles, nil
}

// rawDaemonConfig preserves presence of booleans/defaults inside slices like webhooks and middleware.
type rawDaemonConfig struct {
	ListenAddr                string               `toml:"listen_addr"`
	CompatStatusListen        string               `toml:"compat_status_listen"`
	DataDir                   string               `toml:"data_dir"`
	ArchiveDBPath             string               `toml:"archive_db_path"`
	KnowledgeDir              string               `toml:"knowledge_dir"`
	VendorSkillsDir           string               `toml:"vendor_skills_dir"`
	RuntimeDir                string               `toml:"runtime_dir"`
	MaxWarmWorkers            *int                 `toml:"max_warm_workers"`
	MaxConcurrentSubprocesses *int                 `toml:"max_concurrent_subprocesses"`
	IdleTTLSec                *int                 `toml:"idle_ttl_sec"`
	GraceSeconds              *int                 `toml:"grace_seconds"`
	AuthTokenFile             string               `toml:"auth_token_file"`
	AllowedOrigins            []string             `toml:"allowed_origins"`
	TrustedProxies            []string             `toml:"trusted_proxies"`
	ForgejoWebhookSecretFile  string               `toml:"forgejo_webhook_secret_file"`
	ForgejoReproCommand       []string             `toml:"forgejo_repro_command"`
	GitHubWebhookSecretFile   string               `toml:"github_webhook_secret_file"`
	GitHubReproEnabled        bool                 `toml:"github_repro_enabled"`
	GitHubReproCommand        string               `toml:"github_repro_command"`
	GitLabWebhookSecretFile   string               `toml:"gitlab_webhook_secret_file"`
	GitLabReproEnabled        bool                 `toml:"gitlab_repro_enabled"`
	GitLabReproCommand        string               `toml:"gitlab_repro_command"`
	GenericWebhookSecretFile  string               `toml:"generic_webhook_secret_file"`
	GenericReproEnabled       bool                 `toml:"generic_repro_enabled"`
	GenericReproCommand       string               `toml:"generic_repro_command"`
	OwnerProfileFile          string               `toml:"owner_profile_file"`
	PluginsDirs               []string             `toml:"plugins_dirs"`
	CachePruneDirs            []string             `toml:"cache_prune_dirs"`
	StaleTerms                []string             `toml:"stale_terms"`
	GrandfatheredSkills       []string             `toml:"grandfathered_skills"`
	Approvals                 ApprovalsConfig      `toml:"approvals"`
	Execution                 rawExecutionConfig   `toml:"execution"`
	Quota                     rawQuotaConfig       `toml:"quota"`
	Ship                      rawShipConfig        `toml:"ship"`
	Notifications             rawNotifConfig       `toml:"notifications"`
	Learning                  *rawLearningConfig   `toml:"learning"`
	Swarm                     *rawSwarmConfig      `toml:"swarm"`
	WebSearch                 WebSearchConfig      `toml:"web_search"`
	Middleware                []rawMiddlewareSpec  `toml:"middleware"`
	Projects                  []ProjectConfig      `toml:"projects"`
	ScheduledJobs             []ScheduledJobConfig `toml:"scheduled_jobs"`
}

type rawSandboxConfig struct {
	Mode               *string                `toml:"mode"`
	Backend            *string                `toml:"backend"`
	FailIfUnavailable  *bool                  `toml:"fail_if_unavailable"`
	AllowNetwork       *bool                  `toml:"allow_network"`
	DeniedReadPaths    []string               `toml:"denied_read_paths"`
	CredentialMasks    []CredentialMaskConfig `toml:"credential_masks"`
	SentinelUnixSocket string                 `toml:"sentinel_unix_socket"`
}

type rawExecutionConfig struct {
	LightConcurrency           *int             `toml:"light_concurrency"`
	HeavyConcurrency           *int             `toml:"heavy_concurrency"`
	QueueWaitTimeoutS          *int             `toml:"queue_wait_timeout_s"`
	SyncExecTimeoutS           *int             `toml:"sync_exec_timeout_s"`
	ActivityTimeoutS           *int             `toml:"activity_timeout_s"`
	CompactionTimeoutS         *int             `toml:"compaction_timeout_s"`
	OffloadBrokerURL           string           `toml:"offload_broker_url"`
	OffloadCommand             *string          `toml:"offload_command"`
	OffloadLeaseTTLSec         *int             `toml:"offload_lease_ttl_s"`
	OffloadWoLGraceSec         *int             `toml:"offload_wol_grace_s"`
	OffloadDirtyWorktreePolicy string           `toml:"dirty_worktree_policy"`
	AutoOffloadPatterns        *[]string        `toml:"auto_offload_patterns"`
	Sandbox                    rawSandboxConfig `toml:"sandbox"`
}

type rawQuotaConfig struct {
	Mode                string                          `toml:"mode"`
	MinRemainingRatio   *float64                        `toml:"min_remaining_ratio"`
	WarnRemainingRatio  *float64                        `toml:"warn_remaining_ratio"`
	DailyTokenLimit     int64                           `toml:"daily_token_limit"`
	MonthlyTokenLimit   int64                           `toml:"monthly_token_limit"`
	DailyCostUSDLimit   float64                         `toml:"daily_cost_usd_limit"`
	MonthlyCostUSDLimit float64                         `toml:"monthly_cost_usd_limit"`
	CircuitBreaker429S  *int                            `toml:"circuit_breaker_429_s"`
	ProbeCommand        []string                        `toml:"probe_command"`
	ProbeTimeoutS       *int                            `toml:"probe_timeout_s"`
	ProbeCacheTTLS      *int                            `toml:"probe_cache_ttl_s"`
	WaitOnExhaustion    *bool                           `toml:"wait_on_exhaustion"`
	WaitPollIntervalS   *int                            `toml:"wait_poll_interval_s"`
	MaxWaitS            *int                            `toml:"max_wait_s"`
	GroupMap            map[string]string               `toml:"group_map"`
	BucketModelGlobs    map[string][]string             `toml:"bucket_model_globs"`
	Buckets             map[string]rawQuotaBucketConfig `toml:"buckets"`
}

type rawQuotaBucketConfig struct {
	Mode                   string   `toml:"mode"`
	DailyTokenLimit        int64    `toml:"daily_token_limit"`
	MonthlyTokenLimit      int64    `toml:"monthly_token_limit"`
	DailyCostUSDLimit      float64  `toml:"daily_cost_usd_limit"`
	Rolling24hCostUSDLimit float64  `toml:"rolling_24h_cost_usd_limit"`
	MonthlyCostUSDLimit    float64  `toml:"monthly_cost_usd_limit"`
	SoftDailyLimit         bool     `toml:"soft_daily_limit"`
	OnSoftDailyLimit       string   `toml:"on_soft_daily_limit"`
	WaitOnExhaustion       *bool    `toml:"wait_on_exhaustion"`
	WarnRemainingRatio     *float64 `toml:"warn_remaining_ratio"`
	BillingCycleDay        *int     `toml:"billing_cycle_day"`
	BillingTimezone        string   `toml:"billing_timezone"`
	FallbackEngine         string   `toml:"fallback_engine"`
	FallbackModel          string   `toml:"fallback_model"`
	FallbackEffort         string   `toml:"fallback_effort"`
	PricingInputPerM       float64  `toml:"pricing_input_per_m"`
	PricingCachedInputPerM float64  `toml:"pricing_cached_input_per_m"`
	PricingOutputPerM      float64  `toml:"pricing_output_per_m"`
}

type rawSwarmConfig struct {
	MaxWorkersPerSwarm  *int                            `toml:"max_workers_per_swarm"`
	MaxReviewWorkers    *int                            `toml:"max_review_workers"`
	DefaultTimeoutS     *int                            `toml:"default_timeout_s"`
	AnchorTimeoutS      *int                            `toml:"anchor_timeout_s"`
	Phase2TimeoutSec    *int                            `toml:"phase2_timeout_s"`
	DefaultMaxToolSteps *int                            `toml:"default_max_tool_steps"`
	DefaultMaxCostUSD   *float64                        `toml:"default_max_cost_usd"`
	RetentionHours      *int                            `toml:"retention_hours"`
	MaxRetainedRuns     *int                            `toml:"max_retained_runs"`
	Presets             map[string]rawSwarmPresetConfig `toml:"presets"`
}

type rawSwarmPresetConfig struct {
	Kind               string                `toml:"kind"`
	IsolationMode      string                `toml:"isolation_mode"`
	AnchorAdjudicates  *bool                 `toml:"anchor_adjudicates"`
	IncludeAnchor      *bool                 `toml:"include_anchor"`
	DefaultWorkerCount int                   `toml:"default_worker_count"`
	MaxWorkers         int                   `toml:"max_workers"`
	Quorum             int                   `toml:"quorum"`
	FallbackMaxWorkers *int                  `toml:"fallback_max_workers"`
	TimeoutS           int                   `toml:"timeout_s"`
	MaxCostUSD         float64               `toml:"max_cost_usd"`
	Anchor             *SwarmMemberTemplate  `toml:"anchor"`
	Lenses             []SwarmMemberTemplate `toml:"lenses"`
}

type rawShipConfig struct {
	Policy                  string   `toml:"policy"`
	PRCommand               []string `toml:"pr_command"`
	MergeCommand            []string `toml:"merge_command"`
	PostShipHook            []string `toml:"post_ship_hook"`
	SelfHostHandoffProjects []string `toml:"self_host_handoff_projects"`
	CheckpointMaxTurns      *int     `toml:"checkpoint_max_turns"`
	CheckpointRetentionDays *int     `toml:"checkpoint_retention_days"`
	CommandTimeoutS         *int     `toml:"command_timeout_s"`
}

type rawNotifConfig struct {
	DesktopEnabled             bool                   `toml:"desktop_enabled"`
	DesktopCommand             *string                `toml:"desktop_command"`
	WebPushVAPIDPublicKey      string                 `toml:"webpush_vapid_public_key"`
	WebPushVAPIDPrivateKeyFile string                 `toml:"webpush_vapid_private_key_file"`
	WebPushSubject             string                 `toml:"webpush_subject"`
	Webhooks                   []rawWebhookSinkConfig `toml:"webhooks"`
}

type rawWebhookSinkConfig struct {
	Name           string `toml:"name"`
	URL            string `toml:"url"`
	HMACSecretFile string `toml:"hmac_secret_file"`
	UpsertCapable  *bool  `toml:"upsert_capable"`
	TimeoutS       *int   `toml:"timeout_s"`
}

type rawLearningConfig struct {
	AutoAdjudicate            *bool   `toml:"auto_adjudicate"`
	FullAutoConsolidate       *bool   `toml:"full_auto_consolidate"`
	AutoApproveMinScore       *int    `toml:"auto_approve_min_score"`
	PruneIdleEpochs           *int    `toml:"prune_idle_epochs"`
	GlobalPruneIdleEpochs     *int    `toml:"global_prune_idle_epochs"`
	AutoMacroSynthesis        *bool   `toml:"auto_macro_synthesis"`
	MacroMinOccurrences       *int    `toml:"macro_min_occurrences"`
	MaxActiveMacrosPerProject *int    `toml:"max_active_macros_per_project"`
	AdaptiveEffortEscalation  *bool   `toml:"adaptive_effort_escalation"`
	StopVerifyNudgeEnabled    *bool   `toml:"stop_verify_nudge_enabled"`
	AdjudicatorEngine         *string `toml:"adjudicator_engine"`
	AdjudicatorModel          *string `toml:"adjudicator_model"`
	AdjudicatorEffort         *string `toml:"adjudicator_effort"`
}

type rawMiddlewareSpec struct {
	ID       string   `toml:"id"`
	Kind     string   `toml:"kind"`
	Endpoint string   `toml:"endpoint"`
	Command  []string `toml:"command"`
	Stage    string   `toml:"stage"`
	TimeoutS *int     `toml:"timeout_s"`
	FailOpen *bool    `toml:"fail_open"`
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

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func floatOr(p *float64, def float64) float64 {
	if p == nil {
		return def
	}
	return *p
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func trimLearningSpace(s string) string {
	for _, r := range s {
		if r != '\t' && (r == 0 || unicode.IsControl(r) || r == '\u2028' || r == '\u2029') {
			return s
		}
	}
	return strings.TrimSpace(s)
}

func defaultQuotaGroupMap() map[string]string {
	return map[string]string{
		"Gemini Models":         "agy:gemini",
		"Claude and GPT models": "agy:claude",
	}
}

func (rb rawQuotaBucketConfig) toQuotaBucketConfig() QuotaBucketConfig {
	mode := rb.Mode
	if mode == "" {
		mode = "budget_rate"
	}
	onSoftDailyLimit := rb.OnSoftDailyLimit
	if onSoftDailyLimit == "" {
		if rb.SoftDailyLimit {
			onSoftDailyLimit = "fallback"
		} else {
			onSoftDailyLimit = "warn"
		}
	}
	billingTimezone := rb.BillingTimezone
	if billingTimezone == "" {
		billingTimezone = "UTC"
	}
	var waitOnExhaustion *bool
	if rb.WaitOnExhaustion != nil {
		v := *rb.WaitOnExhaustion
		waitOnExhaustion = &v
	}
	return QuotaBucketConfig{
		Mode:                   mode,
		DailyTokenLimit:        rb.DailyTokenLimit,
		MonthlyTokenLimit:      rb.MonthlyTokenLimit,
		DailyCostUSDLimit:      rb.DailyCostUSDLimit,
		Rolling24hCostUSDLimit: rb.Rolling24hCostUSDLimit,
		MonthlyCostUSDLimit:    rb.MonthlyCostUSDLimit,
		SoftDailyLimit:         rb.SoftDailyLimit,
		OnSoftDailyLimit:       onSoftDailyLimit,
		WaitOnExhaustion:       waitOnExhaustion,
		WarnRemainingRatio:     floatOr(rb.WarnRemainingRatio, 0.30),
		BillingCycleDay:        intOr(rb.BillingCycleDay, 1),
		BillingTimezone:        billingTimezone,
		FallbackEngine:         rb.FallbackEngine,
		FallbackModel:          rb.FallbackModel,
		FallbackEffort:         rb.FallbackEffort,
		PricingInputPerM:       rb.PricingInputPerM,
		PricingCachedInputPerM: rb.PricingCachedInputPerM,
		PricingOutputPerM:      rb.PricingOutputPerM,
	}
}

func (rp rawSwarmPresetConfig) toSwarmPresetConfig() SwarmPresetConfig {
	isolationMode := rp.IsolationMode
	if isolationMode == "" {
		if rp.Kind == "review" {
			isolationMode = "blind"
		} else {
			isolationMode = "shared_board"
		}
	}
	var anchor *SwarmMemberTemplate
	if rp.Anchor != nil {
		copied := *rp.Anchor
		anchor = &copied
	}
	var lenses []SwarmMemberTemplate
	if rp.Lenses != nil {
		lenses = make([]SwarmMemberTemplate, len(rp.Lenses))
		copy(lenses, rp.Lenses)
	}
	// Clone the optional tri-state flag so callers cannot mutate the decoded raw value.
	var includeAnchor *bool
	if rp.IncludeAnchor != nil {
		copied := *rp.IncludeAnchor
		includeAnchor = &copied
	}
	// Legacy default: review presets with an anchor template adjudicate through it.
	// An explicit include_anchor=false opts into lens-only execution, so the implicit
	// anchor adjudication default must not resurrect the anchor.
	anchorAdjudicatesDefault := rp.Kind == "review" && rp.Anchor != nil
	if includeAnchor != nil && !*includeAnchor {
		anchorAdjudicatesDefault = false
	}
	return SwarmPresetConfig{
		Kind:               rp.Kind,
		IsolationMode:      isolationMode,
		AnchorAdjudicates:  boolOr(rp.AnchorAdjudicates, anchorAdjudicatesDefault),
		IncludeAnchor:      includeAnchor,
		DefaultWorkerCount: rp.DefaultWorkerCount,
		MaxWorkers:         rp.MaxWorkers,
		Quorum:             rp.Quorum,
		FallbackMaxWorkers: intOr(rp.FallbackMaxWorkers, 2),
		TimeoutS:           rp.TimeoutS,
		MaxCostUSD:         rp.MaxCostUSD,
		Anchor:             anchor,
		Lenses:             lenses,
	}
}

func (r *rawDaemonConfig) toDaemonConfig(meta toml.MetaData, applyDefaultGroupMap bool) DaemonConfig {
	dataDir := r.DataDir
	if dataDir == "" {
		dataDir = defaultDataDir()
	}
	knowledgeDir := r.KnowledgeDir
	if knowledgeDir == "" {
		knowledgeDir = filepath.Join(dataDir, "knowledge")
	}
	vendorSkillsDir := r.VendorSkillsDir
	if vendorSkillsDir == "" {
		vendorSkillsDir = filepath.Join(knowledgeDir, "vendor-skills")
	}
	runtimeDir := r.RuntimeDir
	if runtimeDir == "" {
		runtimeDir = defaultRuntimeDir()
	}
	listenAddr := r.ListenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8790"
	}

	approvals := r.Approvals
	if !meta.IsDefined("approvals", "deny") {
		approvals.DenyGlobs = append([]string(nil), DefaultDenyGlobs...)
	}

	quotaMode := r.Quota.Mode
	if quotaMode == "" {
		quotaMode = "budget_rate"
	}
	groupMap := r.Quota.GroupMap
	if applyDefaultGroupMap && !meta.IsDefined("quota", "group_map") {
		groupMap = defaultQuotaGroupMap()
	}

	shipPolicy := r.Ship.Policy
	if shipPolicy == "" {
		shipPolicy = "local_commit"
	}

	webhooks := make([]WebhookSinkConfig, len(r.Notifications.Webhooks))
	for i, w := range r.Notifications.Webhooks {
		webhooks[i] = WebhookSinkConfig{
			Name:           w.Name,
			URL:            w.URL,
			HMACSecretFile: w.HMACSecretFile,
			UpsertCapable:  boolOr(w.UpsertCapable, true),
			TimeoutS:       intOr(w.TimeoutS, 10),
		}
	}

	middlewares := make([]MiddlewareSpec, len(r.Middleware))
	for i, m := range r.Middleware {
		stage := m.Stage
		if stage == "" {
			stage = "both"
		}
		middlewares[i] = MiddlewareSpec{
			ID:       m.ID,
			Kind:     m.Kind,
			Endpoint: m.Endpoint,
			Command:  append([]string(nil), m.Command...),
			Stage:    stage,
			TimeoutS: intOr(m.TimeoutS, 15),
			FailOpen: boolOr(m.FailOpen, true),
		}
	}

	learning := DefaultLearningConfig()
	if r.Learning != nil {
		learning.AutoAdjudicate = boolOr(r.Learning.AutoAdjudicate, learning.AutoAdjudicate)
		learning.FullAutoConsolidate = boolOr(r.Learning.FullAutoConsolidate, learning.FullAutoConsolidate)
		learning.AutoApproveMinScore = intOr(r.Learning.AutoApproveMinScore, learning.AutoApproveMinScore)
		learning.PruneIdleEpochs = intOr(r.Learning.PruneIdleEpochs, learning.PruneIdleEpochs)
		learning.GlobalPruneIdleEpochs = intOr(r.Learning.GlobalPruneIdleEpochs, learning.GlobalPruneIdleEpochs)
		learning.AutoMacroSynthesis = boolOr(r.Learning.AutoMacroSynthesis, learning.AutoMacroSynthesis)
		learning.MacroMinOccurrences = intOr(r.Learning.MacroMinOccurrences, learning.MacroMinOccurrences)
		learning.MaxActiveMacrosPerProject = intOr(r.Learning.MaxActiveMacrosPerProject, learning.MaxActiveMacrosPerProject)
		learning.AdaptiveEffortEscalation = boolOr(r.Learning.AdaptiveEffortEscalation, learning.AdaptiveEffortEscalation)
		learning.StopVerifyNudgeEnabled = boolOr(r.Learning.StopVerifyNudgeEnabled, learning.StopVerifyNudgeEnabled)
		if r.Learning.AdjudicatorEngine != nil {
			learning.AdjudicatorEngine = trimLearningSpace(*r.Learning.AdjudicatorEngine)
		}
		if r.Learning.AdjudicatorModel != nil {
			learning.AdjudicatorModel = trimLearningSpace(*r.Learning.AdjudicatorModel)
		}
		if r.Learning.AdjudicatorEffort != nil {
			learning.AdjudicatorEffort = strings.ToLower(trimLearningSpace(*r.Learning.AdjudicatorEffort))
		}
	}

	var quotaBuckets map[string]QuotaBucketConfig
	if r.Quota.Buckets != nil {
		quotaBuckets = make(map[string]QuotaBucketConfig, len(r.Quota.Buckets))
		for name, rb := range r.Quota.Buckets {
			quotaBuckets[name] = rb.toQuotaBucketConfig()
		}
	}

	swarm := DefaultSwarmConfig()
	if r.Swarm != nil {
		swarm.MaxWorkersPerSwarm = intOr(r.Swarm.MaxWorkersPerSwarm, swarm.MaxWorkersPerSwarm)
		swarm.MaxReviewWorkers = intOr(r.Swarm.MaxReviewWorkers, swarm.MaxReviewWorkers)
		swarm.DefaultTimeoutS = intOr(r.Swarm.DefaultTimeoutS, swarm.DefaultTimeoutS)
		swarm.AnchorTimeoutS = intOr(r.Swarm.AnchorTimeoutS, swarm.AnchorTimeoutS)
		swarm.Phase2TimeoutSec = intOr(r.Swarm.Phase2TimeoutSec, swarm.Phase2TimeoutSec)
		swarm.DefaultMaxToolSteps = intOr(r.Swarm.DefaultMaxToolSteps, swarm.DefaultMaxToolSteps)
		swarm.DefaultMaxCostUSD = floatOr(r.Swarm.DefaultMaxCostUSD, swarm.DefaultMaxCostUSD)
		swarm.RetentionHours = intOr(r.Swarm.RetentionHours, swarm.RetentionHours)
		swarm.MaxRetainedRuns = intOr(r.Swarm.MaxRetainedRuns, swarm.MaxRetainedRuns)
		if r.Swarm.Presets != nil {
			swarm.Presets = make(map[string]SwarmPresetConfig, len(r.Swarm.Presets))
			for name, rp := range r.Swarm.Presets {
				swarm.Presets[name] = rp.toSwarmPresetConfig()
			}
		}
	}

	var autoOffloadPatterns []string
	if r.Execution.AutoOffloadPatterns != nil {
		autoOffloadPatterns = append([]string{}, *r.Execution.AutoOffloadPatterns...)
	}

	sandboxFailIfUnavailable := boolOr(r.Execution.Sandbox.FailIfUnavailable, true)
	sandboxAllowNetwork := boolOr(r.Execution.Sandbox.AllowNetwork, false)
	var credentialMasks []CredentialMaskConfig
	if len(r.Execution.Sandbox.CredentialMasks) > 0 {
		credentialMasks = make([]CredentialMaskConfig, len(r.Execution.Sandbox.CredentialMasks))
		for i, cm := range r.Execution.Sandbox.CredentialMasks {
			credentialMasks[i] = CredentialMaskConfig{
				EnvVar:       cm.EnvVar,
				AllowedHosts: append([]string(nil), cm.AllowedHosts...),
				SecretFile:   cm.SecretFile,
			}
		}
	}
	sandboxCfg := SandboxConfig{
		Mode:               strOr(r.Execution.Sandbox.Mode, "off"),
		Backend:            strOr(r.Execution.Sandbox.Backend, "auto"),
		FailIfUnavailable:  &sandboxFailIfUnavailable,
		AllowNetwork:       &sandboxAllowNetwork,
		DeniedReadPaths:    append([]string(nil), r.Execution.Sandbox.DeniedReadPaths...),
		CredentialMasks:    credentialMasks,
		SentinelUnixSocket: r.Execution.Sandbox.SentinelUnixSocket,
	}

	var trustedProxies []string
	if meta.IsDefined("trusted_proxies") || r.TrustedProxies != nil {
		trustedProxies = make([]string, len(r.TrustedProxies))
		copy(trustedProxies, r.TrustedProxies)
	} else {
		trustedProxies = []string{"127.0.0.0/8", "::1/128"}
	}

	return DaemonConfig{
		ListenAddr:                listenAddr,
		CompatStatusListen:        r.CompatStatusListen,
		DataDir:                   dataDir,
		ArchiveDBPath:             r.ArchiveDBPath,
		KnowledgeDir:              knowledgeDir,
		VendorSkillsDir:           vendorSkillsDir,
		RuntimeDir:                runtimeDir,
		MaxWarmWorkers:            intOr(r.MaxWarmWorkers, 3),
		MaxConcurrentSubprocesses: intOr(r.MaxConcurrentSubprocesses, 0),
		IdleTTLSec:                intOr(r.IdleTTLSec, 600),
		GraceSeconds:              intOr(r.GraceSeconds, 30),
		AuthTokenFile:             r.AuthTokenFile,
		AllowedOrigins:            append([]string(nil), r.AllowedOrigins...),
		TrustedProxies:            trustedProxies,
		ForgejoWebhookSecretFile:  r.ForgejoWebhookSecretFile,
		ForgejoReproCommand:       append([]string(nil), r.ForgejoReproCommand...),
		GitHubWebhookSecretFile:   r.GitHubWebhookSecretFile,
		GitHubReproEnabled:        r.GitHubReproEnabled,
		GitHubReproCommand:        r.GitHubReproCommand,
		GitLabWebhookSecretFile:   r.GitLabWebhookSecretFile,
		GitLabReproEnabled:        r.GitLabReproEnabled,
		GitLabReproCommand:        r.GitLabReproCommand,
		GenericWebhookSecretFile:  r.GenericWebhookSecretFile,
		GenericReproEnabled:       r.GenericReproEnabled,
		GenericReproCommand:       r.GenericReproCommand,
		OwnerProfileFile:          r.OwnerProfileFile,
		PluginsDirs:               append([]string(nil), r.PluginsDirs...),
		CachePruneDirs:            append([]string(nil), r.CachePruneDirs...),
		StaleTerms:                append([]string(nil), r.StaleTerms...),
		GrandfatheredSkills:       append([]string(nil), r.GrandfatheredSkills...),
		Approvals:                 approvals,
		Execution: ExecutionConfig{
			LightConcurrency:           intOr(r.Execution.LightConcurrency, 4),
			HeavyConcurrency:           intOr(r.Execution.HeavyConcurrency, 1),
			QueueWaitTimeoutS:          intOr(r.Execution.QueueWaitTimeoutS, 60),
			SyncExecTimeoutS:           intOr(r.Execution.SyncExecTimeoutS, 180),
			ActivityTimeoutS:           intOr(r.Execution.ActivityTimeoutS, 0),
			CompactionTimeoutS:         intOr(r.Execution.CompactionTimeoutS, 0),
			OffloadBrokerURL:           r.Execution.OffloadBrokerURL,
			OffloadCommand:             strOr(r.Execution.OffloadCommand, "offload run"),
			OffloadLeaseTTLSec:         intOr(r.Execution.OffloadLeaseTTLSec, 120),
			OffloadWoLGraceSec:         intOr(r.Execution.OffloadWoLGraceSec, 600),
			OffloadDirtyWorktreePolicy: r.Execution.OffloadDirtyWorktreePolicy,
			AutoOffloadPatterns:        autoOffloadPatterns,
			Sandbox:                    sandboxCfg,
		},
		Quota: QuotaConfig{
			Mode:                quotaMode,
			MinRemainingRatio:   floatOr(r.Quota.MinRemainingRatio, 0.0),
			WarnRemainingRatio:  floatOr(r.Quota.WarnRemainingRatio, 0.30),
			DailyTokenLimit:     r.Quota.DailyTokenLimit,
			MonthlyTokenLimit:   r.Quota.MonthlyTokenLimit,
			DailyCostUSDLimit:   r.Quota.DailyCostUSDLimit,
			MonthlyCostUSDLimit: r.Quota.MonthlyCostUSDLimit,
			CircuitBreaker429S:  intOr(r.Quota.CircuitBreaker429S, 120),
			ProbeCommand:        append([]string(nil), r.Quota.ProbeCommand...),
			ProbeTimeoutS:       intOr(r.Quota.ProbeTimeoutS, 10),
			ProbeCacheTTLS:      intOr(r.Quota.ProbeCacheTTLS, 30),
			WaitOnExhaustion:    boolOr(r.Quota.WaitOnExhaustion, true),
			WaitPollIntervalS:   intOr(r.Quota.WaitPollIntervalS, 60),
			MaxWaitS:            intOr(r.Quota.MaxWaitS, 0),
			GroupMap:            groupMap,
			BucketModelGlobs:    r.Quota.BucketModelGlobs,
			Buckets:             quotaBuckets,
		},
		Ship: ShipConfig{
			Policy:                  shipPolicy,
			PRCommand:               append([]string(nil), r.Ship.PRCommand...),
			MergeCommand:            append([]string(nil), r.Ship.MergeCommand...),
			PostShipHook:            append([]string(nil), r.Ship.PostShipHook...),
			SelfHostHandoffProjects: append([]string(nil), r.Ship.SelfHostHandoffProjects...),
			CheckpointMaxTurns:      intOr(r.Ship.CheckpointMaxTurns, 20),
			CheckpointRetentionDays: intOr(r.Ship.CheckpointRetentionDays, 7),
			CommandTimeoutS:         intOr(r.Ship.CommandTimeoutS, 0),
		},
		Notifications: NotificationsConfig{
			DesktopEnabled:             r.Notifications.DesktopEnabled,
			DesktopCommand:             strOr(r.Notifications.DesktopCommand, "notify-send"),
			WebPushVAPIDPublicKey:      r.Notifications.WebPushVAPIDPublicKey,
			WebPushVAPIDPrivateKeyFile: r.Notifications.WebPushVAPIDPrivateKeyFile,
			WebPushSubject:             r.Notifications.WebPushSubject,
			Webhooks:                   webhooks,
		},
		Learning:      learning,
		Swarm:         swarm,
		WebSearch:     r.WebSearch,
		Middleware:    middlewares,
		Projects:      append([]ProjectConfig(nil), r.Projects...),
		ScheduledJobs: append([]ScheduledJobConfig(nil), r.ScheduledJobs...),
	}
}
