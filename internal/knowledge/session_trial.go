package knowledge

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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
	if err := validateStagedSkillProse(srcSkillMD, data); err != nil {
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

// RuleDoc represents a Tier 1 rule file optionally gated by paths: globstar patterns
// and optionally scoped to a single project via project: frontmatter.
type RuleDoc struct {
	Name      string
	ItemID    string
	ProjectID string
	Paths     []string
	Body      string
}

// ParseRuleFrontmatter extracts optional frontmatter "paths:" entries (inline array or YAML list)
// and optional "project:" scope, returning the remaining markdown body.
func ParseRuleFrontmatter(name, raw string) RuleDoc {
	front, body, ok := splitYAMLFrontmatter(raw)
	if !ok {
		return RuleDoc{Name: name, Body: raw}
	}
	var paths []string
	var projectID string
	inPaths := false
	for _, line := range strings.Split(front, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		isTopLevel := strings.TrimLeft(line, " \t") == line
		if isTopLevel {
			if after, hasPaths := strings.CutPrefix(trimmed, "paths:"); hasPaths {
				val := strings.TrimSpace(after)
				if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					inner := strings.TrimSpace(val[1 : len(val)-1])
					if inner != "" {
						for _, part := range strings.Split(inner, ",") {
							p := parseYAMLScalarValue(part)
							if p != "" {
								paths = append(paths, p)
							}
						}
					}
					inPaths = false
				} else if val != "" {
					p := parseYAMLScalarValue(val)
					if p != "" {
						paths = append(paths, p)
					}
					inPaths = false
				} else {
					inPaths = true
				}
				continue
			}
			if after, hasProj := strings.CutPrefix(trimmed, "project:"); hasProj {
				projectID = parseYAMLScalarValue(after)
				inPaths = false
				continue
			}
		}
		if inPaths && strings.HasPrefix(trimmed, "- ") {
			p := parseYAMLScalarValue(strings.TrimPrefix(trimmed, "- "))
			if p != "" {
				paths = append(paths, p)
			}
			continue
		}
		inPaths = false
	}
	return RuleDoc{Name: name, ProjectID: projectID, Paths: paths, Body: body}
}

func parseYAMLScalarValue(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	if val[0] == '"' || val[0] == '\'' {
		quote := val[0]
		if end := strings.IndexByte(val[1:], quote); end >= 0 {
			return strings.TrimSpace(val[1 : 1+end])
		}
		return strings.TrimSpace(strings.Trim(val, string(quote)))
	}
	if idx := strings.Index(val, " #"); idx >= 0 {
		val = strings.TrimSpace(val[:idx])
	}
	if val == "null" || val == "~" {
		return ""
	}
	return val
}

