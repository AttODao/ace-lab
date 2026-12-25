// Package knowledge implements the 3-layer skill/knowledge budget and stale-term linter,
// .ace/facts.md append and 7-day git revert undo, vendor-skills 0444 verification,
// ephemeral trial lane mounting, and Tier 1/Tier 2 session activation tracking.
package knowledge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
)

const (
	// MaxOwnerProfileTokens caps OWNER_PROFILE.md estimated tokens.
	MaxOwnerProfileTokens = 800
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
	ErrInvalidFactEntry        = errors.New("knowledge: invalid fact entry")
	ErrInvalidTrialInput       = errors.New("knowledge: invalid ephemeral trial input")
)

var secretMarkers = []string{
	"AGE-SECRET-KEY-1",
	"-----BEGIN",
	"/run/secrets/",
	".ssh/id_",
}

var (
	mdLinkRE    = regexp.MustCompile(`\[[^\]]*\]\(([^)]+)\)`)
	commitSHARE = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	urlSchemeRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
)

// LintWarning records a non-blocking Layer B warning.
type LintWarning struct {
	Path    string
	Rule    string
	Message string
}

// LintError records a blocking lint failure wrapping a sentinel error.
type LintError struct {
	Path     string
	Rule     string
	Message  string
	Sentinel error
}

func (e LintError) Error() string {
	return fmt.Sprintf("%s [%s]: %s", e.Path, e.Rule, e.Message)
}

func (e LintError) Unwrap() error { return e.Sentinel }

// LintReport aggregates blocking errors and non-blocking warnings from LintKnowledgeDir.
type LintReport struct {
	Errors   []LintError
	Warnings []LintWarning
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
	StaleTerms          []string
	GrandfatheredSkills map[string]int // skillID -> baseline line count (0 net growth allowed)
	VendorSkillsDir     string         // defaults to <knowledgeDir>/vendor-skills when empty
	Clock               config.Clock   // optional clock for deterministic AppendFact commit timestamps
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

	// Layer A: OWNER_PROFILE.md (<= 800 tokens).
	ownerPath := filepath.Join(absDir, "OWNER_PROFILE.md")
	if data, rerr := os.ReadFile(ownerPath); rerr == nil {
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
		scanLayerAContent(ownerPath, absDir, content, opts, &report)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return report, fmt.Errorf("knowledge: read %s: %w", ownerPath, rerr)
	}

	// Layer A: rules/**/*.md (<= 60 lines).
	rulesDir := filepath.Join(absDir, "rules")
	if _, rerr := os.Stat(rulesDir); rerr == nil {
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
			scanLayerAContent(rulePath, absDir, content, opts, &report)
			return nil
		})
		if werr != nil {
			return report, fmt.Errorf("knowledge: walk rules %s: %w", rulesDir, werr)
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return report, fmt.Errorf("knowledge: stat %s: %w", rulesDir, rerr)
	}

	// Layer A skills/*/SKILL.md & Layer B skills/*/references/**/*.md.
	skillsDir := filepath.Join(absDir, "skills")
	if entries, rerr := os.ReadDir(skillsDir); rerr == nil {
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
				if baseline, ok := opts.GrandfatheredSkills[skillID]; ok {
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
				scanLayerAContent(skillMD, absDir, content, opts, &report)
			} else if !errors.Is(err, os.ErrNotExist) {
				return report, fmt.Errorf("knowledge: read %s: %w", skillMD, err)
			}

			// Layer B: references/**/*.md (line counts are warning-only; content hygiene checks still block).
			refsDir := filepath.Join(skillDir, "references")
			if _, rerr := os.Stat(refsDir); rerr == nil {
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
					scanLayerAContent(refPath, absDir, content, opts, &report)
					return nil
				})
				if werr != nil {
					return report, fmt.Errorf("knowledge: walk refs %s: %w", refsDir, werr)
				}
				if totalRefLines > WarnReferenceDirLines {
					report.Warnings = append(report.Warnings, LintWarning{
						Path:    refsDir,
						Rule:    "reference_dir_large",
						Message: fmt.Sprintf("skill %q references total %d lines (> %d warning threshold)", skillID, totalRefLines, WarnReferenceDirLines),
					})
				}
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return report, fmt.Errorf("knowledge: stat %s: %w", refsDir, rerr)
			}
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return report, fmt.Errorf("knowledge: read dir %s: %w", skillsDir, rerr)
	}

	// Layer C: vendor-skills/ (exempt from 150-line cap; must be regular 0444 read-only & free of secret markers).
	vendorDir := opts.VendorSkillsDir
	if vendorDir == "" {
		vendorDir = filepath.Join(absDir, "vendor-skills")
	}
	if vinfo, serr := os.Lstat(vendorDir); serr == nil {
		if vinfo.Mode()&os.ModeSymlink != 0 || !vinfo.IsDir() {
			report.Errors = append(report.Errors, LintError{
				Path:     vendorDir,
				Rule:     "vendor_skill_non_regular",
				Message:  "vendor-skills root must be a real directory (not a symlink)",
				Sentinel: ErrVendorSkillWritable,
			})
		} else {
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
					scanSecretMarkers(path, string(data), &report)
				}
				return nil
			})
			if werr != nil {
				return report, fmt.Errorf("knowledge: walk vendor-skills %s: %w", vendorDir, werr)
			}
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return report, fmt.Errorf("knowledge: stat vendor-skills %s: %w", vendorDir, serr)
	}

	return report, nil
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

