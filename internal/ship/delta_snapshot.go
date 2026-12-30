package ship

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/gitlock"
)

const (
	// MaxDeltaLineCountBytes skips untracked files strictly larger than 2 MiB from
	// added-line accounting (matching the shadow checkpoint file-size ceiling).
	MaxDeltaLineCountBytes int64 = 2 * 1024 * 1024
	// MaxDeltaFingerprintBytes bounds how many leading bytes of a single changed file
	// are streamed into the workspace fingerprint so huge artifacts stay cheap.
	MaxDeltaFingerprintBytes int64 = 8 * 1024 * 1024
	// MaxDeltaASTFileBytes skips .go files strictly larger than 1 MiB from AST parsing.
	MaxDeltaASTFileBytes int64 = 1024 * 1024
	// MaxDeltaASTCacheFiles bounds the number of Go files whose symbol ranges are cached
	// on one snapshot so peak memory stays well under 100 MiB.
	MaxDeltaASTCacheFiles = 64
	// MaxDeltaASTCacheBytes bounds the total source bytes retained by the Go AST cache.
	MaxDeltaASTCacheBytes int64 = 8 * 1024 * 1024
	// deltaFingerprintVersion prefixes the workspace fingerprint input stream.
	deltaFingerprintVersion = "ace-worktree-delta-v1"
)

// deltaSkippedDirNames are directory segments never reported as untracked delta paths.
var deltaSkippedDirNames = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"result":       true,
}

// GoSymbolRange describes the 1-based inclusive line span of one Go declaration.
type GoSymbolRange struct {
	Name      string
	Kind      string
	StartLine int
	EndLine   int
}

// WorktreeDeltaSnapshot is an immutable post-turn view of the worktree delta against a
// baseline tree: sorted changed paths, diff line accounting, a deterministic workspace
// fingerprint, and a lazily populated, bounded Go AST symbol cache.
//
// The snapshot is safe for concurrent use; callers must never mutate the exported
// slices, and CloneChangedPaths exists for defensive copying.
type WorktreeDeltaSnapshot struct {
	WorktreePath         string
	HeadSHA              string
	PreTreeSHA           string
	PostTreeSHA          string
	ChangedPaths         []string
	DiffAddedLines       int
	DiffDeletedLines     int
	DiffTotalLines       int
	WorkspaceFingerprint string

	mu            sync.Mutex
	astCache      map[string][]GoSymbolRange
	astCacheBytes int64
}

