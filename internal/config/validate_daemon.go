package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/AttODao/ace-lab/internal/glob"
)

var (
	monogramRE    = regexp.MustCompile(`^[A-Z]{2,3}$`)
	probeBinaryRE = regexp.MustCompile(`^[a-zA-Z0-9._+-]+$`)
)

var hardBannedProbeExact = map[string]bool{
	"sh":            true,
	"bash":          true,
	"zsh":           true,
	"dash":          true,
	"fish":          true,
	"ksh":           true,
	"csh":           true,
	"tcsh":          true,
	"eval":          true,
	"exec":          true,
	"source":        true,
	".":             true,
	"env":           true,
	"timeout":       true,
	"nice":          true,
	"ionice":        true,
	"nohup":         true,
	"stdbuf":        true,
	"setsid":        true,
	"chrt":          true,
	"taskset":       true,
	"xargs":         true,
	"parallel":      true,
	"watch":         true,
	"sudo":          true,
	"su":            true,
	"pkexec":        true,
	"doas":          true,
	"run0":          true,
	"nsenter":       true,
	"unshare":       true,
	"chroot":        true,
	"ssh":           true,
	"scp":           true,
	"sftp":          true,
	"rsync":         true,
	"tar":           true,
	"zip":           true,
	"unzip":         true,
	"gzip":          true,
	"zstd":          true,
	"sqlite3":       true,
	"psql":          true,
	"mysql":         true,
	"nix":           true,
	"nix-shell":     true,
	"nix-build":     true,
	"nixos-rebuild": true,
	"node":          true,
	"deno":          true,
	"bun":           true,
	"perl":          true,
	"ruby":          true,
	"php":           true,
	"lua":           true,
	"awk":           true,
	"gawk":          true,
	"mawk":          true,
	"nawk":          true,
	"sed":           true,
	"patch":         true,
	"rm":            true,
	"rmdir":         true,
	"unlink":        true,
	"mv":            true,
	"cp":            true,
	"install":       true,
	"ln":            true,
	"dd":            true,
	"fdisk":         true,
	"mount":         true,
	"umount":        true,
	"chmod":         true,
	"chown":         true,
	"chgrp":         true,
	"truncate":      true,
	"fallocate":     true,
	"tee":           true,
	"kill":          true,
	"pkill":         true,
	"killall":       true,
	"reboot":        true,
	"shutdown":      true,
	"poweroff":      true,
}

// IsHardBannedProbeBinary reports whether bin matches the unconditionally banned probe binary list.
func IsHardBannedProbeBinary(bin string) bool {
	if hardBannedProbeExact[bin] {
		return true
	}
	return strings.HasPrefix(bin, "python") || strings.HasPrefix(bin, "mkfs")
}

func validateProbeBinary(bin string) error {
	if strings.TrimSpace(bin) == "" {
		return errors.New("binary is empty")
	}
	if bin != strings.TrimSpace(bin) {
		return fmt.Errorf("binary %q must not have leading or trailing whitespace", bin)
	}
	if strings.Contains(bin, "/") {
		return fmt.Errorf("binary %q must be a bare basename without '/'", bin)
	}
	if !probeBinaryRE.MatchString(bin) {
		return fmt.Errorf("binary %q contains invalid characters", bin)
	}
	if IsHardBannedProbeBinary(bin) {
		return fmt.Errorf("binary %q is hard-banned", bin)
	}
	return nil
}

// validateOwnerProfileFile requires a real, non-symlink regular file when configured.
func validateOwnerProfileFile(path string) error {
	if path == "" {
		return nil
	}
	for _, r := range path {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: owner_profile_file must not contain NUL or control characters", ErrInvalidConfig)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: owner_profile_file %q is not accessible: %v", ErrInvalidConfig, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: owner_profile_file %q must not be a symlink", ErrInvalidConfig, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: owner_profile_file %q must be a regular file", ErrInvalidConfig, path)
	}
	return nil
}

// ExpandHomePrefix expands a leading "~/" prefix using os.UserHomeDir().
// Paths without a leading "~/" are returned unchanged.
// Fails closed if "~/" has no subpath or if os.UserHomeDir() cannot resolve an absolute home directory.
func ExpandHomePrefix(raw string) (string, error) {
	if !strings.HasPrefix(raw, "~/") {
		return raw, nil
	}
	rest := raw[2:]
	if strings.TrimLeft(rest, "/") == "" {
		return "", fmt.Errorf("path %q must include a file path after ~/", raw)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	home = strings.TrimSpace(home)
	if home == "" || !filepath.IsAbs(home) {
		return "", fmt.Errorf("resolved home directory %q is not an absolute path", home)
	}
	return filepath.Join(home, rest), nil
}

// MaxWebhookSecretFileBytes is the maximum permitted size of an inbound webhook secret file.
const MaxWebhookSecretFileBytes = 64 * 1024

// validateWebhookSecretFile requires an optional webhook secret file to be a clean file path
// (absolute or ~/; inline secrets are forbidden) and, when present on disk, a regular non-symlink
// file no larger than MaxWebhookSecretFileBytes.
func validateWebhookSecretFile(field, raw string) error {
	if raw == "" {
		return nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, field)
	}
	if trimmed != raw {
		return fmt.Errorf("%w: %s must not have leading or trailing whitespace", ErrInvalidConfig, field)
	}
	for _, r := range raw {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: %s must not contain NUL or control characters", ErrInvalidConfig, field)
		}
	}
	if !filepath.IsAbs(trimmed) && !strings.HasPrefix(trimmed, "~/") {
		return fmt.Errorf("%w: %s %q must be an absolute or ~/ file path (inline secrets are forbidden)", ErrInvalidConfig, field, raw)
	}
	resolved, err := ExpandHomePrefix(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %s %q failed to resolve home directory: %v", ErrInvalidConfig, field, raw, err)
	}
	info, err := os.Lstat(resolved)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s %q must not be a symlink", ErrInvalidConfig, field, raw)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s %q must be a regular file", ErrInvalidConfig, field, raw)
		}
		if info.Size() > MaxWebhookSecretFileBytes {
			return fmt.Errorf("%w: %s %q exceeds maximum size of %d bytes", ErrInvalidConfig, field, raw, MaxWebhookSecretFileBytes)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s %q stat failed: %v", ErrInvalidConfig, field, raw, err)
	}
	return nil
}

func validateWebhookReproCommand(field, raw string) error {
	if raw == "" {
		return nil
	}
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, field)
	}
	for _, r := range raw {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: %s must not contain NUL or control characters", ErrInvalidConfig, field)
		}
	}
	return nil
}

func isLoopbackListenAddr(listenAddr string) bool {
	trimmed := strings.TrimSpace(listenAddr)
	if trimmed == "" {
		return true
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	} else if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		return addr.IsLoopback()
	}
	return false
}

// ValidateNonLoopbackAuth enforces fail-closed authentication and CORS origin requirements
// whenever listenAddr binds outside loopback (not 127.0.0.1, ::1, or localhost).
// Whenever authTokenFile is configured and exists on disk, os.Lstat must confirm it is a
// regular non-symlink file.
func ValidateNonLoopbackAuth(listenAddr, authTokenFile string, allowedOrigins []string) error {
	if authTokenFile != "" {
		if strings.TrimSpace(authTokenFile) == "" {
			return fmt.Errorf("%w: auth_token_file must not be whitespace-only", ErrInvalidConfig)
		}
		for _, r := range authTokenFile {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: auth_token_file must not contain NUL or control characters", ErrInvalidConfig)
			}
		}
		info, err := os.Lstat(strings.TrimSpace(authTokenFile))
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: auth_token_file %q must not be a symlink", ErrInvalidConfig, authTokenFile)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%w: auth_token_file %q must be a regular file", ErrInvalidConfig, authTokenFile)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: auth_token_file %q stat failed: %v", ErrInvalidConfig, authTokenFile, err)
		}
	}
	if isLoopbackListenAddr(listenAddr) {
		return nil
	}
	if strings.TrimSpace(authTokenFile) == "" {
		return fmt.Errorf("%w: non-loopback listen_addr %q requires non-empty auth_token_file", ErrInvalidConfig, listenAddr)
	}
	if len(allowedOrigins) == 0 {
		return fmt.Errorf("%w: non-loopback listen_addr %q requires non-empty allowed_origins", ErrInvalidConfig, listenAddr)
	}
	for i, origin := range allowedOrigins {
		if err := validateOriginURL(origin); err != nil {
			return fmt.Errorf("%w: allowed_origins[%d]: %v", ErrInvalidConfig, i, err)
		}
	}
	return nil
}

