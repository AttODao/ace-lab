//go:build !linux && !darwin

package procutil

import (
	"errors"
	"fmt"
	"strings"
)

// ProbeBwrapAvailable returns false on unsupported platforms.
func ProbeBwrapAvailable() bool {
	return false
}

// ProbeLandlockABI returns ErrSandboxUnavailable on unsupported platforms.
func ProbeLandlockABI() (int, error) {
	return 0, ErrSandboxUnavailable
}

// ApplyLandlockToCurrentProcess returns ErrSandboxUnavailable on unsupported platforms.
func ApplyLandlockToCurrentProcess(_ SandboxPolicy) error {
	return ErrSandboxUnavailable
}

// RunLandlockTrampoline returns ErrSandboxUnavailable on unsupported platforms.
func RunLandlockTrampoline(_ []string) error {
	return ErrSandboxUnavailable
}

// PrepareSandboxedCommand passes through when Mode=="off", fails closed with ErrSandboxUnavailable
// when FailIfUnavailable is true, and passes through only when FailIfUnavailable is false.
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
	if policy.FailIfUnavailable {
		return PreparedCommand{}, fmt.Errorf("%w: backend=%s", ErrSandboxUnavailable, backend)
	}
	return withSentinelEnv(passThroughCommand(exe, args), policy.SentinelEnv), nil
}