// CaptureWorktreeDeltaSnapshot captures an immutable delta snapshot for worktreePath in a
// single git-locked pass. preTreeSHA is the baseline tree (the pre-turn shadow tree); when
// empty, the current HEAD commit is used, falling back to git's canonical empty tree for
// unborn repositories.
//
// Tracked changes come from `git diff --numstat --no-renames <base>` and untracked,
// non-ignored files from `git ls-files --others --exclude-standard`. Untracked paths under
// .git/node_modules/target/result are dropped entirely; untracked files larger than 2 MiB
// or non-UTF-8 are still listed in ChangedPaths but contribute zero added lines.
func CaptureWorktreeDeltaSnapshot(ctx context.Context, worktreePath, preTreeSHA string) (*WorktreeDeltaSnapshot, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return nil, errors.New("ship: worktreePath is required")
	}
	var snap *WorktreeDeltaSnapshot
	err := gitlock.WithWorktreeLock(ctx, worktreePath, func() error {
		s, serr := captureWorktreeDeltaSnapshotLocked(ctx, worktreePath, preTreeSHA, "")
		if serr != nil {
			return serr
		}
		snap = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// captureWorktreeDeltaSnapshotLocked performs the delta capture; callers must already hold
// the worktree lock (gitlock.WithWorktreeLock).
func captureWorktreeDeltaSnapshotLocked(ctx context.Context, worktreePath, preTreeSHA, postTreeSHA string) (*WorktreeDeltaSnapshot, error) {
	headSHA, err := resolveHeadCommitSHA(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSpace(preTreeSHA)
	if base == "" {
		base = headSHA
	}
	if base == "" {
		base = EmptyTreeSHA
	}

	pathSet := make(map[string]struct{})
	added, deleted, err := collectTrackedDelta(ctx, worktreePath, base, pathSet)
	if err != nil {
		return nil, err
	}
	untrackedAdded, err := collectUntrackedDelta(ctx, worktreePath, pathSet)
	if err != nil {
		return nil, err
	}
	added += untrackedAdded

	changed := make([]string, 0, len(pathSet))
	for p := range pathSet {
		changed = append(changed, p)
	}
	sort.Strings(changed)

	snap := &WorktreeDeltaSnapshot{
		WorktreePath:     worktreePath,
		HeadSHA:          headSHA,
		PreTreeSHA:       base,
		PostTreeSHA:      postTreeSHA,
		ChangedPaths:     changed,
		DiffAddedLines:   added,
		DiffDeletedLines: deleted,
		DiffTotalLines:   added + deleted,
		astCache:         make(map[string][]GoSymbolRange),
	}
	fingerprint, err := computeWorkspaceFingerprint(worktreePath, headSHA, changed)
	if err != nil {
		return nil, err
	}
	snap.WorkspaceFingerprint = fingerprint
	return snap, nil
}

// collectTrackedDelta appends the paths reported by `git diff --numstat --no-renames` to
// pathSet and returns the aggregate added/deleted line counts. Binary entries ("-") count
// as zero lines but are still reported as changed paths.
func collectTrackedDelta(ctx context.Context, worktreePath, base string, pathSet map[string]struct{}) (added, deleted int, err error) {
	out, err := runGit(ctx, worktreePath, nil, "diff", "--numstat", "--no-renames", "-z", base)
	if err != nil {
		return 0, 0, err
	}
	for _, entry := range splitNUL(out) {
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "\t", 3)
		if len(parts) != 3 {
			return 0, 0, fmt.Errorf("ship: unexpected numstat entry %q", entry)
		}
		if parts[0] != "-" {
			n, convErr := strconv.Atoi(parts[0])
			if convErr != nil {
				return 0, 0, fmt.Errorf("ship: parse numstat added count %q: %w", parts[0], convErr)
			}
			added += n
		}
		if parts[1] != "-" {
			n, convErr := strconv.Atoi(parts[1])
			if convErr != nil {
				return 0, 0, fmt.Errorf("ship: parse numstat deleted count %q: %w", parts[1], convErr)
			}
			deleted += n
		}
		rel := normalizeDeltaPath(parts[2])
		if rel == "" {
			continue
		}
		pathSet[rel] = struct{}{}
	}
	return added, deleted, nil
}

// collectUntrackedDelta appends untracked non-ignored paths to pathSet and returns the
// added-line total for UTF-8 untracked files within the size ceiling.
func collectUntrackedDelta(ctx context.Context, worktreePath string, pathSet map[string]struct{}) (int, error) {
	out, err := runGit(ctx, worktreePath, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return 0, err
	}
	added := 0
	for _, raw := range splitNUL(out) {
		rel := normalizeDeltaPath(raw)
		if rel == "" || isDeltaSkippedPath(rel) {
			continue
		}
		// Paths already reported by `git diff --numstat` (for example untracked files that
		// are present in the pre-turn shadow tree) already contributed their line counts.
		if _, seen := pathSet[rel]; seen {
			continue
		}
		pathSet[rel] = struct{}{}
		lines, counted, cerr := countDeltaFileLines(filepath.Join(worktreePath, filepath.FromSlash(rel)), MaxDeltaLineCountBytes)
		if cerr != nil {
			return 0, cerr
		}
		if counted {
			added += lines
		}
	}
	return added, nil
}

// countDeltaFileLines counts lines of a regular UTF-8 text file within maxBytes. It reports
// counted=false for missing paths, directories, symlinks, oversized files, and binaries.
func countDeltaFileLines(fullPath string, maxBytes int64) (int, bool, error) {
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("ship: lstat %s: %w", fullPath, err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return 0, false, nil
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("ship: read %s: %w", fullPath, err)
	}
	if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return 0, false, nil
	}
	lines := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		lines++
	}
	return lines, true, nil
}

