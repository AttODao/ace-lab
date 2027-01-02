package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var pluginIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// IsValidPluginCategory reports whether s is a valid plugin category.
// Empty string is valid and normalizes to "extension".
func IsValidPluginCategory(s string) bool {
	switch s {
	case "", "acp_adapter", "provider", "models", "workflow", "environment", "ops", "extension":
		return true
	default:
		return false
	}
}

type rawPluginNotificationsSpec struct {
	Webhooks []rawWebhookSinkConfig `toml:"webhooks"`
}

type rawPluginManifest struct {
	ID                    string                          `toml:"id"`
	Version               string                          `toml:"version"`
	Category              string                          `toml:"category"`
	Enabled               *bool                           `toml:"enabled"`
	Description           string                          `toml:"description"`
	Engines               map[string]EngineSpec           `toml:"engines"`
	Roles                 map[RoleID]RoleBinding          `toml:"roles"`
	OptionalProfiles      map[string]RoleBinding          `toml:"optional_profiles"`
	Models                []ModelCatalogEntry             `toml:"models"`
	Middleware            []rawMiddlewareSpec             `toml:"middleware"`
	Notifications         rawPluginNotificationsSpec      `toml:"notifications"`
	ScheduledJobs         []ScheduledJobConfig            `toml:"scheduled_jobs"`
	AllowProbeCommands    []ProbeCommandRule              `toml:"allow_probe_commands"`
	QuotaGroupMap         map[string]string               `toml:"quota_group_map"`
	QuotaBucketModelGlobs map[string][]string             `toml:"quota_bucket_model_globs"`
	QuotaBuckets          map[string]rawQuotaBucketConfig `toml:"quota_buckets"`
	QuotaOverride         *PluginQuotaOverride            `toml:"quota_override"`
	SwarmPresets          map[string]rawSwarmPresetConfig `toml:"swarm_presets"`
	Projects              []ProjectConfig                 `toml:"projects"`
	OwnerProfileFile      *string                         `toml:"owner_profile_file"`
	ApprovalsDeny         []string                        `toml:"approvals_deny"`
	CachePruneDirs        []string                        `toml:"cache_prune_dirs"`
	StaleTerms            []string                        `toml:"stale_terms"`
	GrandfatheredSkills   []string                        `toml:"grandfathered_skills"`
	ExecutionOverride     *PluginExecutionOverride        `toml:"execution_override"`
	ShipOverride          *PluginShipOverride             `toml:"ship_override"`
	ServerOverride        *PluginServerOverride           `toml:"server_override"`
}

func (r *rawPluginManifest) toPluginManifest() PluginManifest {
	category := r.Category
	if category == "" {
		category = "extension"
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

	models := make([]ModelCatalogEntry, len(r.Models))
	for i, mc := range r.Models {
		models[i] = cloneModelCatalogEntry(mc)
	}

	var quotaBuckets map[string]QuotaBucketConfig
	if r.QuotaBuckets != nil {
		quotaBuckets = make(map[string]QuotaBucketConfig, len(r.QuotaBuckets))
		for name, rb := range r.QuotaBuckets {
			quotaBuckets[name] = rb.toQuotaBucketConfig()
		}
	}

	var swarmPresets map[string]SwarmPresetConfig
	if r.SwarmPresets != nil {
		swarmPresets = make(map[string]SwarmPresetConfig, len(r.SwarmPresets))
		for name, rp := range r.SwarmPresets {
			swarmPresets[name] = rp.toSwarmPresetConfig()
		}
	}

	var projects []ProjectConfig
	if r.Projects != nil {
		projects = make([]ProjectConfig, len(r.Projects))
		for i, p := range r.Projects {
			cp := p
			if p.CapabilityTags != nil {
				cp.CapabilityTags = append([]string(nil), p.CapabilityTags...)
			}
			if p.PinnedRank != nil {
				v := *p.PinnedRank
				cp.PinnedRank = &v
			}
			if p.PlanSwarmReviewRounds != nil {
				v := *p.PlanSwarmReviewRounds
				cp.PlanSwarmReviewRounds = &v
			}
			if p.ImplSwarmReviewRounds != nil {
				v := *p.ImplSwarmReviewRounds
				cp.ImplSwarmReviewRounds = &v
			}
			projects[i] = cp
		}
	}

	var ownerProfileFile *string
	if r.OwnerProfileFile != nil {
		v := *r.OwnerProfileFile
		ownerProfileFile = &v
	}

	return PluginManifest{
		ID:                    r.ID,
		Version:               r.Version,
		Category:              category,
		Enabled:               r.Enabled,
		Description:           r.Description,
		Engines:               r.Engines,
		Roles:                 r.Roles,
		OptionalProfiles:      r.OptionalProfiles,
		Models:                models,
		Middleware:            middlewares,
		Notifications:         PluginNotificationsSpec{Webhooks: webhooks},
		ScheduledJobs:         append([]ScheduledJobConfig(nil), r.ScheduledJobs...),
		AllowProbeCommands:    append([]ProbeCommandRule(nil), r.AllowProbeCommands...),
		QuotaGroupMap:         r.QuotaGroupMap,
		QuotaBucketModelGlobs: r.QuotaBucketModelGlobs,
		QuotaBuckets:          quotaBuckets,
		QuotaOverride:         r.QuotaOverride,
		SwarmPresets:          swarmPresets,
		Projects:              projects,
		OwnerProfileFile:      ownerProfileFile,
		ApprovalsDeny:         append([]string(nil), r.ApprovalsDeny...),
		CachePruneDirs:        append([]string(nil), r.CachePruneDirs...),
		StaleTerms:            append([]string(nil), r.StaleTerms...),
		GrandfatheredSkills:   append([]string(nil), r.GrandfatheredSkills...),
		ExecutionOverride:     r.ExecutionOverride,
		ShipOverride:          r.ShipOverride,
		ServerOverride:        r.ServerOverride,
	}
}

// LoadPluginManifest decodes <pluginDir>/plugin.toml strictly and expands ${PLUGIN_DIR} placeholders.
func LoadPluginManifest(pluginDir string) (PluginManifest, error) {
	canonDir, err := canonicalPluginDir(pluginDir)
	if err != nil {
		return PluginManifest{}, err
	}
	manifestPath := filepath.Join(canonDir, "plugin.toml")
	var raw rawPluginManifest
	if _, err := DecodeStrictTOML(manifestPath, &raw); err != nil {
		return PluginManifest{}, err
	}
	if !IsValidPluginCategory(raw.Category) {
		return PluginManifest{}, fmt.Errorf("%s: %w: plugin category %q invalid", manifestPath, ErrInvalidConfig, raw.Category)
	}
	m := raw.toPluginManifest()
	if !pluginIDRE.MatchString(m.ID) {
		return PluginManifest{}, fmt.Errorf("%s: %w: plugin id %q must match ^[a-z0-9][a-z0-9._-]*$", manifestPath, ErrInvalidConfig, m.ID)
	}
	expandPluginManifest(&m, canonDir)
	return m, nil
}

func canonicalPluginDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve plugin dir %q: %v", ErrInvalidConfig, dir, err)
	}
	resolved, rerr := filepath.EvalSymlinks(abs)
	if rerr != nil {
		return "", fmt.Errorf("%w: eval symlinks %q: %v", ErrInvalidConfig, abs, rerr)
	}
	return resolved, nil
}

