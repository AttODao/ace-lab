package knowledge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

// ErrDirtyWorktreeForAutoFact is returned when an unattended fact append or archival
// refuses to mutate a repository whose HEAD, git sequencer, .ace/facts.md, or index is dirty.
var ErrDirtyWorktreeForAutoFact = errors.New("knowledge: project worktree is not clean for unattended fact mutation")

type heldWorktreeLockKey struct{}

func canonicalWorktreeKey(worktreePath string) (string, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return "", nil
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs worktree: %w", err)
	}
	if evalWT, eerr := filepath.EvalSymlinks(absWT); eerr == nil {
		return filepath.Clean(evalWT), nil
	}
	return filepath.Clean(absWT), nil
}

// MarkWorktreeLockHeld returns a derived context indicating the caller already holds
// gitlock.WithWorktreeLock for worktreePath so nested knowledge git write helpers on the
// same canonical worktree path avoid self-deadlocking on the non-reentrant OS flock while
// still acquiring gitlock.WithRepoRefLock and running clean-worktree checks atomically.
func MarkWorktreeLockHeld(ctx context.Context, worktreePath string) context.Context {
	key, err := canonicalWorktreeKey(worktreePath)
	if err != nil || key == "" {
		return ctx
	}
	return context.WithValue(ctx, heldWorktreeLockKey{}, key)
}

func withWorktreeLockOrHeld(ctx context.Context, absWT string, fn func() error) error {
	if key, err := canonicalWorktreeKey(absWT); err == nil && key != "" {
		if held, ok := ctx.Value(heldWorktreeLockKey{}).(string); ok && held == key {
			return fn()
		}
	}
	return gitlock.WithWorktreeLock(ctx, absWT, fn)
}

var (
	commitSHARE      = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	ulidRE           = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	globalFactLineRE = regexp.MustCompile(`^- <!-- ace-fact:id=([0-9A-HJKMNP-TV-Z]{26}) ts=([0-9]+) --> (.*)$`)
)

// CheckCleanRepoForFactCommit verifies that repoRoot is safe for an unattended
// .ace/facts.md git commit:
//  1. HEAD is attached to a branch (git symbolic-ref -q HEAD).
//  2. No git sequencer state exists in <git-dir> (MERGE_HEAD, CHERRY_PICK_HEAD,
//     REVERT_HEAD, rebase-merge, rebase-apply).
//  3. .ace/facts.md has no uncommitted or untracked changes (git status --porcelain -- .ace/facts.md).
//  4. The git index has no staged changes (git diff --cached --quiet).
func CheckCleanRepoForFactCommit(ctx context.Context, repoRoot string) error {
	if strings.TrimSpace(repoRoot) == "" {
		return fmt.Errorf("%w: empty repository root", ErrDirtyWorktreeForAutoFact)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return fmt.Errorf("knowledge: abs repo root: %w", err)
	}

	symOut, err := gitlock.RunGit(ctx, absRoot, nil, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: HEAD is detached or not a branch: %v", ErrDirtyWorktreeForAutoFact, err)
	}
	if strings.TrimSpace(string(symOut)) == "" {
		return fmt.Errorf("%w: HEAD symbolic ref is empty", ErrDirtyWorktreeForAutoFact)
	}

	gitDirOut, err := gitlock.RunGit(ctx, absRoot, nil, "rev-parse", "--git-dir")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: resolve git dir: %v", ErrDirtyWorktreeForAutoFact, err)
	}
	gitDir := strings.TrimSpace(string(gitDirOut))
	if gitDir == "" {
		return fmt.Errorf("%w: empty git dir", ErrDirtyWorktreeForAutoFact)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(absRoot, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	for _, marker := range []string{
		"MERGE_HEAD",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"rebase-merge",
		"rebase-apply",
	} {
		markerPath := filepath.Join(gitDir, marker)
		if _, serr := os.Lstat(markerPath); serr == nil {
			return fmt.Errorf("%w: active git sequencer state %s", ErrDirtyWorktreeForAutoFact, marker)
		} else if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: lstat %s: %w", markerPath, serr)
		}
	}

	statusOut, err := gitlock.RunGit(ctx, absRoot, nil, "status", "--porcelain", "--", FactsFileRelPath)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: inspect %s status: %v", ErrDirtyWorktreeForAutoFact, FactsFileRelPath, err)
	}
	if strings.TrimSpace(string(statusOut)) != "" {
		return fmt.Errorf("%w: %s has uncommitted changes", ErrDirtyWorktreeForAutoFact, FactsFileRelPath)
	}

	if _, err := gitlock.RunGit(ctx, absRoot, nil, "diff", "--cached", "--quiet"); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: staged index changes present", ErrDirtyWorktreeForAutoFact)
	}

	return nil
}

// FactMetadata attaches optional structured <experience> tags to a single-line fact entry.
type FactMetadata struct {
	Cue         string `json:"cue"`
	EvidenceRef string `json:"evidence_ref"`
	Kind        string `json:"kind"`
	Confidence  string `json:"confidence"`
}

// GlobalFactEntry represents a tagged operational fact stored in <knowledgeDir>/facts.md.
type GlobalFactEntry struct {
	ID        string
	CreatedAt int64
	Entry     string
}

type parsedGlobalFact struct {
	lineIdx   int
	id        string
	createdAt int64
	entry     string
}

// LintFactEntry validates a single fact entry before appending or committing.
func LintFactEntry(entry string, opts LinterOptions) error {
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return fmt.Errorf("%w: fact entry must be non-empty", ErrInvalidFactEntry)
	}
	if strings.ContainsRune(trimmed, 0) {
		return fmt.Errorf("%w: NUL byte in fact entry", ErrInvalidFactEntry)
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return fmt.Errorf("%w: fact entry must be single-line", ErrInvalidFactEntry)
	}
	if strings.Contains(trimmed, "<!-- ace-fact:") {
		return fmt.Errorf("%w: fact entry must not contain forged metadata marker", ErrInvalidFactEntry)
	}
	if strings.HasPrefix(trimmed, "#") {
		return fmt.Errorf("%w: fact entry must not start with markdown heading", ErrInvalidFactEntry)
	}
	var report LintReport
	scanStaleTerms(FactsFileRelPath, trimmed, opts.StaleTerms, &report)
	scanTempPaths(FactsFileRelPath, trimmed, &report)
	scanSecretMarkers(FactsFileRelPath, trimmed, &report)
	return report.Err()
}

