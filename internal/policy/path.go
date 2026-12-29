package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
)

const (
	maxSymlinkHops  = 40
	maxResolveSteps = 4096
)

func (b *Broker) resolveHomeDir() string {
	if b.homeDir != "" {
		return b.homeDir
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.Getenv("HOME")
}

func (b *Broker) expandTilde(p string) string {
	home := b.resolveHomeDir()
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func (b *Broker) resolveStartPath(baseDir, rawPath string) (string, error) {
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("%w: invalid empty or NUL path", ErrPolicyDenied)
	}
	if strings.ContainsRune(baseDir, 0) {
		return "", fmt.Errorf("%w: invalid base dir containing NUL", ErrPolicyDenied)
	}
	expanded := b.expandTilde(rawPath)
	if filepath.IsAbs(expanded) {
		return expanded, nil
	}
	if baseDir == "" {
		var err error
		baseDir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("%w: getwd: %v", ErrPolicyDenied, err)
		}
	} else if !filepath.IsAbs(baseDir) {
		var err error
		baseDir, err = filepath.Abs(baseDir)
		if err != nil {
			return "", fmt.Errorf("%w: abs base dir: %v", ErrPolicyDenied, err)
		}
	}
	return baseDir + string(filepath.Separator) + expanded, nil
}

// ResolveCanonicalPath resolves rawPath relative to baseDir using left-to-right symlink resolution
// (handling relative, absolute, chained, cyclic, and dangling-leaf symlinks without prematurely
// collapsing "link/..").
func (b *Broker) ResolveCanonicalPath(baseDir, rawPath string) (string, error) {
	canon, _, err := b.resolveCanonicalPathWithLogical(baseDir, rawPath)
	return canon, err
}

// resolveCanonicalPathWithLogical resolves rawPath relative to baseDir and returns both the
// final symlink-resolved canonical path and all distinct cleaned logical paths encountered
// (the pre-symlink cleaned absolute path and any pre-hop logical paths before symlink expansion).
func (b *Broker) resolveCanonicalPathWithLogical(baseDir, rawPath string) (string, []string, error) {
	start, err := b.resolveStartPath(baseDir, rawPath)
	if err != nil {
		return "", nil, err
	}

	preSymlink := filepath.Clean(start)
	logicalPaths := []string{preSymlink}
	seenLogical := map[string]struct{}{preSymlink: {}}
	addLogical := func(p string) {
		c := filepath.Clean(p)
		if _, ok := seenLogical[c]; !ok {
			seenLogical[c] = struct{}{}
			logicalPaths = append(logicalPaths, c)
		}
	}

	resolved := string(filepath.Separator)
	pending := splitRawSegments(start)
	hops := 0
	steps := 0

	for len(pending) > 0 {
		steps++
		if steps > maxResolveSteps {
			return "", nil, fmt.Errorf("%w: path resolution step limit exceeded for %q", ErrPolicyDenied, rawPath)
		}
		seg := pending[0]
		pending = pending[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, seg)
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			resolved = next
			continue
		}
		if err != nil {
			// %w keeps errors.Is(err, syscall.ENAMETOOLONG) working for callers such as
			// shell argument checks that must distinguish over-long components from
			// genuine path denials.
			return "", nil, fmt.Errorf("%w: lstat %q: %w", ErrPolicyDenied, next, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if len(pending) > 0 {
				addLogical(next + string(filepath.Separator) + strings.Join(pending, string(filepath.Separator)))
			} else {
				addLogical(next)
			}
			hops++
			if hops > maxSymlinkHops {
				return "", nil, fmt.Errorf("%w: symlink loop resolving %q", ErrPolicyDenied, rawPath)
			}
			target, rerr := os.Readlink(next)
			if rerr != nil {
				return "", nil, fmt.Errorf("%w: readlink %q: %v", ErrPolicyDenied, next, rerr)
			}
			targetSegs := splitRawSegments(target)
			if filepath.IsAbs(target) {
				resolved = string(filepath.Separator)
			}
			combined := make([]string, 0, len(targetSegs)+len(pending))
			combined = append(combined, targetSegs...)
			combined = append(combined, pending...)
			pending = combined
			continue
		}
		resolved = next
	}
	return filepath.Clean(resolved), logicalPaths, nil
}

func splitRawSegments(p string) []string {
	return strings.Split(filepath.ToSlash(p), "/")
}

func isWithinDir(candidate, dir string) bool {
	if dir == "" {
		return false
	}
	cleanCand := filepath.Clean(candidate)
	cleanDir := filepath.Clean(dir)
	if cleanCand == cleanDir {
		return true
	}
	if cleanDir == string(filepath.Separator) {
		return strings.HasPrefix(cleanCand, string(filepath.Separator))
	}
	return strings.HasPrefix(cleanCand, cleanDir+string(filepath.Separator))
}

