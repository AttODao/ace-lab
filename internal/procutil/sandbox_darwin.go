//go:build darwin

package procutil

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

const seatbeltSandboxExecPath = "/usr/bin/sandbox-exec"

var probeSeatbeltFn = ProbeSeatbeltAvailable

// ProbeBwrapAvailable always returns false on macOS.
func ProbeBwrapAvailable() bool {
	return false
}

// ProbeLandlockABI always returns ErrSandboxUnavailable on macOS.
func ProbeLandlockABI() (int, error) {
	return 0, ErrSandboxUnavailable
}

// ProbeSeatbeltAvailable checks whether /usr/bin/sandbox-exec exists and is executable.
func ProbeSeatbeltAvailable() bool {
	info, err := os.Stat(seatbeltSandboxExecPath)
	if err != nil {
		return false
	}
	return !info.IsDir() && info.Mode().Perm()&0o111 != 0
}

// ApplyLandlockToCurrentProcess always returns ErrSandboxUnavailable on macOS.
func ApplyLandlockToCurrentProcess(_ SandboxPolicy) error {
	return ErrSandboxUnavailable
}

// RunLandlockTrampoline always returns ErrSandboxUnavailable on macOS.
func RunLandlockTrampoline(_ []string) error {
	return ErrSandboxUnavailable
}

// PrepareSandboxedCommand transforms (exe, args) according to policy on macOS using Seatbelt.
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

	if (backend == SandboxBackendAuto || backend == SandboxBackendSeatbelt) && probeSeatbeltFn() {
		profile, err := BuildSeatbeltProfile(policy)
		if err != nil {
			return PreparedCommand{}, err
		}
		sbArgs := make([]string, 0, 3+len(args))
		sbArgs = append(sbArgs, "-p", profile, exe)
		sbArgs = append(sbArgs, args...)
		return withSentinelEnv(PreparedCommand{
			Exe:     seatbeltSandboxExecPath,
			Args:    sbArgs,
			Backend: SandboxBackendSeatbelt,
		}, policy.SentinelEnv), nil
	}

	if policy.FailIfUnavailable {
		return PreparedCommand{}, fmt.Errorf("%w: backend=%s", ErrSandboxUnavailable, backend)
	}
	return withSentinelEnv(passThroughCommand(exe, args), policy.SentinelEnv), nil
}
