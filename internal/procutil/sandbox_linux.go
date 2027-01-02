//go:build linux

package procutil

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	// Linux UAPI syscall numbers (identical on amd64 and arm64).
	sysLandlockCreateRuleset = 444
	sysLandlockAddRule       = 445
	sysLandlockRestrictSelf  = 446

	// prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
	prSetNoNewPrivs = 38

	// O_PATH from Linux UAPI <asm-generic/fcntl.h> (010000000 octal = 0x200000 on amd64 & arm64).
	linuxOPath = 0x200000

	// Landlock flags and rule types from <linux/landlock.h>.
	landlockCreateRulesetVersion = 1 << 0
	landlockRulePathBeneath      = 1

	// Landlock filesystem access rights (ABI v1..v3).
	landlockAccessFSExecute    uint64 = 1 << 0
	landlockAccessFSWriteFile  uint64 = 1 << 1
	landlockAccessFSReadFile   uint64 = 1 << 2
	landlockAccessFSReadDir    uint64 = 1 << 3
	landlockAccessFSRemoveDir  uint64 = 1 << 4
	landlockAccessFSRemoveFile uint64 = 1 << 5
	landlockAccessFSMakeChar   uint64 = 1 << 6
	landlockAccessFSMakeDir    uint64 = 1 << 7
	landlockAccessFSMakeReg    uint64 = 1 << 8
	landlockAccessFSMakeSock   uint64 = 1 << 9
	landlockAccessFSMakeFifo   uint64 = 1 << 10
	landlockAccessFSMakeBlock  uint64 = 1 << 11
	landlockAccessFSMakeSym    uint64 = 1 << 12
	landlockAccessFSRefer      uint64 = 1 << 13 // ABI v2
	landlockAccessFSTruncate   uint64 = 1 << 14 // ABI v3

	landlockAccessFSAllV1 = landlockAccessFSExecute |
		landlockAccessFSWriteFile |
		landlockAccessFSReadFile |
		landlockAccessFSReadDir |
		landlockAccessFSRemoveDir |
		landlockAccessFSRemoveFile |
		landlockAccessFSMakeChar |
		landlockAccessFSMakeDir |
		landlockAccessFSMakeReg |
		landlockAccessFSMakeSock |
		landlockAccessFSMakeFifo |
		landlockAccessFSMakeBlock |
		landlockAccessFSMakeSym

	// Landlock network access rights (ABI v4+).
	landlockAccessNetBindTCP    uint64 = 1 << 0
	landlockAccessNetConnectTCP uint64 = 1 << 1
)

// landlockSafeSystemPrefixes lists the strictly allowlisted read-only system paths for Landlock.
// Neither "/", "$HOME", nor blanket "/proc" is ever granted, so host credential files and other
// processes' /proc/<pid>/environ or /proc/<pid>/fd remain excluded by construction.
var landlockSafeSystemPrefixes = []string{
	"/usr",
	"/bin",
	"/lib",
	"/lib64",
	"/nix",
	"/etc/ssl",
	"/etc/resolv.conf",
	"/etc/hosts",
	"/etc/passwd",
	"/etc/group",
	"/etc/localtime",
	"/dev",
	"/proc/self",
	"/tmp",
}

const bwrapProbeTimeout = 2 * time.Second

// Test hooks allowing deterministic unit testing of backend selection without mutating host state.
var (
	probeBwrapOnce   sync.Once
	probeBwrapCached bool
	probeBwrapExecFn = probeBwrapUncached

	probeBwrapFn    = ProbeBwrapAvailable
	lookPathBwrapFn = func() (string, error) { return exec.LookPath("bwrap") }
	probeLandlockFn = ProbeLandlockABI
)

type landlockRulesetAttr struct {
	HandledAccessFS  uint64
	HandledAccessNet uint64
}

