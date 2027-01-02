package config

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/AttODao/ace-lab/internal/glob"
)

var (
	reservedSessionIDHeaders = map[string]bool{
		"authorization":     true,
		"x-api-key":         true,
		"host":              true,
		"content-length":    true,
		"content-type":      true,
		"transfer-encoding": true,
	}
	reservedExtraHeaders = map[string]bool{
		"authorization":     true,
		"x-api-key":         true,
		"host":              true,
		"content-length":    true,
		"transfer-encoding": true,
	}
)

func validateHeaderName(field, name string, reserved map[string]bool) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: %s is empty", ErrInvalidConfig, field)
	}
	for _, r := range name {
		if r == 0 || r == '\r' || r == '\n' || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: %s %q must not contain whitespace or control characters", ErrInvalidConfig, field, name)
		}
	}
	if reserved[strings.ToLower(name)] {
		return fmt.Errorf("%w: %s %q uses reserved header", ErrInvalidConfig, field, name)
	}
	return nil
}

var allowedPromptVars = map[string]bool{
	"project_monograms": true,
	"worktree_path":     true,
	"target_paths":      true,
	"gate_names":        true,
	"remaining_strikes": true,
}

// ValidateEnginesConfig validates engines.toml.
func ValidateEnginesConfig(cfg *EnginesConfig) error {
	if len(cfg.Engines) == 0 {
		return fmt.Errorf("%w: engines map must be non-empty", ErrInvalidConfig)
	}
	engineIDs := make([]string, 0, len(cfg.Engines))
	for id := range cfg.Engines {
		engineIDs = append(engineIDs, id)
	}
	sort.Strings(engineIDs)
	for _, id := range engineIDs {
		spec := cfg.Engines[id]
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: empty engine id", ErrInvalidConfig)
		}
		for _, r := range spec.Kind {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: engines.%s.kind %q invalid (must be acp_stdio or openai_http)", ErrInvalidConfig, id, spec.Kind)
			}
		}
		kind := strings.TrimSpace(spec.Kind)
		if spec.Kind != "" && kind == "" {
			return fmt.Errorf("%w: engines.%s.kind %q invalid (must be acp_stdio or openai_http)", ErrInvalidConfig, id, spec.Kind)
		}
		if kind == "" {
			kind = "acp_stdio"
		}
		switch kind {
		case "acp_stdio":
			if strings.TrimSpace(spec.Command) == "" {
				return fmt.Errorf("%w: engines.%s.command is empty", ErrInvalidConfig, id)
			}
		case "openai_http":
			if err := validateHTTPURL(spec.Endpoint); err != nil {
				return fmt.Errorf("%w: engines.%s.endpoint: %v", ErrInvalidConfig, id, err)
			}
		default:
			return fmt.Errorf("%w: engines.%s.kind %q invalid (must be acp_stdio or openai_http)", ErrInvalidConfig, id, spec.Kind)
		}
		if spec.APIKeyFile != "" {
			if strings.TrimSpace(spec.APIKeyFile) == "" || strings.ContainsRune(spec.APIKeyFile, 0) {
				return fmt.Errorf("%w: engines.%s.api_key_file must not be whitespace-only or contain NUL", ErrInvalidConfig, id)
			}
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
		if spec.ActivityTimeoutS < 0 {
			return fmt.Errorf("%w: engines.%s.activity_timeout_s must be >= 0, got %d", ErrInvalidConfig, id, spec.ActivityTimeoutS)
		}
		if spec.MaxConcurrentRequests < 0 {
			return fmt.Errorf("%w: engines.%s.max_concurrent_requests must be >= 0, got %d", ErrInvalidConfig, id, spec.MaxConcurrentRequests)
		}
		if spec.MaxRPM < 0 {
			return fmt.Errorf("%w: engines.%s.max_rpm must be >= 0, got %d", ErrInvalidConfig, id, spec.MaxRPM)
		}
		if spec.DefaultMaxTokens < 0 {
			return fmt.Errorf("%w: engines.%s.default_max_tokens must be >= 0, got %d", ErrInvalidConfig, id, spec.DefaultMaxTokens)
		}
		if spec.ReadOnlyMaxTokens < 0 {
			return fmt.Errorf("%w: engines.%s.read_only_max_tokens must be >= 0, got %d", ErrInvalidConfig, id, spec.ReadOnlyMaxTokens)
		}
		if spec.SessionIDHeader != "" {
			if err := validateHeaderName(fmt.Sprintf("engines.%s.session_id_header", id), spec.SessionIDHeader, reservedSessionIDHeaders); err != nil {
				return err
			}
		}
		if len(spec.ExtraHeaders) > 0 {
			headerKeys := make([]string, 0, len(spec.ExtraHeaders))
			for hk := range spec.ExtraHeaders {
				headerKeys = append(headerKeys, hk)
			}
			sort.Strings(headerKeys)
			for _, hk := range headerKeys {
				if err := validateHeaderName(fmt.Sprintf("engines.%s.extra_headers", id), hk, reservedExtraHeaders); err != nil {
					return err
				}
				hv := spec.ExtraHeaders[hk]
				for _, r := range hv {
					if r == 0 || r == '\r' || r == '\n' {
						return fmt.Errorf("%w: engines.%s.extra_headers[%q] value must not contain CR, LF, or NUL", ErrInvalidConfig, id, hk)
					}
				}
			}
		}
		if err := validateACPDialect(id, spec.ACPDialect); err != nil {
			return err
		}
	}
	return nil
}