func parseSkillFrontmatterProject(raw string) string {
	front, _, ok := splitYAMLFrontmatter(raw)
	if !ok {
		return ""
	}
	for _, line := range strings.Split(front, "\n") {
		if strings.TrimLeft(line, " \t") != line {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if after, hasProj := strings.CutPrefix(trimmed, "project:"); hasProj {
			return parseYAMLScalarValue(after)
		}
	}
	return ""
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
		ruleKey := r.ItemID
		if ruleKey == "" {
			ruleKey = r.Name
		}
		if t.firedRules[ruleKey] || len(r.Paths) == 0 {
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
			t.firedRules[ruleKey] = true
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

// SkillMacroSummary describes an active tool macro for synthesis into the
// staged ace-macros/SKILL.md catalog mounted in a driver's isolated skills directory.
type SkillMacroSummary struct {
	Name          string
	Description   string
	Runner        string
	ReadOnly      bool
	Origin        string
	ParamsSummary string
}

type stagedSkillBundle struct {
	skillMD []byte
	refs    map[string][]byte
}

// StageDriverSkillsDir cleanly recreates skillsMountDir with read-only (0444 files, 0555 dirs)
// valid prose skills collected from vendorSkillsDir and <knowledgeDir>/skills/ matching
// primaryProjectID (empty project: matches all projects). It copies ONLY regular UTF-8 SKILL.md
// and optional references/*.md files (rejecting symlinks, NUL bytes, #! shebangs, and likely
// secret matches via procutil.ContainsProseSecret and secret markers, while ignoring scripts/
// and .agents/). When len(macros) > 0, it synthesizes <skillsMountDir>/ace-macros/SKILL.md.
// Returns the sorted list of staged skill slugs.
func StageDriverSkillsDir(skillsMountDir, knowledgeDir, vendorSkillsDir, primaryProjectID string, macros []SkillMacroSummary) ([]string, error) {
	slugs, _, err := stageDriverSkillsDirInternal(skillsMountDir, knowledgeDir, vendorSkillsDir, primaryProjectID, macros, false)
	return slugs, err
}

// StageDriverSkillsDirBestEffort stages all valid read-only skills and ace-macros/SKILL.md
// into skillsMountDir, isolating per-skill validation failures as returned warnings so one
// malformed legacy skill cannot block staging of healthy skills or session startup.
func StageDriverSkillsDirBestEffort(skillsMountDir, knowledgeDir, vendorSkillsDir, primaryProjectID string, macros []SkillMacroSummary) ([]string, []error, error) {
	return stageDriverSkillsDirInternal(skillsMountDir, knowledgeDir, vendorSkillsDir, primaryProjectID, macros, true)
}

func stageDriverSkillsDirInternal(skillsMountDir, knowledgeDir, vendorSkillsDir, primaryProjectID string, macros []SkillMacroSummary, bestEffort bool) ([]string, []error, error) {
	if err := validateTrialSegment("skillsMountDir", skillsMountDir, true); err != nil {
		return nil, nil, err
	}
	absMount, err := filepath.Abs(skillsMountDir)
	if err != nil {
		return nil, nil, fmt.Errorf("knowledge: abs skills mount dir: %w", err)
	}
	if info, lerr := os.Lstat(absMount); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("%w: skills mount dir %s is a symlink", ErrSymlinkRejected, absMount)
		}
		if !info.IsDir() {
			return nil, nil, fmt.Errorf("%w: skills mount path %s is not a directory", ErrInvalidTrialInput, absMount)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("knowledge: lstat skills mount dir %s: %w", absMount, lerr)
	}

	proj := strings.TrimSpace(primaryProjectID)
	candidates := make(map[string]stagedSkillBundle)
	var warnings []error

	vendorDir := strings.TrimSpace(vendorSkillsDir)
	knowSkillsDir := ""
	if kdir := strings.TrimSpace(knowledgeDir); kdir != "" {
		knowSkillsDir = filepath.Join(kdir, "skills")
	}

	if vendorDir != "" {
		w, cerr := collectSkillsForStaging(vendorDir, proj, candidates, bestEffort)
		warnings = append(warnings, w...)
		if cerr != nil {
			if rerr := makeTreeWritableAndRemove(absMount); rerr != nil {
				cerr = errors.Join(cerr, rerr)
			}
			return nil, warnings, cerr
		}
	}
	if knowSkillsDir != "" && !sameDir(vendorDir, knowSkillsDir) {
		w, cerr := collectSkillsForStaging(knowSkillsDir, proj, candidates, bestEffort)
		warnings = append(warnings, w...)
		if cerr != nil {
			if rerr := makeTreeWritableAndRemove(absMount); rerr != nil {
				cerr = errors.Join(cerr, rerr)
			}
			return nil, warnings, cerr
		}
	}
	if len(macros) > 0 {
		candidates["ace-macros"] = stagedSkillBundle{
			skillMD: []byte(renderMacroCatalogSkill(macros)),
		}
	}

	if err := makeTreeWritableAndRemove(absMount); err != nil {
		return nil, warnings, err
	}
	if err := os.MkdirAll(absMount, 0o755); err != nil {
		return nil, warnings, fmt.Errorf("knowledge: mkdir skills mount dir %s: %w", absMount, err)
	}

	slugs := make([]string, 0, len(candidates))
	for slug := range candidates {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	for _, slug := range slugs {
		bundle := candidates[slug]
		dstSkillDir := filepath.Join(absMount, slug)
		if err := os.MkdirAll(dstSkillDir, 0o755); err != nil {
			return nil, warnings, fmt.Errorf("knowledge: mkdir staged skill dir %s: %w", dstSkillDir, err)
		}
		dstSkillMD := filepath.Join(dstSkillDir, "SKILL.md")
		if err := writeReadOnlyStagedFile(dstSkillMD, bundle.skillMD); err != nil {
			return nil, warnings, err
		}
		if len(bundle.refs) > 0 {
			refKeys := make([]string, 0, len(bundle.refs))
			for rel := range bundle.refs {
				refKeys = append(refKeys, rel)
			}
			sort.Strings(refKeys)
			for _, rel := range refKeys {
				dstRef := filepath.Join(dstSkillDir, "references", filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dstRef), 0o755); err != nil {
					return nil, warnings, fmt.Errorf("knowledge: mkdir staged references dir %s: %w", filepath.Dir(dstRef), err)
				}
				if err := writeReadOnlyStagedFile(dstRef, bundle.refs[rel]); err != nil {
					return nil, warnings, err
				}
			}
		}
	}

	if err := chmodDirsBottomUp(absMount, 0o555); err != nil {
		return nil, warnings, err
	}
	return slugs, warnings, nil
}

func collectSkillsForStaging(rootDir, primaryProjectID string, out map[string]stagedSkillBundle, bestEffort bool) ([]error, error) {
	rinfo, lerr := os.Lstat(rootDir)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge: lstat skills dir %s: %w", rootDir, lerr)
	}
	if rinfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: skills dir %s is a symlink", ErrSymlinkRejected, rootDir)
	}
	if !rinfo.IsDir() {
		return nil, fmt.Errorf("%w: skills path %s is not a directory", ErrInvalidTrialInput, rootDir)
	}

	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, fmt.Errorf("knowledge: read skills dir %s: %w", rootDir, err)
	}
	var warnings []error
	handleSkillErr := func(serr error) error {
		if bestEffort {
			warnings = append(warnings, serr)
			return nil
		}
		return serr
	}
	for _, entry := range entries {
		slug := entry.Name()
		if slug == "scripts" || slug == ".agents" {
			continue
		}
		skillDir := filepath.Join(rootDir, slug)
		info, serr := os.Lstat(skillDir)
		if serr != nil {
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("knowledge: lstat skill dir %s: %w", skillDir, serr)); herr != nil {
				return warnings, herr
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("%w: skill entry %s is a symlink", ErrSymlinkRejected, skillDir)); herr != nil {
				return warnings, herr
			}
			continue
		}
		if !info.IsDir() || strings.HasPrefix(slug, ".") {
			continue
		}

		skillMD := filepath.Join(skillDir, "SKILL.md")
		mdInfo, merr := os.Lstat(skillMD)
		if merr != nil {
			if errors.Is(merr, os.ErrNotExist) {
				continue
			}
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("knowledge: lstat %s: %w", skillMD, merr)); herr != nil {
				return warnings, herr
			}
			continue
		}
		if mdInfo.Mode()&os.ModeSymlink != 0 {
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, skillMD)); herr != nil {
				return warnings, herr
			}
			continue
		}
		if !mdInfo.Mode().IsRegular() {
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("%w: %s must be a regular file", ErrInvalidTrialInput, skillMD)); herr != nil {
				return warnings, herr
			}
			continue
		}
		data, rerr := os.ReadFile(skillMD)
		if rerr != nil {
			delete(out, slug)
			if herr := handleSkillErr(fmt.Errorf("knowledge: read %s: %w", skillMD, rerr)); herr != nil {
				return warnings, herr
			}
			continue
		}
		if verr := validateStagedSkillProse(skillMD, data); verr != nil {
			delete(out, slug)
			if herr := handleSkillErr(verr); herr != nil {
				return warnings, herr
			}
			continue
		}

		skillProj := parseSkillFrontmatterProject(string(data))
		if skillProj != "" && skillProj != primaryProjectID {
			delete(out, slug)
			continue
		}

		refs, rerr := collectSkillReferences(skillDir)
		if rerr != nil {
			delete(out, slug)
			if herr := handleSkillErr(rerr); herr != nil {
				return warnings, herr
			}
			continue
		}
		out[slug] = stagedSkillBundle{
			skillMD: data,
			refs:    refs,
		}
	}
	return warnings, nil
}

