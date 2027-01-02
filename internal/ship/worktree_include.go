package ship

import (
	"bytes"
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
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// WorktreeIncludeFileName is the repository-root configuration file declaring
	// gitignored file globs eligible for policy-guarded copying into managed worktrees.
	WorktreeIncludeFileName = ".worktreeinclude"
	// DefaultWorktreeIncludeMaxFileBytes caps any single copied file at 4 MiB.
	DefaultWorktreeIncludeMaxFileBytes int64 = 4 * 1024 * 1024
	// DefaultWorktreeIncludeMaxTotalBytes caps total copied bytes per worktree at 32 MiB.
	DefaultWorktreeIncludeMaxTotalBytes int64 = 32 * 1024 * 1024
	// DefaultWorktreeIncludeMaxFiles caps the number of copied files per worktree at 512.
	DefaultWorktreeIncludeMaxFiles = 512

	maxWorktreeIncludeConfigBytes int64 = 1 * 1024 * 1024
)

// Sentinel errors returned by worktreeinclude parsing and application.
var (
	ErrWorktreeIncludeNilAuthorizer  = errors.New("ship: worktreeinclude requires non-nil PathAuthorizer")
	ErrInvalidWorktreeIncludePattern = errors.New("ship: invalid worktreeinclude pattern")
)

// PathAuthorizer checks whether a file path is authorized for read or write access.
// Returning a non-nil error denies access to that path.
type PathAuthorizer func(path string) error

// WorktreeIncludeOptions configures policy-guarded copying of gitignored files
// matched by .worktreeinclude and ExtraPatterns into a managed worktree.
type WorktreeIncludeOptions struct {
	ExtraPatterns []string
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxFiles      int
	Authorizer    PathAuthorizer
}

// WorktreeIncludeResult reports copied and skipped paths from ApplyWorktreeInclude.
type WorktreeIncludeResult struct {
	CopiedFiles       []string
	SkippedSymlinks   []string
	SkippedDenied     []string
	SkippedOversized  []string
	SkippedNonRegular []string
	TotalBytes        int64
}

// ParseWorktreeIncludePatterns reads <repoRoot>/.worktreeinclude (if present, refusing
// symlinks and non-regular files via OpenFileNoFollowReadOnly), strips comments and blank
// lines, merges extraPatterns, and validates every pattern against path escape, NUL bytes,
// invisible Unicode, and malformed glob syntax.
func ParseWorktreeIncludePatterns(repoRoot string, extraPatterns []string) ([]string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, errors.New("ship: repoRoot is required")
	}
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("ship: abs repoRoot: %w", err)
	}

	var rawPatterns []string
	cfgPath := filepath.Join(absRepo, WorktreeIncludeFileName)
	filePatterns, err := readWorktreeIncludeFile(cfgPath)
	if err != nil {
		return nil, err
	}
	rawPatterns = append(rawPatterns, filePatterns...)
	rawPatterns = append(rawPatterns, extraPatterns...)

	seen := make(map[string]bool, len(rawPatterns))
	out := make([]string, 0, len(rawPatterns))
	for _, raw := range rawPatterns {
		pat, ok, perr := normalizeAndValidateWorktreePattern(raw)
		if perr != nil {
			return nil, perr
		}
		if !ok || seen[pat] {
			continue
		}
		seen[pat] = true
		out = append(out, pat)
	}
	return out, nil
}

func readWorktreeIncludeFile(cfgPath string) (patterns []string, retErr error) {
	linfo, lerr := os.Lstat(cfgPath)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil, nil
	}
	if lerr != nil {
		return nil, fmt.Errorf("ship: lstat %s: %w", WorktreeIncludeFileName, lerr)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s must not be a symlink", ErrUnsafePath, WorktreeIncludeFileName)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s must be a regular file", ErrUnsafePath, WorktreeIncludeFileName)
	}

	f, err := procutil.OpenFileNoFollowReadOnly(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s must not be a symlink", ErrUnsafePath, WorktreeIncludeFileName)
		}
		return nil, fmt.Errorf("ship: open %s: %w", WorktreeIncludeFileName, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("ship: close %s: %w", WorktreeIncludeFileName, cerr))
		}
	}()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ship: fstat %s: %w", WorktreeIncludeFileName, err)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s must be a regular file", ErrUnsafePath, WorktreeIncludeFileName)
	}
	if err := procutil.VerifySameFileIdentity(linfo, finfo); err != nil {
		return nil, fmt.Errorf("%w: %s identity changed during read: %v", ErrUnsafePath, WorktreeIncludeFileName, err)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxWorktreeIncludeConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("ship: read %s: %w", WorktreeIncludeFileName, err)
	}
	if int64(len(raw)) > maxWorktreeIncludeConfigBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidWorktreeIncludePattern, WorktreeIncludeFileName, maxWorktreeIncludeConfigBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, fmt.Errorf("%w: %s contains NUL byte", ErrInvalidWorktreeIncludePattern, WorktreeIncludeFileName)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: %s contains invalid UTF-8", ErrInvalidWorktreeIncludePattern, WorktreeIncludeFileName)
	}

	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if rep := procutil.InspectInvisibleUnicode(line); rep.Count > 0 {
			return nil, fmt.Errorf("%w: %s line %d contains invisible or control Unicode (%s)",
				ErrInvalidWorktreeIncludePattern, WorktreeIncludeFileName, i+1, strings.Join(rep.Categories, ","))
		}
		cleaned := stripWorktreeIncludeComment(line)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}
		out = append(out, cleaned)
	}
	return out, nil
}

