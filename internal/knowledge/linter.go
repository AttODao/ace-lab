// Package knowledge implements the 3-layer skill/knowledge budget and stale-term linter,
// .ace/facts.md append and 7-day git revert undo, vendor-skills 0444 verification,
// ephemeral trial lane mounting, and Tier 1/Tier 2 session activation tracking.
package knowledge

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
)

const (
	// MaxOwnerProfileTokens caps OWNER_PROFILE.md estimated tokens.
	MaxOwnerProfileTokens = 800
	// MaxAlwaysOnTokens caps total estimated tokens across OWNER_PROFILE.md and all unconditional rules/*.md.
	MaxAlwaysOnTokens = 2400
	// MaxRuleLines caps each rules/*.md file line count.
	MaxRuleLines = 60
	// MaxLayerASkillLines caps each non-grandfathered Layer A SKILL.md line count.
	MaxLayerASkillLines = 150
	// WarnReferenceFileLines triggers a non-blocking warning on a single references/*.md file.
	WarnReferenceFileLines = 400
	// WarnReferenceDirLines triggers a non-blocking warning on total references/*.md lines in one skill.
	WarnReferenceDirLines = 1200
	// FactUndoMaxAgeSec is the 7-day window (exclusive upper bound: < 7 days allowed, >= 7 days rejected).
	FactUndoMaxAgeSec = 7 * 86400
	// FactsFileRelPath is the repository-relative path of the Layer B facts ledger.
	FactsFileRelPath = ".ace/facts.md"
	// FactsHeading is the section under which auto-appended verified facts are placed.
	FactsHeading = "## Verified Facts (Auto-Appended)"
	// GlobalFactsFileName is the filename of the cross-project operational facts ledger inside knowledgeDir.
	GlobalFactsFileName = "facts.md"
	// MaxGlobalFactEntries caps the total number of fact lines in global facts.md.
	MaxGlobalFactEntries = 200
	// MaxGlobalFactsBytes caps the total byte size of global facts.md on disk.
	MaxGlobalFactsBytes = 32 * 1024
	// MaxInjectedFactsBytes caps the tail byte slice injected into session prompts per facts ledger.
	MaxInjectedFactsBytes = 8 * 1024
)

// Sentinel errors returned by knowledge linting, facts undo, and trial mounting.
var (
	ErrKnowledgeBudgetExceeded = errors.New("knowledge: budget exceeded")
	ErrStaleTermFound          = errors.New("knowledge: stale term found")
	ErrSecretMarkerFound       = errors.New("knowledge: secret marker found")
	ErrBrokenMarkdownLink      = errors.New("knowledge: broken relative markdown link")
	ErrTempPathFound           = errors.New("knowledge: persistent /tmp/ path found")
	ErrVendorSkillWritable     = errors.New("knowledge: vendor skill file is writable (must be 0444)")
	ErrFactUndoConflict        = errors.New("knowledge: fact commit revert conflict")
	ErrFactUndoTooOld          = errors.New("knowledge: fact commit is older than 7 days")
	ErrFactUndoScopeViolation  = errors.New("knowledge: commit touches paths outside .ace/facts.md")
	ErrFactUndoNotFound        = errors.New("knowledge: fact entry not found")
	ErrInvalidFactEntry        = errors.New("knowledge: invalid fact entry")
	ErrInvalidTrialInput       = errors.New("knowledge: invalid ephemeral trial input")
	ErrInvalidRuleName         = errors.New("knowledge: invalid rule name")
	ErrConfigManagedRule       = errors.New("knowledge: rule is managed by config dir and cannot be deleted")
	ErrSymlinkRejected         = errors.New("knowledge: symlink rejected")
	ErrEmptyOwnerProfile       = errors.New("knowledge: owner profile content must be non-empty")
	ErrKnowledgeDirUnset       = errors.New("knowledge: knowledge_dir is not configured")
)