func validateTrustedProxyEntry(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("entry %q must be non-empty without leading or trailing whitespace", raw)
	}
	for _, r := range raw {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("entry %q must not contain NUL or control characters", raw)
		}
	}
	if strings.Contains(raw, "/") {
		pfx, err := netip.ParsePrefix(raw)
		if err != nil {
			return fmt.Errorf("invalid CIDR prefix %q: %v", raw, err)
		}
		if pfx.Addr().Is4In6() && pfx.Bits() < 96 {
			return fmt.Errorf("IPv4-mapped IPv6 CIDR %q must have prefix length >= 96", raw)
		}
		return nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return fmt.Errorf("invalid IP address %q: %v", raw, err)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("IP address %q must not include a zone identifier", raw)
	}
	return nil
}

var unsafeConfigCachePruneRoots = map[string]bool{
	"/":          true,
	"/bin":       true,
	"/boot":      true,
	"/dev":       true,
	"/etc":       true,
	"/home":      true,
	"/lib":       true,
	"/lib64":     true,
	"/nix":       true,
	"/nix/store": true,
	"/opt":       true,
	"/proc":      true,
	"/root":      true,
	"/run":       true,
	"/sbin":      true,
	"/sys":       true,
	"/tmp":       true,
	"/usr":       true,
	"/Users":     true,
	"/var":       true,
	"/var/lib":   true,
	"/var/tmp":   true,
}

// cachePruneHomeDir returns the home directory used to expand "~/" cache prune paths.
func cachePruneHomeDir() string {
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return home
	}
	if h, err := os.UserHomeDir(); err == nil {
		return strings.TrimSpace(h)
	}
	return ""
}

// cachePruneProtectedStateDirs lists daemon state subtrees under data_dir that cache GC
// must never touch.
var cachePruneProtectedStateDirs = []string{
	"db",
	"credentials",
	"knowledge",
	"blobs",
	"worktrees",
	"workspace",
	"scratch",
}

// resolveCachePruneRealPath resolves symlinks for p by evaluating the nearest existing
// ancestor and re-joining the remaining (not yet created) path suffix.
func resolveCachePruneRealPath(p string) string {
	clean := filepath.Clean(p)
	suffix := ""
	cur := clean
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if suffix == "" {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(filepath.Join(resolved, suffix))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		if suffix == "" {
			suffix = filepath.Base(cur)
		} else {
			suffix = filepath.Join(filepath.Base(cur), suffix)
		}
		cur = parent
	}
}

// cachePruneRootSet holds resolved protection roots. Containers reject only exact matches
// and ancestors (subdirectories such as ~/.cache stay allowed); subtrees reject exact
// matches, descendants, and ancestors.
type cachePruneRootSet struct {
	containers []string
	subtrees   []string
}

func buildCachePruneRootSet(cfg *DaemonConfig, home string, resolve func(string) string) cachePruneRootSet {
	var rs cachePruneRootSet
	addContainer := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		rs.containers = append(rs.containers, resolve(filepath.Clean(p)))
	}
	addSubtree := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		rs.subtrees = append(rs.subtrees, resolve(filepath.Clean(p)))
	}
	addContainer(home)
	if cfg != nil {
		if dd := strings.TrimSpace(cfg.DataDir); dd != "" {
			cleanDD := filepath.Clean(dd)
			addContainer(cleanDD)
			for _, sub := range cachePruneProtectedStateDirs {
				addSubtree(filepath.Join(cleanDD, sub))
			}
		}
		addSubtree(cfg.KnowledgeDir)
		addSubtree(cfg.VendorSkillsDir)
		addSubtree(cfg.RuntimeDir)
	}
	addSubtree("/etc")
	addSubtree("/etc/ace-lab")
	addSubtree("/run/secrets")
	if home != "" {
		addSubtree(filepath.Join(home, ".ssh"))
	}
	return rs
}

func cachePrunePathBlockedReason(clean string, rs cachePruneRootSet) (bool, string) {
	if clean == "" || clean == "." || clean == ".." {
		return true, "path must be absolute and normalized"
	}
	if unsafeConfigCachePruneRoots[clean] {
		return true, "system or mount root " + clean
	}
	sep := string(filepath.Separator)
	for _, root := range rs.containers {
		if clean == root {
			return true, "container root " + root
		}
		if strings.HasPrefix(root, clean+sep) {
			return true, "ancestor of container root " + root
		}
	}
	for _, root := range rs.subtrees {
		if clean == root {
			return true, "protected state root " + root
		}
		if strings.HasPrefix(clean, root+sep) {
			return true, "inside protected state root " + root
		}
		if strings.HasPrefix(root, clean+sep) {
			return true, "ancestor of protected state root " + root
		}
	}
	return false, ""
}

// IsProtectedCachePrunePath reports whether rawOrExpanded targets a directory that cache GC
// must never prune: unsafe system roots, the home/data_dir container itself, or daemon
// state subtrees (and their ancestors). Subdirectories of the container such as ~/.cache
// remain allowed, so profiles with data_dir == HOME can still prune "~/.cache".
// Symlinked paths are resolved and re-checked against both lexical and resolved roots.
func IsProtectedCachePrunePath(cfg *DaemonConfig, rawOrExpanded string) (bool, string) {
	raw := strings.TrimSpace(rawOrExpanded)
	if raw == "" {
		return true, "empty path"
	}
	home := cachePruneHomeDir()
	expanded := raw
	if raw == "~" {
		if home == "" {
			return true, "home directory"
		}
		expanded = home
	} else if strings.HasPrefix(raw, "~/") {
		if home == "" {
			return true, "home-relative path without HOME"
		}
		expanded = filepath.Join(home, raw[2:])
	}
	if !filepath.IsAbs(expanded) {
		return true, "relative path " + raw
	}
	clean := filepath.Clean(expanded)
	realPath := resolveCachePruneRealPath(clean)
	lexicalRoots := buildCachePruneRootSet(cfg, home, func(p string) string { return filepath.Clean(p) })
	realRoots := buildCachePruneRootSet(cfg, home, resolveCachePruneRealPath)
	for _, candidate := range []string{clean, realPath} {
		if blocked, reason := cachePrunePathBlockedReason(candidate, lexicalRoots); blocked {
			return true, reason
		}
		if blocked, reason := cachePrunePathBlockedReason(candidate, realRoots); blocked {
			return true, reason
		}
	}
	return false, ""
}

func validateCachePruneDirs(cfg *DaemonConfig) error {
	if len(cfg.CachePruneDirs) == 0 {
		return nil
	}
	home := cachePruneHomeDir()
	for i, raw := range cfg.CachePruneDirs {
		if raw == "" || strings.TrimSpace(raw) != raw {
			return fmt.Errorf("%w: cache_prune_dirs[%d] must be non-empty without leading or trailing whitespace", ErrInvalidConfig, i)
		}
		for _, r := range raw {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: cache_prune_dirs[%d] must not contain NUL or control characters", ErrInvalidConfig, i)
			}
		}
		if raw == "~" {
			return fmt.Errorf("%w: cache_prune_dirs[%d] must not target home directory directly", ErrInvalidConfig, i)
		}
		resolved := raw
		if strings.HasPrefix(raw, "~/") {
			if home != "" {
				resolved = filepath.Join(home, raw[2:])
			} else {
				// Validate structural safety even when HOME is unset.
				rest := filepath.Clean(raw[2:])
				if rest == "." || rest == ".." || strings.HasPrefix(rest, ".."+string(filepath.Separator)) {
					return fmt.Errorf("%w: cache_prune_dirs[%d] %q escapes home directory", ErrInvalidConfig, i, raw)
				}
				continue
			}
		} else if !filepath.IsAbs(raw) {
			return fmt.Errorf("%w: cache_prune_dirs[%d] %q must be an absolute path or start with ~/", ErrInvalidConfig, i, raw)
		}
		if blocked, reason := IsProtectedCachePrunePath(cfg, resolved); blocked {
			return fmt.Errorf("%w: cache_prune_dirs[%d] %q targets protected or unsafe root %s", ErrInvalidConfig, i, raw, reason)
		}
	}
	return nil
}