// computeWorkspaceFingerprint derives a deterministic 64-hex SHA-256 over the HEAD SHA and
// the sorted changed paths with their on-disk size and content digests. Downstream consumers
// can compare fingerprints to detect workspace drift without re-walking the tree.
func computeWorkspaceFingerprint(worktreePath, headSHA string, changed []string) (string, error) {
	h := sha256.New()
	if _, err := fmt.Fprintf(h, "%s\nhead=%s\n", deltaFingerprintVersion, headSHA); err != nil {
		return "", fmt.Errorf("ship: fingerprint header: %w", err)
	}
	for _, rel := range changed {
		digest, size, err := deltaFileDigest(filepath.Join(worktreePath, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		if _, err := fmt.Fprintf(h, "path=%s\nsize=%d\ndigest=%s\n", rel, size, digest); err != nil {
			return "", fmt.Errorf("ship: fingerprint entry %s: %w", rel, err)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// deltaFileDigest returns a deterministic digest and byte size for one changed path.
// Missing paths (deletions) digest as "deleted"; symlinks digest their target; regular
// files stream up to MaxDeltaFingerprintBytes of content.
func deltaFileDigest(fullPath string) (string, int64, error) {
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "deleted", 0, nil
		}
		return "", 0, fmt.Errorf("ship: lstat %s: %w", fullPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(fullPath)
		if rerr != nil {
			return "", 0, fmt.Errorf("ship: readlink %s: %w", fullPath, rerr)
		}
		sum := sha256.Sum256([]byte(target))
		return "symlink:" + hex.EncodeToString(sum[:]), 0, nil
	}
	if info.IsDir() {
		return "dir", 0, nil
	}
	if !info.Mode().IsRegular() {
		return "special:" + info.Mode().String(), info.Size(), nil
	}
	file, oerr := os.Open(fullPath)
	if oerr != nil {
		if errors.Is(oerr, os.ErrNotExist) {
			return "deleted", 0, nil
		}
		return "", 0, fmt.Errorf("ship: open %s: %w", fullPath, oerr)
	}
	digest, derr := digestOpenFile(file, info.Size())
	cerr := file.Close()
	if derr != nil {
		return "", 0, derr
	}
	if cerr != nil {
		return "", 0, fmt.Errorf("ship: close %s: %w", fullPath, cerr)
	}
	return digest, info.Size(), nil
}

// digestOpenFile streams up to MaxDeltaFingerprintBytes from file into a SHA-256 digest.
func digestOpenFile(file *os.File, size int64) (string, error) {
	remaining := size
	if remaining > MaxDeltaFingerprintBytes {
		remaining = MaxDeltaFingerprintBytes
	}
	h := sha256.New()
	buf := make([]byte, 64*1024)
	var read int64
	for read < remaining {
		chunk := remaining - read
		if chunk > int64(len(buf)) {
			chunk = int64(len(buf))
		}
		n, rerr := file.Read(buf[:chunk])
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return "", fmt.Errorf("ship: hash %s: %w", file.Name(), werr)
			}
			read += int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return "", fmt.Errorf("ship: read %s: %w", file.Name(), rerr)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CloneChangedPaths returns a defensive copy of the snapshot's changed paths.
func (s *WorktreeDeltaSnapshot) CloneChangedPaths() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.ChangedPaths)
}

// SymbolsForGoFile lazily parses relPath (relative to WorktreePath) once and returns the
// sorted type/func/method line ranges. Results are cached per path so repeated calls do not
// re-read or re-parse the file even if it later changes on disk. Paths that escape
// WorktreePath (including ".." traversal and symlink escapes) fail with ErrUnsafePath.
func (s *WorktreeDeltaSnapshot) SymbolsForGoFile(relPath string) ([]GoSymbolRange, error) {
	full, key, err := s.resolveGoFilePath(relPath)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.astCache == nil {
		s.astCache = make(map[string][]GoSymbolRange)
	}
	if cached, ok := s.astCache[key]; ok {
		out := slices.Clone(cached)
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()

	info, err := os.Lstat(full)
	if err != nil {
		return nil, fmt.Errorf("ship: lstat %s: %w", key, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("ship: %s is not a regular file", key)
	}
	if info.Size() > MaxDeltaASTFileBytes {
		return nil, fmt.Errorf("ship: %s exceeds %d byte Go AST parse limit", key, MaxDeltaASTFileBytes)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, full, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("ship: parse %s: %w", key, err)
	}
	symbols := extractGoSymbols(fset, file)

	s.mu.Lock()
	if len(s.astCache) < MaxDeltaASTCacheFiles && s.astCacheBytes+info.Size() <= MaxDeltaASTCacheBytes {
		s.astCache[key] = slices.Clone(symbols)
		s.astCacheBytes += info.Size()
	}
	s.mu.Unlock()
	return symbols, nil
}

// resolveGoFilePath validates relPath against the snapshot root and returns the absolute
// path plus its normalized slash-separated cache key.
func (s *WorktreeDeltaSnapshot) resolveGoFilePath(relPath string) (string, string, error) {
	if s == nil {
		return "", "", errors.New("ship: nil worktree delta snapshot")
	}
	root := strings.TrimSpace(s.WorktreePath)
	if root == "" {
		return "", "", fmt.Errorf("%w: empty worktree path", ErrUnsafePath)
	}
	raw := strings.TrimSpace(relPath)
	if raw == "" {
		return "", "", fmt.Errorf("%w: empty path", ErrUnsafePath)
	}
	cleaned := filepath.Clean(filepath.FromSlash(raw))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: %s", ErrUnsafePath, relPath)
	}
	cleanRoot := filepath.Clean(root)
	full := filepath.Join(cleanRoot, cleaned)
	rel, err := filepath.Rel(cleanRoot, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: %s", ErrUnsafePath, relPath)
	}
	key := filepath.ToSlash(rel)
	if !strings.HasSuffix(key, ".go") {
		return "", "", fmt.Errorf("ship: %s is not a Go source file", key)
	}
	// Reject symlinked escapes when both root and target resolve on disk.
	resolvedRoot, rootErr := filepath.EvalSymlinks(cleanRoot)
	if rootErr != nil {
		if errors.Is(rootErr, os.ErrNotExist) {
			return full, key, nil
		}
		return "", "", fmt.Errorf("ship: resolve worktree root %s: %w", cleanRoot, rootErr)
	}
	resolvedFull, fullErr := filepath.EvalSymlinks(full)
	if fullErr != nil {
		if errors.Is(fullErr, os.ErrNotExist) {
			return full, key, nil
		}
		return "", "", fmt.Errorf("ship: resolve %s: %w", key, fullErr)
	}
	resolvedRel, relErr := filepath.Rel(resolvedRoot, resolvedFull)
	if relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: %s", ErrUnsafePath, relPath)
	}
	return full, key, nil
}

// extractGoSymbols collects sorted type/func/method line ranges from a parsed Go file.
func extractGoSymbols(fset *token.FileSet, file *ast.File) []GoSymbolRange {
	symbols := make([]GoSymbolRange, 0, len(file.Decls))
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			kind := "func"
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				if recv := receiverTypeName(d.Recv.List[0].Type); recv != "" {
					name = recv + "." + name
				}
			}
			symbols = append(symbols, GoSymbolRange{
				Name:      name,
				Kind:      kind,
				StartLine: fset.Position(d.Pos()).Line,
				EndLine:   fset.Position(d.End()).Line,
			})
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				symbols = append(symbols, GoSymbolRange{
					Name:      ts.Name.Name,
					Kind:      "type",
					StartLine: fset.Position(ts.Pos()).Line,
					EndLine:   fset.Position(ts.End()).Line,
				})
			}
		}
	}
	sort.Slice(symbols, func(i, j int) bool {
		if symbols[i].StartLine != symbols[j].StartLine {
			return symbols[i].StartLine < symbols[j].StartLine
		}
		if symbols[i].EndLine != symbols[j].EndLine {
			return symbols[i].EndLine < symbols[j].EndLine
		}
		if symbols[i].Name != symbols[j].Name {
			return symbols[i].Name < symbols[j].Name
		}
		return symbols[i].Kind < symbols[j].Kind
	})
	return symbols
}

// receiverTypeName unwraps a method receiver expression to its base type identifier.
func receiverTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverTypeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return receiverTypeName(t.X)
	case *ast.IndexListExpr:
		return receiverTypeName(t.X)
	case *ast.ParenExpr:
		return receiverTypeName(t.X)
	default:
		return ""
	}
}

// resolveHeadCommitSHA returns the HEAD commit SHA, or "" for an unborn repository
// (a repository with no commits yet).
func resolveHeadCommitSHA(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		if isUnbornHeadError(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// isUnbornHeadError reports whether a rev-parse failure means HEAD has no commits yet.
func isUnbornHeadError(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"needed a single revision",
		"unknown revision",
		"not a valid object name",
		"bad revision",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// normalizeDeltaPath slash-normalizes a git-reported path and strips leading "./" or "/".
func normalizeDeltaPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(p)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return p
}

// isDeltaSkippedPath reports whether any segment of relSlash is a build/VCS artifact dir.
func isDeltaSkippedPath(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if deltaSkippedDirNames[seg] {
			return true
		}
	}
	return false
}
