// Package config defines strict TOML schemas, deterministic ModelBehaviorProfile inheritance,
// validation rules, and the injectable Clock interface.
package config

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/glob"
)

// ValidEffortLevels enumerates the canonical effort levels supported across engines
// (low|medium|high|xhigh|max).
var ValidEffortLevels = map[string]struct{}{
	"low":    {},
	"medium": {},
	"high":   {},
	"xhigh":  {},
	"max":    {},
}

// IsValidEffortLevel reports whether s is one of the canonical effort levels
// (low|medium|high|xhigh|max).
func IsValidEffortLevel(s string) bool {
	_, ok := ValidEffortLevels[s]
	return ok
}

// RoleID identifies one of the four abstract capability roles.
type RoleID string

const (
	RoleArchitect   RoleID = "architect"
	RoleImplementer RoleID = "implementer"
	RoleReviewer    RoleID = "reviewer"
	RoleFast        RoleID = "fast"
)

// AllRequiredRoles lists all four roles that routing.toml must define.
var AllRequiredRoles = []RoleID{
	RoleArchitect,
	RoleImplementer,
	RoleReviewer,
	RoleFast,
}

// Sentinel errors returned by config decoding, inheritance resolution, and validation.
var (
	ErrUnknownTOMLKeys                 = errors.New("config: unknown TOML keys")
	ErrUnknownParentProfile            = errors.New("config: unknown parent profile")
	ErrProfileInheritanceCycle         = errors.New("config: profile inheritance cycle")
	ErrProfileInheritanceDepthExceeded = errors.New("config: profile inheritance depth exceeded")
	ErrInvalidPromptPlaceholder        = errors.New("config: invalid prompt placeholder")
	ErrDisallowedModel                 = errors.New("config: disallowed model")
	ErrInvalidConfig                   = errors.New("config: invalid configuration")
)

// DefaultDenyGlobs are the default approvals.deny glob patterns applied when omitted.
var DefaultDenyGlobs = []string{
	"~/.ssh/**",
	"/run/secrets/**",
	"**/*.age",
	"**/*keystore*",
}

// DaemonConfig is the root schema of config.toml.
type DaemonConfig struct {
	ListenAddr                string               `toml:"listen_addr"`
	CompatStatusListen        string               `toml:"compat_status_listen"`
	DataDir                   string               `toml:"data_dir"`
	ArchiveDBPath             string               `toml:"archive_db_path"`
	KnowledgeDir              string               `toml:"knowledge_dir"`
	VendorSkillsDir           string               `toml:"vendor_skills_dir"`
	RuntimeDir                string               `toml:"runtime_dir"`
	MaxWarmWorkers            int                  `toml:"max_warm_workers"`
	MaxConcurrentSubprocesses int                  `toml:"max_concurrent_subprocesses"`
	IdleTTLSec                int                  `toml:"idle_ttl_sec"`
	GraceSeconds              int                  `toml:"grace_seconds"`
	AuthTokenFile             string               `toml:"auth_token_file"`
	AllowedOrigins            []string             `toml:"allowed_origins"`
	TrustedProxies            []string             `toml:"trusted_proxies" json:"trusted_proxies,omitempty"`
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
	OwnerProfileFile          string               `toml:"owner_profile_file" json:"owner_profile_file,omitempty"`
	PluginsDirs               []string             `toml:"plugins_dirs"`
	CachePruneDirs            []string             `toml:"cache_prune_dirs"`
	StaleTerms                []string             `toml:"stale_terms"`
	GrandfatheredSkills       []string             `toml:"grandfathered_skills"`
	Approvals                 ApprovalsConfig      `toml:"approvals"`
	Execution                 ExecutionConfig      `toml:"execution"`
	Quota                     QuotaConfig          `toml:"quota"`
	Ship                      ShipConfig           `toml:"ship"`
	Notifications             NotificationsConfig  `toml:"notifications"`
	Learning                  LearningConfig       `toml:"learning"`
	Swarm                     SwarmConfig          `toml:"swarm"`
	WebSearch                 WebSearchConfig      `toml:"web_search" json:"web_search,omitempty"`
	Middleware                []MiddlewareSpec     `toml:"middleware"`
	Projects                  []ProjectConfig      `toml:"projects"`
	ScheduledJobs             []ScheduledJobConfig `toml:"scheduled_jobs"`
}

// InboundWebhookSecretFiles returns all non-empty configured inbound webhook secret file
// paths (forgejo, github, gitlab, generic) in deterministic order, expanding any leading
// "~/" prefix via os.UserHomeDir() when resolvable so Policy Broker and OS Sandbox always
// protect the resolved secret file path.
func (c *DaemonConfig) InboundWebhookSecretFiles() []string {
	if c == nil {
		return nil
	}
	candidates := []string{
		c.ForgejoWebhookSecretFile,
		c.GitHubWebhookSecretFile,
		c.GitLabWebhookSecretFile,
		c.GenericWebhookSecretFile,
	}
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if expanded, err := ExpandHomePrefix(trimmed); err == nil {
			out = append(out, expanded)
		} else {
			out = append(out, trimmed)
		}
	}
	return out
}

// WebSearchConfig configures the optional web search and page fetch backend. Every field stays
// inert while Endpoint is empty, which leaves the daemon without web search tooling.
type WebSearchConfig struct {
	Endpoint          string `toml:"endpoint" json:"endpoint,omitempty"`
	TimeoutS          int    `toml:"timeout_s" json:"timeout_s,omitempty"`
	DefaultMaxResults int    `toml:"default_max_results" json:"default_max_results,omitempty"`
	MaxResultsCap     int    `toml:"max_results_cap" json:"max_results_cap,omitempty"`
	DefaultFetchChars int    `toml:"default_fetch_chars" json:"default_fetch_chars,omitempty"`
	MaxFetchChars     int    `toml:"max_fetch_chars" json:"max_fetch_chars,omitempty"`
	DefaultLanguage   string `toml:"default_language" json:"default_language,omitempty"`
	DenyNativeSearch  *bool  `toml:"deny_native_search" json:"deny_native_search,omitempty"`
}

// DefaultWebSearchConfig returns the baseline numeric defaults applied to any omitted field once
// an endpoint is configured. Endpoint intentionally stays empty so web search is opt-in.
func DefaultWebSearchConfig() WebSearchConfig {
	return WebSearchConfig{
		TimeoutS:          20,
		DefaultMaxResults: 5,
		MaxResultsCap:     20,
		DefaultFetchChars: 8000,
		MaxFetchChars:     24000,
	}
}

// EffectiveDenyNativeSearch reports whether engine-native web search tools must be suppressed.
// Native search is denied only when a web search endpoint is configured and deny_native_search is
// unset (default-on) or explicitly true.
func (c WebSearchConfig) EffectiveDenyNativeSearch() bool {
	if c.Endpoint == "" {
		return false
	}
	return c.DenyNativeSearch == nil || *c.DenyNativeSearch
}

// ScheduledJobConfig declares an optional scheduled or event-triggered job in config.toml.
type ScheduledJobConfig struct {
	ID          string   `toml:"id"`
	Kind        string   `toml:"kind"`
	Schedule    string   `toml:"schedule"`
	Trigger     string   `toml:"trigger"`
	Role        RoleID   `toml:"role"`
	Command     []string `toml:"command"`
	Description string   `toml:"description"`
	Enabled     bool     `toml:"enabled"`
	TimeoutS    int      `toml:"timeout_s" json:"timeout_s,omitempty"`
}

// ScheduledJobOverride stores persisted runtime overrides for a scheduled job.
type ScheduledJobOverride struct {
	Enabled     *bool   `json:"enabled,omitempty"`
	Schedule    *string `json:"schedule,omitempty"`
	Description *string `json:"description,omitempty"`
}

// ScheduledJobRunRecord records the outcome of a single scheduled job execution.
type ScheduledJobRunRecord struct {
	JobID         string `json:"job_id"`
	StartedAt     int64  `json:"started_at"`
	FinishedAt    int64  `json:"finished_at"`
	DurationMS    int64  `json:"duration_ms"`
	ExitCode      int    `json:"exit_code"`
	Status        string `json:"status"`
	OutputExcerpt string `json:"output_excerpt,omitempty"`
}

// LSPServerConfig configures a Language Server Protocol server for a project.
type LSPServerConfig struct {
	Command       []string `toml:"command" json:"command,omitempty"`
	Extensions    []string `toml:"extensions" json:"extensions,omitempty"`
	IdleTimeoutS  int      `toml:"idle_timeout_s" json:"idle_timeout_s,omitempty"`
	DiagTimeoutMS int      `toml:"diag_timeout_ms" json:"diag_timeout_ms,omitempty"`
}

// ProjectConfig declares a managed project repository in config.toml.
type ProjectConfig struct {
	ID              string                     `toml:"id"`
	Monogram        string                     `toml:"monogram"`
	CategoryGlyph   string                     `toml:"category_glyph"`
	DisplayName     string                     `toml:"display_name"`
	RootPath        string                     `toml:"root_path"`
	CapabilityTags  []string                   `toml:"capability_tags"`
	AccentToken     string                     `toml:"accent_token"`
	PinnedRank      *int                       `toml:"pinned_rank"`
	LSP             map[string]LSPServerConfig `toml:"lsp" json:"lsp,omitempty"`
	WorktreeInclude []string                   `toml:"worktree_include" json:"worktree_include,omitempty"`

	PlanSwarmReviewRounds *int `toml:"plan_swarm_review_rounds" json:"plan_swarm_review_rounds,omitempty"`
	ImplSwarmReviewRounds *int `toml:"impl_swarm_review_rounds" json:"impl_swarm_review_rounds,omitempty"`
}

// ApprovalsConfig configures policy broker deny globs and probe allowlist extensions.
type ApprovalsConfig struct {
	DenyGlobs          []string           `toml:"deny"`
	ReadOnlyStorePaths []string           `toml:"readonly_store_paths"`
	AllowProbeCommands []ProbeCommandRule `toml:"allow_probe_commands"`
}

// ProbeCommandRule extends ValidateReadOnlyProbe for a bare binary basename (no '/').
type ProbeCommandRule struct {
	Binary             string   `toml:"binary"`
	AllowedSubcommands []string `toml:"allowed_subcommands"`
	DeniedFlags        []string `toml:"denied_flags"`
}

// CredentialMaskConfig maps a child-visible environment variable to an allowed-host list
// and a daemon-side secret file served through the credential sentinel proxy.
type CredentialMaskConfig struct {
	EnvVar       string   `toml:"env_var" json:"env_var"`
	AllowedHosts []string `toml:"allowed_hosts" json:"allowed_hosts"`
	SecretFile   string   `toml:"secret_file" json:"secret_file"`
}

// SandboxConfig configures OS-native subprocess isolation and credential sentinel masking.
type SandboxConfig struct {
	Mode               string                 `toml:"mode" json:"mode,omitempty"`
	Backend            string                 `toml:"backend" json:"backend,omitempty"`
	FailIfUnavailable  *bool                  `toml:"fail_if_unavailable" json:"fail_if_unavailable,omitempty"`
	AllowNetwork       *bool                  `toml:"allow_network" json:"allow_network,omitempty"`
	DeniedReadPaths    []string               `toml:"denied_read_paths" json:"denied_read_paths,omitempty"`
	CredentialMasks    []CredentialMaskConfig `toml:"credential_masks" json:"credential_masks,omitempty"`
	SentinelUnixSocket string                 `toml:"sentinel_unix_socket" json:"sentinel_unix_socket,omitempty"`
}

// EffectiveMode returns the normalized sandbox mode, defaulting empty string to "off".
func (s SandboxConfig) EffectiveMode() string {
	if trimmed := strings.TrimSpace(s.Mode); trimmed != "" {
		return trimmed
	}
	return "off"
}

// EffectiveBackend returns the normalized sandbox backend, defaulting empty string to "auto".
func (s SandboxConfig) EffectiveBackend() string {
	if trimmed := strings.TrimSpace(s.Backend); trimmed != "" {
		return trimmed
	}
	return "auto"
}

// EffectiveFailIfUnavailable returns whether sandbox unavailability fails closed (default true).
func (s SandboxConfig) EffectiveFailIfUnavailable() bool {
	if s.FailIfUnavailable == nil {
		return true
	}
	return *s.FailIfUnavailable
}

// EffectiveAllowNetwork returns whether sandboxed subprocesses retain network access (default false).
func (s SandboxConfig) EffectiveAllowNetwork() bool {
	if s.AllowNetwork == nil {
		return false
	}
	return *s.AllowNetwork
}

// ExecutionConfig configures local semaphores and optional offload broker behavior.
//
// OffloadDirtyWorktreePolicy governs how the offload/ship path reacts to a worktree that still
// carries uncommitted changes at offload time. It is strictly distinct from the knowledge and
// adjudication clean-worktree guard (knowledge.ErrDirtyWorktreeForAutoFact), which always refuses
// unattended fact mutations on a dirty worktree regardless of this setting.
type ExecutionConfig struct {
	LightConcurrency           int           `toml:"light_concurrency"`
	HeavyConcurrency           int           `toml:"heavy_concurrency"`
	QueueWaitTimeoutS          int           `toml:"queue_wait_timeout_s"`
	SyncExecTimeoutS           int           `toml:"sync_exec_timeout_s"`
	ActivityTimeoutS           int           `toml:"activity_timeout_s"`
	CompactionTimeoutS         int           `toml:"compaction_timeout_s" json:"compaction_timeout_s,omitempty"`
	OffloadBrokerURL           string        `toml:"offload_broker_url"`
	OffloadCommand             string        `toml:"offload_command"`
	OffloadLeaseTTLSec         int           `toml:"offload_lease_ttl_s"`
	OffloadWoLGraceSec         int           `toml:"offload_wol_grace_s"`
	OffloadDirtyWorktreePolicy string        `toml:"dirty_worktree_policy" json:"dirty_worktree_policy,omitempty"`
	AutoOffloadPatterns        []string      `toml:"auto_offload_patterns" json:"auto_offload_patterns,omitempty"`
	Sandbox                    SandboxConfig `toml:"sandbox" json:"sandbox,omitempty"`
}