// ValidateDaemonConfig checks all scalar bounds, enums, globs, URLs, probe rules, and project uniqueness.
func ValidateDaemonConfig(cfg *DaemonConfig) error {
	if cfg.MaxWarmWorkers < 1 {
		return fmt.Errorf("%w: max_warm_workers must be >= 1, got %d", ErrInvalidConfig, cfg.MaxWarmWorkers)
	}
	if cfg.MaxConcurrentSubprocesses != 0 && cfg.MaxConcurrentSubprocesses < 2 {
		return fmt.Errorf("%w: max_concurrent_subprocesses must be 0 or >= 2, got %d", ErrInvalidConfig, cfg.MaxConcurrentSubprocesses)
	}
	if cfg.IdleTTLSec < 10 {
		return fmt.Errorf("%w: idle_ttl_sec must be >= 10, got %d", ErrInvalidConfig, cfg.IdleTTLSec)
	}
	if cfg.GraceSeconds < 1 || cfg.GraceSeconds > 300 {
		return fmt.Errorf("%w: grace_seconds must be in 1..300, got %d", ErrInvalidConfig, cfg.GraceSeconds)
	}
	if cfg.AuthTokenFile != "" && strings.TrimSpace(cfg.AuthTokenFile) == "" {
		return fmt.Errorf("%w: auth_token_file must not be whitespace-only", ErrInvalidConfig)
	}
	if err := ValidateNonLoopbackAuth(cfg.ListenAddr, cfg.AuthTokenFile, cfg.AllowedOrigins); err != nil {
		return err
	}
	if err := validateOwnerProfileFile(cfg.OwnerProfileFile); err != nil {
		return err
	}
	if err := validateCachePruneDirs(cfg); err != nil {
		return err
	}
	for i, origin := range cfg.AllowedOrigins {
		if err := validateOriginURL(origin); err != nil {
			return fmt.Errorf("%w: allowed_origins[%d]: %v", ErrInvalidConfig, i, err)
		}
	}
	for i, raw := range cfg.TrustedProxies {
		if err := validateTrustedProxyEntry(raw); err != nil {
			return fmt.Errorf("%w: trusted_proxies[%d]: %v", ErrInvalidConfig, i, err)
		}
	}
	if err := validateWebhookSecretFile("forgejo_webhook_secret_file", cfg.ForgejoWebhookSecretFile); err != nil {
		return err
	}
	if err := validateWebhookSecretFile("github_webhook_secret_file", cfg.GitHubWebhookSecretFile); err != nil {
		return err
	}
	if err := validateWebhookSecretFile("gitlab_webhook_secret_file", cfg.GitLabWebhookSecretFile); err != nil {
		return err
	}
	if err := validateWebhookSecretFile("generic_webhook_secret_file", cfg.GenericWebhookSecretFile); err != nil {
		return err
	}
	if len(cfg.ForgejoReproCommand) > 0 && strings.TrimSpace(cfg.ForgejoReproCommand[0]) == "" {
		return fmt.Errorf("%w: forgejo_repro_command[0] must be non-empty", ErrInvalidConfig)
	}
	if err := validateWebhookReproCommand("github_repro_command", cfg.GitHubReproCommand); err != nil {
		return err
	}
	if err := validateWebhookReproCommand("gitlab_repro_command", cfg.GitLabReproCommand); err != nil {
		return err
	}
	if err := validateWebhookReproCommand("generic_repro_command", cfg.GenericReproCommand); err != nil {
		return err
	}

	for _, g := range cfg.Approvals.DenyGlobs {
		if err := glob.ValidateGlob(g); err != nil {
			return fmt.Errorf("%w: approvals.deny %q: %v", ErrInvalidConfig, g, err)
		}
	}
	probeBins := make(map[string]bool, len(cfg.Approvals.AllowProbeCommands))
	for i, rule := range cfg.Approvals.AllowProbeCommands {
		if err := validateProbeBinary(rule.Binary); err != nil {
			return fmt.Errorf("%w: approvals.allow_probe_commands[%d].%v", ErrInvalidConfig, i, err)
		}
		if probeBins[rule.Binary] {
			return fmt.Errorf("%w: approvals.allow_probe_commands[%d]: duplicate binary %q", ErrInvalidConfig, i, rule.Binary)
		}
		probeBins[rule.Binary] = true
	}

	if err := validateExecutionConfig(cfg.Execution); err != nil {
		return err
	}
	if err := validateQuotaConfig(cfg.Quota); err != nil {
		return err
	}
	if err := validateShipConfig(cfg.Ship); err != nil {
		return err
	}
	if err := validateNotificationsConfig(cfg.Notifications); err != nil {
		return err
	}
	if cfg.Learning != (LearningConfig{}) {
		if err := validateLearningConfig(cfg.Learning); err != nil {
			return err
		}
	}
	if err := validateSwarmConfig(&cfg.Swarm); err != nil {
		return err
	}
	if err := validateWebSearchConfig(&cfg.WebSearch); err != nil {
		return err
	}

	mwSeen := make(map[string]bool, len(cfg.Middleware))
	for i, mw := range cfg.Middleware {
		if strings.TrimSpace(mw.ID) == "" {
			return fmt.Errorf("%w: middleware[%d].id is empty", ErrInvalidConfig, i)
		}
		if mwSeen[mw.ID] {
			return fmt.Errorf("%w: duplicate middleware id %q", ErrInvalidConfig, mw.ID)
		}
		mwSeen[mw.ID] = true
		switch mw.Kind {
		case "http_json":
			if err := validateHTTPURL(mw.Endpoint); err != nil {
				return fmt.Errorf("%w: middleware[%d].endpoint: %v", ErrInvalidConfig, i, err)
			}
		case "command_stdio":
			if len(mw.Command) == 0 || strings.TrimSpace(mw.Command[0]) == "" {
				return fmt.Errorf("%w: middleware[%d].command must be non-empty", ErrInvalidConfig, i)
			}
		default:
			return fmt.Errorf("%w: middleware[%d].kind %q must be http_json or command_stdio", ErrInvalidConfig, i, mw.Kind)
		}
		switch mw.Stage {
		case "pre_prompt", "post_response", "both":
		default:
			return fmt.Errorf("%w: middleware[%d].stage %q invalid", ErrInvalidConfig, i, mw.Stage)
		}
		if mw.TimeoutS < 1 || mw.TimeoutS > 120 {
			return fmt.Errorf("%w: middleware[%d].timeout_s must be in 1..120, got %d", ErrInvalidConfig, i, mw.TimeoutS)
		}
	}

	projIDs := make(map[string]bool, len(cfg.Projects))
	projMonos := make(map[string]bool, len(cfg.Projects))
	for i, p := range cfg.Projects {
		if strings.TrimSpace(p.ID) == "" {
			return fmt.Errorf("%w: projects[%d].id is empty", ErrInvalidConfig, i)
		}
		if projIDs[p.ID] {
			return fmt.Errorf("%w: duplicate project id %q", ErrInvalidConfig, p.ID)
		}
		projIDs[p.ID] = true

		if !monogramRE.MatchString(p.Monogram) {
			return fmt.Errorf("%w: projects[%d].monogram %q must match ^[A-Z]{2,3}$", ErrInvalidConfig, i, p.Monogram)
		}
		if p.Monogram == "GN" {
			return fmt.Errorf("%w: projects[%d].monogram \"GN\" is reserved for Projectless General", ErrInvalidConfig, i)
		}
		if projMonos[p.Monogram] {
			return fmt.Errorf("%w: duplicate project monogram %q", ErrInvalidConfig, p.Monogram)
		}
		projMonos[p.Monogram] = true

		switch p.CategoryGlyph {
		case "os", "app", "hw", "game", "personal":
		default:
			return fmt.Errorf("%w: projects[%d].category_glyph %q invalid", ErrInvalidConfig, i, p.CategoryGlyph)
		}
		if strings.TrimSpace(p.DisplayName) == "" {
			return fmt.Errorf("%w: projects[%d].display_name is empty", ErrInvalidConfig, i)
		}
		if strings.TrimSpace(p.RootPath) == "" {
			return fmt.Errorf("%w: projects[%d].root_path is empty", ErrInvalidConfig, i)
		}
		switch p.AccentToken {
		case "aqua", "yellow", "blue", "orange", "green", "purple", "red", "neutral":
		default:
			return fmt.Errorf("%w: projects[%d].accent_token %q invalid", ErrInvalidConfig, i, p.AccentToken)
		}
		if p.PlanSwarmReviewRounds != nil && !IsValidSwarmReviewRounds(*p.PlanSwarmReviewRounds) {
			return fmt.Errorf("%w: projects[%d].plan_swarm_review_rounds must be -1 or 0..%d, got %d", ErrInvalidConfig, i, MaxSwarmReviewRounds, *p.PlanSwarmReviewRounds)
		}
		if p.ImplSwarmReviewRounds != nil && !IsValidSwarmReviewRounds(*p.ImplSwarmReviewRounds) {
			return fmt.Errorf("%w: projects[%d].impl_swarm_review_rounds must be -1 or 0..%d, got %d", ErrInvalidConfig, i, MaxSwarmReviewRounds, *p.ImplSwarmReviewRounds)
		}
		if err := validateLSPConfig(fmt.Sprintf("projects[%d].lsp", i), p.LSP); err != nil {
			return err
		}
		if err := validateWorktreeInclude(fmt.Sprintf("projects[%d].worktree_include", i), p.WorktreeInclude); err != nil {
			return err
		}
	}

	jobIDs := make(map[string]bool, len(cfg.ScheduledJobs))
	for i, j := range cfg.ScheduledJobs {
		if strings.TrimSpace(j.ID) == "" {
			return fmt.Errorf("%w: scheduled_jobs[%d].id is empty", ErrInvalidConfig, i)
		}
		if jobIDs[j.ID] {
			return fmt.Errorf("%w: duplicate scheduled_jobs id %q", ErrInvalidConfig, j.ID)
		}
		jobIDs[j.ID] = true
		switch j.Kind {
		case "script", "agent", "webhook":
		default:
			return fmt.Errorf("%w: scheduled_jobs[%d].kind %q must be script, agent, or webhook", ErrInvalidConfig, i, j.Kind)
		}
		if j.Kind == "webhook" && strings.TrimSpace(j.Schedule) != "" {
			return fmt.Errorf("%w: scheduled_jobs[%d] (%s) webhook tasks cannot have a cron schedule", ErrInvalidConfig, i, j.ID)
		}
		if j.Schedule != "" {
			if err := ValidateCronSchedule(j.Schedule); err != nil {
				return fmt.Errorf("scheduled_jobs[%d].schedule: %w", i, err)
			}
		}
		if j.Role != "" {
			switch j.Role {
			case RoleArchitect, RoleImplementer, RoleReviewer, RoleFast:
			default:
				return fmt.Errorf("%w: scheduled_jobs[%d].role %q invalid", ErrInvalidConfig, i, j.Role)
			}
		}
		if j.TimeoutS < 0 {
			return fmt.Errorf("%w: scheduled_jobs[%d].timeout_s must be >= 0, got %d", ErrInvalidConfig, i, j.TimeoutS)
		}
	}
	return nil
}

