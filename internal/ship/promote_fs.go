package ship

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/gitlock"
)

const promotedWorktreeCleanupTimeout = 15 * time.Second

// PromotedWorktreePath returns the canonical managed worktree path for a promoted
// session, sanitizing projectID and sessionID with the same ref-segment rules used
// by PreparePromotedWorktreeWithOptions.
func PromotedWorktreePath(worktreesRoot, projectID, sessionID string) string {
	return filepath.Join(worktreesRoot, sanitizeRefSegment(projectID), sanitizeRefSegment(sessionID))
}

// PromoteOptions configures optional behaviors during PreparePromotedWorktreeWithOptions.
type PromoteOptions struct {
	WorktreeInclude *WorktreeIncludeOptions
}

// PromotedWorktreeResult reports the created worktree, branch, imported regular files,
// policy-guarded worktreeinclude files, and entries skipped safely via os.Lstat or PathAuthorizer.
type PromotedWorktreeResult struct {
	WorktreePath         string
	Branch               string
	ImportedFiles        []string
	CopiedFiles          []string
	SkippedSymlinks      []string
	SkippedDenied        []string
	SkippedOversized     []string
	SkippedNonRegular    []string
	WorktreeIncludeBytes int64
}

// PreparePromotedWorktree creates branch ace/<sessionID> worktree under WithRepoRefLock
// and copies regular files from scratchDir into <worktree>/.ace-scratch-imported/ using
// os.Lstat so symlinks and non-regular files are never followed or copied.
func PreparePromotedWorktree(
	ctx context.Context,
	repoRoot, worktreesRoot, projectID, sessionID, scratchDir string,
) (PromotedWorktreeResult, error) {
	return PreparePromotedWorktreeWithOptions(ctx, repoRoot, worktreesRoot, projectID, sessionID, scratchDir, PromoteOptions{})
}

// PreparePromotedWorktreeWithOptions creates branch ace/<sessionID> worktree under
// WithRepoRefLock, optionally applies policy-guarded .worktreeinclude file copies, and
// copies regular files from scratchDir into <worktree>/.ace-scratch-imported/.
func PreparePromotedWorktreeWithOptions(
	ctx context.Context,
	repoRoot, worktreesRoot, projectID, sessionID, scratchDir string,
	opts PromoteOptions,
) (PromotedWorktreeResult, error) {
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(worktreesRoot) == "" ||
		strings.TrimSpace(projectID) == "" || strings.TrimSpace(sessionID) == "" {
		return PromotedWorktreeResult{}, errors.New("ship: repoRoot, worktreesRoot, projectID, and sessionID are required")
	}
	safeSID := sanitizeRefSegment(sessionID)
	branch := "ace/" + safeSID
	worktreePath := PromotedWorktreePath(worktreesRoot, projectID, sessionID)

	gitCommonDir, err := resolveGitCommonDir(ctx, repoRoot)
	if err != nil {
		return PromotedWorktreeResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(worktreePath), 0o700); err != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: mkdir worktree parent: %w", err)
	}
	if err := gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		_, aerr := runGit(ctx, repoRoot, nil, "worktree", "add", "-b", branch, worktreePath, "HEAD")
		return aerr
	}); err != nil {
		return PromotedWorktreeResult{}, err
	}

	res := PromotedWorktreeResult{
		WorktreePath:      worktreePath,
		Branch:            branch,
		ImportedFiles:     []string{},
		CopiedFiles:       []string{},
		SkippedSymlinks:   []string{},
		SkippedDenied:     []string{},
		SkippedOversized:  []string{},
		SkippedNonRegular: []string{},
	}

	if opts.WorktreeInclude != nil {
		incRes, ierr := ApplyWorktreeInclude(ctx, repoRoot, worktreePath, *opts.WorktreeInclude)
		if ierr != nil {
			rollbackErr := rollbackPromotedWorktree(ctx, repoRoot, gitCommonDir, worktreePath, branch)
			return PromotedWorktreeResult{}, errors.Join(ierr, rollbackErr)
		}
		res.CopiedFiles = incRes.CopiedFiles
		res.SkippedSymlinks = append(res.SkippedSymlinks, incRes.SkippedSymlinks...)
		res.SkippedDenied = incRes.SkippedDenied
		res.SkippedOversized = incRes.SkippedOversized
		res.SkippedNonRegular = incRes.SkippedNonRegular
		res.WorktreeIncludeBytes = incRes.TotalBytes
	}

	if strings.TrimSpace(scratchDir) == "" {
		sort.Strings(res.SkippedSymlinks)
		return res, nil
	}
	scratchInfo, lerr := os.Lstat(scratchDir)
	if errors.Is(lerr, os.ErrNotExist) {
		sort.Strings(res.SkippedSymlinks)
		return res, nil
	}
	if lerr != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: lstat scratch dir: %w", lerr)
	}
	if scratchInfo.Mode()&os.ModeSymlink != 0 || !scratchInfo.IsDir() {
		res.SkippedSymlinks = append(res.SkippedSymlinks, ".")
		sort.Strings(res.SkippedSymlinks)
		return res, nil
	}

	importRoot := filepath.Join(worktreePath, ScratchImportDirName)
	if irInfo, irErr := os.Lstat(importRoot); irErr == nil {
		if irInfo.Mode()&os.ModeSymlink != 0 || !irInfo.IsDir() {
			return PromotedWorktreeResult{}, fmt.Errorf("%w: %s already exists as symlink or non-directory", ErrUnsafePath, ScratchImportDirName)
		}
	} else if !errors.Is(irErr, os.ErrNotExist) {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: lstat import root: %w", irErr)
	}
	absImportRoot, airErr := filepath.Abs(importRoot)
	if airErr != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: abs import root: %w", airErr)
	}
	walkErr := filepath.WalkDir(scratchDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if path == scratchDir {
			return nil
		}
		rel, rerr := filepath.Rel(scratchDir, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)

		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("ship: lstat scratch entry %s: %w", relSlash, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			res.SkippedSymlinks = append(res.SkippedSymlinks, relSlash)
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			res.SkippedSymlinks = append(res.SkippedSymlinks, relSlash)
			return nil
		}

		dst, derr := safeJoinWithin(absImportRoot, relSlash)
		if derr != nil {
			return derr
		}
		if verr := verifyNoSymlinkComponents(absImportRoot, relSlash); verr != nil {
			return verr
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fmt.Errorf("ship: mkdir scratch import parent: %w", err)
		}
		if err := copyRegularFileNoFollow(path, dst, info.Mode().Perm()); err != nil {
			return err
		}
		res.ImportedFiles = append(res.ImportedFiles, relSlash)
		return nil
	})
	if walkErr != nil {
		return PromotedWorktreeResult{}, walkErr
	}
	sort.Strings(res.ImportedFiles)
	sort.Strings(res.SkippedSymlinks)
	return res, nil
}