func stripWorktreeIncludeComment(line string) string {
	trimmedLeft := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmedLeft, "#") {
		return ""
	}
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '#' && i > 0 && (line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return line
}

func normalizeAndValidateWorktreePattern(raw string) (string, bool, error) {
	if strings.ContainsRune(raw, 0) {
		return "", false, fmt.Errorf("%w: pattern contains NUL byte", ErrInvalidWorktreeIncludePattern)
	}
	if !utf8.ValidString(raw) {
		return "", false, fmt.Errorf("%w: pattern contains invalid UTF-8", ErrInvalidWorktreeIncludePattern)
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", false, fmt.Errorf("%w: pattern must not contain newline characters", ErrInvalidWorktreeIncludePattern)
	}
	if rep := procutil.InspectInvisibleUnicode(raw); rep.Count > 0 {
		return "", false, fmt.Errorf("%w: pattern contains invisible or control Unicode (%s)",
			ErrInvalidWorktreeIncludePattern, strings.Join(rep.Categories, ","))
	}

	pat := strings.TrimSpace(raw)
	if pat == "" {
		return "", false, nil
	}
	if strings.HasPrefix(pat, "/") || filepath.IsAbs(pat) {
		return "", false, fmt.Errorf("%w: absolute pattern %q is forbidden", ErrInvalidWorktreeIncludePattern, pat)
	}
	if strings.Contains(pat, "..") || hasEscapedDotDotSegment(pat) {
		return "", false, fmt.Errorf("%w: escaping pattern %q containing \"..\" is forbidden", ErrInvalidWorktreeIncludePattern, pat)
	}

	for strings.HasPrefix(pat, "./") {
		pat = strings.TrimPrefix(pat, "./")
	}
	if pat == "" || pat == "." {
		return "", false, fmt.Errorf("%w: degenerate pattern %q", ErrInvalidWorktreeIncludePattern, raw)
	}
	if strings.HasSuffix(pat, "/") {
		base := strings.TrimRight(pat, "/")
		if base == "" || base == "." {
			return "", false, fmt.Errorf("%w: degenerate directory pattern %q", ErrInvalidWorktreeIncludePattern, raw)
		}
		pat = base + "/**"
	}
	if err := glob.ValidateGlob(pat); err != nil {
		return "", false, fmt.Errorf("%w: %q: %v", ErrInvalidWorktreeIncludePattern, pat, err)
	}
	return pat, true, nil
}

func hasEscapedDotDotSegment(pat string) bool {
	for _, seg := range strings.Split(pat, "/") {
		if unescapeGlobSegment(seg) == ".." {
			return true
		}
	}
	return false
}

func unescapeGlobSegment(seg string) string {
	if !strings.ContainsRune(seg, '\\') {
		return seg
	}
	var b strings.Builder
	b.Grow(len(seg))
	escaped := false
	for _, r := range seg {
		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		b.WriteRune(r)
	}
	if escaped {
		b.WriteRune('\\')
	}
	return b.String()
}

func emptyWorktreeIncludeResult() WorktreeIncludeResult {
	return WorktreeIncludeResult{
		CopiedFiles:       []string{},
		SkippedSymlinks:   []string{},
		SkippedDenied:     []string{},
		SkippedOversized:  []string{},
		SkippedNonRegular: []string{},
	}
}

