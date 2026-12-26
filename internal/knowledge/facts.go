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

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

var (
	commitSHARE      = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	ulidRE           = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	globalFactLineRE = regexp.MustCompile(`^- <!-- ace-fact:id=([0-9A-HJKMNP-TV-Z]{26}) ts=([0-9]+) --> (.*)$`)
)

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
		commonDir, gerr := gitlock.ResolveGitCommonDir(ctx, absWT)
		if gerr != nil {
			return fmt.Errorf("knowledge: %w", gerr)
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
		if werr := procutil.WriteFileAtomic(factsPath, ".ace-facts-*.tmp", []byte(updated), 0o644); werr != nil {
			return fmt.Errorf("knowledge: %w", werr)
		}

		return gitlock.WithRepoRefLock(ctx, commonDir, func() error {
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
	if err := LintFactEntry(entry, opts); err != nil {
		return "", err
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
	trimmedEntry := strings.TrimSpace(entry)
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
		newLine := fmt.Sprintf("- <!-- ace-fact:id=%s ts=%d --> %s\n", id, nowUnix, trimmedEntry)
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
