package procutil

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// SandboxMode specifies the filesystem isolation strength applied to a child process.
type SandboxMode string

const (
	SandboxModeOff            SandboxMode = "off"
	SandboxModeReadOnly       SandboxMode = "read_only"
	SandboxModeWorkspaceWrite SandboxMode = "workspace_write"
)

// SandboxBackend selects the OS-native isolation mechanism.
type SandboxBackend string

const (
	SandboxBackendAuto     SandboxBackend = "auto"
	SandboxBackendLandlock SandboxBackend = "landlock"
	SandboxBackendBwrap    SandboxBackend = "bwrap"
	SandboxBackendSeatbelt SandboxBackend = "seatbelt"
)

const (
	// SandboxPolicyEnvVar carries the JSON-serialized SandboxPolicy to a re-exec Landlock trampoline.
	SandboxPolicyEnvVar = "ACE_LAB_SANDBOX_POLICY_JSON"
	// DefaultTrampolineArg is the default subcommand argument passed to TrampolineExe.
	DefaultTrampolineArg = "__ace_sandbox_exec"
)

// ErrSandboxUnavailable is returned when an active sandbox mode cannot be enforced on the current host
// and SandboxPolicy.FailIfUnavailable is true.
var ErrSandboxUnavailable = errors.New("procutil: sandbox unavailable")

// SandboxPolicy describes the OS-native isolation constraints for a child subprocess.
type SandboxPolicy struct {
	Mode               SandboxMode       `json:"mode"`
	Backend            SandboxBackend    `json:"backend,omitempty"`
	WorktreePath       string            `json:"worktree_path,omitempty"`
	ScratchDir         string            `json:"scratch_dir,omitempty"`
	ExtraWritablePaths []string          `json:"extra_writable_paths,omitempty"`
	DeniedReadPaths    []string          `json:"denied_read_paths,omitempty"`
	AllowNetwork       bool              `json:"allow_network"`
	FailIfUnavailable  bool              `json:"fail_if_unavailable"`
	TrampolineExe      string            `json:"trampoline_exe,omitempty"`
	TrampolineArg      string            `json:"trampoline_arg,omitempty"`
	SentinelUnixSocket string            `json:"sentinel_unix_socket,omitempty"`
	SentinelEnv        map[string]string `json:"-"`
}

// PreparedCommand holds the transformed executable, arguments, extra environment variables,
// and resolved backend returned by PrepareSandboxedCommand.
type PreparedCommand struct {
	Exe      string
	Args     []string
	ExtraEnv map[string]string
	Backend  SandboxBackend
}

// NormalizeSandboxMode validates and normalizes a SandboxMode, treating empty string as SandboxModeOff.
func NormalizeSandboxMode(mode SandboxMode) (SandboxMode, error) {
	switch SandboxMode(strings.TrimSpace(string(mode))) {
	case "", SandboxModeOff:
		return SandboxModeOff, nil
	case SandboxModeReadOnly:
		return SandboxModeReadOnly, nil
	case SandboxModeWorkspaceWrite:
		return SandboxModeWorkspaceWrite, nil
	default:
		return "", fmt.Errorf("procutil: invalid sandbox mode %q", mode)
	}
}

// NormalizeSandboxBackend validates and normalizes a SandboxBackend, treating empty string as SandboxBackendAuto.
func NormalizeSandboxBackend(backend SandboxBackend) (SandboxBackend, error) {
	switch SandboxBackend(strings.TrimSpace(string(backend))) {
	case "", SandboxBackendAuto:
		return SandboxBackendAuto, nil
	case SandboxBackendLandlock:
		return SandboxBackendLandlock, nil
	case SandboxBackendBwrap:
		return SandboxBackendBwrap, nil
	case SandboxBackendSeatbelt:
		return SandboxBackendSeatbelt, nil
	default:
		return "", fmt.Errorf("procutil: invalid sandbox backend %q", backend)
	}
}

// DefaultDeniedHostReadPaths returns the default host credential paths under homeDir
// (~/.ssh, ~/.aws, ~/.kube, ~/.config/gcloud, ~/.npmrc, ~/.netrc) plus any extraSecretFiles.
// When homeDir is empty, os.UserHomeDir is consulted if available.
func DefaultDeniedHostReadPaths(homeDir string, extraSecretFiles []string) []string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		if detected, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(detected)
		}
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if clean == "." || clean == "/" {
			return
		}
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	if home != "" {
		cleanHome := filepath.Clean(home)
		for _, rel := range []string{
			".ssh",
			".aws",
			".kube",
			filepath.Join(".config", "gcloud"),
			".npmrc",
			".netrc",
		} {
			add(filepath.Join(cleanHome, rel))
		}
	}
	for _, extra := range extraSecretFiles {
		add(extra)
	}
	return out
}