// DefaultAutoOffloadPatterns returns the canonical command prefixes routed through the offload
// broker when execution.auto_offload_patterns is left unset (nil).
func DefaultAutoOffloadPatterns() []string {
	return []string{
		"nix flake check",
		"nix build",
		"nix develop",
		"go test",
		"golangci-lint",
		"cargo build",
		"cargo test",
		"gradle",
		"./gradlew",
	}
}

// EffectiveAutoOffloadPatterns returns the configured auto-offload command patterns.
// A nil slice falls back to DefaultAutoOffloadPatterns; an explicit empty slice disables
// pattern matching entirely. The returned slice is always a shallow clone.
func (e ExecutionConfig) EffectiveAutoOffloadPatterns() []string {
	if e.AutoOffloadPatterns == nil {
		return DefaultAutoOffloadPatterns()
	}
	return slices.Clone(e.AutoOffloadPatterns)
}

// MatchAutoOffloadCommand reports whether cmd contains a shell command segment matching any of
// the given auto-offload patterns. Whitespace is normalized, cmd is split on unquoted/unescaped
// shell command separators (&&, ||, ;, |, newline), leading env assignments and wrapper prefixes
// are stripped, and each remaining segment is matched case-insensitively on token boundaries.
func MatchAutoOffloadCommand(cmd string, patterns []string) bool {
	if strings.TrimSpace(cmd) == "" || len(patterns) == 0 {
		return false
	}
	normalized := make([]string, 0, len(patterns))
	for _, p := range patterns {
		tp := normalizeAutoOffloadText(p)
		if tp == "" {
			continue
		}
		normalized = append(normalized, strings.ToLower(tp))
	}
	if len(normalized) == 0 {
		return false
	}
	for _, seg := range splitAutoOffloadSegments(cmd) {
		invocation := normalizeAutoOffloadText(stripAutoOffloadPrefixes(seg))
		if invocation == "" {
			continue
		}
		lowered := strings.ToLower(invocation)
		for _, p := range normalized {
			if matchAutoOffloadPattern(lowered, p) {
				return true
			}
		}
	}
	return false
}

func normalizeAutoOffloadText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func splitAutoOffloadSegments(cmd string) []string {
	var segs []string
	var b strings.Builder
	flush := func() {
		segs = append(segs, b.String())
		b.Reset()
	}
	var inSingle, inDouble, escaped bool
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if escaped {
			escaped = false
			b.WriteByte(c)
			continue
		}
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			b.WriteByte(c)
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
			b.WriteByte(c)
		case '\'':
			inSingle = true
			b.WriteByte(c)
		case '"':
			inDouble = true
			b.WriteByte(c)
		case '\n', ';':
			flush()
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				i++
			}
			flush()
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
			flush()
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return segs
}

func stripAutoOffloadPrefixes(segment string) string {
	s := strings.TrimSpace(segment)
	for {
		trimmed := strings.TrimSpace(strings.TrimLeft(s, "\"'`"))
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			return ""
		}
		head := fields[0]
		rest := fields[1:]
		if isAutoOffloadEnvAssignment(head) {
			s = strings.Join(rest, " ")
			continue
		}
		switch head {
		case "env", "time", "nice", "ionice":
			s = strings.Join(skipAutoOffloadWrapperOptions(rest, head), " ")
			continue
		case "nix":
			if len(rest) >= 2 && rest[0] == "shell" {
				if idx := autoOffloadIndexOfToken(rest, "-c"); idx >= 0 && idx+1 < len(rest) {
					s = strings.Join(rest[idx+1:], " ")
					continue
				}
			}
		case "sh", "bash":
			if len(rest) >= 1 && (rest[0] == "-c" || rest[0] == "-lc") {
				s = strings.Join(rest[1:], " ")
				continue
			}
		}
		return trimmed
	}
}

func isAutoOffloadEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	name := tok[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
			continue
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func skipAutoOffloadWrapperOptions(tokens []string, wrapper string) []string {
	i := 0
	for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
		flag := tokens[i]
		i++
		if (flag == "-n" || flag == "-c") && i < len(tokens) {
			i++
		}
	}
	if wrapper == "nice" || wrapper == "ionice" {
		if i < len(tokens) && autoOffloadAllDigits(tokens[i]) {
			i++
		}
	}
	return tokens[i:]
}

func autoOffloadIndexOfToken(tokens []string, target string) int {
	for i, tok := range tokens {
		if tok == target {
			return i
		}
	}
	return -1
}

func autoOffloadAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchAutoOffloadPattern(lowered, pattern string) bool {
	if lowered == pattern {
		return true
	}
	if !strings.HasPrefix(lowered, pattern) || len(lowered) == len(pattern) {
		return false
	}
	switch lowered[len(pattern)] {
	case ' ', '\t', '/', '"', '\'', '`':
		return true
	}
	return false
}

// OffloadDirtyWorktreePolicy values accepted by ExecutionConfig.OffloadDirtyWorktreePolicy.
const (
	// OffloadDirtyWorktreePolicyExternalSync is the default ("") behavior: sync the dirty
	// worktree state outward before offloading and continue.
	OffloadDirtyWorktreePolicyExternalSync = "external_sync"
	// OffloadDirtyWorktreePolicyFallbackLocal runs the workload locally when the worktree is dirty.
	OffloadDirtyWorktreePolicyFallbackLocal = "fallback_local"
	// OffloadDirtyWorktreePolicyReject refuses the offload outright when the worktree is dirty.
	OffloadDirtyWorktreePolicyReject = "reject"
)

// EffectiveOffloadDirtyWorktreePolicy resolves the empty default to "external_sync".
func (e ExecutionConfig) EffectiveOffloadDirtyWorktreePolicy() string {
	if e.OffloadDirtyWorktreePolicy == "" {
		return OffloadDirtyWorktreePolicyExternalSync
	}
	return e.OffloadDirtyWorktreePolicy
}

// QuotaConfig configures QuotaGuard enforcement.
type QuotaConfig struct {
	Mode                string                       `toml:"mode"`
	MinRemainingRatio   float64                      `toml:"min_remaining_ratio"`
	WarnRemainingRatio  float64                      `toml:"warn_remaining_ratio"`
	DailyTokenLimit     int64                        `toml:"daily_token_limit"`
	MonthlyTokenLimit   int64                        `toml:"monthly_token_limit"`
	DailyCostUSDLimit   float64                      `toml:"daily_cost_usd_limit"`
	MonthlyCostUSDLimit float64                      `toml:"monthly_cost_usd_limit"`
	CircuitBreaker429S  int                          `toml:"circuit_breaker_429_s"`
	ProbeCommand        []string                     `toml:"probe_command"`
	ProbeTimeoutS       int                          `toml:"probe_timeout_s"`
	ProbeCacheTTLS      int                          `toml:"probe_cache_ttl_s"`
	WaitOnExhaustion    bool                         `toml:"wait_on_exhaustion"`
	WaitPollIntervalS   int                          `toml:"wait_poll_interval_s"`
	MaxWaitS            int                          `toml:"max_wait_s"`
	GroupMap            map[string]string            `toml:"group_map"`
	BucketModelGlobs    map[string][]string          `toml:"bucket_model_globs"`
	Buckets             map[string]QuotaBucketConfig `toml:"buckets"`
}

// QuotaBucketConfig configures per-bucket quota limits, soft-limit fallback, billing cycle, and pricing.
type QuotaBucketConfig struct {
	Mode                   string  `toml:"mode" json:"mode"`
	DailyTokenLimit        int64   `toml:"daily_token_limit" json:"daily_token_limit"`
	MonthlyTokenLimit      int64   `toml:"monthly_token_limit" json:"monthly_token_limit"`
	DailyCostUSDLimit      float64 `toml:"daily_cost_usd_limit" json:"daily_cost_usd_limit"`
	Rolling24hCostUSDLimit float64 `toml:"rolling_24h_cost_usd_limit" json:"rolling_24h_cost_usd_limit"`
	MonthlyCostUSDLimit    float64 `toml:"monthly_cost_usd_limit" json:"monthly_cost_usd_limit"`
	SoftDailyLimit         bool    `toml:"soft_daily_limit" json:"soft_daily_limit"`
	OnSoftDailyLimit       string  `toml:"on_soft_daily_limit" json:"on_soft_daily_limit"`
	WaitOnExhaustion       *bool   `toml:"wait_on_exhaustion" json:"wait_on_exhaustion,omitempty"`
	WarnRemainingRatio     float64 `toml:"warn_remaining_ratio" json:"warn_remaining_ratio"`
	BillingCycleDay        int     `toml:"billing_cycle_day" json:"billing_cycle_day"`
	BillingTimezone        string  `toml:"billing_timezone" json:"billing_timezone"`
	FallbackEngine         string  `toml:"fallback_engine" json:"fallback_engine"`
	FallbackModel          string  `toml:"fallback_model" json:"fallback_model"`
	FallbackEffort         string  `toml:"fallback_effort" json:"fallback_effort"`
	PricingInputPerM       float64 `toml:"pricing_input_per_m" json:"pricing_input_per_m"`
	PricingCachedInputPerM float64 `toml:"pricing_cached_input_per_m" json:"pricing_cached_input_per_m"`
	PricingOutputPerM      float64 `toml:"pricing_output_per_m" json:"pricing_output_per_m"`
}

// ShipConfig configures post-gate shipping and checkpoint retention.
type ShipConfig struct {
	Policy                  string   `toml:"policy"`
	PRCommand               []string `toml:"pr_command"`
	MergeCommand            []string `toml:"merge_command"`
	PostShipHook            []string `toml:"post_ship_hook"`
	SelfHostHandoffProjects []string `toml:"self_host_handoff_projects"`
	CheckpointMaxTurns      int      `toml:"checkpoint_max_turns"`
	CheckpointRetentionDays int      `toml:"checkpoint_retention_days"`
	CommandTimeoutS         int      `toml:"command_timeout_s" json:"command_timeout_s,omitempty"`
}

// NotificationsConfig configures outbound notification sinks.
type NotificationsConfig struct {
	DesktopEnabled             bool                `toml:"desktop_enabled"`
	DesktopCommand             string              `toml:"desktop_command"`
	WebPushVAPIDPublicKey      string              `toml:"webpush_vapid_public_key"`
	WebPushVAPIDPrivateKeyFile string              `toml:"webpush_vapid_private_key_file"`
	WebPushSubject             string              `toml:"webpush_subject"`
	Webhooks                   []WebhookSinkConfig `toml:"webhooks"`
}

// WebhookSinkConfig configures a webhook notification target.
type WebhookSinkConfig struct {
	Name           string `toml:"name"`
	URL            string `toml:"url"`
	HMACSecretFile string `toml:"hmac_secret_file"`
	UpsertCapable  bool   `toml:"upsert_capable"`
	TimeoutS       int    `toml:"timeout_s"`
}

// LearningConfig configures automated learning, adjudication, epoch pruning, macro synthesis,
// adaptive effort escalation, and verification nudges.
type LearningConfig struct {
	AutoAdjudicate            bool   `toml:"auto_adjudicate"`
	FullAutoConsolidate       bool   `toml:"full_auto_consolidate"`
	AutoApproveMinScore       int    `toml:"auto_approve_min_score"`
	PruneIdleEpochs           int    `toml:"prune_idle_epochs"`
	GlobalPruneIdleEpochs     int    `toml:"global_prune_idle_epochs"`
	AutoMacroSynthesis        bool   `toml:"auto_macro_synthesis"`
	MacroMinOccurrences       int    `toml:"macro_min_occurrences"`
	MaxActiveMacrosPerProject int    `toml:"max_active_macros_per_project"`
	AdaptiveEffortEscalation  bool   `toml:"adaptive_effort_escalation"`
	StopVerifyNudgeEnabled    bool   `toml:"stop_verify_nudge_enabled"`
	AdjudicatorEngine         string `toml:"adjudicator_engine"`
	AdjudicatorModel          string `toml:"adjudicator_model"`
	AdjudicatorEffort         string `toml:"adjudicator_effort"`
}

// DefaultLearningConfig returns the canonical default LearningConfig.
func DefaultLearningConfig() LearningConfig {
	return LearningConfig{
		AutoAdjudicate:            true,
		FullAutoConsolidate:       false,
		AutoApproveMinScore:       80,
		PruneIdleEpochs:           50,
		GlobalPruneIdleEpochs:     80,
		AutoMacroSynthesis:        true,
		MacroMinOccurrences:       3,
		MaxActiveMacrosPerProject: 15,
		AdaptiveEffortEscalation:  true,
		StopVerifyNudgeEnabled:    true,
	}
}

// SwarmConfig configures multi-agent swarm defaults, limits, retention, and named presets.
type SwarmConfig struct {
	MaxWorkersPerSwarm  int                          `toml:"max_workers_per_swarm" json:"max_workers_per_swarm"`
	MaxReviewWorkers    int                          `toml:"max_review_workers" json:"max_review_workers"`
	DefaultTimeoutS     int                          `toml:"default_timeout_s" json:"default_timeout_s"`
	AnchorTimeoutS      int                          `toml:"anchor_timeout_s" json:"anchor_timeout_s"`
	Phase2TimeoutSec    int                          `toml:"phase2_timeout_s" json:"phase2_timeout_s"`
	DefaultMaxToolSteps int                          `toml:"default_max_tool_steps" json:"default_max_tool_steps"`
	DefaultMaxCostUSD   float64                      `toml:"default_max_cost_usd" json:"default_max_cost_usd"`
	RetentionHours      int                          `toml:"retention_hours" json:"retention_hours"`
	MaxRetainedRuns     int                          `toml:"max_retained_runs" json:"max_retained_runs"`
	Presets             map[string]SwarmPresetConfig `toml:"presets" json:"presets,omitempty"`
}

