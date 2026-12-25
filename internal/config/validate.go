package config

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/glob"
)

var monogramRE = regexp.MustCompile(`^[A-Z]{2,3}$`)

var allowedPromptVars = map[string]bool{
	"project_monograms": true,
	"worktree_path":     true,
	"target_paths":      true,
	"gate_names":        true,
	"remaining_strikes": true,
}

var hardBannedProbeExact = map[string]bool{
	"sh":            true,
	"bash":          true,
	"zsh":           true,
	"dash":          true,
	"fish":          true,
	"ksh":           true,
	"csh":           true,
	"tcsh":          true,
	"eval":          true,
	"exec":          true,
	"source":        true,
	".":             true,
	"env":           true,
	"timeout":       true,
	"nice":          true,
	"ionice":        true,
	"nohup":         true,
	"stdbuf":        true,
	"setsid":        true,
	"chrt":          true,
	"taskset":       true,
	"xargs":         true,
	"parallel":      true,
	"watch":         true,
	"sudo":          true,
	"su":            true,
	"pkexec":        true,
	"doas":          true,
	"run0":          true,
	"nsenter":       true,
	"unshare":       true,
	"chroot":        true,
	"ssh":           true,
	"scp":           true,
	"sftp":          true,
	"rsync":         true,
	"tar":           true,
	"zip":           true,
	"unzip":         true,
	"gzip":          true,
	"zstd":          true,
	"sqlite3":       true,
	"psql":          true,
	"mysql":         true,
	"nix":           true,
	"nix-shell":     true,
	"nix-build":     true,
	"nixos-rebuild": true,
	"node":          true,
	"deno":          true,
	"bun":           true,
	"perl":          true,
	"ruby":          true,
	"php":           true,
	"lua":           true,
	"awk":           true,
	"gawk":          true,
	"mawk":          true,
	"nawk":          true,
	"sed":           true,
	"patch":         true,
	"rm":            true,
	"rmdir":         true,
	"unlink":        true,
	"mv":            true,
	"cp":            true,
	"install":       true,
	"ln":            true,
	"dd":            true,
	"fdisk":         true,
	"mount":         true,
	"umount":        true,
	"chmod":         true,
	"chown":         true,
	"chgrp":         true,
	"truncate":      true,
	"fallocate":     true,
	"tee":           true,
	"kill":          true,
	"pkill":         true,
	"killall":       true,
	"reboot":        true,
	"shutdown":      true,
	"poweroff":      true,
}

// IsHardBannedProbeBinary reports whether bin matches the unconditionally banned probe binary list.
func IsHardBannedProbeBinary(bin string) bool {
	if hardBannedProbeExact[bin] {
		return true
	}
	return strings.HasPrefix(bin, "python") || strings.HasPrefix(bin, "mkfs")
}

