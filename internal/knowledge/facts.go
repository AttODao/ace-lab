package knowledge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/procutil"
)

var commitSHARE = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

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