// ProbeBwrapAvailable checks (and caches via sync.Once) whether bubblewrap is present in PATH and
// can create an isolated mount/PID namespace in the current environment using a bounded timeout.
func ProbeBwrapAvailable() bool {
	probeBwrapOnce.Do(func() {
		probeBwrapCached = probeBwrapExecFn()
	})
	return probeBwrapCached
}

func resetBwrapProbeCacheForTest() {
	probeBwrapOnce = sync.Once{}
	probeBwrapCached = false
}

func probeBwrapUncached() bool {
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil || strings.TrimSpace(bwrapPath) == "" {
		return false
	}
	probeExe, probeArgs := resolveBwrapProbeTarget()
	ctx, cancel := context.WithTimeout(context.Background(), bwrapProbeTimeout)
	defer cancel()
	args := []string{
		"--ro-bind", "/", "/",
		"--unshare-pid",
		"--proc", "/proc",
		"--die-with-parent",
		"--new-session",
		"--", probeExe,
	}
	args = append(args, probeArgs...)
	cmd := exec.CommandContext(ctx, bwrapPath, args...)
	return cmd.Run() == nil
}

func resolveBwrapProbeTarget() (string, []string) {
	if truePath, err := exec.LookPath("true"); err == nil && truePath != "" {
		return truePath, nil
	}
	if _, err := os.Stat("/bin/true"); err == nil {
		return "/bin/true", nil
	}
	return "/usr/bin/env", []string{"true"}
}

// ProbeLandlockABI queries the running Linux kernel for the highest supported Landlock ABI version.
// Returns (0, err) when Landlock is unsupported or disabled.
func ProbeLandlockABI() (int, error) {
	r1, _, errno := syscall.Syscall(
		sysLandlockCreateRuleset,
		0,
		0,
		uintptr(landlockCreateRulesetVersion),
	)
	if errno != 0 {
		return 0, errno
	}
	return int(r1), nil
}