// ValidateDaemonConfig checks all scalar bounds, enums, globs, URLs, probe rules, and project uniqueness.
func ValidateDaemonConfig(cfg *DaemonConfig) error {
	if cfg.MaxWarmWorkers < 1 {
		return fmt.Errorf("%w: max_warm_workers must be >= 1, got %d", ErrInvalidConfig, cfg.MaxWarmWorkers)
	}
	if cfg.IdleTTLSec < 10 {
		return fmt.Errorf("%w: idle_ttl_sec must be >= 10, got %d", ErrInvalidConfig, cfg.IdleTTLSec)
	}
	if cfg.GraceSeconds < 1 || cfg.GraceSeconds > 300 {
		return fmt.Errorf("%w: grace_seconds must be in 1..300, got %d", ErrInvalidConfig, cfg.GraceSeconds)
	}

	for _, g := range cfg.Approvals.DenyGlobs {
		if err := glob.ValidateGlob(g); err != nil {
			return fmt.Errorf("%w: approvals.deny %q: %v", ErrInvalidConfig, g, err)
		}
	}
	for i, rule := range cfg.Approvals.AllowProbeCommands {
		if strings.TrimSpace(rule.Binary) == "" {
			return fmt.Errorf("%w: approvals.allow_probe_commands[%d].binary is empty", ErrInvalidConfig, i)
		}
		if strings.Contains(rule.Binary, "/") {
			return fmt.Errorf("%w: approvals.allow_probe_commands[%d].binary %q must be a bare basename without '/'", ErrInvalidConfig, i, rule.Binary)
		}
		if IsHardBannedProbeBinary(rule.Binary) {
			return fmt.Errorf("%w: approvals.allow_probe_commands[%d].binary %q is hard-banned", ErrInvalidConfig, i, rule.Binary)
		}
	}

	if err := validateExecutionConfig(cfg.Execution); err != nil {
		return err
	}
	if err := validateQuotaConfig(cfg.Quota); err != nil {
		return err
	}
	if err := validateShipConfig(cfg.Ship); err != nil {
		return err
	}
	if err := validateNotificationsConfig(cfg.Notifications); err != nil {
		return err
	}

	mwSeen := make(map[string]bool, len(cfg.Middleware))
	for i, mw := range cfg.Middleware {
		if strings.TrimSpace(mw.ID) == "" {
			return fmt.Errorf("%w: middleware[%d].id is empty", ErrInvalidConfig, i)
		}
		if mwSeen[mw.ID] {
			return fmt.Errorf("%w: duplicate middleware id %q", ErrInvalidConfig, mw.ID)
		}
		mwSeen[mw.ID] = true
		switch mw.Kind {
		case "http_json":
			if err := validateHTTPURL(mw.Endpoint); err != nil {
				return fmt.Errorf("%w: middleware[%d].endpoint: %v", ErrInvalidConfig, i, err)
			}
		case "command_stdio":
			if len(mw.Command) == 0 || strings.TrimSpace(mw.Command[0]) == "" {
				return fmt.Errorf("%w: middleware[%d].command must be non-empty", ErrInvalidConfig, i)
			}
		default:
			return fmt.Errorf("%w: middleware[%d].kind %q must be http_json or command_stdio", ErrInvalidConfig, i, mw.Kind)
		}
		switch mw.Stage {
		case "pre_prompt", "post_response", "both":
		default:
			return fmt.Errorf("%w: middleware[%d].stage %q invalid", ErrInvalidConfig, i, mw.Stage)
		}
		if mw.TimeoutS < 1 || mw.TimeoutS > 120 {
			return fmt.Errorf("%w: middleware[%d].timeout_s must be in 1..120, got %d", ErrInvalidConfig, i, mw.TimeoutS)
		}
	}

	projIDs := make(map[string]bool, len(cfg.Projects))
	projMonos := make(map[string]bool, len(cfg.Projects))
	for i, p := range cfg.Projects {
		if strings.TrimSpace(p.ID) == "" {
			return fmt.Errorf("%w: projects[%d].id is empty", ErrInvalidConfig, i)
		}
		if projIDs[p.ID] {
			return fmt.Errorf("%w: duplicate project id %q", ErrInvalidConfig, p.ID)
		}
		projIDs[p.ID] = true

		if !monogramRE.MatchString(p.Monogram) {
			return fmt.Errorf("%w: projects[%d].monogram %q must match ^[A-Z]{2,3}$", ErrInvalidConfig, i, p.Monogram)
		}
		if p.Monogram == "GN" {
			return fmt.Errorf("%w: projects[%d].monogram \"GN\" is reserved for Projectless General", ErrInvalidConfig, i)
		}
		if projMonos[p.Monogram] {
			return fmt.Errorf("%w: duplicate project monogram %q", ErrInvalidConfig, p.Monogram)
		}
		projMonos[p.Monogram] = true

		switch p.CategoryGlyph {
		case "os", "app", "hw", "game", "personal":
		default:
			return fmt.Errorf("%w: projects[%d].category_glyph %q invalid", ErrInvalidConfig, i, p.CategoryGlyph)
		}
		if strings.TrimSpace(p.DisplayName) == "" {
			return fmt.Errorf("%w: projects[%d].display_name is empty", ErrInvalidConfig, i)
		}
		if strings.TrimSpace(p.RootPath) == "" {
			return fmt.Errorf("%w: projects[%d].root_path is empty", ErrInvalidConfig, i)
		}
		switch p.AccentToken {
		case "aqua", "yellow", "blue", "orange", "green", "purple", "red", "neutral":
		default:
			return fmt.Errorf("%w: projects[%d].accent_token %q invalid", ErrInvalidConfig, i, p.AccentToken)
		}
	}

	jobIDs := make(map[string]bool, len(cfg.ScheduledJobs))
	for i, j := range cfg.ScheduledJobs {
		if strings.TrimSpace(j.ID) == "" {
			return fmt.Errorf("%w: scheduled_jobs[%d].id is empty", ErrInvalidConfig, i)
		}
		if jobIDs[j.ID] {
			return fmt.Errorf("%w: duplicate scheduled_jobs id %q", ErrInvalidConfig, j.ID)
		}
		jobIDs[j.ID] = true
		switch j.Kind {
		case "script", "agent", "webhook":
		default:
			return fmt.Errorf("%w: scheduled_jobs[%d].kind %q must be script, agent, or webhook", ErrInvalidConfig, i, j.Kind)
		}
		if j.Role != "" {
			switch j.Role {
			case RoleArchitect, RoleImplementer, RoleReviewer, RoleFast:
			default:
				return fmt.Errorf("%w: scheduled_jobs[%d].role %q invalid", ErrInvalidConfig, i, j.Role)
			}
		}
	}
	return nil
}