// FormatStructuredFact validates entry and optional FactMetadata, then formats a deterministic
// single-line fact entry. Empty metadata tags are omitted so plain facts without metadata
// produce the exact original trimmed string.
func FormatStructuredFact(entry string, meta FactMetadata) (string, error) {
	if !utf8.ValidString(entry) {
		return "", fmt.Errorf("%w: fact entry is not valid UTF-8", ErrInvalidFactEntry)
	}
	if strings.ContainsAny(entry, "\r\n") {
		return "", fmt.Errorf("%w: fact entry must be single-line", ErrInvalidFactEntry)
	}
	trimmed := strings.TrimSpace(entry)
	if trimmed == "" {
		return "", fmt.Errorf("%w: fact entry must be non-empty", ErrInvalidFactEntry)
	}
	if hasControlByte(trimmed) {
		return "", fmt.Errorf("%w: control byte in fact entry", ErrInvalidFactEntry)
	}
	if strings.Contains(trimmed, "<!-- ace-fact:") {
		return "", fmt.Errorf("%w: fact entry must not contain forged metadata marker", ErrInvalidFactEntry)
	}
	if strings.HasPrefix(trimmed, "#") {
		return "", fmt.Errorf("%w: fact entry must not start with markdown heading", ErrInvalidFactEntry)
	}
	var entryReport LintReport
	scanTempPaths(FactsFileRelPath, trimmed, &entryReport)
	scanSecretMarkers(FactsFileRelPath, trimmed, &entryReport)
	if err := entryReport.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidFactEntry, err)
	}

	normMeta, err := validateFactMetadata(meta)
	if err != nil {
		return "", err
	}

	var parts []string
	if normMeta.Cue != "" {
		parts = append(parts, "[cue: "+normMeta.Cue+"]")
	}
	if normMeta.EvidenceRef != "" {
		parts = append(parts, "[ev: "+normMeta.EvidenceRef+"]")
	}
	if normMeta.Kind != "" {
		parts = append(parts, "[kind: "+normMeta.Kind+"]")
	}
	if normMeta.Confidence != "" {
		parts = append(parts, "[conf: "+normMeta.Confidence+"]")
	}
	if len(parts) == 0 {
		return trimmed, nil
	}
	parts = append(parts, trimmed)
	return strings.Join(parts, " "), nil
}

// ParseStructuredFactLine extracts leading structured tags ([cue: ...], [ev: ...], [kind: ...],
// [conf: ...]) from a fact line (with or without a leading "- " bullet or ace-fact HTML comment)
// and returns the remaining fact text and parsed FactMetadata.
func ParseStructuredFactLine(line string) (text string, meta FactMetadata) {
	s := strings.TrimSpace(line)
	if after, ok := strings.CutPrefix(s, "- "); ok {
		s = strings.TrimLeft(after, " \t")
	}
	if loc := factMetaCommentRE.FindStringIndex(s); loc != nil && loc[0] == 0 {
		s = strings.TrimLeft(s[loc[1]:], " \t")
	}

	for strings.HasPrefix(s, "[") {
		end := findClosingTagBracket(s)
		if end < 0 {
			break
		}
		if end+1 < len(s) && s[end+1] != ' ' && s[end+1] != '\t' {
			break
		}
		inner := s[1:end]
		colon := strings.IndexByte(inner, ':')
		if colon <= 0 {
			break
		}
		key := strings.TrimSpace(inner[:colon])
		val := strings.TrimSpace(inner[colon+1:])
		if val == "" {
			break
		}
		switch key {
		case "cue":
			if meta.Cue != "" {
				return s, meta
			}
			meta.Cue = val
		case "ev":
			if meta.EvidenceRef != "" {
				return s, meta
			}
			meta.EvidenceRef = val
		case "kind":
			if meta.Kind != "" || !isValidFactKind(val) {
				return s, meta
			}
			meta.Kind = val
		case "conf":
			if meta.Confidence != "" || !isValidFactConfidence(val) {
				return s, meta
			}
			meta.Confidence = val
		default:
			return s, meta
		}
		s = strings.TrimLeft(s[end+1:], " \t")
	}
	return s, meta
}

func validateFactMetadata(meta FactMetadata) (FactMetadata, error) {
	for _, field := range []struct {
		name string
		val  string
	}{
		{"cue", meta.Cue},
		{"evidence_ref", meta.EvidenceRef},
		{"kind", meta.Kind},
		{"confidence", meta.Confidence},
	} {
		if !utf8.ValidString(field.val) {
			return FactMetadata{}, fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidFactEntry, field.name)
		}
		if strings.ContainsAny(field.val, "\r\n") {
			return FactMetadata{}, fmt.Errorf("%w: %s must be single-line", ErrInvalidFactEntry, field.name)
		}
		if hasControlByte(field.val) {
			return FactMetadata{}, fmt.Errorf("%w: control byte in %s", ErrInvalidFactEntry, field.name)
		}
		if strings.Contains(field.val, "<!-- ace-fact:") {
			return FactMetadata{}, fmt.Errorf("%w: %s must not contain forged metadata marker", ErrInvalidFactEntry, field.name)
		}
		var report LintReport
		scanTempPaths(FactsFileRelPath, field.val, &report)
		scanSecretMarkers(FactsFileRelPath, field.val, &report)
		if err := report.Err(); err != nil {
			return FactMetadata{}, fmt.Errorf("%w: %w", ErrInvalidFactEntry, err)
		}
	}

	if meta.Kind != "" && !isValidFactKind(meta.Kind) {
		return FactMetadata{}, fmt.Errorf("%w: invalid fact kind %q", ErrInvalidFactEntry, meta.Kind)
	}
	if meta.Confidence != "" && !isValidFactConfidence(meta.Confidence) {
		return FactMetadata{}, fmt.Errorf("%w: invalid fact confidence %q", ErrInvalidFactEntry, meta.Confidence)
	}

	cue := strings.TrimSpace(meta.Cue)
	if cue != "" {
		if !hasBalancedTagBrackets(cue) {
			return FactMetadata{}, fmt.Errorf("%w: unbalanced brackets or trailing escape in cue %q", ErrInvalidFactEntry, cue)
		}
		if strings.ContainsAny(cue, "*/") {
			if err := glob.ValidateGlob(cue); err != nil {
				return FactMetadata{}, fmt.Errorf("%w: invalid cue glob %q: %w", ErrInvalidFactEntry, cue, err)
			}
		}
	}

	ev := strings.TrimSpace(meta.EvidenceRef)
	if ev != "" && strings.ContainsAny(ev, "[]") {
		return FactMetadata{}, fmt.Errorf("%w: evidence_ref %q must not contain brackets", ErrInvalidFactEntry, ev)
	}

	return FactMetadata{
		Cue:         cue,
		EvidenceRef: ev,
		Kind:        meta.Kind,
		Confidence:  meta.Confidence,
	}, nil
}

func isValidFactKind(kind string) bool {
	switch kind {
	case "invariant", "hypothesis", "review_lesson":
		return true
	default:
		return false
	}
}

func isValidFactConfidence(conf string) bool {
	switch conf {
	case "high", "medium", "low":
		return true
	default:
		return false
	}
}