// SwarmPresetConfig defines a named swarm preset template in config.toml.
type SwarmPresetConfig struct {
	Kind              string `toml:"kind" json:"kind"`
	IsolationMode     string `toml:"isolation_mode" json:"isolation_mode"`
	AnchorAdjudicates bool   `toml:"anchor_adjudicates" json:"anchor_adjudicates"`
	// IncludeAnchor controls whether the preset's anchor template runs as a swarm
	// member next to the lenses. Nil (key omitted) preserves legacy behavior and
	// includes the anchor whenever Anchor != nil. An explicit false makes the preset
	// run lens-only even when Anchor is declared; the anchor template stays available
	// for swarm_anchor baseline resolution and explicit opt-in (a caller setting
	// include_anchor=true or supplying an anchor spec still gets an anchor).
	IncludeAnchor      *bool                 `toml:"include_anchor" json:"include_anchor,omitempty"`
	DefaultWorkerCount int                   `toml:"default_worker_count" json:"default_worker_count"`
	MaxWorkers         int                   `toml:"max_workers" json:"max_workers"`
	Quorum             int                   `toml:"quorum" json:"quorum"`
	FallbackMaxWorkers int                   `toml:"fallback_max_workers" json:"fallback_max_workers"`
	TimeoutS           int                   `toml:"timeout_s" json:"timeout_s"`
	MaxCostUSD         float64               `toml:"max_cost_usd" json:"max_cost_usd"`
	Anchor             *SwarmMemberTemplate  `toml:"anchor" json:"anchor,omitempty"`
	Lenses             []SwarmMemberTemplate `toml:"lenses" json:"lenses,omitempty"`
}

// SwarmMemberTemplate defines a member (anchor or lens worker) template for a swarm preset.
type SwarmMemberTemplate struct {
	ID              string `toml:"id" json:"id"`
	Title           string `toml:"title" json:"title"`
	Role            RoleID `toml:"role" json:"role,omitempty"`
	Engine          string `toml:"engine" json:"engine,omitempty"`
	Model           string `toml:"model" json:"model,omitempty"`
	Effort          string `toml:"effort" json:"effort,omitempty"`
	BehaviorProfile string `toml:"behavior_profile" json:"behavior_profile,omitempty"`
	PromptFocus     string `toml:"prompt_focus" json:"prompt_focus,omitempty"`
	MaxToolSteps    int    `toml:"max_tool_steps" json:"max_tool_steps,omitempty"`
}

// DefaultSwarmConfig returns the canonical default SwarmConfig.
func DefaultSwarmConfig() SwarmConfig {
	return SwarmConfig{
		MaxWorkersPerSwarm:  6,
		MaxReviewWorkers:    5,
		DefaultTimeoutS:     0,
		AnchorTimeoutS:      0,
		Phase2TimeoutSec:    0,
		DefaultMaxToolSteps: 25,
		DefaultMaxCostUSD:   2.50,
		RetentionHours:      168,
		MaxRetainedRuns:     DefaultSwarmMaxRetainedRuns,
	}
}

// MiddlewareSpec configures a pre/post prompt middleware plugin.
type MiddlewareSpec struct {
	ID       string   `toml:"id"`
	Kind     string   `toml:"kind"`
	Endpoint string   `toml:"endpoint"`
	Command  []string `toml:"command"`
	Stage    string   `toml:"stage"`
	TimeoutS int      `toml:"timeout_s"`
	FailOpen bool     `toml:"fail_open"`
}

// EnginesConfig is the root schema of engines.toml.
type EnginesConfig struct {
	Engines map[string]EngineSpec `toml:"engines"`
}

// ACPDialectConfig configures ACP subprocess dialect conventions such as metadata namespace,
// add-dir CLI flag, hooks relative path, and skills relative directory.
type ACPDialectConfig struct {
	SystemPromptMetaNamespace string `toml:"system_prompt_meta_namespace,omitempty" json:"system_prompt_meta_namespace,omitempty"`
	AddDirFlag                string `toml:"add_dir_flag,omitempty" json:"add_dir_flag,omitempty"`
	HooksRelPath              string `toml:"hooks_rel_path,omitempty" json:"hooks_rel_path,omitempty"`
	SkillsRelDir              string `toml:"skills_rel_dir,omitempty" json:"skills_rel_dir,omitempty"`
}

// EngineSpec declares an ACP subprocess or direct HTTP engine adapter.
type EngineSpec struct {
	Kind                       string            `toml:"kind"`
	Command                    string            `toml:"command"`
	Endpoint                   string            `toml:"endpoint"`
	APIKeyFile                 string            `toml:"api_key_file"`
	Args                       []string          `toml:"args"`
	Env                        map[string]string `toml:"env"`
	QuotaBucket                string            `toml:"quota_bucket"`
	UnlimitedQuota             bool              `toml:"unlimited_quota"`
	RequestPermission          bool              `toml:"request_permission"`
	NativeShellDenyFatal       bool              `toml:"native_shell_deny_fatal"`
	SupportsMidTurnSteer       bool              `toml:"supports_mid_turn_steer"`
	SupportsSessionLoad        bool              `toml:"supports_session_load"`
	SupportsSessionFork        bool              `toml:"supports_session_fork"`
	SupportsSystemPromptAppend bool              `toml:"supports_system_prompt_append"`
	SupportsPreToolUseHook     bool              `toml:"supports_pre_tool_use_hook"`
	SupportsNativeToolDisable  bool              `toml:"supports_native_tool_disable"`
	PassthroughConfigPath      string            `toml:"passthrough_config_path"`
	PreTurnCommand             []string          `toml:"pre_turn_command"`
	PreTurnTimeoutS            int               `toml:"pre_turn_timeout_s"`
	HealthCommand              []string          `toml:"health_command"`
	HealthTimeoutS             int               `toml:"health_timeout_s"`
	ActivityTimeoutS           int               `toml:"activity_timeout_s"`
	MaxConcurrentRequests      int               `toml:"max_concurrent_requests"`
	MaxRPM                     int               `toml:"max_rpm"`
	DefaultMaxTokens           int               `toml:"default_max_tokens"`
	ReadOnlyMaxTokens          int               `toml:"read_only_max_tokens"`
	SessionIDHeader            string            `toml:"session_id_header"`
	ExtraHeaders               map[string]string `toml:"extra_headers"`
	SupportsReasoningEffort    bool              `toml:"supports_reasoning_effort"`
	ACPDialect                 *ACPDialectConfig `toml:"acp_dialect,omitempty" json:"acp_dialect,omitempty"`
}

// EffectiveACPDialect returns the resolved ACP dialect settings for e with canonical defaults.
func (e EngineSpec) EffectiveACPDialect() ACPDialectConfig {
	out := ACPDialectConfig{
		SystemPromptMetaNamespace: "antigravity",
		AddDirFlag:                "--add-dir",
		HooksRelPath:              ".agents/hooks.json",
		SkillsRelDir:              ".agents/skills",
	}
	if e.ACPDialect == nil {
		return out
	}
	if ns := strings.TrimSpace(e.ACPDialect.SystemPromptMetaNamespace); ns != "" {
		out.SystemPromptMetaNamespace = ns
	}
	if flag := strings.TrimSpace(e.ACPDialect.AddDirFlag); flag != "" {
		if flag == "none" {
			out.AddDirFlag = ""
		} else {
			out.AddDirFlag = flag
		}
	}
	if hooks := strings.TrimSpace(e.ACPDialect.HooksRelPath); hooks != "" {
		out.HooksRelPath = hooks
	}
	if skills := strings.TrimSpace(e.ACPDialect.SkillsRelDir); skills != "" {
		out.SkillsRelDir = skills
	}
	return out
}

// RoutingConfig is the root schema of routing.toml.
type RoutingConfig struct {
	DisallowModels   []string               `toml:"disallow_models"`
	Roles            map[RoleID]RoleBinding `toml:"roles"`
	OptionalProfiles map[string]RoleBinding `toml:"optional_profiles"`
	Models           []ModelCatalogEntry    `toml:"models" json:"models,omitempty"`
}

// RoleBinding binds a role or optional profile to an engine, model, and behavior profile.
type RoleBinding struct {
	Engine          string `toml:"engine"`
	Model           string `toml:"model"`
	DefaultEffort   string `toml:"default_effort" json:"default_effort,omitempty"`
	BehaviorProfile string `toml:"behavior_profile"`
	Vision          bool   `toml:"vision"`
}

// ModelCatalogEntry declares an interactive model selectable in the UI or CLI.
type ModelCatalogEntry struct {
	Model           string   `toml:"model" json:"model"`
	DisplayName     string   `toml:"display_name,omitempty" json:"display_name,omitempty"`
	Engine          string   `toml:"engine" json:"engine"`
	BehaviorProfile string   `toml:"behavior_profile" json:"behavior_profile"`
	Efforts         []string `toml:"efforts,omitempty" json:"efforts,omitempty"`
	DefaultEffort   string   `toml:"default_effort,omitempty" json:"default_effort,omitempty"`
	Vision          *bool    `toml:"vision,omitempty" json:"vision,omitempty"`
}

// PromptOverlayConfig configures Layer A static prefix and dynamic tail reanchor templates.
type PromptOverlayConfig struct {
	StaticPrefixAddendum string `toml:"static_prefix_addendum" json:"static_prefix_addendum"`
	DynamicTailReanchor  string `toml:"dynamic_tail_reanchor" json:"dynamic_tail_reanchor"`
}

// EditStrategyConfig configures Layer A edit pipeline behavior.
type EditStrategyConfig struct {
	Mode                   string `toml:"mode" json:"mode"`
	MaxSingleEditLines     int    `toml:"max_single_edit_lines" json:"max_single_edit_lines"`
	BlockShellFileMutation bool   `toml:"block_shell_file_mutation" json:"block_shell_file_mutation"`
}

// ToolPresetConfig configures MCP tool preset, truncation limit, and native shell guard.
type ToolPresetConfig struct {
	Preset               string `toml:"preset" json:"preset"`
	ToolOutputMaxLines   int    `toml:"tool_output_max_lines" json:"tool_output_max_lines"`
	NativeShellDenyFatal bool   `toml:"native_shell_deny_fatal" json:"native_shell_deny_fatal"`
	ShellRTKCompress     bool   `toml:"shell_rtk_compress" json:"shell_rtk_compress,omitempty"`
}

// ContextPolicyConfig configures context pruning, handoff thresholds, and fork sharing.
type ContextPolicyConfig struct {
	PruneAfterTurns      int  `toml:"prune_after_turns" json:"prune_after_turns"`
	HandoffThresholdPct  int  `toml:"handoff_threshold_pct" json:"handoff_threshold_pct"`
	ContextWindowTokens  int  `toml:"context_window_tokens" json:"context_window_tokens,omitempty"`
	MaxActiveSkills      int  `toml:"max_active_skills" json:"max_active_skills"`
	SubtaskPrefixSharing bool `toml:"subtask_prefix_sharing" json:"subtask_prefix_sharing"`
}

// EnginePassthroughConfig configures Layer B engine-owned passthrough options.
type EnginePassthroughConfig struct {
	ReasoningTraceMode  string `toml:"reasoning_trace_mode" json:"reasoning_trace_mode"`
	CacheHintMode       string `toml:"cache_hint_mode" json:"cache_hint_mode"`
	ForceToolChoiceAuto bool   `toml:"force_tool_choice_auto" json:"force_tool_choice_auto"`
	DisableNativeTools  bool   `toml:"disable_native_tools" json:"disable_native_tools"`
}

// WorkflowPolicyConfig configures plan gating, replanning, review strictness, and middleware.
type WorkflowPolicyConfig struct {
	RequirePlanAboveFiles    int      `toml:"require_plan_above_files" json:"require_plan_above_files"`
	MaxSameErrorBeforeReplan int      `toml:"max_same_error_before_replan" json:"max_same_error_before_replan"`
	ReviewStrictness         string   `toml:"review_strictness" json:"review_strictness"`
	Middleware               []string `toml:"middleware" json:"middleware"`
	// PlanSwarmExemptMaxFiles bounds the deterministic follow-up exemption for
	// ace_flow_add_nodes: 0 (default) keeps the per-turn plan-swarm gate fail-closed for
	// every kind="agent" wave, while 1..10 allows a single agent follow-up node that only
	// re-touches already-active flow target files.
	PlanSwarmExemptMaxFiles int `toml:"plan_swarm_exempt_max_files" json:"plan_swarm_exempt_max_files,omitempty"`
}

// ModelBehaviorProfile is the resolved model adaptation profile after inherits merging.
type ModelBehaviorProfile struct {
	ProfileID         string                  `toml:"profile_id" json:"profile_id"`
	Inherits          string                  `toml:"inherits" json:"inherits"`
	MatchPatterns     []string                `toml:"match_patterns" json:"match_patterns"`
	LazyMCPSchemas    bool                    `toml:"lazy_mcp_schemas" json:"lazy_mcp_schemas,omitempty"`
	PromptOverlay     PromptOverlayConfig     `toml:"prompt_overlay" json:"prompt_overlay"`
	EditStrategy      EditStrategyConfig      `toml:"edit_strategy" json:"edit_strategy"`
	ToolPreset        ToolPresetConfig        `toml:"tool_preset" json:"tool_preset"`
	ContextPolicy     ContextPolicyConfig     `toml:"context_policy" json:"context_policy"`
	EnginePassthrough EnginePassthroughConfig `toml:"engine_passthrough" json:"engine_passthrough"`
	WorkflowPolicy    WorkflowPolicyConfig    `toml:"workflow_policy" json:"workflow_policy"`
}

// RawModelBehaviorProfile preserves key presence via pointers so inheritance can distinguish
// omitted fields from explicit zero/empty values.
type RawModelBehaviorProfile struct {
	SourcePath        string                     `toml:"-"`
	ProfileID         *string                    `toml:"profile_id"`
	Inherits          *string                    `toml:"inherits"`
	MatchPatterns     *[]string                  `toml:"match_patterns"`
	LazyMCPSchemas    *bool                      `toml:"lazy_mcp_schemas"`
	PromptOverlay     rawPromptOverlayConfig     `toml:"prompt_overlay"`
	EditStrategy      rawEditStrategyConfig      `toml:"edit_strategy"`
	ToolPreset        rawToolPresetConfig        `toml:"tool_preset"`
	ContextPolicy     rawContextPolicyConfig     `toml:"context_policy"`
	EnginePassthrough rawEnginePassthroughConfig `toml:"engine_passthrough"`
	WorkflowPolicy    rawWorkflowPolicyConfig    `toml:"workflow_policy"`
}