func validateExecutionConfig(ex ExecutionConfig) error {
	if ex.LightConcurrency < 1 {
		return fmt.Errorf("%w: execution.light_concurrency must be >= 1, got %d", ErrInvalidConfig, ex.LightConcurrency)
	}
	if ex.HeavyConcurrency < 1 || ex.HeavyConcurrency > 2 {
		return fmt.Errorf("%w: execution.heavy_concurrency must be in 1..2, got %d", ErrInvalidConfig, ex.HeavyConcurrency)
	}
	if ex.QueueWaitTimeoutS < 1 {
		return fmt.Errorf("%w: execution.queue_wait_timeout_s must be >= 1, got %d", ErrInvalidConfig, ex.QueueWaitTimeoutS)
	}
	if ex.SyncExecTimeoutS < 1 {
		return fmt.Errorf("%w: execution.sync_exec_timeout_s must be >= 1, got %d", ErrInvalidConfig, ex.SyncExecTimeoutS)
	}
	if ex.ActivityTimeoutS < 1 {
		return fmt.Errorf("%w: execution.activity_timeout_s must be >= 1, got %d", ErrInvalidConfig, ex.ActivityTimeoutS)
	}
	if ex.OffloadBrokerURL != "" {
		if err := validateHTTPURL(ex.OffloadBrokerURL); err != nil {
			return fmt.Errorf("%w: execution.offload_broker_url: %v", ErrInvalidConfig, err)
		}
	}
	if strings.TrimSpace(ex.OffloadCommand) == "" {
		return fmt.Errorf("%w: execution.offload_command is empty", ErrInvalidConfig)
	}
	if ex.OffloadLeaseTTLSec < 15 {
		return fmt.Errorf("%w: execution.offload_lease_ttl_s must be >= 15, got %d", ErrInvalidConfig, ex.OffloadLeaseTTLSec)
	}
	if ex.OffloadWoLGraceSec < 5 {
		return fmt.Errorf("%w: execution.offload_wol_grace_s must be >= 5, got %d", ErrInvalidConfig, ex.OffloadWoLGraceSec)
	}
	return nil
}

func validateQuotaConfig(q QuotaConfig) error {
	switch q.Mode {
	case "budget_rate", "command", "unlimited":
	default:
		return fmt.Errorf("%w: quota.mode %q invalid", ErrInvalidConfig, q.Mode)
	}
	if math.IsNaN(q.MinRemainingRatio) || math.IsInf(q.MinRemainingRatio, 0) || q.MinRemainingRatio <= 0.0 || q.MinRemainingRatio > 0.5 {
		return fmt.Errorf("%w: quota.min_remaining_ratio must be in (0.0, 0.5], got %v", ErrInvalidConfig, q.MinRemainingRatio)
	}
	if math.IsNaN(q.WarnRemainingRatio) || math.IsInf(q.WarnRemainingRatio, 0) || q.WarnRemainingRatio < q.MinRemainingRatio || q.WarnRemainingRatio > 1.0 {
		return fmt.Errorf("%w: quota.warn_remaining_ratio must be in [min_remaining_ratio, 1.0], got %v", ErrInvalidConfig, q.WarnRemainingRatio)
	}
	if q.DailyTokenLimit < 0 || q.MonthlyTokenLimit < 0 {
		return fmt.Errorf("%w: quota token limits must be >= 0", ErrInvalidConfig)
	}
	if math.IsNaN(q.DailyCostUSDLimit) || math.IsInf(q.DailyCostUSDLimit, 0) || q.DailyCostUSDLimit < 0 ||
		math.IsNaN(q.MonthlyCostUSDLimit) || math.IsInf(q.MonthlyCostUSDLimit, 0) || q.MonthlyCostUSDLimit < 0 {
		return fmt.Errorf("%w: quota cost limits must be finite and >= 0", ErrInvalidConfig)
	}
	if q.CircuitBreaker429S < 1 {
		return fmt.Errorf("%w: quota.circuit_breaker_429_s must be >= 1, got %d", ErrInvalidConfig, q.CircuitBreaker429S)
	}
	if q.ProbeTimeoutS < 1 {
		return fmt.Errorf("%w: quota.probe_timeout_s must be >= 1, got %d", ErrInvalidConfig, q.ProbeTimeoutS)
	}
	if q.ProbeCacheTTLS < 0 {
		return fmt.Errorf("%w: quota.probe_cache_ttl_s must be >= 0, got %d", ErrInvalidConfig, q.ProbeCacheTTLS)
	}
	if q.Mode == "command" && (len(q.ProbeCommand) == 0 || strings.TrimSpace(q.ProbeCommand[0]) == "") {
		return fmt.Errorf("%w: quota.probe_command required when quota.mode == \"command\"", ErrInvalidConfig)
	}
	for bucket, globs := range q.BucketModelGlobs {
		for _, g := range globs {
			if err := glob.ValidateGlob(g); err != nil {
				return fmt.Errorf("%w: quota.bucket_model_globs[%q] %q: %v", ErrInvalidConfig, bucket, g, err)
			}
		}
	}
	return nil
}

func validateShipConfig(s ShipConfig) error {
	switch s.Policy {
	case "local_commit", "pr_review", "auto_merge":
	default:
		return fmt.Errorf("%w: ship.policy %q invalid", ErrInvalidConfig, s.Policy)
	}
	if s.CheckpointMaxTurns < 1 {
		return fmt.Errorf("%w: ship.checkpoint_max_turns must be >= 1, got %d", ErrInvalidConfig, s.CheckpointMaxTurns)
	}
	if s.CheckpointRetentionDays < 1 {
		return fmt.Errorf("%w: ship.checkpoint_retention_days must be >= 1, got %d", ErrInvalidConfig, s.CheckpointRetentionDays)
	}
	return nil
}