func scanLayerAContent(filePath, knowledgeRoot, content string, opts LinterOptions, report *LintReport) {
	scanStaleTerms(filePath, content, opts.StaleTerms, report)
	scanTempPaths(filePath, content, report)
	scanSecretMarkers(filePath, content, report)
	scanRelativeLinks(filePath, knowledgeRoot, content, report)
}

func scanStaleTerms(filePath, content string, staleTerms []string, report *LintReport) {
	lower := strings.ToLower(content)
	for _, term := range staleTerms {
		t := strings.TrimSpace(term)
		if t == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(t)) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "stale_term",
				Message:  fmt.Sprintf("contains forbidden stale term %q", t),
				Sentinel: ErrStaleTermFound,
			})
		}
	}
}

func scanTempPaths(filePath, content string, report *LintReport) {
	if strings.Contains(content, "/tmp/") {
		report.Errors = append(report.Errors, LintError{
			Path:     filePath,
			Rule:     "tmp_path",
			Message:  "contains forbidden persistent /tmp/ path reference",
			Sentinel: ErrTempPathFound,
		})
	}
}

func scanSecretMarkers(filePath, content string, report *LintReport) {
	for _, marker := range secretMarkers {
		if strings.Contains(content, marker) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "secret_marker",
				Message:  fmt.Sprintf("contains forbidden secret marker %q", marker),
				Sentinel: ErrSecretMarkerFound,
			})
		}
	}
}

func stripMarkdownCodeSpans(content string) string {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	var out strings.Builder
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmedLeft := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmedLeft)
		if inFence {
			if indent <= 3 && len(trimmedLeft) >= fenceLen {
				n := 0
				for n < len(trimmedLeft) && trimmedLeft[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmedLeft[n:]) == "" {
					inFence = false
				}
			}
			continue
		}
		if indent <= 3 && len(trimmedLeft) >= 3 && (trimmedLeft[0] == '`' || trimmedLeft[0] == '~') {
			ch := trimmedLeft[0]
			n := 0
			for n < len(trimmedLeft) && trimmedLeft[n] == ch {
				n++
			}
			if n >= 3 && (ch == '~' || !strings.ContainsRune(trimmedLeft[n:], '`')) {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
		}
		out.WriteString(stripInlineCodeSpans(line))
	}
	return out.String()
}

func stripInlineCodeSpans(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		runEnd := i
		for runEnd < len(line) && line[runEnd] == '`' {
			runEnd++
		}
		runLen := runEnd - i
		found := -1
		for j := runEnd; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			closeEnd := j
			for closeEnd < len(line) && line[closeEnd] == '`' {
				closeEnd++
			}
			if closeEnd-j == runLen {
				found = closeEnd
				break
			}
			j = closeEnd
		}
		if found < 0 {
			b.WriteString(line[i:runEnd])
			i = runEnd
			continue
		}
		i = found
	}
	return b.String()
}

