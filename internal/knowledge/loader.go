package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/procutil"
)

var (
	factMetaCommentRE = regexp.MustCompile(`<!-- ace-fact:[^>]*-->[ \t]*`)
	ruleNameRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	skillSlugRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

const (
	knowledgeLockFileName         = ".knowledge.lock"
	repositoryFactsHypothesisNote = "Note: Treat past repository observations below as hypotheses to re-verify against current code."
	interactiveLearningDiscipline = "## Operational Learning Discipline\nWhen the user states a standing operational rule, corrects a workflow mistake, establishes a reusable pitfall avoidance, or when adversarial code reviews uncover a durable recurring mistake, record it automatically as a concise single-line entry via MCP ace_fact_append (use scope=\"global\" for cross-project operator rules and workflow habits, scope=\"project\" for repository-specific verified facts, and kind=\"review_lesson\" for durable recurring mistakes found in adversarial code reviews; never record secrets or temporary /tmp paths)."
)

// UnicodeSanitizationWarning records invisible, bidi, tag, or dangerous control
// Unicode detected while loading a knowledge artifact (owner profile, rule, skill,
// macro, or facts).
type UnicodeSanitizationWarning struct {
	Source string                          `json:"source"`
	Path   string                          `json:"path"`
	Action string                          `json:"action"` // "stripped" or "rejected"
	Report procutil.InvisibleUnicodeReport `json:"report"`
}

// LoadedKnowledge holds Tier 0, Tier 1, Global Facts, and Repository Facts loaded for a session.
type LoadedKnowledge struct {
	OwnerProfile       string
	UnconditionalRules []RuleDoc
	PathGatedRules     []RuleDoc
	GlobalFacts        string
	ProjectFacts       string
	UnicodeWarnings    []UnicodeSanitizationWarning
}

// LoadOptions carries optional plugin-provided fallbacks consulted while resolving Tier 0
// knowledge. OwnerProfileFile is an additional OWNER_PROFILE.md candidate that is used after
// <knowledgeDir>/OWNER_PROFILE.md and before <configDir>/OWNER_PROFILE.md, so a plugin-bundled
// owner profile wins over the generic config-dir fallback while a user-edited knowledge-dir copy
// still takes precedence over everything else.
type LoadOptions struct {
	OwnerProfileFile string
}

// pluginOwnerProfileFile returns the first non-empty OwnerProfileFile from opts, or "".
func pluginOwnerProfileFile(opts []LoadOptions) string {
	for _, o := range opts {
		if p := strings.TrimSpace(o.OwnerProfileFile); p != "" {
			return p
		}
	}
	return ""
}

// LoadSessionKnowledge loads Tier 0 OWNER_PROFILE.md (falling back from knowledgeDir to the
// optional plugin OwnerProfileFile and then to configDir), Tier 1 rules/*.md (split into
// UnconditionalRules and PathGatedRules), Global Operational Facts, and repository .ace/facts.md.
// Missing optional files or directories are ignored cleanly.
func LoadSessionKnowledge(knowledgeDir, configDir, worktreePath string, loadOpts ...LoadOptions) (LoadedKnowledge, error) {
	return LoadSessionKnowledgeForProject(knowledgeDir, configDir, worktreePath, "", loadOpts...)
}

// LoadSessionKnowledgeForProject loads Tier 0 OWNER_PROFILE.md, Tier 1 rules/*.md scoped to
// primaryProjectID (skipping rules whose frontmatter project: is non-empty and does not match
// primaryProjectID), Global Operational Facts, and repository .ace/facts.md.
// Loaded artifacts have invisible/bidi/tag/control Unicode stripped (with detection warnings
// recorded in UnicodeWarnings), while untrusted auto-rules containing invisible Unicode are
// rejected fail-closed.
func LoadSessionKnowledgeForProject(knowledgeDir, configDir, worktreePath, primaryProjectID string, loadOpts ...LoadOptions) (LoadedKnowledge, error) {
	var loaded LoadedKnowledge

	owner, ownerWarns, err := loadOwnerProfile(knowledgeDir, configDir, loadOpts...)
	if err != nil {
		return loaded, err
	}
	loaded.OwnerProfile = owner
	loaded.UnicodeWarnings = append(loaded.UnicodeWarnings, ownerWarns...)

	uncond, gated, ruleWarns, err := loadRules(knowledgeDir, configDir, primaryProjectID)
	if err != nil {
		return loaded, err
	}
	loaded.UnconditionalRules = uncond
	loaded.PathGatedRules = gated
	loaded.UnicodeWarnings = append(loaded.UnicodeWarnings, ruleWarns...)

	if strings.TrimSpace(knowledgeDir) != "" {
		globalPath := filepath.Join(knowledgeDir, GlobalFactsFileName)
		rawGlobal, gerr := readOptionalFile(globalPath)
		if gerr != nil {
			return loaded, fmt.Errorf("knowledge: read global facts: %w", gerr)
		}
		if rawGlobal != "" {
			sanitizedGlobal, invRep := procutil.StripInvisibleUnicode(rawGlobal)
			if invRep.Count > 0 {
				loaded.UnicodeWarnings = append(loaded.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "global_facts",
					Path:   globalPath,
					Action: "stripped",
					Report: invRep,
				})
			}
			cleaned := stripFactMetadata(sanitizedGlobal)
			loaded.GlobalFacts = tailCapFacts(cleaned, MaxInjectedFactsBytes)
		}
	}

	if strings.TrimSpace(worktreePath) != "" {
		rawProj, perr := readProjectFactsFile(worktreePath)
		if perr != nil {
			return loaded, fmt.Errorf("knowledge: read project facts: %w", perr)
		}
		if rawProj != "" {
			sanitizedProj, invRep := procutil.StripInvisibleUnicode(rawProj)
			if invRep.Count > 0 {
				loaded.UnicodeWarnings = append(loaded.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "project_facts",
					Path:   filepath.Join(worktreePath, filepath.FromSlash(FactsFileRelPath)),
					Action: "stripped",
					Report: invRep,
				})
			}
			staticProj, gatedFacts := ParsePathGatedFacts(sanitizedProj)
			if len(gatedFacts) > 0 {
				loaded.PathGatedRules = append(loaded.PathGatedRules, gatedFacts...)
			}
			loaded.ProjectFacts = tailCapFacts(staticProj, MaxInjectedFactsBytes)
		}
	}

	return loaded, nil
}

// ParsePathGatedFacts splits markdown fact lines into static facts (headings, plain facts,
// and non-path cues) and path-gated RuleDocs for bullet lines whose [cue: ...] satisfies
// IsPathGatedFactCue. If only headings and blank lines remain after extracting path-gated
// bullets, staticFacts is "".
func ParsePathGatedFacts(raw string) (staticFacts string, gated []RuleDoc) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	staticLines := make([]string, 0, len(lines))
	idx := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") {
			_, meta := ParseStructuredFactLine(trimmed)
			if IsPathGatedFactCue(meta.Cue) {
				idx++
				canonical := strings.TrimSpace(stripFactMetadata(trimmed))
				gated = append(gated, RuleDoc{
					Name:   fmt.Sprintf("fact:%d", idx),
					ItemID: "fact:" + sha256Hex16(canonical),
					Paths:  []string{strings.TrimSpace(meta.Cue)},
					Body:   trimmed,
				})
				continue
			}
		}
		staticLines = append(staticLines, line)
	}
	hasStaticContent := false
	for _, line := range staticLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			hasStaticContent = true
			break
		}
	}
	if !hasStaticContent {
		return "", gated
	}
	return strings.TrimSpace(strings.Join(staticLines, "\n")), gated
}

