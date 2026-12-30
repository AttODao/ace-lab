package config

import (
	"fmt"
	"sort"
	"strings"
)

// resolveBundleWithQuarantine resolves and cross-validates a plugin-merged assembly in
// Fail-Isolated Quarantine mode. Instead of failing the whole bundle when a routing role, optional
// profile, model catalog entry, behavior profile, or auxiliary engine reference cannot resolve, it
// isolates exactly that slot, records the reason under the slot name, and keeps every other enabled
// engine, plugin, and slot working. Structural errors (daemon/engine invariants, malformed
// disallow_models globs, invalid remaining bindings) still fail the load.
func resolveBundleWithQuarantine(a bundleAssembly, quarantined map[string]string) (Bundle, error) {
	if err := ValidateDaemonConfig(&a.daemon); err != nil {
		return Bundle{}, err
	}
	if err := ValidateEnginesConfig(&a.engines); err != nil {
		return Bundle{}, err
	}

	resolved, err := resolveBehaviorProfiles(a.rawProfiles, a.daemon.Middleware, quarantined)
	if err != nil {
		return Bundle{}, err
	}

	engineKnown := func(name string) bool {
		_, ok := a.engines.Engines[name]
		return ok
	}
	profileKnown := func(id string) bool {
		_, ok := resolved[id]
		return ok
	}
	bindingReason := func(scope string, b RoleBinding) string {
		if !engineKnown(b.Engine) {
			return fmt.Sprintf("%s references undefined engine %q (plugin disabled or missing)", scope, b.Engine)
		}
		if !profileKnown(b.BehaviorProfile) {
			return fmt.Sprintf("%s references undefined behavior_profile %q", scope, b.BehaviorProfile)
		}
		return ""
	}

	quarantinedRoles := make(map[RoleID]bool)
	roleKeys := make([]string, 0, len(a.routing.Roles))
	for role := range a.routing.Roles {
		roleKeys = append(roleKeys, string(role))
	}
	sort.Strings(roleKeys)
	for _, rk := range roleKeys {
		roleID := RoleID(rk)
		scope := "roles." + rk
		if reason := bindingReason(scope, a.routing.Roles[roleID]); reason != "" {
			quarantined[scope] = reason
			quarantinedRoles[roleID] = true
			delete(a.routing.Roles, roleID)
		}
	}

	optKeys := make([]string, 0, len(a.routing.OptionalProfiles))
	for name := range a.routing.OptionalProfiles {
		optKeys = append(optKeys, name)
	}
	sort.Strings(optKeys)
	for _, name := range optKeys {
		scope := "optional_profiles." + name
		if reason := bindingReason(scope, a.routing.OptionalProfiles[name]); reason != "" {
			quarantined[scope] = reason
			delete(a.routing.OptionalProfiles, name)
		}
	}

	keptModels := make([]ModelCatalogEntry, 0, len(a.routing.Models))
	for _, m := range a.routing.Models {
		scope := fmt.Sprintf("models.%s/%s", m.Engine, m.Model)
		if !engineKnown(m.Engine) {
			quarantined[scope] = fmt.Sprintf("%s references undefined engine %q (plugin disabled or missing)", scope, m.Engine)
			continue
		}
		prof, ok := resolved[m.BehaviorProfile]
		if !ok {
			quarantined[scope] = fmt.Sprintf("%s references undefined behavior_profile %q", scope, m.BehaviorProfile)
			continue
		}
		if prof.EditStrategy.Mode == "read_only" {
			quarantined[scope] = fmt.Sprintf("%s cannot reference read_only behavior_profile %q", scope, m.BehaviorProfile)
			continue
		}
		keptModels = append(keptModels, m)
	}
	a.routing.Models = keptModels

	if a.daemon.Learning.AdjudicatorEngine != "" && !engineKnown(a.daemon.Learning.AdjudicatorEngine) {
		quarantined["learning.adjudicator_engine"] = fmt.Sprintf("learning.adjudicator_engine references undefined engine %q (plugin disabled or missing)", a.daemon.Learning.AdjudicatorEngine)
		a.daemon.Learning.AdjudicatorEngine = ""
	}

	bucketKeys := make([]string, 0, len(a.daemon.Quota.Buckets))
	for k := range a.daemon.Quota.Buckets {
		bucketKeys = append(bucketKeys, k)
	}
	sort.Strings(bucketKeys)
	for _, k := range bucketKeys {
		bucket := a.daemon.Quota.Buckets[k]
		if bucket.FallbackEngine == "" || engineKnown(bucket.FallbackEngine) {
			continue
		}
		scope := "quota.buckets." + k + ".fallback_engine"
		quarantined[scope] = fmt.Sprintf("%s references undefined engine %q (plugin disabled or missing)", scope, bucket.FallbackEngine)
		bucket.FallbackEngine = ""
		a.daemon.Quota.Buckets[k] = bucket
	}

	presetKeys := make([]string, 0, len(a.daemon.Swarm.Presets))
	for name := range a.daemon.Swarm.Presets {
		presetKeys = append(presetKeys, name)
	}
	sort.Strings(presetKeys)
	for _, name := range presetKeys {
		preset := a.daemon.Swarm.Presets[name]
		reason := swarmPresetUnresolvedReason(name, preset, engineKnown, profileKnown)
		if reason == "" {
			continue
		}
		quarantined["swarm.presets."+name] = reason
		delete(a.daemon.Swarm.Presets, name)
	}

	if err := validateRoutingStandalone(&a.routing, quarantinedRoles); err != nil {
		return Bundle{}, err
	}
	if err := validateLearningConfig(a.daemon.Learning); err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", a.cfgPath, err)
	}
	if err := validateLearningBundleRefs(a.daemon.Learning, a.engines, a.routing); err != nil {
		return Bundle{}, fmt.Errorf("%s: %w", a.cfgPath, err)
	}
	if err := validateQuotaBucketBundleRefs(a.daemon.Quota, a.engines, a.routing); err != nil {
		return Bundle{}, err
	}
	if err := validateSwarmBundleRefs(a.daemon.Swarm, a.engines, a.routing, resolved); err != nil {
		return Bundle{}, err
	}
	return a.bundle(resolved, quarantined), nil
}