func collectSkillReferences(skillDir string) (map[string][]byte, error) {
	refsDir := filepath.Join(skillDir, "references")
	rinfo, lerr := os.Lstat(refsDir)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge: lstat %s: %w", refsDir, lerr)
	}
	if rinfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, refsDir)
	}
	if !rinfo.IsDir() {
		return nil, fmt.Errorf("%w: %s must be a directory", ErrInvalidTrialInput, refsDir)
	}

	refs := make(map[string][]byte)
	werr := filepath.WalkDir(refsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == refsDir {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == "scripts" || name == ".agents") {
			return filepath.SkipDir
		}
		info, serr := os.Lstat(path)
		if serr != nil {
			return fmt.Errorf("knowledge: lstat %s: %w", path, serr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, path)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s must be a regular file", ErrInvalidTrialInput, path)
		}
		if !strings.HasSuffix(name, ".md") {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return fmt.Errorf("knowledge: read %s: %w", path, rerr)
		}
		if verr := validateStagedSkillProse(path, data); verr != nil {
			return verr
		}
		rel, rerr := filepath.Rel(refsDir, path)
		if rerr != nil {
			return fmt.Errorf("knowledge: rel %s: %w", path, rerr)
		}
		refs[filepath.ToSlash(rel)] = data
		return nil
	})
	if werr != nil {
		return nil, werr
	}
	return refs, nil
}