// MarshalSandboxPolicy serializes policy to compact JSON for transfer to a trampoline subprocess.
func MarshalSandboxPolicy(policy SandboxPolicy) (string, error) {
	if _, err := NormalizeSandboxMode(policy.Mode); err != nil {
		return "", err
	}
	if _, err := NormalizeSandboxBackend(policy.Backend); err != nil {
		return "", err
	}
	data, err := json.Marshal(policy)
	if err != nil {
		return "", fmt.Errorf("procutil: marshal sandbox policy: %w", err)
	}
	return string(data), nil
}

// UnmarshalSandboxPolicy decodes and validates a JSON-serialized SandboxPolicy.
func UnmarshalSandboxPolicy(raw string) (SandboxPolicy, error) {
	var policy SandboxPolicy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		return SandboxPolicy{}, fmt.Errorf("procutil: unmarshal sandbox policy: %w", err)
	}
	mode, err := NormalizeSandboxMode(policy.Mode)
	if err != nil {
		return SandboxPolicy{}, err
	}
	backend, err := NormalizeSandboxBackend(policy.Backend)
	if err != nil {
		return SandboxPolicy{}, err
	}
	policy.Mode = mode
	policy.Backend = backend
	return policy, nil
}

// EncodeSandboxPolicyEnv encodes policy as an environment variable name/value pair.
func EncodeSandboxPolicyEnv(policy SandboxPolicy) (string, string, error) {
	encoded, err := MarshalSandboxPolicy(policy)
	if err != nil {
		return "", "", err
	}
	return SandboxPolicyEnvVar, encoded, nil
}

// DecodeSandboxPolicyFromEnv decodes SandboxPolicy from an environment lookup function.
// Returns (zero, false, nil) when SandboxPolicyEnvVar is not set.
func DecodeSandboxPolicyFromEnv(lookup func(string) (string, bool)) (SandboxPolicy, bool, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, ok := lookup(SandboxPolicyEnvVar)
	if !ok || strings.TrimSpace(raw) == "" {
		return SandboxPolicy{}, false, nil
	}
	policy, err := UnmarshalSandboxPolicy(raw)
	if err != nil {
		return SandboxPolicy{}, true, err
	}
	return policy, true, nil
}

func validateSandboxPath(p string) (string, error) {
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", fmt.Errorf("procutil: sandbox path %q contains forbidden control character", p)
	}
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", nil
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("procutil: sandbox path %q must be absolute", p)
	}
	clean := filepath.Clean(trimmed)
	if clean == "/" {
		return "", errors.New("procutil: sandbox path cannot be root directory \"/\"")
	}
	return clean, nil
}

// evalSymlinksBestEffort resolves symlinks for clean, following dangling symlinks and
// falling back to resolving the deepest existing ancestor directory when clean itself
// does not exist on disk yet.
func evalSymlinksBestEffort(clean string) (string, bool) {
	return evalSymlinksBestEffortDepth(clean, 0)
}

func evalSymlinksBestEffortDepth(clean string, depth int) (string, bool) {
	const maxSymlinkDepth = 40
	if depth > maxSymlinkDepth {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}

	if linfo, lerr := os.Lstat(clean); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		target, rerr := os.Readlink(clean)
		if rerr != nil {
			return "", false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(clean), target)
		}
		return evalSymlinksBestEffortDepth(filepath.Clean(target), depth+1)
	}

	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
	}
}

// expandPathsWithSymlinks returns each cleaned path together with its canonical EvalSymlinks
// target (if distinct), preserving deterministic order and rejecting any target that resolves to "/".
func expandPathsWithSymlinks(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths)*2)
	seen := make(map[string]struct{}, len(paths)*2)
	add := func(p string) {
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range paths {
		clean := filepath.Clean(p)
		add(clean)
		if resolved, ok := evalSymlinksBestEffort(clean); ok {
			if resolved == "/" {
				return nil, fmt.Errorf("procutil: sandbox path %q resolves to root directory \"/\"", p)
			}
			if resolved != clean {
				add(resolved)
			}
		}
	}
	return out, nil
}

func collectWritablePaths(policy SandboxPolicy) ([]string, error) {
	raw := make([]string, 0, 2+len(policy.ExtraWritablePaths))
	raw = append(raw, policy.WorktreePath, policy.ScratchDir)
	raw = append(raw, policy.ExtraWritablePaths...)
	var out []string
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		clean, err := validateSandboxPath(entry)
		if err != nil {
			return nil, err
		}
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out, nil
}

