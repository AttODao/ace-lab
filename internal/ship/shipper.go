package ship

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// ShipRequest describes a post-gate shipping action.
type ShipRequest struct {
	SessionID             string
	PrimaryProjectID      *string
	WorktreePath          string
	Branch                string
	CommitMessage         string
	AgentCreatedUntracked []string
	PreUntracked          []string
}

// ShipResult captures the outcome of ShipPolicy execution.
type ShipResult struct {
	Policy          string `json:"policy"`
	Noop            bool   `json:"noop,omitempty"`
	CommitSHA       string `json:"commit_sha,omitempty"`
	HandoffRequired bool   `json:"handoff_required,omitempty"`
	Output          string `json:"output,omitempty"`
}

// Shipper applies a configured ShipPolicy after Tier 4 gates pass.
type Shipper interface {
	Ship(ctx context.Context, req ShipRequest) (ShipResult, error)
}

// NoopShipper is bound to Projectless ([GN] General) sessions so zero git commands execute.
type NoopShipper struct{}

// Ship returns a no-op result without invoking git or external hooks.
func (NoopShipper) Ship(_ context.Context, _ ShipRequest) (ShipResult, error) {
	return ShipResult{Policy: "noop", Noop: true}, nil
}

// ConfiguredShipper implements local_commit, pr_review, and auto_merge policies.
type ConfiguredShipper struct {
	cfg config.ShipConfig
}

// NewShipper constructs a Shipper for cfg; Projectless sessions always receive NoopShipper.
func NewShipper(cfg config.ShipConfig, primaryProjectID *string) (Shipper, error) {
	if isProjectless(primaryProjectID) {
		return NoopShipper{}, nil
	}
	policy := cfg.Policy
	if policy == "" {
		policy = "local_commit"
	}
	switch policy {
	case "local_commit", "pr_review", "auto_merge":
		cfg.Policy = policy
		return &ConfiguredShipper{cfg: cfg}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidShipPolicy, policy)
	}
}

// Ship executes the configured shipping policy directly without invoking a shell.
func (s *ConfiguredShipper) Ship(ctx context.Context, req ShipRequest) (ShipResult, error) {
	if isProjectless(req.PrimaryProjectID) {
		return NoopShipper{}.Ship(ctx, req)
	}
	res := ShipResult{Policy: s.cfg.Policy}

	for _, proj := range s.cfg.SelfHostHandoffProjects {
		if req.PrimaryProjectID != nil && proj == *req.PrimaryProjectID {
			res.HandoffRequired = true
			break
		}
	}

	commitMsg := strings.TrimSpace(req.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("ace-lab: session %s checkpoint", req.SessionID)
	}

	if err := gitlock.WithWorktreeLock(ctx, req.WorktreePath, func() error {
		sha, serr := stageAndCommitLocked(ctx, req, commitMsg)
		if serr != nil {
			return serr
		}
		res.CommitSHA = sha
		return nil
	}); err != nil {
		return res, err
	}

	if res.HandoffRequired {
		return res, nil
	}
	output, err := s.runPostCommitPolicyCommands(ctx, req.WorktreePath)
	res.Output = output
	return res, err
}