type rawPromptOverlayConfig struct {
	StaticPrefixAddendum *string `toml:"static_prefix_addendum"`
	DynamicTailReanchor  *string `toml:"dynamic_tail_reanchor"`
}

type rawEditStrategyConfig struct {
	Mode                   *string `toml:"mode"`
	MaxSingleEditLines     *int    `toml:"max_single_edit_lines"`
	BlockShellFileMutation *bool   `toml:"block_shell_file_mutation"`
}

type rawToolPresetConfig struct {
	Preset               *string `toml:"preset"`
	ToolOutputMaxLines   *int    `toml:"tool_output_max_lines"`
	NativeShellDenyFatal *bool   `toml:"native_shell_deny_fatal"`
	ShellRTKCompress     *bool   `toml:"shell_rtk_compress"`
}

type rawContextPolicyConfig struct {
	PruneAfterTurns      *int  `toml:"prune_after_turns"`
	HandoffThresholdPct  *int  `toml:"handoff_threshold_pct"`
	ContextWindowTokens  *int  `toml:"context_window_tokens"`
	MaxActiveSkills      *int  `toml:"max_active_skills"`
	SubtaskPrefixSharing *bool `toml:"subtask_prefix_sharing"`
}

type rawEnginePassthroughConfig struct {
	ReasoningTraceMode  *string `toml:"reasoning_trace_mode"`
	CacheHintMode       *string `toml:"cache_hint_mode"`
	ForceToolChoiceAuto *bool   `toml:"force_tool_choice_auto"`
	DisableNativeTools  *bool   `toml:"disable_native_tools"`
}

type rawWorkflowPolicyConfig struct {
	RequirePlanAboveFiles    *int      `toml:"require_plan_above_files"`
	MaxSameErrorBeforeReplan *int      `toml:"max_same_error_before_replan"`
	ReviewStrictness         *string   `toml:"review_strictness"`
	Middleware               *[]string `toml:"middleware"`
	PlanSwarmExemptMaxFiles  *int      `toml:"plan_swarm_exempt_max_files"`
}

// ProjectRepoConfig is the schema of <repo>/.ace/project.toml.
type ProjectRepoConfig struct {
	Policy          RepoPolicyConfig     `toml:"policy"`
	SubsystemGlobs  map[string][]string  `toml:"subsystem_globs"`
	Gates           []GateSpec           `toml:"gates"`
	VisualChecks    []VisualCheckSpec    `toml:"visual_checks"`
	PostApplyProbes []PostApplyProbeSpec `toml:"post_apply_probes"`
	// LSP is parsed and schema-validated for compatibility only; the daemon never executes
	// commands from untrusted repo-local .ace/project.toml (use ProjectConfig.LSP in config.toml).
	LSP             map[string]LSPServerConfig `toml:"lsp" json:"lsp,omitempty"`
	WorktreeInclude []string                   `toml:"worktree_include" json:"worktree_include,omitempty"`
}

// RepoPolicyConfig configures repository-level verification policy.
type RepoPolicyConfig struct {
	MaxSubsystemsPerWave int      `toml:"max_subsystems_per_wave"`
	ReproduceBeforeFix   bool     `toml:"reproduce_before_fix"`
	SensitiveGlobs       []string `toml:"sensitive_globs"`
}

// GateSpec defines a mechanical verification gate command.
type GateSpec struct {
	Name      string `toml:"name"`
	Cmd       string `toml:"cmd"`
	Backend   string `toml:"backend"`
	LockClass string `toml:"lock_class"`
}

// VisualCheckSpec defines a visual capture and inspection gate.
type VisualCheckSpec struct {
	Name              string            `toml:"name"`
	CaptureKind       string            `toml:"capture_kind"`
	Backend           string            `toml:"backend"`
	LockClass         string            `toml:"lock_class"`
	Target            string            `toml:"target"`
	TriggerGlobs      []string          `toml:"trigger_globs"`
	ExcludeGlobs      []string          `toml:"exclude_globs" json:"exclude_globs,omitempty"`
	Viewports         []string          `toml:"viewports"`
	PresentationMode  string            `toml:"presentation_mode"`
	BaselinePolicy    string            `toml:"baseline_policy"`
	MaxPixelDiffRatio float64           `toml:"max_pixel_diff_ratio"`
	ZeroDiffPolicy    string            `toml:"zero_diff_policy" json:"zero_diff_policy,omitempty"`
	OnInfraError      string            `toml:"on_infra_error"`
	DOMInvariants     DOMInvariantsSpec `toml:"dom_invariants"`
	VLMSelfInspect    bool              `toml:"vlm_self_inspect"`
	MaxVLMImages      int               `toml:"max_vlm_images"`
	VLMMaxDimensionPx int               `toml:"vlm_max_dimension_px"`
}

// ZeroDiffPolicy values accepted by VisualCheckSpec.ZeroDiffPolicy.
const (
	// ZeroDiffPolicyRequireDiff is the backward-compatible default (""): an all-viewport
	// pixel_diff_ratio == 0.0 is treated as a zero_visual_change Stage B1 strike.
	ZeroDiffPolicyRequireDiff = "require_diff"
	// ZeroDiffPolicyAllowIfB2Passes accepts an all-viewport pixel_diff_ratio == 0.0 as
	// baseline_status "unchanged_verified" when every Stage B2 DOM/WCAG invariant passes.
	ZeroDiffPolicyAllowIfB2Passes = "allow_if_b2_passes"
)

// EffectiveZeroDiffPolicy resolves the empty default to "require_diff".
func (v VisualCheckSpec) EffectiveZeroDiffPolicy() string {
	if v.ZeroDiffPolicy == "" {
		return ZeroDiffPolicyRequireDiff
	}
	return v.ZeroDiffPolicy
}

// DOMInvariantsSpec defines Stage B2 DOM and contrast invariant checks.
type DOMInvariantsSpec struct {
	NoHorizontalOverflow bool    `toml:"no_horizontal_overflow"`
	MinTouchTargetPx     int     `toml:"min_touch_target_px"`
	MinInlineControlPx   int     `toml:"min_inline_control_px"`
	CheckClippedZeroSize bool    `toml:"check_clipped_zero_size"`
	OSKNoOcclusion       bool    `toml:"osk_no_occlusion"`
	MinWCAGContrast      float64 `toml:"min_wcag_contrast"`
}

// PostApplyProbeSpec defines a post-apply health probe with automatic rollback.
type PostApplyProbeSpec struct {
	Name          string `toml:"name"`
	PreCaptureCmd string `toml:"pre_capture_cmd"`
	ApplyCmd      string `toml:"apply_cmd"`
	ProbeCmd      string `toml:"probe_cmd"`
	RollbackCmd   string `toml:"rollback_cmd"`
	TimeoutSec    int    `toml:"timeout_sec"`
}

// LoadedPlugin records metadata about a discovered drop-in plugin.
type LoadedPlugin struct {
	ID                   string   `json:"id"`
	Version              string   `json:"version"`
	Category             string   `json:"category"`
	Dir                  string   `json:"dir"`
	Enabled              bool     `json:"enabled"`
	ManifestEnabled      bool     `json:"manifest_enabled"`
	Description          string   `json:"description,omitempty"`
	ProvidedEngines      []string `json:"provided_engines,omitempty"`
	ProvidedModelsCount  int      `json:"provided_models_count"`
	ProvidedBucketsCount int      `json:"provided_buckets_count"`
	ProvidedPresetsCount int      `json:"provided_presets_count"`
	ProvidedJobsCount    int      `json:"provided_jobs_count"`
	HasCredentials       bool     `json:"has_credentials"`
}

// PluginNotificationsSpec declares notification sinks contributed by a plugin.
type PluginNotificationsSpec struct {
	Webhooks []WebhookSinkConfig `toml:"webhooks"`
}

// PluginQuotaOverride selectively overrides DaemonConfig.Quota fields from a plugin.
type PluginQuotaOverride struct {
	Mode               *string   `toml:"mode"`
	ProbeCommand       *[]string `toml:"probe_command"`
	ProbeTimeoutSec    *int      `toml:"probe_timeout_s"`
	ProbeCacheTTLSec   *int      `toml:"probe_cache_ttl_s"`
	MinRemainingRatio  *float64  `toml:"min_remaining_ratio"`
	WarnRemainingRatio *float64  `toml:"warn_remaining_ratio"`
}

// PluginExecutionOverride selectively overrides DaemonConfig.Execution fields from a plugin.
type PluginExecutionOverride struct {
	OffloadBrokerURL   *string `toml:"offload_broker_url"`
	OffloadCommand     *string `toml:"offload_command"`
	OffloadLeaseTTLSec *int    `toml:"offload_lease_ttl_s"`
	OffloadWoLGraceSec *int    `toml:"offload_wol_grace_s"`
}

// PluginShipOverride selectively overrides DaemonConfig.Ship fields from a plugin.
type PluginShipOverride struct {
	Policy       *string   `toml:"policy"`
	PRCommand    *[]string `toml:"pr_command"`
	MergeCommand *[]string `toml:"merge_command"`
	PostShipHook *[]string `toml:"post_ship_hook"`
}

// PluginServerOverride selectively overrides server listener/webhook fields from a plugin.
type PluginServerOverride struct {
	CompatStatusListen       *string   `toml:"compat_status_listen"`
	AuthTokenFile            *string   `toml:"auth_token_file"`
	AllowedOrigins           *[]string `toml:"allowed_origins"`
	ForgejoWebhookSecretFile *string   `toml:"forgejo_webhook_secret_file"`
	ForgejoReproCommand      *[]string `toml:"forgejo_repro_command"`
	GitHubWebhookSecretFile  *string   `toml:"github_webhook_secret_file"`
	GitHubReproEnabled       *bool     `toml:"github_repro_enabled"`
	GitHubReproCommand       *string   `toml:"github_repro_command"`
	GitLabWebhookSecretFile  *string   `toml:"gitlab_webhook_secret_file"`
	GitLabReproEnabled       *bool     `toml:"gitlab_repro_enabled"`
	GitLabReproCommand       *string   `toml:"gitlab_repro_command"`
	GenericWebhookSecretFile *string   `toml:"generic_webhook_secret_file"`
	GenericReproEnabled      *bool     `toml:"generic_repro_enabled"`
	GenericReproCommand      *string   `toml:"generic_repro_command"`
}

// PluginManifest is the strict TOML schema of <plugin-dir>/plugin.toml.
type PluginManifest struct {
	ID                    string                       `toml:"id"`
	Version               string                       `toml:"version"`
	Category              string                       `toml:"category"`
	Enabled               *bool                        `toml:"enabled"`
	Description           string                       `toml:"description"`
	Engines               map[string]EngineSpec        `toml:"engines"`
	Roles                 map[RoleID]RoleBinding       `toml:"roles"`
	OptionalProfiles      map[string]RoleBinding       `toml:"optional_profiles"`
	Models                []ModelCatalogEntry          `toml:"models"`
	Middleware            []MiddlewareSpec             `toml:"middleware"`
	Notifications         PluginNotificationsSpec      `toml:"notifications"`
	ScheduledJobs         []ScheduledJobConfig         `toml:"scheduled_jobs"`
	AllowProbeCommands    []ProbeCommandRule           `toml:"allow_probe_commands"`
	QuotaGroupMap         map[string]string            `toml:"quota_group_map"`
	QuotaBucketModelGlobs map[string][]string          `toml:"quota_bucket_model_globs"`
	QuotaBuckets          map[string]QuotaBucketConfig `toml:"quota_buckets"`
	QuotaOverride         *PluginQuotaOverride         `toml:"quota_override"`
	SwarmPresets          map[string]SwarmPresetConfig `toml:"swarm_presets"`
	Projects              []ProjectConfig              `toml:"projects"`
	OwnerProfileFile      *string                      `toml:"owner_profile_file"`
	ApprovalsDeny         []string                     `toml:"approvals_deny"`
	CachePruneDirs        []string                     `toml:"cache_prune_dirs"`
	StaleTerms            []string                     `toml:"stale_terms"`
	GrandfatheredSkills   []string                     `toml:"grandfathered_skills"`
	ExecutionOverride     *PluginExecutionOverride     `toml:"execution_override"`
	ShipOverride          *PluginShipOverride          `toml:"ship_override"`
	ServerOverride        *PluginServerOverride        `toml:"server_override"`
}

// Bundle contains a fully loaded, resolved, and cross-validated configuration set.
// QuarantinedSlots maps the name of a routing role, optional profile, model catalog entry,
// or auxiliary engine reference that Fail-Isolated Quarantine had to isolate during boot to
// the diagnostic reason it could not resolve. It is empty for a strictly valid bundle.
type Bundle struct {
	Daemon           DaemonConfig
	Engines          EnginesConfig
	Routing          RoutingConfig
	Profiles         map[string]ModelBehaviorProfile
	Plugins          []LoadedPlugin
	QuarantinedSlots map[string]string
}