func validateExecutionConfig(ex ExecutionConfig) error {
	if ex.LightConcurrency < 1 {
		return fmt.Errorf("%w: execution.light_concurrency must be >= 1, got %d", ErrInvalidConfig, ex.LightConcurrency)
	}
	if ex.HeavyConcurrency < 1 || ex.HeavyConcurrency > 2 {
		return fmt.Errorf("%w: execution.heavy_concurrency must be in 1..2, got %d", ErrInvalidConfig, ex.HeavyConcurrency)
	}
	if ex.QueueWaitTimeoutS < 0 {
		return fmt.Errorf("%w: execution.queue_wait_timeout_s must be >= 0, got %d", ErrInvalidConfig, ex.QueueWaitTimeoutS)
	}
	if ex.SyncExecTimeoutS < 0 {
		return fmt.Errorf("%w: execution.sync_exec_timeout_s must be >= 0, got %d", ErrInvalidConfig, ex.SyncExecTimeoutS)
	}
	if ex.ActivityTimeoutS < 0 {
		return fmt.Errorf("%w: execution.activity_timeout_s must be >= 0, got %d", ErrInvalidConfig, ex.ActivityTimeoutS)
	}
	if ex.CompactionTimeoutS < 0 {
		return fmt.Errorf("%w: execution.compaction_timeout_s must be >= 0, got %d", ErrInvalidConfig, ex.CompactionTimeoutS)
	}
	if ex.OffloadBrokerURL != "" {
		if err := validateHTTPURL(ex.OffloadBrokerURL); err != nil {
			return fmt.Errorf("%w: execution.offload_broker_url: %v", ErrInvalidConfig, err)
		}
	}
	if strings.TrimSpace(ex.OffloadCommand) == "" {
		return fmt.Errorf("%w: execution.offload_command is empty", ErrInvalidConfig)
	}
	if ex.OffloadLeaseTTLSec < 15 {
		return fmt.Errorf("%w: execution.offload_lease_ttl_s must be >= 15, got %d", ErrInvalidConfig, ex.OffloadLeaseTTLSec)
	}
	if ex.OffloadWoLGraceSec < 5 {
		return fmt.Errorf("%w: execution.offload_wol_grace_s must be >= 5, got %d", ErrInvalidConfig, ex.OffloadWoLGraceSec)
	}
	switch ex.OffloadDirtyWorktreePolicy {
	case "", OffloadDirtyWorktreePolicyExternalSync, OffloadDirtyWorktreePolicyFallbackLocal, OffloadDirtyWorktreePolicyReject:
	default:
		return fmt.Errorf("%w: execution.dirty_worktree_policy %q invalid", ErrInvalidConfig, ex.OffloadDirtyWorktreePolicy)
	}
	if err := validateSandboxConfig(ex.Sandbox); err != nil {
		return err
	}
	return nil
}

func validateSandboxConfig(sb SandboxConfig) error {
	switch sb.Mode {
	case "", "off", "read_only", "workspace_write":
	default:
		return fmt.Errorf("%w: execution.sandbox.mode %q invalid (must be off|read_only|workspace_write)", ErrInvalidConfig, sb.Mode)
	}
	switch sb.Backend {
	case "", "auto", "landlock", "bwrap", "seatbelt":
	default:
		return fmt.Errorf("%w: execution.sandbox.backend %q invalid (must be auto|landlock|bwrap|seatbelt)", ErrInvalidConfig, sb.Backend)
	}
	for i, p := range sb.DeniedReadPaths {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("%w: execution.sandbox.denied_read_paths[%d] is blank", ErrInvalidConfig, i)
		}
		for _, r := range p {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: execution.sandbox.denied_read_paths[%d] contains control character", ErrInvalidConfig, i)
			}
		}
	}
	if sb.SentinelUnixSocket != "" {
		if strings.TrimSpace(sb.SentinelUnixSocket) == "" {
			return fmt.Errorf("%w: execution.sandbox.sentinel_unix_socket is blank", ErrInvalidConfig)
		}
		for _, r := range sb.SentinelUnixSocket {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: execution.sandbox.sentinel_unix_socket contains control character", ErrInvalidConfig)
			}
		}
	}
	seenEnv := make(map[string]bool, len(sb.CredentialMasks))
	for i, m := range sb.CredentialMasks {
		envVar := strings.TrimSpace(m.EnvVar)
		if envVar == "" {
			return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].env_var is required", ErrInvalidConfig, i)
		}
		if strings.ContainsRune(envVar, '=') {
			return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].env_var %q contains '='", ErrInvalidConfig, i, envVar)
		}
		for _, r := range envVar {
			if r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
				return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].env_var contains invalid character", ErrInvalidConfig, i)
			}
		}
		if seenEnv[envVar] {
			return fmt.Errorf("%w: execution.sandbox.credential_masks[%d] duplicate env_var %q", ErrInvalidConfig, i, envVar)
		}
		seenEnv[envVar] = true

		if len(m.AllowedHosts) == 0 {
			return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].allowed_hosts must not be empty", ErrInvalidConfig, i)
		}
		for j, h := range m.AllowedHosts {
			trimmed := strings.TrimSpace(h)
			if trimmed == "" {
				return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].allowed_hosts[%d] is blank", ErrInvalidConfig, i, j)
			}
			for _, r := range trimmed {
				if r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
					return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].allowed_hosts[%d] contains invalid character", ErrInvalidConfig, i, j)
				}
			}
		}
		if strings.TrimSpace(m.SecretFile) == "" {
			return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].secret_file is required", ErrInvalidConfig, i)
		}
		for _, r := range m.SecretFile {
			if r == 0 || unicode.IsControl(r) {
				return fmt.Errorf("%w: execution.sandbox.credential_masks[%d].secret_file contains control character", ErrInvalidConfig, i)
			}
		}
	}
	if len(sb.CredentialMasks) > 0 && sb.EffectiveMode() != "off" && !sb.EffectiveAllowNetwork() && strings.TrimSpace(sb.SentinelUnixSocket) == "" {
		return fmt.Errorf(
			"%w: execution.sandbox.credential_masks cannot be used when sandbox.mode=%q and allow_network=false without sentinel_unix_socket",
			ErrInvalidConfig, sb.EffectiveMode(),
		)
	}
	return nil
}

