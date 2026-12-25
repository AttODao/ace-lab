package policy_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/policy"
)

func TestCustomAllowProbeRulePrecedesSimpleAllowlistAndTimeoutErrors(t *testing.T) {
	wt := t.TempDir()
	cfg := &config.DaemonConfig{
		Approvals: config.ApprovalsConfig{
			AllowProbeCommands: []config.ProbeCommandRule{
				{
					Binary:      "uname",
					DeniedFlags: []string{"-a"},
				},
			},
		},
	}
	broker := policy.NewBroker(cfg)
	sctx := policy.SessionContext{SessionID: "s1", WorktreePath: wt, Mode: "act"}

	// Custom denied_flags on a simpleAllowlistedProbes binary must be enforced.
	if _, err := broker.ValidateReadOnlyProbe(sctx, "uname -a"); !errors.Is(err, policy.ErrPolicyDenied) {
		t.Fatalf("uname -a with custom denied_flags err = %v, want ErrPolicyDenied", err)
	}
	if _, err := broker.ValidateReadOnlyProbe(sctx, "uname -s"); err != nil {
		t.Fatalf("uname -s unexpectedly denied: %v", err)
	}

	// RunVerifiedProbe timeout must return context.DeadlineExceeded (never ExitCode -1 with err == nil).
	fakeBinDir := t.TempDir()
	slowBin := filepath.Join(fakeBinDir, "slowprobe")
	script := "#!/bin/sh\nexec sleep 30\n"
	if err := os.WriteFile(slowBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write slowprobe: %v", err)
	}
	cfg2 := &config.DaemonConfig{
		Approvals: config.ApprovalsConfig{
			AllowProbeCommands: []config.ProbeCommandRule{{Binary: "slowprobe"}},
		},
	}
	broker2 := policy.NewBroker(cfg2, policy.WithLookPath(func(name string) (string, error) {
		if name == "slowprobe" {
			return slowBin, nil
		}
		return "", errors.New("not found")
	}))
	_, err := broker2.RunVerifiedProbe(context.Background(), sctx, "slowprobe", 40*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunVerifiedProbe timeout err = %v, want context.DeadlineExceeded", err)
	}
}