func expandPluginDirStr(s, pluginDir string) string {
	return strings.ReplaceAll(s, "${PLUGIN_DIR}", pluginDir)
}

func expandPluginDirSlice(in []string, pluginDir string) []string {
	if len(in) == 0 {
		return in
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = expandPluginDirStr(s, pluginDir)
	}
	return out
}

func expandPluginManifest(m *PluginManifest, pluginDir string) {
	for id, spec := range m.Engines {
		spec.Command = expandPluginDirStr(spec.Command, pluginDir)
		spec.Endpoint = expandPluginDirStr(spec.Endpoint, pluginDir)
		spec.APIKeyFile = expandPluginDirStr(spec.APIKeyFile, pluginDir)
		spec.Args = expandPluginDirSlice(spec.Args, pluginDir)
		spec.PreTurnCommand = expandPluginDirSlice(spec.PreTurnCommand, pluginDir)
		spec.HealthCommand = expandPluginDirSlice(spec.HealthCommand, pluginDir)
		spec.PassthroughConfigPath = expandPluginDirStr(spec.PassthroughConfigPath, pluginDir)
		if len(spec.Env) > 0 {
			envCopy := make(map[string]string, len(spec.Env))
			for k, v := range spec.Env {
				envCopy[k] = expandPluginDirStr(v, pluginDir)
			}
			spec.Env = envCopy
		}
		m.Engines[id] = normalizeEngineSpec(spec)
	}
	for i := range m.Middleware {
		m.Middleware[i].Endpoint = expandPluginDirStr(m.Middleware[i].Endpoint, pluginDir)
		m.Middleware[i].Command = expandPluginDirSlice(m.Middleware[i].Command, pluginDir)
	}
	for i := range m.Notifications.Webhooks {
		m.Notifications.Webhooks[i].HMACSecretFile = expandPluginDirStr(m.Notifications.Webhooks[i].HMACSecretFile, pluginDir)
	}
	for i := range m.ScheduledJobs {
		m.ScheduledJobs[i].Command = expandPluginDirSlice(m.ScheduledJobs[i].Command, pluginDir)
	}
	if m.ExecutionOverride != nil && m.ExecutionOverride.OffloadCommand != nil {
		expanded := expandPluginDirStr(*m.ExecutionOverride.OffloadCommand, pluginDir)
		m.ExecutionOverride.OffloadCommand = &expanded
	}
	if m.ShipOverride != nil {
		if m.ShipOverride.PRCommand != nil {
			expanded := expandPluginDirSlice(*m.ShipOverride.PRCommand, pluginDir)
			m.ShipOverride.PRCommand = &expanded
		}
		if m.ShipOverride.MergeCommand != nil {
			expanded := expandPluginDirSlice(*m.ShipOverride.MergeCommand, pluginDir)
			m.ShipOverride.MergeCommand = &expanded
		}
		if m.ShipOverride.PostShipHook != nil {
			expanded := expandPluginDirSlice(*m.ShipOverride.PostShipHook, pluginDir)
			m.ShipOverride.PostShipHook = &expanded
		}
	}
	if m.ServerOverride != nil {
		if m.ServerOverride.AuthTokenFile != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.AuthTokenFile, pluginDir)
			m.ServerOverride.AuthTokenFile = &expanded
		}
		if m.ServerOverride.ForgejoWebhookSecretFile != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.ForgejoWebhookSecretFile, pluginDir)
			m.ServerOverride.ForgejoWebhookSecretFile = &expanded
		}
		if m.ServerOverride.ForgejoReproCommand != nil {
			expanded := expandPluginDirSlice(*m.ServerOverride.ForgejoReproCommand, pluginDir)
			m.ServerOverride.ForgejoReproCommand = &expanded
		}
		if m.ServerOverride.GitHubWebhookSecretFile != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GitHubWebhookSecretFile, pluginDir)
			m.ServerOverride.GitHubWebhookSecretFile = &expanded
		}
		if m.ServerOverride.GitHubReproCommand != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GitHubReproCommand, pluginDir)
			m.ServerOverride.GitHubReproCommand = &expanded
		}
		if m.ServerOverride.GitLabWebhookSecretFile != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GitLabWebhookSecretFile, pluginDir)
			m.ServerOverride.GitLabWebhookSecretFile = &expanded
		}
		if m.ServerOverride.GitLabReproCommand != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GitLabReproCommand, pluginDir)
			m.ServerOverride.GitLabReproCommand = &expanded
		}
		if m.ServerOverride.GenericWebhookSecretFile != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GenericWebhookSecretFile, pluginDir)
			m.ServerOverride.GenericWebhookSecretFile = &expanded
		}
		if m.ServerOverride.GenericReproCommand != nil {
			expanded := expandPluginDirStr(*m.ServerOverride.GenericReproCommand, pluginDir)
			m.ServerOverride.GenericReproCommand = &expanded
		}
	}
	if m.OwnerProfileFile != nil {
		expanded := anchorOwnerProfileFile(expandPluginDirStr(*m.OwnerProfileFile, pluginDir), pluginDir)
		m.OwnerProfileFile = &expanded
	}
	if m.QuotaOverride != nil && m.QuotaOverride.ProbeCommand != nil {
		expanded := expandPluginDirSlice(*m.QuotaOverride.ProbeCommand, pluginDir)
		m.QuotaOverride.ProbeCommand = &expanded
	}
	for i := range m.Projects {
		m.Projects[i].RootPath = expandPluginDirStr(m.Projects[i].RootPath, pluginDir)
	}
	m.ApprovalsDeny = expandPluginDirSlice(m.ApprovalsDeny, pluginDir)
	m.CachePruneDirs = expandPluginDirSlice(m.CachePruneDirs, pluginDir)
}