func sha256Hex16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// BuildKnowledgeStaticPrefix deterministically joins basePrefix, Tier 0 Owner Profile,
// Tier 1 unconditional rules, Global Operational Facts, Repository Verified Facts,
// and (when interactive is true) the standing operational learning discipline.
func BuildKnowledgeStaticPrefix(basePrefix string, loaded LoadedKnowledge, interactive bool) string {
	var sections []string
	if s := strings.TrimSpace(basePrefix); s != "" {
		sections = append(sections, s)
	}
	if s := strings.TrimSpace(loaded.OwnerProfile); s != "" {
		sections = append(sections, "## Owner Profile\n"+s)
	}
	for _, r := range loaded.UnconditionalRules {
		body := strings.TrimSpace(r.Body)
		if body == "" {
			continue
		}
		sections = append(sections, fmt.Sprintf("## Rule: %s\n%s", r.Name, body))
	}
	if s := strings.TrimSpace(loaded.GlobalFacts); s != "" {
		sections = append(sections, "## Global Operational Facts\n"+s)
	}
	if s := strings.TrimSpace(loaded.ProjectFacts); s != "" {
		sections = append(sections, "## Repository Verified Facts\n"+repositoryFactsHypothesisNote+"\n"+s)
	}
	if interactive {
		sections = append(sections, interactiveLearningDiscipline)
	}
	return strings.Join(sections, "\n\n")
}

func parseFrontmatterOrigin(raw string) string {
	front, _, ok := splitYAMLFrontmatter(raw)
	if !ok {
		return ""
	}
	for _, line := range strings.Split(front, "\n") {
		if strings.TrimLeft(line, " \t") != line {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if after, hasOrigin := strings.CutPrefix(trimmed, "origin:"); hasOrigin {
			return strings.ToLower(parseYAMLScalarValue(after))
		}
	}
	return ""
}

func isAutoRuleContent(ruleName, raw, stripped string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ruleName)), "auto-") {
		return true
	}
	if parseFrontmatterOrigin(raw) == "auto" {
		return true
	}
	return stripped != raw && parseFrontmatterOrigin(stripped) == "auto"
}

// SanitizeSkillContent strips invisible, bidi, tag, and dangerous control Unicode from
// loaded skill prose and returns a warning when any runes were removed.
func SanitizeSkillContent(path, content string) (string, *UnicodeSanitizationWarning) {
	stripped, invRep := procutil.StripInvisibleUnicode(content)
	if invRep.Count == 0 {
		return content, nil
	}
	return stripped, &UnicodeSanitizationWarning{
		Source: "skill",
		Path:   path,
		Action: "stripped",
		Report: invRep,
	}
}

// SanitizeSkillMacros strips invisible, bidi, tag, and dangerous control Unicode from
// loaded macro metadata fields and returns detection warnings for any sanitized macro.
func SanitizeSkillMacros(macros []SkillMacroSummary) ([]SkillMacroSummary, []UnicodeSanitizationWarning) {
	if len(macros) == 0 {
		return nil, nil
	}
	out := make([]SkillMacroSummary, len(macros))
	var warns []UnicodeSanitizationWarning
	for i, m := range macros {
		var combined procutil.InvisibleUnicodeReport
		mergeRep := func(r procutil.InvisibleUnicodeReport) {
			combined.Count += r.Count
			combined.ZeroWidth += r.ZeroWidth
			combined.Bidi += r.Bidi
			combined.Tags += r.Tags
			combined.Controls += r.Controls
		}
		name, rn := procutil.StripInvisibleUnicode(m.Name)
		mergeRep(rn)
		desc, rd := procutil.StripInvisibleUnicode(m.Description)
		mergeRep(rd)
		runner, rr := procutil.StripInvisibleUnicode(m.Runner)
		mergeRep(rr)
		origin, ro := procutil.StripInvisibleUnicode(m.Origin)
		mergeRep(ro)
		params, rp := procutil.StripInvisibleUnicode(m.ParamsSummary)
		mergeRep(rp)

		out[i] = SkillMacroSummary{
			Name:          name,
			Description:   desc,
			Runner:        runner,
			ReadOnly:      m.ReadOnly,
			Origin:        origin,
			ParamsSummary: params,
		}
		if combined.Count > 0 {
			cats := make([]string, 0, 4)
			if combined.ZeroWidth > 0 {
				cats = append(cats, "zero_width")
			}
			if combined.Bidi > 0 {
				cats = append(cats, "bidi")
			}
			if combined.Tags > 0 {
				cats = append(cats, "tags")
			}
			if combined.Controls > 0 {
				cats = append(cats, "controls")
			}
			combined.Categories = cats
			warns = append(warns, UnicodeSanitizationWarning{
				Source: "macro",
				Path:   name,
				Action: "stripped",
				Report: combined,
			})
		}
	}
	return out, warns
}

func loadOwnerProfile(knowledgeDir, configDir string, loadOpts ...LoadOptions) (string, []UnicodeSanitizationWarning, error) {
	sanitizeOwner := func(path, raw string) (string, []UnicodeSanitizationWarning) {
		stripped, invRep := procutil.StripInvisibleUnicode(raw)
		if invRep.Count == 0 {
			return strings.TrimSpace(raw), nil
		}
		return strings.TrimSpace(stripped), []UnicodeSanitizationWarning{{
			Source: "owner_profile",
			Path:   path,
			Action: "stripped",
			Report: invRep,
		}}
	}
	if strings.TrimSpace(knowledgeDir) != "" {
		ownerPath := filepath.Join(knowledgeDir, "OWNER_PROFILE.md")
		data, err := readRegularNoSymlinkFile(ownerPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("knowledge: read owner profile: %w", err)
		}
		if s, warns := sanitizeOwner(ownerPath, string(data)); s != "" {
			return s, warns, nil
		}
	}
	if pluginOwner := pluginOwnerProfileFile(loadOpts); pluginOwner != "" {
		data, err := readRegularNoSymlinkFile(pluginOwner)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("knowledge: read plugin owner profile %s: %w", pluginOwner, err)
		}
		if s, warns := sanitizeOwner(pluginOwner, string(data)); s != "" {
			return s, warns, nil
		}
	}
	if strings.TrimSpace(configDir) != "" {
		ownerPath := filepath.Join(configDir, "OWNER_PROFILE.md")
		raw, err := readOptionalFile(ownerPath)
		if err != nil {
			return "", nil, fmt.Errorf("knowledge: read fallback owner profile: %w", err)
		}
		if s, warns := sanitizeOwner(ownerPath, raw); s != "" {
			return s, warns, nil
		}
	}
	return "", nil, nil
}

