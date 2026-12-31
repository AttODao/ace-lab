package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/glob"
)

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
		for _, eg := range vc.ExcludeGlobs {
			if err := glob.ValidateGlob(eg); err != nil {
				return fmt.Errorf("%w: visual_checks[%d].exclude_globs %q: %v", ErrInvalidConfig, i, eg, err)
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
		switch vc.ZeroDiffPolicy {
		case "", ZeroDiffPolicyRequireDiff, ZeroDiffPolicyAllowIfB2Passes:
		default:
			return fmt.Errorf("%w: visual_checks[%d].zero_diff_policy %q invalid", ErrInvalidConfig, i, vc.ZeroDiffPolicy)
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

func validateLockClass(lc string) bool {
	if lc == "light" || lc == "heavy" {
		return true
	}
	rest, ok := strings.CutPrefix(lc, "device:")
	return ok && strings.TrimSpace(rest) != ""
}

func validateViewport(vp string) error {
	parts := strings.Split(vp, "x")
	if len(parts) != 2 {
		return fmt.Errorf("invalid viewport %q (want <W>x<H>)", vp)
	}
	w, werr := strconv.Atoi(parts[0])
	h, herr := strconv.Atoi(parts[1])
	if werr != nil || herr != nil || w <= 0 || h <= 0 || strconv.Itoa(w) != parts[0] || strconv.Itoa(h) != parts[1] {
		return fmt.Errorf("invalid viewport %q (dimensions must be positive integers)", vp)
	}
	return nil
}