func validateStagedSkillProse(path string, data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidTrialInput, path)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL byte", ErrInvalidTrialInput, path)
	}
	text := string(data)
	if strings.HasPrefix(strings.TrimLeft(strings.TrimPrefix(text, "\xef\xbb\xbf"), " \t\r\n"), "#!") {
		return fmt.Errorf("%w: %s must be prose, not a shebang script", ErrInvalidTrialInput, path)
	}
	if procutil.ContainsProseSecret(text) {
		return fmt.Errorf("%w: %s matched secret redaction pattern", ErrSecretMarkerFound, path)
	}
	var report LintReport
	scanSecretMarkers(path, text, &report)
	return report.Err()
}

func renderMacroCatalogSkill(macros []SkillMacroSummary) string {
	sorted := append([]SkillMacroSummary(nil), macros...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		if sorted[i].Runner != sorted[j].Runner {
			return sorted[i].Runner < sorted[j].Runner
		}
		if sorted[i].Origin != sorted[j].Origin {
			return sorted[i].Origin < sorted[j].Origin
		}
		return sorted[i].Description < sorted[j].Description
	})

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: ace-macros\n")
	b.WriteString("description: Active reusable tool macros available in this workspace. Trigger when a listed workflow matches the current task.\n")
	b.WriteString("---\n")
	b.WriteString("# Active Tool Macros\n\n")
	for _, m := range sorted {
		name := sanitizeMacroSingleLine(m.Name)
		if name == "" {
			continue
		}
		runner := sanitizeMacroSingleLine(m.Runner)
		origin := sanitizeMacroSingleLine(m.Origin)
		desc := sanitizeMacroSingleLine(m.Description)
		params := sanitizeMacroSingleLine(m.ParamsSummary)

		meta := make([]string, 0, 4)
		if runner != "" {
			meta = append(meta, "runner="+runner)
		}
		meta = append(meta, fmt.Sprintf("read_only=%t", m.ReadOnly))
		if origin != "" {
			meta = append(meta, "origin="+origin)
		}
		if params != "" {
			meta = append(meta, "params="+params)
		}
		b.WriteString("- `")
		b.WriteString(name)
		b.WriteString("` [")
		b.WriteString(strings.Join(meta, ", "))
		b.WriteString("]")
		if desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func sanitizeMacroSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.Join(strings.Fields(s), " ")
	return procutil.ScrubSecrets(s)
}

func writeReadOnlyStagedFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o444); err != nil {
		return fmt.Errorf("knowledge: write staged file %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		return fmt.Errorf("knowledge: chmod staged file %s: %w", path, err)
	}
	return nil
}

func makeTreeWritableAndRemove(dir string) error {
	info, lerr := os.Lstat(dir)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("knowledge: lstat %s: %w", dir, lerr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrInvalidTrialInput, dir)
	}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrPermission) {
				pinfo, lerr := os.Lstat(path)
				if lerr != nil {
					return lerr
				}
				if pinfo.Mode()&os.ModeSymlink == 0 && pinfo.IsDir() {
					if cerr := os.Chmod(path, 0o700); cerr != nil {
						return fmt.Errorf("knowledge: chmod %s writable: %w", path, cerr)
					}
				}
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink == 0 && d.IsDir() {
			if cerr := os.Chmod(path, 0o700); cerr != nil {
				return fmt.Errorf("knowledge: chmod %s writable: %w", path, cerr)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("knowledge: unlock tree %s: %w", dir, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("knowledge: remove tree %s: %w", dir, err)
	}
	return nil
}

func chmodDirsBottomUp(root string, mode os.FileMode) error {
	var dirs []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink == 0 && d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("knowledge: walk staged dirs %s: %w", root, err)
	}
	sort.Slice(dirs, func(i, j int) bool {
		if len(dirs[i]) != len(dirs[j]) {
			return len(dirs[i]) > len(dirs[j])
		}
		return dirs[i] > dirs[j]
	})
	for _, d := range dirs {
		if err := os.Chmod(d, mode); err != nil {
			return fmt.Errorf("knowledge: chmod dir %s to %04o: %w", d, mode, err)
		}
	}
	return nil
}