func validateQuotaConfig(q QuotaConfig) error {
	switch q.Mode {
	case "budget_rate", "command", "unlimited":
	default:
		return fmt.Errorf("%w: quota.mode %q invalid", ErrInvalidConfig, q.Mode)
	}
	if math.IsNaN(q.MinRemainingRatio) || math.IsInf(q.MinRemainingRatio, 0) || q.MinRemainingRatio < 0.0 || q.MinRemainingRatio > 0.5 {
		return fmt.Errorf("%w: quota.min_remaining_ratio must be in [0.0, 0.5], got %v", ErrInvalidConfig, q.MinRemainingRatio)
	}
	if math.IsNaN(q.WarnRemainingRatio) || math.IsInf(q.WarnRemainingRatio, 0) || q.WarnRemainingRatio < q.MinRemainingRatio || q.WarnRemainingRatio > 1.0 {
		return fmt.Errorf("%w: quota.warn_remaining_ratio must be in [min_remaining_ratio, 1.0], got %v", ErrInvalidConfig, q.WarnRemainingRatio)
	}
	if q.DailyTokenLimit < 0 || q.MonthlyTokenLimit < 0 {
		return fmt.Errorf("%w: quota token limits must be >= 0", ErrInvalidConfig)
	}
	if math.IsNaN(q.DailyCostUSDLimit) || math.IsInf(q.DailyCostUSDLimit, 0) || q.DailyCostUSDLimit < 0 ||
		math.IsNaN(q.MonthlyCostUSDLimit) || math.IsInf(q.MonthlyCostUSDLimit, 0) || q.MonthlyCostUSDLimit < 0 {
		return fmt.Errorf("%w: quota cost limits must be finite and >= 0", ErrInvalidConfig)
	}
	if q.CircuitBreaker429S < 1 {
		return fmt.Errorf("%w: quota.circuit_breaker_429_s must be >= 1, got %d", ErrInvalidConfig, q.CircuitBreaker429S)
	}
	if q.ProbeTimeoutS < 1 {
		return fmt.Errorf("%w: quota.probe_timeout_s must be >= 1, got %d", ErrInvalidConfig, q.ProbeTimeoutS)
	}
	if q.ProbeCacheTTLS < 0 {
		return fmt.Errorf("%w: quota.probe_cache_ttl_s must be >= 0, got %d", ErrInvalidConfig, q.ProbeCacheTTLS)
	}
	if q.WaitPollIntervalS < 0 || q.WaitPollIntervalS > 3600 {
		return fmt.Errorf("%w: quota.wait_poll_interval_s must be in 0..3600, got %d", ErrInvalidConfig, q.WaitPollIntervalS)
	}
	if q.MaxWaitS < 0 {
		return fmt.Errorf("%w: quota.max_wait_s must be >= 0, got %d", ErrInvalidConfig, q.MaxWaitS)
	}
	hasProbeCommand := len(q.ProbeCommand) > 0 && strings.TrimSpace(q.ProbeCommand[0]) != ""
	if q.Mode == "command" && !hasProbeCommand {
		return fmt.Errorf("%w: quota.probe_command required when quota.mode == \"command\"", ErrInvalidConfig)
	}
	for k, v := range q.GroupMap {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("%w: quota.group_map contains blank key", ErrInvalidConfig)
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: quota.group_map[%q] value is blank", ErrInvalidConfig, k)
		}
	}
	for bucket, globs := range q.BucketModelGlobs {
		if strings.TrimSpace(bucket) == "" {
			return fmt.Errorf("%w: quota.bucket_model_globs contains blank bucket key", ErrInvalidConfig)
		}
		for _, g := range globs {
			if strings.TrimSpace(g) == "" {
				return fmt.Errorf("%w: quota.bucket_model_globs[%q] contains blank glob", ErrInvalidConfig, bucket)
			}
			if err := glob.ValidateGlob(g); err != nil {
				return fmt.Errorf("%w: quota.bucket_model_globs[%q] %q: %v", ErrInvalidConfig, bucket, g, err)
			}
		}
	}
	if len(q.Buckets) > 0 {
		bucketKeys := make([]string, 0, len(q.Buckets))
		for k := range q.Buckets {
			bucketKeys = append(bucketKeys, k)
		}
		sort.Strings(bucketKeys)
		for _, k := range bucketKeys {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("%w: quota.buckets contains blank bucket key", ErrInvalidConfig)
			}
			b := q.Buckets[k]
			switch b.Mode {
			case "", "budget_rate", "command", "unlimited":
			default:
				return fmt.Errorf("%w: quota.buckets.%s.mode %q invalid", ErrInvalidConfig, k, b.Mode)
			}
			if b.Mode == "command" && !hasProbeCommand {
				return fmt.Errorf("%w: quota.probe_command required when quota.buckets.%s.mode == \"command\"", ErrInvalidConfig, k)
			}
			if b.DailyTokenLimit < 0 || b.MonthlyTokenLimit < 0 {
				return fmt.Errorf("%w: quota.buckets.%s token limits must be >= 0", ErrInvalidConfig, k)
			}
			if !isFiniteNonNeg(b.DailyCostUSDLimit) {
				return fmt.Errorf("%w: quota.buckets.%s.daily_cost_usd_limit must be finite and >= 0, got %v", ErrInvalidConfig, k, b.DailyCostUSDLimit)
			}
			if !isFiniteNonNeg(b.Rolling24hCostUSDLimit) {
				return fmt.Errorf("%w: quota.buckets.%s.rolling_24h_cost_usd_limit must be finite and >= 0, got %v", ErrInvalidConfig, k, b.Rolling24hCostUSDLimit)
			}
			if !isFiniteNonNeg(b.MonthlyCostUSDLimit) {
				return fmt.Errorf("%w: quota.buckets.%s.monthly_cost_usd_limit must be finite and >= 0, got %v", ErrInvalidConfig, k, b.MonthlyCostUSDLimit)
			}
			if !isFiniteNonNeg(b.PricingInputPerM) {
				return fmt.Errorf("%w: quota.buckets.%s.pricing_input_per_m must be finite and >= 0, got %v", ErrInvalidConfig, k, b.PricingInputPerM)
			}
			if !isFiniteNonNeg(b.PricingCachedInputPerM) {
				return fmt.Errorf("%w: quota.buckets.%s.pricing_cached_input_per_m must be finite and >= 0, got %v", ErrInvalidConfig, k, b.PricingCachedInputPerM)
			}
			if !isFiniteNonNeg(b.PricingOutputPerM) {
				return fmt.Errorf("%w: quota.buckets.%s.pricing_output_per_m must be finite and >= 0, got %v", ErrInvalidConfig, k, b.PricingOutputPerM)
			}
			if !isFiniteNonNeg(b.WarnRemainingRatio) || b.WarnRemainingRatio > 1.0 {
				return fmt.Errorf("%w: quota.buckets.%s.warn_remaining_ratio must be in [0.0, 1.0], got %v", ErrInvalidConfig, k, b.WarnRemainingRatio)
			}
			switch b.OnSoftDailyLimit {
			case "", "warn", "fallback":
			default:
				return fmt.Errorf("%w: quota.buckets.%s.on_soft_daily_limit %q invalid (must be warn or fallback)", ErrInvalidConfig, k, b.OnSoftDailyLimit)
			}
			if b.BillingCycleDay < 0 || b.BillingCycleDay > 31 {
				return fmt.Errorf("%w: quota.buckets.%s.billing_cycle_day must be in 0..31, got %d", ErrInvalidConfig, k, b.BillingCycleDay)
			}
			if b.BillingTimezone != "" {
				if strings.TrimSpace(b.BillingTimezone) == "" {
					return fmt.Errorf("%w: quota.buckets.%s.billing_timezone must not be whitespace-only", ErrInvalidConfig, k)
				}
				if _, err := time.LoadLocation(b.BillingTimezone); err != nil {
					return fmt.Errorf("%w: quota.buckets.%s.billing_timezone %q invalid: %v", ErrInvalidConfig, k, b.BillingTimezone, err)
				}
			}
			if b.FallbackEffort != "" && !IsValidEffortLevel(b.FallbackEffort) {
				return fmt.Errorf("%w: quota.buckets.%s.fallback_effort %q invalid (must be low|medium|high|xhigh|max)", ErrInvalidConfig, k, b.FallbackEffort)
			}
			if err := validateLearningIdentifier("quota.buckets."+k+".fallback_engine", b.FallbackEngine); err != nil {
				return err
			}
			if err := validateLearningIdentifier("quota.buckets."+k+".fallback_model", b.FallbackModel); err != nil {
				return err
			}
		}
	}
	return nil
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func validateShipConfig(s ShipConfig) error {
	switch s.Policy {
	case "local_commit", "pr_review", "auto_merge":
	default:
		return fmt.Errorf("%w: ship.policy %q invalid", ErrInvalidConfig, s.Policy)
	}
	if s.CheckpointMaxTurns < 1 {
		return fmt.Errorf("%w: ship.checkpoint_max_turns must be >= 1, got %d", ErrInvalidConfig, s.CheckpointMaxTurns)
	}
	if s.CheckpointRetentionDays < 1 {
		return fmt.Errorf("%w: ship.checkpoint_retention_days must be >= 1, got %d", ErrInvalidConfig, s.CheckpointRetentionDays)
	}
	if s.CommandTimeoutS < 0 {
		return fmt.Errorf("%w: ship.command_timeout_s must be >= 0, got %d", ErrInvalidConfig, s.CommandTimeoutS)
	}
	return nil
}

