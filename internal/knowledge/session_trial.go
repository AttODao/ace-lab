package knowledge

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// MountTrialSkill extracts only the prose SKILL.md from srcDir (never copying scripts or hooks),
// scans it for secret markers, writes it with mode 0444 under <runtimeDir>/ephemeral/<sessionID>/<skillName>/SKILL.md,
// and returns the mounted path.
func MountTrialSkill(runtimeDir, sessionID, skillName, srcDir string) (string, error) {
	if err := validateTrialSegment("runtimeDir", runtimeDir, true); err != nil {
		return "", err
	}
	if err := validateTrialSegment("sessionID", sessionID, false); err != nil {
		return "", err
	}
	if err := validateTrialSegment("skillName", skillName, false); err != nil {
		return "", err
	}
	srcSkillMD := filepath.Join(srcDir, "SKILL.md")
	linfo, err := os.Lstat(srcSkillMD)
	if err != nil {
		return "", fmt.Errorf("%w: stat SKILL.md: %v", ErrInvalidTrialInput, err)
	}
	if !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: SKILL.md must be a regular file", ErrInvalidTrialInput)
	}
	data, err := os.ReadFile(srcSkillMD)
	if err != nil {
		return "", fmt.Errorf("knowledge: read trial SKILL.md: %w", err)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%w: trial SKILL.md is not valid UTF-8", ErrInvalidTrialInput)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: trial SKILL.md contains NUL byte", ErrInvalidTrialInput)
	}
	if strings.HasPrefix(strings.TrimLeft(strings.TrimPrefix(string(data), "\xef\xbb\xbf"), " \t\r\n"), "#!") {
		return "", fmt.Errorf("%w: trial SKILL.md must be prose, not a shebang script", ErrInvalidTrialInput)
	}
	var report LintReport
	scanSecretMarkers(srcSkillMD, string(data), &report)
	if err := report.Err(); err != nil {
		return "", err
	}

	destDir := filepath.Join(runtimeDir, "ephemeral", sessionID, skillName)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", fmt.Errorf("knowledge: mkdir ephemeral trial dir: %w", err)
	}
	destFile := filepath.Join(destDir, "SKILL.md")
	if err := procutil.WriteFileAtomic(destFile, ".ace-trial-*.tmp", data, 0o444); err != nil {
		return "", fmt.Errorf("knowledge: %w", err)
	}
	return destFile, nil
}

// CleanupTrialSkills removes <runtimeDir>/ephemeral/<sessionID>/ completely.
func CleanupTrialSkills(runtimeDir, sessionID string) error {
	if err := validateTrialSegment("runtimeDir", runtimeDir, true); err != nil {
		return err
	}
	if err := validateTrialSegment("sessionID", sessionID, false); err != nil {
		return err
	}
	sessionDir := filepath.Join(runtimeDir, "ephemeral", sessionID)
	if err := os.RemoveAll(sessionDir); err != nil {
		return fmt.Errorf("knowledge: cleanup ephemeral trial dir: %w", err)
	}
	return nil
}