func hasControlByte(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasBalancedTagBrackets(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return false
			}
			i++
		case '[':
			depth++
		case ']':
			if depth == 0 {
				return false
			}
			depth--
		}
	}
	return depth == 0
}

func findClosingTagBracket(s string) int {
	depth := 1
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// AppendFact lints entry, appends it under "## Verified Facts (Auto-Appended)" in <worktree>/.ace/facts.md,
// and commits strictly .ace/facts.md under WorktreeLock + RepoRefLock.
func AppendFact(ctx context.Context, worktreePath, entry string, opts LinterOptions) (string, error) {
	return AppendStructuredFact(ctx, worktreePath, entry, FactMetadata{}, opts)
}

// AppendStructuredFact validates entry and optional FactMetadata, formats a single-line structured fact,
// appends it under "## Verified Facts (Auto-Appended)" in <worktree>/.ace/facts.md,
// and commits strictly .ace/facts.md under WorktreeLock + RepoRefLock.
func AppendStructuredFact(ctx context.Context, worktreePath, entry string, meta FactMetadata, opts LinterOptions) (string, error) {
	if err := LintFactEntry(entry, opts); err != nil {
		return "", err
	}
	formatted, err := FormatStructuredFact(entry, meta)
	if err != nil {
		return "", err
	}
	if formatted != strings.TrimSpace(entry) {
		if err := LintFactEntry(formatted, opts); err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(worktreePath) == "" {
		return "", fmt.Errorf("%w: empty worktree path", ErrInvalidFactEntry)
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs worktree: %w", err)
	}

	var commitSHA string
	err = withWorktreeLockOrHeld(ctx, absWT, func() (retErr error) {
		root, oerr := os.OpenRoot(absWT)
		if oerr != nil {
			return fmt.Errorf("knowledge: open project root: %w", oerr)
		}
		rootClosed := false
		defer func() {
			if !rootClosed {
				if cerr := root.Close(); cerr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("knowledge: close project root: %w", cerr))
				}
			}
		}()

		aceExists, aerr := verifyProjectAceDir(root, absWT)
		if aerr != nil {
			return aerr
		}
		factsExists := false
		if aceExists {
			var ferr error
			factsExists, ferr = verifyProjectFactsFile(root, absWT)
			if ferr != nil {
				return ferr
			}
		}

		commonDir, gerr := gitlock.ResolveGitCommonDir(ctx, absWT)
		if gerr != nil {
			return fmt.Errorf("knowledge: %w", gerr)
		}

		return gitlock.WithRepoRefLock(ctx, commonDir, func() error {
			if opts.RequireCleanWorktree {
				if cerr := CheckCleanRepoForFactCommit(ctx, absWT); cerr != nil {
					return cerr
				}
			}

			existing := ""
			if factsExists {
				data, rerr := root.ReadFile(FactsFileRelPath)
				if rerr != nil {
					if !errors.Is(rerr, os.ErrNotExist) {
						return fmt.Errorf("knowledge: read facts.md: %w", rerr)
					}
				} else {
					existing = string(data)
				}
			}

			updated := appendFactToContent(existing, formatted)
			if werr := writeProjectFactsAtomically(root, absWT, updated); werr != nil {
				return werr
			}
			rootClosed = true
			if cerr := root.Close(); cerr != nil {
				return fmt.Errorf("knowledge: close project root: %w", cerr)
			}

			if _, aerr := gitlock.RunGit(ctx, absWT, nil, "add", "--", FactsFileRelPath); aerr != nil {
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
			if _, cerr := gitlock.RunGit(ctx, absWT, commitEnv, commitArgs...); cerr != nil {
				return fmt.Errorf("knowledge: git commit facts.md: %w", cerr)
			}
			shaOut, serr := gitlock.RunGit(ctx, absWT, nil, "rev-parse", "HEAD")
			if serr != nil {
				return fmt.Errorf("knowledge: git rev-parse HEAD: %w", serr)
			}
			commitSHA = strings.TrimSpace(string(shaOut))
			return nil
		})
	})
	if err != nil {
		return "", err
	}
	return commitSHA, nil
}

// RemoveProjectFactLine removes the exact matching bullet line from <repoRoot>/.ace/facts.md
// and commits strictly .ace/facts.md ("ace(knowledge): archive stale fact") under
// WorktreeLock + RepoRefLock. When requireClean is true, CheckCleanRepoForFactCommit is
// enforced under both locks before any disk or git mutation.
func RemoveProjectFactLine(ctx context.Context, repoRoot, targetFactLine, commitReason string, requireClean bool) (removed bool, commitSHA string, err error) {
	if strings.TrimSpace(repoRoot) == "" {
		return false, "", fmt.Errorf("%w: empty repo root", ErrInvalidFactEntry)
	}
	absWT, err := filepath.Abs(repoRoot)
	if err != nil {
		return false, "", fmt.Errorf("knowledge: abs repo root: %w", err)
	}

	target := strings.TrimSpace(strings.TrimSuffix(targetFactLine, "\r"))

	err = withWorktreeLockOrHeld(ctx, absWT, func() (retErr error) {
		root, oerr := os.OpenRoot(absWT)
		if oerr != nil {
			return fmt.Errorf("knowledge: open project root: %w", oerr)
		}
		rootClosed := false
		defer func() {
			if !rootClosed {
				if cerr := root.Close(); cerr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("knowledge: close project root: %w", cerr))
				}
			}
		}()

		aceExists, aerr := verifyProjectAceDir(root, absWT)
		if aerr != nil {
			return aerr
		}
		factsExists := false
		if aceExists {
			var ferr error
			factsExists, ferr = verifyProjectFactsFile(root, absWT)
			if ferr != nil {
				return ferr
			}
		}

		commonDir, gerr := gitlock.ResolveGitCommonDir(ctx, absWT)
		if gerr != nil {
			return fmt.Errorf("knowledge: %w", gerr)
		}

		return gitlock.WithRepoRefLock(ctx, commonDir, func() error {
			if requireClean {
				if cerr := CheckCleanRepoForFactCommit(ctx, absWT); cerr != nil {
					return cerr
				}
			}
			if target == "" || strings.ContainsAny(target, "\r\n") || !strings.HasPrefix(target, "- ") {
				return nil
			}
			if !aceExists || !factsExists {
				return nil
			}
			data, rerr := root.ReadFile(FactsFileRelPath)
			if rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					return nil
				}
				return fmt.Errorf("knowledge: read facts.md: %w", rerr)
			}
			updated, matched := removeExactBulletLine(string(data), target, false)
			if !matched {
				return nil
			}
			if werr := writeProjectFactsAtomically(root, absWT, updated); werr != nil {
				return werr
			}
			rootClosed = true
			if cerr := root.Close(); cerr != nil {
				return fmt.Errorf("knowledge: close project root: %w", cerr)
			}

			if _, aerr := gitlock.RunGit(ctx, absWT, nil, "add", "--", FactsFileRelPath); aerr != nil {
				return fmt.Errorf("knowledge: git add facts.md: %w", aerr)
			}
			commitArgs := []string{"commit", "-m", "ace(knowledge): archive stale fact"}
			if reason := sanitizeCommitReason(commitReason); reason != "" {
				commitArgs = append(commitArgs, "-m", reason)
			}
			commitArgs = append(commitArgs, "--", FactsFileRelPath)
			if !hasGitIdentity(ctx, absWT) {
				commitArgs = append([]string{"-c", "user.name=ace-lab", "-c", "user.email=ace-lab@local"}, commitArgs...)
			}
			if _, cerr := gitlock.RunGit(ctx, absWT, nil, commitArgs...); cerr != nil {
				return fmt.Errorf("knowledge: git commit facts.md: %w", cerr)
			}
			shaOut, serr := gitlock.RunGit(ctx, absWT, nil, "rev-parse", "HEAD")
			if serr != nil {
				return fmt.Errorf("knowledge: git rev-parse HEAD: %w", serr)
			}
			commitSHA = strings.TrimSpace(string(shaOut))
			removed = true
			return nil
		})
	})
	if err != nil {
		return false, "", err
	}
	return removed, commitSHA, nil
}