// validateDialectToken rejects NUL, control, and whitespace characters in a single-line
// acp_dialect token. Empty values are allowed and fall back to canonical defaults.
func validateDialectToken(field, value string) error {
	for _, r := range value {
		if r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: %s %q must not contain whitespace, NUL, or control characters", ErrInvalidConfig, field, value)
		}
	}
	return nil
}

// validateDialectRelPath requires a clean relative subpath when value is non-empty.
func validateDialectRelPath(field, value string) error {
	if value == "" {
		return nil
	}
	for _, r := range value {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: %s %q must not contain NUL or control characters", ErrInvalidConfig, field, value)
		}
	}
	if strings.ContainsRune(value, '\\') {
		return fmt.Errorf("%w: %s %q must not contain backslash", ErrInvalidConfig, field, value)
	}
	if filepath.IsAbs(value) {
		return fmt.Errorf("%w: %s %q must be a relative path", ErrInvalidConfig, field, value)
	}
	if filepath.Clean(value) != value {
		return fmt.Errorf("%w: %s %q must be a clean path", ErrInvalidConfig, field, value)
	}
	if value == "." {
		return fmt.Errorf("%w: %s %q must not be \".\"", ErrInvalidConfig, field, value)
	}
	for _, seg := range strings.Split(value, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: %s %q must not contain \"..\" segments", ErrInvalidConfig, field, value)
		}
	}
	return nil
}

// validateACPDialect validates an engine's optional acp_dialect block.
func validateACPDialect(engineID string, d *ACPDialectConfig) error {
	if d == nil {
		return nil
	}
	prefix := fmt.Sprintf("engines.%s.acp_dialect", engineID)
	if err := validateDialectToken(prefix+".system_prompt_meta_namespace", d.SystemPromptMetaNamespace); err != nil {
		return err
	}
	if err := validateDialectToken(prefix+".add_dir_flag", d.AddDirFlag); err != nil {
		return err
	}
	if err := validateDialectRelPath(prefix+".hooks_rel_path", d.HooksRelPath); err != nil {
		return err
	}
	return validateDialectRelPath(prefix+".skills_rel_dir", d.SkillsRelDir)
}

// ValidateRoutingStandalone validates routing.toml invariants without requiring engines/profiles maps.
func ValidateRoutingStandalone(cfg *RoutingConfig) error {
	return validateRoutingStandalone(cfg, nil)
}