func scanRelativeLinks(filePath, knowledgeRoot, content string, report *LintReport) {
	dir := filepath.Dir(filePath)
	absRoot := filepath.Clean(knowledgeRoot)
	evalRoot, rootEvalErr := filepath.EvalSymlinks(absRoot)
	stripped := stripMarkdownCodeSpans(content)
	matches := mdLinkRE.FindAllStringSubmatch(stripped, -1)
	for _, m := range matches {
		rawTarget := strings.TrimSpace(m[1])
		// Strip optional markdown link title.
		if idx := strings.IndexAny(rawTarget, " \t"); idx >= 0 {
			rawTarget = rawTarget[:idx]
		}
		rawTarget = strings.Trim(rawTarget, "<>")
		if rawTarget == "" || strings.HasPrefix(rawTarget, "#") {
			continue
		}
		if strings.HasPrefix(rawTarget, "mailto:") || urlSchemeRE.MatchString(rawTarget) {
			continue
		}
		if filepath.IsAbs(rawTarget) {
			continue
		}
		if fragIdx := strings.IndexByte(rawTarget, '#'); fragIdx >= 0 {
			rawTarget = rawTarget[:fragIdx]
		}
		if qIdx := strings.IndexByte(rawTarget, '?'); qIdx >= 0 {
			rawTarget = rawTarget[:qIdx]
		}
		if rawTarget == "" {
			continue
		}
		resolved := filepath.Clean(filepath.Join(dir, filepath.FromSlash(rawTarget)))
		rel, rerr := filepath.Rel(absRoot, resolved)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "link_escape",
				Message:  fmt.Sprintf("relative link %q escapes knowledge dir", m[1]),
				Sentinel: ErrBrokenMarkdownLink,
			})
			continue
		}
		if _, err := os.Stat(resolved); err != nil {
			report.Errors = append(report.Errors, LintError{
				Path:     filePath,
				Rule:     "broken_link",
				Message:  fmt.Sprintf("broken relative link %q: %v", m[1], err),
				Sentinel: ErrBrokenMarkdownLink,
			})
			continue
		}
		if rootEvalErr == nil {
			evalTarget, eerr := filepath.EvalSymlinks(resolved)
			if eerr != nil {
				report.Errors = append(report.Errors, LintError{
					Path:     filePath,
					Rule:     "broken_link",
					Message:  fmt.Sprintf("cannot resolve relative link %q: %v", m[1], eerr),
					Sentinel: ErrBrokenMarkdownLink,
				})
				continue
			}
			erel, erelErr := filepath.Rel(evalRoot, evalTarget)
			if erelErr != nil || erel == ".." || strings.HasPrefix(erel, ".."+string(filepath.Separator)) {
				report.Errors = append(report.Errors, LintError{
					Path:     filePath,
					Rule:     "link_escape",
					Message:  fmt.Sprintf("relative link %q resolves outside knowledge dir", m[1]),
					Sentinel: ErrBrokenMarkdownLink,
				})
			}
		}
	}
}

// LintFactEntry validates a single .ace/facts.md entry before appending or committing.
func LintFactEntry(entry string, opts LinterOptions) error {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return fmt.Errorf("%w: fact entry must be non-empty", ErrInvalidFactEntry)
	}
	if strings.ContainsRune(trimmed, 0) {
		return fmt.Errorf("%w: NUL byte in fact entry", ErrInvalidFactEntry)
	}
	var report LintReport
	scanStaleTerms(FactsFileRelPath, trimmed, opts.StaleTerms, &report)
	scanTempPaths(FactsFileRelPath, trimmed, &report)
	scanSecretMarkers(FactsFileRelPath, trimmed, &report)
	return report.Err()
}