func validateNotificationsConfig(n NotificationsConfig) error {
	seen := make(map[string]bool, len(n.Webhooks))
	for i, w := range n.Webhooks {
		if strings.TrimSpace(w.Name) == "" {
			return fmt.Errorf("%w: notifications.webhooks[%d].name is empty", ErrInvalidConfig, i)
		}
		if seen[w.Name] {
			return fmt.Errorf("%w: duplicate webhook name %q", ErrInvalidConfig, w.Name)
		}
		seen[w.Name] = true
		if err := validateHTTPURL(w.URL); err != nil {
			return fmt.Errorf("%w: notifications.webhooks[%d].url: %v", ErrInvalidConfig, i, err)
		}
		if w.TimeoutS < 1 {
			return fmt.Errorf("%w: notifications.webhooks[%d].timeout_s must be >= 1, got %d", ErrInvalidConfig, i, w.TimeoutS)
		}
	}
	return nil
}

func validateLearningIdentifier(field, val string) error {
	if val == "" {
		return nil
	}
	for _, r := range val {
		if r == 0 || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("%w: %s %q must not contain control characters or newlines", ErrInvalidConfig, field, val)
		}
	}
	if strings.TrimSpace(val) != val {
		return fmt.Errorf("%w: %s %q must not have leading or trailing whitespace", ErrInvalidConfig, field, val)
	}
	return nil
}

func validateLearningConfig(l LearningConfig) error {
	if l.AutoApproveMinScore < 50 || l.AutoApproveMinScore > 100 {
		return fmt.Errorf("%w: learning.auto_approve_min_score must be in 50..100, got %d", ErrInvalidConfig, l.AutoApproveMinScore)
	}
	if l.PruneIdleEpochs != 0 && (l.PruneIdleEpochs < 10 || l.PruneIdleEpochs > 1000) {
		return fmt.Errorf("%w: learning.prune_idle_epochs must be 0 or in 10..1000, got %d", ErrInvalidConfig, l.PruneIdleEpochs)
	}
	if l.GlobalPruneIdleEpochs != 0 && (l.GlobalPruneIdleEpochs < 10 || l.GlobalPruneIdleEpochs > 2000) {
		return fmt.Errorf("%w: learning.global_prune_idle_epochs must be 0 or in 10..2000, got %d", ErrInvalidConfig, l.GlobalPruneIdleEpochs)
	}
	if l.MacroMinOccurrences < 2 || l.MacroMinOccurrences > 50 {
		return fmt.Errorf("%w: learning.macro_min_occurrences must be in 2..50, got %d", ErrInvalidConfig, l.MacroMinOccurrences)
	}
	if l.MaxActiveMacrosPerProject < 1 || l.MaxActiveMacrosPerProject > 64 {
		return fmt.Errorf("%w: learning.max_active_macros_per_project must be in 1..64, got %d", ErrInvalidConfig, l.MaxActiveMacrosPerProject)
	}
	if err := validateLearningIdentifier("learning.adjudicator_engine", l.AdjudicatorEngine); err != nil {
		return err
	}
	if err := validateLearningIdentifier("learning.adjudicator_model", l.AdjudicatorModel); err != nil {
		return err
	}
	if l.AdjudicatorEffort != "" {
		for _, r := range l.AdjudicatorEffort {
			if r != '\t' && (r == 0 || unicode.IsControl(r) || r == '\u2028' || r == '\u2029') {
				return fmt.Errorf("%w: learning.adjudicator_effort %q must not contain control characters or newlines", ErrInvalidConfig, l.AdjudicatorEffort)
			}
		}
		switch strings.ToLower(strings.TrimSpace(l.AdjudicatorEffort)) {
		case "low", "medium", "high", "xhigh":
		default:
			return fmt.Errorf("%w: learning.adjudicator_effort %q must be one of low, medium, high, xhigh", ErrInvalidConfig, l.AdjudicatorEffort)
		}
	}
	return nil
}

// validateWebSearchConfig normalizes and validates the optional web search backend. Negative
// numeric values are rejected even while Endpoint is empty so an obvious typo cannot hide behind
// the disabled feature. Defaults and strict URL/range rules apply only once Endpoint is set.
func validateWebSearchConfig(w *WebSearchConfig) error {
	negatives := []struct {
		name string
		val  int
	}{
		{"timeout_s", w.TimeoutS},
		{"default_max_results", w.DefaultMaxResults},
		{"max_results_cap", w.MaxResultsCap},
		{"default_fetch_chars", w.DefaultFetchChars},
		{"max_fetch_chars", w.MaxFetchChars},
	}
	for _, n := range negatives {
		if n.val < 0 {
			return fmt.Errorf("%w: web_search.%s must not be negative, got %d", ErrInvalidConfig, n.name, n.val)
		}
	}

	w.Endpoint = strings.TrimRight(strings.TrimSpace(w.Endpoint), "/")
	w.DefaultLanguage = strings.TrimSpace(w.DefaultLanguage)
	if w.Endpoint == "" {
		return nil
	}

	def := DefaultWebSearchConfig()
	if w.TimeoutS == 0 {
		w.TimeoutS = def.TimeoutS
	}
	if w.DefaultMaxResults == 0 {
		w.DefaultMaxResults = def.DefaultMaxResults
	}
	if w.MaxResultsCap == 0 {
		w.MaxResultsCap = def.MaxResultsCap
	}
	if w.DefaultFetchChars == 0 {
		w.DefaultFetchChars = def.DefaultFetchChars
	}
	if w.MaxFetchChars == 0 {
		w.MaxFetchChars = def.MaxFetchChars
	}

	u, err := url.Parse(w.Endpoint)
	if err != nil {
		return fmt.Errorf("%w: web_search.endpoint %q is not a valid URL: %v", ErrInvalidConfig, w.Endpoint, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: web_search.endpoint %q must use http or https scheme", ErrInvalidConfig, w.Endpoint)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: web_search.endpoint %q must include a host", ErrInvalidConfig, w.Endpoint)
	}
	if u.User != nil {
		return fmt.Errorf("%w: web_search.endpoint %q must not contain userinfo", ErrInvalidConfig, w.Endpoint)
	}
	if u.Fragment != "" {
		return fmt.Errorf("%w: web_search.endpoint %q must not contain a fragment", ErrInvalidConfig, w.Endpoint)
	}

	if w.TimeoutS < 1 || w.TimeoutS > 120 {
		return fmt.Errorf("%w: web_search.timeout_s must be in 1..120, got %d", ErrInvalidConfig, w.TimeoutS)
	}
	if w.DefaultMaxResults < 1 || w.DefaultMaxResults > 50 {
		return fmt.Errorf("%w: web_search.default_max_results must be in 1..50, got %d", ErrInvalidConfig, w.DefaultMaxResults)
	}
	if w.MaxResultsCap < 1 || w.MaxResultsCap > 50 {
		return fmt.Errorf("%w: web_search.max_results_cap must be in 1..50, got %d", ErrInvalidConfig, w.MaxResultsCap)
	}
	if w.DefaultMaxResults > w.MaxResultsCap {
		return fmt.Errorf("%w: web_search.default_max_results (%d) must not exceed max_results_cap (%d)", ErrInvalidConfig, w.DefaultMaxResults, w.MaxResultsCap)
	}
	if w.DefaultFetchChars < 256 || w.DefaultFetchChars > 64000 {
		return fmt.Errorf("%w: web_search.default_fetch_chars must be in 256..64000, got %d", ErrInvalidConfig, w.DefaultFetchChars)
	}
	if w.MaxFetchChars < 256 || w.MaxFetchChars > 64000 {
		return fmt.Errorf("%w: web_search.max_fetch_chars must be in 256..64000, got %d", ErrInvalidConfig, w.MaxFetchChars)
	}
	if w.DefaultFetchChars > w.MaxFetchChars {
		return fmt.Errorf("%w: web_search.default_fetch_chars (%d) must not exceed max_fetch_chars (%d)", ErrInvalidConfig, w.DefaultFetchChars, w.MaxFetchChars)
	}
	return nil
}