func collectSelectiveStagePaths(ctx context.Context, req ShipRequest, absWT string, submodules map[string]bool) ([]string, error) {
	toStageSet := make(map[string]bool)
	modDelOut, err := runGit(ctx, req.WorktreePath, nil, "ls-files", "-z", "--modified", "--deleted")
	if err != nil {
		return nil, err
	}
	for _, rel := range splitNUL(modDelOut) {
		if isSkippedFile(rel, filepath.Base(rel), 0) || submodules[rel] {
			continue
		}
		if _, serr := safeJoinWithin(absWT, rel); serr != nil {
			return nil, serr
		}
		if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
			return nil, verr
		}
		skip, skerr := shouldSkipWorkingPath(req.WorktreePath, rel, submodules)
		if skerr != nil {
			return nil, skerr
		}
		if skip {
			continue
		}
		toStageSet[rel] = true
	}

	preSet := stringSet(req.PreUntracked)
	for _, raw := range req.AgentCreatedUntracked {
		rel := filepath.ToSlash(raw)
		if rel == "" || preSet[rel] || submodules[rel] {
			continue
		}
		if isSkippedFile(rel, filepath.Base(rel), 0) {
			continue
		}
		full, serr := safeJoinWithin(absWT, rel)
		if serr != nil {
			return nil, serr
		}
		if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
			return nil, verr
		}
		if _, lerr := os.Lstat(full); errors.Is(lerr, os.ErrNotExist) {
			continue
		} else if lerr != nil {
			return nil, fmt.Errorf("ship: lstat agent-created %s: %w", rel, lerr)
		}
		skip, skerr := shouldSkipWorkingPath(req.WorktreePath, rel, submodules)
		if skerr != nil {
			return nil, skerr
		}
		if skip {
			continue
		}
		toStageSet[rel] = true
	}
	return sortedKeys(toStageSet), nil
}

func stageAndCommitLocked(ctx context.Context, req ShipRequest, commitMsg string) (string, error) {
	gitCommonDir, err := resolveGitCommonDir(ctx, req.WorktreePath)
	if err != nil {
		return "", err
	}
	submodules, err := detectSubmodules(ctx, req.WorktreePath)
	if err != nil {
		return "", err
	}
	absWT, err := filepath.Abs(req.WorktreePath)
	if err != nil {
		return "", fmt.Errorf("ship: abs worktree: %w", err)
	}

	toStage, err := collectSelectiveStagePaths(ctx, req, absWT, submodules)
	if err != nil {
		return "", err
	}
	if len(toStage) > 0 {
		args := append([]string{"add", "-A", "--"}, toStage...)
		if _, err := runGit(ctx, req.WorktreePath, nil, args...); err != nil {
			return "", err
		}
	}

	var commitSHA string
	err = gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		staged, serr := runGit(ctx, req.WorktreePath, nil, "diff", "--cached", "--name-only", "-z")
		if serr != nil {
			return serr
		}
		if strings.TrimSpace(staged) != "" {
			if _, err := runGit(ctx, req.WorktreePath, nil, "commit", "-m", commitMsg); err != nil {
				return err
			}
		}
		sha, rerr := runGit(ctx, req.WorktreePath, nil, "rev-parse", "HEAD")
		if rerr != nil {
			return rerr
		}
		commitSHA = strings.TrimSpace(sha)
		return nil
	})
	return commitSHA, err
}

func (s *ConfiguredShipper) runPostCommitPolicyCommands(ctx context.Context, worktreePath string) (string, error) {
	var outputs []string
	timeout := time.Duration(s.cfg.CommandTimeoutS) * time.Second
	switch s.cfg.Policy {
	case "local_commit":
		return "", nil
	case "pr_review":
		if len(s.cfg.PRCommand) > 0 {
			out, err := runDirectCommand(ctx, worktreePath, s.cfg.PRCommand, timeout)
			if err != nil {
				return "", fmt.Errorf("ship: pr_command failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
	case "auto_merge":
		if len(s.cfg.MergeCommand) > 0 {
			out, err := runDirectCommand(ctx, worktreePath, s.cfg.MergeCommand, timeout)
			if err != nil {
				return "", fmt.Errorf("ship: merge_command failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
		if len(s.cfg.PostShipHook) > 0 {
			out, err := runDirectCommand(ctx, worktreePath, s.cfg.PostShipHook, timeout)
			if err != nil {
				return strings.Join(outputs, "\n"), fmt.Errorf("ship: post_ship_hook failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
	}
	return strings.Join(outputs, "\n"), nil
}

func runDirectCommand(ctx context.Context, dir string, argv []string, timeout time.Duration) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", errors.New("ship: empty command argv")
	}
	runCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = dir
	procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