func loadRules(knowledgeDir, configDir, primaryProjectID string) (unconditional, pathGated []RuleDoc, warnings []UnicodeSanitizationWarning, err error) {
	proj := strings.TrimSpace(primaryProjectID)
	seen := make(map[string]bool)
	loadDir := func(baseDir string) error {
		if strings.TrimSpace(baseDir) == "" {
			return nil
		}
		rulesDir := filepath.Join(baseDir, "rules")
		entries, rerr := os.ReadDir(rulesDir)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("knowledge: read rules dir %s: %w", rulesDir, rerr)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			fullPath := filepath.Join(rulesDir, name)
			data, ferr := os.ReadFile(fullPath)
			if ferr != nil {
				return fmt.Errorf("knowledge: read rule %s: %w", fullPath, ferr)
			}
			ruleName := strings.TrimSuffix(name, ".md")
			raw := string(data)
			stripped, invRep := procutil.StripInvisibleUnicode(raw)
			if invRep.Count > 0 {
				if isAutoRuleContent(ruleName, raw, stripped) {
					// Fail closed for untrusted auto-rules containing invisible/bidi/tag/control Unicode.
					warnings = append(warnings, UnicodeSanitizationWarning{
						Source: "rule",
						Path:   fullPath,
						Action: "rejected",
						Report: invRep,
					})
					continue
				}
				warnings = append(warnings, UnicodeSanitizationWarning{
					Source: "rule",
					Path:   fullPath,
					Action: "stripped",
					Report: invRep,
				})
			}
			doc := ParseRuleFrontmatter(ruleName, stripped)
			doc.ItemID = "rule:" + filepath.ToSlash(name)
			if doc.ProjectID != "" && doc.ProjectID != proj {
				continue
			}
			if len(doc.Paths) == 0 {
				unconditional = append(unconditional, doc)
			} else {
				pathGated = append(pathGated, doc)
			}
		}
		return nil
	}

	if err := loadDir(knowledgeDir); err != nil {
		return nil, nil, nil, err
	}
	if err := loadDir(configDir); err != nil {
		return nil, nil, nil, err
	}
	return unconditional, pathGated, warnings, nil
}

func readOptionalFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// readRegularNoSymlinkFile rejects symlinks and non-regular files (such as FIFOs or directories)
// via os.Lstat before reading path, preserving os.ErrNotExist when path does not exist.
func readRegularNoSymlinkFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("knowledge: %s must be a regular file (got mode %s)", path, info.Mode())
	}
	return os.ReadFile(path)
}

func stripFactMetadata(raw string) string {
	return factMetaCommentRE.ReplaceAllString(raw, "")
}

func tailCapFacts(raw string, maxBytes int) string {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmed := strings.TrimSpace(norm)
	if trimmed == "" || maxBytes <= 0 {
		return ""
	}
	if len(trimmed) <= maxBytes {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	total := 0
	startIdx := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		needed := len(lines[i])
		if startIdx < len(lines) {
			needed++ // newline separator
		}
		if total+needed > maxBytes {
			if startIdx == len(lines) {
				// Single trailing line exceeds maxBytes: keep valid UTF-8 suffix.
				return strings.TrimSpace(procutil.SuffixUTF8Bytes(lines[i], maxBytes))
			}
			break
		}
		total += needed
		startIdx = i
	}
	return strings.TrimSpace(strings.Join(lines[startIdx:], "\n"))
}

// OwnerProfileView describes the effective Tier 0 OWNER_PROFILE.md and its token budget status.
type OwnerProfileView struct {
	Exists          bool   `json:"exists"`
	Content         string `json:"content"`
	EstimatedTokens int    `json:"estimated_tokens"`
	MaxTokens       int    `json:"max_tokens"`
	Source          string `json:"source"`
	Editable        bool   `json:"editable"`
}

// RuleInventoryItem describes a single merged Tier 1 rule file from knowledgeDir or configDir.
type RuleInventoryItem struct {
	Name            string   `json:"name"`
	Paths           []string `json:"paths"`
	Unconditional   bool     `json:"unconditional"`
	Content         string   `json:"content"`
	RawContent      string   `json:"raw_content"`
	LineCount       int      `json:"line_count"`
	EstimatedTokens int      `json:"estimated_tokens"`
	Source          string   `json:"source"`
	Overridden      bool     `json:"overridden"`
	Deletable       bool     `json:"deletable"`
}

// SkillInventoryItem describes a discovered Layer A or Layer C vendor skill.
type SkillInventoryItem struct {
	Name          string `json:"name"`
	Source        string `json:"source"`
	HasTriggerCue bool   `json:"has_trigger_cue"`
	Grandfathered bool   `json:"grandfathered"`
}

// Inventory summarizes OWNER_PROFILE.md, merged rules, discovered skills, and lint findings.
type Inventory struct {
	OwnerProfile    OwnerProfileView             `json:"owner_profile"`
	Rules           []RuleInventoryItem          `json:"rules"`
	Skills          []SkillInventoryItem         `json:"skills"`
	Lint            LintReport                   `json:"lint"`
	UnicodeWarnings []UnicodeSanitizationWarning `json:"unicode_warnings,omitempty"`
}