type pluginSource struct {
	path     string
	optional bool
}

func discoverPluginDirs(configDir string, cfgDirs []string, extraDirs []string) ([]string, error) {
	var sources []pluginSource

	autoDir := filepath.Join(configDir, "plugins")
	if info, err := os.Stat(autoDir); err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: auto plugin path %s is not a directory", ErrInvalidConfig, autoDir)
		}
		sources = append(sources, pluginSource{path: autoDir, optional: true})
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat auto plugin dir %s: %v", ErrInvalidConfig, autoDir, err)
	} else if _, lerr := os.Lstat(autoDir); lerr == nil {
		return nil, fmt.Errorf("%w: auto plugin path %s is a dangling symlink", ErrInvalidConfig, autoDir)
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: lstat auto plugin dir %s: %v", ErrInvalidConfig, autoDir, lerr)
	}

	for _, p := range cfgDirs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: empty entry in plugins_dirs", ErrInvalidConfig)
		}
		resolved := trimmed
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(configDir, resolved)
		}
		sources = append(sources, pluginSource{path: resolved, optional: false})
	}

	for _, p := range extraDirs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: empty --plugin-dir path", ErrInvalidConfig)
		}
		sources = append(sources, pluginSource{path: trimmed, optional: false})
	}

	seenPluginDirs := make(map[string]bool)
	var discovered []string

	for _, src := range sources {
		info, err := os.Stat(src.path)
		if err != nil {
			return nil, fmt.Errorf("%w: plugin dir %s: %v", ErrInvalidConfig, src.path, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: plugin path %s is not a directory", ErrInvalidConfig, src.path)
		}
		canonSrc, err := canonicalPluginDir(src.path)
		if err != nil {
			return nil, err
		}

		directManifest := filepath.Join(canonSrc, "plugin.toml")
		if minfo, merr := os.Stat(directManifest); merr == nil {
			if minfo.IsDir() {
				return nil, fmt.Errorf("%w: plugin manifest %s is a directory", ErrInvalidConfig, directManifest)
			}
			if !seenPluginDirs[canonSrc] {
				seenPluginDirs[canonSrc] = true
				discovered = append(discovered, canonSrc)
			}
			continue
		} else if !errors.Is(merr, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: stat plugin manifest %s: %v", ErrInvalidConfig, directManifest, merr)
		} else if _, lerr := os.Lstat(directManifest); lerr == nil {
			return nil, fmt.Errorf("%w: plugin manifest %s is a dangling symlink", ErrInvalidConfig, directManifest)
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: lstat plugin manifest %s: %v", ErrInvalidConfig, directManifest, lerr)
		}

		entries, err := os.ReadDir(canonSrc)
		if err != nil {
			return nil, fmt.Errorf("%w: read plugin dir %s: %v", ErrInvalidConfig, canonSrc, err)
		}
		var childNames []string
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			childNames = append(childNames, name)
		}
		sort.Strings(childNames)

		foundInSource := 0
		for _, name := range childNames {
			childPath := filepath.Join(canonSrc, name)
			cinfo, cerr := os.Stat(childPath)
			if cerr != nil {
				if !errors.Is(cerr, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: stat child plugin path %s: %v", ErrInvalidConfig, childPath, cerr)
				}
				if _, lerr := os.Lstat(childPath); lerr == nil {
					return nil, fmt.Errorf("%w: child plugin path %s is a dangling symlink", ErrInvalidConfig, childPath)
				} else if !errors.Is(lerr, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: lstat child plugin path %s: %v", ErrInvalidConfig, childPath, lerr)
				}
				continue
			}
			if !cinfo.IsDir() {
				continue
			}
			mpath := filepath.Join(childPath, "plugin.toml")
			minfo, merr := os.Stat(mpath)
			if merr != nil {
				if !errors.Is(merr, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: stat plugin manifest %s: %v", ErrInvalidConfig, mpath, merr)
				}
				if _, lerr := os.Lstat(mpath); lerr == nil {
					return nil, fmt.Errorf("%w: plugin manifest %s is a dangling symlink", ErrInvalidConfig, mpath)
				} else if !errors.Is(lerr, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: lstat plugin manifest %s: %v", ErrInvalidConfig, mpath, lerr)
				}
				continue
			}
			if minfo.IsDir() {
				return nil, fmt.Errorf("%w: plugin manifest %s is a directory", ErrInvalidConfig, mpath)
			}
			canonChild, cerr := canonicalPluginDir(childPath)
			if cerr != nil {
				return nil, cerr
			}
			foundInSource++
			if !seenPluginDirs[canonChild] {
				seenPluginDirs[canonChild] = true
				discovered = append(discovered, canonChild)
			}
		}
		if !src.optional && foundInSource == 0 {
			return nil, fmt.Errorf("%w: plugin dir %s contains no plugin.toml or child plugins", ErrInvalidConfig, src.path)
		}
	}
	return discovered, nil
}

