package ship

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/oklog/ulid/v2"
)

func (m *CheckpointManager) newShadowIndexPath() (string, func(), error) {
	dir := m.runtimeDir
	if strings.TrimSpace(dir) == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("ship: mkdir runtime dir: %w", err)
	}
	p := filepath.Join(dir, "ACE_SHADOW_INDEX-"+ulid.Make().String())
	cleanup := func() {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	return p, cleanup, nil
}

func (m *CheckpointManager) writeShadowTree(
	ctx context.Context,
	worktreePath string,
	preUntracked map[string]bool,
	includeUntracked []string,
) (treeSHA string, skipped []string, retErr error) {
	shadowPath, cleanup, err := m.newShadowIndexPath()
	if err != nil {
		return "", nil, err
	}
	defer cleanup()

	submodules, err := detectSubmodules(ctx, worktreePath)
	if err != nil {
		return "", nil, err
	}

	env := []string{"GIT_INDEX_FILE=" + shadowPath}
	headTree, err := resolveHeadTreeSHA(ctx, worktreePath)
	if err != nil {
		return "", nil, err
	}
	if _, err := runGit(ctx, worktreePath, env, "read-tree", headTree); err != nil {
		return "", nil, err
	}

	trackedOut, err := runGit(ctx, worktreePath, nil, "ls-files", "-z")
	if err != nil {
		return "", nil, err
	}

	skippedSet := make(map[string]bool)
	addSkip := func(p string) {
		if !skippedSet[p] {
			skippedSet[p] = true
			skipped = append(skipped, p)
		}
	}

	toAdd, toRemove, err := partitionShadowCandidates(worktreePath, splitNUL(trackedOut), preUntracked, includeUntracked, submodules, addSkip)
	if err != nil {
		return "", nil, err
	}
	if err := scanSkippedWorktreeArtifacts(worktreePath, submodules, addSkip); err != nil {
		return "", nil, err
	}
	treeSHA, err = applyShadowIndexDiff(ctx, worktreePath, env, toAdd, toRemove)
	if err != nil {
		return "", nil, err
	}
	sort.Strings(skipped)
	return treeSHA, skipped, nil
}

func partitionShadowCandidates(
	worktreePath string,
	tracked []string,
	preUntracked map[string]bool,
	includeUntracked []string,
	submodules map[string]bool,
	addSkip func(string),
) (toAdd []string, toRemove []string, err error) {
	candidateSet := make(map[string]bool)
	for _, p := range tracked {
		candidateSet[p] = true
	}
	for _, p := range includeUntracked {
		if !preUntracked[p] {
			candidateSet[p] = true
		}
	}

	for _, rel := range sortedKeys(candidateSet) {
		skip, serr := shouldSkipWorkingPath(worktreePath, rel, submodules)
		if serr != nil {
			return nil, nil, serr
		}
		if skip {
			addSkip(rel)
			toRemove = append(toRemove, rel)
			continue
		}
		full := filepath.Join(worktreePath, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		if errors.Is(lerr, os.ErrNotExist) {
			toRemove = append(toRemove, rel)
			continue
		}
		if lerr != nil {
			return nil, nil, fmt.Errorf("ship: lstat %s: %w", rel, lerr)
		}
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			toAdd = append(toAdd, rel)
		}
	}
	return toAdd, toRemove, nil
}

// scanSkippedWorktreeArtifacts walks the worktree to record any skipped untracked artifacts
// (e.g. >2 MiB binary, node_modules/, target/, build/, .gradle/, *.apk, *.img, result symlink,
// submodules) in skipped_paths_json without staging them.
func scanSkippedWorktreeArtifacts(worktreePath string, submodules map[string]bool, addSkip func(string)) error {
	if werr := filepath.WalkDir(worktreePath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == worktreePath {
			return nil
		}
		rel, rerr := filepath.Rel(worktreePath, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == ".git" || strings.HasPrefix(relSlash, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if isSkippedDirName(d.Name()) || submodules[relSlash] {
				addSkip(relSlash + "/")
				return filepath.SkipDir
			}
			if _, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil {
				addSkip(relSlash + "/")
				return filepath.SkipDir
			}
			return nil
		}
		if isSkippedFile(relSlash, d.Name(), d.Type()) {
			addSkip(relSlash)
			return nil
		}
		info, ierr := os.Lstat(path)
		if ierr != nil {
			return ierr
		}
		if info.Mode().IsRegular() && info.Size() > MaxCheckpointFileBytes {
			addSkip(relSlash)
		}
		return nil
	}); werr != nil {
		return fmt.Errorf("ship: scan skipped paths: %w", werr)
	}
	return nil
}