// ApplyLandlockToCurrentProcess restricts the calling process (and all future children) with
// a strictly allowlist-only Landlock LSM ruleset matching policy. It pins the calling goroutine
// to its OS thread so prctl(PR_SET_NO_NEW_PRIVS) and landlock_restrict_self execute on the exact
// same OS thread, and keeps the thread pinned after restriction succeeds to prevent thread-migration
// sandbox bypass.
func ApplyLandlockToCurrentProcess(policy SandboxPolicy) (retErr error) {
	mode, err := NormalizeSandboxMode(policy.Mode)
	if err != nil {
		return err
	}
	if mode == SandboxModeOff {
		return nil
	}

	abi, err := probeLandlockFn()
	if err != nil || abi <= 0 {
		return fmt.Errorf("%w: landlock unsupported (abi=%d, err=%v)", ErrSandboxUnavailable, abi, err)
	}
	if abi < 4 && !policy.AllowNetwork && policy.FailIfUnavailable {
		return fmt.Errorf("%w: landlock ABI %d lacks TCP network isolation (need ABI >= 4)", ErrSandboxUnavailable, abi)
	}

	workspacePaths, sentinelSock, err := validateLandlockOverlaps(policy)
	if err != nil {
		return err
	}

	runtime.LockOSThread()
	restricted := false
	defer func() {
		if !restricted {
			runtime.UnlockOSThread()
		}
	}()

	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("procutil: prctl(PR_SET_NO_NEW_PRIVS): %w", errno)
	}

	handledFS := landlockAccessFSAllV1
	if abi >= 2 {
		handledFS |= landlockAccessFSRefer
	}
	if abi >= 3 {
		handledFS |= landlockAccessFSTruncate
	}

	attr := landlockRulesetAttr{HandledAccessFS: handledFS}
	attrSize := uintptr(8)
	if abi >= 4 && !policy.AllowNetwork {
		attr.HandledAccessNet = landlockAccessNetBindTCP | landlockAccessNetConnectTCP
		attrSize = 16
	}

	r1, _, errno := syscall.Syscall(
		sysLandlockCreateRuleset,
		uintptr(unsafe.Pointer(&attr)),
		attrSize,
		0,
	)
	if errno != 0 {
		return fmt.Errorf("procutil: landlock_create_ruleset: %w", errno)
	}
	rulesetFD := int(r1)
	defer func() {
		if cerr := syscall.Close(rulesetFD); cerr != nil && retErr == nil {
			retErr = fmt.Errorf("procutil: close landlock ruleset fd: %w", cerr)
		}
	}()

	dirReadAccess := (landlockAccessFSExecute | landlockAccessFSReadFile | landlockAccessFSReadDir) & handledFS
	fileReadAccess := (landlockAccessFSExecute | landlockAccessFSReadFile) & handledFS
	dirWriteAccess := handledFS
	fileWriteAccess := (landlockAccessFSExecute | landlockAccessFSReadFile | landlockAccessFSWriteFile | landlockAccessFSTruncate) & handledFS
	devNullAccess := (landlockAccessFSReadFile | landlockAccessFSWriteFile | landlockAccessFSTruncate) & handledFS

	for _, prefix := range landlockSafeSystemPrefixes {
		if err := addLandlockPathRule(rulesetFD, prefix, dirReadAccess, fileReadAccess, true); err != nil {
			return err
		}
	}
	if err := addLandlockPathRule(rulesetFD, "/dev/null", devNullAccess, devNullAccess, true); err != nil {
		return err
	}
	if sentinelSock != "" {
		if err := addLandlockPathRule(rulesetFD, sentinelSock, devNullAccess, devNullAccess, true); err != nil {
			return err
		}
	}

	for _, wp := range workspacePaths {
		if mode == SandboxModeWorkspaceWrite {
			if err := addLandlockPathRule(rulesetFD, wp, dirWriteAccess, fileWriteAccess, true); err != nil {
				return err
			}
		} else {
			if err := addLandlockPathRule(rulesetFD, wp, dirReadAccess, fileReadAccess, true); err != nil {
				return err
			}
		}
	}

	if _, _, errno := syscall.Syscall(sysLandlockRestrictSelf, uintptr(rulesetFD), 0, 0); errno != 0 {
		return fmt.Errorf("procutil: landlock_restrict_self: %w", errno)
	}
	restricted = true
	return nil
}

// validateLandlockOverlaps verifies that no required Landlock system prefix, /dev/null, optional
// SentinelUnixSocket, or workspace path overlaps any DeniedReadPaths (or their EvalSymlinks targets).
// Because Landlock is strictly additive (cannot punch deny holes inside an allowed prefix), any
// overlap fails closed with ErrSandboxUnavailable instead of silently dropping /nix or /tmp or
// silently allowing a denied path.
func validateLandlockOverlaps(policy SandboxPolicy) ([]string, string, error) {
	denied, err := collectDeniedReadPaths(policy)
	if err != nil {
		return nil, "", err
	}
	resolvedDenied, err := expandPathsWithSymlinks(denied)
	if err != nil {
		return nil, "", err
	}

	workspacePaths, err := collectWritablePaths(policy)
	if err != nil {
		return nil, "", err
	}
	expandedWorkspace, err := expandPathsWithSymlinks(workspacePaths)
	if err != nil {
		return nil, "", err
	}

	sentinelSock, err := validateSandboxPath(policy.SentinelUnixSocket)
	if err != nil {
		return nil, "", err
	}

	if len(resolvedDenied) > 0 {
		for _, prefix := range landlockSafeSystemPrefixes {
			if prefixOverlapsDenied(prefix, resolvedDenied) {
				return nil, "", fmt.Errorf("%w: landlock system prefix %q overlaps denied read path", ErrSandboxUnavailable, prefix)
			}
		}
		if prefixOverlapsDenied("/dev/null", resolvedDenied) {
			return nil, "", fmt.Errorf("%w: landlock /dev/null overlaps denied read path", ErrSandboxUnavailable)
		}
		if sentinelSock != "" && prefixOverlapsDenied(sentinelSock, resolvedDenied) {
			return nil, "", fmt.Errorf("%w: landlock sentinel socket %q overlaps denied read path", ErrSandboxUnavailable, sentinelSock)
		}
		for _, wp := range expandedWorkspace {
			if prefixOverlapsDenied(wp, resolvedDenied) {
				return nil, "", fmt.Errorf("%w: landlock workspace path %q overlaps denied read path", ErrSandboxUnavailable, wp)
			}
		}
	}

	return expandedWorkspace, sentinelSock, nil
}