// ApplyWorktreeInclude copies gitignored files in repoRoot matching .worktreeinclude
// and opts.ExtraPatterns into worktreePath under strict symlink, non-regular, size/count,
// and fail-closed PathAuthorizer guards.
func ApplyWorktreeInclude(
	ctx context.Context,
	repoRoot, worktreePath string,
	opts WorktreeIncludeOptions,
) (WorktreeIncludeResult, error) {
	res := emptyWorktreeIncludeResult()
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(worktreePath) == "" {
		return res, errors.New("ship: repoRoot and worktreePath are required")
	}
	if opts.MaxFileBytes < 0 || opts.MaxTotalBytes < 0 || opts.MaxFiles < 0 {
		return res, errors.New("ship: worktreeinclude size and file limits must be >= 0")
	}

	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return res, fmt.Errorf("ship: abs repoRoot: %w", err)
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return res, fmt.Errorf("ship: abs worktreePath: %w", err)
	}
	repoInfo, err := os.Lstat(absRepo)
	if err != nil {
		return res, fmt.Errorf("ship: lstat repoRoot: %w", err)
	}
	if repoInfo.Mode()&os.ModeSymlink != 0 || !repoInfo.IsDir() {
		return res, fmt.Errorf("%w: repoRoot %s must be a non-symlink directory", ErrUnsafePath, absRepo)
	}
	wtInfo, err := os.Lstat(absWT)
	if err != nil {
		return res, fmt.Errorf("ship: lstat worktreePath: %w", err)
	}
	if wtInfo.Mode()&os.ModeSymlink != 0 || !wtInfo.IsDir() {
		return res, fmt.Errorf("%w: worktreePath %s must be a non-symlink directory", ErrUnsafePath, absWT)
	}
	if os.SameFile(repoInfo, wtInfo) {
		return res, fmt.Errorf("%w: repoRoot and worktreePath must be distinct directories", ErrUnsafePath)
	}

	patterns, err := ParseWorktreeIncludePatterns(absRepo, opts.ExtraPatterns)
	if err != nil {
		return res, err
	}
	if len(patterns) == 0 {
		return res, nil
	}

	rawIgnored, err := runGit(ctx, absRepo, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return res, err
	}
	candidates := splitNUL(rawIgnored)
	if len(candidates) == 0 {
		return res, nil
	}
	return applyWorktreeIncludeCandidates(ctx, absRepo, absWT, patterns, candidates, opts)
}

type worktreeEntryStatus uint8

const (
	entryOK worktreeEntryStatus = iota
	entryMissing
	entrySymlink
	entryNonRegular
	entryOversized
)