func validateTrialSegment(field, val string, allowSlash bool) error {
	if strings.TrimSpace(val) == "" || strings.ContainsRune(val, 0) {
		return fmt.Errorf("%w: %s is empty or contains NUL", ErrInvalidTrialInput, field)
	}
	if !allowSlash {
		if val == "." || val == ".." || strings.ContainsAny(val, `/\`) {
			return fmt.Errorf("%w: %s %q contains invalid path separator or traversal", ErrInvalidTrialInput, field, val)
		}
	}
	return nil
}

// RuleDoc represents a Tier 1 rule file optionally gated by paths: globstar patterns.
type RuleDoc struct {
	Name  string
	Paths []string
	Body  string
}

// ParseRuleFrontmatter extracts optional frontmatter "paths:" entries (inline array or YAML list)
// and returns the remaining markdown body.
func ParseRuleFrontmatter(name, raw string) RuleDoc {
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return RuleDoc{Name: name, Body: raw}
	}
	rest := norm[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		return RuleDoc{Name: name, Body: raw}
	}
	front := rest[:endIdx]
	body := rest[endIdx+len("\n---\n"):]
	var paths []string
	inPaths := false
	for _, line := range strings.Split(front, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if after, ok := strings.CutPrefix(trimmed, "paths:"); ok {
			val := strings.TrimSpace(after)
			if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
				inner := strings.TrimSpace(val[1 : len(val)-1])
				if inner != "" {
					for _, part := range strings.Split(inner, ",") {
						p := strings.Trim(strings.TrimSpace(part), `"'`)
						if p != "" {
							paths = append(paths, p)
						}
					}
				}
				inPaths = false
			} else if val != "" {
				p := strings.Trim(val, `"'`)
				if p != "" {
					paths = append(paths, p)
				}
				inPaths = false
			} else {
				inPaths = true
			}
			continue
		}
		if inPaths && strings.HasPrefix(trimmed, "- ") {
			p := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "- ")), `"'`)
			if p != "" {
				paths = append(paths, p)
			}
			continue
		}
		inPaths = false
	}
	return RuleDoc{Name: name, Paths: paths, Body: body}
}

// SessionKnowledgeTracker enforces once-per-session Tier 1 paths: rule injection
// and max_active_skills limits for Tier 2 skills.
type SessionKnowledgeTracker struct {
	mu              sync.Mutex
	rules           []RuleDoc
	firedRules      map[string]bool
	activeSkills    map[string]bool
	maxActiveSkills int
}

// NewSessionKnowledgeTracker initializes tracking for Tier 1 path-gated rules and Tier 2 skills.
func NewSessionKnowledgeTracker(rules []RuleDoc, maxActiveSkills int) *SessionKnowledgeTracker {
	return &SessionKnowledgeTracker{
		rules:           append([]RuleDoc(nil), rules...),
		firedRules:      make(map[string]bool),
		activeSkills:    make(map[string]bool),
		maxActiveSkills: maxActiveSkills,
	}
}

// MatchNewRules evaluates touchedPaths against path-gated rules and returns only rules
// that have not yet fired in this session, marking them fired.
func (t *SessionKnowledgeTracker) MatchNewRules(touchedPaths []string) ([]RuleDoc, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var newlyFired []RuleDoc
	for _, r := range t.rules {
		if t.firedRules[r.Name] || len(r.Paths) == 0 {
			continue
		}
		matched := false
		for _, pat := range r.Paths {
			for _, tp := range touchedPaths {
				ok, err := glob.MatchGlobstar(pat, tp)
				if err != nil {
					return nil, err
				}
				if ok {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if matched {
			t.firedRules[r.Name] = true
			newlyFired = append(newlyFired, r)
		}
	}
	return newlyFired, nil
}

// FormatRuleStateDelta formats newly fired Tier 1 rules as an append-only <system-state-delta> block.
func FormatRuleStateDelta(rules []RuleDoc) string {
	if len(rules) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<system-state-delta>\n")
	for _, r := range rules {
		fmt.Fprintf(&b, "## Rule: %s\n%s\n", r.Name, strings.TrimSpace(r.Body))
	}
	b.WriteString("</system-state-delta>")
	return b.String()
}

// ActivateSkill activates a Tier 2 skill if within max_active_skills (idempotent if already active).
func (t *SessionKnowledgeTracker) ActivateSkill(skillID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.activeSkills[skillID] {
		return nil
	}
	if t.maxActiveSkills > 0 && len(t.activeSkills) >= t.maxActiveSkills {
		return fmt.Errorf("%w: cannot activate %q (active %d >= max_active_skills %d)",
			ErrKnowledgeBudgetExceeded, skillID, len(t.activeSkills), t.maxActiveSkills)
	}
	t.activeSkills[skillID] = true
	return nil
}