// AppendFact lints entry, appends it under "## Verified Facts (Auto-Appended)" in <worktree>/.ace/facts.md,
// and commits strictly .ace/facts.md under WorktreeLock + RepoRefLock.
func AppendFact(ctx context.Context, worktreePath, entry string, opts LinterOptions) (string, error) {
	if err := LintFactEntry(entry, opts); err != nil {
		return "", err
	}
	if strings.TrimSpace(worktreePath) == "" {
		return "", fmt.Errorf("%w: empty worktree path", ErrInvalidFactEntry)
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs worktree: %w", err)
	}

	var commitSHA string
	err = gitlock.WithWorktreeLock(ctx, absWT, func() error {
		commonDir, gerr := gitCommonDir(ctx, absWT)
		if gerr != nil {
			return gerr
		}
		factsPath := filepath.Join(absWT, filepath.FromSlash(FactsFileRelPath))
		if merr := os.MkdirAll(filepath.Dir(factsPath), 0o755); merr != nil {
			return fmt.Errorf("knowledge: mkdir .ace: %w", merr)
		}
		existing := ""
		if data, rerr := os.ReadFile(factsPath); rerr == nil {
			existing = string(data)
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: read facts.md: %w", rerr)
		}

		updated := appendFactToContent(existing, strings.TrimSpace(entry))
		if werr := writeFileAtomic(factsPath, []byte(updated), 0o644); werr != nil {
			return werr
		}

		return gitlock.WithRepoRefLock(ctx, commonDir, func() error {
			if _, aerr := runGit(ctx, absWT, "add", "--", FactsFileRelPath); aerr != nil {
				return fmt.Errorf("knowledge: git add facts.md: %w", aerr)
			}
			commitArgs := []string{"commit", "-m", "chore(facts): append verified fact", "--", FactsFileRelPath}
			if !hasGitIdentity(ctx, absWT) {
				commitArgs = append([]string{"-c", "user.name=ace-lab", "-c", "user.email=ace-lab@local"}, commitArgs...)
			}
			var commitEnv []string
			if opts.Clock != nil {
				ts := fmt.Sprintf("@%d +0000", opts.Clock.Now().Unix())
				commitEnv = []string{
					"GIT_AUTHOR_DATE=" + ts,
					"GIT_COMMITTER_DATE=" + ts,
				}
			}
			if _, cerr := runGitEnv(ctx, absWT, commitEnv, commitArgs...); cerr != nil {
				return fmt.Errorf("knowledge: git commit facts.md: %w", cerr)
			}
			shaOut, serr := runGit(ctx, absWT, "rev-parse", "HEAD")
			if serr != nil {
				return fmt.Errorf("knowledge: git rev-parse HEAD: %w", serr)
			}
			commitSHA = strings.TrimSpace(shaOut)
			return nil
		})
	})
	if err != nil {
		return "", err
	}
	return commitSHA, nil
}

func appendFactToContent(existing, entry string) string {
	line := "- " + entry + "\n"
	if strings.TrimSpace(existing) == "" {
		return "# Repository Facts\n\n" + FactsHeading + "\n\n" + line
	}
	norm := existing
	if !strings.HasSuffix(norm, "\n") {
		norm += "\n"
	}
	if !strings.Contains(norm, FactsHeading) {
		return norm + "\n" + FactsHeading + "\n\n" + line
	}
	return norm + line
}