func validateSwarmConfig(s *SwarmConfig) error {
	if s.MaxWorkersPerSwarm < 0 {
		return fmt.Errorf("%w: swarm.max_workers_per_swarm must be >= 0, got %d", ErrInvalidConfig, s.MaxWorkersPerSwarm)
	}
	if s.MaxWorkersPerSwarm > 16 {
		return fmt.Errorf("%w: swarm.max_workers_per_swarm must be <= 16, got %d", ErrInvalidConfig, s.MaxWorkersPerSwarm)
	}
	if s.MaxReviewWorkers < 0 {
		return fmt.Errorf("%w: swarm.max_review_workers must be >= 0, got %d", ErrInvalidConfig, s.MaxReviewWorkers)
	}
	if s.MaxReviewWorkers > 5 {
		return fmt.Errorf("%w: swarm.max_review_workers must be <= 5, got %d", ErrInvalidConfig, s.MaxReviewWorkers)
	}
	if s.DefaultTimeoutS < 0 {
		return fmt.Errorf("%w: swarm.default_timeout_s must be >= 0, got %d", ErrInvalidConfig, s.DefaultTimeoutS)
	}
	if s.AnchorTimeoutS < 0 {
		return fmt.Errorf("%w: swarm.anchor_timeout_s must be >= 0, got %d", ErrInvalidConfig, s.AnchorTimeoutS)
	}
	if s.DefaultMaxToolSteps < 0 {
		return fmt.Errorf("%w: swarm.default_max_tool_steps must be >= 0, got %d", ErrInvalidConfig, s.DefaultMaxToolSteps)
	}
	if s.RetentionHours < 0 {
		return fmt.Errorf("%w: swarm.retention_hours must be >= 0, got %d", ErrInvalidConfig, s.RetentionHours)
	}
	if s.MaxRetainedRuns < 0 || s.MaxRetainedRuns > MaxUserSwarmMaxRetainedRuns {
		return fmt.Errorf("%w: swarm.max_retained_runs must be in 0..%d, got %d", ErrInvalidConfig, MaxUserSwarmMaxRetainedRuns, s.MaxRetainedRuns)
	}
	if !isFiniteNonNeg(s.DefaultMaxCostUSD) {
		return fmt.Errorf("%w: swarm.default_max_cost_usd must be finite and >= 0, got %v", ErrInvalidConfig, s.DefaultMaxCostUSD)
	}
	if s.Phase2TimeoutSec < 0 || s.Phase2TimeoutSec > 3600 {
		return fmt.Errorf("%w: swarm.phase2_timeout_s must be in 0..3600, got %d", ErrInvalidConfig, s.Phase2TimeoutSec)
	}
	effectiveMaxReviewCap := s.MaxReviewWorkers
	if effectiveMaxReviewCap == 0 {
		effectiveMaxReviewCap = 5
	}
	effectiveMaxSwarmCap := s.MaxWorkersPerSwarm
	if effectiveMaxSwarmCap == 0 {
		effectiveMaxSwarmCap = 6
	}
	if len(s.Presets) == 0 {
		return nil
	}
	presetNames := make([]string, 0, len(s.Presets))
	for name := range s.Presets {
		presetNames = append(presetNames, name)
	}
	sort.Strings(presetNames)
	for _, name := range presetNames {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: swarm.presets contains blank preset name", ErrInvalidConfig)
		}
		if err := validateLearningIdentifier("swarm.presets key", name); err != nil {
			return err
		}
		p := s.Presets[name]
		prefix := "swarm.presets." + name
		switch p.Kind {
		case "explore", "plan", "review", "custom":
		default:
			return fmt.Errorf("%w: %s.kind %q invalid (must be explore, plan, review, or custom)", ErrInvalidConfig, prefix, p.Kind)
		}
		switch p.IsolationMode {
		case "", "blind", "shared_board":
		default:
			return fmt.Errorf("%w: %s.isolation_mode %q invalid (must be blind or shared_board)", ErrInvalidConfig, prefix, p.IsolationMode)
		}
		if p.DefaultWorkerCount < 0 {
			return fmt.Errorf("%w: %s.default_worker_count must be >= 0, got %d", ErrInvalidConfig, prefix, p.DefaultWorkerCount)
		}
		if p.MaxWorkers < 0 {
			return fmt.Errorf("%w: %s.max_workers must be >= 0, got %d", ErrInvalidConfig, prefix, p.MaxWorkers)
		}
		if p.Quorum < 0 {
			return fmt.Errorf("%w: %s.quorum must be >= 0, got %d", ErrInvalidConfig, prefix, p.Quorum)
		}
		if p.FallbackMaxWorkers < 0 {
			return fmt.Errorf("%w: %s.fallback_max_workers must be >= 0, got %d", ErrInvalidConfig, prefix, p.FallbackMaxWorkers)
		}
		if p.TimeoutS < 0 {
			return fmt.Errorf("%w: %s.timeout_s must be >= 0, got %d", ErrInvalidConfig, prefix, p.TimeoutS)
		}
		if !isFiniteNonNeg(p.MaxCostUSD) {
			return fmt.Errorf("%w: %s.max_cost_usd must be finite and >= 0, got %v", ErrInvalidConfig, prefix, p.MaxCostUSD)
		}
		isReviewPreset := strings.EqualFold(name, "review") ||
			strings.EqualFold(name, "final_review") ||
			p.Kind == "review" ||
			p.IsolationMode == "blind" ||
			p.AnchorAdjudicates
		totalTemplateMembers := len(p.Lenses)
		if p.Anchor != nil {
			totalTemplateMembers++
		}
		if isReviewPreset {
			if p.MaxWorkers > effectiveMaxReviewCap {
				return fmt.Errorf("%w: %s.max_workers %d exceeds review cap %d", ErrInvalidConfig, prefix, p.MaxWorkers, effectiveMaxReviewCap)
			}
			if p.DefaultWorkerCount > effectiveMaxReviewCap {
				return fmt.Errorf("%w: %s.default_worker_count %d exceeds review cap %d", ErrInvalidConfig, prefix, p.DefaultWorkerCount, effectiveMaxReviewCap)
			}
			if len(p.Lenses) > effectiveMaxReviewCap {
				return fmt.Errorf("%w: %s.lenses count %d exceeds review cap %d", ErrInvalidConfig, prefix, len(p.Lenses), effectiveMaxReviewCap)
			}
			if totalTemplateMembers > effectiveMaxReviewCap {
				return fmt.Errorf("%w: %s template member count %d exceeds review cap %d", ErrInvalidConfig, prefix, totalTemplateMembers, effectiveMaxReviewCap)
			}
		}
		if p.MaxWorkers > effectiveMaxSwarmCap {
			return fmt.Errorf("%w: %s.max_workers %d exceeds swarm cap %d", ErrInvalidConfig, prefix, p.MaxWorkers, effectiveMaxSwarmCap)
		}
		if p.DefaultWorkerCount > effectiveMaxSwarmCap {
			return fmt.Errorf("%w: %s.default_worker_count %d exceeds swarm cap %d", ErrInvalidConfig, prefix, p.DefaultWorkerCount, effectiveMaxSwarmCap)
		}
		if len(p.Lenses) > effectiveMaxSwarmCap {
			return fmt.Errorf("%w: %s.lenses count %d exceeds swarm cap %d", ErrInvalidConfig, prefix, len(p.Lenses), effectiveMaxSwarmCap)
		}
		if totalTemplateMembers > effectiveMaxSwarmCap {
			return fmt.Errorf("%w: %s template member count %d exceeds swarm cap %d", ErrInvalidConfig, prefix, totalTemplateMembers, effectiveMaxSwarmCap)
		}
		if p.MaxWorkers > 0 && p.DefaultWorkerCount > p.MaxWorkers {
			return fmt.Errorf("%w: %s.default_worker_count %d exceeds max_workers %d", ErrInvalidConfig, prefix, p.DefaultWorkerCount, p.MaxWorkers)
		}
		if p.MaxWorkers > 0 && len(p.Lenses) > p.MaxWorkers {
			return fmt.Errorf("%w: %s.lenses count %d exceeds max_workers %d", ErrInvalidConfig, prefix, len(p.Lenses), p.MaxWorkers)
		}
		seenIDs := make(map[string]bool, len(p.Lenses)+1)
		if p.Anchor != nil {
			if err := validateSwarmMemberTemplate(prefix+".anchor", *p.Anchor, seenIDs); err != nil {
				return err
			}
		}
		for i, lens := range p.Lenses {
			scope := fmt.Sprintf("%s.lenses[%d]", prefix, i)
			if err := validateSwarmMemberTemplate(scope, lens, seenIDs); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSwarmMemberTemplate(scope string, m SwarmMemberTemplate, seenIDs map[string]bool) error {
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%w: %s.id is empty", ErrInvalidConfig, scope)
	}
	if err := validateLearningIdentifier(scope+".id", m.ID); err != nil {
		return err
	}
	if seenIDs[m.ID] {
		return fmt.Errorf("%w: %s duplicate member id %q", ErrInvalidConfig, scope, m.ID)
	}
	seenIDs[m.ID] = true
	if m.Effort != "" && !IsValidEffortLevel(m.Effort) {
		return fmt.Errorf("%w: %s.effort %q invalid (must be low|medium|high|xhigh|max)", ErrInvalidConfig, scope, m.Effort)
	}
	if m.Role != "" {
		switch m.Role {
		case RoleArchitect, RoleImplementer, RoleReviewer, RoleFast:
		default:
			return fmt.Errorf("%w: %s.role %q invalid", ErrInvalidConfig, scope, m.Role)
		}
	}
	if m.MaxToolSteps < 0 {
		return fmt.Errorf("%w: %s.max_tool_steps must be >= 0, got %d", ErrInvalidConfig, scope, m.MaxToolSteps)
	}
	if err := validateLearningIdentifier(scope+".engine", m.Engine); err != nil {
		return err
	}
	if err := validateLearningIdentifier(scope+".model", m.Model); err != nil {
		return err
	}
	if err := validateLearningIdentifier(scope+".behavior_profile", m.BehaviorProfile); err != nil {
		return err
	}
	return nil
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be http:// or https:// URL with host, got %q", raw)
	}
	return nil
}

func validateOriginURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("origin must be non-empty without leading/trailing whitespace, got %q", raw)
	}
	if strings.ContainsAny(raw, "*?[]\\#") {
		return fmt.Errorf("origin must not contain wildcard, backslash, query, or fragment characters, got %q", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("must be http:// or https:// origin with host, got %q", raw)
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.RawPath != "" && u.RawPath != "/") {
		return fmt.Errorf("origin must not contain userinfo, path, query, or fragment, got %q", raw)
	}
	return nil
}

type cronFieldSpec struct {
	name string
	min  int
	max  int
}

var cronFieldSpecs = [5]cronFieldSpec{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day-of-month", min: 1, max: 31},
	{name: "month", min: 1, max: 12},
	{name: "day-of-week", min: 0, max: 7},
}

// ValidateCronSchedule validates a standard 5-field cron expression
// (minute 0..59, hour 0..23, day-of-month 1..31, month 1..12, day-of-week 0..7).
func ValidateCronSchedule(expr string) error {
	for _, r := range expr {
		if r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("%w: cron schedule contains NUL or control character", ErrInvalidConfig)
		}
		if unicode.IsSpace(r) && r != ' ' {
			return fmt.Errorf("%w: cron schedule contains unsupported whitespace character", ErrInvalidConfig)
		}
	}
	fields := strings.Fields(expr)
	if len(fields) == 0 {
		return fmt.Errorf("%w: cron schedule is empty", ErrInvalidConfig)
	}
	if len(fields) != len(cronFieldSpecs) {
		return fmt.Errorf("%w: cron schedule must have exactly 5 fields, got %d", ErrInvalidConfig, len(fields))
	}
	for i, field := range fields {
		if err := validateCronField(field, cronFieldSpecs[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateCronField(field string, spec cronFieldSpec) error {
	items := strings.Split(field, ",")
	for _, item := range items {
		if item == "" {
			return fmt.Errorf("%w: cron %s field %q contains empty comma item", ErrInvalidConfig, spec.name, field)
		}
		base, stepStr, hasStep := strings.Cut(item, "/")
		if hasStep {
			if strings.Contains(stepStr, "/") {
				return fmt.Errorf("%w: cron %s atom %q contains multiple '/'", ErrInvalidConfig, spec.name, item)
			}
			step, err := parseCronUint(stepStr)
			if err != nil {
				return fmt.Errorf("%w: cron %s atom %q invalid step: %v", ErrInvalidConfig, spec.name, item, err)
			}
			if step <= 0 {
				return fmt.Errorf("%w: cron %s atom %q step must be >= 1, got %d", ErrInvalidConfig, spec.name, item, step)
			}
		}
		if base == "*" {
			continue
		}
		if loStr, hiStr, isRange := strings.Cut(base, "-"); isRange {
			if strings.Contains(hiStr, "-") {
				return fmt.Errorf("%w: cron %s atom %q contains multiple '-'", ErrInvalidConfig, spec.name, item)
			}
			lo, err := parseCronUint(loStr)
			if err != nil {
				return fmt.Errorf("%w: cron %s atom %q invalid range start: %v", ErrInvalidConfig, spec.name, item, err)
			}
			hi, err := parseCronUint(hiStr)
			if err != nil {
				return fmt.Errorf("%w: cron %s atom %q invalid range end: %v", ErrInvalidConfig, spec.name, item, err)
			}
			if lo < spec.min || lo > spec.max {
				return fmt.Errorf("%w: cron %s value %d out of range %d..%d", ErrInvalidConfig, spec.name, lo, spec.min, spec.max)
			}
			if hi < spec.min || hi > spec.max {
				return fmt.Errorf("%w: cron %s value %d out of range %d..%d", ErrInvalidConfig, spec.name, hi, spec.min, spec.max)
			}
			if lo > hi {
				return fmt.Errorf("%w: cron %s range %d-%d is reversed", ErrInvalidConfig, spec.name, lo, hi)
			}
			continue
		}
		if hasStep {
			return fmt.Errorf("%w: cron %s atom %q step requires '*' or 'N-M' range", ErrInvalidConfig, spec.name, item)
		}
		v, err := parseCronUint(base)
		if err != nil {
			return fmt.Errorf("%w: cron %s atom %q: %v", ErrInvalidConfig, spec.name, item, err)
		}
		if v < spec.min || v > spec.max {
			return fmt.Errorf("%w: cron %s value %d out of range %d..%d", ErrInvalidConfig, spec.name, v, spec.min, spec.max)
		}
	}
	return nil
}

func parseCronUint(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty numeric token")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("non-numeric token %q", s)
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q: %w", s, err)
	}
	return v, nil
}
