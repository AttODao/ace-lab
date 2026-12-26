package knowledge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
)

var factMetaCommentRE = regexp.MustCompile(`<!-- ace-fact:[^>]*-->[ \t]*`)

const (
	repositoryFactsHypothesisNote = "Note: Treat past repository observations below as hypotheses to re-verify against current code."
	interactiveLearningDiscipline = "## Operational Learning Discipline\nWhen the user states a standing operational rule, corrects a workflow mistake, establishes a reusable pitfall avoidance, or when adversarial code reviews uncover a durable recurring mistake, record it automatically as a concise single-line entry via MCP ace_fact_append (use scope=\"global\" for cross-project operator rules and workflow habits, scope=\"project\" for repository-specific verified facts, and kind=\"review_lesson\" for durable recurring mistakes found in adversarial code reviews; never record secrets or temporary /tmp paths)."
)

// LoadedKnowledge holds Tier 0, Tier 1, Global Facts, and Repository Facts loaded for a session.
type LoadedKnowledge struct {
	OwnerProfile       string
	UnconditionalRules []RuleDoc
	PathGatedRules     []RuleDoc
	GlobalFacts        string
	ProjectFacts       string
}

// LoadSessionKnowledge loads Tier 0 OWNER_PROFILE.md (falling back from knowledgeDir to configDir),
// Tier 1 rules/*.md (split into UnconditionalRules and PathGatedRules), Global Operational Facts,
// and repository .ace/facts.md. Missing optional files or directories are ignored cleanly.
func LoadSessionKnowledge(knowledgeDir, configDir, worktreePath string) (LoadedKnowledge, error) {
	var loaded LoadedKnowledge

	owner, err := loadOwnerProfile(knowledgeDir, configDir)
	if err != nil {
		return loaded, err
	}
	loaded.OwnerProfile = owner

	uncond, gated, err := loadRules(knowledgeDir, configDir)
	if err != nil {
		return loaded, err
	}
	loaded.UnconditionalRules = uncond
	loaded.PathGatedRules = gated

	if strings.TrimSpace(knowledgeDir) != "" {
		rawGlobal, gerr := readOptionalFile(filepath.Join(knowledgeDir, GlobalFactsFileName))
		if gerr != nil {
			return loaded, fmt.Errorf("knowledge: read global facts: %w", gerr)
		}
		if rawGlobal != "" {
			cleaned := stripFactMetadata(rawGlobal)
			loaded.GlobalFacts = tailCapFacts(cleaned, MaxInjectedFactsBytes)
		}
	}

	if strings.TrimSpace(worktreePath) != "" {
		rawProj, perr := readOptionalFile(filepath.Join(worktreePath, filepath.FromSlash(FactsFileRelPath)))
		if perr != nil {
			return loaded, fmt.Errorf("knowledge: read project facts: %w", perr)
		}
		if rawProj != "" {
			staticProj, gatedFacts := ParsePathGatedFacts(rawProj)
			if len(gatedFacts) > 0 {
				loaded.PathGatedRules = append(loaded.PathGatedRules, gatedFacts...)
			}
			loaded.ProjectFacts = tailCapFacts(staticProj, MaxInjectedFactsBytes)
		}
	}

	return loaded, nil
}

// ParsePathGatedFacts splits markdown fact lines into static facts (headings, plain facts,
// and non-path cues) and path-gated RuleDocs for bullet lines whose [cue: ...] contains '*' or '/'.
// If only headings and blank lines remain after extracting path-gated bullets, staticFacts is "".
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
			if strings.ContainsAny(meta.Cue, "*/") && glob.ValidateGlob(meta.Cue) == nil {
				idx++
				gated = append(gated, RuleDoc{
					Name:  fmt.Sprintf("fact:%d", idx),
					Paths: []string{meta.Cue},
					Body:  trimmed,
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

func loadOwnerProfile(knowledgeDir, configDir string) (string, error) {
	if strings.TrimSpace(knowledgeDir) != "" {
		raw, err := readOptionalFile(filepath.Join(knowledgeDir, "OWNER_PROFILE.md"))
		if err != nil {
			return "", fmt.Errorf("knowledge: read owner profile: %w", err)
		}
		if s := strings.TrimSpace(raw); s != "" {
			return s, nil
		}
	}
	if strings.TrimSpace(configDir) != "" {
		raw, err := readOptionalFile(filepath.Join(configDir, "OWNER_PROFILE.md"))
		if err != nil {
			return "", fmt.Errorf("knowledge: read fallback owner profile: %w", err)
		}
		if s := strings.TrimSpace(raw); s != "" {
			return s, nil
		}
	}
	return "", nil
}

func loadRules(knowledgeDir, configDir string) (unconditional, pathGated []RuleDoc, err error) {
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
			doc := ParseRuleFrontmatter(ruleName, string(data))
			if len(doc.Paths) == 0 {
				unconditional = append(unconditional, doc)
			} else {
				pathGated = append(pathGated, doc)
			}
		}
		return nil
	}

	if err := loadDir(knowledgeDir); err != nil {
		return nil, nil, err
	}
	if err := loadDir(configDir); err != nil {
		return nil, nil, err
	}
	return unconditional, pathGated, nil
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