// QuarantinedSlotNames returns the sorted names of every quarantined slot in b.
func (b *Bundle) QuarantinedSlotNames() []string {
	if b == nil || len(b.QuarantinedSlots) == 0 {
		return nil
	}
	names := make([]string, 0, len(b.QuarantinedSlots))
	for name := range b.QuarantinedSlots {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type engineModelKey struct {
	engine string
	model  string
}

func cloneModelCatalogEntry(e ModelCatalogEntry) ModelCatalogEntry {
	out := e
	if e.Efforts != nil {
		out.Efforts = append([]string(nil), e.Efforts...)
	}
	if e.Vision != nil {
		v := *e.Vision
		out.Vision = &v
	}
	return out
}

func roleBindingToCatalogEntry(rb RoleBinding) ModelCatalogEntry {
	var visionPtr *bool
	if rb.Vision {
		v := true
		visionPtr = &v
	}
	var efforts []string
	eff := strings.TrimSpace(rb.DefaultEffort)
	if eff != "" {
		efforts = []string{eff}
	}
	return ModelCatalogEntry{
		Model:           rb.Model,
		Engine:          rb.Engine,
		BehaviorProfile: rb.BehaviorProfile,
		Efforts:         efforts,
		DefaultEffort:   eff,
		Vision:          visionPtr,
	}
}

func (b *Bundle) isReadOnlyProfile(profileID string) bool {
	if b == nil || b.Profiles == nil {
		return false
	}
	p, ok := b.Profiles[profileID]
	return ok && p.EditStrategy.Mode == "read_only"
}

// ResolvedModelCatalog returns the deterministic interactive model catalog for b.
// When Routing.Models is non-empty, it returns cloned entries from Routing.Models plus any
// non-read_only OptionalProfiles (sorted by key) whose (engine, model) pair is not already present.
// When Routing.Models is empty, it falls back to deduplicating (engine, model) across Roles
// (in canonical order: implementer, architect, fast, reviewer, skipping read_only profiles unless
// no other entry uses that pair) plus OptionalProfiles (sorted by key), propagating DefaultEffort
// and Vision.
func (b *Bundle) ResolvedModelCatalog() []ModelCatalogEntry {
	if b == nil {
		return nil
	}

	optKeys := make([]string, 0, len(b.Routing.OptionalProfiles))
	for k := range b.Routing.OptionalProfiles {
		optKeys = append(optKeys, k)
	}
	sort.Strings(optKeys)

	if len(b.Routing.Models) > 0 {
		out := make([]ModelCatalogEntry, 0, len(b.Routing.Models))
		seen := make(map[engineModelKey]bool, len(b.Routing.Models))
		for _, m := range b.Routing.Models {
			seen[engineModelKey{engine: m.Engine, model: m.Model}] = true
			out = append(out, cloneModelCatalogEntry(m))
		}
		for _, k := range optKeys {
			rb := b.Routing.OptionalProfiles[k]
			if b.isReadOnlyProfile(rb.BehaviorProfile) {
				continue
			}
			key := engineModelKey{engine: rb.Engine, model: rb.Model}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, roleBindingToCatalogEntry(rb))
		}
		return out
	}

	canonicalRoles := []RoleID{RoleImplementer, RoleArchitect, RoleFast, RoleReviewer}
	candidates := make([]RoleBinding, 0, len(canonicalRoles)+len(optKeys))
	for _, role := range canonicalRoles {
		if rb, ok := b.Routing.Roles[role]; ok {
			candidates = append(candidates, rb)
		}
	}
	for _, k := range optKeys {
		candidates = append(candidates, b.Routing.OptionalProfiles[k])
	}

	out := make([]ModelCatalogEntry, 0, len(candidates))
	indexByKey := make(map[engineModelKey]int, len(candidates))
	var readOnlyDeferred []RoleBinding

	propagate := func(idx int, rb RoleBinding) {
		if eff := strings.TrimSpace(rb.DefaultEffort); eff != "" {
			if out[idx].DefaultEffort == "" {
				out[idx].DefaultEffort = eff
			}
			if !slices.Contains(out[idx].Efforts, eff) {
				out[idx].Efforts = append(out[idx].Efforts, eff)
			}
		}
		if (out[idx].Vision == nil || !*out[idx].Vision) && rb.Vision {
			v := true
			out[idx].Vision = &v
		}
	}

	for _, rb := range candidates {
		if b.isReadOnlyProfile(rb.BehaviorProfile) {
			readOnlyDeferred = append(readOnlyDeferred, rb)
			continue
		}
		key := engineModelKey{engine: rb.Engine, model: rb.Model}
		if idx, exists := indexByKey[key]; exists {
			propagate(idx, rb)
			continue
		}
		indexByKey[key] = len(out)
		out = append(out, roleBindingToCatalogEntry(rb))
	}

	for _, rb := range readOnlyDeferred {
		key := engineModelKey{engine: rb.Engine, model: rb.Model}
		if idx, exists := indexByKey[key]; exists {
			propagate(idx, rb)
			continue
		}
		indexByKey[key] = len(out)
		out = append(out, roleBindingToCatalogEntry(rb))
	}

	return out
}

// FindModelCatalogEntry finds a catalog entry matching exact (engineID, modelID) when engineID != "",
// or the first entry matching modelID when engineID == "".
func (b *Bundle) FindModelCatalogEntry(engineID, modelID string) (ModelCatalogEntry, bool) {
	if b == nil || modelID == "" {
		return ModelCatalogEntry{}, false
	}
	for _, entry := range b.ResolvedModelCatalog() {
		if entry.Model != modelID {
			continue
		}
		if engineID == "" || entry.Engine == engineID {
			return entry, true
		}
	}
	return ModelCatalogEntry{}, false
}

// ResolvedReviewModelCatalog returns the deterministic model catalog for review and read-only
// feature slots. It starts with all entries from ResolvedModelCatalog() and appends any missing
// (engine, model) entries from Routing.Roles[RoleReviewer] and read_only OptionalProfiles
// (in sorted key order), preserving Vision, BehaviorProfile, DefaultEffort, and Efforts.
func (b *Bundle) ResolvedReviewModelCatalog() []ModelCatalogEntry {
	if b == nil {
		return nil
	}

	out := b.ResolvedModelCatalog()
	indexByKey := make(map[engineModelKey]int, len(out))
	for i, entry := range out {
		indexByKey[engineModelKey{engine: entry.Engine, model: entry.Model}] = i
	}

	findModelMeta := func(engineID, modelID string) (ModelCatalogEntry, bool) {
		var fallback ModelCatalogEntry
		hasFallback := false
		for _, m := range b.Routing.Models {
			if m.Model != modelID {
				continue
			}
			if m.Engine == engineID {
				return m, true
			}
			if !hasFallback {
				fallback = m
				hasFallback = true
			}
		}
		return fallback, hasFallback
	}

	appendBinding := func(rb RoleBinding) {
		if strings.TrimSpace(rb.Model) == "" {
			return
		}
		key := engineModelKey{engine: rb.Engine, model: rb.Model}
		if idx, exists := indexByKey[key]; exists {
			if out[idx].Vision == nil && rb.Vision {
				v := true
				out[idx].Vision = &v
			}
			return
		}
		entry := roleBindingToCatalogEntry(rb)
		if m, ok := findModelMeta(rb.Engine, rb.Model); ok {
			if len(m.Efforts) > 0 {
				entry.Efforts = append([]string(nil), m.Efforts...)
				if entry.DefaultEffort != "" && !slices.Contains(entry.Efforts, entry.DefaultEffort) {
					entry.Efforts = append(entry.Efforts, entry.DefaultEffort)
				}
			}
			if entry.DisplayName == "" && strings.TrimSpace(m.DisplayName) != "" {
				entry.DisplayName = strings.TrimSpace(m.DisplayName)
			}
		}
		indexByKey[key] = len(out)
		out = append(out, entry)
	}

	if rb, ok := b.Routing.Roles[RoleReviewer]; ok {
		appendBinding(rb)
	}

	optKeys := make([]string, 0, len(b.Routing.OptionalProfiles))
	for k := range b.Routing.OptionalProfiles {
		optKeys = append(optKeys, k)
	}
	sort.Strings(optKeys)
	for _, k := range optKeys {
		rb := b.Routing.OptionalProfiles[k]
		if !b.isReadOnlyProfile(rb.BehaviorProfile) {
			continue
		}
		appendBinding(rb)
	}

	return out
}

// FindReviewModelCatalogEntry finds a review-catalog entry matching exact (engineID, modelID)
// when engineID != "", or the first entry matching modelID when engineID == "".
func (b *Bundle) FindReviewModelCatalogEntry(modelID, engineID string) (ModelCatalogEntry, bool) {
	modelID = strings.TrimSpace(modelID)
	engineID = strings.TrimSpace(engineID)
	if b == nil || modelID == "" {
		return ModelCatalogEntry{}, false
	}
	for _, entry := range b.ResolvedReviewModelCatalog() {
		if entry.Model != modelID {
			continue
		}
		if engineID == "" || entry.Engine == engineID {
			return entry, true
		}
	}
	return ModelCatalogEntry{}, false
}

// Feature slot identifiers for per-feature model overrides.
const (
	FeatureSlotChat          = "chat"
	FeatureSlotFlowAgent     = "flow_agent"
	FeatureSlotArchitect     = "architect"
	FeatureSlotReview        = "review"
	FeatureSlotSwarmLens     = "swarm_lens"
	FeatureSlotSwarmAnchor   = "swarm_anchor"
	FeatureSlotVisualInspect = "visual_inspect"
	FeatureSlotFlowSelector  = "flow_selector"
	FeatureSlotHandoff       = "handoff"
	FeatureSlotAdjudicator   = "adjudicator"
	FeatureSlotReflect       = "reflect"
	FeatureSlotSideSession   = "side_session"
	FeatureSlotAutoTitle     = "auto_title"
)

// AllFeatureSlots lists all canonical feature slots in deterministic display order.
var AllFeatureSlots = []string{
	FeatureSlotChat,
	FeatureSlotFlowAgent,
	FeatureSlotArchitect,
	FeatureSlotReview,
	FeatureSlotSwarmLens,
	FeatureSlotSwarmAnchor,
	FeatureSlotVisualInspect,
	FeatureSlotFlowSelector,
	FeatureSlotHandoff,
	FeatureSlotAdjudicator,
	FeatureSlotReflect,
	FeatureSlotSideSession,
	FeatureSlotAutoTitle,
}

// BaselineRoleForFeatureSlot maps a feature slot to its baseline routing RoleID.
func BaselineRoleForFeatureSlot(slot string) (RoleID, bool) {
	switch slot {
	case FeatureSlotChat, FeatureSlotFlowAgent, FeatureSlotSideSession:
		return RoleImplementer, true
	case FeatureSlotArchitect, FeatureSlotSwarmAnchor, FeatureSlotHandoff:
		return RoleArchitect, true
	case FeatureSlotReview, FeatureSlotVisualInspect, FeatureSlotFlowSelector, FeatureSlotAdjudicator, FeatureSlotReflect:
		return RoleReviewer, true
	case FeatureSlotSwarmLens, FeatureSlotAutoTitle:
		return RoleFast, true
	default:
		return "", false
	}
}

// FeatureSlotAllowsReadOnly reports whether a feature slot permits read_only behavior profiles.
func FeatureSlotAllowsReadOnly(slot string) bool {
	switch slot {
	case FeatureSlotReview,
		FeatureSlotSwarmLens,
		FeatureSlotSwarmAnchor,
		FeatureSlotVisualInspect,
		FeatureSlotFlowSelector,
		FeatureSlotHandoff,
		FeatureSlotAdjudicator,
		FeatureSlotReflect,
		FeatureSlotSideSession,
		FeatureSlotAutoTitle:
		return true
	default:
		return false
	}
}

// FeatureSlotRequiresVision reports whether a feature slot requires a vision-capable model.
func FeatureSlotRequiresVision(slot string) bool {
	return slot == FeatureSlotVisualInspect
}

func resolveSwarmTemplateBaseline(bundle *Bundle, tmpl SwarmMemberTemplate, fallbackRole RoleID) (RoleBinding, bool) {
	fallbackRB, hasFallback := bundle.Routing.Roles[fallbackRole]
	base := fallbackRB
	hasBase := hasFallback
	if tmpl.Role != "" {
		if rb, rok := bundle.Routing.Roles[tmpl.Role]; rok {
			base = rb
			hasBase = true
		}
	}

	eng := strings.TrimSpace(tmpl.Engine)
	model := strings.TrimSpace(tmpl.Model)
	prof := strings.TrimSpace(tmpl.BehaviorProfile)
	eff := strings.TrimSpace(tmpl.Effort)

	if model == "" {
		if !hasBase {
			return RoleBinding{}, false
		}
		model = base.Model
		if eng == "" {
			eng = base.Engine
		}
		if prof == "" {
			prof = base.BehaviorProfile
		}
		if eff == "" {
			eff = base.DefaultEffort
		}
		cat, hasCat := bundle.FindReviewModelCatalogEntry(model, eng)
		if prof == "" && hasCat {
			prof = strings.TrimSpace(cat.BehaviorProfile)
		}
		if eff == "" && hasCat {
			eff = strings.TrimSpace(cat.DefaultEffort)
		}
		vision := base.Vision
		if hasCat && cat.Vision != nil {
			vision = *cat.Vision
		}
		if eng != "" && model != "" && prof != "" {
			return RoleBinding{
				Engine:          eng,
				Model:           model,
				DefaultEffort:   eff,
				BehaviorProfile: prof,
				Vision:          vision,
			}, true
		}
		return RoleBinding{}, false
	}

	cat, hasCat := bundle.FindReviewModelCatalogEntry(model, eng)
	if eng == "" {
		if hasCat && strings.TrimSpace(cat.Engine) != "" {
			eng = strings.TrimSpace(cat.Engine)
		} else if hasBase {
			eng = base.Engine
		}
	}
	if prof == "" {
		if hasCat && strings.TrimSpace(cat.BehaviorProfile) != "" {
			prof = strings.TrimSpace(cat.BehaviorProfile)
		} else if hasBase {
			prof = base.BehaviorProfile
		}
	}
	if eff == "" {
		if hasCat {
			eff = strings.TrimSpace(cat.DefaultEffort)
		} else if hasBase {
			eff = base.DefaultEffort
		}
	}
	vision := false
	if hasCat && cat.Vision != nil {
		vision = *cat.Vision
	} else if hasBase && eng == base.Engine && model == base.Model {
		vision = base.Vision
	}
	if eng != "" && model != "" && prof != "" {
		return RoleBinding{
			Engine:          eng,
			Model:           model,
			DefaultEffort:   eff,
			BehaviorProfile: prof,
			Vision:          vision,
		}, true
	}
	return RoleBinding{}, false
}

func resolveAdjudicatorBaseline(bundle *Bundle) (RoleBinding, bool) {
	revRB, hasRev := bundle.Routing.Roles[RoleReviewer]
	adjEng := strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorEngine)
	adjMod := strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorModel)
	adjEff := strings.ToLower(strings.TrimSpace(bundle.Daemon.Learning.AdjudicatorEffort))
	if adjEng == "" && adjMod == "" {
		if !hasRev {
			return RoleBinding{}, false
		}
		if adjEff != "" && IsValidEffortLevel(adjEff) {
			revRB.DefaultEffort = adjEff
		}
		return revRB, true
	}
	eng := adjEng
	mod := adjMod
	prof := ""
	eff := adjEff
	vision := false
	if mod != "" {
		if cat, hasCat := bundle.FindReviewModelCatalogEntry(mod, eng); hasCat {
			if eng == "" {
				eng = strings.TrimSpace(cat.Engine)
			}
			prof = strings.TrimSpace(cat.BehaviorProfile)
			if eff == "" {
				eff = strings.TrimSpace(cat.DefaultEffort)
			}
			if cat.Vision != nil {
				vision = *cat.Vision
			}
		}
	}
	if eng == "" && hasRev {
		eng = revRB.Engine
	}
	if mod == "" && hasRev {
		mod = revRB.Model
	}
	if prof == "" && hasRev {
		prof = revRB.BehaviorProfile
	}
	if eff == "" && hasRev && eng == revRB.Engine && mod == revRB.Model {
		eff = revRB.DefaultEffort
	}
	if !vision && hasRev && eng == revRB.Engine && mod == revRB.Model {
		vision = revRB.Vision
	}
	if eng != "" && mod != "" && prof != "" {
		return RoleBinding{
			Engine:          eng,
			Model:           mod,
			DefaultEffort:   eff,
			BehaviorProfile: prof,
			Vision:          vision,
		}, true
	}
	return revRB, hasRev
}