func validateNotificationsConfig(n NotificationsConfig) error {
	seen := make(map[string]bool, len(n.Webhooks))
	for i, w := range n.Webhooks {
		if strings.TrimSpace(w.Name) == "" {
			return fmt.Errorf("%w: notifications.webhooks[%d].name is empty", ErrInvalidConfig, i)
		}
		if seen[w.Name] {
			return fmt.Errorf("%w: duplicate webhook name %q", ErrInvalidConfig, w.Name)
		}
		seen[w.Name] = true
		if err := validateHTTPURL(w.URL); err != nil {
			return fmt.Errorf("%w: notifications.webhooks[%d].url: %v", ErrInvalidConfig, i, err)
		}
		if w.TimeoutS < 1 {
			return fmt.Errorf("%w: notifications.webhooks[%d].timeout_s must be >= 1, got %d", ErrInvalidConfig, i, w.TimeoutS)
		}
	}
	return nil
}

// ValidateEnginesConfig validates engines.toml.
func ValidateEnginesConfig(cfg *EnginesConfig) error {
	if len(cfg.Engines) == 0 {
		return fmt.Errorf("%w: engines map must be non-empty", ErrInvalidConfig)
	}
	for id, spec := range cfg.Engines {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: empty engine id", ErrInvalidConfig)
		}
		if strings.TrimSpace(spec.Command) == "" {
			return fmt.Errorf("%w: engines.%s.command is empty", ErrInvalidConfig, id)
		}
		if len(spec.PreTurnCommand) > 0 && strings.TrimSpace(spec.PreTurnCommand[0]) == "" {
			return fmt.Errorf("%w: engines.%s.pre_turn_command[0] is empty", ErrInvalidConfig, id)
		}
		if spec.PreTurnTimeoutS < 0 {
			return fmt.Errorf("%w: engines.%s.pre_turn_timeout_s must be >= 0, got %d", ErrInvalidConfig, id, spec.PreTurnTimeoutS)
		}
		if len(spec.HealthCommand) > 0 && strings.TrimSpace(spec.HealthCommand[0]) == "" {
			return fmt.Errorf("%w: engines.%s.health_command[0] is empty", ErrInvalidConfig, id)
		}
		if spec.HealthTimeoutS < 0 {
			return fmt.Errorf("%w: engines.%s.health_timeout_s must be >= 0, got %d", ErrInvalidConfig, id, spec.HealthTimeoutS)
		}
	}
	return nil
}

// ValidateRoutingStandalone validates routing.toml invariants without requiring engines/profiles maps.
func ValidateRoutingStandalone(cfg *RoutingConfig) error {
	for _, pat := range cfg.DisallowModels {
		if err := glob.ValidateGlob(pat); err != nil {
			return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
		}
	}
	for _, role := range AllRequiredRoles {
		if _, ok := cfg.Roles[role]; !ok {
			return fmt.Errorf("%w: routing.roles missing required role %q", ErrInvalidConfig, role)
		}
	}
	roleKeys := make([]string, 0, len(cfg.Roles))
	for role := range cfg.Roles {
		roleKeys = append(roleKeys, string(role))
	}
	sort.Strings(roleKeys)
	for _, rk := range roleKeys {
		switch RoleID(rk) {
		case RoleArchitect, RoleImplementer, RoleReviewer, RoleFast:
		default:
			return fmt.Errorf("%w: routing.roles contains unknown role %q", ErrInvalidConfig, rk)
		}
	}
	checkBinding := func(scope string, b RoleBinding) error {
		if strings.TrimSpace(b.Engine) == "" {
			return fmt.Errorf("%w: %s.engine is empty", ErrInvalidConfig, scope)
		}
		if strings.TrimSpace(b.Model) == "" {
			return fmt.Errorf("%w: %s.model is empty", ErrInvalidConfig, scope)
		}
		if strings.TrimSpace(b.BehaviorProfile) == "" {
			return fmt.Errorf("%w: %s.behavior_profile is empty", ErrInvalidConfig, scope)
		}
		for _, pat := range cfg.DisallowModels {
			matched, err := glob.MatchGlobstar(pat, b.Model)
			if err != nil {
				return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
			}
			if matched {
				return fmt.Errorf("%w: %s model %q matches disallow pattern %q", ErrDisallowedModel, scope, b.Model, pat)
			}
		}
		return nil
	}
	for role, b := range cfg.Roles {
		if err := checkBinding("roles."+string(role), b); err != nil {
			return err
		}
	}
	for name, b := range cfg.OptionalProfiles {
		if err := checkBinding("optional_profiles."+name, b); err != nil {
			return err
		}
	}
	return nil
}