func (b *Broker) matchesDenyGlobs(canonPath string) (bool, string, error) {
	slashCand := filepath.ToSlash(canonPath)
	denyList := b.cfg.Approvals.DenyGlobs
	if len(denyList) == 0 {
		denyList = config.DefaultDenyGlobs
	}
	for _, pat := range denyList {
		expandedPat := filepath.ToSlash(b.expandTilde(pat))
		ok, err := glob.MatchGlobstar(expandedPat, slashCand)
		if err != nil {
			return false, "", fmt.Errorf("%w: invalid deny glob %q: %v", ErrPolicyDenied, pat, err)
		}
		if ok {
			return true, pat, nil
		}
	}
	return false, "", nil
}

func (b *Broker) matchesAnyDenyGlobs(canonPath string, logicalPaths []string) (bool, string, error) {
	if denied, pat, err := b.matchesDenyGlobs(canonPath); err != nil || denied {
		return denied, pat, err
	}
	for _, lp := range logicalPaths {
		if lp == canonPath {
			continue
		}
		if denied, pat, err := b.matchesDenyGlobs(lp); err != nil || denied {
			return denied, pat, err
		}
	}
	return false, "", nil
}

func isGitSensitivePath(canonPath string) bool {
	slash := filepath.ToSlash(filepath.Clean(canonPath))
	if ok, err := glob.MatchGlobstar("**/.git/config", slash); err == nil && ok {
		return true
	}
	if ok, err := glob.MatchGlobstar("**/.git/hooks/**", slash); err == nil && ok {
		return true
	}
	return strings.HasSuffix(slash, "/.git/config") ||
		slash == ".git/config" ||
		strings.Contains(slash, "/.git/hooks/") ||
		strings.HasSuffix(slash, "/.git/hooks") ||
		strings.HasPrefix(slash, ".git/hooks/") ||
		slash == ".git/hooks"
}

func (b *Broker) isDaemonProtectedDir(canonPath string, includeKnowledge bool) (bool, string) {
	if b.configDir != "" {
		canonCfg, err := b.ResolveCanonicalPath("", b.configDir)
		if err == nil && isWithinDir(canonPath, canonCfg) {
			return true, "daemon config dir"
		}
	}
	if b.cfg.DataDir != "" {
		canonDB, err := b.ResolveCanonicalPath("", filepath.Join(b.cfg.DataDir, "db"))
		if err == nil && isWithinDir(canonPath, canonDB) {
			return true, "daemon db dir"
		}
	}
	if includeKnowledge {
		if b.cfg.KnowledgeDir != "" {
			canonK, err := b.ResolveCanonicalPath("", b.cfg.KnowledgeDir)
			if err == nil && isWithinDir(canonPath, canonK) {
				return true, "knowledge dir"
			}
		}
		if b.cfg.VendorSkillsDir != "" {
			canonV, err := b.ResolveCanonicalPath("", b.cfg.VendorSkillsDir)
			if err == nil && isWithinDir(canonPath, canonV) {
				return true, "vendor skills dir"
			}
		}
	}
	return false, ""
}

func (b *Broker) canonicalSkillsMountDir(sessionCtx SessionContext) (string, bool) {
	if strings.TrimSpace(sessionCtx.SkillsMountDir) == "" {
		return "", false
	}
	cleaned := filepath.Clean(sessionCtx.SkillsMountDir)
	if cleaned == "." || cleaned == string(filepath.Separator) {
		return "", false
	}
	canon, err := b.ResolveCanonicalPath("", cleaned)
	if err != nil || canon == "" || canon == string(filepath.Separator) {
		return "", false
	}
	return canon, true
}

func (b *Broker) isAllowedReadRoot(sessionCtx SessionContext, canonPath string) bool {
	if sessionCtx.WorktreePath != "" {
		if canonWT, err := b.ResolveCanonicalPath("", sessionCtx.WorktreePath); err == nil && isWithinDir(canonPath, canonWT) {
			return true
		}
	}
	for _, lp := range sessionCtx.LinkedProjectPaths {
		if lp == "" {
			continue
		}
		if canonLP, err := b.ResolveCanonicalPath("", lp); err == nil && isWithinDir(canonPath, canonLP) {
			return true
		}
	}
	for _, sp := range b.cfg.Approvals.ReadOnlyStorePaths {
		if sp == "" {
			continue
		}
		if canonSP, err := b.ResolveCanonicalPath("", sp); err == nil && isWithinDir(canonPath, canonSP) {
			return true
		}
	}
	if b.cfg.KnowledgeDir != "" {
		if canonK, err := b.ResolveCanonicalPath("", b.cfg.KnowledgeDir); err == nil && isWithinDir(canonPath, canonK) {
			return true
		}
	}
	if b.cfg.VendorSkillsDir != "" {
		if canonV, err := b.ResolveCanonicalPath("", b.cfg.VendorSkillsDir); err == nil && isWithinDir(canonPath, canonV) {
			return true
		}
	}
	if canonSkills, ok := b.canonicalSkillsMountDir(sessionCtx); ok && isWithinDir(canonPath, canonSkills) {
		return true
	}
	if canonWorktree, ok := b.canonicalPrimaryProjectWorktreeDir(sessionCtx); ok && isWithinDir(canonPath, canonWorktree) {
		return true
	}
	return false
}