func sanitizeCommitReason(reason string) string {
	cleaned := strings.ReplaceAll(reason, "\x00", "")
	cleaned = strings.ReplaceAll(cleaned, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	return strings.TrimSpace(cleaned)
}

func removeExactBulletLine(raw, target string, allowStrippedGlobalMatch bool) (string, bool) {
	if raw == "" || target == "" || strings.ContainsAny(target, "\r\n") || !strings.HasPrefix(target, "- ") {
		return raw, false
	}
	body := strings.TrimSuffix(raw, "\n")
	lines := strings.Split(body, "\n")
	targetHasComment := strings.Contains(target, "<!-- ace-fact:")
	matchIdx := -1
	for idx, rawLine := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		if trimmed == target {
			matchIdx = idx
			break
		}
		if allowStrippedGlobalMatch && !targetHasComment && strings.TrimSpace(stripFactMetadata(trimmed)) == target {
			matchIdx = idx
			break
		}
	}
	if matchIdx < 0 {
		return raw, false
	}
	remaining := make([]string, 0, len(lines)-1)
	remaining = append(remaining, lines[:matchIdx]...)
	remaining = append(remaining, lines[matchIdx+1:]...)
	if len(remaining) == 0 {
		return "", true
	}
	return strings.Join(remaining, "\n") + "\n", true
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

	return withWorktreeLockOrHeld(ctx, absWT, func() error {
		commonDir, gerr := gitlock.ResolveGitCommonDir(ctx, absWT)
		if gerr != nil {
			return fmt.Errorf("knowledge: %w", gerr)
		}

		// Verify commit timestamp is strictly younger than 7 days.
		tsOut, terr := gitlock.RunGit(ctx, absWT, nil, "show", "-s", "--format=%ct", commitSHA)
		if terr != nil {
			return fmt.Errorf("knowledge: inspect commit %s: %w", commitSHA, terr)
		}
		commitUnix, perr := strconv.ParseInt(strings.TrimSpace(string(tsOut)), 10, 64)
		if perr != nil {
			return fmt.Errorf("knowledge: parse commit timestamp %q: %w", strings.TrimSpace(string(tsOut)), perr)
		}
		age := clock.Now().Unix() - commitUnix
		if age >= FactUndoMaxAgeSec {
			return fmt.Errorf("%w: commit %s age %ds >= %ds", ErrFactUndoTooOld, commitSHA, age, FactUndoMaxAgeSec)
		}

		// Reject multi-parent merge commits.
		parentsOut, perr := gitlock.RunGit(ctx, absWT, nil, "rev-list", "--parents", "-n", "1", commitSHA)
		if perr != nil {
			return fmt.Errorf("knowledge: inspect parents of %s: %w", commitSHA, perr)
		}
		if fields := strings.Fields(string(parentsOut)); len(fields) > 2 {
			return fmt.Errorf("%w: commit %s is a merge commit (%d parents)", ErrFactUndoScopeViolation, commitSHA, len(fields)-1)
		}

		// Verify the commit touched strictly .ace/facts.md (and at least one file).
		filesOut, ferr := gitlock.RunGit(ctx, absWT, nil, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", commitSHA)
		if ferr != nil {
			return fmt.Errorf("knowledge: diff-tree %s: %w", commitSHA, ferr)
		}
		var touched []string
		for _, line := range strings.Split(strings.TrimSpace(string(filesOut)), "\n") {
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
			revertOut, rerr := gitlock.RunGit(ctx, absWT, nil, revertArgs...)
			if rerr != nil {
				detail := strings.TrimSpace(string(revertOut))
				if detail == "" {
					detail = rerr.Error()
				}
				primaryErr := fmt.Errorf("%w: commit %s: %s", ErrFactUndoConflict, commitSHA, detail)
				if revHeadOut, pErr := gitlock.RunGit(ctx, absWT, nil, "rev-parse", "--git-path", "REVERT_HEAD"); pErr == nil {
					revHeadPath := strings.TrimSpace(string(revHeadOut))
					if revHeadPath != "" && !filepath.IsAbs(revHeadPath) {
						revHeadPath = filepath.Join(absWT, revHeadPath)
					}
					if _, serr := os.Stat(revHeadPath); serr == nil {
						if _, abortErr := gitlock.RunGit(ctx, absWT, nil, "revert", "--abort"); abortErr != nil {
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

func hasGitIdentity(ctx context.Context, worktreePath string) bool {
	name, nerr := gitlock.RunGit(ctx, worktreePath, nil, "config", "user.name")
	email, eerr := gitlock.RunGit(ctx, worktreePath, nil, "config", "user.email")
	return nerr == nil && eerr == nil && strings.TrimSpace(string(name)) != "" && strings.TrimSpace(string(email)) != ""
}

// AppendGlobalFact lints entry and atomically appends a ULID-tagged operational fact line
// to <knowledgeDir>/facts.md under a sidecar flock, enforcing MaxGlobalFactEntries and
// MaxGlobalFactsBytes strictly before writing to disk. Returns "global:<ulid>".
func AppendGlobalFact(ctx context.Context, knowledgeDir, entry string, opts LinterOptions) (string, error) {
	return AppendStructuredGlobalFact(ctx, knowledgeDir, entry, FactMetadata{}, opts)
}

// AppendStructuredGlobalFact validates entry and optional FactMetadata, formats a single-line structured fact,
// and atomically appends a ULID-tagged operational fact line to <knowledgeDir>/facts.md under a sidecar flock,
// enforcing MaxGlobalFactEntries and MaxGlobalFactsBytes strictly before writing to disk. Returns "global:<ulid>".
func AppendStructuredGlobalFact(ctx context.Context, knowledgeDir, entry string, meta FactMetadata, opts LinterOptions) (string, error) {
	if err := LintFactEntry(entry, opts); err != nil {
		return "", err
	}
	formatted, err := FormatStructuredFact(entry, meta)
	if err != nil {
		return "", err
	}
	if formatted != strings.TrimSpace(entry) {
		if err := LintFactEntry(formatted, opts); err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(knowledgeDir) == "" {
		return "", fmt.Errorf("%w: empty knowledge dir", ErrInvalidFactEntry)
	}
	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	if merr := os.MkdirAll(absDir, 0o700); merr != nil {
		return "", fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
	}

	clock := opts.Clock
	if clock == nil {
		clock = config.RealClock{}
	}
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	lockPath := filepath.Join(absDir, GlobalFactsFileName+".lock")

	var factRef string
	err = gitlock.WithFileLock(ctx, lockPath, func() error {
		existing := ""
		if data, rerr := os.ReadFile(factsPath); rerr == nil {
			existing = string(data)
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("knowledge: read global facts.md: %w", rerr)
		}

		_, existingCount := parseGlobalFactLines(existing)
		nowUnix := clock.Now().Unix()
		id := ulid.Make().String()
		newLine := fmt.Sprintf("- <!-- ace-fact:id=%s ts=%d --> %s\n", id, nowUnix, formatted)
		updated := appendGlobalFactToContent(existing, newLine)

		if existingCount+1 > MaxGlobalFactEntries || len(updated) > MaxGlobalFactsBytes {
			return fmt.Errorf("%w: global facts.md budget exceeded", ErrKnowledgeBudgetExceeded)
		}
		if werr := procutil.WriteFileAtomic(factsPath, ".ace-global-facts-*.tmp", []byte(updated), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		factRef = "global:" + id
		return nil
	})
	if err != nil {
		return "", err
	}
	return factRef, nil
}

// ListReversibleGlobalFacts reads <knowledgeDir>/facts.md and returns all tagged entries
// strictly younger than FactUndoMaxAgeSec (with ts > 0), sorted newest-first (CreatedAt DESC, ID DESC).
func ListReversibleGlobalFacts(knowledgeDir string, nowUnix int64) ([]GlobalFactEntry, error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return nil, nil
	}
	factsPath := filepath.Join(knowledgeDir, GlobalFactsFileName)
	data, err := os.ReadFile(factsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge: read global facts.md: %w", err)
	}
	parsed, _ := parseGlobalFactLines(string(data))
	var out []GlobalFactEntry
	for _, p := range parsed {
		if p.createdAt > 0 && nowUnix-p.createdAt < FactUndoMaxAgeSec {
			out = append(out, GlobalFactEntry{
				ID:        p.id,
				CreatedAt: p.createdAt,
				Entry:     p.entry,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// UndoGlobalFact removes a single <7-day ULID-tagged fact line from <knowledgeDir>/facts.md.
// factRef must have the canonical form "global:<26-char Crockford Base32 ULID>".
func UndoGlobalFact(ctx context.Context, knowledgeDir, factRef string, clock config.Clock) error {
	id, ok := strings.CutPrefix(factRef, "global:")
	if !ok || !ulidRE.MatchString(id) {
		return fmt.Errorf("%w: invalid global fact ref %q", ErrFactUndoScopeViolation, factRef)
	}
	if strings.TrimSpace(knowledgeDir) == "" {
		return fmt.Errorf("%w: empty knowledge dir", ErrInvalidFactEntry)
	}
	if clock == nil {
		clock = config.RealClock{}
	}
	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	if _, serr := os.Stat(factsPath); errors.Is(serr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrFactUndoNotFound, factRef)
	} else if serr != nil {
		return fmt.Errorf("knowledge: stat global facts.md: %w", serr)
	}

	lockPath := filepath.Join(absDir, GlobalFactsFileName+".lock")
	return gitlock.WithFileLock(ctx, lockPath, func() error {
		data, rerr := os.ReadFile(factsPath)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("%w: %s", ErrFactUndoNotFound, factRef)
			}
			return fmt.Errorf("knowledge: read global facts.md: %w", rerr)
		}
		raw := string(data)
		parsed, _ := parseGlobalFactLines(raw)
		matchIdx := -1
		var matchTS int64
		for _, p := range parsed {
			if p.id == id {
				matchIdx = p.lineIdx
				matchTS = p.createdAt
				break
			}
		}
		if matchIdx < 0 {
			return fmt.Errorf("%w: %s", ErrFactUndoNotFound, factRef)
		}
		age := clock.Now().Unix() - matchTS
		if age >= FactUndoMaxAgeSec {
			return fmt.Errorf("%w: fact %s age %ds >= %ds", ErrFactUndoTooOld, factRef, age, FactUndoMaxAgeSec)
		}

		body := strings.TrimSuffix(raw, "\n")
		lines := strings.Split(body, "\n")
		remaining := append(lines[:matchIdx], lines[matchIdx+1:]...)
		var updated string
		if len(remaining) > 0 {
			updated = strings.Join(remaining, "\n") + "\n"
		}
		if werr := procutil.WriteFileAtomic(factsPath, ".ace-global-facts-*.tmp", []byte(updated), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		return nil
	})
}

func appendGlobalFactToContent(existing, line string) string {
	if strings.TrimSpace(existing) == "" {
		return "# Global Operational Facts\n\n" + FactsHeading + "\n\n" + line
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

func parseGlobalFactLines(content string) (entries []parsedGlobalFact, factLineCount int) {
	if content == "" {
		return nil, 0
	}
	body := strings.TrimSuffix(content, "\n")
	lines := strings.Split(body, "\n")
	for idx, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.HasPrefix(line, "- ") {
			factLineCount++
		}
		m := globalFactLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ts, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			continue
		}
		entries = append(entries, parsedGlobalFact{
			lineIdx:   idx,
			id:        m[1],
			createdAt: ts,
			entry:     m[3],
		})
	}
	return entries, factLineCount
}

// GlobalFactView describes a single bullet entry in <knowledgeDir>/facts.md.
type GlobalFactView struct {
	ID         string       `json:"id"`
	CreatedAt  int64        `json:"created_at"`
	Entry      string       `json:"entry"`
	RawLine    string       `json:"raw_line"`
	Meta       FactMetadata `json:"meta"`
	Reversible bool         `json:"reversible"`
	Deletable  bool         `json:"deletable"`
}

// ParsedFactView describes a single parsed bullet entry in <projectRoot>/.ace/facts.md.
type ParsedFactView struct {
	Text    string       `json:"text"`
	RawLine string       `json:"raw_line"`
	Meta    FactMetadata `json:"meta"`
}

// ListGlobalFacts reads <knowledgeDir>/facts.md and returns all bullet entries ordered newest-first.
// Tagged ULID entries have ID = "global:<ulid>", Deletable = true, and
// Reversible = (createdAt > 0 && nowUnix - createdAt < FactUndoMaxAgeSec).
// Untagged legacy lines have Deletable = false and Reversible = false.
func ListGlobalFacts(knowledgeDir string, nowUnix int64) ([]GlobalFactView, error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return []GlobalFactView{}, nil
	}
	factsPath := filepath.Join(knowledgeDir, GlobalFactsFileName)
	data, err := os.ReadFile(factsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []GlobalFactView{}, nil
		}
		return nil, fmt.Errorf("knowledge: read global facts.md: %w", err)
	}
	raw := string(data)
	if raw == "" {
		return []GlobalFactView{}, nil
	}
	type indexedGlobalFact struct {
		view    GlobalFactView
		lineIdx int
	}
	body := strings.TrimSuffix(raw, "\n")
	lines := strings.Split(body, "\n")
	items := make([]indexedGlobalFact, 0)
	for idx, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		text, meta := ParseStructuredFactLine(line)
		if m := globalFactLineRE.FindStringSubmatch(line); m != nil {
			if ts, perr := strconv.ParseInt(m[2], 10, 64); perr == nil {
				items = append(items, indexedGlobalFact{
					view: GlobalFactView{
						ID:         "global:" + m[1],
						CreatedAt:  ts,
						Entry:      text,
						RawLine:    line,
						Meta:       meta,
						Reversible: ts > 0 && nowUnix-ts < FactUndoMaxAgeSec,
						Deletable:  true,
					},
					lineIdx: idx,
				})
				continue
			}
		}
		items = append(items, indexedGlobalFact{
			view: GlobalFactView{
				Entry:      text,
				RawLine:    line,
				Meta:       meta,
				Reversible: false,
				Deletable:  false,
			},
			lineIdx: idx,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.view.CreatedAt != b.view.CreatedAt {
			return a.view.CreatedAt > b.view.CreatedAt
		}
		if a.view.ID != b.view.ID {
			return a.view.ID > b.view.ID
		}
		return a.lineIdx > b.lineIdx
	})
	out := make([]GlobalFactView, len(items))
	for i := range items {
		out[i] = items[i].view
	}
	return out, nil
}

// DeleteGlobalFact atomically removes a ULID-tagged fact line from <knowledgeDir>/facts.md
// regardless of age, accepting either "<26-char ULID>" or "global:<26-char ULID>".
// It acquires facts.md.lock (LOCK_EX) and rejects symlinks on knowledgeDir, facts.md, or the lockfile.
func DeleteGlobalFact(ctx context.Context, knowledgeDir, id string) error {
	if strings.TrimSpace(knowledgeDir) == "" {
		return ErrKnowledgeDirUnset
	}
	ulidStr := id
	if after, ok := strings.CutPrefix(ulidStr, "global:"); ok {
		ulidStr = after
	}
	if !ulidRE.MatchString(ulidStr) {
		return fmt.Errorf("%w: invalid global fact id %q", ErrFactUndoScopeViolation, id)
	}
	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	exists, evalRoot, err := verifyKnowledgeDirNotSymlink(absDir)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
	}
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	lockPath := filepath.Join(absDir, GlobalFactsFileName+".lock")
	if _, lerr := verifyChildFileNotSymlink(evalRoot, lockPath); lerr != nil {
		return lerr
	}
	factsExists, ferr := verifyChildFileNotSymlink(evalRoot, factsPath)
	if ferr != nil {
		return ferr
	}
	if !factsExists {
		return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
	}

	return gitlock.WithFileLock(ctx, lockPath, func() error {
		dirExists, lockedRoot, derr := verifyKnowledgeDirNotSymlink(absDir)
		if derr != nil {
			return derr
		}
		if !dirExists {
			return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
		}
		fExists, vErr := verifyChildFileNotSymlink(lockedRoot, factsPath)
		if vErr != nil {
			return vErr
		}
		if !fExists {
			return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
		}
		data, rerr := os.ReadFile(factsPath)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
			}
			return fmt.Errorf("knowledge: read global facts.md: %w", rerr)
		}
		raw := string(data)
		parsed, _ := parseGlobalFactLines(raw)
		matchIdx := -1
		for _, p := range parsed {
			if p.id == ulidStr {
				matchIdx = p.lineIdx
				break
			}
		}
		if matchIdx < 0 {
			return fmt.Errorf("%w: %s", ErrFactUndoNotFound, id)
		}
		body := strings.TrimSuffix(raw, "\n")
		lines := strings.Split(body, "\n")
		remaining := append(lines[:matchIdx], lines[matchIdx+1:]...)
		var updated string
		if len(remaining) > 0 {
			updated = strings.Join(remaining, "\n") + "\n"
		}
		if werr := procutil.WriteFileAtomic(factsPath, ".ace-global-facts-*.tmp", []byte(updated), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}
		return nil
	})
}

// RemoveGlobalFactLine atomically removes the exact matching bullet line from
// <knowledgeDir>/facts.md under .knowledge.lock (and facts.md.lock), rejecting symlinks
// on knowledgeDir, lockfiles, and facts.md. Returns (false, nil) when the directory,
// file, or matching bullet line does not exist.
func RemoveGlobalFactLine(knowledgeDir, targetFactLine string) (bool, error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return false, ErrKnowledgeDirUnset
	}
	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return false, fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	exists, evalRoot, err := verifyKnowledgeDirNotSymlink(absDir)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	target := strings.TrimSpace(strings.TrimSuffix(targetFactLine, "\r"))
	if target == "" || strings.ContainsAny(target, "\r\n") || !strings.HasPrefix(target, "- ") {
		return false, nil
	}
	knowLockPath := filepath.Join(absDir, knowledgeLockFileName)
	factsLockPath := filepath.Join(absDir, GlobalFactsFileName+".lock")
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, knowLockPath); lerr != nil {
		return false, lerr
	}
	if _, lerr := verifyChildFileNotSymlink(evalRoot, factsLockPath); lerr != nil {
		return false, lerr
	}
	factsExists, ferr := verifyChildFileNotSymlink(evalRoot, factsPath)
	if ferr != nil {
		return false, ferr
	}
	if !factsExists {
		return false, nil
	}

	removed := false
	err = gitlock.WithFileLock(context.Background(), knowLockPath, func() error {
		return gitlock.WithFileLock(context.Background(), factsLockPath, func() error {
			dirExists, lockedRoot, derr := verifyKnowledgeDirNotSymlink(absDir)
			if derr != nil {
				return derr
			}
			if !dirExists {
				return nil
			}
			fExists, verr := verifyChildFileNotSymlink(lockedRoot, factsPath)
			if verr != nil {
				return verr
			}
			if !fExists {
				return nil
			}
			data, rerr := os.ReadFile(factsPath)
			if rerr != nil {
				if errors.Is(rerr, os.ErrNotExist) {
					return nil
				}
				return fmt.Errorf("knowledge: read global facts.md: %w", rerr)
			}
			updated, matched := removeExactBulletLine(string(data), target, true)
			if !matched {
				return nil
			}
			if werr := procutil.WriteFileAtomic(factsPath, ".ace-global-facts-*.tmp", []byte(updated), 0o644); werr != nil {
				return fmt.Errorf("knowledge: %w", werr)
			}
			removed = true
			return nil
		})
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// FormatGlobalFactText ensures a global operational fact lesson carries the canonical
// "[GN][<DIM>] " prefix (for dimension "INV" or "DOM") without double-prefixing.
func FormatGlobalFactText(dimension, lesson string) string {
	trimmed := strings.TrimSpace(lesson)
	if trimmed == "" {
		return ""
	}
	dim := strings.ToUpper(strings.TrimSpace(dimension))
	if dim != "INV" && dim != "DOM" {
		if strings.HasPrefix(trimmed, "[GN]") {
			return trimmed
		}
		return "[GN] " + trimmed
	}
	prefix := "[GN][" + dim + "] "
	for _, existing := range []string{"[GN][INV]", "[GN][DOM]", "[GN]"} {
		if rest, ok := strings.CutPrefix(trimmed, existing); ok {
			if rest == "" {
				return ""
			}
			if rest[0] == ' ' || rest[0] == '\t' {
				rest = strings.TrimSpace(rest)
				if rest == "" {
					return ""
				}
				return prefix + rest
			}
		}
	}
	return prefix + trimmed
}

// AppendAutoGlobalFact lints an auto-generated global lesson (via LintAutoKnowledgeContent
// and LintFactEntry), applies the "[GN][INV] " or "[GN][DOM] " prefix via FormatGlobalFactText,
// and atomically appends a ULID-tagged structured bullet line to <knowledgeDir>/facts.md
// under .knowledge.lock (and facts.md.lock), enforcing MaxGlobalFactEntries and
// MaxGlobalFactsBytes strictly before writing. Returns the appended bullet line (without
// trailing newline) for direct round-trip archival with RemoveGlobalFactLine.
func AppendAutoGlobalFact(knowledgeDir, dimension, confidence, lesson string) (string, error) {
	if strings.TrimSpace(knowledgeDir) == "" {
		return "", ErrKnowledgeDirUnset
	}
	dim := strings.ToUpper(strings.TrimSpace(dimension))
	var factKind string
	switch dim {
	case "INV":
		factKind = "invariant"
	case "DOM":
		factKind = "hypothesis"
	default:
		return "", fmt.Errorf("%w: invalid global fact dimension %q (must be INV or DOM)", ErrInvalidFactEntry, dimension)
	}
	if err := LintFactEntry(lesson, LinterOptions{}); err != nil {
		return "", err
	}
	if err := LintAutoKnowledgeContent(lesson); err != nil {
		return "", err
	}
	prefixed := FormatGlobalFactText(dim, lesson)
	if prefixed == "" {
		return "", fmt.Errorf("%w: fact entry must be non-empty", ErrInvalidFactEntry)
	}
	if err := LintAutoKnowledgeContent(prefixed); err != nil {
		return "", err
	}
	if err := LintFactEntry(prefixed, LinterOptions{}); err != nil {
		return "", err
	}
	meta := FactMetadata{
		Kind:       factKind,
		Confidence: strings.TrimSpace(confidence),
	}
	formatted, err := FormatStructuredFact(prefixed, meta)
	if err != nil {
		return "", err
	}
	if err := LintFactEntry(formatted, LinterOptions{}); err != nil {
		return "", err
	}

	absDir, err := filepath.Abs(knowledgeDir)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs knowledge dir: %w", err)
	}
	exists, evalRoot, err := verifyKnowledgeDirNotSymlink(absDir)
	if err != nil {
		return "", err
	}
	if !exists {
		if merr := os.MkdirAll(absDir, 0o700); merr != nil {
			return "", fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
		}
		_, evalRoot, err = verifyKnowledgeDirNotSymlink(absDir)
		if err != nil {
			return "", err
		}
	}
	knowLockPath := filepath.Join(absDir, knowledgeLockFileName)
	factsLockPath := filepath.Join(absDir, GlobalFactsFileName+".lock")
	factsPath := filepath.Join(absDir, GlobalFactsFileName)
	if _, lerr := verifyChildFileNotSymlink(evalRoot, knowLockPath); lerr != nil {
		return "", lerr
	}
	if _, lerr := verifyChildFileNotSymlink(evalRoot, factsLockPath); lerr != nil {
		return "", lerr
	}
	if _, ferr := verifyChildFileNotSymlink(evalRoot, factsPath); ferr != nil {
		return "", ferr
	}

	var bulletLine string
	err = gitlock.WithFileLock(context.Background(), knowLockPath, func() error {
		return gitlock.WithFileLock(context.Background(), factsLockPath, func() error {
			dirExists, lockedRoot, derr := verifyKnowledgeDirNotSymlink(absDir)
			if derr != nil {
				return derr
			}
			if !dirExists {
				if merr := os.MkdirAll(absDir, 0o700); merr != nil {
					return fmt.Errorf("knowledge: mkdir knowledge dir: %w", merr)
				}
				_, lockedRoot, derr = verifyKnowledgeDirNotSymlink(absDir)
				if derr != nil {
					return derr
				}
			}
			if _, verr := verifyChildFileNotSymlink(lockedRoot, factsPath); verr != nil {
				return verr
			}
			existing := ""
			if data, rerr := os.ReadFile(factsPath); rerr == nil {
				existing = string(data)
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("knowledge: read global facts.md: %w", rerr)
			}

			_, existingCount := parseGlobalFactLines(existing)
			nowUnix := config.RealClock{}.Now().Unix()
			id := ulid.Make().String()
			line := fmt.Sprintf("- <!-- ace-fact:id=%s ts=%d --> %s", id, nowUnix, formatted)
			updated := appendGlobalFactToContent(existing, line+"\n")

			if existingCount+1 > MaxGlobalFactEntries || len(updated) > MaxGlobalFactsBytes {
				return fmt.Errorf("%w: global facts.md budget exceeded", ErrKnowledgeBudgetExceeded)
			}
			if werr := procutil.WriteFileAtomic(factsPath, ".ace-global-facts-*.tmp", []byte(updated), 0o644); werr != nil {
				return fmt.Errorf("knowledge: %w", werr)
			}
			bulletLine = line
			return nil
		})
	})
	if err != nil {
		return "", err
	}
	return bulletLine, nil
}

// ListProjectFacts reads <rootPath>/.ace/facts.md (if present) strictly within os.Root
// (rejecting symlinks on .ace or .ace/facts.md) and parses every bullet line
// via ParseStructuredFactLine.
func ListProjectFacts(rootPath string) ([]ParsedFactView, error) {
	if strings.TrimSpace(rootPath) == "" {
		return []ParsedFactView{}, nil
	}
	raw, err := readProjectFactsFile(rootPath)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return []ParsedFactView{}, nil
	}
	body := strings.TrimSuffix(raw, "\n")
	lines := strings.Split(body, "\n")
	out := make([]ParsedFactView, 0)
	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		text, meta := ParseStructuredFactLine(trimmed)
		out = append(out, ParsedFactView{
			Text:    text,
			RawLine: line,
			Meta:    meta,
		})
	}
	return out, nil
}

func readProjectFactsFile(projectRoot string) (content string, retErr error) {
	absRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return "", fmt.Errorf("knowledge: abs project root: %w", err)
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("knowledge: open project root: %w", err)
	}
	defer func() {
		if cerr := root.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("knowledge: close project root: %w", cerr))
		}
	}()

	aceExists, err := verifyProjectAceDir(root, absRoot)
	if err != nil {
		return "", err
	}
	if !aceExists {
		return "", nil
	}
	factsExists, err := verifyProjectFactsFile(root, absRoot)
	if err != nil {
		return "", err
	}
	if !factsExists {
		return "", nil
	}
	data, err := root.ReadFile(FactsFileRelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("knowledge: read project facts.md: %w", err)
	}
	return string(data), nil
}

func verifyProjectAceDir(root *os.Root, absRoot string) (bool, error) {
	fi, err := root.Lstat(".ace")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("knowledge: lstat %s: %w", filepath.Join(absRoot, ".ace"), err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, filepath.Join(absRoot, ".ace"))
	}
	if !fi.IsDir() {
		return false, fmt.Errorf("knowledge: %s is not a directory", filepath.Join(absRoot, ".ace"))
	}
	return true, nil
}

func verifyProjectFactsFile(root *os.Root, absRoot string) (bool, error) {
	fi, err := root.Lstat(FactsFileRelPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("knowledge: lstat %s: %w", filepath.Join(absRoot, filepath.FromSlash(FactsFileRelPath)), err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, filepath.Join(absRoot, filepath.FromSlash(FactsFileRelPath)))
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("knowledge: %s is not a regular file", filepath.Join(absRoot, filepath.FromSlash(FactsFileRelPath)))
	}
	return true, nil
}

func writeProjectFactsAtomically(root *os.Root, absRoot, content string) (retErr error) {
	if err := root.Mkdir(".ace", 0o755); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("knowledge: mkdir .ace: %w", err)
		}
		exists, verr := verifyProjectAceDir(root, absRoot)
		if verr != nil {
			return verr
		}
		if !exists {
			return fmt.Errorf("knowledge: %s vanished after ErrExist", filepath.Join(absRoot, ".ace"))
		}
	}
	if _, verr := verifyProjectFactsFile(root, absRoot); verr != nil {
		return verr
	}

	tmpRel := ".ace/.facts.md.tmp." + ulid.Make().String()
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("knowledge: create temp facts.md: %w", err)
	}
	closed := false
	renamed := false
	defer func() {
		if !closed {
			if cerr := f.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("knowledge: close temp facts.md: %w", cerr))
			}
		}
		if !renamed {
			if rerr := root.Remove(tmpRel); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("knowledge: remove temp facts.md: %w", rerr))
			}
		}
	}()

	if _, werr := f.Write([]byte(content)); werr != nil {
		return fmt.Errorf("knowledge: write temp facts.md: %w", werr)
	}
	if serr := f.Sync(); serr != nil {
		return fmt.Errorf("knowledge: sync temp facts.md: %w", serr)
	}
	closed = true
	if cerr := f.Close(); cerr != nil {
		return fmt.Errorf("knowledge: close temp facts.md: %w", cerr)
	}

	if _, verr := verifyProjectFactsFile(root, absRoot); verr != nil {
		return verr
	}
	if rerr := root.Rename(tmpRel, FactsFileRelPath); rerr != nil {
		return fmt.Errorf("knowledge: rename temp facts.md: %w", rerr)
	}
	renamed = true
	return nil
}

func isContainedPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func sameDir(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	if absA == absB {
		return true
	}
	evalA, eErrA := filepath.EvalSymlinks(absA)
	evalB, eErrB := filepath.EvalSymlinks(absB)
	if eErrA == nil && eErrB == nil {
		return evalA == evalB
	}
	return false
}

func verifyKnowledgeDirNotSymlink(absKnow string) (exists bool, evalRoot string, err error) {
	info, lerr := os.Lstat(absKnow)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("knowledge: lstat %s: %w", absKnow, lerr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, "", fmt.Errorf("%w: knowledge dir %s is a symlink", ErrSymlinkRejected, absKnow)
	}
	if !info.IsDir() {
		return false, "", fmt.Errorf("knowledge: %s is not a directory", absKnow)
	}
	resolved, eerr := filepath.EvalSymlinks(absKnow)
	if eerr != nil {
		return false, "", fmt.Errorf("knowledge: eval symlinks %s: %w", absKnow, eerr)
	}
	return true, resolved, nil
}

func verifyChildDirNotSymlink(evalRoot, childDir string) (exists bool, err error) {
	info, lerr := os.Lstat(childDir)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("knowledge: lstat %s: %w", childDir, lerr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, childDir)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%w: %s is not a directory", ErrSymlinkRejected, childDir)
	}
	resolved, eerr := filepath.EvalSymlinks(childDir)
	if eerr != nil {
		return false, fmt.Errorf("knowledge: eval symlinks %s: %w", childDir, eerr)
	}
	if !isContainedPath(evalRoot, resolved) {
		return false, fmt.Errorf("%w: %s resolves outside %s", ErrSymlinkRejected, childDir, evalRoot)
	}
	return true, nil
}

func verifyChildFileNotSymlink(evalRoot, childFile string) (exists bool, err error) {
	info, lerr := os.Lstat(childFile)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("knowledge: lstat %s: %w", childFile, lerr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s is a symlink", ErrSymlinkRejected, childFile)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s is not a regular file", ErrSymlinkRejected, childFile)
	}
	resolved, eerr := filepath.EvalSymlinks(childFile)
	if eerr != nil {
		return false, fmt.Errorf("knowledge: eval symlinks %s: %w", childFile, eerr)
	}
	if !isContainedPath(evalRoot, resolved) {
		return false, fmt.Errorf("%w: %s resolves outside %s", ErrSymlinkRejected, childFile, evalRoot)
	}
	return true, nil
}