func applyWorktreeIncludeCandidates(
	ctx context.Context,
	absRepo, absWT string,
	patterns, candidates []string,
	opts WorktreeIncludeOptions,
) (WorktreeIncludeResult, error) {
	res := emptyWorktreeIncludeResult()
	maxFileBytes := opts.MaxFileBytes
	if maxFileBytes == 0 {
		maxFileBytes = DefaultWorktreeIncludeMaxFileBytes
	}
	maxTotalBytes := opts.MaxTotalBytes
	if maxTotalBytes == 0 {
		maxTotalBytes = DefaultWorktreeIncludeMaxTotalBytes
	}
	maxFiles := opts.MaxFiles
	if maxFiles == 0 {
		maxFiles = DefaultWorktreeIncludeMaxFiles
	}

	sortedCands := append([]string(nil), candidates...)
	sort.Strings(sortedCands)

	seen := make(map[string]bool, len(sortedCands))
	matched := make([]string, 0, len(sortedCands))
	for _, rawRel := range sortedCands {
		rel := filepath.ToSlash(rawRel)
		if rel == "" || seen[rel] || !isSafeWorktreeIncludeCandidate(rel) {
			continue
		}
		seen[rel] = true
		ok, merr := matchesAnyWorktreePattern(patterns, rel, absRepo)
		if merr != nil {
			return res, merr
		}
		if ok {
			matched = append(matched, rel)
		}
	}
	if len(matched) == 0 {
		return res, nil
	}
	if opts.Authorizer == nil {
		return res, ErrWorktreeIncludeNilAuthorizer
	}

	for _, rel := range matched {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		srcPath, serr := safeJoinWithin(absRepo, rel)
		if serr != nil {
			return res, serr
		}
		dstPath, derr := safeJoinWithin(absWT, rel)
		if derr != nil {
			return res, derr
		}

		srcInfo, srcStatus, ierr := inspectSourceCandidate(absRepo, rel, srcPath)
		if ierr != nil {
			return res, ierr
		}
		switch srcStatus {
		case entryMissing:
			continue
		case entrySymlink:
			res.SkippedSymlinks = append(res.SkippedSymlinks, rel)
			continue
		case entryNonRegular:
			res.SkippedNonRegular = append(res.SkippedNonRegular, rel)
			continue
		}

		dstStatus, dierr := inspectDestCandidate(absWT, rel, dstPath)
		if dierr != nil {
			return res, dierr
		}
		switch dstStatus {
		case entrySymlink:
			res.SkippedSymlinks = append(res.SkippedSymlinks, rel)
			continue
		case entryNonRegular:
			res.SkippedNonRegular = append(res.SkippedNonRegular, rel)
			continue
		}

		if err := opts.Authorizer(srcPath); err != nil {
			res.SkippedDenied = append(res.SkippedDenied, rel)
			continue
		}
		if err := opts.Authorizer(dstPath); err != nil {
			res.SkippedDenied = append(res.SkippedDenied, rel)
			continue
		}

		if len(res.CopiedFiles) >= maxFiles {
			res.SkippedOversized = append(res.SkippedOversized, rel)
			continue
		}
		if srcInfo.Size() > maxFileBytes || res.TotalBytes+srcInfo.Size() > maxTotalBytes {
			res.SkippedOversized = append(res.SkippedOversized, rel)
			continue
		}

		data, mode, rStatus, rerr := readWorktreeIncludeSource(srcPath, srcInfo, maxFileBytes, maxTotalBytes-res.TotalBytes)
		if rerr != nil {
			return res, rerr
		}
		switch rStatus {
		case entryMissing:
			continue
		case entrySymlink:
			res.SkippedSymlinks = append(res.SkippedSymlinks, rel)
			continue
		case entryNonRegular:
			res.SkippedNonRegular = append(res.SkippedNonRegular, rel)
			continue
		case entryOversized:
			res.SkippedOversized = append(res.SkippedOversized, rel)
			continue
		}

		dirStatus, merr := ensureDestParentDirsNoSymlink(absWT, rel, dstPath)
		if merr != nil {
			return res, merr
		}
		switch dirStatus {
		case entrySymlink:
			res.SkippedSymlinks = append(res.SkippedSymlinks, rel)
			continue
		case entryNonRegular:
			res.SkippedNonRegular = append(res.SkippedNonRegular, rel)
			continue
		}

		if err := procutil.WriteFileAtomic(dstPath, ".ace-wtinc-*.tmp", data, mode); err != nil {
			return res, fmt.Errorf("ship: write worktreeinclude file %s: %w", rel, err)
		}
		res.CopiedFiles = append(res.CopiedFiles, rel)
		res.TotalBytes += int64(len(data))
	}

	sort.Strings(res.CopiedFiles)
	sort.Strings(res.SkippedSymlinks)
	sort.Strings(res.SkippedDenied)
	sort.Strings(res.SkippedOversized)
	sort.Strings(res.SkippedNonRegular)
	return res, nil
}