// validateRoutingStandalone validates routing.toml invariants. When quarantinedRoles is non-nil,
// a required role absent from cfg.Roles is tolerated as long as it was explicitly quarantined;
// every other rule still applies verbatim.
func validateRoutingStandalone(cfg *RoutingConfig, quarantinedRoles map[RoleID]bool) error {
	for _, pat := range cfg.DisallowModels {
		if err := glob.ValidateGlob(pat); err != nil {
			return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
		}
	}
	for _, role := range AllRequiredRoles {
		if _, ok := cfg.Roles[role]; !ok {
			if quarantinedRoles[role] {
				continue
			}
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
		if b.DefaultEffort != "" && !IsValidEffortLevel(b.DefaultEffort) {
			return fmt.Errorf("%w: %s.default_effort %q invalid (must be low|medium|high|xhigh|max)", ErrInvalidConfig, scope, b.DefaultEffort)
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

	catalogByKey := make(map[engineModelKey]ModelCatalogEntry, len(cfg.Models))
	for i := range cfg.Models {
		m := &cfg.Models[i]
		scope := fmt.Sprintf("models[%d]", i)
		if strings.TrimSpace(m.Engine) == "" {
			return fmt.Errorf("%w: %s.engine is empty", ErrInvalidConfig, scope)
		}
		if strings.TrimSpace(m.Model) == "" {
			return fmt.Errorf("%w: %s.model is empty", ErrInvalidConfig, scope)
		}
		if strings.TrimSpace(m.BehaviorProfile) == "" {
			return fmt.Errorf("%w: %s.behavior_profile is empty", ErrInvalidConfig, scope)
		}
		for _, pat := range cfg.DisallowModels {
			matched, err := glob.MatchGlobstar(pat, m.Model)
			if err != nil {
				return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
			}
			if matched {
				return fmt.Errorf("%w: %s model %q matches disallow pattern %q", ErrDisallowedModel, scope, m.Model, pat)
			}
		}
		key := engineModelKey{engine: m.Engine, model: m.Model}
		if _, dup := catalogByKey[key]; dup {
			return fmt.Errorf("%w: %s defines duplicate model (%q, %q)", ErrInvalidConfig, scope, m.Engine, m.Model)
		}
		seenEfforts := make(map[string]bool, len(m.Efforts))
		for _, eff := range m.Efforts {
			if !IsValidEffortLevel(eff) {
				return fmt.Errorf("%w: %s.efforts contains invalid effort %q (must be low|medium|high|xhigh|max)", ErrInvalidConfig, scope, eff)
			}
			if seenEfforts[eff] {
				return fmt.Errorf("%w: %s.efforts contains duplicate effort %q", ErrInvalidConfig, scope, eff)
			}
			seenEfforts[eff] = true
		}
		if len(m.Efforts) == 0 {
			if m.DefaultEffort != "" {
				return fmt.Errorf("%w: %s.default_effort %q not allowed when efforts is empty", ErrInvalidConfig, scope, m.DefaultEffort)
			}
		} else {
			if m.DefaultEffort != "" {
				if !seenEfforts[m.DefaultEffort] {
					return fmt.Errorf("%w: %s.default_effort %q is not in efforts %v", ErrInvalidConfig, scope, m.DefaultEffort, m.Efforts)
				}
			} else {
				if seenEfforts["high"] {
					m.DefaultEffort = "high"
				} else {
					m.DefaultEffort = m.Efforts[0]
				}
			}
		}
		catalogByKey[key] = *m
	}

	checkBindingEffortAgainstCatalog := func(scope string, b RoleBinding) error {
		entry, ok := catalogByKey[engineModelKey{engine: b.Engine, model: b.Model}]
		if !ok {
			return nil
		}
		if len(entry.Efforts) == 0 {
			if b.DefaultEffort != "" {
				return fmt.Errorf("%w: %s.default_effort %q not allowed for effortless catalog model (%q, %q)", ErrInvalidConfig, scope, b.DefaultEffort, b.Engine, b.Model)
			}
			return nil
		}
		if b.DefaultEffort != "" {
			found := false
			for _, eff := range entry.Efforts {
				if eff == b.DefaultEffort {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%w: %s.default_effort %q not in catalog efforts %v for (%q, %q)", ErrInvalidConfig, scope, b.DefaultEffort, entry.Efforts, b.Engine, b.Model)
			}
		}
		return nil
	}

	for _, rk := range roleKeys {
		b := cfg.Roles[RoleID(rk)]
		scope := "roles." + rk
		if err := checkBinding(scope, b); err != nil {
			return err
		}
		if err := checkBindingEffortAgainstCatalog(scope, b); err != nil {
			return err
		}
	}
	optKeys := make([]string, 0, len(cfg.OptionalProfiles))
	for name := range cfg.OptionalProfiles {
		optKeys = append(optKeys, name)
	}
	sort.Strings(optKeys)
	for _, name := range optKeys {
		b := cfg.OptionalProfiles[name]
		scope := "optional_profiles." + name
		if err := checkBinding(scope, b); err != nil {
			return err
		}
		if err := checkBindingEffortAgainstCatalog(scope, b); err != nil {
			return err
		}
	}
	return nil
}

// resolveBehaviorProfiles resolves model behavior profile inheritance (max depth 2, cycle/missing
// rejection, explicit "" clear, explicit [] override, read_only line-cap clamp). When quarantined is
// non-nil, a profile that cannot resolve is isolated and recorded as "profiles.<id>" instead of
// failing the whole profile set; structural errors (missing or duplicate profile_id) always fail.
func resolveBehaviorProfiles(
	rawProfiles []RawModelBehaviorProfile,
	middleware []MiddlewareSpec,
	quarantined map[string]string,
) (map[string]ModelBehaviorProfile, error) {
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

	mwIDs := make(map[string]bool, len(middleware))
	for _, mw := range middleware {
		mwIDs[mw.ID] = true
	}

	ids := make([]string, 0, len(rawByID))
	for id := range rawByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	resolved := make(map[string]ModelBehaviorProfile, len(rawByID))
	for _, id := range ids {
		chain, err := buildInheritanceChain(id, rawByID)
		if err != nil {
			if quarantined == nil {
				return nil, err
			}
			quarantined["profiles."+id] = err.Error()
			continue
		}
		prof := mergeProfileChain(chain)
		if err := validateResolvedProfile(&prof, mwIDs); err != nil {
			if quarantined == nil {
				return nil, err
			}
			quarantined["profiles."+id] = err.Error()
			continue
		}
		resolved[id] = prof
	}
	return resolved, nil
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

	resolved, err := resolveBehaviorProfiles(rawProfiles, daemon.Middleware, nil)
	if err != nil {
		return nil, err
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
	for i, m := range routing.Models {
		scope := fmt.Sprintf("models[%d]", i)
		if _, ok := engines.Engines[m.Engine]; !ok {
			return nil, fmt.Errorf("%w: %s references undefined engine %q", ErrInvalidConfig, scope, m.Engine)
		}
		prof, ok := resolved[m.BehaviorProfile]
		if !ok {
			return nil, fmt.Errorf("%w: %s references undefined behavior_profile %q", ErrInvalidConfig, scope, m.BehaviorProfile)
		}
		if prof.EditStrategy.Mode == "read_only" {
			return nil, fmt.Errorf("%w: %s (%s/%s) cannot reference read_only behavior_profile %q", ErrInvalidConfig, scope, m.Engine, m.Model, m.BehaviorProfile)
		}
	}
	if err := validateLearningBundleRefs(daemon.Learning, *engines, *routing); err != nil {
		return nil, err
	}
	if err := validateQuotaBucketBundleRefs(daemon.Quota, *engines, *routing); err != nil {
		return nil, err
	}
	if err := validateSwarmBundleRefs(daemon.Swarm, *engines, *routing, resolved); err != nil {
		return nil, err
	}
	return resolved, nil
}

func checkDisallowedModel(scope, model string, disallowPatterns []string) error {
	for _, pat := range disallowPatterns {
		matched, err := glob.MatchGlobstar(pat, model)
		if err != nil {
			return fmt.Errorf("%w: disallow_models %q: %v", ErrInvalidConfig, pat, err)
		}
		if matched {
			return fmt.Errorf("%w: %s model %q matches disallow pattern %q", ErrDisallowedModel, scope, model, pat)
		}
	}
	return nil
}

func validateQuotaBucketBundleRefs(q QuotaConfig, engines EnginesConfig, routing RoutingConfig) error {
	if len(q.Buckets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(q.Buckets))
	for k := range q.Buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b := q.Buckets[k]
		if b.FallbackEngine != "" {
			if _, ok := engines.Engines[b.FallbackEngine]; !ok {
				return fmt.Errorf("%w: quota.buckets.%s.fallback_engine references undefined engine %q", ErrInvalidConfig, k, b.FallbackEngine)
			}
		}
		if b.FallbackModel != "" {
			if err := checkDisallowedModel("quota.buckets."+k+".fallback_model", b.FallbackModel, routing.DisallowModels); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSwarmMemberBundleRefs(scope string, m SwarmMemberTemplate, engines EnginesConfig, routing RoutingConfig, resolved map[string]ModelBehaviorProfile) error {
	if m.Engine != "" {
		if _, ok := engines.Engines[m.Engine]; !ok {
			return fmt.Errorf("%w: %s.engine references undefined engine %q", ErrInvalidConfig, scope, m.Engine)
		}
	}
	if m.BehaviorProfile != "" {
		if _, ok := resolved[m.BehaviorProfile]; !ok {
			return fmt.Errorf("%w: %s.behavior_profile references undefined behavior_profile %q", ErrInvalidConfig, scope, m.BehaviorProfile)
		}
	}
	if m.Model != "" {
		if err := checkDisallowedModel(scope, m.Model, routing.DisallowModels); err != nil {
			return err
		}
	}
	return nil
}

func validateSwarmBundleRefs(s SwarmConfig, engines EnginesConfig, routing RoutingConfig, resolved map[string]ModelBehaviorProfile) error {
	if len(s.Presets) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.Presets))
	for name := range s.Presets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := s.Presets[name]
		if p.Anchor != nil {
			if err := validateSwarmMemberBundleRefs("swarm.presets."+name+".anchor", *p.Anchor, engines, routing, resolved); err != nil {
				return err
			}
		}
		for i, lens := range p.Lenses {
			scope := fmt.Sprintf("swarm.presets.%s.lenses[%d]", name, i)
			if err := validateSwarmMemberBundleRefs(scope, lens, engines, routing, resolved); err != nil {
				return err
			}
		}
	}
	return nil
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
		if rp.LazyMCPSchemas != nil {
			out.LazyMCPSchemas = *rp.LazyMCPSchemas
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
		if rp.ToolPreset.ShellRTKCompress != nil {
			out.ToolPreset.ShellRTKCompress = *rp.ToolPreset.ShellRTKCompress
		}

		if rp.ContextPolicy.PruneAfterTurns != nil {
			out.ContextPolicy.PruneAfterTurns = *rp.ContextPolicy.PruneAfterTurns
		}
		if rp.ContextPolicy.HandoffThresholdPct != nil {
			out.ContextPolicy.HandoffThresholdPct = *rp.ContextPolicy.HandoffThresholdPct
		}
		if rp.ContextPolicy.ContextWindowTokens != nil {
			out.ContextPolicy.ContextWindowTokens = *rp.ContextPolicy.ContextWindowTokens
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
		if rp.WorkflowPolicy.PlanSwarmExemptMaxFiles != nil {
			out.WorkflowPolicy.PlanSwarmExemptMaxFiles = *rp.WorkflowPolicy.PlanSwarmExemptMaxFiles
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

// ValidateProfile clamps read_only line limits and validates a resolved ModelBehaviorProfile.
func ValidateProfile(p *ModelBehaviorProfile, mwIDs map[string]bool) error {
	if p == nil {
		return fmt.Errorf("%w: nil profile", ErrInvalidConfig)
	}
	if strings.TrimSpace(p.ProfileID) == "" {
		return fmt.Errorf("%w: profile_id is required", ErrInvalidConfig)
	}
	if p.EditStrategy.Mode == "read_only" {
		p.EditStrategy.MaxSingleEditLines = 0
	}
	return validateResolvedProfile(p, mwIDs)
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
	case "minimal", "coding", "standard", "orchestrator":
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
	if p.ContextPolicy.ContextWindowTokens < 0 {
		return fmt.Errorf("%w: profile %q context_policy.context_window_tokens must be >= 0, got %d", ErrInvalidConfig, p.ProfileID, p.ContextPolicy.ContextWindowTokens)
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
	if p.WorkflowPolicy.PlanSwarmExemptMaxFiles < 0 || p.WorkflowPolicy.PlanSwarmExemptMaxFiles > 10 {
		return fmt.Errorf("%w: profile %q workflow_policy.plan_swarm_exempt_max_files must be in 0..10, got %d", ErrInvalidConfig, p.ProfileID, p.WorkflowPolicy.PlanSwarmExemptMaxFiles)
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