// isSafePathSegment reports whether s can be used verbatim as a single directory name.
// It rejects empty strings, separators, parent/self traversal, and control characters so a
// caller-supplied identifier can never escape the directory it is joined onto.
func isSafePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\`) || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// canonicalPrimaryProjectWorktreeDir returns the canonical managed worktree directory
// (<DataDir>/worktrees/<primary_project_id>) when it is safely derivable. Only the session's
// primary project is covered: linked projects and other projects' worktrees stay denied.
func (b *Broker) canonicalPrimaryProjectWorktreeDir(sessionCtx SessionContext) (string, bool) {
	if b.cfg.DataDir == "" || sessionCtx.PrimaryProjectID == nil {
		return "", false
	}
	pid := strings.TrimSpace(*sessionCtx.PrimaryProjectID)
	if !isSafePathSegment(pid) {
		return "", false
	}
	canon, err := b.ResolveCanonicalPath("", filepath.Join(b.cfg.DataDir, "worktrees", pid))
	if err != nil || canon == "" || canon == string(filepath.Separator) {
		return "", false
	}
	return canon, true
}

// CheckPathAccess authorizes reading or writing rawPath under sessionCtx invariants.
func (b *Broker) CheckPathAccess(sessionCtx SessionContext, rawPath string, access AccessKind) error {
	canonPath, logicalPaths, err := b.resolveCanonicalPathWithLogical(sessionCtx.WorktreePath, rawPath)
	if err != nil {
		return err
	}
	if denied, pat, merr := b.matchesAnyDenyGlobs(canonPath, logicalPaths); merr != nil {
		return merr
	} else if denied {
		return fmt.Errorf("%w: path %q matches deny glob %q", ErrPolicyDenied, canonPath, pat)
	}
	if protected, label := b.isDaemonProtectedDir(canonPath, access == AccessWrite); protected {
		return fmt.Errorf("%w: path %q is inside protected %s", ErrPolicyDenied, canonPath, label)
	}
	if isGitSensitivePath(canonPath) {
		return fmt.Errorf("%w: access to git config/hooks path %q forbidden", ErrPolicyDenied, canonPath)
	}

	if access == AccessRead {
		if !b.isAllowedReadRoot(sessionCtx, canonPath) {
			if sessionCtx.PrimaryProjectID == nil || *sessionCtx.PrimaryProjectID == "" {
				return fmt.Errorf("%w: %w: read path %q outside allowed scratch/read roots", ErrPolicyDenied, ErrOutsideScratchBoundary, canonPath)
			}
			return fmt.Errorf("%w: read path %q outside allowed read roots", ErrPolicyDenied, canonPath)
		}
		return nil
	}

	// Write checks: mode, 3-strike hard lock, replan gate, readonly stores, boundaries.
	if sessionCtx.Mode == "ask_plan" || sessionCtx.EditStrategyMode == "read_only" {
		return fmt.Errorf("%w: %w: mode=%q edit_strategy=%q", ErrPolicyDenied, ErrReadOnlyMode, sessionCtx.Mode, sessionCtx.EditStrategyMode)
	}
	if sessionCtx.ConsecutiveGateFailures >= 3 {
		return fmt.Errorf("%w: %w: consecutive_gate_failures=%d", ErrPolicyDenied, ErrEditHardLocked, sessionCtx.ConsecutiveGateFailures)
	}
	if sessionCtx.ReplanRequired {
		return fmt.Errorf("%w: %w", ErrPolicyDenied, ErrReplanRequired)
	}
	for _, storePath := range b.cfg.Approvals.ReadOnlyStorePaths {
		canonStore, serr := b.ResolveCanonicalPath("", storePath)
		if serr == nil && isWithinDir(canonPath, canonStore) {
			return fmt.Errorf("%w: path %q is inside readonly store %q", ErrPolicyDenied, canonPath, storePath)
		}
	}
	if canonSkills, ok := b.canonicalSkillsMountDir(sessionCtx); ok && isWithinDir(canonPath, canonSkills) {
		return fmt.Errorf("%w: path %q is inside read-only skills mount dir %q", ErrPolicyDenied, canonPath, canonSkills)
	}

	canonWT, werr := b.ResolveCanonicalPath("", sessionCtx.WorktreePath)
	if werr != nil {
		return werr
	}
	if sessionCtx.PrimaryProjectID == nil || *sessionCtx.PrimaryProjectID == "" {
		if !isWithinDir(canonPath, canonWT) {
			return fmt.Errorf("%w: %w: %q outside %q", ErrPolicyDenied, ErrOutsideScratchBoundary, canonPath, canonWT)
		}
		return nil
	}
	if !isWithinDir(canonPath, canonWT) {
		return fmt.Errorf("%w: write path %q outside worktree %q", ErrPolicyDenied, canonPath, canonWT)
	}
	return nil
}