func isSafeWorktreeIncludeCandidate(rel string) bool {
	if rel == "" || strings.ContainsRune(rel, 0) || !utf8.ValidString(rel) {
		return false
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return false
	}
	segs := strings.Split(rel, "/")
	if len(segs) == 0 || segs[0] == ".git" {
		return false
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func matchesAnyWorktreePattern(patterns []string, rel, absRepo string) (bool, error) {
	for _, pat := range patterns {
		ok, err := glob.MatchGlobstar(pat, rel)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	srcPath, err := safeJoinWithin(absRepo, rel)
	if err != nil {
		return false, nil
	}
	info, lerr := os.Lstat(srcPath)
	if lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}
	for _, pat := range patterns {
		ok, merr := matchesNonGlobstarDirPrefix(pat, rel)
		if merr != nil {
			return false, merr
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func matchesNonGlobstarDirPrefix(pat, rel string) (bool, error) {
	patSegs := strings.Split(pat, "/")
	relSegs := strings.Split(rel, "/")
	if len(relSegs) == 0 || len(patSegs) <= len(relSegs) {
		return false, nil
	}
	prefixSegs := patSegs[:len(relSegs)]
	for _, seg := range prefixSegs {
		if seg == "**" {
			return false, nil
		}
	}
	return glob.MatchGlobstar(strings.Join(prefixSegs, "/"), rel)
}

func inspectSourceCandidate(absRepo, rel, srcPath string) (os.FileInfo, worktreeEntryStatus, error) {
	segs := strings.Split(rel, "/")
	cur := filepath.Clean(absRepo)
	for _, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil, entryMissing, nil
		}
		if err != nil {
			return nil, entryOK, fmt.Errorf("ship: lstat source ancestor %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, entrySymlink, nil
		}
		if !info.IsDir() {
			return nil, entryNonRegular, nil
		}
	}

	info, err := os.Lstat(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, entryMissing, nil
	}
	if err != nil {
		return nil, entryOK, fmt.Errorf("ship: lstat source %s: %w", srcPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, entrySymlink, nil
	}
	if !info.Mode().IsRegular() {
		return nil, entryNonRegular, nil
	}
	return info, entryOK, nil
}

func inspectDestCandidate(absWT, rel, dstPath string) (worktreeEntryStatus, error) {
	segs := strings.Split(rel, "/")
	cur := filepath.Clean(absWT)
	for _, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return entryOK, nil
		}
		if err != nil {
			return entryOK, fmt.Errorf("ship: lstat destination ancestor %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return entrySymlink, nil
		}
		if !info.IsDir() {
			return entryNonRegular, nil
		}
	}

	info, err := os.Lstat(dstPath)
	if errors.Is(err, os.ErrNotExist) {
		return entryOK, nil
	}
	if err != nil {
		return entryOK, fmt.Errorf("ship: lstat destination %s: %w", dstPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return entrySymlink, nil
	}
	if !info.Mode().IsRegular() {
		return entryNonRegular, nil
	}
	return entryOK, nil
}

func readWorktreeIncludeSource(
	srcPath string,
	expected os.FileInfo,
	maxFileBytes, remainingTotal int64,
) (data []byte, mode fs.FileMode, status worktreeEntryStatus, retErr error) {
	f, err := procutil.OpenFileNoFollowReadOnly(srcPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, entryMissing, nil
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, entrySymlink, nil
		}
		return nil, 0, entryOK, fmt.Errorf("ship: open worktreeinclude source %s: %w", srcPath, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("ship: close worktreeinclude source %s: %w", srcPath, cerr))
		}
	}()

	actual, err := f.Stat()
	if err != nil {
		return nil, 0, entryOK, fmt.Errorf("ship: fstat worktreeinclude source %s: %w", srcPath, err)
	}
	if !actual.Mode().IsRegular() {
		return nil, 0, entryNonRegular, nil
	}
	if err := procutil.VerifySameFileIdentity(expected, actual); err != nil {
		return nil, 0, entryOK, fmt.Errorf("%w: worktreeinclude source %s identity changed: %v", ErrUnsafePath, srcPath, err)
	}
	if actual.Size() > maxFileBytes || actual.Size() > remainingTotal {
		return nil, 0, entryOversized, nil
	}

	readCap := maxFileBytes
	if remainingTotal < readCap {
		readCap = remainingTotal
	}
	raw, err := io.ReadAll(io.LimitReader(f, readCap+1))
	if err != nil {
		return nil, 0, entryOK, fmt.Errorf("ship: read worktreeinclude source %s: %w", srcPath, err)
	}
	if int64(len(raw)) > readCap {
		return nil, 0, entryOversized, nil
	}
	return raw, sanitizeWorktreeIncludeMode(actual.Mode()), entryOK, nil
}

func sanitizeWorktreeIncludeMode(mode fs.FileMode) fs.FileMode {
	clean := mode.Perm() & 0o755
	if clean == 0 {
		return 0o644
	}
	return clean
}

func ensureDestParentDirsNoSymlink(absWT, rel, dstPath string) (worktreeEntryStatus, error) {
	segs := strings.Split(rel, "/")
	cur := filepath.Clean(absWT)
	for _, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return entryOK, fmt.Errorf("ship: mkdir worktreeinclude dir %s: %w", cur, mkErr)
			}
			info, err = os.Lstat(cur)
			if err != nil {
				return entryOK, fmt.Errorf("ship: lstat created dir %s: %w", cur, err)
			}
		} else if err != nil {
			return entryOK, fmt.Errorf("ship: lstat worktreeinclude dir %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return entrySymlink, nil
		}
		if !info.IsDir() {
			return entryNonRegular, nil
		}
	}

	info, err := os.Lstat(dstPath)
	if errors.Is(err, os.ErrNotExist) {
		return entryOK, nil
	}
	if err != nil {
		return entryOK, fmt.Errorf("ship: lstat destination %s: %w", dstPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return entrySymlink, nil
	}
	if !info.Mode().IsRegular() {
		return entryNonRegular, nil
	}
	return entryOK, nil
}