func addLandlockPathRule(rulesetFD int, path string, dirAccess, fileAccess uint64, ignoreMissing bool) (retErr error) {
	fd, err := syscall.Open(path, linuxOPath|syscall.O_CLOEXEC, 0)
	if err != nil {
		if ignoreMissing && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR)) {
			return nil
		}
		return fmt.Errorf("procutil: open landlock rule path %q: %w", path, err)
	}
	defer func() {
		if cerr := syscall.Close(fd); cerr != nil && retErr == nil {
			retErr = fmt.Errorf("procutil: close landlock path fd %q: %w", path, cerr)
		}
	}()

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("procutil: fstat landlock rule path %q: %w", path, err)
	}
	allowed := fileAccess
	if (st.Mode & syscall.S_IFMT) == syscall.S_IFDIR {
		allowed = dirAccess
	}

	// struct landlock_path_beneath_attr is packed: { __u64 allowed_access; __s32 parent_fd; } (12 bytes).
	var raw [12]byte
	binary.NativeEndian.PutUint64(raw[0:8], allowed)
	binary.NativeEndian.PutUint32(raw[8:12], uint32(int32(fd)))

	if _, _, errno := syscall.Syscall6(
		sysLandlockAddRule,
		uintptr(rulesetFD),
		uintptr(landlockRulePathBeneath),
		uintptr(unsafe.Pointer(&raw[0])),
		0,
		0,
		0,
	); errno != 0 {
		return fmt.Errorf("procutil: landlock_add_rule(%q): %w", path, errno)
	}
	return nil
}

// ApplyLandlockAndExec applies the Landlock policy to the current process and replaces it with exe.
// Intended for use inside the re-exec trampoline subprocess. The calling goroutine stays pinned to
// its OS thread from before prctl(PR_SET_NO_NEW_PRIVS) all the way through syscall.Exec, unlocking
// only if an error occurs before exec succeeds.
func ApplyLandlockAndExec(policy SandboxPolicy, exe string, args []string, env []string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	resolvedExe, err := exec.LookPath(exe)
	if err != nil {
		return fmt.Errorf("procutil: resolve trampoline target %q: %w", exe, err)
	}
	if err := ApplyLandlockToCurrentProcess(policy); err != nil {
		return err
	}
	if env == nil {
		env = os.Environ()
	}
	cleanEnv := make([]string, 0, len(env))
	prefix := SandboxPolicyEnvVar + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	argv := make([]string, 0, 1+len(args))
	argv = append(argv, exe)
	argv = append(argv, args...)
	return syscall.Exec(resolvedExe, argv, cleanEnv)
}

// RunLandlockTrampoline executes the Linux re-exec Landlock trampoline entrypoint.
// It decodes SandboxPolicy from ACE_LAB_SANDBOX_POLICY_JSON, applies Landlock to the current
// process, strips the policy env var, and replaces the process image with the target command.
func RunLandlockTrampoline(args []string) error {
	policy, ok, err := DecodeSandboxPolicyFromEnv(os.LookupEnv)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s environment variable missing", ErrSandboxUnavailable, SandboxPolicyEnvVar)
	}
	rest := args
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) == 0 || strings.TrimSpace(rest[0]) == "" {
		return errors.New("procutil: trampoline requires target executable")
	}
	return ApplyLandlockAndExec(policy, rest[0], rest[1:], os.Environ())
}

