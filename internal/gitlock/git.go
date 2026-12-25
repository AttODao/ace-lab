package gitlock

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/procutil"
)

const defaultGitWaitDelay = 500 * time.Millisecond

// RunGit executes `git args...` inside dir with optional extraEnv entries,
// isolated in its own process group so context cancellation terminates the
// entire git subprocess tree.
func RunGit(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	procutil.ConfigureCmdPGID(cmd, defaultGitWaitDelay)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, errText)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// ResolveGitCommonDir returns the cleaned absolute path to the shared git
// common directory for dir via `git rev-parse --git-common-dir`.
func ResolveGitCommonDir(ctx context.Context, dir string) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("gitlock: resolve abs dir %q: %w", dir, err)
	}
	out, err := RunGit(ctx, absDir, nil, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("gitlock: resolve git common dir: %w", err)
	}
	commonDir := strings.TrimSpace(string(out))
	if commonDir == "" {
		return "", fmt.Errorf("gitlock: resolve git common dir: empty output for %q", absDir)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(absDir, commonDir)
	}
	return filepath.Clean(commonDir), nil
}