// ResolveAndValidateAll resolves ModelBehaviorProfile inheritance (max depth 2, cycle/missing rejection,
// explicit "" clear, explicit [] override, read_only line-cap clamp) and cross-validates all configs.
func ResolveAndValidateAll(
	daemon *DaemonConfig,
	engines *EnginesConfig,
	routing *RoutingConfig,
	rawProfiles []RawModelBehaviorProfile,
) (map[string]ModelBehaviorProfile, error) {
	if err := ValidateDaemonConfig(daemon); err != nil {
		return nil, err
	}
	if err := ValidateEnginesConfig(engines); err != nil {
		return nil, err
	}
	if err := ValidateRoutingStandalone(routing); err != nil {
		return nil, err
	}

	rawByID := make(map[string]RawModelBehaviorProfile, len(rawProfiles))
	for _, rp := range rawProfiles {
		if rp.ProfileID == nil || strings.TrimSpace(*rp.ProfileID) == "" {
			return nil, fmt.Errorf("%w: %s: profile_id is required", ErrInvalidConfig, rp.SourcePath)
		}
		id := *rp.ProfileID
		if prev, exists := rawByID[id]; exists {
			return nil, fmt.Errorf("%w: duplicate profile_id %q (%s and %s)", ErrInvalidConfig, id, prev.SourcePath, rp.SourcePath)
		}
		if rp.PromptOverlay.StaticPrefixAddendum != nil {
			if err := validatePromptPlaceholders(*rp.PromptOverlay.StaticPrefixAddendum); err != nil {
				return nil, fmt.Errorf("profile %q static_prefix_addendum: %w", id, err)
			}
		}
		if rp.PromptOverlay.DynamicTailReanchor != nil {
			if err := validatePromptPlaceholders(*rp.PromptOverlay.DynamicTailReanchor); err != nil {
				return nil, fmt.Errorf("profile %q dynamic_tail_reanchor: %w", id, err)
			}
		}
		rawByID[id] = rp
	}

	mwIDs := make(map[string]bool, len(daemon.Middleware))
	for _, mw := range daemon.Middleware {
		mwIDs[mw.ID] = true
	}

	resolved := make(map[string]ModelBehaviorProfile, len(rawByID))
	for id := range rawByID {
		chain, err := buildInheritanceChain(id, rawByID)
		if err != nil {
			return nil, err
		}
		prof := mergeProfileChain(chain)
		if err := validateResolvedProfile(&prof, mwIDs); err != nil {
			return nil, err
		}
		resolved[id] = prof
	}

	checkRefs := func(scope string, b RoleBinding) error {
		if _, ok := engines.Engines[b.Engine]; !ok {
			return fmt.Errorf("%w: %s references undefined engine %q", ErrInvalidConfig, scope, b.Engine)
		}
		if _, ok := resolved[b.BehaviorProfile]; !ok {
			return fmt.Errorf("%w: %s references undefined behavior_profile %q", ErrInvalidConfig, scope, b.BehaviorProfile)
		}
		return nil
	}
	for role, b := range routing.Roles {
		if err := checkRefs("roles."+string(role), b); err != nil {
			return nil, err
		}
	}
	for name, b := range routing.OptionalProfiles {
		if err := checkRefs("optional_profiles."+name, b); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// buildInheritanceChain returns [rootAncestor, ..., leaf] enforcing cycle detection,
// missing-parent detection, and max inheritance depth of 2 hops.
func buildInheritanceChain(startID string, rawByID map[string]RawModelBehaviorProfile) ([]RawModelBehaviorProfile, error) {
	visited := make(map[string]bool)
	var rev []RawModelBehaviorProfile
	curID := startID
	hops := 0

	for {
		if visited[curID] {
			return nil, fmt.Errorf("%w: %s -> %s", ErrProfileInheritanceCycle, startID, curID)
		}
		rp, ok := rawByID[curID]
		if !ok {
			return nil, fmt.Errorf("%w: %s referenced by %s", ErrUnknownParentProfile, curID, startID)
		}
		if hops > 2 {
			return nil, fmt.Errorf("%w: profile %q exceeds max inheritance depth 2", ErrProfileInheritanceDepthExceeded, startID)
		}
		visited[curID] = true
		rev = append(rev, rp)

		if rp.Inherits == nil || *rp.Inherits == "" {
			break
		}
		curID = *rp.Inherits
		hops++
	}

	chain := make([]RawModelBehaviorProfile, len(rev))
	for i := range rev {
		chain[i] = rev[len(rev)-1-i]
	}
	return chain, nil
}

func mergeOverlayString(parent string, child *string) string {
	if child == nil {
		return parent
	}
	if *child == "" {
		return ""
	}
	if parent == "" {
		return *child
	}
	return strings.TrimRight(parent, "\n") + "\n" + *child
}

func mergeProfileChain(chain []RawModelBehaviorProfile) ModelBehaviorProfile {
	var out ModelBehaviorProfile
	for _, rp := range chain {
		if rp.ProfileID != nil {
			out.ProfileID = *rp.ProfileID
		}
		if rp.Inherits != nil {
			out.Inherits = *rp.Inherits
		} else {
			out.Inherits = ""
		}
		if rp.MatchPatterns != nil {
			out.MatchPatterns = append([]string{}, (*rp.MatchPatterns)...)
		}

		out.PromptOverlay.StaticPrefixAddendum = mergeOverlayString(out.PromptOverlay.StaticPrefixAddendum, rp.PromptOverlay.StaticPrefixAddendum)
		out.PromptOverlay.DynamicTailReanchor = mergeOverlayString(out.PromptOverlay.DynamicTailReanchor, rp.PromptOverlay.DynamicTailReanchor)

		if rp.EditStrategy.Mode != nil {
			out.EditStrategy.Mode = *rp.EditStrategy.Mode
		}
		if rp.EditStrategy.MaxSingleEditLines != nil {
			out.EditStrategy.MaxSingleEditLines = *rp.EditStrategy.MaxSingleEditLines
		}
		if rp.EditStrategy.BlockShellFileMutation != nil {
			out.EditStrategy.BlockShellFileMutation = *rp.EditStrategy.BlockShellFileMutation
		}

		if rp.ToolPreset.Preset != nil {
			out.ToolPreset.Preset = *rp.ToolPreset.Preset
		}
		if rp.ToolPreset.ToolOutputMaxLines != nil {
			out.ToolPreset.ToolOutputMaxLines = *rp.ToolPreset.ToolOutputMaxLines
		}
		if rp.ToolPreset.NativeShellDenyFatal != nil {
			out.ToolPreset.NativeShellDenyFatal = *rp.ToolPreset.NativeShellDenyFatal
		}

		if rp.ContextPolicy.PruneAfterTurns != nil {
			out.ContextPolicy.PruneAfterTurns = *rp.ContextPolicy.PruneAfterTurns
		}
		if rp.ContextPolicy.HandoffThresholdPct != nil {
			out.ContextPolicy.HandoffThresholdPct = *rp.ContextPolicy.HandoffThresholdPct
		}
		if rp.ContextPolicy.MaxActiveSkills != nil {
			out.ContextPolicy.MaxActiveSkills = *rp.ContextPolicy.MaxActiveSkills
		}
		if rp.ContextPolicy.SubtaskPrefixSharing != nil {
			out.ContextPolicy.SubtaskPrefixSharing = *rp.ContextPolicy.SubtaskPrefixSharing
		}

		if rp.EnginePassthrough.ReasoningTraceMode != nil {
			out.EnginePassthrough.ReasoningTraceMode = *rp.EnginePassthrough.ReasoningTraceMode
		}
		if rp.EnginePassthrough.CacheHintMode != nil {
			out.EnginePassthrough.CacheHintMode = *rp.EnginePassthrough.CacheHintMode
		}
		if rp.EnginePassthrough.ForceToolChoiceAuto != nil {
			out.EnginePassthrough.ForceToolChoiceAuto = *rp.EnginePassthrough.ForceToolChoiceAuto
		}
		if rp.EnginePassthrough.DisableNativeTools != nil {
			out.EnginePassthrough.DisableNativeTools = *rp.EnginePassthrough.DisableNativeTools
		}

		if rp.WorkflowPolicy.RequirePlanAboveFiles != nil {
			out.WorkflowPolicy.RequirePlanAboveFiles = *rp.WorkflowPolicy.RequirePlanAboveFiles
		}
		if rp.WorkflowPolicy.MaxSameErrorBeforeReplan != nil {
			out.WorkflowPolicy.MaxSameErrorBeforeReplan = *rp.WorkflowPolicy.MaxSameErrorBeforeReplan
		}
		if rp.WorkflowPolicy.ReviewStrictness != nil {
			out.WorkflowPolicy.ReviewStrictness = *rp.WorkflowPolicy.ReviewStrictness
		}
		if rp.WorkflowPolicy.Middleware != nil {
			out.WorkflowPolicy.Middleware = append([]string{}, (*rp.WorkflowPolicy.Middleware)...)
		}
	}

	if out.EditStrategy.Mode == "read_only" {
		out.EditStrategy.MaxSingleEditLines = 0
	}
	return out
}

func validatePromptPlaceholders(tmpl string) error {
	for i := 0; i < len(tmpl); i++ {
		switch tmpl[i] {
		case '}':
			if i+1 < len(tmpl) && tmpl[i+1] == '}' {
				return fmt.Errorf("%w: double closing brace '}}' forbidden", ErrInvalidPromptPlaceholder)
			}
			return fmt.Errorf("%w: unmatched closing brace '}'", ErrInvalidPromptPlaceholder)
		case '{':
			if i+1 < len(tmpl) && tmpl[i+1] == '{' {
				return fmt.Errorf("%w: double opening brace '{{' forbidden", ErrInvalidPromptPlaceholder)
			}
			end := strings.IndexByte(tmpl[i+1:], '}')
			if end < 0 {
				return fmt.Errorf("%w: unclosed placeholder starting at offset %d", ErrInvalidPromptPlaceholder, i)
			}
			name := tmpl[i+1 : i+1+end]
			if !allowedPromptVars[name] {
				return fmt.Errorf("%w: unknown placeholder {%s}", ErrInvalidPromptPlaceholder, name)
			}
			i += 1 + end
		}
	}
	return nil
}

func validateResolvedProfile(p *ModelBehaviorProfile, mwIDs map[string]bool) error {
	for _, pat := range p.MatchPatterns {
		if err := glob.ValidateGlob(pat); err != nil {
			return fmt.Errorf("%w: profile %q match_patterns %q: %v", ErrInvalidConfig, p.ProfileID, pat, err)
		}
	}
	if err := validatePromptPlaceholders(p.PromptOverlay.StaticPrefixAddendum); err != nil {
		return fmt.Errorf("profile %q static_prefix_addendum: %w", p.ProfileID, err)
	}
	if err := validatePromptPlaceholders(p.PromptOverlay.DynamicTailReanchor); err != nil {
		return fmt.Errorf("profile %q dynamic_tail_reanchor: %w", p.ProfileID, err)
	}
	switch p.EditStrategy.Mode {
	case "acp_native", "fuzzy_4stage", "hashline", "v4a_apply_patch", "read_only":
	default:
		return fmt.Errorf("%w: profile %q edit_strategy.mode %q invalid", ErrInvalidConfig, p.ProfileID, p.EditStrategy.Mode)
	}
	if p.EditStrategy.MaxSingleEditLines < 0 {
		return fmt.Errorf("%w: profile %q edit_strategy.max_single_edit_lines must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	switch p.ToolPreset.Preset {
	case "minimal", "standard":
	default:
		return fmt.Errorf("%w: profile %q tool_preset.preset %q invalid", ErrInvalidConfig, p.ProfileID, p.ToolPreset.Preset)
	}
	if p.ToolPreset.ToolOutputMaxLines < 0 {
		return fmt.Errorf("%w: profile %q tool_preset.tool_output_max_lines must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	if p.ContextPolicy.PruneAfterTurns < 0 {
		return fmt.Errorf("%w: profile %q context_policy.prune_after_turns must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	if p.ContextPolicy.HandoffThresholdPct < 1 || p.ContextPolicy.HandoffThresholdPct > 99 {
		return fmt.Errorf("%w: profile %q context_policy.handoff_threshold_pct must be in 1..99, got %d", ErrInvalidConfig, p.ProfileID, p.ContextPolicy.HandoffThresholdPct)
	}
	if p.ContextPolicy.MaxActiveSkills < 0 {
		return fmt.Errorf("%w: profile %q context_policy.max_active_skills must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	switch p.EnginePassthrough.ReasoningTraceMode {
	case "preserve_all", "purge_on_user_turn", "none":
	default:
		return fmt.Errorf("%w: profile %q engine_passthrough.reasoning_trace_mode %q invalid", ErrInvalidConfig, p.ProfileID, p.EnginePassthrough.ReasoningTraceMode)
	}
	switch p.EnginePassthrough.CacheHintMode {
	case "implicit_prefix", "explicit_breakpoints":
	default:
		return fmt.Errorf("%w: profile %q engine_passthrough.cache_hint_mode %q invalid", ErrInvalidConfig, p.ProfileID, p.EnginePassthrough.CacheHintMode)
	}
	if p.WorkflowPolicy.RequirePlanAboveFiles < 0 {
		return fmt.Errorf("%w: profile %q workflow_policy.require_plan_above_files must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	if p.WorkflowPolicy.MaxSameErrorBeforeReplan < 0 {
		return fmt.Errorf("%w: profile %q workflow_policy.max_same_error_before_replan must be >= 0", ErrInvalidConfig, p.ProfileID)
	}
	switch p.WorkflowPolicy.ReviewStrictness {
	case "standard", "strict", "mandatory":
	default:
		return fmt.Errorf("%w: profile %q workflow_policy.review_strictness %q invalid", ErrInvalidConfig, p.ProfileID, p.WorkflowPolicy.ReviewStrictness)
	}
	for _, mwID := range p.WorkflowPolicy.Middleware {
		if !mwIDs[mwID] {
			return fmt.Errorf("%w: profile %q references undefined middleware %q", ErrInvalidConfig, p.ProfileID, mwID)
		}
	}
	return nil
}

// ValidateProjectRepoConfig validates <repo>/.ace/project.toml invariants.
func ValidateProjectRepoConfig(cfg *ProjectRepoConfig) error {
	if cfg.Policy.MaxSubsystemsPerWave < 0 {
		return fmt.Errorf("%w: policy.max_subsystems_per_wave must be >= 0", ErrInvalidConfig)
	}
	for _, g := range cfg.Policy.SensitiveGlobs {
		if err := glob.ValidateGlob(g); err != nil {
			return fmt.Errorf("%w: policy.sensitive_globs %q: %v", ErrInvalidConfig, g, err)
		}
	}
	for name, globs := range cfg.SubsystemGlobs {
		for _, g := range globs {
			if err := glob.ValidateGlob(g); err != nil {
				return fmt.Errorf("%w: subsystem_globs.%s %q: %v", ErrInvalidConfig, name, g, err)
			}
		}
	}
	gateSeen := make(map[string]bool, len(cfg.Gates))
	for i, g := range cfg.Gates {
		if strings.TrimSpace(g.Name) == "" {
			return fmt.Errorf("%w: gates[%d].name is empty", ErrInvalidConfig, i)
		}
		if gateSeen[g.Name] {
			return fmt.Errorf("%w: duplicate gate name %q", ErrInvalidConfig, g.Name)
		}
		gateSeen[g.Name] = true
		if strings.TrimSpace(g.Cmd) == "" {
			return fmt.Errorf("%w: gates[%d].cmd is empty", ErrInvalidConfig, i)
		}
		switch g.Backend {
		case "default", "local", "offload":
		default:
			return fmt.Errorf("%w: gates[%d].backend %q invalid", ErrInvalidConfig, i, g.Backend)
		}
		if !validateLockClass(g.LockClass) {
			return fmt.Errorf("%w: gates[%d].lock_class %q invalid", ErrInvalidConfig, i, g.LockClass)
		}
	}
	vcSeen := make(map[string]bool, len(cfg.VisualChecks))
	for i, vc := range cfg.VisualChecks {
		if strings.TrimSpace(vc.Name) == "" {
			return fmt.Errorf("%w: visual_checks[%d].name is empty", ErrInvalidConfig, i)
		}
		if vcSeen[vc.Name] {
			return fmt.Errorf("%w: duplicate visual_check name %q", ErrInvalidConfig, vc.Name)
		}
		vcSeen[vc.Name] = true
		switch vc.CaptureKind {
		case "playwright", "wayland_sway", "android_avd", "headless_3d", "pdf_pages":
		default:
			return fmt.Errorf("%w: visual_checks[%d].capture_kind %q invalid", ErrInvalidConfig, i, vc.CaptureKind)
		}
		switch vc.Backend {
		case "default", "local", "offload":
		default:
			return fmt.Errorf("%w: visual_checks[%d].backend %q invalid", ErrInvalidConfig, i, vc.Backend)
		}
		if !validateLockClass(vc.LockClass) {
			return fmt.Errorf("%w: visual_checks[%d].lock_class %q invalid", ErrInvalidConfig, i, vc.LockClass)
		}
		if strings.TrimSpace(vc.Target) == "" {
			return fmt.Errorf("%w: visual_checks[%d].target is empty", ErrInvalidConfig, i)
		}
		for _, tg := range vc.TriggerGlobs {
			if err := glob.ValidateGlob(tg); err != nil {
				return fmt.Errorf("%w: visual_checks[%d].trigger_globs %q: %v", ErrInvalidConfig, i, tg, err)
			}
		}
		for _, vp := range vc.Viewports {
			if err := validateViewport(vp); err != nil {
				return fmt.Errorf("%w: visual_checks[%d]: %v", ErrInvalidConfig, i, err)
			}
		}
		switch vc.PresentationMode {
		case "before_after", "gallery_pages", "sweep_matrix", "gate_summary_only":
		default:
			return fmt.Errorf("%w: visual_checks[%d].presentation_mode %q invalid", ErrInvalidConfig, i, vc.PresentationMode)
		}
		switch vc.BaselinePolicy {
		case "base_sha_or_last_green", "none":
		default:
			return fmt.Errorf("%w: visual_checks[%d].baseline_policy %q invalid", ErrInvalidConfig, i, vc.BaselinePolicy)
		}
		if math.IsNaN(vc.MaxPixelDiffRatio) || math.IsInf(vc.MaxPixelDiffRatio, 0) || vc.MaxPixelDiffRatio < 0.0 || vc.MaxPixelDiffRatio > 1.0 {
			return fmt.Errorf("%w: visual_checks[%d].max_pixel_diff_ratio must be in [0.0, 1.0], got %v", ErrInvalidConfig, i, vc.MaxPixelDiffRatio)
		}
		switch vc.OnInfraError {
		case "block_no_strike", "fail_with_strike":
		default:
			return fmt.Errorf("%w: visual_checks[%d].on_infra_error %q invalid", ErrInvalidConfig, i, vc.OnInfraError)
		}
		if vc.DOMInvariants.MinTouchTargetPx < 0 || vc.DOMInvariants.MinInlineControlPx < 0 {
			return fmt.Errorf("%w: visual_checks[%d].dom_invariants pixel thresholds must be >= 0", ErrInvalidConfig, i)
		}
		if math.IsNaN(vc.DOMInvariants.MinWCAGContrast) || math.IsInf(vc.DOMInvariants.MinWCAGContrast, 0) || vc.DOMInvariants.MinWCAGContrast < 0 {
			return fmt.Errorf("%w: visual_checks[%d].dom_invariants.min_wcag_contrast must be finite and >= 0", ErrInvalidConfig, i)
		}
		if vc.MaxVLMImages < 0 || vc.VLMMaxDimensionPx < 0 {
			return fmt.Errorf("%w: visual_checks[%d] VLM limits must be >= 0", ErrInvalidConfig, i)
		}
	}
	probeSeen := make(map[string]bool, len(cfg.PostApplyProbes))
	for i, p := range cfg.PostApplyProbes {
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("%w: post_apply_probes[%d].name is empty", ErrInvalidConfig, i)
		}
		if probeSeen[p.Name] {
			return fmt.Errorf("%w: duplicate post_apply_probe name %q", ErrInvalidConfig, p.Name)
		}
		probeSeen[p.Name] = true
		if strings.TrimSpace(p.PreCaptureCmd) == "" || strings.TrimSpace(p.ApplyCmd) == "" ||
			strings.TrimSpace(p.ProbeCmd) == "" || strings.TrimSpace(p.RollbackCmd) == "" {
			return fmt.Errorf("%w: post_apply_probes[%d] commands must all be non-empty", ErrInvalidConfig, i)
		}
		if p.TimeoutSec <= 0 {
			return fmt.Errorf("%w: post_apply_probes[%d].timeout_sec must be > 0, got %d", ErrInvalidConfig, i, p.TimeoutSec)
		}
	}
	return nil
}