// LintWarning records a non-blocking Layer B warning.
type LintWarning struct {
	Path    string `json:"path"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// LintError records a blocking lint failure wrapping a sentinel error.
type LintError struct {
	Path     string `json:"path"`
	Rule     string `json:"rule"`
	Message  string `json:"message"`
	Sentinel error  `json:"-"`
}

func (e LintError) Error() string {
	return fmt.Sprintf("%s [%s]: %s", e.Path, e.Rule, e.Message)
}

func (e LintError) Unwrap() error { return e.Sentinel }

// LintReport aggregates blocking errors and non-blocking warnings from LintKnowledgeDir.
type LintReport struct {
	Errors   []LintError   `json:"errors"`
	Warnings []LintWarning `json:"warnings"`
}

// Err returns nil if there are no blocking errors, otherwise a joined error wrapping all LintErrors.
func (r *LintReport) Err() error {
	if len(r.Errors) == 0 {
		return nil
	}
	errs := make([]error, len(r.Errors))
	for i := range r.Errors {
		errs[i] = r.Errors[i]
	}
	return errors.Join(errs...)
}

// LinterOptions configures stale-term detection and grandfathered Layer A skill baselines.
type LinterOptions struct {
	StaleTerms           []string
	GrandfatheredSkills  map[string]int // skillID -> baseline line count (0 net growth allowed)
	VendorSkillsDir      string         // defaults to <knowledgeDir>/vendor-skills when empty
	OwnerProfileFile     string         // optional plugin-provided fallback OWNER_PROFILE.md path linted when <dir>/OWNER_PROFILE.md is absent or whitespace-only
	Clock                config.Clock   // optional clock for deterministic AppendFact commit timestamps
	RequireCleanWorktree bool           // require clean git repo preflight before unattended fact commits
}

// LinterOptionsFromConfig builds LinterOptions from DaemonConfig.
// Only skill IDs listed in cfg.GrandfatheredSkills are placed in GrandfatheredSkills.
func LinterOptionsFromConfig(cfg *config.DaemonConfig, baselines map[string]int) LinterOptions {
	if cfg == nil {
		return LinterOptions{GrandfatheredSkills: map[string]int{}}
	}
	gf := make(map[string]int, len(cfg.GrandfatheredSkills))
	for _, id := range cfg.GrandfatheredSkills {
		if b, ok := baselines[id]; ok && b > 0 {
			gf[id] = b
		} else {
			gf[id] = MaxLayerASkillLines
		}
	}
	return LinterOptions{
		StaleTerms:          append([]string(nil), cfg.StaleTerms...),
		GrandfatheredSkills: gf,
		VendorSkillsDir:     cfg.VendorSkillsDir,
		OwnerProfileFile:    strings.TrimSpace(cfg.OwnerProfileFile),
	}
}

// CountLines counts editor lines (matching wc -l semantics for newline-terminated files).
func CountLines(content string) int {
	if content == "" {
		return 0
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return len(strings.Split(norm, "\n"))
}

// EstimateTokens estimates token count conservatively for ASCII and CJK/Unicode text.
func EstimateTokens(content string) int {
	if content == "" {
		return 0
	}
	asciiBytes := 0
	nonASCII := 0
	for _, r := range content {
		if r < utf8.RuneSelf {
			asciiBytes++
		} else if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			nonASCII++
		} else {
			asciiBytes += utf8.RuneLen(r)
		}
	}
	return (asciiBytes+3)/4 + nonASCII
}

// LintKnowledgeDir validates Layer A (OWNER_PROFILE.md, rules/*.md, skills/*/SKILL.md),
// Layer B (skills/*/references/*.md warnings only), and Layer C (vendor-skills/** 0444 & secret scan).
func LintKnowledgeDir(knowledgeDir string, opts LinterOptions) (LintReport, error) {
	var report LintReport
	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return report, fmt.Errorf("knowledge: abs %s: %w", knowledgeDir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return report, fmt.Errorf("knowledge: stat %s: %w", absDir, err)
	}
	if !info.IsDir() {
		return report, fmt.Errorf("knowledge: %s is not a directory", absDir)
	}

	ownerTokens, err := lintOwnerProfile(absDir, opts, &report)
	if err != nil {
		return report, err
	}
	if err := lintGlobalFacts(absDir, opts, &report); err != nil {
		return report, err
	}
	unconditionalRuleTokens, err := lintRulesDir(absDir, opts, &report)
	if err != nil {
		return report, err
	}
	if totalAlwaysOn := ownerTokens + unconditionalRuleTokens; totalAlwaysOn > MaxAlwaysOnTokens {
		report.Errors = append(report.Errors, LintError{
			Path:     absDir,
			Rule:     "always_on_tokens",
			Message:  fmt.Sprintf("always-on knowledge (OWNER_PROFILE.md + unconditional rules/*.md) estimates %d tokens, exceeds limit %d (add-means-cut: add paths: frontmatter to scope rules or trim always-on prose)", totalAlwaysOn, MaxAlwaysOnTokens),
			Sentinel: ErrKnowledgeBudgetExceeded,
		})
	}
	if err := lintSkillsAndReferences(absDir, opts, &report); err != nil {
		return report, err
	}
	if err := lintVendorSkillsDir(absDir, opts, &report); err != nil {
		return report, err
	}
	return report, nil
}

func lintOwnerProfile(absDir string, opts LinterOptions, report *LintReport) (int, error) {
	ownerPath := filepath.Join(absDir, "OWNER_PROFILE.md")
	scanRoot := absDir

	readOwnerCandidate := func(path, label string) ([]byte, bool, error) {
		linfo, lerr := os.Lstat(path)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("knowledge: lstat %s: %w", path, lerr)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			report.Errors = append(report.Errors, LintError{
				Path:     path,
				Rule:     "owner_profile_symlink",
				Message:  label + " must be a regular file, not a symlink",
				Sentinel: ErrSymlinkRejected,
			})
			return nil, true, nil
		}
		if !linfo.Mode().IsRegular() {
			report.Errors = append(report.Errors, LintError{
				Path:    path,
				Rule:    "owner_profile_non_regular",
				Message: fmt.Sprintf("%s must be a regular file (got mode %s)", label, linfo.Mode()),
			})
			return nil, true, nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("knowledge: read %s: %w", path, rerr)
		}
		return data, true, nil
	}

	data, exists, err := readOwnerCandidate(ownerPath, "OWNER_PROFILE.md")
	if err != nil {
		return 0, err
	}
	if exists && data == nil {
		// Symlink or non-regular file lint error already recorded.
		return 0, nil
	}
	if !exists || strings.TrimSpace(string(data)) == "" {
		// Missing or whitespace-only <dir>/OWNER_PROFILE.md: fall back to the optional
		// plugin-provided profile (matching loadOwnerProfile precedence), linting it
		// relative to its own directory so relative link/temp-path checks apply.
		fallback := strings.TrimSpace(opts.OwnerProfileFile)
		if fallback == "" {
			if !exists {
				return 0, nil
			}
		} else {
			fbData, fbExists, fbErr := readOwnerCandidate(fallback, "owner_profile_file")
			if fbErr != nil {
				return 0, fbErr
			}
			if fbExists {
				if fbData == nil {
					// Symlink or non-regular file lint error already recorded.
					return 0, nil
				}
				ownerPath = fallback
				scanRoot = filepath.Dir(ownerPath)
				data = fbData
			} else if !exists {
				return 0, nil
			}
		}
	}

	content := string(data)
	tokens := EstimateTokens(content)
	if tokens > MaxOwnerProfileTokens {
		report.Errors = append(report.Errors, LintError{
			Path:     ownerPath,
			Rule:     "owner_profile_tokens",
			Message:  fmt.Sprintf("estimated %d tokens exceeds limit %d", tokens, MaxOwnerProfileTokens),
			Sentinel: ErrKnowledgeBudgetExceeded,
		})
	}
	scanLayerAContent(ownerPath, scanRoot, content, opts, report)
	return tokens, nil
}

func lintGlobalFacts(absDir string, opts LinterOptions, report *LintReport) error {
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	data, rerr := os.ReadFile(factsPath)
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("knowledge: read %s: %w", factsPath, rerr)
	}
	content := string(data)
	scanStaleTerms(factsPath, content, opts.StaleTerms, report)
	scanTempPaths(factsPath, content, report)
	scanSecretMarkers(factsPath, content, report)
	if len(data) > MaxGlobalFactsBytes {
		report.Warnings = append(report.Warnings, LintWarning{
			Path:    factsPath,
			Rule:    "global_facts_large",
			Message: fmt.Sprintf("global %s is %d bytes (> %d warning threshold)", GlobalFactsFileName, len(data), MaxGlobalFactsBytes),
		})
	}
	return nil
}

func lintRulesDir(absDir string, opts LinterOptions, report *LintReport) (int, error) {
	rulesDir := filepath.Join(absDir, "rules")
	if _, rerr := os.Stat(rulesDir); rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("knowledge: stat %s: %w", rulesDir, rerr)
	}
	alwaysOnTokens := 0
	werr := filepath.WalkDir(rulesDir, func(rulePath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		data, err := os.ReadFile(rulePath)
		if err != nil {
			return fmt.Errorf("knowledge: read %s: %w", rulePath, err)
		}
		content := string(data)
		lines := CountLines(content)
		if lines > MaxRuleLines {
			report.Errors = append(report.Errors, LintError{
				Path:     rulePath,
				Rule:     "rule_max_lines",
				Message:  fmt.Sprintf("%d lines exceeds limit %d", lines, MaxRuleLines),
				Sentinel: ErrKnowledgeBudgetExceeded,
			})
		}
		doc := ParseRuleFrontmatter(strings.TrimSuffix(d.Name(), ".md"), content)
		for _, pat := range doc.Paths {
			if gerr := glob.ValidateGlob(pat); gerr != nil {
				report.Errors = append(report.Errors, LintError{
					Path:     rulePath,
					Rule:     "rule_invalid_glob",
					Message:  fmt.Sprintf("invalid paths glob %q: %v", pat, gerr),
					Sentinel: glob.ErrInvalidGlob,
				})
			}
		}
		if len(doc.Paths) == 0 {
			alwaysOnTokens += EstimateTokens(content)
		}
		scanLayerAContent(rulePath, absDir, content, opts, report)
		return nil
	})
	if werr != nil {
		return 0, fmt.Errorf("knowledge: walk rules %s: %w", rulesDir, werr)
	}
	return alwaysOnTokens, nil
}

func lintSkillsAndReferences(absDir string, opts LinterOptions, report *LintReport) error {
	skillsDir := filepath.Join(absDir, "skills")
	entries, rerr := os.ReadDir(skillsDir)
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("knowledge: read dir %s: %w", skillsDir, rerr)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillID := entry.Name()
		skillDir := filepath.Join(skillsDir, skillID)
		skillMD := filepath.Join(skillDir, "SKILL.md")
		if data, err := os.ReadFile(skillMD); err == nil {
			content := string(data)
			lines := CountLines(content)
			limit := MaxLayerASkillLines
			rule := "skill_max_lines"
			baseline, grandfathered := opts.GrandfatheredSkills[skillID]
			if grandfathered {
				rule = "grandfathered_skill_no_growth"
				if baseline > MaxLayerASkillLines {
					limit = baseline
				} else if fmBase, fmOK := parseSkillGrandfatheredBaseline(content); fmOK && fmBase > 0 {
					limit = fmBase
				} else if baseline > 0 {
					limit = baseline
				}
			}
			if lines > limit {
				report.Errors = append(report.Errors, LintError{
					Path:     skillMD,
					Rule:     rule,
					Message:  fmt.Sprintf("skill %q has %d lines, exceeds limit %d", skillID, lines, limit),
					Sentinel: ErrKnowledgeBudgetExceeded,
				})
			}
			if !grandfathered {
				scanSkillTriggerCue(skillMD, skillID, content, report)
			}
			scanLayerASkillContent(skillMD, skillDir, absDir, content, opts, report)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("knowledge: read %s: %w", skillMD, err)
		}

		// Layer B: references/**/*.md (line counts are warning-only; content hygiene checks still block).
		refsDir := filepath.Join(skillDir, "references")
		if _, serr := os.Stat(refsDir); serr == nil {
			totalRefLines := 0
			werr := filepath.WalkDir(refsDir, func(refPath string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
					return nil
				}
				data, err := os.ReadFile(refPath)
				if err != nil {
					return fmt.Errorf("knowledge: read %s: %w", refPath, err)
				}
				content := string(data)
				lines := CountLines(content)
				totalRefLines += lines
				if lines > WarnReferenceFileLines {
					report.Warnings = append(report.Warnings, LintWarning{
						Path:    refPath,
						Rule:    "reference_file_large",
						Message: fmt.Sprintf("reference file has %d lines (> %d warning threshold)", lines, WarnReferenceFileLines),
					})
				}
				scanLayerAContent(refPath, absDir, content, opts, report)
				return nil
			})
			if werr != nil {
				return fmt.Errorf("knowledge: walk refs %s: %w", refsDir, werr)
			}
			if totalRefLines > WarnReferenceDirLines {
				report.Warnings = append(report.Warnings, LintWarning{
					Path:    refsDir,
					Rule:    "reference_dir_large",
					Message: fmt.Sprintf("skill %q references total %d lines (> %d warning threshold)", skillID, totalRefLines, WarnReferenceDirLines),
				})
			}
		} else if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: stat %s: %w", refsDir, serr)
		}
	}
	return nil
}

func lintVendorSkillsDir(absDir string, opts LinterOptions, report *LintReport) error {
	vendorDir := opts.VendorSkillsDir
	if vendorDir == "" {
		vendorDir = filepath.Join(absDir, "vendor-skills")
	}
	vinfo, serr := os.Lstat(vendorDir)
	if serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("knowledge: stat vendor-skills %s: %w", vendorDir, serr)
	}
	if vinfo.Mode()&os.ModeSymlink != 0 || !vinfo.IsDir() {
		report.Errors = append(report.Errors, LintError{
			Path:     vendorDir,
			Rule:     "vendor_skill_non_regular",
			Message:  "vendor-skills root must be a real directory (not a symlink)",
			Sentinel: ErrVendorSkillWritable,
		})
		return nil
	}
	werr := filepath.WalkDir(vendorDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		finfo, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		if finfo.Mode()&os.ModeSymlink != 0 {
			report.Errors = append(report.Errors, LintError{
				Path:     path,
				Rule:     "vendor_skill_non_regular",
				Message:  "symlinks are forbidden inside vendor-skills/",
				Sentinel: ErrVendorSkillWritable,
			})
			return nil
		}
		if finfo.IsDir() {
			return nil
		}
		if !finfo.Mode().IsRegular() {
			report.Errors = append(report.Errors, LintError{
				Path:     path,
				Rule:     "vendor_skill_non_regular",
				Message:  fmt.Sprintf("non-regular entry mode %s is forbidden inside vendor-skills/", finfo.Mode()),
				Sentinel: ErrVendorSkillWritable,
			})
			return nil
		}
		if finfo.Mode().Perm()&0o222 != 0 {
			report.Errors = append(report.Errors, LintError{
				Path:     path,
				Rule:     "vendor_skill_readonly",
				Message:  fmt.Sprintf("file mode %04o has write bit set; must be read-only (0444)", finfo.Mode().Perm()),
				Sentinel: ErrVendorSkillWritable,
			})
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
			scanSecretMarkers(path, string(data), report)
		}
		return nil
	})
	if werr != nil {
		return fmt.Errorf("knowledge: walk vendor-skills %s: %w", vendorDir, werr)
	}
	return nil
}

func parseSkillGrandfatheredBaseline(raw string) (int, bool) {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return 0, false
	}
	rest := norm[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		return 0, false
	}
	for _, line := range strings.Split(rest[:endIdx], "\n") {
		trimmed := strings.TrimSpace(line)
		val, ok := strings.CutPrefix(trimmed, "legacy_grandfathered:")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(val), `"'`))
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}