// ResolveFeatureSlotBaseline resolves the baseline RoleBinding for slot from bundle.
func ResolveFeatureSlotBaseline(bundle *Bundle, slot string) (RoleBinding, bool) {
	if bundle == nil {
		return RoleBinding{}, false
	}
	switch slot {
	case FeatureSlotSwarmLens:
		for _, presetName := range []string{"review", "explore"} {
			preset, ok := bundle.Daemon.Swarm.Presets[presetName]
			if !ok || len(preset.Lenses) == 0 {
				continue
			}
			if rb, ok := resolveSwarmTemplateBaseline(bundle, preset.Lenses[0], RoleFast); ok {
				return rb, true
			}
		}
		fastRB, hasFast := bundle.Routing.Roles[RoleFast]
		return fastRB, hasFast
	case FeatureSlotSwarmAnchor:
		if preset, ok := bundle.Daemon.Swarm.Presets["explore"]; ok && preset.Anchor != nil {
			if rb, rok := resolveSwarmTemplateBaseline(bundle, *preset.Anchor, RoleArchitect); rok {
				return rb, true
			}
		}
		archRB, hasArch := bundle.Routing.Roles[RoleArchitect]
		return archRB, hasArch
	case FeatureSlotAdjudicator:
		return resolveAdjudicatorBaseline(bundle)
	case FeatureSlotVisualInspect:
		revRB, hasRev := bundle.Routing.Roles[RoleReviewer]
		if hasRev {
			if revRB.Vision {
				return revRB, true
			}
			if cat, hasCat := bundle.FindReviewModelCatalogEntry(revRB.Model, revRB.Engine); hasCat && cat.Vision != nil && *cat.Vision {
				revRB.Vision = true
				return revRB, true
			}
		}
		for _, cat := range bundle.ResolvedReviewModelCatalog() {
			if cat.Vision != nil && *cat.Vision && strings.TrimSpace(cat.Engine) != "" && strings.TrimSpace(cat.Model) != "" && strings.TrimSpace(cat.BehaviorProfile) != "" {
				return RoleBinding{
					Engine:          strings.TrimSpace(cat.Engine),
					Model:           strings.TrimSpace(cat.Model),
					DefaultEffort:   strings.TrimSpace(cat.DefaultEffort),
					BehaviorProfile: strings.TrimSpace(cat.BehaviorProfile),
					Vision:          true,
				}, true
			}
		}
		return revRB, hasRev
	default:
		baselineRole, validSlot := BaselineRoleForFeatureSlot(slot)
		if !validSlot {
			return RoleBinding{}, false
		}
		rb, found := bundle.Routing.Roles[baselineRole]
		return rb, found
	}
}

// MaxFeatureModelFallbacks is the maximum number of ordered fallback models allowed per feature slot.
const MaxFeatureModelFallbacks = 2

// FallbackTarget defines one ordered fallback model/engine/profile/effort candidate
// for a feature slot when the primary model fails or is quota-blocked.
type FallbackTarget struct {
	Engine          string `json:"engine,omitempty"`
	Model           string `json:"model,omitempty"`
	BehaviorProfile string `json:"behavior_profile,omitempty"`
	Effort          string `json:"effort,omitempty"`
}

// FeatureModelOverride defines an optional per-feature model/engine/profile/effort override,
// along with up to MaxFeatureModelFallbacks (2) ordered fallback targets and an optional
// explicit no-fallback flag.
type FeatureModelOverride struct {
	Engine          string           `json:"engine,omitempty"`
	Model           string           `json:"model,omitempty"`
	BehaviorProfile string           `json:"behavior_profile,omitempty"`
	Effort          string           `json:"effort,omitempty"`
	NoFallback      bool             `json:"no_fallback,omitempty"`
	Fallbacks       []FallbackTarget `json:"fallbacks,omitempty"`
}

// Bounds for optional live concurrency overrides in UserSettings (0 means inherit from config.toml).
const (
	MaxUserWarmWorkers      = 16
	MaxUserLightConcurrency = 16
	MaxUserHeavyConcurrency = 4
)

// Defaults and upper bounds (in hours) for optional retention/auto-archive/auto-dismiss
// overrides in UserSettings (0 means use the default constant).
const (
	DefaultFlowSessionRetentionHours = 72
	MaxUserFlowSessionRetentionHours = 2160

	DefaultFlowNodeRetentionHours = 168
	MaxUserFlowNodeRetentionHours = 2160

	DefaultFlowNodeAutoDismissHours = 24
	MaxUserFlowNodeAutoDismissHours = 720

	DefaultSessionAutoArchiveHours = 0
	MaxUserSessionAutoArchiveHours = 8760

	DefaultArchivedSessionRetentionHours = 0
	MaxUserArchivedSessionRetentionHours = 8760

	DefaultSwarmRetentionHours = 168
	MaxUserSwarmRetentionHours = 2160

	DefaultSwarmMaxRetainedRuns = 10
	MaxUserSwarmMaxRetainedRuns = 500

	DefaultBlobGCGraceHours = 336
	MaxUserBlobGCGraceHours = 2160

	DefaultCheckpointRetentionHours = 168
	MaxUserCheckpointRetentionHours = 2160

	DefaultCacheRetentionHours = 168
	MaxUserCacheRetentionHours = 2160
)

// Defaults and upper bounds for automatic session titling interval in UserSettings
// (0 disables auto-titling; 1..MaxUserAutoTitleInterval updates on the 1st send and every N sends thereafter).
const (
	DefaultAutoTitleInterval = 2
	MaxUserAutoTitleInterval = 50
)

// Defaults and bounds for configurable planning and implementation Swarm review rounds.
// 0 disables review rounds, 1..MaxSwarmReviewRounds caps finite rounds, and
// SwarmReviewRoundsUnlimited (-1) repeats until zero actionable findings. A nil/NULL scope
// value inherits from its parent (session > project > global).
const (
	SwarmReviewRoundsUnlimited   = -1
	DefaultPlanSwarmReviewRounds = 1
	DefaultImplSwarmReviewRounds = 2
	MaxSwarmReviewRounds         = 50
)

// SwarmReviewPolicy holds resolved Swarm review round limits for planning and implementation.
type SwarmReviewPolicy struct {
	PlanRounds int `json:"plan_rounds"`
	ImplRounds int `json:"impl_rounds"`
}

// IsValidSwarmReviewRounds reports whether v is a supported Swarm review round value.
func IsValidSwarmReviewRounds(v int) bool {
	return v == SwarmReviewRoundsUnlimited || (v >= 0 && v <= MaxSwarmReviewRounds)
}

// FormatSwarmReviewRounds renders v as a human-facing round label.
func FormatSwarmReviewRounds(v int) string {
	if v == SwarmReviewRoundsUnlimited {
		return "unlimited"
	}
	return strconv.Itoa(v)
}

// ResolveSwarmReviewPolicy resolves effective Swarm review rounds with
// session > project > global precedence, skipping nil or invalid overrides.
func ResolveSwarmReviewPolicy(global UserSettings, projectPlan, projectImpl, sessionPlan, sessionImpl *int) SwarmReviewPolicy {
	plan := DefaultPlanSwarmReviewRounds
	if IsValidSwarmReviewRounds(global.PlanSwarmReviewRounds) {
		plan = global.PlanSwarmReviewRounds
	}
	impl := DefaultImplSwarmReviewRounds
	if IsValidSwarmReviewRounds(global.ImplSwarmReviewRounds) {
		impl = global.ImplSwarmReviewRounds
	}
	if !global.ReviewSwarmEnabled {
		impl = 0
	}
	if projectPlan != nil && IsValidSwarmReviewRounds(*projectPlan) {
		plan = *projectPlan
	}
	if projectImpl != nil && IsValidSwarmReviewRounds(*projectImpl) {
		impl = *projectImpl
	}
	if sessionPlan != nil && IsValidSwarmReviewRounds(*sessionPlan) {
		plan = *sessionPlan
	}
	if sessionImpl != nil && IsValidSwarmReviewRounds(*sessionImpl) {
		impl = *sessionImpl
	}
	return SwarmReviewPolicy{PlanRounds: plan, ImplRounds: impl}
}

// UserSettings stores persisted user interface and agent preference settings.
type UserSettings struct {
	Theme                         string                          `json:"theme"`
	UILanguage                    string                          `json:"ui_language"`
	AgentLanguage                 string                          `json:"agent_language"`
	DefaultMode                   string                          `json:"default_mode"`
	DefaultUnattended             bool                            `json:"default_unattended"`
	SendKey                       string                          `json:"send_key"`
	ThinkingDisplay               string                          `json:"thinking_display"`
	FontScale                     string                          `json:"font_scale"`
	CodeWrap                      bool                            `json:"code_wrap"`
	HideFlowSessions              bool                            `json:"hide_flow_sessions"`
	NotifyBrowser                 bool                            `json:"notify_browser"`
	NotifySound                   bool                            `json:"notify_sound"`
	NotifyLevel                   string                          `json:"notify_level"`
	NotifyDetail                  string                          `json:"notify_detail"`
	MaxWarmWorkers                int                             `json:"max_warm_workers"`
	LightConcurrency              int                             `json:"light_concurrency"`
	HeavyConcurrency              int                             `json:"heavy_concurrency"`
	FlowSessionRetentionHours     int                             `json:"flow_session_retention_hours"`
	FlowNodeRetentionHours        int                             `json:"flow_node_retention_hours"`
	FlowNodeAutoDismissHours      int                             `json:"flow_node_auto_dismiss_hours"`
	SessionAutoArchiveHours       int                             `json:"session_auto_archive_hours"`
	ArchivedSessionRetentionHours int                             `json:"archived_session_retention_hours"`
	SwarmRetentionHours           int                             `json:"swarm_retention_hours"`
	SwarmMaxRetainedRuns          int                             `json:"swarm_max_retained_runs"`
	BlobGCGraceHours              int                             `json:"blob_gc_grace_hours"`
	CheckpointRetentionHours      int                             `json:"checkpoint_retention_hours"`
	CacheRetentionHours           int                             `json:"cache_retention_hours"`
	AutoAdjudicate                bool                            `json:"auto_adjudicate"`
	FullAutoConsolidate           bool                            `json:"full_auto_consolidate"`
	AutoMacroSynthesis            bool                            `json:"auto_macro_synthesis"`
	PruneIdleEpochs               int                             `json:"prune_idle_epochs"`
	ReviewSwarmEnabled            bool                            `json:"review_swarm_enabled"`
	PlanSwarmReviewRounds         int                             `json:"plan_swarm_review_rounds"`
	ImplSwarmReviewRounds         int                             `json:"impl_swarm_review_rounds"`
	AutoTitleInterval             int                             `json:"auto_title_interval"`
	FeatureModels                 map[string]FeatureModelOverride `json:"feature_models"`
	PluginEnabled                 map[string]bool                 `json:"plugin_enabled"`
}

// DefaultUserSettings returns the canonical default UserSettings.
func DefaultUserSettings() UserSettings {
	return UserSettings{
		Theme:                         "everforest-dark",
		UILanguage:                    "auto",
		AgentLanguage:                 "default",
		DefaultMode:                   "act",
		DefaultUnattended:             false,
		SendKey:                       "enter",
		ThinkingDisplay:               "collapse_on_reply",
		FontScale:                     "default",
		CodeWrap:                      false,
		HideFlowSessions:              true,
		NotifyBrowser:                 false,
		NotifySound:                   false,
		NotifyLevel:                   "all",
		NotifyDetail:                  "full",
		MaxWarmWorkers:                0,
		LightConcurrency:              0,
		HeavyConcurrency:              0,
		FlowSessionRetentionHours:     0,
		FlowNodeRetentionHours:        0,
		FlowNodeAutoDismissHours:      0,
		SessionAutoArchiveHours:       0,
		ArchivedSessionRetentionHours: 0,
		SwarmRetentionHours:           0,
		SwarmMaxRetainedRuns:          0,
		BlobGCGraceHours:              0,
		CheckpointRetentionHours:      0,
		CacheRetentionHours:           0,
		AutoAdjudicate:                true,
		FullAutoConsolidate:           false,
		AutoMacroSynthesis:            true,
		PruneIdleEpochs:               0,
		ReviewSwarmEnabled:            true,
		PlanSwarmReviewRounds:         DefaultPlanSwarmReviewRounds,
		ImplSwarmReviewRounds:         DefaultImplSwarmReviewRounds,
		AutoTitleInterval:             DefaultAutoTitleInterval,
		FeatureModels:                 map[string]FeatureModelOverride{},
		PluginEnabled:                 map[string]bool{},
	}
}