// swarmPresetUnresolvedReason reports the first member reference in preset that cannot resolve.
func swarmPresetUnresolvedReason(
	name string,
	preset SwarmPresetConfig,
	engineKnown func(string) bool,
	profileKnown func(string) bool,
) string {
	scope := "swarm.presets." + name
	check := func(memberScope string, m SwarmMemberTemplate) string {
		if m.Engine != "" && !engineKnown(m.Engine) {
			return fmt.Sprintf("%s.engine references undefined engine %q (plugin disabled or missing)", memberScope, m.Engine)
		}
		if m.BehaviorProfile != "" && !profileKnown(m.BehaviorProfile) {
			return fmt.Sprintf("%s.behavior_profile references undefined behavior_profile %q", memberScope, m.BehaviorProfile)
		}
		return ""
	}
	if preset.Anchor != nil {
		if reason := check(scope+".anchor", *preset.Anchor); reason != "" {
			return reason
		}
	}
	for i, lens := range preset.Lenses {
		if reason := check(fmt.Sprintf("%s.lenses[%d]", scope, i), lens); reason != "" {
			return reason
		}
	}
	return ""
}

// quarantineDiagnostic renders the operator-facing boot diagnostic for a quarantined bundle: the
// original strict-load failure followed by every isolated slot, in deterministic order.
func quarantineDiagnostic(strictErr error, quarantined map[string]string) string {
	slots := make([]string, 0, len(quarantined))
	for slot := range quarantined {
		slots = append(slots, slot)
	}
	sort.Strings(slots)
	var b strings.Builder
	b.WriteString("plugin boot quarantine: ")
	if strictErr != nil {
		b.WriteString(strictErr.Error())
	} else {
		b.WriteString("strict load failed")
	}
	if len(slots) == 0 {
		b.WriteString(" (no slot quarantined)")
		return b.String()
	}
	b.WriteString("; quarantined slots: ")
	for i, slot := range slots {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(slot)
	}
	return b.String()
}