// ValidateRuleName normalizes and validates a Tier 1 rule identifier.
// It strips an optional trailing ".md", rejects empty names, NUL bytes, path separators,
// "..", and leading ".", and requires ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ without "..".
func ValidateRuleName(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: rule name must be non-empty", ErrInvalidRuleName)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: rule name contains NUL byte", ErrInvalidRuleName)
	}
	if strings.ContainsAny(raw, `/\`) {
		return "", fmt.Errorf("%w: rule name %q must not contain path separators", ErrInvalidRuleName, raw)
	}
	if strings.Contains(raw, "..") {
		return "", fmt.Errorf("%w: rule name %q must not contain '..'", ErrInvalidRuleName, raw)
	}
	if strings.HasPrefix(raw, ".") {
		return "", fmt.Errorf("%w: rule name %q must not start with '.'", ErrInvalidRuleName, raw)
	}
	name := strings.TrimSuffix(raw, ".md")
	if name == "" {
		return "", fmt.Errorf("%w: rule name must be non-empty", ErrInvalidRuleName)
	}
	if strings.Contains(name, "..") || strings.HasPrefix(name, ".") || !ruleNameRE.MatchString(name) {
		return "", fmt.Errorf("%w: rule name %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ without '..'", ErrInvalidRuleName, raw)
	}
	return name, nil
}

// ReadKnowledgeInventory reads effective OWNER_PROFILE.md, merged rules/*.md from knowledgeDir
// and configDir, discovered skills from knowledgeDir and vendorSkillsDir, and lint findings
// for knowledgeDir (when non-empty and present on disk). Owner profile resolution follows the
// <knowledgeDir>/OWNER_PROFILE.md -> LoadOptions.OwnerProfileFile -> <configDir>/OWNER_PROFILE.md
// precedence and reports the winning source as "knowledge_dir", "plugin", or "config_dir".
func ReadKnowledgeInventory(knowledgeDir, configDir, vendorSkillsDir string, opts LinterOptions, loadOpts ...LoadOptions) (Inventory, error) {
	knowDir := strings.TrimSpace(knowledgeDir)
	cfgDir := strings.TrimSpace(configDir)
	pluginOwner := pluginOwnerProfileFile(loadOpts)
	vendorDir := strings.TrimSpace(vendorSkillsDir)
	if vendorDir == "" {
		vendorDir = strings.TrimSpace(opts.VendorSkillsDir)
	}
	if vendorDir == "" && knowDir != "" {
		vendorDir = filepath.Join(knowDir, "vendor-skills")
	}

	inv := Inventory{
		OwnerProfile: OwnerProfileView{
			MaxTokens: MaxOwnerProfileTokens,
			Editable:  knowDir != "",
		},
		Rules:  make([]RuleInventoryItem, 0),
		Skills: make([]SkillInventoryItem, 0),
		Lint: LintReport{
			Errors:   make([]LintError, 0),
			Warnings: make([]LintWarning, 0),
		},
	}

	ownerLoaded := false
	var knowEmptyOwner *string
	if knowDir != "" {
		ownerPath := filepath.Join(knowDir, "OWNER_PROFILE.md")
		data, err := readRegularNoSymlinkFile(ownerPath)
		if err == nil {
			raw, invRep := procutil.StripInvisibleUnicode(string(data))
			if invRep.Count > 0 {
				inv.UnicodeWarnings = append(inv.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "owner_profile",
					Path:   ownerPath,
					Action: "stripped",
					Report: invRep,
				})
			}
			if strings.TrimSpace(raw) != "" {
				inv.OwnerProfile.Exists = true
				inv.OwnerProfile.Content = raw
				inv.OwnerProfile.EstimatedTokens = EstimateTokens(raw)
				inv.OwnerProfile.Source = "knowledge_dir"
				ownerLoaded = true
			} else {
				knowEmptyOwner = &raw
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return Inventory{}, fmt.Errorf("knowledge: read owner profile %s: %w", ownerPath, err)
		}
	}
	if !ownerLoaded && pluginOwner != "" {
		data, err := readRegularNoSymlinkFile(pluginOwner)
		if err == nil {
			raw, invRep := procutil.StripInvisibleUnicode(string(data))
			if invRep.Count > 0 {
				inv.UnicodeWarnings = append(inv.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "owner_profile",
					Path:   pluginOwner,
					Action: "stripped",
					Report: invRep,
				})
			}
			if strings.TrimSpace(raw) != "" {
				inv.OwnerProfile.Exists = true
				inv.OwnerProfile.Content = raw
				inv.OwnerProfile.EstimatedTokens = EstimateTokens(raw)
				inv.OwnerProfile.Source = "plugin"
				ownerLoaded = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return Inventory{}, fmt.Errorf("knowledge: read plugin owner profile %s: %w", pluginOwner, err)
		}
	}
	if !ownerLoaded && cfgDir != "" && !sameDir(knowDir, cfgDir) {
		ownerPath := filepath.Join(cfgDir, "OWNER_PROFILE.md")
		data, err := os.ReadFile(ownerPath)
		if err == nil {
			raw, invRep := procutil.StripInvisibleUnicode(string(data))
			if invRep.Count > 0 {
				inv.UnicodeWarnings = append(inv.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "owner_profile",
					Path:   ownerPath,
					Action: "stripped",
					Report: invRep,
				})
			}
			if strings.TrimSpace(raw) != "" {
				inv.OwnerProfile.Exists = true
				inv.OwnerProfile.Content = raw
				inv.OwnerProfile.EstimatedTokens = EstimateTokens(raw)
				inv.OwnerProfile.Source = "config_dir"
				ownerLoaded = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return Inventory{}, fmt.Errorf("knowledge: read fallback owner profile %s: %w", ownerPath, err)
		}
	}
	if !ownerLoaded && knowEmptyOwner != nil {
		inv.OwnerProfile.Exists = true
		inv.OwnerProfile.Content = *knowEmptyOwner
		inv.OwnerProfile.EstimatedTokens = EstimateTokens(*knowEmptyOwner)
		inv.OwnerProfile.Source = "knowledge_dir"
	}

	knowRules, err := readRulesMap(knowDir)
	if err != nil {
		return Inventory{}, err
	}
	var cfgRules map[string]string
	if cfgDir != "" && !sameDir(knowDir, cfgDir) {
		cfgRules, err = readRulesMap(cfgDir)
		if err != nil {
			return Inventory{}, err
		}
	} else {
		cfgRules = map[string]string{}
	}

	nameSet := make(map[string]bool, len(knowRules)+len(cfgRules))
	for name := range knowRules {
		nameSet[name] = true
	}
	for name := range cfgRules {
		nameSet[name] = true
	}
	ruleNames := make([]string, 0, len(nameSet))
	for name := range nameSet {
		ruleNames = append(ruleNames, name)
	}
	sort.Strings(ruleNames)

	for _, name := range ruleNames {
		raw, inKnow := knowRules[name]
		_, inCfg := cfgRules[name]
		source := "config_dir"
		overridden := false
		deletable := false
		rulePath := filepath.Join(cfgDir, "rules", name+".md")
		if inKnow {
			source = "knowledge_dir"
			overridden = inCfg
			deletable = true
			rulePath = filepath.Join(knowDir, "rules", name+".md")
		} else {
			raw = cfgRules[name]
		}
		stripped, invRep := procutil.StripInvisibleUnicode(raw)
		if invRep.Count > 0 {
			if isAutoRuleContent(name, raw, stripped) {
				inv.UnicodeWarnings = append(inv.UnicodeWarnings, UnicodeSanitizationWarning{
					Source: "rule",
					Path:   rulePath,
					Action: "rejected",
					Report: invRep,
				})
				continue
			}
			inv.UnicodeWarnings = append(inv.UnicodeWarnings, UnicodeSanitizationWarning{
				Source: "rule",
				Path:   rulePath,
				Action: "stripped",
				Report: invRep,
			})
		}
		doc := ParseRuleFrontmatter(name, stripped)
		paths := doc.Paths
		if paths == nil {
			paths = []string{}
		}
		inv.Rules = append(inv.Rules, RuleInventoryItem{
			Name:            name,
			Paths:           paths,
			Unconditional:   len(paths) == 0,
			Content:         doc.Body,
			RawContent:      stripped,
			LineCount:       CountLines(stripped),
			EstimatedTokens: EstimateTokens(stripped),
			Source:          source,
			Overridden:      overridden,
			Deletable:       deletable,
		})
	}

	knowSkillsDir := ""
	if knowDir != "" {
		knowSkillsDir = filepath.Join(knowDir, "skills")
		knowSkills, knowSkillWarns, serr := discoverSkillsInventory(knowSkillsDir, "knowledge", opts.GrandfatheredSkills)
		if serr != nil {
			return Inventory{}, serr
		}
		inv.Skills = append(inv.Skills, knowSkills...)
		inv.UnicodeWarnings = append(inv.UnicodeWarnings, knowSkillWarns...)
	}
	if vendorDir != "" && !sameDir(knowSkillsDir, vendorDir) {
		vendorSkills, vendorSkillWarns, serr := discoverSkillsInventory(vendorDir, "vendor", opts.GrandfatheredSkills)
		if serr != nil {
			return Inventory{}, serr
		}
		inv.Skills = append(inv.Skills, vendorSkills...)
		inv.UnicodeWarnings = append(inv.UnicodeWarnings, vendorSkillWarns...)
	}
	sort.Slice(inv.Skills, func(i, j int) bool {
		if inv.Skills[i].Name != inv.Skills[j].Name {
			return inv.Skills[i].Name < inv.Skills[j].Name
		}
		return inv.Skills[i].Source < inv.Skills[j].Source
	})

	if knowDir != "" {
		info, serr := os.Stat(knowDir)
		if serr == nil {
			if !info.IsDir() {
				return Inventory{}, fmt.Errorf("knowledge: %s is not a directory", knowDir)
			}
			lintOpts := opts
			if pluginOwner != "" {
				lintOpts.OwnerProfileFile = pluginOwner
			}
			rep, lerr := LintKnowledgeDir(knowDir, lintOpts)
			if lerr != nil {
				return Inventory{}, lerr
			}
			if rep.Errors == nil {
				rep.Errors = []LintError{}
			}
			if rep.Warnings == nil {
				rep.Warnings = []LintWarning{}
			}
			inv.Lint = rep
		} else if !errors.Is(serr, os.ErrNotExist) {
			return Inventory{}, fmt.Errorf("knowledge: stat %s: %w", knowDir, serr)
		}
	}

	return inv, nil
}

func readRulesMap(baseDir string) (map[string]string, error) {
	out := make(map[string]string)
	if baseDir == "" {
		return out, nil
	}
	rulesDir := filepath.Join(baseDir, "rules")
	entries, err := os.ReadDir(rulesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("knowledge: read rules dir %s: %w", rulesDir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		fullPath := filepath.Join(rulesDir, entry.Name())
		info, serr := os.Stat(fullPath)
		if serr != nil {
			return nil, fmt.Errorf("knowledge: stat rule %s: %w", fullPath, serr)
		}
		if info.IsDir() {
			continue
		}
		data, rerr := os.ReadFile(fullPath)
		if rerr != nil {
			return nil, fmt.Errorf("knowledge: read rule %s: %w", fullPath, rerr)
		}
		out[strings.TrimSuffix(entry.Name(), ".md")] = string(data)
	}
	return out, nil
}

func discoverSkillsInventory(dir, source string, grandfatheredSkills map[string]int) ([]SkillInventoryItem, []UnicodeSanitizationWarning, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("knowledge: read skills dir %s: %w", dir, err)
	}
	out := make([]SkillInventoryItem, 0, len(entries))
	var warns []UnicodeSanitizationWarning
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillName := entry.Name()
		skillMD := filepath.Join(dir, skillName, "SKILL.md")
		data, rerr := os.ReadFile(skillMD)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("knowledge: read skill %s: %w", skillMD, rerr)
		}
		sanitized, warn := SanitizeSkillContent(skillMD, string(data))
		if warn != nil {
			warns = append(warns, *warn)
		}
		_, grandfathered := grandfatheredSkills[skillName]
		out = append(out, SkillInventoryItem{
			Name:          skillName,
			Source:        source,
			HasTriggerCue: hasSkillTriggerCue(sanitized),
			Grandfathered: grandfathered,
		})
	}
	return out, warns, nil
}

func validateStagedKnowledgeMutation(
	absKnow string,
	knowExists bool,
	configDir string,
	opts LinterOptions,
	loadOpts []LoadOptions,
	mutate func(stageDir string) error,
) (retErr error) {
	stageDir, err := os.MkdirTemp("", "ace-knowledge-stage-*")
	if err != nil {
		return fmt.Errorf("knowledge: create staging dir: %w", err)
	}
	defer func() {
		if rerr := os.RemoveAll(stageDir); rerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("knowledge: remove staging dir: %w", rerr))
		}
	}()

	lintOpts := opts
	if p := pluginOwnerProfileFile(loadOpts); p != "" {
		lintOpts.OwnerProfileFile = p
	}
	pluginOwner := strings.TrimSpace(lintOpts.OwnerProfileFile)

	if knowExists {
		if err := copyDirForStaging(absKnow, stageDir); err != nil {
			return err
		}
	}
	if err := mutate(stageDir); err != nil {
		return err
	}
	if err := copyConfigFallbacksForStaging(stageDir, absKnow, configDir, pluginOwner); err != nil {
		return err
	}

	rep, err := LintKnowledgeDir(stageDir, lintOpts)
	if err != nil {
		return err
	}
	if len(rep.Errors) == 0 {
		return nil
	}
	rewriteStagedLintPaths(&rep, stageDir, absKnow)
	return rep.Err()
}

func copyDirForStaging(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("knowledge: walk %s for staging: %w", srcPath, walkErr)
		}
		rel, err := filepath.Rel(srcDir, srcPath)
		if err != nil {
			return fmt.Errorf("knowledge: rel %s for staging: %w", srcPath, err)
		}
		if rel == "." || rel == knowledgeLockFileName {
			return nil
		}
		dstPath := filepath.Join(dstDir, rel)
		if d.Type()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(srcPath)
			if rerr != nil {
				return fmt.Errorf("knowledge: readlink %s for staging: %w", srcPath, rerr)
			}
			if serr := os.Symlink(target, dstPath); serr != nil {
				return fmt.Errorf("knowledge: symlink %s in staging: %w", dstPath, serr)
			}
			return nil
		}
		if d.IsDir() {
			if merr := os.MkdirAll(dstPath, 0o700); merr != nil {
				return fmt.Errorf("knowledge: mkdir %s in staging: %w", dstPath, merr)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return fmt.Errorf("knowledge: stat %s for staging: %w", srcPath, ierr)
		}
		data, rerr := os.ReadFile(srcPath)
		if rerr != nil {
			return fmt.Errorf("knowledge: read %s for staging: %w", srcPath, rerr)
		}
		if werr := os.WriteFile(dstPath, data, 0o600); werr != nil {
			return fmt.Errorf("knowledge: write %s in staging: %w", dstPath, werr)
		}
		if cerr := os.Chmod(dstPath, info.Mode().Perm()); cerr != nil {
			return fmt.Errorf("knowledge: chmod %s in staging: %w", dstPath, cerr)
		}
		return nil
	})
}

func copyConfigFallbacksForStaging(stageDir, absKnow, configDir, pluginOwner string) error {
	cfgDir := strings.TrimSpace(configDir)
	pluginOwner = strings.TrimSpace(pluginOwner)

	stageOwner := filepath.Join(stageDir, "OWNER_PROFILE.md")
	needOwnerFallback := false
	if linfo, lerr := os.Lstat(stageOwner); lerr != nil {
		if !errors.Is(lerr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: lstat staged owner profile: %w", lerr)
		}
		needOwnerFallback = true
	} else if linfo.Mode()&os.ModeSymlink == 0 && linfo.Mode().IsRegular() {
		existingOwner, err := os.ReadFile(stageOwner)
		if err != nil {
			return fmt.Errorf("knowledge: read staged owner profile: %w", err)
		}
		if strings.TrimSpace(string(existingOwner)) == "" {
			needOwnerFallback = true
		}
	}
	if needOwnerFallback {
		// Precedence: plugin OwnerProfileFile (linted in-place via LinterOptions.OwnerProfileFile
		// so relative links resolve against its own directory) -> <configDir>/OWNER_PROFILE.md.
		pluginOwnerActive := false
		if pluginOwner != "" {
			data, err := readRegularNoSymlinkFile(pluginOwner)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("knowledge: read plugin owner profile %s: %w", pluginOwner, err)
			}
			if err == nil && strings.TrimSpace(string(data)) != "" {
				pluginOwnerActive = true
			}
		}
		if !pluginOwnerActive && cfgDir != "" && !sameDir(absKnow, cfgDir) {
			cfgOwner := filepath.Join(cfgDir, "OWNER_PROFILE.md")
			data, err := os.ReadFile(cfgOwner)
			if err == nil && strings.TrimSpace(string(data)) != "" {
				if werr := writeStageFile(stageOwner, string(data)); werr != nil {
					return werr
				}
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("knowledge: read config owner profile %s: %w", cfgOwner, err)
			}
		}
	}

	if cfgDir == "" || sameDir(absKnow, cfgDir) {
		return nil
	}

	cfgRulesDir := filepath.Join(cfgDir, "rules")
	entries, err := os.ReadDir(cfgRulesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("knowledge: read config rules dir %s: %w", cfgRulesDir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		srcPath := filepath.Join(cfgRulesDir, entry.Name())
		info, serr := os.Stat(srcPath)
		if serr != nil {
			return fmt.Errorf("knowledge: stat config rule %s: %w", srcPath, serr)
		}
		if info.IsDir() {
			continue
		}
		dstPath := filepath.Join(stageDir, "rules", entry.Name())
		if _, lerr := os.Lstat(dstPath); lerr == nil {
			continue
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: lstat staged rule %s: %w", dstPath, lerr)
		}
		data, rerr := os.ReadFile(srcPath)
		if rerr != nil {
			return fmt.Errorf("knowledge: read config rule %s: %w", srcPath, rerr)
		}
		if werr := writeStageFile(dstPath, string(data)); werr != nil {
			return werr
		}
	}
	return nil
}

func writeStageFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("knowledge: mkdir staging parent %s: %w", filepath.Dir(path), err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("knowledge: clear staging file %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("knowledge: write staging file %s: %w", path, err)
	}
	return nil
}

func rewriteStagedLintPaths(report *LintReport, stageDir, absKnow string) {
	absStage, err := filepath.Abs(stageDir)
	if err != nil {
		absStage = filepath.Clean(stageDir)
	}
	for i := range report.Errors {
		p := report.Errors[i].Path
		rel, rerr := filepath.Rel(absStage, p)
		if rerr != nil {
			continue
		}
		if rel == "." {
			report.Errors[i].Path = absKnow
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			report.Errors[i].Path = filepath.Join(absKnow, rel)
		}
	}
}

// WriteOwnerProfile validates content via a full staged LintKnowledgeDir check (enforcing
// OWNER_PROFILE <= 800 tokens, joint always-on <= 2400 tokens across knowledgeDir + non-shadowed
// configDir fallbacks, stale terms, secret markers, /tmp/ paths, and relative links) and
// atomically commits <knowledgeDir>/OWNER_PROFILE.md under .knowledge.lock.
func WriteOwnerProfile(knowledgeDir, configDir, content string, opts LinterOptions, loadOpts ...LoadOptions) error {
	if strings.TrimSpace(knowledgeDir) == "" {
		return ErrKnowledgeDirUnset
	}
	if strings.TrimSpace(content) == "" {
		return ErrEmptyOwnerProfile
	}
	absKnow, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	knowExists, evalRoot, err := verifyKnowledgeDirNotSymlink(absKnow)
	if err != nil {
		return err
	}
	if !knowExists {
		if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
			return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
		}
		_, evalRoot, err = verifyKnowledgeDirNotSymlink(absKnow)
		if err != nil {
			return err
		}
	}
	lockPath := filepath.Join(absKnow, knowledgeLockFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return lerr
	}
	ownerPath := filepath.Join(absKnow, "OWNER_PROFILE.md")
	if _, ferr := verifyChildFileNotSymlink(evalRoot, ownerPath); ferr != nil {
		return ferr
	}

	return gitlock.WithFileLock(context.Background(), lockPath, func() error {
		lockedExists, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if lockedExists {
			if _, ferr := verifyChildFileNotSymlink(lockedRoot, ownerPath); ferr != nil {
				return ferr
			}
		}
		if err := validateStagedKnowledgeMutation(absKnow, lockedExists, configDir, opts, loadOpts, func(stageDir string) error {
			return writeStageFile(filepath.Join(stageDir, "OWNER_PROFILE.md"), content)
		}); err != nil {
			return err
		}
		if !lockedExists {
			if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
				return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
			}
		}
		_, lockedRoot, verr = verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if _, ferr := verifyChildFileNotSymlink(lockedRoot, ownerPath); ferr != nil {
			return ferr
		}
		if werr := procutil.WriteFileAtomic(ownerPath, ".ace-owner-profile-*.tmp", []byte(content), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		return nil
	})
}

// WriteRule validates name and content via a full staged LintKnowledgeDir check, ensures
// <knowledgeDir>/rules/ exists, and atomically commits <knowledgeDir>/rules/<name>.md
// under .knowledge.lock.
func WriteRule(knowledgeDir, configDir, name, content string, opts LinterOptions, loadOpts ...LoadOptions) error {
	if strings.TrimSpace(knowledgeDir) == "" {
		return ErrKnowledgeDirUnset
	}
	cleanName, err := ValidateRuleName(name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(content) == "" {
		return errors.New("knowledge: rule content must be non-empty")
	}
	if stripped, invRep := procutil.StripInvisibleUnicode(content); invRep.Count > 0 && isAutoRuleContent(cleanName, content, stripped) {
		return fmt.Errorf(
			"knowledge: auto-rule %q contains invisible/unsafe Unicode (count=%d, categories=%s)",
			cleanName,
			invRep.Count,
			strings.Join(invRep.Categories, ","),
		)
	}
	absKnow, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	knowExists, evalRoot, err := verifyKnowledgeDirNotSymlink(absKnow)
	if err != nil {
		return err
	}
	if !knowExists {
		if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
			return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
		}
		_, evalRoot, err = verifyKnowledgeDirNotSymlink(absKnow)
		if err != nil {
			return err
		}
	}
	lockPath := filepath.Join(absKnow, knowledgeLockFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return lerr
	}
	rulesDir := filepath.Join(absKnow, "rules")
	rulePath := filepath.Join(rulesDir, cleanName+".md")
	rulesExists, derr := verifyChildDirNotSymlink(evalRoot, rulesDir)
	if derr != nil {
		return derr
	}
	if rulesExists {
		if _, ferr := verifyChildFileNotSymlink(evalRoot, rulePath); ferr != nil {
			return ferr
		}
	}

	return gitlock.WithFileLock(context.Background(), lockPath, func() error {
		lockedExists, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if lockedExists {
			rExists, rerr := verifyChildDirNotSymlink(lockedRoot, rulesDir)
			if rerr != nil {
				return rerr
			}
			if rExists {
				if _, ferr := verifyChildFileNotSymlink(lockedRoot, rulePath); ferr != nil {
					return ferr
				}
			}
		}
		if err := validateStagedKnowledgeMutation(absKnow, lockedExists, configDir, opts, loadOpts, func(stageDir string) error {
			return writeStageFile(filepath.Join(stageDir, "rules", cleanName+".md"), content)
		}); err != nil {
			return err
		}
		if !lockedExists {
			if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
				return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
			}
		}
		_, lockedRoot, verr = verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		rExists, rerr := verifyChildDirNotSymlink(lockedRoot, rulesDir)
		if rerr != nil {
			return rerr
		}
		if !rExists {
			if merr := os.MkdirAll(rulesDir, 0o755); merr != nil {
				return fmt.Errorf("knowledge: mkdir rules dir: %w", merr)
			}
			if _, verr := verifyChildDirNotSymlink(lockedRoot, rulesDir); verr != nil {
				return verr
			}
		}
		if _, ferr := verifyChildFileNotSymlink(lockedRoot, rulePath); ferr != nil {
			return ferr
		}
		if werr := procutil.WriteFileAtomic(rulePath, ".ace-rule-*.tmp", []byte(content), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		return nil
	})
}

// DeleteRule removes <knowledgeDir>/rules/<name>.md under .knowledge.lock after verifying symlink
// safety and running a staged full-directory lint (restoring any <configDir>/rules/<name>.md
// fallback in staging so broken links or budget regressions fail cleanly with 0 disk mutations).
// Returns revertedToConfig=true when a <configDir> fallback rule remains active.
func DeleteRule(knowledgeDir, configDir, name string, opts LinterOptions, loadOpts ...LoadOptions) (revertedToConfig bool, err error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return false, ErrKnowledgeDirUnset
	}
	cleanName, err := ValidateRuleName(name)
	if err != nil {
		return false, err
	}
	absKnow, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return false, fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	knowExists, evalRoot, err := verifyKnowledgeDirNotSymlink(absKnow)
	if err != nil {
		return false, err
	}

	hasConfigFallback := false
	cfgRulePath := ""
	if cfgDir := strings.TrimSpace(configDir); cfgDir != "" && !sameDir(absKnow, cfgDir) {
		cfgRulePath = filepath.Join(cfgDir, "rules", cleanName+".md")
		info, serr := os.Stat(cfgRulePath)
		if serr == nil && !info.IsDir() {
			hasConfigFallback = true
		} else if serr != nil && !errors.Is(serr, os.ErrNotExist) {
			return false, fmt.Errorf("knowledge: stat config rule %s: %w", cfgRulePath, serr)
		}
	}

	missingErr := func() error {
		if hasConfigFallback {
			return fmt.Errorf("%w: %s", ErrConfigManagedRule, cleanName)
		}
		return fmt.Errorf("knowledge: rule %s: %w", cleanName, os.ErrNotExist)
	}

	if !knowExists {
		return false, missingErr()
	}
	lockPath := filepath.Join(absKnow, knowledgeLockFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return false, lerr
	}
	rulesDir := filepath.Join(absKnow, "rules")
	rulesExists, err := verifyChildDirNotSymlink(evalRoot, rulesDir)
	if err != nil {
		return false, err
	}
	if !rulesExists {
		return false, missingErr()
	}
	rulePath := filepath.Join(rulesDir, cleanName+".md")
	ruleExists, err := verifyChildFileNotSymlink(evalRoot, rulePath)
	if err != nil {
		return false, err
	}
	if !ruleExists {
		return false, missingErr()
	}

	if err := gitlock.WithFileLock(context.Background(), lockPath, func() error {
		lockedExists, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if !lockedExists {
			return missingErr()
		}
		rExists, derr := verifyChildDirNotSymlink(lockedRoot, rulesDir)
		if derr != nil {
			return derr
		}
		if !rExists {
			return missingErr()
		}
		fExists, ferr := verifyChildFileNotSymlink(lockedRoot, rulePath)
		if ferr != nil {
			return ferr
		}
		if !fExists {
			return missingErr()
		}

		if err := validateStagedKnowledgeMutation(absKnow, true, configDir, opts, loadOpts, func(stageDir string) error {
			stageRule := filepath.Join(stageDir, "rules", cleanName+".md")
			if rerr := os.Remove(stageRule); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("knowledge: remove staged rule %s: %w", stageRule, rerr)
			}
			if hasConfigFallback {
				cfgData, rerr := os.ReadFile(cfgRulePath)
				if rerr != nil {
					return fmt.Errorf("knowledge: read config fallback rule %s: %w", cfgRulePath, rerr)
				}
				if werr := writeStageFile(stageRule, string(cfgData)); werr != nil {
					return werr
				}
			}
			return nil
		}); err != nil {
			return err
		}

		if _, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow); verr != nil {
			return verr
		} else if _, derr := verifyChildDirNotSymlink(lockedRoot, rulesDir); derr != nil {
			return derr
		} else if _, ferr := verifyChildFileNotSymlink(lockedRoot, rulePath); ferr != nil {
			return ferr
		}

		if rerr := os.Remove(rulePath); rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return missingErr()
			}
			return fmt.Errorf("knowledge: remove rule %s: %w", rulePath, rerr)
		}
		return nil
	}); err != nil {
		return false, err
	}
	return hasConfigFallback, nil
}

func validateSkillSlug(slug string) error {
	if !skillSlugRE.MatchString(slug) {
		return fmt.Errorf("knowledge: invalid skill slug %q (must match ^[a-z0-9][a-z0-9_-]{0,63}$)", slug)
	}
	return nil
}

// WriteSkill validates slug and SKILL.md content (UTF-8, no NUL/shebang/secrets, plus full staged
// LintKnowledgeDir check) and atomically writes <knowledgeDir>/skills/<slug>/SKILL.md under .knowledge.lock.
func WriteSkill(knowledgeDir, slug, content string, loadOpts ...LoadOptions) (string, error) {
	return WriteSkillWithOptions(knowledgeDir, "", slug, content, LinterOptions{}, loadOpts...)
}

// WriteSkillWithOptions validates slug and SKILL.md content (UTF-8, no NUL/shebang/secrets, plus full
// staged LintKnowledgeDir check with configDir fallbacks and opts) and atomically writes
// <knowledgeDir>/skills/<slug>/SKILL.md under .knowledge.lock.
func WriteSkillWithOptions(knowledgeDir, configDir, slug, content string, opts LinterOptions, loadOpts ...LoadOptions) (string, error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return "", ErrKnowledgeDirUnset
	}
	if err := validateSkillSlug(slug); err != nil {
		return "", err
	}
	if strings.TrimSpace(content) == "" {
		return "", errors.New("knowledge: skill content must be non-empty")
	}
	if !utf8.ValidString(content) {
		return "", errors.New("knowledge: skill content is not valid UTF-8")
	}
	if strings.ContainsRune(content, 0) {
		return "", errors.New("knowledge: skill content contains NUL byte")
	}
	if strings.HasPrefix(strings.TrimLeft(strings.TrimPrefix(content, "\xef\xbb\xbf"), " \t\r\n"), "#!") {
		return "", errors.New("knowledge: skill content must be prose, not a shebang script")
	}
	if invRep := procutil.InspectInvisibleUnicode(content); invRep.Count > 0 {
		return "", fmt.Errorf(
			"knowledge: skill %q contains invisible/unsafe Unicode (count=%d, categories=%s)",
			slug,
			invRep.Count,
			strings.Join(invRep.Categories, ","),
		)
	}
	if procutil.ContainsProseSecret(content) {
		return "", fmt.Errorf("%w: skill content matched secret redaction pattern", ErrSecretMarkerFound)
	}

	absKnow, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	knowExists, evalRoot, err := verifyKnowledgeDirNotSymlink(absKnow)
	if err != nil {
		return "", err
	}
	if !knowExists {
		if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
			return "", fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
		}
		_, evalRoot, err = verifyKnowledgeDirNotSymlink(absKnow)
		if err != nil {
			return "", err
		}
	}
	lockPath := filepath.Join(absKnow, knowledgeLockFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return "", lerr
	}
	skillsDir := filepath.Join(absKnow, "skills")
	skillDir := filepath.Join(skillsDir, slug)
	skillMDPath := filepath.Join(skillDir, "SKILL.md")
	skillsExists, derr := verifyChildDirNotSymlink(evalRoot, skillsDir)
	if derr != nil {
		return "", derr
	}
	if skillsExists {
		slugExists, serr := verifyChildDirNotSymlink(evalRoot, skillDir)
		if serr != nil {
			return "", serr
		}
		if slugExists {
			if _, ferr := verifyChildFileNotSymlink(evalRoot, skillMDPath); ferr != nil {
				return "", ferr
			}
		}
	}

	if err := gitlock.WithFileLock(context.Background(), lockPath, func() error {
		lockedExists, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if lockedExists {
			sExists, serr := verifyChildDirNotSymlink(lockedRoot, skillsDir)
			if serr != nil {
				return serr
			}
			if sExists {
				dExists, derr := verifyChildDirNotSymlink(lockedRoot, skillDir)
				if derr != nil {
					return derr
				}
				if dExists {
					if _, ferr := verifyChildFileNotSymlink(lockedRoot, skillMDPath); ferr != nil {
						return ferr
					}
				}
			}
		}
		if err := validateStagedKnowledgeMutation(absKnow, lockedExists, configDir, opts, loadOpts, func(stageDir string) error {
			return writeStageFile(filepath.Join(stageDir, "skills", slug, "SKILL.md"), content)
		}); err != nil {
			return err
		}
		if !lockedExists {
			if merr := os.MkdirAll(absKnow, 0o700); merr != nil {
				return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
			}
		}
		_, lockedRoot, verr = verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		sExists, serr := verifyChildDirNotSymlink(lockedRoot, skillsDir)
		if serr != nil {
			return serr
		}
		if !sExists {
			if merr := os.MkdirAll(skillsDir, 0o755); merr != nil {
				return fmt.Errorf("knowledge: mkdir skills dir: %w", merr)
			}
			if _, verr := verifyChildDirNotSymlink(lockedRoot, skillsDir); verr != nil {
				return verr
			}
		}
		dExists, derr := verifyChildDirNotSymlink(lockedRoot, skillDir)
		if derr != nil {
			return derr
		}
		if !dExists {
			if merr := os.MkdirAll(skillDir, 0o755); merr != nil {
				return fmt.Errorf("knowledge: mkdir skill dir: %w", merr)
			}
			if _, verr := verifyChildDirNotSymlink(lockedRoot, skillDir); verr != nil {
				return verr
			}
		}
		if _, ferr := verifyChildFileNotSymlink(lockedRoot, skillMDPath); ferr != nil {
			return ferr
		}
		if werr := procutil.WriteFileAtomic(skillMDPath, ".ace-skill-*.tmp", []byte(content), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return skillMDPath, nil
}

// DeleteSkill removes <knowledgeDir>/skills/<slug>/ under .knowledge.lock after verifying symlink
// safety and running a staged LintKnowledgeDir check (aborting with 0 disk mutations on broken links).
func DeleteSkill(knowledgeDir, slug string) error {
	return DeleteSkillWithOptions(knowledgeDir, "", slug, LinterOptions{})
}

// DeleteSkillWithOptions removes <knowledgeDir>/skills/<slug>/ under .knowledge.lock after verifying
// symlink safety and running a staged LintKnowledgeDir check with configDir fallbacks and opts
// (aborting with 0 disk mutations on broken links or lint failures).
func DeleteSkillWithOptions(knowledgeDir, configDir, slug string, opts LinterOptions, loadOpts ...LoadOptions) error {
	if strings.TrimSpace(knowledgeDir) == "" {
		return ErrKnowledgeDirUnset
	}
	if err := validateSkillSlug(slug); err != nil {
		return err
	}
	absKnow, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	knowExists, evalRoot, err := verifyKnowledgeDirNotSymlink(absKnow)
	if err != nil {
		return err
	}
	missingErr := func() error {
		return fmt.Errorf("knowledge: skill %s: %w", slug, os.ErrNotExist)
	}
	if !knowExists {
		return missingErr()
	}
	lockPath := filepath.Join(absKnow, knowledgeLockFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return lerr
	}
	skillsDir := filepath.Join(absKnow, "skills")
	skillsExists, err := verifyChildDirNotSymlink(evalRoot, skillsDir)
	if err != nil {
		return err
	}
	if !skillsExists {
		return missingErr()
	}
	skillDir := filepath.Join(skillsDir, slug)
	slugExists, err := verifyChildDirNotSymlink(evalRoot, skillDir)
	if err != nil {
		return err
	}
	if !slugExists {
		return missingErr()
	}
	skillMDPath := filepath.Join(skillDir, "SKILL.md")
	mdExists, err := verifyChildFileNotSymlink(evalRoot, skillMDPath)
	if err != nil {
		return err
	}
	if !mdExists {
		return missingErr()
	}

	return gitlock.WithFileLock(context.Background(), lockPath, func() error {
		lockedExists, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow)
		if verr != nil {
			return verr
		}
		if !lockedExists {
			return missingErr()
		}
		sExists, serr := verifyChildDirNotSymlink(lockedRoot, skillsDir)
		if serr != nil {
			return serr
		}
		if !sExists {
			return missingErr()
		}
		dExists, derr := verifyChildDirNotSymlink(lockedRoot, skillDir)
		if derr != nil {
			return derr
		}
		if !dExists {
			return missingErr()
		}
		fExists, ferr := verifyChildFileNotSymlink(lockedRoot, skillMDPath)
		if ferr != nil {
			return ferr
		}
		if !fExists {
			return missingErr()
		}

		if err := validateStagedKnowledgeMutation(absKnow, true, configDir, opts, loadOpts, func(stageDir string) error {
			return makeTreeWritableAndRemove(filepath.Join(stageDir, "skills", slug))
		}); err != nil {
			return err
		}

		if _, lockedRoot, verr := verifyKnowledgeDirNotSymlink(absKnow); verr != nil {
			return verr
		} else if _, serr := verifyChildDirNotSymlink(lockedRoot, skillsDir); serr != nil {
			return serr
		} else if _, derr := verifyChildDirNotSymlink(lockedRoot, skillDir); derr != nil {
			return derr
		} else if _, ferr := verifyChildFileNotSymlink(lockedRoot, skillMDPath); ferr != nil {
			return ferr
		}

		return makeTreeWritableAndRemove(skillDir)
	})
}