// IsValidTheme reports whether s is a supported UI theme identifier.
func IsValidTheme(s string) bool {
	switch s {
	case "everforest-dark", "everforest-light", "catppuccin-mocha", "tokyo-night", "gruvbox-dark", "system":
		return true
	default:
		return false
	}
}

// IsValidUILanguage reports whether s is a supported UI language setting.
func IsValidUILanguage(s string) bool {
	switch s {
	case "auto", "en", "ja":
		return true
	default:
		return false
	}
}

// IsValidAgentLanguage reports whether s is a supported agent response language setting.
func IsValidAgentLanguage(s string) bool {
	switch s {
	case "default", "en", "ja":
		return true
	default:
		return false
	}
}

// IsValidDefaultMode reports whether s is a supported default session mode.
func IsValidDefaultMode(s string) bool {
	switch s {
	case "act", "ask_plan":
		return true
	default:
		return false
	}
}

// IsValidSendKey reports whether s is a supported composer send keybinding.
func IsValidSendKey(s string) bool {
	switch s {
	case "enter", "ctrl_enter":
		return true
	default:
		return false
	}
}

// IsValidThinkingDisplay reports whether s is a supported reasoning/thinking display mode.
func IsValidThinkingDisplay(s string) bool {
	switch s {
	case "collapse_on_reply", "always_expanded", "always_collapsed":
		return true
	default:
		return false
	}
}

// IsValidFontScale reports whether s is a supported font scale preset.
func IsValidFontScale(s string) bool {
	switch s {
	case "compact", "default", "comfortable":
		return true
	default:
		return false
	}
}

// IsValidNotifyLevel reports whether s is a supported notification event filter level.
func IsValidNotifyLevel(s string) bool {
	switch s {
	case "all", "attention", "critical":
		return true
	default:
		return false
	}
}

// IsValidNotifyDetail reports whether s is a supported notification content detail level.
func IsValidNotifyDetail(s string) bool {
	switch s {
	case "full", "summary", "minimal":
		return true
	default:
		return false
	}
}

// IsValidFeatureSlot reports whether s is a recognized feature model override slot.
func IsValidFeatureSlot(s string) bool {
	_, ok := BaselineRoleForFeatureSlot(s)
	return ok
}

// IsValidMaxWarmWorkers reports whether n is a valid live warm-worker concurrency override
// (0 means inherit from config.toml).
func IsValidMaxWarmWorkers(n int) bool {
	return 0 <= n && n <= MaxUserWarmWorkers
}

// IsValidLightConcurrency reports whether n is a valid live light-task concurrency override
// (0 means inherit from config.toml).
func IsValidLightConcurrency(n int) bool {
	return 0 <= n && n <= MaxUserLightConcurrency
}

// IsValidHeavyConcurrency reports whether n is a valid live heavy-task concurrency override
// (0 means inherit from config.toml).
func IsValidHeavyConcurrency(n int) bool {
	return 0 <= n && n <= MaxUserHeavyConcurrency
}

// IsValidFlowSessionRetentionHours reports whether n is a valid flow session retention override
// in hours (0 means use DefaultFlowSessionRetentionHours).
func IsValidFlowSessionRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserFlowSessionRetentionHours
}

// IsValidFlowNodeRetentionHours reports whether n is a valid flow node retention override
// in hours (0 means use DefaultFlowNodeRetentionHours).
func IsValidFlowNodeRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserFlowNodeRetentionHours
}

// IsValidFlowNodeAutoDismissHours reports whether n is a valid flow node auto-dismiss override
// in hours (0 means use DefaultFlowNodeAutoDismissHours).
func IsValidFlowNodeAutoDismissHours(n int) bool {
	return 0 <= n && n <= MaxUserFlowNodeAutoDismissHours
}

// IsValidSessionAutoArchiveHours reports whether n is a valid normal session auto-archive override
// in hours (0 means disabled).
func IsValidSessionAutoArchiveHours(n int) bool {
	return 0 <= n && n <= MaxUserSessionAutoArchiveHours
}

// IsValidArchivedSessionRetentionHours reports whether n is a valid archived session auto-delete override
// in hours (0 means disabled).
func IsValidArchivedSessionRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserArchivedSessionRetentionHours
}

// IsValidSwarmRetentionHours reports whether n is a valid swarm retention override in hours
// (0 means inherit config.toml [swarm].retention_hours).
func IsValidSwarmRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserSwarmRetentionHours
}

// IsValidSwarmMaxRetainedRuns reports whether n is a valid swarm max retained runs override
// (0 means inherit config.toml [swarm].max_retained_runs).
func IsValidSwarmMaxRetainedRuns(n int) bool {
	return 0 <= n && n <= MaxUserSwarmMaxRetainedRuns
}

// IsValidBlobGCGraceHours reports whether n is a valid CAS blob GC grace window override in hours
// (0 means use DefaultBlobGCGraceHours).
func IsValidBlobGCGraceHours(n int) bool {
	return 0 <= n && n <= MaxUserBlobGCGraceHours
}

// IsValidCheckpointRetentionHours reports whether n is a valid checkpoint ref retention override in hours
// (0 means inherit config.toml [ship].checkpoint_retention_days).
func IsValidCheckpointRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserCheckpointRetentionHours
}

// IsValidCacheRetentionHours reports whether n is a valid cache/orphan cleanup retention override in hours
// (0 means use DefaultCacheRetentionHours).
func IsValidCacheRetentionHours(n int) bool {
	return 0 <= n && n <= MaxUserCacheRetentionHours
}

// IsValidPruneIdleEpochs reports whether n is a valid prune idle epochs override
// (0 means inherit DaemonConfig.Learning.PruneIdleEpochs; otherwise 10..1000).
func IsValidPruneIdleEpochs(n int) bool {
	return n == 0 || (10 <= n && n <= 1000)
}

// IsValidAutoTitleInterval reports whether n is a valid automatic session titling interval
// (0 disables auto-titling; 1..MaxUserAutoTitleInterval updates on the 1st send and every N sends thereafter).
func IsValidAutoTitleInterval(n int) bool {
	return 0 <= n && n <= MaxUserAutoTitleInterval
}

// ShouldAutoTitleOnSendCount reports whether automatic session titling should trigger on
// the 1-based chat sendCount for the given interval (0 disables auto-titling; interval=N
// triggers on send counts 1, 1+N, 1+2N, ...).
func ShouldAutoTitleOnSendCount(interval, sendCount int) bool {
	return interval > 0 && sendCount >= 1 && (sendCount-1)%interval == 0
}

// EffectiveFlowSessionRetentionSec returns the effective flow session retention TTL in seconds.
func EffectiveFlowSessionRetentionSec(s UserSettings) int64 {
	if s.FlowSessionRetentionHours > 0 {
		return int64(s.FlowSessionRetentionHours) * 3600
	}
	return int64(DefaultFlowSessionRetentionHours) * 3600
}

// EffectiveFlowNodeRetentionSec returns the effective flow node retention TTL in seconds.
func EffectiveFlowNodeRetentionSec(s UserSettings) int64 {
	if s.FlowNodeRetentionHours > 0 {
		return int64(s.FlowNodeRetentionHours) * 3600
	}
	return int64(DefaultFlowNodeRetentionHours) * 3600
}

// EffectiveFlowNodeAutoDismissSec returns the effective flow node auto-dismiss TTL in seconds.
func EffectiveFlowNodeAutoDismissSec(s UserSettings) int64 {
	if s.FlowNodeAutoDismissHours > 0 {
		return int64(s.FlowNodeAutoDismissHours) * 3600
	}
	return int64(DefaultFlowNodeAutoDismissHours) * 3600
}

// EffectiveSessionAutoArchiveSec returns the effective normal session auto-archive TTL in seconds
// (0 means disabled).
func EffectiveSessionAutoArchiveSec(s UserSettings) int64 {
	if s.SessionAutoArchiveHours > 0 {
		return int64(s.SessionAutoArchiveHours) * 3600
	}
	return 0
}

// EffectiveArchivedSessionRetentionSec returns the effective archived session auto-delete TTL in seconds
// (0 means disabled).
func EffectiveArchivedSessionRetentionSec(s UserSettings) int64 {
	if s.ArchivedSessionRetentionHours > 0 {
		return int64(s.ArchivedSessionRetentionHours) * 3600
	}
	return 0
}

// DefaultSwarmRetentionHoursFor returns the baseline swarm retention in hours from cfg (or DefaultSwarmRetentionHours).
func DefaultSwarmRetentionHoursFor(cfg SwarmConfig) int {
	if cfg.RetentionHours > 0 {
		return cfg.RetentionHours
	}
	return DefaultSwarmRetentionHours
}

// EffectiveSwarmRetentionSec returns the effective terminal swarm run retention TTL in seconds.
func EffectiveSwarmRetentionSec(s UserSettings, cfg SwarmConfig) int64 {
	if s.SwarmRetentionHours > 0 {
		return int64(s.SwarmRetentionHours) * 3600
	}
	return int64(DefaultSwarmRetentionHoursFor(cfg)) * 3600
}

// DefaultSwarmMaxRetainedRunsFor returns the baseline max retained swarm runs from cfg (or DefaultSwarmMaxRetainedRuns).
func DefaultSwarmMaxRetainedRunsFor(cfg SwarmConfig) int {
	if cfg.MaxRetainedRuns > 0 {
		return cfg.MaxRetainedRuns
	}
	return DefaultSwarmMaxRetainedRuns
}

// EffectiveSwarmMaxRetainedRuns returns the effective maximum number of terminal swarm runs to retain.
func EffectiveSwarmMaxRetainedRuns(s UserSettings, cfg SwarmConfig) int {
	if s.SwarmMaxRetainedRuns > 0 {
		return s.SwarmMaxRetainedRuns
	}
	return DefaultSwarmMaxRetainedRunsFor(cfg)
}

// EffectiveBlobGCGraceSec returns the effective unreferenced CAS blob GC grace period in seconds.
func EffectiveBlobGCGraceSec(s UserSettings) int64 {
	if s.BlobGCGraceHours > 0 {
		return int64(s.BlobGCGraceHours) * 3600
	}
	return int64(DefaultBlobGCGraceHours) * 3600
}

// DefaultCheckpointRetentionHoursFor returns the baseline checkpoint ref retention in hours from cfg
// (or DefaultCheckpointRetentionHours).
func DefaultCheckpointRetentionHoursFor(cfg ShipConfig) int {
	if cfg.CheckpointRetentionDays > 0 {
		return cfg.CheckpointRetentionDays * 24
	}
	return DefaultCheckpointRetentionHours
}

// EffectiveCheckpointRetentionSec returns the effective git checkpoint ref retention TTL in seconds.
func EffectiveCheckpointRetentionSec(s UserSettings, cfg ShipConfig) int64 {
	if s.CheckpointRetentionHours > 0 {
		return int64(s.CheckpointRetentionHours) * 3600
	}
	return int64(DefaultCheckpointRetentionHoursFor(cfg)) * 3600
}

// EffectiveCacheRetentionSec returns the effective cache and orphan temp cleanup TTL in seconds.
func EffectiveCacheRetentionSec(s UserSettings) int64 {
	if s.CacheRetentionHours > 0 {
		return int64(s.CacheRetentionHours) * 3600
	}
	return int64(DefaultCacheRetentionHours) * 3600
}

// Equal reports whether a and b represent the exact same feature model override and fallback chain.
func (a FeatureModelOverride) Equal(b FeatureModelOverride) bool {
	return a.Engine == b.Engine &&
		a.Model == b.Model &&
		a.BehaviorProfile == b.BehaviorProfile &&
		a.Effort == b.Effort &&
		a.NoFallback == b.NoFallback &&
		slices.Equal(a.Fallbacks, b.Fallbacks)
}

// CloneFeatureModelOverride returns a deep copy of ov with a freshly allocated Fallbacks slice.
func CloneFeatureModelOverride(ov FeatureModelOverride) FeatureModelOverride {
	cp := ov
	if len(ov.Fallbacks) > 0 {
		cp.Fallbacks = make([]FallbackTarget, len(ov.Fallbacks))
		copy(cp.Fallbacks, ov.Fallbacks)
	} else {
		cp.Fallbacks = nil
	}
	return cp
}

// CloneUserSettings returns a deep copy of s with guaranteed non-nil FeatureModels and PluginEnabled maps.
func CloneUserSettings(s UserSettings) UserSettings {
	out := s
	out.FeatureModels = make(map[string]FeatureModelOverride, len(s.FeatureModels))
	for k, v := range s.FeatureModels {
		out.FeatureModels[k] = CloneFeatureModelOverride(v)
	}
	out.PluginEnabled = make(map[string]bool, len(s.PluginEnabled))
	for k, v := range s.PluginEnabled {
		out.PluginEnabled[k] = v
	}
	return out
}