// PrepareSandboxedCommand transforms (exe, args) according to policy on Linux.
// When Mode=="off", the command passes through unchanged.
// When Backend=="auto", bubblewrap is preferred if ProbeBwrapAvailable(), falling back to
// Landlock trampoline when ProbeLandlockABI() > 0 && policy.TrampolineExe != "".
// When no requested backend is available: returns ErrSandboxUnavailable if FailIfUnavailable is true,
// or passes through unchanged only when FailIfUnavailable is explicitly false.
func PrepareSandboxedCommand(policy SandboxPolicy, exe string, args []string) (PreparedCommand, error) {
	if strings.TrimSpace(exe) == "" {
		return PreparedCommand{}, errors.New("procutil: empty executable")
	}
	mode, err := NormalizeSandboxMode(policy.Mode)
	if err != nil {
		return PreparedCommand{}, err
	}
	if mode == SandboxModeOff {
		return passThroughCommand(exe, args), nil
	}
	backend, err := NormalizeSandboxBackend(policy.Backend)
	if err != nil {
		return PreparedCommand{}, err
	}
	policy.Mode = mode
	policy.Backend = backend

	tryBwrap := func() (PreparedCommand, bool, error) {
		if !probeBwrapFn() {
			return PreparedCommand{}, false, nil
		}
		bwrapPath, err := lookPathBwrapFn()
		if err != nil || strings.TrimSpace(bwrapPath) == "" {
			return PreparedCommand{}, false, nil
		}
		bwrapArgs, err := BuildBwrapArgs(policy, exe, args)
		if err != nil {
			return PreparedCommand{}, false, err
		}
		return withSentinelEnv(PreparedCommand{
			Exe:     bwrapPath,
			Args:    bwrapArgs,
			Backend: SandboxBackendBwrap,
		}, policy.SentinelEnv), true, nil
	}

	tryLandlock := func() (PreparedCommand, bool, error) {
		abi, err := probeLandlockFn()
		if err != nil || abi <= 0 || strings.TrimSpace(policy.TrampolineExe) == "" {
			return PreparedCommand{}, false, nil
		}
		if abi < 4 && !policy.AllowNetwork && policy.FailIfUnavailable {
			return PreparedCommand{}, false, fmt.Errorf("%w: landlock ABI %d lacks TCP network isolation (need ABI >= 4)", ErrSandboxUnavailable, abi)
		}
		if _, _, err := validateLandlockOverlaps(policy); err != nil {
			return PreparedCommand{}, false, err
		}
		cmd, err := buildLandlockTrampolineCommand(policy, exe, args)
		if err != nil {
			return PreparedCommand{}, false, err
		}
		return withSentinelEnv(cmd, policy.SentinelEnv), true, nil
	}

	switch backend {
	case SandboxBackendBwrap:
		if cmd, ok, err := tryBwrap(); err != nil {
			return PreparedCommand{}, err
		} else if ok {
			return cmd, nil
		}
	case SandboxBackendLandlock:
		if cmd, ok, err := tryLandlock(); err != nil {
			return PreparedCommand{}, err
		} else if ok {
			return cmd, nil
		}
	case SandboxBackendSeatbelt:
		// Seatbelt is macOS-only and unavailable on Linux.
	case SandboxBackendAuto:
		if cmd, ok, err := tryBwrap(); err != nil {
			return PreparedCommand{}, err
		} else if ok {
			return cmd, nil
		}
		if cmd, ok, err := tryLandlock(); err != nil {
			return PreparedCommand{}, err
		} else if ok {
			return cmd, nil
		}
	}

	if policy.FailIfUnavailable {
		return PreparedCommand{}, fmt.Errorf("%w: backend=%s", ErrSandboxUnavailable, backend)
	}
	return withSentinelEnv(passThroughCommand(exe, args), policy.SentinelEnv), nil
}