// UndoFactCommit reverts a <7-day commit that touched strictly .ace/facts.md.
// On git revert conflict, it runs git revert --abort and returns ErrFactUndoConflict.
func UndoFactCommit(ctx context.Context, worktreePath, commitSHA string, clock config.Clock) error {
	if !commitSHARE.MatchString(commitSHA) {
		return fmt.Errorf("%w: invalid commit sha %q", ErrFactUndoScopeViolation, commitSHA)
	}
	if clock == nil {
		clock = config.RealClock{}
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return fmt.Errorf("knowledge: abs worktree: %w", err)
	}

	return gitlock.WithWorktreeLock(ctx, absWT, func() error {
		commonDir, gerr := gitCommonDir(ctx, absWT)
		if gerr != nil {
			return gerr
		}

		// Verify commit timestamp is strictly younger than 7 days.
		tsOut, terr := runGit(ctx, absWT, "show", "-s", "--format=%ct", commitSHA)
		if terr != nil {
			return fmt.Errorf("knowledge: inspect commit %s: %w", commitSHA, terr)
		}
		commitUnix, perr := strconv.ParseInt(strings.TrimSpace(tsOut), 10, 64)
		if perr != nil {
			return fmt.Errorf("knowledge: parse commit timestamp %q: %w", strings.TrimSpace(tsOut), perr)
		}
		age := clock.Now().Unix() - commitUnix
		if age >= FactUndoMaxAgeSec {
			return fmt.Errorf("%w: commit %s age %ds >= %ds", ErrFactUndoTooOld, commitSHA, age, FactUndoMaxAgeSec)
		}

		// Reject multi-parent merge commits.
		parentsOut, perr := runGit(ctx, absWT, "rev-list", "--parents", "-n", "1", commitSHA)
		if perr != nil {
			return fmt.Errorf("knowledge: inspect parents of %s: %w", commitSHA, perr)
		}
		if fields := strings.Fields(parentsOut); len(fields) > 2 {
			return fmt.Errorf("%w: commit %s is a merge commit (%d parents)", ErrFactUndoScopeViolation, commitSHA, len(fields)-1)
		}

		// Verify the commit touched strictly .ace/facts.md (and at least one file).
		filesOut, ferr := runGit(ctx, absWT, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", commitSHA)
		if ferr != nil {
			return fmt.Errorf("knowledge: diff-tree %s: %w", commitSHA, ferr)
		}
		var touched []string
		for _, line := range strings.Split(strings.TrimSpace(filesOut), "\n") {
			f := strings.TrimSpace(line)
			if f != "" {
				touched = append(touched, f)
			}
		}
		if len(touched) == 0 {
			return fmt.Errorf("%w: commit %s modified no files", ErrFactUndoScopeViolation, commitSHA)
		}
		for _, f := range touched {
			if f != FactsFileRelPath {
				return fmt.Errorf("%w: commit %s touched %q", ErrFactUndoScopeViolation, commitSHA, f)
			}
		}

		return gitlock.WithRepoRefLock(ctx, commonDir, func() error {
			revertArgs := []string{"revert", "--no-edit", commitSHA}
			if !hasGitIdentity(ctx, absWT) {
				revertArgs = append([]string{"-c", "user.name=ace-lab", "-c", "user.email=ace-lab@local"}, revertArgs...)
			}
			revertOut, rerr := runGit(ctx, absWT, revertArgs...)
			if rerr != nil {
				primaryErr := fmt.Errorf("%w: commit %s: %s", ErrFactUndoConflict, commitSHA, strings.TrimSpace(revertOut))
				if revHeadOut, pErr := runGit(ctx, absWT, "rev-parse", "--git-path", "REVERT_HEAD"); pErr == nil {
					revHeadPath := strings.TrimSpace(revHeadOut)
					if revHeadPath != "" && !filepath.IsAbs(revHeadPath) {
						revHeadPath = filepath.Join(absWT, revHeadPath)
					}
					if _, serr := os.Stat(revHeadPath); serr == nil {
						if _, abortErr := runGit(ctx, absWT, "revert", "--abort"); abortErr != nil {
							return errors.Join(primaryErr, fmt.Errorf("knowledge: git revert --abort failed: %w", abortErr))
						}
					}
				}
				return primaryErr
			}
			return nil
		})
	})
}

func gitCommonDir(ctx context.Context, worktreePath string) (string, error) {
	out, err := runGit(ctx, worktreePath, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("knowledge: git rev-parse --git-common-dir: %w", err)
	}
	dir := strings.TrimSpace(out)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(worktreePath, dir)
	}
	return filepath.Clean(dir), nil
}

func hasGitIdentity(ctx context.Context, worktreePath string) bool {
	name, nerr := runGit(ctx, worktreePath, "config", "user.name")
	email, eerr := runGit(ctx, worktreePath, "config", "user.email")
	return nerr == nil && eerr == nil && strings.TrimSpace(name) != "" && strings.TrimSpace(email) != ""
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitEnv(ctx, dir, nil, args...)
}

func runGitEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	err := cmd.Run()
	return combined.String(), err
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) (retErr error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".ace-facts-*.tmp")
	if err != nil {
		return fmt.Errorf("knowledge: create temp file: %w", err)
	}
	tmpPath := f.Name()
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if cerr := f.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("knowledge: close temp file: %w", cerr))
			}
		}
		if !renamed {
			if rerr := os.Remove(tmpPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("knowledge: remove temp file: %w", rerr))
			}
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("knowledge: write temp file: %w", err)
	}
	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("knowledge: chmod temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("knowledge: sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		closed = true
		return fmt.Errorf("knowledge: close temp file: %w", err)
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("knowledge: rename temp file: %w", err)
	}
	renamed = true
	return nil
}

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
	if err := writeFileAtomic(destFile, data, 0o444); err != nil {
		return "", err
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
