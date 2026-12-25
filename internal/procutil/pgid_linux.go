//go:build linux

// Package procutil provides low-level process group, bounded buffer, UTF-8 text,
// and atomic filesystem helpers shared across ace-lab packages.
package procutil

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// NewSysProcAttr returns a SysProcAttr that isolates the child into its own
// process group and requests SIGTERM if the parent process dies.
func NewSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGTERM,
	}
}

// ConfigureCmdPGID configures cmd to run in its own process group and to
// SIGKILL the entire process group when its context is canceled.
func ConfigureCmdPGID(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = NewSysProcAttr()
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 1 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = waitDelay
}