func rollbackPromotedWorktree(ctx context.Context, repoRoot, gitCommonDir, worktreePath, branch string) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), promotedWorktreeCleanupTimeout)
	defer cancel()

	var rollbackErr error
	if err := gitlock.WithRepoRefLock(cleanCtx, gitCommonDir, func() error {
		var innerErr error
		if _, rerr := runGit(cleanCtx, repoRoot, nil, "worktree", "remove", "--force", worktreePath); rerr != nil {
			if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("ship: rollback remove worktree dir %s: %w", worktreePath, rmErr))
			}
			if _, perr := runGit(cleanCtx, repoRoot, nil, "worktree", "prune"); perr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("ship: rollback worktree prune: %w", perr))
			}
		} else if _, serr := os.Lstat(worktreePath); serr == nil {
			if rmErr := os.RemoveAll(worktreePath); rmErr != nil {
				innerErr = errors.Join(innerErr, fmt.Errorf("ship: rollback remove leftover worktree dir %s: %w", worktreePath, rmErr))
			}
		}
		if _, berr := runGit(cleanCtx, repoRoot, nil, "branch", "-D", branch); berr != nil {
			innerErr = errors.Join(innerErr, fmt.Errorf("ship: rollback delete branch %s: %w", branch, berr))
		}
		return innerErr
	}); err != nil {
		rollbackErr = err
	}
	return rollbackErr
}

func copyRegularFileNoFollow(src, dst string, mode fs.FileMode) (retErr error) {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("ship: open regular scratch file %s: %w", src, err)
	}
	defer func() {
		if cerr := in.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("ship: close scratch source %s: %w", src, cerr))
		}
	}()
	stat, err := in.Stat()
	if err != nil {
		return fmt.Errorf("ship: fstat scratch source %s: %w", src, err)
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrUnsafePath, src)
	}

	cleanMode := mode & 0o755
	if cleanMode == 0 {
		cleanMode = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, cleanMode)
	if err != nil {
		return fmt.Errorf("ship: create imported file %s: %w", dst, err)
	}
	closed := false
	defer func() {
		if !closed {
			if cerr := out.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("ship: close imported file %s: %w", dst, cerr))
			}
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("ship: copy scratch file %s: %w", src, err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("ship: sync imported file %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		closed = true
		return fmt.Errorf("ship: close imported file %s: %w", dst, err)
	}
	closed = true
	return nil
}

func safeJoinWithin(root, relSlash string) (string, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(relSlash))
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("ship: abs root: %w", err)
	}
	joined := filepath.Join(absRoot, cleanRel)
	relCheck, err := filepath.Rel(absRoot, joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	return joined, nil
}

// verifyNoSymlinkComponents checks os.Lstat on every prefix directory strictly inside
// absRoot down to filepath.Dir(target) so neither os.Remove nor os.MkdirAll ever traverses
// a symlinked intermediate directory outside absRoot.
func verifyNoSymlinkComponents(absRoot, relSlash string) error {
	target, err := safeJoinWithin(absRoot, relSlash)
	if err != nil {
		return err
	}
	cleanRoot := filepath.Clean(absRoot)
	parent := filepath.Dir(target)
	if parent == cleanRoot {
		return nil
	}
	relParent, err := filepath.Rel(cleanRoot, parent)
	if err != nil {
		return fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	if relParent == "." {
		return nil
	}
	cur := cleanRoot
	for _, seg := range strings.Split(filepath.ToSlash(relParent), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
		}
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			return nil
		}
		if lerr != nil {
			return fmt.Errorf("ship: lstat path component %s: %w", cur, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink directory component %s", ErrUnsafePath, cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: non-directory component %s", ErrUnsafePath, cur)
		}
	}
	return nil
}

func pruneEmptyParents(stopDir, dir string) {
	absStop := filepath.Clean(stopDir)
	cur := filepath.Clean(dir)
	for cur != absStop && strings.HasPrefix(cur, absStop+string(filepath.Separator)) {
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		cur = filepath.Dir(cur)
	}
}

func sanitizeRefSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "default"
	}
	return out
}

func splitNUL(s string) []string {
	if s == "" {
		return nil
	}
	raw := strings.Split(s, "\x00")
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if r != "" {
			out = append(out, filepath.ToSlash(r))
		}
	}
	return out
}

func stringSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[it] = true
	}
	return m
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