func applyShadowIndexDiff(ctx context.Context, worktreePath string, env, toAdd, toRemove []string) (string, error) {
	if len(toRemove) > 0 {
		args := append([]string{"update-index", "--force-remove", "--"}, toRemove...)
		if _, err := runGit(ctx, worktreePath, env, args...); err != nil {
			return "", err
		}
	}
	if len(toAdd) > 0 {
		args := append([]string{"update-index", "--add", "--"}, toAdd...)
		if _, err := runGit(ctx, worktreePath, env, args...); err != nil {
			return "", err
		}
	}
	out, err := runGit(ctx, worktreePath, env, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func existingNonSkippedPaths(worktreePath string, paths []string, submodules map[string]bool) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil, fmt.Errorf("ship: abs worktree: %w", err)
	}
	var out []string
	for _, rel := range paths {
		rel = filepath.ToSlash(rel)
		if _, serr := safeJoinWithin(absWT, rel); serr != nil {
			continue
		}
		if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
			continue
		}
		full := filepath.Join(absWT, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return nil, fmt.Errorf("ship: lstat prior path %s: %w", rel, lerr)
		}
		if info.IsDir() {
			continue
		}
		skip, skerr := shouldSkipWorkingPath(worktreePath, rel, submodules)
		if skerr != nil {
			return nil, skerr
		}
		if skip {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

func resolveGitCommonDir(ctx context.Context, dir string) (string, error) {
	common, err := gitlock.ResolveGitCommonDir(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitCommandFailed, err)
	}
	return common, nil
}

func resolveHeadTreeSHA(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		// Unborn repository (no commits yet) maps to the canonical empty tree.
		return EmptyTreeSHA, nil
	}
	return strings.TrimSpace(out), nil
}

func listUntrackedFiles(ctx context.Context, worktreePath string) ([]string, error) {
	out, err := runGit(ctx, worktreePath, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func listTreePaths(ctx context.Context, worktreePath, treeSHA string) ([]string, error) {
	if treeSHA == "" || treeSHA == EmptyTreeSHA {
		return nil, nil
	}
	out, err := runGit(ctx, worktreePath, nil, "ls-tree", "-r", "-z", "--name-only", treeSHA)
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func diffTreeNames(ctx context.Context, worktreePath, preTree, postTree string) ([]string, error) {
	if preTree == "" {
		preTree = EmptyTreeSHA
	}
	if postTree == "" {
		postTree = EmptyTreeSHA
	}
	if preTree == postTree {
		return []string{}, nil
	}
	out, err := runGit(ctx, worktreePath, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", preTree, postTree)
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func detectSubmodules(ctx context.Context, worktreePath string) (map[string]bool, error) {
	subs := make(map[string]bool)
	out, err := runGit(ctx, worktreePath, nil, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	for _, entry := range splitNUL(out) {
		if strings.HasPrefix(entry, "160000 ") {
			_, path, ok := strings.Cut(entry, "\t")
			if ok && path != "" {
				subs[filepath.ToSlash(path)] = true
			}
		}
	}
	return subs, nil
}

func isSkippedDirName(name string) bool {
	switch name {
	case "node_modules", "target", "build", ".gradle":
		return true
	default:
		return false
	}
}

func isSkippedFile(relSlash, baseName string, mode fs.FileMode) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if isSkippedDirName(seg) {
			return true
		}
	}
	if strings.HasSuffix(baseName, ".apk") || strings.HasSuffix(baseName, ".img") {
		return true
	}
	if baseName == "result" && mode&os.ModeSymlink != 0 {
		return true
	}
	return false
}

func shouldSkipWorkingPath(worktreePath, relSlash string, submodules map[string]bool) (bool, error) {
	if submodules[relSlash] {
		return true, nil
	}
	for sub := range submodules {
		if strings.HasPrefix(relSlash, sub+"/") {
			return true, nil
		}
	}
	full := filepath.Join(worktreePath, filepath.FromSlash(relSlash))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ship: lstat %s: %w", relSlash, err)
	}
	if isSkippedFile(relSlash, filepath.Base(relSlash), info.Mode()) {
		return true, nil
	}
	if info.IsDir() {
		return true, nil
	}
	if info.Mode().IsRegular() && info.Size() > MaxCheckpointFileBytes {
		return true, nil
	}
	return false, nil
}

func runGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	out, err := gitlock.RunGit(ctx, dir, extraEnv, args...)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrGitCommandFailed, err)
	}
	return string(out), nil
}

func isPathInSkippedSet(relSlash string, skippedSet map[string]bool) bool {
	if skippedSet[relSlash] {
		return true
	}
	for sp := range skippedSet {
		if strings.HasSuffix(sp, "/") && strings.HasPrefix(relSlash, sp) {
			return true
		}
	}
	return false
}