// NormalizeUserSettings fills invalid or empty enum values from defaults, resets
// out-of-range concurrency and retention overrides to 0, prunes unknown slots or empty-model
// entries from FeatureModels, and prunes invalid plugin IDs from PluginEnabled.
// It always returns a valid UserSettings with non-nil FeatureModels and PluginEnabled maps.
func NormalizeUserSettings(s UserSettings) UserSettings {
	def := DefaultUserSettings()
	out := s
	if !IsValidTheme(out.Theme) {
		out.Theme = def.Theme
	}
	if !IsValidUILanguage(out.UILanguage) {
		out.UILanguage = def.UILanguage
	}
	if !IsValidAgentLanguage(out.AgentLanguage) {
		out.AgentLanguage = def.AgentLanguage
	}
	if !IsValidDefaultMode(out.DefaultMode) {
		out.DefaultMode = def.DefaultMode
	}
	if !IsValidSendKey(out.SendKey) {
		out.SendKey = def.SendKey
	}
	if !IsValidThinkingDisplay(out.ThinkingDisplay) {
		out.ThinkingDisplay = def.ThinkingDisplay
	}
	if !IsValidFontScale(out.FontScale) {
		out.FontScale = def.FontScale
	}
	if !IsValidNotifyLevel(out.NotifyLevel) {
		out.NotifyLevel = def.NotifyLevel
	}
	if !IsValidNotifyDetail(out.NotifyDetail) {
		out.NotifyDetail = def.NotifyDetail
	}
	if !IsValidMaxWarmWorkers(out.MaxWarmWorkers) {
		out.MaxWarmWorkers = 0
	}
	if !IsValidLightConcurrency(out.LightConcurrency) {
		out.LightConcurrency = 0
	}
	if !IsValidHeavyConcurrency(out.HeavyConcurrency) {
		out.HeavyConcurrency = 0
	}
	if !IsValidFlowSessionRetentionHours(out.FlowSessionRetentionHours) {
		out.FlowSessionRetentionHours = 0
	}
	if !IsValidFlowNodeRetentionHours(out.FlowNodeRetentionHours) {
		out.FlowNodeRetentionHours = 0
	}
	if !IsValidFlowNodeAutoDismissHours(out.FlowNodeAutoDismissHours) {
		out.FlowNodeAutoDismissHours = 0
	}
	if !IsValidSessionAutoArchiveHours(out.SessionAutoArchiveHours) {
		out.SessionAutoArchiveHours = 0
	}
	if !IsValidArchivedSessionRetentionHours(out.ArchivedSessionRetentionHours) {
		out.ArchivedSessionRetentionHours = 0
	}
	if !IsValidSwarmRetentionHours(out.SwarmRetentionHours) {
		out.SwarmRetentionHours = 0
	}
	if !IsValidSwarmMaxRetainedRuns(out.SwarmMaxRetainedRuns) {
		out.SwarmMaxRetainedRuns = 0
	}
	if !IsValidBlobGCGraceHours(out.BlobGCGraceHours) {
		out.BlobGCGraceHours = 0
	}
	if !IsValidCheckpointRetentionHours(out.CheckpointRetentionHours) {
		out.CheckpointRetentionHours = 0
	}
	if !IsValidCacheRetentionHours(out.CacheRetentionHours) {
		out.CacheRetentionHours = 0
	}
	if !IsValidPruneIdleEpochs(out.PruneIdleEpochs) {
		out.PruneIdleEpochs = 0
	}
	if !IsValidAutoTitleInterval(out.AutoTitleInterval) {
		out.AutoTitleInterval = def.AutoTitleInterval
	}
	if !IsValidSwarmReviewRounds(out.PlanSwarmReviewRounds) {
		out.PlanSwarmReviewRounds = def.PlanSwarmReviewRounds
	}
	if !IsValidSwarmReviewRounds(out.ImplSwarmReviewRounds) {
		out.ImplSwarmReviewRounds = def.ImplSwarmReviewRounds
	}
	out.FeatureModels = make(map[string]FeatureModelOverride, len(s.FeatureModels))
	for slot, ov := range s.FeatureModels {
		if !IsValidFeatureSlot(slot) {
			continue
		}
		model := strings.TrimSpace(ov.Model)
		effort := strings.TrimSpace(ov.Effort)
		var fallbacks []FallbackTarget
		if !ov.NoFallback && len(ov.Fallbacks) > 0 {
			for _, fb := range ov.Fallbacks {
				fbModel := strings.TrimSpace(fb.Model)
				if fbModel == "" {
					continue
				}
				fallbacks = append(fallbacks, FallbackTarget{
					Engine:          strings.TrimSpace(fb.Engine),
					Model:           fbModel,
					BehaviorProfile: strings.TrimSpace(fb.BehaviorProfile),
					Effort:          strings.TrimSpace(fb.Effort),
				})
				if len(fallbacks) >= MaxFeatureModelFallbacks {
					break
				}
			}
		}
		if model == "" && !ov.NoFallback && len(fallbacks) == 0 && effort == "" {
			continue
		}
		engine := ""
		profile := ""
		if model != "" {
			engine = strings.TrimSpace(ov.Engine)
			profile = strings.TrimSpace(ov.BehaviorProfile)
		}
		out.FeatureModels[slot] = FeatureModelOverride{
			Engine:          engine,
			Model:           model,
			BehaviorProfile: profile,
			Effort:          effort,
			NoFallback:      ov.NoFallback,
			Fallbacks:       fallbacks,
		}
	}
	out.PluginEnabled = make(map[string]bool, len(s.PluginEnabled))
	for id, enabled := range s.PluginEnabled {
		if !pluginIDRE.MatchString(id) {
			continue
		}
		out.PluginEnabled[id] = enabled
	}
	return out
}

// ResolvedFallbackBinding captures one resolved fallback target and its optional stale reason.
type ResolvedFallbackBinding struct {
	Binding     RoleBinding
	StaleReason string
	Valid       bool
}

// ResolvedFeatureSlot is the full resolved configuration for a feature slot including primary
// binding, explicit NoFallback policy, and up to MaxFeatureModelFallbacks resolved fallbacks.
type ResolvedFeatureSlot struct {
	Slot              string
	BaselineRole      RoleID
	Baseline          RoleBinding
	Effective         RoleBinding
	Overridden        bool
	PrimaryOverridden bool
	StaleReason       string
	NoFallback        bool
	Fallbacks         []ResolvedFallbackBinding
}

// ValidFallbacks returns the ordered slice of valid resolved fallback RoleBindings.
func (r ResolvedFeatureSlot) ValidFallbacks() []RoleBinding {
	if r.NoFallback || len(r.Fallbacks) == 0 {
		return nil
	}
	out := make([]RoleBinding, 0, len(r.Fallbacks))
	for _, fb := range r.Fallbacks {
		if fb.Valid {
			out = append(out, fb.Binding)
		}
	}
	return out
}

func isVisionCapableBinding(bundle *Bundle, eng, model string, cat ModelCatalogEntry, hasCat bool) bool {
	if hasCat && cat.Vision != nil {
		return *cat.Vision
	}
	if bundle == nil {
		return false
	}
	for _, rb := range bundle.Routing.Roles {
		if rb.Engine == eng && rb.Model == model && rb.Vision {
			return true
		}
	}
	for _, rb := range bundle.Routing.OptionalProfiles {
		if rb.Engine == eng && rb.Model == model && rb.Vision {
			return true
		}
	}
	return false
}

func resolveFeatureCandidateBinding(bundle *Bundle, slot, rawEngine, rawModel, rawProfile, rawEffort string) (RoleBinding, string, bool) {
	model := strings.TrimSpace(rawModel)
	if model == "" {
		return RoleBinding{}, "model is empty", false
	}
	for _, pat := range bundle.Routing.DisallowModels {
		matched, err := glob.MatchGlobstar(pat, model)
		if err != nil {
			return RoleBinding{}, fmt.Sprintf("invalid disallow pattern %q: %v", pat, err), false
		}
		if matched {
			return RoleBinding{}, "model is disallowed by routing policy", false
		}
	}

	eng := strings.TrimSpace(rawEngine)
	prof := strings.TrimSpace(rawProfile)
	var (
		cat    ModelCatalogEntry
		hasCat bool
	)
	if FeatureSlotAllowsReadOnly(slot) {
		cat, hasCat = bundle.FindReviewModelCatalogEntry(model, eng)
	} else {
		cat, hasCat = bundle.FindModelCatalogEntry(eng, model)
	}
	if eng == "" && hasCat {
		eng = strings.TrimSpace(cat.Engine)
	}
	if prof == "" && hasCat {
		prof = strings.TrimSpace(cat.BehaviorProfile)
	}

	if eng == "" {
		return RoleBinding{}, fmt.Sprintf("engine could not be resolved for model %q", model), false
	}
	if _, exists := bundle.Engines.Engines[eng]; !exists {
		return RoleBinding{}, fmt.Sprintf("engine %q is not configured", eng), false
	}
	if prof == "" {
		return RoleBinding{}, fmt.Sprintf("behavior profile could not be resolved for model %q", model), false
	}
	profSpec, exists := bundle.Profiles[prof]
	if !exists {
		return RoleBinding{}, fmt.Sprintf("behavior profile %q is not configured", prof), false
	}
	if profSpec.EditStrategy.Mode == "read_only" && !FeatureSlotAllowsReadOnly(slot) {
		return RoleBinding{}, fmt.Sprintf("behavior profile %q is read_only", prof), false
	}

	vision := isVisionCapableBinding(bundle, eng, model, cat, hasCat)
	if FeatureSlotRequiresVision(slot) && !vision {
		return RoleBinding{}, fmt.Sprintf("model %q does not support vision", model), false
	}

	eff := strings.TrimSpace(rawEffort)
	if eff != "" {
		if !IsValidEffortLevel(eff) {
			return RoleBinding{}, fmt.Sprintf("effort %q is invalid (must be low|medium|high|xhigh|max)", eff), false
		}
		if hasCat && !slices.Contains(cat.Efforts, eff) {
			return RoleBinding{}, fmt.Sprintf("effort %q is not supported by model %q", eff, model), false
		}
	} else if hasCat {
		eff = strings.TrimSpace(cat.DefaultEffort)
	}

	return RoleBinding{
		Engine:          eng,
		Model:           model,
		DefaultEffort:   eff,
		BehaviorProfile: prof,
		Vision:          vision,
	}, "", true
}

// ResolveFeatureSlot resolves the complete effective configuration for a feature slot,
// including primary model/effort override, explicit NoFallback policy, and up to
// MaxFeatureModelFallbacks ordered fallback targets.
func ResolveFeatureSlot(bundle *Bundle, settings UserSettings, slot string) (ResolvedFeatureSlot, bool) {
	if bundle == nil {
		return ResolvedFeatureSlot{}, false
	}
	baselineRole, validSlot := BaselineRoleForFeatureSlot(slot)
	if !validSlot {
		return ResolvedFeatureSlot{}, false
	}
	baseline, found := ResolveFeatureSlotBaseline(bundle, slot)
	if !found {
		return ResolvedFeatureSlot{}, false
	}

	res := ResolvedFeatureSlot{
		Slot:         slot,
		BaselineRole: baselineRole,
		Baseline:     baseline,
		Effective:    baseline,
	}

	ov, has := settings.FeatureModels[slot]
	if !has {
		return res, true
	}

	model := strings.TrimSpace(ov.Model)
	effort := strings.TrimSpace(ov.Effort)
	if model != "" {
		resolved, reason, ok := resolveFeatureCandidateBinding(bundle, slot, ov.Engine, model, ov.BehaviorProfile, effort)
		if ok {
			res.Effective = resolved
			res.PrimaryOverridden = true
		} else {
			res.StaleReason = reason
		}
	} else if effort != "" {
		if !IsValidEffortLevel(effort) {
			res.StaleReason = fmt.Sprintf("effort %q is invalid (must be low|medium|high|xhigh|max)", effort)
		} else {
			var (
				cat    ModelCatalogEntry
				hasCat bool
			)
			if FeatureSlotAllowsReadOnly(slot) {
				cat, hasCat = bundle.FindReviewModelCatalogEntry(baseline.Model, baseline.Engine)
			} else {
				cat, hasCat = bundle.FindModelCatalogEntry(baseline.Engine, baseline.Model)
			}
			if hasCat && !slices.Contains(cat.Efforts, effort) {
				res.StaleReason = fmt.Sprintf("effort %q is not supported by model %q", effort, baseline.Model)
			} else {
				res.Effective.DefaultEffort = effort
				res.PrimaryOverridden = true
			}
		}
	}

	if ov.NoFallback {
		res.NoFallback = true
	} else if len(ov.Fallbacks) > 0 {
		type targetKey struct {
			engine string
			model  string
			effort string
		}
		seen := map[targetKey]bool{
			{engine: res.Effective.Engine, model: res.Effective.Model, effort: res.Effective.DefaultEffort}: true,
		}
		limit := len(ov.Fallbacks)
		if limit > MaxFeatureModelFallbacks {
			limit = MaxFeatureModelFallbacks
		}
		res.Fallbacks = make([]ResolvedFallbackBinding, 0, limit)
		for _, fb := range ov.Fallbacks[:limit] {
			fbModel := strings.TrimSpace(fb.Model)
			if fbModel == "" {
				continue
			}
			resolved, reason, ok := resolveFeatureCandidateBinding(bundle, slot, fb.Engine, fbModel, fb.BehaviorProfile, fb.Effort)
			if !ok {
				res.Fallbacks = append(res.Fallbacks, ResolvedFallbackBinding{
					Binding: RoleBinding{
						Engine:          strings.TrimSpace(fb.Engine),
						Model:           fbModel,
						DefaultEffort:   strings.TrimSpace(fb.Effort),
						BehaviorProfile: strings.TrimSpace(fb.BehaviorProfile),
					},
					StaleReason: reason,
					Valid:       false,
				})
				continue
			}
			k := targetKey{engine: resolved.Engine, model: resolved.Model, effort: resolved.DefaultEffort}
			if seen[k] {
				res.Fallbacks = append(res.Fallbacks, ResolvedFallbackBinding{
					Binding:     resolved,
					StaleReason: "duplicate fallback target",
					Valid:       false,
				})
				continue
			}
			seen[k] = true
			res.Fallbacks = append(res.Fallbacks, ResolvedFallbackBinding{
				Binding: resolved,
				Valid:   true,
			})
		}
	}

	res.Overridden = res.PrimaryOverridden || res.NoFallback || len(res.Fallbacks) > 0
	return res, true
}

// ResolveFeatureBinding resolves the effective RoleBinding for a feature slot given the loaded
// config bundle and persisted user settings. If an override is stale or invalid against the
// current bundle, it falls back to the baseline RoleBinding and reports staleReason.
func ResolveFeatureBinding(bundle *Bundle, settings UserSettings, slot string) (effective RoleBinding, baseline RoleBinding, overridden bool, staleReason string, ok bool) {
	res, found := ResolveFeatureSlot(bundle, settings, slot)
	if !found {
		return RoleBinding{}, RoleBinding{}, false, "", false
	}
	return res.Effective, res.Baseline, res.PrimaryOverridden, res.StaleReason, true
}