func loadAndMergePlugins(
	configDir string,
	daemon *DaemonConfig,
	engines *EnginesConfig,
	routing *RoutingConfig,
	rawProfiles *[]RawModelBehaviorProfile,
	extraPluginDirs []string,
) ([]LoadedPlugin, bool, error) {
	return loadAndMergePluginsWithOverrides(configDir, daemon, engines, routing, rawProfiles, extraPluginDirs, nil, nil)
}

// loadAndMergePluginsWithOverrides discovers drop-in plugins and merges every enabled plugin into
// the in-memory configuration. Plugins that are disabled by their manifest or by pluginOverrides
// are recorded in the returned LoadedPlugin list but never merged, so none of their engines, models,
// hooks, probes, or commands are registered. When quarantine is non-nil, a plugin whose manifest
// cannot be parsed or whose id collides with an already discovered plugin is skipped and recorded
// in quarantine instead of failing the whole load; an explicitly disabled plugin is never re-enabled.
func loadAndMergePluginsWithOverrides(
	configDir string,
	daemon *DaemonConfig,
	engines *EnginesConfig,
	routing *RoutingConfig,
	rawProfiles *[]RawModelBehaviorProfile,
	extraPluginDirs []string,
	pluginOverrides map[string]bool,
	quarantine map[string]string,
) ([]LoadedPlugin, bool, error) {
	pluginDirs, err := discoverPluginDirs(configDir, daemon.PluginsDirs, extraPluginDirs)
	if err != nil {
		return nil, false, err
	}
	if len(pluginDirs) == 0 {
		return nil, false, nil
	}

	if engines.Engines == nil {
		engines.Engines = make(map[string]EngineSpec)
	}
	if routing.Roles == nil {
		routing.Roles = make(map[RoleID]RoleBinding)
	}
	if routing.OptionalProfiles == nil {
		routing.OptionalProfiles = make(map[string]RoleBinding)
	}

	seenPluginIDs := make(map[string]string, len(pluginDirs))
	mwIDs := make(map[string]bool, len(daemon.Middleware))
	for _, mw := range daemon.Middleware {
		mwIDs[mw.ID] = true
	}
	whNames := make(map[string]bool, len(daemon.Notifications.Webhooks))
	for _, wh := range daemon.Notifications.Webhooks {
		whNames[wh.Name] = true
	}
	jobIDs := make(map[string]bool, len(daemon.ScheduledJobs))
	for _, j := range daemon.ScheduledJobs {
		jobIDs[j.ID] = true
	}
	probeBins := make(map[string]bool, len(daemon.Approvals.AllowProbeCommands))
	for _, rule := range daemon.Approvals.AllowProbeCommands {
		probeBins[rule.Binary] = true
	}
	seenModels := make(map[engineModelKey]bool, len(routing.Models))
	for _, mc := range routing.Models {
		seenModels[engineModelKey{engine: mc.Engine, model: mc.Model}] = true
	}
	projIDs := make(map[string]bool, len(daemon.Projects))
	projMonos := make(map[string]bool, len(daemon.Projects))
	for _, p := range daemon.Projects {
		if p.ID != "" {
			projIDs[p.ID] = true
		}
		if p.Monogram != "" {
			projMonos[p.Monogram] = true
		}
	}
	approvalsDenySeen := make(map[string]bool, len(daemon.Approvals.DenyGlobs))
	for _, g := range daemon.Approvals.DenyGlobs {
		approvalsDenySeen[g] = true
	}
	cachePruneDirsSeen := make(map[string]bool, len(daemon.CachePruneDirs))
	for _, d := range daemon.CachePruneDirs {
		cachePruneDirsSeen[d] = true
	}
	staleTermsSeen := make(map[string]bool, len(daemon.StaleTerms))
	for _, term := range daemon.StaleTerms {
		staleTermsSeen[term] = true
	}
	grandfatheredSeen := make(map[string]bool, len(daemon.GrandfatheredSkills))
	for _, skill := range daemon.GrandfatheredSkills {
		grandfatheredSeen[skill] = true
	}
	overrideOwner := make(map[string]string)
	pluginDefinedGroupMap := false

	claimOverride := func(field, pluginID string) error {
		if prev, exists := overrideOwner[field]; exists {
			return fmt.Errorf("%w: override conflict on %s between plugins %q and %q", ErrInvalidConfig, field, prev, pluginID)
		}
		overrideOwner[field] = pluginID
		return nil
	}

	loaded := make([]LoadedPlugin, 0, len(pluginDirs))
	for _, pdir := range pluginDirs {
		m, err := LoadPluginManifest(pdir)
		if err != nil {
			if quarantine == nil {
				return nil, false, err
			}
			quarantine["plugins."+pdir] = err.Error()
			continue
		}
		if prevDir, dup := seenPluginIDs[m.ID]; dup {
			if quarantine != nil {
				quarantine["plugins."+pdir] = fmt.Sprintf("duplicate plugin id %q (%s and %s)", m.ID, prevDir, pdir)
				continue
			}
			return nil, false, fmt.Errorf("%w: duplicate plugin id %q (%s and %s)", ErrInvalidConfig, m.ID, prevDir, pdir)
		}
		seenPluginIDs[m.ID] = pdir

		manifestEnabled := m.Enabled == nil || *m.Enabled
		effectiveEnabled := manifestEnabled
		if ov, has := pluginOverrides[m.ID]; has {
			effectiveEnabled = ov
		}

		engKeys := make([]string, 0, len(m.Engines))
		hasCredentials := false
		for k, spec := range m.Engines {
			engKeys = append(engKeys, k)
			if spec.Kind == "openai_http" {
				hasCredentials = true
			}
		}
		sort.Strings(engKeys)
		var providedEngines []string
		if len(engKeys) > 0 {
			providedEngines = engKeys
		}

		loaded = append(loaded, LoadedPlugin{
			ID:                   m.ID,
			Version:              m.Version,
			Category:             m.Category,
			Dir:                  pdir,
			Enabled:              effectiveEnabled,
			ManifestEnabled:      manifestEnabled,
			Description:          m.Description,
			ProvidedEngines:      providedEngines,
			ProvidedModelsCount:  len(m.Models),
			ProvidedBucketsCount: len(m.QuotaBuckets),
			ProvidedPresetsCount: len(m.SwarmPresets),
			ProvidedJobsCount:    len(m.ScheduledJobs),
			HasCredentials:       hasCredentials,
		})
		if !effectiveEnabled {
			continue
		}

		// Merge engines (deterministic key order).
		for _, k := range engKeys {
			if _, exists := engines.Engines[k]; exists {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate engine %q", ErrInvalidConfig, m.ID, k)
			}
			engines.Engines[k] = m.Engines[k]
		}

		// Merge roles (deterministic key order, reject duplicate against routing.Roles and cross-plugin conflicts).
		if len(m.Roles) > 0 {
			roleKeys := make([]string, 0, len(m.Roles))
			for rk := range m.Roles {
				roleKeys = append(roleKeys, string(rk))
			}
			sort.Strings(roleKeys)
			for _, rk := range roleKeys {
				roleID := RoleID(rk)
				if err := claimOverride("roles."+rk, m.ID); err != nil {
					return nil, false, err
				}
				if _, exists := routing.Roles[roleID]; exists {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate role %q", ErrInvalidConfig, m.ID, rk)
				}
				routing.Roles[roleID] = m.Roles[roleID]
			}
		}

		// Merge optional_profiles (deterministic key order).
		optKeys := make([]string, 0, len(m.OptionalProfiles))
		for k := range m.OptionalProfiles {
			optKeys = append(optKeys, k)
		}
		sort.Strings(optKeys)
		for _, k := range optKeys {
			if _, exists := routing.OptionalProfiles[k]; exists {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate optional_profile %q", ErrInvalidConfig, m.ID, k)
			}
			routing.OptionalProfiles[k] = m.OptionalProfiles[k]
		}

		// Merge model catalog entries (reject duplicate (engine, model) collisions).
		for _, mc := range m.Models {
			key := engineModelKey{engine: mc.Engine, model: mc.Model}
			if seenModels[key] {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate model (%q, %q)", ErrInvalidConfig, m.ID, mc.Engine, mc.Model)
			}
			seenModels[key] = true
			routing.Models = append(routing.Models, cloneModelCatalogEntry(mc))
		}

		// Merge middleware.
		for _, mw := range m.Middleware {
			if mwIDs[mw.ID] {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate middleware id %q", ErrInvalidConfig, m.ID, mw.ID)
			}
			mwIDs[mw.ID] = true
			daemon.Middleware = append(daemon.Middleware, mw)
		}

		// Merge notification webhooks.
		for _, wh := range m.Notifications.Webhooks {
			if whNames[wh.Name] {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate webhook name %q", ErrInvalidConfig, m.ID, wh.Name)
			}
			whNames[wh.Name] = true
			daemon.Notifications.Webhooks = append(daemon.Notifications.Webhooks, wh)
		}

		// Merge scheduled jobs.
		for _, j := range m.ScheduledJobs {
			if jobIDs[j.ID] {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate scheduled_job id %q", ErrInvalidConfig, m.ID, j.ID)
			}
			jobIDs[j.ID] = true
			daemon.ScheduledJobs = append(daemon.ScheduledJobs, j)
		}

		// Merge probe allowlist rules (validate and reject duplicate binary across core/plugins).
		for _, rule := range m.AllowProbeCommands {
			if err := validateProbeBinary(rule.Binary); err != nil {
				return nil, false, fmt.Errorf("%w: plugin %q allow_probe_commands: %v", ErrInvalidConfig, m.ID, err)
			}
			if probeBins[rule.Binary] {
				return nil, false, fmt.Errorf("%w: plugin %q defines duplicate allow_probe_commands binary %q", ErrInvalidConfig, m.ID, rule.Binary)
			}
			probeBins[rule.Binary] = true
			daemon.Approvals.AllowProbeCommands = append(daemon.Approvals.AllowProbeCommands, rule)
		}

		// Merge quota group_map (deterministic key order, duplicate-key rejection).
		if m.QuotaGroupMap != nil {
			pluginDefinedGroupMap = true
		}
		if len(m.QuotaGroupMap) > 0 {
			if daemon.Quota.GroupMap == nil {
				daemon.Quota.GroupMap = make(map[string]string, len(m.QuotaGroupMap))
			}
			gmKeys := make([]string, 0, len(m.QuotaGroupMap))
			for k := range m.QuotaGroupMap {
				gmKeys = append(gmKeys, k)
			}
			sort.Strings(gmKeys)
			for _, k := range gmKeys {
				if _, exists := daemon.Quota.GroupMap[k]; exists {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate quota_group_map key %q", ErrInvalidConfig, m.ID, k)
				}
				daemon.Quota.GroupMap[k] = m.QuotaGroupMap[k]
			}
		}

		// Merge quota bucket_model_globs (deterministic key order, duplicate-key rejection).
		if len(m.QuotaBucketModelGlobs) > 0 {
			if daemon.Quota.BucketModelGlobs == nil {
				daemon.Quota.BucketModelGlobs = make(map[string][]string, len(m.QuotaBucketModelGlobs))
			}
			bgKeys := make([]string, 0, len(m.QuotaBucketModelGlobs))
			for k := range m.QuotaBucketModelGlobs {
				bgKeys = append(bgKeys, k)
			}
			sort.Strings(bgKeys)
			for _, k := range bgKeys {
				if _, exists := daemon.Quota.BucketModelGlobs[k]; exists {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate quota_bucket_model_globs key %q", ErrInvalidConfig, m.ID, k)
				}
				daemon.Quota.BucketModelGlobs[k] = append([]string(nil), m.QuotaBucketModelGlobs[k]...)
			}
		}

		// Merge quota_buckets (deterministic key order, duplicate-key rejection, claimOverride).
		if len(m.QuotaBuckets) > 0 {
			if daemon.Quota.Buckets == nil {
				daemon.Quota.Buckets = make(map[string]QuotaBucketConfig, len(m.QuotaBuckets))
			}
			qbKeys := make([]string, 0, len(m.QuotaBuckets))
			for k := range m.QuotaBuckets {
				qbKeys = append(qbKeys, k)
			}
			sort.Strings(qbKeys)
			for _, k := range qbKeys {
				if err := claimOverride("quota_buckets."+k, m.ID); err != nil {
					return nil, false, err
				}
				if _, exists := daemon.Quota.Buckets[k]; exists {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate quota_buckets key %q", ErrInvalidConfig, m.ID, k)
				}
				daemon.Quota.Buckets[k] = m.QuotaBuckets[k]
			}
		}

		// Merge quota_override (single-owner claimOverride per non-nil subfield).
		if ov := m.QuotaOverride; ov != nil {
			if ov.Mode != nil {
				if err := claimOverride("quota_override.mode", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.Mode = *ov.Mode
			}
			if ov.ProbeCommand != nil {
				if err := claimOverride("quota_override.probe_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.ProbeCommand = append([]string(nil), (*ov.ProbeCommand)...)
			}
			if ov.ProbeTimeoutSec != nil {
				if err := claimOverride("quota_override.probe_timeout_s", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.ProbeTimeoutS = *ov.ProbeTimeoutSec
			}
			if ov.ProbeCacheTTLSec != nil {
				if err := claimOverride("quota_override.probe_cache_ttl_s", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.ProbeCacheTTLS = *ov.ProbeCacheTTLSec
			}
			if ov.MinRemainingRatio != nil {
				if err := claimOverride("quota_override.min_remaining_ratio", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.MinRemainingRatio = *ov.MinRemainingRatio
			}
			if ov.WarnRemainingRatio != nil {
				if err := claimOverride("quota_override.warn_remaining_ratio", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Quota.WarnRemainingRatio = *ov.WarnRemainingRatio
			}
		}

		// Merge swarm_presets (deterministic key order, duplicate-key rejection, claimOverride).
		if len(m.SwarmPresets) > 0 {
			if daemon.Swarm.Presets == nil {
				daemon.Swarm.Presets = make(map[string]SwarmPresetConfig, len(m.SwarmPresets))
			}
			spKeys := make([]string, 0, len(m.SwarmPresets))
			for k := range m.SwarmPresets {
				spKeys = append(spKeys, k)
			}
			sort.Strings(spKeys)
			for _, k := range spKeys {
				if err := claimOverride("swarm_presets."+k, m.ID); err != nil {
					return nil, false, err
				}
				if _, exists := daemon.Swarm.Presets[k]; exists {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate swarm_presets key %q", ErrInvalidConfig, m.ID, k)
				}
				daemon.Swarm.Presets[k] = m.SwarmPresets[k]
			}
		}

		// Merge projects (reject duplicate ID and duplicate Monogram across daemon.Projects + plugins).
		for _, p := range m.Projects {
			if p.ID != "" {
				if projIDs[p.ID] {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate project id %q", ErrInvalidConfig, m.ID, p.ID)
				}
				projIDs[p.ID] = true
			}
			if p.Monogram != "" {
				if projMonos[p.Monogram] {
					return nil, false, fmt.Errorf("%w: plugin %q defines duplicate project monogram %q", ErrInvalidConfig, m.ID, p.Monogram)
				}
				projMonos[p.Monogram] = true
			}
			daemon.Projects = append(daemon.Projects, p)
		}

		// Merge owner_profile_file (single-owner claimOverride).
		if m.OwnerProfileFile != nil {
			if err := claimOverride("owner_profile_file", m.ID); err != nil {
				return nil, false, err
			}
			daemon.OwnerProfileFile = *m.OwnerProfileFile
		}

		// Merge additive deduplicated approvals_deny, cache_prune_dirs, stale_terms, and grandfathered_skills.
		for _, g := range m.ApprovalsDeny {
			if approvalsDenySeen[g] {
				continue
			}
			approvalsDenySeen[g] = true
			daemon.Approvals.DenyGlobs = append(daemon.Approvals.DenyGlobs, g)
		}
		for _, d := range m.CachePruneDirs {
			if cachePruneDirsSeen[d] {
				continue
			}
			cachePruneDirsSeen[d] = true
			daemon.CachePruneDirs = append(daemon.CachePruneDirs, d)
		}
		for _, term := range m.StaleTerms {
			if staleTermsSeen[term] {
				continue
			}
			staleTermsSeen[term] = true
			daemon.StaleTerms = append(daemon.StaleTerms, term)
		}
		for _, skill := range m.GrandfatheredSkills {
			if grandfatheredSeen[skill] {
				continue
			}
			grandfatheredSeen[skill] = true
			daemon.GrandfatheredSkills = append(daemon.GrandfatheredSkills, skill)
		}

		// Merge <pluginDir>/models/*.toml if present.
		modelsDir := filepath.Join(pdir, "models")
		if minfo, merr := os.Stat(modelsDir); merr == nil {
			if !minfo.IsDir() {
				return nil, false, fmt.Errorf("%w: plugin %q models path %s is not a directory", ErrInvalidConfig, m.ID, modelsDir)
			}
			pModels, lerr := loadRawProfilesFromDir(modelsDir)
			if lerr != nil {
				return nil, false, lerr
			}
			*rawProfiles = append(*rawProfiles, pModels...)
		} else if !errors.Is(merr, os.ErrNotExist) {
			return nil, false, fmt.Errorf("%w: plugin %q stat models dir: %v", ErrInvalidConfig, m.ID, merr)
		}

		// Merge overrides with strict cross-plugin conflict detection.
		if ov := m.ExecutionOverride; ov != nil {
			if ov.OffloadBrokerURL != nil {
				if err := claimOverride("execution_override.offload_broker_url", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Execution.OffloadBrokerURL = *ov.OffloadBrokerURL
			}
			if ov.OffloadCommand != nil {
				if err := claimOverride("execution_override.offload_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Execution.OffloadCommand = *ov.OffloadCommand
			}
			if ov.OffloadLeaseTTLSec != nil {
				if err := claimOverride("execution_override.offload_lease_ttl_s", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Execution.OffloadLeaseTTLSec = *ov.OffloadLeaseTTLSec
			}
			if ov.OffloadWoLGraceSec != nil {
				if err := claimOverride("execution_override.offload_wol_grace_s", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Execution.OffloadWoLGraceSec = *ov.OffloadWoLGraceSec
			}
		}

		if ov := m.ShipOverride; ov != nil {
			if ov.Policy != nil {
				if err := claimOverride("ship_override.policy", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Ship.Policy = *ov.Policy
			}
			if ov.PRCommand != nil {
				if err := claimOverride("ship_override.pr_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Ship.PRCommand = append([]string(nil), (*ov.PRCommand)...)
			}
			if ov.MergeCommand != nil {
				if err := claimOverride("ship_override.merge_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Ship.MergeCommand = append([]string(nil), (*ov.MergeCommand)...)
			}
			if ov.PostShipHook != nil {
				if err := claimOverride("ship_override.post_ship_hook", m.ID); err != nil {
					return nil, false, err
				}
				daemon.Ship.PostShipHook = append([]string(nil), (*ov.PostShipHook)...)
			}
		}

		if ov := m.ServerOverride; ov != nil {
			if ov.CompatStatusListen != nil {
				if err := claimOverride("server_override.compat_status_listen", m.ID); err != nil {
					return nil, false, err
				}
				daemon.CompatStatusListen = *ov.CompatStatusListen
			}
			if ov.AuthTokenFile != nil {
				if err := claimOverride("server_override.auth_token_file", m.ID); err != nil {
					return nil, false, err
				}
				daemon.AuthTokenFile = *ov.AuthTokenFile
			}
			if ov.AllowedOrigins != nil {
				if err := claimOverride("server_override.allowed_origins", m.ID); err != nil {
					return nil, false, err
				}
				daemon.AllowedOrigins = append([]string(nil), (*ov.AllowedOrigins)...)
			}
			if ov.ForgejoWebhookSecretFile != nil {
				if err := claimOverride("server_override.forgejo_webhook_secret_file", m.ID); err != nil {
					return nil, false, err
				}
				daemon.ForgejoWebhookSecretFile = *ov.ForgejoWebhookSecretFile
			}
			if ov.ForgejoReproCommand != nil {
				if err := claimOverride("server_override.forgejo_repro_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.ForgejoReproCommand = append([]string(nil), (*ov.ForgejoReproCommand)...)
			}
			if ov.GitHubWebhookSecretFile != nil {
				if err := claimOverride("server_override.github_webhook_secret_file", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitHubWebhookSecretFile = *ov.GitHubWebhookSecretFile
			}
			if ov.GitHubReproEnabled != nil {
				if err := claimOverride("server_override.github_repro_enabled", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitHubReproEnabled = *ov.GitHubReproEnabled
			}
			if ov.GitHubReproCommand != nil {
				if err := claimOverride("server_override.github_repro_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitHubReproCommand = *ov.GitHubReproCommand
			}
			if ov.GitLabWebhookSecretFile != nil {
				if err := claimOverride("server_override.gitlab_webhook_secret_file", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitLabWebhookSecretFile = *ov.GitLabWebhookSecretFile
			}
			if ov.GitLabReproEnabled != nil {
				if err := claimOverride("server_override.gitlab_repro_enabled", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitLabReproEnabled = *ov.GitLabReproEnabled
			}
			if ov.GitLabReproCommand != nil {
				if err := claimOverride("server_override.gitlab_repro_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GitLabReproCommand = *ov.GitLabReproCommand
			}
			if ov.GenericWebhookSecretFile != nil {
				if err := claimOverride("server_override.generic_webhook_secret_file", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GenericWebhookSecretFile = *ov.GenericWebhookSecretFile
			}
			if ov.GenericReproEnabled != nil {
				if err := claimOverride("server_override.generic_repro_enabled", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GenericReproEnabled = *ov.GenericReproEnabled
			}
			if ov.GenericReproCommand != nil {
				if err := claimOverride("server_override.generic_repro_command", m.ID); err != nil {
					return nil, false, err
				}
				daemon.GenericReproCommand = *ov.GenericReproCommand
			}
		}
	}

	return loaded, pluginDefinedGroupMap, nil
}

// ResolveDaemonConfigWithPlugins loads <configDir>/config.toml and merges any discovered
// plugin overrides (from <configDir>/plugins, daemon.plugins_dirs, and extraPluginDirs)
// without requiring engines.toml or routing.toml.
func ResolveDaemonConfigWithPlugins(configDir string, extraPluginDirs []string) (DaemonConfig, error) {
	dcfg, err := LoadDaemonConfig(filepath.Join(configDir, "config.toml"))
	if err != nil {
		return DaemonConfig{}, err
	}
	var engines EnginesConfig
	var routing RoutingConfig
	var rawProfiles []RawModelBehaviorProfile
	if _, _, err := loadAndMergePlugins(configDir, &dcfg, &engines, &routing, &rawProfiles, extraPluginDirs); err != nil {
		return DaemonConfig{}, err
	}
	if err := ValidateDaemonConfig(&dcfg); err != nil {
		return DaemonConfig{}, err
	}
	return dcfg, nil
}