func collectDeniedReadPaths(policy SandboxPolicy) ([]string, error) {
	var out []string
	seen := make(map[string]struct{}, len(policy.DeniedReadPaths))
	for _, entry := range policy.DeniedReadPaths {
		clean, err := validateSandboxPath(entry)
		if err != nil {
			return nil, err
		}
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out, nil
}

func pathsOverlap(a, b string) bool {
	ac := filepath.Clean(a)
	bc := filepath.Clean(b)
	if ac == bc {
		return true
	}
	sep := string(filepath.Separator)
	if ac == sep || bc == sep {
		return true
	}
	return strings.HasPrefix(ac, bc+sep) || strings.HasPrefix(bc, ac+sep)
}

func prefixOverlapsDenied(prefix string, denied []string) bool {
	candidates := []string{filepath.Clean(prefix)}
	if resolved, ok := evalSymlinksBestEffort(candidates[0]); ok && resolved != candidates[0] {
		candidates = append(candidates, resolved)
	}
	for _, c := range candidates {
		for _, d := range denied {
			if pathsOverlap(c, d) {
				return true
			}
		}
	}
	return false
}

func isStrictlyWithinDir(path, dir string) bool {
	p := filepath.Clean(path)
	d := filepath.Clean(dir)
	if p == d {
		return false
	}
	sep := string(filepath.Separator)
	if d == sep {
		return strings.HasPrefix(p, sep)
	}
	return strings.HasPrefix(p, d+sep)
}

func isWithinAnyDir(path string, dirs []string) bool {
	for _, d := range dirs {
		if isStrictlyWithinDir(path, d) {
			return true
		}
	}
	return false
}

// BuildBwrapArgs builds the deterministic bubblewrap argument vector for policy and target command.
// Writable binds are emitted only in workspace_write mode (skipping non-existent paths). Existing
// DeniedReadPaths (and their canonical EvalSymlinks targets) are sorted parent-first and masked
// AFTER binds using --tmpfs + --remount-ro for directories and --ro-bind /dev/null for all
// non-directory entries; non-existent entries and descendants of already-masked directories are
// skipped. --unshare-net is appended when !policy.AllowNetwork.
func BuildBwrapArgs(policy SandboxPolicy, exe string, args []string) ([]string, error) {
	return buildBwrapArgsWithStatAndLstat(policy, exe, args, os.Stat, os.Lstat)
}

func buildBwrapArgsWithStat(
	policy SandboxPolicy,
	exe string,
	args []string,
	statFn func(string) (os.FileInfo, error),
) ([]string, error) {
	if statFn == nil {
		return buildBwrapArgsWithStatAndLstat(policy, exe, args, os.Stat, os.Lstat)
	}
	return buildBwrapArgsWithStatAndLstat(policy, exe, args, statFn, nil)
}

func buildBwrapArgsWithStatAndLstat(
	policy SandboxPolicy,
	exe string,
	args []string,
	statFn func(string) (os.FileInfo, error),
	lstatFn func(string) (os.FileInfo, error),
) ([]string, error) {
	if strings.TrimSpace(exe) == "" {
		return nil, errors.New("procutil: empty executable for bwrap sandbox")
	}
	mode, err := NormalizeSandboxMode(policy.Mode)
	if err != nil {
		return nil, err
	}
	if mode == SandboxModeOff {
		return nil, errors.New("procutil: cannot build bwrap args when sandbox mode is off")
	}
	if statFn == nil {
		statFn = os.Stat
	}

	bwrapArgs := []string{
		"--ro-bind", "/", "/",
		"--unshare-pid",
		"--proc", "/proc",
		"--die-with-parent",
		"--new-session",
	}

	if mode == SandboxModeWorkspaceWrite {
		writable, err := collectWritablePaths(policy)
		if err != nil {
			return nil, err
		}
		expandedWritable, err := expandPathsWithSymlinks(writable)
		if err != nil {
			return nil, err
		}
		for _, w := range expandedWritable {
			if _, serr := statFn(w); serr != nil {
				if errors.Is(serr, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("procutil: stat writable path %q: %w", w, serr)
			}
			bwrapArgs = append(bwrapArgs, "--bind", w, w)
		}
	}

	denied, err := collectDeniedReadPaths(policy)
	if err != nil {
		return nil, err
	}
	expandedDenied, err := expandPathsWithSymlinks(denied)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(expandedDenied, func(a, b string) int {
		if len(a) != len(b) {
			return cmp.Compare(len(a), len(b))
		}
		return strings.Compare(a, b)
	})
	var maskedDirs []string
	for _, d := range expandedDenied {
		if isWithinAnyDir(d, maskedDirs) {
			continue
		}
		info, serr := statFn(d)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				if lstatFn != nil {
					if linfo, lerr := lstatFn(d); lerr == nil && !linfo.IsDir() {
						bwrapArgs = append(bwrapArgs, "--ro-bind", "/dev/null", d)
					}
				}
				continue
			}
			return nil, fmt.Errorf("procutil: stat denied read path %q: %w", d, serr)
		}
		if info.IsDir() {
			bwrapArgs = append(bwrapArgs, "--tmpfs", d, "--remount-ro", d)
			maskedDirs = append(maskedDirs, d)
		} else {
			bwrapArgs = append(bwrapArgs, "--ro-bind", "/dev/null", d)
		}
	}

	if !policy.AllowNetwork {
		bwrapArgs = append(bwrapArgs, "--unshare-net")
	}

	bwrapArgs = append(bwrapArgs, "--", exe)
	bwrapArgs = append(bwrapArgs, args...)
	return bwrapArgs, nil
}

func escapeSBPLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// BuildSeatbeltProfile generates a deterministic macOS Seatbelt (SBPL) profile for /usr/bin/sandbox-exec -p.
// It denies all file writes outside allowed writable directories, denies reads and writes of
// DeniedReadPaths (both original and canonical EvalSymlinks targets), and denies outbound network
// access when !policy.AllowNetwork (while permitting AF_UNIX connections to a non-denied
// SentinelUnixSocket).
func BuildSeatbeltProfile(policy SandboxPolicy) (string, error) {
	mode, err := NormalizeSandboxMode(policy.Mode)
	if err != nil {
		return "", err
	}
	if mode == SandboxModeOff {
		return "", errors.New("procutil: cannot build seatbelt profile when sandbox mode is off")
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write* (literal \"/dev/null\"))\n")

	var expandedSock []string
	if sockPath, err := validateSandboxPath(policy.SentinelUnixSocket); err != nil {
		return "", err
	} else if sockPath != "" {
		expandedSock, err = expandPathsWithSymlinks([]string{sockPath})
		if err != nil {
			return "", err
		}
		for _, sp := range expandedSock {
			fmt.Fprintf(&b, "(allow file-write* (literal \"%s\"))\n", escapeSBPLString(sp))
		}
	}

	if mode == SandboxModeWorkspaceWrite {
		writable, err := collectWritablePaths(policy)
		if err != nil {
			return "", err
		}
		expandedWritable, err := expandPathsWithSymlinks(writable)
		if err != nil {
			return "", err
		}
		for _, w := range expandedWritable {
			fmt.Fprintf(&b, "(allow file-write* (subpath \"%s\"))\n", escapeSBPLString(w))
		}
	}

	denied, err := collectDeniedReadPaths(policy)
	if err != nil {
		return "", err
	}
	expandedDenied, err := expandPathsWithSymlinks(denied)
	if err != nil {
		return "", err
	}
	for _, d := range expandedDenied {
		fmt.Fprintf(&b, "(deny file-read* (subpath \"%s\"))\n", escapeSBPLString(d))
		fmt.Fprintf(&b, "(deny file-write* (subpath \"%s\"))\n", escapeSBPLString(d))
	}

	if !policy.AllowNetwork {
		b.WriteString("(deny network-outbound)\n")
		for _, sp := range expandedSock {
			if prefixOverlapsDenied(sp, expandedDenied) {
				continue
			}
			fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (path-literal \"%s\")))\n", escapeSBPLString(sp))
		}
	}
	return b.String(), nil
}

func withSentinelEnv(cmd PreparedCommand, sentinelEnv map[string]string) PreparedCommand {
	if len(sentinelEnv) == 0 {
		return cmd
	}
	merged := make(map[string]string, len(sentinelEnv)+len(cmd.ExtraEnv))
	for k, v := range sentinelEnv {
		merged[k] = v
	}
	for k, v := range cmd.ExtraEnv {
		merged[k] = v
	}
	cmd.ExtraEnv = merged
	return cmd
}

func buildLandlockTrampolineCommand(policy SandboxPolicy, exe string, args []string) (PreparedCommand, error) {
	trampExe := strings.TrimSpace(policy.TrampolineExe)
	if trampExe == "" {
		return PreparedCommand{}, fmt.Errorf("%w: landlock trampoline executable not configured", ErrSandboxUnavailable)
	}
	trampArg := strings.TrimSpace(policy.TrampolineArg)
	if trampArg == "" {
		trampArg = DefaultTrampolineArg
	}
	envKey, envVal, err := EncodeSandboxPolicyEnv(policy)
	if err != nil {
		return PreparedCommand{}, err
	}
	trampArgs := make([]string, 0, 2+1+len(args))
	trampArgs = append(trampArgs, trampArg, "--", exe)
	trampArgs = append(trampArgs, args...)
	return PreparedCommand{
		Exe:      trampExe,
		Args:     trampArgs,
		ExtraEnv: map[string]string{envKey: envVal},
		Backend:  SandboxBackendLandlock,
	}, nil
}

func passThroughCommand(exe string, args []string) PreparedCommand {
	return PreparedCommand{
		Exe:  exe,
		Args: slices.Clone(args),
	}
}
